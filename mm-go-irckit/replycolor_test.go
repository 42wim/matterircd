package irckit

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	"github.com/stretchr/testify/assert"
)

const (
	testReactionColor     = "\x0306"
	testReplyContextColor = "\x0314"

	replyColorTestConfig = "[slack]\nCollapseScrollback = true\nReactionColor = \"6\"\nReplyContextColor = \"14\"\n"
)

func applyReplyColorLine(line, color string) string {
	out, _ := keepReplyContextColor(line, false, color)

	return out
}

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
		{
			name: "missing leading italic delimiter stays unchanged",
			text: "foo: bar\x1dbaz",
			want: "foo: bar\x1dbaz",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := colorizeReaction(tt.text, testReactionColor, testReplyContextColor)
			assert.Equal(t, raw, colorizeReplyContext(raw, "root", testReplyContextColor), "context must not be colored twice")

			got := applyReplyColorLine(raw, testReplyContextColor)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.text, colorizeReaction(tt.text, "", ""))
		})
	}

	const text = "\x1dadded reaction: +1\x1d (re @alice: hello)"

	assert.Equal(t, "\x1d\x0306added reaction\x03: +1\x1d (re @alice: hello)", colorizeReaction(text, testReactionColor, ""))
	assert.Equal(t, "\x1dadded reaction: +1\x1d \x0314(re @alice: hello)\x03", applyReplyColorLine(colorizeReaction(text, "", testReplyContextColor), testReplyContextColor))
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
		{name: "unbalanced open paren in quoted message", text: "ok (re @alice: (foo) and :()", want: "ok \x0314(re @alice: (foo) and :()\x03"},
		{name: "nested reply context", text: "ok (re @alice: see (re @bob: deploy))", want: "ok \x0314(re @alice: see (re @bob: deploy))\x03"},
		{name: "nested reply in unknown sender", text: "ok (re: see (re @bob: deploy))", want: "ok \x0314(re: see (re @bob: deploy))\x03"},
		{name: "body mention of re before actual context", text: "see (re @alice: foo) please (re @bob: bar)", want: "see (re @alice: foo) please \x0314(re @bob: bar)\x03"},
		{name: "edited", text: "ok (re @alice: hello) \x1d(edited)\x1d", want: "ok \x0314(re @alice: hello)\x03 \x1d(edited)\x1d"},
		{name: "mention suffix", text: "ok (re @alice: hello) (@me)", want: "ok \x0314(re @alice: hello)\x03 (@me)"},
		{name: "unicode mention suffix", text: "ok (re @alice: hello) (🔔 me)", want: "ok \x0314(re @alice: hello)\x03 (🔔 me)"},
		{name: "replied highlight", text: "ok (re @me, @alice: hello)", want: "ok \x0314(re @me, @alice: hello)\x03"},
		{name: "custom non-@ replied highlight", text: "ok (re replied, @alice: hello)", want: "ok \x0314(re replied, @alice: hello)\x03"},
		{name: "unknown sender with ascii replied highlight", text: "ok (re: hello) (re @me)", want: "ok \x0314(re: hello)\x03 (re @me)"},
		{name: "unknown sender with custom replied highlight", text: "ok (re: hello) (re replied)", want: "ok \x0314(re: hello)\x03 (re replied)"},
		{name: "action", text: "\x01ACTION waves (re @alice: hello)\x01", want: "\x01ACTION waves \x0314(re @alice: hello)\x03\x01"},
		{
			name: "attachment end marker",
			text: "ok (re @alice: hello)" + utils.AttachmentMarkerEnd,
			want: "ok \x0314(re @alice: hello)\x03" + utils.AttachmentMarkerEnd,
		},
		{
			name: "attachment end marker before mention suffix",
			text: "ok (re @alice: hello)" + utils.AttachmentMarkerEnd + " (@me)",
			want: "ok \x0314(re @alice: hello)\x03" + utils.AttachmentMarkerEnd + " (@me)",
		},
		{name: "highlight tag only", text: "ok (re @me)", want: "ok (re @me)"},
		{name: "body mention followed by unrelated trailing parenthetical", text: "see (re @alice: hello) for context (FYI)", want: "see (re @alice: hello) for context (FYI)"},
		{name: "not at the end", text: "see (re @alice: hello) please", want: "see (re @alice: hello) please"},
		{name: "no context", text: "ok (really)", want: "ok (really)"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := colorizeReplyContext(tt.text, "root", testReplyContextColor)
			assert.Equal(t, tt.want, applyReplyColorLine(raw, testReplyContextColor))
			assert.Equal(t, tt.text, colorizeReplyContext(tt.text, "", testReplyContextColor), "only replies have a context")
			assert.Equal(t, tt.text, colorizeReplyContext(tt.text, "root", ""))
		})
	}
}

