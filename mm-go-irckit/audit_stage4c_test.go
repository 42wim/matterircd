package irckit

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/stretchr/testify/assert"
)

type stage4cHidesHistoryBridge struct {
	*replayTestBridge

	hidden map[string]bool
}

func (b *stage4cHidesHistoryBridge) ReplayHidesHistory(channelID string) bool {
	return b.hidden[channelID]
}

type stage4cTypingBridge struct {
	*replayTestBridge

	getChannelNameCalls atomic.Int32
}

func (b *stage4cTypingBridge) GetChannelName(ctx context.Context, channelID string) string {
	b.getChannelNameCalls.Add(1)

	return b.replayTestBridge.GetChannelName(ctx, channelID)
}

type stage4cBlockingStatusBridge struct {
	*replayTestBridge

	entered chan struct{}
	release chan struct{}
	status  string
}

func (b *stage4cBlockingStatusBridge) StatusUser(_ context.Context, _ string) (string, error) {
	close(b.entered)
	<-b.release

	return b.status, nil
}

type stage4cLastViewedBridge struct {
	*replayTestBridge

	inRPC     chan struct{}
	allowExit chan struct{}
	mu        sync.Mutex
	calls     []string
}

func (b *stage4cLastViewedBridge) UpdateLastViewed(_ context.Context, channelID string) {
	b.mu.Lock()
	b.calls = append(b.calls, channelID)
	n := len(b.calls)
	b.mu.Unlock()

	if n == 1 && b.inRPC != nil {
		close(b.inRPC)
		<-b.allowExit
	}
}

func (b *stage4cLastViewedBridge) callCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()

	return len(b.calls)
}

func mustJoinStage4c(t *testing.T, ch Channel, u *User) {
	t.Helper()

	err := ch.Join(u)
	if err != nil {
		t.Fatalf("join %s: %v", ch.String(), err)
	}
}

func mustNoErrStage4c(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// #8: Overlapping sync replays skip already-delivered posts/files; non-sync JoinReplayDuration
// populates delivered state for live dedup while manual REPLAY remains repeatable.
func TestStage4cReplaySyncDedupAndJoinReplayDedup(t *testing.T) {
	t.Parallel()

	file1 := &bridge.File{Name: "doc.pdf", URL: "https://example.test/doc.pdf"}
	file3 := &bridge.File{Name: "join.png", URL: "https://example.test/join.png"}
	sender := &bridge.UserInfo{Nick: "alice", User: "u-alice", Ident: "aliceid", Host: "mm.test"}

	var syncRound atomic.Int32

	br := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{
			{ID: "ch-1", Name: "general"},
			{ID: "ch-2", Name: "random"},
		},
		getReplayEvents: func(_ context.Context, channelID string, _ int64) []*bridge.Event {
			if channelID == "ch-1" {
				if syncRound.Add(1) == 1 {
					return []*bridge.Event{
						{Data: &bridge.ChannelMessageEvent{
							ChannelID: "ch-1",
							MessageID: "msg-1",
							Event:     "replay",
							CreateAt:  1000,
							Sender:    sender,
							Text:      "hello sync",
							Files:     []*bridge.File{file1},
						}},
					}
				}

				return []*bridge.Event{
					{Data: &bridge.ChannelMessageEvent{
						ChannelID: "ch-1",
						MessageID: "msg-1",
						Event:     "replay",
						CreateAt:  1000,
						Sender:    sender,
						Text:      "hello sync",
						Files:     []*bridge.File{file1},
					}},
					{Data: &bridge.ChannelMessageEvent{
						ChannelID: "ch-1",
						MessageID: "msg-2",
						Event:     "replay",
						CreateAt:  2000,
						Sender:    sender,
						Text:      "second sync",
					}},
				}
			}

			return []*bridge.Event{
				{Data: &bridge.ChannelMessageEvent{
					ChannelID: "ch-2",
					MessageID: "msg-3",
					Event:     "replay",
					CreateAt:  3000,
					Sender:    sender,
					Text:      "join replay msg",
					Files:     []*bridge.File{file3},
				}},
				{Data: &bridge.ChannelMessageEvent{
					ChannelID: "ch-2",
					MessageID: "msg-file-only",
					Event:     "replay",
					CreateAt:  3500,
					Sender:    sender,
					Text:      "",
					Files:     []*bridge.File{file1},
				}},
			}
		},
	}

	u, rc := newRecordingTestUserBridge(t, "", br)

	ch1 := u.Srv.ChannelWithName("ch-1", "#general")
	mustJoinStage4c(t, ch1, u)

	ch2 := u.Srv.ChannelWithName("ch-2", "#random")
	mustJoinStage4c(t, ch2, u)

	rc.take()

	// Sync #1 delivers msg-1 + file1.
	_, ok := u.replaySyncHistory(&bridge.ChannelInfo{ID: "ch-1", Name: "general"}, 500, "500", false)
	assert.True(t, ok)

	out1 := rc.take()
	assert.Contains(t, out1, "hello sync")
	assert.Contains(t, out1, "doc.pdf")

	// Overlapping Sync #2 skips msg-1 + file1 and delivers only msg-2.
	_, ok = u.replaySyncHistory(&bridge.ChannelInfo{ID: "ch-1", Name: "general"}, 500, "500", false)
	assert.True(t, ok)

	out2 := rc.take()
	assert.NotContains(t, out2, "hello sync")
	assert.NotContains(t, out2, "doc.pdf")
	assert.Contains(t, out2, "second sync")

	// Non-sync replay (JoinReplayDuration / manual REPLAY) records delivered IDs and files
	// so overlapping live events are deduplicated, while a second manual REPLAY still works.
	ok = u.replayHistoryFor(u.sessionContext(), br, &bridge.ChannelInfo{ID: "ch-2", Name: "random"}, 2500, "2500")
	assert.True(t, ok)

	out3 := rc.take()
	assert.Contains(t, out3, "join replay msg")
	assert.Contains(t, out3, "join.png")
	assert.True(t, u.hasDeliveredID("ch-2", "msg-3"))
	assert.True(t, u.hasDeliveredFile("ch-2", "msg-3", file3))
	assert.True(t, u.hasDeliveredID("ch-2", "msg-file-only"), "file-only replay post must record seen/delivered short ID")

	// Repeat manual REPLAY still replays on demand.
	ok = u.replayHistoryFor(u.sessionContext(), br, &bridge.ChannelInfo{ID: "ch-2", Name: "random"}, 2500, "2500")
	assert.True(t, ok)
	assert.Contains(t, rc.take(), "join replay msg")
}

