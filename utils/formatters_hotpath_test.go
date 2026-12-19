package utils

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/formatters"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
)

func TestChromaCachedHighlightingParityAndUnknownLexer(t *testing.T) {
	t.Parallel()

	sample := "package main\n/* multi\nline\r\ncomment */\nfunc main() {\n\tprintln(\"hi\")\n}\n"

	_, l, ok := lookupChromaLexer("go")
	if !ok || l == nil {
		t.Fatal("expected go lexer to resolve")
	}

	cases := []struct {
		formatter string
		style     string
	}{
		{formatter: "terminal", style: "pygments"},
		{formatter: "terminal8", style: "pygments"},
		{formatter: "terminal16", style: "monokai"},
		{formatter: "terminal256", style: "pygments"},
		{formatter: "terminal256", style: "monokai"},
		{formatter: "terminal16m", style: "monokai"},
	}

	for _, tc := range cases {
		t.Run(tc.formatter+":"+tc.style, func(t *testing.T) {
			t.Parallel()

			f := formatters.Get(tc.formatter)
			s := styles.Get(tc.style)

			it, err := l.Tokenise(nil, sample)
			if err != nil {
				t.Fatal(err)
			}

			var want bytes.Buffer

			err = f.Format(&want, s, it)
			if err != nil {
				t.Fatal(err)
			}

			// Run twice to exercise both cache miss and cache hit paths.
			for range 2 {
				var got bytes.Buffer

				err = highlightChromaIntoBuffer(&got, sample, l, tc.formatter, tc.style)
				if err != nil {
					t.Fatal(err)
				}

				if got.String() != want.String() {
					t.Fatalf("mismatch for %s:%s:\ngot:  %q\nwant: %q", tc.formatter, tc.style, got.String(), want.String())
				}
			}
		})
	}

	// Verify mirc100 and mirc16m highlight multiline tokens cleanly and consistently across cache hits.
	for _, spec := range []struct {
		name   string
		marker string
	}{
		{name: "mirc100:monokai", marker: "\x03"},
		{name: "mirc16m:monokai", marker: "\x04"},
	} {
		opts := ProcessMessageOpts{
			CodeBlockPrefix:    "| ",
			SyntaxHighlighting: spec.name,
		}

		var first, second []string

		FormatFullCodeBlock(sample, "go", "", opts, func(line string) { first = append(first, line) })
		FormatFullCodeBlock(sample, "go", "", opts, func(line string) { second = append(second, line) })

		if !slices.Equal(first, second) {
			t.Fatalf("%s output differed between first and cached call", spec.name)
		}

		joined := strings.Join(first[1:], "\n")
		if !strings.Contains(joined, spec.marker) || !strings.Contains(joined, "\x0f") {
			t.Fatalf("%s output missing expected color/reset codes: %q", spec.name, joined)
		}

		// Each line of the multiline comment must be self-contained (reset before newline).
		if strings.Contains(joined, "multi\n") {
			t.Fatalf("%s multiline token was not reset before newline: %q", spec.name, joined)
		}
	}

	// Unknown fence tag must emit plain lines without error or ANSI/mIRC escapes.
	var unknownLines []string

	FormatFullCodeBlock("line 1\nline 2", "unknownlogtag", "", ProcessMessageOpts{
		CodeBlockPrefix:    "| ",
		SyntaxHighlighting: "mirc100:monokai",
	}, func(line string) {
		unknownLines = append(unknownLines, line)
	})

	wantUnknown := []string{"| \x16unknownlogtag\x16", "| line 1", "| line 2"}
	if !slices.Equal(unknownLines, wantUnknown) {
		t.Fatalf("unknown lexer lines = %q, want %q", unknownLines, wantUnknown)
	}
}

