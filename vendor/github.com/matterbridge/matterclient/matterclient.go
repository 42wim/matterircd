package matterclient

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/jpillora/backoff"
	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/mattermost/mattermost/server/public/model"
	"github.com/sirupsen/logrus"
)

type Credentials struct {
	Login            string
	Team             string
	Pass             string
	Token            string
	CookieToken      bool
	Server           string
	NoTLS            bool
	SkipTLSVerify    bool
	SkipVersionCheck bool
	MFAToken         string
}

type ChannelSummary struct {
	Id          string `json:"id"`
	UpdateAt    int64  `json:"update_at"`
	DeleteAt    int64  `json:"delete_at"`
	TeamId      string `json:"team_id"`
	Type        string `json:"type"`
	DisplayName string `json:"display_name"`
	Name        string `json:"name"`
	Header      string `json:"header"`
	Purpose     string `json:"purpose"`
	LastPostAt  int64  `json:"last_post_at"`
	CreatorId   string `json:"creator_id"`
}

type CustomStatus struct {
	Emoji     string `json:"emoji"`
	Text      string `json:"text"`
	Duration  string `json:"duration"`
	ExpiresAt string `json:"expires_at"`
}

type FileInfo struct {
	Name     string
	Size     int64
	URL      string
	MimeType string
	Width    int
	Height   int
}

type Message struct {
	Raw      *model.WebSocketEvent
	Post     *model.Post
	Team     string
	Channel  string
	Username string
	Text     string
	Type     string
	UserID   string
}

// statusVerification records when the server confirmed a last activity value, and that value.
type statusVerification struct {
	at       int64
	activity int64
}

type UsersCache struct {
	mu       sync.RWMutex
	users    map[string]*model.User
	channels map[string]map[string]struct{}
	teams    map[string]map[string]struct{}
	statuses map[string]string

	channelData    map[string]*model.Channel
	joinedChannels map[string]struct{}
	// membershipWatchers collect the joins (true) and leaves (false) applied while a channel refresh is in flight, so
	// that its stale response doesn't undo them. Only populated during a refresh.
	membershipWatchers map[int]map[string]bool
	nextWatcherID      int

	channelLastViewedAt map[string]int64

	lastUserActivity  map[string]int64
	statusLastUpdated map[string]int64
	statusRESTFetched map[string]int64
	statusVerified    map[string]statusVerification

	timezones map[string]map[string]string

	// publicChannelsSynced holds the teams of which all the public channels have been cached.
	publicChannelsSynced map[string]struct{}

	lastUpdated atomic.Int64
}

type UserSummary struct {
	Id             string            `json:"id"`
	UpdateAt       int64             `json:"update_at"`
	DeleteAt       int64             `json:"delete_at"`
	Username       string            `json:"username"`
	Email          string            `json:"email"`
	FirstName      string            `json:"first_name"`
	LastName       string            `json:"last_name"`
	Nickname       string            `json:"nickname"`
	Roles          string            `json:"roles"`
	Props          map[string]string `json:"props"`
	Timezone       map[string]string `json:"timezone"`
	IsBot          bool              `json:"is_bot"`
	LastActivityAt int64             `json:"last_activity_at"`
	Position       string            `json:"position"`
}

type Team struct {
	Team *model.Team
	ID   string

	LastUserSync    time.Time
	LastChannelSync time.Time
}

type Client struct {
	sync.RWMutex
	*Credentials

	Team              *Team
	OtherTeams        map[string]*Team
	Client            *model.Client4
	User              *model.User
	Users             *UsersCache
	MessageChan       chan *Message
	WsClient          *model.WebSocketClient
	AntiIdle          bool
	AntiIdleChan      string
	AntiIdleIntvl     int
	WsQuit            bool
	WsConnected       bool
	OnWsConnect       func()
	OnWsDisconnect    func(err error)
	AsyncUserPrefetch bool
	OnUsersLoaded     func()
	reconnectBusy     atomic.Bool
	wsReconnecting    atomic.Int32
	loggedOut         atomic.Bool
	authToken         atomic.Pointer[string]
	Timeout           int

	// wsReconnectMu serializes in-place websocket replacement between WsReceiver and checkConnection.
	wsReconnectMu sync.Mutex
	// wsMu guards WsClient, wsSendSem, WsConnected and WsQuit. Never hold it across network operations.
	wsMu      sync.RWMutex
	wsSendSem chan struct{}
	// resyncCancel cancels the resync of the previous in-place reconnect, guarded by wsMu.
	resyncCancel context.CancelFunc
	// suspendClosedWs deduplicates suspend/resume closes for the same socket, guarded by wsMu.
	suspendClosedWs   *model.WebSocketClient
	watchdogResetWall atomic.Int64
	watchdogResetSeq  atomic.Uint64
	watchdogClock     func() time.Time

	logger     *logrus.Entry
	rootLogger *logrus.Logger

	apiLogger     *logrus.Entry
	rootAPILogger *logrus.Logger

	lruCache  *lru.Cache[string, bool]
	postCache *lru.Cache[string, *model.Post]

	loginCancel context.CancelFunc

	lastWsActivity atomic.Int64
	connectedAt    atomic.Int64

	ForceSyncOnReconnect bool
	CacheClearCutoff     time.Duration
	LazyPublicChannels   bool
	Matterircd           bool

	UserAgent string

	pingSeq   atomic.Int64
	pingChans sync.Map

	typingLock     sync.Mutex
	lastTypingSent map[string]time.Time

	// reauthMu serializes HTTP-only session re-login on 401 Unauthorized.
	reauthMu   sync.Mutex
	lastReauth time.Time

	// publicChannelsMu serializes lazy public channel fetches across concurrent callers.
	publicChannelsMu sync.Mutex

	// OnChannelNameResolved, if set, is called after a channel name that was previously
	// unresolved (still showing an ID) has been healed. It must not block.
	OnChannelNameResolved func(channelID, name string)
	// nameHealing tracks channel IDs with a running healing goroutine.
	nameHealing sync.Map
	// loginCtx is the context of the current login, canceled on Logout.
	loginCtx atomic.Pointer[context.Context]

	//nolint:containedctx // Tied to the lifecycle of the persistent client session
	Ctx context.Context

	sessionExpired atomic.Bool
	redactLogs     atomic.Int32
	apiStats       apiStatsCounters
}

// Connected reports whether the client currently has an active WebSocket session.
func (m *Client) Connected() bool {
	if m == nil || m.loggedOut.Load() || m.sessionExpired.Load() {
		return false
	}

	m.wsMu.RLock()
	connected := !m.WsQuit && m.WsConnected && m.WsClient != nil
	m.wsMu.RUnlock()

	return connected
}

// SetForceSyncOnReconnect updates ForceSyncOnReconnect safely for concurrent readers.
func (m *Client) SetForceSyncOnReconnect(enabled bool) {
	m.Lock()
	m.ForceSyncOnReconnect = enabled
	m.Unlock()
}

func (m *Client) forceSyncOnReconnect() bool {
	m.RLock()
	enabled := m.ForceSyncOnReconnect
	m.RUnlock()

	return enabled
}

// SetCacheClearCutoff updates CacheClearCutoff safely for concurrent readers.
func (m *Client) SetCacheClearCutoff(cutoff time.Duration) {
	m.Lock()
	m.CacheClearCutoff = cutoff
	m.Unlock()
}

func (m *Client) cacheClearCutoff() time.Duration {
	m.RLock()
	cutoff := m.CacheClearCutoff
	m.RUnlock()

	if cutoff < 0 {
		return 0
	}

	return cutoff
}

func (m *Client) flushChannelUserCacheOnReconnect(offlineSinceUnix int64) bool {
	if offlineSinceUnix <= 0 {
		offlineSinceUnix = m.Users.lastUpdated.Load()
	}

	var timeOffline time.Duration
	if offlineSinceUnix > 0 {
		timeOffline = max(0, time.Since(time.Unix(offlineSinceUnix, 0)))
	}

	cutoff := m.cacheClearCutoff()
	forceSync := m.forceSyncOnReconnect()

	switch {
	case timeOffline >= cutoff && forceSync:
		m.logger.Info("reconnect: flushing channel user cache to ensure state consistency")

		m.Users.mu.Lock()
		m.Users.channels = make(map[string]map[string]struct{}, 1000)
		clear(m.Users.publicChannelsSynced)
		m.Users.mu.Unlock()

		m.Users.lastUpdated.Store(time.Now().Unix())

		return true
	case timeOffline >= cutoff:
		m.logger.Debug("reconnect: skipping channel user cache flush (ForceSyncOnReconnect is disabled)")
	default:
		m.logger.Debugf("reconnect: preserving channel user cache (offline for only %v)", timeOffline.Round(time.Second))
	}

	return false
}

// ErrAuthExpired indicates that the Mattermost session token or credentials
// have expired or been revoked and cannot be automatically refreshed.
var ErrAuthExpired = errors.New("matterclient: authentication failed (session expired or revoked)")

// ErrRoutineReconnect indicates an expected server-initiated socket recycle
// (such as a clean Going Away or Service Restart WebSocket close) rather than
// an unexpected network or server failure.
var ErrRoutineReconnect = errors.New("matterclient: routine connection recycle")

func isRoutineWSCloseError(err error) bool {
	closeErr, ok := errors.AsType[*websocket.CloseError](err)
	if !ok {
		return false
	}

	return closeErr.Code == websocket.CloseGoingAway || closeErr.Code == websocket.CloseServiceRestart
}

func wrapRoutineWSCloseError(err error) error {
	if err == nil || errors.Is(err, ErrRoutineReconnect) {
		return err
	}

	if isRoutineWSCloseError(err) {
		return fmt.Errorf("%w: %w", ErrRoutineReconnect, err)
	}

	return err
}

func (m *Client) isSuspendClosedWs(ws *model.WebSocketClient) bool {
	if ws == nil {
		return false
	}

	m.wsMu.Lock()
	closed := m.suspendClosedWs == ws
	m.wsMu.Unlock()

	return closed
}

func (m *Client) classifyWsCloseError(ws *model.WebSocketClient) error {
	if ws == nil || ws.ListenError == nil {
		return errors.New("websocket closed")
	}

	discErr := error(ws.ListenError)
	if !m.isSuspendClosedWs(ws) {
		discErr = wrapRoutineWSCloseError(discErr)
	}

	if errors.Is(discErr, ErrRoutineReconnect) {
		if entryEnabled(m.logger, logrus.DebugLevel) {
			m.logger.Debugf("websocket closed: %v", m.redactErr(ws.ListenError))
		}
	} else {
		m.logger.Errorf("websocket closed: %v", m.redactErr(ws.ListenError))
	}

	if entryEnabled(m.logger, logrus.TraceLevel) {
		if m.redactLevel() >= redactLevelContent {
			m.logger.Tracef("websocket ListenError detail: %v", m.redactErr(ws.ListenError))
		} else {
			m.logger.Tracef("websocket ListenError detail: %#v", ws.ListenError)
		}
	}

	return discErr
}

func (m *Client) cannotAutoRelogin() bool {
	return m.Credentials == nil || m.Token != "" || m.MFAToken != "" || m.Credentials.Login == "" || m.Pass == ""
}

func (m *Client) handleSessionExpired(err error) {
	if !m.sessionExpired.CompareAndSwap(false, true) {
		return
	}

	m.logger.Errorf("Mattermost session expired; stopping background loops (re-authentication required): %v", m.redactErr(err))

	m.Lock()
	cancel := m.loginCancel
	m.loginCancel = nil
	m.Unlock()

	if cancel != nil {
		cancel()
	}

	m.wsMu.Lock()
	m.WsQuit = true
	m.WsConnected = false
	ws := m.WsClient
	m.wsMu.Unlock()

	if ws != nil {
		discardWs(ws)
	}

	if m.OnWsDisconnect != nil {
		m.OnWsDisconnect(err)
	}
}

const (
	schemeHTTPS = "https://"
	schemeHTTP  = "http://"
)

const mattermostIDLen = 26

// Mattermost has a hardcoded `PerPageMaximum = 200` & `LimitMaximum = 200`
// See https://github.com/mattermost/mattermost/blob/master/server/channels/web/params.go
const mattermostPerPageMax = 200

const (
	logPrefix    = "matterclient"
	apiLogPrefix = "matterclient: API"
)

func newPrefixedLogger(prefix string) *logrus.Logger {
	l := logrus.New()
	l.SetFormatter(&prefixed.TextFormatter{
		PrefixPadding: len(prefix) + 1,
		DisableColors: false,
		FullTimestamp: true,
	})

	return l
}

func newLoggers() (*logrus.Logger, *logrus.Logger) {
	// Logger for the rest of matterclient
	rootLogger := newPrefixedLogger(logPrefix)
	// Logger for Mattermost API calls
	rootAPILogger := newPrefixedLogger(apiLogPrefix)
	// Default to higher than "warn" to not log anything
	rootAPILogger.SetLevel(logrus.ErrorLevel)

	return rootLogger, rootAPILogger
}

func New(login string, pass string, team string, server string, mfatoken string) *Client {
	rootLogger, rootAPILogger := newLoggers()

	cred := &Credentials{
		Login:    login,
		Pass:     pass,
		Team:     team,
		Server:   server,
		MFAToken: mfatoken,
	}

	cache, _ := lru.New[string, bool](500)
	postCache, _ := lru.New[string, *model.Post](2000)

	defaultUserAgent := "matterclient/0.0"

	return &Client{
		Credentials: cred,
		MessageChan: make(chan *Message, 100),
		Users: &UsersCache{
			users:    make(map[string]*model.User, 1000),
			channels: make(map[string]map[string]struct{}, 1000),
			teams:    make(map[string]map[string]struct{}, 10),
			statuses: make(map[string]string, 1000),

			channelData:    make(map[string]*model.Channel, 1000),
			joinedChannels: make(map[string]struct{}, 200),

			channelLastViewedAt: make(map[string]int64, 1000),

			lastUserActivity:  make(map[string]int64, 1000),
			statusLastUpdated: make(map[string]int64, 1000),
		},
		lruCache:  cache,
		postCache: postCache,

		rootLogger: rootLogger,
		logger:     rootLogger.WithFields(logrus.Fields{"prefix": logPrefix}),

		rootAPILogger: rootAPILogger,
		apiLogger:     rootAPILogger.WithFields(logrus.Fields{"prefix": apiLogPrefix}),

		lastTypingSent: make(map[string]time.Time),

		ForceSyncOnReconnect: false,
		CacheClearCutoff:     15 * time.Minute,

		UserAgent: defaultUserAgent,
	}
}

