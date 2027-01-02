package googlechat

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/googlechatclient"
	"github.com/sirupsen/logrus"
)

const (
	protocolName              = "googlechat"
	ircHost                   = "chat.google.com"
	defaultPostSizeLimit      = 4096
	defaultScrollback         = 60
	maxScrollback             = 200
	msgMetaCacheSize          = 4096
	lastSentSummaryLen        = 90
	convSyncFailCooldown      = 60 * time.Second
	maxSyncFailEntries        = 256
	userResolveMissCooldown   = 60 * time.Second
	maxUserResolveMissEntries = 256
	defaultTokenSaveDebounce  = 10 * time.Minute
	eventUserUpdated          = "user_updated"
)

var (
	_                   bridge.RedactLogSetter = (*googlechatclient.Client)(nil)
	errPostNotInChannel                        = errors.New("post does not belong to channel")
)

// CachedPost stores parent summary context matching bridge/mattermost.CachedPost.
type CachedPost struct {
	RootID     string
	ParentUser *bridge.UserInfo
	ReplyMsg   string
}

type msgMeta struct {
	convID  string
	topicID string
	isDM    bool
}

type resolvedPost struct {
	convID   string
	topicID  string
	rawMsgID string
	isDM     bool
}

type GoogleChat struct {
	gc                    *googlechatclient.Client
	credentials           bridge.Credentials
	eventChan             chan *bridge.Event
	connected             atomic.Bool
	authExpired           atomic.Bool
	loggedOut             atomic.Bool
	initialLoginDone      atomic.Bool
	initialConnectPending atomic.Bool
	preLoginDisconnected  atomic.Bool
	authNotified          atomic.Bool

	authErrMu         sync.Mutex
	authExpiredErr    error
	clientConnectedFn func() bool

	done       chan struct{}
	logoutOnce sync.Once
	workerMu   sync.Mutex
	wg         sync.WaitGroup

	unregisterReloadHook func()

	dmChannelCache   *lru.Cache[string, string]
	msgParentCache   *lru.Cache[string, CachedPost]
	msgLastSentCache *lru.Cache[string, string]
	msgMetaCache     *lru.Cache[string, msgMeta]

	namesMu  sync.RWMutex
	chanByID map[string]string
	idByChan map[string]string
	nickByID map[string]string
	idByNick map[string]string
	realByID map[string]string

	tokenSaveMu          sync.Mutex
	tokenSaveFile        string
	tokenSaveDebounce    time.Duration
	tokenWritesClosed    bool
	hasSavedTokenState   bool
	lastSavedTokenState  googlechatclient.TokenState
	hasPendingTokenState bool
	pendingTokenState    googlechatclient.TokenState
	tokenSaveTimer       *time.Timer
	tokenSaveGen         uint64

	cfg *config.Config

	//nolint:containedctx // Tied to bridge lifecycle, matching bridge/mattermost and bridge/msteams.
	ctx    context.Context
	cancel context.CancelFunc

	lastTypingMu   sync.Mutex
	lastTypingSent map[string]int64

	syncFailMu    sync.Mutex
	syncFailUntil map[string]time.Time

	userResolveMissMu    sync.Mutex
	userResolveMissUntil map[string]time.Time
}

var (
	logger     *logrus.Entry
	loggerOnce sync.Once
)

// New logs in to Google Chat and returns a bridge.Bridger plus the underlying
// googlechatclient.Client, matching bridge/mattermost.New and bridge/msteams.New.
//
//nolint:funlen
func New(
	ctx context.Context,
	cfg *config.Config,
	cred bridge.Credentials,
	eventChan chan *bridge.Event,
	onWsConnect func(),
	onWsDisconnect func(error),
	onAuthPrompt func(googlechatclient.AuthPrompt),
) (bridge.Bridger, *googlechatclient.Client, error) {
	rc := cfg.Current()

	loggerOnce.Do(func() {
		logger = bridge.NewLogger("bridge/googlechat")
	})

	ourlog := logger.Logger
	applyBridgeLogLevel(ourlog, rc)

	bridgeCtx, bridgeCancel := context.WithCancel(ctx)

	g := &GoogleChat{
		credentials: cred,
		eventChan:   eventChan,
		cfg:         cfg,
		done:        make(chan struct{}),
		ctx:         bridgeCtx,
		cancel:      bridgeCancel,
		chanByID:    make(map[string]string),
		idByChan:    make(map[string]string),
		nickByID:    make(map[string]string),
		idByNick:    make(map[string]string),
		realByID:    make(map[string]string),
	}

	g.dmChannelCache, _ = lru.New[string, string](128)
	g.msgParentCache, _ = lru.New[string, CachedPost](256)
	g.msgLastSentCache, _ = lru.New[string, string](128)
	g.msgMetaCache, _ = lru.New[string, msgMeta](msgMetaCacheSize)

	gc := g.buildClient(rc, cred, onWsConnect, onWsDisconnect, onAuthPrompt)
	g.gc = gc

	var logState bridge.ClientLogState

	applyRuntimeConfig := func(rc *config.RuntimeConfig) {
		applyClientRuntimeConfigWithState(ourlog, gc, &logState, rc)
	}

	applyRuntimeConfig(rc)
	g.unregisterReloadHook = cfg.RegisterReloadHook(applyRuntimeConfig)

	err := gc.Login(bridgeCtx)
	if err != nil {
		g.abortStartup(bridgeCancel)

		return nil, nil, err
	}

	g.resolveConversationMembers(bridgeCtx)
	g.rebuildNames()

	if g.authExpired.Load() {
		g.abortStartup(bridgeCancel)
		g.logoutClientSync(ctx, gc)
		g.closeTokenWrites()

		return nil, nil, g.storedAuthExpiredErr()
	}

	if bridgeCtx.Err() != nil {
		g.abortStartup(bridgeCancel)
		g.logoutClientSync(ctx, gc)
		g.closeTokenWrites()

		return nil, nil, bridgeCtx.Err()
	}

	g.connected.Store(gc.Connected() && !g.preLoginDisconnected.Load())
	g.initialLoginDone.Store(true)

	// Re-check after publishing initialLoginDone in case authExpired fired in
	// the narrow window right before initialLoginDone became true.
	if g.authExpired.Load() {
		g.notifyAuthExpired(onWsDisconnect, g.storedAuthExpiredErr())
	}

	g.goTracked(g.handleGoogleChat)

	if !g.authExpired.Load() && !g.loggedOut.Load() && g.ctx.Err() == nil &&
		!g.preLoginDisconnected.Load() && g.initialConnectPending.Swap(false) && onWsConnect != nil {
		go onWsConnect()
	}

	return g, gc, nil
}

func applyClientRuntimeConfig(ourlog *logrus.Logger, gc *googlechatclient.Client, rc *config.RuntimeConfig) {
	applyClientRuntimeConfigWithState(ourlog, gc, nil, rc)
}

func applyClientRuntimeConfigWithState(ourlog *logrus.Logger, gc *googlechatclient.Client, logState *bridge.ClientLogState, rc *config.RuntimeConfig) {
	if ourlog != nil {
		applyBridgeLogLevel(ourlog, rc)
	}

	if logger != nil && gc != nil {
		logState.Apply(logger, "googlechatclient", gc, rc, &rc.GoogleChat.SharedConfig)
	}

	if gc != nil {
		gc.SetForceSyncOnReconnect(rc.GoogleChat.ForceSyncOnReconnect)
		gc.SetCacheClearCutoff(rc.GoogleChat.HeavySyncThreshold)
		gc.SetPollFallback(rc.GoogleChat.PollFallback)
	}
}

func (g *GoogleChat) tokenSaveDebounceInterval() time.Duration {
	if g.tokenSaveDebounce > 0 {
		return g.tokenSaveDebounce
	}

	return defaultTokenSaveDebounce
}

func (g *GoogleChat) stopTokenSaveTimerLocked() {
	g.tokenSaveGen++

	if g.tokenSaveTimer != nil {
		g.tokenSaveTimer.Stop()
		g.tokenSaveTimer = nil
	}
}

func (g *GoogleChat) closeTokenWrites() {
	g.tokenSaveMu.Lock()
	g.stopTokenSaveTimerLocked()
	g.tokenWritesClosed = true
	g.hasPendingTokenState = false
	g.pendingTokenState = googlechatclient.TokenState{}
	g.tokenSaveMu.Unlock()
}

func (g *GoogleChat) flushAndCloseTokenWrites() {
	g.tokenSaveMu.Lock()
	g.stopTokenSaveTimerLocked()
	g.tokenWritesClosed = true

	var (
		path  string
		state googlechatclient.TokenState
		flush bool
	)

	if g.hasPendingTokenState && !g.authExpired.Load() && g.tokenSaveFile != "" {
		path = g.tokenSaveFile
		state = g.pendingTokenState
		flush = true
	}

	g.hasPendingTokenState = false
	g.pendingTokenState = googlechatclient.TokenState{}

	var saveErr error

	if flush {
		saveErr = saveTokenState(path, state)
		if saveErr == nil {
			g.lastSavedTokenState = cloneTokenState(state)
			g.hasSavedTokenState = true
		}
	}

	g.tokenSaveMu.Unlock()

	if saveErr != nil && logger != nil {
		logger.Warnf("Failed to persist Google Chat token state to %s: %v", path, saveErr)
	}
}

