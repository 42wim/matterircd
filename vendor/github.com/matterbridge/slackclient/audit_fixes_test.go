package slackclient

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
	"github.com/slack-go/slack"
)

func TestIsFatalRTMAuthError(t *testing.T) {
	fatalCodes := []string{
		"invalid_auth",
		"account_inactive",
		"not_authed",
		"token_revoked",
		"token_expired",
		"user_removed_from_team",
		"team_access_not_granted",
		"ekm_access_denied",
	}

	for _, code := range fatalCodes {
		if !isFatalRTMAuthError(errors.New(code)) {
			t.Errorf("expected bare %q to be fatal", code)
		}

		wrappedVal := fmt.Errorf("rtm.connect: %w", slack.SlackErrorResponse{Err: code})
		if !isFatalRTMAuthError(wrappedVal) {
			t.Errorf("expected wrapped SlackErrorResponse(%q) to be fatal", code)
		}

		wrappedPtr := fmt.Errorf("rtm.connect: %w", &slack.SlackErrorResponse{Err: code})
		if !isFatalRTMAuthError(wrappedPtr) {
			t.Errorf("expected wrapped *SlackErrorResponse(%q) to be fatal", code)
		}
	}

	if !isFatalRTMAuthError(slack.StatusCodeError{Code: http.StatusNotFound, Status: "404 Not Found"}) {
		t.Error("expected HTTP 404 StatusCodeError to be fatal")
	}

	for _, transient := range []error{
		nil,
		errors.New("internal_error"),
		fmt.Errorf("rtm.connect: %w", slack.SlackErrorResponse{Err: "ratelimited"}),
		slack.StatusCodeError{Code: http.StatusServiceUnavailable, Status: "503"},
	} {
		if isFatalRTMAuthError(transient) {
			t.Errorf("expected %v not to be classified as fatal auth error", transient)
		}
	}
}

func startControlledPongWSServer(t *testing.T, pingSeen chan<- slack.Ping, releasePong <-chan int, closeConn <-chan struct{}) string {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// Send an unrelated keepalive pong first; it must not wake WsPing waiters.
		_ = conn.WriteJSON(slack.Pong{Type: "pong", ReplyTo: 99999, Timestamp: time.Now().Unix()})

		go func() {
			for {
				select {
				case id := <-releasePong:
					_ = conn.WriteJSON(slack.Pong{Type: "pong", ReplyTo: id, Timestamp: time.Now().Unix()})
				case <-closeConn:
					_ = conn.Close()

					return
				}
			}
		}()

		for {
			_, data, readErr := conn.ReadMessage()
			if readErr != nil {
				return
			}

			var p slack.Ping

			unmarshalErr := json.Unmarshal(data, &p)
			if unmarshalErr == nil && p.Type == "ping" {
				pingSeen <- p
			}
		}
	}))
	t.Cleanup(srv.Close)

	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func waitForConnectedEvent(t *testing.T, ch <-chan slack.RTMEvent) {
	t.Helper()

	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()

	for {
		select {
		case ev := <-ch:
			if _, ok := ev.Data.(*slack.ConnectedEvent); ok {
				return
			}
		case <-timer.C:
			t.Fatal("timed out waiting for ConnectedEvent")
		}
	}
}

