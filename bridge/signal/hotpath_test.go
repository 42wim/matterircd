//go:build signal

package signal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/signalclient"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func TestEncodeDecodeSignalIDRoundTrip(t *testing.T) {
	cases := []struct {
		convID    string
		authorACI string
	}{
		{"group-id-base64-example", "11111111-2222-3333-4444-555555555555"},
		{"dm-aci", ""},
		{strings.Repeat("long-conv-", 15), strings.Repeat("long-aci-", 15)},
	}

	const ts = uint64(1712345678901)

	for _, tc := range cases {
		enc := encodeSignalID(tc.convID, tc.authorACI, ts)
		assert.Len(t, enc, signalIDEncodedLn)

		gotTS, gotFP, ok := decodeSignalID(enc)
		assert.True(t, ok)
		assert.Equal(t, ts, gotTS)
		assert.Equal(t, msgFingerprint(tc.convID, tc.authorACI), gotFP)

		gotUpperTS, gotUpperFP, okUpper := decodeSignalID(" " + strings.ToUpper(enc) + " ")
		assert.True(t, okUpper)
		assert.Equal(t, ts, gotUpperTS)
		assert.Equal(t, gotFP, gotUpperFP)
	}

	_, _, ok := decodeSignalID("bad")
	assert.False(t, ok)
}

func TestSignalCachedGroupAdminsAndChannelMember(t *testing.T) {
	s := &Signal{
		chanByID: make(map[string]string),
	}

	// Pre-init empty chanByID with nil groupAdmins must report a cache miss.
	member, cached := s.cachedChannelMember("grp1")
	assert.False(t, member)
	assert.False(t, cached)

	// After an empty rebuild, groupAdmins is non-nil so misses are authoritative.
	s.namesMu.Lock()
	s.rebuildChannelNamesLocked(nil)
	s.namesMu.Unlock()

	member, cached = s.cachedChannelMember("grp1")
	assert.False(t, member)
	assert.True(t, cached)

	groups := []*signalclient.Group{
		{
			ID:      "grp1",
			Title:   "Ops",
			Members: []string{"aci-alice", "aci-bob"},
			Admins:  []string{"aci-alice"},
		},
		{
			ID:      "grp2",
			Title:   "NoAdmins",
			Members: []string{"aci-bob"},
		},
	}

	s.namesMu.Lock()
	s.rebuildChannelNamesLocked(groups)
	s.namesMu.Unlock()

	assert.Equal(t, "@", s.ChannelUserPrefix("grp1", "aci-alice"))
	assert.Empty(t, s.ChannelUserPrefix("grp1", "aci-bob"))
	assert.Empty(t, s.ChannelUserPrefix("grp2", "aci-bob"))
	assert.True(t, s.IsChannelMember("grp1"))
	assert.True(t, s.IsChannelMember("grp2"))
	assert.False(t, s.IsChannelMember("unknown"))

	// Nil msgMetaCache must not panic in resolvePostMeta.
	_, ok := s.resolvePostMeta("grp1", "bad-id")
	assert.False(t, ok)
}

func TestSignalHistoryPruneClearsExpiredPointers(t *testing.T) {
	now := time.Now()
	backing := []historyEntry{
		{event: &bridge.Event{Type: "a"}, msgID: "1", expiresAt: now.Add(-time.Second)},
		{event: &bridge.Event{Type: "b"}, msgID: "2", expiresAt: now.Add(time.Minute)},
	}

	kept := pruneExpired(backing, now)
	assert.Len(t, kept, 1)
	assert.Equal(t, "2", kept[0].msgID)
	// Tail slot in backing array must be zeroed so expired events are GC-eligible.
	assert.Nil(t, backing[1].event)
	assert.Empty(t, backing[1].msgID)
}

func TestSignalDecodeUTF8RuneAndRenderFormattedUTF16(t *testing.T) {
	r, sz := decodeUTF8Rune("🚀ok")
	assert.Equal(t, '🚀', r)
	assert.Equal(t, 4, sz)

	r, sz = decodeUTF8Rune("")
	assert.Equal(t, rune(0), r)
	assert.Equal(t, 0, sz)

	units := utf16.Encode([]rune("Hello world"))
	opens, closes := collectStyleBounds([]signalclient.TextStyle{
		{Style: "BOLD", Start: 6, Length: 5},
	}, len(units))

	assert.Equal(t, "Hello **world**", renderFormattedUTF16(units, nil, opens, closes))
	assert.Equal(t, "Hello world", renderFormattedUTF16(units, nil, nil, nil))
}

func TestDeduplicateNameTruncatesUTF8OnRuneBoundary(t *testing.T) {
	// 30 CJK characters = 90 bytes (> 64-byte channel max and > 48-byte nick max).
	longCJK := strings.Repeat("漢", 30)
	used := make(map[string]string)

	first := deduplicateName(longCJK, "id-1", used, maxIRCChannelNameLen)
	assert.True(t, utf8.ValidString(first))
	assert.LessOrEqual(t, len(first), maxIRCChannelNameLen)
	assert.Equal(t, strings.Repeat("漢", 21), first)

	used[strings.ToLower(first)] = "id-1"

	second := deduplicateName(longCJK, "id-2", used, maxIRCChannelNameLen)
	assert.True(t, utf8.ValidString(second))
	assert.LessOrEqual(t, len(second), maxIRCChannelNameLen)
	assert.True(t, strings.HasPrefix(second, strings.Repeat("漢", 19)+"-"))
}

func TestResolveTypingTargetDoesNotLeakDMToGroup(t *testing.T) {
	s := &Signal{
		nickByACI: map[string]string{"aci-alice": "alice"},
		aciByNick: map[string]string{"alice": "aci-alice"},
		chanByID:  map[string]string{"grp-alice": "alice"},
		idByChan:  map[string]string{"alice": "grp-alice"},
	}

	ctx := context.Background()

	// Bare IRC nick must resolve to DM ACI, never to a group with the same name.
	assert.Equal(t, "aci-alice", s.resolveTypingTarget(ctx, "alice"))
	// Explicit #channel target must resolve to the group ID.
	assert.Equal(t, "grp-alice", s.resolveTypingTarget(ctx, "#alice"))
	// Unknown bare nick must not fall back to the group.
	assert.Empty(t, s.resolveTypingTarget(ctx, "unknown"))
}

func TestEmitChatPostClonesHistoryEvent(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[signal]\n"), 0o600)
	if err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}

	sc := signalclient.New(signalclient.Credentials{})
	sc.CacheUser(&signalclient.User{ACI: "aci-alice", ProfileName: "Alice"})

	metaCache, err := lru.New[string, msgMeta](16)
	if err != nil {
		t.Fatalf("create meta cache: %v", err)
	}

	evChan := make(chan *bridge.Event, 1)
	s := &Signal{
		ctx:          context.Background(),
		done:         make(chan struct{}),
		cfg:          cfg,
		sc:           sc,
		eventChan:    evChan,
		history:      newHistoryStore(10),
		msgMetaCache: metaCache,
		nickByACI:    map[string]string{"aci-alice": "alice"},
		aciByNick:    map[string]string{"alice": "aci-alice"},
	}

	post := &signalclient.ChatMessage{
		Timestamp: 1712345678901,
		ConvID:    "grp-1",
		IsGroup:   true,
		SenderACI: "aci-alice",
		Text:      "hello world",
	}

	s.emitChatPost(post, "posted", false)

	emitted := <-evChan
	emittedData, ok := emitted.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)

	// Simulate mm-go-irckit mutating event.Text in-place (e.g. ShowMentions).
	emittedData.Text = "[mention] " + emittedData.Text

	recent := s.history.getRecent("grp-1", 10)
	assert.Len(t, recent, 1)

	storedData, ok := recent[0].Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "hello world", storedData.Text)
}

func TestHandleGroupUpdateSelfRemovalEmitsRenamedDuplicateGroup(t *testing.T) {
	sc := signalclient.New(signalclient.Credentials{})
	sc.User = &signalclient.User{ACI: "aci-me", Me: true}
	sc.CacheUser(sc.User)
	sc.CacheUser(&signalclient.User{ACI: "aci-other", ProfileName: "Other"})

	grpA := &signalclient.Group{
		ID:      "grp-a",
		Title:   "Family",
		Members: []string{"aci-me", "aci-other"},
	}
	grpB := &signalclient.Group{
		ID:      "grp-b",
		Title:   "Family",
		Members: []string{"aci-me", "aci-other"},
	}

	sc.CacheGroup(grpA)
	sc.CacheGroup(grpB)

	evChan := make(chan *bridge.Event, 8)
	s := &Signal{
		ctx:            context.Background(),
		done:           make(chan struct{}),
		sc:             sc,
		eventChan:      evChan,
		chanByID:       make(map[string]string),
		idByChan:       make(map[string]string),
		nickByACI:      make(map[string]string),
		aciByNick:      make(map[string]string),
		groupSnapshots: make(map[string]*signalclient.Group),
	}

	s.initialLoginDone.Store(true)
	s.snapshotAllGroups()
	s.rebuildNames()

	assert.Equal(t, "family", s.channelNameByID("grp-a"))
	assert.True(t, strings.HasPrefix(s.channelNameByID("grp-b"), "family-"))

	// Mirror signalclient's FetchGroup/handleGroupRemoved: remove grp-a before emitting EventGroupUpdate.
	sc.RemoveGroup("grp-a")

	s.handleGroupUpdate(&signalclient.Message{
		Type:    signalclient.EventGroupUpdate,
		ConvID:  "grp-a",
		IsGroup: true,
		UserID:  "aci-other",
		Group: &signalclient.Group{
			ID:      "grp-a",
			Title:   "Family",
			Members: []string{"aci-other"},
		},
	})

	assert.Equal(t, "family", s.channelNameByID("grp-b"))

	var sawRemove, sawRenameB bool

	for len(evChan) > 0 {
		ev := <-evChan
		switch ev.Type {
		case "channel_remove":
			if d, ok := ev.Data.(*bridge.ChannelRemoveEvent); ok && d.ChannelID == "grp-a" {
				sawRemove = true
			}
		case "channel_update":
			if d, ok := ev.Data.(*bridge.ChannelUpdateEvent); ok && d.ChannelID == "grp-b" && d.Name == "family" {
				sawRenameB = true
			}
		}
	}

	assert.True(t, sawRemove)
	assert.True(t, sawRenameB)
}

func TestSignalRelativeStateSaveFileOpensSQLite(t *testing.T) {
	t.Chdir(t.TempDir())

	sc := signalclient.New(signalclient.Credentials{
		StatePath: defaultStateSaveFile,
	})

	err := sc.Login(t.Context())
	if !errors.Is(err, signalclient.ErrNotLinked) {
		t.Fatalf("expected ErrNotLinked for fresh relative SQLite store %q, got: %v", defaultStateSaveFile, err)
	}
}

func TestSignalQuoteCrossConvGuardMentionsAndDisableShowOwnModified(t *testing.T) {
	initLogger(&config.RuntimeConfig{})

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[signal]\nDisableShowOwnModified = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	metaCache, _ := lru.New[string, msgMeta](16)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	sc := signalclient.New(signalclient.Credentials{})
	sc.User = &signalclient.User{ACI: "aci-me"}

	s := &Signal{
		sc:           sc,
		cfg:          cfg,
		ctx:          ctx,
		cancel:       cancel,
		done:         make(chan struct{}),
		eventChan:    make(chan *bridge.Event, 8),
		msgMetaCache: metaCache,
		history:      newHistoryStore(20),
		aciByNick:    map[string]string{"alice": "aci-alice"},
		nickByACI:    map[string]string{"aci-alice": "alice"},
	}

	// Cross-conversation quote & GetPost must be rejected.
	postID := encodeSignalID("dm-secret", "aci-alice", 1712345678901)
	metaCache.Add(postID, msgMeta{
		convID:    "dm-secret",
		authorACI: "aci-alice",
		timestamp: 1712345678901,
	})

	_, err = s.buildQuote("grp-public", postID)
	if err == nil || !strings.Contains(err.Error(), "does not belong to this conversation") {
		t.Fatalf("expected cross-conversation quote error, got %v", err)
	}

	q, err := s.buildQuote("dm-secret", postID)
	if err != nil {
		t.Fatalf("same-conversation buildQuote failed: %v", err)
	}

	assert.Equal(t, uint64(1712345678901), q.Timestamp)

	_, err = s.GetPost(ctx, "grp-public", postID)
	if err == nil || !strings.Contains(err.Error(), "does not belong to this conversation") {
		t.Fatalf("expected cross-conversation GetPost error, got %v", err)
	}

	// Outbound mention matching must not swallow trailing sentence punctuation.
	aci, nextIdx, ok := s.matchMentionAt([]rune("Thanks @alice."), 7, map[string]struct{}{"aci-alice": {}})
	assert.True(t, ok)
	assert.Equal(t, "aci-alice", aci)
	assert.Equal(t, 13, nextIdx)

	// DisableShowOwnModified must still update local history on own remote edits/deletes.
	orig := &signalclient.ChatMessage{
		ConvID:    "grp-public",
		SenderACI: "aci-me",
		Timestamp: 1712345679000,
		IsGroup:   true,
		Text:      "before",
	}
	s.emitChatPost(orig, "posted", false)
	<-s.eventChan

	s.handlePostEdited(&signalclient.Message{
		Post: &signalclient.ChatMessage{
			ConvID:          "grp-public",
			SenderACI:       "aci-me",
			Timestamp:       1712345679500,
			TargetTimestamp: 1712345679000,
			IsGroup:         true,
			Text:            "after",
		},
	})
	assert.Empty(t, s.eventChan)

	evs := s.history.getRecent("grp-public", 10)
	assert.Len(t, evs, 1)

	stored, ok := evs[0].Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Contains(t, stored.Text, "after")

	// Initial EventConnected does not trigger RefreshGroups; EventDisconnected clears connected.
	s.dispatchClientMessage(&signalclient.Message{Type: signalclient.EventConnected})
	assert.True(t, s.connected.Load())
	assert.False(t, s.reconnectRefreshGroups.Load())

	s.dispatchClientMessage(&signalclient.Message{Type: signalclient.EventDisconnected})
	assert.False(t, s.connected.Load())
	assert.True(t, s.reconnectRefreshGroups.Load())

	// signalclient CacheMessage respects disappearing TTL and caches non-expiring posts.
	sc.CacheMessage(&signalclient.ChatMessage{
		ConvID:    "grp-public",
		SenderACI: "aci-alice",
		Timestamp: 1712345680000,
		Text:      "kept",
	})
	assert.NotNil(t, sc.GetCachedMessage("grp-public", "aci-alice", 1712345680000))
}

