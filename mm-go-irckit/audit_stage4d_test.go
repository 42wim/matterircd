package irckit

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/sorcix/irc"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

type stage4dHandshakeConn struct {
	mu      sync.Mutex
	inMsgs  []*irc.Message
	outMsgs []string
	capEnd  chan struct{}
	closed  atomic.Bool
}

func (c *stage4dHandshakeConn) Decode() (*irc.Message, error) {
	c.mu.Lock()
	if len(c.inMsgs) > 0 {
		m := c.inMsgs[0]
		c.inMsgs = c.inMsgs[1:]
		c.mu.Unlock()

		return m, nil
	}
	c.mu.Unlock()

	if c.capEnd != nil {
		<-c.capEnd

		c.mu.Lock()
		if len(c.inMsgs) > 0 {
			m := c.inMsgs[0]
			c.inMsgs = c.inMsgs[1:]
			c.mu.Unlock()

			return m, nil
		}
		c.mu.Unlock()
	}

	return nil, errors.New("EOF")
}

func (c *stage4dHandshakeConn) Encode(m *irc.Message) error {
	c.mu.Lock()
	c.outMsgs = append(c.outMsgs, m.String())
	c.mu.Unlock()

	return nil
}

func (c *stage4dHandshakeConn) Close() error {
	c.closed.Store(true)

	return nil
}

func (c *stage4dHandshakeConn) ResolveHost() string {
	return testResolveHost
}

func (c *stage4dHandshakeConn) SetWriteDeadline(time.Time) error {
	return nil
}

func (c *stage4dHandshakeConn) snapshotOut() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	out := make([]string, len(c.outMsgs))
	copy(out, c.outMsgs)

	return out
}

type stage4dCmdBridge struct {
	*replayTestBridge

	mu           sync.Mutex
	invited      [][2]string
	kicked       [][2]string
	parted       []string
	partErr      map[string]error
	nickCalls    []string
	nickErr      error
	modified     [][2]string
	searchUsers  []*bridge.UserInfo
	replaySinces []int64
	postsByID    map[string]*bridge.QuotedPost
	getPostCalls int
	getPostsCall int
	onGetPost    func()
}

func (b *stage4dCmdBridge) Invite(_ context.Context, channelID, username string) error {
	b.mu.Lock()
	b.invited = append(b.invited, [2]string{channelID, username})
	b.mu.Unlock()

	return nil
}

func (b *stage4dCmdBridge) Kick(_ context.Context, channelID, username string) error {
	b.mu.Lock()
	b.kicked = append(b.kicked, [2]string{channelID, username})
	b.mu.Unlock()

	return nil
}

func (b *stage4dCmdBridge) Part(_ context.Context, channelID string) error {
	b.mu.Lock()
	b.parted = append(b.parted, channelID)
	err := b.partErr[channelID]
	b.mu.Unlock()

	return err
}

func (b *stage4dCmdBridge) Nick(_ context.Context, name string) error {
	b.mu.Lock()
	b.nickCalls = append(b.nickCalls, name)
	err := b.nickErr
	b.mu.Unlock()

	return err
}

func (b *stage4dCmdBridge) ModifyPost(_ context.Context, msgID, text string) error {
	b.mu.Lock()
	b.modified = append(b.modified, [2]string{msgID, text})
	b.mu.Unlock()

	return nil
}

func (b *stage4dCmdBridge) GetPost(_ context.Context, _, postID string) (*bridge.QuotedPost, error) {
	b.mu.Lock()
	b.getPostCalls++
	cb := b.onGetPost

	var p *bridge.QuotedPost
	if b.postsByID != nil {
		p = b.postsByID[postID]
	}

	b.mu.Unlock()

	if cb != nil {
		cb()
	}

	if p != nil {
		return p, nil
	}

	return nil, errors.New("not found")
}

func (b *stage4dCmdBridge) GetPosts(_ context.Context, _ string, _ int) []*bridge.Event {
	b.mu.Lock()
	b.getPostsCall++
	b.mu.Unlock()

	return nil
}

