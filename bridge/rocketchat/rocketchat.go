package rocketchat

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/rocketchatclient"
	"github.com/sirupsen/logrus"
)

const (
	protocolName              = "rocketchat"
	defaultPostSizeLimit      = 5000
	lastSentSummaryLen        = 90
	msgRoomCacheSize          = 2000
	msgTextCacheSize          = 2000
	typingCacheSize           = 256
	msgTextMaxBytes           = 1024
	maxHistoryFetchLimit      = 200
	defaultSearchCount        = 20
	maxSearchRooms            = 25
	searchTimeout             = 15 * time.Second
	typingSendTimeout         = 3 * time.Second
	defaultHeavySyncThreshold = 15 * time.Minute
)

// roomMentionRegexp matches Rocket.Chat's @all and @here along with Mattermost/Matrix @channel and @room.
var roomMentionRegexp = regexp.MustCompile(`@(?:room|channel|all|here)(?:\W|$)`)

var _ bridge.RedactLogSetter = (*rocketchatclient.Client)(nil)

var logger = newLogger()

func newLogger() *logrus.Entry {
	return bridge.NewLogger("bridge/rocketchat")
}

// RocketChat implements bridge.Bridger and rocketchatclient.Handler.
type RocketChat struct {
	rc        *rocketchatclient.Client
	eventChan chan *bridge.Event
	cfg       *config.Config
	onConnect func()

	ctx    context.Context //nolint:containedctx
	cancel context.CancelFunc

	initDone  chan struct{}
	readyOnce sync.Once

	connected        atomic.Bool
	authExpired      atomic.Bool
	loggedOut        atomic.Bool
	ready            atomic.Bool
	usersReady       atomic.Bool
	initialLoginDone atomic.Bool
	authNotified     atomic.Bool

	authErrMu      sync.Mutex
	authExpiredErr error

	reconnectMu       sync.Mutex
	reconnectRunning  bool
	reconnectPending  bool
	reconnectDowntime time.Duration

	msgRoomCache     *lru.Cache[string, string]
	msgTextCache     *lru.Cache[string, string]
	msgAuthorCache   *lru.Cache[string, rocketchatclient.UserRef]
	msgParentCache   *lru.Cache[string, cachedParent]
	msgThreadCache   *lru.Cache[string, string]
	msgLastSentCache *lru.Cache[string, string]

	roomMetaMu sync.Mutex
	roomMeta   map[string]roomSnapshot

	typingMu       sync.Mutex
	lastTypingSent *lru.Cache[string, int64]

	workerMu             sync.Mutex
	wg                   sync.WaitGroup
	logoutOnce           sync.Once
	unregisterReloadHook func()
	logState             bridge.ClientLogState
	host                 string
}

type cachedParent struct {
	threadID string
	author   *bridge.UserInfo
	reply    string
}

type roomSnapshot struct {
	name  string
	topic string
	isDM  bool
}

// New authenticates with Rocket.Chat, starts the DDP event loop, and returns a bridge.Bridger.
func New(ctx context.Context, cfg *config.Config, cred bridge.Credentials, eventChan chan *bridge.Event, onConnect func(), onWsDisconnect ...func(error)) (bridge.Bridger, *rocketchatclient.Client, error) {
	runtimeCfg := cfg.Current()
	applyBridgeLogLevel(runtimeCfg)

	rcCfg := &runtimeCfg.RocketChat

	server := cmp.Or(cred.Server, rcCfg.DefaultServer)
	if server == "" {
		return nil, nil, errors.New("rocketchat: server is required")
	}

	bridgeCtx, cancel := context.WithCancel(ctx)

	r := &RocketChat{
		eventChan: eventChan,
		cfg:       cfg,
		onConnect: onConnect,
		ctx:       bridgeCtx,
		cancel:    cancel,
		initDone:  make(chan struct{}),
	}

	r.initCaches()

	defer close(r.initDone)

	opts := r.buildClientOptions(runtimeCfg, onWsDisconnect)

	rcCred := rocketchatclient.Credentials{
		Server:        server,
		Login:         cred.Login,
		Pass:          cred.Pass,
		Token:         cred.Token,
		TwoFactorCode: cred.MFAToken,
		NoTLS:         rcCfg.Insecure,
		SkipTLSVerify: rcCfg.SkipTLSVerify,
	}

	rc, err := rocketchatclient.New(bridgeCtx, rcCred, r, opts...)
	if err != nil {
		r.loggedOut.Store(true)
		cancel()

		if errors.Is(err, rocketchatclient.ErrAuthExpired) {
			return nil, nil, bridge.WrapAuthExpired(err)
		}

		return nil, nil, err
	}

	return r.finalizeStartup(rc, cfg, onWsDisconnect)
}

func (r *RocketChat) finalizeStartup(rc *rocketchatclient.Client, cfg *config.Config, onWsDisconnect []func(error)) (bridge.Bridger, *rocketchatclient.Client, error) {
	r.rc = rc
	r.host = parseServerHost(rc.BaseURL())

	setLogLevels := r.makeLogLevelSetter(rc)
	// Register and reconcile immediately under a shared lock in case a live
	// reload occurred during rocketchatclient.New.
	r.unregisterReloadHook = bridge.RegisterAndReconcileReloadHook(cfg, setLogLevels)

	if r.authExpired.Load() {
		r.abortStartup(rc)

		return nil, nil, r.storedAuthExpiredErr()
	}

	r.connected.Store(true)
	r.initialLoginDone.Store(true)

	// Re-check after publishing initialLoginDone in case ErrAuthExpired fired in the
	// narrow window right before initialLoginDone became true.
	if r.authExpired.Load() {
		r.connected.Store(false)

		var onDisconnect func(error)
		if len(onWsDisconnect) > 0 {
			onDisconnect = onWsDisconnect[0]
		}

		r.notifyAuthExpired(onDisconnect, r.storedAuthExpiredErr())
	}

	return r, rc, nil
}

func (r *RocketChat) abortStartup(rc *rocketchatclient.Client) {
	r.workerMu.Lock()
	r.loggedOut.Store(true)
	r.workerMu.Unlock()

	r.connected.Store(false)

	if r.unregisterReloadHook != nil {
		r.unregisterReloadHook()
	}

	r.cancel()
	r.wg.Wait()

	if rc != nil {
		rc.Logout()
	}

	r.purgeCaches()
}

func (r *RocketChat) goTracked(fn func()) bool {
	r.workerMu.Lock()
	if r.loggedOut.Load() || r.ctx.Err() != nil {
		r.workerMu.Unlock()

		return false
	}

	r.wg.Add(1)
	r.workerMu.Unlock()

	go func() {
		defer r.wg.Done()

		fn()
	}()

	return true
}

func (r *RocketChat) buildClientOptions(runtimeCfg *config.RuntimeConfig, onWsDisconnect []func(error)) []rocketchatclient.Option {
	clientLogLevel, apiLogLevel, redactLogLevel := r.logState.ResolveWithRedact(logger, "rocketchatclient", runtimeCfg, &runtimeCfg.RocketChat.SharedConfig)

	opts := []rocketchatclient.Option{
		rocketchatclient.WithOnDisconnect(r.disconnectHandler(onWsDisconnect)),
		rocketchatclient.WithReconnectMessageSyncLimit(reconnectSyncLimit(&runtimeCfg.RocketChat)),
		rocketchatclient.WithLogLevel(clientLogLevel),
		rocketchatclient.WithLogAPICalls(apiLogLevel),
		rocketchatclient.WithRedactMessageLogs(redactLogLevel),
	}
	if runtimeCfg.ClientTimeout > 0 {
		opts = append(opts, rocketchatclient.WithTimeout(time.Duration(runtimeCfg.ClientTimeout)*time.Second))
	}

	if config.UserAgent != "" {
		opts = append(opts, rocketchatclient.WithUserAgent(config.UserAgent))
	}

	return opts
}

func (r *RocketChat) initCaches() {
	r.msgRoomCache, _ = lru.New[string, string](msgRoomCacheSize)
	r.msgTextCache, _ = lru.New[string, string](msgTextCacheSize)
	r.msgAuthorCache, _ = lru.New[string, rocketchatclient.UserRef](msgTextCacheSize)
	r.msgParentCache, _ = lru.New[string, cachedParent](msgRoomCacheSize)
	r.msgThreadCache, _ = lru.New[string, string](msgRoomCacheSize)
	r.msgLastSentCache, _ = lru.New[string, string](10)
	r.lastTypingSent, _ = lru.New[string, int64](typingCacheSize)
	r.roomMeta = make(map[string]roomSnapshot)
}

func (r *RocketChat) recordAuthExpired(err error) error {
	if err == nil {
		err = rocketchatclient.ErrAuthExpired
	}

	wrapped := bridge.WrapAuthExpired(err)

	r.authErrMu.Lock()
	if r.authExpiredErr == nil {
		r.authExpiredErr = wrapped
	}

	stored := r.authExpiredErr
	r.authErrMu.Unlock()

	r.authExpired.Store(true)
	r.connected.Store(false)

	return stored
}

func (r *RocketChat) storedAuthExpiredErr() error {
	r.authErrMu.Lock()
	err := r.authExpiredErr
	r.authErrMu.Unlock()

	if err != nil {
		return err
	}

	return bridge.WrapAuthExpired(rocketchatclient.ErrAuthExpired)
}

func (r *RocketChat) notifyAuthExpired(onDisconnect func(error), err error) {
	if onDisconnect == nil || r.loggedOut.Load() {
		return
	}

	if r.authNotified.CompareAndSwap(false, true) {
		onDisconnect(err)
	}
}

func (r *RocketChat) disconnectHandler(onWsDisconnect []func(error)) func(error) {
	var onDisconnect func(error)
	if len(onWsDisconnect) > 0 {
		onDisconnect = onWsDisconnect[0]
	}

	return func(err error) {
		if r.loggedOut.Load() {
			return
		}

		if errors.Is(err, rocketchatclient.ErrAuthExpired) {
			wrapped := r.recordAuthExpired(err)
			if r.initialLoginDone.Load() {
				r.notifyAuthExpired(onDisconnect, wrapped)
			}

			return
		}

		if !r.initialLoginDone.Load() || !r.ready.Load() || r.authExpired.Load() {
			return
		}

		if errors.Is(err, rocketchatclient.ErrRoutineReconnect) {
			err = bridge.WrapRoutineReconnect(err)
		}

		if onDisconnect != nil {
			onDisconnect(err)
		}
	}
}

func reconnectSyncLimit(rcCfg *config.RocketChatConfig) time.Duration {
	if rcCfg == nil {
		return defaultHeavySyncThreshold
	}

	if rcCfg.ForceSyncOnReconnect {
		return -1
	}

	if rcCfg.HeavySyncThreshold > 0 {
		return rcCfg.HeavySyncThreshold
	}

	return defaultHeavySyncThreshold
}

func applyBridgeLogLevel(runtimeCfg *config.RuntimeConfig) {
	switch {
	case runtimeCfg.Trace:
		logger.Logger.SetLevel(logrus.TraceLevel)
	case runtimeCfg.Debug:
		logger.Logger.SetLevel(logrus.DebugLevel)
	default:
		logger.Logger.SetLevel(logrus.InfoLevel)
	}
}

func (r *RocketChat) redactLogs() bool {
	return r != nil && r.cfg.RedactMessageLogsEnabled()
}

func (r *RocketChat) redactErr(err error) error {
	return config.RedactLogError(r.redactLogs(), err)
}

func (r *RocketChat) makeLogLevelSetter(rc *rocketchatclient.Client) func(*config.RuntimeConfig) {
	return func(runtimeCfg *config.RuntimeConfig) {
		applyBridgeLogLevel(runtimeCfg)
		r.logState.Apply(logger, "rocketchatclient", rc, runtimeCfg, &runtimeCfg.RocketChat.SharedConfig)
		rc.SetReconnectMessageSyncLimit(reconnectSyncLimit(&runtimeCfg.RocketChat))
	}
}

// Ready implements rocketchatclient.Handler.
func (r *RocketChat) Ready() {
	select {
	case <-r.initDone:
	case <-r.ctx.Done():
		return
	}

	if r.rc == nil || r.loggedOut.Load() || r.authExpired.Load() || r.ctx.Err() != nil {
		return
	}

	r.readyOnce.Do(func() {
		r.seedRoomMeta()

		if r.loggedOut.Load() || r.authExpired.Load() || r.ctx.Err() != nil {
			return
		}

		r.ready.Store(true)

		if r.onConnect != nil {
			r.goTracked(func() {
				if r.loggedOut.Load() || r.authExpired.Load() || r.ctx.Err() != nil {
					return
				}

				r.onConnect()
			})
		}
	})
}

func (r *RocketChat) seedRoomMeta() {
	rooms := r.rc.Rooms()
	next := make(map[string]roomSnapshot, len(rooms))

	for _, room := range rooms {
		next[room.ID] = roomSnapshot{
			name:  r.roomName(room),
			topic: room.Topic,
			isDM:  r.isOneToOneDM(room),
		}
	}

	r.roomMetaMu.Lock()
	r.roomMeta = next
	r.roomMetaMu.Unlock()
}

func (r *RocketChat) removeRoomMeta(roomID string) (roomSnapshot, bool) {
	r.roomMetaMu.Lock()
	snap, existed := r.roomMeta[roomID]
	delete(r.roomMeta, roomID)
	r.roomMetaMu.Unlock()

	return snap, existed
}

// UsersReady implements bridge.AsyncUserLoader.
func (r *RocketChat) UsersReady() bool {
	return r.usersReady.Load()
}

// UsersPartial implements bridge.PartialUserLoader.
func (r *RocketChat) UsersPartial() (bool, int) {
	if r.rc == nil {
		return false, 0
	}

	return r.rc.UsersPartial()
}

