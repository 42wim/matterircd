package irckit

import (
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/sorcix/irc"
	"github.com/stretchr/testify/assert"
)

type profStatsTestBridge struct {
	*replayTestBridge

	userCount int
}

func (b *profStatsTestBridge) GetUserCount() int {
	return b.userCount
}

func TestProfilingStatsCountersAndLiveSnapshot(t *testing.T) {
	resetProfilingStats()
	t.Cleanup(resetProfilingStats)

	srv := ServerConfig{Name: "test"}.Server()
	u := NewUserBridge(nopNetConn{}, srv, nil, nil)
	u.Nick = "me"
	u.User = "u-me"
	br := &profStatsTestBridge{
		replayTestBridge: &replayTestBridge{protocol: "mattermost"},
		userCount:        42,
	}

	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br)
	u.eventLoopMutex.Unlock()

	registerProfSession(u)
	t.Cleanup(func() { unregisterProfSession(u) })

	// Populate live entity state across channels, ghost users, and internal maps.
	ch := srv.ChannelWithName("ch1", "#general")
	_ = ch.Join(u)

	ghost := NewUser(nil)
	ghost.UserInfo = &bridge.UserInfo{Nick: "alice", User: "u-alice", Ghost: true}
	srv.Add(ghost)

	u.shortIDMu.Lock()
	u.shortIDs["ch1"] = &channelShortIDs{
		entries: map[string]shortIDEntry{
			"msg1": {seenAt: 1},
			"msg2": {seenAt: 2},
		},
	}
	u.shortIDMu.Unlock()

	u.pendingReplayMu.Lock()
	u.replayGates["ch1"] = &replayGate{}
	u.pendingReplayMu.Unlock()

	u.msgLastMutex.Lock()
	u.msgLast["ch1"] = [2]string{"msg1", ""}
	u.msgLastMutex.Unlock()

	u.dmTopicMu.Lock()
	u.dmTopicPushed["dm1"] = "topic"
	u.dmTopicMu.Unlock()

	// Exercise all inbound event categories, drops, IRC I/O, sync, reconnect, and BoltDB flushes.
	u.recordBridgeEvent(br, &bridge.Event{Data: &bridge.ChannelMessageEvent{}})
	u.recordBridgeEvent(br, &bridge.Event{Data: &bridge.DirectMessageEvent{}})
	u.recordBridgeEvent(br, &bridge.Event{Data: &bridge.FileEvent{}})
	u.recordBridgeEvent(br, &bridge.Event{Data: &bridge.ReactionAddEvent{}})
	u.recordBridgeEvent(br, &bridge.Event{Data: &bridge.ReactionRemoveEvent{}})
	u.recordBridgeEvent(br, &bridge.Event{Data: &bridge.TypingEvent{}})
	u.recordBridgeEvent(br, &bridge.Event{Data: &bridge.StatusChangeEvent{}})
	u.recordBridgeEvent(br, &bridge.Event{Data: &bridge.UserUpdateEvent{}})
	u.recordBridgeEvent(br, &bridge.Event{Data: &bridge.ChannelTopicEvent{}})
	u.recordBridgeEvent(br, &bridge.Event{Data: &bridge.ChannelAddEvent{}})
	u.recordBridgeEventShed(br)
	u.recordBridgeEventDeduped(br)

	u.recordIRCLineSent(irc.PRIVMSG)
	u.recordIRCLineSent(irc.NOTICE)
	u.recordIRCLineSent(irc.PONG)
	u.recordIRCCommand(irc.PRIVMSG)
	u.recordIRCCommand(irc.WHOIS)
	u.recordIRCCommand(irc.PING)

	recordWriteQueueDepth(12)
	recordWriteQueueDepth(7)
	recordWriteQueueDepth(25)
	recordWriteQueueDrop()
	recordCmdQueueDepth(4)
	recordCmdQueueDepth(9)
	recordCmdQueueDrop()

	recordBoltLastViewedFlush(nil)
	recordBoltLastEventFlush(nil)
	recordBoltShortIDFlush(nil)
	recordBoltRepliedThreadsFlush(errors.New("disk full"))

	u.recordLoginDuration(1250 * time.Millisecond)

	var st syncStats

	st.totalChannels = 10
	st.totalDMs = 5
	st.syncedChannels.Store(6)
	st.syncedDMs.Store(2)

	u.recordChannelSync(br, &st, 850*time.Millisecond, 14)
	u.recordUsersLoadDuration(br, 2100*time.Millisecond)

	reconnAt := time.Now().Truncate(time.Second)
	u.recordBridgeReconnect(reconnAt, 13*time.Second, false)
	u.recordBridgeReconnect(reconnAt, 500*time.Millisecond, true)
	RecordProfilingScrape()

	snap := CollectProfilingSnapshot()

	assert.Positive(t, snap.PID)
	assert.False(t, snap.StartedAt.IsZero())
	assert.Equal(t, int64(1), snap.PprofScrapes)
	assert.Positive(t, snap.Runtime.Goroutines)
	assert.Positive(t, snap.Runtime.HeapLiveBytes)
	assert.Positive(t, snap.Runtime.AllocBytesTotal)

	if runtime.GOOS == "linux" {
		assert.Positive(t, snap.Runtime.RSSBytes)
		assert.Positive(t, snap.Runtime.OpenFDs)
	}

	assert.Equal(t, int64(2), snap.IRC.LinesSent)
	assert.Equal(t, int64(2), snap.IRC.CommandsIn)
	assert.Equal(t, int64(1), snap.IRC.PrivmsgsIn)
	assert.Equal(t, int64(1), snap.IRC.Keepalives)
	assert.Equal(t, int64(25), snap.IRC.WriteQueuePeak)
	assert.Equal(t, int64(1), snap.IRC.WriteQueueDrops)
	assert.Equal(t, int64(9), snap.IRC.CmdQueuePeak)
	assert.Equal(t, int64(1), snap.IRC.CmdQueueDrops)

	assert.Equal(t, int64(1), snap.BoltDB.LastViewedFlushes)
	assert.Equal(t, int64(1), snap.BoltDB.LastEventFlushes)
	assert.Equal(t, int64(1), snap.BoltDB.ShortIDFlushes)
	assert.Equal(t, int64(1), snap.BoltDB.RepliedThreadsFlushes)
	assert.Equal(t, int64(1), snap.BoltDB.Errors)

	mm, ok := snap.Bridges["mattermost"]
	if !ok {
		t.Fatal("expected mattermost bridge stats")
	}

	assert.Equal(t, 1, mm.Sessions)
	assert.Equal(t, int64(10), mm.Events.Total)
	assert.Equal(t, int64(2), mm.Events.Messages)
	assert.Equal(t, int64(14), mm.Events.Replayed)
	assert.Equal(t, int64(1), mm.Events.Files)
	assert.Equal(t, int64(2), mm.Events.Reactions)
	assert.Equal(t, int64(1), mm.Events.Typing)
	assert.Equal(t, int64(1), mm.Events.Status)
	assert.Equal(t, int64(1), mm.Events.UserUpdates)
	assert.Equal(t, int64(2), mm.Events.ChannelEvents)
	assert.Equal(t, int64(1), mm.Events.Shed)
	assert.Equal(t, int64(1), mm.Events.Deduped)
	assert.Equal(t, int64(2), mm.IRCLinesSent)
	assert.Equal(t, int64(2), mm.IRCCommandsIn)
	assert.Equal(t, int64(1), mm.IRCPrivmsgsIn)
	assert.Equal(t, int64(2), mm.Reconnects)
	assert.Equal(t, int64(1), mm.RoutineReconnects)
	assert.Equal(t, int64(13500), mm.ReconnectDownMs)
	assert.Equal(t, int64(500), mm.LastReconnectDownMs)

	if mm.LastReconnect == nil {
		t.Fatal("expected LastReconnect to be set")
	}

	assert.Equal(t, reconnAt.UnixNano(), mm.LastReconnect.UnixNano())

	if mm.LastSync == nil {
		t.Fatal("expected LastSync to be set")
	}

	assert.Equal(t, int64(1250), mm.LastSync.LoginMs)
	assert.Equal(t, int64(850), mm.LastSync.SyncMs)
	assert.Equal(t, int64(1), mm.LastSync.SyncCount)
	assert.Equal(t, int64(2100), mm.LastSync.UsersLoadMs)
	assert.Equal(t, 15, mm.LastSync.ChannelsTotal)
	assert.Equal(t, 8, mm.LastSync.ChannelsSynced)
	assert.Equal(t, int64(14), mm.LastSync.MsgsReplayed)

	assert.Equal(t, 1, mm.Live.JoinedChannels)
	assert.Equal(t, 1, mm.Live.Channels)
	assert.GreaterOrEqual(t, mm.Live.GhostUsers, 1)
	assert.Equal(t, 42, mm.Live.BridgeUsers)
	assert.Equal(t, 2, mm.Live.ShortIDs)
	assert.Equal(t, 1, mm.Live.ReplayGates)
	assert.Equal(t, 1, mm.Live.MsgLast)
	assert.Equal(t, 1, mm.Live.DMTopics)
}

