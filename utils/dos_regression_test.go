package utils

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestNormalizeLexerLongFenceLinearTime(t *testing.T) {
	assert.Equal(t, "Go Template", normalizeLexer("Go Template{1,3}"))
	assert.Equal(t, "Common Lisp", normalizeLexer(`Common Lisp title="example.lisp"`))

	hugeInfo := "a " + strings.Repeat("b ", 100_000)

	start := time.Now()
	got := normalizeLexer(hugeInfo)
	elapsed := time.Since(start)

	assert.Equal(t, "a", got)
	assert.Less(t, elapsed, time.Second, "normalizeLexer must stay O(1) on long fence info lines")
}

func TestASCIIGridBorderOnlyLinearTime(t *testing.T) {
	input := strings.Repeat("+---+\n", 2_000)

	start := time.Now()

	var lines []string

	ProcessMessageText(input, ProcessMessageOpts{Unicode: true}, func(line string) {
		lines = append(lines, line)
	})

	elapsed := time.Since(start)

	assert.NotEmpty(t, lines)
	assert.Less(t, elapsed, time.Second, "ASCII grid scanner must stay O(N) on border-only inputs")
}

func TestReverseLinksAndMarkdownLinksUnbalancedLinearTime(t *testing.T) {
	start := time.Now()

	in1 := strings.Repeat("\x1f\x1f", 5_000) + "("
	assert.Equal(t, in1, reverseLinks(in1))

	in2 := strings.Repeat("\x1f\x1f(", 5_000)
	assert.Equal(t, in2, reverseLinks(in2))

	in3 := strings.Repeat("[a](", 5_000) + ")"
	out3 := FormatMarkdownAndEmojiWithOpts(in3, ProcessMessageOpts{})
	assert.NotEmpty(t, out3)

	in4 := strings.Repeat("[a](", 3_000) + ")"
	merged := MergeTopicEdit(in4, in4+"!", ProcessMessageOpts{})
	assert.True(t, strings.HasSuffix(merged, "!"))

	in5 := strings.Repeat("[", 5_000) + "]"
	mergedBrackets := MergeTopicEdit(in5, in5+"!", ProcessMessageOpts{})
	assert.True(t, strings.HasSuffix(mergedBrackets, "!"))

	in6 := strings.Repeat("[](", 3_000) + strings.Repeat(")", 3_000)
	mergedNested := MergeTopicEdit(in6, in6+"!", ProcessMessageOpts{})
	assert.True(t, strings.HasSuffix(mergedNested, "!"))

	in7 := strings.Repeat("[", 5_000) + "*a*]()"
	irc7 := FormatTopic(in7, ProcessMessageOpts{})
	mergedEmptyLink := MergeTopicEdit(in7, irc7+"!", ProcessMessageOpts{})
	assert.Equal(t, in7+"!", mergedEmptyLink)

	// Nested outer bracket around a real Markdown link with LinkText == "" must preserve the outer '['.
	rawBracketedLink := "[[text](https://example.com)]"
	assert.Equal(t, "[edited]", MergeTopicEdit(rawBracketedLink, "[edited]", ProcessMessageOpts{}))

	assert.Less(t, time.Since(start), 2*time.Second, "link/paren scanners must stay O(N) on adversarial inputs")
}

func TestFormatAndShortenSummaryStripsCarriageReturns(t *testing.T) {
	assert.Equal(t, "one two", FormatAndShortenSummary("one\r\ntwo", SummaryOpts{DisableMarkdown: true}))
	assert.Equal(t, "one two", FormatAndShortenSummary("one\rtwo", SummaryOpts{DisableMarkdown: true}))
	assert.Equal(t, "one two", FormatAndShortenSummary("one\rtwo", SummaryOpts{}))
}

func TestFormatTableBoundsFallback(t *testing.T) {
	// Exceeding maxTableCols falls back to raw lines instead of box rendering.
	hdr := "|" + strings.Repeat(" c |", maxTableCols+5)
	sep := "|" + strings.Repeat(" - |", maxTableCols+5)
	row := "|" + strings.Repeat(" v |", maxTableCols+5)

	var wideColLines []string

	ProcessMessageText(hdr+"\n"+sep+"\n"+row, ProcessMessageOpts{Unicode: true}, func(line string) {
		wideColLines = append(wideColLines, line)
	})

	for _, line := range wideColLines {
		assert.False(t, strings.HasPrefix(line, "┌"), "oversized column table should fall back to raw text")
	}

	// Exceeding maxTableRowWidth falls back to raw lines without multi-KB border padding.
	hugeCell := strings.Repeat("x", maxTableRowWidth+100)
	wideInput := "| a | b |\n| - | - |\n| " + hugeCell + " | y |"

	var wideRowLines []string

	ProcessMessageText(wideInput, ProcessMessageOpts{Unicode: true}, func(line string) {
		wideRowLines = append(wideRowLines, line)
	})

	assert.NotEmpty(t, wideRowLines)

	for _, line := range wideRowLines {
		assert.False(t, strings.HasPrefix(line, "┌"), "oversized width table should fall back to raw text")
	}

	// Oversized table raw fallback with trailing suffix must not emit the suffix twice.
	wideEdited := "| a | b |\n| - | - |\n| " + hugeCell + " | y | \x1d(edited)\x1d"

	var editedLines []string

	ProcessMessageText(wideEdited, ProcessMessageOpts{Unicode: true}, func(line string) {
		editedLines = append(editedLines, line)
	})

	editedCount := 0

	for _, line := range editedLines {
		if strings.Contains(line, "(edited)") {
			editedCount++
		}
	}

	assert.Equal(t, 1, editedCount, "oversized table raw fallback must not duplicate trailing suffix")
}

