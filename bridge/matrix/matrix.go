package matrix

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/matrixclient"
	"github.com/sirupsen/logrus"
)

// defaultScrollbackLimit is the number of messages shown when none is requested.
const defaultScrollbackLimit = 60

// maxScrollbackLimit is the most messages one scrollback request fetches.
const maxScrollbackLimit = 1000

var _ bridge.RedactLogSetter = (*matrixclient.Client)(nil)

// logger is shared by all users, so creating it once avoids racing on a
// per-login replacement. It matches the format of the matterclient logging.
var logger = newLogger()

func newLogger() *logrus.Entry {
	return bridge.NewLogger("bridge/matrix")
}

const (
	blockquoteCharNonUnicode = "|"
	blockquoteCharUnicode    = "▕"

	lastSentSummaryLen = 90

	searchUsersLimit     = 50
	msgRoomCacheSize     = 2000
	msgTextCacheSize     = 2000
	fetchTextTimeout     = 2 * time.Second
	eventLookupTimeout   = 3 * time.Second
	pinFetchMax          = 3
	pinFetchWindow       = 10 * time.Second
	editIDCacheSize      = 500
	msgTextMaxBytes      = 1024 // bound per cached message when ShortenRepliesTo is unlimited
	reactionCacheSize    = 100
	sentCacheSize        = 100
	eventQueueSize       = 1024
	maxLimitedHoldEvents = 2048
	typingDropLogEvery   = 100
	sentReactionWindow   = time.Minute

	roomNameResolveTimeout = 5 * time.Second
)

// roomUpdate is a queued room change, see queueRoomUpdate.
type roomUpdate struct {
	ev   *bridge.ChannelUpdateEvent
	kind matrixclient.RoomRenameKind
}

// limitedRoomHold holds live events for a room whose /sync timeline was truncated
// until onConnect finishes arming mm-go-irckit's pendingReplay gates.
type limitedRoomHold struct {
	gen    uint64
	events []*queuedEvent
}

type Matrix struct {
	mc        *matrixclient.Client
	eventChan chan *bridge.Event
	cfg       *config.Config
	nickSep   string

	// Fixed for the session, like nickSep: matrixclient is started with it.
	defaultProvider string
	onConnect       func()

	connected   atomic.Bool
	authExpired atomic.Bool
	loggedOut   atomic.Bool
	e2ee        atomic.Bool
	ready       atomic.Bool
	readyCh     chan struct{} // closed once the initial sync was processed

	// nameResolveTried holds when a room name was last looked up synchronously, see
	// nameResolveDue, so an unreachable homeserver cannot stall every lookup.
	nameResolveTried sync.Map
	nameBudget       nameBudget

	// roomNamesMu guards roomNames and roomIDByName, the channel names given to rooms, see assignRoomNames.
	roomNamesMu  sync.Mutex
	roomNames    map[id.RoomID]roomName
	roomIDByName map[string]id.RoomID

	// roomUpdateMu guards the renames waiting for roomUpdateLoop, see queueRoomUpdate.
	roomUpdateMu     sync.Mutex
	roomUpdates      []*roomUpdate
	roomUpdateWake   chan struct{}
	roomUpdateCancel context.CancelFunc

	// unregisterReloadHook removes the hook that New registered on the config.
	unregisterReloadHook func()

	ctx        context.Context //nolint:containedctx
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	logoutOnce sync.Once

	// initDone is closed once New published mc, as matrixclient.New starts syncing
	// before it returns and Ready may be called by then.
	initDone chan struct{}

	msgParentCache     *lru.Cache[id.EventID, string]
	msgLastSentCache   *lru.Cache[string, string]
	msgRoomCache       *lru.Cache[id.EventID, id.RoomID]
	msgTextCache       *lru.Cache[id.EventID, string] // first line of recent messages, shown when they are deleted
	msgThreadRootCache *lru.Cache[id.EventID, id.EventID]
	editEventIDs       *lru.Cache[id.EventID, id.EventID] // replacement event to edited message, whose redaction is not a deleted message
	latestEditIDs      *lru.Cache[id.EventID, id.EventID] // edited message to the edit its cached text comes from
	editMu             sync.Mutex                         // keeps text and edit tracking consistent between edits and redactions
	reactionCache      *lru.Cache[string, id.EventID]
	reactionMetaCache  *lru.Cache[id.EventID, reactionMeta]
	userResolveCache   *lru.Cache[string, id.UserID]
	userInfoCache      *lru.Cache[id.UserID, cachedUser]
	nickCache          *lru.Cache[string, id.UserID]

	pinFetchMu    sync.Mutex
	pinFetchStart time.Time
	pinFetchCount int

	// sentMu is never held across network I/O. It guards sentCache and pendingSends,
	// which together recognize the echo of a message sent from IRC, also when the
	// echo is synced before the send call returned its event ID.
	sentMu       sync.Mutex
	sentCache    *lru.Cache[id.EventID, struct{}]
	pendingSends map[string]int // text of the sends in flight

	// verifyMu guards verifyTxn, the verification the VERIFY commands act on.
	verifyMu    sync.Mutex
	verifyTxn   id.VerificationTransactionID
	verifySAS   bool // the SAS of verifyTxn was shown, which VERIFY CONFIRM requires
	verifyQueue chan *matrixclient.Verification

	// eventQueue holds the synced events for eventLoop, see enqueueEvent.
	eventQueue    chan *queuedEvent
	typingDropped atomic.Uint64

	// roomProgressMu guards roomProgress, see UpdateLastViewed.
	roomProgressMu sync.Mutex
	roomProgress   map[id.RoomID]*roomProgress

	// syncedMsgIDs records message event IDs received via /sync after Ready so
	// sync replay never duplicates events already queued from /sync.
	syncedMsgIDs      *lru.Cache[id.EventID, struct{}]
	reconnectMu       sync.Mutex
	pendingLimited    map[id.RoomID]string           // truncated recovery sync rooms (roomID -> prev_batch)
	limitedHold       map[id.RoomID]*limitedRoomHold // per-room holdback while onConnect arms replay gates
	limitedReady      []*queuedEvent                 // released limited-room events drained ahead of eventQueue
	limitedHoldGen    uint64
	limitedArmed      bool
	limitedArmedGen   uint64
	limitedArmedRooms []id.RoomID
	limitedReleaseCh  chan struct{}

	attachmentsOnce     sync.Once
	attachments         *bridge.AttachmentStore[matrixAttachmentHandle]
	downloadEncryptedFn func(context.Context, *event.EncryptedFileInfo) ([]byte, error)
	downloadPlainFn     func(context.Context, id.ContentURIString) ([]byte, error)
}

type cachedUser struct {
	nick        string
	user        string
	ident       string
	realName    string
	host        string
	displayName string
	me          bool
	isBot       bool
}

func (c cachedUser) toUserInfo(userID id.UserID) *bridge.UserInfo {
	info := bridge.UserInfo{
		Nick:     c.nick,
		User:     c.user,
		Ident:    c.ident,
		Real:     c.realName,
		Host:     c.host,
		Ghost:    true,
		Me:       c.me,
		Username: c.nick,
	}

	if c.isBot {
		info.Roles = "bot"
	}

	if c.me {
		localpart, _, err := userID.Parse()
		if err == nil {
			info.MentionKeys = []string{localpart, c.realName, userID.String()}
		}
	}

	return &info
}

// resolveNickSep returns the configured separator and the one to use: an invalid
// separator falls back to "[]", and ':' is allowed with a warning.
func resolveNickSep(configured string) (string, string) {
	requested := cmp.Or(configured, "[]")
	sep := requested

	if !validNickSep(sep) {
		logger.Warnf("matrix.ReplaceColonChar %q is invalid (only punctuation that is not valid in a user ID or reserved in IRC nicks is allowed), using \"[]\"", sep)

		sep = "[]"
	}

	if strings.Contains(sep, ":") {
		logger.Warnf("matrix.ReplaceColonChar contains ':', which is not valid in IRC nicks and may break some IRC clients or bouncers. Use at your own risk")
	}

	return requested, sep
}

// sessionSettingsHook sets the log levels on reload and logs, once per new value, that
// settings fixed for the session changed and need a reconnect to take effect.
func sessionSettingsHook(sep, provider string, setLogLevels func(rc *config.RuntimeConfig)) func(rc *config.RuntimeConfig) {
	var lastSep, lastProvider atomic.Value

	lastSep.Store(sep)
	lastProvider.Store(provider)

	return func(rc *config.RuntimeConfig) {
		setLogLevels(rc)

		newSep := cmp.Or(rc.Matrix.ReplaceColonChar, "[]")
		if lastSep.Swap(newSep) != newSep && newSep != sep {
			logger.Infof("matrix.ReplaceColonChar changed from %q to %q, a reconnect (disconnect + connect) is required for it to take effect", sep, newSep)
		}

		newProvider := rc.Matrix.DefaultProvider
		if lastProvider.Swap(newProvider) != newProvider && newProvider != provider {
			logger.Infof("matrix.DefaultProvider changed from %q to %q, a reconnect (disconnect + connect) is required for it to take effect", provider, newProvider)
		}
	}
}

//nolint:funlen
func New(ctx context.Context, cfg *config.Config, cred bridge.Credentials, eventChan chan *bridge.Event, onConnect func(), onWsDisconnect ...func(error)) (bridge.Bridger, *matrixclient.Client, error) {
	// The lifetime of this bridge, so Logout can release goroutines blocked on eventChan.
	bridgeCtx, cancel := context.WithCancel(ctx)

	// Fixed for the session: config reloads would otherwise change nicks without renaming existing ghosts.
	requestedSep, nickSep := resolveNickSep(cfg.Matrix().ReplaceColonChar)

	defaultProvider := cfg.Matrix().DefaultProvider

	m := &Matrix{
		nickSep:         nickSep,
		defaultProvider: defaultProvider,
		eventChan:       eventChan,
		cfg:             cfg,
		onConnect:       onConnect,
		ctx:             bridgeCtx,
		cancel:          cancel,
		initDone:        make(chan struct{}),
		readyCh:         make(chan struct{}),

		roomUpdateWake:   make(chan struct{}, 1),
		verifyQueue:      make(chan *matrixclient.Verification, verificationQueueSize),
		eventQueue:       make(chan *queuedEvent, eventQueueSize),
		limitedReleaseCh: make(chan struct{}, 1),
	}

	// Also unblocks a Ready that is waiting for a failed New.
	defer close(m.initDone)

	m.msgParentCache, _ = lru.New[id.EventID, string](100)
	m.msgLastSentCache, _ = lru.New[string, string](10)
	m.msgRoomCache, _ = lru.New[id.EventID, id.RoomID](msgRoomCacheSize)
	m.msgTextCache, _ = lru.New[id.EventID, string](msgTextCacheSize)
	m.msgThreadRootCache, _ = lru.New[id.EventID, id.EventID](msgRoomCacheSize)
	m.editEventIDs, _ = lru.New[id.EventID, id.EventID](editIDCacheSize)
	m.latestEditIDs, _ = lru.New[id.EventID, id.EventID](editIDCacheSize)
	m.pendingSends = make(map[string]int)
	m.roomProgress = make(map[id.RoomID]*roomProgress)
	m.reactionCache, _ = lru.New[string, id.EventID](reactionCacheSize)
	m.reactionMetaCache, _ = lru.New[id.EventID, reactionMeta](reactionCacheSize * 5)
	m.sentCache, _ = lru.New[id.EventID, struct{}](sentCacheSize)
	m.syncedMsgIDs, _ = lru.New[id.EventID, struct{}](msgRoomCacheSize)
	m.pendingLimited = make(map[id.RoomID]string)
	m.limitedHold = make(map[id.RoomID]*limitedRoomHold)
	m.userResolveCache, _ = lru.New[string, id.UserID](2048)
	m.userInfoCache, _ = lru.New[id.UserID, cachedUser](2048)
	m.nickCache, _ = lru.New[string, id.UserID](nickCacheSize)

	rc := cfg.Current()

	setBridgeLogLevel := func(rc *config.RuntimeConfig) {
		switch {
		case rc.Trace:
			logger.Logger.SetLevel(logrus.TraceLevel)
		case rc.Debug:
			logger.Logger.SetLevel(logrus.DebugLevel)
		default:
			logger.Logger.SetLevel(logrus.InfoLevel)
		}
	}

	setBridgeLogLevel(rc)

	server := cmp.Or(cred.Server, cfg.Matrix().DefaultServer)
	if cred.Token != "" && server == "" {
		cancel()

		return nil, nil, errors.New("matrix: login with an access token needs a server, use LOGIN <server> <token>")
	}

	opts, err := m.encryptionOptions(bridgeCtx, cred)
	if err != nil {
		cancel()

		return nil, nil, err
	}

	if provider := m.defaultProvider; provider != "" {
		opts = append(opts, matrixclient.WithDefaultProvider(provider))
	}

	var logState bridge.ClientLogState

	clientLevel, apiLevel, redactLevel := logState.ResolveWithRedact(logger, "matrixclient", rc, &rc.Matrix.SharedConfig)
	opts = append(opts,
		matrixclient.WithLogLevel(clientLevel),
		matrixclient.WithLogAPICalls(apiLevel),
		matrixclient.WithRedactMessageLogs(redactLevel),
	)

	if m.cfg.Matrix().SkipTLSVerify {
		opts = append(opts, matrixclient.WithSkipTLSVerify(true))
	}

	opts = append(opts, matrixclient.WithUserAgent(config.UserAgent))

	if rc.ClientTimeout > 0 {
		opts = append(opts, matrixclient.WithTimeout(time.Duration(rc.ClientTimeout)*time.Second))
	}

	opts = append(opts, matrixclient.WithRoomNameResolved(m.onRoomNameResolved))
	opts = append(opts, matrixclient.WithOnDisconnect(m.disconnectHandler(onWsDisconnect)))

	mc, err := matrixclient.New(bridgeCtx, matrixclient.Credentials{
		Server: normalizeMatrixServer(server, m.cfg.Matrix().Insecure),
		Login:  cred.Login,
		Pass:   cred.Pass,
		Token:  cred.Token,

		DeviceName: "matterircd",
	}, m, opts...)
	if err != nil {
		cancel()

		return nil, nil, err
	}

	m.mc = mc
	m.e2ee.Store(mc.Encrypted())

	var loopCtx context.Context

	loopCtx, m.roomUpdateCancel = context.WithCancel(bridgeCtx)

	m.wg.Go(func() { m.roomUpdateLoop(loopCtx) })
	m.wg.Go(m.eventLoop)
	m.wg.Go(m.verificationLoop)

	setLogLevels := func(rc *config.RuntimeConfig) {
		setBridgeLogLevel(rc)
		logState.Apply(logger, "matrixclient", mc, rc, &rc.Matrix.SharedConfig)
	}

	// The hook keeps this client alive for as long as it is registered, so Logout
	// has to remove it again. Reconcile cfg.Current() immediately under a shared
	// lock in case a live reload occurred during login / initial sync.
	m.unregisterReloadHook = bridge.RegisterAndReconcileReloadHook(cfg, sessionSettingsHook(requestedSep, defaultProvider, setLogLevels))

	if !m.authExpired.Load() && !m.loggedOut.Load() && m.ctx.Err() == nil {
		m.connected.Store(true)
	}

	return m, mc, nil
}

