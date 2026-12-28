package irckit

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/sorcix/irc"
	"github.com/stretchr/testify/assert"
)

const testStatusDnd = "dnd"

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
	assert.Equal(t, selfStatusNonOnline, classifySelfStatus(testStatusDnd))
}

func TestAntiIdleConfig(t *testing.T) {
	t.Parallel()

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
	next := u.antiIdleStep(t.Context(), br, interval, false)
	assert.Equal(t, interval, next)
	assert.Equal(t, []string{statusOnline}, br.statusCalls)

	// Marked /AWAY -> skips anti-idle.
	_ = CmdAway(u.Srv, u, &irc.Message{Command: irc.AWAY, Trailing: "lunch"})

	assert.Equal(t, []string{statusOnline, statusAway}, br.statusCalls)

	_ = u.antiIdleStep(t.Context(), br, interval, false)
	assert.Equal(t, []string{statusOnline, statusAway}, br.statusCalls)

	// Un-AWAY -> updates status and activity; once idle again, anti-idle resumes.
	_ = CmdAway(u.Srv, u, &irc.Message{Command: irc.AWAY})

	assert.Equal(t, []string{statusOnline, statusAway, statusOnline}, br.statusCalls)

	// Clear activity to simulate idle period elapsed.
	u.lastActivity.Store(0)
	_ = u.antiIdleStep(t.Context(), br, interval, false)
	assert.Equal(t, []string{statusOnline, statusAway, statusOnline, statusOnline}, br.statusCalls)

	// Bridge reports offline (with suffix) -> u.away stays false, but selfStatus skips anti-idle.
	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: "offline (last seen 1m ago)"})
	assert.False(t, u.away.Load())

	_ = u.antiIdleStep(t.Context(), br, interval, false)
	assert.Len(t, br.statusCalls, 4)

	// Bridge reports dnd -> also skips anti-idle.
	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: testStatusDnd})

	_ = u.antiIdleStep(t.Context(), br, interval, false)
	assert.Len(t, br.statusCalls, 4)

	// Bridge reports online (with suffix) -> un-aways and resumes anti-idle.
	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: "online (Local time: 12:00)"})
	assert.False(t, u.away.Load())

	_ = u.antiIdleStep(t.Context(), br, interval, false)
	assert.Len(t, br.statusCalls, 5)
	assert.Equal(t, statusOnline, br.statusCalls[4])
}

type refreshableTestBridge struct {
	*replayTestBridge

	initialStatus string
	refreshCalls  int
	threadCalls   int
	refreshCh     chan struct{}
	msgErr        error
}

func (b *refreshableTestBridge) StatusUser(ctx context.Context, userID string) (string, error) {
	if b.initialStatus != "" {
		return b.initialStatus, nil
	}

	return b.replayTestBridge.StatusUser(ctx, userID)
}

func (b *refreshableTestBridge) RefreshActivity(_ context.Context) error {
	b.mu.Lock()
	b.refreshCalls++
	ch := b.refreshCh
	b.mu.Unlock()

	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}

	return nil
}

func (b *refreshableTestBridge) MsgChannel(_ context.Context, _, _ string) (string, error) {
	if b.msgErr != nil {
		return "", b.msgErr
	}

	return "post-1", nil
}

func (b *refreshableTestBridge) MsgUser(_ context.Context, _, _ string) (string, error) {
	if b.msgErr != nil {
		return "", b.msgErr
	}

	return "dm-1", nil
}

func (b *refreshableTestBridge) MsgChannelThread(_ context.Context, _, _, _ string) (string, error) {
	if b.msgErr != nil {
		return "", b.msgErr
	}

	b.mu.Lock()
	b.threadCalls++
	b.mu.Unlock()

	return "thread-1", nil
}

func (b *refreshableTestBridge) AddReaction(_ context.Context, _, _ string) error {
	return nil
}

func (b *refreshableTestBridge) ModifyPost(_ context.Context, _, _ string) error {
	return nil
}

func (b *refreshableTestBridge) GetChannelID(_ context.Context, _, _ string) string {
	return "dm-chan-1"
}

func (b *refreshableTestBridge) GetDMChannelID(_ context.Context, _ string) string {
	return "dm-chan-1"
}

