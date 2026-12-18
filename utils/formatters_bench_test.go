package utils

import (
	"testing"
)

func BenchmarkProcessMessageTextPlain(b *testing.B) {
	opts := ProcessMessageOpts{
		BlockquoteChar: "> ",
		LinkText:       testLinkColor,
		Unicode:        true,
	}
	msg := "Hey everyone, just checking in on the release status for today."

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		ProcessMessageText(msg, opts, func(_ string) {})
	}
}

func BenchmarkProcessMessageTextMarkdown(b *testing.B) {
	opts := ProcessMessageOpts{
		BlockquoteChar: "> ",
		LinkText:       testLinkColor,
		Unicode:        true,
	}
	msg := "Check **PR #1194** in [matterircd](https://github.com/42wim/matterircd) with `go test ./...` and ~~old~~ *new* notes :tada:"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		ProcessMessageText(msg, opts, func(_ string) {})
	}
}

func BenchmarkProcessMessageTextMultiline(b *testing.B) {
	opts := ProcessMessageOpts{
		BlockquoteChar: "> ",
		LinkText:       testLinkColor,
		Unicode:        true,
	}
	msg := "> Quoted **context** with [link](https://example.com)\n" +
		"- First item with `inline code`\n" +
		"- Second item with *italic* and :smile:\n" +
		"Regular closing line without formatting."

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		ProcessMessageText(msg, opts, func(_ string) {})
	}
}

func BenchmarkFormatMarkdownAndEmojiWithOpts(b *testing.B) {
	opts := ProcessMessageOpts{
		BlockquoteChar: "> ",
		LinkText:       testLinkColor,
		Unicode:        true,
	}
	msg := "Latest version: [v0.35.0](https://github.com/42wim/matterircd/releases/tag/v0.35.0) 🮇 ~~[Old](https://example.com)~~ :rocket:"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = FormatMarkdownAndEmojiWithOpts(msg, opts)
	}
}

func BenchmarkIrc2MarkdownPlain(b *testing.B) {
	msg := "Hey everyone, looks good to merge once CI is green."

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = Irc2Markdown(msg)
	}
}

func BenchmarkIrc2MarkdownFormatted(b *testing.B) {
	msg := "Check \x02bold\x02, \x1ditalic\x1d, \x1estrike\x1e, \x11code\x11, \x0310colored\x03, and \x1flink\x1f (https://example.com)\x0f"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = Irc2Markdown(msg)
	}
}

func BenchmarkWrapMessage(b *testing.B) {
	msg := "This is a fairly long incoming chat message that exceeds the standard IRC line length budget so WrapMessage has to split it cleanly on word boundaries across multiple IRC lines without breaking words in the middle."

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = WrapMessage(msg, 80)
	}
}

func BenchmarkFormatFullCodeBlockMirc100(b *testing.B) {
	opts := ProcessMessageOpts{
		CodeBlockPrefix:    "| ",
		SyntaxHighlighting: "mirc100:monokai",
		Unicode:            true,
	}
	code := "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfor i := range 10 {\n\t\tfmt.Printf(\"item %d\\n\", i)\n\t}\n}\n"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		FormatFullCodeBlock(code, "go", "", opts, func(_ string) {})
	}
}

func BenchmarkFormatFullCodeBlockTerminal256(b *testing.B) {
	opts := ProcessMessageOpts{
		CodeBlockPrefix:    "| ",
		SyntaxHighlighting: "terminal256:pygments",
		Unicode:            true,
	}
	code := "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfor i := range 10 {\n\t\tfmt.Printf(\"item %d\\n\", i)\n\t}\n}\n"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		FormatFullCodeBlock(code, "go", "", opts, func(_ string) {})
	}
}

func BenchmarkFormatFullCodeBlockUnknownLexer(b *testing.B) {
	opts := ProcessMessageOpts{
		CodeBlockPrefix:    "| ",
		SyntaxHighlighting: "mirc100:monokai",
		Unicode:            true,
	}
	code := "2026-12-18 18:00:00 INFO worker started\n2026-12-18 18:00:01 INFO ready\n"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		FormatFullCodeBlock(code, "unknownlogtag", "", opts, func(_ string) {})
	}
}

func BenchmarkEmojiReplaceAliasesURLAndTimestamp(b *testing.B) {
	msg := "Check https://github.com/42wim/matterircd/pull/1267 at 12:30:00 — status: ok"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = EmojiReplaceAliases(msg, nil)
	}
}

func BenchmarkProcessMessageTextTable(b *testing.B) {
	opts := ProcessMessageOpts{
		BlockquoteChar: "> ",
		LinkText:       testLinkColor,
		Unicode:        true,
	}
	msg := "| Service | Status | Latency |\n| --- | :---: | ---: |\n| api | **ok** | 12ms |\n| worker | `busy` | 45ms |\n| db | ok | 3ms |"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		ProcessMessageText(msg, opts, func(_ string) {})
	}
}

func BenchmarkStringWidthASCII(b *testing.B) {
	s := "Regular ASCII table cell value with 48 chars!"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = StringWidth(s)
	}
}

func BenchmarkSanitizeDefaultMentionsPlain(b *testing.B) {
	s := "Hey alice, can you review PR #1267 when you have a moment?"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = SanitizeDefaultMentions(s, true)
	}
}

func BenchmarkFormatAndShortenSummaryLong(b *testing.B) {
	opts := SummaryOpts{
		MaxLength:      50,
		BlockquoteChar: "> ",
		LinkText:       testLinkColor,
		Unicode:        true,
	}
	msg := "First summary line with **bold** and :tada:\n" +
		"Second line with [link](https://example.com) and `code`\n" +
		"Third line with *italic* and more text\n" +
		"Fourth line with ~~strike~~ and :rocket:\n" +
		"Fifth line with **bold** and more content\n" +
		"Sixth line with `more code` and :smile:\n" +
		"Seventh line with [another](https://example.org) link\n" +
		"Eighth line with trailing text that will never appear in summary"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = FormatAndShortenSummary(msg, opts)
	}
}
