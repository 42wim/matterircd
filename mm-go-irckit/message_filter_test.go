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

func mustNoError(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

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

func newFilterTestUser(t *testing.T, tomlContent string, br *filterTestBridge) (*User, *recordNetConn, *bolt.DB, string) {
	t.Helper()

	u, db := newTestUserBridge(t, tomlContent, &br.replayTestBridge)
	rc := &recordNetConn{}
	u.Conn = newConn(rc)

	// Re-point cfg to a writable path if tests want to reload.
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(tomlContent), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	u.cfg = cfg
	br.cfg = cfg
	u.setBridgeLocked(br)

	if srv, ok := u.Srv.(*server); ok {
		srv.u = u
	}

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
		replayTestBridge: replayTestBridge{
			protocol: serviceMattermost,
		},
		channelNames: map[string]string{
			"ch-flux":     "#is-flux-notifications",
			"ch-unjoined": "#is-flux-notifications",
			"ch-other":    "#general",
		},
	}

	prevDelay := lastViewedMaxDelay
	lastViewedMaxDelay = time.Millisecond

	t.Cleanup(func() {
		lastViewedMaxDelay = prevDelay
	})

	u, rc, db, _ := newFilterTestUser(t, tomlCfg, br)

	// Join #is-flux-notifications (ch-flux) and #general (ch-other).
	fluxCh := u.Srv.ChannelWithName("ch-flux", "#is-flux-notifications")
	mustNoError(t, fluxCh.Join(u))

	otherCh := u.Srv.ChannelWithName("ch-other", "#general")
	mustNoError(t, otherCh.Join(u))

	_ = rc.take()

	bot := &bridge.UserInfo{Nick: "is-flux-bot", Username: "is-flux-bot", User: "u-flux"}
	alice := &bridge.UserInfo{Nick: "alice", Username: "alice", User: "u-alice"}

	// Matching message in joined channel is dropped without IRC output or msgLastRecv/seenID mutation,
	// while advancing lastViewedAt, updateLastViewed, and lastEventTime.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "ch-flux",
		ChannelType: "O",
		Sender:      bot,
		Text:        "reconcile failed: canceled while waiting for connection (Client.Timeout exceeded)",
		MessageID:   "m-filtered-1",
		CreateAt:    5000,
	}))
	mustNoError(t, u.flushOutboundContext(t.Context()))
	assert.Empty(t, rc.take())
	assert.False(t, u.hasDeliveredID("ch-flux", "m-filtered-1"))
	assert.Eventually(t, func() bool {
		return br.viewedCount("ch-flux") == 1
	}, time.Second, 5*time.Millisecond)
	assert.Equal(t, int64(5000), u.lastEventTime.Load())

	// Verify saved lastViewedAt was updated for the joined channel.
	u.flushLastViewedAt()

	var savedFlux int64

	err := db.View(func(tx *bolt.Tx) error {
		savedFlux, _ = readSavedSinceFromBuckets(tx.Bucket(u.dbBucketNameFor(serviceMattermost)), nil, "ch-flux")
		return nil
	})
	mustNoError(t, err)
	assert.Equal(t, int64(5000), savedFlux)

	// IgnoreCase literal match is also dropped.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "ch-flux",
		ChannelType: "O",
		Sender:      bot,
		Text:        "dial tcp: I/O TIMEOUT",
		MessageID:   "m-filtered-2",
		CreateAt:    5100,
	}))
	assert.Empty(t, rc.take())

	// Non-matching text from the same bot in the same channel IS delivered.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "ch-flux",
		ChannelType: "O",
		Sender:      bot,
		Text:        "deployment succeeded for prod-cluster",
		MessageID:   "m-keep-1",
		CreateAt:    5200,
	}))
	assert.Contains(t, rc.take(), "deployment succeeded for prod-cluster")

	// Matching text from a different user in the same channel IS delivered.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "ch-flux",
		ChannelType: "O",
		Sender:      alice,
		Text:        "why did we see connection is shut down?",
		MessageID:   "m-keep-2",
		CreateAt:    5300,
	}))
	assert.Contains(t, rc.take(), "why did we see connection is shut down?")

	// Channel purpose update is never filtered even if it matches a rule.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "ch-flux",
		ChannelType: "O",
		Sender:      bot,
		Text:        "updated channel purpose: connection is shut down",
		Event:       eventChannelPurpose,
		MessageID:   "m-purpose",
		CreateAt:    5400,
	}))
	assert.Contains(t, rc.take(), "updated channel purpose: connection is shut down")

	// Wildcard channel + regex rule filters in any channel.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "ch-other",
		ChannelType: "O",
		Sender:      &bridge.UserInfo{Nick: "health-bot", User: "u-health"},
		Text:        "ok",
		MessageID:   "m-health",
		CreateAt:    5500,
	}))
	assert.Empty(t, rc.take())

	// Filtered message in an UNJOINED channel must NOT auto-join, join ghost, route to &messages,
	// call UpdateLastViewed, or advance saveLastViewedAt; it only updates lastEventTime.
	br.getChanNameCalls.Store(0)
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "ch-unjoined",
		ChannelType: "O",
		Sender:      bot,
		Text:        "connection is shut down",
		MessageID:   "m-unjoined-filtered",
		CreateAt:    6000,
	}))
	mustNoError(t, u.flushOutboundContext(t.Context()))
	assert.Empty(t, rc.take())
	assert.Equal(t, int32(1), br.getChanNameCalls.Load(), "should resolve unjoined channel name only when user+text match a channel-scoped rule")
	assert.False(t, u.hasJoinedChannel("ch-unjoined"))
	assert.Equal(t, 0, br.viewedCount("ch-unjoined"))
	assert.Equal(t, int64(6000), u.lastEventTime.Load())

	u.flushLastViewedAt()

	var savedUnjoined int64

	err = db.View(func(tx *bolt.Tx) error {
		savedUnjoined, _ = readSavedSinceFromBuckets(tx.Bucket(u.dbBucketNameFor(serviceMattermost)), nil, "ch-unjoined")
		return nil
	})
	mustNoError(t, err)
	assert.Zero(t, savedUnjoined)
}

