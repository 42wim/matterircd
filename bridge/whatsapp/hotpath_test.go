package whatsapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/whatsappclient"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func TestWhatsAppCachedGroupAdminsAndChannelMember(t *testing.T) {
	w := &WhatsApp{
		chanByID: make(map[string]string),
	}

	// Pre-init empty chanByID with nil groupAdmins must report a cache miss.
	member, cached := w.cachedChannelMember("g1@g.us")
	assert.False(t, member)
	assert.False(t, cached)

	// After an empty rebuild, groupAdmins is non-nil so misses are authoritative.
	w.namesMu.Lock()
	w.rebuildChannelNamesLocked(nil)
	w.namesMu.Unlock()

	member, cached = w.cachedChannelMember("g1@g.us")
	assert.False(t, member)
	assert.True(t, cached)

	groups := []*whatsappclient.Group{
		{
			ID:      "g1@g.us",
			Title:   "Ops",
			Members: []string{"alice@s.whatsapp.net", "bob@s.whatsapp.net"},
			Admins:  []string{"alice@s.whatsapp.net"},
		},
		{
			ID:      "g2@g.us",
			Title:   "NoAdmins",
			Members: []string{"bob@s.whatsapp.net"},
		},
	}

	w.namesMu.Lock()
	w.rebuildChannelNamesLocked(groups)
	w.namesMu.Unlock()

	assert.Equal(t, "@", w.ChannelUserPrefix("g1@g.us", "alice@s.whatsapp.net"))
	assert.Empty(t, w.ChannelUserPrefix("g1@g.us", "bob@s.whatsapp.net"))
	assert.Empty(t, w.ChannelUserPrefix("g2@g.us", "bob@s.whatsapp.net"))
	assert.True(t, w.IsChannelMember("g1@g.us"))
	assert.True(t, w.IsChannelMember("g2@g.us"))
	assert.False(t, w.IsChannelMember("unknown@g.us"))
}

func TestWhatsAppFormatOutboundMessageFastPathAndMarkdown(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	w := &WhatsApp{cfg: cfg}

	out, mentions := w.formatOutboundMessage("plain text message", "g1@g.us", true)
	assert.Equal(t, "plain text message", out)
	assert.Nil(t, mentions)

	out, mentions = w.formatOutboundMessage("hello **bold** and ~~strike~~", "g1@g.us", true)
	assert.Equal(t, "hello *bold* and ~strike~", out)
	assert.Nil(t, mentions)
}

func BenchmarkFormatOutboundMessagePlain(b *testing.B) {
	cfgPath := filepath.Join(b.TempDir(), "matterircd.toml")

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("bench", pflag.ContinueOnError))
	if err != nil {
		b.Fatal(err)
	}

	w := &WhatsApp{cfg: cfg}

	const text = "Sounds good, see you at 3pm tomorrow!"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_, _ = w.formatOutboundMessage(text, "120363000000@g.us", true)
	}
}

func TestWhatsAppQuoteCrossConvGuardReconnectAndNilList(t *testing.T) {
	initLogger(&config.RuntimeConfig{})

	metaCache, _ := lru.New[string, msgMeta](16)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	w := &WhatsApp{
		ctx:            ctx,
		cancel:         cancel,
		done:           make(chan struct{}),
		eventChan:      make(chan *bridge.Event, 8),
		msgMetaCache:   metaCache,
		chanByID:       make(map[string]string),
		idByChan:       make(map[string]string),
		nickByJID:      make(map[string]string),
		jidByNick:      make(map[string]string),
		groupSnapshots: make(map[string]*whatsappclient.Group),
	}

	// List with nil client must return an empty map without panicking.
	listed, err := w.List(ctx)
	if err != nil {
		t.Fatalf("List(nil wc) returned unexpected error: %v", err)
	}

	assert.Empty(t, listed)

	// Cross-conversation quotes and GetPost must be rejected.
	postID := encodeWhatsAppID("dm-secret@s.whatsapp.net", "WA_SECRET_1")
	metaCache.Add(postID, msgMeta{
		convID:    "dm-secret@s.whatsapp.net",
		waMsgID:   "WA_SECRET_1",
		authorJID: "dm-secret@s.whatsapp.net",
	})

	_, err = w.buildQuote("group-a@g.us", postID)
	if err == nil || !strings.Contains(err.Error(), "does not belong to this conversation") {
		t.Fatalf("expected cross-conversation quote error, got %v", err)
	}

	q, err := w.buildQuote("dm-secret@s.whatsapp.net", postID)
	if err != nil {
		t.Fatalf("same-conversation buildQuote failed: %v", err)
	}

	assert.Equal(t, "WA_SECRET_1", q.ID)

	_, err = w.GetPost(ctx, "group-a@g.us", postID)
	if err == nil || !strings.Contains(err.Error(), "does not belong to this conversation") {
		t.Fatalf("expected cross-conversation GetPost error, got %v", err)
	}

	qp, err := w.GetPost(ctx, "dm-secret@s.whatsapp.net", postID)
	if err != nil {
		t.Fatalf("same-conversation GetPost failed: %v", err)
	}

	assert.Equal(t, postID, qp.ID)

	// Initial EventConnected sets connected=true without requiring RefreshGroups,
	// EventDisconnected clears connected and arms reconnectRefreshGroups.
	w.dispatchClientMessage(&whatsappclient.Message{Type: whatsappclient.EventConnected})
	assert.True(t, w.connected.Load())
	assert.False(t, w.reconnectRefreshGroups.Load())

	w.dispatchClientMessage(&whatsappclient.Message{Type: whatsappclient.EventDisconnected})
	assert.False(t, w.connected.Load())
	assert.True(t, w.reconnectRefreshGroups.Load())
	assert.True(t, w.reconnectSyncNeeded.Load())

	// After context cancellation, EventConnected must not flip connected back to true.
	cancel()
	w.dispatchClientMessage(&whatsappclient.Message{Type: whatsappclient.EventConnected})
	assert.False(t, w.connected.Load())

	// Self-removal from a group must evict it from whatsappclient's UsersCache as well.
	wc := whatsappclient.New(whatsappclient.Credentials{})
	wc.User = &whatsappclient.User{JID: "me@s.whatsapp.net"}
	wc.Users.SetGroup(&whatsappclient.Group{
		ID:      "g-left@g.us",
		Title:   "Departed",
		Members: []string{"me@s.whatsapp.net", "alice@s.whatsapp.net"},
	})
	w.wc = wc
	w.groupSnapshots["g-left@g.us"] = &whatsappclient.Group{ID: "g-left@g.us", Title: "Departed"}
	w.rebuildNames()
	assert.True(t, w.IsChannelMember("g-left@g.us"))

	evicted := w.evictGroupIfRemoved(&whatsappclient.Group{
		ID:      "g-left@g.us",
		Title:   "Departed",
		Members: []string{"alice@s.whatsapp.net"},
	}, nil)
	assert.True(t, evicted)
	assert.Nil(t, wc.GetGroup("g-left@g.us"))
	assert.False(t, w.IsChannelMember("g-left@g.us"))
}