func TestStripReplyContextSharedParsing(t *testing.T) {
	direct, broadcast := classifyReplayMention("OK (re @testalice: heads up @here) \x1d(edited)\x1d", testBridgeUser)
	assert.False(t, direct)
	assert.False(t, broadcast)

	direct, broadcast = classifyReplayMention("OK (re: heads up @here)", testBridgeUser)
	assert.False(t, direct)
	assert.False(t, broadcast)

	// Disjoint trailing parenthetical must not cause an earlier (re @...) in the body to eat mentions.
	direct, broadcast = classifyReplayMention("see (re @alice: hello) for context @"+testBridgeUser+" (FYI)", testBridgeUser)
	assert.True(t, direct)
	assert.False(t, broadcast)
}

type replyColorTestBridge struct {
	*replayTestBridge

	cfg *config.Config
}

func (b *replyColorTestBridge) FormatterConfig() *config.FormatterConfig {
	if b.cfg != nil {
		return &b.cfg.Slack().Formatter
	}

	return &config.FormatterConfig{}
}

func newReplyColorTestBridge(t *testing.T, tomlContent string) (*User, *replyColorTestBridge, *recordNetConn) {
	t.Helper()

	br := &replyColorTestBridge{
		replayTestBridge: &replayTestBridge{
			protocol: serviceSlack,
			channels: []*bridge.ChannelInfo{{ID: "C1", Name: "ops"}},
		},
	}
	u, rc := newRecordingTestUserBridge(t, tomlContent, br.replayTestBridge)
	br.cfg = u.cfg
	u.setBridgeLocked(br)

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

		stub, ok := br.(*replyColorTestBridge)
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
			assert.NotContains(t, out, utils.ReplyContextEndMarker)
			assert.Equal(t, strings.Contains(kind, "reaction"), strings.Contains(out, "\x1d\x0306added reaction\x03: 👍\x1d"))

			// Resets from inline code and shortened replies do not end the context color,
			// without emitting duplicate color codes around inline code's closing backtick.
			out = deliverReplyColorTest(t, u, br, rc, kind, " (re @alice: run `foo` now\x0f ...)")
			assert.Contains(t, out, "\x0f\x0314` now\x0f\x0314 ...)\x03\r\n")
			assert.NotContains(t, out, "\x0f\x0314`\x0314")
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
				assert.NotContains(t, line, utils.ReplyContextEndMarker)

				if i > 0 {
					assert.Contains(t, line, "\x0314word")
				}
			}
		})
	}
}

func TestReplyContextColorReactionRemove(t *testing.T) {
	u, br, rc := newReplyColorTestBridge(t, replyColorTestConfig)
	bob := replyColorTestSender()

	assert.True(t, u.handleReactionEvent(br, 0, &bridge.ReactionRemoveEvent{
		ChannelID: "C1", Sender: bob, Receiver: bob, MessageID: "m1", Reaction: "+1", Message: " (re @alice: hello)",
	}))

	out := rc.take()
	assert.Contains(t, out, "\x1d\x0306removed reaction\x03: 👍\x1d \x0314(re @alice: hello)\x03\r\n")
	assert.NotContains(t, out, utils.ReplyContextEndMarker)

	assert.True(t, u.handleReactionEvent(br, 0, &bridge.ReactionRemoveEvent{
		ChannelID: "D1", ChannelType: "D", Sender: bob, Receiver: bob, MessageID: "m1", Reaction: "+1", Message: " (re @alice: hello)",
	}))

	out = rc.take()
	assert.Contains(t, out, "\x1d\x0306removed reaction\x03: 👍\x1d \x0314(re @alice: hello)\x03\r\n")
	assert.NotContains(t, out, utils.ReplyContextEndMarker)
}

