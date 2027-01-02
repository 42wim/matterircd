package msteamsclient

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	stdhtml "html"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jpillora/backoff"
)

const (
	trouterMinHeartbeatInterval    = 15 * time.Second
	trouterMaxHeartbeatInterval    = 30 * time.Second
	trouterKeepaliveInterval       = 45 * time.Second
	trouterStableDuration          = 30 * time.Second
	trouterInitialReconnectDelay   = 250 * time.Millisecond
	trouterMinBackoff              = time.Second
	trouterMaxBackoff              = 30 * time.Second
	trouterDialTimeout             = 20 * time.Second
	trouterReadTimeout             = 75 * time.Second
	trouterWriteTimeout            = 15 * time.Second
	trouterPollInterval            = 10 * time.Second
	trouterMaxConsecFailures       = 3
	trouterTTLRefreshLead          = 5 * time.Minute
	trouterRolloverTimeout         = 30 * time.Second
	trouterHandoffOverlap          = time.Second
	trouterMessageLossStartupGrace = 30 * time.Second
	trouterMessageLossDedupWindow  = 2 * time.Minute
	trouterMessageLossCooldown     = 30 * time.Second
	edgeRegistrarURL               = "https://edge.skype.com/registrar/prod/v2/registrations"
	workRegistrarURL               = "https://teams.microsoft.com/registrar/prod/V2/registrations"
	trouterRegistrationTTL         = 86400
)

var (
	errTrouterClosed           = errors.New("msteamsclient: trouter websocket closed")
	errTrouterServerDisconnect = errors.New("msteamsclient: trouter server requested disconnect")
	errSuspendResume           = errors.New("msteamsclient: system suspend/resume")
)

// ErrRoutineReconnect indicates an expected server- or TTL-initiated Trouter
// connection recycle rather than an unexpected network or server failure.
var ErrRoutineReconnect = errors.New("msteamsclient: routine connection recycle")

func trouterHeartbeatInterval(heartbeatSec int) time.Duration {
	d := time.Duration(heartbeatSec/2) * time.Second

	return min(max(d, trouterMinHeartbeatInterval), trouterMaxHeartbeatInterval)
}

func trouterReadDeadline(heartbeatSec int) time.Duration {
	hb := trouterHeartbeatInterval(heartbeatSec)

	// Allow two missed heartbeat pings plus a 15s grace window so half-open
	// sockets are detected in <=75s even when Trouter advertises heartbeat=180s.
	return min(max(hb*2+15*time.Second, 45*time.Second), trouterReadTimeout)
}

type trouterAllocResponse struct {
	CCID          string            `json:"ccid"`
	SocketIO      string            `json:"socketio"`
	SURL          string            `json:"surl"`
	ConnectParams map[string]string `json:"connectparams"`
	TTL           json.RawMessage   `json:"ttl"`
}

type trouterEnvelope struct {
	ID      int64           `json:"id"`
	Method  string          `json:"method"`
	URL     string          `json:"url"`
	Headers map[string]any  `json:"headers"`
	Body    json.RawMessage `json:"body"`
}

type trouterBodyPayload struct {
	EventMessages []trouterEventMessage `json:"eventMessages"`
	ResourceType  string                `json:"resourceType"`
	Resource      json.RawMessage       `json:"resource"`
	Type          string                `json:"type"`
	CP            string                `json:"cp"`
	GP            string                `json:"gp"`
}

type trouterEventMessage struct {
	ID           int64           `json:"id"`
	Type         string          `json:"type"`
	ResourceType string          `json:"resourceType"`
	ResourceLink string          `json:"resourceLink"`
	Resource     json.RawMessage `json:"resource"`
	Time         string          `json:"time"`
}

type trouterConvUpdate struct {
	ID               string `json:"id"`
	ThreadProperties struct {
		Topic string `json:"topic"`
	} `json:"threadProperties"`
	Properties struct {
		ConsumptionHorizon string `json:"consumptionhorizon"`
	} `json:"properties"`
}

type trouterSession struct {
	alloc           *trouterAllocResponse
	epid            string
	endpointID      string
	wsConn          *websocket.Conn
	heartbeatSec    int
	connectedAt     time.Time
	expiresAt       time.Time
	useRegistrar    bool
	closeCause      atomic.Pointer[error]
	suspendDetected atomic.Bool
	handedOff       atomic.Bool
	handoffCh       chan *trouterHandoff
}

type trouterHandoff struct {
	sess     *trouterSession
	cancel   context.CancelFunc
	readDone <-chan error
}

type wsPingWaiter struct {
	conn *websocket.Conn
	ch   chan error
}

