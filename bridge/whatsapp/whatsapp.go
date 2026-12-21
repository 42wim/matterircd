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
	lru "github.com/hashicorp/golang-lru/v2"
	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/matterbridge/whatsappclient"
	"github.com/sirupsen/logrus"
)

const (
	protocolName         = "whatsapp"
	defaultPostSizeLimit = 4096
	defaultStateSaveFile = "matterircd-whatsapp.db"
	msgMetaCacheSize     = 4096
)

type WhatsApp struct {
	wc                     *whatsappclient.Client
	credentials            bridge.Credentials
	eventChan              chan *bridge.Event
	onWsDisconnect         func(error)
	connected              atomic.Bool
	authExpired            atomic.Bool
	initialLoginDone       atomic.Bool
	reconnectSyncNeeded    atomic.Bool
	reconnectRefreshGroups atomic.Bool

	done       chan struct{}
	logoutOnce sync.Once

	unregisterReloadHook func()

	msgLastSentCache *lru.Cache[string, string]
	msgMetaCache     *lru.Cache[string, msgMeta]
	history          *historyStore

	typingMu   sync.Mutex
	lastTyping map[string]time.Time

	namesMu        sync.RWMutex
	chanByID       map[string]string
	idByChan       map[string]string
	nickByJID      map[string]string
	jidByNick      map[string]string
	groupAdmins    map[string]map[string]struct{}
	groupSnapshots map[string]*whatsappclient.Group

	cfg *config.Config

	//nolint:containedctx // Tied to bridge lifecycle, matching bridge/mattermost and bridge/signal.
	ctx    context.Context
	cancel context.CancelFunc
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
	applyClientLogLevels(wc, rc)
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
	applyClientLogLevels(wc, rc)
	wc.OnPairCode = onPairCode

	return wc.LinkWithPhone(ctx, phoneNumber, name)
}

// New logs in to WhatsApp using the linked device in StateSaveFile and returns
// a bridge.Bridger plus the underlying whatsappclient.Client.
//
//nolint:funlen
func New(
	ctx context.Context,
	cfg *config.Config,
	cred bridge.Credentials,
	eventChan chan *bridge.Event,
	onWsConnect func(),
	onWsDisconnect func(error),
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
		groupSnapshots: make(map[string]*whatsappclient.Group),
		history:        newHistoryStore(rc.WhatsApp.HistoryMaxPerChannel),
		lastTyping:     make(map[string]time.Time),
	}

	w.msgLastSentCache, _ = lru.New[string, string](128)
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
		if w.ctx.Err() != nil || w.authExpired.Load() {
			return
		}

		if w.initialLoginDone.Load() && w.reconnectSyncNeeded.Swap(false) && w.cfg.Current().WhatsApp.ForceSyncOnReconnect {
			wc.SyncContacts(w.ctx)
		}

		if onWsConnect != nil {
			onWsConnect()
		}
	}
	wc.OnDisconnect = func(err error) {
		if errors.Is(err, whatsappclient.ErrAuthExpired) || errors.Is(err, whatsappclient.ErrClientOutdated) {
			w.handleAuthExpired(err)

			return
		}

		w.connected.Store(false)
		w.reconnectSyncNeeded.Store(true)

		if onWsDisconnect != nil {
			onWsDisconnect(err)
		}
	}

	var lastEnableTyping atomic.Bool
	lastEnableTyping.Store(rc.EnableTyping)

	setBridgeLogLevels := func(newRC *config.RuntimeConfig) {
		applyBridgeLogLevel(ourlog, newRC)
		applyClientLogLevels(wc, newRC)

		if lastEnableTyping.Swap(newRC.EnableTyping) != newRC.EnableTyping {
			wc.SetEnablePresence(newRC.EnableTyping)

			if wc.Connected() {
				go func(enable bool) {
					err := wc.SendPresence(w.ctx, enable)
					if err != nil {
						logger.Debugf("SendPresence(%v) on config reload failed: %v", enable, err)
					}
				}(newRC.EnableTyping)
			}
		}
	}

	setBridgeLogLevels(rc)
	w.unregisterReloadHook = cfg.RegisterReloadHook(setBridgeLogLevels)

	err := wc.Login(bridgeCtx)
	if err != nil {
		w.unregisterReloadHook()
		bridgeCancel()

		return nil, nil, err
	}

	w.wc = wc
	w.connected.Store(true)
	w.snapshotAllGroups()
	w.rebuildNames()
	w.initialLoginDone.Store(true)

	go w.handleWhatsApp()

	return w, wc, nil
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

