package matrixclient

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sirupsen/logrus"
)

type timedError struct {
	err      error
	duration time.Duration
}

func (e *timedError) Error() string {
	return fmt.Sprintf("%s (%s)", e.err.Error(), e.duration.Round(time.Millisecond))
}

func (e *timedError) Unwrap() error {
	return e.err
}

func (e *timedError) Timeout() bool {
	if netErr, ok := errors.AsType[net.Error](e.err); ok {
		return netErr.Timeout()
	}

	return false
}

func (e *timedError) Temporary() bool {
	if netErr, ok := errors.AsType[net.Error](e.err); ok {
		return netErr.Temporary() //nolint:staticcheck
	}

	return false
}

type timedBody struct {
	io.ReadCloser

	start    time.Time
	readTime time.Duration
	bytes    int64
	closed   bool
	onClose  func(bytes int64, readTime, decodeTime, totalTime time.Duration)
}

func (b *timedBody) Read(p []byte) (int, error) {
	start := time.Now()

	n, err := b.ReadCloser.Read(p)

	b.readTime += time.Since(start)
	b.bytes += int64(n)

	return n, err
}

func (b *timedBody) Close() error {
	if b.closed {
		return nil
	}

	b.closed = true

	if b.onClose != nil {
		total := time.Since(b.start)
		decodeTime := max(0, total-b.readTime)

		b.onClose(b.bytes, b.readTime, decodeTime, total)
	}

	return b.ReadCloser.Close()
}

func formatBytes(b int64) string {
	switch {
	case b >= 1024*1024:
		return fmt.Sprintf("%.2f MB", float64(b)/(1024*1024))
	case b >= 1024:
		return fmt.Sprintf("%.2f KB", float64(b)/1024)
	default:
		return fmt.Sprintf("%d B", b)
	}
}

// apiLogTransport logs the Matrix API calls on the API logger, see SetLogAPICalls.
type apiLogTransport struct {
	next          http.RoundTripper
	logger        *logrus.Entry
	initialSynced atomic.Bool
	syncFailed    atomic.Bool
	syncDuration  *atomic.Int64
	authToken     *atomic.Pointer[string]
	redactLogs    *atomic.Int32
	stats         *apiStatsCounters
}

func newAPILogTransport(next http.RoundTripper, logger *logrus.Entry, syncDuration *atomic.Int64, authToken ...*atomic.Pointer[string]) http.RoundTripper {
	if next == nil {
		next = http.DefaultTransport
	}

	var tok *atomic.Pointer[string]
	if len(authToken) > 0 {
		tok = authToken[0]
	}

	return &apiLogTransport{
		next:         next,
		logger:       logger,
		syncDuration: syncDuration,
		authToken:    tok,
	}
}

func withAPIStats(rt http.RoundTripper, stats *apiStatsCounters) http.RoundTripper {
	if t, ok := rt.(*apiLogTransport); ok {
		t.stats = stats
	}

	return rt
}

func withRedactLogs(rt http.RoundTripper, redactLogs *atomic.Int32) http.RoundTripper {
	if t, ok := rt.(*apiLogTransport); ok {
		t.redactLogs = redactLogs
	}

	return rt
}

func (t *apiLogTransport) CloseIdleConnections() {
	type idleCloser interface {
		CloseIdleConnections()
	}

	if c, ok := t.next.(idleCloser); ok {
		c.CloseIdleConnections()
	}
}

func (t *apiLogTransport) ResetConnections() {
	type connectionResetter interface {
		ResetConnections()
	}

	if r, ok := t.next.(connectionResetter); ok {
		r.ResetConnections()

		return
	}

	t.CloseIdleConnections()
}