func TestMessageFilterLiveChannelSkipsNameLookupWhenUserOrTextMisses(t *testing.T) {
	tomlCfg := `[mattermost]
MessageFilter = [
  { Channel = "#is-flux-notifications", User = "is-flux-bot", Match = "connection is shut down" },
]
`

	br := &filterTestBridge{
		replayTestBridge: replayTestBridge{
			protocol: serviceMattermost,
		},
		channelNames: map[string]string{
			"ch-unknown": "#other-channel",
		},
	}

	u, rc, _, _ := newFilterTestUser(t, tomlCfg, br)
	// Restrict joining so handleChannelMessageEvent routes to &messages without syncChannelFor calling GetChannelName.
	br.cfg.Current().Mattermost.Bridge.ShowOnlyJoined = true

	br.getChanNameCalls.Store(0)

	// Different user in an unjoined channel must not trigger GetChannelName during filter check.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "ch-unknown",
		ChannelType: "O",
		Sender:      &bridge.UserInfo{Nick: "alice", User: "u-alice"},
		Text:        "connection is shut down",
		MessageID:   "m-1",
		CreateAt:    1000,
	}))

	_ = rc.take()
	// Filter pre-check did not call GetChannelName (only Channel() inside getMessageChannelUser might).
	// Verify via direct helper call that pre-check makes zero GetChannelName calls.
	br.getChanNameCalls.Store(0)
	assert.False(t, u.isFilteredChannelMessage(br, br.BridgeConfig(), &bridge.ChannelMessageEvent{
		ChannelID:   "ch-never-seen",
		ChannelType: "O",
		Sender:      &bridge.UserInfo{Nick: "alice", User: "u-alice"},
		Text:        "connection is shut down",
	}, "alice"))
	assert.Zero(t, br.getChanNameCalls.Load())
}

func TestMessageFilterDirectMessages(t *testing.T) {
	tomlCfg := `[mattermost]
MessageFilter = [
  { Channel = "#dm-only-channel", User = "bot", Match = "channel-rule" },
  { Channel = "*", User = "bot", Match = "dm-noise" },
]
`

	br := &filterTestBridge{
		replayTestBridge: replayTestBridge{
			protocol: serviceMattermost,
		},
	}

	prevDelay := lastViewedMaxDelay
	lastViewedMaxDelay = time.Millisecond

	t.Cleanup(func() {
		lastViewedMaxDelay = prevDelay
	})

	u, rc, _, _ := newFilterTestUser(t, tomlCfg, br)
	bot := &bridge.UserInfo{Nick: "bot", Username: "bot", User: "u-bot"}
	me := &bridge.UserInfo{Nick: testBridgeUser, User: testBridgeUser, Me: true}

	// Channel="*" rule filters matching DM and advances cursor.
	assert.True(t, u.handleDirectMessageEvent(br, 0, &bridge.DirectMessageEvent{
		ChannelID: "dm-bot",
		Sender:    bot,
		Receiver:  me,
		Text:      "automated dm-noise alert",
		MessageID: "dm-1",
		CreateAt:  7000,
	}))
	mustNoError(t, u.flushOutboundContext(t.Context()))
	assert.Empty(t, rc.take())
	assert.Eventually(t, func() bool {
		return br.viewedCount("dm-bot") == 1
	}, time.Second, 5*time.Millisecond)
	assert.Equal(t, int64(7000), u.lastEventTime.Load())

	// Channel-specific rule never filters a DM.
	assert.True(t, u.handleDirectMessageEvent(br, 0, &bridge.DirectMessageEvent{
		ChannelID: "dm-bot",
		Sender:    bot,
		Receiver:  me,
		Text:      "channel-rule should still arrive in DM",
		MessageID: "dm-2",
		CreateAt:  7100,
	}))
	assert.Contains(t, rc.take(), "channel-rule should still arrive in DM")

	// DM topic updates are never filtered.
	assert.True(t, u.handleDirectMessageEvent(br, 0, &bridge.DirectMessageEvent{
		ChannelID: "dm-bot",
		Sender:    bot,
		Receiver:  me,
		Text:      "\x01ACTION updated topic to: dm-noise\x01",
		Event:     eventDMTopic,
		MessageID: "dm-topic",
		CreateAt:  7200,
	}))
	assert.Contains(t, rc.take(), "updated topic to: dm-noise")
}

