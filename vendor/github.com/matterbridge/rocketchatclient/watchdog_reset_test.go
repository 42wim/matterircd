package rocketchatclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func dialRocketChatWatchdogResetTestWS(t *testing.T) *websocket.Conn {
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

	t.Cleanup(func() {
		_ = ws.Close()
	})

	return ws
}

func TestRocketChatSuspendWatchdogSkipsPostWakeReconnect(t *testing.T) {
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

	rootLogger, _ := newLoggers()
	ctx, cancel := context.WithCancel(t.Context())

	c := &Client{
		ctx:             ctx,
		cancel:          cancel,
		logger:          rootLogger.WithField("prefix", "rocketchatclient"),
		roomDeleteSubs:  make(map[string]string),
		roomTypingSubs:  make(map[string]string),
		roomSubInFlight: make(map[string]struct{}),
		watchdogClock:   pureNow,
	}
	c.connected.Store(true)
	c.ready.Store(true)

	conn1 := newDDPConn(dialRocketChatWatchdogResetTestWS(t))
	c.setActiveConn(conn1)

	tickCh := make(chan time.Time)
	done := make(chan struct{})

	go func() {
		defer close(done)

		c.runSuspendWatchdogLoop(ctx, tickCh, nowFn, suspendWatchdogInterval+suspendWatchdogDrift)
	}()

	<-nowCalled

	// Simulate 12-minute suspend followed by an automatic post-wake reconnect
	// 15 seconds before the standalone 30s watchdog ticker fires.
	advance(11*time.Minute + 46*time.Second)

	conn2 := newDDPConn(dialRocketChatWatchdogResetTestWS(t))
	c.setActiveConn(conn2)

	tickCh <- advance(15 * time.Second)

	<-nowCalled

	select {
	case <-conn2.closed:
		t.Fatal("expected post-wake reconnected conn2 to remain open")
	default:
	}

	// Stale resetSeq from a racing tick must not close a newly installed DDP connection.
	staleSeq := c.watchdogResetSeq.Load()
	conn3 := newDDPConn(dialRocketChatWatchdogResetTestWS(t))
	c.setActiveConn(conn3)
	c.handleSuspendResume(ctx, 12*time.Minute, staleSeq)

	select {
	case <-conn3.closed:
		t.Fatal("expected stale resetSeq to skip closing newly installed conn3")
	default:
	}

	// Pre-sleep reconnect followed by a 12-minute sleep must still close conn3.
	advance(3 * time.Second)
	c.setActiveConn(conn3)

	tickCh <- advance(12 * time.Minute)

	<-nowCalled

	select {
	case <-conn3.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("expected pre-sleep reconnected conn3 to close after subsequent suspend")
	}

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("suspend watchdog did not exit on context cancellation")
	}
}
