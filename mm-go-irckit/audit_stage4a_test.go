package irckit

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/sorcix/irc"
	"github.com/stretchr/testify/assert"
)

type nilMeStage4aBridge struct {
	replayTestBridge
}

func (b *nilMeStage4aBridge) GetMe() *bridge.UserInfo {
	return nil
}

func (b *nilMeStage4aBridge) GetChannelID(_ context.Context, _, _ string) string {
	return ""
}

func (b *nilMeStage4aBridge) Part(_ context.Context, _ string) error {
	return nil
}

func (b *nilMeStage4aBridge) GetPosts(_ context.Context, _ string, _ int) []*bridge.Event {
	return nil
}

func (b *nilMeStage4aBridge) Topic(_ context.Context, _ string) string {
	return ""
}

func (b *nilMeStage4aBridge) GetChannel(_ context.Context, _ string) (*bridge.ChannelInfo, error) {
	return nil, nil //nolint:nilnil // exercises nil-info guard when a bridge returns (nil, nil)
}

func (b *nilMeStage4aBridge) CreateChannel(_ context.Context, _, _ string) (*bridge.ChannelInfo, error) {
	return nil, nil //nolint:nilnil // exercises nil-info guard when a bridge returns (nil, nil)
}

func newStage4aServiceUser(nick string) *User {
	svc := NewUser(nil)
	svc.UserInfo = &bridge.UserInfo{Nick: nick, User: nick, Host: serviceName}

	return svc
}

func TestBridgeTeamIDAndNilGetMeServiceCommandsDoNotPanic(t *testing.T) {
	t.Parallel()

	br := &nilMeStage4aBridge{
		replayTestBridge: replayTestBridge{
			protocol: serviceMattermost,
		},
	}

	assert.Empty(t, bridgeTeamID(nil))
	assert.Empty(t, bridgeTeamID(br))

	u, _ := newRecordingTestUserBridge(t, "", &br.replayTestBridge)
	u.setBridgeLocked(br)

	svc := newStage4aServiceUser(serviceMattermost)
	u.Srv.Add(svc)

	// None of these commands or server lookups should panic when GetMe(),
	// GetChannel(), CreateChannel(), or historical events return nil.
	replay(u, svc, []string{"#bugs"}, serviceMattermost)
	part(u, svc, []string{"#bugs"}, serviceMattermost)
	_, _, ok := resolvePermalinkChannel(u.sessionContext(), u, br, "#bugs")
	assert.False(t, ok)
	scrollback(u, svc, []string{"#bugs", "5"}, serviceMattermost)
	updatelastviewed(u, svc, []string{"#bugs"}, serviceMattermost)
	channelHeader(u, svc, []string{"get", "#bugs"}, serviceMattermost)
	channelCmd(u, svc, []string{"create", "#new-bugs"}, serviceMattermost)
	channelCmd(u, svc, []string{"info", "#bugs"}, serviceMattermost)
	dispatchHistoricalEvent(u.sessionContext(), u, br, svc, nil, "", nil, false)

	ch := u.Srv.Channel("missing-chan-id")
	assert.NotNil(t, ch)
}

func TestLoginRedactionStripsIRCFormatting(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		trailing string
	}{
		{name: "reset prefix", trailing: "\x0flogin srv team alice supersecret123"},
		{name: "color prefix", trailing: "\x0304login srv team alice supersecret123"},
		{name: "bold wrapped", trailing: "\x02LOGIN\x02 srv team alice supersecret123"},
		{name: "hex color prefix", trailing: "\x04ff0000login srv team alice supersecret123"},
		{name: "underline quoted", trailing: "\x1f\"login\"\x1f srv team alice supersecret123"},
		{name: "reverse and italic", trailing: "\x16\x1dlogin\x0f srv team alice supersecret123"},
		{name: "backslash escaped", trailing: `\login srv team alice supersecret123`},
		{name: "mid-word backslash escaped", trailing: `lo\gin srv team alice supersecret123`},
		{name: "inline quoted", trailing: `l"o"gin srv team alice supersecret123`},
		{name: "unclosed quote fallback", trailing: `"login srv team alice supersecret123`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			msg := &irc.Message{
				Command:  irc.PRIVMSG,
				Params:   []string{serviceMattermost},
				Trailing: tc.trailing,
			}

			assert.True(t, isSensitiveIncomingMsg(msg), "expected %q to be treated as sensitive", tc.trailing)

			line := incomingLogLine(msg)
			assert.Equal(t, "<- PRIVMSG mattermost :login [redacted]", line)
			assert.NotContains(t, line, "supersecret123")

			redacted := redactIncomingMsg(msg)
			assert.Equal(t, "login [redacted]", redacted.Trailing)
			assert.NotContains(t, redacted.String(), "supersecret123")
		})
	}
}

