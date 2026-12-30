package irckit

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/bridge/signal"
	"github.com/sorcix/irc"
	"github.com/stretchr/testify/assert"
)

type ParseTest struct {
	Desc    string
	Value   string
	Results []string
	IsGood  bool
}

var loginTests = []ParseTest{
	{
		Desc:    "base simple case",
		Value:   "login user password",
		Results: []string{"login", "user", "password"}, //nolint:goconst
		IsGood:  true,
	},
	{
		Desc:    "Simple with server",
		Value:   "login server user password",
		Results: []string{"login", "server", "user", "password"}, //nolint:goconst
		IsGood:  true,
	},
	{
		Desc:    "Simple with server and team",
		Value:   "login server team user password",
		Results: []string{"login", "server", "team", "user", "password"}, //nolint:goconst
		IsGood:  true,
	},
	{
		Desc:    "Simple Long Password Login Single Quote",
		Value:   "login user 'long password'",
		Results: []string{"login", "user", "long password"}, //nolint:goconst
		IsGood:  true,
	},
	{
		Desc:    "Long Password Login (server) Single Quote",
		Value:   "login server user 'long password'",
		Results: []string{"login", "server", "user", "long password"},
		IsGood:  true,
	},
	{
		Desc:    "Long Password Login (server & team) Single Quote",
		Value:   "login server team user 'long password'",
		Results: []string{"login", "server", "team", "user", "long password"},
		IsGood:  true,
	},
	{
		Desc:    "Simple Long Password Login Double Quote",
		Value:   "login user \"long password\"",
		Results: []string{"login", "user", "long password"},
		IsGood:  true,
	},
	{
		Desc:    "Long Password Login (server) Double Quote",
		Value:   "login server user \"long password\"",
		Results: []string{"login", "server", "user", "long password"},
		IsGood:  true,
	},
	{
		Desc:    "Long Password Login (server & team) Double Quote",
		Value:   "login server team user \"long password\"",
		Results: []string{"login", "server", "team", "user", "long password"},
		IsGood:  true,
	},
	{
		Desc:    "Test Last Space",
		Value:   "login user \"long password\" ",
		Results: []string{"login", "user", "long password"},
		IsGood:  true,
	},
	{
		Desc:    "Test Escape",
		Value:   "login user \"\\&long password\"",
		Results: []string{"login", "user", "&long password"},
		IsGood:  true,
	},
	{
		Desc:    "Test Escape Quote",
		Value:   "login user \"\\\"long password\"",
		Results: []string{"login", "user", "\"long password"},
		IsGood:  true,
	},
}

func TestParseCommandString(t *testing.T) {
	fmt.Println("--------------------")

	for _, tc := range loginTests {
		results, err := parseCommandString(tc.Value)
		if err != nil && tc.IsGood {
			t.Fatal(tc.Desc + " should be an error.")
		}

		fmt.Println(tc.Desc)

		for i, r := range tc.Results {
			fmt.Printf("Testing [%s] == [%s]\n", results[i], r)
			assert.Equal(t, results[i], r)
		}
	}
}

func TestIsSlackToken(t *testing.T) {
	//nolint:gosec // test fixtures for Slack token format matching
	tests := []struct {
		pass string
		want bool
	}{
		{pass: "xoxp-1234567890-1234567890-abcdef", want: true},
		{pass: "xoxc-1234567890-1234567890-abcdef|d=xoxd-1234567890abcdef;", want: true},
		{pass: "xoxc-1234567890-1234567890-abcdef|d=xoxd-1234567890abcdef", want: false},
		{pass: "xoxp-", want: false},
		{pass: "xoxp-short", want: false},
		{pass: "xoxc-1234567890-1234567890-abcdef", want: false},
		{pass: "xoxc-short|d=xoxd-1234567890abcdef;", want: false},
		{pass: "xoxc-1234567890-1234567890-abcdef|d=xoxd-short;", want: false},
		{pass: "xoxc-1234567890-1234567890-abcdef|d=other", want: false},
		{pass: "some-mattermost-password", want: false},
		{pass: "", want: false},
	}

	for _, tc := range tests {
		assert.Equal(t, tc.want, isSlackToken(tc.pass), tc.pass)
	}
}