func TestProfilingStatsConcurrentCollectAndUpdate(t *testing.T) {
	resetProfilingStats()
	t.Cleanup(resetProfilingStats)

	srv := ServerConfig{Name: "race"}.Server()
	u := NewUserBridge(nopNetConn{}, srv, nil, nil)
	br := &profStatsTestBridge{
		replayTestBridge: &replayTestBridge{protocol: "matrix"},
		userCount:        5,
	}

	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br)
	u.eventLoopMutex.Unlock()

	registerProfSession(u)
	t.Cleanup(func() { unregisterProfSession(u) })

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			for range 100 {
				u.recordBridgeEvent(br, &bridge.Event{Data: &bridge.ChannelMessageEvent{}})
				u.recordIRCLineSent(irc.PRIVMSG)
				u.recordIRCCommand(irc.PRIVMSG)
				recordWriteQueueDepth(16)
				recordCmdQueueDepth(3)
			}
		})
	}

	wg.Go(func() {
		for range 50 {
			_ = CollectProfilingSnapshot()
		}
	})

	wg.Wait()

	snap := CollectProfilingSnapshot()
	assert.Equal(t, int64(400), snap.Bridges["matrix"].Events.Messages)
	assert.Equal(t, int64(400), snap.IRC.LinesSent)
}

