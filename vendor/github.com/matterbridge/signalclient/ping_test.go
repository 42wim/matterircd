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

	"go.mau.fi/mautrix-signal/pkg/signalmeow"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/protobuf/signalpb"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/web"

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
		_, _ = w.Write([]byte(`{"config":{}}`))
	}))
	defer srv.Close()

	var apiLogBuf bytes.Buffer

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(&apiLogBuf)
	c.SetLogAPICalls("debug")
	c.httpPingURL = srv.URL + signalPingPath

	// Logged-out client fails fast.
	err := c.HttpPing(t.Context())
	if err == nil {
		t.Fatal("expected HttpPing error when logged out")
	}

	// HttpPing still works during a transient WebSocket reconnect (connected=false, session active).
	sessCtx, sessCancel := context.WithCancel(t.Context())
	c.Ctx = sessCtx

	err = c.HttpPing(t.Context())
	if err != nil {
		t.Fatalf("HttpPing during active session with WS disconnected failed: %v", err)
	}

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 HTTP ping call, got %d", got)
	}

	// Session expiry fails HttpPing fast.
	c.sessionExpired.Store(true)

	err = c.HttpPing(t.Context())
	if err == nil {
		t.Fatal("expected HttpPing error when sessionExpired is set")
	}

	c.sessionExpired.Store(false)
	c.connected.Store(true)

	err = c.HttpPing(t.Context())
	if err != nil {
		t.Fatalf("HttpPing failed: %v", err)
	}

	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 HTTP ping calls, got %d", got)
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

	// Canceled session context fails HttpPing after connected drops.
	fail.Store(false)
	c.connected.Store(false)
	sessCancel()

	err = c.HttpPing(t.Context())
	if err == nil {
		t.Fatal("expected HttpPing error after session logout")
	}

	c.connected.Store(true)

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

func TestSignalClientWsPingUnblocksOnSessionCancel(t *testing.T) {
	c := New(Credentials{})
	c.connected.Store(true)

	// Session cancellation (Logout) immediately cancels reqCtx and unblocks WsPing.
	sessCtx, sessCancel := context.WithCancel(t.Context())
	c.Ctx = sessCtx

	sessStarted := make(chan struct{})
	c.wsPingFunc = func(reqCtx context.Context) error {
		close(sessStarted)
		<-reqCtx.Done()

		return reqCtx.Err()
	}

	errCh := make(chan error, 1)

	go func() {
		errCh <- c.WsPing(t.Context())
	}()

	<-sessStarted
	sessCancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected WsPing error when session context is canceled")
		}
	case <-time.After(time.Second):
		t.Fatal("WsPing did not unblock when session context was canceled")
	}
}

func TestValidateWSKeepaliveResponse(t *testing.T) {
	statusOK := uint32(http.StatusOK)
	statusErr := uint32(http.StatusUnauthorized)
	msgErr := "Unauthorized"

	err := validateWSKeepaliveResponse(&signalpb.WebSocketResponseMessage{Status: &statusOK}, nil)
	if err != nil {
		t.Fatalf("expected nil for HTTP 200 response, got %v", err)
	}

	err = validateWSKeepaliveResponse(nil, nil)
	if err == nil {
		t.Fatal("expected error for nil response")
	}

	err = validateWSKeepaliveResponse(&signalpb.WebSocketResponseMessage{Status: &statusErr, Message: &msgErr}, nil)
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("expected HTTP 401 error, got %v", err)
	}

	err = validateWSKeepaliveResponse(nil, errors.New("send failed"))
	if err == nil {
		t.Fatal("expected transport error to propagate")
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

func TestSignalClientWsPingNilAuthedWSAndClosingGuards(t *testing.T) {
	c := New(Credentials{})
	c.connected.Store(true)
	c.sm = &signalmeow.Client{} // AuthedWS == nil

	err := c.WsPing(t.Context())
	if err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("expected not connected error for nil AuthedWS, got %v", err)
	}

	c.sm.AuthedWS = &web.SignalWebsocket{} // disconnected socket
	err = c.WsPing(t.Context())

	if err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("expected not connected error for disconnected AuthedWS, got %v", err)
	}

	c.closing.Store(true)
	c.wsPingFunc = func(context.Context) error { return nil }
	err = c.WsPing(t.Context())

	if err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("expected not connected error when client is closing, got %v", err)
	}

	err = sendWSKeepalive(t.Context(), nil)
	if err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("expected not connected error from sendWSKeepalive(nil), got %v", err)
	}
}