// OnUsersLoaded implements rocketchatclient.UsersLoadedHandler.
func (r *RocketChat) OnUsersLoaded() {
	if r.loggedOut.Load() || r.authExpired.Load() || r.ctx.Err() != nil {
		return
	}

	r.usersReady.Store(true)
	r.sendEvent(&bridge.Event{
		Type: "users_loaded",
		Data: &bridge.UsersLoadedEvent{},
	})
}

// OnReconnect implements rocketchatclient.ReconnectHandler.
func (r *RocketChat) OnReconnect(downtime time.Duration) {
	if !r.ready.Load() || r.loggedOut.Load() || r.authExpired.Load() || r.ctx.Err() != nil {
		return
	}

	if r.eventChan != nil {
		r.sendEvent(&bridge.Event{
			Type: "reconnect",
			Data: &bridge.ReconnectEvent{},
		})
	}

	rcCfg := r.cfg.RocketChat()

	thresh := rcCfg.HeavySyncThreshold
	if thresh <= 0 {
		thresh = defaultHeavySyncThreshold
	}

	if !rcCfg.ForceSyncOnReconnect && downtime < thresh {
		if r.rc != nil {
			r.seedRoomMeta()
		}

		return
	}

	if r.onConnect == nil {
		if r.rc != nil {
			r.seedRoomMeta()
		}

		return
	}

	r.scheduleHeavyReconnect(downtime)
}

func (r *RocketChat) scheduleHeavyReconnect(downtime time.Duration) {
	r.reconnectMu.Lock()
	r.reconnectDowntime = max(r.reconnectDowntime, downtime)

	if r.reconnectRunning {
		r.reconnectPending = true
		r.reconnectMu.Unlock()

		return
	}

	r.reconnectRunning = true
	r.reconnectMu.Unlock()

	if !r.goTracked(r.runHeavyReconnect) {
		r.finishHeavyReconnect()
	}
}

func (r *RocketChat) runHeavyReconnect() {
	for {
		r.reconnectMu.Lock()
		downtime := r.reconnectDowntime
		r.reconnectDowntime = 0
		r.reconnectPending = false
		r.reconnectMu.Unlock()

		if r.loggedOut.Load() || r.authExpired.Load() || r.ctx.Err() != nil {
			r.finishHeavyReconnect()

			return
		}

		if r.rc != nil {
			const reconnectRoomsFreshWindow = 30 * time.Second

			err := r.rc.RefreshRoomsAndSubsIfStale(r.ctx, reconnectRoomsFreshWindow)
			if err != nil {
				logger.Debugf("rocketchat reconnect room refresh failed: %v", r.redactErr(err))
			}

			if r.loggedOut.Load() || r.authExpired.Load() || r.ctx.Err() != nil {
				r.finishHeavyReconnect()

				return
			}

			r.seedRoomMeta()
		}

		logger.Infof("rocketchat sync recovered after %s, triggering channel synchronization", downtime.Round(time.Second))

		r.onConnect()

		r.reconnectMu.Lock()
		if !r.reconnectPending || r.loggedOut.Load() || r.authExpired.Load() || r.ctx.Err() != nil {
			r.reconnectRunning = false
			r.reconnectPending = false
			r.reconnectMu.Unlock()

			return
		}
		r.reconnectMu.Unlock()
	}
}

func (r *RocketChat) finishHeavyReconnect() {
	r.reconnectMu.Lock()
	r.reconnectRunning = false
	r.reconnectPending = false
	r.reconnectMu.Unlock()
}

func timestampMillis(ts rocketchatclient.Timestamp) int64 {
	if ts.Time.IsZero() {
		return 0
	}

	return ts.Time.UnixMilli()
}

// OnMessage implements rocketchatclient.Handler.
func (r *RocketChat) OnMessage(msg *rocketchatclient.Message) {
	if !r.ready.Load() || msg == nil || msg.RoomID == "" {
		return
	}

	r.cacheMessageMeta(msg)

	room, ok := r.rc.Room(msg.RoomID)
	isDM := ok && r.isOneToOneDM(room)
	text, msgType := r.formatIncomingText(r.ctx, msg, isDM)
	files := r.extractFiles(msg)

	if text == "" && len(files) == 0 {
		return
	}

	sender := r.senderInfo(r.ctx, msg.User)
	createAt := timestampMillis(msg.Timestamp)

	if text != "" {
		r.dispatchText(msg.RoomID, msg.ID, msg.ThreadID, "", msgType, text, sender, createAt)
	}

	if len(files) > 0 {
		r.dispatchFiles(msg.RoomID, msg.ID, msg.ThreadID, files, sender, createAt)
	}
}

// OnEdit implements rocketchatclient.Handler.
func (r *RocketChat) OnEdit(msg *rocketchatclient.Message) {
	if !r.ready.Load() || msg == nil || msg.RoomID == "" {
		return
	}

	sender := r.senderInfo(r.ctx, msg.User)
	rcCfg := r.cfg.RocketChat()

	r.msgParentCache.Remove(msg.ID)
	r.cacheMessageMeta(msg)
	r.refreshLastSentOnEdit(r.ctx, msg.RoomID, msg.ID, msg.Text)

	if sender.Me && rcCfg.DisableShowOwnModified {
		return
	}

	room, ok := r.rc.Room(msg.RoomID)
	isDM := ok && r.isOneToOneDM(room)
	text, msgType := r.formatIncomingText(r.ctx, msg, isDM)

	text = utils.AppendMessageSuffix(text, utils.FormatActionSuffix(utils.SuffixEdited, rcCfg.Formatter.Unicode))

	r.dispatchText(msg.RoomID, msg.ID, msg.ThreadID, "post_edited", msgType, text, sender, timestampMillis(msg.Timestamp))
}

// OnPin implements rocketchatclient.PinHandler.
func (r *RocketChat) OnPin(msg *rocketchatclient.Message) {
	if !r.ready.Load() || msg == nil || msg.RoomID == "" {
		return
	}

	r.cacheMessageMeta(msg)

	senderRef := msg.User
	if msg.PinnedBy != nil && (msg.PinnedBy.ID != "" || msg.PinnedBy.Username != "") {
		senderRef = *msg.PinnedBy
	}

	sender := r.senderInfo(r.ctx, senderRef)
	rcCfg := r.cfg.RocketChat()
	room, ok := r.rc.Room(msg.RoomID)
	isDM := ok && r.isOneToOneDM(room)

	rawEmpty := r.rawIncomingText(msg) == ""
	formatMsg := msg

	if rawEmpty && msg.File != nil && msg.File.Name != "" {
		cp := *msg
		cp.Text = msg.File.Name
		formatMsg = &cp
		rawEmpty = false
	}

	text, msgType := r.formatIncomingText(r.ctx, formatMsg, isDM)
	if rawEmpty {
		text = strings.TrimLeft(text, " ")
	}

	kind := utils.SuffixUnpinned
	if msg.Pinned {
		kind = utils.SuffixPinned
	}

	text = utils.AppendMessageSuffix(text, utils.FormatActionSuffix(kind, rcCfg.Formatter.Unicode))

	r.dispatchText(msg.RoomID, msg.ID, msg.ThreadID, "post_edited", msgType, text, sender, pinEventTimestampMillis(msg))
}

func pinEventTimestampMillis(msg *rocketchatclient.Message) int64 {
	if msg.Pinned && msg.PinnedAt != nil && !msg.PinnedAt.Time.IsZero() {
		return msg.PinnedAt.Time.UnixMilli()
	}

	if !msg.UpdatedAt.Time.IsZero() {
		return msg.UpdatedAt.Time.UnixMilli()
	}

	if msg.PinnedAt != nil && !msg.PinnedAt.Time.IsZero() {
		return msg.PinnedAt.Time.UnixMilli()
	}

	return timestampMillis(msg.Timestamp)
}

// OnDelete implements rocketchatclient.Handler.
func (r *RocketChat) OnDelete(roomID, msgID string) {
	if !r.ready.Load() || roomID == "" || msgID == "" {
		return
	}

	rcCfg := r.cfg.RocketChat()

	authorRef, hasAuthor := r.msgAuthorCache.Get(msgID)
	text, _ := r.msgTextCache.Get(msgID)
	parentID := r.lookupDeleteParentID(msgID)

	r.evictDeletedMessageCaches(msgID, true)

	if hasAuthor && authorRef.ID == r.rc.UserID() && rcCfg.DisableShowOwnModified {
		return
	}

	summary := ""
	if text != "" {
		summary = r.formatSummary(text, rcCfg.ShortenRepliesTo, "")
	}

	summary = utils.AppendMessageSuffix(summary, utils.FormatActionSuffix(utils.SuffixDeleted, rcCfg.Formatter.Unicode))

	var sender *bridge.UserInfo
	if hasAuthor {
		sender = r.senderInfo(r.ctx, authorRef)
	} else {
		sender = &bridge.UserInfo{
			Nick:  protocolName,
			User:  protocolName,
			Ghost: true,
		}
	}

	r.dispatchText(roomID, msgID, parentID, "post_deleted", "", summary, sender, time.Now().UnixMilli())
}

func (r *RocketChat) lookupDeleteParentID(msgID string) string {
	if parentID, ok := r.msgThreadCache.Get(msgID); ok && parentID != "" {
		return parentID
	}

	if cp, ok := r.msgParentCache.Get(msgID); ok && cp.threadID != "" {
		return cp.threadID
	}

	return ""
}

func (r *RocketChat) evictDeletedMessageCaches(msgID string, includeAuthor bool) {
	if includeAuthor {
		r.msgAuthorCache.Remove(msgID)
	}

	r.msgRoomCache.Remove(msgID)
	r.msgTextCache.Remove(msgID)
	r.msgParentCache.Remove(msgID)
	r.msgThreadCache.Remove(msgID)
	r.msgLastSentCache.Remove(msgID)
}

func (r *RocketChat) refreshLastSentOnEdit(ctx context.Context, roomID, msgID, text string) {
	if msgID == "" || r.msgLastSentCache == nil {
		return
	}

	if _, ok := r.msgLastSentCache.Peek(msgID); !ok {
		return
	}

	name := cmp.Or(r.GetChannelName(ctx, roomID), roomID)
	summary := r.formatSummary(text, lastSentSummaryLen, "@")
	r.msgLastSentCache.Add(msgID, name+": "+summary)
}

// OnReaction implements rocketchatclient.Handler.
func (r *RocketChat) OnReaction(ev *rocketchatclient.ReactionEvent) {
	if !r.ready.Load() || ev == nil || ev.RoomID == "" || ev.MessageID == "" {
		return
	}

	rcCfg := r.cfg.RocketChat()
	if !rcCfg.ShowOwnReactions && ev.UserID != "" && ev.UserID == r.rc.UserID() {
		return
	}

	sender := r.reactionSender(ev)
	if sender == nil || (sender.Me && !rcCfg.ShowOwnReactions) {
		return
	}

	r.msgRoomCache.Add(ev.MessageID, ev.RoomID)

	parentID, parentUser, text := r.reactionParentContext(r.ctx, ev.MessageID, rcCfg)
	emoji := strings.Trim(ev.Emoji, ":")
	room, ok := r.rc.Room(ev.RoomID)

	var (
		receiver *bridge.UserInfo
		chType   string
	)

	if ok && r.isOneToOneDM(room) {
		receiver = r.dmReceiver(r.ctx, room, sender)
		chType = "D"
	} else {
		chType = r.channelType(room)
	}

	r.emitReaction(ev, sender, receiver, parentUser, parentID, chType, emoji, text)
}

func (r *RocketChat) reactionParentContext(ctx context.Context, msgID string, rcCfg *config.RocketChatConfig) (string, *bridge.UserInfo, string) {
	if rcCfg.HideReactions {
		if cp, ok := r.msgParentCache.Get(msgID); ok {
			return cp.threadID, cp.author, ""
		}

		return r.cachedReactionParent(msgID)
	}

	cp, ok := r.resolveParentContext(ctx, msgID)
	if !ok {
		return "", nil, ""
	}

	text := ""
	if !rcCfg.HideReplies {
		text = cp.reply
	}

	return cp.threadID, cp.author, text
}

func (r *RocketChat) cachedReactionParent(msgID string) (string, *bridge.UserInfo, string) {
	var (
		threadID  string
		authorRef rocketchatclient.UserRef
	)

	if r.rc != nil {
		if msg, ok := r.rc.CachedMessage(msgID); ok && msg != nil {
			threadID = msg.ThreadID
			authorRef = msg.User
		}
	}

	if threadID == "" && r.msgThreadCache != nil {
		if cachedThread, ok := r.msgThreadCache.Get(msgID); ok {
			threadID = cachedThread
		}
	}

	if authorRef.ID == "" && authorRef.Username == "" && r.msgAuthorCache != nil {
		if cachedAuthor, ok := r.msgAuthorCache.Get(msgID); ok {
			authorRef = cachedAuthor
		}
	}

	return threadID, r.cachedSenderInfo(authorRef), ""
}

func (r *RocketChat) cachedClientUser(ref rocketchatclient.UserRef) *rocketchatclient.User {
	if r.rc == nil {
		return nil
	}

	if ref.ID != "" {
		if u, ok := r.rc.User(ref.ID); ok {
			return u
		}
	}

	if ref.Username != "" {
		if u, ok := r.rc.UserByUsername(ref.Username); ok {
			return u
		}
	}

	return nil
}

func (r *RocketChat) cachedSenderInfo(ref rocketchatclient.UserRef) *bridge.UserInfo {
	if ref.ID == "" && ref.Username == "" {
		return nil
	}

	if u := r.cachedClientUser(ref); u != nil {
		return r.toBridgeUser(u)
	}

	meID := ""
	if r.rc != nil {
		meID = r.rc.UserID()
	}

	isMe := ref.ID != "" && ref.ID == meID
	if isMe && r.rc != nil {
		return r.GetMe()
	}

	nick := cmp.Or(ref.Username, ref.ID)
	realName := cmp.Or(ref.Name, nick)

	return &bridge.UserInfo{
		Nick:      nick,
		User:      ref.ID,
		Real:      realName,
		Username:  ref.Username,
		FirstName: ref.Name,
		Ghost:     !isMe,
		Me:        isMe,
	}
}

