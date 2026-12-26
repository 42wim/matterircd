package msteamsclient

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

func dialTestTrouterWS(t *testing.T) (*websocket.Conn, <-chan struct{}) {
	t.Helper()

	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()

		for {
			_, _, readErr := ws.ReadMessage()
			if readErr != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	ws, resp, err := websocket.DefaultDialer.DialContext(t.Context(), wsURL, nil)
	if resp != nil && resp.Body != nil {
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

func TestSuspendWatchdogLoop(t *testing.T) {
	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 24, 19, 0, 0, 0, time.UTC)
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

	c := New(Credentials{})
	c.connected.Store(true)
	c.wsConnected.Store(true)

	conn1, closed1 := dialTestTrouterWS(t)

	c.wsMu.Lock()
	c.wsConn = conn1
	c.wsMu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	tickCh := make(chan time.Time)
	done := make(chan struct{})

	go func() {
		defer close(done)

		c.runSuspendWatchdogLoop(ctx, tickCh, nowFn, suspendWatchdogInterval+suspendWatchdogDrift)
	}()

	// Wait for initial prevWall capture before advancing the fake clock.
	<-nowCalled

	// Normal tick (30s), boundary drift (45s), and backward NTP jump must not close conn1.
	step(tickCh, 30*time.Second)
	step(tickCh, 45*time.Second)
	step(tickCh, -5*time.Minute)
	step(tickCh, 30*time.Second)

	select {
	case <-closed1:
		t.Fatal("expected conn1 untouched for normal/backward ticks")
	default:
	}

	// Forward jump >45s closes conn1 to trigger Trouter supervisor reconnect.
	step(tickCh, 2*time.Minute)

	select {
	case <-closed1:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for suspend/resume conn1 close")
	}

	if c.WsConnected() {
		t.Fatal("expected WsConnected=false after suspend/resume close")
	}

	// Subsequent jump while disconnected is a no-op.
	step(tickCh, 2*time.Minute)

	// Jump while wsConnected=false leaves freshly installed conn2 untouched.
	conn2, closed2 := dialTestTrouterWS(t)

	c.wsMu.Lock()
	c.wsConn = conn2
	c.wsMu.Unlock()

	step(tickCh, 2*time.Minute)

	select {
	case <-closed2:
		t.Fatal("expected conn2 untouched while wsConnected=false")
	default:
	}

	// Once wsConnected=true, a subsequent suspend/resume closes conn2.
	c.wsConnected.Store(true)
	step(tickCh, 2*time.Minute)

	select {
	case <-closed2:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second suspend/resume conn2 close")
	}

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("suspend watchdog did not exit on context cancellation")
	}
}

type fakeIdleCloserTransport struct {
	closed atomic.Int32
}

func (f *fakeIdleCloserTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, http.ErrNotSupported
}

func (f *fakeIdleCloserTransport) CloseIdleConnections() {
	f.closed.Add(1)
}

func TestAPILogTransportCloseIdleConnections(t *testing.T) {
	fake := &fakeIdleCloserTransport{}
	_, rootAPILogger := newLoggers()

	client := &http.Client{
		Transport: newAPILogTransport(fake, rootAPILogger.WithField("prefix", "test")),
	}
	client.CloseIdleConnections()

	if fake.closed.Load() != 1 {
		t.Fatalf("expected CloseIdleConnections delegated once, got %d", fake.closed.Load())
	}
}
