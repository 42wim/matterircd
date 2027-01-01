//go:build signal

package signal

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	lru "github.com/hashicorp/golang-lru/v2"
	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/matterbridge/signalclient"
	"github.com/sirupsen/logrus"
)

const (
	protocolName         = "signal"
	ircHost              = "signal.org"
	defaultPostSizeLimit = 2000
	defaultStateSaveFile = "matterircd-signal.db"
	msgMetaCacheSize     = 4096
)

// ErrNotCompiled is exported for build parity with signal_stub.go.
var ErrNotCompiled = signalclient.ErrNotCompiled

// Enabled reports whether Signal support was compiled into this binary.
func Enabled() bool {
	return true
}

type Signal struct {
	sc                       *signalclient.Client
	credentials              bridge.Credentials
	eventChan                chan *bridge.Event
	connected                atomic.Bool
	loggedOut                atomic.Bool
	authExpired              atomic.Bool
	authExpiredErr           atomic.Pointer[error]
	authNotified             atomic.Bool
	initialLoginDone         atomic.Bool
	initialClientConnectSeen atomic.Bool
	initialConnectSent       atomic.Bool
	reconnectSyncNeeded      atomic.Bool
	reconnectRefreshGroups   atomic.Bool
	onWsDisconnect           func(error)

	done        chan struct{}
	logoutOnce  sync.Once
	workerMu    sync.Mutex
	reconnectMu sync.Mutex
	wg          sync.WaitGroup

	unregisterReloadHook func()

	msgLastSentCache *lru.Cache[string, lastSentEntry]
	msgMetaCache     *lru.Cache[string, msgMeta]
	history          *historyStore

	typingMu   sync.Mutex
	lastTyping map[string]time.Time

	namesMu        sync.RWMutex
	chanByID       map[string]string
	idByChan       map[string]string
	nickByACI      map[string]string
	aciByNick      map[string]string
	realByACI      map[string]string
	fallbackNicks  map[string]string
	groupAdmins    map[string]map[string]struct{}
	groupSnapshots map[string]*signalclient.Group

	cfg *config.Config

	//nolint:containedctx // Tied to bridge lifecycle, matching bridge/mattermost and bridge/msteams.
	ctx    context.Context
	cancel context.CancelFunc

	attachmentsOnce            sync.Once
	attachments                *bridge.AttachmentStore[signalclient.Attachment]
	downloadAttachmentFn       func(context.Context, signalclient.Attachment) ([]byte, error)
	isAttachmentDownloadableFn func(signalclient.Attachment) bool
	getCachedMessageFn         func(convID, authorACI string, ts uint64) *signalclient.ChatMessage
	clientConnectedFn          func() bool
	reconnectSyncHook          func()
}

var (
	logger     *logrus.Entry
	loggerOnce sync.Once
)

func initLogger(rc *config.RuntimeConfig) *logrus.Logger {
	loggerOnce.Do(func() {
		l := logrus.New()
		l.SetFormatter(&prefixed.TextFormatter{
			PrefixPadding: 13,
			DisableColors: false,
			FullTimestamp: true,
		})
		logger = l.WithFields(logrus.Fields{"prefix": "bridge/signal"})
	})

	ourlog := logger.Logger
	applyBridgeLogLevel(ourlog, rc)

	return ourlog
}

func resolveStatePath(rc *config.RuntimeConfig) string {
	if p := strings.TrimSpace(rc.Signal.StateSaveFile); p != "" {
		return p
	}

	return defaultStateSaveFile
}

// Link performs secondary-device provisioning for Signal, persists the linked
// device to StateSaveFile, and returns the linked user and generated login password.
func Link(
	ctx context.Context,
	cfg *config.Config,
	deviceName string,
	onLinkPrompt func(string),
) (*signalclient.User, string, error) {
	rc := cfg.Current()
	initLogger(rc)

	name := strings.TrimSpace(deviceName)
	if name == "" {
		name = strings.TrimSpace(rc.Signal.DeviceName)
	}

	sc := signalclient.New(signalclient.Credentials{
		StatePath:  resolveStatePath(rc),
		DeviceName: name,
	})
	bridge.ApplyClientLogLevels(logger, "signalclient", sc, rc, &rc.Signal.SharedConfig)
	sc.OnLinkPrompt = onLinkPrompt

	return sc.Link(ctx, name)
}

// New logs in to Signal using the linked device in StateSaveFile and returns a
// bridge.Bridger plus the underlying signalclient.Client.
func New(
	ctx context.Context,
	cfg *config.Config,
	cred bridge.Credentials,
	eventChan chan *bridge.Event,
	onWsConnect func(),
	onWsDisconnect func(error),
) (bridge.Bridger, *signalclient.Client, error) {
	return newWithLogin(
		ctx,
		cfg,
		cred,
		eventChan,
		onWsConnect,
		onWsDisconnect,
		func(sc *signalclient.Client, loginCtx context.Context) error {
			return sc.Login(loginCtx)
		},
	)
}

//nolint:funlen
func newWithLogin(
	ctx context.Context,
	cfg *config.Config,
	cred bridge.Credentials,
	eventChan chan *bridge.Event,
	onWsConnect func(),
	onWsDisconnect func(error),
	loginFn func(*signalclient.Client, context.Context) error,
) (bridge.Bridger, *signalclient.Client, error) {
	rc := cfg.Current()
	ourlog := initLogger(rc)

	bridgeCtx, bridgeCancel := context.WithCancel(ctx)

	s := &Signal{
		credentials:    cred,
		eventChan:      eventChan,
		onWsDisconnect: onWsDisconnect,
		cfg:            cfg,
		done:           make(chan struct{}),
		ctx:            bridgeCtx,
		cancel:         bridgeCancel,
		chanByID:       make(map[string]string),
		idByChan:       make(map[string]string),
		nickByACI:      make(map[string]string),
		aciByNick:      make(map[string]string),
		realByACI:      make(map[string]string),
		fallbackNicks:  make(map[string]string),
		groupSnapshots: make(map[string]*signalclient.Group),
		history:        newHistoryStore(rc.Signal.HistoryMaxPerChannel),
		lastTyping:     make(map[string]time.Time),
	}

	s.msgLastSentCache, _ = lru.New[string, lastSentEntry](128)
	s.msgMetaCache, _ = lru.New[string, msgMeta](msgMetaCacheSize)

	account := strings.TrimSpace(cred.Login)
	if account == "" {
		account = strings.TrimSpace(rc.Signal.DefaultAccount)
	}

	sc := signalclient.New(signalclient.Credentials{
		StatePath:  resolveStatePath(rc),
		Account:    account,
		Password:   cred.Pass,
		DeviceName: rc.Signal.DeviceName,
	})
	sc.OnConnect = func() {
		s.handleWsConnect(sc, onWsConnect)
	}
	sc.OnDisconnect = func(err error) {
		s.handleWsDisconnect(err, onWsDisconnect)
	}

	setBridgeLogLevels := func(rc *config.RuntimeConfig) {
		applyBridgeLogLevel(ourlog, rc)
		bridge.ApplyClientLogLevels(logger, "signalclient", sc, rc, &rc.Signal.SharedConfig)
	}

	setBridgeLogLevels(rc)
	s.unregisterReloadHook = cfg.RegisterReloadHook(setBridgeLogLevels)

	err := loginFn(sc, bridgeCtx)
	if err != nil {
		s.abortStartup(bridgeCancel)

		return nil, nil, err
	}

	s.sc = sc
	s.snapshotAllGroups()
	s.rebuildNames()

	if s.authExpired.Load() {
		s.abortStartup(bridgeCancel)

		_ = sc.Logout(ctx)

		return nil, nil, s.storedAuthExpiredErr()
	}

	connected := sc.Connected()
	s.connected.Store(connected)

	if connected {
		s.reconnectSyncNeeded.Store(false)
		s.reconnectRefreshGroups.Store(false)
	}

	s.initialLoginDone.Store(true)

	// Re-check after publishing initialLoginDone in case handleAuthExpired ran
	// in the narrow window right before initialLoginDone became true.
	if s.authExpired.Load() {
		s.notifyAuthExpired(s.storedAuthExpiredErr())
	}

	s.goTracked(s.handleSignal)

	if !s.authExpired.Load() && !s.loggedOut.Load() && s.ctx.Err() == nil &&
		s.initialConnectSent.CompareAndSwap(false, true) && onWsConnect != nil {
		go onWsConnect()
	}

	return s, sc, nil
}