func (r *RocketChat) emitReaction(ev *rocketchatclient.ReactionEvent, sender, receiver, parentUser *bridge.UserInfo, parentID, chType, emoji, text string) {
	data := bridge.ReactionAddEvent{
		ChannelID:   ev.RoomID,
		MessageID:   ev.MessageID,
		ParentID:    parentID,
		ParentUser:  parentUser,
		Receiver:    receiver,
		Sender:      sender,
		Reaction:    emoji,
		ChannelType: chType,
		Message:     text,
	}

	if ev.Added {
		r.sendEvent(&bridge.Event{
			Type: "reaction_add",
			Data: &data,
		})

		return
	}

	rem := bridge.ReactionRemoveEvent(data)
	r.sendEvent(&bridge.Event{
		Type: "reaction_remove",
		Data: &rem,
	})
}

const handlerCallTimeout = 10 * time.Second

func (r *RocketChat) getUserBounded(userID string) *bridge.UserInfo {
	return r.getUserBoundedCtx(r.ctx, userID)
}

func (r *RocketChat) getUserBoundedCtx(ctx context.Context, userID string) *bridge.UserInfo {
	if userID == "" {
		return nil
	}

	if u, ok := r.rc.User(userID); ok {
		return r.toBridgeUser(u)
	}

	callCtx, cancel := context.WithTimeout(ctx, handlerCallTimeout)
	defer cancel()

	return r.GetUser(callCtx, userID)
}

func (r *RocketChat) getUserByUsernameBounded(username string) *bridge.UserInfo {
	if username == "" {
		return nil
	}

	if u, ok := r.rc.UserByUsername(username); ok {
		return r.toBridgeUser(u)
	}

	ctx, cancel := context.WithTimeout(r.ctx, handlerCallTimeout)
	defer cancel()

	return r.GetUserByUsername(ctx, username)
}

func (r *RocketChat) reactionSender(ev *rocketchatclient.ReactionEvent) *bridge.UserInfo {
	if ev.UserID != "" {
		if u := r.getUserBounded(ev.UserID); u != nil {
			return u
		}
	}

	if ev.Username != "" {
		if u := r.getUserByUsernameBounded(ev.Username); u != nil {
			return u
		}
	}

	if ev.UserID == "" && ev.Username == "" {
		return nil
	}

	id := cmp.Or(ev.UserID, ev.Username)
	nick := cmp.Or(ev.Username, ev.UserID)

	return &bridge.UserInfo{
		Nick:     nick,
		User:     id,
		Real:     nick,
		Username: ev.Username,
		Ghost:    id != r.rc.UserID(),
		Me:       id == r.rc.UserID(),
	}
}

// OnRoomChange implements rocketchatclient.Handler.
func (r *RocketChat) OnRoomChange(room *rocketchatclient.Room) {
	if !r.ready.Load() || room == nil || room.ID == "" {
		return
	}

	newName := r.roomName(room)

	r.roomMetaMu.Lock()
	prev, seen := r.roomMeta[room.ID]
	r.roomMeta[room.ID] = roomSnapshot{
		name:  newName,
		topic: room.Topic,
		isDM:  r.isOneToOneDM(room),
	}
	r.roomMetaMu.Unlock()

	if seen && !r.isOneToOneDM(room) && newName != "" && newName != prev.name {
		r.sendEvent(&bridge.Event{
			Type: "channel_update",
			Data: &bridge.ChannelUpdateEvent{
				ChannelID:   room.ID,
				Name:        newName,
				DisplayName: cmp.Or(room.FName, room.Name),
			},
		})
	}

	topicChanged := seen && room.Topic != prev.topic
	initialTopic := !seen && !r.isOneToOneDM(room) && room.Topic != "" && r.cfg.RocketChat().ShowTopic

	if topicChanged || initialTopic {
		userID := ""
		if room.Owner != nil {
			userID = room.Owner.ID
		}

		r.sendEvent(&bridge.Event{
			Type: "channel_topic",
			Data: &bridge.ChannelTopicEvent{
				ChannelID: room.ID,
				Text:      room.Topic,
				UserID:    userID,
			},
		})
	}
}

// OnRoomRemove implements rocketchatclient.RoomRemoveHandler.
func (r *RocketChat) OnRoomRemove(roomID string) {
	if roomID == "" {
		return
	}

	snap, existed := r.removeRoomMeta(roomID)
	if !r.ready.Load() || !existed || snap.isDM {
		return
	}

	r.sendEvent(&bridge.Event{
		Type: "channel_delete",
		Data: &bridge.ChannelDeleteEvent{
			ChannelID: roomID,
		},
	})
}

// OnMember implements rocketchatclient.MemberHandler.
func (r *RocketChat) OnMember(ev *rocketchatclient.MemberEvent) {
	if !r.ready.Load() || ev == nil || ev.RoomID == "" {
		return
	}

	if room, ok := r.rc.Room(ev.RoomID); ok && r.isOneToOneDM(room) {
		return
	}

	target := r.memberTargetUser(ev)
	if target == nil {
		return
	}

	var actor *bridge.UserInfo
	if ev.Sender != "" {
		actor = r.getUserBounded(ev.Sender)
	}

	if actor == nil {
		actor = &bridge.UserInfo{Nick: "system"}
	}

	createAt := time.Now().UnixMilli()
	if !ev.Timestamp.IsZero() {
		createAt = ev.Timestamp.UnixMilli()
	}

	switch ev.Action {
	case "join":
		r.sendEvent(&bridge.Event{
			Type: "channel_add",
			Data: &bridge.ChannelAddEvent{
				Adder:     actor,
				Added:     []*bridge.UserInfo{target},
				ChannelID: ev.RoomID,
				CreateAt:  createAt,
			},
		})
	case "leave":
		r.sendEvent(&bridge.Event{
			Type: "channel_remove",
			Data: &bridge.ChannelRemoveEvent{
				Remover:   actor,
				Removed:   []*bridge.UserInfo{target},
				ChannelID: ev.RoomID,
				CreateAt:  createAt,
			},
		})
	}
}

func (r *RocketChat) memberTargetUser(ev *rocketchatclient.MemberEvent) *bridge.UserInfo {
	if ev.UserID == r.rc.UserID() {
		return r.GetMe()
	}

	if ev.UserID != "" {
		if u := r.getUserBounded(ev.UserID); u != nil {
			return u
		}
	}

	if ev.Username != "" {
		if u := r.getUserByUsernameBounded(ev.Username); u != nil {
			return u
		}
	}

	if ev.UserID == "" && ev.Username == "" {
		return nil
	}

	id := cmp.Or(ev.UserID, ev.Username)
	nick := cmp.Or(ev.Username, ev.UserID)

	return &bridge.UserInfo{
		Nick:     nick,
		User:     id,
		Real:     nick,
		Username: ev.Username,
		Ghost:    id != r.rc.UserID(),
		Me:       id == r.rc.UserID(),
	}
}

// OnPresence implements rocketchatclient.Handler.
func (r *RocketChat) OnPresence(userID, status string) {
	if !r.ready.Load() || userID == "" {
		return
	}

	r.sendEvent(&bridge.Event{
		Type: "status_change",
		Data: &bridge.StatusChangeEvent{
			UserID: userID,
			Status: status,
		},
	})
}

// OnUserUpdate implements rocketchatclient.UserUpdateHandler.
func (r *RocketChat) OnUserUpdate(u *rocketchatclient.User) {
	if !r.ready.Load() || r.loggedOut.Load() || r.authExpired.Load() || u == nil || u.ID == "" {
		return
	}

	info := r.toBridgeUser(u)
	if info == nil {
		return
	}

	r.sendEvent(&bridge.Event{
		Type: "user_updated",
		Data: &bridge.UserUpdateEvent{
			User: info,
		},
	})
}

// OnTyping implements rocketchatclient.TypingHandler.
func (r *RocketChat) OnTyping(roomID, username string) {
	if !r.ready.Load() || roomID == "" || username == "" {
		return
	}

	if r.cfg != nil && !r.cfg.Current().EnableTyping {
		return
	}

	u, ok := r.rc.UserByUsername(username)
	if !ok {
		return
	}

	sender := r.toBridgeUser(u)
	if sender == nil || sender.Me {
		return
	}

	room, ok := r.rc.Room(roomID)
	channelType := ""
	receiver := r.GetMe()

	if ok && r.isOneToOneDM(room) {
		channelType = "D"
	}

	r.sendEvent(&bridge.Event{
		Type: "typing",
		Data: &bridge.TypingEvent{
			ChannelID:   roomID,
			ChannelType: channelType,
			Receiver:    receiver,
			Sender:      sender,
		},
	})
}

// OnInvite implements rocketchatclient.InviteHandler.
func (r *RocketChat) OnInvite(inv *rocketchatclient.Invitation) {
	if !r.ready.Load() || inv == nil || inv.RoomID == "" {
		return
	}

	var inviter *bridge.UserInfo
	if inv.Sender != "" {
		inviter = r.getUserByUsernameBounded(inv.Sender)
		if inviter == nil {
			inviter = &bridge.UserInfo{
				Nick:     inv.Sender,
				User:     inv.Sender,
				Username: inv.Sender,
				Ghost:    true,
			}
		}
	}

	r.sendEvent(&bridge.Event{
		Type: "channel_invite",
		Data: &bridge.ChannelInviteEvent{
			Inviter:   inviter,
			ChannelID: inv.RoomID,
			Name:      inv.RoomName,
			Direct:    inv.Direct,
		},
	})
}

func (r *RocketChat) dmReceiver(ctx context.Context, room *rocketchatclient.Room, sender *bridge.UserInfo) *bridge.UserInfo {
	receiver := r.GetMe()
	if sender != nil && sender.Me {
		if peer := r.dmPeer(ctx, room); peer != nil {
			receiver = peer
		}
	}

	if receiver == nil {
		receiver = sender
	}

	return receiver
}

func (r *RocketChat) dispatchText(roomID, msgID, parentID, eventType, msgType, text string, sender *bridge.UserInfo, createAt int64) {
	room, ok := r.rc.Room(roomID)
	if ok && r.isOneToOneDM(room) {
		r.sendEvent(&bridge.Event{
			Type: "direct_message",
			Data: &bridge.DirectMessageEvent{
				Text:      text,
				ChannelID: roomID,
				Receiver:  r.dmReceiver(r.ctx, room, sender),
				Sender:    sender,
				MessageID: msgID,
				Event:     eventType,
				ParentID:  parentID,
				CreateAt:  createAt,
			},
		})

		return
	}

	r.sendEvent(&bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			Text:        text,
			ChannelID:   roomID,
			Sender:      sender,
			MessageType: msgType,
			ChannelType: r.channelType(room),
			MessageID:   msgID,
			Event:       eventType,
			ParentID:    parentID,
			CreateAt:    createAt,
		},
	})
}

func (r *RocketChat) dispatchFiles(roomID, msgID, parentID string, files []*bridge.File, sender *bridge.UserInfo, createAt int64) {
	if len(files) == 0 {
		return
	}

	room, ok := r.rc.Room(roomID)
	channelType := ""
	receiver := r.GetMe()

	if ok && r.isOneToOneDM(room) {
		channelType = "D"

		if sender != nil && sender.Me {
			if peer := r.dmPeer(r.ctx, room); peer != nil {
				receiver = peer
			}
		}
	}

	if receiver == nil {
		receiver = sender
	}

	r.sendEvent(&bridge.Event{
		Type: "file_event",
		Data: &bridge.FileEvent{
			Receiver:    receiver,
			Sender:      sender,
			ChannelID:   roomID,
			ChannelType: channelType,
			Files:       files,
			MessageID:   msgID,
			ParentID:    parentID,
			CreateAt:    createAt,
		},
	})
}

func (r *RocketChat) formatIncomingText(ctx context.Context, msg *rocketchatclient.Message, isDM bool) (string, string) {
	text := r.rawIncomingText(msg)
	rcCfg := r.cfg.RocketChat()

	if rcCfg.DisableDefaultMentions {
		text = utils.SanitizeDefaultMentions(text, rcCfg.Formatter.Unicode)
	}

	if !rcCfg.HideReplies && msg.ThreadID != "" {
		text = r.withParentPrefix(ctx, msg.ThreadID, text)
	}

	if msg.Type == "me" && text != "" {
		text = "\x01ACTION " + text + "\x01"
	}

	if !rcCfg.DisableDefaultMentions && !isDM && (roomMentionRegexp.MatchString(text) || hasRoomMention(msg)) {
		return text, "notice"
	}

	return text, ""
}

func (r *RocketChat) rawIncomingText(msg *rocketchatclient.Message) string {
	text := msg.Text
	if text == "" && msg.File != nil && len(msg.Attachments) > 0 {
		text = msg.Attachments[0].Description
	}

	text = r.resolveMentions(msg, text)

	if extra := r.formatRichAttachments(msg); extra != "" {
		if text != "" {
			text += "\n"
		}

		text += extra
	}

	return text
}

func (r *RocketChat) formatRichAttachments(msg *rocketchatclient.Message) string {
	if msg == nil || len(msg.Attachments) == 0 {
		return ""
	}

	rcCfg := r.cfg.RocketChat()
	prefixChar, spaceChar := "|", " "

	if rcCfg.Formatter.Unicode {
		prefixChar = "🮇"
		spaceChar = "\u00a0"
	}

	var sb strings.Builder

	for i := range msg.Attachments {
		att := &msg.Attachments[i]
		if !isRichAttachment(att) {
			continue
		}

		if sb.Len() == 0 {
			sb.WriteString(utils.AttachmentMarkerStart)
			sb.WriteByte('\n')
		}

		prefix := attachmentBarPrefix(att.Color, prefixChar, spaceChar, rcCfg.Formatter.EnableIRCHexColors)
		r.appendSingleAttachment(&sb, att, prefix, spaceChar, rcCfg)
	}

	if sb.Len() == 0 {
		return ""
	}

	sb.WriteString(utils.AttachmentMarkerEnd)

	return strings.TrimRight(sb.String(), "\n")
}