func TestSlackIDPatterns(t *testing.T) {
	slackID := "fjm1dbhvpijvf4el03a39vq5p19benbsus"

	assert.True(t, isBareThreadID("@@"+slackID))
	assert.False(t, isBareThreadID("@@"+slackID+" reply text"))
	assert.False(t, isBareThreadID("@@short"))
	assert.False(t, isBareThreadID("@@e4kb6g2mq3bs2eslbs949fmvvkab"))

	assert.Equal(t, "@@"+slackID+" ", threadPrefix("@@"+slackID+" hello"))
	assert.True(t, modifyRegExp.MatchString("s/"+slackID+"/updated"))

	threadMatches := parseThreadIDRegExp.FindStringSubmatch("@@" + slackID + " hello\nworld")
	assert.Len(t, threadMatches, 3)
	assert.Equal(t, slackID, threadMatches[1])
	assert.Equal(t, "hello\nworld", threadMatches[2])

	reactMatches := parseReactionToMsgRegExp.FindStringSubmatch("@@" + slackID + " +:thumbsup:")
	assert.Len(t, reactMatches, 4)
	assert.Equal(t, slackID, reactMatches[1])
	assert.Equal(t, "+", reactMatches[2])
	assert.Equal(t, "thumbsup", reactMatches[3])

	modMatches := parseModifyMsgRegExp.FindStringSubmatch("s/" + slackID + "/new text")
	assert.Len(t, modMatches, 3)
	assert.Equal(t, "/"+slackID+"/", modMatches[1])
	assert.Equal(t, "new text", modMatches[2])
}

func TestRocketChatIDPatterns(t *testing.T) {
	rcID := "YACts33rHTTfW6Eum"

	assert.True(t, isBareThreadID("@@"+rcID))
	assert.False(t, isBareThreadID("@@"+rcID+" reply text"))
	assert.False(t, isBareThreadID("@@short"))

	assert.Equal(t, "@@"+rcID+" ", threadPrefix("@@"+rcID+" hello"))
	assert.True(t, modifyRegExp.MatchString("s/"+rcID+"/updated"))

	threadMatches := parseThreadIDRegExp.FindStringSubmatch("@@" + rcID + " hello\nworld")
	assert.Len(t, threadMatches, 3)
	assert.Equal(t, rcID, threadMatches[1])
	assert.Equal(t, "hello\nworld", threadMatches[2])

	reactMatches := parseReactionToMsgRegExp.FindStringSubmatch("@@" + rcID + " +:thumbsup:")
	assert.Len(t, reactMatches, 4)
	assert.Equal(t, rcID, reactMatches[1])
	assert.Equal(t, "+", reactMatches[2])
	assert.Equal(t, "thumbsup", reactMatches[3])

	modMatches := parseModifyMsgRegExp.FindStringSubmatch("s/" + rcID + "/new text")
	assert.Len(t, modMatches, 3)
	assert.Equal(t, "/"+rcID+"/", modMatches[1])
	assert.Equal(t, "new text", modMatches[2])

	id, body := parseThreadID(&User{}, &irc.Message{Trailing: "@@" + rcID + " threaded reply"}, "GENERAL")
	assert.Equal(t, rcID, id)
	assert.Equal(t, "threaded reply", body)
}

func TestIsSensitiveServiceMsg(t *testing.T) {
	const serviceHost = "service"

	assert.True(t, isSensitiveServiceMsg(&irc.Message{
		Prefix:   &irc.Prefix{Name: serviceMattermost, Host: serviceHost},
		Command:  irc.PRIVMSG,
		Trailing: "LOGIN server user pass",
	}))
	assert.True(t, isSensitiveServiceMsg(&irc.Message{
		Prefix:   &irc.Prefix{Name: serviceMatrix, Host: serviceHost},
		Command:  irc.PRIVMSG,
		Trailing: "need LOGIN <server> <token>",
	}))
	assert.True(t, isSensitiveServiceMsg(&irc.Message{
		Prefix:   &irc.Prefix{Name: serviceSlack, Host: serviceHost},
		Command:  irc.PRIVMSG,
		Trailing: "xoxp-secret-value",
	}))
	assert.False(t, isSensitiveServiceMsg(&irc.Message{
		Prefix:   &irc.Prefix{Name: serviceSlack, Host: serviceHost},
		Command:  irc.PRIVMSG,
		Trailing: "login OK",
	}))
}

