// Package matrixclient is a small Matrix client library used by matterircd
// (and usable by matterbridge), the equivalent of matterclient for Mattermost.
package matrixclient

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	lru "github.com/hashicorp/golang-lru/v2"
	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/sirupsen/logrus"
)

const (
	eventCacheSize         = 2000
	seenLiveEventCacheSize = 4096
)

// Client is a logged in Matrix client keeping track of rooms and users.
type Client struct {
	sync.RWMutex

	mc      *mautrix.Client
	handler Handler

	ctx    context.Context //nolint:containedctx
	cancel context.CancelFunc

	connected atomic.Bool
	synced    atomic.Bool // set once the initial sync was processed

	// lookupUntil is the deadline in unix nanoseconds for redaction type lookups
	// of the sync response being processed, reset for every response.
	lookupUntil atomic.Int64

	cred Credentials

	// stateLock guards the debounce maps and is never held across API calls.
	stateLock  sync.Mutex
	lastViewed map[id.RoomID]viewedMark
	lastTyping map[id.RoomID]time.Time

	logger        *logrus.Entry
	rootLogger    *logrus.Logger
	apiLogger     *logrus.Entry
	rootAPILogger *logrus.Logger

	channels        map[id.RoomID]*Channel
	dmChannels      map[id.RoomID][]id.UserID
	directData      map[id.UserID][]id.RoomID // last known m.direct account data
	users           map[id.UserID]*User
	presence        map[id.UserID]Presence
	presenceFetched map[id.UserID]int64
	timezones       map[string]*time.Location
	tzCache         map[id.UserID]tzCacheEntry
	tzInFlight      map[id.UserID]chan struct{}
	avatarCache     map[id.UserID]avatarCacheEntry
	avatarInFlight  map[id.UserID]*avatarFlight
	spaces          map[id.RoomID]*space
	eventCache      *lru.Cache[id.EventID, *event.Event]
	seenLiveEvents  *lru.Cache[id.EventID, struct{}]

	invitations map[id.RoomID]Invitation
	// Accepted direct invites may not appear in m.direct, even after joining.
	acceptedDirect map[id.RoomID]id.UserID
	pendingDirect  map[id.RoomID]pendingAssoc // associations not yet seen in m.direct, see recordDirect
	creatingDirect map[id.UserID]int          // SendDirect calls inside CreateRoom, whose room is unknown until it returns
	leftRooms      map[id.RoomID]struct{}     // excludes departed rooms from selection, not DM classification
	joinedRooms    map[id.RoomID]struct{}     // rooms seen in a sync join section or created here, m.direct may list others

	// directWriteMu serializes the m.direct snapshot, write and cache update, as each write
	// replaces the whole account data. It is never held with the client lock over network I/O.
	directWriteMu sync.Mutex

	crypto       Crypto
	verification VerificationController

	decryptFailures bool // crypto reports terminal decryption failures

	defaultProvider string

	lastSync             atomic.Int64 // unix nanoseconds of the last processed sync response
	syncDuration         atomic.Int64 // duration in nanoseconds of the last /sync HTTP request
	redactLogs           atomic.Int32
	apiStats             apiStatsCounters
	authToken            atomic.Pointer[string]
	forceRelogin         atomic.Bool
	sessionExpired       atomic.Bool
	syncCancelMu         sync.Mutex
	syncCancel           context.CancelFunc
	syncRestarted        bool
	watchdogResetWall    atomic.Int64
	watchdogResetSeq     atomic.Uint64
	watchdogClock        func() time.Time
	ownDeviceConfirmMu   sync.Mutex
	ownDeviceConfirmGen  uint64
	ownDeviceConfirmedID id.DeviceID
	ownDeviceConfirmedAt time.Time
	wg                   sync.WaitGroup
	bgMu                 sync.Mutex
	closed               bool
	bgWG                 sync.WaitGroup
	closeOnce            sync.Once

	nameResolved func(roomID id.RoomID, name string) // see WithRoomNameResolved
	onDisconnect func(err error)                     // see WithOnDisconnect
	// nameHealing tracks the room IDs with a running healing goroutine.
	nameHealing sync.Map
	nameLookups chan struct{} // bounds the concurrent name lookups of all healing goroutines
	// nameNotify serializes the room name callbacks with the name state they report,
	// so a late callback cannot overtake a newer one. It is taken before the client lock.
	nameNotify sync.Mutex
	nameDirty  map[id.RoomID]struct{} // rooms whose fallback name a shared profile change may have changed
}

