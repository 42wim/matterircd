package whatsappclient

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/sirupsen/logrus"
)

const (
	defaultDeviceName    = "matterircd"
	messageChanCap       = 100
	sentCacheSize        = 256
	msgCacheSize         = 2000
	emittedPostedSize    = 2000
	authorCacheSize      = 20000
	maxConnCallbackQueue = 64

	// keepAliveTimeoutResetThreshold forces a WebSocket reset after 2 consecutive
	// missed keepalive IQs (~50s) instead of waiting for whatsmeow's 3m default.
	keepAliveTimeoutResetThreshold = 2

	// maxAutoReconnectErrors caps whatsmeow's linear reconnect delay
	// (AutoReconnectErrors * 2s) at 60s so extended outages recover promptly.
	maxAutoReconnectErrors = 30

	// groupInfoRefreshTimeout bounds wa.GetGroupInfo IQs triggered from
	// whatsmeow's single-goroutine event callback so stalled IQs do not freeze
	// event dispatch for whatsmeow's 75s default timeout.
	groupInfoRefreshTimeout = 10 * time.Second
)

// UsersCache holds cached WhatsApp contacts, groups, and canonical LID/phone aliases.
// Its lock is separate from Client.RWMutex so I/O never blocks cache reads.
type UsersCache struct {
	mu                  sync.RWMutex
	users               map[string]*User
	lidToJID            map[string]string
	phoneToJID          map[string]string
	groups              map[string]*Group
	avatarURL           map[string]string
	avatarCacheUntil    map[string]time.Time
	avatarInFlight      map[string]*avatarFlight
	infoCacheUntil      map[string]time.Time
	infoInFlight        map[string]*userInfoFlight
	presences           map[string]*Presence
	presenceSubUntil    map[string]time.Time
	presenceSubGen      map[string]uint64
	presenceWaiters     map[string][]chan *Presence
	presenceSubInFlight map[string]*presenceSubFlight
}

func newUsersCache() *UsersCache {
	return &UsersCache{
		users:               make(map[string]*User),
		lidToJID:            make(map[string]string),
		phoneToJID:          make(map[string]string),
		groups:              make(map[string]*Group),
		avatarURL:           make(map[string]string),
		avatarCacheUntil:    make(map[string]time.Time),
		avatarInFlight:      make(map[string]*avatarFlight),
		infoCacheUntil:      make(map[string]time.Time),
		infoInFlight:        make(map[string]*userInfoFlight),
		presences:           make(map[string]*Presence),
		presenceSubUntil:    make(map[string]time.Time),
		presenceSubGen:      make(map[string]uint64),
		presenceWaiters:     make(map[string][]chan *Presence),
		presenceSubInFlight: make(map[string]*presenceSubFlight),
	}
}

type connCallbackEvent struct {
	connect bool
	fatal   bool
	err     error
	onConn  func()
	onDisc  func(error)
}

