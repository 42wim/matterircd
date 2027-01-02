package slackclient

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/sirupsen/logrus"
	"github.com/slack-go/slack"
)

const (
	rtmIncomingBuffer        = 50
	rtmOutgoingBuffer        = 20
	rtmReadBuffer            = 16
	rtmConnectTimeout        = 10 * time.Second
	rtmWriteDeadline         = 10 * time.Second
	rtmInitialBackoff        = time.Second
	rtmMaxBackoff            = 30 * time.Second
	rtmDeadmanFactor         = 4
	rtmMsgDedupCap           = 1024
	rtmEventTypeAck          = ""
	rtmEventTypeHello        = "hello"
	rtmEventTypePong         = "pong"
	rtmEventTypeGoodbye      = "goodbye"
	rtmEventUnmarshallingErr = "unmarshalling_error"
	rtmEventAckErr           = "ack_error"
)

var errSuspendResume = errors.New("system suspend/resume")

type slackRTM struct {
	ctx            context.Context //nolint:containedctx // Session-scoped lifecycle context canceled by disconnect.
	cancel         context.CancelFunc
	done           chan struct{}
	incomingEvents chan slack.RTMEvent
	outgoing       chan any
	nextID         atomic.Int64

	pingInterval   time.Duration
	deadmanTimeout time.Duration
	initialBackoff time.Duration
	maxBackoff     time.Duration
	connectTimeout time.Duration

	connectRTM    func(context.Context) (*slack.Info, string, error)
	dialWS        func(context.Context, string, http.Header) (*websocket.Conn, *http.Response, error)
	closeIdleHTTP func()
	userAgent     string
	onInfo        func(*slack.Info)
	onConnect     func()
	logger        *logrus.Entry
	apiLogger     *logrus.Entry
	redactLogs    *atomic.Int32

	connMu       sync.Mutex
	activeConn   *websocket.Conn
	activeCancel context.CancelFunc
	activeCause  error

	pingMu      sync.Mutex
	pingWaiters map[int]chan error

	msgDedup rtmDedupCache
}

type rtmDedupCache struct {
	seen  map[string]struct{}
	ring  []string
	index int
}

func (d *rtmDedupCache) addAndCheckDuplicate(key string) bool {
	if key == "" {
		return false
	}

	if d.seen == nil {
		d.seen = make(map[string]struct{}, rtmMsgDedupCap)
		d.ring = make([]string, rtmMsgDedupCap)
	}

	if _, exists := d.seen[key]; exists {
		return true
	}

	if old := d.ring[d.index]; old != "" {
		delete(d.seen, old)
	}

	d.ring[d.index] = key
	d.seen[key] = struct{}{}
	d.index = (d.index + 1) % len(d.ring)

	return false
}

func slackMessageDedupKey(ev *slack.MessageEvent) string {
	if ev == nil || ev.Channel == "" {
		return ""
	}

	ch := normalizeChannelID(ev.Channel)
	if ch == "" {
		return ""
	}

	switch ev.SubType {
	case "message_replied":
		return ""
	case "message_changed":
		ts := cmp.Or(ev.EventTimestamp, ev.Timestamp)
		if ts == "" {
			return ""
		}

		return ch + "|changed|" + ts
	case "message_deleted":
		ts := cmp.Or(ev.DeletedTimestamp, ev.EventTimestamp, ev.Timestamp)
		if ts == "" {
			return ""
		}

		return ch + "|deleted|" + ts
	default:
		ts := cmp.Or(ev.Timestamp, ev.EventTimestamp)
		if ts == "" {
			return ""
		}

		return ch + "|" + ev.SubType + "|" + ts
	}
}