// startTrouter spawns the background Trouter v4 supervisor and suspend/resume watchdog goroutines.
func (c *Client) startTrouter(ctx context.Context) {
	c.wg.Go(func() {
		c.trouterSupervisor(ctx)
	})
	c.wg.Go(func() {
		c.runSuspendWatchdog(ctx)
	})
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

func nextTrouterReconnectWait(sessionDur time.Duration, b *backoff.Backoff) (time.Duration, bool) {
	if sessionDur >= trouterStableDuration {
		b.Reset()

		return jitterInitialDelay(trouterInitialReconnectDelay, b.Jitter), true
	}

	return b.Duration(), false
}

func (c *Client) trouterSupervisor(ctx context.Context) {
	b := &backoff.Backoff{
		Min:    trouterMinBackoff,
		Max:    trouterMaxBackoff,
		Factor: 2,
		Jitter: true,
	}

	consecFailures := 0
	reconnecting := false

	for {
		if ctx.Err() != nil {
			return
		}

		startedAt := time.Now()
		err := c.runTrouterSession(ctx, reconnecting)
		reconnecting = true

		if ctx.Err() != nil {
			return
		}

		if errors.Is(err, ErrAuthExpired) {
			c.handleSessionExpired(err)

			return
		}

		wait, stable := nextTrouterReconnectWait(time.Since(startedAt), b)
		if stable {
			consecFailures = 0
		} else {
			consecFailures++
		}

		c.disconnectedAt.CompareAndSwap(0, time.Now().UnixNano())
		c.logger.Warnf("Trouter session ended: %v", c.redactErr(err))

		if c.pollFallbackEnabled() && consecFailures >= trouterMaxConsecFailures {
			c.runPollWindow(ctx, wait)

			continue
		}

		c.logger.Debugf("Reconnecting Trouter in %s", wait.Round(time.Millisecond))

		if sleepContext(ctx, wait) != nil {
			return
		}
	}
}

func (c *Client) installTrouterSession(ctx context.Context, sess *trouterSession) error {
	c.wsMu.Lock()
	defer c.wsMu.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if c.sessionExpired.Load() {
		return ErrAuthExpired
	}

	if c.loggedOut.Load() {
		return errors.New("msteamsclient: logged out")
	}

	c.resetSuspendWatchdog()
	sess.connectedAt = c.watchdogNow()
	c.wsConn = sess.wsConn
	c.activeSess = sess
	c.trouterEPID = sess.endpointID
	c.trouterSURL = sess.alloc.SURL
	c.wsConnected.Store(true)
	c.lastWsActivity.Store(time.Now().Unix())

	return nil
}

func (c *Client) swapTrouterSession(ctx context.Context, oldSess, nextSess *trouterSession) bool {
	c.wsMu.Lock()
	defer c.wsMu.Unlock()

	if ctx.Err() != nil || c.loggedOut.Load() || c.sessionExpired.Load() {
		return false
	}

	if oldSess == nil || nextSess == nil || oldSess.suspendDetected.Load() {
		return false
	}

	if c.activeSess != oldSess || c.wsConn != oldSess.wsConn || !c.wsConnected.Load() {
		return false
	}

	nextSess.connectedAt = c.watchdogNow()
	c.wsConn = nextSess.wsConn
	c.activeSess = nextSess
	c.trouterEPID = nextSess.endpointID
	c.trouterSURL = nextSess.alloc.SURL
	c.wsConnected.Store(true)
	c.lastWsActivity.Store(time.Now().Unix())
	oldSess.handedOff.Store(true)

	return true
}

// finishTrouterSession atomically checks under wsMu whether sess was handed off
// to a replacement session; if not, it detaches sess from the client so a
// concurrent proactive rollover cannot install a replacement after read exit.
func (c *Client) finishTrouterSession(sess *trouterSession) bool {
	c.wsMu.Lock()

	if sess.handedOff.Load() {
		c.wsMu.Unlock()

		return true
	}

	if c.wsConn == sess.wsConn {
		c.wsConn = nil
		c.activeSess = nil
		c.wsConnected.Store(false)
	}

	c.wsMu.Unlock()

	if sess.wsConn != nil {
		c.failWsPingWaitersFor(sess.wsConn, errTrouterClosed)
		_ = sess.wsConn.Close()
	}

	return false
}

func (c *Client) startTrouterSessionWorkers(
	connCtx context.Context,
	sessCtx context.Context,
	sess *trouterSession,
	resyncPending *atomic.Bool,
) (<-chan error, <-chan struct{}, <-chan struct{}) {
	sess.handoffCh = make(chan *trouterHandoff, 1)

	doneCh := make(chan error, 1)
	startedCh := make(chan struct{})
	exitedCh := make(chan struct{})

	c.wg.Go(func() {
		defer close(exitedCh)

		close(startedCh)

		doneCh <- c.readTrouterLoop(sessCtx, sess)
	})

	c.wg.Go(func() {
		c.trouterKeepaliveLoop(connCtx, sessCtx, sess, resyncPending)
	})

	if !sess.useRegistrar {
		c.wg.Go(func() {
			c.trouterActiveKeepaliveLoop(sessCtx, sess.endpointID)
		})
	}

	return doneCh, startedCh, exitedCh
}

func (c *Client) establishAndInstallTrouter(ctx context.Context) (*trouterSession, error) {
	c.wsReconnectMu.Lock()

	sess, err := c.establishTrouter(ctx)
	if err != nil {
		c.wsReconnectMu.Unlock()

		return nil, err
	}

	err = c.installTrouterSession(ctx, sess)
	c.wsReconnectMu.Unlock()

	if err != nil {
		if sess.wsConn != nil {
			_ = sess.wsConn.Close()
		}

		return nil, err
	}

	return sess, nil
}

func (c *Client) runTrouterSession(ctx context.Context, reconnecting bool) error {
	sess, err := c.establishAndInstallTrouter(ctx)
	if err != nil {
		return err
	}

	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()

	var resyncPending atomic.Bool
	if reconnecting {
		resyncPending.Store(true)
	}

	c.notifyWsConnected(connCtx, sess.wsConn, reconnecting, &resyncPending)

	sessCtx, sessCancel := context.WithCancel(connCtx)
	readDone, readStarted, _ := c.startTrouterSessionWorkers(connCtx, sessCtx, sess, &resyncPending)
	<-readStarted

	for {
		readErr := <-readDone

		if c.finishTrouterSession(sess) {
			handoff := <-sess.handoffCh

			sessCancel()

			if sess.wsConn != nil {
				c.failWsPingWaitersFor(sess.wsConn, errTrouterClosed)
				_ = sess.wsConn.Close()
			}

			sess = handoff.sess
			sessCancel = handoff.cancel
			readDone = handoff.readDone

			continue
		}

		sessCancel()

		readErr = resolveTrouterReadError(sess, readErr)

		c.wsConnected.Store(false)

		if c.sessionExpired.Load() {
			return c.storedSessionExpiredErr(readErr)
		}

		if ctx.Err() == nil && c.connected.Load() {
			c.notifyWsDisconnected(readErr)
		}

		return readErr
	}
}

func (c *Client) fallbackTrouterTTLExpiry(sess *trouterSession) {
	c.closeSessionWS(sess, fmt.Errorf("%w: trouter session TTL expired", ErrRoutineReconnect))
}

func (c *Client) handleRolloverEstablishError(oldSessCtx context.Context, oldSess *trouterSession, err error) {
	if c.loggedOut.Load() {
		return
	}

	if errors.Is(err, ErrAuthExpired) {
		if oldSess != nil {
			oldSess.closeCause.CompareAndSwap(nil, &err)
		}

		c.handleSessionExpired(err)

		return
	}

	if oldSessCtx.Err() != nil || c.sessionExpired.Load() {
		return
	}

	if oldSess != nil && oldSess.suspendDetected.Load() {
		c.logger.Debug("Trouter session TTL expired after wall-clock jump; reconnecting")
		c.closeWS(oldSess.wsConn)

		return
	}

	c.logger.Warnf("Proactive Trouter TTL rollover failed (%v); falling back to reconnect", c.redactErr(err))
	c.closeSessionWS(oldSess, fmt.Errorf("msteamsclient: proactive trouter TTL rollover failed: %w", err))
}

func (c *Client) waitTrouterHandoffOverlap(oldSessCtx, nextCtx context.Context, nextExited <-chan struct{}) {
	if c.trouterOverlapWait != nil {
		c.trouterOverlapWait(oldSessCtx, nextCtx, nextExited)

		return
	}

	timer := time.NewTimer(trouterHandoffOverlap)
	defer timer.Stop()

	select {
	case <-oldSessCtx.Done():
	case <-nextCtx.Done():
	case <-nextExited:
	case <-timer.C:
	}
}

func (c *Client) attemptTrouterRollover(
	connCtx context.Context,
	oldSessCtx context.Context,
	oldSess *trouterSession,
	resyncPending *atomic.Bool,
) {
	if oldSess == nil || oldSess.handoffCh == nil || (resyncPending != nil && resyncPending.Load()) {
		c.fallbackTrouterTTLExpiry(oldSess)

		return
	}

	rolloverCtx, cancel := context.WithTimeout(oldSessCtx, trouterRolloverTimeout)
	defer cancel()

	c.wsReconnectMu.Lock()

	nextSess, err := c.establishTrouter(rolloverCtx)
	if err != nil {
		c.wsReconnectMu.Unlock()
		c.handleRolloverEstablishError(oldSessCtx, oldSess, err)

		return
	}

	nextCtx, nextCancel := context.WithCancel(connCtx)

	if !c.swapTrouterSession(connCtx, oldSess, nextSess) {
		c.wsReconnectMu.Unlock()
		nextCancel()

		if nextSess.wsConn != nil {
			_ = nextSess.wsConn.Close()
		}

		return
	}

	c.wsReconnectMu.Unlock()

	nextReadDone, nextReadStarted, nextReadExited := c.startTrouterSessionWorkers(connCtx, nextCtx, nextSess, resyncPending)

	oldSess.handoffCh <- &trouterHandoff{
		sess:     nextSess,
		cancel:   nextCancel,
		readDone: nextReadDone,
	}

	<-nextReadStarted

	c.logger.Debug("Proactively rolled over Trouter session before TTL expiry")

	// Keep oldSess reading briefly while registrar/chatsvc propagation finishes
	// so live events are neither dropped nor duplicated across the socket switch.
	c.waitTrouterHandoffOverlap(oldSessCtx, nextCtx, nextReadExited)

	if oldSess.wsConn != nil {
		c.failWsPingWaitersFor(oldSess.wsConn, errTrouterClosed)
		_ = oldSess.wsConn.Close()
	}
}

func isRoutineWSCloseError(err error) bool {
	closeErr, ok := errors.AsType[*websocket.CloseError](err)
	if !ok {
		return false
	}

	return closeErr.Code == websocket.CloseGoingAway || closeErr.Code == websocket.CloseServiceRestart
}

func resolveTrouterReadError(sess *trouterSession, readErr error) error {
	if sess != nil && sess.suspendDetected.Load() {
		if readErr == nil || errors.Is(readErr, net.ErrClosed) {
			return errSuspendResume
		}

		return readErr
	}

	if sess != nil && errors.Is(readErr, net.ErrClosed) {
		if causePtr := sess.closeCause.Load(); causePtr != nil && *causePtr != nil {
			return *causePtr
		}
	}

	if readErr == nil || errors.Is(readErr, ErrRoutineReconnect) {
		return readErr
	}

	if errors.Is(readErr, errTrouterServerDisconnect) || isRoutineWSCloseError(readErr) {
		return fmt.Errorf("%w: %w", ErrRoutineReconnect, readErr)
	}

	return readErr
}

func (c *Client) establishTrouter(ctx context.Context) (*trouterSession, error) {
	epid := randomUUID()

	alloc, err := c.allocateTrouter(ctx, epid)
	if err != nil {
		return nil, err
	}

	wsConn, heartbeatSec, err := c.dialTrouterWS(ctx, alloc, epid)
	if err != nil {
		return nil, err
	}

	endpointID, useRegistrar, err := c.registerChatsvcEndpoint(ctx, alloc.SURL, epid)
	if err != nil {
		_ = wsConn.Close()

		return nil, err
	}

	ttl := parseTTLSeconds(alloc.TTL)
	if ttl <= 0 {
		ttl = 12 * time.Hour
	}

	lead := min(trouterTTLRefreshLead, ttl/2)

	return &trouterSession{
		alloc:        alloc,
		epid:         epid,
		endpointID:   endpointID,
		wsConn:       wsConn,
		heartbeatSec: heartbeatSec,
		expiresAt:    c.watchdogNow().Add(ttl - lead).Round(0),
		useRegistrar: useRegistrar,
	}, nil
}

func (c *Client) allocateTrouter(ctx context.Context, epid string) (*trouterAllocResponse, error) {
	ep := c.Endpoints()
	if ep.Trouter == "" {
		return nil, errors.New("msteamsclient: trouter endpoint unavailable")
	}

	token, err := c.EnsureSkypeToken(ctx)
	if err != nil {
		return nil, err
	}

	allocURL := fmt.Sprintf("%s/v4/a?epid=%s", ep.Trouter, url.QueryEscape(epid))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, allocURL, http.NoBody)
	if err != nil {
		return nil, err
	}

	req.Header.Set("X-Skypetoken", token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("msteamsclient: trouter /v4/a request failed: %w", sanitizeRequestError(err))
	}

	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAuthResponseSize))
	if err != nil {
		return nil, fmt.Errorf("msteamsclient: read trouter /v4/a response: %w", err)
	}

	if resp.StatusCode == http.StatusUnauthorized {
		_, refreshErr := c.ForceRefreshSkypeToken(ctx)
		if errors.Is(refreshErr, ErrAuthExpired) {
			return nil, refreshErr
		}

		return nil, errors.New("msteamsclient: trouter /v4/a returned HTTP 401")
	}

	if resp.StatusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("msteamsclient: trouter /v4/a returned HTTP %d: %s", resp.StatusCode, truncateBody(body))
	}

	var alloc trouterAllocResponse

	err = json.Unmarshal(body, &alloc)
	if err != nil {
		return nil, fmt.Errorf("msteamsclient: decode trouter /v4/a response: %w", err)
	}

	if alloc.SocketIO == "" || alloc.SURL == "" {
		return nil, errors.New("msteamsclient: incomplete trouter allocation response")
	}

	return &alloc, nil
}

