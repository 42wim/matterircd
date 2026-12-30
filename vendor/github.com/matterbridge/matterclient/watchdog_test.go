package matterclient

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
	"github.com/mattermost/mattermost/server/public/model"
)

func dialTestMattermostWS(t *testing.T) (*model.WebSocketClient, <-chan struct{}) {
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

	conn, resp, err := websocket.DefaultDialer.DialContext(t.Context(), wsURL, nil)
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

	m := New("user", "pass", "team", "example.com", "")
	ctx, cancel := context.WithCancel(t.Context())

	ws1, closed1 := dialTestMattermostWS(t)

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

	// Wait for initial prevWall capture before advancing the fake clock.
	<-nowCalled

	// Normal tick (30s), boundary drift (45s), and backward NTP jump must not close ws1.
	step(tickCh, 30*time.Second)
	step(tickCh, 45*time.Second)
	step(tickCh, -5*time.Minute)
	step(tickCh, 30*time.Second)

	select {
	case <-closed1:
		t.Fatal("expected ws1 untouched for normal/backward ticks")
	default:
	}

	// Forward jump >45s closes ws1.Conn to trigger WsReceiver reconnect.
	step(tickCh, 2*time.Minute)

	select {
	case <-closed1:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for suspend/resume ws1 close")
	}

	// Subsequent jump while ws1 is still installed is deduplicated.
	step(tickCh, 2*time.Minute)

	// Jump while WsConnected=false leaves freshly assigned ws2 untouched.
	ws2, closed2 := dialTestMattermostWS(t)

	m.wsMu.Lock()
	m.WsClient = ws2
	m.WsConnected = false
	m.wsMu.Unlock()

	step(tickCh, 2*time.Minute)

	select {
	case <-closed2:
		t.Fatal("expected ws2 untouched while WsConnected=false")
	default:
	}

	// Once installWs publishes ws2 as connected, a subsequent suspend/resume closes ws2.
	err = m.installWs(ctx, ws2)
	if err != nil {
		t.Fatalf("installWs(ws2) failed: %v", err)
	}

	step(tickCh, 2*time.Minute)

	select {
	case <-closed2:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second suspend/resume ws2 close")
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

func TestTimedTransportCloseIdleConnections(t *testing.T) {
	fake := &fakeIdleCloserTransport{}
	client := &http.Client{
		Transport: &timedTransport{base: fake},
	}
	client.CloseIdleConnections()

	if fake.closed.Load() != 1 {
		t.Fatalf("expected CloseIdleConnections delegated once, got %d", fake.closed.Load())
	}
}

func TestHandleSuspendResumeResetsHTTPTransportAndLocksClient(t *testing.T) {
	m := New("user", "pass", "team", "example.com", "")
	m.Client = m.newAPIv4Client(true)

	tt, ok := m.Client.HTTPClient.Transport.(*timedTransport)
	if !ok {
		t.Fatalf("expected *timedTransport, got %T", m.Client.HTTPClient.Transport)
	}

	origBase, _ := tt.currentBase()

	ws, closed := dialTestMattermostWS(t)

	err := m.installWs(t.Context(), ws)
	if err != nil {
		t.Fatalf("installWs failed: %v", err)
	}

	seq := m.watchdogResetSeq.Load()
	done := make(chan struct{})

	go func() {
		defer close(done)

		for range 50 {
			m.Lock()
			_ = m.Client
			m.Unlock()
		}
	}()

	m.handleSuspendResume(t.Context(), 2*time.Minute, seq)
	<-done

	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("expected websocket closed by handleSuspendResume")
	}

	newBase, _ := tt.currentBase()
	if newBase == origBase {
		t.Fatal("expected handleSuspendResume to replace HTTP/2 transport pool")
	}
}

func TestHandleSuspendResumeResetsHTTPTransportWhenDisconnected(t *testing.T) {
	m := New("user", "pass", "team", "example.com", "")
	m.Client = m.newAPIv4Client(true)

	tt, ok := m.Client.HTTPClient.Transport.(*timedTransport)
	if !ok {
		t.Fatalf("expected *timedTransport, got %T", m.Client.HTTPClient.Transport)
	}

	origBase, _ := tt.currentBase()

	ws, closed := dialTestMattermostWS(t)

	m.wsMu.Lock()
	m.WsClient = ws
	m.WsConnected = false
	m.wsMu.Unlock()

	seq := m.watchdogResetSeq.Load()
	m.handleSuspendResume(t.Context(), 2*time.Minute, seq)

	select {
	case <-closed:
		t.Fatal("expected disconnected ws to remain untouched by handleSuspendResume")
	default:
	}

	newBase, _ := tt.currentBase()
	if newBase == origBase {
		t.Fatal("expected handleSuspendResume to replace HTTP/2 transport pool even when WsConnected=false")
	}
}

func TestReconnectWsResetsHTTPTransportBeforeGetMe(t *testing.T) {
	var (
		tt            *timedTransport
		origBase      http.RoundTripper
		resetBeforeMe atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/users/me") {
			curBase, _ := tt.currentBase()
			if curBase != origBase {
				resetBeforeMe.Store(true)
			}

			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"id":"err","message":"expired","status_code":401}`))

			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	m := New("user", "pass", "team", strings.TrimPrefix(srv.URL, "http://"), "")
	m.NoTLS = true
	m.Client = m.newAPIv4Client(true)

	var ok bool

	tt, ok = m.Client.HTTPClient.Transport.(*timedTransport)
	if !ok {
		t.Fatalf("expected *timedTransport, got %T", m.Client.HTTPClient.Transport)
	}

	origBase, _ = tt.currentBase()

	oldWs := &model.WebSocketClient{}

	m.wsMu.Lock()
	m.WsClient = oldWs
	m.WsConnected = false
	m.wsMu.Unlock()

	// OS-detected disconnect (not closed by suspend watchdog) must swap the HTTP/2 pool before GetMe.
	err := m.reconnectWs(t.Context(), oldWs)
	if err == nil {
		t.Fatal("expected reconnectWs to fail on 401 GetMe")
	}

	if !resetBeforeMe.Load() {
		t.Fatal("expected reconnectWs to replace HTTP/2 transport pool before calling GetMe")
	}

	// When handleSuspendResume already closed oldWs (suspendClosedWs == oldWs),
	// reconnectWs must not redundantly swap the freshly reset pool again.
	afterFirstReset, firstGen := tt.currentBase()

	m.wsMu.Lock()
	m.suspendClosedWs = oldWs
	m.wsMu.Unlock()

	err = m.reconnectWs(t.Context(), oldWs)
	if err == nil {
		t.Fatal("expected second reconnectWs to fail on 401 GetMe")
	}

	afterSecond, secondGen := tt.currentBase()
	if afterSecond != afterFirstReset || secondGen != firstGen {
		t.Fatalf("expected reconnectWs to skip redundant HTTP pool reset when watchdog already reset it (gen %d -> %d)", firstGen, secondGen)
	}
}