// #9: ReplayHidesHistory rooms must not clear replayFailed or advance BoltDB on empty replay.
func TestStage4cReplayHidesHistoryPreservesReplayFailedOnEmptyReplay(t *testing.T) {
	t.Parallel()

	base := &replayTestBridge{
		protocol: serviceMatrix,
		channels: []*bridge.ChannelInfo{
			{ID: "ch-e2ee", Name: "secret"},
		},
		getReplayEvents: func(_ context.Context, _ string, _ int64) []*bridge.Event {
			return []*bridge.Event{}
		},
	}

	br := &stage4cHidesHistoryBridge{
		replayTestBridge: base,
		hidden:           map[string]bool{"ch-e2ee": true},
	}

	u, db := newTestUserBridge(t, "", base)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br)
	u.eventLoopMutex.Unlock()

	ch := u.Srv.ChannelWithName("ch-e2ee", "#secret")
	mustJoinStage4c(t, ch, u)

	u.saveLastViewedAt("ch-e2ee", 1000)
	u.flushLastViewedAt()

	// Latch replayFailed as if a prior sync failed or holdback overflowed at ts=1000.
	u.pendingReplayMu.Lock()
	gate := u.ensureReplayGateLocked("ch-e2ee")
	u.latchReplayFailureLocked(gate, 1000)
	u.pendingReplayMu.Unlock()

	brch := &bridge.ChannelInfo{ID: "ch-e2ee", Name: "secret"}

	// Manual replay returning empty must NOT clear replayFailed.
	ok := u.replayHistoryFor(u.sessionContext(), br, brch, 1000, "1000")
	assert.True(t, ok)

	_, _, failed := u.replayFailureState("ch-e2ee")
	assert.True(t, failed, "manual replay on ReplayHidesHistory room must not clear replayFailed")

	// Sync replay returning empty must NOT clear replayFailed or advance BoltDB cursor past 1000.
	gen := u.markPendingReplay([]*bridge.ChannelInfo{brch})

	var stats syncStats

	u.syncAndReplayChannel(u.sessionContext(), br, brch, "secret", func() string { return "#secret" }, 1000, "1000", false, false, &stats, gen, logger)

	_, _, failed = u.replayFailureState("ch-e2ee")
	assert.True(t, failed, "sync replay on ReplayHidesHistory room must not clear replayFailed")

	savedTS, found := readSavedLastViewed(t, db, u, "ch-e2ee")
	assert.True(t, found)
	assert.Equal(t, int64(1000), savedTS)
}

