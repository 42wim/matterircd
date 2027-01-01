package slack

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/slackclient"
	"github.com/sirupsen/logrus"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
)

const testSlackChannelID = "C0BQRTTFYAK"

func assertSlackIDRoundTrip(t *testing.T, channelID, ts string) {
	t.Helper()

	id := encodeSlackID(channelID, ts)
	if !assert.NotEmpty(t, id) {
		t.FailNow()
	}

	assert.GreaterOrEqual(t, len(id), slackIDMinLen)
	assert.LessOrEqual(t, len(id), slackIDMaxLen)
	assert.NotEqual(t, 26, len(id), "must never match Mattermost 26-char ID length")

	for i := range len(id) {
		c := id[i]
		assert.True(t, (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z'), "expected [0-9a-z], got %q", c)
	}

	gotCh, gotTS, ok := decodeSlackID(id)
	if !assert.True(t, ok) {
		t.FailNow()
	}

	assert.Equal(t, channelID, gotCh)
	assert.Equal(t, ts, gotTS)

	// Case-insensitive decode still restores exact channelID case.
	gotChUpper, gotTSUpper, okUpper := decodeSlackID(strings.ToUpper(id))
	if !assert.True(t, okUpper) {
		t.FailNow()
	}

	assert.Equal(t, channelID, gotChUpper)
	assert.Equal(t, ts, gotTSUpper)
}

func TestEncodeDecodeSlackID(t *testing.T) {
	tests := []struct {
		name      string
		channelID string
		ts        string
		wantLen   int
	}{
		{
			name:      "standard channel and timestamp",
			channelID: testSlackChannelID,
			ts:        "1794617246.259449",
			wantLen:   34,
		},
		{
			name:      "leading zeros in microseconds",
			channelID: "C0123456789",
			ts:        "1794617450.000300",
			wantLen:   34,
		},
		{
			name:      "dm channel",
			channelID: "D01234567",
			ts:        "1700000000.000001",
			wantLen:   34,
		},
		{
			name:      "short channel padded above 26 chars",
			channelID: "C1",
			ts:        "1700000000.123456",
			wantLen:   34,
		},
		{
			name:      "non-standard timestamp fallback",
			channelID: "G0123456789",
			ts:        "01700000000.123",
			wantLen:   47,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertSlackIDRoundTrip(t, tc.channelID, tc.ts)

			if tc.wantLen > 0 {
				assert.Len(t, encodeSlackID(tc.channelID, tc.ts), tc.wantLen)
			}
		})
	}
}

func TestEncodeDecodeSlackIDInvalid(t *testing.T) {
	assert.Empty(t, encodeSlackID("", "1794617246.259449"))
	assert.Empty(t, encodeSlackID(testSlackChannelID, ""))

	invalid := []string{
		"",
		"sl",
		"zhqrffbxupgepj1yquxaftfk4a",
		"$abc123",
		strings.Repeat("z", 34), // 'z' is outside base32 [0-9a-v]
		strings.Repeat("0", 30), // below minimum length
		strings.Repeat("0", 34), // exact min length, invalid Feistel payload
	}

	for _, id := range invalid {
		ch, ts, ok := decodeSlackID(id)
		assert.False(t, ok, "expected decode failure for %q", id)
		assert.Empty(t, ch)
		assert.Empty(t, ts)
	}
}

func TestSlackIDAvalanche(t *testing.T) {
	idA := encodeSlackID(testSlackChannelID, "1794617246.259449")
	idB := encodeSlackID(testSlackChannelID, "1794617246.259450")

	assert.Len(t, idA, 34)
	assert.Len(t, idB, 34)
	assert.NotEqual(t, idA[:5], idB[:5], "adjacent timestamps should not share the same leading prefix")
}

func TestSlackTSMillis(t *testing.T) {
	assert.Equal(t, int64(1794617246259), slackTSMillis("1794617246.259449"))
	assert.Equal(t, int64(1794617450000), slackTSMillis("1794617450.000300"))
}

func TestReplySummary(t *testing.T) {
	threadRootCache, _ := lru.New[string, string](8)
	parentCache, _ := lru.New[string, slackCachedPost](8)

	s := &Slack{
		msgThreadRootCache: threadRootCache,
		msgParentCache:     parentCache,
	}

	s.cachePost(testSlackChannelID, "1794617246.259449", "1794617200.000100", &bridge.UserInfo{Nick: "alice", Ghost: true}, "Hello world this is a longer message")

	cp, ok := s.getCachedPost(context.Background(), testSlackChannelID, "1794617246.259449")
	assert.True(t, ok)
	assert.Equal(t, "1794617200.000100", cp.rootTS)
	assert.Equal(t, "alice", cp.sender.Nick)

	rcHidden := &config.RuntimeConfig{Slack: config.SlackConfig{SharedConfig: config.SharedConfig{HideReplies: true, ShortenRepliesTo: 22}}}
	assert.Empty(t, formatReplySummary(rcHidden, cp))

	rcShort := &config.RuntimeConfig{Slack: config.SlackConfig{SharedConfig: config.SharedConfig{ShortenRepliesTo: 22}}}
	assert.Equal(t, " (re @alice: Hello world this is a \x0f ...)", formatReplySummary(rcShort, cp))

	rcUnicode := &config.RuntimeConfig{
		Slack: config.SlackConfig{
			SharedConfig: config.SharedConfig{
				ShortenRepliesTo: 22,
			},
			Formatter: config.FormatterConfig{Unicode: true},
		},
	}
	assert.Equal(t, " (re @alice: Hello world this is a \x0f …)", formatReplySummary(rcUnicode, cp))

	rcFull := &config.RuntimeConfig{}
	assert.Equal(t, " (re @alice: Hello world this is a longer message)", formatReplySummary(rcFull, cp))
}

func TestDeletedMessageFormatting(t *testing.T) {
	threadRootCache, _ := lru.New[string, string](8)
	parentCache, _ := lru.New[string, slackCachedPost](8)
	evChan := make(chan *bridge.Event, 2)

	s := &Slack{
		eventChan:          evChan,
		msgThreadRootCache: threadRootCache,
		msgParentCache:     parentCache,
	}

	rootTS := "1794617200.000100"
	replyTS := "1794617246.259449"
	sender := &bridge.UserInfo{Nick: "alice", Me: true}
	s.cachePost(testSlackChannelID, replyTS, rootTS, sender, "Testing reply to thread")

	s.handleSlackMessageDeleted(context.Background(), &slack.MessageEvent{
		Msg: slack.Msg{
			Type:             "message",
			SubType:          subTypeMessageDeleted,
			Channel:          testSlackChannelID,
			DeletedTimestamp: replyTS,
		},
	})

	ev := <-evChan
	assert.Equal(t, "channel_message", ev.Type)

	cm, ok := ev.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, sender, cm.Sender)
	assert.Equal(t, encodeSlackID(testSlackChannelID, replyTS), cm.MessageID)
	assert.Equal(t, encodeSlackID(testSlackChannelID, rootTS), cm.ParentID)
	assert.Equal(t, "post_deleted", cm.Event)
	assert.Equal(t, "Testing reply to thread \x1d(deleted)\x1d", cm.Text)

	_, stillCached := s.getCachedPostOnly(testSlackChannelID, replyTS)
	assert.False(t, stillCached)

	rcUnicode := &config.RuntimeConfig{Slack: config.SlackConfig{Formatter: config.FormatterConfig{Unicode: true}}}
	assert.Equal(t, "\x1d(🗑️deleted)\x1d", formatDeletedSlackMsg(rcUnicode, "", ""))
}

