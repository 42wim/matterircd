package msteams

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	lru "github.com/hashicorp/golang-lru/v2"
	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/matterbridge/msteamsclient"
	"github.com/sirupsen/logrus"
)

const (
	protocolName         = "msteams"
	ircHostWork          = "teams.microsoft.com"
	ircHostPersonal      = "teams.live.com"
	defaultPostSizeLimit = 28000
	defaultScrollback    = 60
	maxScrollback        = 1000
	msgConvCacheSize     = 2000
	lastSentSummaryLen   = 90
)

var errPostNotInChannel = errors.New("post does not belong to channel")

// CachedPost stores parent summary context matching bridge/mattermost.CachedPost.
type CachedPost struct {
	RootID     string
	ParentUser *bridge.UserInfo
	ReplyMsg   string
}

type MSTeams struct {
	mc            *msteamsclient.Client
	wsConnectedFn func() bool
	credentials   bridge.Credentials
	eventChan     chan *bridge.Event

	connected             atomic.Bool
	authExpired           atomic.Bool
	loggedOut             atomic.Bool
	initialLoginDone      atomic.Bool
	initialConnectPending atomic.Bool
	initialWsConnectSeen  atomic.Bool
	preLoginDisconnected  atomic.Bool
	hadDisconnect         atomic.Bool
	authNotified          atomic.Bool

	authErrMu      sync.Mutex
	authExpiredErr error

	done        chan struct{}
	logoutOnce  sync.Once
	startupMu   sync.Mutex
	workerMu    sync.Mutex
	reconnectMu sync.Mutex
	wg          sync.WaitGroup
	tokenSaveMu sync.Mutex

	unregisterReloadHook func()

	dmChannelCache   *lru.Cache[string, string]
	msgParentCache   *lru.Cache[string, CachedPost]
	msgLastSentCache *lru.Cache[string, string]
	msgConvCache     *lru.Cache[string, string]

	namesMu   sync.RWMutex
	chanByID  map[string]string
	idByChan  map[string]string
	nickByMRI map[string]string
	mriByNick map[string]string
	realByMRI map[string]string

	cfg *config.Config

	prefetchMu     sync.Mutex
	prefetchedMsgs map[string]prefetchedConvMsgs

	//nolint:containedctx // Tied to bridge lifecycle, matching bridge/mattermost and bridge/matrix.
	ctx    context.Context
	cancel context.CancelFunc

	lastTypingMu   sync.Mutex
	lastTypingSent map[string]int64

	convSyncMu   sync.Mutex
	convSyncLast map[string]time.Time
}

const (
	dmPeerResolveMsgLimit = 20
	prefetchedMsgsTTL     = 2 * time.Minute
	maxPrefetchedConvs    = 64
	convSyncCooldown      = 30 * time.Second
	convSyncTimeout       = 15 * time.Second
	memberResolveTimeout  = 5 * time.Second
	maxConvSyncEntries    = 256
)

type prefetchedConvMsgs struct {
	msgs      []*msteamsclient.ChatMessage
	complete  bool
	fetchedAt time.Time
}

var (
	logger     *logrus.Entry
	loggerOnce sync.Once
)

// New logs in to Microsoft Teams and returns a bridge.Bridger plus the
// underlying msteamsclient.Client, matching bridge/mattermost.New's conventions.
//
//nolint:funlen
func New(
	ctx context.Context,
	cfg *config.Config,
	cred bridge.Credentials,
	eventChan chan *bridge.Event,
	onWsConnect func(),
	onWsDisconnect func(error),
	onAuthPrompt func(msteamsclient.AuthPrompt),
) (bridge.Bridger, *msteamsclient.Client, error) {
	rc := cfg.Current()

	loggerOnce.Do(func() {
		l := logrus.New()
		l.SetFormatter(&prefixed.TextFormatter{
			PrefixPadding: 13,
			DisableColors: false,
			FullTimestamp: true,
		})
		logger = l.WithFields(logrus.Fields{"prefix": "bridge/msteams"})
	})

	ourlog := logger.Logger
	applyBridgeLogLevel(ourlog, rc)

	bridgeCtx, bridgeCancel := context.WithCancel(ctx)

	m := &MSTeams{
		credentials: cred,
		eventChan:   eventChan,
		cfg:         cfg,
		done:        make(chan struct{}),
		ctx:         bridgeCtx,
		cancel:      bridgeCancel,
		chanByID:    make(map[string]string),
		idByChan:    make(map[string]string),
		nickByMRI:   make(map[string]string),
		mriByNick:   make(map[string]string),
		realByMRI:   make(map[string]string),
	}

	m.dmChannelCache, _ = lru.New[string, string](128)
	m.msgParentCache, _ = lru.New[string, CachedPost](256)
	m.msgLastSentCache, _ = lru.New[string, string](128)
	m.msgConvCache, _ = lru.New[string, string](msgConvCacheSize)

	mc := m.buildClient(rc, cred, onWsConnect, onWsDisconnect, onAuthPrompt)
	m.mc = mc

	applyRuntimeConfig := func(next *config.RuntimeConfig) {
		m.applyRuntimeConfig(ourlog, next)
	}

	applyRuntimeConfig(rc)
	m.unregisterReloadHook = cfg.RegisterReloadHook(applyRuntimeConfig)

	err := mc.Login(bridgeCtx)
	if err != nil {
		m.abortStartup(bridgeCancel)

		if errors.Is(err, msteamsclient.ErrAuthExpired) {
			return nil, nil, bridge.WrapAuthExpired(err)
		}

		return nil, nil, err
	}

	return m.finalizeStartup(ctx, bridgeCtx, bridgeCancel, mc, onWsConnect, onWsDisconnect)
}

func (m *MSTeams) finalizeStartup(
	ctx, bridgeCtx context.Context,
	bridgeCancel context.CancelFunc,
	mc *msteamsclient.Client,
	onWsConnect func(),
	onWsDisconnect func(error),
) (bridge.Bridger, *msteamsclient.Client, error) {
	m.resolveConversationMembers(bridgeCtx)
	m.rebuildNames()

	if m.authExpired.Load() {
		m.abortStartup(bridgeCancel)
		m.logoutClientSync(ctx, mc)
		m.awaitTokenSaves()

		return nil, nil, m.storedAuthExpiredErr()
	}

	if bridgeCtx.Err() != nil {
		m.abortStartup(bridgeCancel)
		m.logoutClientSync(ctx, mc)
		m.awaitTokenSaves()

		return nil, nil, bridgeCtx.Err()
	}

	m.startupMu.Lock()
	if m.authExpired.Load() {
		m.startupMu.Unlock()
		m.abortStartup(bridgeCancel)
		m.logoutClientSync(ctx, mc)
		m.awaitTokenSaves()

		return nil, nil, m.storedAuthExpiredErr()
	}

	m.connected.Store(mc.Connected() && !m.preLoginDisconnected.Load())
	m.initialLoginDone.Store(true)

	runInitialConnect := !m.authExpired.Load() && !m.loggedOut.Load() && m.ctx.Err() == nil &&
		!m.preLoginDisconnected.Load() && m.initialConnectPending.Swap(false) && onWsConnect != nil
	if runInitialConnect {
		m.initialWsConnectSeen.Store(true)
	}
	m.startupMu.Unlock()

	// Re-check after publishing initialLoginDone in case authExpired fired in
	// the narrow window right before initialLoginDone became true.
	if m.authExpired.Load() {
		m.connected.Store(false)
		m.notifyAuthExpired(onWsDisconnect, m.storedAuthExpiredErr())
	}

	m.goTracked(m.handleMSTeams)

	if runInitialConnect {
		go onWsConnect()
	}

	return m, mc, nil
}

func (m *MSTeams) awaitTokenSaves() {
	m.tokenSaveMu.Lock()
	m.tokenSaveMu.Unlock() //nolint:staticcheck // Deliberate barrier awaiting any active OnTokenUpdate write.
}

func (m *MSTeams) abortStartup(cancel context.CancelFunc) {
	m.workerMu.Lock()
	m.loggedOut.Store(true)
	m.workerMu.Unlock()

	m.connected.Store(false)

	if m.unregisterReloadHook != nil {
		m.unregisterReloadHook()
	}

	if m.done != nil {
		select {
		case <-m.done:
		default:
			close(m.done)
		}
	}

	if cancel != nil {
		cancel()
	}

	m.wg.Wait()
}

func (m *MSTeams) logoutClientSync(ctx context.Context, mc *msteamsclient.Client) {
	if mc == nil {
		return
	}

	logoutCtx, cancel := logoutContext(ctx, mc.Timeout)
	defer cancel()

	_ = mc.Logout(logoutCtx)
}

func (m *MSTeams) enterWorker() bool {
	m.workerMu.Lock()
	if m.loggedOut.Load() || m.ctx.Err() != nil {
		m.workerMu.Unlock()

		return false
	}

	m.wg.Add(1)
	m.workerMu.Unlock()

	return true
}

func (m *MSTeams) goTracked(fn func()) bool {
	if !m.enterWorker() {
		return false
	}

	go func() {
		defer m.wg.Done()

		fn()
	}()

	return true
}

func (m *MSTeams) recordAuthExpired(err error) error {
	if err == nil {
		err = msteamsclient.ErrAuthExpired
	}

	wrapped := bridge.WrapAuthExpired(err)

	m.authErrMu.Lock()
	if m.authExpiredErr == nil {
		m.authExpiredErr = wrapped
	}

	stored := m.authExpiredErr
	m.authErrMu.Unlock()

	m.authExpired.Store(true)
	m.connected.Store(false)

	return stored
}