func TestFormatProfilingSummary(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	t1 := t0.Add(30 * time.Minute)

	prev := ProfilingSnapshot{
		Timestamp:     t0,
		UptimeSeconds: 3600,
		Runtime: RuntimeStatsSnapshot{
			Goroutines:      150,
			HeapLiveBytes:   20 * 1024 * 1024,
			AllocBytesTotal: 100 * 1024 * 1024,
			GCCycles:        40,
			RSSBytes:        100 * 1024 * 1024,
			OpenFDs:         40,
		},
		Clients: 2,
		IRC: IRCStatsSnapshot{
			LinesSent:  100,
			CommandsIn: 20,
		},
		BoltDB: BoltDBStatsSnapshot{
			LastViewedFlushes: 10,
		},
		Bridges: map[string]BridgeStatsSnapshot{
			"mattermost": {
				Sessions: 1,
				Events: EventCountsSnapshot{
					Total:    100,
					Messages: 10,
					Typing:   50,
					Status:   40,
				},
				IRCLinesSent:  50,
				IRCCommandsIn: 5,
				Live:          LiveStateSnapshot{BridgeUsers: 1736, Channels: 481},
			},
			"slack": {
				Sessions: 1,
				Live:     LiveStateSnapshot{BridgeUsers: 5, Channels: 8},
			},
			"signal": {
				Sessions: 0,
			},
		},
	}

	cur := ProfilingSnapshot{
		Timestamp:     t1,
		UptimeSeconds: 5400,
		Runtime: RuntimeStatsSnapshot{
			Goroutines:      152,
			HeapLiveBytes:   22 * 1024 * 1024,
			AllocBytesTotal: 108 * 1024 * 1024,
			GCCycles:        52,
			RSSBytes:        99 * 1024 * 1024,
			OpenFDs:         42,
		},
		Clients: 2,
		IRC: IRCStatsSnapshot{
			LinesSent:       144,
			CommandsIn:      26,
			WriteQueueDrops: 1,
			CmdQueueDrops:   2,
		},
		BoltDB: BoltDBStatsSnapshot{
			LastViewedFlushes: 15,
			ShortIDFlushes:    4,
			Errors:            1,
		},
		Bridges: map[string]BridgeStatsSnapshot{
			"mattermost": {
				Sessions: 1,
				Events: EventCountsSnapshot{
					Total:    135,
					Messages: 18,
					Replayed: 3,
					Typing:   65,
					Status:   52,
					Shed:     1,
					Deduped:  2,
				},
				IRCLinesSent:  94,
				IRCCommandsIn: 11,
				Reconnects:    1,
				Live:          LiveStateSnapshot{BridgeUsers: 1736, Channels: 481},
			},
			"slack": {
				Sessions: 1,
				Live:     LiveStateSnapshot{BridgeUsers: 5, Channels: 8},
			},
			"signal": {
				Sessions: 0,
			},
		},
	}

	out := FormatProfilingSummary(prev, cur)

	assert.Contains(t, out, "profiling summary (last 30m | uptime 1h30m): goroutines=152 (+2) heap=22.0MB (+2.0MB) rss=99.0MB (-1.0MB) alloc=+8.0MB gc=+12 fds=42 clients=2 irc_tx=+44 irc_rx=+6 boltdb=+9 tx_drops=+1 cmd_drops=+2 boltdb_err=+1")
	assert.Contains(t, out, "  mattermost: events=+35 (msg=+8, typing=+15, status=+12, shed=+1, dedup=+2) replay=+3 irc_tx=+44 irc_rx=+6 reconn=+1 users=1736 ch=481")
	assert.Contains(t, out, "  slack: idle (users=5 ch=8)")
	assert.NotContains(t, out, "signal:")
}

