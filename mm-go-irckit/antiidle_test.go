package irckit

import (
	"context"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/sorcix/irc"
	"github.com/stretchr/testify/assert"
)

func TestBaseStatusAndClassify(t *testing.T) {
	assert.Equal(t, "online", baseStatus("online"))
	assert.Equal(t, "online", baseStatus("online (Local time: 12:00)"))
	assert.Equal(t, "away", baseStatus("away: In a meeting"))
	assert.Equal(t, "offline", baseStatus("offline (last seen 2h ago)"))
	assert.Equal(t, "dnd", baseStatus("DND"))
	assert.Empty(t, baseStatus("   "))

	assert.Equal(t, selfStatusOnline, classifySelfStatus("online"))
	assert.Equal(t, selfStatusOnline, classifySelfStatus("active"))
	assert.Equal(t, selfStatusOnline, classifySelfStatus("available"))
	assert.Equal(t, selfStatusUnknown, classifySelfStatus(""))
	assert.Equal(t, selfStatusUnknown, classifySelfStatus("unknown"))
	assert.Equal(t, selfStatusNonOnline, classifySelfStatus("away"))
	assert.Equal(t, selfStatusNonOnline, classifySelfStatus("offline"))
	assert.Equal(t, selfStatusNonOnline, classifySelfStatus("dnd"))
}

func TestAntiIdleConfig(t *testing.T) {
	// Non-Mattermost bridges default to opt-in (disabled).
	uMatrixDefault, _ := newTestUserBridge(t, "", &replayTestBridge{protocol: serviceMatrix})
	assert.Equal(t, time.Duration(0), uMatrixDefault.antiIdleInterval())

	uMatrixEnabled, _ := newTestUserBridge(t, "[matrix]\nAntiIdle = true\n", &replayTestBridge{protocol: serviceMatrix})
	assert.Equal(t, 180*time.Second, uMatrixEnabled.antiIdleInterval())

	uZero, _ := newTestUserBridge(t, "[matrix]\nAntiIdle = true\nAntiIdleInterval = 0\n", &replayTestBridge{protocol: serviceMatrix})
	assert.Equal(t, time.Duration(0), uZero.antiIdleInterval())

	// Lower bound clamping.
	uFloor, _ := newTestUserBridge(t, "[matrix]\nAntiIdle = true\nAntiIdleInterval = 1\n", &replayTestBridge{protocol: serviceMatrix})
	assert.Equal(t, minAntiIdleInterval, uFloor.antiIdleInterval())

	uCustom, _ := newTestUserBridge(t, "[matrix]\nAntiIdle = true\nAntiIdleInterval = 90\n", &replayTestBridge{protocol: serviceMatrix})
	assert.Equal(t, 90*time.Second, uCustom.antiIdleInterval())

	// Mattermost backward compatibility: enabled when DisableAutoView is false, disabled when true.
	uMMDefault, _ := newTestUserBridge(t, "", &replayTestBridge{protocol: serviceMattermost})
	assert.Equal(t, 180*time.Second, uMMDefault.antiIdleInterval())

	uMMNoAutoView, _ := newTestUserBridge(t, "[mattermost]\nDisableAutoView = true\n", &replayTestBridge{protocol: serviceMattermost})
	assert.Equal(t, time.Duration(0), uMMNoAutoView.antiIdleInterval())

	uMMForce, _ := newTestUserBridge(t, "[mattermost]\nDisableAutoView = true\nForceAntiIdle = true\n", &replayTestBridge{protocol: serviceMattermost})
	assert.Equal(t, 180*time.Second, uMMForce.antiIdleInterval())

	// Explicit ForceAntiIdle = false with DisableAutoView = false keeps anti-idle enabled.
	uMMForceFalse, _ := newTestUserBridge(t, "[mattermost]\nDisableAutoView = false\nForceAntiIdle = false\n", &replayTestBridge{protocol: serviceMattermost})
	assert.Equal(t, 180*time.Second, uMMForceFalse.antiIdleInterval())

	// Explicit AntiIdle = false takes precedence over deprecated ForceAntiIdle = true.
	uMMExplicitOff, _ := newTestUserBridge(t, "[mattermost]\nAntiIdle = false\nForceAntiIdle = true\n", &replayTestBridge{protocol: serviceMattermost})
	assert.Equal(t, time.Duration(0), uMMExplicitOff.antiIdleInterval())
}

func TestAntiIdleStepSkipsWhenAwayOrOffline(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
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

	// Bridge reports offline (with suffix) -> u.away stays false, but selfStatus skips anti-idle.
	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: "offline (last seen 1m ago)"})
	assert.False(t, u.away.Load())

	_ = u.antiIdleStep(t.Context(), br, interval)
	assert.Len(t, br.statusCalls, 4)

	// Bridge reports dnd -> also skips anti-idle.
	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: "dnd"})

	_ = u.antiIdleStep(t.Context(), br, interval)
	assert.Len(t, br.statusCalls, 4)

	// Bridge reports online (with suffix) -> un-aways and resumes anti-idle.
	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: "online (Local time: 12:00)"})
	assert.False(t, u.away.Load())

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