func TestReplyContextColorDeferredMarkdownAndHex(t *testing.T) {
	const mircLinkConfig = replyColorTestConfig + "MarkdownLinkText = '\\x0312'\nMarkdownLinkURL = '\\x0310'\n"

	u, br, rc := newReplyColorTestBridge(t, mircLinkConfig)

	// Deferred Markdown link inside reply context keeps context color after the link
	// and across subsequent wrapped lines.
	out := deliverReplyColorTest(t, u, br, rc, "channel reply", " (re @alice: see [docs](https://example.com) and "+strings.Repeat("word ", 120)+"end)")
	assert.Contains(t, out, "\x0312docs\x0314\u00a0\x0312(\x03\x0310https://example.com\x03\x0312)\x0314 and ")

	var wordLines []string

	for line := range strings.Lines(out) {
		if strings.Contains(line, "word") {
			wordLines = append(wordLines, line)
		}
	}

	assert.Greater(t, len(wordLines), 1)

	for i, line := range wordLines {
		assert.True(t, strings.HasSuffix(line, "\x03\r\n"), "line %d must close color: %q", i, line)

		if i > 0 {
			assert.Contains(t, line, "\x0314word")
		}
	}

	// Hex color links inside reply context also restore context color after \x04 reset.
	const hexLinkConfig = replyColorTestConfig + "MarkdownLinkText = '\\x040088ff'\n"

	uHex, brHex, rcHex := newReplyColorTestBridge(t, hexLinkConfig)
	outHex := deliverReplyColorTest(t, uHex, brHex, rcHex, "channel reply", " (re @alice: see [docs](https://example.com) after)")
	assert.Contains(t, outHex, "\x040088ffdocs\x04\x0314\u00a0\x040088ff(\x04\x0314https://example.com\x040088ff)\x04\x0314 after)\x03\r\n")
}

func TestReplyContextColorCommaDigitGuard(t *testing.T) {
	const cfg = replyColorTestConfig + "MarkdownLinkText = '\\x0312'\n"

	u, br, rc := newReplyColorTestBridge(t, cfg)

	// ",5" after a colored link or \x0f must be guarded so IRC does not parse \x0314,5 as a background color.
	out := deliverReplyColorTest(t, u, br, rc, "channel reply", " (re @alice: see \x0312item\x03,5 and \x0308code\x11\x0f,7 done)")
	assert.Contains(t, out, "\x0312item\x0314\x02\x02,5 and \x0308code\x11\x0f\x0314\x02\x02,7 done)\x03\r\n")

	// Wrapped continuation line starting with ",500" must also be guarded.
	line, open := keepReplyContextColor(",500 next words", true, testReplyContextColor)
	assert.True(t, open)
	assert.Equal(t, "\x0314\x02\x02,500 next words\x03", line)
}

func TestReplyContextColorColoredBlockquoteWrap(t *testing.T) {
	const cfg = replyColorTestConfig + "MarkdownBlockQuoteChar = '\\x0303|\\x03'\n"

	u, br, rc := newReplyColorTestBridge(t, cfg)
	bob := replyColorTestSender()

	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "C1",
		Sender:    bob,
		MessageID: "m2",
		ParentID:  "m1",
		Text:      "> " + strings.Repeat("body ", 60) + "(re @alice: " + strings.Repeat("quoted ", 80) + "end)",
	}))

	out := rc.take()

	var contLines []string

	for line := range strings.Lines(out) {
		if strings.Contains(line, "quoted") && !strings.Contains(line, "(re @alice:") {
			contLines = append(contLines, line)
		}
	}

	assert.NotEmpty(t, contLines)

	for _, line := range contLines {
		assert.Contains(t, line, "\x0303|\x0314 quoted")
		assert.True(t, strings.HasSuffix(line, "\x03\r\n"), "line must close color: %q", line)
	}
}

