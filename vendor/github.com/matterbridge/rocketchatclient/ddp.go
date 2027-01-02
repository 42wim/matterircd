package rocketchatclient

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/sirupsen/logrus"
)

const (
	ddpHandshakeTimeout        = 15 * time.Second
	ddpMethodTimeout           = 15 * time.Second
	ddpPingInterval            = 25 * time.Second
	ddpPongTimeout             = 15 * time.Second
	ddpReadTimeout             = 50 * time.Second
	ddpWriteTimeout            = 10 * time.Second
	ddpTCPKeepAlive            = 30 * time.Second
	initialReconnectDelay      = 250 * time.Millisecond
	handshakeRetryStep         = 500 * time.Millisecond
	maxFastHandshakeRetries    = 3
	maxReconnectBackoff        = 30 * time.Second
	eventQueueSize             = 2048
	maxInitialRoomSubs         = 100
	userPageTimeout            = 30 * time.Second
	parentFetchTimeout         = 3 * time.Second
	reconnectSyncOverlap       = 5 * time.Second
	reconnectSyncTimeout       = 30 * time.Second
	memberCacheInvalidateAfter = 15 * time.Minute
	unseenUpdateSkew           = 5 * time.Second

	ddpFieldMsg        = "msg"
	streamRoomMessages = "stream-room-messages"
	myMessagesEvent    = "__my_messages__"
	streamNotifyUser   = "stream-notify-user"
	streamNotifyLogged = "stream-notify-logged"
	streamNotifyRoom   = "stream-notify-room"
	actionRemoved      = "removed"
	memberActionJoin   = "join"
	memberActionLeave  = "leave"
)

