package whatsapp

import (
	"context"
	"errors"
	"fmt"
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
	"github.com/matterbridge/whatsappclient"
	"github.com/sirupsen/logrus"
)

const (
	protocolName         = "whatsapp"
	ircHost              = "whatsapp.net"
	defaultPostSizeLimit = 4096
	defaultStateSaveFile = "matterircd-whatsapp.db"
	msgMetaCacheSize     = 4096
)

type WhatsApp struct {
	wc                       *whatsappclient.Client
	credentials              bridge.Credentials
	eventChan                chan *bridge.Event
	onWsDisconnect           func(error)
	connected                atomic.Bool
	authExpired              atomic.Bool
	authNotified             atomic.Bool
	authExpiredErr           atomic.Pointer[error]
	loggedOut                atomic.Bool
	initialLoginDone         atomic.Bool
	initialClientConnectSeen atomic.Bool
	initialConnectSent       atomic.Bool
	reconnectSyncNeeded      atomic.Bool
	reconnectRefreshGroups   atomic.Bool

	done              chan struct{}
	logoutOnce        sync.Once
	workerMu          sync.Mutex
	wg                sync.WaitGroup
	reconnectMu       sync.Mutex
	reconnectSyncHook func()

	unregisterReloadHook func()

	msgLastSentCache *lru.Cache[string, lastSentEntry]
	msgMetaCache     *lru.Cache[string, msgMeta]
	history          *historyStore

	typingMu   sync.Mutex
	lastTyping map[string]time.Time

	namesMu        sync.RWMutex
	chanByID       map[string]string
	idByChan       map[string]string
	nickByJID      map[string]string
	jidByNick      map[string]string
	realByJID      map[string]string
	identByJID     map[string]string
	fallbackNicks  map[string]string
	groupAdmins    map[string]map[string]struct{}
	groupSnapshots map[string]*whatsappclient.Group

	cfg *config.Config

	//nolint:containedctx // Tied to bridge lifecycle, matching bridge/mattermost and bridge/signal.
	ctx    context.Context
	cancel context.CancelFunc

	attachmentsOnce            sync.Once
	attachments                *bridge.AttachmentStore[whatsappclient.Attachment]
	clientConnectedFn          func() bool
	downloadAttachmentFn       func(context.Context, whatsappclient.Attachment) ([]byte, error)
	isAttachmentDownloadableFn func(whatsappclient.Attachment) bool
	getCachedMessageFn         func(convID, waMsgID string) *whatsappclient.ChatMessage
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
		logger = l.WithFields(logrus.Fields{"prefix": "bridge/whatsapp"})
	})

	ourlog := logger.Logger
	applyBridgeLogLevel(ourlog, rc)

	return ourlog
}

func resolveStatePath(rc *config.RuntimeConfig) string {
	if p := strings.TrimSpace(rc.WhatsApp.StateSaveFile); p != "" {
		return p
	}

	return defaultStateSaveFile
}

// Link performs secondary-device QR provisioning for WhatsApp, persists the
// linked device to StateSaveFile, and returns the linked user and generated
// login password.
func Link(
	ctx context.Context,
	cfg *config.Config,
	deviceName string,
	onLinkPrompt func(string),
) (*whatsappclient.User, string, error) {
	rc := cfg.Current()
	initLogger(rc)

	name := strings.TrimSpace(deviceName)
	if name == "" {
		name = strings.TrimSpace(rc.WhatsApp.DeviceName)
	}

	wc := whatsappclient.New(whatsappclient.Credentials{
		StatePath:  resolveStatePath(rc),
		DeviceName: name,
	})
	bridge.ApplyClientLogLevels(logger, "whatsappclient", wc, rc, &rc.WhatsApp.SharedConfig)
	wc.OnLinkPrompt = onLinkPrompt

	return wc.Link(ctx, name)
}

// LinkWithPhone performs secondary-device pairing using an 8-digit phone-number
// linking code for WhatsApp, persists the linked device to StateSaveFile, and
// returns the linked user and generated login password.
func LinkWithPhone(
	ctx context.Context,
	cfg *config.Config,
	phoneNumber, deviceName string,
	onPairCode func(string),
) (*whatsappclient.User, string, error) {
	rc := cfg.Current()
	initLogger(rc)

	name := strings.TrimSpace(deviceName)
	if name == "" {
		name = strings.TrimSpace(rc.WhatsApp.DeviceName)
	}

	wc := whatsappclient.New(whatsappclient.Credentials{
		StatePath:  resolveStatePath(rc),
		DeviceName: name,
	})
	bridge.ApplyClientLogLevels(logger, "whatsappclient", wc, rc, &rc.WhatsApp.SharedConfig)
	wc.OnPairCode = onPairCode

	return wc.LinkWithPhone(ctx, phoneNumber, name)
}

