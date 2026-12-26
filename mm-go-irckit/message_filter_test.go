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

func readSavedChannelTS(t *testing.T, db *bolt.DB, u *User, channelID string) int64 {
	t.Helper()
	u.flushLastViewedAt()

	var saved int64

	err := db.View(func(tx *bolt.Tx) error {
		saved, _ = readSavedSinceFromBuckets(tx.Bucket(u.dbBucketNameFor(serviceMattermost)), nil, channelID)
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
	assert.Equal(t, int64(5000), readSavedChannelTS(t, db, u, "ch-flux"))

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
	filtered, _ := u.isFilteredChannelMessage(br, br.BridgeConfig(), &bridge.ChannelMessageEvent{
		ChannelID: "ch-never-seen", ChannelType: "O", Sender: alice, Text: "connection is shut down",
	}, "alice")
	assert.False(t, filtered)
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
	assert.Zero(t, readSavedChannelTS(t, db, u, "ch-unjoined"))

	// Companion FileEvent for a filtered message is also dropped (no auto-join, no delivery); non-filtered FileEvent delivers.
	assert.True(t, u.handleFileEvent(br, 0, &bridge.FileEvent{
		ChannelID: "ch-unjoined", ChannelType: "O", Sender: bot, MessageID: "m-7", CreateAt: 6000,
		Files: []*bridge.File{{Name: "noise.log", URL: "https://example.invalid/noise.log"}},
	}))
	assert.Empty(t, rc.take())
	assert.False(t, u.hasJoinedChannel("ch-unjoined"))

	assert.True(t, u.handleFileEvent(br, 0, &bridge.FileEvent{
		ChannelID: "ch-flux", ChannelType: "O", Sender: bot, MessageID: "m-unfiltered-file", CreateAt: 6100,
		Files: []*bridge.File{{Name: "report.txt", URL: "https://example.invalid/report.txt"}},
	}))
	assert.Contains(t, rc.take(), "report.txt")

	// Filtered ChannelMessageEvent with CreateAt == 0 (e.g. reaction) advances saveLastViewedAt without altering lastEventTime.
	prevLastEvent := u.lastEventTime.Load()
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "ch-flux", ChannelType: "O", Sender: bot, Text: "connection is shut down", Event: eventReaction, MessageID: "m-react", CreateAt: 0,
	}))
	mustNoError(t, u.flushOutboundContext(t.Context()))
	assert.Empty(t, rc.take())
	assert.Equal(t, prevLastEvent, u.lastEventTime.Load())
	assert.Greater(t, readSavedChannelTS(t, db, u, "ch-flux"), int64(5000))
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

	// Companion FileEvent for a filtered DM is suppressed.
	assert.True(t, u.handleFileEvent(br, 0, &bridge.FileEvent{
		ChannelID: "dm-bot", ChannelType: "D", Sender: bot, Receiver: me, MessageID: "dm-1", CreateAt: 7000,
		Files: []*bridge.File{{Name: "dm-noise.txt", URL: "https://example.invalid/dm-noise.txt"}},
	}))
	assert.Empty(t, rc.take())

	// ChannelMessageEvent with ChannelType == "D" uses DM rules (Channel="*" matches; channel-specific does not).
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "dm-bot", ChannelType: "D", Sender: bot, Text: "automated dm-noise", MessageID: "dm-ch-1", CreateAt: 7300,
	}))
	assert.Empty(t, rc.take())

	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "dm-only-channel", ChannelType: "D", Sender: bot, Text: "channel-rule via D", MessageID: "dm-ch-2", CreateAt: 7400,
	}))
	assert.Contains(t, rc.take(), "channel-rule via D")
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
		assert.Equal(t, int64(9000), readSavedChannelTS(t, db, u, "ch-flux"))

		mustNoError(t, os.WriteFile(cfgPath, []byte("[mattermost]\nMessageFilter = []\n"), 0o600))
		mustNoError(t, u.cfg.Reload())

		assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID: "ch-flux", ChannelType: "O", Sender: bot, Text: "connection is shut down", MessageID: "m-2", CreateAt: 9100,
		}))
		assert.Contains(t, rc.take(), "connection is shut down")
	})

	t.Run("federated users avoid cross-host collision", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			proto   string
			tomlCfg string
			chanID  string
			chanStr string
			match   *bridge.UserInfo
			other   *bridge.UserInfo
		}{
			{
				name:    "matrix MXID",
				proto:   serviceMatrix,
				tomlCfg: "[matrix]\nMessageFilter = [{ Channel = \"#alerts\", User = \"@bot:other.example\", Match = \"noise\" }]\n",
				chanID:  "!room:home.example",
				chanStr: "#alerts",
				match:   &bridge.UserInfo{Nick: "bot[other.example]", Username: "bot[other.example]", User: "~bot/other.example", Ident: "bot", Host: "other.example"},
				other:   &bridge.UserInfo{Nick: "bot", Username: "bot", User: "~bot/home.example", Ident: "bot", Host: "home.example"},
			},
			{
				name:    "mastodon ident@host",
				proto:   serviceMastodon,
				tomlCfg: "[mastodon]\nMessageFilter = [{ Channel = \"#mastodon\", User = \"bot@other.social\", Match = \"noise\" }]\n",
				chanID:  "mastodon",
				chanStr: "#mastodon",
				match:   &bridge.UserInfo{Nick: "bot_other", Username: "bot", User: "101", Ident: "bot", Host: "other.social"},
				other:   &bridge.UserInfo{Nick: "bot_home", Username: "bot", User: "102", Ident: "bot", Host: "home.social"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				br := &filterTestBridge{
					replayTestBridge: replayTestBridge{protocol: tc.proto},
					channelNames:     map[string]string{tc.chanID: tc.chanStr},
				}
				u, rc, _, _ := newFilterTestUser(t, tc.tomlCfg, br, tc.chanID)

				assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
					ChannelID: tc.chanID, ChannelType: "O", MessageID: "m-1", CreateAt: 1000, Text: "automated noise", Sender: tc.match,
				}))
				assert.Empty(t, rc.take())

				assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
					ChannelID: tc.chanID, ChannelType: "O", MessageID: "m-2", CreateAt: 2000, Text: "automated noise", Sender: tc.other,
				}))
				assert.Contains(t, rc.take(), "automated noise")
			})
		}
	})

	t.Run("synthetic system messages exempt and unjoined LogExcludeChannels suppresses filter debug log", func(t *testing.T) {
		tomlCfg := `[msteams]
LogExcludeChannels = ["#noisy-feed"]
MessageFilter = [
  { Channel = "#noisy-feed", User = "*", Match = "spam" },
  { Channel = "#alerts", User = "*", Match = "spam" },
]
`
		br := &filterTestBridge{
			replayTestBridge: replayTestBridge{protocol: serviceMsTeams},
			channelNames: map[string]string{
				"ch-noisy":      "#noisy-feed",
				"ch-alerts":     "#alerts",
				"ch-prefixed":   "#mainteam/alerts",
				"ch-other-team": "#otherteam/alerts",
			},
		}
		u, rc, _, _ := newFilterTestUser(t, tomlCfg, br, "ch-alerts")
		logBuf := setupTraceLogBuffer(t)

		// Unjoined channel in LogExcludeChannels suppresses Filtering debug log even when bridge lacks IsLogExcludedChannelID.
		assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID: "ch-noisy", ChannelType: "O", Sender: &bridge.UserInfo{Nick: "bot", User: "u-bot"},
			Text: "spam alert", MessageID: "m-log-1", CreateAt: 1000,
		}))
		assert.Empty(t, rc.take())
		assert.Empty(t, logBuf.String())

		// Synthetic system messages are exempt from User="*", while real users named "system" are still filtered.
		assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID: "ch-alerts", ChannelType: "O", Sender: &bridge.UserInfo{Nick: systemUser},
			Text: "channel renamed to spam", MessageID: "m-sys-1", CreateAt: 1100,
		}))
		assert.Contains(t, rc.take(), "channel renamed to spam")

		assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID: "ch-alerts", ChannelType: "O", Sender: &bridge.UserInfo{Nick: systemUser, User: "u-real-system"},
			Text: "spam from real user", MessageID: "m-sys-2", CreateAt: 1200,
		}))
		assert.Empty(t, rc.take())

		// Team-prefixed channels on replay do not match bare "#alerts" (PrefixMainTeam or secondary team).
		var keysBuf [3]string

		prefixedKeys := u.replayFilterChannelKeys(t.Context(), br, &bridge.ChannelInfo{ID: "ch-prefixed", Name: "alerts", TeamID: testBridgeTeam}, &keysBuf)
		assert.False(t, br.BridgeConfig().MatchesMessageFilter(false, prefixedKeys, []string{"bot"}, "spam"))

		otherTeamKeys := u.replayFilterChannelKeys(t.Context(), br, &bridge.ChannelInfo{ID: "ch-other-team", Name: "alerts", TeamID: "otherteam"}, &keysBuf)
		assert.False(t, br.BridgeConfig().MatchesMessageFilter(false, otherTeamKeys, []string{"bot"}, "spam"))
	})

	t.Run("ident@host fallback when UserInfo.Ident is empty", func(t *testing.T) {
		tomlCfg := `[slack]
MessageFilter = [
  { Channel = "#alerts", User = "U12345678@slack.com", Match = "noise" },
]
`
		br := &filterTestBridge{
			replayTestBridge: replayTestBridge{protocol: serviceSlack},
			channelNames:     map[string]string{"C1": "#alerts"},
		}
		u, rc, _, _ := newFilterTestUser(t, tomlCfg, br, "C1")

		// Slack leaves UserInfo.Ident empty so wire ident defaults to UserInfo.User.
		matchedSender := &bridge.UserInfo{Nick: "ci-bot", User: "U12345678", Host: "slack.com"}
		otherSender := &bridge.UserInfo{Nick: "alice", User: "U99999999", Host: "slack.com"}

		assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID: "C1", ChannelType: "O", Sender: matchedSender, Text: "automated noise", MessageID: "m-ident-1", CreateAt: 1000,
		}))
		assert.Empty(t, rc.take())

		assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID: "C1", ChannelType: "O", Sender: otherSender, Text: "automated noise", MessageID: "m-ident-2", CreateAt: 1100,
		}))
		assert.Contains(t, rc.take(), "automated noise")
	})

	t.Run("live FileEvent evaluates MessageFilter without preceding text event", func(t *testing.T) {
		tomlCfg := `[googlechat]
EnableLazyJoin = true
MessageFilter = [
  { Channel = "#alerts", User = "noisy-bot", Match = "*" },
  { Channel = "#alerts", User = "mixed-bot", Match = "noisy.log" },
  { Channel = "*", User = "dm-bot", Match = "*" },
]
`
		br := &filterTestBridge{
			replayTestBridge: replayTestBridge{protocol: serviceGoogleChat},
			channelNames:     map[string]string{"ch-alerts": "#alerts", "ch-lazy": "#alerts"},
		}
		u, rc, _, _ := newFilterTestUser(t, tomlCfg, br, "ch-alerts")

		noisyBot := &bridge.UserInfo{Nick: "noisy-bot", User: "u-noisy", Host: "chat.google.com"}
		mixedBot := &bridge.UserInfo{Nick: "mixed-bot", User: "u-mixed", Host: "chat.google.com"}
		dmBot := &bridge.UserInfo{Nick: "dm-bot", User: "u-dm-bot", Host: "chat.google.com"}

		// File-only upload in joined channel suppressed by Match="*".
		assert.True(t, u.handleFileEvent(br, 0, &bridge.FileEvent{
			ChannelID: "ch-alerts", ChannelType: "O", Sender: noisyBot, MessageID: "f-1", CreateAt: 2000,
			Files: []*bridge.File{{Name: "dump.txt", URL: "https://example.test/dump.txt", Size: 1024}},
		}))
		assert.Empty(t, rc.take())

		// File-only upload in unjoined channel is suppressed before lazy auto-join.
		assert.True(t, u.handleFileEvent(br, 0, &bridge.FileEvent{
			ChannelID: "ch-lazy", ChannelType: "O", Sender: noisyBot, MessageID: "f-2", CreateAt: 2100,
			Files: []*bridge.File{{Name: "lazy.txt", URL: "https://example.test/lazy.txt", Size: 1024}},
		}))
		assert.Empty(t, rc.take())
		assert.False(t, u.hasJoinedChannel("ch-lazy"))

		// Multi-file upload filters only matching filename and delivers remaining file.
		assert.True(t, u.handleFileEvent(br, 0, &bridge.FileEvent{
			ChannelID: "ch-alerts", ChannelType: "O", Sender: mixedBot, MessageID: "f-3", CreateAt: 2200,
			Files: []*bridge.File{
				{Name: "noisy.log", URL: "https://example.test/noisy.log", Size: 1024},
				{Name: "keep.pdf", URL: "https://example.test/keep.pdf", Size: 2048},
			},
		}))

		out := rc.take()
		assert.NotContains(t, out, "noisy.log")
		assert.Contains(t, out, "keep.pdf")

		// DM file-only upload matched by Channel="*" rule.
		assert.True(t, u.handleFileEvent(br, 0, &bridge.FileEvent{
			ChannelID: "dm-1", ChannelType: "D", Sender: dmBot, MessageID: "f-4", CreateAt: 2300,
			Files: []*bridge.File{{Name: "secret.zip", URL: "https://example.test/secret.zip", Size: 1024}},
		}))
		assert.Empty(t, rc.take())

		// Anchored regex against download text matches without IRC formatting control bytes,
		// and nil FileEvent returns cleanly without panicking.
		anchorBr := &filterTestBridge{
			replayTestBridge: replayTestBridge{protocol: serviceMatrix},
			channelNames:     map[string]string{"!r1:home.example": "#alerts"},
		}
		uAnchor, rcAnchor, _, _ := newFilterTestUser(t, `[matrix]
MessageFilter = [
  { Channel = "#alerts", User = "@bot:other.example", Match = "^\\[file: artifact\\.bin, 1 KBytes\\] \\(https://files\\.example", Regex = true },
]
`, anchorBr, "!r1:home.example")

		kept, allFiltered, resolvedChan := uAnchor.filterFileEventFiles(anchorBr, anchorBr.BridgeConfig(), nil, "bot")
		assert.Nil(t, kept)
		assert.False(t, allFiltered)
		assert.Empty(t, resolvedChan)

		assert.True(t, uAnchor.handleFileEvent(anchorBr, 0, &bridge.FileEvent{
			ChannelID: "!r1:home.example", ChannelType: "O",
			Sender:    &bridge.UserInfo{Nick: "bot[other.example]", User: "opaque-id", Ident: "bot", Host: "other.example"},
			MessageID: "f-anchor-1", CreateAt: 2400,
			Files: []*bridge.File{{Name: "artifact.bin", URL: "https://files.example/artifact.bin", Size: 1024}},
		}))
		assert.Empty(t, rcAnchor.take())
	})
}
