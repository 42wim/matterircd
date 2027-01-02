package googlechatclient

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jpillora/backoff"
	"github.com/sirupsen/logrus"
)

const (
	webChannelVersion          = "8"
	webChannelClientVersion    = "22"
	webChannelKeepaliveIntvl   = 2 * time.Minute
	webChannelWatchdogIntvl    = 30 * time.Second
	webChannelSuspendDrift     = 15 * time.Second
	webChannelIdleTimeout      = 5 * time.Minute
	pollFallbackInterval       = 5 * time.Second
	maxWebChannelChunkSize     = 8 << 20 // 8 MiB
	initialEventReconnectDelay = 250 * time.Millisecond
	maxEventBackoff            = 30 * time.Second
	minEventBackoff            = time.Second
	streamGroupSubBatchSize    = 50
)

// ErrRoutineReconnect indicates an expected server-initiated WebChannel
// session recycle (such as a "stop" control frame) rather than an unexpected
// network or server failure.
var ErrRoutineReconnect = errors.New("googlechatclient: routine connection recycle")

func (c *Client) startWebChannel(ctx context.Context) {
	c.wg.Go(func() {
		reconnecting := false

		for ctx.Err() == nil && !c.sessionExpired.Load() {
			if c.pollFallback() {
				c.runPollFallback(ctx, reconnecting)
			} else {
				c.webChannelLoop(ctx, reconnecting)
			}

			reconnecting = true
		}
	})
}

func (c *Client) setActiveStreamCancel(cancel context.CancelFunc) {
	c.streamMu.Lock()
	c.streamCancel = cancel
	c.streamMu.Unlock()
}

func (c *Client) cancelActiveStream() {
	c.streamMu.Lock()
	cancel := c.streamCancel
	c.streamCancel = nil
	c.streamMu.Unlock()

	if cancel != nil {
		cancel()
	}
}

func jitterInitialDelay(base time.Duration, jitter bool) time.Duration {
	if !jitter || base <= 1 {
		return base
	}

	n, err := rand.Int(rand.Reader, big.NewInt(int64(base/2)+1))
	if err != nil {
		return base
	}

	return base + time.Duration(n.Int64())
}

func nextWebChannelReconnectWait(sessionDur time.Duration, b *backoff.Backoff) time.Duration {
	if sessionDur > 30*time.Second {
		b.Reset()

		return jitterInitialDelay(initialEventReconnectDelay, b.Jitter)
	}

	return b.Duration()
}

func (c *Client) webChannelLoop(ctx context.Context, reconnecting bool) {
	b := &backoff.Backoff{
		Min:    minEventBackoff,
		Max:    maxEventBackoff,
		Factor: 2,
		Jitter: true,
	}

	for ctx.Err() == nil && !c.pollFallback() {
		sessionStart := time.Now()
		err := c.runWebChannelSession(ctx, reconnecting)

		if ctx.Err() != nil || c.pollFallback() {
			return
		}

		if errors.Is(err, ErrAuthExpired) {
			c.handleSessionExpired(err)

			return
		}

		reconnecting = true

		wait := nextWebChannelReconnectWait(time.Since(sessionStart), b)
		c.logger.Warnf("WebChannel session ended (%v); reconnecting in %s", c.redactErr(err), wait)

		sleepErr := sleepContext(ctx, wait)
		if sleepErr != nil {
			return
		}
	}
}

type webChannelSession struct {
	sid         string
	aid         atomic.Int64
	rid         atomic.Int64
	ofs         atomic.Int64
	sessionID   string
	sendMu      sync.Mutex
	drainBuf    [webChannelDrainBufSize]byte
	subMu       sync.Mutex
	subscribed  map[string]struct{}
	chunkReader *bufio.Reader // owned exclusively by the session's long-poll goroutine
}

func (c *Client) setActiveSession(sess *webChannelSession) {
	c.streamMu.Lock()
	c.activeSess = sess
	c.streamMu.Unlock()
}

func (c *Client) currentActiveSession() *webChannelSession {
	c.streamMu.Lock()
	defer c.streamMu.Unlock()

	return c.activeSess
}

func (c *Client) subscribeGroups(ctx context.Context, sess *webChannelSession, refs []protoGroupRef) {
	if sess == nil || len(refs) == 0 {
		return
	}

	var pending []protoGroupRef

	sess.subMu.Lock()

	for _, ref := range refs {
		if ref.ID == "" {
			continue
		}

		if _, ok := sess.subscribed[ref.ID]; ok {
			continue
		}

		sess.subscribed[ref.ID] = struct{}{}
		pending = append(pending, ref)
	}

	sess.subMu.Unlock()

	for chunk := range slices.Chunk(pending, streamGroupSubBatchSize) {
		kind := "subscribe"
		if c.apiTraceEnabled() {
			kind = fmt.Sprintf("subscribe(%d)", len(chunk))
		}

		subErr := c.sendStreamEvent(ctx, sess, kind, encodeStreamGroupSubscriptionRequest(chunk))
		if subErr != nil {
			c.logger.Warnf("WebChannel group subscription failed: %v", c.redactErr(subErr))

			sess.subMu.Lock()

			for _, ref := range chunk {
				delete(sess.subscribed, ref.ID)
			}

			sess.subMu.Unlock()
		}
	}
}

func (c *Client) subscribeGroup(ctx context.Context, ref protoGroupRef) {
	if ref.ID == "" {
		return
	}

	sess := c.currentActiveSession()
	if sess == nil {
		return
	}

	c.subscribeGroups(ctx, sess, []protoGroupRef{ref})
}

// SubscribeConversation subscribes the active WebChannel stream to real-time
// group events (including typing indicators) for convID.
func (c *Client) SubscribeConversation(ctx context.Context, convID string) {
	if convID == "" {
		return
	}

	c.subscribeGroup(ctx, c.protoGroupRefFor(convID))
}

func (c *Client) startWebChannelMonitors(
	sessionCtx context.Context,
	cancel context.CancelFunc,
	sess *webChannelSession,
) (<-chan error, <-chan struct{}) {
	keepaliveErrCh := make(chan error, 1)
	watchdogDone := make(chan struct{})

	c.wg.Go(func() {
		c.runWebChannelKeepalive(sessionCtx, cancel, sess, keepaliveErrCh)
	})

	c.wg.Go(func() {
		defer close(watchdogDone)

		c.runWebChannelWatchdog(sessionCtx, cancel, keepaliveErrCh)
	})

	return keepaliveErrCh, watchdogDone
}

func (c *Client) runWebChannelSession(ctx context.Context, reconnecting bool) error {
	sessionCtx, cancel := context.WithCancel(ctx)
	c.setActiveStreamCancel(cancel)

	var watchdogDone <-chan struct{}

	defer func() {
		cancel()

		if watchdogDone != nil {
			<-watchdogDone
		}

		c.setActiveSession(nil)
		c.setActiveStreamCancel(nil)
	}()

	if reconnecting {
		// Evict any dead half-open HTTP/2 connections left over from a network
		// drop or laptop suspend so registerWebChannel dials a fresh socket.
		c.closeIdleConnections()
		c.rotateCookiesIfStale(sessionCtx)
	}

	err := c.registerWebChannel(sessionCtx)
	if err != nil {
		return fmt.Errorf("register: %w", err)
	}

	sid, err := c.initWebChannelSID(sessionCtx)
	if err != nil {
		return fmt.Errorf("init: %w", err)
	}

	sess := &webChannelSession{
		sid:        sid,
		sessionID:  c.currentCSessionID(),
		subscribed: make(map[string]struct{}),
	}
	sess.rid.Store(1)

	err = c.sendStreamEvent(sessionCtx, sess, "initial_ping", encodeStreamPingRequest(true))
	if err != nil {
		return fmt.Errorf("initial ping: %w", err)
	}

	c.setActiveSession(sess)
	c.subscribeGroups(sessionCtx, sess, c.allGroupRefs())

	c.markStreamConnected(sessionCtx, sess, reconnecting)

	var keepaliveErrCh <-chan error

	keepaliveErrCh, watchdogDone = c.startWebChannelMonitors(sessionCtx, cancel, sess)
	streamErr := c.streamWebChannelLoop(sessionCtx, sess, keepaliveErrCh)

	cancel()
	<-watchdogDone

	c.markStreamDisconnected(ctx, streamErr)

	return streamErr
}