func (m *Matrix) disconnectHandler(onWsDisconnect []func(error)) func(error) {
	var onDisconnect func(error)
	if len(onWsDisconnect) > 0 {
		onDisconnect = onWsDisconnect[0]
	}

	return func(err error) {
		if errors.Is(err, matrixclient.ErrAuthExpired) {
			m.authExpired.Store(true)
			m.connected.Store(false)

			if m.cancel != nil {
				m.cancel()
			}

			err = bridge.WrapAuthExpired(err)
		}

		if onDisconnect != nil {
			onDisconnect(err)
		}
	}
}

// Ready implements matrixclient.Handler.
func (m *Matrix) Ready() {
	select {
	case <-m.initDone:
	case <-m.ctx.Done():
		return
	}

	if m.mc == nil || m.ctx.Err() != nil || m.loggedOut.Load() || m.authExpired.Load() {
		return
	}

	m.ready.Store(true)
	close(m.readyCh)

	// Invitations of the initial sync are not delivered to OnInvite. The snapshot
	// is taken here on the sync goroutine ahead of later syncs and enqueued
	// through eventLoop (after onConnect starts, in case more than eventQueueSize
	// invites exist) so they cannot race live events or be missed/duplicated.
	invites := m.mc.Invitations()

	if m.onConnect != nil {
		go m.onConnect()
	}

	for i := range invites {
		m.enqueueEvent(&invites[i])
	}
}

func normalizeMatrixServer(server string, insecure bool) string {
	if insecure && server != "" && !strings.Contains(server, "://") {
		return "http://" + server
	}

	return server
}

// OnReconnect implements matrixclient.ReconnectHandler.
func (m *Matrix) OnReconnect(downtime time.Duration) {
	m.OnReconnectInfo(matrixclient.ReconnectInfo{Downtime: downtime})
}

// OnLimitedTimelineBefore implements matrixclient.LimitedTimelineHandler.
// It records truncated prev_batch tokens and arms per-room event holdback
// before the sync's timeline events are dispatched so tail events cannot reach
// mm-go-irckit and advance read cursors before onConnect arms replay gates.
func (m *Matrix) OnLimitedTimelineBefore(limited map[id.RoomID]string) {
	if !m.ready.Load() || (m.ctx != nil && m.ctx.Err() != nil) || len(limited) == 0 {
		return
	}

	m.reconnectMu.Lock()
	m.recordLimitedRoomsLocked(limited, m.onConnect != nil)
	m.reconnectMu.Unlock()
}

// OnLimitedTimelineAfter implements matrixclient.LimitedTimelineHandler.
// It triggers channel synchronization for truncated timelines received while
// connected and releases the per-room holdback once onConnect arms replay gates.
func (m *Matrix) OnLimitedTimelineAfter(limited map[id.RoomID]string) {
	if !m.ready.Load() || (m.ctx != nil && m.ctx.Err() != nil) {
		return
	}

	armedRooms, gen := m.takeArmedLimitedRooms(limited)

	if m.onConnect == nil {
		if len(armedRooms) > 0 {
			m.releaseLimitedHold(armedRooms, gen)
		}

		return
	}

	if len(limited) == 0 && len(armedRooms) == 0 {
		return
	}

	logger.Infof("matrix sync timeline truncated for %d room(s), triggering channel synchronization", max(len(limited), len(armedRooms)))

	m.triggerOnConnectAndRelease(armedRooms, gen)
}

// OnReconnectInfo implements matrixclient.ReconnectInfoHandler.
func (m *Matrix) OnReconnectInfo(info matrixclient.ReconnectInfo) {
	if !m.ready.Load() || (m.ctx != nil && m.ctx.Err() != nil) {
		return
	}

	armedRooms, gen := m.takeArmedLimitedRooms(info.LimitedRooms)

	if m.eventChan != nil {
		m.sendEvent(&bridge.Event{
			Type: "reconnect",
			Data: &bridge.ReconnectEvent{},
		})
	}

	if m.onConnect == nil {
		if len(armedRooms) > 0 {
			m.releaseLimitedHold(armedRooms, gen)
		}

		return
	}

	thresh := m.cfg.Matrix().HeavySyncThreshold
	if thresh <= 0 {
		thresh = 15 * time.Minute
	}

	if !m.cfg.Matrix().ForceSyncOnReconnect && info.Downtime < thresh && len(info.LimitedRooms) == 0 && len(armedRooms) == 0 {
		return
	}

	logger.Infof("matrix sync recovered after %s, triggering channel synchronization", info.Downtime.Round(time.Second))

	m.triggerOnConnectAndRelease(armedRooms, gen)
}

func (m *Matrix) recordLimitedRoomsLocked(limited map[id.RoomID]string, armHold bool) {
	if len(limited) == 0 {
		return
	}

	if m.pendingLimited == nil {
		m.pendingLimited = make(map[id.RoomID]string, len(limited))
	}

	for roomID, prevBatch := range limited {
		if _, exists := m.pendingLimited[roomID]; exists {
			// Overlapping truncated syncs: fall back to fetching from present and filtering syncedMsgIDs.
			m.pendingLimited[roomID] = ""
		} else {
			m.pendingLimited[roomID] = prevBatch
		}
	}

	if !armHold {
		return
	}

	if m.limitedHold == nil {
		m.limitedHold = make(map[id.RoomID]*limitedRoomHold, len(limited))
	}

	m.limitedHoldGen++
	gen := m.limitedHoldGen
	rooms := make([]id.RoomID, 0, len(limited))

	for roomID := range limited {
		hold := m.limitedHold[roomID]
		if hold == nil {
			hold = &limitedRoomHold{}
			m.limitedHold[roomID] = hold
		}

		hold.gen = gen

		rooms = append(rooms, roomID)
	}

	m.limitedArmed = true
	m.limitedArmedGen = gen
	m.limitedArmedRooms = rooms
}

func (m *Matrix) takeArmedLimitedRooms(limited map[id.RoomID]string) ([]id.RoomID, uint64) {
	m.reconnectMu.Lock()
	defer m.reconnectMu.Unlock()

	if m.limitedArmed {
		rooms := m.limitedArmedRooms
		gen := m.limitedArmedGen
		m.limitedArmed = false
		m.limitedArmedGen = 0
		m.limitedArmedRooms = nil

		return rooms, gen
	}

	if len(limited) > 0 {
		m.recordLimitedRoomsLocked(limited, false)
	}

	return nil, 0
}

func (m *Matrix) triggerOnConnectAndRelease(armedRooms []id.RoomID, gen uint64) {
	go func() {
		defer func() {
			if len(armedRooms) > 0 {
				m.releaseLimitedHold(armedRooms, gen)
			}
		}()

		m.onConnect()
	}()
}

func (m *Matrix) releaseLimitedHold(rooms []id.RoomID, gen uint64) {
	m.reconnectMu.Lock()

	released := false

	for _, roomID := range rooms {
		hold := m.limitedHold[roomID]
		if hold == nil || hold.gen > gen {
			continue
		}

		if len(hold.events) > 0 {
			m.limitedReady = append(m.limitedReady, hold.events...)
			released = true
		}

		delete(m.limitedHold, roomID)
	}

	m.reconnectMu.Unlock()

	if released && m.limitedReleaseCh != nil {
		select {
		case m.limitedReleaseCh <- struct{}{}:
		default:
		}
	}
}

func (m *Matrix) sendEvent(ev *bridge.Event) {
	m.sendEventCtx(m.ctx, ev)
}

// sendEventCtx is sendEvent that also gives up when ctx is done.
func (m *Matrix) sendEventCtx(ctx context.Context, ev *bridge.Event) {
	// The event loop only starts from onConnect, which Ready triggers. Blocking
	// the sync goroutine on the unbuffered channel before that would deadlock the
	// initial sync, so its events are dropped, history is replayed on join.
	if !m.ready.Load() || m.loggedOut.Load() || (m.ctx != nil && m.ctx.Err() != nil) || (ctx != nil && ctx.Err() != nil) {
		return
	}

	select {
	case m.eventChan <- ev:
	case <-ctx.Done():
	case <-m.ctx.Done():
	}
}

// eventLoop runs the queued events one at a time, so IRC sees them in the order of
// the sync, while the sync goroutine is free to fetch the next batch.
func (m *Matrix) eventLoop() {
	for {
		m.drainLimitedReady()

		select {
		case <-m.limitedReleaseCh:
			m.drainLimitedReady()
		case ev := <-m.eventQueue:
			m.processQueuedEvent(ev)
		case <-m.ctx.Done():
			return
		}
	}
}

func (m *Matrix) drainLimitedReady() {
	for {
		m.reconnectMu.Lock()
		if len(m.limitedReady) == 0 {
			m.reconnectMu.Unlock()

			return
		}

		batch := m.limitedReady
		m.limitedReady = nil
		m.reconnectMu.Unlock()

		for _, q := range batch {
			if m.ctx != nil && m.ctx.Err() != nil {
				return
			}

			m.handleEvent(q)
			m.eventHandled(q)
		}
	}
}

func (m *Matrix) tryHoldLimitedEvent(roomID id.RoomID, ev *queuedEvent) (bool, bool) {
	m.reconnectMu.Lock()

	hold, ok := m.limitedHold[roomID]
	if !ok {
		hasReady := len(m.limitedReady) > 0
		m.reconnectMu.Unlock()

		return false, hasReady
	}

	dropped := false

	if _, isTyping := ev.ev.(*matrixclient.Typing); !isTyping {
		if len(hold.events) < maxLimitedHoldEvents {
			hold.events = append(hold.events, ev)
		} else {
			dropped = true

			if m.pendingLimited != nil {
				m.pendingLimited[roomID] = ""
			}
		}
	}

	m.reconnectMu.Unlock()

	if dropped {
		m.roomPendingCancel(ev.room, ev.progress)

		if msg, isMsg := ev.ev.(*matrixclient.Message); isMsg && msg != nil && msg.EventID != "" && m.syncedMsgIDs != nil {
			m.syncedMsgIDs.Remove(msg.EventID)
		}
	}

	return true, false
}

func (m *Matrix) processQueuedEvent(ev *queuedEvent) {
	m.drainLimitedReady()

	if roomID := queuedEventRoomID(ev); roomID != "" {
		held, hasReady := m.tryHoldLimitedEvent(roomID, ev)
		if held {
			return
		}

		if hasReady {
			m.drainLimitedReady()
		}
	}

	m.handleEvent(ev)
	m.eventHandled(ev)
}

func queuedEventRoomID(q *queuedEvent) id.RoomID {
	if q == nil {
		return ""
	}

	if q.room != "" {
		return q.room
	}

	switch e := q.ev.(type) {
	case *matrixclient.MemberChange:
		return e.RoomID
	case *matrixclient.Typing:
		return e.RoomID
	case *roomUpdate:
		if e != nil && e.ev != nil {
			return id.RoomID(e.ev.ChannelID)
		}
	}

	return ""
}

// roomProgress is what eventLoop still has to do for a room and the last message or
// edit it showed on IRC, which UpdateLastViewed may acknowledge.
type roomProgress struct {
	pending   int
	delivered id.EventID
	readWish  bool // UpdateLastViewed was refused, retry once the room's queue is drained
}

// queuedEvent is an event with the room state it was synced with, as the live state
// may have moved on by the time eventLoop gets to it: a room can turn into a DM or
// get another member.
type queuedEvent struct {
	room     id.RoomID // empty for events that are not tied to a room's read marker
	progress *roomProgress
	ev       any
	direct   bool
	peer     id.UserID // the other user of a direct room, for our own events
	echo     bool      // our own message, edit, reaction or deletion was sent from IRC, see isSentEcho
}

func (m *Matrix) handleEvent(q *queuedEvent) {
	switch e := q.ev.(type) {
	case *matrixclient.Message:
		m.handleMessage(e, q.echo, q.direct, q.peer)
	case *matrixclient.Edit:
		m.handleEdit(e, q.direct, q.peer)
	case *matrixclient.Reaction:
		m.handleReaction(e, q.direct, q.peer)
	case *matrixclient.Redaction:
		m.handleRedaction(e, q.direct, q.peer)
	case *matrixclient.PinChange:
		m.handlePin(e, q.direct, q.peer)
	case *matrixclient.Typing:
		m.handleTyping(e, q.direct)
	case *matrixclient.PresenceChange:
		m.handlePresenceChange(e)
	case *matrixclient.UserUpdate:
		m.handleUserUpdate(e)
	case *matrixclient.TopicChange:
		m.handleTopic(e, q.direct, q.peer)
	case *matrixclient.MemberChange:
		m.handleMember(e)
	case *matrixclient.Invitation:
		m.sendInvite(e)
	case *roomUpdate:
		m.sendRoomUpdate(m.ctx, e)
	}
}

// isOneToOneDM reports whether roomID is a 1:1 direct room (exactly one other peer).
// Multi-user rooms marked in m.direct (Group DMs) route as IRC channels.
func (m *Matrix) isOneToOneDM(roomID id.RoomID) bool {
	return m.mc.IsDirect(roomID) && len(m.mc.DirectUsers(roomID)) == 1
}

