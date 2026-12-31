package irckit

import (
	"bufio"
	"context"
	"errors"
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

	// Escaped or interior-quoted malformed login commands must still be recognized as sensitive
	// so neither Debug logs nor handleServiceBot's format-error echo leak the password.
	for _, trailing := range []string{
		`\login myserver myteam alice "escapedsecretpw`,
		`l"og"in myserver myteam alice "escapedsecretpw`,
	} {
		logBuf.Reset()

		escapedMsg := &irc.Message{
			Command:  irc.PRIVMSG,
			Params:   []string{serviceSlack},
			Trailing: trailing,
		}
		srv.runDecodedCommand(u, cmdJob{msg: escapedMsg})
		u.waitServiceCommands()

		escapedOut := rc.take()
		assert.Contains(t, escapedOut, "login command is improperly formatted")
		assert.NotContains(t, logBuf.String(), "escapedsecretpw", "malformed login must be redacted from logs")
		assert.NotContains(t, escapedOut, "escapedsecretpw", "malformed login must not be echoed by handleServiceBot")
	}

	// Consecutive lines sent through Decode() to a pruned service bot within PasteBufferTimeout
	// must never be merged in the paste buffer (which would hide "login" after a newline).
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()

	cfg := loadCachedTestConfig(t, "")
	decodeSrv := ServerConfig{Name: "matterircd", Version: "test"}.Server()

	decodeSrvReal, ok := decodeSrv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	decodeSrvReal.removeService(serviceMattermost)

	decodeUser := NewUserBridge(serverConn, decodeSrv, cfg, nil)
	decodeUser.setBridgeLocked(&replayTestBridge{protocol: serviceSlack})

	decodeDone := make(chan struct{})

	logBuf.Reset()

	go func() {
		defer close(decodeDone)

		decodeUser.Decode()
	}()

	_, err := clientConn.Write([]byte("PRIVMSG mattermost :help\r\nPRIVMSG mattermost :login srv team alice pastedsecretpw\r\n"))
	if err != nil {
		t.Fatal(err)
	}

	var decoded []*irc.Message

	deadline := time.After(2 * time.Second)

	for len(decoded) < 2 {
		select {
		case m, ok := <-decodeUser.DecodeCh:
			if !ok {
				t.Fatal("DecodeCh closed early")
			}

			if m != nil {
				decoded = append(decoded, m)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for decoded messages (got %d)", len(decoded))
		}
	}

	_ = clientConn.Close()

	for range decodeUser.DecodeCh {
		// drain
	}

	<-decodeDone

	assert.Equal(t, "help", decoded[0].Trailing, "first message to pruned service bot must flush immediately")
	assert.Equal(t, "login srv team alice pastedsecretpw", decoded[1].Trailing)
	assert.NotContains(t, logBuf.String(), "pastedsecretpw", "pasted login to pruned service bot must not leak in Decode logs")
}

func startMOTDDrain(conn net.Conn) <-chan struct{} {
	motdDone := make(chan struct{})

	go func() {
		var once sync.Once

		sc := bufio.NewScanner(conn)
		for sc.Scan() {
			if strings.Contains(sc.Text(), " 376 ") {
				once.Do(func() { close(motdDone) })
			}
		}
	}()

	return motdDone
}

func waitForSignal(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()

	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func writeLineOrFatal(t *testing.T, conn net.Conn, line string) {
	t.Helper()

	_, err := conn.Write([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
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

	// Drain server welcome frames and signal once RPL_ENDOFMOTD (376) arrives
	// so XBLOCKSVC is deterministically sent during handshake's post-welcome drain window.
	motdDone := startMOTDDrain(clientConn)

	writeLineOrFatal(t, clientConn, "NICK alice\r\nUSER alice 0 * :Alice\r\n")
	waitForSignal(t, motdDone, "RPL_ENDOFMOTD during handshake")

	writeLineOrFatal(t, clientConn, "XBLOCKSVC\r\n")
	waitForSignal(t, cmdEntered, "post-welcome command start")

	_ = clientConn.Close()

	// Neither Connect nor WaitActiveSessions may complete while the service command is still running.
	select {
	case err := <-connectDone:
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
	case err := <-connectDone:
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

	err := WaitActiveSessions(waitDoneCtx)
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
	assert.NotContains(t, logBuf.String(), "Joining now", "ghost-join trace log must respect LogExcludeChannels")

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

	// User/text-only MessageFilter on an unregistered excluded channel must also suppress
	// "Filtering channel/file message" debug logs even when isFilteredTargetText returns resolvedChan="".
	const filterCfg = "[mattermost]\nShowOnlyJoined = false\nJoinExclude = [\".*\"]\nLogExcludeChannels = [\"#secret\"]\n" +
		"[[mattermost.MessageFilter]]\nChannel = \"*\"\nUser = \"alice\"\nMatch = \"secret-spam\"\n"

	brFilter := &plainChannelNameBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		names:            map[string]string{"ch-secret-filt": "#secret"},
	}

	uFilter, rcFilter := newRecordingTestUserBridge(t, filterCfg, brFilter.replayTestBridge)
	uFilter.setBridgeLocked(brFilter)

	logBuf.Reset()

	_ = rcFilter.take()

	assert.True(t, uFilter.handleChannelMessageEvent(brFilter, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "ch-secret-filt",
		ChannelType: "O",
		Sender:      alice,
		MessageID:   "m-secret-filt-1",
		Text:        "secret-spam payload",
	}))
	assert.Empty(t, rcFilter.take())
	assert.NotContains(t, logBuf.String(), "Filtering channel message")

	assert.True(t, uFilter.handleFileEvent(brFilter, 0, &bridge.FileEvent{
		ChannelID:   "ch-secret-filt",
		ChannelType: "O",
		Sender:      alice,
		MessageID:   "m-secret-filt-2",
		Files:       []*bridge.File{{Name: "secret-spam.txt", URL: "https://example.com/secret-spam.txt"}},
	}))
	assert.Empty(t, rcFilter.take())
	assert.NotContains(t, logBuf.String(), "Filtering file message")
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
	calls       atomic.Int32
}

func (b *blockingStatusBridge) StatusUser(ctx context.Context, _ string) (string, error) {
	b.calls.Add(1)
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
	assert.Equal(t, int32(1), br.calls.Load(), "canceled syncInitialStatusFor must not issue a second StatusUser call")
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

	// While u.br is still nil (between initBridgeDB and setBridgeLocked(brB)), concurrent
	// mutations observing br==nil must not clear or dirty brB's preloaded replied cache.
	u.repliedMu.Lock()
	u.repliedThreads["!room:example.org"] = []string{"$persisted-b"}
	u.repliedDirty = false
	u.repliedMu.Unlock()

	svc := newStage4bServiceUser()

	u.addRepliedThread("!room:example.org", "$stale-nil-add")
	u.repliedClear(svc, []string{"*"})
	u.clearChannelState("!room:example.org")

	removedNil, err := u.removeRepliedThreads("!room:example.org", nil)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, 0, removedNil)
	assert.True(t, u.isRepliedThread("!room:example.org", "$persisted-b"), "nil currentBridge must not wipe preloaded brB replied threads")

	u.repliedMu.Lock()
	dirtyDuringNil := u.repliedDirty
	u.repliedMu.Unlock()
	assert.False(t, dirtyDuringNil, "nil currentBridge mutations must not mark brB replied cache dirty")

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

	// Nil currentBridge AND nil repliedBridge (post-logout/reset) must still reject replied mutations,
	// and initBridgeDB with db == nil must still clear stale entries and bind repliedBridge.
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(nil)
	u.eventLoopMutex.Unlock()
	u.clearRepliedThreadsCache()

	u.addRepliedThread("ch-a", "thread-after-logout")
	assert.False(t, u.isRepliedThread("ch-a", "thread-after-logout"), "nil bridge must not add replied threads after logout")

	u.repliedClear(svc, []string{"*"})

	u.repliedMu.Lock()
	dirtyAfterNilClear := u.repliedDirty
	u.repliedMu.Unlock()
	assert.False(t, dirtyAfterNilClear, "nil bridge repliedClear must not dirty cache")

	// Simulate stale entry before initBridgeDB with db == nil: initBridgeDB must still clear and bind brB.
	u.repliedMu.Lock()
	u.repliedThreads["ch-stale"] = []string{"stale-root"}
	u.repliedDirty = true
	u.repliedMu.Unlock()

	err = u.initBridgeDB(brB, serviceMatrix)
	if err != nil {
		t.Fatal(err)
	}

	assert.False(t, u.isRepliedThread("ch-stale", "stale-root"), "initBridgeDB with db==nil must clear stale entries")

	u.repliedMu.Lock()
	boundNoDB := u.repliedBridge
	dirtyNoDB := u.repliedDirty
	u.repliedMu.Unlock()
	assert.Equal(t, brB, boundNoDB)
	assert.False(t, dirtyNoDB)

	// Stale caller holding brA after brB is active must NOT mutate brB's replied threads or channel state.
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(brB)
	u.eventLoopMutex.Unlock()

	u.addRepliedThreadFor(brB, "!room:example.org", "$root-b2")
	u.setMsgLast("!room:example.org", "$msg-b", "")

	u.addRepliedThreadFor(brA, "!room:example.org", "$stale-from-a")
	assert.False(t, u.isRepliedThread("!room:example.org", "$stale-from-a"))

	removedStale, err := u.removeRepliedThreadsFor(brA, "!room:example.org", nil)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, 0, removedStale)

	// Stale removeRepliedThreadsFor with rawIDs must also return early before resolving brB's short IDs.
	u.recordSeenID("!room:example.org", "abc11111111111111111111111", false)
	u.recordSeenID("!room:example.org", "abc22222222222222222222222", false)

	removedStaleIDs, err := u.removeRepliedThreadsFor(brA, "", []string{"abc"})
	if err != nil {
		t.Fatalf("stale brA removeRepliedThreadsFor must not surface brB short-ID ambiguity: %v", err)
	}

	assert.Equal(t, 0, removedStaleIDs)

	u.clearChannelStateFor(brA, "!room:example.org")
	u.clearChannelStateFor(nil, "!room:example.org")
	assert.True(t, u.isRepliedThread("!room:example.org", "$root-b2"), "stale brA/nil clearChannelStateFor must not remove brB replied threads")

	u.msgLastMutex.RLock()
	lastMsgB := u.msgLast["!room:example.org"]
	u.msgLastMutex.RUnlock()
	assert.Equal(t, "$msg-b", lastMsgB[0], "stale brA/nil clearChannelStateFor must not clear brB msgLast")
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

	// Self-update setting u.Roles must not leak across bridge logout/login (resetClientIdentity/setIdentity).
	u.setIdentity(&bridge.UserInfo{User: "u-mm-admin", Username: "admin", Host: "mm.example", Roles: "system_admin"})
	assert.Equal(t, "system_admin", u.getRoles())

	u.applyGhostUpdate(u, &bridge.UserInfo{User: "u-mm-admin", Roles: "system_admin bot"})
	assert.Equal(t, "system_admin bot", u.getRoles())

	_, restored := u.resetClientIdentity()
	assert.True(t, restored)
	assert.Empty(t, u.getRoles(), "resetClientIdentity must clear self Roles")

	u.applyGhostUpdate(u, &bridge.UserInfo{User: "u-mm-admin", Roles: "system_admin"})
	assert.Equal(t, "system_admin", u.getRoles())

	u.setIdentity(&bridge.UserInfo{User: "u-slack", Username: "me", Host: "slack.com", Roles: ""})
	assert.Empty(t, u.getRoles(), "setIdentity must overwrite self Roles with the new bridge's roles")
}