func TestSlackArchiveURL(t *testing.T) {
	channelID := testSlackChannelID
	rootTS := "1794557335.563729"
	replyTS := "1794635402.157409"

	assert.Equal(
		t,
		"https://haw-testing.slack.com/archives/C0BQRTTFYAK/p1794557335563729",
		formatSlackArchiveURL("haw-testing", channelID, rootTS, ""),
	)
	assert.Equal(
		t,
		"https://haw-testing.slack.com/archives/C0BQRTTFYAK/p1794557335563729",
		formatSlackArchiveURL("haw-testing", channelID, rootTS, rootTS),
	)

	replyURL := formatSlackArchiveURL("haw-testing", channelID, replyTS, rootTS)
	assert.Equal(
		t,
		"https://haw-testing.slack.com/archives/C0BQRTTFYAK/p1794635402157409?thread_ts=1794557335.563729&cid=C0BQRTTFYAK",
		replyURL,
	)

	gotCh, gotTS, ok := parseSlackArchiveURL(replyURL)
	assert.True(t, ok)
	assert.Equal(t, channelID, gotCh)
	assert.Equal(t, replyTS, gotTS)

	gotRootCh, gotRootTS, okRoot := parseSlackArchiveURL("https://haw-testing.slack.com/archives/C0BQRTTFYAK/p1794557335563729")
	assert.True(t, okRoot)
	assert.Equal(t, channelID, gotRootCh)
	assert.Equal(t, rootTS, gotRootTS)

	for _, bad := range []string{
		"",
		"not-a-url",
		"https://example.com/archives/C0BQRTTFYAK/p1794557335563729",
		"https://haw-testing.slack.com/messages/C0BQRTTFYAK/p1794557335563729",
		"https://haw-testing.slack.com/archives/C0BQRTTFYAK/p123",
	} {
		_, _, okBad := parseSlackArchiveURL(bad)
		assert.False(t, okBad, "expected parse failure for %q", bad)
	}

	s := &Slack{}
	assert.Equal(t, encodeSlackID(channelID, replyTS), s.NormalizePostID(replyURL))
	assert.Equal(t, encodeSlackID(channelID, replyTS), s.NormalizePostID(strings.ToUpper(encodeSlackID(channelID, replyTS))))
	assert.Empty(t, s.NormalizePostID("invalid"))

	events := []*bridge.Event{{
		Data: &bridge.ChannelMessageEvent{
			MessageID: encodeSlackID(channelID, rootTS),
		},
	}}
	assert.Equal(t, rootTS, firstEventRootTS(events))
	assert.Empty(t, s.PostURL(context.Background(), "invalid", events))
	assert.Empty(t, s.PostURL(context.Background(), encodeSlackID(channelID, replyTS), events))
}