// Login tries to connect the client with the loging details with which it was initialized.
//
//nolint:funlen,gocyclo
func (m *Client) Login(ctx context.Context) error {
	// Check lifecycle flags and first-connection state atomically under wsMu so
	// CloseLocal/Logout clearing WsClient = nil cannot trick a racing Reconnect
	// into treating Login as a fresh first connection and resetting loggedOut or
	// sessionExpired.
	m.wsMu.Lock()
	firstConnection := m.WsClient == nil
	quit := m.WsQuit
	expired := m.sessionExpired.Load()
	loggedOut := m.loggedOut.Load()

	if !quit && !expired && !loggedOut {
		m.WsConnected = false
	}
	m.wsMu.Unlock()

	switch {
	case expired:
		return ErrAuthExpired
	case loggedOut:
		return errors.New("login aborted: logged out")
	case quit:
		return errors.New("login aborted: websocket quit")
	}

	if !firstConnection {
		m.flushChannelUserCacheOnReconnect(m.lastWsActivity.Load())
	}

	b := &backoff.Backoff{
		Min:    time.Second,
		Max:    5 * time.Minute,
		Jitter: true,
	}

	// do initialization setup
	err := m.initClient(ctx, b)
	if err != nil {
		return err
	}

	err = m.doLogin(ctx, firstConnection, b)
	if err != nil {
		return err
	}

	teamsToFetch, err := m.initUserTeams(ctx)
	if err != nil {
		return err
	}

	if m.Team == nil {
		validTeamNames := make([]string, 0, len(m.OtherTeams))
		for _, t := range m.OtherTeams {
			validTeamNames = append(validTeamNames, t.Team.Name)
		}

		return fmt.Errorf("Team '%s' not found in %v", m.Credentials.Team, validTeamNames)
	}

	if !m.AsyncUserPrefetch {
		err = m.fetchTeamsUsersSync(ctx, teamsToFetch)
		if err != nil {
			return err
		}
	}

	err = m.initUserChannels(ctx, firstConnection)
	if err != nil {
		return err
	}

	err = m.connectWebSocket(ctx, !m.AsyncUserPrefetch || len(teamsToFetch) == 0)
	if err != nil {
		return err
	}

	bgCtx, err := m.installLoginContext(ctx)
	if err != nil {
		return err
	}

	m.startBackgroundLoops(bgCtx, teamsToFetch)

	return nil
}

func (m *Client) startBackgroundLoops(bgCtx context.Context, teamsToFetch []*model.Team) {
	m.logger.Trace("executing WsReceiver()")
	// Pass the long-lived background context to the goroutines.
	// They will run until m.loginCancel() is called during Logout.
	go m.WsReceiver(bgCtx)

	if m.OnWsConnect != nil && !m.loggedOut.Load() && !m.sessionExpired.Load() && !m.isWsQuit() && bgCtx.Err() == nil {
		m.logger.Trace("executing OnWsConnect()")
		go m.OnWsConnect()
	}

	m.startAsyncUserPrefetch(bgCtx, teamsToFetch)

	go m.checkConnection(bgCtx)
	go m.runSuspendWatchdog(bgCtx)

	if m.AntiIdle {
		if m.AntiIdleChan == "" {
			// do anti idle on town-square, every installation should have this channel
			m.AntiIdleChan = "town-square"
		}

		channels := m.GetChannels()
		for _, channel := range channels {
			if channel.Name == m.AntiIdleChan {
				go m.antiIdle(bgCtx, channel.Id, m.AntiIdleIntvl)

				continue
			}
		}
	}

	go m.syncPeriodicStatus(bgCtx, 30*time.Minute)
}

func (m *Client) installLoginContext(ctx context.Context) (context.Context, error) {
	parentCtx := m.Ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}

	bgCtx, loginCancel := context.WithCancel(parentCtx)

	m.Lock()
	if m.loggedOut.Load() || m.sessionExpired.Load() || ctx.Err() != nil {
		m.Unlock()
		loginCancel()
		m.abortPostConnectWS()

		return nil, m.loginAbortErr(ctx)
	}

	prevCancel := m.loginCancel
	m.loginCancel = loginCancel
	m.Unlock()

	if prevCancel != nil {
		prevCancel()
	}

	if m.isWsQuit() {
		m.abortPostConnectWS()

		return nil, m.loginAbortErr(ctx)
	}

	m.loginCtx.Store(&bgCtx)

	return bgCtx, nil
}

func (m *Client) loginAbortErr(ctx context.Context) error {
	if m.sessionExpired.Load() {
		return ErrAuthExpired
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	return errors.New("login aborted: logged out")
}

func (m *Client) abortPostConnectWS() {
	m.Lock()
	cancel := m.loginCancel
	m.loginCancel = nil
	m.Unlock()

	if cancel != nil {
		cancel()
	}

	m.wsMu.Lock()
	m.WsConnected = false
	ws := m.WsClient
	m.wsMu.Unlock()

	if ws != nil {
		discardWs(ws)
	}
}

func (m *Client) reconnectAborted(sessionCtx context.Context) bool {
	if sessionCtx.Err() != nil {
		m.logger.Errorf("reconnect aborted: %v", sessionCtx.Err())

		return true
	}

	return m.sessionExpired.Load() || m.loggedOut.Load()
}

//nolint:contextcheck
func (m *Client) Reconnect(ctx context.Context) {
	if m.sessionExpired.Load() || m.loggedOut.Load() {
		return
	}

	if !m.reconnectBusy.CompareAndSwap(false, true) {
		return
	}

	defer m.reconnectBusy.Store(false)

	// Use the persistent parent session context, not the worker's local context!
	// The worker's local context gets murdered by m.reconnectLogout.
	sessionCtx := m.Ctx
	if sessionCtx == nil {
		sessionCtx = context.Background()
	}

	if m.reconnectAborted(sessionCtx) {
		return
	}

	m.logger.Info("reconnect: logout")

	if m.OnWsDisconnect != nil {
		m.OnWsDisconnect(errors.New("connection lost, reconnecting"))
	}

	m.reconnectLogout(sessionCtx)
	m.runReconnectLoop(sessionCtx)
}

func (m *Client) runReconnectLoop(sessionCtx context.Context) {
	for {
		// Check if the actual IRC user disconnected, logged out, or session expired during teardown/backoff.
		if m.reconnectAborted(sessionCtx) {
			return
		}

		m.logger.Info("reconnect: login")

		err := m.Login(sessionCtx)
		if err == nil {
			break
		}

		if errors.Is(err, ErrAuthExpired) || m.sessionExpired.Load() {
			m.handleSessionExpired(err)

			return
		}

		if m.reconnectAborted(sessionCtx) {
			return
		}

		m.logger.Errorf("reconnect: login failed: %s, retrying in 10 seconds", m.redactErr(err))

		select {
		case <-sessionCtx.Done():
			m.logger.Errorf("reconnect aborted during backoff: %v", sessionCtx.Err())

			return
		case <-time.After(time.Second * 10):
		}
	}

	m.logger.Info("reconnect successful")
}

type timedError struct {
	err      error
	duration time.Duration
}

func (e *timedError) Error() string {
	return fmt.Sprintf("%s (%s)", e.err.Error(), e.duration.Round(time.Millisecond))
}

func (e *timedError) Unwrap() error {
	return e.err
}

func (e *timedError) Timeout() bool {
	if netErr, ok := errors.AsType[net.Error](e.err); ok {
		return netErr.Timeout()
	}

	return false
}

func (e *timedError) Temporary() bool {
	if netErr, ok := errors.AsType[net.Error](e.err); ok {
		return netErr.Temporary() //nolint:staticcheck
	}

	return false
}

type retiredCloseBody struct {
	io.ReadCloser

	once    sync.Once
	onClose func()
}

func (b *retiredCloseBody) Close() error {
	err := b.ReadCloser.Close()

	b.once.Do(func() {
		if b.onClose != nil {
			b.onClose()
		}
	})

	return err
}

func closeTransportIdle(rt http.RoundTripper) {
	type idleCloser interface {
		CloseIdleConnections()
	}

	if c, ok := rt.(idleCloser); ok {
		c.CloseIdleConnections()
	}
}

type timedTransport struct {
	mu         sync.RWMutex
	base       http.RoundTripper
	newBase    func() http.RoundTripper
	gen        uint64
	logger     *logrus.Entry
	authToken  *atomic.Pointer[string]
	redactLogs *atomic.Int32
	stats      *apiStatsCounters
}

func (t *timedTransport) currentBase() (http.RoundTripper, uint64) {
	t.mu.RLock()
	base := t.base
	gen := t.gen
	t.mu.RUnlock()

	return base, gen
}

func (t *timedTransport) closeIfRetired(gen uint64, base http.RoundTripper) {
	t.mu.RLock()
	retired := t.gen != gen
	t.mu.RUnlock()

	if retired {
		closeTransportIdle(base)
	}
}

func (t *timedTransport) CloseIdleConnections() {
	base, _ := t.currentBase()
	closeTransportIdle(base)
}

// ResetConnections replaces the underlying HTTP transport with a fresh
// connection pool and closes idle sockets on the retired pool. Swapping pools
// ensures post-wake REST calls (such as GetMe inside reconnectWs) never
// multiplex onto a dead pre-sleep HTTP/2 ClientConn that still had an active
// stream when reset ran (where CloseIdleConnections alone is a no-op).
func (t *timedTransport) ResetConnections() {
	t.mu.Lock()
	oldBase := t.base

	switch {
	case t.newBase != nil:
		t.base = t.newBase()
		t.gen++
	case oldBase != nil:
		if tr, ok := oldBase.(*http.Transport); ok {
			t.base = tr.Clone()
			t.gen++
		}
	}

	t.mu.Unlock()

	closeTransportIdle(oldBase)
}

func (t *timedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.authToken != nil && !strings.HasSuffix(req.URL.Path, "/users/login") && !strings.HasSuffix(req.URL.Path, "/users/logout") {
		if tok := t.authToken.Load(); tok != nil && *tok != "" {
			req = req.Clone(req.Context())
			req.Header.Set(model.HeaderAuth, model.HeaderBearer+" "+*tok)
		}
	}

	base, gen := t.currentBase()

	start := time.Now()

	resp, err := base.RoundTrip(req)

	duration := time.Since(start)
	t.stats.recordHTTP(duration, resp, err)

	if entryEnabled(t.logger, logrus.WarnLevel) {
		// Only the path is logged, the query string can carry credentials.
		level := redactLevelFromAtomic(t.redactLogs)

		var logPath string
		if req != nil && req.URL != nil {
			logPath = redactAPIPath(level, req.URL.EscapedPath())
		}

		if err != nil {
			t.logger.Warnf("%s %s: %s (%s)", req.Method, logPath, redactErrValue(level, err), duration.Round(time.Millisecond))
		} else {
			t.logger.Warnf("%s %s: %d (%s)", req.Method, logPath, resp.StatusCode, duration.Round(time.Millisecond))
		}
	}

	if err != nil {
		t.closeIfRetired(gen, base)

		return nil, &timedError{
			err:      err,
			duration: duration,
		}
	}

	if resp != nil && resp.Body != nil {
		resp.Body = &retiredCloseBody{
			ReadCloser: resp.Body,
			onClose: func() {
				t.closeIfRetired(gen, base)
			},
		}
	}

	return resp, nil
}

func newBaseAPIv4Transport(timeout int, skipTLSVerify bool) *http.Transport {
	return &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: skipTLSVerify, //nolint:gosec
		},
		Proxy: http.ProxyFromEnvironment,

		// https://github.com/golang/go/issues/39299
		DialContext: (&net.Dialer{
			Timeout:   time.Second * time.Duration(timeout),
			KeepAlive: defaultTCPKeepAlive,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   time.Second * time.Duration(timeout),
		ExpectContinueTimeout: 1 * time.Second,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: defaultH2SendPingTimeout,
			PingTimeout:     defaultH2PingTimeout,
		},

		// Additional tuning
		MaxIdleConnsPerHost: 10,

		DisableCompression: true,
	}
}

func (m *Client) newAPIv4Client(withAuthOverride bool) *model.Client4 {
	uriScheme := schemeHTTPS
	if m.NoTLS {
		uriScheme = schemeHTTP
	}

	client := model.NewAPIv4Client(uriScheme + m.Server)

	timeout := m.Timeout
	if timeout == 0 {
		timeout = 10
	}

	skipTLSVerify := m.SkipTLSVerify
	newBase := func() http.RoundTripper {
		return newBaseAPIv4Transport(timeout, skipTLSVerify)
	}

	var authOverride *atomic.Pointer[string]
	if withAuthOverride {
		authOverride = &m.authToken
	}

	client.HTTPClient.Transport = &timedTransport{
		base:       newBase(),
		newBase:    newBase,
		logger:     m.apiLogger,
		authToken:  authOverride,
		redactLogs: &m.redactLogs,
		stats:      &m.apiStats,
	}
	client.HTTPClient.Timeout = time.Second * time.Duration(timeout)

	if m.UserAgent != "" {
		client.HTTPHeader = map[string]string{
			"User-Agent": m.UserAgent,
		}
	}

	return client
}

func (m *Client) currentAuthToken() string {
	if tok := m.authToken.Load(); tok != nil && *tok != "" {
		return *tok
	}

	m.RLock()
	client := m.Client
	m.RUnlock()

	if client != nil {
		return client.AuthToken
	}

	return ""
}

func (m *Client) storeAuthToken(token string) {
	if token == "" {
		return
	}

	tok := token
	m.authToken.Store(&tok)
}

func (m *Client) initClient(ctx context.Context, b *backoff.Backoff) error {
	if m.Timeout == 0 {
		m.Timeout = 10
	}

	// Only create m.Client on initial login so concurrent HTTP/WS callers never
	// race against m.Client pointer reassignment during reconnects.
	m.Lock()
	if m.Client == nil {
		m.Client = m.newAPIv4Client(true)
	}
	m.Unlock()

	// handle MMAUTHTOKEN and personal token
	err := m.handleLoginToken()
	if err != nil {
		return err
	}

	// check if server alive, retry until
	err = m.serverAlive(ctx, b)
	if err != nil {
		return err
	}

	return nil
}

func (m *Client) handleLoginToken() error {
	switch {
	case strings.Contains(m.Pass, model.SessionCookieToken):
		token := strings.Split(m.Pass, model.SessionCookieToken+"=")
		if len(token) != 2 {
			return errors.New("incorrect MMAUTHTOKEN. valid input is MMAUTHTOKEN=yourtoken")
		}

		m.Token = token[1]
		m.CookieToken = true
	case strings.Contains(m.Pass, "token="):
		token := strings.Split(m.Pass, "token=")
		if len(token) != 2 {
			return errors.New("incorrect personal token. valid input is token=yourtoken")
		}

		m.Token = token[1]
	}

	return nil
}

func formatNegotiatedProto(p *string) string {
	if p == nil || *p == "" {
		return "HTTP/1.1"
	}

	if *p == "h2" {
		return "HTTP/2.0"
	}

	return *p
}

