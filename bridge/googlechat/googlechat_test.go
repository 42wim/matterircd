package googlechat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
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

func expectUserUpdateEvent(t *testing.T, evCh <-chan *bridge.Event) *bridge.UserUpdateEvent {
	t.Helper()

	select {
	case ev := <-evCh:
		assert.Equal(t, "user_updated", ev.Type)

		upd, ok := ev.Data.(*bridge.UserUpdateEvent)
		if !ok || upd.User == nil {
			t.Fatalf("unexpected UserUpdateEvent payload: %#v", ev.Data)
		}

		return upd
	default:
		t.Fatal("expected user_updated event")

		return nil
	}
}

func TestGoogleChatResolveUserInfoRebuildsNamesAndEmitsUserUpdate(t *testing.T) {
	gc := googlechatclient.New(googlechatclient.Credentials{})
	_ = gc.Logout(t.Context())

	evCh := make(chan *bridge.Event, 8)
	g := &GoogleChat{
		gc:                gc,
		ctx:               t.Context(),
		eventChan:         evCh,
		clientConnectedFn: func() bool { return true },
		nickByID:          make(map[string]string),
		idByNick:          make(map[string]string),
		realByID:          make(map[string]string),
		chanByID:          make(map[string]string),
		idByChan:          make(map[string]string),
	}
	g.connected.Store(true)

	// Before initialLoginDone, resolveUserInfo rebuilds names but must NOT emit user_updated.
	const uidPre = "u-prelogin-0"

	gc.CacheUser(&googlechatclient.User{
		ID:          uidPre,
		DisplayName: "Pre Login",
	})

	infoPre := g.resolveUserInfo(t.Context(), uidPre, "")
	assert.Equal(t, "pre.login", infoPre.Nick)
	assert.Empty(t, evCh)

	g.initialLoginDone.Store(true)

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

	upd := expectUserUpdateEvent(t, evCh)
	assert.Equal(t, "alice", upd.User.Nick)
	assert.Equal(t, uid, upd.User.User)

	// Subsequent lookup for the already-resolved user must not emit duplicate user_updated.
	info2 := g.resolveUserInfo(t.Context(), uid, "")
	assert.Equal(t, "alice", info2.Nick)
	assert.Empty(t, evCh)

	// Display-name-only update (same email-derived nick "alice") emits user_updated with new Real name.
	gc.CacheUser(&googlechatclient.User{
		ID:          uid,
		DisplayName: "Alice Renamed",
		Email:       "alice@example.com",
	})

	infoRenamed := g.resolveUserInfo(t.Context(), uid, "")
	assert.Equal(t, "alice", infoRenamed.Nick)
	assert.Equal(t, "Alice Renamed", infoRenamed.Real)

	updRenamed := expectUserUpdateEvent(t, evCh)
	assert.Equal(t, uid, updRenamed.User.User)
	assert.Equal(t, "alice", updRenamed.User.Nick)
	assert.Equal(t, "Alice Renamed", updRenamed.User.Real)

	// Recovering a previously uncached user (oldNick == "") also rebuilds and notifies IRC.
	const uid2 = "u-recovered-2"

	gc.CacheUser(&googlechatclient.User{
		ID:          uid2,
		DisplayName: "Bob Example",
	})

	infoBob := g.resolveUserInfo(t.Context(), uid2, "")
	assert.Equal(t, "bob.example", infoBob.Nick)
	_ = expectUserUpdateEvent(t, evCh)

	// Email learned after DisplayName (same DisplayName) triggers nick rebuild from bob.example -> bsmith.
	gc.CacheUser(&googlechatclient.User{
		ID:          uid2,
		DisplayName: "Bob Example",
		Email:       "bsmith@example.com",
	})

	infoBobEmail := g.resolveUserInfo(t.Context(), uid2, "")
	assert.Equal(t, "bsmith", infoBobEmail.Nick)

	updBobEmail := expectUserUpdateEvent(t, evCh)
	assert.Equal(t, uid2, updBobEmail.User.User)
	assert.Equal(t, "bsmith", updBobEmail.User.Nick)

	// Displaced-nick update: u-000-alice takes "alice" from uid, emitting displaced uid BEFORE u-000-alice.
	const uidTakeover = "u-000-alice"

	gc.CacheUser(&googlechatclient.User{
		ID:          uidTakeover,
		DisplayName: "Alice Alpha",
		Email:       "alice@other.example.com",
	})

	infoTakeover := g.resolveUserInfo(t.Context(), uidTakeover, "")
	assert.Equal(t, "alice", infoTakeover.Nick)

	if len(evCh) != 2 {
		t.Fatalf("expected 2 user_updated events (displaced then takeover), got %d", len(evCh))
	}

	updDisplaced := expectUserUpdateEvent(t, evCh)
	updClaimant := expectUserUpdateEvent(t, evCh)

	assert.Equal(t, uid, updDisplaced.User.User)
	assert.NotEqual(t, "alice", updDisplaced.User.Nick)
	assert.Equal(t, uidTakeover, updClaimant.User.User)
	assert.Equal(t, "alice", updClaimant.User.Nick)

	// Logged-out bridge still rebuilds names but must not emit user_updated.
	g.loggedOut.Store(true)

	const uid3 = "u-offline-3"

	gc.CacheUser(&googlechatclient.User{
		ID:          uid3,
		DisplayName: "Carol Example",
	})

	infoCarol := g.resolveUserInfo(t.Context(), uid3, "")
	assert.Equal(t, "carol.example", infoCarol.Nick)
	assert.Empty(t, evCh)

	// Full eventChan must not block resolveUserInfo.
	g.loggedOut.Store(false)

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

func TestGoogleChatStartupLifecycleLogoutPurgeAndConnected(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "gchat-tokens.json")
	cfg := loadTestGoogleChatConfig(t, "[googlechat]\nTokenSaveFile = \""+filepath.ToSlash(tokenPath)+"\"\n")

	bridgeCtx, bridgeCancel := context.WithCancel(t.Context())
	evCh := make(chan *bridge.Event, 8)

	g := &GoogleChat{
		cfg:            cfg,
		ctx:            bridgeCtx,
		cancel:         bridgeCancel,
		done:           make(chan struct{}),
		eventChan:      evCh,
		chanByID:       map[string]string{"space/AAA": "general"},
		idByChan:       map[string]string{"general": "space/AAA"},
		nickByID:       map[string]string{"u-1": "alice"},
		idByNick:       map[string]string{"alice": "u-1"},
		lastTypingSent: map[string]int64{"#general": 1234},
		syncFailUntil:  map[string]time.Time{"space/bad": time.Now().Add(time.Minute)},
	}
	g.dmChannelCache, _ = lru.New[string, string](16)
	g.msgParentCache, _ = lru.New[string, CachedPost](16)
	g.msgLastSentCache, _ = lru.New[string, string](16)
	g.msgMetaCache, _ = lru.New[string, msgMeta](16)
	g.dmChannelCache.Add("u-1", "dm/111")
	g.msgParentCache.Add("msg11111111", CachedPost{ReplyMsg: "hi"})
	g.msgLastSentCache.Add("msg11111111", "hi")
	g.msgMetaCache.Add("msg11111111", msgMeta{convID: "space/AAA"})

	var (
		connectCalls    int
		disconnectErrs  []error
		connectCallback = func() { connectCalls++ }
		discCallback    = func(err error) { disconnectErrs = append(disconnectErrs, err) }
	)

	gc := g.buildClient(cfg.Current(), bridge.Credentials{}, connectCallback, discCallback, nil)
	g.gc = gc

	// Connected() requires gc.Connected() as well as g.connected.
	g.connected.Store(true)
	assert.False(t, g.Connected())

	// Pre-login OnWsConnect and OnWsDisconnect must not fire callbacks before initialLoginDone.
	gc.OnWsConnect()
	assert.Equal(t, 0, connectCalls)
	assert.True(t, g.initialConnectPending.Load())

	cause := errors.Join(googlechatclient.ErrAuthExpired, errors.New("cookie revoked"))
	gc.OnWsDisconnect(cause)
	assert.Empty(t, disconnectErrs)
	assert.True(t, g.authExpired.Load())
	assert.False(t, g.connected.Load())

	if !errors.Is(g.storedAuthExpiredErr(), bridge.ErrAuthExpired) {
		t.Fatalf("expected bridge.ErrAuthExpired, got %v", g.storedAuthExpiredErr())
	}

	assert.Contains(t, g.storedAuthExpiredErr().Error(), "cookie revoked")

	// Once initialLoginDone is published, notifyAuthExpired fires onWsDisconnect at most once.
	g.initialLoginDone.Store(true)
	g.notifyAuthExpired(discCallback, g.storedAuthExpiredErr())
	g.notifyAuthExpired(discCallback, g.storedAuthExpiredErr())
	assert.Len(t, disconnectErrs, 1)

	if !errors.Is(disconnectErrs[0], bridge.ErrAuthExpired) {
		t.Fatalf("expected bridge.ErrAuthExpired in disconnect callback, got %v", disconnectErrs[0])
	}

	// Tracked handleGoogleChat exits cleanly on Logout, caches are purged, and late token/events are dropped.
	assert.True(t, g.goTracked(g.handleGoogleChat))

	err := g.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	assert.Equal(t, 0, g.dmChannelCache.Len())
	assert.Equal(t, 0, g.msgParentCache.Len())
	assert.Equal(t, 0, g.msgLastSentCache.Len())
	assert.Equal(t, 0, g.msgMetaCache.Len())
	assert.Empty(t, g.chanByID)
	assert.Empty(t, g.idByChan)
	assert.Empty(t, g.nickByID)
	assert.Empty(t, g.idByNick)
	assert.Empty(t, g.lastTypingSent)
	assert.Empty(t, g.syncFailUntil)

	// Drain LogoutEvent then verify post-logout sendEvent and trySendEvent drop events.
	for len(evCh) > 0 {
		<-evCh
	}

	g.sendEvent(&bridge.Event{Type: "channel_message"})
	g.trySendEvent(&bridge.Event{Type: "user_updated"})
	assert.Empty(t, evCh)

	// Late OnTokenUpdate after Logout must not write TokenSaveFile.
	gc.OnTokenUpdate(googlechatclient.TokenState{
		Cookies: map[string]string{"SID": "stale-session"},
	})

	_, statErr := os.Stat(tokenPath)
	assert.True(t, os.IsNotExist(statErr))
}

