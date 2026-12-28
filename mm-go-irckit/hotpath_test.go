package irckit

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/sorcix/irc"
	"github.com/stretchr/testify/assert"
)

func TestChannelIDNormalization(t *testing.T) {
	srv := NewServer("test.local")

	mmCh := NewChannel(srv, "AbCdEf123456", "#general", serviceMattermost, nil)
	assert.Equal(t, "abcdef123456", mmCh.ID())

	caseSensitive := []string{
		serviceMatrix,
		serviceSlack,
		serviceMsTeams,
		serviceGoogleChat,
		serviceRocketChat,
		serviceSignal,
		serviceWhatsApp,
	}

	for _, svc := range caseSensitive {
		t.Run(svc, func(t *testing.T) {
			ch := NewChannel(srv, "AbCdEf123456", "#room", svc, nil)
			assert.Equal(t, "AbCdEf123456", ch.ID())
		})
	}
}

func TestIsBareQuoteRef(t *testing.T) {
	const (
		id1 = "abcdefghijklmnopqrstuvwxyz"
		id2 = "0123456789abcdefghijklmnop"
	)

	tests := []struct {
		name string
		msg  string
		want bool
	}{
		{name: "unthreaded bare quote", msg: ">@@" + id1, want: true},
		{name: "unthreaded bare quote with limit", msg: ">2l@@" + id1, want: true},
		{name: "unthreaded quote with body", msg: ">@@" + id1 + " reply text", want: false},
		{name: "self quote bare", msg: "@@" + id1 + " >@", want: true},
		{name: "self quote bare with limit", msg: "@@" + id1 + " >3w@", want: true},
		{name: "self quote bare with extra whitespace", msg: "  @@" + id1 + "   \t  >@  ", want: true},
		{name: "cross quote bare", msg: "@@" + id1 + " >@@" + id2, want: true},
		{name: "cross quote bare with limit", msg: "@@" + id1 + " >5c@@" + id2, want: true},
		{name: "self quote with reply body", msg: "@@" + id1 + " >@ reply body here", want: false},
		{name: "cross quote with reply body", msg: "@@" + id1 + " >@@" + id2 + " reply body here", want: false},
		{name: "plain thread reply", msg: "@@" + id1 + " regular thread reply with many words", want: false},
		{name: "bare thread id only", msg: "@@" + id1, want: false},
		{name: "missing thread id before quote", msg: "@@ >@", want: false},
		{name: "invalid second token", msg: "@@" + id1 + " notquote", want: false},
		{name: "plain message", msg: "hello world", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isBareQuoteRef(tc.msg))
		})
	}
}

func TestRepliedHighlightTagModes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		mode string
		want string
	}{
		{mode: "", want: ""},
		{mode: "off", want: ""},
		{mode: "false", want: ""},
		{mode: " OFF ", want: ""},
		{mode: "False", want: ""},
		{mode: "on", want: "@me"},
		{mode: "true", want: "@me"},
		{mode: "nick", want: "@me"},
		{mode: " On ", want: "@me"},
		{mode: "  @team  ", want: "@team"},
	}

	for _, tc := range tests {
		t.Run(tc.mode, func(t *testing.T) {
			br := &replayTestBridge{protocol: serviceMattermost}
			tomlCfg := "[mattermost]\nHighlightRepliedThreads = " + `"` + tc.mode + `"` + "\n"
			u, _ := newTestUserBridge(t, tomlCfg, br)
			u.Nick = "me"

			assert.Equal(t, tc.want, u.repliedHighlightTag())
		})
	}
}

func TestReplayGateLazyDispatchDone(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	// Uncontended dispatch allocates no channel.
	u.pendingReplayMu.Lock()
	tok := u.beginChannelDispatchLocked("ch1")
	assert.Nil(t, u.dispatchDone)
	assert.Equal(t, "ch1", u.dispatchingCh)
	u.pendingReplayMu.Unlock()

	u.endChannelDispatch(tok)

	u.pendingReplayMu.Lock()
	assert.Empty(t, u.dispatchingCh)
	assert.Nil(t, u.dispatchDone)
	u.pendingReplayMu.Unlock()

	// Contended dispatch lazily creates dispatchDone and wakes all waiters.
	u.pendingReplayMu.Lock()
	tok = u.beginChannelDispatchLocked("ch1")
	u.pendingReplayMu.Unlock()

	var wg sync.WaitGroup

	results := make([]bool, 2)
	started := make(chan struct{}, 2)

	for i := range results {
		wg.Add(1)

		go func(idx int) {
			defer wg.Done()

			started <- struct{}{}

			results[idx] = u.waitChannelDispatchIdle(context.Background(), "ch1")
		}(i)
	}

	<-started
	<-started

	assert.Eventually(t, func() bool {
		u.pendingReplayMu.Lock()
		allocated := u.dispatchDone != nil
		u.pendingReplayMu.Unlock()

		return allocated
	}, time.Second, time.Millisecond)

	u.endChannelDispatch(tok)
	wg.Wait()

	assert.True(t, results[0])
	assert.True(t, results[1])

	// resetReplayState clears dispatchingCh even when dispatchDone was never allocated.
	u.pendingReplayMu.Lock()
	_ = u.beginChannelDispatchLocked("ch2")
	assert.Nil(t, u.dispatchDone)
	u.pendingReplayMu.Unlock()

	u.resetReplayState()

	u.pendingReplayMu.Lock()
	assert.Empty(t, u.dispatchingCh)
	assert.Nil(t, u.dispatchDone)
	u.pendingReplayMu.Unlock()
}