func (c *Client) rotateCookiesIfStale(ctx context.Context) {
	c.authMu.RLock()

	lastRotate := c.lastCookieRotate
	if lastRotate.IsZero() {
		lastRotate = c.tokenState.UpdatedAt
	}

	c.authMu.RUnlock()

	if !lastRotate.IsZero() && time.Since(lastRotate.Round(0)) < cookieRotateInterval {
		return
	}

	err := c.RotateCookies(ctx)
	if err != nil && ctx.Err() == nil {
		c.logger.Warnf("Reconnect RotateCookies failed: %v%s", c.redactErr(err), c.rotateCookiesFailureHint(err))
	}
}

func (c *Client) markStreamConnected(sessionCtx context.Context, sess *webChannelSession, reconnecting bool) {
	if c.sessionExpired.Load() || sessionCtx.Err() != nil {
		return
	}

	c.consecutiveAuthFailures.Store(0)
	c.lastWsActivity.Store(time.Now().UnixNano())
	c.disconnectNotified.Store(false)
	c.wsConnected.Store(true)

	if reconnecting {
		c.logger.Info("Google Chat WebChannel reconnected")
	} else {
		c.logger.Info("Google Chat WebChannel connected")
	}

	c.emitMessage(&Message{
		Type:      EventConnected,
		Timestamp: time.Now(),
	})

	if reconnecting {
		c.wg.Go(func() {
			c.resyncAfterReconnect(sessionCtx, sess)
		})

		return
	}

	// Do not track user-supplied callbacks in c.wg so Logout() cannot deadlock
	// if OnWsConnect waits on caller session teardown.
	if c.OnWsConnect != nil {
		go c.OnWsConnect()
	}
}

// resyncAfterReconnect refreshes conversations (updating LastPostAt and
// discovering newly created DMs/Spaces) before invoking OnWsConnect, matching
// matterclient.resyncAfterWsReconnect so history replay does not skip channels
// with stale LastPostAt timestamps.
func (c *Client) resyncAfterReconnect(sessionCtx context.Context, sess *webChannelSession) {
	const maxAttempts = 3

	c.flushChannelMemberCacheOnReconnect()

	var err error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		err = c.UpdateChannels(sessionCtx)
		if err == nil {
			break
		}

		if sessionCtx.Err() != nil {
			return
		}

		c.logger.Warnf("WebChannel reconnect: updating channels failed %d/%d: %v", attempt, maxAttempts, c.redactErr(err))

		if attempt == maxAttempts {
			break
		}

		select {
		case <-sessionCtx.Done():
			return
		case <-time.After(time.Duration(attempt) * 2 * time.Second):
		}
	}

	if err != nil {
		if sessionCtx.Err() != nil || c.currentActiveSession() != sess {
			return
		}

		c.logger.Warn("WebChannel reconnect: channel refresh failed, reconnecting stream")
		c.Reconnect()

		return
	}

	c.disconnectedAt.Store(0)

	if sessionCtx.Err() != nil || c.currentActiveSession() != sess {
		return
	}

	c.subscribeGroups(sessionCtx, sess, c.allGroupRefs())

	if sessionCtx.Err() != nil || c.currentActiveSession() != sess {
		return
	}

	if c.OnWsConnect != nil {
		go c.OnWsConnect()
	}
}

func (c *Client) flushChannelMemberCacheOnReconnect() bool {
	discNs := c.disconnectedAt.Load()

	var offlineDur time.Duration
	if discNs > 0 {
		offlineDur = time.Since(time.Unix(0, discNs))
	} else if lastUpd := c.Users.lastUpdated.Load(); lastUpd > 0 {
		offlineDur = time.Since(time.Unix(0, lastUpd))
	}

	cutoff := c.cacheClearCutoff()
	forceSync := c.forceSyncOnReconnect()

	switch {
	case forceSync && offlineDur >= cutoff:
		c.logger.Info("WebChannel reconnect: flushing Space member sync cache to ensure state consistency")
		c.invalidateMembersSynced()

		return true
	case offlineDur >= cutoff:
		c.logger.Debug("WebChannel reconnect: skipping Space member sync cache flush (ForceSyncOnReconnect is disabled)")
	default:
		c.logger.Debugf("WebChannel reconnect: preserving Space member sync cache (offline for only %v)", offlineDur.Round(time.Second))
	}

	return false
}

func (c *Client) notifyDisconnected(err error) {
	if errors.Is(err, ErrAuthExpired) {
		c.disconnectNotified.Store(true)
	} else if !c.disconnectNotified.CompareAndSwap(false, true) {
		return
	}

	err = sanitizeRequestError(err)

	c.emitMessage(&Message{
		Type:      EventDisconnected,
		Timestamp: time.Now(),
		Err:       err,
	})

	if c.OnWsDisconnect != nil {
		c.OnWsDisconnect(err)
	}
}

func (c *Client) markStreamDisconnected(ctx context.Context, err error) {
	if !c.wsConnected.Swap(false) {
		return
	}

	c.disconnectedAt.CompareAndSwap(0, time.Now().UnixNano())

	if c.aborted.Load() || c.sessionExpired.Load() || (ctx != nil && ctx.Err() != nil) {
		return
	}

	c.notifyDisconnected(err)
}

func (c *Client) currentCSessionID() string {
	c.authMu.RLock()
	defer c.authMu.RUnlock()

	return c.tokenState.CSessionID
}

type webChannelHTTPError struct {
	statusCode int
	msg        string
	cause      error
}

func (e *webChannelHTTPError) Error() string { return e.msg }
func (e *webChannelHTTPError) Unwrap() error { return e.cause }

func (c *Client) handleWebChannelHTTPStatus(ctx context.Context, prefix string, resp *http.Response, includeBody bool) error {
	if isAuthHTTPResponse(resp) {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

		refreshErr := c.handleUnauthorized(ctx)
		if refreshErr != nil {
			return &webChannelHTTPError{
				statusCode: resp.StatusCode,
				msg:        fmt.Sprintf("%sHTTP %d (refresh failed: %v)", prefix, resp.StatusCode, refreshErr),
				cause:      refreshErr,
			}
		}

		return &webChannelHTTPError{
			statusCode: resp.StatusCode,
			msg:        fmt.Sprintf("%sHTTP %d (refreshed XSRF, retrying)", prefix, resp.StatusCode),
		}
	}

	if resp.StatusCode >= http.StatusMultipleChoices {
		if includeBody {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

			return &webChannelHTTPError{
				statusCode: resp.StatusCode,
				msg:        fmt.Sprintf("%sHTTP %d: %s", prefix, resp.StatusCode, truncateBody(body)),
			}
		}

		return &webChannelHTTPError{
			statusCode: resp.StatusCode,
			msg:        fmt.Sprintf("%sHTTP %d", prefix, resp.StatusCode),
		}
	}

	return nil
}

func (c *Client) registerWebChannel(ctx context.Context) error {
	targetURL := c.chatBaseURL() + "/webchannel/register"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, http.NoBody)
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/x-protobuf")
	c.applyAuthHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return sanitizeRequestError(err)
	}

	defer resp.Body.Close()

	c.absorbResponseCookies(resp.Cookies())
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))

	return c.handleWebChannelHTTPStatus(ctx, "", resp, false)
}

func (c *Client) initWebChannelSID(ctx context.Context) (string, error) {
	params := url.Values{}
	params.Set("VER", webChannelVersion)
	params.Set("RID", "0")
	params.Set("CVER", webChannelClientVersion)
	params.Set("TYPE", "init")
	params.Set("$req", "count=0")
	params.Set("SID", "null")
	params.Set("t", "1")

	if csid := c.currentCSessionID(); csid != "" {
		params.Set("csessionid", csid)
	}

	targetURL := c.chatBaseURL() + "/webchannel/events_encoded?" + params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, http.NoBody)
	if err != nil {
		return "", err
	}

	c.applyAuthHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", sanitizeRequestError(err)
	}

	defer resp.Body.Close()

	c.absorbResponseCookies(resp.Cookies())

	err = c.handleWebChannelHTTPStatus(ctx, "", resp, true)
	if err != nil {
		return "", err
	}

	headerVal := resp.Header.Get("X-Http-Initial-Response")
	if sid := extractSIDFromInitPayload(headerVal); sid != "" {
		if c.apiTraceEnabled() {
			c.apiLogger.Trace("webchannel init: sid received (source=header)")
		}

		return sid, nil
	}

	sid, err := readSIDFromInitBody(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}

	if sid != "" {
		if c.apiTraceEnabled() {
			c.apiLogger.Trace("webchannel init: sid received (source=body)")
		}

		return sid, nil
	}

	return "", errors.New("missing SID in WebChannel init response")
}

