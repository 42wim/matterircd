package irckit

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	bolt "go.etcd.io/bbolt"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/bridge/googlechat"
	"github.com/42wim/matterircd/bridge/mastodon"
	"github.com/42wim/matterircd/bridge/matrix"
	"github.com/42wim/matterircd/bridge/mattermost"
	"github.com/42wim/matterircd/bridge/msteams"
	"github.com/42wim/matterircd/bridge/rocketchat"
	"github.com/42wim/matterircd/bridge/signal"
	"github.com/42wim/matterircd/bridge/slack"
	"github.com/42wim/matterircd/bridge/whatsapp"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	"github.com/davecgh/go-spew/spew"
	"github.com/matterbridge/googlechatclient"
	"github.com/matterbridge/msteamsclient"
	"github.com/sirupsen/logrus"
	"github.com/sorcix/irc"
)

const (
	connStateConnected int32 = iota
	connStateDisconnected
	connStateAuthExpired
)

const systemUser = "system"

// maxInviteTextLen keeps an invitation notice well below the IRC line limit.
const maxInviteTextLen = 400

// eventChanBufferSize gives bridges headroom while loginTo completes startup sync.
const eventChanBufferSize = 1000

// defaultDisconnectNoticeGrace delays transient disconnect IRC notices so brief
// socket recycles condense into a single Reconnected notice.
const defaultDisconnectNoticeGrace = 20 * time.Second

var lastViewedFlushInterval = 250 * time.Millisecond

const (
	// Shed disposable events at tiered queue-fill thresholds to protect real messages.
	shedTypingPercent = 50
	shedStatusPercent = 75

	statusOnline    = "online"
	statusActive    = "active"
	statusAvailable = "available"
	statusAway      = "away"
	statusOffline   = "offline"
)

type ctxMutex struct {
	once sync.Once
	ch   chan struct{}
}

func (m *ctxMutex) sem() chan struct{} {
	m.once.Do(func() {
		m.ch = make(chan struct{}, 1)
	})

	return m.ch
}

func (m *ctxMutex) Lock() {
	m.sem() <- struct{}{}
}

func (m *ctxMutex) TryLock() bool {
	select {
	case m.sem() <- struct{}{}:
		return true
	default:
		return false
	}
}

