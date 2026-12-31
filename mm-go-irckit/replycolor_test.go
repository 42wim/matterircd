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

func applyReplyColorLine(line string) string {
	out, _ := keepReplyContextColor(line, false, testReplyContextColor)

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
			raw, _ := colorizeReaction(tt.text, testReactionColor, testReplyContextColor)
			recolored, recoloredCtx := colorizeReplyContext(raw, "root", testReplyContextColor)
			assert.Equal(t, raw, recolored, "context must not be colored twice")
			assert.False(t, recoloredCtx)

			got := applyReplyColorLine(raw)
			assert.Equal(t, tt.want, got)

			unchanged, unchangedCtx := colorizeReaction(tt.text, "", "")
			assert.Equal(t, tt.text, unchanged)
			assert.False(t, unchangedCtx)
		})
	}

	const text = "\x1dadded reaction: +1\x1d (re @alice: hello)"

	labelOnly, labelOnlyCtx := colorizeReaction(text, testReactionColor, "")
	assert.Equal(t, "\x1d\x0306added reaction\x03: +1\x1d (re @alice: hello)", labelOnly)
	assert.False(t, labelOnlyCtx)

	// When ReplyContextColor is disabled, label-only coloring does not strip control bytes from reaction text.
	labelRaw, labelRawCtx := colorizeReaction("\x1dadded reaction: a\x1ab\x1d", testReactionColor, "")
	assert.Equal(t, "\x1d\x0306added reaction\x03: a\x1ab\x1d", labelRaw)
	assert.False(t, labelRawCtx)

	ctxOnly, ctxOnlyFlag := colorizeReaction(text, "", testReplyContextColor)
	assert.True(t, ctxOnlyFlag)
	assert.Equal(t, "\x1dadded reaction: +1\x1d \x0314(re @alice: hello)\x03", applyReplyColorLine(ctxOnly))

	// Non-(re reaction context and mention trailers are handled cleanly.
	customRaw, customFlag := colorizeReaction("\x1dadded reaction: +1\x1d [quote \x0312link\x03 end] (@me)", testReactionColor, testReplyContextColor)
	assert.True(t, customFlag)
	assert.Equal(t, "\x1d\x0306added reaction\x03: +1\x1d \x0314[quote \x0312link\x0314 end]\x03 (@me)", applyReplyColorLine(customRaw))

	// Mention-only trailer on a reaction with no reply context is not colored as reply context.
	mentionOnlyRaw, mentionOnlyFlag := colorizeReaction("\x1dadded reaction: +1\x1d (@me)", testReactionColor, testReplyContextColor)
	assert.False(t, mentionOnlyFlag)
	assert.Equal(t, "\x1d\x0306added reaction\x03: +1\x1d (@me)", mentionOnlyRaw)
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
			raw, _ := colorizeReplyContext(tt.text, "root", testReplyContextColor)
			assert.Equal(t, tt.want, applyReplyColorLine(raw))

			noParent, noParentFlag := colorizeReplyContext(tt.text, "", testReplyContextColor)
			assert.Equal(t, tt.text, noParent, "only replies have a context")
			assert.False(t, noParentFlag)

			noColor, noColorFlag := colorizeReplyContext(tt.text, "root", "")
			assert.Equal(t, tt.text, noColor)
			assert.False(t, noColorFlag)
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
			assert.NotContains(t, out, utils.ReplyContextStartMarker)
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
				assert.NotContains(t, line, utils.ReplyContextStartMarker)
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
	assert.NotContains(t, out, utils.ReplyContextStartMarker)
	assert.NotContains(t, out, utils.ReplyContextEndMarker)
}