func isRichAttachment(att *rocketchatclient.Attachment) bool {
	if att == nil {
		return false
	}

	// File upload wrappers duplicate msg.File + Description; skip them unless rich fields exist.
	if strings.Contains(att.TitleLink, "/file-upload/") && att.Text == "" && att.AuthorName == "" && len(att.Fields) == 0 {
		return false
	}

	return att.AuthorName != "" || att.Title != "" || att.Text != "" || len(att.Fields) > 0
}

func attachmentBarPrefix(color, prefixChar, spaceChar string, enableHex bool) string {
	switch {
	case color == "danger":
		return "\x0304" + prefixChar + "\x0f" + spaceChar
	case color == "good":
		return "\x0303" + prefixChar + "\x0f" + spaceChar
	case color == "warning":
		return "\x0308" + prefixChar + "\x0f" + spaceChar
	case strings.HasPrefix(color, "#"):
		hex := strings.TrimPrefix(color, "#")
		if enableHex {
			return "\x02\x04" + strings.ToUpper(hex) + prefixChar + "\x0f" + spaceChar
		}

		return "\x02\x03" + utils.FindClosestIRCColor(hex) + prefixChar + "\x0f" + spaceChar
	default:
		return "\x02" + prefixChar + "\x0f" + spaceChar
	}
}

func (r *RocketChat) appendSingleAttachment(sb *strings.Builder, att *rocketchatclient.Attachment, prefix, spaceChar string, rcCfg *config.RocketChatConfig) {
	if att.AuthorName != "" {
		sb.WriteString(prefix + "@" + att.AuthorName + "\n")
	}

	if att.Title != "" {
		titleLine := "\x02" + att.Title + "\x02"
		if att.TitleLink != "" && !strings.Contains(att.TitleLink, "/file-upload/") {
			titleLine += spaceChar + r.rc.ResolveAttachmentURL(att.TitleLink)
		}

		sb.WriteString(prefix + titleLine + "\n")
	}

	if att.Text != "" {
		body := r.resolveMentions(nil, att.Text)
		for line := range strings.SplitSeq(body, "\n") {
			line = strings.TrimSuffix(line, "\r")
			if line != "" {
				sb.WriteString(prefix + line + "\n")
			}
		}
	}

	r.appendAttachmentFields(sb, att.Fields, prefix, rcCfg)
}

func (r *RocketChat) appendAttachmentFields(sb *strings.Builder, fields []rocketchatclient.AttachmentField, prefix string, rcCfg *config.RocketChatConfig) {
	maxShortLen := rcCfg.MessageAttachmentShortFieldMaxLineLength
	if maxShortLen <= 0 {
		maxShortLen = 100
	}

	var shortBuf strings.Builder

	flushShort := func() {
		if shortBuf.Len() > 0 {
			sb.WriteString(prefix + shortBuf.String() + "\n")
			shortBuf.Reset()
		}
	}

	for i := range fields {
		f := &fields[i]
		entry := f.Value

		if !rcCfg.MessageAttachmentOmitFieldTitles && f.Title != "" {
			entry = "\x02" + f.Title + "\x02: " + f.Value
		}

		if f.Short && !strings.Contains(entry, "\n") && shortBuf.Len()+len(entry)+3 <= maxShortLen {
			if shortBuf.Len() > 0 {
				shortBuf.WriteString(" | ")
			}

			shortBuf.WriteString(entry)

			continue
		}

		flushShort()

		for line := range strings.SplitSeq(entry, "\n") {
			line = strings.TrimSuffix(line, "\r")
			if line != "" {
				sb.WriteString(prefix + line + "\n")
			}
		}
	}

	flushShort()
}

func hasRoomMention(msg *rocketchatclient.Message) bool {
	if msg == nil {
		return false
	}

	for i := range msg.Mentions {
		m := &msg.Mentions[i]
		if m.ID == "all" || m.ID == "here" || m.Username == "all" || m.Username == "here" {
			return true
		}
	}

	return false
}

func (r *RocketChat) resolveMentions(msg *rocketchatclient.Message, text string) string {
	if !strings.Contains(text, "<@") {
		return text
	}

	var byID map[string]string
	if msg != nil && len(msg.Mentions) > 0 {
		byID = make(map[string]string, len(msg.Mentions))
		for i := range msg.Mentions {
			m := &msg.Mentions[i]
			if m.ID != "" && m.Username != "" {
				byID[m.ID] = m.Username
			}
		}
	}

	var sb strings.Builder

	for {
		idx := strings.Index(text, "<@")

		end := -1
		if idx >= 0 {
			end = strings.IndexByte(text[idx+2:], '>')
		}

		if idx < 0 || end < 0 {
			if sb.Len() == 0 {
				return text
			}

			sb.WriteString(text)

			return sb.String()
		}

		if sb.Len() == 0 {
			sb.Grow(len(text))
		}

		sb.WriteString(text[:idx])

		uid := strings.TrimPrefix(text[idx+2:idx+2+end], "!")
		if name, _, hasPipe := strings.Cut(uid, "|"); hasPipe {
			uid = name
		}

		resolved := r.resolveMentionName(byID, uid)
		if resolved != "" {
			sb.WriteByte('@')
			sb.WriteString(resolved)
		} else {
			sb.WriteString(text[idx : idx+2+end+1])
		}

		text = text[idx+2+end+1:]
	}
}

func (r *RocketChat) resolveMentionName(byID map[string]string, uid string) string {
	if uid == "" {
		return ""
	}

	if byID != nil {
		if name, ok := byID[uid]; ok {
			return name
		}
	}

	if u, ok := r.rc.User(uid); ok && u.Username != "" {
		return u.Username
	}

	return ""
}

func attachmentMatchesFile(att *rocketchatclient.Attachment, fileID string) bool {
	if att.MessageLink != "" || fileID == "" {
		return false
	}

	needle := "/file-upload/" + fileID

	for _, raw := range [...]string{att.TitleLink, att.ImageURL, att.AudioURL, att.VideoURL} {
		_, rest, ok := strings.Cut(raw, needle)
		if !ok {
			continue
		}

		if rest == "" || rest[0] == '/' || rest[0] == '?' {
			return true
		}
	}

	return false
}

func findFileAttachment(attachments []rocketchatclient.Attachment, fileID string, fallbackFirst bool) *rocketchatclient.Attachment {
	for i := range attachments {
		if attachmentMatchesFile(&attachments[i], fileID) {
			return &attachments[i]
		}
	}

	if fallbackFirst && len(attachments) > 0 && attachments[0].MessageLink == "" {
		att := &attachments[0]
		if cmp.Or(att.TitleLink, att.ImageURL, att.AudioURL, att.VideoURL) == "" {
			return att
		}
	}

	return nil
}

func (r *RocketChat) extractFiles(msg *rocketchatclient.Message) []*bridge.File {
	if msg == nil {
		return nil
	}

	if msg.File == nil && len(msg.Files) == 0 {
		return r.extractAttachmentFiles(msg.Attachments)
	}

	seen := make(map[string]struct{}, 1+len(msg.Files))

	var primaryAtt *rocketchatclient.Attachment
	if msg.File != nil {
		primaryAtt = findFileAttachment(msg.Attachments, msg.File.ID, true)
	}

	files := r.appendMessageFile(nil, seen, msg.File, primaryAtt)

	for i := range msg.Files {
		f := &msg.Files[i]
		if f.ID == "" {
			continue
		}

		if _, exists := seen[f.ID]; exists {
			continue
		}

		att := findFileAttachment(msg.Attachments, f.ID, len(files) == 0)
		files = r.appendMessageFile(files, seen, f, att)
	}

	if len(files) > 0 {
		return files
	}

	return r.extractAttachmentFiles(msg.Attachments)
}

func (r *RocketChat) appendMessageFile(files []*bridge.File, seen map[string]struct{}, f *rocketchatclient.File, att *rocketchatclient.Attachment) []*bridge.File {
	if f == nil || f.ID == "" {
		return files
	}

	if _, exists := seen[f.ID]; exists {
		return files
	}

	seen[f.ID] = struct{}{}

	fileURL := r.rc.DownloadURL(f.ID, f.Name)
	if fileURL == "" {
		return files
	}

	var (
		size     int64
		width    int
		height   int
		mimeType = f.Type
	)

	if att != nil {
		size = att.ImageSize
		mimeType = cmp.Or(mimeType, att.ImageType)

		if att.ImageDimensions != nil {
			width = att.ImageDimensions.Width
			height = att.ImageDimensions.Height
		}
	}

	return append(files, &bridge.File{
		Name:     cmp.Or(f.Name, f.ID),
		Size:     size,
		URL:      fileURL,
		MimeType: mimeType,
		Width:    width,
		Height:   height,
	})
}

func (r *RocketChat) extractAttachmentFiles(attachments []rocketchatclient.Attachment) []*bridge.File {
	var files []*bridge.File

	for i := range attachments {
		att := &attachments[i]
		if att.MessageLink != "" {
			continue
		}

		raw := cmp.Or(att.TitleLink, att.ImageURL, att.AudioURL, att.VideoURL)
		if !strings.Contains(raw, "/file-upload/") {
			continue
		}

		resolved := r.rc.ResolveAttachmentURL(raw)
		if resolved == "" {
			continue
		}

		var width, height int
		if att.ImageDimensions != nil {
			width = att.ImageDimensions.Width
			height = att.ImageDimensions.Height
		}

		files = append(files, &bridge.File{
			Name:     att.Title,
			Size:     att.ImageSize,
			URL:      resolved,
			MimeType: att.ImageType,
			Width:    width,
			Height:   height,
		})
	}

	return files
}

func (r *RocketChat) cacheMessageMeta(msg *rocketchatclient.Message) {
	if msg == nil || msg.ID == "" {
		return
	}

	if msg.RoomID != "" {
		r.msgRoomCache.Add(msg.ID, msg.RoomID)
	}

	if msg.User.ID != "" || msg.User.Username != "" {
		r.msgAuthorCache.Add(msg.ID, msg.User)
	}

	if msg.ThreadID != "" {
		r.msgThreadCache.Add(msg.ID, msg.ThreadID)
	}

	short := r.shortText(msg.Text)
	if short == "" {
		r.msgTextCache.Remove(msg.ID)

		return
	}

	r.msgTextCache.Add(msg.ID, short)
}

func (r *RocketChat) shortText(text string) string {
	line, rest, multiline := strings.Cut(text, "\n")
	if line == "" {
		return ""
	}

	truncated := multiline && strings.TrimSpace(rest) != ""

	limit := msgTextMaxBytes
	if n := r.cfg.RocketChat().ShortenRepliesTo; n > 0 {
		limit = min(n*4, msgTextMaxBytes)
	}

	if len(line) > limit {
		line = strings.ToValidUTF8(line[:limit], "")
		truncated = true
	}

	line = strings.Clone(line)

	if truncated {
		if r.cfg.RocketChat().Formatter.Unicode {
			line += "…"
		} else {
			line += "..."
		}
	}

	return line
}

func (r *RocketChat) resolveParentContext(ctx context.Context, parentID string) (cachedParent, bool) {
	if parentID == "" {
		return cachedParent{}, false
	}

	if cached, ok := r.msgParentCache.Get(parentID); ok {
		return cached, true
	}

	callCtx, cancel := context.WithTimeout(ctx, handlerCallTimeout)
	defer cancel()

	parentMsg, err := r.rc.ResolveMessage(callCtx, parentID)
	if err != nil || parentMsg == nil {
		return cachedParent{}, false
	}

	r.cacheMessageMeta(parentMsg)

	author := r.senderInfo(callCtx, parentMsg.User)

	nick := cmp.Or(parentMsg.User.Username, parentMsg.User.ID)
	if author != nil && author.Nick != "" {
		nick = author.Nick
	}

	rcCfg := r.cfg.RocketChat()
	summary := r.formatSummary(parentMsg.Text, rcCfg.ShortenRepliesTo, "@")

	if rcCfg.DisableDefaultMentions {
		summary = utils.SanitizeDefaultMentions(summary, rcCfg.Formatter.Unicode)
	}

	cp := cachedParent{
		threadID: parentMsg.ThreadID,
		author:   author,
		reply:    " (re @" + nick + ": " + summary + ")",
	}
	r.msgParentCache.Add(parentID, cp)

	return cp, true
}

func (r *RocketChat) withParentPrefix(ctx context.Context, parentID, text string) string {
	cp, ok := r.resolveParentContext(ctx, parentID)
	if !ok {
		return text
	}

	return strings.TrimRight(text, "\n") + cp.reply
}

func (r *RocketChat) formatSummary(msg string, maxLen int, uncounted string) string {
	fc := &r.cfg.RocketChat().Formatter
	unicode := fc.Unicode

	blockquoteChar := "|"

	switch {
	case fc.DisableMarkdownBlockQuote || fc.DisableMarkdown:
		blockquoteChar = utils.BlockQuoteCharDefault
	case fc.MarkdownBlockQuoteChar != "":
		blockquoteChar = fc.MarkdownBlockQuoteChar
	case unicode:
		blockquoteChar = "▕"
	}

	return utils.FormatAndShortenSummary(msg, utils.SummaryOpts{
		DisableMarkdown: fc.DisableMarkdown,
		DisableEmoji:    fc.DisableEmoji,
		CustomEmoji:     fc.CustomEmoji,
		BlockquoteChar:  blockquoteChar,
		InlineCodeChar:  fc.MarkdownInlineCode,
		LinkText:        fc.MarkdownLinkText,
		LinkURL:         fc.MarkdownLinkURL,
		MaxLength:       maxLen,
		UncountedPrefix: uncounted,
		Unicode:         unicode,
	})
}