func newSlackRTM(
	sc *slack.Client,
	dialer *websocket.Dialer,
	hc *httpClient,
	onInfo func(*slack.Info),
	logger, apiLogger *logrus.Entry,
) *slackRTM {
	ctx, cancel := context.WithCancel(context.Background())

	var closeIdle func()
	if hc != nil {
		closeIdle = hc.closeIdleConnections
	}

	return &slackRTM{
		ctx:            ctx,
		cancel:         cancel,
		done:           make(chan struct{}),
		incomingEvents: make(chan slack.RTMEvent, rtmIncomingBuffer),
		outgoing:       make(chan any, rtmOutgoingBuffer),
		pingInterval:   rtmPingInterval,
		deadmanTimeout: rtmPingInterval * rtmDeadmanFactor,
		initialBackoff: rtmInitialBackoff,
		maxBackoff:     rtmMaxBackoff,
		connectTimeout: rtmConnectTimeout,
		connectRTM:     sc.ConnectRTMContext,
		dialWS:         dialer.DialContext,
		closeIdleHTTP:  closeIdle,
		onInfo:         onInfo,
		logger:         logger,
		apiLogger:      apiLogger,
	}
}

func (r *slackRTM) nextMessageID() int {
	return int(r.nextID.Add(1))
}

func (r *slackRTM) sendTyping(channelID string) {
	_ = r.tryEnqueueOutgoing(&slack.OutgoingMessage{
		ID:      r.nextMessageID(),
		Type:    "typing",
		Channel: channelID,
	})
}

func (r *slackRTM) registerPingWaiter(id int) chan error {
	ch := make(chan error, 1)

	r.pingMu.Lock()
	if r.pingWaiters == nil {
		r.pingWaiters = make(map[int]chan error)
	}

	r.pingWaiters[id] = ch
	r.pingMu.Unlock()

	return ch
}

func (r *slackRTM) unregisterPingWaiter(id int) {
	r.pingMu.Lock()
	delete(r.pingWaiters, id)
	r.pingMu.Unlock()
}

func (r *slackRTM) resolvePingWaiter(replyTo int) {
	if replyTo == 0 {
		return
	}

	r.pingMu.Lock()

	ch, ok := r.pingWaiters[replyTo]
	if ok {
		delete(r.pingWaiters, replyTo)
	}

	r.pingMu.Unlock()

	if ok {
		select {
		case ch <- nil:
		default:
		}
	}
}

func (r *slackRTM) failPingWaiters(err error) {
	if err == nil {
		err = slack.ErrRTMDisconnected
	}

	r.pingMu.Lock()
	waiters := r.pingWaiters
	r.pingWaiters = nil
	r.pingMu.Unlock()

	for _, ch := range waiters {
		select {
		case ch <- err:
		default:
		}
	}
}

func (r *slackRTM) ping(ctx context.Context) error {
	err := ctx.Err()
	if err != nil {
		return err
	}

	if r.ctx == nil || r.ctx.Err() != nil {
		return errors.New("slackclient: websocket not connected")
	}

	id := r.nextMessageID()
	waiter := r.registerPingWaiter(id)

	r.connMu.Lock()
	connected := r.activeConn != nil
	r.connMu.Unlock()

	if !connected {
		r.unregisterPingWaiter(id)

		return errors.New("slackclient: websocket not connected")
	}

	ping := &slack.Ping{
		ID:        id,
		Type:      "ping",
		Timestamp: time.Now().Unix(),
	}

	if !r.tryEnqueueOutgoing(ping) {
		r.unregisterPingWaiter(id)

		if r.ctx.Err() != nil {
			return errors.New("slackclient: websocket not connected")
		}

		return errors.New("slackclient: rtm outgoing queue full")
	}

	select {
	case waitErr := <-waiter:
		return waitErr
	case <-ctx.Done():
		r.unregisterPingWaiter(id)

		return ctx.Err()
	case <-r.ctx.Done():
		r.unregisterPingWaiter(id)

		return errors.New("slackclient: websocket not connected")
	}
}

func (r *slackRTM) tryEnqueueOutgoing(msg any) bool {
	if r.ctx != nil && r.ctx.Err() != nil {
		return false
	}

	select {
	case <-r.ctx.Done():
		return false
	case r.outgoing <- msg:
		return true
	default:
		return false
	}
}