// New logs in and starts syncing. Handler.Ready is called after the initial sync.
func New(ctx context.Context, cred Credentials, h Handler, opts ...Option) (*Client, error) { //nolint:funlen
	var o options
	for _, opt := range opts {
		opt(&o)
	}

	rootLogger, rootAPILogger := newLoggers()

	if o.logLevel != "" {
		setLevel(rootLogger, o.logLevel)
	}

	if o.apiLogLevel != "" {
		setLevel(rootAPILogger, o.apiLogLevel)
	}

	mc, err := mautrix.NewClient(cred.Server, "", "")
	if err != nil {
		return nil, err
	}

	eventCache, _ := lru.New[id.EventID, *event.Event](eventCacheSize)
	seenLiveEvents, _ := lru.New[id.EventID, struct{}](seenLiveEventCacheSize)

	c := &Client{
		mc:      mc,
		handler: h,
		cred:    cred,

		defaultProvider: o.defaultProvider,
		onDisconnect:    o.onDisconnect,

		rootLogger:    rootLogger,
		logger:        rootLogger.WithFields(logrus.Fields{"prefix": logPrefix}),
		rootAPILogger: rootAPILogger,
		apiLogger:     rootAPILogger.WithFields(logrus.Fields{"prefix": apiLogPrefix}),

		channels:        make(map[id.RoomID]*Channel),
		dmChannels:      make(map[id.RoomID][]id.UserID),
		directData:      make(map[id.UserID][]id.RoomID),
		users:           make(map[id.UserID]*User),
		presence:        make(map[id.UserID]Presence),
		presenceFetched: make(map[id.UserID]int64),
		timezones:       make(map[string]*time.Location),
		tzCache:         make(map[id.UserID]tzCacheEntry),
		tzInFlight:      make(map[id.UserID]chan struct{}),
		avatarCache:     make(map[id.UserID]avatarCacheEntry),
		avatarInFlight:  make(map[id.UserID]*avatarFlight),
		spaces:          make(map[id.RoomID]*space),
		eventCache:      eventCache,
		seenLiveEvents:  seenLiveEvents,

		invitations:    make(map[id.RoomID]Invitation),
		acceptedDirect: make(map[id.RoomID]id.UserID),
		pendingDirect:  make(map[id.RoomID]pendingAssoc),
		creatingDirect: make(map[id.UserID]int),
		leftRooms:      make(map[id.RoomID]struct{}),
		joinedRooms:    make(map[id.RoomID]struct{}),

		nameResolved: o.nameResolved,
		nameLookups:  make(chan struct{}, maxNameLookups),
		nameDirty:    make(map[id.RoomID]struct{}),

		lastViewed: make(map[id.RoomID]viewedMark),
		lastTyping: make(map[id.RoomID]time.Time),
	}
	ctx, c.cancel = context.WithCancel(ctx)
	c.ctx = ctx

	if o.redactLogs != "" {
		c.SetRedactMessageLogs(o.redactLogs)
	}

	if o.userAgent != "" {
		mc.UserAgent = o.userAgent
	}

	// Prevent /sync from implicitly resetting presence to online on every poll
	// so explicit SetStatus calls (e.g. away) are not immediately overwritten.
	mc.SyncPresence = event.PresenceOffline

	mc.Client.Transport = withRedactLogs(withAPIStats(newAPILogTransport(newTransport(&o), c.apiLogger, &c.syncDuration, &c.authToken), &c.apiStats), &c.redactLogs)
	// Start retries at 1s (doubling per attempt) for calls that opt into mautrix retries.
	mc.DefaultHTTPBackoff = time.Second

	syncer, ok := mc.Syncer.(*mautrix.DefaultSyncer)
	if !ok {
		return nil, errors.New("matrixclient: unexpected syncer type")
	}

	syncer.FilterJSON = newSyncFilter()

	baseParseError := syncer.ParseErrorHandler
	syncer.ParseErrorHandler = func(ev *event.Event, err error) bool {
		if baseParseError != nil && baseParseError(ev, err) {
			return true
		}

		if ev != nil {
			c.resolvePending(ev.RoomID, ev.ID)
		}

		return false
	}

	c.register(syncer)

	// Ready is called from the sync goroutine, after the events of the first
	// sync response were processed, so handler calls stay serialized.
	mc.Syncer = &readySyncer{
		DefaultSyncer: syncer,
		logger:        c.logger,
		ready:         c.onInitialSyncReady(h),
		synced:        c.onSynced,
		isSynced:      c.synced.Load,
		beforeLimited: c.notifyLimitedBefore,
		afterLimited:  c.notifyLimitedAfter,
		reconnected:   c.notifyReconnect,
		named:         c.noteRoomNames,
		track:         c.noteTimeline,
		summary:       c.logSyncSummary,
		leftInvites:   c.removeLeftInvitations,
		decrypted:     c.noteDecrypted,
		failed:        c.onSyncFailed,
		begin:         c.beginLookups,
		syncDuration:  &c.syncDuration,
	}

	err = c.login(ctx, o.crypto)
	if err != nil {
		c.cancel()

		return nil, err
	}

	c.applyDeviceName(ctx)
	c.logger.Infof("found our homeserver %s (user: %s)", c.mc.HomeserverURL, c.redactUser(string(c.mc.UserID)))

	c.connected.Store(true)

	c.wg.Go(c.syncLoop)
	c.wg.Go(c.maintainPresence)
	c.wg.Go(c.runSuspendWatchdog)

	return c, nil
}

func (c *Client) onInitialSyncReady(h Handler) func() {
	return func() {
		c.logInitialSyncSummary()

		if h != nil {
			h.Ready()
		}
	}
}

func (c *Client) logInitialSyncSummary() {
	c.RLock()

	var joinedChannels, directMessages int

	for roomID, ch := range c.channels {
		if _, invited := c.invitations[roomID]; invited {
			continue
		}

		if _, left := c.leftRooms[roomID]; left {
			continue
		}

		ch.Lock()
		_, inferred := c.inferredDirectLocked(ch)
		isDirect := ch.IsDirect || inferred
		members := len(ch.Members)
		ch.Unlock()

		if isDirect && c.skipUnjoinedDirectLocked(roomID, members) {
			continue
		}

		if isDirect {
			directMessages++
		} else {
			joinedChannels++
		}
	}

	userCount := len(c.users)

	c.RUnlock()

	c.logger.Infof("found %d channels for user (%d channels, %d DMs/GMs)",
		joinedChannels+directMessages, joinedChannels, directMessages)
	c.logger.Infof("found %d users", userCount)
}

const (
	logPrefix    = "matrixclient"
	apiLogPrefix = "matrixclient: API"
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
	// Logger for the rest of matrixclient
	rootLogger := newPrefixedLogger(logPrefix)
	// Logger for Matrix API calls
	rootAPILogger := newPrefixedLogger(apiLogPrefix)
	// Default to higher than "warn" to not log anything
	rootAPILogger.SetLevel(logrus.ErrorLevel)

	return rootLogger, rootAPILogger
}

// loginToken adopts cred.Token, looking up the user and device it belongs to.
func (c *Client) loginToken(ctx context.Context) error {
	c.mc.AccessToken = c.cred.Token

	resp, err := c.mc.Whoami(ctx)
	if err != nil {
		return err
	}

	// Whoami may omit the device ID, only then is the configured one trusted.
	if resp.DeviceID != "" && c.cred.DeviceID != "" && resp.DeviceID != c.cred.DeviceID {
		return errors.New("matrixclient: token belongs to device " + resp.DeviceID.String() + ", not the configured " + c.cred.DeviceID.String())
	}

	c.mc.UserID = resp.UserID
	c.mc.DeviceID = resp.DeviceID

	if c.mc.DeviceID == "" {
		c.mc.DeviceID = c.cred.DeviceID
	}

	return nil
}