func TestScanBlockForDiffWithRepeatedTablesLinearTime(t *testing.T) {
	for _, pattern := range []string{"- x\n|a|\n|-|\n", "---\n|a|\n|-|\n"} {
		input := strings.Repeat(pattern, 5_000)

		start := time.Now()

		var lines []string

		ProcessMessageText(input, ProcessMessageOpts{DisableEmoji: true}, func(line string) {
			lines = append(lines, line)
		})

		elapsed := time.Since(start)

		assert.NotEmpty(t, lines)
		assert.Less(t, elapsed, 2*time.Second, "scanBlockForDiff must stay O(N) across repeated Markdown tables")
	}

	// Correctness: a table separates an unordered list item from a later '+' item.
	var out []string

	ProcessMessageText("- item 1\n| A | B |\n| - | - |\n+ item 2", ProcessMessageOpts{DisableEmoji: true, Unicode: true}, func(line string) {
		out = append(out, line)
	})

	if len(out) == 0 {
		t.Fatal("expected formatted output")
	}

	assert.Equal(t, "• item 1", out[0], "list item before a table must not be misclassified as diff")
	assert.Equal(t, "• item 2", out[len(out)-1])
}

func TestParseCodeSpanDistinctRunLengthsLinearTime(t *testing.T) {
	var sb strings.Builder

	for runLen := 2; runLen <= 400; runLen++ {
		sb.WriteString(strings.Repeat("`", runLen))
		sb.WriteByte('a')
	}

	sb.WriteString(strings.Repeat("`a", 50_000))

	input := sb.String()

	start := time.Now()
	got := FormatMarkdownAndEmojiWithOpts(input, ProcessMessageOpts{DisableEmoji: true})
	elapsed := time.Since(start)

	assert.NotEmpty(t, got)
	assert.Less(t, elapsed, 2*time.Second, "parseCodeSpan must stay O(N) on distinct unmatched backtick lengths")

	// Backtick matcher must preserve CommonMark backslash-escape semantics outside vs inside code spans.
	opts := ProcessMessageOpts{DisableEmoji: true, InlineCodeChar: "`"}
	assert.Equal(t, "``a`b`", FormatMarkdownAndEmojiWithOpts("``a\\`b`", opts))
	assert.Equal(t, "``a`b\\\x11\x0f`c`", FormatMarkdownAndEmojiWithOpts("``a`b\\`c`", opts))
}

func TestLookupChromaLexerBoundsAndEviction(t *testing.T) {
	t.Cleanup(func() {
		chromaFallbackMu.Lock()
		clear(chromaFallbackCache)
		clear(chromaFallbackRing[:])

		chromaFallbackNext = 0
		chromaFallbackMu.Unlock()
	})

	// Oversized unknown fence tag must skip Chroma's glob scan immediately.
	hugeTag := strings.Repeat("A", 10_000)

	start := time.Now()
	name, lexer, ok := lookupChromaLexer(hugeTag)
	elapsed := time.Since(start)

	assert.False(t, ok)
	assert.Nil(t, lexer)
	assert.Equal(t, hugeTag, name)
	assert.Less(t, elapsed, 100*time.Millisecond)

	// Inserting more than maxChromaFallbackCache unique unknown tags must evict and stay bounded.
	for i := range maxChromaFallbackCache + 64 {
		tag := "unknown_stage1a_tag_" + string(rune('a'+i%26)) + "_" + strings.Repeat("x", i%10) + "_" + string(rune('0'+(i/26)%10)) + string(rune('0'+i%10))
		storeChromaFallbackCache(tag, chromaFallbackEntry{name: tag})
	}

	chromaFallbackMu.RLock()

	cacheLen := len(chromaFallbackCache)

	chromaFallbackMu.RUnlock()

	assert.LessOrEqual(t, cacheLen, maxChromaFallbackCache, "chromaFallbackCache must remain bounded")

	// Legitimate fallback extension still resolves after saturation/eviction.
	_, l, resolved := lookupChromaLexer("YML")
	assert.True(t, resolved)
	assert.NotNil(t, l)
}
