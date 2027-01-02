// Package msteamsclient is a small Microsoft Teams client library used by
// matterircd (and usable by matterbridge), modeled on matterclient.
package msteamsclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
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

	"github.com/gorilla/websocket"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/sirupsen/logrus"
)

const (
	defaultUserAgent        = "msteamsclient/0.0"
	defaultHTTPTimeout      = 30 * time.Second
	defaultDialTimeout      = 15 * time.Second
	defaultTCPKeepAlive     = 30 * time.Second
	defaultIdleConnTime     = 120 * time.Second
	defaultH2SendPing       = 45 * time.Second
	defaultH2PingTime       = 15 * time.Second
	defaultCacheClearCutoff = 15 * time.Minute
	maxAPIResponseSize      = 16 << 20 // 16 MiB
	maxHTTPRetries          = 2
	postCacheSize           = 2000
	emotionCacheSize        = 2000
	emittedPostedSize       = 2000
	emittedEventsSize       = 1000
	sentCacheSize           = 256
	messageChanCap          = 100
)

// authKind selects which authentication headers an API call requires.
type authKind int

const (
	authSkypeToken authKind = iota
	authBearerScope
	authSkypeAndBearer
)

// UsersCache holds cached users, conversations, teams, and presence data.
// Its structure mirrors matterclient.UsersCache so lock scopes stay separate
// from WebSocket and authentication state.
type UsersCache struct {
	mu                  sync.RWMutex
	users               map[string]*User
	conversations       map[string]*Conversation
	teams               map[string]*Team
	channelMembers      map[string]map[string]struct{}
	channelAdmins       map[string]map[string]struct{}
	joinedChannels      map[string]struct{}
	channelLastViewedAt map[string]int64
	presences           map[string]*Presence
	presenceFetched     map[string]int64
	lastUpdated         atomic.Int64
}

func newUsersCache() *UsersCache {
	return &UsersCache{
		users:               make(map[string]*User),
		conversations:       make(map[string]*Conversation),
		teams:               make(map[string]*Team),
		channelMembers:      make(map[string]map[string]struct{}),
		channelAdmins:       make(map[string]map[string]struct{}),
		joinedChannels:      make(map[string]struct{}),
		channelLastViewedAt: make(map[string]int64),
		presences:           make(map[string]*Presence),
		presenceFetched:     make(map[string]int64),
	}
}

// Client is a Microsoft Teams client mirroring matterclient's API and lifecycle.
type Client struct {
	sync.RWMutex

	cred Credentials

	User        *User
	Users       *UsersCache
	MessageChan chan *Message

	// Lifecycle & persistence hooks (matching matterclient's callback style).
	OnWsConnect           func()
	OnWsDisconnect        func(err error)
	OnChannelNameResolved func(channelID, name string)
	OnTokenUpdate         func(state TokenState)
	OnAuthPrompt          func(prompt AuthPrompt)
	FormatFontColor       func(rgbHex string) (openDelim, closeDelim string)

	ForceSyncOnReconnect bool
	CacheClearCutoff     time.Duration
	PollFallback         bool
	DisableTrouter       bool
	UserAgent            string
	Timeout              int

	//nolint:containedctx // Tied to the lifecycle of the persistent client session, matching matterclient.
	Ctx         context.Context
	loginCancel context.CancelFunc
	wg          sync.WaitGroup

	connected         atomic.Bool
	wsConnected       atomic.Bool
	loggedOut         atomic.Bool
	sessionExpired    atomic.Bool
	sessionExpiredErr atomic.Pointer[error]
	initialSyncLogged atomic.Bool
	disconnectedAt    atomic.Int64
	lastWsActivity    atomic.Int64
	watchdogResetWall atomic.Int64
	watchdogResetSeq  atomic.Uint64
	watchdogClock     func() time.Time

	// Lock ordering: reauthMu -> authMu. Never hold authMu or Client.RWMutex across I/O.
	reauthMu    sync.Mutex
	authMu      sync.RWMutex
	tokenState  TokenState
	scopeTokens map[string]accessTokenEntry

	// wsReconnectMu serializes Trouter reconnects; wsMu guards wsConn, activeSess, and endpoint metadata.
	wsReconnectMu      sync.Mutex
	wsMu               sync.RWMutex
	wsWriteMu          sync.Mutex
	trouterEventMu     sync.Mutex
	msgLossMu          sync.Mutex
	lastMsgLossKey     string
	lastMsgLossAt      time.Time
	lastMsgLossResync  time.Time
	msgLossResyncing   bool
	msgLossPending     bool
	msgLossPendingSess *trouterSession
	msgLossCooldown    time.Duration
	msgLossRetryBase   time.Duration
	wsConn             *websocket.Conn
	activeSess         *trouterSession
	trouterEPID        string
	trouterSURL        string
	wsPingSeq          atomic.Uint64
	wsPingMu           sync.Mutex
	wsPingWaiters      map[string]wsPingWaiter
	trouterTickerFn    func(time.Duration) (<-chan time.Time, func())
	trouterOverlapWait func(oldSessCtx, nextCtx context.Context, nextExited <-chan struct{})

	httpClient *http.Client
	redactLogs atomic.Int32
	apiStats   apiStatsCounters

	postCache     *lru.Cache[string, *ChatMessage]
	emotionCache  *lru.Cache[string, map[string][]ReactionUser]
	emittedPosted *lru.Cache[string, struct{}]
	emittedEvents *lru.Cache[string, struct{}]
	sentCache     *lru.Cache[string, struct{}]

	typingLock     sync.Mutex
	lastTypingSent map[string]time.Time

	logger        *logrus.Entry
	rootLogger    *logrus.Logger
	apiLogger     *logrus.Entry
	rootAPILogger *logrus.Logger
}