func (b *stage4dCmdBridge) SearchUsers(_ context.Context, _ string) ([]*bridge.UserInfo, error) {
	return b.searchUsers, nil
}

func (b *stage4dCmdBridge) GetChannelID(_ context.Context, name, _ string) string {
	for _, ch := range b.channels {
		if ch.Name == name || "#"+ch.Name == name {
			return ch.ID
		}
	}

	return ""
}

func (b *stage4dCmdBridge) GetChannel(_ context.Context, channelID string) (*bridge.ChannelInfo, error) {
	for _, ch := range b.channels {
		if ch.ID == channelID {
			return ch, nil
		}
	}

	return nil, errors.New("not found")
}

func (b *stage4dCmdBridge) IsChannelMember(_ string) bool {
	return true
}

func (b *stage4dCmdBridge) GetReplayEvents(_ context.Context, _ string, since int64) []*bridge.Event {
	b.mu.Lock()
	b.replaySinces = append(b.replaySinces, since)
	b.mu.Unlock()

	return []*bridge.Event{}
}

// #19: Handshake suspends 001 RPL_WELCOME until CAP END; CmdCap respects ServerTime config,
// post-registration target nick, and multi-param CAP REQ.
func TestStage4dHandshakeWaitsForCapEndAndCmdCapCompliance(t *testing.T) {
	t.Parallel()

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	srvIntf := ServerConfig{Name: "matterircd", Version: "0.38.0-dev (abc123)"}.Server()

	srv, ok := srvIntf.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	capEndGate := make(chan struct{})
	hc := &stage4dHandshakeConn{
		inMsgs: []*irc.Message{
			{Command: irc.CAP, Params: []string{irc.CAP_LS, "302"}},
			{Command: irc.NICK, Params: []string{"alice"}},
			{Command: irc.USER, Params: []string{"alice", "0", "*"}, Trailing: "Alice"},
			{Command: irc.CAP, Params: []string{irc.CAP_REQ, "message-tags", "server-time"}},
		},
		capEnd: capEndGate,
	}

	u := NewUser(hc)
	u.UserBridge = &UserBridge{}
	u.cfg = cfg

	done := make(chan error, 1)

	go func() {
		done <- srv.handshake(u)
	}()

	// Wait until CAP LS and CAP NAK (since ServerTime defaults to false) are emitted;
	// 001 RPL_WELCOME must NOT have been sent yet because CAP END hasn't arrived.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(hc.snapshotOut()) >= 2 {
			break
		}

		time.Sleep(5 * time.Millisecond)
	}

	preLines := hc.snapshotOut()
	if len(preLines) < 2 {
		t.Fatalf("expected at least 2 pre-CAP-END replies, got %v", preLines)
	}

	assert.Equal(t, ":matterircd CAP * LS :message-tags", preLines[0])
	assert.Equal(t, ":matterircd CAP * NAK :message-tags server-time", preLines[1])
	assert.NotContains(t, strings.Join(preLines, "\n"), " 001 ", "RPL_WELCOME must not be sent before CAP END")

	// Feed CAP REQ message-tags + CAP :END + post-welcome EOF; handshake completes with 001.
	hc.mu.Lock()
	hc.inMsgs = append(hc.inMsgs,
		&irc.Message{Command: irc.CAP, Params: []string{irc.CAP_REQ}, Trailing: "message-tags"},
		&irc.Message{Command: irc.CAP, Trailing: irc.CAP_END},
	)
	hc.mu.Unlock()
	close(capEndGate)

	// postWelcomeLoop sees EOF and returns ErrHandshakeFailed, but welcome() already ran after CAP END.
	err = <-done
	if !errors.Is(err, ErrHandshakeFailed) {
		t.Fatalf("expected ErrHandshakeFailed on post-welcome EOF, got %v", err)
	}

	allOut := hc.snapshotOut()
	ackIdx, welcomeIdx := -1, -1

	for i, line := range allOut {
		if strings.Contains(line, "CAP * ACK :message-tags") {
			ackIdx = i
		}

		if strings.Contains(line, " 001 alice ") {
			welcomeIdx = i
		}

		if strings.Contains(line, " 004 ") {
			assert.Contains(t, line, "0.38.0-dev-(abc123)", "RPL_MYINFO version param must not contain spaces")
		}
	}

	assert.GreaterOrEqual(t, ackIdx, 0, "expected CAP ACK before welcome")
	assert.Greater(t, welcomeIdx, ackIdx, "001 RPL_WELCOME must follow CAP negotiation")

	// Post-registration CmdCap uses registered nick instead of "*" and supports ServerTime = true.
	br := &replayTestBridge{protocol: serviceMattermost}
	regUser, rc := newRecordingTestUserBridge(t, "ServerTime = true\n", br)

	regSrv, ok := regUser.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	regSrv.Add(regUser)
	rc.take()

	mustNoErrStage4c(t, CmdCap(regUser.Srv, regUser, &irc.Message{
		Command: irc.CAP,
		Params:  []string{irc.CAP_REQ, "message-tags", "server-time"},
	}))
	assert.Equal(t, ":matterircd CAP "+regUser.getNick()+" ACK :message-tags server-time\r\n", rc.take())

	mustNoErrStage4c(t, CmdCap(regUser.Srv, regUser, &irc.Message{
		Command: irc.CAP,
		Params:  []string{irc.CAP_LIST},
	}))
	assert.Equal(t, ":matterircd CAP "+regUser.getNick()+" LIST :message-tags server-time\r\n", rc.take())
}