func (c *Client) trouterDialer() websocket.Dialer {
	dialTimeout := trouterDialTimeout
	if c.Timeout > 0 {
		dialTimeout = time.Duration(c.Timeout) * time.Second
	}

	return websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: dialTimeout,
		NetDialContext: (&net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: defaultTCPKeepAlive,
		}).DialContext,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: c.cred.SkipTLSVerify, //nolint:gosec
			NextProtos:         []string{"http/1.1"},
		},
	}
}

func (c *Client) dialTrouterWS(ctx context.Context, alloc *trouterAllocResponse, epid string) (*websocket.Conn, int, error) {
	token, err := c.EnsureSkypeToken(ctx)
	if err != nil {
		return nil, 0, err
	}

	base := strings.TrimRight(alloc.SocketIO, "/")
	q := buildTrouterQuery(alloc, epid)

	handshakeURL := base + "/socket.io/1/?" + q.Encode()

	sid, heartbeatSec, err := c.negotiateSocketIO(ctx, handshakeURL, token)
	if err != nil {
		return nil, 0, err
	}

	wsBase := strings.Replace(base, "https://", "wss://", 1)
	wsBase = strings.Replace(wsBase, "http://", "ws://", 1)
	wsURL := fmt.Sprintf("%s/socket.io/1/websocket/%s?%s", wsBase, url.PathEscape(sid), q.Encode())

	dialer := c.trouterDialer()

	headers := http.Header{
		"X-Skypetoken": {token},
		"User-Agent":   {c.userAgent()},
	}

	conn, resp, err := dialer.DialContext(ctx, wsURL, headers)
	statusCode := 0

	if resp != nil {
		statusCode = resp.StatusCode
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}

	if err != nil {
		cleanErr := sanitizeRequestError(err)
		if statusCode != 0 {
			return nil, 0, fmt.Errorf("msteamsclient: trouter websocket dial failed (status=%d): %w", statusCode, cleanErr)
		}

		return nil, 0, fmt.Errorf("msteamsclient: trouter websocket dial failed: %w", cleanErr)
	}

	return conn, heartbeatSec, nil
}

func buildTrouterQuery(alloc *trouterAllocResponse, epid string) url.Values {
	q := url.Values{}
	q.Set("v", "v4")
	q.Set("epid", epid)
	q.Set("ccid", alloc.CCID)
	q.Set("con_num", epid+"_1")
	q.Set("tc", `{"cv":"2026.1.0","ua":"TeamsWeb","hr":"","v":"1.0"}`)

	for k, v := range alloc.ConnectParams {
		q.Set(k, v)
	}

	return q
}

func (c *Client) negotiateSocketIO(ctx context.Context, handshakeURL, token string) (string, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, handshakeURL, http.NoBody)
	if err != nil {
		return "", 0, err
	}

	req.Header.Set("X-Skypetoken", token)
	req.Header.Set("User-Agent", c.userAgent())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("msteamsclient: socket.io handshake failed: %w", sanitizeRequestError(err))
	}

	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", 0, fmt.Errorf("msteamsclient: read socket.io handshake: %w", err)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		return "", 0, fmt.Errorf("msteamsclient: socket.io handshake returned HTTP %d: %s", resp.StatusCode, truncateBody(body))
	}

	raw := strings.TrimSpace(string(body))
	parts := strings.Split(raw, ":")

	if len(parts) < 2 || parts[0] == "" {
		return "", 0, fmt.Errorf("msteamsclient: unexpected socket.io handshake response %q", truncateBody(body))
	}

	heartbeatSec := 30

	n, parseErr := strconv.Atoi(parts[1])
	if parseErr == nil && n > 5 {
		heartbeatSec = n
	}

	return parts[0], heartbeatSec, nil
}

func (c *Client) registerChatsvcEndpoint(ctx context.Context, surl, epid string) (string, bool, error) {
	ep := c.Endpoints()
	if ep.ChatService == "" {
		return "", false, errors.New("msteamsclient: chatService endpoint unavailable")
	}

	// Register with the Teams/Skype v2 registrar first (modern Teams 2.x for both
	// Personal and Work/School). For Work/School, fall back to legacy chatsvc
	// /v1/users/ME/endpoints if the registrar rejects the request.
	regErr := c.registerEdgeEndpoint(ctx, surl, epid)
	if regErr == nil {
		return epid, true, nil
	}

	if c.effectiveAccountType() == AccountPersonal {
		return "", false, fmt.Errorf("msteamsclient: register edge endpoint: %w", regErr)
	}

	endpointID := "{" + epid + "}"
	reqURL := fmt.Sprintf("%s/v1/users/ME/endpoints/%s", ep.ChatService, url.PathEscape(endpointID))

	payload := map[string]any{
		"id":               endpointID,
		"trouterUri":       surl,
		"endpointFeatures": "Agent,MessageProperties,CustomUserProperties,NotificationStream,SupportsMessageProperties",
		"subscriptions": []map[string]any{
			{
				"channelType": "HttpLongPoll",
				"interestedResources": []string{
					"/v1/users/ME/conversations/ALL/properties",
					"/v1/users/ME/conversations/ALL/messages",
					"/v1/threads/ALL",
				},
				"template": "raw",
			},
		},
	}

	err := c.doJSON(ctx, http.MethodPut, reqURL, authSkypeToken, "", payload, nil)
	if err != nil {
		// Fall back to POST /v1/users/ME/endpoints on tenants expecting creation semantics.
		postURL := ep.ChatService + "/v1/users/ME/endpoints"

		err = c.doJSON(ctx, http.MethodPost, postURL, authSkypeToken, "", payload, nil)
		if err != nil {
			return "", false, fmt.Errorf("msteamsclient: register chatsvc endpoint: %w (registrar: %v)", err, regErr)
		}
	}

	_ = c.sendEndpointActive(ctx, endpointID)

	return endpointID, false, nil
}

func (c *Client) registerEdgeEndpoint(ctx context.Context, surl, epid string) error {
	if c.effectiveAccountType() == AccountPersonal {
		err := c.registerEdgeApp(ctx, "TeamsCDLWebWorker", "TeamsCDLWebWorker_2.6", surl, epid, "TFL", true)
		if err != nil {
			return err
		}

		// Secondary consumer worker registration without TFL productContext.
		_ = c.registerEdgeApp(ctx, "TeamsCDLWebWorker", "TeamsCDLWebWorker_2.3", surl, randomUUID(), "", true)

		return nil
	}

	return c.registerEdgeApp(ctx, "TeamsCDLWebWorker", "TeamsCDLWebWorker_2.1", surl, epid, "", false)
}

func (c *Client) registerEdgeApp(ctx context.Context, appID, templateKey, path, regID, productContext string, includeProductContext bool) error {
	clientDesc := map[string]string{
		"appId":             appID,
		"aesKey":            "",
		"languageId":        "en-US",
		"platform":          "edge",
		"templateKey":       templateKey,
		"platformUIVersion": "27/1.0.0.2026010101",
	}

	if includeProductContext {
		clientDesc["productContext"] = productContext
	}

	payload := map[string]any{
		"clientDescription": clientDesc,
		"registrationId":    regID,
		"nodeId":            "",
		"transports": map[string]any{
			"TROUTER": []map[string]any{
				{
					"context": "",
					"path":    path,
					"ttl":     trouterRegistrationTTL,
				},
			},
		},
	}

	if c.effectiveAccountType() == AccountPersonal {
		return c.doJSON(ctx, http.MethodPost, edgeRegistrarURL, authSkypeToken, "", payload, nil)
	}

	return c.doJSON(ctx, http.MethodPost, workRegistrarURL, authSkypeAndBearer, ScopeSpacesWork, payload, nil)
}

func (c *Client) sendEndpointActive(ctx context.Context, endpointID string) error {
	ep := c.Endpoints()
	if ep.ChatService == "" || endpointID == "" {
		return nil
	}

	reqURL := fmt.Sprintf("%s/v1/users/ME/endpoints/%s/active", ep.ChatService, url.PathEscape(endpointID))
	payload := map[string]any{"timeout": 12}

	return c.doJSON(ctx, http.MethodPost, reqURL, authSkypeToken, "", payload, nil)
}