func TestReplayGateFailedIdleDeleteWaitsForLazyDispatch(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	u.pendingReplayMu.Lock()
	gate := u.ensureReplayGateLocked("ch1")
	u.latchReplayFailureLocked(gate, 1000)
	tok := u.beginChannelDispatchLocked("ch1")
	assert.Nil(t, u.dispatchDone)
	u.pendingReplayMu.Unlock()

	// Clearing while dispatch is active with nil dispatchDone must defer deletion.
	u.clearChannelReplayGate("ch1")

	u.pendingReplayMu.Lock()

	gate = u.replayGates["ch1"]
	if gate == nil {
		u.pendingReplayMu.Unlock()
		t.Fatal("expected failed replay gate to remain until dispatch finishes")
	}

	assert.True(t, gate.pendingIdleDelete)
	u.pendingReplayMu.Unlock()

	u.endChannelDispatch(tok)

	// Once outbound flush runs, the deferred idle failed gate delete clears it.
	assert.Eventually(t, func() bool {
		u.pendingReplayMu.Lock()
		_, exists := u.replayGates["ch1"]
		u.pendingReplayMu.Unlock()

		return !exists
	}, time.Second, time.Millisecond)
}

func TestCreateUsersFromInfoBatchAndDedup(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	created := u.CreateUsersFromInfo([]*bridge.UserInfo{
		{Nick: "alice", User: "U_ALICE"},
		{Nick: "alice_dup", User: "u_alice"},
		{Nick: "bob", User: "U_BOB"},
	})
	if len(created) != 3 {
		t.Fatalf("expected 3 users, got %d", len(created))
	}

	assert.Same(t, created[0], created[1])
	assert.Equal(t, "alice", created[0].Nick)
	assert.Equal(t, "bob", created[2].Nick)

	gotAlice, ok := u.Srv.HasUserID("U_ALICE")
	assert.True(t, ok)
	assert.Same(t, created[0], gotAlice)

	gotBob, ok := u.Srv.HasUserID("U_BOB")
	assert.True(t, ok)
	assert.Same(t, created[2], gotBob)
}

func TestCmdTopicAndCmdNames(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, rc := newRecordingTestUserBridge(t, "", br)

	chA := u.Srv.Channel("ch-a")
	chB := u.Srv.Channel("ch-b")

	err := chA.Join(u)
	if err != nil {
		t.Fatal(err)
	}

	err = chB.Join(u)
	if err != nil {
		t.Fatal(err)
	}

	rc.take()

	// Empty topic emits RPL_NOTOPIC (331).
	err = CmdTopic(u.Srv, u, &irc.Message{
		Command: irc.TOPIC,
		Params:  []string{chA.String()},
	})
	if err != nil {
		t.Fatal(err)
	}

	out := rc.take()
	assert.Contains(t, out, " 331 ")
	assert.Contains(t, out, "No topic is set")

	// Non-empty topic emits RPL_TOPIC (332).
	chA.Topic(u, "Release checklist")
	rc.take()

	err = CmdTopic(u.Srv, u, &irc.Message{
		Command: irc.TOPIC,
		Params:  []string{chA.String()},
	})
	if err != nil {
		t.Fatal(err)
	}

	out = rc.take()
	assert.Contains(t, out, " 332 ")
	assert.Contains(t, out, "Release checklist")

	// CmdNames without params emits deduplicated, sorted channel responses.
	err = CmdNames(u.Srv, u, &irc.Message{Command: irc.NAMES})
	if err != nil {
		t.Fatal(err)
	}

	namesOut := rc.take()
	assert.Equal(t, 1, strings.Count(namesOut, " 366 "+u.Nick+" "+chA.String()+" "))
	assert.Equal(t, 1, strings.Count(namesOut, " 366 "+u.Nick+" "+chB.String()+" "))
	assert.Less(t, strings.Index(namesOut, chA.String()), strings.Index(namesOut, chB.String()))
}