func (m *ctxMutex) LockContext(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}

	select {
	case m.sem() <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (m *ctxMutex) Unlock() {
	<-m.sem()
}

type UserBridge struct {
	Srv          Server
	Credentials  bridge.Credentials
	br           bridge.Bridger
	activeBridge atomic.Pointer[bridge.Bridger]
	protoStats   atomic.Pointer[protocolCounters]
	inprogress   atomic.Bool
	eventChan    chan *bridge.Event
	away         atomic.Bool
	selfStatus   atomic.Uint64
	statusMu     ctxMutex
	lastActivity atomic.Int64
	antiIdleWake chan struct{}
	quitting     atomic.Bool
	connState    atomic.Int32

	connMu                 sync.Mutex
	connectedSince         time.Time
	disconnectedAt         time.Time
	prevSessionUptime      time.Duration
	disconnectPending      bool
	disconnectRoutine      bool
	disconnectTimer        *time.Timer
	disconnectTimerGen     uint64
	graceSyncPending       bool
	reconnectEventConsumed bool
	wakeTracker            *suspendWakeTracker

	statusRetryPending atomic.Bool

	eventLoopMutex   sync.Mutex
	eventLoopStarted bool
	eventLoopStop    context.CancelFunc
	eventLoopDone    chan struct{}
	//nolint:containedctx // Tied to the lifecycle of the active bridge login session
	sessionCtx       context.Context
	sessionCancel    context.CancelFunc
	sessionWg        *sync.WaitGroup
	sessionStopping  bool
	bridgeSessionGen uint64

	lastEventTime        atomic.Int64
	lastSavedEventMu     sync.Mutex
	lastSavedGlobalEvent savedGlobalEvent
	lastViewedDBs        map[string]*bolt.DB

	lastViewedFlushMu        sync.RWMutex
	lastViewedMu             sync.Mutex
	pendingLastViewed        map[lastViewedTarget]map[string]int64
	lastViewedWakeCh         chan struct{}
	writeLastViewedBatchHook func(target lastViewedTarget, pending map[string]int64) error

	msgChanLockMutex sync.Mutex
	msgChanLocks     map[string]chan struct{}

	msgLastMutex sync.RWMutex
	// msgLast and msgPrev hold the last and the one before last message we sent
	// per channel as {msgID, threadID}. msgPrev takes over when msgLast gets deleted.
	msgLast map[string][2]string
	msgPrev map[string][2]string
	// msgLastRecv holds the last message received from another user per channel/DM
	// as {msgID, parentID}, backing the "!$" shorthand.
	msgLastRecv map[string][2]string
	// lastSent holds the most recent {msgID, threadID, targetID} we sent across all channels.
	lastSent [3]string

	dmTopicMu sync.RWMutex
	// dmTopicPushed tracks the last formatted topic pushed via 332 RPL_TOPIC per DM channelID.
	dmTopicPushed map[string]string

	requestedChannels atomic.Pointer[map[string]struct{}]

	updateCounterMutex sync.Mutex
	updateCounter      map[string]time.Time
	updatePending      map[string]bool

	pendingReplayMu sync.Mutex
	replayGen       uint64
	pendingReplay   map[string]int
	savedSinceSnap  map[string]savedSinceSnapshot
	replayGates     map[string]*replayGate
	replayReady     map[string]struct{}
	replayWakeCh    chan struct{}
	dispatchingCh   string
	dispatchDone    chan struct{}
	dispatchToken   uint64
	replayFailSeq   uint64

	filteredMsgMu    sync.Mutex
	filteredMsgSet   map[string]struct{}
	filteredMsgOrder []string
	filteredMsgHead  int

	repliedFlushMu sync.Mutex
	repliedMu      sync.Mutex
	repliedBridge  bridge.Bridger
	repliedThreads map[string][]string
	repliedDirty   bool

	shortIDFlushMu  sync.Mutex
	shortIDMu       sync.Mutex
	shortIDs        map[string]*channelShortIDs
	shortIDInFlight map[string]map[string]int64
}

type savedSinceSnapshot struct {
	since int64
	inDB  bool
}

type savedGlobalEvent struct {
	db        *bolt.DB
	bucket    string
	proto     string
	timestamp int64
}

type lastViewedTarget struct {
	db     *bolt.DB
	bucket string
	legacy string
}

func NewUserBridge(c net.Conn, srv Server, cfg *config.Config, dbs map[string]*bolt.DB) *User {
	u := NewUser(newConn(c))

	u.Srv = srv
	u.cfg = cfg
	u.lastViewedDBs = dbs

	u.msgChanLocks = make(map[string]chan struct{})
	u.msgLast = make(map[string][2]string)
	u.msgPrev = make(map[string][2]string)
	u.msgLastRecv = make(map[string][2]string)
	u.dmTopicPushed = make(map[string]string)
	u.updateCounter = make(map[string]time.Time)
	u.pendingReplay = make(map[string]int)
	u.savedSinceSnap = make(map[string]savedSinceSnapshot)
	u.replayGates = make(map[string]*replayGate)
	u.replayReady = make(map[string]struct{})
	u.replayWakeCh = make(chan struct{}, 1)
	u.lastViewedWakeCh = make(chan struct{}, 1)
	u.repliedThreads = make(map[string][]string)
	u.shortIDs = make(map[string]*channelShortIDs)
	u.eventChan = make(chan *bridge.Event, eventChanBufferSize)
	u.antiIdleWake = make(chan struct{}, 1)

	initialMap := make(map[string]struct{})
	u.requestedChannels.Store(&initialMap)

	// used for login
	u.createLoginServices()
	u.createService(serviceAlias, "System Service")
	u.createService("matterircd", "System Service")
	u.createService(systemUser, "System Service")

	return u
}

func (u *User) isSelfUserID(userID string) bool {
	if userID == "" {
		return false
	}

	if br := u.currentBridge(); br != nil {
		if me := br.GetMe(); me != nil {
			return userID == me.User
		}
	}

	uUser := u.getUser()

	return uUser != "" && userID == uUser
}

func (u *User) shouldShedEvent(eventChan <-chan *bridge.Event, event *bridge.Event) bool {
	chCap := cap(eventChan)
	if chCap <= 0 || event == nil {
		return false
	}

	chLen := len(eventChan)

	switch e := event.Data.(type) {
	case *bridge.TypingEvent:
		if chLen*100 >= chCap*shedTypingPercent {
			if logger.Logger.IsLevelEnabled(logrus.TraceLevel) && !u.isLogExcludedBridgeEvent(bridgeConfigOf(u.currentBridgeLockFree()), event) {
				logger.Tracef("shedding typing event (%d/%d queued)", chLen, chCap)
			}

			return true
		}
	case *bridge.StatusChangeEvent:
		if chLen*100 >= chCap*shedStatusPercent && !u.isSelfUserID(e.UserID) {
			if logger.Logger.IsLevelEnabled(logrus.TraceLevel) && !u.isLogExcludedBridgeEvent(bridgeConfigOf(u.currentBridgeLockFree()), event) {
				logger.Tracef("shedding status change event for %s (%d/%d queued)", redactLogID(u.redactLogLevel(), e.UserID), chLen, chCap)
			}

			return true
		}
	}

	return false
}

func (u *User) armLastViewedTimerIfPending(timer **time.Timer, cur <-chan time.Time) <-chan time.Time {
	if cur != nil || !u.hasPendingLastViewed() {
		return cur
	}

	return armTimer(timer, lastViewedFlushInterval)
}

func (u *User) handleEventChan(ctx context.Context, eventChan <-chan *bridge.Event) {
	u.handleEventChanFor(ctx, u.currentBridge(), eventChan)
}

func formatLastViewedReloadNotice(proto, openPath, next string, unopenedStartupDB bool) string {
	if unopenedStartupDB {
		return fmt.Sprintf("%s was enabled after startup with LastViewedSaveFile %q, a matterircd restart is required to open its database", proto, next)
	}

	return fmt.Sprintf("%s.LastViewedSaveFile changed from %q to %q, a matterircd restart is required for it to take effect", proto, openPath, next)
}

func replacePendingNotice(noticeCh chan string, msg string) {
	select {
	case noticeCh <- msg:
	default:
		select {
		case <-noticeCh:
		default:
		}

		select {
		case noticeCh <- msg:
		default:
		}
	}
}

func (u *User) registerLastViewedReloadNotice(br bridge.Bridger) (<-chan string, func()) {
	if u.cfg == nil || br == nil {
		return nil, func() {}
	}

	proto := br.Protocol()
	if proto == "" || proto == serviceMastodon {
		return nil, func() {}
	}

	openPath := ""
	unopenedStartupDB := false

	if db := u.getDB(proto); db != nil {
		openPath = db.Path()
	} else if _, hasKey := u.lastViewedDBs[proto]; hasKey {
		unopenedStartupDB = true
	}

	if openPath == "" && !unopenedStartupDB {
		openPath = u.cfg.Current().EffectiveLastViewedSaveFile(proto, config.DefaultLastViewedSaveFile)
	}

	noticeCh := make(chan string, 1)

	var lastWarned atomic.Value

	lastWarned.Store("")

	if unopenedStartupDB {
		if initialPath := u.cfg.Current().EffectiveLastViewedSaveFile(proto, config.DefaultLastViewedSaveFile); initialPath != "" {
			lastWarned.Store(initialPath)

			noticeCh <- formatLastViewedReloadNotice(proto, openPath, initialPath, true)
		}
	}

	unregister := u.cfg.RegisterReloadHook(func(newRC *config.RuntimeConfig) {
		next := newRC.EffectiveLastViewedSaveFile(proto, config.DefaultLastViewedSaveFile)
		if next == openPath {
			lastWarned.Store("")

			select {
			case <-noticeCh:
			default:
			}

			return
		}

		if prev, _ := lastWarned.Swap(next).(string); prev == next {
			return
		}

		replacePendingNotice(noticeCh, formatLastViewedReloadNotice(proto, openPath, next, unopenedStartupDB))
	})

	return noticeCh, unregister
}

//nolint:funlen
func (u *User) handleEventChanFor(ctx context.Context, br bridge.Bridger, eventChan <-chan *bridge.Event) {
	dbNoticeCh, unregisterDBNotice := u.registerLastViewedReloadNotice(br)
	defer unregisterDBNotice()

	// Flush to disk every 2 minutes to prevent I/O bottlenecks
	flushTicker := time.NewTicker(2 * time.Minute)
	defer flushTicker.Stop()

	var (
		lastViewedTimer *time.Timer
		lastViewedC     <-chan time.Time
	)

	defer func() {
		if lastViewedTimer != nil {
			lastViewedTimer.Stop()
		}
	}()

	lastViewedC = u.armLastViewedTimerIfPending(&lastViewedTimer, lastViewedC)

	for {
		select {
		case event, ok := <-eventChan:
			if !ok {
				u.flushBridgeStateFor(br)

				return
			}

			u.traceBridgeEvent(br, event)
			u.recordBridgeEvent(br, event)

			if u.shouldShedEvent(eventChan, event) {
				u.recordBridgeEventShed(br)

				continue
			}

			if _, isLogout := event.Data.(*bridge.LogoutEvent); isLogout {
				// Flush immediately on explicit logout
				u.flushBridgeStateFor(br)

				return
			}

			u.handleLiveEventFor(ctx, br, event)

		case notice := <-dbNoticeCh:
			u.sendServerNotice(notice, br.Protocol())

		case <-u.replayWakeCh:
			u.drainReadyReplayQueuesFor(ctx, br)

		case <-u.lastViewedWakeCh:
			lastViewedC = u.armLastViewedTimerIfPending(&lastViewedTimer, lastViewedC)

		case <-lastViewedC:
			lastViewedC = nil

			u.flushLastViewedAt()

		case <-flushTicker.C:
			// Periodically flush the timestamp to BoltDB
			u.saveGlobalLastEventTimeFor(br, u.lastEventTime.Load())
			u.flushRepliedThreadsFor(br)
			u.flushShortIDsFor(br)
			u.pruneExpiredReplayDedup()
			u.pruneUpdateCounter()

		case <-ctx.Done():
			// We're told to stop (the user disconnected or logged out), the logout event may not reach us
			u.flushBridgeStateFor(br)

			return
		}
	}
}

type dispatchStatus uint8

const (
	dispatchOK dispatchStatus = iota
	dispatchHistoryFailed
	dispatchWriteFailed
)

func mergeFailureSince(hadFailure bool, existing, candidate int64) int64 {
	if !hadFailure {
		return candidate
	}

	if existing <= 0 || candidate <= 0 {
		return 0
	}

	return min(existing, candidate)
}

func mergeDispatchOutcome(
	postDrain *replayPostDrain,
	event *bridge.Event,
	status dispatchStatus,
	dispatchFailedSince int64,
	completed, drainFailed bool,
	failedSince int64,
) (bool, bool, int64) {
	recoverySince := int64(0)
	if postDrain != nil {
		recoverySince = postDrain.recoverySince
	}

	switch status {
	case dispatchWriteFailed:
		candidate := minPositiveSince(recoverySince, eventFailureSince(event))
		return false, true, mergeFailureSince(drainFailed, failedSince, candidate)
	case dispatchHistoryFailed:
		eventSince := minPositiveSince(dispatchFailedSince, eventFailureSince(event))
		candidate := minPositiveSince(recoverySince, eventSince)

		return completed, true, mergeFailureSince(drainFailed, failedSince, candidate)
	case dispatchOK:
		return completed, drainFailed, failedSince
	default:
		return completed, drainFailed, failedSince
	}
}

func (u *User) handleLiveEvent(ctx context.Context, event *bridge.Event) {
	u.handleLiveEventFor(ctx, u.currentBridge(), event)
}

func (u *User) handleLiveEventFor(ctx context.Context, br bridge.Bridger, event *bridge.Event) {
	channelID := replayGateChannelID(event)
	if channelID == "" {
		_, _ = u.dispatchEventFor(br, event) //nolint:contextcheck
		return
	}

	batch, isHeld := u.checkReplayGate(channelID, event)
	if isHeld {
		return
	}

	defer u.endChannelDispatch(batch.dispatchToken)

	completed, drainFailed, failedSince := u.dispatchHeldBatchFor(ctx, br, batch)
	if completed && (ctx == nil || ctx.Err() == nil) {
		completed, drainFailed, failedSince = u.dispatchTriggerEvent(
			ctx, br, event, batch, completed, drainFailed, failedSince,
		)
	}

	if len(batch.held) > 0 || drainFailed {
		u.finishHeldDrain(batch.channelID, batch.gen, completed, drainFailed, failedSince, batch.postDrain) //nolint:contextcheck
	}
}

func (u *User) dispatchTriggerEvent(
	ctx context.Context,
	br bridge.Bridger,
	event *bridge.Event,
	batch replayBatch,
	completed, drainFailed bool,
	failedSince int64,
) (bool, bool, int64) {
	filtered, ok := batch.liveDedup.filterEvent(event)
	if !ok {
		u.recordBridgeEventDeduped(br)

		return completed, drainFailed, failedSince
	}

	status, dispatchFailedSince := u.dispatchEventFor(br, filtered) //nolint:contextcheck
	if status == dispatchOK && len(batch.held) > 0 {
		flushErr := u.flushOutboundContext(ctx)
		if flushErr != nil {
			status = dispatchWriteFailed
		}
	}

	return mergeDispatchOutcome(
		batch.postDrain, filtered, status, dispatchFailedSince, completed, drainFailed, failedSince,
	)
}

func minPositiveSince(a, b int64) int64 {
	if a <= 0 {
		return b
	}

	if b <= 0 {
		return a
	}

	return min(a, b)
}

func eventFailureSince(event *bridge.Event) int64 {
	if event == nil {
		return 0
	}

	var createAt int64

	switch e := event.Data.(type) {
	case *bridge.ChannelMessageEvent:
		createAt = e.CreateAt
	case *bridge.DirectMessageEvent:
		createAt = e.CreateAt
	case *bridge.FileEvent:
		createAt = e.CreateAt
	case *bridge.ChannelAddEvent:
		createAt = e.CreateAt
	case *bridge.ChannelRemoveEvent:
		createAt = e.CreateAt
	default:
		return 0
	}

	if createAt <= 1 {
		return 0
	}

	// Replay queries use exclusive lower bounds (CreateAt > since), so store T-1
	// so a manual REPLAY starting at T cannot clear protection without redelivering T.
	return createAt - 1
}

func (u *User) dispatchHeldBatch(ctx context.Context, batch replayBatch) (bool, bool, int64) {
	return u.dispatchHeldBatchFor(ctx, u.currentBridge(), batch)
}

func (u *User) dispatchHeldBatchFor(ctx context.Context, br bridge.Bridger, batch replayBatch) (bool, bool, int64) {
	var (
		drainFailed    bool
		failedSince    int64
		dispatchedAny  bool
		firstHeldSince int64
	)

	recoverySince := int64(0)
	if batch.postDrain != nil {
		recoverySince = batch.postDrain.recoverySince
	}

	for _, ev := range batch.held {
		if ctx != nil && ctx.Err() != nil {
			return false, drainFailed, failedSince
		}

		filtered, ok := batch.heldDedup.filterEvent(ev)
		if !ok {
			u.recordBridgeEventDeduped(br)

			continue
		}

		firstHeldSince = mergeFailureSince(dispatchedAny, firstHeldSince, eventFailureSince(filtered))
		dispatchedAny = true

		status, dispatchFailedSince := u.dispatchEventFor(br, filtered) //nolint:contextcheck
		switch status {
		case dispatchWriteFailed:
			candidate := minPositiveSince(recoverySince, firstHeldSince)
			return false, true, mergeFailureSince(drainFailed, failedSince, candidate)
		case dispatchHistoryFailed:
			// History fetch failed (e.g., self-join JoinReplayDuration), not IRC write:
			// latch cursor protection while continuing to deliver remaining held events.
			eventSince := minPositiveSince(dispatchFailedSince, eventFailureSince(filtered))
			candidate := minPositiveSince(recoverySince, eventSince)
			failedSince = mergeFailureSince(drainFailed, failedSince, candidate)
			drainFailed = true
		case dispatchOK:
		}
	}

	if dispatchedAny {
		flushErr := u.flushOutboundContext(ctx)
		if flushErr != nil {
			candidate := minPositiveSince(recoverySince, firstHeldSince)
			return false, true, mergeFailureSince(drainFailed, failedSince, candidate)
		}
	}

	return true, drainFailed, failedSince
}

func (u *User) drainReadyReplayQueues(ctx context.Context) {
	u.drainReadyReplayQueuesFor(ctx, u.currentBridge())
}

func (u *User) drainReadyReplayQueuesFor(ctx context.Context, br bridge.Bridger) {
	for {
		if ctx != nil && ctx.Err() != nil {
			return
		}

		batch, ok := u.popReadyReplayQueue()
		if !ok {
			return
		}

		completed, drainFailed, failedSince := u.dispatchHeldBatchFor(ctx, br, batch)
		u.finishHeldDrain(batch.channelID, batch.gen, completed, drainFailed, failedSince, batch.postDrain) //nolint:contextcheck
		u.endChannelDispatch(batch.dispatchToken)
	}
}

func (u *User) dispatchEvent(event *bridge.Event) (dispatchStatus, int64) {
	return u.dispatchEventFor(u.currentBridge(), event)
}

//nolint:funlen,gocyclo
func (u *User) dispatchEventFor(br bridge.Bridger, event *bridge.Event) (dispatchStatus, int64) {
	sessionGen := u.writeSessionGen.Load()

	switch e := event.Data.(type) {
	case *bridge.BannerChangeEvent:
		u.handleBannerChangeEvent(e)
	case *bridge.ChannelMessageEvent:
		if !u.handleChannelMessageEvent(br, sessionGen, e) {
			return dispatchWriteFailed, 0
		}
	case *bridge.DirectMessageEvent:
		if !u.handleDirectMessageEvent(br, sessionGen, e) {
			return dispatchWriteFailed, 0
		}
	case *bridge.ChannelTopicEvent:
		if !u.handleChannelTopicEvent(sessionGen, e) {
			return dispatchWriteFailed, 0
		}
	case *bridge.FileEvent:
		if !u.handleFileEvent(br, sessionGen, e) {
			return dispatchWriteFailed, 0
		}
	case *bridge.ChannelAddEvent:
		status, failedSince := u.handleChannelAddEventFor(br, sessionGen, e)
		if status != dispatchOK {
			return status, failedSince
		}
	case *bridge.ChannelRemoveEvent:
		if !u.handleChannelRemoveEventFor(br, sessionGen, e) {
			return dispatchWriteFailed, 0
		}
	case *bridge.ChannelInviteEvent:
		u.handleChannelInviteEvent(br, e)
	case *bridge.ChannelCreateEvent:
		u.handleChannelCreateEvent(br, e)
	case *bridge.ChannelDeleteEvent:
		u.handleChannelDeleteEvent(br, e)
	case *bridge.ChannelUpdateEvent:
		u.handleChannelUpdateEvent(e)
	case *bridge.UserUpdateEvent:
		u.handleUserUpdateEvent(e)
	case *bridge.UsersLoadedEvent:
		u.syncUsersChannel()
	case *bridge.ReconnectEvent:
		u.handleBridgeReconnectEvent()
	case *bridge.StatusChangeEvent:
		u.handleStatusChangeEventFor(br, e)
	case *bridge.ReactionAddEvent, *bridge.ReactionRemoveEvent:
		if !u.handleReactionEvent(br, sessionGen, e) {
			return dispatchWriteFailed, 0
		}
	case *bridge.TypingEvent:
		u.handleTyping(br, e)
	}

	return dispatchOK, 0
}

func (u *User) topicFormatOpts() (utils.ProcessMessageOpts, bool) {
	br := u.currentBridge()
	if br == nil {
		return utils.ProcessMessageOpts{}, false
	}

	fc := br.FormatterConfig()

	return utils.ProcessMessageOpts{
		DisableMarkdown: fc.DisableMarkdown,
		DisableEmoji:    fc.DisableEmoji,
		BlockquoteChar:  blockQuoteCharDefault,
		InlineCodeChar:  fc.MarkdownInlineCode,
		LinkText:        fc.MarkdownLinkText,
		LinkURL:         fc.MarkdownLinkURL,
		CustomEmoji:     fc.CustomEmoji,
		Unicode:         fc.Unicode,
	}, true
}

func (u *User) formatTopic(raw string) string {
	opts, ok := u.topicFormatOpts()
	if raw == "" || !ok {
		return ""
	}

	return utils.FormatTopic(raw, opts)
}

func (u *User) mergeTopicEdit(rawOld, newIRC string) string {
	opts, ok := u.topicFormatOpts()
	if !ok {
		return newIRC
	}

	return utils.MergeTopicEdit(rawOld, newIRC, opts)
}

func (u *User) dmPeerNick(sender, receiver *bridge.UserInfo) string {
	if sender == nil {
		return ""
	}

	if sender.Me {
		if receiver == nil || receiver.Me {
			return u.getNick()
		}

		return u.createUserFromInfo(receiver).getNick()
	}

	return u.createUserFromInfo(sender).getNick()
}

func (u *User) resolveDMTopicTargetFor(ctx context.Context, br bridge.Bridger, channelID, fallbackUserID string) (string, bool) {
	if br == nil || channelID == "" {
		return "", false
	}

	chName := br.GetChannelName(ctx, channelID)
	if !br.IsDMChannelName(chName) {
		return "", false
	}

	uUser := u.getUser()

	if dmUser := br.GetDMUser(ctx, chName); dmUser != nil {
		if dmUser.Me || dmUser.User == uUser {
			return u.getNick(), true
		}

		return u.createUserFromInfo(dmUser).getNick(), true
	}

	if fallbackUserID != "" && fallbackUserID == uUser {
		return u.getNick(), true
	}

	return "", true
}

func (u *User) recordDMTopic(dmChannelID, formatted string) {
	if dmChannelID == "" {
		return
	}

	u.dmTopicMu.Lock()

	if u.dmTopicPushed == nil {
		u.dmTopicPushed = make(map[string]string)
	}

	u.dmTopicPushed[dmChannelID] = formatted
	u.dmTopicMu.Unlock()
}

// pushDMTopic sends a 332 RPL_TOPIC numeric targeting peerNick when a DM topic
// is first observed (non-empty) or changes (including being cleared).
func (u *User) pushDMTopic(dmChannelID, peerNick, rawTopic string, forceOnChange bool) error {
	if dmChannelID == "" || peerNick == "" {
		return nil
	}

	formatted := u.formatTopic(rawTopic)

	u.dmTopicMu.Lock()

	if u.dmTopicPushed == nil {
		u.dmTopicPushed = make(map[string]string)
	}

	prev, seen := u.dmTopicPushed[dmChannelID]
	if !forceOnChange {
		if seen {
			u.dmTopicMu.Unlock()
			return nil
		}

		u.dmTopicPushed[dmChannelID] = formatted
		u.dmTopicMu.Unlock()

		if formatted == "" {
			return nil
		}
	} else {
		if seen && prev == formatted {
			u.dmTopicMu.Unlock()
			return nil
		}

		u.dmTopicPushed[dmChannelID] = formatted
		u.dmTopicMu.Unlock()
	}

	err := u.Encode(&irc.Message{
		Prefix:        u.Srv.Prefix(),
		Command:       irc.RPL_TOPIC,
		Params:        []string{u.getNick(), peerNick},
		Trailing:      formatted,
		EmptyTrailing: formatted == "",
	})
	if err != nil {
		u.dmTopicMu.Lock()

		if cur, ok := u.dmTopicPushed[dmChannelID]; ok && cur == formatted {
			if seen {
				u.dmTopicPushed[dmChannelID] = prev
			} else {
				delete(u.dmTopicPushed, dmChannelID)
			}
		}

		u.dmTopicMu.Unlock()
	}

	return err
}

func (u *User) maybePushDMTopic(dmChannelID, peerNick string) {
	u.maybePushDMTopicFor(u.sessionContext(), u.currentBridge(), dmChannelID, peerNick)
}

func (u *User) maybePushDMTopicFor(ctx context.Context, br bridge.Bridger, dmChannelID, peerNick string) {
	if br == nil || dmChannelID == "" || peerNick == "" {
		return
	}

	u.dmTopicMu.RLock()
	_, seen := u.dmTopicPushed[dmChannelID]
	u.dmTopicMu.RUnlock()

	if seen {
		return
	}

	rawTopic := br.Topic(ctx, dmChannelID)

	if u.isSessionStale(br, ctx) {
		return
	}

	_ = u.pushDMTopic(dmChannelID, peerNick, rawTopic, false)
}

func (u *User) maybePushDMTopicForUser(ctx context.Context, br bridge.Bridger, userID, peerNick string) {
	if br == nil || userID == "" || peerNick == "" {
		return
	}

	if dmChannelID := br.GetDMChannelID(ctx, userID); dmChannelID != "" && !u.isSessionStale(br, ctx) {
		u.maybePushDMTopicFor(ctx, br, dmChannelID, peerNick)
	}
}

func resolveEventCreateAt(createAt int64) int64 {
	if createAt > 0 {
		return createAt
	}

	return time.Now().UnixMilli()
}

func (u *User) saveLastViewedAfterFlush(sessionGen uint64, channelID string) {
	ts := time.Now().UnixMilli()

	u.afterOutboundFlushForSession(sessionGen, func(err error) {
		if err == nil {
			u.saveLastViewedAt(channelID, ts)
		}
	})
}

func (u *User) updateLastEventTimeAfterFlush(sessionGen uint64, createAt int64) {
	if createAt <= 0 {
		return
	}

	u.afterOutboundFlushForSession(sessionGen, func(err error) {
		if err == nil {
			u.updateLastEventTime(createAt)
		}
	})
}

func (u *User) resolveTopicUserFor(ctx context.Context, br bridge.Bridger, userID string) (*User, bool) {
	if userID == u.getUser() {
		return u, true
	}

	if tu, ok := u.Srv.HasUserID(userID); ok {
		return tu, true
	}

	if br == nil {
		return nil, false
	}

	if info := br.GetUser(ctx, userID); info != nil {
		return u.createUserFromInfo(info), true
	}

	if svc, hasSvc := u.Srv.HasUser(br.Protocol()); hasSvc {
		return svc, true
	}

	return nil, false
}

func (u *User) syncChannelForTopic(ctx context.Context, br bridge.Bridger, ch Channel, channelID string) bool {
	if br == nil || ch.HasUser(u) || !br.IsChannelMember(channelID) || !u.mayJoinFor(br, channelID) {
		return true
	}

	chName := br.GetChannelName(ctx, channelID)
	if u.isSessionStale(br, ctx) {
		return false
	}

	_ = u.syncChannelFor(ctx, br, channelID, chName)

	return !u.isSessionStale(br, ctx)
}

func (u *User) handleDMTopicEvent(sessionGen uint64, dmNick string, event *bridge.ChannelTopicEvent, saveCursor bool) bool {
	if dmNick == "" {
		return true
	}

	err := u.pushDMTopic(event.ChannelID, dmNick, event.Text, true)
	if err != nil {
		return false
	}

	if saveCursor {
		u.saveLastViewedAfterFlush(sessionGen, event.ChannelID)
	}

	return true
}

func (u *User) handleChannelTopicEvent(sessionGen uint64, event *bridge.ChannelTopicEvent) bool {
	return u.handleChannelTopicEventWithCursor(sessionGen, event, true)
}

func (u *User) handleChannelTopicEventWithCursor(sessionGen uint64, event *bridge.ChannelTopicEvent, saveCursor bool) bool {
	if event == nil {
		return true
	}

	br := u.currentBridge()
	ctx := u.sessionContext()

	dmNick, isDM := u.resolveDMTopicTargetFor(ctx, br, event.ChannelID, event.UserID)
	if br != nil && u.isSessionStale(br, ctx) {
		return true
	}

	if isDM {
		return u.handleDMTopicEvent(sessionGen, dmNick, event, saveCursor)
	}

	tu, ok := u.resolveTopicUserFor(ctx, br, event.UserID)
	if br != nil && u.isSessionStale(br, ctx) {
		return true
	}

	if !ok {
		logger.Errorf("topic change failure: userID %s not found", redactLogID(u.redactLogLevel(), event.UserID))

		return true
	}

	ch := u.Srv.Channel(event.ChannelID)

	// If we are a member and permitted to be in the channel but haven't synced/joined it yet, do so now
	if !u.syncChannelForTopic(ctx, br, ch, event.ChannelID) {
		return true
	}

	if tu.Ghost && !isServiceUser(tu) && !ch.HasUser(tu) {
		_ = ch.Join(tu)
	}

	topic := u.formatTopic(event.Text)

	err := setChannelTopic(ch, tu, topic)
	if err != nil {
		return false
	}

	if saveCursor && u.hasJoinedChannel(event.ChannelID) {
		u.saveLastViewedAfterFlush(sessionGen, event.ChannelID)
	}

	return true
}

const (
	blockQuoteCharDefault     = utils.BlockQuoteCharDefault
	blockQuoteCharNonUnicode  = "|"
	blockQuoteCharUnicode     = "🮇"
	codeBlockCharDefault      = ""
	codeBlockPrefixNonUnicode = "|"
	codeBlockPrefixUnicode    = "🮇"
)

func (u *User) getMarkdownBlockCodePrefix() (string, string) {
	return u.getMarkdownBlockCodePrefixFor(u.currentBridge())
}

func (u *User) getMarkdownBlockCodePrefixFor(br bridge.Bridger) (string, string) {
	if br == nil {
		return blockQuoteCharDefault, codeBlockCharDefault
	}

	fc := br.FormatterConfig()
	disableMarkdown := fc.DisableMarkdown
	enableUnicode := fc.Unicode

	// Block quotes
	var blockQuoteChar string
	if fc.DisableMarkdownBlockQuote || disableMarkdown {
		blockQuoteChar = blockQuoteCharDefault
	} else if custom := fc.MarkdownBlockQuoteChar; custom != "" {
		blockQuoteChar = custom
	} else if enableUnicode {
		blockQuoteChar = blockQuoteCharUnicode
	} else {
		blockQuoteChar = blockQuoteCharNonUnicode
	}

	// Code blocks
	var codeBlockPrefix string
	if fc.DisableCodeBlockPrefix || disableMarkdown {
		codeBlockPrefix = codeBlockCharDefault
	} else if custom := fc.CodeBlockPrefix; custom != "" {
		codeBlockPrefix = custom
	} else if enableUnicode {
		codeBlockPrefix = codeBlockPrefixUnicode
	} else {
		codeBlockPrefix = codeBlockPrefixNonUnicode
	}

	return blockQuoteChar, codeBlockPrefix
}

func (u *User) applyShowMentions(text string) string {
	if !u.hasSharedCfg() || !u.sharedCfg().ShowMentions {
		return text
	}

	myNick := u.getNick()

	for _, m := range u.getMentionKeys() {
		if m == myNick || m == "" {
			continue
		}

		if strings.Contains(text, m) {
			return utils.AppendMessageSuffix(text, u.formatMentionSuffix(myNick))
		}
	}

	return text
}

//nolint:funlen,gocognit,gocyclo
func (u *User) handleDirectMessageEvent(br bridge.Bridger, sessionGen uint64, event *bridge.DirectMessageEvent) bool {
	if br == nil || event == nil || event.Sender == nil {
		return true
	}

	prefixUser := event.Sender.User
	if event.Sender.Me && event.Receiver != nil {
		prefixUser = event.Receiver.User
	}

	dmKey := cmp.Or(event.ChannelID, prefixUser)
	isNewPost := isNewPostEvent(event.Event)
	brCfg := br.BridgeConfig()
	debugEnabled := logger.Logger.IsLevelEnabled(logrus.DebugLevel)
	wantFilter := event.Event != eventDMTopic && brCfg.HasMessageFilters()
	wantExclude := debugEnabled && brCfg.HasLogExcludeUsers()

	nick := ""
	if wantFilter || wantExclude {
		nick = sanitizeUserNickFor(br, event.Sender)
	}

	dmLogExcluded := wantExclude && u.isLogExcludedSenderFor(br, brCfg, event.Sender, nick, nil)

	if isNewPost && event.MessageID != "" && u.hasDeliveredID(dmKey, event.MessageID) {
		if !dmLogExcluded && debugEnabled {
			level := u.redactLogLevel()
			logger.Debugf("Skipping duplicate direct message %s in %s", redactLogID(level, event.MessageID), redactLogID(level, dmKey))
		}

		return true
	}

	if event.Event != eventDMTopic && u.matchesMessageFilter(br, brCfg, true, nil, event.Sender, nick, event.Text) {
		if !dmLogExcluded && debugEnabled {
			logger.Debugf("Filtering direct message from %s", u.redactLogUserNick(u.redactLogLevel(), nick))
		}

		u.recordFilteredMsgID(dmKey, event.MessageID)
		u.advanceFilteredCursor(sessionGen, event.ChannelID, true, event.CreateAt)

		return true
	}

	u.restoreDeferredAutoView(event.ChannelID)

	event.Text = u.applyShowMentions(event.Text)

	var hasColoredReply bool
	if event.Event == eventReaction {
		event.Text, hasColoredReply = colorizeReaction(event.Text, brCfg.ReactionColor, brCfg.ReplyContextColor)
	} else {
		event.Text, hasColoredReply = colorizeReplyContext(event.Text, event.ParentID, brCfg.ReplyContextColor)
	}

	var (
		showContext bool
		maxlen      int
	)

	fc := br.FormatterConfig()

	disableMarkdown := fc.DisableMarkdown
	blockQuoteChar, codeBlockPrefix := u.getMarkdownBlockCodePrefix()
	inlineCode := fc.MarkdownInlineCode

	text := event.Text
	prefix := ""
	suffix := ""

	if event.Event == eventDMTopic {
		showContext = false
		maxlen = 0
	} else {
		if isTrackableReceivedMsg(event.Sender, event.MessageID, event.Event) {
			u.setMsgLastRecv(event.Sender.User, event.MessageID, event.ParentID)
		}

		u.recordSeenID(dmKey, event.ParentID, false)
		u.recordSeenID(dmKey, event.MessageID, false)

		// Block quotes
		trimmedText := strings.TrimLeft(text, " \t")
		if !disableMarkdown && strings.HasPrefix(trimmedText, blockQuoteCharDefault) && blockQuoteChar != blockQuoteCharDefault {
			text = strings.Replace(text, blockQuoteCharDefault, blockQuoteChar, 1)
		}

		text, prefix, suffix, showContext, maxlen = u.handleMessageThreadContextLogged(br, brCfg, dmKey, event.MessageID, event.ParentID, event.Event, text, dmLogExcluded)
	}

	trimmedBlockQuoteDefault := strings.TrimSpace(blockQuoteCharDefault)
	trimmedBlockQuote := strings.TrimSpace(blockQuoteChar)
	trimmedCodeBlock := strings.TrimSpace(codeBlockPrefix)
	trimmedPrefix := strings.TrimSpace(prefix)
	trimmedSuffix := strings.TrimSpace(suffix)

	customEmoji := fc.CustomEmoji
	disableEmoji := fc.DisableEmoji
	prefixContext := brCfg.PrefixContext
	showContextMulti := brCfg.ShowContextMulti
	syntaxHighlighting := fc.SyntaxHighlighting
	codeBlockSeparator := fc.CodeBlockSeparator
	preserveNewLines := fc.PreserveNewLines
	hardLineSplit := u.cfg.Current().HardLineSplit

	// Context is added after wrapping, so reserve it or the line gets split again when sent.
	if maxlen > 0 && hardLineSplit && (showContext || hasColoredReply) {
		senderPrefix, targetNick := u.dmWirePrefixAndTarget(event.Sender, event.Receiver)
		budget := wireTextBudget(senderPrefix, irc.PRIVMSG, targetNick, u.maxLineLength())

		if showContext {
			budget -= len(prefix) + len(suffix)
		}

		if hasColoredReply {
			budget -= replyContextColorReserve
		}

		maxlen = max(min(maxlen, budget), 1)
	}

	isAction := strings.HasPrefix(text, "\x01ACTION ") && strings.HasSuffix(text, "\x01")
	if isAction {
		text = text[8 : len(text)-1]
		if maxlen > len("\x01ACTION \x01") {
			maxlen -= len("\x01ACTION \x01")
		}
	}

	text = utils.WrapMessage(text, maxlen, hardLineSplit)
	addPrefix := false

	// Remove message thread context prefix for formatting and remember to add it back
	if !addPrefix && prefixContext && !showContextMulti {
		switch {
		case prefix != "" && strings.HasPrefix(text, prefix):
			text = strings.TrimPrefix(text, prefix)
			addPrefix = true
		case trimmedPrefix != "" && strings.HasPrefix(text, trimmedPrefix+"\n"):
			text = strings.TrimPrefix(text, trimmedPrefix+"\n")
			addPrefix = true
		case trimmedPrefix != "" && text == trimmedPrefix:
			text = ""
			addPrefix = true
		}
	}

	// Strip trailing newlines/spaces from the entire message block first
	text = strings.TrimRight(text, " \t\r\n")

	opts := utils.ProcessMessageOpts{
		DisableEmoji:       disableEmoji,
		CustomEmoji:        customEmoji,
		DisableMarkdown:    disableMarkdown,
		SyntaxHighlighting: syntaxHighlighting,
		CodeBlockPrefix:    codeBlockPrefix,
		CodeBlockSeparator: codeBlockSeparator,
		BlockquoteChar:     blockQuoteChar,
		InlineCodeChar:     inlineCode,
		LinkText:           fc.MarkdownLinkText,
		LinkURL:            fc.MarkdownLinkURL,
		Unicode:            fc.Unicode,
		PreserveNewLines:   preserveNewLines,
	}

	timeTag := formatLiveTimeTag(event.CreateAt, event.Event)

	var sendErr error

	emitLine := func(line string) {
		if sendErr != nil {
			return
		}

		if showContext || addPrefix {
			splitTablePrefix := !showContext && addPrefix && prefix != "" && isTableTopBorder(line)
			addPrefix = false

			if splitTablePrefix {
				sendErr = u.msgSpoofDMTimeSkipLog(event.Sender, event.Receiver, strings.TrimRight(prefix, " \t")+suffix, timeTag, &dmLogExcluded, len(prefix)+len(suffix))
				if sendErr != nil {
					return
				}
			} else {
				line = prefix + line + suffix
			}
		}

		if isAction {
			line = "\x01ACTION " + line + "\x01"
		}

		sendErr = u.msgSpoofDMTimeSkipLog(event.Sender, event.Receiver, line, timeTag, &dmLogExcluded, len(line))
	}

	var (
		pendingEmpty     []string
		hasEmitted       bool
		replyContextOpen bool
	)

	utils.ProcessMessageText(text, opts, func(line string) {
		line = strings.TrimRight(line, " \t\r")
		trimmedLine := strings.TrimSpace(line)

		isEmpty := trimmedLine == "" || trimmedLine == trimmedPrefix || trimmedLine == trimmedSuffix ||
			trimmedLine == trimmedBlockQuote || trimmedLine == trimmedCodeBlock ||
			trimmedLine == trimmedBlockQuoteDefault

		if isEmpty {
			pendingEmpty = append(pendingEmpty, line)

			return
		}

		if hasColoredReply {
			prevLine := line

			line, replyContextOpen = keepReplyContextColor(line, replyContextOpen, brCfg.ReplyContextColor)
			if line == "" && prevLine != "" {
				return
			}
		}

		for _, pending := range pendingEmpty {
			emitLine(pending)
		}

		pendingEmpty = pendingEmpty[:0]

		emitLine(line)

		hasEmitted = true
	})

	// If the entire message consisted solely of markers (e.g. literal "|" or ">"), don't drop it completely
	if !hasEmitted && len(pendingEmpty) > 0 {
		for _, pending := range pendingEmpty {
			emitLine(pending)
		}
	}

	if sendErr != nil {
		return false
	}

	if isNewPost && event.MessageID != "" && (hasEmitted || len(pendingEmpty) > 0) {
		u.recordSeenID(dmKey, event.MessageID, true)
	}

	if (hasEmitted || len(pendingEmpty) > 0) && event.Event != eventDMTopic {
		u.maybePushDMTopic(event.ChannelID, u.dmPeerNick(event.Sender, event.Receiver))
	}

	createAt := event.CreateAt
	if createAt <= 0 {
		createAt = time.Now().UnixMilli()
	}

	u.afterOutboundFlushForSession(sessionGen, func(err error) {
		if err != nil {
			return
		}

		if u.hasSharedCfg() && !u.sharedCfg().DisableAutoView {
			u.updateLastViewed(event.ChannelID)
		}

		u.saveLastViewedAt(event.ChannelID, createAt)
		u.updateLastEventTime(event.CreateAt)
	})

	return true
}

func (u *User) hasJoinedChannel(channelID string) bool {
	ch, exists := u.Srv.HasChannel(channelID)

	return exists && ch.HasUser(u)
}

func (u *User) handleSelfChannelAdd(br bridge.Bridger, ch Channel, channelID string) (Channel, bool, int64) {
	if br == nil {
		return ch, true, 0
	}

	ctx := u.sessionContext()
	wasInChannel := ch.HasUser(u)
	channelName := br.GetChannelName(ctx, channelID)

	if u.isSessionStale(br, ctx) {
		return ch, true, 0
	}

	_ = u.syncChannelFor(ctx, br, channelID, channelName)

	liveCh, exists := u.Srv.HasChannel(channelID)
	if exists {
		ch = liveCh
	}

	if !exists || !liveCh.HasUser(u) || u.isSessionStale(br, ctx) {
		return ch, true, 0
	}

	u.restoreDeferredAutoView(channelID)

	if wasInChannel {
		return ch, true, 0
	}

	brchannel, err := br.GetChannel(ctx, channelID)
	if err != nil || brchannel == nil || u.isSessionStale(br, ctx) || u.isReplayExcluded(brchannel, channelName) {
		return ch, true, 0
	}

	replayDur := u.sharedCfgFor(br).JoinReplayDuration
	if replayDur <= 0 {
		return ch, true, 0
	}

	since := time.Now().Add(-replayDur).UnixMilli()
	if !u.replayHistoryFor(ctx, br, brchannel, since, replayDur.String()) {
		return ch, false, since
	}

	return ch, true, 0
}

func (u *User) handleChannelAddEvent(sessionGen uint64, event *bridge.ChannelAddEvent) (dispatchStatus, int64) {
	return u.handleChannelAddEventFor(u.currentBridge(), sessionGen, event)
}

func (u *User) spoofMembershipNotice(ch Channel, actor, target *bridge.UserInfo, action string) error {
	if actor == nil || isSystemSender(actor) {
		return nil
	}

	actorNick := u.sanitizeNick(actor.Nick)
	if actor.Me {
		actorNick = u.getNick()
	}

	targetNick := u.sanitizeNick(target.Nick)
	if targetNick == actorNick {
		return nil
	}

	return spoofChannelMessage(ch, systemUser, "\x1d"+action+" "+targetNick+" "+membershipPrep(action)+" the channel by "+actorNick+"\x1d")
}

func membershipPrep(action string) string {
	if action == "removed" {
		return "from"
	}

	return "to"
}

//nolint:funlen
func (u *User) handleChannelAddEventFor(br bridge.Bridger, sessionGen uint64, event *bridge.ChannelAddEvent) (dispatchStatus, int64) {
	if event == nil {
		return dispatchOK, 0
	}

	ch := u.Srv.Channel(event.ChannelID)
	historyFailed := false
	historyFailedSince := int64(0)

	for _, added := range event.Added {
		if added == nil {
			continue
		}

		if added.Me {
			var (
				ok          bool
				failedSince int64
			)

			ch, ok, failedSince = u.handleSelfChannelAdd(br, ch, event.ChannelID)
			if !ok {
				historyFailed = true
				historyFailedSince = minPositiveSince(historyFailedSince, failedSince)
			}

			continue
		}

		ghost := u.createUserFromInfo(added)

		if !ch.HasUser(ghost) {
			_ = ch.Join(ghost)
		}

		err := u.spoofMembershipNotice(ch, event.Adder, added, "added")
		if err != nil {
			return dispatchWriteFailed, 0
		}
	}

	if historyFailed {
		return dispatchHistoryFailed, historyFailedSince
	}

	createAt := resolveEventCreateAt(event.CreateAt)

	u.afterOutboundFlushForSession(sessionGen, func(err error) {
		if err != nil {
			return
		}

		// Marking a room we're not in as read would clear unseen history.
		if u.hasJoinedChannel(event.ChannelID) {
			if u.hasSharedCfg() && !u.sharedCfg().DisableAutoView {
				u.updateLastViewed(event.ChannelID)
			}

			u.saveLastViewedAt(event.ChannelID, createAt)
		}

		u.updateLastEventTime(event.CreateAt)
	})

	return dispatchOK, 0
}

// handleChannelInviteEvent shows an invitation as an IRC INVITE. Joining the
// channel, named by its ID as it may have no alias, accepts the invitation.
func (u *User) handleChannelInviteEvent(br bridge.Bridger, event *bridge.ChannelInviteEvent) {
	if br == nil || event == nil {
		return
	}

	target := "#" + event.ChannelID

	var (
		inviterPrefix *irc.Prefix
		inviterNick   string
	)

	if event.Inviter != nil {
		inviter := u.createUserFromInfo(event.Inviter)
		inviterPrefix = inviter.Prefix()
		inviterNick = u.sanitizeNick(inviter.getNick())
	} else {
		inviterPrefix = u.Srv.Prefix()
		inviterNick = "someone"
	}

	u.Encode(&irc.Message{ //nolint:errcheck
		Prefix:  inviterPrefix,
		Command: irc.INVITE,
		Params:  []string{u.getNick(), target},
	})

	svc, ok := u.Srv.HasUser(br.Protocol())
	if !ok {
		return
	}

	what := "the room"
	if event.Direct {
		what = "a direct chat"
	}

	if name := cmp.Or(event.Name, event.Alias); name != "" {
		what += " " + name
	}

	text := fmt.Sprintf("%s invited you to %s", inviterNick, what)
	if event.Reason != "" {
		text += ": " + event.Reason
	}

	// The name and reason are chosen by the inviter, and must not end the line or
	// push the instruction, sent separately, past the line limit.
	text = sanitizeIRCTrailing(text)
	if len(text) > maxInviteTextLen {
		text = strings.ToValidUTF8(text[:maxInviteTextLen], "") + "…"
	}

	u.MsgUser(svc, text)
	u.MsgUser(svc, "Accept with /join "+target)
}

func (u *User) handleSelfChannelRemove(br bridge.Bridger, ch Channel, channelID, reason string) {
	if ch.HasUser(u) {
		ch.Part(u, reason)
	}

	u.cancelDeferredAutoView(channelID)

	if retireIfOnlyGhosts(ch) {
		u.clearChannelStateFor(br, channelID)
	}
}

func (u *User) handleChannelRemoveEvent(sessionGen uint64, event *bridge.ChannelRemoveEvent) bool {
	return u.handleChannelRemoveEventFor(u.currentBridgeLockFree(), sessionGen, event)
}

func (u *User) handleChannelRemoveEventFor(br bridge.Bridger, sessionGen uint64, event *bridge.ChannelRemoveEvent) bool {
	if event == nil {
		return true
	}

	ch := u.Srv.Channel(event.ChannelID)
	selfRemoved := false

	for _, removed := range event.Removed {
		if removed == nil {
			continue
		}

		if removed.Me {
			selfRemoved = true

			u.handleSelfChannelRemove(br, ch, event.ChannelID, event.Text)

			continue
		}

		ghost := u.createUserFromInfo(removed)

		if ch.HasUser(ghost) {
			ch.Part(ghost, event.Text)
		}

		err := u.spoofMembershipNotice(ch, event.Remover, removed, "removed")
		if err != nil {
			return false
		}
	}

	if selfRemoved {
		u.updateLastEventTimeAfterFlush(sessionGen, event.CreateAt)

		return true
	}

	createAt := event.CreateAt
	if createAt <= 0 {
		createAt = time.Now().UnixMilli()
	}

	u.afterOutboundFlushForSession(sessionGen, func(err error) {
		if err != nil {
			return
		}

		if u.hasJoinedChannel(event.ChannelID) {
			u.saveLastViewedAt(event.ChannelID, createAt)
		}

		u.updateLastEventTime(event.CreateAt)
	})

	return true
}

// getMessageChannelUser also returns the resolved sender, so callers don't need to look it up again.
func (u *User) ensureGhostJoinedChannel(br bridge.Bridger, channelID string, ch Channel, sender *bridge.UserInfo, ghost *User) {
	if ghost == nil || ghost.Me || ch.HasUser(ghost) || br == nil || br.Protocol() == serviceMastodon {
		return
	}

	brCfg := br.BridgeConfig()
	if logger.Logger.IsLevelEnabled(logrus.TraceLevel) &&
		!u.isLogExcludedSenderFor(br, brCfg, sender, ghost.getNick(), ghost) &&
		!u.isLogExcludedResolvedChannel(br, brCfg, "", channelID, ch, "", isSystemSender(sender)) {
		level := u.redactLogLevel()
		logger.Tracef("User %s is not in channel %s. Joining now", u.redactLogUserNick(level, ghost.getNick()), redactLogChannel(level, ch.String()))
	}

	ch.Join(ghost) //nolint:errcheck
}

func (u *User) getMessageChannelUser(br bridge.Bridger, channelID string, sender *bridge.UserInfo) (Channel, *User) {
	ch := u.Srv.Channel(channelID)

	var ghost *User
	if sender != nil {
		ghost = u.createUserFromInfo(sender)
	}

	// if it's another user, let them join
	u.ensureGhostJoinedChannel(br, channelID, ch, sender, ghost)

	// if we are already in the channel, route message directly to it
	if ch.HasUser(u) {
		return ch, ghost
	}

	// check if we are a member and may join this channel
	if br != nil && br.IsChannelMember(channelID) && u.mayJoinFor(br, channelID) {
		// otherwise first sync it
		sessionCtx := u.sessionContext()

		err := u.syncChannelFor(sessionCtx, br, channelID, br.GetChannelName(sessionCtx, channelID))
		if err == nil {
			liveCh := u.Srv.Channel(channelID)
			if liveCh.HasUser(u) {
				return liveCh, ghost
			}
		}
	}

	return u.ensureMessagesChannel(), ghost
}

func (u *User) ensureMessagesChannel() Channel {
	ch := u.Srv.Channel("&messages")
	if !ch.HasUser(u) {
		_ = ch.Join(u)
	}

	return ch
}

//nolint:funlen,gocognit,gocyclo
func (u *User) handleChannelMessageEvent(br bridge.Bridger, sessionGen uint64, event *bridge.ChannelMessageEvent) bool {
	if br == nil || event == nil {
		return true
	}

	brCfg := br.BridgeConfig()
	debugEnabled := logger.Logger.IsLevelEnabled(logrus.DebugLevel)
	chanMsgLogExcluded := debugEnabled && u.isLogExcludedChannelMessageFor(br, brCfg, event)

	isNewPost := isNewPostEvent(event.Event)
	if isNewPost && event.MessageID != "" && u.hasDeliveredID(event.ChannelID, event.MessageID) {
		if debugEnabled && !chanMsgLogExcluded {
			level := u.redactLogLevel()
			logger.Debugf("Skipping duplicate channel message %s in %s", redactLogID(level, event.MessageID), redactLogID(level, event.ChannelID))
		}

		return true
	}

	/*
		CHANNEL_OPEN                   = "O"
		CHANNEL_PRIVATE                = "P"
		CHANNEL_DIRECT                 = "D"
		CHANNEL_GROUP                  = "G"
	*/
	nick := sanitizeUserNickFor(br, event.Sender)

	if filtered, resolvedChan := u.isFilteredChannelMessage(br, brCfg, event, nick); filtered {
		if debugEnabled && !chanMsgLogExcluded &&
			!u.isLogExcludedFilteredChannel(br, brCfg, event.ChannelType, event.ChannelID, resolvedChan, isSystemChannelMessage(event)) {
			level := u.redactLogLevel()
			logger.Debugf("Filtering channel message from %s in %s", u.redactLogUserNick(level, nick), redactLogID(level, event.ChannelID))
		}

		u.recordFilteredMsgID(event.ChannelID, event.MessageID)
		u.advanceFilteredCursor(sessionGen, event.ChannelID, event.ChannelType == "D", event.CreateAt)

		return true
	}

	ch, ghost := u.getMessageChannelUser(br, event.ChannelID, event.Sender)

	if event.ChannelType != "D" && ch.ID() == "&messages" && brCfg.ShowOnlyJoined { //nolint:goconst
		u.updateLastEventTimeAfterFlush(sessionGen, event.CreateAt)

		return true
	}

	messagesChanName := ""
	if event.ChannelType != "D" && ch.ID() == "&messages" {
		messagesChanName = u.Srv.Channel(event.ChannelID).String()
	}

	if debugEnabled && !chanMsgLogExcluded {
		chanMsgLogExcluded = u.isLogExcludedResolvedChannelMsg(br, brCfg, event, ch, messagesChanName, nick, ghost)
	}

	if !chanMsgLogExcluded && logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
		logger.Tracef("in handleChannelMessageEvent from %s", u.redactLogUserNick(u.redactLogLevel(), nick))
	}

	isMe := event.Sender != nil && event.Sender.Me
	if isMe {
		nick = u.getNick()
	}

	var senderPrefix *irc.Prefix

	switch {
	case isMe:
		senderPrefix = u.Prefix()
	case ghost != nil:
		senderPrefix = &irc.Prefix{Name: nick, User: ghost.getIdent(), Host: ghost.getHost()}
	default:
		senderPrefix = &irc.Prefix{Name: nick, User: nick, Host: u.Srv.Name()}
	}

	if event.ChannelType != "D" && ch.ID() == "&messages" {
		nick = sanitizeIRCPrefixField(nick + "/" + messagesChanName)
		// The decorated nick isn't a user, so it has no WHOIS identity to match.
		senderPrefix = &irc.Prefix{Name: nick, User: nick, Host: u.Srv.Name()}
	}

	if event.Event == eventChannelPurpose {
		err := spoofChannelMessage(ch, systemUser, "\x1d"+nick+" "+event.Text+"\x1d")
		if err != nil {
			return false
		}

		u.updateLastEventTimeAfterFlush(sessionGen, event.CreateAt)

		return true
	}

	event.Text = u.applyShowMentions(event.Text)

	if event.Sender != nil && event.Sender.Me && event.ChannelType != "D" && event.Event != eventPostDeleted && event.Event != eventReaction {
		u.addRepliedThreadFor(br, event.ChannelID, threadOrMsgID(event.ParentID, event.MessageID))
	} else {
		u.applyRepliedHighlight(event)
	}

	var hasColoredReply bool
	if event.Event == eventReaction {
		event.Text, hasColoredReply = colorizeReaction(event.Text, brCfg.ReactionColor, brCfg.ReplyContextColor)
	} else {
		event.Text, hasColoredReply = colorizeReplyContext(event.Text, event.ParentID, brCfg.ReplyContextColor)
	}

	u.recordSeenID(event.ChannelID, event.ParentID, false)
	u.recordSeenID(event.ChannelID, event.MessageID, false)

	fc := br.FormatterConfig()

	disableMarkdown := fc.DisableMarkdown
	blockQuoteChar, codeBlockPrefix := u.getMarkdownBlockCodePrefix()
	inlineCode := fc.MarkdownInlineCode

	text := event.Text
	prefix := ""
	suffix := ""
	showContext := false
	maxlen := u.maxLineLength()

	if isSystemSender(event.Sender) {
		text = "\x1d" + text + "\x1d"
	} else {
		// Block quotes
		trimmedText := strings.TrimLeft(text, " \t")
		if !disableMarkdown && strings.HasPrefix(trimmedText, blockQuoteCharDefault) && blockQuoteChar != blockQuoteCharDefault {
			text = strings.Replace(text, blockQuoteCharDefault, blockQuoteChar, 1)
		}

		if isTrackableReceivedMsg(event.Sender, event.MessageID, event.Event) {
			u.setMsgLastRecv(event.ChannelID, event.MessageID, event.ParentID)
		}

		text, prefix, suffix, showContext, maxlen = u.handleMessageThreadContextLogged(br, brCfg, event.ChannelID, event.MessageID, event.ParentID, event.Event, text, chanMsgLogExcluded)
	}

	trimmedBlockQuoteDefault := strings.TrimSpace(blockQuoteCharDefault)
	trimmedBlockQuote := strings.TrimSpace(blockQuoteChar)
	trimmedCodeBlock := strings.TrimSpace(codeBlockPrefix)
	trimmedPrefix := strings.TrimSpace(prefix)
	trimmedSuffix := strings.TrimSpace(suffix)

	customEmoji := fc.CustomEmoji
	disableEmoji := fc.DisableEmoji
	prefixContext := brCfg.PrefixContext
	showContextMulti := brCfg.ShowContextMulti
	syntaxHighlighting := fc.SyntaxHighlighting
	codeBlockSeparator := fc.CodeBlockSeparator
	preserveNewLines := fc.PreserveNewLines
	hardLineSplit := u.cfg.Current().HardLineSplit

	cmd := irc.PRIVMSG

	if event.MessageType == "notice" {
		cmd = irc.NOTICE
	}

	// Context is added after wrapping, so reserve it or the line gets split again when sent.
	if maxlen > 0 && hardLineSplit && (showContext || hasColoredReply) {
		budget := wireTextBudget(senderPrefix, cmd, ch.String(), u.maxLineLength())

		if showContext {
			budget -= len(prefix) + len(suffix)
		}

		if hasColoredReply {
			budget -= replyContextColorReserve
		}

		maxlen = max(min(maxlen, budget), 1)
	}

	// Unwrap CTCP ACTION before wrapping/markdown splitting so multi-line and
	// wrapped /me messages preserve the CTCP envelope on every emitted line.
	isAction := strings.HasPrefix(text, "\x01ACTION ") && strings.HasSuffix(text, "\x01")
	if isAction {
		text = text[8 : len(text)-1]
		if maxlen > len("\x01ACTION \x01") {
			maxlen -= len("\x01ACTION \x01")
		}
	}

	text = utils.WrapMessage(text, maxlen, hardLineSplit)
	addPrefix := false

	// Remove message thread context prefix for formatting and remember to add it back
	if !addPrefix && prefixContext && !showContextMulti {
		switch {
		case prefix != "" && strings.HasPrefix(text, prefix):
			text = strings.TrimPrefix(text, prefix)
			addPrefix = true
		case trimmedPrefix != "" && strings.HasPrefix(text, trimmedPrefix+"\n"):
			text = strings.TrimPrefix(text, trimmedPrefix+"\n")
			addPrefix = true
		case trimmedPrefix != "" && text == trimmedPrefix:
			text = ""
			addPrefix = true
		}
	}

	// Strip trailing newlines/spaces from the entire message block first
	text = strings.TrimRight(text, " \t\r\n")

	opts := utils.ProcessMessageOpts{
		DisableEmoji:       disableEmoji,
		CustomEmoji:        customEmoji,
		DisableMarkdown:    disableMarkdown,
		SyntaxHighlighting: syntaxHighlighting,
		CodeBlockPrefix:    codeBlockPrefix,
		CodeBlockSeparator: codeBlockSeparator,
		BlockquoteChar:     blockQuoteChar,
		InlineCodeChar:     inlineCode,
		LinkText:           fc.MarkdownLinkText,
		LinkURL:            fc.MarkdownLinkURL,
		Unicode:            fc.Unicode,
		PreserveNewLines:   preserveNewLines,
	}

	timeTag := formatLiveTimeTag(event.CreateAt, event.Event)

	var lineBuf [8]string

	outLines := lineBuf[:0]

	emitLine := func(line string) {
		if showContext || addPrefix {
			splitTablePrefix := !showContext && addPrefix && prefix != "" && isTableTopBorder(line)
			addPrefix = false

			if splitTablePrefix {
				outLines = append(outLines, strings.TrimRight(prefix, " \t")+suffix)
			} else {
				line = prefix + line + suffix
			}
		}

		if isAction {
			line = "\x01ACTION " + line + "\x01"
		}

		outLines = append(outLines, line)
	}

	var (
		pendingEmpty     []string
		hasEmitted       bool
		replyContextOpen bool
	)

	utils.ProcessMessageText(text, opts, func(line string) {
		line = strings.TrimRight(line, " \t\r")
		trimmedLine := strings.TrimSpace(line)

		isEmpty := trimmedLine == "" || trimmedLine == trimmedPrefix || trimmedLine == trimmedSuffix ||
			trimmedLine == trimmedBlockQuote || trimmedLine == trimmedCodeBlock ||
			trimmedLine == trimmedBlockQuoteDefault

		if isEmpty {
			pendingEmpty = append(pendingEmpty, line)

			return
		}

		if hasColoredReply {
			prevLine := line

			line, replyContextOpen = keepReplyContextColor(line, replyContextOpen, brCfg.ReplyContextColor)
			if line == "" && prevLine != "" {
				return
			}
		}

		for _, pending := range pendingEmpty {
			emitLine(pending)
		}

		pendingEmpty = pendingEmpty[:0]

		emitLine(line)

		hasEmitted = true
	})

	// If the entire message consisted solely of markers (e.g. literal "|" or ">"), don't drop it completely
	if !hasEmitted && len(pendingEmpty) > 0 {
		for _, pending := range pendingEmpty {
			emitLine(pending)
		}
	}

	sendErr := spoofChannelLinesWithPrefixTimeSkipLog(ch, senderPrefix, outLines, cmd, timeTag, &chanMsgLogExcluded)
	if sendErr != nil {
		return false
	}

	if isNewPost && event.MessageID != "" && len(outLines) > 0 {
		u.recordSeenID(event.ChannelID, event.MessageID, true)
	}

	createAt := event.CreateAt
	if createAt <= 0 {
		createAt = time.Now().UnixMilli()
	}

	isDM := event.ChannelType == "D"

	u.afterOutboundFlushForSession(sessionGen, func(err error) {
		if err != nil {
			return
		}

		if isDM || u.hasJoinedChannel(event.ChannelID) {
			if u.hasSharedCfg() && !u.sharedCfg().DisableAutoView {
				u.updateLastViewed(event.ChannelID)
			}

			u.saveLastViewedAt(event.ChannelID, createAt)
		}

		u.updateLastEventTime(event.CreateAt)
	})

	return true
}

func nonNilFileBounds(files []*bridge.File) (int, int) {
	firstIdx, lastIdx := -1, -1

	for i, f := range files {
		if f == nil {
			continue
		}

		if firstIdx == -1 {
			firstIdx = i
		}

		lastIdx = i
	}

	return firstIdx, lastIdx
}

func formatFileDownloadLabel(f *bridge.File, useUnicode bool) string {
	if f == nil {
		return ""
	}

	return utils.FormatFileLabelWithDimensions("file", "📥", f.Name, f.MimeType, f.Width, f.Height, f.Size, useUnicode)
}

func formatFileDownloadText(f *bridge.File) string {
	if f == nil {
		return ""
	}

	label := formatFileDownloadLabel(f, false)
	if f.URL == "" {
		return label
	}

	return label + " (" + f.URL + ")"
}

func formatFileDownloadMessage(f *bridge.File, fc *config.FormatterConfig) string {
	if f == nil {
		return ""
	}

	var (
		linkText, linkURL string
		useUnicode        bool
	)

	if fc != nil {
		linkText = fc.MarkdownLinkText
		linkURL = fc.MarkdownLinkURL
		useUnicode = fc.Unicode
	}

	return utils.FormatLink(formatFileDownloadLabel(f, useUnicode), f.URL, linkText, linkURL)
}

