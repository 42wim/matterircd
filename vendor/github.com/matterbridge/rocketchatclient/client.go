// Package rocketchatclient is a small Rocket.Chat client library used by matterircd
// (and usable by matterbridge), modeled on matrixclient and matterclient.
package rocketchatclient

import (
	"context"
	"math"
	"net/http"
	"net/http/cookiejar"
	"sync"
	"sync/atomic"
	"time"

	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/sirupsen/logrus"
)

// Client is a logged-in Rocket.Chat client maintaining REST access, a DDP WebSocket stream,
// and an in-memory state cache.
type Client struct {
	cred Credentials
	opts options

	httpURL    string
	wsURL      string
	httpClient *http.Client

	handler Handler

	ctx    context.Context //nolint:containedctx
	cancel context.CancelFunc

	authMu     sync.RWMutex
	reauthMu   sync.Mutex
	userID     string
	authToken  string
	me         *User
	tokenLogin bool

	connected                 atomic.Bool
	ready                     atomic.Bool
	usersPartial              atomic.Bool
	usersTotal                atomic.Int64
	lastSync                  atomic.Int64
	lastDisconnect            atomic.Int64
	lastReconnectRoomsSync    atomic.Int64
	reconnectMessageSyncLimit atomic.Int64
	redactLogs                atomic.Int32
	apiStats                  apiStatsCounters

	logger        *logrus.Entry
	rootLogger    *logrus.Logger
	apiLogger     *logrus.Entry
	rootAPILogger *logrus.Logger

	cache            *stateCache
	eventCh          chan ddpEvent
	wg               sync.WaitGroup
	logoutOnce       sync.Once
	userPrefetchOnce sync.Once

	connMu          sync.Mutex
	activeConn      *ddpConn
	roomDeleteSubs  map[string]string
	roomTypingSubs  map[string]string
	roomSubInFlight map[string]struct{}

	sessionExpired       atomic.Bool
	watchdogResetWall    atomic.Int64
	watchdogResetSeq     atomic.Uint64
	watchdogClock        func() time.Time
	pingIntervalOverride time.Duration
	pongTimeoutOverride  time.Duration
	readTimeoutOverride  time.Duration
	reconnectJitterFn    func(time.Duration) time.Duration
}

func resolveClientOptions(cred Credentials, opts []Option) options {
	o := defaultOptions()
	for _, opt := range opts {
		opt(&o)
	}

	if cred.SkipTLSVerify {
		o.skipTLSVerify = true
	}

	if cred.NoTLS {
		o.noTLS = true
	}

	return o
}

// New authenticates with Rocket.Chat, starts the DDP WebSocket loop, hydrates initial
// state, and invokes Handler.Ready once hydrated.
//
//nolint:funlen
func New(ctx context.Context, cred Credentials, h Handler, opts ...Option) (*Client, error) {
	o := resolveClientOptions(cred, opts)

	httpURL, wsURL, err := normalizeServerURL(cred.Server, o.noTLS)
	if err != nil {
		return nil, err
	}

	cache, err := newStateCache(o.sentLRUSize, o.msgLRUSize, o.reactionLRUSize)
	if err != nil {
		return nil, err
	}

	rootLogger, rootAPILogger := newLoggers()
	if o.logLevel != "" {
		setLevel(rootLogger, o.logLevel)
	}

	if o.logAPICalls != "" {
		setLevel(rootAPILogger, o.logAPICalls)
	}

	clientCtx, cancel := context.WithCancel(ctx)

	c := &Client{
		cred:            cred,
		opts:            o,
		httpURL:         httpURL,
		wsURL:           wsURL,
		handler:         h,
		ctx:             clientCtx,
		cancel:          cancel,
		rootLogger:      rootLogger,
		logger:          rootLogger.WithFields(logrus.Fields{"prefix": logPrefix}),
		rootAPILogger:   rootAPILogger,
		apiLogger:       rootAPILogger.WithFields(logrus.Fields{"prefix": apiLogPrefix}),
		cache:           cache,
		eventCh:         make(chan ddpEvent, eventQueueSize),
		roomDeleteSubs:  make(map[string]string),
		roomTypingSubs:  make(map[string]string),
		roomSubInFlight: make(map[string]struct{}),
	}
	c.reconnectMessageSyncLimit.Store(int64(o.reconnectMessageSyncLimit))

	if o.redactLogs != "" {
		c.SetRedactMessageLogs(o.redactLogs)
	}

	httpTimeout := defaultHTTPClientTimeout
	if o.httpTimeout > 0 {
		httpTimeout = o.httpTimeout
	}

	jar, jarErr := cookiejar.New(nil)

	tr := newAPILogTransport(newTransport(&o), c.apiLogger, &c.apiStats)
	tr.redactLogs = &c.redactLogs

	c.httpClient = &http.Client{
		Timeout:   httpTimeout,
		Transport: tr,
	}
	if jarErr == nil {
		c.httpClient.Jar = jar
	}

	err = c.authenticate(clientCtx)
	if err != nil {
		cancel()

		return nil, err
	}

	c.wg.Add(3)

	go c.eventLoop(clientCtx)
	go c.runLoop()
	go c.runSuspendWatchdog()

	return c, nil
}