func cloneProbeHeaders(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}

	dst := make(map[string]string, len(src))
	for k, v := range src {
		if strings.EqualFold(k, model.HeaderAuth) || strings.EqualFold(k, "Cookie") {
			continue
		}

		dst[k] = v
	}

	if len(dst) == 0 {
		return nil
	}

	return dst
}

func newProtoTrace(negotiatedProto *atomic.Pointer[string]) *httptrace.ClientTrace {
	record := func(proto string) {
		if proto != "" {
			p := proto
			negotiatedProto.Store(&p)
		}
	}

	return &httptrace.ClientTrace{
		TLSHandshakeDone: func(state tls.ConnectionState, err error) {
			if err == nil {
				record(state.NegotiatedProtocol)
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			if negotiatedProto.Load() != nil {
				return
			}

			if tc, ok := info.Conn.(interface{ ConnectionState() tls.ConnectionState }); ok {
				record(tc.ConnectionState().NegotiatedProtocol)
			}
		},
	}
}

func (m *Client) newServerAliveClient() (*model.Client4, func()) {
	m.RLock()
	sharedClient := m.Client
	m.RUnlock()

	if sharedClient != nil && sharedClient.HTTPClient != nil && sharedClient.HTTPClient.Transport != nil {
		probeClient := model.NewAPIv4Client(sharedClient.URL)
		probeClient.HTTPClient = &http.Client{
			Transport: sharedClient.HTTPClient.Transport,
			Timeout:   sharedClient.HTTPClient.Timeout,
		}
		probeClient.HTTPHeader = cloneProbeHeaders(sharedClient.HTTPHeader)

		return probeClient, nil
	}

	probeClient := m.newAPIv4Client(false)

	return probeClient, probeClient.HTTPClient.CloseIdleConnections
}

func (m *Client) serverAlive(ctx context.Context, b *backoff.Backoff) error {
	if b != nil {
		defer b.Reset()
	}

	var negotiatedProto atomic.Pointer[string]

	traceCtx := httptrace.WithClientTrace(ctx, newProtoTrace(&negotiatedProto))

	// Probe with an unauthenticated ephemeral Client4 that shares only m.Client's
	// HTTP Transport (with Jar: nil) when available so the TLS + HTTP/2 connection
	// established here is reused immediately by the subsequent GetMe/Login request
	// without mutating m.Client.AuthToken or sending Authorization/MMAUTHTOKEN
	// cookies to /users/logout.
	probeClient, cleanup := m.newServerAliveClient()
	if cleanup != nil {
		defer cleanup()
	}

	retryCount := 0

	for {
		if m.IsAborted(ctx) || ctx.Err() != nil {
			return errors.New("login aborted")
		}

		// bogus call to get the serverversion
		m.apiLogger.Debugf("serverAlive: Logout check #%d", retryCount)

		resp, err := probeClient.Logout(traceCtx)

		// Success condition: No error, and we have a server version
		if err == nil && resp != nil && resp.ServerVersion != "" {
			proto := formatNegotiatedProto(negotiatedProto.Load())

			m.logger.Infof("Found version %s (protocol: %s)", resp.ServerVersion, proto)

			return nil
		}

		// If the API succeeded but the server version is empty,
		// we construct an error so HandleRetry knows to back off.
		if err == nil {
			err = errors.New("server up but returned empty ServerVersion")
		}

		// We use a higher maxLimit here (e.g. 30) because a server restart can
		// take a few minutes. 30 retries = ~7.5 minutes of total backoff time.
		shouldRetry, hErr := m.HandleRetry(ctx, "serverAlive", err, retryCount, 30, resp)
		if hErr == nil && shouldRetry {
			retryCount++
			continue
		}

		m.logger.Errorf("serverAlive check failed: %v", m.redactErr(err))

		return err
	}
}

// initUserTeams fetches the user's teams, updates m.OtherTeams / m.Team, and
// returns the teams whose user caches are missing or stale.
func (m *Client) initUserTeams(ctx context.Context) ([]*model.Team, error) {
	m.Lock()
	if m.OtherTeams == nil {
		m.OtherTeams = make(map[string]*Team)
	}

	userID := m.User.Id
	m.Unlock()

	var teams []*model.Team

	retryCount := 0

	for {
		var (
			resp *model.Response
			err  error
		)

		m.apiLogger.Debugf("initUser: GetTeamsForUser: UserID %s #%d", userID, retryCount)

		teams, resp, err = m.Client.GetTeamsForUser(ctx, userID, "")
		if err == nil {
			break
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "GetTeamsForUser", err, retryCount, 10, resp)
		if hErr == nil && shouldRetry {
			retryCount++
			continue
		}

		return nil, err
	}

	var teamsToFetch []*model.Team

	activeTeamIDs := make(map[string]struct{}, len(teams))

	for _, team := range teams {
		if m.IsAborted(ctx) {
			return nil, errors.New("login aborted")
		}

		activeTeamIDs[team.Id] = struct{}{}

		if m.registerTeam(team) {
			teamsToFetch = append(teamsToFetch, team)
		}
	}

	m.pruneDepartedTeams(activeTeamIDs)

	return teamsToFetch, nil
}

func (m *Client) pruneDepartedTeams(activeTeamIDs map[string]struct{}) {
	var removed []string

	m.Lock()
	for teamID := range m.OtherTeams {
		if _, ok := activeTeamIDs[teamID]; !ok {
			delete(m.OtherTeams, teamID)
			removed = append(removed, teamID)
		}
	}

	if m.Team != nil {
		if _, ok := activeTeamIDs[m.Team.ID]; !ok {
			if !slices.Contains(removed, m.Team.ID) {
				removed = append(removed, m.Team.ID)
			}

			m.Team = nil
		}
	}
	m.Unlock()

	if len(removed) == 0 {
		return
	}

	myID := m.currentUserID()

	m.Users.mu.Lock()
	for _, teamID := range removed {
		if myID != "" {
			m.removeUserFromTeamChannelsLocked(teamID, myID, true)
		}

		delete(m.Users.publicChannelsSynced, teamID)
		delete(m.Users.teams, teamID)
	}
	m.Users.mu.Unlock()
}

func (m *Client) removeDepartedTeam(teamID string) {
	if teamID == "" {
		return
	}

	m.Lock()
	delete(m.OtherTeams, teamID)

	if m.Team != nil && m.Team.ID == teamID {
		m.Team = nil
	}
	m.Unlock()

	m.Users.mu.Lock()
	delete(m.Users.publicChannelsSynced, teamID)
	delete(m.Users.teams, teamID)
	m.Users.mu.Unlock()
}

func (m *Client) registerTeam(team *model.Team) bool {
	m.Lock()

	existingTeam, exists := m.OtherTeams[team.Id]
	if team.Name == m.Credentials.Team {
		if !exists {
			m.logger.Infof("found our team %s (id: %s)", m.redactTeam(team.Name), team.Id)
		} else if entryEnabled(m.logger, logrus.DebugLevel) {
			m.logger.Debugf("found our team %s (id: %s)", m.redactTeam(team.Name), team.Id)
		}
	}

	needUsers := !exists || existingTeam.LastUserSync.IsZero() ||
		(m.ForceSyncOnReconnect && time.Since(existingTeam.LastUserSync) >= max(0, m.CacheClearCutoff))

	var cacheAge time.Duration
	if exists && !needUsers {
		cacheAge = time.Since(existingTeam.LastUserSync)
	}

	if !exists {
		existingTeam = &Team{
			Team: team,
			ID:   team.Id,
		}
		m.OtherTeams[team.Id] = existingTeam
	} else {
		existingTeam.Team = team
	}

	if team.Name == m.Credentials.Team {
		m.Team = existingTeam
	}

	m.Unlock()

	if !needUsers && entryEnabled(m.logger, logrus.DebugLevel) {
		m.logger.Debugf("skipping user fetch for team %s: cache is only %v old", m.redactTeam(team.Name), cacheAge.Round(time.Second))
	}

	return needUsers
}

func (m *Client) connectWebSocket(ctx context.Context, overlapStatuses bool) error {
	if !overlapStatuses {
		// Connect websocket without blocking on GetStatuses; prefetchTeamsUsers
		// will populate statuses once background team user loading finishes.
		return m.wsConnect(ctx)
	}

	// Statuses are fetched over HTTP, so overlap them with the websocket handshake.
	m.logger.Trace("requesting initial user statuses for cache")

	statusesDone := make(chan struct{})

	go func() {
		defer close(statusesDone)

		_ = m.GetStatuses(ctx)
	}()

	// Connect websocket using the short-lived Login operation context.
	// If the login operation is canceled, this will cleanly abort.
	err := m.wsConnect(ctx)

	<-statusesDone

	return err
}

func (m *Client) startAsyncUserPrefetch(bgCtx context.Context, teamsToFetch []*model.Team) {
	if !m.AsyncUserPrefetch {
		return
	}

	if len(teamsToFetch) > 0 {
		go m.prefetchTeamsUsers(bgCtx, teamsToFetch)

		return
	}

	if m.OnUsersLoaded != nil {
		go m.OnUsersLoaded()
	}
}

func (m *Client) fetchTeamsUsersSync(ctx context.Context, teams []*model.Team) error {
	for _, team := range teams {
		err := m.fetchTeamUsers(ctx, team)
		if err != nil {
			return err
		}
	}

	return nil
}

func (m *Client) fetchTeamUsers(ctx context.Context, team *model.Team) error {
	const batchSize = mattermostPerPageMax

	if entryEnabled(m.logger, logrus.TraceLevel) {
		m.logger.Tracef("fetching users for team %s (cache expired or missing)", m.redactTeam(team.Name))
	}

	teamUsers := make(map[string]struct{}, batchSize)

	for idx := 0; ; idx++ {
		count, err := m.fetchTeamUsersPage(ctx, team, idx, batchSize, teamUsers)
		if err != nil {
			return err
		}

		if count < batchSize {
			break
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}
	}

	m.logger.Infof("found %d users in team %s", len(teamUsers), m.redactTeam(team.Name))

	m.Users.mu.Lock()
	if m.Users.teams == nil {
		m.Users.teams = make(map[string]map[string]struct{})
	}

	m.Users.teams[team.Id] = teamUsers
	m.Users.lastUpdated.Store(time.Now().Unix())
	m.Users.mu.Unlock()

	m.Lock()
	if t, ok := m.OtherTeams[team.Id]; ok {
		t.LastUserSync = time.Now()
	}
	m.Unlock()

	return nil
}

func (m *Client) fetchTeamUsersPage(ctx context.Context, team *model.Team, idx, batchSize int, teamUsers map[string]struct{}) (int, error) {
	pageRetryCount := 0

	for {
		if m.IsAborted(ctx) {
			return 0, errors.New("login aborted")
		}

		query := "/users?in_team=" + team.Id + "&page=" + strconv.Itoa(idx) + "&per_page=" + strconv.Itoa(batchSize)
		m.apiLogger.Debugf("initUser: DoAPIGet: query %s #%d", query, pageRetryCount)

		resp, err := m.Client.DoAPIGet(ctx, query, "")
		if err != nil {
			var mResp *model.Response
			if resp != nil {
				mResp = model.BuildResponse(resp)

				if resp.Body != nil {
					resp.Body.Close()
				}
			}

			shouldRetry, hErr := m.HandleRetry(ctx, "GetUsersInTeam", err, pageRetryCount, 10, mResp)
			if hErr == nil && shouldRetry {
				pageRetryCount++
				continue
			}

			m.logger.Errorf("failed to fetch users for team %s: %v", m.redactTeam(team.Name), m.redactErr(err))

			return 0, err
		}

		count, jsonErr := m.updateUsersFromJSON(resp.Body, func(u *model.User) {
			teamUsers[u.Id] = struct{}{}
		})
		resp.Body.Close()

		if jsonErr != nil {
			return 0, jsonErr
		}

		return count, nil
	}
}

func (m *Client) prefetchTeamsUsers(ctx context.Context, teams []*model.Team) {
	defer func() {
		if m.OnUsersLoaded != nil && ctx.Err() == nil && !m.IsAborted(ctx) {
			m.OnUsersLoaded()
		}
	}()

	for _, team := range teams {
		if ctx.Err() != nil || m.IsAborted(ctx) {
			return
		}

		err := m.fetchTeamUsers(ctx, team)
		if err != nil {
			if ctx.Err() != nil || m.IsAborted(ctx) {
				return
			}

			m.logger.Warnf("background user prefetch stopped for team %s: %v", m.redactTeam(team.Name), m.redactErr(err))
		}
	}

	if ctx.Err() == nil && !m.IsAborted(ctx) {
		m.logger.Trace("requesting user statuses after background user prefetch")
		_ = m.GetStatuses(ctx)
	}
}

func (m *Client) initUserChannels(ctx context.Context, firstConnection bool) error {
	err := m.UpdateChannels(ctx)
	if err != nil {
		return err
	}

	m.RLock()

	primaryTeamID := ""
	if m.Team != nil {
		primaryTeamID = m.Team.ID
	}

	teams := make([]*Team, 0, len(m.OtherTeams))
	for _, t := range m.OtherTeams {
		teams = append(teams, t)
	}

	m.RUnlock()

	logf := m.logger.Debugf
	if firstConnection {
		logf = m.logger.Infof
	}

	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	for _, t := range teams {
		var joinedChannels, directMessages, publicCount int

		for id, ch := range m.Users.channelData {
			isTeamlessDM := ch.TeamId == "" && (ch.Type == model.ChannelTypeDirect || ch.Type == model.ChannelTypeGroup)
			if ch.TeamId != t.ID && (!isTeamlessDM || t.ID != primaryTeamID) {
				continue
			}

			if _, joined := m.Users.joinedChannels[id]; joined {
				switch ch.Type {
				case model.ChannelTypeDirect, model.ChannelTypeGroup:
					directMessages++
				default:
					joinedChannels++
				}
			} else {
				publicCount++
			}
		}

		logf("found %d channels for user (%d channels, %d DMs/GMs) in team %s",
			joinedChannels+directMessages, joinedChannels, directMessages, m.redactTeam(t.Team.Name))

		if !m.LazyPublicChannels {
			logf("found %d public channels in team %s", publicCount, m.redactTeam(t.Team.Name))
		}
	}

	return nil
}

func isAuthFailureResponse(resp *model.Response) bool {
	return resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden)
}