func TestDispatchEventUpdatesLastEventTimeSingleBarrier(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	ch := u.Srv.Channel("ch1")

	err := ch.Join(u)
	if err != nil {
		t.Fatal(err)
	}

	status, _ := u.dispatchEvent(&bridge.Event{
		Data: &bridge.ChannelMessageEvent{
			ChannelID: "ch1",
			MessageID: "m1",
			Text:      "hello",
			CreateAt:  1700000001000,
			Sender:    &bridge.UserInfo{Nick: "alice", User: "u_alice"},
		},
	})
	assert.Equal(t, dispatchOK, status)

	assert.Eventually(t, func() bool {
		return u.lastEventTime.Load() == 1700000001000
	}, time.Second, time.Millisecond)

	status, _ = u.dispatchEvent(&bridge.Event{
		Data: &bridge.ChannelMessageEvent{
			ChannelID: "ch1",
			MessageID: "m2",
			Event:     eventChannelPurpose,
			Text:      "updated purpose",
			CreateAt:  1700000002000,
			Sender:    &bridge.UserInfo{Nick: "alice", User: "u_alice"},
		},
	})
	assert.Equal(t, dispatchOK, status)

	assert.Eventually(t, func() bool {
		return u.lastEventTime.Load() == 1700000002000
	}, time.Second, time.Millisecond)

	status, _ = u.dispatchEvent(&bridge.Event{
		Data: &bridge.ChannelRemoveEvent{
			ChannelID: "ch1",
			CreateAt:  1700000003000,
			Removed:   []*bridge.UserInfo{{Nick: u.Nick, User: u.User, Me: true}},
		},
	})
	assert.Equal(t, dispatchOK, status)

	assert.Eventually(t, func() bool {
		return u.lastEventTime.Load() == 1700000003000
	}, time.Second, time.Millisecond)
}

func TestServerPrefixCached(t *testing.T) {
	srv := NewServer("cached.local")
	p1 := srv.Prefix()
	p2 := srv.Prefix()

	assert.Same(t, p1, p2)
	assert.Equal(t, "cached.local", p1.Name)
}

func TestSpoofLinesWithPrefixTimeAndServerTime(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, rc := newRecordingTestUserBridge(t, "ServerTime = true\n", br)

	u.capsMu.Lock()
	if u.Caps == nil {
		u.Caps = make(map[string]bool)
	}

	u.Caps["server-time"] = true
	u.capsMu.Unlock()

	ch := u.Srv.Channel("ch-batch")

	err := ch.Join(u)
	if err != nil {
		t.Fatal(err)
	}

	rc.take()

	prefix := &irc.Prefix{Name: "alice", User: "u_alice", Host: "chat.local"}
	timeTag := "@time=2026-12-18T00:00:00.000Z"

	err = spoofChannelLinesWithPrefixTime(ch, prefix, []string{"line 1", "line 2", "line 3"}, irc.PRIVMSG, timeTag)
	if err != nil {
		t.Fatal(err)
	}

	out := rc.take()
	chName := ch.String()
	assert.Contains(t, out, "@time=2026-12-18T00:00:00.000Z :alice!u_alice@chat.local PRIVMSG "+chName+" :line 1")
	assert.Contains(t, out, "@time=2026-12-18T00:00:00.000Z :alice!u_alice@chat.local PRIVMSG "+chName+" :line 2")
	assert.Contains(t, out, "@time=2026-12-18T00:00:00.000Z :alice!u_alice@chat.local PRIVMSG "+chName+" :line 3")
}