func TestAntiIdleStepUsesActivityRefresher(t *testing.T) {
	br := &refreshableTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
	}
	u, _ := newTestUserBridge(t, "", br.replayTestBridge)
	u.br = br
	interval := 3 * time.Minute

	// Online and idle -> calls RefreshActivity instead of SetStatus.
	next := u.antiIdleStep(t.Context(), br, interval, false)
	assert.Equal(t, interval, next)
	assert.Equal(t, 1, br.refreshCalls)
	assert.Empty(t, br.statusCalls)

	// IRC /AWAY still uses SetStatus("away") and skips RefreshActivity.
	_ = CmdAway(u.Srv, u, &irc.Message{Command: irc.AWAY, Trailing: "lunch"})

	assert.Equal(t, []string{statusAway}, br.statusCalls)

	_ = u.antiIdleStep(t.Context(), br, interval, false)
	assert.Equal(t, 1, br.refreshCalls)

	// Un-AWAY resumes RefreshActivity once idle again.
	_ = CmdAway(u.Srv, u, &irc.Message{Command: irc.AWAY})

	assert.Equal(t, []string{statusAway, statusOnline}, br.statusCalls)

	u.lastActivity.Store(0)
	_ = u.antiIdleStep(t.Context(), br, interval, false)
	assert.Equal(t, 2, br.refreshCalls)

	// Remote DND skips RefreshActivity.
	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: testStatusDnd})

	_ = u.antiIdleStep(t.Context(), br, interval, false)
	assert.Equal(t, 2, br.refreshCalls)
}

func TestAntiIdleRemoteAwayWithSyncDisabled(t *testing.T) {
	br := &refreshableTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
	}
	u, _ := newTestUserBridge(t, "SyncAwayStatus = false\n", br.replayTestBridge)
	u.br = br
	interval := 3 * time.Minute

	// Remote "away" with SyncAwayStatus = false must not flip IRC away or lock out anti-idle.
	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: statusAway})
	assert.False(t, u.away.Load())

	_ = u.antiIdleStep(t.Context(), br, interval, false)
	assert.Equal(t, 1, br.refreshCalls)

	// Remote "dnd" and "offline" still pause anti-idle even with SyncAwayStatus = false.
	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: testStatusDnd})

	_ = u.antiIdleStep(t.Context(), br, interval, false)
	assert.Equal(t, 1, br.refreshCalls)

	// Transitioning from "dnd" to "away" on an ActivityRefresher bridge clears
	// the non-online suppression so anti-idle resumes (RefreshActivity preserves
	// manual away on the server).
	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: statusAway})

	_ = u.antiIdleStep(t.Context(), br, interval, false)
	assert.Equal(t, 2, br.refreshCalls)

	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: statusOnline})

	_ = u.antiIdleStep(t.Context(), br, interval, false)
	assert.Equal(t, 3, br.refreshCalls)

	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: statusOffline})

	_ = u.antiIdleStep(t.Context(), br, interval, false)
	assert.Equal(t, 3, br.refreshCalls)

	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: statusOnline})

	// IRC /AWAY still pauses anti-idle when SyncAwayStatus = false.
	_ = CmdAway(u.Srv, u, &irc.Message{Command: irc.AWAY, Trailing: "brb"})

	_ = u.antiIdleStep(t.Context(), br, interval, false)
	assert.Equal(t, 3, br.refreshCalls)

	// Non-ActivityRefresher bridges still pause on remote "away" with SyncAwayStatus = false
	// so SetStatus("online") does not override a manually set away status.
	brFallback := &replayTestBridge{protocol: serviceMatrix}
	uFallback, _ := newTestUserBridge(t, "SyncAwayStatus = false\n", brFallback)

	uFallback.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: statusAway})
	assert.False(t, uFallback.away.Load())

	_ = uFallback.antiIdleStep(t.Context(), brFallback, interval, false)
	assert.Empty(t, brFallback.statusCalls)
}

func TestSyncInitialSelfStatus(t *testing.T) {
	interval := 3 * time.Minute

	// SyncAwayStatus = false: initial "away" does not mark IRC away or lock out anti-idle.
	brAway := &refreshableTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		initialStatus:    statusAway,
	}
	uNoSync, _ := newTestUserBridge(t, "SyncAwayStatus = false\n", brAway.replayTestBridge)
	uNoSync.br = brAway
	uNoSync.syncInitialSelfStatus(brAway)
	assert.False(t, uNoSync.away.Load())

	_ = uNoSync.antiIdleStep(t.Context(), brAway, interval, false)
	assert.Equal(t, 1, brAway.refreshCalls)

	// SyncAwayStatus = false: initial "dnd" still skips anti-idle.
	brDnd := &refreshableTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		initialStatus:    testStatusDnd,
	}
	uNoSyncDnd, _ := newTestUserBridge(t, "SyncAwayStatus = false\n", brDnd.replayTestBridge)
	uNoSyncDnd.br = brDnd
	uNoSyncDnd.syncInitialSelfStatus(brDnd)
	assert.False(t, uNoSyncDnd.away.Load())

	_ = uNoSyncDnd.antiIdleStep(t.Context(), brDnd, interval, false)
	assert.Equal(t, 0, brDnd.refreshCalls)

	// SyncAwayStatus = true: initial "away" marks IRC away and skips anti-idle.
	brSyncAway := &refreshableTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		initialStatus:    statusAway,
	}
	uSync, rc := newRecordingTestUserBridge(t, "SyncAwayStatus = true\n", brSyncAway.replayTestBridge)
	uSync.br = brSyncAway
	uSync.syncInitialSelfStatus(brSyncAway)
	assert.True(t, uSync.away.Load())
	assert.Contains(t, rc.take(), " 306 ")

	_ = uSync.antiIdleStep(t.Context(), brSyncAway, interval, false)
	assert.Equal(t, 0, brSyncAway.refreshCalls)
}