// #20 & #39: isValidClientNick rejects wire-breaking chars, and writeIRCMessage sanitizes
// middle Params (spaces, leading ':') and backs off split UTF-8 runes at the 16 KiB limit.
func TestStage4dClientNickValidationAndWireFraming(t *testing.T) {
	t.Parallel()

	for _, invalid := range []string{"", ":leading", "#chan", "&local", "a!b", "a@b", "a,b", "a b", "a*b", "a?b", "a\x7fb"} {
		assert.False(t, isValidClientNick(invalid), "expected %q to be rejected as client nick", invalid)
	}

	for _, valid := range []string{"alice", "alice_1", "[away]alice", "alice|work"} {
		assert.True(t, isValidClientNick(valid), "expected %q to be accepted as client nick", valid)
	}

	// Middle parameter with leading ':' and spaces must not split or become trailing.
	var buf bytes.Buffer

	bw := bufio.NewWriter(&buf)
	err := writeIRCMessage(bw, &irc.Message{
		Prefix:   &irc.Prefix{Name: "matterircd"},
		Command:  irc.RPL_LIST,
		Params:   []string{"alice", ":evil space", "0"},
		Trailing: "topic",
	})
	mustNoErrStage4c(t, err)
	mustNoErrStage4c(t, bw.Flush())

	parsed := irc.ParseMessage(strings.TrimSuffix(buf.String(), "\r\n"))
	if parsed == nil {
		t.Fatal("failed to parse encoded RPL_LIST")
	}

	assert.Equal(t, []string{"alice", "_evil_space", "0"}, parsed.Params)
	assert.Equal(t, "topic", parsed.Trailing)

	// 16 KiB truncation must not split a multi-byte UTF-8 rune in half.
	buf.Reset()

	// Prefix + command + target leaves an odd byte count so 4-byte '🔥' straddles ircMaxLineLength.
	err = writeIRCMessage(bw, &irc.Message{
		Prefix:   &irc.Prefix{Name: "a"},
		Command:  irc.PRIVMSG,
		Params:   []string{"#b"},
		Trailing: "x" + strings.Repeat("🔥", 4100),
	})
	mustNoErrStage4c(t, err)
	mustNoErrStage4c(t, bw.Flush())

	wireLine := strings.TrimSuffix(buf.String(), "\r\n")
	assert.LessOrEqual(t, len(wireLine), ircMaxLineLength)
	assert.True(t, utf8.ValidString(wireLine), "truncated 16 KiB IRC line must remain valid UTF-8")
}

