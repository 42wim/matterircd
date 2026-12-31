package mastodon

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/mattn/go-mastodon"
)

const (
	mastodonDialTimeout        = 5 * time.Second
	mastodonAPIResponseTimeout = 10 * time.Second
	mastodonStreamRespTimeout  = 30 * time.Second
	mastodonKeepAlive          = 30 * time.Second
	mastodonIdleConnTimeout    = 120 * time.Second
	mastodonH2SendPingTimeout  = 45 * time.Second
	mastodonH2PingTimeout      = 15 * time.Second

	suspendWatchdogInterval = 30 * time.Second
	suspendWatchdogDrift    = 15 * time.Second
)

var errSuspendResume = errors.New("system suspend/resume")

type trackedStreamBody struct {
	io.ReadCloser

	onEnd     func()
	onClose   func()
	once      sync.Once
	closeOnce sync.Once
}

func (b *trackedStreamBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && b.onEnd != nil {
		b.once.Do(b.onEnd)
	}

	return n, err
}

func (b *trackedStreamBody) Close() error {
	if b.onEnd != nil {
		b.once.Do(b.onEnd)
	}

	err := b.ReadCloser.Close()

	if b.onClose != nil {
		b.closeOnce.Do(b.onClose)
	}

	return err
}

type mastodonStreamTransport struct {
	mu              sync.RWMutex
	gen             uint64
	api             http.RoundTripper
	stream          http.RoundTripper
	skipTLSVerify   bool
	sharedTransport bool
	onStreamConnect func()
	onStreamEnd     func()

	apiCalls      atomic.Int64
	apiErrors     atomic.Int64
	apiRateLimits atomic.Int64
	apiTotalNs    atomic.Int64
}

func (t *mastodonStreamTransport) recordAPIStats(d time.Duration, resp *http.Response, err error) {
	t.apiCalls.Add(1)

	if d > 0 {
		t.apiTotalNs.Add(d.Nanoseconds())
	}

	if err != nil {
		t.apiErrors.Add(1)

		return
	}

	if resp == nil {
		return
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		t.apiRateLimits.Add(1)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		t.apiErrors.Add(1)
	}
}

func (t *mastodonStreamTransport) APIStats() bridge.APIStats {
	if t == nil {
		return bridge.APIStats{}
	}

	return bridge.APIStats{
		Calls:      t.apiCalls.Load(),
		Errors:     t.apiErrors.Load(),
		RateLimits: t.apiRateLimits.Load(),
		TotalMs:    t.apiTotalNs.Load() / int64(time.Millisecond),
	}
}

func closeTransportIdle(rt http.RoundTripper) {
	type idleCloser interface {
		CloseIdleConnections()
	}

	if c, ok := rt.(idleCloser); ok {
		c.CloseIdleConnections()
	}
}

func isMastodonStreamingRequest(req *http.Request) bool {
	return req != nil && req.URL != nil && strings.Contains(req.URL.Path, "/api/v1/streaming/")
}

func (t *mastodonStreamTransport) isRetired(gen uint64) bool {
	t.mu.RLock()
	retired := t.gen != gen && !t.sharedTransport
	t.mu.RUnlock()

	return retired
}

func (t *mastodonStreamTransport) closeIfRetired(gen uint64, rt http.RoundTripper) {
	if t.isRetired(gen) {
		closeTransportIdle(rt)
	}
}

func (t *mastodonStreamTransport) roundTripWithStats(rt http.RoundTripper, req *http.Request, streaming bool) (*http.Response, error) {
	if streaming {
		return rt.RoundTrip(req)
	}

	start := time.Now()
	resp, err := rt.RoundTrip(req)
	t.recordAPIStats(time.Since(start), resp, err)

	return resp, err
}