func newTestWhatsApp(t *testing.T, tomlCfg ...string) (*WhatsApp, *whatsappclient.Client) {
	t.Helper()
	initLogger(&config.RuntimeConfig{})

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")
	if len(tomlCfg) > 0 && tomlCfg[0] != "" {
		err := os.WriteFile(cfgPath, []byte(tomlCfg[0]), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	wc := whatsappclient.New(whatsappclient.Credentials{})
	wc.User = &whatsappclient.User{JID: "me@s.whatsapp.net", ContactName: "Me", Me: true}
	wc.CacheUser(wc.User)

	metaCache, _ := lru.New[string, msgMeta](64)
	lastSent, _ := lru.New[string, lastSentEntry](16)

	w := &WhatsApp{
		wc:               wc,
		cfg:              cfg,
		ctx:              ctx,
		cancel:           cancel,
		done:             make(chan struct{}),
		eventChan:        make(chan *bridge.Event, 32),
		msgMetaCache:     metaCache,
		msgLastSentCache: lastSent,
		history:          newHistoryStore(50),
		lastTyping:       make(map[string]time.Time),
		chanByID:         make(map[string]string),
		idByChan:         make(map[string]string),
		nickByJID:        make(map[string]string),
		jidByNick:        make(map[string]string),
		realByJID:        make(map[string]string),
		identByJID:       make(map[string]string),
		fallbackNicks:    make(map[string]string),
		groupSnapshots:   make(map[string]*whatsappclient.Group),
	}

	return w, wc
}

func drainBridgeEvents(ch <-chan *bridge.Event) []*bridge.Event {
	var out []*bridge.Event

	for {
		select {
		case ev := <-ch:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func TestWhatsAppUserUpdateOnContactUpdateAndFallbackPromotion(t *testing.T) {
	w, wc := newTestWhatsApp(t)

	// Stub lookup for unknown JID records fallback nick; unseen contacts must not flood.
	stub := w.GetUser(w.ctx, "15550000001@s.whatsapp.net")
	assert.Equal(t, "wa-15550000001", stub.Nick)

	wc.CacheUser(&whatsappclient.User{JID: "15550000002@s.whatsapp.net", ContactName: "Bob"})
	w.rebuildNames()
	w.initialLoginDone.Store(true)

	// Initial rebuild before login completion must not emit user_updated.
	assert.Empty(t, drainBridgeEvents(w.eventChan))

	// Contact update adds previously-stubbed Alice and unseen Carol.
	wc.CacheUser(&whatsappclient.User{JID: "15550000001@s.whatsapp.net", ContactName: "Alice"})
	wc.CacheUser(&whatsappclient.User{JID: "15550000003@s.whatsapp.net", ContactName: "Carol"})
	w.dispatchClientMessage(&whatsappclient.Message{Type: whatsappclient.EventContactUpdate})

	evs := drainBridgeEvents(w.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 user_updated event for promoted stub only, got %d", len(evs))
	}

	assert.Equal(t, "user_updated", evs[0].Type)

	upd, ok := evs[0].Data.(*bridge.UserUpdateEvent)
	if !ok {
		t.Fatalf("expected *bridge.UserUpdateEvent, got %T", evs[0].Data)
	}

	assert.Equal(t, "alice", upd.User.Nick)
	assert.Equal(t, "15550000001@s.whatsapp.net", upd.User.User)

	// No-op contact update emits nothing.
	w.dispatchClientMessage(&whatsappclient.Message{Type: whatsappclient.EventContactUpdate})
	assert.Empty(t, drainBridgeEvents(w.eventChan))

	// Changing nick or push name emits user_updated.
	wc.CacheUser(&whatsappclient.User{JID: "15550000002@s.whatsapp.net", ContactName: "Bobby", PushName: "Robert"})
	w.dispatchClientMessage(&whatsappclient.Message{Type: whatsappclient.EventContactUpdate})

	evs = drainBridgeEvents(w.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 user_updated event for renamed Bob, got %d", len(evs))
	}

	upd, ok = evs[0].Data.(*bridge.UserUpdateEvent)
	if !ok {
		t.Fatalf("expected *bridge.UserUpdateEvent, got %T", evs[0].Data)
	}

	assert.Equal(t, "bobby", upd.User.Nick)
}

func TestWhatsAppReconnectCallbacksGatingAndAuthExpired(t *testing.T) {
	w, wc := newTestWhatsApp(t, "[whatsapp]\nForceSyncOnReconnect = true\n")

	var (
		connectCalls    atomic.Int32
		disconnectCalls atomic.Int32
		lastDisconnect  atomic.Pointer[error]
	)

	onConnect := func() { connectCalls.Add(1) }
	onDisconnect := func(err error) {
		disconnectCalls.Add(1)
		lastDisconnect.Store(&err)
	}
	w.onWsDisconnect = onDisconnect

	// Before initialLoginDone, connect and transient disconnect callbacks must be suppressed.
	w.handleWsConnect(wc, onConnect)
	w.handleWsDisconnect(errors.New("transient"), onDisconnect)
	assert.Equal(t, int32(0), connectCalls.Load())
	assert.Equal(t, int32(0), disconnectCalls.Load())
	assert.True(t, w.reconnectSyncNeeded.Load())
	assert.True(t, w.reconnectRefreshGroups.Load())

	// Enable login done and seed contact to verify reconnect nick rebuild + callback.
	wc.CacheUser(&whatsappclient.User{JID: "15550000009@s.whatsapp.net", ContactName: "OldNick"})
	w.rebuildNames()
	w.initialLoginDone.Store(true)

	wc.CacheUser(&whatsappclient.User{JID: "15550000009@s.whatsapp.net", ContactName: "NewNick"})
	w.handleWsConnect(wc, onConnect)
	assert.Equal(t, int32(1), connectCalls.Load())

	evs := drainBridgeEvents(w.eventChan)
	if len(evs) != 1 || evs[0].Type != "user_updated" {
		t.Fatalf("expected user_updated on reconnect sync, got %+v", evs)
	}

	// Auth expiration notifies once with bridge.ErrAuthExpired.
	w.handleWsDisconnect(whatsappclient.ErrAuthExpired, onDisconnect)
	w.handleWsDisconnect(whatsappclient.ErrClientOutdated, onDisconnect)
	assert.Equal(t, int32(1), disconnectCalls.Load())
	assert.True(t, w.authExpired.Load())

	gotErr := lastDisconnect.Load()
	if gotErr == nil || !errors.Is(*gotErr, bridge.ErrAuthExpired) {
		t.Fatalf("expected wrapped auth expired error, got %v", gotErr)
	}

	// Once authExpired, OnConnect must not fire.
	w.handleWsConnect(wc, onConnect)
	assert.Equal(t, int32(1), connectCalls.Load())
}

func TestWhatsAppLogoutWaitsForWorkersEmitsEventAndPurgesCaches(t *testing.T) {
	w, _ := newTestWhatsApp(t)
	w.connected.Store(true)
	w.initialLoginDone.Store(true)

	var (
		reloadUnregistered atomic.Bool
		workerExited       atomic.Bool
	)

	w.unregisterReloadHook = func() { reloadUnregistered.Store(true) }

	// Seed every in-memory cache so Logout cache purging is verified.
	w.msgMetaCache.Add("k1", msgMeta{convID: "c1", waMsgID: "m1"})
	w.msgLastSentCache.Add("m1", lastSentEntry{text: "hello"})
	w.history.add("c1", historyEntry{
		event:    &bridge.Event{Type: eventChannelMessage, Data: &bridge.ChannelMessageEvent{ChannelID: "c1", Text: "hi"}},
		msgID:    "m1",
		text:     "hi",
		createAt: 1000,
	})
	w.namesMu.Lock()
	w.chanByID["g1@g.us"] = "ops"
	w.idByChan["ops"] = "g1@g.us"
	w.nickByJID["u1@s.whatsapp.net"] = "alice"
	w.jidByNick["alice"] = "u1@s.whatsapp.net"
	w.realByJID["u1@s.whatsapp.net"] = "Alice"
	w.identByJID["u1@s.whatsapp.net"] = "12345"
	w.fallbackNicks["u2@s.whatsapp.net"] = "wa-u2"
	w.groupAdmins = map[string]map[string]struct{}{"g1@g.us": {"u1@s.whatsapp.net": {}}}
	w.groupSnapshots["g1@g.us"] = &whatsappclient.Group{ID: "g1@g.us", Title: "Ops"}
	w.namesMu.Unlock()

	w.typingMu.Lock()
	w.lastTyping["c1"] = time.Now()
	w.typingMu.Unlock()

	started := make(chan struct{})
	ok := w.goTracked(func() {
		close(started)
		<-w.ctx.Done()
		time.Sleep(15 * time.Millisecond)
		workerExited.Store(true)
	})
	assert.True(t, ok)

	<-started

	err := w.Logout(context.Background())
	if err != nil {
		t.Fatalf("Logout returned unexpected error: %v", err)
	}

	assert.True(t, workerExited.Load(), "Logout must wait for tracked workers before returning")
	assert.True(t, reloadUnregistered.Load(), "Logout must unregister reload hook")
	assert.False(t, w.Connected())
	assert.False(t, w.goTracked(func() {}), "goTracked must reject new work after Logout")

	evs := drainBridgeEvents(w.eventChan)
	if len(evs) != 1 || evs[0].Type != "logout" {
		t.Fatalf("expected single logout event, got %+v", evs)
	}

	assert.Equal(t, 0, w.msgMetaCache.Len())
	assert.Equal(t, 0, w.msgLastSentCache.Len())
	assert.Empty(t, w.history.getRecent("c1", 10))
	assert.Empty(t, w.chanByID)
	assert.Empty(t, w.idByChan)
	assert.Empty(t, w.nickByJID)
	assert.Empty(t, w.jidByNick)
	assert.Empty(t, w.realByJID)
	assert.Empty(t, w.identByJID)
	assert.Empty(t, w.fallbackNicks)
	assert.Empty(t, w.groupAdmins)
	assert.Empty(t, w.groupSnapshots)
	assert.Empty(t, w.lastTyping)
}

func TestWhatsAppUpdateChannelsPrunesSnapshotsAndPartAvoidsDuplicateRemove(t *testing.T) {
	w, wc := newTestWhatsApp(t)
	w.initialLoginDone.Store(true)

	g1 := &whatsappclient.Group{ID: "g1@g.us", Title: "Active", Members: []string{"me@s.whatsapp.net", "alice@s.whatsapp.net"}}
	g2 := &whatsappclient.Group{ID: "g2@g.us", Title: "Stale", Members: []string{"me@s.whatsapp.net"}}

	wc.Users.SetGroup(g1)
	wc.Users.SetGroup(g2)
	w.snapshotAllGroups()
	assert.Len(t, w.groupSnapshots, 2)

	// Removing g2 from client cache and calling snapshotAllGroups must prune g2 from groupSnapshots.
	wc.RemoveGroup("g2@g.us")
	w.snapshotAllGroups()
	assert.Len(t, w.groupSnapshots, 1)
	assert.Contains(t, w.groupSnapshots, "g1@g.us")
	assert.NotContains(t, w.groupSnapshots, "g2@g.us")

	// UpdateChannels reconciles via RefreshGroups -> EventGroupUpdate without clobbering groupSnapshots,
	// so a subsequent removal event still emits channel_remove for g1.
	err := w.UpdateChannels(w.ctx)
	if err != nil {
		t.Fatalf("UpdateChannels failed: %v", err)
	}

	assert.Contains(t, w.groupSnapshots, "g1@g.us")

	// When Part fails (LeaveGroup errors because not logged in), groupSnapshots[g1] must be restored.
	err = w.Part(w.ctx, "g1@g.us")
	if err == nil {
		t.Fatal("expected Part to fail when whatsmeow client is not logged in")
	}

	assert.Contains(t, w.groupSnapshots, "g1@g.us")

	// Simulate Part having removed groupSnapshots[g1] before an EventGroupUpdate with me absent arrives:
	// handleGroupUpdate must evict g1 without emitting duplicate channel_remove or spurious channel_add.
	w.namesMu.Lock()
	delete(w.groupSnapshots, "g1@g.us")
	w.namesMu.Unlock()

	w.dispatchClientMessage(&whatsappclient.Message{
		Type:   whatsappclient.EventGroupUpdate,
		ConvID: "g1@g.us",
		Group: &whatsappclient.Group{
			ID:      "g1@g.us",
			Title:   "Active",
			Members: []string{"alice@s.whatsapp.net"},
		},
	})

	assert.Empty(t, drainBridgeEvents(w.eventChan))
	assert.Nil(t, wc.GetGroup("g1@g.us"))
	assert.NotContains(t, w.groupSnapshots, "g1@g.us")
}

func TestWhatsAppDMChannelDisambiguationAndReplayHidesHistory(t *testing.T) {
	w, wc := newTestWhatsApp(t)

	alice := &whatsappclient.User{JID: "alice@s.whatsapp.net", ContactName: "Alice"}
	bob := &whatsappclient.User{JID: "bob@s.whatsapp.net", ContactName: "Bob"}

	wc.CacheUser(alice)
	wc.CacheUser(bob)
	wc.Users.SetGroup(&whatsappclient.Group{
		ID:      "g-alice@g.us",
		Title:   "Alice",
		Members: []string{"me@s.whatsapp.net", "alice@s.whatsapp.net"},
	})
	w.rebuildNames()

	// Explicit #group never falls through to user DM.
	assert.Equal(t, "g-alice@g.us", w.GetChannelID(w.ctx, "#alice", ""))
	assert.Empty(t, w.GetChannelID(w.ctx, "#bob", ""))

	// Raw JIDs (including Note-to-Self) resolve unambiguously to the user/group JID.
	assert.Equal(t, "g-alice@g.us", w.GetChannelID(w.ctx, "g-alice@g.us", ""))
	assert.Equal(t, "alice@s.whatsapp.net", w.GetChannelID(w.ctx, "alice@s.whatsapp.net", ""))
	assert.Equal(t, "me@s.whatsapp.net", w.GetChannelID(w.ctx, "me@s.whatsapp.net", ""))

	// Bare names preserve group lookup (e.g. stripped-# callers) and user nick lookup when no group exists.
	assert.Equal(t, "g-alice@g.us", w.GetChannelID(w.ctx, "alice", ""))
	assert.Equal(t, "bob@s.whatsapp.net", w.GetChannelID(w.ctx, "bob", ""))

	// IsDMChannelName disambiguates #channels, group JIDs, user JIDs, Note-to-Self, and bare names.
	assert.False(t, w.IsDMChannelName("#alice"))
	assert.False(t, w.IsDMChannelName("#bob"))
	assert.False(t, w.IsDMChannelName("g-alice@g.us"))
	assert.False(t, w.IsDMChannelName("alice"))
	assert.True(t, w.IsDMChannelName("alice@s.whatsapp.net"))
	assert.True(t, w.IsDMChannelName("me@s.whatsapp.net"))
	assert.True(t, w.IsDMChannelName("bob"))

	// E2EE WhatsApp has no server-side history API.
	assert.True(t, w.ReplayHidesHistory("g-alice@g.us"))
}

func TestWhatsAppMembershipEventCreateAtPopulated(t *testing.T) {
	w, wc := newTestWhatsApp(t)
	w.initialLoginDone.Store(true)

	wc.CacheUser(&whatsappclient.User{JID: "alice@s.whatsapp.net", ContactName: "Alice"})
	wc.CacheUser(&whatsappclient.User{JID: "bob@s.whatsapp.net", ContactName: "Bob"})

	g := &whatsappclient.Group{
		ID:          "g1@g.us",
		Title:       "Team",
		Description: "ops topic",
		Members:     []string{"me@s.whatsapp.net", "alice@s.whatsapp.net"},
	}
	wc.Users.SetGroup(g)
	w.snapshotAllGroups()
	w.rebuildNames()

	// Add bob, remove alice, and rename title (with a description) -> membership diff
	// ChannelAddEvent/ChannelRemoveEvent must have CreateAt > 0, and rename must NOT
	// re-emit ChannelAddEvent/ChannelTopicEvent (which would force-join parted groups).
	updated := &whatsappclient.Group{
		ID:          "g1@g.us",
		Title:       "Team Renamed",
		Description: "ops topic",
		Members:     []string{"me@s.whatsapp.net", "bob@s.whatsapp.net"},
	}
	wc.Users.SetGroup(updated)

	w.dispatchClientMessage(&whatsappclient.Message{
		Type:   whatsappclient.EventGroupUpdate,
		ConvID: "g1@g.us",
		UserID: "me@s.whatsapp.net",
		Group:  updated,
	})

	evs := drainBridgeEvents(w.eventChan)

	var addCount, removeCount, topicCount int

	for _, ev := range evs {
		switch d := ev.Data.(type) {
		case *bridge.ChannelAddEvent:
			addCount++

			assert.Positive(t, d.CreateAt)
		case *bridge.ChannelRemoveEvent:
			removeCount++

			assert.Positive(t, d.CreateAt)
		case *bridge.ChannelTopicEvent:
			topicCount++
		}
	}

	assert.Equal(t, 1, addCount, "expected only membership-diff add (no rename rehydration add)")
	assert.Equal(t, 1, removeCount, "expected membership-diff remove")
	assert.Equal(t, 0, topicCount, "rename must not emit ChannelTopicEvent")
}

func TestWhatsAppPreLoginAuthExpiredClientOutdatedAndPostLogoutSuppression(t *testing.T) {
	t.Run("pre-initialLoginDone auth expiration preserves error and notifies once published", func(t *testing.T) {
		w, _ := newTestWhatsApp(t)

		var (
			disconnectCalls atomic.Int32
			lastErr         atomic.Pointer[error]
		)

		w.onWsDisconnect = func(err error) {
			disconnectCalls.Add(1)
			lastErr.Store(&err)
		}

		// Fatal disconnect before initialLoginDone stores the cause without calling onWsDisconnect yet.
		w.dispatchClientMessage(&whatsappclient.Message{
			Type: whatsappclient.EventDisconnected,
			Err:  whatsappclient.ErrAuthExpired,
		})
		assert.True(t, w.authExpired.Load())
		assert.Equal(t, int32(0), disconnectCalls.Load())

		if !errors.Is(w.storedAuthExpiredErr(), whatsappclient.ErrAuthExpired) {
			t.Fatalf("expected stored ErrAuthExpired, got %v", w.storedAuthExpiredErr())
		}

		// Once New() finishes and re-checks authExpired, notifyAuthExpired surfaces the stored error once.
		w.initialLoginDone.Store(true)
		w.notifyAuthExpired(w.storedAuthExpiredErr())
		w.notifyAuthExpired(w.storedAuthExpiredErr())
		assert.Equal(t, int32(1), disconnectCalls.Load())

		got := lastErr.Load()
		if got == nil || !errors.Is(*got, bridge.ErrAuthExpired) || !errors.Is(*got, whatsappclient.ErrAuthExpired) {
			t.Fatalf("expected wrapped ErrAuthExpired, got %v", got)
		}
	})

	t.Run("EventClientOutdated emits banner_change and wrapped ErrClientOutdated", func(t *testing.T) {
		w, _ := newTestWhatsApp(t)
		w.initialLoginDone.Store(true)

		var lastErr atomic.Pointer[error]

		w.onWsDisconnect = func(err error) { lastErr.Store(&err) }

		w.dispatchClientMessage(&whatsappclient.Message{
			Type: whatsappclient.EventClientOutdated,
			Err:  whatsappclient.ErrClientOutdated,
		})

		evs := drainBridgeEvents(w.eventChan)
		if len(evs) != 1 || evs[0].Type != "banner_change" {
			t.Fatalf("expected single banner_change event, got %+v", evs)
		}

		got := lastErr.Load()
		if got == nil || !errors.Is(*got, bridge.ErrAuthExpired) || !errors.Is(*got, whatsappclient.ErrClientOutdated) {
			t.Fatalf("expected wrapped ErrClientOutdated, got %v", got)
		}
	})

	t.Run("ForceSyncOnReconnect false and post-Logout callback suppression", func(t *testing.T) {
		w, wc := newTestWhatsApp(t)
		w.initialLoginDone.Store(true)
		w.reconnectSyncNeeded.Store(true)

		var (
			connectCalls    atomic.Int32
			disconnectCalls atomic.Int32
		)

		onConnect := func() { connectCalls.Add(1) }
		onDisconnect := func(_ error) { disconnectCalls.Add(1) }
		w.onWsDisconnect = onDisconnect

		// ForceSyncOnReconnect defaults to false: clears reconnectSyncNeeded and still fires onWsConnect.
		wc.CacheUser(&whatsappclient.User{JID: "15550000010@s.whatsapp.net", ContactName: "Nick1"})
		w.rebuildNames()
		wc.CacheUser(&whatsappclient.User{JID: "15550000010@s.whatsapp.net", ContactName: "Nick2"})

		w.handleWsConnect(wc, onConnect)
		assert.False(t, w.reconnectSyncNeeded.Load())
		assert.Equal(t, int32(1), connectCalls.Load())
		assert.Empty(t, drainBridgeEvents(w.eventChan))

		// After Logout, connect/disconnect callbacks and contact updates must be suppressed.
		err := w.Logout(context.Background())
		if err != nil {
			t.Fatalf("Logout failed: %v", err)
		}

		_ = drainBridgeEvents(w.eventChan)

		w.handleWsConnect(wc, onConnect)
		w.handleWsDisconnect(errors.New("late disconnect"), onDisconnect)
		w.dispatchClientMessage(&whatsappclient.Message{Type: whatsappclient.EventContactUpdate})

		assert.Equal(t, int32(1), connectCalls.Load())
		assert.Equal(t, int32(0), disconnectCalls.Load())
		assert.Empty(t, drainBridgeEvents(w.eventChan))
	})
}

func TestWhatsAppEditDeleteParentIDAndCacheEviction(t *testing.T) {
	w, wc := newTestWhatsApp(t)
	w.initialLoginDone.Store(true)

	const convID = "g1@g.us"

	parentID := encodeWhatsAppID(convID, "WA_PARENT")
	replyPost := &whatsappclient.ChatMessage{
		ID:        "WA_REPLY",
		ConvID:    convID,
		IsGroup:   true,
		SenderJID: "me@s.whatsapp.net",
		Timestamp: time.Now().UnixMilli(),
	}

	replyID := w.recordSentMessage(replyPost, convID, true, "initial reply", parentID)
	meta, ok := w.resolvePostMeta(replyID)
	assert.True(t, ok)

	// Local edit must preserve ParentID on emitted live event and update msgLastSentCache.
	w.updateLocalHistory(meta, "edited reply", eventPostEdited)

	evs := drainBridgeEvents(w.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 live edit event, got %d", len(evs))
	}

	chEv, ok := evs[0].Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected *bridge.ChannelMessageEvent, got %T", evs[0].Data)
	}

	assert.Equal(t, parentID, chEv.ParentID)
	assert.Equal(t, []string{"[@@" + replyID + "] edited reply"}, w.GetLastSentMsgs())

	// Local delete must preserve ParentID on emitted live event, show cached summary, and evict both caches.
	w.updateLocalHistory(meta, "", eventPostDeleted)

	evs = drainBridgeEvents(w.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 live delete event, got %d", len(evs))
	}

	chEv, ok = evs[0].Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected *bridge.ChannelMessageEvent, got %T", evs[0].Data)
	}

	assert.Equal(t, parentID, chEv.ParentID)
	assert.Equal(t, "edited reply \x1d(deleted)\x1d", chEv.Text)
	assert.False(t, w.msgMetaCache.Contains(replyID))
	assert.Empty(t, w.GetLastSentMsgs())

	// Inbound EventPostDeleted must not mutate caller's ChatMessage, must preserve ParentID,
	// and must evict (never re-add) deleted message IDs from caches.
	wc.CacheUser(&whatsappclient.User{JID: "alice@s.whatsapp.net", ContactName: "Alice"})

	origPost := &whatsappclient.ChatMessage{
		ID:        "WA_INBOUND",
		ConvID:    convID,
		IsGroup:   true,
		SenderJID: "alice@s.whatsapp.net",
		Text:      "inbound reply",
		Timestamp: time.Now().UnixMilli(),
		Quote:     &whatsappclient.Quote{ID: "WA_PARENT", AuthorJID: "me@s.whatsapp.net"},
	}
	w.dispatchClientMessage(&whatsappclient.Message{Type: whatsappclient.EventPosted, Post: origPost})
	_ = drainBridgeEvents(w.eventChan)

	inboundID := encodeWhatsAppID(convID, "WA_INBOUND")
	assert.True(t, w.msgMetaCache.Contains(inboundID))

	delPost := &whatsappclient.ChatMessage{
		ID:              "WA_DEL_EVT",
		TargetID:        "WA_INBOUND",
		TargetAuthorJID: "alice@s.whatsapp.net",
		ConvID:          convID,
		IsGroup:         true,
		SenderJID:       "alice@s.whatsapp.net",
		Text:            "original caller text",
		Timestamp:       time.Now().UnixMilli(),
	}
	w.dispatchClientMessage(&whatsappclient.Message{Type: whatsappclient.EventPostDeleted, Post: delPost})

	assert.Equal(t, "original caller text", delPost.Text, "handlePostDeleted must not mutate caller's ChatMessage")
	assert.False(t, w.msgMetaCache.Contains(inboundID), "handlePostDeleted must evict deleted ID rather than re-caching it")

	evs = drainBridgeEvents(w.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 inbound delete event, got %d", len(evs))
	}

	chEv, ok = evs[0].Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected *bridge.ChannelMessageEvent, got %T", evs[0].Data)
	}

	assert.Equal(t, parentID, chEv.ParentID)
}

func TestWhatsAppGetPostBuildQuoteHistoryFallbackAndTTL(t *testing.T) {
	w, wc := newTestWhatsApp(t)
	wc.CacheUser(&whatsappclient.User{JID: "alice@s.whatsapp.net", ContactName: "Alice"})

	const convID = "g1@g.us"

	// Message absent from wc.msgCache but present in w.history must still resolve in GetPost and buildQuote.
	msgID := encodeWhatsAppID(convID, "WA_HIST_ONLY")
	w.msgMetaCache.Add(msgID, msgMeta{
		convID:  convID,
		waMsgID: "WA_HIST_ONLY",
		isGroup: true,
	})
	w.history.add(convID, historyEntry{
		event: &bridge.Event{
			Type: eventChannelMessage,
			Data: &bridge.ChannelMessageEvent{ChannelID: convID, MessageID: msgID, Text: "from history"},
		},
		msgID:     msgID,
		text:      "from history",
		authorJID: "alice@s.whatsapp.net",
		createAt:  time.Now().UnixMilli(),
	})

	qp, err := w.GetPost(w.ctx, convID, msgID)
	if err != nil {
		t.Fatalf("GetPost history fallback failed: %v", err)
	}

	assert.Equal(t, "from history", qp.Text)

	if qp.Author == nil || qp.Author.User != "alice@s.whatsapp.net" {
		t.Fatalf("expected author alice from history fallback, got %+v", qp.Author)
	}

	q, err := w.buildQuote(convID, msgID)
	if err != nil {
		t.Fatalf("buildQuote history fallback failed: %v", err)
	}

	assert.Equal(t, "from history", q.Text)
	assert.Equal(t, "alice@s.whatsapp.net", q.AuthorJID)

	// Expired disappearing message must be evicted from msgLastSentCache and rejected by GetPost/buildQuote.
	expiredID := w.recordSentMessage(&whatsappclient.ChatMessage{
		ID:               "WA_EXPIRED",
		ConvID:           convID,
		IsGroup:          true,
		SenderJID:        "me@s.whatsapp.net",
		Timestamp:        time.Now().Add(-10 * time.Second).UnixMilli(),
		ExpiresInSeconds: 1,
	}, convID, true, "secret ephemeral", "")

	assert.Empty(t, w.GetLastSentMsgs())
	assert.False(t, w.msgLastSentCache.Contains(expiredID))

	_, err = w.GetPost(w.ctx, convID, expiredID)
	if err == nil {
		t.Fatal("expected GetPost to reject expired disappearing message")
	}

	_, err = w.buildQuote(convID, expiredID)
	if err == nil {
		t.Fatal("expected buildQuote to reject expired disappearing message")
	}

	// Non-expired disappearing message remains visible across caches and preserves TTL on edits.
	liveID := w.recordSentMessage(&whatsappclient.ChatMessage{
		ID:               "WA_LIVE_TTL",
		ConvID:           convID,
		IsGroup:          true,
		SenderJID:        "me@s.whatsapp.net",
		Timestamp:        time.Now().UnixMilli(),
		ExpiresInSeconds: 3600,
	}, convID, true, "live ephemeral", "")

	assert.Equal(t, []string{"[@@" + liveID + "] live ephemeral"}, w.GetLastSentMsgs())

	qp, err = w.GetPost(w.ctx, convID, liveID)
	if err != nil {
		t.Fatalf("GetPost for live disappearing message failed: %v", err)
	}

	assert.Equal(t, "live ephemeral", qp.Text)
}

func TestWhatsAppHistoryChronologicalSortingAndTieBreaking(t *testing.T) {
	h := newHistoryStore(3)

	addMsg := func(convID, msgID, parentID, text string, createAt int64) {
		h.add(convID, historyEntry{
			event: &bridge.Event{
				Type: eventChannelMessage,
				Data: &bridge.ChannelMessageEvent{
					ChannelID: convID,
					MessageID: msgID,
					ParentID:  parentID,
					Text:      text,
					CreateAt:  createAt,
				},
			},
			msgID:    msgID,
			parentID: parentID,
			text:     text,
			createAt: createAt,
		})
	}

	// Insert out of order with equal-timestamp tie and exceed maxPerConv=3:
	// oldest entry (ts=100) must be evicted, keeping (200, "a"), (200, "b"), (300, "c").
	addMsg("c1", "c", "", "msg c", 300)
	addMsg("c1", "b", "root", "msg b", 200)
	addMsg("c1", "old", "", "msg old", 100)
	addMsg("c1", "a", "root", "msg a", 200)

	extractIDs := func(evs []*bridge.Event) []string {
		ids := make([]string, 0, len(evs))
		for _, ev := range evs {
			d, ok := ev.Data.(*bridge.ChannelMessageEvent)
			if !ok {
				t.Fatalf("expected *bridge.ChannelMessageEvent, got %T", ev.Data)
			}

			ids = append(ids, d.MessageID)
		}

		return ids
	}

	assert.Equal(t, []string{"a", "b", "c"}, extractIDs(h.getRecent("c1", 10)))
	assert.Equal(t, []string{"a", "b", "c"}, extractIDs(h.getSince("c1", 150)))

	// Cross-conversation thread and search results must be deterministically sorted by (createAt, msgID).
	addMsg("c2", "root", "", "msg root", 150)
	addMsg("c2", "z", "root", "msg z", 200)

	assert.Equal(t, []string{"root", "a", "b", "z"}, extractIDs(h.getThread("root")))
	assert.Equal(t, []string{"root", "a", "b", "z", "c"}, extractIDs(h.search("msg")))
}

func TestWhatsAppNewInitialOnWsConnectOnceAndSubsequentReconnect(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[whatsapp]\nForceSyncOnReconnect = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("early OnConnect during Login fires onWsConnect once and allows silent 515 and normal reconnects", func(t *testing.T) {
		var connectCalls atomic.Int32

		connectCh := make(chan struct{}, 4)

		br, wc, loginErr := newWithLogin(
			t.Context(),
			cfg,
			bridge.Credentials{},
			make(chan *bridge.Event, 8),
			func() {
				connectCalls.Add(1)

				connectCh <- struct{}{}
			},
			nil,
			func(wc *whatsappclient.Client, _ context.Context) error {
				// Simulate WhatsApp firing OnConnect before initialLoginDone is published.
				wc.OnConnect()

				return nil
			},
		)
		if loginErr != nil {
			t.Fatalf("newWithLogin failed: %v", loginErr)
		}

		defer func() {
			_ = br.Logout(t.Context())
		}()

		select {
		case <-connectCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for initial onWsConnect")
		}

		// A silent reconnect without disconnect (e.g. WhatsApp stream error 515) must invoke onWsConnect.
		wc.OnConnect()

		select {
		case <-connectCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for silent 515 reconnect onWsConnect")
		}

		assert.Equal(t, int32(2), connectCalls.Load())

		// A real disconnect followed by reconnect must invoke onWsConnect again.
		wc.OnDisconnect(errors.New("transient disconnect"))
		wc.OnConnect()

		select {
		case <-connectCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for reconnect onWsConnect")
		}

		assert.Equal(t, int32(3), connectCalls.Load())
	})

	t.Run("delayed initial OnConnect is suppressed without ForceSyncOnReconnect while later reconnects pass", func(t *testing.T) {
		var connectCalls atomic.Int32

		connectCh := make(chan struct{}, 4)
		evCh := make(chan *bridge.Event, 8)

		br, wc, loginErr := newWithLogin(
			t.Context(),
			cfg,
			bridge.Credentials{},
			evCh,
			func() {
				connectCalls.Add(1)

				connectCh <- struct{}{}
			},
			nil,
			func(wc *whatsappclient.Client, _ context.Context) error {
				// Simulate initial OnConnect goroutine not yet scheduled when Login() returns.
				wc.CacheUser(&whatsappclient.User{JID: "15550000099@s.whatsapp.net", ContactName: "OldNick"})

				return nil
			},
		)
		if loginErr != nil {
			t.Fatalf("newWithLogin failed: %v", loginErr)
		}

		defer func() {
			_ = br.Logout(t.Context())
		}()

		select {
		case <-connectCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for initial onWsConnect")
		}

		wc.CacheUser(&whatsappclient.User{JID: "15550000099@s.whatsapp.net", ContactName: "NewNick"})

		// Delayed initial OnConnect must be suppressed and must not run ForceSyncOnReconnect.
		wc.OnConnect()
		assert.Equal(t, int32(1), connectCalls.Load())
		assert.Empty(t, evCh)

		// A subsequent silent reconnect (e.g. stream error 515) must invoke onWsConnect without ForceSyncOnReconnect.
		wc.OnConnect()
		assert.Equal(t, int32(2), connectCalls.Load())
		assert.Empty(t, evCh)

		// A disconnect followed by reconnect runs ForceSyncOnReconnect and invokes onWsConnect.
		wc.OnDisconnect(errors.New("transient disconnect"))
		wc.OnConnect()
		assert.Equal(t, int32(3), connectCalls.Load())

		select {
		case ev := <-evCh:
			assert.Equal(t, "user_updated", ev.Type)
		default:
			t.Fatal("expected user_updated event from ForceSyncOnReconnect after disconnect")
		}
	})

	t.Run("authExpired during Login does not invoke onWsConnect", func(t *testing.T) {
		var connectCalls atomic.Int32

		_, _, loginErr := newWithLogin(
			t.Context(),
			cfg,
			bridge.Credentials{},
			make(chan *bridge.Event, 8),
			func() { connectCalls.Add(1) },
			nil,
			func(wc *whatsappclient.Client, _ context.Context) error {
				wc.OnConnect()
				wc.OnDisconnect(whatsappclient.ErrAuthExpired)

				return nil
			},
		)
		if !errors.Is(loginErr, whatsappclient.ErrAuthExpired) {
			t.Fatalf("expected ErrAuthExpired, got %v", loginErr)
		}

		assert.Equal(t, int32(0), connectCalls.Load())
	})
}

func TestWhatsAppNewLogoutDoesNotDeadlockWithBlockedOnWsConnect(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(""), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("Logout does not deadlock while initial onWsConnect is blocked", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})

		var releaseOnce sync.Once

		closeRelease := func() {
			releaseOnce.Do(func() { close(release) })
		}

		br, _, loginErr := newWithLogin(
			t.Context(),
			cfg,
			bridge.Credentials{},
			make(chan *bridge.Event, 8),
			func() {
				close(started)
				<-release
			},
			nil,
			func(wc *whatsappclient.Client, _ context.Context) error {
				wc.OnConnect()

				return nil
			},
		)
		if loginErr != nil {
			t.Fatalf("newWithLogin failed: %v", loginErr)
		}

		t.Cleanup(func() {
			closeRelease()

			_ = br.Logout(context.WithoutCancel(t.Context()))
		})

		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for initial onWsConnect to start")
		}

		logoutDone := make(chan struct{})

		go func() {
			_ = br.Logout(t.Context())

			close(logoutDone)
		}()

		select {
		case <-logoutDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Logout deadlocked waiting for blocked onWsConnect")
		}
	})
}

