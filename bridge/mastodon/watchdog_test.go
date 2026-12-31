package mastodon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/mattn/go-mastodon"
	"github.com/spf13/pflag"
)

type fakeIdleCloserTransport struct {
	fn      func(*http.Request) (*http.Response, error)
	onClose func()
	calls   atomic.Int32
	closed  atomic.Int32
}

func (f *fakeIdleCloserTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.calls.Add(1)

	if f.fn != nil {
		return f.fn(req)
	}

	return nil, http.ErrNotSupported
}

func (f *fakeIdleCloserTransport) CloseIdleConnections() {
	f.closed.Add(1)

	if f.onClose != nil {
		f.onClose()
	}
}

type trackingStreamBody struct {
	closed atomic.Bool
}

func (b *trackingStreamBody) Read([]byte) (int, error) {
	return 0, io.EOF
}

func (b *trackingStreamBody) Close() error {
	b.closed.Store(true)

	return nil
}

type nonComparableIdleCloserTransport struct {
	closeFn func()
}

func (n nonComparableIdleCloserTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, http.ErrNotSupported
}

func (n nonComparableIdleCloserTransport) CloseIdleConnections() {
	if n.closeFn != nil {
		n.closeFn()
	}
}

func assertTunedMastodonHTTPTransport(t *testing.T, rt http.RoundTripper, wantRespTimeout time.Duration) *http.Transport {
	t.Helper()

	tr, ok := rt.(*http.Transport)
	if !ok {
		t.Fatalf("expected tuned *http.Transport, got %T", rt)
	}

	if !tr.ForceAttemptHTTP2 || tr.Proxy == nil || tr.DialContext == nil {
		t.Fatalf("expected HTTP/2, ProxyFromEnvironment, and DialContext configured: %#v", tr)
	}

	if tr.TLSHandshakeTimeout != mastodonDialTimeout || tr.IdleConnTimeout != mastodonIdleConnTimeout || tr.ResponseHeaderTimeout != wantRespTimeout {
		t.Fatalf("unexpected timeouts: tls=%s idle=%s respHeader=%s", tr.TLSHandshakeTimeout, tr.IdleConnTimeout, tr.ResponseHeaderTimeout)
	}

	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout != mastodonH2SendPingTimeout || tr.HTTP2.PingTimeout != mastodonH2PingTimeout {
		t.Fatalf("unexpected HTTP2 config: %#v", tr.HTTP2)
	}

	if tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("expected InsecureSkipVerify=false when skipTLSVerify=false")
	}

	return tr
}

func TestNewMastodonTransport(t *testing.T) {
	rt, ok := newMastodonTransport(false, nil, nil).(*mastodonStreamTransport)
	if !ok {
		t.Fatalf("expected *mastodonStreamTransport, got %T", newMastodonTransport(false, nil, nil))
	}

	apiTr := assertTunedMastodonHTTPTransport(t, rt.api, mastodonAPIResponseTimeout)
	streamTr := assertTunedMastodonHTTPTransport(t, rt.stream, mastodonStreamRespTimeout)

	if apiTr == streamTr {
		t.Fatal("expected split api and stream transports")
	}
}

func TestNewMastodonTransportSkipTLSAndCloseIdle(t *testing.T) {
	// SkipTLSVerify clones both split transports and sets InsecureSkipVerify without mutating default transport.
	skipRT, ok := newMastodonTransport(true, nil, nil).(*mastodonStreamTransport)
	if !ok {
		t.Fatal("expected *mastodonStreamTransport for skipTLSVerify")
	}

	for _, candidate := range []http.RoundTripper{skipRT.api, skipRT.stream} {
		skipTr, ok := candidate.(*http.Transport)
		if !ok || skipTr.TLSClientConfig == nil || !skipTr.TLSClientConfig.InsecureSkipVerify {
			t.Fatalf("expected *http.Transport with InsecureSkipVerify=true, got %#v", candidate)
		}
	}

	// CloseIdleConnections delegates to both split transports.
	fakeAPI := &fakeIdleCloserTransport{}
	fakeStream := &fakeIdleCloserTransport{}
	client := &http.Client{
		Transport: &mastodonStreamTransport{api: fakeAPI, stream: fakeStream},
	}
	client.CloseIdleConnections()

	if fakeAPI.closed.Load() != 1 || fakeStream.closed.Load() != 1 {
		t.Fatalf("expected CloseIdleConnections delegated once to both pools, got api=%d stream=%d", fakeAPI.closed.Load(), fakeStream.closed.Load())
	}
}