func TestParseRocketChatCredsPasswordWithColon(t *testing.T) {
	cred, ok := parseRocketChatCreds("https://chat.example.com", []string{"alice", "my:pass"})
	assert.True(t, ok)
	assert.Equal(t, "https://chat.example.com", cred.Server)
	assert.Equal(t, "alice", cred.Login)
	assert.Equal(t, "my:pass", cred.Pass)
	assert.Empty(t, cred.Token)

	// Explicit token= prefix still works even when defaultServer is set.
	cred, ok = parseRocketChatCreds("https://chat.example.com", []string{"https://other.example.com", "token=uid:tok"})
	assert.True(t, ok)
	assert.Equal(t, "https://other.example.com", cred.Server)
	assert.Equal(t, "uid:tok", cred.Token)

	// Bare userId:authToken still works when defaultServer is empty.
	cred, ok = parseRocketChatCreds("", []string{"https://other.example.com", "uid:tok"})
	assert.True(t, ok)
	assert.Equal(t, "https://other.example.com", cred.Server)
	assert.Equal(t, "uid:tok", cred.Token)
}

func TestSanitizeUserNickSystemSender(t *testing.T) {
	u := &User{}

	// Synthetic system sender (no remote user ID) stays "system".
	assert.Equal(t, systemUser, u.sanitizeUserNick(&bridge.UserInfo{Nick: systemUser}))

	// Real remote user named "system" is disambiguated to "system_".
	assert.Equal(t, "system_", u.sanitizeUserNick(&bridge.UserInfo{Nick: systemUser, User: "U12345"}))
}

type matrixWaitReadyTestBridge struct {
	*replayTestBridge

	ready bool
}

func (b *matrixWaitReadyTestBridge) WaitReady(_ context.Context) bool {
	return b.ready
}

func TestWaitMatrixInitialSync(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ready  bool
		status string
	}{
		{name: "ready", ready: true, status: "completed"},
		{name: "timed out", ready: false, status: "timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := &replayTestBridge{protocol: serviceMatrix}
			u, rc := newRecordingTestUserBridge(t, "", base)
			br := &matrixWaitReadyTestBridge{replayTestBridge: base, ready: tc.ready}
			u.br = br

			ready, ok := waitMatrixInitialSync(u.sessionContext(), u, u, br)
			assert.Equal(t, tc.ready, ready)
			assert.True(t, ok)

			out := rc.take()
			assert.Contains(t, out, "starting initial Matrix sync... (this could be a while)...")
			assert.Regexp(t, `initial Matrix sync `+tc.status+` \(took \d+\.\d{2}s\)\.`, out)
		})
	}

	t.Run("canceled", func(t *testing.T) {
		base := &replayTestBridge{protocol: serviceMatrix}
		u, rc := newRecordingTestUserBridge(t, "", base)
		br := &matrixWaitReadyTestBridge{replayTestBridge: base, ready: false}
		u.br = br
		u.cancel()

		ready, ok := waitMatrixInitialSync(u.sessionContext(), u, u, br)
		assert.False(t, ready)
		assert.False(t, ok)
		assert.NotContains(t, rc.take(), "initial Matrix sync timed out")
	})

	t.Run("session canceled", func(t *testing.T) {
		base := &replayTestBridge{protocol: serviceMatrix}
		u, rc := newRecordingTestUserBridge(t, "", base)
		br := &matrixWaitReadyTestBridge{replayTestBridge: base, ready: false}
		u.br = br

		u.eventLoopMutex.Lock()
		u.beginBridgeSessionLocked()
		sessionCancel := u.sessionCancel
		u.eventLoopMutex.Unlock()

		sessionCancel()

		ready, ok := waitMatrixInitialSync(u.sessionContext(), u, u, br)
		assert.False(t, ready)
		assert.False(t, ok)
		assert.NotContains(t, rc.take(), "initial Matrix sync timed out")
	})
}

func TestLogoutRespectsInProgressCAS(t *testing.T) {
	base := &replayTestBridge{protocol: serviceMattermost}
	u, rc := newRecordingTestUserBridge(t, "", base)
	u.inprogress.Store(true)

	logout(u, u, nil, serviceMattermost)

	assert.True(t, u.inprogress.Load())
	assert.NotNil(t, u.currentBridge())
	assert.Contains(t, rc.take(), "login or logout in progress. Please wait")
}

type matrixPostLoginTestBridge struct {
	*matrixWaitReadyTestBridge

	encEnabled  bool
	verified    bool
	verifyErr   error
	deviceID    string
	fingerprint string
}

func (b *matrixPostLoginTestBridge) EncryptionEnabled() bool {
	return b.encEnabled
}

func (b *matrixPostLoginTestBridge) DeviceVerified() (bool, error) {
	return b.verified, b.verifyErr
}

func (b *matrixPostLoginTestBridge) DeviceInfo() (string, string) {
	return b.deviceID, b.fingerprint
}

