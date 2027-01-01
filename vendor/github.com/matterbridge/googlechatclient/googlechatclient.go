// Package googlechatclient is a small Google Chat client library used by
// matterircd (and usable by matterbridge), modeled on matterclient.
package googlechatclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/sirupsen/logrus"
)

const (
	defaultUserAgent            = "googlechatclient/0.0"
	defaultHTTPTimeout          = 30 * time.Second
	defaultDialTimeout          = 10 * time.Second
	apiResponseHeaderTimeout    = 20 * time.Second
	streamResponseHeaderTimeout = 90 * time.Second
	http2SendPingTimeout        = 45 * time.Second
	http2PingTimeout            = 15 * time.Second
	maxAPIResponseSize          = 16 << 20 // 16 MiB
	maxAPIRetries               = 10
	defaultRateLimitWait        = 3 * time.Second
	maxRateLimitWaitSecs        = 300
	cappedRateLimitWait         = 5 * time.Second
	postCacheSize               = 2000
	reactionCacheSize           = 2000
	sentCacheSize               = 256
	emittedPostedCacheSize      = 2000
	messageChanCap              = 100
)

// UsersCache holds cached users, conversations, memberships, and presence data.
// Its structure mirrors matterclient.UsersCache and msteamsclient.UsersCache so
// lock scopes stay separate from streaming and authentication state.
type UsersCache struct {
	mu                  sync.RWMutex
	users               map[string]*User
	conversations       map[string]*Conversation
	dmGroupIDs          map[string]struct{}
	channelMembers      map[string]map[string]struct{}
	channelAdmins       map[string]map[string]struct{}
	joinedChannels      map[string]struct{}
	membersSynced       map[string]struct{}
	channelLastViewedAt map[string]int64
	presences           map[string]*Presence
	presenceFetched     map[string]int64
	lastActivity        map[string]int64
	lastUpdated         atomic.Int64
}

func newUsersCache() *UsersCache {
	return &UsersCache{
		users:               make(map[string]*User),
		conversations:       make(map[string]*Conversation),
		dmGroupIDs:          make(map[string]struct{}),
		channelMembers:      make(map[string]map[string]struct{}),
		channelAdmins:       make(map[string]map[string]struct{}),
		joinedChannels:      make(map[string]struct{}),
		membersSynced:       make(map[string]struct{}),
		channelLastViewedAt: make(map[string]int64),
		presences:           make(map[string]*Presence),
		presenceFetched:     make(map[string]int64),
		lastActivity:        make(map[string]int64),
	}
}

// Client is a Google Chat client mirroring matterclient's API and lifecycle.
type Client struct {
	sync.RWMutex

	cred Credentials

	User        *User
	Users       *UsersCache
	MessageChan chan *Message

	// Lifecycle & persistence hooks (matching matterclient/msteamsclient callbacks).
	OnWsConnect           func()
	OnWsDisconnect        func(err error)
	OnChannelNameResolved func(channelID, name string)
	OnTokenUpdate         func(state TokenState)
	OnAuthPrompt          func(prompt AuthPrompt)
	ResolveMention        func(token string) (userID, displayName string)
	FormatFontColor       func(rgbHex string) (openDelim, closeDelim string)

	ForceSyncOnReconnect bool
	CacheClearCutoff     time.Duration
	PollFallback         bool
	DisableStream        bool
	UserAgent            string
	Timeout              int

	//nolint:containedctx // Tied to the lifecycle of the persistent client session, matching matterclient.
	Ctx         context.Context
	loginCancel context.CancelFunc
	wg          sync.WaitGroup

	connected               atomic.Bool
	aborted                 atomic.Bool
	sessionExpired          atomic.Bool
	wsConnected             atomic.Bool
	disconnectNotified      atomic.Bool
	initialSyncLogged       atomic.Bool
	cookieRotateWarned      atomic.Bool
	consecutiveAuthFailures atomic.Int32
	lastWsActivity          atomic.Int64
	disconnectedAt          atomic.Int64
	watchdogClock           func() time.Time
	apiReqSeq               atomic.Int64

	// Lock ordering: reauthMu -> tokenNotifyMu -> authMu. Never hold authMu or Client.RWMutex across I/O.
	reauthMu                   sync.Mutex
	lastReauth                 time.Time
	tokenNotifyMu              sync.Mutex
	lastNotifiedTokenSeq       uint64
	authMu                     sync.RWMutex
	tokenStateSeq              uint64
	lastCookieRotate           time.Time
	tokenState                 TokenState
	cachedChatCookieHeader     string
	cachedAccountsCookieHeader string
	chatCookieHeaderReady      bool
	accountsCookieHeaderReady  bool
	boqAT                      string
	boqSID                     string
	boqBL                      string
	apiKey                     string
	apiKeys                    []string

	// streamMu guards the active WebChannel session and HTTP cancel func so
	// Reconnect/Logout and dynamic group subscriptions operate safely without blocking.
	streamMu     sync.Mutex
	streamCancel context.CancelFunc
	activeSess   *webChannelSession

	apiTransport    *http.Transport
	streamTransport *http.Transport
	httpClient      *http.Client
	streamClient    *http.Client
	apiStats        apiStatsCounters

	postCache          *lru.Cache[string, *ChatMessage]
	reactionCache      *lru.Cache[string, map[string][]ReactionUser]
	sentCache          *lru.Cache[string, struct{}]
	emittedPostedCache *lru.Cache[string, struct{}]

	typingLock     sync.Mutex
	lastTypingSent map[string]time.Time

	memberSyncMu       sync.Mutex
	memberSyncInFlight map[string]*memberSyncCall

	logger        *logrus.Entry
	rootLogger    *logrus.Logger
	apiLogger     *logrus.Entry
	rootAPILogger *logrus.Logger
}

