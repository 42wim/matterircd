package rocketchatclient

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/sirupsen/logrus"
)

func newTestClient(httpURL string) (*Client, *bytes.Buffer, *bytes.Buffer) {
	rootLogger, rootAPILogger := newLoggers()

	var (
		logBuf    bytes.Buffer
		apiLogBuf bytes.Buffer
	)

	rootLogger.SetOutput(&logBuf)
	rootAPILogger.SetOutput(&apiLogBuf)

	c := &Client{
		httpURL:       httpURL,
		rootLogger:    rootLogger,
		logger:        rootLogger.WithFields(logrus.Fields{"prefix": "rocketchatclient"}),
		rootAPILogger: rootAPILogger,
		apiLogger:     rootAPILogger.WithFields(logrus.Fields{"prefix": "rocketchatclient: API"}),
		userID:        "u1",
		authToken:     "tok1",
		httpClient: &http.Client{
			Timeout:   5 * time.Second,
			Transport: newAPILogTransport(http.DefaultTransport, rootAPILogger.WithFields(logrus.Fields{"prefix": "rocketchatclient: API"})),
		},
	}

	return c, &logBuf, &apiLogBuf
}

func TestHttpPingAndAPILogging(t *testing.T) {
	var (
		meCalls atomic.Int32
		fail    atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/me" {
			http.NotFound(w, r)

			return
		}

		meCalls.Add(1)

		if fail.Load() {
			w.WriteHeader(http.StatusForbidden)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"_id":"u1","username":"alice"}`))
	}))
	defer srv.Close()

	c, _, apiLogBuf := newTestClient(srv.URL)
	c.SetLogAPICalls("warn")

	err := c.HttpPing(t.Context())
	if err != nil {
		t.Fatalf("HttpPing failed: %v", err)
	}

	err = c.Ping(t.Context())
	if err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	if got := meCalls.Load(); got != 2 {
		t.Fatalf("expected 2 /api/v1/me calls, got %d", got)
	}

	if !strings.Contains(apiLogBuf.String(), "GET /api/v1/me: 200") {
		t.Fatalf("expected REST API log entry, got %q", apiLogBuf.String())
	}

	fail.Store(true)

	err = c.HttpPing(t.Context())
	if err == nil {
		t.Fatal("expected HttpPing to fail on HTTP 403")
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	err = c.HttpPing(canceledCtx)
	if err == nil {
		t.Fatal("expected HttpPing to fail with canceled context")
	}
}

type mockDDPServerState struct {
	omitPongID      atomic.Bool
	dropPong        atomic.Bool
	closeOnReq      atomic.Bool
	sendStalePongID atomic.Bool
}

func startMockDDPServer(t *testing.T, state *mockDDPServerState) *httptest.Server {
	t.Helper()

	upgrader := websocket.Upgrader{
		CheckOrigin: func(*http.Request) bool { return true },
	}

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()

		serveMockDDPConn(ws, state)
	}))
}

func serveMockDDPConn(ws *websocket.Conn, state *mockDDPServerState) {
	for {
		_, data, readErr := ws.ReadMessage()
		if readErr != nil {
			return
		}

		var env map[string]any

		unmarshalErr := json.Unmarshal(data, &env)
		if unmarshalErr != nil || env["msg"] != "ping" {
			continue
		}

		if state.closeOnReq.Load() {
			return
		}

		if state.sendStalePongID.Swap(false) {
			_ = ws.WriteJSON(map[string]string{"msg": "pong", "id": "stale-ping-id"})
		}

		if state.dropPong.Load() {
			continue
		}

		resp := map[string]string{"msg": "pong"}

		if !state.omitPongID.Load() {
			if id, ok := env["id"].(string); ok {
				resp["id"] = id
			}
		}

		_ = ws.WriteJSON(resp)
	}
}

func TestWsPingAndDDPFrameLogging(t *testing.T) {
	state := &mockDDPServerState{}

	srv := startMockDDPServer(t, state)
	defer srv.Close()

	c, logBuf, _ := newTestClient(srv.URL)
	c.SetLogLevel("trace")

	// Disconnected client fails fast.
	err := c.WsPing(t.Context())
	if err == nil {
		t.Fatal("expected WsPing error when disconnected")
	}

	dialURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	ws, resp, err := websocket.DefaultDialer.Dial(dialURL, nil)
	if err != nil {
		t.Fatalf("dial mock DDP server: %v", err)
	}

	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	conn := newDDPConn(ws)
	conn.synced.Store(true)
	c.setActiveConn(conn)
	c.connected.Store(true)

	loopCtx, loopCancel := context.WithCancel(t.Context())

	conn.wg.Add(2)

	go c.readLoop(loopCtx, conn)
	go c.writeLoop(loopCtx, conn)

	defer func() {
		loopCancel()
		conn.close()
		conn.wg.Wait()
	}()

	// Matching pong ID succeeds.
	err = c.WsPing(t.Context())
	if err != nil {
		t.Fatalf("WsPing with matching ID failed: %v", err)
	}

	// Unmatched non-empty pong ID must not falsely resolve an active WsPing waiter.
	state.sendStalePongID.Store(true)
	state.dropPong.Store(true)

	staleCtx, staleCancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	err = c.WsPing(staleCtx)

	staleCancel()

	if err == nil {
		t.Fatal("expected WsPing to ignore stale non-matching pong ID and time out")
	}

	state.dropPong.Store(false)

	// Pong without ID still resolves waiting pings.
	state.omitPongID.Store(true)

	err = c.WsPing(t.Context())
	if err != nil {
		t.Fatalf("WsPing without pong ID failed: %v", err)
	}

	// Verify DDP trace logging records send/recv frames without leaking secret params.
	_ = conn.sendRaw(t.Context(), map[string]any{
		"msg":    "method",
		"id":     "auth-1",
		"method": "login",
		"params": []any{map[string]string{"resume": "super-secret-resume-token"}},
	})

	// Timeout cleans up waiter and returns DeadlineExceeded.
	state.dropPong.Store(true)

	timeoutCtx, timeoutCancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	err = c.WsPing(timeoutCtx)

	timeoutCancel()

	if err == nil {
		t.Fatal("expected WsPing timeout error when server drops pong")
	}

	conn.waitersMu.Lock()
	remainingWaiters := len(conn.pingWaiters)
	conn.waitersMu.Unlock()

	if remainingWaiters != 0 {
		t.Fatalf("expected 0 remaining pingWaiters after timeout, got %d", remainingWaiters)
	}

	// Closing WebSocket mid-ping fails fast.
	state.dropPong.Store(false)
	state.closeOnReq.Store(true)

	failCtx, failCancel := context.WithTimeout(t.Context(), 2*time.Second)
	err = c.WsPing(failCtx)

	failCancel()

	if err == nil {
		t.Fatal("expected WsPing error when websocket closes mid-ping")
	}

	conn.wg.Wait()

	logs := logBuf.String()
	if !strings.Contains(logs, "ddp send: msg=ping") || !strings.Contains(logs, "ddp recv: msg=pong") {
		t.Fatalf("expected DDP send/recv trace logs, got %q", logs)
	}

	if strings.Contains(logs, "super-secret-resume-token") {
		t.Fatalf("DDP trace logs leaked secret resume token: %q", logs)
	}
}