//nolint:funlen
func TestFinishMatrixPostLogin(t *testing.T) {
	for _, tc := range []struct {
		name          string
		encryptionDir string
		ready         bool
		encEnabled    bool
		verified      bool
		verifyErr     error
		want          string
		wantVerify    bool
	}{
		{
			name:       "e2ee verified",
			ready:      true,
			encEnabled: true,
			verified:   true,
			want:       "end-to-end encryption (e2ee) is enabled (this session is verified)",
		},
		{
			name:       "e2ee unverified",
			ready:      true,
			encEnabled: true,
			want:       "end-to-end encryption (e2ee) is enabled (this session is unverified)",
			wantVerify: true,
		},
		{
			name:       "e2ee initial sync timed out",
			ready:      false,
			encEnabled: true,
			want:       "end-to-end encryption (e2ee) is enabled (could not determine if this session is verified yet)",
			wantVerify: true,
		},
		{
			name:       "e2ee verify error",
			ready:      true,
			encEnabled: true,
			verifyErr:  errors.New("boom"),
			want:       "end-to-end encryption (e2ee) is enabled (could not determine if this session is verified)",
			wantVerify: true,
		},
		{
			name:          "e2ee disabled with EncryptionDir",
			encryptionDir: "/tmp/enc",
			ready:         true,
			want:          "WARNING: EncryptionDir is set but end-to-end encryption NOT ENABLED",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := &replayTestBridge{protocol: serviceMatrix}

			tomlCfg := ""
			if tc.encryptionDir != "" {
				tomlCfg = fmt.Sprintf("[matrix]\nEncryptionDir = %q\n", tc.encryptionDir)
			}

			u, rc := newRecordingTestUserBridge(t, tomlCfg, base)

			br := &matrixPostLoginTestBridge{
				matrixWaitReadyTestBridge: &matrixWaitReadyTestBridge{
					replayTestBridge: base,
					ready:            tc.ready,
				},
				encEnabled:  tc.encEnabled,
				verified:    tc.verified,
				verifyErr:   tc.verifyErr,
				deviceID:    "DEV1",
				fingerprint: "FP1",
			}
			u.br = br

			finishMatrixPostLogin(u.sessionContext(), u, u, br)

			out := rc.take()
			assert.Contains(t, out, tc.want)

			if tc.wantVerify {
				assert.Contains(t, out, "to verify it compare in your other client: device ID DEV1, session key FP1")
				assert.Contains(t, out, "or use VERIFY START to verify interactively")
			} else {
				assert.NotContains(t, out, "VERIFY START")
			}
		})
	}
}

type mattermostPostLookupBridge struct {
	*replayTestBridge

	lastThreadID string
}

func (b *mattermostPostLookupBridge) NormalizePostID(msgID string) string {
	if len(msgID) == 26 {
		return msgID
	}

	return ""
}

func (b *mattermostPostLookupBridge) GetPostThread(_ context.Context, postID string) []*bridge.Event {
	b.lastThreadID = postID
	return nil
}

func TestMattermostDetailsAndScrollbackShortIDs(t *testing.T) {
	base := &replayTestBridge{protocol: serviceMattermost}
	u, rc := newRecordingTestUserBridge(t, "ShortenThreadID = 5\n", base)
	u.Credentials = bridge.Credentials{Server: "mm.example.com", Team: "myteam"}

	br := &mattermostPostLookupBridge{replayTestBridge: base}
	u.br = br

	uniqueID := "6d4ml89abc1234567890abcdef"
	ambig1 := "6d4m189abc1234567890abcdef"
	ambig2 := "6d4m199def1234567890abcdef"
	unseenFull := "zhqrffbxupgepj1yquxaftfk4a"

	u.recordSeenID("ch1", uniqueID, true)
	u.recordSeenID("ch1", ambig1, true)
	u.recordSeenID("ch1", ambig2, true)

	commands := []struct {
		name        string
		run         func(arg string)
		emptyOutput string
		usageOutput string
	}{
		{
			name:        "details",
			run:         func(arg string) { details(u, u, []string{arg}, serviceMattermost) },
			emptyOutput: "post not found",
			usageOutput: "need DETAILS <post/thread ID>",
		},
		{
			name:        "scrollback",
			run:         func(arg string) { scrollback(u, u, []string{arg}, serviceMattermost) },
			emptyOutput: "no results",
			usageOutput: "need SCROLLBACK (#<channel>|<user>|<post/thread ID>)",
		},
	}

	for _, cmd := range commands {
		t.Run(cmd.name, func(t *testing.T) {
			for _, arg := range []string{"6d4ml", "@@6d4ml", "6d4ml…"} {
				br.lastThreadID = ""

				cmd.run(arg)
				assert.Equal(t, uniqueID, br.lastThreadID, arg)
				assert.Contains(t, rc.take(), cmd.emptyOutput)
			}

			for _, arg := range []string{unseenFull, "https://mm.example.com/myteam/pl/" + unseenFull} {
				br.lastThreadID = ""

				cmd.run(arg)
				assert.Equal(t, unseenFull, br.lastThreadID, arg)
				assert.Contains(t, rc.take(), cmd.emptyOutput)
			}

			br.lastThreadID = ""

			cmd.run("6d4m1")
			assert.Empty(t, br.lastThreadID)
			assert.Contains(t, rc.take(), "ambiguous ID")

			br.lastThreadID = ""

			cmd.run("invalid")
			assert.Empty(t, br.lastThreadID)
			assert.Contains(t, rc.take(), cmd.usageOutput)
		})
	}
}

