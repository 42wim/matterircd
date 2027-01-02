//go:build signal

package signalclient

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/mautrix-signal/pkg/signalmeow"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/protobuf/signalpb"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/store"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/types"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/web"
	"go.mau.fi/util/dbutil"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	lru "github.com/hashicorp/golang-lru/v2"
	_ "github.com/mattn/go-sqlite3" // Register sqlite3 driver for signalmeow store.
	"github.com/sirupsen/logrus"
)

const (
	defaultDeviceName      = "matterircd"
	messageChanCap         = 100
	sentCacheSize          = 256
	msgCacheSize           = 2000
	emittedPostedCacheSize = 2000
	maxConnCallbackQueue   = 64
)

type connCallbackEvent struct {
	connect bool
	fatal   bool
	err     error
	onConn  func()
	onDisc  func(error)
}

// Enabled reports whether signalclient was compiled with -tags signal.
func Enabled() bool {
	return true
}

// UsersCache holds cached Signal contacts, groups, and canonical identity aliases.
// Its lock is separate from Client.RWMutex so I/O never blocks cache reads.
type UsersCache struct {
	mu                sync.RWMutex
	users             map[string]*User
	pniToACI          map[string]string
	phoneToACI        map[string]string
	usernameToID      map[string]string
	groups            map[string]*Group
	profileCacheUntil map[string]time.Time
	profileInFlight   map[string]*profileFlight
}

func newUsersCache() *UsersCache {
	return &UsersCache{
		users:             make(map[string]*User),
		pniToACI:          make(map[string]string),
		phoneToACI:        make(map[string]string),
		usernameToID:      make(map[string]string),
		groups:            make(map[string]*Group),
		profileCacheUntil: make(map[string]time.Time),
		profileInFlight:   make(map[string]*profileFlight),
	}
}

// Client is a Signal client mirroring matterclient's API and lifecycle.
type Client struct {
	sync.RWMutex

	cred Credentials

	User        *User
	Users       *UsersCache
	MessageChan chan *Message

	OnConnect    func()
	OnDisconnect func(err error)
	OnLinkPrompt func(uri string)

	ForceSyncOnReconnect bool

	//nolint:containedctx // Tied to the lifecycle of the persistent client session, matching matterclient.
	Ctx         context.Context
	loginCancel context.CancelFunc
	workerMu    sync.Mutex
	wg          sync.WaitGroup
	logoutMu    sync.Mutex

	cbMu      sync.Mutex
	cbQueue   []connCallbackEvent
	cbRunning bool

	groupFetchMu       sync.Mutex
	groupFetchInFlight map[string]*groupFetchPending
	groupFetchErrUntil map[string]time.Time

	connected            atomic.Bool
	closing              atomic.Bool
	sessionExpired       atomic.Bool
	authExpiredErr       atomic.Pointer[error]
	lastSentTS           atomic.Uint64
	wsPingInFlight       atomic.Bool
	suspendResetInFlight atomic.Bool
	watchdogResetWall    atomic.Int64
	watchdogResetSeq     atomic.Uint64
	watchdogClock        func() time.Time
	redactLogs           atomic.Int32
	apiStats             apiStatsCounters

	sm        *signalmeow.Client
	container *store.Container
	rawDB     *sql.DB
	lock      *sessionLock

	wsPingFunc             func(ctx context.Context) error
	forceReconnectFunc     func()
	stopReceiveLoopsFunc   func(sm *signalmeow.Client) error
	downloadAttachmentFunc func(ctx context.Context, ptr *signalpb.AttachmentPointer) ([]byte, error)
	fetchProfileFunc       func(ctx context.Context, aci uuid.UUID, refreshAfter time.Duration) (*types.Profile, error)
	fetchGroupFunc         func(ctx context.Context, groupID string) (*Group, error)
	updateGroupFunc        func(ctx context.Context, groupID string, change *signalmeow.GroupChange) error
	storageSyncFunc        func(ctx context.Context)
	httpPingURL            string

	sentCache          *lru.Cache[string, struct{}]
	msgCache           *lru.Cache[string, cachedChatMessage]
	emittedPostedCache *lru.Cache[string, struct{}]

	logger        *logrus.Entry
	rootLogger    *logrus.Logger
	apiLogger     *logrus.Entry
	rootAPILogger *logrus.Logger
}