func TestReplyContextColorNoFalsePositiveHijackOrSearchCorruption(t *testing.T) {
	const cfg = "[slack]\nCollapseScrollback = true\nReplyContextColor = \"12\"\nMarkdownLinkText = '\\x0312'\nMarkdownLinkURL = '\\x0310'\n"

	u, br, rc := newReplyColorTestBridge(t, cfg)
	bob := replyColorTestSender()

	// Non-reply whose link text begins with "(re" and uses the same color code as ReplyContextColor
	// must NOT hijack subsequent lines or rewrite inner link resets.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "C1",
		Sender:    bob,
		MessageID: "m-nonreply",
		Text:      "[(re)lease notes](https://example.com)\nSecond line stays uncolored",
	}))

	out := rc.take()
	assert.Contains(t, out, ":Second line stays uncolored\r\n")
	assert.NotContains(t, out, "\x0312Second line")
	assert.NotContains(t, out, utils.ReplyContextStartMarker)
	assert.NotContains(t, out, utils.ReplyContextEndMarker)

	// Search highlighting must not invoke keepReplyContextColor on matching link colors.
	dispatchHistoricalEvent(u.sessionContext(), u, br, nil, &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			ChannelID: "C1",
			Sender:    bob,
			MessageID: "m-search",
			ParentID:  "m1",
			Text:      "[(re)view](https://example.com)\nport 12 (re @alice: hi)",
			CreateAt:  1700000000000,
		},
	}, "", []*regexp.Regexp{regexp.MustCompile("(12)")}, false)

	searchOut := rc.take()
	assert.Contains(t, searchOut, "port \x0212\x02 (re @alice: hi)\r\n")
	assert.NotContains(t, searchOut, "\x03\x0212\x02port")

	// Real reply containing a same-color "(re" link in the body must only color the trailing reply context.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "C1",
		Sender:    bob,
		MessageID: "m-reply-link",
		ParentID:  "m1",
		Text:      "[(re)lease](https://example.com) body text (re @alice: hi)",
	}))

	replyOut := rc.take()
	assert.Contains(t, replyOut, ")\x03 body text \x0312(re @alice: hi)\x03\r\n")

	// Body containing literal color+"(re" must not prevent coloring the real trailing reply context,
	// and literal sentinel bytes inside the message/quote must be stripped cleanly.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "C1",
		Sender:    bob,
		MessageID: "m-literal-color",
		ParentID:  "m1",
		Text:      "\x0312(re pasted) body\x1a (re @alice: hi\x1cthere)",
	}))

	litOut := rc.take()
	assert.Contains(t, litOut, "body \x0312(re @alice: hithere)\x03\r\n")
	assert.NotContains(t, litOut, utils.ReplyContextStartMarker)
	assert.NotContains(t, litOut, utils.ReplyContextEndMarker)

	// Spoofed \x1c before \x1a<color> must not leak raw \x1c, hijack line 2, or suppress real reply coloring.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "C1",
		Sender:    bob,
		MessageID: "m-spoof-reversed",
		ParentID:  "m1",
		Text:      "foo\x1cbar \x1a\x0312baz\nSecond line (re @alice: real quote)",
	}))

	spoofRevOut := rc.take()
	assert.Contains(t, spoofRevOut, ":foobar \x0312baz\r\n")
	assert.Contains(t, spoofRevOut, ":Second line \x0312(re @alice: real quote)\x03\r\n")
	assert.NotContains(t, spoofRevOut, utils.ReplyContextStartMarker)
	assert.NotContains(t, spoofRevOut, utils.ReplyContextEndMarker)

	// Spoofed \x1a<color>...\x1c span in body must not suppress real reply coloring or leak \x1c from prefix.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "C1",
		Sender:    bob,
		MessageID: "m-spoof-inline",
		ParentID:  "m1",
		Text:      "x\x1cy \x1a\x0312spoof\x1c body (re @alice: real)",
	}))

	spoofInlineOut := rc.take()
	assert.Contains(t, spoofInlineOut, "xy \x0312spoof body \x0312(re @alice: real)\x03\r\n")
	assert.NotContains(t, spoofInlineOut, utils.ReplyContextStartMarker)
	assert.NotContains(t, spoofInlineOut, utils.ReplyContextEndMarker)
}