func TestEmojiReplaceAliasesFastPaths(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		input  string
		custom map[string]string
		want   string
	}{
		{name: "single colon URL", input: "https://example.com", want: "https://example.com"},
		{name: "single colon time", input: "meet at 12:30", want: "meet at 12:30"},
		{name: "multi colon URL and timestamp", input: "https://example.com:8080/a:b at 12:30:00", want: "https://example.com:8080/a:b at 12:30:00"},
		{name: "valid emoji after timestamp", input: "12:30:00 :tada:", want: "12:30:00 🎉"},
		{name: "empty colons before emoji", input: "foo::tada:", want: "foo:🎉"},
		{name: "custom alias with uppercase", input: "go :MY_CUSTOM!:", custom: map[string]string{"MY_CUSTOM!": "rocket"}, want: "go 🚀"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := EmojiReplaceAliases(tc.input, tc.custom)
			if got != tc.want {
				t.Errorf("EmojiReplaceAliases(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestFormatAndShortenSummaryEarlyStopEdgeCases(t *testing.T) {
	t.Parallel()

	opts := SummaryOpts{
		MaxLength: 20,
		Unicode:   true,
	}

	// Exact boundary with a following line must still append ellipsis.
	exactBoundary := strings.Repeat("a", 20) + "\nnext line"
	got := FormatAndShortenSummary(exactBoundary, opts)
	want := strings.Repeat("a", 20) + "\x0f …"

	if got != want {
		t.Errorf("exactBoundary = %q, want %q", got, want)
	}

	// Word crossing MaxLength on line 1 with line 2 remaining must append ellipsis.
	crossBoundary := strings.Repeat("a", 18) + " bc\ndef"
	got = FormatAndShortenSummary(crossBoundary, opts)
	want = strings.Repeat("a", 18) + " bc\x0f …"

	if got != want {
		t.Errorf("crossBoundary = %q, want %q", got, want)
	}

	// Emoji shrinking length below MaxLength must not prematurely truncate.
	emojiShrink := ":thumbsup: :thumbsup:\nok"
	got = FormatAndShortenSummary(emojiShrink, opts)
	want = "👍 👍 ok"

	if got != want {
		t.Errorf("emojiShrink = %q, want %q", got, want)
	}
}

func TestStringWidthAndIrcDisplayWidthFastPaths(t *testing.T) {
	t.Parallel()

	if got := StringWidth("hello world 123!"); got != 16 {
		t.Errorf("StringWidth(ASCII) = %d, want 16", got)
	}

	if got := StringWidth("a\x02b"); got != 2 {
		t.Errorf("StringWidth(control) = %d, want 2", got)
	}

	if got := StringWidth("item 1\ufe0f\u20e3 ok"); got != 10 {
		t.Errorf("StringWidth(keycap) = %d, want 10", got)
	}

	if got := ircDisplayWidth("\x0310hello\x03 \x04FF00AAworld\x04"); got != 11 {
		t.Errorf("ircDisplayWidth(colored) = %d, want 11", got)
	}
}

func TestFormatFullCodeBlockDisabledHighlightingSkipsChroma(t *testing.T) {
	const unknownLexer = "zz_no_such_lexer_highlighting_disabled_test"

	var lines []string

	FormatFullCodeBlock("line1\nline2", unknownLexer, "> ", ProcessMessageOpts{}, func(line string) {
		lines = append(lines, line)
	})

	want := []string{"> \x16" + unknownLexer + "\x16", "> line1", "> line2"}
	if !slices.Equal(lines, want) {
		t.Fatalf("FormatFullCodeBlock() = %v, want %v", lines, want)
	}

	chromaFallbackMu.RLock()

	_, cached := chromaFallbackCache[unknownLexer]

	chromaFallbackMu.RUnlock()

	if cached {
		t.Fatalf("expected disabled syntax highlighting not to query/cache lexer %q", unknownLexer)
	}

	// Delimiter-containing fence tags also skip normalizeLexer/Chroma when highlighting is off.
	const delimLexer = "zz_no_such_delim_lexer title=demo"

	lines = nil

	FormatFullCodeBlock("a\nb", delimLexer, "", ProcessMessageOpts{}, func(line string) {
		lines = append(lines, line)
	})

	if !slices.Equal(lines, []string{"\x16" + delimLexer + "\x16", "a", "b"}) {
		t.Fatalf("FormatFullCodeBlock(delim) = %v", lines)
	}

	// ASCII grid-table rendering still works with Unicode enabled and highlighting disabled.
	tableInput := "intro\n+---+---+\n| a | b |\n+---+---+\noutro"
	lines = nil

	FormatFullCodeBlock(tableInput, "text", "", ProcessMessageOpts{Unicode: true}, func(line string) {
		lines = append(lines, line)
	})

	if len(lines) < 5 || lines[1] != "intro" || lines[len(lines)-1] != "outro" || !strings.Contains(lines[2], "┌") {
		t.Fatalf("unexpected grid-table output with highlighting disabled: %v", lines)
	}

	// Coalesced Fallback lexer must emit lines unhighlighted.
	lines = nil

	highlightAndEmitCodeBlock("plain1\nplain2", chroma.Coalesce(lexers.Fallback), true, "> ", ProcessMessageOpts{
		SyntaxHighlighting: "terminal256",
	}, func(line string) {
		lines = append(lines, line)
	})

	if !slices.Equal(lines, []string{"> plain1", "> plain2"}) {
		t.Fatalf("highlightAndEmitCodeBlock(coalesced Fallback) = %v", lines)
	}
}