func (r *slackRTM) drainOutgoing() {
	for {
		select {
		case <-r.outgoing:
		default:
			return
		}
	}
}

func (r *slackRTM) disconnect(timeout time.Duration) error {
	r.cancel()

	r.connMu.Lock()
	conn := r.activeConn
	cancel := r.activeCancel
	r.activeConn = nil
	r.activeCancel = nil
	r.connMu.Unlock()

	if cancel != nil {
		cancel()
	}

	if conn != nil {
		_ = conn.Close()
	}

	r.failPingWaiters(slack.ErrRTMDisconnected)

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-r.done:
		return nil
	case <-timer.C:
		return errors.New("slackclient: rtm disconnect timed out")
	}
}

func (r *slackRTM) forceReconnect(cause error, beforeClose func()) bool {
	return r.forceReconnectIf(cause, nil, beforeClose)
}

func (r *slackRTM) forceReconnectIf(cause error, allow func() bool, beforeClose func()) bool {
	r.connMu.Lock()
	conn := r.activeConn
	cancel := r.activeCancel

	if conn == nil || (allow != nil && !allow()) {
		r.connMu.Unlock()

		return false
	}

	if r.activeCause == nil {
		r.activeCause = cause
	}

	r.activeConn = nil
	r.activeCancel = nil
	r.connMu.Unlock()

	if beforeClose != nil {
		beforeClose()
	}

	if r.closeIdleHTTP != nil {
		r.closeIdleHTTP()
	}

	if cancel != nil {
		cancel()
	}

	_ = conn.Close()

	return true
}

func (r *slackRTM) beginConnection(conn *websocket.Conn) (context.Context, context.CancelFunc) {
	connCtx, connCancel := context.WithCancel(r.ctx)

	r.connMu.Lock()
	if r.onConnect != nil {
		r.onConnect()
	}

	r.activeConn = conn
	r.activeCancel = connCancel
	r.activeCause = nil
	r.connMu.Unlock()

	return connCtx, connCancel
}

func (r *slackRTM) endConnection(conn *websocket.Conn, connCancel context.CancelFunc) error {
	r.connMu.Lock()
	if r.activeConn == conn {
		r.activeConn = nil
		r.activeCancel = nil
	}

	overrideCause := r.activeCause
	r.activeCause = nil
	r.connMu.Unlock()

	if connCancel != nil {
		connCancel()
	}

	if conn != nil {
		_ = conn.Close()
	}

	r.failPingWaiters(slack.ErrRTMDisconnected)

	return overrideCause
}

func (r *slackRTM) emit(ctx context.Context, ev slack.RTMEvent) bool {
	if r.ctx.Err() != nil || ctx.Err() != nil {
		return false
	}

	select {
	case <-r.ctx.Done():
		return false
	case <-ctx.Done():
		return false
	case r.incomingEvents <- ev:
		return true
	}
}

func (r *slackRTM) emitNonBlocking(ev slack.RTMEvent) {
	select {
	case r.incomingEvents <- ev:
	default:
	}
}

func (r *slackRTM) run() {
	defer close(r.done)
	defer close(r.incomingEvents)

	for connectionCount := 0; ; connectionCount++ {
		if r.ctx.Err() != nil {
			return
		}

		info, conn, err := r.connectLoop(connectionCount)
		if err != nil {
			return
		}

		if r.onInfo != nil && info != nil {
			r.onInfo(info)
		}

		connCtx, connCancel := r.beginConnection(conn)

		if !r.emit(r.ctx, slack.RTMEvent{
			Type: "connected",
			Data: &slack.ConnectedEvent{
				ConnectionCount: connectionCount,
				Info:            info,
			},
		}) {
			_ = r.endConnection(conn, connCancel)

			return
		}

		if r.serveConnection(connCtx, connCancel, conn) {
			return
		}
	}
}