func TestReplyContextColorHardLineSplitAndScrollbackContext(t *testing.T) {
	const cfg = "HardLineSplit = true\n" +
		"[slack]\n" +
		"CollapseScrollback = true\n" +
		"PrefixContext = true\n" +
		"ThreadContext = \"slack+post\"\n" +
		"ThreadContextColor = \"dark\"\n" +
		"ReactionColor = \"6\"\n" +
		"ReplyContextColor = \"14\"\n"

	br := &replayTestBridge{
		protocol: serviceSlack,
		channels: []*bridge.ChannelInfo{{ID: "C_LONG", Name: "engineering-platform-incidents-alerts"}},
	}
	u, rc := newRecordingTestUserBridge(t, cfg, br)

	if srv, ok := u.Srv.(*server); ok {
		srv.u = u
	}

	ch := u.Srv.ChannelWithName("C_LONG", "#engineering-platform-incidents-alerts")
	_ = ch.Join(u)
	_ = rc.take()

	longSender := &bridge.UserInfo{
		Nick:     "firstname.lastname",
		Username: "firstname.lastname",
		User:     "u-long",
		Ident:    "firstname.lastname",
		Host:     "matrix.company.example.com",
	}

	// Live channel with long prefix + long channel name under HardLineSplit.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "C_LONG",
		Sender:    longSender,
		MessageID: "12345678901234567890123456",
		ParentID:  "98765432109876543210987654",
		Text:      "ok (re @alice: " + strings.Repeat("word ", 200) + "end)",
	}))

	liveOut := rc.take()

	var liveLines []string

	for line := range strings.Lines(liveOut) {
		if strings.Contains(line, "word") {
			liveLines = append(liveLines, line)
		}
	}

	assert.Greater(t, len(liveLines), 1)

	for i, line := range liveLines {
		assert.LessOrEqual(t, len(line), 512, "IRC wire line %d exceeded 512 bytes: len=%d", i, len(line))
		assert.True(t, strings.HasSuffix(line, "\x03\r\n"), "live line %d must close color: %q", i, line)

		if i > 0 {
			assert.Contains(t, line, "\x0314word")
		}
	}

	// Scrollback with unshortened dual thread IDs + timestamp + long unbroken token under HardLineSplit.
	ev := &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			ChannelID: "C_LONG",
			Sender:    longSender,
			MessageID: "12345678901234567890123456",
			ParentID:  "98765432109876543210987654",
			Text:      "ok (re @alice: " + strings.Repeat("word ", 120) + strings.Repeat("x", 450) + " end)",
			CreateAt:  1700000000000,
		},
	}

	dispatchHistoricalEvent(u.sessionContext(), u, br, nil, ev, "", nil, false)

	sbOut := rc.take()

	var sbLines []string

	for line := range strings.Lines(sbOut) {
		if strings.Contains(line, "word") || strings.Contains(line, "xxxx") {
			sbLines = append(sbLines, line)
		}
	}

	assert.Greater(t, len(sbLines), 2)

	for i, line := range sbLines {
		assert.LessOrEqual(t, len(line), 512, "scrollback wire line %d exceeded 512 bytes: len=%d", i, len(line))
		assert.True(t, strings.HasSuffix(line, "\x03\r\n"), "scrollback line %d must close color: %q", i, line)
		assert.NotContains(t, line, utils.ReplyContextEndMarker)

		if i > 0 {
			assert.Contains(t, line, "\x0314")
		}
	}
}

func TestReplyContextColorUnclosedCodeFenceNoSentinelLeak(t *testing.T) {
	const cfg = replyColorTestConfig + "SyntaxHighlighting = \"terminal256:pygments\"\n"

	u, br, rc := newReplyColorTestBridge(t, cfg)

	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "C1",
		Sender:    replyColorTestSender(),
		MessageID: "m2",
		ParentID:  "m1",
		Text:      "```go\nfmt.Println(\"hi\") (re @alice: hello)",
	}))

	out := rc.take()
	assert.Contains(t, out, "Println")
	assert.NotContains(t, out, utils.ReplyContextEndMarker)
}

