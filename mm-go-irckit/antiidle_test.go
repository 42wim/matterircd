package irckit

import (
	"context"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/sorcix/irc"
	"github.com/stretchr/testify/assert"
)

func TestBaseStatus(t *testing.T) {
	assert.Equal(t, "online", baseStatus("online"))
	assert.Equal(t, "online", baseStatus("online (Local time: 12:00)"))
	assert.Equal(t, "away", baseStatus("away: In a meeting"))
	assert.Equal(t, "offline", baseStatus("offline (last seen 2h ago)"))
	assert.Equal(t, "dnd", baseStatus("DND"))
	assert.Empty(t, baseStatus("   "))
}

func TestAntiIdleConfig(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMatrix}
	u, _ := newTestUserBridge(t, "", br)
	assert.Equal(t, 180*time.Second, u.antiIdleInterval())

	uDisabled, _ := newTestUserBridge(t, "[matrix]\nAntiIdle = false\n", &replayTestBridge{protocol: serviceMatrix})
	assert.Equal(t, time.Duration(0), uDisabled.antiIdleInterval())

	uZero, _ := newTestUserBridge(t, "[matrix]\nAntiIdleInterval = 0\n", &replayTestBridge{protocol: serviceMatrix})
	assert.Equal(t, time.Duration(0), uZero.antiIdleInterval())

	uCustom, _ := newTestUserBridge(t, "[matrix]\nAntiIdleInterval = 90\n", &replayTestBridge{protocol: serviceMatrix})
	assert.Equal(t, 90*time.Second, uCustom.antiIdleInterval())

	uForce, _ := newTestUserBridge(t, "[mattermost]\nAntiIdle = false\nForceAntiIdle = true\n", &replayTestBridge{protocol: "mattermost"})
	assert.Equal(t, 180*time.Second, uForce.antiIdleInterval())
}

func TestAntiIdleStepSkipsWhenAwayOrOffline(t *testing.T) {
	br := &replayTestBridge{protocol: "mattermost"}
	u, _ := newTestUserBridge(t, "", br)
	interval := 3 * time.Minute

	// Online and idle -> sends SetStatus("online").
	next := u.antiIdleStep(t.Context(), br, interval)
	assert.Equal(t, interval, next)
	assert.Equal(t, []string{statusOnline}, br.statusCalls)

	// Marked /AWAY -> skips anti-idle.
	_ = CmdAway(u.Srv, u, &irc.Message{Command: irc.AWAY, Trailing: "lunch"})

	assert.Equal(t, []string{statusOnline, statusAway}, br.statusCalls)

	_ = u.antiIdleStep(t.Context(), br, interval)
	assert.Equal(t, []string{statusOnline, statusAway}, br.statusCalls)

	// Un-AWAY -> updates status and activity; once idle again, anti-idle resumes.
	_ = CmdAway(u.Srv, u, &irc.Message{Command: irc.AWAY})

	assert.Equal(t, []string{statusOnline, statusAway, statusOnline}, br.statusCalls)

	// Clear activity to simulate idle period elapsed.
	u.lastActivity.Store(0)
	_ = u.antiIdleStep(t.Context(), br, interval)
	assert.Equal(t, []string{statusOnline, statusAway, statusOnline, statusOnline}, br.statusCalls)

	// Bridge reports offline (note: u.away stays false, but selfStatus is offline) -> skips anti-idle.
	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: statusOffline})
	assert.False(t, u.away.Load())

	_ = u.antiIdleStep(t.Context(), br, interval)
	assert.Len(t, br.statusCalls, 4)

	// Bridge reports dnd -> also skips anti-idle.
	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: "dnd"})

	_ = u.antiIdleStep(t.Context(), br, interval)
	assert.Len(t, br.statusCalls, 4)

	// Bridge reports online again -> anti-idle resumes.
	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: statusOnline})
	_ = u.antiIdleStep(t.Context(), br, interval)
	assert.Len(t, br.statusCalls, 5)
	assert.Equal(t, statusOnline, br.statusCalls[4])
}

func TestAntiIdleStepSkipsWhenRemoteAwayWithSyncDisabled(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMatrix}
	u, _ := newTestUserBridge(t, "SyncAwayStatus = false\n", br)
	interval := 3 * time.Minute

	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: statusAway})
	assert.False(t, u.away.Load())

	_ = u.antiIdleStep(t.Context(), br, interval)
	assert.Empty(t, br.statusCalls)
}

func TestAntiIdleStepSkipsRecentActivity(t *testing.T) {
	br := &replayTestBridge{protocol: "slack"}
	u, _ := newTestUserBridge(t, "", br)
	interval := 3 * time.Minute

	u.touchActivity()

	next := u.antiIdleStep(t.Context(), br, interval)
	assert.Empty(t, br.statusCalls)
	assert.Greater(t, next, time.Duration(0))
	assert.LessOrEqual(t, next, interval)

	// Activity older than interval -> sends SetStatus("online").
	u.lastActivity.Store(time.Now().Add(-4 * time.Minute).UnixNano())

	next = u.antiIdleStep(t.Context(), br, interval)
	assert.Equal(t, interval, next)
	assert.Equal(t, []string{statusOnline}, br.statusCalls)
}

func TestRunAntiIdleStopsCleanly(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMatrix}
	u, _ := newTestUserBridge(t, "[matrix]\nAntiIdle = true\nAntiIdleInterval = 60\n", br)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		u.runAntiIdle(ctx, br)
	}()

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runAntiIdle did not exit after context cancellation")
	}
}