func (r *slackRTM) connectLoop(connectionCount int) (*slack.Info, *websocket.Conn, error) {
	baseBackoff := r.initialBackoff
	if baseBackoff <= 0 {
		baseBackoff = rtmInitialBackoff
	}

	maxBackoff := r.maxBackoff
	if maxBackoff <= 0 {
		maxBackoff = rtmMaxBackoff
	}

	for attempt := 1; ; attempt++ {
		if !r.emit(r.ctx, slack.RTMEvent{
			Type: "connecting",
			Data: &slack.ConnectingEvent{
				Attempt:         attempt,
				ConnectionCount: connectionCount,
			},
		}) {
			return nil, nil, slack.ErrRTMDisconnected
		}

		info, conn, err := r.dialOnce()
		if err == nil {
			return info, conn, nil
		}

		if r.ctx.Err() != nil {
			return nil, nil, slack.ErrRTMDisconnected
		}

		if isFatalRTMAuthError(err) {
			r.emit(r.ctx, slack.RTMEvent{
				Type: "invalid_auth",
				Data: &slack.InvalidAuthEvent{},
			})

			return nil, nil, err
		}

		wait := computeRTMBackoff(err, baseBackoff, maxBackoff)
		baseBackoff = min(baseBackoff*2, maxBackoff)

		if !r.emit(r.ctx, slack.RTMEvent{
			Type: "connection_error",
			Data: &slack.ConnectionErrorEvent{
				Attempt:  attempt,
				Backoff:  wait,
				ErrorObj: err,
			},
		}) {
			return nil, nil, slack.ErrRTMDisconnected
		}

		if !r.sleepContext(wait) {
			return nil, nil, slack.ErrRTMDisconnected
		}
	}
}

func (r *slackRTM) dialOnce() (*slack.Info, *websocket.Conn, error) {
	timeout := r.connectTimeout
	if timeout <= 0 {
		timeout = rtmConnectTimeout
	}

	attemptCtx, cancel := context.WithTimeout(r.ctx, timeout)
	defer cancel()

	info, wsURL, err := r.connectRTM(attemptCtx)
	if err != nil {
		return nil, nil, err
	}

	upgradeHeader := http.Header{}
	upgradeHeader.Add("Origin", "https://api.slack.com")

	if r.userAgent != "" {
		upgradeHeader.Set("User-Agent", r.userAgent)
	}

	conn, resp, err := r.dialWS(attemptCtx, wsURL, upgradeHeader)
	statusCode := 0

	if resp != nil {
		statusCode = resp.StatusCode
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}

	if err != nil {
		if statusCode != 0 {
			return nil, nil, fmt.Errorf("slackclient: websocket dial failed (status=%d): %w", statusCode, err)
		}

		return nil, nil, err
	}

	return info, conn, nil
}

func (r *slackRTM) sleepContext(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-timer.C:
		return true
	case <-r.ctx.Done():
		return false
	}
}

func isFatalRTMAuthCode(code string) bool {
	switch code {
	case "invalid_auth",
		"account_inactive",
		"not_authed",
		"token_revoked",
		"token_expired",
		"user_removed_from_team",
		"team_access_not_granted",
		"ekm_access_denied":
		return true
	default:
		return false
	}
}

func isFatalRTMAuthError(err error) bool {
	if err == nil {
		return false
	}

	if isFatalRTMAuthCode(err.Error()) {
		return true
	}

	slackErr, ok := errors.AsType[slack.SlackErrorResponse](err)
	if ok && isFatalRTMAuthCode(slackErr.Err) {
		return true
	}

	slackErrPtr, ok := errors.AsType[*slack.SlackErrorResponse](err)
	if ok && slackErrPtr != nil && isFatalRTMAuthCode(slackErrPtr.Err) {
		return true
	}

	scErr, ok := errors.AsType[slack.StatusCodeError](err)
	if ok && scErr.Code == http.StatusNotFound {
		return true
	}

	return false
}