// Client is a WhatsApp client mirroring matterclient's and signalclient's API and lifecycle.
type Client struct {
	sync.RWMutex

	cred Credentials

	User        *User
	Users       *UsersCache
	MessageChan chan *Message

	OnConnect    func()
	OnDisconnect func(err error)
	OnLinkPrompt func(qrCode string)
	OnPairCode   func(pairCode string)

	//nolint:containedctx // Tied to the lifecycle of the persistent client session, matching matterclient.
	Ctx          context.Context
	loginCancel  context.CancelFunc
	stopCleanup  func() bool
	sessionGen   uint64
	connectReady chan error
	teardownDone chan struct{}
	wg           sync.WaitGroup

	connected              atomic.Bool
	closing                atomic.Bool
	sessionExpired         atomic.Bool
	initialConnected       atomic.Bool
	fatalErrMu             sync.Mutex
	fatalErr               error
	cbMu                   sync.Mutex
	cbQueue                []connCallbackEvent
	cbRunning              bool
	enablePresence         atomic.Bool
	presencePending        atomic.Bool
	fullSyncContactsDirty  atomic.Bool
	keepAliveResetInFlight atomic.Bool
	resetInFlightGen       atomic.Uint64
	resetMu                sync.Mutex
	connectGen             atomic.Uint64
	presenceGen            atomic.Uint64
	watchdogResetWall      atomic.Int64
	watchdogResetSeq       atomic.Uint64
	watchdogClock          func() time.Time
	redactLogs             atomic.Int32
	apiStats               apiStatsCounters

	wa                     *whatsmeow.Client
	handlerID              uint32
	container              *sqlstore.Container
	rawDB                  *sql.DB
	lock                   *sessionLock
	keepAliveFunc          func(ctx context.Context) (bool, bool)
	resetConnectionFunc    func()
	downloadAttachmentFunc func(ctx context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error)
	fetchAvatarFunc        func(ctx context.Context, jid types.JID) (*types.ProfilePictureInfo, error)
	fetchUserInfoFunc      func(ctx context.Context, jids []types.JID) (map[types.JID]types.UserInfo, error)
	subscribePresenceFunc  func(ctx context.Context, jid types.JID) error
	getGroupInfoFunc       func(ctx context.Context, jid types.JID) (*types.GroupInfo, error)
	presenceWaitTimeout    time.Duration

	sentCache     *lru.Cache[string, struct{}]
	emittedPosted *lru.Cache[string, struct{}]
	msgCache      *lru.Cache[string, cachedChatMessage]
	authorCache   *lru.Cache[string, string]
	groupSyncMu   sync.Mutex

	logger        *logrus.Entry
	rootLogger    *logrus.Logger
	apiLogger     *logrus.Entry
	rootAPILogger *logrus.Logger
}

// New creates a new WhatsApp client configured with cred.
func New(cred Credentials) *Client {
	rootLogger, rootAPILogger := newLoggers()
	logger := rootLogger.WithFields(logrus.Fields{"prefix": logPrefix})
	apiLogger := rootAPILogger.WithFields(logrus.Fields{"prefix": apiLogPrefix})

	sentCache, _ := lru.New[string, struct{}](sentCacheSize)
	emittedPosted, _ := lru.New[string, struct{}](emittedPostedSize)
	msgCache, _ := lru.New[string, cachedChatMessage](msgCacheSize)
	authorCache, _ := lru.New[string, string](authorCacheSize)

	return &Client{
		cred:          cred,
		Users:         newUsersCache(),
		MessageChan:   make(chan *Message, messageChanCap),
		sentCache:     sentCache,
		emittedPosted: emittedPosted,
		msgCache:      msgCache,
		authorCache:   authorCache,
		rootLogger:    rootLogger,
		logger:        logger,
		rootAPILogger: rootAPILogger,
		apiLogger:     apiLogger,
	}
}

// SetLogLevel sets the log level for whatsappclient internal logging.
func (c *Client) SetLogLevel(level string) {
	l, err := logrus.ParseLevel(level)
	if err != nil {
		c.logger.Warnf("Failed to parse specified log-level '%s': %#v", level, err)
	} else {
		c.rootLogger.SetLevel(l)
	}
}

// SetLogAPICalls sets the log level for whatsmeow / WhatsApp API call logging.
func (c *Client) SetLogAPICalls(level string) {
	l, err := logrus.ParseLevel(level)
	if err != nil {
		c.logger.Warnf("Failed to parse specified log-level '%s': %#v", level, err)
	} else {
		c.rootAPILogger.SetLevel(l)
	}
}

// SetEnablePresence configures whether the client announces PresenceAvailable
// on connect/reconnect (required by WhatsApp for inbound ChatPresence typing
// and SubscribePresence live presence updates).
func (c *Client) SetEnablePresence(enable bool) {
	if c == nil {
		return
	}

	c.enablePresence.Store(enable)

	if !enable {
		c.resetPresenceState()
	}
}

