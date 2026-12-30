package irckit

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
)

type startupPerfBridge struct {
	*replayTestBridge

	users          []*bridge.UserInfo
	getUsersCalls  atomic.Int32
	getDMUserCalls atomic.Int32
	onGetChannels  func()
}

func (b *startupPerfBridge) GetUsers() []*bridge.UserInfo {
	b.getUsersCalls.Add(1)

	return b.users
}

func (b *startupPerfBridge) GetUserCount() int {
	return len(b.users)
}

func (b *startupPerfBridge) GetChannels() []*bridge.ChannelInfo {
	if b.onGetChannels != nil {
		b.onGetChannels()
	}

	return b.channels
}

func (b *startupPerfBridge) GetDMUser(ctx context.Context, channelName string) *bridge.UserInfo {
	b.getDMUserCalls.Add(1)

	return b.replayTestBridge.GetDMUser(ctx, channelName)
}

func (b *startupPerfBridge) GetDMOtherUserID(channelName, myUserID string) (string, bool) {
	if a, c, ok := strings.Cut(channelName, "__"); ok {
		if a == myUserID {
			return c, true
		}

		if c == myUserID {
			return a, true
		}
	}

	return "", false
}

func (b *startupPerfBridge) IsDMChannelName(channelName string) bool {
	return strings.Contains(channelName, "__")
}

func TestFormatCachedChannelDescNoNetworkRPC(t *testing.T) {
	srv := ServerConfig{Name: "test"}.Server()
	u := NewUserBridge(nopNetConn{}, srv, nil, nil)
	u.Nick = "me"
	u.User = "u-me"

	cached := NewUser(nil)
	cached.UserInfo = &bridge.UserInfo{Nick: "alice", User: "u-alice", Ghost: true}
	srv.Add(cached)

	br := &startupPerfBridge{
		replayTestBridge: &replayTestBridge{protocol: "mattermost"},
	}

	// Cached DM peer resolves its nick purely from server cache.
	desc := u.formatCachedChannelDesc(br, &bridge.ChannelInfo{Name: "u-me__u-alice", DM: true})
	assert.Equal(t, "DM with alice (u-alice)", desc)

	// Uncached DM peer falls back to ID without issuing GetDMUser RPCs.
	desc = u.formatCachedChannelDesc(br, &bridge.ChannelInfo{Name: "u-me__u-uncached", DM: true})
	assert.Equal(t, "DM (u-uncached)", desc)

	// Group DM and regular channels format cleanly.
	assert.Equal(t, "GM with Ops (gm1)", u.formatCachedChannelDesc(br, &bridge.ChannelInfo{Name: "gm1", DisplayName: "Ops", DM: true}))
	assert.Equal(t, "general", u.formatCachedChannelDesc(br, &bridge.ChannelInfo{Name: "general"}))

	assert.Equal(t, int32(0), br.getDMUserCalls.Load(), "formatCachedChannelDesc must never trigger GetDMUser RPCs")
}

func TestDormantDMSkipAvoidsNetworkUserLookup(t *testing.T) {
	prevLogger := logger

	var logBuf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&logBuf)
	l.SetLevel(logrus.DebugLevel)
	logger = logrus.NewEntry(l)

	t.Cleanup(func() { logger = prevLogger })

	// Dormant DM from 30 days ago (older than 24h default threshold, newer than 365d cutoff).
	dormantAt := time.Now().Add(-30 * 24 * time.Hour).UnixMilli()
	br := &startupPerfBridge{
		replayTestBridge: &replayTestBridge{
			protocol: "mattermost",
			me:       &bridge.UserInfo{Nick: "me", User: "u-me", Me: true},
			channels: []*bridge.ChannelInfo{
				{ID: "dm-dormant", Name: "u-me__u-remote", DM: true, LastPostAt: dormantAt},
			},
		},
		users: []*bridge.UserInfo{
			{Nick: "alice", User: "u-alice", Ghost: true},
		},
	}

	u, _ := newTestUserBridge(t, "", br.replayTestBridge)
	u.Nick = "me"
	u.User = "u-me"

	u.eventLoopMutex.Lock()
	u.beginBridgeSessionLocked()
	u.setBridgeLocked(br)
	u.eventLoopMutex.Unlock()

	u.markLoginReady()

	u.addUsersToChannels()
	u.sessionWg.Wait()
	u.stopSyncWorkers()
	u.stopEventLoop()

	assert.Equal(t, int32(0), br.getDMUserCalls.Load(), "skipping dormant DMs under debug logging must not call GetDMUser")
	assert.Contains(t, logBuf.String(), "Skipping dormant DM (u-remote)")
}