func (m *Client) attemptLogin(ctx context.Context, firstConnection bool) (*model.User, *model.Response, string, error) {
	// On reconnect, authenticate through an ephemeral Client4 so concurrent
	// callers never race with m.Client.AuthToken / AuthType mutations.
	loginClient := m.Client
	if !firstConnection {
		loginClient = m.newAPIv4Client(false)
		defer loginClient.HTTPClient.CloseIdleConnections()
	}

	var (
		user *model.User
		resp *model.Response
		err  error
	)

	switch {
	case m.Token != "":
		user, resp, err = m.doLoginTokenWithClient(ctx, loginClient)
	case m.MFAToken != "":
		if !firstConnection {
			if tok := m.currentAuthToken(); tok != "" {
				m.apiLogger.Debug("doLogin: validate existing MFA session via GetMe")

				loginClient.AuthType = model.HeaderBearer
				loginClient.AuthToken = tok
				user, resp, err = loginClient.GetMe(ctx, "")

				return user, resp, tok, err
			}
		}

		m.apiLogger.Debug("doLogin: LoginWithMFA")
		user, resp, err = loginClient.LoginWithMFA(ctx, m.Credentials.Login, m.Pass, m.MFAToken)
	default:
		m.apiLogger.Debug("doLogin: Login")
		user, resp, err = loginClient.Login(ctx, m.Credentials.Login, m.Pass)
	}

	return user, resp, loginClient.AuthToken, err
}

func (m *Client) doLogin(ctx context.Context, firstConnection bool, b *backoff.Backoff) error {
	// b is kept for signature compatibility.
	if b != nil {
		defer b.Reset()
	}

	logmsg := "trying login"
	retryCount := 0

	for {
		if m.IsAborted(ctx) || ctx.Err() != nil {
			return errors.New("login aborted")
		}

		if entryEnabled(m.logger, logrus.DebugLevel) {
			m.logger.Debugf("%s %s %s %s #%d", logmsg, m.redactTeam(m.Credentials.Team), m.redactLogin(m.Credentials.Login), m.Server, retryCount)
		}

		user, resp, token, err := m.attemptLogin(ctx, firstConnection)
		if err == nil && user != nil {
			m.storeAuthToken(token)

			m.Lock()
			m.User = user
			m.Unlock()
			m.UpdateUser(user)

			return nil
		}

		//  Log the error and handle the firstConnection fail-fast behavior
		if err != nil && entryEnabled(m.logger, logrus.DebugLevel) {
			m.logger.Debug(m.redactErr(err))
		}

		// Construct an error if user is somehow nil but the HTTP request didn't fail
		if err == nil {
			err = errors.New("login succeeded but returned a nil user")
		}

		if firstConnection {
			return err
		}

		// Don't retry invalid credentials or forbidden accounts on reconnect.
		if isAuthFailureResponse(resp) {
			return fmt.Errorf("%w: %w", ErrAuthExpired, err)
		}

		// Let HandleRetry dictate if we should loop.
		// We use a high maxLimit (e.g., 60) so it can survive an extended server outage (like a 1-hour DB maintenance)
		shouldRetry, hErr := m.HandleRetry(ctx, "doLogin", err, retryCount, 60, resp)
		if hErr == nil && shouldRetry {
			logmsg = "retrying login"
			retryCount++

			continue
		}

		m.logger.Errorf("LOGIN failed: %v", m.redactErr(err))

		return err
	}
}

func (m *Client) doLoginTokenWithClient(ctx context.Context, client *model.Client4) (*model.User, *model.Response, error) {
	var (
		resp   *model.Response
		logmsg = "trying login"
		user   *model.User
		err    error
	)

	client.AuthType = model.HeaderBearer
	client.AuthToken = m.Token

	if m.CookieToken {
		m.logger.Debugf("%s with cookie (MMAUTH) token", logmsg)
		client.HTTPClient.Jar = m.createCookieJar(m.Token)
	} else {
		m.logger.Debugf("%s with personal token", logmsg)
	}

	m.apiLogger.Debug("doLoginToken: GetMe")

	user, resp, err = client.GetMe(ctx, "")
	if err != nil {
		return user, resp, err
	}

	if user == nil {
		m.logger.Error("LOGIN TOKEN: invalid token")

		return user, resp, errors.New("invalid token")
	}

	return user, resp, nil
}

func (m *Client) createCookieJar(token string) *cookiejar.Jar {
	jar, _ := cookiejar.New(nil)

	uriScheme := schemeHTTPS
	if m.NoTLS {
		uriScheme = schemeHTTP
	}

	cookieURL, err := url.Parse(uriScheme + m.Server)
	if err != nil || cookieURL == nil {
		return jar
	}

	domain := cookieURL.Hostname()
	if domain == "" {
		domain = m.Server
	}

	firstCookie := &http.Cookie{ //nolint:gosec
		Name:   "MMAUTHTOKEN",
		Value:  token,
		Path:   "/",
		Domain: domain,
	}

	jar.SetCookies(cookieURL, []*http.Cookie{firstCookie})

	return jar
}

func (m *Client) wsURL() string {
	if m.NoTLS {
		return "ws://" + m.Server
	}

	return "wss://" + m.Server
}

const (
	defaultTCPKeepAlive      = 30 * time.Second
	defaultH2SendPingTimeout = 45 * time.Second
	defaultH2PingTimeout     = 15 * time.Second
	defaultWSDialTimeout     = 15 * time.Second
	defaultWSHandshakeTime   = 45 * time.Second
	wsMaxReconnectBackoff    = 30 * time.Second
)

func (m *Client) wsDialer() *websocket.Dialer {
	dialTimeout := defaultWSDialTimeout
	handshakeTimeout := defaultWSHandshakeTime

	if m.Timeout > 0 {
		dialTimeout = time.Duration(m.Timeout) * time.Second
		handshakeTimeout = max(dialTimeout, defaultWSHandshakeTime)
	}

	return &websocket.Dialer{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: m.SkipTLSVerify, //nolint:gosec
			NextProtos:         []string{"http/1.1"},
		},
		Proxy:             http.ProxyFromEnvironment,
		EnableCompression: false,
		// Same as websocket.DefaultDialer, otherwise a server that never answers the handshake blocks forever.
		HandshakeTimeout: handshakeTimeout,
		NetDialContext: (&net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: defaultTCPKeepAlive,
		}).DialContext,
	}
}

func (m *Client) dialWs(wsurl string) (*model.WebSocketClient, error) {
	return model.NewWebSocketClientWithDialer(m.wsDialer(), wsurl, m.currentAuthToken())
}

func (m *Client) wsSnapshot() (*model.WebSocketClient, bool) {
	m.wsMu.RLock()
	defer m.wsMu.RUnlock()

	return m.WsClient, m.WsConnected
}

func (m *Client) wsSendSnapshot() (*model.WebSocketClient, chan struct{}, bool) {
	m.wsMu.RLock()
	ws := m.WsClient
	connected := m.WsConnected
	quit := m.WsQuit
	sem := m.wsSendSem
	m.wsMu.RUnlock()

	if ws == nil || !connected || quit {
		return nil, nil, false
	}

	if sem != nil {
		return ws, sem, true
	}

	m.wsMu.Lock()
	defer m.wsMu.Unlock()

	if m.WsClient == nil || !m.WsConnected || m.WsQuit {
		return nil, nil, false
	}

	if m.wsSendSem == nil {
		m.wsSendSem = make(chan struct{}, 1)
	}

	return m.WsClient, m.wsSendSem, true
}

func (m *Client) wsSendSnapshotFor(target *model.WebSocketClient) (chan struct{}, bool) {
	ws, sem, connected := m.wsSendSnapshot()
	if !connected || ws == nil || ws != target {
		return nil, false
	}

	return sem, true
}

func (m *Client) currentLoginContext() context.Context {
	if lc := m.loginCtx.Load(); lc != nil {
		return *lc
	}

	return nil
}

func (m *Client) sessionContext() context.Context {
	if m.Ctx != nil {
		return m.Ctx
	}

	return context.Background()
}

func (m *Client) wsSendContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(m.sessionContext(), wsSendTimeout)
}

func (m *Client) isWsQuit() bool {
	m.wsMu.RLock()
	quit := m.WsQuit
	m.wsMu.RUnlock()

	return quit
}

func (m *Client) setWsQuit(quit bool) {
	m.wsMu.Lock()
	m.WsQuit = quit
	m.wsMu.Unlock()
}

// installWs publishes a freshly dialed websocket. It refuses once the login that owns ctx was canceled or Logout ran:
// Logout cancels first and then closes whatever is published under wsMu, so a socket is either closed by Logout or
// refused here, and never left running without an owner. The caller closes a refused ws.
func (m *Client) installWs(ctx context.Context, ws *model.WebSocketClient) error {
	m.wsMu.Lock()
	defer m.wsMu.Unlock()

	if ctx.Err() != nil {
		return fmt.Errorf("websocket install aborted: %w", ctx.Err())
	}

	if m.WsQuit {
		return errors.New("websocket install aborted: logged out")
	}

	m.resetSuspendWatchdog()
	m.WsClient = ws
	m.wsSendSem = make(chan struct{}, 1)
	m.WsConnected = true
	m.suspendClosedWs = nil

	return nil
}

func (m *Client) retireStalledWs(ws *model.WebSocketClient) {
	m.wsMu.Lock()
	if m.WsClient != ws {
		m.wsMu.Unlock()

		return
	}

	m.WsConnected = false
	m.wsMu.Unlock()

	discardWs(ws)
}

// discardWs closes a websocket whose listener is running. The listener closes its channels and stops the ping watchdog
// once the connection is gone, so draining ends. A socket that was never published still needs Listen called first,
// as only the listener's cleanup stops the watchdog.
func discardWs(ws *model.WebSocketClient) {
	// The SDK's Close waits for its writer, which is stuck in a write on a half-open connection until the transport
	// is closed, so close that first.
	_ = wsSafely(func() { _ = ws.Conn.Close() })
	_ = wsSafely(ws.Close)

	go drainChannel(ws.EventChannel)
	go drainChannel(ws.ResponseChannel)
}

// dialWsWithRetry dials a websocket with a short backoff, giving up after a few attempts so the caller can fall back.
func (m *Client) dialWsWithRetry(ctx context.Context) (*model.WebSocketClient, error) {
	const maxAttempts = 5

	b := &backoff.Backoff{
		Min:    time.Second,
		Max:    8 * time.Second,
		Jitter: true,
	}

	wsurl := m.wsURL()

	for attempt := 1; ; attempt++ {
		ws, err := m.dialWs(wsurl)
		if err == nil {
			return ws, nil
		}

		if attempt == maxAttempts {
			return nil, fmt.Errorf("websocket reconnect failed after %d attempts: %w", maxAttempts, err)
		}

		d := b.Duration()

		m.logger.Warnf("websocket reconnect %d/%d failed: %s, retrying in %s", attempt, maxAttempts, m.redactErr(err), d)

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("websocket reconnect aborted: %w", ctx.Err())
		case <-time.After(d):
		}
	}
}

// resetHTTPForWsReconnect replaces pooled HTTP/2 transports unless
// handleSuspendResume already swapped the pool for old.
func (m *Client) resetHTTPForWsReconnect(old *model.WebSocketClient) {
	m.wsMu.RLock()
	alreadyReset := old != nil && m.suspendClosedWs == old
	m.wsMu.RUnlock()

	if !alreadyReset {
		m.resetHTTPConnections()
	}
}

// reconnectWs replaces a dead websocket in place, keeping the HTTP session and the caches. old is the client the caller
// saw fail; if it was already replaced by another goroutine, there is nothing left to do.
func (m *Client) reconnectWs(ctx context.Context, old *model.WebSocketClient) error {
	m.wsReconnectMu.Lock()
	defer m.wsReconnectMu.Unlock()

	if current, _ := m.wsSnapshot(); current != old {
		return nil
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	m.resetHTTPForWsReconnect(old)

	// Only an invalid session needs a full login; a transient network error is covered by the dial retries below.
	_, resp, err := m.Client.GetMe(ctx, "")
	if err != nil && resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
		if m.cannotAutoRelogin() {
			return fmt.Errorf("%w: session no longer valid: %w", ErrAuthExpired, err)
		}

		return fmt.Errorf("session no longer valid: %w", err)
	}

	// A full reconnect doesn't take wsReconnectMu, so it may have replaced the socket during GetMe.
	m.wsMu.Lock()
	if ctx.Err() != nil || m.WsClient != old {
		m.wsMu.Unlock()

		return nil
	}

	m.WsConnected = false
	m.wsMu.Unlock()

	if old != nil {
		// The reader blocks on full channels until they are drained, see Logout.
		discardWs(old)
	}

	ws, err := m.dialWsWithRetry(ctx)
	if err != nil {
		return err
	}

	err = m.installWs(ctx, ws)
	if err != nil {
		// Listen so the SDK's cleanup runs on close, see discardWs.
		ws.Listen()
		discardWs(ws)

		return err
	}

	ws.Listen()

	prevActivity := m.lastWsActivity.Load()
	m.lastWsActivity.Store(time.Now().Unix())
	m.connectedAt.Store(time.Now().Unix())

	m.logger.Info("websocket reconnected in place")

	go m.resyncAfterWsReconnect(m.beginResync(ctx), ws, prevActivity)

	return nil
}

// beginResync returns the context of the resync for a newly installed websocket, canceling the resync of the previous
// one, so that only one resync is ever running.
func (m *Client) beginResync(ctx context.Context) context.Context {
	m.wsMu.Lock()
	defer m.wsMu.Unlock()

	if m.resyncCancel != nil {
		m.resyncCancel()
	}

	resyncCtx, cancel := context.WithCancel(ctx)
	m.resyncCancel = cancel

	return resyncCtx
}

func (m *Client) isCurrentWs(ws *model.WebSocketClient) bool {
	current, _ := m.wsSnapshot()

	return current == ws
}

// resyncAfterWsReconnect catches up on what was missed while the websocket was down. Refreshing the channels updates
// LastPostAt, which OnWsConnect consumers rely on to replay missed posts: GetPostsSince skips channels whose cached
// LastPostAt is stale, so replaying after a failed refresh would silently lose posts. If the refresh keeps failing,
// fall back to a full reconnect, which replays through Login.
func (m *Client) resyncAfterWsReconnect(ctx context.Context, ws *model.WebSocketClient, offlineSinceUnix int64) {
	const maxAttempts = 3

	m.flushChannelUserCacheOnReconnect(offlineSinceUnix)

	var err error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		err = m.UpdateChannels(ctx)
		if err == nil {
			break
		}

		if ctx.Err() != nil {
			return
		}

		m.logger.Warnf("websocket reconnect: updating channels failed %d/%d: %s", attempt, maxAttempts, m.redactErr(err))

		if attempt == maxAttempts {
			break
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(attempt) * 2 * time.Second):
		}
	}

	if err != nil {
		// A newer socket has superseded this resync, and its own resync is in charge of recovery.
		if ctx.Err() != nil || !m.isCurrentWs(ws) {
			return
		}

		m.logger.Warnf("websocket reconnect: channel refresh failed, falling back to full reconnect")
		m.Reconnect(ctx)

		return
	}

	err = m.resyncStatuses(ctx, ws)
	if err != nil {
		return
	}

	if ctx.Err() != nil || !m.isCurrentWs(ws) {
		return
	}

	if m.OnWsConnect != nil {
		m.OnWsConnect()
	}
}

