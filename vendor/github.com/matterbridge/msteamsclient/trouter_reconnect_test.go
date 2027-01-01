package msteamsclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func runTrouterKeepaliveTickTest(t *testing.T, ttlOffset time.Duration, advances ...time.Duration) error {
	t.Helper()

	pingSeen := make(chan struct{}, len(advances))
	conn := dialTestTrouterWSWithHandler(t, func(srvConn *websocket.Conn) {
		for {
			_, _, err := srvConn.ReadMessage()
			if err != nil {
				return
			}

			select {
			case pingSeen <- struct{}{}:
			default:
			}
		}
	})

	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	started := make(chan struct{})

	var (
		clockMu sync.Mutex
		once    sync.Once
		now     = base
	)

	nowFn := func() time.Time {
		clockMu.Lock()
		cur := now
		clockMu.Unlock()

		once.Do(func() { close(started) })

		return cur
	}

	sess := &trouterSession{
		wsConn:       conn,
		heartbeatSec: 30,
		expiresAt:    base.Add(ttlOffset),
		useRegistrar: true,
	}

	c := New(Credentials{})
	c.wsConn = conn
	c.activeSess = sess
	c.wsConnected.Store(true)

	hbCh := make(chan time.Time)
	done := make(chan struct{})

	go func() {
		defer close(done)

		c.runTrouterKeepaliveLoop(t.Context(), sess, hbCh, nowFn, 30*time.Second)
	}()

	<-started

	for i, step := range advances {
		clockMu.Lock()
		now = now.Add(step)
		tickTime := now
		clockMu.Unlock()

		hbCh <- tickTime

		if i < len(advances)-1 {
			select {
			case <-pingSeen:
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for heartbeat %d ping frame", i+1)
			}
		}
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for keepalive loop to exit")
	}

	c.wsMu.Lock()
	activeConn := c.wsConn
	c.wsMu.Unlock()

	if activeConn != nil || c.wsConnected.Load() {
		t.Fatalf("expected keepalive loop to close active socket, wsConn=%v wsConnected=%v", activeConn != nil, c.wsConnected.Load())
	}

	return resolveTrouterReadError(sess, &net.OpError{Op: "read", Err: net.ErrClosed})
}

func TestTrouterKeepaliveTTLRolloverAndSuspendGuard(t *testing.T) {
	t.Run("normal tick hitting TTL tags ErrRoutineReconnect", func(t *testing.T) {
		resolved := runTrouterKeepaliveTickTest(t, 10*time.Second, 15*time.Second)
		if !errors.Is(resolved, ErrRoutineReconnect) {
			t.Fatalf("expected ErrRoutineReconnect on TTL rollover, got %v", resolved)
		}
	})

	t.Run("TTL expiry after wall-clock suspend jump is not tagged routine", func(t *testing.T) {
		resolved := runTrouterKeepaliveTickTest(t, time.Hour, 2*time.Hour)
		if errors.Is(resolved, ErrRoutineReconnect) || !errors.Is(resolved, errSuspendResume) {
			t.Fatalf("expected non-routine errSuspendResume after suspend jump, got %v", resolved)
		}
	})

	t.Run("suspend jump latched before TTL expiry keeps subsequent TTL close non-routine", func(t *testing.T) {
		// Tick 1: 5m suspend jump while 10s of TTL remain; Tick 2: normal 20s delta crosses TTL.
		resolved := runTrouterKeepaliveTickTest(t, 5*time.Minute+10*time.Second, 5*time.Minute, 20*time.Second)
		if errors.Is(resolved, ErrRoutineReconnect) || !errors.Is(resolved, errSuspendResume) {
			t.Fatalf("expected latched suspend to keep later TTL close non-routine, got %v", resolved)
		}
	})

	t.Run("closeSessionWS does not tag cause after suspend watchdog already claimed socket", func(t *testing.T) {
		conn := dialTestTrouterWSWithHandler(t, func(srvConn *websocket.Conn) {
			for {
				_, _, err := srvConn.ReadMessage()
				if err != nil {
					return
				}
			}
		})

		sess := &trouterSession{wsConn: conn}

		c := New(Credentials{})
		c.wsConn = conn
		c.activeSess = sess
		c.wsConnected.Store(true)

		claimed := c.claimSuspendWS()
		if claimed != conn {
			t.Fatalf("expected claimSuspendWS to return active conn, got %v", claimed)
		}

		if c.closeSessionWS(sess, ErrRoutineReconnect) {
			t.Fatal("expected closeSessionWS to return false after socket was already claimed")
		}

		resolved := resolveTrouterReadError(sess, net.ErrClosed)
		if errors.Is(resolved, ErrRoutineReconnect) || !errors.Is(resolved, errSuspendResume) {
			t.Fatalf("expected errSuspendResume after suspend claim, got %v", resolved)
		}
	})
}