// readSIDFromInitBody reads the WebChannel init response incrementally so we
// return as soon as the first frame yields a SID instead of blocking on
// io.ReadAll until Google closes the chunked stream (~60s).
func readSIDFromInitBody(r io.Reader) (string, error) {
	const maxInitFrames = 16

	reader := bufio.NewReaderSize(r, 8*1024)

	for range maxInitFrames {
		frame, eof, err := readInitFrame(reader)
		if err != nil {
			return "", err
		}

		if sid := extractSIDFromInitPayload(frame); sid != "" {
			return sid, nil
		}

		if eof {
			return "", nil
		}
	}

	return "", nil
}

func readInitFrame(reader *bufio.Reader) (string, bool, error) {
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", false, err
	}

	eof := errors.Is(err, io.EOF)
	trimmed := strings.TrimSpace(line)

	if trimmed == "" {
		return "", eof, nil
	}

	chunkLen, parseErr := strconv.Atoi(trimmed)
	if parseErr == nil && chunkLen > 0 && chunkLen <= maxWebChannelChunkSize {
		buf := make([]byte, chunkLen)

		_, readErr := io.ReadFull(reader, buf)
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return "", false, readErr
		}

		return string(buf), readErr != nil, nil
	}

	return trimmed, eof, nil
}

// extractSIDFromInitPayload parses Google's WebChannel init JSON array:
// [[0,["c","<SID>","",8,12,30000]]]
func extractSIDFromInitPayload(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}

	// Skip optional decimal length prefix line if parsed from body instead of header.
	if idx := strings.IndexByte(trimmed, '['); idx > 0 {
		trimmed = trimmed[idx:]
	}

	var outer [][]json.RawMessage

	err := json.Unmarshal([]byte(trimmed), &outer)
	if err != nil {
		return ""
	}

	for _, entry := range outer {
		if len(entry) < 2 {
			continue
		}

		var ctrl []any

		ctrlErr := json.Unmarshal(entry[1], &ctrl)
		if ctrlErr != nil || len(ctrl) < 2 {
			continue
		}

		kind, _ := ctrl[0].(string)
		sid, _ := ctrl[1].(string)

		if kind == "c" && sid != "" {
			return sid
		}
	}

	return ""
}

func marshalStreamEventPayload(protoBytes []byte) ([]byte, error) {
	return json.Marshal(struct {
		Data string `json:"data"`
	}{
		Data: base64.StdEncoding.EncodeToString(protoBytes),
	})
}

func (c *Client) buildStreamEventRequest(ctx context.Context, sess *webChannelSession, payloadJSON []byte, aid, nextRID, nextOfs int64) (*http.Request, error) {
	params := url.Values{
		"VER": {webChannelVersion},
		"RID": {strconv.FormatInt(nextRID, 10)},
		"SID": {sess.sid},
		"AID": {strconv.FormatInt(aid, 10)},
		"CI":  {"0"},
		"t":   {"1"},
	}

	if sess.sessionID != "" {
		params.Set("csessionid", sess.sessionID)
	}

	form := url.Values{
		"count":         {"1"},
		"ofs":           {strconv.FormatInt(nextOfs, 10)},
		"req0___data__": {string(payloadJSON)},
	}

	targetURL := c.chatBaseURL() + "/webchannel/events_encoded?" + params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	c.applyAuthHeaders(req)

	return req, nil
}

func (c *Client) sendStreamEvent(ctx context.Context, sess *webChannelSession, kind string, protoBytes []byte) error {
	payloadJSON, err := marshalStreamEventPayload(protoBytes)
	if err != nil {
		return err
	}

	// Serialize forward-channel POSTs per WebChannel session so RID and ofs
	// always arrive in strict wire order and canceled callers never skip an ofs.
	sess.sendMu.Lock()
	defer sess.sendMu.Unlock()

	err = ctx.Err()
	if err != nil {
		return err
	}

	aid := sess.aid.Load()
	nextRID := sess.rid.Load() + 1
	nextOfs := sess.ofs.Load()

	if c.apiTraceEnabled() {
		c.apiLogger.Tracef("webchannel send: %s (aid=%d, bytes=%d)", kind, aid, len(protoBytes))
	}

	req, err := c.buildStreamEventRequest(ctx, sess, payloadJSON, aid, nextRID, nextOfs)
	if err != nil {
		return err
	}

	sess.rid.Store(nextRID)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return sanitizeRequestError(err)
	}

	defer resp.Body.Close()

	c.absorbResponseCookies(resp.Cookies())
	drainResponseBody(resp.Body, 1<<20, sess.drainBuf[:])

	err = c.handleWebChannelHTTPStatus(ctx, "", resp, false)
	if err != nil {
		return err
	}

	sess.ofs.Store(nextOfs + 1)

	return nil
}

func drainResponseBody(r io.Reader, maxBytes int64, buf []byte) {
	if r == nil || maxBytes <= 0 || len(buf) == 0 {
		return
	}

	const maxZeroReads = 10

	rem := maxBytes
	zeroReads := 0

	for rem > 0 {
		p := buf
		if int64(len(p)) > rem {
			p = p[:rem]
		}

		n, err := r.Read(p)
		if n > 0 {
			rem -= int64(n)
		}

		if err != nil {
			return
		}

		if n == 0 {
			zeroReads++
			if zeroReads >= maxZeroReads {
				return
			}

			continue
		}

		zeroReads = 0
	}
}

// WsPing verifies liveness of the active WebChannel event stream by sending a
// non-foreground StreamPingRequest against the current WebChannel SID. When
// PollFallback is enabled (no WebChannel stream), it falls back to HttpPing.
func (c *Client) WsPing(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	if c.aborted.Load() {
		return errors.New("googlechatclient: webchannel not connected")
	}

	if c.sessionExpired.Load() {
		return ErrAuthExpired
	}

	sess := c.currentActiveSession()
	if sess == nil {
		if c.pollFallback() {
			if !c.wsConnected.Load() {
				return errors.New("googlechatclient: poll loop not connected")
			}

			return c.HttpPing(ctx)
		}

		return errors.New("googlechatclient: webchannel not connected")
	}

	if !c.wsConnected.Load() {
		return errors.New("googlechatclient: webchannel not connected")
	}

	start := time.Now()

	err := c.sendStreamEvent(ctx, sess, "ws_ping", encodeStreamPingRequest(false))
	if err != nil {
		httpErr, isHTTPErr := errors.AsType[*webChannelHTTPError](err)
		if ctx.Err() == nil && isHTTPErr && httpErr.statusCode >= http.StatusMultipleChoices &&
			!c.sessionExpired.Load() && c.currentActiveSession() == sess {
			c.Reconnect()
		}

		return err
	}

	if c.apiLogger != nil {
		c.apiLogger.Warnf("WsPing (%s)", time.Since(start).Round(time.Millisecond))
	}

	return nil
}

func abortWebChannelSession(cancel context.CancelFunc, errCh chan<- error, err error) {
	select {
	case errCh <- err:
	default:
	}

	cancel()
}

func (c *Client) runWebChannelKeepalive(ctx context.Context, cancel context.CancelFunc, sess *webChannelSession, errCh chan<- error) {
	pingTicker := time.NewTicker(webChannelKeepaliveIntvl)
	defer pingTicker.Stop()

	c.runWebChannelKeepaliveLoop(ctx, cancel, sess, pingTicker.C, errCh)
}

func (c *Client) runWebChannelKeepaliveLoop(ctx context.Context, cancel context.CancelFunc, sess *webChannelSession, pingCh <-chan time.Time, errCh chan<- error) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-pingCh:
			pingErr := c.sendStreamEvent(ctx, sess, "ping", encodeStreamPingRequest(true))
			if pingErr != nil {
				abortWebChannelSession(cancel, errCh, fmt.Errorf("keepalive ping: %w", pingErr))

				return
			}

			_, hbErr := c.doProto(ctx, "heartbeat", encodeHeartbeatRequest(true))
			if errors.Is(hbErr, ErrAuthExpired) {
				abortWebChannelSession(cancel, errCh, hbErr)

				return
			}
		}
	}
}

