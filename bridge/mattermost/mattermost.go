package mattermost

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	"github.com/davecgh/go-spew/spew"
	"github.com/go-viper/mapstructure/v2"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/matterclient"
	"github.com/mattermost/mattermost/server/public/model"
	"github.com/sirupsen/logrus"
)

const (
	systemUser               = "system"
	postTypeCustomMatterpoll = "custom_matterpoll"
)

var _ bridge.RedactLogSetter = (*matterclient.Client)(nil)

type lastSentEntry struct {
	postID  string
	summary string
}

type Mattermost struct {
	mc               *matterclient.Client
	credentials      bridge.Credentials
	quitChan         []chan struct{}
	eventChan        chan *bridge.Event
	connected        atomic.Bool
	authExpired      atomic.Bool
	loggedOut        atomic.Bool
	initialLoginDone atomic.Bool
	authNotified     atomic.Bool
	usersReady       atomic.Bool
	instanceTag      string

	startupMu             sync.Mutex
	preLoginDisconnected  bool
	initialConnectPending bool

	authErrMu      sync.Mutex
	authExpiredErr error

	reconnectMu sync.Mutex

	workerMu sync.Mutex
	wg       sync.WaitGroup

	// done is closed on logout. Nobody reads eventChan anymore after that, so it
	// releases everything that is still trying to hand over an event.
	done       chan struct{}
	doneOnce   sync.Once
	logoutOnce sync.Once

	// unregisterReloadHook removes the hook that New registered on the config.
	unregisterReloadHook func()
	logState             bridge.ClientLogState

	dmChannelCache   *lru.Cache[string, string]
	msgParentCache   *lru.Cache[string, CachedPost]
	msgLastSentCache *lru.Cache[string, lastSentEntry]

	cfg *config.Config

	//nolint:containedctx
	wsCtx    context.Context
	wsCancel context.CancelFunc

	bannerMu       sync.Mutex
	lastBannerText string

	typingMu       sync.Mutex
	lastTypingSent *lru.Cache[string, int64]

	channelOrder channelOrderer
}

const (
	maxPendingChannelTurns = 256
	maxWorkersPerChannel   = 2
	maxChannelWorkBacklog  = maxPendingChannelTurns
)

type channelOrderer struct {
	mu       sync.Mutex
	channels map[string]*channelQueue
}

type channelQueue struct {
	head          *channelTurn
	tail          *channelTurn
	readyCount    int
	draining      bool
	spaceCh       chan struct{}
	activeWorkers int
	backlog       []wsWorkItem
	backlogHead   int
	backlogCount  int
	backlogSpace  chan struct{}
}

func (q *channelQueue) isIdleLocked() bool {
	return q.head == nil && !q.draining && q.activeWorkers == 0 && q.backlogCount == 0
}

func (q *channelQueue) signalBacklogSpaceLocked() {
	if q.backlogSpace != nil {
		close(q.backlogSpace)
		q.backlogSpace = nil
	}
}

func (q *channelQueue) pushBacklogLocked(item wsWorkItem) {
	if q.backlogCount == len(q.backlog) {
		newCap := min(max(len(q.backlog)*2, 16), maxChannelWorkBacklog)
		grown := make([]wsWorkItem, newCap)

		if q.backlogCount > 0 {
			n := copy(grown, q.backlog[q.backlogHead:])
			copy(grown[n:], q.backlog[:q.backlogHead])
		}

		q.backlog = grown
		q.backlogHead = 0
	}

	idx := (q.backlogHead + q.backlogCount) % len(q.backlog)
	q.backlog[idx] = item
	q.backlogCount++
}

func (q *channelQueue) popBacklogLocked() wsWorkItem {
	item := q.backlog[q.backlogHead]
	q.backlog[q.backlogHead] = wsWorkItem{}
	q.backlogCount--

	if q.backlogCount == 0 {
		q.backlogHead = 0
		q.backlog = nil
	} else {
		q.backlogHead = (q.backlogHead + 1) % len(q.backlog)
	}

	return item
}

func (q *channelQueue) drainBacklogLocked(dst []wsWorkItem) []wsWorkItem {
	for i := range q.backlogCount {
		idx := (q.backlogHead + i) % len(q.backlog)
		dst = append(dst, q.backlog[idx])
		q.backlog[idx] = wsWorkItem{}
	}

	q.backlog = nil
	q.backlogHead = 0
	q.backlogCount = 0
	q.signalBacklogSpaceLocked()

	return dst
}

func isShuttingDown(ctx context.Context, quitChan, done <-chan struct{}) bool {
	if ctx != nil && ctx.Err() != nil {
		return true
	}

	select {
	case <-quitChan:
		return true
	case <-done:
		return true
	default:
		return false
	}
}

type channelTurn struct {
	orderer   *channelOrderer
	queue     *channelQueue
	channelID string
	done      <-chan struct{}
	emit      func(context.Context, *bridge.Event)
	//nolint:containedctx // per-turn commit context checked on drain and event send
	ctx    context.Context
	prev   *channelTurn
	next   *channelTurn
	ready  bool
	events []*bridge.Event
	once   sync.Once
}

type wsWorkItem struct {
	msg  *matterclient.Message
	turn *channelTurn
}

func (w wsWorkItem) channelID() string {
	if w.turn == nil {
		return ""
	}

	return w.turn.channelID
}

func (o *channelOrderer) acquireLocked(channelID string, done <-chan struct{}, emit func(context.Context, *bridge.Event)) (*channelQueue, *channelTurn) {
	if o.channels == nil {
		o.channels = make(map[string]*channelQueue)
	}

	q := o.channels[channelID]
	if q == nil {
		q = &channelQueue{}
		o.channels[channelID] = q
	}

	t := &channelTurn{
		orderer:   o,
		queue:     q,
		channelID: channelID,
		done:      done,
		emit:      emit,
		prev:      q.tail,
	}

	if q.tail != nil {
		q.tail.next = t
	} else {
		q.head = t
	}

	q.tail = t

	return q, t
}

func (o *channelOrderer) acquire(channelID string, done <-chan struct{}, emit func(context.Context, *bridge.Event)) *channelTurn {
	if channelID == "" {
		return nil
	}

	o.mu.Lock()
	_, t := o.acquireLocked(channelID, done, emit)
	o.mu.Unlock()

	return t
}

func (o *channelOrderer) enqueueWork(
	ctx context.Context,
	quitChan <-chan struct{},
	channelID string,
	msg *matterclient.Message,
	done <-chan struct{},
	emit func(context.Context, *bridge.Event),
) (wsWorkItem, bool, bool) {
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	o.mu.Lock()

	for {
		q := o.channels[channelID]
		if q == nil || q.activeWorkers < maxWorkersPerChannel || q.backlogCount < maxChannelWorkBacklog {
			break
		}

		if q.backlogSpace == nil {
			q.backlogSpace = make(chan struct{})
		}

		spaceCh := q.backlogSpace
		o.mu.Unlock()

		select {
		case <-spaceCh:
		case <-quitChan:
			return wsWorkItem{}, false, false
		case <-ctxDone:
			return wsWorkItem{}, false, false
		case <-done:
			return wsWorkItem{}, false, false
		}

		o.mu.Lock()
	}

	if isShuttingDown(ctx, quitChan, done) {
		o.mu.Unlock()

		return wsWorkItem{}, false, false
	}

	q, turn := o.acquireLocked(channelID, done, emit)
	item := wsWorkItem{msg: msg, turn: turn}

	if q.activeWorkers < maxWorkersPerChannel {
		q.activeWorkers++
		o.mu.Unlock()

		return item, true, true
	}

	q.pushBacklogLocked(item)
	o.mu.Unlock()

	return wsWorkItem{}, false, true
}

func (o *channelOrderer) nextChannelWork(ctx context.Context, quitChan, done <-chan struct{}, channelID string) (wsWorkItem, bool) {
	if channelID == "" {
		return wsWorkItem{}, false
	}

	shuttingDown := isShuttingDown(ctx, quitChan, done)

	o.mu.Lock()

	q := o.channels[channelID]
	if q == nil {
		o.mu.Unlock()

		return wsWorkItem{}, false
	}

	if !shuttingDown && q.backlogCount > 0 {
		next := q.popBacklogLocked()
		q.signalBacklogSpaceLocked()
		o.mu.Unlock()

		return next, true
	}

	if q.activeWorkers > 0 {
		q.activeWorkers--
	}

	var canceled []wsWorkItem
	if shuttingDown {
		canceled = q.drainBacklogLocked(nil)
	}

	if q.isIdleLocked() {
		delete(o.channels, channelID)
	}

	o.mu.Unlock()

	for _, item := range canceled {
		item.turn.cancel()
	}

	return wsWorkItem{}, false
}

func (o *channelOrderer) releaseChannelWorker(channelID string) {
	if channelID == "" {
		return
	}

	o.mu.Lock()

	if q := o.channels[channelID]; q != nil {
		if q.activeWorkers > 0 {
			q.activeWorkers--
		}

		q.signalBacklogSpaceLocked()

		if q.isIdleLocked() {
			delete(o.channels, channelID)
		}
	}

	o.mu.Unlock()
}

func (o *channelOrderer) cancelAllBacklogs() {
	var canceled []wsWorkItem

	o.mu.Lock()

	for channelID, q := range o.channels {
		canceled = q.drainBacklogLocked(canceled)
		if q.isIdleLocked() {
			delete(o.channels, channelID)
		}
	}

	o.mu.Unlock()

	for _, item := range canceled {
		item.turn.cancel()
	}
}

func (t *channelTurn) cancel() {
	if t == nil {
		return
	}

	t.once.Do(func() {
		t.orderer.mu.Lock()
		t.settleLocked(nil)
	})
}

func (t *channelTurn) settleLocked(filtered []*bridge.Event) {
	o := t.orderer
	q := t.queue

	// Skipped or canceled turns behind an unfinished predecessor unlink in O(1)
	// without spawning a waiting goroutine or retaining queue entries.
	if len(filtered) == 0 && t != q.head {
		t.unlinkLocked()
		o.mu.Unlock()

		return
	}

	t.ready = true
	t.events = filtered

	if len(filtered) > 0 {
		q.readyCount++
	}

	if q.draining || q.head != t {
		o.mu.Unlock()
		return
	}

	q.draining = true
	o.drainLocked(q, t.channelID)
}

func (t *channelTurn) waitForSpaceLocked(ctx context.Context) bool {
	o := t.orderer
	q := t.queue

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	for t != q.head && q.readyCount >= maxPendingChannelTurns {
		if q.spaceCh == nil {
			q.spaceCh = make(chan struct{})
		}

		spaceCh := q.spaceCh

		o.mu.Unlock()

		var canceled bool

		select {
		case <-spaceCh:
		case <-ctxDone:
			canceled = true
		case <-t.done:
			canceled = true
		}

		o.mu.Lock()

		if canceled {
			return false
		}
	}

	return true
}

func (t *channelTurn) unlinkLocked() {
	q := t.queue

	if t.prev != nil {
		t.prev.next = t.next
	}

	if t.next != nil {
		t.next.prev = t.prev
	} else {
		q.tail = t.prev
	}

	t.prev = nil
	t.next = nil
}

func (t *channelTurn) commit(ctx context.Context, events ...*bridge.Event) {
	if t == nil {
		return
	}

	t.once.Do(func() {
		var filtered []*bridge.Event

		if ctx == nil || ctx.Err() == nil {
			for _, ev := range events {
				if ev != nil {
					filtered = append(filtered, ev)
				}
			}
		}

		o := t.orderer

		o.mu.Lock()

		if len(filtered) > 0 && !t.waitForSpaceLocked(ctx) {
			filtered = nil
		}

		t.ctx = ctx
		t.settleLocked(filtered)
	})
}

func (o *channelOrderer) drainLocked(q *channelQueue, channelID string) {
	for q.head != nil && q.head.ready {
		head := q.head
		q.head = head.next

		if q.head != nil {
			q.head.prev = nil
		} else {
			q.tail = nil
		}

		head.prev = nil
		head.next = nil

		evs := head.events
		head.events = nil

		emitCtx := head.ctx
		//nolint:fatcontext // clearing per-turn context reference on pop, not nesting a context
		head.ctx = nil

		if len(evs) > 0 {
			q.readyCount--
		}

		if q.spaceCh != nil {
			close(q.spaceCh)
			q.spaceCh = nil
		}

		if len(evs) == 0 || head.emit == nil {
			continue
		}

		o.mu.Unlock()
		emitTurnEvents(emitCtx, head.done, head.emit, evs)
		o.mu.Lock()
	}

	q.draining = false

	if q.isIdleLocked() && o.channels[channelID] == q {
		delete(o.channels, channelID)
	}

	o.mu.Unlock()
}

func emitTurnEvents(ctx context.Context, done <-chan struct{}, emit func(context.Context, *bridge.Event), evs []*bridge.Event) {
	if ctx != nil && ctx.Err() != nil {
		return
	}

	if done != nil {
		select {
		case <-done:
			return
		default:
		}
	}

	for _, ev := range evs {
		if ctx != nil && ctx.Err() != nil {
			return
		}

		emit(ctx, ev)
	}
}

func wsEventChannelID(rmsg *model.WebSocketEvent) string {
	if rmsg == nil {
		return ""
	}

	if b := rmsg.GetBroadcast(); b != nil && b.ChannelId != "" {
		return b.ChannelId
	}

	wsData := rmsg.GetData()
	if chID, ok := wsData["channel_id"].(string); ok && chID != "" {
		return chID
	}

	for _, key := range [3]string{"post", "reaction", "channel"} {
		if chID := wsDataChannelID(key, wsData[key]); chID != "" {
			return chID
		}
	}

	return ""
}

func wsDataChannelID(key string, raw any) string {
	switch v := raw.(type) {
	case *model.Post:
		if v != nil {
			return v.ChannelId
		}
	case *model.Reaction:
		if v != nil {
			return v.ChannelId
		}
	case *model.Channel:
		if v != nil {
			return v.Id
		}
	case string:
		if v == "" {
			return ""
		}

		var partial struct {
			ID        string `json:"id"`
			ChannelID string `json:"channel_id"`
		}

		err := json.Unmarshal([]byte(v), &partial)
		if err != nil {
			return ""
		}

		if key == "channel" {
			return partial.ID
		}

		return partial.ChannelID
	}

	return ""
}

func isOrderedChannelEvent(eventType model.WebsocketEventType) bool {
	switch eventType {
	case model.WebsocketEventPosted,
		model.WebsocketEventPostEdited,
		model.WebsocketEventPostDeleted,
		model.WebsocketEventEphemeralMessage,
		model.WebsocketEventReactionAdded,
		model.WebsocketEventReactionRemoved,
		model.WebsocketEventUserAdded,
		model.WebsocketEventUserRemoved,
		model.WebsocketEventChannelCreated,
		model.WebsocketEventGroupAdded,
		model.WebsocketEventChannelDeleted,
		model.WebsocketEventChannelRestored,
		model.WebsocketEventChannelUpdated:
		return true
	default:
		return false
	}
}

type CachedPost struct {
	RootID     string
	ParentUser *bridge.UserInfo
	ReplyMsg   string
}

var (
	logger     *logrus.Entry
	loggerOnce sync.Once
)

func (m *Mattermost) Config() any {
	return &m.cfg.Current().Mattermost
}

func (m *Mattermost) BridgeConfig() *config.BridgeConfig {
	return &m.cfg.Current().Mattermost.Bridge
}

func (m *Mattermost) SharedConfig() *config.SharedConfig {
	return &m.cfg.Current().Mattermost.SharedConfig
}

func (m *Mattermost) FormatterConfig() *config.FormatterConfig {
	return &m.cfg.Current().Mattermost.Formatter
}

func (m *Mattermost) Connected() bool {
	return !m.loggedOut.Load() && m.connected.Load() && !m.authExpired.Load() && m.mc != nil && m.mc.Connected()
}

// UsersReady implements bridge.AsyncUserLoader.
func (m *Mattermost) UsersReady() bool {
	return m.usersReady.Load()
}

func (m *Mattermost) onUsersLoaded() {
	if m.loggedOut.Load() || m.authExpired.Load() {
		return
	}

	m.usersReady.Store(true)
	m.sendEvent(&bridge.Event{
		Type: "users_loaded",
		Data: &bridge.UsersLoadedEvent{},
	})
}

func (m *Mattermost) enterWorker() bool {
	m.workerMu.Lock()
	if m.loggedOut.Load() {
		m.workerMu.Unlock()

		return false
	}

	m.wg.Add(1)
	m.workerMu.Unlock()

	return true
}

func (m *Mattermost) goTracked(fn func()) bool {
	if !m.enterWorker() {
		return false
	}

	go func() {
		defer m.wg.Done()

		fn()
	}()

	return true
}

func (m *Mattermost) storeAuthExpiredErr(err error) {
	if err == nil {
		return
	}

	m.authErrMu.Lock()
	if m.authExpiredErr == nil {
		m.authExpiredErr = err
	}
	m.authErrMu.Unlock()
}

func (m *Mattermost) storedAuthExpiredErr() error {
	m.authErrMu.Lock()
	err := m.authExpiredErr
	m.authErrMu.Unlock()

	if err == nil {
		return bridge.WrapAuthExpired(matterclient.ErrAuthExpired)
	}

	return err
}

func (m *Mattermost) runOnWsConnect(wsCtx context.Context, onWsConnect func()) {
	if onWsConnect == nil {
		return
	}

	m.reconnectMu.Lock()
	defer m.reconnectMu.Unlock()

	if m.loggedOut.Load() || m.authExpired.Load() || (wsCtx != nil && wsCtx.Err() != nil) {
		return
	}

	onWsConnect()
}

func (m *Mattermost) notifyAuthExpired(onWsDisconnect func(error), err error) {
	if m.loggedOut.Load() || onWsDisconnect == nil {
		return
	}

	if !m.authNotified.CompareAndSwap(false, true) {
		return
	}

	onWsDisconnect(err)
}

func (m *Mattermost) closeDone() {
	m.doneOnce.Do(func() {
		if m.done != nil {
			close(m.done)
		}
	})
}

func (m *Mattermost) abortStartup(wsCancel context.CancelFunc, mc *matterclient.Client) {
	m.workerMu.Lock()
	m.loggedOut.Store(true)
	m.workerMu.Unlock()

	m.connected.Store(false)
	m.usersReady.Store(false)

	m.closeDone()

	if wsCancel != nil {
		wsCancel()
	}

	for _, c := range m.quitChan {
		close(c)
	}

	m.quitChan = nil

	if mc != nil {
		mc.CloseLocal()
	}

	m.wg.Wait()
}

func (m *Mattermost) GetLastSentMsgs() []string {
	data := make([]string, 0)
	if m.msgLastSentCache == nil {
		return data
	}

	for _, k := range m.msgLastSentCache.Keys() {
		if entry, ok := m.msgLastSentCache.Get(k); ok {
			data = append(data, "[@@"+k+"] "+entry.summary)
		}
	}

	return data
}

func (m *Mattermost) GetPostChannelID(ctx context.Context, postID string) string {
	post, err := m.mc.GetPost(ctx, postID)
	if err == nil && post != nil {
		return post.ChannelId
	}

	return ""
}

func (m *Mattermost) GetPostSizeLimit() int {
	return 16383
}

func (m *Mattermost) GetReplayEvents(ctx context.Context, channelID string, since int64) []*bridge.Event {
	// TODO: Switch from using GetPostsSince() to GetPostsAfter()
	// TODO: which also does pagination rather than the 200 post limit.
	// TODO: Or maybe a combination with GetPostsSince() getting the
	// TODO: first post ID to use for GetPostsAfter().
	return m.postListToEvents(ctx, m.mc.GetPostsSince(ctx, channelID, since), "replay", since)
}

func newInstanceTag() string {
	charset := []byte("abcdefghijklmnopqrstuvwxyz")
	b := make([]byte, 8)

	r := rand.New(rand.NewSource(time.Now().UnixNano())) //nolint:gosec
	for i := range b {
		b[i] = charset[r.Intn(len(charset))]
	}

	return string(b)
}

func applyMattermostLogLevels(ourlog *logrus.Logger, mc *matterclient.Client, rc *config.RuntimeConfig) {
	applyMattermostLogLevelsWithState(ourlog, mc, nil, rc)
}

func applyMattermostLogLevelsWithState(ourlog *logrus.Logger, mc *matterclient.Client, logState *bridge.ClientLogState, rc *config.RuntimeConfig) {
	switch {
	case rc.Trace:
		ourlog.SetLevel(logrus.TraceLevel)
	case rc.Debug:
		ourlog.SetLevel(logrus.DebugLevel)
	default:
		ourlog.SetLevel(logrus.InfoLevel)
	}

	if mc == nil {
		return
	}

	logState.Apply(logger, "matterclient", mc, rc, &rc.Mattermost.SharedConfig)
}

func applyMattermostRuntimeConfig(ourlog *logrus.Logger, mc *matterclient.Client, rc *config.RuntimeConfig) {
	applyMattermostRuntimeConfigWithState(ourlog, mc, nil, rc)
}

func applyMattermostRuntimeConfigWithState(ourlog *logrus.Logger, mc *matterclient.Client, logState *bridge.ClientLogState, rc *config.RuntimeConfig) {
	applyMattermostLogLevelsWithState(ourlog, mc, logState, rc)

	if mc == nil || rc == nil {
		return
	}

	mc.SetForceSyncOnReconnect(rc.Mattermost.ForceSyncOnReconnect)

	cutoff := rc.Mattermost.HeavySyncThreshold
	if cutoff == 0 {
		cutoff = 15 * time.Minute
	}

	mc.SetCacheClearCutoff(cutoff)
}

func New(ctx context.Context, cfg *config.Config, cred bridge.Credentials, eventChan chan *bridge.Event, onWsConnect func(), onWsDisconnect func(error)) (bridge.Bridger, *matterclient.Client, error) {
	rc := cfg.Current()

	// All users share one logger. Creating (and assigning) a new one on every login
	// races with everything that is logging at that moment, and it has to exist
	// before anything below logs, or the first failure would panic on a nil logger.
	loggerOnce.Do(func() {
		logger = bridge.NewLogger("bridge/mattermost")
	})

	ourlog := logger.Logger
	applyMattermostLogLevels(ourlog, nil, rc)

	if !rc.Mattermost.IgnoreServerVersion {
		ver := getServerVersion(ctx, cfg, cred)
		if ver != "" && !isSupportedVersion(ver) {
			logger.Warnf("mattermost version %s is below minimum supported version (%d)", ver, minSupportedMajorVersion)
		}
	}

	m := &Mattermost{
		credentials: cred,
		eventChan:   eventChan,
		cfg:         cfg,
		done:        make(chan struct{}),
		// Generate before loginToMattermost so workers reading instanceTag never race.
		instanceTag: newInstanceTag(),
	}

	m.dmChannelCache, _ = lru.New[string, string](128)
	m.msgParentCache, _ = lru.New[string, CachedPost](128)
	m.msgLastSentCache, _ = lru.New[string, lastSentEntry](128)
	m.lastTypingSent, _ = lru.New[string, int64](256)

	mc, err := m.loginToMattermost(ctx, ourlog, onWsConnect, onWsDisconnect)
	if err != nil {
		return nil, nil, err
	}

	// Register hook to update live on reloads. The hook keeps this client alive for as
	// long as it is registered, so Logout has to remove it again. Reconcile cfg.Current()
	// immediately in case a live reload occurred during loginToMattermost.
	m.unregisterReloadHook = cfg.RegisterReloadHook(func(newRC *config.RuntimeConfig) {
		applyMattermostRuntimeConfigWithState(ourlog, mc, &m.logState, newRC)
	})
	applyMattermostRuntimeConfigWithState(ourlog, mc, &m.logState, cfg.Current())

	return m, mc, nil
}

