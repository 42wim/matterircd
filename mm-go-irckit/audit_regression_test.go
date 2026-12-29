package irckit

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/sorcix/irc"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

type auditMockBridge struct {
	replayTestBridge

	lastViewedAt  map[string]int64
	memberSet     map[string]bool
	nickCalls     []string
	typingTargets []string
	typingCh      chan string
}

func (b *auditMockBridge) GetLastViewedAt(_ context.Context, channelID string) int64 {
	if b.lastViewedAt != nil {
		return b.lastViewedAt[channelID]
	}

	return 0
}

func (b *auditMockBridge) IsChannelMember(channelID string) bool {
	if b.memberSet != nil {
		return b.memberSet[channelID]
	}

	return true
}

func (b *auditMockBridge) StatusUsers(_ context.Context) (map[string]string, error) {
	return map[string]string{}, nil
}

func (b *auditMockBridge) IsOnline(_ string) bool {
	return true
}

func (b *auditMockBridge) Nick(_ context.Context, name string) error {
	b.mu.Lock()
	b.nickCalls = append(b.nickCalls, name)
	b.mu.Unlock()

	return nil
}

func (b *auditMockBridge) SendTyping(_ context.Context, target string) {
	b.mu.Lock()
	b.typingTargets = append(b.typingTargets, target)
	b.mu.Unlock()

	if b.typingCh != nil {
		select {
		case b.typingCh <- target:
		default:
		}
	}
}

type captureAuditConn struct {
	mu   sync.Mutex
	msgs []*irc.Message
}

func (c *captureAuditConn) Encode(m *irc.Message) error {
	c.mu.Lock()
	cp := *m
	c.msgs = append(c.msgs, &cp)
	c.mu.Unlock()

	return nil
}

func (c *captureAuditConn) Decode() (*irc.Message, error) {
	return nil, io.EOF
}

func (c *captureAuditConn) Close() error                       { return nil }
func (c *captureAuditConn) SetWriteDeadline(_ time.Time) error { return nil }
func (c *captureAuditConn) LocalAddr() net.Addr                { return nil }
func (c *captureAuditConn) RemoteAddr() net.Addr               { return nil }
func (c *captureAuditConn) ResolveHost() string                { return "localhost" }

func (c *captureAuditConn) snapshot() []*irc.Message {
	c.mu.Lock()
	defer c.mu.Unlock()

	out := make([]*irc.Message, len(c.msgs))
	copy(out, c.msgs)

	return out
}

func TestLoginInProgressNilToUserDoesNotPanic(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	rec := &captureAuditConn{}
	u.Conn = rec
	u.inprogress.Store(true)

	login(u, nil, []string{"srv", "team", "alice", "secret"}, serviceMattermost)

	msgs := rec.snapshot()
	if len(msgs) == 0 {
		t.Fatal("expected server notice when login is already in progress")
	}

	assert.Equal(t, irc.NOTICE, msgs[0].Command)
	assert.Contains(t, msgs[0].Trailing, "login or logout in progress")
}

func TestNilEventAndUserGuardsDoNotPanic(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMatrix}
	u, _ := newTestUserBridge(t, "[matrix]\n", br)

	rec := &captureAuditConn{}
	u.Conn = rec
	u.createLoginServices()

	u.MsgUser(nil, "ignored")
	assert.Nil(t, u.createUserFromInfo(nil))
	assert.Nil(t, u.updateUserFromInfo(nil))

	u.handleChannelInviteEvent(br, &bridge.ChannelInviteEvent{
		ChannelID: "room1",
		Name:      "Lobby",
		Inviter:   nil,
	})

	assert.True(t, u.handleDirectMessageEvent(br, 0, &bridge.DirectMessageEvent{Sender: nil}))
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "ch1",
		Sender:    nil,
		Text:      "system line",
	}))
	assert.True(t, u.handleFileEvent(br, 0, &bridge.FileEvent{
		ChannelID: "ch1",
		Sender:    &bridge.UserInfo{User: "u2", Nick: "bob"},
		Files:     []*bridge.File{nil},
	}))
	u.handleTyping(br, &bridge.TypingEvent{Sender: nil})

	err := u.msgSpoofDMTime(&bridge.UserInfo{Me: true}, nil, "note to self", "")
	if err != nil {
		t.Fatalf("msgSpoofDMTime failed: %v", err)
	}

	msgs := rec.snapshot()

	foundInvite := false
	foundNotice := false

	for _, m := range msgs {
		if m.Command == irc.INVITE && len(m.Params) == 2 && m.Params[1] == "#room1" {
			foundInvite = true
		}

		if m.Command == irc.PRIVMSG && strings.Contains(m.Trailing, "someone invited you to the room Lobby") {
			foundNotice = true
		}
	}

	assert.True(t, foundInvite, "expected INVITE with server prefix fallback")
	assert.True(t, foundNotice, "expected invite notice mentioning 'someone'")
}