func (c *Client) trouterActiveKeepaliveLoop(ctx context.Context, endpointID string) {
	activeTicker := time.NewTicker(trouterKeepaliveInterval)
	defer activeTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-activeTicker.C:
			err := c.sendEndpointActive(ctx, endpointID)
			if err != nil && c.debugEnabled() {
				c.logger.Debugf("Endpoint /active keepalive failed: %v", c.redactErr(err))
			}
		}
	}
}

func (c *Client) newTrouterKeepaliveTicker(d time.Duration) (<-chan time.Time, func()) {
	if c.trouterTickerFn != nil {
		return c.trouterTickerFn(d)
	}

	t := time.NewTicker(d)

	return t.C, t.Stop
}

func (c *Client) trouterKeepaliveLoop(
	connCtx context.Context,
	sessCtx context.Context,
	sess *trouterSession,
	resyncPending *atomic.Bool,
) {
	hbInterval := trouterHeartbeatInterval(sess.heartbeatSec)

	hbCh, stop := c.newTrouterKeepaliveTicker(hbInterval)
	defer stop()

	c.runTrouterKeepaliveLoopWithRollover(
		sessCtx,
		sess,
		hbCh,
		c.watchdogNow,
		hbInterval+suspendWatchdogDrift,
		func() {
			c.attemptTrouterRollover(connCtx, sessCtx, sess, resyncPending)
		},
	)
}

func (c *Client) runTrouterKeepaliveLoop(
	ctx context.Context,
	sess *trouterSession,
	hbCh <-chan time.Time,
	nowFn func() time.Time,
	suspendThreshold time.Duration,
) {
	c.runTrouterKeepaliveLoopWithRollover(ctx, sess, hbCh, nowFn, suspendThreshold, nil)
}

func (c *Client) handleKeepaliveTTLExpiry(
	sess *trouterSession,
	rolloverFn func(),
	rolloverDone chan struct{},
) (chan struct{}, bool, bool) {
	if sess.suspendDetected.Load() {
		c.logger.Debug("Trouter session TTL expired after wall-clock jump; reconnecting")
		c.closeWS(sess.wsConn)

		return rolloverDone, true, true
	}

	if rolloverFn == nil {
		c.logger.Debug("Trouter session TTL approaching expiry; reconnecting")
		c.fallbackTrouterTTLExpiry(sess)

		return rolloverDone, true, true
	}

	if rolloverDone == nil {
		ch := make(chan struct{})

		c.wg.Go(func() {
			defer close(ch)

			rolloverFn()
		})

		return ch, false, true
	}

	return rolloverDone, false, false
}

func (c *Client) runTrouterKeepaliveLoopWithRollover(
	ctx context.Context,
	sess *trouterSession,
	hbCh <-chan time.Time,
	nowFn func() time.Time,
	suspendThreshold time.Duration,
	rolloverFn func(),
) {
	prevWall := nowFn().Round(0)

	var rolloverDone chan struct{}

	for {
		select {
		case <-ctx.Done():
			return
		case <-rolloverDone:
			return
		case <-hbCh:
			if sess.handedOff.Load() {
				return
			}

			nowWall := nowFn().Round(0)
			wallDelta := nowWall.Sub(prevWall)
			prevWall = nowWall

			if suspendThreshold > 0 && wallDelta > suspendThreshold {
				sess.suspendDetected.Store(true)
			}

			if !sess.expiresAt.IsZero() && nowWall.After(sess.expiresAt) {
				var done, skipPing bool

				rolloverDone, done, skipPing = c.handleKeepaliveTTLExpiry(sess, rolloverFn, rolloverDone)
				if done {
					return
				}

				if skipPing {
					continue
				}
			}

			pingSeq := c.wsPingSeq.Add(1)
			pingFrame := fmt.Sprintf(`5:%d+::{"name":"ping"}`, pingSeq)

			err := c.writeWSFrame(sess.wsConn, pingFrame)
			if err != nil {
				if c.debugEnabled() {
					c.logger.Debugf("Trouter heartbeat write failed: %v", c.redactErr(err))
				}

				c.closeWS(sess.wsConn)

				return
			}
		}
	}
}

func (c *Client) readTrouterLoop(ctx context.Context, sess *trouterSession) error {
	readTimeout := trouterReadDeadline(sess.heartbeatSec)

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		_ = sess.wsConn.SetReadDeadline(time.Now().Add(readTimeout))

		_, data, err := sess.wsConn.ReadMessage()
		if err != nil {
			return err
		}

		c.lastWsActivity.Store(time.Now().Unix())

		frameErr := c.handleSocketIOFrame(ctx, sess, string(data))
		if frameErr != nil {
			return frameErr
		}
	}
}

func formatSocketIOAck(msgID string) string {
	if id, hasDataAck := strings.CutSuffix(msgID, "+"); hasDataAck {
		return "6:::" + id + "+[]"
	}

	return "6:::" + msgID
}

func (c *Client) handleSocketIOFrame(ctx context.Context, sess *trouterSession, frame string) error {
	if frame == "2" {
		return c.writeWSFrame(sess.wsConn, "3")
	}

	if strings.HasPrefix(frame, "42") {
		c.handleSocketIOEvent(ctx, sess, frame[2:])

		return nil
	}

	packetType, rest, ok := strings.Cut(frame, ":")
	if !ok {
		if c.debugEnabled() {
			c.logger.Debugf("Trouter unhandled frame: %s", c.redactFrame(frame))
		}

		return nil
	}

	msgID, rest, ok := strings.Cut(rest, ":")

	data := ""
	if ok {
		_, data, _ = strings.Cut(rest, ":")
	}

	switch packetType {
	case "0":
		return errTrouterServerDisconnect
	case "1":
		if c.debugEnabled() {
			c.logger.Debugf("Trouter Socket.IO connected (heartbeat=%ds)", sess.heartbeatSec)
		}

		return nil
	case "2":
		return c.writeWSFrame(sess.wsConn, "2::")
	case "3":
		return c.handleTrouterMessageFrame(sess, data)
	case "5":
		return c.handleSocketIOEventFrame(ctx, sess, msgID, data)
	case "6":
		if c.traceEnabled() {
			c.logger.Tracef("Trouter ack frame: %s", c.redactContent(frame))
		}

		c.resolveWsPing(data)

		return nil
	default:
		if c.debugEnabled() {
			c.logger.Debugf("Trouter unhandled frame: %s", c.redactFrame(frame))
		}

		return nil
	}
}

func (c *Client) handleTrouterMessageFrame(sess *trouterSession, payload string) error {
	var env trouterEnvelope

	err := json.Unmarshal([]byte(payload), &env)
	if err != nil {
		if c.traceEnabled() {
			c.logger.Tracef("Ignoring non-JSON trouter frame: %v", c.redactErr(err))
		}

		return nil
	}

	if c.debugEnabled() {
		c.logger.Debugf("Trouter message frame: id=%d method=%s url=%s body_len=%d", env.ID, env.Method, c.redactTrouterURL(env.URL), len(env.Body))
	}

	if env.ID != 0 {
		ack := fmt.Sprintf(`3:::{"id":%d,"status":200,"headers":{},"body":""}`, env.ID)

		writeErr := c.writeWSFrame(sess.wsConn, ack)
		if writeErr != nil {
			return writeErr
		}
	}

	if len(env.Body) == 0 {
		return nil
	}

	c.dispatchTrouterBody(env.Headers, env.Body)

	return nil
}

type trouterSocketIOEvent struct {
	Name string            `json:"name"`
	Args []json.RawMessage `json:"args"`
}

type trouterMessageLossArg struct {
	DroppedIndicators []struct {
		Tag  string `json:"tag"`
		ETag string `json:"etag"`
	} `json:"droppedIndicators"`
}

func (c *Client) handleSocketIOEventFrame(ctx context.Context, sess *trouterSession, msgID, data string) error {
	if msgID != "" {
		ackErr := c.writeWSFrame(sess.wsConn, formatSocketIOAck(msgID))
		if ackErr != nil {
			return ackErr
		}

		if c.debugEnabled() {
			c.logger.Debugf("Trouter event frame (id=%s): %s", msgID, c.redactFrame(data))
		}
	} else if c.debugEnabled() {
		c.logger.Debugf("Trouter event frame: %s", c.redactFrame(data))
	}

	c.handleSocketIOEvent(ctx, sess, data)

	return nil
}

func extractMessageLossArg(trimmed string) (json.RawMessage, bool) {
	switch trimmed[0] {
	case '{':
		var ev trouterSocketIOEvent

		err := json.Unmarshal([]byte(trimmed), &ev)
		if err != nil {
			return nil, true
		}

		if ev.Name != "trouter.message_loss" {
			return nil, false
		}

		if len(ev.Args) > 0 {
			return ev.Args[0], true
		}

		return nil, true
	case '[':
		var tuple []json.RawMessage

		err := json.Unmarshal([]byte(trimmed), &tuple)
		if err != nil || len(tuple) == 0 {
			return nil, true
		}

		var name string

		nameErr := json.Unmarshal(tuple[0], &name)
		if nameErr != nil || name != "trouter.message_loss" {
			return nil, false
		}

		if len(tuple) > 1 {
			return tuple[1], true
		}

		return nil, true
	default:
		return nil, true
	}
}