// snapshot captures the room state of ev at sync time.
func (m *Matrix) snapshot(ev any) *queuedEvent {
	q := &queuedEvent{ev: ev}

	var roomID id.RoomID

	switch e := ev.(type) {
	case *matrixclient.Message:
		roomID, q.direct = e.RoomID, e.Direct
		q.echo = e.Sender == m.mc.UserID() && m.isSentEcho(e.EventID, e.Text)
	case *matrixclient.Edit:
		roomID, q.direct = e.RoomID, e.Direct
	case *matrixclient.Reaction:
		roomID, q.direct = e.RoomID, e.Direct
	case *matrixclient.Redaction:
		roomID, q.direct = e.RoomID, e.Direct
	case *matrixclient.PinChange:
		roomID, q.direct = e.RoomID, m.mc.IsDirect(e.RoomID)
	case *matrixclient.TopicChange:
		roomID, q.direct = e.RoomID, m.mc.IsDirect(e.RoomID)
	case *matrixclient.Typing:
		q.direct = e.Direct && m.isOneToOneDM(e.RoomID)

		return q
	default:
		return q
	}

	q.room = roomID

	if q.direct {
		if users := m.mc.DirectUsers(roomID); len(users) == 1 {
			q.peer = users[0]
		} else {
			q.direct = false
		}
	}

	return q
}

func (m *Matrix) roomPendingAdd(roomID id.RoomID) *roomProgress {
	if roomID == "" {
		return nil
	}

	m.roomProgressMu.Lock()
	defer m.roomProgressMu.Unlock()

	p := m.roomProgress[roomID]
	if p == nil {
		p = &roomProgress{}
		m.roomProgress[roomID] = p
	}

	p.pending++

	return p
}

func (m *Matrix) roomPendingCancel(roomID id.RoomID, progress *roomProgress) {
	if roomID == "" || progress == nil {
		return
	}

	m.roomProgressMu.Lock()
	defer m.roomProgressMu.Unlock()

	if m.roomProgress[roomID] != progress {
		return
	}

	progress.pending--
}

// eventHandled records that eventLoop showed q on IRC. Messages and edits are the
// events that matrixclient reports as the latest of a room.
func (m *Matrix) eventHandled(q *queuedEvent) {
	if q.room == "" {
		return
	}

	m.roomProgressMu.Lock()

	p := m.roomProgress[q.room]
	if p == nil || (q.progress != nil && p != q.progress) {
		m.roomProgressMu.Unlock()

		return
	}

	p.pending--

	switch e := q.ev.(type) {
	case *matrixclient.Message:
		p.delivered = e.EventID
	case *matrixclient.Edit:
		p.delivered = e.EventID
	}

	retry := p.pending == 0 && p.readWish
	if retry {
		p.readWish = false
	}

	m.roomProgressMu.Unlock()

	if retry {
		// Not on eventLoop, a network call must not delay the next event.
		roomStr := q.room.String()

		m.wg.Go(func() { m.UpdateLastViewed(m.ctx, roomStr) })
	}
}

// enqueueEvent hands ev to eventLoop. The sync goroutine blocks only when the queue
// is full, as dropping a chat event is worse than delaying the sync, except for
// typing notifications, which are dropped. Everything goes through the queue, also
// before Ready, so handlers never run concurrently with eventLoop.
func (m *Matrix) enqueueEvent(ev any) {
	q := m.snapshot(ev)
	q.progress = m.roomPendingAdd(q.room)

	select {
	case m.eventQueue <- q:
		return
	default:
	}

	if _, ok := ev.(*matrixclient.Typing); ok {
		m.roomPendingCancel(q.room, q.progress)

		// Logged once per typingDropLogEvery drops, as typing events are frequent.
		if n := m.typingDropped.Add(1); n%typingDropLogEvery == 1 {
			logger.Debugf("matrix: event queue full, dropping typing events (%d dropped so far)", n)
		}

		return
	}

	select {
	case m.eventQueue <- q:
	case <-m.ctx.Done():
		m.roomPendingCancel(q.room, q.progress)
	}
}

// OnMessage implements matrixclient.Handler.
func (m *Matrix) OnMessage(msg *matrixclient.Message) {
	if m.ready.Load() && m.syncedMsgIDs != nil && msg != nil && msg.EventID != "" {
		m.syncedMsgIDs.Add(msg.EventID, struct{}{})
	}

	m.enqueueEvent(msg)
}

func (m *Matrix) cacheMessageThreadRoot(eventID, parentID id.EventID) {
	if parentID == "" {
		m.msgThreadRootCache.Add(eventID, eventID)

		return
	}

	rootID := parentID
	if r, ok := m.msgThreadRootCache.Get(parentID); ok && r != "" {
		rootID = r
	}

	m.msgThreadRootCache.Add(eventID, rootID)
}

func (m *Matrix) formatLiveMessageText(msg *matrixclient.Message, ghost *bridge.UserInfo, direct bool, text string) string {
	mxCfg := m.cfg.Matrix()
	if !mxCfg.HideReplies && msg.ParentID != "" {
		message, err := m.addParentMsg(m.ctx, msg.RoomID, msg.ParentID, text, mxCfg.ShortenRepliesTo, "@", m.shouldSuppressRoomDebug(msg.Sender, ghost, direct, msg.RoomID))
		if err != nil {
			logger.Errorf("Unable to get parent post for %s: %s", msg.EventID, m.redactErr(err))
		}

		text = message
	}

	if msg.MsgType == event.MsgEmote && text != "" {
		text = wrapEmoteText(text)
	}

	return text
}

func messagePlainText(msg *matrixclient.Message) string {
	if msg.ParentID != "" {
		return event.TrimReplyFallbackText(msg.Text)
	}

	return msg.Text
}

func (m *Matrix) handleMessage(msg *matrixclient.Message, echo, direct bool, peer id.UserID) {
	ghost := m.createUser(msg.Sender)
	if ghost == nil {
		return
	}

	// Cached before the echo check, as messages sent from IRC can be deleted or pinned too.
	m.cacheText(msg.EventID, msg.Text)
	m.cacheMessageThreadRoot(msg.EventID, msg.ParentID)

	if ghost.Me && echo {
		return
	}

	m.msgRoomCache.Add(msg.EventID, msg.RoomID)

	text := applyMatrixFontColors(messagePlainText(msg), msg.FormattedBody, m.cfg.Matrix().Formatter)

	file := m.fileFromMessage(msg)
	if file != nil && !hasCaption(msg) {
		m.sendFile(ghost, msg, file, direct, peer)

		return
	}

	// Drop empty messages before formatLiveMessageText to skip parent lookups.
	if file == nil && text == "" {
		return
	}

	// Re-check after formatting, as newline-only m.emote reduces to "".
	text = m.formatLiveMessageText(msg, ghost, direct, text)
	if file == nil && text == "" {
		return
	}

	m.sendText(ghost, msg.RoomID, direct, peer, msg.EventID, msg.ParentID, text, "", m.messageType(text), msg.Timestamp)

	if file != nil {
		m.sendFile(ghost, msg, file, direct, peer)
	}
}

func wrapEmoteText(text string) string {
	trimmed := strings.TrimRight(text, "\n")
	if trimmed == "" {
		return ""
	}

	return "\x01ACTION " + trimmed + "\x01"
}

// parseCTCPAction unwraps a CTCP ACTION (/me) envelope, tolerating a missing
// trailing \x01 to match bridge/mattermost and bridge/slack.
func parseCTCPAction(text string) (string, bool) {
	after, ok := strings.CutPrefix(text, "\x01ACTION ")
	if !ok {
		return text, false
	}

	return strings.TrimSuffix(after, "\x01"), true
}

func (m *Matrix) sendTracked(
	text string,
	sendPlain func(string) (id.EventID, error),
	sendEmote func(string) (id.EventID, error),
) (string, id.EventID, error) {
	body, isEmote := parseCTCPAction(text)
	body = m.resolveOutboundMentions(body)

	m.beginSend(body)

	var (
		eventID id.EventID
		err     error
	)

	if isEmote {
		eventID, err = sendEmote(body)
	} else {
		eventID, err = sendPlain(body)
	}

	m.endSend(body, eventID, err)

	return body, eventID, err
}

func (m *Matrix) sendFile(ghost *bridge.UserInfo, msg *matrixclient.Message, file *bridge.File, direct bool, peer id.UserID) {
	channelType := ""
	if direct {
		channelType = "D"
	}

	receiver := m.dmReceiver(ghost, direct, peer)
	if receiver == nil {
		return
	}

	m.sendEvent(&bridge.Event{
		Type: "file_event",
		Data: &bridge.FileEvent{
			Receiver:    receiver,
			Sender:      ghost,
			ChannelID:   msg.RoomID.String(),
			ChannelType: channelType,
			Files:       []*bridge.File{file},
			MessageID:   msg.EventID.String(),
			ParentID:    msg.ParentID.String(),
			CreateAt:    msg.Timestamp,
		},
	})
}

// OnReaction implements matrixclient.Handler.
func (m *Matrix) OnReaction(r *matrixclient.Reaction) {
	m.enqueueEvent(r)
}

type reactionContext struct {
	channelType    string
	receiver       *bridge.UserInfo
	parentUser     *bridge.UserInfo
	threadParentID id.EventID
	text           string
}

func (m *Matrix) buildReactionContext(sender id.UserID, ghost *bridge.UserInfo, roomID id.RoomID, targetID id.EventID, direct bool, peer id.UserID) (reactionContext, bool) {
	receiver := m.dmReceiver(ghost, direct, peer)
	if receiver == nil {
		return reactionContext{}, false
	}

	mxCfg := m.cfg.Matrix()

	var text string

	if !mxCfg.HideReplies {
		logExcluded := m.shouldSuppressRoomDebug(sender, ghost, direct, roomID)

		message, err := m.addParentMsg(m.ctx, roomID, targetID, text, mxCfg.ShortenRepliesTo, "@", logExcluded)
		if err != nil {
			logger.Errorf("Unable to get parent post for %s: %s", targetID, m.redactErr(err))
		} else {
			text = message
		}
	}

	channelType := ""
	if direct {
		channelType = "D"
	}

	threadParentID := m.resolveThreadRoot(m.ctx, roomID, targetID)
	if threadParentID == targetID {
		threadParentID = ""
	}

	return reactionContext{
		channelType:    channelType,
		receiver:       receiver,
		parentUser:     m.reactionParentUser(m.ctx, roomID, targetID, mxCfg.HideReactions),
		threadParentID: threadParentID,
		text:           text,
	}, true
}

func (m *Matrix) handleReaction(r *matrixclient.Reaction, direct bool, peer id.UserID) {
	m.msgRoomCache.Add(r.ParentID, r.RoomID)

	// Cache reaction metadata before the ShowOwnReactions check so redacting an
	// own reaction still recognizes it as a reaction removal rather than a deleted post.
	if m.reactionMetaCache != nil && r.EventID != "" {
		m.reactionMetaCache.Add(r.EventID, reactionMeta{
			parentID: r.ParentID,
			key:      r.Key,
		})
	}

	ghost := m.createUser(r.Sender)
	if ghost == nil || (ghost.Me && !m.cfg.Matrix().ShowOwnReactions) {
		return
	}

	rc, ok := m.buildReactionContext(r.Sender, ghost, r.RoomID, r.ParentID, direct, peer)
	if !ok {
		return
	}

	m.sendEvent(&bridge.Event{
		Type: "reaction_add",
		Data: &bridge.ReactionAddEvent{
			ChannelID:   r.RoomID.String(),
			MessageID:   string(r.ParentID),
			Receiver:    rc.receiver,
			Sender:      ghost,
			Reaction:    r.Key,
			ChannelType: rc.channelType,
			ParentUser:  rc.parentUser,
			Message:     rc.text,
			ParentID:    rc.threadParentID.String(),
		},
	})
}

func (m *Matrix) reactionParentUser(ctx context.Context, roomID id.RoomID, targetID id.EventID, hideReactions bool) *bridge.UserInfo {
	if m.mc == nil || targetID == "" {
		return nil
	}

	if ev := m.mc.GetCachedEvent(targetID); ev != nil && ev.Sender != "" {
		return m.createUser(ev.Sender)
	}

	if hideReactions || roomID == "" {
		return nil
	}

	lookupCtx, cancel := withEventLookupTimeout(ctx)
	defer cancel()

	ev, err := m.mc.Event(lookupCtx, roomID, targetID)
	if err != nil || ev == nil || ev.Sender == "" {
		return nil
	}

	return m.createUser(ev.Sender)
}

func (m *Matrix) Invite(ctx context.Context, channelID, username string) error {
	userID, ok := m.resolveUserID(username)
	if !ok {
		return errors.New("unknown user " + username)
	}

	return m.mc.Invite(ctx, id.RoomID(channelID), userID)
}

func (m *Matrix) IsChannelMember(channelID string) bool {
	if m.mc == nil || channelID == "" {
		return false
	}

	return m.mc.IsJoined(id.RoomID(channelID))
}

func (m *Matrix) Join(ctx context.Context, channelName string) (string, string, error) {
	// "space/room" joins a room of a space we know of.
	if spaceName, name, ok := strings.Cut(channelName, "/"); ok && !strings.HasPrefix(channelName, "#") {
		if spaceID := m.mc.TeamByName(spaceName); spaceID != "" {
			channelID := m.GetChannelID(ctx, "#"+name, spaceID.String())
			if channelID == "" {
				return "", "", errors.New("room " + name + " not found in " + spaceName)
			}

			return channelID, spaceID.String(), nil
		}
	}

	// CmdJoin strips the leading '#' of an alias like "#room:server".
	target := channelName
	if !strings.HasPrefix(target, "!") && !strings.HasPrefix(target, "#") { //nolint:nestif
		// A listed name can contain a colon (a homeserver with a port), so known rooms come first.
		// Prefix with '#' so GetChannelID skips the 1:1 DM peer fallback.
		if channelID := m.GetChannelID(ctx, "#"+target, ""); channelID != "" {
			target = channelID
		} else {
			// Clients rejoin saved names that still carry the default provider. Keep it
			// explicit, as matrixclient appends the provider it was started with.
			if provider := m.defaultProvider; provider != "" {
				if name, ok := strings.CutSuffix(target, "/"+provider); ok {
					target = name + ":" + provider
				}
			}

			// Without a homeserver, Join appends the default provider.
			target = "#" + target
		}
	}

	roomID, err := m.mc.Join(ctx, target)
	if err != nil {
		return "", "", err
	}

	return roomID.String(), "", nil
}