func (g *GoogleChat) handleTokenUpdate(tokenFile string, state googlechatclient.TokenState) {
	if g.loggedOut.Load() || g.authExpired.Load() {
		return
	}

	g.tokenSaveMu.Lock()
	if g.tokenWritesClosed || g.loggedOut.Load() || g.authExpired.Load() {
		g.tokenSaveMu.Unlock()

		return
	}

	g.tokenSaveFile = tokenFile

	changed, immediate := classifyTokenUpdate(g.lastSavedTokenState, state, g.hasSavedTokenState)
	if !changed {
		g.stopTokenSaveTimerLocked()
		g.hasPendingTokenState = false
		g.pendingTokenState = googlechatclient.TokenState{}
		g.tokenSaveMu.Unlock()

		return
	}

	if !immediate {
		g.pendingTokenState = cloneTokenState(state)
		g.hasPendingTokenState = true

		if g.tokenSaveTimer == nil {
			g.tokenSaveGen++
			gen := g.tokenSaveGen
			g.tokenSaveTimer = time.AfterFunc(g.tokenSaveDebounceInterval(), func() {
				g.flushDebouncedTokenSave(gen)
			})
		}

		g.tokenSaveMu.Unlock()

		return
	}

	g.stopTokenSaveTimerLocked()

	saveErr := saveTokenState(tokenFile, state)
	if saveErr == nil {
		g.lastSavedTokenState = cloneTokenState(state)
		g.hasSavedTokenState = true
		g.hasPendingTokenState = false
		g.pendingTokenState = googlechatclient.TokenState{}
	} else {
		g.pendingTokenState = cloneTokenState(state)
		g.hasPendingTokenState = true
	}

	g.tokenSaveMu.Unlock()

	if saveErr != nil && logger != nil {
		logger.Warnf("Failed to persist Google Chat token state to %s: %v", tokenFile, saveErr)
	}
}

func (g *GoogleChat) flushDebouncedTokenSave(gen uint64) {
	g.tokenSaveMu.Lock()
	if g.tokenWritesClosed || g.loggedOut.Load() || g.authExpired.Load() || !g.hasPendingTokenState || g.tokenSaveGen != gen {
		g.tokenSaveMu.Unlock()

		return
	}

	path := g.tokenSaveFile
	state := g.pendingTokenState
	g.tokenSaveTimer = nil

	saveErr := saveTokenState(path, state)
	if saveErr == nil {
		g.lastSavedTokenState = cloneTokenState(state)
		g.hasSavedTokenState = true
		g.hasPendingTokenState = false
		g.pendingTokenState = googlechatclient.TokenState{}
	}

	g.tokenSaveMu.Unlock()

	if saveErr != nil && logger != nil {
		logger.Warnf("Failed to persist Google Chat token state to %s: %v", path, saveErr)
	}
}

func classifyTokenUpdate(prev, next googlechatclient.TokenState, hasPrev bool) (bool, bool) {
	if !hasPrev || tokenStateMetaChanged(prev, next) {
		return true, true
	}

	changed := false

	for k, v := range next.Cookies {
		if prev.Cookies[k] != v {
			changed = true

			if !isRollingCookie(k) {
				return true, true
			}
		}
	}

	for k := range prev.Cookies {
		if _, ok := next.Cookies[k]; !ok {
			changed = true

			if !isRollingCookie(k) {
				return true, true
			}
		}
	}

	return changed, false
}

func tokenStateMetaChanged(prev, next googlechatclient.TokenState) bool {
	return prev.AccountType != next.AccountType ||
		prev.AuthUser != next.AuthUser ||
		prev.XSRFToken != next.XSRFToken ||
		prev.CSessionID != next.CSessionID ||
		prev.UserID != next.UserID ||
		prev.DisplayName != next.DisplayName ||
		prev.Email != next.Email ||
		prev.OrganizationID != next.OrganizationID
}

// isRollingCookie reports cookies that Google rotates opportunistically on
// routine responses (as opposed to core auth or short-lived RotateCookies
// PSIDTS tokens), so disk persistence can be coalesced safely.
func isRollingCookie(name string) bool {
	switch name {
	case "OTZ", "SIDCC", "__Secure-1PSIDCC", "__Secure-3PSIDCC",
		"NID", "AEC", "1P_JAR":
		return true
	default:
		return false
	}
}

func cloneTokenState(state googlechatclient.TokenState) googlechatclient.TokenState {
	cp := state
	if len(state.Cookies) > 0 {
		cp.Cookies = make(map[string]string, len(state.Cookies))
		maps.Copy(cp.Cookies, state.Cookies)
	} else {
		cp.Cookies = nil
	}

	return cp
}

func (g *GoogleChat) abortStartup(bridgeCancel context.CancelFunc) {
	g.workerMu.Lock()
	g.loggedOut.Store(true)
	g.workerMu.Unlock()

	g.connected.Store(false)

	if g.unregisterReloadHook != nil {
		g.unregisterReloadHook()
	}

	if g.done != nil {
		select {
		case <-g.done:
		default:
			close(g.done)
		}
	}

	bridgeCancel()
	g.wg.Wait()
	g.closeTokenWrites()
}

func (g *GoogleChat) logoutClientSync(ctx context.Context, gc *googlechatclient.Client) {
	if gc == nil {
		return
	}

	logoutCtx, cancel := logoutContext(ctx, gc.Timeout)
	defer cancel()

	_ = gc.Logout(logoutCtx)
}

func (g *GoogleChat) enterWorker() bool {
	g.workerMu.Lock()
	defer g.workerMu.Unlock()

	if g.loggedOut.Load() {
		return false
	}

	g.wg.Add(1)

	return true
}

func (g *GoogleChat) goTracked(fn func()) bool {
	if !g.enterWorker() {
		return false
	}

	go func() {
		defer g.wg.Done()

		fn()
	}()

	return true
}

func (g *GoogleChat) storeAuthExpiredErr(err error) {
	g.authErrMu.Lock()
	if g.authExpiredErr == nil {
		g.authExpiredErr = err
	}
	g.authErrMu.Unlock()
}

func (g *GoogleChat) storedAuthExpiredErr() error {
	g.authErrMu.Lock()
	err := g.authExpiredErr
	g.authErrMu.Unlock()

	if err == nil {
		return bridge.WrapAuthExpired(googlechatclient.ErrAuthExpired)
	}

	return err
}

func (g *GoogleChat) notifyAuthExpired(onWsDisconnect func(error), err error) {
	if g.loggedOut.Load() || !g.authNotified.CompareAndSwap(false, true) {
		return
	}

	if onWsDisconnect != nil {
		onWsDisconnect(err)
	}
}

func (g *GoogleChat) handleWsConnect(onWsConnect func()) {
	if !g.prepareWsConnect() {
		return
	}

	if onWsConnect != nil {
		onWsConnect()
	}
}

func (g *GoogleChat) prepareWsConnect() bool {
	if !g.enterWorker() {
		return false
	}
	defer g.wg.Done()

	if g.ctx.Err() != nil || g.authExpired.Load() {
		return false
	}

	if !g.initialLoginDone.Load() {
		g.preLoginDisconnected.Store(false)
		g.initialConnectPending.Store(true)

		return false
	}

	g.preLoginDisconnected.Store(false)
	g.connected.Store(true)

	renamed, changedUsers := g.rebuildNamesWithDiff()
	g.emitRenamedChannels(renamed, "")
	g.emitUpdatedUsers(changedUsers)

	return !g.loggedOut.Load() && g.ctx.Err() == nil && !g.authExpired.Load()
}

func (g *GoogleChat) handleWsDisconnect(err error, onWsDisconnect func(error)) {
	isAuth, shouldNotify, wrapped := g.prepareWsDisconnect(err)
	if !shouldNotify {
		return
	}

	if isAuth {
		g.notifyAuthExpired(onWsDisconnect, wrapped)

		return
	}

	if onWsDisconnect != nil {
		onWsDisconnect(wrapped)
	}
}

func (g *GoogleChat) prepareWsDisconnect(err error) (bool, bool, error) {
	if !g.enterWorker() {
		return false, false, nil
	}
	defer g.wg.Done()

	g.initialConnectPending.Store(false)

	if !g.initialLoginDone.Load() {
		g.preLoginDisconnected.Store(true)
	}

	if errors.Is(err, googlechatclient.ErrAuthExpired) {
		wrapped := bridge.WrapAuthExpired(err)
		g.storeAuthExpiredErr(wrapped)
		g.authExpired.Store(true)
		g.connected.Store(false)
		g.closeTokenWrites()

		return true, g.initialLoginDone.Load(), wrapped
	}

	g.connected.Store(false)

	if errors.Is(err, googlechatclient.ErrRoutineReconnect) {
		err = bridge.WrapRoutineReconnect(err)
	}

	return false, g.initialLoginDone.Load(), err
}

func (g *GoogleChat) buildClient(
	rc *config.RuntimeConfig,
	cred bridge.Credentials,
	onWsConnect func(),
	onWsDisconnect func(error),
	onAuthPrompt func(googlechatclient.AuthPrompt),
) *googlechatclient.Client {
	clientCred := buildClientCredentials(rc, cred)

	gc := googlechatclient.New(clientCred)
	gc.UserAgent = config.UserAgent
	gc.Timeout = rc.ClientTimeout
	gc.ForceSyncOnReconnect = rc.GoogleChat.ForceSyncOnReconnect
	gc.CacheClearCutoff = rc.GoogleChat.HeavySyncThreshold
	gc.PollFallback = rc.GoogleChat.PollFallback
	gc.OnAuthPrompt = onAuthPrompt
	gc.OnWsConnect = func() {
		g.handleWsConnect(onWsConnect)
	}
	gc.OnWsDisconnect = func(err error) {
		g.handleWsDisconnect(err, onWsDisconnect)
	}
	gc.ResolveMention = func(token string) (string, string) {
		uid := g.userIDForNick(token)
		if uid == "" {
			return "", ""
		}

		if u := gc.GetUser(uid); u != nil && u.DisplayName != "" {
			return uid, u.DisplayName
		}

		return uid, token
	}
	gc.FormatFontColor = g.formatFontColor

	tokenFile := rc.GoogleChat.TokenSaveFile
	if tokenFile != "" {
		g.tokenSaveMu.Lock()
		g.tokenSaveFile = tokenFile
		g.tokenSaveMu.Unlock()

		gc.OnTokenUpdate = func(state googlechatclient.TokenState) {
			g.handleTokenUpdate(tokenFile, state)
		}
	}

	return gc
}

