package slackclient

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/slack-go/slack"
)

func TestWebSocketDialerALPNAndRTMMaxBackoff(t *testing.T) {
	for _, cookie := range []string{"", "d=test-cookie"} {
		dialer := newWebSocketDialer(cookie)
		if dialer.TLSClientConfig == nil {
			t.Fatalf("cookie=%q: expected TLSClientConfig to be set", cookie)
		}

		if dialer.TLSClientConfig.MinVersion != tls.VersionTLS12 {
			t.Fatalf("cookie=%q: MinVersion = %#x, want TLS 1.2", cookie, dialer.TLSClientConfig.MinVersion)
		}

		if !slices.Equal(dialer.TLSClientConfig.NextProtos, []string{"http/1.1"}) {
			t.Fatalf("cookie=%q: NextProtos = %v, want [http/1.1]", cookie, dialer.TLSClientConfig.NextProtos)
		}
	}

	if rtmMaxBackoff != 30*time.Second {
		t.Fatalf("rtmMaxBackoff = %s, want 30s", rtmMaxBackoff)
	}
}

func TestSlackRTMDialOnceNon101StatusDiagnostics(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/rtm"
	rtm := &slackRTM{
		ctx:            t.Context(),
		connectTimeout: 5 * time.Second,
		connectRTM: func(context.Context) (*slack.Info, string, error) {
			return &slack.Info{}, wsURL, nil
		},
		dialWS: websocket.DefaultDialer.DialContext,
	}

	_, _, err := rtm.dialOnce()
	if err == nil {
		t.Fatal("expected error on HTTP 502 upgrade")
	}

	if !strings.Contains(err.Error(), "status=502") {
		t.Fatalf("expected status=502 in error, got: %v", err)
	}
}