func (m *Client) resyncStatuses(ctx context.Context, ws *model.WebSocketClient) error {
	// GetStatuses only fetches users missing from the cache, so ask for everyone. The responses update the cache.
	m.Users.mu.RLock()
	userIDs := make([]string, 0, len(m.Users.users))

	for id := range m.Users.users {
		userIDs = append(userIDs, id)
	}

	m.Users.mu.RUnlock()

	err := m.wsGetStatusesByIds(ctx, ws, userIDs)
	if err != nil {
		if ctx.Err() == nil && m.isCurrentWs(ws) {
			loginCtx := m.currentLoginContext()
			if loginCtx != nil && loginCtx.Err() == nil {
				m.logger.Warnf("websocket reconnect: status refresh failed, recovering websocket: %v", m.redactErr(err))
				//nolint:contextcheck // recovery must survive resync context replacement while stopping on logout
				m.recoverWs(loginCtx, ws)
			}
		}

		return err
	}

	return nil
}

// recoverWs re-establishes only the websocket, and falls back to a full Reconnect if that fails. It reports whether
// the websocket was recovered, i.e. whether the goroutines of the current login are still valid.
func (m *Client) recoverWs(ctx context.Context, old *model.WebSocketClient) bool {
	if ctx.Err() != nil {
		return false
	}

	m.wsReconnecting.Add(1)
	defer m.wsReconnecting.Add(-1)

	err := m.reconnectWs(ctx, old)
	if err == nil {
		return true
	}

	if errors.Is(err, ErrAuthExpired) || m.sessionExpired.Load() {
		m.handleSessionExpired(err)

		return false
	}

	if ctx.Err() != nil {
		return false
	}

	m.logger.Warnf("websocket reconnect failed, falling back to full reconnect: %s", m.redactErr(err))
	m.Reconnect(ctx)

	return false
}

//nolint:funlen
func (m *Client) wsConnect(ctx context.Context) error {
	b := &backoff.Backoff{
		Min:    time.Second,
		Max:    wsMaxReconnectBackoff,
		Jitter: true,
	}

	m.wsMu.Lock()
	m.WsConnected = false
	m.wsMu.Unlock()

	wsScheme := "wss://"

	if m.NoTLS {
		wsScheme = "ws://"
	}

	// setup websocket connection
	wsurl := wsScheme + m.Server
	// + model.API_URL_SUFFIX_V4
	// + "/websocket"
	header := http.Header{}
	header.Set(model.HeaderAuth, "BEARER "+m.currentAuthToken())

	m.logger.Tracef("WsClient: making connection: %s", wsurl)

	var wsClient *model.WebSocketClient

	for {
		if ctx.Err() != nil {
			m.logger.Errorf("wsConnect aborted: %v", ctx.Err())
			return fmt.Errorf("wsConnect aborted: %w", ctx.Err())
		}

		if m.isWsQuit() || m.loggedOut.Load() {
			return errors.New("wsConnect aborted: logged out")
		}

		ws, err := m.dialWs(wsurl)
		if err != nil {
			d := b.Duration()

			if entryEnabled(m.logger, logrus.DebugLevel) {
				m.logger.Debugf("WSS: %s, reconnecting in %s", m.redactErr(err), d)
			}

			select {
			case <-ctx.Done():
				return fmt.Errorf("wsConnect aborted: %w", ctx.Err())
			case <-time.After(d):
			}

			continue
		}

		// Only set m.WsClient once connected: a failed attempt returns nil, which WsReceiver crashes on.
		err = m.installWs(ctx, ws)
		if err != nil {
			// Listen so the SDK's cleanup runs on close, see discardWs.
			ws.Listen()
			discardWs(ws)

			return err
		}

		wsClient = ws

		break
	}

	wsClient.Listen()

	m.lastWsActivity.Store(time.Now().Unix())
	m.connectedAt.Store(time.Now().Unix())

	m.logger.Debug("WsClient: connected")

	return nil
}

//nolint:funcorder
func (m *Client) doCheckAlive(ctx context.Context) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("websocket ping panic (connection closed): %v", r)
		}
	}()

	connectedUnix := m.connectedAt.Load()
	uptime := time.Since(time.Unix(connectedUnix, 0)).Round(time.Second)

	lastActiveUnix := m.lastWsActivity.Load()
	timeSinceActivity := time.Since(time.Unix(lastActiveUnix, 0))

	if timeSinceActivity >= 0 && timeSinceActivity < 10*time.Second {
		m.logger.Tracef("websocket is active (last event %v ago; up %s), skipping ping", timeSinceActivity.Round(time.Second), uptime)
		return nil
	}

	if timeSinceActivity < 0 {
		// Backward wall-clock jump (e.g. NTP step): re-anchor lastWsActivity out of
		// the future before pinging so a healthy socket's pong restores the current
		// clock while a half-open socket still hits the 45s silence check on later ticks.
		m.lastWsActivity.CompareAndSwap(lastActiveUnix, time.Now().Add(-15*time.Second).Unix())
	}

	if timeSinceActivity < 45*time.Second {
		// Send a ping down the websocket to try to keep it active/alive
		if ws, sem, connected := m.wsSendSnapshot(); ws != nil && connected {
			m.logger.Tracef("websocket has been quiet (last event %v ago; up %s), sending websocket ping", timeSinceActivity.Round(time.Second), uptime)

			pingCtx, cancel := context.WithTimeout(ctx, wsSendTimeout)
			defer cancel()

			return m.wsSend(pingCtx, ws, sem, func() { ws.SendMessage("ping", nil) })
		}
	}

	m.logger.Tracef("websocket has been quiet (last event %v ago; up %s), falling back to HTTP GetPing", timeSinceActivity.Round(time.Second), uptime)
	m.apiLogger.Debug("doCheckAlive: GetPing")

	_, _, err = m.Client.GetPing(ctx)
	if err != nil {
		m.logger.Warnf("fallback HTTP ping failed (up %s): %s", uptime, m.redactErr(err))
		return fmt.Errorf("fallback HTTP ping failed (up %s): %w", uptime, err)
	}

	// The server answers every websocket ping, so a socket silent for this long is dead even though the session is fine.
	// Don't refresh lastWsActivity here: that would hide a half-open connection forever.
	return fmt.Errorf("websocket silent for %v despite pings (up %s)", timeSinceActivity.Round(time.Second), uptime)
}

func (m *Client) isReconnectInProgress() bool {
	if m.reconnectBusy.Load() || m.wsReconnecting.Load() > 0 {
		return true
	}

	m.wsMu.RLock()
	inProgress := !m.WsConnected || (m.WsClient != nil && m.suspendClosedWs == m.WsClient)
	m.wsMu.RUnlock()

	return inProgress
}

func (m *Client) checkAlive(ctx context.Context, aliveChan chan<- bool) {
	// Frequent enough to keep proxies and NATs from dropping an idle connection.
	ticker := time.NewTicker(time.Second * 15)
	defer ticker.Stop()

	m.checkAliveLoop(ctx, ticker.C, time.Second*2, aliveChan)
}

func (m *Client) checkAliveOnce(ctx context.Context, retryDelay time.Duration) (bool, bool) {
	var err error

	for i := range 3 {
		if m.isReconnectInProgress() {
			m.logger.Debug("checkAlive: aborting alive check while reconnect is in progress")

			return false, false
		}

		err = m.doCheckAlive(ctx)
		if err == nil {
			return true, true
		}

		if m.isReconnectInProgress() {
			m.logger.Debug("checkAlive: aborting alive check while reconnect is in progress")

			return false, false
		}

		if i < 2 {
			m.logger.Warnf("alive check failed, retrying %d/3: %s", i+1, m.redactErr(err))

			select {
			case <-ctx.Done():
				m.logger.Debugf("checkAlive: ctx.Done() triggered during backoff")

				return false, false
			case <-time.After(retryDelay):
			}
		}
	}

	m.logger.Errorf("connection not alive: %s", m.redactErr(err))

	return false, true
}

func (m *Client) checkAliveLoop(ctx context.Context, tickCh <-chan time.Time, retryDelay time.Duration, aliveChan chan<- bool) {
	for {
		select {
		case <-ctx.Done():
			m.logger.Debugf("checkAlive: ctx.Done() triggered")

			return
		case <-tickCh:
			if m.isReconnectInProgress() {
				m.logger.Debug("checkAlive: skipping alive check while reconnect is in progress")

				continue
			}

			alive, report := m.checkAliveOnce(ctx, retryDelay)
			if !report {
				continue
			}

			// checkConnection stops receiving once ctx is done, don't block forever on it.
			select {
			case aliveChan <- alive:
			case <-ctx.Done():
				m.logger.Debugf("checkAlive: ctx.Done() triggered while reporting")

				return
			}
		}
	}
}

func (m *Client) checkConnection(ctx context.Context) {
	aliveChan := make(chan bool)
	go m.checkAlive(ctx, aliveChan)

	m.checkConnectionLoop(ctx, aliveChan, time.Second*10)
}

func (m *Client) checkConnectionLoop(ctx context.Context, aliveChan <-chan bool, recoveryDelay time.Duration) {
	for {
		select {
		case alive := <-aliveChan:
			if alive {
				continue
			}

			select {
			case <-ctx.Done():
				m.logger.Debug("checkConnection: ctx.Done() triggered during reconnect wait, exiting")

				return
			case <-time.After(recoveryDelay):
			}

			if m.isReconnectInProgress() {
				m.logger.Debug("checkConnection: skipping recovery while reconnect is in progress")

				continue
			}

			ws, _ := m.wsSnapshot()

			if m.doCheckAlive(ctx) == nil || m.isReconnectInProgress() {
				continue
			}

			if m.OnWsDisconnect != nil && m.isCurrentWs(ws) && !m.isWsQuit() && !m.loggedOut.Load() && ctx.Err() == nil {
				m.OnWsDisconnect(errors.New("connection alive check failed"))
			}

			m.recoverWs(ctx, ws)
		case <-ctx.Done():
			m.logger.Debug("checkConnection: ctx.Done() triggered, exiting")

			return
		}
	}
}

// WsReceiver implements the core loop that manages the connection to the chat server. In
// case of a disconnect it will try to reconnect. A call to this method is blocking until
// the 'WsQuite' field of the MMClient object is set to 'true'.
//
//nolint:funlen,gocognit,gocyclo
func (m *Client) WsReceiver(ctx context.Context) {
	m.logger.Debug("starting WsReceiver")

	for {
		// Snapshot: recoverWs may swap m.WsClient, and the select must not mix channels of two clients.
		ws, _ := m.wsSnapshot()
		if ws == nil {
			return
		}

		select {
		case event := <-ws.EventChannel:
			if event == nil {
				// The reader sets ListenError before closing EventChannel, so
				// reading ws.ListenError here is race-free.
				discErr := m.classifyWsCloseError(ws)

				if m.OnWsDisconnect != nil && m.isCurrentWs(ws) && !m.isWsQuit() && !m.loggedOut.Load() && ctx.Err() == nil {
					m.OnWsDisconnect(discErr)
				}

				// The reader closes its channels when the connection dies.
				if m.recoverWs(ctx, ws) {
					continue
				}

				return
			}

			if !event.IsValid() {
				continue
			}

			eventType := event.EventType()

			logLevel := logrus.DebugLevel
			if eventType == model.WebsocketEventTyping {
				logLevel = logrus.TraceLevel
			}

			m.logWsEvent(event, logLevel)

			m.lastWsActivity.Store(time.Now().Unix())

			// Synchronously update local cache to avoid race conditions downstream
			m.syncJoinedChannelsCache(event)

			msg := &Message{
				Raw:  event,
				Team: m.Credentials.Team,
			}

			if !m.Matterircd {
				m.parseMessage(ctx, msg)
			}

			// Synchronously update local caches before handing msg downstream so consumers
			// see fresh user/channel/post/status state immediately; REST fallbacks stay async.
			m.maintainUsersCache(ctx, msg)

			if m.Matterircd && eventType == model.WebsocketEventPosted && msg.Post != nil && msg.Post.Id != "" && m.lruCache != nil {
				if existed, _ := m.lruCache.ContainsOrAdd(msg.Post.Id, true); existed {
					continue
				}
			}

			select {
			case m.MessageChan <- msg:
				// Message sent successfully
			default:
				if ctx.Err() == nil && !m.loggedOut.Load() {
					// Message channel buffer full, drop/discard
					m.logger.Errorf("CRITICAL: MessageChan is blocked! Downstream processor is hung. Dropping event: %s", event.EventType())
				}
			}
		case response := <-ws.ResponseChannel:
			if response == nil || !response.IsValid() {
				continue
			}

			m.lastWsActivity.Store(time.Now().Unix())

			text, ok := response.Data["text"].(string)
			if ok && text == "pong" {
				m.logWsResponse(response, true)

				m.pingChans.Range(func(key, value any) bool {
					if ch, ok := value.(chan struct{}); ok {
						select {
						case ch <- struct{}{}:
						default:
						}
					}

					return true
				})

				continue
			}

			m.logWsResponse(response, false)
			m.parseResponse(response)
		case <-ws.PingTimeoutChannel:
			m.logger.Error("got a ping timeout")

			if m.OnWsDisconnect != nil && m.isCurrentWs(ws) && !m.isWsQuit() && !m.loggedOut.Load() && ctx.Err() == nil {
				m.OnWsDisconnect(errors.New("websocket ping timeout"))
			}

			if m.recoverWs(ctx, ws) {
				continue
			}

			return
		case <-ctx.Done():
			m.logger.Debugf("wsReceiver: ctx.Done() triggered")

			return
		}
	}
}

// drainChannel receives from ch, discarding everything, until it is closed.
func drainChannel[T any](ch <-chan T) {
	if ch == nil {
		return
	}

	for range ch {
	}
}

// reconnectLogout disconnects the client from the chat server for an internal reconnect.
func (m *Client) reconnectLogout(ctx context.Context) {
	err := m.logoutInternal(ctx, false)

	// Always reset WsQuit so the subsequent Login() doesn't instantly abort,
	// unless the session expired or an external Logout() ran concurrently.
	m.wsMu.Lock()
	if !m.sessionExpired.Load() && !m.loggedOut.Load() {
		m.WsQuit = false
	}
	m.wsMu.Unlock()

	if err != nil && entryEnabled(m.logger, logrus.DebugLevel) {
		m.logger.Debugf("reconnectLogout encountered error during teardown: %v", m.redactErr(err))
		// We deliberately don't return the error here.
		// A failure to cleanly logout should NOT stop us from trying to reconnect!
	}
}