type ddpEnvelope struct {
	Msg        string          `json:"msg"`
	ID         string          `json:"id,omitempty"`
	Session    string          `json:"session,omitempty"`
	Collection string          `json:"collection,omitempty"`
	Subs       []string        `json:"subs,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	Error      *ddpError       `json:"error,omitempty"`
	Fields     *ddpFields      `json:"fields,omitempty"`
	Reason     string          `json:"reason,omitempty"`
}

type ddpFields struct {
	EventName string            `json:"eventName"`
	Args      []json.RawMessage `json:"args"`
}

type ddpError struct {
	Error   any    `json:"error"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

func (e *ddpError) String() string {
	if e == nil {
		return ""
	}

	detail := e.Reason
	if detail == "" {
		detail = e.Message
	}

	if e.Error != nil {
		code := fmt.Sprintf("%v", e.Error)
		if detail != "" && !strings.Contains(detail, code) {
			return code + ": " + detail
		}

		if detail == "" {
			return code
		}
	}

	return detail
}

type ddpMethodResult struct {
	result json.RawMessage
	err    error
}

type ddpEventKind int

const (
	ddpEventReady ddpEventKind = iota
	ddpEventReconnect
	ddpEventSyncStart
	ddpEventSyncEnd
	ddpEventChanged
	ddpEventSyncedMsg
	ddpEventSyncedDelete
	ddpEventRoomChange
	ddpEventRoomRemove
	ddpEventMember
	ddpEventUsersLoaded
)

type ddpEvent struct {
	kind       ddpEventKind
	downtime   time.Duration
	collection string
	fields     *ddpFields
	msg        *Message
	syncSince  time.Time
	roomID     string
	msgID      string
	room       *Room
	member     *MemberEvent
}

var errKeepalivePongTimeout = errors.New("rocketchatclient: keepalive pong timeout")

type ddpDialMeta struct {
	remoteAddr   string
	cfRay        string
	serverHeader string
}

type ddpHandshakeCloseError struct {
	meta ddpDialMeta
	err  error
}

func (e *ddpHandshakeCloseError) Error() string {
	var details []string

	if e.meta.remoteAddr != "" {
		details = append(details, "remote="+e.meta.remoteAddr)
	}

	if e.meta.cfRay != "" {
		details = append(details, "cf-ray="+e.meta.cfRay)
	}

	if e.meta.serverHeader != "" {
		details = append(details, "server="+e.meta.serverHeader)
	}

	if len(details) == 0 {
		return fmt.Sprintf("rocketchatclient: websocket closed before DDP connected: %v", e.err)
	}

	return fmt.Sprintf("rocketchatclient: websocket closed before DDP connected (%s): %v", strings.Join(details, " "), e.err)
}

func (e *ddpHandshakeCloseError) Unwrap() error {
	return e.err
}

type ddpConn struct {
	ws            *websocket.Conn
	meta          ddpDialMeta
	writeCh       chan []byte
	pongCh        chan []byte
	closed        chan struct{}
	closeOnce     sync.Once
	synced        atomic.Bool
	suspendClosed atomic.Bool
	recvSeq       atomic.Uint64
	wg            sync.WaitGroup

	waitersMu     sync.Mutex
	connectedCh   chan struct{}
	connectErr    error
	closeErr      error
	methodWaiters map[string]chan ddpMethodResult
	subWaiters    map[string]chan error
	pingWaiters   map[string]chan error
	nextID        atomic.Uint64
}

func newDDPConn(ws *websocket.Conn) *ddpConn {
	var meta ddpDialMeta
	if ws != nil && ws.RemoteAddr() != nil {
		meta.remoteAddr = ws.RemoteAddr().String()
	}

	conn := &ddpConn{
		ws:            ws,
		meta:          meta,
		writeCh:       make(chan []byte, 64),
		pongCh:        make(chan []byte, 16),
		closed:        make(chan struct{}),
		connectedCh:   make(chan struct{}),
		methodWaiters: make(map[string]chan ddpMethodResult),
		subWaiters:    make(map[string]chan error),
		pingWaiters:   make(map[string]chan error),
	}

	if ws != nil {
		prevClose := ws.CloseHandler()
		ws.SetCloseHandler(func(code int, text string) error {
			// Record peer close errors before prevClose sends a close reply
			// (which causes concurrent writeLoop writes to fail with ErrCloseSent).
			conn.recordCloseErr(&websocket.CloseError{Code: code, Text: text})

			return prevClose(code, text)
		})
	}

	return conn
}

func (d *ddpConn) recordCloseErr(err error) {
	if err == nil {
		return
	}

	_, isCloseErr := errors.AsType[*websocket.CloseError](err)

	d.waitersMu.Lock()
	if d.closeErr == nil || (isCloseErr && errors.Is(d.closeErr, websocket.ErrCloseSent)) {
		d.closeErr = err
	}
	d.waitersMu.Unlock()
}

func (d *ddpConn) getCloseErr() error {
	d.waitersMu.Lock()
	err := d.closeErr
	d.waitersMu.Unlock()

	return err
}

func (d *ddpConn) close() {
	d.closeOnce.Do(func() {
		close(d.closed)

		if d.ws != nil {
			_ = d.ws.Close()
		}

		d.waitersMu.Lock()

		for id, ch := range d.methodWaiters {
			delete(d.methodWaiters, id)

			ch <- ddpMethodResult{err: errors.New("rocketchatclient: websocket closed")}
		}

		for id, ch := range d.subWaiters {
			delete(d.subWaiters, id)

			ch <- errors.New("rocketchatclient: websocket closed")
		}

		for id, ch := range d.pingWaiters {
			delete(d.pingWaiters, id)

			ch <- errors.New("rocketchatclient: websocket closed")
		}

		d.waitersMu.Unlock()
	})
}

func (d *ddpConn) sendRaw(ctx context.Context, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	select {
	case d.writeCh <- data:
		return nil
	case <-d.closed:
		return errors.New("rocketchatclient: websocket closed")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *ddpConn) sendPong(id string) {
	msg := map[string]string{ddpFieldMsg: "pong"}
	if id != "" {
		msg["id"] = id
	}

	data, err := json.Marshal(msg)
	if err != nil {
		return
	}

	select {
	case d.pongCh <- data:
	case <-d.closed:
	default:
	}
}

func (d *ddpConn) sendPing(ctx context.Context) error {
	id := "ping-" + strconv.FormatUint(d.nextID.Add(1), 10)
	ch := make(chan error, 1)

	d.waitersMu.Lock()

	select {
	case <-d.closed:
		d.waitersMu.Unlock()

		return errors.New("rocketchatclient: websocket closed")
	default:
	}

	d.pingWaiters[id] = ch
	d.waitersMu.Unlock()

	cleanup := func() {
		d.waitersMu.Lock()
		delete(d.pingWaiters, id)
		d.waitersMu.Unlock()
	}

	req := map[string]string{
		ddpFieldMsg: "ping",
		"id":        id,
	}

	err := d.sendRaw(ctx, req)
	if err != nil {
		cleanup()

		return err
	}

	select {
	case pingErr := <-ch:
		return pingErr
	case <-d.closed:
		cleanup()

		return errors.New("rocketchatclient: websocket closed")
	case <-ctx.Done():
		cleanup()

		return ctx.Err()
	}
}

func (d *ddpConn) resolvePong(id string) {
	d.waitersMu.Lock()
	defer d.waitersMu.Unlock()

	if id != "" {
		if ch, ok := d.pingWaiters[id]; ok {
			delete(d.pingWaiters, id)

			select {
			case ch <- nil:
			default:
			}
		}

		return
	}

	for waitID, ch := range d.pingWaiters {
		delete(d.pingWaiters, waitID)

		select {
		case ch <- nil:
		default:
		}
	}
}

// WsPing sends a DDP WebSocket ping and blocks until a matching pong arrives or ctx ends.
func (c *Client) WsPing(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	c.connMu.Lock()
	conn := c.activeConn
	c.connMu.Unlock()

	if conn == nil || !c.Connected() {
		return errors.New("rocketchatclient: websocket not connected")
	}

	c.logger.Trace("WsPing: sending ping")

	return conn.sendPing(ctx)
}

func (d *ddpConn) callMethod(ctx context.Context, method string, params ...any) error {
	id := strconv.FormatUint(d.nextID.Add(1), 10)
	ch := make(chan ddpMethodResult, 1)

	d.waitersMu.Lock()
	d.methodWaiters[id] = ch
	d.waitersMu.Unlock()

	cleanup := func() {
		d.waitersMu.Lock()
		delete(d.methodWaiters, id)
		d.waitersMu.Unlock()
	}

	req := map[string]any{
		ddpFieldMsg: "method",
		"method":    method,
		"id":        id,
		"params":    params,
	}

	err := d.sendRaw(ctx, req)
	if err != nil {
		cleanup()

		return err
	}

	timer := time.NewTimer(ddpMethodTimeout)
	defer timer.Stop()

	select {
	case res := <-ch:
		return res.err
	case <-d.closed:
		cleanup()

		return errors.New("rocketchatclient: websocket closed during method call")
	case <-timer.C:
		cleanup()

		return fmt.Errorf("rocketchatclient: DDP method %q timed out", method)
	case <-ctx.Done():
		cleanup()

		return ctx.Err()
	}
}

func (d *ddpConn) subscribe(ctx context.Context, name string, params ...any) (string, error) {
	id := "sub-" + strconv.FormatUint(d.nextID.Add(1), 10)
	ch := make(chan error, 1)

	d.waitersMu.Lock()
	d.subWaiters[id] = ch
	d.waitersMu.Unlock()

	cleanup := func() {
		d.waitersMu.Lock()
		delete(d.subWaiters, id)
		d.waitersMu.Unlock()
	}

	req := map[string]any{
		ddpFieldMsg: "sub",
		"id":        id,
		"name":      name,
		"params":    params,
	}

	err := d.sendRaw(ctx, req)
	if err != nil {
		cleanup()

		return "", err
	}

	timer := time.NewTimer(ddpMethodTimeout)
	defer timer.Stop()

	select {
	case subErr := <-ch:
		if subErr != nil {
			return "", subErr
		}

		return id, nil
	case <-d.closed:
		cleanup()

		return "", errors.New("rocketchatclient: websocket closed during subscribe")
	case <-timer.C:
		cleanup()

		return "", fmt.Errorf("rocketchatclient: DDP subscribe %q timed out", name)
	case <-ctx.Done():
		cleanup()

		return "", ctx.Err()
	}
}

func (d *ddpConn) unsubscribe(ctx context.Context, subID string) error {
	if subID == "" {
		return nil
	}

	req := map[string]any{
		ddpFieldMsg: "unsub",
		"id":        subID,
	}

	return d.sendRaw(ctx, req)
}

func (c *Client) pingInterval() time.Duration {
	if c.pingIntervalOverride > 0 {
		return c.pingIntervalOverride
	}

	return ddpPingInterval
}

func (c *Client) pongTimeout() time.Duration {
	if c.pongTimeoutOverride > 0 {
		return c.pongTimeoutOverride
	}

	return ddpPongTimeout
}

func (c *Client) readTimeout() time.Duration {
	if c.readTimeoutOverride > 0 {
		return c.readTimeoutOverride
	}

	return ddpReadTimeout
}

func (c *Client) writeDDPFrame(conn *ddpConn, data []byte) error {
	c.logDDPSend(data)

	err := conn.ws.SetWriteDeadline(time.Now().Add(ddpWriteTimeout))
	if err != nil {
		return err
	}

	return conn.ws.WriteMessage(websocket.TextMessage, data)
}

func (c *Client) writeLoopFrame(conn *ddpConn, label string, data []byte) bool {
	err := c.writeDDPFrame(conn, data)
	if err != nil {
		conn.recordCloseErr(err)
		c.logger.Warnf("ddp %s: %s", label, c.redactErr(err))

		return false
	}

	return true
}

func (c *Client) drainPriorityPong(conn *ddpConn) (bool, bool) {
	select {
	case data := <-conn.pongCh:
		return true, c.writeLoopFrame(conn, "write pong", data)
	default:
		return false, true
	}
}

func (c *Client) checkKeepalivePong(conn *ddpConn, pingRecvSeq uint64) bool {
	if conn.recvSeq.Load() != pingRecvSeq {
		return true
	}

	conn.recordCloseErr(errKeepalivePongTimeout)
	c.logger.Warnf("ddp keepalive pong timed out after %s", c.pongTimeout())

	return false
}

type keepaliveState struct {
	pongTimer   *time.Timer
	pongCh      <-chan time.Time
	pingRecvSeq uint64
}

func (k *keepaliveState) stop() {
	if k.pongTimer != nil {
		k.pongTimer.Stop()
		k.pongTimer = nil
		k.pongCh = nil
	}
}

func (c *Client) sendKeepalivePing(conn *ddpConn, payload []byte, state *keepaliveState) bool {
	seqBeforePing := conn.recvSeq.Load()

	if !c.writeLoopFrame(conn, "write ping", payload) {
		return false
	}

	if state.pongCh == nil {
		state.pingRecvSeq = seqBeforePing
		state.pongTimer = time.NewTimer(c.pongTimeout())
		state.pongCh = state.pongTimer.C
	}

	return true
}

func (c *Client) writeLoop(ctx context.Context, conn *ddpConn) {
	defer conn.wg.Done()
	defer conn.close()

	pingTicker := time.NewTicker(c.pingInterval())
	defer pingTicker.Stop()

	var ka keepaliveState
	defer ka.stop()

	pingPayload := []byte(`{"msg":"ping","id":"keepalive"}`)

	for {
		// Prioritize pong responses so heartbeats cannot be delayed behind outbound frames.
		sent, ok := c.drainPriorityPong(conn)
		if !ok {
			return
		}

		if sent {
			continue
		}

		select {
		case <-ctx.Done():
			return
		case <-conn.closed:
			return
		case data := <-conn.pongCh:
			if !c.writeLoopFrame(conn, "write pong", data) {
				return
			}
		case data := <-conn.writeCh:
			if !c.writeLoopFrame(conn, "write", data) {
				return
			}
		case <-pingTicker.C:
			if !c.sendKeepalivePing(conn, pingPayload, &ka) {
				return
			}
		case <-ka.pongCh:
			ka.pongTimer = nil
			ka.pongCh = nil

			if !c.checkKeepalivePong(conn, ka.pingRecvSeq) {
				return
			}
		}
	}
}

func (c *Client) readLoop(ctx context.Context, conn *ddpConn) {
	defer conn.wg.Done()
	defer conn.close()

	readTimeout := c.readTimeout()

	for {
		err := conn.ws.SetReadDeadline(time.Now().Add(readTimeout))
		if err != nil {
			conn.recordCloseErr(err)

			return
		}

		_, data, err := conn.ws.ReadMessage()
		if err != nil {
			conn.recordCloseErr(err)

			if ctx.Err() == nil {
				c.logger.Warnf("ddp read: %s", c.redactErr(err))
			}

			return
		}

		conn.recvSeq.Add(1)

		var env ddpEnvelope

		err = json.Unmarshal(data, &env)
		if err != nil {
			if c.debugEnabled() {
				c.logger.Debugf("ddp unmarshal: %s", c.redactErr(err))
			}

			continue
		}

		c.handleDDPFrame(ctx, conn, &env)
	}
}

func (c *Client) logDDPSend(data []byte) {
	if c.logger == nil || !c.logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
		return
	}

	var meta struct {
		Msg    string `json:"msg"`
		ID     string `json:"id"`
		Method string `json:"method"`
		Name   string `json:"name"`
	}

	err := json.Unmarshal(data, &meta)
	if err != nil {
		c.logger.Tracef("ddp send: raw (%d bytes)", len(data))

		return
	}

	// Only log frame metadata; params may carry resume tokens, passwords, or message text.
	c.logger.Tracef("ddp send: msg=%s id=%s method=%s name=%s", meta.Msg, meta.ID, meta.Method, meta.Name)
}

func (c *Client) logDDPRecv(env *ddpEnvelope) {
	if c.logger == nil || !c.logger.Logger.IsLevelEnabled(logrus.TraceLevel) || env == nil {
		return
	}

	eventName := ""
	if env.Fields != nil {
		eventName = env.Fields.EventName
	}

	// Only log frame metadata; result and args may carry tokens or message text.
	c.logger.Tracef("ddp recv: msg=%s id=%s collection=%s event=%s", env.Msg, env.ID, env.Collection, eventName)
}

func (c *Client) handleDDPFrame(ctx context.Context, conn *ddpConn, env *ddpEnvelope) {
	c.logDDPRecv(env)

	switch env.Msg {
	case "ping":
		if conn.synced.Load() {
			c.lastSync.Store(time.Now().UnixNano())
		}

		conn.sendPong(env.ID)
	case "pong":
		if conn.synced.Load() {
			c.lastSync.Store(time.Now().UnixNano())
		}

		conn.resolvePong(env.ID)
	case "connected":
		conn.signalConnected(nil)
	case "failed":
		conn.signalConnected(fmt.Errorf("rocketchatclient: DDP protocol negotiation failed: %s", env.Reason))
	case "result":
		conn.resolveMethod(env)
	case "ready":
		conn.resolveReady(env.Subs)
	case "nosub":
		conn.resolveNosub(env)
	case "changed":
		c.enqueueChanged(ctx, conn, env)
	}
}

func (d *ddpConn) signalConnected(err error) {
	d.waitersMu.Lock()

	if err != nil {
		d.connectErr = err
	}

	select {
	case <-d.connectedCh:
	default:
		close(d.connectedCh)
	}

	d.waitersMu.Unlock()
}

func (d *ddpConn) resolveMethod(env *ddpEnvelope) {
	d.waitersMu.Lock()
	ch, ok := d.methodWaiters[env.ID]
	delete(d.methodWaiters, env.ID)
	d.waitersMu.Unlock()

	if !ok {
		return
	}

	var res ddpMethodResult
	if env.Error != nil {
		res.err = fmt.Errorf("rocketchatclient: DDP error: %s", env.Error.String())
	} else {
		res.result = env.Result
	}

	ch <- res
}

func (d *ddpConn) resolveReady(subs []string) {
	d.waitersMu.Lock()

	for _, subID := range subs {
		if ch, ok := d.subWaiters[subID]; ok {
			delete(d.subWaiters, subID)

			ch <- nil
		}
	}

	d.waitersMu.Unlock()
}

func (d *ddpConn) resolveNosub(env *ddpEnvelope) {
	d.waitersMu.Lock()
	ch, ok := d.subWaiters[env.ID]
	delete(d.subWaiters, env.ID)
	d.waitersMu.Unlock()

	if !ok {
		return
	}

	msg := "subscription rejected"
	if env.Error != nil {
		msg = env.Error.String()
	}

	ch <- fmt.Errorf("rocketchatclient: DDP nosub (%s): %s", env.ID, msg)
}

func (c *Client) enqueueChanged(ctx context.Context, conn *ddpConn, env *ddpEnvelope) {
	if env.Fields == nil {
		return
	}

	ev := ddpEvent{
		kind:       ddpEventChanged,
		collection: env.Collection,
		fields:     env.Fields,
	}

	select {
	case c.eventCh <- ev:
	case <-conn.closed:
	case <-ctx.Done():
	}
}

// ErrAuthExpired indicates that the Rocket.Chat authentication token or
// credentials have expired or been revoked and cannot be refreshed.
var ErrAuthExpired = errors.New("rocketchatclient: authentication failed (session expired or revoked)")

// ErrRoutineReconnect indicates an expected server-initiated socket recycle
// (such as a clean Going Away or Service Restart WebSocket close) rather than
// an unexpected network or server failure.
var ErrRoutineReconnect = errors.New("rocketchatclient: routine connection recycle")

func isRoutineWSCloseError(err error) bool {
	closeErr, ok := errors.AsType[*websocket.CloseError](err)
	if !ok {
		return false
	}

	return closeErr.Code == websocket.CloseGoingAway || closeErr.Code == websocket.CloseServiceRestart
}

func (c *Client) handleSessionExpired(err error) {
	if !c.sessionExpired.CompareAndSwap(false, true) {
		return
	}

	c.logger.Errorf("Rocket.Chat session expired; stopping DDP loop (re-authentication required): %v", c.redactErr(err))
	c.connected.Store(false)
	c.cancel()

	if c.opts.onDisconnect != nil {
		c.opts.onDisconnect(err)
	}
}

func isTransientHandshakeClose(err error) bool {
	hsErr, ok := errors.AsType[*ddpHandshakeCloseError](err)
	if !ok {
		return false
	}

	closeErr, ok := errors.AsType[*websocket.CloseError](hsErr.err)
	if !ok {
		return false
	}

	switch closeErr.Code {
	case websocket.CloseGoingAway,
		websocket.CloseProtocolError,
		websocket.CloseServiceRestart,
		websocket.CloseTryAgainLater:
		return true
	default:
		return false
	}
}

func nextReconnectDelay(wasConnected bool, err error, backoff time.Duration, handshakeRetries int) (time.Duration, time.Duration, int) {
	if wasConnected {
		return initialReconnectDelay, time.Second, 0
	}

	if isTransientHandshakeClose(err) && handshakeRetries < maxFastHandshakeRetries {
		nextRetries := handshakeRetries + 1
		delay := time.Duration(nextRetries) * handshakeRetryStep
		nextBackoff := max(backoff, 2*time.Second)

		return delay, nextBackoff, nextRetries
	}

	nextBackoff := min(backoff*2, maxReconnectBackoff)

	return backoff, nextBackoff, handshakeRetries
}

func (c *Client) jitterReconnectDelay(base time.Duration) time.Duration {
	if c.reconnectJitterFn != nil {
		return c.reconnectJitterFn(base)
	}

	return addJitter(base)
}

func (c *Client) runLoop() {
	defer c.wg.Done()

	backoff := time.Second
	handshakeRetries := 0

	for c.ctx.Err() == nil {
		wasConnected, err := c.connectOnce(c.ctx)
		if c.ctx.Err() != nil {
			return
		}

		var delayBase time.Duration

		delayBase, backoff, handshakeRetries = nextReconnectDelay(wasConnected, err, backoff, handshakeRetries)
		wait := c.jitterReconnectDelay(delayBase)

		if isAuthError(err) { //nolint:nestif
			if c.isTokenLogin() || c.cred.TwoFactorCode != "" {
				c.handleSessionExpired(fmt.Errorf("%w: %w", ErrAuthExpired, err))

				return
			}

			authErr := c.reauthenticatePassword(c.ctx, "")
			if authErr != nil {
				c.logger.Warnf("re-authentication failed: %s", c.redactErr(authErr))

				if isTerminalReauthError(authErr) {
					c.handleSessionExpired(fmt.Errorf("%w: %w", ErrAuthExpired, authErr))

					return
				}
			}
		} else if err != nil {
			c.logger.Warnf("ddp session ended: %s; reconnecting in %s", c.redactErr(err), wait.Round(time.Millisecond))

			if wasConnected && c.opts.onDisconnect != nil {
				c.opts.onDisconnect(err)
			}
		}

		errSleep := sleepContext(c.ctx, wait)
		if errSleep != nil {
			return
		}
	}
}

func (c *Client) isTokenLogin() bool {
	c.authMu.RLock()
	tokenLogin := c.tokenLogin
	c.authMu.RUnlock()

	return tokenLogin
}

var authErrorSubstrings = []string{
	"expired",
	"invalid token",
	"not-authorized",
	"unauthorized",
	"logged out",
	"please login again",
	"please log in again",
	"deactivated",
	"401:",
	"403:",
}

func isAuthError(err error) bool {
	if err == nil || errors.Is(err, ErrRoutineReconnect) {
		return false
	}

	var apiErr *APIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden) {
		return true
	}

	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "x509:") || strings.Contains(msg, "certificate") || strings.Contains(msg, "tls:") {
		return false
	}

	for _, sub := range authErrorSubstrings {
		if strings.Contains(msg, sub) {
			return true
		}
	}

	return false
}