func TestCredentialRedactionAllPaths(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	rec := &captureAuditConn{}
	u.Conn = rec
	u.createLoginServices()

	svc, ok := u.Srv.HasUser(serviceMattermost)
	if !ok {
		t.Fatal("mattermost service user missing")
	}

	// Malformed quoted login must never echo the password back to the user.
	u.handleServiceBot(serviceMattermost, svc, `login srv team user "unclosed-super-secret`)

	for _, m := range rec.snapshot() {
		assert.NotContains(t, m.Trailing, "unclosed-super-secret")
	}

	// Inactive service bot targeted via PRIVMSG must still redact msg.Trailing before returning ERR_NOSUCHNICK.
	inactiveMsg := &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{serviceSlack},
		Trailing: "login xoxp-inactive-secret-token",
	}

	err := CmdPrivMsg(u.Srv, u, inactiveMsg)
	if err != nil {
		t.Fatalf("CmdPrivMsg failed: %v", err)
	}

	assert.Equal(t, "<redacted>", inactiveMsg.Trailing)

	// incomingLogLine and redactIncomingMsg must handle IRCv3 tags, quoted login, service alias, and PASS.
	cases := []*irc.Message{
		{
			Command:  "@+draft/thread=123",
			Params:   []string{irc.PRIVMSG, serviceMattermost},
			Trailing: "login srv team user tagged-secret-pw",
		},
		{
			Command:  irc.PRIVMSG,
			Params:   []string{serviceSlack},
			Trailing: `"login" xoxp-quoted-secret`,
		},
		{
			Command:  irc.PRIVMSG,
			Params:   []string{serviceAlias},
			Trailing: "login user alias-secret",
		},
		{
			Command: irc.PASS,
			Params:  []string{"srv", "team", "user", "pass-secret"},
		},
		{
			Command:  irc.PASS,
			Trailing: "trailing-pass-secret",
		},
	}

	for _, msg := range cases {
		logLine := incomingLogLine(msg)
		assert.NotContains(t, logLine, "secret")

		redacted := redactIncomingMsg(msg)
		assert.NotContains(t, redacted.String(), "secret")
	}
}

func TestUserInfoConcurrentAccessRaceAndRekey(t *testing.T) {
	br := &auditMockBridge{
		replayTestBridge: replayTestBridge{
			protocol: serviceMattermost,
			me: &bridge.UserInfo{
				User:        "remote-user-42",
				Nick:        "alice",
				MentionKeys: []string{"@team-alpha"},
			},
		},
	}
	u, _ := newTestUserBridge(t, "[mattermost]\nShowMentions = true\n", &br.replayTestBridge)
	u.Conn = &captureAuditConn{}
	u.eventLoopMutex.Lock()
	u.br = br
	u.eventLoopMutex.Unlock()

	srv, ok := u.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	// Re-register u under its initial handshake ID so rekeyUser exercises map migration.
	srv.Lock()
	srv.users[u.ID()] = u
	srv.indexUserNickLocked(u)
	srv.Unlock()

	oldID := u.ID()
	u.initBridgeIdentity(br)

	_, hasOld := srv.HasUserID(oldID)
	gotNew, hasNew := srv.HasUserID("remote-user-42")

	assert.False(t, hasOld)
	assert.True(t, hasNew)
	assert.Equal(t, u, gotNew)

	// Service bot collision must not overwrite the service bot.
	u.createLoginServices()

	slackBot, hasSlack := srv.HasUserID(serviceSlack)
	assert.True(t, hasSlack)

	brCollide := &replayTestBridge{
		protocol: serviceMattermost,
		me:       &bridge.UserInfo{User: serviceSlack, Nick: "alice"},
	}
	u.initBridgeIdentity(brCollide)

	gotSlack, _ := srv.HasUserID(serviceSlack)
	assert.Equal(t, slackBot, gotSlack)

	// Concurrent nick/info updates and reads must be race-free.
	ghost := u.createUserFromInfo(&bridge.UserInfo{
		User:     "ghost-1",
		Nick:     "bob",
		Username: "bob",
		Host:     "mm.local",
		Roles:    "system_user",
	})

	ch := srv.Channel("race-ch")
	_ = ch.Join(u)
	_ = ch.Join(ghost)

	var wg sync.WaitGroup

	wg.Go(func() {
		for i := range 50 {
			if i%2 == 0 {
				srv.RenameUser(u, "alice1")
			} else {
				srv.RenameUser(u, "alice2")
			}
		}
	})

	wg.Go(func() {
		for i := range 50 {
			nick := "bob1"
			role := "system_admin"

			if i%2 == 1 {
				nick = "bob2"
				role = "system_user"
			}

			u.updateUserFromInfo(&bridge.UserInfo{
				User:     "ghost-1",
				Nick:     nick,
				Username: nick,
				Roles:    role,
			})
		}
	})

	wg.Go(func() {
		for range 50 {
			_ = u.Prefix()
			_ = u.ID()
			_ = u.applyShowMentions("ping @team-alpha")
			_ = ch.Names()
			_, _ = srv.HasUser("bob1")
			_ = CmdWho(srv, u, &irc.Message{Command: irc.WHO, Params: []string{ch.String()}})
			_ = CmdWhois(srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{ghost.getNick()}})
		}
	})

	wg.Wait()
}

func TestGetChannelSinceDoesNotDropUnreadDMOrNewChannel(t *testing.T) {
	t.Parallel()

	now := time.Now().UnixMilli()
	cutoff := now - (7 * 24 * time.Hour).Milliseconds()
	serverSince := now - (2 * time.Hour).Milliseconds()
	globalSince := now - (1 * time.Hour).Milliseconds()
	lastPost := now - (5 * time.Minute).Milliseconds()

	br := &auditMockBridge{
		replayTestBridge: replayTestBridge{
			protocol: serviceMattermost,
			isDMChannelName: func(name string) bool {
				return strings.HasPrefix(name, "dm-")
			},
		},
		lastViewedAt: map[string]int64{
			"dm-with-server": serverSince,
			"dm-new":         0,
			"pub-new":        0,
		},
	}

	u, _ := newTestUserBridge(t, "[mattermost]\nReplayStrategy = \"hybrid\"\n", &br.replayTestBridge)
	u.eventLoopMutex.Lock()
	u.br = br
	u.eventLoopMutex.Unlock()

	// DM not in BoltDB with valid serverSince must keep serverSince (not LastPostAt).
	since, src, inDB := u.getChannelSinceFor(context.Background(), br, &bridge.ChannelInfo{
		ID:         "dm-with-server",
		Name:       "dm-with-server",
		DM:         true,
		LastPostAt: lastPost,
	}, cutoff)
	assert.Equal(t, serverSince, since)
	assert.Equal(t, replayStrategyServer, src)
	assert.False(t, inDB)

	// Unseen DM with serverSince == 0 must fall back to globalSince, not LastPostAt.
	u.saveGlobalLastEventTime(globalSince)

	since, src, inDB = u.getChannelSinceFor(context.Background(), br, &bridge.ChannelInfo{
		ID:         "dm-new",
		Name:       "dm-new",
		DM:         true,
		LastPostAt: lastPost,
	}, cutoff)
	assert.Equal(t, globalSince, since)
	assert.Equal(t, "global-event-fallback", src)
	assert.False(t, inDB)

	// Server strategy with serverSince == 0 and no global event must return cutoff, not LastPostAt.
	uSrv, _ := newTestUserBridge(t, "[mattermost]\nReplayStrategy = \"server\"\n", &br.replayTestBridge)
	uSrv.eventLoopMutex.Lock()
	uSrv.br = br
	uSrv.eventLoopMutex.Unlock()

	since, src, inDB = uSrv.getChannelSinceFor(context.Background(), br, &bridge.ChannelInfo{
		ID:         "pub-new",
		Name:       "pub-new",
		LastPostAt: lastPost,
	}, cutoff)
	assert.Equal(t, cutoff, since)
	assert.Equal(t, replaySourceCutoffFallback, src)
	assert.False(t, inDB)
}