// New creates a new Google Chat client configured with cred.
func New(cred Credentials) *Client {
	rootLogger, rootAPILogger := newLoggers()
	logger := rootLogger.WithFields(logrus.Fields{"prefix": "googlechatclient"})
	apiLogger := rootAPILogger.WithFields(logrus.Fields{"prefix": "googlechatclient: API"})

	postCache, _ := lru.New[string, *ChatMessage](postCacheSize)
	reactionCache, _ := lru.New[string, map[string][]ReactionUser](reactionCacheSize)
	sentCache, _ := lru.New[string, struct{}](sentCacheSize)
	emittedPostedCache, _ := lru.New[string, struct{}](emittedPostedCacheSize)

	c := &Client{
		cred:               cred,
		Users:              newUsersCache(),
		MessageChan:        make(chan *Message, messageChanCap),
		CacheClearCutoff:   15 * time.Minute,
		UserAgent:          defaultUserAgent,
		postCache:          postCache,
		reactionCache:      reactionCache,
		sentCache:          sentCache,
		emittedPostedCache: emittedPostedCache,
		lastTypingSent:     make(map[string]time.Time),
		rootLogger:         rootLogger,
		logger:             logger,
		rootAPILogger:      rootAPILogger,
		apiLogger:          apiLogger,
	}

	c.initHTTPClients()

	return c
}