// broadcastOf returns the broadcast of the event, the server doesn't always send one.
func broadcastOf(rmsg *model.WebSocketEvent) *model.WebsocketBroadcast {
	if b := rmsg.GetBroadcast(); b != nil {
		return b
	}

	return &model.WebsocketBroadcast{}
}

func (m *Mattermost) NormalizePostID(msgID string) string {
	trimmed := strings.TrimSpace(msgID)
	if _, after, ok := strings.Cut(strings.ToLower(trimmed), "/pl/"); ok {
		if idx := strings.IndexAny(after, "/?#"); idx >= 0 {
			after = after[:idx]
		}

		trimmed = after
	}

	trimmed = strings.ToLower(trimmed)
	if model.IsValidId(trimmed) {
		return trimmed
	}

	return ""
}

func (m *Mattermost) resolvePostTeam(ctx context.Context, postID string, events []*bridge.Event) string {
	team := m.credentials.Team
	if m.mc == nil {
		return team
	}

	channelID := ""

	if len(events) > 0 {
		switch e := events[0].Data.(type) {
		case *bridge.ChannelMessageEvent:
			channelID = e.ChannelID
		case *bridge.DirectMessageEvent:
			channelID = e.ChannelID
		}
	}

	if channelID == "" {
		channelID = m.GetPostChannelID(ctx, postID)
	}

	if channelID == "" {
		return team
	}

	ch, err := m.GetChannel(ctx, channelID)
	if err != nil || ch == nil || ch.TeamID == "" {
		return team
	}

	if teamName := m.GetTeamName(ctx, ch.TeamID); teamName != "" {
		return teamName
	}

	return team
}

// PostURL returns the Mattermost post permalink for DETAILS and PERMALINK output,
// resolving the post's team when available so multi-team instances work accurately.
func (m *Mattermost) PostURL(ctx context.Context, postID string, events []*bridge.Event) string {
	postID = m.NormalizePostID(postID)
	if postID == "" {
		return ""
	}

	proto := "https"
	if m.cfg != nil && m.cfg.Mattermost().Insecure {
		proto = "http" //nolint:goconst
	}

	server := strings.TrimRight(m.credentials.Server, "/")
	server = strings.TrimPrefix(server, "https://")
	server = strings.TrimPrefix(server, "http://")

	team := m.resolvePostTeam(ctx, postID, events)
	if server == "" || team == "" {
		return ""
	}

	return proto + "://" + server + "/" + team + "/pl/" + postID
}

func (m *Mattermost) Ping(ctx context.Context, proto ...string) error {
	if m.mc == nil {
		return errors.New("client not initialized")
	}

	protocol := "ws"
	if len(proto) > 0 && proto[0] != "" {
		protocol = strings.ToLower(proto[0])
	}

	switch protocol {
	case "http", "rest":
		_, err := m.mc.HttpPing(ctx)
		if err != nil {
			return err
		}

		return nil

	default:
		return m.mc.WsPing(ctx)
	}
}

func (m *Mattermost) resolveTypingTarget(channelName string, preferNickname bool) (string, string) {
	if pID, ok := strings.CutPrefix(channelName, "@@"); ok {
		if !model.IsValidId(pID) {
			return "", ""
		}

		post := m.mc.GetCachedPost(pID)
		if post == nil || post.ChannelId == "" {
			return "", ""
		}

		parentID := pID
		if post.RootId != "" {
			parentID = post.RootId
		}

		return post.ChannelId, parentID
	}

	isChannel := strings.HasPrefix(channelName, "#")
	lookupName := strings.TrimPrefix(channelName, "#")

	if teamName, chName, hasSlash := strings.Cut(lookupName, "/"); hasSlash {
		team := m.mc.GetCachedTeamByName(teamName)
		if team == nil {
			return "", ""
		}

		return m.mc.GetCachedChannelID(chName, team.Id), ""
	}

	if isChannel {
		return m.mc.GetCachedChannelID(lookupName, m.mainTeamID()), ""
	}

	// Bare IRC targets are direct messages: resolve cached DMs directly so a
	// same-named public channel (#<nick>) can never hijack DM typing indicators.
	return m.mc.GetCachedDirectChannelIDByNick(lookupName, preferNickname), ""
}

func (m *Mattermost) allowTypingSend(channelID string, now int64) bool {
	m.typingMu.Lock()
	defer m.typingMu.Unlock()

	if m.lastTypingSent == nil {
		m.lastTypingSent, _ = lru.New[string, int64](256)
	}

	if last, ok := m.lastTypingSent.Get(channelID); ok && now-last < 4 {
		return false
	}

	m.lastTypingSent.Add(channelID, now)

	return true
}

func (m *Mattermost) SendTyping(ctx context.Context, channelName string) {
	if m.mc == nil || !m.Connected() || m.cfg == nil {
		return
	}

	rc := m.cfg.Current()
	if !rc.EnableTyping || rc.DisableSendTyping {
		return
	}

	if strings.HasPrefix(channelName, "&") {
		return
	}

	channelID, parentID := m.resolveTypingTarget(channelName, rc.Mattermost.PreferNickname)
	if channelID == "" {
		return
	}

	if !m.allowTypingSend(channelID, time.Now().Unix()) {
		return
	}

	if parentID != "" {
		logger.Tracef("Sending +typing: %s (%s, parent: %s)", channelName, channelID, parentID)
	} else {
		logger.Tracef("Sending +typing: %s (%s)", channelName, channelID)
	}

	_ = m.mc.WsSendTypingContext(ctx, channelID, parentID)
}

func (m *Mattermost) handleWsConnectCallback(wsCtx context.Context, onWsConnect func()) {
	if m.loggedOut.Load() || m.authExpired.Load() || wsCtx.Err() != nil {
		return
	}

	m.startupMu.Lock()
	if !m.initialLoginDone.Load() {
		m.preLoginDisconnected = false
		m.initialConnectPending = true
		m.startupMu.Unlock()

		return
	}
	m.startupMu.Unlock()

	if m.loggedOut.Load() || m.authExpired.Load() || wsCtx.Err() != nil {
		return
	}

	m.connected.Store(true)
	m.runOnWsConnect(wsCtx, onWsConnect)
}

func (m *Mattermost) handleWsDisconnectCallback(onWsDisconnect func(error), err error) {
	if m.loggedOut.Load() {
		return
	}

	m.connected.Store(false)

	if errors.Is(err, matterclient.ErrAuthExpired) {
		wrapped := bridge.WrapAuthExpired(err)
		m.storeAuthExpiredErr(wrapped)
		m.authExpired.Store(true)

		m.startupMu.Lock()
		ready := m.initialLoginDone.Load()
		m.startupMu.Unlock()

		if !ready {
			return
		}

		m.notifyAuthExpired(onWsDisconnect, wrapped)

		return
	}

	m.startupMu.Lock()
	if !m.initialLoginDone.Load() {
		m.preLoginDisconnected = true
		m.initialConnectPending = false
		m.startupMu.Unlock()

		return
	}
	m.startupMu.Unlock()

	if errors.Is(err, matterclient.ErrRoutineReconnect) {
		err = bridge.WrapRoutineReconnect(err)
	}

	if onWsDisconnect != nil {
		onWsDisconnect(err)
	}
}

//nolint:funlen
func (m *Mattermost) loginToMattermost(ctx context.Context, ourlog *logrus.Logger, onWsConnect func(), onWsDisconnect func(error)) (*matterclient.Client, error) {
	rc := m.cfg.Current()

	mc := matterclient.New(m.credentials.Login, m.credentials.Pass, m.credentials.Team, m.credentials.Server, m.credentials.MFAToken)
	mc.Matterircd = true

	if rc.Mattermost.Insecure {
		mc.NoTLS = true
	}

	// Anti-idle is handled across all bridges in mm-go-irckit via SetStatus.
	mc.AntiIdle = false
	mc.UserAgent = config.UserAgent

	// Bind m.mc, m.wsCtx, and mc.Ctx before registering callbacks or starting Login()
	// so callbacks (OnChannelNameResolved, OnWsConnect) and workers never race on them.
	wsCtx, wsCancel := context.WithCancel(ctx)
	m.wsCtx = wsCtx
	m.wsCancel = wsCancel
	m.mc = mc
	mc.Ctx = wsCtx
	mc.OnChannelNameResolved = m.onChannelNameResolved
	mc.OnWsConnect = func() {
		m.handleWsConnectCallback(wsCtx, onWsConnect)
	}
	mc.OnWsDisconnect = func(err error) {
		m.handleWsDisconnectCallback(onWsDisconnect, err)
	}
	mc.AsyncUserPrefetch = true
	mc.OnUsersLoaded = m.onUsersLoaded
	mc.LazyPublicChannels = true

	mc.Timeout = rc.ClientTimeout
	if mc.Timeout == 0 {
		mc.Timeout = 10
	}

	applyMattermostRuntimeConfigWithState(ourlog, mc, &m.logState, rc)

	mc.SkipTLSVerify = rc.Mattermost.SkipTLSVerify

	logger.Infof("login as %s (team: %s) on %s", m.credentials.Login, m.credentials.Team, m.credentials.Server)

	err := mc.Login(wsCtx)
	if err != nil {
		if errors.Is(err, matterclient.ErrAuthExpired) {
			err = bridge.WrapAuthExpired(err)
			m.storeAuthExpiredErr(err)
			m.authExpired.Store(true)
		} else if m.authExpired.Load() {
			err = m.storedAuthExpiredErr()
		}

		m.abortStartup(wsCancel, mc)
		logger.Error("login failed: ", m.redactErr(err))

		return nil, err
	}

	if m.authExpired.Load() {
		authErr := m.storedAuthExpiredErr()
		m.abortStartup(wsCancel, mc)

		return nil, authErr
	}

	if wsCtx.Err() != nil {
		m.abortStartup(wsCancel, mc)

		return nil, wsCtx.Err()
	}

	logger.Info("login succeeded")

	m.startWsWorkers()

	err = m.finishLoginStartup(wsCtx, wsCancel, mc, onWsConnect)
	if err != nil {
		return nil, err
	}

	return mc, nil
}

func (m *Mattermost) startWsWorkers() {
	quitChan := make(chan struct{})
	m.quitChan = append(m.quitChan, quitChan)

	workChan := make(chan wsWorkItem)

	// Single dispatcher reads MessageChan in FIFO WebSocket order and assigns
	// per-channel commit turns before fanning out to the 10-worker pool.
	m.goTracked(func() {
		m.dispatchWsMessages(m.wsCtx, quitChan, workChan)
	})

	// Start a pool of 10 concurrent workers
	for i := range 10 {
		// Extract the current prefix
		currentPrefix := ""
		if p, ok := logger.Data["prefix"].(string); ok {
			currentPrefix = p + ": "
		}

		// Create a new logger instance for this specific worker
		workerLogger := logger.WithField("prefix", fmt.Sprintf("%shandleWsMsg%d", currentPrefix, i))

		m.goTracked(func() {
			m.handleWsMessage(m.wsCtx, quitChan, workChan, workerLogger)
		})
	}
}

func (m *Mattermost) finishLoginStartup(wsCtx context.Context, wsCancel context.CancelFunc, mc *matterclient.Client, onWsConnect func()) error {
	m.startupMu.Lock()
	if m.authExpired.Load() {
		m.startupMu.Unlock()
		m.abortStartup(wsCancel, mc)

		return m.storedAuthExpiredErr()
	}

	if wsCtx.Err() != nil {
		m.startupMu.Unlock()
		m.abortStartup(wsCancel, mc)

		return wsCtx.Err()
	}

	m.connected.Store(mc.Connected() && !m.preLoginDisconnected)
	m.initialLoginDone.Store(true)

	runInitialConnect := !m.loggedOut.Load() && !m.preLoginDisconnected && m.initialConnectPending && onWsConnect != nil
	m.initialConnectPending = false
	m.startupMu.Unlock()

	if runInitialConnect {
		go m.runOnWsConnect(wsCtx, onWsConnect)
	}

	return nil
}

func orderedEventChannelID(message *matterclient.Message) string {
	if !isOrderedChannelEvent(message.Raw.EventType()) {
		return ""
	}

	if message.Post != nil && message.Post.ChannelId != "" {
		return message.Post.ChannelId
	}

	return wsEventChannelID(message.Raw)
}

func (m *Mattermost) dispatchWsMessages(ctx context.Context, quitChan <-chan struct{}, workChan chan<- wsWorkItem) {
	defer m.channelOrder.cancelAllBacklogs()

	for {
		select {
		case <-quitChan:
			return
		case <-ctx.Done():
			return
		case message := <-m.mc.MessageChan:
			if message == nil || message.Raw == nil {
				continue
			}

			item := wsWorkItem{msg: message}

			if channelID := orderedEventChannelID(message); channelID != "" {
				var dispatchNow, ok bool

				item, dispatchNow, ok = m.channelOrder.enqueueWork(ctx, quitChan, channelID, message, m.done, m.sendEventContext)
				if !ok {
					return
				}

				if !dispatchNow {
					continue
				}
			}

			select {
			case workChan <- item:
			case <-quitChan:
				item.turn.cancel()
				m.channelOrder.releaseChannelWorker(item.channelID())

				return
			case <-ctx.Done():
				item.turn.cancel()
				m.channelOrder.releaseChannelWorker(item.channelID())

				return
			}
		}
	}
}

func (m *Mattermost) handleWsMessage(ctx context.Context, quitChan chan struct{}, workChan <-chan wsWorkItem, logger *logrus.Entry) {
	for {
		logger.Trace("in handleWsMessage")

		select {
		case <-quitChan:
			logger.Trace("exiting handleWsMessage")
			return
		case <-ctx.Done():
			logger.Trace("exiting handleWsMessage, context done")
			return
		case item := <-workChan:
			channelID := item.channelID()

			for {
				m.processWsWorkItem(ctx, item, logger)

				if channelID == "" {
					break
				}

				var hasMore bool

				item, hasMore = m.channelOrder.nextChannelWork(ctx, quitChan, m.done, channelID)
				if !hasMore {
					break
				}
			}
		}
	}
}

func (m *Mattermost) isLogExcludedUser(ids ...string) bool {
	if m == nil || m.cfg == nil {
		return false
	}

	return m.cfg.Current().Mattermost.Bridge.IsLogExcludedUser(ids...)
}

func (m *Mattermost) isLogExcludedUserID(userID string) bool {
	if m == nil || m.cfg == nil {
		return false
	}

	return m.isLogExcludedUserIDWithCfg(&m.cfg.Current().Mattermost.Bridge, userID)
}

func (m *Mattermost) isLogExcludedUserIDWithCfg(brCfg *config.BridgeConfig, userID string) bool {
	if userID == "" || !brCfg.HasLogExcludeUsers() {
		return false
	}

	if brCfg.IsLogExcludedUser(userID) {
		return true
	}

	if m != nil && m.mc != nil {
		if u := m.mc.GetCachedUser(userID); u != nil {
			return brCfg.IsLogExcludedUser(u.Username, u.Nickname)
		}
	}

	return false
}

func formatMattermostGMDisplayName(displayName string) string {
	if displayName == "" {
		return ""
	}

	return strings.ReplaceAll(strings.ReplaceAll(displayName, ", ", "-"), " ", "_")
}

func (m *Mattermost) IsLogExcludedChannelID(channelID string) bool {
	if m == nil || m.cfg == nil {
		return false
	}

	return m.isLogExcludedChannelWithCfg(context.Background(), &m.cfg.Current().Mattermost.Bridge, channelID)
}

func (m *Mattermost) isLogExcludedChannelWithCfg(ctx context.Context, brCfg *config.BridgeConfig, channelID string, names ...string) bool {
	if !brCfg.HasLogExcludeChannels() {
		return false
	}

	var ch *model.Channel
	if channelID != "" && m != nil && m.mc != nil {
		ch = m.mc.GetCachedChannel(channelID)
		if ch != nil && ch.Type == model.ChannelTypeDirect {
			return false
		}
	}

	if brCfg.IsLogExcludedChannel(channelID) {
		return true
	}

	if ch != nil {
		return m.isLogExcludedCachedChannel(ctx, brCfg, ch, names)
	}

	return brCfg.IsLogExcludedChannel(names...)
}

func (m *Mattermost) isLogExcludedGroupDM(brCfg *config.BridgeConfig, ch *model.Channel, names []string) bool {
	gmName := ""
	if m != nil && m.mc != nil {
		gmName = m.mc.GetCachedChannelName(ch.Id)
	}

	formattedDisplay := ""
	if gmName == "" {
		formattedDisplay = formatMattermostGMDisplayName(ch.DisplayName)
	}

	return brCfg.IsLogExcludedChannel(ch.Name, ch.DisplayName, gmName, formattedDisplay) ||
		brCfg.IsLogExcludedChannel(names...)
}

func (m *Mattermost) isLogExcludedCachedChannel(ctx context.Context, brCfg *config.BridgeConfig, ch *model.Channel, names []string) bool {
	if ch.Type == model.ChannelTypeGroup {
		return m.isLogExcludedGroupDM(brCfg, ch, names)
	}

	if m != nil && m.mc != nil && ch.TeamId != "" && ch.Name != "" {
		if teamName := m.mc.GetTeamName(ctx, ch.TeamId); teamName != "" && brCfg.IsLogExcludedChannel(teamName+"/"+ch.Name) {
			return true
		}
	}

	mainTeamID := m.mainTeamID()
	if ch.TeamId != "" && mainTeamID != "" && ch.TeamId != mainTeamID {
		return hasExcludedTeamPrefixedName(brCfg, names)
	}

	return brCfg.IsLogExcludedChannel(ch.Name, ch.DisplayName) || brCfg.IsLogExcludedChannel(names...)
}

func hasExcludedTeamPrefixedName(brCfg *config.BridgeConfig, names []string) bool {
	for _, name := range names {
		if strings.Contains(name, "/") && brCfg.IsLogExcludedChannel(name) {
			return true
		}
	}

	return false
}

func (m *Mattermost) isLogExcludedWsChannel(ctx context.Context, brCfg *config.BridgeConfig, data map[string]any, broadcast *model.WebsocketBroadcast, channelID string) bool {
	if !brCfg.HasLogExcludeChannels() {
		return false
	}

	chType, _ := data["channel_type"].(string)
	if chType == "D" {
		return false
	}

	channelName, _ := data["channel_name"].(string)
	displayName, _ := data["channel_display_name"].(string)

	if chType == "G" {
		return m.isLogExcludedChannelWithCfg(ctx, brCfg, channelID, channelName, displayName, formatMattermostGMDisplayName(displayName))
	}

	teamID, _ := data["team_id"].(string)
	if teamID == "" && broadcast != nil {
		teamID = broadcast.TeamId
	}

	teamPrefixed := ""

	if m != nil && m.mc != nil && teamID != "" && channelName != "" {
		if teamName := m.mc.GetTeamName(ctx, teamID); teamName != "" {
			teamPrefixed = teamName + "/" + channelName
		}
	}

	mainTeamID := m.mainTeamID()
	if teamID != "" && mainTeamID != "" && teamID != mainTeamID {
		return m.isLogExcludedChannelWithCfg(ctx, brCfg, channelID, teamPrefixed)
	}

	return m.isLogExcludedChannelWithCfg(ctx, brCfg, channelID, channelName, displayName, teamPrefixed)
}

type wsPostSummary struct {
	Type             string
	ChannelID        string
	UserID           string
	OverrideUsername string
}

func wsPostSummaryFromPost(post *model.Post) wsPostSummary {
	if post == nil {
		return wsPostSummary{}
	}

	overrideUsername, _ := post.GetProps()["override_username"].(string)

	return wsPostSummary{
		Type:             post.Type,
		ChannelID:        post.ChannelId,
		UserID:           post.UserId,
		OverrideUsername: overrideUsername,
	}
}

func extractWsPostSummary(message *matterclient.Message) wsPostSummary {
	if message == nil {
		return wsPostSummary{}
	}

	if message.Post != nil {
		return wsPostSummaryFromPost(message.Post)
	}

	if message.Raw == nil {
		return wsPostSummary{}
	}

	switch post := message.Raw.GetData()["post"].(type) {
	case *model.Post:
		return wsPostSummaryFromPost(post)
	case string:
		if post == "" {
			return wsPostSummary{}
		}

		var decoded struct {
			Type      string         `json:"type"`
			ChannelID string         `json:"channel_id"`
			UserID    string         `json:"user_id"`
			Props     map[string]any `json:"props"`
		}

		err := json.Unmarshal([]byte(post), &decoded)
		if err != nil {
			return wsPostSummary{}
		}

		overrideUsername, _ := decoded.Props["override_username"].(string)

		return wsPostSummary{
			Type:             decoded.Type,
			ChannelID:        decoded.ChannelID,
			UserID:           decoded.UserID,
			OverrideUsername: overrideUsername,
		}
	default:
		return wsPostSummary{}
	}
}

type wsReactionSummary struct {
	ChannelID string
	UserID    string
}

func extractWsReactionSummary(raw *model.WebSocketEvent) wsReactionSummary {
	if raw == nil {
		return wsReactionSummary{}
	}

	summary := wsReactionSummary{
		ChannelID: broadcastOf(raw).ChannelId,
	}

	switch reaction := raw.GetData()["reaction"].(type) {
	case *model.Reaction:
		if reaction != nil {
			summary.ChannelID = cmp.Or(summary.ChannelID, reaction.ChannelId)
			summary.UserID = reaction.UserId
		}
	case string:
		if reaction != "" {
			var decoded struct {
				ChannelID string `json:"channel_id"`
				UserID    string `json:"user_id"`
			}

			err := json.Unmarshal([]byte(reaction), &decoded)
			if err == nil {
				summary.ChannelID = cmp.Or(summary.ChannelID, decoded.ChannelID)
				summary.UserID = decoded.UserID
			}
		}
	}

	return summary
}

type wsUserSummary struct {
	ID       string
	Username string
	Nickname string
}

func extractWsUserSummary(data map[string]any) wsUserSummary {
	if data == nil {
		return wsUserSummary{}
	}

	switch u := data["user"].(type) {
	case *model.User:
		if u != nil {
			return wsUserSummary{ID: u.Id, Username: u.Username, Nickname: u.Nickname}
		}
	case string:
		if u != "" {
			var decoded struct {
				ID       string `json:"id"`
				Username string `json:"username"`
				Nickname string `json:"nickname"`
			}

			err := json.Unmarshal([]byte(u), &decoded)
			if err == nil {
				return wsUserSummary{ID: decoded.ID, Username: decoded.Username, Nickname: decoded.Nickname}
			}
		}
	case map[string]any:
		id, _ := u["id"].(string)
		username, _ := u["username"].(string)
		nickname, _ := u["nickname"].(string)

		return wsUserSummary{ID: id, Username: username, Nickname: nickname}
	}

	return wsUserSummary{}
}

func hasBroadcastActorUserID(eventType model.WebsocketEventType) bool {
	switch eventType {
	case model.WebsocketEventTyping,
		model.WebsocketEventStatusChange,
		model.WebsocketEventLeaveTeam,
		model.WebsocketEventUserRemoved:
		return true
	default:
		return false
	}
}