//nolint:funlen,gocognit,gocyclo
func (u *User) handleFileEvent(br bridge.Bridger, sessionGen uint64, event *bridge.FileEvent) bool {
	if br == nil || event == nil || event.Sender == nil {
		return true
	}

	brCfg := br.BridgeConfig()

	seenKey := event.ChannelID
	if event.ChannelType == "D" && seenKey == "" {
		if event.Sender.Me && event.Receiver != nil {
			seenKey = event.Receiver.User
		} else {
			seenKey = event.Sender.User
		}
	}

	if brCfg.HasMessageFilters() && event.MessageID != "" && u.isFilteredMsgID(seenKey, event.MessageID) {
		u.advanceFilteredCursor(sessionGen, event.ChannelID, event.ChannelType == "D", event.CreateAt)

		return true
	}

	debugEnabled := logger.Logger.IsLevelEnabled(logrus.DebugLevel)

	files := event.Files
	if brCfg.HasMessageFilters() {
		nick := sanitizeUserNickFor(br, event.Sender)

		var (
			allFiltered  bool
			resolvedChan string
		)

		files, allFiltered, resolvedChan = u.filterFileEventFiles(br, brCfg, event, nick)
		if allFiltered {
			if debugEnabled && !u.isLogExcludedChannelSender(br, brCfg, event.Sender, event.ChannelType, event.ChannelID) &&
				!u.isLogExcludedFilteredChannel(br, brCfg, event.ChannelType, event.ChannelID, resolvedChan, isSystemSender(event.Sender)) {
				level := u.redactLogLevel()
				logger.Debugf("Filtering file message from %s in %s", u.redactLogUserNick(level, nick), redactLogID(level, event.ChannelID))
			}

			u.advanceFilteredCursor(sessionGen, event.ChannelID, event.ChannelType == "D", event.CreateAt)

			return true
		}
	}

	var (
		ch    Channel
		ghost *User
	)

	if event.ChannelType != "D" {
		ch, ghost = u.getMessageChannelUser(br, event.ChannelID, event.Sender)
		if ch.ID() == "&messages" && brCfg.ShowOnlyJoined {
			u.updateLastEventTimeAfterFlush(sessionGen, event.CreateAt)

			return true
		}
	} else {
		u.restoreDeferredAutoView(event.ChannelID)
	}

	u.recordSeenID(seenKey, event.ParentID, false)
	u.recordSeenID(seenKey, event.MessageID, false)

	timeTag := formatLiveTimeTag(event.CreateAt, "")
	delivered := false

	var sentFileBuf [4]*bridge.File

	sentFiles := sentFileBuf[:0]
	defer func() {
		if event.MessageID != "" && len(sentFiles) > 0 {
			u.recordDeliveredFiles(seenKey, event.MessageID, sentFiles)
		}
	}()

	messagesChanName := ""
	if event.ChannelType != "D" && ch != nil && ch.ID() == "&messages" {
		messagesChanName = u.Srv.Channel(event.ChannelID).String()
	}

	fileLogExcluded := debugEnabled && (u.isLogExcludedSenderFor(br, brCfg, event.Sender, "", ghost) ||
		u.isLogExcludedResolvedChannel(br, brCfg, event.ChannelType, event.ChannelID, ch, messagesChanName, isSystemSender(event.Sender)))

	fc := br.FormatterConfig()

	for _, f := range files {
		if f == nil {
			continue
		}

		if event.MessageID != "" && u.hasDeliveredFile(seenKey, event.MessageID, f) {
			if debugEnabled && !fileLogExcluded {
				level := u.redactLogLevel()

				fileLabel := cmp.Or(f.Name, f.URL)
				if level.Enabled() {
					fileLabel = config.RedactLogPayload(fileLabel)
				}

				logger.Debugf("Skipping duplicate file %q for message %s in %s", fileLabel, redactLogID(level, event.MessageID), redactLogID(level, seenKey))
			}

			continue
		}

		fileMsg := formatFileDownloadMessage(f, fc)

		if brCfg.PrefixContext || brCfg.SuffixContext {
			threadMsgID := u.prefixContextFor(br, event.ChannelID, event.MessageID, event.ParentID, "posted_file", fileLogExcluded)
			fileMsg = u.formatContextMessage("", threadMsgID, fileMsg)
		}

		switch event.ChannelType {
		case "D":
			err := u.msgSpoofDMTimeSkipLog(event.Sender, event.Receiver, fileMsg, timeTag, &fileLogExcluded)
			if err != nil {
				return false
			}
		default:
			from := sanitizeUserNickFor(br, event.Sender)

			var prefix *irc.Prefix

			switch {
			case ch.ID() == "&messages":
				if event.Sender.Me {
					from = u.getNick()
				}

				from = sanitizeIRCPrefixField(from + "/" + messagesChanName)
				prefix = &irc.Prefix{Name: from, User: from, Host: u.Srv.Name()}
			case event.Sender.Me:
				prefix = u.Prefix()
			case ghost != nil:
				prefix = &irc.Prefix{Name: from, User: ghost.getIdent(), Host: ghost.getHost()}
			default:
				prefix = &irc.Prefix{Name: from, User: from, Host: u.Srv.Name()}
			}

			err := spoofChannelWithPrefixTimeSkipLog(ch, prefix, fileMsg, irc.PRIVMSG, timeTag, &fileLogExcluded)
			if err != nil {
				return false
			}
		}

		delivered = true

		if event.MessageID != "" {
			sentFiles = append(sentFiles, f)
		}
	}

	if !delivered {
		return true
	}

	u.recordReceivedFile(event)

	if event.ChannelType == "D" {
		u.maybePushDMTopic(event.ChannelID, u.dmPeerNick(event.Sender, event.Receiver))
	}

	createAt := resolveEventCreateAt(event.CreateAt)

	isDM := event.ChannelType == "D"

	u.afterOutboundFlushForSession(sessionGen, func(err error) {
		if err != nil {
			return
		}

		if isDM || u.hasJoinedChannel(event.ChannelID) {
			if u.hasSharedCfg() && !u.sharedCfg().DisableAutoView {
				u.updateLastViewed(event.ChannelID)
			}

			u.saveLastViewedAt(event.ChannelID, createAt)
		}

		u.updateLastEventTime(event.CreateAt)
	})

	return true
}

func (u *User) recordReceivedFile(event *bridge.FileEvent) {
	if len(event.Files) == 0 || !isTrackableReceivedMsg(event.Sender, event.MessageID, "") {
		return
	}

	targetID := event.ChannelID
	if event.ChannelType == "D" {
		targetID = event.Sender.User
	}

	u.setMsgLastRecv(targetID, event.MessageID, event.ParentID)
}

func (u *User) logSkippedDMChannelCreate(channelID string) {
	if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		logger.Debugf("ACTION_CHANNEL_CREATED skipping %s, it is a DM", redactLogID(u.redactLogLevel(), channelID))
	}
}

func (u *User) handleChannelCreateEvent(br bridge.Bridger, event *bridge.ChannelCreateEvent) {
	if br == nil || event == nil {
		return
	}

	ctx := u.sessionContext()
	name := event.Name

	if name == "" {
		// The event may have been queued while the room became a DM again, whose channel name is not joinable.
		info, err := br.GetChannel(ctx, event.ChannelID)
		if u.isSessionStale(br, ctx) {
			return
		}

		if err == nil && info != nil && info.DM {
			u.logSkippedDMChannelCreate(event.ChannelID)

			return
		}

		name = br.GetChannelName(ctx, event.ChannelID)
		if u.isSessionStale(br, ctx) {
			return
		}
	} else {
		// A name given by the bridge is the one of the transition, which later events of
		// the room, queued before the next transition, are delivered to.
		u.Srv.ChannelWithName(event.ChannelID, name)
	}

	if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		level := u.redactLogLevel()
		logger.Debugf("ACTION_CHANNEL_CREATED syncing channel %s (%s)", redactLogChannel(level, name), redactLogID(level, event.ChannelID))
	}

	err := u.syncChannelFor(ctx, br, event.ChannelID, name)
	if err == nil && u.hasJoinedChannel(event.ChannelID) {
		u.restoreDeferredAutoView(event.ChannelID)
	}
}

func (u *User) handleChannelDeleteEvent(br bridge.Bridger, event *bridge.ChannelDeleteEvent) {
	if event == nil || event.ChannelID == "" {
		return
	}

	ch, exists := u.Srv.HasChannel(event.ChannelID)
	if !exists {
		u.clearChannelStateFor(br, event.ChannelID)
		return
	}

	channelName := ch.String()

	if br != nil {
		if resolved := br.GetChannelName(u.sessionContext(), event.ChannelID); resolved != "" {
			channelName = resolved
		}
	}

	if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		level := u.redactLogLevel()
		if ch.HasUser(u) {
			logger.Debugf("ACTION_CHANNEL_DELETED removing myself from %s (%s)", redactLogChannel(level, channelName), redactLogID(level, event.ChannelID))
		} else {
			logger.Debugf("ACTION_CHANNEL_DELETED not in channel %s (%s)", redactLogChannel(level, channelName), redactLogID(level, event.ChannelID))
		}
	}

	// Atomically part, mark unlinked, evict ghosts, and remove from the server
	// registry so concurrent joins cannot repopulate the deleted channel.
	retireChannel(ch, u, "")

	u.clearChannelStateFor(br, event.ChannelID)
}

func (u *User) collectStaleChannelsForRename(channelID, newIRCChanStr string) ([]Channel, []*User, string) {
	var staleChannels []Channel

	// Match by channel ID: old names cannot be looked up, as the client already
	// holds the new one, and a lookup failure must not select unrelated channels.
	// A channel already named newIRCChanStr is just a display name change.
	u.RLock()

	for ch := range u.channels {
		if (ch.ID() == channelID || ch.ID() == ID(channelID)) && ch.String() != newIRCChanStr {
			staleChannels = append(staleChannels, ch)
		}
	}

	u.RUnlock()

	if len(staleChannels) == 0 {
		return nil, nil, ""
	}

	seenGhosts := make(map[*User]struct{})

	var (
		savedGhosts []*User
		savedTopic  string
	)

	for _, ch := range staleChannels {
		if savedTopic == "" {
			savedTopic = ch.GetTopic()
		}

		for _, member := range ch.Users() {
			if member == u || !member.Ghost {
				continue
			}

			if _, dup := seenGhosts[member]; !dup {
				seenGhosts[member] = struct{}{}
				savedGhosts = append(savedGhosts, member)
			}
		}
	}

	return staleChannels, savedGhosts, savedTopic
}

func (u *User) handleChannelUpdateEvent(e *bridge.ChannelUpdateEvent) {
	if e == nil || e.ChannelID == "" || e.Name == "" {
		return
	}

	newIRCChanStr := "#" + strings.TrimPrefix(e.Name, "#")
	staleChannels, savedGhosts, savedTopic := u.collectStaleChannelsForRename(e.ChannelID, newIRCChanStr)

	// Retire an unjoined cached channel still registered under the old name so
	// subsequent lookups or joins do not stay bound to #oldname.
	if len(staleChannels) == 0 {
		ch, exists := u.Srv.HasChannel(e.ChannelID)
		if !exists {
			ch, exists = u.Srv.HasChannel(ID(e.ChannelID))
		}

		if exists && ch.String() != newIRCChanStr && !ch.HasUser(u) {
			retireChannel(ch, nil, "")
		}

		return
	}

	// Part the stale channels, purge them from our routing map, AND Unlink them!
	// We MUST do this before joining the new one, so the IRC server forgets the old object completely.
	for _, ch := range staleChannels {
		// Atomically part, mark unlinked, evict ghosts, and remove from the server
		// registry before reusing the channel ID under the new name.
		retireChannel(ch, u, fmt.Sprintf("Channel renamed to %s", newIRCChanStr))
	}

	// Create the replacement channel under its new name, restore ghosts before
	// joining u so JOIN + RPL_NAMREPLY carries the full nicklist, then replay the
	// preserved topic after JOIN so the client receives TOPIC on the wire.
	newCh := u.Srv.ChannelWithName(e.ChannelID, newIRCChanStr)
	if len(savedGhosts) > 0 {
		_ = newCh.BatchJoin(savedGhosts)
	}

	_ = newCh.Join(u)

	if savedTopic != "" {
		var topicPrefix Prefixer = u.Srv

		if br := u.currentBridge(); br != nil {
			if svc, ok := u.Srv.HasUser(br.Protocol()); ok && svc != nil {
				topicPrefix = svc
			}
		}

		newCh.Topic(topicPrefix, savedTopic)
	}

	noticeMsg := &irc.Message{
		Prefix:   u.Srv.Prefix(),
		Command:  irc.NOTICE,
		Params:   []string{newIRCChanStr},
		Trailing: fmt.Sprintf("[SERVER NOTICE] You have been joined here because an existing channel was renamed to %s (Display Name: %s).", newIRCChanStr, e.DisplayName),
	}
	_ = u.Encode(noticeMsg)
}

func (u *User) handleUserUpdateEvent(event *bridge.UserUpdateEvent) {
	if event == nil {
		return
	}

	u.updateUserFromInfo(event.User)
}

func (u *User) handleStatusChangeEvent(event *bridge.StatusChangeEvent) {
	u.handleStatusChangeEventFor(u.currentBridge(), event)
}

func (u *User) handleStatusChangeEventFor(br bridge.Bridger, event *bridge.StatusChangeEvent) {
	if br == nil || event == nil {
		return
	}

	if me := br.GetMe(); me != nil && event.UserID == me.User {
		u.handleSelfStatusChangeEventFor(br, event)

		return
	}

	if event.Status != statusOnline {
		return
	}

	other, ok := u.Srv.HasUserID(event.UserID)
	if !ok {
		return
	}

	// If the user has no custom status, their effective status is strictly online.
	if !br.HasCustomStatus(event.UserID) {
		other.ResetAwayNotified()
	}
}

func (u *User) handleSelfStatusNoSync(br bridge.Bridger, userID, status string, refreshes bool) {
	if refreshes && status == statusAway && !u.away.Load() && u.antiIdleInterval() > 0 {
		u.wakeAntiIdle()
	}

	if classifySelfStatus(status) == selfStatusOnline && !br.HasCustomStatus(userID) {
		u.ResetAwayNotified()
	}
}

func (u *User) handleSelfStatusChangeEvent(event *bridge.StatusChangeEvent) {
	u.handleSelfStatusChangeEventFor(u.currentBridge(), event)
}

func (u *User) handleSelfStatusChangeEventFor(br bridge.Bridger, event *bridge.StatusChangeEvent) {
	if br == nil {
		return
	}

	status := baseStatus(event.Status)
	syncAway := u.cfg.Current().SyncAwayStatus

	// When SyncAwayStatus is disabled on a bridge that recovers from automatic
	// idle away (ActivityRefresher or ConnectPresenceSetter), do not record
	// remote "away" as non-online so automatic server/client idle timeouts do
	// not lock out anti-idle. Resetting to unknown clears any prior
	// dnd/offline suppression. Other bridges still record "away" so
	// SetStatus("online") does not override a manually set away status.
	recovers := recoversRemoteAway(br)
	if syncAway || !recovers || status != statusAway {
		u.setSelfStatus(status)
	} else {
		u.setSelfStatus("")
	}

	if !syncAway {
		// Only wake anti-idle immediately for ActivityRefresher bridges
		// (e.g. Mattermost). On ConnectPresenceSetter bridges (e.g. Matrix),
		// another idle client polling /sync?set_presence=unavailable every
		// ~30s would otherwise ping-pong with reactive wakes and spam notices;
		// leaving selfStatus unknown above lets periodic AntiIdle refresh on
		// its normal schedule instead.
		_, refreshes := br.(bridge.ActivityRefresher)
		u.handleSelfStatusNoSync(br, event.UserID, status, refreshes)

		return
	}

	switch status {
	case statusOnline, statusActive, statusAvailable:
		if u.away.Load() {
			logger.Debug("setting myself online")
			u.away.Store(false)
			u.Srv.EncodeMessage(u, irc.RPL_UNAWAY, []string{u.getNick()}, "You are no longer marked as being away") //nolint:errcheck

			if !br.HasCustomStatus(event.UserID) {
				u.ResetAwayNotified()
			}
		}
	// Ignore `offline` status changes to prevent bouncing between being marked away and not.
	case statusOffline:
		if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
			logStatus := event.Status
			if u.redactMessageLogs() {
				logStatus = redactStatusForLog(event.Status)
			}

			logger.Tracef("doing nothing as status %s", logStatus)
		}
	default:
		if !u.away.Load() {
			logger.Debug("setting myself away")
			u.away.Store(true)
			u.Srv.EncodeMessage(u, irc.RPL_NOWAWAY, []string{u.getNick()}, "You have been marked as being away") //nolint:errcheck
		}
	}
}

//nolint:funlen
func (u *User) handleReactionEvent(br bridge.Bridger, sessionGen uint64, event any) bool {
	if br == nil {
		return true
	}

	var (
		text, channelID, messageID, parentID, channelType, reaction string
		receiver, sender                                            *bridge.UserInfo
	)

	message := ""

	switch e := event.(type) {
	case *bridge.ReactionAddEvent:
		message = e.Message
		text = "added reaction: "
		channelID = e.ChannelID
		messageID = e.MessageID
		receiver = e.Receiver
		sender = e.Sender
		channelType = e.ChannelType
		reaction = e.Reaction
		parentID = e.ParentID
	case *bridge.ReactionRemoveEvent:
		message = e.Message
		text = "removed reaction: "
		channelID = e.ChannelID
		messageID = e.MessageID
		receiver = e.Receiver
		sender = e.Sender
		channelType = e.ChannelType
		reaction = e.Reaction
		parentID = e.ParentID
	}

	if _, isAdd := event.(*bridge.ReactionAddEvent); isAdd && sender != nil && sender.Me && channelType != "D" {
		u.addRepliedThreadFor(br, channelID, threadOrMsgID(parentID, messageID))
	}

	if u.hasSharedCfg() && u.sharedCfg().HideReactions {
		u.logHiddenReaction(br, sender, channelType, channelID, text, reaction)

		if channelType == "D" || u.hasJoinedChannel(channelID) {
			u.saveLastViewedAfterFlush(sessionGen, channelID)
		}

		return true
	}

	fc := br.FormatterConfig()
	if !fc.DisableEmoji {
		if reactionEmoji, ok := utils.EmojiFromAlias(reaction, fc.CustomEmoji); ok {
			reaction = reactionEmoji
		}
	}

	if channelType == "D" {
		e := &bridge.DirectMessageEvent{
			Text:      "\x1d" + text + reaction + "\x1d" + message,
			ChannelID: channelID,
			Receiver:  receiver,
			Sender:    sender,
			MessageID: messageID,
			Event:     eventReaction,
			ParentID:  parentID,
		}

		return u.handleDirectMessageEvent(br, sessionGen, e)
	}

	e := &bridge.ChannelMessageEvent{
		Text:        "\x1d" + text + reaction + "\x1d" + message,
		ChannelID:   channelID,
		ChannelType: channelType,
		Sender:      sender,
		MessageID:   messageID,
		Event:       eventReaction,
		ParentID:    parentID,
	}

	return u.handleChannelMessageEvent(br, sessionGen, e)
}

func (u *User) CreateUserFromInfo(info *bridge.UserInfo) *User {
	return u.createUserFromInfo(info)
}

func (u *User) CreateUsersFromInfo(info []*bridge.UserInfo) []*User {
	users := make([]*User, 0, len(info))

	var (
		newGhosts   []*User
		createdByID map[string]*User
	)

	uUser := u.getUser()

	for _, userinfo := range info {
		if userinfo == nil || userinfo.Me || (uUser != "" && userinfo.User == uUser) {
			continue
		}

		// Force Ghost flag so the server knows this is not a real user,
		// allowing channels to safely close when real users leave.
		userinfo.Ghost = true

		if ghost, ok := u.Srv.HasUserID(userinfo.User); ok {
			if ghost != u {
				// Do not overwrite existing ghost.UserInfo!
				// Existing ghosts are already functional. Overwriting them
				// risks injecting pointers from temporary connections.
				users = append(users, ghost)
			}

			continue
		}

		idKey := ID(userinfo.User)
		if ghost, ok := createdByID[idKey]; ok {
			users = append(users, ghost)
			continue
		}

		ghost := NewUser(nil)
		ghost.UserInfo = userinfo

		if ghost.Nick == "" {
			ghost.Nick = ghost.Username
		}

		ghost.Nick = u.sanitizeUserNick(ghost.UserInfo)

		if createdByID == nil {
			createdByID = make(map[string]*User, len(info)-len(users))
		}

		createdByID[idKey] = ghost
		newGhosts = append(newGhosts, ghost)
		users = append(users, ghost)
	}

	if len(newGhosts) > 0 {
		users = u.commitBatchGhosts(users, newGhosts)
	}

	return users
}

func (u *User) commitBatchGhosts(users, newGhosts []*User) []*User {
	srv, ok := u.Srv.(*server)
	if !ok {
		u.Srv.BatchAdd(newGhosts)

		return users
	}

	replaced := srv.batchAddOrGet(newGhosts)
	if len(replaced) == 0 {
		return users
	}

	dst := 0

	for _, usr := range users {
		if canonical, wasReplaced := replaced[usr]; wasReplaced {
			usr = canonical
		}

		if usr == u {
			continue
		}

		users[dst] = usr
		dst++
	}

	return users[:dst]
}

func (u *User) resolveUsersByIDs(ctx context.Context, br bridge.Bridger, ids []string) []*User {
	if len(ids) == 0 {
		return nil
	}

	users := make([]*User, 0, len(ids))

	var missingIDs []string

	uUser := u.getUser()

	for _, uid := range ids {
		if uid == "" || (uUser != "" && uid == uUser) {
			continue
		}

		if ghost, ok := u.Srv.HasUserID(uid); ok {
			if ghost != u {
				users = append(users, ghost)
			}

			continue
		}

		missingIDs = append(missingIDs, uid)
	}

	if len(missingIDs) == 0 {
		return users
	}

	return append(users, u.resolveMissingUserIDs(ctx, br, missingIDs)...)
}

func (u *User) resolveMissingUserIDs(ctx context.Context, br bridge.Bridger, missingIDs []string) []*User {
	missingInfos := make([]*bridge.UserInfo, 0, len(missingIDs))
	seen := make(map[string]struct{}, len(missingIDs))

	for _, uid := range missingIDs {
		if (ctx != nil && ctx.Err() != nil) || u.currentBridge() != br {
			return nil
		}

		idKey := strings.ToLower(uid)
		if _, dup := seen[idKey]; dup {
			continue
		}

		seen[idKey] = struct{}{}

		info := br.GetUser(ctx, uid)
		if info == nil || info.User == "" {
			continue
		}

		missingInfos = append(missingInfos, info)
	}

	if len(missingInfos) == 0 {
		return nil
	}

	return u.CreateUsersFromInfo(missingInfos)
}

func (u *User) resolveAllUsers(ctx context.Context, br bridge.Bridger) []*User {
	if getter, ok := br.(bridge.UserIDsGetter); ok {
		return u.resolveUsersByIDs(ctx, br, getter.GetUserIDs())
	}

	return u.CreateUsersFromInfo(br.GetUsers())
}

func (u *User) resolveChannelUsers(ctx context.Context, br bridge.Bridger, channelID string) ([]*User, error) {
	if getter, ok := br.(bridge.ChannelUserIDsGetter); ok {
		ids, err := getter.GetChannelUserIDs(ctx, channelID)
		if err != nil {
			return nil, err
		}

		if ctx.Err() != nil || u.currentBridge() != br {
			return nil, context.Canceled
		}

		batchUsers := u.resolveUsersByIDs(ctx, br, ids)
		if ctx.Err() != nil || u.currentBridge() != br {
			return nil, context.Canceled
		}

		return batchUsers, nil
	}

	members, err := br.GetChannelUsers(ctx, channelID)
	if err != nil {
		return nil, err
	}

	if ctx.Err() != nil || u.currentBridge() != br {
		return nil, context.Canceled
	}

	return u.CreateUsersFromInfo(members), nil
}

func (u *User) applyGhostUpdate(ghost *User, info *bridge.UserInfo) *User {
	if ghost == u {
		if len(info.MentionKeys) > 0 {
			u.setMentionKeys(info.MentionKeys)
		}

		u.updateProfileFromInfo(info)

		return u
	}

	if ghost.getHost() == serviceName {
		return ghost
	}

	newNick := u.sanitizeUserNick(info)
	if ghost.getNick() != newNick && ghost.UserInfo != nil {
		if oldPrefix, ok := trySetGhostNick(u.Srv, u, ghost, newNick); ok {
			changeMsg := &irc.Message{
				Prefix:  oldPrefix,
				Command: irc.NICK,
				Params:  []string{newNick},
			}

			br := u.currentBridgeLockFree()
			skipLog := br != nil && logger.Logger.IsLevelEnabled(logrus.DebugLevel) &&
				(u.isLogExcludedSenderFor(br, br.BridgeConfig(), info, newNick, ghost) || u.isLogExcludedOutbound(changeMsg))
			_ = u.encodeSingle(changeMsg, skipLog)
		}
	}

	ghost.updateProfileFromInfo(info)

	// Do not overwrite existing ghost.UserInfo
	return ghost
}

func (u *User) updateUserFromInfo(info *bridge.UserInfo) *User {
	if info == nil {
		return nil
	}

	uUser := u.getUser()
	if info.Me || (uUser != "" && info.User == uUser) {
		if len(info.MentionKeys) > 0 {
			u.setMentionKeys(info.MentionKeys)
		}

		u.updateProfileFromInfo(info)

		return u
	}

	info.Ghost = true

	if ghost, ok := u.Srv.HasUserID(info.User); ok {
		return u.applyGhostUpdate(ghost, info)
	}

	ghost := NewUser(nil)
	ghost.UserInfo = info
	ghost.Nick = u.sanitizeUserNick(info)

	if srv, ok := u.Srv.(*server); ok {
		canonical := srv.addOrGetGhost(ghost)
		if canonical != ghost {
			return u.applyGhostUpdate(canonical, info)
		}

		return canonical
	}

	u.Srv.Add(ghost)

	return ghost
}

func (u *User) createUserFromInfo(info *bridge.UserInfo) *User {
	if info == nil {
		return nil
	}

	uUser := u.getUser()
	if info.Me || (uUser != "" && info.User == uUser) {
		return u
	}

	info.Ghost = true

	if ghost, ok := u.Srv.HasUserID(info.User); ok {
		return ghost
	}

	// Use nil to avoid anchoring the TCP connection
	ghost := NewUser(nil)
	ghost.UserInfo = info

	if info.Host != serviceName {
		ghost.Nick = u.sanitizeUserNick(info)
	}

	if srv, ok := u.Srv.(*server); ok {
		return srv.addOrGetGhost(ghost)
	}

	u.Srv.Add(ghost)

	return ghost
}

func (u *User) addUsersToChannel(users []*User, channel string, channelID string) {
	if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
		logger.Tracef("adding %d to %s", len(users), redactLogChannel(u.redactLogLevel(), channel))
	}

	for range 2 {
		ch := u.Srv.Channel(channelID)
		if !errors.Is(ch.BatchJoin(users), errChannelUnlinked) {
			return
		}
	}
}

func (u *User) syncUsersChannel() {
	br := u.currentBridge()
	ctx := u.sessionContext()

	if br == nil || ctx == nil || ctx.Err() != nil {
		return
	}

	users := u.resolveAllUsers(ctx, br)
	if u.currentBridge() != br || ctx.Err() != nil {
		return
	}

	if len(users) > 0 {
		u.addUsersToChannel(users, "&users", "&users")
	}

	if !u.initialSyncDone.Load() {
		return
	}

	if loader, ok := br.(bridge.AsyncUserLoader); ok {
		if !loader.UsersReady() {
			return
		}

		if u.channelsBackfilled.CompareAndSwap(false, true) {
			u.startSyncTask(br, func(syncCtx context.Context) {
				u.backfillAndJoinUsers(syncCtx, br)
			})
		}

		return
	}

	u.joinUsersChannelWithUsers(ctx, br, users)
}

func (u *User) finishInitialUsersSync(ctx context.Context, br bridge.Bridger, preloadedUsers []*User, preloadedCount int) {
	if _, isAsync := br.(bridge.AsyncUserLoader); !isAsync && preloadedCount > 0 && len(preloadedUsers) > 0 && br.GetUserCount() == preloadedCount {
		u.joinUsersChannelWithUsers(ctx, br, preloadedUsers)

		return
	}

	u.syncUsersChannel() //nolint:contextcheck
}

func (u *User) backfillAndJoinUsers(ctx context.Context, br bridge.Bridger) {
	u.backfillJoinedChannelUsers(ctx, br)
	u.joinUsersChannel(ctx, br)
}

func (u *User) joinUsersChannel(ctx context.Context, br bridge.Bridger) {
	if u.currentBridge() != br || ctx == nil || ctx.Err() != nil {
		return
	}

	users := u.resolveAllUsers(ctx, br)
	if u.currentBridge() != br || ctx.Err() != nil {
		return
	}

	if len(users) > 0 {
		u.addUsersToChannel(users, "&users", "&users")
	}

	u.joinUsersChannelWithUsers(ctx, br, users)
}

func (u *User) joinUsersChannelWithUsers(ctx context.Context, br bridge.Bridger, users []*User) {
	if u.currentBridge() != br || ctx == nil || ctx.Err() != nil {
		return
	}

	ch := u.Srv.Channel("&users")
	if (len(users) > 0 || ch.Len() > 0) && !ch.HasUser(u) {
		_ = ch.Join(u)

		count := br.GetUserCount()
		if count == 0 {
			count = len(users)
		}

		if count > 0 {
			var duration time.Duration
			if start := u.userLoadStart.Swap(nil); start != nil {
				duration = time.Since(*start)
				u.recordUsersLoadDuration(br, duration)
			}

			u.sendServerNotice(formatUsersLoadedNotice(br, count, duration))
		}
	}

	u.usersLoadDone.Store(true)
	u.flushPendingInitialStatus(br)
}

func formatUsersLoadedNotice(br bridge.Bridger, count int, duration time.Duration) string {
	var msg string

	if loader, ok := br.(bridge.PartialUserLoader); ok {
		if partial, serverTotal := loader.UsersPartial(); partial {
			if serverTotal > count {
				msg = fmt.Sprintf("loaded %d of %d users (partial; additional users loaded on demand)", count, serverTotal)
			} else {
				msg = fmt.Sprintf("loaded %d users (partial; additional users loaded on demand)", count)
			}
		}
	}

	if msg == "" {
		msg = fmt.Sprintf("loaded %d users", count)
	}

	if duration > 0 {
		return fmt.Sprintf("%s (took %.2fs)", msg, duration.Seconds())
	}

	return msg
}

func (u *User) backfillJoinedChannelUsers(ctx context.Context, br bridge.Bridger) {
	for _, ch := range u.Channels() {
		if ctx == nil || ctx.Err() != nil || u.currentBridge() != br {
			return
		}

		id := ch.ID()
		if id == "" || strings.HasPrefix(id, "&") {
			continue
		}

		batchUsers, err := u.resolveChannelUsers(ctx, br, id)
		if err != nil {
			if ctx.Err() != nil || u.currentBridge() != br {
				return
			}

			continue
		}

		if len(batchUsers) > 0 {
			u.addUsersToChannel(batchUsers, "&users", "&users")
			u.addUsersToChannel(batchUsers, ch.String(), id)
		}
	}
}

func (u *User) resetLoginReady() {
	u.eventLoopMutex.Lock()
	u.loginReady.Store(false)

	if u.loginReadyCh != nil {
		close(u.loginReadyCh)
	}

	u.loginReadyCh = make(chan struct{})
	u.eventLoopMutex.Unlock()
}

func (u *User) clearLoginReady() {
	u.eventLoopMutex.Lock()
	u.loginReady.Store(false)

	if u.loginReadyCh != nil {
		close(u.loginReadyCh)
		u.loginReadyCh = nil
	}

	u.eventLoopMutex.Unlock()
}

func (u *User) markLoginReady() {
	u.eventLoopMutex.Lock()
	u.loginReady.Store(true)

	if u.loginReadyCh != nil {
		close(u.loginReadyCh)
		u.loginReadyCh = nil
	}

	u.eventLoopMutex.Unlock()
}

func (u *User) isBridgeSessionCurrent(bridgeGen uint64) bool {
	if bridgeGen == 0 {
		return true
	}

	u.eventLoopMutex.Lock()
	current := u.bridgeSessionGen == bridgeGen && !u.sessionStopping && (u.sessionCtx == nil || u.sessionCtx.Err() == nil)
	u.eventLoopMutex.Unlock()

	return current
}

func (u *User) waitForLoginReady() (bridge.Bridger, bool) {
	return u.waitForLoginReadyFor(0)
}

func (u *User) pollLoginReadyFor(bridgeGen uint64, trackedWg **sync.WaitGroup) (bridge.Bridger, <-chan struct{}, bool) {
	u.eventLoopMutex.Lock()
	defer u.eventLoopMutex.Unlock()

	if bridgeGen != 0 && u.bridgeSessionGen != bridgeGen {
		return nil, nil, false
	}

	if u.br != nil && u.loginReady.Load() {
		return u.br, nil, true
	}

	if u.sessionStopping || (u.sessionCtx != nil && u.sessionCtx.Err() != nil) {
		return nil, nil, false
	}

	if *trackedWg == nil && u.sessionWg != nil {
		u.sessionWg.Add(1)
		*trackedWg = u.sessionWg
	}

	if u.loginReadyCh == nil {
		u.loginReadyCh = make(chan struct{})
	}

	return nil, u.loginReadyCh, true
}

func (u *User) waitForLoginReadyFor(bridgeGen uint64) (bridge.Bridger, bool) {
	ctx := u.sessionContext()

	var trackedWg *sync.WaitGroup

	defer func() {
		if trackedWg != nil {
			trackedWg.Done()
		}
	}()

	for {
		if ctx != nil && ctx.Err() != nil {
			return nil, false
		}

		br, readyCh, ok := u.pollLoginReadyFor(bridgeGen, &trackedWg)
		if !ok || br != nil {
			return br, ok
		}

		logger.Debug("bridge not ready yet, waiting for login")

		if ctx == nil {
			<-readyCh

			continue
		}

		select {
		case <-readyCh:
		case <-ctx.Done():
			return nil, false
		}
	}
}

func (u *User) channelSyncName(ctx context.Context, br bridge.Bridger, brchannel *bridge.ChannelInfo, isGM bool) string {
	channelName := brchannel.Name
	if isGM {
		if name := br.GetChannelName(ctx, brchannel.ID); name != "" {
			channelName = strings.TrimPrefix(name, "#")
		}

		return channelName
	}

	var meTeamID string
	if me := br.GetMe(); me != nil {
		meTeamID = me.TeamID
	}

	if brchannel.TeamID != "" && (brchannel.TeamID != meTeamID || (br.Protocol() == serviceMattermost && u.cfg.Mattermost().PrefixMainTeam)) {
		return br.GetTeamName(ctx, brchannel.TeamID) + "/" + brchannel.Name
	}

	return channelName
}