// New logs in to WhatsApp using the linked device in StateSaveFile and returns
// a bridge.Bridger plus the underlying whatsappclient.Client.
func New(
	ctx context.Context,
	cfg *config.Config,
	cred bridge.Credentials,
	eventChan chan *bridge.Event,
	onWsConnect func(),
	onWsDisconnect func(error),
) (bridge.Bridger, *whatsappclient.Client, error) {
	return newWithLogin(
		ctx,
		cfg,
		cred,
		eventChan,
		onWsConnect,
		onWsDisconnect,
		func(wc *whatsappclient.Client, loginCtx context.Context) error {
			return wc.Login(loginCtx)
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
	loginFn func(*whatsappclient.Client, context.Context) error,
) (bridge.Bridger, *whatsappclient.Client, error) {
	rc := cfg.Current()
	ourlog := initLogger(rc)

	bridgeCtx, bridgeCancel := context.WithCancel(ctx)

	w := &WhatsApp{
		credentials:    cred,
		eventChan:      eventChan,
		onWsDisconnect: onWsDisconnect,
		cfg:            cfg,
		done:           make(chan struct{}),
		ctx:            bridgeCtx,
		cancel:         bridgeCancel,
		chanByID:       make(map[string]string),
		idByChan:       make(map[string]string),
		nickByJID:      make(map[string]string),
		jidByNick:      make(map[string]string),
		realByJID:      make(map[string]string),
		identByJID:     make(map[string]string),
		fallbackNicks:  make(map[string]string),
		groupSnapshots: make(map[string]*whatsappclient.Group),
		history:        newHistoryStore(rc.WhatsApp.HistoryMaxPerChannel),
		lastTyping:     make(map[string]time.Time),
	}

	w.msgLastSentCache, _ = lru.New[string, lastSentEntry](128)
	w.msgMetaCache, _ = lru.New[string, msgMeta](msgMetaCacheSize)

	account := strings.TrimSpace(cred.Login)
	if account == "" {
		account = strings.TrimSpace(rc.WhatsApp.DefaultAccount)
	}

	wc := whatsappclient.New(whatsappclient.Credentials{
		StatePath:  resolveStatePath(rc),
		Account:    account,
		Password:   cred.Pass,
		DeviceName: rc.WhatsApp.DeviceName,
	})
	wc.SetEnablePresence(rc.EnableTyping)
	wc.OnConnect = func() {
		w.handleWsConnect(wc, onWsConnect)
	}
	wc.OnDisconnect = func(err error) {
		w.handleWsDisconnect(err, onWsDisconnect)
	}

	var lastEnableTyping atomic.Bool
	lastEnableTyping.Store(rc.EnableTyping)

	setBridgeLogLevels := func(newRC *config.RuntimeConfig) {
		applyBridgeLogLevel(ourlog, newRC)
		bridge.ApplyClientLogLevels(logger, "whatsappclient", wc, newRC, &newRC.WhatsApp.SharedConfig)

		if lastEnableTyping.Swap(newRC.EnableTyping) != newRC.EnableTyping {
			wc.SetEnablePresence(newRC.EnableTyping)

			if wc.Connected() {
				enable := newRC.EnableTyping

				w.goTracked(func() {
					err := wc.SendPresence(w.ctx, enable)
					if err != nil {
						logger.Debugf("SendPresence(%v) on config reload failed: %v", enable, w.redactErr(err))
					}
				})
			}
		}
	}

	setBridgeLogLevels(rc)
	w.unregisterReloadHook = cfg.RegisterReloadHook(setBridgeLogLevels)

	err := loginFn(wc, bridgeCtx)
	if err != nil {
		w.abortStartup(bridgeCancel)

		return nil, nil, wrapFatalWhatsAppError(err)
	}

	w.wc = wc
	w.snapshotAllGroups()
	w.rebuildNames()

	if w.authExpired.Load() {
		w.abortStartup(bridgeCancel)

		_ = wc.Logout(ctx)

		return nil, nil, bridge.WrapAuthExpired(w.storedAuthExpiredErr())
	}

	connected := wc.Connected()
	w.connected.Store(connected)

	if connected {
		w.reconnectSyncNeeded.Store(false)
		w.reconnectRefreshGroups.Store(false)
	}

	w.initialLoginDone.Store(true)

	// Re-check after publishing initialLoginDone in case handleAuthExpired ran
	// in the narrow window right before initialLoginDone became true.
	if w.authExpired.Load() {
		w.notifyAuthExpired(w.storedAuthExpiredErr())
	}

	w.goTracked(w.handleWhatsApp)

	if !w.authExpired.Load() && !w.loggedOut.Load() && w.ctx.Err() == nil &&
		w.initialConnectSent.CompareAndSwap(false, true) && onWsConnect != nil {
		go onWsConnect()
	}

	return w, wc, nil
}

func wrapFatalWhatsAppError(err error) error {
	if errors.Is(err, whatsappclient.ErrAuthExpired) || errors.Is(err, whatsappclient.ErrClientOutdated) {
		return bridge.WrapAuthExpired(err)
	}

	return err
}

func (w *WhatsApp) abortStartup(bridgeCancel context.CancelFunc) {
	w.workerMu.Lock()
	w.loggedOut.Store(true)
	w.workerMu.Unlock()

	if w.unregisterReloadHook != nil {
		w.unregisterReloadHook()
	}

	bridgeCancel()
	w.wg.Wait()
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

func (w *WhatsApp) redactLogs() bool {
	return w != nil && w.cfg.RedactMessageLogsEnabled()
}

func (w *WhatsApp) redactErr(err error) error {
	return config.RedactLogError(w.redactLogs(), err)
}

func (w *WhatsApp) enterWorker() bool {
	w.workerMu.Lock()
	defer w.workerMu.Unlock()

	if w.loggedOut.Load() {
		return false
	}

	w.wg.Add(1)

	return true
}

func (w *WhatsApp) goTracked(fn func()) bool {
	if !w.enterWorker() {
		return false
	}

	go func() {
		defer w.wg.Done()

		fn()
	}()

	return true
}

func (w *WhatsApp) handleWsConnect(wc *whatsappclient.Client, onWsConnect func()) {
	if !w.prepareWsConnect(wc) {
		return
	}

	if onWsConnect != nil {
		onWsConnect()
	}
}

func (w *WhatsApp) prepareWsConnect(wc *whatsappclient.Client) bool {
	if !w.enterWorker() {
		return false
	}
	defer w.wg.Done()

	if w.ctx.Err() != nil || w.authExpired.Load() {
		return false
	}

	if !w.initialLoginDone.Load() {
		// Record that Login()'s initial OnConnect was already observed so later
		// silent reconnects (e.g. WhatsApp stream error 515) are not mistaken
		// for a delayed initial OnConnect.
		w.initialClientConnectSeen.Store(true)

		return false
	}

	isReconnect := w.reconnectSyncNeeded.Swap(false)
	if !isReconnect && w.initialClientConnectSeen.CompareAndSwap(false, true) &&
		!w.initialConnectSent.CompareAndSwap(false, true) {
		w.connected.Store(true)

		return false
	}

	w.initialClientConnectSeen.Store(true)
	w.initialConnectSent.Store(true)
	w.connected.Store(true)

	if isReconnect {
		w.runReconnectSync(wc)
	}

	return !w.loggedOut.Load() && w.ctx.Err() == nil && !w.authExpired.Load() && !w.reconnectSyncNeeded.Load()
}

func (w *WhatsApp) runReconnectSync(wc *whatsappclient.Client) {
	w.reconnectMu.Lock()
	defer w.reconnectMu.Unlock()

	if w.reconnectSyncHook != nil {
		w.reconnectSyncHook()
	}

	w.syncOnReconnect(wc)
}

func (w *WhatsApp) syncOnReconnect(wc *whatsappclient.Client) {
	if w.cfg != nil && w.cfg.Current().WhatsApp.ForceSyncOnReconnect {
		if wc != nil {
			wc.SyncContacts(w.ctx)
		}

		renamed, changedUsers := w.rebuildNamesWithDiff()
		w.emitRenamedChannels(renamed, "")
		w.emitUpdatedUsers(changedUsers)
	}

	if wc != nil && w.reconnectRefreshGroups.Swap(false) {
		wc.RefreshGroups(w.ctx)
	}
}

func (w *WhatsApp) handleWsDisconnect(err error, onWsDisconnect func(error)) {
	if !w.enterWorker() {
		return
	}
	defer w.wg.Done()

	if errors.Is(err, whatsappclient.ErrAuthExpired) || errors.Is(err, whatsappclient.ErrClientOutdated) {
		w.handleAuthExpired(err)

		return
	}

	w.connected.Store(false)
	w.reconnectSyncNeeded.Store(true)
	w.reconnectRefreshGroups.Store(true)

	if !w.initialLoginDone.Load() {
		return
	}

	if onWsDisconnect != nil {
		onWsDisconnect(err)
	}
}

func (w *WhatsApp) Protocol() string {
	return protocolName
}

func (w *WhatsApp) handleAuthExpired(err error) {
	if err != nil {
		w.authExpiredErr.CompareAndSwap(nil, &err)
	}

	w.authExpired.Store(true)
	w.connected.Store(false)
	w.attachmentStore().Purge()

	if w.initialLoginDone.Load() {
		w.notifyAuthExpired(err)
	}
}

func (w *WhatsApp) storedAuthExpiredErr() error {
	if p := w.authExpiredErr.Load(); p != nil && *p != nil {
		return *p
	}

	return whatsappclient.ErrAuthExpired
}

func (w *WhatsApp) notifyAuthExpired(err error) {
	if w.loggedOut.Load() || w.onWsDisconnect == nil {
		return
	}

	if !w.authNotified.CompareAndSwap(false, true) {
		return
	}

	if err == nil {
		err = whatsappclient.ErrAuthExpired
	}

	w.onWsDisconnect(bridge.WrapAuthExpired(err))
}

func (w *WhatsApp) isClientConnected() bool {
	if w.clientConnectedFn != nil {
		return w.clientConnectedFn()
	}

	return w.wc != nil && w.wc.Connected()
}

func (w *WhatsApp) Connected() bool {
	return !w.loggedOut.Load() && w.connected.Load() && !w.authExpired.Load() && w.isClientConnected()
}

func (w *WhatsApp) Logout(ctx context.Context) error {
	var err error

	w.logoutOnce.Do(func() {
		w.workerMu.Lock()
		w.loggedOut.Store(true)
		w.workerMu.Unlock()

		w.connected.Store(false)

		if w.unregisterReloadHook != nil {
			w.unregisterReloadHook()
		}

		w.sendLogoutEvent(ctx)

		if w.done != nil {
			close(w.done)
		}

		if w.cancel != nil {
			w.cancel()
		}

		w.wg.Wait()

		w.attachmentStore().Purge()

		if w.wc != nil {
			err = w.wc.Logout(ctx)
		}

		w.clearCaches()
	})

	return err
}

func (w *WhatsApp) sendLogoutEvent(ctx context.Context) {
	if w.eventChan == nil {
		return
	}

	timer := time.NewTimer(time.Second)
	defer timer.Stop()

	select {
	case w.eventChan <- &bridge.Event{Type: "logout", Data: &bridge.LogoutEvent{}}:
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (w *WhatsApp) clearCaches() {
	if w.history != nil {
		w.history.clear()
	}

	if w.msgMetaCache != nil {
		w.msgMetaCache.Purge()
	}

	if w.msgLastSentCache != nil {
		w.msgLastSentCache.Purge()
	}

	w.namesMu.Lock()
	clear(w.chanByID)
	clear(w.idByChan)
	clear(w.nickByJID)
	clear(w.jidByNick)
	clear(w.realByJID)
	clear(w.identByJID)
	clear(w.fallbackNicks)
	clear(w.groupAdmins)
	clear(w.groupSnapshots)
	w.namesMu.Unlock()

	w.typingMu.Lock()
	clear(w.lastTyping)
	w.typingMu.Unlock()
}

func (w *WhatsApp) Ping(ctx context.Context, _ ...string) error {
	if w.wc == nil {
		return errors.New("whatsapp: not connected")
	}

	return w.wc.Ping(ctx)
}

func (w *WhatsApp) Config() any {
	return w.cfg.WhatsApp()
}

func (w *WhatsApp) BridgeConfig() *config.BridgeConfig {
	return &w.cfg.WhatsApp().Bridge
}

func (w *WhatsApp) FormatterConfig() *config.FormatterConfig {
	return &w.cfg.WhatsApp().Formatter
}

func (w *WhatsApp) SharedConfig() *config.SharedConfig {
	return &w.cfg.WhatsApp().SharedConfig
}

func (w *WhatsApp) UpdateChannels(ctx context.Context) error {
	if w.wc == nil {
		return nil
	}

	w.wc.SyncContacts(ctx)

	renamed, changedUsers := w.rebuildNamesWithDiff()
	w.emitRenamedChannels(renamed, "")
	w.emitUpdatedUsers(changedUsers)

	w.wc.RefreshGroups(ctx)

	return nil
}

func (w *WhatsApp) MsgUser(ctx context.Context, userID, text string) (string, error) {
	return w.sendDM(ctx, userID, "", text)
}

func (w *WhatsApp) MsgUserThread(ctx context.Context, userID, parentID, text string) (string, error) {
	return w.sendDM(ctx, userID, parentID, text)
}

func (w *WhatsApp) MsgUserQuote(ctx context.Context, userID, _, quotedPostID string, _ bool, text string) (string, string, error) {
	msgID, err := w.sendDM(ctx, userID, quotedPostID, text)

	return msgID, quotedPostID, err
}

func (w *WhatsApp) MsgChannel(ctx context.Context, channelID, text string) (string, error) {
	return w.sendGroup(ctx, channelID, "", text)
}

func (w *WhatsApp) MsgChannelThread(ctx context.Context, channelID, parentID, text string) (string, error) {
	return w.sendGroup(ctx, channelID, parentID, text)
}

func (w *WhatsApp) MsgChannelQuote(ctx context.Context, channelID, _, quotedPostID string, _ bool, text string) (string, string, error) {
	msgID, err := w.sendGroup(ctx, channelID, quotedPostID, text)

	return msgID, quotedPostID, err
}

func (w *WhatsApp) sendDM(ctx context.Context, userID, quotePostID, text string) (string, error) {
	if w.wc == nil {
		return "", errors.New("whatsapp: not connected")
	}

	targetJID := w.resolveUserJID(userID)
	if targetJID == "" {
		return "", fmt.Errorf("whatsapp: unknown user %q", userID)
	}

	body, _ := w.formatOutboundMessage(text, targetJID, false)
	opts := whatsappclient.SendOptions{}

	if quotePostID != "" {
		quote, err := w.buildQuote(targetJID, quotePostID)
		if err != nil {
			return "", err
		}

		opts.Quote = quote
	}

	post, err := w.wc.SendDirectMessageWithOptions(ctx, targetJID, body, opts)
	if err != nil {
		return "", err
	}

	return w.recordSentMessage(post, targetJID, false, text, w.NormalizePostID(quotePostID)), nil
}

func (w *WhatsApp) sendGroup(ctx context.Context, channelID, quotePostID, text string) (string, error) {
	if w.wc == nil {
		return "", errors.New("whatsapp: not connected")
	}

	if w.IsDMChannelName(channelID) {
		return w.sendDM(ctx, channelID, quotePostID, text)
	}

	body, mentions := w.formatOutboundMessage(text, channelID, true)
	opts := whatsappclient.SendOptions{
		Mentions: mentions,
	}

	if quotePostID != "" {
		quote, err := w.buildQuote(channelID, quotePostID)
		if err != nil {
			return "", err
		}

		opts.Quote = quote
	}

	post, err := w.wc.SendGroupMessageWithOptions(ctx, channelID, body, opts)
	if err != nil {
		return "", err
	}

	return w.recordSentMessage(post, channelID, true, text, w.NormalizePostID(quotePostID)), nil
}

//nolint:funlen
func (w *WhatsApp) recordSentMessage(post *whatsappclient.ChatMessage, fallbackConvID string, isGroup bool, text, parentID string) string {
	if post == nil || post.ID == "" {
		return ""
	}

	convID := post.ConvID
	if convID == "" {
		convID = fallbackConvID
	}

	me := w.GetMe()

	authorJID := post.SenderJID
	if authorJID == "" && me != nil {
		authorJID = me.User
	}

	id := encodeWhatsAppID(convID, post.ID)
	if id == "" {
		id = post.ID
	}

	createAt := normalizeTimestampMillis(post.Timestamp)

	expiresIn := post.ExpiresInSeconds
	if expiresIn == 0 && isGroup && w.wc != nil {
		if g := w.wc.GetGroup(convID); g != nil {
			expiresIn = g.DisappearingTimer
		}
	}

	expiresAt := computeMessageExpiry(createAt, expiresIn)

	w.msgMetaCache.Add(id, msgMeta{
		convID:    convID,
		waMsgID:   post.ID,
		authorJID: authorJID,
		isGroup:   isGroup,
		expiresAt: expiresAt,
	})
	w.msgLastSentCache.Add(id, lastSentEntry{
		text:      formatLastSentText(text),
		expiresAt: expiresAt,
	})

	if me != nil {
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
			receiver := w.GetUser(w.ctx, convID)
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

		w.history.add(convID, historyEntry{
			event:     ev,
			msgID:     id,
			waMsgID:   post.ID,
			parentID:  parentID,
			text:      text,
			authorJID: authorJID,
			isGroup:   isGroup,
			createAt:  createAt,
			expiresAt: expiresAt,
		})
	}

	return id
}

func (w *WhatsApp) buildQuote(convID, rawPostID string) (*whatsappclient.Quote, error) {
	meta, ok := w.resolvePostMeta(rawPostID)
	if !ok || meta.waMsgID == "" {
		return nil, fmt.Errorf("whatsapp: unknown quoted message ID %q", rawPostID)
	}

	if convID != "" && meta.convID != "" && meta.convID != convID {
		return nil, fmt.Errorf("whatsapp: quoted message %q does not belong to this conversation", rawPostID)
	}

	q := &whatsappclient.Quote{
		ID:        meta.waMsgID,
		AuthorJID: meta.authorJID,
	}

	if cached := w.getNonExpiredCachedMessage(meta.convID, meta.waMsgID); cached != nil {
		q.Text = cached.Text
		if q.AuthorJID == "" {
			q.AuthorJID = cached.SenderJID
		}
	}

	if q.Text == "" {
		if entry, found := w.history.get(meta.convID, encodeWhatsAppID(meta.convID, meta.waMsgID)); found {
			q.Text = entry.text
			if q.AuthorJID == "" {
				q.AuthorJID = entry.authorJID
			}
		}
	}

	return q, nil
}

func (w *WhatsApp) getNonExpiredCachedMessage(convID, waMsgID string) *whatsappclient.ChatMessage {
	if w.wc == nil {
		return nil
	}

	cached := w.wc.GetCachedMessage(convID, waMsgID)
	if cached == nil {
		return nil
	}

	if exp := computeMessageExpiry(cached.Timestamp, cached.ExpiresInSeconds); !exp.IsZero() && time.Now().After(exp) {
		return nil
	}

	return cached
}

func (w *WhatsApp) resolvePostMeta(rawPostID string) (msgMeta, bool) {
	clean := cleanWhatsAppID(rawPostID)
	if clean == "" {
		return msgMeta{}, false
	}

	if w.msgMetaCache != nil {
		if meta, ok := w.msgMetaCache.Get(clean); ok {
			if !meta.expiresAt.IsZero() && time.Now().After(meta.expiresAt) {
				w.msgMetaCache.Remove(clean)

				return msgMeta{}, false
			}

			return meta, true
		}
	}

	if meta, ok := w.history.findMetaByID(clean); ok {
		if w.msgMetaCache != nil {
			w.msgMetaCache.Add(clean, meta)
		}

		return meta, true
	}

	return msgMeta{}, false
}

func (w *WhatsApp) GetMe() *bridge.UserInfo {
	if w.wc == nil {
		return &bridge.UserInfo{Me: true}
	}

	me := w.wc.Me()
	if me == nil {
		return &bridge.UserInfo{Me: true}
	}

	return w.userToBridgeInfo(me)
}

func (w *WhatsApp) GetUsers() []*bridge.UserInfo {
	if w.wc == nil {
		return nil
	}

	users := w.wc.GetUsers()
	out := make([]*bridge.UserInfo, 0, len(users))

	for _, u := range users {
		out = append(out, w.userToBridgeInfo(u))
	}

	return out
}

func (w *WhatsApp) GetUser(_ context.Context, userID string) *bridge.UserInfo {
	if w.wc == nil || userID == "" {
		return nil
	}

	u := w.wc.GetUser(userID)
	if u == nil {
		fallback := shortJID(userID)
		w.recordFallbackNick(userID, fallback)

		return &bridge.UserInfo{
			Nick:     fallback,
			User:     userID,
			Ident:    jidIdentFallback(userID),
			Username: userID,
			Host:     ircHost,
			Ghost:    true,
		}
	}

	return w.userToBridgeInfo(u)
}

// UserDetails implements bridge.UserDetailer for WHOIS profile photo, phone number, and bot status.
func (w *WhatsApp) UserDetails(ctx context.Context, userID string) bridge.UserDetails {
	if w.wc == nil || userID == "" {
		return bridge.UserDetails{}
	}

	details := bridge.UserDetails{
		Photo: w.wc.GetUserAvatarURL(ctx, userID),
		IsBot: whatsappclient.IsBotJID(userID),
	}

	if u := w.wc.RefreshUserInfo(ctx, userID); u != nil {
		if u.IsBot() {
			details.IsBot = true
		}

		if !details.IsBot {
			details.Phone = u.PhoneNumber
		}
	}

	return details
}

func (w *WhatsApp) GetUserByUsername(ctx context.Context, username string) *bridge.UserInfo {
	if w.wc == nil || username == "" {
		return nil
	}

	if jid := w.jidByIRCNick(username); jid != "" {
		return w.GetUser(ctx, jid)
	}

	if u := w.wc.GetUser(username); u != nil {
		return w.userToBridgeInfo(u)
	}

	return nil
}

func (w *WhatsApp) GetUserCount() int {
	if w.wc == nil {
		return 0
	}

	return w.wc.GetUserCount()
}

// GetAPIStats returns cumulative outbound RPC/API call statistics for WhatsApp.
func (w *WhatsApp) GetAPIStats() bridge.APIStats {
	if w == nil || w.wc == nil {
		return bridge.APIStats{}
	}

	st := w.wc.APIStats()

	return bridge.APIStats{
		Calls:      st.Calls,
		Errors:     st.Errors,
		RateLimits: st.RateLimits,
		TotalMs:    st.TotalMs,
	}
}

func (w *WhatsApp) SearchUsers(_ context.Context, query string) ([]*bridge.UserInfo, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	users := w.GetUsers()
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

func (w *WhatsApp) GetChannels() []*bridge.ChannelInfo {
	if w.wc == nil {
		return nil
	}

	groups := w.wc.GetGroups()
	out := make([]*bridge.ChannelInfo, 0, len(groups))

	for _, g := range groups {
		out = append(out, &bridge.ChannelInfo{
			Name:        w.channelNameByID(g.ID),
			ID:          g.ID,
			Private:     true,
			DisplayName: g.Title,
		})
	}

	return out
}

func (w *WhatsApp) GetChannel(_ context.Context, channelID string) (*bridge.ChannelInfo, error) {
	if w.wc == nil {
		return nil, errors.New("whatsapp: not connected")
	}

	if g := w.wc.GetGroup(channelID); g != nil {
		return &bridge.ChannelInfo{
			Name:        w.channelNameByID(g.ID),
			ID:          g.ID,
			Private:     true,
			DisplayName: g.Title,
		}, nil
	}

	if u := w.wc.GetUser(channelID); u != nil && u.JID != "" {
		return &bridge.ChannelInfo{
			Name:        u.JID,
			ID:          u.JID,
			DM:          true,
			Private:     true,
			DisplayName: w.nickByUserJID(u.JID),
		}, nil
	}

	if me := w.wc.Me(); me != nil && me.JID != "" && channelID == me.JID {
		return &bridge.ChannelInfo{
			Name:        me.JID,
			ID:          me.JID,
			DM:          true,
			Private:     true,
			DisplayName: w.nickByUserJID(me.JID),
		}, nil
	}

	if isWhatsAppUserJID(channelID) {
		return &bridge.ChannelInfo{
			Name:        channelID,
			ID:          channelID,
			DM:          true,
			Private:     true,
			DisplayName: w.nickByUserJID(channelID),
		}, nil
	}

	return nil, fmt.Errorf("whatsapp: channel %q not found", channelID)
}

func (w *WhatsApp) GetChannelCount() int {
	if w.wc == nil {
		return 0
	}

	return len(w.wc.GetGroups())
}

func (w *WhatsApp) GetChannelName(_ context.Context, channelID string) string {
	if channelID == "" || strings.HasPrefix(channelID, "&") || strings.HasPrefix(channelID, "#") {
		return channelID
	}

	if w.IsDMChannelName(channelID) {
		return channelID
	}

	return "#" + w.channelNameByID(channelID)
}

func (w *WhatsApp) IsLogExcludedChannelID(channelID string) bool {
	if channelID == "" || w.cfg == nil {
		return false
	}

	brCfg := &w.cfg.WhatsApp().Bridge
	if !brCfg.HasLogExcludeChannels() {
		return false
	}

	w.namesMu.RLock()
	name := w.chanByID[channelID]
	w.namesMu.RUnlock()

	if name == "" {
		return false
	}

	return brCfg.IsLogExcludedChannel("#" + name)
}

func (w *WhatsApp) GetChannelID(_ context.Context, name, _ string) string {
	if name == "" {
		return ""
	}

	if clean, ok := strings.CutPrefix(name, "#"); ok {
		return w.resolveGroupChannelID(clean)
	}

	if id := w.resolveDirectChannelID(name); id != "" {
		return id
	}

	if id := w.channelIDByName(name); id != "" {
		return id
	}

	return w.jidByIRCNick(name)
}

func (w *WhatsApp) resolveGroupChannelID(clean string) string {
	if clean == "" {
		return ""
	}

	if id := w.channelIDByName(clean); id != "" {
		return id
	}

	if w.wc != nil && w.wc.GetGroup(clean) != nil {
		return clean
	}

	return ""
}

func (w *WhatsApp) resolveDirectChannelID(name string) string {
	if w.wc == nil {
		return ""
	}

	if w.wc.GetGroup(name) != nil {
		return name
	}

	if u := w.wc.GetUser(name); u != nil && u.JID != "" {
		return u.JID
	}

	if me := w.wc.Me(); me != nil && me.JID != "" && name == me.JID {
		return me.JID
	}

	if isWhatsAppUserJID(name) {
		return name
	}

	return ""
}

func (w *WhatsApp) GetChannelUsers(ctx context.Context, channelID string) ([]*bridge.UserInfo, error) {
	if w.wc == nil {
		return nil, nil
	}

	g := w.wc.GetGroup(channelID)
	if g == nil {
		return nil, nil
	}

	out := make([]*bridge.UserInfo, 0, len(g.Members))
	for _, jid := range g.Members {
		if u := w.GetUser(ctx, jid); u != nil {
			out = append(out, u)
		}
	}

	return out, nil
}

func (w *WhatsApp) cachedGroupAdmin(channelID, userID string) (bool, bool) {
	w.namesMu.RLock()
	defer w.namesMu.RUnlock()

	admins, cached := w.groupAdmins[channelID]
	if !cached {
		return false, false
	}

	_, isAdmin := admins[userID]

	return isAdmin, true
}

func (w *WhatsApp) cachedChannelMember(channelID string) (bool, bool) {
	w.namesMu.RLock()
	defer w.namesMu.RUnlock()

	if w.groupAdmins == nil {
		return false, false
	}

	_, ok := w.chanByID[channelID]

	return ok, true
}

// ChannelUserPrefix implements bridge.ChannelRolePrefixer, returning "@" for group admins.
func (w *WhatsApp) ChannelUserPrefix(channelID, userID string) string {
	if isAdmin, cached := w.cachedGroupAdmin(channelID, userID); cached {
		if isAdmin {
			return "@"
		}

		return ""
	}

	if w.wc == nil {
		return ""
	}

	g := w.wc.GetGroup(channelID)
	if g == nil {
		return ""
	}

	if slices.Contains(g.Admins, userID) {
		return "@"
	}

	return ""
}

func (w *WhatsApp) IsChannelMember(channelID string) bool {
	if ok, cached := w.cachedChannelMember(channelID); cached {
		return ok
	}

	if w.wc == nil {
		return false
	}

	return w.wc.GetGroup(channelID) != nil
}

func (w *WhatsApp) GetUserChannels(_ context.Context, userID string) ([]string, error) {
	if w.wc == nil || userID == "" {
		return []string{}, nil
	}

	groupIDs := w.wc.GetUserGroupIDs(userID)
	out := make([]string, 0, len(groupIDs))

	for _, id := range groupIDs {
		out = append(out, w.channelNameByID(id))
	}

	return out, nil
}

func (w *WhatsApp) List(_ context.Context) (map[string]string, error) {
	out := make(map[string]string)
	if w.wc == nil {
		return out, nil
	}

	for _, g := range w.wc.GetGroups() {
		out["#"+w.channelNameByID(g.ID)] = g.Description
	}

	return out, nil
}

func (w *WhatsApp) Join(ctx context.Context, channelName string) (string, string, error) {
	clean := strings.TrimPrefix(channelName, "#")

	id := w.channelIDByName(clean)
	if id == "" {
		return "", "", fmt.Errorf("whatsapp: unknown group %q", channelName)
	}

	return id, w.Topic(ctx, id), nil
}

func (w *WhatsApp) Part(ctx context.Context, channelID string) error {
	if w.cfg.WhatsApp().Bridge.PartFake {
		return nil
	}

	if w.wc == nil {
		return errors.New("whatsapp: not connected")
	}

	w.namesMu.Lock()
	prevSnap, hadSnap := w.groupSnapshots[channelID]
	delete(w.groupSnapshots, channelID)
	w.namesMu.Unlock()

	err := w.wc.LeaveGroup(ctx, channelID)
	if err != nil {
		if hadSnap {
			w.namesMu.Lock()
			if _, exists := w.groupSnapshots[channelID]; !exists {
				w.groupSnapshots[channelID] = prevSnap
			}
			w.namesMu.Unlock()
		}

		return err
	}

	if me := w.GetMe(); me != nil {
		w.sendEvent(&bridge.Event{
			Type: "channel_remove",
			Data: &bridge.ChannelRemoveEvent{
				Remover:   me,
				Removed:   []*bridge.UserInfo{me},
				ChannelID: channelID,
				CreateAt:  time.Now().UnixMilli(),
			},
		})
	}

	renamed, changedUsers := w.rebuildNamesWithDiff()
	w.emitRenamedChannels(renamed, channelID)
	w.emitUpdatedUsers(changedUsers)

	return nil
}

func (w *WhatsApp) Topic(_ context.Context, channelID string) string {
	if w.wc == nil {
		return ""
	}

	if g := w.wc.GetGroup(channelID); g != nil {
		return g.Description
	}

	return ""
}

func (w *WhatsApp) SetTopic(ctx context.Context, channelID, text string) error {
	if w.wc == nil {
		return errors.New("whatsapp: not connected")
	}

	return w.wc.UpdateGroupDescription(ctx, channelID, text)
}

func (w *WhatsApp) Invite(ctx context.Context, channelID, username string) error {
	if w.wc == nil {
		return errors.New("whatsapp: not connected")
	}

	jid := w.resolveUserJID(username)
	if jid == "" {
		return fmt.Errorf("whatsapp: unknown user %q", username)
	}

	return w.wc.InviteToGroup(ctx, channelID, jid)
}

func (w *WhatsApp) Kick(ctx context.Context, channelID, username string) error {
	if w.wc == nil {
		return errors.New("whatsapp: not connected")
	}

	jid := w.resolveUserJID(username)
	if jid == "" {
		return fmt.Errorf("whatsapp: unknown user %q", username)
	}

	return w.wc.RemoveFromGroup(ctx, channelID, jid)
}

func (w *WhatsApp) Nick(_ context.Context, _ string) error {
	return errors.New("whatsapp: changing profile nick is not implemented yet")
}

func (w *WhatsApp) CreateChannel(ctx context.Context, channelName, _ string) (*bridge.ChannelInfo, error) {
	if w.wc == nil {
		return nil, errors.New("whatsapp: not connected")
	}

	title := strings.TrimPrefix(strings.TrimSpace(channelName), "#")
	if title == "" {
		return nil, errors.New("whatsapp: empty group name")
	}

	g, err := w.wc.CreateGroup(ctx, title, nil)
	if err != nil {
		return nil, err
	}

	if g == nil {
		return nil, errors.New("whatsapp: group creation returned empty group")
	}

	w.swapGroupSnapshot(g)

	renamed, changedUsers := w.rebuildNamesWithDiff()
	w.emitRenamedChannels(renamed, g.ID)
	w.emitUpdatedUsers(changedUsers)

	return &bridge.ChannelInfo{
		ID:      g.ID,
		Name:    w.channelNameByID(g.ID),
		TeamID:  protocolName,
		DM:      false,
		Private: true,
	}, nil
}

func (w *WhatsApp) swapGroupSnapshot(g *whatsappclient.Group) *whatsappclient.Group {
	if g == nil || g.ID == "" {
		return nil
	}

	cp := *g
	cp.Members = slices.Clone(g.Members)
	cp.Admins = slices.Clone(g.Admins)

	w.namesMu.Lock()
	prev := w.groupSnapshots[g.ID]
	w.groupSnapshots[g.ID] = &cp
	w.namesMu.Unlock()

	return prev
}

func (w *WhatsApp) snapshotAllGroups() {
	if w.wc == nil {
		return
	}

	groups := w.wc.GetGroups()
	snapshots := make(map[string]*whatsappclient.Group, len(groups))

	for _, g := range groups {
		if g == nil || g.ID == "" {
			continue
		}

		cp := *g
		cp.Members = slices.Clone(g.Members)
		cp.Admins = slices.Clone(g.Admins)
		snapshots[g.ID] = &cp
	}

	w.namesMu.Lock()
	w.groupSnapshots = snapshots
	w.namesMu.Unlock()
}

func (w *WhatsApp) AddReaction(ctx context.Context, msgID, emoji string) error {
	return w.sendReaction(ctx, msgID, emoji, false)
}

func (w *WhatsApp) RemoveReaction(ctx context.Context, msgID, emoji string) error {
	return w.sendReaction(ctx, msgID, emoji, true)
}

func (w *WhatsApp) sendReaction(ctx context.Context, msgID, emoji string, remove bool) error {
	if w.wc == nil {
		return errors.New("whatsapp: not connected")
	}

	meta, ok := w.resolvePostMeta(msgID)
	if !ok {
		return fmt.Errorf("whatsapp: unknown message ID %q", msgID)
	}

	resolvedEmoji := w.resolveReactionEmoji(emoji)
	wireEmoji := resolvedEmoji

	if remove {
		wireEmoji = ""
	}

	err := w.wc.SendReaction(ctx, meta.convID, meta.isGroup, meta.authorJID, meta.waMsgID, wireEmoji)
	if err != nil {
		return err
	}

	if w.cfg.WhatsApp().ShowOwnReactions {
		if me := w.GetMe(); me != nil {
			isSelfNote := !meta.isGroup && me.User != "" && meta.convID == me.User
			w.emitReactionEvent(meta.convID, meta.isGroup, isSelfNote, me, meta.authorJID, meta.waMsgID, resolvedEmoji, !remove)
		}
	}

	return nil
}

func (w *WhatsApp) ModifyPost(ctx context.Context, msgID, text string) error {
	if w.wc == nil {
		return errors.New("whatsapp: not connected")
	}

	meta, ok := w.resolvePostMeta(msgID)
	if !ok {
		return fmt.Errorf("whatsapp: unknown message ID %q", msgID)
	}

	if text == "" {
		err := w.wc.DeleteMessage(ctx, meta.convID, meta.isGroup, meta.authorJID, meta.waMsgID)
		if err != nil {
			return err
		}

		delID := encodeWhatsAppID(meta.convID, meta.waMsgID)
		if delID == "" {
			delID = meta.waMsgID
		}

		w.attachmentStore().RevokeMessage(delID)
		w.updateLocalHistory(meta, "", eventPostDeleted)

		return nil
	}

	me := w.wc.Me()
	if me == nil || meta.authorJID == "" || meta.authorJID != me.JID {
		return fmt.Errorf("whatsapp: cannot edit message %q authored by another user", msgID)
	}

	body, mentions := w.formatOutboundMessage(text, meta.convID, meta.isGroup)
	opts := whatsappclient.SendOptions{
		Mentions: mentions,
	}

	if cached := w.getNonExpiredCachedMessage(meta.convID, meta.waMsgID); cached != nil {
		opts.Quote = cached.Quote
	} else if entry, found := w.history.get(meta.convID, encodeWhatsAppID(meta.convID, meta.waMsgID)); found && entry.parentID != "" {
		q, qErr := w.buildQuote(meta.convID, entry.parentID)
		if qErr == nil {
			opts.Quote = q
		}
	}

	_, err := w.wc.EditMessage(ctx, meta.convID, meta.isGroup, meta.waMsgID, body, opts)
	if err != nil {
		return err
	}

	w.updateLocalHistory(meta, text, eventPostEdited)

	return nil
}

func (w *WhatsApp) updateLocalHistory(meta msgMeta, text, eventType string) {
	if meta.convID == "" || meta.waMsgID == "" {
		return
	}

	me := w.GetMe()
	if me == nil {
		return
	}

	id := encodeWhatsAppID(meta.convID, meta.waMsgID)
	if id == "" {
		id = meta.waMsgID
	}

	parentID := w.lookupParentID(meta, id)
	rawText := text
	suppressLive := w.cfg != nil && w.cfg.WhatsApp().DisableShowOwnModified

	var historyText, liveText, searchText string

	if eventType == eventPostDeleted {
		historyText = w.appendActionSuffix("", eventPostDeleted)
		liveText = historyText

		if !suppressLive {
			liveText = w.appendActionSuffix(w.formatDeleteSummary(meta.convID, id), eventPostDeleted)
		}
	} else {
		liveText = w.appendActionSuffix(rawText, eventType)
		historyText = liveText
		searchText = rawText
	}

	now := time.Now().UnixMilli()
	historyEv := w.buildLocalModifiedEvent(meta, me, id, parentID, historyText, eventType, now)
	liveEv := historyEv

	if liveText != historyText {
		liveEv = w.buildLocalModifiedEvent(meta, me, id, parentID, liveText, eventType, now)
	}

	if w.history != nil {
		w.history.update(meta.convID, historyEntry{
			event:     cloneBridgeEvent(historyEv),
			msgID:     id,
			waMsgID:   meta.waMsgID,
			parentID:  parentID,
			text:      searchText,
			authorJID: meta.authorJID,
			isGroup:   meta.isGroup,
			deleted:   eventType == eventPostDeleted,
			createAt:  now,
		})
	}

	w.syncLocalModifiedCaches(id, rawText, eventType)

	if !suppressLive {
		w.sendEvent(liveEv)
	}
}

func (w *WhatsApp) buildLocalModifiedEvent(meta msgMeta, me *bridge.UserInfo, id, parentID, text, eventType string, now int64) *bridge.Event {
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

	receiver := w.GetUser(w.ctx, meta.convID)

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

func (w *WhatsApp) lookupParentID(meta msgMeta, id string) string {
	if existing, found := w.history.get(meta.convID, id); found && existing.parentID != "" {
		return existing.parentID
	}

	if cached := w.getNonExpiredCachedMessage(meta.convID, meta.waMsgID); cached != nil && cached.Quote != nil && cached.Quote.ID != "" {
		return encodeWhatsAppID(meta.convID, cached.Quote.ID)
	}

	return ""
}

func (w *WhatsApp) syncLocalModifiedCaches(id, rawText, eventType string) {
	if eventType == eventPostDeleted {
		if w.msgMetaCache != nil {
			w.msgMetaCache.Remove(id)
		}

		if w.msgLastSentCache != nil {
			w.msgLastSentCache.Remove(id)
		}

		w.attachmentStore().RevokeMessage(id)

		return
	}

	if eventType == eventPostEdited && w.msgLastSentCache != nil {
		if prev, ok := w.msgLastSentCache.Peek(id); ok {
			w.msgLastSentCache.Add(id, lastSentEntry{
				text:      formatLastSentText(rawText),
				expiresAt: prev.expiresAt,
			})
		}
	}
}

func (w *WhatsApp) GetPost(ctx context.Context, channelID, postID string) (*bridge.QuotedPost, error) {
	meta, ok := w.resolvePostMeta(postID)
	if !ok {
		return nil, fmt.Errorf("whatsapp: message %q not found", postID)
	}

	if channelID != "" && meta.convID != "" && meta.convID != channelID {
		return nil, fmt.Errorf("whatsapp: message %q does not belong to this conversation", postID)
	}

	qp := &bridge.QuotedPost{
		ID: encodeWhatsAppID(meta.convID, meta.waMsgID),
	}

	if cached := w.getNonExpiredCachedMessage(meta.convID, meta.waMsgID); cached != nil {
		qp.Text = w.formatIncomingBody(cached)
		if cached.SenderJID != "" {
			qp.Author = w.GetUser(ctx, cached.SenderJID)
		}
	}

	if qp.Text == "" {
		if entry, found := w.history.get(meta.convID, qp.ID); found {
			qp.Text = entry.text
			if qp.Author == nil && entry.authorJID != "" {
				qp.Author = w.GetUser(ctx, entry.authorJID)
			}
		}
	}

	if qp.Author == nil && meta.authorJID != "" {
		qp.Author = w.GetUser(ctx, meta.authorJID)
	}

	return qp, nil
}

func (w *WhatsApp) ResolvePostID(_, rawID string) string {
	return w.NormalizePostID(rawID)
}

func (w *WhatsApp) resolveUserJID(username string) string {
	clean := strings.TrimSpace(username)
	if clean == "" {
		return ""
	}

	if jid := w.jidByIRCNick(clean); jid != "" {
		return jid
	}

	if w.wc != nil {
		if u := w.wc.GetUser(clean); u != nil && u.JID != "" {
			return u.JID
		}
	}

	return clean
}

func (w *WhatsApp) HasCustomStatus(_ string) bool { return false }

func (w *WhatsApp) IsOnline(status string) bool {
	return status == whatsappclient.StatusOnline || strings.HasPrefix(status, whatsappclient.StatusOnline+" ")
}

func verifiedLastOnline(userID, status string, lastSeen, verifiedAt int64, now time.Time) string {
	if lastSeen <= 0 || status == whatsappclient.StatusOnline {
		return ""
	}

	if verifiedAt == 0 || now.Unix()-verifiedAt > 5*60 {
		if logger != nil {
			logger.Debugf("StatusUser: User: %s omitting unverified lastOnline (%d, verified %d)", userID, lastSeen, verifiedAt)
		}

		return ""
	}

	if max(0, now.Unix()-lastSeen) < 20*60 {
		return ""
	}

	return utils.FormatLastOnline(lastSeen)
}

func formatWhatsAppStatus(prefix, lastOnline, about string) string {
	var details []string
	if lastOnline != "" {
		details = append(details, lastOnline)
	}

	if about != "" {
		details = append(details, "About: "+about)
	}

	if len(details) == 0 {
		return prefix
	}

	return prefix + " (" + strings.Join(details, ", ") + ")"
}

func (w *WhatsApp) StatusUser(ctx context.Context, userID string) (string, error) {
	if w.wc == nil || userID == "" {
		return "", nil
	}

	about := ""
	if u := w.wc.RefreshUserInfo(ctx, userID); u != nil {
		about = strings.TrimSpace(u.About)
	}

	prefix := whatsappclient.StatusOnline
	lastOnline := ""

	if w.wc.PresenceEnabled() {
		if p := w.wc.GetPresenceFresh(ctx, userID); p != nil && p.Status != "" {
			prefix = p.Status
			lastOnline = verifiedLastOnline(userID, prefix, p.LastSeen, p.VerifiedAt, time.Now())
		}
	}

	return formatWhatsAppStatus(prefix, lastOnline, about), nil
}

func (w *WhatsApp) StatusUsers(_ context.Context) (map[string]string, error) {
	return map[string]string{}, nil
}
func (w *WhatsApp) SetStatus(_ context.Context, _ string) error            { return nil }
func (w *WhatsApp) GetLastViewedAt(_ context.Context, _ string) int64      { return 0 }
func (w *WhatsApp) UpdateLastViewed(_ context.Context, _ string)           {}
func (w *WhatsApp) UpdateLastViewedUser(_ context.Context, _ string) error { return nil }

func (w *WhatsApp) GetDMChannelID(_ context.Context, userID string) string {
	return userID
}

func (w *WhatsApp) GetDMChannelName(userID1, userID2 string) string {
	me := w.GetMe()
	if me != nil && userID1 == me.User {
		return userID2
	}

	return userID1
}

func (w *WhatsApp) GetDMUser(ctx context.Context, channelName string) *bridge.UserInfo {
	return w.GetUser(ctx, channelName)
}

func isWhatsAppUserJID(s string) bool {
	if s == "" || strings.HasPrefix(s, "#") || strings.HasPrefix(s, "&") || strings.ContainsAny(s, " \t\r\n") {
		return false
	}

	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || strings.Contains(domain, "@") {
		return false
	}

	return strings.EqualFold(domain, "s.whatsapp.net") ||
		strings.EqualFold(domain, "lid") ||
		strings.EqualFold(domain, "bot")
}

func (w *WhatsApp) isNonDMChannelTarget(channelName string) bool {
	if channelName == "" || strings.HasPrefix(channelName, "#") || strings.HasPrefix(channelName, "&") {
		return true
	}

	lower := strings.ToLower(channelName)
	if strings.HasSuffix(lower, "@g.us") || strings.HasSuffix(lower, "@broadcast") || strings.HasSuffix(lower, "@newsletter") {
		return true
	}

	if w.wc != nil && w.wc.GetGroup(channelName) != nil {
		return true
	}

	return w.channelIDByName(channelName) != ""
}

func (w *WhatsApp) GetDMUserIDs(channelName string) (string, string, bool) {
	me := w.GetMe()
	if me == nil || me.User == "" || w.isNonDMChannelTarget(channelName) {
		return "", "", false
	}

	return me.User, channelName, true
}

func (w *WhatsApp) GetDMOtherUserID(channelName, myUserID string) (string, bool) {
	if w.isNonDMChannelTarget(channelName) {
		return "", false
	}

	if channelName == myUserID {
		return myUserID, true
	}

	return channelName, true
}

func (w *WhatsApp) IsDMChannelName(channelName string) bool {
	if w.wc == nil || channelName == "" || strings.HasPrefix(channelName, "#") {
		return false
	}

	if w.wc.GetGroup(channelName) != nil {
		return false
	}

	if w.wc.GetUser(channelName) != nil {
		return true
	}

	if me := w.wc.Me(); me != nil && me.JID != "" && channelName == me.JID {
		return true
	}

	if isWhatsAppUserJID(channelName) {
		return true
	}

	if w.channelIDByName(channelName) != "" {
		return false
	}

	return w.jidByIRCNick(channelName) != ""
}

// ReplayHidesHistory implements bridge.ReplayHistoryHider because WhatsApp is
// E2EE with no server-side history API (matching bridge/signal).
func (w *WhatsApp) ReplayHidesHistory(_ string) bool { return true }

func (w *WhatsApp) GetTeamName(_ context.Context, _ string) string { return "" }

func (w *WhatsApp) GetPostsSince(_ context.Context, channelID string, since int64) []*bridge.Event {
	return w.history.getSince(channelID, since)
}

func (w *WhatsApp) GetPosts(_ context.Context, channelID string, limit int) []*bridge.Event {
	return w.history.getRecent(channelID, limit)
}

func (w *WhatsApp) GetPostChannelID(_ context.Context, postID string) string {
	meta, ok := w.resolvePostMeta(postID)
	if !ok {
		return ""
	}

	return meta.convID
}

func (w *WhatsApp) GetPostSizeLimit() int { return defaultPostSizeLimit }

func (w *WhatsApp) GetPostThread(_ context.Context, postID string) []*bridge.Event {
	return w.history.getThread(w.NormalizePostID(postID))
}

func (w *WhatsApp) GetReplayEvents(_ context.Context, channelID string, since int64) []*bridge.Event {
	return w.history.getSince(channelID, since)
}

func (w *WhatsApp) SearchPosts(_ context.Context, query string) []*bridge.Event {
	return w.history.search(query)
}

func (w *WhatsApp) GetFilesInfo(_ context.Context, _ []string) []*bridge.File { return nil }

func (w *WhatsApp) GetLastSentMsgs() []string {
	if w.msgLastSentCache == nil {
		return nil
	}

	now := time.Now()
	keys := w.msgLastSentCache.Keys()
	out := make([]string, 0, len(keys))

	for _, k := range keys {
		v, ok := w.msgLastSentCache.Peek(k)
		if !ok {
			continue
		}

		if !v.expiresAt.IsZero() && now.After(v.expiresAt) {
			w.msgLastSentCache.Remove(k)

			continue
		}

		out = append(out, "[@@"+k+"] "+v.text)
	}

	return out
}

func (w *WhatsApp) NormalizePostID(msgID string) string {
	clean := cleanWhatsAppID(msgID)
	if isValidWhatsAppID(clean) {
		return clean
	}

	return ""
}

const typingDebounceInterval = 5 * time.Second

func (w *WhatsApp) SendTyping(ctx context.Context, target string) {
	rc := w.cfg.Current()
	if w.wc == nil || target == "" || !rc.EnableTyping || rc.DisableSendTyping {
		return
	}

	convID := w.resolveTypingTarget(ctx, target)
	if convID == "" {
		return
	}

	// Avoid sending typing indicators to Note-to-Self.
	if me := w.wc.Me(); me != nil && me.JID != "" && convID == me.JID {
		return
	}

	now := time.Now()

	w.typingMu.Lock()
	for id, last := range w.lastTyping {
		if now.Sub(last) >= typingDebounceInterval {
			delete(w.lastTyping, id)
		}
	}

	if last, ok := w.lastTyping[convID]; ok && now.Sub(last) < typingDebounceInterval {
		w.typingMu.Unlock()

		return
	}

	w.lastTyping[convID] = now
	w.typingMu.Unlock()

	isGroup := w.wc.GetGroup(convID) != nil

	err := w.wc.SendTyping(ctx, convID, isGroup, true)
	if err != nil {
		logger.Debugf("SendTyping(%s) failed: %v", convID, w.redactErr(err))
	}
}

func (w *WhatsApp) resolveTypingTarget(ctx context.Context, target string) string {
	clean := strings.TrimSpace(target)
	if clean == "" {
		return ""
	}

	switch {
	case strings.HasPrefix(clean, "@@"):
		return w.GetPostChannelID(ctx, clean)
	case strings.HasPrefix(clean, "#"):
		return w.GetChannelID(ctx, clean, "")
	default:
		if w.wc.GetGroup(clean) != nil {
			return clean
		}

		if jid := w.jidByIRCNick(clean); jid != "" {
			return jid
		}

		if u := w.wc.GetUser(clean); u != nil && u.JID != "" {
			return u.JID
		}

		if isWhatsAppUserJID(clean) {
			return clean
		}

		return ""
	}
}