// CloseLocal immediately tears down local background loops, WebSocket, and
// idle HTTP connections without waiting for a remote HTTP /users/logout call.
func (m *Client) CloseLocal() {
	m.loggedOut.Store(true)
	m.closeLocal(true)
}

// Logout disconnects the client from the chat server.
func (m *Client) Logout(ctx context.Context) error {
	m.loggedOut.Store(true)

	return m.logoutInternal(ctx, true)
}

func (m *Client) closeLocal(clearWs bool) {
	m.logger.Debug("logout running loginCancel to exit goroutines")

	m.Lock()
	cancel := m.loginCancel
	m.loginCancel = nil
	m.Unlock()

	if cancel != nil {
		cancel()
	}

	if entryEnabled(m.logger, logrus.DebugLevel) {
		m.logger.Debugf("logout as %s (team: %s) on %s", m.redactLogin(m.Credentials.Login), m.redactTeam(m.Credentials.Team), m.Server)
	}

	m.wsMu.Lock()
	m.WsQuit = true
	m.WsConnected = false

	ws := m.WsClient
	if clearWs {
		m.WsClient = nil
	}

	m.suspendClosedWs = nil
	resyncCancel := m.resyncCancel
	m.resyncCancel = nil
	m.wsMu.Unlock()

	if resyncCancel != nil {
		resyncCancel()
	}

	// close the websocket
	if ws != nil {
		m.logger.Debug("closing websocket")

		// The websocket client's reader blocks on full event/response channels, even after Close(),
		// once WsReceiver is stopped. discardWs keeps receiving until it has closed them, or it leaks.
		discardWs(ws)
	}

	m.RLock()
	httpClient := m.Client
	m.RUnlock()

	if httpClient != nil && httpClient.HTTPClient != nil {
		httpClient.HTTPClient.CloseIdleConnections()
	}
}

func (m *Client) logoutInternal(ctx context.Context, invalidateSession bool) error {
	m.closeLocal(invalidateSession)

	// NOTE: We no longer wipe the m.Users maps here.
	// In Bouncer mode, the cache survives for fast reconnects and is validated by Login().
	// In Dynamic mode, this entire Client struct will be Garbage Collected once the IRC session dies.

	if !invalidateSession {
		m.logger.Debug("Not invalidating session during internal reconnect teardown")

		return nil
	}

	if m.CookieToken || m.Token != "" || strings.Contains(m.Pass, model.SessionCookieToken) {
		m.logger.Debug("Not invalidating session in logout, credential is a token")
		return nil
	}

	m.invalidateServerSession(ctx)

	m.logger.Debug("exiting Logout()")

	return nil
}

func (m *Client) invalidateServerSession(ctx context.Context) {
	// actually log out via an ephemeral Client4 so m.Client.AuthToken is not mutated concurrently.
	m.logger.Debug("running m.Client.Logout")

	m.apiLogger.Debug("Logout")

	tok := m.currentAuthToken()
	if tok == "" {
		return
	}

	logoutClient := m.newAPIv4Client(false)
	defer logoutClient.HTTPClient.CloseIdleConnections()

	logoutClient.AuthType = model.HeaderBearer
	logoutClient.AuthToken = tok

	_, err := logoutClient.Logout(ctx)
	if err != nil && entryEnabled(m.logger, logrus.DebugLevel) {
		// Ignore context/network errors on teardown so reconnects can proceed
		m.logger.Debugf("HTTP logout failed (ignored): %v", m.redactErr(err))
	}
}

func (m *Client) HandleRatelimit(ctx context.Context, name string, resp *model.Response) error {
	if resp == nil {
		return fmt.Errorf("got a nil model response from %s", name)
	}

	if resp.StatusCode != http.StatusTooManyRequests {
		return fmt.Errorf("StatusCode error: %d", resp.StatusCode)
	}

	resetHeaderStr := resp.Header.Get("X-RateLimit-Reset") //nolint:canonicalheader
	if resetHeaderStr == "" {
		_, err := m.sleepWithContext(ctx, 3*time.Second)
		return err
	}

	headerValue, err := strconv.ParseInt(resetHeaderStr, 10, 64)
	if err != nil {
		return fmt.Errorf("failed to parse rate limit header: %v", err)
	}

	var waitTime int64

	// Handle epoch vs. delta
	if headerValue > 1000000 {
		now := time.Now().Unix()
		waitTime = headerValue - now
	} else {
		waitTime = headerValue
	}

	if waitTime < 1 {
		waitTime = 1
	}

	if waitTime > 300 {
		m.logger.Warnf("Rate limit reset time (%d seconds) looks suspiciously long; capping sleep to 5 seconds", waitTime)
		waitTime = 5
	}

	m.logger.Warnf("Ratelimited on %s for %d seconds", name, waitTime)
	_, err = m.sleepWithContext(ctx, time.Duration(waitTime)*time.Second)

	return err
}

const (
	reauthCooldown    = 5 * time.Second
	reauthMaxAttempts = 3
)

// reauthSession refreshes the HTTP session token via Login without tearing down the websocket.
// Concurrent callers within reauthCooldown reuse the freshly obtained session.
func (m *Client) reauthSession(ctx context.Context) error {
	m.reauthMu.Lock()
	defer m.reauthMu.Unlock()

	if !m.lastReauth.IsZero() && time.Since(m.lastReauth) < reauthCooldown {
		return nil
	}

	if m.Client == nil {
		return errors.New("client not initialized")
	}

	var lastErr error

	for attempt := range reauthMaxAttempts {
		if m.IsAborted(ctx) {
			return errors.New("re-login aborted")
		}

		resp, err := m.reauthAttempt(ctx)
		if err == nil {
			return nil
		}

		lastErr = err

		if isAuthFailureResponse(resp) {
			return fmt.Errorf("%w: %w", ErrAuthExpired, lastErr)
		}

		if attempt+1 < reauthMaxAttempts {
			m.logger.Warnf("HTTP session re-login attempt %d/%d failed: %v", attempt+1, reauthMaxAttempts, m.redactErr(lastErr))

			ok, sleepErr := m.sleepWithContext(ctx, time.Duration(attempt+1)*time.Second)
			if !ok {
				if sleepErr != nil {
					return sleepErr
				}

				return lastErr
			}
		}
	}

	return lastErr
}

func (m *Client) reauthAttempt(ctx context.Context) (*model.Response, error) {
	m.apiLogger.Debug("reauthSession: Login")

	loginClient := m.newAPIv4Client(false)
	defer loginClient.HTTPClient.CloseIdleConnections()

	user, resp, err := loginClient.Login(ctx, m.Credentials.Login, m.Pass)
	if err != nil {
		return resp, err
	}

	if user == nil {
		return resp, errors.New("login succeeded but returned a nil user")
	}

	m.storeAuthToken(loginClient.AuthToken)

	m.Lock()
	m.User = user
	m.Unlock()

	m.lastReauth = time.Now()
	m.logger.Info("HTTP session re-login successful")
	//nolint:contextcheck // reconnect uses the long-lived login context
	m.alignWsSessionToken(loginClient.AuthToken)

	return resp, nil
}

// alignWsSessionToken reconnects the WebSocket in-place when HTTP re-login
// issued a different session token so server-side UpdateWebConnUserActivity
// continues to match the active WebConn.
func (m *Client) alignWsSessionToken(expectedToken string) {
	if expectedToken == "" {
		return
	}

	loginCtx := m.currentLoginContext()
	if loginCtx == nil || loginCtx.Err() != nil {
		return
	}

	go m.reconnectWsIfTokenStale(loginCtx, expectedToken)
}

func (m *Client) reconnectWsIfTokenStale(ctx context.Context, expectedToken string) {
	if ctx.Err() != nil {
		return
	}

	// Wait for any in-flight reconnectWs to finish installing its socket so a
	// concurrent dial that started with the old token is still caught and rotated.
	m.wsReconnectMu.Lock()
	ws, connected := m.wsSnapshot()
	m.wsReconnectMu.Unlock()

	if !connected || ws == nil || ws.AuthToken == expectedToken {
		return
	}

	m.recoverWs(ctx, ws)
}

func (m *Client) canAttemptReauth() bool {
	m.reauthMu.Lock()
	ready := m.lastReauth.IsZero() || time.Since(m.lastReauth) >= reauthCooldown
	m.reauthMu.Unlock()

	return ready
}

func (m *Client) handleUnauthorized(ctx context.Context, name string, current int) bool {
	if name == "doLogin" || name == "serverAlive" || m.IsAborted(ctx) {
		return false
	}

	if m.cannotAutoRelogin() {
		m.logger.Warnf("HTTP 401 Unauthorized on %s: cannot auto-relogin with token/MFA credentials, please LOGOUT and LOGIN again", name)
		m.handleSessionExpired(fmt.Errorf("%w (HTTP 401 on %s)", ErrAuthExpired, name))

		return false
	}

	if current > 0 && !m.canAttemptReauth() {
		return false
	}

	m.logger.Warnf("HTTP 401 Unauthorized on %s, attempting HTTP session re-login", name)

	loginErr := m.reauthSession(ctx)
	if loginErr != nil {
		m.logger.Errorf("HTTP session re-login failed on %s: %v", name, m.redactErr(loginErr))

		if errors.Is(loginErr, ErrAuthExpired) {
			m.handleSessionExpired(loginErr)
		}

		return false
	}

	return true
}

func (m *Client) HandleRetry(ctx context.Context, name string, err error, current int, maxLimit int, resp *model.Response) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}

	if current >= maxLimit {
		return false, nil
	}

	sleepDuration := time.Duration(current+1) * time.Second

	if resp == nil {
		m.logger.Warnf("Network error on %s (resp is nil, err: %v), backing off: %s (attempt %d/%d)",
			name, m.redactErr(err), sleepDuration, current+1, maxLimit)

		return m.sleepWithContext(ctx, sleepDuration)
	}

	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		rlErr := m.HandleRatelimit(ctx, name, resp)
		if rlErr != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}

			m.logger.Warnf("Rate limit handling failed on %s (%v), falling back to backoff: %s (attempt %d/%d)",
				name, m.redactErr(rlErr), sleepDuration, current+1, maxLimit)

			return m.sleepWithContext(ctx, sleepDuration)
		}

		return true, nil

	case resp.StatusCode == http.StatusUnauthorized:
		return m.handleUnauthorized(ctx, name, current), nil

	case resp.StatusCode >= http.StatusInternalServerError:
		m.logger.Warnf("Transient error %d on %s, backing off: %s (attempt %d/%d)",
			resp.StatusCode, name, sleepDuration, current+1, maxLimit)

		return m.sleepWithContext(ctx, sleepDuration)

	case resp.StatusCode >= 300 && resp.StatusCode < 500:
		// Client errors (4xx) usually shouldn't be retried unless it's a 429
		return false, nil

	default:
		return m.sleepWithContext(ctx, sleepDuration)
	}
}

// HttpPing sends an HTTP API GET /api/v4/system/ping request and returns the server status.
func (m *Client) HttpPing(ctx context.Context) (string, error) {
	if m.Client == nil {
		return "", errors.New("client not initialized")
	}

	m.logger.Trace("HttpPing: sending ping")

	status, _, err := m.Client.GetPing(ctx)
	if err != nil {
		if entryEnabled(m.apiLogger, logrus.WarnLevel) {
			m.apiLogger.Warnf("HttpPing: GetPing: %v", m.redactErr(err))
		}

		return "", err
	}

	if entryEnabled(m.apiLogger, logrus.DebugLevel) {
		m.apiLogger.Debugf("HttpPing: GetPing: %s", status)
	}

	return status, nil
}

// IsAborted checks if the user disconnected, logout was called, or the context died.
func (m *Client) IsAborted(ctx context.Context) bool {
	if m.loggedOut.Load() || m.sessionExpired.Load() {
		return true
	}

	m.wsMu.RLock()
	quit := m.WsQuit
	m.wsMu.RUnlock()

	if quit {
		return true
	}

	if ctx != nil && ctx.Err() != nil {
		return true
	}

	return false
}

// RemoveUserFromTeamChannelsCache removes a user from all cached channels belonging to teamID,
// cleans up the team user cache, and returns the channel IDs the user was removed from.
func (m *Client) RemoveUserFromTeamChannelsCache(teamID, userID string) []string {
	if teamID == "" || userID == "" {
		return nil
	}

	m.RLock()
	isCurrentUser := m.User != nil && userID == m.User.Id
	m.RUnlock()

	m.Users.mu.Lock()
	removedChannels := m.removeUserFromTeamChannelsLocked(teamID, userID, isCurrentUser)
	m.Users.mu.Unlock()

	if isCurrentUser {
		m.removeDepartedTeam(teamID)
	}

	return removedChannels
}

func isTeamRegularChannel(ch *model.Channel, teamID string) bool {
	return ch != nil && ch.TeamId == teamID && ch.Type != model.ChannelTypeDirect && ch.Type != model.ChannelTypeGroup
}

func (m *Client) removeUserFromTeamChannelsLocked(teamID, userID string, isCurrentUser bool) []string {
	if userMap, exists := m.Users.teams[teamID]; exists {
		delete(userMap, userID)
	}

	var removedChannels []string

	if isCurrentUser {
		removedChannels = make([]string, 0, len(m.Users.joinedChannels))
	} else {
		removedChannels = make([]string, 0, 16)
	}

	for channelID, userMap := range m.Users.channels {
		if !isTeamRegularChannel(m.Users.channelData[channelID], teamID) {
			continue
		}

		if _, isMember := userMap[userID]; isMember {
			delete(userMap, userID)

			removedChannels = append(removedChannels, channelID)
		}
	}

	if isCurrentUser {
		for chID := range m.Users.joinedChannels {
			if !isTeamRegularChannel(m.Users.channelData[chID], teamID) {
				continue
			}

			m.Users.markLeftLocked(chID)

			if !slices.Contains(removedChannels, chID) {
				removedChannels = append(removedChannels, chID)
			}
		}
	}

	m.Users.lastUpdated.Store(time.Now().Unix())

	return removedChannels
}

// SetLogAPICalls sets the log level of the Mattermost API-call logger.
// Set to "warn" to log most API request operations (some lifecycle calls are logged at "info").
// Accepted levels are: 'debug', 'info', 'warn', 'error', 'fatal' and 'panic'.
func (m *Client) SetLogAPICalls(level string) {
	l, err := logrus.ParseLevel(level)
	if err != nil {
		m.logger.Warnf("Failed to parse specified log-level '%s': %#v", level, err)
	} else {
		m.rootAPILogger.SetLevel(l)
	}
}