func TestWhatsAppNewLogoutDoesNotDeadlockWithBlockedReconnectOnWsConnect(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(""), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	initialDone := make(chan struct{}, 1)
	reconnectStarted := make(chan struct{})
	release := make(chan struct{})

	var (
		calls       atomic.Int32
		releaseOnce sync.Once
	)

	closeRelease := func() {
		releaseOnce.Do(func() { close(release) })
	}

	br, wc, loginErr := newWithLogin(
		t.Context(),
		cfg,
		bridge.Credentials{},
		make(chan *bridge.Event, 8),
		func() {
			if calls.Add(1) == 1 {
				initialDone <- struct{}{}

				return
			}

			close(reconnectStarted)
			<-release
		},
		nil,
		func(wc *whatsappclient.Client, _ context.Context) error {
			wc.OnConnect()

			return nil
		},
	)
	if loginErr != nil {
		t.Fatalf("newWithLogin failed: %v", loginErr)
	}

	reconnectDone := make(chan struct{})

	t.Cleanup(func() {
		closeRelease()

		_ = br.Logout(context.WithoutCancel(t.Context()))
	})

	select {
	case <-initialDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial onWsConnect")
	}

	wc.OnDisconnect(errors.New("transient disconnect"))

	go func() {
		wc.OnConnect()
		close(reconnectDone)
	}()

	select {
	case <-reconnectStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reconnect onWsConnect to start")
	}

	logoutDone := make(chan struct{})

	go func() {
		_ = br.Logout(t.Context())

		close(logoutDone)
	}()

	select {
	case <-logoutDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Logout deadlocked waiting for blocked reconnect onWsConnect")
	}

	closeRelease()

	select {
	case <-reconnectDone:
	case <-time.After(2 * time.Second):
		t.Fatal("reconnect goroutine did not exit after release")
	}
}