// #21: commands.Run accepts RFC 2812 ':'-prefixed final parameters while keeping PRIVMSG :body rejected,
// and ResolveHost handles nil/localhost cleanly within timeout.
func TestStage4dColonPrefixedFinalParamsAndResolveHost(t *testing.T) {
	t.Parallel()

	base := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{{ID: "ch-1", Name: "general"}},
	}
	br := &stage4dCmdBridge{replayTestBridge: base}

	u, rc := newRecordingTestUserBridge(t, "", base)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br)
	u.eventLoopMutex.Unlock()

	srv, ok := u.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	srv.Add(u)

	ch := u.Srv.ChannelWithName("ch-1", "#general")
	mustJoinStage4c(t, ch, u)

	peer := u.CreateUserFromInfo(&bridge.UserInfo{Nick: "bob", User: "u-bob", Ident: "bob", Host: "mm.test", Ghost: true})
	mustJoinStage4c(t, ch, peer)
	rc.take()

	cmds := DefaultCommands()

	// WHOIS :bob
	mustNoErrStage4c(t, cmds.Run(u.Srv, u, irc.ParseMessage("WHOIS :bob")))
	assert.Contains(t, rc.take(), " 311 "+u.getNick()+" bob ")

	// INVITE bob :#general -> calls br.Invite and emits 341 RPL_INVITING
	mustNoErrStage4c(t, cmds.Run(u.Srv, u, irc.ParseMessage("INVITE bob :#general")))
	assert.Contains(t, rc.take(), " 341 "+u.getNick()+" bob #general")

	// KICK #general :bob -> calls br.Kick
	mustNoErrStage4c(t, cmds.Run(u.Srv, u, irc.ParseMessage("KICK #general :bob")))
	assert.Len(t, br.kicked, 1)

	// PRIVMSG :body without target still fails with 461 ERR_NEEDMOREPARAMS.
	mustNoErrStage4c(t, cmds.Run(u.Srv, u, irc.ParseMessage("PRIVMSG :orphaned body")))
	assert.Contains(t, rc.take(), " 461 ")

	// ResolveHost nil safety and loopback resolution.
	var nilConn *conn
	assert.Empty(t, nilConn.ResolveHost())

	ln, listenErr := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if listenErr != nil {
		t.Fatalf("listen: %v", listenErr)
	}
	defer ln.Close()

	dialed, dialErr := (&net.Dialer{}).DialContext(t.Context(), "tcp", ln.Addr().String())
	if dialErr != nil {
		t.Fatalf("dial: %v", dialErr)
	}
	defer dialed.Close()

	accepted, accErr := ln.Accept()
	if accErr != nil {
		t.Fatalf("accept: %v", accErr)
	}
	defer accepted.Close()

	assert.NotEmpty(t, newConn(accepted).ResolveHost())
}