func (u *User) isChannelSyncWhitelisted(br bridge.Bridger, brchannel *bridge.ChannelInfo, channelName string) (bool, bool) {
	lje := u.sharedCfgFor(br).LazyJoinExclude
	isConfigWhitelisted := len(lje) > 0 && (u.stringInRegexp(channelName, lje) || u.stringInRegexp("#"+channelName, lje))

	isRequested := u.isRequestedChannel(channelName)
	if !isRequested && channelName != brchannel.Name {
		isRequested = u.isRequestedChannel(brchannel.Name)
	}

	isWhitelisted := isConfigWhitelisted || isRequested

	jo := br.BridgeConfig().JoinOnly
	ji := br.BridgeConfig().JoinInclude

	var isJoinListMatched bool
	if len(jo) > 0 {
		isJoinListMatched = u.stringInRegexp(channelName, jo) || u.stringInRegexp("#"+channelName, jo)
	} else if len(ji) > 0 {
		isJoinListMatched = u.stringInRegexp(channelName, ji) || u.stringInRegexp("#"+channelName, ji)
	}

	return isWhitelisted, isJoinListMatched
}

func (u *User) addUsersToChannels() {
	u.addUsersToChannelsFor(0)
}

//nolint:funlen,gocognit,gocyclo
func (u *User) addUsersToChannelsFor(bridgeGen uint64) {
	// Wait until the bridge is published and login OK has been sent.
	syncBr, ok := u.waitForLoginReadyFor(bridgeGen)
	if !ok || syncBr == nil {
		return
	}

	syncCtx, doneSync, ok := u.enterSyncTask(syncBr)
	if !ok {
		return
	}

	handedOff := false

	defer func() {
		if !handedOff {
			doneSync()
		}
	}()

	if !u.isBridgeSessionCurrent(bridgeGen) {
		return
	}

	// Strip monotonic clock so time.Since(u.lastSync) includes system sleep/suspend time.
	syncStartTime := time.Now().Round(0)
	syncThresh := u.sharedCfgFor(syncBr).HeavySyncThreshold

	if syncThresh <= 0 {
		syncThresh = 15 * time.Minute
	}

	u.eventLoopMutex.Lock()
	lastSyncThreshold := u.lastSync
	isReconnect := u.eventLoopStarted
	isHeavySync := !u.eventLoopStarted || time.Since(u.lastSync.Round(0)) > syncThresh
	u.eventLoopMutex.Unlock()

	ellipsis := "..."
	if syncBr.FormatterConfig().Unicode {
		ellipsis = "…"
	}

	withinGrace := u.handleBridgeReconnectFromSync() && isReconnect
	hasChannelSync := syncBr.Protocol() != serviceMastodon

	// Announce if this is initial login OR a long-offline reconnect (skip for Mastodon,
	// which only joins #mastodon and has no channel list or history replay).
	if hasChannelSync && isHeavySync && !withinGrace {
		logger.Info("starting channel synchronization and history replays")
		u.sendServerNotice(fmt.Sprintf("starting channel synchronization and history replays%s (this could be a while)%s", ellipsis, ellipsis))
	}

	globalSince := u.getGlobalLastEventTime()
	if globalSince > 0 {
		logger.Infof("Loaded global last event timestamp for %s: %s", u.currentProtocol(), time.UnixMilli(globalSince).Format("2006-01-02 15:04:05"))
		u.updateLastEventTime(globalSince)
	}

	srv := u.Srv
	throttle := time.NewTicker(time.Millisecond * 8)

	logger.Trace("in addUsersToChannels")
	// Pre-populate already cached users silently; joining &users is deferred until
	// initial channel synchronization, history replay, and any async user prefetch complete.
	initialUserCount := syncBr.GetUserCount()
	users := u.resolveAllUsers(syncCtx, syncBr)

	if len(users) > 0 {
		u.addUsersToChannel(users, "&users", "&users")
	}

	if syncBr.Protocol() == serviceMastodon {
		ch := srv.Channel(serviceMastodon)
		ch.Join(u) //nolint:errcheck
	}

	// Fetch, filter, and sort the channels alphabetically
	var (
		joinChannels []*bridge.ChannelInfo
		stats        syncStats
	)

	for _, brchannel := range syncBr.GetChannels() {
		lastPost := time.UnixMilli(brchannel.LastPostAt)

		isAnyDM := u.isAnyDMChannel(syncBr, brchannel)
		if isAnyDM {
			stats.totalDMs++
		} else {
			stats.totalChannels++
		}

		if isAnyDM && !syncBr.BridgeConfig().JoinDM { //nolint:nestif
			isDM := syncBr.IsDMChannelName(brchannel.Name)
			isGM := !isDM && brchannel.DM

			keepChannel := u.hasReplayFailure(brchannel.ID) || u.hasJoinedChannel(brchannel.ID)
			if !keepChannel && isGM {
				chName := u.channelSyncName(syncCtx, syncBr, brchannel, true)
				isWhitelisted, isJoinListMatched := u.isChannelSyncWhitelisted(syncBr, brchannel, chName)
				keepChannel = isWhitelisted || isJoinListMatched
			}

			if !keepChannel {
				// Non-whitelisted group DMs are skipped when JoinDM is disabled;
				// skip them here so we do not create a replay gate only for workers to drop them.
				if isGM {
					stats.skippedDormant.Add(1)

					continue
				}

				// Skip channels with no activity or older than 1 year (~365 days)
				if brchannel.LastPostAt == 0 || time.Since(lastPost) > 365*24*time.Hour {
					stats.skippedDormant.Add(1)

					continue
				}

				threshold := lastSyncThreshold
				if threshold.IsZero() {
					dmThresh := cmp.Or(u.sharedCfgFor(syncBr).DefaultDMOfflineThreshold, 24*time.Hour)

					threshold = time.Now().Add(-dmThresh)
				}

				// If the channel has been dormant since before our threshold, safely skip it
				if lastPost.Before(threshold) {
					if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
						logger.Tracef("Skipping dormant %s (LastPost: %v, Threshold: %v)", u.formatCachedChannelDesc(syncBr, brchannel), lastPost, threshold)
					} else if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
						logger.Debugf("Skipping dormant %s (LastPost: %v)", u.formatCachedChannelDesc(syncBr, brchannel), lastPost)
					}

					stats.skippedDormant.Add(1)

					continue
				}
			}

			if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
				logger.Tracef("SmartJoin: Joining %s due to recent offline activity (LastPost: %v)", u.formatChannelDesc(syncCtx, syncBr, brchannel), lastPost)
			} else if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
				logger.Debugf("SmartJoin: Joining %s due to recent offline activity (LastPost: %v)", u.formatChannelDesc(syncCtx, syncBr, brchannel), lastPost)
			}
		}

		// If the channel is explicitly excluded in matterircd.toml, drop it now.
		if !isAnyDM && !u.mayJoinFor(syncBr, brchannel.ID) {
			if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
				logger.Debugf("Skipping channel %s due to JoinExclude/JoinOnly configuration (LastPost: %v)", redactLogChannel(u.redactLogLevel(), brchannel.Name), lastPost)
			}

			stats.skippedExclude.Add(1)

			continue
		}

		joinChannels = append(joinChannels, brchannel)
	}

	sort.Slice(joinChannels, func(i, j int) bool {
		return strings.ToLower(joinChannels[i].Name) < strings.ToLower(joinChannels[j].Name)
	})

	channels := make(chan *bridge.ChannelInfo, len(joinChannels))
	replayGen := u.markPendingReplay(joinChannels)

	// Start the event loop before releasing doneSync to the worker goroutine so
	// stopSyncWorkers cannot return before u.eventLoopStop/u.eventLoopDone are published.
	u.eventLoopMutex.Lock()
	if u.sessionStopping || u.br != syncBr || syncCtx.Err() != nil || u.ctx.Err() != nil {
		u.eventLoopMutex.Unlock()

		for _, brchannel := range joinChannels {
			u.finishPendingReplay(replayGen, brchannel.ID, false, 0, nil)
		}

		throttle.Stop()

		return
	}

	if !u.eventLoopStarted {
		u.eventLoopStarted = true

		ctx, stop := context.WithCancel(syncCtx)
		done := make(chan struct{})
		u.eventLoopStop, u.eventLoopDone = stop, done
		br := u.br

		// we did all the initialization, now listen for events
		go func(eventChan <-chan *bridge.Event) {
			var wg sync.WaitGroup

			defer close(done)
			defer stop()

			wg.Go(func() {
				u.runAntiIdle(ctx, br)
			})

			u.handleEventChanFor(ctx, br, eventChan)
			stop()
			wg.Wait()
		}(u.eventChan)
	}
	u.eventLoopMutex.Unlock()

	handedOff = true

	go func() {
		defer doneSync()

		var wg sync.WaitGroup

		// Use 4 workers instead of the previous 10 to preserve alphabetical pacing
		for i := range 4 {
			// Extract the current prefix (e.g., "matterircd"
			currentPrefix := ""
			if p, ok := logger.Data["prefix"].(string); ok {
				currentPrefix = p + ": "
			}

			// Create a new logger instance for this specific worker
			workerLogger := logger.WithField("prefix", fmt.Sprintf("%saddUserToChannelWorker%d", currentPrefix, i))

			wg.Go(func() {
				u.addUserToChannelWorkerWithMode(syncCtx, syncBr, channels, throttle, workerLogger, isReconnect, &stats, replayGen)
			})
		}

		// Feed the sorted channels into the queue
		for _, brchannel := range joinChannels {
			if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
				logger.Debugf("Adding channel %s", formatChannelInfoForLog(u.redactLogLevel(), brchannel))
			}

			channels <- brchannel
		}

		close(channels)

		wg.Wait()
		throttle.Stop()

		for brchannel := range channels {
			u.finishPendingReplay(replayGen, brchannel.ID, false, 0, nil)
		}

		if syncCtx.Err() != nil || u.currentBridge() != syncBr {
			return
		}

		// Now that every worker has successfully finished syncing, move the watermark forward.
		u.eventLoopMutex.Lock()
		if syncStartTime.After(u.lastSync) {
			u.lastSync = syncStartTime
		}
		u.eventLoopMutex.Unlock()

		// Announce completion on heavy syncs or whenever messages were replayed
		// (skipping the IRC notice on empty grace-window reconnects and on Mastodon).
		replayedMsgs := stats.replayedMessages.Load()

		if hasChannelSync {
			duration := time.Since(syncStartTime)
			u.recordChannelSync(syncBr, &stats, duration, replayedMsgs)

			if isHeavySync || replayedMsgs > 0 {
				summary := formatSyncSummary(&stats, duration)
				logger.Info(summary)

				if !withinGrace || replayedMsgs > 0 {
					u.sendServerNotice(summary + ".")
				}
			}
		}

		// Initial channel sync and history replay are complete; join &messages, then
		// populate and join &users (unless an AsyncUserLoader bridge is still
		// prefetching users in the background).
		u.ensureMessagesChannel()
		u.initialSyncDone.Store(true)
		u.finishInitialUsersSync(syncCtx, syncBr, users, initialUserCount)
	}()
}

//nolint:funlen,gocognit,gocyclo
func (u *User) createSpoof(ctx context.Context, br bridge.Bridger, mmchannel *bridge.ChannelInfo) (func(nick, msg, timeTag string, skipLog bool, ircCmd ...string) error, string) {
	isDM := br != nil && br.IsDMChannelName(mmchannel.Name)

	var (
		channelTarget string
		otherNick     string
	)

	// Resolve the other participant's IRC nick for DMs
	if isDM {
		dmUser := br.GetDMUser(ctx, mmchannel.Name)
		if dmUser != nil && dmUser.Me {
			otherNick = u.getNick()
		} else if dmUser != nil {
			otherNick = u.createUserFromInfo(dmUser).getNick()
		}
	} else {
		channelTarget = u.Srv.Channel(mmchannel.ID).String()
	}

	prefixes := make(map[string]*irc.Prefix)

	return func(nick, msg, timeTag string, skipLog bool, ircCmd ...string) error {
		target := channelTarget
		myNick := u.getNick()

		if isDM {
			if nick == myNick && otherNick != "" {
				target = otherNick
			} else {
				target = myNick
			}
		} else {
			ch, ok := u.Srv.HasChannel(target)
			if !ok || !ch.HasUser(u) {
				return nil
			}
		}

		prefix, ok := prefixes[nick]
		if !ok {
			if nick == myNick {
				prefix = u.Prefix()
			} else if usr, okUser := u.Srv.HasUser(nick); okUser {
				prefix = usr.Prefix()
			} else {
				prefix = &irc.Prefix{Name: nick, User: nick, Host: u.Srv.Name()}
			}

			prefixes[nick] = prefix
		}

		cmd := irc.PRIVMSG
		if len(ircCmd) > 0 && ircCmd[0] != "" {
			cmd = ircCmd[0]
		}

		isAction := strings.HasPrefix(msg, "\x01ACTION ") && strings.HasSuffix(msg, "\x01")
		hardLineSplit := u.cfg.Current().HardLineSplit

		wrapLimit := u.maxLineLength()
		if hardLineSplit && wrapLimit > 0 {
			wrapLimit = max(min(wrapLimit, wireTextBudget(prefix, cmd, target, wrapLimit)), 1)
		}

		if isAction {
			msg = msg[8 : len(msg)-1]
			if wrapLimit > 0 {
				wrapLimit = max(wrapLimit-len("\x01ACTION \x01"), 1)
			}
		}

		for line := range strings.SplitSeq(wrapWireLine(msg, wrapLimit, hardLineSplit), "\n") {
			line = strings.TrimSuffix(line, "\r")
			if isAction {
				line = "\x01ACTION " + line + "\x01"
			}

			lineCmd := cmd
			msgPrefix := prefix

			if timeTag != "" {
				lineCmd = buildServerTimeCommand(timeTag, prefix, lineCmd)
				msgPrefix = nil
			}

			err := u.encodeSingle(&irc.Message{
				Prefix:        msgPrefix,
				Command:       lineCmd,
				Params:        []string{target},
				Trailing:      line,
				EmptyTrailing: true,
			}, skipLog)
			if err != nil {
				return err
			}
		}

		return nil
	}, otherNick
}

const (
	replayStrategyHybrid       = "hybrid"
	replayStrategySaved        = "saved"
	replayStrategyServer       = "server"
	replaySourceCutoffFallback = "cutoff-fallback"
)

func normalizeReplayStrategy(strategy string) string {
	if strategy == "" {
		return replayStrategyHybrid
	}

	switch strategy {
	case "saved+server", "server+saved", "stored+server", "server+stored":
		return replayStrategyHybrid
	case "stored":
		return replayStrategySaved
	case "server-only":
		return replayStrategyServer
	default:
		return strategy
	}
}

func readSavedSinceFromBuckets(primary, legacy *bolt.Bucket, channelID string) (int64, bool) {
	var v []byte
	if primary != nil {
		v = primary.Get([]byte(channelID))
	}

	if v == nil && legacy != nil {
		v = legacy.Get([]byte(channelID))
	}

	if len(v) == 8 {
		val := binary.LittleEndian.Uint64(v)
		if val <= math.MaxInt64 {
			return int64(val), true
		}
	}

	return 0, false
}

// getChannelSince calculates the 'since' timestamp for a channel based on the configured strategy.
func (u *User) getChannelSince(ctx context.Context, brchannel *bridge.ChannelInfo, replayCutoff int64) (int64, string, bool) {
	return u.getChannelSinceFor(ctx, u.currentBridge(), brchannel, replayCutoff)
}

func (u *User) fallbackChannelSince(replayCutoff int64, inDB bool) (int64, string, bool) {
	globalSince := u.getGlobalLastEventTime()
	if globalSince > 0 {
		if replayCutoff > 0 && globalSince < replayCutoff {
			return replayCutoff, replaySourceCutoffFallback, inDB
		}

		return globalSince, "global-event-fallback", inDB
	}

	return replayCutoff, replaySourceCutoffFallback, inDB
}

//nolint:funlen,gocyclo
func (u *User) getChannelSinceFor(ctx context.Context, br bridge.Bridger, brchannel *bridge.ChannelInfo, replayCutoff int64) (int64, string, bool) {
	// Fetch server-side last viewed if strategy allows
	strategy := normalizeReplayStrategy(u.sharedCfgFor(br).ReplayStrategy)

	var serverSince int64
	if strategy != replayStrategySaved && br != nil {
		serverSince = br.GetLastViewedAt(ctx, brchannel.ID)
	}

	// If strategy is server, return immediately
	if strategy == replayStrategyServer {
		if serverSince == 0 {
			return u.fallbackChannelSince(replayCutoff, false)
		}

		if replayCutoff > 0 && serverSince < replayCutoff {
			return replayCutoff, "server-clamped", false
		}

		return serverSince, replayStrategyServer, false
	}

	var (
		savedSince int64
		inDB       bool
	)

	// Fetch locally saved BoltDB last viewed if strategy allows
	if strategy == replayStrategySaved || strategy == replayStrategyHybrid {
		if snap, ok := u.getSavedSinceSnap(brchannel.ID); ok {
			savedSince = snap.since
			inDB = snap.inDB
		} else if target, ok := u.currentLastViewedTarget(); ok {
			u.lastViewedFlushMu.RLock()

			_ = target.db.View(func(tx *bolt.Tx) error {
				savedSince, inDB = readSavedSinceFromBuckets(
					tx.Bucket([]byte(target.bucket)),
					tx.Bucket([]byte(target.legacy)),
					brchannel.ID,
				)

				return nil
			})

			if pendingTS, hasPending := u.getPendingLastViewed(target, brchannel.ID); hasPending {
				savedSince = max(savedSince, pendingTS)
				inDB = true
			}

			u.lastViewedFlushMu.RUnlock()
		}
	}

	bestSince := serverSince
	source := replayStrategyServer

	if strategy == replayStrategySaved || savedSince > bestSince {
		bestSince = savedSince
		source = "stored"
	}

	if strategy == replayStrategySaved && !inDB {
		return replayCutoff, replaySourceCutoffFallback, false
	}

	if bestSince == 0 {
		// Fall back to our Global Last Event Timestamp rather than LastPostAt,
		// which would skip unread messages posted while offline.
		return u.fallbackChannelSince(replayCutoff, inDB)
	}

	if replayCutoff > 0 && bestSince < replayCutoff {
		return replayCutoff, source + "-clamped", inDB
	}

	return bestSince, source, inDB
}

func (u *User) isAnyDMChannel(br bridge.Bridger, brchannel *bridge.ChannelInfo) bool {
	// In Mattermost, both 1-on-1 DMs and Group DMs have no TeamID
	return brchannel.DM || (br != nil && br.Protocol() == serviceMattermost && brchannel.TeamID == "")
}

func (u *User) formatGMChannelDesc(brchannel *bridge.ChannelInfo) string {
	level := u.redactLogLevel()

	display := brchannel.DisplayName
	if level.RedactUsers() {
		display = config.RedactLogUser(level, display)
	} else if level.Enabled() {
		display = config.RedactLogPayload(display)
	}

	return fmt.Sprintf("GM with %s (%s)", display, redactDMNameForLog(level, brchannel.Name, brchannel.ID))
}

func (u *User) formatChannelDesc(ctx context.Context, br bridge.Bridger, brchannel *bridge.ChannelInfo) string {
	if brchannel == nil {
		return ""
	}

	if br != nil && br.IsDMChannelName(brchannel.Name) {
		return u.formatDMChannelDesc(ctx, br, brchannel)
	}

	if u.isAnyDMChannel(br, brchannel) {
		if brchannel.DisplayName != "" {
			return u.formatGMChannelDesc(brchannel)
		}

		return redactDMNameForLog(u.redactLogLevel(), brchannel.Name, brchannel.ID)
	}

	return redactLogChannel(u.redactLogLevel(), brchannel.Name)
}

// formatCachedChannelDesc formats a channel or DM description using only
// already-cached server state so debug/trace logs for skipped dormant DMs never
// trigger network user-lookup RPCs.
func (u *User) formatCachedChannelDesc(br bridge.Bridger, brchannel *bridge.ChannelInfo) string {
	if brchannel == nil {
		return ""
	}

	if br != nil && br.IsDMChannelName(brchannel.Name) {
		return u.formatCachedDMChannelDesc(br, brchannel)
	}

	if u.isAnyDMChannel(br, brchannel) {
		if brchannel.DisplayName != "" {
			return u.formatGMChannelDesc(brchannel)
		}

		return redactDMNameForLog(u.redactLogLevel(), brchannel.Name, brchannel.ID)
	}

	return redactLogChannel(u.redactLogLevel(), brchannel.Name)
}

func redactDMUserIDForLog(level config.RedactLogLevel, userID, channelName, channelID string) string {
	if userID == channelName {
		return redactDMNameForLog(level, channelName, channelID)
	}

	return redactLogID(level, userID)
}

func (u *User) formatCachedDMChannelDesc(br bridge.Bridger, brchannel *bridge.ChannelInfo) string {
	level := u.redactLogLevel()
	channelName := brchannel.Name

	otherUserID, ok := br.GetDMOtherUserID(channelName, u.getUser())
	if !ok {
		return fmt.Sprintf("DM (%s)", redactDMNameForLog(level, channelName, brchannel.ID))
	}

	if u.Srv != nil {
		if cached, exists := u.Srv.HasUserID(otherUserID); exists {
			if nick := u.sanitizeNick(cached.getNick()); nick != "" {
				return fmt.Sprintf("DM with %s (%s)", u.redactLogUserNick(level, nick), redactDMUserIDForLog(level, otherUserID, channelName, brchannel.ID))
			}
		}
	}

	return fmt.Sprintf("DM (%s)", redactDMUserIDForLog(level, otherUserID, channelName, brchannel.ID))
}

func (u *User) formatDMChannelDesc(ctx context.Context, br bridge.Bridger, brchannel *bridge.ChannelInfo) string {
	level := u.redactLogLevel()
	channelName := brchannel.Name

	if mUser := br.GetDMUser(ctx, channelName); mUser != nil {
		nick := u.sanitizeNick(mUser.Nick)
		if mUser.Me {
			nick = u.getNick()
		}

		if nick != "" {
			id := redactDMNameForLog(level, channelName, brchannel.ID)
			if mUser.User != "" {
				id = redactDMUserIDForLog(level, mUser.User, channelName, brchannel.ID)
			}

			return fmt.Sprintf("DM with %s (%s)", u.redactLogUserNick(level, nick), id)
		}
	}

	if otherUserID, ok := br.GetDMOtherUserID(channelName, u.getUser()); ok {
		return fmt.Sprintf("DM with UNKNOWN (%s)", redactDMUserIDForLog(level, otherUserID, channelName, brchannel.ID))
	}

	return fmt.Sprintf("DM (%s)", redactDMNameForLog(level, channelName, brchannel.ID))
}

type replayResult struct {
	messages          int
	directMentions    int
	broadcastMentions int
}

type syncStats struct {
	totalChannels     int
	totalDMs          int
	syncedChannels    atomic.Int64
	syncedDMs         atomic.Int64
	syncedEmpty       atomic.Int64
	replayedMessages  atomic.Int64
	directMentions    atomic.Int64
	broadcastMentions atomic.Int64
	skippedLazy       atomic.Int64
	skippedExclude    atomic.Int64
	skippedDormant    atomic.Int64
	skippedReplay     atomic.Int64
}

func (s *syncStats) addSynced(isDM bool, res replayResult) {
	if s == nil {
		return
	}

	if isDM {
		s.syncedDMs.Add(1)
	} else {
		s.syncedChannels.Add(1)
	}

	if res.messages == 0 {
		s.syncedEmpty.Add(1)

		return
	}

	s.replayedMessages.Add(int64(res.messages))

	if res.directMentions > 0 {
		s.directMentions.Add(int64(res.directMentions))
	}

	if res.broadcastMentions > 0 {
		s.broadcastMentions.Add(int64(res.broadcastMentions))
	}
}

func isMentionWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || r == '_'
}

func isMentionContinuationByte(b byte) bool {
	return b == '-' || b == '.' || b == ':' || b == '/' || b == '=' || b == '['
}

func isMentionBoundaryEnd(text string, end int) bool {
	// Continuation punctuation runs (e.g. @alice--smith, @all..hands, @alice:other.example,
	// @alice[other.example], @alice/dev, @alice=work) are part of a longer identifier when
	// followed by a word rune, but sentence punctuation otherwise (e.g. "cc @channel...",
	// "@alice: hello", "@alice - please check").
	for end < len(text) && isMentionContinuationByte(text[end]) {
		end++
	}

	if end >= len(text) {
		return true
	}

	r, _ := utf8.DecodeRuneInString(text[end:])

	return !isMentionWordRune(r)
}

func stripReplyContext(text string) string {
	if start, _, ok := findReplyContextSpan(text); ok {
		if start > 0 && text[start-1] == ' ' {
			return text[:start-1]
		}

		return text[:start]
	}

	return text
}

func matchMentionToken(text string, start int, token string) bool {
	end := start + len(token)
	if end > len(text) || !strings.EqualFold(text[start:end], token) {
		return false
	}

	return isMentionBoundaryEnd(text, end)
}

func matchDefaultMentionToken(text string, start int) bool {
	return matchMentionToken(text, start, "channel") ||
		matchMentionToken(text, start, "everyone") ||
		matchMentionToken(text, start, "here") ||
		matchMentionToken(text, start, "all") ||
		matchMentionToken(text, start, "room")
}

func (u *User) replayMentionNicks() []string {
	return u.replayMentionNicksFor(u.currentBridge())
}

func (u *User) replayMentionNicksFor(br bridge.Bridger) []string {
	var nicks []string

	add := func(s string) {
		if s == "" {
			return
		}

		for _, existing := range nicks {
			if strings.EqualFold(existing, s) {
				return
			}
		}

		nicks = append(nicks, s)
	}

	add(u.getNick())

	if br != nil {
		if me := br.GetMe(); me != nil {
			add(me.Nick)
			add(me.Username)
			add(u.sanitizeUserNick(me))
		}
	}

	return nicks
}

// classifyReplayMention reports whether text contains a direct @nick mention or a
// default broadcast mention (@all, @here, @channel, @everyone, @room).
func classifyReplayMention(text string, nicks ...string) (bool, bool) {
	text = stripReplyContext(text)
	if !strings.ContainsRune(text, '@') {
		return false, false
	}

	var broadcast bool

	for pos := 0; pos < len(text); {
		rel := strings.IndexByte(text[pos:], '@')
		if rel < 0 {
			break
		}

		idx := pos + rel
		pos = idx + 1

		if idx > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:idx])
			if isMentionWordRune(prev) {
				continue
			}
		}

		for _, nick := range nicks {
			if nick != "" && matchMentionToken(text, pos, nick) {
				return true, false
			}
		}

		if !broadcast && matchDefaultMentionToken(text, pos) {
			broadcast = true
		}
	}

	return false, broadcast
}

func (s *syncStats) addSkippedLazy() {
	if s != nil {
		s.skippedLazy.Add(1)
	}
}

func (s *syncStats) addSkippedExclude() {
	if s != nil {
		s.skippedExclude.Add(1)
	}
}

func (s *syncStats) addSkippedDormant() {
	if s != nil {
		s.skippedDormant.Add(1)
	}
}

func (s *syncStats) addSkippedReplay() {
	if s != nil {
		s.skippedReplay.Add(1)
	}
}

func formatSyncSummary(stats *syncStats, duration time.Duration) string {
	total := stats.totalChannels + stats.totalDMs
	syncedChannels := stats.syncedChannels.Load()
	syncedDMs := stats.syncedDMs.Load()
	synced := syncedChannels + syncedDMs
	syncedEmpty := stats.syncedEmpty.Load()
	replayedMsgs := stats.replayedMessages.Load()
	directMentions := stats.directMentions.Load()
	broadcastMentions := stats.broadcastMentions.Load()

	var skipped []string

	if n := stats.skippedLazy.Load(); n > 0 {
		skipped = append(skipped, fmt.Sprintf("%d lazy-join", n))
	}

	if n := stats.skippedExclude.Load(); n > 0 {
		skipped = append(skipped, fmt.Sprintf("%d excluded", n))
	}

	if n := stats.skippedDormant.Load(); n > 0 {
		skipped = append(skipped, fmt.Sprintf("%d dormant DMs/GMs", n))
	}

	if n := stats.skippedReplay.Load(); n > 0 {
		skipped = append(skipped, fmt.Sprintf("%d replay-excluded", n))
	}

	syncedPart := "0 synced"
	if synced > 0 {
		syncedPart = fmt.Sprintf("%d synced (%d channels, %d DMs/GMs; %d empty)",
			synced, syncedChannels, syncedDMs, syncedEmpty)
	}

	var mentionsPart string

	switch {
	case directMentions > 0 && broadcastMentions > 0:
		mentionsPart = fmt.Sprintf(" (%d mentions: %d direct, %d broadcast)",
			directMentions+broadcastMentions, directMentions, broadcastMentions)
	case directMentions == 1:
		mentionsPart = " (1 direct mention)"
	case directMentions > 1:
		mentionsPart = fmt.Sprintf(" (%d direct mentions)", directMentions)
	case broadcastMentions == 1:
		mentionsPart = " (1 broadcast mention)"
	case broadcastMentions > 1:
		mentionsPart = fmt.Sprintf(" (%d broadcast mentions)", broadcastMentions)
	}

	msg := fmt.Sprintf("channel synchronization completed: %d total (%d channels, %d DMs/GMs), %s, %d msgs replayed%s",
		total, stats.totalChannels, stats.totalDMs, syncedPart, replayedMsgs, mentionsPart)

	if len(skipped) > 0 {
		msg += ", skipped: " + strings.Join(skipped, ", ")
	}

	return fmt.Sprintf("%s (took %.2fs)", msg, duration.Seconds())
}

func (u *User) addUserToChannelWorker(channels <-chan *bridge.ChannelInfo, throttle *time.Ticker, logger *logrus.Entry) {
	u.addUserToChannelWorkerWithMode(u.sessionContext(), u.currentBridge(), channels, throttle, logger, false, nil, u.currentReplayGen())
}

//nolint:funlen,cyclop,gocognit,gocyclo
func (u *User) addUserToChannelWorkerWithMode(ctx context.Context, br bridge.Bridger, channels <-chan *bridge.ChannelInfo, throttle *time.Ticker, logger *logrus.Entry, isReconnect bool, stats *syncStats, replayGen uint64) {
	sc := u.sharedCfgFor(br)
	strategy := normalizeReplayStrategy(sc.ReplayStrategy)

	replayDuration := sc.MaxReplayDuration
	if replayDuration == 0 {
		replayDuration = 31 * 24 * time.Hour
	}

	replayCutoff := time.Now().Add(-replayDuration).UnixMilli()

	lazyJoin := u.hasSharedCfgFor(br) && sc.EnableLazyJoin

	lazyJoinDuration := sc.LazyJoinDuration
	if lazyJoinDuration == 0 {
		lazyJoinDuration = 21 * 24 * time.Hour
	}

	lazyJoinCutoff := time.Now().Add(-lazyJoinDuration).UnixMilli()

	for {
		select {
		case <-ctx.Done():
			logger.Debug("addUserToChannelWorker aborted via context before fetching channel")
			return
		case brchannel, ok := <-channels:
			if !ok {
				// The channel was closed, worker is done draining the queue
				return
			}

			if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
				logger.Debugf("addUserToChannelWorker %s (using %s)", u.formatChannelDesc(ctx, br, brchannel), strategy)
			}

			// Interruptible throttle wait
			select {
			case <-ctx.Done():
				u.finishPendingReplay(replayGen, brchannel.ID, false, 0, nil)
				logger.Debug("addUserToChannelWorker aborted via context during throttle")

				return
			case <-throttle.C:
			}

			if ctx.Err() != nil || br == nil || u.currentBridge() != br {
				u.finishPendingReplay(replayGen, brchannel.ID, false, 0, nil)

				return
			}

			since, sinceStr, inDB := u.getChannelSinceFor(ctx, br, brchannel, replayCutoff)
			isDM := br.IsDMChannelName(brchannel.Name)
			isGM := !isDM && brchannel.DM

			// Determine if this channel is explicitly whitelisted to bypass LazyJoin
			channelName := u.channelSyncName(ctx, br, brchannel, isGM)
			isWhitelisted, isJoinListMatched := u.isChannelSyncWhitelisted(br, brchannel, channelName)

			if lazyJoin && isWhitelisted {
				if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
					var logChan string
					if isDM || isGM {
						logChan = u.formatChannelDesc(ctx, br, brchannel)
					} else {
						logChan = redactLogChannel(u.redactLogLevel(), channelName)
					}

					logger.Debugf("Whitelisted channel from LazyJoin: %s", logChan)
				}
			}

			hasReplayFailure := u.hasReplayFailure(brchannel.ID)
			alreadyJoined := u.hasJoinedChannel(brchannel.ID)

			// If JoinDM is disabled and this GM is not whitelisted or explicitly in join-lists, skip joining it on boot
			// unless the IRC user has already joined it (e.g. via live traffic or prior to a reconnect) or has a pending replay failure.
			if !br.BridgeConfig().JoinDM && isGM && !isWhitelisted && !isJoinListMatched && !hasReplayFailure && !alreadyJoined {
				stats.addSkippedDormant()
				u.finishPendingReplay(replayGen, brchannel.ID, false, 0, nil)

				continue
			}

			// Dormancy Filter for Public Channels
			// 1-on-1 DMs and Group DMs bypass this because they are already filtered by
			// DefaultDMOfflineThreshold upstream in addUsersToChannels().
			// Explicitly whitelisted, already-joined, and replay-failed channels bypass this!
			if lazyJoin && !brchannel.DM && !isWhitelisted && !hasReplayFailure && !alreadyJoined { //nolint:nestif
				// Strategy "saved": require prior presence in local BoltDB
				if strategy == replayStrategySaved && !inDB {
					stats.addSkippedLazy()
					u.finishPendingReplay(replayGen, brchannel.ID, false, 0, nil)

					continue
				}

				// Strategies "server" & "hybrid": consult server channel state and skip deleted channels
				if (strategy == replayStrategyServer || strategy == replayStrategyHybrid) && brchannel.DeleteAt > 0 {
					stats.addSkippedLazy()
					u.finishPendingReplay(replayGen, brchannel.ID, false, 0, nil)

					continue
				}

				u.eventLoopMutex.Lock()
				syncTime := u.lastSync
				u.eventLoopMutex.Unlock()

				var cutoff int64
				if syncTime.IsZero() {
					// Fresh boot: Use the lazy join window to catch recent history
					cutoff = lazyJoinCutoff
				} else {
					// Dynamic Reconnect: Use the exact time you dropped off
					cutoff = syncTime.UnixMilli()
				}

				// Evaluate dormancy using the server activity when available (LastPostAt == 0 means unknown, e.g. Signal/WhatsApp).
				if brchannel.LastPostAt > 0 && brchannel.LastPostAt < cutoff {
					if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
						logger.Debugf("Smart Lazy-join: Skipping dormant public channel %s (LastPost: %v)", redactLogChannel(u.redactLogLevel(), channelName), time.UnixMilli(brchannel.LastPostAt).Format("2006-01-02 15:04:05"))
					}

					stats.addSkippedLazy()
					u.finishPendingReplay(replayGen, brchannel.ID, false, 0, nil)

					continue
				}
			}

			logChannelName := func() string {
				if isDM || isGM {
					return u.formatChannelDesc(ctx, br, brchannel)
				}

				return redactLogChannel(u.redactLogLevel(), channelName)
			}

			// Replay Window Cap (Applies to ALL channels)
			if replayCutoff > 0 && since > 0 && since < replayCutoff {
				logger.Infof("Capping replay history for %s to %s (original since: %s)",
					logChannelName(),
					replayDuration,
					time.UnixMilli(since).Format("2006-01-02"),
				)
				since = replayCutoff
				sinceStr = "replay-cutoff"
			}

			if !u.syncAndReplayChannel(ctx, br, brchannel, channelName, logChannelName, since, sinceStr, isDM, isReconnect, stats, replayGen, logger) {
				return
			}
		}
	}
}