func (m *Mattermost) isLogExcludedWsMessageWithUser(ctx context.Context, message *matterclient.Message, userSummary wsUserSummary) bool {
	if m == nil || m.cfg == nil || message == nil || message.Raw == nil {
		return false
	}

	brCfg := &m.cfg.Current().Mattermost.Bridge
	if !brCfg.HasLogExcludeUsers() && !brCfg.HasLogExcludeChannels() {
		return false
	}

	eventType := message.Raw.EventType()
	data := message.Raw.GetData()
	broadcast := message.Raw.GetBroadcast()

	postSummary, reactionSummary, channelExcluded := m.checkWsChannelExclusion(ctx, brCfg, eventType, message, data, broadcast)
	if channelExcluded {
		return true
	}

	return m.isLogExcludedWsUser(brCfg, eventType, data, broadcast, postSummary, reactionSummary, userSummary)
}

func extractWsThreadPostSummary(data map[string]any) wsPostSummary {
	if data == nil {
		return wsPostSummary{}
	}

	switch thread := data["thread"].(type) {
	case *model.ThreadResponse:
		if thread != nil {
			return wsPostSummaryFromPost(thread.Post)
		}
	case string:
		if thread == "" {
			return wsPostSummary{}
		}

		var decoded struct {
			Post struct {
				Type      string         `json:"type"`
				ChannelID string         `json:"channel_id"`
				UserID    string         `json:"user_id"`
				Props     map[string]any `json:"props"`
			} `json:"post"`
		}

		err := json.Unmarshal([]byte(thread), &decoded)
		if err != nil {
			return wsPostSummary{}
		}

		overrideUsername, _ := decoded.Post.Props["override_username"].(string)

		return wsPostSummary{
			Type:             decoded.Post.Type,
			ChannelID:        decoded.Post.ChannelID,
			UserID:           decoded.Post.UserID,
			OverrideUsername: overrideUsername,
		}
	}

	return wsPostSummary{}
}

func (m *Mattermost) areAllWsViewedChannelsExcluded(ctx context.Context, brCfg *config.BridgeConfig, data map[string]any) bool {
	channelTimes, ok := data["channel_times"].(map[string]any)
	if !ok || len(channelTimes) == 0 {
		return false
	}

	for chID := range channelTimes {
		if !m.isLogExcludedChannelWithCfg(ctx, brCfg, chID) {
			return false
		}
	}

	return true
}

func (m *Mattermost) checkWsChannelExclusion(
	ctx context.Context,
	brCfg *config.BridgeConfig,
	eventType model.WebsocketEventType,
	message *matterclient.Message,
	data map[string]any,
	broadcast *model.WebsocketBroadcast,
) (wsPostSummary, wsReactionSummary, bool) {
	switch eventType {
	case model.WebsocketEventPosted,
		model.WebsocketEventPostEdited,
		model.WebsocketEventPostDeleted,
		model.WebsocketEventEphemeralMessage:
		postSummary := extractWsPostSummary(message)
		excluded := brCfg.HasLogExcludeChannels() &&
			!strings.HasPrefix(postSummary.Type, model.PostSystemMessagePrefix) &&
			m.isLogExcludedWsChannel(ctx, brCfg, data, broadcast, cmp.Or(postSummary.ChannelID, broadcastOf(message.Raw).ChannelId))

		return postSummary, wsReactionSummary{}, excluded
	case model.WebsocketEventThreadUpdated:
		postSummary := extractWsThreadPostSummary(data)
		excluded := brCfg.HasLogExcludeChannels() &&
			!strings.HasPrefix(postSummary.Type, model.PostSystemMessagePrefix) &&
			m.isLogExcludedChannelWithCfg(ctx, brCfg, cmp.Or(postSummary.ChannelID, broadcastOf(message.Raw).ChannelId))

		return postSummary, wsReactionSummary{}, excluded
	case model.WebsocketEventReactionAdded, model.WebsocketEventReactionRemoved:
		reactionSummary := extractWsReactionSummary(message.Raw)
		excluded := brCfg.HasLogExcludeChannels() && m.isLogExcludedChannelWithCfg(ctx, brCfg, reactionSummary.ChannelID)

		return wsPostSummary{}, reactionSummary, excluded
	case model.WebsocketEventTyping, model.WebsocketEventPostUnread, "channel_viewed":
		chID, _ := data["channel_id"].(string)
		excluded := brCfg.HasLogExcludeChannels() && m.isLogExcludedChannelWithCfg(ctx, brCfg, cmp.Or(chID, broadcastOf(message.Raw).ChannelId))

		return wsPostSummary{}, wsReactionSummary{}, excluded
	case model.WebsocketEventMultipleChannelsViewed:
		excluded := brCfg.HasLogExcludeChannels() && m.areAllWsViewedChannelsExcluded(ctx, brCfg, data)

		return wsPostSummary{}, wsReactionSummary{}, excluded
	default:
		return wsPostSummary{}, wsReactionSummary{}, false
	}
}

func (m *Mattermost) isLogExcludedWsUser(
	brCfg *config.BridgeConfig,
	eventType model.WebsocketEventType,
	data map[string]any,
	broadcast *model.WebsocketBroadcast,
	postSummary wsPostSummary,
	reactionSummary wsReactionSummary,
	userSummary wsUserSummary,
) bool {
	if !brCfg.HasLogExcludeUsers() {
		return false
	}

	if brCfg.IsLogExcludedUser(postSummary.OverrideUsername, userSummary.ID, userSummary.Username, userSummary.Nickname) {
		return true
	}

	if m.isLogExcludedUserIDWithCfg(brCfg, postSummary.UserID) ||
		m.isLogExcludedUserIDWithCfg(brCfg, reactionSummary.UserID) ||
		m.isLogExcludedUserIDWithCfg(brCfg, userSummary.ID) {
		return true
	}

	if senderName, ok := data["sender_name"].(string); ok && senderName != "" {
		if brCfg.IsLogExcludedUser(senderName, strings.TrimPrefix(senderName, "@")) {
			return true
		}
	}

	if userID, ok := data["user_id"].(string); ok && userID != "" {
		return m.isLogExcludedUserIDWithCfg(brCfg, userID)
	}

	if hasBroadcastActorUserID(eventType) && broadcast != nil {
		return m.isLogExcludedUserIDWithCfg(brCfg, broadcast.UserId)
	}

	return false
}

func (m *Mattermost) redactLogs() bool {
	return m != nil && m.cfg.RedactMessageLogsEnabled()
}

func (m *Mattermost) redactVal(s string) string {
	return config.RedactLogValue(m.redactLogs(), s)
}

func (m *Mattermost) redactErr(err error) error {
	return config.RedactLogError(m.redactLogs(), err)
}

func formatRedactedWsEvent(ev *model.WebSocketEvent) string {
	if ev == nil {
		return "<nil>"
	}

	b := broadcastOf(ev)

	return fmt.Sprintf("event=%s channel=%s user=%s team=%s seq=%d", ev.EventType(), b.ChannelId, b.UserId, b.TeamId, ev.GetSequence())
}

func formatRedactedMattermostPost(post *model.Post) string {
	if post == nil {
		return "<nil>"
	}

	return fmt.Sprintf("post id=%s channel=%s user=%s root=%s type=%s", post.Id, post.ChannelId, post.UserId, post.RootId, post.Type)
}

func (m *Mattermost) logUnresolvedDM(prefix string, rmsg *model.WebSocketEvent, logger *logrus.Entry) {
	if logger == nil {
		return
	}

	if m.redactLogs() {
		logger.Errorf("%s: couldn't resolve sender or receiver: %s", prefix, formatRedactedWsEvent(rmsg))

		return
	}

	logger.Errorf("%s: couldn't resolve sender or receiver: %#v", prefix, rmsg)
}

func (m *Mattermost) logReactionPostLookupError(reaction model.Reaction, err error, logger *logrus.Entry) {
	if logger == nil {
		return
	}

	if m.redactLogs() {
		logger.Errorf("Unable to get post info for reaction post=%s channel=%s user=%s emoji=%s: %v",
			reaction.PostId, reaction.ChannelId, reaction.UserId, config.RedactLogPayload(reaction.EmojiName), config.RedactLogError(true, err))

		return
	}

	logger.Errorf("Unable to get post info for reaction %#v: %v", reaction, err)
}

func (m *Mattermost) traceRedactedUnlessExcludedf(excluded bool, log *logrus.Entry, format, val string) {
	if !excluded && entryLevelEnabled(log, logrus.TraceLevel) {
		log.Tracef(format, m.redactVal(val))
	}
}

func (m *Mattermost) traceIDRedactedUnlessExcludedf(excluded bool, log *logrus.Entry, format, id, val string) {
	if !excluded && entryLevelEnabled(log, logrus.TraceLevel) {
		log.Tracef(format, id, m.redactVal(val))
	}
}

func (m *Mattermost) logParentPostLookupError(data *model.Post, err error, logger *logrus.Entry) {
	if logger == nil {
		return
	}

	if m.redactLogs() {
		logger.Errorf("Unable to get parent post for %s: %v", formatRedactedMattermostPost(data), config.RedactLogError(true, err))

		return
	}

	logger.Errorf("Unable to get parent post for %#v", data)
}

func entryLevelEnabled(log *logrus.Entry, level logrus.Level) bool {
	return log != nil && log.Logger != nil && log.Logger.IsLevelEnabled(level)
}

func (m *Mattermost) logWsWorkItem(ctx context.Context, message *matterclient.Message, logLevel logrus.Level, logger *logrus.Entry) {
	if !entryLevelEnabled(logger, logLevel) {
		return
	}

	data := message.Raw.GetData()
	userSummary := extractWsUserSummary(data)

	if m.isLogExcludedWsMessageWithUser(ctx, message, userSummary) {
		return
	}

	userInfo := ""

	if userSummary.Username != "" {
		userInfo = " [User: " + userSummary.Username + " (ID: " + userSummary.ID + ")]"
	} else if userID, ok := data["user_id"].(string); ok && userID != "" {
		userInfo = " [UserID: " + userID + "]"
	}

	if m.redactLogs() {
		summary := formatRedactedWsEvent(message.Raw)
		if logLevel == logrus.TraceLevel {
			logger.Tracef("WsRecvr%s: %s [redacted]", userInfo, summary)
		} else {
			logger.Debugf("WsRcvr%s: %s [redacted]", userInfo, summary)
		}

		return
	}

	if logLevel == logrus.TraceLevel {
		logger.Tracef("WsRecvr%s: %#v", userInfo, message.Raw)
	} else {
		logger.Debugf("WsRcvr%s: %#v", userInfo, message.Raw)
	}

	if entryLevelEnabled(logger, logrus.TraceLevel) {
		logger.Tracef("%s %s", userInfo, spew.Sdump(message))
	}
}

//nolint:cyclop
func (m *Mattermost) processWsWorkItem(ctx context.Context, item wsWorkItem, logger *logrus.Entry) {
	defer item.turn.cancel()

	message := item.msg
	eventType := message.Raw.EventType()

	logLevel := logrus.DebugLevel

	switch eventType {
	case model.WebsocketEventTyping,
		model.WebsocketEventUserUpdated,
		model.WebsocketEventMultipleChannelsViewed,
		model.WebsocketEventPreferencesChanged,
		model.WebsocketEventSidebarCategoryUpdated:
		logLevel = logrus.TraceLevel
	}

	m.logWsWorkItem(ctx, message, logLevel, logger)

	switch eventType {
	case model.WebsocketEventConfigChanged:
		m.handleConfigChangedEvent(message.Raw, logger)
	case model.WebsocketEventPosted,
		model.WebsocketEventPostEdited,
		model.WebsocketEventPostDeleted,
		model.WebsocketEventEphemeralMessage:
		m.handleWsActionPost(ctx, message.Raw, message.Post, item.turn, logger)
	case model.WebsocketEventUserRemoved:
		m.handleWsActionUserRemoved(ctx, message.Raw, item.turn, logger)
	case model.WebsocketEventUserAdded:
		m.handleWsActionUserAdded(ctx, message.Raw, item.turn, logger)
	case model.WebsocketEventChannelCreated, model.WebsocketEventGroupAdded:
		m.handleWsActionChannelCreated(ctx, message.Raw, item.turn, logger)
	case model.WebsocketEventChannelDeleted:
		m.handleWsActionChannelDeleted(ctx, message.Raw, item.turn, logger)
	case model.WebsocketEventChannelRestored:
		m.handleWsActionChannelCreated(ctx, message.Raw, item.turn, logger)
	case model.WebsocketEventChannelUpdated:
		m.handleWsActionChannelUpdated(ctx, message.Raw, item.turn, logger)
	case model.WebsocketEventUserUpdated:
		m.handleWsActionUserUpdated(message.Raw, logger)
	case model.WebsocketEventStatusChange:
		m.handleStatusChangeEvent(message.Raw)
	case model.WebsocketEventReactionAdded, model.WebsocketEventReactionRemoved:
		m.handleReactionEvent(ctx, message.Raw, item.turn, logger)
	case model.WebsocketEventLeaveTeam:
		m.handleWsActionLeaveTeam(ctx, message.Raw, logger)
	case model.WebsocketEventTyping:
		m.handleTypingEvent(ctx, message.Raw, logger)
	}
}

func (m *Mattermost) Invite(ctx context.Context, channelID, username string) error {
	_, err := m.mc.AddChannelMember(ctx, channelID, username)
	return err
}

func (m *Mattermost) IsChannelMember(channelID string) bool {
	return m.mc.IsChannelMember(channelID)
}

func (m *Mattermost) Join(ctx context.Context, channelName string) (string, string, error) {
	channelName = strings.TrimSpace(strings.TrimPrefix(channelName, "#"))
	if channelName == "" || m.mc.IsDMChannelName(channelName) {
		return "", "", errors.New("channel not found: check if the channel exists, if you are using the URL slug, or if it is private")
	}

	teamID := ""

	if teamName, chName, ok := strings.Cut(channelName, "/"); ok {
		if teamName == "" || chName == "" {
			return "", "", errors.New("channel not found: check if the channel exists, if you are using the URL slug, or if it is private")
		}

		team, err := m.mc.GetTeamByName(ctx, teamName)
		if team == nil {
			if err != nil {
				return "", "", fmt.Errorf("team not found: %v", err)
			}

			return "", "", fmt.Errorf("team not found")
		}

		teamID = team.Id
		channelName = chName
	}

	if teamID == "" {
		teamID = m.mainTeamID()
	}

	channelID := m.mc.GetChannelID(ctx, channelName, teamID)
	if channelID == "" {
		return "", "", fmt.Errorf("channel not found: check if the channel exists, if you are using the URL slug, or if it is private")
	}

	if ch := m.mc.GetCachedChannel(channelID); ch != nil && (ch.Type == model.ChannelTypeDirect || m.mc.IsDMChannelName(ch.Name)) {
		return "", "", errors.New("cannot join direct message channel")
	}

	err := m.mc.JoinChannel(ctx, channelID)
	if entryLevelEnabled(logger, logrus.DebugLevel) {
		logger.Debugf("Join channel %s (id: %s), err: %v", channelName, channelID, m.redactErr(err))
	}

	if err != nil {
		return "", "", fmt.Errorf("cannot join channel: %v", err)
	}

	topic := m.mc.GetChannelHeader(ctx, channelID)

	return channelID, topic, nil
}

func (m *Mattermost) List(ctx context.Context) (map[string]string, error) {
	err := m.mc.EnsurePublicChannels(ctx)
	if err != nil {
		return nil, err
	}

	channelinfo := make(map[string]string)
	mainTeamID := m.mainTeamID()

	for _, channel := range append(m.mc.GetChannels(), m.mc.GetMoreChannels()...) {
		// FIXME: This needs to be broken up into multiple messages to fit <510 chars
		if channel.DeleteAt > 0 || channel.Type == model.ChannelTypeDirect || m.mc.IsDMChannelName(channel.Name) {
			continue
		}

		channelName := m.listChannelName(ctx, channel, mainTeamID)
		channelinfo[channelName] = strings.ReplaceAll(channel.Header, "\n", " | ")
	}

	return channelinfo, nil
}

func (m *Mattermost) listChannelName(ctx context.Context, channel *model.Channel, mainTeamID string) string {
	if channel.Type == model.ChannelTypeGroup {
		if name := m.GetChannelName(ctx, channel.Id); strings.HasPrefix(name, "#") {
			return name
		}

		return "#" + channel.Name
	}

	// prefix channels outside of our team with team name
	if channel.TeamId != "" && channel.TeamId != mainTeamID {
		if teamName := m.mc.GetTeamName(ctx, channel.TeamId); teamName != "" {
			return teamName + "/" + channel.Name
		}
	}

	return "#" + channel.Name
}

func (m *Mattermost) Part(ctx context.Context, channelID string) error {
	if channelID == "" {
		return errors.New("channel not found")
	}

	if ch := m.mc.GetCachedChannel(channelID); ch != nil && (ch.Type == model.ChannelTypeDirect || m.mc.IsDMChannelName(ch.Name)) {
		return errors.New("cannot part direct message channel")
	}

	return m.mc.RemoveUserFromChannel(ctx, channelID, m.myUserID())
}

func (m *Mattermost) UpdateChannels(ctx context.Context) error {
	return m.mc.UpdateChannels(ctx)
}

// Logout is safe to call more than once, only the first call does something.
func (m *Mattermost) Logout(ctx context.Context) error {
	m.logoutOnce.Do(func() { m.logout(ctx) })

	return nil
}

func (m *Mattermost) logout(ctx context.Context) {
	m.workerMu.Lock()
	m.loggedOut.Store(true)
	m.workerMu.Unlock()

	m.connected.Store(false)
	m.usersReady.Store(false)

	// The hook keeps this client (and with it everything we cached) alive.
	if m.unregisterReloadHook != nil {
		m.unregisterReloadHook()
	}

	m.sendLogoutEvent(ctx)

	// Release everything that is still trying to hand over an event, and stop the workers.
	m.closeDone()

	if m.wsCancel != nil {
		m.wsCancel()
	}

	for _, c := range m.quitChan {
		close(c)
	}

	m.quitChan = nil

	mc := m.mc
	if mc != nil {
		// Tear down the local WebSocket and background loops synchronously before
		// awaiting bridge workers, leaving only remote HTTP session invalidation async.
		mc.CloseLocal()
	}

	m.wg.Wait()

	m.purgeCaches()

	if mc == nil {
		return
	}

	logoutCtx, cancel := logoutContext(ctx, mc.Timeout)

	go func() {
		defer cancel()

		_ = mc.Logout(logoutCtx)

		logger.Info("logout succeeded")
	}()
}

func (m *Mattermost) purgeCaches() {
	if m.dmChannelCache != nil {
		m.dmChannelCache.Purge()
	}

	if m.msgParentCache != nil {
		m.msgParentCache.Purge()
	}

	if m.msgLastSentCache != nil {
		m.msgLastSentCache.Purge()
	}

	m.typingMu.Lock()
	if m.lastTypingSent != nil {
		m.lastTypingSent.Purge()
	}
	m.typingMu.Unlock()

	m.bannerMu.Lock()
	m.lastBannerText = ""
	m.bannerMu.Unlock()
}

// sendLogoutEvent tells the event loop that we're done. The loop may never have started, or
// it ended already when the user disconnected (ctx is canceled then), so don't wait for it forever.
func (m *Mattermost) sendLogoutEvent(ctx context.Context) {
	if m.eventChan == nil {
		return
	}

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	timer := time.NewTimer(time.Second)
	defer timer.Stop()

	select {
	case m.eventChan <- &bridge.Event{Type: "logout", Data: &bridge.LogoutEvent{}}:
	case <-ctxDone:
	case <-timer.C:
	}
}

