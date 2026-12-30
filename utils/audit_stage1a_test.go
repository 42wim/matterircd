package utils

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/alecthomas/chroma/v2"
	"github.com/stretchr/testify/assert"
)

type panicTestLexer struct{}

func (panicTestLexer) Config() *chroma.Config {
	return &chroma.Config{Name: "panictest"}
}

func (panicTestLexer) Tokenise(*chroma.TokeniseOptions, string) (chroma.Iterator, error) {
	panic("simulated chroma lexer panic")
}

func (panicTestLexer) SetRegistry(*chroma.LexerRegistry) chroma.Lexer { return panicTestLexer{} }
func (panicTestLexer) SetAnalyser(func(string) float32) chroma.Lexer  { return panicTestLexer{} }
func (panicTestLexer) AnalyseText(string) float32                     { return 0 }

func TestHighlightAndEmitCodeBlockSizeCapAndPanicRecovery(t *testing.T) {
	// Huge code blocks bypass Chroma tokenization and emit plain lines.
	hugeCode := strings.Repeat("fmt.Println(123)\n", (maxHighlightBytes/17)+20)

	var lines []string

	start := time.Now()

	FormatFullCodeBlock(hugeCode, "go", "> ", ProcessMessageOpts{
		SyntaxHighlighting: "mirc100:monokai",
	}, func(line string) {
		lines = append(lines, line)
	})

	elapsed := time.Since(start)

	assert.Less(t, elapsed, time.Second)
	assert.Greater(t, len(lines), 100)
	// First line is the lexer label; subsequent lines must be plain (no mIRC color codes).
	assert.Equal(t, "> fmt.Println(123)", lines[1])

	// Panics inside Chroma Tokenise/Format are recovered and fall back to plain lines.
	var buf bytes.Buffer

	err := highlightChromaIntoBuffer(&buf, "hello", panicTestLexer{}, "mirc100", "monokai")
	if err == nil {
		t.Fatal("expected error from recovered chroma panic")
	}

	assert.Contains(t, err.Error(), "chroma panic")

	var recoveredLines []string

	highlightAndEmitCodeBlock("line1\nline2", panicTestLexer{}, true, "| ", ProcessMessageOpts{
		SyntaxHighlighting: "mirc100:monokai",
	}, func(line string) {
		recoveredLines = append(recoveredLines, line)
	})
	assert.Equal(t, []string{"| line1", "| line2"}, recoveredLines)
}

func TestProcessMessageTextUnclosedCodeBlockBeforeAttachment(t *testing.T) {
	input := "```go\nfmt.Println(\"hi\")\n" + AttachmentMarkerStart + "\nAttachment line\n" + AttachmentMarkerEnd + "\nAfter text"

	var lines []string

	ProcessMessageText(input, ProcessMessageOpts{
		DisableEmoji:    true,
		CodeBlockPrefix: "| ",
	}, func(line string) {
		lines = append(lines, line)
	})

	assert.Equal(t, []string{
		"| \x16go\x16",
		"| fmt.Println(\"hi\")",
		"Attachment line",
		"After text",
	}, lines)
}

func TestBlockquotePipeTablesEmptyFirstCellAndQuoted(t *testing.T) {
	opts := ProcessMessageOpts{DisableEmoji: true, BlockquoteChar: "|"}

	// Unquoted table with empty first cell in header.
	var emptyHdr []string

	ProcessMessageText("| | Col1 | Col2 |\n| --- | --- | --- |\n| R1 | a | b |", opts, func(line string) {
		emptyHdr = append(emptyHdr, line)
	})
	assert.Equal(t, []string{
		"+----+------+------+",
		"|    | \x02Col1\x02 | \x02Col2\x02 |",
		"+----+------+------+",
		"| R1 | a    | b    |",
		"+----+------+------+",
	}, emptyHdr)

	// Unquoted table with empty first cell in body row.
	var emptyBody []string

	ProcessMessageText("| A | B |\n| - | - |\n|   | b |", opts, func(line string) {
		emptyBody = append(emptyBody, line)
	})
	assert.Equal(t, []string{
		"+---+---+",
		"| \x02A\x02 | \x02B\x02 |",
		"+---+---+",
		"|   | b |",
		"+---+---+",
	}, emptyBody)

	// Pre-replaced quoted table (mm-go-irckit replaces first '>' on line 1 with '|').
	var quoted []string

	ProcessMessageText("| | A | B |\n> | - | - |\n> | 1 | 2 |", opts, func(line string) {
		quoted = append(quoted, line)
	})
	assert.Equal(t, []string{
		"|+---+---+",
		"|| \x02A\x02 | \x02B\x02 |",
		"|+---+---+",
		"|| 1 | 2 |",
		"|+---+---+",
	}, quoted)

	// Nested pre-replaced quoted table ("| > | A | B |" followed by "> > | - | - |").
	var nestedQuoted []string

	ProcessMessageText("| > | A | B |\n> > | - | - |\n> > | 1 | 2 |", opts, func(line string) {
		nestedQuoted = append(nestedQuoted, line)
	})
	assert.Equal(t, []string{
		"||+---+---+",
		"||| \x02A\x02 | \x02B\x02 |",
		"||+---+---+",
		"||| 1 | 2 |",
		"||+---+---+",
	}, nestedQuoted)
}