func TestProfilingStatsProtocolSwitchAttribution(t *testing.T) {
	resetProfilingStats()
	t.Cleanup(resetProfilingStats)

	srv := ServerConfig{Name: "switch"}.Server()
	u := NewUserBridge(nopNetConn{}, srv, nil, nil)
	mmBr := &profStatsTestBridge{replayTestBridge: &replayTestBridge{protocol: "mattermost"}}
	slackBr := &profStatsTestBridge{replayTestBridge: &replayTestBridge{protocol: "slack"}}

	u.eventLoopMutex.Lock()
	u.setBridgeLocked(mmBr)
	u.setBridgeLocked(slackBr)
	u.eventLoopMutex.Unlock()

	// Trailing callbacks holding the old mattermost bridge must not credit slack.
	u.recordBridgeEvent(mmBr, &bridge.Event{Data: &bridge.ChannelMessageEvent{}})
	u.recordUsersLoadDuration(mmBr, 450*time.Millisecond)
	u.recordBridgeEvent(slackBr, &bridge.Event{Data: &bridge.TypingEvent{}})

	snap := CollectProfilingSnapshot()
	assert.Equal(t, int64(1), snap.Bridges["mattermost"].Events.Messages)
	assert.Equal(t, int64(450), snap.Bridges["mattermost"].LastSync.UsersLoadMs)
	assert.Equal(t, int64(0), snap.Bridges["slack"].Events.Messages)
	assert.Equal(t, int64(1), snap.Bridges["slack"].Events.Typing)
	assert.Nil(t, snap.Bridges["slack"].LastSync)
}