func TestServiceAndServerCommandsSafeWhenBridgeNil(t *testing.T) {
	u, _ := newTestUserBridge(t, "", &replayTestBridge{})
	u.br = nil

	srv := u.Srv
	ch := srv.Channel("ch1")
	assert.NoError(t, ch.Join(u))

	// Server commands with nil u.br must not panic.
	assert.NoError(t, CmdList(srv, u, &irc.Message{Command: irc.LIST}))
	assert.NoError(t, CmdWho(srv, u, &irc.Message{Command: irc.WHO, Params: []string{ch.String()}}))
	assert.NoError(t, CmdInvite(srv, u, &irc.Message{Command: irc.INVITE, Params: []string{u.Nick, ch.String()}}))
	assert.NoError(t, CmdKick(srv, u, &irc.Message{Command: irc.KICK, Params: []string{ch.String(), u.Nick}}))
	assert.NoError(t, CmdLusers(srv, u, &irc.Message{Command: irc.LUSERS}))
	assert.NoError(t, CmdMotd(srv, u, &irc.Message{Command: irc.MOTD}))
	assert.NoError(t, CmdNick(srv, u, &irc.Message{Command: irc.NICK, Params: []string{"newme"}}))

	// Logged-in service commands with nil u.br must return cleanly without panicking.
	replay(u, u, []string{"#general"}, serviceMattermost)
	details(u, u, []string{"12345678901234567890123456"}, serviceMattermost)
	search(u, u, []string{"hello"}, serviceMattermost)
	searchUsers(u, u, []string{"alice"}, serviceMattermost)
	part(u, u, []string{"#general"}, serviceMattermost)
	permalink(u, u, []string{"#general"}, serviceMattermost)
	ping(u, u, nil, serviceMattermost)
	scrollback(u, u, []string{"#general"}, serviceMattermost)
	updatelastviewed(u, u, []string{"#general"}, serviceMattermost)
	lastsent(u, u, nil, serviceMattermost)
	channelHeader(u, u, []string{"get", "#general"}, serviceMattermost)
	channelCmd(u, u, []string{"info", "#general"}, serviceMattermost)
	repliedCmd(u, u, []string{"#general"}, serviceMattermost)
	repliedCmd(u, u, []string{"clear", "#general"}, serviceMattermost)
}

func TestBoltDBGlobalEventAndRepliedSkipWhenBridgeNil(t *testing.T) {
	u, db := newTestUserBridge(t, "", &replayTestBridge{})
	u.br = nil
	u.User = "alice"
	u.addRepliedThread("ch1", "root1")
	u.recordSeenID("ch1", "abcdef1234567890", true)

	u.saveGlobalLastEventTime(1712345678901)
	u.flushRepliedThreads()
	u.flushShortIDs()

	assert.Equal(t, int64(0), u.getGlobalLastEventTime())
	assert.False(t, u.hasExactShortIDDB("ch1", "abcdef1234567890"))
	assert.False(t, u.hasOtherIDWithPrefix("ch1", "abcd", "abcdef1234567890"))

	// Confirm neither legacy nor mattermost buckets were created/written while u.br == nil.
	err := db.View(func(tx *bolt.Tx) error {
		assert.Nil(t, tx.Bucket([]byte("alice")))
		assert.Nil(t, tx.Bucket([]byte("mattermost:alice")))

		return nil
	})
	assert.NoError(t, err)
}