func TestStripTableTrailingSuffixCombinedAndPipeless(t *testing.T) {
	// Combined reply + edited suffix should not add an extra column.
	var lines []string

	ProcessMessageText("| A | B |\n| - | - |\n| 1 | 2 | (re @alice: hi) \x1d(edited)\x1d", ProcessMessageOpts{
		DisableEmoji: true,
		Unicode:      true,
	}, func(line string) {
		lines = append(lines, line)
	})
	assert.Equal(t, []string{
		"┌───┬───┐",
		"│ \x02A\x02 │ \x02B\x02 │",
		"├───┼───┤",
		"│ 1 │ 2 │",
		"└───┴───┘",
		"(re @alice: hi) \x1d(edited)\x1d",
	}, lines)

	// Pipe-less row with literal "(re @alice: hi)" cell must not strip the cell as suffix.
	row, suffix := stripTableTrailingSuffix("1 | (re @alice: hi)")
	assert.Equal(t, "1 | (re @alice: hi)", row)
	assert.Empty(t, suffix)
}

func TestAppendMessageSuffixIndentationAndMultilineAction(t *testing.T) {
	assert.Equal(t, "  # comment \x1d(edited)\x1d", AppendMessageSuffix("  # comment", " \x1d(edited)\x1d"))
	assert.Equal(t, "    --- \x1d(edited)\x1d", AppendMessageSuffix("    ---", " \x1d(edited)\x1d"))
	assert.Equal(t, "\x01ACTION line1\nline2 \x1d(edited)\x1d\x01", AppendMessageSuffix("\x01ACTION line1\nline2\x01", " \x1d(edited)\x1d"))
	// Malformed embedded \x01 must not be treated as a single CTCP ACTION envelope.
	assert.Equal(t, "\x01ACTION a\x01b\x01 \x1d(edited)\x1d", AppendMessageSuffix("\x01ACTION a\x01b\x01", " \x1d(edited)\x1d"))
}

func TestWrapMessageCrossNewlinePrefixAndHardLineSplit(t *testing.T) {
	// Line 1 has unclosed '[' while line 2 has ']': line 1 must still wrap normally
	// and must not steal line 2's quote prefix.
	in := "[TODO: alpha beta gamma delta\n(see #123)] | second line"
	got := WrapMessage(in, 20)
	parts := strings.Split(got, "\n")

	if len(parts) < 3 {
		t.Fatalf("expected line 1 to wrap, got %q", got)
	}

	assert.LessOrEqual(t, len(parts[0]), 20)
	assert.False(t, strings.HasPrefix(parts[1], "| "), "line 1 wrap must not steal line 2 prefix")

	// Hard split on a single multi-byte rune wider than maxLen must not emit a trailing newline.
	assert.Equal(t, "😀", WrapMessage("😀", 3, true))

	// First hard-split chunk must not double-subtract len(linePrefix) and chop the prefix.
	wrappedQuote := WrapMessage("🮇 hello", 7, true)
	assert.Equal(t, "🮇 he\n🮇 ll\n🮇 o", wrappedQuote)

	assert.Equal(t, "🮇 😀", WrapMessage("🮇 😀", 6, true))
	assert.Equal(t, "🮇 😀\n🮇 😀", WrapMessage("🮇 😀😀", 6, true))
}