func TestFormatPinnedSlackMsg(t *testing.T) {
	codeBlock := "```bash\nTesting\nTesting again\nTesting bash code block...\n```" //nolint:dupword
	itemMsg := &slack.Message{
		Msg: slack.Msg{
			Text: codeBlock,
		},
	}

	assert.Equal(
		t,
		codeBlock+" \x1d(📌pinned)\x1d",
		formatPinnedSlackMsg(nil, true, itemMsg, "", subTypePinAdded, 0, false),
	)
	assert.Equal(
		t,
		codeBlock+" \x1d(unpinned)\x1d",
		formatPinnedSlackMsg(nil, false, itemMsg, "", subTypePinRemoved, 0, false),
	)
	assert.Equal(
		t,
		"hello (re @alice: root) \x1d(📌unpinned)\x1d",
		formatPinnedSlackMsg(nil, true, &slack.Message{Msg: slack.Msg{Text: "hello\n"}}, " (re @alice: root)", subTypePinRemoved, 0, false),
	)
	assert.Equal(
		t,
		"\x01ACTION waves (re @alice: root) \x1d(📌pinned)\x1d\x01",
		formatPinnedSlackMsg(nil, true, &slack.Message{Msg: slack.Msg{SubType: subTypeMeMessage, Text: "waves\n"}}, " (re @alice: root)", subTypePinAdded, 0, false),
	)
	assert.Equal(
		t,
		"> prod \x1d(📌pinned)\x1d",
		formatPinnedSlackMsg(nil, true, &slack.Message{Msg: slack.Msg{
			Attachments: []slack.Attachment{{
				Fields: []slack.AttachmentField{{Title: "Env", Value: "prod", Short: true}},
			}},
		}}, "", subTypePinAdded, 100, true),
	)
	assert.Equal(
		t,
		"\x1d(📌pinned)\x1d",
		formatPinnedSlackMsg(nil, true, &slack.Message{}, "", subTypePinAdded, 0, false),
	)
}

func TestSlackLinkUnfurl(t *testing.T) {
	urlText := "<https://example.com|https://example.com>"
	unfurlEv := &slack.MessageEvent{
		Msg: slack.Msg{
			SubType: subTypeMessageChanged,
		},
		SubMessage: &slack.Msg{
			Text: urlText,
			Attachments: []slack.Attachment{
				{Text: "```bash\necho hi\n```"},
			},
		},
		PreviousMessage: &slack.Msg{
			Text: urlText,
		},
	}

	assert.True(t, isSlackLinkUnfurl(unfurlEv))

	text, ok := formatSlackActionPostText(unfurlEv, true, 100, false)
	assert.True(t, ok)
	assert.Equal(t, "> ```bash\n> echo hi\n> ```", text)

	// Actual user edit (Edited != nil) should not be treated as a link unfurl.
	editedEv := &slack.MessageEvent{
		Msg: slack.Msg{
			SubType: subTypeMessageChanged,
		},
		SubMessage: &slack.Msg{
			Text:   urlText,
			Edited: &slack.Edited{User: "U1", Timestamp: "123.456"},
			Attachments: []slack.Attachment{
				{Text: "preview"},
			},
		},
		PreviousMessage: &slack.Msg{
			Text: urlText,
		},
	}

	assert.False(t, isSlackLinkUnfurl(editedEv))
}

