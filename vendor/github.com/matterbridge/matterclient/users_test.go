package matterclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/mattermost/mattermost/server/public/model"
)

const (
	testSelfID             = "userid00000000000000000001"
	testOtherID            = "userid00000000000000000002"
	testUsername           = "alice"
	testUserJSON           = `{"id":"userid00000000000000000001","username":"alice"}`
	testUsersMePath        = "/api/v4/users/me"
	testActionActiveStatus = "user_update_active_status"
)

func startTestWsServer(t *testing.T, httpHandler http.Handler) (*httptest.Server, <-chan model.WebSocketRequest) {
	t.Helper()

	wsReqs := make(chan model.WebSocketRequest, 16)
	upgrader := websocket.Upgrader{
		CheckOrigin: func(*http.Request) bool { return true },
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v4/websocket", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		for {
			var req model.WebSocketRequest

			err = conn.ReadJSON(&req)
			if err != nil {
				return
			}

			wsReqs <- req
		}
	})

	if httpHandler != nil {
		mux.Handle("/", httpHandler)
	}

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return srv, wsReqs
}

func newTestWsAndHTTPClient(t *testing.T, httpHandler http.Handler) (*Client, <-chan model.WebSocketRequest) {
	t.Helper()

	srv, wsReqs := startTestWsServer(t, httpHandler)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	wsClient, err := model.NewWebSocketClient4(wsURL, "test-token")
	if err != nil {
		t.Fatalf("NewWebSocketClient4 failed: %v", err)
	}

	wsClient.Listen()
	t.Cleanup(func() { discardWs(wsClient) })

	// Drain initial authentication_challenge emitted by NewWebSocketClient4.
	select {
	case req := <-wsReqs:
		if req.Action != string(model.WebsocketAuthenticationChallenge) {
			t.Fatalf("expected initial %q action, got %q", model.WebsocketAuthenticationChallenge, req.Action)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for authentication_challenge")
	}

	mc := New(testUsername, "pass", "team", strings.TrimPrefix(srv.URL, "http://"), "")
	mc.NoTLS = true
	mc.Client = model.NewAPIv4Client(srv.URL)
	mc.Client.SetToken("test-token")
	mc.User = &model.User{Id: testSelfID, Username: testUsername}

	mc.wsMu.Lock()
	mc.WsClient = wsClient
	mc.WsConnected = true
	mc.wsMu.Unlock()

	t.Cleanup(func() {
		if cur, _ := mc.wsSnapshot(); cur != nil && cur != wsClient {
			discardWs(cur)
		}
	})

	return mc, wsReqs
}

func TestWsUpdateActiveStatusDisconnected(t *testing.T) {
	mc := New(testUsername, "pass", "team", "localhost", "")

	err := mc.WsUpdateActiveStatus(true, false)
	if err == nil {
		t.Fatal("expected error when websocket is disconnected")
	}
}

func TestWsUpdateActiveStatus(t *testing.T) {
	mc, wsReqs := newTestWsAndHTTPClient(t, nil)

	err := mc.WsUpdateActiveStatus(true, false)
	if err != nil {
		t.Fatalf("WsUpdateActiveStatus(true, false) failed: %v", err)
	}

	select {
	case req := <-wsReqs:
		if req.Action != testActionActiveStatus {
			t.Fatalf("expected action user_update_active_status, got %q", req.Action)
		}

		if active, _ := req.Data["user_is_active"].(bool); !active {
			t.Fatalf("expected user_is_active=true, got %#v", req.Data["user_is_active"])
		}

		if manual, ok := req.Data["manual"].(bool); !ok || manual {
			t.Fatalf("expected manual=false, got %#v", req.Data["manual"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for user_update_active_status")
	}
}

func TestRefreshActivity(t *testing.T) {
	var (
		meCalls   atomic.Int32
		sawIfNone atomic.Bool
	)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == testUsersMePath {
			meCalls.Add(1)

			if r.Header.Get("If-None-Match") != "" {
				sawIfNone.Store(true)
			}

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(testUserJSON))

			return
		}

		http.NotFound(w, r)
	})

	mc, wsReqs := newTestWsAndHTTPClient(t, handler)

	err := mc.RefreshActivity(t.Context())
	if err != nil {
		t.Fatalf("RefreshActivity failed: %v", err)
	}

	select {
	case req := <-wsReqs:
		if req.Action != testActionActiveStatus {
			t.Fatalf("expected action user_update_active_status, got %q", req.Action)
		}

		if active, _ := req.Data["user_is_active"].(bool); !active {
			t.Fatalf("expected user_is_active=true, got %#v", req.Data["user_is_active"])
		}

		if manual, ok := req.Data["manual"].(bool); !ok || manual {
			t.Fatalf("expected manual=false, got %#v", req.Data["manual"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for user_update_active_status")
	}

	if got := meCalls.Load(); got != 1 {
		t.Fatalf("expected 1 GET /api/v4/users/me call, got %d", got)
	}

	if sawIfNone.Load() {
		t.Fatal("expected empty If-None-Match header on GET /api/v4/users/me")
	}
}

func TestRefreshActivityErrors(t *testing.T) {
	// Disconnected WS fails fast without issuing HTTP requests.
	var meCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		meCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	mcDisconnected := New(testUsername, "pass", "team", strings.TrimPrefix(srv.URL, "http://"), "")
	mcDisconnected.Client = model.NewAPIv4Client(srv.URL)

	err := mcDisconnected.RefreshActivity(t.Context())
	if err == nil {
		t.Fatal("expected error when websocket is disconnected")
	}

	if meCalls.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls when WS disconnected, got %d", meCalls.Load())
	}

	// Connected WS + failing GetMe returns the HTTP error.
	mc, _ := newTestWsAndHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))

	err = mc.RefreshActivity(t.Context())
	if err == nil {
		t.Fatal("expected error when GetMe returns 403")
	}
}

func TestRefreshActivityRetriesOn401(t *testing.T) {
	var (
		meCalls    atomic.Int32
		loginCalls atomic.Int32
	)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == testUsersMePath:
			if meCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusUnauthorized)

				return
			}

			_, _ = w.Write([]byte(testUserJSON))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v4/users/login":
			loginCalls.Add(1)
			w.Header().Set("Token", "test-token")
			_, _ = w.Write([]byte(testUserJSON))
		default:
			http.NotFound(w, r)
		}
	})

	mc, _ := newTestWsAndHTTPClient(t, handler)

	err := mc.RefreshActivity(t.Context())
	if err != nil {
		t.Fatalf("RefreshActivity should recover from 401, got: %v", err)
	}

	if got := loginCalls.Load(); got != 1 {
		t.Fatalf("expected 1 re-login call, got %d", got)
	}

	if got := meCalls.Load(); got != 2 {
		t.Fatalf("expected 2 GetMe calls (401 + retry), got %d", got)
	}
}

