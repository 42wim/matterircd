package rocketchatclient

import (
	"crypto/tls"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/sirupsen/logrus"
)

func newTransport(o *options) *http.Transport {
	timeout := o.timeout
	if timeout <= 0 {
		timeout = defaultDialTimeout
	}

	respHeaderTimeout := 30 * time.Second
	if o.httpTimeout > 0 {
		respHeaderTimeout = o.httpTimeout
	}

	return &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: o.skipTLSVerify, //nolint:gosec
		},
		Proxy: http.ProxyFromEnvironment,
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
		ResponseHeaderTimeout: respHeaderTimeout,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: 45 * time.Second,
			PingTimeout:     15 * time.Second,
		},
	}
}

type apiLogTransport struct {
	next       http.RoundTripper
	logger     *logrus.Entry
	stats      *apiStatsCounters
	redactLogs *atomic.Int32
}

func newAPILogTransport(next http.RoundTripper, logger *logrus.Entry, stats ...*apiStatsCounters) *apiLogTransport {
	if next == nil {
		next = http.DefaultTransport
	}

	var s *apiStatsCounters
	if len(stats) > 0 {
		s = stats[0]
	}

	return &apiLogTransport{
		next:   next,
		logger: logger,
		stats:  s,
	}
}

func (t *apiLogTransport) CloseIdleConnections() {
	type idleCloser interface {
		CloseIdleConnections()
	}

	if c, ok := t.next.(idleCloser); ok {
		c.CloseIdleConnections()
	}
}

func (t *apiLogTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()

	resp, err := t.next.RoundTrip(req)
	rawDuration := time.Since(start)
	t.stats.recordHTTP(rawDuration, resp, err)

	if err != nil {
		if entryEnabled(t.logger, logrus.WarnLevel) {
			var path string
			if req != nil && req.URL != nil {
				path = req.URL.Path
			}

			t.logger.Warnf("%s %s: %s (%s)", req.Method, path, redactErrValue(redactLevelFromAtomic(t.redactLogs), err), rawDuration.Round(time.Millisecond))
		}

		return resp, err
	}

	// Only log the path, never query parameters which may carry identifiers or tokens.
	if entryEnabled(t.logger, logrus.WarnLevel) {
		var path string
		if req != nil && req.URL != nil {
			path = req.URL.Path
		}

		t.logger.Warnf("%s %s: %d (%s)", req.Method, path, resp.StatusCode, rawDuration.Round(time.Millisecond))
	}

	return resp, nil
}
