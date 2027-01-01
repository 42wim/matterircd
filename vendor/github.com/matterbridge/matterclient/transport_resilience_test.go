package matterclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/mattermost/mattermost/server/public/model"
	"github.com/sirupsen/logrus"
)

func TestHTTP2TransportHardening(t *testing.T) {
	c := New("user", "pass", "team", "chat.example.com", "")
	c.Timeout = 14
	c.SkipTLSVerify = true

	apiClient := c.newAPIv4Client(false)

	tt, ok := apiClient.HTTPClient.Transport.(*timedTransport)
	if !ok {
		t.Fatalf("expected *timedTransport, got %T", apiClient.HTTPClient.Transport)
	}

	tr, ok := tt.base.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport base, got %T", tt.base)
	}

	if !tr.ForceAttemptHTTP2 {
		t.Fatal("expected ForceAttemptHTTP2 to be enabled")
	}

	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout != defaultH2SendPingTimeout || tr.HTTP2.PingTimeout != defaultH2PingTimeout {
		t.Fatalf("unexpected HTTP2 config: %#v", tr.HTTP2)
	}

	if tr.DialContext == nil {
		t.Fatal("expected custom DialContext with TCP keepalive")
	}
}

func TestWSDialerHardening(t *testing.T) {
	c := New("user", "pass", "team", "chat.example.com", "")
	c.Timeout = 14
	c.SkipTLSVerify = true

	wsDialer := c.wsDialer()
	if wsDialer.Proxy == nil {
		t.Fatal("expected WebSocket dialer Proxy to be configured")
	}

	if wsDialer.NetDialContext == nil {
		t.Fatal("expected WebSocket dialer NetDialContext with TCP keepalive")
	}

	// Small Timeout preserves the 45s WebSocket HandshakeTimeout floor so slow servers do not fail upgrades prematurely.
	if wsDialer.HandshakeTimeout != defaultWSHandshakeTime {
		t.Fatalf("HandshakeTimeout = %s, want %s", wsDialer.HandshakeTimeout, defaultWSHandshakeTime)
	}

	if wsDialer.TLSClientConfig == nil || !wsDialer.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("expected SkipTLSVerify on WebSocket dialer")
	}

	if !slices.Equal(wsDialer.TLSClientConfig.NextProtos, []string{"http/1.1"}) {
		t.Fatalf("NextProtos = %v, want [http/1.1]", wsDialer.TLSClientConfig.NextProtos)
	}

	// Larger Timeout (>45s) extends HandshakeTimeout accordingly.
	c.Timeout = 60
	if got := c.wsDialer().HandshakeTimeout; got != 60*time.Second {
		t.Fatalf("extended HandshakeTimeout = %s, want 60s", got)
	}

	// Default Timeout == 0 preserves 45s WebSocket HandshakeTimeout.
	defaultClient := New("user", "pass", "team", "chat.example.com", "")
	if got := defaultClient.wsDialer().HandshakeTimeout; got != defaultWSHandshakeTime {
		t.Fatalf("default HandshakeTimeout = %s, want %s", got, defaultWSHandshakeTime)
	}
}

type trackingCloseBody struct {
	closed atomic.Bool
}

func (b *trackingCloseBody) Read([]byte) (int, error) {
	return 0, io.EOF
}

func (b *trackingCloseBody) Close() error {
	b.closed.Store(true)

	return nil
}

type callbackIdleCloserTransport struct {
	fn      func(*http.Request) (*http.Response, error)
	onClose func()
	closed  atomic.Int32
}

func (f *callbackIdleCloserTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if f.fn != nil {
		return f.fn(req)
	}

	return nil, http.ErrNotSupported
}

func (f *callbackIdleCloserTransport) CloseIdleConnections() {
	f.closed.Add(1)

	if f.onClose != nil {
		f.onClose()
	}
}

