package irckit

import (
	"context"
	"strings"
	"sync"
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
