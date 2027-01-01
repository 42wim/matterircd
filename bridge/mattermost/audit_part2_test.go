package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/matterclient"
	"github.com/mattermost/mattermost/server/public/model"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func loadMattermostTestConfig(t *testing.T, toml string) *config.Config {
	t.Helper()

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(toml), 0o600)
	if err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}

	return cfg
}

func writeTestJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")

	err := json.NewEncoder(w).Encode(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func expectTypingFrame(t *testing.T, wsReqs <-chan model.WebSocketRequest, wantChID, wantParentID string) {
	t.Helper()

	select {
	case req := <-wsReqs:
		assert.Equal(t, "user_typing", req.Action)
		assert.Equal(t, wantChID, req.Data["channel_id"])

		if wantParentID != "" {
			assert.Equal(t, wantParentID, req.Data["parent_id"])
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for typing frame for channel %s", wantChID)
	}
}

func TestConnectedStatesAndLifecycleCallbacks(t *testing.T) {
	m, _ := newConnectedMattermost(t, http.NotFoundHandler())
	m.eventChan = make(chan *bridge.Event, 4)
	m.done = make(chan struct{})

	if !m.Connected() {
		t.Fatal("expected Connected() == true for connected test bridge")
	}

	// Pre-login connect is deferred via initialConnectPending instead of invoking callback.
	var connectCalls atomic.Int32

	m.handleWsConnectCallback(t.Context(), func() {
		connectCalls.Add(1)
	})

	assert.Equal(t, int32(0), connectCalls.Load())
	assert.True(t, m.initialConnectPending)

	// Pre-login non-auth disconnect sets preLoginDisconnected and suppresses callback.
	var disconnectCalls atomic.Int32

	m.handleWsDisconnectCallback(func(error) {
		disconnectCalls.Add(1)
	}, errors.New("blip"))

	assert.Equal(t, int32(0), disconnectCalls.Load())
	assert.True(t, m.preLoginDisconnected)
	assert.False(t, m.Connected())

	// Post-login non-auth disconnect clears connected and forwards error.
	m.initialLoginDone.Store(true)
	m.connected.Store(true)

	var gotErr error

	m.handleWsDisconnectCallback(func(err error) {
		disconnectCalls.Add(1)

		gotErr = err
	}, errors.New("socket dropped"))

	assert.Equal(t, int32(1), disconnectCalls.Load())
	assert.False(t, m.Connected())

	if gotErr == nil {
		t.Fatal("expected non-nil disconnect error")
	}

	if errors.Is(gotErr, bridge.ErrRoutineReconnect) {
		t.Fatalf("expected non-routine error, got %v", gotErr)
	}

	// Post-login routine WS close wraps into bridge.ErrRoutineReconnect.
	var routineErr error

	m.connected.Store(true)
	m.handleWsDisconnectCallback(func(err error) {
		routineErr = err
	}, errors.Join(matterclient.ErrRoutineReconnect, errors.New("close 1001")))

	assert.False(t, m.Connected())

	if !errors.Is(routineErr, bridge.ErrRoutineReconnect) || !errors.Is(routineErr, matterclient.ErrRoutineReconnect) {
		t.Fatalf("expected bridge.ErrRoutineReconnect wrapping matterclient.ErrRoutineReconnect, got %v", routineErr)
	}

	// Post-login auth expiry wraps error and deduplicates duplicate notifications.
	var authCalls atomic.Int32

	var authErr error

	onDisc := func(err error) {
		authCalls.Add(1)

		authErr = err
	}

	m.handleWsDisconnectCallback(onDisc, matterclient.ErrAuthExpired)
	m.handleWsDisconnectCallback(onDisc, matterclient.ErrAuthExpired)

	assert.Equal(t, int32(1), authCalls.Load())
	assert.False(t, m.Connected())

	if !errors.Is(authErr, bridge.ErrAuthExpired) {
		t.Fatalf("expected bridge.ErrAuthExpired, got %v", authErr)
	}

	// onUsersLoaded must be suppressed once authExpired is latched.
	m.onUsersLoaded()
	assert.False(t, m.UsersReady())
	assert.Empty(t, m.eventChan)
}

func TestRunOnWsConnectSerializesConcurrentCalls(t *testing.T) {
	m, _ := newConnectedMattermost(t, http.NotFoundHandler())

	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		wg          sync.WaitGroup
	)

	for range 4 {
		wg.Go(func() {
			m.runOnWsConnect(t.Context(), func() {
				cur := inFlight.Add(1)
				if cur > maxInFlight.Load() {
					maxInFlight.Store(cur)
				}

				time.Sleep(15 * time.Millisecond)
				inFlight.Add(-1)
			})
		})
	}

	wg.Wait()

	if maxInFlight.Load() > 1 {
		t.Fatalf("expected serialized onWsConnect, max concurrent=%d", maxInFlight.Load())
	}
}

func TestLogoutNilClientPurgesCachesAndAwaitsWorkers(t *testing.T) {
	// Nil client, nil eventChan, nil ctx must not panic.
	bare := &Mattermost{}

	err := bare.Logout(context.TODO())
	if err != nil {
		t.Fatalf("unexpected error from nil-client Logout: %v", err)
	}

	// Full bridge logout: awaits tracked worker, calls mc.CloseLocal(), purges caches.
	m, _ := newConnectedMattermost(t, http.NotFoundHandler())
	m.eventChan = make(chan *bridge.Event, 4)
	m.done = make(chan struct{})
	m.dmChannelCache, _ = lru.New[string, string](16)
	m.msgParentCache, _ = lru.New[string, CachedPost](16)
	m.msgLastSentCache, _ = lru.New[string, lastSentEntry](16)
	m.lastTypingSent, _ = lru.New[string, int64](16)

	m.dmChannelCache.Add("u2", "dm1")
	m.msgParentCache.Add("p1", CachedPost{RootID: "r1"})
	m.msgLastSentCache.Add("ch1", lastSentEntry{postID: "p1", summary: "hi"})
	m.lastTypingSent.Add("ch1", time.Now().Unix())
	m.lastBannerText = "banner"

	wsCtx, wsCancel := context.WithCancel(t.Context())
	m.wsCtx = wsCtx
	m.wsCancel = wsCancel

	workerDone := make(chan struct{})
	started := make(chan struct{})

	if !m.goTracked(func() {
		close(started)
		<-wsCtx.Done()
		time.Sleep(20 * time.Millisecond)
		close(workerDone)
	}) {
		t.Fatal("expected goTracked to start worker before logout")
	}

	<-started

	err = m.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	// Worker must already be finished when Logout returns.
	select {
	case <-workerDone:
	default:
		t.Fatal("expected Logout to wait for tracked workers before returning")
	}

	if m.Connected() {
		t.Fatal("expected Connected() == false after Logout")
	}

	if m.dmChannelCache.Len() != 0 || m.msgParentCache.Len() != 0 || m.msgLastSentCache.Len() != 0 || m.lastTypingSent.Len() != 0 || m.lastBannerText != "" {
		t.Fatal("expected all bridge caches purged on Logout")
	}

	// Post-logout goTracked and sendEvent must be no-ops.
	if m.goTracked(func() {}) {
		t.Fatal("expected goTracked to refuse after Logout")
	}

	// Drain logout event first, then ensure post-logout sendEvent drops.
	for len(m.eventChan) > 0 {
		<-m.eventChan
	}

	m.sendEvent(&bridge.Event{Type: "channel_message"})

	if len(m.eventChan) != 0 {
		t.Fatal("expected sendEvent suppressed after Logout")
	}
}

func TestSendTypingDMCollisionPreferNicknameCachedPostAndBoundedLRU(t *testing.T) {
	var restCalls atomic.Int32

	mainTeam := &matterclient.Team{ID: "team-main", Team: &model.Team{Id: "team-main", Name: "main"}}
	peer := &model.User{Id: model.NewId(), Username: "robert", Nickname: "rob"}
	nickPeer := &model.User{Id: model.NewId(), Username: "charles", Nickname: "bobby"}
	pubCh := &model.Channel{Id: "ch-pub-robert", TeamId: mainTeam.ID, Type: model.ChannelTypeOpen, Name: "robert"}
	dmCh := &model.Channel{Id: "ch-dm-robert", Type: model.ChannelTypeDirect, Name: model.GetDMNameFromIds(testSelfUserID, peer.Id)}
	nickDMCh := &model.Channel{Id: "ch-dm-charles", Type: model.ChannelTypeDirect, Name: model.GetDMNameFromIds(testSelfUserID, nickPeer.Id)}
	cachedPostID := model.NewId()
	cachedPost := &model.Post{Id: cachedPostID, ChannelId: "ch-thread-only", RootId: "root-post-id", Message: "hello"}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		restCalls.Add(1)

		switch r.URL.Path {
		case "/api/v4/channels/" + pubCh.Id:
			writeTestJSON(w, pubCh)
		case "/api/v4/channels/" + dmCh.Id:
			writeTestJSON(w, dmCh)
		case "/api/v4/channels/" + nickDMCh.Id:
			writeTestJSON(w, nickDMCh)
		case "/api/v4/posts/" + cachedPostID:
			writeTestJSON(w, cachedPost)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	m, wsReqs := newConnectedMattermost(t, handler)
	m.cfg = loadMattermostTestConfig(t, "EnableTyping = true\n[mattermost]\nPreferNickname = true\n")

	m.mc.Team = mainTeam
	m.mc.OtherTeams = map[string]*matterclient.Team{mainTeam.ID: mainTeam}
	m.mc.UpdateUser(peer)
	m.mc.UpdateUser(nickPeer)

	ctx := t.Context()

	// Seed caches via GetChannel / GetPost, then reset REST counter to assert 0 REST calls below.
	assert.NotNil(t, m.mc.GetChannel(ctx, pubCh.Id))
	assert.NotNil(t, m.mc.GetChannel(ctx, dmCh.Id))
	assert.NotNil(t, m.mc.GetChannel(ctx, nickDMCh.Id))

	_, err := m.mc.GetPost(ctx, cachedPostID)
	if err != nil {
		t.Fatalf("failed to seed cached post: %v", err)
	}

	restCalls.Store(0)

	// 1. Bare "robert" must target the DM, NOT the colliding public channel "#robert".
	m.SendTyping(ctx, "robert")
	expectTypingFrame(t, wsReqs, dmCh.Id, "")

	// 2. With PreferNickname = true, bare "bobby" resolves nickPeer's DM via nickname.
	m.SendTyping(ctx, "bobby")
	expectTypingFrame(t, wsReqs, nickDMCh.Id, "")

	// 3. Explicit "#robert" targets the public channel.
	m.SendTyping(ctx, "#robert")
	expectTypingFrame(t, wsReqs, pubCh.Id, "")

	// 4. Cached @@<postID> sends thread typing with RootId and 0 REST calls.
	m.SendTyping(ctx, "@@"+cachedPostID)
	expectTypingFrame(t, wsReqs, "ch-thread-only", "root-post-id")

	// 5. Uncached @@<valid-post-id> makes 0 REST calls and does NOT pollute lastTypingSent.
	uncachedID := model.NewId()
	beforeLen := m.lastTypingSent.Len()
	m.SendTyping(ctx, "@@"+uncachedID)

	assert.Equal(t, int32(0), restCalls.Load())
	assert.Equal(t, beforeLen, m.lastTypingSent.Len())

	// 6. Disconnected bridge drops SendTyping immediately.
	m.connected.Store(false)
	m.lastTypingSent.Purge()
	m.SendTyping(ctx, "#robert")

	select {
	case req := <-wsReqs:
		t.Fatalf("expected no typing frame while disconnected, got %+v", req)
	case <-time.After(50 * time.Millisecond):
	}

	// 7. Bounded LRU caps lastTypingSent at 256 entries.
	m.connected.Store(true)

	now := time.Now().Unix()

	for i := range 300 {
		m.allowTypingSend(model.NewId()+string(rune('a'+i%26)), now)
	}

	assert.LessOrEqual(t, m.lastTypingSent.Len(), 256)
}

func TestHandleTypingEventStrictlyCacheOnly(t *testing.T) {
	var restCalls atomic.Int32

	peer := &model.User{Id: model.NewId(), Username: "peer"}
	dmCh := &model.Channel{
		Id:   "ch-dm",
		Type: model.ChannelTypeDirect,
		Name: model.GetDMNameFromIds(testSelfUserID, peer.Id),
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		restCalls.Add(1)

		if r.URL.Path == "/api/v4/channels/"+dmCh.Id {
			writeTestJSON(w, dmCh)

			return
		}

		w.WriteHeader(http.StatusNotFound)
	})

	m, _ := newConnectedMattermost(t, handler)
	m.cfg = loadMattermostTestConfig(t, "EnableTyping = true\n")
	m.eventChan = make(chan *bridge.Event, 4)
	m.done = make(chan struct{})

	// Cache miss: neither user nor channel cached -> 0 REST calls, 0 events.
	evMiss := model.NewWebSocketEvent(model.WebsocketEventTyping, "", "uncached-ch", "", nil, "")
	evMiss.Add("user_id", "uncached-user")
	m.handleTypingEvent(t.Context(), evMiss, logger)

	if restCalls.Load() != 0 || len(m.eventChan) != 0 {
		t.Fatalf("expected 0 REST calls and 0 events on cache miss, rest=%d events=%d", restCalls.Load(), len(m.eventChan))
	}

	// Cache hit on DM typing: seed cache, reset counter, then assert 0 REST calls.
	m.mc.UpdateUser(peer)

	if m.mc.GetChannel(t.Context(), dmCh.Id) == nil {
		t.Fatal("failed to seed cached DM channel")
	}

	restCalls.Store(0)

	evDM := model.NewWebSocketEvent(model.WebsocketEventTyping, "", "ch-dm", "", nil, "")
	evDM.Add("user_id", peer.Id)
	evDM.Add("parent_id", "root123")
	m.handleTypingEvent(t.Context(), evDM, logger)

	if restCalls.Load() != 0 {
		t.Fatalf("expected 0 REST calls on cached DM typing, got %d", restCalls.Load())
	}

	select {
	case ev := <-m.eventChan:
		te, ok := ev.Data.(*bridge.TypingEvent)
		if !ok {
			t.Fatalf("expected *bridge.TypingEvent, got %T", ev.Data)
		}

		assert.Equal(t, "ch-dm", te.ChannelID)
		assert.Equal(t, "D", te.ChannelType)
		assert.Equal(t, "root123", te.ParentID)
		assert.Equal(t, peer.Id, te.Sender.User)
	default:
		t.Fatal("expected DM typing event emitted from cache")
	}
}

func TestApplyMattermostRuntimeConfigUpdatesClientSettings(t *testing.T) {
	mc := matterclient.New("alice", "pass", "team", "localhost", "")
	ourlog := logrus.New()

	// Default HeavySyncThreshold == 0 falls back to 15m.
	cfg1 := loadMattermostTestConfig(t, "[mattermost]\nForceSyncOnReconnect = true\n")
	applyMattermostRuntimeConfig(ourlog, mc, cfg1.Current())

	mc.RLock()
	force1 := mc.ForceSyncOnReconnect
	cutoff1 := mc.CacheClearCutoff
	mc.RUnlock()

	if !force1 || cutoff1 != 15*time.Minute {
		t.Fatalf("expected ForceSyncOnReconnect=true cutoff=15m, got force=%v cutoff=%v", force1, cutoff1)
	}

	// Explicit reload updates both values.
	cfg2 := loadMattermostTestConfig(t, "[mattermost]\nForceSyncOnReconnect = false\nHeavySyncThreshold = \"5m\"\n")
	applyMattermostRuntimeConfig(ourlog, mc, cfg2.Current())

	mc.RLock()
	force2 := mc.ForceSyncOnReconnect
	cutoff2 := mc.CacheClearCutoff
	mc.RUnlock()

	if force2 || cutoff2 != 5*time.Minute {
		t.Fatalf("expected ForceSyncOnReconnect=false cutoff=5m, got force=%v cutoff=%v", force2, cutoff2)
	}
}

func TestHandleWsActionUserUpdatedJSONStringAndLifecycleGating(t *testing.T) {
	m := newTestMattermost(t)
	m.mc = matterclient.New("", "", "", "", "")
	m.mc.User = &model.User{Id: "me-id", Username: "testuser"}
	m.eventChan = make(chan *bridge.Event, 4)

	evStr := model.NewWebSocketEvent(model.WebsocketEventUserUpdated, "", "", "", nil, "")
	evStr.Add("user", `{"id":"u-json","username":"carol","nickname":"carolyn"}`)

	// Before initialLoginDone -> suppressed.
	m.handleWsActionUserUpdated(evStr, logger)

	if len(m.eventChan) != 0 {
		t.Fatal("expected user_updated suppressed before initialLoginDone")
	}

	// After initialLoginDone -> decodes JSON string, updates cache, and emits event.
	m.initialLoginDone.Store(true)
	m.handleWsActionUserUpdated(evStr, logger)

	select {
	case got := <-m.eventChan:
		ue, ok := got.Data.(*bridge.UserUpdateEvent)
		if !ok {
			t.Fatalf("expected *bridge.UserUpdateEvent, got %T", got.Data)
		}

		assert.Equal(t, "u-json", ue.User.User)
		assert.Equal(t, "carol", ue.User.Username)
		assert.NotNil(t, m.mc.GetCachedUser("u-json"))
	default:
		t.Fatal("expected user_updated event for JSON string payload")
	}

	// Empty user ID payload is ignored.
	evEmpty := model.NewWebSocketEvent(model.WebsocketEventUserUpdated, "", "", "", nil, "")
	evEmpty.Add("user", `{"id":"","username":"ghost"}`)
	m.handleWsActionUserUpdated(evEmpty, logger)

	if len(m.eventChan) != 0 {
		t.Fatal("expected empty-ID user_updated ignored")
	}

	// After loggedOut -> suppressed.
	m.loggedOut.Store(true)
	m.handleWsActionUserUpdated(evStr, logger)

	if len(m.eventChan) != 0 {
		t.Fatal("expected user_updated suppressed after loggedOut")
	}
}

func TestAbortStartupUnblocksSendEventWorker(t *testing.T) {
	m := &Mattermost{
		// Unbuffered eventChan with no reader forces sendEvent to block on <-m.done.
		eventChan: make(chan *bridge.Event),
		done:      make(chan struct{}),
	}

	wsCtx, wsCancel := context.WithCancel(t.Context())
	m.wsCtx = wsCtx
	m.wsCancel = wsCancel

	entered := make(chan struct{})

	if !m.goTracked(func() {
		close(entered)
		m.sendEvent(&bridge.Event{Type: "channel_update"})
	}) {
		t.Fatal("expected tracked worker to start")
	}

	<-entered
	// Give the worker a moment to block inside select { case m.eventChan <- ev: case <-m.done: }.
	time.Sleep(15 * time.Millisecond)

	aborted := make(chan struct{})

	go func() {
		m.abortStartup(wsCancel, nil)
		close(aborted)
	}()

	select {
	case <-aborted:
	case <-time.After(2 * time.Second):
		t.Fatal("abortStartup deadlocked waiting for worker blocked in sendEvent")
	}
}

func TestFinishLoginStartupPreLoginReconnectAndAuthExpiry(t *testing.T) {
	// 1. Pre-login connect -> disconnect -> reconnect restores Connected() == true and runs onWsConnect.
	m, _ := newConnectedMattermost(t, http.NotFoundHandler())
	m.done = make(chan struct{})

	wsCtx, wsCancel := context.WithCancel(t.Context())
	defer wsCancel()

	m.wsCtx = wsCtx
	m.wsCancel = wsCancel

	connectCh := make(chan struct{}, 2)
	onConnect := func() {
		connectCh <- struct{}{}
	}

	m.handleWsConnectCallback(wsCtx, onConnect)
	m.handleWsDisconnectCallback(nil, errors.New("pre-login blip"))
	m.handleWsConnectCallback(wsCtx, onConnect)

	err := m.finishLoginStartup(wsCtx, wsCancel, m.mc, onConnect)
	if err != nil {
		t.Fatalf("unexpected finishLoginStartup error: %v", err)
	}

	assert.True(t, m.Connected())

	select {
	case <-connectCh:
	case <-time.After(time.Second):
		t.Fatal("expected deferred onWsConnect to run after pre-login reconnect")
	}

	// 2. Auth expiry latching before finishLoginStartup aborts workers and returns ErrAuthExpired
	// without invoking onWsDisconnect before New() returns.
	m2, _ := newConnectedMattermost(t, http.NotFoundHandler())
	m2.done = make(chan struct{})

	wsCtx2, wsCancel2 := context.WithCancel(t.Context())
	m2.wsCtx = wsCtx2
	m2.wsCancel = wsCancel2

	quitCh := make(chan struct{})
	m2.quitChan = append(m2.quitChan, quitCh)

	workerDone := make(chan struct{})

	if !m2.goTracked(func() {
		<-quitCh
		close(workerDone)
	}) {
		t.Fatal("expected worker to start")
	}

	var discCalls atomic.Int32

	m2.handleWsDisconnectCallback(func(error) {
		discCalls.Add(1)
	}, matterclient.ErrAuthExpired)

	err = m2.finishLoginStartup(wsCtx2, wsCancel2, m2.mc, nil)
	if !errors.Is(err, bridge.ErrAuthExpired) {
		t.Fatalf("expected bridge.ErrAuthExpired, got %v", err)
	}

	assert.Equal(t, int32(0), discCalls.Load())
	assert.False(t, m2.Connected())

	select {
	case <-workerDone:
	default:
		t.Fatal("expected finishLoginStartup auth-expiry abort to wait for started workers")
	}
}
