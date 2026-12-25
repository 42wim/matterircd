package irckit

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

type filterTestBridge struct {
	replayTestBridge

	channelNames     map[string]string
	getChanNameCalls atomic.Int32
	posts            []*bridge.Event
	searchPosts      []*bridge.Event
	threadPosts      []*bridge.Event
	channelIDByName  map[string]string
}

func (b *filterTestBridge) GetChannelName(_ context.Context, channelID string) string {
	b.getChanNameCalls.Add(1)

	if name, ok := b.channelNames[channelID]; ok {
		return name
	}

	return "#" + channelID
}

func (b *filterTestBridge) GetChannel(_ context.Context, channelID string) (*bridge.ChannelInfo, error) {
	name := channelID
	if n, ok := b.channelNames[channelID]; ok {
		name = n
	}

	return &bridge.ChannelInfo{ID: channelID, Name: name, TeamID: testBridgeTeam}, nil
}

func (b *filterTestBridge) GetChannelID(_ context.Context, name, _ string) string {
	if id, ok := b.channelIDByName[name]; ok {
		return id
	}

	return name
}

func (b *filterTestBridge) GetPosts(_ context.Context, _ string, _ int) []*bridge.Event {
	return b.posts
}

func (b *filterTestBridge) SearchPosts(_ context.Context, _ string) []*bridge.Event {
	return b.searchPosts
}

func (b *filterTestBridge) GetPostThread(_ context.Context, _ string) []*bridge.Event {
	return b.threadPosts
}

func (b *filterTestBridge) NormalizePostID(msgID string) string {
	return msgID
}

