package utils

import (
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestEmojiPipelineProtectionAndBoundaryChecks(t *testing.T) {
	t.Parallel()

	opts := ProcessMessageOpts{InlineCodeChar: "`"}

	// Inline code spans and backslash-escaped colons must not expand emojis.
	assert.Equal(t, "run `:smile:\x11\x0f` now", FormatMarkdownAndEmojiWithOpts("run `:smile:` now", opts))
	assert.Equal(t, "literal :smile: here", FormatMarkdownAndEmojiWithOpts(`literal \:smile: here`, opts))

	// Link URLs containing :code: must remain intact while link labels still expand emojis.
	wiki := FormatMarkdownAndEmojiWithOpts("[wiki :smile:](https://en.wikipedia.org/wiki/Category:it:Test)", opts)
	assert.Contains(t, wiki, "😄")
	assert.Contains(t, wiki, "https://en.wikipedia.org/wiki/Category:it:Test")

	// Table cells protect inline code and URLs while expanding cell text emojis.
	var tableLines []string

	ProcessMessageText("| Code | Emoji |\n| - | - |\n| `:smile:` | :smile: |", ProcessMessageOpts{
		InlineCodeChar: "`",
		Unicode:        true,
	}, func(line string) {
		tableLines = append(tableLines, line)
	})

	joinedTable := strings.Join(tableLines, "\n")
	assert.Contains(t, joinedTable, ":smile:")
	assert.Contains(t, joinedTable, "😄")

	// Fenced code blocks in summaries must not expand emojis.
	summary := FormatAndShortenSummary("```\n:smile:\n```\nhello :smile:", SummaryOpts{
		InlineCodeChar: "`",
	})
	assert.Contains(t, summary, ":smile:")
	assert.Contains(t, summary, "hello 😄")

	// MAC addresses, IPv6 addresses, URNs, and bare URLs must not expand into flags/emojis.
	for _, untouched := range []string{
		"aa:bb:cc:dd:ee:ff",
		"2001:db8:de:ad:be:ef::1",
		"2001:db8::de:ad",
		"urn:is:123",
		"user:id: 42",
		"https://example.com/a:id:b",
		"https://example.com/:id:/test",
		"https://en.wikipedia.org/wiki/Foo_(bar)/:id:/baz",
		"mailto:user:id:foo@example.com",
	} {
		assert.Equal(t, untouched, EmojiReplaceAliases(untouched, nil), "must not corrupt %q", untouched)
	}

	// Adjacent emojis and punctuation-bounded emojis continue to expand.
	assert.Equal(t, "😄👋", EmojiReplaceAliases(":smile::wave:", nil))
	assert.Equal(t, "(😄)!", EmojiReplaceAliases("(:smile:)!", nil))
	assert.Equal(t, "https://example.com/:id:/test 😄", EmojiReplaceAliases("https://example.com/:id:/test :smile:", nil))
	assert.Equal(t, "(https://example.com/:id:) 😄", EmojiReplaceAliases("(https://example.com/:id:) :smile:", nil))
}

func TestEmojiCustomUnicodeSkinTonesAndVariants(t *testing.T) {
	t.Parallel()

	// CustomEmoji supports both shortcode aliases and literal Unicode characters.
	custom := map[string]string{
		"customparty": "🥳",
		"ship":        ":rocket:",
		"bad_ascii":   "not_an_emoji_key",
	}
	assert.Equal(t, "🥳 🚀 :bad_ascii:", EmojiReplaceAliases(":customparty: :ship: :bad_ascii:", custom))

	// Default non-skin-tone aliases must not pollute aliasMap with bogus skin-tone variants.
	_, hasBogusTone := EmojiFromAlias("alert_light", nil)
	assert.False(t, hasBogusTone, "non-skin-tone defaultAlias 'alert' must not have skin-tone variants")

	// EmojiMart hyphen variants for man_* / woman_* gemoji aliases.
	for _, pair := range [][2]string{
		{"man-shrugging", "man_shrugging"},
		{"woman-facepalming", "woman_facepalming"},
		{"man-health-worker", "man_health_worker"},
		{"woman-technologist", "woman_technologist"},
	} {
		got, ok := EmojiFromAlias(pair[0], nil)
		want, wantOK := EmojiFromAlias(pair[1], nil)
		assert.True(t, wantOK)
		assert.True(t, ok, "expected %q variant to resolve", pair[0])
		assert.Equal(t, want, got)
	}

	// Multi-person ZWJ sequences tone both person codepoints per UTS #51.
	gotCouple, ok := EmojiFromAlias("people_holding_hands_medium", nil)
	assert.True(t, ok)
	assert.Equal(t, "\U0001f9d1\U0001f3fd\u200d\U0001f91d\u200d\U0001f9d1\U0001f3fd", gotCouple)

	gotKiss, ok := EmojiFromAlias("couplekiss_man_woman_light", nil)
	assert.True(t, ok)
	assert.Equal(t, "\U0001f469\U0001f3fb\u200d\u2764\ufe0f\u200d\U0001f48b\u200d\U0001f468\U0001f3fb", gotKiss)

	// Already-toned emoji is idempotent.
	assert.Equal(t, gotCouple, applySkinTone(gotCouple, SkinToneDark))
}

func TestTopicMergeStage1bDPBoundaryAndAlignment(t *testing.T) {
	t.Parallel()

	// #12: DP must not match \x0310 against prefix of \x0310,04 and inject stray backtick.
	codeOpts := ProcessMessageOpts{InlineCodeChar: "\x0310"}
	assert.Equal(t, "New banner", MergeTopicEdit("Use `foo`", "New \x0310,04banner\x03", codeOpts))

	// #13a: Backslashes inside inline code spans are preserved verbatim (not unescaped by Rule 2).
	opts := ProcessMessageOpts{LinkText: testLinkColor}
	rawBS := "Path `\\\\foo` here"
	ircBS := FormatTopic(rawBS, opts)
	assert.Equal(t, "Path `\\\\bar` here", MergeTopicEdit(rawBS, strings.Replace(ircBS, "foo", "bar", 1), opts))

	// #13b: Link labels starting with block prefixes (# , - , > ) align cleanly.
	rawBlockLbl := "See [# **v2**](https://example.com) now"
	ircBlockLbl := FormatTopic(rawBlockLbl, opts)
	assert.Equal(t, "See [# **v2**](https://example.com) later", MergeTopicEdit(rawBlockLbl, strings.Replace(ircBlockLbl, "now", "later", 1), opts))

	// #13c: Links ending with inline code (where restoreTokens consumes lf.textClose) align cleanly.
	rawCodeLink := "Check [`repo`](https://example.com/v1) docs"
	ircCodeLink := FormatTopic(rawCodeLink, opts)
	assert.Equal(t, "Check [`repo`](https://example.com/v2) docs", MergeTopicEdit(rawCodeLink, strings.Replace(ircCodeLink, "/v1", "/v2", 1), opts))

	// #21 + #13: Colored link containing mid-label inline code re-opens outer color and merges edits cleanly.
	rawMidCode := "Read [see `foo` docs](https://example.com) today"
	ircMidCode := FormatTopic(rawMidCode, opts)
	assert.Contains(t, ircMidCode, "\x0310 docs\x03", "outer link color must re-open after inline code \\x0f reset")
	assert.Equal(t, "Read [see `foo` guide](https://example.com) today", MergeTopicEdit(rawMidCode, strings.Replace(ircMidCode, "docs", "guide", 1), opts))

	// #14 + topic_merge: Single-digit color guard round-trips cleanly.
	singleDigitOpts := ProcessMessageOpts{LinkText: "\x034"}
	rawNum := "Release [2026 notes](https://example.com/v1)"
	ircNum := FormatTopic(rawNum, singleDigitOpts)
	assert.Contains(t, ircNum, "\x034\x02\x022026 notes")
	assert.Equal(t, "Release [2026 notes](https://example.com/v2)", MergeTopicEdit(rawNum, strings.Replace(ircNum, "/v1", "/v2", 1), singleDigitOpts))

	// Review fixes: keycap emoji guards, guarded re-open after inline code, and outer toggle re-open.
	rawKeycapLbl := "Step [:one:](https://example.com/v1)"
	ircKeycapLbl := FormatTopic(rawKeycapLbl, singleDigitOpts)
	assert.Contains(t, ircKeycapLbl, "\x034\x02\x021\ufe0f\u20e3\x03")
	assert.Equal(t, "Step [:one:](https://example.com/v2)", MergeTopicEdit(rawKeycapLbl, strings.Replace(ircKeycapLbl, "/v1", "/v2", 1), singleDigitOpts))

	rawKeycapAfter := "[foo](https://example.com/v1):one:"
	ircKeycapAfter := FormatTopic(rawKeycapAfter, singleDigitOpts)
	assert.Contains(t, ircKeycapAfter, "\x03\x02\x021\ufe0f\u20e3")
	assert.Equal(t, "[foo](https://example.com/v2):one:", MergeTopicEdit(rawKeycapAfter, strings.Replace(ircKeycapAfter, "/v1", "/v2", 1), singleDigitOpts))

	rawCommaAfterCode := "Read [see `foo`,5](https://example.com)"
	ircCommaAfterCode := FormatTopic(rawCommaAfterCode, opts)
	assert.Contains(t, ircCommaAfterCode, "\x0310\x02\x02,5\x03")
	assert.Equal(t, "Read [see `foo`,6](https://example.com)", MergeTopicEdit(rawCommaAfterCode, strings.Replace(ircCommaAfterCode, ",5", ",6", 1), opts))

	for _, linkStyle := range []string{"\x1f", "\x1f\x0310"} {
		styleOpts := ProcessMessageOpts{LinkText: linkStyle}
		rawToggleCode := "Read [see `foo`:smile:](https://example.com)"
		ircToggleCode := FormatTopic(rawToggleCode, styleOpts)
		assert.Equal(t, "Read [see `bar`:smile:](https://example.com)", MergeTopicEdit(rawToggleCode, strings.Replace(ircToggleCode, "foo", "bar", 1), styleOpts))
	}

	rawBoldCodeEmoji := "**see `foo`:smile:**"
	ircBoldCodeEmoji := FormatTopic(rawBoldCodeEmoji, ProcessMessageOpts{})
	assert.Equal(t, "**see `bar`:smile:**", MergeTopicEdit(rawBoldCodeEmoji, strings.Replace(ircBoldCodeEmoji, "foo", "bar", 1), ProcessMessageOpts{}))
}

func TestOpeningColorGuardsAndIrc2MarkdownPolish(t *testing.T) {
	t.Parallel()

	// #14: Opening color guards prevent digits and ,BG sequences from being swallowed.
	assert.Equal(t, "\x034\x02\x022026\x03", wrapIRCFormat("\x034", "2026", "\x03"))
	assert.Equal(t, "\x0310\x02\x02,5%\x03", wrapIRCFormat("\x0310", ",5%", "\x03"))
	assert.Equal(t, "\x04112233\x02\x02,abcdef\x04", wrapIRCFormat("\x04112233", ",abcdef", "\x04"))
	assert.Equal(t, "\x0310,4\x02\x029 items\x03", wrapIRCFormat("\x0310,4", "9 items", "\x03"))
	// Non-ambiguous sequences remain unguarded.
	assert.Equal(t, "\x03102026\x03", wrapIRCFormat("\x0310", "2026", "\x03"))
	assert.Equal(t, "\x034hello\x03", wrapIRCFormat("\x034", "hello", "\x03"))

	// FormatLink guards both label and URL openings.
	fl := FormatLink("2026", "192.168.1.1", "\x034", "\x034")
	assert.Contains(t, fl, "\x034\x02\x022026\x03")
	assert.Contains(t, fl, "\x034\x02\x02192.168.1.1\x03")

	// Colored link labels still expand emojis/underscores and guard post-emphasis/post-emoji/post-token sequences.
	assert.Contains(t, FormatMarkdownAndEmojiWithOpts("[:smile:](https://example.com)", ProcessMessageOpts{LinkText: "\x0310"}), "\x0310😄\x03")
	assert.Contains(t, FormatMarkdownAndEmojiWithOpts("[:smile:](https://example.com)", ProcessMessageOpts{LinkText: "\x0310,14"}), "\x0310,14😄\x03")
	assert.Contains(t, FormatMarkdownAndEmojiWithOpts("[_italic_](https://example.com)", ProcessMessageOpts{LinkText: "\x0310"}), "\x0310\x1ditalic\x1d\x03")
	assert.Contains(t, FormatMarkdownAndEmojiWithOpts("[:one:](https://example.com)", ProcessMessageOpts{LinkText: "\x034"}), "\x034\x02\x021\ufe0f\u20e3\x03")
	assert.Contains(t, FormatMarkdownAndEmojiWithOpts("[foo](https://example.com):one:", ProcessMessageOpts{LinkText: "\x034"}), "\x03\x02\x021\ufe0f\u20e3")
	assert.Contains(t, FormatMarkdownAndEmojiWithOpts("# [**2026**](https://example.com)", ProcessMessageOpts{LinkText: "\x034"}), "\x034\x02\x022026\x03")
	assert.Contains(t, FormatMarkdownAndEmojiWithOpts("# [foo](https://example.com)**2026**", ProcessMessageOpts{LinkText: "\x034"}), "\x03\x02\x022026")
	assert.Contains(t, FormatMarkdownAndEmojiWithOpts(`[see `+"`foo`"+`\,5](https://example.com)`, ProcessMessageOpts{LinkText: "\x0310", InlineCodeChar: "`"}), "\x0310\x02\x02,5\x03")

	// #22: Irc2Markdown / reverseLinks avoids false positives and handles balanced-paren URLs and \x02\x02 guards.
	assert.Equal(t, "Please see NOTE (important)", Irc2Markdown("Please see \x1fNOTE\x1f (important)"))
	assert.Equal(t, " (https://example.com)", Irc2Markdown("\x1f\x1f (https://example.com)"))
	assert.Equal(t, "[A](https://a.com/x(1)y)", Irc2Markdown("\x1fA\x1f (\x1dhttps://a.com/x(1)y\x1d)"))
	assert.Equal(t, "2026", Irc2Markdown("\x034\x02\x022026\x03"))
	assert.Equal(t, "**hello 2026 world**", Irc2Markdown("\x02hello \x034\x02\x022026\x03 world\x02"))
	assert.Equal(t, "**2026** [docs](https://example.com)", Irc2Markdown("\x02\x034\x02\x022026\x03\x02 \x1fdocs\x1f (https://example.com)"))

	boldLink := FormatMarkdownAndEmojiWithOpts("**[2026](https://example.com)**", ProcessMessageOpts{LinkText: "\x1f\x034"})
	assert.Equal(t, "**[2026](https://example.com)**", Irc2Markdown(boldLink))
}

func TestTimezoneInvalidCacheCapAndCrossDayLocalTime(t *testing.T) {
	tzCacheMu.Lock()

	savedInvalid := maps.Clone(invalidTZCache)

	tzCacheMu.Unlock()
	t.Cleanup(func() {
		tzCacheMu.Lock()

		invalidTZCache = savedInvalid

		tzCacheMu.Unlock()
	})

	// Oversized timezone strings are rejected without entering invalidTZCache.
	oversized := strings.Repeat("A", maxTimezoneNameLen+10)
	loc, ok := LoadLocation(oversized)
	assert.False(t, ok)
	assert.Nil(t, loc)

	tzCacheMu.RLock()

	_, storedOversized := invalidTZCache[oversized]

	tzCacheMu.RUnlock()
	assert.False(t, storedOversized)

	// Negative cache clears on saturation instead of permanently rejecting future entries.
	for i := range maxInvalidTimezones + 10 {
		bad := "Invalid/Stage1b_" + string(rune('A'+i%26)) + "_" + string(rune('0'+(i/26)%10)) + string(rune('0'+i%10))
		_, _ = LoadLocation(bad)
	}

	tzCacheMu.RLock()

	invLen := len(invalidTZCache)

	tzCacheMu.RUnlock()
	assert.LessOrEqual(t, invLen, maxInvalidTimezones)

	// Cross-day local time includes date to remove ambiguity (e.g. 24h offset Pacific/Pago_Pago vs Pacific/Auckland).
	auckland, ok := LoadLocation("Pacific/Auckland")
	assert.True(t, ok)

	pago, ok := LoadLocation("Pacific/Pago_Pago")
	assert.True(t, ok)

	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	exp := time.Date(2026, 12, 18, 4, 0, 0, 0, time.UTC) // 17:00 Dec 18 NZDT (+13), 17:00 Dec 17 SST (-11)
	got := FormatCustomStatusWithLocations("OOO", exp, auckland, pago, now)
	assert.Equal(t, "OOO (Until Today at 17:00, local time: Thu, 17 Dec 17:00)", got)
}