func extractMessageLossKey(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.Contains(trimmed, "trouter.message_loss") {
		return "", false
	}

	argRaw, isLoss := extractMessageLossArg(trimmed)
	if !isLoss {
		return "", false
	}

	if len(argRaw) == 0 {
		return trimmed, true
	}

	var arg trouterMessageLossArg

	err := json.Unmarshal(argRaw, &arg)
	if err != nil || len(arg.DroppedIndicators) == 0 {
		return trimmed, true
	}

	parts := make([]string, 0, len(arg.DroppedIndicators))
	for _, ind := range arg.DroppedIndicators {
		parts = append(parts, ind.Tag+"="+ind.ETag)
	}

	slices.Sort(parts)

	return strings.Join(parts, ";"), true
}

func (c *Client) handleSocketIOEvent(ctx context.Context, sess *trouterSession, raw string) {
	key, isLoss := extractMessageLossKey(raw)
	if !isLoss {
		return
	}

	c.handleTrouterMessageLoss(ctx, sess, key)
}

func (c *Client) messageLossCooldown() time.Duration {
	if c.msgLossCooldown > 0 {
		return c.msgLossCooldown
	}

	return trouterMessageLossCooldown
}

func (c *Client) messageLossRetryDelay(attempt int) time.Duration {
	base := 2 * time.Second
	if c.msgLossRetryBase > 0 {
		base = c.msgLossRetryBase
	}

	return time.Duration(attempt) * base
}

func (c *Client) remainingMessageLossCooldownLocked(now time.Time) time.Duration {
	if c.lastMsgLossResync.IsZero() {
		return 0
	}

	cooldown := c.messageLossCooldown()
	elapsed := now.Sub(c.lastMsgLossResync)

	if elapsed >= 0 && elapsed < cooldown {
		return cooldown - elapsed
	}

	return 0
}

func (c *Client) handleTrouterMessageLoss(ctx context.Context, sess *trouterSession, key string) {
	now := c.watchdogNow()

	c.msgLossMu.Lock()

	if key != "" && key == c.lastMsgLossKey {
		dedupElapsed := now.Sub(c.lastMsgLossAt)
		if dedupElapsed >= 0 && dedupElapsed < trouterMessageLossDedupWindow {
			c.msgLossMu.Unlock()
			c.logger.Trace("Trouter signaled duplicate message_loss; ignoring")

			return
		}
	}

	c.lastMsgLossKey = key
	c.lastMsgLossAt = now

	if sess != nil && !sess.connectedAt.IsZero() {
		graceElapsed := now.Sub(sess.connectedAt)
		if graceElapsed >= 0 && graceElapsed < trouterMessageLossStartupGrace {
			c.msgLossMu.Unlock()
			c.logger.Debug("Trouter signaled message_loss during post-connect grace window; skipping redundant resync")

			return
		}
	}

	if c.isMessageLossAborted(ctx) {
		c.msgLossMu.Unlock()

		return
	}

	if c.msgLossResyncing {
		c.msgLossPending = true
		c.msgLossPendingSess = sess
		c.msgLossMu.Unlock()
		c.logger.Debug("Trouter signaled mid-session message_loss while resync is active; coalescing trailing resync")

		return
	}

	initialDelay := c.remainingMessageLossCooldownLocked(now)
	c.msgLossResyncing = true

	if initialDelay == 0 {
		c.lastMsgLossResync = now
	}

	c.msgLossMu.Unlock()

	if initialDelay > 0 {
		c.logger.Debugf("Trouter signaled mid-session message_loss during resync cooldown; deferring resync by %s", initialDelay.Round(time.Millisecond))
	} else {
		c.logger.Warn("Trouter signaled mid-session message_loss; resyncing conversations")
	}

	c.wg.Go(func() {
		c.runMessageLossResyncLoop(ctx, sess, initialDelay)
	})
}

func (c *Client) runMessageLossResyncLoop(ctx context.Context, sess *trouterSession, delay time.Duration) {
	released := false

	defer func() {
		if released {
			return
		}

		c.msgLossMu.Lock()
		c.msgLossResyncing = false
		c.msgLossPending = false
		c.msgLossPendingSess = nil
		c.msgLossMu.Unlock()
	}()

	curSess := sess
	deferred := delay > 0

	for {
		if delay > 0 {
			if sleepContext(ctx, delay) != nil || c.isMessageLossAborted(ctx) {
				return
			}
		}

		if deferred {
			c.msgLossMu.Lock()
			if c.msgLossPending {
				curSess = c.msgLossPendingSess
				c.msgLossPending = false
				c.msgLossPendingSess = nil
			}

			c.lastMsgLossResync = c.watchdogNow()
			c.msgLossMu.Unlock()

			c.logger.Warn("Trouter signaled mid-session message_loss; resyncing conversations")
		}

		if c.isMessageLossAborted(ctx) {
			return
		}

		c.resyncAfterMessageLoss(ctx, curSess)

		if c.isMessageLossAborted(ctx) {
			return
		}

		var hasPending bool

		curSess, delay, hasPending = c.takePendingMessageLoss()
		if !hasPending {
			released = true

			return
		}

		deferred = true
	}
}

func (c *Client) takePendingMessageLoss() (*trouterSession, time.Duration, bool) {
	c.msgLossMu.Lock()
	defer c.msgLossMu.Unlock()

	if !c.msgLossPending {
		c.msgLossResyncing = false
		c.msgLossPendingSess = nil

		return nil, 0, false
	}

	nextSess := c.msgLossPendingSess
	c.msgLossPending = false
	c.msgLossPendingSess = nil

	delay := c.remainingMessageLossCooldownLocked(c.watchdogNow())

	return nextSess, delay, true
}

func (c *Client) isMessageLossAborted(ctx context.Context) bool {
	return ctx.Err() != nil || c.loggedOut.Load() || c.sessionExpired.Load()
}

func (c *Client) resyncAfterMessageLoss(ctx context.Context, sess *trouterSession) {
	const maxAttempts = 3

	var err error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		err = c.UpdateChannels(ctx)
		if err == nil {
			break
		}

		if errors.Is(err, ErrAuthExpired) {
			c.handleSessionExpired(err)

			return
		}

		if c.isMessageLossAborted(ctx) {
			return
		}

		c.logger.Warnf("Trouter message_loss resync: updating channels failed %d/%d: %v", attempt, maxAttempts, c.redactErr(err))

		if attempt == maxAttempts {
			break
		}

		if sleepContext(ctx, c.messageLossRetryDelay(attempt)) != nil {
			return
		}
	}

	if err != nil || c.isMessageLossAborted(ctx) {
		return
	}

	if sess != nil && sess.wsConn != nil && !c.isCurrentWS(sess.wsConn) && !sess.handedOff.Load() {
		return
	}

	if c.OnWsConnect != nil {
		go c.OnWsConnect()
	}
}

func (c *Client) dispatchTrouterBody(headers map[string]any, rawBody json.RawMessage) {
	bodyBytes := unwrapTrouterBody(headers, rawBody)
	if len(bodyBytes) == 0 {
		return
	}

	var payload trouterBodyPayload

	err := json.Unmarshal(bodyBytes, &payload)
	if err != nil {
		if c.debugEnabled() {
			c.logger.Debugf("Failed to decode trouter body JSON: %v", c.redactErr(err))
		}

		return
	}

	if payload.CP != "" {
		decoded, decErr := decodeGzipBase64(payload.CP)
		if decErr == nil {
			c.dispatchTrouterBody(nil, decoded)

			return
		}
	}

	if payload.GP != "" {
		decoded, decErr := base64.StdEncoding.DecodeString(payload.GP)
		if decErr == nil {
			c.dispatchTrouterBody(nil, decoded)

			return
		}
	}

	if len(payload.EventMessages) > 0 {
		for i := range payload.EventMessages {
			c.handleTrouterEvent(&payload.EventMessages[i])
		}

		return
	}

	if payload.ResourceType != "" && len(payload.Resource) > 0 {
		c.handleTrouterEvent(&trouterEventMessage{
			Type:         payload.Type,
			ResourceType: payload.ResourceType,
			Resource:     payload.Resource,
		})
	}
}

func unwrapTrouterBody(headers map[string]any, rawBody json.RawMessage) []byte {
	bodyBytes := rawBody

	// Trouter frequently encodes the inner body as a JSON-escaped string.
	if len(rawBody) > 0 && rawBody[0] == '"' {
		var unquoted string

		err := json.Unmarshal(rawBody, &unquoted)
		if err != nil {
			return nil
		}

		bodyBytes = []byte(unquoted)
	}

	if hasGzipContentEncoding(headers) {
		decoded, err := decodeGzipBase64(string(bodyBytes))
		if err != nil {
			return nil
		}

		return decoded
	}

	return bodyBytes
}

func hasGzipContentEncoding(headers map[string]any) bool {
	for k, v := range headers {
		if !strings.EqualFold(k, "X-Microsoft-Skype-Content-Encoding") {
			continue
		}

		if s, ok := v.(string); ok && strings.EqualFold(s, "gzip") {
			return true
		}
	}

	return false
}