// PresenceEnabled reports whether live WhatsApp presence announcements and
// presence subscriptions are enabled for this client.
func (c *Client) PresenceEnabled() bool {
	return c != nil && c.enablePresence.Load()
}

// Connected reports whether the client currently has an active WhatsApp WebSocket session.
func (c *Client) Connected() bool {
	return c.connected.Load()
}

// Me returns a copy of the authenticated WhatsApp account, or nil before login.
func (c *Client) Me() *User {
	c.RLock()
	defer c.RUnlock()

	if c.User == nil {
		return nil
	}

	cp := *c.User

	return &cp
}

// Login opens the persisted WhatsApp device store, connects to WhatsApp,
// hydrates contacts and groups, and starts delivering events on MessageChan.
//
//nolint:funlen
func (c *Client) Login(ctx context.Context) error {
	if strings.TrimSpace(c.cred.StatePath) == "" {
		return errors.New("whatsappclient: StatePath must be configured")
	}

	gen, err := c.waitForInFlightTeardown(ctx)
	if err != nil {
		return err
	}

	rawDB, container, err := c.openStore(ctx, c.cred.StatePath)
	if err != nil {
		return err
	}

	device, lock, err := c.openLockedDevice(ctx, container, rawDB)
	if err != nil {
		_ = rawDB.Close()

		return err
	}

	loginCtx, cancel := context.WithCancel(ctx)
	wa := whatsmeow.NewClient(device, newWALogger(c.apiLogger, "whatsmeow", &c.redactLogs))
	wa.SetMediaHTTPClient(newMediaHTTPClient())
	wa.BackgroundEventCtx = loginCtx
	wa.AutoReconnectHook = func(err error) bool {
		return c.handleAutoReconnectError(loginCtx, wa, err)
	}

	me := deviceToUser(device)
	readyCh := make(chan error, 1)

	c.Lock()
	if c.sessionGen != gen {
		c.Unlock()
		cancel()

		_ = rawDB.Close()

		lock.Release()

		return context.Canceled
	}

	c.closing.Store(false)
	c.sessionExpired.Store(false)
	c.clearFatalErr()
	c.initialConnected.Store(false)

	if c.emittedPosted != nil {
		c.emittedPosted.Purge()
	}

	c.Ctx = loginCtx
	c.loginCancel = cancel
	c.lock = lock
	c.rawDB = rawDB
	c.container = container
	c.wa = wa
	c.User = me
	c.connectReady = readyCh
	c.Unlock()

	c.CacheUser(me)

	handlerID := wa.AddEventHandler(c.handleWhatsAppEvent)

	c.Lock()
	if c.sessionGen != gen || c.wa != wa {
		c.Unlock()
		wa.RemoveEventHandler(handlerID)
		cancel()

		_ = rawDB.Close()

		lock.Release()

		return context.Canceled
	}

	c.handlerID = handlerID
	c.Unlock()

	err = wa.ConnectContext(loginCtx)
	if err != nil {
		c.teardownSession(wa, handlerID)

		return fmt.Errorf("whatsappclient: connect: %w", err)
	}

	select {
	case readyErr := <-readyCh:
		if readyErr != nil {
			c.teardownSession(wa, handlerID)

			return readyErr
		}
	case <-loginCtx.Done():
		c.teardownSession(wa, handlerID)

		return cmp.Or(c.fatalSessionErr(), loginCtx.Err())
	}

	c.registerSessionCleanup(loginCtx, wa, handlerID)

	// Hydrate contacts from local SQLite store and joined groups from WhatsApp.
	c.SyncContacts(loginCtx)
	c.SyncGroups(loginCtx)

	return c.startWatchdogIfCurrent(gen, wa, handlerID, loginCtx)
}

func (c *Client) waitForInFlightTeardown(ctx context.Context) (uint64, error) {
	c.RLock()
	gen := c.sessionGen
	inFlight := c.teardownDone
	c.RUnlock()

	if inFlight == nil {
		return gen, nil
	}

	select {
	case <-inFlight:
	case <-ctx.Done():
		return 0, ctx.Err()
	}

	c.RLock()
	gen = c.sessionGen
	c.RUnlock()

	return gen, nil
}