func TestPrivMsgLocalAndNonPostDoNotTouchActivity(t *testing.T) {
	br := &refreshableTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
	}
	u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
	u.br = br

	ch := u.Srv.Channel("ch-1")
	_ = ch.Join(u)

	u.setMsgLast(ch.ID(), "post-0", "")

	// Virtual channels, local services, reactions, and edits must not touch activity.
	const localTrailing = "ping"

	cases := []struct {
		target   string
		trailing string
	}{
		{"&users", localTrailing},
		{"&USERS", localTrailing},
		{"&messages", localTrailing},
		{"&MESSAGES", localTrailing},
		{serviceMattermost, "unknowncmd"},
		{serviceAlias, "unknowncmd"},
		{ch.String(), "@@!! +:thumbsup:"},
		{ch.String(), "s//world/"},
	}

	for _, tc := range cases {
		err := CmdPrivMsg(u.Srv, u, &irc.Message{
			Command:  irc.PRIVMSG,
			Params:   []string{tc.target},
			Trailing: tc.trailing,
		})
		if err != nil {
			t.Fatalf("PRIVMSG to %s (%q) failed: %v", tc.target, tc.trailing, err)
		}

		assert.Zero(t, u.lastActivity.Load(), "target %s (%q) should not touch activity", tc.target, tc.trailing)
	}

	var out strings.Builder

	assert.Eventually(t, func() bool {
		out.WriteString(rc.take())

		return strings.Count(out.String(), "<command> help for more info") >= 2
	}, time.Second, 5*time.Millisecond)

	// Failed send must not touch activity.
	br.msgErr = errors.New("network error")

	err := CmdPrivMsg(u.Srv, u, &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{ch.String()},
		Trailing: "will fail",
	})
	if err != nil {
		t.Fatalf("failed PRIVMSG returned unexpected error: %v", err)
	}

	assert.Zero(t, u.lastActivity.Load())
}

func TestPrivMsgPostCreationTouchesActivity(t *testing.T) {
	br := &refreshableTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
	}
	u, _ := newTestUserBridge(t, "", br.replayTestBridge)
	u.br = br

	ch := u.Srv.Channel("ch-1")
	_ = ch.Join(u)

	u.CreateUserFromInfo(&bridge.UserInfo{
		Nick:  "remoteuser",
		User:  "U_REMOTE",
		Host:  serviceName,
		Ghost: true,
	})

	// Normal channel send updates lastActivity.
	err := CmdPrivMsg(u.Srv, u, &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{ch.String()},
		Trailing: "hello",
	})
	if err != nil {
		t.Fatalf("PRIVMSG to channel failed: %v", err)
	}

	assert.NotZero(t, u.lastActivity.Load())
	u.lastActivity.Store(0)

	// Threaded reply updates lastActivity via threadMsgChannelUser.
	err = CmdPrivMsg(u.Srv, u, &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{ch.String()},
		Trailing: "@@a1b2c3d4e5f6g7h8i9j0k1l2m3 reply",
	})
	if err != nil {
		t.Fatalf("threaded PRIVMSG failed: %v", err)
	}

	assert.Equal(t, 1, br.threadCalls)
	assert.NotZero(t, u.lastActivity.Load())
	u.lastActivity.Store(0)

	// DM send to remote user updates lastActivity.
	err = CmdPrivMsg(u.Srv, u, &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{"remoteuser"},
		Trailing: "hi",
	})
	if err != nil {
		t.Fatalf("PRIVMSG to remote user failed: %v", err)
	}

	assert.NotZero(t, u.lastActivity.Load())
}