func TestSlackUnchangedUpdate(t *testing.T) {
	edit1 := &slack.Edited{User: "U1", Timestamp: "123.456"}
	edit2 := &slack.Edited{User: "U1", Timestamp: "123.789"}

	sectionA := slack.Blocks{BlockSet: []slack.Block{
		&slack.SectionBlock{Text: &slack.TextBlockObject{Text: "deploy started"}},
	}}
	sectionB := slack.Blocks{BlockSet: []slack.Block{
		&slack.SectionBlock{Text: &slack.TextBlockObject{Text: "deploy finished"}},
	}}

	titleOld := &slack.Msg{Attachments: []slack.Attachment{{Fields: []slack.AttachmentField{{Title: "Step 1", Value: "Running"}}}}}
	titleNew := &slack.Msg{Attachments: []slack.Attachment{{Fields: []slack.AttachmentField{{Title: "Step 1 (retry)", Value: "Running"}}}}}

	shortPacked := &slack.Msg{Attachments: []slack.Attachment{{Fields: []slack.AttachmentField{
		{Title: "A", Value: "1234567890", Short: true},
		{Title: "B", Value: "1234567890", Short: true},
	}}}}
	shortUnpacked := &slack.Msg{Attachments: []slack.Attachment{{Fields: []slack.AttachmentField{
		{Title: "A", Value: "1234567890", Short: false},
		{Title: "B", Value: "1234567890", Short: false},
	}}}}

	for _, tc := range []struct {
		name             string
		subType          string
		msg, prev        *slack.Msg
		shortFieldMaxLen int
		omitFieldTitles  bool
		want             bool
	}{
		{name: "same text", msg: &slack.Msg{Text: "hello", SubType: "thread_broadcast"}, prev: &slack.Msg{Text: "hello"}, want: true},
		{name: "same text after an earlier edit", msg: &slack.Msg{Text: "hello", Edited: edit1}, prev: &slack.Msg{Text: "hello", Edited: &slack.Edited{User: "U1", Timestamp: "123.456"}}, want: true},
		{name: "first edit", msg: &slack.Msg{Text: "hello", Edited: edit1}, prev: &slack.Msg{Text: "hello"}, want: false},
		{name: "another edit", msg: &slack.Msg{Text: "hello", Edited: edit2}, prev: &slack.Msg{Text: "hello", Edited: edit1}, want: false},
		{name: "new text", msg: &slack.Msg{Text: "hello again"}, prev: &slack.Msg{Text: "hello"}, want: false},
		{name: "link unfurl", msg: &slack.Msg{Text: "hello", Attachments: []slack.Attachment{{Text: "preview"}}}, prev: &slack.Msg{Text: "hello"}, want: false},
		{name: "unrendered attachment metadata only", msg: &slack.Msg{Text: "hello", Attachments: []slack.Attachment{{Color: "#36a64f", Footer: "meta"}}}, prev: &slack.Msg{Text: "hello"}, want: true},
		{name: "changed attachment", msg: &slack.Msg{Attachments: []slack.Attachment{{Text: "done"}}}, prev: &slack.Msg{Attachments: []slack.Attachment{{Text: "running"}}}, want: false},
		{name: "unchanged block-kit message", msg: &slack.Msg{Blocks: sectionA}, prev: &slack.Msg{Blocks: sectionA}, want: true},
		{name: "changed block-kit message", msg: &slack.Msg{Blocks: sectionB}, prev: &slack.Msg{Blocks: sectionA}, want: false},
		{name: "field title changed with titles shown", msg: titleNew, prev: titleOld, omitFieldTitles: false, want: false},
		{name: "field title changed with titles omitted", msg: titleNew, prev: titleOld, omitFieldTitles: true, want: true},
		{name: "short field wrap changed at default width", msg: shortUnpacked, prev: shortPacked, shortFieldMaxLen: 0, want: false},
		{name: "short field wrap identical at narrow width", msg: shortUnpacked, prev: shortPacked, shortFieldMaxLen: 25, want: true},
		{name: "unknown previous message", msg: &slack.Msg{Text: "hello"}, prev: nil, want: false},
		{name: "nil submessage", msg: nil, prev: &slack.Msg{Text: "hello"}, want: false},
		{name: "non-message_changed subtype", subType: "thread_broadcast", msg: &slack.Msg{Text: "hello"}, prev: &slack.Msg{Text: "hello"}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subType := tc.subType
			if subType == "" {
				subType = subTypeMessageChanged
			}

			ev := &slack.MessageEvent{Msg: slack.Msg{SubType: subType}, SubMessage: tc.msg, PreviousMessage: tc.prev}
			assert.Equal(t, tc.want, isSlackUnchangedUpdate(ev, tc.shortFieldMaxLen, tc.omitFieldTitles))
		})
	}
}