// New creates a new Signal client configured with cred.
func New(cred Credentials) *Client {
	configureSignalNetwork()

	rootLogger, rootAPILogger := newLoggers()
	logger := rootLogger.WithFields(logrus.Fields{"prefix": logPrefix})
	apiLogger := rootAPILogger.WithFields(logrus.Fields{"prefix": apiLogPrefix})

	sentCache, _ := lru.New[string, struct{}](sentCacheSize)
	msgCache, _ := lru.New[string, cachedChatMessage](msgCacheSize)
	emittedPostedCache, _ := lru.New[string, struct{}](emittedPostedCacheSize)

	return &Client{
		cred:               cred,
		Users:              newUsersCache(),
		MessageChan:        make(chan *Message, messageChanCap),
		groupFetchInFlight: make(map[string]*groupFetchPending),
		groupFetchErrUntil: make(map[string]time.Time),
		sentCache:          sentCache,
		msgCache:           msgCache,
		emittedPostedCache: emittedPostedCache,
		rootLogger:         rootLogger,
		logger:             logger,
		rootAPILogger:      rootAPILogger,
		apiLogger:          apiLogger,
	}
}

// SetLogLevel sets the log level for signalclient internal logging and
// signalmeow WebSocket lifecycle logs. Lowering verbosity and benign
// WebSocket disconnect downgrades take effect immediately; raising verbosity
// for already-running signalmeow receive loops takes effect on the next Login.
func (c *Client) SetLogLevel(level string) {
	l, err := logrus.ParseLevel(level)
	if err != nil {
		c.logger.Warnf("Failed to parse specified log-level '%s': %#v", level, err)
	} else {
		c.rootLogger.SetLevel(l)
	}
}

// SetLogAPICalls sets the log level for signalmeow RPC/HTTP and Signal API
// call logging. Per-call API logs update immediately; already-running
// signalmeow receive loops pick up verbosity increases on the next Login.
func (c *Client) SetLogAPICalls(level string) {
	l, err := logrus.ParseLevel(level)
	if err != nil {
		c.logger.Warnf("Failed to parse specified log-level '%s': %#v", level, err)
	} else {
		c.rootAPILogger.SetLevel(l)
	}
}

// Connected reports whether the client currently has an active Signal WebSocket session.
func (c *Client) Connected() bool {
	return c.connected.Load()
}

// Me returns a copy of the authenticated Signal account, or nil before login.
func (c *Client) Me() *User {
	c.RLock()
	defer c.RUnlock()

	if c.User == nil {
		return nil
	}

	cp := *c.User

	return &cp
}

// Login opens the persisted Signal device store, connects to Signal's WebSockets,
// hydrates contacts and groups, and starts delivering events on MessageChan.
//
//nolint:funlen
func (c *Client) Login(ctx context.Context) error {
	configureSignalNetwork()

	if strings.TrimSpace(c.cred.StatePath) == "" {
		return errors.New("signalclient: StatePath must be configured")
	}

	rawDB, container, err := c.openStore(ctx, c.cred.StatePath)
	if err != nil {
		return err
	}

	device, err := c.loadDevice(ctx, container, c.cred.Account)
	if err != nil {
		_ = rawDB.Close()

		return err
	}

	if device == nil {
		_ = rawDB.Close()

		return ErrNotLinked
	}

	lock, err := acquireSessionLock(c.cred.StatePath, device.ACI.String())
	if err != nil {
		_ = rawDB.Close()

		return err
	}

	// Reload DeviceData after holding the exclusive session lock so a concurrent
	// Link cannot have replaced keys between initial discovery and lock acquisition.
	device, err = c.loadDeviceByACI(ctx, container, device.ACI)
	if err != nil {
		_ = rawDB.Close()

		lock.Release()

		return err
	}

	err = verifyDevicePassword(ctx, rawDB, device.ACI.String(), c.cred.Password)
	if err != nil {
		_ = rawDB.Close()

		lock.Release()

		return err
	}

	loginCtx, cancel := context.WithCancel(ctx)
	zlog := newSessionZerologger(c.logger, c.apiLogger, &c.closing, &c.redactLogs)
	loginCtx = zlog.WithContext(loginCtx)
	sm := signalmeow.NewClient(device, zlog, c.handleSignalEvent)

	me := &User{
		ACI:         device.ACI.String(),
		PhoneNumber: device.Number,
		Me:          true,
	}
	if device.PNI != uuid.Nil {
		me.PNI = device.PNI.String()
	}

	c.Lock()
	c.Ctx = loginCtx
	c.loginCancel = cancel
	c.lock = lock
	c.rawDB = rawDB
	c.container = container
	c.sm = sm
	c.User = me
	c.Unlock()

	c.CacheUser(me)

	c.workerMu.Lock()
	c.closing.Store(false)
	c.sessionExpired.Store(false)
	c.authExpiredErr.Store(nil)
	c.suspendResetInFlight.Store(false)
	c.wg.Add(2)
	c.workerMu.Unlock()

	statusChan, err := sm.StartReceiveLoops(loginCtx)
	if err != nil {
		c.wg.Add(-2)

		c.Lock()
		c.Ctx = nil
		c.loginCancel = nil
		c.lock = nil
		c.rawDB = nil
		c.container = nil
		c.sm = nil
		c.User = nil
		c.Unlock()

		cancel()

		_ = rawDB.Close()

		lock.Release()

		return fmt.Errorf("signalclient: start receive loops: %w", err)
	}

	go c.watchConnectionStatus(loginCtx, statusChan)
	go c.runSuspendWatchdog(loginCtx, sm)

	return c.finishLogin(ctx, loginCtx)
}