func decodeGzipBase64(encoded string) ([]byte, error) {
	compressed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}

	gr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}

	defer gr.Close()

	return io.ReadAll(io.LimitReader(gr, maxAPIResponseSize))
}

func (c *Client) handleTrouterEvent(ev *trouterEventMessage) {
	c.trouterEventMu.Lock()
	defer c.trouterEventMu.Unlock()

	switch ev.ResourceType {
	case "NewMessage", "MessageUpdate":
		c.handleTrouterChatEvent(ev.ResourceType, ev.Resource)
	case "ConversationUpdate", "ThreadUpdate":
		c.handleTrouterConversationUpdate(ev.Resource)
	case "UserPresence":
		c.handleTrouterPresenceEvent(ev.Resource)
	default:
		c.logger.Tracef("Ignoring unhandled trouter resourceType=%q", ev.ResourceType)
	}
}

func (c *Client) handleTrouterChatEvent(resourceType string, resource json.RawMessage) {
	var raw rawChatMessage

	err := json.Unmarshal(resource, &raw)
	if err != nil {
		return
	}

	convID, _ := splitConversationAndRoot(raw.ConversationID, raw.ConversationLink, "")
	if isInternalPseudoConversation(convID) {
		return
	}

	fromMRI := extractMRIFromURL(raw.From)

	switch raw.MessageType {
	case "Control/Typing":
		c.emitMessage(&Message{
			Type:      EventTyping,
			Channel:   convID,
			UserID:    fromMRI,
			Username:  raw.IMDisplayName,
			Timestamp: time.Now(),
		})

		return
	case "Control/ClearTyping", "Control/LiveState":
		c.emitMessage(&Message{
			Type:      EventClearTyping,
			Channel:   convID,
			UserID:    fromMRI,
			Username:  raw.IMDisplayName,
			Timestamp: time.Now(),
		})

		return
	case "ThreadActivity/TopicUpdate", "ThreadActivity/AddMember", "ThreadActivity/DeleteMember":
		c.handleThreadActivity(convID, fromMRI, &raw)

		return
	}

	if strings.HasPrefix(raw.MessageType, "Control/") || strings.HasPrefix(raw.MessageType, "ThreadActivity/") {
		return
	}

	c.dispatchChatMessageEvent(resourceType, &raw)
}

func (c *Client) dispatchChatMessageEvent(resourceType string, raw *rawChatMessage) {
	convID, _ := splitConversationAndRoot(raw.ConversationID, raw.ConversationLink, "")
	key := msgCacheKey(convID, raw.ID)

	var (
		prevEmotions map[string][]ReactionUser
		hadEmotions  bool
		prevPost     *ChatMessage
		hadPost      bool
	)

	if key != "" {
		prevEmotions, hadEmotions = c.emotionCache.Get(key)
		prevPost, hadPost = c.postCache.Get(key)
	}

	msg := c.parseRawChatMessage(raw, "")
	if msg == nil {
		return
	}

	teamID := ""
	if ch := c.GetChannel(msg.ConversationID); ch != nil {
		teamID = ch.TeamID
	}

	ts := time.UnixMilli(msg.CreateAt)
	if msg.CreateAt == 0 {
		ts = time.Now()
	}

	if msg.DeleteAt > 0 {
		if hadPost && prevPost != nil {
			enrichDeletedChatMessage(msg, prevPost)
		}

		c.emitChatEvent(EventPostDeleted, teamID, msg, time.UnixMilli(msg.DeleteAt))

		return
	}

	if resourceType == "MessageUpdate" {
		emittedReactions := c.emitEmotionDiffs(msg, teamID, prevEmotions, hadEmotions)
		if !shouldEmitPostEdited(msg, prevPost, hadPost, emittedReactions) {
			return
		}

		c.emitChatEvent(EventPostEdited, teamID, msg, ts)

		return
	}

	c.emitChatEvent(EventPosted, teamID, msg, ts)
}

func enrichDeletedChatMessage(msg, prev *ChatMessage) {
	if msg.ContentText == "" {
		msg.ContentText = prev.ContentText
	}

	if msg.ContentHTML == "" {
		msg.ContentHTML = prev.ContentHTML
	}

	if msg.FromMRI == "" {
		msg.FromMRI = prev.FromMRI
	}

	if msg.DisplayName == "" {
		msg.DisplayName = prev.DisplayName
	}

	if msg.RootMessageID == "" {
		msg.RootMessageID = prev.RootMessageID
	}

	if msg.CreateAt == 0 {
		msg.CreateAt = prev.CreateAt
	}
}

func shouldEmitPostEdited(msg, prev *ChatMessage, hadPrev, emittedReactions bool) bool {
	if hadPrev && prev != nil {
		return msg.ContentHTML != prev.ContentHTML || (msg.EditAt > 0 && msg.EditAt != prev.EditAt)
	}

	return !emittedReactions && msg.EditAt > 0
}

func emittedPostedKey(msg *ChatMessage) string {
	if msg == nil || msg.ID == "" {
		return ""
	}

	return msg.ConversationID + "\x00" + msg.ID
}

func (c *Client) isPostedEmitted(msg *ChatMessage) bool {
	if c.emittedPosted == nil {
		return false
	}

	key := emittedPostedKey(msg)

	return key != "" && c.emittedPosted.Contains(key)
}

func (c *Client) recordPostedEmitted(msg *ChatMessage) {
	if c.emittedPosted == nil {
		return
	}

	if key := emittedPostedKey(msg); key != "" {
		c.emittedPosted.Add(key, struct{}{})
	}
}

func emittedEventKey(kind, convID, id string) string {
	baseConv, _ := splitMessageIDParam(convID)
	if kind == "" || baseConv == "" || id == "" {
		return ""
	}

	return kind + "\x00" + baseConv + "\x00" + id
}

func (c *Client) isEventEmitted(kind, convID, id string) bool {
	if c.emittedEvents == nil {
		return false
	}

	key := emittedEventKey(kind, convID, id)

	return key != "" && c.emittedEvents.Contains(key)
}

func (c *Client) recordEventEmitted(kind, convID, id string) {
	if c.emittedEvents == nil {
		return
	}

	if key := emittedEventKey(kind, convID, id); key != "" {
		c.emittedEvents.Add(key, struct{}{})
	}
}

func (c *Client) emitChatEvent(evType, teamID string, msg *ChatMessage, ts time.Time) {
	if evType == EventPosted && c.isPostedEmitted(msg) {
		return
	}

	if evType == EventPostDeleted && c.isEventEmitted(EventPostDeleted, msg.ConversationID, msg.ID) {
		return
	}

	emitted := c.emitMessage(&Message{
		Type:      evType,
		Channel:   msg.ConversationID,
		Team:      teamID,
		UserID:    msg.FromMRI,
		Username:  msg.DisplayName,
		Text:      msg.ContentText,
		Post:      msg,
		Timestamp: ts,
	})

	if emitted && evType == EventPosted {
		c.recordPostedEmitted(msg)
	}

	if emitted && evType == EventPostDeleted {
		c.recordEventEmitted(EventPostDeleted, msg.ConversationID, msg.ID)
	}
}

func (c *Client) emitEmotionDiffs(msg *ChatMessage, teamID string, prev map[string][]ReactionUser, hadPrev bool) bool {
	if !hadPrev {
		prev = nil
	}

	emitted := false

	for key, currUsers := range msg.Emotions {
		prevUsers := prev[key]
		for _, u := range currUsers {
			if !hasReactionUser(prevUsers, u.MRI) {
				emitted = true

				c.emitReactionEvent(EventReactionAdded, teamID, msg, key, u.MRI, true, u.Time)
			}
		}
	}

	for key, prevUsers := range prev {
		currUsers := msg.Emotions[key]
		for _, u := range prevUsers {
			if !hasReactionUser(currUsers, u.MRI) {
				emitted = true

				c.emitReactionEvent(EventReactionRemoved, teamID, msg, key, u.MRI, false, time.Now().UnixMilli())
			}
		}
	}

	if key := msgCacheKey(msg.ConversationID, msg.ID); key != "" {
		c.emotionCache.Add(key, msg.Emotions)
	}

	return emitted
}

func (c *Client) emitReactionEvent(evType, teamID string, msg *ChatMessage, key, userMRI string, added bool, ts int64) {
	c.emitMessage(&Message{
		Type:    evType,
		Channel: msg.ConversationID,
		Team:    teamID,
		UserID:  userMRI,
		Post:    msg,
		Reaction: &ReactionEvent{
			ConversationID: msg.ConversationID,
			MessageID:      msg.ID,
			RootMessageID:  msg.RootMessageID,
			UserMRI:        userMRI,
			Key:            key,
			Added:          added,
			Timestamp:      ts,
		},
		Timestamp: time.Now(),
	})
}

func hasReactionUser(users []ReactionUser, mri string) bool {
	for _, u := range users {
		if u.MRI == mri {
			return true
		}
	}

	return false
}