func (m *Matrix) List(ctx context.Context) (map[string]string, error) {
	all, names := m.roomsWithNames()
	rooms := make(map[string]string, len(all))
	teamNames := make(map[id.RoomID]string)

	for _, room := range all {
		if m.isOneToOneDM(room.ID) {
			continue
		}

		roomName := names[room.ID]

		name := "#" + roomName

		if teams := m.mc.RoomTeams(room.ID); len(teams) > 0 {
			teamName, ok := teamNames[teams[0]]
			if !ok {
				teamName = m.GetTeamName(ctx, teams[0].String())
				teamNames[teams[0]] = teamName
			}

			name = teamName + "/" + roomName
		}

		rooms[name] = strings.ReplaceAll(m.mc.Topic(room.ID), "\n", " | ")
	}

	return rooms, nil
}

func (m *Matrix) forgetRoom(roomID id.RoomID) {
	if roomID == "" {
		return
	}

	m.nameResolveTried.Delete(roomID)

	m.roomProgressMu.Lock()
	delete(m.roomProgress, roomID)
	m.roomProgressMu.Unlock()

	m.reconnectMu.Lock()
	delete(m.pendingLimited, roomID)
	delete(m.limitedHold, roomID)
	m.reconnectMu.Unlock()
}

func (m *Matrix) Part(ctx context.Context, channelID string) error {
	roomID := id.RoomID(channelID)

	err := m.mc.Leave(ctx, roomID)
	if err != nil {
		return err
	}

	m.forgetRoom(roomID)

	return nil
}

func (m *Matrix) UpdateChannels(ctx context.Context) error {
	return nil
}

func (m *Matrix) Logout(ctx context.Context) error {
	m.logoutOnce.Do(func() {
		m.connected.Store(false)
		m.loggedOut.Store(true)

		if m.unregisterReloadHook != nil {
			m.unregisterReloadHook()
		}

		m.sendLogoutEvent(ctx)

		// Cancel bridge contexts before mc.Logout() so matrixclient callbacks
		// blocked in enqueueEvent / sendEvent / Ready unblock immediately and
		// mc.Logout()'s c.wg.Wait() cannot deadlock.
		if m.roomUpdateCancel != nil {
			m.roomUpdateCancel()
		}

		if m.cancel != nil {
			m.cancel()
		}

		// Wait for bridge loops to exit before revoking media tokens and closing the E2EE store.
		m.wg.Wait()

		m.attachmentStore().Purge()

		if m.mc != nil {
			m.mc.Logout()
		}

		m.purgeSessionCaches()
	})

	return nil
}

func (m *Matrix) purgeSessionCaches() {
	m.purgeSessionMaps()
	m.purgeSessionLRUs()
}

func (m *Matrix) purgeSessionMaps() {
	m.roomProgressMu.Lock()
	clear(m.roomProgress)
	m.roomProgressMu.Unlock()

	m.reconnectMu.Lock()
	clear(m.pendingLimited)
	clear(m.limitedHold)
	clear(m.limitedReady)
	m.limitedReady = nil
	m.limitedArmed = false
	m.limitedArmedGen = 0
	m.limitedArmedRooms = nil
	m.reconnectMu.Unlock()

	m.roomNamesMu.Lock()
	clear(m.roomNames)
	clear(m.roomIDByName)
	m.roomNamesMu.Unlock()

	m.roomUpdateMu.Lock()
	clear(m.roomUpdates)
	m.roomUpdates = nil
	m.roomUpdateMu.Unlock()
}

func (m *Matrix) purgeSessionLRUs() {
	m.sentMu.Lock()
	clear(m.pendingSends)
	purgeLRUCache(m.sentCache)
	m.sentMu.Unlock()

	m.editMu.Lock()
	purgeLRUCache(m.editEventIDs)
	purgeLRUCache(m.latestEditIDs)
	m.editMu.Unlock()

	purgeLRUCache(m.msgParentCache)
	purgeLRUCache(m.msgLastSentCache)
	purgeLRUCache(m.msgRoomCache)
	purgeLRUCache(m.msgTextCache)
	purgeLRUCache(m.msgThreadRootCache)
	purgeLRUCache(m.reactionCache)
	purgeLRUCache(m.reactionMetaCache)
	purgeLRUCache(m.syncedMsgIDs)
	purgeLRUCache(m.userResolveCache)
	purgeLRUCache(m.userInfoCache)
	purgeLRUCache(m.nickCache)
}

func purgeLRUCache[K comparable, V any](c *lru.Cache[K, V]) {
	if c != nil {
		c.Purge()
	}
}

func (m *Matrix) sendLogoutEvent(ctx context.Context) {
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

func (m *Matrix) redactLogs() bool {
	return m != nil && m.cfg.RedactMessageLogsEnabled()
}

func (m *Matrix) redactVal(s string) string {
	return config.RedactLogValue(m.redactLogs(), s)
}

func (m *Matrix) redactErr(err error) error {
	return config.RedactLogError(m.redactLogs(), err)
}

func (m *Matrix) MsgUser(ctx context.Context, userID, text string) (string, error) {
	return m.MsgUserThread(ctx, userID, "", text)
}

func (m *Matrix) MsgUserThread(ctx context.Context, userID, parentID, text string) (string, error) {
	if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		logger.Debugf("sending message '%s' '%s' '%s'", userID, parentID, m.redactVal(text))
	}

	uid, ok := m.resolveUserID(userID)
	if !ok {
		return "", errors.New("unknown user " + userID)
	}

	roomID := m.mc.DirectRoom(uid)

	var rootID id.EventID
	if parentID != "" {
		rootID = m.resolveThreadRoot(ctx, roomID, ensureEventID(parentID))
	}

	text, eventID, err := m.sendTracked(
		text,
		func(body string) (id.EventID, error) { return m.mc.SendDirect(ctx, uid, rootID, body) },
		func(body string) (id.EventID, error) { return m.mc.SendDirectEmote(ctx, uid, rootID, body) },
	)
	if err != nil {
		logger.Error("msguserthread sending message: error ", m.redactErr(err))

		return "", err
	}

	roomID = m.mc.DirectRoom(uid)
	if roomID != "" {
		m.msgRoomCache.Add(eventID, roomID)
		m.cacheText(eventID, text)

		if rootID != "" {
			m.msgThreadRootCache.Add(eventID, rootID)
		} else {
			m.msgThreadRootCache.Add(eventID, eventID)
		}
	}

	return m.recordSentWithRoom(ctx, m.dmLastSentLabel(uid, userID), roomID, eventID, rootID.String(), text), nil
}

func (m *Matrix) MsgUserQuote(ctx context.Context, userID, threadID, quotedPostID string, threaded bool, text string) (string, string, error) {
	if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		logger.Debugf("msguserquote: sending quoted reply '%s' '%s' '%s' (threaded=%v) '%s'", userID, threadID, quotedPostID, threaded, m.redactVal(text))
	}

	uid, ok := m.resolveUserID(userID)
	if !ok {
		return "", "", errors.New("unknown user " + userID)
	}

	roomID := m.mc.DirectRoom(uid)

	quotedID := ensureEventID(quotedPostID)

	err := m.validateQuoteTarget(roomID, quotedID, threadID, threaded)
	if err != nil {
		return "", "", err
	}

	var rootID id.EventID

	if threaded {
		targetID := quotedID
		if threadID != "" {
			targetID = ensureEventID(threadID)
		}

		rootID = m.resolveThreadRoot(ctx, roomID, targetID)
	}

	text, eventID, err := m.sendTracked(
		text,
		func(body string) (id.EventID, error) { return m.mc.SendDirectReply(ctx, uid, rootID, quotedID, body) },
		func(body string) (id.EventID, error) {
			return m.mc.SendDirectEmoteReply(ctx, uid, rootID, quotedID, body)
		},
	)
	if err != nil {
		logger.Error("msguserquote sending message: error ", m.redactErr(err))

		return "", "", err
	}

	roomID = m.mc.DirectRoom(uid)
	if roomID != "" {
		m.msgRoomCache.Add(eventID, roomID)
		m.cacheText(eventID, text)

		if rootID != "" {
			m.msgThreadRootCache.Add(eventID, rootID)
		} else {
			m.msgThreadRootCache.Add(eventID, eventID)
		}
	}

	return m.recordSentWithRoom(ctx, m.dmLastSentLabel(uid, userID), roomID, eventID, rootID.String(), text), rootID.String(), nil
}

func (m *Matrix) dmLastSentLabel(uid id.UserID, fallback string) string {
	if peer := m.createUser(uid); peer != nil && peer.Nick != "" {
		return peer.Nick
	}

	return cmp.Or(fallback, uid.String())
}

func (m *Matrix) beginSend(text string) {
	m.sentMu.Lock()
	m.pendingSends[text]++
	m.sentMu.Unlock()
}

func (m *Matrix) endSend(text string, eventID id.EventID, err error) {
	m.sentMu.Lock()
	defer m.sentMu.Unlock()

	if m.pendingSends[text] <= 1 {
		delete(m.pendingSends, text)
	} else {
		m.pendingSends[text]--
	}

	if err == nil {
		m.sentCache.Add(eventID, struct{}{})
	}
}

// isSentEcho reports whether our own message was sent from IRC. A message with
// the text of a send in flight is taken as its echo, as the event ID isn't known yet.
func (m *Matrix) isSentEcho(eventID id.EventID, text string) bool {
	m.sentMu.Lock()
	defer m.sentMu.Unlock()

	if _, ok := m.sentCache.Get(eventID); ok {
		return true
	}

	return m.pendingSends[text] > 0
}

func (m *Matrix) recordSent(ctx context.Context, channelID string, eventID id.EventID, parentID, text string) string {
	return m.recordSentWithRoom(ctx, channelID, id.RoomID(channelID), eventID, parentID, text)
}

func (m *Matrix) recordSentWithRoom(ctx context.Context, channelID string, roomID id.RoomID, eventID id.EventID, parentID, text string) string {
	name := channelID
	if strings.HasPrefix(channelID, "!") {
		name = m.GetChannelName(ctx, channelID)
	}

	summary := m.formatSummary(text, lastSentSummaryLen, "@")

	if parentID == "" {
		m.msgLastSentCache.Add(eventID.String(), name+": "+summary)

		return eventID.String()
	}

	if roomID == "" {
		roomID, _ = m.roomOf(ctx, parentID)
	}

	if !m.cfg.Matrix().HideReplies && roomID != "" {
		parentMsg, err := m.addParentMsg(ctx, roomID, id.EventID(parentID), summary, m.cfg.Matrix().ShortenRepliesTo, "@", false)
		if err != nil {
			logger.Errorf("recordSent: unable to get parent post for %s: %s", parentID, m.redactErr(err))
		} else {
			summary = parentMsg
		}
	}

	m.msgLastSentCache.Add(parentID, name+": "+summary)

	return eventID.String()
}

func (m *Matrix) MsgChannel(ctx context.Context, channelID, text string) (string, error) {
	return m.MsgChannelThread(ctx, channelID, "", text)
}

func (m *Matrix) MsgChannelThread(ctx context.Context, channelID, parentID, text string) (string, error) {
	if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		logger.Debugf("msgchannelthread: sending message thread '%s' '%s' '%s'", m.roomLabel(id.RoomID(channelID)), parentID, m.redactVal(text))
	}

	roomID := id.RoomID(channelID)

	var rootID id.EventID
	if parentID != "" {
		rootID = m.resolveThreadRoot(ctx, roomID, ensureEventID(parentID))
	}

	text, eventID, err := m.sendTracked(
		text,
		func(body string) (id.EventID, error) { return m.mc.Send(ctx, roomID, rootID, body) },
		func(body string) (id.EventID, error) { return m.mc.SendEmote(ctx, roomID, rootID, body) },
	)
	if err != nil {
		return "", err
	}

	m.msgRoomCache.Add(eventID, roomID)
	m.cacheText(eventID, text)

	if rootID != "" {
		m.msgThreadRootCache.Add(eventID, rootID)
	} else {
		m.msgThreadRootCache.Add(eventID, eventID)
	}

	return m.recordSent(ctx, channelID, eventID, rootID.String(), text), nil
}

func (m *Matrix) MsgChannelQuote(ctx context.Context, channelID, threadID, quotedPostID string, threaded bool, text string) (string, string, error) {
	if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		logger.Debugf("msgchannelquote: sending quoted reply '%s' '%s' '%s' (threaded=%v) '%s'", m.roomLabel(id.RoomID(channelID)), threadID, quotedPostID, threaded, m.redactVal(text))
	}

	roomID := id.RoomID(channelID)

	quotedID := ensureEventID(quotedPostID)

	err := m.validateQuoteTarget(roomID, quotedID, threadID, threaded)
	if err != nil {
		return "", "", err
	}

	var rootID id.EventID

	if threaded {
		targetID := quotedID
		if threadID != "" {
			targetID = ensureEventID(threadID)
		}

		rootID = m.resolveThreadRoot(ctx, roomID, targetID)
	}

	text, eventID, err := m.sendTracked(
		text,
		func(body string) (id.EventID, error) { return m.mc.SendReply(ctx, roomID, rootID, quotedID, body) },
		func(body string) (id.EventID, error) { return m.mc.SendEmoteReply(ctx, roomID, rootID, quotedID, body) },
	)
	if err != nil {
		return "", "", err
	}

	m.msgRoomCache.Add(eventID, roomID)
	m.cacheText(eventID, text)

	if rootID != "" {
		m.msgThreadRootCache.Add(eventID, rootID)
	} else {
		m.msgThreadRootCache.Add(eventID, eventID)
	}

	return m.recordSent(ctx, channelID, eventID, rootID.String(), text), rootID.String(), nil
}