func (g *GoogleChat) formatFontColor(rgbHex string) (string, string) {
	fc := g.cfg.Current().GoogleChat.Formatter
	if !fc.EnableFontColors {
		return "", ""
	}

	return utils.FormatIRCFontColor(rgbHex, fc.EnableIRCHexColors)
}

func buildClientCredentials(rc *config.RuntimeConfig, cred bridge.Credentials) googlechatclient.Credentials {
	clientCred := googlechatclient.Credentials{
		AccountType:   parseAccountType(rc.GoogleChat.AccountType),
		AuthUser:      max(0, rc.GoogleChat.AuthUser),
		SkipTLSVerify: rc.GoogleChat.SkipTLSVerify,
	}

	if rc.GoogleChat.TokenSaveFile != "" {
		saved, err := loadTokenState(rc.GoogleChat.TokenSaveFile)
		if err == nil && saved != nil {
			clientCred.TokenState = saved
		} else if err != nil && !os.IsNotExist(err) {
			logger.Warnf("Failed to load Google Chat token state from %s: %v", rc.GoogleChat.TokenSaveFile, err)
		}
	}

	// Credentials.Server carries an account type ("work"/"personal"/"auto") or numeric AuthUser index.
	if server := strings.TrimSpace(cred.Server); server != "" {
		switch strings.ToLower(server) {
		case "work", "personal", "auto":
			clientCred.AccountType = parseAccountType(server)
		default:
			idx, err := strconv.Atoi(server)
			if err == nil && idx >= 0 {
				clientCred.AuthUser = idx
			}
		}
	}

	// Inline cookies override saved cookies when supplied via LOGIN cookie <cookies> or PASS.
	if tok := strings.TrimSpace(cred.Token); tok != "" {
		clientCred.RawCookies = tok
		if strings.EqualFold(strings.TrimSpace(cred.Login), "cookie") {
			clientCred.TokenState = nil
		}
	}

	return clientCred
}

func parseAccountType(raw string) googlechatclient.AccountType {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "work":
		return googlechatclient.AccountWork
	case "personal":
		return googlechatclient.AccountPersonal
	default:
		return googlechatclient.AccountAuto
	}
}

func applyBridgeLogLevel(ourlog *logrus.Logger, rc *config.RuntimeConfig) {
	switch {
	case rc.Trace:
		ourlog.SetLevel(logrus.TraceLevel)
	case rc.Debug:
		ourlog.SetLevel(logrus.DebugLevel)
	default:
		ourlog.SetLevel(logrus.InfoLevel)
	}
}

func (g *GoogleChat) redactLogs() bool {
	return g != nil && g.cfg.RedactMessageLogsEnabled()
}

func (g *GoogleChat) redactErr(err error) error {
	return config.RedactLogError(g.redactLogs(), err)
}

// loadTokenState reads TokenSaveFile, accepting a googlechatclient.TokenState
// JSON snapshot, a browser DevTools JSON cookie array, a flat JSON object, or a
// raw "Cookie:" header string.
func loadTokenState(path string) (*googlechatclient.TokenState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var state googlechatclient.TokenState

	err = json.Unmarshal(data, &state)
	if err == nil && len(state.Cookies) > 0 {
		return &state, nil
	}

	cookies := googlechatclient.ParseCookies(string(data))
	if len(cookies) > 0 {
		return &googlechatclient.TokenState{
			Cookies: cookies,
		}, nil
	}

	return nil, errors.New("token file does not contain valid Google Chat cookies")
}

func saveTokenState(path string, state googlechatclient.TokenState) error {
	dir := filepath.Dir(path)

	err := os.MkdirAll(dir, 0o700)
	if err != nil {
		return err
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}

	tmpFile, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}

	tmpPath := tmpFile.Name()
	cleanup := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}

	err = tmpFile.Chmod(0o600)
	if err != nil {
		cleanup()

		return err
	}

	_, err = tmpFile.Write(data)
	if err != nil {
		cleanup()

		return err
	}

	err = tmpFile.Close()
	if err != nil {
		_ = os.Remove(tmpPath)

		return err
	}

	err = os.Rename(tmpPath, path)
	if err != nil {
		_ = os.Remove(tmpPath)

		return err
	}

	return nil
}

func (g *GoogleChat) Protocol() string {
	return protocolName
}

func (g *GoogleChat) Config() any {
	return &g.cfg.Current().GoogleChat
}

func (g *GoogleChat) BridgeConfig() *config.BridgeConfig {
	return &g.cfg.Current().GoogleChat.Bridge
}

func (g *GoogleChat) SharedConfig() *config.SharedConfig {
	return &g.cfg.Current().GoogleChat.SharedConfig
}

func (g *GoogleChat) FormatterConfig() *config.FormatterConfig {
	return &g.cfg.Current().GoogleChat.Formatter
}

func (g *GoogleChat) Connected() bool {
	return g.connected.Load() && !g.authExpired.Load() && !g.loggedOut.Load() && g.isClientConnected()
}

func (g *GoogleChat) isClientConnected() bool {
	if g.clientConnectedFn != nil {
		return g.clientConnectedFn()
	}

	return g.gc != nil && g.gc.Connected()
}

func (g *GoogleChat) GetPostSizeLimit() int {
	return defaultPostSizeLimit
}

func (g *GoogleChat) Logout(ctx context.Context) error {
	g.logoutOnce.Do(func() {
		g.workerMu.Lock()
		g.loggedOut.Store(true)
		g.workerMu.Unlock()

		g.connected.Store(false)

		if g.unregisterReloadHook != nil {
			g.unregisterReloadHook()
		}

		g.sendLogoutEvent(ctx)

		if g.done != nil {
			select {
			case <-g.done:
			default:
				close(g.done)
			}
		}

		if g.cancel != nil {
			g.cancel()
		}

		g.wg.Wait()
		g.logoutClientSync(ctx, g.gc)
		g.flushAndCloseTokenWrites()

		g.purgeCaches()
	})

	return nil
}

func (g *GoogleChat) purgeCaches() {
	if g.dmChannelCache != nil {
		g.dmChannelCache.Purge()
	}

	if g.msgParentCache != nil {
		g.msgParentCache.Purge()
	}

	if g.msgLastSentCache != nil {
		g.msgLastSentCache.Purge()
	}

	if g.msgMetaCache != nil {
		g.msgMetaCache.Purge()
	}

	g.namesMu.Lock()
	clear(g.chanByID)
	clear(g.idByChan)
	clear(g.nickByID)
	clear(g.idByNick)
	clear(g.realByID)
	g.namesMu.Unlock()

	g.lastTypingMu.Lock()
	clear(g.lastTypingSent)
	g.lastTypingMu.Unlock()

	g.syncFailMu.Lock()
	clear(g.syncFailUntil)
	g.syncFailMu.Unlock()

	g.userResolveMissMu.Lock()
	clear(g.userResolveMissUntil)
	g.userResolveMissMu.Unlock()
}