func (c *Client) handleThreadActivity(convID, fromMRI string, raw *rawChatMessage) {
	var (
		evType  string
		emitted bool
	)

	switch raw.MessageType {
	case "ThreadActivity/TopicUpdate":
		evType = EventChannelTopic
		if c.isEventEmitted(evType, convID, raw.ID) {
			return
		}

		emitted = c.handleTopicActivity(convID, fromMRI, raw.Content)
	case "ThreadActivity/AddMember":
		evType = EventMemberAdded
		if c.isEventEmitted(evType, convID, raw.ID) {
			return
		}

		emitted = c.handleMemberActivity(convID, fromMRI, raw.Content, true)
	case "ThreadActivity/DeleteMember":
		evType = EventMemberRemoved
		if c.isEventEmitted(evType, convID, raw.ID) {
			return
		}

		emitted = c.handleMemberActivity(convID, fromMRI, raw.Content, false)
	default:
		return
	}

	if emitted {
		c.recordEventEmitted(evType, convID, raw.ID)
	}
}

func (c *Client) handleTopicActivity(convID, fromMRI, content string) bool {
	topic := stdhtml.UnescapeString(extractXMLTagValue(content, "value"))

	c.Users.mu.Lock()
	if conv, ok := c.Users.conversations[convID]; ok {
		conv.Topic = topic
		if conv.Type != ConversationChannel {
			conv.DisplayName = topic
		}
	}
	c.Users.mu.Unlock()

	return c.emitMessage(&Message{
		Type:      EventChannelTopic,
		Channel:   convID,
		UserID:    fromMRI,
		Topic:     topic,
		Text:      topic,
		Timestamp: time.Now(),
	})
}

func (c *Client) selfUserMRI() string {
	if me := c.Me(); me != nil && me.MRI != "" {
		return me.MRI
	}

	return c.TokenState().UserMRI
}

func (c *Client) applyMemberActivityLocked(convID string, targets []string, myMRI string, added bool) {
	if !added && myMRI != "" && slices.Contains(targets, myMRI) {
		c.removeConversationLocked(convID)

		return
	}

	c.updateMemberMapsLocked(convID, targets, added)

	if added && myMRI != "" && slices.Contains(targets, myMRI) {
		c.Users.joinedChannels[convID] = struct{}{}
	}

	c.updateConversationMembersLocked(convID, targets, added)
}

func (c *Client) updateMemberMapsLocked(convID string, targets []string, added bool) {
	set, ok := c.Users.channelMembers[convID]
	if !ok && added {
		set = make(map[string]struct{}, len(targets))
		c.Users.channelMembers[convID] = set
	}

	admins := c.Users.channelAdmins[convID]

	for _, mri := range targets {
		if added {
			set[mri] = struct{}{}

			continue
		}

		if ok {
			delete(set, mri)
		}

		if admins != nil {
			delete(admins, mri)
		}
	}
}

func (c *Client) updateConversationMembersLocked(convID string, targets []string, added bool) {
	conv, convOK := c.Users.conversations[convID]
	if !convOK {
		return
	}

	if added {
		for _, mri := range targets {
			if !slices.Contains(conv.Members, mri) {
				conv.Members = append(conv.Members, mri)
			}
		}

		return
	}

	conv.Members = slices.DeleteFunc(conv.Members, func(m string) bool {
		return slices.Contains(targets, m)
	})
}

func (c *Client) handleMemberActivity(convID, fromMRI, content string, added bool) bool {
	rawTargets := extractAllXMLTagValues(content, "target")
	targets := make([]string, 0, len(rawTargets))

	for _, mri := range rawTargets {
		if isUserMRI(mri) {
			targets = append(targets, mri)
		}
	}

	if len(targets) == 0 {
		return false
	}

	myMRI := c.selfUserMRI()

	c.Users.mu.Lock()
	c.applyMemberActivityLocked(convID, targets, myMRI, added)
	c.Users.mu.Unlock()

	evType := EventMemberRemoved
	if added {
		evType = EventMemberAdded
	}

	return c.emitMessage(&Message{
		Type:      evType,
		Channel:   convID,
		UserID:    fromMRI,
		Members:   targets,
		Timestamp: time.Now(),
	})
}

func isDirectConversationID(convID string) bool {
	return convID == selfNotesConvID || strings.HasSuffix(convID, teamsDMUnqSuffix)
}

func (c *Client) applyConversationUpdateLocked(upd *trouterConvUpdate) bool {
	if horizon := parseConsumptionHorizon(upd.Properties.ConsumptionHorizon); horizon > 0 {
		c.Users.channelLastViewedAt[upd.ID] = horizon

		if conv, ok := c.Users.conversations[upd.ID]; ok {
			conv.LastViewedAt = horizon
		}
	}

	conv, ok := c.Users.conversations[upd.ID]
	if !ok {
		return upd.ThreadProperties.Topic != "" && !isDirectConversationID(upd.ID)
	}

	isDM := conv.Type == ConversationDM || conv.Type == ConversationSelfNote
	if isDM || upd.ThreadProperties.Topic == "" || upd.ThreadProperties.Topic == conv.Topic {
		return false
	}

	conv.Topic = upd.ThreadProperties.Topic
	if conv.Type != ConversationChannel {
		conv.DisplayName = upd.ThreadProperties.Topic
	}

	return true
}

func (c *Client) handleTrouterConversationUpdate(resource json.RawMessage) {
	var upd trouterConvUpdate

	err := json.Unmarshal(resource, &upd)
	if err != nil || upd.ID == "" {
		return
	}

	c.Users.mu.Lock()
	shouldEmit := c.applyConversationUpdateLocked(&upd)
	c.Users.mu.Unlock()

	if !shouldEmit {
		return
	}

	c.emitMessage(&Message{
		Type:      EventConversationUpdate,
		Channel:   upd.ID,
		Topic:     upd.ThreadProperties.Topic,
		Timestamp: time.Now(),
	})
}

func (c *Client) handleTrouterPresenceEvent(resource json.RawMessage) {
	var entry rawPresenceEntry

	err := json.Unmarshal(resource, &entry)
	if err != nil || entry.MRI == "" {
		return
	}

	now := time.Now().Unix()
	note, noteExpiry := entry.statusNote()
	lastActive := entry.lastActiveAt()

	var verifiedAt int64
	if lastActive > 0 {
		verifiedAt = now
	}

	p := &Presence{
		MRI:                 entry.MRI,
		Availability:        entry.Presence.Availability,
		Activity:            entry.Presence.Activity,
		StatusNote:          note,
		StatusNoteExpiresAt: noteExpiry,
		LastActiveAt:        lastActive,
		UpdatedAt:           now,
		VerifiedAt:          verifiedAt,
	}

	c.Users.mu.Lock()
	c.Users.presences[p.MRI] = p
	c.Users.mu.Unlock()

	c.emitMessage(&Message{
		Type:      EventPresenceChange,
		UserID:    p.MRI,
		Text:      MapAvailabilityToStatus(p.Availability),
		Presence:  p,
		Timestamp: time.Now(),
	})
}