func applyClientLogLevels(wc *whatsappclient.Client, rc *config.RuntimeConfig) {
	wc.SetLogLevel("info")

	if rc.WhatsApp.ClientLogLevel != "" {
		logger.Infof("enabling whatsappclient logging: level: %s", rc.WhatsApp.ClientLogLevel)
		wc.SetLogLevel(strings.ToLower(rc.WhatsApp.ClientLogLevel))
	}

	wc.SetLogAPICalls("error")

	if rc.Profiling {
		if rc.Trace {
			logger.Infof("enabling whatsappclient API logging: level: trace")
			wc.SetLogAPICalls("trace")
		} else if rc.Debug {
			logger.Infof("enabling whatsappclient API logging: level: warn")
			wc.SetLogAPICalls("warn")
		}
	}
}

func (w *WhatsApp) Protocol() string {
	return protocolName
}

func (w *WhatsApp) handleAuthExpired(err error) {
	if !w.authExpired.CompareAndSwap(false, true) {
		return
	}

	w.connected.Store(false)

	if err == nil {
		err = whatsappclient.ErrAuthExpired
	}

	if w.onWsDisconnect != nil {
		w.onWsDisconnect(bridge.WrapAuthExpired(err))
	}
}

func (w *WhatsApp) Connected() bool {
	return w.connected.Load() && !w.authExpired.Load() && w.wc != nil && w.wc.Connected()
}

func (w *WhatsApp) Logout(ctx context.Context) error {
	var err error

	w.logoutOnce.Do(func() {
		w.connected.Store(false)

		if w.unregisterReloadHook != nil {
			w.unregisterReloadHook()
		}

		close(w.done)
		w.cancel()

		if w.wc != nil {
			err = w.wc.Logout(ctx)
		}
	})

	return err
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
	w.wc.SyncGroups(ctx)

	renamed := w.rebuildNames()
	w.emitRenamedChannels(renamed, "")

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

	w.msgMetaCache.Add(id, msgMeta{
		convID:    convID,
		waMsgID:   post.ID,
		authorJID: authorJID,
		isGroup:   isGroup,
	})
	w.msgLastSentCache.Add(id, text)

	if me != nil {
		createAt := post.Timestamp
		if createAt == 0 {
			createAt = time.Now().UnixMilli()
		}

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
			parentID:  parentID,
			text:      text,
			authorJID: authorJID,
			createAt:  createAt,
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

	if w.wc != nil {
		if cached := w.wc.GetCachedMessage(meta.convID, meta.waMsgID); cached != nil {
			q.Text = cached.Text
			if q.AuthorJID == "" {
				q.AuthorJID = cached.SenderJID
			}
		}
	}

	return q, nil
}

func (w *WhatsApp) resolvePostMeta(rawPostID string) (msgMeta, bool) {
	clean := cleanWhatsAppID(rawPostID)
	if clean == "" || w.msgMetaCache == nil {
		return msgMeta{}, false
	}

	return w.msgMetaCache.Get(clean)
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
		return &bridge.UserInfo{
			Nick:     shortJID(userID),
			User:     userID,
			Username: userID,
			Host:     protocolName,
			Ghost:    true,
		}
	}

	return w.userToBridgeInfo(u)
}

