package slackclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type rewriteSlackHostTransport struct {
	base   http.RoundTripper
	target *url.URL
}

func (rt *rewriteSlackHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.URL.Scheme = rt.target.Scheme
	cloned.URL.Host = rt.target.Host
	cloned.URL.Path = strings.TrimPrefix(cloned.URL.Path, "/api")
	cloned.Host = rt.target.Host

	return rt.base.RoundTrip(cloned)
}

func startMockSlackAPIServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()

	upgrader := websocket.Upgrader{
		CheckOrigin: func(*http.Request) bool { return true },
	}

	var srv *httptest.Server

	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ws":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()

			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"hello"}`))

			for {
				_, _, readErr := conn.ReadMessage()
				if readErr != nil {
					return
				}
			}
		case "/rtm.connect":
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"

			w.Header().Set("Content-Type", "application/json")

			encErr := json.NewEncoder(w).Encode(map[string]any{
				"ok":   true,
				"url":  wsURL,
				"self": map[string]any{"id": "U_ME", "name": "me"},
				"team": map[string]any{"id": "T_TEST", "name": "TestTeam"},
			})
			if encErr != nil {
				http.Error(w, encErr.Error(), http.StatusInternalServerError)
			}
		default:
			handler(w, r)
		}
	}))

	targetURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	prevTransport := http.DefaultTransport
	http.DefaultTransport = &rewriteSlackHostTransport{
		base:   prevTransport,
		target: targetURL,
	}

	t.Cleanup(func() {
		http.DefaultTransport = prevTransport

		srv.Close()
	})
}

func TestClientHTTPTimeoutAndLoginContextCancellation(t *testing.T) {
	c := New(Credentials{Token: "mock-token"}) //nolint:gosec // test token
	if got := c.httpTimeout(); got != defaultHTTPTimeout {
		t.Fatalf("default httpTimeout = %v, want %v", got, defaultHTTPTimeout)
	}

	c.Timeout = 12
	if got := c.httpTimeout(); got != 12*time.Second {
		t.Fatalf("configured httpTimeout = %v, want 12s", got)
	}

	// Canceled context must abort LoginContext before waitForInfo's 10s timer.
	startMockSlackAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}

		w.WriteHeader(http.StatusGatewayTimeout)
	})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	c2 := New(Credentials{Team: "example", Login: "u", Pass: "p"})

	err := c2.LoginContext(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from LoginContext, got %v", err)
	}
}

func TestContextMethodsRespectCancellation(t *testing.T) {
	startMockSlackAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}

		w.WriteHeader(http.StatusGatewayTimeout)
	})

	c := New(Credentials{Token: "mock-token"}) //nolint:gosec // test token
	c.Timeout = 5

	err := c.LoginContext(t.Context())
	if err != nil {
		t.Fatalf("LoginContext failed: %v", err)
	}

	t.Cleanup(func() {
		_ = c.Logout()
	})

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	err = c.InviteContext(canceledCtx, "C123", "U123")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("InviteContext: expected context.Canceled, got %v", err)
	}

	err = c.LeaveChannelContext(canceledCtx, "C123")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("LeaveChannelContext: expected context.Canceled, got %v", err)
	}

	err = c.KickContext(canceledCtx, "C123", "U123")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("KickContext: expected context.Canceled, got %v", err)
	}

	err = c.SetTopicContext(canceledCtx, "C123", "topic")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("SetTopicContext: expected context.Canceled, got %v", err)
	}

	err = c.SetStatusContext(canceledCtx, "away")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("SetStatusContext: expected context.Canceled, got %v", err)
	}

	if got := c.GetUserContext(canceledCtx, "U_MISSING"); got != nil {
		t.Fatalf("GetUserContext: expected nil on canceled ctx, got %+v", got)
	}

	if got := c.TopicContext(canceledCtx, "C_MISSING"); got != "" {
		t.Fatalf("TopicContext: expected empty string on canceled ctx, got %q", got)
	}

	if got := c.GetChannelNameContext(canceledCtx, "C_MISSING"); got != "C_MISSING" {
		t.Fatalf("GetChannelNameContext: expected fallback ID on canceled ctx, got %q", got)
	}

	_, err = c.GetUsersInConversationContext(canceledCtx, "C_MISSING")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("GetUsersInConversationContext: expected context.Canceled, got %v", err)
	}

	if uid, ok := c.GetDMOtherUserIDContext(canceledCtx, "D0123456789", "U_ME"); ok || uid != "" {
		t.Fatalf("GetDMOtherUserIDContext: expected empty/false on canceled ctx, got %q/%v", uid, ok)
	}
}