func TestWhatsAppUserIdentAndHost(t *testing.T) {
	w, _ := newTestWhatsApp(t)

	withLID := w.userToBridgeInfo(&whatsappclient.User{
		JID:         "15550100123@s.whatsapp.net",
		LID:         "123456789012345@lid",
		PhoneNumber: "+15550100123",
		ContactName: "Test User",
		Me:          true,
	})
	assert.Equal(t, "15550100123@s.whatsapp.net", withLID.User)
	assert.Equal(t, "123456789012345", withLID.Ident)
	assert.Equal(t, "whatsapp.net", withLID.Host)

	lidOnlyJID := w.userToBridgeInfo(&whatsappclient.User{
		JID:      "987654321098765@lid",
		PushName: "Alice",
	})
	assert.Equal(t, "987654321098765@lid", lidOnlyJID.User)
	assert.Equal(t, "987654321098765", lidOnlyJID.Ident)
	assert.Equal(t, "whatsapp.net", lidOnlyJID.Host)

	phoneFallback := w.userToBridgeInfo(&whatsappclient.User{
		JID:         "15550100123@s.whatsapp.net",
		PhoneNumber: "+15550100123",
		ContactName: "Bob",
	})
	assert.Equal(t, "15550100123@s.whatsapp.net", phoneFallback.User)
	assert.Equal(t, "+15550100123", phoneFallback.Ident)
	assert.Equal(t, "whatsapp.net", phoneFallback.Host)

	jidFallback := w.userToBridgeInfo(&whatsappclient.User{
		JID: "15550100199@s.whatsapp.net",
	})
	assert.Equal(t, "+15550100199", jidFallback.Ident)
	assert.Equal(t, "whatsapp.net", jidFallback.Host)

	uncached := w.GetUser(t.Context(), "15550100188@s.whatsapp.net")
	assert.Equal(t, "15550100188@s.whatsapp.net", uncached.User)
	assert.Equal(t, "+15550100188", uncached.Ident)
	assert.Equal(t, "whatsapp.net", uncached.Host)

	uncachedLID := w.GetUser(t.Context(), "987654321098765@lid")
	assert.Equal(t, "987654321098765@lid", uncachedLID.User)
	assert.Equal(t, "987654321098765", uncachedLID.Ident)
	assert.Equal(t, "whatsapp.net", uncachedLID.Host)

	// Resolving a contact's LID without changing nick or realname still marks the user changed.
	w.wc.CacheUser(&whatsappclient.User{
		JID:         "15550100222@s.whatsapp.net",
		PhoneNumber: "+15550100222",
		ContactName: "Carol",
	})
	w.rebuildNames()

	w.wc.CacheUser(&whatsappclient.User{
		JID:         "15550100222@s.whatsapp.net",
		LID:         "555666777888999@lid",
		PhoneNumber: "+15550100222",
		ContactName: "Carol",
	})

	_, changed := w.rebuildNamesWithDiff()
	assert.Contains(t, changed, "15550100222@s.whatsapp.net")
	assert.Equal(t, "555666777888999", w.GetUser(t.Context(), "15550100222@s.whatsapp.net").Ident)
}

func TestWhatsAppPingNilAndDisconnected(t *testing.T) {
	nilBridge := &WhatsApp{}

	err := nilBridge.Ping(t.Context())
	if err == nil {
		t.Fatal("expected error for nil WhatsApp client")
	}

	w := &WhatsApp{wc: whatsappclient.New(whatsappclient.Credentials{})}

	err = w.Ping(t.Context())
	if err == nil {
		t.Fatal("expected error for disconnected WhatsApp Ping")
	}

	err = w.Ping(t.Context(), "http")
	if err == nil {
		t.Fatal("expected error for disconnected WhatsApp Ping(http)")
	}
}