func (c *Client) login(ctx context.Context, factory CryptoFactory) error {
	// Retry transient timeouts, 429s, and 502/503/504s during initial login
	// (including E2EE CryptoHelper.Init's login and key checks), while still
	// failing fast on 4xx auth errors. Keep ctx unwrapped for InitVerification,
	// which retains it for the session lifetime.
	loginCtx := mautrix.WithMaxRetries(ctx, maxInitialLoginRetries)

	if c.cred.Token != "" {
		err := c.loginToken(loginCtx)
		if err != nil {
			return err
		}

		if factory == nil {
			return nil
		}
	}

	if factory == nil {
		_, err := c.mc.Login(loginCtx, loginReq(c.cred, ""))

		return err
	}

	// The crypto helper logs in itself to reuse the device stored with its keys.
	var req *mautrix.ReqLogin
	if c.cred.Token == "" {
		req = loginReq(c.cred, "")
	}

	crypto, err := factory(c.mc, req)
	if err != nil {
		return err
	}

	c.crypto = crypto

	if n, ok := crypto.(DecryptFailureNotifier); ok {
		n.OnDecryptFailure(c.noteDecryptFailure)

		c.decryptFailures = true
	}

	c.mc.Crypto = crypto

	err = crypto.Init(loginCtx)
	if err != nil {
		_ = crypto.Close()

		return err
	}

	if h, ok := c.handler.(VerificationHandler); ok {
		if p, supported := crypto.(VerificationProvider); supported {
			c.verification, err = p.InitVerification(ctx, h.OnVerification)
			if err != nil {
				_ = crypto.Close()

				return err
			}
		}
	}

	c.logger.Info("end-to-end encryption enabled")

	return nil
}

func (c *Client) register(s *mautrix.DefaultSyncer) {
	s.OnSync(c.syncInvitations)

	onState := func(t event.Type, handler mautrix.EventHandler) {
		s.OnEventType(t, func(ctx context.Context, ev *event.Event) {
			// Stripped invite state belongs to Invitations, not the joined room cache.
			if ev.Mautrix.EventSource&event.SourceInvite != 0 {
				return
			}

			handler(ctx, ev)
		})
	}

	s.OnEventType(event.EventMessage, c.handleMessage)
	s.OnEventType(event.EventReaction, c.handleReaction)
	s.OnEventType(event.StateMember, c.handleMember)
	onState(event.StateRoomName, c.handleRoomName)
	s.OnEventType(event.AccountDataDirectChats, c.handleDM)
	onState(event.StateCanonicalAlias, c.handleCanonicalAlias)
	onState(event.StateJoinRules, c.handleJoinRules)
	onState(event.StateHistoryVisibility, c.handleHistoryVisibility)
	s.OnEventType(event.EventRedaction, c.handleRedaction)
	s.OnEventType(event.EphemeralEventTyping, c.handleTyping)
	onState(event.StateTopic, c.handleTopic)
	onState(event.StatePinnedEvents, c.handlePinnedEvents)
	onState(event.StateCreate, c.handleCreate)
	onState(event.StateEncryption, c.handleEncryption)
	onState(event.StateSpaceChild, c.handleSpaceChild)
	s.OnEventType(event.EphemeralEventPresence, c.handlePresence)
}

// newSyncFilter returns a /sync denylist filter that suppresses high-volume
// unused events (such as read receipts, per-room account data, stickers, and
// call signaling) while keeping the default timeline limit of 50 and letting
// unknown/future events through.
func newSyncFilter() *mautrix.Filter {
	ignoredState := []event.Type{
		event.StateRoomAvatar,
		event.StateServerACL,
		event.StateGuestAccess,
		event.StatePowerLevels,
	}

	ignoredTimeline := make([]event.Type, 0, len(ignoredState)+2)
	ignoredTimeline = append(ignoredTimeline, ignoredState...)
	ignoredTimeline = append(ignoredTimeline,
		event.EventSticker,
		event.Type{Type: "m.call.*"},
	)

	return &mautrix.Filter{
		Room: &mautrix.RoomFilter{
			AccountData: &mautrix.FilterPart{
				NotTypes: []event.Type{{Type: "*"}},
			},
			Ephemeral: &mautrix.FilterPart{
				NotTypes: []event.Type{event.EphemeralEventReceipt},
			},
			State: &mautrix.FilterPart{
				NotTypes: ignoredState,
			},
			Timeline: &mautrix.FilterPart{
				Limit:    50,
				NotTypes: ignoredTimeline,
			},
		},
	}
}

func (c *Client) maybeForceRelogin() bool {
	if !c.forceRelogin.Swap(false) || c.cred.Token != "" {
		return false
	}

	err := c.relogin(c.ctx)
	if err == nil {
		return false
	}

	c.apiLogger.Errorf("reconnect: %s", c.redactErr(err))

	if errors.Is(err, ErrAuthExpired) {
		c.handleSessionExpired(err)

		return true
	}

	return false
}

func (c *Client) syncLoop() {
	backoff := time.Second

	for c.ctx.Err() == nil {
		if c.maybeForceRelogin() {
			return
		}

		syncCtx, cancelSync := c.beginSyncAttempt()
		err := c.mc.SyncWithContext(syncCtx)
		restarted := c.endSyncAttempt(cancelSync)

		if c.ctx.Err() != nil {
			return
		}

		if c.handleSuspendRestart(restarted, err) {
			backoff = time.Second

			continue
		}

		if err == nil {
			continue
		}

		// A sync that was healthy before failing starts over with a short backoff.
		wasConnected := c.connected.Swap(false)

		var delayBase time.Duration

		delayBase, backoff = nextSyncBackoff(wasConnected, backoff)

		c.apiLogger.Errorf("sync: %s", c.redactErr(err))

		discErr, expired := c.handleSyncLoopError(err)
		if expired {
			return
		}

		if wasConnected {
			c.notifyDisconnect(discErr)
		}

		select {
		case <-c.ctx.Done():
		case <-time.After(jitterBackoff(delayBase)):
		}
	}
}

// readySyncer calls ready once, after the first sync response was processed.
type readySyncer struct {
	*mautrix.DefaultSyncer

	logger *logrus.Entry

	once          sync.Once
	ready         func()
	synced        func() (bool, time.Duration)
	isSynced      func() bool
	beforeLimited func(map[id.RoomID]string)
	afterLimited  func(map[id.RoomID]string)
	reconnected   func(ReconnectInfo) bool
	named         func(*mautrix.RespSync)
	track         func(*mautrix.RespSync, bool)
	summary       func(*mautrix.RespSync)
	decrypted     func(*event.Event)
	failed        func(err error, wait time.Duration)
	syncDuration  *atomic.Int64

	begin       func()
	leftInvites func(*mautrix.RespSync)

	failures int // consecutive failed syncs, only used from the sync goroutine
}