func (c *Client) startWatchdogIfCurrent(gen uint64, wa *whatsmeow.Client, handlerID uint32, loginCtx context.Context) error {
	c.Lock()

	stillCurrent := c.sessionGen == gen && c.wa == wa && !c.closing.Load() && c.fatalSessionErr() == nil && loginCtx.Err() == nil
	if stillCurrent {
		c.wg.Add(1)
	}
	c.Unlock()

	if !stillCurrent {
		c.teardownSession(wa, handlerID)

		return cmp.Or(c.fatalSessionErr(), loginCtx.Err(), context.Canceled)
	}

	go func() {
		defer c.wg.Done()

		c.runSuspendWatchdog(loginCtx, wa)
	}()

	return nil
}

func (c *Client) openLockedDevice(ctx context.Context, container *sqlstore.Container, rawDB *sql.DB) (*store.Device, *sessionLock, error) {
	device, err := c.loadDevice(ctx, container, c.cred.Account)
	if err != nil {
		return nil, nil, err
	}

	if device == nil || device.ID == nil {
		return nil, nil, ErrNotLinked
	}

	canonicalJID := device.ID.ToNonAD().String()

	lock, err := acquireSessionLock(c.cred.StatePath, canonicalJID)
	if err != nil {
		return nil, nil, err
	}

	// Reload the device and verify its password while holding the exclusive account lock
	// so a concurrent LINK cannot swap keys or credentials between check and lock acquisition.
	device, err = c.loadDevice(ctx, container, canonicalJID)
	if err != nil {
		lock.Release()

		return nil, nil, err
	}

	if device == nil || device.ID == nil {
		lock.Release()

		return nil, nil, ErrNotLinked
	}

	err = verifyDevicePassword(ctx, rawDB, canonicalJID, c.cred.Password)
	if err != nil {
		lock.Release()

		return nil, nil, err
	}

	return device, lock, nil
}

func (c *Client) registerSessionCleanup(loginCtx context.Context, wa *whatsmeow.Client, handlerID uint32) {
	// Ensure session resources are released if loginCtx is canceled after Login returns.
	stopCleanup := context.AfterFunc(loginCtx, func() {
		c.teardownSession(wa, handlerID)
	})

	c.Lock()
	if c.wa == wa {
		c.stopCleanup = stopCleanup
	} else {
		stopCleanup()
	}
	c.Unlock()
}

func (c *Client) signalConnectReady(err error) {
	c.Lock()
	ch := c.connectReady
	c.connectReady = nil
	c.Unlock()

	if ch != nil {
		select {
		case ch <- err:
		default:
		}
	}
}

type sessionResources struct {
	cancel      context.CancelFunc
	stopCleanup func() bool
	readyCh     chan error
	wa          *whatsmeow.Client
	handlerID   uint32
	rawDB       *sql.DB
	lock        *sessionLock
}

func (c *Client) takeSessionResourcesLocked() sessionResources {
	res := sessionResources{
		cancel:      c.loginCancel,
		stopCleanup: c.stopCleanup,
		readyCh:     c.connectReady,
		wa:          c.wa,
		handlerID:   c.handlerID,
		rawDB:       c.rawDB,
		lock:        c.lock,
	}

	c.closing.Store(true)
	c.clearPendingConnCallbacks()
	c.resetMu.Lock()
	c.connectGen.Add(1)
	c.connected.Store(false)
	c.initialConnected.Store(false)
	c.keepAliveResetInFlight.Store(false)
	c.resetInFlightGen.Store(0)
	c.resetMu.Unlock()

	if c.emittedPosted != nil {
		c.emittedPosted.Purge()
	}

	c.loginCancel = nil
	c.stopCleanup = nil
	c.Ctx = nil
	c.connectReady = nil
	c.wa = nil
	c.handlerID = 0
	c.container = nil
	c.rawDB = nil
	c.lock = nil
	c.User = nil

	return res
}