func TestProfilingStatsUptimeUsesWallClock(t *testing.T) {
	fresh := newGlobalProfStats()
	assert.NotContains(t, fresh.startTime.String(), "m=", "startTime must strip monotonic clock so suspend time is included")

	prevStart := profStats.startTime

	t.Cleanup(func() {
		profStats.startTime = prevStart
	})

	// Simulate a process that started 3h32m ago in wall-clock time (e.g. across a 2h32m suspend)
	// while monotonic uptime would still only reflect ~1h.
	profStats.startTime = time.Now().UTC().Add(-(3*time.Hour + 32*time.Minute))

	snap := CollectProfilingSnapshot()
	wallElapsed := snap.Timestamp.Sub(snap.StartedAt).Seconds()

	assert.InDelta(t, wallElapsed, snap.UptimeSeconds, 0.01)
	assert.GreaterOrEqual(t, snap.UptimeSeconds, (3*time.Hour + 31*time.Minute).Seconds())

	// Backward wall-clock jumps must clamp UptimeSeconds to 0 instead of reporting negative uptime.
	profStats.startTime = time.Now().UTC().Add(10 * time.Minute)
	snapFuture := CollectProfilingSnapshot()
	assert.Zero(t, snapFuture.UptimeSeconds)
}

type apiStatsTestBridge struct {
	*profStatsTestBridge

	mu    sync.Mutex
	stats bridge.APIStats
}

func (b *apiStatsTestBridge) GetAPIStats() bridge.APIStats {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.stats
}

func (b *apiStatsTestBridge) setAPIStats(st bridge.APIStats) {
	b.mu.Lock()
	b.stats = st
	b.mu.Unlock()
}

func TestProfilingStatsAPIStatsAndDetachHandoff(t *testing.T) {
	resetProfilingStats()
	t.Cleanup(resetProfilingStats)

	srv := ServerConfig{Name: "api-test"}.Server()
	u := NewUserBridge(nopNetConn{}, srv, nil, nil)
	br1 := &apiStatsTestBridge{
		profStatsTestBridge: &profStatsTestBridge{
			replayTestBridge: &replayTestBridge{protocol: "mastodon"},
		},
		stats: bridge.APIStats{Calls: 5, Errors: 1, RateLimits: 0, TotalMs: 420},
	}

	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br1)
	u.eventLoopMutex.Unlock()

	registerProfSession(u)

	snap1 := CollectProfilingSnapshot()
	if snap1.Bridges["mastodon"].API == nil {
		t.Fatal("expected mastodon API stats snapshot")
	}

	assert.Equal(t, APIStatsSnapshot{Calls: 5, Errors: 1, TotalMs: 420}, *snap1.Bridges["mastodon"].API)

	// Detaching br1 and calling unregisterProfSession must preserve its counters
	// exactly once without double-counting.
	br1.setAPIStats(bridge.APIStats{Calls: 8, Errors: 2, RateLimits: 1, TotalMs: 950})

	u.eventLoopMutex.Lock()
	u.setBridgeLocked(nil)
	u.eventLoopMutex.Unlock()

	unregisterProfSession(u)

	snapClosed := CollectProfilingSnapshot()
	if snapClosed.Bridges["mastodon"].API == nil {
		t.Fatal("expected closed mastodon API stats to persist")
	}

	assert.Equal(t, APIStatsSnapshot{Calls: 8, Errors: 2, RateLimits: 1, TotalMs: 950}, *snapClosed.Bridges["mastodon"].API)

	// Re-logging in with a fresh bridge accumulates monotonically on top of closed totals.
	u2 := NewUserBridge(nopNetConn{}, srv, nil, nil)
	br2 := &apiStatsTestBridge{
		profStatsTestBridge: &profStatsTestBridge{
			replayTestBridge: &replayTestBridge{protocol: "mastodon"},
		},
		stats: bridge.APIStats{Calls: 3, TotalMs: 250},
	}

	u2.eventLoopMutex.Lock()
	u2.setBridgeLocked(br2)
	u2.eventLoopMutex.Unlock()

	registerProfSession(u2)
	t.Cleanup(func() { unregisterProfSession(u2) })

	snapReopen := CollectProfilingSnapshot()
	assert.Equal(t, APIStatsSnapshot{Calls: 11, Errors: 2, RateLimits: 1, TotalMs: 1200}, *snapReopen.Bridges["mastodon"].API)
}