func TestAntiIdleStepSkipsRecentActivity(t *testing.T) {
	br := &replayTestBridge{protocol: "slack"}
	u, _ := newTestUserBridge(t, "", br)
	interval := 3 * time.Minute

	u.touchActivity()

	next := u.antiIdleStep(t.Context(), br, interval, false)
	assert.Empty(t, br.statusCalls)
	assert.Greater(t, next, time.Duration(0))
	assert.LessOrEqual(t, next, interval)

	// Activity older than interval -> sends SetStatus("online").
	u.lastActivity.Store(time.Now().Add(-4 * time.Minute).UnixNano())

	next = u.antiIdleStep(t.Context(), br, interval, false)
	assert.Equal(t, interval, next)
	assert.Equal(t, []string{statusOnline}, br.statusCalls)
}

func waitSignal(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()

	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal(msg)
	}
}

func TestRunAntiIdleReactiveWakeOnRemoteAway(t *testing.T) {
	prevCooldown := antiIdleWakeCooldown
	antiIdleWakeCooldown = 5 * time.Second

	t.Cleanup(func() { antiIdleWakeCooldown = prevCooldown })

	br := &refreshableTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		refreshCh:        make(chan struct{}, 4),
	}
	u, rc := newRecordingTestUserBridge(t, "SyncAwayStatus = false\n[mattermost]\nAntiIdle = true\nAntiIdleInterval = 180\n", br.replayTestBridge)
	u.br = br

	// Recent activity should not block reactive recovery on remote away.
	u.touchActivity()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan struct{})

	go func() {
		defer close(done)

		u.runAntiIdle(ctx, br)
	}()

	u.handleSelfStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: statusAway})
	waitSignal(t, br.refreshCh, "runAntiIdle did not reactively refresh on remote away")

	assert.Eventually(t, func() bool {
		return strings.Contains(rc.take(), "NOTICE * :*** Received remote away status")
	}, time.Second, 5*time.Millisecond)

	// A second away event arriving during cooldown is deferred rather than firing immediately.
	u.handleSelfStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: statusAway})

	select {
	case <-br.refreshCh:
		t.Fatal("reactive anti-idle wake bypassed cooldown")
	case <-time.After(20 * time.Millisecond):
	}

	cancel()
	waitSignal(t, done, "runAntiIdle did not exit after context cancellation")

	br.mu.Lock()
	calls := br.refreshCalls
	br.mu.Unlock()
	assert.Equal(t, 1, calls)
}

func TestAntiIdleLoopCooldownScheduling(t *testing.T) {
	br := &refreshableTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
	}
	u, _ := newTestUserBridge(t, "SyncAwayStatus = false\n[mattermost]\nAntiIdle = true\nAntiIdleInterval = 180\n", br.replayTestBridge)
	u.br = br

	loop := antiIdleLoop{
		user:     u,
		br:       br,
		interval: 180 * time.Second,
		lastWake: time.Now(),
	}
	defer loop.stop()

	// Wake during cooldown defers refresh instead of calling RefreshActivity immediately.
	loop.onWake(t.Context())
	assert.True(t, loop.pendingWake)
	assert.Equal(t, 0, br.refreshCalls)

	// When the cooldown timer fires, onTick executes the deferred refresh even with recent activity.
	u.touchActivity()
	loop.onTick(t.Context())
	assert.False(t, loop.pendingWake)
	assert.Equal(t, 1, br.refreshCalls)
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

type errorStatusTestBridge struct {
	*replayTestBridge

	status string
	err    error
}

func (b *errorStatusTestBridge) StatusUser(_ context.Context, _ string) (string, error) {
	return b.status, b.err
}

func TestNotifyOwnStatus(t *testing.T) {
	br := &refreshableTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		initialStatus:    statusAway,
	}
	u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
	u.br = br

	u.notifyOwnStatus(t.Context())
	assert.Contains(t, rc.take(), ":Mattermost NOTICE * :*** Remote status: \x02\x0353away\x03\x02")

	// Nil bridge returns silently.
	u.br = nil
	u.notifyOwnStatus(t.Context())
	assert.Empty(t, rc.take())

	// Error or empty status returns silently.
	u.br = &errorStatusTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		err:              errors.New("unsupported"),
	}
	u.notifyOwnStatus(t.Context())
	assert.Empty(t, rc.take())

	u.br = &errorStatusTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		status:           "",
	}
	u.notifyOwnStatus(t.Context())
	assert.Empty(t, rc.take())
}

