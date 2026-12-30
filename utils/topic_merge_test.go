package utils

import (
	"strings"
	"testing"
)

const (
	testLinkColor = "\x0310"
	testURLColor  = "\x0312"
	testBenchRaw  = "Latest version: [v0.35.0](https://github.com/42wim/matterircd/releases/tag/v0.34.0)"
	testSimpleLnk = "[abc](https://example.com)"
)

//nolint:funlen
func TestMergeTopicEdit(t *testing.T) {
	t.Parallel()

	defaultOpts := ProcessMessageOpts{
		BlockquoteChar: "> ",
		LinkText:       testLinkColor,
		CustomEmoji: map[string]string{
			"customparty": "🥳",
		},
	}

	rawExample := "Latest version: [v0.35.0](https://github.com/42wim/matterircd/releases/tag/v0.34.0) 🮇 [matterircd](https://github.com/42wim/matterircd) 🮇 ~~[Old Known Issues](https://docs.google.com/document/d/1WKs-Ytp4MM2KOsDj9Temx5VLeUK_lkGR5La9FHNsSfk/edit)~~"
	ircExample := FormatTopic(rawExample, defaultOpts)

	// Verify custom Unicode emoji actually expanded in FormatTopic (not a silent literal pass-through).
	if got := FormatTopic("Status: :smile: :customparty: **online**", defaultOpts); !strings.Contains(got, "🥳") {
		t.Fatalf("expected FormatTopic to expand custom Unicode emoji :customparty: to 🥳, got %q", got)
	}

	tests := []struct {
		name   string
		rawOld string
		newIRC string
		opts   ProcessMessageOpts
		want   string
	}{
		{
			name:   "unchanged topic returns rawOld verbatim",
			rawOld: rawExample,
			newIRC: ircExample,
			opts:   defaultOpts,
			want:   rawExample,
		},
		{
			name:   "edit URL inside custom-colored markdown link preserves all markdown",
			rawOld: rawExample,
			newIRC: strings.Replace(ircExample, "v0.34.0", "v0.35.0", 1),
			opts:   defaultOpts,
			want:   "Latest version: [v0.35.0](https://github.com/42wim/matterircd/releases/tag/v0.35.0) 🮇 [matterircd](https://github.com/42wim/matterircd) 🮇 ~~[Old Known Issues](https://docs.google.com/document/d/1WKs-Ytp4MM2KOsDj9Temx5VLeUK_lkGR5La9FHNsSfk/edit)~~",
		},
		{
			name:   "edit both label and URL inside link and append markdown",
			rawOld: rawExample,
			newIRC: strings.Replace(strings.Replace(ircExample, "v0.35.0", "v0.36.0", 1), "v0.34.0", "v0.36.0", 1) + " :tada:",
			opts:   defaultOpts,
			want:   "Latest version: [v0.36.0](https://github.com/42wim/matterircd/releases/tag/v0.36.0) 🮇 [matterircd](https://github.com/42wim/matterircd) 🮇 ~~[Old Known Issues](https://docs.google.com/document/d/1WKs-Ytp4MM2KOsDj9Temx5VLeUK_lkGR5La9FHNsSfk/edit)~~ :tada:",
		},
		{
			name:   "preserves emoji aliases and custom emojis when editing surrounding text",
			rawOld: "Status: :smile: :customparty: **online**",
			newIRC: strings.Replace(FormatTopic("Status: :smile: :customparty: **online**", defaultOpts), "online", "busy", 1),
			opts:   defaultOpts,
			want:   "Status: :smile: :customparty: **busy**",
		},
		{
			name:   "preserves newlines in multi-line header",
			rawOld: "Line 1 [docs](https://example.com)\nLine 2 :rocket:",
			newIRC: strings.Replace(FormatTopic("Line 1 [docs](https://example.com)\nLine 2 :rocket:", defaultOpts), "Line 2", "Line two", 1),
			opts:   defaultOpts,
			want:   "Line 1 [docs](https://example.com)\nLine two :rocket:",
		},
		{
			name:   "completely new markdown topic passes through as-is",
			rawOld: rawExample,
			newIRC: "New **topic** with [link](https://example.com) and :wave:",
			opts:   defaultOpts,
			want:   "New **topic** with [link](https://example.com) and :wave:",
		},
		{
			name:   "empty rawOld passes new markdown through and strips stray IRC codes",
			rawOld: "",
			newIRC: "\x0310Hello\x03 **world** :tada:",
			opts:   defaultOpts,
			want:   "Hello **world** :tada:",
		},
		{
			name:   "clearing topic returns empty string",
			rawOld: rawExample,
			newIRC: "",
			opts:   defaultOpts,
			want:   "",
		},
		{
			name:   "default underline link style round-trips cleanly",
			rawOld: "See [guide](https://example.com/v1) for details",
			newIRC: strings.Replace(FormatTopic("See [guide](https://example.com/v1) for details", ProcessMessageOpts{}), "/v1", "/v2", 1),
			opts:   ProcessMessageOpts{},
			want:   "See [guide](https://example.com/v2) for details",
		},
		{
			name:   "stray orphaned IRC control codes in edited text are stripped",
			rawOld: "Hello **world**",
			newIRC: "Hello \x02earth\x0310!",
			opts:   defaultOpts,
			want:   "Hello **earth!",
		},
		{
			name:   "preserves escaped markdown when editing surrounding text",
			rawOld: `Hello \*world\*`,
			newIRC: strings.Replace(FormatTopic(`Hello \*world\*`, defaultOpts), "Hello", "Hi", 1),
			opts:   defaultOpts,
			want:   `Hi \*world\*`,
		},
		{
			name:   "preserves image syntax when editing only URL",
			rawOld: "![alt](https://example.com/v1)",
			newIRC: strings.Replace(FormatTopic("![alt](https://example.com/v1)", defaultOpts), "/v1", "/v2", 1),
			opts:   defaultOpts,
			want:   "![alt](https://example.com/v2)",
		},
		{
			name:   "preserves unicode image syntax when editing URL",
			rawOld: "![alt](https://example.com/v1)",
			newIRC: strings.Replace(FormatTopic("![alt](https://example.com/v1)", ProcessMessageOpts{LinkText: testLinkColor, Unicode: true}), "/v1", "/v2", 1),
			opts:   ProcessMessageOpts{LinkText: testLinkColor, Unicode: true},
			want:   "![alt](https://example.com/v2)",
		},
		{
			name:   "preserves unicode empty-alt image syntax when editing URL",
			rawOld: "![](https://example.com/v1)",
			newIRC: strings.Replace(FormatTopic("![](https://example.com/v1)", ProcessMessageOpts{LinkText: testLinkColor, Unicode: true}), "/v1", "/v2", 1),
			opts:   ProcessMessageOpts{LinkText: testLinkColor, Unicode: true},
			want:   "![](https://example.com/v2)",
		},
		{
			name:   "preserves unicode image syntax when editing alt text",
			rawOld: "![alt](https://example.com/v1)",
			newIRC: strings.Replace(FormatTopic("![alt](https://example.com/v1)", ProcessMessageOpts{LinkText: testLinkColor, Unicode: true}), "alt", "diagram", 1),
			opts:   ProcessMessageOpts{LinkText: testLinkColor, Unicode: true},
			want:   "![diagram](https://example.com/v1)",
		},
		{
			name:   "preserves unicode image syntax with empty MarkdownLinkText",
			rawOld: "See ![alt](https://example.com/v1) here",
			newIRC: strings.Replace(FormatTopic("See ![alt](https://example.com/v1) here", ProcessMessageOpts{Unicode: true}), "alt", "logo", 1),
			opts:   ProcessMessageOpts{Unicode: true},
			want:   "See ![logo](https://example.com/v1) here",
		},
		{
			name:   "handles link label or URL matching color code digits",
			rawOld: "[10](https://example.com/10)",
			newIRC: strings.Replace(FormatTopic("[10](https://example.com/10)", defaultOpts), "/10", "/20", 1),
			opts:   defaultOpts,
			want:   "[10](https://example.com/20)",
		},
		{
			name:   "preserves opening link bracket when MarkdownLinkText is empty",
			rawOld: "See [guide](https://example.com)",
			newIRC: strings.Replace(FormatTopic("See [guide](https://example.com)", ProcessMessageOpts{}), "guide", "Guide", 1),
			opts:   ProcessMessageOpts{},
			want:   "See [Guide](https://example.com)",
		},
		{
			name:   "does not match raw digits inside IRC color parameters",
			rawOld: "Hello 1",
			newIRC: "Hello \x0310world\x03",
			opts:   defaultOpts,
			want:   "Hello world",
		},
		{
			name:   "does not inherit old newline on complete single-line replacement",
			rawOld: "a\nb",
			newIRC: "New topic",
			opts:   defaultOpts,
			want:   "New topic",
		},
		{
			name:   "plain or underline link text with nonempty LinkURL preserves link on edit",
			rawOld: "See [guide](https://example.com/v1) now",
			newIRC: strings.Replace(FormatTopic("See [guide](https://example.com/v1) now", ProcessMessageOpts{LinkText: "\x1f", LinkURL: testURLColor}), "/v1", "/v2", 1),
			opts:   ProcessMessageOpts{LinkText: "\x1f", LinkURL: testURLColor},
			want:   "See [guide](https://example.com/v2) now",
		},
		{
			name:   "empty MarkdownLinkText retains opening bracket when entire label is replaced",
			rawOld: testSimpleLnk,
			newIRC: strings.Replace(FormatTopic(testSimpleLnk, ProcessMessageOpts{}), "abc", "xyz", 1),
			opts:   ProcessMessageOpts{},
			want:   "[xyz](https://example.com)",
		},
		{
			name:   "empty MarkdownLinkText drops opening bracket when link is removed",
			rawOld: testSimpleLnk,
			newIRC: "abc",
			opts:   ProcessMessageOpts{},
			want:   "abc",
		},
		{
			name:   "redundant link retains full syntax when appending text",
			rawOld: "[https://example.com](https://example.com)",
			newIRC: FormatTopic("[https://example.com](https://example.com)", defaultOpts) + "!",
			opts:   defaultOpts,
			want:   "[https://example.com](https://example.com)!",
		},
		{
			name:   "formatted link opener is dropped when URL and parens are removed",
			rawOld: "[guide](https://example.com)",
			newIRC: testLinkColor + "guide\x03",
			opts:   defaultOpts,
			want:   "guide",
		},
		{
			name:   "link with title containing spaces preserves syntax on label edit",
			rawOld: `[abc](https://example.com "title")`,
			newIRC: strings.Replace(FormatTopic(`[abc](https://example.com "title")`, ProcessMessageOpts{}), "abc", "Abc", 1),
			opts:   ProcessMessageOpts{},
			want:   `[Abc](https://example.com "title")`,
		},
		{
			name:   "default inline code style does not leak color parameter digits on edit",
			rawOld: "`10`",
			newIRC: strings.Replace(FormatTopic("`10`", defaultOpts), "10", "20", 1),
			opts:   defaultOpts,
			want:   "`20`",
		},
		{
			name:   "multi-backtick inline code span preserves backtick count on edit",
			rawOld: "Use ``foo`` here",
			newIRC: strings.Replace(FormatTopic("Use ``foo`` here", defaultOpts), "foo", "bar", 1),
			opts:   defaultOpts,
			want:   "Use ``bar`` here",
		},
		{
			name:   "suffix trim does not match literal digits inside trailing IRC color code",
			rawOld: "Hello 10",
			newIRC: "Hello world\x0310",
			opts:   defaultOpts,
			want:   "Hello world",
		},
		{
			name:   "deleting prefix before link with empty MarkdownLinkText retains opening bracket",
			rawOld: "See [abc](https://example.com)",
			newIRC: strings.TrimPrefix(FormatTopic("See [abc](https://example.com)", ProcessMessageOpts{}), "See "),
			opts:   ProcessMessageOpts{},
			want:   "[abc](https://example.com)",
		},
		{
			name:   "replacing prefix and emptying link label with empty MarkdownLinkText retains opening bracket",
			rawOld: "hello [docs](https://example.com)",
			newIRC: "hi \u00a0(https://example.com)",
			opts:   ProcessMessageOpts{},
			want:   "hi [](https://example.com)",
		},
		{
			name:   "colored link with numeric URL and trailing digits merges cleanly",
			rawOld: "Ping [router](192.168.1.1)123 now",
			newIRC: strings.Replace(FormatTopic("Ping [router](192.168.1.1)123 now", ProcessMessageOpts{LinkText: testLinkColor}), "now", "later", 1),
			opts:   ProcessMessageOpts{LinkText: testLinkColor},
			want:   "Ping [router](192.168.1.1)123 later",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := MergeTopicEdit(tc.rawOld, tc.newIRC, tc.opts)
			if got != tc.want {
				t.Errorf("MergeTopicEdit()\n got: %q\nwant: %q", got, tc.want)
			}
		})
	}
}