func TestFormatProfilingSummaryReconnectContextAPIAndPprof(t *testing.T) {
	t0 := time.Date(2026, 12, 31, 19, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)

	prev := ProfilingSnapshot{
		Timestamp:     t0,
		UptimeSeconds: 3600,
		PprofScrapes:  2,
		Clients:       3,
		Bridges: map[string]BridgeStatsSnapshot{
			"signal": {
				Sessions: 1,
				LastSync: &SyncStatsSnapshot{SyncMs: 15, SyncCount: 1},
				Live:     LiveStateSnapshot{BridgeUsers: 43, Channels: 4},
			},
			"mastodon": {
				Sessions: 1,
				API:      &APIStatsSnapshot{Calls: 10, Errors: 1, TotalMs: 1000},
				Live:     LiveStateSnapshot{BridgeUsers: 0, Channels: 3},
			},
			"mattermost": {
				Sessions: 1,
				LastSync: &SyncStatsSnapshot{SyncMs: 9120, SyncCount: 1},
				Live:     LiveStateSnapshot{BridgeUsers: 1731, Channels: 121},
			},
		},
	}

	cur := ProfilingSnapshot{
		Timestamp:     t1,
		UptimeSeconds: 7200,
		PprofScrapes:  9,
		Clients:       3,
		Bridges: map[string]BridgeStatsSnapshot{
			"signal": {
				Sessions:            1,
				Reconnects:          1,
				ReconnectDownMs:     13000,
				LastReconnectDownMs: 13000,
				LastSync:            &SyncStatsSnapshot{SyncMs: 20, SyncCount: 2},
				API:                 &APIStatsSnapshot{Calls: 4, Errors: 1, RateLimits: 1, TotalMs: 3800},
				Live:                LiveStateSnapshot{BridgeUsers: 43, Channels: 4},
			},
			"mastodon": {
				Sessions: 1,
				API:      &APIStatsSnapshot{Calls: 15, Errors: 1, TotalMs: 1450},
				Live:     LiveStateSnapshot{BridgeUsers: 0, Channels: 3},
			},
			"mattermost": {
				Sessions:            1,
				Reconnects:          1,
				ReconnectDownMs:     12000,
				LastReconnectDownMs: 12000,
				// SyncCount unchanged: must not display stale initial login sync time.
				LastSync: &SyncStatsSnapshot{SyncMs: 9120, SyncCount: 1},
				Live:     LiveStateSnapshot{BridgeUsers: 1731, Channels: 121},
			},
		},
	}

	out := FormatProfilingSummary(prev, cur)

	assert.Contains(t, out, "pprof=+7")
	assert.Contains(t, out, "  signal: events=+0 irc_tx=+0 irc_rx=+0 reconn=+1 (down=13s, sync=20ms) api=+4 (3.8s) err=+1 429=+1 users=43 ch=4")
	// API-only activity must surface instead of hiding behind "idle".
	assert.Contains(t, out, "  mastodon: events=+0 irc_tx=+0 irc_rx=+0 api=+5 (450ms) users=0 ch=3")
	assert.Contains(t, out, "  mattermost: events=+0 irc_tx=+0 irc_rx=+0 reconn=+1 (down=12s) users=1731 ch=121")
	assert.NotContains(t, out, "9.1s")

	assert.Equal(t, "0ms", formatProfDurationMs(-5))
	assert.Equal(t, "20ms", formatProfDurationMs(20))
	assert.Equal(t, "1s", formatProfDurationMs(1000))
	assert.Equal(t, "1.3s", formatProfDurationMs(1250))
	assert.Equal(t, "2s", formatProfDurationMs(1990))
	assert.Equal(t, "13s", formatProfDurationMs(13000))
	assert.Equal(t, "1m", formatProfDurationMs(59950))
	assert.Equal(t, "2m5s", formatProfDurationMs(125000))
	assert.Equal(t, "1h", formatProfDurationMs(3600000))

	// Legacy snapshots with SyncCount == 0 on both prev and cur must not re-display stale sync=.
	legacyPrev := BridgeStatsSnapshot{
		Sessions: 1,
		LastSync: &SyncStatsSnapshot{SyncMs: 5000},
	}
	legacyCur := BridgeStatsSnapshot{
		Sessions:            1,
		Reconnects:          1,
		ReconnectDownMs:     4000,
		LastReconnectDownMs: 4000,
		LastSync:            &SyncStatsSnapshot{SyncMs: 5000},
	}
	assert.Equal(t, " reconn=+1 (down=4s)", formatReconnectDelta(legacyPrev, legacyCur, 1))

	routineCur := BridgeStatsSnapshot{
		Sessions:            1,
		Reconnects:          2,
		RoutineReconnects:   1,
		ReconnectDownMs:     4500,
		LastReconnectDownMs: 500,
	}
	assert.Equal(t, " reconn=+2 (routine=1, down=4.5s)", formatReconnectDelta(BridgeStatsSnapshot{Sessions: 1}, routineCur, 2))
}