//nolint:funlen,cyclop,gocognit,gocyclo
func (u *User) syncAndReplayChannel(
	ctx context.Context,
	br bridge.Bridger,
	brchannel *bridge.ChannelInfo,
	channelName string,
	logChannelName func() string,
	since int64,
	sinceStr string,
	isDM, isReconnect bool,
	stats *syncStats,
	replayGen uint64,
	logger *logrus.Entry,
) bool {
	if !u.waitChannelDispatchIdle(ctx, brchannel.ID) {
		u.finishPendingReplay(replayGen, brchannel.ID, false, 0, nil)

		return false
	}

	startStaleEpoch, ok := u.beginChannelReplay(ctx, replayGen, brchannel.ID)
	if !ok {
		u.finishPendingReplay(replayGen, brchannel.ID, false, 0, nil)

		return false
	}

	defer u.endChannelReplay(replayGen, brchannel.ID)

	var syncErr error

	success := true
	if !isDM {
		// Give the bridge up to 3 attempts to fetch the heavy nicklist
		success = false

		for attempts := 1; attempts <= 3; attempts++ {
			syncErr = u.syncChannelFor(ctx, br, brchannel.ID, "#"+channelName)
			if syncErr == nil {
				success = true

				break
			}

			// Fast exit on disconnect / shutdown / logout
			if errors.Is(syncErr, context.Canceled) || ctx.Err() != nil || u.currentBridge() != br {
				u.finishPendingReplay(replayGen, brchannel.ID, false, 0, nil)

				return false
			}

			logger.Warnf("Failed to sync channel %s (attempt %d/3): %v", logChannelName(), attempts, u.redactErrForLog(syncErr))

			// Wait 5 seconds before retrying, but abort if the session is shutting down
			select {
			case <-ctx.Done():
				u.finishPendingReplay(replayGen, brchannel.ID, false, 0, nil)

				return false
			case <-time.After(time.Second * 5):
			}
		}
	}

	// If it failed all 3 attempts, abort!
	// Do NOT replay history invisibly, and do NOT update the BoltDB.
	if !success {
		logName := logChannelName()
		logger.Errorf("Giving up on syncing %s. Skipping replay to PRESERVE history for next startup.", logName)
		u.sendServerNoticeWithRedactedLog(
			fmt.Sprintf("replay failed for %s, use REPLAY service", channelName),
			fmt.Sprintf("replay failed for %s, use REPLAY service", logName),
		)
		u.finishPendingReplay(replayGen, brchannel.ID, true, since, nil)

		return true
	}

	// If mayJoin rejected joining the channel, abort replay so messages aren't spoofed into an empty buffer
	if !isDM && !u.Srv.Channel(brchannel.ID).HasUser(u) {
		stats.addSkippedExclude()
		u.finishPendingReplay(replayGen, brchannel.ID, false, 0, nil)

		return true
	}

	_, startFailRev, _ := u.replayFailureState(brchannel.ID)
	recoverySince := int64(0)

	if u.isReplayExcludedFor(br, brchannel, channelName) {
		if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
			logger.Debugf("Skipping history replay for excluded channel %s (%s)", logChannelName(), redactLogID(u.redactLogLevel(), brchannel.ID))
		}

		stats.addSkippedReplay()

		err := u.flushOutboundContext(ctx)
		if err != nil {
			u.finishPendingReplay(replayGen, brchannel.ID, true, since, nil)

			return true
		}
	} else {
		res, replayOK := u.replaySyncHistoryWithGen(ctx, br, brchannel, since, sinceStr, isReconnect, replayGen)
		if !replayOK {
			logger.Warnf("Replay of %s failed, keeping its saved position for the next startup", logChannelName())
			u.finishPendingReplay(replayGen, brchannel.ID, true, since, nil)

			return true
		}

		recoverySince = since

		stats.addSynced(u.isAnyDMChannel(br, brchannel), res)
	}

	hidesHistory := u.replayHidesHistory(br, brchannel.ID)
	if hidesHistory {
		recoverySince = 0
	}

	shouldAutoView := u.hasSharedCfgFor(br) && !u.sharedCfgFor(br).DisableAutoView && !hidesHistory
	postDrain := &replayPostDrain{
		updateLastViewed: shouldAutoView,
		saveLastViewed:   true,
		recoverySince:    recoverySince,
		failRev:          startFailRev,
		trimStaleHeld:    recoverySince > 0 && !hidesHistory,
		staleEpoch:       startStaleEpoch,
	}

	if u.finishPendingReplay(replayGen, brchannel.ID, false, 0, postDrain) {
		if shouldAutoView {
			u.updateLastViewed(brchannel.ID) //nolint:contextcheck
		}

		u.saveLastViewedAt(brchannel.ID)
	}

	return true
}

// replayHidesHistory reports whether the bridge can't replay the channel's history in full.
func (u *User) replayHidesHistory(br bridge.Bridger, channelID string) bool {
	h, ok := br.(interface{ ReplayHidesHistory(channelID string) bool })

	return ok && h.ReplayHidesHistory(channelID)
}

func collectProcessedLines(text string, opts utils.ProcessMessageOpts) []string {
	var (
		lines        []string
		pendingEmpty []string
	)

	utils.ProcessMessageText(text, opts, func(line string) {
		trimmed := strings.TrimRight(line, " \t\r")
		if strings.TrimSpace(trimmed) == "" {
			if len(lines) > 0 {
				pendingEmpty = append(pendingEmpty, "")
			}

			return
		}

		if len(pendingEmpty) > 0 {
			lines = append(lines, pendingEmpty...)
			pendingEmpty = pendingEmpty[:0]
		}

		lines = append(lines, trimmed)
	})

	return lines
}

//nolint:unparam
func (u *User) replayHistory(brchannel *bridge.ChannelInfo, since int64, logSince string) bool {
	return u.replayHistoryFor(u.sessionContext(), u.currentBridge(), brchannel, since, logSince)
}

func (u *User) replayHistoryFor(ctx context.Context, br bridge.Bridger, brchannel *bridge.ChannelInfo, since int64, logSince string) bool {
	startGen, startFailRev, _ := u.replayFailureState(brchannel.ID)

	_, ok := u.replayHistoryEvents(ctx, br, brchannel, since, logSince, false, false, 0)
	if ok && !u.replayHidesHistory(br, brchannel.ID) {
		u.clearReplayFailureIfCovered(startGen, brchannel.ID, since, startFailRev)
	}

	return ok
}

func (u *User) filterReplayFiles(br bridge.Bridger, brCfg *config.BridgeConfig, isDM bool, channels []string, sender *bridge.UserInfo, nick string, files []*bridge.File) ([]*bridge.File, bool) {
	if len(files) == 0 || !brCfg.HasMessageFilters() || isSystemSender(sender) {
		return files, false
	}

	var (
		kept        []*bridge.File
		nonNilCount int
		filteredAny bool
	)

	for i, f := range files {
		if f == nil {
			continue
		}

		nonNilCount++

		if u.matchesMessageFilter(br, brCfg, isDM, channels, sender, nick, formatFileDownloadText(f)) {
			if !filteredAny {
				filteredAny = true
				kept = make([]*bridge.File, 0, len(files)-1)

				for j := range i {
					if files[j] != nil {
						kept = append(kept, files[j])
					}
				}
			}

			continue
		}

		if filteredAny {
			kept = append(kept, f)
		}
	}

	if !filteredAny {
		return files, false
	}

	return kept, nonNilCount > 0 && len(kept) == 0
}

func isDedupableReplayPost(eventName string) bool {
	switch eventName {
	case eventPostEdited, eventPostDeleted, eventReaction, eventChannelPurpose, eventDMTopic:
		return false
	default:
		return true
	}
}

func (u *User) filterDeliveredReplayFiles(channelID, msgID string, files []*bridge.File) []*bridge.File {
	if len(files) == 0 || msgID == "" {
		return files
	}

	var (
		kept       []*bridge.File
		skippedAny bool
	)

	for i, f := range files {
		if f == nil {
			continue
		}

		if u.hasDeliveredFile(channelID, msgID, f) {
			if !skippedAny {
				skippedAny = true
				kept = make([]*bridge.File, 0, len(files)-1)

				for j := range i {
					if files[j] != nil {
						kept = append(kept, files[j])
					}
				}
			}

			continue
		}

		if skippedAny {
			kept = append(kept, f)
		}
	}

	if !skippedAny {
		return files
	}

	return kept
}

//nolint:unparam
func (u *User) replaySyncHistory(brchannel *bridge.ChannelInfo, since int64, logSince string, isReconnect bool) (replayResult, bool) {
	return u.replayHistoryEvents(u.sessionContext(), u.currentBridge(), brchannel, since, logSince, true, isReconnect, u.currentReplayGen())
}

func (u *User) replaySyncHistoryWithGen(ctx context.Context, br bridge.Bridger, brchannel *bridge.ChannelInfo, since int64, logSince string, isReconnect bool, replayGen uint64) (replayResult, bool) {
	return u.replayHistoryEvents(ctx, br, brchannel, since, logSince, true, isReconnect, replayGen)
}

func (u *User) replayWrapLimit(nick, target, replayContext, tsStr string, isAction, hasColoredReply, hardLineSplit bool) int {
	wrapLimit := u.maxLineLength()
	if wrapLimit <= 0 {
		return wrapLimit
	}

	if hardLineSplit {
		wrapLimit = max(min(wrapLimit, wireTextBudget(u.scrollbackWirePrefix(nick), irc.PRIVMSG, target, wrapLimit)), 1)
	}

	if replayContext != "" {
		wrapLimit = max(wrapLimit-len(replayContext)-1, 1)
	}

	if tsStr != "" {
		wrapLimit = max(wrapLimit-len(tsStr)-3, 1)
	}

	if isAction {
		wrapLimit = max(wrapLimit-len("\x01ACTION \x01"), 1)
	}

	if hasColoredReply && wrapLimit > 2*replyContextColorReserve {
		wrapLimit -= replyContextColorReserve
	}

	return wrapLimit
}

// replayHistoryEvents handles the actual fetching and spoofing of historical channel messages.
//
// It returns replay counts and false when the history couldn't be fetched, so callers keep
// the saved position and read marker and the next startup retries instead of skipping the history.
//
//nolint:funlen,gocognit,gocyclo
func (u *User) replayHistoryEvents(ctx context.Context, br bridge.Bridger, brchannel *bridge.ChannelInfo, since int64, logSince string, isSync, isReconnect bool, replayGen uint64) (replayResult, bool) {
	if since == 0 || ctx.Err() != nil || br == nil {
		return replayResult{}, true
	}

	formatReplayChannel := func() string {
		if u.isAnyDMChannel(br, brchannel) {
			return u.formatChannelDesc(ctx, br, brchannel)
		}

		return redactLogChannel(u.redactLogLevel(), "#"+brchannel.Name)
	}

	// Post everything to the channel we haven't seen yet
	var events []*bridge.Event

	if isSync && !u.hasReplayFailure(brchannel.ID) {
		if sr, ok := br.(interface {
			GetSyncReplayEvents(ctx context.Context, channelID string, since int64, reconnect bool) []*bridge.Event
		}); ok {
			events = sr.GetSyncReplayEvents(ctx, brchannel.ID, since, isReconnect)
		} else {
			events = br.GetReplayEvents(ctx, brchannel.ID, since)
		}
	} else {
		events = br.GetReplayEvents(ctx, brchannel.ID, since)
	}

	if ctx.Err() != nil || u.currentBridge() != br {
		return replayResult{}, false
	}

	if len(events) == 0 {
		// If the channel is not from the primary team id, we can't get posts
		if events == nil && brchannel.TeamID == bridgeTeamID(br) {
			level := u.redactLogLevel()
			logger.Errorf("something wrong with GetReplayEvents for %s for channel %s (%s)", u.redactLogUserNick(level, u.getNick()), formatReplayChannel(), redactLogID(level, brchannel.ID))
		}

		// nil signals a failed history fetch (as opposed to an empty slice for no new messages).
		if events == nil {
			return replayResult{}, false
		}

		err := u.flushOutboundContext(ctx)
		if err != nil {
			return replayResult{}, false
		}

		return replayResult{}, true
	}

	// Create the spoof helper after fetching replay events so any federated/external
	// DM peer whose display name was learned from the fetched messages resolves to
	// their real nick instead of a pre-fetch fallback (e.g. user-<hash>).
	spoof, dmPeer := u.createSpoof(ctx, br, brchannel)

	brCfg := br.BridgeConfig()
	isDMReplay := br.IsDMChannelName(brchannel.Name)

	replayChannelTarget := ""
	if !isDMReplay {
		replayChannelTarget = u.Srv.Channel(brchannel.ID).String()
	}

	debugEnabled := logger.Logger.IsLevelEnabled(logrus.DebugLevel)

	isExcludedReplayChan := debugEnabled && !isDMReplay && u.isLogExcludedChannelIDFor(br, brCfg, brchannel.ID)
	if debugEnabled && !isExcludedReplayChan && !isDMReplay && brCfg.HasLogExcludeChannels() {
		if me := br.GetMe(); me == nil || brchannel.TeamID == "" || brchannel.TeamID == me.TeamID {
			isExcludedReplayChan = brCfg.IsLogExcludedChannel(brchannel.Name, brchannel.DisplayName)
		}
	}

	var (
		replayFilterChanBuf [3]string
		replayFilterChans   []string
	)

	if brCfg.HasMessageFilters() && !isDMReplay {
		replayFilterChans = u.replayFilterChannelKeys(ctx, br, brchannel, &replayFilterChanBuf)
	}

	showReplayHdr := true

	fc := br.FormatterConfig()
	customEmoji := fc.CustomEmoji
	disableEmoji := fc.DisableEmoji
	disableMarkdown := fc.DisableMarkdown
	inlineCode := fc.MarkdownInlineCode
	blockQuoteChar, codeBlockPrefix := u.getMarkdownBlockCodePrefixFor(br)
	syntaxHighlighting := fc.SyntaxHighlighting
	codeBlockSeparator := fc.CodeBlockSeparator
	preserveNewLines := fc.PreserveNewLines
	hardLineSplit := u.cfg.Current().HardLineSplit

	opts := utils.ProcessMessageOpts{
		DisableEmoji:       disableEmoji,
		CustomEmoji:        customEmoji,
		DisableMarkdown:    disableMarkdown,
		SyntaxHighlighting: syntaxHighlighting,
		CodeBlockPrefix:    codeBlockPrefix,
		CodeBlockSeparator: codeBlockSeparator,
		BlockquoteChar:     blockQuoteChar,
		InlineCodeChar:     inlineCode,
		LinkText:           fc.MarkdownLinkText,
		LinkURL:            fc.MarkdownLinkURL,
		Unicode:            fc.Unicode,
		PreserveNewLines:   preserveNewLines,
	}

	var res replayResult

	mentionNicks := u.replayMentionNicksFor(br)

	uUser := u.getUser()

	for _, event := range events {
		if event == nil {
			continue
		}

		var (
			createAt                    int64
			text, nick, msgID, parentID string
			eventName                   string
			files, rawFiles             []*bridge.File
			senderInfo                  *bridge.UserInfo
			isSelfOrSystem              bool
			isNewPost                   bool
		)

		// Extract attributes dynamically based on the event payload type
		switch e := event.Data.(type) {
		case *bridge.ChannelMessageEvent:
			nick = sanitizeUserNickFor(br, e.Sender)
			isDMEvent := isDMReplay || e.ChannelType == "D"

			if e.Event != eventChannelPurpose && u.matchesMessageFilter(br, brCfg, isDMEvent, replayFilterChans, e.Sender, nick, e.Text) {
				u.recordFilteredMsgID(brchannel.ID, e.MessageID)

				if isSync && e.MessageID != "" {
					u.recordReplayedID(replayGen, brchannel.ID, e.MessageID, e.Files)
				}

				continue
			}

			filteredFiles, allFilesFiltered := u.filterReplayFiles(br, brCfg, isDMEvent, replayFilterChans, e.Sender, nick, e.Files)
			if allFilesFiltered && strings.TrimSpace(e.Text) == "" {
				u.recordFilteredMsgID(brchannel.ID, e.MessageID)

				if isSync && e.MessageID != "" {
					u.recordReplayedID(replayGen, brchannel.ID, e.MessageID, e.Files)
				}

				continue
			}

			createAt, text, msgID, parentID, eventName, files, rawFiles, senderInfo = e.CreateAt, e.Text, e.MessageID, e.ParentID, e.Event, filteredFiles, e.Files, e.Sender
			isSelfOrSystem = e.Sender == nil || e.Sender.Me || isSystemSender(e.Sender)
			isNewPost = isDedupableReplayPost(e.Event)

			if e.Sender != nil && e.Sender.Me {
				nick = u.getNick()
				if isSync && e.ChannelType != "D" && e.Event != eventPostDeleted && e.Event != eventReaction {
					u.addRepliedThreadFor(br, brchannel.ID, threadOrMsgID(e.ParentID, e.MessageID))
				}
			} else if isTrackableReceivedMsg(e.Sender, e.MessageID, e.Event) {
				u.setMsgLastRecv(brchannel.ID, e.MessageID, e.ParentID)
			}
		case *bridge.DirectMessageEvent:
			nick = sanitizeUserNickFor(br, e.Sender)
			if e.Event != eventDMTopic && u.matchesMessageFilter(br, brCfg, true, nil, e.Sender, nick, e.Text) {
				u.recordFilteredMsgID(brchannel.ID, e.MessageID)

				if isSync && e.MessageID != "" {
					u.recordReplayedID(replayGen, brchannel.ID, e.MessageID, e.Files)
				}

				continue
			}

			filteredFiles, allFilesFiltered := u.filterReplayFiles(br, brCfg, true, nil, e.Sender, nick, e.Files)
			if allFilesFiltered && strings.TrimSpace(e.Text) == "" {
				u.recordFilteredMsgID(brchannel.ID, e.MessageID)

				if isSync && e.MessageID != "" {
					u.recordReplayedID(replayGen, brchannel.ID, e.MessageID, e.Files)
				}

				continue
			}

			createAt, text, msgID, parentID, eventName, files, rawFiles, senderInfo = e.CreateAt, e.Text, e.MessageID, e.ParentID, e.Event, filteredFiles, e.Files, e.Sender
			isSelfOrSystem = e.Sender == nil || e.Sender.Me || isSystemSender(e.Sender)
			isNewPost = isDedupableReplayPost(e.Event)

			if e.Sender != nil && e.Sender.Me {
				nick = u.getNick()
			} else if isTrackableReceivedMsg(e.Sender, e.MessageID, e.Event) {
				u.setMsgLastRecv(e.Sender.User, e.MessageID, e.ParentID)
			}
		case *bridge.ChannelAddEvent:
			createAt, text, nick, isSelfOrSystem = e.CreateAt, e.Text, systemUser, true
			if len(e.Added) > 0 && e.Added[0] != nil && !e.Added[0].Me && e.Added[0].User != uUser {
				ghost := u.createUserFromInfo(e.Added[0])
				u.Srv.Channel(brchannel.ID).Join(ghost) //nolint:errcheck
			}
		case *bridge.ChannelRemoveEvent:
			createAt, text, nick, isSelfOrSystem = e.CreateAt, e.Text, systemUser, true
			if len(e.Removed) > 0 && e.Removed[0] != nil && !e.Removed[0].Me && e.Removed[0].User != uUser {
				ghost := u.createUserFromInfo(e.Removed[0])
				u.Srv.Channel(brchannel.ID).Part(ghost, "")
			}
		case *bridge.ChannelTopicEvent:
			if !u.handleChannelTopicEventWithCursor(u.writeSessionGen.Load(), e, false) { //nolint:contextcheck
				return res, false
			}

			isSelfOrSystem = true
		default:
			continue
		}

		// Skip posts and files already delivered in an overlapping sync or live stream.
		if isSync && msgID != "" {
			if isNewPost && text != "" && u.hasDeliveredID(brchannel.ID, msgID) {
				text = ""
			}

			if len(files) > 0 {
				files = u.filterDeliveredReplayFiles(brchannel.ID, msgID, files)
			}

			if text == "" && len(files) == 0 && eventName != eventChannelPurpose && eventName != eventDMTopic {
				u.recordReplayedID(replayGen, brchannel.ID, msgID, rawFiles)

				continue
			}
		}

		if senderInfo != nil && !senderInfo.Me && !isSystemSender(senderInfo) {
			nick = u.createUserFromInfo(senderInfo).getNick()
		}

		hasServerTime := u.HasCapability("server-time")

		var timeTag, tsStr string

		if hasServerTime {
			timeTag = formatTimeTag(createAt)
		} else {
			tsStr = time.UnixMilli(createAt).Format("2006-01-02 15:04")
		}

		// Print the replay header on the very first valid event we process
		if showReplayHdr && (text != "" || len(files) > 0) {
			dateStr := time.UnixMilli(createAt).Format("2006-01-02 15:04:05")

			target := "matterircd"

			if br.IsDMChannelName(brchannel.Name) {
				target = cmp.Or(dmPeer, nick)
			}

			err := spoof(target, "\x1d\x02Replaying msgs since "+dateStr+"\x02 ("+logSince+")\x1d", "", false, irc.NOTICE)
			if err != nil {
				return res, false
			}

			logger.Infof("Replaying msgs for %s (%s) since %s (%s)", formatReplayChannel(), redactLogID(u.redactLogLevel(), brchannel.ID), dateStr, logSince)

			showReplayHdr = false
		}

		replayLogExcluded := debugEnabled && (u.isLogExcludedSenderFor(br, brCfg, senderInfo, nick, nil) ||
			(isExcludedReplayChan && !isSystemSender(senderInfo) && nick != systemUser))

		hasContext := brCfg.PrefixContext || brCfg.SuffixContext

		var replayContext string
		if hasContext && nick != systemUser {
			replayContext = u.prefixContextFor(br, brchannel.ID, msgID, parentID, "replay", replayLogExcluded)
		}

		isAction := strings.HasPrefix(text, "\x01ACTION ") && strings.HasSuffix(text, "\x01")
		if isAction {
			text = text[8 : len(text)-1]
		}

		coloredText, hasColoredReply := colorizeReplyContext(text, parentID, brCfg.ReplyContextColor)

		replayTarget := replayChannelTarget

		if isDMReplay {
			myNick := u.getNick()
			if nick == myNick && dmPeer != "" {
				replayTarget = dmPeer
			} else {
				replayTarget = myNick
			}
		}

		wrapLimit := u.replayWrapLimit(nick, replayTarget, replayContext, tsStr, isAction, hasColoredReply, hardLineSplit)

		textToProcess := utils.WrapMessage(coloredText, wrapLimit, hardLineSplit)

		lines := collectProcessedLines(textToProcess, opts)
		replyContextOpen := false

		suffixOnly := !brCfg.PrefixContext && brCfg.SuffixContext
		showMulti := brCfg.ShowContextMulti
		firstFileIdx, lastFileIdx := nonNilFileBounds(files)

		for i, line := range lines {
			if hasColoredReply {
				prevLine := line

				line, replyContextOpen = keepReplyContextColor(line, replyContextOpen, brCfg.ReplyContextColor)
				if line == "" && prevLine != "" {
					continue
				}
			}

			if nick == systemUser && line != "" {
				line = "\x1d" + line + "\x1d"
			}

			// Safely unwrap per-line CTCP actions if any remained inside a multi-line message.
			lineAction := isAction
			if !lineAction && strings.HasPrefix(line, "\x01ACTION ") && strings.HasSuffix(line, "\x01") {
				lineAction = true
				line = line[8 : len(line)-1]
			}

			var replayMsg string

			switch {
			case hasContext && nick != systemUser:
				var threadMsgID string

				showContext := showMulti || (!suffixOnly && i == 0) || (suffixOnly && lastFileIdx == -1 && i == len(lines)-1)
				if showContext {
					threadMsgID = replayContext
				}

				if i == 0 && !showMulti && brCfg.PrefixContext && threadMsgID != "" && isTableTopBorder(line) {
					err := spoof(nick, u.formatContextMessageFor(br, tsStr, threadMsgID, ""), timeTag, replayLogExcluded)
					if err != nil {
						return res, false
					}

					threadMsgID = ""
				}

				replayMsg = u.formatContextMessageFor(br, tsStr, threadMsgID, line)
			case tsStr != "":
				replayMsg = "[" + tsStr + "] " + line
			default:
				replayMsg = line
			}

			// Re-wrap the entire payload
			if lineAction {
				replayMsg = "\x01ACTION " + replayMsg + "\x01"
			}

			err := spoof(nick, replayMsg, timeTag, replayLogExcluded)
			if err != nil {
				return res, false
			}
		}

		fileContext := replayContext
		fileContextReady := hasContext && nick != systemUser

		for i, f := range files {
			if f == nil {
				continue
			}

			fileMsg := formatFileDownloadMessage(f, fc)

			if hasContext {
				var threadMsgID string

				showContext := showMulti || (!suffixOnly && len(lines) == 0 && i == firstFileIdx) || (suffixOnly && i == lastFileIdx)
				if showContext {
					if !fileContextReady {
						fileContext = u.prefixContextFor(br, brchannel.ID, msgID, parentID, "replay_file", replayLogExcluded)
						fileContextReady = true
					}

					threadMsgID = fileContext
				}

				fileMsg = u.formatContextMessageFor(br, tsStr, threadMsgID, fileMsg)
			} else if tsStr != "" {
				fileMsg = "[" + tsStr + "] " + fileMsg
			}

			err := spoof(nick, fileMsg, timeTag, replayLogExcluded)
			if err != nil {
				return res, false
			}
		}

		if len(lines) == 0 && lastFileIdx == -1 {
			continue
		}

		if msgID != "" {
			if isSync {
				u.recordReplayedID(replayGen, brchannel.ID, msgID, rawFiles)
			}

			u.recordSeenID(brchannel.ID, parentID, false)

			if len(lines) > 0 || lastFileIdx != -1 {
				u.recordSeenID(brchannel.ID, msgID, isNewPost)
			}

			if len(files) > 0 {
				u.recordDeliveredFiles(brchannel.ID, msgID, files)
			}
		}

		res.messages++

		if !isSelfOrSystem && text != "" {
			direct, broadcast := classifyReplayMention(text, mentionNicks...)
			if direct {
				res.directMentions++
			} else if broadcast {
				res.broadcastMentions++
			}
		}
	}

	if !showReplayHdr && br.IsDMChannelName(brchannel.Name) {
		if dmNick, isDM := u.resolveDMTopicTargetFor(ctx, br, brchannel.ID, ""); isDM && dmNick != "" {
			u.maybePushDMTopicFor(ctx, br, brchannel.ID, dmNick)
		}
	}

	err := u.flushOutboundContext(ctx)
	if err != nil {
		return res, false
	}

	return res, true
}

func (u *User) MsgUser(toUser *User, msg string) {
	if toUser == nil {
		return
	}

	_ = u.Encode(&irc.Message{
		Prefix:        toUser.Prefix(),
		Command:       irc.PRIVMSG,
		Params:        []string{u.getNick()},
		Trailing:      msg,
		EmptyTrailing: true,
	})
}

func formatTimeTag(createAt int64) string {
	if createAt <= 0 {
		return ""
	}

	return "@time=" + time.UnixMilli(createAt).UTC().Format("2006-01-02T15:04:05.000Z")
}

func formatLiveTimeTag(createAt int64, eventType string) string {
	// Only backdate new messages; edits, deletes, reactions, etc. carry the
	// original post's CreateAt and should display at the time of the update.
	if eventType != "" && eventType != "posted" {
		return ""
	}

	if createAt <= 0 || time.Since(time.UnixMilli(createAt)) <= 60*time.Second {
		return ""
	}

	return formatTimeTag(createAt)
}

func (u *User) MsgSpoofUser(sender *User, rcvuser string, text string, maxlen ...int) {
	_ = u.msgSpoofUserTime(sender, rcvuser, text, "", maxlen...)
}

func (u *User) msgSpoofDMTime(sender, receiver *bridge.UserInfo, text, timeTag string, maxlen ...int) error {
	return u.msgSpoofDMTimeSkipLog(sender, receiver, text, timeTag, nil, maxlen...)
}

func (u *User) dmWirePrefixAndTarget(sender, receiver *bridge.UserInfo) (*irc.Prefix, string) {
	if sender == nil {
		return nil, u.getNick()
	}

	var (
		from   *User
		target string
	)

	if sender.Me {
		from = u
		if receiver == nil || receiver.Me {
			target = u.getNick()
		} else {
			target = u.createUserFromInfo(receiver).getNick()
		}
	} else {
		from = u.createUserFromInfo(sender)
		target = u.getNick()
	}

	fromNick := from.getNick()

	return &irc.Prefix{
		Name: fromNick,
		User: cmp.Or(from.getIdent(), fromNick),
		Host: from.getHost(),
	}, target
}

func (u *User) msgSpoofDMTimeSkipLog(sender, receiver *bridge.UserInfo, text, timeTag string, skipLog *bool, maxlen ...int) error {
	if sender == nil {
		return nil
	}

	if sender.Me {
		if receiver == nil || receiver.Me {
			return u.msgSpoofUserTimeSkipLog(u, u.getNick(), text, timeTag, skipLog, maxlen...)
		}

		// Outbound DM (e.g. from history replay): spoof as us targeting their nick.
		return u.msgSpoofUserTimeSkipLog(u, u.createUserFromInfo(receiver).getNick(), text, timeTag, skipLog, maxlen...)
	}

	return u.msgSpoofUserTimeSkipLog(u.createUserFromInfo(sender), u.getNick(), text, timeTag, skipLog, maxlen...)
}

func (u *User) msgSpoofUserTime(sender *User, rcvuser, text, timeTag string, maxlen ...int) error {
	return u.msgSpoofUserTimeSkipLog(sender, rcvuser, text, timeTag, nil, maxlen...)
}

func (u *User) msgSpoofUserTimeSkipLog(sender *User, rcvuser, text, timeTag string, skipLog *bool, maxlen ...int) error {
	if sender == nil {
		return nil
	}

	hardLineSplit := u.cfg.Current().HardLineSplit

	limit := u.maxLineLength()
	if len(maxlen) > 0 && maxlen[0] > 0 {
		limit = maxlen[0]
	}

	senderNick := sender.getNick()
	prefix := irc.Prefix{
		Name: senderNick,
		User: cmp.Or(sender.getIdent(), senderNick),
		Host: sender.getHost(),
	}

	msg := irc.Message{
		Prefix:        &prefix,
		Command:       irc.PRIVMSG,
		Params:        []string{rcvuser},
		EmptyTrailing: true,
	}

	if timeTag != "" && u.HasCapability("server-time") {
		msg.Prefix = nil
		msg.Command = buildServerTimeCommand(timeTag, &prefix, irc.PRIVMSG)
	}

	if hardLineSplit {
		wireBudget := wireTextBudget(&prefix, irc.PRIVMSG, rcvuser, u.maxLineLength())
		if wireBudget > 0 {
			limit = min(limit, wireBudget)
		}
	}

	isAction := strings.HasPrefix(text, "\x01ACTION ") && strings.HasSuffix(text, "\x01")
	if isAction {
		text = text[8 : len(text)-1]
		limit = max(limit-len("\x01ACTION \x01"), 1)
	}

	text = wrapWireLine(text, limit, hardLineSplit)

	if skipLog != nil {
		return u.encodeLinesWithSkip(msg, text, isAction, *skipLog)
	}

	return u.encodeLines(msg, text, isAction)
}

