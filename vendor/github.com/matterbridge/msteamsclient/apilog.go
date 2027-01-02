package msteamsclient

import (
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/sirupsen/logrus"
)

const (
	logPrefix    = "msteamsclient"
	apiLogPrefix = "msteamsclient: API"
)

func newPrefixedLogger(prefix string) *logrus.Logger {
	l := logrus.New()
	l.SetFormatter(&prefixed.TextFormatter{
		PrefixPadding: len(prefix) + 1,
		DisableColors: false,
		FullTimestamp: true,
	})

	return l
}

func newLoggers() (*logrus.Logger, *logrus.Logger) {
	// Logger for msteamsclient internals.
	rootLogger := newPrefixedLogger(logPrefix)

	// Logger for Teams API calls (default ErrorLevel).
	rootAPILogger := newPrefixedLogger(apiLogPrefix)
	rootAPILogger.SetLevel(logrus.ErrorLevel)

	return rootLogger, rootAPILogger
}

// apiLogTransport logs Teams API requests on the API logger without ever logging
// query parameters, headers, or credentials.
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
			level := redactLevelFromAtomic(t.redactLogs)
			t.logger.Warnf("%s %s: %s (%s)", req.Method, teamsLogTarget(req, level), redactErrValue(level, err), rawDuration.Round(time.Millisecond))
		}

		return resp, err
	}

	if resp.StatusCode >= http.StatusBadRequest {
		if entryEnabled(t.logger, logrus.WarnLevel) {
			level := redactLevelFromAtomic(t.redactLogs)
			t.logger.Warnf("%s %s: %d (%s)", req.Method, teamsLogTarget(req, level), resp.StatusCode, rawDuration.Round(time.Millisecond))
		}

		return resp, nil
	}

	// Keepalive /active heartbeats run periodically and would flood warn level.
	if req != nil && req.URL != nil && strings.HasSuffix(req.URL.Path, "/active") {
		if entryEnabled(t.logger, logrus.TraceLevel) {
			level := redactLevelFromAtomic(t.redactLogs)
			t.logger.Tracef("%s %s: %d (%s)", req.Method, teamsLogTarget(req, level), resp.StatusCode, rawDuration.Round(time.Millisecond))
		}

		return resp, nil
	}

	// Like matterclient and matrixclient, "warn" shows API calls.
	if entryEnabled(t.logger, logrus.WarnLevel) {
		level := redactLevelFromAtomic(t.redactLogs)
		t.logger.Warnf("%s %s: %d (%s)", req.Method, teamsLogTarget(req, level), resp.StatusCode, rawDuration.Round(time.Millisecond))
	}

	return resp, nil
}

func teamsLogTarget(req *http.Request, level int32) string {
	if req == nil || req.URL == nil {
		return ""
	}

	// Log only host + path; query strings can contain tokens or correlation secrets.
	return req.URL.Host + redactTeamsAPIPath(level, req.URL.EscapedPath())
}