func TestNewMastodonTransportPreservesCustomDefaultTransport(t *testing.T) {
	orig := http.DefaultTransport

	t.Cleanup(func() {
		http.DefaultTransport = orig
	})

	custom := &fakeIdleCloserTransport{}
	http.DefaultTransport = custom

	rt, ok := newMastodonTransport(false, nil, nil).(*mastodonStreamTransport)
	if !ok {
		t.Fatal("expected *mastodonStreamTransport")
	}

	if rt.api != custom || rt.stream != custom {
		t.Fatalf("expected custom http.DefaultTransport preserved verbatim, got api=%T stream=%T", rt.api, rt.stream)
	}

	// Shared custom transport is closed once by CloseIdleConnections.
	rt.CloseIdleConnections()

	if custom.closed.Load() != 1 {
		t.Fatalf("expected shared custom transport closed once, got %d", custom.closed.Load())
	}

	// Non-comparable value-type custom RoundTripper does not panic in CloseIdleConnections.
	var nonComparableClosed atomic.Int32

	http.DefaultTransport = nonComparableIdleCloserTransport{
		closeFn: func() { nonComparableClosed.Add(1) },
	}

	ncRT, ok := newMastodonTransport(false, nil, nil).(*mastodonStreamTransport)
	if !ok {
		t.Fatal("expected *mastodonStreamTransport for non-comparable DefaultTransport")
	}

	if !ncRT.sharedTransport {
		t.Fatal("expected sharedTransport=true for custom http.DefaultTransport")
	}

	ncRT.CloseIdleConnections()

	if nonComparableClosed.Load() != 1 {
		t.Fatalf("expected non-comparable custom transport closed once, got %d", nonComparableClosed.Load())
	}
}

func roundTripTestRequest(t *testing.T, rt http.RoundTripper, rawURL string) *http.Response {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatalf("build request %s: %v", rawURL, err)
	}

	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip %s failed: %v", rawURL, err)
	}

	return resp
}

func TestMastodonStreamTransportRoutesAPIAndStream(t *testing.T) {
	okResp := func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       http.NoBody,
		}, nil
	}

	var (
		connected atomic.Int32
		ended     atomic.Int32
	)

	apiRT := &fakeIdleCloserTransport{fn: okResp}
	streamRT := &fakeIdleCloserTransport{fn: okResp}
	rt := &mastodonStreamTransport{
		api:             apiRT,
		stream:          streamRT,
		onStreamConnect: func() { connected.Add(1) },
		onStreamEnd:     func() { ended.Add(1) },
	}

	apiResp := roundTripTestRequest(t, rt, "https://mastodon.example/api/v1/instance")

	err := apiResp.Body.Close()
	if err != nil {
		t.Fatalf("close api body: %v", err)
	}

	if apiRT.calls.Load() != 1 || streamRT.calls.Load() != 0 || connected.Load() != 0 || ended.Load() != 0 {
		t.Fatalf("unexpected api routing: api=%d stream=%d connected=%d ended=%d",
			apiRT.calls.Load(), streamRT.calls.Load(), connected.Load(), ended.Load())
	}

	streamResp := roundTripTestRequest(t, rt, "https://streaming.mastodon.example/api/v1/streaming/user")

	if apiRT.calls.Load() != 1 || streamRT.calls.Load() != 1 || connected.Load() != 1 || ended.Load() != 0 {
		t.Fatalf("unexpected stream routing before close: api=%d stream=%d connected=%d ended=%d",
			apiRT.calls.Load(), streamRT.calls.Load(), connected.Load(), ended.Load())
	}

	err = streamResp.Body.Close()
	if err != nil {
		t.Fatalf("close stream body: %v", err)
	}

	if ended.Load() != 1 {
		t.Fatalf("expected onStreamEnd called once on stream close, got %d", ended.Load())
	}
}