//nolint:funlen,gocyclo
func (u *User) syncChannelFor(ctx context.Context, br bridge.Bridger, id string, name string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	if br == nil || u.currentBridge() != br {
		return context.Canceled
	}

	// Populate channel members synchronously before ch.Join(u): Join atomically
	// emits JOIN + RPL_NAMREPLY (353) + RPL_ENDOFNAMES (366), and later BatchJoin
	// calls do not send JOIN frames, so deferring member resolution past Join
	// would leave IRC client nick lists / tab-completion incomplete until /NAMES.
	batchUsers, err := u.resolveChannelUsers(ctx, br, id)
	if err != nil {
		if ctx.Err() != nil || u.currentBridge() != br {
			return context.Canceled
		}

		logger.Error(u.redactErrForLog(err))

		return err
	}

	srv := u.Srv

	// create and join the users
	u.addUsersToChannel(batchUsers, "&users", "&users")
	u.addUsersToChannel(batchUsers, name, id)

	fc := br.FormatterConfig()
	customEmoji := fc.CustomEmoji
	disableEmoji := fc.DisableEmoji
	disableMarkdown := fc.DisableMarkdown
	inlineCode := fc.MarkdownInlineCode

	// add myself ONLY if I am actually a member and permitted by join rules
	for range 2 {
		if ctx.Err() != nil || u.currentBridge() != br {
			return context.Canceled
		}

		ch := srv.Channel(id)
		if !br.IsChannelMember(id) || ch.HasUser(u) || !u.mayJoinFor(br, id) {
			break
		}

		if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
			level := u.redactLogLevel()
			logger.Tracef("syncChannel adding myself to %s (id: %s)", redactLogChannel(level, name), redactLogID(level, id))
		}

		joinErr := ch.Join(u)
		if errors.Is(joinErr, errChannelUnlinked) {
			continue
		}

		svc, _ := srv.HasUser(br.Protocol())

		rawTopic := br.Topic(ctx, ch.ID())
		if ctx.Err() != nil || u.currentBridge() != br {
			return context.Canceled
		}

		topic := utils.FormatMarkdownAndEmojiWithOpts(rawTopic, utils.ProcessMessageOpts{
			DisableMarkdown: disableMarkdown,
			DisableEmoji:    disableEmoji,
			BlockquoteChar:  blockQuoteCharDefault,
			InlineCodeChar:  inlineCode,
			LinkText:        fc.MarkdownLinkText,
			LinkURL:         fc.MarkdownLinkURL,
			CustomEmoji:     customEmoji,
			Unicode:         fc.Unicode,
		})

		ch.Topic(svc, topic)

		break
	}

	return nil
}

func (u *User) logMayJoinMatch(rule int, allowed bool, chName string, match []string) {
	if !logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
		return
	}

	level := u.redactLogLevel()
	logger.Tracef("mayjoin %d %t ch: %s, match: %s", rule, allowed, redactLogChannel(level, chName), redactStringSliceForLog(level, match, redactLogChannel))
}

//nolint:gocyclo
func (u *User) mayJoinFor(br bridge.Bridger, channelID string) bool {
	if br == nil {
		return false
	}

	ch := u.Srv.Channel(channelID)

	brCfg := br.BridgeConfig()
	jo := brCfg.JoinOnly
	ji := brCfg.JoinInclude
	je := brCfg.JoinExclude

	// If no join restrictions are configured, allow instantly
	if len(jo) == 0 && len(ji) == 0 && len(je) == 0 {
		return true
	}

	switch {
	// If we have joinonly channels specified and it matches, join
	case len(jo) != 0 && u.stringInRegexp(ch.String(), jo):
		u.logMayJoinMatch(0, true, ch.String(), jo)
		return true
	// if we have joinonly channels specified we are only allowed to join those
	case len(jo) != 0 && !u.stringInRegexp(ch.String(), jo):
		u.logMayJoinMatch(0, false, ch.String(), jo)
		return false
	// we only have exclude, do not join if in exclude
	case len(ji) == 0 && len(je) != 0:
		mayjoin := !u.stringInRegexp(ch.String(), je)
		u.logMayJoinMatch(1, mayjoin, ch.String(), je)

		return mayjoin
	// nothing specified, everything may join
	case len(ji) == 0 && len(je) == 0:
		if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
			logger.Tracef("mayjoin 2 true ch: %s, both empty", redactLogChannel(u.redactLogLevel(), ch.String()))
		}

		return true
	// if we don't have joinexclude, then joininclude behaves as joinonly
	case len(ji) != 0 && len(je) == 0:
		mayjoin := u.stringInRegexp(ch.String(), ji)
		u.logMayJoinMatch(3, mayjoin, ch.String(), ji)

		return mayjoin
	// joininclude overrides the joinexclude
	case len(ji) != 0 && len(je) != 0:
		// if explicit in ji we also may join
		mayjoin := u.stringInRegexp(ch.String(), ji)
		if mayjoin {
			u.logMayJoinMatch(4, mayjoin, ch.String(), ji)
			return true
		}
		// otherwise evaluate against joinexclude
		mayjoin = !u.stringInRegexp(ch.String(), je)
		u.logMayJoinMatch(4, mayjoin, ch.String(), je)

		return mayjoin
	}

	if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
		level := u.redactLogLevel()
		logger.Tracef("mayjoin default false ch: %s, ji: %s, je: %s",
			redactLogChannel(level, ch.String()),
			redactStringSliceForLog(level, ji, redactLogChannel),
			redactStringSliceForLog(level, je, redactLogChannel))
	}

	return false
}

// hasSharedCfg reports whether the bridge takes the options of config.SharedConfig.
func (u *User) hasSharedCfg() bool {
	return u.hasSharedCfgFor(u.currentBridge())
}

func (u *User) hasSharedCfgFor(br bridge.Bridger) bool {
	if br == nil {
		return false
	}

	if sc, ok := br.(bridge.SharedConfigurer); ok {
		return sc.SharedConfig() != nil
	}

	proto := br.Protocol()

	return proto == serviceMattermost || proto == serviceMatrix || proto == serviceSlack || proto == serviceMsTeams || proto == serviceGoogleChat || proto == serviceRocketChat || proto == serviceSignal || proto == serviceWhatsApp
}

// sharedCfg returns the shared options of the bridge's protocol.
func (u *User) sharedCfg() *config.SharedConfig {
	return u.sharedCfgFor(u.currentBridge())
}

func (u *User) sharedCfgFor(br bridge.Bridger) *config.SharedConfig {
	if br != nil {
		if sc, ok := br.(bridge.SharedConfigurer); ok {
			if cfg := sc.SharedConfig(); cfg != nil {
				return cfg
			}
		}

		return u.sharedCfgForProtocol(br.Protocol())
	}

	return u.sharedCfgForProtocol("")
}

func (u *User) sharedCfgForProtocol(protocol string) *config.SharedConfig {
	if u.cfg == nil {
		return nil
	}

	switch protocol {
	case serviceMatrix:
		return &u.cfg.Matrix().SharedConfig
	case serviceSlack:
		return &u.cfg.Slack().SharedConfig
	case serviceMsTeams:
		return &u.cfg.MSTeams().SharedConfig
	case serviceGoogleChat:
		return &u.cfg.GoogleChat().SharedConfig
	case serviceRocketChat:
		return &u.cfg.RocketChat().SharedConfig
	case serviceSignal:
		return &u.cfg.Signal().SharedConfig
	case serviceWhatsApp:
		return &u.cfg.WhatsApp().SharedConfig
	default:
		return &u.cfg.Mattermost().SharedConfig
	}
}

func (u *User) isReplayExcluded(brchannel *bridge.ChannelInfo, channelName string) bool {
	return u.isReplayExcludedFor(u.currentBridge(), brchannel, channelName)
}

func (u *User) isReplayExcludedFor(br bridge.Bridger, brchannel *bridge.ChannelInfo, channelName string) bool {
	if br == nil || !u.hasSharedCfgFor(br) {
		return false
	}

	re := u.sharedCfgFor(br).ReplayExclude
	if len(re) == 0 {
		return false
	}

	targets := [...]string{channelName, brchannel.Name, brchannel.DisplayName}

	for _, target := range targets {
		if target == "" {
			continue
		}

		clean := strings.TrimLeft(target, "#~")
		if u.stringInRegexp(clean, re) || u.stringInRegexp("#"+clean, re) || u.stringInRegexp("~"+clean, re) {
			return true
		}
	}

	return false
}

func (u *User) isValidServer(server, protocol string) bool {
	var restrict []string

	switch protocol {
	case serviceMattermost:
		restrict = u.cfg.Mattermost().Bridge.Restrict

	case serviceSlack:
		restrict = u.cfg.Slack().Bridge.Restrict

	case serviceMatrix:
		restrict = u.cfg.Matrix().Bridge.Restrict

	case serviceMastodon:
		restrict = u.cfg.Mastodon().Bridge.Restrict

	case serviceMsTeams:
		restrict = u.cfg.MSTeams().Bridge.Restrict

	case serviceGoogleChat:
		restrict = u.cfg.GoogleChat().Bridge.Restrict

	case serviceRocketChat:
		restrict = u.cfg.RocketChat().Bridge.Restrict
	case serviceSignal:
		restrict = u.cfg.Signal().Bridge.Restrict
	case serviceWhatsApp:
		restrict = u.cfg.WhatsApp().Bridge.Restrict

	default:
		return true
	}

	if len(restrict) == 0 {
		return true
	}

	if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		level := u.redactLogLevel()
		logger.Debugf("restrict: %v", redactStringSliceForLog(level, restrict, func(l config.RedactLogLevel, h string) string {
			return u.redactLogHost(l, h)
		}))
	}

	return slices.Contains(restrict, server)
}

// serviceForPass picks the bridge for a PASS by matching its first word against
// each bridge's Restrict list. Mattermost wins when a server is listed in several
// lists, and an empty result means no Restrict entry matched.
func (u *User) serviceForPass(pass []string) string {
	if len(pass) == 0 {
		return ""
	}

	rc := u.cfg.Current()
	candidates := [...]struct {
		service string
		cfg     *config.BridgeConfig
	}{
		{serviceMattermost, &rc.Mattermost.Bridge},
		{serviceMatrix, &rc.Matrix.Bridge},
		{serviceSlack, &rc.Slack.Bridge},
		{serviceMastodon, &rc.Mastodon.Bridge},
		{serviceMsTeams, &rc.MSTeams.Bridge},
		{serviceGoogleChat, &rc.GoogleChat.Bridge},
		{serviceRocketChat, &rc.RocketChat.Bridge},
		{serviceSignal, &rc.Signal.Bridge},
		{serviceWhatsApp, &rc.WhatsApp.Bridge},
	}

	for _, c := range candidates {
		if !c.cfg.Disable && slices.Contains(c.cfg.Restrict, pass[0]) {
			return c.service
		}
	}

	return ""
}

func (u *User) setCredentials(cred bridge.Credentials) {
	u.eventLoopMutex.Lock()
	u.Credentials = cred
	u.eventLoopMutex.Unlock()
}

func (u *User) getCredentials() bridge.Credentials {
	u.eventLoopMutex.Lock()
	cred := u.Credentials
	u.eventLoopMutex.Unlock()

	return cred
}

func (u *User) openBridge(protocol string, eventChan chan *bridge.Event, onSynced func(), onWsError func(error)) (bridge.Bridger, error) {
	cred := u.getCredentials()

	switch protocol {
	case serviceMastodon:
		return mastodon.New(u.ctx, u.cfg, cred, eventChan, onSynced, onWsError)
	case serviceMatrix:
		br, _, err := matrix.New(u.ctx, u.cfg, cred, eventChan, onSynced, onWsError)

		return br, err
	case serviceSlack:
		return slack.New(u.ctx, u.cfg, cred, eventChan, onSynced, onWsError)
	case serviceMattermost:
		br, _, err := mattermost.New(u.ctx, u.cfg, cred, eventChan, onSynced, onWsError)

		return br, err
	case serviceMsTeams:
		onAuthPrompt := func(prompt msteamsclient.AuthPrompt) {
			mins := max(prompt.ExpiresIn/60, 1)
			u.sendServerNotice(
				fmt.Sprintf("To sign in to Microsoft Teams, open %s and enter code %s (expires in %d min)", prompt.VerificationURI, prompt.UserCode, mins),
				serviceMsTeams,
			)
		}

		br, _, err := msteams.New(u.ctx, u.cfg, cred, eventChan, onSynced, onWsError, onAuthPrompt)

		return br, err
	case serviceGoogleChat:
		onAuthPrompt := func(prompt googlechatclient.AuthPrompt) {
			u.sendRedactedServerNotice(prompt.Message, serviceGoogleChat)
		}

		br, _, err := googlechat.New(u.ctx, u.cfg, cred, eventChan, onSynced, onWsError, onAuthPrompt)

		return br, err
	case serviceRocketChat:
		br, _, err := rocketchat.New(u.ctx, u.cfg, cred, eventChan, onSynced, onWsError)

		return br, err
	case serviceSignal:
		br, _, err := signal.New(u.ctx, u.cfg, cred, eventChan, onSynced, onWsError)

		return br, err
	case serviceWhatsApp:
		br, _, err := whatsapp.New(u.ctx, u.cfg, cred, eventChan, onSynced, onWsError)

		return br, err
	default:
		return nil, fmt.Errorf("unknown protocol %q", protocol)
	}
}

func (u *User) isServiceDisabled(protocol string) bool {
	if u.cfg == nil {
		return false
	}

	rc := u.cfg.Current()

	switch protocol {
	case serviceMattermost:
		return rc.Mattermost.Bridge.Disable
	case serviceMatrix:
		return rc.Matrix.Bridge.Disable
	case serviceSlack:
		return rc.Slack.Bridge.Disable
	case serviceMastodon:
		return rc.Mastodon.Bridge.Disable
	case serviceMsTeams:
		return rc.MSTeams.Bridge.Disable
	case serviceGoogleChat:
		return rc.GoogleChat.Bridge.Disable
	case serviceRocketChat:
		return rc.RocketChat.Bridge.Disable
	case serviceSignal:
		return rc.Signal.Bridge.Disable
	case serviceWhatsApp:
		return rc.WhatsApp.Bridge.Disable
	default:
		return false
	}
}

func drainEventChan(ch chan *bridge.Event) {
	if ch == nil {
		return
	}

	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		default:
			return
		}
	}
}

func (u *User) flushBridgeStateFor(br bridge.Bridger) {
	u.flushLastViewedAt()
	u.saveGlobalLastEventTimeFor(br, u.lastEventTime.Load())
	u.flushRepliedThreadsFor(br)
	u.flushShortIDsFor(br)
}

// stopAndLogoutBridge stops sync workers, background tasks, and the event loop
// before calling br.Logout so bridges (notably SQLite/E2EE stores) are not torn
// down while active workers or handlers are still calling br.* methods.
func (u *User) stopAndLogoutBridge(br bridge.Bridger) {
	u.cancelDisconnectTimer()
	u.stopSyncWorkers()
	u.stopEventLoop()

	u.eventLoopMutex.Lock()
	eventChan := u.eventChan
	u.eventLoopMutex.Unlock()

	// Drain any buffered events so br.Logout's LogoutEvent send has full buffer
	// headroom and does not stall on its 1s fallback timer now that the loop stopped.
	drainEventChan(eventChan)

	u.finishOutboundSession()
	u.flushBridgeStateFor(br)

	u.eventLoopMutex.Lock()
	if u.br == br {
		u.setBridgeLocked(nil)
	}
	u.eventLoopMutex.Unlock()

	// Wait for an away notice already past its bridge check; later ones see u.br == nil.
	func() {
		u.awaySendMu.Lock()
		defer u.awaySendMu.Unlock()
	}()

	_ = br.Logout(u.ctx)

	drainEventChan(eventChan)
}

func (u *User) teardownPreviousBridge() bool {
	prevBr := u.currentBridge()
	if prevBr == nil {
		return false
	}

	u.away.Store(false)
	u.stopAndLogoutBridge(prevBr)
	u.lastEventTime.Store(0)
	u.resetSavedGlobalLastEvent()
	u.resetReplayState()
	u.resetSessionState()

	for _, ch := range u.Channels() {
		ch.Part(u, "")
	}

	if srv, ok := u.Srv.(*server); ok {
		srv.sweep(nil)
	}

	u.restoreClientIdentity()

	return true
}

func (u *User) restoreClientIdentity() {
	oldID, changed := u.resetClientIdentity()
	if !changed {
		return
	}

	if srv, ok := u.Srv.(*server); ok {
		srv.rekeyUser(u, oldID)
	}
}

func (u *User) initBridgeIdentity(br bridge.Bridger) {
	if info := br.GetMe(); info != nil {
		oldID := u.setIdentity(info)
		if srv, ok := u.Srv.(*server); ok {
			srv.rekeyUser(u, oldID)
		}

		return
	}

	u.infoMu.Lock()
	if u.UserInfo != nil {
		u.Me = true
	}
	u.infoMu.Unlock()
}

func (u *User) initBridgeDB(br bridge.Bridger, protocol string) error {
	db := u.getDB(protocol)
	if db == nil {
		u.loadRepliedThreadsFor(br, protocol)

		return nil
	}

	bucket := u.dbBucketNameFor(protocol)

	err := db.Update(func(tx *bolt.Tx) error {
		_, err2 := tx.CreateBucketIfNotExists(bucket)
		if err2 != nil {
			return err2
		}

		u.migrateGlobalLastEvent(tx, protocol)

		return nil
	})
	if err != nil {
		return err
	}

	u.loadRepliedThreadsFor(br, protocol)

	return nil
}

//nolint:funlen
func (u *User) loginTo(protocol string) error {
	if u.isServiceDisabled(protocol) {
		return fmt.Errorf("%s support is disabled", protocol)
	}

	hadPrev := u.teardownPreviousBridge()
	restoreServices := func() {
		if hadPrev && u.ctx.Err() == nil {
			u.createLoginServices()
		}
	}

	u.resetConnTracking(time.Now().Round(0))
	u.resetLoginReady()
	u.initialSyncDone.Store(false)
	u.channelsBackfilled.Store(false)
	u.usersLoadDone.Store(false)

	now := time.Now()
	u.loginStart.Store(&now)
	u.userLoadStart.Store(&now)
	u.pendingInitialStatus.Store(nil)

	// Reset the event loop and session trackers in case this User struct is recycled.
	// The new channel and session context have to be in place before the bridge starts:
	// it calls addUsersToChannels, which hands the channel to the event loop and sync workers.
	u.eventLoopMutex.Lock()
	u.eventLoopStarted = false
	u.lastSync = time.Time{}
	u.beginBridgeSessionLocked()
	bridgeGen := u.bridgeSessionGen
	u.eventChan = make(chan *bridge.Event, eventChanBufferSize)
	eventChan := u.eventChan
	u.eventLoopMutex.Unlock()

	onSynced := func() {
		if !u.isBridgeSessionCurrent(bridgeGen) {
			return
		}

		u.addUsersToChannelsFor(bridgeGen)
	}
	onWsError := func(err error) {
		if !u.isBridgeSessionCurrent(bridgeGen) {
			return
		}

		u.handleBridgeWsErrorFor(protocol, err)
	}

	br, err := u.openBridge(protocol, eventChan, onSynced, onWsError)
	if err != nil {
		u.stopSyncWorkers()

		u.eventLoopMutex.Lock()
		u.setBridgeLocked(nil)
		u.eventLoopMutex.Unlock()

		restoreServices()

		return err
	}

	// Only publish the bridge when the user is still connected. Otherwise Quit has
	// run already, it has never seen this bridge and nobody else would log it out.
	if br == nil || u.ctx.Err() != nil {
		u.stopSyncWorkers()
		u.stopEventLoop()

		if br != nil {
			drainEventChan(eventChan)

			_ = br.Logout(u.ctx)

			drainEventChan(eventChan)
		}

		restoreServices()

		return errors.New("login aborted: user disconnected")
	}

	// abandons the new bridge, it will never be used. Same order as logoutFrom: addUsersToChannels
	// may have started the event loop already, it has to be done before the bridge is dropped.
	abort := func(err error) error {
		u.loginReady.Store(false)
		u.initialSyncDone.Store(false)
		u.channelsBackfilled.Store(false)
		u.stopAndLogoutBridge(br)
		u.clearLoginReady()
		u.lastEventTime.Store(0)
		u.resetSavedGlobalLastEvent()
		u.resetReplayState()
		u.resetSessionState()

		u.eventLoopMutex.Lock()
		u.lastSync = time.Time{}
		u.eventLoopMutex.Unlock()

		u.restoreClientIdentity()
		restoreServices()

		return err
	}

	u.initBridgeIdentity(br)

	u.lastEventTime.Store(0)
	u.resetSavedGlobalLastEvent()

	err = u.initBridgeDB(br, protocol)
	if err != nil {
		return abort(err)
	}

	u.eventLoopMutex.Lock()
	if u.ctx.Err() != nil {
		u.eventLoopMutex.Unlock()

		return abort(errors.New("login aborted: user disconnected"))
	}

	u.setBridgeLocked(br)
	u.eventLoopMutex.Unlock()

	u.markConnectedSince(time.Now().Round(0))

	u.syncInitialStatusFor(br)

	if u.ctx.Err() != nil {
		return errors.New("login aborted: user disconnected")
	}

	u.pruneInactiveServices(protocol)

	return nil
}

func (u *User) syncInitialStatusFor(br bridge.Bridger) {
	syncCtx, doneSync, ok := u.enterSyncTask(br)
	if !ok {
		return
	}
	defer doneSync()

	u.syncInitialSelfStatusWithCtx(syncCtx, br)

	if syncCtx.Err() != nil {
		return
	}

	u.captureInitialOwnStatusWithCtx(syncCtx, br)
}

func (u *User) finishLogin(toUser *User, service string) {
	msg := "login OK"

	if start := u.loginStart.Swap(nil); start != nil {
		d := time.Since(*start)
		u.recordLoginDuration(d)
		msg = fmt.Sprintf("login OK (took %.2fs)", d.Seconds())
	}

	u.respondService(toUser, msg, service)
	u.markLoginReady()
}

//nolint:unparam
func (u *User) logoutFrom(protocol string) error {
	logger.Debug("logging out from", protocol)

	u.away.Store(false)
	u.loginReady.Store(false)
	u.initialSyncDone.Store(false)
	u.channelsBackfilled.Store(false)
	u.usersLoadDone.Store(false)
	u.loginStart.Store(nil)
	u.userLoadStart.Store(nil)
	u.pendingInitialStatus.Store(nil)

	// Don't hold eventLoopMutex while logging out: the logout stops workers and
	// the event loop, which synchronize on eventLoopMutex.
	br := u.currentBridge()
	if br != nil {
		u.stopAndLogoutBridge(br)
	}

	u.eventLoopMutex.Lock()
	u.lastSync = time.Time{}
	u.eventLoopMutex.Unlock()

	u.clearLoginReady()

	u.resetReplayState()
	u.resetSessionState()

	u.Srv.Logout(u)
	u.restoreClientIdentity()
	u.createLoginServices()

	return nil
}

func isTableTopBorder(line string) bool {
	return strings.HasPrefix(line, "┌") || strings.HasPrefix(line, "+-")
}

func (u *User) formatContextMessage(ts, threadMsgID, msg string) string {
	return u.formatContextMessageFor(u.currentBridge(), ts, threadMsgID, msg)
}

func (u *User) formatContextMessageFor(br bridge.Bridger, ts, threadMsgID, msg string) string {
	var formattedMsg string

	var brCfg *config.BridgeConfig
	if br != nil {
		brCfg = br.BridgeConfig()
	}

	switch {
	case brCfg != nil && brCfg.PrefixContext && threadMsgID != "":
		if msg == "" {
			formattedMsg = threadMsgID
		} else {
			formattedMsg = threadMsgID + " " + msg
		}
	case brCfg != nil && brCfg.SuffixContext && threadMsgID != "":
		if msg == "" {
			formattedMsg = threadMsgID
		} else {
			formattedMsg = msg + " " + threadMsgID
		}
	default:
		formattedMsg = msg
	}

	if ts != "" {
		formattedMsg = "[" + ts + "] " + formattedMsg
	}

	return formattedMsg
}

func (u *User) prefixContext(channelID, messageID, parentID, event string) {
	_ = u.prefixContextFor(u.currentBridge(), channelID, messageID, parentID, event)
}

func (u *User) prefixContextFor(br bridge.Bridger, channelID, messageID, parentID, event string, logExcluded ...bool) string {
	if (len(logExcluded) == 0 || !logExcluded[0]) && logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
		level := u.redactLogLevel()
		logger.Tracef("prefixContext ch %s msg %s parent %s event %s", redactLogID(level, channelID), redactLogID(level, messageID), redactLogID(level, parentID), event)
	}

	// If the MessageID was deliberately blanked out (e.g., for system messages),
	// it is impossible to reply to it. Abort and return no thread context.
	if messageID == "" || br == nil {
		return ""
	}

	brCfg := br.BridgeConfig()

	prefixChar := "->"
	if brCfg.ReplyPrefix != "" {
		prefixChar = brCfg.ReplyPrefix
	} else if br.FormatterConfig().Unicode {
		prefixChar = "↪"
	}

	tc := brCfg.ThreadContext
	colorMode := brCfg.ThreadContextColor
	shortenLen := brCfg.ShortenThreadID
	useUnicode := br.FormatterConfig().Unicode

	u.recordSeenID(channelID, parentID, false)
	u.recordSeenID(channelID, messageID, false)

	idPrefix := "@@"
	if brCfg.HideThreadIDPrefix {
		idPrefix = ""
	}

	shortMsgID := u.shortenThreadID(channelID, messageID, shortenLen, useUnicode)

	if parentID == "" {
		return formatSingleThreadContext(colorMode, idPrefix, shortMsgID, messageID)
	}

	shortParentID := u.shortenThreadID(channelID, parentID, shortenLen, useUnicode)

	if !strings.HasSuffix(tc, "+post") || parentID == messageID {
		return formatSingleThreadContext(colorMode, prefixChar+idPrefix, shortParentID, parentID)
	}

	return formatDualThreadContext(colorMode, prefixChar, idPrefix+shortParentID, idPrefix+shortMsgID, parentID, messageID)
}

func (u *User) setBridgeLocked(br bridge.Bridger) {
	u.br = br
	u.resetFilteredMsgIDs()
	u.swapActiveBridge(br)

	if br == nil {
		u.protoStats.Store(nil)
	} else {
		u.protoStats.Store(profStats.protocol(br.Protocol()))
	}
}

func isFederatedProtocol(protocol string) bool {
	return protocol == serviceMatrix || protocol == serviceMastodon
}

func bridgeProtocolOf(br bridge.Bridger) string {
	if br == nil {
		return ""
	}

	return br.Protocol()
}

func effectiveLogIdent(protocol, ident, user string) string {
	if ident == "" && !isFederatedProtocol(protocol) {
		ident = user
	}

	return sanitizeIRCPrefixField(ident)
}

func formatMatrixMXID(ident, host string) string {
	ident = config.NormalizeLogUserKey(ident)
	host = config.NormalizeLogUserKey(host)

	if ident == "" || host == "" {
		return ""
	}

	return "@" + ident + ":" + host
}

func formatLogUserHost(protocol, ident, host string) string {
	ident = config.NormalizeLogUserKey(ident)
	if ident == "" {
		return ""
	}

	host = config.NormalizeLogUserKey(host)
	if host != "" {
		return ident + "@" + host
	}

	if isFederatedProtocol(protocol) {
		return ""
	}

	return ident
}