func TestReplyContextColorHexAndBgBlockquoteWrap(t *testing.T) {
	tests := []struct {
		name         string
		bqConfig     string
		wantContains string
	}{
		{
			name:         "hex blockquote bar",
			bqConfig:     "MarkdownBlockQuoteChar = '\\x0400aa00|\\x04'\n",
			wantContains: "\x0400aa00|\x04\x0314 quoted",
		},
		{
			name:         "mIRC bg blockquote bar",
			bqConfig:     "MarkdownBlockQuoteChar = '\\x0303,01|\\x03'\n",
			wantContains: "\x0303,01|\x03\x0314 quoted",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, br, rc := newReplyColorTestBridge(t, "HardLineSplit = true\n"+replyColorTestConfig+tt.bqConfig)

			assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
				ChannelID: "C1",
				Sender:    replyColorTestSender(),
				MessageID: "m2",
				ParentID:  "m1",
				Text:      "> " + strings.Repeat("body ", 60) + "(re @alice: " + strings.Repeat("quoted ", 120) + "end)",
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
				assert.Contains(t, line, tt.wantContains)
				assert.True(t, strings.HasSuffix(line, "\x03\r\n"), "line must close color: %q", line)
			}
		})
	}
}

func TestReplyContextColorReplayHardLineSplitWireBudget(t *testing.T) {
	const cfg = "HardLineSplit = true\n" +
		"[slack]\n" +
		"PrefixContext = true\n" +
		"ThreadContext = \"slack+post\"\n" +
		"ThreadContextColor = \"dark\"\n" +
		"ReplyContextColor = \"14\"\n"

	br := &replyColorTestBridge{
		replayTestBridge: &replayTestBridge{
			protocol: serviceSlack,
			channels: []*bridge.ChannelInfo{{ID: "C_LONG", Name: "engineering-platform-incidents-alerts"}},
		},
	}
	u, rc := newRecordingTestUserBridge(t, cfg, br.replayTestBridge)
	br.cfg = u.cfg
	u.setBridgeLocked(br)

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

	br.getReplayEvents = func(context.Context, string, int64) []*bridge.Event {
		return []*bridge.Event{{
			Type: "channel_message",
			Data: &bridge.ChannelMessageEvent{
				ChannelID: "C_LONG",
				Sender:    longSender,
				MessageID: "12345678901234567890123456",
				ParentID:  "98765432109876543210987654",
				Text:      "ok (re @alice: " + strings.Repeat("word ", 120) + strings.Repeat("x", 450) + " end)",
				CreateAt:  1700000000000,
			},
		}}
	}

	assert.True(t, u.replayHistory(&bridge.ChannelInfo{ID: "C_LONG", Name: "engineering-platform-incidents-alerts"}, 1, "manual"))

	out := rc.take()

	var replayLines []string

	for line := range strings.Lines(out) {
		if strings.Contains(line, "word") || strings.Contains(line, "xxxx") {
			replayLines = append(replayLines, line)
		}
	}

	assert.Greater(t, len(replayLines), 2)

	for i, line := range replayLines {
		assert.LessOrEqual(t, len(line), 512, "replay wire line %d exceeded 512 bytes: len=%d", i, len(line))
		assert.True(t, strings.HasSuffix(line, "\x03\r\n"), "replay line %d must close color: %q", i, line)
		assert.NotContains(t, line, utils.ReplyContextStartMarker)
		assert.NotContains(t, line, utils.ReplyContextEndMarker)

		if i > 0 {
			assert.Contains(t, line, "\x0314")
		}

		// Pre-wrapping respects wireTextBudget so line 1 is not double-wrapped into a tiny orphan fragment.
		if i == 0 {
			assert.Greater(t, len(line), 350, "line 0 unexpectedly short: %q", line)
		}
	}

	// Verify there is no tiny double-wrapped word fragment between full word-wrapped lines.
	wordOnlyCount := 0
	shortWordLines := 0

	for _, line := range replayLines {
		if strings.Contains(line, "word") && !strings.Contains(line, "xxxx") {
			wordOnlyCount++

			if len(line) < 200 {
				shortWordLines++
			}
		}
	}

	assert.GreaterOrEqual(t, wordOnlyCount, 2)
	assert.LessOrEqual(t, shortWordLines, 1, "unexpected double-wrapped orphan fragments among replay word lines")
}