func waitForTokenFile(t *testing.T, path string) *googlechatclient.TokenState {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		saved, err := loadTokenState(path)
		if err == nil && saved != nil {
			return saved
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for token file %s to be written", path)

	return nil
}

func TestGoogleChatTokenSaveCoalescingAndImmediateFlush(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "gchat-tokens.json")
	cfg := loadTestGoogleChatConfig(t, fmt.Sprintf("[googlechat]\nTokenSaveFile = %q\n", tokenPath))

	g := &GoogleChat{
		cfg:               cfg,
		ctx:               t.Context(),
		done:              make(chan struct{}),
		tokenSaveDebounce: 50 * time.Millisecond,
	}
	gc := g.buildClient(cfg.Current(), bridge.Credentials{}, nil, nil, nil)
	g.gc = gc
	_ = gc.Logout(t.Context())

	base := googlechatclient.TokenState{
		AccountType: googlechatclient.AccountPersonal,
		XSRFToken:   "xsrf-1",
		Cookies: map[string]string{
			"SID":              "sid-1",
			"__Secure-1PSIDTS": "ts-1",
			"__Secure-1PSIDCC": "cc-1",
		},
		UpdatedAt: time.Unix(1000, 0).UTC(),
	}

	// 1. Initial auth snapshot writes immediately.
	gc.OnTokenUpdate(base)

	saved, err := loadTokenState(tokenPath)
	if err != nil {
		t.Fatalf("expected initial token save, got %v", err)
	}

	assert.Equal(t, "sid-1", saved.Cookies["SID"])

	// 2. Identical cookies/metadata (only UpdatedAt changed) skips disk write.
	err = os.Remove(tokenPath)
	if err != nil {
		t.Fatal(err)
	}

	sameOnlyTime := cloneTokenState(base)
	sameOnlyTime.UpdatedAt = time.Unix(2000, 0).UTC()
	gc.OnTokenUpdate(sameOnlyTime)

	_, statErr := os.Stat(tokenPath)
	assert.True(t, os.IsNotExist(statErr))

	// 3. Rolling-cookie-only updates coalesce and flush after debounce with the latest value.
	roll1 := cloneTokenState(base)
	roll1.Cookies["__Secure-1PSIDCC"] = "cc-2"
	roll2 := cloneTokenState(base)
	roll2.Cookies["__Secure-1PSIDCC"] = "cc-3"

	gc.OnTokenUpdate(roll1)
	gc.OnTokenUpdate(roll2)

	_, statErr = os.Stat(tokenPath)
	assert.True(t, os.IsNotExist(statErr))

	saved = waitForTokenFile(t, tokenPath)
	assert.Equal(t, "cc-3", saved.Cookies["__Secure-1PSIDCC"])

	// 4. Urgent auth/rotation cookie flushes immediately and cancels any pending debounce timer.
	err = os.Remove(tokenPath)
	if err != nil {
		t.Fatal(err)
	}

	g.tokenSaveMu.Lock()
	g.tokenSaveDebounce = 10 * time.Minute
	g.tokenSaveMu.Unlock()

	roll3 := cloneTokenState(roll2)
	roll3.Cookies["__Secure-1PSIDCC"] = "cc-4"
	gc.OnTokenUpdate(roll3)

	_, statErr = os.Stat(tokenPath)
	assert.True(t, os.IsNotExist(statErr))

	urgent := cloneTokenState(roll3)
	urgent.Cookies["__Secure-1PSIDTS"] = "ts-2"
	gc.OnTokenUpdate(urgent)

	saved, err = loadTokenState(tokenPath)
	if err != nil {
		t.Fatalf("expected immediate flush on PSIDTS rotation, got %v", err)
	}

	assert.Equal(t, "ts-2", saved.Cookies["__Secure-1PSIDTS"])
	assert.Equal(t, "cc-4", saved.Cookies["__Secure-1PSIDCC"])

	g.tokenSaveMu.Lock()
	assert.Nil(t, g.tokenSaveTimer)
	g.tokenSaveMu.Unlock()

	// 5. Clean Logout flushes pending rolling state before closing token writes.
	err = os.Remove(tokenPath)
	if err != nil {
		t.Fatal(err)
	}

	roll4 := cloneTokenState(urgent)
	roll4.Cookies["__Secure-1PSIDCC"] = "cc-5"
	gc.OnTokenUpdate(roll4)

	err = g.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	saved, err = loadTokenState(tokenPath)
	if err != nil {
		t.Fatalf("expected Logout to flush pending rolling state, got %v", err)
	}

	assert.Equal(t, "cc-5", saved.Cookies["__Secure-1PSIDCC"])
}

func TestGoogleChatTokenSaveSkipsFlushOnAuthExpiredLogout(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "gchat-tokens.json")
	cfg := loadTestGoogleChatConfig(t, fmt.Sprintf("[googlechat]\nTokenSaveFile = %q\n", tokenPath))

	g := &GoogleChat{
		cfg:               cfg,
		ctx:               t.Context(),
		done:              make(chan struct{}),
		tokenSaveDebounce: 10 * time.Minute,
	}
	gc := g.buildClient(cfg.Current(), bridge.Credentials{}, nil, nil, nil)
	g.gc = gc
	_ = gc.Logout(t.Context())

	initial := googlechatclient.TokenState{
		Cookies: map[string]string{"SID": "sid-1", "__Secure-1PSIDCC": "cc-1"},
	}
	gc.OnTokenUpdate(initial)

	err := os.Remove(tokenPath)
	if err != nil {
		t.Fatal(err)
	}

	rolling := cloneTokenState(initial)
	rolling.Cookies["__Secure-1PSIDCC"] = "cc-stale"
	gc.OnTokenUpdate(rolling)

	g.authExpired.Store(true)

	err = g.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	_, statErr := os.Stat(tokenPath)
	assert.True(t, os.IsNotExist(statErr))

	g.tokenSaveMu.Lock()
	assert.Nil(t, g.tokenSaveTimer)
	g.tokenSaveMu.Unlock()
}