// #10: replayHistoryEvents filters e.Files with MessageFilter and records filtered/replayed IDs.
func TestStage4cReplayFiltersFilesAndSuppressesHeldPairedFile(t *testing.T) {
	t.Parallel()

	sender := &bridge.UserInfo{Nick: "alice", User: "u-alice"}
	secretFile := &bridge.File{Name: "secret.pdf", URL: "https://example.test/secret.pdf"}
	publicFile := &bridge.File{Name: "public.png", URL: "https://example.test/public.png"}
	pairedFile := &bridge.File{Name: "paired.png", URL: "https://example.test/paired.png"}

	br := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{
			{ID: "ch-filt", Name: "filt"},
		},
		getReplayEvents: func(_ context.Context, _ string, _ int64) []*bridge.Event {
			return []*bridge.Event{
				{Data: &bridge.ChannelMessageEvent{
					ChannelID: "ch-filt",
					MessageID: "msg-f1",
					Event:     "replay",
					CreateAt:  1000,
					Sender:    sender,
					Text:      "",
					Files:     []*bridge.File{secretFile},
				}},
				{Data: &bridge.ChannelMessageEvent{
					ChannelID: "ch-filt",
					MessageID: "msg-f2",
					Event:     "replay",
					CreateAt:  2000,
					Sender:    sender,
					Text:      "ok caption",
					Files:     []*bridge.File{secretFile, publicFile},
				}},
				{Data: &bridge.ChannelMessageEvent{
					ChannelID: "ch-filt",
					MessageID: "msg-f3",
					Event:     "replay",
					CreateAt:  3000,
					Sender:    sender,
					Text:      "blocked-text",
					Files:     []*bridge.File{pairedFile},
				}},
			}
		},
	}

	tomlCfg := "[mattermost]\nMessageFilter = [\n  { Channel = \"*\", User = \"*\", Match = \"secret.pdf\" },\n  { Channel = \"*\", User = \"*\", Match = \"blocked-text\" },\n]\n"
	u, rc := newRecordingTestUserBridge(t, tomlCfg, br)

	ch := u.Srv.ChannelWithName("ch-filt", "#filt")
	mustJoinStage4c(t, ch, u)

	rc.take()

	brch := &bridge.ChannelInfo{ID: "ch-filt", Name: "filt"}
	_ = u.markPendingReplay([]*bridge.ChannelInfo{brch})

	_, ok := u.replaySyncHistory(brch, 500, "500", false)
	assert.True(t, ok)

	out := rc.take()
	assert.NotContains(t, out, "secret.pdf")
	assert.NotContains(t, out, "blocked-text")
	assert.NotContains(t, out, "paired.png")
	assert.Contains(t, out, "ok caption")
	assert.Contains(t, out, "public.png")

	assert.True(t, u.isFilteredMsgID("ch-filt", "msg-f1"))
	assert.True(t, u.isFilteredMsgID("ch-filt", "msg-f3"))

	// Paired live FileEvent for filtered text post must be suppressed as well.
	u.handleFileEvent(br, u.writeSessionGen.Load(), &bridge.FileEvent{
		ChannelID: "ch-filt",
		MessageID: "msg-f3",
		Sender:    sender,
		Files:     []*bridge.File{pairedFile},
	})
	assert.NotContains(t, rc.take(), "paired.png")
}

// #11: Unjoined live messages/files must not advance cursors; replayed ChannelTopicEvent
// must not advance BoltDB mid-replay while live ChannelTopicEvent still does.
func TestStage4cCursorGuardsUnjoinedAndReplayedTopic(t *testing.T) {
	origDelay := lastViewedMaxDelay
	lastViewedMaxDelay = time.Nanosecond

	defer func() {
		lastViewedMaxDelay = origDelay
	}()

	sender := &bridge.UserInfo{Nick: "alice", User: "u-alice"}
	br := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{
			{ID: "ch-parted", Name: "parted"},
			{ID: "ch-joined", Name: "joined"},
		},
		getReplayEvents: func(_ context.Context, _ string, _ int64) []*bridge.Event {
			return []*bridge.Event{
				{Data: &bridge.ChannelTopicEvent{
					ChannelID: "ch-joined",
					UserID:    "u-alice",
					Text:      "Replayed Topic",
				}},
			}
		},
	}

	u, db := newTestUserBridge(t, "[mattermost]\nJoinExclude = [\"#parted\"]\n", br)
	rc := &recordNetConn{}
	u.Conn = newConn(rc)
	u.startWriteLoop()

	defer func() {
		if done, ok := u.stopWriteLoop(); ok {
			<-done
		}
	}()

	_ = u.CreateUserFromInfo(&bridge.UserInfo{Nick: "alice", User: "u-alice", Ghost: true})
	_ = u.Srv.ChannelWithName("ch-parted", "#parted")

	// Unjoined channel: live message and file route to &messages and must not advance cursors.
	sessionGen := u.writeSessionGen.Load()
	u.handleChannelMessageEvent(br, sessionGen, &bridge.ChannelMessageEvent{
		ChannelID: "ch-parted",
		MessageID: "m-unjoined",
		CreateAt:  5000,
		Sender:    sender,
		Text:      "hello unjoined",
	})
	u.handleFileEvent(br, sessionGen, &bridge.FileEvent{
		ChannelID: "ch-parted",
		MessageID: "f-unjoined",
		CreateAt:  6000,
		Sender:    sender,
		Files:     []*bridge.File{{Name: "a.txt", URL: "https://example.test/a.txt"}},
	})

	mustNoErrStage4c(t, u.flushOutbound())
	u.stopSyncWorkers()

	_, foundParted := readSavedLastViewed(t, db, u, "ch-parted")
	assert.False(t, foundParted, "unjoined channel must not persist lastViewedAt")

	br.mu.Lock()
	assert.NotContains(t, br.viewedCalls, "ch-parted")
	br.mu.Unlock()

	// Joined channel: replayed ChannelTopicEvent updates topic without advancing BoltDB cursor.
	chJoined := u.Srv.ChannelWithName("ch-joined", "#joined")
	mustJoinStage4c(t, chJoined, u)

	ok := u.replayHistoryFor(u.sessionContext(), br, &bridge.ChannelInfo{ID: "ch-joined", Name: "joined"}, 1000, "1000")
	assert.True(t, ok)

	mustNoErrStage4c(t, u.flushOutbound())

	assert.Equal(t, "Replayed Topic", chJoined.GetTopic())

	_, foundReplayed := readSavedLastViewed(t, db, u, "ch-joined")
	assert.False(t, foundReplayed, "replayed ChannelTopicEvent must not advance BoltDB cursor mid-replay")

	// Live ChannelTopicEvent on joined channel advances BoltDB cursor after flush.
	assert.True(t, u.handleChannelTopicEvent(sessionGen, &bridge.ChannelTopicEvent{
		ChannelID: "ch-joined",
		UserID:    "u-alice",
		Text:      "Live Topic",
	}))

	mustNoErrStage4c(t, u.flushOutbound())

	assert.Equal(t, "Live Topic", chJoined.GetTopic())

	liveTS, foundLive := readSavedLastViewed(t, db, u, "ch-joined")
	assert.True(t, foundLive)
	assert.Positive(t, liveTS)
}