func (r *RocketChat) sendEvent(ev *bridge.Event) {
	if !r.ready.Load() || r.loggedOut.Load() {
		return
	}

	select {
	case r.eventChan <- ev:
	case <-r.ctx.Done():
	}
}

func (r *RocketChat) senderInfo(ctx context.Context, ref rocketchatclient.UserRef) *bridge.UserInfo {
	if ref.ID != "" {
		if u := r.getUserBoundedCtx(ctx, ref.ID); u != nil {
			return u
		}
	}

	nick := cmp.Or(ref.Username, ref.ID)
	realName := cmp.Or(ref.Name, nick)

	return &bridge.UserInfo{
		Nick:      nick,
		User:      ref.ID,
		Real:      realName,
		Username:  ref.Username,
		FirstName: ref.Name,
		Ghost:     ref.ID != r.rc.UserID(),
		Me:        ref.ID == r.rc.UserID(),
	}
}

func (r *RocketChat) toBridgeUser(u *rocketchatclient.User) *bridge.UserInfo {
	if u == nil {
		return nil
	}

	rcCfg := r.cfg.RocketChat()

	nick := cmp.Or(u.Username, u.ID)
	if rcCfg.PreferNickname && isValidNick(u.Name) {
		nick = u.Name
	}

	realName := cmp.Or(u.Name, nick)
	meID := r.rc.UserID()

	const botRole = "bot"

	roles := strings.Join(u.Roles, ",")
	if u.Type == botRole && !slices.Contains(u.Roles, botRole) {
		if roles == "" {
			roles = botRole
		} else {
			roles += "," + botRole
		}
	}

	return &bridge.UserInfo{
		Nick:        nick,
		User:        u.ID,
		Real:        realName,
		Host:        r.serverHost(),
		Roles:       roles,
		DisplayName: u.Name,
		Ghost:       u.ID != meID,
		Me:          u.ID == meID,
		Username:    u.Username,
		FirstName:   u.Name,
		MentionKeys: mentionKeysForUser(u, nick, u.ID == meID),
	}
}

func parseServerHost(base string) string {
	if base == "" {
		return ""
	}

	u, err := url.Parse(base)
	if err != nil {
		return ""
	}

	return u.Host
}

func (r *RocketChat) serverHost() string {
	if r.host != "" {
		return r.host
	}

	if r.rc == nil {
		return ""
	}

	return parseServerHost(r.rc.BaseURL())
}

func (r *RocketChat) userPhotoURL(username string) string {
	base := r.rc.BaseURL()
	if base == "" || username == "" {
		return ""
	}

	return base + "/avatar/" + url.PathEscape(username)
}

func isValidNick(s string) bool {
	if len(s) < 1 || len(s) > 27 {
		return false
	}

	if s[0] != ';' && (s[0] < 'A' || s[0] > '}') {
		return false
	}

	for i := 1; i < len(s); i++ {
		if s[i] != '-' && s[i] != ';' && (s[i] < 'A' || s[i] > '}') && (s[i] < '0' || s[i] > '9') {
			return false
		}
	}

	return true
}

func mentionKeysForUser(u *rocketchatclient.User, nick string, me bool) []string {
	if !me || u == nil {
		return nil
	}

	candidates := []string{nick, u.Username, u.Name, u.ID}

	var keys []string

	for _, c := range candidates {
		c = strings.TrimSpace(c)
		if c != "" && !slices.Contains(keys, c) {
			keys = append(keys, c)
		}
	}

	return keys
}

// ChannelUserPrefix implements bridge.ChannelRolePrefixer for Rocket.Chat NAMES modes.
func (r *RocketChat) ChannelUserPrefix(channelID, userID string) string {
	if r.rc.RoomUserHasRole(channelID, userID, "owner") {
		return "@"
	}

	if r.rc.RoomUserHasRole(channelID, userID, "moderator") {
		return "+"
	}

	if r.rc.UserHasRole(userID, "admin") {
		return "@"
	}

	return ""
}

func extractDMPeerFromRoomID(roomID, meID string) (string, bool) {
	if meID == "" || len(roomID) != 2*len(meID) {
		return "", false
	}

	if peer, ok := strings.CutPrefix(roomID, meID); ok {
		return peer, true
	}

	if peer, ok := strings.CutSuffix(roomID, meID); ok {
		return peer, true
	}

	return "", false
}

func isSelfDMRoom(room *rocketchatclient.Room, meID string) bool {
	if room == nil || meID == "" {
		return false
	}

	if len(room.UIDs) == 1 && room.UIDs[0] == meID {
		return true
	}

	if len(room.UIDs) == 2 && room.UIDs[0] == meID && room.UIDs[1] == meID {
		return true
	}

	if len(room.UIDs) == 0 {
		peer, ok := extractDMPeerFromRoomID(room.ID, meID)

		return ok && peer == meID
	}

	return false
}

func (r *RocketChat) isOneToOneDM(room *rocketchatclient.Room) bool {
	if room == nil || room.Type != rocketchatclient.RoomTypeDirect {
		return false
	}

	if len(room.UIDs) == 2 {
		return true
	}

	meID := r.rc.UserID()
	if len(room.UIDs) == 1 {
		return room.UIDs[0] == meID
	}

	if len(room.UIDs) > 2 || room.UsersCount > 2 || len(room.Usernames) > 2 {
		return false
	}

	// subscriptions-changed can arrive before rooms-changed, leaving UIDs empty.
	if _, ok := extractDMPeerFromRoomID(room.ID, meID); ok {
		return true
	}

	return room.UsersCount == 0 && len(room.Usernames) == 0 && room.Name != "" && !strings.Contains(room.Name, ",")
}

func (r *RocketChat) channelType(room *rocketchatclient.Room) string {
	if room == nil {
		return "O"
	}

	switch room.Type {
	case rocketchatclient.RoomTypeDirect:
		if r.isOneToOneDM(room) {
			return "D"
		}

		return "G"
	case rocketchatclient.RoomTypePrivate:
		return "P"
	default:
		return "O"
	}
}

func (r *RocketChat) roomName(room *rocketchatclient.Room) string {
	if room == nil {
		return ""
	}

	if r.isOneToOneDM(room) {
		return room.ID
	}

	if room.Type == rocketchatclient.RoomTypeDirect {
		return r.groupDMName(room)
	}

	return cmp.Or(room.Name, room.FName, room.ID)
}

func (r *RocketChat) groupDMName(room *rocketchatclient.Room) string {
	if name := cmp.Or(room.Name, room.FName); name != "" {
		return name
	}

	meID := r.rc.UserID()
	names := make([]string, 0, len(room.UIDs))

	for _, uid := range room.UIDs {
		if uid == meID {
			continue
		}

		if u, ok := r.rc.User(uid); ok && u.Username != "" {
			names = append(names, u.Username)
		} else {
			names = append(names, uid)
		}
	}

	if len(names) > 0 {
		slices.Sort(names)

		return "dm-" + strings.Join(names, "-")
	}

	return room.ID
}

func (r *RocketChat) roomLastPostAt(room *rocketchatclient.Room) int64 {
	var lastPost int64
	if !room.LastMessage.Time.IsZero() {
		lastPost = room.LastMessage.Time.UnixMilli()
	}

	sub, hasSub := r.rc.Subscription(room.ID)
	hasUnread := hasSub && (sub.Unread > 0 || sub.Alert)

	if lastPost == 0 || hasUnread {
		if !room.UpdatedAt.Time.IsZero() {
			lastPost = max(lastPost, room.UpdatedAt.Time.UnixMilli())
		}

		if hasSub && !sub.UpdatedAt.Time.IsZero() {
			lastPost = max(lastPost, sub.UpdatedAt.Time.UnixMilli())
		}
	}

	if lastPost == 0 && hasSub && !sub.Timestamp.Time.IsZero() {
		lastPost = sub.Timestamp.Time.UnixMilli()
	}

	return lastPost
}

func (r *RocketChat) toChannelInfo(room *rocketchatclient.Room) *bridge.ChannelInfo {
	if room == nil {
		return nil
	}

	return &bridge.ChannelInfo{
		Name:        r.roomName(room),
		ID:          room.ID,
		DM:          room.Type == rocketchatclient.RoomTypeDirect,
		Private:     room.Type == rocketchatclient.RoomTypePrivate,
		DisplayName: cmp.Or(room.FName, room.Name),
		LastPostAt:  r.roomLastPostAt(room),
	}
}

func (r *RocketChat) dmPeerID(room *rocketchatclient.Room) (string, bool) {
	return r.dmPeerIDFor(room, r.rc.UserID())
}

func (r *RocketChat) dmPeerIDFor(room *rocketchatclient.Room, meID string) (string, bool) {
	if !r.isOneToOneDM(room) {
		return "", false
	}

	if meID == "" {
		meID = r.rc.UserID()
	}

	if isSelfDMRoom(room, meID) {
		return meID, true
	}

	for _, uid := range room.UIDs {
		if uid != meID {
			return uid, true
		}
	}

	if len(room.UIDs) == 0 {
		return extractDMPeerFromRoomID(room.ID, meID)
	}

	return "", false
}

func (r *RocketChat) dmPeer(ctx context.Context, room *rocketchatclient.Room) *bridge.UserInfo {
	peerID, ok := r.dmPeerID(room)
	if !ok {
		return nil
	}

	if peerID == r.rc.UserID() {
		return r.GetMe()
	}

	return r.getUserBoundedCtx(ctx, peerID)
}

func (r *RocketChat) Protocol() string {
	return protocolName
}

func (r *RocketChat) Connected() bool {
	return r.connected.Load() && !r.authExpired.Load() && !r.loggedOut.Load() && r.rc != nil && r.rc.Connected()
}

func (r *RocketChat) Logout(ctx context.Context) error {
	r.logoutOnce.Do(func() {
		r.workerMu.Lock()
		r.loggedOut.Store(true)
		r.workerMu.Unlock()

		r.connected.Store(false)
		r.ready.Store(false)
		r.usersReady.Store(false)

		if r.unregisterReloadHook != nil {
			r.unregisterReloadHook()
		}

		r.sendLogoutEvent(ctx)
		// Cancel r.ctx so callbacks and bridge workers blocked on sendEvent or REST unblock cleanly.
		r.cancel()
		r.wg.Wait()

		if rc := r.rc; rc != nil {
			rc.Logout()
		}

		r.purgeCaches()
	})

	return nil
}

func (r *RocketChat) purgeCaches() {
	purgeLRU(r.msgRoomCache)
	purgeLRU(r.msgTextCache)
	purgeLRU(r.msgAuthorCache)
	purgeLRU(r.msgParentCache)
	purgeLRU(r.msgThreadCache)
	purgeLRU(r.msgLastSentCache)

	r.roomMetaMu.Lock()
	clear(r.roomMeta)
	r.roomMetaMu.Unlock()

	r.typingMu.Lock()
	purgeLRU(r.lastTypingSent)
	r.typingMu.Unlock()
}

func purgeLRU[K comparable, V any](c *lru.Cache[K, V]) {
	if c != nil {
		c.Purge()
	}
}

func (r *RocketChat) sendLogoutEvent(ctx context.Context) {
	if r.eventChan == nil {
		return
	}

	timer := time.NewTimer(time.Second)
	defer timer.Stop()

	select {
	case r.eventChan <- &bridge.Event{Type: "logout", Data: &bridge.LogoutEvent{}}:
	case <-ctx.Done():
	case <-r.ctx.Done():
	case <-timer.C:
	}
}

func (r *RocketChat) Ping(ctx context.Context, proto ...string) error {
	if r.rc == nil || r.loggedOut.Load() || r.authExpired.Load() {
		return errors.New("rocketchat: not connected")
	}

	protocol := "ws"
	if len(proto) > 0 && proto[0] != "" {
		protocol = strings.ToLower(proto[0])
	}

	switch protocol {
	case "http", "rest":
		return r.rc.HttpPing(ctx)
	default:
		if !r.Connected() {
			return errors.New("rocketchat: not connected")
		}

		return r.rc.WsPing(ctx)
	}
}

func (r *RocketChat) GetMe() *bridge.UserInfo {
	if u := r.rc.Me(); u != nil {
		return r.toBridgeUser(u)
	}

	return &bridge.UserInfo{
		User: r.rc.UserID(),
		Host: r.serverHost(),
		Me:   true,
	}
}

func (r *RocketChat) GetUsers() []*bridge.UserInfo {
	out := make([]*bridge.UserInfo, 0, r.rc.UserCount())

	r.rc.ForEachUser(func(u rocketchatclient.User) bool {
		out = append(out, r.toBridgeUser(&u))

		return true
	})

	return out
}

func (r *RocketChat) GetUser(ctx context.Context, userID string) *bridge.UserInfo {
	if userID == "" {
		return nil
	}

	if u, ok := r.rc.User(userID); ok {
		return r.toBridgeUser(u)
	}

	u, err := r.rc.GetUserInfo(ctx, userID, "")
	if err != nil {
		return nil
	}

	return r.toBridgeUser(u)
}

func splitDisplayName(name string) (string, string) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", ""
	}

	first, rest, ok := strings.Cut(trimmed, " ")
	if !ok {
		return first, ""
	}

	return first, strings.TrimSpace(rest)
}