// logoutContext returns the context for the request that invalidates the session. The
// context of the user is already canceled when they disconnected, which would make the
// request fail right away and leave the session alive on the server. So only keep its
// values, and bound the request ourselves.
func logoutContext(ctx context.Context, timeoutSeconds int) (context.Context, context.CancelFunc) {
	timeout := time.Duration(timeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	if ctx == nil {
		return context.WithTimeout(context.Background(), timeout)
	}

	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

// sendEvent hands the event over to the event loop. The event loop stops reading
// after it received the logout event, so give up when we're logged out instead
// of blocking the caller (and with it a websocket worker) forever.
func (m *Mattermost) sendEvent(ev *bridge.Event) {
	if m.loggedOut.Load() || m.eventChan == nil {
		return
	}

	select {
	case m.eventChan <- ev:
	case <-m.done:
	}
}

func (m *Mattermost) sendEventContext(ctx context.Context, ev *bridge.Event) {
	if m.loggedOut.Load() || m.eventChan == nil {
		return
	}

	if ctx == nil {
		m.sendEvent(ev)
		return
	}

	select {
	case m.eventChan <- ev:
	case <-ctx.Done():
	case <-m.done:
	}
}

func (m *Mattermost) MsgUser(ctx context.Context, userID, text string) (string, error) {
	return m.MsgUserThread(ctx, userID, "", text)
}

func (m *Mattermost) MsgUserThread(ctx context.Context, userID, parentID, text string) (string, error) {
	channelID, err := m.getDMChannelID(ctx, userID)
	if err != nil {
		return "", err
	}

	// build & send the message
	text = strings.ReplaceAll(text, "\r", "")

	return m.MsgChannelThread(ctx, channelID, parentID, text)
}

func (m *Mattermost) MsgChannel(ctx context.Context, channelID, text string) (string, error) {
	return m.MsgChannelThread(ctx, channelID, "", text)
}

func (m *Mattermost) MsgChannelThread(ctx context.Context, channelID, parentID, text string) (string, error) {
	myID := m.myUserID()

	props := map[string]any{
		"matterircd_" + myID: m.instanceTag,
	}

	msgType := ""
	// CTCP ACTION (/me)
	if after, ok := strings.CutPrefix(text, "\x01ACTION "); ok {
		text = after
		text = strings.TrimSuffix(text, "\x01")
		msgType = "me"
	}

	post := &model.Post{
		UserId:    myID,
		ChannelId: channelID,
		Message:   text,
		RootId:    parentID,
		Type:      msgType,
	}

	post.SetProps(props)

	rp, err := m.mc.CreatePost(ctx, post)
	if err != nil {
		return "", err
	}

	return rp.Id, nil
}

func (m *Mattermost) ModifyPost(ctx context.Context, msgID, text string) error {
	if text == "" {
		err := m.mc.DeleteMessage(ctx, msgID)
		if err != nil {
			return err
		}

		m.evictLastSentPost(msgID, "")

		return nil
	}

	_, err := m.mc.PatchPost(ctx, msgID, &model.PostPatch{
		Message: &text,
	})
	if err != nil {
		return err
	}

	if m.msgParentCache != nil {
		m.msgParentCache.Remove(msgID)
	}

	return nil
}

func (m *Mattermost) AddReaction(ctx context.Context, msgID, emoji string) error {
	if entryLevelEnabled(logger, logrus.DebugLevel) {
		logger.Debugf("adding reaction %#v, %#v", msgID, m.redactVal(emoji))
	}

	reaction := &model.Reaction{
		UserId:    m.myUserID(),
		PostId:    msgID,
		EmojiName: emoji,
		CreateAt:  0,
	}

	_, err := m.mc.SaveReaction(ctx, reaction)

	return err
}

func (m *Mattermost) RemoveReaction(ctx context.Context, msgID, emoji string) error {
	if entryLevelEnabled(logger, logrus.DebugLevel) {
		logger.Debugf("removing reaction %#v, %#v", msgID, m.redactVal(emoji))
	}

	reaction := &model.Reaction{
		UserId:    m.myUserID(),
		PostId:    msgID,
		EmojiName: emoji,
		CreateAt:  0,
	}

	return m.mc.DeleteReaction(ctx, reaction)
}

func (m *Mattermost) Topic(ctx context.Context, channelID string) string {
	return m.mc.GetChannelHeader(ctx, channelID)
}

func (m *Mattermost) SetTopic(ctx context.Context, channelID, text string) error {
	if entryLevelEnabled(logger, logrus.DebugLevel) {
		logger.Debugf("Updating channel header/topic %#v, %#v", channelID, m.redactVal(text))
	}

	patch := &model.ChannelPatch{
		Header: &text,
	}

	_, err := m.mc.PatchChannel(ctx, channelID, patch)

	return err
}

// HasCustomStatus returns true if the user currently has an active custom status in memory.
func (m *Mattermost) HasCustomStatus(userID string) bool {
	return m.mc.HasUserCustomStatus(userID)
}

func (m *Mattermost) formatCustomStatus(userID, userTZ string, now time.Time) string {
	cs, expiresAt, ok := m.mc.GetUserRawCustomStatus(userID)
	if !ok {
		return ""
	}

	var base string

	switch {
	case cs.Emoji != "" && cs.Text != "":
		base = ":" + cs.Emoji + ": " + cs.Text
	case cs.Emoji != "":
		base = ":" + cs.Emoji + ":"
	default:
		base = cs.Text
	}

	var userLoc *time.Location
	if !expiresAt.IsZero() && userTZ != "" {
		userLoc, _ = utils.LoadLocation(userTZ)
	}

	return utils.FormatCustomStatus(base, expiresAt, m.mc.GetSelfTimezone(), userLoc, now)
}

func (m *Mattermost) IsOnline(status string) bool {
	// A user is classified as online if their presence is "online" (with or without
	// display details like activity or local time).
	// Custom statuses (indicated by "): " or ": ") are excluded so that handlers
	// preserve intentional custom-status notifications (RPL_AWAY).
	if status == model.StatusOnline {
		return true
	}

	return strings.HasPrefix(status, model.StatusOnline+" (") && !strings.Contains(status, "): ")
}

//nolint:funlen,gocyclo
func (m *Mattermost) StatusUser(ctx context.Context, userID string) (string, error) {
	if !model.IsValidId(userID) {
		return "", nil
	}

	userName := m.mc.GetCachedUserName(userID)

	status := m.mc.GetStatusFresh(ctx, userID)
	if status == "" {
		return status, nil
	}

	now := time.Now()
	userTZ := m.mc.GetUserTimezone(userID)
	localTime := utils.FormatLocalTime(userTZ, now)
	custom := m.formatCustomStatus(userID, userTZ, now)
	hasCustom := custom != ""

	// The two reads aren't atomic: if the verification changed in between, a concurrent
	// refresh replaced the activity, so treat the pair as unverified.
	verified := m.mc.StatusVerifiedAt(userID)
	lastActivity := m.mc.GetUserLastActivity(userID)

	// If the refresh above failed, the cached value may be arbitrarily old, so omit
	// it rather than show a misleading "Last online".
	if status != model.StatusOnline && lastActivity > 0 {
		if verified == 0 || verified != m.mc.StatusVerifiedAt(userID) || now.Unix()-verified > 5*60 {
			logger.Debugf("StatusUser: User: %s (%s) omitting unverified lastOnline (%d, verified %d)", userName, userID, lastActivity, verified)

			lastActivity = 0
		}
	}

	var lastOnline string

	if lastActivity > 0 {
		diff := max(0, now.Unix()-lastActivity)
		if status == model.StatusOnline {
			lastOnline = utils.FormatLastOnline(lastActivity, true)
		} else if diff >= 20*60 {
			lastOnline = utils.FormatLastOnline(lastActivity)
		}
	}

	logger.Debugf("StatusUser: User: %s (%s) lastOnline: %s (%d)", userName, userID, utils.FormatLastOnline(lastActivity), lastActivity)

	var details string

	switch {
	case lastOnline != "" && localTime != "":
		details = fmt.Sprintf("%s, local time: %s", lastOnline, localTime)
	case lastOnline != "":
		details = lastOnline
	case localTime != "":
		details = fmt.Sprintf("local time: %s", localTime)
	default:
		if hasCustom {
			return fmt.Sprintf("%s: %s", status, custom), nil
		}

		return status, nil
	}

	if hasCustom {
		return fmt.Sprintf("%s (%s): %s", status, details, custom), nil
	}

	return fmt.Sprintf("%s (%s)", status, details), nil
}

func (m *Mattermost) StatusUsers(ctx context.Context) (map[string]string, error) {
	return m.mc.GetStatuses(ctx), nil
}

func (m *Mattermost) Protocol() string {
	return "mattermost"
}

func (m *Mattermost) Kick(ctx context.Context, channelID, username string) error {
	return m.mc.RemoveUserFromChannel(ctx, channelID, username)
}

func (m *Mattermost) SetStatus(ctx context.Context, status string) error {
	return m.mc.UpdateStatus(ctx, m.myUserID(), status)
}

// RefreshActivity implements bridge.ActivityRefresher.
func (m *Mattermost) RefreshActivity(ctx context.Context) error {
	mc := m.mc
	if mc == nil {
		return errors.New("client not initialized")
	}

	return mc.RefreshActivity(ctx)
}

func (m *Mattermost) Nick(ctx context.Context, name string) error {
	return m.mc.UpdateUserNick(ctx, name)
}

func (m *Mattermost) formatIRCChannelName(ctx context.Context, channelName, teamID string) string {
	if channelName == "" {
		return ""
	}

	rc := m.cfg.Current()
	mainTeamID := m.mainTeamID()

	if teamID == "G" || (teamID == mainTeamID && !rc.Mattermost.PrefixMainTeam) {
		return "#" + channelName
	}

	if m.mc == nil {
		return ""
	}

	teamName := m.mc.GetTeamName(ctx, teamID)
	if teamName != "" {
		return "#" + teamName + "/" + channelName
	}

	return ""
}

func (m *Mattermost) GetChannelName(ctx context.Context, channelID string) string {
	if channelID == "" || strings.HasPrefix(channelID, "&") || strings.HasPrefix(channelID, "#") || m.isOwnUserName(channelID) {
		return channelID
	}

	channelName, teamID, found := m.mc.GetChannelNameAndTeam(ctx, channelID)
	if !found {
		logger.Warnf("Could not resolve missing channel name for %s", channelID)
		return channelID
	}

	if channelName == "" {
		return channelID
	}

	// return DM channels immediately
	if m.mc.IsDMChannelName(channelName) {
		return channelName
	}

	return m.formatIRCChannelName(ctx, channelName, teamID)
}

func (m *Mattermost) GetChannelUsers(ctx context.Context, channelID string) ([]*bridge.UserInfo, error) {
	mmUsers, err := m.mc.GetChannelUsers(ctx, channelID)
	if err != nil {
		return nil, err
	}

	users := make([]*bridge.UserInfo, 0, len(mmUsers))
	for _, mmuser := range mmUsers {
		users = append(users, m.createUser(mmuser))
	}

	return users, nil
}

func (m *Mattermost) GetChannelUserIDs(ctx context.Context, channelID string) ([]string, error) {
	return m.mc.GetChannelUserIDs(ctx, channelID)
}

func (m *Mattermost) GetDMChannelID(ctx context.Context, userID string) string {
	if userID == "" {
		return ""
	}

	if channelID, ok := m.dmChannelCache.Get(userID); ok {
		return channelID
	}

	dmName := m.mc.GetDMChannelName(m.myUserID(), userID)

	channelID := m.mc.GetChannelID(ctx, dmName, "")
	if channelID != "" {
		m.dmChannelCache.Add(userID, channelID)
	}

	return channelID
}

func (m *Mattermost) GetDMChannelName(userID1 string, userID2 string) string {
	return m.mc.GetDMChannelName(userID1, userID2)
}

func (m *Mattermost) GetDMUser(ctx context.Context, channelName string) *bridge.UserInfo {
	if !m.mc.IsDMChannelName(channelName) {
		return nil
	}

	otherUserID, ok := m.mc.GetDMOtherUserID(channelName, m.myUserID())
	if !ok {
		logger.Errorf("not a DM message, incorrect channelName: %s", channelName)
		return nil
	}

	user := m.GetUser(ctx, otherUserID)
	if user == nil || user.User == "" {
		return nil
	}

	return user
}

func (m *Mattermost) GetDMUserIDs(channelName string) (string, string, bool) {
	return m.mc.GetDMUserIDs(channelName)
}

func (m *Mattermost) GetDMOtherUserID(channelName, myUserID string) (string, bool) {
	return m.mc.GetDMOtherUserID(channelName, myUserID)
}

func (m *Mattermost) GetUsers() []*bridge.UserInfo {
	mmusers := m.mc.GetUsers()
	users := make([]*bridge.UserInfo, 0, len(mmusers))

	for _, mmuser := range mmusers {
		users = append(users, m.createUser(mmuser))
	}

	return users
}

func (m *Mattermost) GetUserIDs() []string {
	return m.mc.GetUserIDs()
}

func (m *Mattermost) GetChannels() []*bridge.ChannelInfo {
	mmchannels := m.mc.GetChannels()
	channels := make([]*bridge.ChannelInfo, 0, len(mmchannels))

	chanMap := make(map[string]bool, len(mmchannels))

	for _, mmchannel := range mmchannels {
		// don't add the same channel twice
		// the same direct messages channels get listed for each team
		if chanMap[mmchannel.Id] {
			continue
		}

		channels = append(channels, &bridge.ChannelInfo{
			Name:        mmchannel.Name,
			ID:          mmchannel.Id,
			TeamID:      mmchannel.TeamId,
			DM:          mmchannel.IsGroupOrDirect(),
			Private:     !mmchannel.IsOpen(),
			DisplayName: mmchannel.DisplayName,
			LastPostAt:  mmchannel.LastPostAt,
			DeleteAt:    mmchannel.DeleteAt,
		})

		chanMap[mmchannel.Id] = true
	}

	return channels
}

func (m *Mattermost) CreateChannel(ctx context.Context, channelName string, channelType string) (*bridge.ChannelInfo, error) {
	teamID := m.GetMe().TeamID

	// Map user input to Mattermost channel types, defaulting to Open/Public
	cType := model.ChannelTypeOpen

	switch strings.ToLower(channelType) {
	case "private", "p", string(model.ChannelTypePrivate):
		cType = model.ChannelTypePrivate
	}

	mmchan, err := m.mc.CreateChannel(ctx, teamID, channelName, cType)
	if err != nil {
		return nil, err
	}

	return &bridge.ChannelInfo{
		Name:        mmchan.Name,
		ID:          mmchan.Id,
		TeamID:      mmchan.TeamId,
		DM:          mmchan.Type == model.ChannelTypeDirect || mmchan.Type == model.ChannelTypeGroup,
		Private:     mmchan.Type == model.ChannelTypePrivate,
		DisplayName: mmchan.DisplayName,
		LastPostAt:  mmchan.LastPostAt,
		DeleteAt:    mmchan.DeleteAt,
	}, nil
}

func (m *Mattermost) GetChannel(ctx context.Context, channelID string) (*bridge.ChannelInfo, error) {
	if channelID == "" || strings.HasPrefix(channelID, "&") || m.isOwnUserName(channelID) {
		return nil, errors.New("invalid channel id")
	}

	if strings.HasPrefix(channelID, "#") {
		chID := m.GetChannelID(ctx, channelID, m.mainTeamID())
		if chID == "" {
			return nil, errors.New("channel not found")
		}

		channelID = chID
	}

	mmchannel := m.mc.GetChannel(ctx, channelID)
	if mmchannel == nil {
		return nil, errors.New("channel not found")
	}

	return &bridge.ChannelInfo{
		Name:        mmchannel.Name,
		ID:          mmchannel.Id,
		TeamID:      mmchannel.TeamId,
		DM:          mmchannel.IsGroupOrDirect(),
		Private:     !mmchannel.IsOpen(),
		DisplayName: mmchannel.DisplayName,
		LastPostAt:  mmchannel.LastPostAt,
		DeleteAt:    mmchannel.DeleteAt,
	}, nil
}

func (m *Mattermost) GetChannelCount() int {
	return m.mc.GetChannelCount()
}

// UserDetails implements bridge.UserDetailer for on-demand WHOIS details.
func (m *Mattermost) UserDetails(ctx context.Context, userID string) bridge.UserDetails {
	if !model.IsValidId(userID) || m.mc == nil {
		return bridge.UserDetails{}
	}

	mmuser := m.mc.GetUser(ctx, userID)
	if mmuser == nil {
		return bridge.UserDetails{}
	}

	rc := m.cfg.Current()

	nick := mmuser.Username
	if rc.Mattermost.PreferNickname && isValidNick(mmuser.Nickname) {
		nick = mmuser.Nickname
	}

	var details bridge.UserDetails
	if m.mc.Client != nil && m.mc.Client.URL != "" && mmuser.Id != "" {
		details.Photo = m.mc.Client.URL + "/api/v4/users/" + mmuser.Id + "/image"
	}

	if !isMattermostBot(mmuser) {
		details.Email = mmuser.Email
		details.Position = mmuser.Position
		details.Directory = utils.ExpandDirectoryURL(
			rc.Mattermost.Bridge.DirectoryURL,
			nick,
			mmuser.Username,
			mmuser.Email,
			mmuser.FirstName,
			mmuser.LastName,
		)
	}

	return details
}

func isMattermostBot(mmuser *model.User) bool {
	return mmuser.IsBot || mmuser.AuthService == "bot" || strings.Contains(mmuser.Roles, "bot")
}

func (m *Mattermost) GetUser(ctx context.Context, userID string) *bridge.UserInfo {
	if !model.IsValidId(userID) {
		return &bridge.UserInfo{}
	}

	return m.createUser(m.mc.GetUser(ctx, userID))
}

func (m *Mattermost) GetUserChannels(ctx context.Context, userID string) ([]string, error) {
	if !model.IsValidId(userID) {
		return nil, nil
	}

	channels, err := m.mc.GetUserChannels(ctx, userID)
	if err != nil {
		return nil, err
	}

	result := make([]string, 0, len(channels))

	for _, ch := range channels {
		if ch.Type != model.ChannelTypeOpen {
			continue
		}

		result = append(result, ch.Name)
	}

	return result, nil
}

func (m *Mattermost) GetUserCount() int {
	return m.mc.GetUserCount()
}

// GetAPIStats returns cumulative outbound REST API call statistics for Mattermost.
func (m *Mattermost) GetAPIStats() bridge.APIStats {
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

func (m *Mattermost) myUserID() string {
	if m.mc == nil {
		return ""
	}

	m.mc.RLock()
	defer m.mc.RUnlock()

	if m.mc.User == nil {
		return ""
	}

	return m.mc.User.Id
}

func (m *Mattermost) isOwnUserName(name string) bool {
	if m.mc == nil {
		return false
	}

	m.mc.RLock()
	defer m.mc.RUnlock()

	if m.mc.User == nil {
		return false
	}

	return name == m.mc.User.Nickname || name == m.mc.User.Username
}

func (m *Mattermost) mainTeamID() string {
	if m == nil || m.mc == nil {
		return ""
	}

	m.mc.RLock()
	defer m.mc.RUnlock()

	if m.mc.Team == nil {
		return ""
	}

	return m.mc.Team.ID
}

func (m *Mattermost) selfAndTeam() (*model.User, *matterclient.Team) {
	if m.mc == nil {
		return nil, nil
	}

	m.mc.RLock()
	defer m.mc.RUnlock()

	return m.mc.User, m.mc.Team
}

func (m *Mattermost) GetMe() *bridge.UserInfo {
	self, _ := m.selfAndTeam()

	return m.createUser(self)
}

func (m *Mattermost) GetUserByUsername(ctx context.Context, username string) *bridge.UserInfo {
	return m.createUser(m.mc.GetUserByUsername(ctx, username))
}

func (m *Mattermost) IsDMChannelName(channelName string) bool {
	return m.mc.IsDMChannelName(channelName)
}

//nolint:funlen,gocyclo
func (m *Mattermost) createUser(mmuser *model.User) *bridge.UserInfo {
	if mmuser == nil {
		return &bridge.UserInfo{}
	}

	rc := m.cfg.Current()

	nick := mmuser.Username
	if rc.Mattermost.PreferNickname && isValidNick(mmuser.Nickname) {
		nick = mmuser.Nickname
	}

	me := false
	teamID := ""

	self, team := m.selfAndTeam()
	if self != nil {
		me = mmuser.Id == self.Id
		if me && team != nil {
			teamID = team.ID
		}
	}

	var realName string

	switch {
	case mmuser.FirstName != "" && mmuser.LastName != "":
		realName = mmuser.FirstName + " " + mmuser.LastName
	case mmuser.FirstName != "":
		realName = mmuser.FirstName
	case mmuser.Nickname != "":
		realName = mmuser.Nickname
	case mmuser.LastName != "":
		realName = mmuser.LastName
	default:
		realName = mmuser.Username
	}

	// We only care about mentions for ourselves
	var mentionKeys []string

	if me && self != nil && self.NotifyProps != nil {
		if keys := self.NotifyProps["mention_keys"]; keys != "" {
			mentionKeys = strings.Split(keys, ",")
		}
	}

	roles := mmuser.Roles
	if isMattermostBot(mmuser) {
		roles += " bot"
	}

	info := &bridge.UserInfo{
		Nick:        nick,
		User:        mmuser.Id,
		Real:        realName,
		Host:        m.credentials.Server,
		Roles:       roles,
		Ghost:       true,
		Me:          me,
		TeamID:      teamID,
		Username:    mmuser.Username,
		FirstName:   mmuser.FirstName,
		LastName:    mmuser.LastName,
		MentionKeys: mentionKeys,
	}

	return info
}

func (m *Mattermost) createBotUser(username string) *bridge.UserInfo {
	const botRole = "bot"

	return &bridge.UserInfo{
		Nick:  username,
		User:  username,
		Real:  botRole,
		Host:  m.credentials.Server,
		Roles: botRole,
		Ghost: true,
		Me:    false,
	}
}

//nolint:cyclop
func isValidNick(s string) bool {
	/* IRC RFC ([0] - see below) mentions a limit of 9 chars for
	 * IRC nicks, but modern clients allow more than that. Let's
	 * use a "sane" big value, the triple of the spec.
	 */
	if len(s) < 1 || len(s) > 27 {
		return false
	}

	/* According to IRC RFC [0], the allowed chars to have as nick
	 * are: ( letter / special-'-' ).*( letter / digit / special ),
	 * where:
	 * letter = [a-z / A-Z]; digit = [0-9];
	 * special = [';', '[', '\', ']', '^', '_', '`', '{', '|', '}', '-']
	 *
	 * ASCII codes (decimal) for the allowed chars:
	 * letter = [65-90,97-122]; digit = [48-57]
	 * special = [59, 91-96, 123-125, 45]
	 * [0] RFC 2812 (tools.ietf.org/html/rfc2812)
	 */

	if s[0] != 59 && (s[0] < 65 || s[0] > 125) {
		return false
	}

	for i := 1; i < len(s); i++ {
		if s[i] != 45 && s[i] != 59 && (s[i] < 65 || s[i] > 125) {
			if s[i] < 48 || s[i] > 57 {
				return false
			}
		}
	}

	return true
}

const (
	blockquoteCharNonUnicode = "|"
	blockquoteCharUnicode    = "▕"
)

func mattermostBlockquoteChar(fc config.FormatterConfig, useUnicode bool) string {
	switch {
	case fc.DisableMarkdownBlockQuote || fc.DisableMarkdown:
		return blockQuoteCharDefault
	case fc.MarkdownBlockQuoteChar != "":
		return fc.MarkdownBlockQuoteChar
	case useUnicode:
		return blockquoteCharUnicode
	default:
		return blockquoteCharNonUnicode
	}
}

func effectiveCreateAt(ts int64) int64 {
	if ts > 0 {
		return ts
	}

	return time.Now().UnixMilli()
}

func (m *Mattermost) evictLastSentPost(postID, rootID string) {
	if m.msgLastSentCache == nil || postID == "" {
		return
	}

	m.msgLastSentCache.Remove(postID)

	if rootID != "" {
		if entry, ok := m.msgLastSentCache.Peek(rootID); ok && entry.postID == postID {
			m.msgLastSentCache.Remove(rootID)
		}

		return
	}

	for _, k := range m.msgLastSentCache.Keys() {
		if entry, ok := m.msgLastSentCache.Peek(k); ok && entry.postID == postID {
			m.msgLastSentCache.Remove(k)
		}
	}
}

func (m *Mattermost) hasLastSentPost(postID, rootID string) bool {
	if m.msgLastSentCache == nil || postID == "" {
		return false
	}

	key := postID
	if rootID != "" {
		key = rootID
	}

	entry, ok := m.msgLastSentCache.Peek(key)

	return ok && entry.postID == postID
}

func (m *Mattermost) recordLastSentPost(ctx context.Context, data *model.Post, rc *config.RuntimeConfig, postLogExcluded bool, logger *logrus.Entry) {
	if m.msgLastSentCache == nil || data == nil || data.Id == "" {
		return
	}

	customEmoji := rc.Mattermost.Formatter.CustomEmoji
	disableEmoji := rc.Mattermost.Formatter.DisableEmoji
	disableMarkdown := rc.Mattermost.Formatter.DisableMarkdown
	useUnicode := rc.Mattermost.Formatter.Unicode
	blockquoteChar := mattermostBlockquoteChar(rc.Mattermost.Formatter, useUnicode)
	inlineCode := rc.Mattermost.Formatter.MarkdownInlineCode
	shortenMsgLen := rc.Mattermost.ShortenRepliesTo

	channel := m.GetChannelName(ctx, data.ChannelId)

	if m.mc.IsDMChannelName(channel) {
		if receiver := m.GetDMUser(ctx, channel); receiver != nil && receiver.Username != "" {
			channel = receiver.Username
		}
	}

	msgID := data.Id

	var sbSuffix strings.Builder
	sbSuffix.Grow(shortenMsgLen + 32)

	if data.RootId != "" {
		msgID = data.RootId
		if !rc.Mattermost.HideReplies {
			cachedRoot, err := m.getCachedPostInfo(ctx, data.RootId, shortenMsgLen, "@", useUnicode, postLogExcluded, logger)
			if err == nil {
				sbSuffix.WriteString(cachedRoot.ReplyMsg)
			}
		}
	}

	opts := utils.SummaryOpts{
		DisableEmoji:    disableEmoji,
		CustomEmoji:     customEmoji,
		DisableMarkdown: disableMarkdown,
		BlockquoteChar:  blockquoteChar,
		InlineCodeChar:  inlineCode,
		LinkText:        rc.Mattermost.Formatter.MarkdownLinkText,
		LinkURL:         rc.Mattermost.Formatter.MarkdownLinkURL,
		MaxLength:       90,
		UncountedPrefix: "@",
		Unicode:         useUnicode,
	}

	lastSentMsg := utils.FormatAndShortenSummary(data.Message, opts)
	cachedMsg := channel + ": " + lastSentMsg + sbSuffix.String()
	m.msgLastSentCache.Add(msgID, lastSentEntry{postID: data.Id, summary: cachedMsg})
}

func (m *Mattermost) wsActionPostSkip(ctx context.Context, data *model.Post, rmsg *model.WebSocketEvent, userLogExcluded, postLogExcluded bool, logger *logrus.Entry) bool {
	myID := m.myUserID()
	if myID == "" || data.UserId != myID {
		return false
	}

	extraProps := data.GetProps()
	if tag, ok := extraProps["matterircd_"+myID]; !ok || tag != m.instanceTag {
		return false
	}

	if data.Type == model.PostTypeLeaveChannel || data.Type == model.PostTypeJoinChannel {
		m.traceRedactedUnlessExcludedf(userLogExcluded, logger, "our own join/leave message. not relaying %#v", data.Message)
		return true
	}

	rc := m.cfg.Current()
	evType := rmsg.EventType()

	// Show own edited / deleted
	if !rc.Mattermost.DisableShowOwnModified && (evType == model.WebsocketEventPostEdited || evType == model.WebsocketEventPostDeleted) {
		return false
	}

	switch evType {
	case model.WebsocketEventPostDeleted:
		if m.msgParentCache != nil {
			m.msgParentCache.Remove(data.Id)
		}

		m.evictLastSentPost(data.Id, data.RootId)
		traceUnlessExcludedf(postLogExcluded, logger, "deleted message is from this matterircd instance, not relaying %#v", data.Id)

		return true
	case model.WebsocketEventPostEdited:
		if m.msgParentCache != nil {
			m.msgParentCache.Remove(data.Id)
		}
	}

	m.recordLastSentPost(ctx, data, rc, postLogExcluded, logger)

	m.traceRedactedUnlessExcludedf(postLogExcluded, logger, "message is sent from this matterircd instance, not relaying %#v", data.Message)

	return true
}

func (m *Mattermost) getCachedPostInfo(ctx context.Context, postID string, newLen int, uncounted string, unicode bool, logExcluded bool, logger *logrus.Entry) (CachedPost, error) {
	rc := m.cfg.Current()

	// Search and use cached reply if it exists.
	// None found, so we'll need to create one and save it for future uses.
	if cp, ok := m.msgParentCache.Get(postID); ok {
		m.traceIDRedactedUnlessExcludedf(logExcluded, logger, "Found saved reply for parent post %s, using:%s", postID, cp.ReplyMsg)
		return cp, nil
	}

	post, err := m.mc.GetPost(ctx, postID)
	if err != nil {
		return CachedPost{}, err
	}

	msg := post.Message
	if msg == "" {
		// If we have message attachments and there is a fallback message, use it.
		if attachments := post.Attachments(); len(attachments) > 0 {
			if attachments[0].Fallback != "" {
				msg = attachments[0].Fallback
			} else if attachments[0].Text != "" {
				msg = attachments[0].Text
			}
		}
	}

	blockquoteChar := mattermostBlockquoteChar(rc.Mattermost.Formatter, unicode)

	opts := utils.SummaryOpts{
		DisableMarkdown: rc.Mattermost.Formatter.DisableMarkdown,
		DisableEmoji:    rc.Mattermost.Formatter.DisableEmoji,
		CustomEmoji:     rc.Mattermost.Formatter.CustomEmoji,
		BlockquoteChar:  blockquoteChar,
		InlineCodeChar:  rc.Mattermost.Formatter.MarkdownInlineCode,
		LinkText:        rc.Mattermost.Formatter.MarkdownLinkText,
		LinkURL:         rc.Mattermost.Formatter.MarkdownLinkURL,
		MaxLength:       newLen,
		UncountedPrefix: uncounted,
		Unicode:         unicode,
	}

	parentUser := m.GetUser(ctx, post.UserId)
	if parentUser == nil || parentUser.Nick == "" {
		return CachedPost{}, fmt.Errorf("could not resolve author %s for post %s", post.UserId, postID)
	}

	parentMessage := utils.FormatAndShortenSummary(msg, opts)

	if rc.Mattermost.DisableDefaultMentions {
		parentMessage = utils.SanitizeDefaultMentions(parentMessage, unicode)
	}

	cp := CachedPost{
		RootID:     post.RootId,
		ParentUser: parentUser,
		// Fast native string concatenation
		ReplyMsg: " (re @" + parentUser.Nick + ": " + parentMessage + ")",
	}

	m.traceIDRedactedUnlessExcludedf(logExcluded, logger, "Created cached post info for %s: %s", postID, cp.ReplyMsg)
	m.msgParentCache.Add(postID, cp)

	return cp, nil
}

var (
	validIRCNickRegExp    = regexp.MustCompile("^[a-zA-Z0-9_]*$")
	channelMentionsRegExp = regexp.MustCompile(`@(channel|all|here)\W`)
)

func (m *Mattermost) handleWsActionLeaveTeam(ctx context.Context, rmsg *model.WebSocketEvent, logger *logrus.Entry) {
	wsData := rmsg.GetData()

	userID, ok := wsData["user_id"].(string)
	if !ok || userID == "" {
		if broadcast := rmsg.GetBroadcast(); broadcast != nil {
			userID = broadcast.UserId
		}
	}

	if entryLevelEnabled(logger, logrus.TraceLevel) && !m.isLogExcludedUserID(userID) {
		logger.Trace("in handleWsActionLeaveTeam")
	}

	teamID, ok := wsData["team_id"].(string)
	if !ok || teamID == "" {
		if broadcast := rmsg.GetBroadcast(); broadcast != nil {
			teamID = broadcast.TeamId
		}
	}

	if userID == "" || teamID == "" {
		return
	}

	user := m.GetUser(ctx, userID)
	if user == nil || user.Nick == "" {
		user = &bridge.UserInfo{
			Nick: userID,
			User: userID,
		}
	}

	channelIDs := m.mc.RemoveUserFromTeamChannelsCache(teamID, userID)
	if len(channelIDs) == 0 {
		return
	}

	ts := effectiveCreateAt(0)

	for _, chID := range channelIDs {
		event := &bridge.Event{
			Type: "channel_remove", //nolint:goconst
			Data: &bridge.ChannelRemoveEvent{
				Removed: []*bridge.UserInfo{
					user,
				},
				ChannelID: chID,
				Text:      "Left team",
				CreateAt:  ts,
			},
		}

		m.sendEvent(event)
	}
}

func (m *Mattermost) commitEvents(ctx context.Context, turn *channelTurn, events ...*bridge.Event) {
	if turn != nil {
		turn.commit(ctx, events...)
		return
	}

	if ctx != nil && ctx.Err() != nil {
		return
	}

	for _, ev := range events {
		if ev != nil {
			m.sendEvent(ev)
		}
	}
}

func decodeWsPost(rmsg *model.WebSocketEvent, predecoded *model.Post, redact bool, logger *logrus.Entry) (*model.Post, bool) {
	if predecoded != nil {
		return predecoded, true
	}

	wsData := rmsg.GetData()
	switch post := wsData["post"].(type) {
	case *model.Post:
		if post == nil {
			return nil, false
		}

		return post, true
	case string:
		var data model.Post

		err := json.Unmarshal([]byte(post), &data)
		if err != nil {
			logger.Errorf("failed to unmarshal postData: %v", config.RedactLogError(redact, err))
			return nil, false
		}

		return &data, true
	default:
		return nil, false
	}
}

//nolint:funlen,gocognit,gocyclo,cyclop
func (m *Mattermost) handleWsActionPost(ctx context.Context, rmsg *model.WebSocketEvent, predecoded *model.Post, turn *channelTurn, logger *logrus.Entry) {
	defer turn.cancel()

	wsData := rmsg.GetData()

	data, ok := decodeWsPost(rmsg, predecoded, m.redactLogs(), logger)
	if !ok {
		return
	}

	rc := m.cfg.Current()
	brCfg := &rc.Mattermost.Bridge
	debugEnabled := entryLevelEnabled(logger, logrus.DebugLevel)
	extraProps := data.GetProps()
	overrideUsername, _ := extraProps["override_username"].(string)

	var userLogExcluded, channelLogExcluded, postLogExcluded bool

	if debugEnabled {
		senderName, _ := wsData["sender_name"].(string)
		isSystemPost := strings.HasPrefix(data.Type, model.PostSystemMessagePrefix)
		userLogExcluded = brCfg.IsLogExcludedUser(overrideUsername, senderName, strings.TrimPrefix(senderName, "@")) ||
			m.isLogExcludedUserIDWithCfg(brCfg, data.UserId)
		channelLogExcluded = !isSystemPost && m.isLogExcludedWsChannel(ctx, brCfg, wsData, rmsg.GetBroadcast(), data.ChannelId)
		postLogExcluded = userLogExcluded || channelLogExcluded
	}

	if !postLogExcluded && entryLevelEnabled(logger, logrus.TraceLevel) {
		logger.Trace("in handleWsActionPost")
		logger.Tracef("receiving userid %s", data.UserId)
	}

	if m.wsActionPostSkip(ctx, data, rmsg, userLogExcluded, postLogExcluded, logger) {
		return
	}

	// create new "ghost" user (use our own UserInfo for our own messages)
	var ghost *bridge.UserInfo
	if myID := m.myUserID(); myID != "" && data.UserId == myID {
		ghost = m.GetMe()
	} else {
		ghost = m.GetUser(ctx, data.UserId)
	}

	if ghost == nil || ghost.Nick == "" {
		ghost = &bridge.UserInfo{
			Nick: data.UserId,
			User: data.UserId,
		}
	}

	if debugEnabled && !userLogExcluded && brCfg.HasLogExcludeUsers() {
		userLogExcluded = brCfg.IsLogExcludedUser(ghost.Nick, ghost.Username, ghost.User) ||
			m.isLogExcludedUserIDWithCfg(brCfg, data.UserId)
		postLogExcluded = postLogExcluded || userLogExcluded
	}

	// check if we have a override_username (from webhooks) and use it
	if overrideUsername != "" {
		if !postLogExcluded {
			logger.Debugf("found override username %s", overrideUsername)
		}
		// only allow valid irc nicks
		if validIRCNickRegExp.MatchString(overrideUsername) {
			ghost = m.createBotUser(overrideUsername)
		}
	}

	channelType := ""
	if t, ok := wsData["channel_type"].(string); ok {
		channelType = t
	}

	dmchannel := ""
	if t, ok := wsData["channel_name"].(string); ok {
		dmchannel = t
	}

	buildSystemDMEvent := func(text string, eventType string) *bridge.Event {
		d := &bridge.DirectMessageEvent{
			Text:      text,
			ChannelID: data.ChannelId,
			MessageID: data.Id,
			Event:     eventType,
			CreateAt:  effectiveCreateAt(data.CreateAt),
		}

		userUpdated, _ := extraProps["username"].(string)
		dmUser := m.GetDMUser(ctx, dmchannel)
		me := m.GetMe()

		var isSelf bool
		if userUpdated != "" {
			isSelf = me != nil && userUpdated == me.Username
		} else {
			isSelf = data.UserId != "" && data.UserId == m.myUserID()
		}

		if isSelf {
			d.Sender = ghost
			d.Receiver = dmUser
		} else {
			d.Sender = dmUser
			d.Receiver = ghost
		}

		if d.Sender == nil || d.Receiver == nil {
			m.logUnresolvedDM("dm", rmsg, logger)

			return nil
		}

		return &bridge.Event{
			Type: "direct_message", //nolint:goconst
			Data: d,
		}
	}

	switch data.Type {
	case model.PostTypeJoinChannel, model.PostTypeLeaveChannel, model.PostTypeAddToChannel, model.PostTypeRemoveFromChannel:
		myUser := m.GetMe().User

		addedUserID, _ := data.GetProps()["addedUserId"].(string)
		switch {
		case data.UserId != myUser && addedUserID != myUser:
			if !postLogExcluded {
				logger.Tracef("Skipping channel sync because user %s joined/left, not us.", data.UserId)
			}
		case data.Type == model.PostTypeLeaveChannel:
			logger.Tracef("Left channel %s, skipping full channel sync", data.ChannelId)
		default:
			_, err := m.GetChannel(ctx, data.ChannelId)
			if err != nil {
				logger.Errorf("Failed to fetch new channel %s: %v", data.ChannelId, m.redactErr(err))
			} else {
				logger.Debugf("Successfully synced single channel %s", data.ChannelId)
			}
		}

		if ev := m.buildJoinLeaveEvent(ctx, data, extraProps, userLogExcluded, logger); ev != nil {
			m.commitEvents(ctx, turn, ev)
		}

		return

	case model.PostTypeHeaderChange:
		topic, ok := extraProps["new_header"].(string)
		if !ok {
			return
		}

		var events []*bridge.Event

		if channelType == "D" {
			topicText := "\x01ACTION updated topic to: " + topic + "\x01"
			if topic == "" {
				topicText = "\x01ACTION cleared topic\x01"
			}

			if ev := buildSystemDMEvent(topicText, "dm_topic"); ev != nil {
				events = append(events, ev)
			}
		}

		events = append(events, &bridge.Event{
			Type: "channel_topic",
			Data: &bridge.ChannelTopicEvent{
				Text:      topic,
				ChannelID: data.ChannelId,
				UserID:    data.UserId,
			},
		})

		m.commitEvents(ctx, turn, events...)

		return

	default:
		if !strings.HasPrefix(data.Type, model.PostSystemMessagePrefix) {
			break
		}

		ghost = &bridge.UserInfo{Nick: systemUser}
		msgID := ""
		parentID := ""

		if channelType == "D" {
			if ev := buildSystemDMEvent(data.Message, string(rmsg.EventType())); ev != nil {
				m.commitEvents(ctx, turn, ev)
			}

			return
		}

		event := &bridge.Event{
			Type: "channel_message", //nolint:goconst
			Data: &bridge.ChannelMessageEvent{
				Text:        data.Message,
				ChannelID:   data.ChannelId,
				Sender:      ghost,
				ChannelType: channelType,
				MessageID:   msgID,
				ParentID:    parentID,
				Event:       string(rmsg.EventType()),
				CreateAt:    effectiveCreateAt(data.CreateAt),
			},
		}

		m.commitEvents(ctx, turn, event)

		return
	}

	eventType := rmsg.EventType()
	// Check for edits/deletes (and DM ephemeral messages) to manage channelType and caches.
	if eventType == model.WebsocketEventPostEdited || eventType == model.WebsocketEventPostDeleted ||
		(eventType == model.WebsocketEventEphemeralMessage && channelType == "") {
		// check if we have a direct message (channels have __)
		name := m.GetChannelName(ctx, data.ChannelId)
		if m.mc.IsDMChannelName(name) {
			channelType = "D"
			postLogExcluded = userLogExcluded
		} else if debugEnabled && !postLogExcluded {
			channelLogExcluded = m.isLogExcludedChannelWithCfg(ctx, brCfg, data.ChannelId)
			postLogExcluded = userLogExcluded || channelLogExcluded
		}

		dmchannel = name
	}

	if eventType == model.WebsocketEventPostEdited || eventType == model.WebsocketEventPostDeleted {
		// We need to remove it from the cache so that replies use the latest msg.
		if m.msgParentCache != nil {
			m.msgParentCache.Remove(data.Id)
		}

		if eventType == model.WebsocketEventPostDeleted {
			m.evictLastSentPost(data.Id, data.RootId)
		} else if data.UserId == m.myUserID() && m.hasLastSentPost(data.Id, data.RootId) {
			m.recordLastSentPost(ctx, data, rc, postLogExcluded, logger)
		}
	}

	formattedMsg := m.formatMessageLogged(ctx, data, string(eventType), postLogExcluded, logger)

	var fileEvent *bridge.Event
	if len(data.FileIds) > 0 {
		fileEvent = m.buildFileEvent(ctx, channelType, ghost, data, rmsg, postLogExcluded, logger)
	}

	if formattedMsg == "" && fileEvent == nil {
		return
	}

	createAt := effectiveCreateAt(data.CreateAt)

	var msgEvent *bridge.Event

	switch channelType {
	case "D":
		d := &bridge.DirectMessageEvent{
			Text:      formattedMsg,
			ChannelID: data.ChannelId,
			MessageID: data.Id,
			Event:     string(eventType),
			ParentID:  data.RootId,
			CreateAt:  createAt,
		}

		dmUser := m.GetDMUser(ctx, dmchannel)

		if ghost.Me {
			d.Sender = ghost
			d.Receiver = dmUser
		} else {
			d.Sender = dmUser
			d.Receiver = ghost
		}

		if d.Sender == nil || d.Receiver == nil {
			m.logUnresolvedDM("dm", rmsg, logger)

			return
		}

		msgEvent = &bridge.Event{
			Type: "direct_message",
			Data: d,
		}

	default:
		messageType := ""
		if !rc.Mattermost.DisableDefaultMentions && channelMentionsRegExp.MatchString(formattedMsg) {
			messageType = "notice"
		}

		msgEvent = &bridge.Event{
			Type: "channel_message",
			Data: &bridge.ChannelMessageEvent{
				Text:        formattedMsg,
				ChannelID:   data.ChannelId,
				Sender:      ghost,
				MessageType: messageType,
				ChannelType: channelType,
				MessageID:   data.Id,
				Event:       string(eventType),
				ParentID:    data.RootId,
				CreateAt:    createAt,
			},
		}
	}

	m.commitEvents(ctx, turn, msgEvent, fileEvent)

	if debugEnabled && !postLogExcluded {
		if formattedMsg != "" {
			logger.Debugf("user %s sent %#v", ghost.Nick, m.redactVal(formattedMsg))
		}

		if entryLevelEnabled(logger, logrus.TraceLevel) {
			logger.Tracef("post id=%s channel=%s user=%s type=%s root=%s create_at=%d update_at=%d",
				data.Id, data.ChannelId, data.UserId, data.Type, data.RootId, data.CreateAt, data.UpdateAt)
		}
	}
}

func (m *Mattermost) buildFileEvent(ctx context.Context, channelType string, ghost *bridge.UserInfo, data *model.Post, rmsg *model.WebSocketEvent, logExcluded bool, logger *logrus.Entry) *bridge.Event {
	fileEvent := &bridge.FileEvent{
		Sender:      ghost,
		Receiver:    ghost,
		ChannelType: channelType,
		ChannelID:   data.ChannelId,
		MessageID:   data.Id,
		ParentID:    data.RootId,
		CreateAt:    effectiveCreateAt(data.CreateAt),
	}

	if len(data.FileIds) > 0 {
		fileEvent.Files = m.GetFilesInfoFromPost(ctx, data)
	}

	if len(fileEvent.Files) == 0 {
		if !logExcluded {
			logger.Debugf("handleFileEvent: user %s sent 0 files %#v", ghost.Nick, data.FileIds)
		}

		return nil
	}

	if channelType == "D" {
		channelName, _ := rmsg.GetData()["channel_name"].(string)
		if channelName == "" {
			channelName = m.GetChannelName(ctx, data.ChannelId)
		}

		dmUser := m.GetDMUser(ctx, channelName)

		if ghost.Me {
			fileEvent.Sender = ghost
			fileEvent.Receiver = dmUser
		} else {
			fileEvent.Sender = dmUser
			fileEvent.Receiver = ghost
		}

		if fileEvent.Sender == nil || fileEvent.Receiver == nil {
			m.logUnresolvedDM("filedm", rmsg, logger)

			return nil
		}
	}

	if !logExcluded {
		unit := "files"
		if len(fileEvent.Files) == 1 {
			unit = "file"
		}

		logger.Debugf("handleFileEvent: user %s sent %d %s %#v", ghost.Nick, len(fileEvent.Files), unit, data.FileIds)
	}

	return &bridge.Event{Type: "file_event", Data: fileEvent}
}

func (m *Mattermost) traceJoinLeaveExtraProps(extraProps map[string]any, userLogExcluded bool, logger *logrus.Entry) {
	if !entryLevelEnabled(logger, logrus.TraceLevel) {
		return
	}

	excluded := userLogExcluded
	if !excluded && m != nil && m.cfg != nil {
		brCfg := &m.cfg.Current().Mattermost.Bridge
		added, _ := extraProps["addedUsername"].(string)
		removed, _ := extraProps["removedUsername"].(string)
		actor, _ := extraProps["username"].(string)
		addedID, _ := extraProps["addedUserId"].(string)
		removedID, _ := extraProps["removedUserId"].(string)
		excluded = brCfg.IsLogExcludedUser(added, removed, actor) ||
			m.isLogExcludedUserIDWithCfg(brCfg, addedID) ||
			m.isLogExcludedUserIDWithCfg(brCfg, removedID)
	}

	if m.redactLogs() {
		traceUnlessExcludedf(excluded, logger, "buildJoinLeaveEvent: extraProps: [redacted, %d keys]", len(extraProps))

		return
	}

	traceUnlessExcludedf(excluded, logger, "buildJoinLeaveEvent: extraProps: %#v", extraProps)
}

func (m *Mattermost) buildJoinLeaveEvent(ctx context.Context, data *model.Post, extraProps map[string]any, userLogExcluded bool, logger *logrus.Entry) *bridge.Event {
	m.traceJoinLeaveExtraProps(extraProps, userLogExcluded, logger)

	createAt := effectiveCreateAt(data.CreateAt)

	switch data.Type {
	case model.PostTypeAddToChannel:
		if added, ok := extraProps["addedUsername"].(string); ok {
			if adder, ok := extraProps["username"].(string); ok {
				return &bridge.Event{
					Type: "channel_add", //nolint:goconst
					Data: &bridge.ChannelAddEvent{
						Added: []*bridge.UserInfo{
							m.GetUserByUsername(ctx, added),
						},
						Adder:     m.GetUserByUsername(ctx, adder),
						ChannelID: data.ChannelId,
						CreateAt:  createAt,
					},
				}
			}
		}
	case model.PostTypeRemoveFromChannel:
		if removed, ok := extraProps["removedUsername"].(string); ok {
			return &bridge.Event{
				Type: "channel_remove",
				Data: &bridge.ChannelRemoveEvent{
					Removed: []*bridge.UserInfo{
						m.GetUserByUsername(ctx, removed),
					},
					ChannelID: data.ChannelId,
					CreateAt:  createAt,
				},
			}
		}
	case model.PostTypeJoinChannel:
		return &bridge.Event{
			Type: "channel_add",
			Data: &bridge.ChannelAddEvent{
				Added: []*bridge.UserInfo{
					m.GetUser(ctx, data.UserId),
				},
				ChannelID: data.ChannelId,
				CreateAt:  createAt,
			},
		}
	case model.PostTypeLeaveChannel:
		return &bridge.Event{
			Type: "channel_remove",
			Data: &bridge.ChannelRemoveEvent{
				Removed: []*bridge.UserInfo{
					m.GetUser(ctx, data.UserId),
				},
				ChannelID: data.ChannelId,
				CreateAt:  createAt,
			},
		}
	}

	return nil
}

func (m *Mattermost) handleWsActionUserAdded(ctx context.Context, rmsg *model.WebSocketEvent, turn *channelTurn, logger *logrus.Entry) {
	defer turn.cancel()

	userID, ok := rmsg.GetData()["user_id"].(string)
	if !ok {
		return
	}

	if entryLevelEnabled(logger, logrus.TraceLevel) && !m.isLogExcludedUserID(userID) {
		logger.Trace("in handleWsActionUserAdded")
	}

	// the server doesn't always send a broadcast, and an event for no channel is useless
	channelID := broadcastOf(rmsg).ChannelId
	if channelID == "" {
		return
	}

	event := &bridge.Event{
		Type: "channel_add",
		Data: &bridge.ChannelAddEvent{
			Added: []*bridge.UserInfo{
				m.GetUser(ctx, userID),
			},
			Adder: &bridge.UserInfo{
				Nick: systemUser,
			},
			ChannelID: channelID,
			CreateAt:  effectiveCreateAt(0),
		},
	}

	m.commitEvents(ctx, turn, event)
}

func (m *Mattermost) handleWsActionUserRemoved(ctx context.Context, rmsg *model.WebSocketEvent, turn *channelTurn, logger *logrus.Entry) {
	defer turn.cancel()

	wsData := rmsg.GetData()

	userID, ok := wsData["user_id"].(string)
	if !ok {
		userID = broadcastOf(rmsg).UserId
	}

	removerID, ok := wsData["remover_id"].(string)
	if !ok {
		logger.Error("not ok removerID", removerID)
		return
	}

	channelID, ok := wsData["channel_id"].(string)
	if !ok {
		channelID = broadcastOf(rmsg).ChannelId
	}

	if channelID == "" {
		return
	}

	event := &bridge.Event{
		Type: "channel_remove",
		Data: &bridge.ChannelRemoveEvent{
			Remover: m.GetUser(ctx, removerID),
			Removed: []*bridge.UserInfo{
				m.GetUser(ctx, userID),
			},
			ChannelID: channelID,
			CreateAt:  effectiveCreateAt(0),
		},
	}

	m.commitEvents(ctx, turn, event)
}

func (m *Mattermost) decodeWsUpdatedUser(raw any, logger *logrus.Entry) *model.User {
	if u, ok := raw.(*model.User); ok {
		if u == nil || u.Id == "" {
			return nil
		}

		// matterclient.maintainUsersCache already updated the user cache for
		// decoded *model.User WebSocket payloads before delivering this event.
		return u
	}

	var decoded model.User

	var err error

	if s, ok := raw.(string); ok {
		if s == "" {
			return nil
		}

		err = json.Unmarshal([]byte(s), &decoded)
	} else {
		err = Decode(raw, &decoded)
	}

	if err != nil {
		logger.Error("decode", m.redactErr(err))
		return nil
	}

	if decoded.Id == "" {
		return nil
	}

	if m.mc != nil {
		m.mc.UpdateUser(&decoded)
	}

	return &decoded
}

func (m *Mattermost) handleWsActionUserUpdated(rmsg *model.WebSocketEvent, logger *logrus.Entry) {
	if m.loggedOut.Load() || m.authExpired.Load() {
		return
	}

	info := m.decodeWsUpdatedUser(rmsg.GetData()["user"], logger)
	if info == nil || !m.initialLoginDone.Load() {
		return
	}

	if entryLevelEnabled(logger, logrus.TraceLevel) && !m.isLogExcludedUser(info.Id, info.Username, info.Nickname) {
		logger.Trace("in handleWsActionUserUpdated")
	}

	event := &bridge.Event{
		Type: "user_updated",
		Data: &bridge.UserUpdateEvent{
			User: m.createUser(info),
		},
	}

	m.sendEvent(event)
}

func (m *Mattermost) handleWsActionChannelCreated(ctx context.Context, rmsg *model.WebSocketEvent, turn *channelTurn, logger *logrus.Entry) {
	defer turn.cancel()

	logger.Trace("in handleWsActionChannelCreated")

	channelID, ok := rmsg.GetData()["channel_id"].(string)
	if !ok || channelID == "" {
		if broadcast := rmsg.GetBroadcast(); broadcast != nil && broadcast.ChannelId != "" {
			channelID = broadcast.ChannelId
		}
	}

	if channelID == "" {
		if chPtr, ok := rmsg.GetData()["channel"].(*model.Channel); ok && chPtr != nil {
			channelID = chPtr.Id
		} else if chStr, ok := rmsg.GetData()["channel"].(string); ok && chStr != "" {
			var summary model.Channel

			err := json.Unmarshal([]byte(chStr), &summary)
			if err == nil {
				channelID = summary.Id
			}
		}
	}

	if channelID == "" {
		return
	}

	event := &bridge.Event{
		Type: "channel_create",
		Data: &bridge.ChannelCreateEvent{
			ChannelID: channelID,
		},
	}

	m.commitEvents(ctx, turn, event)
}

func (m *Mattermost) handleWsActionChannelDeleted(ctx context.Context, rmsg *model.WebSocketEvent, turn *channelTurn, logger *logrus.Entry) {
	defer turn.cancel()

	logger.Trace("in handleWsActionChannelDeleted")

	channelID, _ := rmsg.GetData()["channel_id"].(string)
	if channelID == "" {
		channelID = broadcastOf(rmsg).ChannelId
	}

	if channelID == "" {
		return
	}

	event := &bridge.Event{
		Type: "channel_delete",
		Data: &bridge.ChannelDeleteEvent{
			ChannelID: channelID,
		},
	}

	m.commitEvents(ctx, turn, event)
}

func (m *Mattermost) handleStatusChangeEvent(rmsg *model.WebSocketEvent) {
	data := rmsg.GetData()
	userID, _ := data["user_id"].(string)
	status, _ := data["status"].(string)

	if userID == "" {
		userID = broadcastOf(rmsg).UserId
	}

	if userID == "" || status == "" {
		return
	}

	event := &bridge.Event{
		Type: "status_change",
		Data: &bridge.StatusChangeEvent{
			UserID: userID,
			Status: status,
		},
	}

	m.sendEvent(event)
}

func decodeWsReaction(rmsg *model.WebSocketEvent, redact bool, logger *logrus.Entry) (model.Reaction, bool) {
	var reaction model.Reaction

	switch raw := rmsg.GetData()["reaction"].(type) {
	case *model.Reaction:
		if raw == nil {
			return reaction, false
		}

		return *raw, true
	case string:
		err := json.Unmarshal([]byte(raw), &reaction)
		if err != nil {
			logger.Errorf("failed to unmarshal reactionData: %v", config.RedactLogError(redact, err))

			return reaction, false
		}

		return reaction, true
	default:
		return reaction, false
	}
}

func (m *Mattermost) isLogExcludedReactionWithCfg(ctx context.Context, brCfg *config.BridgeConfig, userID, channelType, channelID string) bool {
	if m == nil || brCfg == nil {
		return false
	}

	return m.isLogExcludedUserIDWithCfg(brCfg, userID) || (channelType != "D" && m.isLogExcludedChannelWithCfg(ctx, brCfg, channelID))
}

func (m *Mattermost) traceSkippedOwnReaction(ctx context.Context, brCfg *config.BridgeConfig, rmsg *model.WebSocketEvent, reaction model.Reaction, logger *logrus.Entry) {
	if !entryLevelEnabled(logger, logrus.TraceLevel) {
		return
	}

	chID := cmp.Or(broadcastOf(rmsg).ChannelId, reaction.ChannelId)
	if !m.isLogExcludedReactionWithCfg(ctx, brCfg, reaction.UserId, "", chID) {
		logger.Tracef("Not showing own reaction: %s: %s", rmsg.EventType(), m.redactVal(reaction.EmojiName))
	}
}

//nolint:funlen
func (m *Mattermost) handleReactionEvent(ctx context.Context, rmsg *model.WebSocketEvent, turn *channelTurn, logger *logrus.Entry) {
	defer turn.cancel()

	reaction, ok := decodeWsReaction(rmsg, m.redactLogs(), logger)
	if !ok {
		return
	}

	rc := m.cfg.Current()
	brCfg := &rc.Mattermost.Bridge

	// Don't show our own reaction messages unless mattermost.showownreactions is enabled.
	if myID := m.myUserID(); myID != "" && reaction.UserId == myID && !rc.Mattermost.ShowOwnReactions {
		m.traceSkippedOwnReaction(ctx, brCfg, rmsg, reaction, logger)

		return
	}

	userID := m.GetUser(ctx, reaction.UserId)
	sender := userID
	receiver := m.GetMe()

	var event *bridge.Event

	channelType := ""

	channelID := cmp.Or(broadcastOf(rmsg).ChannelId, reaction.ChannelId)
	if channelID == "" {
		return
	}

	name := m.GetChannelName(ctx, channelID)
	if m.mc.IsDMChannelName(name) {
		channelType = "D"

		dmUser := m.GetDMUser(ctx, name)

		if dmUser == nil {
			logger.Errorf("reaction: unable to resolve DM peer for channel %q", name)
			return
		}

		if userID.Me {
			receiver = dmUser
		} else {
			receiver = sender
			sender = dmUser
		}
	}

	var (
		parentUser *bridge.UserInfo
		sbSuffix   strings.Builder
	)
	sbSuffix.Grow(rc.Mattermost.ShortenRepliesTo + 32)

	parentID := reaction.PostId
	reactionLogExcluded := entryLevelEnabled(logger, logrus.TraceLevel) && m.isLogExcludedReactionWithCfg(ctx, brCfg, reaction.UserId, channelType, channelID)
	// Fetch the post being reacted to (hits cache if already seen)
	cachedPost, err := m.getCachedPostInfo(ctx, reaction.PostId, rc.Mattermost.ShortenRepliesTo, "@", rc.Mattermost.Formatter.Unicode, reactionLogExcluded, logger)
	if err == nil {
		parentUser = cachedPost.ParentUser

		if cachedPost.RootID != "" {
			parentID = cachedPost.RootID
		}

		if !rc.Mattermost.HideReplies {
			sbSuffix.WriteString(cachedPost.ReplyMsg)
		}
	} else {
		m.logReactionPostLookupError(reaction, err, logger)
	}

	switch rmsg.EventType() {
	case model.WebsocketEventReactionAdded:
		event = &bridge.Event{
			Type: "reaction_add",
			Data: &bridge.ReactionAddEvent{
				ChannelID:   channelID,
				MessageID:   reaction.PostId,
				Receiver:    receiver,
				Sender:      sender,
				Reaction:    reaction.EmojiName,
				ChannelType: channelType,
				ParentUser:  parentUser,
				Message:     sbSuffix.String(),
				ParentID:    parentID,
			},
		}
	case model.WebsocketEventReactionRemoved:
		event = &bridge.Event{
			Type: "reaction_remove",
			Data: &bridge.ReactionRemoveEvent{
				ChannelID:   channelID,
				MessageID:   reaction.PostId,
				Receiver:    receiver,
				Sender:      sender,
				Reaction:    reaction.EmojiName,
				ChannelType: channelType,
				ParentUser:  parentUser,
				Message:     sbSuffix.String(),
				ParentID:    parentID,
			},
		}
	}

	m.commitEvents(ctx, turn, event)
}

func (m *Mattermost) GetTeamName(ctx context.Context, teamID string) string {
	return m.mc.GetTeamName(ctx, teamID)
}

func (m *Mattermost) GetLastViewedAt(ctx context.Context, channelID string) int64 {
	x := m.mc.GetLastViewedAt(ctx, channelID)
	logger.Tracef("getLastViewedAt %s: %#v", channelID, x)

	return x
}

func (m *Mattermost) GetPostsSince(ctx context.Context, channelID string, since int64) []*bridge.Event {
	// TODO: Switch from using GetPostsSince() to GetPostsAfter()
	// TODO: which also does pagination rather than the 200 post limit.
	// TODO: Or maybe a combination with GetPostsSince() getting the
	// TODO: first post ID to use for GetPostsAfter().
	return m.postListToEvents(ctx, m.mc.GetPostsSince(ctx, channelID, since), "scrollback", since)
}

func (m *Mattermost) UpdateLastViewed(ctx context.Context, channelID string) {
	logger.Tracef("Updatelastviewed %s", channelID)

	err := m.mc.UpdateLastViewed(ctx, channelID)
	if err != nil {
		logger.Errorf("updateLastViewed failed: %s", m.redactErr(err))
	}
}

func (m *Mattermost) UpdateLastViewedUser(ctx context.Context, userID string) error {
	channelID, err := m.getDMChannelID(ctx, userID)
	if err != nil {
		return err
	}

	return m.mc.UpdateLastViewed(ctx, channelID)
}

func (m *Mattermost) SearchPosts(ctx context.Context, search string) []*bridge.Event {
	return m.postListToEvents(ctx, m.mc.SearchPosts(ctx, search), "search", 0)
}

func convertFilesInfo(mcFiles []*matterclient.FileInfo) []*bridge.File {
	files := make([]*bridge.File, 0, len(mcFiles))

	for _, f := range mcFiles {
		files = append(files, &bridge.File{
			Name:     f.Name,
			Size:     f.Size,
			URL:      f.URL,
			MimeType: f.MimeType,
			Width:    f.Width,
			Height:   f.Height,
		})
	}

	return files
}

func (m *Mattermost) GetFilesInfo(ctx context.Context, fileIDs []string) []*bridge.File {
	return convertFilesInfo(m.mc.GetFilesInfo(ctx, fileIDs))
}

func (m *Mattermost) GetFilesInfoFromPost(ctx context.Context, p *model.Post) []*bridge.File {
	if p == nil || len(p.FileIds) == 0 {
		return nil
	}

	return convertFilesInfo(m.mc.GetFilesInfoFromPost(ctx, p))
}

func (m *Mattermost) GetPosts(ctx context.Context, channelID string, limit int) []*bridge.Event {
	return m.postListToEvents(ctx, m.mc.GetPosts(ctx, channelID, limit), "scrollback", 0)
}

func (m *Mattermost) GetPost(ctx context.Context, channelID, postID string) (*bridge.QuotedPost, error) {
	if !model.IsValidId(postID) {
		return nil, fmt.Errorf("invalid post id: %s", postID)
	}

	post, err := m.mc.GetPost(ctx, postID)
	if err != nil {
		return nil, err
	}

	if post == nil {
		return nil, errors.New("post not found: " + postID)
	}

	if channelID != "" && post.ChannelId != "" && post.ChannelId != channelID {
		return nil, fmt.Errorf("post %s does not belong to channel %s", postID, channelID)
	}

	text := post.Message
	if text == "" {
		if attachments := post.Attachments(); len(attachments) > 0 {
			if attachments[0].Fallback != "" {
				text = attachments[0].Fallback
			} else if attachments[0].Text != "" {
				text = attachments[0].Text
			}
		}
	}

	return &bridge.QuotedPost{
		ID:       post.Id,
		ParentID: post.RootId,
		Text:     text,
		Author:   m.GetUser(ctx, post.UserId),
	}, nil
}

func (m *Mattermost) GetPostThread(ctx context.Context, postID string) []*bridge.Event {
	return m.postListToEvents(ctx, m.mc.GetPostThread(ctx, postID), "details", 0)
}

func (m *Mattermost) resolveTeamChannelLookup(ctx context.Context, name, defaultTeamID string) (string, string, bool, bool) {
	teamName, chName, ok := strings.Cut(name, "/")
	if !ok {
		return name, defaultTeamID, false, true
	}

	if teamName == "" || chName == "" {
		return "", "", true, false
	}

	team, _ := m.mc.GetTeamByName(ctx, teamName)
	if team == nil {
		return "", "", true, false
	}

	return chName, team.Id, true, true
}

func (m *Mattermost) isCachedDirectChannel(channelID string) bool {
	ch := m.mc.GetCachedChannel(channelID)

	return ch != nil && (ch.Type == model.ChannelTypeDirect || m.mc.IsDMChannelName(ch.Name))
}

func (m *Mattermost) lookupDMChannelByUser(ctx context.Context, name, teamID string) string {
	var user *bridge.UserInfo
	if model.IsValidId(name) {
		user = m.GetUser(ctx, name)
	}

	if user == nil || user.User == "" {
		user = m.GetUserByUsername(ctx, name)
	}

	if user == nil || user.User == "" {
		return ""
	}

	dmName := m.mc.GetDMChannelName(m.myUserID(), user.User)

	return m.mc.GetChannelID(ctx, dmName, teamID)
}

func (m *Mattermost) GetChannelID(ctx context.Context, channelName, teamID string) string {
	explicitChannel := strings.HasPrefix(channelName, "#")

	name := strings.TrimSpace(strings.TrimPrefix(channelName, "#"))
	if name == "" {
		return ""
	}

	if explicitChannel && m.mc.IsDMChannelName(name) {
		return ""
	}

	lookupName, lookupTeamID, hasTeamPrefix, ok := m.resolveTeamChannelLookup(ctx, name, teamID)
	if !ok {
		return ""
	}

	// Try standard public/private channel lookup
	id := m.mc.GetChannelID(ctx, lookupName, lookupTeamID)
	if id != "" {
		if explicitChannel && m.isCachedDirectChannel(id) {
			return ""
		}

		return id
	}

	// Do not run DM user fallbacks for explicit channel, team-prefixed, or DM-pair lookups.
	if explicitChannel || hasTeamPrefix || m.mc.IsDMChannelName(name) {
		return ""
	}

	return m.lookupDMChannelByUser(ctx, name, teamID)
}

func (m *Mattermost) SearchUsers(ctx context.Context, query string) ([]*bridge.UserInfo, error) {
	users, err := m.mc.SearchUsers(ctx, &model.UserSearch{Term: query})
	if err != nil {
		return nil, err
	}

	brusers := make([]*bridge.UserInfo, 0, len(users))

	for _, u := range users {
		brusers = append(brusers, m.createUser(u))
	}

	return brusers, nil
}

func Decode(input any, output any) error {
	decoderCfg := &mapstructure.DecoderConfig{
		Metadata: nil,
		Result:   output,
		TagName:  "json",
	}

	decoder, err := mapstructure.NewDecoder(decoderCfg)
	if err != nil {
		return err
	}

	return decoder.Decode(input)
}

func (m *Mattermost) handleWsActionChannelUpdated(ctx context.Context, rmsg *model.WebSocketEvent, turn *channelTurn, logger *logrus.Entry) {
	defer turn.cancel()

	logger.Trace("in handleWsActionChannelUpdated")

	var updatedChannel model.Channel

	switch raw := rmsg.GetData()["channel"].(type) {
	case *model.Channel:
		if raw == nil {
			return
		}

		updatedChannel = *raw
	case string:
		if raw == "" {
			return
		}

		err := json.Unmarshal([]byte(raw), &updatedChannel)
		if err != nil {
			logger.Errorf("Failed to decode updated channel: %v", m.redactErr(err))

			return
		}
	default:
		return
	}

	// Ignore DM and Group DM updates
	if updatedChannel.Type == model.ChannelTypeDirect || updatedChannel.Type == model.ChannelTypeGroup {
		return
	}

	teamID := updatedChannel.TeamId
	if teamID == "" && m.mc != nil {
		_, teamID, _ = m.mc.GetChannelNameAndTeam(ctx, updatedChannel.Id)
	}

	ircName := m.formatIRCChannelName(ctx, updatedChannel.Name, teamID)
	if !strings.HasPrefix(ircName, "#") {
		return
	}

	m.commitEvents(ctx, turn, &bridge.Event{
		Type: "channel_update",
		Data: &bridge.ChannelUpdateEvent{
			ChannelID:   updatedChannel.Id,
			Name:        strings.TrimPrefix(ircName, "#"),
			DisplayName: updatedChannel.DisplayName,
		},
	})
}

// onChannelNameResolved is the matterclient callback for a channel name healed
// in the background, which must not block, so the event is sent from its own goroutine.
func (m *Mattermost) onChannelNameResolved(channelID, _ string) {
	mc := m.mc
	wsCtx := m.wsCtx

	if mc == nil || wsCtx == nil || wsCtx.Err() != nil || m.loggedOut.Load() || m.authExpired.Load() {
		return
	}

	m.goTracked(func() {
		channel := mc.GetChannel(wsCtx, channelID)
		if channel == nil || channel.Type == model.ChannelTypeDirect || channel.Type == model.ChannelTypeGroup {
			return
		}

		name := m.GetChannelName(wsCtx, channelID)
		if !strings.HasPrefix(name, "#") {
			return
		}

		m.sendEvent(&bridge.Event{
			Type: "channel_update",
			Data: &bridge.ChannelUpdateEvent{
				ChannelID:   channelID,
				Name:        strings.TrimPrefix(name, "#"),
				DisplayName: channel.DisplayName,
			},
		})
	})
}

func (m *Mattermost) handleConfigChangedEvent(rmsg *model.WebSocketEvent, logger *logrus.Entry) {
	logger.Trace("in handleConfigChangedEvent")

	data := rmsg.GetData()

	configMap, ok := data["config"].(map[string]any)
	if !ok {
		return
	}

	bannerEnabled := false
	if enableStr, ok := configMap["EnableBanner"].(string); ok {
		bannerEnabled = (enableStr == "true")
	} else if enableBool, ok := configMap["EnableBanner"].(bool); ok {
		bannerEnabled = enableBool
	}

	bannerText := ""
	if text, ok := configMap["BannerText"].(string); ok {
		bannerText = text
	}

	// Trigger only if enabled and actually changed
	// The workers run concurrently, don't hold the lock while handing the event over.
	m.bannerMu.Lock()

	changed := false
	if bannerEnabled && bannerText != "" {
		changed = m.lastBannerText != bannerText
		m.lastBannerText = bannerText
	} else {
		// Banner disabled or cleared
		m.lastBannerText = ""
	}

	m.bannerMu.Unlock()

	if changed {
		m.sendEvent(&bridge.Event{
			Type: "banner_change",
			Data: &bridge.BannerChangeEvent{
				Text: bannerText,
			},
		})
	}
}

func traceUnlessExcludedf(excluded bool, log *logrus.Entry, format string, args ...any) {
	if !excluded && entryLevelEnabled(log, logrus.TraceLevel) {
		log.Tracef(format, args...)
	}
}

func wsTypingUserAndChannel(rmsg *model.WebSocketEvent) (string, string) {
	typingUserID, _ := rmsg.GetData()["user_id"].(string)
	if typingUserID == "" {
		// Fallback depending on MM version
		typingUserID = broadcastOf(rmsg).UserId
	}

	return typingUserID, broadcastOf(rmsg).ChannelId
}

func (m *Mattermost) isLogExcludedTypingUser(brCfg *config.BridgeConfig, user *bridge.UserInfo, userID string) bool {
	return brCfg.IsLogExcludedUser(user.Nick, user.Username, user.User) ||
		m.isLogExcludedUserIDWithCfg(brCfg, userID)
}

func (m *Mattermost) traceTypingEntry(ctx context.Context, brCfg *config.BridgeConfig, typingUserID, channelID string, traceEnabled bool, logger *logrus.Entry) bool {
	if !traceEnabled {
		return false
	}

	excluded := m.isLogExcludedUserIDWithCfg(brCfg, typingUserID)
	traceUnlessExcludedf(excluded || m.isLogExcludedChannelWithCfg(ctx, brCfg, channelID), logger, "in handleTypingEvent")

	return excluded
}

func (m *Mattermost) resolveCachedDMTypingUsers(name string, userID *bridge.UserInfo, typingUserExcluded bool, logger *logrus.Entry) (*bridge.UserInfo, *bridge.UserInfo, bool) {
	otherUserID, ok := m.mc.GetDMOtherUserID(name, m.myUserID())
	if !ok {
		traceUnlessExcludedf(typingUserExcluded, logger, "typing: unable to parse DM channel %q", name)
		return nil, nil, false
	}

	rawDMUser := m.mc.GetCachedUser(otherUserID)
	if rawDMUser == nil {
		traceUnlessExcludedf(typingUserExcluded, logger, "typing: DM peer %q not cached for channel %q", otherUserID, name)
		return nil, nil, false
	}

	dmUser := m.createUser(rawDMUser)
	if userID.Me {
		return userID, dmUser, true
	}

	return dmUser, userID, true
}

func (m *Mattermost) handleTypingEvent(ctx context.Context, rmsg *model.WebSocketEvent, logger *logrus.Entry) {
	if m.mc == nil || m.cfg == nil {
		return
	}

	rc := m.cfg.Current()
	if !rc.EnableTyping {
		return
	}

	typingUserID, channelID := wsTypingUserAndChannel(rmsg)
	if typingUserID == "" || channelID == "" {
		return
	}

	traceEnabled := entryLevelEnabled(logger, logrus.TraceLevel)
	brCfg := &rc.Mattermost.Bridge
	typingUserExcluded := m.traceTypingEntry(ctx, brCfg, typingUserID, channelID, traceEnabled, logger)

	// Strictly cache-only lookups so ephemeral typing bursts never issue
	// blocking REST calls on the 10-worker WebSocket pool.
	rawUser := m.mc.GetCachedUser(typingUserID)
	if rawUser == nil {
		return
	}

	userID := m.createUser(rawUser)
	if traceEnabled && !typingUserExcluded && brCfg.HasLogExcludeUsers() {
		typingUserExcluded = m.isLogExcludedTypingUser(brCfg, userID, typingUserID)
	}

	name := m.mc.GetCachedChannelName(channelID)
	if name == "" {
		return
	}

	sender := userID
	receiver := m.GetMe()
	channelType := ""

	if m.mc.IsDMChannelName(name) {
		var ok bool

		channelType = "D"

		sender, receiver, ok = m.resolveCachedDMTypingUsers(name, userID, typingUserExcluded, logger)
		if !ok {
			return
		}
	}

	parentID, _ := rmsg.GetData()["parent_id"].(string)

	m.sendEvent(&bridge.Event{
		Type: "typing",
		Data: &bridge.TypingEvent{
			ChannelID:   channelID,
			ChannelType: channelType,
			Receiver:    receiver,
			Sender:      sender,
			ParentID:    parentID,
		},
	})
}

func (m *Mattermost) getDMChannelID(ctx context.Context, userID string) (string, error) {
	if channelID, ok := m.dmChannelCache.Get(userID); ok {
		return channelID, nil
	}

	dchannel, err := m.mc.CreateDirectChannel(ctx, m.myUserID(), userID)
	if err != nil {
		return "", err
	}

	m.dmChannelCache.Add(userID, dchannel.Id)

	return dchannel.Id, nil
}

func (m *Mattermost) formatMessage(ctx context.Context, data *model.Post, eventType string, logger *logrus.Entry) string {
	if data == nil {
		return ""
	}

	var postLogExcluded bool

	if data.RootId != "" && eventType != "scrollback" && eventType != "search" && eventType != "details" && entryLevelEnabled(logger, logrus.TraceLevel) {
		rc := m.cfg.Current()
		if !rc.Mattermost.HideReplies {
			brCfg := &rc.Mattermost.Bridge
			overrideUsername, _ := data.GetProps()["override_username"].(string)
			postLogExcluded = brCfg.IsLogExcludedUser(overrideUsername) ||
				m.isLogExcludedUserIDWithCfg(brCfg, data.UserId) ||
				(!strings.HasPrefix(data.Type, model.PostSystemMessagePrefix) && m.isLogExcludedChannelWithCfg(ctx, brCfg, data.ChannelId))
		}
	}

	return m.formatMessageLogged(ctx, data, eventType, postLogExcluded, logger)
}

//nolint:funlen,gocognit,gocyclo
func (m *Mattermost) formatMessageLogged(ctx context.Context, data *model.Post, eventType string, postLogExcluded bool, logger *logrus.Entry) string {
	rc := m.cfg.Current()
	useUnicode := rc.Mattermost.Formatter.Unicode

	var sbSuffix strings.Builder

	if !rc.Mattermost.HideReplies && data.RootId != "" {
		cachedRoot, err := m.getCachedPostInfo(ctx, data.RootId, rc.Mattermost.ShortenRepliesTo, "@", useUnicode, postLogExcluded, logger)
		if err != nil {
			m.logParentPostLookupError(data, err, logger)
		} else {
			sbSuffix.WriteString(cachedRoot.ReplyMsg)
		}
	}

	isPostEdited := eventType == string(model.WebsocketEventPostEdited)
	timeDelta := data.UpdateAt - data.EditAt
	isEdited := isPostEdited && data.EditAt > 0 && timeDelta >= 0 && timeDelta < 5000
	isUnpinned := isPostEdited && !data.IsPinned && data.EditAt == 0 && data.GetProps()["remove_link_preview"] == nil
	isUpdated := isPostEdited && !data.IsPinned && !isEdited && !isUnpinned

	switch {
	case isEdited:
		sbSuffix.WriteString(utils.FormatActionSuffix(utils.SuffixEdited, useUnicode))
	case isPostEdited && data.IsPinned:
		sbSuffix.WriteString(utils.FormatActionSuffix(utils.SuffixPinned, useUnicode))
	case isUnpinned:
		sbSuffix.WriteString(utils.FormatActionSuffix(utils.SuffixUnpinned, useUnicode))
	case isUpdated:
		sbSuffix.WriteString(utils.FormatActionSuffix(utils.SuffixUpdated, useUnicode))
	case eventType == string(model.WebsocketEventPostDeleted):
		sbSuffix.WriteString(utils.FormatActionSuffix(utils.SuffixDeleted, useUnicode))
	}

	attachments := data.Attachments()
	// We can't use data.GetPreviewPost() due to a bug so use our own
	previewText, previewUserID, previewChannelID, replyCount, lastReplyAt, previewAttachments := extractPreviewData(data.Metadata)
	hasPreview := previewText != "" || len(previewAttachments) > 0

	// Fast path for plain text posts with no attachments, special type, or preview.
	if len(attachments) == 0 && !hasPreview &&
		data.Type != "me" && data.Type != "slack_attachment" && data.Type != postTypeCustomMatterpoll {
		trimmed := strings.TrimRight(data.Message, "\r\n")
		if sbSuffix.Len() == 0 {
			return trimmed
		}

		return utils.AppendMessageSuffix(trimmed, sbSuffix.String())
	}

	msg := strings.TrimRight(data.Message, "\r\n")

	var sbMsg strings.Builder
	sbMsg.Grow(len(msg) + sbSuffix.Len() + 64)

	actionSuffixApplied := false

	switch {
	case data.Type == "me":
		if strings.TrimSpace(msg) != "" {
			if hasPreview {
				body := msg
				if sbSuffix.Len() > 0 {
					body = utils.AppendMessageSuffix(body, sbSuffix.String())
					actionSuffixApplied = true
				}

				writePerLineCTCPAction(&sbMsg, body)
			} else {
				sbMsg.WriteString("\x01ACTION ")
				sbMsg.WriteString(msg)
				sbMsg.WriteString("\x01")
			}
		}
	case data.Type == "slack_attachment":
		if len(msg) > 0 {
			sbMsg.WriteString(msg)
		}

		useFallback := len(msg) == 0
		// https://docs.slack.dev/tools/node-slack-sdk/reference/web-api/interfaces/MessageAttachment/
		m.parseMessageAttachments(&sbMsg, attachments, useFallback, msg, "")
	case data.Type == postTypeCustomMatterpoll:
		pollMsg := parseMatterpollToMsg(attachments, useUnicode)

		sbMsg.WriteString(msg)
		sbMsg.WriteString(pollMsg)
	case len(attachments) > 0:
		if len(msg) > 0 {
			sbMsg.WriteString(msg)
		}

		useFallback := len(msg) == 0
		// https://developers.mattermost.com/integrate/reference/message-attachments/
		m.parseMessageAttachments(&sbMsg, attachments, useFallback, msg, "")
	default:
		sbMsg.WriteString(msg)
	}

	// Attachments and raw messages often leave trailing newlines in the builder.
	// Strip them here so suffixes (like thread replies) stay on the same line.
	finalBody := sbMsg.String()
	trimmedBody := strings.TrimRight(finalBody, "\r\n")
	hasSuffix := sbSuffix.Len() > 0 && !actionSuffixApplied
	hasAttachEnd := len(attachments) > 0 && data.Type != postTypeCustomMatterpoll && data.Type != "me"

	if !hasSuffix && !hasAttachEnd && !hasPreview {
		return trimmedBody
	}

	if hasSuffix {
		trimmedBody = utils.AppendMessageSuffix(trimmedBody, sbSuffix.String())
	}

	if !hasAttachEnd && !hasPreview {
		return trimmedBody
	}

	if hasSuffix || len(trimmedBody) != len(finalBody) {
		sbMsg.Reset()
		sbMsg.Grow(len(trimmedBody) + 32)
		sbMsg.WriteString(trimmedBody)
	}

	if hasAttachEnd {
		sbMsg.WriteString(utils.AttachmentMarkerEnd)
	}

	if hasPreview {
		nick := previewUserID
		if user := m.GetUser(ctx, previewUserID); user != nil && user.Nick != "" {
			nick = user.Nick
		}

		channel := m.GetChannelName(ctx, previewChannelID)
		if m.mc.IsDMChannelName(channel) {
			channel = ""
		}

		m.parsePreviewPost(&sbMsg, nick, channel, previewText, replyCount, lastReplyAt, previewAttachments)
	}

	return sbMsg.String()
}

func writePerLineCTCPAction(b *strings.Builder, body string) {
	for line := range strings.SplitSeq(body, "\n") {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}

		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) != "" {
			b.WriteString("\x01ACTION ")
			b.WriteString(line)
			b.WriteString("\x01")
		}
	}
}

const (
	messageAttachmentCharNonUnicode = "|"
	// right one quarter block (U+1FB87)
	messageAttachmentCharUnicode     = "🮇"
	messageAttachmentSpaceNonUnicode = " "
	// non-breaking space / no-break space / nbsp (U+00A0)
	messageAttachmentSpaceUnicode = " "
)

func parseMatterpollToMsg(attachments []*model.MessageAttachment, unicode bool) string {
	var msg strings.Builder

	prefixChar := messageAttachmentCharNonUnicode
	spaceChar := messageAttachmentSpaceNonUnicode

	if unicode {
		prefixChar = messageAttachmentCharUnicode
		spaceChar = messageAttachmentSpaceUnicode
	}

	for _, attachment := range attachments {
		prefix := "\x02\x0302" + prefixChar + "\x0f" + spaceChar

		if attachment.AuthorName != "" {
			msg.WriteString(prefix + "@" + attachment.AuthorName + "\n")
		}

		if attachment.Title != "" {
			msg.WriteString(prefix + "\x02" + attachment.Title + "\x02\n")
		}

		for _, action := range attachment.Actions {
			if strings.HasPrefix(action.Id, "vote") {
				msg.WriteString(prefix + "•" + spaceChar + action.Name + "\n")
			}
		}

		if attachment.Text != "" {
			lines := strings.SplitSeq(attachment.Text, "\n")
			for text := range lines {
				msg.WriteString(prefix + text + "\n")
			}
		}

		if !strings.HasPrefix(attachment.Text, "This poll has ended.") {
			msg.WriteString(prefix + "\n")
			msg.WriteString(prefix + "\x1dUse the web UI to cast your vote\x1d")
		}

		for _, field := range attachment.Fields {
			msg.WriteString(prefix + "•" + spaceChar + field.Title + ":" + spaceChar)
			lines := strings.Split(fmt.Sprintf("%s", field.Value), "\n")

			newPrefix := ""
			for _, text := range lines {
				msg.WriteString(newPrefix + text + "\n")
				newPrefix = prefix
			}
		}
	}

	return strings.TrimRight(msg.String(), "\n")
}

type mdLinkParen struct {
	pos          int
	openBracket  int
	closeBracket int
	isLink       bool
}

type strippedMarkdown struct {
	text    string
	urls    []string
	changed bool
}

func appendStrippedMarkdownLink(b *strings.Builder, urls *[]string, s string, written int, p mdLinkParen, closeParen int) int {
	if !p.isLink || p.openBracket < written {
		return written
	}

	linkText := s[p.openBracket+1 : p.closeBracket]
	if linkText == "" || closeParen <= p.pos+1 {
		return written
	}

	matchStart := p.openBracket
	if p.openBracket > written && s[p.openBracket-1] == '!' {
		matchStart--
	}

	if b.Cap() == 0 {
		b.Grow(len(s))
	}

	b.WriteString(s[written:matchStart])
	b.WriteString(linkText)

	*urls = append(*urls, s[p.pos+1:closeParen])

	return closeParen + 1
}

// stripMarkdownLinks replaces Markdown links [text](url) and ![alt](url) with
// their visible text in a single linear pass and records each stripped link
// target URL so substring deduplication can match labels split by links while
// requiring exact URL matches.
func stripMarkdownLinks(s string) strippedMarkdown {
	if !strings.Contains(s, "](") {
		return strippedMarkdown{text: s}
	}

	var (
		b          strings.Builder
		urls       []string
		bracketBuf [16]int
		parenBuf   [16]mdLinkParen
	)

	brackets := bracketBuf[:0]
	parens := parenBuf[:0]
	written := 0

	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			brackets = append(brackets, i)
		case ']':
			if len(brackets) == 0 {
				continue
			}

			openBracket := brackets[len(brackets)-1]
			brackets = brackets[:len(brackets)-1]

			if openBracket >= written && i+1 < len(s) && s[i+1] == '(' {
				parens = append(parens, mdLinkParen{pos: i + 1, openBracket: openBracket, closeBracket: i, isLink: true})
				i++
			}
		case '(':
			if len(parens) > 0 {
				parens = append(parens, mdLinkParen{pos: i})
			}
		case ')':
			if len(parens) == 0 {
				continue
			}

			p := parens[len(parens)-1]
			parens = parens[:len(parens)-1]
			written = appendStrippedMarkdownLink(&b, &urls, s, written, p, i)
		}
	}

	if written == 0 {
		return strippedMarkdown{text: s}
	}

	b.WriteString(s[written:])

	return strippedMarkdown{text: b.String(), urls: urls, changed: true}
}