func isTerminalReauthError(err error) bool {
	if isAuthError(err) {
		return true
	}

	if err == nil {
		return false
	}

	msg := strings.ToLower(err.Error())

	return strings.Contains(msg, "unauthorized") ||
		strings.Contains(msg, "totp") ||
		strings.Contains(msg, "2fa")
}

func addJitter(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}

	n, err := rand.Int(rand.Reader, big.NewInt(int64(base/2)+1))
	if err != nil {
		return base
	}

	return base + time.Duration(n.Int64())
}

func originFromURL(rawURL string) string {
	if rawURL == "" {
		return ""
	}

	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}

	return u.Scheme + "://" + u.Host
}

func (c *Client) ddpDialer() websocket.Dialer {
	timeout := c.opts.timeout
	if timeout <= 0 {
		timeout = defaultDialTimeout
	}

	dialer := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: timeout,
		NetDialContext: (&net.Dialer{
			Timeout:   timeout,
			KeepAlive: ddpTCPKeepAlive,
		}).DialContext,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: c.cred.SkipTLSVerify || c.opts.skipTLSVerify, //nolint:gosec
			NextProtos:         []string{"http/1.1"},
		},
	}

	if c.httpClient != nil && c.httpClient.Jar != nil {
		dialer.Jar = c.httpClient.Jar
	}

	return dialer
}

func (c *Client) ddpHeaders() http.Header {
	headers := http.Header{}

	if origin := originFromURL(c.httpURL); origin != "" {
		headers.Set("Origin", origin)
	}

	if c.opts.userAgent != "" {
		headers.Set("User-Agent", c.opts.userAgent)
	}

	if len(headers) == 0 {
		return nil
	}

	return headers
}

func (c *Client) dialDDP(ctx context.Context) (*websocket.Conn, ddpDialMeta, error) {
	dialer := c.ddpDialer()
	headers := c.ddpHeaders()

	ws, resp, err := dialer.DialContext(ctx, c.wsURL, headers)

	var meta ddpDialMeta

	if resp != nil {
		meta.cfRay = resp.Header.Get("Cf-Ray")
		meta.serverHeader = resp.Header.Get("Server")

		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}

	if ws != nil && ws.RemoteAddr() != nil {
		meta.remoteAddr = ws.RemoteAddr().String()
	}

	if err != nil && resp != nil {
		if meta.cfRay != "" {
			err = fmt.Errorf("%w (status=%d cf-ray=%s)", err, resp.StatusCode, meta.cfRay)
		} else {
			err = fmt.Errorf("%w (status=%d)", err, resp.StatusCode)
		}
	}

	return ws, meta, err
}