func TestMastodonStreamTransportResetConnections(t *testing.T) {
	rt, ok := newMastodonTransport(true, nil, nil).(*mastodonStreamTransport)
	if !ok {
		t.Fatal("expected *mastodonStreamTransport")
	}

	origAPI := rt.api
	origStream := rt.stream

	rt.ResetConnections()

	newAPI := assertTunedMastodonHTTPTransportSkipTLS(t, rt.api, mastodonAPIResponseTimeout, true)
	newStream := assertTunedMastodonHTTPTransportSkipTLS(t, rt.stream, mastodonStreamRespTimeout, true)

	if newAPI == origAPI || newStream == origStream {
		t.Fatal("expected ResetConnections to swap both api and stream transports")
	}

	// Closing a stream opened before ResetConnections closes idle sockets on the
	// retired pool AFTER the underlying body closes, even if Read already errored.
	body := &trackingStreamBody{}

	var (
		closedAfterBody atomic.Bool
		endedCount      atomic.Int32
	)

	retiredStream := &fakeIdleCloserTransport{
		fn: func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       body,
			}, nil
		},
		onClose: func() {
			if body.closed.Load() {
				closedAfterBody.Store(true)
			}
		},
	}
	retiredAPI := &fakeIdleCloserTransport{}
	swapped := &mastodonStreamTransport{
		api:         retiredAPI,
		stream:      retiredStream,
		onStreamEnd: func() { endedCount.Add(1) },
	}

	streamResp := roundTripTestRequest(t, swapped, "https://mastodon.example/api/v1/streaming/user")

	swapped.ResetConnections()

	if retiredAPI.closed.Load() != 1 || retiredStream.closed.Load() != 1 {
		t.Fatalf("expected ResetConnections to close retired pools once, got api=%d stream=%d",
			retiredAPI.closed.Load(), retiredStream.closed.Load())
	}

	// Simulate Read returning EOF/context.Canceled prior to defer resp.Body.Close().
	buf := make([]byte, 1)

	_, readErr := streamResp.Body.Read(buf)
	if !errors.Is(readErr, io.EOF) {
		t.Fatalf("expected io.EOF from Read, got %v", readErr)
	}

	if endedCount.Load() != 1 {
		t.Fatalf("expected onStreamEnd fired on Read error, got %d", endedCount.Load())
	}

	if retiredStream.closed.Load() != 1 {
		t.Fatalf("expected retired pool NOT closed before resp.Body.Close(), got %d", retiredStream.closed.Load())
	}

	err := streamResp.Body.Close()
	if err != nil {
		t.Fatalf("close retired stream body: %v", err)
	}

	if retiredStream.closed.Load() != 2 || !closedAfterBody.Load() {
		t.Fatalf("expected retired stream pool closed after underlying body close, closed=%d afterBody=%v",
			retiredStream.closed.Load(), closedAfterBody.Load())
	}
}

