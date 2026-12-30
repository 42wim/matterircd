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

func TestHandleSuspendResumeBackdatesDisconnectedAtForCacheFlush(t *testing.T) {
	c := New(Credentials{})
	c.SetForceSyncOnReconnect(true)
	c.SetCacheClearCutoff(15 * time.Minute)
	c.connected.Store(true)
	c.wsConnected.Store(true)

	c.Users.mu.Lock()
	c.Users.channelMembers["19:grp@thread.v2"] = map[string]struct{}{"8:orgid:u1": {}}
	c.Users.channelAdmins["19:grp@thread.v2"] = map[string]struct{}{"8:orgid:u1": {}}
	c.Users.conversations["19:grp@thread.v2"] = &Conversation{
		ID:      "19:grp@thread.v2",
		Members: []string{"8:orgid:u1"},
	}
	c.Users.mu.Unlock()

	conn, closed := dialTestTrouterWS(t)

	c.wsMu.Lock()
	c.wsConn = conn
	c.wsMu.Unlock()

	seq := c.watchdogResetSeq.Load()
	c.handleSuspendResume(t.Context(), 2*time.Hour, seq)

	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("expected suspend/resume to close Trouter websocket")
	}

	// Simulate trouterSupervisor attempting to stamp post-wake time.Now().
	c.disconnectedAt.CompareAndSwap(0, time.Now().UnixNano())

	if !c.flushChannelMemberCacheOnReconnect() {
		t.Fatal("expected flushChannelMemberCacheOnReconnect to flush cache after 2h suspend")
	}

	c.Users.mu.RLock()
	membersLen := len(c.Users.channelMembers)
	adminsLen := len(c.Users.channelAdmins)
	convMembersLen := len(c.Users.conversations["19:grp@thread.v2"].Members)
	c.Users.mu.RUnlock()

	if membersLen != 0 || adminsLen != 0 || convMembersLen != 0 {
		t.Fatalf("expected member/admin caches flushed, got members=%d admins=%d convMembers=%d",
			membersLen, adminsLen, convMembersLen)
	}

	// An even earlier pre-existing disconnectedAt must not be moved forward.
	earlier := time.Now().Add(-5 * time.Hour).UnixNano()
	c.disconnectedAt.Store(earlier)

	conn2, _ := dialTestTrouterWS(t)

	c.wsMu.Lock()
	c.wsConn = conn2
	c.wsConnected.Store(true)
	c.wsMu.Unlock()

	c.handleSuspendResume(t.Context(), time.Hour, c.watchdogResetSeq.Load())

	if got := c.disconnectedAt.Load(); got != earlier {
		t.Fatalf("expected earlier disconnectedAt %d preserved, got %d", earlier, got)
	}

	// Early OS TCP RST before the watchdog tick leaves wsConnected=false with a
	// post-wake disconnectedAt; handleSuspendResume must still backdate it and
	// evict idle HTTP sockets without closing any socket.
	fakeHTTP := &fakeIdleCloserTransport{}
	c.httpClient = &http.Client{Transport: fakeHTTP}
	c.wsConnected.Store(false)

	postWake := time.Now().UnixNano()
	c.disconnectedAt.Store(postWake)

	c.handleSuspendResume(t.Context(), 2*time.Hour, c.watchdogResetSeq.Load())

	if got := c.disconnectedAt.Load(); got >= postWake-int64(time.Hour) {
		t.Fatalf("expected disconnectedAt backdated past post-wake %d, got %d", postWake, got)
	}

	if got := fakeHTTP.closed.Load(); got != 1 {
		t.Fatalf("expected CloseIdleConnections called once on disconnected wake, got %d", got)
	}
}

func TestLogoutClosesIdleHTTPConnections(t *testing.T) {
	fake := &fakeIdleCloserTransport{}
	c := New(Credentials{})
	c.httpClient = &http.Client{Transport: fake}

	err := c.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	if got := fake.closed.Load(); got != 1 {
		t.Fatalf("expected Logout to call CloseIdleConnections once, got %d", got)
	}
}