const blockQuoteCharDefault = utils.BlockQuoteCharDefault

//nolint:funlen,gocognit,gocyclo
func (m *Mattermost) parseMessageAttachments(b *strings.Builder, attachments []*model.MessageAttachment, useFallback bool, rootMsg string, additionalPrefix string) {
	if len(attachments) == 0 {
		return
	}

	// If the main message builder already has content, add a newline before our preview
	if b.Len() > 0 {
		b.WriteByte('\n')
	}

	b.WriteString(utils.AttachmentMarkerStart)
	b.WriteByte('\n')

	rc := m.cfg.Current()

	useUnicode := rc.Mattermost.Formatter.Unicode
	syntaxHighlighting := rc.Mattermost.Formatter.SyntaxHighlighting
	codeBlockPrefix := rc.Mattermost.Formatter.CodeBlockPrefix
	codeBlockSeparator := rc.Mattermost.Formatter.CodeBlockSeparator
	disableMarkdown := rc.Mattermost.Formatter.DisableMarkdown
	disableEmoji := rc.Mattermost.Formatter.DisableEmoji
	customEmoji := rc.Mattermost.Formatter.CustomEmoji
	enableIRCHexColors := rc.Mattermost.Formatter.EnableIRCHexColors
	preserveNewLines := rc.Mattermost.Formatter.PreserveNewLines
	messageAttachmentShortFieldMaxLineLength := rc.Mattermost.MessageAttachmentShortFieldMaxLineLength
	messageAttachmentOmitFieldTitles := rc.Mattermost.MessageAttachmentOmitFieldTitles

	if messageAttachmentShortFieldMaxLineLength == 0 {
		messageAttachmentShortFieldMaxLineLength = 100
	}

	prefixChar := messageAttachmentCharNonUnicode
	spaceChar := messageAttachmentSpaceNonUnicode
	blockquoteChar := blockquoteCharNonUnicode
	inlineCode := rc.Mattermost.Formatter.MarkdownInlineCode

	if useUnicode {
		prefixChar = messageAttachmentCharUnicode
		spaceChar = messageAttachmentSpaceUnicode
		blockquoteChar = blockquoteCharUnicode
		// Downgrade heavy vertical to light as we're using heavy already
		if strings.ContainsAny(codeBlockPrefix, "┃🮇▎") {
			codeBlockPrefix = strings.Replace(codeBlockPrefix, "┃", "│", 1)
			codeBlockPrefix = strings.Replace(codeBlockPrefix, "🮇", "▕", 1)
			codeBlockPrefix = strings.Replace(codeBlockPrefix, "▎", "▏", 1)
		}
	}

	var (
		plainRoot         strippedMarkdown
		plainRootComputed bool
	)

	for _, attachment := range attachments {
		newPrefix := additionalPrefix + "\x02" + prefixChar + "\x0f" + spaceChar

		switch {
		// https://docs.slack.dev/tools/node-slack-sdk/reference/web-api/interfaces/MessageAttachment/#color
		case attachment.Color == "danger":
			newPrefix = additionalPrefix + "\x0304" + prefixChar + "\x0f" + spaceChar
		case attachment.Color == "good":
			newPrefix = additionalPrefix + "\x0303" + prefixChar + "\x0f" + spaceChar
		case attachment.Color == "warning":
			newPrefix = additionalPrefix + "\x0308" + prefixChar + "\x0f" + spaceChar
		case strings.HasPrefix(attachment.Color, "#"):
			hex := strings.TrimPrefix(attachment.Color, "#")
			if enableIRCHexColors {
				// https://modern.ircdocs.horse/formatting.html#hex-color
				// Make sure the hex is uppercase for best compatibility
				newPrefix = additionalPrefix + "\x02\x04" + strings.ToUpper(hex) + prefixChar + "\x0f" + spaceChar
			} else {
				// Use the closest standard/extended \x03 code
				closestMircCode := utils.FindClosestIRCColor(hex)
				newPrefix = additionalPrefix + "\x02\x03" + closestMircCode + prefixChar + "\x0f" + spaceChar
			}
		}

		var fallbackText, printedFallback string

		if useFallback {
			fallbackText, _, _ = strings.Cut(attachment.Fallback, "\n")
			fallbackText = strings.TrimSuffix(fallbackText, "\r")

			// In some cases, no fallback message present
			// e.g. https://github.com/fluxcd/notification-controller/pull/1322
			if fallbackText == "" {
				fallbackText, _, _ = strings.Cut(attachment.Text, "\n")

				fallbackText = strings.TrimSuffix(fallbackText, "\r")
				if attachment.AuthorName != "" {
					fallbackText = attachment.AuthorName + ":" + spaceChar + fallbackText
				}
			}

			attFallbackStr := attachment.Fallback
			for len(attFallbackStr) > 0 && attFallbackStr[len(attFallbackStr)-1] == '\n' {
				attFallbackStr = attFallbackStr[:len(attFallbackStr)-1]
			}

			// Only write to buffer if it's not a substring duplicate of the main message
			isFallbackDup := attFallbackStr != "" && strings.Contains(rootMsg, attFallbackStr)
			if !isFallbackDup {
				outFallback := utils.FormatMarkdownAndEmojiWithOpts(fallbackText, utils.ProcessMessageOpts{
					DisableMarkdown: disableMarkdown,
					DisableEmoji:    disableEmoji,
					BlockquoteChar:  blockquoteChar,
					InlineCodeChar:  inlineCode,
					LinkText:        rc.Mattermost.Formatter.MarkdownLinkText,
					LinkURL:         rc.Mattermost.Formatter.MarkdownLinkURL,
					CustomEmoji:     rc.Mattermost.Formatter.CustomEmoji,
					Unicode:         useUnicode,
				})

				b.WriteString(outFallback)
				b.WriteByte('\n')

				// Mark that we printed the fallback so we can deduplicate against
				// the displayed fallback line only.
				printedFallback = fallbackText
			}
		}

		var (
			plainFallback         strippedMarkdown
			plainFallbackComputed bool
		)

		isRawDup := func(s string) bool {
			if s == "" {
				return false
			}

			return strings.Contains(rootMsg, s) || (printedFallback != "" && strings.Contains(printedFallback, s))
		}

		// Check both rootMsg and the displayed fallback line, falling back to
		// link-stripped text so Markdown links like "[subject](url) (32 lines)"
		// still deduplicate against "subject (32 lines)". When matching only via
		// link-stripped text, require an exact Markdown link target match so
		// prefix-related or unrelated URLs are not suppressed.
		isLabeledLinkDup := func(label, link string) bool {
			if label == "" {
				return false
			}

			if isRawDup(label) && (link == "" || isRawDup(link)) {
				return true
			}

			matchesStripped := func(sm strippedMarkdown) bool {
				return sm.changed &&
					strings.Contains(sm.text, label) &&
					(link == "" || slices.Contains(sm.urls, link))
			}

			if rootMsg != "" {
				if !plainRootComputed {
					plainRoot = stripMarkdownLinks(rootMsg)
					plainRootComputed = true
				}

				if matchesStripped(plainRoot) {
					return true
				}
			}

			if printedFallback != "" {
				if !plainFallbackComputed {
					plainFallback = stripMarkdownLinks(printedFallback)
					plainFallbackComputed = true
				}

				if matchesStripped(plainFallback) {
					return true
				}
			}

			return false
		}

		// Deduplicate Author block
		isAuthorDup := isLabeledLinkDup(attachment.AuthorName, attachment.AuthorLink)

		if attachment.AuthorName != "" && !isAuthorDup {
			b.WriteString(newPrefix)

			authorName := attachment.AuthorName
			if !disableEmoji {
				authorName = utils.EmojiReplaceAliases(authorName, rc.Mattermost.Formatter.CustomEmoji)
			}

			b.WriteString(authorName)

			if attachment.AuthorLink != "" {
				b.WriteString(spaceChar)
				b.WriteString("(")
				b.WriteString(attachment.AuthorLink)
				b.WriteString(")")
			}

			b.WriteByte('\n')
		}

		// Deduplicate Title block
		isTitleDup := isLabeledLinkDup(attachment.Title, attachment.TitleLink)

		if attachment.Title != "" && !isTitleDup {
			b.WriteString(newPrefix)
			b.WriteByte('\x02')

			title := attachment.Title
			if !disableEmoji {
				title = utils.EmojiReplaceAliases(title, rc.Mattermost.Formatter.CustomEmoji)
			}

			b.WriteString(title)
			b.WriteByte('\x02')

			if attachment.TitleLink != "" {
				b.WriteString(" (\x1d")
				b.WriteString(attachment.TitleLink)
				b.WriteByte('\x1d')
				b.WriteByte(')')
			}

			b.WriteByte('\n')
		}

		attTextStr := attachment.Text
		for len(attTextStr) > 0 && attTextStr[len(attTextStr)-1] == '\n' {
			attTextStr = attTextStr[:len(attTextStr)-1]
		}

		// Deduplicate Text block
		isTextDup := attTextStr != "" && isRawDup(attTextStr)
		opts := utils.ProcessMessageOpts{
			DisableEmoji:       disableEmoji,
			CustomEmoji:        customEmoji,
			DisableMarkdown:    disableMarkdown,
			SyntaxHighlighting: syntaxHighlighting,
			CodeBlockPrefix:    codeBlockPrefix,
			CodeBlockSeparator: codeBlockSeparator,
			BlockquoteChar:     blockquoteChar,
			InlineCodeChar:     inlineCode,
			LinkText:           rc.Mattermost.Formatter.MarkdownLinkText,
			LinkURL:            rc.Mattermost.Formatter.MarkdownLinkURL,
			Unicode:            useUnicode,
			PreserveNewLines:   preserveNewLines,
		}

		if attachment.Text != "" && !isTextDup {
			utils.ProcessMessageText(attachment.Text, opts, func(line string) {
				b.WriteString(newPrefix)
				b.WriteString(line)
				b.WriteByte('\n')
			})
		}

		if attachment.ImageURL != "" {
			b.WriteString(newPrefix)
			b.WriteString(attachment.ImageURL)
			b.WriteByte('\n')
		}

		if len(attachment.Fields) > 0 {
			maxLineLength := messageAttachmentShortFieldMaxLineLength
			omitFieldTitles := messageAttachmentOmitFieldTitles
			m.formatAttachmentFields(b, attachment.Fields, newPrefix, prefixChar, useFallback, fallbackText, opts, maxLineLength, omitFieldTitles)
		}
	}
}