func TestMastodonStreamTransportSkipsConnectOnCanceledRoundTrip(t *testing.T) {
	body := &trackingStreamBody{}

	var (
		connected atomic.Int32
		ended     atomic.Int32
	)

	reqCtx, cancel := context.WithCancel(t.Context())
	streamRT := &fakeIdleCloserTransport{
		fn: func(*http.Request) (*http.Response, error) {
			cancel()

			return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
		},
	}
	rt := &mastodonStreamTransport{
		api:             &fakeIdleCloserTransport{},
		stream:          streamRT,
		onStreamConnect: func() { connected.Add(1) },
		onStreamEnd:     func() { ended.Add(1) },
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "https://mastodon.example/api/v1/streaming/user", nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := rt.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if !errors.Is(err, context.Canceled) || resp != nil {
		t.Fatalf("expected (nil, context.Canceled), got (%v, %v)", resp, err)
	}

	if !body.closed.Load() {
		t.Fatal("expected canceled streaming response body to be closed")
	}

	if connected.Load() != 0 || ended.Load() != 0 {
		t.Fatalf("expected no stream callbacks on canceled RoundTrip, got connected=%d ended=%d", connected.Load(), ended.Load())
	}
}

func TestMastodonStreamTransportSkipsConnectOnRetiredRoundTrip(t *testing.T) {
	body := &trackingStreamBody{}

	var (
		connected       atomic.Int32
		ended           atomic.Int32
		closedAfterBody atomic.Bool
		rt              *mastodonStreamTransport
	)

	retiredStream := &fakeIdleCloserTransport{
		fn: func(*http.Request) (*http.Response, error) {
			rt.ResetConnections()

			return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
		},
		onClose: func() {
			if body.closed.Load() {
				closedAfterBody.Store(true)
			}
		},
	}
	rt = &mastodonStreamTransport{
		api:             &fakeIdleCloserTransport{},
		stream:          retiredStream,
		onStreamConnect: func() { connected.Add(1) },
		onStreamEnd:     func() { ended.Add(1) },
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://mastodon.example/api/v1/streaming/user", nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := rt.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if !errors.Is(err, context.Canceled) || resp != nil {
		t.Fatalf("expected (nil, context.Canceled), got (%v, %v)", resp, err)
	}

	if !body.closed.Load() {
		t.Fatal("expected retired streaming response body to be closed")
	}

	if retiredStream.closed.Load() != 2 || !closedAfterBody.Load() {
		t.Fatalf("expected retired stream pool closed after body close, closed=%d afterBody=%v", retiredStream.closed.Load(), closedAfterBody.Load())
	}

	if connected.Load() != 0 || ended.Load() != 0 {
		t.Fatalf("expected no stream callbacks on retired RoundTrip, got connected=%d ended=%d", connected.Load(), ended.Load())
	}
}

func TestHandleStreamErrorResetsConnectionsOnlyWhenUnrecovered(t *testing.T) {
	rt, ok := newMastodonTransport(false, nil, nil).(*mastodonStreamTransport)
	if !ok {
		t.Fatal("expected *mastodonStreamTransport")
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	mc := &mastodon.Client{}
	mc.Transport = rt

	m := &Mastodon{
		mc:                mc,
		ctx:               ctx,
		cancel:            cancel,
		streamConnectedCh: make(chan struct{}, 1),
	}
	m.connected.Store(true)

	// When a replacement stream is already active, handleStreamError skips ResetConnections.
	m.activeStreams.Store(1)

	origStream := rt.stream

	stop, _ := m.handleStreamError(errors.New("stale error"), ctx.Done(), nil, time.Millisecond, time.Millisecond, time.Second)
	if stop {
		t.Fatal("expected handleStreamError not to stop on recovered stream")
	}

	if rt.stream != origStream {
		t.Fatal("expected ResetConnections skipped when replacement stream is already active")
	}

	// When unrecovered, handleStreamError swaps transports before sleeping for backoff.
	m.activeStreams.Store(0)

	stop, _ = m.handleStreamError(errors.New("timeout awaiting response headers"), ctx.Done(), nil, time.Millisecond, time.Millisecond, time.Second)
	if stop {
		t.Fatal("expected handleStreamError not to stop on transient error")
	}

	if rt.stream == origStream {
		t.Fatal("expected ResetConnections to swap stream transport on unrecovered stream error")
	}
}

func TestMastodonStreamTransportResetConnectionsSharedCustom(t *testing.T) {
	orig := http.DefaultTransport

	t.Cleanup(func() {
		http.DefaultTransport = orig
	})

	custom := &fakeIdleCloserTransport{}
	http.DefaultTransport = custom

	rt, ok := newMastodonTransport(false, nil, nil).(*mastodonStreamTransport)
	if !ok {
		t.Fatal("expected *mastodonStreamTransport")
	}

	rt.ResetConnections()

	if rt.api != custom || rt.stream != custom {
		t.Fatal("expected ResetConnections to preserve custom http.DefaultTransport verbatim")
	}

	if custom.closed.Load() != 1 {
		t.Fatalf("expected shared custom transport closed once on reset, got %d", custom.closed.Load())
	}
}

func assertTunedMastodonHTTPTransportSkipTLS(t *testing.T, rt http.RoundTripper, wantRespTimeout time.Duration, wantSkipTLS bool) *http.Transport {
	t.Helper()

	tr, ok := rt.(*http.Transport)
	if !ok {
		t.Fatalf("expected tuned *http.Transport, got %T", rt)
	}

	if tr.TLSHandshakeTimeout != mastodonDialTimeout || tr.ResponseHeaderTimeout != wantRespTimeout {
		t.Fatalf("unexpected timeouts: tls=%s respHeader=%s", tr.TLSHandshakeTimeout, tr.ResponseHeaderTimeout)
	}

	gotSkipTLS := tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify
	if gotSkipTLS != wantSkipTLS {
		t.Fatalf("InsecureSkipVerify=%v, want %v", gotSkipTLS, wantSkipTLS)
	}

	return tr
}

func TestJitterBackoff(t *testing.T) {
	for _, edge := range []time.Duration{-time.Second, 0, 1} {
		if got := jitterBackoff(edge); got != edge {
			t.Fatalf("jitterBackoff(%v) = %v, want %v", edge, got, edge)
		}
	}

	for _, base := range []time.Duration{mastodonInitialBackoff, mastodonMaxBackoff} {
		maxWait := base + base/2
		seen := make(map[time.Duration]struct{}, 64)

		for range 64 {
			got := jitterBackoff(base)
			if got < base || got > maxWait {
				t.Fatalf("jitterBackoff(%s) = %s, want within [%s, %s]", base, got, base, maxWait)
			}

			seen[got] = struct{}{}
		}

		if len(seen) < 2 {
			t.Fatalf("expected jittered distribution for base=%s, got %v", base, seen)
		}
	}
}

func TestSuspendWatchdogLoop(t *testing.T) {
	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)
	)

	nowCalled := make(chan struct{}, 16)
	nowFn := func() time.Time {
		clockMu.Lock()
		cur := now
		clockMu.Unlock()

		nowCalled <- struct{}{}

		return cur
	}
	step := func(tickCh chan<- time.Time, d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		cur := now
		clockMu.Unlock()

		tickCh <- cur

		<-nowCalled
	}

	ctx, cancel := context.WithCancel(t.Context())
	m := &Mastodon{
		ctx:    ctx,
		cancel: cancel,
	}

	streamCtx1, cancelStream1 := m.beginStreamAttempt()
	defer cancelStream1()

	tickCh := make(chan time.Time)
	done := make(chan struct{})

	go func() {
		defer close(done)

		m.runSuspendWatchdogLoop(ctx, tickCh, nowFn, suspendWatchdogInterval+suspendWatchdogDrift)
	}()

	// Wait for initial prevWall capture before advancing fake clock.
	<-nowCalled

	// Normal tick (30s), boundary drift (45s), and backward NTP jump must not cancel stream.
	step(tickCh, 30*time.Second)
	step(tickCh, 45*time.Second)
	step(tickCh, -5*time.Minute)
	step(tickCh, 30*time.Second)

	if streamCtx1.Err() != nil {
		t.Fatalf("expected streamCtx1 untouched for normal/backward ticks, got %v", streamCtx1.Err())
	}

	// Forward jump >45s cancels the active SSE stream context.
	step(tickCh, 2*time.Minute)

	select {
	case <-streamCtx1.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for suspend/resume stream cancel")
	}

	// Subsequent jump while restart is already in flight is deduplicated.
	step(tickCh, 2*time.Minute)

	if !m.endStreamAttempt(cancelStream1) {
		t.Fatal("expected endStreamAttempt to report restarted=true")
	}

	// Fresh stream attempt can be canceled by a later suspend/resume jump.
	streamCtx2, cancelStream2 := m.beginStreamAttempt()
	defer cancelStream2()

	step(tickCh, 2*time.Minute)

	select {
	case <-streamCtx2.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second suspend/resume stream cancel")
	}

	if !m.endStreamAttempt(cancelStream2) {
		t.Fatal("expected second endStreamAttempt to report restarted=true")
	}

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("suspend watchdog did not exit on context cancellation")
	}
}