func TestMessageFilterReplayHistory(t *testing.T) {
	tomlCfg := `[mattermost]
MessageFilter = [
  { Channel = "#is-flux-notifications", User = "is-flux-bot", Match = "connection is shut down" },
  { Channel = "*", User = "dm-bot", Match = "heartbeat" },
]
`

	bot := &bridge.UserInfo{Nick: "is-flux-bot", Username: "is-flux-bot", User: "u-flux"}
	dmBot := &bridge.UserInfo{Nick: "dm-bot", Username: "dm-bot", User: "u-dm-bot"}
	me := &bridge.UserInfo{Nick: testBridgeUser, User: testBridgeUser, Me: true}

	t.Run("all filtered suppresses replay header and stats", func(t *testing.T) {
		br := &filterTestBridge{
			replayTestBridge: replayTestBridge{
				protocol: serviceMattermost,
				getReplayEvents: func(_ context.Context, _ string, _ int64) []*bridge.Event {
					return []*bridge.Event{
						{
							Type: "channel_message",
							Data: &bridge.ChannelMessageEvent{
								ChannelID:   "ch-flux",
								ChannelType: "O",
								Sender:      bot,
								Text:        "@testalice connection is shut down",
								MessageID:   "r-1",
								CreateAt:    1000,
							},
						},
					}
				},
			},
			channelNames: map[string]string{
				"ch-flux": "#is-flux-notifications",
			},
		}

		u, rc, _, _ := newFilterTestUser(t, tomlCfg, br)
		fluxCh := u.Srv.ChannelWithName("ch-flux", "#is-flux-notifications")
		mustNoError(t, fluxCh.Join(u))

		_ = rc.take()

		res, ok := u.replayHistoryEvents(t.Context(), br, &bridge.ChannelInfo{
			ID:     "ch-flux",
			Name:   "is-flux-notifications",
			TeamID: testBridgeTeam,
		}, 500, "test", true, false, 1)

		assert.True(t, ok)
		assert.Zero(t, res.messages)
		assert.Zero(t, res.directMentions)
		assert.Empty(t, rc.take())
	})

	t.Run("partial filtering delivers non-matching messages and filters DMs", func(t *testing.T) {
		br := &filterTestBridge{
			replayTestBridge: replayTestBridge{
				protocol: serviceMattermost,
				isDMChannelName: func(name string) bool {
					return name == "dm-bot-room"
				},
				getDMUser: func(_ context.Context, _ string) *bridge.UserInfo {
					return dmBot
				},
				getReplayEvents: func(_ context.Context, channelID string, _ int64) []*bridge.Event {
					if channelID == "dm-bot-id" {
						return []*bridge.Event{
							{
								Type: "direct_message",
								Data: &bridge.DirectMessageEvent{
									ChannelID: "dm-bot-id",
									Sender:    dmBot,
									Receiver:  me,
									Text:      "heartbeat ok",
									MessageID: "dm-r-1",
									CreateAt:  1000,
								},
							},
							{
								Type: "direct_message",
								Data: &bridge.DirectMessageEvent{
									ChannelID: "dm-bot-id",
									Sender:    dmBot,
									Receiver:  me,
									Text:      "important alert",
									MessageID: "dm-r-2",
									CreateAt:  2000,
								},
							},
						}
					}

					return []*bridge.Event{
						{
							Type: "channel_message",
							Data: &bridge.ChannelMessageEvent{
								ChannelID:   "ch-flux",
								ChannelType: "O",
								Sender:      bot,
								Text:        "connection is shut down",
								MessageID:   "r-drop",
								CreateAt:    1000,
							},
						},
						{
							Type: "channel_message",
							Data: &bridge.ChannelMessageEvent{
								ChannelID:   "ch-flux",
								ChannelType: "O",
								Sender:      bot,
								Text:        "sync completed",
								MessageID:   "r-keep",
								CreateAt:    2000,
							},
						},
					}
				},
			},
			channelNames: map[string]string{
				"ch-flux": "#is-flux-notifications",
			},
		}

		u, rc, _, _ := newFilterTestUser(t, tomlCfg, br)
		fluxCh := u.Srv.ChannelWithName("ch-flux", "#is-flux-notifications")
		mustNoError(t, fluxCh.Join(u))

		_ = rc.take()

		res, ok := u.replayHistoryEvents(t.Context(), br, &bridge.ChannelInfo{
			ID:     "ch-flux",
			Name:   "is-flux-notifications",
			TeamID: testBridgeTeam,
		}, 500, "test", true, false, 1)

		assert.True(t, ok)
		assert.Equal(t, 1, res.messages)

		out := rc.take()
		assert.Contains(t, out, "Replaying msgs since")
		assert.Contains(t, out, "sync completed")
		assert.NotContains(t, out, "connection is shut down")

		dmRes, dmOK := u.replayHistoryEvents(t.Context(), br, &bridge.ChannelInfo{
			ID:   "dm-bot-id",
			Name: "dm-bot-room",
			DM:   true,
		}, 500, "test", true, false, 1)

		assert.True(t, dmOK)
		assert.Equal(t, 1, dmRes.messages)

		dmOut := rc.take()
		assert.Contains(t, dmOut, "important alert")
		assert.NotContains(t, dmOut, "heartbeat ok")
	})
}