func TestDispatchEventSafeWhenBridgeNil(t *testing.T) {
	u, _ := newTestUserBridge(t, "", &replayTestBridge{})
	u.br = nil

	sender := &bridge.UserInfo{Nick: "bob", User: "bob-id"}
	events := []*bridge.Event{
		{Type: "channel_message", Data: &bridge.ChannelMessageEvent{ChannelID: "ch1", Sender: sender, Text: "hi"}},
		{Type: "direct_message", Data: &bridge.DirectMessageEvent{ChannelID: "dm1", Sender: sender, Receiver: sender, Text: "hi"}},
		{Type: "file_event", Data: &bridge.FileEvent{ChannelID: "ch1", Sender: sender}},
		{Type: "channel_invite", Data: &bridge.ChannelInviteEvent{ChannelID: "ch1", Inviter: sender}},
		{Type: "channel_create", Data: &bridge.ChannelCreateEvent{ChannelID: "ch1"}},
		{Type: "channel_delete", Data: &bridge.ChannelDeleteEvent{ChannelID: "ch1"}},
		{Type: "status_change", Data: &bridge.StatusChangeEvent{UserID: "bob-id", Status: statusOnline}},
		{Type: "reaction_add", Data: &bridge.ReactionAddEvent{ChannelID: "ch1", Sender: sender, Reaction: "thumbsup"}},
		{Type: "typing", Data: &bridge.TypingEvent{ChannelID: "ch1", Sender: sender}},
	}

	for _, ev := range events {
		status, _ := u.dispatchEvent(ev)
		assert.Equal(t, dispatchOK, status, ev.Type)
	}
}

func TestServiceBotCaseInsensitiveRoutingAndRedaction(t *testing.T) {
	assert.True(t, isServiceBot("Slack"))
	assert.True(t, isServiceBot("MATTERMOST"))
	assert.True(t, isServiceBot("SERVICE"))

	u, _ := newTestUserBridge(t, "", &replayTestBridge{protocol: serviceMattermost})

	_, proto, ok := u.resolveService("Mattermost")
	assert.True(t, ok)
	assert.Equal(t, serviceMattermost, proto)

	_, proto, ok = u.resolveService("SERVICE")
	assert.True(t, ok)
	assert.Equal(t, serviceMattermost, proto)

	_, _, ok = u.resolveService("Slack")
	assert.False(t, ok)

	u.br = nil
	_, proto, ok = u.resolveService("Slack")
	assert.True(t, ok)
	assert.Equal(t, serviceSlack, proto)

	for _, msg := range []*irc.Message{
		{Command: irc.PRIVMSG, Params: []string{"mattermost"}, Trailing: "LOGIN user supersecret"},
		{Command: irc.PRIVMSG, Params: []string{"Slack"}, Trailing: "login xoxp-secret"},
		{Command: irc.PRIVMSG, Params: []string{"Matrix"}, Trailing: "  LOGIN server user pass"},
		{Command: irc.PRIVMSG, Params: []string{"SERVICE"}, Trailing: "LOGIN token"},
		{Command: irc.PRIVMSG, Params: []string{"Slack", "LOGIN"}, Trailing: "xoxp-secret"},
	} {
		got := incomingLogLine(msg)
		assert.Contains(t, got, "[redacted]", "expected redaction for %v", msg)
		assert.NotContains(t, got, "secret")
		assert.NotContains(t, got, "pass")
	}
}

func TestTeardownFlushesRepliedThreadsAndShortIDs(t *testing.T) {
	u, db := newTestUserBridge(t, "[mattermost]\nHighlightRepliedThreads = \"on\"\n", &replayTestBridge{protocol: serviceMattermost})
	u.User = "alice"
	u.addRepliedThread("ch1", "root-teardown")
	u.recordSeenID("ch1", "abcdef1234567890", true)

	assert.True(t, u.teardownPreviousBridge())

	// Verify both repliedThreads and shortIDs reached BoltDB before resetSessionState wiped memory.
	err := db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("mattermost:alice"))
		if b == nil {
			t.Fatal("expected mattermost:alice bucket to be populated on teardown")
		}

		assert.NotEmpty(t, b.Get(repliedThreadsKey(serviceMattermost)))

		seenRoot := b.Bucket(seenIDsBucketName(serviceMattermost))
		if seenRoot == nil || seenRoot.Bucket([]byte("ch1")) == nil {
			t.Fatal("expected shortIDs bucket for ch1 to be populated on teardown")
		}

		return nil
	})
	assert.NoError(t, err)
}