func (c *Client) backdateDisconnectedAt(nowWall time.Time, wallDelta time.Duration) {
	if wallDelta <= 0 {
		return
	}

	discWall := nowWall.Round(0).Add(-wallDelta).UnixNano()
	if discWall <= 0 {
		return
	}

	for {
		prev := c.disconnectedAt.Load()
		if prev > 0 && prev <= discWall {
			return
		}

		if c.disconnectedAt.CompareAndSwap(prev, discWall) {
			return
		}
	}
}

func (c *Client) watchdogNow() time.Time {
	if c.watchdogClock != nil {
		return c.watchdogClock()
	}

	return time.Now()
}

func (c *Client) runWebChannelWatchdog(ctx context.Context, cancel context.CancelFunc, errCh chan<- error) {
	watchdogTicker := time.NewTicker(webChannelWatchdogIntvl)
	defer watchdogTicker.Stop()

	c.runWebChannelWatchdogLoop(ctx, cancel, watchdogTicker.C, c.watchdogNow, errCh)
}

func (c *Client) runWebChannelWatchdogLoop(
	ctx context.Context,
	cancel context.CancelFunc,
	tickCh <-chan time.Time,
	nowFn func() time.Time,
	errCh chan<- error,
) {
	const suspendThreshold = webChannelWatchdogIntvl + webChannelSuspendDrift

	// Strip monotonic reading via .Round(0) so wall-clock jumps across laptop
	// suspend/resume are detected immediately on the first tick after wake.
	prevWall := nowFn().Round(0)

	for {
		select {
		case <-ctx.Done():
			if !c.aborted.Load() && !c.sessionExpired.Load() {
				nowWall := nowFn().Round(0)
				wallDelta := nowWall.Sub(prevWall)

				if wallDelta > suspendThreshold {
					c.backdateDisconnectedAt(nowWall, wallDelta)
				}
			}

			return
		case <-tickCh:
			nowWall := nowFn().Round(0)
			wallDelta := nowWall.Sub(prevWall)
			prevWall = nowWall

			if wallDelta > suspendThreshold {
				// Backdate disconnectedAt to pre-sleep wall-clock time before aborting
				// so flushChannelMemberCacheOnReconnect measures the full suspend gap.
				c.backdateDisconnectedAt(nowWall, wallDelta)
				abortWebChannelSession(cancel, errCh, fmt.Errorf("WebChannel wall-clock jump detected (%s, system suspend/resume)", wallDelta.Round(time.Second)))

				return
			}

			lastNano := c.lastWsActivity.Load()
			if lastNano > 0 && nowWall.Sub(time.Unix(0, lastNano)) > webChannelIdleTimeout {
				abortWebChannelSession(cancel, errCh, errors.New("WebChannel watchdog idle timeout"))

				return
			}
		}
	}
}

func (c *Client) streamWebChannelLoop(ctx context.Context, sess *webChannelSession, keepaliveErrCh <-chan error) error {
	const maxFastEmptyPolls = 3

	fastEmptyPolls := 0

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-keepaliveErrCh:
			return err
		default:
		}

		pollStart := time.Now()

		hadFrames, err := c.readWebChannelLongPoll(ctx, sess)
		if err != nil {
			select {
			case kErr := <-keepaliveErrCh:
				return kErr
			default:
				return err
			}
		}

		if !hadFrames && time.Since(pollStart) < time.Second {
			fastEmptyPolls++
			if fastEmptyPolls >= maxFastEmptyPolls {
				return errors.New("webchannel long-poll returned repeated empty responses")
			}
		} else {
			fastEmptyPolls = 0
		}
	}
}

type webChannelPollStats struct {
	noop   int
	stop   int
	msg    int
	edit   int
	del    int
	react  int
	typing int
	status int
	group  int
	member int
	read   int
	world  int
	other  int
}

func (c *Client) apiTraceEnabled() bool {
	return c.apiLogger != nil && c.apiLogger.Logger.IsLevelEnabled(logrus.TraceLevel)
}

func (c *Client) logWebChannelPollSummary(duration time.Duration, aid int64, stats *webChannelPollStats) {
	if stats == nil || !c.apiTraceEnabled() {
		return
	}

	c.apiLogger.Tracef(
		"webchannel poll (%s, aid=%d): noop=%d msg=%d edit=%d del=%d react=%d typing=%d status=%d group=%d member=%d read=%d world=%d other=%d",
		duration.Round(time.Millisecond), aid,
		stats.noop, stats.msg, stats.edit, stats.del, stats.react,
		stats.typing, stats.status, stats.group, stats.member,
		stats.read, stats.world, stats.other,
	)
}

func (c *Client) readWebChannelLongPoll(ctx context.Context, sess *webChannelSession) (bool, error) {
	params := url.Values{}
	params.Set("VER", webChannelVersion)
	params.Set("RID", "rpc")
	params.Set("SID", sess.sid)
	params.Set("AID", strconv.FormatInt(sess.aid.Load(), 10))
	params.Set("CI", "0")
	params.Set("t", "1")
	params.Set("TYPE", "xmlhttp")

	if sess.sessionID != "" {
		params.Set("csessionid", sess.sessionID)
	}

	targetURL := c.chatBaseURL() + "/webchannel/events_encoded?" + params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, http.NoBody)
	if err != nil {
		return false, err
	}

	c.applyAuthHeaders(req)

	pollStart := time.Now()

	resp, err := c.streamClient.Do(req)
	if err != nil {
		return false, sanitizeRequestError(err)
	}

	defer resp.Body.Close()

	c.absorbResponseCookies(resp.Cookies())

	err = c.handleWebChannelHTTPStatus(ctx, "long-poll ", resp, true)
	if err != nil {
		return false, err
	}

	var stats webChannelPollStats

	hadFrames, err := c.consumeWebChannelChunks(ctx, sess, resp.Body, &stats)
	c.logWebChannelPollSummary(time.Since(pollStart), sess.aid.Load(), &stats)

	if err != nil {
		return hadFrames, err
	}

	if stats.stop > 0 {
		return hadFrames, fmt.Errorf("%w: webchannel control stop received", ErrRoutineReconnect)
	}

	return hadFrames, nil
}

const (
	webChannelReaderBufSize = 64 * 1024
	webChannelDrainBufSize  = 4096
)

func sessionChunkReader(sess *webChannelSession, r io.Reader) *bufio.Reader {
	if sess == nil {
		return bufio.NewReaderSize(r, webChannelReaderBufSize)
	}

	if sess.chunkReader == nil {
		sess.chunkReader = bufio.NewReaderSize(r, webChannelReaderBufSize)
	} else {
		sess.chunkReader.Reset(r)
	}

	return sess.chunkReader
}

func (c *Client) consumeWebChannelChunks(ctx context.Context, sess *webChannelSession, r io.Reader, stats *webChannelPollStats) (bool, error) {
	reader := sessionChunkReader(sess, r)
	defer reader.Reset(nil)

	hadFrames := false

	for ctx.Err() == nil {
		line, err := reader.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				return hadFrames, nil
			}

			return hadFrames, err
		}

		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}

		chunkLen, parseErr := strconv.Atoi(trimmed)
		if parseErr != nil || chunkLen <= 0 || chunkLen > maxWebChannelChunkSize {
			// Some Google WebChannel responses emit raw JSON without a length prefix.
			if strings.HasPrefix(trimmed, "[") {
				hadFrames = true

				c.lastWsActivity.Store(time.Now().UnixNano())
				c.processWebChannelChunk(sess, []byte(trimmed), stats) //nolint:contextcheck // async group subscribe uses session lifetime context
			}

			continue
		}

		buf := make([]byte, chunkLen)

		_, readErr := io.ReadFull(reader, buf)
		if readErr != nil {
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
				return hadFrames, nil
			}

			return hadFrames, readErr
		}

		hadFrames = true

		c.lastWsActivity.Store(time.Now().UnixNano())
		c.processWebChannelChunk(sess, buf, stats) //nolint:contextcheck // async group subscribe uses session lifetime context
	}

	return hadFrames, ctx.Err()
}

func (c *Client) processWebChannelChunk(sess *webChannelSession, raw []byte, stats *webChannelPollStats) {
	var frames [][]json.RawMessage

	err := json.Unmarshal(bytes.TrimSpace(raw), &frames)
	if err != nil {
		if c.debugEnabled() {
			c.logger.Debugf("Ignoring unparseable WebChannel frame: %v", c.redactErr(err))
		}

		return
	}

	for _, frame := range frames {
		if len(frame) < 2 {
			continue
		}

		var aid int64
		if json.Unmarshal(frame[0], &aid) == nil {
			for cur := sess.aid.Load(); aid > cur; cur = sess.aid.Load() {
				if sess.aid.CompareAndSwap(cur, aid) {
					break
				}
			}
		}

		c.processWebChannelFramePayload(frame[1], stats)
	}
}