func TestMastodonSuspendWatchdogSkipsPostWakeReconnect(t *testing.T) {
	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 26, 7, 23, 49, 0, time.UTC)
	)

	pureNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()

		return now
	}

	nowCalled := make(chan struct{}, 16)
	nowFn := func() time.Time {
		cur := pureNow()

		nowCalled <- struct{}{}

		return cur
	}
	advance := func(d time.Duration) time.Time {
		clockMu.Lock()
		now = now.Add(d)
		cur := now
		clockMu.Unlock()

		return cur
	}

	ctx, cancel := context.WithCancel(t.Context())
	m := &Mastodon{
		ctx:           ctx,
		cancel:        cancel,
		watchdogClock: pureNow,
	}

	streamCtx1, cancelStream1 := m.beginStreamAttempt()
	defer cancelStream1()

	tickCh := make(chan time.Time)
	done := make(chan struct{})

	go func() {
		defer close(done)

		m.runSuspendWatchdogLoop(ctx, tickCh, nowFn, suspendWatchdogInterval+suspendWatchdogDrift)
	}()

	<-nowCalled

	// Simulate 12-minute suspend followed by automatic post-wake stream reconnect
	// 15 seconds before the standalone 30s watchdog ticker fires.
	advance(11*time.Minute + 46*time.Second)
	m.onStreamConnected()

	tickCh <- advance(15 * time.Second)

	<-nowCalled

	if streamCtx1.Err() != nil {
		t.Fatalf("expected post-wake reconnected stream untouched, got %v", streamCtx1.Err())
	}

	// Stale resetSeq from a racing tick must not cancel a newly established stream.
	staleSeq := m.watchdogResetSeq.Load()
	m.onStreamConnected()
	m.handleSuspendResumeForSeq(ctx, 12*time.Minute, staleSeq)

	if streamCtx1.Err() != nil {
		t.Fatalf("expected stale resetSeq to skip canceling fresh stream, got %v", streamCtx1.Err())
	}

	// Pre-sleep reconnect followed by a 12-minute sleep must still trigger restart.
	advance(3 * time.Second)
	m.onStreamConnected()

	tickCh <- advance(12 * time.Minute)

	<-nowCalled

	select {
	case <-streamCtx1.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("expected pre-sleep reconnected stream to cancel after subsequent suspend")
	}

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("suspend watchdog did not exit on context cancellation")
	}
}