func matrixMXIDFromUser(user string) string {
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

func isLogExcludedGhost(protocol string, brCfg *config.BridgeConfig, nick, username, user, ident, host string) bool {
	if !brCfg.HasLogExcludeUsers() || (user == "" && strings.EqualFold(nick, systemUser)) || host == serviceName {
		return false
	}

	wireIdent := effectiveLogIdent(protocol, ident, user)
	userHost := formatLogUserHost(protocol, wireIdent, host)

	if isFederatedProtocol(protocol) {
		if protocol == serviceMastodon {
			return brCfg.IsLogExcludedUser(nick, user, userHost)
		}

		mxid := ""
		if protocol == serviceMatrix {
			mxid = cmp.Or(matrixMXIDFromUser(user), formatMatrixMXID(ident, host))
		}

		return brCfg.IsLogExcludedUser(nick, username, user, mxid, userHost)
	}

	return brCfg.IsLogExcludedUser(nick, username, user, ident, userHost)
}

type logExcludedChannelChecker interface {
	IsLogExcludedChannelID(channelID string) bool
}

func (u *User) isLogExcludedChannelIDFor(br bridge.Bridger, brCfg *config.BridgeConfig, channelID string) bool {
	if !brCfg.HasLogExcludeChannels() || channelID == "" {
		return false
	}

	if brCfg.IsLogExcludedChannel(channelID) {
		return true
	}

	if u != nil && u.Srv != nil {
		if ch, ok := u.Srv.HasChannel(channelID); ok && ch != nil && brCfg.IsLogExcludedChannel(ch.String()) {
			return true
		}
	}

	if checker, ok := br.(logExcludedChannelChecker); ok {
		return checker.IsLogExcludedChannelID(channelID)
	}

	return false
}

func isSystemSender(info *bridge.UserInfo) bool {
	return info != nil && info.User == "" && strings.EqualFold(info.Nick, systemUser)
}

func isSystemChannelMessage(event *bridge.ChannelMessageEvent) bool {
	if event == nil {
		return false
	}

	return event.Event == eventChannelPurpose || isSystemSender(event.Sender)
}

func (u *User) resolveGhostForLogExclude(sender *bridge.UserInfo, ghost *User) *User {
	if ghost != nil {
		return ghost
	}

	if sender != nil && sender.User != "" && u != nil && u.Srv != nil {
		found, _ := u.Srv.HasUserID(sender.User)

		return found
	}

	return nil
}

func (u *User) isLogExcludedSenderFor(br bridge.Bridger, brCfg *config.BridgeConfig, sender *bridge.UserInfo, sanitizedNick string, ghost *User) bool {
	if !brCfg.HasLogExcludeUsers() || isSystemSender(sender) || (sender != nil && sender.Host == serviceName) {
		return false
	}

	proto := bridgeProtocolOf(br)
	if isLogExcludedUserInfoForProtocol(proto, brCfg, sender) {
		return true
	}

	if sanitizedNick == "" && sender != nil {
		sanitizedNick = sanitizeUserNickFor(br, sender)
	}

	if sanitizedNick != "" && !strings.EqualFold(sanitizedNick, systemUser) && brCfg.IsLogExcludedUser(sanitizedNick) {
		return true
	}

	if sender != nil && sender.Me {
		return u.isLogExcludedGhostUser(proto, brCfg)
	}

	if resolved := u.resolveGhostForLogExclude(sender, ghost); resolved != nil {
		return resolved.isLogExcludedGhostUser(proto, brCfg)
	}

	return false
}

func (u *User) isLogExcludedFilteredChannel(br bridge.Bridger, brCfg *config.BridgeConfig, channelType, channelID, resolvedChan string, isSystem bool) bool {
	if channelType == "D" || isSystem || !brCfg.HasLogExcludeChannels() {
		return false
	}

	if resolvedChan != "" {
		return brCfg.IsLogExcludedChannel(resolvedChan)
	}

	if br != nil && channelID != "" {
		if name := br.GetChannelName(u.sessionContext(), channelID); name != "" {
			return brCfg.IsLogExcludedChannel(name)
		}
	}

	return false
}

func (u *User) isLogExcludedResolvedChannel(br bridge.Bridger, brCfg *config.BridgeConfig, channelType, channelID string, ch Channel, resolvedName string, isSystem bool) bool {
	if channelType == "D" || isSystem || !brCfg.HasLogExcludeChannels() {
		return false
	}

	if u.isLogExcludedChannelIDFor(br, brCfg, channelID) {
		return true
	}

	if resolvedName != "" && brCfg.IsLogExcludedChannel(resolvedName) {
		return true
	}

	if ch == nil || ch.ID() == "&messages" {
		return false
	}

	return brCfg.IsLogExcludedChannel(ch.String())
}

func (u *User) isLogExcludedResolvedChannelMsg(br bridge.Bridger, brCfg *config.BridgeConfig, event *bridge.ChannelMessageEvent, ch Channel, resolvedName, nick string, ghost *User) bool {
	if u.isLogExcludedSenderFor(br, brCfg, event.Sender, nick, ghost) {
		return true
	}

	return u.isLogExcludedResolvedChannel(br, brCfg, event.ChannelType, event.ChannelID, ch, resolvedName, isSystemChannelMessage(event))
}

func (u *User) logHiddenReaction(br bridge.Bridger, sender *bridge.UserInfo, channelType, channelID, text, reaction string) {
	if logger.Logger.IsLevelEnabled(logrus.DebugLevel) && !u.isLogExcludedChannelSender(br, br.BridgeConfig(), sender, channelType, channelID) {
		if u.redactMessageLogs() {
			logger.Debug("Not showing reaction: " + text + config.RedactLogPayload(reaction))
			return
		}

		logger.Debug("Not showing reaction: " + text + reaction)
	}
}

func (u *User) isLogExcludedChannelMessageFor(br bridge.Bridger, brCfg *config.BridgeConfig, event *bridge.ChannelMessageEvent) bool {
	if event == nil {
		return false
	}

	if u.isLogExcludedSenderFor(br, brCfg, event.Sender, "", nil) {
		return true
	}

	return event.ChannelType != "D" && !isSystemChannelMessage(event) && u.isLogExcludedChannelIDFor(br, brCfg, event.ChannelID)
}

func (u *User) isLogExcludedChannelSender(br bridge.Bridger, brCfg *config.BridgeConfig, sender *bridge.UserInfo, channelType, channelID string) bool {
	if u.isLogExcludedSenderFor(br, brCfg, sender, "", nil) {
		return true
	}

	return channelType != "D" && !isSystemSender(sender) && u.isLogExcludedChannelIDFor(br, brCfg, channelID)
}

func (u *User) currentBridgeLockFree() bridge.Bridger {
	if u == nil || u.UserBridge == nil {
		return nil
	}

	if ptr := u.activeBridge.Load(); ptr != nil {
		return *ptr
	}

	return nil
}

func (u *User) traceBridgeEvent(br bridge.Bridger, event *bridge.Event) {
	if logger.Logger.IsLevelEnabled(logrus.TraceLevel) && !u.isLogExcludedBridgeEventFor(br, bridgeConfigOf(br), event) {
		level := u.redactLogLevel()
		if level.Enabled() {
			logger.Tracef("eventchan %s", formatRedactedBridgeEventWithLevel(level, event))
			return
		}

		logger.Tracef("eventchan %s", spew.Sdump(event))
	}
}

func bridgeConfigOf(br bridge.Bridger) *config.BridgeConfig {
	if br == nil {
		return nil
	}

	return br.BridgeConfig()
}

func isLogExcludedUserInfoForProtocol(protocol string, brCfg *config.BridgeConfig, info *bridge.UserInfo) bool {
	if !brCfg.HasLogExcludeUsers() || info == nil || isSystemSender(info) || info.Host == serviceName {
		return false
	}

	wireIdent := effectiveLogIdent(protocol, info.Ident, info.User)
	userHost := formatLogUserHost(protocol, wireIdent, info.Host)

	if isFederatedProtocol(protocol) {
		if protocol == serviceMastodon {
			return brCfg.IsLogExcludedUser(info.Nick, info.User, userHost)
		}

		mxid := ""
		if protocol == serviceMatrix {
			mxid = cmp.Or(matrixMXIDFromUser(info.User), formatMatrixMXID(info.Ident, info.Host))
		}

		return brCfg.IsLogExcludedUser(info.Nick, info.Username, info.User, mxid, userHost)
	}

	return brCfg.IsLogExcludedUser(info.Nick, info.Username, info.User, info.Ident, userHost)
}

func (u *User) isLogExcludedUserIDFor(br bridge.Bridger, brCfg *config.BridgeConfig, userID string) bool {
	if !brCfg.HasLogExcludeUsers() || userID == "" {
		return false
	}

	if brCfg.IsLogExcludedUser(userID) {
		return true
	}

	if u != nil && u.Srv != nil {
		if ghost, ok := u.Srv.HasUserID(userID); ok && ghost != nil {
			return ghost.isLogExcludedGhostUser(bridgeProtocolOf(br), brCfg)
		}
	}

	return false
}

func (u *User) isLogExcludedMembershipUsers(br bridge.Bridger, brCfg *config.BridgeConfig, actor *bridge.UserInfo, members []*bridge.UserInfo) bool {
	if !brCfg.HasLogExcludeUsers() {
		return false
	}

	if u.isLogExcludedSenderFor(br, brCfg, actor, "", nil) {
		return true
	}

	if len(members) == 0 {
		return false
	}

	matchedAny := false

	for _, member := range members {
		if member == nil {
			continue
		}

		if !u.isLogExcludedSenderFor(br, brCfg, member, "", nil) {
			return false
		}

		matchedAny = true
	}

	return matchedAny
}

func (u *User) isLogExcludedBridgeEvent(brCfg *config.BridgeConfig, event *bridge.Event) bool {
	return u.isLogExcludedBridgeEventFor(u.currentBridgeLockFree(), brCfg, event)
}

func (u *User) isLogExcludedChannelEventFor(br bridge.Bridger, brCfg *config.BridgeConfig, data any) (bool, bool) {
	switch e := data.(type) {
	case *bridge.FileEvent:
		return e != nil && u.isLogExcludedChannelSender(br, brCfg, e.Sender, e.ChannelType, e.ChannelID), true
	case *bridge.ReactionAddEvent:
		return e != nil && u.isLogExcludedChannelSender(br, brCfg, e.Sender, e.ChannelType, e.ChannelID), true
	case *bridge.ReactionRemoveEvent:
		return e != nil && u.isLogExcludedChannelSender(br, brCfg, e.Sender, e.ChannelType, e.ChannelID), true
	case *bridge.TypingEvent:
		return e != nil && u.isLogExcludedChannelSender(br, brCfg, e.Sender, e.ChannelType, e.ChannelID), true
	default:
		return false, false
	}
}

func (u *User) isLogExcludedUserEventFor(br bridge.Bridger, brCfg *config.BridgeConfig, data any) (bool, bool) {
	switch e := data.(type) {
	case *bridge.ChannelAddEvent:
		return e != nil && u.isLogExcludedMembershipUsers(br, brCfg, e.Adder, e.Added), true
	case *bridge.ChannelRemoveEvent:
		return e != nil && u.isLogExcludedMembershipUsers(br, brCfg, e.Remover, e.Removed), true
	case *bridge.UserUpdateEvent:
		return e != nil && u.isLogExcludedSenderFor(br, brCfg, e.User, "", nil), true
	case *bridge.StatusChangeEvent:
		return e != nil && u.isLogExcludedUserIDFor(br, brCfg, e.UserID), true
	case *bridge.ChannelTopicEvent:
		return e != nil && u.isLogExcludedUserIDFor(br, brCfg, e.UserID), true
	default:
		return false, false
	}
}

func (u *User) isLogExcludedBridgeEventFor(br bridge.Bridger, brCfg *config.BridgeConfig, event *bridge.Event) bool {
	if (!brCfg.HasLogExcludeUsers() && !brCfg.HasLogExcludeChannels()) || event == nil {
		return false
	}

	if excluded, handled := u.isLogExcludedChannelEventFor(br, brCfg, event.Data); handled {
		return excluded
	}

	if excluded, handled := u.isLogExcludedUserEventFor(br, brCfg, event.Data); handled {
		return excluded
	}

	switch e := event.Data.(type) {
	case *bridge.ChannelMessageEvent:
		return u.isLogExcludedChannelMessageFor(br, brCfg, e)
	case *bridge.DirectMessageEvent:
		return e != nil && u.isLogExcludedSenderFor(br, brCfg, e.Sender, "", nil)
	case *bridge.ChannelInviteEvent:
		return e != nil && u.isLogExcludedSenderFor(br, brCfg, e.Inviter, "", nil)
	default:
		return false
	}
}

func (u *User) currentBridge() bridge.Bridger {
	if u == nil || u.UserBridge == nil {
		return nil
	}

	u.eventLoopMutex.Lock()
	defer u.eventLoopMutex.Unlock()

	return u.br
}

func (u *User) beginBridgeSessionLocked() {
	if u.sessionCancel != nil {
		u.sessionCancel()
	}

	parent := u.ctx
	if parent == nil {
		parent = context.Background()
	}

	ctx, cancel := context.WithCancel(parent)
	u.sessionCtx = ctx
	u.sessionCancel = cancel
	u.sessionWg = &sync.WaitGroup{}
	u.sessionStopping = false
	u.bridgeSessionGen++
}

func (u *User) sessionContext() context.Context {
	u.eventLoopMutex.Lock()
	ctx := u.sessionCtx
	u.eventLoopMutex.Unlock()

	if ctx != nil {
		return ctx
	}

	if u.ctx != nil {
		return u.ctx
	}

	return context.Background()
}

func (u *User) isSessionStale(br bridge.Bridger, ctx context.Context) bool {
	return u.currentBridge() != br || (ctx != nil && ctx.Err() != nil)
}

func (u *User) isSessionStopping() bool {
	u.eventLoopMutex.Lock()
	stopping := u.sessionStopping
	u.eventLoopMutex.Unlock()

	return stopping
}

func (u *User) enterSyncTask(br bridge.Bridger) (context.Context, func(), bool) {
	u.eventLoopMutex.Lock()

	if u.sessionStopping || br == nil || u.br != br {
		u.eventLoopMutex.Unlock()
		return nil, nil, false
	}

	if u.sessionCtx == nil || u.sessionWg == nil {
		u.beginBridgeSessionLocked()
	}

	ctx := u.sessionCtx
	wg := u.sessionWg

	if ctx != nil && ctx.Err() != nil {
		u.eventLoopMutex.Unlock()
		return nil, nil, false
	}

	wg.Add(1)
	u.eventLoopMutex.Unlock()

	return ctx, wg.Done, true
}

func (u *User) startSyncTask(br bridge.Bridger, fn func(ctx context.Context)) bool {
	ctx, done, ok := u.enterSyncTask(br)
	if !ok {
		return false
	}

	go func() {
		defer done()

		fn(ctx)
	}()

	return true
}

func (u *User) stopSyncWorkers() {
	u.eventLoopMutex.Lock()
	cancel := u.sessionCancel
	wg := u.sessionWg
	u.sessionStopping = true

	if u.loginReadyCh != nil {
		close(u.loginReadyCh)
		u.loginReadyCh = nil
	}

	u.eventLoopMutex.Unlock()

	if cancel != nil {
		cancel()
	}

	u.cancelDisconnectTimer()

	if wg == nil {
		return
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		wg.Wait()
	}()

	timer := time.NewTimer(writeTimeout)
	defer timer.Stop()

	select {
	case <-done:
	case <-timer.C:
		logger.Warn("sync workers did not stop in time")
	}
}

// stopEventLoop ends the event loop, if there is one, and waits for it to finish the event it is
// handling: that uses the bridge, which the caller is about to drop. No new loop is started after this.
// Callers that come in while the loop is still stopping wait for it as well, later ones return at once.
func (u *User) stopEventLoop() {
	u.eventLoopMutex.Lock()
	stop, done := u.eventLoopStop, u.eventLoopDone
	u.eventLoopStarted = true
	u.eventLoopMutex.Unlock()

	if stop == nil {
		return
	}

	stop()

	timer := time.NewTimer(writeTimeout)
	defer timer.Stop()

	select {
	case <-done:
		// Only forget the loop once it is gone, and not a newer one.
		u.eventLoopMutex.Lock()
		if u.eventLoopDone == done {
			u.eventLoopStop, u.eventLoopDone = nil, nil
		}
		u.eventLoopMutex.Unlock()
	case <-timer.C:
		logger.Warn("the event loop did not stop in time")
	}
}

// lastViewedMaxDelay is the maximum random delay before the server is told that a channel has been read.
var lastViewedMaxDelay = 3 * time.Second

func (u *User) markPendingReplay(channels []*bridge.ChannelInfo) uint64 {
	if len(channels) == 0 {
		return u.currentReplayGen()
	}

	var needSnap []string

	u.pendingReplayMu.Lock()
	gen := u.replayGen

	if u.pendingReplay == nil {
		u.pendingReplay = make(map[string]int, len(channels))
	}

	if u.replayGates == nil {
		u.replayGates = make(map[string]*replayGate, len(channels))
	}

	for _, ch := range channels {
		if ch == nil || ch.ID == "" {
			continue
		}

		prevCount := u.pendingReplay[ch.ID]
		u.pendingReplay[ch.ID] = prevCount + 1

		if prevCount == 0 {
			u.resetReplayGateLocked(ch.ID)
		} else {
			u.markStaleHeldLocked(u.replayGates[ch.ID])
		}

		if _, ok := u.savedSinceSnap[ch.ID]; !ok {
			needSnap = append(needSnap, ch.ID)
		}
	}

	u.pendingReplayMu.Unlock()

	if len(needSnap) == 0 {
		return gen
	}

	snaps := u.snapshotSavedSince(needSnap)
	if len(snaps) == 0 {
		return gen
	}

	u.pendingReplayMu.Lock()
	u.storeSavedSinceSnapsLocked(gen, snaps)
	u.pendingReplayMu.Unlock()

	return gen
}

func (u *User) storeSavedSinceSnapsLocked(gen uint64, snaps map[string]savedSinceSnapshot) {
	if gen != u.replayGen {
		return
	}

	if u.savedSinceSnap == nil {
		u.savedSinceSnap = make(map[string]savedSinceSnapshot, len(snaps))
	}

	for id, snap := range snaps {
		if u.pendingReplay[id] > 0 {
			if _, exists := u.savedSinceSnap[id]; !exists {
				u.savedSinceSnap[id] = snap
			}
		}
	}
}

func (u *User) snapshotSavedSince(channelIDs []string) map[string]savedSinceSnapshot {
	if len(channelIDs) == 0 {
		return nil
	}

	if u.cfg != nil && normalizeReplayStrategy(u.sharedCfg().ReplayStrategy) == replayStrategyServer {
		return nil
	}

	target, ok := u.currentLastViewedTarget()
	if !ok {
		return nil
	}

	u.flushLastViewedAt()

	snaps := make(map[string]savedSinceSnapshot, len(channelIDs))
	bucketName := []byte(target.bucket)
	legacyName := []byte(target.legacy)

	u.lastViewedFlushMu.RLock()
	defer u.lastViewedFlushMu.RUnlock()

	err := target.db.View(func(tx *bolt.Tx) error {
		primary := tx.Bucket(bucketName)
		legacy := tx.Bucket(legacyName)

		for _, id := range channelIDs {
			ts, inDB := readSavedSinceFromBuckets(primary, legacy, id)
			snaps[id] = savedSinceSnapshot{since: ts, inDB: inDB}
		}

		return nil
	})
	if err != nil {
		return nil
	}

	// Merge any still-pending high-water marks for this target (e.g., requeued after a failed flush)
	// so replay snapshots do not freeze a stale BoltDB boundary.
	u.lastViewedMu.Lock()

	if targetPending := u.pendingLastViewed[target]; len(targetPending) > 0 {
		for _, id := range channelIDs {
			if pendingTS, ok := targetPending[id]; ok {
				snap := snaps[id]
				if !snap.inDB || pendingTS > snap.since {
					snap.since = pendingTS
					snap.inDB = true
					snaps[id] = snap
				}
			}
		}
	}

	u.lastViewedMu.Unlock()

	return snaps
}

func (u *User) getSavedSinceSnap(channelID string) (savedSinceSnapshot, bool) {
	if channelID == "" {
		return savedSinceSnapshot{}, false
	}

	u.pendingReplayMu.Lock()
	snap, ok := u.savedSinceSnap[channelID]
	u.pendingReplayMu.Unlock()

	return snap, ok
}

func (u *User) isPendingReplay(channelID string) bool {
	if channelID == "" {
		return false
	}

	u.pendingReplayMu.Lock()
	pending := u.pendingReplay[channelID] > 0
	u.pendingReplayMu.Unlock()

	return pending
}

const updateLastViewedDebounce = 5 * time.Second

func (u *User) reserveLastViewedSlot(channelID string, now time.Time, jitter time.Duration) (time.Duration, bool, bool) {
	u.updateCounterMutex.Lock()
	defer u.updateCounterMutex.Unlock()

	t, ok := u.updateCounter[channelID]
	if !ok {
		u.updateCounter[channelID] = now

		return jitter, false, true
	}

	elapsed := now.Sub(t)
	if elapsed >= updateLastViewedDebounce {
		u.updateCounter[channelID] = now

		return jitter, false, true
	}

	if u.updatePending[channelID] {
		return 0, false, false
	}

	if u.updatePending == nil {
		u.updatePending = make(map[string]bool)
	}

	u.updatePending[channelID] = true

	return (updateLastViewedDebounce - elapsed) + jitter, true, true
}

func (u *User) updateLastViewed(channelID string) {
	br := u.currentBridge()
	if br == nil || u.protectOrDeferReplayCursor(channelID, 0, true) {
		return
	}

	var jitter time.Duration
	if lastViewedMaxDelay > 0 {
		jitter = time.Duration(rand.Int63n(int64(lastViewedMaxDelay))) //nolint:gosec
	}

	delay, trailing, shouldRun := u.reserveLastViewedSlot(channelID, time.Now(), jitter)
	if !shouldRun {
		return
	}

	if trailing {
		u.scheduleTrailingLastViewed(br, channelID, delay)

		return
	}

	u.startSyncTask(br, func(sessionCtx context.Context) {
		if !sleepContext(sessionCtx, delay) {
			return
		}

		// We could have logged out, switched bridges, or started replaying this channel while waiting.
		if u.currentBridge() != br || u.isReplayCursorProtected(channelID) {
			return
		}

		br.UpdateLastViewed(sessionCtx, channelID)
	})
}

func (u *User) scheduleTrailingLastViewed(br bridge.Bridger, channelID string, delay time.Duration) {
	started := u.startSyncTask(br, func(sessionCtx context.Context) {
		cleared := false

		defer func() {
			if !cleared {
				u.updateCounterMutex.Lock()
				delete(u.updatePending, channelID)
				u.updateCounterMutex.Unlock()
			}
		}()

		if !sleepContext(sessionCtx, delay) {
			return
		}

		// We could have logged out, switched bridges, or started replaying this channel while waiting.
		if u.currentBridge() != br || u.isReplayCursorProtected(channelID) {
			return
		}

		u.updateCounterMutex.Lock()
		delete(u.updatePending, channelID)
		u.updateCounter[channelID] = time.Now()
		cleared = true
		u.updateCounterMutex.Unlock()

		br.UpdateLastViewed(sessionCtx, channelID)
	})

	if !started {
		u.updateCounterMutex.Lock()
		delete(u.updatePending, channelID)
		u.updateCounterMutex.Unlock()
	}
}

func (u *User) pruneUpdateCounter() {
	now := time.Now()

	u.updateCounterMutex.Lock()
	for chID, t := range u.updateCounter {
		if !u.updatePending[chID] && now.Sub(t) >= updateLastViewedDebounce {
			delete(u.updateCounter, chID)
		}
	}
	u.updateCounterMutex.Unlock()
}

func (u *User) dbBucketNameFor(proto string) []byte {
	user := u.getUser()

	if proto != "" {
		// The IRC user of Matrix accounts has the homeserver, the bucket doesn't to
		// keep the replay cursors saved before that.
		if proto == serviceMatrix {
			if i := strings.LastIndexByte(user, '/'); i >= 0 {
				user = user[:i]
			}
		}

		return []byte(proto + ":" + user)
	}

	return []byte(user)
}

func (u *User) dbBucketName() []byte {
	if br := u.currentBridge(); br != nil && br.Protocol() != "" {
		return u.dbBucketNameFor(br.Protocol())
	}

	return []byte(u.getUser())
}

// setMsgLast records msgID as the last message we sent in channelID, the one that was
// last before becomes the previous one.
func (u *User) setMsgLast(channelID, msgID, threadID string) {
	u.msgLastMutex.Lock()
	defer u.msgLastMutex.Unlock()

	if u.msgPrev == nil {
		u.msgPrev = make(map[string][2]string)
	}

	if last, ok := u.msgLast[channelID]; ok {
		if last[0] != msgID {
			u.msgPrev[channelID] = last
		} else if threadID == "" {
			threadID = last[1] // Preserve thread context on re-edits
		}
	}

	u.msgLast[channelID] = [2]string{msgID, threadID}
	u.lastSent = [3]string{msgID, threadID, channelID}
}

func (u *User) getLastSent() (string, string, string) {
	u.msgLastMutex.RLock()
	defer u.msgLastMutex.RUnlock()

	return u.lastSent[0], u.lastSent[1], u.lastSent[2]
}

func isTrackableReceivedMsg(sender *bridge.UserInfo, msgID, eventName string) bool {
	if msgID == "" || sender == nil || sender.Me || isSystemSender(sender) {
		return false
	}

	switch eventName {
	case eventPostEdited, eventPostDeleted, "post_unfurl", eventReaction, "reaction_added", "reaction_removed", eventChannelPurpose, eventDMTopic:
		return false
	}

	return true
}

func (u *User) setMsgLastRecv(channelID, msgID, parentID string) {
	if channelID == "" || msgID == "" {
		return
	}

	u.msgLastMutex.Lock()

	if u.msgLastRecv == nil {
		u.msgLastRecv = make(map[string][2]string)
	}

	u.msgLastRecv[channelID] = [2]string{msgID, parentID}
	u.msgLastMutex.Unlock()
}

func (u *User) getMsgLastRecv(channelID string) (string, string, bool) {
	if channelID == "" {
		return "", "", false
	}

	u.msgLastMutex.RLock()
	last, ok := u.msgLastRecv[channelID]
	u.msgLastMutex.RUnlock()

	return last[0], last[1], ok && last[0] != ""
}

// forgetMsgLast drops a deleted message from the last messages we sent in channelID.
// When it was the last one, the previous one becomes the last one again.
func (u *User) forgetMsgLast(channelID, msgID string) {
	u.msgLastMutex.Lock()
	defer u.msgLastMutex.Unlock()

	if prev, ok := u.msgPrev[channelID]; ok && prev[0] == msgID {
		delete(u.msgPrev, channelID)
	}

	last, ok := u.msgLast[channelID]
	if !ok || last[0] != msgID {
		return
	}

	if prev, ok := u.msgPrev[channelID]; ok {
		u.msgLast[channelID] = prev
		delete(u.msgPrev, channelID)

		if u.lastSent[0] == msgID {
			u.lastSent = [3]string{prev[0], prev[1], channelID}
		}

		return
	}

	delete(u.msgLast, channelID)

	if u.lastSent[0] == msgID {
		u.lastSent = [3]string{}
	}
}

func (u *User) clearChannelState(channelID string) {
	u.clearChannelStateFor(u.currentBridgeLockFree(), channelID)
}

func (u *User) clearChannelStateFor(br bridge.Bridger, channelID string) {
	if channelID == "" {
		return
	}

	if cur := u.currentBridge(); cur != nil && cur != br {
		return
	}

	u.msgLastMutex.Lock()
	delete(u.msgLast, channelID)
	delete(u.msgPrev, channelID)
	delete(u.msgLastRecv, channelID)
	u.msgLastMutex.Unlock()

	u.updateCounterMutex.Lock()
	delete(u.updateCounter, channelID)
	u.updateCounterMutex.Unlock()

	u.dmTopicMu.Lock()
	delete(u.dmTopicPushed, channelID)
	u.dmTopicMu.Unlock()

	u.repliedMu.Lock()
	if u.canMutateRepliedLocked(br) {
		if _, ok := u.repliedThreads[channelID]; ok {
			delete(u.repliedThreads, channelID)
			u.repliedDirty = true
		}
	}
	u.repliedMu.Unlock()

	u.cancelDeferredAutoView(channelID)
	u.clearChannelReplayGate(channelID)
	u.clearChannelShortIDs(channelID)
}

func (u *User) resetSessionState() {
	u.msgLastMutex.Lock()
	clear(u.msgLast)
	clear(u.msgPrev)
	clear(u.msgLastRecv)
	u.lastSent = [3]string{}
	u.msgLastMutex.Unlock()

	u.updateCounterMutex.Lock()
	clear(u.updateCounter)
	clear(u.updatePending)
	u.updateCounterMutex.Unlock()

	u.dmTopicMu.Lock()
	clear(u.dmTopicPushed)
	u.dmTopicMu.Unlock()

	u.clearRepliedThreadsCache()
	u.clearAllShortIDs()

	select {
	case <-u.antiIdleWake:
	default:
	}
}

func (u *User) currentLastViewedTarget() (lastViewedTarget, bool) {
	br := u.currentBridge()
	if br == nil {
		return lastViewedTarget{}, false
	}

	proto := br.Protocol()

	db := u.getDB(proto)
	if db == nil {
		return lastViewedTarget{}, false
	}

	return lastViewedTarget{
		db:     db,
		bucket: string(u.dbBucketNameFor(proto)),
		legacy: u.getUser(),
	}, true
}

func (u *User) saveLastViewedAt(channelID string, ts ...int64) {
	if channelID == "" {
		return
	}

	var newTime int64

	if len(ts) > 0 && ts[0] > 0 {
		newTime = ts[0]
	} else {
		newTime = time.Now().UnixMilli()
	}

	if u.protectOrDeferReplayCursor(channelID, newTime, false) {
		return
	}

	target, ok := u.currentLastViewedTarget()
	if !ok {
		return
	}

	u.lastViewedMu.Lock()
	wasEmpty := len(u.pendingLastViewed) == 0

	if u.pendingLastViewed == nil {
		u.pendingLastViewed = make(map[lastViewedTarget]map[string]int64)
	}

	batch := u.pendingLastViewed[target]
	if batch == nil {
		batch = make(map[string]int64)
		u.pendingLastViewed[target] = batch
	}

	batch[channelID] = max(batch[channelID], newTime)
	u.lastViewedMu.Unlock()

	if wasEmpty {
		u.wakeLastViewedFlush()
	}
}

func (u *User) hasPendingLastViewed() bool {
	u.lastViewedMu.Lock()
	hasPending := len(u.pendingLastViewed) > 0
	u.lastViewedMu.Unlock()

	return hasPending
}

func (u *User) wakeLastViewedFlush() {
	if u.lastViewedWakeCh == nil {
		return
	}

	select {
	case u.lastViewedWakeCh <- struct{}{}:
	default:
	}
}

func (u *User) getPendingLastViewed(target lastViewedTarget, channelID string) (int64, bool) {
	u.lastViewedMu.Lock()
	ts, ok := u.pendingLastViewed[target][channelID]
	u.lastViewedMu.Unlock()

	return ts, ok
}

func (u *User) flushLastViewedAt() {
	u.lastViewedFlushMu.Lock()
	defer u.lastViewedFlushMu.Unlock()

	u.lastViewedMu.Lock()

	if len(u.pendingLastViewed) == 0 {
		u.lastViewedMu.Unlock()

		return
	}

	pending := u.pendingLastViewed
	u.pendingLastViewed = nil
	u.lastViewedMu.Unlock()

	for target, batch := range pending {
		if target.db == nil || len(batch) == 0 {
			continue
		}

		var err error
		if u.writeLastViewedBatchHook != nil {
			err = u.writeLastViewedBatchHook(target, batch)
		} else {
			err = writeLastViewedBatch(target, batch)
		}

		recordBoltLastViewedFlush(err)

		if err != nil {
			logger.Errorf("Failed to flush last viewed times: %v", u.redactErrForLog(err))
			u.requeuePendingLastViewed(target, batch)
		}
	}
}

func writeLastViewedBatch(target lastViewedTarget, pending map[string]int64) error {
	bucketName := []byte(target.bucket)
	legacyName := []byte(target.legacy)

	return target.db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(bucketName)
		if err != nil {
			return err
		}

		legacyBucket := tx.Bucket(legacyName)
		// Allocate a single slab so each b.Put receives its own non-overlapping slice
		// (bbolt retains value slices until commit).
		bufs := make([]byte, 8*len(pending))
		offset := 0

		for channelID, newTime := range pending {
			existingTime, _ := readSavedSinceFromBuckets(b, legacyBucket, channelID)
			targetTime := max(newTime, existingTime)

			currentTime := bufs[offset : offset+8]
			offset += 8

			//nolint:gosec // targetTime is strictly positive UnixMilli, safe to convert
			binary.LittleEndian.PutUint64(currentTime, uint64(targetTime))

			err = b.Put([]byte(channelID), currentTime)
			if err != nil {
				return err
			}
		}

		return nil
	})
}

func (u *User) requeuePendingLastViewed(target lastViewedTarget, pending map[string]int64) {
	u.lastViewedMu.Lock()
	wasEmpty := len(u.pendingLastViewed) == 0

	if u.pendingLastViewed == nil {
		u.pendingLastViewed = make(map[lastViewedTarget]map[string]int64)
	}

	batch := u.pendingLastViewed[target]
	if batch == nil {
		batch = make(map[string]int64, len(pending))
		u.pendingLastViewed[target] = batch
	}

	for channelID, ts := range pending {
		batch[channelID] = max(batch[channelID], ts)
	}

	u.lastViewedMu.Unlock()

	if wasEmpty && len(pending) > 0 {
		u.wakeLastViewedFlush()
	}
}

func (u *User) resetSavedGlobalLastEvent() {
	u.lastSavedEventMu.Lock()
	u.lastSavedGlobalEvent = savedGlobalEvent{}
	u.lastSavedEventMu.Unlock()
}

func (u *User) recordSavedGlobalLastEvent(db *bolt.DB, bucket, proto string, timestamp int64) {
	u.lastSavedEventMu.Lock()
	if u.lastSavedGlobalEvent.db != db ||
		u.lastSavedGlobalEvent.bucket != bucket ||
		u.lastSavedGlobalEvent.proto != proto ||
		timestamp > u.lastSavedGlobalEvent.timestamp {
		u.lastSavedGlobalEvent = savedGlobalEvent{
			db:        db,
			bucket:    bucket,
			proto:     proto,
			timestamp: timestamp,
		}
	}
	u.lastSavedEventMu.Unlock()
}

func putGlobalLastEventTime(tx *bolt.Tx, bucket, protoKey []byte, timestamp int64) (int64, error) {
	b, err := tx.CreateBucketIfNotExists(bucket)
	if err != nil {
		return 0, err
	}

	if existing := b.Get(protoKey); len(existing) == 8 {
		val := binary.LittleEndian.Uint64(existing)
		if val <= math.MaxInt64 && int64(val) >= timestamp {
			return int64(val), nil
		}
	}

	// Use a reserved key that won't conflict with channel IDs
	buf := make([]byte, 8)

	//nolint:gosec // timestamp is strictly positive UnixMilli, safe to convert
	binary.LittleEndian.PutUint64(buf, uint64(timestamp))

	return timestamp, b.Put(protoKey, buf)
}

func (u *User) saveGlobalLastEventTime(timestamp int64) {
	u.saveGlobalLastEventTimeFor(u.currentBridge(), timestamp)
}

func (u *User) saveGlobalLastEventTimeFor(br bridge.Bridger, timestamp int64) {
	if timestamp <= 0 || br == nil {
		return
	}

	proto := br.Protocol()

	db := u.getDB(proto)
	if db == nil {
		return
	}

	bucket := u.dbBucketNameFor(proto)
	bucketKey := string(bucket)

	u.lastSavedEventMu.Lock()
	defer u.lastSavedEventMu.Unlock()

	if u.lastSavedGlobalEvent.db == db &&
		u.lastSavedGlobalEvent.bucket == bucketKey &&
		u.lastSavedGlobalEvent.proto == proto &&
		timestamp <= u.lastSavedGlobalEvent.timestamp {
		return
	}

	protoKey := []byte("__global_last_event_" + proto + "__")
	writtenTS := timestamp

	err := db.Update(func(tx *bolt.Tx) error {
		var txErr error

		writtenTS, txErr = putGlobalLastEventTime(tx, bucket, protoKey, timestamp)

		return txErr
	})
	recordBoltLastEventFlush(err)

	if err != nil {
		if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
			logger.Debugf("global last event time flush failed: %v", u.redactErrForLog(err))
		}

		return
	}

	u.lastSavedGlobalEvent = savedGlobalEvent{
		db:        db,
		bucket:    bucketKey,
		proto:     proto,
		timestamp: writtenTS,
	}
}

func (u *User) getGlobalLastEventTime() int64 {
	var (
		timestamp   int64
		fromPrimary bool
	)

	br := u.currentBridge()
	if br == nil {
		return 0
	}

	proto := br.Protocol()

	db := u.getDB(proto)
	if db == nil {
		return 0
	}

	bucket := u.dbBucketNameFor(proto)
	protoKey := []byte("__global_last_event_" + proto + "__")

	_ = db.View(func(tx *bolt.Tx) error {
		var v []byte

		b := tx.Bucket(bucket)
		if b != nil {
			v = b.Get(protoKey)
			if v != nil {
				fromPrimary = true
			} else if proto == serviceMattermost {
				v = b.Get([]byte("__global_last_event__"))
			}
		}

		if v == nil && proto == serviceMattermost {
			legacyBucket := tx.Bucket([]byte(u.getUser()))
			if legacyBucket != nil {
				v = legacyBucket.Get(protoKey)
				if v == nil {
					v = legacyBucket.Get([]byte("__global_last_event__"))
				}
			}
		}

		if len(v) == 8 {
			val := binary.LittleEndian.Uint64(v)

			// Add a safety bounds check
			if val <= math.MaxInt64 {
				timestamp = int64(val)
			}
		}

		return nil
	})

	if fromPrimary && timestamp > 0 {
		u.recordSavedGlobalLastEvent(db, string(bucket), proto, timestamp)
	}

	return timestamp
}

func (u *User) updateLastEventTime(timestamp int64) {
	if timestamp <= 0 {
		return
	}

	for {
		current := u.lastEventTime.Load()
		if timestamp <= current {
			return
		}

		if u.lastEventTime.CompareAndSwap(current, timestamp) {
			return
		}
	}
}

func (u *User) handleBannerChangeEvent(e *bridge.BannerChangeEvent) {
	if e == nil {
		return
	}
	// Prepending "*** " is a standard IRC convention for server announcements.
	// Many IRC clients look for this and will colorize it nicely in the main window.
	noticeMsg := "*** " + e.Text

	msg := &irc.Message{
		Prefix:   u.Srv.Prefix(),
		Command:  irc.NOTICE,
		Params:   []string{"*"},
		Trailing: noticeMsg,
	}

	_ = u.encodeRedactedNotice(msg)

	// Also as a message from the service bot, so it shows in its query window.
	if br := u.currentBridge(); br != nil && br.Protocol() == serviceMatrix {
		if bot, ok := u.Srv.HasUser(serviceMatrix); ok {
			u.MsgUser(bot, e.Text)
		}
	}
}

func (u *User) maxLineLength() int {
	if u == nil || u.userSession == nil || u.cfg == nil {
		return defaultMaxLineLength
	}

	if n := u.cfg.Current().MaxLineLength; n > 0 {
		return n
	}

	return defaultMaxLineLength
}

func (u *User) handleMessageThreadContext(brCfg *config.BridgeConfig, channelID, messageID, parentID, event, text string) (string, string, string, bool, int) {
	var br bridge.Bridger
	if brCfg.PrefixContext || brCfg.SuffixContext {
		br = u.currentBridge()
	}

	return u.handleMessageThreadContextLogged(br, brCfg, channelID, messageID, parentID, event, text, false)
}

func (u *User) handleMessageThreadContextLogged(br bridge.Bridger, brCfg *config.BridgeConfig, channelID, messageID, parentID, event, text string, logExcluded bool) (string, string, string, bool, int) {
	prefix := ""
	suffix := ""
	maxlen := u.maxLineLength()
	showContext := false

	newText := text
	switch {
	case brCfg.PrefixContext && brCfg.ShowContextMulti:
		prefix = u.prefixContextFor(br, channelID, messageID, parentID, event, logExcluded) + " "
		showContext = true
		maxlen -= len(prefix)
	case brCfg.PrefixContext && strings.HasPrefix(text, "\x01"):
		prefix = u.prefixContextFor(br, channelID, messageID, parentID, event, logExcluded) + " "
		newText = strings.Replace(text, "\x01ACTION ", "\x01ACTION "+prefix, 1)
	case brCfg.PrefixContext:
		prefix = u.prefixContextFor(br, channelID, messageID, parentID, event, logExcluded) + " "
		newText = prefix + text
	case brCfg.SuffixContext && brCfg.ShowContextMulti:
		suffix = " " + u.prefixContextFor(br, channelID, messageID, parentID, event, logExcluded)
		showContext = true
		maxlen -= len(suffix)
	case brCfg.SuffixContext && strings.HasSuffix(text, "\x01"):
		suffix = " " + u.prefixContextFor(br, channelID, messageID, parentID, event, logExcluded)
		newText = text[:len(text)-1] + suffix + "\x01"
	case brCfg.SuffixContext:
		suffix = " " + u.prefixContextFor(br, channelID, messageID, parentID, event, logExcluded)
		newText = strings.TrimRight(text, "\n") + suffix
	}

	return newText, prefix, suffix, showContext, maxlen
}

func (u *User) isLogExcludedTyping(br bridge.Bridger, e *bridge.TypingEvent, nick, target string, ghost *User) bool {
	brCfg := br.BridgeConfig()
	if u.isLogExcludedSenderFor(br, brCfg, e.Sender, nick, ghost) {
		return true
	}

	if e.ChannelType == "D" || isSystemSender(e.Sender) {
		return false
	}

	return brCfg.IsLogExcludedChannel(target) || u.isLogExcludedChannelIDFor(br, brCfg, e.ChannelID)
}