func (c *Client) initHTTPClients() {
	timeout := defaultHTTPTimeout
	if c.Timeout > 0 {
		timeout = time.Duration(c.Timeout) * time.Second
	}

	c.apiTransport = c.newBaseTransport(apiResponseHeaderTimeout)
	c.streamTransport = c.newBaseTransport(streamResponseHeaderTimeout)

	c.httpClient = &http.Client{
		Timeout:   timeout,
		Transport: newAPILogTransport(c.apiTransport, c.apiLogger, &c.apiStats),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// WebChannel long-poll GET streams stay open indefinitely until server rollover or cancel,
	// isolated onto a separate transport pool so a wedged stream cannot stall API calls.
	c.streamClient = &http.Client{
		Timeout:   0,
		Transport: newAPILogTransport(c.streamTransport, c.apiLogger),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (c *Client) newBaseTransport(responseHeaderTimeout time.Duration) *http.Transport {
	t := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   defaultDialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       120 * time.Second,
		TLSHandshakeTimeout:   defaultDialTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: http2SendPingTimeout,
			PingTimeout:     http2PingTimeout,
		},
	}

	if c.cred.SkipTLSVerify {
		t.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec
	}

	return t
}

func (c *Client) closeIdleConnections() {
	if c.apiTransport != nil {
		c.apiTransport.CloseIdleConnections()
	}

	if c.streamTransport != nil {
		c.streamTransport.CloseIdleConnections()
	}
}

// SetLogAPICalls sets the log level for Google Chat API call logging.
// Accepted levels match matterclient: 'trace', 'debug', 'info', 'warn', 'error', 'fatal', 'panic'.
func (c *Client) SetLogAPICalls(level string) {
	l, err := logrus.ParseLevel(level)
	if err != nil {
		c.logger.Warnf("Failed to parse specified log-level '%s': %#v", level, err)
	} else {
		c.rootAPILogger.SetLevel(l)
	}
}

// SetLogLevel sets the log level for googlechatclient internal logging.
func (c *Client) SetLogLevel(level string) {
	l, err := logrus.ParseLevel(level)
	if err != nil {
		c.logger.Warnf("Failed to parse specified log-level '%s': %#v", level, err)
	} else {
		c.rootLogger.SetLevel(l)
	}
}

// Connected reports whether the client currently has an active session.
func (c *Client) Connected() bool {
	return c.connected.Load() && !c.sessionExpired.Load()
}

// WsConnected reports whether the real-time WebChannel stream is currently active.
func (c *Client) WsConnected() bool {
	return c.wsConnected.Load() && !c.sessionExpired.Load()
}

// Reconnect aborts the active WebChannel stream so the supervisor immediately
// establishes a fresh session.
func (c *Client) Reconnect() {
	c.cancelActiveStream()
}

// SetForceSyncOnReconnect updates ForceSyncOnReconnect safely for concurrent readers.
func (c *Client) SetForceSyncOnReconnect(enabled bool) {
	c.Lock()
	c.ForceSyncOnReconnect = enabled
	c.Unlock()
}

func (c *Client) forceSyncOnReconnect() bool {
	c.RLock()
	enabled := c.ForceSyncOnReconnect
	c.RUnlock()

	return enabled
}

// SetCacheClearCutoff updates CacheClearCutoff safely for concurrent readers.
func (c *Client) SetCacheClearCutoff(cutoff time.Duration) {
	c.Lock()
	c.CacheClearCutoff = cutoff
	c.Unlock()
}

func (c *Client) cacheClearCutoff() time.Duration {
	c.RLock()
	cutoff := c.CacheClearCutoff
	c.RUnlock()

	if cutoff < 0 {
		return 0
	}

	return cutoff
}

// SetPollFallback updates PollFallback safely for concurrent readers and
// restarts the active transport loop if the mode changed.
func (c *Client) SetPollFallback(enabled bool) {
	c.Lock()
	changed := c.PollFallback != enabled
	c.PollFallback = enabled
	c.Unlock()

	if changed {
		c.cancelActiveStream()
	}
}

func (c *Client) pollFallback() bool {
	c.RLock()
	enabled := c.PollFallback
	c.RUnlock()

	return enabled
}

// Me returns a copy of the currently authenticated user profile, or nil before login.
func (c *Client) Me() *User {
	c.RLock()
	defer c.RUnlock()

	if c.User == nil {
		return nil
	}

	cp := *c.User

	return &cp
}

// TokenState returns a snapshot of the current session cookies and XSRF state.
func (c *Client) TokenState() TokenState {
	state, _ := c.tokenStateWithSeq()

	return state
}

func (c *Client) tokenStateWithSeq() (TokenState, uint64) {
	c.authMu.RLock()
	defer c.authMu.RUnlock()

	cp := c.tokenState
	cp.Cookies = cloneStringMap(c.tokenState.Cookies)

	return cp, c.tokenStateSeq
}

// Login authenticates against Google Chat, syncs Spaces/DMs/users, and starts
// the background WebChannel real-time event loop.
func (c *Client) Login(ctx context.Context) error {
	c.aborted.Store(false)
	c.sessionExpired.Store(false)
	c.disconnectNotified.Store(false)
	c.cookieRotateWarned.Store(false)
	c.consecutiveAuthFailures.Store(0)
	c.disconnectedAt.Store(0)
	c.initHTTPClients()

	loginCtx, cancel := context.WithCancel(ctx)

	c.Lock()
	c.Ctx = loginCtx
	c.loginCancel = cancel
	c.Unlock()

	err := c.Authenticate(loginCtx)
	if err != nil {
		cancel()

		return err
	}

	c.initialSyncLogged.Store(false)
	c.logAccountIdentity()

	err = c.UpdateChannels(loginCtx)
	if err != nil {
		c.logger.Warnf("Initial channel sync failed: %v", err)
	}

	if c.sessionExpired.Load() {
		cancel()

		return ErrAuthExpired
	}

	if loginCtx.Err() != nil {
		cancel()

		return loginCtx.Err()
	}

	c.connected.Store(true)

	c.wg.Go(func() {
		c.runCookieRotation(loginCtx)
	})

	c.wg.Go(func() {
		c.maintainPresence(loginCtx)
	})

	if !c.DisableStream {
		c.startWebChannel(loginCtx)
	}

	return nil
}

func (c *Client) logAccountIdentity() {
	me := c.Me()
	if me == nil {
		return
	}

	switch {
	case me.OrganizationName != "":
		c.logger.Infof("found our organization %s (id: %s)", me.OrganizationName, me.OrganizationID)
	case me.Email != "":
		c.logger.Infof("found our account %s (id: %s)", me.Email, me.ID)
	default:
		c.logger.Infof("found our account (id: %s)", me.ID)
	}
}

// Logout terminates background goroutines and marks the client disconnected.
func (c *Client) Logout(_ context.Context) error {
	c.aborted.Store(true)
	c.connected.Store(false)
	c.wsConnected.Store(false)

	c.Lock()
	cancel := c.loginCancel
	c.loginCancel = nil
	c.Unlock()

	if cancel != nil {
		cancel()
	}

	c.cancelActiveStream()
	c.wg.Wait()

	return nil
}

// HttpPing verifies that the Google Chat REST/protobuf backend is reachable
// with the current session.
func (c *Client) HttpPing(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	if c.aborted.Load() {
		return errors.New("googlechatclient: not connected")
	}

	_, err := c.doProto(ctx, "get_self_user_status", encodeGetSelfUserStatusRequest())

	return err
}

// Ping verifies that the Google Chat backend is reachable with the current session.
func (c *Client) Ping(ctx context.Context) error {
	return c.HttpPing(ctx)
}

// IsAborted reports whether Logout has been called or ctx has been canceled.
func (c *Client) IsAborted(ctx context.Context) bool {
	if c.aborted.Load() {
		return true
	}

	return ctx != nil && ctx.Err() != nil
}

func sanitizeRequestError(err error) error {
	if err == nil {
		return nil
	}

	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.URL != "" {
		sanitized := *urlErr
		sanitized.URL = sanitizeURLString(urlErr.URL)

		return &sanitized
	}

	return err
}

func sanitizeURLString(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		if base, _, ok := strings.Cut(raw, "?"); ok {
			return base
		}

		return raw
	}

	u.RawQuery = ""
	u.Fragment = ""

	return u.String()
}