// #30-#42: IRC RFC command polish (AWAY, NICK truncation/error, PART unjoined/multi, WHOIS 2-param,
// NAMES 0-chan, INVITE/KICK missing numerics, MOTD slice safety, setTopic CRLF echo, parseModifyMsg
// multiline + thread root preservation) and service command polish.
func TestStage4dIRCAndServiceCommandPolish(t *testing.T) {
	t.Parallel()

	base := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{
			{ID: "ch-a", Name: "alpha"},
			{ID: "ch-b", Name: "beta"},
		},
	}
	br := &stage4dCmdBridge{
		replayTestBridge: base,
		partErr:          map[string]error{"ch-a": errors.New("part failed")},
		postsByID: map[string]*bridge.QuotedPost{
			"12345678901234567890123456": {ParentID: "root5678901234567890123456", Text: "child"},
		},
		searchUsers: []*bridge.UserInfo{
			{Nick: "alice", FirstName: "Alice", LastName: "Smith"},
		},
	}

	u, rc := newRecordingTestUserBridge(t, "[mattermost]\nPartFake = false\n", base)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br)
	u.eventLoopMutex.Unlock()

	srv, ok := u.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	srv.config.MaxNickLen = 6
	srv.config.Motd = make([]string, 1, 4)
	srv.config.Motd[0] = "welcome line"
	srv.Add(u)

	// Bare "AWAY gone" (param without ':') marks away instead of un-away.
	mustNoErrStage4c(t, CmdAway(u.Srv, u, irc.ParseMessage("AWAY gone")))
	assert.True(t, u.away.Load())
	assert.Contains(t, rc.take(), " 306 ")

	// Bare NAMES with 0 joined channels emits 366 RPL_ENDOFNAMES.
	mustNoErrStage4c(t, CmdNames(u.Srv, u, &irc.Message{Command: irc.NAMES}))
	assert.Contains(t, rc.take(), " 366 ")

	// CmdNick truncates to MaxNickLen before calling br.Nick, and br.Nick error does not return raw err.
	mustNoErrStage4c(t, CmdNick(u.Srv, u, &irc.Message{Command: irc.NICK, Params: []string{"longnickname"}}))
	assert.Equal(t, []string{"longni"}, br.nickCalls)
	assert.Equal(t, "longni", u.getNick())
	rc.take()

	br.nickErr = errors.New("nick change forbidden")

	mustNoErrStage4c(t, CmdNick(u.Srv, u, &irc.Message{Command: irc.NICK, Params: []string{"other1"}}))
	assert.Contains(t, rc.take(), " 432 ")

	br.nickErr = nil

	// Unjoined PART does not call br.Part; multi-channel PART continues past first bridge error.
	chUnjoined := u.Srv.ChannelWithName("ch-unjoined", "#unjoined")
	_ = chUnjoined

	mustNoErrStage4c(t, CmdPart(u.Srv, u, &irc.Message{Command: irc.PART, Params: []string{"#unjoined"}}))
	assert.Contains(t, rc.take(), " 442 ")
	assert.Empty(t, br.parted)

	chA := u.Srv.ChannelWithName("ch-a", "#alpha")
	chB := u.Srv.ChannelWithName("ch-b", "#beta")
	mustJoinStage4c(t, chA, u)
	mustJoinStage4c(t, chB, u)
	rc.take()

	partErr := CmdPart(u.Srv, u, &irc.Message{Command: irc.PART, Params: []string{"#alpha,#beta"}})
	if partErr == nil {
		t.Fatal("expected CmdPart error for #alpha")
	}

	assert.Equal(t, []string{"ch-a", "ch-b"}, br.parted, "CmdPart must continue parting remaining channels")

	// INVITE/KICK missing nick/channel return 401/403 numerics.
	mustNoErrStage4c(t, CmdInvite(u.Srv, u, &irc.Message{Command: irc.INVITE, Params: []string{"ghostnone", "#alpha"}}))
	assert.Contains(t, rc.take(), " 401 ")

	mustNoErrStage4c(t, CmdKick(u.Srv, u, &irc.Message{Command: irc.KICK, Params: []string{"#nosuch", u.getNick()}}))
	assert.Contains(t, rc.take(), " 403 ")

	// Two-parameter WHOIS <server> <nick>.
	peer := u.CreateUserFromInfo(&bridge.UserInfo{Nick: "carol", User: "u-carol", Ident: "carol", Host: "mm.test", Ghost: true})
	_ = peer

	mustNoErrStage4c(t, CmdWhois(u.Srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{"matterircd", "carol"}}))
	assert.Contains(t, rc.take(), " 311 "+u.getNick()+" carol ")

	// channel.setTopic normalizes \r/\n before echo check so multi-line echo is suppressed.
	chB = u.Srv.ChannelWithName("ch-b", "#beta")
	mustJoinStage4c(t, chB, u)
	chB.Topic(u.Srv, "line1\nline2")
	rc.take()
	chB.Topic(u.Srv, "line1\nline2")
	assert.Empty(t, rc.take(), "normalized multi-line topic echo must not emit duplicate TOPIC")

	// Non-RFC PRIVMSG "#beta hello :world" preserves word order "hello world".
	// Also test multiline s/<id>/line1\nline2 preserving thread root in msgLast.
	editMsg := &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{"#beta"},
		Trailing: "s/12345678901234567890123456/first line\nsecond line",
	}
	assert.True(t, parseModifyMsg(u.Srv, u, editMsg, "ch-b", false))
	assert.Equal(t, [][2]string{{"12345678901234567890123456", "first line\nsecond line"}}, br.modified)

	u.msgLastMutex.RLock()
	gotLast := u.msgLast["ch-b"]
	u.msgLastMutex.RUnlock()
	assert.Equal(t, [2]string{"12345678901234567890123456", "root5678901234567890123456"}, gotLast)

	// Service polish: parseCommandString preserves "", searchUsers formats cleanly,
	// REPLAY rejects <=0 and clamps >MaxReplayDuration, redactIncomingMsg keeps command on tagged msg,
	// and isSensitiveServiceMsg handles "login OK (took ...)" vs MS Teams device code.
	parsedArgs, parseErr := parseCommandString(`header set #beta ""`)
	mustNoErrStage4c(t, parseErr)
	assert.Equal(t, []string{"header", "set", "#beta", ""}, parsedArgs)

	svc := newStage4bServiceUser()

	rc.take()

	searchUsers(u, svc, nil, serviceMattermost)
	assert.Contains(t, rc.take(), "need SEARCHUSERS <query>")

	searchUsers(u, svc, []string{"ali"}, serviceMattermost)
	assert.Contains(t, rc.take(), "alice (Alice Smith)")

	replay(u, svc, []string{"#beta", "-5m"}, serviceMattermost)
	assert.Contains(t, rc.take(), "invalid duration format")
	assert.Empty(t, br.replaySinces)

	before := time.Now()

	replay(u, svc, []string{"#beta", "999999h"}, serviceMattermost)
	assert.Len(t, br.replaySinces, 1)
	// Clamped to default 31d MaxReplayDuration (well within 32 days of now).
	assert.Greater(t, br.replaySinces[0], before.Add(-32*24*time.Hour).UnixMilli())

	taggedLogin := irc.ParseMessage("@+client=1 PRIVMSG mattermost :login srv team user secret")
	redacted := redactIncomingMsg(taggedLogin)
	assert.Equal(t, []string{"PRIVMSG", "mattermost"}, redacted.Params)
	assert.Equal(t, "login [redacted]", redacted.Trailing)

	assert.False(t, isSensitiveServiceMsg(&irc.Message{
		Prefix:   &irc.Prefix{Name: serviceMattermost, Host: serviceName},
		Command:  irc.PRIVMSG,
		Trailing: "login OK (took 0.42s)",
	}))
	assert.True(t, isSensitiveServiceMsg(&irc.Message{
		Prefix:   &irc.Prefix{Name: serviceMsTeams, Host: serviceName},
		Command:  irc.NOTICE,
		Trailing: "To sign in to Microsoft Teams, open https://microsoft.com/devicelogin and enter code ABCD-1234 (expires in 15 min)",
	}))
}