func TestHandleBridgeReconnectNotifiesOwnStatus(t *testing.T) {
	br := &refreshableTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		initialStatus:    testStatusDnd,
	}
	u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
	u.br = br
	u.connState.Store(connStateDisconnected)

	u.handleBridgeReconnect()

	out := rc.take()
	assert.Contains(t, out, ":Mattermost NOTICE * :*** Reconnected to Mattermost")
	assert.Contains(t, out, ":Mattermost NOTICE * :*** Remote status: \x02\x0304dnd\x03\x02")

	// Second call while already connected must not emit duplicate notices.
	u.handleBridgeReconnect()
	assert.Empty(t, rc.take())

	// Bridge ReconnectEvent notifies own status even when connState stayed connected (e.g. Matrix).
	u.dispatchEvent(&bridge.Event{Type: "reconnect", Data: &bridge.ReconnectEvent{}})
	assert.Contains(t, rc.take(), ":Mattermost NOTICE * :*** Remote status: \x02\x0304dnd\x03\x02")
}

func TestFormatRemoteStatusNotice(t *testing.T) {
	assert.Equal(t, "Remote status: \x02\x0303online\x03\x02", formatRemoteStatusNotice("online"))
	assert.Equal(t, "Remote status: \x02\x0303active\x03\x02", formatRemoteStatusNotice("active"))
	assert.Equal(t, "Remote status: \x02\x0353away\x03\x02 (Last online 11 hr. ago, local time: 07:02)", formatRemoteStatusNotice("away (Last online 11 hr. ago, local time: 07:02)"))
	assert.Equal(t, "Remote status: \x02\x0353ooo\x03\x02", formatRemoteStatusNotice("ooo"))
	assert.Equal(t, "Remote status: \x02\x0304dnd\x03\x02: In a meeting", formatRemoteStatusNotice("dnd: In a meeting"))
	assert.Equal(t, "Remote status: \x02\x0304busy\x03\x02", formatRemoteStatusNotice("busy"))
	assert.Equal(t, "Remote status: \x02\x0314offline\x03\x02", formatRemoteStatusNotice("offline"))
	assert.Equal(t, "Remote status: \x02\x0314inactive\x03\x02", formatRemoteStatusNotice("inactive"))
	assert.Equal(t, "Remote status: unknown", formatRemoteStatusNotice("unknown"))
}

type usersTestBridge struct {
	*refreshableTestBridge

	users []*bridge.UserInfo
}

func (b *usersTestBridge) GetUsers() []*bridge.UserInfo {
	return b.users
}

func (b *usersTestBridge) GetUserCount() int {
	return len(b.users)
}

func TestFlushPendingInitialStatusAfterUsersLoaded(t *testing.T) {
	base := &refreshableTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		initialStatus:    statusAway,
	}
	br := &usersTestBridge{
		refreshableTestBridge: base,
		users: []*bridge.UserInfo{
			{Nick: "alice", User: "u1"},
		},
	}
	u, rc := newRecordingTestUserBridge(t, "", base.replayTestBridge)
	u.br = br
	// initialSyncDone alone must not flush before joinUsersChannel runs.
	u.initialSyncDone.Store(true)
	u.captureInitialOwnStatus(br)
	assert.Empty(t, rc.take())

	// A stale bridge must not consume the current bridge's pending status.
	staleBr := &replayTestBridge{protocol: serviceMattermost}
	u.flushPendingInitialStatus(staleBr)
	assert.Empty(t, rc.take())

	u.joinUsersChannel(t.Context(), br)

	out := rc.take()
	loadedIdx := strings.Index(out, "loaded 1 users")
	statusIdx := strings.Index(out, "Remote status: \x02\x0353away\x03\x02")

	assert.GreaterOrEqual(t, loadedIdx, 0)
	assert.Greater(t, statusIdx, loadedIdx)

	// Flushing again does not emit a duplicate notice.
	u.flushPendingInitialStatus(br)
	assert.Empty(t, rc.take())
}

type connectPresenceTestBridge struct {
	*replayTestBridge

	mu         sync.Mutex
	status     string
	onStatus   func()
	onSet      func()
	setErr     error
	setOnline  bool
	setCalls   int
	lastStatus string
}

func (b *connectPresenceTestBridge) StatusUser(_ context.Context, _ string) (string, error) {
	b.mu.Lock()
	status := b.status
	cb := b.onStatus
	b.mu.Unlock()

	if cb != nil {
		cb()
	}

	return status, nil
}

func (b *connectPresenceTestBridge) SetStatus(_ context.Context, status string) error {
	b.mu.Lock()
	b.setCalls++
	b.lastStatus = status
	cb := b.onSet
	err := b.setErr
	b.mu.Unlock()

	if cb != nil {
		cb()
	}

	return err
}

func (b *connectPresenceTestBridge) calls() (int, string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.setCalls, b.lastStatus
}

