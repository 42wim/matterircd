package rocketchatclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/sirupsen/logrus"
)

type noopHandler struct {
	readyCh chan struct{}
}

func (h *noopHandler) Ready() {
	select {
	case h.readyCh <- struct{}{}:
	default:
	}
}

func (*noopHandler) OnMessage(*Message)               {}
func (*noopHandler) OnEdit(*Message)                  {}
func (*noopHandler) OnDelete(string, string)          {}
func (*noopHandler) OnReaction(*ReactionEvent)        {}
func (*noopHandler) OnRoomChange(*Room)               {}
func (*noopHandler) OnRoomRemove(string)              {}
func (*noopHandler) OnMember(*MemberEvent)            {}
func (*noopHandler) OnPresence(string, string)        {}
func (*noopHandler) OnUserChange(*User)               {}
func (*noopHandler) OnSyncState(string, bool, string) {}

func serveMockDDPForTest(w http.ResponseWriter, r *http.Request, onConn func(*websocket.Conn)) {
	upgrader := websocket.Upgrader{}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	if onConn != nil {
		onConn(conn)
	}

	for {
		_, raw, readErr := conn.ReadMessage()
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
			_ = conn.WriteJSON(map[string]any{"msg": "connected", "session": "s1"})
		case "method":
			_ = conn.WriteJSON(map[string]any{"msg": "result", "id": frame.ID, "result": map[string]any{"id": "uMe"}})
		case "sub":
			_ = conn.WriteJSON(map[string]any{"msg": "ready", "subs": []string{frame.ID}})
		case "ping":
			_ = conn.WriteJSON(map[string]any{"msg": "pong", "id": frame.ID})
		}
	}
}

func TestWithTimeoutLogOptionsAndPing(t *testing.T) {
	var (
		meCalls atomic.Int32
		failMe  atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/websocket" {
			serveMockDDPForTest(w, r, nil)

			return
		}

		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api/v1/me":
			meCalls.Add(1)

			if failMe.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"success":false,"error":"down"}`))

				return
			}

			_ = json.NewEncoder(w).Encode(map[string]any{
				"_id":      "uMe",
				"username": "me",
				"active":   true,
				"success":  true,
			})
		case "/api/v1/subscriptions.get", "/api/v1/rooms.get":
			_, _ = w.Write([]byte(`{"success":true,"update":[]}`))
		case "/api/v1/users.list":
			_, _ = w.Write([]byte(`{"success":true,"total":0,"users":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	h := &noopHandler{readyCh: make(chan struct{}, 1)}

	c, err := New(
		t.Context(),
		Credentials{Server: srv.URL, Token: "uMe:secret"}, //nolint:gosec // mock token in test
		h,
		WithTimeout(17*time.Second),
		WithLogLevel("debug"),
		WithLogAPICalls("trace"),
	)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	t.Cleanup(c.Logout)

	if c.httpClient.Timeout != 17*time.Second {
		t.Fatalf("expected httpClient.Timeout 17s, got %s", c.httpClient.Timeout)
	}

	if c.rootLogger.GetLevel() != logrus.DebugLevel {
		t.Fatalf("expected rootLogger debug level, got %s", c.rootLogger.GetLevel())
	}

	if c.rootAPILogger.GetLevel() != logrus.TraceLevel {
		t.Fatalf("expected rootAPILogger trace level, got %s", c.rootAPILogger.GetLevel())
	}

	before := meCalls.Load()

	err = c.Ping(t.Context())
	if err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	if meCalls.Load() != before+1 {
		t.Fatalf("expected Ping to call /api/v1/me once, calls delta=%d", meCalls.Load()-before)
	}

	failMe.Store(true)

	err = c.Ping(t.Context())
	if err == nil {
		t.Fatal("expected Ping error when /api/v1/me fails")
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	err = c.Ping(canceledCtx)
	if err == nil {
		t.Fatal("expected Ping error on canceled ctx")
	}
}

func TestTransientDisconnectInvokesOnDisconnect(t *testing.T) {
	connCh := make(chan *websocket.Conn, 4)
	disconnectCh := make(chan error, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/websocket" {
			serveMockDDPForTest(w, r, func(conn *websocket.Conn) {
				select {
				case connCh <- conn:
				default:
				}
			})

			return
		}

		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api/v1/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"_id": "uMe", "username": "me", "active": true, "success": true})
		case "/api/v1/subscriptions.get", "/api/v1/rooms.get":
			_, _ = w.Write([]byte(`{"success":true,"update":[]}`))
		case "/api/v1/users.list":
			_, _ = w.Write([]byte(`{"success":true,"total":0,"users":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	h := &noopHandler{readyCh: make(chan struct{}, 1)}

	c, err := New(
		t.Context(),
		Credentials{Server: srv.URL, Token: "uMe:secret"}, //nolint:gosec // mock token in test
		h,
		WithOnDisconnect(func(err error) {
			select {
			case disconnectCh <- err:
			default:
			}
		}),
	)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	t.Cleanup(c.Logout)

	select {
	case <-h.readyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Ready")
	}

	firstConn := <-connCh
	_ = firstConn.Close()

	select {
	case discErr := <-disconnectCh:
		if discErr == nil {
			t.Fatal("expected non-nil transient disconnect error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected onDisconnect to fire on transient DDP disconnect")
	}
}