type attachmentFieldCandidate struct {
	title  string
	rawVal string
	lines  []string
}

//nolint:funlen,gocognit,gocyclo
func (m *Mattermost) formatAttachmentFields(b *strings.Builder, fields []*model.MessageAttachmentField, prefix string, prefixChar string, useFallback bool, fallbackText string, opts utils.ProcessMessageOpts, maxLineLength int, omitFieldTitles bool) {
	const gutter = 2

	var candidates [3]attachmentFieldCandidate

	for i := 0; i < len(fields); {
		groupSize := 1

		// Check if this field and the next field are both flagged as "short"
		if fields[i].Short {
			if i+2 < len(fields) && fields[i+1].Short && fields[i+2].Short {
				groupSize = 3
			} else if i+1 < len(fields) && fields[i+1].Short {
				groupSize = 2
			}
		}

		var targetColWidth int

		if groupSize > 1 { //nolint:nestif
			// FAST PASS: Extract raw values for length evaluation
			for j := range groupSize {
				field := fields[i+j]

				if s, ok := field.Value.(string); ok {
					candidates[j].rawVal = s
				} else {
					candidates[j].rawVal = fmt.Sprintf("%v", field.Value)
				}
			}

			// FAST PASS: Calculate column fitting without excessive nesting
			if maxLineLength > 0 {
				for groupSize > 1 {
					totalGutters := (groupSize - 1) * gutter
					targetColWidth = (maxLineLength - totalGutters) / groupSize

					if fieldsFitColWidth(fields[i:i+groupSize], candidates[:groupSize], targetColWidth, omitFieldTitles) {
						break
					}

					groupSize--
				}
			}
		}

		if groupSize == 1 {
			m.formatSingleAttachmentField(b, fields[i], prefix, prefixChar, useFallback, fallbackText, opts, omitFieldTitles)
			i++

			continue
		}

		// EXPENSIVE PASS: Process only confirmed columns
		for j := range groupSize {
			field := fields[i+j]

			if !omitFieldTitles {
				title := utils.FormatMarkdownAndEmoji(field.Title, true, opts.DisableEmoji, "", "", opts.CustomEmoji)
				candidates[j].title = title
			}

			valStr := candidates[j].rawVal

			valStr = strings.TrimPrefix(valStr, "\n")

			if !opts.DisableMarkdown && strings.HasPrefix(valStr, blockQuoteCharDefault) {
				valStr = strings.Replace(valStr, blockQuoteCharDefault, prefixChar, 1)
			}

			lines := strings.Split(valStr, "\n")

			for k, line := range lines {
				lines[k] = utils.FormatMarkdownAndEmojiWithOpts(line, opts)
			}

			candidates[j].lines = lines
		}

		// Print Field Titles
		if !omitFieldTitles {
			b.WriteString(prefix)
			b.WriteByte('\x02')

			for j := range groupSize {
				b.WriteString(candidates[j].title)

				if j < groupSize-1 {
					padWidth := targetColWidth - utils.StringWidth(candidates[j].title) + gutter

					for range padWidth {
						b.WriteByte(' ')
					}
				}
			}

			b.WriteByte('\x02')
			b.WriteByte('\n')
		}

		// Calculate max line depth
		maxLines := 0

		for j := range groupSize {
			if len(candidates[j].lines) > maxLines {
				maxLines = len(candidates[j].lines)
			}
		}

		// Print Field Values row by row
		for lineIdx := range maxLines {
			b.WriteString(prefix)

			for j := range groupSize {
				v := ""

				if lineIdx < len(candidates[j].lines) {
					v = candidates[j].lines[lineIdx]
				}

				b.WriteString(v)

				if j < groupSize-1 {
					padWidth := targetColWidth - utils.StringWidth(v) + gutter

					for range padWidth {
						b.WriteByte(' ')
					}
				}
			}

			b.WriteByte('\n')
		}

		i += groupSize
	}
}