func (c *Client) processWebChannelFramePayload(payload json.RawMessage, stats *webChannelPollStats) {
	// Control arrays look like ["noop"] or ["stop"].
	var envelopes []struct {
		Data string `json:"data"`
	}

	err := json.Unmarshal(payload, &envelopes)
	if err != nil {
		c.recordWebChannelControl(payload, stats)

		return
	}

	for _, env := range envelopes {
		if env.Data == "" {
			continue
		}

		rawProto, decErr := decodeBase64Flexible([]byte(env.Data))
		if decErr != nil || len(rawProto) == 0 {
			continue
		}

		ev, protoErr := decodeStreamEventsResponse(rawProto)
		if protoErr != nil || ev == nil {
			continue
		}

		c.handleProtoEvent(ev, stats)
	}
}

func (c *Client) recordWebChannelControl(payload json.RawMessage, stats *webChannelPollStats) {
	var ctrl []string

	err := json.Unmarshal(payload, &ctrl)
	if err != nil || len(ctrl) == 0 {
		return
	}

	switch ctrl[0] {
	case "noop":
		if stats != nil {
			stats.noop++
		}
	case "stop":
		if stats != nil {
			stats.stop++
		}

		if c.apiTraceEnabled() {
			c.apiLogger.Trace("webchannel recv: control stop")
		}
	default:
		if stats != nil {
			stats.other++
		}

		if c.apiTraceEnabled() {
			c.apiLogger.Tracef("webchannel recv: control %s", ctrl[0])
		}
	}
}

func (c *Client) rememberGroupRef(ref protoGroupRef) {
	if !ref.IsDM || ref.ID == "" {
		return
	}

	c.Users.mu.Lock()
	c.Users.dmGroupIDs[ref.ID] = struct{}{}
	c.Users.mu.Unlock()
}

func (c *Client) handleProtoEvent(ev *protoEvent, stats *webChannelPollStats) {
	if ev == nil {
		return
	}

	c.rememberGroupRef(ev.Group)

	if ev.WorldItem != nil {
		if stats != nil {
			stats.world++
		}

		c.upsertWorldItem(ev.WorldItem)
	}

	for i := range ev.Bodies {
		c.handleProtoEventBody(ev, &ev.Bodies[i], stats)
	}
}

func (c *Client) handleProtoEventBody(ev *protoEvent, body *protoEventBody, stats *webChannelPollStats) {
	evType := body.EventType
	if evType == 0 {
		evType = ev.Type
	}

	recordProtoEventBody(evType, stats)

	if c.apiTraceEnabled() {
		c.traceProtoEventBody(ev, body, evType)
	}

	switch evType {
	case protoEventMessagePosted, protoEventMessageUpdated:
		c.handleMessageEventBody(ev, body, evType == protoEventMessageUpdated)
	case protoEventTopicCreated:
		c.handleTopicCreatedBody(ev, body)
	case protoEventMessageDeleted:
		c.handleMessageDeletedBody(ev, body)
	case protoEventMessageReacted:
		c.handleReactionBody(ev, body)
	case protoEventBatchReactions:
		c.handleBatchReactionsBody(ev, body)
	case protoEventTypingChanged:
		c.handleTypingBody(ev, body)
	case protoEventGroupUpdated:
		c.handleGroupUpdatedBody(body)
	case protoEventGroupDeleted:
		c.handleGroupDeletedBody(ev, body)
	case protoEventGroupHideChanged:
		c.handleGroupHideChangedBody(ev, body)
	case protoEventMembershipChanged:
		c.handleMembershipChangedBody(ev, body)
	case protoEventUserStatusUpdated:
		c.handleUserStatusBody(body)
	case protoEventGroupViewed, protoEventGroupReadState:
		c.handleReadStateBody(ev, body)
	}
}

func recordProtoEventBody(evType int32, stats *webChannelPollStats) {
	if stats == nil {
		return
	}

	switch evType {
	case protoEventMessagePosted, protoEventTopicCreated:
		stats.msg++
	case protoEventMessageUpdated:
		stats.edit++
	case protoEventMessageDeleted:
		stats.del++
	case protoEventMessageReacted, protoEventBatchReactions:
		stats.react++
	case protoEventTypingChanged:
		stats.typing++
	case protoEventGroupUpdated, protoEventGroupDeleted, protoEventGroupHideChanged:
		stats.group++
	case protoEventMembershipChanged:
		stats.member++
	case protoEventUserStatusUpdated:
		stats.status++
	case protoEventGroupViewed, protoEventTopicViewed, protoEventGroupReadState, protoEventReadReceiptChanged, protoEventMarkAsUnread:
		stats.read++
	case protoEventGroupNoOp:
		stats.noop++
	default:
		stats.other++
	}
}

func (c *Client) traceProtoEventBody(ev *protoEvent, body *protoEventBody, evType int32) {
	if c.traceProtoMessageEvent(ev, body, evType) {
		return
	}

	switch evType {
	case protoEventTypingChanged:
		c.apiLogger.Tracef("webchannel recv: typing group=%s user=%s state=%s",
			firstNonEmpty(body.TypingGroup.ID, ev.Group.ID),
			firstNonEmpty(body.TypingUserID, ev.UserID),
			typingStateLabel(body.TypingState),
		)
	case protoEventGroupUpdated:
		groupID := ev.Group.ID
		if body.GroupUpdated != nil && body.GroupUpdated.Group.ID != "" {
			groupID = body.GroupUpdated.Group.ID
		}

		c.apiLogger.Tracef("webchannel recv: group_updated group=%s op=%d", groupID, body.GroupUpdateOp)
	case protoEventMembershipChanged:
		if body.Membership != nil {
			c.apiLogger.Tracef("webchannel recv: membership_changed group=%s user=%s state=%d",
				firstNonEmpty(body.Membership.Group.ID, ev.Group.ID), body.Membership.UserID, body.Membership.State)
		}
	case protoEventUserStatusUpdated:
		if body.UserStatus != nil {
			c.apiLogger.Tracef("webchannel recv: user_status user=%s dnd=%v presence_shared=%v custom=%v",
				body.UserStatus.UserID, body.UserStatus.DND, body.UserStatus.PresenceShared,
				body.UserStatus.CustomText != "" || body.UserStatus.CustomEmoji != "")
		}
	case protoEventGroupViewed, protoEventGroupReadState:
		groupID := firstNonEmpty(body.GroupViewed.ID, firstNonEmpty(body.ReadStateGroup.ID, ev.Group.ID))
		c.apiLogger.Tracef("webchannel recv: read_state group=%s type=%d", groupID, evType)
	default:
		if label := auxiliaryEventLabel(evType); label != "" {
			c.apiLogger.Tracef("webchannel recv: %s group=%s", label, ev.Group.ID)
		} else {
			c.apiLogger.Tracef("webchannel recv: unknown event_type=%d group=%s", evType, ev.Group.ID)
		}
	}
}

var auxiliaryEventLabels = map[int32]string{
	protoEventTopicViewed:               "topic_viewed",
	protoEventTopicMuteChanged:          "topic_mute_changed",
	protoEventUserSettingsChanged:       "user_settings_changed",
	protoEventGroupStarred:              "group_starred",
	protoEventGroupUnreadTopicCount:     "unread_topic_count",
	protoEventGroupHideChanged:          "group_hide_changed",
	protoEventGroupNotificationSettings: "group_notification_settings",
	protoEventRetentionSettingsUpdated:  "retention_settings_updated",
	protoEventMessageSmartReplies:       "smart_replies",
	protoEventGroupDeleted:              "group_deleted",
	protoEventSessionReady:              "session_ready",
	protoEventGroupSortTimestampChanged: "group_sort_timestamp",
	protoEventReadReceiptChanged:        "read_receipt_changed",
	protoEventMarkAsUnread:              "mark_as_unread",
	protoEventGroupNoOp:                 "group_noop",
}

func auxiliaryEventLabel(evType int32) string {
	return auxiliaryEventLabels[evType]
}