const (
	logPrefix    = "rocketchatclient"
	apiLogPrefix = "rocketchatclient: API"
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
	rootLogger := newPrefixedLogger(logPrefix)

	rootAPILogger := newPrefixedLogger(apiLogPrefix)
	rootAPILogger.SetLevel(logrus.ErrorLevel)

	return rootLogger, rootAPILogger
}

// Logout stops the DDP loop, awaits background goroutines, purges cached state,
// and asynchronously revokes password-created sessions.
func (c *Client) Logout() {
	c.logoutOnce.Do(func() {
		c.connected.Store(false)
		c.ready.Store(false)

		c.authMu.RLock()
		tokenLogin := c.tokenLogin
		hasAuth := c.userID != "" && c.authToken != ""
		c.authMu.RUnlock()

		expired := c.sessionExpired.Load()

		if c.cancel != nil {
			c.cancel()
		}

		c.wg.Wait()

		if c.cache != nil {
			c.cache.purge()
		}

		if !tokenLogin && hasAuth && !expired {
			go func() {
				logoutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()

				_ = c.logoutREST(logoutCtx)
			}()
		}
	})
}

func (c *Client) syncMeProfile(u *User) {
	if u == nil || u.ID == "" {
		return
	}

	c.authMu.Lock()
	if c.me != nil && c.me.ID == u.ID {
		if u.Name != "" {
			c.me.Name = u.Name
		}

		if u.Username != "" {
			c.me.Username = u.Username
		}
	}
	c.authMu.Unlock()
}

func (c *Client) syncMeStatus(userID, status, statusText string, hasStatusText bool) {
	if userID == "" {
		return
	}

	c.authMu.Lock()
	if c.me != nil && c.me.ID == userID {
		c.me.Status = status
		if hasStatusText {
			c.me.StatusText = statusText
		}
	}
	c.authMu.Unlock()
}

// BaseURL returns the normalized HTTP base URL of the connected Rocket.Chat server.
func (c *Client) BaseURL() string {
	return c.httpURL
}

// Connected reports whether the DDP WebSocket connection is currently active.
func (c *Client) Connected() bool {
	return c.connected.Load()
}

// UserID returns the authenticated user's ID.
func (c *Client) UserID() string {
	c.authMu.RLock()
	defer c.authMu.RUnlock()

	return c.userID
}

// Me returns a copy of the authenticated user's profile.
func (c *Client) Me() *User {
	c.authMu.RLock()
	defer c.authMu.RUnlock()

	return cloneUser(c.me)
}

// SetLogLevel sets the log level of rocketchatclient.
func (c *Client) SetLogLevel(level string) {
	setLevel(c.rootLogger, level)
}

// SetLogAPICalls sets the log level of Rocket.Chat REST API call logging.
func (c *Client) SetLogAPICalls(level string) {
	setLevel(c.rootAPILogger, level)
}

// SetReconnectMessageSyncLimit updates the downtime threshold above which
// reconnect recovery skips GET /api/v1/chat.syncMessages (see WithReconnectMessageSyncLimit).
func (c *Client) SetReconnectMessageSyncLimit(d time.Duration) {
	c.reconnectMessageSyncLimit.Store(int64(d))
}

func setLevel(l *logrus.Logger, level string) {
	lvl, err := logrus.ParseLevel(level)
	if err != nil {
		l.Warnf("invalid log level %q, keeping %s", level, l.GetLevel())

		return
	}

	l.SetLevel(lvl)
}

// User returns a cached user by ID.
func (c *Client) User(id string) (*User, bool) {
	return c.cache.user(id)
}