func TestTimedTransportResetConnectionsSwapsPool(t *testing.T) {
	c := New("user", "pass", "team", "chat.example.com", "")
	c.Timeout = 14
	c.SkipTLSVerify = true

	apiClient := c.newAPIv4Client(true)

	tt, ok := apiClient.HTTPClient.Transport.(*timedTransport)
	if !ok {
		t.Fatalf("expected *timedTransport, got %T", apiClient.HTTPClient.Transport)
	}

	origBase, origGen := tt.currentBase()

	tt.ResetConnections()

	newBase, newGen := tt.currentBase()
	if newGen != origGen+1 {
		t.Fatalf("gen = %d, want %d", newGen, origGen+1)
	}

	if newBase == origBase {
		t.Fatal("expected ResetConnections to swap underlying *http.Transport")
	}

	tr, ok := newBase.(*http.Transport)
	if !ok || !tr.ForceAttemptHTTP2 || tr.HTTP2 == nil || tr.TLSClientConfig == nil || !tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatalf("replacement transport lost tuning: %#v", newBase)
	}

	// Non-*http.Transport custom base without newBase falls back to CloseIdleConnections.
	custom := &callbackIdleCloserTransport{}
	customTT := &timedTransport{base: custom}
	customTT.ResetConnections()

	if custom.closed.Load() != 1 {
		t.Fatalf("expected custom fallback CloseIdleConnections once, got %d", custom.closed.Load())
	}
}

func TestTimedTransportResetConnectionsRetiresInFlightRequests(t *testing.T) {
	body := &trackingCloseBody{}

	var closedAfterBody atomic.Bool

	retired := &callbackIdleCloserTransport{
		fn: func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
		},
		onClose: func() {
			if body.closed.Load() {
				closedAfterBody.Store(true)
			}
		},
	}

	tt := &timedTransport{
		base:    retired,
		newBase: func() http.RoundTripper { return &callbackIdleCloserTransport{} },
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://chat.example.com/api/v4/users/me", nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := tt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip failed: %v", err)
	}

	tt.ResetConnections()

	if retired.closed.Load() != 1 {
		t.Fatalf("expected retired pool closed once on reset, got %d", retired.closed.Load())
	}

	err = resp.Body.Close()
	if err != nil {
		t.Fatalf("Body.Close failed: %v", err)
	}

	if retired.closed.Load() != 2 || !closedAfterBody.Load() {
		t.Fatalf("expected retired pool closed again after Body.Close, closed=%d afterBody=%v", retired.closed.Load(), closedAfterBody.Load())
	}

	// In-flight request that errors after ResetConnections also closes idle connections on the retired pool.
	errRetired := &callbackIdleCloserTransport{}

	var errTT *timedTransport

	errRetired.fn = func(*http.Request) (*http.Response, error) {
		errTT.ResetConnections()

		return nil, errors.New("connection reset")
	}

	errTT = &timedTransport{
		base:    errRetired,
		newBase: func() http.RoundTripper { return &callbackIdleCloserTransport{} },
	}

	errResp, err := errTT.RoundTrip(req)
	if errResp != nil && errResp.Body != nil {
		_ = errResp.Body.Close()
	}

	if err == nil {
		t.Fatal("expected error from failing RoundTrip")
	}

	if errRetired.closed.Load() != 2 {
		t.Fatalf("expected retired pool closed on reset and error exit, got %d", errRetired.closed.Load())
	}
}