func TestSlackThreadBroadcastIsSentOnce(t *testing.T) {
	const (
		rootTS  = "1700000000.000100"
		replyTS = "1700000001.000100"
	)

	sc := slackclient.New(slackclient.Credentials{})
	sc.UpdateUser(slack.User{ID: "U_BOB", Name: "bob"})
	sc.UpdateChannel(testSlackChannelID, "general")
	sc.SetChannelJoined(testSlackChannelID, true)

	evCh := make(chan *bridge.Event, 4)

	s, err := newTestSlackBridge(loadTestSlackConfig(t, "[slack]\n"), sc, evCh)
	if err != nil {
		t.Fatalf("newTestSlackBridge: %v", err)
	}

	s.cachePost(testSlackChannelID, rootTS, rootTS, &bridge.UserInfo{Nick: "alice", User: "U_ALICE"}, "root")

	reply := slack.Msg{
		Channel: testSlackChannelID, User: "U_BOB", SubType: "thread_broadcast",
		Timestamp: replyTS, ThreadTimestamp: rootTS, Text: "reply",
	}
	prevReply := reply
	prevReply.SubType = ""

	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{Msg: reply})
	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg:             slack.Msg{Channel: testSlackChannelID, SubType: subTypeMessageChanged, Timestamp: "1700000001.000200"},
		SubMessage:      &reply,
		PreviousMessage: &prevReply,
	})

	if assert.Len(t, evCh, 1) {
		ev, ok := (<-evCh).Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Equal(t, "reply (re @alice: root)", ev.Text)
	}

	// Editing the reply later is still shown.
	edited := reply
	edited.Text = "reply 2"
	edited.Edited = &slack.Edited{User: "U_BOB", Timestamp: "1700000002.000000"}

	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg:             slack.Msg{Channel: testSlackChannelID, SubType: subTypeMessageChanged, Timestamp: "1700000002.000100"},
		SubMessage:      &edited,
		PreviousMessage: &reply,
	})

	if assert.Len(t, evCh, 1) {
		ev, ok := (<-evCh).Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Equal(t, "post_edited", ev.Event)
		assert.Contains(t, ev.Text, "reply 2 (re @alice: root) \x1d(")
	}

	// A subsequent metadata-only message_changed on the already-edited reply is skipped.
	editedCopy := edited
	editedCopy.Edited = &slack.Edited{User: "U_BOB", Timestamp: "1700000002.000000"}

	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg:             slack.Msg{Channel: testSlackChannelID, SubType: subTypeMessageChanged, Timestamp: "1700000003.000100"},
		SubMessage:      &editedCopy,
		PreviousMessage: &edited,
	})
	assert.Empty(t, evCh)
}

