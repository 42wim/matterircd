package irckit

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/sorcix/irc"
	"github.com/stretchr/testify/assert"
)

// #3: IRC-formatted login sent to a pruned/inactive service bot must neither be
// rewritten by Irc2Markdown nor leak credentials in debug/error logs.
func TestPrunedServiceBotIRCFormattedLoginRedacted(t *testing.T) {
	u, rc := newRecordingTestUserBridge(t, "", &replayTestBridge{protocol: serviceSlack})

	srv, ok := u.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	// Simulate post-login pruning of inactive service bots (e.g. mattermost pruned after Slack login).
	srv.removeService(serviceMattermost)

	_, exists := srv.HasUser(serviceMattermost)
	if exists {
		t.Fatal("expected mattermost service bot to be pruned")
	}

	logBuf := setupTraceLogBuffer(t)
	_ = rc.take()

	msg := &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{serviceMattermost},
		Trailing: "\x02login\x02 myserver myteam alice supersecretpw",
	}

	srv.runDecodedCommand(u, cmdJob{msg: msg})

	assert.NotContains(t, msg.Trailing, "**login**", "pruned service target must bypass Irc2Markdown")
	assert.NotContains(t, logBuf.String(), "supersecretpw", "credentials must be redacted from logs")
	assert.NotContains(t, rc.take(), "supersecretpw", "credentials must not be echoed in errors")
}

// #4: Failed Connect() must run Quit, drain DecodeCh synchronously, and wait for
// any service commands spawned during the post-welcome window while holding an
// active session slot so WaitActiveSessions does not unblock prematurely.
func TestFailedHandshakeWaitsForServiceCommandsAndDrainsDecode(t *testing.T) {
	prevClients := activeClients.Load()

	t.Cleanup(func() {
		activeClients.Store(prevClients)
	})

	cfg := loadCachedTestConfig(t, "")
	cmdEntered := make(chan struct{})
	releaseCmd := make(chan struct{})

	cmds := DefaultCommands()
	cmds.Add(Handler{
		Command:   "XBLOCKSVC",
		MinParams: 0,
		Call: func(_ Server, u *User, _ *irc.Message) error {
			u.serviceWg.Go(func() {
				close(cmdEntered)
				<-releaseCmd
			})

			return nil
		},
	})

	srv := ServerConfig{
		Name:     "matterircd",
		Version:  "test",
		Commands: cmds,
	}.Server()

	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()

	u := NewUserBridge(serverConn, srv, cfg, nil)

	connectDone := make(chan error, 1)

	go func() {
		connectDone <- srv.Connect(u)
	}()

	// Drain server welcome frames in the background so net.Pipe writes never stall.
	go func() {
		_, _ = io.Copy(io.Discard, clientConn)
	}()

	_, err := clientConn.Write([]byte("NICK alice\r\nUSER alice 0 * :Alice\r\n"))
	if err != nil {
		t.Fatal(err)
	}

	// Send a command during the 500ms post-welcome drain window that spawns a tracked
	// service goroutine, then close the client socket to force ErrHandshakeFailed.
	time.Sleep(50 * time.Millisecond)

	_, err = clientConn.Write([]byte("XBLOCKSVC\r\n"))
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-cmdEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("post-welcome command did not start")
	}

	_ = clientConn.Close()

	// Neither Connect nor WaitActiveSessions may complete while the service command is still running.
	select {
	case err = <-connectDone:
		t.Fatalf("Connect returned before service command drained: %v", err)
	case <-time.After(120 * time.Millisecond):
	}

	waitCtx, cancelWait := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancelWait()

	waitErr := WaitActiveSessions(waitCtx)
	if !errors.Is(waitErr, context.DeadlineExceeded) {
		t.Fatalf("WaitActiveSessions must stay blocked during failed-handshake service drain, got: %v", waitErr)
	}

	close(releaseCmd)

	select {
	case err = <-connectDone:
		if !errors.Is(err, ErrHandshakeFailed) {
			t.Fatalf("expected ErrHandshakeFailed, got: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Connect did not return after service command completed")
	}

	if u.ctx.Err() == nil {
		t.Fatal("failed handshake must cancel user context")
	}

	// DecodeCh must already be drained and closed before Connect returns.
	select {
	case _, ok := <-u.DecodeCh:
		assert.False(t, ok, "DecodeCh must be closed when Connect returns")
	case <-time.After(time.Second):
		t.Fatal("DecodeCh was not drained and closed")
	}

	waitDoneCtx, cancelDone := context.WithTimeout(t.Context(), time.Second)
	defer cancelDone()

	err = WaitActiveSessions(waitDoneCtx)
	if err != nil {
		t.Fatalf("WaitActiveSessions failed after drain: %v", err)
	}

	assert.Equal(t, prevClients, activeClients.Load(), "failed handshake must decrement activeClients")
}

