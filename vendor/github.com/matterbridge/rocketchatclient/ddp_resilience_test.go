package rocketchatclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type resilienceTestHandler struct {
	readyCh chan struct{}
}

func (h *resilienceTestHandler) Ready() {
	select {
	case h.readyCh <- struct{}{}:
	default:
	}
}

func (*resilienceTestHandler) OnMessage(*Message)               {}
func (*resilienceTestHandler) OnEdit(*Message)                  {}
func (*resilienceTestHandler) OnDelete(string, string)          {}
func (*resilienceTestHandler) OnReaction(*ReactionEvent)        {}
func (*resilienceTestHandler) OnRoomChange(*Room)               {}
func (*resilienceTestHandler) OnRoomRemove(string)              {}
func (*resilienceTestHandler) OnMember(*MemberEvent)            {}
func (*resilienceTestHandler) OnPresence(string, string)        {}
func (*resilienceTestHandler) OnUserChange(*User)               {}
func (*resilienceTestHandler) OnSyncState(string, bool, string) {}

func writeResilienceMockREST(w http.ResponseWriter, r *http.Request, setCookie bool) {
	w.Header().Set("Content-Type", "application/json")

	switch r.URL.Path {
	case "/api/v1/me":
		if setCookie {
			//nolint:gosec // httptest.NewServer uses plain HTTP so Secure cookies would not be sent by cookiejar.
			http.SetCookie(w, &http.Cookie{
				Name:     "__cf_bm",
				Value:    "cf-cookie-123",
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteLaxMode,
			})
		}

		_, _ = w.Write([]byte(`{"_id":"uMe","username":"me","active":true,"success":true}`))
	case "/api/v1/subscriptions.get", "/api/v1/rooms.get":
		_, _ = w.Write([]byte(`{"success":true,"update":[]}`))
	case "/api/v1/users.list":
		_, _ = w.Write([]byte(`{"success":true,"total":0,"users":[]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func serveResilienceDDPFrames(ws *websocket.Conn, onConnect func([]string)) {
	for {
		_, raw, readErr := ws.ReadMessage()
		if readErr != nil {
			return
		}

		var frame struct {
			Msg     string   `json:"msg"`
			ID      string   `json:"id"`
			Support []string `json:"support"`
		}

		if json.Unmarshal(raw, &frame) != nil {
			continue
		}

		switch frame.Msg {
		case "connect":
			if onConnect != nil {
				onConnect(frame.Support)
			}

			_ = ws.WriteJSON(map[string]any{"msg": "connected", "session": "s-ok"})
		case "method":
			_ = ws.WriteJSON(map[string]any{"msg": "result", "id": frame.ID, "result": map[string]any{"id": "uMe"}})
		case "sub":
			_ = ws.WriteJSON(map[string]any{"msg": "ready", "subs": []string{frame.ID}})
		case "ping":
			_ = ws.WriteJSON(map[string]any{"msg": "pong", "id": frame.ID})
		}
	}
}

func newBareResilienceClient(httpURL, wsURL string) *Client {
	rootLogger, rootAPILogger := newLoggers()

	return &Client{
		httpURL:       httpURL,
		wsURL:         wsURL,
		opts:          defaultOptions(),
		rootLogger:    rootLogger,
		logger:        rootLogger.WithField("prefix", "test"),
		rootAPILogger: rootAPILogger,
		apiLogger:     rootAPILogger.WithField("prefix", "test-api"),
	}
}

func dialResilienceTestWS(t *testing.T, srv *httptest.Server) *websocket.Conn {
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/websocket"

	ws, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}

	return ws
}

func TestOriginFromURL(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "https://open.rocket.chat", want: "https://open.rocket.chat"},
		{in: "https://chat.example.com:8443/rocketchat/sub", want: "https://chat.example.com:8443"},
		{in: "http://127.0.0.1:12345", want: "http://127.0.0.1:12345"},
		{in: "", want: ""},
		{in: "://bad", want: ""},
	}

	for _, tc := range tests {
		got := originFromURL(tc.in)
		if got != tc.want {
			t.Errorf("originFromURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDDPDialerConfigHeadersAndSharedCookies(t *testing.T) {
	var (
		mu             sync.Mutex
		gotOrigin      string
		gotUA          string
		gotCookie      string
		gotConnectSupp []string
	)

	wsDone := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/websocket" {
			writeResilienceMockREST(w, r, true)

			return
		}

		mu.Lock()
		gotOrigin = r.Header.Get("Origin")
		gotUA = r.Header.Get("User-Agent")
		gotCookie = r.Header.Get("Cookie")
		mu.Unlock()

		upgrader := websocket.Upgrader{}

		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()

		serveResilienceDDPFrames(ws, func(support []string) {
			mu.Lock()

			gotConnectSupp = append([]string(nil), support...)

			mu.Unlock()

			select {
			case wsDone <- struct{}{}:
			default:
			}
		})
	}))
	t.Cleanup(srv.Close)

	h := &resilienceTestHandler{readyCh: make(chan struct{}, 1)}

	c, err := New(
		t.Context(),
		Credentials{Server: srv.URL, Token: "uMe:secret"}, //nolint:gosec // test token
		h,
		WithUserAgent("matterircd-test/1.0"),
	)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	t.Cleanup(c.Logout)

	assertDDPDialerConfig(t, c)

	select {
	case <-wsDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for DDP connect frame")
	}

	select {
	case <-h.readyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Ready")
	}

	mu.Lock()
	defer mu.Unlock()

	if gotOrigin != srv.URL {
		t.Fatalf("Origin header = %q, want %q", gotOrigin, srv.URL)
	}

	if gotUA != "matterircd-test/1.0" {
		t.Fatalf("User-Agent header = %q, want %q", gotUA, "matterircd-test/1.0")
	}

	if !strings.Contains(gotCookie, "__cf_bm=cf-cookie-123") {
		t.Fatalf("Cookie header = %q, want __cf_bm=cf-cookie-123", gotCookie)
	}

	wantSupport := []string{"1", "pre2", "pre1"}
	if !slices.Equal(gotConnectSupp, wantSupport) {
		t.Fatalf("DDP connect support = %v, want %v", gotConnectSupp, wantSupport)
	}
}

func assertDDPDialerConfig(t *testing.T, c *Client) {
	dialer := c.ddpDialer()
	if dialer.NetDialContext == nil {
		t.Fatal("expected NetDialContext to be configured")
	}

	if dialer.Jar == nil || dialer.Jar != c.httpClient.Jar {
		t.Fatal("expected DDP dialer to share httpClient CookieJar")
	}

	if dialer.TLSClientConfig == nil || !slices.Equal(dialer.TLSClientConfig.NextProtos, []string{"http/1.1"}) {
		t.Fatalf("expected TLS NextProtos [http/1.1], got %+v", dialer.TLSClientConfig)
	}
}

func TestDDPHandshakeCloseErrorDiagnostics(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.Header().Set("Cf-Ray", "bad-ray-SYD")
			w.WriteHeader(http.StatusBadGateway)

			return
		}

		upgrader := websocket.Upgrader{}
		respHdr := http.Header{
			"Cf-Ray": []string{"9abc123-SYD"},
			"Server": []string{"cloudflare"},
		}

		ws, err := upgrader.Upgrade(w, r, respHdr)
		if err != nil {
			return
		}
		defer ws.Close()

		closeMsg := websocket.FormatCloseMessage(websocket.CloseProtocolError, "CLOSE_PROTOCOL_ERROR")
		_ = ws.WriteControl(websocket.CloseMessage, closeMsg, time.Now().Add(time.Second))
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	c := newBareResilienceClient(srv.URL, wsURL+"/websocket")

	wasConnected, err := c.connectOnce(t.Context())
	if wasConnected || err == nil {
		t.Fatalf("connectOnce = (%v, %v), want (false, non-nil)", wasConnected, err)
	}

	_, ok := errors.AsType[*ddpHandshakeCloseError](err)
	if !ok {
		t.Fatalf("expected *ddpHandshakeCloseError, got %T: %v", err, err)
	}

	closeErr, ok := errors.AsType[*websocket.CloseError](err)
	if !ok {
		t.Fatalf("expected wrapped *websocket.CloseError, got: %v", err)
	}

	if closeErr.Code != websocket.CloseProtocolError || closeErr.Text != "CLOSE_PROTOCOL_ERROR" {
		t.Fatalf("got close code=%d text=%q, want 1002 CLOSE_PROTOCOL_ERROR", closeErr.Code, closeErr.Text)
	}

	errText := err.Error()
	for _, want := range []string{"remote=", "cf-ray=9abc123-SYD", "server=cloudflare", "CLOSE_PROTOCOL_ERROR"} {
		if !strings.Contains(errText, want) {
			t.Errorf("error string %q missing %q", errText, want)
		}
	}

	if !isTransientHandshakeClose(err) || isAuthError(err) {
		t.Fatalf("unexpected classification for %v: transient=%v auth=%v", err, isTransientHandshakeClose(err), isAuthError(err))
	}
}

func TestDDPDialNon101UpgradeDiagnostics(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cf-Ray", "bad-ray-SYD")
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/bad"
	c := newBareResilienceClient(srv.URL, wsURL)

	_, _, dialErr := c.dialDDP(t.Context())
	if dialErr == nil {
		t.Fatal("expected dial error on HTTP 502 upgrade")
	}

	if !strings.Contains(dialErr.Error(), "status=502") || !strings.Contains(dialErr.Error(), "cf-ray=bad-ray-SYD") {
		t.Fatalf("dial error %q missing status=502 or cf-ray=bad-ray-SYD", dialErr.Error())
	}
}

func TestTransientHandshakeCloseClassificationAndRecordPriority(t *testing.T) {
	for _, code := range []int{websocket.CloseGoingAway, websocket.CloseProtocolError, websocket.CloseServiceRestart, websocket.CloseTryAgainLater} {
		wrapped := &ddpHandshakeCloseError{err: &websocket.CloseError{Code: code}}
		if !isTransientHandshakeClose(wrapped) {
			t.Errorf("expected code %d to be classified as transient handshake close", code)
		}
	}

	for _, code := range []int{websocket.CloseNormalClosure, websocket.ClosePolicyViolation} {
		wrapped := &ddpHandshakeCloseError{err: &websocket.CloseError{Code: code}}
		if isTransientHandshakeClose(wrapped) {
			t.Errorf("expected code %d not to be classified as transient handshake close", code)
		}
	}

	if isTransientHandshakeClose(errors.New("dial tcp: i/o timeout")) {
		t.Error("expected generic network error not to be classified as transient handshake close")
	}

	// Peer CloseError overrides an earlier ErrCloseSent recorded by writeLoop.
	conn := newDDPConn(nil)
	conn.recordCloseErr(websocket.ErrCloseSent)
	conn.recordCloseErr(&websocket.CloseError{Code: websocket.CloseProtocolError, Text: "CLOSE_PROTOCOL_ERROR"})

	closeErr, ok := errors.AsType[*websocket.CloseError](conn.getCloseErr())
	if !ok || closeErr.Code != websocket.CloseProtocolError {
		t.Fatalf("expected CloseError(1002) to override ErrCloseSent, got %v", conn.getCloseErr())
	}
}

func TestNextReconnectDelayBackoffRamp(t *testing.T) {
	err1002 := &ddpHandshakeCloseError{
		err: &websocket.CloseError{Code: websocket.CloseProtocolError, Text: "CLOSE_PROTOCOL_ERROR"},
	}
	errNet := errors.New("dial tcp: lookup open.rocket.chat: temporary failure")

	// Live connection drop gets a short initial delay and keeps backoff reset at 1s.
	delay, backoff, retries := nextReconnectDelay(true, errors.New("connection closed"), 16*time.Second, 3)
	if delay != initialReconnectDelay || backoff != time.Second || retries != 0 {
		t.Fatalf("post-drop = (%s, %s, %d), want (%s, 1s, 0)", delay, backoff, retries, initialReconnectDelay)
	}

	// Consecutive transient 1002 closes follow the fast ladder then ramp smoothly to 30s without oscillating.
	wantDelays := []time.Duration{
		500 * time.Millisecond,
		1 * time.Second,
		1500 * time.Millisecond,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		30 * time.Second,
	}

	for i, want := range wantDelays {
		delay, backoff, retries = nextReconnectDelay(false, err1002, backoff, retries)
		if delay != want {
			t.Fatalf("1002 attempt %d: delay = %s, want %s (nextBackoff=%s retries=%d)", i+1, delay, want, backoff, retries)
		}
	}

	// Generic network errors use standard doubling capped at maxReconnectBackoff (30s).
	backoff = time.Second
	retries = 0
	wantNet := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		30 * time.Second,
	}

	for i, want := range wantNet {
		delay, backoff, retries = nextReconnectDelay(false, errNet, backoff, retries)
		if delay != want {
			t.Fatalf("net attempt %d: delay = %s, want %s (nextBackoff=%s retries=%d)", i+1, delay, want, backoff, retries)
		}
	}
}

func startKeepaliveMockServer(t *testing.T, replyPong bool, counter *atomic.Int32) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}

		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()

		for {
			_, raw, readErr := ws.ReadMessage()
			if readErr != nil {
				return
			}

			var frame struct {
				Msg string `json:"msg"`
				ID  string `json:"id"`
			}

			if json.Unmarshal(raw, &frame) != nil || frame.Msg != "ping" {
				continue
			}

			if replyPong {
				_ = ws.WriteJSON(map[string]any{"msg": "pong", "id": frame.ID})
			}

			counter.Add(1)
		}
	}))
	t.Cleanup(srv.Close)

	return srv
}

func TestKeepalivePongTimeout(t *testing.T) {
	var pingsSeen atomic.Int32

	srv := startKeepaliveMockServer(t, false, &pingsSeen)
	ws := dialResilienceTestWS(t, srv)

	c := newBareResilienceClient(srv.URL, "")
	c.pingIntervalOverride = 30 * time.Millisecond
	c.pongTimeoutOverride = 40 * time.Millisecond
	c.readTimeoutOverride = 5 * time.Second

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	conn := newDDPConn(ws)
	conn.wg.Add(2)

	go c.writeLoop(ctx, conn)
	go c.readLoop(ctx, conn)

	defer func() {
		conn.close()
		cancel()
		conn.wg.Wait()
	}()

	start := time.Now()
	wasConnected, closeErr := c.waitConnectionClose(ctx, conn)
	elapsed := time.Since(start)

	if !wasConnected || !errors.Is(closeErr, errKeepalivePongTimeout) {
		t.Fatalf("waitConnectionClose = (%v, %v), want (true, errKeepalivePongTimeout)", wasConnected, closeErr)
	}

	if elapsed >= time.Second {
		t.Fatalf("expected fast pong timeout well below 5s readTimeout, took %s", elapsed)
	}

	if pingsSeen.Load() == 0 {
		t.Fatal("expected at least one keepalive ping to be sent")
	}
}

func TestKeepaliveHealthyServerStaysConnected(t *testing.T) {
	var pongsSent atomic.Int32

	srv := startKeepaliveMockServer(t, true, &pongsSent)
	ws := dialResilienceTestWS(t, srv)

	c := newBareResilienceClient(srv.URL, "")
	c.pingIntervalOverride = 25 * time.Millisecond
	c.pongTimeoutOverride = 40 * time.Millisecond
	c.readTimeoutOverride = 5 * time.Second

	ctx, cancel := context.WithCancel(t.Context())

	conn := newDDPConn(ws)
	conn.wg.Add(2)

	go c.writeLoop(ctx, conn)
	go c.readLoop(ctx, conn)

	select {
	case <-conn.closed:
		t.Fatalf("healthy connection closed unexpectedly: %v", conn.getCloseErr())
	case <-time.After(160 * time.Millisecond):
	}

	if pongsSent.Load() < 2 {
		t.Fatalf("expected >= 2 keepalive pongs during test window, got %d", pongsSent.Load())
	}

	cancel()
	conn.close()
	conn.wg.Wait()
}

func TestWaitConnectionCloseReasons(t *testing.T) {
	c := &Client{}

	// Suspend watchdog closure surfaces "system suspend/resume".
	connSuspend := newDDPConn(nil)
	connSuspend.suspendClosed.Store(true)
	connSuspend.close()

	wasConnected, err := c.waitConnectionClose(t.Context(), connSuspend)
	if !wasConnected || err == nil || err.Error() != "system suspend/resume" {
		t.Fatalf("suspend close = (%v, %v), want (true, system suspend/resume)", wasConnected, err)
	}

	// Ordinary closure surfaces "connection closed".
	connNormal := newDDPConn(nil)
	connNormal.recordCloseErr(errors.New("unexpected EOF"))
	connNormal.close()

	wasConnected, err = c.waitConnectionClose(t.Context(), connNormal)
	if !wasConnected || err == nil || err.Error() != "connection closed" {
		t.Fatalf("normal close = (%v, %v), want (true, connection closed)", wasConnected, err)
	}
}

func TestRunLoopFastRetryOnTransient1002(t *testing.T) {
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/websocket" {
			writeResilienceMockREST(w, r, false)

			return
		}

		n := attempts.Add(1)
		upgrader := websocket.Upgrader{}
		respHdr := http.Header{"Cf-Ray": []string{"retry-test-SYD"}}

		ws, err := upgrader.Upgrade(w, r, respHdr)
		if err != nil {
			return
		}
		defer ws.Close()

		if n <= 3 {
			closeMsg := websocket.FormatCloseMessage(websocket.CloseProtocolError, "CLOSE_PROTOCOL_ERROR")
			_ = ws.WriteControl(websocket.CloseMessage, closeMsg, time.Now().Add(time.Second))

			return
		}

		serveResilienceDDPFrames(ws, nil)
	}))
	t.Cleanup(srv.Close)

	cache, err := newStateCache(defaultSentLRUSize, defaultMsgLRUSize, defaultReactionLRUSize)
	if err != nil {
		t.Fatalf("newStateCache failed: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	h := &resilienceTestHandler{readyCh: make(chan struct{}, 1)}
	c := newBareResilienceClient(srv.URL, "ws"+strings.TrimPrefix(srv.URL, "http")+"/websocket")

	c.httpClient = srv.Client()
	c.handler = h
	c.ctx = ctx
	c.cancel = cancel
	c.userID = "uMe"
	c.authToken = "secret"
	c.cache = cache
	c.eventCh = make(chan ddpEvent, eventQueueSize)
	c.roomDeleteSubs = make(map[string]string)
	c.roomTypingSubs = make(map[string]string)
	c.roomSubInFlight = make(map[string]struct{})
	c.reconnectJitterFn = func(d time.Duration) time.Duration {
		return d / 25
	}

	c.wg.Add(2)

	go c.eventLoop(ctx)
	go c.runLoop()

	defer func() {
		cancel()
		c.wg.Wait()
	}()

	select {
	case <-h.readyCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for Ready after 3 transient 1002 closes (attempts=%d)", attempts.Load())
	}

	if attempts.Load() != 4 {
		t.Fatalf("expected 4 dial attempts (3x 1002 + 1 success), got %d", attempts.Load())
	}
}

func TestWaitConnectionCloseRoutineReconnectClassification(t *testing.T) {
	c := newBareResilienceClient("http://example.test", "ws://example.test/websocket")

	for _, code := range []int{websocket.CloseGoingAway, websocket.CloseServiceRestart} {
		conn := newDDPConn(nil)
		conn.recordCloseErr(&websocket.CloseError{Code: code, Text: "edge drain"})
		conn.close()

		wasConnected, err := c.waitConnectionClose(t.Context(), conn)
		if !wasConnected || !errors.Is(err, ErrRoutineReconnect) {
			t.Fatalf("close code %d: expected ErrRoutineReconnect, got wasConnected=%v err=%v", code, wasConnected, err)
		}

		closeErr, ok := errors.AsType[*websocket.CloseError](err)
		if !ok || closeErr.Code != code {
			t.Fatalf("close code %d: expected wrapped *websocket.CloseError, got %v", code, err)
		}
	}

	// Abnormal closes, keepalive timeouts, and suspend closes must not be tagged routine.
	for _, tc := range []struct {
		name          string
		suspendClosed bool
		closeErr      error
	}{
		{
			name:     "abnormal closure",
			closeErr: &websocket.CloseError{Code: websocket.CloseAbnormalClosure, Text: "unexpected EOF"},
		},
		{
			name:     "keepalive pong timeout",
			closeErr: errKeepalivePongTimeout,
		},
		{
			name:          "suspend close overrides going away",
			suspendClosed: true,
			closeErr:      &websocket.CloseError{Code: websocket.CloseGoingAway, Text: "going away"},
		},
	} {
		conn := newDDPConn(nil)
		if tc.suspendClosed {
			conn.suspendClosed.Store(true)
		}

		conn.recordCloseErr(tc.closeErr)
		conn.close()

		_, err := c.waitConnectionClose(t.Context(), conn)
		if errors.Is(err, ErrRoutineReconnect) {
			t.Fatalf("%s: expected non-routine error, got %v", tc.name, err)
		}
	}
}

func newRoutineCloseDDPServer(t *testing.T, readySeen <-chan struct{}, reconnected chan<- struct{}) *httptest.Server {
	t.Helper()

	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/websocket" {
			writeResilienceMockREST(w, r, false)

			return
		}

		n := attempts.Add(1)
		upgrader := websocket.Upgrader{}

		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()

		if n == 1 {
			go func() {
				select {
				case <-readySeen:
				case <-r.Context().Done():
					return
				}

				closeMsg := websocket.FormatCloseMessage(websocket.CloseGoingAway, "connection ttl expired")
				_ = ws.WriteControl(websocket.CloseMessage, closeMsg, time.Now().Add(time.Second))
			}()
		} else {
			select {
			case reconnected <- struct{}{}:
			default:
			}
		}

		serveResilienceDDPFrames(ws, nil)
	}))
	t.Cleanup(srv.Close)

	return srv
}

func TestRunLoopRoutineCloseWithExpiredTextReconnectsWithoutSessionExpiry(t *testing.T) {
	readySeen := make(chan struct{})
	discCh := make(chan error, 4)
	reconnected := make(chan struct{}, 1)
	srv := newRoutineCloseDDPServer(t, readySeen, reconnected)

	cache, err := newStateCache(defaultSentLRUSize, defaultMsgLRUSize, defaultReactionLRUSize)
	if err != nil {
		t.Fatalf("newStateCache failed: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	h := &resilienceTestHandler{readyCh: make(chan struct{}, 1)}
	c := newBareResilienceClient(srv.URL, "ws"+strings.TrimPrefix(srv.URL, "http")+"/websocket")

	c.httpClient = srv.Client()
	c.handler = h
	c.ctx = ctx
	c.cancel = cancel
	c.userID = "uMe"
	c.authToken = "secret"
	c.tokenLogin = true
	c.cache = cache
	c.eventCh = make(chan ddpEvent, eventQueueSize)
	c.roomDeleteSubs = make(map[string]string)
	c.roomTypingSubs = make(map[string]string)
	c.roomSubInFlight = make(map[string]struct{})
	c.opts.onDisconnect = func(err error) {
		discCh <- err
	}
	c.reconnectJitterFn = func(d time.Duration) time.Duration {
		return d / 25
	}

	c.wg.Add(2)

	go c.eventLoop(ctx)
	go c.runLoop()

	defer func() {
		cancel()
		c.wg.Wait()
	}()

	select {
	case <-h.readyCh:
		close(readySeen)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial Ready")
	}

	select {
	case discErr := <-discCh:
		if !errors.Is(discErr, ErrRoutineReconnect) {
			t.Fatalf("expected ErrRoutineReconnect from onDisconnect, got %v", discErr)
		}

		closeErr, ok := errors.AsType[*websocket.CloseError](discErr)
		if !ok || closeErr.Code != websocket.CloseGoingAway {
			t.Fatalf("expected wrapped CloseGoingAway, got %v", discErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for onDisconnect after 1001 Going Away close")
	}

	select {
	case <-reconnected:
	case <-time.After(3 * time.Second):
		t.Fatalf("expected DDP loop to reconnect after 1001 close with 'expired' text (sessionExpired=%v)", c.sessionExpired.Load())
	}

	if c.sessionExpired.Load() {
		t.Fatal("routine 1001 Going Away close with 'expired' text must not trigger sessionExpired")
	}
}