// fieldsFitColWidth checks if all candidate fields and their multiline values fit within targetColWidth.
func fieldsFitColWidth(fields []*model.MessageAttachmentField, candidates []attachmentFieldCandidate, targetColWidth int, omitFieldTitles bool) bool {
	for j, field := range fields {
		if !omitFieldTitles && utils.StringWidth(field.Title) > targetColWidth {
			return false
		}

		start := 0
		valStr := candidates[j].rawVal

		for k := 0; k <= len(valStr); k++ {
			if k == len(valStr) || valStr[k] == '\n' {
				line := valStr[start:k]

				if utils.StringWidth(line) > targetColWidth {
					return false
				}

				start = k + 1
			}
		}
	}

	return true
}

//nolint:funlen,gocyclo
func (m *Mattermost) formatSingleAttachmentField(b *strings.Builder, field *model.MessageAttachmentField, prefix string, prefixChar string, useFallback bool, fallbackText string, opts utils.ProcessMessageOpts, omitFieldTitles bool) {
	var valStr string

	if s, ok := field.Value.(string); ok {
		valStr = s
	} else {
		valStr = fmt.Sprintf("%v", field.Value)
	}

	hadLeadingNewline := strings.HasPrefix(valStr, "\n") || strings.HasPrefix(valStr, "\r\n")

	valStr = strings.TrimPrefix(valStr, "\n")

	if !opts.DisableMarkdown && strings.HasPrefix(valStr, blockQuoteCharDefault) {
		valStr = strings.Replace(valStr, blockQuoteCharDefault, prefixChar, 1)
	}

	valTrimmed := strings.Trim(valStr, "\r\n")

	isBulletOrList := strings.HasPrefix(valStr, " ") ||
		strings.HasPrefix(valStr, "\t") ||
		strings.HasPrefix(valTrimmed, "➥") ||
		strings.HasPrefix(valTrimmed, "•") ||
		strings.HasPrefix(valTrimmed, "- ") ||
		strings.HasPrefix(valTrimmed, "* ")

	hasNewline := hadLeadingNewline || strings.Contains(valTrimmed, "\n")

	canInline := !bool(field.Short) && !omitFieldTitles && field.Title != "" && valTrimmed != "" && !hasNewline && !isBulletOrList

	if canInline {
		title := utils.FormatMarkdownAndEmoji(field.Title, true, opts.DisableEmoji, "", "", opts.CustomEmoji)
		titleColon := title

		if !strings.HasSuffix(titleColon, ":") {
			titleColon += ":"
		}

		utils.ProcessMessageText(valTrimmed, opts, func(line string) {
			// Ignore duplicate content when field value is the same as fallback
			// e.g. https://github.com/jenkinsci/mattermost-plugin/pull/18
			if useFallback && fallbackText != "" && line == fallbackText {
				b.WriteString(prefix)
				b.WriteByte('\x02')
				b.WriteString(title)
				b.WriteString("\x02\n")

				return
			}

			b.WriteString(prefix)
			b.WriteByte('\x02')
			b.WriteString(titleColon)
			b.WriteString("\x02 ")
			b.WriteString(line)
			b.WriteByte('\n')
		})

		return
	}

	if !omitFieldTitles && field.Title != "" {
		b.WriteString(prefix)
		b.WriteByte('\x02')

		title := utils.FormatMarkdownAndEmoji(field.Title, true, opts.DisableEmoji, "", "", opts.CustomEmoji)

		b.WriteString(title)
		b.WriteByte('\x02')
		b.WriteByte('\n')
	}

	utils.ProcessMessageText(valStr, opts, func(line string) {
		// Ignore duplicate content when field value is the same as fallback
		// e.g. https://github.com/jenkinsci/mattermost-plugin/pull/18
		isDuplicate := useFallback && fallbackText != "" && line == fallbackText

		if !isDuplicate {
			b.WriteString(prefix)
			b.WriteString(line)
			b.WriteByte('\n')
		}
	})
}