// UserDetails implements bridge.UserDetailer for WHOIS profile photo and phone number.
func (w *WhatsApp) UserDetails(ctx context.Context, userID string) bridge.UserDetails {
	if w.wc == nil || userID == "" {
		return bridge.UserDetails{}
	}

	details := bridge.UserDetails{
		Photo: w.wc.GetUserAvatarURL(ctx, userID),
	}

	if u := w.wc.GetUser(userID); u != nil {
		details.Phone = u.PhoneNumber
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

	return len(w.wc.GetUsers())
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

func (w *WhatsApp) GetChannelID(_ context.Context, name, _ string) string {
	clean := strings.TrimPrefix(name, "#")
	if clean == "" {
		return ""
	}

	if id := w.channelIDByName(clean); id != "" {
		return id
	}

	if w.wc != nil {
		if w.wc.GetGroup(clean) != nil {
			return clean
		}

		if u := w.wc.GetUser(clean); u != nil && u.JID != "" {
			return u.JID
		}

		if me := w.wc.Me(); me != nil && me.JID != "" && clean == me.JID {
			return me.JID
		}
	}

	if jid := w.jidByIRCNick(clean); jid != "" {
		return jid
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
	if w.wc == nil {
		return nil, nil
	}

	groups := w.wc.GetGroups()
	out := make([]string, 0)

	for _, g := range groups {
		if slices.Contains(g.Members, userID) {
			out = append(out, w.channelNameByID(g.ID))
		}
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

	err := w.wc.LeaveGroup(ctx, channelID)
	if err != nil {
		return err
	}

	if me := w.GetMe(); me != nil {
		w.sendEvent(&bridge.Event{
			Type: "channel_remove",
			Data: &bridge.ChannelRemoveEvent{
				Remover:   me,
				Removed:   []*bridge.UserInfo{me},
				ChannelID: channelID,
			},
		})
	}

	w.namesMu.Lock()
	delete(w.groupSnapshots, channelID)
	w.namesMu.Unlock()

	renamed := w.rebuildNames()
	w.emitRenamedChannels(renamed, channelID)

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

	renamed := w.rebuildNames()
	w.emitRenamedChannels(renamed, g.ID)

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

	w.namesMu.Lock()
	for _, g := range groups {
		if g == nil || g.ID == "" {
			continue
		}

		cp := *g
		cp.Members = slices.Clone(g.Members)
		cp.Admins = slices.Clone(g.Admins)
		w.groupSnapshots[g.ID] = &cp
	}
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

		w.updateLocalHistory(meta, "(message deleted)", eventPostDeleted)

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

	if cached := w.wc.GetCachedMessage(meta.convID, meta.waMsgID); cached != nil {
		opts.Quote = cached.Quote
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

	text = w.appendActionSuffix(text, eventType)
	now := time.Now().UnixMilli()

	var ev *bridge.Event
	if meta.isGroup {
		ev = &bridge.Event{
			Type: eventChannelMessage,
			Data: &bridge.ChannelMessageEvent{
				Text:        text,
				ChannelID:   meta.convID,
				Sender:      me,
				ChannelType: "G",
				MessageID:   id,
				Event:       eventType,
				CreateAt:    now,
			},
		}
	} else {
		receiver := w.GetUser(w.ctx, meta.convID)
		ev = &bridge.Event{
			Type: eventDirectMessage,
			Data: &bridge.DirectMessageEvent{
				Text:      text,
				ChannelID: meta.convID,
				Sender:    me,
				Receiver:  receiver,
				MessageID: id,
				Event:     eventType,
				CreateAt:  now,
			},
		}
	}

	if w.history != nil {
		w.history.update(meta.convID, historyEntry{
			event:     cloneBridgeEvent(ev),
			msgID:     id,
			text:      text,
			authorJID: meta.authorJID,
			createAt:  now,
		})
	}

	if !w.cfg.WhatsApp().DisableShowOwnModified {
		w.sendEvent(ev)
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

	if w.wc != nil {
		if cached := w.wc.GetCachedMessage(meta.convID, meta.waMsgID); cached != nil {
			qp.Text = w.formatIncomingBody(cached)
			if cached.SenderJID != "" {
				qp.Author = w.GetUser(ctx, cached.SenderJID)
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

func (w *WhatsApp) HasCustomStatus(_ string) bool                          { return false }
func (w *WhatsApp) IsOnline(_ string) bool                                 { return true }
func (w *WhatsApp) StatusUser(_ context.Context, _ string) (string, error) { return "online", nil }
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

func (w *WhatsApp) GetDMUserIDs(channelName string) (string, string, bool) {
	me := w.GetMe()
	if me == nil || channelName == "" {
		return "", "", false
	}

	return me.User, channelName, true
}

func (w *WhatsApp) GetDMOtherUserID(channelName, myUserID string) (string, bool) {
	if channelName == "" {
		return "", false
	}

	if channelName == myUserID {
		return myUserID, true
	}

	return channelName, true
}

func (w *WhatsApp) IsDMChannelName(channelName string) bool {
	if w.wc == nil || channelName == "" {
		return false
	}

	clean := strings.TrimPrefix(channelName, "#")
	if w.wc.GetGroup(clean) != nil || w.channelIDByName(clean) != "" {
		return false
	}

	return w.wc.GetUser(clean) != nil || w.jidByIRCNick(clean) != ""
}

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

	keys := w.msgLastSentCache.Keys()
	out := make([]string, 0, len(keys))

	for _, k := range keys {
		if v, ok := w.msgLastSentCache.Peek(k); ok {
			out = append(out, "[@@"+k+"] "+v)
		}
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
		logger.Debugf("SendTyping(%s) failed: %v", convID, err)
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

		return ""
	}
}