// HandleRatelimit sleeps for the duration requested by an HTTP 429 response,
// checking Retry-After first and falling back to X-RateLimit-Reset (mirroring matterclient).
func (c *Client) HandleRatelimit(ctx context.Context, name string, resp *http.Response) error {
	if resp == nil {
		return fmt.Errorf("googlechatclient: got a nil response from %s", name)
	}

	if resp.StatusCode != http.StatusTooManyRequests {
		return fmt.Errorf("googlechatclient: status code error: %d", resp.StatusCode)
	}

	waitSecs, hasHeader := parseRateLimitWaitSeconds(resp.Header)
	if !hasHeader {
		_, err := c.sleepWithContext(ctx, defaultRateLimitWait)

		return err
	}

	if waitSecs < 1 {
		waitSecs = 1
	}

	wait := time.Duration(waitSecs) * time.Second
	if waitSecs > maxRateLimitWaitSecs {
		c.logger.Warnf("Rate limit reset time (%d seconds) looks suspiciously long; capping sleep to %d seconds",
			waitSecs, int(cappedRateLimitWait/time.Second))
		wait = cappedRateLimitWait
	} else {
		c.logger.Warnf("Ratelimited on %s for %d seconds", name, waitSecs)
	}

	_, err := c.sleepWithContext(ctx, wait)

	return err
}

func isAuthRedirect(status int, header http.Header) bool {
	if status < http.StatusMultipleChoices || status >= http.StatusBadRequest || header == nil {
		return false
	}

	return strings.Contains(strings.ToLower(header.Get("Location")), "accounts.google.com")
}