func TestStage4dReviewWireTruncationAndScrollback(t *testing.T) {
	t.Parallel()

	// truncateValidUTF8Prefix at byte 0, literal U+FFFD, and raw invalid continuation bytes.
	assert.Empty(t, truncateValidUTF8Prefix("🔥", 0))
	assert.Empty(t, truncateValidUTF8Prefix("🔥hello", 2))
	assert.Empty(t, truncateValidUTF8Prefix("é", 1))
	assert.Empty(t, truncateValidUTF8Prefix("\xef\xbf\xbd", 2))
	assert.Equal(t, "a\x80\x80", truncateValidUTF8Prefix("a\x80\x80\x80", 3))

	// Truncating a middle parameter on a UTF-8 backoff must zero w.rem so Trailing does not leak.
	var buf bytes.Buffer

	bw := bufio.NewWriter(&buf)
	// ":a PRIVMSG " = 11 bytes, leaving 16373 bytes; "#x" (2) + 4092*'🔥' (16368) = 16370,
	// so the next '🔥' straddles the limit and backs off by 3 bytes.
	err := writeIRCMessage(bw, &irc.Message{
		Prefix:   &irc.Prefix{Name: "a"},
		Command:  irc.PRIVMSG,
		Params:   []string{"#x" + strings.Repeat("🔥", 4095)},
		Trailing: "MUST_NOT_LEAK",
	})
	mustNoErrStage4c(t, err)
	mustNoErrStage4c(t, bw.Flush())

	wireLine := strings.TrimSuffix(buf.String(), "\r\n")
	assert.True(t, utf8.ValidString(wireLine))
	assert.NotContains(t, wireLine, " :")
	assert.NotContains(t, wireLine, "MUST_NOT_LEAK")

	// scrollback on an unjoined channel with CollapseScrollback = false returns the notice
	// without calling br.GetPosts.
	base := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{{ID: "ch-unjoined", Name: "secret"}},
	}
	br := &stage4dCmdBridge{replayTestBridge: base}

	u, rc := newRecordingTestUserBridge(t, "[mattermost]\nCollapseScrollback = false\n", base)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br)
	u.eventLoopMutex.Unlock()

	svc := newStage4bServiceUser()

	rc.take()

	scrollback(u, svc, []string{"#secret", "10"}, serviceMattermost)
	assert.Contains(t, rc.take(), "not joined to #secret")
	assert.Zero(t, br.getPostsCall, "unjoined scrollback must not invoke br.GetPosts")
}