func TestServerAliveReusesHTTPClientWithoutAuth(t *testing.T) {
	var (
		newConns     atomic.Int32
		logoutAuth   atomic.Value
		logoutCookie atomic.Value
		logoutUA     atomic.Value
		meAuthHeader atomic.Value
	)

	logoutAuth.Store("")
	logoutCookie.Store("")
	logoutUA.Store("")
	meAuthHeader.Store("")

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(model.HeaderVersionId, "11.7.7")
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api/v4/users/logout":
			logoutAuth.Store(r.Header.Get(model.HeaderAuth))
			logoutCookie.Store(r.Header.Get("Cookie"))
			logoutUA.Store(r.Header.Get("User-Agent"))

			_, _ = io.WriteString(w, `{"status":"OK"}`)
		case "/api/v4/users/me":
			meAuthHeader.Store(r.Header.Get(model.HeaderAuth))

			_, _ = io.WriteString(w, `{"id":"u1","username":"alice"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}

	srv.Start()
	defer srv.Close()

	c := New("alice", "pass", "team", strings.TrimPrefix(srv.URL, "http://"), "")
	c.NoTLS = true
	c.UserAgent = "matterircd-test/1.0"
	c.Client = c.newAPIv4Client(true)
	c.Client.AuthToken = "secret-session-token"
	c.Client.HTTPHeader["Authorization"] = "Bearer injected-header-token"
	c.Client.HTTPHeader["cookie"] = "MMAUTHTOKEN=injected-header-cookie"
	c.storeAuthToken("secret-session-token")

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	jar.SetCookies(u, []*http.Cookie{{Name: model.SessionCookieToken, Value: "cookie-tok"}}) //nolint:gosec // test cookie on loopback HTTP server
	c.Client.HTTPClient.Jar = jar

	err = c.serverAlive(t.Context(), nil)
	if err != nil {
		t.Fatalf("serverAlive failed: %v", err)
	}

	if got, _ := logoutAuth.Load().(string); got != "" {
		t.Fatalf("expected serverAlive /users/logout to omit Authorization header, got %q", got)
	}

	if got, _ := logoutCookie.Load().(string); got != "" {
		t.Fatalf("expected serverAlive /users/logout to omit Cookie header, got %q", got)
	}

	if got, _ := logoutUA.Load().(string); got != "matterircd-test/1.0" {
		t.Fatalf("expected serverAlive /users/logout to preserve User-Agent header, got %q", got)
	}

	if c.Client.AuthToken != "secret-session-token" {
		t.Fatalf("expected serverAlive to leave m.Client.AuthToken intact, got %q", c.Client.AuthToken)
	}

	// Follow-up GetMe should reuse the warm connection opened by serverAlive.
	_, _, err = c.Client.GetMe(t.Context(), "")
	if err != nil {
		t.Fatalf("GetMe failed: %v", err)
	}

	if got, _ := meAuthHeader.Load().(string); got != "BEARER secret-session-token" {
		t.Fatalf("expected GetMe to send bearer auth token, got %q", got)
	}

	if got := newConns.Load(); got != 1 {
		t.Fatalf("expected serverAlive + GetMe to share 1 TCP connection, opened %d", got)
	}
}

func TestServerAliveFallbackWhenClientNil(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(model.HeaderVersionId, "11.7.7")
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/api/v4/users/logout" {
			_, _ = io.WriteString(w, `{"status":"OK"}`)

			return
		}

		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := New("alice", "pass", "team", strings.TrimPrefix(srv.URL, "http://"), "")
	c.NoTLS = true
	c.Client = nil

	probe, cleanup := c.newServerAliveClient()
	if probe == nil || cleanup == nil {
		t.Fatalf("expected non-nil fallback client and cleanup when m.Client is nil, got probe=%v cleanup=%v", probe != nil, cleanup != nil)
	}

	cleanup()

	err := c.serverAlive(t.Context(), nil)
	if err != nil {
		t.Fatalf("serverAlive with nil m.Client failed: %v", err)
	}
}

func TestServerAliveReportsHTTP2OnReusedTLSConn(t *testing.T) {
	var newConns atomic.Int32

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(model.HeaderVersionId, "11.7.7")
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api/v4/users/me":
			_, _ = io.WriteString(w, `{"id":"u1","username":"alice"}`)
		case "/api/v4/users/logout":
			_, _ = io.WriteString(w, `{"status":"OK"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}

	srv.StartTLS()
	defer srv.Close()

	c := New("alice", "pass", "team", strings.TrimPrefix(srv.URL, "https://"), "")
	c.SkipTLSVerify = true
	c.Client = c.newAPIv4Client(true)

	var logBuf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&logBuf)
	l.SetLevel(logrus.InfoLevel)
	c.logger = logrus.NewEntry(l)

	// Warm the pooled TLS+HTTP/2 connection before calling serverAlive.
	_, _, err := c.Client.GetMe(t.Context(), "")
	if err != nil {
		t.Fatalf("GetMe warmup failed: %v", err)
	}

	err = c.serverAlive(t.Context(), nil)
	if err != nil {
		t.Fatalf("serverAlive failed: %v", err)
	}

	if got := newConns.Load(); got != 1 {
		t.Fatalf("expected reused TLS+HTTP/2 connection (1 conn), opened %d", got)
	}

	if !strings.Contains(logBuf.String(), "protocol: HTTP/2.0") {
		t.Fatalf("expected serverAlive log to report HTTP/2.0 on reused TLS conn, got %q", logBuf.String())
	}
}

func runWsReceiverCloseTest(t *testing.T, closeCode int, suspendClosed bool) (string, error) {
	t.Helper()

	c := New("alice", "pass", "team", "chat.example.com", "")

	var logBuf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&logBuf)
	l.SetLevel(logrus.DebugLevel)
	c.logger = logrus.NewEntry(l)

	ws := &model.WebSocketClient{
		EventChannel:       make(chan *model.WebSocketEvent),
		ResponseChannel:    make(chan *model.WebSocketResponse),
		PingTimeoutChannel: make(chan bool),
		ListenError: model.NewAppError(
			"NewWebSocketClient",
			"model.websocket_client.connect_fail.app_error",
			nil,
			"",
			http.StatusInternalServerError,
		).Wrap(&websocket.CloseError{Code: closeCode, Text: "server closing"}),
	}

	c.wsMu.Lock()
	c.WsClient = ws
	c.WsConnected = true

	if suspendClosed {
		c.suspendClosedWs = ws
	}
	c.wsMu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	discCh := make(chan error, 1)

	c.OnWsDisconnect = func(err error) {
		discCh <- err

		cancel()
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		c.WsReceiver(ctx)
	}()

	close(ws.EventChannel)

	var discErr error

	select {
	case discErr = <-discCh:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatalf("close code %d: timed out waiting for OnWsDisconnect", closeCode)
	}

	<-done

	return logBuf.String(), discErr
}