func (c *Client) connectOnce(parentCtx context.Context) (bool, error) {
	ws, meta, err := c.dialDDP(parentCtx)
	if err != nil {
		return false, err
	}

	connCtx, connCancel := context.WithCancel(parentCtx)
	defer connCancel()

	conn := newDDPConn(ws)
	conn.meta = meta

	conn.wg.Add(2)

	go c.writeLoop(connCtx, conn)
	go c.readLoop(connCtx, conn)

	defer func() {
		c.clearActiveConn(conn)
		conn.close()
		connCancel()
		conn.wg.Wait()
	}()

	err = c.handshakeAndLogin(connCtx, conn)
	if err != nil {
		return false, err
	}

	wasReady := c.ready.Load()
	if !wasReady {
		err = c.hydrateState(connCtx)
		if err != nil {
			return false, err
		}

		c.startUserPrefetch(parentCtx)
	}

	endReconnectSync := c.prepareReconnectSync(connCtx, wasReady)
	defer endReconnectSync()

	err = c.subscribeCoreStreams(connCtx, conn)
	if err != nil {
		return false, err
	}

	c.setActiveConn(conn)
	c.subscribeInitialRooms(connCtx)

	c.resetSuspendWatchdog()

	if !c.finishSessionSync(connCtx, conn, wasReady, endReconnectSync) {
		_, err = c.waitConnectionClose(connCtx, conn)

		return false, err
	}

	return c.waitConnectionClose(connCtx, conn)
}

func (c *Client) finishSessionSync(connCtx context.Context, conn *ddpConn, wasReady bool, endReconnectSync func()) bool {
	prevSyncNS := c.lastSync.Load()
	prevDisconnect := c.lastDisconnect.Swap(0)

	var downtime time.Duration
	if prevDisconnect > 0 {
		downtime = time.Since(time.Unix(0, prevDisconnect))
	}

	if wasReady && prevSyncNS > 0 {
		c.syncAfterReconnect(connCtx, conn, time.Unix(0, prevSyncNS), downtime)
	}

	select {
	case <-conn.closed:
		if prevDisconnect > 0 {
			c.lastDisconnect.CompareAndSwap(0, prevDisconnect)
		}

		endReconnectSync()

		return false
	case <-connCtx.Done():
		if prevDisconnect > 0 {
			c.lastDisconnect.CompareAndSwap(0, prevDisconnect)
		}

		endReconnectSync()

		return false
	default:
	}

	c.lastSync.Store(time.Now().UnixNano())
	conn.synced.Store(true)
	c.connected.Store(true)
	endReconnectSync()

	if !c.emitReadyOrReconnect(connCtx, conn, wasReady, downtime) {
		c.connected.Store(false)
		conn.synced.Store(false)
		c.lastSync.Store(prevSyncNS)

		if prevDisconnect > 0 {
			c.lastDisconnect.CompareAndSwap(0, prevDisconnect)
		}

		return false
	}

	return true
}

func (c *Client) prepareReconnectSync(connCtx context.Context, wasReady bool) func() {
	if !wasReady {
		return func() {}
	}

	c.enqueueSyncMarker(connCtx, ddpEventSyncStart)

	var done atomic.Bool

	return func() {
		if done.CompareAndSwap(false, true) {
			c.enqueueSyncMarker(c.ctx, ddpEventSyncEnd)
		}
	}
}

func (c *Client) enqueueSyncMarker(ctx context.Context, kind ddpEventKind) {
	select {
	case c.eventCh <- ddpEvent{kind: kind}:
	case <-ctx.Done():
	}
}

func (c *Client) syncAfterReconnect(ctx context.Context, conn *ddpConn, prevSync time.Time, downtime time.Duration) {
	limit := time.Duration(c.reconnectMessageSyncLimit.Load())
	skipMsgSync := limit < 0 || (limit > 0 && downtime >= limit)

	if skipMsgSync || downtime >= memberCacheInvalidateAfter {
		c.cache.invalidateRoomMembers()
	}

	since := prevSync.Add(-reconnectSyncOverlap)

	syncCtx, cancel := context.WithTimeout(ctx, reconnectSyncTimeout)
	defer cancel()

	c.lastReconnectRoomsSync.Store(0)

	subsResp, subsErr := c.GetSubscriptions(syncCtx, &since)
	if subsErr == nil {
		c.applyReconnectSubscriptions(syncCtx, conn, subsResp)
	} else {
		c.logger.Warnf("reconnect subscriptions.get: %s", c.redactErr(subsErr))
	}

	roomsResp, roomsErr := c.GetRooms(syncCtx, &since)
	if roomsErr == nil {
		c.applyReconnectRooms(syncCtx, conn, roomsResp)
	} else {
		c.logger.Warnf("reconnect rooms.get: %s", c.redactErr(roomsErr))
	}

	if subsErr == nil && roomsErr == nil {
		c.lastReconnectRoomsSync.Store(time.Now().UnixNano())
	}

	if !skipMsgSync {
		c.syncOpenRoomsMessages(syncCtx, conn, since)
	}
}

func (c *Client) applyReconnectSubscriptions(ctx context.Context, conn *ddpConn, resp *SubscriptionsResponse) {
	meID := c.UserID()

	for i := range resp.Remove {
		sub := &resp.Remove[i]
		if sub.RoomID == "" {
			continue
		}

		c.cache.removeSubscription(sub.RoomID)
		_ = c.UnsubscribeRoom(ctx, sub.RoomID)

		c.enqueueEvent(ctx, conn, ddpEvent{
			kind: ddpEventMember,
			member: &MemberEvent{
				RoomID:    sub.RoomID,
				UserID:    meID,
				Action:    memberActionLeave,
				Timestamp: subscriptionTimestamp(sub),
			},
		})
	}

	for i := range resp.Update {
		sub := &resp.Update[i]
		if sub.RoomID == "" {
			continue
		}

		existed := c.cache.upsertSubscription(sub)
		if sub.Open {
			c.ensureRoomSubscribed(sub.RoomID)
		}

		if !existed {
			c.enqueueEvent(ctx, conn, ddpEvent{
				kind: ddpEventMember,
				member: &MemberEvent{
					RoomID:    sub.RoomID,
					UserID:    meID,
					Action:    memberActionJoin,
					Timestamp: subscriptionTimestamp(sub),
				},
			})
		}
	}
}

func (c *Client) applyReconnectRooms(ctx context.Context, conn *ddpConn, resp *RoomsResponse) {
	for i := range resp.Remove {
		if resp.Remove[i].ID != "" {
			c.cache.removeRoom(resp.Remove[i].ID)
			c.enqueueEvent(ctx, conn, ddpEvent{
				kind:   ddpEventRoomRemove,
				roomID: resp.Remove[i].ID,
			})
		}
	}

	for i := range resp.Update {
		room := &resp.Update[i]
		if room.ID == "" {
			continue
		}

		c.cache.upsertRoom(room)
		c.enqueueEvent(ctx, conn, ddpEvent{
			kind: ddpEventRoomChange,
			room: cloneRoom(room),
		})
	}

	c.seedUsersFromRooms(resp.Update)
}

func (c *Client) syncOpenRoomsMessages(ctx context.Context, conn *ddpConn, since time.Time) {
	subs := c.Subscriptions()
	count := 0

	for _, sub := range subs {
		if ctx.Err() != nil {
			return
		}

		if !sub.Open || sub.RoomID == "" {
			continue
		}

		syncResp, err := c.SyncMessages(ctx, sub.RoomID, since)
		if err != nil {
			if c.debugEnabled() {
				c.logger.Debugf("reconnect chat.syncMessages %s: %s", sub.RoomID, c.redactErr(err))
			}

			continue
		}

		sortMessagesChronological(syncResp.Result.Updated)

		for i := range syncResp.Result.Updated {
			m := syncResp.Result.Updated[i]
			c.enqueueEvent(ctx, conn, ddpEvent{
				kind:      ddpEventSyncedMsg,
				msg:       &m,
				syncSince: since,
			})
		}

		for i := range syncResp.Result.Deleted {
			del := &syncResp.Result.Deleted[i]
			if del.ID == "" {
				continue
			}

			c.enqueueEvent(ctx, conn, ddpEvent{
				kind:   ddpEventSyncedDelete,
				roomID: sub.RoomID,
				msgID:  del.ID,
			})
		}

		count++
		if count >= maxInitialRoomSubs {
			break
		}
	}
}

func (c *Client) enqueueEvent(ctx context.Context, conn *ddpConn, ev ddpEvent) {
	select {
	case c.eventCh <- ev:
	case <-conn.closed:
	case <-ctx.Done():
	}
}

func (c *Client) waitConnectionClose(ctx context.Context, conn *ddpConn) (bool, error) {
	select {
	case <-conn.closed:
		c.connected.Store(false)

		disconnectNS := time.Now().UnixNano()
		if aliveNS := c.lastSync.Load(); aliveNS > 0 && disconnectNS-aliveNS > int64(c.readTimeout()) {
			// Wall clock jumped past the read deadline (e.g. system sleep/suspend).
			disconnectNS = aliveNS
		}

		c.lastDisconnect.CompareAndSwap(0, disconnectNS)

		if conn.suspendClosed.Load() {
			return true, errors.New("system suspend/resume")
		}

		closeErr := conn.getCloseErr()
		if errors.Is(closeErr, errKeepalivePongTimeout) {
			return true, closeErr
		}

		if isRoutineWSCloseError(closeErr) {
			return true, fmt.Errorf("%w: %w", ErrRoutineReconnect, closeErr)
		}

		return true, errors.New("connection closed")
	case <-ctx.Done():
		c.connected.Store(false)

		return true, ctx.Err()
	}
}