func TestWhatsAppAuditFixes(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[whatsapp]\nLogExcludeChannels = [\"#ops\"]\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-wa-audit", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	wc := whatsappclient.New(whatsappclient.Credentials{})
	wc.User = &whatsappclient.User{JID: "15550000001@s.whatsapp.net", PushName: "Me", Me: true}
	wc.CacheUser(wc.User)
	wc.CacheUser(&whatsappclient.User{JID: "15550000002@s.whatsapp.net", PushName: "Alice"})

	grp := &whatsappclient.Group{
		ID:          "1203630001@g.us",
		Title:       "Ops 🚀",
		Description: "ops topic",
		Members:     []string{"15550000001@s.whatsapp.net", "15550000002@s.whatsapp.net"},
	}
	wc.Users.SetGroup(grp)

	evChan := make(chan *bridge.Event, 16)
	w := &WhatsApp{
		ctx:            t.Context(),
		done:           make(chan struct{}),
		cfg:            cfg,
		wc:             wc,
		eventChan:      evChan,
		chanByID:       make(map[string]string),
		idByChan:       make(map[string]string),
		nickByJID:      make(map[string]string),
		jidByNick:      make(map[string]string),
		realByJID:      make(map[string]string),
		identByJID:     make(map[string]string),
		fallbackNicks:  make(map[string]string),
		groupSnapshots: make(map[string]*whatsappclient.Group),
		lastTyping:     make(map[string]time.Time),
	}
	w.initialLoginDone.Store(true)
	w.snapshotAllGroups()
	w.rebuildNames()

	// #6: Cache-only IsLogExcludedChannelID matches configured #slug.
	assert.True(t, w.IsLogExcludedChannelID("1203630001@g.us"))
	assert.False(t, w.IsLogExcludedChannelID("1203639999@g.us"))

	// Minor 4: Slug-preserving title edit ("Ops 🚀" -> "Ops 🎉") emits ChannelUpdateEvent
	// without redundant ChannelAddEvent / ChannelTopicEvent rehydration.
	emojiEdit := &whatsappclient.Group{
		ID:          "1203630001@g.us",
		Title:       "Ops 🎉",
		Description: "ops topic",
		Members:     []string{"15550000001@s.whatsapp.net", "15550000002@s.whatsapp.net"},
	}
	wc.Users.SetGroup(emojiEdit)
	w.handleGroupUpdate(&whatsappclient.Message{
		Type:    whatsappclient.EventGroupUpdate,
		ConvID:  "1203630001@g.us",
		IsGroup: true,
		UserID:  "15550000001@s.whatsapp.net",
		Group:   emojiEdit,
	})

	var sawUpdate, sawAdd, sawTopic bool

	for len(evChan) > 0 {
		ev := <-evChan
		switch ev.Data.(type) {
		case *bridge.ChannelUpdateEvent:
			sawUpdate = true
		case *bridge.ChannelAddEvent:
			sawAdd = true
		case *bridge.ChannelTopicEvent:
			sawTopic = true
		}
	}

	assert.True(t, sawUpdate)
	assert.False(t, sawAdd)
	assert.False(t, sawTopic)

	// Slug-changing title edit ("Ops 🎉" -> "Platform") emits only ChannelUpdateEvent
	// (mm-go-irckit preserves ghosts/topic for joined channels; omitting ChannelAddEvent/
	// ChannelTopicEvent avoids force-joining parted groups with descriptions, matching Signal).
	slugEdit := &whatsappclient.Group{
		ID:          "1203630001@g.us",
		Title:       "Platform",
		Description: "ops topic",
		Members:     []string{"15550000001@s.whatsapp.net", "15550000002@s.whatsapp.net"},
	}
	wc.Users.SetGroup(slugEdit)
	w.handleGroupUpdate(&whatsappclient.Message{
		Type:    whatsappclient.EventGroupUpdate,
		ConvID:  "1203630001@g.us",
		IsGroup: true,
		UserID:  "15550000001@s.whatsapp.net",
		Group:   slugEdit,
	})

	sawUpdate, sawAdd, sawTopic = false, false, false

	for len(evChan) > 0 {
		ev := <-evChan
		switch ev.Data.(type) {
		case *bridge.ChannelUpdateEvent:
			sawUpdate = true
		case *bridge.ChannelAddEvent:
			sawAdd = true
		case *bridge.ChannelTopicEvent:
			sawTopic = true
		}
	}

	assert.True(t, sawUpdate)
	assert.False(t, sawAdd)
	assert.False(t, sawTopic)

	// #12: Real post-login reconnect consumes reconnectRefreshGroups synchronously inside prepareWsConnect.
	w.reconnectSyncNeeded.Store(true)
	w.reconnectRefreshGroups.Store(true)
	assert.True(t, w.prepareWsConnect(wc))
	assert.False(t, w.reconnectRefreshGroups.Load())
	assert.False(t, w.reconnectSyncNeeded.Load())

	// handleConnected does not clear reconnectRefreshGroups asynchronously before prepareWsConnect.
	w.reconnectRefreshGroups.Store(true)
	w.handleConnected()
	assert.True(t, w.reconnectRefreshGroups.Load())
}

func TestWhatsAppFormatAttachmentMetadataUnicode(t *testing.T) {
	atts := []whatsappclient.Attachment{
		{Filename: "photo.jpg", ContentType: "image/jpeg", Size: 120 * 1024},
		{ContentType: "image/jpeg", Size: 72 * 1024},
		{ContentType: "audio/ogg; codecs=opus", Size: 18 * 1024},
		{Size: 512},
		{},
	}

	assert.Equal(t,
		"[attachment: photo.jpg, image/jpeg, 120 KBytes] [attachment: image/jpeg, 72 KBytes] [attachment: audio/ogg, 18 KBytes] [attachment: 1 KBytes] [attachment]",
		formatAttachmentMetadata(atts, false, ""),
	)
	assert.Equal(t,
		"\x1f[📎attachment: photo.jpg, image/jpeg, 120 KBytes]\x1f \x1f[📎attachment: image/jpeg, 72 KBytes]\x1f \x1f[📎attachment: audio/ogg, 18 KBytes]\x1f \x1f[📎attachment: 1 KBytes]\x1f \x1f[📎attachment]\x1f",
		formatAttachmentMetadata(atts, true, "\x1f"),
	)

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[whatsapp]\nUnicode = true\nMarkdownLinkText = '\\x0312'\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-wa-att", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	w := &WhatsApp{cfg: cfg}
	post := &whatsappclient.ChatMessage{
		Text:        "see attached",
		Attachments: []whatsappclient.Attachment{{Filename: "report.pdf", ContentType: "application/pdf", Size: 4096}},
	}
	assert.Equal(t, "see attached \x0312[📎attachment: report.pdf, application/pdf, 4 KBytes]\x03", w.composePostText(post))

	postOnly := &whatsappclient.ChatMessage{
		Attachments: []whatsappclient.Attachment{{ContentType: "image/jpeg", Size: 72 * 1024, Width: 1204, Height: 1600}},
	}
	assert.Equal(t, "\x0312[📎attachment: image/jpeg, 1204×1600, 72 KBytes]\x03", w.composePostText(postOnly))
}

func TestWhatsAppWhoisParity(t *testing.T) {
	// Nil client and empty userID guards return safe empty defaults without panicking.
	nilBridge := &WhatsApp{}

	status, err := nilBridge.StatusUser(t.Context(), "15550100111@s.whatsapp.net")
	if err != nil {
		t.Fatal(err)
	}

	assert.Empty(t, status)
	assert.Equal(t, bridge.UserDetails{}, nilBridge.UserDetails(t.Context(), "15550100111@s.whatsapp.net"))

	chs, err := nilBridge.GetUserChannels(t.Context(), "15550100111@s.whatsapp.net")
	if err != nil {
		t.Fatal(err)
	}

	assert.Empty(t, chs)

	const (
		meJID    = "15550100000@s.whatsapp.net"
		aliceJID = "15550100111@s.whatsapp.net"
		aliceLID = "111222333@lid"
		bobJID   = "15550100222@s.whatsapp.net"
		botJID   = "13135550002@s.whatsapp.net"
	)

	wc := whatsappclient.New(whatsappclient.Credentials{})
	wc.User = &whatsappclient.User{
		JID:         meJID,
		PhoneNumber: "+15550100000",
		PushName:    "Me",
		Me:          true,
	}
	wc.CacheUser(wc.User)
	wc.CacheUser(&whatsappclient.User{
		JID:         aliceJID,
		LID:         aliceLID,
		PhoneNumber: "+15550100111",
		PushName:    "Alice",
		About:       "Hey there! I am using WhatsApp.",
	})
	wc.CacheUser(&whatsappclient.User{
		JID:      bobJID,
		PushName: "Bob",
	})
	wc.CacheUser(&whatsappclient.User{
		JID:         botJID,
		PhoneNumber: "+13135550002",
		PushName:    "Meta AI",
	})
	wc.Users.SetGroup(&whatsappclient.Group{
		ID:      "1203630001@g.us",
		Title:   "Ops",
		Members: []string{meJID, aliceJID},
	})
	wc.Users.SetGroup(&whatsappclient.Group{
		ID:      "1203630002@g.us",
		Title:   "Other",
		Members: []string{meJID, bobJID},
	})

	w := &WhatsApp{
		wc:        wc,
		chanByID:  make(map[string]string),
		idByChan:  make(map[string]string),
		nickByJID: make(map[string]string),
		jidByNick: make(map[string]string),
	}
	w.rebuildNames()

	// Empty userID guard on live bridge.
	status, err = w.StatusUser(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}

	assert.Empty(t, status)
	assert.Equal(t, bridge.UserDetails{}, w.UserDetails(t.Context(), ""))

	chs, err = w.GetUserChannels(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}

	assert.Empty(t, chs)

	// StatusUser surfaces About via online (...) while IsOnline stays true (RPL_WHOISSPECIAL, no DM RPL_AWAY spam).
	status, err = w.StatusUser(t.Context(), aliceJID)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "online (About: Hey there! I am using WhatsApp.)", status)
	assert.True(t, w.IsOnline(status))

	status, err = w.StatusUser(t.Context(), bobJID)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "online", status)
	assert.True(t, w.IsOnline(status))

	// IsOnline distinguishes offline states (when live presence is enabled) from online+About.
	assert.False(t, w.IsOnline("offline"))
	assert.False(t, w.IsOnline("offline (Last online 2 hours ago)"))
	assert.False(t, w.IsOnline("offline (Last online 2 hours ago, About: Busy)"))
	assert.Equal(t, "offline (Last online 2 hours ago, About: Busy)", formatWhatsAppStatus("offline", "Last online 2 hours ago", "Busy"))
	assert.Equal(t, "offline (About: Busy)", formatWhatsAppStatus("offline", "", "Busy"))

	// verifiedLastOnline enforces the 5m verifiedAt freshness guard and 20m threshold.
	now := time.Now()
	staleSeen := now.Add(-2 * time.Hour).Unix()
	assert.Empty(t, verifiedLastOnline(aliceJID, "offline", staleSeen, 0, now))
	assert.Empty(t, verifiedLastOnline(aliceJID, "offline", staleSeen, now.Add(-10*time.Minute).Unix(), now))
	assert.Empty(t, verifiedLastOnline(aliceJID, "offline", now.Add(-5*time.Minute).Unix(), now.Add(-30*time.Second).Unix(), now))
	assert.Empty(t, verifiedLastOnline(aliceJID, "online", staleSeen, now.Add(-30*time.Second).Unix(), now))
	assert.Contains(t, verifiedLastOnline(aliceJID, "offline", staleSeen, now.Add(-30*time.Second).Unix(), now), "Last online ")

	// UserDetails reports phone for humans, omits phone for bots, and detects uncached @bot JIDs.
	assert.Equal(t, bridge.UserDetails{Phone: "+15550100111"}, w.UserDetails(t.Context(), aliceLID))
	assert.Equal(t, bridge.UserDetails{IsBot: true}, w.UserDetails(t.Context(), botJID))
	assert.Equal(t, bridge.UserDetails{IsBot: true}, w.UserDetails(t.Context(), "meta@bot"))

	// StatusUser with PresenceEnabled() returns verified online for self and falls back safely when offline.
	wc.SetEnablePresence(true)

	status, err = w.StatusUser(t.Context(), meJID)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "online", status)
	assert.True(t, w.IsOnline(status))

	// GetUserChannels resolves memberships via GetUserGroupIDs including LID alias lookup.
	chs, err = w.GetUserChannels(t.Context(), aliceLID)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, []string{"ops"}, chs)
}

func TestWhatsAppReconnectSerializationConnectedAndFatalLoginWrap(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[whatsapp]\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	// Major #7: ErrAuthExpired and ErrClientOutdated from Login wrap in bridge.ErrAuthExpired.
	for _, fatalErr := range []error{whatsappclient.ErrAuthExpired, whatsappclient.ErrClientOutdated} {
		_, _, loginErr := newWithLogin(t.Context(), cfg, bridge.Credentials{}, make(chan *bridge.Event, 4), nil, nil,
			func(_ *whatsappclient.Client, _ context.Context) error {
				return fatalErr
			})
		if !errors.Is(loginErr, bridge.ErrAuthExpired) || !errors.Is(loginErr, fatalErr) {
			t.Fatalf("expected wrapped bridge.ErrAuthExpired carrying %v, got %v", fatalErr, loginErr)
		}
	}

	// Major #1: prepareWsConnect restores w.connected and serializes concurrent reconnect syncs.
	w, wc := newTestWhatsApp(t)
	w.initialLoginDone.Store(true)
	w.connected.Store(false)
	w.reconnectSyncNeeded.Store(true)

	var (
		inFlight  atomic.Int32
		maxActive atomic.Int32
		calls     atomic.Int32
	)

	w.reconnectSyncHook = func() {
		cur := inFlight.Add(1)

		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}

		time.Sleep(25 * time.Millisecond)
		calls.Add(1)
		inFlight.Add(-1)
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			w.reconnectSyncNeeded.Store(true)
			_ = w.prepareWsConnect(wc)
		})
	}

	wg.Wait()

	assert.Equal(t, int32(1), maxActive.Load())
	assert.Positive(t, calls.Load())
	assert.True(t, w.connected.Load())
}

func TestWhatsAppEditClampsExpiryAndNormalizesZeroTimestamp(t *testing.T) {
	w, wc := newTestWhatsApp(t)

	alice := &whatsappclient.User{JID: "alice@s.whatsapp.net", PushName: "Alice"}
	wc.CacheUser(alice)
	w.rebuildNames()

	origTS := time.Now().Add(-20 * time.Second).Truncate(time.Millisecond)

	// Major #2: Original disappearing post with 120s TTL.
	w.handlePosted(&whatsappclient.Message{
		Type:   whatsappclient.EventPosted,
		ConvID: alice.JID,
		Post: &whatsappclient.ChatMessage{
			ID:               "W-TTL-1",
			Timestamp:        origTS.UnixMilli(),
			ConvID:           alice.JID,
			SenderJID:        alice.JID,
			Text:             "before edit",
			ExpiresInSeconds: 120,
		},
	})

	msgID := encodeWhatsAppID(alice.JID, "W-TTL-1")
	origMeta, ok := w.msgMetaCache.Peek(msgID)
	assert.True(t, ok)
	assert.False(t, origMeta.expiresAt.IsZero())

	// Edit 15s later carrying ExpiresInSeconds=120 must NOT extend expiresAt beyond origMeta.expiresAt.
	w.handlePostEdited(&whatsappclient.Message{
		Type:   whatsappclient.EventPostEdited,
		ConvID: alice.JID,
		Post: &whatsappclient.ChatMessage{
			ID:               "W-TTL-EDIT-1",
			TargetID:         "W-TTL-1",
			Timestamp:        origTS.Add(15 * time.Second).UnixMilli(),
			ConvID:           alice.JID,
			SenderJID:        alice.JID,
			Text:             "after edit",
			ExpiresInSeconds: 120,
		},
	})

	afterMeta, ok := w.msgMetaCache.Peek(msgID)
	assert.True(t, ok)
	assert.False(t, afterMeta.expiresAt.After(origMeta.expiresAt))

	histEntry, ok := w.history.get(alice.JID, msgID)
	assert.True(t, ok)
	assert.False(t, histEntry.expiresAt.After(origMeta.expiresAt))

	// Major #3: Zero or negative timestamps normalize to positive wall-clock CreateAt.
	drainBridgeEvents(w.eventChan)
	w.handlePosted(&whatsappclient.Message{
		Type:   whatsappclient.EventPosted,
		ConvID: alice.JID,
		Post: &whatsappclient.ChatMessage{
			ID:        "W-ZERO-1",
			Timestamp: 0,
			ConvID:    alice.JID,
			SenderJID: alice.JID,
			Text:      "zero ts",
		},
	})

	evs := drainBridgeEvents(w.eventChan)
	assert.Len(t, evs, 1)

	dmEv, ok := evs[0].Data.(*bridge.DirectMessageEvent)
	assert.True(t, ok)
	assert.Positive(t, dmEv.CreateAt)
	assert.NotEmpty(t, w.history.getSince(alice.JID, 0))
}

func TestWhatsAppOutboundCTCPActionFormattingAndLastSent(t *testing.T) {
	w, wc := newTestWhatsApp(t)

	alice := &whatsappclient.User{JID: "15550000002@s.whatsapp.net", ContactName: "Alice"}
	wc.CacheUser(alice)
	wc.Users.SetGroup(&whatsappclient.Group{
		ID:      "g-act@g.us",
		Title:   "Act",
		Members: []string{"me@s.whatsapp.net", alice.JID},
	})
	w.rebuildNames()

	// Plain /me wraps in WhatsApp italic without leaking raw 0x01 bytes.
	out, mentions := w.formatOutboundMessage("\x01ACTION waves\x01", "g-act@g.us", true)
	assert.Equal(t, "_waves_", out)
	assert.Empty(t, mentions)

	// /me with inline *italic* does not collide with boldTempSentinel or emit raw ACTION.
	out, _ = w.formatOutboundMessage("\x01ACTION waves *hello*\x01", "g-act@g.us", true)
	assert.Equal(t, "_waves hello_", out)
	assert.NotContains(t, out, "\x01")
	assert.NotContains(t, out, "ACTION")

	// /me with **bold** and @nick mention converts bold and resolves mention.
	out, mentions = w.formatOutboundMessage("\x01ACTION cheers **loudly** @alice\x01", "g-act@g.us", true)
	assert.Equal(t, "_cheers *loudly* @15550000002_", out)
	assert.Equal(t, []string{alice.JID}, mentions)

	// recordSentMessage stores clean *text* in LASTSENT (no raw 0x01 bytes).
	w.recordSentMessage(&whatsappclient.ChatMessage{
		ID:        "W-ACT-1",
		ConvID:    "g-act@g.us",
		Timestamp: 0,
	}, "g-act@g.us", true, "\x01ACTION waves\x01", "")

	lastSent := w.GetLastSentMsgs()
	assert.NotEmpty(t, lastSent)
	assert.Contains(t, lastSent[0], "*waves*")
	assert.NotContains(t, lastSent[0], "\x01")
}