// #13: handleChannelUpdateEvent preserves ghosts & topic across rename, retires unjoined cached
// channels, and guards nil/empty events; handleChannelDeleteEvent does not allocate phantom channels.
func TestStage4cChannelRenamePreservesGhostsAndTopicAndGuardsDelete(t *testing.T) {
	t.Parallel()

	br := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{
			{ID: "ch-ren", Name: "new-room"},
			{ID: "ch-unjoined", Name: "unjoined-new"},
		},
	}

	u, rc := newRecordingTestUserBridge(t, "", br)

	oldCh := u.Srv.ChannelWithName("ch-ren", "#old-room")
	mustJoinStage4c(t, oldCh, u)

	alice := u.CreateUserFromInfo(&bridge.UserInfo{Nick: "alice", User: "u-alice", Ghost: true})
	bob := u.CreateUserFromInfo(&bridge.UserInfo{Nick: "bob", User: "u-bob", Ghost: true})

	mustJoinStage4c(t, oldCh, alice)
	mustJoinStage4c(t, oldCh, bob)

	oldCh.Topic(u.Srv, "Sprint 42")
	rc.take()

	u.handleChannelUpdateEvent(&bridge.ChannelUpdateEvent{
		ChannelID:   "ch-ren",
		Name:        "new-room",
		DisplayName: "New Room",
	})

	assert.Equal(t, 0, oldCh.Len())

	newCh, ok := u.Srv.HasChannel("ch-ren")
	if !ok {
		t.Fatal("expected renamed channel ch-ren to exist")
	}

	assert.Equal(t, "#new-room", newCh.String())
	assert.True(t, newCh.HasUser(u))
	assert.True(t, newCh.HasUser(alice))
	assert.True(t, newCh.HasUser(bob))
	assert.Equal(t, "Sprint 42", newCh.GetTopic())

	wire := rc.take()
	assert.Contains(t, wire, "PART #old-room")
	assert.Contains(t, wire, "JOIN #new-room")
	assert.Contains(t, wire, " 353 ")
	assert.Contains(t, wire, "alice")
	assert.Contains(t, wire, "bob")
	assert.Contains(t, wire, "TOPIC #new-room :Sprint 42")

	// Unjoined cached channel (including lowercase ID key with uppercase event ChannelID)
	// is retired without joining u.
	unjoined := u.Srv.ChannelWithName("ch-unjoined", "#unjoined-old")
	assert.False(t, unjoined.HasUser(u))

	u.handleChannelUpdateEvent(&bridge.ChannelUpdateEvent{
		ChannelID: "CH-UNJOINED",
		Name:      "unjoined-new",
	})

	_, stillCached := u.Srv.HasChannel("#unjoined-old")
	assert.False(t, stillCached)
	assert.False(t, u.hasJoinedChannel("ch-unjoined"))

	// Nil/empty guards and unknown delete does not create a phantom channel.
	u.handleChannelUpdateEvent(nil)
	u.handleChannelUpdateEvent(&bridge.ChannelUpdateEvent{ChannelID: "", Name: "x"})
	u.handleChannelDeleteEvent(br, nil)
	u.handleChannelDeleteEvent(br, &bridge.ChannelDeleteEvent{ChannelID: ""})
	u.handleChannelDeleteEvent(br, &bridge.ChannelDeleteEvent{ChannelID: "ch-never-joined"})

	_, phantom := u.Srv.HasChannel("ch-never-joined")
	assert.False(t, phantom, "deleting an unjoined channel must not allocate a phantom channel")
}