func TestSlackRTMPingWaitersKeyedByReplyToAndFailedOnDisconnect(t *testing.T) {
	pingSeen := make(chan slack.Ping, 4)
	releasePong := make(chan int, 4)
	closeConn := make(chan struct{})

	wsURL := startControlledPongWSServer(t, pingSeen, releasePong, closeConn)

	rtmCtx, rtmCancel := context.WithCancel(t.Context())
	defer rtmCancel()

	rtm := &slackRTM{
		ctx:            rtmCtx,
		cancel:         rtmCancel,
		done:           make(chan struct{}),
		incomingEvents: make(chan slack.RTMEvent, rtmIncomingBuffer),
		outgoing:       make(chan any, rtmOutgoingBuffer),
		pingInterval:   time.Hour,
		deadmanTimeout: time.Hour,
		initialBackoff: 10 * time.Millisecond,
		maxBackoff:     50 * time.Millisecond,
		connectTimeout: 2 * time.Second,
		connectRTM: func(context.Context) (*slack.Info, string, error) {
			return &slack.Info{Team: &slack.Team{ID: "T1"}, User: &slack.UserDetails{ID: "U1"}}, wsURL, nil
		},
		dialWS: websocket.DefaultDialer.DialContext,
	}

	c := New(Credentials{})
	c.rtm = rtm
	c.connected.Store(true)
	c.wsConnected.Store(true)

	go rtm.run()

	t.Cleanup(func() { _ = rtm.disconnect(2 * time.Second) })

	waitForConnectedEvent(t, rtm.incomingEvents)

	// Start two concurrent WsPing calls; neither relies on NotifyPong().
	res1 := make(chan error, 1)
	res2 := make(chan error, 1)

	go func() { res1 <- c.WsPing(t.Context()) }()
	go func() { res2 <- c.WsPing(t.Context()) }()

	p1 := <-pingSeen
	p2 := <-pingSeen

	// Neither should have resolved from the unrelated ReplyTo=99999 pong.
	select {
	case err := <-res1:
		t.Fatalf("WsPing 1 resolved early: %v", err)
	case err := <-res2:
		t.Fatalf("WsPing 2 resolved early: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	// Resolve in reverse order to prove ReplyTo routing is per-ID.
	releasePong <- p2.ID

	releasePong <- p1.ID

	err := <-res1
	if err != nil {
		t.Fatalf("WsPing 1 failed: %v", err)
	}

	err = <-res2
	if err != nil {
		t.Fatalf("WsPing 2 failed: %v", err)
	}

	// A third WsPing must fail immediately with ErrRTMDisconnected when the socket drops.
	res3 := make(chan error, 1)

	go func() {
		pingCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		res3 <- c.WsPing(pingCtx)
	}()

	<-pingSeen
	close(closeConn)

	select {
	case dropErr := <-res3:
		if !errors.Is(dropErr, slack.ErrRTMDisconnected) {
			t.Fatalf("expected ErrRTMDisconnected on drop, got %v", dropErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WsPing did not fail promptly on connection drop")
	}
}

func TestSlackRTMServeConnectionClosesIdleHTTPOnUnintentionalDrop(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}

		// Close immediately to trigger an unintentional disconnect (overrideCause == nil).
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	conn, resp, err := websocket.DefaultDialer.DialContext(t.Context(), wsURL, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}

	var idleClosed atomic.Int32

	rtmCtx, rtmCancel := context.WithCancel(t.Context())
	defer rtmCancel()

	rtm := &slackRTM{
		ctx:            rtmCtx,
		cancel:         rtmCancel,
		done:           make(chan struct{}),
		incomingEvents: make(chan slack.RTMEvent, rtmIncomingBuffer),
		outgoing:       make(chan any, rtmOutgoingBuffer),
		pingInterval:   time.Hour,
		deadmanTimeout: time.Hour,
		closeIdleHTTP:  func() { idleClosed.Add(1) },
	}

	connCtx, connCancel := rtm.beginConnection(conn)

	var wg sync.WaitGroup

	wg.Go(func() {
		// Drain incomingEvents so serveConnection cannot block.
		for range rtm.incomingEvents {
		}
	})

	stopped := rtm.serveConnection(connCtx, connCancel, conn)
	close(rtm.incomingEvents)
	wg.Wait()

	if stopped {
		t.Fatal("expected serveConnection to return false on unintentional disconnect")
	}

	if idleClosed.Load() != 1 {
		t.Fatalf("expected closeIdleHTTP called once on unintentional drop, got %d", idleClosed.Load())
	}
}