func TestSignalLogoutEmitsLogoutEventAndWaits(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	evChan := make(chan *bridge.Event, 4)
	sc := signalclient.New(signalclient.Credentials{})
	unregistered := false

	s := &Signal{
		sc:        sc,
		ctx:       ctx,
		cancel:    cancel,
		done:      make(chan struct{}),
		eventChan: evChan,
		unregisterReloadHook: func() {
			unregistered = true
		},
	}
	s.connected.Store(true)
	s.wg.Go(s.handleSignal)

	err := s.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout returned error: %v", err)
	}

	assert.True(t, unregistered)
	assert.True(t, s.loggedOut.Load())
	assert.False(t, s.connected.Load())

	select {
	case ev := <-evChan:
		assert.Equal(t, "logout", ev.Type)
		_, ok := ev.Data.(*bridge.LogoutEvent)
		assert.True(t, ok)
	default:
		t.Fatal("expected logout event on eventChan")
	}

	// Second Logout must be a safe no-op.
	err = s.Logout(t.Context())
	if err != nil {
		t.Fatalf("second Logout returned error: %v", err)
	}
}

func TestSignalHistoryUpdatePreservesCreateAtAndTimestamp(t *testing.T) {
	h := newHistoryStore(10)

	origEv := &bridge.Event{
		Type: eventChannelMessage,
		Data: &bridge.ChannelMessageEvent{
			ChannelID: "grp-1",
			MessageID: "msg-1",
			Text:      "original",
			ParentID:  "parent-1",
			Event:     "posted",
			CreateAt:  1000,
		},
	}
	h.add("grp-1", historyEntry{
		event:     origEv,
		msgID:     "msg-1",
		parentID:  "parent-1",
		text:      "original",
		timestamp: 1000,
		createAt:  1000,
	})

	editEv := &bridge.Event{
		Type: eventChannelMessage,
		Data: &bridge.ChannelMessageEvent{
			ChannelID: "grp-1",
			MessageID: "msg-1",
			Text:      "edited (edited)",
			Event:     eventPostEdited,
			CreateAt:  5000,
		},
	}
	h.update("grp-1", historyEntry{
		event:     editEv,
		msgID:     "msg-1",
		text:      "edited (edited)",
		timestamp: 5000,
		createAt:  5000,
	})

	recent := h.getRecent("grp-1", 10)
	assert.Len(t, recent, 1)

	stored, ok := recent[0].Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "edited (edited)", stored.Text)
	assert.Equal(t, int64(1000), stored.CreateAt)
	assert.Equal(t, "parent-1", stored.ParentID)

	// Preserving original createAt prevents getSince from replaying edited older messages as new.
	assert.Empty(t, h.getSince("grp-1", 2000))
	assert.Len(t, h.getSince("grp-1", 500), 1)
	assert.Equal(t, uint64(1000), h.convs["grp-1"].entries[0].timestamp)
}

func TestSignalHistoryChronologicalOrderAndTieBreaking(t *testing.T) {
	h := newHistoryStore(3)

	addMsg := func(convID, msgID, parentID, text string, ts int64) {
		h.add(convID, historyEntry{
			event: &bridge.Event{
				Type: eventChannelMessage,
				Data: &bridge.ChannelMessageEvent{
					ChannelID: convID,
					MessageID: msgID,
					ParentID:  parentID,
					Text:      text,
					CreateAt:  ts,
				},
			},
			msgID:     msgID,
			parentID:  parentID,
			text:      text,
			timestamp: uint64(ts), //nolint:gosec // Test timestamps are positive.
			createAt:  ts,
		})
	}

	// Insert out of order, including identical timestamps with different msgIDs.
	addMsg("grp-1", "id-c", "id-root", "needle third", 3000)
	addMsg("grp-1", "id-b", "id-root", "needle tie-b", 2000)
	addMsg("grp-1", "id-a", "id-root", "needle tie-a", 2000)
	// Inserting an older timestamp when at maxPerConv=3 must evict the oldest entry (1000), not newer ones.
	addMsg("grp-1", "id-old", "id-root", "needle old", 1000)

	recent := h.getRecent("grp-1", 10)
	assert.Len(t, recent, 3)

	gotIDs := make([]string, 0, len(recent))
	for _, ev := range recent {
		d, ok := ev.Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)

		gotIDs = append(gotIDs, d.MessageID)
	}

	assert.Equal(t, []string{"id-a", "id-b", "id-c"}, gotIDs)

	thread := h.getThread("id-root")
	assert.Len(t, thread, 3)

	threadIDs := make([]string, 0, len(thread))
	for _, ev := range thread {
		d, ok := ev.Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)

		threadIDs = append(threadIDs, d.MessageID)
	}

	assert.Equal(t, []string{"id-a", "id-b", "id-c"}, threadIDs)

	// Add a matching message in another conv at the same timestamp to verify search tie-breaking across maps.
	addMsg("grp-2", "id-0", "", "needle tie-0", 2000)

	searchRes := h.search("needle")
	assert.Len(t, searchRes, 4)

	searchIDs := make([]string, 0, len(searchRes))
	for _, ev := range searchRes {
		d, ok := ev.Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)

		searchIDs = append(searchIDs, d.MessageID)
	}

	assert.Equal(t, []string{"id-0", "id-a", "id-b", "id-c"}, searchIDs)
}

func TestSignalContactGroupLifecycleAndReplayHidesHistory(t *testing.T) {
	sc := signalclient.New(signalclient.Credentials{})
	sc.User = &signalclient.User{ACI: "aci-me", ProfileName: "Me", Me: true}
	sc.CacheUser(sc.User)
	sc.CacheUser(&signalclient.User{ACI: "aci-alice", ProfileName: "Alice"})
	sc.CacheUser(&signalclient.User{ACI: "aci-bob", ProfileName: "Bob"})

	grpExisting := &signalclient.Group{
		ID:      "grp-existing",
		Title:   "Existing",
		Members: []string{"aci-me", "aci-alice"},
	}
	sc.CacheGroup(grpExisting)

	evChan := make(chan *bridge.Event, 16)
	s := &Signal{
		ctx:            t.Context(),
		done:           make(chan struct{}),
		sc:             sc,
		eventChan:      evChan,
		chanByID:       make(map[string]string),
		idByChan:       make(map[string]string),
		nickByACI:      make(map[string]string),
		aciByNick:      make(map[string]string),
		realByACI:      make(map[string]string),
		groupSnapshots: make(map[string]*signalclient.Group),
	}

	assert.True(t, s.ReplayHidesHistory("grp-existing"))

	s.initialLoginDone.Store(true)
	s.snapshotAllGroups()
	s.rebuildNames()

	// Contact update changing nick/profile emits UserUpdateEvent; no-op update emits nothing.
	sc.CacheUser(&signalclient.User{ACI: "aci-alice", ContactName: "Alicia"})
	s.dispatchClientMessage(&signalclient.Message{Type: signalclient.EventContactUpdate})

	select {
	case ev := <-evChan:
		assert.Equal(t, "user_updated", ev.Type)

		d, ok := ev.Data.(*bridge.UserUpdateEvent)
		assert.True(t, ok)
		assert.Equal(t, "aci-alice", d.User.User)
		assert.Equal(t, "alicia", d.User.Nick)
	default:
		t.Fatal("expected user_updated event")
	}

	s.dispatchClientMessage(&signalclient.Message{Type: signalclient.EventContactUpdate})
	assert.Empty(t, evChan)

	// New group where me is a member emits ChannelCreateEvent (and not ChannelAddEvent).
	grpNew := &signalclient.Group{
		ID:      "grp-new",
		Title:   "New Group",
		Members: []string{"aci-me", "aci-alice"},
	}
	sc.CacheGroup(grpNew)
	s.handleGroupUpdate(&signalclient.Message{
		Type:    signalclient.EventGroupUpdate,
		ConvID:  "grp-new",
		IsGroup: true,
		UserID:  "aci-alice",
		Group:   grpNew,
	})

	select {
	case ev := <-evChan:
		assert.Equal(t, "channel_create", ev.Type)

		d, ok := ev.Data.(*bridge.ChannelCreateEvent)
		assert.True(t, ok)
		assert.Equal(t, "grp-new", d.ChannelID)
		assert.Equal(t, "#new-group", d.Name)
	default:
		t.Fatal("expected channel_create event")
	}

	assert.Empty(t, evChan)

	// Membership diff on existing group populates CreateAt on both ChannelAddEvent and ChannelRemoveEvent.
	grpUpdated := &signalclient.Group{
		ID:      "grp-existing",
		Title:   "Existing",
		Members: []string{"aci-me", "aci-bob"},
	}
	sc.CacheGroup(grpUpdated)
	s.handleGroupUpdate(&signalclient.Message{
		Type:    signalclient.EventGroupUpdate,
		ConvID:  "grp-existing",
		IsGroup: true,
		UserID:  "aci-me",
		Group:   grpUpdated,
	})

	var sawAdd, sawRemove bool

	for len(evChan) > 0 {
		ev := <-evChan
		switch d := ev.Data.(type) {
		case *bridge.ChannelAddEvent:
			assert.Positive(t, d.CreateAt)

			sawAdd = true
		case *bridge.ChannelRemoveEvent:
			assert.Positive(t, d.CreateAt)

			sawRemove = true
		}
	}

	assert.True(t, sawAdd)
	assert.True(t, sawRemove)

	// snapshotAllGroups prunes groups no longer present in sc.
	sc.RemoveGroup("grp-new")
	s.snapshotAllGroups()

	s.namesMu.RLock()
	_, hasNew := s.groupSnapshots["grp-new"]
	_, hasExisting := s.groupSnapshots["grp-existing"]
	s.namesMu.RUnlock()

	assert.False(t, hasNew)
	assert.True(t, hasExisting)
}