// #16: handleTyping drops own typing, drops unjoined channels without calling GetChannelName,
// and sanitizes IRCv3 ParentID tags.
func TestStage4cHandleTypingMembershipSelfAndTagSanitization(t *testing.T) {
	t.Parallel()

	base := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{
			{ID: "ch-joined", Name: "joined"},
			{ID: "ch-unjoined", Name: "unjoined"},
		},
	}
	br := &stage4cTypingBridge{replayTestBridge: base}

	u, rc := newRecordingTestUserBridge(t, "EnableTyping = true\n", base)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br)
	u.eventLoopMutex.Unlock()

	u.capsMu.Lock()
	if u.Caps == nil {
		u.Caps = make(map[string]bool)
	}

	u.Caps["message-tags"] = true
	u.capsMu.Unlock()

	ch := u.Srv.ChannelWithName("ch-joined", "#joined")
	mustJoinStage4c(t, ch, u)

	rc.take()

	// Own typing (Me=true or matching own User ID) is suppressed.
	u.handleTyping(br, &bridge.TypingEvent{
		ChannelID:   "dm-self",
		ChannelType: "D",
		Sender:      &bridge.UserInfo{Nick: u.getNick(), User: u.getUser(), Me: true},
	})
	u.handleTyping(br, &bridge.TypingEvent{
		ChannelID: "ch-joined",
		Sender:    &bridge.UserInfo{Nick: u.getNick(), User: u.getUser()},
	})
	assert.Empty(t, rc.take())

	// Unjoined channel is suppressed without invoking br.GetChannelName.
	beforeCalls := br.getChannelNameCalls.Load()
	u.handleTyping(br, &bridge.TypingEvent{
		ChannelID: "ch-unjoined",
		Sender:    &bridge.UserInfo{Nick: "alice", User: "u-alice"},
	})
	assert.Empty(t, rc.take())
	assert.Equal(t, beforeCalls, br.getChannelNameCalls.Load(), "unjoined channel typing must not call br.GetChannelName")

	// Joined channel typing sanitizes hostile IRCv3 tag bytes in ParentID.
	u.handleTyping(br, &bridge.TypingEvent{
		ChannelID: "ch-joined",
		ParentID:  "p1;+evil=1\r\n fake\\tag",
		Sender:    &bridge.UserInfo{Nick: "alice", User: "u-alice", Ident: "alice", Host: "mm.test"},
	})

	wire := rc.take()
	assert.Contains(t, wire, "@+typing=active;+draft/thread=p1+evil=1faketag ")
	assert.Contains(t, wire, "TAGMSG #joined")
}

// #17: applyGhostUpdate rejects empty, reserved, client-own, and colliding nicks while still
// updating profile/roles and allowing case-only renames of the same ghost.
func TestStage4cApplyGhostUpdateCollisionEmptyAndCaseRename(t *testing.T) {
	t.Parallel()

	br := &replayTestBridge{protocol: serviceMattermost}
	u, rc := newRecordingTestUserBridge(t, "", br)

	alice := u.CreateUserFromInfo(&bridge.UserInfo{Nick: "alice", User: "u-alice", Ident: "alice", Host: "mm.test", Real: "Alice Old", Ghost: true})
	_ = u.CreateUserFromInfo(&bridge.UserInfo{Nick: "bob", User: "u-bob", Ident: "bob", Host: "mm.test", Ghost: true})

	rc.take()

	// Colliding with another ghost (exact and case-insensitive).
	u.applyGhostUpdate(alice, &bridge.UserInfo{Nick: "bob", User: "u-alice", Real: "Alice Updated", Username: "alice.u"})
	assert.Equal(t, "alice", alice.getNick())
	assert.Equal(t, "Alice Updated", alice.getReal())
	assert.Empty(t, rc.take())

	u.applyGhostUpdate(alice, &bridge.UserInfo{Nick: "BOB", User: "u-alice"})
	assert.Equal(t, "alice", alice.getNick())
	assert.Empty(t, rc.take())

	// Colliding with client's own nick or empty nick is rejected by applyGhostUpdate;
	// reserved service nicks are also rejected by trySetGhostNick directly.
	for _, rejected := range []string{u.getNick(), strings.ToUpper(u.getNick()), ""} {
		u.applyGhostUpdate(alice, &bridge.UserInfo{Nick: rejected, User: "u-alice"})
		assert.Equal(t, "alice", alice.getNick(), "nick %q must be rejected", rejected)
		assert.Empty(t, rc.take(), "nick %q must not emit NICK", rejected)
	}

	_, reservedOK := trySetGhostNick(u.Srv, u, alice, serviceMattermost)
	assert.False(t, reservedOK, "reserved service nick must be rejected by trySetGhostNick")
	assert.Equal(t, "alice", alice.getNick())

	// Case-only rename of the same ghost succeeds and updates index cleanly.
	u.applyGhostUpdate(alice, &bridge.UserInfo{Nick: "Alice", User: "u-alice"})
	assert.Equal(t, "Alice", alice.getNick())
	assert.Contains(t, rc.take(), "NICK Alice")

	found, ok := u.Srv.HasUser("alice")
	assert.True(t, ok)
	assert.Equal(t, alice, found)
}