func TestReplyContextColorEmptyScrollbackDoesNotJoinMessages(t *testing.T) {
	u, br, rc := newReplyColorTestBridge(t, replyColorTestConfig)

	dispatchHistoricalEvent(u.sessionContext(), u, br, nil, &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			ChannelID: "C1",
			Sender:    replyColorTestSender(),
			MessageID: "m-empty",
			Text:      "   ",
			CreateAt:  1700000000000,
		},
	}, "", nil, false)

	assert.Empty(t, rc.take())

	_, hasMessages := u.Srv.HasChannel("&messages")
	assert.False(t, hasMessages)
}

func TestWrapWireLineHexBudgetAndColoredBlockquote(t *testing.T) {
	const limit = 60

	hexLine := "\x040088ff,112233" + strings.Repeat("a", 90) + "\x04"
	wrappedHex := wrapWireLine(hexLine, limit, true)
	hexLines := strings.Split(wrappedHex, "\n")
	assert.Greater(t, len(hexLines), 1)

	for i, l := range hexLines {
		assert.LessOrEqual(t, len(l), limit, "hex wire line %d exceeded limit %d: len=%d", i, limit, len(l))
		assert.True(t, strings.HasPrefix(l, "\x040088ff,112233"), "line %d missing hex open: %q", i, l)
		assert.True(t, strings.HasSuffix(l, "\x04"), "line %d missing hex close: %q", i, l)
	}

	bqLine := "\x0303|\x0314 " + strings.Repeat("word ", 20) + "end\x03"
	wrappedBQ := wrapWireLine(bqLine, 45, false)
	bqLines := strings.Split(wrappedBQ, "\n")
	assert.Greater(t, len(bqLines), 1)

	for i, l := range bqLines {
		assert.True(t, strings.HasPrefix(l, "\x0303|\x0314 "), "blockquote line %d lost prefix colors: %q", i, l)
		assert.True(t, strings.HasSuffix(l, "\x03"), "blockquote line %d missing close: %q", i, l)
	}

	// A lone end-marker line produced by a hard split collapses to empty and closes open state.
	lone, open := keepReplyContextColor(utils.ReplyContextEndMarker, true, testReplyContextColor)
	assert.Empty(t, lone)
	assert.False(t, open)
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

func BenchmarkColorizeReplyContext(b *testing.B) {
	cases := []struct {
		name  string
		text  string
		color string
	}{
		{name: "Disabled", text: "ok (re @alice: hello)", color: ""},
		{name: "SingleLine", text: "ok (re @alice: hello)", color: testReplyContextColor},
		{name: "WithTrailers", text: "ok (re @alice: hello) \x1d(edited)\x1d (@me)", color: testReplyContextColor},
		{name: "WithInnerColoredLink", text: "ok (re @alice: see \x0312docs\x03 here)", color: testReplyContextColor},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				_ = colorizeReplyContext(tc.text, "root", tc.color)
			}
		})
	}
}

func BenchmarkColorizeReaction(b *testing.B) {
	const reactionText = "\x1dadded reaction: +1\x1d (re @alice: hello)"

	b.Run("Disabled", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			_ = colorizeReaction(reactionText, "", "")
		}
	})

	b.Run("Enabled", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			_ = colorizeReaction(reactionText, testReactionColor, testReplyContextColor)
		}
	})
}

func BenchmarkKeepReplyContextColor(b *testing.B) {
	singleLine := colorizeReplyContext("ok (re @alice: hello)", "root", testReplyContextColor)
	withReset := colorizeReplyContext("ok (re @alice: hello\x0f ...)", "root", testReplyContextColor)
	wrappedLine := "continuation words of the quoted message"

	b.Run("Disabled", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			_, _ = keepReplyContextColor("ok (re @alice: hello)", false, "")
		}
	})

	b.Run("SingleLineNoReset", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			_, _ = keepReplyContextColor(singleLine, false, testReplyContextColor)
		}
	})

	b.Run("SingleLineWithReset", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			_, _ = keepReplyContextColor(withReset, false, testReplyContextColor)
		}
	})

	b.Run("WrappedContinuation", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			_, _ = keepReplyContextColor(wrappedLine, true, testReplyContextColor)
		}
	})
}