func limitedRoomsFromSync(res *mautrix.RespSync) map[id.RoomID]string {
	if res == nil {
		return nil
	}

	var limited map[id.RoomID]string

	for roomID, room := range res.Rooms.Join {
		if room != nil && room.Timeline.Limited {
			if limited == nil {
				limited = make(map[id.RoomID]string)
			}

			limited[roomID] = room.Timeline.PrevBatch
		}
	}

	return limited
}

//nolint:funlen,gocyclo
func (r *readySyncer) ProcessResponse(ctx context.Context, res *mautrix.RespSync, since string) error {
	start := time.Now()

	r.begin()
	r.summary(res)
	r.track(res, since == "")

	var limited map[id.RoomID]string
	if since != "" && r.isSynced != nil && r.isSynced() {
		limited = limitedRoomsFromSync(res)
		if len(limited) > 0 && r.beforeLimited != nil {
			r.beforeLimited(limited)
		}
	}

	prepDuration := time.Since(start)
	syncerStart := time.Now()

	err := r.DefaultSyncer.ProcessResponse(ctx, res, since)
	if err != nil {
		if len(limited) > 0 && r.afterLimited != nil {
			r.afterLimited(limited)
		}

		return err
	}

	syncerDuration := time.Since(syncerStart)

	if r.failures > 0 {
		var reqDuration time.Duration
		if r.syncDuration != nil {
			reqDuration = time.Duration(r.syncDuration.Load())
		}

		if reqDuration > 0 {
			r.logger.Infof("sync recovered after %d failure(s) (request: %s)", r.failures, reqDuration)
		} else {
			r.logger.Infof("sync recovered after %d failure(s)", r.failures)
		}
	}

	r.failures = 0

	postStart := time.Now()

	r.leftInvites(res)
	reconnected, downtime := r.synced()

	postDuration := time.Since(postStart)
	namedStart := time.Now()

	r.named(res)

	namedDuration := time.Since(namedStart)
	readyStart := time.Now()

	r.once.Do(r.ready)

	deliveredLimited := false

	if reconnected && r.reconnected != nil {
		if limited == nil {
			limited = limitedRoomsFromSync(res)
		}

		deliveredLimited = r.reconnected(ReconnectInfo{
			Downtime:     downtime,
			LimitedRooms: limited,
		})
	}

	if !deliveredLimited && len(limited) > 0 && r.afterLimited != nil {
		r.afterLimited(limited)
	}

	readyDuration := time.Since(readyStart)
	totalDuration := time.Since(start)

	if since == "" {
		r.logger.Infof("initial sync processed in %s (prep: %s, syncer: %s, named: %s, post: %s, ready: %s)",
			totalDuration.Round(time.Millisecond),
			prepDuration.Round(time.Millisecond),
			syncerDuration.Round(time.Millisecond),
			namedDuration.Round(time.Millisecond),
			postDuration.Round(time.Millisecond),
			readyDuration.Round(time.Millisecond),
		)
	} else if totalDuration > 500*time.Millisecond {
		r.logger.Debugf("sync processed in %s (prep: %s, syncer: %s, named: %s, post: %s, ready: %s)",
			totalDuration.Round(time.Millisecond),
			prepDuration.Round(time.Millisecond),
			syncerDuration.Round(time.Millisecond),
			namedDuration.Round(time.Millisecond),
			postDuration.Round(time.Millisecond),
			readyDuration.Round(time.Millisecond),
		)
	}

	return nil
}

// OnFailedSync retries quickly at first, then backs off exponentially with
// jitter, instead of the 10 second fixed wait of the default syncer. The sync
// resumes from the last next_batch token, so no events are missed.
func (r *readySyncer) OnFailedSync(res *mautrix.RespSync, err error) (time.Duration, error) {
	if errors.Is(err, mautrix.MUnknownToken) || errors.Is(err, mautrix.MUserDeactivated) || errors.Is(err, mautrix.MMissingToken) {
		return 0, err
	}

	wait := jitterBackoff(min(time.Second<<min(r.failures, 5), maxSyncRetryWait))

	r.failures++

	r.failed(err, wait)

	return wait, nil
}

// Dispatch sees the events the crypto helper dispatches after decrypting them.
func (r *readySyncer) Dispatch(ctx context.Context, ev *event.Event) {
	r.decrypted(ev)
	r.DefaultSyncer.Dispatch(ctx, ev)
}

func (c *Client) enterBackground() bool {
	c.bgMu.Lock()
	if c.closed || (c.ctx != nil && c.ctx.Err() != nil) {
		c.bgMu.Unlock()

		return false
	}

	c.bgWG.Add(1)
	c.bgMu.Unlock()

	return true
}

func (c *Client) leaveBackground() {
	c.bgWG.Done()
}

func (c *Client) spawnBackground(fn func()) bool {
	if !c.enterBackground() {
		return false
	}

	go func() {
		defer c.leaveBackground()

		fn()
	}()

	return true
}

// Logout stops syncing and waits for background loops to exit before closing the E2EE store.
func (c *Client) Logout() {
	c.connected.Store(false)
	c.clearOwnDeviceConfirmed()

	c.bgMu.Lock()
	c.closed = true
	c.bgMu.Unlock()

	if c.cancel != nil {
		c.cancel()
	}

	c.stopHoldbacks()

	if closer, ok := c.verification.(interface{ Close() }); ok {
		closer.Close()
	}

	c.wg.Wait()
	c.bgWG.Wait()

	if c.crypto != nil {
		c.closeOnce.Do(func() {
			_ = c.crypto.Close()
		})
	}
}

// Connected reports whether the client is logged in.
func (c *Client) Connected() bool { return c.connected.Load() }

// Encrypted reports whether end-to-end encryption is enabled.
func (c *Client) Encrypted() bool { return c.crypto != nil }

// DeviceID is the ID of our device, as listed under the sessions of other clients.
// It is empty when end-to-end encryption is disabled.
func (c *Client) DeviceID() id.DeviceID {
	if c.crypto == nil {
		return ""
	}

	return c.mc.DeviceID
}