func TestUnjoinedChannelEventsDoNotAdvanceLastViewed(t *testing.T) {
	t.Parallel()

	const (
		chUnjoined = "unjoined"
		chJoined   = "joined"
	)

	br := &auditMockBridge{
		replayTestBridge: replayTestBridge{
			protocol: serviceMattermost,
		},
		memberSet: map[string]bool{
			chUnjoined: false,
			chJoined:   true,
		},
	}

	u, db := newTestUserBridge(t, "[mattermost]\nJoinExclude = [\"#unjoined\"]\nShowOnlyJoined = true\n", &br.replayTestBridge)
	u.eventLoopMutex.Lock()
	u.br = br
	u.eventLoopMutex.Unlock()

	_ = u.Srv.Channel(chJoined).Join(u)

	bob := &bridge.UserInfo{User: "u-bob", Nick: "bob", Host: "mm.local"}
	ts := time.Now().UnixMilli()

	// Unjoined channel member add/remove/topic/reaction must NOT advance BoltDB lastViewedAt.
	status, _ := u.handleChannelAddEventFor(br, 0, &bridge.ChannelAddEvent{
		ChannelID: chUnjoined,
		Added:     []*bridge.UserInfo{bob},
		CreateAt:  ts,
	})
	assert.Equal(t, dispatchOK, status)
	assert.True(t, u.handleChannelRemoveEvent(0, &bridge.ChannelRemoveEvent{
		ChannelID: chUnjoined,
		Removed:   []*bridge.UserInfo{bob},
		CreateAt:  ts,
	}))
	assert.True(t, u.handleChannelTopicEvent(0, &bridge.ChannelTopicEvent{
		ChannelID: chUnjoined,
		UserID:    bob.User,
		Text:      "new topic",
	}))
	assert.True(t, u.handleReactionEvent(br, 0, &bridge.ReactionAddEvent{
		ChannelID:   chUnjoined,
		ChannelType: "O",
		Sender:      bob,
		MessageID:   "m1",
		Reaction:    "+1",
	}))

	u.flushLastViewedAt()
	tsUnjoined, foundUnjoined := readSavedLastViewed(t, db, u, chUnjoined)
	assert.False(t, foundUnjoined)
	assert.Zero(t, tsUnjoined)

	// HideReactions on an unjoined channel must also not advance BoltDB lastViewedAt.
	uHide, dbHide := newTestUserBridge(t, "[mattermost]\nJoinExclude = [\"#unjoined\"]\nHideReactions = true\n", &br.replayTestBridge)
	uHide.eventLoopMutex.Lock()
	uHide.br = br
	uHide.eventLoopMutex.Unlock()

	assert.True(t, uHide.handleReactionEvent(br, 0, &bridge.ReactionAddEvent{
		ChannelID:   chUnjoined,
		ChannelType: "O",
		Sender:      bob,
		MessageID:   "m1",
		Reaction:    "+1",
	}))
	uHide.flushLastViewedAt()
	tsHide, foundHide := readSavedLastViewed(t, dbHide, uHide, chUnjoined)
	assert.False(t, foundHide)
	assert.Zero(t, tsHide)

	// Joined channel member add DOES advance BoltDB lastViewedAt.
	status, _ = u.handleChannelAddEventFor(br, 0, &bridge.ChannelAddEvent{
		ChannelID: chJoined,
		Added:     []*bridge.UserInfo{bob},
		CreateAt:  ts,
	})
	assert.Equal(t, dispatchOK, status)
	u.flushLastViewedAt()
	tsJoined, foundJoined := readSavedLastViewed(t, db, u, chJoined)
	assert.True(t, foundJoined)
	assert.Equal(t, ts, tsJoined)
}

func TestWriteIRCMessageSanitizesCRLFAndNUL(t *testing.T) {
	nc := &countingNetConn{}
	c := newConn(nc)

	msg := &irc.Message{
		Prefix: &irc.Prefix{
			Name: "bad nick\r\n",
			User: "u\x001 name",
			Host: "h\nost name",
		},
		Command:  "@time=2026-12-20T00:00:00.000Z PRIVMSG\r\n",
		Params:   []string{"#chan\r\nINJECT", "0.37.0 (abc)"},
		Trailing: "hello\r\nQUIT :injected\x00world",
	}

	err := c.Encode(msg)
	if err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	raw, _, _ := nc.snapshot()
	assert.True(t, strings.HasSuffix(raw, "\r\n"))

	body := strings.TrimSuffix(raw, "\r\n")
	assert.NotContains(t, body, "\r")
	assert.NotContains(t, body, "\n")
	assert.NotContains(t, body, "\x00")
	assert.True(t, strings.HasPrefix(body, ":bad_nick__!u_1_name@h_ost_name @time=2026-12-20T00:00:00.000Z PRIVMSG"))
	assert.Contains(t, body, "#chan__INJECT 0.37.0_(abc) :hello  QUIT :injected world")
}