func (m *Matrix) ModifyPost(ctx context.Context, msgID, text string) error {
	targetID := ensureEventID(msgID)

	roomID, ok := m.roomOf(ctx, targetID.String())
	if !ok {
		return errors.New("unknown message " + msgID)
	}

	m.msgParentCache.Remove(targetID)

	if text == "" {
		return m.deletePost(ctx, roomID, targetID)
	}

	text = m.resolveOutboundMentions(text)

	editID, err := m.mc.Edit(ctx, roomID, targetID, text)
	if err != nil {
		return err
	}

	m.editMu.Lock()
	m.cacheText(targetID, text)

	if editID != "" {
		m.editEventIDs.Add(editID, targetID)
		m.latestEditIDs.Add(targetID, editID)
	}

	m.editMu.Unlock()

	return nil
}

func (m *Matrix) deletePost(ctx context.Context, roomID id.RoomID, targetID id.EventID) error {
	err := m.mc.Delete(ctx, roomID, targetID)
	if err != nil {
		return err
	}

	if m.latestEditIDs != nil {
		m.editMu.Lock()
		m.latestEditIDs.Remove(targetID)
		m.editMu.Unlock()
	}

	if m.cfg != nil && m.cfg.Matrix().DisableShowOwnModified && m.msgTextCache != nil {
		m.msgTextCache.Remove(targetID)
	}

	m.attachmentStore().RevokeMessage(targetID.String())

	if m.msgLastSentCache != nil {
		m.msgLastSentCache.Remove(targetID.String())
	}

	return nil
}

func (m *Matrix) Topic(ctx context.Context, channelID string) string {
	return m.mc.Topic(id.RoomID(channelID))
}

func (m *Matrix) SetTopic(ctx context.Context, channelID, text string) error {
	return m.mc.SetTopic(ctx, id.RoomID(channelID), text)
}

func (m *Matrix) verifiedLastActivity(uid id.UserID, status string, now time.Time) int64 {
	// The two reads aren't atomic: if the verification changed in between, a concurrent
	// refresh replaced the activity, so treat the pair as unverified.
	verified := m.mc.StatusVerifiedAt(uid)
	// Presence activity is in milliseconds.
	lastActivity := m.mc.GetUserLastActivity(uid) / 1000

	// If the refresh failed, the cached value may be arbitrarily old, so omit
	// it rather than show a misleading "Last online".
	if status != matrixclient.StatusOnline && lastActivity > 0 {
		if verified == 0 || verified != m.mc.StatusVerifiedAt(uid) || now.Unix()-verified > 5*60 {
			logger.Debugf("StatusUser: User: %s omitting unverified lastOnline (%d, verified %d)", uid, lastActivity, verified)

			return 0
		}
	}

	return lastActivity
}

func (m *Matrix) StatusUser(ctx context.Context, userID string) (string, error) {
	if userID == "" || m.mc == nil {
		return "", nil
	}

	uid, ok := m.resolveUserID(userID)
	if !ok {
		return "", nil
	}

	err := m.mc.UpdateStatus(ctx, uid)
	if err != nil {
		return "", err
	}

	prefix := m.mc.GetStatus(uid)
	localTime := m.mc.GetUserLocalTime(ctx, uid)
	now := time.Now()
	lastActivity := m.verifiedLastActivity(uid, prefix, now)

	var lastOnline string

	if lastActivity > 0 {
		diff := max(0, now.Unix()-lastActivity)
		if prefix == matrixclient.StatusOnline {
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

	if custom := m.mc.GetUserCustomStatus(uid); custom != "" {
		status += ": " + custom
	}

	return status, nil
}

func (m *Matrix) HasCustomStatus(userID string) bool {
	uid, ok := m.resolveUserID(userID)

	return ok && m.mc.GetUserCustomStatus(uid) != ""
}

func (m *Matrix) StatusUsers(ctx context.Context) (map[string]string, error) {
	raw := m.mc.GetStatuses()
	statuses := make(map[string]string, len(raw))

	for userID, status := range raw {
		if ident := m.cachedUserIdent(userID); ident != "" {
			statuses[ident] = status
		}
	}

	return statuses, nil
}

func (m *Matrix) handlePresenceChange(p *matrixclient.PresenceChange) {
	if p == nil || p.UserID == "" {
		return
	}

	ident := m.cachedUserIdent(p.UserID)
	if ident == "" {
		return
	}

	m.sendEvent(&bridge.Event{
		Type: "status_change",
		Data: &bridge.StatusChangeEvent{
			UserID: ident,
			Status: p.Status,
		},
	})
}

func (m *Matrix) cachedUserIdent(userID id.UserID) string {
	if m.userInfoCache != nil {
		if cached, ok := m.userInfoCache.Peek(userID); ok {
			return cached.user
		}
	}

	localpart, homeserver, err := userID.Parse()
	if err != nil {
		return ""
	}

	return userIdent(localpart, homeserver, userID)
}

func (m *Matrix) IsOnline(status string) bool {
	return status == "online" || (strings.HasPrefix(status, "online (") && !strings.Contains(status, "): "))
}

func (m *Matrix) Protocol() string {
	return "matrix"
}

func (m *Matrix) Kick(ctx context.Context, channelID, username string) error {
	userID, ok := m.resolveUserID(username)
	if !ok {
		return errors.New("unknown user " + username)
	}

	return m.mc.Kick(ctx, id.RoomID(channelID), userID, "")
}

func (m *Matrix) SetStatus(ctx context.Context, status string) error {
	// PUT /presence/{userId}/status replaces the presence state wholesale on
	// Synapse, so omitting status_msg clears it; forward the cached message to
	// preserve any custom status.
	return m.mc.SetStatus(ctx, status, m.mc.GetUserCustomStatus(m.mc.UserID()))
}

// SetOnlineOnConnect implements bridge.ConnectPresenceSetter.
func (m *Matrix) SetOnlineOnConnect() bool {
	return true
}

func (m *Matrix) Nick(ctx context.Context, name string) error {
	return m.mc.SetDisplayName(ctx, name)
}

func (m *Matrix) GetChannelName(ctx context.Context, channelID string) string {
	m.resolveRoomName(ctx, id.RoomID(channelID))

	channel, err := m.GetChannel(ctx, channelID)
	if err != nil {
		return channelID
	}

	if channel.DM {
		return channel.Name
	}

	return "#" + channel.Name
}

// resolveRoomName looks up a room known only by its ID before its channel is
// created, within a short deadline. Later failures are healed in the background.
func (m *Matrix) resolveRoomName(ctx context.Context, roomID id.RoomID) {
	timeout := min(roomNameResolveTimeout, m.nameBudget.remaining())
	if timeout <= 0 || !m.nameResolveDue(roomID) {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	defer func() { m.nameBudget.spend(time.Since(start)) }()

	m.mc.ResolveRoomName(ctx, roomID)
}

func (m *Matrix) GetChannelUserIDs(ctx context.Context, channelID string) ([]string, error) {
	ids, err := m.mc.RoomUsers(ctx, id.RoomID(channelID))
	if err != nil {
		return nil, err
	}

	logger.Debugf("GetChannelUserIDs %s %d", m.roomLabel(id.RoomID(channelID)), len(ids))

	idents := make([]string, 0, len(ids))

	for _, userID := range ids {
		if userID == "" {
			continue
		}

		if m.userInfoCache != nil {
			if cached, ok := m.userInfoCache.Peek(userID); ok {
				idents = append(idents, cached.user)

				continue
			}
		}

		localpart, homeserver, parseErr := userID.Parse()
		if parseErr != nil {
			continue
		}

		ident := userIdent(localpart, homeserver, userID)
		if m.userResolveCache != nil {
			m.userResolveCache.Add(strings.ToLower(ident), userID)
		}

		idents = append(idents, ident)
	}

	return idents, nil
}

func (m *Matrix) GetChannelUsers(ctx context.Context, channelID string) ([]*bridge.UserInfo, error) {
	ids, err := m.mc.RoomUsers(ctx, id.RoomID(channelID))
	if err != nil {
		return nil, err
	}

	logger.Debugf("GetChannelUsers %s %d", m.roomLabel(id.RoomID(channelID)), len(ids))

	users := make([]*bridge.UserInfo, 0, len(ids))

	for _, userID := range ids {
		u := m.createUser(userID)
		if u != nil {
			users = append(users, u)
		}
	}

	return users, nil
}

func (m *Matrix) GetUsers() []*bridge.UserInfo {
	userIDs := m.mc.KnownUsers()

	logger.Debugf("GetUsers %d", len(userIDs))

	users := make([]*bridge.UserInfo, 0, len(userIDs))

	for _, userID := range userIDs {
		u := m.createUser(userID)
		if u != nil {
			users = append(users, u)
		}
	}

	return users
}

func (m *Matrix) GetChannels() []*bridge.ChannelInfo {
	rooms, names := m.roomsWithNames()
	channels := make([]*bridge.ChannelInfo, 0, len(rooms))

	for _, room := range rooms {
		channels = append(channels, m.channelInfo(room, names[room.ID]))
	}

	return channels
}

// channelInfo builds the channel for a room, RoomTeams being the costly part.
func (m *Matrix) channelInfo(room matrixclient.RoomInfo, name string) *bridge.ChannelInfo {
	isDM := room.IsDirect && len(m.mc.DirectUsers(room.ID)) == 1
	teamID := ""

	if !isDM {
		if teams := m.mc.RoomTeams(room.ID); len(teams) > 0 {
			teamID = teams[0].String()
		}
	}

	// IsDMChannelName and GetDMUser need the raw room ID of a one-to-one DM.
	if isDM {
		name = room.ID.String()
	}

	return &bridge.ChannelInfo{
		Name:       name,
		ID:         room.ID.String(),
		TeamID:     teamID,
		DM:         isDM,
		Private:    false,
		LastPostAt: room.LastActivity,
	}
}

func (m *Matrix) GetChannel(ctx context.Context, channelID string) (*bridge.ChannelInfo, error) {
	roomID := id.RoomID(channelID)

	room, ok := m.mc.Room(roomID)
	if !ok {
		return nil, errors.New("channel not found")
	}

	base := strings.TrimPrefix(room.Name, "#")

	m.roomNamesMu.Lock()
	rn, ok := m.roomNames[roomID]
	m.roomNamesMu.Unlock()

	var name string
	if ok && rn.base == base {
		name = rn.name
	} else {
		_, names := m.roomsWithNames()
		name = names[roomID]
	}

	return m.channelInfo(room, name), nil
}

func (m *Matrix) GetChannelCount() int {
	return len(m.mc.Rooms())
}

// UsersPartial implements bridge.PartialUserLoader (Matrix only caches users from joined rooms).
func (m *Matrix) UsersPartial() (bool, int) {
	return true, 0
}

func (m *Matrix) GetUser(ctx context.Context, userID string) *bridge.UserInfo {
	uid, ok := m.resolveUserID(userID)
	if !ok {
		return nil
	}

	return m.createUser(uid)
}

func (m *Matrix) GetUserChannels(_ context.Context, userID string) ([]string, error) {
	if m.mc == nil {
		return []string{}, nil
	}

	uid, ok := m.resolveUserID(userID)
	if !ok {
		return []string{}, nil
	}

	var channels []string

	rooms, names := m.roomsWithNames()

	for _, room := range rooms {
		if m.isOneToOneDM(room.ID) {
			continue
		}

		if m.mc.RoomHasCachedMember(room.ID, uid) {
			channels = append(channels, "#"+names[room.ID])
		}
	}

	return channels, nil
}

func (m *Matrix) GetUserCount() int {
	return m.mc.GetUserCount()
}

// GetAPIStats returns cumulative outbound REST API call statistics for Matrix,
// excluding long-poll /sync requests.
func (m *Matrix) GetAPIStats() bridge.APIStats {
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

func (m *Matrix) GetMe() *bridge.UserInfo {
	return m.createUser(m.mc.UserID())
}

func (m *Matrix) GetUserByUsername(ctx context.Context, username string) *bridge.UserInfo {
	userID, ok := m.resolveUserID(username)
	if !ok {
		return nil
	}

	return m.createUser(userID)
}

// UserDetails returns on-demand WHOIS details (directory URL, avatar URL, and verification status).
func (m *Matrix) UserDetails(ctx context.Context, userID string) bridge.UserDetails {
	if userID == "" || m.mc == nil {
		return bridge.UserDetails{}
	}

	uid, ok := m.resolveUserID(userID)
	if !ok {
		return bridge.UserDetails{}
	}

	isBot := m.mc.IsBot(uid)

	var directory string

	if !isBot {
		localpart, homeserver, err := uid.Parse()
		if err == nil {
			_, myHomeserver, _ := m.mc.UserID().Parse()
			nick := m.userNick(localpart, homeserver, uid, myHomeserver)
			directory = m.directoryURL(homeserver, myHomeserver, nick, localpart)
		}
	}

	secure, err := m.mc.UserVerified(ctx, uid)

	return bridge.UserDetails{
		Directory: directory,
		Photo:     m.mc.GetUserAvatarURL(ctx, uid),
		Secure:    err == nil && secure,
		IsBot:     isBot,
	}
}

// hostWithoutPort drops the port from a server name, as an IRC host can't contain ':'.
func hostWithoutPort(serverName string) string {
	host, _, err := net.SplitHostPort(serverName)
	if err != nil {
		return serverName
	}

	return host
}

// nickAffixes returns the text placed before the homeserver and after it in a
// remote user's nick. "[]" is special and wraps it as localpart[homeserver].
func nickAffixes(sep string) (string, string) {
	if sep == "[]" {
		return "[", "]"
	}

	return sep, ""
}

// Matrix IDs can be 255 bytes and escaping can triple a nick, which would push the
// nick!ident@host prefix past the 512 byte IRC line limit and truncate the command.
const (
	maxNickLen  = 64
	maxIdentLen = 96
)

// capLen shortens s to at most limit bytes, ending in "^h" and a hash of the user ID so that
// distinct users keep distinct values. 'h' isn't a hex digit, so the suffix can't equal an
// escape sequence ('^' plus two hex digits) and a capped value never matches an uncapped one.
func capLen(s string, userID id.UserID, limit int) string {
	if len(s) <= limit {
		return s
	}

	sum := sha256.Sum256([]byte(userID))

	// Don't split an escape sequence ('^' plus two digits).
	cut := limit - 14
	for cut > 0 && strings.LastIndexByte(s[max(cut-2, 0):cut], '^') >= 0 {
		cut--
	}

	// Drops a rune that the cut left incomplete.
	head := strings.ToValidUTF8(s[:cut], "")

	return head + "^h" + hex.EncodeToString(sum[:6])
}

// validNickSep reports whether sep can safely separate localpart and homeserver in a nick.
// Letters and digits are rejected as nick lookups are case-insensitive, '^' is the escape
// marker, '.', '-', '_' can occur in homeservers and localparts, and the characters that
// sanitizeNick replaces would collapse into '-'. Escaping can't separate any of those.
func validNickSep(sep string) bool {
	for _, r := range sep {
		if r > '~' || r <= ' ' || strings.ContainsRune("^.-_!+%@&#$'\"?*,~", r) {
			return false
		}

		if r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return false
		}
	}

	return sep != ""
}

// "[]\\~" fold to "{}|^" under IRC's rfc1459 case mapping, so all of them are escaped.
var nickReservedASCII = func() [128]bool {
	var t [128]bool

	for _, b := range []byte("^!+%@&#$:'\"?*, []\\{}|~") {
		t[b] = true
	}

	return t
}()

func isASCIISep(sep string) bool {
	for i := range len(sep) {
		if sep[i] >= 0x80 {
			return false
		}
	}

	return true
}

func escapeNickPartASCII(part, sep string) string {
	const hexDigits = "0123456789abcdef"

	firstEsc := -1

	for i := range len(part) {
		c := part[i]
		if c < 128 && (nickReservedASCII[c] || strings.IndexByte(sep, c) >= 0) {
			firstEsc = i

			break
		}
	}

	if firstEsc < 0 {
		return part
	}

	var b strings.Builder

	b.Grow(len(part) + 6)
	b.WriteString(part[:firstEsc])

	for i := firstEsc; i < len(part); i++ {
		c := part[i]
		if c < 128 && (nickReservedASCII[c] || strings.IndexByte(sep, c) >= 0) {
			b.WriteByte('^')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0f])

			continue
		}

		b.WriteByte(c)
	}

	return b.String()
}

// escapeNickPart percent-style escapes ('^' plus two hex digits) the escape marker, every
// character of the separator, every character sanitizeNick would later turn into '-' and the
// rfc1459 case-mapped characters (all ASCII, so always two digits). Otherwise distinct users could share a nick, e.g.
// alice+bob and alice-bob. '^' isn't a legal localpart character, and unlike '~' it
// doesn't mark an ident in resolveUserID. Used for both the localpart and homeserver.
func escapeNickPart(part, sep string) string {
	if isASCIISep(sep) {
		return escapeNickPartASCII(part, sep)
	}

	const reserved = "^!+%@&#$:'\"?*, []\\{}|~"

	if !strings.ContainsAny(part, reserved+sep) {
		return part
	}

	var b strings.Builder

	b.Grow(len(part) + 6)

	for _, r := range part {
		if (r < 128 && nickReservedASCII[r]) || strings.ContainsRune(sep, r) {
			fmt.Fprintf(&b, "^%02x", r)

			continue
		}

		b.WriteRune(r)
	}

	return b.String()
}

// NickAllowsColon reports whether nicks may contain ':', so sanitizeNick must keep it.
func (m *Matrix) NickAllowsColon() bool {
	return strings.Contains(m.nickSep, ":")
}

// userIdent returns the IRC ident of a Matrix user, which is also the key of a ghost.
// It always includes the homeserver, as '/' is legal in a localpart and would otherwise
// collide with a remote user.
func userIdent(localpart, homeserver string, userID id.UserID) string {
	return capLen("~"+localpart+"/"+homeserver, userID, maxIdentLen)
}

// userNick returns the IRC nick of a Matrix user, dropping the homeserver part for
// users on the same homeserver as us. The separator is escaped in the localpart.
func (m *Matrix) userNick(localpart, homeserver string, userID id.UserID, myHomeserver string) string {
	safeLocalpart := escapeNickPart(localpart, m.nickSep)
	if homeserver == myHomeserver {
		return capLen(safeLocalpart, userID, maxNickLen)
	}

	prefix, suffix := nickAffixes(m.nickSep)

	return capLen(safeLocalpart+prefix+escapeNickPart(homeserver, m.nickSep)+suffix, userID, maxNickLen)
}

func (m *Matrix) createUser(userID id.UserID) *bridge.UserInfo {
	if userID == "" {
		return nil
	}

	displayName := m.mc.DisplayName(userID)
	isBot := m.mc.IsBot(userID)

	if cached, ok := m.userInfoCache.Get(userID); ok &&
		cached.displayName == displayName &&
		cached.isBot == isBot {
		return cached.toUserInfo(userID)
	}

	localpart, homeserver, err := userID.Parse()
	if err != nil {
		return nil
	}

	realName := displayName
	if realName == "" {
		realName = localpart + "@" + homeserver
	}

	_, myHomeserver, _ := m.mc.UserID().Parse()
	nick := m.userNick(localpart, homeserver, userID, myHomeserver)
	ident := userIdent(localpart, homeserver, userID)

	entry := cachedUser{
		nick:        nick,
		user:        ident,
		ident:       capLen(localpart, userID, maxIdentLen),
		realName:    realName,
		host:        hostWithoutPort(homeserver),
		displayName: displayName,
		me:          userID == m.mc.UserID(),
		isBot:       isBot,
	}

	m.userInfoCache.Add(userID, entry)
	m.cacheNick(nick, userID)

	return entry.toUserInfo(userID)
}

// directoryURL expands the {nick} and {username} placeholders of matrix.DirectoryURL
// for users on DefaultProvider (or myHomeserver when DefaultProvider is unset),
// escaping them for the path and query part respectively.
func (m *Matrix) directoryURL(homeserver, myHomeserver, nick, username string) string {
	targetHomeserver := cmp.Or(m.defaultProvider, myHomeserver)
	if targetHomeserver == "" || homeserver != targetHomeserver {
		return ""
	}

	tmpl := m.cfg.Matrix().Bridge.DirectoryURL
	if tmpl == "" {
		return ""
	}

	return utils.ExpandDirectoryURL(tmpl, nick, username)
}

// roomMentionRegexp matches the Matrix @room mention along with Mattermost's @channel, @all and @here.
var roomMentionRegexp = regexp.MustCompile(`@(?:room|channel|all|here)(?:\W|$)`)

// messageType returns "notice" for messages mentioning the whole room, so they don't highlight.
// CTCP ACTION messages stay PRIVMSG because NOTICE with \x01 is a CTCP reply per RFC.
func (m *Matrix) messageType(text string) string {
	if strings.HasPrefix(text, "\x01ACTION ") && strings.HasSuffix(text, "\x01") {
		return ""
	}

	if !m.cfg.Matrix().DisableDefaultMentions && roomMentionRegexp.MatchString(text) {
		return "notice"
	}

	return ""
}

func matrixMXIDFromIdent(user string) string {
	raw, ok := strings.CutPrefix(user, "~")
	if !ok {
		return ""
	}

	idx := strings.LastIndexByte(raw, '/')
	if idx <= 0 || idx+1 >= len(raw) {
		return ""
	}

	return "@" + raw[:idx] + ":" + raw[idx+1:]
}

func (m *Matrix) isLogExcludedUser(ids ...string) bool {
	if m == nil || m.cfg == nil {
		return false
	}

	return m.cfg.Current().Matrix.Bridge.IsLogExcludedUser(ids...)
}

func (m *Matrix) isLogExcludedUserInfo(info *bridge.UserInfo) bool {
	if m == nil || m.cfg == nil || info == nil {
		return false
	}

	brCfg := &m.cfg.Current().Matrix.Bridge
	if !brCfg.HasLogExcludeUsers() {
		return false
	}

	userHost := ""
	if info.Ident != "" && info.Host != "" {
		userHost = info.Ident + "@" + info.Host
	}

	return brCfg.IsLogExcludedUser(info.Nick, info.Username, info.User, matrixMXIDFromIdent(info.User), userHost)
}

func (m *Matrix) shouldSuppressRoomDebug(sender id.UserID, info *bridge.UserInfo, direct bool, roomID id.RoomID) bool {
	if !logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		return true
	}

	return m.isLogExcludedRoomEvent(sender, info, direct, roomID)
}