func TestSignalHandleWsConnectDisconnectAndAuthExpiredLifecycle(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[signal]\nForceSyncOnReconnect = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sc := signalclient.New(signalclient.Credentials{})
	sc.CacheGroup(&signalclient.Group{
		ID:      "grp-1",
		Title:   "Updated Title",
		Members: []string{"aci-me", "aci-bob"},
	})

	var (
		connectCalls    int
		disconnectCalls int
		lastDisconnErr  error
	)

	s := &Signal{
		sc:        sc,
		cfg:       cfg,
		ctx:       ctx,
		cancel:    cancel,
		done:      make(chan struct{}),
		eventChan: make(chan *bridge.Event, 8),
		chanByID:  make(map[string]string),
		idByChan:  make(map[string]string),
		nickByACI: make(map[string]string),
		aciByNick: make(map[string]string),
		realByACI: make(map[string]string),
		groupSnapshots: map[string]*signalclient.Group{
			"grp-1": {
				ID:      "grp-1",
				Title:   "Old Title",
				Members: []string{"aci-me"},
			},
		},
		onWsDisconnect: func(err error) {
			disconnectCalls++
			lastDisconnErr = err
		},
	}

	// Before initialLoginDone: handleWsConnect is ignored, handleWsDisconnect sets reconnect flags without invoking callback.
	s.handleWsConnect(sc, func() { connectCalls++ })
	assert.Equal(t, 0, connectCalls)

	s.handleWsDisconnect(errors.New("transient"), s.onWsDisconnect)
	assert.Equal(t, 0, disconnectCalls)
	assert.True(t, s.reconnectSyncNeeded.Load())
	assert.True(t, s.reconnectRefreshGroups.Load())

	// After initialLoginDone: handleWsConnect fires callback and does NOT clobber pre-disconnect groupSnapshots.
	s.initialLoginDone.Store(true)
	s.handleWsConnect(sc, func() { connectCalls++ })
	assert.Equal(t, 1, connectCalls)

	s.namesMu.RLock()
	snap := s.groupSnapshots["grp-1"]
	s.namesMu.RUnlock()

	if snap == nil {
		t.Fatal("expected pre-disconnect group snapshot to remain intact")
	}

	assert.Equal(t, "Old Title", snap.Title)

	// Auth expiry before initialLoginDone is latched and delivered exactly once when notifyAuthExpired runs.
	s.initialLoginDone.Store(false)
	s.handleAuthExpired(signalclient.ErrAuthExpired)
	assert.True(t, s.authExpired.Load())
	assert.Equal(t, 0, disconnectCalls)

	s.initialLoginDone.Store(true)
	s.notifyAuthExpired(signalclient.ErrAuthExpired)
	s.handleAuthExpired(signalclient.ErrAuthExpired)
	assert.Equal(t, 1, disconnectCalls)

	if !errors.Is(lastDisconnErr, bridge.ErrAuthExpired) {
		t.Fatalf("expected bridge.ErrAuthExpired, got %v", lastDisconnErr)
	}

	// Active tracked worker blocks Logout until it finishes; workers after Logout are rejected.
	s.authExpired.Store(false)

	if !s.enterWorker() {
		t.Fatal("expected enterWorker to succeed before Logout")
	}

	logoutDone := make(chan struct{})

	go func() {
		_ = s.Logout(t.Context())

		close(logoutDone)
	}()

	select {
	case <-logoutDone:
		t.Fatal("Logout returned while tracked worker was still active")
	case <-time.After(30 * time.Millisecond):
	}

	s.wg.Done()

	select {
	case <-logoutDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Logout did not return after tracked worker finished")
	}

	assert.False(t, s.enterWorker())
}

func TestSignalStubACIPromotedToNamedContactEmitsUserUpdate(t *testing.T) {
	sc := signalclient.New(signalclient.Credentials{})
	sc.User = &signalclient.User{ACI: "aci-me", ProfileName: "Me", Me: true}
	sc.CacheUser(sc.User)

	evChan := make(chan *bridge.Event, 8)
	s := &Signal{
		ctx:            t.Context(),
		done:           make(chan struct{}),
		sc:             sc,
		eventChan:      evChan,
		chanByID:       make(map[string]string),
		idByChan:       make(map[string]string),
		nickByACI:      make(map[string]string),
		aciByNick:      make(map[string]string),
		realByACI:      make(map[string]string),
		fallbackNicks:  make(map[string]string),
		groupSnapshots: make(map[string]*signalclient.Group),
	}
	s.initialLoginDone.Store(true)
	s.rebuildNames()

	// Unknown sender resolved via GetUser falls back to shortACI and records a fallback nick.
	stubInfo := s.GetUser(t.Context(), "11111111-2222-3333-4444-555555555555")
	if stubInfo == nil {
		t.Fatal("expected fallback UserInfo for unknown ACI")
	}

	assert.Equal(t, shortACI("11111111-2222-3333-4444-555555555555"), stubInfo.Nick)

	// Later contact sync populates both the previously-seen stub ACI and an unrelated new contact.
	sc.CacheUser(&signalclient.User{ACI: "11111111-2222-3333-4444-555555555555", ContactName: "Charlie"})
	sc.CacheUser(&signalclient.User{ACI: "22222222-3333-4444-5555-666666666666", ContactName: "Unseen"})
	s.dispatchClientMessage(&signalclient.Message{Type: signalclient.EventContactUpdate})

	// Only the previously-seen stub ACI emits UserUpdateEvent; the unseen contact does not flood.
	select {
	case ev := <-evChan:
		assert.Equal(t, "user_updated", ev.Type)

		d, ok := ev.Data.(*bridge.UserUpdateEvent)
		assert.True(t, ok)
		assert.Equal(t, "11111111-2222-3333-4444-555555555555", d.User.User)
		assert.Equal(t, "charlie", d.User.Nick)
	default:
		t.Fatal("expected user_updated event for promoted stub ACI")
	}

	assert.Empty(t, evChan)
}

func TestSignalHandleGroupUpdateNewGroupSelfRemovedEvictsWithoutCreate(t *testing.T) {
	sc := signalclient.New(signalclient.Credentials{})
	sc.User = &signalclient.User{ACI: "aci-me", ProfileName: "Me", Me: true}
	sc.CacheUser(sc.User)
	sc.CacheUser(&signalclient.User{ACI: "aci-other", ProfileName: "Other"})

	grp := &signalclient.Group{
		ID:      "grp-removed",
		Title:   "Removed",
		Members: []string{"aci-other"},
	}
	sc.CacheGroup(grp)

	evChan := make(chan *bridge.Event, 8)
	s := &Signal{
		ctx:            t.Context(),
		done:           make(chan struct{}),
		sc:             sc,
		eventChan:      evChan,
		chanByID:       make(map[string]string),
		idByChan:       make(map[string]string),
		nickByACI:      make(map[string]string),
		aciByNick:      make(map[string]string),
		realByACI:      make(map[string]string),
		groupSnapshots: make(map[string]*signalclient.Group),
	}

	s.handleGroupUpdate(&signalclient.Message{
		Type:    signalclient.EventGroupUpdate,
		ConvID:  "grp-removed",
		IsGroup: true,
		UserID:  "aci-other",
		Group:   grp,
	})

	assert.Nil(t, sc.GetGroup("grp-removed"))
	assert.Empty(t, evChan)

	s.namesMu.RLock()
	_, hasSnap := s.groupSnapshots["grp-removed"]
	s.namesMu.RUnlock()

	assert.False(t, hasSnap)
}

func TestSignalHistoryUpdateReSortsWhenOriginalCreateAtZero(t *testing.T) {
	h := newHistoryStore(10)
	h.add("grp-1", historyEntry{
		event: &bridge.Event{Type: eventChannelMessage, Data: &bridge.ChannelMessageEvent{MessageID: "a", CreateAt: 0}},
		msgID: "a",
	})
	h.add("grp-1", historyEntry{
		event:    &bridge.Event{Type: eventChannelMessage, Data: &bridge.ChannelMessageEvent{MessageID: "b", CreateAt: 100}},
		msgID:    "b",
		createAt: 100,
	})

	h.update("grp-1", historyEntry{
		event:    &bridge.Event{Type: eventChannelMessage, Data: &bridge.ChannelMessageEvent{MessageID: "a", CreateAt: 200}},
		msgID:    "a",
		createAt: 200,
	})

	recent := h.getRecent("grp-1", 10)
	assert.Len(t, recent, 2)

	first, ok := recent[0].Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)

	second, ok := recent[1].Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)

	assert.Equal(t, "b", first.MessageID)
	assert.Equal(t, "a", second.MessageID)
}