func TestWsReceiverRoutineReconnectClassification(t *testing.T) {
	for _, code := range []int{websocket.CloseGoingAway, websocket.CloseServiceRestart} {
		logs, discErr := runWsReceiverCloseTest(t, code, false)
		if !errors.Is(discErr, ErrRoutineReconnect) {
			t.Fatalf("close code %d: expected ErrRoutineReconnect, got %v", code, discErr)
		}

		closeErr, ok := errors.AsType[*websocket.CloseError](discErr)
		if !ok || closeErr.Code != code {
			t.Fatalf("close code %d: expected wrapped *websocket.CloseError, got %v", code, discErr)
		}

		if !strings.Contains(logs, "level=debug") || strings.Contains(logs, "level=error") {
			t.Fatalf("close code %d: expected routine close logged at debug (not error), got %q", code, logs)
		}
	}

	// Abnormal closures and suspend-closed sockets must not be tagged routine and remain error-logged.
	abruptLogs, abruptErr := runWsReceiverCloseTest(t, websocket.CloseAbnormalClosure, false)
	if errors.Is(abruptErr, ErrRoutineReconnect) {
		t.Fatalf("CloseAbnormalClosure must not be classified as ErrRoutineReconnect, got %v", abruptErr)
	}

	if !strings.Contains(abruptLogs, "level=error") {
		t.Fatalf("expected abnormal close logged at error, got %q", abruptLogs)
	}

	if strings.Contains(abruptLogs, "&model.AppError{") {
		t.Fatalf("expected human-readable websocket close error without raw struct dump, got %q", abruptLogs)
	}

	if !strings.Contains(abruptLogs, "websocket closed:") {
		t.Fatalf("expected websocket closed prefix in error log, got %q", abruptLogs)
	}

	suspendLogs, suspendErr := runWsReceiverCloseTest(t, websocket.CloseGoingAway, true)
	if errors.Is(suspendErr, ErrRoutineReconnect) {
		t.Fatalf("suspend-closed socket must not be classified as ErrRoutineReconnect, got %v", suspendErr)
	}

	if !strings.Contains(suspendLogs, "level=error") {
		t.Fatalf("expected suspend-closed socket logged at error, got %q", suspendLogs)
	}

	if strings.Contains(suspendLogs, "&model.AppError{") {
		t.Fatalf("expected human-readable suspend close error without raw struct dump, got %q", suspendLogs)
	}

	if wrapRoutineWSCloseError(nil) != nil {
		t.Fatal("expected nil error to remain nil")
	}
}