func isDisallowedIRCv3TagByte(c byte) bool {
	return c <= ' ' || c == ';' || c == '\\' || c == 0x7f
}

func sanitizeIRCv3TagValue(s string) string {
	for i := range len(s) {
		if !isDisallowedIRCv3TagByte(s[i]) {
			continue
		}

		var b strings.Builder

		b.Grow(len(s))
		b.WriteString(s[:i])

		for j := i + 1; j < len(s); j++ {
			if !isDisallowedIRCv3TagByte(s[j]) {
				b.WriteByte(s[j])
			}
		}

		return b.String()
	}

	return s
}

func (u *User) typingTarget(e *bridge.TypingEvent) string {
	if e.ChannelType == "D" {
		// For Direct Messages, the target is the connected client's own nick
		return u.getNick()
	}

	ch, ok := u.Srv.HasChannel(e.ChannelID)
	if !ok || !ch.HasUser(u) {
		return ""
	}

	return ch.String()
}

func (u *User) handleTyping(br bridge.Bridger, e *bridge.TypingEvent) {
	if br == nil || e == nil || e.Sender == nil || !u.cfg.Current().EnableTyping {
		return
	}

	// Never echo our own typing indicator back to ourselves.
	if e.Sender.Me || (u.getUser() != "" && e.Sender.User == u.getUser()) {
		return
	}

	// Only send if this specific connected client negotiated message-tags
	if !u.HasCapability("message-tags") {
		return
	}

	// Determine the target routing (DM vs joined Channel) before creating ghosts
	// or encoding wire frames; never relay typing for unjoined channels.
	target := u.typingTarget(e)
	if target == "" {
		return
	}

	// Construct the ghost user's IRC prefix safely from the Bridge event
	// Use the ghost's nick so it matches the (sanitized) nick in the channel's user list.
	ghost := u.createUserFromInfo(e.Sender)

	nick := sanitizeIRCPrefixField(ghost.getNick())
	if nick == "" {
		return
	}

	user := sanitizeIRCPrefixField(cmp.Or(ghost.getIdent(), nick))
	host := sanitizeIRCPrefixField(cmp.Or(ghost.getHost(), br.Protocol()))

	prefix := nick + "!" + user + "@" + host

	// Construct and encode TAGMSG
	var rawCommand string

	parentID := sanitizeIRCv3TagValue(e.ParentID)
	if parentID != "" {
		rawCommand = "@+typing=active;+draft/thread=" + parentID + " :" + prefix + " TAGMSG"
	} else {
		rawCommand = "@+typing=active :" + prefix + " TAGMSG"
	}

	traceEnabled := logger.Logger.IsLevelEnabled(logrus.TraceLevel)
	typingLogExcluded := traceEnabled && u.isLogExcludedTyping(br, e, nick, target, ghost)

	if traceEnabled && !typingLogExcluded {
		level := u.redactLogLevel()
		logger.Tracef("Sending +typing %s: %s: %s", u.redactLogTarget(level, target), u.redactLogUserNick(level, nick), u.redactTypingCmdForLog(level, rawCommand))
	}

	msg := &irc.Message{
		Command: rawCommand,
		Params:  []string{target},
	}

	_ = u.encodeSingle(msg, typingLogExcluded)
}

func (u *User) addRequestedChannels(channelNames []string) {
	nameMap := make(map[string]struct{}, len(channelNames))
	for _, raw := range channelNames {
		name := strings.TrimPrefix(raw, "#")
		if name != "" && name != "&messages" && name != "&users" { //nolint:goconst
			nameMap[name] = struct{}{}
		}
	}

	if len(nameMap) == 0 {
		return
	}

	for {
		currentPtr := u.requestedChannels.Load()
		currentLen := 0

		if currentPtr != nil {
			currentLen = len(*currentPtr)
		}

		newMap := make(map[string]struct{}, currentLen+len(nameMap))

		if currentPtr != nil {
			for k := range *currentPtr {
				newMap[k] = struct{}{}
			}
		}

		for k := range nameMap {
			newMap[k] = struct{}{}
		}

		if u.requestedChannels.CompareAndSwap(currentPtr, &newMap) {
			return
		}
	}
}

func (u *User) isRequestedChannel(channelName string) bool {
	m := u.requestedChannels.Load()
	if m == nil {
		return false
	}

	name := strings.TrimPrefix(channelName, "#")
	_, ok := (*m)[name]

	return ok
}

// waitMsgChanLocks waits until the messages that are queued up now (see getMsgChanLocks) have been
// handled, for at most timeout.
func (u *UserBridge) waitMsgChanLocks(timeout time.Duration) {
	u.msgChanLockMutex.Lock()

	tails := make([]<-chan struct{}, 0, len(u.msgChanLocks))
	for _, c := range u.msgChanLocks {
		tails = append(tails, c)
	}

	u.msgChanLockMutex.Unlock()

	if len(tails) == 0 {
		return
	}

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	for _, c := range tails {
		select {
		case <-c:
		case <-deadline.C:
			return
		}
	}
}

func (u *UserBridge) getMsgChanLocks(targets ...string) ([]<-chan struct{}, chan struct{}) {
	if len(targets) == 0 {
		return nil, nil
	}

	u.msgChanLockMutex.Lock()
	defer u.msgChanLockMutex.Unlock()

	var prevs []<-chan struct{}

	next := make(chan struct{})

	if len(targets) == 1 {
		target := targets[0]

		if prev := u.msgChanLocks[target]; prev != nil {
			prevs = []<-chan struct{}{prev}
		}

		u.msgChanLocks[target] = next

		return prevs, next
	}

	seen := make(map[string]struct{}, len(targets))

	for _, target := range targets {
		if _, ok := seen[target]; ok {
			continue
		}

		seen[target] = struct{}{}

		if prev := u.msgChanLocks[target]; prev != nil {
			prevs = append(prevs, prev)
		}

		u.msgChanLocks[target] = next
	}

	return prevs, next
}

func (u *UserBridge) releaseMsgChanLocks(next chan struct{}, targets ...string) {
	if next == nil || len(targets) == 0 {
		return
	}

	u.msgChanLockMutex.Lock()
	for _, target := range targets {
		if u.msgChanLocks[target] == next {
			delete(u.msgChanLocks, target)
		}
	}
	u.msgChanLockMutex.Unlock()
}

func (u *User) currentProtocol() string {
	if br := u.currentBridge(); br != nil && br.Protocol() != "" {
		return br.Protocol()
	}

	return serviceMattermost
}

func (u *User) getDB(protocol ...string) *bolt.DB {
	if len(u.lastViewedDBs) == 0 {
		return nil
	}

	proto := ""
	if len(protocol) > 0 && protocol[0] != "" {
		proto = protocol[0]
	} else if br := u.currentBridge(); br != nil {
		proto = br.Protocol()
	}

	if proto != "" {
		if db, ok := u.lastViewedDBs[proto]; ok {
			return db
		}
	}

	if db, ok := u.lastViewedDBs["default"]; ok && db != nil {
		return db
	}

	return u.lastViewedDBs[serviceMattermost]
}

func (u *User) handleBridgeWsError(err error) {
	u.handleBridgeWsErrorFor("", err)
}

func (u *User) handleBridgeWsErrorFor(protocol string, err error) {
	if errors.Is(err, bridge.ErrAuthExpired) {
		u.handleBridgeAuthExpired(protocol, err.Error())

		return
	}

	routine := errors.Is(err, bridge.ErrRoutineReconnect)
	if err != nil {
		u.handleBridgeDisconnect(protocol, err.Error(), routine)

		return
	}

	u.handleBridgeDisconnect(protocol, "", false)
}

func formatSessionDuration(d time.Duration) string {
	if d <= 0 {
		return ""
	}

	if d < 10*time.Millisecond {
		if ms := d.Round(time.Millisecond).Milliseconds(); ms > 0 {
			return fmt.Sprintf("%dms", ms)
		}

		return "<1ms"
	}

	if d < time.Second {
		if rounded := d.Round(10 * time.Millisecond); rounded < time.Second {
			return fmt.Sprintf("%.2fs", rounded.Seconds())
		}

		d = time.Second
	}

	sec := int64(d.Round(time.Second) / time.Second)
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}

	if sec < 3600 {
		if s := sec % 60; s > 0 {
			return fmt.Sprintf("%dm%ds", sec/60, s)
		}

		return fmt.Sprintf("%dm", sec/60)
	}

	// >= 1h: round to nearest minute so long uptimes stay concise (e.g. 5h23m, 2d5h23m).
	mins := int64(d.Round(time.Minute) / time.Minute)
	if mins < 24*60 {
		if m := mins % 60; m > 0 {
			return fmt.Sprintf("%dh%dm", mins/60, m)
		}

		return fmt.Sprintf("%dh", mins/60)
	}

	days, rem := mins/(24*60), mins%(24*60)

	var b strings.Builder

	fmt.Fprintf(&b, "%dd", days)

	if h := rem / 60; h > 0 {
		fmt.Fprintf(&b, "%dh", h)
	}

	if m := rem % 60; m > 0 {
		fmt.Fprintf(&b, "%dm", m)
	}

	return b.String()
}

func formatDisconnectNotice(protoName, reason string, uptime time.Duration) string {
	reason = sanitizeIRCTrailing(reason)
	up := formatSessionDuration(uptime)

	var detail string

	switch {
	case reason != "" && up != "":
		detail = " (" + reason + "; up " + up + ")"
	case reason != "":
		detail = " (" + reason + ")"
	case up != "":
		detail = " (up " + up + ")"
	}

	return fmt.Sprintf("Disconnected from %s%s, reconnecting...", protoName, detail)
}

func formatReconnectNotice(protoName string, prevUptime, downtime time.Duration) string {
	up := formatSessionDuration(prevUptime)
	down := formatSessionDuration(downtime)

	switch {
	case up != "" && down != "":
		return fmt.Sprintf("Reconnected to %s (was up %s, down %s)", protoName, up, down)
	case up != "":
		return fmt.Sprintf("Reconnected to %s (was up %s)", protoName, up)
	case down != "":
		return fmt.Sprintf("Reconnected to %s (down %s)", protoName, down)
	default:
		return fmt.Sprintf("Reconnected to %s", protoName)
	}
}

func (u *User) disconnectNoticeGrace(protocol string) time.Duration {
	if br := u.currentBridge(); br != nil {
		if sc, ok := br.(bridge.SharedConfigurer); ok {
			if cfg := sc.SharedConfig(); cfg != nil {
				return cfg.DisconnectNoticeGrace
			}
		}

		if protocol == "" {
			protocol = br.Protocol()
		}
	}

	if protocol == serviceMastodon && u.cfg != nil {
		return u.cfg.Mastodon().DisconnectNoticeGrace
	}

	if cfg := u.sharedCfgForProtocol(protocol); cfg != nil {
		return cfg.DisconnectNoticeGrace
	}

	return defaultDisconnectNoticeGrace
}

// hideReconnectNotice reports whether a reconnect within DisconnectNoticeGrace
// stays silent in IRC. Client-classified routine socket recycles are hidden by
// default; unexpected brief disconnects stay visible unless HideBriefReconnects
// is enabled.
func (u *User) hideReconnectNotice(withinGrace, routine bool) bool {
	if !withinGrace {
		return false
	}

	if routine {
		return true
	}

	br := u.currentBridge()
	if br == nil {
		return false
	}

	if br.Protocol() == serviceMastodon {
		return u.cfg != nil && u.cfg.Mastodon().HideBriefReconnects
	}

	cfg := u.sharedCfgFor(br)

	return cfg != nil && cfg.HideBriefReconnects
}

func (u *User) cancelDisconnectTimerLocked() {
	u.disconnectTimerGen++
	u.disconnectPending = false

	if u.disconnectTimer != nil {
		u.disconnectTimer.Stop()
		u.disconnectTimer = nil
	}
}

func (u *User) cancelDisconnectTimer() {
	u.connMu.Lock()
	u.cancelDisconnectTimerLocked()
	u.connMu.Unlock()
}

func (u *User) resetConnTracking(now time.Time) {
	u.connMu.Lock()
	u.cancelDisconnectTimerLocked()
	u.connState.Store(connStateConnected)
	u.connectedSince = now
	u.disconnectedAt = time.Time{}
	u.prevSessionUptime = 0
	u.disconnectRoutine = false
	u.graceSyncPending = false
	u.reconnectEventConsumed = false
	u.connMu.Unlock()
}

func (u *User) markConnectedSince(now time.Time) {
	u.connMu.Lock()
	if u.connState.Load() == connStateConnected {
		u.connectedSince = now
	}
	u.connMu.Unlock()
}

func (u *User) isSessionStopped() bool {
	if u.quitting.Load() || (u.ctx != nil && u.ctx.Err() != nil) {
		return true
	}

	u.eventLoopMutex.Lock()
	stopped := u.sessionStopping || (u.sessionCtx != nil && u.sessionCtx.Err() != nil)
	u.eventLoopMutex.Unlock()

	return stopped
}

func formatDisconnectNotices(protoName, reason string, uptime time.Duration) (string, string) {
	noticeMsg := formatDisconnectNotice(protoName, reason, uptime)
	cleanReason := sanitizeIRCTrailing(reason)

	if cleanReason == "" {
		return noticeMsg, ""
	}

	return noticeMsg, formatDisconnectNotice(protoName, config.RedactLogPayload(cleanReason), uptime)
}

func (u *User) emitDisconnectNotice(protocol, noticeMsg, redactedNoticeMsg string) {
	if redactedNoticeMsg != "" {
		u.sendServerNoticeWithRedactedLog(noticeMsg, redactedNoticeMsg, protocol)

		return
	}

	u.sendServerNotice(noticeMsg, protocol)
}

func (u *User) logDeferredDisconnectNotice(noticeMsg, redactedNoticeMsg string, grace time.Duration) {
	if !logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		return
	}

	logNotice := noticeMsg
	if redactedNoticeMsg != "" && u.redactMessageLogs() {
		logNotice = redactedNoticeMsg
	}

	logger.Debugf("%s (deferring IRC notice for %s)", logNotice, grace)
}

func (u *User) fireDisconnectNotice(gen uint64, protocol, noticeMsg, redactedNoticeMsg string) {
	u.connMu.Lock()
	if !u.disconnectPending || u.disconnectTimerGen != gen || u.connState.Load() != connStateDisconnected {
		u.connMu.Unlock()

		return
	}

	u.disconnectPending = false
	u.disconnectTimer = nil
	u.connMu.Unlock()

	if u.isSessionStopped() {
		return
	}

	u.emitDisconnectNotice(protocol, noticeMsg, redactedNoticeMsg)
}

func (u *User) activeWakeTracker() *suspendWakeTracker {
	if u != nil && u.wakeTracker != nil {
		return u.wakeTracker
	}

	return sharedWakeTracker
}

func (u *User) nowWall() time.Time {
	if u != nil && u.wakeTracker != nil {
		return u.wakeTracker.now()
	}

	return time.Now().Round(0)
}

// resolveDisconnectTiming computes the effective disconnect timestamp and
// pre-disconnect session uptime, backdating disconnectedAt to pre-sleep time
// when a disconnect arrives shortly after system suspend/resume for a session
// that was already connected before sleep.
func resolveDisconnectTiming(now, connectedSince, wakeAt time.Time, sleepDelta time.Duration) (time.Time, time.Duration) {
	disconnectedAt := now

	if sleepDelta > 0 && !connectedSince.IsZero() {
		sleepStart := wakeAt.Add(-sleepDelta)
		if connectedSince.Before(sleepStart) {
			disconnectedAt = sleepStart
		}
	}

	if connectedSince.IsZero() {
		return disconnectedAt, 0
	}

	return disconnectedAt, disconnectedAt.Sub(connectedSince)
}

func (u *User) handleBridgeDisconnect(protocol, reason string, routine bool) {
	if u.isSessionStopped() {
		return
	}

	protoName := u.protocolServerName(protocol)
	grace := u.disconnectNoticeGrace(protocol)
	now, wakeAt, sleepDelta := u.activeWakeTracker().sampleAndRecentWake()

	u.connMu.Lock()
	if !u.connState.CompareAndSwap(connStateConnected, connStateDisconnected) {
		if !routine {
			u.disconnectRoutine = false
		}

		u.connMu.Unlock()

		return
	}

	disconnectedAt, uptime := resolveDisconnectTiming(now, u.connectedSince, wakeAt, sleepDelta)

	u.disconnectedAt = disconnectedAt
	u.prevSessionUptime = uptime
	u.disconnectRoutine = routine
	u.graceSyncPending = false
	u.reconnectEventConsumed = false
	u.cancelDisconnectTimerLocked()

	noticeMsg, redactedNoticeMsg := formatDisconnectNotices(protoName, reason, uptime)
	remainingGrace := grace - now.Sub(disconnectedAt)

	if grace > 0 && remainingGrace > 0 {
		gen := u.disconnectTimerGen
		u.disconnectPending = true
		u.disconnectTimer = time.AfterFunc(remainingGrace, func() {
			u.fireDisconnectNotice(gen, protocol, noticeMsg, redactedNoticeMsg)
		})
		u.connMu.Unlock()

		if u.isSessionStopped() {
			u.cancelDisconnectTimer()

			return
		}

		u.logDeferredDisconnectNotice(noticeMsg, redactedNoticeMsg, remainingGrace)

		return
	}

	u.connMu.Unlock()

	if u.isSessionStopped() {
		return
	}

	u.emitDisconnectNotice(protocol, noticeMsg, redactedNoticeMsg)
}

func (u *User) markAuthExpired(now, wakeAt time.Time, sleepDelta time.Duration) (time.Duration, bool) {
	u.connMu.Lock()
	defer u.connMu.Unlock()

	if u.connState.Swap(connStateAuthExpired) == connStateAuthExpired {
		return 0, false
	}

	uptime := u.prevSessionUptime
	if uptime <= 0 && u.disconnectedAt.IsZero() && !u.connectedSince.IsZero() {
		_, uptime = resolveDisconnectTiming(now, u.connectedSince, wakeAt, sleepDelta)
	}

	u.cancelDisconnectTimerLocked()
	u.disconnectedAt = time.Time{}
	u.prevSessionUptime = 0
	u.disconnectRoutine = false
	u.graceSyncPending = false
	u.reconnectEventConsumed = false

	return uptime, true
}

func (u *User) handleBridgeAuthExpired(protocol, reason string) {
	if u.connState.Load() == connStateAuthExpired {
		return
	}

	if protocol == "" {
		if br := u.currentBridge(); br != nil {
			protocol = br.Protocol()
		}
	}

	protoName := u.protocolServerName(protocol)
	now, wakeAt, sleepDelta := u.activeWakeTracker().sampleAndRecentWake()

	uptime, ok := u.markAuthExpired(now, wakeAt, sleepDelta)
	if !ok {
		return
	}

	detail := ""
	redactedDetail := ""

	if cleanReason := sanitizeIRCTrailing(reason); cleanReason != "" {
		detail = " (" + cleanReason + ")"
		redactedDetail = " (" + config.RedactLogPayload(cleanReason) + ")"
	}

	upSuffix := ""
	if up := formatSessionDuration(uptime); up != "" {
		upSuffix = " (up " + up + ")"
	}

	wireText := fmt.Sprintf("\x02\x0304SESSION EXPIRED\x03\x02: Disconnected from %s%s — please re-authenticate%s", protoName, detail, upSuffix)
	if redactedDetail != "" {
		redactedText := fmt.Sprintf("\x02\x0304SESSION EXPIRED\x03\x02: Disconnected from %s%s — please re-authenticate%s", protoName, redactedDetail, upSuffix)
		u.sendServerNoticeWithRedactedLog(wireText, redactedText, protocol)
	} else {
		u.sendServerNotice(wireText, protocol)
	}

	if u.Srv == nil || protocol == "" {
		return
	}

	if svc, ok := u.Srv.HasUser(protocol); ok {
		u.MsgUser(svc, fmt.Sprintf("\x02\x0304Session expired\x03\x02: disconnected from %s%s — please re-authenticate (/msg %s login).", protoName, detail, protocol))
	}
}

func (u *User) handleBridgeReconnect() {
	u.completeBridgeReconnect(false, false)
}

func (u *User) handleBridgeReconnectFromSync() bool {
	_, withinGrace, _ := u.completeBridgeReconnect(true, false)

	return withinGrace
}

func (u *User) handleBridgeReconnectEvent() {
	reconnected, _, consumed := u.completeBridgeReconnect(false, true)
	if !reconnected && !consumed && u.connState.Load() != connStateAuthExpired {
		u.notifyOwnStatus(u.sessionContext())
	}
}

func (u *User) completeBridgeReconnect(fromSync, fromEvent bool) (bool, bool, bool) {
	protoName := u.protocolServerName()
	grace := u.disconnectNoticeGrace("")

	u.connMu.Lock()

	if fromEvent && u.reconnectEventConsumed {
		u.reconnectEventConsumed = false
		u.connMu.Unlock()

		return false, false, true
	}

	if !u.connState.CompareAndSwap(connStateDisconnected, connStateConnected) {
		withinGrace := false
		if fromSync && u.graceSyncPending {
			withinGrace = true
			u.graceSyncPending = false
		}

		u.connMu.Unlock()

		return false, withinGrace, false
	}

	now := u.nowWall()
	prevUptime := u.prevSessionUptime
	routine := u.disconnectRoutine

	var downtime time.Duration
	if !u.disconnectedAt.IsZero() {
		downtime = now.Sub(u.disconnectedAt)
	}

	// The grace timer uses the monotonic clock and pauses during system suspend,
	// so also check wall-clock downtime against DisconnectNoticeGrace to keep
	// long post-suspend outages visible across reconnect, status, and sync notices.
	withinGrace := u.disconnectPending && grace > 0 && downtime < grace

	u.cancelDisconnectTimerLocked()
	u.disconnectRoutine = false
	u.connectedSince = now
	u.disconnectedAt = time.Time{}
	u.prevSessionUptime = 0
	u.graceSyncPending = fromEvent && withinGrace
	u.reconnectEventConsumed = fromSync
	u.connMu.Unlock()

	recordedRoutine := routine && (grace <= 0 || withinGrace)
	u.recordBridgeReconnect(now, downtime, recordedRoutine)

	noticeMsg := formatReconnectNotice(protoName, prevUptime, downtime)

	if u.hideReconnectNotice(withinGrace, routine) {
		logger.Debugf("%s (IRC notice hidden)", noticeMsg)
	} else {
		u.sendServerNotice(noticeMsg)
	}

	u.refreshOwnStatus(u.sessionContext(), !withinGrace)

	return true, withinGrace, false
}

type pendingStatusNotice struct {
	br     bridge.Bridger
	status string
	proto  string
}

func (u *User) shouldSetOnlineOnConnect(br bridge.Bridger, status string) bool {
	setter, ok := br.(bridge.ConnectPresenceSetter)
	if !ok || !setter.SetOnlineOnConnect() {
		return false
	}

	base := baseStatus(status)
	syncAway := u.cfg != nil && u.cfg.Current().SyncAwayStatus

	// Transition offline to online on connect/reconnect. When SyncAwayStatus
	// is disabled, also recover from remote "away" (e.g. Matrix "unavailable",
	// which has no manual flag and is typically an automatic idle state) even
	// if AntiIdle is off; local IRC /AWAY is still checked under statusMu.
	return base == statusOffline || (base == statusAway && !syncAway)
}

func (u *User) fetchOwnStatus(ctx context.Context) (string, string, bool) {
	return u.fetchOwnStatusFor(ctx, u.currentBridge())
}

func (u *User) fetchOwnStatusFor(ctx context.Context, br bridge.Bridger) (string, string, bool) {
	if br == nil {
		return "", "", false
	}

	me := br.GetMe()
	if me == nil || me.User == "" {
		return "", "", false
	}

	if ctx == nil || ctx.Err() != nil {
		return "", "", false
	}

	callCtx, cancel := context.WithTimeout(ctx, antiIdleCallTimeout)
	defer cancel()

	status, err := br.StatusUser(callCtx, me.User)
	if err != nil || status == "" {
		return "", "", false
	}

	if u.shouldSetOnlineOnConnect(br, status) {
		var busy bool

		status, busy = u.ensureOnlineOnConnect(callCtx, br, status)
		if busy {
			return "", "", true
		}
	}

	return status, br.Protocol(), false
}

func (u *User) setOnlineLocked(ctx context.Context, br bridge.Bridger, status string) string {
	if u.away.Load() || u.quitting.Load() || ctx.Err() != nil || u.currentBridge() != br {
		return status
	}

	token := u.selfStatusToken()

	err := br.SetStatus(ctx, statusOnline)
	if err != nil {
		if ctx.Err() == nil && logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
			logger.Debugf("failed to set online status on connect: %v", u.redactErrForLog(err))
		}

		return status
	}

	// Preserve any StatusChangeEvent (e.g. offline/dnd) received while SetStatus
	// was in flight so an optimistic write cannot re-enable anti-idle over it.
	u.setSelfStatusIfUnchanged(token, statusOnline)

	return onlineStatusFromStatus(status)
}

func (u *User) ensureOnlineOnConnect(ctx context.Context, br bridge.Bridger, status string) (string, bool) {
	// ReconnectEvent runs on the bridge event loop; avoid blocking incoming
	// events if /AWAY or anti-idle already holds statusMu across a slow call.
	if !u.statusMu.TryLock() {
		return status, true
	}
	defer u.statusMu.Unlock()

	return u.setOnlineLocked(ctx, br, status), false
}

func (u *User) scheduleOwnStatusRetry(br bridge.Bridger, initial, emitNotice bool) {
	if br == nil || !u.statusRetryPending.CompareAndSwap(false, true) {
		return
	}

	started := u.startSyncTask(br, func(ctx context.Context) {
		defer u.statusRetryPending.Store(false)

		u.retryOwnStatusAfterLock(ctx, br, initial, emitNotice)
	})
	if !started {
		u.statusRetryPending.Store(false)
	}
}

func (u *User) retryOwnStatusAfterLock(ctx context.Context, br bridge.Bridger, initial, emitNotice bool) {
	if !u.statusMu.LockContext(ctx) {
		return
	}

	if ctx.Err() != nil || u.quitting.Load() || u.currentBridge() != br {
		u.statusMu.Unlock()

		return
	}

	me := br.GetMe()
	if me == nil || me.User == "" {
		u.statusMu.Unlock()

		return
	}

	callCtx, cancel := context.WithTimeout(ctx, antiIdleCallTimeout)
	defer cancel()

	status, err := br.StatusUser(callCtx, me.User)
	if err != nil || status == "" {
		u.statusMu.Unlock()

		return
	}

	if u.shouldSetOnlineOnConnect(br, status) {
		status = u.setOnlineLocked(callCtx, br, status)
	}

	u.statusMu.Unlock()

	if ctx.Err() != nil || u.quitting.Load() || u.currentBridge() != br {
		return
	}

	if initial {
		u.storeInitialOwnStatus(br, status, br.Protocol())

		return
	}

	if emitNotice {
		u.sendServerNotice(formatRemoteStatusNotice(status), br.Protocol())
	}
}

func onlineStatusFromStatus(status string) string {
	trimmed := strings.TrimSpace(status)
	base := baseStatus(trimmed)

	if strings.HasPrefix(strings.ToLower(trimmed), base+" (") {
		if idx := strings.Index(trimmed, "): "); idx >= 0 {
			return statusOnline + trimmed[idx+1:]
		}

		return statusOnline
	}

	if idx := strings.Index(trimmed, ": "); idx >= 0 {
		return statusOnline + trimmed[idx:]
	}

	return statusOnline
}

func (u *User) notifyOwnStatus(ctx context.Context) {
	u.refreshOwnStatus(ctx, true)
}

func (u *User) refreshOwnStatus(ctx context.Context, emitNotice bool) {
	if !emitNotice {
		setter, ok := u.currentBridge().(bridge.ConnectPresenceSetter)
		if !ok || !setter.SetOnlineOnConnect() {
			return
		}
	}

	status, proto, busy := u.fetchOwnStatus(ctx)
	if busy {
		//nolint:contextcheck // Detached session-scoped retry uses u.sessionCtx via startSyncTask.
		u.scheduleOwnStatusRetry(u.currentBridge(), false, emitNotice)

		return
	}

	if status == "" || !emitNotice {
		return
	}

	u.sendServerNotice(formatRemoteStatusNotice(status), proto)
}

func (u *User) storeInitialOwnStatus(br bridge.Bridger, status, proto string) {
	u.pendingInitialStatus.Store(&pendingStatusNotice{br: br, status: status, proto: proto})

	if u.usersLoadDone.Load() {
		u.flushPendingInitialStatus(br)
	}
}

func (u *User) captureInitialOwnStatus(br bridge.Bridger) {
	u.captureInitialOwnStatusWithCtx(u.sessionContext(), br)
}

func (u *User) captureInitialOwnStatusWithCtx(ctx context.Context, br bridge.Bridger) {
	status, proto, busy := u.fetchOwnStatusFor(ctx, br)
	if busy {
		u.scheduleOwnStatusRetry(br, true, true) //nolint:contextcheck // retry spawns a new session-tracked sync task

		return
	}

	if status == "" || u.isSessionStale(br, ctx) {
		return
	}

	u.storeInitialOwnStatus(br, status, proto)
}

func (u *User) flushPendingInitialStatus(br bridge.Bridger) {
	pending := u.pendingInitialStatus.Load()
	if pending == nil || pending.br != br {
		return
	}

	if !u.pendingInitialStatus.CompareAndSwap(pending, nil) {
		return
	}

	u.sendServerNotice(formatRemoteStatusNotice(pending.status), pending.proto)
}

func formatRemoteStatusNotice(status string) string {
	var color string

	switch {
	case classifySelfStatus(status) == selfStatusOnline:
		color = "\x0303"
	case baseStatus(status) == statusAway || baseStatus(status) == "ooo" || baseStatus(status) == "berightback":
		color = "\x0353"
	case baseStatus(status) == "dnd" || baseStatus(status) == "busy":
		color = "\x0304"
	case baseStatus(status) == statusOffline || baseStatus(status) == "inactive":
		color = "\x0314"
	}

	if color == "" {
		return "Remote status: " + status
	}

	trimmed := strings.TrimSpace(status)
	if idx := strings.IndexAny(trimmed, ": "); idx >= 0 {
		return "Remote status: \x02" + color + trimmed[:idx] + "\x03\x02" + trimmed[idx:]
	}

	return "Remote status: \x02" + color + trimmed + "\x03\x02"
}

func (u *User) migrateGlobalLastEvent(tx *bolt.Tx, proto string) {
	if proto != serviceMattermost {
		return
	}

	bucket := u.dbBucketNameFor(proto)

	b := tx.Bucket(bucket)
	if b == nil {
		return
	}

	targetKey := []byte("__global_last_event_mattermost__")
	legacyKey := []byte("__global_last_event__")

	level := u.redactLogLevel()

	v := b.Get(legacyKey)
	if v != nil {
		if b.Get(targetKey) == nil {
			_ = b.Put(targetKey, v)
		}

		_ = b.Delete(legacyKey)
		logger.Infof("Migrated %s in bucket %s to %s", string(legacyKey), redactBucketNameForLog(level, string(bucket)), string(targetKey))
	}

	uUser := u.getUser()

	legacyBucket := tx.Bucket([]byte(uUser))
	if legacyBucket != nil && string(bucket) != uUser {
		lv := legacyBucket.Get(legacyKey)
		if lv != nil {
			if b.Get(targetKey) == nil {
				_ = b.Put(targetKey, lv)
			}

			_ = legacyBucket.Delete(legacyKey)
			logger.Infof("Migrated %s from legacy bucket %s to %s in bucket %s", string(legacyKey), u.redactLogUserNick(level, uUser), string(targetKey), redactBucketNameForLog(level, string(bucket)))
		}
	}
}

var protocolDisplayNames = map[string]string{
	serviceMatrix:     "[matrix]",
	serviceMattermost: "Mattermost",
	serviceSlack:      "Slack",
	serviceMastodon:   "Mastodon",
	serviceMsTeams:    "MSTeams",
	serviceGoogleChat: "GoogleChat",
	serviceRocketChat: "Rocket.Chat",
	serviceSignal:     "Signal",
	serviceWhatsApp:   "WhatsApp",
}

func isKnownProtocolServerName(name string) bool {
	for _, display := range protocolDisplayNames {
		if name == display {
			return true
		}
	}

	return false
}

func protocolDisplayName(proto string) string {
	if display, ok := protocolDisplayNames[proto]; ok {
		return display
	}

	if proto != "" {
		return strings.ToUpper(proto[:1]) + proto[1:]
	}

	return ""
}

func (u *User) protocolServerName(service ...string) string {
	proto := ""
	if len(service) > 0 && service[0] != "" {
		proto = service[0]
	} else if br := u.currentBridge(); br != nil {
		proto = br.Protocol()
	}

	if name := protocolDisplayName(proto); name != "" {
		return name
	}

	return u.serverName()
}

func (u *User) protocolServerNameLockFree(service ...string) string {
	proto := ""
	if len(service) > 0 && service[0] != "" {
		proto = service[0]
	} else if br := u.currentBridgeLockFree(); br != nil {
		proto = br.Protocol()
	}

	if name := protocolDisplayName(proto); name != "" {
		return name
	}

	return u.serverName()
}

func (u *User) sendServerNotice(text string, service ...string) {
	msg := &irc.Message{
		Prefix:   &irc.Prefix{Name: u.protocolServerName(service...)},
		Command:  irc.NOTICE,
		Params:   []string{"*"},
		Trailing: "*** " + text,
	}

	_ = u.Encode(msg)
}

func (u *User) sendRedactedServerNotice(text string, service ...string) {
	msg := &irc.Message{
		Prefix:   &irc.Prefix{Name: u.protocolServerName(service...)},
		Command:  irc.NOTICE,
		Params:   []string{"*"},
		Trailing: "*** " + text,
	}

	_ = u.encodeRedactedNotice(msg)
}

func (u *User) sendServerNoticeWithRedactedLog(text, redactedText string, service ...string) {
	msg := &irc.Message{
		Prefix:   &irc.Prefix{Name: u.protocolServerName(service...)},
		Command:  irc.NOTICE,
		Params:   []string{"*"},
		Trailing: "*** " + text,
	}

	_ = u.encodeNoticeWithRedactedTrailing(msg, "*** "+redactedText)
}
