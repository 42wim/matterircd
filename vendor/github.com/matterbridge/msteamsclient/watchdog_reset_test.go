package msteamsclient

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

func dialMSTeamsWatchdogResetTestWS(t *testing.T) (*websocket.Conn, <-chan struct{}) {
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

func TestMSTeamsSuspendWatchdogSkipsPostWakeReconnect(t *testing.T) {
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

	c := New(Credentials{})
	c.watchdogClock = pureNow
	c.connected.Store(true)

	installWS := func(ws *websocket.Conn) {
		c.wsMu.Lock()
		c.resetSuspendWatchdog()
		c.wsConn = ws
		c.wsConnected.Store(true)
		c.wsMu.Unlock()
	}

	conn1, _ := dialMSTeamsWatchdogResetTestWS(t)
	installWS(conn1)

	ctx, cancel := context.WithCancel(t.Context())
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

	conn2, closed2 := dialMSTeamsWatchdogResetTestWS(t)
	installWS(conn2)

	tickCh <- advance(15 * time.Second)

	<-nowCalled

	select {
	case <-closed2:
		t.Fatal("expected post-wake reconnected conn2 to remain open")
	default:
	}

	// Stale resetSeq from a racing tick must not close a newly installed Trouter socket.
	staleSeq := c.watchdogResetSeq.Load()
	conn3, closed3 := dialMSTeamsWatchdogResetTestWS(t)
	installWS(conn3)

	c.handleSuspendResume(ctx, 12*time.Minute, staleSeq)

	select {
	case <-closed3:
		t.Fatal("expected stale resetSeq to skip closing newly installed conn3")
	default:
	}

	// Pre-sleep reconnect followed by a 12-minute sleep must still close conn3.
	advance(3 * time.Second)
	installWS(conn3)

	tickCh <- advance(12 * time.Minute)

	<-nowCalled

	select {
	case <-closed3:
	case <-time.After(2 * time.Second):
		t.Fatal("expected pre-sleep reconnected conn3 to close after subsequent suspend")
	}

	if got := c.claimSuspendWS(); got != nil {
		t.Fatalf("expected nil from claimSuspendWS after disconnect, got %v", got)
	}

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("suspend watchdog did not exit on context cancellation")
	}
}