func (m *MSTeams) storedAuthExpiredErr() error {
	m.authErrMu.Lock()
	err := m.authExpiredErr
	m.authErrMu.Unlock()

	if err != nil {
		return err
	}

	return bridge.WrapAuthExpired(msteamsclient.ErrAuthExpired)
}

func (m *MSTeams) notifyAuthExpired(onWsDisconnect func(error), err error) {
	if m.loggedOut.Load() || !m.authNotified.CompareAndSwap(false, true) {
		return
	}

	if onWsDisconnect != nil {
		onWsDisconnect(err)
	}
}

func (m *MSTeams) handleWsConnect(onWsConnect func()) {
	if !m.prepareWsConnect() {
		return
	}

	if onWsConnect != nil && m.isSessionActive() && m.isClientWsConnected() {
		onWsConnect()
	}
}

func (m *MSTeams) isClientWsConnected() bool {
	if m.wsConnectedFn != nil {
		return m.wsConnectedFn()
	}

	return m.mc == nil || m.mc.WsConnected()
}

func (m *MSTeams) prepareWsConnect() bool {
	if !m.enterWorker() {
		return false
	}
	defer m.wg.Done()

	if !m.isSessionActive() {
		return false
	}

	m.startupMu.Lock()
	if !m.isSessionActive() || !m.isClientWsConnected() {
		m.startupMu.Unlock()

		return false
	}

	if !m.initialLoginDone.Load() {
		m.preLoginDisconnected.Store(false)
		m.initialConnectPending.Store(true)
		m.startupMu.Unlock()

		return false
	}
	m.startupMu.Unlock()

	m.reconnectMu.Lock()
	defer m.reconnectMu.Unlock()

	if !m.isSessionActive() {
		return false
	}

	m.startupMu.Lock()
	if !m.isSessionActive() || !m.isClientWsConnected() {
		m.startupMu.Unlock()

		return false
	}

	m.preLoginDisconnected.Store(false)
	m.connected.Store(true)
	skipInitial := m.initialWsConnectSeen.CompareAndSwap(false, true) && !m.hadDisconnect.Load()
	m.startupMu.Unlock()

	// Skip redundant startup member/name fan-out on the first Trouter connect right after New().
	if skipInitial {
		return m.isSessionActive() && m.isClientWsConnected()
	}

	m.resolveConversationMembers(m.ctx)

	diff := m.rebuildNamesWithDiff()
	m.emitDeletedChannels(diff.removed, "")
	m.emitRenamedChannels(diff.renamed, "")
	m.emitUpdatedUsers(diff.changedUsers)

	return m.isSessionActive() && m.isClientWsConnected()
}

func (m *MSTeams) handleWsDisconnect(err error, onWsDisconnect func(error)) {
	isAuth, shouldNotify, wrapped := m.prepareWsDisconnect(err)
	if !shouldNotify {
		return
	}

	if isAuth {
		m.notifyAuthExpired(onWsDisconnect, wrapped)

		return
	}

	if onWsDisconnect != nil {
		onWsDisconnect(wrapped)
	}
}

func (m *MSTeams) prepareWsDisconnect(err error) (bool, bool, error) {
	if !m.enterWorker() {
		return false, false, nil
	}
	defer m.wg.Done()

	isAuth := errors.Is(err, msteamsclient.ErrAuthExpired)

	var wrapped error

	m.startupMu.Lock()
	m.initialConnectPending.Store(false)
	m.hadDisconnect.Store(true)

	if isAuth {
		wrapped = m.recordAuthExpired(err)
	} else {
		m.connected.Store(false)
	}

	loginDone := m.initialLoginDone.Load()
	if !loginDone {
		m.preLoginDisconnected.Store(true)
	}
	m.startupMu.Unlock()

	if isAuth {
		return true, loginDone, wrapped
	}

	if !loginDone || m.authExpired.Load() {
		return false, false, nil
	}

	if errors.Is(err, msteamsclient.ErrRoutineReconnect) {
		err = bridge.WrapRoutineReconnect(err)
	}

	return false, true, err
}

func (m *MSTeams) applyRuntimeConfig(ourlog *logrus.Logger, rc *config.RuntimeConfig) {
	if rc == nil {
		return
	}

	if ourlog != nil {
		applyBridgeLogLevel(ourlog, rc)
	}

	if m.mc == nil {
		return
	}

	bridge.ApplyClientLogLevels(logger, "msteamsclient", m.mc, rc, &rc.MSTeams.SharedConfig)
	m.mc.SetForceSyncOnReconnect(rc.MSTeams.ForceSyncOnReconnect)
	m.mc.SetCacheClearCutoff(rc.MSTeams.HeavySyncThreshold)
	m.mc.SetPollFallback(rc.MSTeams.PollFallback)
}

func (m *MSTeams) buildClient(
	rc *config.RuntimeConfig,
	cred bridge.Credentials,
	onWsConnect func(),
	onWsDisconnect func(error),
	onAuthPrompt func(msteamsclient.AuthPrompt),
) *msteamsclient.Client {
	clientCred := buildClientCredentials(rc, cred)

	mc := msteamsclient.New(clientCred)
	mc.UserAgent = config.UserAgent
	mc.Timeout = rc.ClientTimeout
	mc.ForceSyncOnReconnect = rc.MSTeams.ForceSyncOnReconnect
	mc.CacheClearCutoff = rc.MSTeams.HeavySyncThreshold
	mc.PollFallback = rc.MSTeams.PollFallback
	mc.OnAuthPrompt = onAuthPrompt
	mc.FormatFontColor = m.formatFontColor
	mc.OnWsConnect = func() {
		m.handleWsConnect(onWsConnect)
	}
	mc.OnWsDisconnect = func(err error) {
		m.handleWsDisconnect(err, onWsDisconnect)
	}

	tokenFile := rc.MSTeams.TokenSaveFile
	if tokenFile != "" {
		mc.OnTokenUpdate = func(state msteamsclient.TokenState) {
			m.tokenSaveMu.Lock()
			if m.loggedOut.Load() {
				m.tokenSaveMu.Unlock()

				return
			}

			saveErr := saveTokenState(tokenFile, state)
			m.tokenSaveMu.Unlock()

			if saveErr != nil {
				logger.Warnf("Failed to persist Teams token state to %s: %v", tokenFile, saveErr)
			}
		}
	}

	return mc
}

func (m *MSTeams) formatFontColor(rgbHex string) (string, string) {
	fc := m.cfg.Current().MSTeams.Formatter
	if !fc.EnableFontColors {
		return "", ""
	}

	return utils.FormatIRCFontColor(rgbHex, fc.EnableIRCHexColors)
}

func buildClientCredentials(rc *config.RuntimeConfig, cred bridge.Credentials) msteamsclient.Credentials {
	clientCred := msteamsclient.Credentials{
		AccountType:   parseAccountType(rc.MSTeams.AccountType),
		TenantID:      rc.MSTeams.TenantID,
		ClientID:      rc.MSTeams.ClientID,
		SkipTLSVerify: rc.MSTeams.SkipTLSVerify,
	}

	if rc.MSTeams.TokenSaveFile != "" {
		saved, err := loadTokenState(rc.MSTeams.TokenSaveFile)
		if err == nil && saved != nil {
			clientCred.TokenState = saved
		} else if err != nil && !os.IsNotExist(err) {
			logger.Warnf("Failed to load Teams token state from %s: %v", rc.MSTeams.TokenSaveFile, err)
		}
	}

	// Credentials.Server may carry an account type ("work"/"personal") or tenant override,
	// or a regional chatService URL when logging in with a browser skypetoken.
	if server := strings.TrimSpace(cred.Server); server != "" {
		switch strings.ToLower(server) {
		case "work", "personal", "auto":
			clientCred.AccountType = parseAccountType(server)
		default:
			if strings.HasPrefix(server, "https://") || strings.HasPrefix(server, "http://") {
				clientCred.ChatServiceURL = server
			} else {
				clientCred.TenantID = server
				clientCred.AccountType = msteamsclient.AccountWork
			}
		}
	}

	clearMismatchedTokenState(&clientCred)

	// Credentials.Login selects the explicit token mode ("refresh" or "token") when set.
	switch strings.ToLower(strings.TrimSpace(cred.Login)) {
	case "refresh":
		clientCred.RefreshToken = strings.TrimSpace(cred.Token)
		clientCred.TokenState = nil
	case "token":
		clientCred.SkypeToken = strings.TrimSpace(cred.Token)
		clientCred.TokenState = nil
	default:
		if tok := strings.TrimSpace(cred.Token); tok != "" {
			if strings.HasPrefix(tok, "skypetoken=") || strings.HasPrefix(tok, "eyJ") {
				clientCred.SkypeToken = tok
			} else {
				clientCred.RefreshToken = tok
			}

			clientCred.TokenState = nil
		}
	}

	return clientCred
}

func clearMismatchedTokenState(clientCred *msteamsclient.Credentials) {
	if clientCred.TokenState == nil {
		return
	}

	accountMismatch := clientCred.AccountType != "" &&
		clientCred.AccountType != msteamsclient.AccountAuto &&
		clientCred.TokenState.AccountType != "" &&
		clientCred.TokenState.AccountType != clientCred.AccountType
	tenantMismatch := clientCred.TenantID != "" &&
		clientCred.TokenState.TenantID != "" &&
		!strings.EqualFold(clientCred.TokenState.TenantID, clientCred.TenantID)

	if accountMismatch || tenantMismatch {
		clientCred.TokenState = nil
	}
}