func TestFormatAndShortenSummaryColorResetAndCodeBlocks(t *testing.T) {
	// Single formatted word truncated mid-color must not split \x03NN,MM and must reset formatting before [...].
	got := FormatAndShortenSummary("`very_long_identifier_name`", SummaryOpts{
		MaxLength:      10,
		DisableEmoji:   true,
		InlineCodeChar: "",
	})
	assert.Contains(t, got, "\x0f[...]")
	assert.NotContains(t, got, "\x030[", "must not split \\x030,14 color sequence")

	// Multi-word bold span truncated on the final word must still emit \x0f before [...].
	multiWordBold := FormatAndShortenSummary("**hello superlongwordthatgetsclipped**", SummaryOpts{
		MaxLength:    15,
		DisableEmoji: true,
	})
	assert.Equal(t, "\x02hello superlongw\x0f[...]", multiWordBold)

	// Inline-closed code block in summary preserves content before closing fence and trailing text.
	inlineClosed := FormatAndShortenSummary("```\nfoo``` (edited)", SummaryOpts{
		DisableEmoji:   true,
		InlineCodeChar: "`",
	})
	assert.Contains(t, inlineClosed, "foo")
	assert.Contains(t, inlineClosed, "(edited)")

	// Huge fenced code block in summary honors earlyLimit quickly without buffering the entire block.
	hugeBlock := "```\n" + strings.Repeat("line of log output\n", 20_000) + "```"

	start := time.Now()
	summary := FormatAndShortenSummary(hugeBlock, SummaryOpts{
		MaxLength:    50,
		DisableEmoji: true,
	})
	elapsed := time.Since(start)

	assert.Less(t, elapsed, 200*time.Millisecond)
	assert.LessOrEqual(t, len(summary), 80)
	assert.Contains(t, summary, "...")
}

func TestASCIIGridRowMultiRuneEmojiAndBlankLinesBeforeTable(t *testing.T) {
	// Multi-rune emoji/flag/VS16/ZWJ cells inside an ASCII grid table.
	// Col 1 width 6 (" 🇺🇸   "), Col 2 width 6 (" ⚠️   ").
	grid := "echo hi\n\n+------+------+\n| Flag | Warn |\n+------+------+\n| 🇺🇸   | ⚠️   |\n+------+------+"

	var lines []string

	FormatFullCodeBlock(grid, "", "> ", ProcessMessageOpts{
		Unicode: true,
	}, func(line string) {
		lines = append(lines, line)
	})

	assert.Equal(t, []string{
		"> echo hi",
		"> ",
		"> ┌──────┬──────┐",
		"> │ \x02Flag\x02 │ \x02Warn\x02 │",
		"> ├──────┼──────┤",
		"> │ 🇺🇸   │ ⚠️   │",
		"> └──────┴──────┘",
	}, lines)

	// Trailing newline terminator after a grid table must not emit a spurious blank prefix line.
	var trailingNL []string

	FormatFullCodeBlock("+---+---+\n| a | b |\n+---+---+\n", "", "> ", ProcessMessageOpts{
		Unicode: true,
	}, func(line string) {
		trailingNL = append(trailingNL, line)
	})
	assert.Equal(t, []string{
		"> ┌───┬───┐",
		"> │ a │ b │",
		"> └───┴───┘",
	}, trailingNL)

	// Blank line after a grid table before trailing text is preserved.
	var blankAfter []string

	FormatFullCodeBlock("+---+---+\n| a | b |\n+---+---+\n\necho bye", "", "> ", ProcessMessageOpts{
		Unicode: true,
	}, func(line string) {
		blankAfter = append(blankAfter, line)
	})
	assert.Equal(t, []string{
		"> ┌───┬───┐",
		"> │ a │ b │",
		"> └───┴───┘",
		"> ",
		"> echo bye",
	}, blankAfter)
}

func TestSanitizeDefaultMentionsEmailAndCaseInsensitive(t *testing.T) {
	assert.Equal(t, "email alice@all.example.com and ops@here.com and foo+@channel.org",
		SanitizeDefaultMentions("email alice@all.example.com and ops@here.com and foo+@channel.org", false))
	assert.Equal(t, "https://user@all.example.com/path",
		SanitizeDefaultMentions("https://user@all.example.com/path", true))

	assert.Equal(t, "cc: @-CHANNEL @-Here @-ALL @-Everyone @-ROOM",
		SanitizeDefaultMentions("cc: @CHANNEL @Here @ALL @Everyone @ROOM", false))
	assert.Equal(t, "(@\u200cChannel) [@\u200cHERE]",
		SanitizeDefaultMentions("(@Channel) [@HERE]", true))
}

func TestFindClosestIRCColorValidationAndShortHex(t *testing.T) {
	// Invalid hex must fall back to "01", not parse partial digits as red.
	assert.Equal(t, "01", FindClosestIRCColor("FF00ZZ"))
	assert.Equal(t, "01", FindClosestIRCColor("#GGGGGG"))

	// 3-char #RGB shorthand expands to #RRGGBB.
	assert.Equal(t, FindClosestIRCColor("#FF0000"), FindClosestIRCColor("#F00"))
	assert.Equal(t, FindClosestIRCColor("#00FF00"), FindClosestIRCColor("0f0"))
}