func TestGoogleChatTokenSaveRevertCancelsTimerAndFailedSaveRetriesOnLogout(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "gchat-tokens.json")
	cfg := loadTestGoogleChatConfig(t, fmt.Sprintf("[googlechat]\nTokenSaveFile = %q\n", tokenPath))

	g := &GoogleChat{
		cfg:               cfg,
		ctx:               t.Context(),
		done:              make(chan struct{}),
		tokenSaveDebounce: 10 * time.Minute,
	}
	gc := g.buildClient(cfg.Current(), bridge.Credentials{}, nil, nil, nil)
	g.gc = gc
	_ = gc.Logout(t.Context())

	initial := googlechatclient.TokenState{
		Cookies: map[string]string{
			"SID":              "sid-1",
			"__Secure-1PSIDTS": "ts-1",
			"__Secure-1PSIDCC": "cc-1",
		},
	}
	gc.OnTokenUpdate(initial)

	err := os.Remove(tokenPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Rolling update arms timer; reverting back to lastSavedTokenState cancels timer without writing.
	rolling := cloneTokenState(initial)
	rolling.Cookies["__Secure-1PSIDCC"] = "cc-2"
	gc.OnTokenUpdate(rolling)

	g.tokenSaveMu.Lock()
	assert.NotNil(t, g.tokenSaveTimer)
	assert.True(t, g.hasPendingTokenState)
	g.tokenSaveMu.Unlock()

	gc.OnTokenUpdate(cloneTokenState(initial))

	g.tokenSaveMu.Lock()
	assert.Nil(t, g.tokenSaveTimer)
	assert.False(t, g.hasPendingTokenState)
	g.tokenSaveMu.Unlock()

	_, statErr := os.Stat(tokenPath)
	assert.True(t, os.IsNotExist(statErr))

	// 2. Transient saveTokenState failure retains pendingTokenState so clean Logout retries once.
	err = os.Mkdir(tokenPath, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(tokenPath, "blocker"), []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	urgent := cloneTokenState(initial)
	urgent.Cookies["__Secure-1PSIDTS"] = "ts-rotated-after-failure"
	gc.OnTokenUpdate(urgent)

	g.tokenSaveMu.Lock()
	assert.True(t, g.hasPendingTokenState)
	g.tokenSaveMu.Unlock()

	// Remove the directory obstacle before Logout so the final flush succeeds.
	err = os.RemoveAll(tokenPath)
	if err != nil {
		t.Fatal(err)
	}

	err = g.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	saved, err := loadTokenState(tokenPath)
	if err != nil {
		t.Fatalf("expected Logout to retry and persist failed urgent state, got %v", err)
	}

	assert.Equal(t, "ts-rotated-after-failure", saved.Cookies["__Secure-1PSIDTS"])
}

func TestGoogleChatDeleteAndEditCacheHygiene(t *testing.T) {
	cfg := loadTestGoogleChatConfig(t, "[googlechat]\nDisableShowOwnModified = true\n")
	evCh := make(chan *bridge.Event, 8)

	gc := googlechatclient.New(googlechatclient.Credentials{})
	gc.User = &googlechatclient.User{ID: "me-1", DisplayName: "Me"}
	gc.CacheUser(gc.User)
	gc.CacheUser(&googlechatclient.User{ID: "u-alice", DisplayName: "Alice"})
	_ = gc.Logout(t.Context())

	g := &GoogleChat{
		gc:        gc,
		cfg:       cfg,
		ctx:       t.Context(),
		done:      make(chan struct{}),
		eventChan: evCh,
		chanByID:  map[string]string{"space/AAA": "general"},
		idByChan:  map[string]string{"general": "space/AAA"},
		nickByID:  map[string]string{"me-1": "me", "u-alice": "alice"},
		idByNick:  map[string]string{"me": "me-1", "alice": "u-alice"},
	}
	g.msgParentCache, _ = lru.New[string, CachedPost](16)
	g.msgLastSentCache, _ = lru.New[string, string](16)
	g.msgMetaCache, _ = lru.New[string, msgMeta](16)

	// 1. Own reply recorded via recordSentPost preserves RootID, LASTSENT, and msgMetaCache.
	g.recordSentPost("replyOwn111", "replyOwn111", "space/AAA", "topicRoot11", "initial reply")

	cachedOwn, ok := g.msgParentCache.Get("replyOwn111")
	assert.True(t, ok)
	assert.Equal(t, "topicRoot11", cachedOwn.RootID)
	assert.Contains(t, g.GetLastSentMsgs()[0], "initial reply")

	// 2. Own edit under DisableShowOwnModified suppresses IRC emit but updates LASTSENT and msgParentCache.
	g.handlePostEdited(&googlechatclient.Message{
		Post: &googlechatclient.ChatMessage{
			ID:             "replyOwn111",
			TopicID:        "topicRoot11",
			ConversationID: "space/AAA",
			FromID:         "me-1",
			ContentText:    "edited reply",
			CreateAt:       1000,
			EditAt:         2000,
		},
	})
	assert.Empty(t, evCh)

	cachedOwn, ok = g.msgParentCache.Get("replyOwn111")
	assert.True(t, ok)
	assert.Equal(t, "topicRoot11", cachedOwn.RootID)
	assert.Equal(t, "edited reply", cachedOwn.ReplyMsg)
	assert.Contains(t, g.GetLastSentMsgs()[0], "edited reply")

	// 3. Peer reply delete recovers RootMessageID + author + text, evicts LASTSENT & msgMetaCache,
	//    and does NOT re-insert the deleted ID into msgMetaCache.
	g.rememberMessageMeta("replyPeer11", "space/AAA", "topicRoot11", false)
	g.msgLastSentCache.Add("replyPeer11", "peer reply body")
	g.msgParentCache.Add("replyPeer11", CachedPost{
		RootID:     "topicRoot11",
		ParentUser: &bridge.UserInfo{User: "u-alice", Nick: "alice", Real: "Alice"},
		ReplyMsg:   "peer reply body",
	})

	g.handlePostDeleted(&googlechatclient.Message{
		Post: &googlechatclient.ChatMessage{
			ID:             "replyPeer11",
			ConversationID: "space/AAA",
			CreateAt:       3000,
		},
	})

	select {
	case ev := <-evCh:
		cm, ok := ev.Data.(*bridge.ChannelMessageEvent)
		if !ok {
			t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
		}

		assert.Equal(t, "topicRoot11", cm.ParentID)
		assert.Equal(t, int64(3000), cm.CreateAt)
		assert.Contains(t, cm.Text, "peer reply body")
	default:
		t.Fatal("expected post_deleted event")
	}

	assert.False(t, g.msgMetaCache.Contains("replyPeer11"))
	assert.False(t, g.msgLastSentCache.Contains("replyPeer11"))
	assert.False(t, g.msgParentCache.Contains("replyPeer11"))
}

func TestGoogleChatTypingCacheOnlyAndSyncFailCooldown(t *testing.T) {
	cfg := loadTestGoogleChatConfig(t, "EnableTyping = true\n")
	evCh := make(chan *bridge.Event, 4)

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

	// Even with an un-aborted client and uncached conversation + uncached user,
	// handleTyping must be cache-only (no SyncConversationMetadata or ResolveUsersOnce).
	g.handleTyping(&googlechatclient.Message{
		Channel:  "space/uncached-typing",
		UserID:   "u-uncached-typer",
		Username: "Uncached Typer",
	})

	select {
	case ev := <-evCh:
		te, ok := ev.Data.(*bridge.TypingEvent)
		if !ok {
			t.Fatalf("expected TypingEvent, got %T", ev.Data)
		}

		assert.Equal(t, "space/uncached-typing", te.ChannelID)
		assert.Equal(t, "Uncached Typer", te.Sender.Real)
	default:
		t.Fatal("expected TypingEvent")
	}

	assert.Nil(t, gc.GetUser("u-uncached-typer"))
	assert.Empty(t, g.syncFailUntil)

	// ensureConversationSynced cooldown records failures, cools down, and bounds cache size.
	now := time.Now()
	assert.False(t, g.isSyncCoolingDown("space/flaky", now))

	g.recordSyncFailure("space/flaky", now)
	assert.True(t, g.isSyncCoolingDown("space/flaky", now.Add(10*time.Second)))
	assert.False(t, g.isSyncCoolingDown("space/flaky", now.Add(convSyncFailCooldown+time.Second)))

	g.clearSyncFailure("space/flaky")
	assert.False(t, g.isSyncCoolingDown("space/flaky", now))

	for i := range maxSyncFailEntries + 32 {
		g.recordSyncFailure("space/many-"+string(rune('a'+i%26))+time.Duration(i).String(), now)
	}

	g.syncFailMu.Lock()
	failCount := len(g.syncFailUntil)
	g.syncFailMu.Unlock()
	assert.LessOrEqual(t, failCount, maxSyncFailEntries)
}

func TestGoogleChatDMVsChannelDisambiguation(t *testing.T) {
	cfg := loadTestGoogleChatConfig(t, "")
	gc := googlechatclient.New(googlechatclient.Credentials{})
	gc.User = &googlechatclient.User{ID: "me-1", DisplayName: "Me"}
	gc.CacheUser(&googlechatclient.User{ID: "u-alice", DisplayName: "Alice"})
	_ = gc.Logout(t.Context())

	g := &GoogleChat{
		gc:       gc,
		cfg:      cfg,
		ctx:      t.Context(),
		chanByID: make(map[string]string),
		idByChan: make(map[string]string),
		nickByID: make(map[string]string),
		idByNick: make(map[string]string),
	}
	g.dmChannelCache, _ = lru.New[string, string](16)
	g.dmChannelCache.Add("u-alice", "dm/111")

	gc.CacheChannel(&googlechatclient.Conversation{
		ID:              "space/AAA",
		Type:            googlechatclient.ConversationSpace,
		DisplayName:     "General",
		Members:         []string{"me-1", "u-alice"},
		MembershipState: 2,
	})
	gc.CacheChannel(&googlechatclient.Conversation{
		ID:              "grp/222",
		Type:            googlechatclient.ConversationGroupDM,
		DisplayName:     "Team Chat",
		Members:         []string{"me-1", "u-alice", "u-bob"},
		MembershipState: 2,
	})
	gc.CacheChannel(&googlechatclient.Conversation{
		ID:              "dm/111",
		IsDMGroup:       true,
		Type:            googlechatclient.ConversationDM,
		Members:         []string{"me-1", "u-alice"},
		MembershipState: 2,
	})
	gc.CacheChannel(&googlechatclient.Conversation{
		ID:              "dm/self",
		IsDMGroup:       true,
		Type:            googlechatclient.ConversationSelfNote,
		Members:         []string{"me-1"},
		MembershipState: 2,
	})

	g.rebuildNames()

	// 1:1 DMs and SelfNotes must not populate chanByID / idByChan.
	assert.Equal(t, "general", g.chanByID["space/AAA"])
	assert.Equal(t, "team-chat", g.chanByID["grp/222"])
	assert.Empty(t, g.chanByID["dm/111"])
	assert.Empty(t, g.chanByID["dm/self"])
	assert.Empty(t, g.idByChan["dm/111"])
	assert.Empty(t, g.idByChan["dm/self"])

	// Explicit #channel lookups must never resolve to DMs or fall through to DM targets.
	assert.Equal(t, "space/AAA", g.GetChannelID(t.Context(), "#general", ""))
	assert.Equal(t, "grp/222", g.GetChannelID(t.Context(), "#team-chat", ""))
	assert.Empty(t, g.GetChannelID(t.Context(), "#dm/111", ""))
	assert.Empty(t, g.GetChannelID(t.Context(), " #dm/111", ""))
	assert.Empty(t, g.GetChannelID(t.Context(), "#dm/self", ""))
	assert.Empty(t, g.GetChannelID(t.Context(), "#alice", ""))
	assert.Equal(t, "dm/111", g.GetChannelID(t.Context(), "dm/111", ""))
	assert.Equal(t, "dm/111", g.GetChannelID(t.Context(), "alice", ""))

	// IsDMChannelName matches bare DM/SelfNote IDs and rejects #-prefixed names and Spaces.
	assert.True(t, g.IsDMChannelName("dm/111"))
	assert.False(t, g.IsDMChannelName("#dm/111"))
	assert.False(t, g.IsDMChannelName(" #dm/111"))
	assert.True(t, g.IsDMChannelName("dm/self"))
	assert.False(t, g.IsDMChannelName("#dm/self"))
	assert.False(t, g.IsDMChannelName("space/AAA"))

	// Join and Part reject 1:1 DMs, SelfNotes (both bare and #-prefixed), unresolved #channels, and empty targets.
	for _, target := range []string{"#dm/111", "dm/111", "#dm/self", "dm/self"} {
		_, _, err := g.Join(t.Context(), target)
		if err == nil {
			t.Fatalf("expected Join(%q) to fail for DM/SelfNote", target)
		}

		err = g.Part(t.Context(), target)
		if err == nil {
			t.Fatalf("expected Part(%q) to fail for DM/SelfNote", target)
		}
	}

	err := g.Part(t.Context(), "")
	if err == nil {
		t.Fatal("expected error parting empty channel")
	}

	err = g.Part(t.Context(), "#nonexistent")
	if err == nil {
		t.Fatal("expected error parting unresolved #channel")
	}

	// resolveTypingTarget rejects #dm and #nick targets while preserving bare DM/nick targets.
	convID, _ := g.resolveTypingTarget(t.Context(), "#dm/111")
	assert.Empty(t, convID)

	convID, _ = g.resolveTypingTarget(t.Context(), "#alice")
	assert.Empty(t, convID)

	convID, _ = g.resolveTypingTarget(t.Context(), "alice")
	assert.Equal(t, "dm/111", convID)
}

func TestGoogleChatCrossConversationQuoteGuard(t *testing.T) {
	cfg := loadTestGoogleChatConfig(t, "")
	gc := googlechatclient.New(googlechatclient.Credentials{})
	_ = gc.Logout(t.Context())

	g := &GoogleChat{
		gc:  gc,
		cfg: cfg,
		ctx: t.Context(),
	}
	g.msgMetaCache, _ = lru.New[string, msgMeta](16)
	g.rememberMessageMeta("msgSpaceA11", "space/AAA", "msgSpaceA11", false)
	g.rememberMessageMeta("msgSpaceB11", "space/BBB", "msgSpaceB11", false)
	g.rememberMessageMeta("msgSecret11", "dm/secret", "msgSecret11", true)

	// Same-conversation resolution succeeds.
	rp, err := g.resolvePostInChannel("space/AAA", "msgSpaceA11")
	if err != nil {
		t.Fatalf("expected same-channel resolve to succeed, got %v", err)
	}

	assert.Equal(t, "space/AAA", rp.convID)

	// Cross-conversation GetPost (by raw ID and by URL) is rejected.
	_, err = g.GetPost(t.Context(), "space/AAA", "msgSpaceB11")
	if !errors.Is(err, errPostNotInChannel) {
		t.Fatalf("expected errPostNotInChannel for foreign Space ID, got %v", err)
	}

	_, err = g.GetPost(t.Context(), "space/AAA", "msgSecret11")
	if !errors.Is(err, errPostNotInChannel) {
		t.Fatalf("expected errPostNotInChannel for foreign DM ID, got %v", err)
	}

	_, err = g.GetPost(t.Context(), "space/AAA", "https://chat.google.com/room/AAAA_spaceB/topic111111/msgUrlFor11")
	if !errors.Is(err, errPostNotInChannel) {
		t.Fatalf("expected errPostNotInChannel for foreign URL, got %v", err)
	}

	// Cross-conversation MsgChannelQuote, resolveQuoteTargetTopic, and MsgChannelThread are rejected.
	_, _, err = g.MsgChannelQuote(t.Context(), "space/AAA", "", "msgSecret11", false, "leak?")
	if !errors.Is(err, errPostNotInChannel) {
		t.Fatalf("expected errPostNotInChannel from MsgChannelQuote, got %v", err)
	}

	_, err = g.resolveQuoteTargetTopic("space/AAA", "msgSecret11", "msgSpaceA11", "msgSpaceA11")
	if !errors.Is(err, errPostNotInChannel) {
		t.Fatalf("expected errPostNotInChannel from resolveQuoteTargetTopic, got %v", err)
	}

	_, err = g.MsgChannelThread(t.Context(), "space/AAA", "msgSecret11", "cross thread")
	if !errors.Is(err, errPostNotInChannel) {
		t.Fatalf("expected errPostNotInChannel from MsgChannelThread, got %v", err)
	}
}

func TestGoogleChatChannelDeleteAndRenameOrdering(t *testing.T) {
	evCh := make(chan *bridge.Event, 8)
	gc := googlechatclient.New(googlechatclient.Credentials{})
	gc.User = &googlechatclient.User{ID: "me-1", DisplayName: "Me"}
	_ = gc.Logout(t.Context())

	gc.CacheChannel(&googlechatclient.Conversation{
		ID:              "space/AAA",
		Type:            googlechatclient.ConversationSpace,
		DisplayName:     "Other",
		MembershipState: 2,
	})
	gc.CacheChannel(&googlechatclient.Conversation{
		ID:              "space/BBB",
		Type:            googlechatclient.ConversationSpace,
		DisplayName:     "General",
		MembershipState: 2,
	})
	gc.CacheChannel(&googlechatclient.Conversation{
		ID:              "dm/111",
		IsDMGroup:       true,
		Type:            googlechatclient.ConversationDM,
		Members:         []string{"me-1", "u-1"},
		MembershipState: 2,
	})

	g := &GoogleChat{
		gc:        gc,
		ctx:       t.Context(),
		done:      make(chan struct{}),
		eventChan: evCh,
		chanByID:  make(map[string]string),
		idByChan:  make(map[string]string),
		nickByID:  make(map[string]string),
		idByNick:  make(map[string]string),
	}
	g.dmChannelCache, _ = lru.New[string, string](16)
	g.dmChannelCache.Add("u-1", "dm/111")
	g.rebuildNames()

	// 1. handleConversationUpdate skips 1:1 DMs.
	g.handleConversationUpdate(&googlechatclient.Message{Channel: "dm/111"})
	assert.Empty(t, evCh)

	// 2. Takeover rename: space/AAA ("Other" -> "General") displaces space/BBB ("General" -> "general-<hash>").
	//    Displaced space/BBB must emit BEFORE space/AAA claims #general.
	gc.CacheChannel(&googlechatclient.Conversation{
		ID:              "space/AAA",
		Type:            googlechatclient.ConversationSpace,
		DisplayName:     "General",
		MembershipState: 2,
	})
	g.handleConversationUpdate(&googlechatclient.Message{Channel: "space/AAA"})

	if len(evCh) != 2 {
		t.Fatalf("expected 2 ChannelUpdateEvents on colliding rename, got %d", len(evCh))
	}

	ev1, ok := (<-evCh).Data.(*bridge.ChannelUpdateEvent)
	if !ok {
		t.Fatal("expected first takeover event to be ChannelUpdateEvent")
	}

	ev2, ok := (<-evCh).Data.(*bridge.ChannelUpdateEvent)
	if !ok {
		t.Fatal("expected second takeover event to be ChannelUpdateEvent")
	}

	assert.Equal(t, "space/BBB", ev1.ChannelID)
	assert.NotEqual(t, "general", ev1.Name)
	assert.Equal(t, "space/AAA", ev2.ChannelID)
	assert.Equal(t, "general", ev2.Name)

	// 3. Release rename: space/AAA ("General" -> "Archive") vacates #general so space/BBB reclaims #general.
	//    space/AAA must emit BEFORE space/BBB claims #general.
	gc.CacheChannel(&googlechatclient.Conversation{
		ID:              "space/AAA",
		Type:            googlechatclient.ConversationSpace,
		DisplayName:     "Archive",
		MembershipState: 2,
	})
	g.handleConversationUpdate(&googlechatclient.Message{Channel: "space/AAA"})

	if len(evCh) != 2 {
		t.Fatalf("expected 2 ChannelUpdateEvents on release rename, got %d", len(evCh))
	}

	ev3, ok := (<-evCh).Data.(*bridge.ChannelUpdateEvent)
	if !ok {
		t.Fatal("expected first release event to be ChannelUpdateEvent")
	}

	ev4, ok := (<-evCh).Data.(*bridge.ChannelUpdateEvent)
	if !ok {
		t.Fatal("expected second release event to be ChannelUpdateEvent")
	}

	assert.Equal(t, "space/AAA", ev3.ChannelID)
	assert.Equal(t, "archive", ev3.Name)
	assert.Equal(t, "space/BBB", ev4.ChannelID)
	assert.Equal(t, "general", ev4.Name)

	// 4. Hidden 1:1 DM via EventChannelDelete evicts dmChannelCache and emits NO ChannelDeleteEvent.
	gc.CacheChannel(&googlechatclient.Conversation{
		ID:              "dm/111",
		IsDMGroup:       true,
		Type:            googlechatclient.ConversationDM,
		Members:         []string{"me-1", "u-1"},
		IsHidden:        true,
		MembershipState: 2,
	})
	g.handleChannelDelete(&googlechatclient.Message{Channel: "dm/111"})
	assert.Empty(t, evCh)
	assert.False(t, g.dmChannelCache.Contains("u-1"))

	// 5. Deleting/hiding colliding Space emits ChannelDeleteEvent FIRST, then un-displaced rename for space/BBB.
	gc.CacheChannel(&googlechatclient.Conversation{
		ID:              "space/AAA",
		Type:            googlechatclient.ConversationSpace,
		DisplayName:     "General",
		MembershipState: 2,
	})
	g.rebuildNames()
	assert.Equal(t, "general", g.chanByID["space/AAA"])
	assert.NotEqual(t, "general", g.chanByID["space/BBB"])

	gc.CacheChannel(&googlechatclient.Conversation{
		ID:              "space/AAA",
		Type:            googlechatclient.ConversationSpace,
		DisplayName:     "General",
		IsHidden:        true,
		MembershipState: 3,
	})
	g.handleChannelDelete(&googlechatclient.Message{Channel: "space/AAA"})

	if len(evCh) != 2 {
		t.Fatalf("expected ChannelDeleteEvent followed by ChannelUpdateEvent, got %d events", len(evCh))
	}

	delEv, ok := (<-evCh).Data.(*bridge.ChannelDeleteEvent)
	if !ok {
		t.Fatal("expected ChannelDeleteEvent first")
	}

	assert.Equal(t, "space/AAA", delEv.ChannelID)

	updEv, ok := (<-evCh).Data.(*bridge.ChannelUpdateEvent)
	if !ok {
		t.Fatal("expected un-displaced ChannelUpdateEvent second")
	}

	assert.Equal(t, "space/BBB", updEv.ChannelID)
	assert.Equal(t, "general", updEv.Name)
}

func TestGoogleChatEmptyUserStubDoesNotPoisonCache(t *testing.T) {
	gc := googlechatclient.New(googlechatclient.Credentials{})
	_ = gc.Logout(t.Context())

	g := &GoogleChat{
		gc:       gc,
		ctx:      t.Context(),
		nickByID: make(map[string]string),
		idByNick: make(map[string]string),
	}

	// Partial ResolveUsersOnce omitting userID (u == nil, resolveFailed == false) with empty fallbackDisplay
	// must NOT poison the user cache with an empty stub.
	uEmpty := g.applyFallbackDisplayName(nil, "u-empty", "", false)
	assert.Equal(t, "u-empty", uEmpty.ID)
	assert.Nil(t, gc.GetUser("u-empty"))
	assert.Equal(t, 0, g.GetUserCount())

	uSpaces := g.applyFallbackDisplayName(nil, "u-spaces", "   ", false)
	assert.Equal(t, "u-spaces", uSpaces.ID)
	assert.Nil(t, gc.GetUser("u-spaces"))

	// Non-empty fallbackDisplay with successful resolve still caches the user.
	uNamed := g.applyFallbackDisplayName(nil, "u-named", "External User", false)
	assert.Equal(t, "External User", uNamed.DisplayName)
	assert.NotNil(t, gc.GetUser("u-named"))
	assert.Equal(t, 1, g.GetUserCount())

	// Deleted user tombstones remain cached for resolution but are excluded from GetUserCount().
	gc.CacheUser(&googlechatclient.User{ID: "u-del", DisplayName: "Deleted User", Deleted: true})
	assert.Equal(t, 1, g.GetUserCount())
	assert.Equal(t, 0, (&GoogleChat{}).GetUserCount())

	// hasUserIdentity rejects empty stubs so lookupOrResolveUser does not short-circuit on them,
	// while treating deleted users as resolved.
	assert.False(t, hasUserIdentity(&googlechatclient.User{ID: "u-stub"}))
	assert.True(t, hasUserIdentity(&googlechatclient.User{ID: "u-del", Deleted: true}))
	assert.True(t, hasUserIdentity(&googlechatclient.User{ID: "u-email", Email: "a@b.com"}))

	// Negative-resolution cooldown suppresses repeated lookups, clears on fallback display, and stays bounded.
	now := time.Now()
	assert.False(t, g.isUserResolveCoolingDown("u-unresolvable", now))

	g.recordUserResolveMiss("u-unresolvable", now)
	assert.True(t, g.isUserResolveCoolingDown("u-unresolvable", now.Add(10*time.Second)))
	assert.False(t, g.isUserResolveCoolingDown("u-unresolvable", now.Add(userResolveMissCooldown+time.Second)))

	// lookupOrResolveUser short-circuits while cooling down without hitting ResolveUsersOnce.
	uCool, failed := g.lookupOrResolveUser(t.Context(), "u-unresolvable")
	assert.Nil(t, uCool)
	assert.False(t, failed)

	// Receiving a non-empty fallback display name clears the miss cooldown and caches the user.
	g.applyFallbackDisplayName(nil, "u-unresolvable", "Recovered Name", false)
	assert.False(t, g.isUserResolveCoolingDown("u-unresolvable", now.Add(10*time.Second)))
	assert.NotNil(t, gc.GetUser("u-unresolvable"))

	for i := range maxUserResolveMissEntries + 32 {
		g.recordUserResolveMiss("u-miss-"+string(rune('a'+i%26))+time.Duration(i).String(), now)
	}

	g.userResolveMissMu.Lock()
	missCount := len(g.userResolveMissUntil)
	g.userResolveMissMu.Unlock()
	assert.LessOrEqual(t, missCount, maxUserResolveMissEntries)
}

func TestGoogleChatPreLoginTransientDisconnectAndStaleEvents(t *testing.T) {
	cfg := loadTestGoogleChatConfig(t, "")

	bridgeCtx, bridgeCancel := context.WithCancel(t.Context())
	defer bridgeCancel()

	g := &GoogleChat{
		cfg:      cfg,
		ctx:      bridgeCtx,
		cancel:   bridgeCancel,
		done:     make(chan struct{}),
		chanByID: make(map[string]string),
		idByChan: make(map[string]string),
		nickByID: make(map[string]string),
		idByNick: make(map[string]string),
	}

	connectCalls := 0
	discCalls := 0

	gc := g.buildClient(cfg.Current(), bridge.Credentials{}, func() {
		connectCalls++
	}, func(_ error) {
		discCalls++
	}, nil)
	g.gc = gc

	// Pre-login connect followed by transient disconnect clears initialConnectPending and sets preLoginDisconnected.
	gc.OnWsConnect()
	assert.True(t, g.initialConnectPending.Load())
	assert.False(t, g.preLoginDisconnected.Load())

	gc.OnWsDisconnect(errors.New("transient pre-login drop"))
	assert.False(t, g.initialConnectPending.Load())
	assert.True(t, g.preLoginDisconnected.Load())
	assert.False(t, g.connected.Load())
	assert.Equal(t, 0, connectCalls)
	assert.Equal(t, 0, discCalls)

	// Stale EventConnected while gc.WsConnected() is false must not flip g.connected to true,
	// and handleDisconnected must clear g.connected even on non-auth errors with nil logger.
	prevLogger := logger
	logger = nil

	t.Cleanup(func() { logger = prevLogger })

	g.connected.Store(false)
	g.handleConnected()
	assert.False(t, g.connected.Load())

	g.connected.Store(true)
	g.handleDisconnected(errors.New("stream reset"))
	assert.False(t, g.connected.Load())
}

func TestGoogleChatRuntimeConfigReloadAndChainedRenames(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[googlechat]\nForceSyncOnReconnect = false\nHeavySyncThreshold = \"15m\"\nPollFallback = false\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	gc := googlechatclient.New(googlechatclient.Credentials{})
	applyClientRuntimeConfig(nil, gc, cfg.Current())

	unregister := cfg.RegisterReloadHook(func(rc *config.RuntimeConfig) {
		applyClientRuntimeConfig(nil, gc, rc)
	})
	defer unregister()

	err = os.WriteFile(cfgPath, []byte("[googlechat]\nForceSyncOnReconnect = true\nHeavySyncThreshold = \"5m\"\nPollFallback = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.True(t, gc.ForceSyncOnReconnect)
	assert.Equal(t, 5*time.Minute, gc.CacheClearCutoff)
	assert.True(t, gc.PollFallback)

	// 3-way chained rename (A: c->b, B: b->a, C: a->d) orders [C, B, A] so each target is vacated before claim.
	prevChain := map[string]string{"space/A": "c", "space/B": "b", "space/C": "a"}
	nextChain := map[string]string{"space/A": "b", "space/B": "a", "space/C": "d"}
	assert.Equal(t, []string{"space/C", "space/B", "space/A"}, orderRenamedChannels(prevChain, nextChain))

	// 2-way swap cycle terminates cleanly and returns both IDs deterministically.
	prevSwap := map[string]string{"space/A": "alpha", "space/B": "beta"}
	nextSwap := map[string]string{"space/A": "beta", "space/B": "alpha"}
	assert.Equal(t, []string{"space/A", "space/B"}, orderRenamedChannels(prevSwap, nextSwap))
}

func TestGoogleChatDeletedDMAndReplyEditTopicMeta(t *testing.T) {
	cfg := loadTestGoogleChatConfig(t, "[googlechat]\nDisableShowOwnModified = true\n")
	evCh := make(chan *bridge.Event, 8)

	gc := googlechatclient.New(googlechatclient.Credentials{})
	gc.User = &googlechatclient.User{ID: "me-1", DisplayName: "Me"}
	gc.CacheUser(gc.User)
	_ = gc.Logout(t.Context())

	g := &GoogleChat{
		gc:        gc,
		cfg:       cfg,
		ctx:       t.Context(),
		done:      make(chan struct{}),
		eventChan: evCh,
		chanByID:  map[string]string{"space/KNOWN": "known"},
		idByChan:  map[string]string{"known": "space/KNOWN"},
		nickByID:  map[string]string{"me-1": "me"},
		idByNick:  map[string]string{"me": "me-1"},
	}
	g.dmChannelCache, _ = lru.New[string, string](16)
	g.msgParentCache, _ = lru.New[string, CachedPost](16)
	g.msgLastSentCache, _ = lru.New[string, string](16)
	g.msgMetaCache, _ = lru.New[string, msgMeta](16)
	g.dmChannelCache.Add("u-1", "dm/deleted-already")

	// Deleted 1:1 DM already removed from gc.Users and absent from chanByID must NOT emit ChannelDeleteEvent.
	g.handleChannelDelete(&googlechatclient.Message{Channel: "dm/deleted-already"})
	assert.Empty(t, evCh)
	assert.False(t, g.dmChannelCache.Contains("u-1"))

	// Deleted Space already removed from gc.Users (as in handleGroupDeletedBody) but present in chanByID
	// DOES emit ChannelDeleteEvent.
	g.namesMu.Lock()
	g.chanByID["space/KNOWN"] = "known"
	g.idByChan["known"] = "space/KNOWN"
	g.namesMu.Unlock()

	g.handleChannelDelete(&googlechatclient.Message{Channel: "space/KNOWN"})

	select {
	case ev := <-evCh:
		delEv, ok := ev.Data.(*bridge.ChannelDeleteEvent)
		if !ok {
			t.Fatalf("expected ChannelDeleteEvent for known deleted Space, got %T", ev.Data)
		}

		assert.Equal(t, "space/KNOWN", delEv.ChannelID)
	default:
		t.Fatal("expected ChannelDeleteEvent for known deleted Space")
	}

	// Own reply edit with empty TopicID recovers RootMessageID from msgParentCache and preserves topicID in msgMetaCache.
	g.recordSentPost("replyNoTop1", "replyNoTop1", "space/AAA", "rootTopic11", "before edit")
	g.handlePostEdited(&googlechatclient.Message{
		Post: &googlechatclient.ChatMessage{
			ID:             "replyNoTop1",
			ConversationID: "space/AAA",
			FromID:         "me-1",
			ContentText:    "after edit",
			EditAt:         2000,
		},
	})

	meta, ok := g.msgMetaCache.Get("replyNoTop1")
	assert.True(t, ok)
	assert.Equal(t, "rootTopic11", meta.topicID)

	// Direct ModifyPost cache helpers update LASTSENT/msgParentCache on edit and evict LASTSENT/msgMetaCache on delete.
	g.updateLastSentIfPresent("replyNoTop1", "manual edit")
	g.updateEditedPostContext("replyNoTop1", "rootTopic11", "manual edit")

	cached, ok := g.msgParentCache.Get("replyNoTop1")
	assert.True(t, ok)
	assert.Equal(t, "rootTopic11", cached.RootID)
	assert.Equal(t, "manual edit", cached.ReplyMsg)
	assert.Contains(t, g.GetLastSentMsgs()[0], "manual edit")

	g.removeLastSent("replyNoTop1")
	g.removeMessageMeta("replyNoTop1")
	assert.False(t, g.msgLastSentCache.Contains("replyNoTop1"))
	assert.False(t, g.msgMetaCache.Contains("replyNoTop1"))
}

func TestGoogleChatHandleMemberChangeTimestampGuard(t *testing.T) {
	evCh := make(chan *bridge.Event, 8)
	gc := googlechatclient.New(googlechatclient.Credentials{})
	gc.CacheUser(&googlechatclient.User{ID: "u-actor", DisplayName: "Actor"})
	gc.CacheUser(&googlechatclient.User{ID: "u-target", DisplayName: "Target"})
	_ = gc.Logout(t.Context())

	g := &GoogleChat{
		gc:        gc,
		ctx:       t.Context(),
		done:      make(chan struct{}),
		eventChan: evCh,
		chanByID:  make(map[string]string),
		idByChan:  make(map[string]string),
		nickByID:  make(map[string]string),
		idByNick:  make(map[string]string),
		realByID:  make(map[string]string),
	}

	// Zero msg.Timestamp must fall back to positive current epoch ms (never -62135596800000).
	g.handleMemberChange(&googlechatclient.Message{
		Channel: "space/AAA",
		UserID:  "u-actor",
		Members: []string{"u-target"},
	}, true)

	addEv, ok := (<-evCh).Data.(*bridge.ChannelAddEvent)
	if !ok {
		t.Fatal("expected ChannelAddEvent")
	}

	assert.Positive(t, addEv.CreateAt)

	// Non-zero msg.Timestamp is preserved verbatim.
	explicitTs := time.UnixMilli(1700000012345)
	g.handleMemberChange(&googlechatclient.Message{
		Channel:   "space/AAA",
		UserID:    "u-actor",
		Members:   []string{"u-target"},
		Timestamp: explicitTs,
	}, false)

	remEv, ok := (<-evCh).Data.(*bridge.ChannelRemoveEvent)
	if !ok {
		t.Fatal("expected ChannelRemoveEvent")
	}

	assert.Equal(t, int64(1700000012345), remEv.CreateAt)
}

func TestGoogleChatDMReceiverForRespectsCallerCtx(t *testing.T) {
	cfg := loadTestGoogleChatConfig(t, "")
	gc := googlechatclient.New(googlechatclient.Credentials{})
	gc.User = &googlechatclient.User{ID: "me-1", DisplayName: "Me"}
	gc.CacheUser(gc.User)
	gc.CacheChannel(&googlechatclient.Conversation{
		ID:              "dm/peer-uncached",
		IsDMGroup:       true,
		Type:            googlechatclient.ConversationDM,
		Members:         []string{"me-1", "u-peer-uncached"},
		MembershipState: 2,
	})

	g := &GoogleChat{
		gc:       gc,
		cfg:      cfg,
		ctx:      t.Context(),
		chanByID: make(map[string]string),
		idByChan: make(map[string]string),
		nickByID: make(map[string]string),
		idByNick: make(map[string]string),
		realByID: make(map[string]string),
	}
	g.msgParentCache, _ = lru.New[string, CachedPost](16)
	g.msgMetaCache, _ = lru.New[string, msgMeta](16)

	// Pre-canceled caller ctx must abort dmReceiverFor's ResolveUsersOnce immediately
	// instead of inheriting long-lived g.ctx, and must not poison gc.Users or miss cooldown.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	ev := g.chatMessageToEvent(canceledCtx, &googlechatclient.ChatMessage{
		ID:             "msgDMSelf11",
		TopicID:        "msgDMSelf11",
		ConversationID: "dm/peer-uncached",
		FromID:         "me-1",
		DisplayName:    "Me",
		ContentText:    "hello peer",
		CreateAt:       1700000000000,
	}, "scrollback")
	if ev == nil {
		t.Fatal("expected DirectMessageEvent")
	}

	dmEv, ok := ev.Data.(*bridge.DirectMessageEvent)
	if !ok {
		t.Fatalf("expected DirectMessageEvent, got %T", ev.Data)
	}

	if dmEv.Receiver == nil {
		t.Fatal("expected non-nil DM Receiver")
	}

	assert.Equal(t, "u-peer-uncached", dmEv.Receiver.User)
	assert.Nil(t, gc.GetUser("u-peer-uncached"))
	assert.False(t, g.isUserResolveCoolingDown("u-peer-uncached", time.Now()))
}

func TestGoogleChatAuthExpiredBlocksDebouncedTokenSave(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "gchat-tokens.json")
	cfg := loadTestGoogleChatConfig(t, "[googlechat]\nTokenSaveFile = \""+tokenFile+"\"\n")

	g := &GoogleChat{
		cfg:               cfg,
		ctx:               t.Context(),
		done:              make(chan struct{}),
		tokenSaveDebounce: 50 * time.Millisecond,
	}

	initial := googlechatclient.TokenState{
		Cookies:   map[string]string{"SID": "old-sid", "__Secure-1PSIDCC": "cc-1"},
		XSRFToken: "xsrf-1",
	}
	g.handleTokenUpdate(tokenFile, initial)

	// Rolling PSIDCC update arms the debounced timer without writing immediately.
	rolling := googlechatclient.TokenState{
		Cookies:   map[string]string{"SID": "old-sid", "__Secure-1PSIDCC": "cc-2"},
		XSRFToken: "xsrf-1",
	}
	g.handleTokenUpdate(tokenFile, rolling)

	// Auth expiry closes token writes and cancels the pending debounce timer.
	isAuth, _, _ := g.prepareWsDisconnect(googlechatclient.ErrAuthExpired)
	assert.True(t, isAuth)
	assert.True(t, g.authExpired.Load())

	// Simulate user saving fresh cookies to TokenSaveFile externally.
	freshContent := []byte(`{"cookies":{"SID":"fresh-user-sid"}}`)

	err := os.WriteFile(tokenFile, freshContent, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	// Wait past the debounce interval and also attempt a direct post-expiry handleTokenUpdate.
	time.Sleep(100 * time.Millisecond)

	staleState := googlechatclient.TokenState{
		Cookies: map[string]string{"SID": "stale-sid"},
	}
	staleState.XSRFToken = "xsrf-stale" //nolint:gosec // test fixture
	g.handleTokenUpdate(tokenFile, staleState)

	got, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, string(freshContent), string(got))
}

