package irckit

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/utils"
	"github.com/stretchr/testify/assert"
)

const (
	testReactionColor     = "\x0306"
	testReplyContextColor = "\x0314"

	replyColorTestConfig = "[slack]\nCollapseScrollback = true\nReactionColor = \"6\"\nReplyContextColor = \"14\"\n"
)

func TestColorizeReaction(t *testing.T) {
	tests := []struct {
		name string
		text string
		want string
	}{
		{
			name: "reply context",
			text: "\x1dadded reaction: +1\x1d (re @alice: hello)",
			want: "\x1d\x0306added reaction\x03: +1\x1d \x0314(re @alice: hello)\x03",
		},
		{
			name: "no reply context",
			text: "\x1dremoved reaction: +1\x1d",
			want: "\x1d\x0306removed reaction\x03: +1\x1d",
		},
		{
			name: "colored link in context",
			text: "\x1dadded reaction: +1\x1d (re @alice: \x0312link\x03 here)",
			want: "\x1d\x0306added reaction\x03: +1\x1d \x0314(re @alice: \x0312link\x0314 here)\x03",
		},
		{
			name: "unrelated text",
			text: "connection is shut down",
			want: "connection is shut down",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := colorizeReaction(tt.text, testReactionColor, testReplyContextColor)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.want, colorizeReplyContext(got, "root", testReplyContextColor), "context must not be colored twice")
			assert.Equal(t, tt.text, colorizeReaction(tt.text, "", ""))
		})
	}

	const text = "\x1dadded reaction: +1\x1d (re @alice: hello)"

	assert.Equal(t, "\x1d\x0306added reaction\x03: +1\x1d (re @alice: hello)", colorizeReaction(text, testReactionColor, ""))
	assert.Equal(t, "\x1dadded reaction: +1\x1d \x0314(re @alice: hello)\x03", colorizeReaction(text, "", testReplyContextColor))
}

func TestColorizeReplyContext(t *testing.T) {
	tests := []struct {
		name string
		text string
		want string
	}{
		{name: "reply", text: "ok (re @alice: hello)", want: "ok \x0314(re @alice: hello)\x03"},
		{name: "empty reply", text: "(re @alice: hello)", want: "\x0314(re @alice: hello)\x03"},
		{name: "unknown sender", text: "ok (re: hello)", want: "ok \x0314(re: hello)\x03"},
		{name: "parentheses in quoted message", text: "ok (re @alice: a (re: b) :))", want: "ok \x0314(re @alice: a (re: b) :))\x03"},
		{name: "edited", text: "ok (re @alice: hello) \x1d(edited)\x1d", want: "ok \x0314(re @alice: hello)\x03 \x1d(edited)\x1d"},
		{name: "mention suffix", text: "ok (re @alice: hello) (@me)", want: "ok \x0314(re @alice: hello)\x03 (@me)"},
		{name: "unicode mention suffix", text: "ok (re @alice: hello) (🔔 me)", want: "ok \x0314(re @alice: hello)\x03 (🔔 me)"},
		{name: "replied highlight", text: "ok (re @me, @alice: hello)", want: "ok \x0314(re @me, @alice: hello)\x03"},
		{name: "action", text: "\x01ACTION waves (re @alice: hello)\x01", want: "\x01ACTION waves \x0314(re @alice: hello)\x03\x01"},
		{
			name: "attachment end marker",
			text: "ok (re @alice: hello)" + utils.AttachmentMarkerEnd,
			want: "ok \x0314(re @alice: hello)\x03" + utils.AttachmentMarkerEnd,
		},
		{name: "highlight tag only", text: "ok (re @me)", want: "ok (re @me)"},
		{name: "not at the end", text: "see (re @alice: hello) please", want: "see (re @alice: hello) please"},
		{name: "no context", text: "ok (really)", want: "ok (really)"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, colorizeReplyContext(tt.text, "root", testReplyContextColor))
			assert.Equal(t, tt.text, colorizeReplyContext(tt.text, "", testReplyContextColor), "only replies have a context")
			assert.Equal(t, tt.text, colorizeReplyContext(tt.text, "root", ""))
		})
	}
}

func newReplyColorTestBridge(t *testing.T, tomlContent string) (*User, *replayTestBridge, *recordNetConn) {
	t.Helper()

	br := &replayTestBridge{
		protocol: serviceSlack,
		channels: []*bridge.ChannelInfo{{ID: "C1", Name: "ops"}},
	}
	u, rc := newRecordingTestUserBridge(t, tomlContent, br)

	if srv, ok := u.Srv.(*server); ok {
		srv.u = u
	}

	ch := u.Srv.ChannelWithName("C1", "#ops")
	_ = ch.Join(u)
	_ = rc.take()

	return u, br, rc
}

func replyColorTestSender() *bridge.UserInfo {
	// Long enough that a full line does not fit the wire limit without reserving room.
	return &bridge.UserInfo{Nick: "firstname.lastname", Username: "bob", User: "u-bob", Ident: "firstname.lastname", Host: "chat.example"}
}

