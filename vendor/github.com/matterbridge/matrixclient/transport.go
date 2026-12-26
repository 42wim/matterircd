package matrixclient

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultDialTimeout        = 5 * time.Second
	defaultAPIResponseTimeout = 30 * time.Second
	syncResponseTimeout       = 90 * time.Second
)

type splitTransport struct {
	mu            sync.RWMutex
	api           *http.Transport
	sync          *http.Transport
	gen           uint64
	apiTimeout    time.Duration
	dialTimeout   time.Duration
	skipTLSVerify bool
}

type retiredCloseBody struct {
	io.ReadCloser

	once    sync.Once
	onClose func()
}

func (b *retiredCloseBody) Close() error {
	err := b.ReadCloser.Close()

	b.once.Do(func() {
		if b.onClose != nil {
			b.onClose()
		}
	})

	return err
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

func (s *splitTransport) currentTransport(isSync bool) (*http.Transport, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if isSync {
		return s.sync, s.gen
	}

	return s.api, s.gen
}

func (s *splitTransport) closeIfRetired(gen uint64, tr *http.Transport) {
	if tr == nil {
		return
	}

	s.mu.RLock()
	retired := s.gen != gen
	s.mu.RUnlock()

	if retired {
		tr.CloseIdleConnections()
	}
}

func (s *splitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tr, gen := s.currentTransport(strings.HasSuffix(req.URL.Path, "/sync"))

	resp, err := tr.RoundTrip(req)
	if err != nil {
		s.closeIfRetired(gen, tr)

		return nil, err
	}

	if resp != nil && resp.Body != nil {
		resp.Body = &retiredCloseBody{
			ReadCloser: resp.Body,
			onClose: func() {
				s.closeIfRetired(gen, tr)
			},
		}
	}

	return resp, nil
}

func (s *splitTransport) CloseIdleConnections() {
	s.mu.RLock()
	api := s.api
	syncTr := s.sync
	s.mu.RUnlock()

	if api != nil {
		api.CloseIdleConnections()
	}

	if syncTr != nil {
		syncTr.CloseIdleConnections()
	}
}

// ResetConnections replaces the api and sync transports with fresh connection
// pools and closes idle sockets on the retired transports. Swapping transports
// ensures post-wake and post-failure /sync requests never multiplex onto a
// dead pre-sleep HTTP/2 ClientConn that still had an active stream when reset
// ran (where CloseIdleConnections alone is a no-op).
func (s *splitTransport) ResetConnections() {
	o := &options{
		timeout:       s.dialTimeout,
		skipTLSVerify: s.skipTLSVerify,
	}

	s.mu.Lock()
	oldAPI := s.api
	oldSync := s.sync
	s.api = newBaseTransport(o, s.apiTimeout)
	s.sync = newBaseTransport(o, syncResponseTimeout)
	s.gen++
	s.mu.Unlock()

	if oldAPI != nil {
		oldAPI.CloseIdleConnections()
	}

	if oldSync != nil {
		oldSync.CloseIdleConnections()
	}
}

// newTransport returns a transport that isolates long-polling /sync requests
// onto a separate connection pool from normal API calls. As in matterclient,
// dialing and the TLS handshake are bounded by timeout, so an unreachable
// server fails fast.
func newTransport(o *options) http.RoundTripper {
	apiTimeout := max(o.timeout, defaultAPIResponseTimeout)

	return &splitTransport{
		api:           newBaseTransport(o, apiTimeout),
		sync:          newBaseTransport(o, syncResponseTimeout),
		apiTimeout:    apiTimeout,
		dialTimeout:   o.timeout,
		skipTLSVerify: o.skipTLSVerify,
	}
}