// New creates a new Microsoft Teams client configured with cred.
func New(cred Credentials) *Client {
	rootLogger, rootAPILogger := newLoggers()
	logger := rootLogger.WithFields(logrus.Fields{"prefix": logPrefix})
	apiLogger := rootAPILogger.WithFields(logrus.Fields{"prefix": apiLogPrefix})

	postCache, _ := lru.New[string, *ChatMessage](postCacheSize)
	emotionCache, _ := lru.New[string, map[string][]ReactionUser](emotionCacheSize)
	emittedPosted, _ := lru.New[string, struct{}](emittedPostedSize)
	emittedEvents, _ := lru.New[string, struct{}](emittedEventsSize)
	sentCache, _ := lru.New[string, struct{}](sentCacheSize)

	c := &Client{
		cred:             cred,
		Users:            newUsersCache(),
		MessageChan:      make(chan *Message, messageChanCap),
		CacheClearCutoff: defaultCacheClearCutoff,
		UserAgent:        defaultUserAgent,
		scopeTokens:      make(map[string]accessTokenEntry),
		postCache:        postCache,
		emotionCache:     emotionCache,
		emittedPosted:    emittedPosted,
		emittedEvents:    emittedEvents,
		sentCache:        sentCache,
		lastTypingSent:   make(map[string]time.Time),
		wsPingWaiters:    make(map[string]wsPingWaiter),
		rootLogger:       rootLogger,
		logger:           logger,
		rootAPILogger:    rootAPILogger,
		apiLogger:        apiLogger,
	}

	c.initHTTPClient()

	return c
}

func (c *Client) newHTTPTransport() *http.Transport {
	dialTimeout := defaultDialTimeout
	if c.Timeout > 0 {
		dialTimeout = time.Duration(c.Timeout) * time.Second
	}

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: defaultTCPKeepAlive,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       defaultIdleConnTime,
		TLSHandshakeTimeout:   dialTimeout,
		ExpectContinueTimeout: time.Second,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: defaultH2SendPing,
			PingTimeout:     defaultH2PingTime,
		},
	}

	if c.cred.SkipTLSVerify {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec
	}

	return transport
}