func isAuthHTTPResponse(resp *http.Response) bool {
	if resp == nil {
		return false
	}

	return resp.StatusCode == http.StatusUnauthorized ||
		resp.StatusCode == http.StatusForbidden ||
		isAuthRedirect(resp.StatusCode, resp.Header)
}

// HandleRetry decides whether a failed API call should be retried, sleeping
// before returning true (mirroring matterclient.HandleRetry).
func (c *Client) HandleRetry(ctx context.Context, name string, err error, current, maxLimit int, resp *http.Response) (bool, error) {
	if c.IsAborted(ctx) {
		if ctx != nil && ctx.Err() != nil {
			return false, ctx.Err()
		}

		return false, context.Canceled
	}

	if current >= maxLimit {
		return false, nil
	}

	sleepDuration := time.Duration(current+1) * time.Second

	if resp == nil {
		c.logger.Warnf("Network error on %s (resp is nil, err: %v), backing off: %s (attempt %d/%d)",
			name, err, sleepDuration, current+1, maxLimit)

		return c.sleepWithContext(ctx, sleepDuration)
	}

	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		rlErr := c.HandleRatelimit(ctx, name, resp)
		if rlErr != nil && c.IsAborted(ctx) {
			return false, rlErr
		}

		return true, nil

	case isAuthHTTPResponse(resp):
		return c.handleUnauthorizedRetry(ctx, name, current, resp.StatusCode)

	case resp.StatusCode >= http.StatusInternalServerError:
		c.logger.Warnf("Transient error %d on %s, backing off: %s (attempt %d/%d)",
			resp.StatusCode, name, sleepDuration, current+1, maxLimit)

		return c.sleepWithContext(ctx, sleepDuration)

	case resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusInternalServerError:
		// Client errors (4xx) should not be retried unless 429 or 401/403 above.
		return false, nil

	default:
		return c.sleepWithContext(ctx, sleepDuration)
	}
}

func (c *Client) handleUnauthorizedRetry(ctx context.Context, name string, current, status int) (bool, error) {
	if current > 0 || c.IsAborted(ctx) {
		return false, nil
	}

	c.logger.Warnf("HTTP %d on %s, attempting session cookie/XSRF refresh", status, name)

	refreshErr := c.handleUnauthorized(ctx)
	if refreshErr != nil {
		c.logger.Errorf("Session refresh failed on %s: %v", name, refreshErr)

		if errors.Is(refreshErr, ErrAuthExpired) {
			return false, refreshErr
		}

		return false, nil
	}

	return true, nil
}

func (c *Client) doProto(ctx context.Context, endpoint string, reqBytes []byte) ([]byte, error) {
	return c.doProtoWithRetries(ctx, endpoint, reqBytes, maxAPIRetries)
}

// doProtoSingleAttempt performs a single protobuf RPC attempt with one-shot
// 401/403 session refresh, failing fast on transient errors for latency-sensitive
// paths such as on-demand WHOIS lookups.
func (c *Client) doProtoSingleAttempt(ctx context.Context, endpoint string, reqBytes []byte) ([]byte, error) {
	return c.doProtoWithRetries(ctx, endpoint, reqBytes, 0)
}

func (c *Client) retryAPICall(ctx context.Context, opName string, err error, attempt, maxRetries, status int, header http.Header) (bool, error) {
	if c.IsAborted(ctx) {
		if ctx != nil && ctx.Err() != nil {
			return false, ctx.Err()
		}

		return false, context.Canceled
	}

	var resp *http.Response
	if status > 0 {
		resp = &http.Response{
			StatusCode: status,
			Header:     header,
		}
	}

	if err == nil && isAuthHTTPResponse(resp) && attempt == 0 {
		return c.handleUnauthorizedRetry(ctx, opName, attempt, status)
	}

	return c.HandleRetry(ctx, opName, err, attempt, maxRetries, resp)
}