// UserDetails implements bridge.UserDetailer for on-demand WHOIS details.
func (r *RocketChat) UserDetails(ctx context.Context, userID string) bridge.UserDetails {
	if userID == "" || r.rc == nil {
		return bridge.UserDetails{}
	}

	u, err := r.rc.GetUserInfoFresh(ctx, userID)
	if err != nil || u == nil {
		if userID == r.rc.UserID() {
			u = r.rc.Me()
		}

		if u == nil {
			return bridge.UserDetails{}
		}
	}

	rcCfg := r.cfg.RocketChat()

	nick := cmp.Or(u.Username, u.ID)
	if rcCfg.PreferNickname && isValidNick(u.Name) {
		nick = u.Name
	}

	details := bridge.UserDetails{
		Photo: r.userPhotoURL(u.Username),
	}

	const botRole = "bot"

	isBot := u.Type == botRole || slices.Contains(u.Roles, botRole)
	details.IsBot = isBot

	if !isBot {
		email := ""
		if len(u.Emails) > 0 {
			email = u.Emails[0].Address
		}

		firstName, lastName := splitDisplayName(u.Name)
		details.Email = email
		details.Directory = utils.ExpandDirectoryURL(rcCfg.Bridge.DirectoryURL, nick, u.Username, email, firstName, lastName)
	}

	return details
}

func (r *RocketChat) GetUserByUsername(ctx context.Context, username string) *bridge.UserInfo {
	if username == "" {
		return nil
	}

	if u, ok := r.rc.UserByUsername(username); ok {
		return r.toBridgeUser(u)
	}

	u, err := r.rc.GetUserInfo(ctx, "", username)
	if err != nil {
		return nil
	}

	return r.toBridgeUser(u)
}

func (r *RocketChat) GetUserCount() int {
	return r.rc.UserCount()
}

// GetAPIStats returns cumulative outbound REST API call statistics for Rocket.Chat.
func (r *RocketChat) GetAPIStats() bridge.APIStats {
	if r == nil || r.rc == nil {
		return bridge.APIStats{}
	}

	st := r.rc.APIStats()

	return bridge.APIStats{
		Calls:      st.Calls,
		Errors:     st.Errors,
		RateLimits: st.RateLimits,
		TotalMs:    st.TotalMs,
	}
}

func (r *RocketChat) SearchUsers(ctx context.Context, query string) ([]*bridge.UserInfo, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	out := make([]*bridge.UserInfo, 0, r.rc.UserCount())

	r.rc.ForEachUser(func(u rocketchatclient.User) bool {
		if q == "" || strings.Contains(strings.ToLower(u.Username), q) || strings.Contains(strings.ToLower(u.Name), q) {
			out = append(out, r.toBridgeUser(&u))
		}

		return true
	})

	return out, nil
}

func (r *RocketChat) GetChannels() []*bridge.ChannelInfo {
	rooms := r.rc.Rooms()
	out := make([]*bridge.ChannelInfo, 0, len(rooms))

	for _, room := range rooms {
		sub, subbed := r.rc.Subscription(room.ID)
		if !subbed {
			continue
		}

		if room.Archived || sub.Archived || (!sub.Open && room.Type != rocketchatclient.RoomTypeDirect) {
			continue
		}

		out = append(out, r.toChannelInfo(room))
	}

	return out
}

func (r *RocketChat) GetChannel(ctx context.Context, channelID string) (*bridge.ChannelInfo, error) {
	if channelID == "" || strings.HasPrefix(channelID, "&") {
		return nil, errors.New("channel not found")
	}

	if room, ok := r.rc.Room(channelID); ok {
		return r.toChannelInfo(room), nil
	}

	if sub, ok := r.rc.Subscription(channelID); ok {
		var lastPost int64
		if !sub.UpdatedAt.Time.IsZero() {
			lastPost = sub.UpdatedAt.Time.UnixMilli()
		}

		if !sub.Timestamp.Time.IsZero() {
			lastPost = max(lastPost, sub.Timestamp.Time.UnixMilli())
		}

		return &bridge.ChannelInfo{
			Name:        cmp.Or(sub.Name, sub.FName, sub.RoomID),
			ID:          sub.RoomID,
			DM:          sub.Type == rocketchatclient.RoomTypeDirect,
			Private:     sub.Type == rocketchatclient.RoomTypePrivate,
			DisplayName: cmp.Or(sub.FName, sub.Name),
			LastPostAt:  lastPost,
		}, nil
	}

	room, err := r.rc.GetChannelInfo(ctx, channelID, "")
	if err == nil && room != nil {
		return r.toChannelInfo(room), nil
	}

	return nil, errors.New("channel not found")
}

func (r *RocketChat) GetChannelCount() int {
	return len(r.rc.Subscriptions())
}

// IsLogExcludedChannelID reports whether channelID matches LogExcludeChannels
// using only cached room, subscription, and snapshot metadata (never network I/O).
func (r *RocketChat) IsLogExcludedChannelID(channelID string) bool {
	if r == nil || r.cfg == nil || channelID == "" {
		return false
	}

	brCfg := &r.cfg.Current().RocketChat.Bridge
	if !brCfg.HasLogExcludeChannels() {
		return false
	}

	ircName, displayName, isDM := r.cachedChannelLogNames(channelID)
	if isDM {
		return false
	}

	return brCfg.IsLogExcludedChannel(channelID, ircName, displayName)
}

func (r *RocketChat) cachedRoom(channelID string) (*rocketchatclient.Room, bool) {
	if r.rc == nil {
		return nil, false
	}

	return r.rc.Room(channelID)
}

func (r *RocketChat) cachedSubscription(channelID string) (*rocketchatclient.Subscription, bool) {
	if r.rc == nil {
		return nil, false
	}

	return r.rc.Subscription(channelID)
}

func (r *RocketChat) cachedChannelLogNames(channelID string) (string, string, bool) {
	if room, ok := r.cachedRoom(channelID); ok {
		if r.isOneToOneDM(room) {
			return "", "", true
		}

		return r.roomName(room), cmp.Or(room.FName, room.Name), false
	}

	if sub, ok := r.cachedSubscription(channelID); ok {
		if sub.Type == rocketchatclient.RoomTypeDirect {
			return "", "", true
		}

		return cmp.Or(sub.Name, sub.FName), cmp.Or(sub.FName, sub.Name), false
	}

	r.roomMetaMu.Lock()
	snap, hasMeta := r.roomMeta[channelID]
	r.roomMetaMu.Unlock()

	if !hasMeta {
		return "", "", false
	}

	if snap.isDM {
		return "", "", true
	}

	return snap.name, "", false
}

func (r *RocketChat) GetChannelName(ctx context.Context, channelID string) string {
	if channelID == "" || strings.HasPrefix(channelID, "&") || strings.HasPrefix(channelID, "#") {
		return channelID
	}

	if room, ok := r.rc.Room(channelID); ok {
		if r.isOneToOneDM(room) {
			return room.ID
		}

		return "#" + r.roomName(room)
	}

	if sub, ok := r.rc.Subscription(channelID); ok {
		if sub.Type == rocketchatclient.RoomTypeDirect {
			return sub.RoomID
		}

		return "#" + cmp.Or(sub.Name, sub.FName, sub.RoomID)
	}

	room, err := r.rc.GetChannelInfo(ctx, channelID, "")
	if err == nil && room != nil {
		if r.isOneToOneDM(room) {
			return room.ID
		}

		return "#" + r.roomName(room)
	}

	return ""
}

func (r *RocketChat) GetChannelID(ctx context.Context, name, teamID string) string {
	explicitChannel := strings.HasPrefix(name, "#")
	clean := strings.TrimPrefix(name, "#")

	if clean == "" {
		return ""
	}

	for _, room := range r.rc.Rooms() {
		if explicitChannel && r.isOneToOneDM(room) {
			continue
		}

		if room.ID == clean || r.roomName(room) == clean {
			return room.ID
		}
	}

	if explicitChannel {
		return ""
	}

	if uid, ok := r.resolveUserID(ctx, clean); ok {
		return r.GetDMChannelID(ctx, uid)
	}

	return ""
}

func (r *RocketChat) GetChannelUserIDs(ctx context.Context, channelID string) ([]string, error) {
	ids, err := r.rc.RoomMemberIDs(ctx, channelID)
	if err == nil {
		return ids, nil
	}

	room, ok := r.rc.Room(channelID)
	if !ok || len(room.UIDs) == 0 {
		return nil, err
	}

	return room.UIDs, nil
}

func (r *RocketChat) GetChannelUsers(ctx context.Context, channelID string) ([]*bridge.UserInfo, error) {
	members, err := r.rc.RoomMembers(ctx, channelID)
	if err == nil {
		out := make([]*bridge.UserInfo, 0, len(members))
		for _, m := range members {
			if u := r.toBridgeUser(m); u != nil {
				out = append(out, u)
			}
		}

		return out, nil
	}

	room, ok := r.rc.Room(channelID)
	if !ok {
		return nil, err
	}

	if len(room.UIDs) == 0 {
		return nil, err
	}

	out := make([]*bridge.UserInfo, 0, len(room.UIDs))
	for _, uid := range room.UIDs {
		if u := r.GetUser(ctx, uid); u != nil {
			out = append(out, u)
		}
	}

	return out, nil
}

func (r *RocketChat) GetUserChannels(ctx context.Context, userID string) ([]string, error) {
	var channels []string

	meID := r.rc.UserID()

	for _, room := range r.rc.Rooms() {
		if room.Type == rocketchatclient.RoomTypeDirect {
			continue
		}

		if userID == meID {
			if _, ok := r.rc.Subscription(room.ID); ok {
				channels = append(channels, "#"+r.roomName(room))
			}

			continue
		}

		if slices.Contains(room.UIDs, userID) || r.rc.RoomHasCachedMember(room.ID, userID) {
			channels = append(channels, "#"+r.roomName(room))
		}
	}

	return channels, nil
}

func (r *RocketChat) IsChannelMember(channelID string) bool {
	_, ok := r.rc.Subscription(channelID)

	return ok
}

func (r *RocketChat) List(ctx context.Context) (map[string]string, error) {
	rooms := r.rc.Rooms()
	out := make(map[string]string, len(rooms))

	for _, room := range rooms {
		if room.Type == rocketchatclient.RoomTypeDirect {
			continue
		}

		out["#"+r.roomName(room)] = room.Topic
	}

	return out, nil
}

func (r *RocketChat) Topic(ctx context.Context, channelID string) string {
	room, ok := r.rc.Room(channelID)
	if !ok {
		return ""
	}

	return room.Topic
}

func (r *RocketChat) GetDMChannelID(ctx context.Context, userID string) string {
	meID := r.rc.UserID()

	for _, room := range r.rc.Rooms() {
		if !r.isOneToOneDM(room) {
			continue
		}

		if userID == meID {
			if isSelfDMRoom(room, meID) {
				return room.ID
			}

			continue
		}

		if slices.Contains(room.UIDs, userID) && slices.Contains(room.UIDs, meID) {
			return room.ID
		}

		if len(room.UIDs) == 0 {
			if peerID, ok := extractDMPeerFromRoomID(room.ID, meID); ok && peerID == userID {
				return room.ID
			}
		}
	}

	return ""
}

func (r *RocketChat) GetDMChannelName(userID1 string, userID2 string) string {
	meID := r.rc.UserID()

	target := userID2
	if target == meID {
		target = userID1
	}

	return r.GetDMChannelID(r.ctx, target)
}

func (r *RocketChat) GetDMUser(ctx context.Context, channelName string) *bridge.UserInfo {
	room, ok := r.rc.Room(channelName)
	if !ok {
		return nil
	}

	return r.dmPeer(ctx, room)
}

func (r *RocketChat) GetDMUserIDs(channelName string) (string, string, bool) {
	room, ok := r.rc.Room(channelName)
	if !ok {
		return "", "", false
	}

	peerID, ok := r.dmPeerID(room)
	if !ok {
		return "", "", false
	}

	return r.rc.UserID(), peerID, true
}

func (r *RocketChat) GetDMOtherUserID(channelName, myUserID string) (string, bool) {
	room, ok := r.rc.Room(channelName)
	if !ok {
		return "", false
	}

	return r.dmPeerIDFor(room, myUserID)
}

func (r *RocketChat) IsDMChannelName(channelName string) bool {
	room, ok := r.rc.Room(channelName)

	return ok && r.isOneToOneDM(room)
}

func (r *RocketChat) verifiedLastActivity(userID, username, status string, now time.Time) int64 {
	// The two reads aren't atomic: if the verification changed in between, a concurrent
	// refresh replaced the activity, so treat the pair as unverified.
	verified := r.rc.StatusVerifiedAt(userID)
	// Presence activity is in milliseconds.
	lastActivity := r.rc.GetUserLastActivity(userID) / 1000

	// If the refresh failed, the cached value may be arbitrarily old, so omit
	// it rather than show a misleading "Last online".
	if status != rocketchatclient.StatusOnline && lastActivity > 0 {
		if verified == 0 || verified != r.rc.StatusVerifiedAt(userID) || now.Unix()-verified > 5*60 {
			logger.Debugf("StatusUser: User: %s (%s) omitting unverified lastOnline (%d, verified %d)", username, userID, lastActivity, verified)

			return 0
		}
	}

	return lastActivity
}

func (r *RocketChat) StatusUser(ctx context.Context, userID string) (string, error) {
	if userID == "" || r.rc == nil {
		return "", nil
	}

	u, err := r.rc.GetUserInfoFresh(ctx, userID)
	if err != nil {
		return "", err
	}

	if u == nil || u.Status == "" {
		return rocketchatclient.StatusOffline, nil
	}

	prefix := u.Status
	localTime := r.rc.GetUserLocalTime(userID)
	now := time.Now()
	lastActivity := r.verifiedLastActivity(userID, u.Username, prefix, now)

	var lastOnline string

	if lastActivity > 0 {
		diff := max(0, now.Unix()-lastActivity)
		if prefix == rocketchatclient.StatusOnline {
			lastOnline = utils.FormatLastOnline(lastActivity, true)
		} else if diff >= 20*60 {
			lastOnline = utils.FormatLastOnline(lastActivity)
		}
	}

	var details string

	switch {
	case lastOnline != "" && localTime != "":
		details = lastOnline + ", local time: " + localTime
	case lastOnline != "":
		details = lastOnline
	case localTime != "":
		details = "local time: " + localTime
	}

	status := prefix
	if details != "" {
		status += " (" + details + ")"
	}

	if u.StatusText != "" {
		status += ": " + u.StatusText
	}

	return status, nil
}