// SetLogLevel tries to parse the specified level and if successful sets
// the log level accordingly. Accepted levels are: 'debug', 'info', 'warn',
// 'error', 'fatal' and 'panic'.
func (m *Client) SetLogLevel(level string) {
	l, err := logrus.ParseLevel(level)
	if err != nil {
		m.logger.Warnf("Failed to parse specified log-level '%s': %#v", level, err)
	} else {
		m.rootLogger.SetLevel(l)
	}
}

// SyncActiveContextStatuses refreshes statuses for DM peers and users in joined
// channels, skipping broadcast, archived, dormant, or deactivated accounts.
func (m *Client) SyncActiveContextStatuses() {
	m.syncActiveContextStatuses(m.sessionContext())
}

//nolint:funlen,gocyclo,gocognit
func (m *Client) syncActiveContextStatuses(ctx context.Context) {
	if ws, connected := m.wsSnapshot(); ws == nil || !connected {
		return
	}

	myID := m.currentUserID()

	m.Users.mu.RLock()

	totalUsers := len(m.Users.users)
	if totalUsers == 0 {
		m.Users.mu.RUnlock()

		return
	}

	// Cap users to help filter out broad team-wide channels (e.g. Town Square / Off Topic)
	maxChannelSize := min(int(float64(totalUsers)*0.25), 250)
	if totalUsers > 50 && maxChannelSize < 40 {
		maxChannelSize = 40
	}

	// Filter out dormant channels with no posts in the last 2 days (timestamps in milliseconds)
	dormantThresholdMs := time.Now().Add(-2 * 24 * time.Hour).UnixMilli()

	seen := make(map[string]struct{}, 500)
	traceEnabled := entryEnabled(m.logger, logrus.TraceLevel)
	redactLevel := m.redactLevel()

	// Collect users from active project / small channels
	for chanID := range m.Users.joinedChannels {
		ch, hasData := m.Users.channelData[chanID]

		var logChanName string
		if traceEnabled {
			logChanName = chanID
			if hasData && ch.Name != "" &&
				redactLevel < redactLevelAll &&
				(redactLevel < redactLevelUsers || (ch.Type != model.ChannelTypeDirect && ch.Type != model.ChannelTypeGroup)) {
				logChanName = ch.Name
			}
		}

		// Skip archived / deleted channels
		if hasData && ch.DeleteAt > 0 {
			if traceEnabled {
				m.logger.Tracef("SyncActiveContext: skipping archived channel %s", logChanName)
			}

			continue
		}

		// Skip dormant channels with no recent activity
		if hasData && ch.LastPostAt > 0 && ch.LastPostAt < dormantThresholdMs {
			if traceEnabled {
				m.logger.Tracef("SyncActiveContext: skipping dormant channel %s (LastPostAt: %v)", logChanName, time.UnixMilli(ch.LastPostAt))
			}

			continue
		}

		uMap, ok := m.Users.channels[chanID]
		if !ok || (totalUsers > 50 && len(uMap) >= maxChannelSize) {
			if ok && traceEnabled {
				m.logger.Tracef("SyncActiveContext: skipping broadcast channel %s (%d users >= %d max)", logChanName, len(uMap), maxChannelSize)
			}

			continue
		}

		if traceEnabled {
			m.logger.Tracef("SyncActiveContext: including channel %s (%d users)", logChanName, len(uMap))
		}

		for uID := range uMap {
			// Skip deactivated / suspended users
			if user, userExists := m.Users.users[uID]; userExists && user.DeleteAt > 0 {
				continue
			}

			seen[uID] = struct{}{}
		}
	}

	// Always collect DM partners
	for _, ch := range m.Users.channelData {
		if ch.Type != model.ChannelTypeDirect {
			continue
		}

		// Skip dormant DMs with no recent activity
		if ch.LastPostAt > 0 && ch.LastPostAt < dormantThresholdMs {
			continue
		}

		if otherID, ok := m.GetDMOtherUserID(ch.Name, myID); ok && otherID != "" {
			// Skip deactivated / suspended DM partner
			if user, userExists := m.Users.users[otherID]; userExists && user.DeleteAt > 0 {
				continue
			}

			seen[otherID] = struct{}{}
		}
	}

	m.Users.mu.RUnlock()

	if len(seen) == 0 {
		return
	}

	userIDs := make([]string, 0, len(seen))
	for id := range seen {
		userIDs = append(userIDs, id)
	}

	_ = m.wsGetStatusesByIds(ctx, nil, userIDs)
}

func (m *Client) UpdateTeamUsersCache(teamID string, user *model.User) {
	if user == nil || user.Id == "" {
		return
	}

	m.Users.mu.Lock()
	defer m.Users.mu.Unlock()

	m.UpdateUser(user, true)

	if teamID != "" {
		if m.Users.teams == nil {
			m.Users.teams = make(map[string]map[string]struct{})
		}

		if m.Users.teams[teamID] == nil {
			m.Users.teams[teamID] = make(map[string]struct{})
		}

		m.Users.teams[teamID][user.Id] = struct{}{}
	}

	m.Users.lastUpdated.Store(time.Now().Unix())
}

const wsSendTimeout = 5 * time.Second

// wsSafely runs fn, which sends on the websocket client. Once the connection is gone (also when it
// dropped by itself) the Mattermost websocket client panics with "send on closed channel", return
// that as an error instead of crashing the process.
func wsSafely(fn func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("websocket connection closed: %v", r)
		}
	}()

	fn()

	return nil
}

// wsSend serializes sends on a single WebSocketClient (the Mattermost SDK
// mutates WebSocketClient.Sequence without synchronization) and bounds blocking
// on the SDK's unbuffered write channel so stalled sockets cannot hang callers
// or shutdown. The semaphore is only released once fn returns, and if ctx
// expires while fn is blocked in SendMessage, the stalled socket is retired so
// the timed-out action cannot be delivered later after newer status changes.
func (m *Client) wsSend(ctx context.Context, ws *model.WebSocketClient, sem chan struct{}, fn func()) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}

	done := make(chan error, 1)

	go func() {
		err := wsSafely(fn)

		<-sem

		done <- err
	}()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		select {
		case err := <-done:
			return err
		default:
		}

		m.retireStalledWs(ws)

		return ctx.Err()
	}
}

// WsPing sends a WebSocket ping and blocks until the server responds or ctx times out.
func (m *Client) WsPing(ctx context.Context) error {
	ws, sem, connected := m.wsSendSnapshot()
	if ws == nil || !connected {
		return errors.New("websocket not connected")
	}

	seq := m.pingSeq.Add(1)
	ch := make(chan struct{}, 1)

	m.pingChans.Store(seq, ch)
	defer func() {
		m.pingChans.Delete(seq)
	}()

	data := map[string]any{
		"seq": seq,
	}

	m.logger.Trace("WsPing: sending ping")

	err := m.wsSend(ctx, ws, sem, func() { ws.SendMessage("ping", data) })
	if err != nil {
		return err
	}

	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WsSendTyping broadcasts a user_typing event to Mattermost with a 4-second debounce per channel.
func (m *Client) WsSendTyping(channelID, parentID string) error {
	return m.WsSendTypingContext(m.sessionContext(), channelID, parentID)
}

// WsSendTypingContext broadcasts a user_typing event to Mattermost with a
// 4-second debounce per channel, bounding the WebSocket send by ctx.
func (m *Client) WsSendTypingContext(ctx context.Context, channelID, parentID string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	ws, sem, connected := m.wsSendSnapshot()
	if ws == nil || !connected {
		return errors.New("websocket not connected")
	}

	m.typingLock.Lock()
	lastSent, exists := m.lastTypingSent[channelID]
	now := time.Now()

	if exists && now.Sub(lastSent) < 4*time.Second {
		m.typingLock.Unlock()
		return nil
	}

	if len(m.lastTypingSent) > 1024 {
		for id, t := range m.lastTypingSent {
			if now.Sub(t) >= 4*time.Second {
				delete(m.lastTypingSent, id)
			}
		}
	}

	m.lastTypingSent[channelID] = now
	m.typingLock.Unlock()

	if parentID != "" {
		m.logger.Tracef("WsSendTyping: sending user_typing for channel %s (parent %s)", channelID, parentID)
	} else {
		m.logger.Tracef("WsSendTyping: sending user_typing for channel %s", channelID)
	}

	sendCtx, cancel := context.WithTimeout(ctx, wsSendTimeout)
	defer cancel()

	err := m.wsSend(sendCtx, ws, sem, func() { ws.UserTyping(channelID, parentID) })
	if err != nil {
		m.typingLock.Lock()

		if cur, ok := m.lastTypingSent[channelID]; ok && cur.Equal(now) {
			if exists {
				m.lastTypingSent[channelID] = lastSent
			} else {
				delete(m.lastTypingSent, channelID)
			}
		}

		m.typingLock.Unlock()
	}

	return err
}

func (m *Client) antiIdle(ctx context.Context, channelID string, interval int) {
	if interval == 0 {
		interval = 60
	}

	m.logger.Debugf("starting antiIdle for %s every %d secs", channelID, interval)

	ticker := time.NewTicker(time.Second * time.Duration(interval))
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			m.logger.Debugf("antiIlde: ctx.Done() triggered, exiting for %s", channelID)

			return
		case <-ticker.C:
			m.logger.Tracef("antiIdle %s", channelID)

			_ = m.UpdateLastViewed(ctx, channelID)
		}
	}
}

func decodeWsEventPost(event *model.WebSocketEvent, existing *model.Post) *model.Post {
	if existing != nil {
		return existing
	}

	if postPtr, ok := event.GetData()["post"].(*model.Post); ok {
		return postPtr
	}

	if postStr, ok := event.GetData()["post"].(string); ok && postStr != "" {
		post := &model.Post{}

		err := json.Unmarshal([]byte(postStr), post)
		if err == nil {
			return post
		}
	}

	return nil
}