func (c *Client) doProtoWithRetries(ctx context.Context, endpoint string, reqBytes []byte, maxRetries int) ([]byte, error) {
	if c.sessionExpired.Load() {
		return nil, ErrAuthExpired
	}

	seq := c.apiReqSeq.Add(1)
	rawURL := fmt.Sprintf("%s/api/%s?c=%d&rt=b&alt=proto", c.chatBaseURL(), endpoint, seq)
	opName := "/api/" + endpoint

	for attempt := 0; ; attempt++ {
		respBytes, status, header, err := c.doProtoOnce(ctx, rawURL, reqBytes)
		if err == nil && status >= http.StatusOK && status < http.StatusMultipleChoices {
			return respBytes, nil
		}

		shouldRetry, retryErr := c.retryAPICall(ctx, opName, err, attempt, maxRetries, status, header)
		if retryErr != nil {
			return nil, retryErr
		}

		if shouldRetry {
			continue
		}

		if err != nil {
			return nil, err
		}

		if status > 0 {
			return nil, fmt.Errorf("googlechatclient: POST %s returned HTTP %d: %s", opName, status, truncateBody(respBytes))
		}

		return nil, fmt.Errorf("googlechatclient: POST %s failed with nil response", opName)
	}
}

func (c *Client) doProtoOnce(ctx context.Context, targetURL string, reqBytes []byte) ([]byte, int, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(reqBytes))
	if err != nil {
		return nil, 0, nil, err
	}

	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("X-Goog-Encode-Response-If-Executable", "base64")
	c.applyAuthHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, nil, sanitizeRequestError(err)
	}

	defer resp.Body.Close()

	c.absorbResponseCookies(resp.Cookies())

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseSize))
	if readErr != nil {
		return nil, resp.StatusCode, resp.Header, readErr
	}

	if resp.StatusCode < http.StatusBadRequest && strings.EqualFold(resp.Header.Get("X-Goog-Safety-Encoding"), "base64") {
		decoded, decErr := decodeBase64Flexible(body)
		if decErr == nil {
			body = decoded
		}
	}

	return body, resp.StatusCode, resp.Header, nil
}

func decodeBase64Flexible(raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}

	out, err := base64.StdEncoding.DecodeString(string(trimmed))
	if err == nil {
		return out, nil
	}

	return base64.RawStdEncoding.DecodeString(string(trimmed))
}

func parseRateLimitWaitSeconds(h http.Header) (int64, bool) {
	if raw := strings.TrimSpace(h.Get("Retry-After")); raw != "" {
		secs, err := strconv.ParseInt(raw, 10, 64)
		if err == nil {
			return secs, true
		}

		t, parseErr := http.ParseTime(raw)
		if parseErr == nil {
			return int64(time.Until(t).Seconds()), true
		}
	}

	if raw := strings.TrimSpace(h.Get("X-RateLimit-Reset")); raw != "" { //nolint:canonicalheader
		val, err := strconv.ParseInt(raw, 10, 64)
		if err == nil {
			if val > 1000000 {
				return val - time.Now().Unix(), true
			}

			return val, true
		}
	}

	return 0, false
}

func (c *Client) sleepWithContext(ctx context.Context, d time.Duration) (bool, error) {
	if c.IsAborted(ctx) {
		if ctx != nil && ctx.Err() != nil {
			return false, ctx.Err()
		}

		return false, context.Canceled
	}

	err := sleepContext(ctx, d)
	if err != nil {
		return false, err
	}

	if c.IsAborted(ctx) {
		return false, context.Canceled
	}

	return true, nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		if ctx != nil {
			return ctx.Err()
		}

		return nil
	}

	t := time.NewTimer(d)
	defer t.Stop()

	if ctx == nil {
		<-t.C

		return nil
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func truncateBody(b []byte) string {
	const maxLen = 240

	s := strings.TrimSpace(string(b))
	if isHTMLBody(s) {
		if title := extractHTMLTitle(s); title != "" {
			s = title
		} else {
			return "HTML error response"
		}
	}

	if len(s) > maxLen {
		return s[:maxLen] + "..."
	}

	return s
}

func isHTMLBody(s string) bool {
	return (len(s) >= 9 && strings.EqualFold(s[:9], "<!doctype")) ||
		(len(s) >= 5 && strings.EqualFold(s[:5], "<html"))
}

func extractHTMLTitle(s string) string {
	lower := strings.ToLower(s)

	start := strings.Index(lower, "<title>")
	if start < 0 {
		return ""
	}

	start += len("<title>")

	end := strings.Index(lower[start:], "</title>")
	if end < 0 {
		return ""
	}

	return strings.TrimSpace(s[start : start+end])
}