func (r *RocketChat) StatusUsers(ctx context.Context) (map[string]string, error) {
	return r.rc.UserStatuses(), nil
}

func (r *RocketChat) IsOnline(status string) bool {
	return status == rocketchatclient.StatusOnline ||
		(strings.HasPrefix(status, rocketchatclient.StatusOnline+" (") && !strings.Contains(status, "): "))
}

func (r *RocketChat) HasCustomStatus(userID string) bool {
	u, ok := r.rc.User(userID)

	return ok && u.StatusText != ""
}

func (r *RocketChat) Config() any {
	return r.cfg.RocketChat()
}

func (r *RocketChat) BridgeConfig() *config.BridgeConfig {
	return &r.cfg.RocketChat().Bridge
}

func (r *RocketChat) SharedConfig() *config.SharedConfig {
	return &r.cfg.RocketChat().SharedConfig
}

func (r *RocketChat) FormatterConfig() *config.FormatterConfig {
	return &r.cfg.RocketChat().Formatter
}

func (r *RocketChat) GetPostSizeLimit() int {
	return defaultPostSizeLimit
}

func (r *RocketChat) GetLastSentMsgs() []string {
	if r.msgLastSentCache == nil {
		return nil
	}

	keys := r.msgLastSentCache.Keys()
	out := make([]string, 0, len(keys))

	for _, k := range slices.Backward(keys) {
		if v, ok := r.msgLastSentCache.Peek(k); ok {
			out = append(out, "[@@"+k+"] "+v)
		}
	}

	return out
}

func isValidRocketChatID(s string) bool {
	if len(s) != 17 {
		return false
	}

	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
			return false
		}
	}

	return true
}

func (r *RocketChat) NormalizePostID(msgID string) string {
	msgID = strings.TrimSpace(msgID)
	if isValidRocketChatID(msgID) {
		return msgID
	}

	u, err := url.Parse(msgID)
	if err == nil && (u.Scheme == "http" || u.Scheme == "https") {
		if qID := strings.TrimSpace(u.Query().Get("msg")); isValidRocketChatID(qID) {
			return qID
		}
	}

	return ""
}

func (r *RocketChat) GetTeamName(ctx context.Context, teamID string) string {
	return ""
}

func (r *RocketChat) GetLastViewedAt(ctx context.Context, channelID string) int64 {
	if channelID == "" {
		return 0
	}

	sub, ok := r.rc.Subscription(channelID)
	if !ok || sub.LastSeen.Time.IsZero() {
		return 0
	}

	return sub.LastSeen.Time.UnixMilli()
}

func (r *RocketChat) UpdateChannels(ctx context.Context) error {
	err := r.rc.RefreshRoomsAndSubs(ctx)
	if err != nil {
		return err
	}

	r.seedRoomMeta()

	return nil
}

func (r *RocketChat) UpdateLastViewed(ctx context.Context, channelID string) {
	if channelID == "" {
		return
	}

	err := r.rc.MarkRead(ctx, channelID)
	if err != nil && !errors.Is(err, context.Canceled) {
		logger.Errorf("rocketchat: UpdateLastViewed %s: %s", channelID, r.redactErr(err))
	}
}

func (r *RocketChat) UpdateLastViewedUser(ctx context.Context, userID string) error {
	if userID == "" {
		return errors.New("rocketchat: userID is required")
	}

	roomID := r.GetDMChannelID(ctx, userID)
	if roomID == "" {
		if resolved, ok := r.resolveUserID(ctx, userID); ok {
			roomID = r.GetDMChannelID(ctx, resolved)
		}
	}

	if roomID == "" {
		return errors.New("rocketchat: direct room not found for user " + userID)
	}

	return r.rc.MarkRead(ctx, roomID)
}

func (r *RocketChat) allowSendTyping(roomID string, now int64) bool {
	const typingDebounceSec = 4

	r.typingMu.Lock()
	defer r.typingMu.Unlock()

	if r.lastTypingSent == nil {
		r.lastTypingSent, _ = lru.New[string, int64](typingCacheSize)
	}

	if last, ok := r.lastTypingSent.Get(roomID); ok && now-last < typingDebounceSec {
		return false
	}

	r.lastTypingSent.Add(roomID, now)

	return true
}

func (r *RocketChat) resolveCachedPostRoomID(pID string) string {
	if pID == "" {
		return ""
	}

	if r.msgRoomCache != nil {
		if roomID, found := r.msgRoomCache.Get(pID); found {
			return roomID
		}
	}

	if msg, found := r.rc.CachedMessage(pID); found && msg != nil {
		return msg.RoomID
	}

	return ""
}

func (r *RocketChat) resolveTypingRoomID(ctx context.Context, channelName string) string {
	if r.rc == nil {
		return ""
	}

	if pID, ok := strings.CutPrefix(channelName, "@@"); ok {
		return r.resolveCachedPostRoomID(pID)
	}

	if clean, ok := strings.CutPrefix(channelName, "#"); ok {
		return r.resolveCachedChannelRoomID(clean)
	}

	return r.resolveCachedDMRoomID(ctx, channelName)
}

func (r *RocketChat) resolveCachedChannelRoomID(clean string) string {
	if clean == "" {
		return ""
	}

	for _, room := range r.rc.Rooms() {
		if r.isOneToOneDM(room) {
			continue
		}

		if room.ID == clean || r.roomName(room) == clean {
			return room.ID
		}
	}

	return ""
}

func (r *RocketChat) resolveCachedDMRoomID(ctx context.Context, target string) string {
	if target == "" {
		return ""
	}

	if room, ok := r.rc.Room(target); ok && r.isOneToOneDM(room) {
		return room.ID
	}

	if u, ok := r.rc.User(target); ok {
		return r.GetDMChannelID(ctx, u.ID)
	}

	if u, ok := r.rc.UserByUsername(strings.TrimPrefix(target, "@")); ok {
		return r.GetDMChannelID(ctx, u.ID)
	}

	if r.cfg != nil && r.cfg.RocketChat().PreferNickname {
		var matchedID string

		r.rc.ForEachUser(func(u rocketchatclient.User) bool {
			if isValidNick(u.Name) && u.Name == target {
				matchedID = u.ID

				return false
			}

			return true
		})

		if matchedID != "" {
			return r.GetDMChannelID(ctx, matchedID)
		}
	}

	return ""
}

func (r *RocketChat) SendTyping(ctx context.Context, channelName string) {
	rc := r.cfg.Current()
	if r.loggedOut.Load() || r.authExpired.Load() || r.ctx.Err() != nil || !rc.EnableTyping || rc.DisableSendTyping || channelName == "" || strings.HasPrefix(channelName, "&") {
		return
	}

	roomID := r.resolveTypingRoomID(ctx, channelName)
	if roomID == "" {
		return
	}

	if !r.allowSendTyping(roomID, time.Now().Unix()) {
		return
	}

	r.goTracked(func() {
		typingCtx, cancel := context.WithTimeout(ctx, typingSendTimeout)
		defer cancel()

		stop := context.AfterFunc(r.ctx, cancel) //nolint:contextcheck // Propagates bridge logout cancellation onto caller ctx.
		defer stop()

		err := r.rc.SendTyping(typingCtx, roomID)
		if err != nil && !errors.Is(err, context.Canceled) {
			logger.Debugf("rocketchat: SendTyping %s: %s", roomID, r.redactErr(err))
		}
	})
}

// PostURL returns the Rocket.Chat message permalink for DETAILS output.
func (r *RocketChat) PostURL(ctx context.Context, postID string, events []*bridge.Event) string {
	if postID == "" {
		return ""
	}

	roomID := ""

	if len(events) > 0 {
		switch e := events[0].Data.(type) {
		case *bridge.ChannelMessageEvent:
			roomID = e.ChannelID
		case *bridge.DirectMessageEvent:
			roomID = e.ChannelID
		}
	}

	if roomID == "" {
		roomID = r.GetPostChannelID(ctx, postID)
	}

	return r.rc.MessagePermalink(roomID, postID)
}

func (r *RocketChat) GetFilesInfo(ctx context.Context, fileIDs []string) []*bridge.File {
	files := make([]*bridge.File, 0, len(fileIDs))

	for _, id := range fileIDs {
		fileURL := r.rc.DownloadURL(id, "")
		if fileURL != "" {
			files = append(files, &bridge.File{Name: id, URL: fileURL})
		}
	}

	return files
}

func (r *RocketChat) GetPostsSince(ctx context.Context, channelID string, since int64) []*bridge.Event {
	return r.historySince(ctx, channelID, since, "scrollback")
}

func (r *RocketChat) GetPosts(ctx context.Context, channelID string, limit int) []*bridge.Event {
	if channelID == "" {
		return []*bridge.Event{}
	}

	if limit <= 0 {
		limit = 60
	}

	msgs, err := r.rc.GetHistory(ctx, channelID, limit, time.Time{})
	if err != nil {
		logger.Errorf("rocketchat: GetPosts %s: %s", channelID, r.redactErr(err))

		return []*bridge.Event{}
	}

	return r.msgsToEvents(ctx, msgs, "scrollback", 0)
}

func (r *RocketChat) GetPostChannelID(ctx context.Context, postID string) string {
	if postID == "" {
		return ""
	}

	if roomID, ok := r.msgRoomCache.Get(postID); ok {
		return roomID
	}

	msg, err := r.rc.ResolveMessage(ctx, postID)
	if err != nil || msg == nil {
		return ""
	}

	r.cacheMessageMeta(msg)

	return msg.RoomID
}

func (r *RocketChat) GetPost(ctx context.Context, _, postID string) (*bridge.QuotedPost, error) {
	msg, err := r.rc.ResolveMessage(ctx, postID)
	if err != nil {
		return nil, err
	}

	if msg == nil {
		return nil, errors.New("post not found: " + postID)
	}

	var author *bridge.UserInfo
	if msg.User.ID != "" {
		author = r.GetUser(ctx, msg.User.ID)
	}

	if author == nil && msg.User.Username != "" {
		author = &bridge.UserInfo{
			Nick:        msg.User.Username,
			Username:    msg.User.Username,
			DisplayName: msg.User.Name,
		}
	}

	text := msg.Text
	if text == "" && len(msg.Attachments) > 0 {
		text = msg.Attachments[0].Text
		if text == "" {
			text = msg.Attachments[0].Description
		}
	}

	return &bridge.QuotedPost{
		ID:       msg.ID,
		ParentID: msg.ThreadID,
		Text:     text,
		Author:   author,
	}, nil
}

func (r *RocketChat) GetPostThread(ctx context.Context, postID string) []*bridge.Event {
	if postID == "" {
		return []*bridge.Event{}
	}

	msgs, err := r.rc.GetThreadMessages(ctx, postID)
	if err != nil {
		logger.Errorf("rocketchat: GetPostThread %s: %s", postID, r.redactErr(err))

		return []*bridge.Event{}
	}

	return r.msgsToEvents(ctx, msgs, "details", 0)
}

func (r *RocketChat) GetReplayEvents(ctx context.Context, channelID string, since int64) []*bridge.Event {
	return r.historySince(ctx, channelID, since, "replay")
}

func (r *RocketChat) historySince(ctx context.Context, channelID string, since int64, eventType string) []*bridge.Event {
	if channelID == "" {
		return []*bridge.Event{}
	}

	var oldest time.Time
	if since > 0 {
		oldest = time.UnixMilli(since)
	}

	msgs, err := r.rc.GetHistory(ctx, channelID, maxHistoryFetchLimit, oldest)
	if err != nil {
		logger.Errorf("rocketchat: fetching history for %s: %s", channelID, r.redactErr(err))

		// nil, unlike an empty slice, tells replay that the fetch failed.
		return nil
	}

	return r.msgsToEvents(ctx, msgs, eventType, since)
}

func (r *RocketChat) SearchPosts(ctx context.Context, search string) []*bridge.Event {
	query := strings.TrimSpace(search)
	if query == "" {
		return []*bridge.Event{}
	}

	if events, handled := r.searchScopedChannel(ctx, query); handled {
		return events
	}

	roomIDs := r.searchRoomIDs()
	if len(roomIDs) == 0 {
		return []*bridge.Event{}
	}

	searchCtx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()

	all := r.collectSearchMatches(searchCtx, roomIDs, query)

	slices.SortStableFunc(all, func(a, b rocketchatclient.Message) int {
		if c := a.Timestamp.Time.Compare(b.Timestamp.Time); c != 0 {
			return c
		}

		return cmp.Compare(a.ID, b.ID)
	})

	return r.msgsToEvents(searchCtx, all, "search", 0)
}

// searchScopedChannel handles optional "#channel <query>" searches because Rocket.Chat chat.search requires a roomId.
func (r *RocketChat) searchScopedChannel(ctx context.Context, query string) ([]*bridge.Event, bool) {
	if !strings.HasPrefix(query, "#") {
		return nil, false
	}

	chTok, rest, ok := strings.Cut(query, " ")
	rest = strings.TrimSpace(rest)

	if !ok || rest == "" {
		return nil, false
	}

	roomID := r.GetChannelID(ctx, chTok, "")
	if roomID == "" {
		return nil, false
	}

	msgs, err := r.rc.SearchMessages(ctx, roomID, rest, 100)
	if err != nil {
		logger.Errorf("rocketchat: SearchPosts %s: %s", chTok, r.redactErr(err))

		return []*bridge.Event{}, true
	}

	return r.msgsToEvents(ctx, msgs, "search", 0), true
}