func (m *Matrix) isLogExcludedRoomEvent(sender id.UserID, info *bridge.UserInfo, direct bool, roomID id.RoomID) bool {
	return m.isLogExcludedUser(sender.String()) || m.isLogExcludedUserInfo(info) || (!direct && m.isLogExcludedRoom(roomID))
}

func (m *Matrix) IsLogExcludedChannelID(channelID string) bool {
	return m.isLogExcludedRoom(id.RoomID(channelID))
}

func (m *Matrix) roomNamesForLogExclude(brCfg *config.BridgeConfig, roomID id.RoomID) ([]string, bool) {
	m.roomNamesMu.Lock()
	rn, ok := m.roomNames[roomID]
	m.roomNamesMu.Unlock()

	if ok {
		if brCfg.IsLogExcludedChannel(rn.name, rn.base) {
			return nil, true
		}

		var names []string
		if rn.name != "" {
			names = append(names, rn.name)
		}

		if rn.base != "" && rn.base != rn.name {
			names = append(names, rn.base)
		}

		return names, false
	}

	if m.mc == nil {
		return nil, false
	}

	name, found := m.mc.GetCachedRoomName(roomID)
	if !found {
		return nil, false
	}

	if brCfg.IsLogExcludedChannel(name) {
		return nil, true
	}

	if trimmed := strings.TrimPrefix(name, "#"); trimmed != "" {
		return []string{trimmed}, false
	}

	return nil, false
}

func (m *Matrix) isLogExcludedRoom(roomID id.RoomID) bool {
	if m == nil || m.cfg == nil || roomID == "" {
		return false
	}

	brCfg := &m.cfg.Current().Matrix.Bridge
	if !brCfg.HasLogExcludeChannels() {
		return false
	}

	if m.mc != nil && m.isOneToOneDM(roomID) {
		return false
	}

	if brCfg.IsLogExcludedChannel(roomID.String()) {
		return true
	}

	spaceRoomNames, matched := m.roomNamesForLogExclude(brCfg, roomID)
	if matched {
		return true
	}

	return m.isLogExcludedRoomSpaces(brCfg, roomID, spaceRoomNames...)
}

func (m *Matrix) isLogExcludedRoomSpaces(brCfg *config.BridgeConfig, roomID id.RoomID, roomNames ...string) bool {
	if m.mc == nil || len(roomNames) == 0 {
		return false
	}

	roomTeams := m.mc.RoomTeams(roomID)
	if len(roomTeams) == 0 {
		return false
	}

	teams := m.mc.Teams()
	for _, teamID := range roomTeams {
		for _, team := range teams {
			if team.ID != teamID || team.Name == "" {
				continue
			}

			for _, roomName := range roomNames {
				if roomName != "" && brCfg.IsLogExcludedChannel(team.Name+"/"+roomName) {
					return true
				}
			}
		}
	}

	return false
}

//nolint:unparam
func (m *Matrix) addParentMsg(ctx context.Context, roomID id.RoomID, parentID id.EventID, msg string, newLen int, uncounted string, logExcluded bool) (string, error) {
	// Search and use cached reply if it exists.
	replyMessage, ok := m.msgParentCache.Get(parentID)
	if ok {
		if !logExcluded && logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
			logger.Debugf("Found saved reply for parent post %s, using:%s", parentID, m.redactVal(replyMessage))
		}

		return strings.TrimRight(msg, "\n") + replyMessage, nil
	}

	// None found, so we'll need to create one and save it for future uses.
	replyMessage, err := m.createParentReply(ctx, roomID, parentID, newLen, uncounted)
	if err != nil {
		return msg, err
	}

	if !logExcluded && logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		logger.Debugf("Created reply for parent post %s:%s", parentID.String(), m.redactVal(replyMessage))
	}

	m.msgParentCache.Add(parentID, replyMessage)

	return strings.TrimRight(msg, "\n") + replyMessage, nil
}

func withEventLookupTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}

	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}

	return context.WithTimeout(ctx, eventLookupTimeout)
}

func (m *Matrix) createParentReply(ctx context.Context, roomID id.RoomID, parentID id.EventID, newLen int, uncounted string) (string, error) {
	lookupCtx, cancel := withEventLookupTimeout(ctx)
	defer cancel()

	resp, body, err := m.fetchEventWithBody(lookupCtx, roomID, parentID)
	if err != nil {
		return "", err
	}

	if body == "" && (resp == nil || resp.Unsigned.RedactedBecause == nil) && m.msgTextCache != nil {
		body, _ = m.msgTextCache.Get(parentID)
	}

	nick := resp.Sender.String()
	if parentUser := m.GetUser(lookupCtx, resp.Sender.String()); parentUser != nil {
		nick = parentUser.Nick
	}

	summary := m.formatSummary(body, newLen, uncounted)
	if mxCfg := m.cfg.Matrix(); mxCfg.DisableDefaultMentions {
		summary = utils.SanitizeDefaultMentions(summary, mxCfg.Formatter.Unicode)
	}

	return " (re @" + nick + ": " + summary + ")", nil
}

func (m *Matrix) GetTeamName(ctx context.Context, teamID string) string {
	for _, team := range m.mc.Teams() {
		if team.ID.String() == teamID {
			return team.Name
		}
	}

	return ""
}

// GetLastViewedAt returns the time of the event our read marker points to, 0 if unknown.
func (m *Matrix) GetLastViewedAt(ctx context.Context, channelID string) int64 {
	return m.mc.LastViewedAt(ctx, id.RoomID(channelID))
}

func (m *Matrix) GetPostsSince(ctx context.Context, channelID string, since int64) []*bridge.Event {
	return m.historySince(ctx, channelID, since, "scrollback")
}

func (m *Matrix) historySince(ctx context.Context, channelID string, since int64, eventType string) []*bridge.Event {
	msgs, err := m.mc.GetMessagesSince(ctx, id.RoomID(channelID), since)
	if err != nil {
		logger.Errorf("matrix: fetching messages of %s: %s", m.roomLabel(id.RoomID(channelID)), m.redactErr(err))

		// nil, unlike an empty result, tells replay that the fetch failed.
		return nil
	}

	return m.msgsToEvents(msgs, eventType)
}