//nolint:funlen,gocyclo
func (t *apiLogTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.authToken != nil && req.Header.Get("Authorization") != "" && !strings.HasSuffix(req.URL.Path, "/login") {
		if tok := t.authToken.Load(); tok != nil && *tok != "" {
			req = req.Clone(req.Context())
			req.Header.Set("Authorization", "Bearer "+*tok)
		}
	}

	start := time.Now()

	resp, err := t.next.RoundTrip(req)
	rawDuration := time.Since(start)
	isSync := req != nil && req.URL != nil && strings.HasSuffix(req.URL.Path, "/sync")

	if !isSync {
		t.stats.recordHTTP(rawDuration, resp, err)
	}

	if err != nil {
		if isSync {
			t.syncFailed.Store(true)
		}

		if entryEnabled(t.logger, logrus.WarnLevel) {
			level := redactLevelFromAtomic(t.redactLogs)
			t.logger.Warnf("%s %s: %s (%s)", req.Method, matrixLogPath(req, level), redactErrValue(level, err), rawDuration.Round(time.Millisecond))
		}

		return resp, &timedError{
			err:      err,
			duration: rawDuration,
		}
	}

	isInitialSync := isSync && !t.initialSynced.Load()

	duration := rawDuration.Round(time.Millisecond)

	if isSync && t.syncDuration != nil {
		t.syncDuration.Store(int64(duration))
	}

	// Only wrap sync responses to measure body download and JSON decode times.
	// For recurring syncs, only wrap if trace logging is active.
	traceEnabled := entryEnabled(t.logger, logrus.TraceLevel)
	if isSync && resp.StatusCode == http.StatusOK && resp.Body != nil && (isInitialSync || traceEnabled) {
		t.wrapSyncBody(req, resp, isInitialSync)
	}

	// Only the path is logged, the query string can carry credentials.
	if resp.StatusCode >= http.StatusBadRequest {
		if isSync {
			t.syncFailed.Store(true)
		}

		if entryEnabled(t.logger, logrus.WarnLevel) {
			level := redactLevelFromAtomic(t.redactLogs)
			t.logger.Warnf("%s %s: %d (%s)", req.Method, matrixLogPath(req, level), resp.StatusCode, duration)
		}

		return resp, nil
	}

	if isSync {
		t.logSyncResponse(req, resp, isInitialSync, traceEnabled, duration)

		return resp, nil
	}

	if entryEnabled(t.logger, logrus.WarnLevel) {
		level := redactLevelFromAtomic(t.redactLogs)
		t.logger.Warnf("%s %s: %d (%s)", req.Method, matrixLogPath(req, level), resp.StatusCode, duration)
	}

	return resp, nil
}

func (t *apiLogTransport) wrapSyncBody(req *http.Request, resp *http.Response, isInitialSync bool) {
	bodyStart := time.Now()

	resp.Body = &timedBody{
		ReadCloser: resp.Body,
		start:      bodyStart,
		onClose: func(bytes int64, readTime, decodeTime, totalTime time.Duration) {
			if isInitialSync {
				if entryEnabled(t.logger, logrus.WarnLevel) {
					t.logger.Warnf("%s %s (initial sync body): %s in %s (download: %s, decode: %s)",
						req.Method,
						req.URL.Path,
						formatBytes(bytes),
						totalTime.Round(time.Millisecond),
						readTime.Round(time.Millisecond),
						decodeTime.Round(time.Millisecond),
					)
				}

				return
			}

			if entryEnabled(t.logger, logrus.TraceLevel) {
				t.logger.Tracef("%s %s body: %s in %s (download: %s, decode: %s)",
					req.Method,
					req.URL.Path,
					formatBytes(bytes),
					totalTime.Round(time.Millisecond),
					readTime.Round(time.Millisecond),
					decodeTime.Round(time.Millisecond),
				)
			}
		},
	}
}

// Like matterclient, "warn" shows the API calls. The /sync long poll runs
// continuously and would flood that level, so it is only logged at trace
// after the initial sync completes.
func (t *apiLogTransport) logSyncResponse(req *http.Request, resp *http.Response, isInitialSync, traceEnabled bool, duration time.Duration) {
	if isInitialSync && resp.StatusCode == http.StatusOK {
		t.initialSynced.Store(true)

		if entryEnabled(t.logger, logrus.WarnLevel) {
			level := redactLevelFromAtomic(t.redactLogs)
			t.logger.Warnf("%s %s (initial sync headers): %d (%s)", req.Method, matrixLogPath(req, level), resp.StatusCode, duration)
		}

		return
	}

	if t.syncFailed.Swap(false) && resp.StatusCode == http.StatusOK {
		if entryEnabled(t.logger, logrus.InfoLevel) {
			level := redactLevelFromAtomic(t.redactLogs)
			t.logger.Infof("%s %s: %d (%s)", req.Method, matrixLogPath(req, level), resp.StatusCode, duration)
		}

		return
	}

	if traceEnabled {
		level := redactLevelFromAtomic(t.redactLogs)
		t.logger.Tracef("%s %s: %d (%s)", req.Method, matrixLogPath(req, level), resp.StatusCode, duration)
	}
}

func matrixLogPath(req *http.Request, level int32) string {
	if req == nil || req.URL == nil {
		return ""
	}

	return redactMatrixAPIPath(level, req.URL.EscapedPath())
}