func TestParseCommandStringAndSanitizeIRCTrailing(t *testing.T) {
	args, err := parseCommandString(`login host team "quoted \"val\"" 'single\keep'`)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, []string{"login", "host", "team", `quoted "val"`, `single\keep`}, args)

	_, err = parseCommandString(`login "unterminated`)
	if err == nil {
		t.Fatal("expected error for unterminated quote")
	}

	_, err = parseCommandString(`login trailing\`)
	if err == nil {
		t.Fatal("expected error for trailing escape")
	}

	assert.Equal(t, "plain message", sanitizeIRCTrailing("plain message"))
	assert.Equal(t, "a b c d", sanitizeIRCTrailing("a\rb\nc\x00d"))
}

type listTestBridge struct {
	*replayTestBridge

	listed map[string]string
}

func (b *listTestBridge) List(_ context.Context) (map[string]string, error) {
	return b.listed, nil
}

func TestCmdListSlabPreallocation(t *testing.T) {
	br := &listTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		listed: map[string]string{
			"#zeta":  "last\nline",
			"#alpha": "first topic",
		},
	}

	u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
	u.br = br

	err := CmdList(u.Srv, u, &irc.Message{Command: irc.LIST})
	if err != nil {
		t.Fatal(err)
	}

	out := rc.take()
	assert.Contains(t, out, " 321 ")
	assert.Contains(t, out, " 322 "+u.Nick+" #alpha 0 :first topic")
	assert.Contains(t, out, " 322 "+u.Nick+" #zeta 0 :last line")
	assert.Contains(t, out, " 323 ")
	assert.Less(t, strings.Index(out, "#alpha"), strings.Index(out, "#zeta"))
}

type nonMemberTestBridge struct {
	*replayTestBridge
}

func (b *nonMemberTestBridge) IsChannelMember(_ string) bool {
	return false
}

func (b *nonMemberTestBridge) GetChannelID(_ context.Context, _, _ string) string {
	return "ch-unjoined"
}

func TestReplayDoesNotCreatePhantomChannel(t *testing.T) {
	br := &nonMemberTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
	}

	u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
	u.br = br

	svc, _ := u.Srv.HasUser(serviceMattermost)
	if svc == nil {
		svc = u
	}

	replayArgs := make([]string, 0, 2)
	replayArgs = append(replayArgs, "#secret")
	replay(u, svc, replayArgs, serviceMattermost)

	out := rc.take()
	assert.Contains(t, out, "not a member of secret")

	_, exists := u.Srv.HasChannel("ch-unjoined")
	assert.False(t, exists)
}

type nonMemberCountingBridge struct {
	*replayTestBridge

	getUsersCalls   atomic.Int32
	getUserIDsCalls atomic.Int32
}

func (b *nonMemberCountingBridge) IsChannelMember(_ string) bool {
	return false
}

func (b *nonMemberCountingBridge) GetChannelUsers(_ context.Context, _ string) ([]*bridge.UserInfo, error) {
	b.getUsersCalls.Add(1)

	return nil, nil
}

func (b *nonMemberCountingBridge) GetChannelUserIDs(_ context.Context, _ string) ([]string, error) {
	b.getUserIDsCalls.Add(1)

	return nil, nil
}

func TestUnjoinedIncomingEventsSkipSyncChannelFor(t *testing.T) {
	br := &nonMemberCountingBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
	}

	u, _ := newRecordingTestUserBridge(t, "", br.replayTestBridge)
	u.br = br

	sender := &bridge.UserInfo{User: "u-alice", Nick: "alice", Host: "chat.local", Ghost: true}

	ch, ghost := u.getMessageChannelUser(br, "ch-unjoined", sender)
	assert.Equal(t, "&messages", ch.String())
	assert.NotNil(t, ghost)
	assert.Zero(t, br.getUsersCalls.Load())
	assert.Zero(t, br.getUserIDsCalls.Load())

	// Topic events for unjoined channels must also avoid syncing channel rosters.
	u.handleChannelTopicEvent(u.writeSessionGen.Load(), &bridge.ChannelTopicEvent{
		ChannelID: "ch-unjoined",
		UserID:    "u-alice",
		Text:      "new topic",
	})
	assert.Zero(t, br.getUsersCalls.Load())
	assert.Zero(t, br.getUserIDsCalls.Load())
}

type userIDsTestBridge struct {
	*replayTestBridge

	channelIDs      map[string][]string
	allIDs          []string
	userInfos       map[string]*bridge.UserInfo
	getChannelCalls atomic.Int32
	getUsersCalls   atomic.Int32
	userCallsMu     sync.Mutex
	userCallCounts  map[string]int32
	onGetChannelIDs func()
}

func (b *userIDsTestBridge) GetChannelUsers(_ context.Context, _ string) ([]*bridge.UserInfo, error) {
	b.getChannelCalls.Add(1)

	return nil, nil
}

func (b *userIDsTestBridge) GetUsers() []*bridge.UserInfo {
	b.getUsersCalls.Add(1)

	return nil
}

func (b *userIDsTestBridge) GetChannelUserIDs(_ context.Context, channelID string) ([]string, error) {
	if b.onGetChannelIDs != nil {
		b.onGetChannelIDs()
	}

	return b.channelIDs[channelID], nil
}

func (b *userIDsTestBridge) GetUserIDs() []string {
	return b.allIDs
}

func (b *userIDsTestBridge) GetUser(_ context.Context, userID string) *bridge.UserInfo {
	b.userCallsMu.Lock()
	if b.userCallCounts == nil {
		b.userCallCounts = make(map[string]int32)
	}

	b.userCallCounts[userID]++
	b.userCallsMu.Unlock()

	return b.userInfos[userID]
}

func (b *userIDsTestBridge) userCalls(userID string) int32 {
	b.userCallsMu.Lock()
	defer b.userCallsMu.Unlock()

	return b.userCallCounts[userID]
}

func TestResolveChannelUsersFastPathAndFallback(t *testing.T) {
	t.Run("fast_path_reuses_known_ghosts_and_dedups_missing", func(t *testing.T) {
		br := &userIDsTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
			channelIDs: map[string][]string{
				"ch-1": {"me-id", "u-known", "u-new", "u-new", "u-empty", ""},
			},
			allIDs: []string{"me-id", "u-known", "u-new", "u-extra"},
			userInfos: map[string]*bridge.UserInfo{
				"u-known": {User: "u-known", Nick: "known", Host: "chat.local"},
				"u-new":   {User: "u-new", Nick: "newbie", Host: "chat.local"},
				"u-extra": {User: "u-extra", Nick: "extra", Host: "chat.local"},
				"u-empty": {},
			},
		}

		u, _ := newTestUserBridge(t, "", br.replayTestBridge)
		u.User = "me-id"
		u.br = br

		// Pre-register u-known in server before sync.
		existingGhost := NewUser(nil)
		existingGhost.UserInfo = &bridge.UserInfo{
			User:  "u-known",
			Nick:  "known",
			Host:  "chat.local",
			Ghost: true,
		}
		u.Srv.Add(existingGhost)

		err := u.syncChannelFor(t.Context(), br, "ch-1", "#general")
		if err != nil {
			t.Fatalf("syncChannelFor failed: %v", err)
		}

		assert.Equal(t, int32(0), br.getChannelCalls.Load())
		assert.Equal(t, int32(0), br.userCalls("me-id"))
		assert.Equal(t, int32(0), br.userCalls("u-known"))
		assert.Equal(t, int32(1), br.userCalls("u-new"))
		assert.Equal(t, int32(1), br.userCalls("u-empty"))

		ch := u.Srv.Channel("ch-1")
		usersCh := u.Srv.Channel("&users")

		assert.True(t, ch.HasUser(existingGhost))
		assert.True(t, usersCh.HasUser(existingGhost))
		assert.False(t, usersCh.HasUser(u))

		newGhost, ok := u.Srv.HasUserID("u-new")
		assert.True(t, ok)
		assert.True(t, ch.HasUser(newGhost))
		assert.True(t, usersCh.HasUser(newGhost))

		// Backfill on an already-synced channel allocates zero new UserInfo lookups.
		u.backfillJoinedChannelUsers(t.Context(), br)
		assert.Equal(t, int32(0), br.getChannelCalls.Load())
		assert.Equal(t, int32(0), br.userCalls("u-known"))
		assert.Equal(t, int32(1), br.userCalls("u-new"))

		// resolveAllUsers uses GetUserIDs and only fetches u-extra.
		resolved := u.resolveAllUsers(t.Context(), br)
		assert.Len(t, resolved, 3)
		assert.Equal(t, int32(0), br.getUsersCalls.Load())
		assert.Equal(t, int32(0), br.userCalls("u-known"))
		assert.Equal(t, int32(1), br.userCalls("u-new"))
		assert.Equal(t, int32(1), br.userCalls("u-extra"))
	})

	t.Run("fast_path_respects_cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())

		br := &userIDsTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
			channelIDs: map[string][]string{
				"ch-cancel": {"u-never"},
			},
			userInfos: map[string]*bridge.UserInfo{
				"u-never": {User: "u-never", Nick: "never", Host: "chat.local"},
			},
			onGetChannelIDs: cancel,
		}

		u, _ := newTestUserBridge(t, "", br.replayTestBridge)
		u.br = br

		err := u.syncChannelFor(ctx, br, "ch-cancel", "#cancel")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}

		assert.Equal(t, int32(0), br.userCalls("u-never"))

		_, exists := u.Srv.HasUserID("u-never")
		assert.False(t, exists)
	})

	t.Run("fallback_to_get_channel_users", func(t *testing.T) {
		br := &replayTestBridge{
			protocol: serviceMattermost,
			getChannelUsers: func(_ context.Context, channelID string) ([]*bridge.UserInfo, error) {
				if channelID == "ch-legacy" {
					return []*bridge.UserInfo{
						{User: "u-leg", Nick: "legacy", Host: "chat.local"},
					}, nil
				}

				return nil, nil
			},
		}

		u, _ := newTestUserBridge(t, "", br)

		err := u.syncChannelFor(t.Context(), br, "ch-legacy", "#legacy")
		if err != nil {
			t.Fatalf("syncChannelFor fallback failed: %v", err)
		}

		ghost, ok := u.Srv.HasUserID("u-leg")
		assert.True(t, ok)
		assert.True(t, u.Srv.Channel("ch-legacy").HasUser(ghost))
	})
}

func TestAddUsersToChannelsLoginReadySignal(t *testing.T) {
	t.Run("wakes_immediately_after_finishLogin_and_preserves_notice_order", func(t *testing.T) {
		syncStarted := make(chan struct{}, 1)
		br := &replayTestBridge{
			protocol: serviceMattermost,
			channels: []*bridge.ChannelInfo{{
				ID:         "ch-ready",
				Name:       "ready",
				TeamID:     testBridgeTeam,
				LastPostAt: time.Now().UnixMilli(),
			}},
			getChannelUsers: func(_ context.Context, _ string) ([]*bridge.UserInfo, error) {
				select {
				case syncStarted <- struct{}{}:
				default:
				}

				return nil, nil
			},
		}

		u, rc := newRecordingTestUserBridge(t, "", br)
		t.Cleanup(u.stopSyncWorkers)

		u.resetLoginReady()

		u.eventLoopMutex.Lock()
		u.br = nil
		u.beginBridgeSessionLocked()
		u.eventLoopMutex.Unlock()

		done := make(chan struct{})

		go func() {
			defer close(done)

			u.addUsersToChannels()
		}()

		// Must remain blocked before finishLogin signals loginReadyCh.
		select {
		case <-syncStarted:
			t.Fatal("channel sync started before finishLogin")
		case <-time.After(30 * time.Millisecond):
		}

		u.eventLoopMutex.Lock()
		u.br = br
		u.eventLoopMutex.Unlock()

		start := time.Now()

		u.finishLogin(u, serviceMattermost)

		select {
		case <-syncStarted:
			assert.Less(t, time.Since(start), 250*time.Millisecond)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for addUsersToChannels wakeup after finishLogin")
		}

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("addUsersToChannels did not return")
		}

		var combined strings.Builder

		assert.Eventually(t, func() bool {
			combined.WriteString(rc.take())
			out := combined.String()
			loginIdx := strings.Index(out, "login OK")
			syncIdx := strings.Index(out, "starting channel synchronization")

			return loginIdx >= 0 && syncIdx > loginIdx
		}, time.Second, 5*time.Millisecond)
	})

	t.Run("starts_without_500ms_sleep_when_already_ready", func(t *testing.T) {
		syncStarted := make(chan struct{}, 1)
		br := &replayTestBridge{
			protocol: serviceMattermost,
			channels: []*bridge.ChannelInfo{{
				ID:         "ch-fast",
				Name:       "fast",
				TeamID:     testBridgeTeam,
				LastPostAt: time.Now().UnixMilli(),
			}},
			getChannelUsers: func(_ context.Context, _ string) ([]*bridge.UserInfo, error) {
				select {
				case syncStarted <- struct{}{}:
				default:
				}

				return nil, nil
			},
		}

		u, _ := newTestUserBridge(t, "", br)
		t.Cleanup(u.stopSyncWorkers)

		start := time.Now()

		go u.addUsersToChannels()

		select {
		case <-syncStarted:
			assert.Less(t, time.Since(start), 250*time.Millisecond)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for immediate channel sync")
		}
	})

	t.Run("unblocks_on_stopSyncWorkers_and_supports_repeated_login_cycles", func(t *testing.T) {
		br := &replayTestBridge{protocol: serviceMattermost}
		u, _ := newTestUserBridge(t, "", br)

		u.resetLoginReady()

		u.eventLoopMutex.Lock()
		u.br = nil
		u.beginBridgeSessionLocked()
		u.eventLoopMutex.Unlock()

		exited := make(chan struct{})

		go func() {
			defer close(exited)

			u.addUsersToChannels()
		}()

		u.stopSyncWorkers()

		select {
		case <-exited:
		case <-time.After(time.Second):
			t.Fatal("addUsersToChannels did not exit on stopSyncWorkers")
		}

		// Idempotent markLoginReady and recycled resetLoginReady cycle must not panic.
		u.resetLoginReady()

		u.eventLoopMutex.Lock()
		u.br = br
		u.beginBridgeSessionLocked()
		u.eventLoopMutex.Unlock()

		u.markLoginReady()
		u.markLoginReady()

		gotBr, ok := u.waitForLoginReady()
		assert.True(t, ok)
		assert.Equal(t, br, gotBr)
	})
}

func BenchmarkNewGhostUsers1000(b *testing.B) {
	b.ReportAllocs()

	for b.Loop() {
		ghosts := make([]*User, 1000)
		for i := range ghosts {
			ghosts[i] = NewUser(nil)
		}

		_ = ghosts
	}
}

func BenchmarkDefaultCommands(b *testing.B) {
	b.ReportAllocs()

	for b.Loop() {
		_ = DefaultCommands()
	}
}

func BenchmarkServerNew(b *testing.B) {
	prev := activeClients.Load()

	b.Cleanup(func() {
		activeClients.Store(prev)
	})

	b.ReportAllocs()

	for b.Loop() {
		_ = ServerConfig{Name: "bench"}.Server()
	}
}

func TestGhostUserSlimLayoutAndNilGuards(t *testing.T) {
	userSize := reflect.TypeFor[User]().Size()
	if userSize > 160 {
		t.Fatalf("expected slim User struct <= 160 bytes, got %d bytes", userSize)
	}

	t.Logf("User=%d B, UserBridge=%d B, userSession=%d B, outboundWrite=%d B, writeQueueSize=%d, queueBuf=%d B",
		userSize,
		reflect.TypeFor[UserBridge]().Size(),
		reflect.TypeFor[userSession]().Size(),
		reflect.TypeFor[outboundWrite]().Size(),
		writeQueueSize,
		uintptr(writeQueueSize)*reflect.TypeFor[outboundWrite]().Size(),
	)

	ghost := NewUser(nil)
	assert.Nil(t, ghost.UserBridge)
	assert.Nil(t, ghost.userSession)

	ghost.UserInfo = &bridge.UserInfo{Nick: "ghost", User: "u-ghost", Ghost: true}

	assert.Nil(t, ghost.currentBridge())
	assert.Equal(t, defaultMaxLineLength, ghost.maxLineLength())
	assert.False(t, ghost.HasCapability("server-time"))
	assert.False(t, ghost.HasCapability("message-tags"))

	ghost.startWriteLoop()
	ch, _, _ := ghost.writeQueue()
	assert.Nil(t, ch)

	err := ghost.Encode(&irc.Message{Command: irc.PRIVMSG, Params: []string{"#test"}, Trailing: "hi"})
	if err != nil {
		t.Fatalf("ghost Encode failed: %v", err)
	}

	err = ghost.encodeLines(irc.Message{Command: irc.PRIVMSG, Params: []string{"#test"}}, "line1\nline2", false)
	if err != nil {
		t.Fatalf("ghost encodeLines failed: %v", err)
	}

	flushed := false

	ghost.afterOutboundFlush(func(cbErr error) {
		flushed = cbErr == nil
	})
	assert.True(t, flushed)

	ghost.finishOutboundSession()

	err = ghost.flushOutbound()
	if err != nil {
		t.Fatalf("ghost flushOutbound failed: %v", err)
	}

	// Away cooldown tracking must still work on ghost users.
	notify, now, gen := ghost.ShouldNotifyAway(60)
	assert.True(t, notify)
	ghost.MarkAwayNotified(now, gen)

	notifyAgain, _, _ := ghost.ShouldNotifyAway(60)
	assert.False(t, notifyAgain)

	ghost.ResetAwayNotified()

	notifyAfterReset, _, _ := ghost.ShouldNotifyAway(60)
	assert.True(t, notifyAfterReset)

	err = ghost.Close()
	if err != nil {
		t.Fatalf("ghost Close failed: %v", err)
	}

	// Zero-value &User{} must also safely handle nil session/bridge guards.
	bare := &User{}
	assert.Nil(t, bare.currentBridge())
	assert.Equal(t, defaultMaxLineLength, bare.maxLineLength())
	assert.False(t, bare.HasCapability("server-time"))

	srv, ok := NewServer("test.local").(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	srv.u = bare
	assert.True(t, srv.HardLineSplit())

	// Connected users allocate both UserBridge and userSession.
	realUser := NewUserNet(nopNetConn{})
	assert.NotNil(t, realUser.UserBridge)
	assert.NotNil(t, realUser.userSession)
	assert.NotNil(t, realUser.DecodeCh)
	assert.NotNil(t, realUser.ctx)

	realUser.startWriteLoop()

	writeCh, _, _ := realUser.writeQueue()
	if writeCh == nil {
		t.Fatal("expected writeCh after startWriteLoop")
	}

	assert.Equal(t, 1024, cap(writeCh))
	assert.Equal(t, 1024, writeQueueSize)

	err = realUser.Close()
	if err != nil {
		t.Fatalf("realUser Close failed: %v", err)
	}
}

func TestSharedDefaultCommandsAndCopyOnWrite(t *testing.T) {
	prev := activeClients.Load()

	t.Cleanup(func() {
		activeClients.Store(prev)
	})

	s1, ok := ServerConfig{Name: "s1"}.Server().(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	s2, ok := ServerConfig{Name: "s2"}.Server().(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	// Both servers share the immutable default map directly.
	c1, ok := s1.commands.(commands)
	assert.True(t, ok)

	c2, ok := s2.commands.(commands)
	assert.True(t, ok)
	assert.Len(t, c1, len(sharedDefaultCommands))
	assert.Len(t, c2, len(sharedDefaultCommands))

	cmds1 := DefaultCommands()
	cmds2 := DefaultCommands()

	customCalled := false
	overrideCalled := false

	cmds1.Add(Handler{
		Command: "XCUSTOM",
		Call: func(_ Server, _ *User, _ *irc.Message) error {
			customCalled = true
			return nil
		},
	})
	cmds1.Add(Handler{
		Command: irc.PING,
		Call: func(_ Server, _ *User, _ *irc.Message) error {
			overrideCalled = true
			return nil
		},
	})

	u := NewUserNet(nopNetConn{})

	t.Cleanup(func() {
		_ = u.Close()
	})

	err := cmds1.Run(s1, u, &irc.Message{Command: "XCUSTOM"})
	if err != nil {
		t.Fatalf("cmds1 XCUSTOM failed: %v", err)
	}

	assert.True(t, customCalled)

	err = cmds1.Run(s1, u, &irc.Message{Command: irc.PING})
	if err != nil {
		t.Fatalf("cmds1 PING override failed: %v", err)
	}

	assert.True(t, overrideCalled)

	// Shared defaults and sibling DefaultCommands() instances must remain untouched.
	err = cmds2.Run(s2, u, &irc.Message{Command: "XCUSTOM"})
	if !errors.Is(err, ErrUnknownCommand) {
		t.Fatalf("expected ErrUnknownCommand on sibling cmds2, got %v", err)
	}

	_, leaked := sharedDefaultCommands["XCUSTOM"]
	assert.False(t, leaked)

	overrideCalled = false

	err = cmds2.Run(s2, u, &irc.Message{Command: irc.PING, Params: []string{"token"}})
	if err != nil {
		t.Fatalf("cmds2 built-in PING failed: %v", err)
	}

	assert.False(t, overrideCalled)
}

func TestSweepOrphanedGhostUserDoesNotPanic(t *testing.T) {
	srv, ok := NewServer("test.local").(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	ghost := NewUser(nil)
	ghost.UserInfo = &bridge.UserInfo{
		Nick:  "orphan",
		User:  "orphan-id",
		Host:  serviceMattermost,
		Ghost: true,
	}

	assert.Nil(t, ghost.userSession)

	srv.Lock()
	srv.users[ghost.User] = ghost
	srv.indexUserNickLocked(ghost)
	srv.Unlock()

	srv.sweep(nil)

	srv.RLock()
	_, exists := srv.users[ghost.User]
	srv.RUnlock()

	assert.False(t, exists)
}

type cancelOnGetUsersBridge struct {
	*replayTestBridge

	cancel context.CancelFunc
}

func (b *cancelOnGetUsersBridge) GetUsers() []*bridge.UserInfo {
	b.cancel()

	return []*bridge.UserInfo{{Nick: "alice", User: "u-alice", Host: serviceMattermost, Ghost: true}}
}

func TestJoinUsersChannelStopsOnCanceledCtxAndClearLoginReady(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	br := &cancelOnGetUsersBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		cancel:           cancel,
	}

	u, _ := newTestUserBridge(t, "", br.replayTestBridge)
	u.br = br

	u.joinUsersChannel(ctx, br)

	assert.False(t, u.usersLoadDone.Load())
	assert.False(t, u.Srv.Channel("&users").HasUser(u))

	u.resetLoginReady()
	u.eventLoopMutex.Lock()
	ch := u.loginReadyCh
	u.eventLoopMutex.Unlock()
	assert.NotNil(t, ch)

	u.clearLoginReady()

	select {
	case <-ch:
	default:
		t.Fatal("expected clearLoginReady to close existing loginReadyCh")
	}

	u.eventLoopMutex.Lock()
	assert.Nil(t, u.loginReadyCh)
	u.eventLoopMutex.Unlock()
	assert.False(t, u.loginReady.Load())
}

func TestServerLogoutKeepsConnectedUserAndSweepsChannelsAndGhosts(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	srv, ok := u.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	assert.True(t, srv.Add(u))

	srv.Lock()
	srv.u = u
	srv.Unlock()

	_, hasBotBefore := srv.HasUser(serviceMattermost)
	assert.True(t, hasBotBefore)

	ghost := NewUser(nil)
	ghost.UserInfo = &bridge.UserInfo{
		Nick:  "orphan",
		User:  "orphan-id",
		Host:  serviceMattermost,
		Ghost: true,
	}
	assert.True(t, srv.Add(ghost))

	ch := srv.Channel("ch1")

	err := ch.Join(u)
	if err != nil {
		t.Fatal(err)
	}

	err = ch.Join(ghost)
	if err != nil {
		t.Fatal(err)
	}

	srv.Logout(u)

	assert.Empty(t, u.Channels())
	assert.Zero(t, srv.ChannelCount())

	_, hasGhost := srv.HasUser(ghost.Nick)
	assert.False(t, hasGhost)

	_, hasBot := srv.HasUser(serviceMattermost)
	assert.True(t, hasBot)

	gotSelf, hasSelf := srv.HasUser(u.Nick)
	assert.True(t, hasSelf)
	assert.Same(t, u, gotSelf)

	gotSelfByID, hasSelfByID := srv.HasUserID(u.User)
	assert.True(t, hasSelfByID)
	assert.Same(t, u, gotSelfByID)

	srv.RLock()
	activeUser := srv.u
	srv.RUnlock()
	assert.Same(t, u, activeUser)

	// Re-logging in to a new bridge still resolves channels via srv.u.
	nextBr := &replayTestBridge{protocol: serviceMatrix, cfg: br.cfg}

	u.eventLoopMutex.Lock()
	u.br = nextBr
	u.eventLoopMutex.Unlock()

	reloggedCh := srv.Channel("ch2")
	assert.Equal(t, "#ch2", reloggedCh.String())
	assert.Equal(t, serviceMatrix, reloggedCh.Service())

	// Full Quit (TCP disconnect) still removes the user and clears srv.u.
	srv.Quit(u, "bye")

	_, hasSelfAfterQuit := srv.HasUser(u.Nick)
	assert.False(t, hasSelfAfterQuit)

	srv.RLock()
	activeUserAfterQuit := srv.u
	srv.RUnlock()
	assert.Nil(t, activeUserAfterQuit)
}