func TestReactionShowMentionsDoesNotMatchColorDigits(t *testing.T) {
	const cfg = replyColorTestConfig + "ShowMentions = true\n"

	u, br, rc := newReplyColorTestBridge(t, cfg)
	u.setMentionKeys([]string{"06", "14", "team-alpha"})

	// Reaction with no mention key in the uncolored text must not match digits inside \x0306 / \x0314.
	out := deliverReplyColorTest(t, u, br, rc, "channel reaction", " (re @alice: hello)")
	assert.Contains(t, out, "\x1d\x0306added reaction\x03: 👍\x1d \x0314(re @alice: hello)\x03\r\n")
	assert.NotContains(t, out, "(@"+u.getNick()+")")

	// A real mention key in the quoted text keeps (@me) outside the reply context color.
	outMention := deliverReplyColorTest(t, u, br, rc, "channel reaction", " (re @alice: ping team-alpha)")
	assert.Contains(t, outMention, "\x1d\x0306added reaction\x03: 👍\x1d \x0314(re @alice: ping team-alpha)\x03 (@"+u.getNick()+")\r\n")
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

func TestReplyContextColorBlankLineInReplayAndScrollback(t *testing.T) {
	u, br, rc := newReplyColorTestBridge(t, replyColorTestConfig)

	ev := &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			ChannelID: "C1",
			Sender:    replyColorTestSender(),
			MessageID: "m-blank-reply",
			ParentID:  "m-root",
			Text:      "ok (re @alice: line1\n\nline3)",
			CreateAt:  1700000000000,
		},
	}

	dispatchHistoricalEvent(u.sessionContext(), u, br, nil, ev, "", nil, false)

	scrollOut := rc.take()
	assert.Contains(t, scrollOut, "\x0314(re @alice: line1\x03\r\n")
	assert.Contains(t, scrollOut, "\x0314line3)\x03\r\n")
	assert.NotContains(t, scrollOut, "\x0314\x03", "scrollback blank line inside reply context must not emit dead color pair")

	br.getReplayEvents = func(context.Context, string, int64) []*bridge.Event {
		return []*bridge.Event{ev}
	}

	assert.True(t, u.replayHistory(&bridge.ChannelInfo{ID: "C1", Name: "general"}, 1, "manual"))

	replayOut := rc.take()
	assert.Contains(t, replayOut, "\x0314(re @alice: line1\x03\r\n")
	assert.Contains(t, replayOut, "\x0314line3)\x03\r\n")
	assert.NotContains(t, replayOut, "\x0314\x03", "replay blank line inside reply context must not emit dead color pair")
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

	// mIRC fg+bg, 1-digit bg + digit guard, tight hex limits, and repeated control codes stay within limit.
	for _, tc := range []struct {
		name  string
		input string
		limit int
	}{
		{name: "mIRC fg+bg", input: "\x0300,14" + strings.Repeat("a", 90) + "\x03", limit: 60},
		{name: "mIRC 1-digit bg + digit", input: "\x0300,5" + strings.Repeat("9", 90) + "\x03", limit: 60},
		{name: "hex tight limit", input: "\x040088ff,112233" + strings.Repeat("a", 40) + "\x04", limit: 25},
		{name: "repeated hex codes after prefix", input: "| " + strings.Repeat(" ", 180) + strings.Repeat("\x040088ff,112233", 50) + "a", limit: 206},
		{name: "repeated bare resets", input: "\x0304" + strings.Repeat("\x03", 600) + "a", limit: 12},
		{name: "hex wide prefix under 32 wrapLimit", input: "| " + strings.Repeat(" ", 28) + "\x040088ff,112233😀b\x04", limit: 46},
		{name: "hex wide prefix at 32 wrapLimit", input: "| " + strings.Repeat(" ", 14) + "\x040088ff,112233a\x040088ff,112233😀b\x04", limit: 47},
		{name: "hex wide prefix at 21 wrapLimit", input: "| " + strings.Repeat(" ", 18) + "\x040088ff,112233😀b\x04", limit: 36},
		{name: "hex wide prefix at 20 wrapLimit", input: "| " + strings.Repeat(" ", 17) + "a\x040088ff,112233😀b\x04", limit: 35},
		{name: "mIRC wide prefix under 32 wrapLimit", input: "| " + strings.Repeat(" ", 28) + "\x0300,14😀b\x03", limit: 40},
		{name: "mIRC wide prefix at 21 wrapLimit", input: "| " + strings.Repeat(" ", 18) + "\x0300,14😀b\x03", limit: 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := wrapWireLine(tc.input, tc.limit, true)
			lines := strings.Split(wrapped, "\n")
			assert.Greater(t, len(lines), 1)

			for i, l := range lines {
				assert.LessOrEqual(t, len(l), tc.limit, "line %d exceeded limit %d: len=%d (%q)", i, tc.limit, len(l), l)
			}
		})
	}

	// Hard split inside a \x02\x02 color-open guard or at wrapLimit == 1 must not leave unmatched \x02.
	for _, tc := range []struct {
		input string
		limit int
	}{
		{input: "aaaaa\x0314\x02\x02,599999\x03", limit: 18},
		{input: "\x0304a\x02\x02b", limit: 10},
		{input: "\x0314\x02\x02\x02\x02aaaaaa", limit: 15},
	} {
		guardWrapped := wrapWireLine(tc.input, tc.limit, true)
		for l := range strings.SplitSeq(guardWrapped, "\n") {
			assert.Equal(t, 0, strings.Count(l, "\x02")%2, "unbalanced bold toggle on line: %q", l)
		}
	}

	// Empty inner span with markerRel < 0 (blank line inside open reply context or isolated opener)
	// must not emit dead \x0314\x03 pairs while preserving replyContextOpen=true.
	blankMid, openBlankMid := keepReplyContextColor("", true, testReplyContextColor)
	assert.Empty(t, blankMid)
	assert.True(t, openBlankMid)

	isolatedOpen, openIsolated := keepReplyContextColor(utils.ReplyContextStartMarker+testReplyContextColor, false, testReplyContextColor)
	assert.Empty(t, isolatedOpen)
	assert.True(t, openIsolated)

	prefixOnlyOpen, openPrefixOnly := keepReplyContextColor("ok "+utils.ReplyContextStartMarker+testReplyContextColor, false, testReplyContextColor)
	assert.Equal(t, "ok ", prefixOnlyOpen)
	assert.True(t, openPrefixOnly)

	// Column-0 reaction context starting with ",digit" must still emit the \x02\x02 guard.
	col0Comma, openComma := keepReplyContextColor(utils.ReplyContextStartMarker+"\x0314,5 items\x03"+utils.ReplyContextEndMarker, false, testReplyContextColor)
	assert.False(t, openComma)
	assert.Equal(t, "\x0314\x02\x02,5 items\x03", col0Comma)

	// Empty inner span with trailing suffix must not emit a dead \x0314\x03 color pair.
	emptyInner, openEmpty := keepReplyContextColor("\x03"+utils.ReplyContextEndMarker+" (@me)", true, testReplyContextColor)
	assert.False(t, openEmpty)
	assert.Equal(t, " (@me)", emptyInner)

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
				_, _ = colorizeReplyContext(tc.text, "root", tc.color)
			}
		})
	}
}

func BenchmarkColorizeReaction(b *testing.B) {
	const reactionText = "\x1dadded reaction: +1\x1d (re @alice: hello)"

	b.Run("Disabled", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			_, _ = colorizeReaction(reactionText, "", "")
		}
	})

	b.Run("Enabled", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			_, _ = colorizeReaction(reactionText, testReactionColor, testReplyContextColor)
		}
	})
}

func BenchmarkKeepReplyContextColor(b *testing.B) {
	singleLine, _ := colorizeReplyContext("ok (re @alice: hello)", "root", testReplyContextColor)
	withReset, _ := colorizeReplyContext("ok (re @alice: hello\x0f ...)", "root", testReplyContextColor)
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