func (c *Client) traceProtoMessageEvent(ev *protoEvent, body *protoEventBody, evType int32) bool {
	switch evType {
	case protoEventMessagePosted, protoEventMessageUpdated:
		kind := "message_posted"
		if evType == protoEventMessageUpdated {
			kind = "message_updated"
		}

		if body.MessagePosted != nil {
			creatorID := ""
			if body.MessagePosted.Creator != nil {
				creatorID = body.MessagePosted.Creator.ID
			}

			c.apiLogger.Tracef("webchannel recv: %s group=%s msg=%s user=%s system=%v edited=%v",
				kind, firstNonEmpty(body.MessagePosted.Group.ID, ev.Group.ID),
				body.MessagePosted.MessageID, creatorID,
				body.MessagePosted.MessageType == protoMsgTypeSystem,
				body.MessagePosted.EditTimeUsec > 0)
		}
	case protoEventTopicCreated:
		if body.TopicCreated != nil {
			c.apiLogger.Tracef("webchannel recv: topic_created group=%s topic=%s replies=%d system=%v",
				firstNonEmpty(body.TopicCreated.Group.ID, ev.Group.ID),
				body.TopicCreated.TopicID, len(body.TopicCreated.Replies), body.TopicCreated.IsSystem)
		}
	case protoEventMessageDeleted:
		c.apiLogger.Tracef("webchannel recv: message_deleted group=%s msg=%s",
			firstNonEmpty(body.DeletedGroup.ID, ev.Group.ID), body.DeletedMsgID)
	case protoEventMessageReacted:
		c.apiLogger.Tracef("webchannel recv: reaction group=%s msg=%s user=%s opt=%d",
			firstNonEmpty(body.ReactGroup.ID, ev.Group.ID), body.ReactMsgID,
			firstNonEmpty(body.ReactUserID, ev.UserID), body.ReactOption)
	case protoEventBatchReactions:
		c.apiLogger.Tracef("webchannel recv: batch_reactions group=%s msg=%s summaries=%d",
			firstNonEmpty(body.BatchGroup.ID, ev.Group.ID), body.BatchMsgID, len(body.BatchSummaries))
	default:
		return false
	}

	return true
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}

	return b
}

func typingStateLabel(state int32) string {
	switch state {
	case protoTypingStarted:
		return "started"
	case protoTypingStopped:
		return "stopped"
	default:
		return strconv.Itoa(int(state))
	}
}

func (c *Client) handleMessageEventBody(ev *protoEvent, body *protoEventBody, isEdit bool) {
	var (
		prevTopic    string
		hasPrevTopic bool
	)

	if body.MessageGroup != nil {
		if prev := c.GetChannel(body.MessageGroup.Group.ID); prev != nil {
			prevTopic = prev.Topic
			hasPrevTopic = true
		}

		c.upsertConversationFromProto(body.MessageGroup)
	}

	if body.MessagePosted == nil {
		return
	}

	c.rememberGroupRef(body.MessagePosted.Group)

	msg := c.protoMessageToChatMessage(body.MessagePosted, ev.Group.ID, "")
	if msg == nil {
		return
	}

	if isEdit && c.isNonEditMessageUpdate(msg) {
		c.cachePost(msg)

		return
	}

	c.emitIncomingChatMessage(msg, prevTopic, hasPrevTopic, isEdit)
}

// isNonEditMessageUpdate reports whether a MESSAGE_UPDATED event is a
// server-side metadata/link-preview unfurl rather than a user edit.
func (c *Client) isNonEditMessageUpdate(msg *ChatMessage) bool {
	prev := c.GetCachedPost(msg.ID)
	sameContent := prev == nil || (prev.ContentText == msg.ContentText && len(prev.Attachments) == len(msg.Attachments))

	if msg.EditAt == 0 {
		return sameContent
	}

	return prev != nil && prev.EditAt == msg.EditAt && sameContent
}

func (c *Client) handleTopicCreatedBody(ev *protoEvent, body *protoEventBody) {
	if body.TopicCreated == nil {
		return
	}

	c.rememberGroupRef(body.TopicCreated.Group)

	convID := body.TopicCreated.Group.ID
	if convID == "" {
		convID = ev.Group.ID
	}

	for _, pm := range body.TopicCreated.Replies {
		msg := c.protoMessageToChatMessage(pm, convID, body.TopicCreated.TopicID)
		if msg == nil {
			continue
		}

		if body.TopicCreated.IsSystem {
			msg.IsSystem = true
		}

		c.emitIncomingChatMessage(msg, "", false, false)
	}
}

func (c *Client) emitIncomingChatMessage(msg *ChatMessage, prevTopic string, hasPrevTopic, isEdit bool) {
	if msg.TopicChanged {
		newTopic := strings.TrimSpace(msg.NewTopic)
		changed := c.setConversationTopic(msg.ConversationID, newTopic)

		if hasPrevTopic {
			changed = prevTopic != newTopic
		}

		if changed {
			c.emitMessage(&Message{
				Type:      EventChannelTopic,
				Channel:   msg.ConversationID,
				UserID:    msg.FromID,
				Topic:     newTopic,
				Timestamp: timeFromMillis(msg.CreateAt),
			})
		}

		if msg.ContentText == "" || msg.ContentText == "Space Updated" {
			return
		}

		msg.TopicChanged = false
	}

	if !msg.IsSystem && msg.FromID != "" {
		c.recordUserActivity(msg.FromID)
	}

	c.cachePost(msg)

	if c.touchConversation(msg.ConversationID, msg.CreateAt) {
		c.subscribeConversationAsync(msg.ConversationID)
	}

	evType := EventPosted
	if isEdit || msg.EditAt > 0 {
		evType = EventPostEdited
	} else if c.isEmittedPosted(msg.ID) {
		return
	}

	emitted := c.emitMessage(&Message{
		Type:      evType,
		Channel:   msg.ConversationID,
		UserID:    msg.FromID,
		Username:  msg.DisplayName,
		Text:      msg.ContentText,
		Post:      msg,
		Timestamp: timeFromMillis(msg.CreateAt),
	})

	if emitted && evType == EventPosted {
		c.recordEmittedPosted(msg.ID)
	}
}

func (c *Client) subscribeConversationAsync(convID string) {
	if convID == "" || c.aborted.Load() {
		return
	}

	sess := c.currentActiveSession()
	if sess == nil {
		return
	}

	c.RLock()
	baseCtx := c.Ctx
	c.RUnlock()

	if baseCtx == nil || baseCtx.Err() != nil {
		return
	}

	ref := c.protoGroupRefFor(convID)

	c.wg.Go(func() {
		subCtx, cancel := context.WithTimeout(baseCtx, defaultHTTPTimeout)
		defer cancel()

		if c.currentActiveSession() != sess {
			return
		}

		c.subscribeGroups(subCtx, sess, []protoGroupRef{ref})
	})
}

func (c *Client) isEmittedPosted(msgID string) bool {
	return msgID != "" && c.emittedPostedCache != nil && c.emittedPostedCache.Contains(msgID)
}

func (c *Client) recordEmittedPosted(msgID string) {
	if msgID != "" && c.emittedPostedCache != nil {
		c.emittedPostedCache.Add(msgID, struct{}{})
	}
}

func (c *Client) handleMessageDeletedBody(ev *protoEvent, body *protoEventBody) {
	c.rememberGroupRef(body.DeletedGroup)

	convID := body.DeletedGroup.ID
	if convID == "" {
		convID = ev.Group.ID
	}

	msgID := body.DeletedMsgID
	if msgID == "" && body.Tombstone != nil {
		msgID = body.Tombstone.MessageID
	}

	if msgID == "" {
		return
	}

	var tomb *ChatMessage
	if body.Tombstone != nil {
		tomb = c.protoMessageToChatMessage(body.Tombstone, convID, body.DeletedTopicID)
	}

	cached := c.GetCachedPost(msgID)
	if cached != nil && cached.ConversationID != "" && convID != "" && cached.ConversationID != convID {
		cached = nil
	} else {
		c.evictCachedPost(msgID)
	}

	post := buildDeletedChatMessage(ev, body, convID, msgID, tomb, cached, time.Now().UnixMilli())

	c.emitMessage(&Message{
		Type:      EventPostDeleted,
		Channel:   post.ConversationID,
		UserID:    post.FromID,
		Username:  post.DisplayName,
		Text:      post.ContentText,
		Post:      post,
		Timestamp: timeFromMillis(post.DeleteAt),
	})
}