// XXX: Bug in Mattermost itself and PostEmbed Data interface{}
// extractPreviewData returns (message, userID, channelID, replyCount, lastReplyAt, attachments)
//
//nolint:funlen,gocognit,gocyclo
func extractPreviewData(metadata *model.PostMetadata) (string, string, string, int64, int64, []*model.MessageAttachment) {
	if metadata == nil {
		return "", "", "", 0, 0, nil
	}

	for _, embed := range metadata.Embeds {
		if embed.Type != "permalink" || embed.Data == nil {
			continue
		}

		dataMap, ok := embed.Data.(map[string]any)
		if !ok {
			continue
		}

		postMap, ok := dataMap["post"].(map[string]any)
		if !ok {
			continue
		}

		var (
			msg, userID, channelID  string
			replyCount, lastReplyAt int64
			attachments             []*model.MessageAttachment
		)

		if val, ok := postMap["message"].(string); ok {
			msg = val
		}

		if val, ok := postMap["user_id"].(string); ok {
			userID = val
		}

		if val, ok := postMap["channel_id"].(string); ok {
			channelID = val
		}

		if val, ok := postMap["reply_count"].(float64); ok {
			replyCount = int64(val)
		}

		if val, ok := postMap["last_reply_at"].(float64); ok {
			lastReplyAt = int64(val)
		}

		// Fall back to update_at (or create_at) if last_reply_at is 0
		if lastReplyAt == 0 {
			if val, ok := postMap["update_at"].(float64); ok && int64(val) > 0 {
				lastReplyAt = int64(val)
			} else if val, ok := postMap["create_at"].(float64); ok {
				lastReplyAt = int64(val)
			}
		}

		// Extract attachments if present in props
		if props, ok := postMap["props"].(map[string]any); ok {
			if attsRaw, ok := props["attachments"].([]any); ok && len(attsRaw) > 0 {
				b, err := json.Marshal(attsRaw)
				if err == nil {
					_ = json.Unmarshal(b, &attachments)
				}
			}
		}

		return msg, userID, channelID, replyCount, lastReplyAt, attachments
	}

	return "", "", "", 0, 0, nil
}

//nolint:funlen
func (m *Mattermost) parsePreviewPost(b *strings.Builder, user string, channel string, text string, replyCount int64, lastReplyAt int64, attachments []*model.MessageAttachment) {
	rc := m.cfg.Current()

	useUnicode := rc.Mattermost.Formatter.Unicode
	syntaxHighlighting := rc.Mattermost.Formatter.SyntaxHighlighting
	codeBlockPrefix := rc.Mattermost.Formatter.CodeBlockPrefix
	codeBlockSeparator := rc.Mattermost.Formatter.CodeBlockSeparator
	preserveNewLines := rc.Mattermost.Formatter.PreserveNewLines
	disableMarkdown := rc.Mattermost.Formatter.DisableMarkdown
	disableEmoji := rc.Mattermost.Formatter.DisableEmoji
	customEmoji := rc.Mattermost.Formatter.CustomEmoji

	prefixChar := messageAttachmentCharNonUnicode
	spaceChar := messageAttachmentSpaceNonUnicode
	blockquoteChar := blockquoteCharNonUnicode
	inlineCode := rc.Mattermost.Formatter.MarkdownInlineCode

	if useUnicode {
		prefixChar = messageAttachmentCharUnicode
		spaceChar = messageAttachmentSpaceUnicode
		blockquoteChar = blockquoteCharUnicode
		// Downgrade heavy vertical to light as we're using heavy already
		if strings.ContainsAny(codeBlockPrefix, "┃🮇▎") {
			codeBlockPrefix = strings.Replace(codeBlockPrefix, "┃", "│", 1)
			codeBlockPrefix = strings.Replace(codeBlockPrefix, "🮇", "▕", 1)
			codeBlockPrefix = strings.Replace(codeBlockPrefix, "▎", "▏", 1)
		}
	}

	b.Grow(len(text) + 128)

	prefix := prefixChar + spaceChar

	headerWritten := false
	writeHeader := func() {
		if headerWritten {
			return
		}

		// If the main message builder already has content, add a newline before our preview
		if b.Len() > 0 {
			b.WriteByte('\n')
		}

		b.WriteString(prefix)
		b.WriteString("\x02@")
		b.WriteString(user)
		b.WriteString("\x02 wrote")

		if channel != "" {
			b.WriteString(" in \x1d")
			b.WriteString(channel)
			b.WriteByte('\x1d')
		}

		// Append reply metadata if replies exist
		if replyCount > 0 {
			b.WriteString(" (")
			b.WriteString(strconv.FormatInt(replyCount, 10))

			if replyCount == 1 {
				b.WriteString(" reply")
			} else {
				b.WriteString(" replies")
			}

			if lastReplyAt > 0 {
				b.WriteString(", last at ")
				// Mattermost timestamps are in Unix milliseconds
				t := time.Unix(lastReplyAt/1000, 0)
				b.WriteString(t.Format("2006-01-02 15:04:05"))
			}

			b.WriteByte(')')
		}

		b.WriteByte(':')

		headerWritten = true
	}

	text = strings.TrimRight(text, " \t\r\n")

	if text != "" {
		opts := utils.ProcessMessageOpts{
			DisableEmoji:       disableEmoji,
			CustomEmoji:        customEmoji,
			DisableMarkdown:    disableMarkdown,
			SyntaxHighlighting: syntaxHighlighting,
			CodeBlockPrefix:    codeBlockPrefix,
			CodeBlockSeparator: codeBlockSeparator,
			BlockquoteChar:     blockquoteChar,
			InlineCodeChar:     inlineCode,
			LinkText:           rc.Mattermost.Formatter.MarkdownLinkText,
			LinkURL:            rc.Mattermost.Formatter.MarkdownLinkURL,
			Unicode:            useUnicode,
			PreserveNewLines:   preserveNewLines,
		}

		trimmedBlockquoteChar := strings.TrimSpace(blockquoteChar)
		trimmedCodeBlockPrefix := strings.TrimSpace(codeBlockPrefix)

		var pendingLines []string

		utils.ProcessMessageText(text, opts, func(line string) {
			line = strings.TrimRight(line, " \t\r")
			trimmed := strings.TrimSpace(line)

			// Check for empty or style-only lines
			if trimmed == "" || trimmed == trimmedCodeBlockPrefix || trimmed == trimmedBlockquoteChar {
				pendingLines = append(pendingLines, line)

				return
			}

			writeHeader()

			for _, pending := range pendingLines {
				b.WriteByte('\n')
				b.WriteString(prefix)
				b.WriteString(pending)
			}

			pendingLines = pendingLines[:0]

			// Mirror original behavior: write newline before subsequent lines,
			// avoiding a trailing newline at the very end.
			b.WriteByte('\n')
			b.WriteString(prefix)
			b.WriteString(line)
		})
	}

	if len(attachments) > 0 {
		writeHeader()
		m.parseMessageAttachments(b, attachments, false, text, prefixChar)
		b.WriteString(utils.AttachmentMarkerEnd)
	}
}

type postChannelMeta struct {
	name       string
	isDM       bool
	dmResolved bool
	dmUser     *bridge.UserInfo
}

type postBatchCache struct {
	lastChannelID   string
	lastChannelMeta postChannelMeta
	extraChannels   map[string]*postChannelMeta
	users           map[string]*bridge.UserInfo
}

func (c *postBatchCache) channel(ctx context.Context, m *Mattermost, channelID string) *postChannelMeta {
	if c.lastChannelID != "" && c.lastChannelID == channelID {
		return &c.lastChannelMeta
	}

	if c.extraChannels != nil {
		if meta, ok := c.extraChannels[channelID]; ok {
			return meta
		}
	}

	name := m.GetChannelName(ctx, channelID)
	meta := postChannelMeta{
		name: name,
		isDM: m.mc.IsDMChannelName(name),
	}

	if c.lastChannelID == "" {
		c.lastChannelID = channelID
		c.lastChannelMeta = meta

		return &c.lastChannelMeta
	}

	if c.extraChannels == nil {
		c.extraChannels = make(map[string]*postChannelMeta)
	}

	stored := &meta
	c.extraChannels[channelID] = stored

	return stored
}

func (c *postBatchCache) user(ctx context.Context, m *Mattermost, userID string) *bridge.UserInfo {
	if c.users == nil {
		return m.GetUser(ctx, userID)
	}

	if u, ok := c.users[userID]; ok {
		return u
	}

	u := m.GetUser(ctx, userID)
	c.users[userID] = u

	return u
}

//nolint:gocyclo
func (m *Mattermost) postListToEvents(ctx context.Context, postlist *model.PostList, eventType string, since int64) []*bridge.Event {
	if postlist == nil {
		return nil
	}

	if len(postlist.Order) == 0 {
		return []*bridge.Event{}
	}

	events := make([]*bridge.Event, 0, len(postlist.Order))

	// Enforce strict newest-first sorting before the backwards loop processes it.
	// This fixes the Mattermost API quirk where thread root posts are placed at index 0.
	slices.SortStableFunc(postlist.Order, func(a, b string) int {
		pA := postlist.Posts[a]
		pB := postlist.Posts[b]

		if pA == nil || pB == nil {
			switch {
			case pA != nil:
				return -1
			case pB != nil:
				return 1
			default:
				return 0
			}
		}

		// Sort descending (newest first) so the backwards loop below prints oldest first
		return cmp.Compare(pB.CreateAt, pA.CreateAt)
	})

	var cache postBatchCache
	if len(postlist.Order) > 1 {
		cache.users = make(map[string]*bridge.UserInfo, min(len(postlist.Order), 16))
	}

	// traverse the order in reverse
	for _, v := range slices.Backward(postlist.Order) {
		p := postlist.Posts[v]
		if p == nil {
			continue
		}

		// GetPostsSince will return older messages with reaction
		// changes since LastViewedAt. This will be confusing as
		// the user will think it's a duplicate, or a post out of
		// order. Plus, we don't show reaction changes when
		// relaying messages/logs so let's skip these.
		//
		// See https://github.com/mattermost/mattermost/issues/13846 and https://github.com/anneschuth/claude-threads/pull/66
		if eventType == eventTypeReplay && (p.DeleteAt > p.CreateAt || p.CreateAt <= since) {
			continue
		} else if eventType != "details" && eventType != eventTypeReplay && p.DeleteAt > p.CreateAt {
			continue
		}

		if ev := m.postToEvent(ctx, p, eventType, &cache); ev != nil {
			events = append(events, ev)
		}
	}

	return events
}

const eventTypeReplay = "replay"

//nolint:funlen
func (m *Mattermost) postToEvent(ctx context.Context, p *model.Post, eventType string, cache *postBatchCache) *bridge.Event {
	chMeta := cache.channel(ctx, m, p.ChannelId)
	channelName := chMeta.name
	isDM := chMeta.isDM

	props := p.GetProps()
	botname, override := props["override_username"].(string)

	var user *bridge.UserInfo
	if override && botname != "" && validIRCNickRegExp.MatchString(botname) {
		user = m.createBotUser(botname)
	} else {
		user = cache.user(ctx, m, p.UserId)
	}

	switch p.Type {
	case model.PostTypeAddToTeam, model.PostTypeJoinChannel, model.PostTypeAddToChannel:
		targetUser := user
		if addedUserID, ok := props["addedUserId"].(string); ok {
			targetUser = cache.user(ctx, m, addedUserID)
		}

		return &bridge.Event{
			Type: "channel_add",
			Data: &bridge.ChannelAddEvent{
				Added:     []*bridge.UserInfo{targetUser},
				ChannelID: p.ChannelId,
				Text:      p.Message,
				CreateAt:  p.CreateAt,
			},
		}

	case model.PostTypeRemoveFromTeam, model.PostTypeLeaveChannel, model.PostTypeRemoveFromChannel:
		targetUser := user
		if removedUserID, ok := props["removedUserId"].(string); ok {
			targetUser = cache.user(ctx, m, removedUserID)
		}

		return &bridge.Event{
			Type: "channel_remove",
			Data: &bridge.ChannelRemoveEvent{
				Removed:   []*bridge.UserInfo{targetUser},
				ChannelID: p.ChannelId,
				Text:      p.Message,
				CreateAt:  p.CreateAt,
			},
		}

	case model.PostTypeHeaderChange:
		newHeader, _ := props["new_header"].(string)

		return &bridge.Event{
			Type: "channel_topic",
			Data: &bridge.ChannelTopicEvent{
				ChannelID: p.ChannelId,
				Text:      newHeader,
				UserID:    p.UserId,
			},
		}

	default:
		var files []*bridge.File
		if len(p.FileIds) > 0 {
			files = m.GetFilesInfoFromPost(ctx, p)
		}

		formattedMsg := m.formatMessage(ctx, p, eventType, logger)

		sender := user
		msgID := p.Id
		parentID := p.RootId

		if strings.HasPrefix(p.Type, model.PostSystemMessagePrefix) {
			sender = &bridge.UserInfo{Nick: systemUser}
			msgID = ""
			parentID = ""
		}

		if isDM {
			if !chMeta.dmResolved {
				chMeta.dmUser = m.GetDMUser(ctx, channelName)
				chMeta.dmResolved = true
			}

			receiver := chMeta.dmUser
			if receiver == nil {
				logger.Errorf("dm: couldn't resolve the other user of %q", channelName)
				return nil
			}

			return &bridge.Event{
				Type: "direct_message",
				Data: &bridge.DirectMessageEvent{
					Text:      formattedMsg,
					ChannelID: p.ChannelId,
					Sender:    sender,
					Receiver:  receiver,
					Files:     files,
					MessageID: msgID,
					ParentID:  parentID,
					Event:     eventType,
					CreateAt:  p.CreateAt,
				},
			}
		}

		return &bridge.Event{
			Type: "channel_message",
			Data: &bridge.ChannelMessageEvent{
				Text:      formattedMsg,
				ChannelID: p.ChannelId,
				Sender:    sender,
				Files:     files,
				MessageID: msgID,
				ParentID:  parentID,
				Event:     eventType,
				CreateAt:  p.CreateAt,
			},
		}
	}
}

func getServerVersion(ctx context.Context, cfg *config.Config, cred bridge.Credentials) string {
	rc := cfg.Current()

	proto := "https"
	if rc.Mattermost.Insecure {
		proto = "http"
	}

	// Without a timeout a server that doesn't answer blocks the login forever.
	timeout := time.Duration(rc.ClientTimeout) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, proto+"://"+cred.Server, nil)
	if err != nil {
		logger.Errorf("Failed to get mattermost version: %s", config.RedactLogError(rc.EffectiveRedactMessageLogs().Enabled(), err))
		return ""
	}

	req.Header.Set("User-Agent", config.UserAgent)

	client := http.DefaultClient

	if rc.Mattermost.SkipTLSVerify {
		if base, ok := http.DefaultTransport.(*http.Transport); ok {
			tr := base.Clone()
			defer tr.CloseIdleConnections()

			if tr.TLSClientConfig != nil {
				tr.TLSClientConfig = tr.TLSClientConfig.Clone()
			} else {
				tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
			}

			tr.TLSClientConfig.InsecureSkipVerify = true

			client = &http.Client{Transport: tr}
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		logger.Errorf("Failed to get mattermost version: %s", config.RedactLogError(rc.EffectiveRedactMessageLogs().Enabled(), err))
		return ""
	}
	defer resp.Body.Close()

	return resp.Header.Get("X-Version-Id")
}

const minSupportedMajorVersion = 7

func isSupportedVersion(version string) bool {
	majorStr, _, _ := strings.Cut(version, ".")

	major, err := strconv.Atoi(majorStr)
	if err != nil {
		return false
	}

	return major >= minSupportedMajorVersion
}