// #22: updateLastViewed coalesces bursts within the 5s window into one trailing-edge flush
// and clears updatePending before the RPC so concurrent arrivals can schedule the next flush.
func TestStage4cUpdateLastViewedTrailingCoalescing(t *testing.T) {
	t.Parallel()

	base := &replayTestBridge{protocol: serviceMattermost}
	br := &stage4cLastViewedBridge{
		replayTestBridge: base,
		inRPC:            make(chan struct{}),
		allowExit:        make(chan struct{}),
	}

	u, _ := newTestUserBridge(t, "", base)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br)
	u.eventLoopMutex.Unlock()

	t0 := time.Now()

	// Leading call at t0 runs immediately (trailing == false).
	delay, trailing, shouldRun := u.reserveLastViewedSlot("ch-1", t0, 0)
	assert.True(t, shouldRun)
	assert.False(t, trailing)
	assert.Zero(t, delay)

	// Burst at t0+1s schedules trailing call with remaining 4s window.
	delay, trailing, shouldRun = u.reserveLastViewedSlot("ch-1", t0.Add(time.Second), 0)
	assert.True(t, shouldRun)
	assert.True(t, trailing)
	assert.Equal(t, 4*time.Second, delay)

	// Additional burst at t0+2s while pending is coalesced.
	_, _, shouldRun = u.reserveLastViewedSlot("ch-1", t0.Add(2*time.Second), 0)
	assert.False(t, shouldRun)

	// pruneUpdateCounter must keep entries that still have a pending trailing flush
	// even if updateCounter[ch-1] is older than updateLastViewedDebounce.
	u.updateCounterMutex.Lock()
	u.updateCounter["ch-1"] = time.Now().Add(-2 * updateLastViewedDebounce)
	u.updateCounterMutex.Unlock()
	u.pruneUpdateCounter()

	u.updateCounterMutex.Lock()
	_, preservedWhilePending := u.updateCounter["ch-1"]
	u.updateCounter["ch-1"] = t0
	u.updateCounterMutex.Unlock()
	assert.True(t, preservedWhilePending, "pruneUpdateCounter must not evict channel while updatePending is true")

	// Fire the trailing task with a tiny delay; once inside br.UpdateLastViewed, updatePending
	// must already be cleared so a message arriving during the RPC can schedule another trailing flush.
	u.scheduleTrailingLastViewed(br, "ch-1", 10*time.Millisecond)

	select {
	case <-br.inRPC:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for trailing UpdateLastViewed")
	}

	_, trailingDuringRPC, shouldRunDuringRPC := u.reserveLastViewedSlot("ch-1", time.Now(), 0)
	assert.True(t, shouldRunDuringRPC, "arrival during UpdateLastViewed RPC must schedule next trailing update")
	assert.True(t, trailingDuringRPC)

	close(br.allowExit)
	u.stopSyncWorkers()

	assert.Equal(t, 1, br.callCount())
}

// #23: createSpoof and replayHistoryEvents register uncached senders via createUserFromInfo.
func TestStage4cCreateSpoofAndReplayRegisterUncachedSenders(t *testing.T) {
	t.Parallel()

	dmUser := &bridge.UserInfo{Nick: "carol", User: "u-carol", Ident: "carolid", Host: "mm.example"}
	chanUser := &bridge.UserInfo{Nick: "dave", User: "u-dave", Ident: "daveid", Host: "mm.example"}

	br := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{
			{ID: "ch-1", Name: "general"},
		},
		getDMUser: func(_ context.Context, _ string) *bridge.UserInfo {
			return dmUser
		},
		isDMChannelName: func(name string) bool {
			return strings.Contains(name, "__")
		},
		getReplayEvents: func(_ context.Context, _ string, _ int64) []*bridge.Event {
			return []*bridge.Event{
				{Data: &bridge.ChannelMessageEvent{
					ChannelID: "ch-1",
					MessageID: "m-dave",
					Event:     "replay",
					CreateAt:  1000,
					Sender:    chanUser,
					Text:      "hi from dave",
				}},
			}
		},
	}

	u, rc := newRecordingTestUserBridge(t, "", br)

	// createSpoof registers uncached DM peer with real ident@host.
	_, _ = u.createSpoof(u.sessionContext(), br, &bridge.ChannelInfo{ID: "dm-carol", Name: "me__carol", DM: true})

	carol, ok := u.Srv.HasUser("carol")
	if !ok {
		t.Fatal("expected createSpoof to register uncached DM user carol")
	}

	assert.Equal(t, "carolid", carol.getIdent())
	assert.Equal(t, "mm.example", carol.getHost())

	// replayHistoryEvents registers uncached channel sender and emits real ident@host prefix.
	ch := u.Srv.ChannelWithName("ch-1", "#general")
	mustJoinStage4c(t, ch, u)

	rc.take()

	ok = u.replayHistoryFor(u.sessionContext(), br, &bridge.ChannelInfo{ID: "ch-1", Name: "general"}, 500, "500")
	assert.True(t, ok)

	dave, ok := u.Srv.HasUser("dave")
	if !ok {
		t.Fatal("expected replayHistoryEvents to register uncached sender dave")
	}

	assert.Equal(t, "daveid", dave.getIdent())
	assert.Contains(t, rc.take(), ":dave!daveid@mm.example PRIVMSG #general")
}