//nolint:gocognit,gocyclo,funlen
func (m *Client) maintainUsersCache(ctx context.Context, msg *Message) {
	if msg == nil || msg.Raw == nil {
		return
	}

	event := msg.Raw

	switch event.EventType() {
	case model.WebsocketEventNewUser, model.WebsocketEventUserUpdated, model.WebsocketEventUserAdded, model.WebsocketEventAddedToTeam:
		eventType := event.EventType()
		channelID := broadcastChannelID(event)

		teamID, _ := event.GetData()["team_id"].(string)
		if teamID == "" && event.GetBroadcast() != nil {
			teamID = event.GetBroadcast().TeamId
		}

		var (
			u                *model.User
			alreadyUpdated   bool
			clearProps       bool
			incomingUpdateAt int64
		)

		if userVal, ok := event.GetData()["user"]; ok { //nolint:nestif
			switch v := userVal.(type) {
			case *model.User:
				if v != nil && v.Id != "" {
					clearProps = eventType == model.WebsocketEventUserUpdated && v.Props == nil
					incomingUpdateAt = v.UpdateAt
					u = m.UpdateUser(v)
					alreadyUpdated = true
				}
			case string:
				if v != "" {
					var summary UserSummary

					err := json.Unmarshal([]byte(v), &summary)
					if err == nil && summary.Id != "" {
						clearProps = eventType == model.WebsocketEventUserUpdated && summary.Props == nil
						incomingUpdateAt = summary.UpdateAt
						u = m.UpdateUserSummary(&summary)
						alreadyUpdated = true
					}
				}
			case map[string]any:
				b, err := json.Marshal(v)
				if err == nil {
					var summary UserSummary

					err = json.Unmarshal(b, &summary)
					if err == nil && summary.Id != "" {
						clearProps = eventType == model.WebsocketEventUserUpdated && summary.Props == nil
						incomingUpdateAt = summary.UpdateAt
						u = m.UpdateUserSummary(&summary)
						alreadyUpdated = true
					}
				}
			}
		} else if userID, ok := event.GetData()["user_id"].(string); ok && userID != "" {
			m.Users.mu.RLock()
			u = m.Users.users[userID]
			m.Users.mu.RUnlock()

			if u == nil {
				go func() {
					if fetched := m.GetUser(ctx, userID); fetched != nil && fetched.Id != "" {
						m.applyUserCacheUpdateWithProps(eventType, teamID, channelID, fetched, true, false, 0)
					}
				}()

				break
			}
		}

		if u == nil || u.Id == "" {
			break
		}

		m.applyUserCacheUpdateWithProps(eventType, teamID, channelID, u, alreadyUpdated, clearProps, incomingUpdateAt)

	case model.WebsocketEventLeaveTeam:
		userID, _ := event.GetData()["user_id"].(string)

		teamID, _ := event.GetData()["team_id"].(string)
		if teamID == "" && event.GetBroadcast() != nil {
			teamID = event.GetBroadcast().TeamId
		}

		if userID != "" && teamID != "" {
			m.UpdateTeamUsersCacheRemove(teamID, userID)

			if myID := m.currentUserID(); myID != "" && userID == myID {
				m.removeDepartedTeam(teamID)
			}

			m.Users.lastUpdated.Store(time.Now().Unix())
		}

	case model.WebsocketEventUserRemoved:
		userID, channelID := resolveMemberEventIDs(event)
		if userID != "" && channelID != "" {
			m.UpdateChannelUsersCacheRemove(channelID, userID)
			m.Users.lastUpdated.Store(time.Now().Unix())
		}

	case model.WebsocketEventPosted:
		post := decodeWsEventPost(event, msg.Post)
		if post == nil || post.Id == "" {
			break
		}

		if msg.Post == nil {
			msg.Post = post
		}

		channelID := broadcastChannelID(event)
		if channelID == "" {
			channelID = post.ChannelId
		}

		if channelID == "" {
			break
		}

		// Cache every incoming post for fast GetPost / thread lookups
		if m.postCache != nil && !strings.HasPrefix(post.Type, model.PostSystemMessagePrefix) {
			m.postCache.Add(post.Id, post)
		}

		// Update the LastPostAt in our channelData cache (copy-on-write so readers are race-free)
		m.Users.mu.Lock()
		if ch, ok := m.Users.channelData[channelID]; ok && ch != nil && post.CreateAt > ch.LastPostAt {
			updated := *ch
			updated.LastPostAt = post.CreateAt
			m.Users.channelData[channelID] = &updated
		}
		m.Users.mu.Unlock()

		// Mattermost assigns the leaving user's ID to the 'system_leave_channel' post.
		// We don't need to invalidate channel caches based on system message authorship.
		if strings.HasPrefix(post.Type, "system_") {
			break
		}

		m.Users.mu.RLock()
		channelMap, channelIsCached := m.Users.channels[channelID]

		var userIsCached bool
		if channelIsCached {
			_, userIsCached = channelMap[post.UserId]
		}

		m.Users.mu.RUnlock()

		// If we are actively caching this channel, but the user isn't in our list, our cache is stale!
		if channelIsCached && !userIsCached {
			m.logger.Warnf("Unrecognized user %s spoke in %s. Invalidating channel cache.", post.UserId, channelID)

			m.Users.mu.Lock()
			delete(m.Users.channels, channelID)
			m.Users.mu.Unlock()
			m.Users.lastUpdated.Store(time.Now().Unix())
		}

		m.Users.RecordUserActivity(post.UserId)

	case model.WebsocketEventPostEdited:
		post := decodeWsEventPost(event, msg.Post)
		if post != nil && post.Id != "" && msg.Post == nil {
			msg.Post = post
		}

		if post != nil && post.Id != "" && m.postCache != nil && !strings.HasPrefix(post.Type, model.PostSystemMessagePrefix) {
			m.postCache.Add(post.Id, post)
		}

		if post != nil && post.UserId != "" && !strings.HasPrefix(post.Type, "system_") {
			m.Users.RecordUserActivity(post.UserId)
		}

	case model.WebsocketEventPostDeleted:
		var postID string

		post := decodeWsEventPost(event, msg.Post)
		if post != nil && post.Id != "" {
			if msg.Post == nil {
				msg.Post = post
			}

			postID = post.Id
		} else if id, ok := event.GetData()["post_id"].(string); ok {
			postID = id
		}

		if postID != "" && m.postCache != nil {
			m.postCache.Remove(postID)
		}

		if post != nil && post.UserId != "" && !strings.HasPrefix(post.Type, "system_") {
			m.Users.RecordUserActivity(post.UserId)
		}

	case model.WebsocketEventChannelCreated, model.WebsocketEventChannelUpdated, model.WebsocketEventDirectAdded, model.WebsocketEventGroupAdded:
		var channel *model.Channel

		if chPtr, ok := event.GetData()["channel"].(*model.Channel); ok {
			channel = chPtr
		} else if chStr, ok := event.GetData()["channel"].(string); ok && chStr != "" {
			var summary ChannelSummary

			_ = json.Unmarshal([]byte(chStr), &summary)
			channel = &model.Channel{
				Id:          summary.Id,
				UpdateAt:    summary.UpdateAt,
				DeleteAt:    summary.DeleteAt,
				TeamId:      summary.TeamId,
				Type:        model.ChannelType(summary.Type),
				DisplayName: summary.DisplayName,
				Name:        summary.Name,
				Header:      summary.Header,
				Purpose:     summary.Purpose,
				LastPostAt:  summary.LastPostAt,
				CreatorId:   summary.CreatorId,
			}
		}

		// If we failed to extract a channel, attempt the last resort fallback fetch asynchronously
		// so WsReceiver does not block on REST I/O.
		if channel == nil || channel.Id == "" { //nolint:nestif
			if event.EventType() != model.WebsocketEventChannelUpdated {
				channelID, _ := event.GetData()["channel_id"].(string)
				if channelID == "" && event.GetBroadcast() != nil {
					channelID = event.GetBroadcast().ChannelId
				}

				if channelID != "" {
					go func(cID string) {
						if fetched := m.GetChannel(ctx, cID); fetched != nil && fetched.Id != "" {
							m.applyChannelCacheUpdate(ctx, fetched)
						}
					}(channelID)
				}
			}

			break
		}

		m.applyChannelCacheUpdate(ctx, channel)

	case model.WebsocketEventChannelDeleted:
		channelID := extractWsEventChannelID(event)
		if channelID != "" {
			// Mattermost soft-deletes channels. We keep the channel and users in our
			// local cache to gracefully handle history, references, or restorations.
			m.Users.mu.Lock()
			if ch, ok := m.Users.channelData[channelID]; ok && ch != nil {
				updated := *ch
				if deleteAt, ok := event.GetData()["delete_at"].(float64); ok && deleteAt > 0 {
					updated.DeleteAt = int64(deleteAt)
				} else {
					// Fallback if payload is missing the timestamp
					updated.DeleteAt = time.Now().UnixNano() / int64(time.Millisecond)
				}

				m.Users.channelData[channelID] = &updated
			}

			m.Users.markLeftLocked(channelID)
			m.Users.mu.Unlock()

			m.Users.lastUpdated.Store(time.Now().Unix())
		}

	case model.WebsocketEventChannelRestored:
		channelID := extractWsEventChannelID(event)
		if channelID != "" {
			m.Users.mu.Lock()
			if ch, ok := m.Users.channelData[channelID]; ok && ch != nil && ch.DeleteAt != 0 {
				updated := *ch
				updated.DeleteAt = 0
				m.Users.channelData[channelID] = &updated
			}
			m.Users.mu.Unlock()

			m.Users.lastUpdated.Store(time.Now().Unix())
		}

	case model.WebsocketEventMultipleChannelsViewed:
		if channelTimes, ok := event.GetData()["channel_times"].(map[string]any); ok {
			m.Users.mu.Lock()
			for chanID, timeVal := range channelTimes {
				if ts, ok := timeVal.(float64); ok {
					m.Users.channelLastViewedAt[chanID] = int64(ts)
				}
			}
			m.Users.mu.Unlock()
		}

	// model.WebsocketEventChannelViewed deprecated per https://github.com/mattermost/mattermost/pull/24003
	// but let's continue to support it for now.
	case "channel_viewed":
		if channelID, ok := event.GetData()["channel_id"].(string); ok && channelID != "" {
			m.Users.mu.Lock()
			// channel_viewed doesn't always contain a timestamp in the payload.
			// If it doesn't, we can just use the current time to update it locally!
			m.Users.channelLastViewedAt[channelID] = time.Now().UnixNano() / int64(time.Millisecond)
			m.Users.mu.Unlock()
		}

	case model.WebsocketEventReactionAdded:
		if reactionStr, ok := event.GetData()["reaction"].(string); ok && reactionStr != "" {
			var reaction model.Reaction

			err := json.Unmarshal([]byte(reactionStr), &reaction)
			if err == nil && reaction.UserId != "" {
				m.Users.RecordUserActivity(reaction.UserId)
			}
		}

	case model.WebsocketEventStatusChange:
		statusRaw, ok := event.GetData()["status"].(string)
		if !ok || statusRaw == "" {
			break
		}

		userID, _ := event.GetData()["user_id"].(string)
		if userID == "" && event.GetBroadcast() != nil {
			userID = event.GetBroadcast().UserId
		}

		if userID == "" {
			break
		}

		var lastActivity int64

		if laVal, ok := event.GetData()["last_activity_at"]; ok {
			switch v := laVal.(type) {
			case float64:
				lastActivity = int64(v) / 1000
			case int64:
				lastActivity = v / 1000
			}
		}

		if lastActivity > 0 {
			m.Users.mu.Lock()
			m.setUserStatus(userID, statusRaw, true, "websocket "+string(model.WebsocketEventStatusChange), lastActivity)
			m.markStatusVerifiedLocked(userID, lastActivity)
			m.Users.mu.Unlock()
		} else {
			m.SetUserStatus(userID, statusRaw, false)
		}

	case model.WebsocketEventTyping:
		userID, _ := event.GetData()["user_id"].(string)
		if userID == "" && event.GetBroadcast() != nil {
			userID = event.GetBroadcast().UserId
		}

		if userID != "" {
			m.Users.RecordUserActivity(userID)
		}
	}
}

// broadcastChannelID returns the channel the event was sent to, the broadcast is nil when the event has none.
func broadcastChannelID(event *model.WebSocketEvent) string {
	if broadcast := event.GetBroadcast(); broadcast != nil {
		return broadcast.ChannelId
	}

	return ""
}

func (m *Client) applyUserCacheUpdate(eventType model.WebsocketEventType, teamID, channelID string, u *model.User, alreadyUpdated bool) {
	m.applyUserCacheUpdateWithProps(
		eventType,
		teamID,
		channelID,
		u,
		alreadyUpdated,
		eventType == model.WebsocketEventUserUpdated && u.Props == nil,
		u.UpdateAt,
	)
}

func (m *Client) applyUserCacheUpdateWithProps(eventType model.WebsocketEventType, teamID, channelID string, u *model.User, alreadyUpdated, clearProps bool, incomingUpdateAt int64) {
	if eventType == model.WebsocketEventUserAdded {
		if channelID != "" {
			m.UpdateChannelUsersCache(channelID, u)
			m.Users.lastUpdated.Store(time.Now().Unix())
		}
	} else {
		// Handles NewUser, UserUpdated, and AddedToTeam
		if teamID != "" {
			m.UpdateTeamUsersCache(teamID, u)
		} else if eventType == model.WebsocketEventUserUpdated && !alreadyUpdated {
			m.UpdateUser(u)
		}
	}

	// If an incoming UserUpdated payload carried nil/omitted Props, drop stale
	// cached Props so cleared custom statuses do not linger.
	if clearProps {
		m.Users.mu.Lock()
		if cached := m.Users.users[u.Id]; cached != nil && cached.Props != nil &&
			(incomingUpdateAt == 0 || incomingUpdateAt >= cached.UpdateAt) {
			updated := *cached
			updated.Props = nil
			m.Users.users[u.Id] = &updated
		}
		m.Users.mu.Unlock()
	}

	// Keep m.User in sync when the current user's profile is updated via WS.
	if eventType == model.WebsocketEventUserUpdated && u.Id != "" {
		m.syncCurrentUserFromCache(u.Id)
	}
}

func (m *Client) syncCurrentUserFromCache(userID string) {
	if userID != m.currentUserID() {
		return
	}

	latest := m.GetCachedUser(userID)
	if latest == nil {
		return
	}

	cp := *latest

	m.Lock()
	if m.User != nil && m.User.Id == cp.Id {
		m.User = &cp
	}
	m.Unlock()
}

func (m *Client) applyChannelCacheUpdate(ctx context.Context, channel *model.Channel) {
	if channel == nil || channel.Id == "" {
		return
	}

	m.Users.mu.Lock()
	cached := m.Users.cacheChannelModelLocked(channel)
	m.Users.mu.Unlock()
	m.Users.lastUpdated.Store(time.Now().Unix())

	// Pre-fetch members for new Group DMs so getGroupChannelName works immediately
	if cached != nil && cached.Type == model.ChannelTypeGroup {
		go func(cID string) {
			_, _ = m.GetChannelUsers(ctx, cID)
		}(cached.Id)
	}
}

// Helper function to handle interruptible sleeps
func (m *Client) sleepWithContext(ctx context.Context, d time.Duration) (bool, error) {
	select {
	case <-ctx.Done():
		return false, ctx.Err() // Context canceled during backoff
	case <-time.After(d):
		return true, nil
	}
}

func resolveMemberEventIDs(event *model.WebSocketEvent) (string, string) {
	data := event.GetData()
	userID, _ := data["user_id"].(string)
	channelID := broadcastChannelID(event)

	if channelID == "" {
		channelID, _ = data["channel_id"].(string)
	}

	if userID == "" && event.GetBroadcast() != nil {
		userID = event.GetBroadcast().UserId
	}

	return userID, channelID
}

func extractWsEventChannelID(event *model.WebSocketEvent) string {
	data := event.GetData()
	if chID, ok := data["channel_id"].(string); ok && chID != "" {
		return chID
	}

	if chPtr, ok := data["channel"].(*model.Channel); ok && chPtr != nil && chPtr.Id != "" {
		return chPtr.Id
	}

	if chStr, ok := data["channel"].(string); ok && chStr != "" {
		var ch struct {
			ID string `json:"id"`
		}

		err := json.Unmarshal([]byte(chStr), &ch)
		if err == nil && ch.ID != "" {
			return ch.ID
		}
	}

	return broadcastChannelID(event)
}

func extractWsChannelIDAndType(event *model.WebSocketEvent) (string, model.ChannelType) {
	data := event.GetData()
	if chPtr, ok := data["channel"].(*model.Channel); ok && chPtr != nil {
		return chPtr.Id, chPtr.Type
	}

	if chStr, ok := data["channel"].(string); ok && chStr != "" {
		// Fallback path: Fast partial unmarshal
		var ch struct {
			ID   string            `json:"id"`
			Type model.ChannelType `json:"type"`
		}

		err := json.Unmarshal([]byte(chStr), &ch)
		if err == nil {
			return ch.ID, ch.Type
		}
	}

	switch event.EventType() {
	case model.WebsocketEventDirectAdded:
		return extractWsEventChannelID(event), model.ChannelTypeDirect
	case model.WebsocketEventGroupAdded:
		return extractWsEventChannelID(event), model.ChannelTypeGroup
	default:
		return "", ""
	}
}

// syncJoinedChannelsCache synchronously updates the joined channels cache
// to prevent race conditions before handing off to background processes.
func (m *Client) syncJoinedChannelsCache(event *model.WebSocketEvent) {
	switch event.EventType() {
	case model.WebsocketEventUserAdded, model.WebsocketEventUserRemoved:
		myID := m.currentUserID()
		if myID == "" {
			break
		}

		userID, channelID := resolveMemberEventIDs(event)
		if userID != myID || channelID == "" {
			break
		}

		m.Users.mu.Lock()
		if event.EventType() == model.WebsocketEventUserAdded {
			m.Users.markJoinedLocked(channelID)
		} else {
			m.Users.markLeftLocked(channelID)
		}
		m.Users.mu.Unlock()

	case model.WebsocketEventChannelDeleted:
		if channelID := extractWsEventChannelID(event); channelID != "" {
			m.Users.mu.Lock()
			m.Users.markLeftLocked(channelID)
			m.Users.mu.Unlock()
		}

	case model.WebsocketEventChannelCreated, model.WebsocketEventDirectAdded, model.WebsocketEventGroupAdded:
		chID, chType := extractWsChannelIDAndType(event)
		if chID == "" {
			break
		}

		if chType == model.ChannelTypeDirect || chType == model.ChannelTypeGroup {
			m.Users.mu.Lock()
			m.Users.markJoinedLocked(chID)
			m.Users.mu.Unlock()
		}
	}
}

func (m *Client) syncPeriodicStatus(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.syncActiveContextStatuses(ctx)
		}
	}
}

//nolint:unused
func (m *Client) syncSingleUser(ctx context.Context, event *model.WebSocketEvent) {
	userID, ok := event.GetData()["user_id"].(string)
	if !ok {
		return
	}

	if entryEnabled(m.apiLogger, logrus.DebugLevel) {
		userName := m.GetCachedUserName(userID)
		m.apiLogger.Debugf("syncSingleUser: GetUser: User: %s (%s)", m.redactUser(userName), userID)
	}

	user, _, err := m.Client.GetUser(ctx, userID, "")
	if err != nil {
		m.logger.Errorf("syncSingleUser failed to get user %s: %v", userID, m.redactErr(err))
		return
	}

	if entryEnabled(m.logger, logrus.DebugLevel) {
		m.logger.Debugf("dynamically caching updated/new user: %s", m.redactUser(user.Username))
	}

	teamID, _ := event.GetData()["team_id"].(string)

	m.UpdateTeamUsersCache(teamID, user)
}