func newMastodonTestConfig(t *testing.T, serverURL string) *config.Config {
	t.Helper()

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")
	cfgContent := fmt.Sprintf("[mastodon]\nDefaultServer = %q\nAccessToken = \"test-token\"\n", serverURL)

	err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	return cfg
}

func waitMastodonSignal(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()

	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func waitMastodonErr(t *testing.T, ch <-chan error, label string) error {
	t.Helper()

	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)

		return nil
	}
}

func assertNoMastodonErr(t *testing.T, ch <-chan error, label string) {
	t.Helper()

	select {
	case extraErr := <-ch:
		t.Fatalf("unexpected %s: %v", label, extraErr)
	case <-time.After(50 * time.Millisecond):
	}
}

func writeSSE(w http.ResponseWriter, payload string) {
	_, _ = w.Write([]byte(payload))

	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func newMastodonSSEServer(t *testing.T, onStream func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/accounts/verify_credentials":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"1","username":"alice","acct":"alice"}`))
		case "/api/v1/instance":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"uri":"example.org","urls":{}}`))
		case "/api/v1/streaming/user":
			onStream(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestMastodonSuspendWatchdogRestartsHungSSEStream(t *testing.T) {
	var streamCalls atomic.Int32

	stream1Entered := make(chan struct{}, 1)
	stream1Canceled := make(chan struct{}, 1)
	stream2Entered := make(chan struct{}, 1)

	srv := newMastodonSSEServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		switch streamCalls.Add(1) {
		case 1:
			writeSSE(w, ":thump\n\n")

			stream1Entered <- struct{}{}

			<-r.Context().Done()

			stream1Canceled <- struct{}{}
		case 2:
			// Send only heartbeat first so recovery is driven by HTTP 200 OK even on a quiet timeline.
			writeSSE(w, ":thump\n\n")

			stream2Entered <- struct{}{}

			writeSSE(w, "event: update\ndata: {\"account\":{\"username\":\"bob\",\"acct\":\"bob\"},\"content\":\"<p>after wake</p>\"}\n\n")

			<-r.Context().Done()
		default:
			<-r.Context().Done()
		}
	})
	defer srv.Close()

	cfg := newMastodonTestConfig(t, srv.URL)
	eventChan := make(chan *bridge.Event, 8)

	var (
		connectCount atomic.Int32
		orderMu      sync.Mutex
		order        []string
	)

	record := func(ev string) {
		orderMu.Lock()

		order = append(order, ev)

		orderMu.Unlock()
	}

	reconnectedCh := make(chan struct{}, 2)
	wsErrCh := make(chan error, 4)

	br, err := New(t.Context(), cfg, bridge.Credentials{}, eventChan, func() {
		if connectCount.Add(1) > 1 {
			record("reconnect")

			reconnectedCh <- struct{}{}
		}
	}, func(err error) {
		// Brief delay proves handleMastodon waits for onWsError before opening the replacement SSE stream.
		time.Sleep(25 * time.Millisecond)
		record("disconnect")

		wsErrCh <- err
	})
	if err != nil {
		t.Fatal(err)
	}

	m, ok := br.(*Mastodon)
	if !ok {
		t.Fatalf("expected *Mastodon, got %T", br)
	}

	defer func() {
		_ = m.Logout(t.Context())
	}()

	waitMastodonSignal(t, stream1Entered, "initial SSE stream")

	// Simulate wake from 2 minutes of suspend.
	m.handleSuspendResume(m.ctx, 2*time.Minute)

	waitMastodonSignal(t, stream1Canceled, "hung SSE stream cancel")
	waitMastodonSignal(t, stream2Entered, "replacement SSE stream")
	waitMastodonSignal(t, reconnectedCh, "post-wake reconnect callback")

	gotErr := waitMastodonErr(t, wsErrCh, "suspend/resume onWsError")
	if !errors.Is(gotErr, errSuspendResume) {
		t.Fatalf("expected errSuspendResume, got %v", gotErr)
	}

	if !m.Connected() {
		t.Fatal("expected Connected()=true after replacement stream HTTP 200")
	}

	orderMu.Lock()
	gotOrder := slices.Clone(order)
	orderMu.Unlock()

	if !slices.Equal(gotOrder, []string{"disconnect", "reconnect"}) {
		t.Fatalf("expected [disconnect reconnect] ordering, got %v", gotOrder)
	}

	select {
	case ev := <-eventChan:
		cm, ok := ev.Data.(*bridge.ChannelMessageEvent)
		if !ok || cm.Text != "after wake" {
			t.Fatalf("unexpected post-wake event: %#v", ev.Data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for post-wake status event")
	}

	err = m.Logout(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	assertNoMastodonErr(t, wsErrCh, "onWsError after Logout")
}

func TestMastodonStreamRecoversOnQuietHTTP200(t *testing.T) {
	var streamCalls atomic.Int32

	srv := newMastodonSSEServer(t, func(w http.ResponseWriter, r *http.Request) {
		if streamCalls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"bad gateway"}`))

			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		writeSSE(w, ":thump\n\n")

		<-r.Context().Done()
	})
	defer srv.Close()

	cfg := newMastodonTestConfig(t, srv.URL)

	var (
		connectCount atomic.Int32
		orderMu      sync.Mutex
		order        []string
	)

	record := func(ev string) {
		orderMu.Lock()

		order = append(order, ev)

		orderMu.Unlock()
	}

	reconnectedCh := make(chan struct{}, 2)
	wsErrCh := make(chan error, 4)

	br, err := New(t.Context(), cfg, bridge.Credentials{}, make(chan *bridge.Event, 4), func() {
		if connectCount.Add(1) > 1 {
			record("reconnect")

			reconnectedCh <- struct{}{}
		}
	}, func(err error) {
		// Delay onWsError while go-mastodon immediately retries HTTP 200 OK to verify
		// disconnect is never lost or reordered behind reconnect.
		time.Sleep(25 * time.Millisecond)
		record("disconnect")

		wsErrCh <- err
	})
	if err != nil {
		t.Fatal(err)
	}

	m, ok := br.(*Mastodon)
	if !ok {
		t.Fatalf("expected *Mastodon, got %T", br)
	}

	defer func() {
		_ = m.Logout(t.Context())
	}()

	gotErr := waitMastodonErr(t, wsErrCh, "transient 502 onWsError")
	if gotErr == nil || errors.Is(gotErr, bridge.ErrAuthExpired) {
		t.Fatalf("expected non-nil transient 502 error, got %v", gotErr)
	}

	// Quiet SSE stream (heartbeat only, no statuses) still recovers Connected() and triggers onConnect.
	waitMastodonSignal(t, reconnectedCh, "quiet HTTP 200 reconnect callback")

	if !m.Connected() {
		t.Fatal("expected Connected()=true after quiet HTTP 200 reconnect")
	}

	orderMu.Lock()
	gotOrder := slices.Clone(order)
	orderMu.Unlock()

	if !slices.Equal(gotOrder, []string{"disconnect", "reconnect"}) {
		t.Fatalf("expected [disconnect reconnect] ordering, got %v", gotOrder)
	}
}