func buildDeletedChatMessage(
	ev *protoEvent,
	body *protoEventBody,
	convID, msgID string,
	tomb, cached *ChatMessage,
	nowMs int64,
) *ChatMessage {
	post := &ChatMessage{
		ID:              msgID,
		TopicID:         body.DeletedTopicID,
		ClientMessageID: body.DeletedLocalID,
		ConversationID:  convID,
		FromID:          ev.UserID,
	}

	applyDeletedFallback(post, tomb, false)
	applyDeletedFallback(post, cached, true)

	if post.RootMessageID == "" && post.TopicID != "" && post.TopicID != msgID {
		post.RootMessageID = post.TopicID
	}

	if post.DeleteAt <= 0 {
		if revMs := usecToMillis(ev.RevisionTs); revMs > 0 {
			post.DeleteAt = revMs
		} else {
			post.DeleteAt = nowMs
		}
	}

	if post.CreateAt <= 0 {
		post.CreateAt = post.DeleteAt
	}

	return post
}

func applyDeletedFallback(dst, src *ChatMessage, preferContent bool) {
	if src == nil {
		return
	}

	dst.ConversationID = cmp.Or(dst.ConversationID, src.ConversationID)
	dst.TopicID = cmp.Or(dst.TopicID, src.TopicID)
	dst.RootMessageID = cmp.Or(dst.RootMessageID, src.RootMessageID)
	dst.ClientMessageID = cmp.Or(dst.ClientMessageID, src.ClientMessageID)

	sameAuthor := dst.FromID == "" || src.FromID == "" || dst.FromID == src.FromID
	dst.FromID = cmp.Or(dst.FromID, src.FromID)

	if sameAuthor {
		dst.DisplayName = cmp.Or(dst.DisplayName, src.DisplayName)
	}

	if preferContent && src.ContentText != "" {
		dst.ContentText = src.ContentText
	} else {
		dst.ContentText = cmp.Or(dst.ContentText, src.ContentText)
	}

	if dst.CreateAt <= 0 && src.CreateAt > 0 {
		dst.CreateAt = src.CreateAt
	}

	if dst.DeleteAt <= 0 && src.DeleteAt > 0 {
		dst.DeleteAt = src.DeleteAt
	}
}

func (c *Client) handleReactionBody(ev *protoEvent, body *protoEventBody) {
	convID := body.ReactGroup.ID
	if convID == "" {
		convID = ev.Group.ID
	}

	if body.ReactMsgID == "" || body.ReactEmoji == "" {
		return
	}

	added := body.ReactOption != protoReactionRemove

	evType := EventReactionAdded
	if !added {
		evType = EventReactionRemoved
	}

	userID := body.ReactUserID
	if userID == "" {
		userID = ev.UserID
	}

	c.recordUserActivity(userID)

	ts := usecToMillis(body.ReactTimeUsec)
	if ts == 0 {
		ts = time.Now().UnixMilli()
	}

	rootID := ""
	if body.ReactTopicID != "" && body.ReactTopicID != body.ReactMsgID {
		rootID = body.ReactTopicID
	}

	c.emitMessage(&Message{
		Type:    evType,
		Channel: convID,
		UserID:  userID,
		Reaction: &ReactionEvent{
			ConversationID: convID,
			TopicID:        body.ReactTopicID,
			MessageID:      body.ReactMsgID,
			RootMessageID:  rootID,
			UserID:         userID,
			Key:            body.ReactEmoji,
			Added:          added,
			Timestamp:      ts,
		},
		Timestamp: timeFromMillis(ts),
	})
}

func (c *Client) handleBatchReactionsBody(ev *protoEvent, body *protoEventBody) {
	if body.BatchMsgID == "" || len(body.BatchSummaries) == 0 {
		return
	}

	convID := body.BatchGroup.ID
	if convID == "" {
		convID = ev.Group.ID
	}

	ts := usecToMillis(body.BatchTimeUsec)
	if ts == 0 {
		ts = time.Now().UnixMilli()
	}

	next := buildBatchReactionMap(body.BatchSummaries, ts)
	prev, _ := c.reactionCache.Get(body.BatchMsgID)

	emittedExplicit := c.emitExplicitBatchReactionDeltas(convID, body, ts)
	if emittedExplicit {
		c.reactionCache.Add(body.BatchMsgID, mergeExplicitBatchReactionCache(prev, next, body.BatchSummaries, ts))

		return
	}

	c.reactionCache.Add(body.BatchMsgID, cloneReactionsMap(next))

	added, removed := mergeReactionsDiff(prev, next)

	c.emitReactionMapEvents(convID, body.BatchTopicID, body.BatchMsgID, added, true, ts)
	c.emitReactionMapEvents(convID, body.BatchTopicID, body.BatchMsgID, removed, false, ts)
}

func mergeExplicitBatchReactionCache(
	prev, next map[string][]ReactionUser,
	summaries []protoReactionSummary,
	ts int64,
) map[string][]ReactionUser {
	updated := cloneReactionsMap(prev)
	if updated == nil {
		updated = make(map[string][]ReactionUser, len(summaries))
	}

	for _, s := range summaries {
		if s.Emoji == "" {
			continue
		}

		if len(s.Reactors) > 0 {
			updated[s.Emoji] = next[s.Emoji]
			continue
		}

		existing := updated[s.Emoji]
		for _, uid := range s.UsersAdded {
			found := false

			for _, u := range existing {
				if u.UserID == uid {
					found = true
					break
				}
			}

			if !found {
				existing = append(existing, ReactionUser{UserID: uid, Time: ts})
			}
		}

		for _, uid := range s.UsersRemoved {
			filtered := existing[:0]
			for _, u := range existing {
				if u.UserID != uid {
					filtered = append(filtered, u)
				}
			}

			existing = filtered
		}

		if len(existing) == 0 {
			delete(updated, s.Emoji)
		} else {
			updated[s.Emoji] = existing
		}
	}

	return updated
}

func (c *Client) emitExplicitBatchReactionDeltas(convID string, body *protoEventBody, ts int64) bool {
	emitted := false

	for _, s := range body.BatchSummaries {
		if s.Emoji == "" {
			continue
		}

		for _, uid := range s.UsersAdded {
			emitted = true

			c.emitSingleReaction(convID, body.BatchTopicID, body.BatchMsgID, uid, s.Emoji, true, ts)
		}

		for _, uid := range s.UsersRemoved {
			emitted = true

			c.emitSingleReaction(convID, body.BatchTopicID, body.BatchMsgID, uid, s.Emoji, false, ts)
		}
	}

	return emitted
}

func buildBatchReactionMap(summaries []protoReactionSummary, ts int64) map[string][]ReactionUser {
	out := make(map[string][]ReactionUser, len(summaries))

	for _, s := range summaries {
		if s.Emoji == "" {
			continue
		}

		users := make([]ReactionUser, 0, len(s.Reactors))
		for _, uid := range s.Reactors {
			users = append(users, ReactionUser{UserID: uid, Time: ts})
		}

		out[s.Emoji] = users
	}

	return out
}

func (c *Client) emitReactionMapEvents(convID, topicID, msgID string, changes map[string][]string, added bool, ts int64) {
	for emoji, users := range changes {
		for _, uid := range users {
			c.emitSingleReaction(convID, topicID, msgID, uid, emoji, added, ts)
		}
	}
}

func (c *Client) emitSingleReaction(convID, topicID, msgID, userID, emoji string, added bool, ts int64) {
	evType := EventReactionAdded
	if !added {
		evType = EventReactionRemoved
	}

	rootID := ""
	if topicID != "" && topicID != msgID {
		rootID = topicID
	}

	c.emitMessage(&Message{
		Type:    evType,
		Channel: convID,
		UserID:  userID,
		Reaction: &ReactionEvent{
			ConversationID: convID,
			TopicID:        topicID,
			MessageID:      msgID,
			RootMessageID:  rootID,
			UserID:         userID,
			Key:            emoji,
			Added:          added,
			Timestamp:      ts,
		},
		Timestamp: timeFromMillis(ts),
	})
}

