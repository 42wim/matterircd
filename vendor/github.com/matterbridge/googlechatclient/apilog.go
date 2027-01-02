package googlechatclient

import (
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/sirupsen/logrus"
)

const (
	logPrefix    = "googlechatclient"
	apiLogPrefix = "googlechatclient: API"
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
	// Logger for googlechatclient internals.
	rootLogger := newPrefixedLogger(logPrefix)

	// Logger for Google Chat API calls (default ErrorLevel).
	rootAPILogger := newPrefixedLogger(apiLogPrefix)
	rootAPILogger.SetLevel(logrus.ErrorLevel)

	return rootLogger, rootAPILogger
}

// apiLogTransport logs Google Chat API requests on the API logger without ever logging
// query parameters, cookies, headers, or credentials.
type apiLogTransport struct {
	next                http.RoundTripper
	logger              *logrus.Entry
	stats               *apiStatsCounters
	redactLogs          *atomic.Int32
	rotateCookiesFailed atomic.Bool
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

func hasQueryParam(rawQuery, key, want string) bool {
	for rawQuery != "" {
		part, rest, _ := strings.Cut(rawQuery, "&")
		rawQuery = rest

		k, v, ok := strings.Cut(part, "=")
		if ok && k == key && v == want {
			return true
		}
	}

	return false
}

func isWebChannelLongPoll(req *http.Request) bool {
	if req == nil || req.URL == nil || req.Method != http.MethodGet {
		return false
	}

	return strings.Contains(req.URL.Path, "/webchannel/events_encoded") &&
		hasQueryParam(req.URL.RawQuery, "TYPE", "xmlhttp")
}

func (t *apiLogTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()

	resp, err := t.next.RoundTrip(req)
	rawDuration := time.Since(start)

	if !isWebChannelLongPoll(req) {
		t.stats.recordHTTP(rawDuration, resp, err)
	}

	isRotateCookies := req != nil && req.URL != nil && req.URL.Path == "/RotateCookies"

	if err != nil {
		if isRotateCookies {
			t.rotateCookiesFailed.Store(true)
		}

		if entryEnabled(t.logger, logrus.WarnLevel) {
			level := redactLevelFromAtomic(t.redactLogs)
			t.logger.Warnf("%s %s: %s (%s)", req.Method, gchatLogTarget(req), redactErrValue(level, err), rawDuration.Round(time.Millisecond))
		}

		return resp, err
	}

	if isRotateCookies {
		t.logRotateCookies(req, resp, rawDuration)

		return resp, nil
	}

	if resp.StatusCode >= http.StatusBadRequest {
		if entryEnabled(t.logger, logrus.WarnLevel) {
			t.logger.Warnf("%s %s: %d (%s)", req.Method, gchatLogTarget(req), resp.StatusCode, rawDuration.Round(time.Millisecond))
		}

		return resp, nil
	}

	// Periodic heartbeats and WebChannel event/keepalive frames would flood warn level.
	if isQuietStatusPath(req) {
		if entryEnabled(t.logger, logrus.TraceLevel) {
			t.logger.Tracef("%s %s: %d (%s)", req.Method, gchatLogTarget(req), resp.StatusCode, rawDuration.Round(time.Millisecond))
		}

		return resp, nil
	}

	// Like matterclient, matrixclient, and msteamsclient, "warn" shows API calls.
	if entryEnabled(t.logger, logrus.WarnLevel) {
		t.logger.Warnf("%s %s: %d (%s)", req.Method, gchatLogTarget(req), resp.StatusCode, rawDuration.Round(time.Millisecond))
	}

	return resp, nil
}

func (t *apiLogTransport) logRotateCookies(req *http.Request, resp *http.Response, rawDuration time.Duration) {
	if resp.StatusCode != http.StatusOK {
		t.rotateCookiesFailed.Store(true)

		if entryEnabled(t.logger, logrus.WarnLevel) {
			t.logger.Warnf("%s %s: %d (%s)", req.Method, gchatLogTarget(req), resp.StatusCode, rawDuration.Round(time.Millisecond))
		}

		return
	}

	if t.rotateCookiesFailed.Swap(false) {
		if entryEnabled(t.logger, logrus.WarnLevel) {
			t.logger.Warnf("%s %s: %d (%s) (recovered)", req.Method, gchatLogTarget(req), resp.StatusCode, rawDuration.Round(time.Millisecond))
		}

		return
	}

	if entryEnabled(t.logger, logrus.DebugLevel) {
		t.logger.Debugf("%s %s: %d (%s)", req.Method, gchatLogTarget(req), resp.StatusCode, rawDuration.Round(time.Millisecond))
	}
}

func isQuietStatusPath(req *http.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}

	return strings.HasSuffix(req.URL.Path, "/api/heartbeat") || strings.Contains(req.URL.Path, "/webchannel/events_encoded")
}

func gchatLogTarget(req *http.Request) string {
	if req == nil || req.URL == nil {
		return ""
	}

	// Log only host + path; query strings can contain SID, csessionid, or attachment tokens.
	return req.URL.Host + req.URL.Path
}