func (c *Client) initHTTPClient() {
	timeout := defaultHTTPTimeout
	if c.Timeout > 0 {
		timeout = time.Duration(c.Timeout) * time.Second
	}

	tr := newAPILogTransport(c.newHTTPTransport(), c.apiLogger, &c.apiStats)
	tr.redactLogs = &c.redactLogs

	c.httpClient = &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// SetLogAPICalls sets the log level for Teams API call logging.
// Accepted levels match matterclient: 'trace', 'debug', 'info', 'warn', 'error', 'fatal', 'panic'.
func (c *Client) SetLogAPICalls(level string) {
	l, err := logrus.ParseLevel(level)
	if err != nil {
		c.logger.Warnf("Failed to parse specified log-level '%s': %#v", level, err)
	} else {
		c.rootAPILogger.SetLevel(l)
	}
}

// SetLogLevel sets the log level for msteamsclient internal logging.
func (c *Client) SetLogLevel(level string) {
	l, err := logrus.ParseLevel(level)
	if err != nil {
		c.logger.Warnf("Failed to parse specified log-level '%s': %#v", level, err)
	} else {
		c.rootLogger.SetLevel(l)
	}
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

// SetPollFallback updates PollFallback safely for concurrent readers.
func (c *Client) SetPollFallback(enabled bool) {
	c.Lock()
	c.PollFallback = enabled
	c.Unlock()
}

func (c *Client) pollFallbackEnabled() bool {
	c.RLock()
	enabled := c.PollFallback
	c.RUnlock()

	return enabled
}

func (c *Client) invalidateChannelMembersCache() {
	if c.Users == nil {
		return
	}

	c.Users.mu.Lock()
	clear(c.Users.channelMembers)
	clear(c.Users.channelAdmins)

	for _, conv := range c.Users.conversations {
		if conv != nil && conv.Type != ConversationDM && conv.Type != ConversationSelfNote {
			conv.Members = nil
		}
	}
	c.Users.mu.Unlock()
}

// Connected reports whether the client currently has an active session.
func (c *Client) Connected() bool {
	return c.connected.Load() && !c.sessionExpired.Load()
}

// WsConnected reports whether the real-time Trouter WebSocket is currently open.
func (c *Client) WsConnected() bool {
	return c.wsConnected.Load() && !c.sessionExpired.Load()
}

// Reconnect closes the active Trouter WebSocket so the supervisor immediately
// establishes a fresh session.
func (c *Client) Reconnect() {
	c.closeActiveWS()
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

// TokenState returns a snapshot of the current token and regional endpoint state.
func (c *Client) TokenState() TokenState {
	c.authMu.RLock()
	defer c.authMu.RUnlock()

	return c.tokenState
}

// Endpoints returns the discovered regional Microsoft Teams endpoints.
func (c *Client) Endpoints() RegionEndpoints {
	c.authMu.RLock()
	defer c.authMu.RUnlock()

	return c.tokenState.Endpoints
}

// Login authenticates the client against Microsoft Teams and performs initial
// channel/conversation synchronization. Phase 3 adds the Trouter real-time loop.
func (c *Client) Login(ctx context.Context) error {
	c.initHTTPClient()
	c.loggedOut.Store(false)
	c.sessionExpired.Store(false)
	c.sessionExpiredErr.Store(nil)
	c.disconnectedAt.Store(0)

	c.resetEmittedCaches()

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
	c.logAuthenticatedIdentity()

	err = c.UpdateChannels(loginCtx)
	if err != nil {
		if errors.Is(err, ErrAuthExpired) || c.sessionExpired.Load() {
			cancel()

			return c.storedSessionExpiredErr(err)
		}

		c.logger.Warnf("Initial channel sync failed: %v", c.redactErr(err))
	}

	if c.sessionExpired.Load() {
		cancel()

		return c.storedSessionExpiredErr(nil)
	}

	if loginCtx.Err() != nil {
		cancel()

		return loginCtx.Err()
	}

	c.connected.Store(true)

	if !c.DisableTrouter {
		c.startTrouter(loginCtx)
	}

	return nil
}

func (c *Client) logAuthenticatedIdentity() {
	me := c.Me()
	if me == nil {
		return
	}

	c.CacheUser(me)

	if me.TenantID != "" {
		c.logger.Infof("found our tenant %s (user: %s)", c.redactChannel(me.TenantID), c.redactUser(me.MRI))
	} else {
		c.logger.Infof("found our account %s (id: %s)", c.effectiveAccountType(), c.redactUser(me.MRI))
	}
}

func (c *Client) fatalPaginationErr(ctx context.Context, err error) (error, bool) {
	if errors.Is(err, ErrAuthExpired) || c.sessionExpired.Load() {
		return c.storedSessionExpiredErr(err), true
	}

	if ctx.Err() != nil {
		return err, true
	}

	return err, false
}

func (c *Client) storedSessionExpiredErr(fallback error) error {
	if ep := c.sessionExpiredErr.Load(); ep != nil && *ep != nil {
		return *ep
	}

	if errors.Is(fallback, ErrAuthExpired) {
		return fallback
	}

	if fallback != nil {
		return fmt.Errorf("%w: %w", ErrAuthExpired, fallback)
	}

	return ErrAuthExpired
}

// Logout terminates background goroutines, purges cached state, and marks the client disconnected.
func (c *Client) Logout(_ context.Context) error {
	c.loggedOut.Store(true)
	c.connected.Store(false)
	c.wsConnected.Store(false)

	c.Lock()
	cancel := c.loginCancel
	c.loginCancel = nil
	c.Unlock()

	if cancel != nil {
		cancel()
	}

	c.closeActiveWS()
	c.wg.Wait()
	c.closeIdleConnections()
	c.purgeCaches()

	return nil
}

func (c *Client) resetEmittedCaches() {
	if c.emittedPosted != nil {
		c.emittedPosted.Purge()
	}

	if c.emittedEvents != nil {
		c.emittedEvents.Purge()
	}
}

func (c *Client) purgeCaches() {
	c.typingLock.Lock()
	clear(c.lastTypingSent)
	c.typingLock.Unlock()

	if c.postCache != nil {
		c.postCache.Purge()
	}

	if c.emotionCache != nil {
		c.emotionCache.Purge()
	}

	c.resetEmittedCaches()

	if c.sentCache != nil {
		c.sentCache.Purge()
	}

	if c.Users != nil {
		c.Users.mu.Lock()
		clear(c.Users.users)
		clear(c.Users.conversations)
		clear(c.Users.teams)
		clear(c.Users.channelMembers)
		clear(c.Users.channelAdmins)
		clear(c.Users.joinedChannels)
		clear(c.Users.channelLastViewedAt)
		clear(c.Users.presences)
		clear(c.Users.presenceFetched)
		c.Users.mu.Unlock()
	}
}

// HttpPing verifies that the chatsvc REST backend is reachable with the current token.
func (c *Client) HttpPing(ctx context.Context) error {
	ep := c.Endpoints()
	if ep.ChatService == "" {
		return errors.New("msteamsclient: not authenticated")
	}

	pingURL := ep.ChatService + "/v1/users/ME/conversations?pageSize=1&view=msnp24Equivalent"

	return c.doJSON(ctx, http.MethodGet, pingURL, authSkypeToken, "", nil, nil)
}

// Ping verifies that the chatsvc backend is reachable with the current token.
func (c *Client) Ping(ctx context.Context) error {
	return c.HttpPing(ctx)
}

func (c *Client) userAgent() string {
	if c.UserAgent != "" {
		return c.UserAgent
	}

	return defaultUserAgent
}

// doJSON performs an authenticated HTTP request with JSON payload/response,
// honoring HTTP 429 Retry-After and single-flight 401 token refresh.
func (c *Client) doJSON(ctx context.Context, method, rawURL string, kind authKind, scope string, reqBody, out any) error {
	return c.doJSONWithRetries(ctx, method, rawURL, kind, scope, reqBody, out, maxHTTPRetries)
}

// doJSONOnce performs a single HTTP attempt with one-shot 401 token refresh,
// failing fast on transient errors for latency-sensitive paths like WHOIS.
func (c *Client) doJSONOnce(ctx context.Context, method, rawURL string, kind authKind, scope string, reqBody, out any) error {
	return c.doJSONWithRetries(ctx, method, rawURL, kind, scope, reqBody, out, 0)
}

func (c *Client) doJSONWithRetries(ctx context.Context, method, rawURL string, kind authKind, scope string, reqBody, out any, maxRetries int) error {
	var bodyBytes []byte

	if reqBody != nil {
		var err error

		bodyBytes, err = json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("msteamsclient: marshal request body: %w", err)
		}
	}

	for attempt := 0; ; attempt++ {
		respBytes, status, retryAfter, err := c.doRawOnce(ctx, method, rawURL, kind, scope, bodyBytes)

		retry, retryErr := c.shouldRetryHTTP(ctx, method, rawURL, kind, scope, attempt, maxRetries, status, retryAfter, err)
		if retryErr != nil {
			return retryErr
		}

		if retry {
			continue
		}

		if status >= http.StatusBadRequest {
			return fmt.Errorf("msteamsclient: %s %s returned HTTP %d: %s", method, sanitizeURLForErr(rawURL), status, truncateBody(respBytes))
		}

		if out != nil && len(respBytes) > 0 {
			err = json.Unmarshal(respBytes, out)
			if err != nil {
				return fmt.Errorf("msteamsclient: decode JSON response from %s: %w", sanitizeURLForErr(rawURL), err)
			}
		}

		return nil
	}
}

func (c *Client) shouldRetryHTTP(ctx context.Context, method, rawURL string, kind authKind, scope string, attempt, maxRetries, status int, retryAfter time.Duration, reqErr error) (bool, error) {
	if reqErr != nil {
		return c.handleRequestError(ctx, method, rawURL, kind, scope, attempt, maxRetries, reqErr)
	}

	switch {
	case status == http.StatusUnauthorized && attempt == 0:
		return c.handleHTTPUnauthorized(ctx, kind, scope)
	case status == http.StatusTooManyRequests && attempt < maxRetries:
		if c.warnEnabled() {
			c.logger.Warnf("Rate limited (429) on %s %s, waiting %s (attempt %d/%d)",
				method, c.redactURLForLog(rawURL), retryAfter, attempt+1, maxRetries)
		}

		return true, sleepContext(ctx, retryAfter)
	case status >= http.StatusInternalServerError && attempt < maxRetries:
		backoff := time.Duration(attempt+1) * time.Second
		if c.warnEnabled() {
			c.logger.Warnf("Transient error %d on %s %s, backing off: %s (attempt %d/%d)",
				status, method, c.redactURLForLog(rawURL), backoff, attempt+1, maxRetries)
		}

		return true, sleepContext(ctx, backoff)
	default:
		return false, nil
	}
}

func (c *Client) handleRequestError(ctx context.Context, method, rawURL string, kind authKind, scope string, attempt, maxRetries int, reqErr error) (bool, error) {
	if errors.Is(reqErr, ErrAuthExpired) {
		return false, c.handleAuthExpiredError(kind, scope, reqErr)
	}

	if errors.Is(reqErr, errNoRefreshToken) || ctx.Err() != nil || attempt >= maxRetries {
		return false, reqErr
	}

	backoff := time.Duration(attempt+1) * time.Second
	if c.warnEnabled() {
		c.logger.Warnf("Network error on %s %s (%v), backing off: %s (attempt %d/%d)",
			method, c.redactURLForLog(rawURL), c.redactErr(reqErr), backoff, attempt+1, maxRetries)
	}

	return true, sleepContext(ctx, backoff)
}

func (c *Client) handleHTTPUnauthorized(ctx context.Context, kind authKind, scope string) (bool, error) {
	refreshErr := c.handleUnauthorized(ctx, kind, scope)
	if refreshErr == nil {
		return true, nil
	}

	if errors.Is(refreshErr, ErrAuthExpired) {
		return false, c.handleAuthExpiredError(kind, scope, refreshErr)
	}

	return false, fmt.Errorf("msteamsclient: HTTP 401 unauthorized (refresh failed: %w)", refreshErr)
}

func (c *Client) handleAuthExpiredError(kind authKind, scope string, err error) error {
	if kind == authBearerScope {
		return fmt.Errorf("msteamsclient: optional scope %q unavailable: %s", scope, err.Error())
	}

	c.handleSessionExpired(err)

	return err
}

func (c *Client) doRawOnce(ctx context.Context, method, rawURL string, kind authKind, scope string, bodyBytes []byte) ([]byte, int, time.Duration, error) {
	const maxRedirects = 3

	targetURL := rawURL

	for redirect := range maxRedirects + 1 {
		var bodyReader io.Reader
		if len(bodyBytes) > 0 {
			bodyReader = bytes.NewReader(bodyBytes)
		}

		req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
		if err != nil {
			return nil, 0, 0, err
		}

		if len(bodyBytes) > 0 {
			req.Header.Set("Content-Type", "application/json")
		}

		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", c.userAgent())

		err = c.applyAuthHeaders(ctx, req, kind, scope)
		if err != nil {
			return nil, 0, 0, err
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, 0, 0, sanitizeRequestError(err)
		}

		if isRedirectStatus(resp.StatusCode) && redirect < maxRedirects {
			nextURL, ok := resolveTrustedRedirect(req.URL, resp.Header.Get("Location"))
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()

			if ok {
				c.rememberPresenceRedirect(req.URL.Hostname(), nextURL.Hostname())
				targetURL = nextURL.String()

				continue
			}

			return nil, resp.StatusCode, 0, fmt.Errorf("msteamsclient: untrusted redirect from %s", sanitizeURLForErr(targetURL))
		}

		respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseSize))
		_ = resp.Body.Close()

		if readErr != nil {
			return nil, resp.StatusCode, 0, readErr
		}

		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))

		return respBytes, resp.StatusCode, retryAfter, nil
	}

	return nil, 0, 0, errors.New("msteamsclient: too many redirects")
}