type plainChannelNameBridge struct {
	*replayTestBridge

	names map[string]string
}

func (b *plainChannelNameBridge) GetChannelName(_ context.Context, id string) string {
	if name, ok := b.names[id]; ok {
		return name
	}

	return id
}

// #5: LogExcludeChannels must suppress debug/trace/wire logs for unjoined channels
// routed to &messages even when the bridge does not implement IsLogExcludedChannelID
// and the channel has not yet been registered in s.channels.
func TestLogExcludeChannelsOnMessagesFastPath(t *testing.T) {
	const tomlCfg = "[mattermost]\nShowOnlyJoined = false\nJoinExclude = [\".*\"]\nLogExcludeChannels = [\"#secret\"]\n"

	br := &plainChannelNameBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		names:            map[string]string{"ch-secret": "#secret"},
	}

	u, rc := newRecordingTestUserBridge(t, tomlCfg, br.replayTestBridge)
	u.setBridgeLocked(br)

	if srv, ok := u.Srv.(*server); ok {
		srv.u = u
	}

	// Ensure the channel is not pre-registered in s.channels.
	_, preExists := u.Srv.HasChannel("ch-secret")
	if preExists {
		t.Fatal("expected ch-secret to be unregistered initially")
	}

	logBuf := setupTraceLogBuffer(t)
	_ = rc.take()

	alice := &bridge.UserInfo{Nick: "alice", Username: "alice", User: "u-alice", Host: "chat.example"}

	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "ch-secret",
		ChannelType: "O",
		Sender:      alice,
		MessageID:   "m-secret-1",
		Text:        "top-secret-body",
	}))

	msgOut := rc.take()
	assert.Contains(t, msgOut, "PRIVMSG &messages ")
	assert.Contains(t, msgOut, "top-secret-body")
	assert.NotContains(t, logBuf.String(), "top-secret-body")

	// Also verify FileEvent on an uncached unjoined channel routed to &messages.
	br.names["ch-secret-file"] = "#secret"

	assert.True(t, u.handleFileEvent(br, 0, &bridge.FileEvent{
		ChannelID:   "ch-secret-file",
		ChannelType: "O",
		Sender:      alice,
		MessageID:   "m-secret-file-1",
		Files:       []*bridge.File{{Name: "secret-plan.pdf", URL: "https://example.com/secret-plan.pdf"}},
	}))

	fileOut := rc.take()
	assert.Contains(t, fileOut, "PRIVMSG &messages ")
	assert.Contains(t, fileOut, "secret-plan.pdf")
	assert.NotContains(t, logBuf.String(), "secret-plan.pdf")
}