func mustNoError(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

func readSavedChannelTS(t *testing.T, db *bolt.DB, u *User, proto, channelID string) int64 {
	t.Helper()
	u.flushLastViewedAt()

	var saved int64

	err := db.View(func(tx *bolt.Tx) error {
		saved, _ = readSavedSinceFromBuckets(tx.Bucket(u.dbBucketNameFor(proto)), nil, channelID)
		return nil
	})
	mustNoError(t, err)

	return saved
}

func newFilterTestUser(t *testing.T, tomlContent string, br *filterTestBridge, joinChans ...string) (*User, *recordNetConn, *bolt.DB, string) {
	t.Helper()

	prevDelay := lastViewedMaxDelay
	lastViewedMaxDelay = time.Millisecond

	t.Cleanup(func() { lastViewedMaxDelay = prevDelay })

	u, db := newTestUserBridge(t, tomlContent, &br.replayTestBridge)
	rc := &recordNetConn{}
	u.Conn = newConn(rc)

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")
	mustNoError(t, os.WriteFile(cfgPath, []byte(tomlContent), 0o600))

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	mustNoError(t, err)

	u.cfg = cfg
	br.cfg = cfg
	u.setBridgeLocked(br)

	if srv, ok := u.Srv.(*server); ok {
		srv.u = u
	}

	for _, id := range joinChans {
		name := br.channelNames[id]
		if name == "" {
			name = "#" + id
		}

		mustNoError(t, u.Srv.ChannelWithName(id, name).Join(u))
	}

	_ = rc.take()

	return u, rc, db, cfgPath
}

func TestMessageFilterLiveChannelAndSideEffects(t *testing.T) {
	tomlCfg := `[mattermost]
MessageFilter = [
  { Channel = "#is-flux-notifications", User = "is-flux-bot", Match = "connection is shut down" },
  { Channel = "#is-flux-notifications", User = "is-flux-bot", Match = "canceled while waiting for connection (Client.Timeout" },
  { Channel = "#is-flux-notifications", User = "is-flux-bot", Match = "i/o timeout", IgnoreCase = true },
  { Channel = "*", User = "health-bot", Match = "^ok$", Regex = true },
]
`
	br := &filterTestBridge{
		replayTestBridge: replayTestBridge{protocol: serviceMattermost},
		channelNames: map[string]string{
			"ch-flux":     "#is-flux-notifications",
			"ch-unjoined": "#is-flux-notifications",
			"ch-other":    "#general",
		},
	}

	u, rc, db, _ := newFilterTestUser(t, tomlCfg, br, "ch-flux", "ch-other")
	bot := &bridge.UserInfo{Nick: "is-flux-bot", Username: "is-flux-bot", User: "u-flux"}
	alice := &bridge.UserInfo{Nick: "alice", Username: "alice", User: "u-alice"}

	// Joined channel: filtered drops output & seenIDs, advances lastViewedAt, UpdateLastViewed, and lastEventTime.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "ch-flux", ChannelType: "O", Sender: bot, MessageID: "m-1", CreateAt: 5000,
		Text: "reconcile failed: canceled while waiting for connection (Client.Timeout exceeded)",
	}))
	mustNoError(t, u.flushOutboundContext(t.Context()))
	assert.Empty(t, rc.take())
	assert.False(t, u.hasDeliveredID("ch-flux", "m-1"))
	assert.Eventually(t, func() bool { return br.viewedCount("ch-flux") == 1 }, time.Second, 5*time.Millisecond)
	assert.Equal(t, int64(5000), u.lastEventTime.Load())
	assert.Equal(t, int64(5000), readSavedChannelTS(t, db, u, serviceMattermost, "ch-flux"))

	// IgnoreCase literal and wildcard-channel regex filter; non-matching text, other user, and channel purpose pass through.
	for _, tc := range []struct {
		ev       *bridge.ChannelMessageEvent
		wantDrop bool
	}{
		{&bridge.ChannelMessageEvent{ChannelID: "ch-flux", ChannelType: "O", Sender: bot, Text: "dial tcp: I/O TIMEOUT", MessageID: "m-2", CreateAt: 5100}, true},
		{&bridge.ChannelMessageEvent{ChannelID: "ch-other", ChannelType: "O", Sender: &bridge.UserInfo{Nick: "health-bot", User: "u-health"}, Text: "ok", MessageID: "m-3", CreateAt: 5200}, true},
		{&bridge.ChannelMessageEvent{ChannelID: "ch-flux", ChannelType: "O", Sender: bot, Text: "deployment succeeded", MessageID: "m-4", CreateAt: 5300}, false},
		{&bridge.ChannelMessageEvent{ChannelID: "ch-flux", ChannelType: "O", Sender: alice, Text: "why connection is shut down?", MessageID: "m-5", CreateAt: 5400}, false},
		{&bridge.ChannelMessageEvent{ChannelID: "ch-flux", ChannelType: "O", Sender: bot, Text: "connection is shut down", Event: eventChannelPurpose, MessageID: "m-6", CreateAt: 5500}, false},
	} {
		assert.True(t, u.handleChannelMessageEvent(br, 0, tc.ev))

		out := rc.take()
		if tc.wantDrop {
			assert.Empty(t, out)
		} else {
			assert.Contains(t, out, tc.ev.Text)
		}
	}

	// Unjoined channel: resolves name only on matching user+text, never auto-joins or marks viewed, advances lastEventTime.
	br.getChanNameCalls.Store(0)
	assert.False(t, u.isFilteredChannelMessage(br, br.BridgeConfig(), &bridge.ChannelMessageEvent{
		ChannelID: "ch-never-seen", ChannelType: "O", Sender: alice, Text: "connection is shut down",
	}, "alice"))
	assert.Zero(t, br.getChanNameCalls.Load())

	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "ch-unjoined", ChannelType: "O", Sender: bot, Text: "connection is shut down", MessageID: "m-7", CreateAt: 6000,
	}))
	mustNoError(t, u.flushOutboundContext(t.Context()))
	assert.Empty(t, rc.take())
	assert.Equal(t, int32(1), br.getChanNameCalls.Load())
	assert.False(t, u.hasJoinedChannel("ch-unjoined"))
	assert.Zero(t, br.viewedCount("ch-unjoined"))
	assert.Equal(t, int64(6000), u.lastEventTime.Load())
	assert.Zero(t, readSavedChannelTS(t, db, u, serviceMattermost, "ch-unjoined"))
}