func TestCmdPrivMsgSkipsIrc2MarkdownForServiceBot(t *testing.T) {
	t.Parallel()

	br := &replayTestBridge{protocol: serviceMattermost}
	u, rc := newRecordingTestUserBridge(t, "", br)
	u.setBridgeLocked(br)

	svc := newStage4aServiceUser(serviceMattermost)
	u.Srv.Add(svc)

	_ = rc.take()

	// "\x0fping" would be stripped to "ping" by utils.Irc2Markdown and execute the
	// ping command. Skipping Irc2Markdown keeps "\x0fping" intact so handleServiceBot
	// treats it as an unknown command ("possible commands: ...").
	msg := &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{serviceMattermost},
		Trailing: "\x0fping",
	}

	err := CmdPrivMsg(u.Srv, u, msg)
	if err != nil {
		t.Fatalf("CmdPrivMsg failed: %v", err)
	}

	assert.Equal(t, "<redacted>", msg.Trailing)

	deadline := time.Now().Add(2 * time.Second)
	got := ""

	for time.Now().Before(deadline) {
		got += rc.take()
		if strings.Contains(got, "<command> help for more info") {
			break
		}

		time.Sleep(5 * time.Millisecond)
	}

	assert.Contains(t, got, "possible commands:")
	assert.Contains(t, got, "<command> help for more info")
}

type searchDMStage4aBridge struct {
	replayTestBridge

	dmUsers      map[string]*bridge.UserInfo
	channelNames map[string]string
	searchEvents []*bridge.Event
}

func (b *searchDMStage4aBridge) SearchPosts(_ context.Context, _ string) []*bridge.Event {
	return b.searchEvents
}

func (b *searchDMStage4aBridge) GetChannelName(_ context.Context, channelID string) string {
	return b.channelNames[channelID]
}

func (b *searchDMStage4aBridge) IsDMChannelName(name string) bool {
	return strings.Contains(name, "__")
}

func (b *searchDMStage4aBridge) GetDMUser(_ context.Context, channelName string) *bridge.UserInfo {
	return b.dmUsers[channelName]
}

func TestSearchOutboundDMNotMisroutedWhenTermMatchesNick(t *testing.T) {
	t.Parallel()

	br := &searchDMStage4aBridge{
		replayTestBridge: replayTestBridge{
			protocol: serviceMattermost,
		},
		channelNames: map[string]string{
			"dm-charlie": "me__charlie",
		},
		dmUsers: map[string]*bridge.UserInfo{
			"me__charlie": {Nick: "charlie", User: "u-charlie", Username: "charlie", Ghost: true},
		},
		searchEvents: []*bridge.Event{
			{
				Type: "direct_message",
				Data: &bridge.DirectMessageEvent{
					ChannelID: "dm-charlie",
					MessageID: "post-1",
					Text:      "did you talk to alice?",
					Sender:    &bridge.UserInfo{Nick: "testuser", User: "me", Me: true},
					CreateAt:  1700000000000,
				},
			},
		},
	}

	u, rc := newRecordingTestUserBridge(t, "", &br.replayTestBridge)
	u.setBridgeLocked(br)

	_ = u.createUserFromInfo(&bridge.UserInfo{Nick: "alice", User: "u-alice", Username: "alice", Ghost: true})
	_ = u.createUserFromInfo(&bridge.UserInfo{Nick: "charlie", User: "u-charlie", Username: "charlie", Ghost: true})
	svc := newStage4aServiceUser(serviceMattermost)
	u.Srv.Add(svc)

	_ = rc.take()

	// Searching for "alice" must route our outbound DM to charlie's query window, NOT alice's.
	search(u, svc, []string{"alice"}, serviceMattermost)

	out := rc.take()
	assert.Contains(t, out, "PRIVMSG charlie :")
	assert.NotContains(t, out, "PRIVMSG alice :")
}

type modifyDMStage4aBridge struct {
	replayTestBridge

	dmChanByUser map[string]string
	modifiedID   string
	modifiedText string
}

func (b *modifyDMStage4aBridge) ModifyPost(_ context.Context, msgID, text string) error {
	b.modifiedID = msgID
	b.modifiedText = text

	return nil
}

func (b *modifyDMStage4aBridge) GetDMChannelID(_ context.Context, userID string) string {
	return b.dmChanByUser[userID]
}

func TestParseModifyMsgDMSavesLastViewedUnderDMChannelID(t *testing.T) {
	t.Parallel()

	br := &modifyDMStage4aBridge{
		replayTestBridge: replayTestBridge{
			protocol: serviceMattermost,
		},
		dmChanByUser: map[string]string{
			"user-bob": "dm-chan-bob",
		},
	}

	u, db := newTestUserBridge(t, "", &br.replayTestBridge)
	u.setBridgeLocked(br)
	u.setMsgLast("user-bob", "post1234567890123456789012", "")

	msg := &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{"bob"},
		Trailing: "s//updated dm text",
	}

	handled := parseModifyMsg(u.Srv, u, msg, "user-bob", true)
	assert.True(t, handled)
	assert.Equal(t, "post1234567890123456789012", br.modifiedID)
	assert.Equal(t, "updated dm text", br.modifiedText)

	// Flush debounced lastViewedAt writes and verify key is dm-chan-bob, NOT user-bob.
	tsDM, okDM := readSavedLastViewed(t, db, u, "dm-chan-bob")
	assert.True(t, okDM)
	assert.Positive(t, tsDM)

	_, okUser := readSavedLastViewed(t, db, u, "user-bob")
	assert.False(t, okUser)
}