func TestMessageFilterOnDemandCommandsUnfiltered(t *testing.T) {
	tomlCfg := `[mattermost]
MessageFilter = [
  { Channel = "#is-flux-notifications", User = "is-flux-bot", Match = "connection is shut down" },
]
`

	bot := &bridge.UserInfo{Nick: "is-flux-bot", Username: "is-flux-bot", User: "u-flux"}
	noisyEv := &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			ChannelID:   "ch-flux",
			ChannelType: "O",
			Sender:      bot,
			Text:        "connection is shut down",
			MessageID:   "post123",
			CreateAt:    1700000000000,
		},
	}

	br := &filterTestBridge{
		replayTestBridge: replayTestBridge{
			protocol: serviceMattermost,
		},
		channelNames: map[string]string{
			"ch-flux": "#is-flux-notifications",
		},
		channelIDByName: map[string]string{
			"is-flux-notifications": "ch-flux",
		},
		posts:       []*bridge.Event{noisyEv},
		searchPosts: []*bridge.Event{noisyEv},
		threadPosts: []*bridge.Event{noisyEv},
	}

	u, rc, _, _ := newFilterTestUser(t, tomlCfg, br)
	fluxCh := u.Srv.ChannelWithName("ch-flux", "#is-flux-notifications")
	mustNoError(t, fluxCh.Join(u))

	svc := NewUser(nil)
	svc.UserInfo = &bridge.UserInfo{
		Nick: serviceMattermost,
		User: serviceMattermost,
		Host: serviceName,
	}

	_ = rc.take()

	scrollback(u, svc, []string{"#is-flux-notifications", "10"}, serviceMattermost)
	assert.Contains(t, rc.take(), "connection is shut down")

	search(u, svc, []string{"connection"}, serviceMattermost)
	assert.Contains(t, rc.take(), "connection")

	details(u, svc, []string{"post123"}, serviceMattermost)
	assert.Contains(t, rc.take(), "connection is shut down")
}

