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