func TestProfilingStatsConcurrentDetachAndCollectMonotonicAPI(t *testing.T) {
	resetProfilingStats()
	t.Cleanup(resetProfilingStats)

	srv := ServerConfig{Name: "detach-race"}.Server()
	done := make(chan struct{})

	var wg sync.WaitGroup

	// Continuously collect snapshots while sessions attach, mutate API stats,
	// reconnect, and unregister; observed cumulative API calls must never drop.
	wg.Go(func() {
		var maxSeen int64

		for {
			select {
			case <-done:
				return
			default:
				snap := CollectProfilingSnapshot()
				if api := snap.Bridges["mastodon"].API; api != nil {
					if api.Calls < maxSeen {
						t.Errorf("mastodon API.Calls regressed from %d to %d during concurrent detach", maxSeen, api.Calls)
					}

					if api.Calls > maxSeen {
						maxSeen = api.Calls
					}
				}
			}
		}
	})

	for range 50 {
		u := NewUserBridge(nopNetConn{}, srv, nil, nil)
		br := &apiStatsTestBridge{
			profStatsTestBridge: &profStatsTestBridge{
				replayTestBridge: &replayTestBridge{protocol: "mastodon"},
			},
			stats: bridge.APIStats{Calls: 2, TotalMs: 100},
		}

		registerProfSession(u)

		u.eventLoopMutex.Lock()
		u.setBridgeLocked(br)
		u.eventLoopMutex.Unlock()

		br.setAPIStats(bridge.APIStats{Calls: 5, TotalMs: 250})
		u.recordBridgeReconnect(time.Now(), 2*time.Second, false)
		RecordProfilingScrape()

		// Intentionally unregister directly without prior setBridgeLocked(nil)
		// to exercise unregisterProfSession's swapActiveBridge ordering.
		unregisterProfSession(u)
	}

	close(done)
	wg.Wait()

	final := CollectProfilingSnapshot()
	if final.Bridges["mastodon"].API == nil {
		t.Fatal("expected final mastodon API stats")
	}

	assert.Equal(t, int64(250), final.Bridges["mastodon"].API.Calls)
	assert.Equal(t, int64(50), final.PprofScrapes)
}