func (b *connectPresenceTestBridge) SetOnlineOnConnect() bool {
	return b.setOnline
}

func TestConnectPresenceSetterOfflineToOnline(t *testing.T) {
	t.Parallel()

	t.Run("connect sets online when offline and not away", func(t *testing.T) {
		br := &connectPresenceTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMatrix},
			status:           statusOffline,
			setOnline:        true,
		}
		u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
		u.br = br
		u.usersLoadDone.Store(true)

		u.captureInitialOwnStatus(br)

		assert.Equal(t, 1, br.setCalls)
		assert.Equal(t, statusOnline, br.lastStatus)
		assert.Equal(t, selfStatusOnline, u.getSelfStatus())
		assert.Contains(t, rc.take(), ":[matrix] NOTICE * :*** Remote status: \x02\x0303online\x03\x02")
	})

	t.Run("reconnect preserves custom status when transitioning offline to online", func(t *testing.T) {
		br := &connectPresenceTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMatrix},
			status:           "offline (Last online 2 hr. ago, local time: 06:10): Working",
			setOnline:        true,
		}
		u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
		u.br = br

		u.dispatchEvent(&bridge.Event{Type: "reconnect", Data: &bridge.ReconnectEvent{}})

		assert.Equal(t, 1, br.setCalls)
		assert.Equal(t, statusOnline, br.lastStatus)
		assert.Contains(t, rc.take(), ":[matrix] NOTICE * :*** Remote status: \x02\x0303online\x03\x02: Working")
	})

	t.Run("preserves remote away status when SyncAwayStatus is true", func(t *testing.T) {
		br := &connectPresenceTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMatrix},
			status:           statusAway,
			setOnline:        true,
		}
		u, rc := newRecordingTestUserBridge(t, "SyncAwayStatus = true\n", br.replayTestBridge)
		u.br = br

		u.notifyOwnStatus(t.Context())

		assert.Equal(t, 0, br.setCalls)
		assert.Contains(t, rc.take(), ":[matrix] NOTICE * :*** Remote status: \x02\x0353away\x03\x02")
	})

	t.Run("sets online on remote away when SyncAwayStatus is false", func(t *testing.T) {
		br := &connectPresenceTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMatrix},
			status:           "away (Last online 1 hr. ago): Working",
			setOnline:        true,
		}
		u, rc := newRecordingTestUserBridge(t, "SyncAwayStatus = false\n", br.replayTestBridge)
		u.br = br

		u.notifyOwnStatus(t.Context())

		assert.Equal(t, 1, br.setCalls)
		assert.Equal(t, statusOnline, br.lastStatus)
		assert.Equal(t, selfStatusOnline, u.getSelfStatus())
		assert.Contains(t, rc.take(), ":[matrix] NOTICE * :*** Remote status: \x02\x0303online\x03\x02: Working")
	})

	t.Run("skips online update on remote away when locally IRC away", func(t *testing.T) {
		br := &connectPresenceTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMatrix},
			status:           statusAway,
			setOnline:        true,
		}
		u, rc := newRecordingTestUserBridge(t, "SyncAwayStatus = false\n", br.replayTestBridge)
		u.br = br
		u.away.Store(true)

		u.notifyOwnStatus(t.Context())

		assert.Equal(t, 0, br.setCalls)
		assert.Contains(t, rc.take(), ":[matrix] NOTICE * :*** Remote status: \x02\x0353away\x03\x02")
	})

	t.Run("remote away with SyncAwayStatus=false does not lock out anti-idle or reactively wake it", func(t *testing.T) {
		br := &connectPresenceTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMatrix},
			status:           statusAway,
			setOnline:        true,
		}
		u, rc := newRecordingTestUserBridge(t, "SyncAwayStatus = false\n[matrix]\nAntiIdle = true\nAntiIdleInterval = 180\n", br.replayTestBridge)
		u.br = br

		u.syncInitialSelfStatus(br)
		assert.False(t, u.away.Load())
		assert.False(t, u.shouldSkipAntiIdle())

		u.handleSelfStatusChangeEvent(&bridge.StatusChangeEvent{
			UserID: br.GetMe().User,
			Status: statusAway,
		})
		assert.False(t, u.away.Load())
		assert.False(t, u.shouldSkipAntiIdle())

		select {
		case <-u.antiIdleWake:
			t.Fatal("did not expect reactive anti-idle wake for ConnectPresenceSetter bridge")
		default:
		}

		// Periodic anti-idle still refreshes presence on its normal schedule without emitting a reactive notice.
		u.antiIdleStep(t.Context(), br, 180*time.Second, false)

		calls, lastStatus := br.calls()
		assert.Equal(t, 1, calls)
		assert.Equal(t, statusOnline, lastStatus)
		assert.Empty(t, rc.take())
	})

	t.Run("skips online update when locally IRC away on reconnect", func(t *testing.T) {
		br := &connectPresenceTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMatrix},
			status:           statusOffline,
			setOnline:        true,
		}
		u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
		u.br = br
		u.away.Store(true)

		u.notifyOwnStatus(t.Context())

		assert.Equal(t, 0, br.setCalls)
		assert.Contains(t, rc.take(), ":[matrix] NOTICE * :*** Remote status: \x02\x0314offline\x03\x02")
	})

	t.Run("retries asynchronously without blocking when statusMu is held", func(t *testing.T) {
		br := &connectPresenceTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMatrix},
			status:           statusOffline,
			setOnline:        true,
		}
		u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
		u.br = br

		defer u.stopSyncWorkers()

		u.statusMu.Lock()

		// Overlapping reconnect notices must neither block nor emit stale offline.
		u.notifyOwnStatus(t.Context())
		u.notifyOwnStatus(t.Context())

		calls, _ := br.calls()
		assert.Equal(t, 0, calls)
		assert.Empty(t, rc.take())

		u.statusMu.Unlock()

		assert.Eventually(t, func() bool {
			c, last := br.calls()

			return c == 1 && last == statusOnline
		}, time.Second, 5*time.Millisecond)

		assert.Eventually(t, func() bool {
			return strings.Contains(rc.take(), ":[matrix] NOTICE * :*** Remote status: \x02\x0303online\x03\x02")
		}, time.Second, 5*time.Millisecond)
	})

	t.Run("retry respects local IRC away set while statusMu was held", func(t *testing.T) {
		br := &connectPresenceTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMatrix},
			status:           statusOffline,
			setOnline:        true,
		}
		u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
		u.br = br

		defer u.stopSyncWorkers()

		u.statusMu.Lock()
		u.notifyOwnStatus(t.Context())
		u.away.Store(true)
		u.statusMu.Unlock()

		assert.Eventually(t, func() bool {
			return strings.Contains(rc.take(), ":[matrix] NOTICE * :*** Remote status: \x02\x0314offline\x03\x02")
		}, time.Second, 5*time.Millisecond)

		calls, _ := br.calls()
		assert.Equal(t, 0, calls)
	})

	t.Run("retry exits promptly on session cancel while statusMu is held", func(t *testing.T) {
		br := &connectPresenceTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMatrix},
			status:           statusOffline,
			setOnline:        true,
		}
		u, _ := newRecordingTestUserBridge(t, "", br.replayTestBridge)
		u.br = br

		u.statusMu.Lock()
		defer u.statusMu.Unlock()

		u.notifyOwnStatus(t.Context())
		assert.True(t, u.statusRetryPending.Load())

		done := make(chan struct{})

		go func() {
			defer close(done)

			u.stopSyncWorkers()
		}()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("stopSyncWorkers blocked waiting on statusMu")
		}

		assert.False(t, u.statusRetryPending.Load())

		calls, _ := br.calls()
		assert.Equal(t, 0, calls)
	})

	t.Run("retry rechecks quitting after StatusUser before SetStatus", func(t *testing.T) {
		var u *User

		br := &connectPresenceTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMatrix},
			status:           statusOffline,
			setOnline:        true,
		}
		u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
		u.br = br

		defer u.stopSyncWorkers()

		u.statusMu.Lock()
		u.notifyOwnStatus(t.Context())

		br.mu.Lock()
		br.onStatus = func() {
			u.quitting.Store(true)
		}
		br.mu.Unlock()

		u.statusMu.Unlock()

		assert.Eventually(t, func() bool {
			return !u.statusRetryPending.Load()
		}, time.Second, 5*time.Millisecond)

		calls, _ := br.calls()
		assert.Equal(t, 0, calls)
		assert.Empty(t, rc.take())
	})

	t.Run("captureInitialOwnStatus retries on contention and defers notice until users loaded", func(t *testing.T) {
		br := &connectPresenceTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMatrix},
			status:           statusOffline,
			setOnline:        true,
		}
		u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
		u.br = br

		defer u.stopSyncWorkers()

		u.statusMu.Lock()
		u.captureInitialOwnStatus(br)
		assert.True(t, u.statusRetryPending.Load())
		u.statusMu.Unlock()

		assert.Eventually(t, func() bool {
			c, last := br.calls()

			return c == 1 && last == statusOnline && u.pendingInitialStatus.Load() != nil
		}, time.Second, 5*time.Millisecond)

		// Must remain buffered until users finish loading.
		assert.Empty(t, rc.take())

		u.usersLoadDone.Store(true)
		u.flushPendingInitialStatus(br)
		assert.Contains(t, rc.take(), ":[matrix] NOTICE * :*** Remote status: \x02\x0303online\x03\x02")
	})

	t.Run("status event received during in-flight SetStatus is not overwritten", func(t *testing.T) {
		var u *User

		br := &connectPresenceTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMatrix},
			status:           statusOffline,
			setOnline:        true,
		}
		u, _ = newRecordingTestUserBridge(t, "", br.replayTestBridge)
		u.br = br

		defer u.stopSyncWorkers()

		br.mu.Lock()
		br.onSet = func() {
			u.handleSelfStatusChangeEvent(&bridge.StatusChangeEvent{
				UserID: br.GetMe().User,
				Status: statusOffline,
			})
		}
		br.mu.Unlock()

		u.statusMu.Lock()
		u.notifyOwnStatus(t.Context())
		u.statusMu.Unlock()

		assert.Eventually(t, func() bool {
			return !u.statusRetryPending.Load()
		}, time.Second, 5*time.Millisecond)

		assert.Equal(t, selfStatusNonOnline, u.getSelfStatus())
		assert.True(t, u.shouldSkipAntiIdle())
	})

	t.Run("keeps offline status when SetStatus returns error", func(t *testing.T) {
		br := &connectPresenceTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMatrix},
			status:           statusOffline,
			setOnline:        true,
			setErr:           errors.New("presence disabled"),
		}
		u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
		u.br = br

		u.notifyOwnStatus(t.Context())

		assert.Equal(t, 1, br.setCalls)
		assert.Contains(t, rc.take(), ":[matrix] NOTICE * :*** Remote status: \x02\x0314offline\x03\x02")
	})

	t.Run("does not set online when bridge opts out", func(t *testing.T) {
		br := &connectPresenceTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
			status:           statusOffline,
			setOnline:        false,
		}
		u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
		u.br = br

		u.notifyOwnStatus(t.Context())

		assert.Equal(t, 0, br.setCalls)
		assert.Contains(t, rc.take(), ":Mattermost NOTICE * :*** Remote status: \x02\x0314offline\x03\x02")
	})
}