func TestSignalClientLogoutWaitsForWorkersBeforeStopReceiveLoops(t *testing.T) {
	c := New(Credentials{})
	loginCtx, cancel := context.WithCancel(t.Context())
	sm := &signalmeow.Client{
		AuthedWS:   &web.SignalWebsocket{},
		UnauthedWS: &web.SignalWebsocket{},
	}

	var stopCalled atomic.Bool

	c.stopReceiveLoopsFunc = func(cli *signalmeow.Client) error {
		stopCalled.Store(true)

		cli.AuthedWS = nil
		cli.UnauthedWS = nil
		cli.GRPC = nil

		return nil
	}

	c.Lock()
	c.Ctx = loginCtx
	c.loginCancel = cancel
	c.sm = sm
	c.Unlock()
	c.connected.Store(true)

	workerStarted := make(chan struct{})

	var (
		authedWSWasNil  atomic.Bool
		stopCalledEarly atomic.Bool
	)

	if !c.goTracked(func() {
		close(workerStarted)
		<-loginCtx.Done()
		// Simulate a tracked worker finishing up after loginCtx cancels;
		// StopReceiveLoops must not nil sm.AuthedWS until c.wg.Wait returns.
		time.Sleep(15 * time.Millisecond)

		if stopCalled.Load() {
			stopCalledEarly.Store(true)
		}

		if sm.AuthedWS == nil {
			authedWSWasNil.Store(true)
		}
	}) {
		t.Fatal("expected tracked worker to start")
	}

	<-workerStarted

	// Concurrent WsPing calls throughout Logout (including StopReceiveLoops)
	// must not race with StopReceiveLoops niling sm.AuthedWS.
	var logoutDone atomic.Bool

	pingDone := make(chan struct{})

	go func() {
		defer close(pingDone)

		for !logoutDone.Load() {
			_ = c.WsPing(t.Context())
		}
	}()

	err := c.Logout(t.Context())

	logoutDone.Store(true)

	if err != nil {
		t.Fatalf("Logout() error = %v", err)
	}

	<-pingDone

	if !stopCalled.Load() {
		t.Fatal("expected StopReceiveLoops to be invoked during Logout")
	}

	if stopCalledEarly.Load() || authedWSWasNil.Load() {
		t.Fatalf("StopReceiveLoops ran before tracked workers exited (stopEarly=%v authedWSNil=%v)",
			stopCalledEarly.Load(), authedWSWasNil.Load())
	}
}

func TestSignalClientLogoutCancelsAndWaitsForSynchronousFetchGroup(t *testing.T) {
	c := New(Credentials{})

	loginCtx, cancel := context.WithCancel(t.Context())
	sm := &signalmeow.Client{
		AuthedWS: &web.SignalWebsocket{},
	}

	var stopCalled atomic.Bool

	c.stopReceiveLoopsFunc = func(cli *signalmeow.Client) error {
		stopCalled.Store(true)

		cli.AuthedWS = nil

		return nil
	}

	fetchStarted := make(chan struct{})

	var stopBeforeFetchExit atomic.Bool

	c.fetchGroupFunc = func(ctx context.Context, _ string) (*Group, error) {
		close(fetchStarted)
		<-ctx.Done()
		time.Sleep(15 * time.Millisecond)

		if stopCalled.Load() {
			stopBeforeFetchExit.Store(true)
		}

		return nil, ctx.Err()
	}

	c.Lock()
	c.Ctx = loginCtx
	c.loginCancel = cancel
	c.sm = sm
	c.Unlock()

	fetchErrCh := make(chan error, 1)

	go func() {
		_, err := c.FetchGroup(t.Context(), "grp-1")
		fetchErrCh <- err
	}()

	<-fetchStarted

	err := c.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout() error = %v", err)
	}

	select {
	case fetchErr := <-fetchErrCh:
		if !errors.Is(fetchErr, context.Canceled) {
			t.Fatalf("expected FetchGroup context.Canceled on Logout, got %v", fetchErr)
		}
	case <-time.After(time.Second):
		t.Fatal("FetchGroup did not exit on Logout")
	}

	if !stopCalled.Load() || stopBeforeFetchExit.Load() {
		t.Fatalf("expected StopReceiveLoops after FetchGroup exited (stopCalled=%v early=%v)",
			stopCalled.Load(), stopBeforeFetchExit.Load())
	}
}

func TestSignalClientLoginAbortErrPreservesAuthExpiredCause(t *testing.T) {
	c := New(Credentials{})

	loginCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cause := errors.New("HTTP 401 unauthorized")
	c.handleSessionLoggedOut(cause)

	err := c.loginAbortErr(loginCtx)
	if !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired, got %v", err)
	}

	if !errors.Is(err, cause) {
		t.Fatalf("expected underlying cause %v to be preserved, got %v", cause, err)
	}
}
