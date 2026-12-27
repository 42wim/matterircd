package googlechat

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/googlechatclient"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func loadTestGoogleChatConfig(t *testing.T, tomlContent string) *config.Config {
	t.Helper()

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(tomlContent), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	return cfg
}

func TestGoogleChatLogoutOrderingAndCallbackGuards(t *testing.T) {
	cfg := loadTestGoogleChatConfig(t, "")
	bridgeCtx, bridgeCancel := context.WithCancel(t.Context())
	evCh := make(chan *bridge.Event, 4)

	g := &GoogleChat{
		cfg:       cfg,
		ctx:       bridgeCtx,
		cancel:    bridgeCancel,
		done:      make(chan struct{}),
		eventChan: evCh,
		chanByID:  make(map[string]string),
		idByChan:  make(map[string]string),
		nickByID:  make(map[string]string),
		idByNick:  make(map[string]string),
	}
	g.connected.Store(true)

	disconnectCalls := 0
	connectCalls := 0

	gc := g.buildClient(cfg.Current(), bridge.Credentials{}, func() {
		connectCalls++
	}, func(_ error) {
		disconnectCalls++
	}, nil)
	g.gc = gc

	err := g.Logout(t.Context())
	if err != nil {
		t.Fatalf("unexpected Logout error: %v", err)
	}

	assert.True(t, g.loggedOut.Load())
	assert.False(t, g.connected.Load())

	if g.ctx.Err() == nil {
		t.Fatal("expected bridge context to be canceled after Logout")
	}

	select {
	case ev := <-evCh:
		assert.Equal(t, "logout", ev.Type)
		_, ok := ev.Data.(*bridge.LogoutEvent)
		assert.True(t, ok)
	default:
		t.Fatal("expected LogoutEvent to be emitted")
	}

	// Late EventConnected or OnWsConnect/OnWsDisconnect after Logout must be ignored.
	g.handleConnected()
	assert.False(t, g.connected.Load())
	assert.False(t, g.Connected())

	// Even if a concurrent handleConnected flips connected=true after loggedOut=true,
	// Connected() must still report false.
	g.connected.Store(true)
	assert.False(t, g.Connected())

	gc.OnWsConnect()
	gc.OnWsDisconnect(errors.New("transient disconnect"))
	assert.Equal(t, 0, connectCalls)
	assert.Equal(t, 0, disconnectCalls)
}

func TestGoogleChatHandlePostDeletedRecoversCachedAuthor(t *testing.T) {
	parentCache, _ := lru.New[string, CachedPost](16)
	metaCache, _ := lru.New[string, msgMeta](16)
	evCh := make(chan *bridge.Event, 4)
	cfg := loadTestGoogleChatConfig(t, "[googlechat]\nDisableShowOwnModified = true\n")

	gc := googlechatclient.New(googlechatclient.Credentials{})
	gc.User = &googlechatclient.User{ID: "me-1", DisplayName: "Me"}
	_ = gc.Logout(t.Context())

	g := &GoogleChat{
		gc:             gc,
		cfg:            cfg,
		ctx:            t.Context(),
		eventChan:      evCh,
		msgParentCache: parentCache,
		msgMetaCache:   metaCache,
		nickByID:       map[string]string{"u1": "alice", "me-1": "me"},
	}

	// Case 1: another user's deleted post arrives with empty FromID and empty ContentText.
	encodedID := encodeGoogleChatID("raw-del-1")
	parentCache.Add(encodedID, CachedPost{
		ParentUser: &bridge.UserInfo{User: "u1", Nick: "alice", Real: "Alice"},
		ReplyMsg:   "recovered text",
	})

	g.handlePostDeleted(&googlechatclient.Message{
		Post: &googlechatclient.ChatMessage{
			ID:             "raw-del-1",
			ConversationID: "space/AAA",
		},
	})

	select {
	case ev := <-evCh:
		cm, ok := ev.Data.(*bridge.ChannelMessageEvent)
		if !ok {
			t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
		}

		if cm.Sender == nil {
			t.Fatal("expected non-nil Sender")
		}

		assert.Equal(t, "u1", cm.Sender.User)
		assert.Contains(t, cm.Text, "recovered text")
	default:
		t.Fatal("expected post_deleted event with recovered author")
	}

	// Case 2: own deleted post arrives with empty FromID; recovered author triggers DisableShowOwnModified.
	ownEncoded := encodeGoogleChatID("raw-del-own")
	parentCache.Add(ownEncoded, CachedPost{
		ParentUser: &bridge.UserInfo{User: "me-1", Nick: "me", Real: "Me"},
		ReplyMsg:   "own text",
	})

	g.handlePostDeleted(&googlechatclient.Message{
		Post: &googlechatclient.ChatMessage{
			ID:             "raw-del-own",
			ConversationID: "space/AAA",
		},
	})

	assert.False(t, parentCache.Contains(ownEncoded))

	select {
	case ev := <-evCh:
		t.Fatalf("expected own delete to be suppressed by DisableShowOwnModified, got %+v", ev)
	default:
	}
}