func (c *Client) finishLogin(ctx, loginCtx context.Context) error {
	err := c.loginAbortErr(loginCtx)
	if err != nil {
		_ = c.Logout(ctx)

		return err
	}

	c.resetSuspendWatchdog()
	c.connected.Store(true)

	err = c.loginAbortErr(loginCtx)
	if err != nil {
		_ = c.Logout(ctx)

		return err
	}

	// Hydrate contacts and groups from local store + storage service.
	c.SyncContacts(loginCtx)
	c.SyncGroups(loginCtx)

	err = c.loginAbortErr(loginCtx)
	if err != nil {
		_ = c.Logout(ctx)

		return err
	}

	return nil
}

func (c *Client) loginAbortErr(loginCtx context.Context) error {
	if c.sessionExpired.Load() {
		if errPtr := c.authExpiredErr.Load(); errPtr != nil && *errPtr != nil {
			return *errPtr
		}

		return ErrAuthExpired
	}

	return loginCtx.Err()
}

// Logout stops signalmeow receive loops, closes the SQLite store, and releases the session lock.
func (c *Client) Logout(_ context.Context) error {
	c.workerMu.Lock()
	c.closing.Store(true)
	c.workerMu.Unlock()

	c.connected.Store(false)
	c.suspendResetInFlight.Store(false)
	c.clearPendingConnCallbacks()

	c.logoutMu.Lock()
	defer c.logoutMu.Unlock()

	c.Lock()
	cancel := c.loginCancel
	c.loginCancel = nil
	sm := c.sm
	c.sm = nil
	stopReceiveLoopsFn := c.stopReceiveLoopsFunc
	rawDB := c.rawDB
	c.rawDB = nil
	c.container = nil
	lock := c.lock
	c.lock = nil
	c.Unlock()

	if cancel != nil {
		cancel()
	}

	// Wait for tracked workers to finish before StopReceiveLoops nils
	// sm.AuthedWS/UnauthedWS/GRPC without synchronization.
	c.wg.Wait()

	if sm != nil {
		if stopReceiveLoopsFn != nil {
			_ = stopReceiveLoopsFn(sm)
		} else {
			_ = sm.StopReceiveLoops()
		}
	}

	c.Lock()
	c.Ctx = nil
	c.Unlock()

	c.clearCaches()

	if rawDB != nil {
		_ = rawDB.Close()
	}

	if lock != nil {
		lock.Release()
	}

	return nil
}

func (c *Client) enterWorker() bool {
	c.workerMu.Lock()
	defer c.workerMu.Unlock()

	if c.closing.Load() {
		return false
	}

	c.wg.Add(1)

	return true
}

func bindSessionContext(ctx, sessionCtx context.Context) (context.Context, func()) {
	if sessionCtx == nil || sessionCtx == ctx {
		return ctx, func() {}
	}

	boundCtx, cancel := context.WithCancel(ctx)
	// Propagate session logout cancellation from c.Ctx onto the caller's context.
	stop := context.AfterFunc(sessionCtx, cancel)

	return boundCtx, func() {
		stop()
		cancel()
	}
}