func (s *Signal) abortStartup(bridgeCancel context.CancelFunc) {
	s.workerMu.Lock()
	s.loggedOut.Store(true)
	s.workerMu.Unlock()

	if s.unregisterReloadHook != nil {
		s.unregisterReloadHook()
	}

	bridgeCancel()
	s.wg.Wait()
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

func (s *Signal) redactLogs() bool {
	return s != nil && s.cfg.RedactMessageLogsEnabled()
}

func (s *Signal) redactErr(err error) error {
	return config.RedactLogError(s.redactLogs(), err)
}

func (s *Signal) enterWorker() bool {
	s.workerMu.Lock()
	defer s.workerMu.Unlock()

	if s.loggedOut.Load() {
		return false
	}

	s.wg.Add(1)

	return true
}

func (s *Signal) goTracked(fn func()) bool {
	if !s.enterWorker() {
		return false
	}

	go func() {
		defer s.wg.Done()

		fn()
	}()

	return true
}

func (s *Signal) handleWsConnect(sc *signalclient.Client, onWsConnect func()) {
	if !s.prepareWsConnect(sc) {
		return
	}

	if onWsConnect != nil {
		onWsConnect()
	}
}

func (s *Signal) prepareWsConnect(sc *signalclient.Client) bool {
	if !s.enterWorker() {
		return false
	}
	defer s.wg.Done()

	if s.ctx.Err() != nil || s.authExpired.Load() {
		return false
	}

	if !s.initialLoginDone.Load() {
		// Record that Login()'s initial OnConnect was already observed so later
		// silent reconnects are not mistaken for a delayed initial OnConnect.
		s.initialClientConnectSeen.Store(true)

		return false
	}

	isReconnect := s.reconnectSyncNeeded.Swap(false)
	if !isReconnect && s.initialClientConnectSeen.CompareAndSwap(false, true) &&
		!s.initialConnectSent.CompareAndSwap(false, true) {
		s.connected.Store(true)

		return false
	}

	s.initialClientConnectSeen.Store(true)
	s.initialConnectSent.Store(true)
	s.connected.Store(true)

	if isReconnect {
		s.runReconnectSync(sc)
	}

	return !s.loggedOut.Load() && s.ctx.Err() == nil && !s.authExpired.Load() && !s.reconnectSyncNeeded.Load()
}

func (s *Signal) isClientConnected() bool {
	if s.clientConnectedFn != nil {
		return s.clientConnectedFn()
	}

	return s.sc != nil && s.sc.Connected()
}

func (s *Signal) runReconnectSync(sc *signalclient.Client) {
	s.reconnectMu.Lock()
	defer s.reconnectMu.Unlock()

	if s.reconnectSyncHook != nil {
		s.reconnectSyncHook()
	}

	if s.cfg != nil && s.cfg.Current().Signal.ForceSyncOnReconnect {
		s.syncOnReconnect(sc)
	} else if sc != nil && s.reconnectRefreshGroups.Swap(false) {
		sc.RefreshGroups(s.ctx)
	}
}

func (s *Signal) syncOnReconnect(sc *signalclient.Client) {
	if sc != nil {
		sc.SyncContacts(s.ctx)
	}

	renamed, changedUsers := s.rebuildNamesWithDiff()
	s.emitRenamedChannels(renamed, "")
	s.emitUpdatedUsers(changedUsers)

	// Reconcile group changes via RefreshGroups -> EventGroupUpdate rather than
	// overwriting groupSnapshots directly, so offline member/topic/title diffs
	// and group removals are still emitted to IRC.
	if sc != nil && s.reconnectRefreshGroups.Swap(false) {
		sc.RefreshGroups(s.ctx)
	}
}

func (s *Signal) handleWsDisconnect(err error, onWsDisconnect func(error)) {
	if !s.enterWorker() {
		return
	}
	defer s.wg.Done()

	if errors.Is(err, signalclient.ErrAuthExpired) {
		s.handleAuthExpired(err)

		return
	}

	s.connected.Store(false)
	s.reconnectSyncNeeded.Store(true)
	s.reconnectRefreshGroups.Store(true)

	if !s.initialLoginDone.Load() {
		return
	}

	if errors.Is(err, signalclient.ErrRoutineReconnect) {
		err = bridge.WrapRoutineReconnect(err)
	}

	if onWsDisconnect != nil {
		onWsDisconnect(err)
	}
}

func (s *Signal) Protocol() string {
	return protocolName
}

func (s *Signal) handleAuthExpired(err error) {
	if err == nil {
		err = signalclient.ErrAuthExpired
	}

	s.authExpiredErr.CompareAndSwap(nil, &err)
	s.authExpired.Store(true)
	s.connected.Store(false)
	s.attachmentStore().Purge()

	if s.initialLoginDone.Load() {
		s.notifyAuthExpired(s.storedAuthExpiredErr())
	}
}

func (s *Signal) storedAuthExpiredErr() error {
	if ep := s.authExpiredErr.Load(); ep != nil && *ep != nil {
		return *ep
	}

	return signalclient.ErrAuthExpired
}

func (s *Signal) notifyAuthExpired(err error) {
	if s.loggedOut.Load() || s.onWsDisconnect == nil {
		return
	}

	if !s.authNotified.CompareAndSwap(false, true) {
		return
	}

	if err == nil {
		err = signalclient.ErrAuthExpired
	}

	s.onWsDisconnect(bridge.WrapAuthExpired(err))
}

func (s *Signal) Connected() bool {
	return !s.loggedOut.Load() && s.connected.Load() && !s.authExpired.Load() && s.sc != nil && s.sc.Connected()
}

func (s *Signal) Logout(ctx context.Context) error {
	var err error

	s.logoutOnce.Do(func() {
		s.workerMu.Lock()
		s.loggedOut.Store(true)
		s.workerMu.Unlock()

		s.connected.Store(false)

		if s.unregisterReloadHook != nil {
			s.unregisterReloadHook()
		}

		s.sendLogoutEvent(ctx)

		if s.done != nil {
			close(s.done)
		}

		if s.cancel != nil {
			s.cancel()
		}

		s.wg.Wait()

		s.attachmentStore().Purge()

		if s.sc != nil {
			err = s.sc.Logout(ctx)
		}

		s.clearCaches()
	})

	return err
}

func (s *Signal) clearCaches() {
	if s.history != nil {
		s.history.clear()
	}

	if s.msgMetaCache != nil {
		s.msgMetaCache.Purge()
	}

	if s.msgLastSentCache != nil {
		s.msgLastSentCache.Purge()
	}

	s.namesMu.Lock()
	clear(s.chanByID)
	clear(s.idByChan)
	clear(s.nickByACI)
	clear(s.aciByNick)
	clear(s.realByACI)
	clear(s.fallbackNicks)
	clear(s.groupAdmins)
	clear(s.groupSnapshots)
	s.namesMu.Unlock()

	s.typingMu.Lock()
	clear(s.lastTyping)
	s.typingMu.Unlock()
}

func (s *Signal) sendLogoutEvent(ctx context.Context) {
	if s.eventChan == nil {
		return
	}

	timer := time.NewTimer(time.Second)
	defer timer.Stop()

	select {
	case s.eventChan <- &bridge.Event{Type: "logout", Data: &bridge.LogoutEvent{}}:
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (s *Signal) Ping(ctx context.Context, proto ...string) error {
	if s.sc == nil {
		return errors.New("signal: not connected")
	}

	protocol := "ws"
	if len(proto) > 0 && proto[0] != "" {
		protocol = strings.ToLower(proto[0])
	}

	switch protocol {
	case "http", "rest":
		return s.sc.HttpPing(ctx)
	default:
		return s.sc.WsPing(ctx)
	}
}

func (s *Signal) Config() any {
	return s.cfg.Signal()
}

func (s *Signal) BridgeConfig() *config.BridgeConfig {
	return &s.cfg.Signal().Bridge
}

func (s *Signal) FormatterConfig() *config.FormatterConfig {
	return &s.cfg.Signal().Formatter
}

func (s *Signal) SharedConfig() *config.SharedConfig {
	return &s.cfg.Signal().SharedConfig
}

func (s *Signal) UpdateChannels(ctx context.Context) error {
	if s.sc == nil || s.loggedOut.Load() || s.authExpired.Load() {
		return errors.New("signal: not connected")
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	s.sc.SyncContacts(ctx)

	if ctx.Err() != nil {
		return ctx.Err()
	}

	renamed, changedUsers := s.rebuildNamesWithDiff()
	s.emitRenamedChannels(renamed, "")
	s.emitUpdatedUsers(changedUsers)

	s.sc.RefreshGroups(ctx)

	return ctx.Err()
}

func (s *Signal) MsgUser(ctx context.Context, userID, text string) (string, error) {
	return s.sendDM(ctx, userID, "", text)
}

func (s *Signal) MsgUserThread(ctx context.Context, userID, parentID, text string) (string, error) {
	return s.sendDM(ctx, userID, parentID, text)
}

func (s *Signal) MsgUserQuote(ctx context.Context, userID, _, quotedPostID string, _ bool, text string) (string, string, error) {
	msgID, err := s.sendDM(ctx, userID, quotedPostID, text)

	return msgID, quotedPostID, err
}

func (s *Signal) MsgChannel(ctx context.Context, channelID, text string) (string, error) {
	return s.sendGroup(ctx, channelID, "", text)
}

func (s *Signal) MsgChannelThread(ctx context.Context, channelID, parentID, text string) (string, error) {
	return s.sendGroup(ctx, channelID, parentID, text)
}

func (s *Signal) MsgChannelQuote(ctx context.Context, channelID, _, quotedPostID string, _ bool, text string) (string, string, error) {
	msgID, err := s.sendGroup(ctx, channelID, quotedPostID, text)

	return msgID, quotedPostID, err
}

func (s *Signal) sendDM(ctx context.Context, userID, quotePostID, text string) (string, error) {
	if s.sc == nil {
		return "", errors.New("signal: not connected")
	}

	body, _, styles := s.formatOutboundMessage(text, userID, false)
	opts := signalclient.SendOptions{
		TextStyles: styles,
	}

	if quotePostID != "" {
		quote, err := s.buildQuote(userID, quotePostID)
		if err != nil {
			return "", err
		}

		opts.Quote = quote
	}

	ts, err := s.sc.SendDirectMessageWithOptions(ctx, userID, body, opts)
	if err != nil {
		return "", err
	}

	return s.recordSentMessage(userID, false, ts, text, s.NormalizePostID(quotePostID)), nil
}

func (s *Signal) sendGroup(ctx context.Context, channelID, quotePostID, text string) (string, error) {
	if s.sc == nil {
		return "", errors.New("signal: not connected")
	}

	body, mentions, styles := s.formatOutboundMessage(text, channelID, true)
	opts := signalclient.SendOptions{
		Mentions:   mentions,
		TextStyles: styles,
	}

	if quotePostID != "" {
		quote, err := s.buildQuote(channelID, quotePostID)
		if err != nil {
			return "", err
		}

		opts.Quote = quote
	}

	ts, err := s.sc.SendGroupMessageWithOptions(ctx, channelID, body, opts)
	if err != nil {
		return "", err
	}

	return s.recordSentMessage(channelID, true, ts, text, s.NormalizePostID(quotePostID)), nil
}

//nolint:funlen
func (s *Signal) recordSentMessage(convID string, isGroup bool, ts uint64, text, parentID string) string {
	me := s.GetMe()
	authorACI := ""

	if me != nil {
		authorACI = me.User
	}

	id := encodeSignalID(convID, authorACI, ts)
	if id == "" {
		id = strconv.FormatUint(ts, 10)
	}

	expiresAt := s.history.takePendingExpiry(id)
	if expiresAt.IsZero() && isGroup && s.sc != nil {
		if g := s.sc.GetGroup(convID); g != nil && g.DisappearingMessagesDuration > 0 {
			expiresAt = computeMessageExpiry(int64(ts), g.DisappearingMessagesDuration) //nolint:gosec // Unix millisecond timestamps fit in int64.
		}
	}

	s.msgMetaCache.Add(id, msgMeta{
		convID:    convID,
		timestamp: ts,
		authorACI: authorACI,
		isGroup:   isGroup,
		expiresAt: expiresAt,
	})
	s.msgLastSentCache.Add(id, lastSentEntry{text: formatLastSentText(text), expiresAt: expiresAt})

	if me != nil {
		createAt := int64(ts) //nolint:gosec // Unix millisecond timestamps fit in int64.

		var ev *bridge.Event
		if isGroup {
			ev = &bridge.Event{
				Type: eventChannelMessage,
				Data: &bridge.ChannelMessageEvent{
					Text:        text,
					ChannelID:   convID,
					Sender:      me,
					ChannelType: "G",
					MessageID:   id,
					ParentID:    parentID,
					Event:       "posted",
					CreateAt:    createAt,
				},
			}
		} else {
			receiver := s.GetUser(s.ctx, convID)
			ev = &bridge.Event{
				Type: eventDirectMessage,
				Data: &bridge.DirectMessageEvent{
					Text:      text,
					ChannelID: convID,
					Sender:    me,
					Receiver:  receiver,
					MessageID: id,
					ParentID:  parentID,
					Event:     "posted",
					CreateAt:  createAt,
				},
			}
		}

		s.history.add(convID, historyEntry{
			event:     ev,
			msgID:     id,
			parentID:  parentID,
			text:      text,
			authorACI: authorACI,
			timestamp: ts,
			createAt:  createAt,
			expiresAt: expiresAt,
		})
	}

	return id
}

func (s *Signal) buildQuote(convID, rawPostID string) (*signalclient.Quote, error) {
	meta, ok := s.resolvePostMeta(convID, rawPostID)
	if !ok || meta.timestamp == 0 {
		return nil, fmt.Errorf("signal: unknown quoted message ID %q", rawPostID)
	}

	if convID != "" && meta.convID != "" && meta.convID != convID {
		return nil, fmt.Errorf("signal: quoted message %q does not belong to this conversation", rawPostID)
	}

	q := &signalclient.Quote{
		Timestamp: meta.timestamp,
		AuthorACI: meta.authorACI,
	}

	if cached := s.getNonExpiredCachedMessage(meta.convID, meta.authorACI, meta.timestamp); cached != nil {
		q.Text = cached.Text
		q.Mentions = cached.Mentions
		q.TextStyles = cached.TextStyles

		if q.AuthorACI == "" {
			q.AuthorACI = cached.SenderACI
		}
	}

	if q.Text == "" {
		if entry, found := s.history.get(meta.convID, encodeSignalID(meta.convID, meta.authorACI, meta.timestamp)); found {
			q.Text = entry.text
			if q.AuthorACI == "" {
				q.AuthorACI = entry.authorACI
			}
		}
	}

	return q, nil
}

func (s *Signal) getNonExpiredCachedMessage(convID, authorACI string, ts uint64) *signalclient.ChatMessage {
	if s.sc == nil {
		return nil
	}

	cached := s.sc.GetCachedMessage(convID, authorACI, ts)
	if cached == nil {
		return nil
	}

	if exp := computeMessageExpiry(int64(cached.Timestamp), cached.ExpiresInSeconds); !exp.IsZero() && time.Now().After(exp) { //nolint:gosec // Unix millisecond timestamps fit in int64.
		return nil
	}

	return cached
}

func (s *Signal) resolvePostMeta(convID, rawPostID string) (msgMeta, bool) {
	clean := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(rawPostID), "@@"))
	if clean == "" {
		return msgMeta{}, false
	}

	if s.msgMetaCache != nil {
		if meta, ok := s.msgMetaCache.Get(clean); ok {
			if meta.deleted || (!meta.expiresAt.IsZero() && time.Now().After(meta.expiresAt)) {
				return msgMeta{}, false
			}

			return meta, true
		}
	}

	ts, fp, ok := decodeSignalID(clean)
	if !ok {
		return msgMeta{}, false
	}

	resolvedConv, authorACI, isGroup := s.findConvAndAuthorByFingerprint(convID, fp)
	if resolvedConv == "" {
		return msgMeta{}, false
	}

	meta := msgMeta{
		convID:    resolvedConv,
		timestamp: ts,
		authorACI: authorACI,
		isGroup:   isGroup,
	}

	if s.msgMetaCache != nil {
		s.msgMetaCache.Add(clean, meta)
	}

	return meta, true
}

func (s *Signal) findConvAndAuthorByFingerprint(hintConvID string, fp [4]byte) (string, string, bool) {
	if s.sc == nil {
		return "", "", false
	}

	ownACI := ""
	if me := s.sc.Me(); me != nil {
		ownACI = me.ACI
	}

	if hintConvID != "" {
		if g := s.sc.GetGroup(hintConvID); g != nil {
			if author := matchGroupAuthorFingerprint(g, fp); author != "" {
				return g.ID, author, true
			}
		} else if author := matchDMAuthorFingerprint(hintConvID, ownACI, fp); author != "" {
			return hintConvID, author, false
		}
	}

	for _, g := range s.sc.GetGroups() {
		if author := matchGroupAuthorFingerprint(g, fp); author != "" {
			return g.ID, author, true
		}
	}

	for _, u := range s.sc.GetUsers() {
		if author := matchDMAuthorFingerprint(u.ACI, ownACI, fp); author != "" {
			return u.ACI, author, false
		}
	}

	return "", "", false
}

func matchGroupAuthorFingerprint(g *signalclient.Group, fp [4]byte) string {
	for _, member := range g.Members {
		if msgFingerprint(g.ID, member) == fp {
			return member
		}
	}

	return ""
}

func matchDMAuthorFingerprint(peerACI, ownACI string, fp [4]byte) string {
	if msgFingerprint(peerACI, peerACI) == fp {
		return peerACI
	}

	if ownACI != "" && msgFingerprint(peerACI, ownACI) == fp {
		return ownACI
	}

	return ""
}

func (s *Signal) GetMe() *bridge.UserInfo {
	if s.sc == nil {
		return &bridge.UserInfo{Me: true}
	}

	me := s.sc.Me()
	if me == nil {
		return &bridge.UserInfo{Me: true}
	}

	return s.userToBridgeInfo(me)
}

func (s *Signal) GetUsers() []*bridge.UserInfo {
	if s.sc == nil {
		return nil
	}

	users := s.sc.GetUsers()
	out := make([]*bridge.UserInfo, 0, len(users))

	for _, u := range users {
		out = append(out, s.userToBridgeInfo(u))
	}

	return out
}

func (s *Signal) GetUser(_ context.Context, userID string) *bridge.UserInfo {
	if s.sc == nil || userID == "" {
		return nil
	}

	u := s.sc.GetUser(userID)
	if u == nil {
		fallback := shortACI(userID)
		s.recordFallbackNick(userID, fallback)

		return &bridge.UserInfo{
			Nick:     fallback,
			User:     userID,
			Username: userID,
			Host:     ircHost,
			Ghost:    true,
		}
	}

	return s.userToBridgeInfo(u)
}

// UserDetails implements bridge.UserDetailer for WHOIS verification status and phone number.
func (s *Signal) UserDetails(ctx context.Context, userID string) bridge.UserDetails {
	if s.sc == nil || userID == "" {
		return bridge.UserDetails{}
	}

	details := bridge.UserDetails{
		Secure: s.sc.UserVerified(ctx, userID),
	}

	if u := s.sc.RefreshUserProfile(ctx, userID); u != nil {
		details.Phone = u.PhoneNumber
	}

	return details
}

func (s *Signal) GetUserByUsername(ctx context.Context, username string) *bridge.UserInfo {
	if s.sc == nil || username == "" {
		return nil
	}

	if aci := s.aciByIRCNick(username); aci != "" {
		return s.GetUser(ctx, aci)
	}

	if u := s.sc.GetUser(username); u != nil {
		return s.userToBridgeInfo(u)
	}

	return nil
}

func (s *Signal) GetUserCount() int {
	if s.sc == nil {
		return 0
	}

	return s.sc.GetUserCount()
}

// GetAPIStats returns cumulative outbound RPC/API call statistics for Signal.
func (s *Signal) GetAPIStats() bridge.APIStats {
	if s == nil || s.sc == nil {
		return bridge.APIStats{}
	}

	st := s.sc.APIStats()

	return bridge.APIStats{
		Calls:      st.Calls,
		Errors:     st.Errors,
		RateLimits: st.RateLimits,
		TotalMs:    st.TotalMs,
	}
}

func (s *Signal) SearchUsers(_ context.Context, query string) ([]*bridge.UserInfo, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	users := s.GetUsers()
	out := make([]*bridge.UserInfo, 0)

	for _, u := range users {
		if q == "" ||
			strings.Contains(strings.ToLower(u.Nick), q) ||
			strings.Contains(strings.ToLower(u.DisplayName), q) ||
			strings.Contains(strings.ToLower(u.Username), q) {
			out = append(out, u)
		}
	}

	return out, nil
}

func (s *Signal) GetChannels() []*bridge.ChannelInfo {
	if s.sc == nil {
		return nil
	}

	groups := s.sc.GetGroups()
	out := make([]*bridge.ChannelInfo, 0, len(groups))

	for _, g := range groups {
		out = append(out, &bridge.ChannelInfo{
			Name:        s.channelNameByID(g.ID),
			ID:          g.ID,
			Private:     true,
			DisplayName: g.Title,
		})
	}

	return out
}

func (s *Signal) GetChannel(_ context.Context, channelID string) (*bridge.ChannelInfo, error) {
	if s.sc == nil {
		return nil, errors.New("signal: not connected")
	}

	if g := s.sc.GetGroup(channelID); g != nil {
		return &bridge.ChannelInfo{
			Name:        s.channelNameByID(g.ID),
			ID:          g.ID,
			Private:     true,
			DisplayName: g.Title,
		}, nil
	}

	if u := s.sc.GetUser(channelID); u != nil && u.ACI != "" {
		return &bridge.ChannelInfo{
			Name:        u.ACI,
			ID:          u.ACI,
			DM:          true,
			Private:     true,
			DisplayName: s.nickByUserACI(u.ACI),
		}, nil
	}

	if me := s.sc.Me(); me != nil && me.ACI != "" && channelID == me.ACI {
		return &bridge.ChannelInfo{
			Name:        me.ACI,
			ID:          me.ACI,
			DM:          true,
			Private:     true,
			DisplayName: s.nickByUserACI(me.ACI),
		}, nil
	}

	return nil, fmt.Errorf("signal: channel %q not found", channelID)
}

func (s *Signal) GetChannelCount() int {
	if s.sc == nil {
		return 0
	}

	return len(s.sc.GetGroups())
}

func (s *Signal) GetChannelName(_ context.Context, channelID string) string {
	if channelID == "" || strings.HasPrefix(channelID, "&") || strings.HasPrefix(channelID, "#") {
		return channelID
	}

	if s.IsDMChannelName(channelID) {
		return channelID
	}

	return "#" + s.channelNameByID(channelID)
}

func (s *Signal) IsLogExcludedChannelID(channelID string) bool {
	if channelID == "" || s.cfg == nil {
		return false
	}

	brCfg := &s.cfg.Signal().Bridge
	if !brCfg.HasLogExcludeChannels() {
		return false
	}

	s.namesMu.RLock()
	name := s.chanByID[channelID]
	s.namesMu.RUnlock()

	if name == "" {
		return false
	}

	return brCfg.IsLogExcludedChannel("#" + name)
}

func (s *Signal) GetChannelID(_ context.Context, name, _ string) string {
	if name == "" {
		return ""
	}

	if clean, ok := strings.CutPrefix(name, "#"); ok {
		return s.resolveGroupChannelID(clean)
	}

	if s.sc != nil && s.sc.GetGroup(name) != nil {
		return name
	}

	if s.isCanonicalUserACI(name) {
		return name
	}

	if id := s.channelIDByName(name); id != "" {
		return id
	}

	if id := s.resolveDirectChannelID(name); id != "" {
		return id
	}

	return s.aciByIRCNick(name)
}

func (s *Signal) resolveGroupChannelID(clean string) string {
	if clean == "" {
		return ""
	}

	if id := s.channelIDByName(clean); id != "" {
		return id
	}

	if s.sc != nil && s.sc.GetGroup(clean) != nil {
		return clean
	}

	return ""
}

func (s *Signal) resolveDirectChannelID(name string) string {
	if s.sc == nil {
		return ""
	}

	if s.sc.GetGroup(name) != nil {
		return name
	}

	if u := s.sc.GetUser(name); u != nil && u.ACI != "" {
		return u.ACI
	}

	if me := s.sc.Me(); me != nil && me.ACI != "" && name == me.ACI {
		return me.ACI
	}

	return ""
}

func (s *Signal) GetChannelUsers(ctx context.Context, channelID string) ([]*bridge.UserInfo, error) {
	if s.sc == nil {
		return nil, nil
	}

	g := s.sc.GetGroup(channelID)
	if g == nil {
		return nil, nil
	}

	out := make([]*bridge.UserInfo, 0, len(g.Members))
	for _, aci := range g.Members {
		if u := s.GetUser(ctx, aci); u != nil {
			out = append(out, u)
		}
	}

	return out, nil
}

func (s *Signal) cachedGroupAdmin(channelID, userID string) (bool, bool) {
	s.namesMu.RLock()
	defer s.namesMu.RUnlock()

	admins, cached := s.groupAdmins[channelID]
	if !cached {
		return false, false
	}

	_, isAdmin := admins[userID]

	return isAdmin, true
}

func (s *Signal) cachedChannelMember(channelID string) (bool, bool) {
	s.namesMu.RLock()
	defer s.namesMu.RUnlock()

	if s.groupAdmins == nil {
		return false, false
	}

	_, ok := s.chanByID[channelID]

	return ok, true
}

func (s *Signal) ChannelUserPrefix(channelID, userID string) string {
	if isAdmin, cached := s.cachedGroupAdmin(channelID, userID); cached {
		if isAdmin {
			return "@"
		}

		return ""
	}

	if s.sc == nil {
		return ""
	}

	g := s.sc.GetGroup(channelID)
	if g == nil {
		return ""
	}

	if slices.Contains(g.Admins, userID) {
		return "@"
	}

	return ""
}

func (s *Signal) IsChannelMember(channelID string) bool {
	if ok, cached := s.cachedChannelMember(channelID); cached {
		return ok
	}

	if s.sc == nil {
		return false
	}

	return s.sc.GetGroup(channelID) != nil
}

func (s *Signal) GetUserChannels(_ context.Context, userID string) ([]string, error) {
	if s.sc == nil || userID == "" {
		return []string{}, nil
	}

	groupIDs := s.sc.GetUserGroupIDs(userID)
	out := make([]string, 0, len(groupIDs))

	for _, id := range groupIDs {
		out = append(out, s.channelNameByID(id))
	}

	return out, nil
}

func (s *Signal) List(_ context.Context) (map[string]string, error) {
	out := make(map[string]string)
	if s.sc == nil {
		return out, nil
	}

	for _, g := range s.sc.GetGroups() {
		out["#"+s.channelNameByID(g.ID)] = g.Description
	}

	return out, nil
}

func (s *Signal) Join(ctx context.Context, channelName string) (string, string, error) {
	clean := strings.TrimPrefix(channelName, "#")

	id := s.channelIDByName(clean)
	if id == "" {
		return "", "", fmt.Errorf("signal: unknown group %q", channelName)
	}

	return id, s.Topic(ctx, id), nil
}

func (s *Signal) Part(ctx context.Context, channelID string) error {
	if s.cfg.Signal().Bridge.PartFake {
		return nil
	}

	if s.sc == nil {
		return errors.New("signal: not connected")
	}

	s.namesMu.Lock()
	prevSnap, hadSnap := s.groupSnapshots[channelID]
	delete(s.groupSnapshots, channelID)
	s.namesMu.Unlock()

	err := s.sc.LeaveGroup(ctx, channelID)
	if err != nil {
		if hadSnap {
			s.namesMu.Lock()
			if _, exists := s.groupSnapshots[channelID]; !exists {
				s.groupSnapshots[channelID] = prevSnap
			}
			s.namesMu.Unlock()
		}

		return err
	}

	if me := s.GetMe(); me != nil {
		s.sendEvent(&bridge.Event{
			Type: "channel_remove",
			Data: &bridge.ChannelRemoveEvent{
				Remover:   me,
				Removed:   []*bridge.UserInfo{me},
				ChannelID: channelID,
				CreateAt:  time.Now().UnixMilli(),
			},
		})
	}

	renamed, changedUsers := s.rebuildNamesWithDiff()
	s.emitRenamedChannels(renamed, channelID)
	s.emitUpdatedUsers(changedUsers)

	return nil
}

func (s *Signal) Topic(_ context.Context, channelID string) string {
	if s.sc == nil {
		return ""
	}

	if g := s.sc.GetGroup(channelID); g != nil {
		return g.Description
	}

	return ""
}

func (s *Signal) SetTopic(ctx context.Context, channelID, text string) error {
	if s.sc == nil {
		return errors.New("signal: not connected")
	}

	return s.sc.UpdateGroupDescription(ctx, channelID, text)
}

func (s *Signal) Invite(ctx context.Context, channelID, username string) error {
	if s.sc == nil {
		return errors.New("signal: not connected")
	}

	aci := s.resolveUserACI(username)
	if aci == "" {
		return fmt.Errorf("signal: unknown user %q", username)
	}

	return s.sc.InviteToGroup(ctx, channelID, aci)
}

func (s *Signal) Kick(ctx context.Context, channelID, username string) error {
	if s.sc == nil {
		return errors.New("signal: not connected")
	}

	aci := s.resolveUserACI(username)
	if aci == "" {
		return fmt.Errorf("signal: unknown user %q", username)
	}

	return s.sc.RemoveFromGroup(ctx, channelID, aci)
}

func (s *Signal) Nick(_ context.Context, _ string) error {
	return errors.New("signal: changing profile nick is not implemented yet")
}

func (s *Signal) CreateChannel(ctx context.Context, channelName, _ string) (*bridge.ChannelInfo, error) {
	if s.sc == nil {
		return nil, errors.New("signal: not connected")
	}

	title := strings.TrimPrefix(strings.TrimSpace(channelName), "#")
	if title == "" {
		return nil, errors.New("signal: empty group name")
	}

	g, err := s.sc.CreateGroup(ctx, title, "", nil)
	if err != nil {
		return nil, err
	}

	if g == nil {
		return nil, errors.New("signal: group creation returned empty group")
	}

	s.swapGroupSnapshot(g)

	renamed := s.rebuildNames()
	s.emitRenamedChannels(renamed, g.ID)

	return &bridge.ChannelInfo{
		ID:      g.ID,
		Name:    s.channelNameByID(g.ID),
		TeamID:  "signal",
		DM:      false,
		Private: true,
	}, nil
}

func (s *Signal) resolveUserACI(username string) string {
	clean := strings.TrimSpace(username)
	if clean == "" {
		return ""
	}

	if aci := s.aciByIRCNick(clean); aci != "" {
		return aci
	}

	if s.sc != nil {
		if u := s.sc.GetUser(clean); u != nil && u.ACI != "" {
			return u.ACI
		}
	}

	return clean
}

func (s *Signal) swapGroupSnapshot(g *signalclient.Group) *signalclient.Group {
	if g == nil || g.ID == "" {
		return nil
	}

	cp := *g
	cp.Members = append([]string(nil), g.Members...)
	cp.Admins = append([]string(nil), g.Admins...)

	s.namesMu.Lock()
	prev := s.groupSnapshots[g.ID]
	s.groupSnapshots[g.ID] = &cp
	s.namesMu.Unlock()

	return prev
}

func (s *Signal) snapshotAllGroups() {
	if s.sc == nil {
		return
	}

	groups := s.sc.GetGroups()
	snapshots := make(map[string]*signalclient.Group, len(groups))

	for _, g := range groups {
		if g == nil || g.ID == "" {
			continue
		}

		cp := *g
		cp.Members = append([]string(nil), g.Members...)
		cp.Admins = append([]string(nil), g.Admins...)
		snapshots[g.ID] = &cp
	}

	s.namesMu.Lock()
	s.groupSnapshots = snapshots
	s.namesMu.Unlock()
}

func (s *Signal) AddReaction(ctx context.Context, msgID, emoji string) error {
	return s.sendReaction(ctx, msgID, emoji, false)
}

func (s *Signal) RemoveReaction(ctx context.Context, msgID, emoji string) error {
	return s.sendReaction(ctx, msgID, emoji, true)
}

func (s *Signal) sendReaction(ctx context.Context, msgID, emoji string, remove bool) error {
	if s.sc == nil {
		return errors.New("signal: not connected")
	}

	meta, ok := s.resolvePostMeta("", msgID)
	if !ok {
		return fmt.Errorf("signal: unknown message ID %q", msgID)
	}

	if meta.authorACI == "" {
		return fmt.Errorf("signal: unknown target author for message %q", msgID)
	}

	resolvedEmoji := s.resolveReactionEmoji(emoji)

	err := s.sc.SendReaction(ctx, meta.convID, meta.isGroup, meta.authorACI, meta.timestamp, resolvedEmoji, remove)
	if err != nil {
		return err
	}

	if s.cfg.Signal().ShowOwnReactions {
		if me := s.GetMe(); me != nil {
			isSelfNote := !meta.isGroup && me.User != "" && meta.convID == me.User
			s.emitReactionEvent(meta.convID, meta.isGroup, isSelfNote, me, meta.authorACI, meta.timestamp, resolvedEmoji, !remove)
		}
	}

	return nil
}

func (s *Signal) ModifyPost(ctx context.Context, msgID, text string) error {
	if s.sc == nil {
		return errors.New("signal: not connected")
	}

	meta, ok := s.resolvePostMeta("", msgID)
	if !ok {
		return fmt.Errorf("signal: unknown message ID %q", msgID)
	}

	me := s.sc.Me()
	if me == nil || meta.authorACI == "" || meta.authorACI != me.ACI {
		return fmt.Errorf("signal: cannot modify message %q authored by another user", msgID)
	}

	if text == "" {
		err := s.sc.DeleteMessage(ctx, meta.convID, meta.isGroup, meta.timestamp)
		if err != nil {
			return err
		}

		delID := encodeSignalID(meta.convID, meta.authorACI, meta.timestamp)
		if delID == "" {
			delID = strconv.FormatUint(meta.timestamp, 10)
		}

		s.attachmentStore().RevokeMessage(delID)
		s.updateLocalHistory(meta, "", eventPostDeleted)

		return nil
	}

	body, mentions, styles := s.formatOutboundMessage(text, meta.convID, meta.isGroup)
	opts := signalclient.SendOptions{
		Mentions:   mentions,
		TextStyles: styles,
	}

	if cached := s.getNonExpiredCachedMessage(meta.convID, meta.authorACI, meta.timestamp); cached != nil {
		opts.Quote = cached.Quote
	} else if entry, found := s.history.get(meta.convID, encodeSignalID(meta.convID, meta.authorACI, meta.timestamp)); found && entry.parentID != "" {
		q, qErr := s.buildQuote(meta.convID, entry.parentID)
		if qErr == nil {
			opts.Quote = q
		}
	}

	_, err := s.sc.EditMessageWithOptions(ctx, meta.convID, meta.isGroup, meta.timestamp, body, opts)
	if err != nil {
		return err
	}

	s.updateLocalHistory(meta, text, eventPostEdited)

	return nil
}

func (s *Signal) updateLocalHistory(meta msgMeta, text, eventType string) {
	if meta.convID == "" || meta.timestamp == 0 {
		return
	}

	me := s.GetMe()
	if me == nil {
		return
	}

	id := encodeSignalID(meta.convID, meta.authorACI, meta.timestamp)
	if id == "" {
		id = strconv.FormatUint(meta.timestamp, 10)
	}

	parentID := s.lookupParentID(meta, id)
	rawText := text
	suppressLive := s.cfg != nil && s.cfg.Signal().DisableShowOwnModified

	var historyText, liveText, searchText string

	if eventType == eventPostDeleted {
		historyText = s.appendActionSuffix("", eventPostDeleted)
		liveText = historyText

		if !suppressLive {
			liveText = s.appendActionSuffix(s.formatDeleteSummary(meta.convID, id), eventPostDeleted)
		}
	} else {
		liveText = s.appendActionSuffix(rawText, eventType)
		historyText = liveText
		searchText = rawText
	}

	now := time.Now().UnixMilli()
	historyEv := s.buildLocalModifiedEvent(meta, me, id, parentID, historyText, eventType, now)
	liveEv := historyEv

	if liveText != historyText {
		liveEv = s.buildLocalModifiedEvent(meta, me, id, parentID, liveText, eventType, now)
	}

	if s.history != nil {
		s.history.update(meta.convID, historyEntry{
			event:     cloneBridgeEvent(historyEv),
			msgID:     id,
			parentID:  parentID,
			text:      searchText,
			authorACI: meta.authorACI,
			deleted:   eventType == eventPostDeleted,
			timestamp: meta.timestamp,
			createAt:  now,
		})
	}

	s.syncLocalModifiedCaches(id, rawText, eventType)

	if !suppressLive {
		s.sendEvent(liveEv)
	}
}

func (s *Signal) buildLocalModifiedEvent(meta msgMeta, me *bridge.UserInfo, id, parentID, text, eventType string, now int64) *bridge.Event {
	if meta.isGroup {
		return &bridge.Event{
			Type: eventChannelMessage,
			Data: &bridge.ChannelMessageEvent{
				Text:        text,
				ChannelID:   meta.convID,
				Sender:      me,
				ChannelType: "G",
				MessageID:   id,
				ParentID:    parentID,
				Event:       eventType,
				CreateAt:    now,
			},
		}
	}

	receiver := s.GetUser(s.ctx, meta.convID)

	return &bridge.Event{
		Type: eventDirectMessage,
		Data: &bridge.DirectMessageEvent{
			Text:      text,
			ChannelID: meta.convID,
			Sender:    me,
			Receiver:  receiver,
			MessageID: id,
			ParentID:  parentID,
			Event:     eventType,
			CreateAt:  now,
		},
	}
}

func (s *Signal) lookupParentID(meta msgMeta, id string) string {
	if existing, found := s.history.get(meta.convID, id); found && existing.parentID != "" {
		return existing.parentID
	}

	if cached := s.getNonExpiredCachedMessage(meta.convID, meta.authorACI, meta.timestamp); cached != nil && cached.Quote != nil && cached.Quote.Timestamp != 0 {
		return encodeSignalID(meta.convID, cached.Quote.AuthorACI, cached.Quote.Timestamp)
	}

	return ""
}

func (s *Signal) syncLocalModifiedCaches(id, rawText, eventType string) {
	if eventType == eventPostDeleted {
		if s.msgMetaCache != nil {
			s.msgMetaCache.Add(id, msgMeta{deleted: true})
		}

		if s.msgLastSentCache != nil {
			s.msgLastSentCache.Remove(id)
		}

		s.attachmentStore().RevokeMessage(id)

		return
	}

	if eventType == eventPostEdited && s.msgLastSentCache != nil {
		if prev, ok := s.msgLastSentCache.Peek(id); ok {
			s.msgLastSentCache.Add(id, lastSentEntry{
				text:      formatLastSentText(rawText),
				expiresAt: prev.expiresAt,
			})
		}
	}
}

func formatLastSentText(text string) string {
	if body, ok := unwrapCTCPAction(text); ok {
		if body == "" {
			return ""
		}

		return "*" + body + "*"
	}

	return text
}

func (s *Signal) GetPost(ctx context.Context, channelID, postID string) (*bridge.QuotedPost, error) {
	meta, ok := s.resolvePostMeta(channelID, postID)
	if !ok {
		return nil, fmt.Errorf("signal: message %q not found", postID)
	}

	if channelID != "" && meta.convID != "" && meta.convID != channelID {
		return nil, fmt.Errorf("signal: message %q does not belong to this conversation", postID)
	}

	qp := &bridge.QuotedPost{
		ID: encodeSignalID(meta.convID, meta.authorACI, meta.timestamp),
	}

	if cached := s.getNonExpiredCachedMessage(meta.convID, meta.authorACI, meta.timestamp); cached != nil {
		qp.Text = s.formatIncomingBody(cached)
		if cached.SenderACI != "" {
			qp.Author = s.GetUser(ctx, cached.SenderACI)
		}

		if cached.Quote != nil && cached.Quote.Timestamp != 0 {
			qp.ParentID = encodeSignalID(meta.convID, cached.Quote.AuthorACI, cached.Quote.Timestamp)
		}
	}

	if qp.Text == "" || qp.ParentID == "" {
		s.fillQuotedPostFromHistory(ctx, meta.convID, qp)
	}

	if qp.Author == nil && meta.authorACI != "" {
		qp.Author = s.GetUser(ctx, meta.authorACI)
	}

	return qp, nil
}

func (s *Signal) fillQuotedPostFromHistory(ctx context.Context, convID string, qp *bridge.QuotedPost) {
	entry, found := s.history.get(convID, qp.ID)
	if !found {
		return
	}

	if qp.Text == "" {
		qp.Text = entry.text
	}

	if qp.Author == nil && entry.authorACI != "" {
		qp.Author = s.GetUser(ctx, entry.authorACI)
	}

	if qp.ParentID == "" {
		qp.ParentID = entry.parentID
	}
}

func (s *Signal) ResolvePostID(_, rawID string) string {
	return s.NormalizePostID(rawID)
}

func (s *Signal) HasCustomStatus(_ string) bool { return false }
func (s *Signal) IsOnline(_ string) bool        { return true }

func (s *Signal) StatusUser(ctx context.Context, userID string) (string, error) {
	if s.sc == nil || userID == "" {
		return "", nil
	}

	if u := s.sc.RefreshUserProfile(ctx, userID); u != nil {
		if about := u.AboutText(); about != "" {
			return "online (About: " + about + ")", nil
		}
	}

	return "online", nil
}

func (s *Signal) StatusUsers(_ context.Context) (map[string]string, error) {
	return map[string]string{}, nil
}
func (s *Signal) SetStatus(_ context.Context, _ string) error            { return nil }
func (s *Signal) GetLastViewedAt(_ context.Context, _ string) int64      { return 0 }
func (s *Signal) UpdateLastViewed(_ context.Context, _ string)           {}
func (s *Signal) UpdateLastViewedUser(_ context.Context, _ string) error { return nil }

func (s *Signal) GetDMChannelID(_ context.Context, userID string) string {
	return userID
}

func (s *Signal) GetDMChannelName(userID1, userID2 string) string {
	me := s.GetMe()
	if me != nil && userID1 == me.User {
		return userID2
	}

	return userID1
}

func (s *Signal) GetDMUser(ctx context.Context, channelName string) *bridge.UserInfo {
	return s.GetUser(ctx, channelName)
}

func (s *Signal) isCanonicalUserACI(name string) bool {
	if s.sc == nil || name == "" {
		return false
	}

	if me := s.sc.Me(); me != nil && me.ACI == name {
		return true
	}

	u := s.sc.GetUser(name)

	return u != nil && u.ACI == name
}

func (s *Signal) isNonDMChannelTarget(channelName string) bool {
	if channelName == "" || strings.HasPrefix(channelName, "#") || strings.HasPrefix(channelName, "&") {
		return true
	}

	if s.sc != nil && s.sc.GetGroup(channelName) != nil {
		return true
	}

	if s.isCanonicalUserACI(channelName) {
		return false
	}

	return s.channelIDByName(channelName) != ""
}

func (s *Signal) GetDMUserIDs(channelName string) (string, string, bool) {
	me := s.GetMe()
	if me == nil || me.User == "" || s.isNonDMChannelTarget(channelName) {
		return "", "", false
	}

	return me.User, channelName, true
}

func (s *Signal) GetDMOtherUserID(channelName, myUserID string) (string, bool) {
	if s.isNonDMChannelTarget(channelName) {
		return "", false
	}

	if channelName == myUserID {
		return myUserID, true
	}

	return channelName, true
}

func (s *Signal) IsDMChannelName(channelName string) bool {
	if s.sc == nil || s.isNonDMChannelTarget(channelName) {
		return false
	}

	if s.sc.GetUser(channelName) != nil {
		return true
	}

	if me := s.sc.Me(); me != nil && me.ACI != "" && channelName == me.ACI {
		return true
	}

	return s.aciByIRCNick(channelName) != ""
}

func (s *Signal) GetTeamName(_ context.Context, _ string) string { return "" }
func (s *Signal) GetPostsSince(_ context.Context, channelID string, since int64) []*bridge.Event {
	return s.history.getSince(channelID, since)
}

func (s *Signal) GetPosts(_ context.Context, channelID string, limit int) []*bridge.Event {
	return s.history.getRecent(channelID, limit)
}

func (s *Signal) GetPostChannelID(_ context.Context, postID string) string {
	meta, ok := s.resolvePostMeta("", postID)
	if !ok {
		return ""
	}

	return meta.convID
}
func (s *Signal) GetPostSizeLimit() int { return defaultPostSizeLimit }

func (s *Signal) GetPostThread(_ context.Context, postID string) []*bridge.Event {
	return s.history.getThread(s.NormalizePostID(postID))
}

// ReplayHidesHistory reports true because Signal is end-to-end encrypted with no
// server-side history API, so in-memory history cannot replay offline messages.
func (s *Signal) ReplayHidesHistory(_ string) bool {
	return true
}

func (s *Signal) GetReplayEvents(_ context.Context, channelID string, since int64) []*bridge.Event {
	return s.history.getSince(channelID, since)
}

func (s *Signal) SearchPosts(_ context.Context, query string) []*bridge.Event {
	return s.history.search(query)
}

func (s *Signal) GetFilesInfo(_ context.Context, _ []string) []*bridge.File {
	return nil
}

func (s *Signal) GetLastSentMsgs() []string {
	if s.msgLastSentCache == nil {
		return nil
	}

	now := time.Now()
	keys := s.msgLastSentCache.Keys()
	out := make([]string, 0, len(keys))

	for _, k := range keys {
		v, ok := s.msgLastSentCache.Peek(k)
		if !ok {
			continue
		}

		if !v.expiresAt.IsZero() && now.After(v.expiresAt) {
			s.msgLastSentCache.Remove(k)

			continue
		}

		out = append(out, "[@@"+k+"] "+v.text)
	}

	return out
}

func (s *Signal) NormalizePostID(msgID string) string {
	clean := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(msgID), "@@"))
	if _, _, ok := decodeSignalID(clean); ok {
		return clean
	}

	return ""
}