func (c *Client) handleTypingBody(ev *protoEvent, body *protoEventBody) {
	if body.TypingState != protoTypingStarted && body.TypingState != protoTypingStopped {
		return
	}

	c.rememberGroupRef(body.TypingGroup)

	convID := body.TypingGroup.ID
	if convID == "" {
		convID = ev.Group.ID
	}

	userID := body.TypingUserID
	if userID == "" {
		userID = ev.UserID
	}

	if convID == "" || userID == "" || userID == c.selfUserID() {
		return
	}

	if body.TypingState == protoTypingStarted {
		c.recordUserActivity(userID)
	}

	evType := EventTyping
	if body.TypingState == protoTypingStopped {
		evType = EventClearTyping
	}

	c.emitMessage(&Message{
		Type:      evType,
		Channel:   convID,
		Topic:     body.TypingTopicID,
		UserID:    userID,
		Timestamp: time.Now(),
	})
}

func (c *Client) handleGroupUpdatedBody(body *protoEventBody) {
	if body.GroupUpdated == nil || body.GroupUpdated.Group.ID == "" {
		return
	}

	prev := c.GetChannel(body.GroupUpdated.Group.ID)
	updated := c.upsertConversationFromProto(body.GroupUpdated)

	if updated == nil {
		return
	}

	if prev != nil && isConversationSelfJoined(prev) && !isConversationSelfJoined(updated) {
		c.emitMessage(&Message{
			Type:      EventChannelDelete,
			Channel:   updated.ID,
			Timestamp: time.Now(),
		})

		return
	}

	if prev != nil && updated.Topic != prev.Topic {
		c.emitMessage(&Message{
			Type:      EventChannelTopic,
			Channel:   updated.ID,
			Topic:     updated.Topic,
			Timestamp: time.Now(),
		})
	}

	c.emitMessage(&Message{
		Type:      EventConversationUpdate,
		Channel:   updated.ID,
		Timestamp: time.Now(),
	})

	if c.OnChannelNameResolved != nil && updated.DisplayName != "" {
		c.OnChannelNameResolved(updated.ID, updated.DisplayName)
	}
}

func eventTimestamp(ev *protoEvent) time.Time {
	if ev != nil && ev.RevisionTs > 0 {
		return timeFromMillis(usecToMillis(ev.RevisionTs))
	}

	return time.Now()
}

func (c *Client) handleGroupDeletedBody(ev *protoEvent, body *protoEventBody) {
	groups := body.DeletedGroups
	if len(groups) == 0 && ev.Group.ID != "" {
		groups = []protoGroupRef{ev.Group}
	}

	ts := eventTimestamp(ev)

	for _, ref := range groups {
		if ref.ID == "" {
			continue
		}

		c.deleteConversationLocal(ref.ID)

		c.emitMessage(&Message{
			Type:      EventChannelDelete,
			Channel:   ref.ID,
			UserID:    ev.UserID,
			Timestamp: ts,
		})
	}
}

func (c *Client) handleGroupHideChangedBody(ev *protoEvent, body *protoEventBody) {
	ref := body.HiddenGroup
	if ref.ID == "" {
		ref = ev.Group
	}

	if ref.ID == "" {
		return
	}

	c.rememberGroupRef(ref)

	ts := eventTimestamp(ev)
	conv, changed := c.setConversationHiddenLocal(ref.ID, body.Hidden)

	if body.Hidden {
		if conv != nil && !changed {
			return
		}

		c.emitMessage(&Message{
			Type:      EventChannelDelete,
			Channel:   ref.ID,
			UserID:    ev.UserID,
			Timestamp: ts,
		})

		return
	}

	if conv != nil && changed {
		c.emitMessage(&Message{
			Type:      EventConversationUpdate,
			Channel:   ref.ID,
			UserID:    ev.UserID,
			Timestamp: ts,
		})
	}
}

func (c *Client) handleMembershipChangedBody(ev *protoEvent, body *protoEventBody) {
	if body.Membership == nil || body.Membership.UserID == "" {
		return
	}

	c.rememberGroupRef(body.Membership.Group)

	convID := body.Membership.Group.ID
	if convID == "" {
		convID = ev.Group.ID
	}

	if convID == "" {
		return
	}

	var evType string

	switch body.Membership.State {
	case protoMembershipJoined:
		isAdmin := body.Membership.Role == protoRoleOwner || body.Membership.Role == protoRoleManager
		c.addChannelMemberLocal(convID, body.Membership.UserID, isAdmin)

		evType = EventMemberAdded
	case protoMembershipNotAMember:
		c.removeChannelMemberLocal(convID, body.Membership.UserID)

		evType = EventMemberRemoved
	default:
		return
	}

	c.emitMessage(&Message{
		Type:      evType,
		Channel:   convID,
		UserID:    body.Membership.UserID,
		Members:   []string{body.Membership.UserID},
		Timestamp: time.Now(),
	})
}

func (c *Client) handleUserStatusBody(body *protoEventBody) {
	p := c.applyUserStatusUpdate(body.UserStatus)
	if p == nil {
		return
	}

	c.emitMessage(&Message{
		Type:      EventPresenceChange,
		UserID:    p.UserID,
		Presence:  p,
		Timestamp: time.Now(),
	})
}

func (c *Client) handleReadStateBody(ev *protoEvent, body *protoEventBody) {
	convID := body.GroupViewed.ID
	if convID == "" {
		convID = body.ReadStateGroup.ID
	}

	if convID == "" {
		convID = ev.Group.ID
	}

	usec := max(body.ViewTimeUsec, body.ReadTimeUsec)

	c.updateChannelLastViewed(convID, usecToMillis(usec))
}

func (c *Client) runPollFallback(ctx context.Context, reconnecting bool) {
	pollCtx, cancel := context.WithCancel(ctx)
	c.setActiveStreamCancel(cancel)

	defer func() {
		cancel()
		c.setActiveStreamCancel(nil)
	}()

	c.markStreamConnected(pollCtx, nil, reconnecting)

	defer c.markStreamDisconnected(ctx, pollCtx.Err())

	lastSeen := make(map[string]time.Time)
	start := time.Now()

	for _, conv := range c.GetChannels() {
		lastSeen[conv.ID] = start
	}

	ticker := time.NewTicker(pollFallbackInterval)
	defer ticker.Stop()

	for {
		select {
		case <-pollCtx.Done():
			return
		case <-ticker.C:
			c.pollFallbackTick(pollCtx, lastSeen)
		}
	}
}

func (c *Client) pollFallbackTick(ctx context.Context, lastSeen map[string]time.Time) {
	c.lastWsActivity.Store(time.Now().UnixNano())

	for _, conv := range c.GetChannels() {
		if ctx.Err() != nil {
			return
		}

		if conv.IsHidden {
			continue
		}

		since, ok := lastSeen[conv.ID]
		if !ok {
			since = time.Now()
			lastSeen[conv.ID] = since

			continue
		}

		msgs, err := c.GetMessagesSince(ctx, conv.ID, since, 20)
		if err != nil {
			continue
		}

		for _, msg := range msgs {
			if !c.emitPolledMessage(conv.ID, since, lastSeen, msg) {
				break
			}
		}
	}
}

func (c *Client) emitPolledMessage(convID string, since time.Time, lastSeen map[string]time.Time, msg *ChatMessage) bool {
	if msg == nil || (msg.CreateAt <= 0 && msg.ID == "") {
		return true
	}

	var msgTime time.Time
	if msg.CreateAt > 0 {
		msgTime = time.UnixMilli(msg.CreateAt)
		if !msgTime.After(since) {
			return true
		}
	}

	if c.isEmittedPosted(msg.ID) {
		if msg.CreateAt > 0 && msgTime.After(lastSeen[convID]) {
			lastSeen[convID] = msgTime
		}

		return true
	}

	ts := msgTime
	if ts.IsZero() {
		ts = time.Now()
	}

	emitted := c.emitMessage(&Message{
		Type:      EventPosted,
		Channel:   msg.ConversationID,
		UserID:    msg.FromID,
		Username:  msg.DisplayName,
		Text:      msg.ContentText,
		Post:      msg,
		Timestamp: ts,
	})
	if !emitted {
		return false
	}

	c.recordEmittedPosted(msg.ID)

	if msg.CreateAt > 0 && msgTime.After(lastSeen[convID]) {
		lastSeen[convID] = msgTime
	}

	return true
}

func (c *Client) emitMessage(msg *Message) bool {
	if msg == nil {
		return false
	}

	select {
	case c.MessageChan <- msg:
		return true
	default:
		c.logger.Warnf("MessageChan full; dropping %s event", msg.Type)

		return false
	}
}

func timeFromMillis(ms int64) time.Time {
	if ms <= 0 {
		return time.Now()
	}

	return time.UnixMilli(ms)
}