// Fingerprint is the fingerprint of our device's Ed25519 key, for manual verification.
// It is empty when end-to-end encryption is disabled.
func (c *Client) Fingerprint() string {
	if p, ok := c.crypto.(FingerprintProvider); ok {
		return p.Fingerprint()
	}

	return ""
}

// DeviceVerified reports whether our device is verified or cross-signed and
// trusted. Trust is resolved from the local crypto store, so verification or
// revocation done elsewhere is only reflected once sync has stored it. It is
// false when end-to-end encryption is disabled or the account has no
// cross-signing.
// When encryption is enabled, a read-only server request confirms our device
// still exists (reusing a confirmation recorded within the last minute from
// login or a prior check, invalidated on logout, relogin, or session expiry),
// so connectivity is required when uncached. A non-nil error, including a
// network error, a missing device or an authentication failure, means the
// state could not be determined, which is not the same as unverified.
func (c *Client) DeviceVerified(ctx context.Context) (bool, error) {
	if p, ok := c.crypto.(ConfirmingDeviceVerifier); ok {
		return p.DeviceVerifiedWithConfirm(ctx, c.confirmOwnDevice)
	}

	if p, ok := c.crypto.(DeviceVerifier); ok {
		return p.DeviceVerified(ctx)
	}

	return false, nil
}

// UserVerified reports whether userID is verified, which is the "secure" state
// of a WHOIS. For our own user it is DeviceVerified, for others their
// cross-signing master key must be signed by our user-signing key. Trust is
// resolved from the local crypto store. It is false when end-to-end encryption
// is disabled or the user has no known cross-signing keys.
func (c *Client) UserVerified(ctx context.Context, userID id.UserID) (bool, error) {
	if userID == c.mc.UserID {
		return c.DeviceVerified(ctx)
	}

	if p, ok := c.crypto.(UserVerifier); ok {
		return p.UserVerified(ctx, userID)
	}

	return false, nil
}

// UserID is our own user ID.
func (c *Client) UserID() id.UserID { return c.mc.UserID }

// IsDirect reports whether roomID is a direct message room.
func (c *Client) IsDirect(roomID id.RoomID) bool {
	c.RLock()
	defer c.RUnlock()

	if _, ok := c.dmChannels[roomID]; ok {
		return true
	}

	_, inferred := c.inferredDirectRoomLocked(roomID)

	return inferred
}

// DirectUsers returns the users of a direct message room.
func (c *Client) DirectUsers(roomID id.RoomID) []id.UserID {
	c.RLock()
	defer c.RUnlock()

	if users, ok := c.dmChannels[roomID]; ok {
		return slices.Clone(users)
	}

	if peer, inferred := c.inferredDirectRoomLocked(roomID); inferred {
		return []id.UserID{peer}
	}

	return nil
}

// inferredDirectRoomLocked is inferredDirectLocked for a room ID, c must be read locked.
func (c *Client) inferredDirectRoomLocked(roomID id.RoomID) (id.UserID, bool) {
	ch, ok := c.channels[roomID]
	if !ok {
		return "", false
	}

	ch.RLock()
	defer ch.RUnlock()

	return c.inferredDirectLocked(ch)
}

// DirectRoom returns the direct message room with userID, or "", excluding invitations and departed rooms.
func (c *Client) DirectRoom(userID id.UserID) id.RoomID {
	c.RLock()
	defer c.RUnlock()

	for roomID, users := range c.dmChannels {
		if _, invited := c.invitations[roomID]; invited {
			continue
		}

		if _, left := c.leftRooms[roomID]; left {
			continue
		}

		// m.direct can list rooms we never joined or left earlier, c.channels has entries for those too.
		if _, joined := c.joinedRooms[roomID]; !joined {
			continue
		}

		if len(users) == 1 && users[0] == userID {
			return roomID
		}
	}

	for roomID := range c.channels {
		if _, invited := c.invitations[roomID]; invited {
			continue
		}

		if _, left := c.leftRooms[roomID]; left {
			continue
		}

		if _, mapped := c.dmChannels[roomID]; mapped {
			continue
		}

		if peer, inferred := c.inferredDirectRoomLocked(roomID); inferred && peer == userID {
			return roomID
		}
	}

	return ""
}

// LastEventID returns the newest message event seen in a room, "" if none.
func (c *Client) LastEventID(roomID id.RoomID) id.EventID {
	c.RLock()
	ch, ok := c.channels[roomID]
	c.RUnlock()

	if !ok {
		return ""
	}

	ch.RLock()
	defer ch.RUnlock()

	return ch.LastEventID
}

// LastDeliveredEventID returns the newest message event, by timeline position, whose
// handler call has returned, "" if none. Unlike LastEventID, which advances before the
// handler is called, it never includes an event the handler has not seen yet, so a
// consumer that hands events on asynchronously can acknowledge up to it once it has
// handed over everything the handler returned for. Messages of the initial sync count
// as delivered, as they are never passed to the handler.
func (c *Client) LastDeliveredEventID(roomID id.RoomID) id.EventID {
	c.RLock()
	ch, ok := c.channels[roomID]
	c.RUnlock()

	if !ok {
		return ""
	}

	ch.RLock()
	defer ch.RUnlock()

	return ch.DeliveredEventID
}

// RoomInfo is a snapshot of a room.
type RoomInfo struct {
	ID       id.RoomID
	Name     string // alias, room name, member names or short ID, with ':' replaced by '/'
	IsDirect bool

	LastActivity int64 // timestamp in milliseconds of the newest message seen, 0 if none
}