func TestBuildMergedTopicZeroWidthLinkOpenerOrder(t *testing.T) {
	t.Parallel()

	rawOld := "See [oldlabel](https://example.com)"
	opts := ProcessMessageOpts{}
	ircOld := FormatTopic(rawOld, opts)
	spans := alignTopicSpans(rawOld, ircOld, opts, nil)

	// prefSpans = 4 ("See "), suffSpans = 13 ("](" and rest); midSpans contains "[" and "oldlabel".
	got := buildMergedTopic(spans, 4, 13, "newlabel", nil)

	want := "See [newlabel](https://example.com)"
	if got != want {
		t.Fatalf("buildMergedTopic() = %q, want %q", got, want)
	}
}

func TestResyncTopicStringsBoundedWindow(t *testing.T) {
	t.Parallel()

	rawOld := strings.Repeat("-", 2000) + "\n" + strings.Repeat("a", 50000)
	ircOld := FormatTopic(rawOld, ProcessMessageOpts{})

	// Mutate newIRC so MergeTopicEdit exercises alignTopicSpans and resyncTopicStrings
	// rather than returning early on newIRC == ircOld.
	got := MergeTopicEdit(rawOld, ircOld+"!", ProcessMessageOpts{})
	want := rawOld + "!"

	if got != want {
		t.Fatalf("MergeTopicEdit returned len=%d, want len=%d", len(got), len(want))
	}
}