func TestGoogleChatRoutineReconnectWrapping(t *testing.T) {
	g := &GoogleChat{}
	g.initialLoginDone.Store(true)
	g.connected.Store(true)

	var routineGot, normalGot error

	g.handleWsDisconnect(fmt.Errorf("%w: webchannel control stop received", googlechatclient.ErrRoutineReconnect), func(err error) {
		routineGot = err
	})

	if !errors.Is(routineGot, bridge.ErrRoutineReconnect) || !errors.Is(routineGot, googlechatclient.ErrRoutineReconnect) {
		t.Fatalf("expected bridge.ErrRoutineReconnect wrapping googlechatclient.ErrRoutineReconnect, got %v", routineGot)
	}

	assert.False(t, g.Connected())

	g.connected.Store(true)
	g.handleWsDisconnect(errors.New("http 502"), func(err error) {
		normalGot = err
	})

	if errors.Is(normalGot, bridge.ErrRoutineReconnect) {
		t.Fatalf("expected non-routine error, got %v", normalGot)
	}
}

func TestGoogleChatHandleMemberRemoveEmitsRemoveBeforeRename(t *testing.T) {
	evCh := make(chan *bridge.Event, 8)
	gc := googlechatclient.New(googlechatclient.Credentials{})
	gc.User = &googlechatclient.User{ID: "u-me", DisplayName: "Me"}
	gc.CacheUser(gc.User)
	gc.CacheUser(&googlechatclient.User{ID: "u-alice", DisplayName: "Alice"})
	gc.CacheUser(&googlechatclient.User{ID: "u-bob", DisplayName: "Bob"})
	gc.CacheChannel(&googlechatclient.Conversation{
		ID:              "dm/GRP",
		IsDMGroup:       true,
		Type:            googlechatclient.ConversationGroupDM,
		Members:         []string{"u-me", "u-alice", "u-bob"},
		MembershipState: 2,
	})
	_ = gc.Logout(t.Context())

	g := &GoogleChat{
		gc:        gc,
		cfg:       loadTestGoogleChatConfig(t, ""),
		ctx:       t.Context(),
		done:      make(chan struct{}),
		eventChan: evCh,
		chanByID:  make(map[string]string),
		idByChan:  make(map[string]string),
		nickByID:  make(map[string]string),
		idByNick:  make(map[string]string),
		realByID:  make(map[string]string),
	}
	g.rebuildNames()

	// Remove u-bob from the unnamed Group DM so its derived channel slug changes (alice-bob -> alice).
	gc.CacheChannel(&googlechatclient.Conversation{
		ID:              "dm/GRP",
		IsDMGroup:       true,
		Type:            googlechatclient.ConversationGroupDM,
		Members:         []string{"u-me", "u-alice"},
		MembershipState: 2,
	})

	g.handleMemberChange(&googlechatclient.Message{
		Channel:   "dm/GRP",
		UserID:    "u-me",
		Members:   []string{"u-bob"},
		Timestamp: time.Now(),
	}, false)

	var types []string
	for len(evCh) > 0 {
		types = append(types, (<-evCh).Type)
	}

	remIdx := slices.Index(types, "channel_remove")
	updIdx := slices.Index(types, "channel_update")

	assert.NotEqual(t, -1, remIdx, "expected channel_remove event, got %v", types)
	assert.NotEqual(t, -1, updIdx, "expected channel_update event, got %v", types)
	assert.Less(t, remIdx, updIdx, "channel_remove must precede channel_update, got %v", types)
}