func (c *Client) releaseSessionResources(res sessionResources) {
	if res.stopCleanup != nil {
		res.stopCleanup()
	}

	if res.readyCh != nil {
		select {
		case res.readyCh <- context.Canceled:
		default:
		}
	}

	if res.cancel != nil {
		res.cancel()
	}

	if res.wa != nil {
		if res.handlerID != 0 {
			res.wa.RemoveEventHandler(res.handlerID)
		}

		res.wa.Disconnect()
	}

	c.wg.Wait()

	c.Lock()

	noActiveSession := c.wa == nil
	if noActiveSession {
		c.connected.Store(false)
	}
	c.Unlock()

	if noActiveSession {
		c.purgeSessionCaches()
	}

	if res.rawDB != nil {
		_ = res.rawDB.Close()
	}

	if res.lock != nil {
		res.lock.Release()
	}
}

func (c *Client) purgeSessionCaches() {
	c.resetPresenceState()

	if c.msgCache != nil {
		c.msgCache.Purge()
	}

	if c.authorCache != nil {
		c.authorCache.Purge()
	}

	if c.sentCache != nil {
		c.sentCache.Purge()
	}

	if c.emittedPosted != nil {
		c.emittedPosted.Purge()
	}

	if c.Users != nil {
		c.Users.Purge()
	}
}

func (c *Client) teardownSession(expectedWA *whatsmeow.Client, expectedHandlerID uint32) {
	c.Lock()
	if c.wa != expectedWA {
		inFlight := c.teardownDone
		c.Unlock()

		if inFlight != nil {
			<-inFlight
		}

		return
	}

	res := c.takeSessionResourcesLocked()
	done := make(chan struct{})
	c.teardownDone = done
	c.Unlock()

	defer func() {
		close(done)
		c.Lock()
		if c.teardownDone == done {
			c.teardownDone = nil
		}
		c.Unlock()
	}()

	if res.handlerID == 0 {
		res.handlerID = expectedHandlerID
	}

	res.readyCh = nil
	c.releaseSessionResources(res)
}

func (c *Client) teardownCurrentSessionAsync() {
	c.RLock()
	wa := c.wa
	handlerID := c.handlerID
	c.RUnlock()

	if wa != nil {
		go c.teardownSession(wa, handlerID)
	}
}

// Logout disconnects whatsmeow, closes the SQLite store, and releases the session lock.
func (c *Client) Logout(_ context.Context) error {
	c.Lock()
	c.sessionGen++
	res := c.takeSessionResourcesLocked()
	inFlight := c.teardownDone

	var done chan struct{}
	if res.wa != nil || res.rawDB != nil || res.lock != nil || res.cancel != nil {
		done = make(chan struct{})
		c.teardownDone = done
	}
	c.Unlock()

	if done != nil {
		c.releaseSessionResources(res)
		close(done)

		c.Lock()
		if c.teardownDone == done {
			c.teardownDone = nil
		}
		c.Unlock()

		return nil
	}

	if inFlight != nil {
		<-inFlight
	}

	c.wg.Wait()
	c.purgeSessionCaches()

	return nil
}