func TestTrouterResolveReadErrorPrecedence(t *testing.T) {
	t.Run("racing TTL closeCause never overwrites genuine non-ErrClosed read errors", func(t *testing.T) {
		sess := &trouterSession{}
		routineCause := ErrRoutineReconnect
		sess.closeCause.Store(&routineCause)

		for _, genuine := range []error{
			&websocket.CloseError{Code: websocket.CloseAbnormalClosure, Text: "unexpected EOF"},
			io.EOF,
			context.DeadlineExceeded,
		} {
			resolved := resolveTrouterReadError(sess, genuine)
			if errors.Is(resolved, ErrRoutineReconnect) || !errors.Is(resolved, genuine) {
				t.Fatalf("expected genuine error %v to be preserved, got %v", genuine, resolved)
			}
		}

		// Local net.ErrClosed substitutes the recorded TTL closeCause.
		resolved := resolveTrouterReadError(sess, &net.OpError{Op: "read", Err: net.ErrClosed})
		if !errors.Is(resolved, ErrRoutineReconnect) {
			t.Fatalf("expected net.ErrClosed to substitute closeCause, got %v", resolved)
		}
	})

	t.Run("watchdog suspend prevents buffered 1001, 1012, and Socket.IO 0 closes from being routine", func(t *testing.T) {
		conn := dialTestTrouterWSWithHandler(t, func(srvConn *websocket.Conn) {
			for {
				_, _, err := srvConn.ReadMessage()
				if err != nil {
					return
				}
			}
		})

		sess := &trouterSession{wsConn: conn}

		c := New(Credentials{})
		c.wsConn = conn
		c.activeSess = sess
		c.wsConnected.Store(true)

		if claimed := c.claimSuspendWS(); claimed != conn {
			t.Fatalf("expected claimSuspendWS to claim active conn, got %v", claimed)
		}

		for _, buffered := range []error{
			&websocket.CloseError{Code: websocket.CloseGoingAway, Text: "going away"},
			&websocket.CloseError{Code: websocket.CloseServiceRestart, Text: "service restart"},
			errTrouterServerDisconnect,
		} {
			resolved := resolveTrouterReadError(sess, buffered)
			if errors.Is(resolved, ErrRoutineReconnect) {
				t.Fatalf("watchdog suspend must prevent %v from being classified routine, got %v", buffered, resolved)
			}
		}
	})
}

func TestTrouterRoutineReconnectClassification(t *testing.T) {
	t.Run("Socket.IO packet 0 returns ErrRoutineReconnect", func(t *testing.T) {
		conn := dialTestTrouterWSWithHandler(t, func(srvConn *websocket.Conn) {
			_ = srvConn.WriteMessage(websocket.TextMessage, []byte("0::"))
		})

		c := New(Credentials{})
		sess := &trouterSession{wsConn: conn, heartbeatSec: 30}

		err := c.readTrouterLoop(t.Context(), sess)
		err = resolveTrouterReadError(sess, err)

		if !errors.Is(err, ErrRoutineReconnect) {
			t.Fatalf("expected ErrRoutineReconnect for Socket.IO disconnect packet 0, got %v", err)
		}
	})

	t.Run("clean Going Away and Service Restart WS closes wrap ErrRoutineReconnect", func(t *testing.T) {
		for _, code := range []int{websocket.CloseGoingAway, websocket.CloseServiceRestart} {
			conn := dialTestTrouterWSWithHandler(t, func(srvConn *websocket.Conn) {
				_ = srvConn.WriteControl(
					websocket.CloseMessage,
					websocket.FormatCloseMessage(code, "edge recycle"),
					time.Now().Add(time.Second),
				)
			})

			c := New(Credentials{})
			sess := &trouterSession{wsConn: conn, heartbeatSec: 30}

			err := c.readTrouterLoop(t.Context(), sess)
			err = resolveTrouterReadError(sess, err)

			if !errors.Is(err, ErrRoutineReconnect) {
				t.Fatalf("close code %d: expected ErrRoutineReconnect, got %v", code, err)
			}

			closeErr, ok := errors.AsType[*websocket.CloseError](err)
			if !ok || closeErr.Code != code {
				t.Fatalf("close code %d: expected wrapped *websocket.CloseError, got %v", code, err)
			}
		}
	})

	t.Run("abnormal close and generic errors are not tagged routine", func(t *testing.T) {
		abrupt := &websocket.CloseError{Code: websocket.CloseAbnormalClosure, Text: "unexpected EOF"}
		if errors.Is(resolveTrouterReadError(nil, abrupt), ErrRoutineReconnect) {
			t.Fatal("CloseAbnormalClosure must not be classified as ErrRoutineReconnect")
		}

		if errors.Is(resolveTrouterReadError(nil, errors.New("read timeout")), ErrRoutineReconnect) {
			t.Fatal("generic error must not be classified as ErrRoutineReconnect")
		}

		if resolveTrouterReadError(nil, nil) != nil {
			t.Fatal("expected nil error to remain nil")
		}
	})
}