func TestWhatsAppHandleGroupUpdateNewGroupEmitsChannelCreate(t *testing.T) {
	w, wc := newTestWhatsApp(t)

	alice := &whatsappclient.User{JID: "alice@s.whatsapp.net", ContactName: "Alice"}
	wc.CacheUser(alice)

	// Seed existing group with larger ID that will be displaced by a new group with same title.
	existing := &whatsappclient.Group{
		ID:          "z-existing@g.us",
		Title:       "Ops",
		Description: "old ops",
		Members:     []string{"me@s.whatsapp.net", alice.JID},
	}
	wc.Users.SetGroup(existing)
	w.snapshotAllGroups()
	w.rebuildNames()
	drainBridgeEvents(w.eventChan)

	// Join brand-new group "a-new@g.us" also titled "Ops" (displaces z-existing@g.us).
	newGroup := &whatsappclient.Group{
		ID:          "a-new@g.us",
		Title:       "Ops",
		Description: "new ops topic",
		Members:     []string{"me@s.whatsapp.net", alice.JID},
	}
	wc.Users.SetGroup(newGroup)
	w.handleGroupUpdate(&whatsappclient.Message{
		Type:    whatsappclient.EventGroupUpdate,
		ConvID:  newGroup.ID,
		IsGroup: true,
		UserID:  alice.JID,
		Group:   newGroup,
	})

	evs := drainBridgeEvents(w.eventChan)

	var (
		displacedUpdateIdx = -1
		createIdx          = -1
		newGroupAddOrTopic bool
	)

	for i, ev := range evs {
		switch d := ev.Data.(type) {
		case *bridge.ChannelUpdateEvent:
			if d.ChannelID == existing.ID {
				displacedUpdateIdx = i
			}
		case *bridge.ChannelCreateEvent:
			if d.ChannelID == newGroup.ID {
				createIdx = i

				assert.Equal(t, "#ops", d.Name)
			}
		case *bridge.ChannelAddEvent:
			if d.ChannelID == newGroup.ID {
				newGroupAddOrTopic = true
			}
		case *bridge.ChannelTopicEvent:
			if d.ChannelID == newGroup.ID {
				newGroupAddOrTopic = true
			}
		}
	}

	assert.GreaterOrEqual(t, displacedUpdateIdx, 0, "expected displaced ChannelUpdateEvent")
	assert.Greater(t, createIdx, displacedUpdateIdx, "displaced rename must precede ChannelCreateEvent")
	assert.False(t, newGroupAddOrTopic, "new group must not spam ChannelAddEvent or ChannelTopicEvent")
}

func TestWhatsAppStaleDisconnectedTighterTTLAndActionWhitespace(t *testing.T) {
	// Major #2: Stale EventDisconnected arriving while client is already connected must not clear w.connected.
	w, wc := newTestWhatsApp(t)
	w.connected.Store(true)
	w.reconnectSyncNeeded.Store(false)
	w.clientConnectedFn = func() bool { return true }

	w.handleDisconnected(errors.New("stale disconnect"))
	assert.True(t, w.connected.Load())
	assert.True(t, w.Connected())
	assert.False(t, w.reconnectSyncNeeded.Load())

	// Once client is actually disconnected, handleDisconnected clears w.connected and arms reconnect sync.
	w.clientConnectedFn = func() bool { return false }
	w.handleDisconnected(errors.New("real disconnect"))
	assert.False(t, w.connected.Load())
	assert.True(t, w.reconnectSyncNeeded.Load())

	// Edit with tighter TTL clamps msgMetaCache and historyStore earlier than original expiry.
	alice := &whatsappclient.User{JID: "alice@s.whatsapp.net", PushName: "Alice"}
	wc.CacheUser(alice)
	w.rebuildNames()

	origTS := time.Now().Add(-10 * time.Second).Truncate(time.Millisecond)
	w.handlePosted(&whatsappclient.Message{
		Type:   whatsappclient.EventPosted,
		ConvID: alice.JID,
		Post: &whatsappclient.ChatMessage{
			ID:               "W-TIGHT-1",
			Timestamp:        origTS.UnixMilli(),
			ConvID:           alice.JID,
			SenderJID:        alice.JID,
			Text:             "before",
			ExpiresInSeconds: 300,
		},
	})

	msgID := encodeWhatsAppID(alice.JID, "W-TIGHT-1")
	origMeta, _ := w.msgMetaCache.Peek(msgID)

	w.handlePostEdited(&whatsappclient.Message{
		Type:   whatsappclient.EventPostEdited,
		ConvID: alice.JID,
		Post: &whatsappclient.ChatMessage{
			ID:               "W-TIGHT-EDIT-1",
			TargetID:         "W-TIGHT-1",
			Timestamp:        origTS.Add(5 * time.Second).UnixMilli(),
			ConvID:           alice.JID,
			SenderJID:        alice.JID,
			Text:             "after tighter",
			ExpiresInSeconds: 60,
		},
	})

	tighterMeta, _ := w.msgMetaCache.Peek(msgID)
	assert.True(t, tighterMeta.expiresAt.Before(origMeta.expiresAt))

	tighterHist, ok := w.history.get(alice.JID, msgID)
	assert.True(t, ok)
	assert.True(t, tighterHist.expiresAt.Before(origMeta.expiresAt))

	// Minor #1: Leading/trailing whitespace and multi-line /me wrap cleanly for WhatsApp italics,
	// including when DisableMarkdown is enabled.
	out, _ := w.formatOutboundMessage("\x01ACTION  waves \x01", alice.JID, false)
	assert.Equal(t, "_waves_", out)

	out, _ = w.formatOutboundMessage("\x01ACTION  first line \n  second line \x01", alice.JID, false)
	assert.Equal(t, "_first line_\n_second line_", out)

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[whatsapp.formatter]\nDisableMarkdown = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	noMDCfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	w.cfg = noMDCfg
	out, _ = w.formatOutboundMessage("\x01ACTION waves\x01", alice.JID, false)
	assert.Equal(t, "_waves_", out)
}

func TestWhatsAppResolvePostMetaHistoryFallbackAndNoDeletedResurrection(t *testing.T) {
	w, wc := newTestWhatsApp(t)

	alice := &whatsappclient.User{JID: "alice@s.whatsapp.net", PushName: "Alice"}
	wc.CacheUser(alice)
	w.rebuildNames()

	// 1. Live posted message evicted from msgMetaCache still resolves via historyStore.
	w.handlePosted(&whatsappclient.Message{
		Type:   whatsappclient.EventPosted,
		ConvID: alice.JID,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA-EVICT-1",
			Timestamp: time.Now().UnixMilli(),
			ConvID:    alice.JID,
			SenderJID: alice.JID,
			Text:      "still in scrollback",
		},
	})

	msgID := encodeWhatsAppID(alice.JID, "WA-EVICT-1")
	w.msgMetaCache.Remove(msgID)

	meta, ok := w.resolvePostMeta(msgID)
	assert.True(t, ok)
	assert.Equal(t, "WA-EVICT-1", meta.waMsgID)
	assert.Equal(t, alice.JID, meta.convID)
	assert.Equal(t, alice.JID, meta.authorJID)
	assert.True(t, w.msgMetaCache.Contains(msgID))

	q, err := w.buildQuote(alice.JID, msgID)
	if err != nil {
		t.Fatalf("expected buildQuote to succeed after historyStore fallback: %v", err)
	}

	assert.Equal(t, "WA-EVICT-1", q.ID)
	assert.Equal(t, "still in scrollback", q.Text)

	// 2. Deleted message tombstone in historyStore must NEVER be resurrected by resolvePostMeta.
	w.handlePostDeleted(&whatsappclient.Message{
		Type:   whatsappclient.EventPostDeleted,
		ConvID: alice.JID,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA-DEL-1",
			TargetID:  "WA-EVICT-1",
			Timestamp: time.Now().UnixMilli(),
			ConvID:    alice.JID,
			SenderJID: alice.JID,
		},
	})

	_, ok = w.resolvePostMeta(msgID)
	assert.False(t, ok)

	// 3. Expired disappearing message in historyStore is pruned and not returned.
	expID := encodeWhatsAppID(alice.JID, "WA-EXP-1")
	w.history.convs[alice.JID].entries = append(w.history.convs[alice.JID].entries, historyEntry{
		msgID:     expID,
		waMsgID:   "WA-EXP-1",
		authorJID: alice.JID,
		createAt:  time.Now().Add(-time.Minute).UnixMilli(),
		expiresAt: time.Now().Add(-time.Second),
	})

	_, ok = w.resolvePostMeta(expID)
	assert.False(t, ok)
}

func TestWhatsAppUncachedRawJIDDMsAndDisappearingGroupSentTTL(t *testing.T) {
	w, wc := newTestWhatsApp(t)

	wc.Users.SetGroup(&whatsappclient.Group{
		ID:                "1203630001@g.us",
		Title:             "Secret",
		Members:           []string{"me@s.whatsapp.net"},
		DisappearingTimer: 300,
	})
	w.rebuildNames()

	// Uncached raw user JIDs (@s.whatsapp.net, @lid, @bot) are recognized as DMs across helpers.
	for _, rawJID := range []string{"15559876543@s.whatsapp.net", "987654321@lid", "meta@bot"} {
		assert.True(t, w.IsDMChannelName(rawJID), rawJID)
		assert.Equal(t, rawJID, w.GetChannelName(w.ctx, rawJID), rawJID)
		assert.Equal(t, rawJID, w.GetChannelID(w.ctx, rawJID, ""), rawJID)
		assert.Equal(t, rawJID, w.resolveTypingTarget(w.ctx, rawJID), rawJID)

		ch, err := w.GetChannel(w.ctx, rawJID)
		if err != nil {
			t.Fatalf("GetChannel(%s) failed: %v", rawJID, err)
		}

		assert.True(t, ch.DM)
		assert.Equal(t, rawJID, ch.ID)
	}

	// Non-DM targets (#channels, &-channels, @g.us groups, broadcasts) remain rejected.
	for _, nonDM := range []string{
		"#secret",
		"#15559876543@s.whatsapp.net",
		"&15559876543@s.whatsapp.net",
		"1203630001@g.us",
		"status@broadcast",
	} {
		assert.False(t, w.IsDMChannelName(nonDM), nonDM)
	}

	assert.Empty(t, w.GetChannelID(w.ctx, "&15559876543@s.whatsapp.net", ""))

	_, err := w.GetChannel(w.ctx, "&15559876543@s.whatsapp.net")
	if err == nil {
		t.Fatal("expected GetChannel to reject &-prefixed target")
	}

	for _, nonDM := range []string{"#secret", "secret", "&messages", "1203630001@g.us", "status@broadcast", "123@newsletter"} {
		_, _, ok := w.GetDMUserIDs(nonDM)
		assert.False(t, ok, nonDM)

		_, ok = w.GetDMOtherUserID(nonDM, "me@s.whatsapp.net")
		assert.False(t, ok, nonDM)
	}

	// Outbound recordSentMessage in a disappearing group inherits Group.DisappearingTimer.
	sentID := w.recordSentMessage(&whatsappclient.ChatMessage{
		ID:        "WA-DIS-OUT-1",
		ConvID:    "1203630001@g.us",
		Timestamp: time.Now().UnixMilli(),
	}, "1203630001@g.us", true, "ephemeral group msg", "")

	meta, ok := w.msgMetaCache.Peek(sentID)
	assert.True(t, ok)
	assert.False(t, meta.expiresAt.IsZero())

	histEntry, ok := w.history.get("1203630001@g.us", sentID)
	assert.True(t, ok)
	assert.False(t, histEntry.expiresAt.IsZero())
	assert.Equal(t, "WA-DIS-OUT-1", histEntry.waMsgID)
	assert.True(t, histEntry.isGroup)

	// GetDMUserIDs returns false when unauthenticated / logged out (me.User == "").
	w.wc = nil
	_, _, ok = w.GetDMUserIDs("15559876543@s.whatsapp.net")
	assert.False(t, ok)
}

func TestWhatsAppResolvePostMetaGroupFallbackAndLocalDeleteTombstone(t *testing.T) {
	w, wc := newTestWhatsApp(t)

	groupID := "1203630002@g.us"
	wc.Users.SetGroup(&whatsappclient.Group{
		ID:      groupID,
		Title:   "Ops",
		Members: []string{"me@s.whatsapp.net"},
	})
	w.rebuildNames()

	msgID := w.recordSentMessage(&whatsappclient.ChatMessage{
		ID:        "WA-GRP-EVICT-1",
		ConvID:    groupID,
		IsGroup:   true,
		SenderJID: "me@s.whatsapp.net",
		Timestamp: time.Now().UnixMilli(),
	}, groupID, true, "group note", "")

	w.msgMetaCache.Remove(msgID)

	meta, ok := w.resolvePostMeta(msgID)
	assert.True(t, ok)
	assert.True(t, meta.isGroup)
	assert.Equal(t, groupID, meta.convID)
	assert.Equal(t, "WA-GRP-EVICT-1", meta.waMsgID)
	assert.True(t, w.msgMetaCache.Contains(msgID))

	// Local deletion path (ModifyPost with empty text -> updateLocalHistory) must tombstone historyStore.
	w.updateLocalHistory(meta, "", eventPostDeleted)

	assert.False(t, w.msgMetaCache.Contains(msgID))

	_, ok = w.resolvePostMeta(msgID)
	assert.False(t, ok)
}