func (c *Client) enterSessionSMCall(ctx context.Context) (context.Context, *signalmeow.Client, func(), error) {
	if !c.enterWorker() {
		return nil, nil, nil, ErrNotLinked
	}

	c.RLock()
	sm := c.sm
	sessionCtx := c.Ctx
	c.RUnlock()

	if sm == nil {
		c.wg.Done()

		return nil, nil, nil, ErrNotLinked
	}

	callCtx, stop := bindSessionContext(ctx, sessionCtx)

	return callCtx, sm, func() {
		stop()
		c.wg.Done()
	}, nil
}

func (c *Client) goTracked(fn func()) bool {
	if !c.enterWorker() {
		return false
	}

	go func() {
		defer c.wg.Done()

		fn()
	}()

	return true
}

func (c *Client) clearCaches() {
	c.Lock()
	c.User = nil
	c.Unlock()

	if c.msgCache != nil {
		c.msgCache.Purge()
	}

	if c.sentCache != nil {
		c.sentCache.Purge()
	}

	if c.emittedPostedCache != nil {
		c.emittedPostedCache.Purge()
	}

	if c.Users != nil {
		c.Users.mu.Lock()
		clear(c.Users.users)
		clear(c.Users.pniToACI)
		clear(c.Users.phoneToACI)
		clear(c.Users.usernameToID)
		clear(c.Users.groups)
		clear(c.Users.profileCacheUntil)
		c.Users.mu.Unlock()
	}

	c.groupFetchMu.Lock()
	clear(c.groupFetchErrUntil)
	c.groupFetchMu.Unlock()
}

const (
	signalPingPath       = "/v2/config"
	maxPingBodyDrainSize = 4096
)

func validateWSKeepaliveResponse(resp *signalpb.WebSocketResponseMessage, err error) error {
	if err != nil {
		return err
	}

	if resp == nil {
		return errors.New("signalclient: empty websocket ping response")
	}

	if resp.GetStatus() < http.StatusOK || resp.GetStatus() >= http.StatusMultipleChoices {
		return fmt.Errorf("signalclient: websocket ping failed: HTTP %d %s", resp.GetStatus(), resp.GetMessage())
	}

	return nil
}

func sendWSKeepalive(ctx context.Context, ws *web.SignalWebsocket) error {
	if ws == nil {
		return errors.New("signalclient: not connected")
	}

	resp, err := ws.SendRequest(ctx, http.MethodGet, signalPingPath, nil, nil)

	return validateWSKeepaliveResponse(resp, err)
}

func (c *Client) wsPingSnapshot() (*web.SignalWebsocket, context.Context, func(context.Context) error, bool) {
	// Snapshot sm.AuthedWS and check IsConnected under RLock so Logout's
	// Lock + c.sm = nil + StopReceiveLoops (which nils sm.AuthedWS) cannot race.
	c.RLock()
	defer c.RUnlock()

	if !c.connected.Load() || c.closing.Load() || c.sessionExpired.Load() {
		return nil, nil, nil, false
	}

	if c.wsPingFunc != nil {
		return nil, c.Ctx, c.wsPingFunc, true
	}

	if c.sm == nil || c.sm.AuthedWS == nil || !c.sm.AuthedWS.IsConnected() {
		return nil, nil, nil, false
	}

	return c.sm.AuthedWS, c.Ctx, nil, true
}

// WsPing sends a live authenticated request over Signal's WebSocket
// and waits for the server response, logout, or ctx expiration.
func (c *Client) WsPing(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	authedWS, sessionCtx, wsPingFn, ok := c.wsPingSnapshot()
	if !ok {
		return errors.New("signalclient: not connected")
	}

	if !c.wsPingInFlight.CompareAndSwap(false, true) {
		return errors.New("signalclient: websocket ping already in progress")
	}

	start := time.Now()
	done := make(chan error, 1)

	reqCtx, reqCancel := context.WithCancel(c.withLogCtx(ctx))
	defer reqCancel()

	if sessionCtx != nil {
		//nolint:contextcheck // Links caller ctx cancellation to the session lifecycle context.
		stop := context.AfterFunc(sessionCtx, reqCancel)
		defer stop()
	}

	go func() {
		defer c.wsPingInFlight.Store(false)

		if wsPingFn != nil {
			done <- wsPingFn(reqCtx)

			return
		}

		done <- sendWSKeepalive(reqCtx, authedWS)
	}()

	var err error

	select {
	case err = <-done:
	case <-reqCtx.Done():
		if ctx.Err() != nil {
			err = ctx.Err()
		} else {
			err = errors.New("signalclient: not connected")
		}
	}

	c.logAPICall("WsPing", start, err)

	return err
}