func newRoutineTrouterTestServer(t *testing.T, closeConn func(*websocket.Conn)) *httptest.Server {
	t.Helper()

	var srvURL string

	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/v4/a"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ccid":     "ccid-1",
				"socketio": srvURL,
				"surl":     srvURL,
				"ttl":      "43200",
			})
		case strings.HasPrefix(r.URL.Path, "/socket.io/1/websocket/"):
			ws, upErr := upgrader.Upgrade(w, r, nil)
			if upErr != nil {
				return
			}
			defer ws.Close()

			closeConn(ws)
		case strings.HasPrefix(r.URL.Path, "/socket.io/1/"):
			_, _ = w.Write([]byte("sid123:60:60:websocket"))
		case strings.Contains(r.URL.Path, "/endpoints"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"ep-1"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	srvURL = srv.URL

	return srv
}

func assertRoutineDisconnectedEvent(t *testing.T, msgCh <-chan *Message) {
	t.Helper()

	foundDisc := false

	for len(msgCh) > 0 {
		msg := <-msgCh
		if msg.Type == EventDisconnected {
			foundDisc = true

			if !errors.Is(msg.Err, ErrRoutineReconnect) {
				t.Fatalf("expected EventDisconnected ErrRoutineReconnect, got %v", msg.Err)
			}
		}
	}

	if !foundDisc {
		t.Fatal("expected EventDisconnected on MessageChan")
	}
}

func TestRunTrouterSessionRoutineDisconnectDelivery(t *testing.T) {
	cases := []struct {
		name      string
		closeConn func(*websocket.Conn)
	}{
		{
			name: "Socket.IO disconnect packet 0",
			closeConn: func(ws *websocket.Conn) {
				_ = ws.WriteMessage(websocket.TextMessage, []byte("0::"))
			},
		},
		{
			name: "WS 1001 Going Away",
			closeConn: func(ws *websocket.Conn) {
				_ = ws.WriteControl(
					websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseGoingAway, "edge drain"),
					time.Now().Add(time.Second),
				)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newRoutineTrouterTestServer(t, tc.closeConn)

			c := newAuditAuthClient(t, srv.URL, "")
			c.connected.Store(true)
			c.authMu.Lock()
			c.tokenState.Endpoints.Trouter = srv.URL
			c.authMu.Unlock()

			discCh := make(chan error, 1)
			c.OnWsDisconnect = func(err error) {
				discCh <- err
			}

			err := c.runTrouterSession(t.Context(), false)
			c.wg.Wait()

			if !errors.Is(err, ErrRoutineReconnect) {
				t.Fatalf("expected runTrouterSession to return ErrRoutineReconnect, got %v", err)
			}

			select {
			case cbErr := <-discCh:
				if !errors.Is(cbErr, ErrRoutineReconnect) {
					t.Fatalf("expected OnWsDisconnect ErrRoutineReconnect, got %v", cbErr)
				}
			default:
				t.Fatal("expected OnWsDisconnect callback to be invoked")
			}

			assertRoutineDisconnectedEvent(t, c.MessageChan)
		})
	}
}