func TestMessageFilterDirectMessages(t *testing.T) {
	tomlCfg := `[mattermost]
MessageFilter = [
  { Channel = "#dm-only-channel", User = "bot", Match = "channel-rule" },
  { Channel = "*", User = "bot", Match = "dm-noise" },
]
`
	br := &filterTestBridge{replayTestBridge: replayTestBridge{protocol: serviceMattermost}}
	u, rc, _, _ := newFilterTestUser(t, tomlCfg, br)
	bot := &bridge.UserInfo{Nick: "bot", Username: "bot", User: "u-bot"}
	me := &bridge.UserInfo{Nick: testBridgeUser, User: testBridgeUser, Me: true}

	// Channel="*" filters DM and advances cursor.
	assert.True(t, u.handleDirectMessageEvent(br, 0, &bridge.DirectMessageEvent{
		ChannelID: "dm-bot", Sender: bot, Receiver: me, Text: "automated dm-noise alert", MessageID: "dm-1", CreateAt: 7000,
	}))
	mustNoError(t, u.flushOutboundContext(t.Context()))
	assert.Empty(t, rc.take())
	assert.Eventually(t, func() bool { return br.viewedCount("dm-bot") == 1 }, time.Second, 5*time.Millisecond)
	assert.Equal(t, int64(7000), u.lastEventTime.Load())

	// Channel-specific rules never filter DMs, and DM topic updates are never filtered.
	assert.True(t, u.handleDirectMessageEvent(br, 0, &bridge.DirectMessageEvent{
		ChannelID: "dm-bot", Sender: bot, Receiver: me, Text: "channel-rule in DM", MessageID: "dm-2", CreateAt: 7100,
	}))
	assert.Contains(t, rc.take(), "channel-rule in DM")

	assert.True(t, u.handleDirectMessageEvent(br, 0, &bridge.DirectMessageEvent{
		ChannelID: "dm-bot", Sender: bot, Receiver: me, Text: "\x01ACTION updated topic to: dm-noise\x01", Event: eventDMTopic, MessageID: "dm-3", CreateAt: 7200,
	}))
	assert.Contains(t, rc.take(), "updated topic to: dm-noise")
}

func TestMessageFilterReplayAndCommands(t *testing.T) {
	tomlCfg := `[mattermost]
MessageFilter = [
  { Channel = "#is-flux-notifications", User = "is-flux-bot", Match = "connection is shut down" },
  { Channel = "*", User = "dm-bot", Match = "heartbeat" },
]
`
	bot := &bridge.UserInfo{Nick: "is-flux-bot", Username: "is-flux-bot", User: "u-flux"}
	dmBot := &bridge.UserInfo{Nick: "dm-bot", Username: "dm-bot", User: "u-dm-bot"}
	me := &bridge.UserInfo{Nick: testBridgeUser, User: testBridgeUser, Me: true}
	noisyEv := &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			ChannelID: "ch-flux", ChannelType: "O", Sender: bot,
			Text: "@testalice connection is shut down", MessageID: "post123", CreateAt: 1700000000000,
		},
	}

	var replayEvents []*bridge.Event

	br := &filterTestBridge{
		replayTestBridge: replayTestBridge{
			protocol:        serviceMattermost,
			isDMChannelName: func(name string) bool { return name == "dm-bot-room" },
			getDMUser:       func(_ context.Context, _ string) *bridge.UserInfo { return dmBot },
			getReplayEvents: func(_ context.Context, _ string, _ int64) []*bridge.Event { return replayEvents },
		},
		channelNames:    map[string]string{"ch-flux": "#is-flux-notifications"},
		channelIDByName: map[string]string{"is-flux-notifications": "ch-flux"},
		posts:           []*bridge.Event{noisyEv},
		searchPosts:     []*bridge.Event{noisyEv},
		threadPosts:     []*bridge.Event{noisyEv},
	}

	u, rc, _, _ := newFilterTestUser(t, tomlCfg, br, "ch-flux")
	fluxInfo := &bridge.ChannelInfo{ID: "ch-flux", Name: "is-flux-notifications", TeamID: testBridgeTeam}

	// All-filtered replay suppresses replay header and mention/message counts.
	replayEvents = []*bridge.Event{noisyEv}
	res, ok := u.replayHistoryEvents(t.Context(), br, fluxInfo, 500, "test", true, false, 1)
	assert.True(t, ok)
	assert.Zero(t, res.messages)
	assert.Zero(t, res.directMentions)
	assert.Empty(t, rc.take())

	// Partial channel replay delivers only non-matching messages.
	replayEvents = []*bridge.Event{
		noisyEv,
		{Type: "channel_message", Data: &bridge.ChannelMessageEvent{ChannelID: "ch-flux", ChannelType: "O", Sender: bot, Text: "sync completed", MessageID: "r-2", CreateAt: 2000}},
	}
	res, ok = u.replayHistoryEvents(t.Context(), br, fluxInfo, 500, "test", true, false, 1)
	assert.True(t, ok)
	assert.Equal(t, 1, res.messages)

	out := rc.take()
	assert.Contains(t, out, "Replaying msgs since")
	assert.Contains(t, out, "sync completed")
	assert.NotContains(t, out, "connection is shut down")

	// DM replay filters Channel="*" rules.
	replayEvents = []*bridge.Event{
		{Type: "direct_message", Data: &bridge.DirectMessageEvent{ChannelID: "dm-bot-id", Sender: dmBot, Receiver: me, Text: "heartbeat ok", MessageID: "dm-r-1", CreateAt: 1000}},
		{Type: "direct_message", Data: &bridge.DirectMessageEvent{ChannelID: "dm-bot-id", Sender: dmBot, Receiver: me, Text: "important alert", MessageID: "dm-r-2", CreateAt: 2000}},
	}
	dmRes, dmOK := u.replayHistoryEvents(t.Context(), br, &bridge.ChannelInfo{ID: "dm-bot-id", Name: "dm-bot-room", DM: true}, 500, "test", true, false, 1)
	assert.True(t, dmOK)
	assert.Equal(t, 1, dmRes.messages)

	dmOut := rc.take()
	assert.Contains(t, dmOut, "important alert")
	assert.NotContains(t, dmOut, "heartbeat ok")

	// On-demand SCROLLBACK, SEARCH, and DETAILS remain unfiltered.
	svc := NewUser(nil)
	svc.UserInfo = &bridge.UserInfo{Nick: serviceMattermost, User: serviceMattermost, Host: serviceName}

	scrollback(u, svc, []string{"#is-flux-notifications", "10"}, serviceMattermost)
	assert.Contains(t, rc.take(), "connection is shut down")

	search(u, svc, []string{"connection"}, serviceMattermost)
	assert.Contains(t, rc.take(), "connection")

	details(u, svc, []string{"post123"}, serviceMattermost)
	assert.Contains(t, rc.take(), "connection is shut down")
}