// Rooms returns a snapshot of the known rooms (excluding invitations, departed rooms and 1:1 direct rooms).
func (c *Client) Rooms() []RoomInfo {
	c.RLock()
	defer c.RUnlock()

	rooms := make([]RoomInfo, 0, len(c.channels))

	for roomID, ch := range c.channels {
		if _, invited := c.invitations[roomID]; invited {
			continue
		}

		if _, left := c.leftRooms[roomID]; left {
			continue
		}

		ch.Lock()

		display := c.displayNameLocked(roomID, ch)
		_, inferred := c.inferredDirectLocked(ch)
		unresolved, direct, members, last := ch.nameUnresolvedLocked(), ch.IsDirect || inferred, len(ch.Members), ch.LastActivity

		// Withheld until SendDirect marks it, so it is not listed as a channel and dropped again.
		if !direct && c.creatingDirectRoomLocked(ch) {
			ch.Unlock()

			continue
		}

		// The name of a DM is not a channel name, the baseline stays what the consumer holds.
		if !direct {
			ch.reportNameLocked(display)
		}

		ch.noteListedLocked(direct)

		ch.Unlock()

		if unresolved {
			if c.debugEnabled() {
				c.logger.Debugf("room %s has no name or alias, listing it as %s", roomID, c.redactUser(display))
			}

			c.healRoomName(c.ctx, roomID, ch)
		}

		// m.direct can list rooms we never joined or left earlier; exclude unjoined DMs
		// while keeping joined DMs where the peer left (members == 1) so final messages
		// can still be replayed.
		if direct && c.skipUnjoinedDirectLocked(roomID, members) {
			continue
		}

		rooms = append(rooms, RoomInfo{
			ID:       roomID,
			Name:     display,
			IsDirect: direct,

			LastActivity: last,
		})
	}

	return rooms
}

// skipUnjoinedDirectLocked reports whether a direct room lacks enough membership
// state to be listed. c must be read-locked.
func (c *Client) skipUnjoinedDirectLocked(roomID id.RoomID, members int) bool {
	if members == 0 {
		return true
	}

	if members == 1 {
		_, joined := c.joinedRooms[roomID]

		return !joined
	}

	return false
}

// roomName converts an alias to a channel name, dropping the default provider.
func (c *Client) roomName(alias id.RoomAlias) string {
	if c.defaultProvider != "" {
		if name, ok := strings.CutSuffix(string(alias), ":"+c.defaultProvider); ok {
			return name
		}
	}

	return strings.Replace(string(alias), ":", "/", 1)
}

// DisplayName returns the known display name of a user, or "".
func (c *Client) DisplayName(userID id.UserID) string {
	c.RLock()
	defer c.RUnlock()

	if u, ok := c.users[userID]; ok && u.MemberEventContent != nil {
		return u.Displayname
	}

	return ""
}

// KnownUsers returns the IDs of all known users.
func (c *Client) KnownUsers() []id.UserID {
	c.RLock()
	defer c.RUnlock()

	ids := make([]id.UserID, 0, len(c.users))
	for userID := range c.users {
		ids = append(ids, userID)
	}

	return ids
}

// GetUserCount returns the total number of cached users.
func (c *Client) GetUserCount() int {
	c.RLock()
	defer c.RUnlock()

	return len(c.users)
}

// FindUser returns the first known user for which match returns true.
func (c *Client) FindUser(match func(userID id.UserID, displayName string) bool) (id.UserID, bool) {
	c.RLock()
	defer c.RUnlock()

	for userID, u := range c.users {
		var displayName string
		if u.MemberEventContent != nil {
			displayName = u.Displayname
		}

		if match(userID, displayName) {
			return userID, true
		}
	}

	return "", false
}

// userIDKeyLocked returns the cached copy of userID, if the user is cached, so
// per-user maps share a single copy of every ID. c must be locked.
func (c *Client) userIDKeyLocked(userID id.UserID) id.UserID {
	if u, ok := c.users[userID]; ok {
		return u.ID
	}

	return userID
}

// JoinedMembers returns the joined members of a room.
func (c *Client) JoinedMembers(ctx context.Context, roomID id.RoomID) ([]id.UserID, error) {
	var (
		resp *mautrix.RespJoinedMembers
		err  error
	)

	for attempt := 0; ; attempt++ {
		resp, err = c.mc.JoinedMembers(ctx, roomID)
		if err == nil {
			break
		}

		retry, herr := c.HandleRetry(ctx, "JoinedMembers", err, attempt, maxAPIRetries)
		if herr != nil {
			return nil, herr
		}

		if !retry {
			return nil, err
		}
	}

	ids := make([]id.UserID, 0, len(resp.Joined))
	for userID := range resp.Joined {
		ids = append(ids, userID)
	}

	return ids, nil
}

// Join joins a room by ID or alias, accepting a pending invitation if there is one.
func (c *Client) Join(ctx context.Context, roomIDOrAlias string) (id.RoomID, error) {
	if c.defaultProvider != "" && strings.HasPrefix(roomIDOrAlias, "#") && !strings.Contains(roomIDOrAlias, ":") {
		roomIDOrAlias += ":" + c.defaultProvider
	}

	var (
		resp *mautrix.RespJoinRoom
		err  error
	)

	for attempt := 0; ; attempt++ {
		resp, err = c.mc.JoinRoom(ctx, roomIDOrAlias, nil)
		if err == nil {
			break
		}

		retry, herr := c.HandleRetry(ctx, "Join", err, attempt, maxAPIRetries)
		if herr != nil {
			return "", herr
		}

		if !retry {
			return "", err
		}
	}

	c.persistAcceptedDirect(ctx, resp.RoomID)

	return resp.RoomID, nil
}

// Send sends a text message, as a thread reply when parentID is set.
func (c *Client) Send(ctx context.Context, roomID id.RoomID, parentID id.EventID, text string) (id.EventID, error) {
	return c.sendWithType(ctx, roomID, parentID, event.MsgText, text)
}

// SendEmote sends an m.emote (/me action) message, as a thread reply when parentID is set.
func (c *Client) SendEmote(ctx context.Context, roomID id.RoomID, parentID id.EventID, text string) (id.EventID, error) {
	return c.sendWithType(ctx, roomID, parentID, event.MsgEmote, text)
}

func (c *Client) sendWithType(ctx context.Context, roomID id.RoomID, parentID id.EventID, msgType event.MessageType, text string) (id.EventID, error) {
	content := newMessageContent(msgType, text)
	if parentID != "" {
		content.RelatesTo = &event.RelatesTo{Type: event.RelThread, EventID: parentID}
	}

	return c.sendMessage(ctx, roomID, &content)
}

// SendReply sends a native Matrix rich reply referencing replyToID, optionally inside threadRootID.
func (c *Client) SendReply(ctx context.Context, roomID id.RoomID, threadRootID, replyToID id.EventID, text string) (id.EventID, error) {
	return c.sendReplyWithType(ctx, roomID, threadRootID, replyToID, event.MsgText, text)
}

