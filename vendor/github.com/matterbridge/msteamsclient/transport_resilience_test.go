package msteamsclient

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jpillora/backoff"
)

func TestHTTPTransportHardening(t *testing.T) {
	c := New(Credentials{SkipTLSVerify: true})
	c.Timeout = 12

	tr := c.newHTTPTransport()
	if tr.Proxy == nil {
		t.Fatal("expected HTTP transport Proxy to be configured")
	}

	if tr.DialContext == nil {
		t.Fatal("expected HTTP transport DialContext with TCP keepalive")
	}

	if !tr.ForceAttemptHTTP2 {
		t.Fatal("expected ForceAttemptHTTP2 to be enabled")
	}

	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout != defaultH2SendPing || tr.HTTP2.PingTimeout != defaultH2PingTime {
		t.Fatalf("unexpected HTTP2 config: %#v", tr.HTTP2)
	}

	if tr.TLSHandshakeTimeout != 12*time.Second {
		t.Fatalf("TLSHandshakeTimeout = %s, want 12s", tr.TLSHandshakeTimeout)
	}

	if tr.TLSClientConfig == nil || !tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("expected SkipTLSVerify on HTTP transport")
	}
}

func TestTrouterDialerHardening(t *testing.T) {
	c := New(Credentials{SkipTLSVerify: true})
	c.Timeout = 12

	dialer := c.trouterDialer()
	if dialer.Proxy == nil {
		t.Fatal("expected Trouter dialer Proxy to be configured")
	}

	if dialer.NetDialContext == nil {
		t.Fatal("expected Trouter dialer NetDialContext with TCP keepalive")
	}

	if dialer.HandshakeTimeout != 12*time.Second {
		t.Fatalf("HandshakeTimeout = %s, want 12s", dialer.HandshakeTimeout)
	}

	if dialer.TLSClientConfig == nil || !dialer.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("expected SkipTLSVerify on Trouter dialer")
	}

	if !slices.Equal(dialer.TLSClientConfig.NextProtos, []string{"http/1.1"}) {
		t.Fatalf("NextProtos = %v, want [http/1.1]", dialer.TLSClientConfig.NextProtos)
	}
}

func TestDialTrouterWSNon101StatusDiagnostics(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/socket.io/1/websocket/") {
			w.WriteHeader(http.StatusBadGateway)

			return
		}

		_, _ = w.Write([]byte("sid123:60:60:websocket"))
	}))
	t.Cleanup(srv.Close)

	c := New(Credentials{})
	c.tokenState.SkypeToken = "tok"
	c.tokenState.SkypeTokenExpiry = time.Now().Add(time.Hour)

	alloc := &trouterAllocResponse{
		SocketIO: srv.URL,
		SURL:     srv.URL,
		CCID:     "ccid",
	}

	_, _, err := c.dialTrouterWS(t.Context(), alloc, "epid-1")
	if err == nil {
		t.Fatal("expected error on HTTP 502 upgrade")
	}

	if !strings.Contains(err.Error(), "status=502") {
		t.Fatalf("expected status=502 in dial error, got: %v", err)
	}
}

func TestNextTrouterReconnectWait(t *testing.T) {
	b := &backoff.Backoff{
		Min:    trouterMinBackoff,
		Max:    trouterMaxBackoff,
		Factor: 2,
		Jitter: false,
	}

	// After a stable session drops, reconnect fast and reset backoff.
	wait, stable := nextTrouterReconnectWait(trouterStableDuration, b)
	if !stable || wait != trouterInitialReconnectDelay {
		t.Fatalf("stable drop = (%s, %v), want (%s, true)", wait, stable, trouterInitialReconnectDelay)
	}

	// Consecutive failures ramp from 1s and cap at 30s.
	want := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		30 * time.Second,
	}

	for i, wantWait := range want {
		wait, stable = nextTrouterReconnectWait(time.Second, b)
		if stable || wait != wantWait {
			t.Fatalf("failure %d = (%s, %v), want (%s, false)", i+1, wait, stable, wantWait)
		}
	}

	// With Jitter enabled, the initial post-drop delay stays within [base, base*1.5].
	jb := &backoff.Backoff{
		Min:    trouterMinBackoff,
		Max:    trouterMaxBackoff,
		Factor: 2,
		Jitter: true,
	}
	maxInitial := trouterInitialReconnectDelay + trouterInitialReconnectDelay/2

	for range 32 {
		got, ok := nextTrouterReconnectWait(trouterStableDuration, jb)
		if !ok || got < trouterInitialReconnectDelay || got > maxInitial {
			t.Fatalf("jittered initial delay = (%s, %v), want in [%s, %s] with stable=true", got, ok, trouterInitialReconnectDelay, maxInitial)
		}
	}
}