// WsPing sends an active WhatsApp WebSocket keepalive IQ ping and blocks until
// the server responds or ctx expires.
func (c *Client) WsPing(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	c.RLock()
	wa := c.wa
	keepAliveFn := c.keepAliveFunc
	connected := c.connected.Load()
	c.RUnlock()

	if keepAliveFn == nil {
		if !connected || wa == nil || !wa.IsConnected() {
			return errors.New("whatsappclient: not connected")
		}

		//nolint:staticcheck // whatsmeow only exposes SendKeepAlive via DangerousInternals.
		keepAliveFn = wa.DangerousInternals().SendKeepAlive
	} else if !connected {
		return errors.New("whatsappclient: not connected")
	}

	start := time.Now()

	isSuccess, _ := keepAliveFn(ctx)

	// whatsmeow's sendKeepAlive returns (true, true) when clearResponseWaiters
	// unblocks respCh on disconnect or stream:error; re-check live state.
	if isSuccess && !c.connected.Load() {
		isSuccess = false
	}

	if isSuccess && wa != nil && (!wa.IsConnected() || !wa.IsLoggedIn()) {
		isSuccess = false
	}

	var err error

	if !isSuccess {
		if ctx.Err() != nil {
			err = ctx.Err()
		} else {
			err = errors.New("whatsappclient: keepalive ping failed")
		}
	}

	c.logAPICall("Ping", start, err)

	return err
}

// Ping verifies that the WhatsApp WebSocket session is connected and responsive.
func (c *Client) Ping(ctx context.Context) error {
	return c.WsPing(ctx)
}

func (c *Client) handleAutoReconnectError(ctx context.Context, wa *whatsmeow.Client, err error) bool {
	if (ctx != nil && ctx.Err() != nil) || errors.Is(err, store.ErrDeviceDeleted) {
		return false
	}

	if wa != nil {
		if wa.AutoReconnectErrors > maxAutoReconnectErrors {
			wa.AutoReconnectErrors = maxAutoReconnectErrors
		}

		nextDelay := time.Duration(wa.AutoReconnectErrors) * 2 * time.Second
		c.logger.Warnf("WhatsApp auto-reconnect failed (next retry in %s): %v", nextDelay, c.redactErr(err))
	}

	return true
}

func (c *Client) triggerConnectionReset(ctx context.Context, expectedWA *whatsmeow.Client, logReason func()) {
	c.triggerConnectionResetIf(ctx, expectedWA, nil, logReason)
}

func (c *Client) clearResetInFlight() {
	c.resetMu.Lock()
	c.keepAliveResetInFlight.Store(false)
	c.resetInFlightGen.Store(0)
	c.resetMu.Unlock()
}

func (c *Client) tryBeginReset() (uint64, bool) {
	c.resetMu.Lock()
	defer c.resetMu.Unlock()

	if !c.connected.Load() || c.keepAliveResetInFlight.Load() {
		return 0, false
	}

	gen := c.connectGen.Load()
	c.keepAliveResetInFlight.Store(true)
	c.resetInFlightGen.Store(gen + 1)

	return gen, true
}

func (c *Client) releaseResetForGen(gen uint64) {
	token := gen + 1

	c.resetMu.Lock()
	if c.resetInFlightGen.Load() == token {
		c.keepAliveResetInFlight.Store(false)
		c.resetInFlightGen.Store(0)
	}
	c.resetMu.Unlock()
}

func (c *Client) triggerConnectionResetIf(ctx context.Context, expectedWA *whatsmeow.Client, allow func() bool, logReason func()) {
	if ctx.Err() != nil || !c.connected.Load() || (allow != nil && !allow()) {
		return
	}

	gen, ok := c.tryBeginReset()
	if !ok {
		return
	}

	c.RLock()
	wa := c.wa
	resetFn := c.resetConnectionFunc
	c.RUnlock()

	stillCurrent := expectedWA == nil || wa == expectedWA
	if ctx.Err() != nil || !stillCurrent || (allow != nil && !allow()) {
		c.releaseResetForGen(gen)

		return
	}

	if resetFn == nil {
		if wa == nil {
			c.releaseResetForGen(gen)

			return
		}

		resetFn = wa.ResetConnection
	}

	if logReason != nil {
		logReason()
	}

	go c.runConnectionReset(ctx, gen, resetFn)
}

func (c *Client) runConnectionReset(ctx context.Context, gen uint64, resetFn func()) {
	if c.connectGen.Load() != gen {
		c.releaseResetForGen(gen)

		return
	}

	if ctx.Err() != nil || !c.connected.Load() {
		c.releaseResetForGen(gen)

		return
	}

	resetFn()
}