func TestSlackUnchangedUpdateOptionsAndLogExclude(t *testing.T) {
	sc := slackclient.New(slackclient.Credentials{})
	sc.UpdateUser(slack.User{ID: "U_BOT", Name: "deploy-bot"})
	sc.UpdateUser(slack.User{ID: "U_ALICE", Name: "alice"})
	sc.UpdateChannel(testSlackChannelID, "general")
	sc.UpdateChannel("C_NOISY", "noisy")
	sc.SetChannelJoined(testSlackChannelID, true)
	sc.SetChannelJoined("C_NOISY", true)

	evCh := make(chan *bridge.Event, 4)
	cfg := loadTestSlackConfig(t, `
[slack]
MessageAttachmentShortFieldMaxLineLength = 25
MessageAttachmentOmitFieldTitles = true
LogExcludeUsers = ["deploy-bot"]
LogExcludeChannels = ["#noisy"]
`)

	s, err := newTestSlackBridge(cfg, sc, evCh)
	if err != nil {
		t.Fatalf("newTestSlackBridge: %v", err)
	}

	prevLogger := logger

	var logBuf bytes.Buffer

	testLog := newLogger()
	testLog.Logger.SetOutput(&logBuf)
	testLog.Logger.SetLevel(logrus.DebugLevel)
	logger = testLog

	t.Cleanup(func() {
		logger = prevLogger
	})

	// Excluded user with title-only attachment field change under MessageAttachmentOmitFieldTitles = true:
	// skipped as unchanged AND produces no debug log output.
	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{Channel: testSlackChannelID, SubType: subTypeMessageChanged, Timestamp: "1700000010.000100"},
		SubMessage: &slack.Msg{
			User:        "U_BOT",
			Timestamp:   "1700000010.000050",
			Attachments: []slack.Attachment{{Fields: []slack.AttachmentField{{Title: "Phase 2", Value: "ok"}}}},
		},
		PreviousMessage: &slack.Msg{
			User:        "U_BOT",
			Timestamp:   "1700000010.000050",
			Attachments: []slack.Attachment{{Fields: []slack.AttachmentField{{Title: "Phase 1", Value: "ok"}}}},
		},
	})
	assert.Empty(t, evCh)
	assert.Empty(t, logBuf.String())

	// Non-default MessageAttachmentShortFieldMaxLineLength = 25 wraps both short and non-short
	// fields onto separate lines, so toggling Short without changing visible output is skipped.
	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{Channel: testSlackChannelID, SubType: subTypeMessageChanged, Timestamp: "1700000010.000200"},
		SubMessage: &slack.Msg{
			User:      "U_ALICE",
			Timestamp: "1700000010.000150",
			Attachments: []slack.Attachment{{Fields: []slack.AttachmentField{
				{Value: "12345678901234", Short: false},
				{Value: "12345678901234", Short: false},
			}}},
		},
		PreviousMessage: &slack.Msg{
			User:      "U_ALICE",
			Timestamp: "1700000010.000150",
			Attachments: []slack.Attachment{{Fields: []slack.AttachmentField{
				{Value: "12345678901234", Short: true},
				{Value: "12345678901234", Short: true},
			}}},
		},
	})
	assert.Empty(t, evCh)
	assert.Contains(t, logBuf.String(), "ignoring update without changes")

	logBuf.Reset()

	// Excluded channel with unchanged update produces no debug log output.
	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg:             slack.Msg{Channel: "C_NOISY", SubType: subTypeMessageChanged, Timestamp: "1700000011.000100"},
		SubMessage:      &slack.Msg{User: "U_ALICE", Timestamp: "1700000011.000050", Text: "hello"},
		PreviousMessage: &slack.Msg{User: "U_ALICE", Timestamp: "1700000011.000050", Text: "hello"},
	})
	assert.Empty(t, evCh)
	assert.Empty(t, logBuf.String())

	// Non-excluded user/channel logs the skip at debug level and suppresses the event.
	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg:             slack.Msg{Channel: testSlackChannelID, SubType: subTypeMessageChanged, Timestamp: "1700000012.000100"},
		SubMessage:      &slack.Msg{User: "U_ALICE", Timestamp: "1700000012.000050", Text: "hello"},
		PreviousMessage: &slack.Msg{User: "U_ALICE", Timestamp: "1700000012.000050", Text: "hello"},
	})
	assert.Empty(t, evCh)
	assert.Contains(t, logBuf.String(), "ignoring update without changes")
}