func TestWhatsAppGetUserCount(t *testing.T) {
	assert.Equal(t, 0, (&WhatsApp{}).GetUserCount())

	w, wc := newTestWhatsApp(t)
	initial := w.GetUserCount()

	wc.CacheUser(&whatsappclient.User{JID: "15550100111@s.whatsapp.net", PushName: "Alice"})
	wc.CacheUser(&whatsappclient.User{JID: "15550100222@s.whatsapp.net", PushName: "Bob"})

	assert.Equal(t, initial+2, w.GetUserCount())
	assert.Equal(t, len(wc.GetUsers()), w.GetUserCount())
}

func TestWhatsAppExpiryClampingAndCaptionEditAttachmentDefense(t *testing.T) {
	w, wc := newTestWhatsApp(t)

	const (
		peerJID = "15550100999@s.whatsapp.net"
		waID    = "WA-MEDIA-CAP-1"
	)

	wc.CacheUser(&whatsappclient.User{JID: peerJID, PushName: "Alice"})
	w.rebuildNames()

	msgID := encodeWhatsAppID(peerJID, waID)
	now := time.Now().Truncate(time.Second)
	tightExpiry := now.Add(45 * time.Second)

	// 1. clampedMessageExpiry falls back to historyStore when msgMetaCache has evicted msgID.
	w.history.add(peerJID, historyEntry{
		event:     &bridge.Event{Type: "direct_message"},
		msgID:     msgID,
		waMsgID:   waID,
		authorJID: peerJID,
		createAt:  now.Add(-15 * time.Second).UnixMilli(),
		expiresAt: tightExpiry,
	})

	clamped := w.clampedMessageExpiry(eventPostEdited, peerJID, msgID, now.UnixMilli(), 300)
	assert.Equal(t, tightExpiry, clamped)

	// 2. hydrateAttachmentFromCache clamps cached expiry (600s) with tighter future meta.expiresAt
	// so the hydrated attachment expires at meta.expiresAt rather than surviving for the cached TTL.
	w.isAttachmentDownloadableFn = func(a whatsappclient.Attachment) bool {
		return a.Filename != ""
	}

	origCached := &whatsappclient.ChatMessage{
		ID:               waID,
		ConvID:           peerJID,
		SenderJID:        peerJID,
		Timestamp:        time.Now().UnixMilli(),
		ExpiresInSeconds: 600,
		Attachments: []whatsappclient.Attachment{
			{Filename: "photo.jpg", ContentType: "image/jpeg", Size: 1234},
		},
	}

	shortMetaExpiry := time.Now().Add(250 * time.Millisecond)
	cacheLookupCalls := 0

	w.msgMetaCache.Add(msgID, msgMeta{
		convID:    peerJID,
		waMsgID:   waID,
		authorJID: peerJID,
		expiresAt: shortMetaExpiry,
	})
	w.getCachedMessageFn = func(_, _ string) *whatsappclient.ChatMessage {
		cacheLookupCalls++

		return origCached
	}

	hydratedInfos, err := w.ListAttachments(t.Context(), msgID)
	if err != nil {
		t.Fatalf("expected hydrated attachment before shortMetaExpiry, got %v", err)
	}

	assert.Len(t, hydratedInfos, 1)
	assert.Equal(t, 1, cacheLookupCalls, "hydrateAttachmentFromCache must have queried getCachedMessageFn")

	time.Sleep(300 * time.Millisecond)

	_, err = w.ListAttachments(t.Context(), msgID)
	if !errors.Is(err, bridge.ErrAttachmentExpired) {
		t.Fatalf("expected ErrAttachmentExpired after clamped meta.expiresAt elapsed, got %v", err)
	}

	// 3. Defense-in-depth: caption edit carrying a non-downloadable stub when attachmentStore
	// already holds downloadable media must NOT overwrite/revoke registered attachments or HTTP tokens.
	mgr, _ := newWhatsAppTestMediaManager(t)
	w.SetMediaRegistrar(mgr)
	w.downloadAttachmentFn = func(_ context.Context, _ whatsappclient.Attachment) ([]byte, error) {
		return []byte("jpeg-bytes"), nil
	}

	w.msgMetaCache.Add(msgID, msgMeta{
		convID:    peerJID,
		waMsgID:   waID,
		authorJID: peerJID,
		expiresAt: tightExpiry,
	})

	files, fallback := w.registerAttachments(msgID, origCached.Attachments, tightExpiry)
	assert.Len(t, files, 1)
	assert.Empty(t, fallback)

	mediaURL := files[0].URL
	assert.Contains(t, mediaURL, "http://")

	beforeInfos, err := w.attachmentStore().List(msgID)
	if err != nil {
		t.Fatal(err)
	}

	assert.Len(t, beforeInfos, 1)

	w.emitChatPost(&whatsappclient.ChatMessage{
		ID:        "WA-MEDIA-CAP-EDIT-1",
		TargetID:  waID,
		ConvID:    peerJID,
		SenderJID: peerJID,
		Timestamp: now.UnixMilli(),
		Text:      "updated caption",
		Attachments: []whatsappclient.Attachment{
			{ContentType: "image/jpeg"}, // non-downloadable caption-edit stub (Filename == "")
		},
	}, eventPostEdited, false)

	afterInfos, err := w.attachmentStore().List(msgID)
	if err != nil {
		t.Fatal(err)
	}

	assert.Len(t, afterInfos, 1)
	assert.Equal(t, beforeInfos[0].Filename, afterInfos[0].Filename)

	status, _, body := doWhatsAppMediaGet(t, mediaURL)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, []byte("jpeg-bytes"), body)
}

func TestWhatsAppEmptyCaptionEditTightensHistoryAndPreventsResurrection(t *testing.T) {
	w, wc := newTestWhatsApp(t)

	const (
		peerJID = "15550100888@s.whatsapp.net"
		waID1   = "WA-EMPTY-EDIT-LIVE-1"
		waID2   = "WA-EMPTY-EDIT-EXPIRED-2"
	)

	wc.CacheUser(&whatsappclient.User{JID: peerJID, PushName: "Alice"})
	w.rebuildNames()

	mgr, _ := newWhatsAppTestMediaManager(t)
	w.SetMediaRegistrar(mgr)
	w.isAttachmentDownloadableFn = func(a whatsappclient.Attachment) bool {
		return a.Filename != ""
	}
	w.downloadAttachmentFn = func(_ context.Context, _ whatsappclient.Attachment) ([]byte, error) {
		return []byte("jpeg-bytes"), nil
	}

	origAtts := []whatsappclient.Attachment{
		{Filename: "photo.jpg", ContentType: "image/jpeg", Size: 1234},
	}

	// 1. Live whatsappclient path: recordEditedMessage strips stub attachments so post.Attachments == nil.
	// Empty-caption edit must tighten msgMetaCache, w.history, and attachmentStore without revoking live media early,
	// remove blank entries from msgLastSentCache, and never resurrect expired media on repeated ListAttachments calls.
	msgID1 := encodeWhatsAppID(peerJID, waID1)
	now := time.Now()
	longExpiry := now.Add(45 * time.Second)

	files, _ := w.registerAttachments(msgID1, origAtts, longExpiry)
	assert.Len(t, files, 1)

	mediaURL := files[0].URL

	w.msgMetaCache.Add(msgID1, msgMeta{convID: peerJID, waMsgID: waID1, authorJID: peerJID, expiresAt: longExpiry})
	w.msgLastSentCache.Add(msgID1, lastSentEntry{text: "old caption", expiresAt: longExpiry})
	w.history.add(peerJID, historyEntry{
		event:     &bridge.Event{Type: eventDirectMessage, Data: &bridge.DirectMessageEvent{Text: "old caption", Files: files}},
		msgID:     msgID1,
		waMsgID:   waID1,
		authorJID: peerJID,
		text:      "old caption",
		createAt:  now.Add(-5 * time.Second).UnixMilli(),
		expiresAt: longExpiry,
	})
	w.getCachedMessageFn = func(_, id string) *whatsappclient.ChatMessage {
		return &whatsappclient.ChatMessage{
			ID:               id,
			ConvID:           peerJID,
			SenderJID:        peerJID,
			Timestamp:        time.Now().UnixMilli(),
			ExpiresInSeconds: 600,
			Attachments:      origAtts,
		}
	}

	// ~350ms remaining so live media stays valid immediately after edit and expires deterministically after sleep.
	tighterTS := time.Now().Add(-650 * time.Millisecond)
	w.emitChatPost(&whatsappclient.ChatMessage{
		ID:               "WA-EMPTY-EDIT-1",
		TargetID:         waID1,
		ConvID:           peerJID,
		SenderJID:        peerJID,
		Timestamp:        tighterTS.UnixMilli(),
		ExpiresInSeconds: 1,
		Text:             "",
		Attachments:      nil,
	}, eventPostEdited, false)

	updatedMeta, ok := w.msgMetaCache.Peek(msgID1)
	assert.True(t, ok)
	assert.True(t, updatedMeta.expiresAt.Before(longExpiry), "empty-caption edit must tighten msgMetaCache expiry")

	histEntry, ok := w.history.get(peerJID, msgID1)
	assert.True(t, ok)
	assert.True(t, histEntry.expiresAt.Before(longExpiry), "empty-caption edit must tighten history expiry")
	assert.Empty(t, histEntry.text, "empty-caption edit must clear stale caption in history")

	liveHistDM, ok := histEntry.event.Data.(*bridge.DirectMessageEvent)
	assert.True(t, ok)
	assert.Len(t, liveHistDM.Files, 1, "empty-caption edit must preserve live media Files in history")

	quotedLive, err := w.GetPost(t.Context(), peerJID, msgID1)
	if err != nil {
		t.Fatal(err)
	}

	assert.NotContains(t, quotedLive.Text, "old caption")

	_, hasLastSent := w.msgLastSentCache.Peek(msgID1)
	assert.False(t, hasLastSent, "empty-caption edit with no attachment text must remove blank msgLastSentCache entry")

	status, _, body := doWhatsAppMediaGet(t, mediaURL)
	assert.Equal(t, http.StatusOK, status, "live media must remain downloadable until tightened expiry elapses")
	assert.Equal(t, []byte("jpeg-bytes"), body)

	time.Sleep(420 * time.Millisecond)

	for attempt := range 2 {
		_, err := w.ListAttachments(t.Context(), msgID1)
		if !errors.Is(err, bridge.ErrAttachmentExpired) && !errors.Is(err, bridge.ErrAttachmentNotFound) {
			t.Fatalf("attempt %d: expected expired/not-found after tightened expiry, got %v", attempt+1, err)
		}
	}

	// 2. Already-expired empty-caption edit immediately prunes history, msgMetaCache, msgLastSentCache,
	// and revokes attachmentStore so repeated ListAttachments calls cannot resurrect from history.
	msgID2 := encodeWhatsAppID(peerJID, waID2)
	_, _ = w.registerAttachments(msgID2, origAtts, longExpiry)
	w.msgMetaCache.Add(msgID2, msgMeta{convID: peerJID, waMsgID: waID2, authorJID: peerJID, expiresAt: longExpiry})
	w.msgLastSentCache.Add(msgID2, lastSentEntry{text: "old caption 2", expiresAt: longExpiry})
	w.history.add(peerJID, historyEntry{
		event:     &bridge.Event{Type: eventDirectMessage, Data: &bridge.DirectMessageEvent{Text: "old caption 2"}},
		msgID:     msgID2,
		waMsgID:   waID2,
		authorJID: peerJID,
		text:      "old caption 2",
		createAt:  now.Add(-10 * time.Second).UnixMilli(),
		expiresAt: longExpiry,
	})

	w.emitChatPost(&whatsappclient.ChatMessage{
		ID:               "WA-EMPTY-EDIT-2",
		TargetID:         waID2,
		ConvID:           peerJID,
		SenderJID:        peerJID,
		Timestamp:        time.Now().Add(-5 * time.Second).UnixMilli(),
		ExpiresInSeconds: 1,
		Text:             "",
		Attachments:      nil,
	}, eventPostEdited, false)

	_, hasHist2 := w.history.get(peerJID, msgID2)
	assert.False(t, hasHist2, "already-expired empty-caption edit must immediately prune history")

	_, hasMeta2 := w.msgMetaCache.Peek(msgID2)
	assert.False(t, hasMeta2, "already-expired empty-caption edit must remove msgMetaCache")

	_, hasLastSent2 := w.msgLastSentCache.Peek(msgID2)
	assert.False(t, hasLastSent2, "already-expired empty-caption edit must remove msgLastSentCache")

	for attempt := range 2 {
		_, err := w.ListAttachments(t.Context(), msgID2)
		if !errors.Is(err, bridge.ErrAttachmentNotFound) {
			t.Fatalf("attempt %d: expected ErrAttachmentNotFound without resurrection, got %v", attempt+1, err)
		}
	}
}