func parseAccountType(raw string) msteamsclient.AccountType {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "work":
		return msteamsclient.AccountWork
	case "personal":
		return msteamsclient.AccountPersonal
	default:
		return msteamsclient.AccountAuto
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

func (m *MSTeams) redactLogs() bool {
	return m != nil && m.cfg.RedactMessageLogsEnabled()
}

func (m *MSTeams) redactErr(err error) error {
	return config.RedactLogError(m.redactLogs(), err)
}

func loadTokenState(path string) (*msteamsclient.TokenState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var state msteamsclient.TokenState

	err = json.Unmarshal(data, &state)
	if err != nil {
		return nil, err
	}

	return &state, nil
}

func saveTokenState(path string, state msteamsclient.TokenState) error {
	dir := filepath.Dir(path)

	err := os.MkdirAll(dir, 0o700)
	if err != nil {
		return err
	}

	//nolint:gosec // G117: persisting rotated OAuth tokens to 0600 TokenSaveFile is intentional.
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

func (m *MSTeams) Protocol() string {
	return protocolName
}

func (m *MSTeams) Config() any {
	return &m.cfg.Current().MSTeams
}

func (m *MSTeams) BridgeConfig() *config.BridgeConfig {
	return &m.cfg.Current().MSTeams.Bridge
}

func (m *MSTeams) SharedConfig() *config.SharedConfig {
	return &m.cfg.Current().MSTeams.SharedConfig
}

func (m *MSTeams) FormatterConfig() *config.FormatterConfig {
	return &m.cfg.Current().MSTeams.Formatter
}

func (m *MSTeams) isSessionActive() bool {
	return m.ctx.Err() == nil && !m.authExpired.Load() && !m.loggedOut.Load()
}

func (m *MSTeams) Connected() bool {
	return m.connected.Load() && !m.authExpired.Load() && !m.loggedOut.Load() && m.mc != nil && m.mc.Connected()
}

func (m *MSTeams) GetPostSizeLimit() int {
	return defaultPostSizeLimit
}

func (m *MSTeams) Logout(ctx context.Context) error {
	m.logoutOnce.Do(func() {
		m.workerMu.Lock()
		m.loggedOut.Store(true)
		m.workerMu.Unlock()

		m.connected.Store(false)

		if m.unregisterReloadHook != nil {
			m.unregisterReloadHook()
		}

		m.sendLogoutEvent(ctx)

		if m.done != nil {
			select {
			case <-m.done:
			default:
				close(m.done)
			}
		}

		if m.cancel != nil {
			m.cancel()
		}

		m.wg.Wait()
		m.logoutClientSync(ctx, m.mc)
		m.awaitTokenSaves()
		m.purgeCaches()
	})

	return nil
}

func (m *MSTeams) purgeCaches() {
	if m.dmChannelCache != nil {
		m.dmChannelCache.Purge()
	}

	if m.msgParentCache != nil {
		m.msgParentCache.Purge()
	}

	if m.msgLastSentCache != nil {
		m.msgLastSentCache.Purge()
	}

	if m.msgConvCache != nil {
		m.msgConvCache.Purge()
	}

	m.namesMu.Lock()
	clear(m.chanByID)
	clear(m.idByChan)
	clear(m.nickByMRI)
	clear(m.mriByNick)
	clear(m.realByMRI)
	m.namesMu.Unlock()

	m.prefetchMu.Lock()
	m.prefetchedMsgs = nil
	m.prefetchMu.Unlock()

	m.lastTypingMu.Lock()
	m.lastTypingSent = nil
	m.lastTypingMu.Unlock()

	m.convSyncMu.Lock()
	m.convSyncLast = nil
	m.convSyncMu.Unlock()
}

func logoutContext(ctx context.Context, timeoutSeconds int) (context.Context, context.CancelFunc) {
	timeout := time.Duration(timeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

func (m *MSTeams) sendLogoutEvent(ctx context.Context) {
	if m.eventChan == nil {
		return
	}

	timer := time.NewTimer(time.Second)
	defer timer.Stop()

	select {
	case m.eventChan <- &bridge.Event{Type: "logout", Data: &bridge.LogoutEvent{}}:
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (m *MSTeams) Ping(ctx context.Context, proto ...string) error {
	if m.mc == nil {
		return errors.New("client not initialized")
	}

	protocol := "ws"
	if len(proto) > 0 && proto[0] != "" {
		protocol = strings.ToLower(proto[0])
	}

	switch protocol {
	case "http", "rest":
		return m.mc.HttpPing(ctx)
	default:
		return m.mc.WsPing(ctx)
	}
}

func (m *MSTeams) NormalizePostID(msgID string) string {
	if _, _, ok := decodeTeamsID(msgID); ok {
		return strings.ToLower(strings.TrimSpace(msgID))
	}

	if convID, rawMsgID, ok := parseTeamsMessageURL(msgID); ok {
		encoded := encodeTeamsID(convID, rawMsgID)
		m.rememberMessageConv(encoded, convID)

		return encoded
	}

	return ""
}

// PostURL implements the optional postURLFormatter interface used by /msg msteams details.
func (m *MSTeams) PostURL(_ context.Context, postID string, _ []*bridge.Event) string {
	convID, rawMsgID, ok := m.resolvePostID(postID)
	if !ok {
		return ""
	}

	return teamsMessageURL(m.mc.TokenState().AccountType, convID, rawMsgID)
}

// ChannelUserPrefix implements bridge.ChannelRolePrefixer for Teams channel/chat owners and admins.
func (m *MSTeams) ChannelUserPrefix(channelID, userID string) string {
	if m.mc.IsChannelAdmin(channelID, userID) {
		return "@"
	}

	return ""
}

func (m *MSTeams) UpdateChannels(ctx context.Context) error {
	err := m.mc.UpdateChannels(ctx)
	if err != nil {
		return err
	}

	m.resolveConversationMembers(ctx)

	diff := m.rebuildNamesWithDiff()
	if m.initialLoginDone.Load() {
		m.emitDeletedChannels(diff.removed, "")
		m.emitRenamedChannels(diff.renamed, "")
		m.emitUpdatedUsers(diff.changedUsers)
	} else {
		for _, id := range diff.removed {
			m.pruneRemovedConversationState(id)
		}
	}

	return nil
}

func (m *MSTeams) pruneRemovedConversationState(convID string) {
	if convID == "" {
		return
	}

	m.prefetchMu.Lock()
	delete(m.prefetchedMsgs, convID)
	m.prefetchMu.Unlock()

	m.convSyncMu.Lock()
	delete(m.convSyncLast, convID)
	m.convSyncMu.Unlock()

	if m.dmChannelCache != nil {
		for _, key := range m.dmChannelCache.Keys() {
			if val, ok := m.dmChannelCache.Peek(key); ok && val == convID {
				m.dmChannelCache.Remove(key)
			}
		}
	}
}

func (m *MSTeams) emitDeletedChannels(removed []string, excludeConvID string) {
	for _, id := range removed {
		m.pruneRemovedConversationState(id)

		if id == "" || id == excludeConvID || m.isDMConversation(id) {
			continue
		}

		m.trySendEvent(&bridge.Event{
			Type: "channel_delete",
			Data: &bridge.ChannelDeleteEvent{
				ChannelID: id,
			},
		})
	}
}

func (m *MSTeams) emitRenamedChannels(renamed []string, excludeConvID string) {
	if m.mc == nil {
		return
	}

	for _, id := range renamed {
		if id == "" || id == excludeConvID || m.isDMConversation(id) {
			continue
		}

		conv := m.mc.GetChannel(id)
		if conv == nil {
			continue
		}

		m.trySendEvent(&bridge.Event{
			Type: "channel_update",
			Data: &bridge.ChannelUpdateEvent{
				ChannelID:   conv.ID,
				Name:        m.ircChannelName(conv.ID),
				DisplayName: conv.DisplayName,
			},
		})
	}
}

func (m *MSTeams) resolveConversationMembers(ctx context.Context) {
	seen := make(map[string]struct{})
	mris := make([]string, 0)

	for _, conv := range m.mc.GetChannels() {
		members := conv.Members
		if len(members) == 0 && conv.Topic == "" && conv.DisplayName == "" &&
			(conv.Type == msteamsclient.ConversationGroup || conv.Type == msteamsclient.ConversationMeeting) {
			fetched, err := m.mc.GetChannelMembers(ctx, conv.ID)
			if err == nil {
				members = fetched
			}
		}

		for _, mri := range members {
			if mri == "" {
				continue
			}

			if _, dup := seen[mri]; !dup {
				seen[mri] = struct{}{}
				mris = append(mris, mri)
			}
		}
	}

	if len(mris) > 0 {
		_, _ = m.mc.ResolveUsers(ctx, mris)
	}

	// Re-read channels after GetChannelMembers, which may have reclassified
	// unnamed 2-member threads from ConversationGroup to ConversationDM.
	m.resolveUnnamedDMPeers(ctx, m.mc.GetChannels())
}

// resolveUnnamedDMPeers falls back to recent messages in DMs whose peer still
// lacks a DisplayName (e.g. federated/external users on Personal accounts
// where fetchShortProfile is unavailable and the latest message was sent by us).
func (m *MSTeams) resolveUnnamedDMPeers(ctx context.Context, convs []*msteamsclient.Conversation) {
	me := m.mc.Me()

	myMRI := ""
	if me != nil {
		myMRI = me.MRI
	}

	for _, conv := range convs {
		if conv.Type != msteamsclient.ConversationDM || conv.LastPostAt == 0 {
			continue
		}

		members := conv.Members
		if len(members) == 0 {
			fetched, err := m.mc.GetChannelMembers(ctx, conv.ID)
			if err != nil {
				continue
			}

			members = fetched
		}

		if !m.hasUnnamedPeer(members, myMRI) {
			continue
		}

		msgs, complete, err := m.mc.GetMessagesWithStatus(ctx, conv.ID, dmPeerResolveMsgLimit)
		if err == nil {
			m.storePrefetchedMessages(conv.ID, msgs, complete)
		}
	}
}

func (m *MSTeams) storePrefetchedMessages(convID string, msgs []*msteamsclient.ChatMessage, complete bool) {
	now := time.Now()

	m.prefetchMu.Lock()
	defer m.prefetchMu.Unlock()

	if m.prefetchedMsgs == nil {
		m.prefetchedMsgs = make(map[string]prefetchedConvMsgs)
	}

	if _, exists := m.prefetchedMsgs[convID]; !exists && len(m.prefetchedMsgs) >= maxPrefetchedConvs {
		for id, entry := range m.prefetchedMsgs {
			if now.Sub(entry.fetchedAt) > prefetchedMsgsTTL {
				delete(m.prefetchedMsgs, id)
			}
		}

		if len(m.prefetchedMsgs) >= maxPrefetchedConvs {
			return
		}
	}

	m.prefetchedMsgs[convID] = prefetchedConvMsgs{
		msgs:      msgs,
		complete:  complete,
		fetchedAt: now,
	}
}

func (m *MSTeams) takePrefetchedMessages(convID string) (prefetchedConvMsgs, bool) {
	m.prefetchMu.Lock()
	entry, ok := m.prefetchedMsgs[convID]

	if ok {
		delete(m.prefetchedMsgs, convID)
	}

	m.prefetchMu.Unlock()

	if !ok || time.Since(entry.fetchedAt) > prefetchedMsgsTTL {
		return prefetchedConvMsgs{}, false
	}

	return entry, true
}

func (m *MSTeams) hasUnnamedPeer(members []string, myMRI string) bool {
	for _, mri := range members {
		if mri == "" || mri == myMRI {
			continue
		}

		if u := m.mc.GetUser(mri); u == nil || u.DisplayName == "" {
			return true
		}
	}

	return false
}

func (m *MSTeams) Invite(ctx context.Context, channelID, username string) error {
	u := m.GetUserByUsername(ctx, username)
	if u == nil {
		return fmt.Errorf("user %s not found", username)
	}

	return m.mc.AddChannelMember(ctx, channelID, u.User)
}

func (m *MSTeams) Join(ctx context.Context, channelName string) (string, string, error) {
	convID := m.conversationIDByName(channelName)
	if convID == "" || m.isDMConversation(convID) {
		return "", "", fmt.Errorf("channel %s not found", channelName)
	}

	return convID, m.Topic(ctx, convID), nil
}

func (m *MSTeams) List(_ context.Context) (map[string]string, error) {
	convs := m.mc.GetChannels()
	out := make(map[string]string, len(convs))

	for _, conv := range convs {
		if conv.Type == msteamsclient.ConversationDM || conv.Type == msteamsclient.ConversationSelfNote {
			continue
		}

		name := "#" + m.ircChannelName(conv.ID)
		out[name] = conv.Topic
	}

	return out, nil
}

func (m *MSTeams) Part(ctx context.Context, channel string) error {
	convID := m.conversationIDByName(channel)
	if convID == "" {
		trimmed := strings.TrimSpace(channel)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			return fmt.Errorf("channel %s not found", channel)
		}

		convID = trimmed
	}

	if m.isDMConversation(convID) {
		return fmt.Errorf("channel %s not found", channel)
	}

	if m.cfg.MSTeams().Bridge.PartFake {
		return nil
	}

	err := m.mc.LeaveChannel(ctx, convID)
	if err != nil {
		return err
	}

	m.pruneRemovedConversationState(convID)

	diff := m.rebuildNamesWithDiff()
	if m.initialLoginDone.Load() {
		m.emitRenamedChannels(diff.renamed, convID)
		m.emitUpdatedUsers(diff.changedUsers)
	}

	return nil
}

func (m *MSTeams) SetTopic(ctx context.Context, channelID, text string) error {
	return m.mc.SetChannelTopic(ctx, channelID, text)
}

func (m *MSTeams) Topic(_ context.Context, channelID string) string {
	if conv := m.mc.GetChannel(channelID); conv != nil {
		return conv.Topic
	}

	return ""
}

func (m *MSTeams) Kick(ctx context.Context, channelID, username string) error {
	u := m.GetUserByUsername(ctx, username)
	if u == nil {
		return fmt.Errorf("user %s not found", username)
	}

	return m.mc.RemoveChannelMember(ctx, channelID, u.User)
}

func (m *MSTeams) Nick(_ context.Context, _ string) error {
	return errors.New("changing nick is not supported by Microsoft Teams")
}

func (m *MSTeams) MsgUser(ctx context.Context, userID, text string) (string, error) {
	convID, err := m.mc.GetOrCreateDM(ctx, userID)
	if err != nil {
		return "", err
	}

	m.dmChannelCache.Add(userID, convID)

	return m.MsgChannel(ctx, convID, text)
}

func (m *MSTeams) MsgUserThread(ctx context.Context, userID, parentID, text string) (string, error) {
	convID, err := m.mc.GetOrCreateDM(ctx, userID)
	if err != nil {
		return "", err
	}

	m.dmChannelCache.Add(userID, convID)

	return m.MsgChannelThread(ctx, convID, parentID, text)
}

func (m *MSTeams) MsgChannel(ctx context.Context, channelID, text string) (string, error) {
	sendText := msteamsActionText(text)

	msg, err := m.mc.SendMessage(ctx, channelID, sendText)
	if err != nil {
		return "", err
	}

	encoded := encodeTeamsID(channelID, msg.ID)
	m.recordSentPost(encoded, channelID, "", sendText)

	return encoded, nil
}

func (m *MSTeams) resolveRootMessageID(ctx context.Context, convID, rawID string) string {
	if convID == "" || rawID == "" {
		return rawID
	}

	rootMsg, err := m.mc.GetMessage(ctx, convID, rawID)
	if err == nil && rootMsg != nil && rootMsg.RootMessageID != "" {
		return rootMsg.RootMessageID
	}

	return rawID
}

func (m *MSTeams) MsgChannelThread(ctx context.Context, channelID, parentID, text string) (string, error) {
	_, rawParentID, err := m.resolveChannelPostID(channelID, parentID)
	if err != nil {
		if errors.Is(err, errPostNotInChannel) {
			return "", err
		}

		rawParentID = parentID
	}

	rawParentID = m.resolveRootMessageID(ctx, channelID, rawParentID)

	sendText := msteamsActionText(text)

	msg, err := m.mc.SendMessageThread(ctx, channelID, rawParentID, sendText)
	if err != nil {
		return "", err
	}

	encoded := encodeTeamsID(channelID, msg.ID)

	encodedParent := ""
	if rawParentID != "" && rawParentID != msg.ID {
		encodedParent = encodeTeamsID(channelID, rawParentID)
	}

	m.recordSentPost(encoded, channelID, encodedParent, sendText)

	return encoded, nil
}

func (m *MSTeams) MsgUserQuote(ctx context.Context, userID, threadID, quotedPostID string, threaded bool, text string) (string, string, error) {
	convID, err := m.mc.GetOrCreateDM(ctx, userID)
	if err != nil {
		return "", "", err
	}

	m.dmChannelCache.Add(userID, convID)

	return m.MsgChannelQuote(ctx, convID, threadID, quotedPostID, threaded, text)
}

func (m *MSTeams) resolveChannelPostID(channelID, postID string) (string, string, error) {
	if convID, rawMsgID, ok := m.resolvePostID(postID); ok {
		if channelID != "" && convID != channelID {
			return "", "", fmt.Errorf("%w: %s not in %s", errPostNotInChannel, postID, channelID)
		}

		return convID, rawMsgID, nil
	}

	if channelID != "" {
		if decodedID, fp, ok := decodeTeamsID(postID); ok {
			if fp != convFingerprint(channelID) {
				return "", "", fmt.Errorf("%w: %s not in %s", errPostNotInChannel, postID, channelID)
			}

			return channelID, decodedID, nil
		}
	}

	return "", "", errors.New("unknown post " + postID)
}

func (m *MSTeams) resolveQuoteRootID(ctx context.Context, channelID, threadID, quotedPostID, rawQuotedID string, threaded bool) (string, error) {
	if !threaded || !msteamsclient.IsTeamsChannel(channelID) {
		return "", nil
	}

	rawRootID := rawQuotedID

	if threadID != "" && threadID != quotedPostID {
		_, decodedThreadID, err := m.resolveChannelPostID(channelID, threadID)
		if err != nil {
			if errors.Is(err, errPostNotInChannel) {
				return "", err
			}
		} else {
			rawRootID = decodedThreadID
		}
	}

	rootMsg, err := m.mc.GetMessage(ctx, channelID, rawRootID)
	if err == nil && rootMsg != nil && rootMsg.RootMessageID != "" {
		return rootMsg.RootMessageID, nil
	}

	return rawRootID, nil
}

func (m *MSTeams) MsgChannelQuote(ctx context.Context, channelID, threadID, quotedPostID string, threaded bool, text string) (string, string, error) {
	_, rawQuotedID, err := m.resolveChannelPostID(channelID, quotedPostID)
	if err != nil {
		return "", "", err
	}

	rawRootID, err := m.resolveQuoteRootID(ctx, channelID, threadID, quotedPostID, rawQuotedID, threaded)
	if err != nil {
		return "", "", err
	}

	sendText := msteamsActionText(text)

	msg, err := m.mc.SendQuotedMessage(ctx, channelID, rawRootID, rawQuotedID, sendText)
	if err != nil {
		return "", "", err
	}

	encoded := encodeTeamsID(channelID, msg.ID)

	encodedRoot := ""
	if rawRootID != "" {
		encodedRoot = encodeTeamsID(channelID, rawRootID)
	}

	cacheParentID := encodedRoot
	if cacheParentID == "" && rawQuotedID != "" && rawQuotedID != msg.ID {
		cacheParentID = encodeTeamsID(channelID, rawQuotedID)
	}

	m.recordSentPost(encoded, channelID, cacheParentID, sendText)

	return encoded, encodedRoot, nil
}

func msteamsActionText(text string) string {
	if after, ok := strings.CutPrefix(text, "\x01ACTION "); ok {
		return "*" + strings.TrimSuffix(after, "\x01") + "*"
	}

	return text
}

func (m *MSTeams) recordSentPost(encodedID, channelID, parentID, text string) {
	if encodedID == "" {
		return
	}

	m.rememberMessageConv(encodedID, channelID)

	if parentID != "" {
		m.rememberMessageConv(parentID, channelID)
	}

	if m.msgLastSentCache != nil {
		m.msgLastSentCache.Add(encodedID, m.formatSummary(text, lastSentSummaryLen))
	}

	m.cachePostContext(encodedID, parentID, m.GetMe(), text, m.cfg.MSTeams().ShortenRepliesTo)
}

func (m *MSTeams) removeLastSent(encodedID string) {
	if encodedID == "" || m.msgLastSentCache == nil {
		return
	}

	m.msgLastSentCache.Remove(encodedID)
}

func (m *MSTeams) updateLastSentIfPresent(encodedID, text string) {
	if encodedID == "" || text == "" || m.msgLastSentCache == nil {
		return
	}

	if m.msgLastSentCache.Contains(encodedID) {
		m.msgLastSentCache.Add(encodedID, m.formatSummary(text, lastSentSummaryLen))
	}
}

func (m *MSTeams) GetLastSentMsgs() []string {
	if m.msgLastSentCache == nil {
		return []string{}
	}

	keys := m.msgLastSentCache.Keys()
	data := make([]string, 0, len(keys))

	for _, k := range keys {
		if msg, ok := m.msgLastSentCache.Get(k); ok {
			data = append(data, "[@@"+k+"] "+msg)
		}
	}

	return data
}

func (m *MSTeams) ModifyPost(ctx context.Context, msgID, text string) error {
	convID, rawMsgID, ok := m.resolvePostID(msgID)
	if !ok {
		return fmt.Errorf("message %s not found", msgID)
	}

	encodedID := encodeTeamsID(convID, rawMsgID)

	if text == "" {
		err := m.mc.DeleteMessage(ctx, convID, rawMsgID)
		if err != nil {
			return err
		}

		m.removeLastSent(encodedID)

		return nil
	}

	err := m.mc.EditMessage(ctx, convID, rawMsgID, text)
	if err != nil {
		return err
	}

	m.updateLastSentIfPresent(encodedID, text)
	m.updateEditedPostContext(encodedID, text)

	return nil
}

func (m *MSTeams) updateEditedPostContext(encodedID, text string) {
	if m.msgParentCache == nil {
		return
	}

	parentID := ""
	sender := m.GetMe()

	if cached, found := m.msgParentCache.Get(encodedID); found {
		if cached.RootID != "" && cached.RootID != encodedID {
			parentID = cached.RootID
		}

		if cached.ParentUser != nil {
			sender = cached.ParentUser
		}
	}

	m.cachePostContext(encodedID, parentID, sender, text, m.cfg.MSTeams().ShortenRepliesTo)
}

func (m *MSTeams) AddReaction(ctx context.Context, msgID, emoji string) error {
	convID, rawMsgID, ok := m.resolvePostID(msgID)
	if !ok {
		return fmt.Errorf("message %s not found", msgID)
	}

	key := ircEmojiToTeamsEmotion(emoji, m.cfg.MSTeams().Formatter.CustomEmoji)

	return m.mc.AddReaction(ctx, convID, rawMsgID, key)
}

func (m *MSTeams) RemoveReaction(ctx context.Context, msgID, emoji string) error {
	convID, rawMsgID, ok := m.resolvePostID(msgID)
	if !ok {
		return fmt.Errorf("message %s not found", msgID)
	}

	key := ircEmojiToTeamsEmotion(emoji, m.cfg.MSTeams().Formatter.CustomEmoji)

	return m.mc.RemoveReaction(ctx, convID, rawMsgID, key)
}

func (m *MSTeams) HasCustomStatus(userID string) bool {
	return m.mc.GetStatusNote(userID) != ""
}

func (m *MSTeams) IsOnline(status string) bool {
	if status == "online" {
		return true
	}

	return strings.HasPrefix(status, "online (") && !strings.Contains(status, "): ")
}

func (m *MSTeams) formatStatusNote(userID, userTZ string, now time.Time) string {
	note, expiresAt, ok := m.mc.GetStatusNoteWithExpiry(userID)
	if !ok {
		return ""
	}

	var userLoc *time.Location
	if !expiresAt.IsZero() && userTZ != "" {
		userLoc, _ = utils.LoadLocation(userTZ)
	}

	return utils.FormatCustomStatus(note, expiresAt, m.mc.GetSelfTimezone(), userLoc, now)
}

func verifiedLastOnline(userID, status string, lastActive, verifiedAt int64, now time.Time) string {
	if lastActive <= 0 {
		return ""
	}

	// If the refresh failed and fell back to cache, LastActiveAt may be
	// arbitrarily old, so omit it rather than show a misleading "Last online".
	if status != "online" {
		if verifiedAt == 0 || now.Unix()-verifiedAt > 5*60 {
			if logger != nil {
				logger.Debugf("StatusUser: User: %s omitting unverified lastOnline (%d, verified %d)", userID, lastActive, verifiedAt)
			}

			return ""
		}

		if max(0, now.Unix()-lastActive) < 20*60 {
			return ""
		}

		return utils.FormatLastOnline(lastActive)
	}

	return utils.FormatLastOnline(lastActive, true)
}

func (m *MSTeams) StatusUser(ctx context.Context, userID string) (string, error) {
	if userID == "" || m.mc == nil {
		return "", nil
	}

	p := m.mc.GetPresenceFresh(ctx, userID)
	now := time.Now()
	userTZ := m.mc.GetUserTimezone(userID)
	localTime := utils.FormatLocalTime(userTZ, now)

	if p == nil {
		return formatStatusWithDetails(m.mc.GetStatus(userID), "", localTime, m.formatStatusNote(userID, userTZ, now)), nil
	}

	status := msteamsclient.MapAvailabilityToStatus(p.Availability)
	lastOnline := verifiedLastOnline(userID, status, p.LastActiveAt, p.VerifiedAt, now)

	return formatStatusWithDetails(status, lastOnline, localTime, m.formatStatusNote(userID, userTZ, now)), nil
}

func formatStatusWithDetails(status, lastOnline, localTime, note string) string {
	var details string

	switch {
	case lastOnline != "" && localTime != "":
		details = fmt.Sprintf("%s, local time: %s", lastOnline, localTime)
	case lastOnline != "":
		details = lastOnline
	case localTime != "":
		details = fmt.Sprintf("local time: %s", localTime)
	default:
		if note != "" {
			return fmt.Sprintf("%s: %s", status, note)
		}

		return status
	}

	if note != "" {
		return fmt.Sprintf("%s (%s): %s", status, details, note)
	}

	return fmt.Sprintf("%s (%s)", status, details)
}

func (m *MSTeams) StatusUsers(ctx context.Context) (map[string]string, error) {
	users := m.mc.GetUsers()
	mris := make([]string, 0, len(users))

	for _, u := range users {
		if u.MRI != "" && !u.IsBot {
			mris = append(mris, u.MRI)
		}
	}

	if len(mris) > 0 {
		_, _ = m.mc.GetPresences(ctx, mris)
	}

	return m.mc.GetStatuses(), nil
}

func (m *MSTeams) SetStatus(ctx context.Context, status string) error {
	return m.mc.SetPresence(ctx, status)
}

func (m *MSTeams) CreateChannel(ctx context.Context, channelName, _ string) (*bridge.ChannelInfo, error) {
	topic := strings.TrimPrefix(channelName, "#")

	conv, err := m.mc.CreateGroupChat(ctx, nil, topic)
	if err != nil {
		return nil, err
	}

	m.rebuildNames()

	return m.conversationToChannelInfo(conv), nil
}

func (m *MSTeams) GetChannels() []*bridge.ChannelInfo {
	convs := m.mc.GetChannels()
	out := make([]*bridge.ChannelInfo, 0, len(convs))

	for _, conv := range convs {
		out = append(out, m.conversationToChannelInfo(conv))
	}

	return out
}

func (m *MSTeams) GetChannel(_ context.Context, channelID string) (*bridge.ChannelInfo, error) {
	conv := m.mc.GetChannel(channelID)
	if conv == nil {
		return nil, fmt.Errorf("channel %s not found", channelID)
	}

	return m.conversationToChannelInfo(conv), nil
}

func (m *MSTeams) GetChannelCount() int {
	return len(m.mc.GetChannels())
}

// UsersPartial implements bridge.PartialUserLoader (Teams only caches users from joined conversations).
func (m *MSTeams) UsersPartial() (bool, int) {
	return true, 0
}

func (m *MSTeams) GetChannelName(_ context.Context, channelID string) string {
	if channelID == "" || strings.HasPrefix(channelID, "&") || strings.HasPrefix(channelID, "#") {
		return channelID
	}

	if m.isDMConversation(channelID) {
		return channelID
	}

	return "#" + m.ircChannelName(channelID)
}

func (m *MSTeams) GetChannelID(ctx context.Context, name, _ string) string {
	if id := m.conversationIDByName(name); id != "" {
		return id
	}

	clean := strings.TrimSpace(name)
	if strings.HasPrefix(clean, "#") {
		return ""
	}

	if id := m.GetDMChannelID(ctx, clean); id != "" {
		return id
	}

	if mri := m.mriForNick(clean); mri != "" {
		return m.GetDMChannelID(ctx, mri)
	}

	return ""
}

func (m *MSTeams) GetLastViewedAt(_ context.Context, channelID string) int64 {
	return m.mc.GetChannelLastViewedAt(channelID)
}

func (m *MSTeams) UpdateLastViewed(ctx context.Context, channelID string) {
	if channelID == "" {
		return
	}

	err := m.mc.MarkConversationRead(ctx, channelID, time.Now().UnixMilli())
	if err != nil {
		logger.Debugf("UpdateLastViewed failed for %s: %v", channelID, m.redactErr(err))
	}
}

func (m *MSTeams) UpdateLastViewedUser(ctx context.Context, userID string) error {
	convID := m.GetDMChannelID(ctx, userID)
	if convID == "" {
		return nil
	}

	return m.mc.MarkConversationRead(ctx, convID, time.Now().UnixMilli())
}

func (m *MSTeams) GetChannelUsers(ctx context.Context, channelID string) ([]*bridge.UserInfo, error) {
	members, err := m.mc.GetChannelMembers(ctx, channelID)
	if err != nil {
		return nil, err
	}

	_, batchFailed := m.prefetchUsers(ctx, members)

	users := make([]*bridge.UserInfo, 0, len(members))
	for _, mri := range members {
		if info := m.resolveCachedOrBatchUserInfo(mri, "", batchFailed); info != nil {
			users = append(users, info)
		}
	}

	return users, nil
}

func (m *MSTeams) GetUsers() []*bridge.UserInfo {
	rawUsers := m.mc.GetUsers()
	out := make([]*bridge.UserInfo, 0, len(rawUsers))

	for _, u := range rawUsers {
		out = append(out, m.userToUserInfo(u))
	}

	return out
}

func isValidUserMRI(mri string) bool {
	return strings.HasPrefix(mri, "8:") || strings.HasPrefix(mri, "28:")
}

func (m *MSTeams) GetUser(ctx context.Context, userID string) *bridge.UserInfo {
	if !isValidUserMRI(userID) {
		if m.mc != nil {
			if u := m.mc.GetUser(userID); u != nil {
				return m.userToUserInfo(u)
			}
		}

		return nil
	}

	return m.resolveUserInfo(ctx, userID, "")
}

func (m *MSTeams) isExternalUser(u *msteamsclient.User) bool {
	if u.IsExternal {
		return true
	}

	if m.isOwnMRI(u.MRI) {
		return false
	}

	if m.mc.TokenState().AccountType == msteamsclient.AccountPersonal {
		return strings.HasPrefix(u.MRI, "8:orgid:")
	}

	return strings.HasPrefix(u.MRI, "8:live:")
}

// UserDetails implements bridge.UserDetailer for on-demand WHOIS details.
func (m *MSTeams) UserDetails(ctx context.Context, userID string) bridge.UserDetails {
	if userID == "" || m.mc == nil {
		return bridge.UserDetails{}
	}

	u, _ := m.lookupOrResolveUser(ctx, userID)
	if u == nil {
		return bridge.UserDetails{}
	}

	details := bridge.UserDetails{
		Photo: m.mc.GetUserAvatarURL(u.MRI),
		IsBot: u.IsBot,
	}

	if !u.IsBot {
		details.Email = u.Email

		if !m.isExternalUser(u) && m.cfg != nil {
			details.Directory = utils.ExpandDirectoryURL(
				m.cfg.MSTeams().Bridge.DirectoryURL,
				m.nickForMRI(u.MRI),
				u.Email,
				u.Email,
				u.GivenName,
				u.Surname,
			)
		}

		position := u.JobTitle
		if u.Location != "" && position != "" {
			position += " (" + u.Location + ")"
		} else if u.Location != "" {
			position = u.Location
		}

		details.Position = position
	}

	return details
}

func (m *MSTeams) GetUserChannels(_ context.Context, userID string) ([]string, error) {
	if userID == "" || m.mc == nil {
		return []string{}, nil
	}

	channelIDs := m.mc.GetUserChannelIDs(userID)
	out := make([]string, 0, len(channelIDs))

	for _, convID := range channelIDs {
		out = append(out, m.ircChannelName(convID))
	}

	return out, nil
}

func (m *MSTeams) GetUserCount() int {
	return m.mc.GetUserCount()
}

// GetAPIStats returns cumulative outbound REST API call statistics for Microsoft Teams.
func (m *MSTeams) GetAPIStats() bridge.APIStats {
	if m == nil || m.mc == nil {
		return bridge.APIStats{}
	}

	st := m.mc.APIStats()

	return bridge.APIStats{
		Calls:      st.Calls,
		Errors:     st.Errors,
		RateLimits: st.RateLimits,
		TotalMs:    st.TotalMs,
	}
}

func (m *MSTeams) GetMe() *bridge.UserInfo {
	me := m.mc.Me()
	if me == nil {
		return &bridge.UserInfo{Me: true}
	}

	info := m.userToUserInfo(me)
	info.Me = true
	info.Ghost = false

	return info
}

func (m *MSTeams) GetUserByUsername(ctx context.Context, username string) *bridge.UserInfo {
	if username == "" {
		return nil
	}

	if mri := m.mriForNick(username); mri != "" {
		return m.resolveUserInfo(ctx, mri, "")
	}

	if u := m.mc.GetUser(username); u != nil {
		return m.userToUserInfo(u)
	}

	if u := m.mc.GetUserByEmail(username); u != nil {
		return m.userToUserInfo(u)
	}

	return nil
}

func (m *MSTeams) SearchUsers(ctx context.Context, query string) ([]*bridge.UserInfo, error) {
	users, err := m.mc.SearchUsers(ctx, query, 50)
	if err != nil {
		return nil, err
	}

	out := make([]*bridge.UserInfo, 0, len(users))
	for _, u := range users {
		out = append(out, m.userToUserInfo(u))
	}

	return out, nil
}

func (m *MSTeams) GetDMChannelID(_ context.Context, userID string) string {
	if cached, ok := m.dmChannelCache.Get(userID); ok {
		return cached
	}

	convID := m.mc.GetDMConversationID(userID)
	if convID != "" {
		m.dmChannelCache.Add(userID, convID)
	}

	return convID
}

func (m *MSTeams) GetDMChannelName(_, userID2 string) string {
	return m.mc.GetDMConversationID(userID2)
}

func (m *MSTeams) GetDMUser(ctx context.Context, channelName string) *bridge.UserInfo {
	me := m.mc.Me()

	myMRI := ""
	if me != nil {
		myMRI = me.MRI
	}

	otherMRI, ok := m.GetDMOtherUserID(channelName, myMRI)
	if !ok {
		return nil
	}

	return m.resolveUserInfo(ctx, otherMRI, "")
}

func (m *MSTeams) GetDMUserIDs(channelName string) (string, string, bool) {
	me := m.mc.Me()
	if me == nil {
		return "", "", false
	}

	other, ok := m.GetDMOtherUserID(channelName, me.MRI)
	if !ok {
		return "", "", false
	}

	return me.MRI, other, true
}

func (m *MSTeams) GetDMOtherUserID(channelName, myUserID string) (string, bool) {
	conv := m.mc.GetChannel(channelName)
	if conv == nil {
		return "", false
	}

	if conv.Type == msteamsclient.ConversationSelfNote {
		return myUserID, myUserID != ""
	}

	if conv.Type != msteamsclient.ConversationDM {
		return "", false
	}

	for _, member := range conv.Members {
		if member != "" && member != myUserID {
			return member, true
		}
	}

	return "", false
}

func (m *MSTeams) IsDMChannelName(channelName string) bool {
	return m.isDMConversation(channelName)
}

func (m *MSTeams) GetTeamName(_ context.Context, teamID string) string {
	return m.mc.GetTeamName(teamID)
}

func (m *MSTeams) GetPostsSince(ctx context.Context, channelID string, since int64) []*bridge.Event {
	msgs, err := m.mc.GetMessagesSince(ctx, channelID, since)
	if err != nil {
		logger.Debugf("GetPostsSince(%s) failed: %v", channelID, m.redactErr(err))

		return nil
	}

	return m.chatMessagesToEvents(ctx, msgs, "replay")
}

func (m *MSTeams) GetPosts(ctx context.Context, channelID string, limit int) []*bridge.Event {
	if limit <= 0 {
		limit = defaultScrollback
	}

	if limit > maxScrollback {
		limit = maxScrollback
	}

	msgs, err := m.mc.GetMessages(ctx, channelID, limit)
	if err != nil {
		logger.Debugf("GetPosts(%s) failed: %v", channelID, m.redactErr(err))

		return nil
	}

	return m.chatMessagesToEvents(ctx, msgs, "scrollback")
}

func (m *MSTeams) GetReplayEvents(ctx context.Context, channelID string, since int64) []*bridge.Event {
	return m.GetPostsSince(ctx, channelID, since)
}

// GetSyncReplayEvents returns history for startup or reconnect channel sync.
// On initial startup (!reconnect), reuses recent messages already fetched by
// resolveUnnamedDMPeers when they cover past since, and skips /messages for
// quiet conversations whose LastPostAt is already <= since.
func (m *MSTeams) GetSyncReplayEvents(ctx context.Context, channelID string, since int64, reconnect bool) []*bridge.Event {
	if !reconnect && since > 0 {
		if events, ok := m.replayPrefetchedMessages(ctx, channelID, since); ok {
			return events
		}

		if m.mc != nil {
			if conv := m.mc.GetChannel(channelID); conv != nil && conv.LastPostAt > 0 && conv.LastPostAt <= since {
				return []*bridge.Event{}
			}
		}
	}

	return m.GetPostsSince(ctx, channelID, since)
}

func (m *MSTeams) replayPrefetchedMessages(ctx context.Context, channelID string, since int64) ([]*bridge.Event, bool) {
	entry, ok := m.takePrefetchedMessages(channelID)
	if !ok {
		return nil, false
	}

	if len(entry.msgs) == 0 {
		return []*bridge.Event{}, true
	}

	if !entry.complete && (entry.msgs[0].CreateAt <= 0 || entry.msgs[0].CreateAt > since) {
		return nil, false
	}

	filtered := make([]*msteamsclient.ChatMessage, 0, len(entry.msgs))
	for _, msg := range entry.msgs {
		if msg.CreateAt > since {
			filtered = append(filtered, msg)
		}
	}

	return m.chatMessagesToEvents(ctx, filtered, "replay"), true
}

func (m *MSTeams) GetPostChannelID(_ context.Context, postID string) string {
	convID, _, ok := m.resolvePostID(postID)
	if !ok {
		return ""
	}

	return convID
}

func (m *MSTeams) GetPost(ctx context.Context, channelID, postID string) (*bridge.QuotedPost, error) {
	convID, rawMsgID, err := m.resolveChannelPostID(channelID, postID)
	if err != nil {
		return nil, err
	}

	msg, err := m.mc.GetMessage(ctx, convID, rawMsgID)
	if err != nil {
		return nil, err
	}

	if msg == nil {
		return nil, errors.New("post not found: " + postID)
	}

	parentID := ""
	if msg.RootMessageID != "" && msg.RootMessageID != msg.ID {
		parentID = encodeTeamsID(convID, msg.RootMessageID)
	}

	return &bridge.QuotedPost{
		ID:       encodeTeamsID(convID, msg.ID),
		ParentID: parentID,
		Text:     msg.ContentText,
		Author:   m.resolveUserInfo(ctx, msg.FromMRI, msg.DisplayName),
	}, nil
}

func (m *MSTeams) GetPostThread(ctx context.Context, postID string) []*bridge.Event {
	convID, rawMsgID, ok := m.resolvePostID(postID)
	if !ok {
		return nil
	}

	rootID := m.resolveRootMessageID(ctx, convID, rawMsgID)

	msgs, err := m.mc.GetThreadMessages(ctx, convID, rootID, defaultScrollback)
	if err != nil {
		logger.Debugf("GetPostThread(%s) failed: %v", postID, m.redactErr(err))

		return nil
	}

	return m.chatMessagesToEvents(ctx, msgs, "thread")
}

func (m *MSTeams) SearchPosts(ctx context.Context, search string) []*bridge.Event {
	msgs, err := m.mc.SearchMessages(ctx, search, 50)
	if err != nil {
		logger.Debugf("SearchPosts failed: %v", m.redactErr(err))

		return nil
	}

	return m.chatMessagesToEvents(ctx, msgs, "search")
}

func (m *MSTeams) GetFilesInfo(_ context.Context, _ []string) []*bridge.File {
	return nil
}

func (m *MSTeams) IsChannelMember(channelID string) bool {
	return m.mc.IsChannelMember(channelID)
}

func (m *MSTeams) allowTypingSend(channelName string, now int64) bool {
	const (
		typingDebounceMs   = 4000
		maxTypingCacheSize = 256
	)

	m.lastTypingMu.Lock()
	defer m.lastTypingMu.Unlock()

	if m.lastTypingSent == nil {
		m.lastTypingSent = make(map[string]int64)
	}

	if last, ok := m.lastTypingSent[channelName]; ok && now-last < typingDebounceMs {
		return false
	}

	if len(m.lastTypingSent) >= maxTypingCacheSize {
		for k, ts := range m.lastTypingSent {
			if now-ts >= typingDebounceMs {
				delete(m.lastTypingSent, k)
			}
		}

		if len(m.lastTypingSent) >= maxTypingCacheSize {
			clear(m.lastTypingSent)
		}
	}

	m.lastTypingSent[channelName] = now

	return true
}

func (m *MSTeams) SendTyping(ctx context.Context, channelName string) {
	rc := m.cfg.Current()
	if !rc.EnableTyping || rc.DisableSendTyping || strings.HasPrefix(channelName, "&") {
		return
	}

	if !m.allowTypingSend(channelName, time.Now().UnixMilli()) {
		return
	}

	convID := m.resolveTypingTarget(ctx, channelName)
	if convID == "" {
		return
	}

	logger.Tracef("Sending +typing: %s (%s)", channelName, convID)

	_ = m.mc.SendTyping(ctx, convID)
}

func (m *MSTeams) resolveTypingTarget(ctx context.Context, target string) string {
	if pID, ok := strings.CutPrefix(target, "@@"); ok {
		convID, _, found := m.resolvePostID(pID)
		if found {
			return convID
		}

		return ""
	}

	if convID := m.conversationIDByName(target); convID != "" {
		return convID
	}

	if u := m.GetUserByUsername(ctx, target); u != nil {
		return m.GetDMChannelID(ctx, u.User)
	}

	return ""
}

func (m *MSTeams) prefetchUsers(ctx context.Context, mris []string) (map[string]struct{}, bool) {
	if m.mc == nil || len(mris) == 0 {
		return nil, false
	}

	missing := make([]string, 0, len(mris))
	seen := make(map[string]struct{}, len(mris))

	for _, mri := range mris {
		if mri == "" || !isValidUserMRI(mri) {
			continue
		}

		if _, dup := seen[mri]; dup {
			continue
		}

		if m.mc.GetUser(mri) != nil {
			continue
		}

		seen[mri] = struct{}{}
		missing = append(missing, mri)
	}

	batchFailed := false

	if len(missing) > 0 {
		_, err := m.mc.ResolveUsers(ctx, missing)
		batchFailed = err != nil
	}

	return seen, batchFailed
}

func (m *MSTeams) cachedUserInfo(mri, fallbackDisplay string) *bridge.UserInfo {
	if mri == "" {
		return nil
	}

	var u *msteamsclient.User
	if m.mc != nil {
		u = m.mc.GetUser(mri)
	}

	if u == nil {
		u = &msteamsclient.User{
			MRI:         mri,
			DisplayName: fallbackDisplay,
		}
	} else if u.DisplayName == "" && fallbackDisplay != "" {
		cp := *u
		cp.DisplayName = fallbackDisplay
		u = &cp
	}

	return m.userToUserInfo(u)
}

func (m *MSTeams) chatMessagesToEvents(ctx context.Context, msgs []*msteamsclient.ChatMessage, eventKind string) []*bridge.Event {
	mris := make([]string, 0, len(msgs))
	for _, msg := range msgs {
		if msg != nil && msg.FromMRI != "" {
			mris = append(mris, msg.FromMRI)
		}
	}

	attempted, batchFailed := m.prefetchUsers(ctx, mris)

	out := make([]*bridge.Event, 0, len(msgs))
	for _, msg := range msgs {
		if ev := m.chatMessageToEventWithBatch(ctx, msg, eventKind, attempted, batchFailed); ev != nil {
			out = append(out, ev)
		}
	}

	return out
}

func (m *MSTeams) rememberMessageConv(encodedID, convID string) {
	if encodedID != "" && convID != "" {
		m.msgConvCache.Add(encodedID, convID)
	}
}

func (m *MSTeams) resolvePostID(postID string) (string, string, bool) {
	if convID, rawMsgID, ok := parseTeamsMessageURL(postID); ok {
		return convID, rawMsgID, true
	}

	rawMsgID, fp, ok := decodeTeamsID(postID)
	if !ok {
		return "", "", false
	}

	norm := strings.ToLower(strings.TrimSpace(postID))
	if convID, found := m.msgConvCache.Get(norm); found && convID != "" {
		return convID, rawMsgID, true
	}

	// Zero-API fallback: match the 40-bit conversation fingerprint across cached channels.
	for _, conv := range m.mc.GetChannels() {
		if convFingerprint(conv.ID) == fp {
			m.rememberMessageConv(norm, conv.ID)

			return conv.ID, rawMsgID, true
		}
	}

	return "", "", false
}

func (m *MSTeams) conversationToChannelInfo(conv *msteamsclient.Conversation) *bridge.ChannelInfo {
	isDM := conv.Type == msteamsclient.ConversationDM || conv.Type == msteamsclient.ConversationSelfNote
	isPrivate := conv.IsPrivate || conv.Type == msteamsclient.ConversationGroup || conv.Type == msteamsclient.ConversationMeeting

	name := m.ircChannelName(conv.ID)
	if isDM {
		name = conv.ID
	}

	return &bridge.ChannelInfo{
		Name:        name,
		ID:          conv.ID,
		TeamID:      conv.TeamID,
		DM:          isDM,
		Private:     isPrivate,
		DisplayName: conv.DisplayName,
		LastPostAt:  conv.LastPostAt,
	}
}

func (m *MSTeams) allowConvSync(convID string, now time.Time) bool {
	m.convSyncMu.Lock()
	defer m.convSyncMu.Unlock()

	if m.convSyncLast == nil {
		m.convSyncLast = make(map[string]time.Time)
	}

	if last, ok := m.convSyncLast[convID]; ok && now.Sub(last) < convSyncCooldown {
		return false
	}

	if len(m.convSyncLast) >= maxConvSyncEntries {
		for k, ts := range m.convSyncLast {
			if now.Sub(ts) >= convSyncCooldown {
				delete(m.convSyncLast, k)
			}
		}

		if len(m.convSyncLast) >= maxConvSyncEntries {
			clear(m.convSyncLast)
		}
	}

	m.convSyncLast[convID] = now

	return true
}

func (m *MSTeams) lookupOrResolveUser(ctx context.Context, mri string) (*msteamsclient.User, bool) {
	if u := m.mc.GetUser(mri); u != nil {
		return u, false
	}

	if !isValidUserMRI(mri) {
		return nil, false
	}

	resolved, err := m.mc.ResolveUsersOnce(ctx, []string{mri})

	return resolved[mri], err != nil
}

func (m *MSTeams) applyFallbackDisplayName(u *msteamsclient.User, mri, fallbackDisplay string, resolveFailed bool) *msteamsclient.User {
	if u == nil {
		u = &msteamsclient.User{
			MRI:         mri,
			DisplayName: fallbackDisplay,
		}

		// Only cache a fallback stub when we have a display name and ResolveUsers
		// succeeded so transient lookup errors or empty IDs do not poison UsersCache.
		if fallbackDisplay != "" && !resolveFailed {
			m.mc.CacheUser(u)
		}

		return u
	}

	if u.DisplayName == "" && fallbackDisplay != "" {
		u.DisplayName = fallbackDisplay
		m.mc.CacheUser(u)
	}

	return u
}

func (m *MSTeams) resolveCachedOrBatchUserInfo(mri, fallbackDisplay string, resolveFailed bool) *bridge.UserInfo {
	if mri == "" {
		return nil
	}

	var u *msteamsclient.User
	if m.mc != nil {
		u = m.mc.GetUser(mri)
	}

	return m.finishResolveUserInfo(mri, fallbackDisplay, u, resolveFailed)
}

func (m *MSTeams) resolveUserInfo(ctx context.Context, mri, fallbackDisplay string) *bridge.UserInfo {
	if mri == "" {
		return nil
	}

	u, resolveFailed := m.lookupOrResolveUser(ctx, mri)

	return m.finishResolveUserInfo(mri, fallbackDisplay, u, resolveFailed)
}

func (m *MSTeams) canEmitUserUpdates() bool {
	return m.initialLoginDone.Load() && !m.loggedOut.Load() && !m.authExpired.Load()
}

func (m *MSTeams) emitUpdatedUsers(mris []string) {
	if len(mris) == 0 || m.mc == nil || !m.canEmitUserUpdates() {
		return
	}

	for _, mri := range mris {
		if mri == "" {
			continue
		}

		u := m.mc.GetUser(mri)
		if u == nil {
			continue
		}

		info := m.userToUserInfo(u)
		if info == nil || info.Nick == "" {
			continue
		}

		// Non-blocking send: emitUpdatedUsers can run from Bridger getters on the
		// eventChan consumer goroutine, so blocking here can self-deadlock during sync.
		m.trySendEvent(&bridge.Event{
			Type: "user_updated",
			Data: &bridge.UserUpdateEvent{
				User: info,
			},
		})
	}
}

func nickMatchesBase(base, mri, oldNick string) bool {
	if oldNick == "" {
		return false
	}

	trimmed := base
	if len(trimmed) > maxIRCNickLen {
		trimmed = strings.TrimRight(truncateUTF8(trimmed, maxIRCNickLen), "-_.")
	}

	if trimmed == "" {
		trimmed = shortHash(mri)
	}

	if oldNick == trimmed {
		return true
	}

	suffix := "-" + shortHash(mri)
	prefixMax := max(maxIRCNickLen-len(suffix), 1)

	prefix := trimmed
	if len(prefix) > prefixMax {
		prefix = strings.TrimRight(truncateUTF8(prefix, prefixMax), "-_.")
	}

	return oldNick == prefix+suffix
}

func shouldRebuildUserNick(u *msteamsclient.User, oldNick, oldReal, fallbackNick string, resolveFailed bool) bool {
	if resolveFailed {
		return false
	}

	hasIdentity := u.DisplayName != "" || u.Email != "" || u.UPN != ""
	if !hasIdentity {
		return false
	}

	if oldNick == "" || oldNick == fallbackNick || !nickMatchesBase(baseNickForUser(u), u.MRI, oldNick) {
		return true
	}

	candidateReal := realNameForUser(u, oldNick)

	return oldReal != "" && oldReal != candidateReal
}

func (m *MSTeams) finishResolveUserInfo(mri, fallbackDisplay string, u *msteamsclient.User, resolveFailed bool) *bridge.UserInfo {
	m.namesMu.RLock()
	oldNick := m.nickByMRI[mri]
	oldReal := m.realByMRI[mri]
	m.namesMu.RUnlock()

	u = m.applyFallbackDisplayName(u, mri, fallbackDisplay, resolveFailed)
	fallbackNick := "user-" + shortHash(mri)

	var (
		rebuilt      bool
		changedUsers []string
	)

	if shouldRebuildUserNick(u, oldNick, oldReal, fallbackNick, resolveFailed) {
		diff := m.rebuildNamesWithDiff()
		changedUsers = diff.changedUsers
		m.emitUpdatedUsers(changedUsers)

		if m.canEmitUserUpdates() {
			m.emitRenamedChannels(diff.renamed, "")
		}

		rebuilt = true
	}

	info := m.userToUserInfo(u)
	m.maybeEmitUserUpdate(mri, info, oldNick, oldReal, fallbackNick, rebuilt, changedUsers)

	return info
}

func (m *MSTeams) maybeEmitUserUpdate(mri string, info *bridge.UserInfo, oldNick, oldReal, fallbackNick string, rebuilt bool, alreadyEmitted []string) {
	if info == nil || info.Nick == "" || slices.Contains(alreadyEmitted, mri) || !m.canEmitUserUpdates() {
		return
	}

	nickChanged := info.Nick != oldNick && (oldNick != "" || (rebuilt && info.Nick != fallbackNick))
	displayChanged := oldReal != "" && info.Real != oldReal

	if !nickChanged && !displayChanged {
		return
	}

	m.trySendEvent(&bridge.Event{
		Type: "user_updated",
		Data: &bridge.UserUpdateEvent{
			User: info,
		},
	})
}

func (m *MSTeams) trySendEvent(ev *bridge.Event) {
	if m.loggedOut.Load() || m.eventChan == nil {
		return
	}

	select {
	case m.eventChan <- ev:
	default:
	}
}

func msteamsIdentAndHost(u *msteamsclient.User) (string, string) {
	if u == nil {
		return "", ircHostWork
	}

	if after, ok := strings.CutPrefix(u.MRI, "8:live:"); ok {
		after = strings.TrimPrefix(after, ".cid.")

		return cmp.Or(after, u.ObjectID, u.MRI), ircHostPersonal
	}

	if after, ok := strings.CutPrefix(u.MRI, "8:orgid:"); ok {
		return cmp.Or(u.ObjectID, after, u.MRI), ircHostWork
	}

	if after, ok := strings.CutPrefix(u.MRI, "28:"); ok {
		return cmp.Or(after, u.ObjectID, u.MRI), ircHostWork
	}

	if after, ok := strings.CutPrefix(u.MRI, "8:"); ok {
		return cmp.Or(u.ObjectID, after, u.MRI), ircHostWork
	}

	return cmp.Or(u.ObjectID, u.MRI), ircHostWork
}

func (m *MSTeams) userToUserInfo(u *msteamsclient.User) *bridge.UserInfo {
	nick := m.nickForMRI(u.MRI)
	realName := realNameForUser(u, nick)

	ident, host := msteamsIdentAndHost(u)

	isMe := m.isOwnMRI(u.MRI)

	roles := ""
	if u.IsBot {
		roles = "bot"
	}

	return &bridge.UserInfo{
		Nick:        nick,
		User:        u.MRI,
		Ident:       ident,
		Real:        realName,
		Host:        host,
		Roles:       roles,
		DisplayName: realName,
		Ghost:       !isMe,
		Me:          isMe,
		Username:    nick,
		TeamID:      u.TenantID,
		FirstName:   u.GivenName,
		LastName:    u.Surname,
		MentionKeys: mentionKeysForUser(nick, realName, u, isMe),
	}
}

func mentionKeysForUser(nick, realName string, u *msteamsclient.User, isMe bool) []string {
	if !isMe {
		return nil
	}

	keys := make([]string, 0, 4)
	for _, k := range []string{nick, realName, u.Email, u.MRI} {
		if k != "" && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}

	return keys
}

func (m *MSTeams) isOwnMRI(mri string) bool {
	if mri == "" {
		return false
	}

	me := m.mc.Me()

	return me != nil && me.MRI == mri
}