func BenchmarkMergeTopicEdit(b *testing.B) {
	opts := ProcessMessageOpts{
		BlockquoteChar: "> ",
		LinkText:       testLinkColor,
	}
	newIRC := strings.Replace(FormatTopic(testBenchRaw, opts), "v0.34.0", "v0.35.0", 1)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = MergeTopicEdit(testBenchRaw, newIRC, opts)
	}
}

func BenchmarkMergeTopicEditUnchanged(b *testing.B) {
	opts := ProcessMessageOpts{
		BlockquoteChar: "> ",
		LinkText:       testLinkColor,
	}
	newIRC := FormatTopic(testBenchRaw, opts)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = MergeTopicEdit(testBenchRaw, newIRC, opts)
	}
}

func BenchmarkAlignAndDiffTopic(b *testing.B) {
	opts := ProcessMessageOpts{
		BlockquoteChar: "> ",
		LinkText:       testLinkColor,
	}
	ircOld := FormatTopic(testBenchRaw, opts)
	newIRC := strings.Replace(ircOld, "v0.34.0", "v0.35.0", 1)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		scratch := getTopicMergeScratch()
		scratch.spans = alignTopicSpans(testBenchRaw, ircOld, opts, scratch.spans[:0])
		_ = diffAndMergeTopic(scratch, newIRC)
		clear(scratch.spans)
		scratch.spans = scratch.spans[:0]
		topicMergeScratchPool.Put(scratch)
	}
}