func TestMessageFilterLiveReloadAndLogExcludeInteraction(t *testing.T) {
	initialCfg := `[mattermost]
LogExcludeUsers = ["is-flux-bot"]
MessageFilter = [
  { Channel = "#is-flux-notifications", User = "is-flux-bot", Match = "connection is shut down" },
]
`

	br := &filterTestBridge{
		replayTestBridge: replayTestBridge{
			protocol: serviceMattermost,
		},
		channelNames: map[string]string{
			"ch-flux": "#is-flux-notifications",
		},
	}

	u, rc, _, cfgPath := newFilterTestUser(t, initialCfg, br)
	fluxCh := u.Srv.ChannelWithName("ch-flux", "#is-flux-notifications")
	mustNoError(t, fluxCh.Join(u))

	_ = rc.take()

	logBuf := setupTraceLogBuffer(t)
	bot := &bridge.UserInfo{Nick: "is-flux-bot", Username: "is-flux-bot", User: "u-flux"}

	// Filtered + log-excluded emits neither IRC output nor debug log.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "ch-flux",
		ChannelType: "O",
		Sender:      bot,
		Text:        "connection is shut down",
		MessageID:   "m-1",
		CreateAt:    1000,
	}))
	assert.Empty(t, rc.take())
	assert.Empty(t, logBuf.String())

	// Reload config to remove the filter; subsequent matching messages are delivered.
	err := os.WriteFile(cfgPath, []byte("[mattermost]\nMessageFilter = []\n"), 0o600)
	mustNoError(t, err)
	mustNoError(t, u.cfg.Reload())

	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "ch-flux",
		ChannelType: "O",
		Sender:      bot,
		Text:        "connection is shut down",
		MessageID:   "m-2",
		CreateAt:    2000,
	}))
	assert.Contains(t, rc.take(), "connection is shut down")
}

func TestMessageFilterDisableAutoViewAndFederatedUsers(t *testing.T) {
	t.Run("DisableAutoView skips UpdateLastViewed on filtered messages", func(t *testing.T) {
		tomlCfg := `[mattermost]
DisableAutoView = true
MessageFilter = [
  { Channel = "#is-flux-notifications", User = "is-flux-bot", Match = "timeout" },
]
`
		br := &filterTestBridge{
			replayTestBridge: replayTestBridge{
				protocol: serviceMattermost,
			},
			channelNames: map[string]string{
				"ch-flux": "#is-flux-notifications",
			},
		}

		prevDelay := lastViewedMaxDelay
		lastViewedMaxDelay = time.Millisecond

		t.Cleanup(func() {
			lastViewedMaxDelay = prevDelay
		})

		u, rc, db, _ := newFilterTestUser(t, tomlCfg, br)
		fluxCh := u.Srv.ChannelWithName("ch-flux", "#is-flux-notifications")
		mustNoError(t, fluxCh.Join(u))

		_ = rc.take()

		assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID:   "ch-flux",
			ChannelType: "O",
			Sender:      &bridge.UserInfo{Nick: "is-flux-bot", User: "u-flux"},
			Text:        "request timeout",
			MessageID:   "m-1",
			CreateAt:    9000,
		}))
		mustNoError(t, u.flushOutboundContext(t.Context()))
		assert.Empty(t, rc.take())
		assert.Equal(t, 0, br.viewedCount("ch-flux"))

		u.flushLastViewedAt()

		var saved int64

		err := db.View(func(tx *bolt.Tx) error {
			saved, _ = readSavedSinceFromBuckets(tx.Bucket(u.dbBucketNameFor(serviceMattermost)), nil, "ch-flux")
			return nil
		})
		mustNoError(t, err)
		assert.Equal(t, int64(9000), saved)
	})

	t.Run("Matrix MXID matching avoids bare localpart collision", func(t *testing.T) {
		tomlCfg := `[matrix]
MessageFilter = [
  { Channel = "#alerts", User = "@bot:other.example", Match = "noise" },
]
`
		br := &filterTestBridge{
			replayTestBridge: replayTestBridge{
				protocol: serviceMatrix,
			},
			channelNames: map[string]string{
				"!room:home.example": "#alerts",
			},
		}

		u, rc, _, _ := newFilterTestUser(t, tomlCfg, br)
		ch := u.Srv.ChannelWithName("!room:home.example", "#alerts")
		mustNoError(t, ch.Join(u))

		_ = rc.take()

		// Exact Matrix MXID matches and is filtered.
		assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID:   "!room:home.example",
			ChannelType: "O",
			Sender: &bridge.UserInfo{
				Nick:     "bot[other.example]",
				Username: "bot[other.example]",
				User:     "~bot/other.example",
				Ident:    "bot",
				Host:     "other.example",
			},
			Text:      "automated noise",
			MessageID: "ev-1",
			CreateAt:  1000,
		}))
		assert.Empty(t, rc.take())

		// Different homeserver user with same localpart is NOT filtered.
		assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID:   "!room:home.example",
			ChannelType: "O",
			Sender: &bridge.UserInfo{
				Nick:     "bot",
				Username: "bot",
				User:     "~bot/home.example",
				Ident:    "bot",
				Host:     "home.example",
			},
			Text:      "automated noise",
			MessageID: "ev-2",
			CreateAt:  2000,
		}))
		assert.Contains(t, rc.take(), "automated noise")
	})
}