// HttpPing sends an authenticated HTTP GET request to Signal's chat API.
// Like matterclient and slackclient, it remains usable during transient
// WebSocket reconnects as long as the session has not logged out or expired.
func (c *Client) HttpPing(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	c.RLock()
	sm := c.sm
	sessionCtx := c.Ctx
	overrideURL := c.httpPingURL
	connected := c.connected.Load()
	c.RUnlock()

	sessionActive := connected || (sessionCtx != nil && sessionCtx.Err() == nil)
	if !sessionActive || c.sessionExpired.Load() || (overrideURL == "" && (sm == nil || sm.Store == nil)) {
		return errors.New("signalclient: not connected")
	}

	opt := &web.HTTPReqOpt{
		OverrideURL: overrideURL,
	}

	if sm != nil && sm.Store != nil {
		username, password := sm.Store.BasicAuthCreds()
		opt.Username = &username
		opt.Password = &password
	}

	start := time.Now()

	resp, err := web.SendHTTPRequest(c.withLogCtx(ctx), web.APIHostname, http.MethodGet, signalPingPath, opt)
	if err == nil {
		if resp.Body != nil {
			defer func() {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxPingBodyDrainSize))
				_ = resp.Body.Close()
			}()
		}

		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			err = web.HTTPStatusError{
				StatusCode: resp.StatusCode,
				Status:     resp.Status,
			}
		}
	}

	c.logAPICall("HttpPing", start, err)

	return err
}

// Ping verifies that the Signal WebSocket session is connected and responsive.
func (c *Client) Ping(ctx context.Context) error {
	return c.WsPing(ctx)
}

func sqliteDSN(statePath string) string {
	absPath, err := filepath.Abs(statePath)
	if err == nil {
		statePath = absPath
	}

	return (&url.URL{
		Scheme:   "file",
		OmitHost: true,
		Path:     filepath.ToSlash(statePath),
		RawQuery: url.Values{
			"_foreign_keys": {"on"},
			"_busy_timeout": {"5000"},
			"_journal_mode": {"WAL"},
			"_txlock":       {"immediate"},
		}.Encode(),
	}).String()
}

func (c *Client) openStore(ctx context.Context, statePath string) (*sql.DB, *store.Container, error) {
	err := restrictStateFilePerms(statePath)
	if err != nil {
		return nil, nil, err
	}

	dsn := sqliteDSN(statePath)

	rawDB, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, nil, fmt.Errorf("signalclient: open sqlite store: %w", err)
	}

	rawDB.SetMaxOpenConns(1)

	db, err := dbutil.NewWithDB(rawDB, "sqlite3")
	if err != nil {
		_ = rawDB.Close()

		return nil, nil, fmt.Errorf("signalclient: wrap sqlite store: %w", err)
	}

	container := store.NewStore(db, dbutil.NoopLogger)

	err = container.Upgrade(ctx)
	if err != nil {
		_ = rawDB.Close()

		return nil, nil, fmt.Errorf("signalclient: upgrade sqlite schema: %w", err)
	}

	_ = restrictSQLiteSidecarPerms(statePath)

	return rawDB, container, nil
}

func restrictStateFilePerms(statePath string) error {
	dir := filepath.Dir(statePath)
	if dir != "" && dir != "." {
		err := os.MkdirAll(dir, 0o700)
		if err != nil {
			return fmt.Errorf("signalclient: create state directory: %w", err)
		}
	}

	f, err := os.OpenFile(statePath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err == nil {
		_ = f.Close()
	} else if !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("signalclient: create state file: %w", err)
	}

	err = os.Chmod(statePath, 0o600)
	if err != nil {
		return fmt.Errorf("signalclient: chmod state file: %w", err)
	}

	return restrictSQLiteSidecarPerms(statePath)
}

func restrictSQLiteSidecarPerms(statePath string) error {
	for _, suffix := range []string{"-wal", "-shm"} {
		sidecar := statePath + suffix

		err := os.Chmod(sidecar, 0o600)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("signalclient: chmod sqlite sidecar %s: %w", suffix, err)
		}
	}

	return nil
}