func TestGoogleChatDeletedQuotedAndForwardedPreview(t *testing.T) {
	gc := googlechatclient.New(googlechatclient.Credentials{})
	gc.User = &googlechatclient.User{ID: "u-me", DisplayName: "Me"}
	gc.CacheUser(gc.User)
	gc.CacheUser(&googlechatclient.User{ID: "u-alice", DisplayName: "Alice"})
	gc.CacheChannel(&googlechatclient.Conversation{
		ID:              "space/OPS",
		DisplayName:     "Ops",
		Type:            googlechatclient.ConversationSpace,
		MembershipState: 2,
	})
	_ = gc.Logout(t.Context())

	for _, tc := range []struct {
		name            string
		unicode         bool
		wantDeleted     string
		wantFwdPrefix   string
		wantQuotePrefix string
	}{
		{
			name:            "unicode enabled",
			unicode:         true,
			wantDeleted:     "\x1d(🗑️deleted)\x1d",
			wantFwdPrefix:   "🮇\u00a0",
			wantQuotePrefix: "▕ ",
		},
		{
			name:            "unicode disabled",
			unicode:         false,
			wantDeleted:     "\x1d(deleted)\x1d",
			wantFwdPrefix:   "| ",
			wantQuotePrefix: "| ",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadTestGoogleChatConfig(t, fmt.Sprintf("[googlechat]\nUnicode = %t\n", tc.unicode))
			rc := cfg.Current()

			g := &GoogleChat{
				gc:       gc,
				cfg:      cfg,
				ctx:      t.Context(),
				chanByID: make(map[string]string),
				idByChan: make(map[string]string),
				nickByID: make(map[string]string),
				idByNick: make(map[string]string),
				realByID: make(map[string]string),
			}
			g.rebuildNames()

			// 1. Deleted forwarded preview uses FormatActionSuffix(SuffixDeleted, useUnicode).
			fwdPost := &googlechatclient.ChatMessage{
				ID:             "msg-fwd-del",
				ConversationID: "space/OPS",
				FromID:         "u-alice",
				ContentText:    "fyi",
				QuotedMessage: &googlechatclient.QuotedMessage{
					ID:             "orig-1",
					ConversationID: "space/OPS",
					FromID:         "u-alice",
					DisplayName:    "Alice",
					Deleted:        true,
					IsForwarded:    true,
				},
			}
			fwdText := g.formatIncomingText(t.Context(), fwdPost, "", "", rc)
			assert.Equal(t,
				"fyi\n"+utils.AttachmentMarkerStart+"\n"+
					tc.wantFwdPrefix+"\x02@alice\x02 wrote in \x1d#ops\x1d:\n"+
					tc.wantFwdPrefix+tc.wantDeleted+"\n"+
					utils.AttachmentMarkerEnd,
				fwdText,
			)

			var renderedFwd []string

			utils.ProcessMessageText(fwdText, utils.ProcessMessageOpts{
				BlockquoteChar: tc.wantQuotePrefix,
				Unicode:        tc.unicode,
			}, func(line string) {
				renderedFwd = append(renderedFwd, line)
			})
			assert.Equal(t, []string{
				"fyi",
				tc.wantFwdPrefix + "\x02@alice\x02 wrote in \x1d#ops\x1d:",
				tc.wantFwdPrefix + tc.wantDeleted,
			}, renderedFwd)

			// 2. Deleted quoted reply prepends italicized deleted placeholder and renders cleanly via ProcessMessageText.
			quotePost := &googlechatclient.ChatMessage{
				ID:             "msg-quote-del",
				ConversationID: "space/OPS",
				FromID:         "u-alice",
				ContentText:    "agreed",
				QuotedMessage: &googlechatclient.QuotedMessage{
					ID:          "orig-2",
					FromID:      "u-alice",
					DisplayName: "Alice",
					Deleted:     true,
				},
			}
			quoteText := g.formatIncomingText(t.Context(), quotePost, "", "", rc)
			assert.Equal(t, "> **@alice** wrote:\n> "+tc.wantDeleted+"\nagreed", quoteText)

			var renderedQuote []string

			utils.ProcessMessageText(quoteText, utils.ProcessMessageOpts{
				BlockquoteChar: tc.wantQuotePrefix,
				Unicode:        tc.unicode,
			}, func(line string) {
				renderedQuote = append(renderedQuote, line)
			})
			assert.Equal(t, []string{
				tc.wantQuotePrefix + "\x02@alice\x02 wrote:",
				tc.wantQuotePrefix + tc.wantDeleted,
				"agreed",
			}, renderedQuote)

			// 3. Non-empty text with Deleted=true preserves the text; empty text with Deleted=false emits no preview.
			kept := g.formatIncomingText(t.Context(), &googlechatclient.ChatMessage{
				ID:             "msg-quote-text",
				ConversationID: "space/OPS",
				FromID:         "u-alice",
				ContentText:    "reply",
				QuotedMessage: &googlechatclient.QuotedMessage{
					FromID:      "u-alice",
					DisplayName: "Alice",
					Text:        "still present",
					Deleted:     true,
				},
			}, "", "", rc)
			assert.Equal(t, "> **@alice** wrote:\n> still present\nreply", kept)

			empty := g.formatIncomingText(t.Context(), &googlechatclient.ChatMessage{
				ID:             "msg-quote-empty",
				ConversationID: "space/OPS",
				FromID:         "u-alice",
				ContentText:    "plain",
				QuotedMessage: &googlechatclient.QuotedMessage{
					FromID:      "u-alice",
					DisplayName: "Alice",
					Deleted:     false,
				},
			}, "", "", rc)
			assert.Equal(t, "plain", empty)
		})
	}
}

func TestGoogleChatRedactMessageLogs(t *testing.T) {
	const secretErr = "googlechat stream error: confidential-space-body"

	var logBuf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&logBuf)
	l.SetLevel(logrus.DebugLevel)

	prevLogger := logger
	logger = logrus.NewEntry(l)

	t.Cleanup(func() { logger = prevLogger })

	g := &GoogleChat{
		cfg: loadTestGoogleChatConfig(t, "RedactMessageLogs = \"content\"\n"),
	}

	g.handleDisconnected(errors.New(secretErr))
	assert.NotContains(t, logBuf.String(), secretErr)
	assert.Contains(t, logBuf.String(), "WebChannel disconnected: [redacted,")

	logBuf.Reset()

	g.cfg = loadTestGoogleChatConfig(t, "RedactMessageLogs = \"off\"\n")
	g.handleDisconnected(errors.New(secretErr))
	assert.Contains(t, logBuf.String(), secretErr)
}
