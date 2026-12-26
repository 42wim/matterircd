package matterclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/mattermost/mattermost/server/public/model"
)

func dialMattermostWatchdogResetTestWS(t *testing.T) (*model.WebSocketClient, <-chan struct{}) {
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

	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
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
			_, _, readErr := conn.ReadMessage()
			if readErr != nil {
				return
			}
		}
	}()

	t.Cleanup(func() {
		_ = conn.Close()
	})

	return &model.WebSocketClient{Conn: conn}, closedCh
}

func TestMattermostSuspendWatchdogSkipsPostWakeReconnect(t *testing.T) {
	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 26, 7, 23, 41, 0, time.UTC)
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

	m := New("user", "pass", "team", "example.com", "")
	m.watchdogClock = pureNow

	ctx, cancel := context.WithCancel(t.Context())

	ws1, _ := dialMattermostWatchdogResetTestWS(t)

	err := m.installWs(ctx, ws1)
	if err != nil {
		t.Fatalf("installWs(ws1) failed: %v", err)
	}

	tickCh := make(chan time.Time)
	done := make(chan struct{})

	go func() {
		defer close(done)

		m.runSuspendWatchdogLoop(ctx, tickCh, nowFn, suspendWatchdogInterval+suspendWatchdogDrift)
	}()

	<-nowCalled

	// Simulate 12-minute suspend followed by an automatic TCP reset + in-place
	// reconnect 5 seconds before the standalone 30s watchdog ticker fires.
	advance(11*time.Minute + 56*time.Second)

	ws2, closed2 := dialMattermostWatchdogResetTestWS(t)

	err = m.installWs(ctx, ws2)
	if err != nil {
		t.Fatalf("installWs(ws2) failed: %v", err)
	}

	tickCh <- advance(5 * time.Second)

	<-nowCalled

	select {
	case <-closed2:
		t.Fatal("expected post-wake reconnected ws2 to remain open")
	default:
	}

	// Stale resetSeq from a racing tick must not close a newly installed websocket.
	staleSeq := m.watchdogResetSeq.Load()
	ws3, closed3 := dialMattermostWatchdogResetTestWS(t)

	err = m.installWs(ctx, ws3)
	if err != nil {
		t.Fatalf("installWs(ws3) failed: %v", err)
	}

	m.handleSuspendResume(ctx, 12*time.Minute, staleSeq)

	select {
	case <-closed3:
		t.Fatal("expected stale resetSeq to skip closing newly installed ws3")
	default:
	}

	// Pre-sleep reconnect followed by a 12-minute sleep must still close ws3.
	advance(3 * time.Second)

	err = m.installWs(ctx, ws3)
	if err != nil {
		t.Fatalf("re-installWs(ws3) failed: %v", err)
	}

	tickCh <- advance(12 * time.Minute)

	<-nowCalled

	select {
	case <-closed3:
	case <-time.After(2 * time.Second):
		t.Fatal("expected pre-sleep reconnected ws3 to close after subsequent suspend")
	}

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("suspend watchdog did not exit on context cancellation")
	}
}