func TestCheckAliveSkipsFallbackPingDuringReconnect(t *testing.T) {
	var pingHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v4/system/ping" {
			pingHits.Add(1)
			w.WriteHeader(http.StatusBadGateway)

			return
		}

		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	newClient := func() (*Client, *model.WebSocketClient) {
		c := New(testUsername, "pass", "team", strings.TrimPrefix(srv.URL, "http://"), "")
		c.NoTLS = true
		c.Client = model.NewAPIv4Client(srv.URL)
		ws := &model.WebSocketClient{}
		c.WsClient = ws
		c.WsConnected = true
		c.connectedAt.Store(time.Now().Add(-time.Hour).Unix())
		c.lastWsActivity.Store(time.Now().Add(-2 * time.Minute).Unix())

		return c, ws
	}

	cases := []struct {
		name  string
		setup func(*Client, *model.WebSocketClient)
	}{
		{
			name:  "suspendClosedWs marked",
			setup: func(c *Client, ws *model.WebSocketClient) { c.suspendClosedWs = ws },
		},
		{
			name:  "wsReconnecting active",
			setup: func(c *Client, _ *model.WebSocketClient) { c.wsReconnecting.Store(1) },
		},
		{
			name:  "reconnectBusy active",
			setup: func(c *Client, _ *model.WebSocketClient) { c.reconnectBusy.Store(true) },
		},
		{
			name:  "WsConnected false",
			setup: func(c *Client, _ *model.WebSocketClient) { c.WsConnected = false },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pingHits.Store(0)

			c, ws := newClient()
			tc.setup(c, ws)

			ctx, cancel := context.WithCancel(t.Context())
			tickCh := make(chan time.Time)
			aliveCh := make(chan bool, 1)
			done := make(chan struct{})

			go func() {
				defer close(done)

				c.checkAliveLoop(ctx, tickCh, time.Millisecond, aliveCh)
			}()

			tickCh <- time.Now()
			// Unbuffered tickCh: the second send only completes after tick 1 has been
			// fully processed and the loop has returned to select.
			tickCh <- time.Now()

			cancel()
			<-done

			if got := pingHits.Load(); got != 0 {
				t.Fatalf("expected 0 fallback HTTP pings while %s, got %d", tc.name, got)
			}

			select {
			case alive := <-aliveCh:
				t.Fatalf("expected no aliveChan report while %s, got %v", tc.name, alive)
			default:
			}
		})
	}

	t.Run("connected silent socket still runs fallback HTTP ping", func(t *testing.T) {
		pingHits.Store(0)

		c, _ := newClient()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		tickCh := make(chan time.Time)
		aliveCh := make(chan bool, 1)
		done := make(chan struct{})

		go func() {
			defer close(done)

			c.checkAliveLoop(ctx, tickCh, time.Millisecond, aliveCh)
		}()

		tickCh <- time.Now()

		select {
		case alive := <-aliveCh:
			if alive {
				t.Fatal("expected alive=false for failed fallback HTTP ping")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for alive check report")
		}

		cancel()
		<-done

		if got := pingHits.Load(); got != 3 {
			t.Fatalf("expected 3 fallback HTTP ping attempts for silent connected socket, got %d", got)
		}
	})
}

func TestCheckAliveMidRetryAndCheckConnectionSkipDuringReconnect(t *testing.T) {
	newSilentClient := func(url string) *Client {
		c := New(testUsername, "pass", "team", strings.TrimPrefix(url, "http://"), "")
		c.NoTLS = true
		c.Client = model.NewAPIv4Client(url)
		c.WsClient = &model.WebSocketClient{}
		c.WsConnected = true
		c.connectedAt.Store(time.Now().Add(-2 * time.Minute).Unix())
		c.lastWsActivity.Store(time.Now().Add(-time.Minute).Unix())

		return c
	}

	t.Run("mid-retry abort stops remaining attempts when reconnect starts", func(t *testing.T) {
		var attempts atomic.Int32

		var c *Client

		midRetrySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				c.wsReconnecting.Store(1)
			}

			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer midRetrySrv.Close()

		c = newSilentClient(midRetrySrv.URL)

		alive, report := c.checkAliveOnce(t.Context(), time.Millisecond)
		if alive || report {
			t.Fatalf("expected (false, false) when reconnect begins mid-retry, got (%v, %v)", alive, report)
		}

		if got := attempts.Load(); got != 1 {
			t.Fatalf("expected checkAliveOnce to stop after 1 attempt, got %d", got)
		}
	})

	t.Run("checkConnection skips recovery if reconnect starts during wait", func(t *testing.T) {
		var pingHits atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pingHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		c := newSilentClient(srv.URL)

		var discCalls atomic.Int32

		c.OnWsDisconnect = func(error) { discCalls.Add(1) }

		ctx, cancel := context.WithCancel(t.Context())
		aliveCh := make(chan bool)
		done := make(chan struct{})

		go func() {
			defer close(done)

			c.checkConnectionLoop(ctx, aliveCh, 15*time.Millisecond)
		}()

		aliveCh <- false

		c.reconnectBusy.Store(true)

		// Sending true on the unbuffered channel blocks until checkConnectionLoop
		// finishes waiting, sees isReconnectInProgress()==true, skips recovery,
		// and re-enters the select loop.
		select {
		case aliveCh <- true:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for checkConnectionLoop to resume after skipped recovery")
		}

		cancel()
		<-done

		if got := pingHits.Load(); got != 0 {
			t.Fatalf("expected 0 fallback HTTP pings when reconnect started during wait, got %d", got)
		}

		if got := discCalls.Load(); got != 0 {
			t.Fatalf("expected 0 OnWsDisconnect callbacks when reconnect started during wait, got %d", got)
		}
	})
}