func (c *Client) emitReadyOrReconnect(ctx context.Context, conn *ddpConn, wasReady bool, downtime time.Duration) bool {
	if c.ready.CompareAndSwap(false, true) {
		select {
		case c.eventCh <- ddpEvent{kind: ddpEventReady}:
			return true
		case <-conn.closed:
			c.ready.Store(false)

			return false
		case <-ctx.Done():
			c.ready.Store(false)

			return false
		}
	}

	if !wasReady {
		return true
	}

	select {
	case c.eventCh <- ddpEvent{kind: ddpEventReconnect, downtime: downtime}:
		return true
	case <-conn.closed:
		return false
	case <-ctx.Done():
		return false
	}
}

func (c *Client) handshakeAndLogin(ctx context.Context, conn *ddpConn) error {
	connectFrame := map[string]any{
		ddpFieldMsg: "connect",
		"version":   "1",
		"support":   []string{"1", "pre2", "pre1"},
	}

	err := conn.sendRaw(ctx, connectFrame)
	if err != nil {
		return err
	}

	timer := time.NewTimer(ddpHandshakeTimeout)
	defer timer.Stop()

	select {
	case <-conn.connectedCh:
		conn.waitersMu.Lock()
		connectErr := conn.connectErr
		conn.waitersMu.Unlock()

		if connectErr != nil {
			return connectErr
		}
	case <-conn.closed:
		closeErr := conn.getCloseErr()
		if closeErr != nil {
			return &ddpHandshakeCloseError{
				meta: conn.meta,
				err:  closeErr,
			}
		}

		return errors.New("rocketchatclient: websocket closed before DDP connected")
	case <-timer.C:
		return errors.New("rocketchatclient: DDP handshake timed out")
	case <-ctx.Done():
		return ctx.Err()
	}

	_, authToken := c.authCredentials()

	err = conn.callMethod(ctx, "login", map[string]string{"resume": authToken})
	if err != nil {
		return fmt.Errorf("rocketchatclient: DDP login failed: %w", err)
	}

	return nil
}

func (c *Client) subscribeCoreStreams(ctx context.Context, conn *ddpConn) error {
	userID, _ := c.authCredentials()

	subs := []struct {
		name   string
		params []any
	}{
		{name: streamRoomMessages, params: []any{myMessagesEvent, false}},
		{name: streamNotifyUser, params: []any{userID + "/rooms-changed", false}},
		{name: streamNotifyUser, params: []any{userID + "/subscriptions-changed", false}},
		{name: streamNotifyLogged, params: []any{"user-status", false}},
		{name: streamNotifyLogged, params: []any{"Users:NameChanged", false}},
	}

	for _, s := range subs {
		_, err := conn.subscribe(ctx, s.name, s.params...)
		if err != nil {
			return err
		}
	}

	return nil
}

func (c *Client) hydrateState(ctx context.Context) error {
	subsResp, err := c.GetSubscriptions(ctx, nil)
	if err != nil {
		return fmt.Errorf("rocketchatclient: subscriptions.get: %w", err)
	}

	roomsResp, err := c.GetRooms(ctx, nil)
	if err != nil {
		return fmt.Errorf("rocketchatclient: rooms.get: %w", err)
	}

	c.cache.hydrateRoomsAndSubs(roomsResp.Update, subsResp.Update)
	c.seedUsersFromRooms(roomsResp.Update)

	c.logger.Infof("found our server %s (user: %s)", c.httpURL, c.UserID())

	var joinedChannels, directMessages int

	for i := range roomsResp.Update {
		if roomsResp.Update[i].Type == RoomTypeDirect {
			directMessages++
		} else {
			joinedChannels++
		}
	}

	c.logger.Infof("found %d channels for user (%d channels, %d DMs/GMs)",
		joinedChannels+directMessages, joinedChannels, directMessages)

	return nil
}

func (c *Client) startUserPrefetch(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}

	c.userPrefetchOnce.Do(func() {
		c.wg.Add(1)

		go c.prefetchUsers(ctx)
	})
}

// UsersPartial reports whether the cached user list is only a subset of the
// server's user directory (for example when prefetching was capped or stopped
// early), along with the server's reported total user count if known.
func (c *Client) UsersPartial() (bool, int) {
	return c.usersPartial.Load(), int(c.usersTotal.Load())
}

//nolint:funlen
func (c *Client) prefetchUsers(ctx context.Context) {
	defer c.wg.Done()
	defer c.notifyUsersLoaded(ctx)

	if ctx.Err() != nil {
		return
	}

	// Probe with count=1 (without deprecated query/fields parameters that
	// modern Rocket.Chat servers reject with HTTP 400) under a short timeout
	// so oversized public servers bail within 5s instead of hanging for 30s,
	// while still allowing one retry on quick transient 5xx/429 responses.
	probeCtx, probeCancel := context.WithTimeout(ctx, userProbeTimeout)
	firstResp, err := c.listUsersWithMaxAttempts(probeCtx, 0, 1, 2)

	probeCancel()

	if err != nil {
		c.usersPartial.Store(true)

		if ctx.Err() == nil {
			c.logger.Warnf("users.list stopped after 0 user(s) (%s); continuing with lazy user lookups", c.redactErr(err))
		}

		return
	}

	if firstResp.Total > 0 {
		c.usersTotal.Store(int64(firstResp.Total))
	}

	c.cache.upsertActiveUsers(firstResp.Users)

	loaded := len(firstResp.Users)

	if firstResp.Total > maxUserPrefetch {
		c.usersPartial.Store(true)
		c.logger.Infof("skipping full users.list prefetch (server has %d users > %d limit); using room members and lazy lookups",
			firstResp.Total, maxUserPrefetch)

		return
	}

	if loaded == 0 || (firstResp.Total > 0 && loaded >= firstResp.Total) {
		c.logger.Infof("found %d users", loaded)

		return
	}

	if firstResp.Total > 0 {
		loaded, err = c.prefetchUsersConcurrent(ctx, loaded, userListPageLimit, firstResp.Total)
	} else {
		loaded, err = c.prefetchUsersSequential(ctx, loaded)
	}

	if err != nil {
		c.usersPartial.Store(true)

		if ctx.Err() == nil {
			c.logger.Warnf("users.list stopped after %d user(s) (%s); continuing with lazy user lookups", loaded, c.redactErr(err))
		}

		return
	}

	c.logger.Infof("found %d users", loaded)
}

func (c *Client) prefetchUsersConcurrent(ctx context.Context, startOffset, pageSize, total int) (int, error) {
	offsets := make([]int, 0, (total-startOffset+pageSize-1)/pageSize)
	for offset := startOffset; offset < total; offset += pageSize {
		offsets = append(offsets, offset)
	}

	fetchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan int, len(offsets))
	for _, off := range offsets {
		jobs <- off
	}

	close(jobs)

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		loaded   = startOffset
		firstErr error
	)

	workers := min(userPrefetchWorkers, len(offsets))
	for range workers {
		wg.Go(func() {
			for offset := range jobs {
				if fetchCtx.Err() != nil {
					return
				}

				pageCtx, pageCancel := context.WithTimeout(fetchCtx, userPageTimeout)
				resp, err := c.listUsers(pageCtx, offset, pageSize)

				pageCancel()

				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err

						cancel()
					}
					mu.Unlock()

					return
				}

				c.cache.upsertActiveUsers(resp.Users)

				mu.Lock()
				loaded += len(resp.Users)
				mu.Unlock()
			}
		})
	}

	wg.Wait()

	return loaded, firstErr
}

func (c *Client) prefetchUsersSequential(ctx context.Context, loaded int) (int, error) {
	for loaded < maxUserPrefetch {
		if ctx.Err() != nil {
			return loaded, ctx.Err()
		}

		pageCtx, cancel := context.WithTimeout(ctx, userPageTimeout)
		usersResp, err := c.listUsers(pageCtx, loaded, userListPageLimit)

		cancel()

		if err != nil {
			return loaded, err
		}

		c.cache.upsertActiveUsers(usersResp.Users)
		loaded += len(usersResp.Users)

		if len(usersResp.Users) == 0 || len(usersResp.Users) < userListPageLimit {
			return loaded, nil
		}
	}

	c.usersPartial.Store(true)
	c.logger.Infof("skipping remaining users.list prefetch after %d users (limit reached); using room members and lazy lookups", loaded)

	return loaded, nil
}

func (c *Client) notifyUsersLoaded(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}

	select {
	case c.eventCh <- ddpEvent{kind: ddpEventUsersLoaded}:
	case <-ctx.Done():
	}
}

func (c *Client) seedUsersFromRooms(rooms []Room) {
	for i := range rooms {
		r := &rooms[i]
		if len(r.UIDs) == 0 || len(r.UIDs) != len(r.Usernames) {
			continue
		}

		for idx, uid := range r.UIDs {
			uname := r.Usernames[idx]
			if uid == "" || uname == "" {
				continue
			}

			if _, ok := c.cache.user(uid); !ok {
				c.cache.upsertUser(&User{
					ID:       uid,
					Username: uname,
					Active:   true,
				})
			}
		}
	}
}

func (c *Client) eventLoop(ctx context.Context) {
	defer c.wg.Done()

	consumerReady := false
	syncBuffering := false

	var deferred []ddpEvent

	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-c.eventCh:
			c.handleLoopEvent(ctx, &ev, &consumerReady, &syncBuffering, &deferred)
		}
	}
}

func (c *Client) handleLoopEvent(ctx context.Context, ev *ddpEvent, consumerReady, syncBuffering *bool, deferred *[]ddpEvent) {
	switch ev.kind {
	case ddpEventSyncStart:
		*syncBuffering = true

		return
	case ddpEventSyncEnd:
		*syncBuffering = false

		c.flushDeferredDDP(ctx, *consumerReady, deferred)

		return
	case ddpEventChanged:
		if *syncBuffering {
			if len(*deferred) >= eventQueueSize {
				c.flushDeferredDDP(ctx, *consumerReady, deferred)
			}

			*deferred = append(*deferred, *ev)

			return
		}
	}

	c.dispatchEvent(ctx, ev, consumerReady)
}