// #24: handleDirectMessageEvent reserves wireTextBudget under HardLineSplit && showContext.
func TestStage4cDMHardLineSplitWithContextRespectsWireBudget(t *testing.T) {
	t.Parallel()

	br := &replayTestBridge{protocol: serviceMattermost}
	tomlCfg := "HardLineSplit = true\n[mattermost]\nPrefixContext = true\nShowContextMulti = true\n"
	u, rc := newRecordingTestUserBridge(t, tomlCfg, br)

	sender := &bridge.UserInfo{Nick: "alice", User: "u-alice", Ident: "aliceident", Host: "very.long.workspace.chat.example.org"}
	longText := strings.Repeat("word ", 120)

	u.handleDirectMessageEvent(br, u.writeSessionGen.Load(), &bridge.DirectMessageEvent{
		ChannelID: "dm-alice",
		MessageID: "msg-dm-1",
		ParentID:  "parent-1234567890",
		CreateAt:  1000,
		Sender:    sender,
		Text:      longText,
	})

	wire := rc.take()
	lines := strings.Split(strings.TrimSpace(wire), "\r\n")
	assert.Greater(t, len(lines), 1, "expected long DM to wrap into multiple IRC lines")

	// With wireTextBudget reserved before wrapping, every emitted IRC line must stay within
	// the 512-byte RFC wire limit and carry the context prefix without secondary overflow splits.
	for i, line := range lines {
		assert.LessOrEqual(t, len(line)+2, 512, "line %d exceeded 512-byte IRC wire limit: %q", i, line)
		assert.Contains(t, line, "[->@@parent-1234567890] ", "line %d missing context prefix (indicates secondary overflow split): %q", i, line)
	}
}

// #25: flushRepliedThreadsFor preserves repliedDirty when bridge is nil or stale, and
// resolveRepliedChannelArg resolves multi-team joined channels case-insensitively.
func TestStage4cRepliedFlushNilBridgeAndMultiTeamArg(t *testing.T) {
	t.Parallel()

	brA := &replayTestBridge{protocol: serviceMattermost}
	brB := &replayTestBridge{protocol: serviceMatrix}
	u, _ := newTestUserBridge(t, "[mattermost]\nHighlightRepliedThreads = \"true\"\n[matrix]\nHighlightRepliedThreads = \"true\"\n", brA)

	u.addRepliedThread("ch-1", "root-1")
	u.flushRepliedThreadsFor(nil)

	u.repliedMu.Lock()
	stillDirty := u.repliedDirty
	u.repliedMu.Unlock()
	assert.True(t, stillDirty, "flushRepliedThreadsFor(nil) must preserve repliedDirty")

	// Switching to brB and calling flushRepliedThreadsFor(stale brA) must neither steal
	// brB's dirty flag nor write brB's threads into brA's BoltDB bucket.
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(brB)
	u.eventLoopMutex.Unlock()

	u.clearRepliedThreadsCache()
	u.addRepliedThread("!room:example.org", "$ev-root")
	u.flushRepliedThreadsFor(brA)

	u.repliedMu.Lock()
	stillDirtyAfterStale := u.repliedDirty
	u.repliedMu.Unlock()
	assert.True(t, stillDirtyAfterStale, "flushRepliedThreadsFor(staleBr) must preserve active bridge repliedDirty")

	// Clear in-memory state first so loadRepliedThreadsFor(brA) reflects only BoltDB contents.
	u.clearRepliedThreadsCache()
	u.loadRepliedThreadsFor(brA, serviceMattermost)
	assert.False(t, u.isRepliedThread("!room:example.org", "$ev-root"), "stale bridge flush must not write new bridge threads into old protocol bucket")

	ch := u.Srv.ChannelWithName("ch-team2-ops", "#Team2/Ops")
	mustJoinStage4c(t, ch, u)

	svc := newStage4bServiceUser()
	id, ok := u.resolveRepliedChannelArg(svc, "#team2/ops")
	assert.True(t, ok)
	assert.Equal(t, "ch-team2-ops", id)

	idUpper, okUpper := u.resolveRepliedChannelArg(svc, "#TEAM2/OPS")
	assert.True(t, okUpper)
	assert.Equal(t, "ch-team2-ops", idUpper)
}

// #26: syncInitialSelfStatus must not emit duplicate 306 RPL_NOWAWAY if user ran /AWAY mid-login.
func TestStage4cSyncInitialSelfStatusRespectsConcurrentAway(t *testing.T) {
	t.Parallel()

	base := &replayTestBridge{protocol: serviceMattermost}
	br := &stage4cBlockingStatusBridge{
		replayTestBridge: base,
		entered:          make(chan struct{}),
		release:          make(chan struct{}),
		status:           statusAway,
	}

	u, rc := newRecordingTestUserBridge(t, "", base)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br)
	u.eventLoopMutex.Unlock()

	done := make(chan struct{})

	go func() {
		defer close(done)

		u.syncInitialSelfStatus(br)
	}()

	<-br.entered

	// User issues /AWAY while br.StatusUser is in flight.
	u.away.Store(true)
	close(br.release)

	<-done

	assert.True(t, u.away.Load())
	assert.Empty(t, rc.take(), "syncInitialSelfStatus must not emit duplicate 306 after /AWAY")
}