func (t *mastodonStreamTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req != nil && req.Header.Get("User-Agent") == "" {
		req = req.Clone(req.Context())
		if req.Header == nil {
			req.Header = make(http.Header)
		}

		req.Header.Set("User-Agent", config.UserAgent)
	}

	streaming := isMastodonStreamingRequest(req)

	t.mu.RLock()
	gen := t.gen

	rt := t.api
	if streaming && t.stream != nil {
		rt = t.stream
	}

	t.mu.RUnlock()

	resp, err := t.roundTripWithStats(rt, req, streaming)
	if err != nil {
		t.closeIfRetired(gen, rt)

		return nil, err
	}

	if streaming && resp != nil && resp.StatusCode == http.StatusOK && resp.Body != nil {
		var reqErr error
		if req != nil {
			reqErr = req.Context().Err()
		}

		if reqErr != nil || t.isRetired(gen) {
			_ = resp.Body.Close()

			t.closeIfRetired(gen, rt)

			return nil, cmp.Or(reqErr, context.Canceled)
		}

		resp.Body = &trackedStreamBody{
			ReadCloser: resp.Body,
			onEnd:      t.onStreamEnd,
			onClose: func() {
				t.closeIfRetired(gen, rt)
			},
		}

		if t.onStreamConnect != nil {
			t.onStreamConnect()
		}
	}

	return resp, nil
}

func (t *mastodonStreamTransport) CloseIdleConnections() {
	t.mu.RLock()
	api := t.api
	stream := t.stream
	shared := t.sharedTransport
	t.mu.RUnlock()

	closeTransportIdle(api)

	if !shared {
		closeTransportIdle(stream)
	}
}

// ResetConnections replaces the tuned api and stream transports with fresh
// pools and closes idle sockets on the retired transports. Unlike
// CloseIdleConnections alone, swapping the transport ensures a post-wake SSE
// reconnect never multiplexes onto a dead pre-sleep HTTP/2 ClientConn that
// still had an active stream when reset ran.
func (t *mastodonStreamTransport) ResetConnections() {
	t.mu.Lock()

	if t.sharedTransport {
		api := t.api
		t.mu.Unlock()

		closeTransportIdle(api)

		return
	}

	stdBase, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		api := t.api
		stream := t.stream
		t.mu.Unlock()

		closeTransportIdle(api)
		closeTransportIdle(stream)

		return
	}

	oldAPI := t.api
	oldStream := t.stream
	t.api = newBaseMastodonTransport(stdBase, t.skipTLSVerify, mastodonAPIResponseTimeout)
	t.stream = newBaseMastodonTransport(stdBase, t.skipTLSVerify, mastodonStreamRespTimeout)
	t.gen++
	t.mu.Unlock()

	closeTransportIdle(oldAPI)
	closeTransportIdle(oldStream)
}

func newBaseMastodonTransport(stdBase *http.Transport, skipTLSVerify bool, responseHeaderTimeout time.Duration) *http.Transport {
	tr := stdBase.Clone()
	tr.Proxy = http.ProxyFromEnvironment
	tr.DialContext = (&net.Dialer{
		Timeout:   mastodonDialTimeout,
		KeepAlive: mastodonKeepAlive,
	}).DialContext
	tr.ForceAttemptHTTP2 = true
	tr.MaxIdleConns = 100
	tr.MaxIdleConnsPerHost = 10
	tr.IdleConnTimeout = mastodonIdleConnTimeout
	tr.TLSHandshakeTimeout = mastodonDialTimeout
	tr.ExpectContinueTimeout = time.Second
	tr.ResponseHeaderTimeout = responseHeaderTimeout
	tr.HTTP2 = &http.HTTP2Config{
		SendPingTimeout: mastodonH2SendPingTimeout,
		PingTimeout:     mastodonH2PingTimeout,
	}

	if skipTLSVerify {
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec
		} else {
			tr.TLSClientConfig = tr.TLSClientConfig.Clone()
			tr.TLSClientConfig.InsecureSkipVerify = true
		}
	}

	return tr
}