// #6 & A5: &messages fallback and CollapseScrollback must sanitize '!' and '@'
// in raw room/channel IDs so IRC prefixes remain syntactically valid.
func TestMessagesAndCollapseScrollbackSanitizeIRCPrefix(t *testing.T) {
	const tomlCfg = "[matrix]\nShowOnlyJoined = false\nJoinExclude = [\".*\"]\nCollapseScrollback = true\n"

	br := &plainChannelNameBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMatrix},
		names: map[string]string{
			"!room:matrix.org": "!room:matrix.org",
			"12345@g.us":       "12345@g.us",
		},
	}

	u, rc := newRecordingTestUserBridge(t, tomlCfg, br.replayTestBridge)
	u.setBridgeLocked(br)

	if srv, ok := u.Srv.(*server); ok {
		srv.u = u
	}

	_ = rc.take()

	alice := &bridge.UserInfo{Nick: "alice", Username: "alice", User: "u-alice", Host: "matrix.org"}

	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "!room:matrix.org",
		ChannelType: "O",
		Sender:      alice,
		MessageID:   "m-1",
		Text:        "hello from matrix room",
	}))

	assert.True(t, u.handleFileEvent(br, 0, &bridge.FileEvent{
		ChannelID:   "12345@g.us",
		ChannelType: "O",
		Sender:      alice,
		MessageID:   "m-2",
		Files:       []*bridge.File{{Name: "photo.jpg", URL: "https://example.com/photo.jpg"}},
	}))

	dispatchHistoricalEvent(u.sessionContext(), u, br, nil, &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			ChannelID: "!room:matrix.org",
			Sender:    alice,
			MessageID: "m-3",
			Text:      "scrollback line",
			CreateAt:  1700000000000,
		},
	}, "", nil, false)

	raw := rc.take()
	checked := 0

	for line := range strings.SplitSeq(raw, "\r\n") {
		if !strings.Contains(line, "PRIVMSG &messages ") {
			continue
		}

		parsed := irc.ParseMessage(line)
		if parsed == nil || parsed.Prefix == nil {
			t.Fatalf("invalid IRC line or missing prefix: %q", line)
		}

		assert.NotContains(t, parsed.Name, "!")
		assert.NotContains(t, parsed.Name, "@")
		assert.NotContains(t, parsed.User, "!")
		assert.NotContains(t, parsed.User, "@")

		checked++
	}

	assert.Equal(t, 3, checked, "expected 3 &messages PRIVMSG lines, got output:\n%s", raw)
}

type blockingStatusBridge struct {
	*replayTestBridge

	enteredOnce sync.Once
	entered     chan struct{}
	release     chan struct{}
	ctxCanceled atomic.Bool
}

func (b *blockingStatusBridge) StatusUser(ctx context.Context, _ string) (string, error) {
	b.enteredOnce.Do(func() {
		close(b.entered)
	})

	select {
	case <-ctx.Done():
		b.ctxCanceled.Store(true)
		<-b.release

		return "", ctx.Err()
	case <-b.release:
		return statusOnline, nil
	}
}

// #7: loginTo's initial status sync must run inside enterSyncTask(br) so
// stopSyncWorkers cancels it and waits for it to finish before Logout.
func TestSyncInitialStatusForTrackedByStopSyncWorkers(t *testing.T) {
	t.Parallel()

	br := &blockingStatusBridge{
		replayTestBridge: &replayTestBridge{
			protocol: serviceMattermost,
			me:       &bridge.UserInfo{Nick: "me", User: "u-me", Me: true},
		},
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}

	u, _ := newRecordingTestUserBridge(t, "SyncAwayStatus = true\n", br.replayTestBridge)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br)
	u.beginBridgeSessionLocked()
	u.eventLoopMutex.Unlock()

	syncDone := make(chan struct{})

	go func() {
		defer close(syncDone)

		u.syncInitialStatusFor(br)
	}()

	select {
	case <-br.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("StatusUser was not invoked")
	}

	stopDone := make(chan struct{})

	go func() {
		defer close(stopDone)

		u.stopSyncWorkers()
	}()

	assert.Eventually(t, br.ctxCanceled.Load, time.Second, 5*time.Millisecond, "stopSyncWorkers must cancel initial StatusUser ctx")

	// stopSyncWorkers must stay blocked until StatusUser exits.
	select {
	case <-stopDone:
		t.Fatal("stopSyncWorkers returned while StatusUser was still running")
	case <-time.After(80 * time.Millisecond):
	}

	close(br.release)

	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("stopSyncWorkers did not finish after StatusUser exited")
	}

	<-syncDone
}