func TestMastodonOnWsErrorLogoutDoesNotDeadlock(t *testing.T) {
	srv := newMastodonSSEServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":"bad gateway"}`))
	})
	defer srv.Close()

	cfg := newMastodonTestConfig(t, srv.URL)
	bridgeReady := make(chan bridge.Bridger, 1)
	logoutDone := make(chan struct{})

	br, err := New(t.Context(), cfg, bridge.Credentials{}, make(chan *bridge.Event, 4), nil, func(error) {
		b := <-bridgeReady
		_ = b.Logout(t.Context())

		close(logoutDone)
	})
	if err != nil {
		t.Fatal(err)
	}

	bridgeReady <- br

	waitMastodonSignal(t, logoutDone, "Logout inside onWsError")
}

func TestMastodonStreamTransportAPIStatsAndStreamingExclusion(t *testing.T) {
	apiCalls := 0
	fakeAPI := &fakeIdleCloserTransport{
		fn: func(_ *http.Request) (*http.Response, error) {
			apiCalls++

			switch apiCalls {
			case 1:
				time.Sleep(2 * time.Millisecond)

				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			case 2:
				return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
			case 3:
				return &http.Response{StatusCode: http.StatusTooManyRequests, Body: http.NoBody}, nil
			default:
				return nil, errors.New("connection reset")
			}
		},
	}

	fakeStream := &fakeIdleCloserTransport{
		fn: func(_ *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(http.NoBody)}, nil
		},
	}

	rt := &mastodonStreamTransport{api: fakeAPI, stream: fakeStream}

	for range 4 {
		req := httptest.NewRequest(http.MethodGet, "https://example.social/api/v1/accounts/verify_credentials", nil)

		resp, err := rt.RoundTrip(req)
		if err == nil && resp != nil {
			_ = resp.Body.Close()
		}
	}

	// Long-lived /api/v1/streaming/ requests must be excluded from REST API stats.
	streamReq := httptest.NewRequest(http.MethodGet, "https://example.social/api/v1/streaming/user", nil)

	streamResp, err := rt.RoundTrip(streamReq)
	if err != nil {
		t.Fatalf("streaming request failed: %v", err)
	}

	_ = streamResp.Body.Close()

	got := rt.APIStats()
	if got.Calls != 4 || got.Errors != 3 || got.RateLimits != 1 || got.TotalMs < 1 {
		t.Fatalf("unexpected APIStats: %+v", got)
	}

	// Verify Mastodon.GetAPIStats nil guards and delegation.
	var nilMastodon *Mastodon
	if st := nilMastodon.GetAPIStats(); st != (bridge.APIStats{}) {
		t.Fatalf("nil Mastodon.GetAPIStats() = %+v, want zero", st)
	}

	emptyMastodon := &Mastodon{}
	if st := emptyMastodon.GetAPIStats(); st != (bridge.APIStats{}) {
		t.Fatalf("empty Mastodon.GetAPIStats() = %+v, want zero", st)
	}

	m := &Mastodon{mc: &mastodon.Client{Client: http.Client{Transport: rt}}}
	if st := m.GetAPIStats(); st != got {
		t.Fatalf("Mastodon.GetAPIStats() = %+v, want %+v", st, got)
	}
}