func newMastodonTransport(skipTLSVerify bool, onStreamConnect, onStreamEnd func()) http.RoundTripper {
	base := http.DefaultTransport

	stdBase, ok := base.(*http.Transport)
	if !ok {
		// Preserve non-*http.Transport overrides (e.g. test host-rewriting RoundTrippers).
		return &mastodonStreamTransport{
			api:             base,
			stream:          base,
			sharedTransport: true,
			onStreamConnect: onStreamConnect,
			onStreamEnd:     onStreamEnd,
		}
	}

	return &mastodonStreamTransport{
		api:             newBaseMastodonTransport(stdBase, skipTLSVerify, mastodonAPIResponseTimeout),
		stream:          newBaseMastodonTransport(stdBase, skipTLSVerify, mastodonStreamRespTimeout),
		skipTLSVerify:   skipTLSVerify,
		onStreamConnect: onStreamConnect,
		onStreamEnd:     onStreamEnd,
	}
}

func jitterBackoff(base time.Duration) time.Duration {
	if base <= 1 {
		return base
	}

	jitter, err := rand.Int(rand.Reader, big.NewInt(int64(base/2)+1))
	if err != nil {
		return base
	}

	return base + time.Duration(jitter.Int64())
}

func (m *Mastodon) openStream(ctx context.Context, mc *mastodon.Client) (chan mastodon.Event, error) {
	if m.streamOpener != nil {
		return m.streamOpener(ctx)
	}

	if mc == nil {
		return nil, errors.New("mastodon: client not initialized")
	}

	return mc.StreamingUser(ctx)
}

func (m *Mastodon) beginStreamAttempt() (context.Context, context.CancelFunc) {
	parent := m.ctx
	if parent == nil {
		parent = context.Background()
	}

	return m.beginStreamAttemptFor(parent)
}

func (m *Mastodon) beginStreamAttemptFor(parent context.Context) (context.Context, context.CancelFunc) {
	streamCtx, cancel := context.WithCancel(parent)

	m.streamMu.Lock()
	m.resetSuspendWatchdog()
	m.streamCtx = streamCtx
	m.streamCancel = cancel
	m.streamRestarted = false
	m.streamMu.Unlock()

	return streamCtx, cancel
}

func (m *Mastodon) endStreamAttempt(cancel context.CancelFunc) bool {
	m.streamMu.Lock()
	restarted := m.streamRestarted
	m.streamCtx = nil
	m.streamCancel = nil
	m.streamRestarted = false
	m.streamMu.Unlock()

	if cancel != nil {
		cancel()
	}

	return restarted
}

func (m *Mastodon) claimActiveStreamCancel(resetSeq uint64) context.CancelFunc {
	m.streamMu.Lock()
	defer m.streamMu.Unlock()

	if m.streamCancel == nil || m.streamRestarted || m.watchdogResetSeq.Load() != resetSeq {
		return nil
	}

	m.streamRestarted = true

	return m.streamCancel
}

func (m *Mastodon) isStreamRestarted() bool {
	m.streamMu.Lock()
	restarted := m.streamRestarted
	m.streamMu.Unlock()

	return restarted
}

func (m *Mastodon) currentStreamState() (chan mastodon.Event, context.CancelFunc, <-chan struct{}) {
	m.streamMu.Lock()
	ch := m.eventChanIn
	cancel := m.streamCancel
	streamCtx := m.streamCtx
	m.streamMu.Unlock()

	var streamDone <-chan struct{}
	if streamCtx != nil {
		streamDone = streamCtx.Done()
	}

	return ch, cancel, streamDone
}

func (m *Mastodon) setEventChanIn(ch chan mastodon.Event) {
	m.streamMu.Lock()
	m.eventChanIn = ch
	m.streamMu.Unlock()
}

func (m *Mastodon) takeEventChanIn() chan mastodon.Event {
	m.streamMu.Lock()
	ch := m.eventChanIn
	m.eventChanIn = nil
	m.streamMu.Unlock()

	return ch
}

func (m *Mastodon) drainStreamChan(ch chan mastodon.Event) {
	if ch == nil {
		return
	}

	timeout := m.drainTimeout
	if timeout <= 0 {
		timeout = mastodonStreamDrainTimeout
	}

	go func() {
		timer := time.NewTimer(timeout)
		defer timer.Stop()

		for {
			select {
			case _, ok := <-ch:
				if !ok {
					return
				}
			case <-timer.C:
				return
			}
		}
	}()
}