func TestMessageFilterReloadAutoViewLogExcludeAndFederated(t *testing.T) {
	t.Run("reload DisableAutoView and LogExcludeUsers", func(t *testing.T) {
		tomlCfg := `[mattermost]
DisableAutoView = true
LogExcludeUsers = ["is-flux-bot"]
MessageFilter = [
  { Channel = "#is-flux-notifications", User = "is-flux-bot", Match = "connection is shut down" },
]
`
		br := &filterTestBridge{
			replayTestBridge: replayTestBridge{protocol: serviceMattermost},
			channelNames:     map[string]string{"ch-flux": "#is-flux-notifications"},
		}
		u, rc, db, cfgPath := newFilterTestUser(t, tomlCfg, br, "ch-flux")
		logBuf := setupTraceLogBuffer(t)
		bot := &bridge.UserInfo{Nick: "is-flux-bot", Username: "is-flux-bot", User: "u-flux"}

		assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID: "ch-flux", ChannelType: "O", Sender: bot, Text: "connection is shut down", MessageID: "m-1", CreateAt: 9000,
		}))
		mustNoError(t, u.flushOutboundContext(t.Context()))
		assert.Empty(t, rc.take())
		assert.Empty(t, logBuf.String())
		assert.Zero(t, br.viewedCount("ch-flux"))
		assert.Equal(t, int64(9000), readSavedChannelTS(t, db, u, serviceMattermost, "ch-flux"))

		mustNoError(t, os.WriteFile(cfgPath, []byte("[mattermost]\nMessageFilter = []\n"), 0o600))
		mustNoError(t, u.cfg.Reload())

		assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID: "ch-flux", ChannelType: "O", Sender: bot, Text: "connection is shut down", MessageID: "m-2", CreateAt: 9100,
		}))
		assert.Contains(t, rc.take(), "connection is shut down")
	})

	t.Run("Matrix MXID avoids bare localpart collision", func(t *testing.T) {
		tomlCfg := "[matrix]\nMessageFilter = [{ Channel = \"#alerts\", User = \"@bot:other.example\", Match = \"noise\" }]\n"
		br := &filterTestBridge{
			replayTestBridge: replayTestBridge{protocol: serviceMatrix},
			channelNames:     map[string]string{"!room:home.example": "#alerts"},
		}
		u, rc, _, _ := newFilterTestUser(t, tomlCfg, br, "!room:home.example")

		assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID: "!room:home.example", ChannelType: "O", MessageID: "ev-1", CreateAt: 1000, Text: "automated noise",
			Sender: &bridge.UserInfo{Nick: "bot[other.example]", Username: "bot[other.example]", User: "~bot/other.example", Ident: "bot", Host: "other.example"},
		}))
		assert.Empty(t, rc.take())

		assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID: "!room:home.example", ChannelType: "O", MessageID: "ev-2", CreateAt: 2000, Text: "automated noise",
			Sender: &bridge.UserInfo{Nick: "bot", Username: "bot", User: "~bot/home.example", Ident: "bot", Host: "home.example"},
		}))
		assert.Contains(t, rc.take(), "automated noise")
	})
}
