package matterclient

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTP2TransportHardening(t *testing.T) {
	c := New("user", "pass", "team", "chat.example.com", "")
	c.Timeout = 14
	c.SkipTLSVerify = true

	apiClient := c.newAPIv4Client(false)

	tt, ok := apiClient.HTTPClient.Transport.(*timedTransport)
	if !ok {
		t.Fatalf("expected *timedTransport, got %T", apiClient.HTTPClient.Transport)
	}

	tr, ok := tt.base.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport base, got %T", tt.base)
	}

	if !tr.ForceAttemptHTTP2 {
		t.Fatal("expected ForceAttemptHTTP2 to be enabled")
	}

	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout != defaultH2SendPingTimeout || tr.HTTP2.PingTimeout != defaultH2PingTimeout {
		t.Fatalf("unexpected HTTP2 config: %#v", tr.HTTP2)
	}

	if tr.DialContext == nil {
		t.Fatal("expected custom DialContext with TCP keepalive")
	}
}

func TestWSDialerHardening(t *testing.T) {
	c := New("user", "pass", "team", "chat.example.com", "")
	c.Timeout = 14
	c.SkipTLSVerify = true

	wsDialer := c.wsDialer()
	if wsDialer.Proxy == nil {
		t.Fatal("expected WebSocket dialer Proxy to be configured")
	}

	if wsDialer.NetDialContext == nil {
		t.Fatal("expected WebSocket dialer NetDialContext with TCP keepalive")
	}

	// Small Timeout preserves the 45s WebSocket HandshakeTimeout floor so slow servers do not fail upgrades prematurely.
	if wsDialer.HandshakeTimeout != defaultWSHandshakeTime {
		t.Fatalf("HandshakeTimeout = %s, want %s", wsDialer.HandshakeTimeout, defaultWSHandshakeTime)
	}

	if wsDialer.TLSClientConfig == nil || !wsDialer.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("expected SkipTLSVerify on WebSocket dialer")
	}

	if !slices.Equal(wsDialer.TLSClientConfig.NextProtos, []string{"http/1.1"}) {
		t.Fatalf("NextProtos = %v, want [http/1.1]", wsDialer.TLSClientConfig.NextProtos)
	}

	// Larger Timeout (>45s) extends HandshakeTimeout accordingly.
	c.Timeout = 60
	if got := c.wsDialer().HandshakeTimeout; got != 60*time.Second {
		t.Fatalf("extended HandshakeTimeout = %s, want 60s", got)
	}

	// Default Timeout == 0 preserves 45s WebSocket HandshakeTimeout.
	defaultClient := New("user", "pass", "team", "chat.example.com", "")
	if got := defaultClient.wsDialer().HandshakeTimeout; got != defaultWSHandshakeTime {
		t.Fatalf("default HandshakeTimeout = %s, want %s", got, defaultWSHandshakeTime)
	}
}

type trackingCloseBody struct {
	closed atomic.Bool
}

func (b *trackingCloseBody) Read([]byte) (int, error) {
	return 0, io.EOF
}

func (b *trackingCloseBody) Close() error {
	b.closed.Store(true)

	return nil
}

type callbackIdleCloserTransport struct {
	fn      func(*http.Request) (*http.Response, error)
	onClose func()
	closed  atomic.Int32
}

func (f *callbackIdleCloserTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if f.fn != nil {
		return f.fn(req)
	}

	return nil, http.ErrNotSupported
}

func (f *callbackIdleCloserTransport) CloseIdleConnections() {
	f.closed.Add(1)

	if f.onClose != nil {
		f.onClose()
	}
}

func TestTimedTransportResetConnectionsSwapsPool(t *testing.T) {
	c := New("user", "pass", "team", "chat.example.com", "")
	c.Timeout = 14
	c.SkipTLSVerify = true

	apiClient := c.newAPIv4Client(true)

	tt, ok := apiClient.HTTPClient.Transport.(*timedTransport)
	if !ok {
		t.Fatalf("expected *timedTransport, got %T", apiClient.HTTPClient.Transport)
	}

	origBase, origGen := tt.currentBase()

	tt.ResetConnections()

	newBase, newGen := tt.currentBase()
	if newGen != origGen+1 {
		t.Fatalf("gen = %d, want %d", newGen, origGen+1)
	}

	if newBase == origBase {
		t.Fatal("expected ResetConnections to swap underlying *http.Transport")
	}

	tr, ok := newBase.(*http.Transport)
	if !ok || !tr.ForceAttemptHTTP2 || tr.HTTP2 == nil || tr.TLSClientConfig == nil || !tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatalf("replacement transport lost tuning: %#v", newBase)
	}

	// Non-*http.Transport custom base without newBase falls back to CloseIdleConnections.
	custom := &callbackIdleCloserTransport{}
	customTT := &timedTransport{base: custom}
	customTT.ResetConnections()

	if custom.closed.Load() != 1 {
		t.Fatalf("expected custom fallback CloseIdleConnections once, got %d", custom.closed.Load())
	}
}

func TestTimedTransportResetConnectionsRetiresInFlightRequests(t *testing.T) {
	body := &trackingCloseBody{}

	var closedAfterBody atomic.Bool

	retired := &callbackIdleCloserTransport{
		fn: func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
		},
		onClose: func() {
			if body.closed.Load() {
				closedAfterBody.Store(true)
			}
		},
	}

	tt := &timedTransport{
		base:    retired,
		newBase: func() http.RoundTripper { return &callbackIdleCloserTransport{} },
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://chat.example.com/api/v4/users/me", nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := tt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip failed: %v", err)
	}

	tt.ResetConnections()

	if retired.closed.Load() != 1 {
		t.Fatalf("expected retired pool closed once on reset, got %d", retired.closed.Load())
	}

	err = resp.Body.Close()
	if err != nil {
		t.Fatalf("Body.Close failed: %v", err)
	}

	if retired.closed.Load() != 2 || !closedAfterBody.Load() {
		t.Fatalf("expected retired pool closed again after Body.Close, closed=%d afterBody=%v", retired.closed.Load(), closedAfterBody.Load())
	}

	// In-flight request that errors after ResetConnections also closes idle connections on the retired pool.
	errRetired := &callbackIdleCloserTransport{}

	var errTT *timedTransport

	errRetired.fn = func(*http.Request) (*http.Response, error) {
		errTT.ResetConnections()

		return nil, errors.New("connection reset")
	}

	errTT = &timedTransport{
		base:    errRetired,
		newBase: func() http.RoundTripper { return &callbackIdleCloserTransport{} },
	}

	errResp, err := errTT.RoundTrip(req)
	if errResp != nil && errResp.Body != nil {
		_ = errResp.Body.Close()
	}

	if err == nil {
		t.Fatal("expected error from failing RoundTrip")
	}

	if errRetired.closed.Load() != 2 {
		t.Fatalf("expected retired pool closed on reset and error exit, got %d", errRetired.closed.Load())
	}
}
