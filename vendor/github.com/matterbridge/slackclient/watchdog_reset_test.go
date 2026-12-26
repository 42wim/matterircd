package slackclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func dialSlackWatchdogTestWS(t *testing.T) (*websocket.Conn, <-chan struct{}) {
	t.Helper()

	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}

		defer conn.Close()

		for {
			_, _, readErr := conn.ReadMessage()
			if readErr != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	ws, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if resp != nil {
		_ = resp.Body.Close()
	}

	if err != nil {
		t.Fatalf("failed to dial test websocket: %v", err)
	}

	closedCh := make(chan struct{})

	go func() {
		defer close(closedCh)

		for {
			_, _, readErr := ws.ReadMessage()
			if readErr != nil {
				return
			}
		}
	}()

	t.Cleanup(func() {
		_ = ws.Close()
	})

	return ws, closedCh
}

func TestSlackSuspendWatchdogSkipsPostWakeReconnect(t *testing.T) {
	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 26, 7, 23, 49, 0, time.UTC)
	)

	pureNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()

		return now
	}

	nowCalled := make(chan struct{}, 16)
	nowFn := func() time.Time {
		cur := pureNow()

		nowCalled <- struct{}{}

		return cur
	}
	advance := func(d time.Duration) time.Time {
		clockMu.Lock()
		now = now.Add(d)
		cur := now
		clockMu.Unlock()

		return cur
	}

	var idleClosed atomic.Int32

	rtmCtx, rtmCancel := context.WithCancel(t.Context())
	defer rtmCancel()

	c := New(Credentials{})
	c.watchdogClock = pureNow
	c.connected.Store(true)
	c.wsConnected.Store(true)

	rtm := &slackRTM{
		ctx:           rtmCtx,
		cancel:        rtmCancel,
		closeIdleHTTP: func() { idleClosed.Add(1) },
		onConnect:     c.resetSuspendWatchdog,
	}
	c.rtm = rtm

	ws1, closed1 := dialSlackWatchdogTestWS(t)

	_, cancelConn1 := rtm.beginConnection(ws1)
	defer cancelConn1()

	ctx, cancel := context.WithCancel(t.Context())
	tickCh := make(chan time.Time)
	done := make(chan struct{})

	go func() {
		defer close(done)

		c.runSuspendWatchdogLoop(ctx, tickCh, nowFn, suspendWatchdogInterval+suspendWatchdogDrift)
	}()

	<-nowCalled

	// Simulate 12-minute suspend followed by an automatic TCP reset + reconnect
	// 15 seconds before the standalone 30s watchdog ticker fires.
	advance(11*time.Minute + 46*time.Second)

	ws2, closed2 := dialSlackWatchdogTestWS(t)

	_, cancelConn2 := rtm.beginConnection(ws2)
	defer cancelConn2()

	tickCh <- advance(15 * time.Second)

	<-nowCalled

	select {
	case <-closed2:
		t.Fatal("expected post-wake reconnected ws2 to remain open")
	default:
	}

	if idleClosed.Load() != 0 {
		t.Fatalf("expected 0 suspend reconnects after post-wake reconnect, got %d", idleClosed.Load())
	}

	// Stale resetSeq from a racing tick must not close a newly installed connection.
	staleSeq := c.watchdogResetSeq.Load()
	ws3, closed3 := dialSlackWatchdogTestWS(t)

	_, cancelConn3 := rtm.beginConnection(ws3)
	defer cancelConn3()

	c.handleSuspendResumeForSeq(ctx, 12*time.Minute, staleSeq)

	select {
	case <-closed3:
		t.Fatal("expected stale resetSeq to skip closing newly installed ws3")
	default:
	}

	// Direct handleSuspendResume with a canceled context remains a safe no-op.
	canceledCtx, cancelNow := context.WithCancel(t.Context())
	cancelNow()
	c.handleSuspendResume(canceledCtx, 12*time.Minute)

	select {
	case <-closed3:
		t.Fatal("expected canceled handleSuspendResume to leave ws3 open")
	default:
	}

	// Pre-sleep reconnect followed by a 12-minute sleep must still force reconnect.
	advance(3 * time.Second)
	c.SetWSConnected(true)

	tickCh <- advance(12 * time.Minute)

	<-nowCalled

	select {
	case <-closed3:
	case <-time.After(2 * time.Second):
		t.Fatal("expected pre-sleep reconnected ws3 to close after subsequent suspend")
	}

	if idleClosed.Load() != 1 {
		t.Fatalf("expected 1 suspend reconnect after subsequent sleep, got %d", idleClosed.Load())
	}

	if rtm.forceReconnect(errSuspendResume, nil) {
		t.Fatal("expected forceReconnect to return false when activeConn is nil")
	}

	_ = closed1

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("suspend watchdog did not exit on context cancellation")
	}
}