// #27: Real users whose nick happens to be "system" (with non-empty User ID) must not be
// misclassified as synthetic system notices.
func TestStage4cRealUserNamedSystemNotMisclassified(t *testing.T) {
	t.Parallel()

	br := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{{ID: "ch-sys", Name: "sys"}},
	}

	u, rc := newRecordingTestUserBridge(t, "", br)

	ch := u.Srv.ChannelWithName("ch-sys", "#sys")
	mustJoinStage4c(t, ch, u)

	rc.take()

	realSys := &bridge.UserInfo{Nick: systemUser, User: "u-real-system", Ident: "sys", Host: "mm.test"}
	synthSys := &bridge.UserInfo{Nick: systemUser}
	target := &bridge.UserInfo{Nick: "bob", User: "u-bob"}

	assert.True(t, isTrackableReceivedMsg(realSys, "msg-1", ""))
	assert.False(t, isTrackableReceivedMsg(synthSys, "msg-1", ""))

	mustNoErrStage4c(t, u.spoofMembershipNotice(ch, synthSys, target, "added"))
	assert.Empty(t, rc.take(), "synthetic system actor must suppress membership notice")

	mustNoErrStage4c(t, u.spoofMembershipNotice(ch, realSys, target, "added"))
	assert.Contains(t, rc.take(), "added bob to the channel by")

	u.handleChannelMessageEvent(br, u.writeSessionGen.Load(), &bridge.ChannelMessageEvent{
		ChannelID: "ch-sys",
		MessageID: "msg-real-sys",
		CreateAt:  1000,
		Sender:    realSys,
		Text:      "plain real user message",
	})

	realWire := rc.take()
	assert.Contains(t, realWire, "plain real user message")
	assert.NotContains(t, realWire, "\x1dplain real user message\x1d")

	u.handleChannelMessageEvent(br, u.writeSessionGen.Load(), &bridge.ChannelMessageEvent{
		ChannelID: "ch-sys",
		MessageID: "msg-synth-sys",
		CreateAt:  2000,
		Sender:    synthSys,
		Text:      "system notice",
	})

	assert.Contains(t, rc.take(), "\x1dsystem notice\x1d")
}

// #28: collectShortIDMatches checks BoltDB for an exact match even when in-memory scan hits the
// 5-match prefix cap; clearAllShortIDs serializes with flushShortIDsFor.
func TestStage4cShortIDExactDBMatchPastPrefixCutoffAndClearFlushLock(t *testing.T) {
	t.Parallel()

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	// Persist exact ID "dead" into BoltDB first, then clear memory so it lives only in BoltDB.
	u.recordSeenID("ch-1", "dead", true)
	u.flushShortIDsFor(br)

	u.shortIDMu.Lock()
	clear(u.shortIDs)
	u.shortIDMu.Unlock()

	// Seed 5 longer IDs with prefix "dead" in memory so collectShortIDMatches hits the
	// 5-match cutoff (done == true) before scanning BoltDB.
	for i := range 5 {
		u.recordSeenID("ch-1", fmt.Sprintf("dead0%d", i), true)
	}

	matches, exact := u.collectShortIDMatches("ch-1", "dead")
	assert.True(t, exact, "exact BoltDB short ID must be found even after 5-match in-memory cutoff")
	assert.Equal(t, []string{"dead"}, matches)

	// Concurrent flushShortIDsFor and clearAllShortIDs serialize cleanly under -race.
	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			for j := range 20 {
				u.recordSeenID("ch-1", fmt.Sprintf("race-%d", j), true)
				u.flushShortIDsFor(br)
			}
		})
		wg.Go(func() {
			for range 20 {
				u.clearAllShortIDs()
			}
		})
	}

	wg.Wait()
}

// #29: SmartJoin skips non-whitelisted recent group DMs when JoinDM = false without queueing
// them for worker replay or creating a pending replay gate.
func TestStage4cSmartJoinSkipsNonWhitelistedGMWhenJoinDMFalse(t *testing.T) {
	t.Parallel()

	nowMs := time.Now().UnixMilli()

	var gmReplayCalls atomic.Int32

	br := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{
			{ID: "gm-recent", Name: "gm-alice-bob", DM: true, LastPostAt: nowMs},
			{ID: "ch-keep", Name: "keep", LastPostAt: nowMs},
		},
		getReplayEvents: func(_ context.Context, channelID string, _ int64) []*bridge.Event {
			if channelID == "gm-recent" {
				gmReplayCalls.Add(1)
			}

			return nil
		},
	}

	tomlCfg := "[mattermost]\nJoinDM = false\nSmartJoin = true\n"
	u, _ := newTestUserBridge(t, tomlCfg, br)

	u.addUsersToChannels()
	u.sessionWg.Wait()

	assert.Zero(t, gmReplayCalls.Load(), "non-whitelisted GM must not be queued for replay when JoinDM=false")
	assert.False(t, u.isPendingReplay("gm-recent"), "non-whitelisted GM must not create a pending replay gate when JoinDM=false")
	assert.False(t, u.hasJoinedChannel("gm-recent"))
	assert.True(t, u.hasJoinedChannel("ch-keep"))
}