func TestStage4dReviewCommandsAndModifyMsg(t *testing.T) {
	t.Parallel()

	// serverTimeEnabled matches User.HasCapability when u or u.cfg is nil.
	assert.False(t, serverTimeEnabled(nil))
	assert.False(t, serverTimeEnabled(NewUser(nil)))

	base := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{
			{ID: "ch-a", Name: "alpha"},
			{ID: "ch-b", Name: "beta"},
		},
	}
	br := &stage4dCmdBridge{
		replayTestBridge: base,
		partErr: map[string]error{
			"ch-a": errors.New("part alpha failed"),
			"ch-b": errors.New("part beta failed"),
		},
		postsByID: map[string]*bridge.QuotedPost{
			"22345678901234567890123456": {ParentID: "root2234567890123456789012", Text: "child"},
		},
	}

	u, rc := newRecordingTestUserBridge(t, "[mattermost]\nPartFake = false\n", base)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br)
	u.eventLoopMutex.Unlock()

	srv, ok := u.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	srv.Add(u)

	chA := u.Srv.ChannelWithName("ch-a", "#alpha")
	chB := u.Srv.ChannelWithName("ch-b", "#beta")
	mustJoinStage4c(t, chA, u)
	mustJoinStage4c(t, chB, u)

	peer := u.CreateUserFromInfo(&bridge.UserInfo{Nick: "carol", User: "u-carol", Ident: "carol", Host: "mm.test", Ghost: true})
	mustJoinStage4c(t, chB, peer)
	rc.take()

	// Post-registration CAP :LS, NAMES :#beta, WHOIS <server> :<nick>.
	mustNoErrStage4c(t, CmdCap(u.Srv, u, &irc.Message{Command: irc.CAP, Trailing: irc.CAP_LS}))
	assert.Contains(t, rc.take(), "CAP "+u.getNick()+" LS :message-tags")

	mustNoErrStage4c(t, CmdNames(u.Srv, u, &irc.Message{Command: irc.NAMES, Trailing: "#beta"}))

	namesOut := rc.take()
	assert.Contains(t, namesOut, " 353 "+u.getNick()+" = #beta ")
	assert.NotContains(t, namesOut, "#alpha")

	mustNoErrStage4c(t, CmdWhois(u.Srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{"matterircd"}, Trailing: "carol"}))
	assert.Contains(t, rc.take(), " 311 "+u.getNick()+" carol ")

	// parseModifyMsg skips GetPost when re-editing current msgLast, and guards stale session during GetPost.
	u.setMsgLast("ch-b", "22345678901234567890123456", "root2234567890123456789012")
	assert.True(t, parseModifyMsg(u.Srv, u, &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{"#beta"},
		Trailing: "s/22345678901234567890123456/re-edited",
	}, "ch-b", false))
	assert.Zero(t, br.getPostCalls, "explicit re-edit of current msgLast must skip redundant GetPost")

	u.setMsgLast("ch-b", "other567890123456789012345", "otherroot")

	br.onGetPost = func() {
		u.eventLoopMutex.Lock()
		u.setBridgeLocked(nil)
		u.eventLoopMutex.Unlock()
	}

	assert.True(t, parseModifyMsg(u.Srv, u, &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{"#beta"},
		Trailing: "s/22345678901234567890123456/stale-edit",
	}, "ch-b", false))

	u.msgLastMutex.RLock()
	staleLast := u.msgLast["ch-b"]
	u.msgLastMutex.RUnlock()
	assert.Equal(t, [2]string{"other567890123456789012345", "otherroot"}, staleLast, "stale session after GetPost must not overwrite msgLast")

	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br)
	u.eventLoopMutex.Unlock()

	// Multi-channel CmdPart joins all bridge errors.
	partErr := CmdPart(u.Srv, u, &irc.Message{Command: irc.PART, Params: []string{"#alpha,#beta"}})
	if partErr == nil {
		t.Fatal("expected joined CmdPart error")
	}

	assert.Contains(t, partErr.Error(), "part alpha failed")
	assert.Contains(t, partErr.Error(), "part beta failed")
}