func logoutContext(ctx context.Context, timeoutSeconds int) (context.Context, context.CancelFunc) {
	timeout := time.Duration(timeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

func (g *GoogleChat) sendLogoutEvent(ctx context.Context) {
	if g.eventChan == nil {
		return
	}

	timer := time.NewTimer(time.Second)
	defer timer.Stop()

	select {
	case g.eventChan <- &bridge.Event{Type: "logout", Data: &bridge.LogoutEvent{}}:
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (g *GoogleChat) Ping(ctx context.Context, proto ...string) error {
	if g.gc == nil {
		return errors.New("client not initialized")
	}

	protocol := "ws"
	if len(proto) > 0 && proto[0] != "" {
		protocol = strings.ToLower(proto[0])
	}

	switch protocol {
	case "http", "rest":
		return g.gc.HttpPing(ctx)
	default:
		return g.gc.WsPing(ctx)
	}
}

func (g *GoogleChat) NormalizePostID(msgID string) string {
	trimmed := strings.TrimSpace(msgID)
	if raw, ok := decodeGoogleChatID(trimmed); ok {
		return raw
	}

	if convID, topicID, rawMsgID, isDM, ok := parseGoogleChatMessageURL(trimmed); ok {
		g.rememberMessageMeta(rawMsgID, convID, topicID, isDM)

		return encodeGoogleChatID(rawMsgID)
	}

	return ""
}

// PostURL implements the optional postURLFormatter interface used by /msg googlechat details.
func (g *GoogleChat) PostURL(_ context.Context, postID string, _ []*bridge.Event) string {
	rp, ok := g.resolvePostID(postID)
	if !ok {
		return ""
	}

	return googleChatMessageURL(g.gc.TokenState().AuthUser, rp.convID, rp.topicID, rp.rawMsgID, rp.isDM)
}

// ChannelUserPrefix implements bridge.ChannelRolePrefixer for Space owners/managers.
func (g *GoogleChat) ChannelUserPrefix(channelID, userID string) string {
	if g.gc.IsChannelAdmin(channelID, userID) {
		return "@"
	}

	return ""
}

func (g *GoogleChat) UpdateChannels(ctx context.Context) error {
	err := g.gc.UpdateChannels(ctx)
	if err != nil {
		return err
	}

	g.resolveConversationMembers(ctx)

	renamed, changedUsers := g.rebuildNamesWithDiff()
	if g.initialLoginDone.Load() {
		g.emitRenamedChannels(renamed, "")
		g.emitUpdatedUsers(changedUsers)
	}

	return nil
}

func (g *GoogleChat) resolveConversationMembers(ctx context.Context) {
	seen := make(map[string]struct{})
	ids := make([]string, 0)

	for _, conv := range g.gc.GetChannels() {
		for _, uid := range conv.Members {
			if uid == "" {
				continue
			}

			if _, dup := seen[uid]; !dup {
				seen[uid] = struct{}{}
				ids = append(ids, uid)
			}
		}
	}

	if len(ids) > 0 {
		_, _ = g.gc.ResolveUsers(ctx, ids)
	}
}

func (g *GoogleChat) Invite(ctx context.Context, channelID, username string) error {
	u := g.GetUserByUsername(ctx, username)
	if u != nil {
		return g.gc.AddChannelMember(ctx, channelID, u.User)
	}

	if strings.Contains(username, "@") {
		return g.gc.AddChannelMember(ctx, channelID, username)
	}

	return fmt.Errorf("user %s not found", username)
}

func (g *GoogleChat) Join(ctx context.Context, channelName string) (string, string, error) {
	convID := g.conversationIDByName(channelName)
	if convID == "" || g.isDMConversation(convID) {
		return "", "", fmt.Errorf("channel %s not found", channelName)
	}

	g.gc.SubscribeConversation(ctx, convID)

	return convID, g.Topic(ctx, convID), nil
}

func (g *GoogleChat) List(_ context.Context) (map[string]string, error) {
	convs := g.gc.GetChannels()
	out := make(map[string]string, len(convs))

	for _, conv := range convs {
		if conv.Type == googlechatclient.ConversationDM || conv.Type == googlechatclient.ConversationSelfNote || conv.IsHidden {
			continue
		}

		name := "#" + g.ircChannelName(conv.ID)
		out[name] = conv.Topic
	}

	return out, nil
}

func (g *GoogleChat) Part(ctx context.Context, channel string) error {
	convID := g.conversationIDByName(channel)
	if convID == "" {
		trimmed := strings.TrimSpace(channel)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			return fmt.Errorf("channel %s not found", channel)
		}

		convID = trimmed
	}

	if g.isDMConversation(convID) {
		return fmt.Errorf("channel %s not found", channel)
	}

	if g.cfg.GoogleChat().Bridge.PartFake {
		return nil
	}

	err := g.gc.LeaveChannel(ctx, convID)
	if err != nil {
		return err
	}

	g.evictDMChannelCache(convID)

	renamed, changedUsers := g.rebuildNamesWithDiff()
	if g.initialLoginDone.Load() {
		g.emitRenamedChannels(renamed, convID)
		g.emitUpdatedUsers(changedUsers)
	}

	return nil
}

func (g *GoogleChat) evictDMChannelCache(convID string) {
	if g.dmChannelCache == nil || convID == "" {
		return
	}

	for _, userID := range g.dmChannelCache.Keys() {
		if cached, ok := g.dmChannelCache.Peek(userID); ok && cached == convID {
			g.dmChannelCache.Remove(userID)
		}
	}
}

func (g *GoogleChat) SetTopic(ctx context.Context, channelID, text string) error {
	return g.gc.SetChannelTopic(ctx, channelID, text)
}

func (g *GoogleChat) Topic(_ context.Context, channelID string) string {
	if conv := g.gc.GetChannel(channelID); conv != nil {
		return conv.Topic
	}

	return ""
}

func (g *GoogleChat) Kick(ctx context.Context, channelID, username string) error {
	u := g.GetUserByUsername(ctx, username)
	if u == nil {
		return fmt.Errorf("user %s not found", username)
	}

	return g.gc.RemoveChannelMember(ctx, channelID, u.User)
}

func (g *GoogleChat) Nick(_ context.Context, _ string) error {
	return errors.New("changing nick is not supported by Google Chat")
}

func (g *GoogleChat) resolveOrCreateDMChannelID(ctx context.Context, userID string) (string, error) {
	if convID := g.GetDMChannelID(ctx, userID); convID != "" {
		return convID, nil
	}

	conv, err := g.gc.GetOrCreateDM(ctx, []string{userID})
	if err != nil {
		return "", err
	}

	g.dmChannelCache.Add(userID, conv.ID)

	return conv.ID, nil
}

func (g *GoogleChat) MsgUser(ctx context.Context, userID, text string) (string, error) {
	convID, err := g.resolveOrCreateDMChannelID(ctx, userID)
	if err != nil {
		return "", err
	}

	return g.MsgChannel(ctx, convID, text)
}

func (g *GoogleChat) MsgUserThread(ctx context.Context, userID, parentID, text string) (string, error) {
	convID, err := g.resolveOrCreateDMChannelID(ctx, userID)
	if err != nil {
		return "", err
	}

	return g.MsgChannelThread(ctx, convID, parentID, text)
}

func (g *GoogleChat) MsgChannel(ctx context.Context, channelID, text string) (string, error) {
	sendText := g.prepareOutgoingText(text)

	msg, err := g.gc.SendMessage(ctx, channelID, sendText)
	if err != nil {
		return "", err
	}

	encoded := encodeGoogleChatID(msg.ID)
	g.recordSentPost(msg.ID, encoded, channelID, msg.TopicID, sendText)

	return encoded, nil
}

func (g *GoogleChat) MsgChannelThread(ctx context.Context, channelID, parentID, text string) (string, error) {
	topicID := parentID
	if rp, ok := g.resolvePostID(parentID); ok {
		if channelID != "" && rp.convID != "" && rp.convID != channelID {
			return "", fmt.Errorf("%w: %s", errPostNotInChannel, parentID)
		}

		if rp.topicID != "" {
			topicID = rp.topicID
		} else {
			topicID = rp.rawMsgID
		}
	} else if raw, ok := decodeGoogleChatID(parentID); ok {
		topicID = raw
	}

	sendText := g.prepareOutgoingText(text)

	msg, err := g.gc.SendMessageThread(ctx, channelID, topicID, sendText)
	if err != nil {
		return "", err
	}

	encoded := encodeGoogleChatID(msg.ID)
	g.recordSentPost(msg.ID, encoded, channelID, topicID, sendText)

	return encoded, nil
}

func (g *GoogleChat) MsgUserQuote(ctx context.Context, userID, threadID, quotedPostID string, threaded bool, text string) (string, string, error) {
	convID, err := g.resolveOrCreateDMChannelID(ctx, userID)
	if err != nil {
		return "", "", err
	}

	return g.MsgChannelQuote(ctx, convID, threadID, quotedPostID, threaded, text)
}

func (g *GoogleChat) resolveQuoteTargetTopic(channelID, threadID, quotedPostID, quotedTopicID string) (string, error) {
	if threadID == "" || threadID == quotedPostID {
		return quotedTopicID, nil
	}

	trp, err := g.resolvePostInChannel(channelID, threadID)
	if err != nil {
		if errors.Is(err, errPostNotInChannel) {
			return "", err
		}

		return quotedTopicID, nil
	}

	if trp.topicID != "" {
		return trp.topicID, nil
	}

	if trp.rawMsgID != "" {
		return trp.rawMsgID, nil
	}

	return quotedTopicID, nil
}

func (g *GoogleChat) MsgChannelQuote(ctx context.Context, channelID, threadID, quotedPostID string, threaded bool, text string) (string, string, error) {
	rp, err := g.resolvePostInChannel(channelID, quotedPostID)
	if err != nil {
		return "", "", err
	}

	quotedMsg, err := g.fetchChatMessage(ctx, rp)
	if err != nil {
		return "", "", err
	}

	if quotedMsg == nil {
		return "", "", errors.New("post not found: " + quotedPostID)
	}

	if channelID != "" && quotedMsg.ConversationID != "" && quotedMsg.ConversationID != channelID {
		return "", "", fmt.Errorf("%w: %s", errPostNotInChannel, quotedPostID)
	}

	g.rememberMessageMeta(quotedMsg.ID, rp.convID, quotedMsg.TopicID, g.isDMConversation(rp.convID))

	quotedTopicID := quotedMsg.TopicID
	if quotedTopicID == "" {
		quotedTopicID = quotedMsg.ID
	}

	quote := googlechatclient.QuoteRef{
		ConversationID:     rp.convID,
		TopicID:            quotedTopicID,
		MessageID:          quotedMsg.ID,
		LastUpdateTimeUsec: quotedMsg.LastUpdateTimeUsec,
	}

	sendText := g.prepareOutgoingText(text)

	if threaded {
		targetTopicID, topicErr := g.resolveQuoteTargetTopic(channelID, threadID, quotedPostID, quotedTopicID)
		if topicErr != nil {
			return "", "", topicErr
		}

		msg, sendErr := g.gc.SendQuotedMessageThread(ctx, channelID, targetTopicID, sendText, quote)
		if sendErr != nil {
			return "", "", sendErr
		}

		encoded := encodeGoogleChatID(msg.ID)
		g.recordSentPost(msg.ID, encoded, channelID, targetTopicID, sendText)

		return encoded, encodeGoogleChatID(targetTopicID), nil
	}

	msg, sendErr := g.gc.SendQuotedMessage(ctx, channelID, sendText, quote)
	if sendErr != nil {
		return "", "", sendErr
	}

	encoded := encodeGoogleChatID(msg.ID)
	g.recordSentPost(msg.ID, encoded, channelID, msg.TopicID, sendText)

	return encoded, "", nil
}

func (g *GoogleChat) prepareOutgoingText(text string) string {
	sendText := googleChatActionText(text)
	fc := g.cfg.GoogleChat().Formatter

	if !fc.DisableEmoji {
		sendText = utils.EmojiReplaceAliases(sendText, fc.CustomEmoji)
	}

	return sendText
}

func googleChatActionText(text string) string {
	if after, ok := strings.CutPrefix(text, "\x01ACTION "); ok {
		return "*" + strings.TrimSuffix(after, "\x01") + "*"
	}

	return text
}

func (g *GoogleChat) recordSentPost(rawID, encodedID, channelID, topicID, text string) {
	if encodedID == "" {
		return
	}

	g.rememberMessageMeta(rawID, channelID, topicID, g.isDMConversation(channelID))

	if g.msgLastSentCache != nil {
		g.msgLastSentCache.Add(encodedID, g.formatSummary(text, lastSentSummaryLen))
	}

	parentID := ""
	if topicID != "" && topicID != rawID {
		parentID = encodeGoogleChatID(topicID)
	}

	g.cachePostContext(encodedID, parentID, g.GetMe(), text, g.cfg.GoogleChat().ShortenRepliesTo)
}

func (g *GoogleChat) removeLastSent(encodedID string) {
	if encodedID == "" || g.msgLastSentCache == nil {
		return
	}

	g.msgLastSentCache.Remove(encodedID)
}

func (g *GoogleChat) updateLastSentIfPresent(encodedID, text string) {
	if encodedID == "" || text == "" || g.msgLastSentCache == nil {
		return
	}

	if g.msgLastSentCache.Contains(encodedID) {
		g.msgLastSentCache.Add(encodedID, g.formatSummary(text, lastSentSummaryLen))
	}
}

func (g *GoogleChat) updateEditedPostContext(encodedID, topicID, text string) {
	if g.msgParentCache == nil {
		return
	}

	parentID := ""
	if topicID != "" && topicID != encodedID {
		parentID = encodeGoogleChatID(topicID)
	}

	sender := g.GetMe()

	if cached, found := g.msgParentCache.Get(encodedID); found {
		if cached.RootID != "" && cached.RootID != encodedID {
			parentID = cached.RootID
		}

		if cached.ParentUser != nil {
			sender = cached.ParentUser
		}
	}

	g.cachePostContext(encodedID, parentID, sender, text, g.cfg.GoogleChat().ShortenRepliesTo)
}

func (g *GoogleChat) GetLastSentMsgs() []string {
	if g.msgLastSentCache == nil {
		return []string{}
	}

	keys := g.msgLastSentCache.Keys()
	data := make([]string, 0, len(keys))

	for _, k := range keys {
		if msg, ok := g.msgLastSentCache.Get(k); ok {
			data = append(data, "[@@"+k+"] "+msg)
		}
	}

	return data
}

func (g *GoogleChat) ModifyPost(ctx context.Context, msgID, text string) error {
	rp, ok := g.resolvePostID(msgID)
	if !ok {
		return fmt.Errorf("message %s not found", msgID)
	}

	encodedID := encodeGoogleChatID(rp.rawMsgID)

	if text == "" {
		err := g.gc.DeleteMessage(ctx, rp.convID, rp.topicID, rp.rawMsgID)
		if err != nil {
			return err
		}

		g.removeLastSent(encodedID)
		g.removeMessageMeta(rp.rawMsgID)

		return nil
	}

	sendText := g.prepareOutgoingText(text)

	_, err := g.gc.EditMessage(ctx, rp.convID, rp.topicID, rp.rawMsgID, sendText)
	if err != nil {
		return err
	}

	g.updateLastSentIfPresent(encodedID, sendText)
	g.updateEditedPostContext(encodedID, rp.topicID, sendText)

	return nil
}

func (g *GoogleChat) AddReaction(ctx context.Context, msgID, emoji string) error {
	rp, ok := g.resolvePostID(msgID)
	if !ok {
		return fmt.Errorf("message %s not found", msgID)
	}

	key := ircEmojiToGoogleChatEmoji(emoji, g.cfg.GoogleChat().Formatter.CustomEmoji)

	return g.gc.AddReaction(ctx, rp.convID, rp.topicID, rp.rawMsgID, key)
}

func (g *GoogleChat) RemoveReaction(ctx context.Context, msgID, emoji string) error {
	rp, ok := g.resolvePostID(msgID)
	if !ok {
		return fmt.Errorf("message %s not found", msgID)
	}

	key := ircEmojiToGoogleChatEmoji(emoji, g.cfg.GoogleChat().Formatter.CustomEmoji)

	return g.gc.RemoveReaction(ctx, rp.convID, rp.topicID, rp.rawMsgID, key)
}

func (g *GoogleChat) HasCustomStatus(userID string) bool {
	return g.gc.GetCachedStatusNote(userID) != ""
}

func (g *GoogleChat) IsOnline(status string) bool {
	if status == "online" {
		return true
	}

	return strings.HasPrefix(status, "online (") && !strings.Contains(status, "): ")
}

func formatGoogleChatStatusNote(p *googlechatclient.Presence, now time.Time) string {
	base, expiresAt, ok := googlechatclient.StatusNoteWithExpiry(p)
	if !ok {
		return ""
	}

	return utils.FormatCustomStatus(base, expiresAt, "", nil, now)
}

func verifiedLastOnline(userID, status string, lastActivity, verifiedAt int64, now time.Time) string {
	if lastActivity <= 0 {
		return ""
	}

	// If the refresh failed and fell back to cache, omit unverified/stale
	// "Last online" timestamps for non-online users.
	if status != "online" {
		if verifiedAt == 0 || now.Unix()-verifiedAt > 5*60 {
			if logger != nil {
				logger.Debugf("StatusUser: User: %s omitting unverified lastOnline (%d, verified %d)", userID, lastActivity, verifiedAt)
			}

			return ""
		}

		if max(0, now.Unix()-lastActivity) < 20*60 {
			return ""
		}

		return utils.FormatLastOnline(lastActivity)
	}

	return utils.FormatLastOnline(lastActivity, true)
}

func (g *GoogleChat) StatusUser(ctx context.Context, userID string) (string, error) {
	if userID == "" || g.gc == nil {
		return "", nil
	}

	p, err := g.gc.GetPresenceFresh(ctx, userID)
	if err != nil {
		return "", err
	}

	if p == nil {
		return "offline", nil
	}

	now := time.Now()
	prefix := googlechatclient.MapAvailabilityToStatus(p)

	// Presence activity is in milliseconds.
	lastActivity := g.gc.GetUserLastActivity(userID) / 1000
	lastOnline := verifiedLastOnline(userID, prefix, lastActivity, p.VerifiedAt, now)

	status := prefix
	if lastOnline != "" {
		status += " (" + lastOnline + ")"
	}

	if note := formatGoogleChatStatusNote(p, now); note != "" {
		status += ": " + note
	}

	return status, nil
}

func (g *GoogleChat) StatusUsers(ctx context.Context) (map[string]string, error) {
	users := g.gc.GetUsers()
	ids := make([]string, 0, len(users))

	for _, u := range users {
		if u.ID != "" && !u.IsBot && !u.Deleted {
			ids = append(ids, u.ID)
		}
	}

	if len(ids) == 0 {
		return make(map[string]string), nil
	}

	return g.gc.GetStatuses(ctx, ids), nil
}

func (g *GoogleChat) SetStatus(ctx context.Context, status string) error {
	return g.gc.SetPresence(ctx, status)
}

// RefreshActivity implements bridge.ActivityRefresher.
func (g *GoogleChat) RefreshActivity(ctx context.Context) error {
	if g.gc == nil {
		return errors.New("client not initialized")
	}

	return g.gc.RefreshActivity(ctx)
}

func (g *GoogleChat) CreateChannel(ctx context.Context, channelName, _ string) (*bridge.ChannelInfo, error) {
	name := strings.TrimPrefix(channelName, "#")

	conv, err := g.gc.CreateSpace(ctx, name)
	if err != nil {
		return nil, err
	}

	renamed, changedUsers := g.rebuildNamesWithDiff()
	if g.initialLoginDone.Load() {
		g.emitRenamedChannels(renamed, conv.ID)
		g.emitUpdatedUsers(changedUsers)
	}

	return g.conversationToChannelInfo(conv), nil
}

func (g *GoogleChat) GetChannels() []*bridge.ChannelInfo {
	convs := g.gc.GetChannels()
	out := make([]*bridge.ChannelInfo, 0, len(convs))

	for _, conv := range convs {
		if conv.IsHidden {
			continue
		}

		out = append(out, g.conversationToChannelInfo(conv))
	}

	return out
}

func (g *GoogleChat) GetChannel(_ context.Context, channelID string) (*bridge.ChannelInfo, error) {
	conv := g.gc.GetChannel(channelID)
	if conv == nil {
		return nil, fmt.Errorf("channel %s not found", channelID)
	}

	return g.conversationToChannelInfo(conv), nil
}

func (g *GoogleChat) GetChannelCount() int {
	count := 0

	for _, conv := range g.gc.GetChannels() {
		if !conv.IsHidden {
			count++
		}
	}

	return count
}

// UsersPartial implements bridge.PartialUserLoader (Google Chat only caches users from joined conversations).
func (g *GoogleChat) UsersPartial() (bool, int) {
	return true, 0
}

func (g *GoogleChat) GetChannelName(_ context.Context, channelID string) string {
	if channelID == "" || strings.HasPrefix(channelID, "&") || strings.HasPrefix(channelID, "#") {
		return channelID
	}

	if g.isDMConversation(channelID) {
		return channelID
	}

	return "#" + g.ircChannelName(channelID)
}

func (g *GoogleChat) GetChannelID(ctx context.Context, name, _ string) string {
	if id := g.conversationIDByName(name); id != "" {
		return id
	}

	clean := strings.TrimSpace(name)
	if strings.HasPrefix(clean, "#") {
		return ""
	}

	if id := g.GetDMChannelID(ctx, clean); id != "" {
		return id
	}

	if uid := g.userIDForNick(clean); uid != "" {
		return g.GetDMChannelID(ctx, uid)
	}

	return ""
}

func (g *GoogleChat) GetLastViewedAt(_ context.Context, channelID string) int64 {
	return g.gc.GetChannelLastViewedAt(channelID)
}

func (g *GoogleChat) UpdateLastViewed(ctx context.Context, channelID string) {
	if channelID == "" {
		return
	}

	err := g.gc.MarkConversationRead(ctx, channelID, time.Now())
	if err != nil {
		logger.Debugf("UpdateLastViewed failed for %s: %v", channelID, g.redactErr(err))
	}
}

func (g *GoogleChat) UpdateLastViewedUser(ctx context.Context, userID string) error {
	convID := g.GetDMChannelID(ctx, userID)
	if convID == "" {
		return nil
	}

	return g.gc.MarkConversationRead(ctx, convID, time.Now())
}

func (g *GoogleChat) GetChannelUsers(ctx context.Context, channelID string) ([]*bridge.UserInfo, error) {
	members, err := g.gc.SyncConversationMembers(ctx, channelID)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		members = g.gc.GetChannelMembers(channelID)
	}

	if len(members) > 0 {
		_, _ = g.gc.ResolveUsers(ctx, members)
	}

	users := make([]*bridge.UserInfo, 0, len(members))

	for _, uid := range members {
		if u := g.gc.GetUser(uid); u != nil && u.Deleted {
			continue
		}

		if info := g.resolveUserInfo(ctx, uid, ""); info != nil {
			users = append(users, info)
		}
	}

	return users, nil
}

func (g *GoogleChat) GetUsers() []*bridge.UserInfo {
	rawUsers := g.gc.GetUsers()
	out := make([]*bridge.UserInfo, 0, len(rawUsers))

	for _, u := range rawUsers {
		if u == nil || u.Deleted {
			continue
		}

		out = append(out, g.userToUserInfo(u))
	}

	return out
}

func (g *GoogleChat) GetUser(ctx context.Context, userID string) *bridge.UserInfo {
	return g.resolveUserInfo(ctx, userID, "")
}

func (g *GoogleChat) isExternalUser(u *googlechatclient.User) bool {
	if u.IsExternal || u.IsConsumer {
		return true
	}

	me := g.gc.Me()
	if me != nil && u.ID == me.ID {
		return false
	}

	myOrgID := ""
	if me != nil {
		myOrgID = me.OrganizationID
	}

	if myOrgID == "" {
		myOrgID = g.gc.TokenState().OrganizationID
	}

	return myOrgID != "" && u.OrganizationID != "" && u.OrganizationID != myOrgID
}

// UserDetails implements bridge.UserDetailer for on-demand WHOIS details.
func (g *GoogleChat) UserDetails(ctx context.Context, userID string) bridge.UserDetails {
	if userID == "" || g.gc == nil {
		return bridge.UserDetails{}
	}

	u, _ := g.lookupOrResolveUser(ctx, userID)
	if u == nil {
		return bridge.UserDetails{}
	}

	details := bridge.UserDetails{
		Photo: u.AvatarURL,
		IsBot: u.IsBot,
	}

	if !u.IsBot {
		details.Email = u.Email

		if !g.isExternalUser(u) && g.cfg != nil {
			details.Directory = utils.ExpandDirectoryURL(
				g.cfg.GoogleChat().Bridge.DirectoryURL,
				g.nickForUserID(u.ID),
				u.Email,
				u.Email,
				u.FirstName,
				u.LastName,
			)
		}
	}

	return details
}

func (g *GoogleChat) GetUserChannels(_ context.Context, userID string) ([]string, error) {
	if userID == "" || g.gc == nil {
		return []string{}, nil
	}

	channelIDs := g.gc.GetUserChannelIDs(userID)
	out := make([]string, 0, len(channelIDs))

	for _, convID := range channelIDs {
		out = append(out, g.ircChannelName(convID))
	}

	return out, nil
}

func (g *GoogleChat) GetUserCount() int {
	if g.gc == nil {
		return 0
	}

	return g.gc.GetActiveUserCount()
}

// GetAPIStats returns cumulative outbound REST/RPC API call statistics for
// Google Chat, excluding long-poll WebChannel GET streams.
func (g *GoogleChat) GetAPIStats() bridge.APIStats {
	if g == nil || g.gc == nil {
		return bridge.APIStats{}
	}

	st := g.gc.APIStats()

	return bridge.APIStats{
		Calls:      st.Calls,
		Errors:     st.Errors,
		RateLimits: st.RateLimits,
		TotalMs:    st.TotalMs,
	}
}

func (g *GoogleChat) GetMe() *bridge.UserInfo {
	me := g.gc.Me()
	if me == nil {
		return &bridge.UserInfo{Me: true}
	}

	info := g.userToUserInfo(me)
	info.Me = true
	info.Ghost = false

	return info
}

func (g *GoogleChat) GetUserByUsername(ctx context.Context, username string) *bridge.UserInfo {
	if username == "" {
		return nil
	}

	if uid := g.userIDForNick(username); uid != "" {
		return g.resolveUserInfo(ctx, uid, "")
	}

	if u := g.gc.GetUser(username); u != nil {
		return g.userToUserInfo(u)
	}

	if u := g.gc.GetUserByEmail(username); u != nil {
		return g.userToUserInfo(u)
	}

	return nil
}

func (g *GoogleChat) SearchUsers(ctx context.Context, query string) ([]*bridge.UserInfo, error) {
	users, err := g.gc.SearchUsers(ctx, query, 50)
	if err != nil {
		return nil, err
	}

	out := make([]*bridge.UserInfo, 0, len(users))
	for _, u := range users {
		if u == nil || u.Deleted {
			continue
		}

		out = append(out, g.userToUserInfo(u))
	}

	return out, nil
}

func (g *GoogleChat) GetDMChannelID(_ context.Context, userID string) string {
	if cached, ok := g.dmChannelCache.Get(userID); ok {
		return cached
	}

	convID := g.gc.GetDMConversationID(userID)
	if convID != "" {
		g.dmChannelCache.Add(userID, convID)
	}

	return convID
}

func (g *GoogleChat) GetDMChannelName(_, userID2 string) string {
	return g.gc.GetDMConversationID(userID2)
}

func (g *GoogleChat) GetDMUser(ctx context.Context, channelName string) *bridge.UserInfo {
	me := g.gc.Me()

	myID := ""
	if me != nil {
		myID = me.ID
	}

	otherID, ok := g.GetDMOtherUserID(channelName, myID)
	if !ok {
		return nil
	}

	return g.resolveUserInfo(ctx, otherID, "")
}

func (g *GoogleChat) GetDMUserIDs(channelName string) (string, string, bool) {
	me := g.gc.Me()
	if me == nil {
		return "", "", false
	}

	other, ok := g.GetDMOtherUserID(channelName, me.ID)
	if !ok {
		return "", "", false
	}

	return me.ID, other, true
}

func (g *GoogleChat) GetDMOtherUserID(channelName, myUserID string) (string, bool) {
	conv := g.gc.GetChannel(channelName)
	if conv == nil {
		return "", false
	}

	if conv.Type == googlechatclient.ConversationSelfNote {
		return myUserID, myUserID != ""
	}

	if conv.Type != googlechatclient.ConversationDM {
		return "", false
	}

	for _, member := range conv.Members {
		if member != "" && member != myUserID {
			return member, true
		}
	}

	return "", false
}

func (g *GoogleChat) IsDMChannelName(channelName string) bool {
	if strings.HasPrefix(strings.TrimSpace(channelName), "#") {
		return false
	}

	return g.isDMConversation(channelName)
}

func (g *GoogleChat) GetTeamName(_ context.Context, _ string) string {
	return ""
}

func (g *GoogleChat) GetPostsSince(ctx context.Context, channelID string, since int64) []*bridge.Event {
	msgs, err := g.gc.GetMessagesSince(ctx, channelID, time.UnixMilli(since), maxScrollback)
	if err != nil {
		logger.Debugf("GetPostsSince(%s) failed: %v", channelID, g.redactErr(err))

		return nil
	}

	return g.chatMessagesToEvents(ctx, msgs, "replay")
}

func (g *GoogleChat) GetPosts(ctx context.Context, channelID string, limit int) []*bridge.Event {
	if limit <= 0 {
		limit = defaultScrollback
	}

	if limit > maxScrollback {
		limit = maxScrollback
	}

	msgs, err := g.gc.GetMessages(ctx, channelID, limit)
	if err != nil {
		logger.Debugf("GetPosts(%s) failed: %v", channelID, g.redactErr(err))

		return nil
	}

	return g.chatMessagesToEvents(ctx, msgs, "scrollback")
}

func (g *GoogleChat) GetReplayEvents(ctx context.Context, channelID string, since int64) []*bridge.Event {
	return g.GetPostsSince(ctx, channelID, since)
}

func (g *GoogleChat) GetPostChannelID(_ context.Context, postID string) string {
	rp, ok := g.resolvePostID(postID)
	if !ok {
		return ""
	}

	return rp.convID
}

func findChatMessageByID(msgs []*googlechatclient.ChatMessage, rawMsgID string) *googlechatclient.ChatMessage {
	for _, m := range msgs {
		if m != nil && m.ID == rawMsgID {
			return m
		}
	}

	return nil
}

func (g *GoogleChat) resolvePostInChannel(channelID, postID string) (resolvedPost, error) {
	if rp, ok := g.resolvePostID(postID); ok {
		if channelID != "" && rp.convID != "" && rp.convID != channelID {
			return resolvedPost{}, fmt.Errorf("%w: %s", errPostNotInChannel, postID)
		}

		return rp, nil
	}

	if channelID == "" {
		return resolvedPost{}, errors.New("unknown post " + postID)
	}

	rawMsgID, decoded := decodeGoogleChatID(postID)
	if !decoded {
		return resolvedPost{}, errors.New("unknown post " + postID)
	}

	return resolvedPost{
		convID:   channelID,
		topicID:  rawMsgID,
		rawMsgID: rawMsgID,
		isDM:     g.isDMConversation(channelID),
	}, nil
}

func (g *GoogleChat) fetchChatMessage(ctx context.Context, rp resolvedPost) (*googlechatclient.ChatMessage, error) {
	if msg := g.gc.GetCachedPost(rp.rawMsgID); msg != nil {
		if rp.convID != "" && msg.ConversationID != "" && msg.ConversationID != rp.convID {
			return nil, fmt.Errorf("%w: %s", errPostNotInChannel, rp.rawMsgID)
		}

		return msg, nil
	}

	topicID := rp.topicID
	if topicID == "" {
		topicID = rp.rawMsgID
	}

	msgs, err := g.gc.GetThreadMessages(ctx, rp.convID, topicID, defaultScrollback)
	if err == nil {
		if msg := findChatMessageByID(msgs, rp.rawMsgID); msg != nil {
			return msg, nil
		}
	}

	// If rawMsgID was an inline reply inside another topic after a restart,
	// list_messages(topicID=rawMsgID) won't match it; fall back to recent topics.
	recent, rErr := g.gc.GetMessages(ctx, rp.convID, defaultScrollback)
	if rErr != nil {
		if err != nil {
			return nil, err
		}

		return nil, rErr
	}

	return findChatMessageByID(recent, rp.rawMsgID), nil
}

func (g *GoogleChat) GetPost(ctx context.Context, channelID, postID string) (*bridge.QuotedPost, error) {
	rp, err := g.resolvePostInChannel(channelID, postID)
	if err != nil {
		return nil, err
	}

	msg, err := g.fetchChatMessage(ctx, rp)
	if err != nil {
		return nil, err
	}

	if msg == nil {
		return nil, errors.New("post not found: " + postID)
	}

	if channelID != "" && msg.ConversationID != "" && msg.ConversationID != channelID {
		return nil, fmt.Errorf("%w: %s", errPostNotInChannel, postID)
	}

	g.rememberMessageMeta(msg.ID, rp.convID, msg.TopicID, g.isDMConversation(rp.convID))

	parentID := ""
	if msg.RootMessageID != "" && msg.RootMessageID != msg.ID {
		parentID = encodeGoogleChatID(msg.RootMessageID)
	} else if msg.TopicID != "" && msg.TopicID != msg.ID {
		parentID = encodeGoogleChatID(msg.TopicID)
	}

	return &bridge.QuotedPost{
		ID:       encodeGoogleChatID(msg.ID),
		ParentID: parentID,
		Text:     msg.ContentText,
		Author:   g.resolveUserInfo(ctx, msg.FromID, msg.DisplayName),
	}, nil
}

func (g *GoogleChat) GetPostThread(ctx context.Context, postID string) []*bridge.Event {
	rp, ok := g.resolvePostID(postID)
	if !ok {
		return nil
	}

	topicID := rp.topicID
	if topicID == "" {
		topicID = rp.rawMsgID
	}

	msgs, err := g.gc.GetThreadMessages(ctx, rp.convID, topicID, defaultScrollback)
	if err != nil {
		logger.Debugf("GetPostThread(%s) failed: %v", postID, g.redactErr(err))

		return nil
	}

	return g.chatMessagesToEvents(ctx, msgs, "thread")
}

func (g *GoogleChat) SearchPosts(ctx context.Context, search string) []*bridge.Event {
	msgs, err := g.gc.SearchMessages(ctx, search, 50)
	if err != nil {
		logger.Debugf("SearchPosts failed: %v", g.redactErr(err))

		return nil
	}

	return g.chatMessagesToEvents(ctx, msgs, "search")
}

func (g *GoogleChat) GetFilesInfo(_ context.Context, _ []string) []*bridge.File {
	return nil
}

func (g *GoogleChat) IsChannelMember(channelID string) bool {
	me := g.gc.Me()
	if me == nil {
		return false
	}

	return g.gc.IsChannelMember(channelID, me.ID)
}

func (g *GoogleChat) allowTypingSend(channelName string, now int64) bool {
	const (
		typingDebounceMs   = 4000
		maxTypingCacheSize = 256
	)

	g.lastTypingMu.Lock()
	defer g.lastTypingMu.Unlock()

	if g.lastTypingSent == nil {
		g.lastTypingSent = make(map[string]int64)
	}

	if last, ok := g.lastTypingSent[channelName]; ok && now-last < typingDebounceMs {
		return false
	}

	if len(g.lastTypingSent) >= maxTypingCacheSize {
		for k, ts := range g.lastTypingSent {
			if now-ts >= typingDebounceMs {
				delete(g.lastTypingSent, k)
			}
		}

		if len(g.lastTypingSent) >= maxTypingCacheSize {
			clear(g.lastTypingSent)
		}
	}

	g.lastTypingSent[channelName] = now

	return true
}

func (g *GoogleChat) SendTyping(ctx context.Context, channelName string) {
	rc := g.cfg.Current()
	if !rc.EnableTyping || rc.DisableSendTyping || strings.HasPrefix(channelName, "&") {
		return
	}

	if !g.allowTypingSend(channelName, time.Now().UnixMilli()) {
		return
	}

	convID, topicID := g.resolveTypingTarget(ctx, channelName)
	if convID == "" {
		return
	}

	logger.Tracef("Sending +typing: %s (%s)", channelName, convID)

	err := g.gc.SendTyping(ctx, convID, topicID)
	if err != nil {
		logger.Debugf("SendTyping(%s) failed: %v", convID, g.redactErr(err))
	}
}

func (g *GoogleChat) resolveTypingTarget(ctx context.Context, target string) (string, string) {
	if pID, ok := strings.CutPrefix(target, "@@"); ok {
		rp, found := g.resolvePostID(pID)
		if found {
			topicID := rp.topicID
			if topicID == "" {
				topicID = rp.rawMsgID
			}

			return rp.convID, topicID
		}

		return "", ""
	}

	if convID := g.conversationIDByName(target); convID != "" {
		return convID, ""
	}

	if strings.HasPrefix(strings.TrimSpace(target), "#") {
		return "", ""
	}

	if u := g.GetUserByUsername(ctx, target); u != nil {
		return g.GetDMChannelID(ctx, u.User), ""
	}

	return "", ""
}

func (g *GoogleChat) chatMessagesToEvents(ctx context.Context, msgs []*googlechatclient.ChatMessage, eventKind string) []*bridge.Event {
	out := make([]*bridge.Event, 0, len(msgs))
	for _, msg := range msgs {
		if ev := g.chatMessageToEvent(ctx, msg, eventKind); ev != nil {
			out = append(out, ev)
		}
	}

	return out
}

func (g *GoogleChat) rememberMessageMeta(rawID, convID, topicID string, isDM bool) {
	if rawID == "" || convID == "" || g.msgMetaCache == nil {
		return
	}

	if topicID == "" {
		topicID = rawID
	}

	g.msgMetaCache.Add(rawID, msgMeta{
		convID:  convID,
		topicID: topicID,
		isDM:    isDM,
	})
}

func (g *GoogleChat) removeMessageMeta(rawID string) {
	if rawID == "" || g.msgMetaCache == nil {
		return
	}

	g.msgMetaCache.Remove(rawID)
}

func (g *GoogleChat) resolvePostID(postID string) (resolvedPost, bool) {
	if convID, topicID, rawMsgID, isDM, ok := parseGoogleChatMessageURL(postID); ok {
		g.rememberMessageMeta(rawMsgID, convID, topicID, isDM)

		return resolvedPost{
			convID:   convID,
			topicID:  topicID,
			rawMsgID: rawMsgID,
			isDM:     isDM,
		}, true
	}

	rawMsgID, ok := decodeGoogleChatID(postID)
	if !ok {
		return resolvedPost{}, false
	}

	if meta, found := g.msgMetaCache.Get(rawMsgID); found && meta.convID != "" {
		return resolvedPost{
			convID:   meta.convID,
			topicID:  meta.topicID,
			rawMsgID: rawMsgID,
			isDM:     meta.isDM,
		}, true
	}

	if cached := g.gc.GetCachedPost(rawMsgID); cached != nil && cached.ConversationID != "" {
		isDM := g.isDMConversation(cached.ConversationID)
		g.rememberMessageMeta(rawMsgID, cached.ConversationID, cached.TopicID, isDM)

		return resolvedPost{
			convID:   cached.ConversationID,
			topicID:  cached.TopicID,
			rawMsgID: rawMsgID,
			isDM:     isDM,
		}, true
	}

	return resolvedPost{}, false
}

func (g *GoogleChat) conversationToChannelInfo(conv *googlechatclient.Conversation) *bridge.ChannelInfo {
	isDM := conv.Type == googlechatclient.ConversationDM || conv.Type == googlechatclient.ConversationSelfNote
	isPrivate := conv.IsPrivate || conv.Type == googlechatclient.ConversationGroupDM

	name := g.ircChannelName(conv.ID)
	if isDM {
		name = conv.ID
	}

	return &bridge.ChannelInfo{
		Name:        name,
		ID:          conv.ID,
		DM:          isDM,
		Private:     isPrivate,
		DisplayName: conv.DisplayName,
		LastPostAt:  conv.LastPostAt,
	}
}

func hasUserIdentity(u *googlechatclient.User) bool {
	return u != nil && (u.DisplayName != "" || u.Email != "" || u.FirstName != "" || u.LastName != "" || u.Deleted)
}

func (g *GoogleChat) isUserResolveCoolingDown(userID string, now time.Time) bool {
	g.userResolveMissMu.Lock()
	defer g.userResolveMissMu.Unlock()

	until, ok := g.userResolveMissUntil[userID]

	return ok && now.Before(until)
}

func (g *GoogleChat) recordUserResolveMiss(userID string, now time.Time) {
	g.userResolveMissMu.Lock()
	defer g.userResolveMissMu.Unlock()

	if g.userResolveMissUntil == nil {
		g.userResolveMissUntil = make(map[string]time.Time)
	}

	if len(g.userResolveMissUntil) >= maxUserResolveMissEntries {
		for k, until := range g.userResolveMissUntil {
			if !now.Before(until) {
				delete(g.userResolveMissUntil, k)
			}
		}

		if len(g.userResolveMissUntil) >= maxUserResolveMissEntries {
			clear(g.userResolveMissUntil)
		}
	}

	g.userResolveMissUntil[userID] = now.Add(userResolveMissCooldown)
}

func (g *GoogleChat) clearUserResolveMiss(userID string) {
	g.userResolveMissMu.Lock()
	delete(g.userResolveMissUntil, userID)
	g.userResolveMissMu.Unlock()
}

func (g *GoogleChat) lookupOrResolveUser(ctx context.Context, userID string) (*googlechatclient.User, bool) {
	cached := g.gc.GetUser(userID)
	if hasUserIdentity(cached) {
		return cached, false
	}

	if g.isUserResolveCoolingDown(userID, time.Now()) {
		return cached, false
	}

	resolved, err := g.gc.ResolveUsersOnce(ctx, []string{userID})
	if u := resolved[userID]; u != nil {
		if hasUserIdentity(u) {
			g.clearUserResolveMiss(userID)
		} else if err == nil && ctx.Err() == nil {
			g.recordUserResolveMiss(userID, time.Now())
		}

		return u, err != nil
	}

	if err == nil && ctx.Err() == nil {
		g.recordUserResolveMiss(userID, time.Now())
	}

	return cached, err != nil
}

func (g *GoogleChat) applyFallbackDisplayName(u *googlechatclient.User, userID, fallbackDisplay string, resolveFailed bool) *googlechatclient.User {
	fallbackDisplay = strings.TrimSpace(fallbackDisplay)

	if u == nil {
		u = &googlechatclient.User{
			ID:          userID,
			DisplayName: fallbackDisplay,
		}

		// Only cache a fallback stub when ResolveUsers succeeded without error and
		// we actually have a display name; caching an empty identity-less stub
		// permanently pins user-<hash> nicks and pollutes GetUsers()/GetUserCount().
		if !resolveFailed && fallbackDisplay != "" {
			g.clearUserResolveMiss(userID)
			g.gc.CacheUser(u)
		}

		return u
	}

	if u.DisplayName == "" && fallbackDisplay != "" {
		u.DisplayName = fallbackDisplay

		g.clearUserResolveMiss(userID)
		g.gc.CacheUser(u)
	}

	return u
}

func (g *GoogleChat) canEmitUserUpdates() bool {
	return g.gc != nil && g.initialLoginDone.Load() && !g.loggedOut.Load() && !g.authExpired.Load()
}

func (g *GoogleChat) emitUpdatedUsers(userIDs []string) {
	if len(userIDs) == 0 || !g.canEmitUserUpdates() {
		return
	}

	for _, uid := range userIDs {
		if uid == "" {
			continue
		}

		u := g.gc.GetUser(uid)
		if u == nil || u.Deleted {
			continue
		}

		info := g.userToUserInfo(u)
		if info == nil || info.Nick == "" {
			continue
		}

		g.trySendEvent(&bridge.Event{
			Type: eventUserUpdated,
			Data: &bridge.UserUpdateEvent{
				User: info,
			},
		})
	}
}

func (g *GoogleChat) resolveUserInfo(ctx context.Context, userID, fallbackDisplay string) *bridge.UserInfo {
	if userID == "" {
		return nil
	}

	g.namesMu.RLock()
	oldNick := g.nickByID[userID]
	oldReal := g.realByID[userID]
	g.namesMu.RUnlock()

	u, resolveFailed := g.lookupOrResolveUser(ctx, userID)
	u = g.applyFallbackDisplayName(u, userID, fallbackDisplay, resolveFailed)

	// Rebuild nicks when googlechatclient learns a display name / email or
	// updates a user's display name, and notify IRC of both this user and any
	// displaced nicks (non-blocking to avoid self-deadlock on the eventChan consumer).
	fallbackNick := "user-" + shortHash(userID)
	hasIdentity := u.DisplayName != "" || u.Email != "" || u.FirstName != "" || u.LastName != ""
	realChanged := oldReal != "" && realNameForUser(u, cmp.Or(oldNick, fallbackNick)) != oldReal
	nickStale := oldNick != "" && !nickMatchesUserBase(oldNick, u)
	needsRebuild := !resolveFailed && hasIdentity && (oldNick == "" || oldNick == fallbackNick || realChanged || nickStale)

	var (
		renamedChans []string
		changedUsers []string
		rebuilt      bool
	)

	if needsRebuild {
		renamedChans, changedUsers = g.rebuildNamesWithDiff()
		rebuilt = true
	}

	info := g.userToUserInfo(u)
	g.notifyResolvedUserChanges(userID, oldNick, oldReal, fallbackNick, u.Deleted, info, rebuilt, renamedChans, changedUsers)

	return info
}

func (g *GoogleChat) notifyResolvedUserChanges(
	userID, oldNick, oldReal, fallbackNick string,
	deleted bool,
	info *bridge.UserInfo,
	rebuilt bool,
	renamedChans, changedUsers []string,
) {
	if !g.canEmitUserUpdates() {
		return
	}

	if rebuilt {
		g.tryEmitRenamedChannels(renamedChans, "")
		g.emitUpdatedUsers(changedUsers)

		if !deleted && !slices.Contains(changedUsers, userID) && info.Nick != "" && info.Nick != oldNick &&
			(oldNick != "" || info.Nick != fallbackNick) {
			g.trySendEvent(&bridge.Event{
				Type: eventUserUpdated,
				Data: &bridge.UserUpdateEvent{
					User: info,
				},
			})
		}

		return
	}

	if !deleted && info.Nick != "" && ((oldNick != "" && info.Nick != oldNick) || (oldReal != "" && info.Real != oldReal)) {
		g.trySendEvent(&bridge.Event{
			Type: eventUserUpdated,
			Data: &bridge.UserUpdateEvent{
				User: info,
			},
		})
	}
}

func (g *GoogleChat) trySendEvent(ev *bridge.Event) {
	if g.eventChan == nil || g.loggedOut.Load() {
		return
	}

	select {
	case g.eventChan <- ev:
	default:
	}
}

func (g *GoogleChat) userToUserInfo(u *googlechatclient.User) *bridge.UserInfo {
	nick := g.nickForUserID(u.ID)
	realName := realNameForUser(u, nick)

	isMe := g.isOwnUserID(u.ID)

	roles := ""
	if u.IsBot {
		roles = "bot"
	}

	return &bridge.UserInfo{
		Nick:        nick,
		User:        u.ID,
		Real:        realName,
		Host:        ircHost,
		Roles:       roles,
		DisplayName: realName,
		Ghost:       !isMe,
		Me:          isMe,
		Username:    nick,
		TeamID:      u.OrganizationID,
		FirstName:   u.FirstName,
		LastName:    u.LastName,
		MentionKeys: mentionKeysForUser(nick, realName, u, isMe),
	}
}

func mentionKeysForUser(nick, realName string, u *googlechatclient.User, isMe bool) []string {
	if !isMe {
		return nil
	}

	keys := make([]string, 0, 4)
	for _, k := range []string{nick, realName, u.Email, u.ID} {
		if k != "" && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}

	return keys
}

func (g *GoogleChat) isOwnUserID(userID string) bool {
	if userID == "" {
		return false
	}

	me := g.gc.Me()

	return me != nil && me.ID == userID
}