// SendEmoteReply sends a native Matrix rich m.emote reply referencing replyToID, optionally inside threadRootID.
func (c *Client) SendEmoteReply(ctx context.Context, roomID id.RoomID, threadRootID, replyToID id.EventID, text string) (id.EventID, error) {
	return c.sendReplyWithType(ctx, roomID, threadRootID, replyToID, event.MsgEmote, text)
}

func (c *Client) sendReplyWithType(ctx context.Context, roomID id.RoomID, threadRootID, replyToID id.EventID, msgType event.MessageType, text string) (id.EventID, error) {
	content := newMessageContent(msgType, text)

	switch {
	case replyToID != "":
		content.RelatesTo = &event.RelatesTo{
			InReplyTo: &event.InReplyTo{EventID: replyToID},
		}
		if threadRootID != "" {
			content.RelatesTo.Type = event.RelThread
			content.RelatesTo.EventID = threadRootID
		}
	case threadRootID != "":
		content.RelatesTo = &event.RelatesTo{Type: event.RelThread, EventID: threadRootID}
	}

	return c.sendMessage(ctx, roomID, &content)
}

func (c *Client) sendMessage(ctx context.Context, roomID id.RoomID, content *event.MessageEventContent) (id.EventID, error) {
	txnID := c.mc.TxnID()
	for attempt := 0; ; attempt++ {
		resp, err := c.mc.SendMessageEvent(ctx, roomID, event.EventMessage, content, mautrix.ReqSendEvent{TransactionID: txnID})
		if err == nil {
			c.cacheSentMessageEvent(roomID, resp.EventID, content)

			return resp.EventID, nil
		}

		retry, herr := c.HandleRetry(ctx, "Send", err, attempt, maxAPIRetries)
		if herr != nil {
			return "", herr
		}

		if !retry {
			return "", err
		}
	}
}

func (c *Client) doneCreatingDirectLocked(userID id.UserID) {
	if c.creatingDirect[userID] <= 1 {
		delete(c.creatingDirect, userID)

		return
	}

	c.creatingDirect[userID]--
}

// creatingDirectRoomLocked reports whether ch may be the room an in-flight SendDirect is
// creating, which is invite-only, unnamed and has the creator and one in-flight target. Sync can
// deliver it before CreateRoom returns, when it cannot be marked as a DM yet. A room is only
// withheld if nothing known contradicts that: a known peer must be an in-flight target, a room
// without a known peer is withheld too until its state arrives or the creation finishes.
// c must be read locked and ch locked.
func (c *Client) creatingDirectRoomLocked(ch *Channel) bool {
	if len(c.creatingDirect) == 0 || !ch.mayBeNewDirectLocked() {
		return false
	}

	peer, ok := c.singlePeerLocked(ch)
	if !ok {
		return false
	}

	if peer != "" {
		return c.creatingDirect[peer] != 0
	}

	// Nobody else is known yet, as before the invite is committed, and the join rule may not
	// have been dispatched yet. Listing such a room would mark it as a channel for good, so it
	// stays hidden until its state arrives or the creation finishes.
	return true
}

// creatingDirectRoom is creatingDirectRoomLocked for callers that hold no lock. Such a room must
// not be reported to the consumer as a channel, as that cannot be undone once SendDirect marks it.
func (c *Client) creatingDirectRoom(ch *Channel) bool {
	c.RLock()
	defer c.RUnlock()

	if len(c.creatingDirect) == 0 {
		return false
	}

	ch.RLock()
	defer ch.RUnlock()

	return !ch.IsDirect && c.creatingDirectRoomLocked(ch)
}

// mayBeNewDirectLocked reports whether nothing known about ch rules out a freshly created
// direct room. ch must be locked.
func (ch *Channel) mayBeNewDirectLocked() bool {
	if ch.listedAsChannel || ch.Name != "" || ch.Alias != "" || len(ch.AltAliases) != 0 || ch.worldReadable {
		return false
	}

	if ch.joinRule != "" && ch.joinRule != event.JoinRuleInvite {
		return false
	}

	return ch.joinedCount+ch.invitedCount <= 2
}

// singlePeerLocked returns the only user other than ourselves among the heroes and members
// of ch, "" if there is none, and false if there are several. c must be read locked and ch locked.
func (c *Client) singlePeerLocked(ch *Channel) (id.UserID, bool) {
	var peer id.UserID

	note := func(userID id.UserID) bool {
		if userID == c.mc.UserID || userID == peer {
			return true
		}

		if peer != "" {
			return false
		}

		peer = userID

		return true
	}

	for _, userID := range ch.heroes {
		if !note(userID) {
			return "", false
		}
	}

	for userID := range ch.Members {
		if !note(userID) {
			return "", false
		}
	}

	return peer, true
}

func (c *Client) ensureDirectRoom(ctx context.Context, userID id.UserID) (id.RoomID, error) {
	roomID := c.DirectRoom(userID)
	if roomID != "" {
		c.Lock()
		c.queueDirectLocked(ctx, roomID)
		c.Unlock()

		return roomID, nil
	}

	c.Lock()
	c.creatingDirect[userID]++
	c.Unlock()

	req := &mautrix.ReqCreateRoom{
		Preset:   "trusted_private_chat",
		Invite:   []id.UserID{userID},
		IsDirect: true,
	}

	var (
		resp *mautrix.RespCreateRoom
		err  error
	)

	for attempt := 0; ; attempt++ {
		resp, err = c.mc.CreateRoom(ctx, req)
		if err == nil {
			break
		}

		retry, herr := c.HandleRetry(ctx, "CreateRoom", err, attempt, maxAPIRetries)
		if herr != nil {
			c.Lock()
			c.doneCreatingDirectLocked(userID)
			c.Unlock()

			return "", herr
		}

		if !retry {
			c.Lock()
			c.doneCreatingDirectLocked(userID)
			c.Unlock()

			return "", err
		}
	}

	roomID = resp.RoomID

	// Classify as a DM before the slow m.direct write so a concurrent
	// Rooms() does not expose it as a channel; pendingDirect keeps
	// handleDM from dropping the mark.
	c.Lock()
	c.joinedRooms[roomID] = struct{}{}
	c.pendingDirect[roomID] = pendingAssoc{user: userID}
	c.addDirectLocked(roomID, userID)
	c.doneCreatingDirectLocked(userID)
	c.queueDirectLocked(ctx, roomID)
	c.Unlock()

	return roomID, nil
}