func TestFinishInitialUsersSyncDeduplicatesGetUsers(t *testing.T) {
	prevLogger := logger
	l := logrus.New()
	l.SetOutput(io.Discard)
	logger = logrus.NewEntry(l)

	t.Cleanup(func() { logger = prevLogger })

	t.Run("reuses preloaded users when count unchanged", func(t *testing.T) {
		br := &startupPerfBridge{
			replayTestBridge: &replayTestBridge{
				protocol: "matrix",
				me:       &bridge.UserInfo{Nick: "me", User: "u-me", Me: true},
			},
			users: []*bridge.UserInfo{
				{Nick: "alice", User: "u-alice", Ghost: true},
				{Nick: "bob", User: "u-bob", Ghost: true},
			},
		}

		u, _ := newTestUserBridge(t, "", br.replayTestBridge)
		u.Nick = "me"
		u.User = "u-me"

		u.eventLoopMutex.Lock()
		u.beginBridgeSessionLocked()
		u.setBridgeLocked(br)
		u.eventLoopMutex.Unlock()

		u.markLoginReady()

		u.addUsersToChannels()
		u.sessionWg.Wait()

		assert.Equal(t, int32(1), br.getUsersCalls.Load(), "unchanged user cache should call GetUsers once instead of three times")
		assert.True(t, u.Srv.Channel("&users").HasUser(u))
	})

	t.Run("refreshes once when channel sync discovers additional users", func(t *testing.T) {
		br := &startupPerfBridge{
			replayTestBridge: &replayTestBridge{
				protocol: "slack",
				me:       &bridge.UserInfo{Nick: "me", User: "u-me", Me: true},
			},
			users: []*bridge.UserInfo{
				{Nick: "alice", User: "u-alice", Ghost: true},
			},
		}
		br.onGetChannels = func() {
			br.users = append(br.users, &bridge.UserInfo{Nick: "carol", User: "u-carol", Ghost: true})
		}

		u, _ := newTestUserBridge(t, "", br.replayTestBridge)
		u.Nick = "me"
		u.User = "u-me"

		u.eventLoopMutex.Lock()
		u.beginBridgeSessionLocked()
		u.setBridgeLocked(br)
		u.eventLoopMutex.Unlock()

		u.markLoginReady()

		u.addUsersToChannels()
		u.sessionWg.Wait()

		assert.Equal(t, int32(2), br.getUsersCalls.Load(), "discovered users during sync should refresh once (not twice in syncUsersChannel + joinUsersChannel)")
		assert.True(t, u.Srv.Channel("&users").HasUser(u))

		carol, ok := u.Srv.HasUserID("u-carol")
		assert.True(t, ok)
		assert.NotNil(t, carol)
	})

	t.Run("async user loader defers &users join when UsersReady is false", func(t *testing.T) {
		br := &asyncStartupPerfBridge{
			startupPerfBridge: &startupPerfBridge{
				replayTestBridge: &replayTestBridge{
					protocol: "mattermost",
					me:       &bridge.UserInfo{Nick: "me", User: "u-me", Me: true},
				},
				users: []*bridge.UserInfo{
					{Nick: "alice", User: "u-alice", Ghost: true},
				},
			},
			ready: false,
		}

		u, _ := newTestUserBridge(t, "", br.replayTestBridge)
		u.Nick = "me"
		u.User = "u-me"

		u.eventLoopMutex.Lock()
		u.beginBridgeSessionLocked()
		u.setBridgeLocked(br)
		u.eventLoopMutex.Unlock()

		u.markLoginReady()

		u.addUsersToChannels()
		u.sessionWg.Wait()

		assert.False(t, u.Srv.Channel("&users").HasUser(u), "async user loader must not join &users before UsersReady()")
		assert.False(t, u.usersLoadDone.Load())
	})

	t.Run("non-async bridge with zero users still completes usersLoadDone", func(t *testing.T) {
		br := &startupPerfBridge{
			replayTestBridge: &replayTestBridge{
				protocol: "whatsapp",
				me:       &bridge.UserInfo{Nick: "me", User: "u-me", Me: true},
			},
		}

		u, _ := newTestUserBridge(t, "", br.replayTestBridge)
		u.Nick = "me"
		u.User = "u-me"

		u.eventLoopMutex.Lock()
		u.beginBridgeSessionLocked()
		u.setBridgeLocked(br)
		u.eventLoopMutex.Unlock()

		u.markLoginReady()

		u.addUsersToChannels()
		u.sessionWg.Wait()

		assert.True(t, u.usersLoadDone.Load(), "zero-user non-async bridge must still complete usersLoadDone")
		assert.False(t, u.Srv.Channel("&users").HasUser(u))
	})
}

type asyncStartupPerfBridge struct {
	*startupPerfBridge

	ready bool
}

func (b *asyncStartupPerfBridge) UsersReady() bool {
	return b.ready
}