func TestWsSendTypingCanceledDoesNotDebounce(t *testing.T) {
	mc, wsReqs := newTestWsAndHTTPClient(t, nil)

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	err := mc.WsSendTypingContext(canceledCtx, "chan1", "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Retry with a live context must not be debounced by the canceled attempt.
	err = mc.WsSendTypingContext(t.Context(), "chan1", "")
	if err != nil {
		t.Fatalf("WsSendTypingContext retry failed: %v", err)
	}

	select {
	case req := <-wsReqs:
		if req.Action != "user_typing" {
			t.Fatalf("expected user_typing action, got %q", req.Action)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for user_typing after canceled attempt")
	}
}

func TestWsSendTypingFailedSendRollsBackDebounce(t *testing.T) {
	mc, wsReqs := newTestWsAndHTTPClient(t, nil)

	// Occupy the send semaphore so the typing attempt times out inside wsSend.
	_, sem, ok := mc.wsSendSnapshot()
	if !ok {
		t.Fatal("expected connected websocket")
	}

	sem <- struct{}{}

	shortCtx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	err := mc.WsSendTypingContext(shortCtx, "chan-rollback", "")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}

	<-sem

	// Immediate retry must succeed because the failed attempt rolled back lastTypingSent.
	err = mc.WsSendTypingContext(t.Context(), "chan-rollback", "")
	if err != nil {
		t.Fatalf("WsSendTypingContext retry after failure failed: %v", err)
	}

	select {
	case req := <-wsReqs:
		if req.Action != "user_typing" {
			t.Fatalf("expected user_typing action, got %q", req.Action)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for user_typing retry")
	}
}

func TestWsGetStatusesByIdsIgnoresSupersededSocket(t *testing.T) {
	mc, wsReqs := newTestWsAndHTTPClient(t, nil)
	staleWs := &model.WebSocketClient{}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	// A stale resync referencing an older socket must fail without sending on
	// or retiring the currently installed healthy replacement socket.
	err := mc.wsGetStatusesByIds(canceledCtx, staleWs, []string{testSelfID})
	if err == nil {
		t.Fatal("expected error for superseded websocket")
	}

	ws, connected := mc.wsSnapshot()
	if !connected || ws == nil {
		t.Fatal("replacement websocket should remain connected")
	}

	// Verify the healthy replacement socket still sends normally.
	err = mc.WsUpdateActiveStatus(true, false)
	if err != nil {
		t.Fatalf("replacement websocket send failed: %v", err)
	}

	select {
	case req := <-wsReqs:
		if req.Action != testActionActiveStatus {
			t.Fatalf("expected user_update_active_status on replacement socket, got %q", req.Action)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for frame on replacement socket")
	}
}

func TestWsSendRetiresStalledSocketOnTimeout(t *testing.T) {
	mc, _ := newTestWsAndHTTPClient(t, nil)
	ws, sem, ok := mc.wsSendSnapshot()

	if !ok {
		t.Fatal("expected connected websocket")
	}

	release := make(chan struct{})
	defer close(release)

	timeoutCtx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	// Simulate a send blocked on a stalled writer; timeout must retire the socket.
	err := mc.wsSend(timeoutCtx, ws, sem, func() {
		<-release
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}

	_, connected := mc.wsSnapshot()
	if connected {
		t.Fatal("expected stalled websocket to be retired (WsConnected=false)")
	}
}

func TestResyncStatusesPropagatesSendFailure(t *testing.T) {
	mc, _ := newTestWsAndHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == testUsersMePath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(testUserJSON))

			return
		}

		http.NotFound(w, r)
	}))

	loginCtx, cancelLogin := context.WithCancel(t.Context())
	defer cancelLogin()

	mc.loginCtx.Store(&loginCtx)

	mc.Users.mu.Lock()
	mc.Users.users[testSelfID] = &model.User{Id: testSelfID, Username: testUsername}
	mc.Users.mu.Unlock()

	ws, _ := mc.wsSnapshot()

	// Mark socket disconnected so wsGetStatusesByIds fails immediately; resyncStatuses
	// must return an error rather than reporting success.
	mc.wsMu.Lock()
	mc.WsConnected = false
	mc.wsMu.Unlock()

	err := mc.resyncStatuses(loginCtx, ws)
	if err == nil {
		t.Fatal("expected resyncStatuses to return error on failed status send")
	}
}