func (c *Client) loadDevice(ctx context.Context, container *store.Container, account string) (*store.Device, error) {
	account = strings.TrimSpace(account)
	parsed, parseErr := uuid.Parse(account)

	if account != "" && parseErr == nil {
		return c.loadDeviceByACI(ctx, container, parsed)
	}

	devices, err := container.GetAllDevices(ctx)
	if err != nil {
		return nil, fmt.Errorf("signalclient: list linked devices: %w", err)
	}

	if len(devices) == 0 {
		return nil, ErrNotLinked
	}

	if account == "" {
		if len(devices) > 1 {
			return nil, errors.New("signalclient: multiple linked devices exist; specify account (phone number or ACI) on LOGIN")
		}

		return devices[0], nil
	}

	for _, dev := range devices {
		if strings.EqualFold(dev.Number, account) || strings.EqualFold(dev.ACI.String(), account) {
			return dev, nil
		}
	}

	return nil, ErrNotLinked
}

func (c *Client) loadDeviceByACI(ctx context.Context, container *store.Container, aci uuid.UUID) (*store.Device, error) {
	dev, err := container.DeviceByACI(ctx, aci)
	if err != nil {
		return nil, err
	}

	if dev == nil {
		return nil, ErrNotLinked
	}

	return dev, nil
}

func (c *Client) watchConnectionStatus(ctx context.Context, statusChan chan signalmeow.SignalConnectionStatus) {
	defer c.wg.Done()

	for {
		select {
		case <-ctx.Done():
			return
		case status, ok := <-statusChan:
			if !ok {
				if ctx.Err() == nil && c.connected.Swap(false) {
					c.suspendResetInFlight.Store(false)

					err := errors.New("signalclient: connection status stream closed")
					c.emit(&Message{Type: EventDisconnected, Err: err})
					c.enqueueDisconnectCallback(err, false)
				}

				return
			}

			c.handleConnectionStatus(ctx, status)
		}
	}
}

func isRoutineWSCloseError(err error) bool {
	code := websocket.CloseStatus(err)

	return code == websocket.StatusGoingAway || code == websocket.StatusServiceRestart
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

func (c *Client) handleConnectionStatus(ctx context.Context, status signalmeow.SignalConnectionStatus) {
	switch status.Event {
	case signalmeow.SignalConnectionEventConnected:
		if ctx.Err() != nil || c.sessionExpired.Load() {
			return
		}

		c.resetSuspendWatchdog()
		c.connected.Store(true)
		c.suspendResetInFlight.Store(false)
		c.emit(&Message{Type: EventConnected})
		c.enqueueConnectCallback()
	case signalmeow.SignalConnectionEventDisconnected,
		signalmeow.SignalConnectionEventError,
		signalmeow.SignalConnectionEventFatalError:
		c.connected.Store(false)
		suspendReset := c.suspendResetInFlight.Swap(false)

		discErr := status.Err
		if status.Event == signalmeow.SignalConnectionEventDisconnected && !suspendReset {
			discErr = wrapRoutineWSCloseError(discErr)
		}

		c.emit(&Message{Type: EventDisconnected, Err: discErr})
		c.enqueueDisconnectCallback(discErr, false)
	case signalmeow.SignalConnectionEventLoggedOut:
		//nolint:contextcheck // LoggedOut teardown runs asynchronously outside the canceled session context.
		c.handleSessionLoggedOut(status.Err)
	}
}

func (c *Client) handleSessionLoggedOut(cause error) {
	if c.sessionExpired.Load() {
		return
	}

	err := ErrAuthExpired
	if cause != nil && !errors.Is(cause, ErrAuthExpired) {
		err = fmt.Errorf("%w: %w", ErrAuthExpired, cause)
	} else if cause != nil {
		err = cause
	}

	if !c.authExpiredErr.CompareAndSwap(nil, &err) {
		return
	}

	if !c.sessionExpired.CompareAndSwap(false, true) {
		return
	}

	c.connected.Store(false)
	c.suspendResetInFlight.Store(false)

	c.emit(&Message{Type: EventLoggedOut, Err: err})
	c.enqueueDisconnectCallback(err, true)

	// Tear down asynchronously outside watchConnectionStatus / signalmeow
	// callbacks so Logout()'s c.wg.Wait() cannot deadlock and rawDB +
	// sessionLock are released for immediate /msg signal link re-linking.
	go func() {
		_ = c.Logout(context.Background())
	}()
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
		c.logger.Warnf("dropping Signal event %s: MessageChan full", msg.Type)
	}
}