func computeRTMBackoff(err error, base, maxBackoff time.Duration) time.Duration {
	wait := min(jitterDuration(min(base, maxBackoff)), maxBackoff)

	rl, ok := errors.AsType[*slack.RateLimitedError](err)
	if ok && rl.RetryAfter > wait {
		return rl.RetryAfter
	}

	return wait
}

func jitterDuration(base time.Duration) time.Duration {
	if base <= 1 {
		return base
	}

	jitter, err := rand.Int(rand.Reader, big.NewInt(int64(base/2)+1))
	if err != nil {
		return base
	}

	return base + time.Duration(jitter.Int64())
}

// serveConnection runs the lifecycle of a single WebSocket connection and waits
// for its reader goroutine to exit before returning, so an old connection can
// never signal or terminate a replacement connection. Returns true when the
// RTM session has been intentionally stopped.
func (r *slackRTM) serveConnection(connCtx context.Context, connCancel context.CancelFunc, conn *websocket.Conn) bool {
	rawCh := make(chan json.RawMessage, rtmReadBuffer)
	readErrCh := make(chan error, 1)
	readerDone := make(chan struct{})

	go r.readLoop(connCtx, conn, rawCh, readErrCh, readerDone)

	cause := r.connectionLoop(connCtx, conn, rawCh, readErrCh)
	overrideCause := r.endConnection(conn, connCancel)

	<-readerDone
	r.drainOutgoing()

	if r.ctx.Err() != nil {
		r.emitNonBlocking(slack.RTMEvent{
			Type: "disconnected",
			Data: &slack.DisconnectedEvent{
				Intentional: true,
				Cause:       slack.ErrRTMDisconnected,
			},
		})

		return true
	}

	if overrideCause != nil {
		cause = overrideCause
	} else {
		if r.closeIdleHTTP != nil {
			// Evict stale pooled HTTP sockets on unintentional drops (e.g. deadman
			// timeout, network reset, or goodbye) before connectLoop redials;
			// forceReconnect paths already invoked closeIdleHTTP.
			r.closeIdleHTTP()
		}

		cause = wrapRoutineDisconnectCause(cause)
	}

	//nolint:contextcheck // DisconnectedEvent is emitted on the session context after connCtx is canceled.
	r.emit(r.ctx, slack.RTMEvent{
		Type: "disconnected",
		Data: &slack.DisconnectedEvent{
			Intentional: false,
			Cause:       cause,
		},
	})

	return false
}

func isRoutineWSCloseError(err error) bool {
	closeErr, ok := errors.AsType[*websocket.CloseError](err)
	if !ok {
		return false
	}

	return closeErr.Code == websocket.CloseGoingAway || closeErr.Code == websocket.CloseServiceRestart
}

func wrapRoutineDisconnectCause(cause error) error {
	if cause == nil || errors.Is(cause, ErrRoutineReconnect) {
		return cause
	}

	if errors.Is(cause, slack.ErrRTMGoodbye) || isRoutineWSCloseError(cause) {
		return fmt.Errorf("%w: %w", ErrRoutineReconnect, cause)
	}

	return cause
}

func (r *slackRTM) readLoop(
	connCtx context.Context,
	conn *websocket.Conn,
	rawCh chan<- json.RawMessage,
	readErrCh chan<- error,
	done chan<- struct{},
) {
	defer close(done)

	for {
		_, payload, err := conn.ReadMessage()
		if err != nil {
			if _, isClose := errors.AsType[*websocket.CloseError](err); connCtx.Err() == nil && !isClose {
				r.emitNonBlocking(slack.RTMEvent{
					Type: "incoming_error",
					Data: &slack.IncomingEventError{ErrorObj: err},
				})
			}

			readErrCh <- err

			return
		}

		if len(payload) == 0 {
			continue
		}

		select {
		case rawCh <- json.RawMessage(payload):
		case <-connCtx.Done():
			return
		}
	}
}

