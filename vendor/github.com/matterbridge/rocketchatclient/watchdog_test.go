package rocketchatclient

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

func dialTestWSConn(t *testing.T) *websocket.Conn {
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

	t.Cleanup(func() {
		_ = ws.Close()
	})

	return ws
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

	rootLogger, _ := newLoggers()
	ctx, cancel := context.WithCancel(t.Context())

	c := &Client{
		ctx:             ctx,
		cancel:          cancel,
		logger:          rootLogger.WithField("prefix", "rocketchatclient"),
		roomDeleteSubs:  make(map[string]string),
		roomTypingSubs:  make(map[string]string),
		roomSubInFlight: make(map[string]struct{}),
	}
	c.connected.Store(true)

	conn1 := newDDPConn(dialTestWSConn(t))
	c.setActiveConn(conn1)

	tickCh := make(chan time.Time)
	done := make(chan struct{})

	go func() {
		defer close(done)

		c.runSuspendWatchdogLoop(ctx, tickCh, nowFn, suspendWatchdogInterval+suspendWatchdogDrift)
	}()

	// Wait for initial prevWall capture before advancing the fake clock.
	<-nowCalled

	// Jump before initial Ready must not close conn1.
	step(tickCh, 2*time.Minute)

	select {
	case <-conn1.closed:
		t.Fatal("expected conn1 untouched before client is ready")
	default:
	}

	c.ready.Store(true)

	// Normal tick (30s), boundary drift (45s), and backward NTP jump must not close conn1.
	step(tickCh, 30*time.Second)
	step(tickCh, 45*time.Second)
	step(tickCh, -5*time.Minute)
	step(tickCh, 30*time.Second)

	select {
	case <-conn1.closed:
		t.Fatal("expected conn1 untouched for normal/backward ticks")
	default:
	}

	// Forward jump >45s closes conn1 to trigger DDP reconnect.
	step(tickCh, 2*time.Minute)

	select {
	case <-conn1.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for suspend/resume conn1 close")
	}

	// Subsequent jump while conn1 is still active is deduplicated.
	step(tickCh, 2*time.Minute)

	// Jump while disconnected does not close a freshly installed conn2.
	conn2 := newDDPConn(dialTestWSConn(t))

	c.connected.Store(false)
	c.setActiveConn(conn2)
	step(tickCh, 2*time.Minute)

	select {
	case <-conn2.closed:
		t.Fatal("expected conn2 untouched while connected=false")
	default:
	}

	// Once reconnected, a subsequent suspend/resume closes conn2.
	c.connected.Store(true)
	step(tickCh, 2*time.Minute)

	select {
	case <-conn2.closed:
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
