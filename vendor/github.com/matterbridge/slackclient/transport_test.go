package slackclient

import (
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewHTTPTransportAndClient(t *testing.T) {
	tr, ok := newHTTPTransport().(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport when http.DefaultTransport is standard, got %T", newHTTPTransport())
	}

	if !tr.ForceAttemptHTTP2 {
		t.Fatal("expected ForceAttemptHTTP2 to be enabled")
	}

	if tr.Proxy == nil {
		t.Fatal("expected ProxyFromEnvironment to be configured")
	}

	if tr.DialContext == nil {
		t.Fatal("expected custom DialContext with timeout and TCP keepalive")
	}

	if tr.TLSHandshakeTimeout != slackDialTimeout || tr.IdleConnTimeout != slackIdleConnTimeout {
		t.Fatalf("unexpected timeouts: tls=%s idle=%s", tr.TLSHandshakeTimeout, tr.IdleConnTimeout)
	}

	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout != slackH2SendPing || tr.HTTP2.PingTimeout != slackH2PingTimeout {
		t.Fatalf("unexpected HTTP2 config: %#v", tr.HTTP2)
	}

	hc := newHTTPClient("", 0, nil, nil)
	if hc.c.Timeout != defaultHTTPTimeout {
		t.Fatalf("expected default timeout %s, got %s", defaultHTTPTimeout, hc.c.Timeout)
	}

	gotTr, ok := hc.c.Transport.(*http.Transport)
	if !ok || gotTr.DialContext == nil || gotTr.HTTP2 == nil {
		t.Fatalf("expected tuned *http.Transport on httpClient, got %#v", hc.c.Transport)
	}

	if rtmPingInterval != 15*time.Second {
		t.Fatalf("expected rtmPingInterval=15s, got %s", rtmPingInterval)
	}
}

type customRoundTripper struct{}

func (customRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, http.ErrNotSupported
}

func TestNewHTTPTransportPreservesCustomDefaultTransport(t *testing.T) {
	orig := http.DefaultTransport

	t.Cleanup(func() {
		http.DefaultTransport = orig
	})

	custom := customRoundTripper{}
	http.DefaultTransport = custom

	got := newHTTPTransport()
	if got != custom {
		t.Fatalf("expected custom http.DefaultTransport to be preserved verbatim, got %T", got)
	}

	hc := newHTTPClient("", 0, nil, nil)
	if hc.c.Transport != custom {
		t.Fatalf("expected httpClient to use custom http.DefaultTransport, got %T", hc.c.Transport)
	}
}

func TestNewWebSocketDialer(t *testing.T) {
	tokenDialer := newWebSocketDialer("")
	if tokenDialer.HandshakeTimeout != slackDialTimeout {
		t.Fatalf("expected HandshakeTimeout=%s, got %s", slackDialTimeout, tokenDialer.HandshakeTimeout)
	}

	if tokenDialer.NetDialContext == nil {
		t.Fatal("expected NetDialContext with TCP keepalive for token auth")
	}

	if tokenDialer.Jar != nil {
		t.Fatal("expected nil cookie jar when cookie is empty")
	}

	cookieDialer := newWebSocketDialer("d=test-cookie-value;")
	if cookieDialer.NetDialContext == nil {
		t.Fatal("expected NetDialContext with TCP keepalive for cookie auth")
	}

	if cookieDialer.Jar == nil {
		t.Fatal("expected staticCookieJar when cookie is set")
	}

	httpsURL := &url.URL{Scheme: "https", Host: "wss-primary.slack.com"}
	cookies := cookieDialer.Jar.Cookies(httpsURL)

	if len(cookies) != 1 || cookies[0].Name != "d" || cookies[0].Value != "test-cookie-value" {
		t.Fatalf("unexpected cookies: %#v", cookies)
	}

	httpURL := &url.URL{Scheme: "http", Host: "wss-primary.slack.com"}
	if got := cookieDialer.Jar.Cookies(httpURL); len(got) != 0 {
		t.Fatalf("expected no cookies over non-HTTPS, got %#v", got)
	}
}

type trackingIdleCloserTransport struct {
	closed atomic.Int32
}

func (tr *trackingIdleCloserTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, http.ErrNotSupported
}

func (tr *trackingIdleCloserTransport) CloseIdleConnections() {
	tr.closed.Add(1)
}

func TestLogoutAndCleanupFailedLoginCloseIdleHTTPConnections(t *testing.T) {
	tr := &trackingIdleCloserTransport{}
	c := New(Credentials{Token: "mock-token"}) //nolint:gosec // test token
	c.httpClient = &httpClient{c: http.Client{Transport: tr}}

	err := c.Logout()
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	if got := tr.closed.Load(); got != 1 {
		t.Fatalf("expected Logout to close idle HTTP connections once, got %d", got)
	}

	if c.httpClient != nil {
		t.Fatal("expected Logout to clear c.httpClient")
	}

	rtmDone := make(chan struct{})
	close(rtmDone)

	rtm := &slackRTM{
		cancel: func() {},
		done:   rtmDone,
	}
	c.rtm = rtm
	c.httpClient = &httpClient{c: http.Client{Transport: tr}}

	c.cleanupFailedLogin(rtm)

	if got := tr.closed.Load(); got != 2 {
		t.Fatalf("expected cleanupFailedLogin to close idle HTTP connections once, got %d", got)
	}

	if c.httpClient != nil || c.rtm != nil {
		t.Fatal("expected cleanupFailedLogin to clear c.httpClient and c.rtm")
	}
}