func (r *slackRTM) drainRawCh(
	connCtx context.Context,
	rawCh <-chan json.RawMessage,
	deadman *time.Timer,
	deadmanTimeout time.Duration,
) bool {
	for {
		select {
		case raw := <-rawCh:
			if r.handleRawEvent(connCtx, raw, deadman, deadmanTimeout) == rtmEventTypeGoodbye {
				return true
			}
		default:
			return false
		}
	}
}

func (r *slackRTM) connectionLoop(
	connCtx context.Context,
	conn *websocket.Conn,
	rawCh <-chan json.RawMessage,
	readErrCh <-chan error,
) error {
	pingInterval := r.pingInterval
	if pingInterval <= 0 {
		pingInterval = rtmPingInterval
	}

	deadmanTimeout := r.deadmanTimeout
	if deadmanTimeout <= 0 {
		deadmanTimeout = pingInterval * rtmDeadmanFactor
	}

	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()

	deadman := time.NewTimer(deadmanTimeout)
	defer deadman.Stop()

	for {
		select {
		case <-connCtx.Done():
			return connCtx.Err()
		case err := <-readErrCh:
			if r.drainRawCh(connCtx, rawCh, deadman, deadmanTimeout) {
				return slack.ErrRTMGoodbye
			}

			return err
		case <-deadman.C:
			return slack.ErrRTMDeadman
		case <-ticker.C:
			err := r.writePing(conn)
			if err != nil {
				return err
			}
		case msg := <-r.outgoing:
			err := r.writeOutgoing(connCtx, conn, msg)
			if err != nil {
				return err
			}
		case raw := <-rawCh:
			if r.handleRawEvent(connCtx, raw, deadman, deadmanTimeout) == rtmEventTypeGoodbye {
				return slack.ErrRTMGoodbye
			}
		}
	}
}

func (r *slackRTM) writeJSONWithDeadline(conn *websocket.Conn, payload any) error {
	err := conn.SetWriteDeadline(time.Now().Add(rtmWriteDeadline))
	if err != nil {
		return err
	}

	err = conn.WriteJSON(payload)
	if err != nil {
		return err
	}

	return conn.SetWriteDeadline(time.Time{})
}

func (r *slackRTM) writePing(conn *websocket.Conn) error {
	ping := &slack.Ping{
		ID:        r.nextMessageID(),
		Type:      "ping",
		Timestamp: time.Now().Unix(),
	}

	if r.apiLogger != nil {
		r.apiLogger.Tracef("RTM sending ping id=%d", ping.ID)
	}

	return r.writeJSONWithDeadline(conn, ping)
}

func (r *slackRTM) writeOutgoing(connCtx context.Context, conn *websocket.Conn, msg any) error {
	switch m := msg.(type) {
	case *slack.Ping:
		if r.apiLogger != nil {
			r.apiLogger.Tracef("RTM sending ping id=%d", m.ID)
		}

		return r.writeJSONWithDeadline(conn, m)
	case *slack.OutgoingMessage:
		if len([]rune(m.Text)) > slack.MaxMessageTextLength {
			r.emit(connCtx, slack.RTMEvent{
				Type: "outgoing_error",
				Data: &slack.MessageTooLongEvent{
					Message:   *m,
					MaxLength: slack.MaxMessageTextLength,
				},
			})

			return nil
		}

		err := r.writeJSONWithDeadline(conn, m)
		if err != nil {
			r.emit(connCtx, slack.RTMEvent{
				Type: "outgoing_error",
				Data: &slack.OutgoingErrorEvent{
					Message:  *m,
					ErrorObj: err,
				},
			})
		}

		return nil
	default:
		return nil
	}
}