func TestOnlineStatusFromStatus(t *testing.T) {
	assert.Equal(t, "online", onlineStatusFromStatus("offline"))
	assert.Equal(t, "online", onlineStatusFromStatus("offline (Last online 3 hr. ago)"))
	assert.Equal(t, "online: Working", onlineStatusFromStatus("offline: Working"))
	assert.Equal(t, "online: Working", onlineStatusFromStatus("offline (Last online 3 hr. ago, local time: 06:10): Working"))
	assert.Equal(t, "online", onlineStatusFromStatus("away"))
	assert.Equal(t, "online", onlineStatusFromStatus("away (Last online 1 hr. ago)"))
	assert.Equal(t, "online: Working", onlineStatusFromStatus("away: Working"))
	assert.Equal(t, "online: Working", onlineStatusFromStatus("away (Last online 1 hr. ago, local time: 06:10): Working"))
}

func TestAntiIdleStepExitsOnContextCancelWhileStatusMuHeld(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMatrix}
	u, _ := newTestUserBridge(t, "", br)

	u.statusMu.Lock()
	defer u.statusMu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	done := make(chan time.Duration, 1)

	go func() {
		done <- u.antiIdleStep(ctx, br, time.Minute, true)
	}()

	select {
	case got := <-done:
		assert.Equal(t, time.Minute, got)
	case <-time.After(time.Second):
		t.Fatal("antiIdleStep blocked on statusMu after context cancellation")
	}

	br.mu.Lock()
	statusCalls := len(br.statusCalls)
	br.mu.Unlock()
	assert.Zero(t, statusCalls)
}

func TestCmdAwayNilBridgeDoesNotPanic(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	u.eventLoopMutex.Lock()
	u.br = nil
	u.eventLoopMutex.Unlock()

	err := CmdAway(u.Srv, u, &irc.Message{Command: irc.AWAY, Trailing: "brb"})
	if err != nil {
		t.Fatalf("CmdAway(away) returned error: %v", err)
	}

	assert.True(t, u.away.Load())

	err = CmdAway(u.Srv, u, &irc.Message{Command: irc.AWAY})
	if err != nil {
		t.Fatalf("CmdAway(unaway) returned error: %v", err)
	}

	assert.False(t, u.away.Load())
}