func (c *Client) openStore(ctx context.Context, statePath string) (*sql.DB, *sqlstore.Container, error) {
	err := restrictStateFilePerms(statePath)
	if err != nil {
		return nil, nil, err
	}

	rawDB, err := sql.Open("sqlite3", sqliteDSN(statePath))
	if err != nil {
		return nil, nil, fmt.Errorf("whatsappclient: open sqlite store: %w", err)
	}

	rawDB.SetMaxOpenConns(1)

	container := sqlstore.NewWithDB(rawDB, "sqlite3", newWALogger(c.apiLogger, "sqlstore", &c.redactLogs))

	err = container.Upgrade(ctx)
	if err != nil {
		_ = rawDB.Close()

		return nil, nil, fmt.Errorf("whatsappclient: upgrade sqlite schema: %w", err)
	}

	err = restrictSQLiteSidecarPerms(statePath)
	if err != nil {
		_ = rawDB.Close()

		return nil, nil, err
	}

	return rawDB, container, nil
}

func restrictStateFilePerms(statePath string) error {
	dir := filepath.Dir(statePath)
	if dir != "" && dir != "." {
		err := restrictDirPerms(dir)
		if err != nil {
			return err
		}
	}

	f, err := os.OpenFile(statePath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err == nil {
		_ = f.Close()
	} else if !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("whatsappclient: create state file: %w", err)
	}

	err = restrictFilePerms(statePath)
	if err != nil {
		return err
	}

	return restrictSQLiteSidecarPerms(statePath)
}