func isRedirectStatus(status int) bool {
	return status == http.StatusMovedPermanently ||
		status == http.StatusFound ||
		status == http.StatusTemporaryRedirect ||
		status == http.StatusPermanentRedirect
}

func resolveTrustedRedirect(base *url.URL, location string) (*url.URL, bool) {
	if location == "" || base == nil {
		return nil, false
	}

	next, err := base.Parse(location)
	if err != nil || next.Scheme != "https" {
		return nil, false
	}

	host := strings.ToLower(next.Hostname())
	if strings.HasSuffix(host, ".teams.microsoft.com") ||
		strings.HasSuffix(host, ".teams.live.com") ||
		strings.HasSuffix(host, ".skype.com") ||
		host == "teams.microsoft.com" ||
		host == "teams.live.com" {
		return next, true
	}

	return nil, false
}

func (c *Client) rememberPresenceRedirect(fromHost, toHost string) {
	if !strings.EqualFold(fromHost, "presence.teams.microsoft.com") {
		return
	}

	if !strings.HasSuffix(strings.ToLower(toHost), ".presence.teams.microsoft.com") {
		return
	}

	c.authMu.Lock()
	c.tokenState.Endpoints.Presence = "https://" + toHost
	c.authMu.Unlock()
}

func (c *Client) applyAuthHeaders(ctx context.Context, req *http.Request, kind authKind, scope string) error {
	switch kind {
	case authSkypeToken:
		token, err := c.EnsureSkypeToken(ctx)
		if err != nil {
			return err
		}

		req.Header.Set("Authentication", "skypetoken="+token)

		if c.effectiveAccountType() == AccountPersonal {
			req.Header.Set("X-Skypetoken", token)
		}

		return nil
	case authBearerScope:
		token, err := c.AccessToken(ctx, scope)
		if err != nil {
			return err
		}

		req.Header.Set("Authorization", "Bearer "+token)

		return nil
	case authSkypeAndBearer:
		skypeToken, err := c.EnsureSkypeToken(ctx)
		if err != nil {
			return err
		}

		req.Header.Set("X-Skypetoken", skypeToken)

		if c.effectiveAccountType() == AccountPersonal {
			req.Header.Set("X-Ms-Client-Type", "web")
			req.Header.Set("X-Ms-Client-Consumer-Type", "teams4life")
		}

		if scope != "" {
			bearer, bearerErr := c.AccessToken(ctx, scope)
			if bearerErr == nil && bearer != "" {
				req.Header.Set("Authorization", "Bearer "+bearer)
			}
		}

		return nil
	default:
		return fmt.Errorf("msteamsclient: unsupported auth kind %d", kind)
	}
}