func (m *Matrix) GetPosts(ctx context.Context, channelID string, limit int) []*bridge.Event {
	// A negative capacity panics and zero fetches nothing, so default like Mattermost.
	if limit <= 0 {
		limit = defaultScrollbackLimit
	}

	// The limit sizes an allocation, so a huge one from a client would panic.
	limit = min(limit, maxScrollbackLimit)

	msgs, err := m.mc.GetMessages(ctx, id.RoomID(channelID), limit)
	if err != nil {
		logger.Errorf("matrix: fetching messages of %s: %s", m.roomLabel(id.RoomID(channelID)), m.redactErr(err))

		return []*bridge.Event{}
	}

	return m.msgsToEvents(msgs, "scrollback")
}

func (m *Matrix) GetPostChannelID(ctx context.Context, postID string) string {
	roomID, ok := m.roomOf(ctx, postID)
	if !ok {
		return ""
	}

	return roomID.String()
}

func (m *Matrix) GetPostSizeLimit() int {
	// Matrix limits event PDUs to 65,536 bytes (64 KiB). Accounting for worst-case
	// JSON escaping (\u003c) and Megolm base64 ciphertext expansion (~8x), a conservative
	// 4,000 raw byte cap guarantees encrypted room posts stay well within homeserver limits.
	return 4000
}

func (m *Matrix) isForeignEvent(roomID id.RoomID, evID id.EventID) bool {
	if evID == "" {
		return false
	}

	if m.msgRoomCache != nil {
		if cachedRoom, ok := m.msgRoomCache.Get(evID); ok && cachedRoom != "" {
			return cachedRoom != roomID
		}
	}

	if m.mc != nil {
		if ev := m.mc.GetCachedEvent(evID); ev != nil && ev.RoomID != "" {
			return ev.RoomID != roomID
		}
	}

	return false
}

func foreignEventError(roomID id.RoomID, evID id.EventID) error {
	if roomID == "" {
		return fmt.Errorf("post %s belongs to another room", evID)
	}

	return fmt.Errorf("post %s does not belong to room %s", evID, roomID)
}

func (m *Matrix) validateQuoteTarget(roomID id.RoomID, quotedID id.EventID, threadID string, threaded bool) error {
	if m.isForeignEvent(roomID, quotedID) {
		return foreignEventError(roomID, quotedID)
	}

	if threaded && threadID != "" {
		targetID := ensureEventID(threadID)
		if m.isForeignEvent(roomID, targetID) {
			return foreignEventError(roomID, targetID)
		}
	}

	return nil
}

func (m *Matrix) resolvePostRoomID(ctx context.Context, channelID string) id.RoomID {
	if roomID := m.resolveRoomID(channelID); roomID != "" {
		return roomID
	}

	if strings.HasPrefix(channelID, "#") {
		return id.RoomID(m.GetChannelID(ctx, channelID, ""))
	}

	return ""
}

func (m *Matrix) GetPost(ctx context.Context, channelID, postID string) (*bridge.QuotedPost, error) {
	evID := ensureEventID(postID)

	var roomID id.RoomID
	if channelID != "" {
		roomID = m.resolvePostRoomID(ctx, channelID)
		if roomID == "" {
			return nil, fmt.Errorf("unknown channel %s", channelID)
		}

		if m.isForeignEvent(roomID, evID) {
			return nil, fmt.Errorf("post %s does not belong to channel %s", postID, channelID)
		}
	} else {
		var ok bool

		roomID, ok = m.roomOf(ctx, evID.String())
		if !ok {
			return nil, errors.New("unknown post " + postID)
		}
	}

	resp, body, err := m.fetchEventWithBody(ctx, roomID, evID)
	if err != nil {
		return nil, err
	}

	if resp != nil && resp.RoomID != "" && resp.RoomID != roomID {
		return nil, fmt.Errorf("post %s does not belong to channel %s", postID, channelID)
	}

	if body == "" && (resp == nil || resp.Unsigned.RedactedBecause == nil) && m.msgTextCache != nil {
		body, _ = m.msgTextCache.Get(evID)
	}

	var parentID string
	if rootID := m.resolveThreadRoot(ctx, roomID, evID); rootID != "" && rootID != evID {
		parentID = rootID.String()
	}

	return &bridge.QuotedPost{
		ID:       evID.String(),
		ParentID: parentID,
		Text:     body,
		Author:   m.GetUser(ctx, resp.Sender.String()),
	}, nil
}

func (m *Matrix) GetPostThread(ctx context.Context, postID string) []*bridge.Event {
	evID := ensureEventID(postID)

	roomID, ok := m.roomOf(ctx, evID.String())
	if !ok {
		return []*bridge.Event{}
	}

	rootID := m.resolveThreadRoot(ctx, roomID, evID)
	if rootID != "" {
		evID = rootID
	}

	msgs, err := m.mc.GetThread(ctx, roomID, evID)
	if err != nil {
		logger.Errorf("matrix: fetching thread %s: %s", postID, m.redactErr(err))

		return []*bridge.Event{}
	}

	return m.msgsToEvents(msgs, "details")
}

// PostURL returns a matrix.to permalink for DETAILS and PERMALINK output.
func (m *Matrix) PostURL(ctx context.Context, postID string, events []*bridge.Event) string {
	postID = m.NormalizePostID(postID)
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
		if r, ok := m.roomOf(ctx, postID); ok {
			roomID = r.String()
		}
	}

	if roomID == "" {
		return ""
	}

	return "https://matrix.to/#/" + url.PathEscape(roomID) + "/" + url.PathEscape(postID)
}

func (m *Matrix) GetReplayEvents(ctx context.Context, channelID string, since int64) []*bridge.Event {
	return m.historySince(ctx, channelID, since, "replay")
}

// GetSyncReplayEvents returns history for startup or reconnect channel sync.
// On reconnect, Matrix /sync already delivers missed events unless a room's
// timeline was truncated, so only truncated rooms fetch older history (from
// their prev_batch token), and events already queued via /sync are skipped.
func (m *Matrix) GetSyncReplayEvents(ctx context.Context, channelID string, since int64, reconnect bool) []*bridge.Event {
	roomID := id.RoomID(channelID)

	if !reconnect {
		if m.mc.InitialSyncHasNoMessagesSince(roomID, since) {
			return []*bridge.Event{}
		}

		msgs, err := m.mc.GetMessagesSince(ctx, roomID, since)
		if err != nil {
			logger.Errorf("matrix: fetching messages of %s: %s", m.roomLabel(roomID), m.redactErr(err))

			return nil
		}

		return m.msgsToEvents(m.filterSyncedMessages(msgs), "replay")
	}

	m.reconnectMu.Lock()
	prevBatch, limited := m.pendingLimited[roomID]

	if limited {
		delete(m.pendingLimited, roomID)
	}

	m.reconnectMu.Unlock()

	if !limited {
		return []*bridge.Event{}
	}

	msgs, err := m.mc.GetMessagesSinceFrom(ctx, roomID, since, prevBatch)
	if err != nil {
		logger.Errorf("matrix: fetching messages of %s: %s", m.roomLabel(roomID), m.redactErr(err))

		m.reconnectMu.Lock()

		if m.pendingLimited == nil {
			m.pendingLimited = make(map[id.RoomID]string)
		}

		if _, exists := m.pendingLimited[roomID]; !exists {
			m.pendingLimited[roomID] = prevBatch
		}

		m.reconnectMu.Unlock()

		return nil
	}

	return m.msgsToEvents(m.filterSyncedMessages(msgs), "replay")
}

func (m *Matrix) filterSyncedMessages(msgs []*matrixclient.Message) []*matrixclient.Message {
	if m.syncedMsgIDs == nil || len(msgs) == 0 {
		return msgs
	}

	filtered := msgs[:0]
	for _, msg := range msgs {
		if msg != nil && msg.EventID != "" && m.syncedMsgIDs.Contains(msg.EventID) {
			continue
		}

		filtered = append(filtered, msg)
	}

	return filtered
}

func (m *Matrix) SearchPosts(ctx context.Context, search string) []*bridge.Event {
	msgs, err := m.mc.SearchMessages(ctx, search)
	if err != nil {
		logger.Errorf("matrix: searching messages: %s", m.redactErr(err))

		return []*bridge.Event{}
	}

	return m.msgsToEvents(msgs, "search")
}

func (m *Matrix) UpdateLastViewed(ctx context.Context, channelID string) {
	roomID := id.RoomID(channelID)

	// The client orders events by timeline position, unlike arrival or decryption order.
	// It advances before the handlers are called, so its latest event is only
	// acknowledged when nothing is queued for the room and it is the last one shown.
	// Read before the lock: an event delivered or queued in between only makes the
	// check below refuse, never acknowledge too much.
	evID := m.mc.LastEventID(roomID)

	m.roomProgressMu.Lock()

	if p := m.roomProgress[roomID]; p != nil && (p.pending > 0 || (p.delivered != "" && p.delivered != evID)) {
		p.readWish = true
		evID = ""
	}

	m.roomProgressMu.Unlock()

	if evID == "" {
		return
	}

	m.sendLogErr("marking "+channelID+" as read", m.mc.UpdateLastViewed(ctx, roomID, evID))
}

// ReplayHidesHistory reports whether replay can't show the history of a room: encrypted
// events aren't fetched, so marking the room read afterwards would acknowledge unseen messages.
func (m *Matrix) ReplayHidesHistory(channelID string) bool {
	return m.mc.IsEncrypted(id.RoomID(channelID))
}

func (m *Matrix) UpdateLastViewedUser(ctx context.Context, userID string) error {
	roomID := m.dmRoom(userID)
	if roomID == "" {
		return nil
	}

	m.UpdateLastViewed(ctx, roomID.String())

	return nil
}

// GetFilesInfo takes mxc:// URIs as file IDs.
func (m *Matrix) GetFilesInfo(ctx context.Context, fileIDs []string) []*bridge.File {
	files := make([]*bridge.File, 0, len(fileIDs))

	for _, fileID := range fileIDs {
		link := m.mc.PublicLink(id.ContentURIString(fileID))
		if link != "" {
			files = append(files, &bridge.File{Name: fileID, URL: link})
		}
	}

	return files
}

func (m *Matrix) SearchUsers(ctx context.Context, query string) ([]*bridge.UserInfo, error) {
	found, err := m.mc.SearchUsers(ctx, query, searchUsersLimit)
	if err != nil {
		return nil, err
	}

	users := make([]*bridge.UserInfo, 0, len(found))

	for _, u := range found {
		if info := m.createUser(u.ID); info != nil {
			users = append(users, info)
		}
	}

	return users, nil
}

func (m *Matrix) cachedChannelIDByName(name string, isChannel bool) string {
	if m.mc == nil {
		return ""
	}

	if strings.HasPrefix(name, "!") {
		roomID := id.RoomID(name)
		if _, ok := m.mc.Room(roomID); ok && (!isChannel || !m.isOneToOneDM(roomID)) {
			return name
		}

		return ""
	}

	m.roomNamesMu.Lock()
	cachedID, hasID := m.roomIDByName[strings.ToLower(name)]
	rn, hasRN := m.roomNames[cachedID]
	m.roomNamesMu.Unlock()

	if !hasID || !hasRN || rn.name != name {
		return ""
	}

	room, ok := m.mc.Room(cachedID)
	if !ok || rn.base != strings.TrimPrefix(room.Name, "#") || (room.IsDirect && len(m.mc.DirectUsers(cachedID)) == 1) {
		return ""
	}

	return cachedID.String()
}

func (m *Matrix) findSpaceChannelID(name, teamID string, isChannel bool) string {
	rooms, _ := m.roomsWithNames()

	for _, room := range rooms {
		if isChannel && m.isOneToOneDM(room.ID) {
			continue
		}

		if strings.TrimPrefix(room.Name, "#") == name && m.inTeam(room.ID.String(), teamID) {
			return room.ID.String()
		}
	}

	return ""
}

func (m *Matrix) findChannelIDInList(name, teamID string, isChannel bool) string {
	for _, channel := range m.GetChannels() {
		if isChannel && channel.DM {
			continue
		}

		if channel.ID != name && channel.Name != name {
			continue
		}

		if teamID == "" || channel.ID == name || m.inTeam(channel.ID, teamID) {
			return channel.ID
		}
	}

	return ""
}

func (m *Matrix) GetChannelID(ctx context.Context, name, teamID string) string {
	isChannel := strings.HasPrefix(name, "#")
	name = strings.TrimPrefix(name, "#")

	if teamID == "" || strings.HasPrefix(name, "!") {
		if cachedID := m.cachedChannelIDByName(name, isChannel); cachedID != "" {
			return cachedID
		}
	}

	if channelID := m.findChannelIDInList(name, teamID, isChannel); channelID != "" {
		return channelID
	}

	// A room of the space named by its own name, even if its channel name got a suffix.
	if teamID != "" {
		if roomID := m.findSpaceChannelID(name, teamID, isChannel); roomID != "" {
			return roomID
		}
	}

	// A user resolves to the direct room with them unless '#' explicitly forced channel lookup.
	if !isChannel {
		if roomID := m.dmRoom(name); roomID != "" {
			return roomID.String()
		}
	}

	return ""
}

func (m *Matrix) inTeam(channelID, teamID string) bool {
	return slices.Contains(m.mc.RoomTeams(id.RoomID(channelID)), id.RoomID(teamID))
}

func (m *Matrix) CreateChannel(ctx context.Context, channelName string, channelType string) (*bridge.ChannelInfo, error) {
	roomID, err := m.mc.CreateRoom(ctx, strings.TrimPrefix(channelName, "#"), "", channelType == "O")
	if err != nil {
		return nil, err
	}

	return &bridge.ChannelInfo{Name: channelName, ID: roomID.String(), Private: channelType != "O"}, nil
}

func (m *Matrix) GetDMChannelID(ctx context.Context, userID string) string {
	return m.dmRoom(userID).String()
}

// GetDMChannelName returns the room ID, which GetChannelID resolves again.
func (m *Matrix) GetDMChannelName(userID1 string, userID2 string) string {
	return m.dmRoom(userID2).String()
}

func (m *Matrix) GetDMUser(ctx context.Context, channelName string) *bridge.UserInfo {
	users := m.mc.DirectUsers(id.RoomID(channelName))
	if len(users) != 1 {
		return nil
	}

	return m.createUser(users[0])
}