func TestGoogleChatResolveUserInfoDoesNotPoisonCacheOnError(t *testing.T) {
	gc := googlechatclient.New(googlechatclient.Credentials{})
	_ = gc.Logout(t.Context())

	g := &GoogleChat{
		gc:       gc,
		ctx:      t.Context(),
		nickByID: make(map[string]string),
		idByNick: make(map[string]string),
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	info := g.resolveUserInfo(canceledCtx, "u-transient", "Fallback Name")
	if info == nil {
		t.Fatal("expected fallback UserInfo")
	}

	assert.Equal(t, "u-transient", info.User)
	assert.Equal(t, "Fallback Name", info.Real)

	// Because ResolveUsers errored, the client user cache must remain clean so future calls can retry.
	assert.Nil(t, gc.GetUser("u-transient"))
}

func TestGoogleChatResolveOrCreateDMChannelIDUsesCachedSelfNote(t *testing.T) {
	dmCache, _ := lru.New[string, string](16)
	gc := googlechatclient.New(googlechatclient.Credentials{})
	gc.User = &googlechatclient.User{ID: "me-1", DisplayName: "Me"}
	_ = gc.Logout(t.Context())

	dmCache.Add("me-1", "dm/self-note-123")

	g := &GoogleChat{
		gc:             gc,
		dmChannelCache: dmCache,
	}

	convID, err := g.resolveOrCreateDMChannelID(t.Context(), "me-1")
	if err != nil {
		t.Fatalf("unexpected resolveOrCreateDMChannelID error: %v", err)
	}

	assert.Equal(t, "dm/self-note-123", convID)
}

func TestGoogleChatHiddenChannelsExcludedFromNamesAndCount(t *testing.T) {
	g := &GoogleChat{
		chanByID: make(map[string]string),
		idByChan: make(map[string]string),
		nickByID: make(map[string]string),
		idByNick: make(map[string]string),
	}

	convs := []*googlechatclient.Conversation{
		{ID: "space/AAA", Type: googlechatclient.ConversationSpace, DisplayName: "General", IsHidden: true},
		{ID: "space/BBB", Type: googlechatclient.ConversationSpace, DisplayName: "General", IsHidden: false},
	}

	g.namesMu.Lock()
	g.rebuildChannelNamesLocked(convs)
	g.namesMu.Unlock()

	// Hidden Space must not hold the "general" slug or force a hash suffix on the active Space.
	assert.Equal(t, "general", g.chanByID["space/BBB"])
	assert.Empty(t, g.chanByID["space/AAA"])
	assert.Equal(t, "space/BBB", g.idByChan["general"])

	// evictDMChannelCache removes only entries matching the parted conversation.
	g.dmChannelCache, _ = lru.New[string, string](16)
	g.dmChannelCache.Add("u1", "dm/111")
	g.dmChannelCache.Add("u2", "dm/222")
	g.evictDMChannelCache("dm/111")

	_, hasU1 := g.dmChannelCache.Get("u1")
	gotU2, hasU2 := g.dmChannelCache.Get("u2")

	assert.False(t, hasU1)
	assert.True(t, hasU2)
	assert.Equal(t, "dm/222", gotU2)
}

func TestGoogleChatStatusUserReturnsErrorWithoutDoubleRPC(t *testing.T) {
	gc := googlechatclient.New(googlechatclient.Credentials{})
	_ = gc.Logout(t.Context())

	g := &GoogleChat{
		gc:  gc,
		ctx: t.Context(),
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	status, err := g.StatusUser(canceledCtx, "u-1")
	assert.Empty(t, status)

	if err == nil {
		t.Fatal("expected error from StatusUser with canceled context")
	}
}

func TestGoogleChatHasCustomStatusCacheOnlyAndActivityRefresher(t *testing.T) {
	gc := googlechatclient.New(googlechatclient.Credentials{})
	_ = gc.Logout(t.Context())

	g := &GoogleChat{
		gc:  gc,
		ctx: t.Context(),
	}

	var br bridge.Bridger = g

	_, implementsRefresher := br.(bridge.ActivityRefresher)
	assert.True(t, implementsRefresher)

	// Uncached user returns false immediately without performing network RPCs on aborted client.
	assert.False(t, g.HasCustomStatus("u-uncached"))
	assert.False(t, g.HasCustomStatus(""))

	var uninit GoogleChat

	err := uninit.RefreshActivity(t.Context())
	if err == nil {
		t.Fatal("expected error from RefreshActivity when client is nil")
	}
}

func TestGoogleChatHandleMemberChangeUsesRebuiltNicks(t *testing.T) {
	evCh := make(chan *bridge.Event, 4)
	gc := googlechatclient.New(googlechatclient.Credentials{})
	_ = gc.Logout(t.Context())

	gc.CacheUser(&googlechatclient.User{ID: "u-200", DisplayName: "Alex"})
	gc.CacheUser(&googlechatclient.User{ID: "u-100", DisplayName: "Alex"})

	g := &GoogleChat{
		gc:        gc,
		ctx:       t.Context(),
		eventChan: evCh,
		chanByID:  make(map[string]string),
		idByChan:  make(map[string]string),
		nickByID:  map[string]string{"u-200": "alex"},
		idByNick:  map[string]string{"alex": "u-200"},
	}

	g.handleMemberChange(&googlechatclient.Message{
		Channel: "space/AAA",
		UserID:  "u-200",
		Members: []string{"u-100"},
	}, true)

	select {
	case ev := <-evCh:
		addEv, ok := ev.Data.(*bridge.ChannelAddEvent)
		if !ok {
			t.Fatalf("expected ChannelAddEvent, got %T", ev.Data)
		}

		if len(addEv.Added) != 1 || addEv.Adder == nil {
			t.Fatalf("unexpected ChannelAddEvent payload: %+v", addEv)
		}

		// After deterministic ID-sorted rebuild, "u-100" owns "alex" and "u-200" gets the suffix.
		assert.Equal(t, g.nickForUserID("u-100"), addEv.Added[0].Nick)
		assert.Equal(t, g.nickForUserID("u-200"), addEv.Adder.Nick)
		assert.Equal(t, "alex", addEv.Added[0].Nick)
		assert.NotEqual(t, "alex", addEv.Adder.Nick)
	default:
		t.Fatal("expected channel_add event")
	}
}

func TestGoogleChatIRCChannelNameSkipsRebuildForMissingChannel(t *testing.T) {
	evCh := make(chan *bridge.Event, 4)
	gc := googlechatclient.New(googlechatclient.Credentials{})
	_ = gc.Logout(t.Context())

	g := &GoogleChat{
		gc:        gc,
		ctx:       t.Context(),
		eventChan: evCh,
		chanByID:  map[string]string{"space/existing": "existing"},
		idByChan:  map[string]string{"existing": "space/existing"},
		nickByID:  make(map[string]string),
		idByNick:  make(map[string]string),
	}

	// Missing channel returns raw ID without invoking rebuildNames (which would clear chanByID).
	assert.Equal(t, "space/missing", g.ircChannelName("space/missing"))
	assert.Equal(t, "existing", g.chanByID["space/existing"])

	// handleConversationUpdate on a missing channel emits no event.
	g.handleConversationUpdate(&googlechatclient.Message{Channel: "space/missing"})

	select {
	case ev := <-evCh:
		t.Fatalf("expected no event for missing conversation, got %+v", ev)
	default:
	}
}

func TestGoogleChatUserIdentAndHost(t *testing.T) {
	gc := googlechatclient.New(googlechatclient.Credentials{})
	gc.User = &googlechatclient.User{
		ID:          "100000000000000000001",
		DisplayName: "Test User",
		Email:       "test.user@example.com",
	}
	_ = gc.Logout(t.Context())

	g := &GoogleChat{
		gc:       gc,
		nickByID: make(map[string]string),
		idByNick: make(map[string]string),
	}

	me := g.GetMe()
	assert.Equal(t, "100000000000000000001", me.User)
	assert.Empty(t, me.Ident)
	assert.Equal(t, "chat.google.com", me.Host)

	customDomain := g.userToUserInfo(&googlechatclient.User{
		ID:          "100000000000000000002",
		DisplayName: "Other User",
		Email:       "other.user@example.net",
	})
	assert.Equal(t, "100000000000000000002", customDomain.User)
	assert.Empty(t, customDomain.Ident)
	assert.Equal(t, "chat.google.com", customDomain.Host)

	noEmail := g.userToUserInfo(&googlechatclient.User{
		ID:          "999000111",
		DisplayName: "Bot User",
		IsBot:       true,
	})
	assert.Equal(t, "999000111", noEmail.User)
	assert.Empty(t, noEmail.Ident)
	assert.Equal(t, "chat.google.com", noEmail.Host)

	firstLastFallback := g.userToUserInfo(&googlechatclient.User{
		ID:          "100000000000000000003",
		DisplayName: "   ",
		FirstName:   " Jane ",
		LastName:    " Doe ",
	})
	assert.Equal(t, "Jane Doe", firstLastFallback.Real)
	assert.Equal(t, "Jane Doe", firstLastFallback.DisplayName)
}

func TestGoogleChatPingProtocolRouting(t *testing.T) {
	nilBridge := &GoogleChat{}

	err := nilBridge.Ping(t.Context())
	if err == nil || err.Error() != "client not initialized" {
		t.Fatalf("expected client not initialized, got %v", err)
	}

	gc := googlechatclient.New(googlechatclient.Credentials{})
	_ = gc.Logout(t.Context())

	g := &GoogleChat{gc: gc}

	// Default and explicit "ws" route to WsPing (WebChannel stream ping).
	for _, proto := range [][]string{nil, {"WS"}} {
		err = g.Ping(t.Context(), proto...)
		if err == nil || err.Error() != "googlechatclient: webchannel not connected" {
			t.Fatalf("Ping(%v): expected webchannel not connected, got %v", proto, err)
		}
	}

	// "http" and "rest" route to HttpPing (protobuf REST ping).
	for _, proto := range []string{"http", "REST"} {
		err = g.Ping(t.Context(), proto)
		if err == nil || err.Error() != "googlechatclient: not connected" {
			t.Fatalf("Ping(%q): expected not connected, got %v", proto, err)
		}
	}
}

func TestGoogleChatGetChannelUsersRespectsContextCancelAndTopicSync(t *testing.T) {
	evCh := make(chan *bridge.Event, 4)
	cfg := loadTestGoogleChatConfig(t, "")

	gc := googlechatclient.New(googlechatclient.Credentials{})
	gc.User = &googlechatclient.User{ID: "me-1", DisplayName: "Me"}

	g := &GoogleChat{
		gc:        gc,
		cfg:       cfg,
		ctx:       t.Context(),
		done:      make(chan struct{}),
		eventChan: evCh,
		chanByID:  make(map[string]string),
		idByChan:  make(map[string]string),
		nickByID:  make(map[string]string),
		idByNick:  make(map[string]string),
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	users, err := g.GetChannelUsers(canceledCtx, "space-missing")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	assert.Nil(t, users)

	// Mark client aborted so ensureConversationSynced short-circuits without network I/O
	// while verifying handleTopicChange runs ensureConversationSynced and emits channel_topic.
	_ = gc.Logout(t.Context())

	g.handleTopicChange(&googlechatclient.Message{
		Channel: "space-topic",
		UserID:  "u1",
		Topic:   "updated topic",
	})

	select {
	case ev := <-evCh:
		assert.Equal(t, "channel_topic", ev.Type)

		topicEv, ok := ev.Data.(*bridge.ChannelTopicEvent)
		if assert.True(t, ok) {
			assert.Equal(t, "space-topic", topicEv.ChannelID)
			assert.Equal(t, "updated topic", topicEv.Text)
		}
	default:
		t.Fatal("expected channel_topic event")
	}
}

func TestGoogleChatTypingLogExclusions(t *testing.T) {
	cfg := loadTestGoogleChatConfig(t, `
EnableTyping = true

[googlechat]
LogExcludeUsers = ["u-bot-id"]
LogExcludeChannels = ["#noisy-space"]
`)

	evCh := make(chan *bridge.Event, 8)

	gc := googlechatclient.New(googlechatclient.Credentials{})
	gc.User = &googlechatclient.User{ID: "u-me", DisplayName: "Me"}
	gc.CacheUser(&googlechatclient.User{ID: "u-bot-id", DisplayName: "FluxBot"})
	gc.CacheUser(&googlechatclient.User{ID: "u-alice", DisplayName: "Alice"})
	_ = gc.Logout(t.Context())

	g := &GoogleChat{
		gc:        gc,
		cfg:       cfg,
		ctx:       t.Context(),
		done:      make(chan struct{}),
		eventChan: evCh,
		chanByID:  map[string]string{"space/noisy": "noisy-space", "space/ops": "ops"},
		idByChan:  map[string]string{"noisy-space": "space/noisy", "ops": "space/ops"},
		nickByID:  map[string]string{"u-bot-id": "FluxBot", "u-alice": "Alice"},
		idByNick:  map[string]string{"fluxbot": "u-bot-id", "alice": "u-alice"},
	}

	prevLogger := logger

	var logBuf bytes.Buffer

	testLog := logrus.New()
	testLog.SetOutput(&logBuf)
	testLog.SetLevel(logrus.TraceLevel)
	logger = testLog.WithField("prefix", "bridge/googlechat")

	t.Cleanup(func() {
		logger = prevLogger
	})

	// handleTyping suppresses trace for excluded user ID and excluded channel, while still emitting TypingEvent.
	g.handleTyping(&googlechatclient.Message{Channel: "space/ops", UserID: "u-bot-id", Username: "FluxBot"})
	assert.Empty(t, logBuf.String())
	assert.Len(t, evCh, 1)
	<-evCh

	g.handleTyping(&googlechatclient.Message{Channel: "space/noisy", UserID: "u-alice", Username: "Alice"})
	assert.Empty(t, logBuf.String())
	assert.Len(t, evCh, 1)
	<-evCh

	g.handleTyping(&googlechatclient.Message{Channel: "space/ops", UserID: "u-alice", Username: "Alice"})
	assert.Contains(t, logBuf.String(), "Received typing from Alice")
	assert.Len(t, evCh, 1)
	<-evCh

	// Nil logger must not panic in handleTyping.
	logger = nil

	g.handleTyping(&googlechatclient.Message{Channel: "space/ops", UserID: "u-alice", Username: "Alice"})
	assert.Len(t, evCh, 1)
	<-evCh

	// IsLogExcludedChannelID matches cached Space name and channel ID read-only without rebuilding chanByID.
	assert.True(t, g.IsLogExcludedChannelID("space/noisy"))
	assert.False(t, g.IsLogExcludedChannelID("space/ops"))
	assert.False(t, g.IsLogExcludedChannelID("space/uncached"))

	// cachedIRCChannelName falls back to sanitized/truncated DisplayName and unnamed group member slugs
	// read-only without populating chanByID.
	longDisplay := "Very Long Space Name " + strings.Repeat("alerts-", 15)
	longName := g.cachedIRCChannelName("space/long", &googlechatclient.Conversation{
		ID:          "space/long",
		Type:        googlechatclient.ConversationSpace,
		DisplayName: longDisplay,
	})
	assert.LessOrEqual(t, len(longName), maxIRCChannelNameLen)
	assert.True(t, strings.HasPrefix(longName, "very-long-space-name-"))

	groupName := g.cachedIRCChannelName("space/group", &googlechatclient.Conversation{
		ID:      "space/group",
		Type:    googlechatclient.ConversationGroupDM,
		Members: []string{"u-alice", "u-bot-id"},
	})
	assert.Equal(t, "alice-fluxbot", groupName)

	g.namesMu.RLock()
	_, rebuiltLong := g.chanByID["space/long"]
	_, rebuiltGroup := g.chanByID["space/group"]
	g.namesMu.RUnlock()
	assert.False(t, rebuiltLong)
	assert.False(t, rebuiltGroup)
}

func TestGoogleChatResolveUserInfoRebuildsNamesAndEmitsUserUpdate(t *testing.T) {
	gc := googlechatclient.New(googlechatclient.Credentials{})
	_ = gc.Logout(t.Context())

	evCh := make(chan *bridge.Event, 4)
	g := &GoogleChat{
		gc:        gc,
		ctx:       t.Context(),
		eventChan: evCh,
		nickByID:  make(map[string]string),
		idByNick:  make(map[string]string),
		chanByID:  make(map[string]string),
		idByChan:  make(map[string]string),
	}
	g.connected.Store(true)

	// User previously fell back to user-<hash> (e.g. from an earlier empty stub).
	const uid = "u-recovered-1"

	fallbackNick := "user-" + shortHash(uid)

	g.namesMu.Lock()
	g.nickByID[uid] = fallbackNick
	g.idByNick[fallbackNick] = uid
	g.namesMu.Unlock()

	// Client cache now receives the resolved identity (matching ResolveUsers recovery).
	gc.CacheUser(&googlechatclient.User{
		ID:          uid,
		DisplayName: "Alice Example",
		Email:       "alice@example.com",
	})

	info := g.resolveUserInfo(t.Context(), uid, "")
	if info == nil {
		t.Fatal("expected resolved UserInfo")
	}

	assert.Equal(t, "alice", info.Nick)
	assert.Equal(t, "Alice Example", info.Real)

	g.namesMu.RLock()
	assert.Equal(t, "alice", g.nickByID[uid])
	assert.Equal(t, uid, g.idByNick["alice"])
	g.namesMu.RUnlock()

	select {
	case ev := <-evCh:
		assert.Equal(t, "user_updated", ev.Type)

		upd, ok := ev.Data.(*bridge.UserUpdateEvent)
		if !ok || upd.User == nil {
			t.Fatalf("unexpected UserUpdateEvent payload: %#v", ev.Data)
		}

		assert.Equal(t, "alice", upd.User.Nick)
		assert.Equal(t, uid, upd.User.User)
	default:
		t.Fatal("expected user_updated event after recovering from fallback nick")
	}

	// Subsequent lookup for the already-resolved user must not emit duplicate user_updated.
	info2 := g.resolveUserInfo(t.Context(), uid, "")
	assert.Equal(t, "alice", info2.Nick)
	assert.Empty(t, evCh)

	// Recovering a previously uncached user (oldNick == "") also rebuilds and notifies IRC.
	const uid2 = "u-recovered-2"

	gc.CacheUser(&googlechatclient.User{
		ID:          uid2,
		DisplayName: "Bob Example",
	})

	infoBob := g.resolveUserInfo(t.Context(), uid2, "")
	assert.Equal(t, "bob.example", infoBob.Nick)

	select {
	case ev := <-evCh:
		assert.Equal(t, "user_updated", ev.Type)
	default:
		t.Fatal("expected user_updated event for newly recovered uncached user")
	}

	// Disconnected bridge still rebuilds names but must not emit user_updated.
	g.connected.Store(false)

	const uid3 = "u-offline-3"

	gc.CacheUser(&googlechatclient.User{
		ID:          uid3,
		DisplayName: "Carol Example",
	})

	infoCarol := g.resolveUserInfo(t.Context(), uid3, "")
	assert.Equal(t, "carol.example", infoCarol.Nick)
	assert.Empty(t, evCh)

	// Full eventChan must not block resolveUserInfo.
	g.connected.Store(true)

	fullCh := make(chan *bridge.Event, 1)
	fullCh <- &bridge.Event{Type: "filler"}

	g.eventChan = fullCh

	const uid4 = "u-fullchan-4"

	gc.CacheUser(&googlechatclient.User{
		ID:          uid4,
		DisplayName: "Dave Example",
	})

	infoDave := g.resolveUserInfo(t.Context(), uid4, "")
	assert.Equal(t, "dave.example", infoDave.Nick)
	assert.Len(t, fullCh, 1)
}

func TestGoogleChatAttachmentsToBridgeFilesDimensions(t *testing.T) {
	files := attachmentsToBridgeFiles([]googlechatclient.Attachment{
		{
			Name:        "1000019262.jpg",
			ContentType: "image/jpeg",
			URL:         "https://chat.google.com/api/get_attachment_url?attachment_token=tok1",
			Width:       1536,
			Height:      2040,
		},
		{
			Name:        "notes.pdf",
			ContentType: "application/pdf",
			URL:         "https://chat.google.com/api/get_attachment_url?attachment_token=tok2",
		},
	})
	if len(files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(files))
	}

	assert.Equal(t, 1536, files[0].Width)
	assert.Equal(t, 2040, files[0].Height)
	assert.Equal(t, 0, files[1].Width)
	assert.Equal(t, 0, files[1].Height)
}

func TestGoogleChatWhoisParity(t *testing.T) {
	cfg := loadTestGoogleChatConfig(t, "[googlechat]\nDirectoryURL = \"https://dir.example.org/{nick}?email={email}&first={firstname}&last={lastname}\"\n")

	gc := googlechatclient.New(googlechatclient.Credentials{})
	_ = gc.Logout(t.Context())

	gc.User = &googlechatclient.User{
		ID:             "u-me",
		DisplayName:    "Me",
		OrganizationID: "org-1",
	}
	gc.CacheUser(gc.User)
	gc.CacheUser(&googlechatclient.User{
		ID:             "u-alice",
		DisplayName:    "Alice Smith",
		FirstName:      "Alice",
		LastName:       "Smith",
		Email:          "alice@example.org",
		AvatarURL:      "https://example.org/alice.png",
		OrganizationID: "org-1",
	})
	gc.CacheUser(&googlechatclient.User{
		ID:             "u-ext-org",
		DisplayName:    "Partner Org",
		Email:          "partner@other.org",
		OrganizationID: "org-2",
	})
	gc.CacheUser(&googlechatclient.User{
		ID:          "u-consumer",
		DisplayName: "Gmail User",
		Email:       "user@gmail.com",
		IsConsumer:  true,
	})
	gc.CacheUser(&googlechatclient.User{
		ID:          "u-bot",
		DisplayName: "Chat Bot",
		Email:       "bot@example.org",
		AvatarURL:   "https://example.org/bot.png",
		IsBot:       true,
	})

	g := &GoogleChat{
		gc:       gc,
		cfg:      cfg,
		ctx:      t.Context(),
		chanByID: map[string]string{"space/AAA": "general"},
		idByChan: map[string]string{"general": "space/AAA"},
		nickByID: map[string]string{"u-alice": "alice", "u-ext-org": "partner", "u-consumer": "gmail", "u-bot": "chatbot"},
		idByNick: make(map[string]string),
	}

	// Nil-client safety guards across WHOIS methods.
	var gNil GoogleChat

	nilStatus, err := gNil.StatusUser(t.Context(), "u-alice")
	if err != nil {
		t.Fatalf("StatusUser(nil client) error: %v", err)
	}

	assert.Empty(t, nilStatus)
	assert.Equal(t, bridge.UserDetails{}, gNil.UserDetails(t.Context(), "u-alice"))

	nilChs, err := gNil.GetUserChannels(t.Context(), "u-alice")
	if err != nil {
		t.Fatalf("GetUserChannels(nil client) error: %v", err)
	}

	assert.Empty(t, nilChs)

	emptyStatus, err := g.StatusUser(t.Context(), "")
	if err != nil {
		t.Fatalf("StatusUser(empty) error: %v", err)
	}

	assert.Empty(t, emptyStatus)
	assert.Equal(t, bridge.UserDetails{}, g.UserDetails(t.Context(), ""))

	emptyChs, err := g.GetUserChannels(t.Context(), "")
	if err != nil {
		t.Fatalf("GetUserChannels(empty) error: %v", err)
	}

	assert.Empty(t, emptyChs)

	aliceChs, err := g.GetUserChannels(t.Context(), "u-alice")
	if err != nil {
		t.Fatalf("GetUserChannels(alice) error: %v", err)
	}

	assert.Empty(t, aliceChs)

	// Same-org Workspace user expands DirectoryURL, sets Email and Photo, and has IsBot=false.
	dAlice := g.UserDetails(t.Context(), "u-alice")
	assert.False(t, dAlice.IsBot)
	assert.Equal(t, "alice@example.org", dAlice.Email)
	assert.Equal(t, "https://example.org/alice.png", dAlice.Photo)
	assert.Equal(t, "https://dir.example.org/alice?email=alice%40example.org&first=Alice&last=Smith", dAlice.Directory)

	// External-org and consumer users suppress DirectoryURL.
	assert.Empty(t, g.UserDetails(t.Context(), "u-ext-org").Directory)
	assert.Empty(t, g.UserDetails(t.Context(), "u-consumer").Directory)

	// Bots set IsBot=true and suppress DirectoryURL and Email while retaining Photo.
	dBot := g.UserDetails(t.Context(), "u-bot")
	assert.True(t, dBot.IsBot)
	assert.Empty(t, dBot.Directory)
	assert.Empty(t, dBot.Email)
	assert.Equal(t, "https://example.org/bot.png", dBot.Photo)

	// verifiedLastOnline omits unverified/stale non-online timestamps and formats verified ones.
	now := time.Now()
	staleActivity := now.Add(-time.Hour).Unix()

	assert.Empty(t, verifiedLastOnline("u-alice", "away", staleActivity, 0, now))
	assert.Empty(t, verifiedLastOnline("u-alice", "away", staleActivity, now.Add(-10*time.Minute).Unix(), now))
	assert.Empty(t, verifiedLastOnline("u-alice", "away", now.Add(-5*time.Minute).Unix(), now.Add(-30*time.Second).Unix(), now))
	assert.Contains(t, verifiedLastOnline("u-alice", "away", staleActivity, now.Add(-30*time.Second).Unix(), now), "Last online ")
	assert.Contains(t, verifiedLastOnline("u-alice", "online", staleActivity, 0, now), "Last activity ")

	// formatGoogleChatStatusNote delegates to utils.FormatCustomStatus for active vs expired notes.
	expFuture := now.Add(2 * time.Hour)
	formatted := formatGoogleChatStatusNote(&googlechatclient.Presence{
		CustomEmoji:           "🍽️",
		CustomStatus:          "Lunch",
		CustomStatusExpiresAt: expFuture.UnixMilli(),
	}, now)
	assert.Contains(t, formatted, "🍽️ Lunch (Until ")

	expired := formatGoogleChatStatusNote(&googlechatclient.Presence{
		CustomStatus:          "Expired",
		CustomStatusExpiresAt: now.Add(-time.Minute).UnixMilli(),
	}, now)
	assert.Empty(t, expired)
}