func TestStage4dReviewQuitPassAndAttachment(t *testing.T) {
	t.Parallel()

	base := &replayTestBridge{protocol: serviceMattermost}
	u, rc := newRecordingTestUserBridge(t, "", base)

	// writeAttachmentToDisk falls back to listed.URL when info.URL is empty.
	svc := newStage4bServiceUser()

	rc.take()

	mediaCfg := &config.MediaConfig{Dir: t.TempDir()}
	writeAttachmentToDisk(u, svc, mediaCfg,
		bridge.AttachmentInfo{Filename: "note.txt", ContentType: "text/plain", URL: "https://files.example/note.txt"},
		bridge.AttachmentInfo{},
		[]byte("hello"),
		0,
	)
	assert.Contains(t, rc.take(), "URL: https://files.example/note.txt")

	// CmdQuit emits QUIT with u.Prefix() and partQuitting does not echo PART to quitting user.
	chC := u.Srv.ChannelWithName("ch-c", "#gamma")
	mustJoinStage4c(t, chC, u)

	otherConn := &stage4dHandshakeConn{}
	otherReal := NewUser(otherConn)
	otherReal.Nick = "dave"
	otherReal.User = "dave"
	otherReal.Srv = u.Srv
	mustJoinStage4c(t, chC, otherReal)
	rc.take()

	mustNoErrStage4c(t, CmdQuit(u.Srv, u, &irc.Message{Command: irc.QUIT, Trailing: "bye"}))

	quitOut := rc.take()
	assert.Contains(t, quitOut, ":"+u.Prefix().String()+" QUIT :bye")
	assert.NotContains(t, quitOut, " PART #gamma")
	assert.Contains(t, strings.Join(otherConn.snapshotOut(), "\n"), "PART #gamma :bye")

	// Handshake splits sole trailing PASS :... and clears u.Pass even on early EOF failure.
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	passSrv, ok := NewServer("matterircd").(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	passConn := &stage4dHandshakeConn{
		inMsgs: []*irc.Message{
			{Command: irc.PASS, Trailing: "mattermost srv team user secretpass"},
		},
	}
	passUser := NewUser(passConn)
	passUser.cfg = cfg

	hsErr := passSrv.handshake(passUser)
	if !errors.Is(hsErr, ErrHandshakeFailed) {
		t.Fatalf("expected ErrHandshakeFailed on early EOF, got %v", hsErr)
	}

	assert.Nil(t, passUser.Pass, "u.Pass must be cleared on all handshake exit paths")
}
