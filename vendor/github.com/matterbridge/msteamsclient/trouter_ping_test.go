package msteamsclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestTrouterHeartbeatAndReadDeadline(t *testing.T) {
	cases := []struct {
		heartbeatSec int
		wantHB       time.Duration
		wantRead     time.Duration
	}{
		{heartbeatSec: 0, wantHB: 15 * time.Second, wantRead: 45 * time.Second},
		{heartbeatSec: 10, wantHB: 15 * time.Second, wantRead: 45 * time.Second},
		{heartbeatSec: 30, wantHB: 15 * time.Second, wantRead: 45 * time.Second},
		{heartbeatSec: 60, wantHB: 30 * time.Second, wantRead: 75 * time.Second},
		{heartbeatSec: 90, wantHB: 30 * time.Second, wantRead: 75 * time.Second},
		{heartbeatSec: 180, wantHB: 30 * time.Second, wantRead: 75 * time.Second},
	}

	for _, tc := range cases {
		if got := trouterHeartbeatInterval(tc.heartbeatSec); got != tc.wantHB {
			t.Fatalf("trouterHeartbeatInterval(%d) = %s, want %s", tc.heartbeatSec, got, tc.wantHB)
		}

		if got := trouterReadDeadline(tc.heartbeatSec); got != tc.wantRead {
			t.Fatalf("trouterReadDeadline(%d) = %s, want %s", tc.heartbeatSec, got, tc.wantRead)
		}
	}
}

func dialTestTrouterWSWithHandler(t *testing.T, handler func(conn *websocket.Conn)) *websocket.Conn {
	t.Helper()

	upgrader := websocket.Upgrader{
		CheckOrigin: func(*http.Request) bool { return true },
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		handler(conn)
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	conn, resp, err := websocket.DefaultDialer.DialContext(t.Context(), wsURL, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if err != nil {
		t.Fatalf("dial test websocket: %v", err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	return conn
}

func parseSocketIOPingID(frame string) (string, bool) {
	parts := strings.SplitN(frame, ":", 4)
	if len(parts) != 4 || parts[0] != "5" || !strings.Contains(parts[3], `"name":"ping"`) {
		return "", false
	}

	return strings.TrimSuffix(parts[1], "+"), true
}

func TestWsPingRoundTripAndAckFormats(t *testing.T) {
	// Server replies to first ping with "6:::<id>" and second with "6:::<id>+[]".
	conn := dialTestTrouterWSWithHandler(t, func(srvConn *websocket.Conn) {
		replyIdx := 0

		for {
			_, data, err := srvConn.ReadMessage()
			if err != nil {
				return
			}

			ackID, ok := parseSocketIOPingID(string(data))
			if !ok {
				continue
			}

			replyIdx++
			ack := "6:::" + ackID

			if replyIdx == 2 {
				ack += "+[]"
			}

			writeErr := srvConn.WriteMessage(websocket.TextMessage, []byte(ack))
			if writeErr != nil {
				return
			}
		}
	})

	c := New(Credentials{})
	c.wsConn = conn
	c.wsConnected.Store(true)

	sess := &trouterSession{wsConn: conn, heartbeatSec: 180}

	readCtx, cancelRead := context.WithCancel(t.Context())
	readDone := make(chan struct{})

	go func() {
		defer close(readDone)

		_ = c.readTrouterLoop(readCtx, sess)
	}()

	t.Cleanup(func() {
		cancelRead()
		c.closeActiveWS()
		<-readDone
	})

	err := c.WsPing(t.Context())
	if err != nil {
		t.Fatalf("first WsPing (6:::<id>) failed: %v", err)
	}

	err = c.WsPing(t.Context())
	if err != nil {
		t.Fatalf("second WsPing (6:::<id>+[]) failed: %v", err)
	}
}

func TestWsPingDisconnectCancelAndNotConnected(t *testing.T) {
	c := New(Credentials{})

	// Disconnected client fails immediately.
	err := c.WsPing(t.Context())
	if err == nil {
		t.Fatal("expected error when websocket is not connected")
	}

	// Pre-canceled context returns context error immediately.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	err = c.WsPing(canceledCtx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Server accepts ping frames without acknowledging them.
	pingReceived := make(chan struct{}, 2)
	conn := dialTestTrouterWSWithHandler(t, func(srvConn *websocket.Conn) {
		for {
			_, _, readErr := srvConn.ReadMessage()
			if readErr != nil {
				return
			}

			select {
			case pingReceived <- struct{}{}:
			default:
			}
		}
	})

	c.wsConn = conn
	c.wsConnected.Store(true)

	// In-flight WsPing honors context timeout and cleans up waiter.
	timeoutCtx, cancelTimeout := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancelTimeout()

	err = c.WsPing(timeoutCtx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}

	// Drain the first ping notification so the next wait observes the second WsPing.
	select {
	case <-pingReceived:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first WsPing frame")
	}

	// In-flight WsPing fails promptly when Trouter closes (e.g. closeWS / suspend).
	errCh := make(chan error, 1)

	go func() {
		errCh <- c.WsPing(t.Context())
	}()

	select {
	case <-pingReceived:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WsPing frame")
	}

	c.closeWS(conn)

	select {
	case pingErr := <-errCh:
		if !errors.Is(pingErr, errTrouterClosed) {
			t.Fatalf("expected errTrouterClosed, got %v", pingErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WsPing did not unblock when websocket closed")
	}

	// Session-expired client fails even if wsConnected were true.
	c.wsConn = conn
	c.wsConnected.Store(true)
	c.sessionExpired.Store(true)

	err = c.WsPing(t.Context())
	if err == nil {
		t.Fatal("expected error when session is expired")
	}
}

func TestWsPingUnblocksOnSuspendClaim(t *testing.T) {
	pingReceived := make(chan struct{}, 1)
	conn := dialTestTrouterWSWithHandler(t, func(srvConn *websocket.Conn) {
		for {
			_, _, readErr := srvConn.ReadMessage()
			if readErr != nil {
				return
			}

			select {
			case pingReceived <- struct{}{}:
			default:
			}
		}
	})

	c := New(Credentials{})
	c.wsConn = conn
	c.wsConnected.Store(true)

	errCh := make(chan error, 1)

	go func() {
		errCh <- c.WsPing(t.Context())
	}()

	select {
	case <-pingReceived:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WsPing frame before suspend claim")
	}

	claimed := c.claimSuspendWS()
	if claimed != conn {
		t.Fatalf("expected claimSuspendWS to return conn, got %#v", claimed)
	}

	select {
	case pingErr := <-errCh:
		if !errors.Is(pingErr, errTrouterClosed) {
			t.Fatalf("expected errTrouterClosed on claimSuspendWS, got %v", pingErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WsPing did not unblock when claimSuspendWS ran")
	}
}

func TestHttpPingAndPingParity(t *testing.T) {
	var hits int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/users/ME/conversations" {
			http.NotFound(w, r)

			return
		}

		hits++

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"conversations":[]}`))
	}))
	t.Cleanup(srv.Close)

	c := New(Credentials{})
	c.tokenState = TokenState{
		SkypeToken:       "skype-tok",
		SkypeTokenExpiry: time.Now().Add(time.Hour),
		Endpoints:        RegionEndpoints{ChatService: srv.URL},
	}

	err := c.HttpPing(t.Context())
	if err != nil {
		t.Fatalf("HttpPing failed: %v", err)
	}

	err = c.Ping(t.Context())
	if err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	if hits != 2 {
		t.Fatalf("expected 2 REST ping hits, got %d", hits)
	}
}