func (r *RocketChat) collectSearchMatches(ctx context.Context, roomIDs []string, query string) []rocketchatclient.Message {
	seen := make(map[string]struct{})

	var all []rocketchatclient.Message

	for _, roomID := range roomIDs {
		msgs, err := r.rc.SearchMessages(ctx, roomID, query, defaultSearchCount)
		if err != nil {
			if ctx.Err() != nil {
				break
			}

			logger.Debugf("rocketchat: chat.search %s: %s", roomID, r.redactErr(err))

			continue
		}

		for i := range msgs {
			m := &msgs[i]
			if m.ID == "" {
				continue
			}

			if _, exists := seen[m.ID]; exists {
				continue
			}

			seen[m.ID] = struct{}{}
			all = append(all, *m)
		}
	}

	return all
}

func (r *RocketChat) searchRoomIDs() []string {
	subs := r.rc.Subscriptions()
	if len(subs) == 0 {
		return nil
	}

	slices.SortFunc(subs, func(a, b *rocketchatclient.Subscription) int {
		if a.Open != b.Open {
			if a.Open {
				return -1
			}

			return 1
		}

		return b.UpdatedAt.Time.Compare(a.UpdatedAt.Time)
	})

	limit := min(len(subs), maxSearchRooms)
	roomIDs := make([]string, 0, limit)

	for i := range limit {
		if subs[i].RoomID != "" {
			roomIDs = append(roomIDs, subs[i].RoomID)
		}
	}

	return roomIDs
}

func (r *RocketChat) msgsToEvents(ctx context.Context, msgs []rocketchatclient.Message, eventType string, since int64) []*bridge.Event {
	events := make([]*bridge.Event, 0, len(msgs))

	for i := range msgs {
		if ev := r.msgToEvent(ctx, &msgs[i], eventType, since); ev != nil {
			events = append(events, ev)
		}
	}

	return events
}

func (r *RocketChat) msgToEvent(ctx context.Context, msg *rocketchatclient.Message, eventType string, since int64) *bridge.Event {
	if msg == nil || msg.ID == "" || msg.RoomID == "" {
		return nil
	}

	if msg.Type != "" && msg.Type != "me" {
		return nil
	}

	createAt := timestampMillis(msg.Timestamp)
	if since > 0 && createAt <= since {
		return nil
	}

	r.cacheMessageMeta(msg)

	room, ok := r.rc.Room(msg.RoomID)
	isDM := ok && r.isOneToOneDM(room)
	text, msgType := r.formatIncomingText(ctx, msg, isDM)
	files := r.extractFiles(msg)

	if text == "" && len(files) == 0 {
		return nil
	}

	return r.buildHistoricalEvent(ctx, room, isDM, msg, eventType, msgType, text, files, createAt)
}

func (r *RocketChat) buildHistoricalEvent(ctx context.Context, room *rocketchatclient.Room, isDM bool, msg *rocketchatclient.Message, eventType, msgType, text string, files []*bridge.File, createAt int64) *bridge.Event {
	sender := r.senderInfo(ctx, msg.User)

	if isDM {
		return &bridge.Event{
			Type: "direct_message",
			Data: &bridge.DirectMessageEvent{
				Text:      text,
				ChannelID: msg.RoomID,
				Receiver:  r.dmReceiver(ctx, room, sender),
				Sender:    sender,
				Files:     files,
				MessageID: msg.ID,
				Event:     eventType,
				ParentID:  msg.ThreadID,
				CreateAt:  createAt,
			},
		}
	}

	return &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			Text:        text,
			ChannelID:   msg.RoomID,
			Sender:      sender,
			MessageType: msgType,
			ChannelType: r.channelType(room),
			Files:       files,
			MessageID:   msg.ID,
			Event:       eventType,
			ParentID:    msg.ThreadID,
			CreateAt:    createAt,
		},
	}
}

func (r *RocketChat) resolveUserID(ctx context.Context, userIDOrName string) (string, bool) {
	if userIDOrName == "" {
		return "", false
	}

	if u, ok := r.rc.User(userIDOrName); ok {
		return u.ID, true
	}

	if u := r.GetUserByUsername(ctx, strings.TrimPrefix(userIDOrName, "@")); u != nil && u.User != "" {
		return u.User, true
	}

	if u := r.GetUser(ctx, userIDOrName); u != nil && u.User != "" {
		return u.User, true
	}

	return "", false
}

func (r *RocketChat) Invite(ctx context.Context, channelID, username string) error {
	userID, ok := r.resolveUserID(ctx, username)
	if !ok {
		return errors.New("rocketchat: unknown user " + username)
	}

	return r.rc.InviteUser(ctx, channelID, userID)
}

func (r *RocketChat) Join(ctx context.Context, channelName string) (string, string, error) {
	cleanName := strings.TrimPrefix(channelName, "#")
	if cleanName == "" {
		return "", "", errors.New("rocketchat: channel name is required")
	}

	if room, ok := r.rc.Room(cleanName); ok && r.isOneToOneDM(room) {
		return "", "", errors.New("rocketchat: cannot join direct message room as a channel")
	}

	channelID := r.GetChannelID(ctx, "#"+cleanName, "")

	room, err := r.rc.JoinChannel(ctx, channelID, cleanName)
	if err != nil {
		return "", "", err
	}

	return room.ID, room.Topic, nil
}

func (r *RocketChat) Part(ctx context.Context, channel string) error {
	snap, existed := r.removeRoomMeta(channel)

	err := r.rc.LeaveRoom(ctx, channel)
	if err != nil {
		if existed {
			r.roomMetaMu.Lock()
			r.roomMeta[channel] = snap
			r.roomMetaMu.Unlock()
		}

		return err
	}

	return nil
}

func (r *RocketChat) SetTopic(ctx context.Context, channelID, text string) error {
	return r.rc.SetTopic(ctx, channelID, text)
}

func (r *RocketChat) Kick(ctx context.Context, channelID, username string) error {
	userID, ok := r.resolveUserID(ctx, username)
	if !ok {
		return errors.New("rocketchat: unknown user " + username)
	}

	return r.rc.KickUser(ctx, channelID, userID)
}

func (r *RocketChat) Nick(ctx context.Context, name string) error {
	return r.rc.SetDisplayName(ctx, name)
}

func (r *RocketChat) MsgUser(ctx context.Context, userID, text string) (string, error) {
	return r.MsgUserThread(ctx, userID, "", text)
}

func (r *RocketChat) MsgUserThread(ctx context.Context, userID, parentID, text string) (string, error) {
	roomID := r.GetDMChannelID(ctx, userID)
	if roomID == "" {
		u := r.GetUser(ctx, userID)
		if u == nil || u.Username == "" {
			return "", errors.New("rocketchat: direct room not found for user " + userID)
		}

		room, err := r.rc.CreateDM(ctx, u.Username)
		if err != nil {
			return "", err
		}

		roomID = room.ID
	}

	return r.MsgChannelThread(ctx, roomID, parentID, text)
}

func (r *RocketChat) MsgChannel(ctx context.Context, channelID, text string) (string, error) {
	return r.MsgChannelThread(ctx, channelID, "", text)
}

func (r *RocketChat) resolveThreadTarget(ctx context.Context, targetID string) (string, string) {
	rootID := targetID

	msg, err := r.rc.ResolveMessage(ctx, targetID)
	if err == nil && msg != nil {
		if msg.ThreadID != "" {
			rootID = msg.ThreadID
		}

		return rootID, msg.RoomID
	}

	var roomID string
	if r.msgRoomCache != nil {
		roomID, _ = r.msgRoomCache.Get(targetID)
	}

	if r.msgThreadCache != nil {
		if cachedThread, ok := r.msgThreadCache.Get(targetID); ok && cachedThread != "" {
			rootID = cachedThread
		}
	}

	return rootID, roomID
}

func (r *RocketChat) MsgChannelThread(ctx context.Context, channelID, parentID, text string) (string, error) {
	if parentID != "" {
		rootID, targetRoomID := r.resolveThreadTarget(ctx, parentID)
		if targetRoomID != "" && targetRoomID != channelID {
			return "", errors.New("rocketchat: thread " + parentID + " does not belong to room " + channelID)
		}

		parentID = rootID
	}

	sendText := rocketChatActionText(text)

	msgID, err := r.rc.SendMessage(ctx, channelID, sendText, parentID)
	if err != nil {
		return "", err
	}

	r.recordSent(ctx, channelID, msgID, parentID, sendText)

	return msgID, nil
}

func (r *RocketChat) MsgUserQuote(ctx context.Context, userID, threadID, quotedPostID string, threaded bool, text string) (string, string, error) {
	roomID := r.GetDMChannelID(ctx, userID)
	if roomID == "" {
		u := r.GetUser(ctx, userID)
		if u == nil || u.Username == "" {
			return "", "", errors.New("rocketchat: direct room not found for user " + userID)
		}

		room, err := r.rc.CreateDM(ctx, u.Username)
		if err != nil {
			return "", "", err
		}

		roomID = room.ID
	}

	return r.MsgChannelQuote(ctx, roomID, threadID, quotedPostID, threaded, text)
}

func (r *RocketChat) resolveQuoteParentID(ctx context.Context, channelID, threadID, quotedPostID string, threaded bool) (string, error) {
	if !threaded {
		return "", nil
	}

	targetID := cmp.Or(threadID, quotedPostID)

	rootID, targetRoomID := r.resolveThreadTarget(ctx, targetID)
	if targetRoomID == "" || targetRoomID == channelID {
		return rootID, nil
	}

	if threadID != "" {
		return "", errors.New("rocketchat: thread " + threadID + " does not belong to room " + channelID)
	}

	return "", nil
}

func (r *RocketChat) MsgChannelQuote(ctx context.Context, channelID, threadID, quotedPostID string, threaded bool, text string) (string, string, error) {
	parentID, err := r.resolveQuoteParentID(ctx, channelID, threadID, quotedPostID, threaded)
	if err != nil {
		return "", "", err
	}

	sendText := rocketChatActionText(text)

	msgID, err := r.rc.SendQuotedMessage(ctx, channelID, parentID, quotedPostID, sendText)
	if err != nil {
		return "", "", err
	}

	r.recordSent(ctx, channelID, msgID, parentID, sendText)

	return msgID, parentID, nil
}

func rocketChatActionText(text string) string {
	if after, ok := strings.CutPrefix(text, "\x01ACTION "); ok {
		return "_" + strings.TrimSuffix(after, "\x01") + "_"
	}

	return text
}

func (r *RocketChat) recordSent(ctx context.Context, channelID, msgID, parentID, text string) {
	if msgID == "" {
		return
	}

	r.msgRoomCache.Add(msgID, channelID)

	if me := r.rc.Me(); me != nil {
		r.msgAuthorCache.Add(msgID, rocketchatclient.UserRef{
			ID:       me.ID,
			Username: me.Username,
			Name:     me.Name,
		})
	} else if uid := r.rc.UserID(); uid != "" {
		r.msgAuthorCache.Add(msgID, rocketchatclient.UserRef{ID: uid})
	}

	if short := r.shortText(text); short != "" {
		r.msgTextCache.Add(msgID, short)
	}

	if parentID != "" {
		r.msgThreadCache.Add(msgID, parentID)
	}

	name := cmp.Or(r.GetChannelName(ctx, channelID), channelID)
	summary := r.formatSummary(text, lastSentSummaryLen, "@")

	if parentID == "" {
		r.msgLastSentCache.Add(msgID, name+": "+summary)

		return
	}

	if !r.cfg.RocketChat().HideReplies {
		summary = r.withParentPrefix(ctx, parentID, summary)
	}

	r.msgLastSentCache.Add(parentID, name+": "+summary)
}

func (r *RocketChat) ModifyPost(ctx context.Context, msgID, text string) error {
	roomID := r.GetPostChannelID(ctx, msgID)
	if roomID == "" {
		return errors.New("rocketchat: unknown message " + msgID)
	}

	if text == "" {
		err := r.rc.DeleteMessage(ctx, roomID, msgID)
		if err != nil {
			return err
		}

		// Retain msgAuthorCache so any DDP OnDelete echo still honors DisableShowOwnModified.
		r.evictDeletedMessageCaches(msgID, false)

		return nil
	}

	err := r.rc.UpdateMessage(ctx, roomID, msgID, text)
	if err != nil {
		return err
	}

	r.msgParentCache.Remove(msgID)

	if short := r.shortText(text); short != "" {
		r.msgTextCache.Add(msgID, short)
	} else {
		r.msgTextCache.Remove(msgID)
	}

	r.refreshLastSentOnEdit(ctx, roomID, msgID, text)

	return nil
}

func (r *RocketChat) AddReaction(ctx context.Context, msgID, emoji string) error {
	return r.rc.React(ctx, msgID, emoji, true)
}

func (r *RocketChat) RemoveReaction(ctx context.Context, msgID, emoji string) error {
	return r.rc.React(ctx, msgID, emoji, false)
}

func (r *RocketChat) SetStatus(ctx context.Context, status string) error {
	normalized := strings.ToLower(strings.TrimSpace(status))

	switch normalized {
	case rocketchatclient.StatusOnline, rocketchatclient.StatusAway, rocketchatclient.StatusBusy, rocketchatclient.StatusOffline:
	case "dnd":
		normalized = rocketchatclient.StatusBusy
	case "":
		return errors.New("rocketchat: status is required")
	default:
		normalized = rocketchatclient.StatusAway
	}

	return r.rc.SetStatus(ctx, normalized, "")
}

func (r *RocketChat) CreateChannel(ctx context.Context, channelName string, channelType string) (*bridge.ChannelInfo, error) {
	private := strings.EqualFold(channelType, "P") || strings.EqualFold(channelType, "private")

	room, err := r.rc.CreateRoom(ctx, channelName, private)
	if err != nil {
		return nil, err
	}

	return r.toChannelInfo(room), nil
}