func (c *Client) flushDeferredDDP(ctx context.Context, emit bool, deferred *[]ddpEvent) {
	for i := range *deferred {
		d := &(*deferred)[i]
		c.processDDPChanged(ctx, d.collection, d.fields, emit)
	}

	clear(*deferred)
	*deferred = nil
}

func (c *Client) dispatchEvent(ctx context.Context, ev *ddpEvent, consumerReady *bool) {
	switch ev.kind {
	case ddpEventReady:
		*consumerReady = true

		if c.handler != nil {
			c.handler.Ready()
		}

		return
	case ddpEventChanged:
		c.processDDPChanged(ctx, ev.collection, ev.fields, *consumerReady)

		return
	case ddpEventUsersLoaded:
		if ulh, ok := c.handler.(UsersLoadedHandler); ok && c.handler != nil {
			ulh.OnUsersLoaded()
		}

		return
	}

	if !*consumerReady {
		return
	}

	c.dispatchLiveEvent(ctx, ev)
}

func (c *Client) dispatchLiveEvent(ctx context.Context, ev *ddpEvent) {
	switch ev.kind {
	case ddpEventReconnect:
		if rh, ok := c.handler.(ReconnectHandler); ok && c.handler != nil {
			rh.OnReconnect(ev.downtime)
		}
	case ddpEventSyncedMsg:
		if ev.msg != nil {
			c.processSyncedMessage(ctx, ev.msg, ev.syncSince)
		}
	case ddpEventSyncedDelete:
		c.processDeletedMessage(ev.roomID, ev.msgID)
	case ddpEventRoomChange:
		if c.handler != nil && ev.room != nil {
			c.handler.OnRoomChange(ev.room)
		}
	case ddpEventRoomRemove:
		c.emitRoomRemove(ev.roomID)
	case ddpEventMember:
		if ev.member != nil {
			c.emitMember(ev.member)
		}
	}
}

func (c *Client) emitUserUpdate(u *User) {
	if c.handler == nil || u == nil {
		return
	}

	if uuh, ok := c.handler.(UserUpdateHandler); ok {
		uuh.OnUserUpdate(u)
	}
}

func (c *Client) emitPin(ctx context.Context, msg *Message) {
	if c.handler == nil || msg == nil {
		return
	}

	ph, ok := c.handler.(PinHandler)
	if !ok {
		return
	}

	c.prefetchThreadParent(ctx, msg.ThreadID)
	ph.OnPin(msg)
}

func (c *Client) emitRoomRemove(roomID string) {
	if c.handler == nil || roomID == "" {
		return
	}

	if rrh, ok := c.handler.(RoomRemoveHandler); ok {
		rrh.OnRoomRemove(roomID)
	}
}

func (c *Client) emitMember(ev *MemberEvent) {
	if ev == nil {
		return
	}

	switch ev.Action {
	case memberActionJoin:
		if ev.UserID != "" {
			c.cache.seedUserRef(UserRef{ID: ev.UserID, Username: ev.Username})
			c.cache.addRoomMember(ev.RoomID, ev.UserID)
		}
	case memberActionLeave:
		c.cache.removeRoomMember(ev.RoomID, ev.UserID)
	}

	if c.handler == nil {
		return
	}

	if mh, ok := c.handler.(MemberHandler); ok {
		mh.OnMember(ev)
	}
}

func (c *Client) processDDPChanged(ctx context.Context, collection string, fields *ddpFields, emit bool) {
	if fields == nil || len(fields.Args) == 0 {
		return
	}

	switch collection {
	case streamNotifyUser:
		c.handleNotifyUser(fields, emit)
	case streamNotifyLogged:
		c.handleNotifyLogged(fields, emit)
	case streamNotifyRoom:
		c.handleNotifyRoom(fields, emit)
	case streamRoomMessages:
		c.handleStreamRoomMessage(ctx, fields, emit)
	}
}

func (c *Client) setActiveConn(conn *ddpConn) {
	c.connMu.Lock()
	if conn != nil {
		c.resetSuspendWatchdog()
	}

	c.activeConn = conn
	clear(c.roomDeleteSubs)
	clear(c.roomTypingSubs)
	clear(c.roomSubInFlight)
	c.connMu.Unlock()
}

func (c *Client) clearActiveConn(conn *ddpConn) {
	c.connMu.Lock()
	if c.activeConn == conn {
		c.activeConn = nil
		clear(c.roomDeleteSubs)
		clear(c.roomTypingSubs)
		clear(c.roomSubInFlight)
	}

	c.connMu.Unlock()
}

func (c *Client) subscribeInitialRooms(ctx context.Context) {
	const initialSubWorkers = 8

	subs := c.Subscriptions()
	roomIDs := make([]string, 0, min(len(subs), maxInitialRoomSubs))

	for _, sub := range subs {
		if !sub.Open || sub.RoomID == "" {
			continue
		}

		roomIDs = append(roomIDs, sub.RoomID)
		if len(roomIDs) >= maxInitialRoomSubs {
			break
		}
	}

	if len(roomIDs) == 0 {
		return
	}

	jobs := make(chan string, len(roomIDs))
	for _, id := range roomIDs {
		jobs <- id
	}

	close(jobs)

	var wg sync.WaitGroup

	workers := min(initialSubWorkers, len(roomIDs))
	for range workers {
		wg.Go(func() {
			for roomID := range jobs {
				if ctx.Err() != nil {
					return
				}

				err := c.SubscribeRoom(ctx, roomID)
				if err != nil && c.debugEnabled() {
					c.logger.Debugf("subscribe deleteMessage for room %s: %s", roomID, c.redactErr(err))
				}
			}
		})
	}

	wg.Wait()
}

// SubscribeRoom subscribes to per-room notifications (such as deleteMessage) for roomID.
func (c *Client) SubscribeRoom(ctx context.Context, roomID string) error {
	if roomID == "" {
		return nil
	}

	conn, ok := c.beginRoomSubscribe(roomID)
	if !ok {
		return nil
	}

	defer c.endRoomSubscribe(conn, roomID)

	subID, err := conn.subscribe(ctx, streamNotifyRoom, roomID+"/deleteMessage", false)
	if err != nil {
		return err
	}

	if !c.storeRoomDeleteSub(ctx, conn, roomID, subID) {
		return nil
	}

	c.subscribeRoomTyping(ctx, conn, roomID)

	return nil
}

func (c *Client) beginRoomSubscribe(roomID string) (*ddpConn, bool) {
	c.connMu.Lock()
	defer c.connMu.Unlock()

	conn := c.activeConn
	_, exists := c.roomDeleteSubs[roomID]
	_, inFlight := c.roomSubInFlight[roomID]

	if conn == nil || exists || inFlight {
		return nil, false
	}

	c.roomSubInFlight[roomID] = struct{}{}

	return conn, true
}

func (c *Client) endRoomSubscribe(conn *ddpConn, roomID string) {
	c.connMu.Lock()
	if c.activeConn == conn {
		delete(c.roomSubInFlight, roomID)
	}
	c.connMu.Unlock()
}

func (c *Client) storeRoomDeleteSub(ctx context.Context, conn *ddpConn, roomID, subID string) bool {
	c.connMu.Lock()
	if c.activeConn != conn {
		c.connMu.Unlock()

		return false
	}

	if _, dup := c.roomDeleteSubs[roomID]; dup {
		c.connMu.Unlock()

		_ = conn.unsubscribe(ctx, subID)

		return false
	}

	c.roomDeleteSubs[roomID] = subID
	c.connMu.Unlock()

	return true
}

func (c *Client) subscribeRoomTyping(ctx context.Context, conn *ddpConn, roomID string) {
	typingSubID, typingErr := conn.subscribe(ctx, streamNotifyRoom, roomID+"/typing", false)
	if typingErr != nil || typingSubID == "" {
		return
	}

	c.connMu.Lock()
	if c.activeConn == conn {
		if _, dup := c.roomTypingSubs[roomID]; !dup {
			c.roomTypingSubs[roomID] = typingSubID
			typingSubID = ""
		}
	}
	c.connMu.Unlock()

	if typingSubID != "" {
		_ = conn.unsubscribe(ctx, typingSubID)
	}
}

// UnsubscribeRoom removes the per-room deleteMessage and typing subscriptions for roomID.
func (c *Client) UnsubscribeRoom(ctx context.Context, roomID string) error {
	if roomID == "" {
		return nil
	}

	c.connMu.Lock()
	conn := c.activeConn
	subID, exists := c.roomDeleteSubs[roomID]
	delete(c.roomDeleteSubs, roomID)
	typingSubID, typingExists := c.roomTypingSubs[roomID]
	delete(c.roomTypingSubs, roomID)
	c.connMu.Unlock()

	if conn == nil {
		return nil
	}

	var firstErr error

	if exists && subID != "" {
		firstErr = conn.unsubscribe(ctx, subID)
	}

	if typingExists && typingSubID != "" {
		err := conn.unsubscribe(ctx, typingSubID)
		if firstErr == nil {
			firstErr = err
		}
	}

	return firstErr
}

// SendTyping publishes a transient typing notification for the logged-in user in roomID.
func (c *Client) SendTyping(ctx context.Context, roomID string) error {
	if roomID == "" {
		return nil
	}

	me := c.Me()
	if me == nil || me.Username == "" {
		return nil
	}

	c.connMu.Lock()
	conn := c.activeConn
	c.connMu.Unlock()

	if conn == nil {
		return nil
	}

	return conn.callMethod(ctx, streamNotifyRoom, roomID+"/typing", me.Username, true)
}

