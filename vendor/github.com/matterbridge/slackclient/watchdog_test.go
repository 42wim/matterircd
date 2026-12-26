package slackclient

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/slack-go/slack"
)

func assertSuspendDisconnect(t *testing.T, ch <-chan slack.RTMEvent) {
	t.Helper()

	disc := waitForRTMEvent[*slack.DisconnectedEvent](t, ch, 2*time.Second)
	if disc.Intentional || !errors.Is(disc.Cause, errSuspendResume) {
		t.Fatalf("expected errSuspendResume disconnect, got intentional=%v cause=%v", disc.Intentional, disc.Cause)
	}
}

func assertConnectedCount(t *testing.T, ch <-chan slack.RTMEvent, want int) {
	t.Helper()

	conn := waitForRTMEvent[*slack.ConnectedEvent](t, ch, 2*time.Second)
	if conn.ConnectionCount != want {
		t.Fatalf("expected ConnectionCount=%d, got %d", want, conn.ConnectionCount)
	}
}

func TestSuspendWatchdogLoop(t *testing.T) {
	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)
	)

	nowCalled := make(chan struct{}, 16)
	nowFn := func() time.Time {
		clockMu.Lock()
		cur := now
		clockMu.Unlock()

		nowCalled <- struct{}{}

		return cur
	}
	step := func(tickCh chan<- time.Time, d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		cur := now
		clockMu.Unlock()

		tickCh <- cur

		<-nowCalled
	}

	wsURL, connCount := newTestWSServer(t, func(conn *websocket.Conn, _ int) {
		respondToPings(conn)
	})

	var (
		idleClosed atomic.Int32
		gateConn2  = make(chan struct{})
		connectNum atomic.Int32
	)

	rtm := newTestRTM(wsURL, func(ctx context.Context) (*slack.Info, string, error) {
		if connectNum.Add(1) == 2 {
			select {
			case <-gateConn2:
			case <-ctx.Done():
				return nil, "", ctx.Err()
			}
		}

		return &slack.Info{Team: &slack.Team{ID: "T1", Name: "TestTeam"}}, wsURL, nil
	})
	rtm.pingInterval = 50 * time.Millisecond
	rtm.deadmanTimeout = 300 * time.Millisecond
	rtm.closeIdleHTTP = func() { idleClosed.Add(1) }

	c := New(Credentials{})
	c.rtm = rtm
	c.connected.Store(true)
	c.wsConnected.Store(true)

	go rtm.run()

	t.Cleanup(func() { _ = c.Disconnect() })

	waitForRTMEvent[*slack.ConnectedEvent](t, rtm.incomingEvents, 2*time.Second)

	ctx, cancel := context.WithCancel(t.Context())
	tickCh := make(chan time.Time)
	done := make(chan struct{})

	go func() {
		defer close(done)

		c.runSuspendWatchdogLoop(ctx, tickCh, nowFn, suspendWatchdogInterval+suspendWatchdogDrift)
	}()

	// Wait for initial prevWall capture before advancing the fake clock.
	<-nowCalled

	// Normal tick (30s), boundary drift (45s), and backward NTP jump must not reconnect.
	step(tickCh, 30*time.Second)
	step(tickCh, 45*time.Second)
	step(tickCh, -5*time.Minute)
	step(tickCh, 30*time.Second)

	if connCount.Load() != 1 || idleClosed.Load() != 0 {
		t.Fatalf("expected 0 reconnects for normal/backward ticks, conns=%d idleClosed=%d", connCount.Load(), idleClosed.Load())
	}

	// Forward jump >45s evicts idle HTTP sockets and forces reconnect with errSuspendResume.
	step(tickCh, 2*time.Minute)

	assertSuspendDisconnect(t, rtm.incomingEvents)

	if idleClosed.Load() != 1 {
		t.Fatalf("expected closeIdleHTTP called once, got %d", idleClosed.Load())
	}

	// Subsequent jump while reconnect is in flight (activeConn == nil) is deduplicated.
	step(tickCh, 2*time.Minute)

	if idleClosed.Load() != 1 {
		t.Fatalf("expected duplicate jump deduplicated while reconnecting, idleClosed=%d", idleClosed.Load())
	}

	// Release Conn 2 and confirm jump while wsConnected=false leaves Conn 2 untouched.
	c.SetWSConnected(false)
	close(gateConn2)

	assertConnectedCount(t, rtm.incomingEvents, 1)

	step(tickCh, 2*time.Minute)

	if idleClosed.Load() != 1 || connCount.Load() != 2 {
		t.Fatalf("expected Conn 2 untouched while wsConnected=false, conns=%d idleClosed=%d", connCount.Load(), idleClosed.Load())
	}

	// Once reconnected, a subsequent suspend/resume forces reconnect to Conn 3.
	c.SetWSConnected(true)
	step(tickCh, 2*time.Minute)

	assertSuspendDisconnect(t, rtm.incomingEvents)
	assertConnectedCount(t, rtm.incomingEvents, 2)

	if idleClosed.Load() != 2 {
		t.Fatalf("expected closeIdleHTTP called twice, got %d", idleClosed.Load())
	}

	// Conn 3 stays healthy and answers pings.
	waitForRTMEvent[*slack.LatencyReport](t, rtm.incomingEvents, 2*time.Second)

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("suspend watchdog did not exit on context cancellation")
	}
}

func TestSuspendWatchdogLifecycle(t *testing.T) {
	c := New(Credentials{})
	c.startSuspendWatchdog()

	// Stopping via Disconnect and MarkAuthExpired must exit cleanly without hanging.
	err := c.Disconnect()
	if err != nil {
		t.Fatalf("unexpected Disconnect error: %v", err)
	}

	c.startSuspendWatchdog()
	c.MarkAuthExpired()

	c.watchdogMu.Lock()
	done := c.watchdogDone
	c.watchdogMu.Unlock()

	if done != nil {
		t.Fatal("expected watchdogDone cleared after MarkAuthExpired")
	}

	// Concurrent start/stop calls serialize cleanly without leaking watchdogs.
	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			c.startSuspendWatchdog()
			c.stopSuspendWatchdog()
		})
	}

	wg.Wait()

	// handleSuspendResume is a safe no-op when rtm or activeConn is nil.
	c.connected.Store(true)
	c.wsConnected.Store(true)
	c.handleSuspendResume(t.Context(), 2*time.Minute)

	rtm := newTestRTM("", nil)
	c.rtm = rtm
	c.handleSuspendResume(t.Context(), 2*time.Minute)

	if rtm.forceReconnect(errSuspendResume, nil) {
		t.Fatal("expected forceReconnect=false when no activeConn is registered")
	}
}