func (c *Client) handleUnauthorized(ctx context.Context, kind authKind, scope string) error {
	switch kind {
	case authSkypeToken:
		_, err := c.ForceRefreshSkypeToken(ctx)

		return err
	case authBearerScope:
		c.authMu.Lock()
		delete(c.scopeTokens, scope)
		c.authMu.Unlock()

		_, err := c.AccessToken(ctx, scope)

		return err
	case authSkypeAndBearer:
		if scope != "" {
			c.authMu.Lock()
			delete(c.scopeTokens, scope)
			c.authMu.Unlock()

			if c.currentRefreshToken() == "" {
				return fmt.Errorf("%w to acquire scope %q", errNoRefreshToken, scope)
			}
		}

		_, err := c.ForceRefreshSkypeToken(ctx)

		return err
	default:
		return errors.New("msteamsclient: unknown auth kind")
	}
}

func parseRetryAfter(header string) time.Duration {
	if header == "" {
		return 2 * time.Second
	}

	secs, err := strconv.Atoi(strings.TrimSpace(header))
	if err == nil && secs > 0 {
		return min(time.Duration(secs)*time.Second, 60*time.Second)
	}

	return 2 * time.Second
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func sanitizeURLForErr(rawURL string) string {
	return sanitizeURLString(rawURL)
}