const typingDebounceInterval = 5 * time.Second

func (s *Signal) SendTyping(ctx context.Context, target string) {
	rc := s.cfg.Current()
	if s.sc == nil || target == "" || !rc.EnableTyping || rc.DisableSendTyping {
		return
	}

	convID := s.resolveTypingTarget(ctx, target)
	if convID == "" {
		return
	}

	if me := s.sc.Me(); me != nil && convID == me.ACI {
		return
	}

	now := time.Now()

	s.typingMu.Lock()
	for id, last := range s.lastTyping {
		if now.Sub(last) >= typingDebounceInterval {
			delete(s.lastTyping, id)
		}
	}

	if last, ok := s.lastTyping[convID]; ok && now.Sub(last) < typingDebounceInterval {
		s.typingMu.Unlock()

		return
	}

	s.lastTyping[convID] = now
	s.typingMu.Unlock()

	isGroup := s.sc.GetGroup(convID) != nil

	err := s.sc.SendTyping(ctx, convID, isGroup, true)
	if err != nil {
		logger.Debugf("SendTyping(%s) failed: %v", convID, s.redactErr(err))
	}
}

func (s *Signal) resolveTypingTarget(ctx context.Context, target string) string {
	clean := strings.TrimSpace(target)
	if clean == "" {
		return ""
	}

	switch {
	case strings.HasPrefix(clean, "@@"):
		return s.GetPostChannelID(ctx, clean)
	case strings.HasPrefix(clean, "#"):
		return s.GetChannelID(ctx, clean, "")
	default:
		if s.sc != nil && s.sc.GetGroup(clean) != nil {
			return clean
		}

		if aci := s.aciByIRCNick(clean); aci != "" {
			return aci
		}

		if s.sc != nil {
			if u := s.sc.GetUser(clean); u != nil && u.ACI != "" {
				return u.ACI
			}
		}

		return ""
	}
}