func (m *Matrix) GetDMUserIDs(channelName string) (string, string, bool) {
	other := m.dmPeer(id.RoomID(channelName))
	if other == nil {
		return "", "", false
	}

	return m.GetMe().User, other.User, true
}

func (m *Matrix) GetDMOtherUserID(channelName, myUserID string) (string, bool) {
	other := m.dmPeer(id.RoomID(channelName))
	if other == nil {
		return "", false
	}

	return other.User, true
}

func (m *Matrix) IsDMChannelName(channelName string) bool {
	return m.isOneToOneDM(id.RoomID(channelName))
}

// EncryptionEnabled reports whether this session can use encrypted rooms.
func (m *Matrix) EncryptionEnabled() bool {
	return m.e2ee.Load()
}

// DeviceInfo returns the device ID and Ed25519 fingerprint to verify this
// session manually from another client.
func (m *Matrix) DeviceInfo() (string, string) {
	return m.mc.DeviceID().String(), m.mc.Fingerprint()
}

// WaitReady blocks until the initial sync was processed, so the crypto store is
// up to date. It reports false when ctx or the bridge ends first.
func (m *Matrix) WaitReady(ctx context.Context) bool {
	select {
	case <-m.readyCh:
		return true
	case <-ctx.Done():
	case <-m.ctx.Done():
	}

	return false
}

// deviceVerifyTimeout bounds the verification state lookup at login.
const deviceVerifyTimeout = 10 * time.Second

// DeviceVerified reports whether this session is verified or cross-signed. A
// non-nil error means the state could not be determined.
func (m *Matrix) DeviceVerified() (bool, error) {
	// Optional lookup: a stalled homeserver must not hold the login guard for the HTTP client timeout.
	ctx, cancel := context.WithTimeout(m.ctx, deviceVerifyTimeout)
	defer cancel()

	return m.mc.DeviceVerified(ctx)
}

func (m *Matrix) Connected() bool {
	return m.connected.Load() && !m.authExpired.Load() && !m.loggedOut.Load() && (m.mc == nil || m.mc.Connected())
}

func (m *Matrix) reactionKey(emoji string) string {
	emoji = strings.Trim(emoji, ":")

	if unicode, ok := utils.EmojiFromAlias(emoji, m.cfg.Matrix().Formatter.CustomEmoji); ok {
		return unicode
	}

	return emoji
}

func (m *Matrix) AddReaction(ctx context.Context, msgID, emoji string) error {
	evID := ensureEventID(msgID)

	roomID, ok := m.roomOf(ctx, evID.String())
	if !ok {
		return errors.New("unknown message " + msgID)
	}

	key := m.reactionKey(emoji)

	reactionID, err := m.mc.React(ctx, roomID, evID, key)
	if err != nil {
		return err
	}

	m.reactionCache.Add(evID.String()+"\x00"+key, reactionID)
	m.reactionMetaCache.Add(reactionID, reactionMeta{
		parentID: evID,
		key:      key,
	})

	return nil
}

func (m *Matrix) RemoveReaction(ctx context.Context, msgID, emoji string) error {
	evID := ensureEventID(msgID)

	roomID, ok := m.roomOf(ctx, evID.String())
	if !ok {
		return errors.New("unknown message " + msgID)
	}

	cacheKey := evID.String() + "\x00" + m.reactionKey(emoji)

	reactionID, ok := m.reactionCache.Get(cacheKey)
	if !ok {
		return errors.New("reaction was not added by this session")
	}

	err := m.mc.DeleteReaction(ctx, roomID, reactionID)
	if err != nil {
		return err
	}

	m.reactionCache.Remove(cacheKey)

	return nil
}

func (m *Matrix) GetLastSentMsgs() []string {
	keys := m.msgLastSentCache.Keys()
	data := make([]string, 0, len(keys))

	for _, k := range keys {
		if v, ok := m.msgLastSentCache.Get(k); ok {
			data = append(data, fmt.Sprintf("[@@%s] %s", k, v))
		}
	}

	return data
}

func (m *Matrix) Config() any {
	return &m.cfg.Current().Matrix
}

func (m *Matrix) BridgeConfig() *config.BridgeConfig {
	return &m.cfg.Current().Matrix.Bridge
}

func (m *Matrix) SharedConfig() *config.SharedConfig {
	return &m.cfg.Current().Matrix.SharedConfig
}

func (m *Matrix) FormatterConfig() *config.FormatterConfig {
	return &m.cfg.Current().Matrix.Formatter
}

func (m *Matrix) Ping(ctx context.Context, _ ...string) error {
	if m.mc == nil {
		return errors.New("client not initialized")
	}

	return m.mc.Ping(ctx)
}

const (
	matrixEventIDBodyLen = 43
	matrixMinPrefixLen   = 4
)

func ensureEventID(raw string) id.EventID {
	if raw == "" || strings.HasPrefix(raw, "$") {
		return id.EventID(raw)
	}

	return id.EventID("$" + raw)
}

func isMatrixEventIDBody(s string) bool {
	if s == "" {
		return false
	}

	for i := range len(s) {
		b := s[i]
		if (b < '0' || b > '9') && (b < 'A' || b > 'Z') && (b < 'a' || b > 'z') &&
			b != '-' && b != '_' && b != '.' && b != '+' && b != '/' {
			return false
		}
	}

	return true
}

func isMatrixV1EventIDBody(s string) bool {
	local, server, ok := strings.Cut(s, ":")
	if !ok || strings.ContainsRune(local, '/') || !isMatrixEventIDBody(local) {
		return false
	}

	parsed := id.ParseServerName(server)
	if parsed == nil {
		return false
	}

	if parsed.Type == id.ServerNameDNS &&
		!strings.ContainsRune(parsed.Host, '.') &&
		parsed.Port == 0 &&
		!strings.EqualFold(parsed.Host, "localhost") {
		return false
	}

	return true
}

func stripEllipsisSuffix(s string) string {
	if trimmed, ok := strings.CutSuffix(s, "…"); ok {
		return trimmed
	}

	return strings.TrimSuffix(s, "...")
}

func parseMatrixToURL(raw string) (id.RoomID, id.EventID, bool) {
	lower := strings.ToLower(raw)
	if !strings.HasPrefix(lower, "https://matrix.to/#/") && !strings.HasPrefix(lower, "http://matrix.to/#/") {
		return "", "", false
	}

	_, frag, ok := strings.Cut(raw, "#/")
	if !ok {
		return "", "", false
	}

	if qIdx := strings.IndexByte(frag, '?'); qIdx >= 0 {
		frag = frag[:qIdx]
	}

	parts := strings.Split(strings.Trim(frag, "/"), "/")
	if len(parts) < 2 {
		return "", "", false
	}

	roomPart, err := url.PathUnescape(parts[0])
	if err != nil {
		return "", "", false
	}

	evPart, err := url.PathUnescape(parts[1])
	if err != nil || !strings.HasPrefix(evPart, "$") || len(evPart) <= 1 {
		return "", "", false
	}

	var roomID id.RoomID
	if strings.HasPrefix(roomPart, "!") {
		roomID = id.RoomID(roomPart)
	}

	return roomID, id.EventID(evPart), true
}

func (m *Matrix) resolveCachedEventIDPrefix(roomID id.RoomID, prefix string) string {
	if m.msgRoomCache == nil || len(prefix) <= 1 {
		return ""
	}

	match := ""

	for _, evID := range m.msgRoomCache.Keys() {
		if !strings.HasPrefix(string(evID), prefix) {
			continue
		}

		if roomID != "" {
			if r, ok := m.msgRoomCache.Peek(evID); !ok || r != roomID {
				continue
			}
		}

		if match != "" {
			return ""
		}

		match = string(evID)
	}

	return match
}

func (m *Matrix) resolveRoomID(channelID string) id.RoomID {
	if channelID == "" {
		return ""
	}

	if strings.HasPrefix(channelID, "!") {
		return id.RoomID(channelID)
	}

	if m.mc != nil {
		return m.dmRoom(channelID)
	}

	return ""
}

func (m *Matrix) resolvePrefixedEventID(roomID id.RoomID, trimmed string) string {
	if len(trimmed) <= 1 {
		return ""
	}

	if strings.ContainsRune(trimmed, ':') {
		return trimmed
	}

	if len(trimmed) == matrixEventIDBodyLen+1 && isMatrixEventIDBody(trimmed[1:]) {
		return trimmed
	}

	if m.msgRoomCache == nil {
		return ""
	}

	if _, ok := m.msgRoomCache.Peek(id.EventID(trimmed)); ok {
		return trimmed
	}

	if len(trimmed) <= matrixEventIDBodyLen && isMatrixEventIDBody(trimmed[1:]) {
		return m.resolveCachedEventIDPrefix(roomID, trimmed)
	}

	return ""
}

// ResolvePostID implements bridge.PostIDResolver, normalizing a Matrix event
// reference (with or without leading '$', bare 43-char event ID, cached prefix,
// or matrix.to URL), optionally scoped to channelID, restoring the leading '$'.
func (m *Matrix) ResolvePostID(channelID, rawID string) string {
	trimmed := strings.TrimSpace(rawID)
	if trimmed == "" {
		return ""
	}

	if roomID, evID, ok := parseMatrixToURL(trimmed); ok {
		if m.msgRoomCache != nil && roomID != "" {
			m.msgRoomCache.Add(evID, roomID)
		}

		return evID.String()
	}

	trimmed = stripEllipsisSuffix(trimmed)
	roomID := m.resolveRoomID(channelID)

	if strings.HasPrefix(trimmed, "$") {
		return m.resolvePrefixedEventID(roomID, trimmed)
	}

	if m.msgRoomCache != nil {
		if _, ok := m.msgRoomCache.Peek(id.EventID("$" + trimmed)); ok {
			return "$" + trimmed
		}
	}

	if isMatrixV1EventIDBody(trimmed) {
		return "$" + trimmed
	}

	if !isMatrixEventIDBody(trimmed) {
		return ""
	}

	if len(trimmed) == matrixEventIDBodyLen {
		return "$" + trimmed
	}

	if len(trimmed) >= matrixMinPrefixLen && len(trimmed) < matrixEventIDBodyLen {
		return m.resolveCachedEventIDPrefix(roomID, "$"+trimmed)
	}

	return ""
}

func (m *Matrix) NormalizePostID(msgID string) string {
	return m.ResolvePostID("", msgID)
}

func (m *Matrix) SendTyping(ctx context.Context, channelName string) {
	rc := m.cfg.Current()
	// Matrix typing is room-scoped; sending it for a thread reply would show
	// phantom typing in the main room timeline.
	if !rc.EnableTyping || rc.DisableSendTyping || strings.HasPrefix(channelName, "&") ||
		strings.HasPrefix(channelName, "@@") {
		return
	}

	var roomID id.RoomID

	if roomID = id.RoomID(m.GetChannelID(ctx, channelName, "")); roomID == "" {
		if userID, found := m.resolveUserID(channelName); found {
			roomID = m.mc.DirectRoom(userID)
		}
	}

	if roomID == "" {
		return
	}

	m.sendLogErr("sending typing to "+roomID.String(), m.mc.SendTyping(ctx, roomID))
}

// formatSummary renders msg like the Mattermost bridge does for replies: markdown
// to IRC formatting, emoji aliases replaced, then shortened to maxLen.
func (m *Matrix) formatSummary(msg string, maxLen int, uncounted string) string {
	// Single config snapshot so a reload cannot change settings mid-format.
	fc := &m.cfg.Matrix().Formatter
	unicode := fc.Unicode

	blockquoteChar := blockquoteCharNonUnicode

	switch {
	case fc.DisableMarkdownBlockQuote || fc.DisableMarkdown:
		blockquoteChar = utils.BlockQuoteCharDefault
	case fc.MarkdownBlockQuoteChar != "":
		blockquoteChar = fc.MarkdownBlockQuoteChar
	case unicode:
		blockquoteChar = blockquoteCharUnicode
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

//nolint:funlen,gocognit,gocyclo
func (m *Matrix) resolveThreadRoot(ctx context.Context, roomID id.RoomID, eventID id.EventID) id.EventID {
	if eventID == "" {
		return ""
	}

	if rootID, ok := m.msgThreadRootCache.Get(eventID); ok && rootID != "" {
		return rootID
	}

	lookupCtx, cancel := withEventLookupTimeout(ctx)
	defer cancel()

	curr := eventID

	for range 5 {
		if curr == "" {
			return ""
		}

		if rootID, ok := m.msgThreadRootCache.Get(curr); ok && rootID != "" {
			if curr != eventID {
				m.msgThreadRootCache.Add(eventID, rootID)
			}

			return rootID
		}

		targetRoom := roomID
		if targetRoom == "" {
			if r, ok := m.roomOf(lookupCtx, curr.String()); ok {
				targetRoom = r
			}
		}

		if targetRoom == "" {
			return curr
		}

		resp, err := m.mc.Event(lookupCtx, targetRoom, curr)
		if err != nil || resp == nil {
			return curr
		}

		relatesTo, ok := resp.Content.Raw["m.relates_to"].(map[string]any)
		if !ok {
			m.msgThreadRootCache.Add(curr, curr)

			if curr != eventID {
				m.msgThreadRootCache.Add(eventID, curr)
			}

			return curr
		}

		if relType, _ := relatesTo["rel_type"].(string); relType == "m.thread" {
			if threadRoot, _ := relatesTo["event_id"].(string); threadRoot != "" {
				rootID := id.EventID(threadRoot)
				m.msgThreadRootCache.Add(curr, rootID)
				m.msgThreadRootCache.Add(eventID, rootID)

				return rootID
			}
		}

		if inReplyTo, ok := relatesTo["m.in_reply_to"].(map[string]any); ok {
			if replyRoot, _ := inReplyTo["event_id"].(string); replyRoot != "" {
				m.msgThreadRootCache.Add(curr, id.EventID(replyRoot))
				curr = id.EventID(replyRoot)

				continue
			}
		}

		m.msgThreadRootCache.Add(curr, curr)

		if curr != eventID {
			m.msgThreadRootCache.Add(eventID, curr)
		}

		return curr
	}

	return curr
}

type reactionMeta struct {
	parentID id.EventID
	key      string
}