func TestHandshakePostWelcomeEOFAbortsBeforePassLogin(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[mattermost]\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	srv, ok := NewServer("matterircd").(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	clientConn, serverConn := net.Pipe()

	u := NewUserNet(serverConn)
	u.Srv = srv
	u.cfg = cfg

	done := make(chan error, 1)

	go func() {
		done <- srv.handshake(u)
	}()

	_, err = io.WriteString(clientConn, "PASS srv team user secret\r\nNICK alice\r\nUSER alice 0 * :Alice\r\n")
	if err != nil {
		t.Fatalf("write handshake: %v", err)
	}

	// Drain the welcome burst through RPL_ENDOFMOTD so handshake enters postWelcomeLoop,
	// then close the client socket so postWelcomeLoop receives EOF (nil msg).
	reader := bufio.NewReader(clientConn)

	for {
		line, readErr := reader.ReadString('\n')
		if readErr != nil {
			t.Fatalf("read welcome burst: %v", readErr)
		}

		if strings.Contains(line, " "+irc.RPL_ENDOFMOTD+" ") {
			break
		}
	}

	_ = clientConn.Close()

	select {
	case hsErr := <-done:
		if !errors.Is(hsErr, ErrHandshakeFailed) {
			t.Fatalf("expected ErrHandshakeFailed, got %v", hsErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handshake did not abort on post-welcome EOF")
	}

	assert.False(t, u.inprogress.Load(), "PASS login must not have started after EOF")
}

func TestNickValidationReservedServiceAndUserCollision(t *testing.T) {
	br := &auditMockBridge{
		replayTestBridge: replayTestBridge{protocol: serviceMattermost},
	}
	u, _ := newTestUserBridge(t, "", &br.replayTestBridge)

	rec := &captureAuditConn{}
	u.Conn = rec
	u.createLoginServices()

	srv, ok := u.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	srv.config.MaxNickLen = 6

	u.eventLoopMutex.Lock()
	u.br = br
	u.eventLoopMutex.Unlock()

	// CmdNick must reject reserved service nicks and invalid nicks BEFORE calling br.Nick.
	assert.NoError(t, CmdNick(srv, u, &irc.Message{Command: irc.NICK, Params: []string{serviceMattermost}}))
	assert.NoError(t, CmdNick(srv, u, &irc.Message{Command: irc.NICK, Params: []string{"bad nick"}}))
	assert.Empty(t, br.nickCalls)

	// UTF-8 truncation must not split multi-byte runes.
	assert.Equal(t, "éé", truncateNick("éééé", 5))

	// Client connecting with USER slack must disambiguate instead of clobbering the slack service bot.
	slackBot, ok := srv.HasUserID(serviceSlack)
	assert.True(t, ok)

	client := NewUser(&captureAuditConn{})
	client.Nick = "carol"
	client.User = serviceSlack
	assert.True(t, srv.add(client))
	assert.Equal(t, "~"+serviceSlack, client.getUser())

	gotBot, _ := srv.HasUserID(serviceSlack)
	assert.Equal(t, slackBot, gotBot)
}

func TestTagMsgActiveTypingFilter(t *testing.T) {
	assert.True(t, isActiveTypingTag("@+typing=active"))
	assert.True(t, isActiveTypingTag("@+draft/typing=active;+draft/thread=abc"))
	assert.False(t, isActiveTypingTag("@+typing=done"))
	assert.False(t, isActiveTypingTag("@+typing=paused"))
	assert.False(t, isActiveTypingTag("@+draft/reply=abc"))
	assert.False(t, isActiveTypingTag(""))

	typingCh := make(chan string, 4)
	br := &auditMockBridge{
		replayTestBridge: replayTestBridge{protocol: serviceMattermost},
		typingCh:         typingCh,
	}

	srv, ok := NewServer("matterircd").(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	u := NewUser(&captureAuditConn{})
	u.Srv = srv
	u.Nick = testBridgeUser
	u.User = testBridgeUser
	u.eventLoopMutex.Lock()
	u.br = br
	u.eventLoopMutex.Unlock()

	done := make(chan struct{})

	go func() {
		defer close(done)

		srv.handle(u)
	}()

	msgs := []*irc.Message{
		{Command: "@+typing=done", Params: []string{"TAGMSG", "#general"}},
		{Command: "@+typing=paused", Params: []string{"TAGMSG", "#general"}},
		{Command: "@+typing=active", Params: []string{"TAGMSG", "#general"}},
	}

	for _, m := range msgs {
		u.DecodeCh <- m
	}

	select {
	case target := <-typingCh:
		assert.Equal(t, "#general", target)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for active TAGMSG typing dispatch")
	}

	close(u.DecodeCh)
	<-done

	br.mu.Lock()
	targets := append([]string(nil), br.typingTargets...)
	br.mu.Unlock()

	assert.Equal(t, []string{"#general"}, targets)
}

func TestSessionScopedCallbacksIgnoreStaleSession(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	u.eventLoopMutex.Lock()
	u.beginBridgeSessionLocked()
	staleGen := u.bridgeSessionGen
	u.beginBridgeSessionLocked()
	currentGen := u.bridgeSessionGen
	u.eventLoopMutex.Unlock()

	assert.False(t, u.isBridgeSessionCurrent(staleGen))
	assert.True(t, u.isBridgeSessionCurrent(currentGen))

	// Stale callback must exit immediately without waiting for loginReady or syncing.
	done := make(chan struct{})

	go func() {
		defer close(done)

		u.addUsersToChannelsFor(staleGen)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stale addUsersToChannelsFor blocked instead of returning immediately")
	}
}

func TestDormancyFilterPreservesReplayFailedAndUnknownLastPostAt(t *testing.T) {
	oldTS := time.Now().Add(-60 * 24 * time.Hour).UnixMilli()
	replayed := make(chan string, 4)

	br := &auditMockBridge{
		replayTestBridge: replayTestBridge{
			protocol: serviceSignal,
			channels: []*bridge.ChannelInfo{
				{ID: "sig-grp", Name: "sig-grp", LastPostAt: 0},
				{ID: "failed-pub", Name: "failed-pub", LastPostAt: oldTS},
			},
			getReplayEvents: func(_ context.Context, channelID string, _ int64) []*bridge.Event {
				replayed <- channelID

				return []*bridge.Event{}
			},
		},
	}

	u, _ := newTestUserBridge(t, "[signal]\nLazyJoin = true\nLazyJoinDuration = \"24h\"\n", &br.replayTestBridge)
	u.eventLoopMutex.Lock()
	u.br = br
	u.eventLoopMutex.Unlock()

	// Seed replayFailed on old channel so reconnect retries it despite dormancy.
	gen := u.markPendingReplay([]*bridge.ChannelInfo{{ID: "failed-pub"}})
	u.finishPendingReplay(gen, "failed-pub", true, oldTS, nil)

	u.markLoginReady()
	u.addUsersToChannels()

	got := make(map[string]bool)

	for range 2 {
		select {
		case id := <-replayed:
			got[id] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for replay; got %v", got)
		}
	}

	assert.True(t, got["sig-grp"], "channel with unknown LastPostAt == 0 must not be dormancy-skipped")
	assert.True(t, got["failed-pub"], "channel with replayFailed must not be dormancy-skipped")

	u.stopSyncWorkers()
	u.stopEventLoop()
}

func TestGetMessageChannelUserFallsBackWhenNotMember(t *testing.T) {
	br := &auditMockBridge{
		replayTestBridge: replayTestBridge{
			protocol: serviceMattermost,
			getChannelUsers: func(_ context.Context, _ string) ([]*bridge.UserInfo, error) {
				return nil, errors.New("not allowed")
			},
		},
		memberSet: map[string]bool{
			"ch-foreign": false,
		},
	}

	u, _ := newTestUserBridge(t, "", &br.replayTestBridge)
	u.eventLoopMutex.Lock()
	u.br = br
	u.eventLoopMutex.Unlock()

	ch, _ := u.getMessageChannelUser(br, "ch-foreign", &bridge.UserInfo{User: "u2", Nick: "bob"})
	assert.Equal(t, "&messages", ch.ID())
}

func TestHandleFileEventUpdatesCursorsAndDecoratesMessages(t *testing.T) {
	const (
		chJoined   = "ch-joined"
		chUnjoined = "ch-unjoined"
	)

	br := &auditMockBridge{
		replayTestBridge: replayTestBridge{protocol: serviceMattermost},
		memberSet: map[string]bool{
			chJoined:   true,
			chUnjoined: false,
		},
	}

	u, db := newTestUserBridge(t, "[mattermost]\nJoinExclude = [\"#ch-unjoined\"]\nShowOnlyJoined = false\n", &br.replayTestBridge)
	rec := &captureAuditConn{}
	u.Conn = rec
	u.eventLoopMutex.Lock()
	u.br = br
	u.eventLoopMutex.Unlock()

	_ = u.Srv.Channel(chJoined).Join(u)

	bob := &bridge.UserInfo{User: "u-bob", Nick: "bob", Host: "mm.local"}
	ts := time.Now().UnixMilli()

	// Joined channel file event updates BoltDB cursor and lastEventTime.
	assert.True(t, u.handleFileEvent(br, 0, &bridge.FileEvent{
		ChannelID:   chJoined,
		ChannelType: "O",
		Sender:      bob,
		MessageID:   "file-msg-1",
		CreateAt:    ts,
		Files:       []*bridge.File{{Name: "a.txt", URL: "https://example.com/a.txt", Size: 2048}},
	}))

	u.flushLastViewedAt()
	tsSaved, foundSaved := readSavedLastViewed(t, db, u, chJoined)
	assert.True(t, foundSaved)
	assert.Equal(t, ts, tsSaved)
	assert.Equal(t, ts, u.lastEventTime.Load())

	// Unjoined channel file event with ShowOnlyJoined=false routes to &messages with nick/#channel prefix.
	assert.True(t, u.handleFileEvent(br, 0, &bridge.FileEvent{
		ChannelID:   chUnjoined,
		ChannelType: "O",
		Sender:      bob,
		MessageID:   "file-msg-2",
		CreateAt:    ts + 1000,
		Files:       []*bridge.File{{Name: "b.txt", URL: "https://example.com/b.txt", Size: 1024}},
	}))

	foundDecorated := false

	for _, m := range rec.snapshot() {
		if m.Command == irc.PRIVMSG && len(m.Params) == 1 && m.Params[0] == "&messages" &&
			m.Prefix != nil && strings.HasPrefix(m.Name, "bob/") {
			foundDecorated = true
		}
	}

	assert.True(t, foundDecorated, "expected decorated nick/#channel prefix in &messages for unjoined file event")
}

func TestCTCPActionSuffixWrappingAndReplay(t *testing.T) {
	br := &auditMockBridge{
		replayTestBridge: replayTestBridge{
			protocol: serviceMattermost,
			isDMChannelName: func(name string) bool {
				return name == "dm-bob"
			},
			getDMUser: func(_ context.Context, _ string) *bridge.UserInfo {
				return &bridge.UserInfo{User: "u-bob", Nick: "bob", Host: "mm.local"}
			},
		},
	}

	u, _ := newTestUserBridge(t, "MaxLineLength = 60\nHardLineSplit = true\n[mattermost]\nSuffixContext = true\n", &br.replayTestBridge)
	rec := &captureAuditConn{}
	u.Conn = rec
	u.eventLoopMutex.Lock()
	u.br = br
	u.eventLoopMutex.Unlock()

	// handleMessageThreadContext SuffixContext must insert suffix before the closing \x01.
	brCfg := &config.BridgeConfig{SuffixContext: true}
	gotText, gotPrefix, gotSuffix, gotShow, gotMaxLen := u.handleMessageThreadContext(brCfg, "ch1", "post123", "", "posted", "\x01ACTION waves hello\x01")
	assert.Empty(t, gotPrefix)
	assert.NotEmpty(t, gotSuffix)
	assert.False(t, gotShow)
	assert.Positive(t, gotMaxLen)
	assert.True(t, strings.HasPrefix(gotText, "\x01ACTION waves hello "))
	assert.True(t, strings.HasSuffix(gotText, "\x01"))
	assert.Contains(t, gotText, "post123")

	// Long CTCP action in DM must wrap cleanly with intact \x01ACTION ... \x01 on every emitted line.
	longAction := "\x01ACTION " + strings.Repeat("word ", 25) + "\x01"
	bob := &bridge.UserInfo{User: "u-bob", Nick: "bob", Host: "mm.local"}
	me := &bridge.UserInfo{User: testBridgeUser, Nick: testBridgeUser, Me: true}

	assert.True(t, u.handleDirectMessageEvent(br, 0, &bridge.DirectMessageEvent{
		ChannelID: "dm-bob",
		Sender:    bob,
		Receiver:  me,
		MessageID: "dm-act-1",
		Text:      longAction,
		Event:     "posted",
	}))

	dmLines := 0

	for _, m := range rec.snapshot() {
		if m.Command == irc.PRIVMSG && strings.Contains(m.Trailing, "word") {
			dmLines++

			assert.True(t, strings.HasPrefix(m.Trailing, "\x01ACTION "), "missing ACTION prefix on DM line: %q", m.Trailing)
			assert.True(t, strings.HasSuffix(m.Trailing, "\x01"), "missing CTCP terminator on DM line: %q", m.Trailing)
		}
	}

	assert.Greater(t, dmLines, 1, "expected long DM action to wrap into multiple CTCP ACTION lines")

	// Long CTCP action in replayHistoryEvents must also preserve \x01ACTION ... \x01 on every line.
	rec2 := &captureAuditConn{}
	u.Conn = rec2

	br.getReplayEvents = func(_ context.Context, _ string, _ int64) []*bridge.Event {
		return []*bridge.Event{{
			Type: "direct_message",
			Data: &bridge.DirectMessageEvent{
				ChannelID: "dm-bob",
				Sender:    bob,
				Receiver:  me,
				MessageID: "dm-act-2",
				CreateAt:  time.Now().UnixMilli(),
				Text:      longAction,
			},
		}}
	}

	_, ok := u.replayHistoryEvents(context.Background(), br, &bridge.ChannelInfo{ID: "dm-bob", Name: "dm-bob", DM: true}, 1, "test", false, false, 0)
	assert.True(t, ok)

	replayLines := 0

	for _, m := range rec2.snapshot() {
		if m.Command == irc.PRIVMSG && strings.Contains(m.Trailing, "word") {
			replayLines++

			assert.True(t, strings.HasPrefix(m.Trailing, "\x01ACTION "), "missing ACTION prefix on replay line: %q", m.Trailing)
			assert.True(t, strings.HasSuffix(m.Trailing, "\x01"), "missing CTCP terminator on replay line: %q", m.Trailing)
		}
	}

	assert.Greater(t, replayLines, 1, "expected long replayed action to wrap into multiple CTCP ACTION lines")
}

func TestGlobalLastEventTimeMonotonicAndShortValueGuard(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, db := newTestUserBridge(t, "", br)

	newer := int64(2_000_000)
	older := int64(1_000_000)

	u.saveGlobalLastEventTime(newer)
	u.resetSavedGlobalLastEvent()
	u.saveGlobalLastEventTime(older)

	assert.Equal(t, newer, u.getGlobalLastEventTime(), "saveGlobalLastEventTime must not regress newer DB timestamp")

	// Write corrupt <8 byte values and verify neither reader panics.
	bucket := u.dbBucketNameFor(serviceMattermost)
	protoKey := []byte("__global_last_event_" + serviceMattermost + "__")

	err := db.Update(func(tx *bolt.Tx) error {
		b, err2 := tx.CreateBucketIfNotExists(bucket)
		if err2 != nil {
			return err2
		}

		err2 = b.Put([]byte("corrupt-ch"), []byte{1, 2, 3})
		if err2 != nil {
			return err2
		}

		return b.Put(protoKey, []byte{4, 5})
	})
	if err != nil {
		t.Fatalf("seed corrupt values: %v", err)
	}

	_ = db.View(func(tx *bolt.Tx) error {
		val, found := readSavedSinceFromBuckets(tx.Bucket(bucket), nil, "corrupt-ch")
		assert.Zero(t, val)
		assert.False(t, found)

		return nil
	})

	assert.Zero(t, u.getGlobalLastEventTime())

	// Also verify a valid 8-byte value reads back cleanly.
	err = db.Update(func(tx *bolt.Tx) error {
		buf := make([]byte, 8)
		binary.LittleEndian.PutUint64(buf, uint64(2_000_000))

		return tx.Bucket(bucket).Put(protoKey, buf)
	})
	if err != nil {
		t.Fatalf("restore valid value: %v", err)
	}

	assert.Equal(t, newer, u.getGlobalLastEventTime())
}

func TestRekeyAndRenameUserPreserveServiceBotsAndDepartedUsers(t *testing.T) {
	srv, ok := ServerConfig{Name: "test.irc"}.Server().(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	slackSvc := &User{UserInfo: &bridge.UserInfo{Nick: serviceSlack, User: serviceSlack, Host: serviceName}}
	matrixSvc := &User{UserInfo: &bridge.UserInfo{Nick: serviceMatrix, User: serviceMatrix, Host: serviceName}}

	srv.Add(slackSvc)
	srv.Add(matrixSvc)

	rec := &captureAuditConn{}
	u := NewUser(rec)
	u.UserInfo = &bridge.UserInfo{Nick: "alice", User: "alice", Host: "client"}
	srv.Add(u)

	// Bridge 1 identity collides with slack service bot: rekeyUser must keep slackSvc intact.
	oldID := u.setIdentity(&bridge.UserInfo{User: serviceSlack})
	srv.rekeyUser(u, oldID)

	gotSlack, ok := srv.HasUserID(serviceSlack)
	assert.True(t, ok)
	assert.Same(t, slackSvc, gotSlack)

	// /NICK after a rekey collision must NOT overwrite slackSvc in s.users.
	assert.True(t, srv.RenameUser(u, "alice2"))

	gotSlack, ok = srv.HasUserID(serviceSlack)
	assert.True(t, ok)
	assert.Same(t, slackSvc, gotSlack)

	// Bridge 2 identity collides with matrix service bot: restoring u must use its actual
	// key ("alice"), NOT oldID ("slack"), keeping both service bots intact.
	oldID2 := u.setIdentity(&bridge.UserInfo{User: serviceMatrix})
	srv.rekeyUser(u, oldID2)

	gotSlack, ok = srv.HasUserID(serviceSlack)
	assert.True(t, ok)
	assert.Same(t, slackSvc, gotSlack)

	gotMatrix, ok := srv.HasUserID(serviceMatrix)
	assert.True(t, ok)
	assert.Same(t, matrixSvc, gotMatrix)

	// Once removed, RenameUser must fail and must not resurrect the departed user.
	srv.Quit(u, "bye")
	assert.False(t, srv.RenameUser(u, "ghosted"))

	_, resurrected := srv.HasUser("ghosted")
	assert.False(t, resurrected)
}

func TestChannelAndScrollbackMultilineCTCPActionFraming(t *testing.T) {
	t.Parallel()

	for _, hardSplit := range []bool{false, true} {
		name := "HardLineSplit=false"
		if hardSplit {
			name = "HardLineSplit=true"
		}

		t.Run(name, func(t *testing.T) {
			br := &replayTestBridge{protocol: serviceMattermost}

			tomlCfg := "HardLineSplit = false\n"
			if hardSplit {
				tomlCfg = "HardLineSplit = true\n"
			}

			u, _ := newTestUserBridge(t, tomlCfg, br)
			rec := &captureAuditConn{}
			u.Conn = rec

			ch := u.Srv.Channel("ch-action")
			_ = ch.Join(u)

			bob := &bridge.UserInfo{User: "u-bob", Nick: "bob", Host: "mm.local"}
			ev := &bridge.ChannelMessageEvent{
				ChannelID: "ch-action",
				Sender:    bob,
				Text:      "\x01ACTION first action line\nsecond action line\x01",
				MessageID: "act-1",
			}

			assert.True(t, u.handleChannelMessageEvent(br, 0, ev))

			var got []string

			for _, m := range rec.snapshot() {
				if m.Command == irc.PRIVMSG && len(m.Params) > 0 && m.Params[0] == ch.String() {
					got = append(got, m.Trailing)
				}
			}

			assert.Len(t, got, 2)

			for _, line := range got {
				assert.True(t, strings.HasPrefix(line, "\x01ACTION "), "missing ACTION prefix: %q", line)
				assert.True(t, strings.HasSuffix(line, "\x01"), "missing CTCP terminator: %q", line)
			}
		})
	}

	t.Run("scrollback multiline action preserves CTCP envelope per line", func(t *testing.T) {
		br := &replayTestBridge{protocol: serviceMattermost}
		u, _ := newTestUserBridge(t, "[mattermost]\nCollapseScrollback = true\n", br)
		rec := &captureAuditConn{}
		u.Conn = rec

		bobUser := NewUser(nil)
		bobUser.UserInfo = &bridge.UserInfo{User: "u-bob", Nick: "bob", Host: "mm.local", Ghost: true}
		u.Srv.Add(bobUser)

		bob := &bridge.UserInfo{User: "u-bob", Nick: "bob", Host: "mm.local"}
		dispatchHistoricalEvent(u.sessionContext(), u, br, nil, &bridge.Event{
			Type: "direct_message",
			Data: &bridge.DirectMessageEvent{
				ChannelID: "dm-bob",
				Sender:    bob,
				Receiver:  u.UserInfo,
				Text:      "\x01ACTION scroll line one\nscroll line two\x01",
				MessageID: "sb-1",
			},
		}, "bob", nil, false)

		var got []string

		for _, m := range rec.snapshot() {
			if m.Command == irc.PRIVMSG && strings.Contains(m.Trailing, "scroll line") {
				got = append(got, m.Trailing)
			}
		}

		assert.Len(t, got, 2)

		for _, line := range got {
			assert.True(t, strings.HasPrefix(line, "\x01ACTION "), "missing ACTION prefix on scrollback: %q", line)
			assert.True(t, strings.HasSuffix(line, "\x01"), "missing CTCP terminator on scrollback: %q", line)
		}
	})
}

func TestCTCPActionShowContextMulti(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		tomlCfg string
		check   func(t *testing.T, line string)
	}{
		{
			name:    "prefix",
			tomlCfg: "[mattermost]\nPrefixContext = true\nShowContextMulti = true\n",
			check: func(t *testing.T, line string) {
				t.Helper()
				assert.True(t, strings.HasPrefix(line, "\x01ACTION ["), "expected prefix inside ACTION: %q", line)
				assert.Contains(t, line, "act-multi")
				assert.True(t, strings.HasSuffix(line, "\x01"), "expected closing CTCP delimiter: %q", line)
			},
		},
		{
			name:    "suffix",
			tomlCfg: "[mattermost]\nSuffixContext = true\nShowContextMulti = true\n",
			check: func(t *testing.T, line string) {
				t.Helper()
				assert.True(t, strings.HasPrefix(line, "\x01ACTION "), "expected ACTION prefix: %q", line)
				assert.Contains(t, line, "act-multi")
				assert.True(t, strings.HasSuffix(line, "]\x01"), "expected suffix before closing CTCP delimiter: %q", line)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			br := &replayTestBridge{protocol: serviceMattermost}
			u, _ := newTestUserBridge(t, tc.tomlCfg, br)
			rec := &captureAuditConn{}
			u.Conn = rec

			ch := u.Srv.Channel("ch-multi-act")
			_ = ch.Join(u)

			bob := &bridge.UserInfo{User: "u-bob", Nick: "bob", Host: "mm.local"}
			ev := &bridge.ChannelMessageEvent{
				ChannelID: "ch-multi-act",
				Sender:    bob,
				Text:      "\x01ACTION multi one\nmulti two\x01",
				MessageID: "act-multi",
				Event:     "posted",
			}

			assert.True(t, u.handleChannelMessageEvent(br, 0, ev))

			var got []string

			for _, m := range rec.snapshot() {
				if m.Command == irc.PRIVMSG && len(m.Params) > 0 && m.Params[0] == ch.String() {
					got = append(got, m.Trailing)
				}
			}

			assert.Len(t, got, 2)

			for _, line := range got {
				tc.check(t, line)
			}
		})
	}
}

func TestConcurrentGhostCreationReturnsCanonicalPointer(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	const workers = 16

	results := make([]*User, workers)
	start := make(chan struct{})

	var wg sync.WaitGroup

	for i := range workers {
		wg.Add(1)

		go func(idx int) {
			defer wg.Done()

			<-start

			switch idx % 3 {
			case 0:
				batch := u.CreateUsersFromInfo([]*bridge.UserInfo{
					{User: "u-shared", Nick: "alice", Host: "mm.local"},
				})
				if len(batch) == 1 {
					results[idx] = batch[0]
				}
			case 1:
				results[idx] = u.createUserFromInfo(&bridge.UserInfo{
					User: "u-shared",
					Nick: "alice",
					Host: "mm.local",
				})
			default:
				results[idx] = u.updateUserFromInfo(&bridge.UserInfo{
					User: "u-shared",
					Nick: "alice",
					Host: "mm.local",
				})
			}
		}(i)
	}

	close(start)
	wg.Wait()

	canonical, ok := u.Srv.HasUserID("u-shared")
	assert.True(t, ok)
	assert.NotNil(t, canonical)

	for i, got := range results {
		assert.Same(t, canonical, got, "worker %d returned non-canonical ghost pointer", i)
	}
}

func TestBuildServerTimeCommandSanitizesPrefixAndLogLevelRace(t *testing.T) {
	cmd := buildServerTimeCommand("@time=2026-12-21T00:00:00.000Z", &irc.Prefix{
		Name: "bad nick\r\n",
		User: "bad user\x00",
		Host: "bad host",
	}, irc.PRIVMSG)

	assert.Equal(t, "@time=2026-12-21T00:00:00.000Z :bad_nick__!bad_user_@bad_host PRIVMSG", cmd)
	assert.Equal(t, "@time=2026-12-21T00:00:00.000Z PRIVMSG", buildServerTimeCommand("@time=2026-12-21T00:00:00.000Z", nil, irc.PRIVMSG))

	origLevel := LogLevel

	t.Cleanup(func() { SetLogLevel(origLevel) })

	var wg sync.WaitGroup

	for i := range 8 {
		wg.Add(1)

		go func(idx int) {
			defer wg.Done()

			for range 50 {
				if idx%2 == 0 {
					SetLogLevel("debug")
				} else {
					SetLogLevel("info")
				}

				_ = IsDebugLevel()
			}
		}(i)
	}

	wg.Wait()
}

type nilMeChannelBridge struct {
	*replayTestBridge

	lastLookup string
}

func (b *nilMeChannelBridge) GetMe() *bridge.UserInfo {
	return nil
}

func (b *nilMeChannelBridge) GetChannelID(_ context.Context, name, _ string) string {
	b.lastLookup = name
	if name == "#general" {
		return "ch-general"
	}

	return ""
}

func (b *nilMeChannelBridge) NormalizePostID(id string) string {
	return id
}

func (b *nilMeChannelBridge) Logout(_ context.Context) error {
	return nil
}

func TestRepliedNilGetMeCredsRaceAndTeardownResetsAway(t *testing.T) {
	br := &nilMeChannelBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
	}
	u, _ := newTestUserBridge(t, "", br.replayTestBridge)
	rec := &captureAuditConn{}
	u.Conn = rec
	u.eventLoopMutex.Lock()
	u.br = br
	u.eventLoopMutex.Unlock()

	svcBot := NewUser(nil)
	svcBot.UserInfo = &bridge.UserInfo{Nick: serviceMattermost, User: serviceMattermost, Host: serviceName, Ghost: true}

	// Must not panic when br.GetMe() returns nil and must preserve '#' for GetChannelID.
	repliedCmd(u, svcBot, []string{"#general"}, serviceMattermost)
	assert.Equal(t, "#general", br.lastLookup)

	br.lastLookup = ""

	repliedCmd(u, svcBot, []string{"clear", "#general"}, serviceMattermost)
	assert.Equal(t, "#general", br.lastLookup)

	// Concurrent setCredentials and resolveServicePostID must be race-free.
	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			for range 50 {
				u.setCredentials(bridge.Credentials{Server: "mm.example.com", Team: "ops"})
			}
		})

		wg.Go(func() {
			for range 50 {
				_, _, _ = resolveServicePostID(u, serviceMattermost, "https://mm.example.com/ops/pl/12345678901234567890123456")
			}
		})
	}

	wg.Wait()

	// teardownPreviousBridge must reset u.away matching logoutFrom.
	u.away.Store(true)
	assert.True(t, u.teardownPreviousBridge())
	assert.False(t, u.away.Load())
}