// #8: loadRepliedThreadsFor must clear stale entries and bind repliedBridge even
// when the new protocol's BoltDB has no saved entries, and stale-bridge mutations
// must not overwrite repliedBridge across bridge switches.
func TestRepliedThreadsBridgeSwitchAndEmptyLoadIsolation(t *testing.T) {
	t.Parallel()

	const tomlCfg = "[mattermost]\nHighlightRepliedThreads = \"true\"\n[matrix]\nHighlightRepliedThreads = \"true\"\n"

	brA := &replayTestBridge{protocol: serviceMattermost}
	brB := &replayTestBridge{protocol: serviceMatrix}

	u, _ := newTestUserBridge(t, tomlCfg, brA)
	u.addRepliedThread("ch-a", "thread-a")

	if !u.isRepliedThread("ch-a", "thread-a") {
		t.Fatal("expected ch-a/thread-a to be tracked")
	}

	// Simulate loginTo switching to brB (teardown cleared u.br, initBridgeDB calls
	// loadRepliedThreadsFor before setBridgeLocked(brB)) when brB's DB is empty.
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(nil)
	u.eventLoopMutex.Unlock()

	u.loadRepliedThreadsFor(brB, serviceMatrix)

	u.repliedMu.Lock()
	boundBridge := u.repliedBridge
	dirty := u.repliedDirty
	u.repliedMu.Unlock()

	assert.Equal(t, brB, boundBridge, "empty DB load must bind repliedBridge to new bridge")
	assert.False(t, dirty)
	assert.False(t, u.isRepliedThread("ch-a", "thread-a"), "empty DB load must clear previous bridge threads")

	u.eventLoopMutex.Lock()
	u.setBridgeLocked(brB)
	u.eventLoopMutex.Unlock()

	u.addRepliedThread("!room:example.org", "$root-b")

	if !u.isRepliedThread("!room:example.org", "$root-b") {
		t.Fatal("expected !room:example.org/$root-b to be tracked")
	}

	// Stale load for brA while brB is active must not overwrite brB's cache or repliedBridge.
	u.loadRepliedThreadsFor(brA, serviceMattermost)
	assert.True(t, u.isRepliedThread("!room:example.org", "$root-b"))

	// Mismatched repliedBridge vs currentBridge must prevent clobbering across a concurrent switch.
	u.repliedMu.Lock()
	u.repliedBridge = brA
	u.repliedMu.Unlock()

	u.addRepliedThread("!room:example.org", "$should-not-mutate")
	assert.False(t, u.isRepliedThread("!room:example.org", "$should-not-mutate"))

	removed, err := u.removeRepliedThreads("!room:example.org", nil)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, 0, removed)

	svc := newStage4bServiceUser()
	u.repliedClear(svc, []string{"*"})
	assert.True(t, u.isRepliedThread("!room:example.org", "$root-b"))
}

// #9: applyGhostUpdate must preserve existing Username and Roles when an incoming
// partial profile update leaves those fields empty.
func TestApplyGhostUpdatePreservesUsernameAndRoles(t *testing.T) {
	t.Parallel()

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newRecordingTestUserBridge(t, "", br)

	ghost := u.createUserFromInfo(&bridge.UserInfo{
		Nick:     "alice",
		Username: "alice.real",
		User:     "u-alice",
		Ident:    "alice.real",
		Host:     "chat.example",
		Roles:    "system_admin",
	})
	assert.Equal(t, "alice.real", ghost.getUsername())
	assert.Equal(t, "system_admin", ghost.getRoles())

	// Partial update (e.g. display/nick change with empty Username and Roles) must preserve both.
	u.applyGhostUpdate(ghost, &bridge.UserInfo{
		Nick:     "alice2",
		User:     "u-alice",
		Username: "",
		Roles:    "",
	})

	assert.Equal(t, "alice2", ghost.getNick())
	assert.Equal(t, "alice.real", ghost.getUsername())
	assert.Equal(t, "system_admin", ghost.getRoles())

	// Non-empty values still update cleanly.
	u.applyGhostUpdate(ghost, &bridge.UserInfo{
		Nick:     "alice2",
		User:     "u-alice",
		Username: "alice.new",
		Roles:    "member",
	})

	assert.Equal(t, "alice.new", ghost.getUsername())
	assert.Equal(t, "member", ghost.getRoles())
}