func TestAlignWsSessionTokenRespectsLogoutAndRotatesStaleToken(t *testing.T) {
	var meCalls atomic.Int32

	mc, _ := newTestWsAndHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == testUsersMePath {
			meCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(testUserJSON))

			return
		}

		http.NotFound(w, r)
	}))

	// Canceled loginCtx (logout) must abort without attempting recovery or GetMe.
	canceledLogin, cancelLogin := context.WithCancel(t.Context())
	cancelLogin()

	mc.reconnectWsIfTokenStale(canceledLogin, "new-token")

	if got := meCalls.Load(); got != 0 {
		t.Fatalf("expected 0 GetMe calls after logout, got %d", got)
	}

	// Live loginCtx with stale ws.AuthToken triggers recoverWs and installs a
	// fresh socket using the updated Client.AuthToken.
	liveLogin, cancelLive := context.WithCancel(t.Context())
	defer cancelLive()

	mc.Client.AuthToken = "new-token"

	mc.reconnectWsIfTokenStale(liveLogin, "new-token")

	newWs, connected := mc.wsSnapshot()
	if !connected || newWs == nil {
		t.Fatal("expected rotated websocket to be connected")
	}

	if newWs.AuthToken != "new-token" {
		t.Fatalf("expected rotated websocket AuthToken %q, got %q", "new-token", newWs.AuthToken)
	}
}

func TestUpdateStatusRefreshesActivityOnlyForSelfOnline(t *testing.T) {
	var meCalls atomic.Int32

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/status"):
			var st model.Status

			if json.NewDecoder(r.Body).Decode(&st) != nil {
				w.WriteHeader(http.StatusBadRequest)

				return
			}

			body, _ := st.ToJSON()
			_, _ = w.Write(body)
		case r.Method == http.MethodGet && r.URL.Path == testUsersMePath:
			meCalls.Add(1)

			_, _ = w.Write([]byte(testUserJSON))
		default:
			http.NotFound(w, r)
		}
	})

	mc, _ := newTestWsAndHTTPClient(t, handler)

	err := mc.UpdateStatus(t.Context(), testSelfID, model.StatusAway)
	if err != nil {
		t.Fatalf("UpdateStatus(away) failed: %v", err)
	}

	if got := meCalls.Load(); got != 0 {
		t.Fatalf("expected 0 GetMe calls for self away, got %d", got)
	}

	err = mc.UpdateStatus(t.Context(), testOtherID, model.StatusOnline)
	if err != nil {
		t.Fatalf("UpdateStatus(other online) failed: %v", err)
	}

	if got := meCalls.Load(); got != 0 {
		t.Fatalf("expected 0 GetMe calls for other user online, got %d", got)
	}

	err = mc.UpdateStatus(t.Context(), testSelfID, model.StatusOnline)
	if err != nil {
		t.Fatalf("UpdateStatus(self online) failed: %v", err)
	}

	if got := meCalls.Load(); got != 1 {
		t.Fatalf("expected 1 GetMe call for self online, got %d", got)
	}
}
