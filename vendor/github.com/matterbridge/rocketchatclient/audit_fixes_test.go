package rocketchatclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func newAuditTestDDPClient(t *testing.T, srvURL string, eventBuf int) *Client {
	t.Helper()

	cache, err := newStateCache(64, 64, 64)
	if err != nil {
		t.Fatal(err)
	}

	rootLogger, rootAPILogger := newLoggers()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	wsURL := "ws" + strings.TrimPrefix(srvURL, "http") + "/websocket"
	c := &Client{
		httpURL:         srvURL,
		wsURL:           wsURL,
		opts:            defaultOptions(),
		ctx:             ctx,
		cancel:          cancel,
		rootLogger:      rootLogger,
		logger:          rootLogger.WithField("prefix", "test"),
		rootAPILogger:   rootAPILogger,
		apiLogger:       rootAPILogger.WithField("prefix", "test-api"),
		httpClient:      &http.Client{Timeout: 5 * time.Second},
		cache:           cache,
		eventCh:         make(chan ddpEvent, eventBuf),
		roomDeleteSubs:  make(map[string]string),
		roomTypingSubs:  make(map[string]string),
		roomSubInFlight: make(map[string]struct{}),
	}

	c.authMu.Lock()
	c.userID = "uMe"
	c.authToken = "secret-token"
	c.authMu.Unlock()

	return c
}

func serveAuditDDP(w http.ResponseWriter, r *http.Request, onWS func(*websocket.Conn)) {
	upgrader := websocket.Upgrader{}

	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()

	if onWS != nil {
		onWS(ws)
	}

	for {
		_, raw, readErr := ws.ReadMessage()
		if readErr != nil {
			return
		}

		var frame struct {
			Msg string `json:"msg"`
			ID  string `json:"id"`
		}

		if json.Unmarshal(raw, &frame) != nil {
			continue
		}

		switch frame.Msg {
		case "connect":
			_ = ws.WriteJSON(map[string]any{"msg": "connected", "session": "s-audit"})
		case "method":
			_ = ws.WriteJSON(map[string]any{"msg": "result", "id": frame.ID, "result": map[string]any{"id": "uMe"}})
		case "sub":
			_ = ws.WriteJSON(map[string]any{"msg": "ready", "subs": []string{frame.ID}})
		case "ping":
			_ = ws.WriteJSON(map[string]any{"msg": "pong", "id": frame.ID})
		}
	}
}

func TestConnectOnceDropDuringReconnectSyncReturnsNotConnected(t *testing.T) {
	var (
		wsMu     sync.Mutex
		activeWS *websocket.Conn
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/websocket" {
			serveAuditDDP(w, r, func(ws *websocket.Conn) {
				wsMu.Lock()
				activeWS = ws
				wsMu.Unlock()
			})

			return
		}

		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api/v1/subscriptions.get":
			// Drop the WebSocket while syncAfterReconnect is running.
			wsMu.Lock()
			ws := activeWS
			wsMu.Unlock()

			if ws != nil {
				_ = ws.Close()
			}

			// Wait briefly so client readLoop closes conn.closed before sync returns.
			time.Sleep(50 * time.Millisecond)

			_, _ = w.Write([]byte(`{"success":true,"update":[]}`))
		case "/api/v1/rooms.get":
			_, _ = w.Write([]byte(`{"success":true,"update":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	c := newAuditTestDDPClient(t, srv.URL, 16)
	prevSyncNS := time.Now().Add(-2 * time.Minute).UnixNano()
	prevDiscNS := time.Now().Add(-time.Minute).UnixNano()

	c.ready.Store(true)
	c.lastSync.Store(prevSyncNS)
	c.lastDisconnect.Store(prevDiscNS)

	wasConnected, err := c.connectOnce(t.Context())
	if err == nil {
		t.Fatal("expected connectOnce error when socket drops during syncAfterReconnect")
	}

	if wasConnected {
		t.Fatal("expected wasConnected=false when connection closed before finishSessionSync completed")
	}

	if c.Connected() {
		t.Fatal("expected client.Connected() to remain false")
	}

	if got := c.lastDisconnect.Load(); got != prevDiscNS {
		t.Fatalf("expected original lastDisconnect %d to be preserved, got %d", prevDiscNS, got)
	}

	if got := c.lastSync.Load(); got != prevSyncNS {
		t.Fatalf("expected original lastSync %d to be preserved, got %d", prevSyncNS, got)
	}
}

func TestConnectOnceDropWhileEnqueuingReadyResetsState(t *testing.T) {
	wsCh := make(chan *websocket.Conn, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/websocket" {
			serveAuditDDP(w, r, func(ws *websocket.Conn) {
				select {
				case wsCh <- ws:
				default:
				}
			})

			return
		}

		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api/v1/subscriptions.get", "/api/v1/rooms.get", "/api/v1/users.list":
			_, _ = w.Write([]byte(`{"success":true,"update":[],"total":0,"users":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	// Buffer size 1, pre-filled so emitReadyOrReconnect blocks on eventCh until ws closes.
	c := newAuditTestDDPClient(t, srv.URL, 1)
	c.eventCh <- ddpEvent{kind: ddpEventSyncStart}

	go func() {
		ws := <-wsCh

		// Wait until emitReadyOrReconnect marks ready=true and blocks on full eventCh.
		deadline := time.Now().Add(3 * time.Second)
		for !c.ready.Load() && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}

		_ = ws.Close()
	}()

	wasConnected, err := c.connectOnce(t.Context())
	if err == nil {
		t.Fatal("expected connectOnce error when socket closes while enqueuing Ready")
	}

	if wasConnected {
		t.Fatal("expected wasConnected=false when Ready could not be enqueued before close")
	}

	if c.Connected() {
		t.Fatal("expected client.Connected() to be false after failed Ready enqueue")
	}

	if c.ready.Load() {
		t.Fatal("expected client.ready to be reset to false after failed Ready enqueue")
	}
}
