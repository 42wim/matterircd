//go:build signal

package signalclient

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestSignalClientHttpPingAndZerologContext(t *testing.T) {
	var (
		calls atomic.Int32
		fail  atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)

		if fail.Load() {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var apiLogBuf bytes.Buffer

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(&apiLogBuf)
	c.SetLogAPICalls("debug")
	c.httpPingURL = srv.URL + "/v1/keepalive"

	// Disconnected client fails fast.
	err := c.HttpPing(t.Context())
	if err == nil {
		t.Fatal("expected HttpPing error when disconnected")
	}

	c.connected.Store(true)

	err = c.HttpPing(t.Context())
	if err != nil {
		t.Fatalf("HttpPing failed: %v", err)
	}

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 HTTP keepalive call, got %d", got)
	}

	logs := apiLogBuf.String()
	if !strings.Contains(logs, "HttpPing #0") {
		t.Fatalf("expected signalclient API wrapper log, got %q", logs)
	}

	// Verify signalmeow's web.SendHTTPRequest zerolog output reached apiLogger via withLogCtx.
	if !strings.Contains(logs, "Received HTTP response") {
		t.Fatalf("expected signalmeow zerolog HTTP debug log via withLogCtx, got %q", logs)
	}

	fail.Store(true)

	err = c.HttpPing(t.Context())
	if err == nil {
		t.Fatal("expected HttpPing error on HTTP 401")
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	err = c.HttpPing(canceledCtx)
	if err == nil {
		t.Fatal("expected HttpPing error on canceled context")
	}
}

func TestSignalClientWsPingAndInFlightGuard(t *testing.T) {
	var apiLogBuf bytes.Buffer

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(&apiLogBuf)
	c.SetLogAPICalls("warn")

	// Disconnected client fails fast.
	err := c.WsPing(t.Context())
	if err == nil {
		t.Fatal("expected WsPing error when disconnected")
	}

	c.connected.Store(true)

	// Successful WebSocket ping.
	var called atomic.Int32

	c.wsPingFunc = func(ctx context.Context) error {
		called.Add(1)

		// Verify withLogCtx attached a non-nop zerologger to ctx.
		if zerolog.Ctx(ctx).GetLevel() != zerolog.WarnLevel {
			return errors.New("unexpected zerolog level in ctx")
		}

		return nil
	}

	err = c.Ping(t.Context())
	if err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	if got := called.Load(); got != 1 {
		t.Fatalf("expected 1 WsPing call, got %d", got)
	}

	if !strings.Contains(apiLogBuf.String(), "WsPing #0") {
		t.Fatalf("expected WsPing API log entry, got %q", apiLogBuf.String())
	}

	// Probe error propagates.
	c.wsPingFunc = func(context.Context) error {
		return errors.New("boom")
	}

	err = c.WsPing(t.Context())
	if err == nil {
		t.Fatal("expected WsPing error when probe fails")
	}

	// Wedged WS request honors ctx timeout and rejects overlapping pings until released.
	release := make(chan struct{})
	started := make(chan struct{})

	c.wsPingFunc = func(context.Context) error {
		close(started)
		<-release

		return nil
	}

	timeoutCtx, timeoutCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	err = c.WsPing(timeoutCtx)

	timeoutCancel()

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on wedged WsPing, got %v", err)
	}

	<-started

	err = c.WsPing(t.Context())
	if err == nil || !strings.Contains(err.Error(), "already in progress") {
		t.Fatalf("expected in-flight guard error, got %v", err)
	}

	close(release)

	// Wait briefly for the released goroutine to clear wsPingInFlight.
	deadline := time.Now().Add(time.Second)
	for c.wsPingInFlight.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	if c.wsPingInFlight.Load() {
		t.Fatal("wsPingInFlight did not reset after goroutine returned")
	}
}

func TestSignalClientWithLogCtxLevelSync(t *testing.T) {
	var apiLogBuf bytes.Buffer

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(&apiLogBuf)

	// Default error level suppresses debug/trace zerolog messages.
	ctx := c.withLogCtx(t.Context())
	zerolog.Ctx(ctx).Debug().Msg("should-not-appear")

	if apiLogBuf.Len() != 0 {
		t.Fatalf("expected no debug logs at error level, got %q", apiLogBuf.String())
	}

	// Raising API log level dynamically enables debug/trace zerolog messages.
	c.SetLogAPICalls("trace")

	ctx = c.withLogCtx(t.Context())
	zerolog.Ctx(ctx).Trace().Msg("ws-trace-frame")

	if !strings.Contains(apiLogBuf.String(), "ws-trace-frame") {
		t.Fatalf("expected trace log after SetLogAPICalls(trace), got %q", apiLogBuf.String())
	}
}