func TestLoginGoogleChatIsNotExperimental(t *testing.T) {
	u, rc := newRecordingTestUserBridge(t, "", &replayTestBridge{protocol: serviceGoogleChat})
	u.br = nil

	svcUser := &User{UserInfo: &bridge.UserInfo{Nick: serviceGoogleChat, User: serviceGoogleChat, Host: serviceName}}
	loginGoogleChat(u, svcUser, []string{"help"})

	out := rc.take()
	assert.Contains(t, out, "usage: LOGIN")
	assert.NotContains(t, out, "EXPERIMENTAL")
}

func TestLoginMatrixIsNotExperimental(t *testing.T) {
	u, rc := newRecordingTestUserBridge(t, "", &replayTestBridge{protocol: serviceMatrix})
	u.br = nil

	svcUser := &User{UserInfo: &bridge.UserInfo{Nick: serviceMatrix, User: serviceMatrix, Host: serviceName}}
	loginMatrix(u, svcUser, nil)

	out := rc.take()
	assert.Contains(t, out, "need LOGIN")
	assert.NotContains(t, out, "EXPERIMENTAL")
}

func TestLoginSignalIsNotExperimental(t *testing.T) {
	u, rc := newRecordingTestUserBridge(t, "", &replayTestBridge{protocol: serviceSignal})
	u.br = nil

	svcUser := &User{UserInfo: &bridge.UserInfo{Nick: serviceSignal, User: serviceSignal, Host: serviceName}}
	loginSignal(u, svcUser, []string{"help"})

	out := rc.take()
	if signal.Enabled() {
		assert.Contains(t, out, "usage: LOGIN")
	} else {
		assert.Contains(t, out, signal.ErrNotCompiled.Error())
	}

	assert.NotContains(t, out, "EXPERIMENTAL")
}

type pingTestBridge struct {
	*replayTestBridge

	lastProto []string
	lastCtx   context.Context //nolint:containedctx // Test double capturing context passed to Ping.
	pingErr   error
}

func (b *pingTestBridge) Ping(ctx context.Context, proto ...string) error {
	b.lastCtx = ctx

	b.lastProto = append([]string(nil), proto...)

	if b.pingErr != nil {
		return b.pingErr
	}

	return ctx.Err()
}

func TestCTCPPingSuccessErrorAndChannelDrop(t *testing.T) {
	br := &pingTestBridge{replayTestBridge: &replayTestBridge{protocol: serviceRocketChat}}
	u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
	u.br = br

	// Successful CTCP PING calls br.Ping with no proto (default WS) and emits NOTICE reply.
	assert.True(t, parseCTCP(u.Srv, u, "alice", "\x01PING 12345\x01"))
	assert.Empty(t, br.lastProto)
	assert.Contains(t, rc.take(), ":alice NOTICE "+u.getNick()+" :\x01PING 12345\x01\r\n")

	// Failed br.Ping consumes the CTCP message without sending a fake PONG reply.
	br.pingErr = errors.New("websocket not connected")

	assert.True(t, parseCTCP(u.Srv, u, "alice", "\x01PING 67890\x01"))
	assert.Empty(t, rc.take())

	// CTCP PING targeting the local IRC server itself skips br.Ping and stays responsive.
	assert.True(t, parseCTCP(u.Srv, u, u.Srv.Name(), "\x01PING 99999\x01"))

	serverPong := rc.take()
	assert.Contains(t, serverPong, ":"+u.Srv.Name())
	assert.Contains(t, serverPong, " NOTICE "+u.getNick()+" :\x01PING 99999\x01\r\n")

	// Channel CTCP PING is silently dropped without hitting the bridge.
	br.pingErr = nil
	br.lastProto = []string{"sentinel"}

	assert.True(t, parseCTCP(u.Srv, u, "#general", "\x01PING 11111\x01"))
	assert.Equal(t, []string{"sentinel"}, br.lastProto)
	assert.Empty(t, rc.take())
}