// UserByUsername returns a cached user by username.
func (c *Client) UserByUsername(username string) (*User, bool) {
	return c.cache.userByUsername(username)
}

// Users returns a snapshot of all cached users.
func (c *Client) Users() []*User {
	return c.cache.users()
}

// ForEachUser invokes fn for every cached user without cloning User structs or
// slices. Callers must treat slices in u as read-only and must not invoke any
// cache-accessing methods (read or write) on Client from within fn, as
// ForEachUser holds the cache RWMutex read lock for the duration of the loop.
func (c *Client) ForEachUser(fn func(User) bool) {
	if fn == nil {
		return
	}

	c.cache.forEachUser(fn)
}

// UserStatuses returns a map of userID -> non-empty status for all cached users
// without cloning User structs.
func (c *Client) UserStatuses() map[string]string {
	return c.cache.userStatuses()
}

// UserCount returns the number of cached users without cloning them.
func (c *Client) UserCount() int {
	return c.cache.userCount()
}

// UserHasRole reports whether the cached user with id has the given global role.
func (c *Client) UserHasRole(id, role string) bool {
	return c.cache.userHasRole(id, role)
}

// GetUserLastActivity returns the last observed activity timestamp for userID
// in Unix milliseconds, or 0 if unknown.
func (c *Client) GetUserLastActivity(userID string) int64 {
	return c.cache.userLastActivity(userID)
}

// StatusVerifiedAt returns the Unix timestamp (seconds) when userID's status
// and last activity were last confirmed by the server (a successful users.info
// / /api/v1/me fetch or a live user-status event), or 0 if never or superseded
// by an unverified bulk update.
func (c *Client) StatusVerifiedAt(userID string) int64 {
	return c.cache.statusVerifiedAt(userID)
}

// GetUserLocalTime returns the current local time (HH:MM) for userID when their
// cached profile carries a valid utcOffset, or "" otherwise.
func (c *Client) GetUserLocalTime(userID string) string {
	u, ok := c.cache.user(userID)
	if !ok || !u.HasUTCOffset || u.UTCOffset < -12 || u.UTCOffset > 14 {
		return ""
	}

	offsetSec := int(math.Round(u.UTCOffset * 3600))
	loc := time.FixedZone("", offsetSec)

	return time.Now().In(loc).Format("15:04")
}

// Room returns a cached room by ID.
func (c *Client) Room(id string) (*Room, bool) {
	return c.cache.room(id)
}

// Rooms returns a snapshot of all cached rooms.
func (c *Client) Rooms() []*Room {
	return c.cache.rooms()
}

// Subscription returns a cached subscription by room ID.
func (c *Client) Subscription(roomID string) (*Subscription, bool) {
	return c.cache.subscription(roomID)
}

// Subscriptions returns a snapshot of all cached subscriptions.
func (c *Client) Subscriptions() []*Subscription {
	return c.cache.subscriptions()
}

// Invitations returns a snapshot of pending room invitations.
func (c *Client) Invitations() []Invitation {
	return c.cache.invitationsSnapshot()
}

// RoomHasCachedMember reports whether userID is in the cached member list for roomID
// without triggering a REST call.
func (c *Client) RoomHasCachedMember(roomID, userID string) bool {
	return c.cache.roomHasCachedMember(roomID, userID)
}

// RoomUserRoles returns cached per-room roles (such as "owner" or "moderator") for userID.
func (c *Client) RoomUserRoles(roomID, userID string) []string {
	return c.cache.roomUserRoles(roomID, userID)
}

// RoomUserHasRole reports whether userID holds the given cached per-room role in roomID.
func (c *Client) RoomUserHasRole(roomID, userID, role string) bool {
	return c.cache.roomUserHasRole(roomID, userID, role)
}

// CachedMessage returns a cached message by ID without making a REST call.
func (c *Client) CachedMessage(msgID string) (*Message, bool) {
	return c.cache.cachedMessage(msgID)
}

// ResolveMessage returns a message from the cache, falling back to GET /api/v1/chat.getMessage.
func (c *Client) ResolveMessage(ctx context.Context, msgID string) (*Message, error) {
	if msg, ok := c.cache.cachedMessage(msgID); ok {
		return msg, nil
	}

	return c.GetMessage(ctx, msgID)
}

func (c *Client) authCredentials() (string, string) {
	c.authMu.RLock()
	defer c.authMu.RUnlock()

	return c.userID, c.authToken
}