func (c *Client) ensureRoomSubscribed(roomID string) {
	if roomID == "" || c.ctx.Err() != nil {
		return
	}

	c.connMu.Lock()
	conn := c.activeConn
	_, exists := c.roomDeleteSubs[roomID]
	_, inFlight := c.roomSubInFlight[roomID]
	c.connMu.Unlock()

	if conn == nil || exists || inFlight {
		return
	}

	// Subscribe asynchronously so eventLoop never blocks waiting on readLoop for "ready".
	c.wg.Go(func() {
		_ = c.SubscribeRoom(c.ctx, roomID)
	})
}

func (c *Client) handleNotifyUser(fields *ddpFields, emit bool) {
	if len(fields.Args) < 2 {
		return
	}

	var action string

	err := json.Unmarshal(fields.Args[0], &action)
	if err != nil {
		return
	}

	switch {
	case strings.HasSuffix(fields.EventName, "/rooms-changed"):
		c.handleRoomsChanged(action, fields.Args[1], emit)
	case strings.HasSuffix(fields.EventName, "/subscriptions-changed"):
		c.handleSubscriptionsChanged(action, fields.Args[1], emit)
	}
}

func (c *Client) handleRoomsChanged(action string, raw json.RawMessage, emit bool) {
	var room Room

	err := json.Unmarshal(raw, &room)
	if err != nil || room.ID == "" {
		return
	}

	if action == actionRemoved {
		c.cache.removeRoom(room.ID)

		if emit {
			c.emitRoomRemove(room.ID)
		}

		return
	}

	c.cache.upsertRoom(&room)

	if emit && c.handler != nil {
		c.handler.OnRoomChange(&room)
	}
}

func subscriptionTimestamp(sub *Subscription) time.Time {
	if sub == nil {
		return time.Time{}
	}

	if !sub.UpdatedAt.Time.IsZero() {
		return sub.UpdatedAt.Time
	}

	return sub.Timestamp.Time
}

func (c *Client) handleSubscriptionsChanged(action string, raw json.RawMessage, emit bool) {
	var sub Subscription

	err := json.Unmarshal(raw, &sub)
	if err != nil || sub.RoomID == "" {
		return
	}

	if action == actionRemoved {
		c.cache.removeSubscription(sub.RoomID)
		_ = c.UnsubscribeRoom(c.ctx, sub.RoomID)

		if emit {
			c.emitMember(&MemberEvent{
				RoomID:    sub.RoomID,
				UserID:    c.UserID(),
				Action:    memberActionLeave,
				Timestamp: subscriptionTimestamp(&sub),
			})
		}

		return
	}

	existed := c.cache.upsertSubscription(&sub)
	if sub.Open {
		c.ensureRoomSubscribed(sub.RoomID)
	}

	if emit && !existed {
		c.emitMember(&MemberEvent{
			RoomID:    sub.RoomID,
			UserID:    c.UserID(),
			Action:    memberActionJoin,
			Timestamp: subscriptionTimestamp(&sub),
		})
	}
}

func (c *Client) handleNotifyRoom(fields *ddpFields, emit bool) {
	if roomID, ok := strings.CutSuffix(fields.EventName, "/typing"); ok {
		c.handleRoomTyping(roomID, fields.Args, emit)

		return
	}

	if !strings.HasSuffix(fields.EventName, "/deleteMessage") {
		return
	}

	roomID := strings.TrimSuffix(fields.EventName, "/deleteMessage")
	if roomID == "" {
		return
	}

	var deleted struct {
		ID string `json:"_id"`
	}

	err := json.Unmarshal(fields.Args[0], &deleted)
	if err != nil || deleted.ID == "" {
		return
	}

	if !emit {
		c.cache.forgetMessage(deleted.ID)

		return
	}

	c.processDeletedMessage(roomID, deleted.ID)
}

func (c *Client) handleRoomTyping(roomID string, args []json.RawMessage, emit bool) {
	if !emit || roomID == "" || len(args) < 2 {
		return
	}

	var (
		username string
		typing   bool
	)

	err := json.Unmarshal(args[0], &username)
	if err != nil || username == "" {
		return
	}

	err = json.Unmarshal(args[1], &typing)
	if err != nil || !typing {
		return
	}

	c.cache.recordUserActivityByUsername(username, time.Now().UnixMilli())

	if c.handler == nil {
		return
	}

	th, ok := c.handler.(TypingHandler)
	if !ok {
		return
	}

	th.OnTyping(roomID, username)
}

func (c *Client) processDeletedMessage(roomID, msgID string) {
	if roomID == "" || msgID == "" {
		return
	}

	c.cache.forgetMessage(msgID)

	if c.cache.consumeSent("del:" + msgID) {
		return
	}

	if c.handler != nil {
		c.handler.OnDelete(roomID, msgID)
	}
}

func (c *Client) handleNotifyLogged(fields *ddpFields, emit bool) {
	switch fields.EventName {
	case "user-status":
		c.handleUserStatusEvent(fields.Args[0], emit)
	case "Users:NameChanged":
		c.handleUserNameChangedEvent(fields.Args[0], emit)
	}
}

func (c *Client) handleUserStatusEvent(raw json.RawMessage, emit bool) {
	var tuple []json.RawMessage

	err := json.Unmarshal(raw, &tuple)
	if err != nil || len(tuple) < 3 {
		return
	}

	var (
		userID     string
		username   string
		statusCode int
		statusText string
	)

	err = json.Unmarshal(tuple[0], &userID)
	if err != nil || userID == "" {
		return
	}

	_ = json.Unmarshal(tuple[1], &username)

	err = json.Unmarshal(tuple[2], &statusCode)
	if err != nil {
		return
	}

	hasStatusText := len(tuple) >= 4
	if hasStatusText {
		_ = json.Unmarshal(tuple[3], &statusText)
	}

	status := mapStatusCode(statusCode)
	changed, updatedUser := c.cache.updateUserPresence(userID, username, status, statusText, hasStatusText)
	c.syncMeStatus(userID, status, statusText, hasStatusText)

	if updatedUser != nil {
		c.syncMeProfile(updatedUser)
	}

	if !emit {
		return
	}

	if changed && c.handler != nil {
		c.handler.OnPresence(userID, status)
	}

	if updatedUser != nil {
		c.emitUserUpdate(updatedUser)
	}
}

func (c *Client) handleUserNameChangedEvent(raw json.RawMessage, emit bool) {
	var u struct {
		ID       string `json:"_id"`
		Name     string `json:"name"`
		Username string `json:"username"`
	}

	err := json.Unmarshal(raw, &u)
	if err != nil || u.ID == "" {
		return
	}

	updatedUser, changed := c.cache.updateUserName(u.ID, u.Name, u.Username)
	if !changed {
		return
	}

	c.syncMeProfile(updatedUser)

	if emit {
		c.emitUserUpdate(updatedUser)
	}
}

type streamRoomMessageMeta struct {
	RoomParticipant *bool `json:"roomParticipant"`
}

func (c *Client) isSubscribedStreamMessage(fields *ddpFields, roomID string) bool {
	if fields == nil || fields.EventName != myMessagesEvent {
		return true
	}

	if len(fields.Args) >= 2 && len(fields.Args[1]) > 0 {
		var meta streamRoomMessageMeta

		err := json.Unmarshal(fields.Args[1], &meta)
		if err == nil && meta.RoomParticipant != nil {
			return *meta.RoomParticipant
		}
	}

	return c.cache.hasSubscription(roomID)
}

func (c *Client) handleStreamRoomMessage(ctx context.Context, fields *ddpFields, emit bool) {
	if !emit || c.handler == nil {
		return
	}

	var msg Message

	err := json.Unmarshal(fields.Args[0], &msg)
	if err != nil || msg.ID == "" || msg.RoomID == "" {
		return
	}

	// Rocket.Chat broadcasts all readable public channels on __my_messages__
	// (tagging unjoined rooms with roomParticipant: false in args[1]); drop
	// events for rooms we are not subscribed to before subscribing per-room
	// streams or forwarding to the handler.
	if !c.isSubscribedStreamMessage(fields, msg.RoomID) {
		return
	}

	c.ensureRoomSubscribed(msg.RoomID)
	c.lastSync.Store(time.Now().UnixNano())
	c.processIncomingMessage(ctx, &msg)
}

func (c *Client) processSyncedMessage(ctx context.Context, msg *Message, since time.Time) {
	if c.handler == nil || msg == nil || msg.ID == "" {
		return
	}

	if since.IsZero() || msg.Timestamp.Time.IsZero() {
		c.processIncomingMessage(ctx, msg)

		return
	}

	isOld := msg.Timestamp.Time.Before(since)
	if msg.Type != "" && msg.Type != "me" {
		if !isOld {
			c.handleSystemMessage(ctx, msg)
		}

		return
	}

	c.seedMessageUsers(msg)
	c.recordMessageActivity(msg)

	prevMeta, seen := c.cache.recordSeenMessage(msg)
	c.cache.cacheMessage(msg)

	if seen {
		c.handleSeenMessageUpdate(ctx, msg, prevMeta)

		return
	}

	c.deliverSyncedUnseenMessage(ctx, msg, since, isOld)
}