func TestServicePingTransportsAndErrors(t *testing.T) {
	br := &pingTestBridge{replayTestBridge: &replayTestBridge{protocol: serviceMattermost}}
	u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
	u.br = br
	svcUser := &User{UserInfo: &bridge.UserInfo{Nick: serviceMattermost, User: serviceMattermost, Host: serviceName}}

	// Default service ping on dual-transport bridges uses HTTP REST.
	ping(u, svcUser, nil, serviceMattermost)
	assert.Equal(t, []string{"http"}, br.lastProto)
	assert.Contains(t, rc.take(), "PONG (HTTP REST): status=OK")

	// Explicit "ws" probes WebSocket on dual-transport bridges.
	ping(u, svcUser, []string{"ws"}, serviceMattermost)
	assert.Equal(t, []string{"ws"}, br.lastProto)
	assert.Contains(t, rc.take(), "PONG (WebSocket): status=OK")

	for _, proto := range []string{serviceMsTeams, serviceGoogleChat} {
		br.protocol = proto

		ping(u, svcUser, nil, proto)
		assert.Equal(t, []string{"http"}, br.lastProto)
		assert.Contains(t, rc.take(), "PONG (HTTP REST): status=OK")

		ping(u, svcUser, []string{"ws"}, proto)
		assert.Equal(t, []string{"ws"}, br.lastProto)
		assert.Contains(t, rc.take(), "PONG (WebSocket): status=OK")
	}

	// WhatsApp is WebSocket-only: default uses WebSocket, explicit "http" reports unsupported.
	br.protocol = serviceWhatsApp

	ping(u, svcUser, nil, serviceWhatsApp)
	assert.Equal(t, []string{"ws"}, br.lastProto)
	assert.Contains(t, rc.take(), "PONG (WebSocket): status=OK")

	br.lastProto = []string{"sentinel"}

	ping(u, svcUser, []string{"http"}, serviceWhatsApp)
	assert.Equal(t, []string{"sentinel"}, br.lastProto)
	assert.Contains(t, rc.take(), "HTTP REST PING is not supported on whatsapp")

	// Matrix is HTTP-only: default uses HTTP REST, explicit "ws" reports unsupported.
	br.protocol = serviceMatrix

	ping(u, svcUser, nil, serviceMatrix)
	assert.Equal(t, []string{"http"}, br.lastProto)
	assert.Contains(t, rc.take(), "PONG (HTTP REST): status=OK")

	br.lastProto = []string{"sentinel"}

	ping(u, svcUser, []string{"ws"}, serviceMatrix)
	assert.Equal(t, []string{"sentinel"}, br.lastProto)
	assert.Contains(t, rc.take(), "WebSocket PING is not supported on matrix")

	// Errors report the resolved transport label.
	br.protocol = serviceSignal
	br.pingErr = errors.New("boom")

	ping(u, svcUser, []string{"ws"}, serviceSignal)
	assert.Equal(t, []string{"ws"}, br.lastProto)
	assert.Contains(t, rc.take(), "WebSocket PING failed: boom")

	// Service ping uses sessionContext so logout cancels in-flight probes.
	br.pingErr = nil
	br.protocol = serviceMattermost

	sessCtx, sessCancel := context.WithCancel(t.Context())
	sessCancel()

	u.eventLoopMutex.Lock()
	u.sessionCtx = sessCtx
	u.eventLoopMutex.Unlock()

	ping(u, svcUser, nil, serviceMattermost)
	assert.Contains(t, rc.take(), "HTTP REST PING failed: context canceled")

	// Invalid arg / help prints usage.
	ping(u, svcUser, []string{"help"}, serviceMattermost)
	assert.Contains(t, rc.take(), "usage: PING [http|ws]")
}

func TestParseReplayDurationArgSupportsDayAndWeekUnits(t *testing.T) {
	before := time.Now()
	maxReplay := 31 * 24 * time.Hour

	since7d, reason7d, ok := parseReplayDurationArg("7d", maxReplay)
	assert.True(t, ok)
	assert.Equal(t, "user requested: 7d", reason7d)

	delta7d := before.Sub(time.UnixMilli(since7d))
	assert.InDelta(t, float64(7*24*time.Hour), float64(delta7d), float64(time.Minute))

	since2w, _, ok := parseReplayDurationArg("2w", maxReplay)
	assert.True(t, ok)

	delta2w := before.Sub(time.UnixMilli(since2w))
	assert.InDelta(t, float64(14*24*time.Hour), float64(delta2w), float64(time.Minute))

	// Exceeding maxReplay clamps to maxReplay.
	since90d, _, ok := parseReplayDurationArg("90d", maxReplay)
	assert.True(t, ok)

	delta90d := before.Sub(time.UnixMilli(since90d))
	assert.InDelta(t, float64(maxReplay), float64(delta90d), float64(time.Minute))

	_, _, ok = parseReplayDurationArg("-3d", maxReplay)
	assert.False(t, ok)

	_, _, ok = parseReplayDurationArg("0d", maxReplay)
	assert.False(t, ok)
}