func TestSlackMessageChangedUnfurlAndAttachmentEdit(t *testing.T) {
	const (
		urlTS = "1700000020.000100"
		botTS = "1700000021.000100"
	)

	sc := slackclient.New(slackclient.Credentials{})
	sc.UpdateUser(slack.User{ID: "U_ALICE", Name: "alice"})
	sc.UpdateChannel(testSlackChannelID, "general")
	sc.SetChannelJoined(testSlackChannelID, true)

	evCh := make(chan *bridge.Event, 4)

	s, err := newTestSlackBridge(loadTestSlackConfig(t, "[slack]\n"), sc, evCh)
	if err != nil {
		t.Fatalf("newTestSlackBridge: %v", err)
	}

	urlText := "<https://example.com|https://example.com>"
	orig := slack.Msg{Channel: testSlackChannelID, User: "U_ALICE", Timestamp: urlTS, Text: urlText}

	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{Msg: orig})

	if assert.Len(t, evCh, 1) {
		ev, ok := (<-evCh).Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Equal(t, "https://example.com", ev.Text)
	}

	// An unfurl carrying only unrendered metadata is suppressed.
	unrendered := orig
	unrendered.Attachments = []slack.Attachment{{Color: "#36a64f", Footer: "meta"}}

	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg:             slack.Msg{Channel: testSlackChannelID, SubType: subTypeMessageChanged, Timestamp: "1700000020.000200"},
		SubMessage:      &unrendered,
		PreviousMessage: &orig,
	})
	assert.Empty(t, evCh)

	// A renderable link unfurl passes through as post_unfurl with only the new preview.
	unfurled := orig
	unfurled.Attachments = []slack.Attachment{{Title: "Example", Text: "Preview body"}}

	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg:             slack.Msg{Channel: testSlackChannelID, SubType: subTypeMessageChanged, Timestamp: "1700000020.000300"},
		SubMessage:      &unfurled,
		PreviousMessage: &orig,
	})

	if assert.Len(t, evCh, 1) {
		ev, ok := (<-evCh).Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Equal(t, "post_unfurl", ev.Event)
		assert.Equal(t, "> Example\n> Preview body", ev.Text)
	}

	// A bot attachment update without Edited passes through as post_edited using preformatted text.
	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{Channel: testSlackChannelID, SubType: subTypeMessageChanged, Timestamp: "1700000021.000200"},
		SubMessage: &slack.Msg{
			SubType:     subTypeBotMessage,
			BotID:       "B_CI",
			Username:    "ci-bot",
			Timestamp:   botTS,
			Attachments: []slack.Attachment{{Text: "done"}},
		},
		PreviousMessage: &slack.Msg{
			SubType:     subTypeBotMessage,
			BotID:       "B_CI",
			Username:    "ci-bot",
			Timestamp:   botTS,
			Attachments: []slack.Attachment{{Text: "running"}},
		},
	})

	if assert.Len(t, evCh, 1) {
		ev, ok := (<-evCh).Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Equal(t, "post_edited", ev.Event)
		assert.Contains(t, ev.Text, "> done \x1d(")
	}
}

func TestFormatSlackArchiveToken(t *testing.T) {
	s := &Slack{}
	url := "https://haw-testing.slack.com/archives/C0BQRTTFYAK/p1794641989780999"
	wantID := encodeSlackID("C0BQRTTFYAK", "1794641989.780999")

	assert.Equal(
		t,
		url+" ("+wantID+")",
		s.cleanupMessage(t.Context(), "<"+url+"|"+url+">"),
	)
	assert.Equal(
		t,
		"https://example.com/foo",
		s.cleanupMessage(t.Context(), "<https://example.com/foo|https://example.com/foo>"),
	)
}

func TestDecodeSlackIDLegacyPrefixFallback(t *testing.T) {
	const (
		channelID = "C0BQRTTFYAK"
		ts        = "1794641989.780999"
	)

	canonical := encodeSlackID(channelID, ts)
	legacy := "sl" + canonical

	gotCh, gotTS, ok := decodeSlackID(legacy)
	assert.True(t, ok)
	assert.Equal(t, channelID, gotCh)
	assert.Equal(t, ts, gotTS)

	s := &Slack{}
	assert.Equal(t, canonical, s.NormalizePostID(legacy))
	assert.Equal(t, canonical, s.NormalizePostID("SL"+strings.ToUpper(canonical)))
}