// deliverReplyColorTest sends an event through the live handlers and returns what the client got.
func deliverReplyColorTest(t *testing.T, u *User, br bridge.Bridger, rc *recordNetConn, kind, replyContext string) string {
	t.Helper()

	bob := replyColorTestSender()

	switch kind {
	case "channel reaction", "dm reaction":
		event := &bridge.ReactionAddEvent{ChannelID: "C1", Sender: bob, Receiver: bob, MessageID: "m1", Reaction: "+1", Message: replyContext}
		if kind == "dm reaction" {
			event.ChannelID, event.ChannelType = "D1", "D"
		}

		assert.True(t, u.handleReactionEvent(br, 0, event))
	case "channel reply":
		assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID: "C1", Sender: bob, MessageID: "m2", ParentID: "m1", Text: "ok" + replyContext, Event: eventPostEdited,
		}))
	case "dm reply":
		assert.True(t, u.handleDirectMessageEvent(br, 0, &bridge.DirectMessageEvent{
			ChannelID: "D1", Sender: bob, Receiver: bob, MessageID: "m2", ParentID: "m1", Text: "ok" + replyContext, Event: eventPostEdited,
		}))
	case "replay", "scrollback":
		event := &bridge.Event{Type: "channel_message", Data: &bridge.ChannelMessageEvent{
			ChannelID: "C1", Sender: bob, MessageID: "m2", ParentID: "m1", Text: "ok" + replyContext, CreateAt: 1700000000000,
		}}

		if kind == "scrollback" {
			dispatchHistoricalEvent(u.sessionContext(), u, br, nil, event, "", nil, false)
			break
		}

		stub, ok := br.(*replayTestBridge)
		assert.True(t, ok)

		stub.getReplayEvents = func(context.Context, string, int64) []*bridge.Event { return []*bridge.Event{event} }

		assert.True(t, u.replayHistory(&bridge.ChannelInfo{ID: "C1", Name: "ops"}, 1, "manual"))
	}

	return rc.take()
}

func TestReplyContextColorOutput(t *testing.T) {
	for _, kind := range []string{"channel reaction", "dm reaction", "channel reply", "dm reply", "replay", "scrollback"} {
		t.Run(kind, func(t *testing.T) {
			u, br, rc := newReplyColorTestBridge(t, replyColorTestConfig)

			out := deliverReplyColorTest(t, u, br, rc, kind, " (re @alice: hello)")
			assert.Contains(t, out, " \x0314(re @alice: hello)\x03\r\n")
			assert.Equal(t, strings.Contains(kind, "reaction"), strings.Contains(out, "\x1d\x0306added reaction\x03: 👍\x1d"))

			// Resets from inline code and shortened replies do not end the context color.
			out = deliverReplyColorTest(t, u, br, rc, kind, " (re @alice: run `foo` now\x0f ...)")
			assert.Contains(t, out, "\x0f\x0314`\x0314 now\x0f\x0314 ...)\x03\r\n")
			assert.Equal(t, strings.Count(out, "\x0f"), strings.Count(out, "\x0f\x0314"))

			// Every line of a wrapped context is colored, without leftovers from splitting twice.
			out = deliverReplyColorTest(t, u, br, rc, kind, " (re @alice: "+strings.Repeat("word ", 200)+"end)")

			var lines []string

			for line := range strings.Lines(out) {
				if strings.Contains(line, "word") {
					lines = append(lines, line)
				}
			}

			assert.Greater(t, len(lines), 1)

			for i, line := range lines {
				assert.True(t, strings.HasSuffix(line, "\x03\r\n"), "context must be closed: %q", line)

				if i > 0 {
					assert.Contains(t, line, "\x0314word")
				}
			}
		})
	}
}

func TestReplyContextColorOffByDefault(t *testing.T) {
	for _, kind := range []string{"channel reaction", "dm reaction", "channel reply", "dm reply", "replay", "scrollback"} {
		t.Run(kind, func(t *testing.T) {
			u, br, rc := newReplyColorTestBridge(t, "[slack]\nCollapseScrollback = true\n")

			out := deliverReplyColorTest(t, u, br, rc, kind, " (re @alice: hello\x0f ...)")
			assert.Contains(t, out, " (re @alice: hello\x0f ...)\r\n")
			assert.NotContains(t, out, "\x03")
		})
	}
}

func TestReplyContextColorKeepsBodyFormatting(t *testing.T) {
	u, br, rc := newReplyColorTestBridge(t, replyColorTestConfig)

	// Only resets inside the context reopen its color.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "C1", Sender: replyColorTestSender(), MessageID: "m2", ParentID: "m1", Text: "run `foo` now (re @alice: hello)",
	}))
	assert.Contains(t, rc.take(), "\x0f` now \x0314(re @alice: hello)\x03\r\n")

	// A context after a closing code fence is still recognized, and moved to its own line.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "C1", Sender: replyColorTestSender(), MessageID: "m3", ParentID: "m1", Text: "```\nfoo\n``` (re @alice: hello)",
	}))

	out := rc.take()
	assert.Contains(t, out, ":\x0314(re @alice: hello)\x03\r\n")
	assert.NotContains(t, out, "```")
}

func TestReplyContextColorSkippedInSearch(t *testing.T) {
	u, br, rc := newReplyColorTestBridge(t, replyColorTestConfig)

	dispatchHistoricalEvent(u.sessionContext(), u, br, nil, &bridge.Event{Type: "channel_message", Data: &bridge.ChannelMessageEvent{
		ChannelID: "C1", Sender: replyColorTestSender(), MessageID: "m2", ParentID: "m1", Text: "port 14 (re @alice: hello)", CreateAt: 1700000000000,
	}}, "", []*regexp.Regexp{regexp.MustCompile("(14)")}, false)
	assert.Contains(t, rc.take(), "port \x0214\x02 (re @alice: hello)\r\n")
}

func TestReactionFilterMatchesUncoloredText(t *testing.T) {
	const toml = replyColorTestConfig + "\n[[slack.MessageFilter]]\nChannel = \"*\"\nUser = \"*\"\nMatch = \"added reaction: 👍\"\n"

	for _, kind := range []string{"channel reaction", "dm reaction"} {
		t.Run(kind, func(t *testing.T) {
			u, br, rc := newReplyColorTestBridge(t, toml)

			assert.NotContains(t, deliverReplyColorTest(t, u, br, rc, kind, " (re @alice: hello)"), "reaction")
		})
	}
}