// SendDirect sends a message to userID, creating the direct room if needed.
func (c *Client) SendDirect(ctx context.Context, userID id.UserID, parentID id.EventID, text string) (id.EventID, error) {
	roomID, err := c.ensureDirectRoom(ctx, userID)
	if err != nil {
		return "", err
	}

	return c.Send(ctx, roomID, parentID, text)
}

// SendDirectEmote sends an m.emote (/me action) message to userID, creating the direct room if needed.
func (c *Client) SendDirectEmote(ctx context.Context, userID id.UserID, parentID id.EventID, text string) (id.EventID, error) {
	roomID, err := c.ensureDirectRoom(ctx, userID)
	if err != nil {
		return "", err
	}

	return c.SendEmote(ctx, roomID, parentID, text)
}

// SendDirectReply sends a native Matrix rich reply to userID, creating the direct room if needed.
func (c *Client) SendDirectReply(ctx context.Context, userID id.UserID, threadRootID, replyToID id.EventID, text string) (id.EventID, error) {
	roomID, err := c.ensureDirectRoom(ctx, userID)
	if err != nil {
		return "", err
	}

	return c.SendReply(ctx, roomID, threadRootID, replyToID, text)
}

// SendDirectEmoteReply sends a native Matrix rich m.emote reply to userID, creating the direct room if needed.
func (c *Client) SendDirectEmoteReply(ctx context.Context, userID id.UserID, threadRootID, replyToID id.EventID, text string) (id.EventID, error) {
	roomID, err := c.ensureDirectRoom(ctx, userID)
	if err != nil {
		return "", err
	}

	return c.SendEmoteReply(ctx, roomID, threadRootID, replyToID, text)
}

func (c *Client) cacheEvent(ev *event.Event) {
	if c.eventCache == nil || ev == nil || ev.ID == "" || ev.Type == event.EventEncrypted {
		return
	}

	cp := *ev
	c.eventCache.Add(cp.ID, &cp)
}

func (c *Client) evictEvent(eventID id.EventID) {
	if c.eventCache == nil || eventID == "" {
		return
	}

	c.eventCache.Remove(eventID)
}

// GetCachedEvent returns a shallow copy of the cached event for eventID, or nil if not cached.
func (c *Client) GetCachedEvent(eventID id.EventID) *event.Event {
	if c.eventCache == nil || eventID == "" {
		return nil
	}

	ev, ok := c.eventCache.Get(eventID)
	if !ok || ev == nil {
		return nil
	}

	cp := *ev

	return &cp
}

func (c *Client) cacheSentMessageEvent(roomID id.RoomID, eventID id.EventID, content *event.MessageEventContent) {
	if c.eventCache == nil || eventID == "" || content == nil {
		return
	}

	raw := map[string]any{
		"msgtype": string(content.MsgType),
		"body":    content.Body,
	}

	if content.RelatesTo != nil {
		rel := map[string]any{}
		if content.RelatesTo.Type != "" {
			rel["rel_type"] = string(content.RelatesTo.Type)
		}

		if content.RelatesTo.EventID != "" {
			rel["event_id"] = string(content.RelatesTo.EventID)
		}

		if content.RelatesTo.InReplyTo != nil && content.RelatesTo.InReplyTo.EventID != "" {
			rel["m.in_reply_to"] = map[string]any{
				"event_id": string(content.RelatesTo.InReplyTo.EventID),
			}
		}

		if len(rel) > 0 {
			raw["m.relates_to"] = rel
		}
	}

	if content.NewContent != nil {
		raw["m.new_content"] = map[string]any{
			"msgtype": string(content.NewContent.MsgType),
			"body":    content.NewContent.Body,
		}
	}

	copied := *content

	ev := &event.Event{
		ID:        eventID,
		RoomID:    roomID,
		Sender:    c.mc.UserID,
		Type:      event.EventMessage,
		Timestamp: time.Now().UnixMilli(),
		Content: event.Content{
			Parsed: &copied,
			Raw:    raw,
		},
	}

	c.cacheEvent(ev)
}

// Event returns a single event from the LRU cache if present, falling back to
// the homeserver API and decrypting it if encrypted and crypto is configured.
func (c *Client) Event(ctx context.Context, roomID id.RoomID, eventID id.EventID) (*event.Event, error) {
	if ev := c.GetCachedEvent(eventID); ev != nil && (roomID == "" || ev.RoomID == "" || ev.RoomID == roomID) {
		return ev, nil
	}

	for attempt := 0; ; attempt++ {
		ev, err := c.mc.GetEvent(ctx, roomID, eventID)
		if err == nil {
			if ev != nil && ev.RoomID == "" {
				ev.RoomID = roomID
			}

			dec, derr := c.decryptEvent(ctx, ev)
			if derr == nil && dec != nil {
				c.cacheEvent(dec)

				return dec, nil
			}

			c.cacheEvent(ev)

			return ev, nil
		}

		retry, herr := c.HandleRetry(ctx, "Event", err, attempt, maxAPIRetries)
		if herr != nil {
			return nil, herr
		}

		if !retry {
			return nil, err
		}
	}
}

func (c *Client) decryptEvent(ctx context.Context, ev *event.Event) (*event.Event, error) {
	if ev == nil || ev.Type != event.EventEncrypted || c.crypto == nil {
		return ev, nil
	}

	// Events from REST endpoints (/event, /messages) only carry raw content; Decrypt needs it parsed.
	if ev.Content.Parsed == nil {
		err := ev.Content.ParseRaw(event.EventEncrypted)
		if err != nil {
			c.logger.Warnf("failed to parse encrypted event %s: %s", ev.ID, c.redactErr(err))

			return nil, err
		}
	}

	dec, err := c.crypto.Decrypt(ctx, ev)
	if err != nil {
		if c.debugEnabled() {
			c.logger.Debugf("failed to decrypt event %s in %s (%s): %s", ev.ID, c.redactRoomLabel(ev.RoomID), ev.RoomID, c.redactErr(err))
		}

		return nil, err
	}

	return dec, nil
}