func (c *Client) runPollWindow(ctx context.Context, window time.Duration) {
	deadline := time.Now().Add(window)
	ticker := time.NewTicker(trouterPollInterval)

	defer ticker.Stop()

	for time.Now().Before(deadline) {
		c.pollConversationsDelta(ctx)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *Client) pollConversationsDelta(ctx context.Context) {
	prevLastPost := make(map[string]int64)
	for _, ch := range c.GetChannels() {
		prevLastPost[ch.ID] = ch.LastPostAt
	}

	err := c.UpdateChannels(ctx)
	if err != nil {
		if c.debugEnabled() {
			c.logger.Debugf("Poll fallback UpdateChannels failed: %v", c.redactErr(err))
		}

		return
	}

	for _, ch := range c.GetChannels() {
		prev := prevLastPost[ch.ID]
		if ch.LastPostAt <= prev || prev == 0 {
			continue
		}

		msgs, fetchErr := c.GetMessagesSince(ctx, ch.ID, prev)
		if fetchErr != nil {
			continue
		}

		for _, msg := range msgs {
			c.emitChatEvent(EventPosted, ch.TeamID, msg, time.UnixMilli(msg.CreateAt))
		}
	}
}

func (c *Client) writeWSFrame(conn *websocket.Conn, frame string) error {
	c.wsWriteMu.Lock()
	defer c.wsWriteMu.Unlock()

	_ = conn.SetWriteDeadline(time.Now().Add(trouterWriteTimeout))

	return conn.WriteMessage(websocket.TextMessage, []byte(frame))
}

func (c *Client) closeActiveWS() {
	c.closeWS(nil)
}

func (c *Client) closeSessionWS(sess *trouterSession, cause error) bool {
	if sess == nil || sess.wsConn == nil {
		return false
	}

	c.wsMu.Lock()
	conn := c.wsConn

	if conn == nil || conn != sess.wsConn {
		c.wsMu.Unlock()

		return false
	}

	if cause != nil {
		sess.closeCause.CompareAndSwap(nil, &cause)
	}

	c.wsConn = nil
	c.activeSess = nil
	c.wsConnected.Store(false)
	c.wsMu.Unlock()

	c.failWsPingWaitersFor(conn, errTrouterClosed)

	_ = conn.Close()

	return true
}

func (c *Client) closeWS(target *websocket.Conn) {
	c.wsMu.Lock()
	conn := c.wsConn

	if target != nil && conn != target {
		c.wsMu.Unlock()

		return
	}

	c.wsConn = nil
	c.activeSess = nil
	c.wsConnected.Store(false)
	c.wsMu.Unlock()

	if target == nil {
		c.failWsPingWaitersFor(nil, errTrouterClosed)
	} else {
		c.failWsPingWaitersFor(conn, errTrouterClosed)
	}

	if conn != nil {
		_ = conn.Close()
	}
}

// WsPing sends a live Socket.IO ping frame over the active Trouter WebSocket
// and waits for the matching ack frame (or context cancellation / disconnect).
func (c *Client) WsPing(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	c.wsMu.RLock()
	conn := c.wsConn
	c.wsMu.RUnlock()

	if conn == nil || !c.wsConnected.Load() || c.sessionExpired.Load() {
		return errors.New("msteamsclient: websocket not connected")
	}

	seq := strconv.FormatUint(c.wsPingSeq.Add(1), 10)
	ch := make(chan error, 1)

	c.wsPingMu.Lock()
	if c.wsPingWaiters == nil {
		c.wsPingWaiters = make(map[string]wsPingWaiter)
	}

	c.wsPingWaiters[seq] = wsPingWaiter{conn: conn, ch: ch}
	c.wsPingMu.Unlock()

	cleanup := func() {
		c.wsPingMu.Lock()
		delete(c.wsPingWaiters, seq)
		c.wsPingMu.Unlock()
	}

	// Re-check after registering waiter so a concurrent closeWS/claimSuspendWS
	// cannot slip between the initial check and waiter registration.
	if !c.isCurrentWS(conn) {
		cleanup()

		return errors.New("msteamsclient: websocket not connected")
	}

	start := time.Now()
	pingFrame := fmt.Sprintf(`5:%s+::{"name":"ping"}`, seq)

	err := c.writeWSFrame(conn, pingFrame)
	if err != nil {
		cleanup()

		return err
	}

	select {
	case pingErr := <-ch:
		if pingErr == nil && c.apiLogger != nil {
			c.apiLogger.Warnf("WsPing (%s)", time.Since(start).Round(time.Millisecond))
		}

		return pingErr
	case <-ctx.Done():
		cleanup()

		return ctx.Err()
	}
}

func (c *Client) resolveWsPing(ackData string) {
	ackID := ackData
	if before, _, ok := strings.Cut(ackData, "+"); ok {
		ackID = before
	}

	if ackID == "" {
		return
	}

	c.wsPingMu.Lock()

	w, ok := c.wsPingWaiters[ackID]
	if ok {
		delete(c.wsPingWaiters, ackID)
	}

	c.wsPingMu.Unlock()

	if ok {
		select {
		case w.ch <- nil:
		default:
		}
	}
}

func (c *Client) failWsPingWaitersFor(conn *websocket.Conn, err error) {
	c.wsPingMu.Lock()

	var toFail []chan error

	if conn == nil {
		toFail = make([]chan error, 0, len(c.wsPingWaiters))
		for _, w := range c.wsPingWaiters {
			toFail = append(toFail, w.ch)
		}

		c.wsPingWaiters = make(map[string]wsPingWaiter)
	} else {
		for seq, w := range c.wsPingWaiters {
			if w.conn == conn {
				toFail = append(toFail, w.ch)

				delete(c.wsPingWaiters, seq)
			}
		}
	}

	c.wsPingMu.Unlock()

	for _, ch := range toFail {
		select {
		case ch <- err:
		default:
		}
	}
}

func (c *Client) isCurrentWS(conn *websocket.Conn) bool {
	c.wsMu.Lock()
	defer c.wsMu.Unlock()

	return c.wsConn == conn
}

func (c *Client) notifyWsConnected(sessionCtx context.Context, conn *websocket.Conn, reconnecting bool, resyncPending *atomic.Bool) {
	c.emitMessage(&Message{
		Type:      EventConnected,
		Timestamp: time.Now(),
	})

	if reconnecting {
		c.wg.Go(func() {
			if resyncPending != nil {
				defer resyncPending.Store(false)
			}

			c.resyncAfterReconnect(sessionCtx, conn)
		})

		return
	}

	// Do not track user-supplied callbacks in c.wg so Logout() cannot deadlock
	// if OnWsConnect waits on caller session teardown.
	if c.OnWsConnect != nil {
		go c.OnWsConnect()
	}
}

func (c *Client) flushChannelMemberCacheOnReconnect() bool {
	discNs := c.disconnectedAt.Load()

	var offlineDur time.Duration
	if discNs > 0 {
		offlineDur = time.Since(time.Unix(0, discNs))
	} else if c.Users != nil {
		if lastUpd := c.Users.lastUpdated.Load(); lastUpd > 0 {
			offlineDur = time.Since(time.Unix(lastUpd, 0))
		}
	}

	cutoff := c.cacheClearCutoff()
	forceSync := c.forceSyncOnReconnect()

	switch {
	case forceSync && offlineDur >= cutoff:
		c.logger.Info("Trouter reconnect: flushing channel member/admin cache to ensure state consistency")
		c.invalidateChannelMembersCache()

		return true
	case offlineDur >= cutoff:
		c.logger.Debug("Trouter reconnect: skipping channel member/admin cache flush (ForceSyncOnReconnect is disabled)")
	default:
		c.logger.Debugf("Trouter reconnect: preserving channel member/admin cache (offline for only %v)", offlineDur.Round(time.Second))
	}

	return false
}

// resyncAfterReconnect refreshes conversations (updating LastPostAt and
// discovering newly created chats/channels) before invoking OnWsConnect,
// matching matterclient.resyncAfterWsReconnect so history replay does not skip
// channels with stale LastPostAt timestamps.
func (c *Client) resyncAfterReconnect(sessionCtx context.Context, conn *websocket.Conn) {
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

		c.logger.Warnf("Trouter reconnect: updating channels failed %d/%d: %v", attempt, maxAttempts, c.redactErr(err))

		if attempt == maxAttempts {
			break
		}

		if sleepContext(sessionCtx, time.Duration(attempt)*2*time.Second) != nil {
			return
		}
	}

	if err != nil {
		if sessionCtx.Err() != nil || !c.isCurrentWS(conn) {
			return
		}

		c.logger.Warn("Trouter reconnect: channel refresh failed, reconnecting stream")
		c.Reconnect()

		return
	}

	if sessionCtx.Err() != nil || !c.clearDisconnectedIfCurrentWS(conn) {
		return
	}

	if c.OnWsConnect != nil {
		go c.OnWsConnect()
	}
}

func (c *Client) clearDisconnectedIfCurrentWS(conn *websocket.Conn) bool {
	c.wsMu.Lock()
	defer c.wsMu.Unlock()

	if c.wsConn != conn {
		return false
	}

	c.disconnectedAt.Store(0)

	return true
}

func (c *Client) notifyWsDisconnected(err error) {
	c.emitMessage(&Message{
		Type:      EventDisconnected,
		Err:       err,
		Timestamp: time.Now(),
	})

	if c.OnWsDisconnect != nil {
		c.OnWsDisconnect(err)
	}
}

func (c *Client) emitMessage(msg *Message) bool {
	if msg == nil {
		return false
	}

	select {
	case c.MessageChan <- msg:
		return true
	default:
		if msg.Type != EventTyping && msg.Type != EventClearTyping && c.warnEnabled() {
			c.logger.Warnf("MessageChan full, dropping %s event for %s", msg.Type, c.redactChannelID(msg.Channel))
		}

		return false
	}
}

func extractXMLTagValue(xmlStr, tag string) string {
	openTag := "<" + tag + ">"
	closeTag := "</" + tag + ">"

	_, after, ok := strings.Cut(xmlStr, openTag)
	if !ok {
		return ""
	}

	val, _, ok := strings.Cut(after, closeTag)
	if !ok {
		return ""
	}

	return strings.TrimSpace(val)
}

func extractAllXMLTagValues(xmlStr, tag string) []string {
	openTag := "<" + tag + ">"
	closeTag := "</" + tag + ">"

	var out []string

	rest := xmlStr
	for {
		_, after, ok := strings.Cut(rest, openTag)
		if !ok {
			break
		}

		val, tail, ok := strings.Cut(after, closeTag)
		if !ok {
			break
		}

		val = strings.TrimSpace(val)
		if val != "" {
			out = append(out, val)
		}

		rest = tail
	}

	return out
}

func randomUUID() string {
	var buf [16]byte

	_, _ = rand.Read(buf[:])

	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80

	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(buf[0:4]),
		hex.EncodeToString(buf[4:6]),
		hex.EncodeToString(buf[6:8]),
		hex.EncodeToString(buf[8:10]),
		hex.EncodeToString(buf[10:16]),
	)
}

func parseTTLSeconds(raw json.RawMessage) time.Duration {
	if len(raw) == 0 {
		return 0
	}

	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)

	secs, err := strconv.Atoi(s)
	if err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}

	return 0
}