func TestSlackPinnedItemSubtypesIgnored(t *testing.T) {
	sc := slackclient.New(slackclient.Credentials{})
	sc.UpdateUser(slack.User{ID: "U_ALICE", Name: "alice"})
	sc.SetChannelJoined(testSlackChannelID, true)

	evCh := make(chan *bridge.Event, 8)

	s, err := newTestSlackBridge(loadTestSlackConfig(t, "[slack]\n"), sc, evCh)
	if err != nil {
		t.Fatalf("newTestSlackBridge: %v", err)
	}

	pinnedTS := "1700000030.000100"
	unpinnedTS := "1700000030.000200"

	pinnedEv := &slack.MessageEvent{
		Msg: slack.Msg{
			Channel:   testSlackChannelID,
			User:      "U_ALICE",
			SubType:   slack.MsgSubTypePinnedItem,
			ItemType:  "C",
			Text:      "<@U_ALICE> pinned a message to this channel.",
			Timestamp: pinnedTS,
		},
	}
	unpinnedEv := &slack.MessageEvent{
		Msg: slack.Msg{
			Channel:   testSlackChannelID,
			User:      "U_ALICE",
			SubType:   slack.MsgSubTypeUnpinnedItem,
			Hidden:    true,
			ItemType:  "C",
			Text:      "<@U_ALICE> unpinned a message from this channel.",
			Timestamp: unpinnedTS,
		},
	}

	// Live RTM dispatch via handleSlackEvent and direct handleSlackActionPost ignore both subtypes
	// (including delete/change wrappers) without emitting raw system text or caching them.
	s.handleSlackEvent(t.Context(), slack.RTMEvent{Type: "message", Data: pinnedEv})
	s.handleSlackEvent(t.Context(), slack.RTMEvent{Type: "message", Data: unpinnedEv})
	s.handleSlackActionPost(t.Context(), pinnedEv)
	s.handleSlackActionPost(t.Context(), unpinnedEv)
	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{
			Channel:          testSlackChannelID,
			SubType:          subTypeMessageDeleted,
			DeletedTimestamp: pinnedTS,
		},
		PreviousMessage: &pinnedEv.Msg,
	})
	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{
			Channel:   testSlackChannelID,
			SubType:   subTypeMessageChanged,
			Timestamp: "1700000030.000250",
		},
		SubMessage: &pinnedEv.Msg,
	})
	assert.Empty(t, evCh)
	assert.False(t, s.msgParentCache.Contains(encodeSlackID(testSlackChannelID, pinnedTS)))
	assert.False(t, s.msgParentCache.Contains(encodeSlackID(testSlackChannelID, unpinnedTS)))

	// Companion PinAddedEvent / PinRemovedEvent still emit formatted pin/unpin messages.
	s.handleSlackEvent(t.Context(), slack.RTMEvent{
		Type: "pin_added",
		Data: &slack.PinAddedEvent{
			User:    "U_ALICE",
			Channel: testSlackChannelID,
			Item: slack.Item{
				Message: &slack.Message{
					Msg: slack.Msg{Text: "important note", Timestamp: "1700000030.000050"},
				},
			},
		},
	})

	if assert.Len(t, evCh, 1) {
		ev, ok := (<-evCh).Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Equal(t, "post_edited", ev.Event)
		assert.Equal(t, "important note \x1d(pinned)\x1d", ev.Text)
	}

	s.handleSlackEvent(t.Context(), slack.RTMEvent{
		Type: "pin_removed",
		Data: &slack.PinRemovedEvent{
			User:    "U_ALICE",
			Channel: testSlackChannelID,
			Item: slack.Item{
				Message: &slack.Message{
					Msg: slack.Msg{Text: "important note", Timestamp: "1700000030.000050"},
				},
			},
		},
	})

	if assert.Len(t, evCh, 1) {
		ev, ok := (<-evCh).Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Equal(t, "post_edited", ev.Event)
		assert.Equal(t, "important note \x1d(unpinned)\x1d", ev.Text)
	}

	// History / replay (msgsToEvents -> slackMsgToEvent) also filters pinned_item / unpinned_item
	// while keeping regular messages intact.
	hist := s.msgsToEvents(t.Context(), testSlackChannelID, []slack.Message{
		{Msg: slack.Msg{User: "U_ALICE", Text: "before", Timestamp: "1700000030.000010"}},
		{Msg: pinnedEv.Msg},
		{Msg: unpinnedEv.Msg},
		{Msg: slack.Msg{User: "U_ALICE", Text: "after", Timestamp: "1700000030.000300"}},
	})
	assertSlackChanMsgContains(t, hist, "before", "after")
	assert.False(t, s.msgParentCache.Contains(encodeSlackID(testSlackChannelID, pinnedTS)))
	assert.False(t, s.msgParentCache.Contains(encodeSlackID(testSlackChannelID, unpinnedTS)))

	// Channel log exclusion still applies to pinned_item / unpinned_item (not exempted as lifecycle events).
	assert.False(t, isSlackSystemMessageSubtype(slack.MsgSubTypePinnedItem))
	assert.False(t, isSlackSystemMessageSubtype(slack.MsgSubTypeUnpinnedItem))
}
