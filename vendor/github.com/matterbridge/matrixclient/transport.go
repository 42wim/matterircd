package matrixclient

import (
	"crypto/tls"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	defaultDialTimeout        = 5 * time.Second
	defaultAPIResponseTimeout = 30 * time.Second
	syncResponseTimeout       = 90 * time.Second
)

type splitTransport struct {
	api  *http.Transport
	sync *http.Transport
}

// newBaseTransport returns the base HTTP transport. As in matterclient, dialing and the
// TLS handshake are bounded by timeout, so an unreachable server fails fast.
func newBaseTransport(o *options, responseTimeout time.Duration) *http.Transport {
	timeout := o.timeout

	if timeout <= 0 {
		timeout = defaultDialTimeout
	}

	return &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: o.skipTLSVerify, //nolint:gosec
		},
		Proxy: http.ProxyFromEnvironment,

		// https://github.com/golang/go/issues/39299
		DialContext: (&net.Dialer{
			Timeout:   timeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       120 * time.Second,
		TLSHandshakeTimeout:   timeout,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: responseTimeout,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: 45 * time.Second,
			PingTimeout:     15 * time.Second,
		},
	}
}

func (s *splitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/sync") {
		return s.sync.RoundTrip(req)
	}

	return s.api.RoundTrip(req)
}

func (s *splitTransport) CloseIdleConnections() {
	if s.api != nil {
		s.api.CloseIdleConnections()
	}

	if s.sync != nil {
		s.sync.CloseIdleConnections()
	}
}

// newTransport returns a transport that isolates long-polling /sync requests
// onto a separate connection pool from normal API calls. As in matterclient,
// dialing and the TLS handshake are bounded by timeout, so an unreachable
// server fails fast.
func newTransport(o *options) http.RoundTripper {
	apiTimeout := max(o.timeout, defaultAPIResponseTimeout)

	return &splitTransport{
		api:  newBaseTransport(o, apiTimeout),
		sync: newBaseTransport(o, syncResponseTimeout),
	}
}
