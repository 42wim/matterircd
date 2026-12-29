package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/matterbridge/matterclient"
	"github.com/mattermost/mattermost/server/public/model"
	"github.com/stretchr/testify/assert"
)

const (
	testSelfUserID   = "userid00000000000000000001"
	testSelfUserJSON = `{"id":"userid00000000000000000001","username":"alice"}`
	testUsersMePath  = "/api/v4/users/me"
)

func startMockMMServer(t *testing.T, httpHandler http.Handler) (*httptest.Server, <-chan model.WebSocketRequest) {
	t.Helper()

	wsReqs := make(chan model.WebSocketRequest, 128)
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

func newConnectedMattermost(t *testing.T, httpHandler http.Handler) (*Mattermost, <-chan model.WebSocketRequest) {
	t.Helper()

	srv, wsReqs := startMockMMServer(t, httpHandler)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	wsClient, err := model.NewWebSocketClient4(wsURL, "test-token")
	if err != nil {
		t.Fatalf("NewWebSocketClient4 failed: %v", err)
	}

	wsClient.Listen()
	t.Cleanup(func() {
		_ = wsClient.Conn.Close()
		wsClient.Close()

		for range wsClient.EventChannel {
		}

		for range wsClient.ResponseChannel {
		}
	})

	// Drain initial authentication_challenge sent by NewWebSocketClient4.
	select {
	case req := <-wsReqs:
		assert.Equal(t, string(model.WebsocketAuthenticationChallenge), req.Action)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for authentication_challenge")
	}

	mc := matterclient.New("alice", "pass", "team", strings.TrimPrefix(srv.URL, "http://"), "")
	mc.NoTLS = true
	mc.Client = model.NewAPIv4Client(srv.URL)
	mc.Client.SetToken("test-token")
	mc.User = &model.User{Id: testSelfUserID, Username: "alice"}
	mc.WsClient = wsClient
	mc.WsConnected = true

	m := &Mattermost{mc: mc}
	m.connected.Store(true)

	return m, wsReqs
}

func TestRefreshActivityNilClient(t *testing.T) {
	m := &Mattermost{}

	err := m.RefreshActivity(t.Context())
	assert.Error(t, err)
}

func assertUniqueWsFrames(t *testing.T, wsReqs <-chan model.WebSocketRequest, total, wantActive int) {
	t.Helper()

	seenSeq := make(map[int64]bool, total)
	activeCount := 0

	for range total {
		select {
		case req := <-wsReqs:
			assert.False(t, seenSeq[req.Seq], "duplicate websocket sequence %d", req.Seq)
			seenSeq[req.Seq] = true

			if req.Action == "user_update_active_status" {
				activeCount++

				assert.Equal(t, true, req.Data["user_is_active"])
				assert.Equal(t, false, req.Data["manual"])
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for websocket frames (got %d/%d)", len(seenSeq), total)
		}
	}

	assert.Equal(t, wantActive, activeCount)
}

func TestRefreshActivityAndConcurrentWsSends(t *testing.T) {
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
			_, _ = w.Write([]byte(testSelfUserJSON))

			return
		}

		http.NotFound(w, r)
	})

	m, wsReqs := newConnectedMattermost(t, handler)

	const workers = 12

	var wg sync.WaitGroup

	for i := range workers {
		wg.Go(func() {
			switch i % 3 {
			case 0:
				err := m.RefreshActivity(t.Context())
				if err != nil {
					t.Errorf("RefreshActivity failed: %v", err)
				}
			case 1:
				err := m.mc.WsSendTyping(fmt.Sprintf("chan%d", i), "")
				if err != nil {
					t.Errorf("WsSendTyping failed: %v", err)
				}
			default:
				m.mc.WsGetStatuses()
			}
		})
	}

	wg.Wait()

	assertUniqueWsFrames(t, wsReqs, workers, workers/3)
	assert.Equal(t, int32(workers/3), meCalls.Load())
	assert.False(t, sawIfNone.Load())
}

func TestRefreshActivityRespectsContextCancel(t *testing.T) {
	blockCh := make(chan struct{})
	defer close(blockCh)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == testUsersMePath {
			select {
			case <-blockCh:
			case <-r.Context().Done():
			}

			return
		}

		http.NotFound(w, r)
	})

	m, _ := newConnectedMattermost(t, handler)

	// Pre-canceled context returns immediately before sending WS or HTTP requests.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	err := m.RefreshActivity(canceledCtx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Context timeout aborts a stalled GetMe call promptly.
	timeoutCtx, timeoutCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer timeoutCancel()

	err = m.RefreshActivity(timeoutCtx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
}

func TestUpdateStatusSelfUserConcurrentSafe(t *testing.T) {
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

			_, _ = w.Write([]byte(testSelfUserJSON))
		default:
			http.NotFound(w, r)
		}
	})

	m, _ := newConnectedMattermost(t, handler)

	var wg sync.WaitGroup

	wg.Go(func() {
		for range 10 {
			m.mc.Lock()
			m.mc.User = &model.User{Id: testSelfUserID, Username: "alice"}
			m.mc.Unlock()
		}
	})

	wg.Go(func() {
		for range 5 {
			err := m.mc.UpdateStatus(t.Context(), testSelfUserID, model.StatusOnline)
			if err != nil {
				t.Errorf("UpdateStatus failed: %v", err)
			}
		}
	})

	wg.Wait()

	assert.Equal(t, int32(5), meCalls.Load())
}