func restrictSQLiteSidecarPerms(statePath string) error {
	for _, suffix := range []string{"-wal", "-shm"} {
		sidecar := statePath + suffix

		_, err := os.Stat(sidecar)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil {
			return fmt.Errorf("whatsappclient: stat sqlite sidecar %s: %w", suffix, err)
		}

		err = restrictFilePerms(sidecar)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	return nil
}

func (c *Client) loadDevice(ctx context.Context, container *sqlstore.Container, account string) (*store.Device, error) {
	account = strings.TrimSpace(account)

	devices, err := container.GetAllDevices(ctx)
	if err != nil {
		return nil, fmt.Errorf("whatsappclient: list linked devices: %w", err)
	}

	if len(devices) == 0 {
		return nil, ErrNotLinked
	}

	if account == "" {
		if len(devices) > 1 {
			return nil, errors.New("whatsappclient: multiple linked devices exist; specify account (phone number or JID) on LOGIN")
		}

		return devices[0], nil
	}

	normDigits := ""
	if !strings.Contains(account, "@") {
		normDigits = normalizeDigits(account)
	}

	for _, dev := range devices {
		if dev.ID == nil {
			continue
		}

		nonAD := dev.ID.ToNonAD()
		if strings.EqualFold(dev.ID.String(), account) ||
			strings.EqualFold(nonAD.String(), account) ||
			strings.EqualFold(nonAD.User, account) ||
			(normDigits != "" && nonAD.User == normDigits) {
			return dev, nil
		}

		if !dev.LID.IsEmpty() && strings.EqualFold(dev.LID.ToNonAD().String(), account) {
			return dev, nil
		}
	}

	return nil, ErrNotLinked
}

func deviceToUser(dev *store.Device) *User {
	if dev == nil || dev.ID == nil {
		return nil
	}

	nonAD := dev.ID.ToNonAD()
	u := &User{
		JID:          nonAD.String(),
		PushName:     dev.PushName,
		BusinessName: dev.BusinessName,
		Me:           true,
	}

	if nonAD.Server == types.DefaultUserServer && nonAD.User != "" {
		u.PhoneNumber = "+" + nonAD.User
	}

	if !dev.LID.IsEmpty() {
		u.LID = dev.LID.ToNonAD().String()
	}

	return u
}

func normalizeDigits(s string) string {
	var b strings.Builder

	for i := range len(s) {
		c := s[i]
		if c >= '0' && c <= '9' {
			b.WriteByte(c)
		}
	}

	return b.String()
}

func (c *Client) emit(msg *Message) {
	if msg == nil || c.closing.Load() {
		return
	}

	c.RLock()
	ctx := c.Ctx
	c.RUnlock()

	if ctx != nil && ctx.Err() != nil {
		return
	}

	select {
	case c.MessageChan <- msg:
		return
	default:
	}

	if c.closing.Load() {
		return
	}

	var done <-chan struct{}
	if ctx != nil {
		done = ctx.Done()
	}

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()

	select {
	case c.MessageChan <- msg:
	case <-done:
	case <-timer.C:
		c.logger.Warnf("dropping WhatsApp event %s: MessageChan full", msg.Type)
	}
}

func (c *Client) storeFatalErr(err error) {
	if err == nil {
		return
	}

	c.fatalErrMu.Lock()
	if c.fatalErr == nil {
		c.fatalErr = err
	}
	c.fatalErrMu.Unlock()
}

func (c *Client) clearFatalErr() {
	c.fatalErrMu.Lock()
	c.fatalErr = nil
	c.fatalErrMu.Unlock()
}

func (c *Client) fatalSessionErr() error {
	c.fatalErrMu.Lock()
	defer c.fatalErrMu.Unlock()

	return c.fatalErr
}

func (c *Client) enqueueConnectCallback() {
	c.RLock()
	cb := c.OnConnect
	c.RUnlock()

	if cb == nil {
		return
	}

	c.enqueueConnCallback(connCallbackEvent{
		connect: true,
		onConn:  cb,
	})
}

func (c *Client) enqueueDisconnectCallback(err error, fatal bool) {
	c.RLock()
	cb := c.OnDisconnect
	c.RUnlock()

	if cb == nil {
		return
	}

	c.enqueueConnCallback(connCallbackEvent{
		fatal:  fatal,
		err:    err,
		onDisc: cb,
	})
}

func (c *Client) enqueueConnCallback(ev connCallbackEvent) {
	c.cbMu.Lock()
	if !ev.fatal && c.closing.Load() {
		c.cbMu.Unlock()

		return
	}

	if len(c.cbQueue) >= maxConnCallbackQueue {
		// Drop the oldest non-fatal transition so rapid flaps remain bounded
		// while preserving fatal auth-expiry notifications and latest state.
		dropped := false

		for i, item := range c.cbQueue {
			if !item.fatal {
				c.cbQueue = slices.Delete(c.cbQueue, i, i+1)
				dropped = true

				break
			}
		}

		if !dropped {
			c.cbQueue = c.cbQueue[1:]
		}
	}

	c.cbQueue = append(c.cbQueue, ev)
	if !c.cbRunning {
		c.cbRunning = true
		go c.drainConnCallbacks()
	}

	c.cbMu.Unlock()
}

func (c *Client) clearPendingConnCallbacks() {
	c.cbMu.Lock()
	c.cbQueue = slices.DeleteFunc(c.cbQueue, func(ev connCallbackEvent) bool {
		return !ev.fatal
	})
	c.cbMu.Unlock()
}

func (c *Client) drainConnCallbacks() {
	for {
		c.cbMu.Lock()
		if len(c.cbQueue) == 0 {
			c.cbRunning = false
			c.cbMu.Unlock()

			return
		}

		ev := c.cbQueue[0]
		c.cbQueue[0] = connCallbackEvent{}
		c.cbQueue = c.cbQueue[1:]

		if len(c.cbQueue) == 0 {
			c.cbQueue = nil
		}

		c.cbMu.Unlock()

		if ev.connect {
			if !c.closing.Load() && !c.sessionExpired.Load() && ev.onConn != nil {
				ev.onConn()
			}
		} else if ev.fatal || !c.closing.Load() {
			if ev.onDisc != nil {
				ev.onDisc(ev.err)
			}
		}
	}
}