func (c *Client) deliverSyncedUnseenMessage(ctx context.Context, msg *Message, since time.Time, isOld bool) {
	c.cache.seedReactions(msg.ID, msg.Reactions)

	if !isOld {
		if !c.cache.consumeSent("send:" + msg.ID) {
			c.prefetchThreadParent(ctx, msg.ThreadID)
			c.handler.OnMessage(msg)
		}

		if msg.Pinned && msg.PinnedAt != nil && !msg.PinnedAt.Time.IsZero() && !msg.PinnedAt.Time.Before(since) {
			c.emitPin(ctx, msg)
		}

		return
	}

	editedSince := msg.EditedAt != nil && !msg.EditedAt.Time.IsZero() && !msg.EditedAt.Time.Before(since)
	pinnedSince := msg.PinnedAt != nil && !msg.PinnedAt.Time.IsZero() && !msg.PinnedAt.Time.Before(since)

	if editedSince && !c.cache.consumeSent("edit:"+msg.ID+"\x00"+msg.Text) {
		c.prefetchThreadParent(ctx, msg.ThreadID)
		c.handler.OnEdit(msg)
	}

	if pinnedSince {
		c.emitPin(ctx, msg)
	}
}

func (c *Client) processIncomingMessage(ctx context.Context, msg *Message) {
	if c.handler == nil || msg == nil || msg.ID == "" {
		return
	}

	if msg.Type != "" && msg.Type != "me" {
		c.handleSystemMessage(ctx, msg)

		return
	}

	c.seedMessageUsers(msg)
	c.recordMessageActivity(msg)

	prevMeta, seen := c.cache.recordSeenMessage(msg)
	c.cache.cacheMessage(msg)

	if !seen {
		isEdit := msg.EditedAt != nil && !msg.EditedAt.Time.IsZero()
		c.handleUnseenStreamMessage(ctx, msg, isEdit)

		return
	}

	c.handleSeenMessageUpdate(ctx, msg, prevMeta)
}

func (c *Client) handleSeenMessageUpdate(ctx context.Context, msg *Message, prevMeta seenMessageMeta) {
	c.emitReactionEvents(c.cache.diffReactions(msg.RoomID, msg.ID, msg.Reactions))

	pinChanged := msg.Pinned != prevMeta.pinned

	isEdit := msg.EditedAt != nil && !msg.EditedAt.Time.IsZero()

	var editTS int64
	if isEdit {
		editTS = msg.EditedAt.Time.UnixNano()
	}

	editChanged := isEdit && (editTS != prevMeta.editedAt || msg.Text != prevMeta.text)

	if editChanged && !c.cache.consumeSent("edit:"+msg.ID+"\x00"+msg.Text) {
		c.prefetchThreadParent(ctx, msg.ThreadID)
		c.handler.OnEdit(msg)
	}

	if pinChanged {
		c.emitPin(ctx, msg)
	}
}

func (c *Client) recordMessageActivity(msg *Message) {
	msgTS := msg.Timestamp.Time.UnixMilli()
	if msg.Timestamp.Time.IsZero() {
		msgTS = time.Now().UnixMilli()
	}

	c.cache.recordRoomLastMessage(msg.RoomID, msg.Timestamp.Time)
	c.cache.recordUserActivity(msg.User.ID, msgTS)

	if msg.EditedAt != nil && !msg.EditedAt.Time.IsZero() && msg.EditedBy != nil && msg.EditedBy.ID != "" {
		c.cache.recordUserActivity(msg.EditedBy.ID, msg.EditedAt.Time.UnixMilli())
	}

	if msg.PinnedAt != nil && !msg.PinnedAt.Time.IsZero() && msg.PinnedBy != nil && msg.PinnedBy.ID != "" {
		c.cache.recordUserActivity(msg.PinnedBy.ID, msg.PinnedAt.Time.UnixMilli())
	}
}

func (c *Client) emitReactionEvents(events []ReactionEvent) {
	if len(events) == 0 {
		return
	}

	nowMS := time.Now().UnixMilli()

	for i := range events {
		if events[i].UserID != "" {
			c.cache.recordUserActivity(events[i].UserID, nowMS)
		} else if events[i].Username != "" {
			c.cache.recordUserActivityByUsername(events[i].Username, nowMS)
		}

		c.handler.OnReaction(&events[i])
	}
}

func (c *Client) handleSystemMessage(ctx context.Context, msg *Message) {
	switch msg.Type {
	case "uj":
		if msg.User.ID == c.UserID() {
			c.cache.seedUserRef(msg.User)
			c.cache.addRoomMember(msg.RoomID, msg.User.ID)
			c.ensureRoomSubscribed(msg.RoomID)

			return
		}

		c.emitMember(&MemberEvent{
			RoomID:    msg.RoomID,
			UserID:    msg.User.ID,
			Username:  msg.User.Username,
			Action:    memberActionJoin,
			Timestamp: msg.Timestamp.Time,
		})
	case "ul":
		if msg.User.ID == c.UserID() {
			c.cache.removeRoomMember(msg.RoomID, msg.User.ID)

			return
		}

		c.emitMember(&MemberEvent{
			RoomID:    msg.RoomID,
			UserID:    msg.User.ID,
			Username:  msg.User.Username,
			Action:    memberActionLeave,
			Timestamp: msg.Timestamp.Time,
		})
	case "au":
		c.emitTargetedMember(ctx, msg, memberActionJoin)
	case "ru":
		c.emitTargetedMember(ctx, msg, memberActionLeave)
	case "room_changed_topic":
		if room, ok := c.cache.updateRoomTopic(msg.RoomID, msg.Text); ok && c.handler != nil {
			c.handler.OnRoomChange(room)
		}
	case "r":
		if room, ok := c.cache.updateRoomName(msg.RoomID, msg.Text); ok && c.handler != nil {
			c.handler.OnRoomChange(room)
		}
	case "message_pinned":
		// Pin/unpin transitions are emitted from the updated target message's
		// pinned/pinnedAt/pinnedBy fields so both pin and unpin work even when
		// server settings hide message_pinned system notices and without duplicates.
	}
}

func (c *Client) emitTargetedMember(ctx context.Context, msg *Message, action string) {
	username := strings.TrimSpace(msg.Text)
	if username == "" {
		return
	}

	targetID := ""

	if u, ok := c.cache.userByUsername(username); ok {
		targetID = u.ID
	} else {
		lookupCtx, cancel := context.WithTimeout(ctx, parentFetchTimeout)
		u, err := c.GetUserInfo(lookupCtx, "", username)

		cancel()

		if err == nil && u != nil {
			targetID = u.ID
		}
	}

	c.emitMember(&MemberEvent{
		RoomID:    msg.RoomID,
		UserID:    targetID,
		Username:  username,
		Sender:    msg.User.ID,
		Action:    action,
		Timestamp: msg.Timestamp.Time,
	})
}

func hasAnyReaction(reactions map[string]ReactionSet) bool {
	for _, set := range reactions {
		if len(set.Usernames) > 0 {
			return true
		}
	}

	return false
}

func isStaleUnseenMessageUpdate(msg *Message) bool {
	if msg.ThreadCount > 0 || msg.Pinned || hasAnyReaction(msg.Reactions) {
		return true
	}

	return !msg.Timestamp.Time.IsZero() &&
		!msg.UpdatedAt.Time.IsZero() &&
		msg.UpdatedAt.Time.Sub(msg.Timestamp.Time) > unseenUpdateSkew
}

func isStaleUnseenEdit(msg *Message) bool {
	return msg.EditedAt != nil &&
		!msg.EditedAt.Time.IsZero() &&
		!msg.UpdatedAt.Time.IsZero() &&
		msg.UpdatedAt.Time.Sub(msg.EditedAt.Time) > unseenUpdateSkew
}

func isFreshUnseenPinChange(msg *Message) bool {
	if msg.PinnedAt == nil || msg.PinnedAt.Time.IsZero() || msg.UpdatedAt.Time.IsZero() {
		return false
	}

	delta := msg.UpdatedAt.Time.Sub(msg.PinnedAt.Time)

	return delta >= -unseenUpdateSkew && delta <= unseenUpdateSkew
}

func (c *Client) handleUnseenStreamMessage(ctx context.Context, msg *Message, isEdit bool) {
	c.cache.seedReactions(msg.ID, msg.Reactions)

	freshPin := isFreshUnseenPinChange(msg)

	if !isEdit {
		if freshPin {
			c.cache.consumeSent("send:" + msg.ID)
			c.emitPin(ctx, msg)

			return
		}

		if c.cache.consumeSent("send:" + msg.ID) {
			return
		}

		if isStaleUnseenMessageUpdate(msg) {
			return
		}

		c.prefetchThreadParent(ctx, msg.ThreadID)
		c.handler.OnMessage(msg)

		return
	}

	if !isStaleUnseenEdit(msg) && !c.cache.consumeSent("edit:"+msg.ID+"\x00"+msg.Text) {
		c.prefetchThreadParent(ctx, msg.ThreadID)
		c.handler.OnEdit(msg)
	}

	if freshPin {
		c.emitPin(ctx, msg)
	}
}

func (c *Client) prefetchThreadParent(ctx context.Context, threadID string) {
	if threadID == "" {
		return
	}

	if _, ok := c.cache.cachedMessage(threadID); ok {
		return
	}

	fetchCtx, cancel := context.WithTimeout(ctx, parentFetchTimeout)
	defer cancel()

	_, err := c.GetMessage(fetchCtx, threadID)
	if err != nil && c.debugEnabled() {
		c.logger.Debugf("prefetch thread parent %s: %s", threadID, c.redactErr(err))
	}
}

func mapStatusCode(code int) string {
	switch code {
	case 1:
		return StatusOnline
	case 2:
		return StatusAway
	case 3:
		return StatusBusy
	default:
		return StatusOffline
	}
}