func (r *slackRTM) handleRawEvent(connCtx context.Context, raw json.RawMessage, deadman *time.Timer, deadmanTimeout time.Duration) string {
	var event slack.Event

	err := json.Unmarshal(raw, &event)
	if err != nil {
		r.emit(connCtx, slack.RTMEvent{
			Type: rtmEventUnmarshallingErr,
			Data: &slack.UnmarshallingErrorEvent{ErrorObj: err},
		})

		return ""
	}

	if r.apiLogger != nil {
		r.apiLogger.Tracef("RTM incoming event type=%q", event.Type)
	}

	switch event.Type {
	case rtmEventTypeAck:
		r.handleAck(connCtx, raw)
	case rtmEventTypeHello:
		r.emit(connCtx, slack.RTMEvent{Type: "hello", Data: &slack.HelloEvent{}})
	case rtmEventTypePong:
		r.handlePong(connCtx, raw, deadman, deadmanTimeout)
	case rtmEventTypeGoodbye:
		// Handled by caller so serveConnection exits cleanly with ErrRTMGoodbye.
	default:
		r.handleMappedEvent(connCtx, event.Type, raw)
	}

	return event.Type
}

func (r *slackRTM) handleAck(connCtx context.Context, raw json.RawMessage) {
	ack := &slack.AckMessage{}

	err := json.Unmarshal(raw, ack)
	if err != nil {
		if entryEnabled(r.logger, logrus.DebugLevel) {
			r.logger.Debugf("RTM error unmarshalling ack event: %v", redactErrValue(redactLevelFromAtomic(r.redactLogs), err))
		}

		return
	}

	if ack.Ok {
		r.emit(connCtx, slack.RTMEvent{Type: "ack", Data: ack})

		return
	}

	if ack.Error != nil {
		if ack.Error.Code == -1 && ack.Error.Msg == "slow down, too many messages..." {
			r.emit(connCtx, slack.RTMEvent{Type: rtmEventAckErr, Data: &slack.RateLimitEvent{}})
		} else {
			r.emit(connCtx, slack.RTMEvent{
				Type: rtmEventAckErr,
				Data: &slack.AckErrorEvent{ErrorObj: ack.Error, ReplyTo: ack.ReplyTo},
			})
		}

		return
	}

	r.emit(connCtx, slack.RTMEvent{
		Type: rtmEventAckErr,
		Data: &slack.AckErrorEvent{ErrorObj: errors.New("ack decode failure")},
	})
}

func (r *slackRTM) handlePong(connCtx context.Context, raw json.RawMessage, deadman *time.Timer, deadmanTimeout time.Duration) {
	deadman.Reset(deadmanTimeout)

	var p slack.Pong

	err := json.Unmarshal(raw, &p)
	if err != nil {
		if entryEnabled(r.logger, logrus.DebugLevel) {
			r.logger.Debugf("RTM error unmarshalling pong event: %v", redactErrValue(redactLevelFromAtomic(r.redactLogs), err))
		}

		return
	}

	r.resolvePingWaiter(p.ReplyTo)

	latency := time.Since(time.Unix(p.Timestamp, 0))
	r.emit(connCtx, slack.RTMEvent{
		Type: "latency_report",
		Data: &slack.LatencyReport{Value: latency},
	})
}

func (r *slackRTM) handleMappedEvent(connCtx context.Context, typeStr string, raw json.RawMessage) {
	v, exists := slack.EventMapping[typeStr]
	if !exists {
		err := slack.NewUnmappedError("RTM Error", typeStr, raw)
		r.emit(connCtx, slack.RTMEvent{
			Type: rtmEventUnmarshallingErr,
			Data: &slack.UnmarshallingErrorEvent{ErrorObj: err},
		})

		return
	}

	recvEvent := reflect.New(reflect.TypeOf(v)).Interface()

	err := json.Unmarshal(raw, recvEvent)
	if err != nil {
		r.emit(connCtx, slack.RTMEvent{
			Type: rtmEventUnmarshallingErr,
			Data: &slack.UnmarshallingErrorEvent{
				ErrorObj: fmt.Errorf("RTM Error: Could not unmarshall event %q", typeStr),
			},
		})

		return
	}

	if msg, ok := recvEvent.(*slack.MessageEvent); ok && r.msgDedup.addAndCheckDuplicate(slackMessageDedupKey(msg)) {
		return
	}

	r.emit(connCtx, slack.RTMEvent{Type: typeStr, Data: recvEvent})
}