func TestSignalNewInitialOnWsConnectOnceAndSubsequentReconnect(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[signal]\nForceSyncOnReconnect = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("early OnConnect during Login fires onWsConnect once and allows subsequent reconnects", func(t *testing.T) {
		var connectCalls atomic.Int32

		connectCh := make(chan struct{}, 4)

		br, sc, loginErr := newWithLogin(
			t.Context(),
			cfg,
			bridge.Credentials{},
			make(chan *bridge.Event, 8),
			func() {
				connectCalls.Add(1)

				connectCh <- struct{}{}
			},
			nil,
			func(sc *signalclient.Client, _ context.Context) error {
				// Simulate Signal firing OnConnect before initialLoginDone is published.
				sc.OnConnect()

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

		assert.Equal(t, int32(1), connectCalls.Load())

		// A real disconnect followed by reconnect must invoke onWsConnect again.
		sc.OnDisconnect(errors.New("transient disconnect"))
		sc.OnConnect()

		select {
		case <-connectCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for reconnect onWsConnect")
		}

		assert.Equal(t, int32(2), connectCalls.Load())
	})

	t.Run("delayed initial OnConnect is suppressed without ForceSyncOnReconnect while later reconnects pass", func(t *testing.T) {
		var connectCalls atomic.Int32

		connectCh := make(chan struct{}, 4)
		evCh := make(chan *bridge.Event, 8)

		br, sc, loginErr := newWithLogin(
			t.Context(),
			cfg,
			bridge.Credentials{},
			evCh,
			func() {
				connectCalls.Add(1)

				connectCh <- struct{}{}
			},
			nil,
			func(sc *signalclient.Client, _ context.Context) error {
				// Simulate async StartReceiveLoops where initial OnConnect has not fired yet.
				sc.CacheUser(&signalclient.User{ACI: "aci-bob", ProfileName: "OldBob"})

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

		sc.CacheUser(&signalclient.User{ACI: "aci-bob", ProfileName: "NewBob"})

		// Delayed initial OnConnect must be suppressed and must not run ForceSyncOnReconnect.
		sc.OnConnect()
		assert.Equal(t, int32(1), connectCalls.Load())
		assert.Empty(t, evCh)

		// A subsequent silent reconnect without disconnect must still invoke onWsConnect (without ForceSyncOnReconnect).
		sc.OnConnect()
		assert.Equal(t, int32(2), connectCalls.Load())
		assert.Empty(t, evCh)

		// A disconnect followed by reconnect runs ForceSyncOnReconnect and invokes onWsConnect.
		sc.OnDisconnect(errors.New("transient disconnect"))
		sc.OnConnect()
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
			func(sc *signalclient.Client, _ context.Context) error {
				sc.OnConnect()
				sc.OnDisconnect(signalclient.ErrAuthExpired)

				return nil
			},
		)
		if !errors.Is(loginErr, signalclient.ErrAuthExpired) {
			t.Fatalf("expected ErrAuthExpired, got %v", loginErr)
		}

		assert.Equal(t, int32(0), connectCalls.Load())
	})
}

func TestSignalNewLogoutDoesNotDeadlockWithBlockedOnWsConnect(t *testing.T) {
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
			func(sc *signalclient.Client, _ context.Context) error {
				sc.OnConnect()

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

func TestSignalNewLogoutDoesNotDeadlockWithBlockedReconnectOnWsConnect(t *testing.T) {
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

	br, sc, loginErr := newWithLogin(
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
		func(sc *signalclient.Client, _ context.Context) error {
			sc.OnConnect()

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

	sc.OnDisconnect(errors.New("transient disconnect"))

	go func() {
		sc.OnConnect()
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

func BenchmarkEncodeDecodeSignalID(b *testing.B) {
	const (
		convID    = "group-id-base64-example"
		authorACI = "11111111-2222-3333-4444-555555555555"
		ts        = uint64(1712345678901)
	)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		enc := encodeSignalID(convID, authorACI, ts)
		_, _, _ = decodeSignalID(enc)
	}
}

func BenchmarkParseOutboundMarkdownUnicode(b *testing.B) {
	const text = "Hello **wörld** 🚀 and _über_ ~~test~~ with émojis 🎉"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_, _ = parseOutboundMarkdown(text)
	}
}

func BenchmarkRenderFormattedUTF16(b *testing.B) {
	units := utf16.Encode([]rune("Hello world, this is a sample Signal message with one styled span!"))
	opens, closes := collectStyleBounds([]signalclient.TextStyle{
		{Style: "BOLD", Start: 6, Length: 5},
	}, len(units))

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = renderFormattedUTF16(units, nil, opens, closes)
	}
}

func TestSignalUserIdentAndHost(t *testing.T) {
	sc := signalclient.New(signalclient.Credentials{})
	s := &Signal{
		sc:            sc,
		nickByACI:     make(map[string]string),
		aciByNick:     make(map[string]string),
		fallbackNicks: make(map[string]string),
	}

	withACI := s.userToBridgeInfo(&signalclient.User{
		ACI:         "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		PhoneNumber: "+15550100123",
		ProfileName: "Bob Example",
	})
	assert.Equal(t, "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", withACI.User)
	assert.Equal(t, "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", withACI.Ident)
	assert.Equal(t, "signal.org", withACI.Host)

	phoneFallback := s.userToBridgeInfo(&signalclient.User{
		PhoneNumber: "+15550100123",
		ProfileName: "Phone Only",
	})
	assert.Equal(t, "+15550100123", phoneFallback.Ident)
	assert.Equal(t, "signal.org", phoneFallback.Host)

	uncached := s.GetUser(t.Context(), "11111111-2222-3333-4444-555555555555")
	assert.Equal(t, "11111111-2222-3333-4444-555555555555", uncached.User)
	assert.Equal(t, "signal.org", uncached.Host)
}

func TestSignalPingNilAndDisconnected(t *testing.T) {
	nilBridge := &Signal{}

	err := nilBridge.Ping(t.Context())
	if err == nil {
		t.Fatal("expected error for nil Signal client")
	}

	err = nilBridge.Ping(t.Context(), "http")
	if err == nil {
		t.Fatal("expected error for nil Signal client (http)")
	}

	s := &Signal{sc: signalclient.New(signalclient.Credentials{})}

	err = s.Ping(t.Context())
	if err == nil {
		t.Fatal("expected error for disconnected Signal Ping")
	}

	err = s.Ping(t.Context(), "ws")
	if err == nil {
		t.Fatal("expected error for disconnected Signal Ping(ws)")
	}

	err = s.Ping(t.Context(), "http")
	if err == nil {
		t.Fatal("expected error for disconnected Signal Ping(http)")
	}
}

func TestSignalAuditB1AndParityFixes(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[signal]\nLogExcludeChannels = [\"#noisy-group\"]\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-signal-audit", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	sc := signalclient.New(signalclient.Credentials{})
	sc.User = &signalclient.User{ACI: "aci-me", ProfileName: "Me", Me: true}
	sc.CacheUser(sc.User)
	sc.CacheUser(&signalclient.User{ACI: "aci-bob", ProfileName: "Bob"})

	grpNoisy := &signalclient.Group{ID: "grp-noisy", Title: "Noisy Group", Description: "ops topic", Members: []string{"aci-me", "aci-bob"}}
	sc.CacheGroup(grpNoisy)

	evChan := make(chan *bridge.Event, 16)
	metaCache, _ := lru.New[string, msgMeta](64)
	lastSent, _ := lru.New[string, lastSentEntry](64)

	s := &Signal{
		ctx:              t.Context(),
		done:             make(chan struct{}),
		cfg:              cfg,
		sc:               sc,
		eventChan:        evChan,
		chanByID:         make(map[string]string),
		idByChan:         make(map[string]string),
		nickByACI:        make(map[string]string),
		aciByNick:        make(map[string]string),
		realByACI:        make(map[string]string),
		fallbackNicks:    make(map[string]string),
		groupSnapshots:   make(map[string]*signalclient.Group),
		lastTyping:       make(map[string]time.Time),
		history:          newHistoryStore(32),
		msgMetaCache:     metaCache,
		msgLastSentCache: lastSent,
	}
	s.initialLoginDone.Store(true)
	s.snapshotAllGroups()
	s.rebuildNames()

	// #6: Cache-only IsLogExcludedChannelID matches configured #slug.
	assert.True(t, s.IsLogExcludedChannelID("grp-noisy"))
	assert.False(t, s.IsLogExcludedChannelID("grp-unknown"))

	// #10: #channel lookups do not fall through to 1:1 DMs, and Note-to-Self is recognized.
	assert.Empty(t, s.GetChannelID(t.Context(), "#bob", ""))
	assert.False(t, s.IsDMChannelName("#bob"))
	assert.Equal(t, "aci-bob", s.GetChannelID(t.Context(), "bob", ""))
	assert.True(t, s.IsDMChannelName("aci-bob"))
	assert.True(t, s.IsDMChannelName("aci-me"))

	// Group rename emits only ChannelUpdateEvent (mm-go-irckit preserves ghosts/topic for joined
	// channels; omitting ChannelAddEvent/ChannelTopicEvent avoids force-joining parted groups).
	renamedGrp := &signalclient.Group{ID: "grp-noisy", Title: "Renamed Group", Description: "ops topic", Members: []string{"aci-me", "aci-bob"}}
	sc.CacheGroup(renamedGrp)
	s.handleGroupUpdate(&signalclient.Message{
		Type:    signalclient.EventGroupUpdate,
		ConvID:  "grp-noisy",
		IsGroup: true,
		UserID:  "aci-me",
		Group:   renamedGrp,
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

	// B1: Displaced-slug rename is emitted BEFORE ChannelCreateEvent, which has leading '#'.
	displacing := &signalclient.Group{ID: "grp-a-first", Title: "Renamed Group", Members: []string{"aci-me", "aci-bob"}}
	sc.CacheGroup(displacing)
	s.handleGroupUpdate(&signalclient.Message{
		Type:    signalclient.EventGroupUpdate,
		ConvID:  "grp-a-first",
		IsGroup: true,
		UserID:  "aci-me",
		Group:   displacing,
	})

	var evOrder []string

	for len(evChan) > 0 {
		ev := <-evChan
		evOrder = append(evOrder, ev.Type)

		if d, ok := ev.Data.(*bridge.ChannelCreateEvent); ok {
			assert.True(t, strings.HasPrefix(d.Name, "#"), "ChannelCreateEvent.Name must start with #: %q", d.Name)
		}
	}

	createIdx := slices.Index(evOrder, "channel_create")
	updateIdx := slices.Index(evOrder, "channel_update")

	assert.GreaterOrEqual(t, createIdx, 0)
	assert.GreaterOrEqual(t, updateIdx, 0)
	assert.Less(t, updateIdx, createIdx, "displaced channel_update must precede channel_create")

	// #11: Edit/delete preserves ParentID, does not mutate post.Text, evicts caches, and enforces TTL.
	const (
		parentTS = uint64(1700000001000)
		replyTS  = uint64(1700000002000)
	)

	replyPost := &signalclient.ChatMessage{
		Timestamp: replyTS,
		ConvID:    "grp-noisy",
		IsGroup:   true,
		SenderACI: "aci-bob",
		Text:      "original reply",
		Quote:     &signalclient.Quote{Timestamp: parentTS, AuthorACI: "aci-me", Text: "parent"},
	}
	s.handlePosted(&signalclient.Message{Type: signalclient.EventPosted, Post: replyPost})

	for len(evChan) > 0 {
		<-evChan
	}

	wantParentID := encodeSignalID("grp-noisy", "aci-me", parentTS)
	replyMsgID := encodeSignalID("grp-noisy", "aci-bob", replyTS)

	s.handlePostEdited(&signalclient.Message{
		Type: signalclient.EventPostEdited,
		Post: &signalclient.ChatMessage{
			Timestamp:       replyTS + 100,
			TargetTimestamp: replyTS,
			ConvID:          "grp-noisy",
			IsGroup:         true,
			SenderACI:       "aci-bob",
			Text:            "edited reply",
		},
	})

	editEv := <-evChan
	editData, ok := editEv.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, wantParentID, editData.ParentID)

	// GetPost falls back to s.history when sc.msgCache does not have the post.
	qp, qpErr := s.GetPost(t.Context(), "grp-noisy", replyMsgID)
	if qpErr != nil {
		t.Fatal(qpErr)
	}

	assert.Contains(t, qp.Text, "edited reply")

	delPost := &signalclient.ChatMessage{
		Timestamp:       replyTS + 200,
		TargetTimestamp: replyTS,
		ConvID:          "grp-noisy",
		IsGroup:         true,
		SenderACI:       "aci-bob",
		Text:            "keep-original",
	}
	s.handlePostDeleted(&signalclient.Message{Type: signalclient.EventPostDeleted, Post: delPost})
	assert.Equal(t, "keep-original", delPost.Text)

	delEv := <-evChan
	delData, ok := delEv.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, wantParentID, delData.ParentID)

	// Deleted real encoded Signal ID stays tombstoned across repeated resolvePostMeta calls
	// so decodeSignalID cannot resurrect it.
	_, foundDeleted1 := s.resolvePostMeta("grp-noisy", replyMsgID)
	_, foundDeleted2 := s.resolvePostMeta("grp-noisy", replyMsgID)

	assert.False(t, foundDeleted1)
	assert.False(t, foundDeleted2)

	// Expired real encoded Signal ID stays tombstoned across repeated resolvePostMeta calls,
	// and is pruned from GetLastSentMsgs.
	expiredTS := uint64(1700000003000)
	expiredID := encodeSignalID("grp-noisy", "aci-me", expiredTS)
	s.msgLastSentCache.Add(expiredID, lastSentEntry{text: "secret", expiresAt: time.Now().Add(-time.Second)})
	s.msgMetaCache.Add(expiredID, msgMeta{convID: "grp-noisy", timestamp: expiredTS, authorACI: "aci-me", isGroup: true, expiresAt: time.Now().Add(-time.Second)})
	assert.Empty(t, s.GetLastSentMsgs())

	_, foundExpired1 := s.resolvePostMeta("grp-noisy", expiredID)
	_, foundExpired2 := s.resolvePostMeta("grp-noisy", expiredID)

	assert.False(t, foundExpired1)
	assert.False(t, foundExpired2)

	// Pending self-echo expiry recorded before recordSentMessage applies to msgMetaCache and msgLastSentCache.
	pendingTS := uint64(1700000004000)
	pendingID := encodeSignalID("grp-noisy", "aci-me", pendingTS)
	s.history.setExpiry("grp-noisy", pendingID, time.Now().Add(-time.Second))
	recordedID := s.recordSentMessage("grp-noisy", true, pendingTS, "ephemeral", "")
	assert.Equal(t, pendingID, recordedID)
	assert.Empty(t, s.GetLastSentMsgs())

	_, foundPendingExpired := s.resolvePostMeta("grp-noisy", pendingID)
	assert.False(t, foundPendingExpired)

	// Part restores groupSnapshots when LeaveGroup fails.
	err = s.Part(t.Context(), "grp-noisy")
	if err == nil {
		t.Fatal("expected Part to fail on uninitialized signalmeow client")
	}

	s.namesMu.RLock()
	_, restoredSnap := s.groupSnapshots["grp-noisy"]
	s.namesMu.RUnlock()
	assert.True(t, restoredSnap)

	// #12: Logout drops post-logout sendEvent and clears all E2EE caches.
	err = s.Logout(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	assert.False(t, s.Connected())

	s.sendEvent(&bridge.Event{Type: "channel_message"})
	assert.Empty(t, s.history.getRecent("grp-noisy", 10))
	assert.Zero(t, s.msgMetaCache.Len())
	assert.Zero(t, s.msgLastSentCache.Len())
}

func TestSignalFormatAttachmentMetadataUnicode(t *testing.T) {
	atts := []signalclient.Attachment{
		{Filename: "photo.jpg", ContentType: "image/jpeg", Size: 120 * 1024},
		{ContentType: "image/jpeg", Size: 72 * 1024},
		{Size: 512},
		{},
	}

	assert.Equal(t,
		"[attachment: photo.jpg, image/jpeg, 120 KBytes] [attachment: image/jpeg, 72 KBytes] [attachment: 1 KBytes] [attachment]",
		formatAttachmentMetadata(atts, false, ""),
	)
	assert.Equal(t,
		"\x1f[📎attachment: photo.jpg, image/jpeg, 120 KBytes]\x1f \x1f[📎attachment: image/jpeg, 72 KBytes]\x1f \x1f[📎attachment: 1 KBytes]\x1f \x1f[📎attachment]\x1f",
		formatAttachmentMetadata(atts, true, "\x1f"),
	)

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[signal]\nUnicode = true\nMarkdownLinkText = '\\x0312'\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-signal-att", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	s := &Signal{cfg: cfg}
	post := &signalclient.ChatMessage{
		Text:        "see attached",
		Attachments: []signalclient.Attachment{{Filename: "report.pdf", ContentType: "application/pdf", Size: 4096}},
	}
	assert.Equal(t, "see attached \x0312[📎attachment: report.pdf, application/pdf, 4 KBytes]\x03", s.composePostText(post))

	postOnly := &signalclient.ChatMessage{
		Attachments: []signalclient.Attachment{{ContentType: "image/jpeg", Size: 72 * 1024, Width: 1542, Height: 2048}},
	}
	assert.Equal(t, "\x0312[📎attachment: image/jpeg, 1542×2048, 72 KBytes]\x03", s.composePostText(postOnly))
}

func TestSignalWhoisParity(t *testing.T) {
	// Nil client and empty userID guards return empty/safe defaults without panicking.
	nilBridge := &Signal{}

	status, err := nilBridge.StatusUser(t.Context(), "11111111-2222-3333-4444-555555555555")
	if err != nil {
		t.Fatal(err)
	}

	assert.Empty(t, status)
	assert.Equal(t, bridge.UserDetails{}, nilBridge.UserDetails(t.Context(), "11111111-2222-3333-4444-555555555555"))

	chs, err := nilBridge.GetUserChannels(t.Context(), "11111111-2222-3333-4444-555555555555")
	if err != nil {
		t.Fatal(err)
	}

	assert.Empty(t, chs)

	const (
		meACI    = "00000000-0000-0000-0000-000000000001"
		aliceACI = "11111111-2222-3333-4444-555555555555"
		bobACI   = "22222222-3333-4444-5555-666666666666"
	)

	sc := signalclient.New(signalclient.Credentials{})
	sc.User = &signalclient.User{
		ACI:         meACI,
		PhoneNumber: "+15550100000",
		ProfileName: "Me",
		Me:          true,
	}
	sc.CacheUser(sc.User)
	sc.CacheUser(&signalclient.User{
		ACI:         aliceACI,
		PhoneNumber: "+15550100111",
		Username:    "alice.01",
		ProfileName: "Alice",
		AboutEmoji:  "🏔️",
		About:       "Hiking",
	})
	sc.CacheUser(&signalclient.User{
		ACI:         bobACI,
		ProfileName: "Bob",
	})
	sc.CacheGroup(&signalclient.Group{
		ID:      "grp-ops",
		Title:   "Ops",
		Members: []string{meACI, aliceACI},
	})
	sc.CacheGroup(&signalclient.Group{
		ID:      "grp-other",
		Title:   "Other",
		Members: []string{meACI, bobACI},
	})

	s := &Signal{
		sc:        sc,
		chanByID:  make(map[string]string),
		idByChan:  make(map[string]string),
		nickByACI: make(map[string]string),
		aciByNick: make(map[string]string),
	}
	s.rebuildNames()

	// Empty userID guard on live bridge.
	status, err = s.StatusUser(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}

	assert.Empty(t, status)
	assert.Equal(t, bridge.UserDetails{}, s.UserDetails(t.Context(), ""))

	chs, err = s.GetUserChannels(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}

	assert.Empty(t, chs)

	// StatusUser surfaces About via online (...) while IsOnline stays true (RPL_WHOISSPECIAL, no DM RPL_AWAY spam).
	status, err = s.StatusUser(t.Context(), aliceACI)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "online (About: 🏔️ Hiking)", status)
	assert.True(t, s.IsOnline(status))

	status, err = s.StatusUser(t.Context(), bobACI)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "online", status)
	assert.True(t, s.IsOnline(status))

	// UserDetails reports phone and own-ACI verified status (including via alias).
	assert.Equal(t, bridge.UserDetails{Phone: "+15550100000", Secure: true}, s.UserDetails(t.Context(), "+15550100000"))
	assert.Equal(t, bridge.UserDetails{Phone: "+15550100111", Secure: false}, s.UserDetails(t.Context(), aliceACI))

	// GetUserChannels resolves memberships via GetUserGroupIDs including alias lookup.
	chs, err = s.GetUserChannels(t.Context(), "alice.01")
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, []string{"ops"}, chs)
}

func TestSignalResolvePostMetaCaseInsensitiveTombstoneAndExpiry(t *testing.T) {
	sc := signalclient.New(signalclient.Credentials{})
	aliceACI := "11111111-2222-3333-4444-555555555555"
	sc.User = &signalclient.User{ACI: aliceACI, Me: true}
	sc.CacheUser(sc.User)
	sc.CacheGroup(&signalclient.Group{ID: "grp-1", Title: "Ops", Members: []string{aliceACI}})

	metaCache, _ := lru.New[string, msgMeta](64)
	s := &Signal{
		sc:           sc,
		msgMetaCache: metaCache,
	}

	tsDeleted := uint64(1700000001000)
	delID := encodeSignalID("grp-1", aliceACI, tsDeleted)
	metaCache.Add(delID, msgMeta{deleted: true})

	// Uppercase ID must hit the lowercase delete tombstone and not resurrect via decodeSignalID.
	_, ok := s.resolvePostMeta("grp-1", "@@"+strings.ToUpper(delID))
	assert.False(t, ok)

	tsExpired := uint64(1700000002000)
	expID := encodeSignalID("grp-1", aliceACI, tsExpired)
	metaCache.Add(expID, msgMeta{
		convID:    "grp-1",
		timestamp: tsExpired,
		authorACI: aliceACI,
		isGroup:   true,
		expiresAt: time.Now().Add(-time.Second),
	})

	_, ok = s.resolvePostMeta("grp-1", strings.ToUpper(expID))
	assert.False(t, ok)

	tsValid := uint64(1700000003000)
	validID := encodeSignalID("grp-1", aliceACI, tsValid)
	metaCache.Add(validID, msgMeta{
		convID:    "grp-1",
		timestamp: tsValid,
		authorACI: aliceACI,
		isGroup:   true,
	})

	got, ok := s.resolvePostMeta("grp-1", "@@"+strings.ToUpper(validID))
	assert.True(t, ok)
	assert.Equal(t, tsValid, got.timestamp)
}

func TestSignalDeleteForMeOfSessionSentMessageNotDropped(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(""), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	ownACI := "11111111-2222-3333-4444-555555555555"
	sc := signalclient.New(signalclient.Credentials{})
	sc.User = &signalclient.User{ACI: ownACI, ProfileName: "Me", Me: true}
	sc.CacheUser(sc.User)
	sc.CacheGroup(&signalclient.Group{ID: "grp-1", Title: "Ops", Members: []string{ownACI}})

	metaCache, _ := lru.New[string, msgMeta](64)
	lastSent, _ := lru.New[string, lastSentEntry](64)
	evCh := make(chan *bridge.Event, 8)

	s := &Signal{
		sc:               sc,
		cfg:              cfg,
		ctx:              t.Context(),
		done:             make(chan struct{}),
		eventChan:        evCh,
		msgMetaCache:     metaCache,
		msgLastSentCache: lastSent,
		history:          newHistoryStore(20),
		chanByID:         make(map[string]string),
		idByChan:         make(map[string]string),
		nickByACI:        make(map[string]string),
		aciByNick:        make(map[string]string),
		realByACI:        make(map[string]string),
		fallbackNicks:    make(map[string]string),
	}
	s.rebuildNames()

	origTS := uint64(time.Now().Add(-5 * time.Second).UnixMilli()) //nolint:gosec // Positive Unix millisecond timestamp.
	msgID := s.recordSentMessage("grp-1", true, origTS, "hello", "")

	// Simulate phone-initiated DeleteForMe with distinct delete timestamp and original TargetTimestamp.
	s.handlePostDeleted(&signalclient.Message{
		Type:    signalclient.EventPostDeleted,
		ConvID:  "grp-1",
		IsGroup: true,
		Post: &signalclient.ChatMessage{
			Timestamp:       origTS + 500,
			TargetTimestamp: origTS,
			ConvID:          "grp-1",
			IsGroup:         true,
			SenderACI:       ownACI,
		},
	})

	evs := drainSignalEvents(evCh)
	assert.Len(t, evs, 1)

	cm, ok := evs[0].Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, eventPostDeleted, cm.Event)
	assert.Equal(t, msgID, cm.MessageID)
	assert.Equal(t, "hello \x1d(deleted)\x1d", cm.Text)
	assert.Empty(t, s.GetLastSentMsgs())

	histEvs := s.history.getRecent("grp-1", 10)
	if assert.Len(t, histEvs, 1) {
		histCM, ok := histEvs[0].Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Equal(t, "\x1d(deleted)\x1d", histCM.Text)
	}

	assert.Empty(t, s.SearchPosts(t.Context(), "hello"))

	_, resolved := s.resolvePostMeta("grp-1", msgID)
	assert.False(t, resolved)
}

func TestSignalPrepareWsConnectRestoresConnectedAndChecksMidSyncDisconnect(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(""), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	sc := signalclient.New(signalclient.Credentials{})
	s := &Signal{
		sc:            sc,
		cfg:           cfg,
		ctx:           t.Context(),
		done:          make(chan struct{}),
		chanByID:      make(map[string]string),
		idByChan:      make(map[string]string),
		nickByACI:     make(map[string]string),
		aciByNick:     make(map[string]string),
		realByACI:     make(map[string]string),
		fallbackNicks: make(map[string]string),
	}
	s.initialLoginDone.Store(true)
	s.initialConnectSent.Store(true)
	s.initialClientConnectSeen.Store(true)

	// Disconnect clears s.connected; prepareWsConnect restores s.connected even if EventConnected was dropped.
	s.handleWsDisconnect(errors.New("drop"), nil)
	assert.False(t, s.connected.Load())
	assert.True(t, s.prepareWsConnect(sc))
	assert.True(t, s.connected.Load())

	// Stale EventDisconnected draining from MessageChan while signalclient is already connected
	// must NOT clear s.connected or suppress prepareWsConnect.
	s.handleWsDisconnect(errors.New("drop"), nil)

	s.clientConnectedFn = func() bool { return true }
	s.reconnectSyncHook = func() {
		s.dispatchClientMessage(&signalclient.Message{Type: signalclient.EventDisconnected})
	}

	assert.True(t, s.prepareWsConnect(sc))
	assert.True(t, s.connected.Load())

	// Genuine mid-sync disconnect (client no longer connected) aborts prepareWsConnect.
	s.handleWsDisconnect(errors.New("drop"), nil)

	s.clientConnectedFn = func() bool { return false }
	s.reconnectSyncHook = func() {
		s.dispatchClientMessage(&signalclient.Message{Type: signalclient.EventDisconnected})
	}

	assert.False(t, s.prepareWsConnect(sc))
	assert.False(t, s.connected.Load())
}

func TestSignalRunReconnectSyncSerializedByMutex(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(""), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	var (
		active    atomic.Int32
		maxActive atomic.Int32
		firstIn   = make(chan struct{})
		release   = make(chan struct{})
		calls     atomic.Int32
	)

	sc := signalclient.New(signalclient.Credentials{})
	s := &Signal{
		sc:            sc,
		cfg:           cfg,
		ctx:           t.Context(),
		done:          make(chan struct{}),
		chanByID:      make(map[string]string),
		idByChan:      make(map[string]string),
		nickByACI:     make(map[string]string),
		aciByNick:     make(map[string]string),
		realByACI:     make(map[string]string),
		fallbackNicks: make(map[string]string),
	}
	s.reconnectSyncHook = func() {
		cur := active.Add(1)

		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}

		if calls.Add(1) == 1 {
			close(firstIn)
			<-release
		}

		active.Add(-1)
	}

	var wg sync.WaitGroup

	wg.Go(func() {
		s.runReconnectSync(sc)
	})

	<-firstIn

	wg.Go(func() {
		s.runReconnectSync(sc)
	})

	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	assert.Equal(t, int32(2), calls.Load())
	assert.Equal(t, int32(1), maxActive.Load())
}

func TestSignalExistingGroupRenameEmitsDisplacedBeforeRenamed(t *testing.T) {
	ownACI := "11111111-2222-3333-4444-555555555555"
	sc := signalclient.New(signalclient.Credentials{})
	sc.User = &signalclient.User{ACI: ownACI, ProfileName: "Me", Me: true}
	sc.CacheUser(sc.User)

	// grp-z initially owns #alpha; grp-a initially owns #beta.
	// When grp-a renames to "Alpha", grp-a sorts first and takes #alpha, displacing grp-z to #alpha-<hash>.
	grpZ := &signalclient.Group{ID: "grp-z", Title: "Alpha", Members: []string{ownACI}}
	grpA := &signalclient.Group{ID: "grp-a", Title: "Beta", Members: []string{ownACI}}

	sc.CacheGroup(grpZ)
	sc.CacheGroup(grpA)

	evCh := make(chan *bridge.Event, 16)
	s := &Signal{
		sc:             sc,
		ctx:            t.Context(),
		done:           make(chan struct{}),
		eventChan:      evCh,
		chanByID:       make(map[string]string),
		idByChan:       make(map[string]string),
		nickByACI:      make(map[string]string),
		aciByNick:      make(map[string]string),
		realByACI:      make(map[string]string),
		fallbackNicks:  make(map[string]string),
		groupSnapshots: make(map[string]*signalclient.Group),
	}
	s.snapshotAllGroups()
	s.rebuildNames()

	assert.Equal(t, "alpha", s.channelNameByID("grp-z"))
	assert.Equal(t, "beta", s.channelNameByID("grp-a"))

	updatedA := &signalclient.Group{ID: "grp-a", Title: "Alpha", Members: []string{ownACI}}
	sc.CacheGroup(updatedA)
	s.handleGroupUpdate(&signalclient.Message{
		Type:    signalclient.EventGroupUpdate,
		ConvID:  "grp-a",
		IsGroup: true,
		Group:   updatedA,
		UserID:  ownACI,
	})

	evs := drainSignalEvents(evCh)

	var updates []*bridge.ChannelUpdateEvent

	for _, ev := range evs {
		if cu, ok := ev.Data.(*bridge.ChannelUpdateEvent); ok {
			updates = append(updates, cu)
		}
	}

	assert.Len(t, updates, 2)
	// Displaced grp-z MUST vacate #alpha BEFORE grp-a moves into #alpha.
	assert.Equal(t, "grp-z", updates[0].ChannelID)
	assert.True(t, strings.HasPrefix(updates[0].Name, "alpha-"))
	assert.Equal(t, "grp-a", updates[1].ChannelID)
	assert.Equal(t, "alpha", updates[1].Name)
}

func TestSignalFormatOutboundCTCPAction(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(""), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	aliceACI := "22222222-3333-4444-5555-666666666666"
	sc := signalclient.New(signalclient.Credentials{})
	sc.CacheUser(&signalclient.User{ACI: aliceACI, ProfileName: "Alice"})
	sc.CacheGroup(&signalclient.Group{ID: "grp-1", Title: "Ops", Members: []string{aliceACI}})

	s := &Signal{
		sc:            sc,
		cfg:           cfg,
		chanByID:      make(map[string]string),
		idByChan:      make(map[string]string),
		nickByACI:     make(map[string]string),
		aciByNick:     make(map[string]string),
		realByACI:     make(map[string]string),
		fallbackNicks: make(map[string]string),
	}
	s.rebuildNames()

	// Plain DM /me unwraps CTCP ACTION and applies Signal ITALIC style.
	body, mentions, styles := s.formatOutboundMessage("\x01ACTION waves\x01", aliceACI, false)
	assert.Equal(t, "waves", body)
	assert.Empty(t, mentions)
	assert.Equal(t, []signalclient.TextStyle{{Style: styleItalic, Start: 0, Length: 5}}, styles)

	// Nested Markdown and surrogate-pair emoji compute UTF-16 lengths accurately.
	body, _, styles = s.formatOutboundMessage("\x01ACTION waves **hard** 🚀\x01", aliceACI, false)
	assert.Equal(t, "waves hard 🚀", body)
	assert.Equal(t, []signalclient.TextStyle{
		{Style: styleItalic, Start: 0, Length: 13},
		{Style: styleBold, Start: 6, Length: 4},
	}, styles)

	// Inner italic Markdown inside /me must not produce duplicate/overlapping ITALIC spans.
	body, _, styles = s.formatOutboundMessage("\x01ACTION *waves*\x01", aliceACI, false)
	assert.Equal(t, "waves", body)
	assert.Equal(t, []signalclient.TextStyle{{Style: styleItalic, Start: 0, Length: 5}}, styles)
	assert.Equal(t, "*waves*", s.formatIncomingBody(&signalclient.ChatMessage{Text: body, TextStyles: styles}))

	body, _, styles = s.formatOutboundMessage("\x01ACTION waves ***hard***\x01", aliceACI, false)
	assert.Equal(t, "waves hard", body)
	assert.Equal(t, []signalclient.TextStyle{
		{Style: styleItalic, Start: 0, Length: 10},
		{Style: styleBold, Start: 6, Length: 4},
	}, styles)

	// Group /me with @mention replaces @alice with \uFFFC and adjusts outer ITALIC range.
	body, mentions, styles = s.formatOutboundMessage("\x01ACTION pokes @alice!\x01", "grp-1", true)
	assert.Equal(t, "pokes \uFFFC!", body)
	assert.Equal(t, []signalclient.Mention{{AuthorACI: aliceACI, Start: 6, Length: 1}}, mentions)
	assert.Equal(t, []signalclient.TextStyle{{Style: styleItalic, Start: 0, Length: 8}}, styles)

	// Empty action does not leak control bytes or zero-length styles.
	body, _, styles = s.formatOutboundMessage("\x01ACTION \x01", aliceACI, false)
	assert.Empty(t, body)
	assert.Empty(t, styles)

	// DisableMarkdown still unwraps CTCP ACTION and italicizes without parsing Markdown delimiters.
	noMDPath := filepath.Join(t.TempDir(), "nomd.toml")

	err = os.WriteFile(noMDPath, []byte("[signal]\nDisableMarkdown = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	noMDCfg, err := config.Load(noMDPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	s.cfg = noMDCfg
	body, _, styles = s.formatOutboundMessage("\x01ACTION waves *hello*\x01", aliceACI, false)
	assert.Equal(t, "waves *hello*", body)
	assert.Equal(t, []signalclient.TextStyle{{Style: styleItalic, Start: 0, Length: 13}}, styles)
}

func TestSignalLocalGroupMutationsEmitIRCEventsAndIdempotentEcho(t *testing.T) {
	ownACI := "11111111-2222-3333-4444-555555555555"
	aliceACI := "22222222-3333-4444-5555-666666666666"
	sc := signalclient.New(signalclient.Credentials{})
	sc.User = &signalclient.User{ACI: ownACI, ProfileName: "Me", Me: true}
	sc.CacheUser(sc.User)
	sc.CacheUser(&signalclient.User{ACI: aliceACI, ProfileName: "Alice"})
	sc.CacheGroup(&signalclient.Group{ID: "grp-1", Title: "Ops", Description: "old", Members: []string{ownACI}})

	evCh := make(chan *bridge.Event, 16)
	s := &Signal{
		sc:             sc,
		ctx:            t.Context(),
		done:           make(chan struct{}),
		eventChan:      evCh,
		chanByID:       make(map[string]string),
		idByChan:       make(map[string]string),
		nickByACI:      make(map[string]string),
		aciByNick:      make(map[string]string),
		realByACI:      make(map[string]string),
		fallbackNicks:  make(map[string]string),
		groupSnapshots: make(map[string]*signalclient.Group),
	}
	s.snapshotAllGroups()
	s.rebuildNames()

	// Local Invite + SetTopic EventGroupUpdate emits channel_add and channel_topic.
	invited := &signalclient.Group{ID: "grp-1", Title: "Ops", Description: "new", Members: []string{ownACI, aliceACI}}
	sc.CacheGroup(invited)
	s.handleGroupUpdate(&signalclient.Message{
		Type:    signalclient.EventGroupUpdate,
		ConvID:  "grp-1",
		IsGroup: true,
		Group:   invited,
		UserID:  ownACI,
	})

	evs := drainSignalEvents(evCh)
	assert.Len(t, evs, 2)
	assert.Equal(t, "channel_add", evs[0].Type)
	assert.Equal(t, "channel_topic", evs[1].Type)

	// Re-delivering the same state (e.g. from another linked device) is a no-op.
	s.handleGroupUpdate(&signalclient.Message{
		Type:    signalclient.EventGroupUpdate,
		ConvID:  "grp-1",
		IsGroup: true,
		Group:   invited,
		UserID:  ownACI,
	})
	assert.Empty(t, drainSignalEvents(evCh))

	// Local Kick EventGroupUpdate emits channel_remove.
	kicked := &signalclient.Group{ID: "grp-1", Title: "Ops", Description: "new", Members: []string{ownACI}}
	sc.CacheGroup(kicked)
	s.handleGroupUpdate(&signalclient.Message{
		Type:    signalclient.EventGroupUpdate,
		ConvID:  "grp-1",
		IsGroup: true,
		Group:   kicked,
		UserID:  ownACI,
	})

	evs = drainSignalEvents(evCh)
	assert.Len(t, evs, 1)
	assert.Equal(t, "channel_remove", evs[0].Type)
}

func TestSignalRecordSentMessageAppliesGroupDisappearingTTL(t *testing.T) {
	ownACI := "11111111-2222-3333-4444-555555555555"
	sc := signalclient.New(signalclient.Credentials{})
	sc.User = &signalclient.User{ACI: ownACI, ProfileName: "Me", Me: true}
	sc.CacheUser(sc.User)
	sc.CacheGroup(&signalclient.Group{
		ID:                           "grp-ttl",
		Title:                        "Ephemeral",
		DisappearingMessagesDuration: 60,
		Members:                      []string{ownACI},
	})

	metaCache, _ := lru.New[string, msgMeta](64)
	lastSent, _ := lru.New[string, lastSentEntry](64)

	s := &Signal{
		sc:               sc,
		ctx:              t.Context(),
		msgMetaCache:     metaCache,
		msgLastSentCache: lastSent,
		history:          newHistoryStore(20),
		chanByID:         make(map[string]string),
		idByChan:         make(map[string]string),
		nickByACI:        make(map[string]string),
		aciByNick:        make(map[string]string),
		realByACI:        make(map[string]string),
		fallbackNicks:    make(map[string]string),
	}
	s.rebuildNames()

	tsMillis := time.Now().UnixMilli()
	ts := uint64(tsMillis) //nolint:gosec // Positive Unix millisecond timestamp.
	wantExp := computeMessageExpiry(tsMillis, 60)
	msgID := s.recordSentMessage("grp-ttl", true, ts, "secret", "")

	meta, ok := metaCache.Peek(msgID)
	assert.True(t, ok)
	assert.Equal(t, wantExp, meta.expiresAt)

	sent, ok := lastSent.Peek(msgID)
	assert.True(t, ok)
	assert.Equal(t, wantExp, sent.expiresAt)

	entry, ok := s.history.get("grp-ttl", msgID)
	assert.True(t, ok)
	assert.Equal(t, wantExp, entry.expiresAt)

	// Later expiry does not extend existing TTL; earlier expiry tightens it.
	s.applyExpiryToCaches(msgID, wantExp.Add(5*time.Minute))
	s.history.setExpiry("grp-ttl", msgID, wantExp.Add(5*time.Minute))

	meta, _ = metaCache.Peek(msgID)
	assert.Equal(t, wantExp, meta.expiresAt)

	tighter := wantExp.Add(-30 * time.Second)
	s.applyExpiryToCaches(msgID, tighter)
	s.history.setExpiry("grp-ttl", msgID, tighter)

	meta, _ = metaCache.Peek(msgID)
	assert.Equal(t, tighter, meta.expiresAt)

	entry, _ = s.history.get("grp-ttl", msgID)
	assert.Equal(t, tighter, entry.expiresAt)

	// CTCP ACTION messages record clean *text* summaries in msgLastSentCache (no raw 0x01 bytes).
	actID := s.recordSentMessage("grp-ttl", true, ts+1, "\x01ACTION waves\x01", "")
	actSent, ok := lastSent.Peek(actID)
	assert.True(t, ok)
	assert.Equal(t, "*waves*", actSent.text)
}

func TestSignalPreLoginAuthExpiredPreservesCauseAndHandleDisconnectedGuard(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(""), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	causeErr := errors.New("device unlinked from primary phone")
	wrappedErr := fmt.Errorf("%w: %w", signalclient.ErrAuthExpired, causeErr)

	// Pre-login auth expiry must return the wrapped cause rather than bare ErrAuthExpired.
	_, _, loginErr := newWithLogin(
		t.Context(),
		cfg,
		bridge.Credentials{},
		make(chan *bridge.Event, 4),
		nil,
		nil,
		func(sc *signalclient.Client, _ context.Context) error {
			sc.OnDisconnect(wrappedErr)

			return nil
		},
	)
	if !errors.Is(loginErr, signalclient.ErrAuthExpired) || !errors.Is(loginErr, causeErr) {
		t.Fatalf("expected wrapped ErrAuthExpired + cause, got %v", loginErr)
	}

	// Live handleDisconnected must still handle ErrAuthExpired even if isClientConnected reports true.
	var notifiedErr error

	s := &Signal{
		cfg: cfg,
		ctx: t.Context(),
		onWsDisconnect: func(e error) {
			notifiedErr = e
		},
		clientConnectedFn: func() bool { return true },
	}
	s.initialLoginDone.Store(true)
	s.connected.Store(true)

	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventDisconnected,
		Err:  wrappedErr,
	})

	assert.True(t, s.authExpired.Load())
	assert.False(t, s.connected.Load())

	if !errors.Is(notifiedErr, signalclient.ErrAuthExpired) || !errors.Is(notifiedErr, causeErr) || !errors.Is(notifiedErr, bridge.ErrAuthExpired) {
		t.Fatalf("expected wrapped auth-expired notification with cause, got %v", notifiedErr)
	}
}

func TestSignalUpdateChannelsReturnsErrorWhenDisconnectedOrCanceled(t *testing.T) {
	nilBridge := &Signal{}

	err := nilBridge.UpdateChannels(t.Context())
	if err == nil {
		t.Fatal("expected error when UpdateChannels called without client")
	}

	sc := signalclient.New(signalclient.Credentials{})
	s := &Signal{
		sc:            sc,
		chanByID:      make(map[string]string),
		idByChan:      make(map[string]string),
		nickByACI:     make(map[string]string),
		aciByNick:     make(map[string]string),
		realByACI:     make(map[string]string),
		fallbackNicks: make(map[string]string),
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	err = s.UpdateChannels(canceledCtx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	err = s.UpdateChannels(t.Context())
	if err != nil {
		t.Fatalf("expected nil error on valid UpdateChannels, got %v", err)
	}

	s.authExpired.Store(true)

	err = s.UpdateChannels(t.Context())
	if err == nil {
		t.Fatal("expected error when UpdateChannels called after authExpired")
	}

	s.authExpired.Store(false)
	s.loggedOut.Store(true)

	err = s.UpdateChannels(t.Context())
	if err == nil {
		t.Fatal("expected error when UpdateChannels called after loggedOut")
	}
}

func TestSignalDMTargetGuardsGetPostParentIDAndEditExpiryTightening(t *testing.T) {
	ownACI := "11111111-2222-3333-4444-555555555555"
	aliceACI := "22222222-3333-4444-5555-666666666666"
	sc := signalclient.New(signalclient.Credentials{})
	sc.User = &signalclient.User{ACI: ownACI, ProfileName: "Me", Me: true}
	sc.CacheUser(sc.User)
	sc.CacheUser(&signalclient.User{ACI: aliceACI, ProfileName: "Alice"})
	sc.CacheGroup(&signalclient.Group{ID: "grp-1", Title: "Ops", Members: []string{ownACI, aliceACI}})

	metaCache, _ := lru.New[string, msgMeta](64)
	lastSent, _ := lru.New[string, lastSentEntry](64)

	s := &Signal{
		sc:               sc,
		ctx:              t.Context(),
		msgMetaCache:     metaCache,
		msgLastSentCache: lastSent,
		history:          newHistoryStore(20),
		chanByID:         make(map[string]string),
		idByChan:         make(map[string]string),
		nickByACI:        make(map[string]string),
		aciByNick:        make(map[string]string),
		realByACI:        make(map[string]string),
		fallbackNicks:    make(map[string]string),
	}
	s.rebuildNames()

	// GetDMUserIDs / GetDMOtherUserID reject empty, #channel, &service, group IDs, and group names.
	for _, nonDM := range []string{"", "#ops", "&signal", "grp-1", "ops"} {
		_, _, ok := s.GetDMUserIDs(nonDM)
		assert.False(t, ok, "GetDMUserIDs should reject %q", nonDM)

		_, ok = s.GetDMOtherUserID(nonDM, ownACI)
		assert.False(t, ok, "GetDMOtherUserID should reject %q", nonDM)
	}

	u1, u2, ok := s.GetDMUserIDs(aliceACI)
	assert.True(t, ok)
	assert.Equal(t, ownACI, u1)
	assert.Equal(t, aliceACI, u2)

	other, ok := s.GetDMOtherUserID(aliceACI, ownACI)
	assert.True(t, ok)
	assert.Equal(t, aliceACI, other)

	selfDM, ok := s.GetDMOtherUserID(ownACI, ownACI)
	assert.True(t, ok)
	assert.Equal(t, ownACI, selfDM)

	// GetPost populates ParentID from signalclient cached Quote and from history fallback.
	parentTS := uint64(time.Now().Add(-10 * time.Second).UnixMilli()) //nolint:gosec // Positive Unix ms timestamp.
	replyTS := uint64(time.Now().Add(-5 * time.Second).UnixMilli())   //nolint:gosec // Positive Unix ms timestamp.
	parentID := encodeSignalID("grp-1", aliceACI, parentTS)
	replyID := encodeSignalID("grp-1", ownACI, replyTS)

	sc.CacheMessage(&signalclient.ChatMessage{
		Timestamp: replyTS,
		ConvID:    "grp-1",
		IsGroup:   true,
		SenderACI: ownACI,
		Text:      "reply body",
		Quote:     &signalclient.Quote{Timestamp: parentTS, AuthorACI: aliceACI, Text: "parent"},
	})

	qp, err := s.GetPost(t.Context(), "grp-1", replyID)
	if err != nil {
		t.Fatalf("GetPost(cached) failed: %v", err)
	}

	assert.Equal(t, "reply body", qp.Text)
	assert.Equal(t, parentID, qp.ParentID)

	// History fallback populates ParentID when message is not in signalclient msgCache.
	histTS := uint64(time.Now().Add(-3 * time.Second).UnixMilli()) //nolint:gosec // Positive Unix ms timestamp.
	histID := s.recordSentMessage("grp-1", true, histTS, "history reply", parentID)

	qpHist, err := s.GetPost(t.Context(), "grp-1", histID)
	if err != nil {
		t.Fatalf("GetPost(history) failed: %v", err)
	}

	assert.Equal(t, "history reply", qpHist.Text)
	assert.Equal(t, parentID, qpHist.ParentID)

	// Edit event tightens msgLastSentCache expiresAt without extending an earlier TTL.
	initialExp := time.Now().Add(10 * time.Minute)
	tighterExp := time.Now().Add(2 * time.Minute)
	laterExp := time.Now().Add(20 * time.Minute)

	lastSent.Add(histID, lastSentEntry{text: "old", expiresAt: initialExp})
	s.updatePostCachesForEvent(&signalclient.ChatMessage{
		ConvID:    "grp-1",
		IsGroup:   true,
		SenderACI: ownACI,
	}, eventPostEdited, histID, histTS, "\x01ACTION edited\x01", tighterExp)

	gotSent, ok := lastSent.Peek(histID)
	assert.True(t, ok)
	assert.Equal(t, "*edited*", gotSent.text)
	assert.Equal(t, tighterExp, gotSent.expiresAt)

	// A later edit expiry does not extend the tighter TTL.
	s.updatePostCachesForEvent(&signalclient.ChatMessage{
		ConvID:    "grp-1",
		IsGroup:   true,
		SenderACI: ownACI,
	}, eventPostEdited, histID, histTS, "edited again", laterExp)

	gotSent, ok = lastSent.Peek(histID)
	assert.True(t, ok)
	assert.Equal(t, "edited again", gotSent.text)
	assert.Equal(t, tighterExp, gotSent.expiresAt)
}

func TestSignalGetUserCount(t *testing.T) {
	assert.Equal(t, 0, (&Signal{}).GetUserCount())

	sc := signalclient.New(signalclient.Credentials{})
	sc.CacheUser(&signalclient.User{ACI: "11111111-2222-3333-4444-555555555555", ContactName: "Alice"})
	sc.CacheUser(&signalclient.User{ACI: "22222222-2222-3333-4444-555555555555", ContactName: "Bob"})

	s := &Signal{sc: sc}
	assert.Equal(t, 2, s.GetUserCount())
}

func TestSignalGroupSlugCollidingWithUsernameNotClassifiedAsDM(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "signal.toml")

	err := os.WriteFile(cfgPath, []byte("[signal]\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-signal-dm-collision", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	const bobACI = "11111111-2222-3333-4444-555555555555"

	sc := signalclient.New(signalclient.Credentials{})
	sc.User = &signalclient.User{ACI: "aci-me", ProfileName: "Me", Me: true}
	sc.CacheUser(sc.User)
	sc.CacheUser(&signalclient.User{ACI: "aci-alice", Username: "alice", ProfileName: "Alice"})
	sc.CacheUser(&signalclient.User{ACI: bobACI, Username: "bob", ProfileName: "Bob"})
	sc.CacheGroup(&signalclient.Group{
		ID:      "grp-alice",
		Title:   "Alice",
		Members: []string{"aci-me", "aci-alice"},
	})
	sc.CacheGroup(&signalclient.Group{
		ID:      "grp-evil-aci",
		Title:   bobACI,
		Members: []string{"aci-me", bobACI},
	})

	s := &Signal{
		sc:            sc,
		cfg:           cfg,
		chanByID:      make(map[string]string),
		idByChan:      make(map[string]string),
		nickByACI:     make(map[string]string),
		aciByNick:     make(map[string]string),
		realByACI:     make(map[string]string),
		fallbackNicks: make(map[string]string),
	}
	s.rebuildNames()

	// Unprefixed group slug colliding with a contact username must resolve as the group, not a DM.
	assert.False(t, s.IsDMChannelName("alice"))
	assert.Equal(t, "grp-alice", s.GetChannelID(t.Context(), "alice", ""))
	assert.Equal(t, "grp-alice", s.GetChannelID(t.Context(), "#alice", ""))

	// Direct ACI lookups still resolve as DMs even when a group is titled with that exact UUID ACI.
	assert.True(t, s.IsDMChannelName("aci-alice"))
	assert.Equal(t, "aci-alice", s.GetChannelID(t.Context(), "aci-alice", ""))
	assert.True(t, s.IsDMChannelName(bobACI))
	assert.Equal(t, bobACI, s.GetChannelID(t.Context(), bobACI, ""))
	assert.Equal(t, "grp-evil-aci", s.GetChannelID(t.Context(), "#"+bobACI, ""))

	_, peer, ok := s.GetDMUserIDs(bobACI)
	assert.True(t, ok)
	assert.Equal(t, bobACI, peer)
}

func TestSignalDeleteSummaryAndHistoryTombstone(t *testing.T) {
	initLogger(&config.RuntimeConfig{})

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
			tomlCfg := fmt.Sprintf("[signal]\nUnicode = %t\nShortenRepliesTo = 20\nDisableDefaultMentions = true\n", tc.unicode)

			err := os.WriteFile(cfgPath, []byte(tomlCfg), 0o600)
			if err != nil {
				t.Fatal(err)
			}

			cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-sig-del", pflag.ContinueOnError))
			if err != nil {
				t.Fatal(err)
			}

			sc := signalclient.New(signalclient.Credentials{})
			sc.User = &signalclient.User{ACI: "aci-me", ProfileName: "Me", Me: true}
			sc.CacheUser(sc.User)
			sc.CacheUser(&signalclient.User{ACI: "aci-alice", Username: "alice", ProfileName: "Alice"})
			sc.CacheGroup(&signalclient.Group{ID: "grp-del", Title: "Ops", Members: []string{"aci-me", "aci-alice"}})

			evCh := make(chan *bridge.Event, 16)
			metaCache, _ := lru.New[string, msgMeta](64)
			lastSent, _ := lru.New[string, lastSentEntry](64)

			s := &Signal{
				sc:               sc,
				cfg:              cfg,
				ctx:              t.Context(),
				eventChan:        evCh,
				history:          newHistoryStore(50),
				msgMetaCache:     metaCache,
				msgLastSentCache: lastSent,
				chanByID:         make(map[string]string),
				idByChan:         make(map[string]string),
				nickByACI:        make(map[string]string),
				aciByNick:        make(map[string]string),
				realByACI:        make(map[string]string),
				fallbackNicks:    make(map[string]string),
			}
			s.rebuildNames()

			origTS := uint64(time.Now().Add(-10 * time.Second).UnixMilli()) //nolint:gosec // Positive Unix millisecond timestamp.

			// 1. Inbound post -> edit -> delete recovers latest edited text without double suffix,
			// while historyStore keeps only the clean tombstone and clears searchable text.
			s.emitChatPost(&signalclient.ChatMessage{
				Timestamp: origTS,
				ConvID:    "grp-del",
				IsGroup:   true,
				SenderACI: "aci-alice",
				Text:      "draft secret",
			}, "posted", false)
			s.emitChatPost(&signalclient.ChatMessage{
				Timestamp:       origTS + 100,
				TargetTimestamp: origTS,
				ConvID:          "grp-del",
				IsGroup:         true,
				SenderACI:       "aci-alice",
				Text:            "final @all secret",
			}, eventPostEdited, false)

			_ = drainSignalEvents(evCh)

			s.handlePostDeleted(&signalclient.Message{
				Type: signalclient.EventPostDeleted,
				Post: &signalclient.ChatMessage{
					Timestamp:       origTS + 200,
					TargetTimestamp: origTS,
					ConvID:          "grp-del",
					IsGroup:         true,
					SenderACI:       "aci-alice",
				},
			})

			evs := drainSignalEvents(evCh)
			if assert.Len(t, evs, 1) {
				cm, ok := evs[0].Data.(*bridge.ChannelMessageEvent)
				assert.True(t, ok)
				assert.Equal(t, eventPostDeleted, cm.Event)
				assert.Equal(t, "final "+utils.SanitizeDefaultMentions("@all", tc.unicode)+" secret"+tc.suffix, cm.Text)
			}

			hist := s.GetPosts(t.Context(), "grp-del", 10)
			if assert.Len(t, hist, 1) {
				cm, ok := hist[0].Data.(*bridge.ChannelMessageEvent)
				assert.True(t, ok)
				assert.Equal(t, tc.tombstone, cm.Text)
			}

			assert.Empty(t, s.SearchPosts(t.Context(), "secret"))
			assert.Empty(t, s.SearchPosts(t.Context(), "deleted"))

			// 2. Duplicate delete on already-deleted message emits clean tombstone (no double suffix).
			s.handlePostDeleted(&signalclient.Message{
				Type: signalclient.EventPostDeleted,
				Post: &signalclient.ChatMessage{
					Timestamp:       origTS + 300,
					TargetTimestamp: origTS,
					ConvID:          "grp-del",
					IsGroup:         true,
					SenderACI:       "aci-alice",
				},
			})

			evs = drainSignalEvents(evCh)
			if assert.Len(t, evs, 1) {
				cm, ok := evs[0].Data.(*bridge.ChannelMessageEvent)
				assert.True(t, ok)
				assert.Equal(t, tc.tombstone, cm.Text)
			}

			// 3. Uncached and expired disappearing messages emit clean tombstone without leaking expired text.
			expTS := origTS + 400
			expID := encodeSignalID("grp-del", "aci-alice", expTS)
			s.history.convs["grp-del"].entries = append(s.history.convs["grp-del"].entries, historyEntry{
				event:     &bridge.Event{Type: eventChannelMessage, Data: &bridge.ChannelMessageEvent{Text: "expired secret"}},
				msgID:     expID,
				text:      "expired secret",
				authorACI: "aci-alice",
				timestamp: expTS,
				createAt:  int64(expTS), //nolint:gosec // Positive Unix millisecond timestamp.
				expiresAt: time.Now().Add(-time.Second),
			})

			for _, targetTS := range []uint64{origTS + 999, expTS} {
				s.handlePostDeleted(&signalclient.Message{
					Type: signalclient.EventPostDeleted,
					Post: &signalclient.ChatMessage{
						Timestamp:       origTS + 500,
						TargetTimestamp: targetTS,
						ConvID:          "grp-del",
						IsGroup:         true,
						SenderACI:       "aci-alice",
					},
				})

				evs = drainSignalEvents(evCh)
				if assert.Len(t, evs, 1) {
					cm, ok := evs[0].Data.(*bridge.ChannelMessageEvent)
					assert.True(t, ok)
					assert.Equal(t, tc.tombstone, cm.Text)
				}
			}

			// 4. Local delete of outbound /me CTCP ACTION unwraps cleanly for live summary and tombstones history.
			meTS := origTS + 600
			sentID := s.recordSentMessage("grp-del", true, meTS, "\x01ACTION waves hello\x01", "")
			s.updateLocalHistory(msgMeta{
				convID:    "grp-del",
				timestamp: meTS,
				authorACI: "aci-me",
				isGroup:   true,
			}, "", eventPostDeleted)

			evs = drainSignalEvents(evCh)
			if assert.Len(t, evs, 1) {
				cm, ok := evs[0].Data.(*bridge.ChannelMessageEvent)
				assert.True(t, ok)
				assert.Equal(t, "waves hello"+tc.suffix, cm.Text)
			}

			entry, found := s.history.get("grp-del", sentID)
			assert.True(t, found)
			assert.True(t, entry.deleted)
			assert.Empty(t, entry.text)

			entryCM, ok := entry.event.Data.(*bridge.ChannelMessageEvent)
			assert.True(t, ok)
			assert.Equal(t, tc.tombstone, entryCM.Text)

			// 5. Long message delete summary honors ShortenRepliesTo while historyStore keeps tombstone.
			longTS := origTS + 700
			s.emitChatPost(&signalclient.ChatMessage{
				Timestamp: longTS,
				ConvID:    "grp-del",
				IsGroup:   true,
				SenderACI: "aci-alice",
				Text:      "this message is definitely longer than twenty characters",
			}, "posted", false)

			_ = drainSignalEvents(evCh)

			s.handlePostDeleted(&signalclient.Message{
				Type: signalclient.EventPostDeleted,
				Post: &signalclient.ChatMessage{
					Timestamp:       longTS + 100,
					TargetTimestamp: longTS,
					ConvID:          "grp-del",
					IsGroup:         true,
					SenderACI:       "aci-alice",
				},
			})

			evs = drainSignalEvents(evCh)
			if assert.Len(t, evs, 1) {
				cm, ok := evs[0].Data.(*bridge.ChannelMessageEvent)
				assert.True(t, ok)
				assert.True(t, strings.HasSuffix(cm.Text, tc.suffix))
				assert.NotContains(t, cm.Text, "characters")
			}
		})
	}
}

func TestSignalDeleteTombstoneGuardsAndSuppressedOwn(t *testing.T) {
	initLogger(&config.RuntimeConfig{})

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[signal]\nUnicode = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-sig-del-guards", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	sc := signalclient.New(signalclient.Credentials{})
	sc.User = &signalclient.User{ACI: "aci-me", ProfileName: "Me", Me: true}
	sc.CacheUser(sc.User)
	sc.CacheUser(&signalclient.User{ACI: "aci-alice", Username: "alice", ProfileName: "Alice"})
	sc.CacheGroup(&signalclient.Group{ID: "grp-del-guards", Title: "Ops", Members: []string{"aci-me", "aci-alice"}})

	evCh := make(chan *bridge.Event, 16)
	metaCache, _ := lru.New[string, msgMeta](64)
	lastSent, _ := lru.New[string, lastSentEntry](64)

	s := &Signal{
		sc:               sc,
		cfg:              cfg,
		ctx:              t.Context(),
		eventChan:        evCh,
		history:          newHistoryStore(50),
		msgMetaCache:     metaCache,
		msgLastSentCache: lastSent,
		chanByID:         make(map[string]string),
		idByChan:         make(map[string]string),
		nickByACI:        make(map[string]string),
		aciByNick:        make(map[string]string),
		realByACI:        make(map[string]string),
		fallbackNicks:    make(map[string]string),
	}
	s.rebuildNames()

	const (
		convID    = "grp-del-guards"
		tombstone = "\x1d(🗑️deleted)\x1d"
		suffix    = " \x1d(🗑️deleted)\x1d"
	)

	origTS := uint64(time.Now().Add(-10 * time.Second).UnixMilli()) //nolint:gosec // Positive Unix millisecond timestamp.

	// 1. Out-of-order edit after delete must not overwrite the deleted tombstone in historyStore.
	delTargetID := encodeSignalID(convID, "aci-alice", origTS)
	s.emitChatPost(&signalclient.ChatMessage{
		Timestamp: origTS,
		ConvID:    convID,
		IsGroup:   true,
		SenderACI: "aci-alice",
		Text:      "initial secret",
	}, "posted", false)
	s.handlePostDeleted(&signalclient.Message{
		Type: signalclient.EventPostDeleted,
		Post: &signalclient.ChatMessage{
			Timestamp:       origTS + 100,
			TargetTimestamp: origTS,
			ConvID:          convID,
			IsGroup:         true,
			SenderACI:       "aci-alice",
		},
	})
	s.emitChatPost(&signalclient.ChatMessage{
		Timestamp:       origTS + 200,
		TargetTimestamp: origTS,
		ConvID:          convID,
		IsGroup:         true,
		SenderACI:       "aci-alice",
		Text:            "resurrected secret",
	}, eventPostEdited, false)

	_ = drainSignalEvents(evCh)

	lateEntry, found := s.history.get(convID, delTargetID)
	assert.True(t, found)
	assert.True(t, lateEntry.deleted)
	assert.Empty(t, lateEntry.text)

	lateCM, ok := lateEntry.event.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, tombstone, lateCM.Text)
	assert.Empty(t, s.SearchPosts(t.Context(), "resurrected"))

	// 2. Attachment-only message delete shows attachment metadata live while tombstoning history.
	attTS := origTS + 300
	attID := encodeSignalID(convID, "aci-alice", attTS)
	s.emitChatPost(&signalclient.ChatMessage{
		Timestamp: attTS,
		ConvID:    convID,
		IsGroup:   true,
		SenderACI: "aci-alice",
		Attachments: []signalclient.Attachment{{
			Filename:    "spec.pdf",
			ContentType: "application/pdf",
			Size:        2048,
		}},
	}, "posted", false)

	_ = drainSignalEvents(evCh)

	s.handlePostDeleted(&signalclient.Message{
		Type: signalclient.EventPostDeleted,
		Post: &signalclient.ChatMessage{
			Timestamp:       attTS + 100,
			TargetTimestamp: attTS,
			ConvID:          convID,
			IsGroup:         true,
			SenderACI:       "aci-alice",
		},
	})

	evs := drainSignalEvents(evCh)
	if assert.Len(t, evs, 1) {
		cm, ok := evs[0].Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Contains(t, cm.Text, "spec.pdf")
		assert.True(t, strings.HasSuffix(cm.Text, suffix))
	}

	attEntry, found := s.history.get(convID, attID)
	assert.True(t, found)
	assert.True(t, attEntry.deleted)
	assert.Empty(t, attEntry.text)

	attCM, ok := attEntry.event.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, tombstone, attCM.Text)
	assert.Empty(t, attCM.Files)
	assert.Empty(t, s.SearchPosts(t.Context(), "spec.pdf"))

	// 3. DisableShowOwnModified suppresses live own remote/local deletes while tombstoning historyStore.
	supPath := filepath.Join(t.TempDir(), "sup.toml")

	err = os.WriteFile(supPath, []byte("[signal]\nUnicode = true\nDisableShowOwnModified = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	supCfg, err := config.Load(supPath, pflag.NewFlagSet("test-sig-sup", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	s.cfg = supCfg

	ownRemTS := origTS + 500
	ownRemID := s.recordSentMessage(convID, true, ownRemTS, "own remote secret", "")
	s.handlePostDeleted(&signalclient.Message{
		Type: signalclient.EventPostDeleted,
		Post: &signalclient.ChatMessage{
			Timestamp:       ownRemTS + 100,
			TargetTimestamp: ownRemTS,
			ConvID:          convID,
			IsGroup:         true,
			SenderACI:       "aci-me",
		},
	})

	ownLocTS := origTS + 700
	ownLocID := s.recordSentMessage(convID, true, ownLocTS, "own local secret", "")
	s.updateLocalHistory(msgMeta{
		convID:    convID,
		timestamp: ownLocTS,
		authorACI: "aci-me",
		isGroup:   true,
	}, "", eventPostDeleted)

	assert.Empty(t, drainSignalEvents(evCh))

	for _, id := range []string{ownRemID, ownLocID} {
		e, ok := s.history.get(convID, id)
		assert.True(t, ok)
		assert.True(t, e.deleted)
		assert.Empty(t, e.text)

		cm, ok := e.event.Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Equal(t, tombstone, cm.Text)
	}

	assert.Empty(t, s.SearchPosts(t.Context(), "own remote"))
	assert.Empty(t, s.SearchPosts(t.Context(), "own local"))
}

func TestSignalRedactMessageLogs(t *testing.T) {
	const sampleErr = "signal cipher error: confidential-group-plaintext"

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

	cfgOn, err := config.Load(cfgPath, pflag.NewFlagSet("test-sig-redact-on", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfgOn.Close)

	s := &Signal{cfg: cfgOn}
	s.handleDisconnected(errors.New(sampleErr))
	s.dispatchClientMessage(&signalclient.Message{
		Type:   signalclient.EventDecryptionError,
		UserID: "aci-alice",
		Err:    errors.New(sampleErr),
	})

	out := logBuf.String()
	assert.NotContains(t, out, sampleErr)
	assert.Contains(t, out, "Signal disconnected: [redacted,")
	assert.Contains(t, out, "Signal decryption error from aci-alice: [redacted,")

	logBuf.Reset()
	cfgOn.Close()

	err = os.WriteFile(cfgPath, []byte("RedactMessageLogs = \"off\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfgOff, err := config.Load(cfgPath, pflag.NewFlagSet("test-sig-redact-off", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfgOff.Close)

	s.cfg = cfgOff
	s.handleDisconnected(errors.New(sampleErr))
	assert.Contains(t, logBuf.String(), sampleErr)
}

func TestSignalRoutineReconnectWrapping(t *testing.T) {
	s := &Signal{}
	s.initialLoginDone.Store(true)
	s.connected.Store(true)

	var routineGot, normalGot error

	s.handleWsDisconnect(fmt.Errorf("%w: status = StatusGoingAway", signalclient.ErrRoutineReconnect), func(err error) {
		routineGot = err
	})

	if !errors.Is(routineGot, bridge.ErrRoutineReconnect) || !errors.Is(routineGot, signalclient.ErrRoutineReconnect) {
		t.Fatalf("expected bridge.ErrRoutineReconnect wrapping signalclient.ErrRoutineReconnect, got %v", routineGot)
	}

	assert.False(t, s.Connected())
	assert.True(t, s.reconnectSyncNeeded.Load())
	assert.True(t, s.reconnectRefreshGroups.Load())

	s.connected.Store(true)
	s.reconnectSyncNeeded.Store(false)
	s.reconnectRefreshGroups.Store(false)

	s.handleWsDisconnect(errors.New("eof"), func(err error) {
		normalGot = err
	})

	if errors.Is(normalGot, bridge.ErrRoutineReconnect) {
		t.Fatalf("expected non-routine error, got %v", normalGot)
	}

	// Pre-login routine disconnect suppresses callback while setting reconnect flags.
	var preLoginCalled bool

	sPre := &Signal{}
	sPre.connected.Store(true)
	sPre.handleWsDisconnect(fmt.Errorf("%w: idle timeout", signalclient.ErrRoutineReconnect), func(error) {
		preLoginCalled = true
	})

	assert.False(t, preLoginCalled)
	assert.True(t, sPre.reconnectSyncNeeded.Load())
	assert.True(t, sPre.reconnectRefreshGroups.Load())

	// Auth expiry takes precedence over ErrRoutineReconnect.
	var authGot error

	sAuth := &Signal{
		onWsDisconnect: func(err error) {
			authGot = err
		},
	}
	sAuth.initialLoginDone.Store(true)
	sAuth.connected.Store(true)

	sAuth.handleWsDisconnect(errors.Join(signalclient.ErrAuthExpired, signalclient.ErrRoutineReconnect), sAuth.onWsDisconnect)

	if !errors.Is(authGot, bridge.ErrAuthExpired) || errors.Is(authGot, bridge.ErrRoutineReconnect) {
		t.Fatalf("expected bridge.ErrAuthExpired without ErrRoutineReconnect, got %v", authGot)
	}
}