func TestWhatsAppDeleteSummaryAndHistoryTombstone(t *testing.T) {
	for _, tc := range []struct {
		name      string
		unicode   bool
		tombstone string
		suffix    string
	}{
		{name: "unicode enabled", unicode: true, tombstone: "\x1d(🗑️deleted)\x1d", suffix: " \x1d(🗑️deleted)\x1d"},
		{name: "unicode disabled", unicode: false, tombstone: "\x1d(deleted)\x1d", suffix: " \x1d(deleted)\x1d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")
			tomlCfg := fmt.Sprintf("[whatsapp]\nUnicode = %t\nShortenRepliesTo = 20\nDisableDefaultMentions = true\n", tc.unicode)

			err := os.WriteFile(cfgPath, []byte(tomlCfg), 0o600)
			if err != nil {
				t.Fatal(err)
			}

			cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-wa-del", pflag.ContinueOnError))
			if err != nil {
				t.Fatal(err)
			}

			w, wc := newTestWhatsApp(t)
			w.cfg = cfg

			const (
				convID = "1203630099@g.us"
				alice  = "alice@s.whatsapp.net"
			)

			wc.CacheUser(&whatsappclient.User{JID: alice, ContactName: "Alice"})
			wc.Users.SetGroup(&whatsappclient.Group{ID: convID, Title: "Ops", Members: []string{"me@s.whatsapp.net", alice}})
			w.rebuildNames()

			// 1. Inbound post -> edit -> delete recovers latest edited text without double suffix,
			// while historyStore retains only the clean tombstone and clears searchable text.
			now := time.Now().UnixMilli()
			w.dispatchClientMessage(&whatsappclient.Message{
				Type: whatsappclient.EventPosted,
				Post: &whatsappclient.ChatMessage{
					ID:        "WA_EDIT_DEL",
					ConvID:    convID,
					IsGroup:   true,
					SenderJID: alice,
					Text:      "draft secret",
					Timestamp: now,
				},
			})
			w.dispatchClientMessage(&whatsappclient.Message{
				Type: whatsappclient.EventPostEdited,
				Post: &whatsappclient.ChatMessage{
					ID:        "WA_EDIT_EVT",
					TargetID:  "WA_EDIT_DEL",
					ConvID:    convID,
					IsGroup:   true,
					SenderJID: alice,
					Text:      "final @all secret",
					Timestamp: now + 100,
				},
			})
			_ = drainBridgeEvents(w.eventChan)

			w.dispatchClientMessage(&whatsappclient.Message{
				Type: whatsappclient.EventPostDeleted,
				Post: &whatsappclient.ChatMessage{
					ID:              "WA_DEL_1",
					TargetID:        "WA_EDIT_DEL",
					TargetAuthorJID: alice,
					ConvID:          convID,
					IsGroup:         true,
					SenderJID:       alice,
					Timestamp:       now + 200,
				},
			})

			evs := drainBridgeEvents(w.eventChan)
			if assert.Len(t, evs, 1) {
				cm, ok := evs[0].Data.(*bridge.ChannelMessageEvent)
				assert.True(t, ok)
				assert.Equal(t, eventPostDeleted, cm.Event)
				assert.Equal(t, "final "+utils.SanitizeDefaultMentions("@all", tc.unicode)+" secret"+tc.suffix, cm.Text)
			}

			hist := w.GetPosts(t.Context(), convID, 10)
			if assert.Len(t, hist, 1) {
				cm, ok := hist[0].Data.(*bridge.ChannelMessageEvent)
				assert.True(t, ok)
				assert.Equal(t, tc.tombstone, cm.Text)
			}

			assert.Empty(t, w.SearchPosts(t.Context(), "secret"))
			assert.Empty(t, w.SearchPosts(t.Context(), "deleted"))

			// 2. Duplicate delete on already-deleted message emits clean tombstone (no double suffix).
			w.dispatchClientMessage(&whatsappclient.Message{
				Type: whatsappclient.EventPostDeleted,
				Post: &whatsappclient.ChatMessage{
					ID:              "WA_DEL_DUP",
					TargetID:        "WA_EDIT_DEL",
					TargetAuthorJID: alice,
					ConvID:          convID,
					IsGroup:         true,
					SenderJID:       alice,
					Timestamp:       now + 300,
				},
			})

			evs = drainBridgeEvents(w.eventChan)
			if assert.Len(t, evs, 1) {
				cm, ok := evs[0].Data.(*bridge.ChannelMessageEvent)
				assert.True(t, ok)
				assert.Equal(t, tc.tombstone, cm.Text)
			}

			// 3. Uncached and expired disappearing messages emit clean tombstone without leaking expired text.
			expID := encodeWhatsAppID(convID, "WA_EXP_DEL")
			w.history.convs[convID].entries = append(w.history.convs[convID].entries, historyEntry{
				event:     &bridge.Event{Type: eventChannelMessage, Data: &bridge.ChannelMessageEvent{Text: "expired secret"}},
				msgID:     expID,
				waMsgID:   "WA_EXP_DEL",
				text:      "expired secret",
				authorJID: alice,
				isGroup:   true,
				createAt:  now - 5000,
				expiresAt: time.Now().Add(-time.Second),
			})

			for _, targetID := range []string{"WA_UNCACHED", "WA_EXP_DEL"} {
				w.dispatchClientMessage(&whatsappclient.Message{
					Type: whatsappclient.EventPostDeleted,
					Post: &whatsappclient.ChatMessage{
						ID:        "WA_DEL_" + targetID,
						TargetID:  targetID,
						ConvID:    convID,
						IsGroup:   true,
						SenderJID: alice,
						Timestamp: now + 400,
					},
				})

				evs = drainBridgeEvents(w.eventChan)
				if assert.Len(t, evs, 1) {
					cm, ok := evs[0].Data.(*bridge.ChannelMessageEvent)
					assert.True(t, ok)
					assert.Equal(t, tc.tombstone, cm.Text)
				}
			}

			// 4. Local delete of outbound /me CTCP ACTION unwraps cleanly for live summary and tombstones history.
			sentID := w.recordSentMessage(&whatsappclient.ChatMessage{
				ID:        "WA_ME_ACT",
				ConvID:    convID,
				IsGroup:   true,
				SenderJID: "me@s.whatsapp.net",
				Timestamp: now + 500,
			}, convID, true, "\x01ACTION waves hello\x01", "")
			w.updateLocalHistory(msgMeta{
				convID:    convID,
				waMsgID:   "WA_ME_ACT",
				authorJID: "me@s.whatsapp.net",
				isGroup:   true,
			}, "", eventPostDeleted)

			evs = drainBridgeEvents(w.eventChan)
			if assert.Len(t, evs, 1) {
				cm, ok := evs[0].Data.(*bridge.ChannelMessageEvent)
				assert.True(t, ok)
				assert.Equal(t, "waves hello"+tc.suffix, cm.Text)
			}

			entry, found := w.history.get(convID, sentID)
			assert.True(t, found)
			assert.True(t, entry.deleted)
			assert.Empty(t, entry.text)

			entryCM, ok := entry.event.Data.(*bridge.ChannelMessageEvent)
			assert.True(t, ok)
			assert.Equal(t, tc.tombstone, entryCM.Text)

			// 5. Long message delete summary honors ShortenRepliesTo while historyStore keeps tombstone.
			w.dispatchClientMessage(&whatsappclient.Message{
				Type: whatsappclient.EventPosted,
				Post: &whatsappclient.ChatMessage{
					ID:        "WA_LONG_DEL",
					ConvID:    convID,
					IsGroup:   true,
					SenderJID: alice,
					Text:      "this message is definitely longer than twenty characters",
					Timestamp: now + 600,
				},
			})
			_ = drainBridgeEvents(w.eventChan)

			w.dispatchClientMessage(&whatsappclient.Message{
				Type: whatsappclient.EventPostDeleted,
				Post: &whatsappclient.ChatMessage{
					ID:        "WA_DEL_LONG",
					TargetID:  "WA_LONG_DEL",
					ConvID:    convID,
					IsGroup:   true,
					SenderJID: alice,
					Timestamp: now + 700,
				},
			})

			evs = drainBridgeEvents(w.eventChan)
			if assert.Len(t, evs, 1) {
				cm, ok := evs[0].Data.(*bridge.ChannelMessageEvent)
				assert.True(t, ok)
				assert.True(t, strings.HasSuffix(cm.Text, tc.suffix))
				assert.NotContains(t, cm.Text, "characters")
			}
		})
	}
}

func TestWhatsAppDeleteTombstoneGuardsAndSuppressedOwn(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[whatsapp]\nUnicode = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-wa-del-guards", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	w, wc := newTestWhatsApp(t)
	w.cfg = cfg

	const (
		convID    = "1203630098@g.us"
		alice     = "alice@s.whatsapp.net"
		tombstone = "\x1d(🗑️deleted)\x1d"
		suffix    = " \x1d(🗑️deleted)\x1d"
	)

	wc.CacheUser(&whatsappclient.User{JID: alice, ContactName: "Alice"})
	wc.Users.SetGroup(&whatsappclient.Group{ID: convID, Title: "Ops", Members: []string{"me@s.whatsapp.net", alice}})
	w.rebuildNames()

	now := time.Now().UnixMilli()

	// 1. Out-of-order edit after delete must not overwrite the deleted tombstone in historyStore.
	delTargetID := encodeWhatsAppID(convID, "WA_DEL_FIRST")
	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_DEL_FIRST",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: alice,
			Text:      "initial secret",
			Timestamp: now,
		},
	})
	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPostDeleted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_DEL_EVT_1",
			TargetID:  "WA_DEL_FIRST",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: alice,
			Timestamp: now + 100,
		},
	})
	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPostEdited,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_LATE_EDIT",
			TargetID:  "WA_DEL_FIRST",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: alice,
			Text:      "resurrected secret",
			Timestamp: now + 200,
		},
	})

	_ = drainBridgeEvents(w.eventChan)

	lateEntry, found := w.history.get(convID, delTargetID)
	assert.True(t, found)
	assert.True(t, lateEntry.deleted)
	assert.Empty(t, lateEntry.text)

	lateCM, ok := lateEntry.event.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, tombstone, lateCM.Text)
	assert.Empty(t, w.SearchPosts(t.Context(), "resurrected"))

	// 2. Attachment-only message delete shows attachment metadata live while tombstoning history.
	attID := encodeWhatsAppID(convID, "WA_ATT_ONLY")
	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_ATT_ONLY",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: alice,
			Timestamp: now + 300,
			Attachments: []whatsappclient.Attachment{{
				Filename:    "spec.pdf",
				ContentType: "application/pdf",
				Size:        2048,
			}},
		},
	})

	_ = drainBridgeEvents(w.eventChan)

	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPostDeleted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_DEL_ATT",
			TargetID:  "WA_ATT_ONLY",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: alice,
			Timestamp: now + 400,
		},
	})

	evs := drainBridgeEvents(w.eventChan)
	if assert.Len(t, evs, 1) {
		cm, ok := evs[0].Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Contains(t, cm.Text, "spec.pdf")
		assert.True(t, strings.HasSuffix(cm.Text, suffix))
	}

	attEntry, found := w.history.get(convID, attID)
	assert.True(t, found)
	assert.True(t, attEntry.deleted)
	assert.Empty(t, attEntry.text)

	attCM, ok := attEntry.event.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, tombstone, attCM.Text)
	assert.Empty(t, attCM.Files)
	assert.Empty(t, w.SearchPosts(t.Context(), "spec.pdf"))

	// 3. DisableShowOwnModified suppresses live own remote/local deletes while tombstoning historyStore.
	supPath := filepath.Join(t.TempDir(), "sup.toml")

	err = os.WriteFile(supPath, []byte("[whatsapp]\nUnicode = true\nDisableShowOwnModified = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	supCfg, err := config.Load(supPath, pflag.NewFlagSet("test-wa-sup", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	w.cfg = supCfg

	ownRemID := w.recordSentMessage(&whatsappclient.ChatMessage{
		ID:        "WA_OWN_REM",
		ConvID:    convID,
		IsGroup:   true,
		SenderJID: "me@s.whatsapp.net",
		Timestamp: now + 500,
	}, convID, true, "own remote secret", "")
	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPostDeleted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_DEL_OWN_REM",
			TargetID:  "WA_OWN_REM",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: "me@s.whatsapp.net",
			Timestamp: now + 600,
		},
	})

	ownLocID := w.recordSentMessage(&whatsappclient.ChatMessage{
		ID:        "WA_OWN_LOC",
		ConvID:    convID,
		IsGroup:   true,
		SenderJID: "me@s.whatsapp.net",
		Timestamp: now + 700,
	}, convID, true, "own local secret", "")
	w.updateLocalHistory(msgMeta{
		convID:    convID,
		waMsgID:   "WA_OWN_LOC",
		authorJID: "me@s.whatsapp.net",
		isGroup:   true,
	}, "", eventPostDeleted)

	assert.Empty(t, drainBridgeEvents(w.eventChan))

	for _, id := range []string{ownRemID, ownLocID} {
		e, ok := w.history.get(convID, id)
		assert.True(t, ok)
		assert.True(t, e.deleted)
		assert.Empty(t, e.text)

		cm, ok := e.event.Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Equal(t, tombstone, cm.Text)
	}

	assert.Empty(t, w.SearchPosts(t.Context(), "own remote"))
	assert.Empty(t, w.SearchPosts(t.Context(), "own local"))
}

func TestWhatsAppRedactMessageLogs(t *testing.T) {
	const secretErr = "whatsapp stream error: confidential-dm-context"

	ourlog := initLogger(&config.RuntimeConfig{GlobalConfig: config.GlobalConfig{Debug: true}})
	prevOut := ourlog.Out
	prevLevel := ourlog.GetLevel()

	var logBuf bytes.Buffer

	ourlog.SetOutput(&logBuf)
	ourlog.SetLevel(logrus.DebugLevel)
	t.Cleanup(func() {
		ourlog.SetOutput(prevOut)
		ourlog.SetLevel(prevLevel)
	})

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("RedactMessageLogs = \"content\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfgOn, err := config.Load(cfgPath, pflag.NewFlagSet("test-wa-redact-on", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfgOn.Close)

	w := &WhatsApp{cfg: cfgOn}
	w.handleDisconnected(errors.New(secretErr))
	assert.NotContains(t, logBuf.String(), secretErr)
	assert.Contains(t, logBuf.String(), "WhatsApp disconnected: [redacted,")

	logBuf.Reset()
	cfgOn.Close()

	err = os.WriteFile(cfgPath, []byte("RedactMessageLogs = \"off\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfgOff, err := config.Load(cfgPath, pflag.NewFlagSet("test-wa-redact-off", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfgOff.Close)

	w.cfg = cfgOff
	w.handleDisconnected(errors.New(secretErr))
	assert.Contains(t, logBuf.String(), secretErr)
}