func (m *Mastodon) resetConnections() {
	if m.mc == nil {
		return
	}

	if rt, ok := m.mc.Transport.(*mastodonStreamTransport); ok {
		rt.ResetConnections()

		return
	}

	m.mc.CloseIdleConnections()
}

func (m *Mastodon) onStreamConnected() {
	m.resetSuspendWatchdog()
	m.activeStreams.Add(1)

	if m.streamConnectedCh == nil {
		return
	}

	select {
	case m.streamConnectedCh <- struct{}{}:
	default:
	}
}

func (m *Mastodon) onStreamEnded() {
	m.activeStreams.Add(-1)
}

func (m *Mastodon) maybeMarkStreamReconnected() bool {
	if m.isSessionDone() || m.activeStreams.Load() <= 0 {
		return false
	}

	if !m.connected.Swap(true) && m.onConnect != nil {
		go m.runOnConnect()
	}

	return true
}

func (m *Mastodon) watchdogNow() time.Time {
	if m.watchdogClock != nil {
		return m.watchdogClock()
	}

	return time.Now()
}

func (m *Mastodon) resetSuspendWatchdog() {
	m.resetSuspendWatchdogAt(m.watchdogNow())
}

func (m *Mastodon) resetSuspendWatchdogAt(now time.Time) {
	m.watchdogResetWall.Store(now.Round(0).UnixNano())
	m.watchdogResetSeq.Add(1)
}

func (m *Mastodon) runSuspendWatchdog() {
	ticker := time.NewTicker(suspendWatchdogInterval)
	defer ticker.Stop()

	m.runSuspendWatchdogLoop(m.ctx, ticker.C, m.watchdogNow, suspendWatchdogInterval+suspendWatchdogDrift)
}

func (m *Mastodon) runSuspendWatchdogLoop(ctx context.Context, tickCh <-chan time.Time, nowFn func() time.Time, threshold time.Duration) {
	// Strip monotonic reading via .Round(0) so wall-clock jumps across laptop
	// suspend/resume are detected immediately on the first tick after wake.
	prevWall := nowFn().Round(0)

	for {
		select {
		case <-ctx.Done():
			return
		case <-tickCh:
			resetSeq := m.watchdogResetSeq.Load()
			nowWall := nowFn().Round(0)

			effectivePrev := prevWall

			if resetNano := m.watchdogResetWall.Load(); resetNano != 0 {
				resetWall := time.Unix(0, resetNano)
				if resetWall.After(effectivePrev) && !resetWall.After(nowWall) {
					effectivePrev = resetWall
				}
			}

			wallDelta := nowWall.Sub(effectivePrev)
			prevWall = nowWall

			if wallDelta <= threshold {
				continue
			}

			if m.watchdogResetSeq.Load() != resetSeq {
				continue
			}

			m.handleSuspendResumeForSeq(ctx, wallDelta, resetSeq)
		}
	}
}

func (m *Mastodon) handleSuspendResume(ctx context.Context, wallDelta time.Duration) {
	m.handleSuspendResumeForSeq(ctx, wallDelta, m.watchdogResetSeq.Load())
}

func (m *Mastodon) handleSuspendResumeForSeq(ctx context.Context, wallDelta time.Duration, resetSeq uint64) {
	if ctx != nil && ctx.Err() != nil {
		return
	}

	cancel := m.claimActiveStreamCancel(resetSeq)
	if cancel == nil {
		return
	}

	getMastodonLogger().Warnf("Mastodon wall-clock jump detected (%s, system suspend/resume); restarting stream", wallDelta.Round(time.Second))

	// Swap out pre-sleep HTTP/2 pools before canceling streamCtx so the
	// replacement SSE stream never multiplexes onto a dead active ClientConn.
	m.resetConnections()
	cancel()
}
