package utils

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alecthomas/chroma/v2/lexers"
)

func collectProcessedLines(text string, opts ProcessMessageOpts) []string {
	var lines []string

	ProcessMessageText(text, opts, func(line string) {
		lines = append(lines, line)
	})

	return lines
}

//nolint:dupword,funlen,goconst
func TestProcessMessageTextCodeBlockInlineClose(t *testing.T) {
	opts := ProcessMessageOpts{
		CodeBlockPrefix:    "🮇 ",
		SyntaxHighlighting: "terminal256:pygments",
	}

	tests := []struct {
		name      string
		input     string
		wantLines []string
	}{
		{
			name:  "standard closing fence with edited suffix",
			input: "```bash\nTesting\nTesting again\nTesting bash code block\n``` \x1d(✏️edited)\x1d",
			wantLines: []string{
				"🮇 \x16bash\x16",
				"🮇 Testing",
				"🮇 Testing again",
				"🮇 Testing bash code block",
				"\x1d(✏️edited)\x1d",
			},
		},
		{
			name:  "standard closing fence with reply suffix",
			input: "```\nhello\n``` (re @user: previous msg)",
			wantLines: []string{
				"🮇 hello",
				"(re @user: previous msg)",
			},
		},
		{
			name:  "standard closing fence with colored reply suffix",
			input: "```\nhello\n``` \x0314(re @user: previous msg)\x03",
			wantLines: []string{
				"🮇 hello",
				"\x0314(re @user: previous msg)\x03",
			},
		},
		{
			name:  "standard closing fence with unknown-sender colored reply suffix",
			input: "```\nhello\n``` " + ReplyContextStartMarker + "\x0314(re: previous msg)\x03" + ReplyContextEndMarker,
			wantLines: []string{
				"🮇 hello",
				ReplyContextStartMarker + "\x0314(re: previous msg)\x03" + ReplyContextEndMarker,
			},
		},
		{
			name:  "inline closing fence with edited suffix",
			input: "```bash\nTesting\nTesting again\nTesting bash code block``` \x1d(✏️edited)\x1d",
			wantLines: []string{
				"🮇 \x16bash\x16",
				"🮇 Testing",
				"🮇 Testing again",
				"🮇 Testing bash code block",
				"\x1d(✏️edited)\x1d",
			},
		},
		{
			name:  "inline closing fence without trailing text",
			input: "```bash\nTesting bash code block```",
			wantLines: []string{
				"🮇 \x16bash\x16",
				"🮇 Testing bash code block",
			},
		},
		{
			name:  "indented code block with inline closing fence",
			input: "  ```bash\n  echo hi``` \x1d(edited)\x1d",
			wantLines: []string{
				"  🮇 \x16bash\x16",
				"  🮇 \x1b[38;5;2mecho\x1b[0m hi",
				"\x1d(edited)\x1d",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := collectProcessedLines(tc.input, opts)
			if !slices.Equal(got, tc.wantLines) {
				t.Errorf("got: %q\nwant: %q", got, tc.wantLines)
			}
		})
	}
}

//nolint:funlen
func TestProcessMessageTextCodeBlockMidLineBackticks(t *testing.T) {
	opts := ProcessMessageOpts{
		CodeBlockPrefix:    "🮇 ",
		SyntaxHighlighting: "terminal256:pygments",
	}

	tests := []struct {
		name      string
		input     string
		wantLines []string
	}{
		{
			name:  "code block containing inline backticks mid-line is not prematurely closed",
			input: "```bash\necho \"```hello```\"\n```",
			wantLines: []string{
				"🮇 \x16bash\x16",
				"🮇 \x1b[38;5;2mecho\x1b[0m \x1b[38;5;124m\"```hello```\"\x1b[0m",
			},
		},
		{
			name:  "code block containing backticks with trailing words is not prematurely closed",
			input: "```markdown\nUse ```code``` here\n```",
			wantLines: []string{
				"🮇 \x16markdown\x16",
				"🮇 Use ``\x1b[38;5;124m`code`\x1b[0m`` here",
			},
		},
		{
			name: "diff code block containing removed/added markdown fences is not prematurely closed",
			input: "```diff\n" +
				"-  ```\n" +
				"-  command=\"rsync\"\n" +
				"-  ```\n" +
				"+```\n" +
				"+echo hi\n" +
				"+```\n" +
				"```",
			wantLines: []string{
				"🮇 \x16diff\x16",
				"🮇 \x1b[38;5;124m-  ```\x1b[0m",
				"🮇 \x1b[38;5;124m-  command=\"rsync\"\x1b[0m",
				"🮇 \x1b[38;5;124m-  ```\x1b[0m",
				"🮇 \x1b[38;5;34m+```\x1b[0m",
				"🮇 \x1b[38;5;34m+echo hi\x1b[0m",
				"🮇 \x1b[38;5;34m+```\x1b[0m",
			},
		},
		{
			name: "four-backtick fence containing triple-backtick lines is not prematurely closed",
			input: "````markdown\n" +
				"```bash\n" +
				"echo hi\n" +
				"```\n" +
				"````",
			wantLines: []string{
				"🮇 \x16markdown\x16",
				"🮇 \x1b[38;5;124m```bash\x1b[0m",
				"🮇 \x1b[38;5;2mecho\x1b[0m hi",
				"🮇 \x1b[38;5;124m```\x1b[0m",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := collectProcessedLines(tc.input, opts)
			if !slices.Equal(got, tc.wantLines) {
				t.Errorf("got: %q\nwant: %q", got, tc.wantLines)
			}
		})
	}
}

//nolint:goconst
func TestFormatActionSuffix(t *testing.T) {
	tests := []struct {
		kind    ActionSuffixKind
		unicode bool
		want    string
	}{
		{SuffixEdited, true, " \x1d(✏️edited)\x1d"},
		{SuffixEdited, false, " \x1d(edited)\x1d"},
		{SuffixPinned, true, " \x1d(📌pinned)\x1d"},
		{SuffixPinned, false, " \x1d(pinned)\x1d"},
		{SuffixUnpinned, true, " \x1d(📌unpinned)\x1d"},
		{SuffixUnpinned, false, " \x1d(unpinned)\x1d"},
		{SuffixUpdated, true, " \x1d(🔄updated)\x1d"},
		{SuffixUpdated, false, " \x1d(updated)\x1d"},
		{SuffixDeleted, true, " \x1d(🗑️deleted)\x1d"},
		{SuffixDeleted, false, " \x1d(deleted)\x1d"},
		{SuffixEncrypted, true, " \x1d(🔒encrypted)\x1d"},
		{SuffixEncrypted, false, " \x1d(encrypted)\x1d"},
		{ActionSuffixKind("unknown"), true, ""},
	}

	for _, tc := range tests {
		if got := FormatActionSuffix(tc.kind, tc.unicode); got != tc.want {
			t.Errorf("FormatActionSuffix(%q, %v) = %q, want %q", tc.kind, tc.unicode, got, tc.want)
		}
	}
}

func TestAppendMessageSuffix(t *testing.T) {
	tests := []struct {
		name   string
		msg    string
		suffix string
		want   string
	}{
		{name: "plain message", msg: "hello\n\n", suffix: " \x1d(📌pinned)\x1d", want: "hello \x1d(📌pinned)\x1d"},
		{name: "empty message", msg: "", suffix: " \x1d(📌pinned)\x1d", want: "\x1d(📌pinned)\x1d"},
		{name: "single-line action", msg: "\x01ACTION waves\x01", suffix: " \x1d(📌pinned)\x1d", want: "\x01ACTION waves \x1d(📌pinned)\x1d\x01"},
		{name: "empty suffix", msg: "hello\r\n", suffix: "", want: "hello"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := AppendMessageSuffix(tc.msg, tc.suffix); got != tc.want {
				t.Errorf("AppendMessageSuffix(%q, %q) = %q, want %q", tc.msg, tc.suffix, got, tc.want)
			}
		})
	}
}

func TestProcessMessageTextQuotedCodeBlock(t *testing.T) {
	opts := ProcessMessageOpts{
		BlockquoteChar:     "\x0310🮇\x0f\u00a0",
		CodeBlockPrefix:    "🮇 ",
		SyntaxHighlighting: "terminal256:pygments",
	}

	input := "https://example.com\n> ```bash\n> echo \"hello\"\n> ``` \x1d(📌pinned)\x1d"
	wantLines := []string{
		"https://example.com",
		"\x0310🮇\x0f\u00a0🮇 \x16bash\x16",
		"\x0310🮇\x0f\u00a0🮇 \x1b[38;5;2mecho\x1b[0m \x1b[38;5;124m\"hello\"\x1b[0m",
		"\x1d(📌pinned)\x1d",
	}

	got := collectProcessedLines(input, opts)
	if !slices.Equal(got, wantLines) {
		t.Errorf("got: %q\nwant: %q", got, wantLines)
	}

	// mm-go-irckit pre-replaces the leading '>' on line 1 with BlockquoteChar before ProcessMessageText.
	preformattedInput := "\x0310🮇\x0f\u00a0 ```bash\n> echo \"hello\"\n> ```"
	wantPreformatted := []string{
		"\x0310🮇\x0f\u00a0🮇 \x16bash\x16",
		"\x0310🮇\x0f\u00a0🮇 \x1b[38;5;2mecho\x1b[0m \x1b[38;5;124m\"hello\"\x1b[0m",
	}

	gotPre := collectProcessedLines(preformattedInput, opts)
	if !slices.Equal(gotPre, wantPreformatted) {
		t.Errorf("preformatted got: %q\nwant: %q", gotPre, wantPreformatted)
	}
}

func TestFormatLastOnline(t *testing.T) {
	now := time.Now().Unix()

	if got := FormatLastOnline(0); got != "" {
		t.Errorf("expected empty string for 0, got %q", got)
	}

	if got := FormatLastOnline(now - 10); got != "Last online just now" {
		t.Errorf("expected 'Last online just now', got %q", got)
	}

	if got := FormatLastOnline(now-10, true); got != "Last activity just now" {
		t.Errorf("expected 'Last activity just now', got %q", got)
	}

	if got := FormatLastOnline(now - 60); got != "Last online 1 min. ago" {
		t.Errorf("expected 'Last online 1 min. ago', got %q", got)
	}

	if got := FormatLastOnline(now - 3600); got != "Last online 1 hr. ago" {
		t.Errorf("expected 'Last online 1 hr. ago', got %q", got)
	}

	if got := FormatLastOnline(now - 86400); got != "Last online 1 day ago" {
		t.Errorf("expected 'Last online 1 day ago', got %q", got)
	}
}

//nolint:goconst
func TestMarkdown2ircHeadings(t *testing.T) {
	codeStart := "\x0f`\x11\x02\x030,14"
	codeEnd := "\x11\x0f`"

	tests := []struct {
		name    string
		input   string
		bq      string
		unicode bool
		want    string
	}{
		{name: "h1 unicode", input: "# Heading 1", unicode: true, want: "═══ \x02Heading 1\x02 ═══"},
		{name: "h2 unicode", input: "## Heading 2", unicode: true, want: "━━ \x02Heading 2\x02 ━━"},
		{name: "h3 unicode", input: "### Heading 3", unicode: true, want: "── Heading 3 ──"},
		{name: "h4 unicode", input: "#### Heading 4", unicode: true, want: "─ Heading 4 ─"},
		{name: "h5 unicode", input: "##### Heading 5", unicode: true, want: "┄ Heading 5 ┄"},
		{name: "h6 unicode", input: "###### Heading 6", unicode: true, want: "· Heading 6 ·"},
		{name: "h1 ascii", input: "# Heading 1", want: "=== \x02Heading 1\x02 ==="},
		{name: "h2 ascii", input: "## Heading 2", want: "== \x02Heading 2\x02 =="},
		{name: "h3 ascii", input: "### Heading 3", want: "-- Heading 3 --"},
		{name: "h4 ascii", input: "#### Heading 4", want: "- Heading 4 -"},
		{name: "h5 ascii", input: "##### Heading 5", want: ".. Heading 5 .."},
		{name: "h6 ascii", input: "###### Heading 6", want: ". Heading 6 ."},
		{name: "seven hashes not heading", input: "####### Not a heading", unicode: true, want: "####### Not a heading"},
		{name: "hashtag not heading", input: "#channel", unicode: true, want: "#channel"},
		{name: "empty heading ignored", input: "#   ", unicode: true, want: "#   "},
		{name: "2 leading spaces not heading", input: "  # module.foo will be created", unicode: true, want: "  # module.foo will be created"},
		{name: "3 leading spaces not heading", input: "   ## Indented", unicode: true, want: "   ## Indented"},
		{name: "4 leading spaces not heading", input: "    # Code indent", unicode: true, want: "    # Code indent"},
		{name: "closing hashes stripped", input: "## Title ##", unicode: true, want: "━━ \x02Title\x02 ━━"},
		{name: "non-space trailing hash kept", input: "## C#", unicode: true, want: "━━ \x02C#\x02 ━━"},
		{name: "bold inside h1 does not double toggle", input: "# **Bold** and *italic*", unicode: true, want: "═══ \x02Bold and \x1ditalic\x1d\x02 ═══"},
		{name: "bold inside h3 renders bold", input: "### **Bold** and *italic*", unicode: true, want: "── \x02Bold\x02 and \x1ditalic\x1d ──"},
		{name: "link inside h1 keeps underline", input: "# See [docs](https://example.com)", unicode: true, want: "═══ \x02See \x1fdocs\x1f\u00a0(https://example.com)\x02 ═══"},
		{name: "inline code in middle of h1", input: "# Use `foo` now", unicode: true, want: "═══ \x02Use " + codeStart + "foo" + codeEnd + "\x02 now\x02 ═══"},
		{name: "inline code at end of h1", input: "# Use `foo`", unicode: true, want: "═══ \x02Use " + codeStart + "foo" + codeEnd + " ═══"},
		{name: "inline code only h1", input: "# `foo`", unicode: true, want: "═══ " + codeStart + "foo" + codeEnd + " ═══"},
		{name: "quoted h1", input: "> # Quoted", bq: "🮇 ", unicode: true, want: "🮇 ═══ \x02Quoted\x02 ═══"},
		{name: "quoted h3", input: "> ### Quoted", bq: "🮇 ", unicode: true, want: "🮇 ── Quoted ──"},
		{name: "pre-replaced quoted heading", input: "🮇 # Quoted", bq: "🮇", unicode: true, want: "🮇 ═══ \x02Quoted\x02 ═══"},
		{name: "heading with trailing edited suffix", input: "# Title \x1d(✏️edited)\x1d", unicode: true, want: "═══ \x02Title\x02 ═══ \x1d(✏️edited)\x1d"},
		{name: "quoted heading with trailing edited suffix", input: "> ## Title \x1d(✏️edited)\x1d", bq: "🮇 ", unicode: true, want: "🮇 ━━ \x02Title\x02 ━━ \x1d(✏️edited)\x1d"},
		{name: "escaped hash not heading", input: `\# Escaped`, unicode: true, want: "# Escaped"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Markdown2irc(tc.input, tc.bq, "", tc.unicode); got != tc.want {
				t.Errorf("Markdown2irc(%q, %q, \"\", %v) = %q, want %q", tc.input, tc.bq, tc.unicode, got, tc.want)
			}
		})
	}
}

//nolint:goconst
func TestMarkdown2ircUnorderedLists(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		bq      string
		unicode bool
		want    string
	}{
		{name: "dash level 0 unicode", input: "- item", unicode: true, want: "• item"},
		{name: "asterisk level 0 unicode", input: "* item", unicode: true, want: "• item"},
		{name: "plus level 0 unicode", input: "+ item", unicode: true, want: "• item"},
		{name: "nested level 1 unicode (2 spaces)", input: "  - nested 1", unicode: true, want: "  ◦ nested 1"},
		{name: "nested level 2 unicode (4 spaces)", input: "    - nested 2", unicode: true, want: "    ▪ nested 2"},
		{name: "nested level 3 unicode cycles (6 spaces)", input: "      - nested 3", unicode: true, want: "      • nested 3"},
		{name: "level 0 ascii", input: "- item", want: "* item"},
		{name: "nested level 1 ascii", input: "  - nested 1", want: "  - nested 1"},
		{name: "nested level 2 ascii", input: "    - nested 2", want: "    + nested 2"},
		{name: "nested level 3 ascii cycles", input: "      - nested 3", want: "      * nested 3"},
		{name: "tab nested level 1", input: "\t- tabbed 1", unicode: true, want: "\t◦ tabbed 1"},
		{name: "tab nested level 2", input: "\t\t- tabbed 2", unicode: true, want: "\t\t▪ tabbed 2"},
		{name: "list item with formatting", input: "* item with *italic* and **bold**", unicode: true, want: "• item with \x1ditalic\x1d and \x02bold\x02"},
		{name: "task list checkbox left untouched", input: "- [ ] todo item", unicode: true, want: "• [ ] todo item"},
		{name: "checked task list left untouched", input: "- [x] done item", unicode: true, want: "• [x] done item"},
		{name: "flag not a list", input: "--verbose", unicode: true, want: "--verbose"},
		{name: "negative number not a list", input: "-42", unicode: true, want: "-42"},
		{name: "plus number not a list", input: "+1", unicode: true, want: "+1"},
		{name: "empty marker not a list", input: "- ", unicode: true, want: "- "},
		{name: "quoted list item", input: "> - quoted", bq: "🮇 ", unicode: true, want: "🮇 • quoted"},
		{name: "quoted nested list item preserves indent", input: ">   - nested", bq: "🮇 ", unicode: true, want: "🮇   ◦ nested"},
		{name: "escaped dash not a list", input: `\- literal`, unicode: true, want: "- literal"},
		{name: "escaped asterisk not a list", input: `\* literal`, unicode: true, want: "* literal"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Markdown2irc(tc.input, tc.bq, "", tc.unicode); got != tc.want {
				t.Errorf("Markdown2irc(%q, %q, \"\", %v) = %q, want %q", tc.input, tc.bq, tc.unicode, got, tc.want)
			}
		})
	}
}

//nolint:goconst
func TestMarkdown2ircHorizontalRules(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		bq      string
		unicode bool
		want    string
	}{
		{name: "three dashes unicode", input: "---", unicode: true, want: horizontalRuleLine},
		{name: "three dashes ascii", input: "---", want: horizontalRuleLineASCII},
		{name: "many dashes", input: "-------", unicode: true, want: horizontalRuleLine},
		{name: "three asterisks", input: "***", unicode: true, want: horizontalRuleLine},
		{name: "three underscores", input: "___", unicode: true, want: horizontalRuleLine},
		{name: "spaced dashes", input: "- - -", unicode: true, want: horizontalRuleLine},
		{name: "spaced asterisks", input: "* * *", unicode: true, want: horizontalRuleLine},
		{name: "spaced underscores", input: "_ _ _", unicode: true, want: horizontalRuleLine},
		{name: "leading and trailing spaces", input: "   ---   ", unicode: true, want: horizontalRuleLine},
		{name: "4 leading spaces not HR", input: "    ---", unicode: true, want: "    ---"},
		{name: "two dashes not HR", input: "--", unicode: true, want: "--"},
		{name: "mixed markers not HR", input: "-*-", unicode: true, want: "-*-"},
		{name: "bold italic not HR", input: "***bold italic***", unicode: true, want: "\x02\x1dbold italic\x1d\x02"},
		{name: "quoted HR", input: "> ---", bq: "🮇 ", unicode: true, want: "🮇 " + horizontalRuleLine},
		{name: "HR with trailing pinned suffix", input: "--- \x1d(📌pinned)\x1d", unicode: true, want: horizontalRuleLine + " \x1d(📌pinned)\x1d"},
		{name: "quoted HR with trailing edited suffix", input: "> --- \x1d(✏️edited)\x1d", bq: "🮇 ", unicode: true, want: "🮇 " + horizontalRuleLine + " \x1d(✏️edited)\x1d"},
		{name: "escaped HR", input: `\---`, unicode: true, want: "---"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Markdown2irc(tc.input, tc.bq, "", tc.unicode); got != tc.want {
				t.Errorf("Markdown2irc(%q, %q, \"\", %v) = %q, want %q", tc.input, tc.bq, tc.unicode, got, tc.want)
			}
		})
	}
}

func TestMarkdown2ircImagesAndLinks(t *testing.T) {
	tests := []struct {
		name, input, want string
	}{
		{"image with alt text", "![diagram](https://example.com/a.png)", "\x1f[image: diagram]\x1f\u00a0(https://example.com/a.png)"},
		{"image with empty alt text", "![](https://example.com/a.png)", "\x1f[image]\x1f\u00a0(https://example.com/a.png)"},
		{"image in sentence", "Look at ![my photo](https://example.com/_dark_/pic.png) please", "Look at \x1f[image: my photo]\x1f\u00a0(https://example.com/_dark_/pic.png) please"},
		{"adjacent images", "![a](https://a.test/1.png)![b](https://a.test/2.png)", "\x1f[image: a]\x1f\u00a0(https://a.test/1.png)\x1f[image: b]\x1f\u00a0(https://a.test/2.png)"},
		{"exclamation and space before regular link", "Hello! [click](https://example.com)", "Hello! \x1fclick\x1f\u00a0(https://example.com)"},
		{"link with bold text and underscores in URL", "[**docs**](https://example.com/_api_/v1)", "\x1f\x02docs\x02\x1f\u00a0(https://example.com/_api_/v1)"},
		{"bold wrapping link bolds label and URL", "**[repo](https://example.com)**", "\x02\x1frepo\x1f\u00a0(https://example.com)\x02"},
		{"italic wrapping link italicizes label and URL", "*[repo](https://example.com)*", "\x1d\x1frepo\x1f\u00a0(https://example.com)\x1d"},
		{"link with balanced parentheses in URL", "[Go](https://en.wikipedia.org/wiki/Go_(programming_language))", "\x1fGo\x1f\u00a0(https://en.wikipedia.org/wiki/Go_(programming_language))"},
		{"escaped bang before link", `\![docs](https://example.com)`, "!\x1fdocs\x1f\u00a0(https://example.com)"},
		{"escaped image", `\!\[alt](https://example.com/a.png)`, "![alt](https://example.com/a.png)"},
		{"redundant exact URL link collapsed", "[https://example.com/a_b](https://example.com/a_b)", "https://example.com/a_b"},
		{"redundant schemeless https URL link collapsed", "[portal.example.com/new/gitops_service](https://portal.example.com/new/gitops_service)", "https://portal.example.com/new/gitops_service"},
		{"redundant mailto link collapsed", "[user@example.com](mailto:user@example.com)", "mailto:user@example.com"},
		{"image with URL as alt is not collapsed", "![https://example.com/a.png](https://example.com/a.png)", "\x1f[image: https://example.com/a.png]\x1f\u00a0(https://example.com/a.png)"},
		{"image inside heading", "# ![icon](https://example.com/i.png) Title", "=== \x02\x1f[image: icon]\x1f\u00a0(https://example.com/i.png) Title\x02 ==="},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Markdown2irc(tc.input, "", ""); got != tc.want {
				t.Errorf("Markdown2irc(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}

	unicodeTests := []struct {
		name, input, want string
	}{
		{"unicode image with alt text", "![diagram](https://example.com/a.png)", "\x1f[🖼️image: diagram]\x1f\u00a0(https://example.com/a.png)"},
		{"unicode image with empty alt text", "![](https://example.com/a.png)", "\x1f[🖼️image]\x1f\u00a0(https://example.com/a.png)"},
		{"unicode image inside heading", "# ![icon](https://example.com/i.png) Title", "═══ \x02\x1f[🖼️image: icon]\x1f\u00a0(https://example.com/i.png) Title\x02 ═══"},
	}

	for _, tc := range unicodeTests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Markdown2irc(tc.input, "", "", true); got != tc.want {
				t.Errorf("Markdown2irc(%q, unicode=true) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

//nolint:funlen,goconst
func TestMarkdownLinkFormatting(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		linkText   string
		linkURL    string
		inlineCode string
		want       string
	}{
		{
			name:     "default underline text and plain URL",
			input:    "[View Source](https://example.com)",
			linkText: "\x1f",
			linkURL:  "",
			want:     "\x1fView Source\x1f\u00a0(https://example.com)",
		},
		{
			name:     "plain text and plain URL when both empty",
			input:    "[View Source](https://example.com)",
			linkText: "",
			linkURL:  "",
			want:     "View Source\u00a0(https://example.com)",
		},
		{
			name:     "color-only text and color-only URL carry color to parens",
			input:    "[View Source](https://example.com)",
			linkText: "\x0312",
			linkURL:  "\x0314",
			want:     "\x0312View Source\x03\u00a0\x0312(\x03\x0314https://example.com\x03\x0312)\x03",
		},
		{
			name:     "underline plus color carries color only to parens",
			input:    "[view source](https://example.com)",
			linkText: "\x1f\x0314",
			linkURL:  "",
			want:     "\x1f\x0314view source\x1f\x03\u00a0\x0314(\x03https://example.com\x0314)\x03",
		},
		{
			name:     "bold plus fg and bg color carries to parens",
			input:    "[docs](https://example.com)",
			linkText: "\x02\x0300,12",
			linkURL:  "\x0314",
			want:     "\x02\x0300,12docs\x02\x03\u00a0\x02\x0300,12(\x02\x03\x0314https://example.com\x03\x02\x0300,12)\x02\x03",
		},
		{
			name:     "hex color carries to parens",
			input:    "[docs](https://example.com)",
			linkText: "\x045d89ef",
			linkURL:  "\x04888888",
			want:     "\x045d89efdocs\x04\u00a0\x045d89ef(\x04\x04888888https://example.com\x04\x045d89ef)\x04",
		},
		{
			name:     "bold text carries bold to parens while URL uses italic",
			input:    "[docs](https://example.com)",
			linkText: "\x02",
			linkURL:  "\x1d",
			want:     "\x02docs\x02\u00a0\x02(\x02\x1dhttps://example.com\x1d\x02)\x02",
		},
		{
			name:     "italic text carries italic to parens",
			input:    "[docs](https://example.com)",
			linkText: "\x1d\x1f",
			linkURL:  "\x0314",
			want:     "\x1d\x1fdocs\x1d\x1f\u00a0\x1d(\x1d\x0314https://example.com\x03\x1d)\x1d",
		},
		{
			name:     "outer bold wraps colored link cleanly",
			input:    "**[View Source](https://example.com)**",
			linkText: "\x0312",
			linkURL:  "\x0314",
			want:     "\x02\x0312View Source\x03\u00a0\x0312(\x03\x0314https://example.com\x03\x0312)\x03\x02",
		},
		{
			name:     "outer italic wraps colored link cleanly",
			input:    "*[View Source](https://example.com)*",
			linkText: "\x0312",
			linkURL:  "\x0314",
			want:     "\x1d\x0312View Source\x03\u00a0\x0312(\x03\x0314https://example.com\x03\x0312)\x03\x1d",
		},
		{
			name:       "inline code inside underlined+colored link consumes trailing \\x1f\\x03",
			input:      "[`repo`](https://example.com) next",
			linkText:   "\x1f\x0314",
			linkURL:    "\x0314",
			inlineCode: "\x02\x030,14",
			want:       "\x1f\x0314\x02\x030,14repo\x11\x0f\u00a0\x0314(\x03\x0314https://example.com\x03\x0314)\x03 next",
		},
		{
			name:     "mIRC color reset before numeric URL inserts bold guard",
			input:    "[router](192.168.1.1)",
			linkText: "\x0312",
			linkURL:  "",
			want:     "\x0312router\x03\u00a0\x0312(\x03\x02\x02192.168.1.1\x0312)\x03",
		},
		{
			name:     "hex color reset before numeric/hex URL inserts bold guard",
			input:    "[router](192.168.1.1)",
			linkText: "\x04112233",
			linkURL:  "",
			want:     "\x04112233router\x04\u00a0\x04112233(\x04\x02\x02192.168.1.1\x04112233)\x04",
		},
		{
			name:     "mIRC color reset before trailing digits inserts bold guard",
			input:    "[v1](https://example.com)123",
			linkText: "\x0312",
			linkURL:  "",
			want:     "\x0312v1\x03\u00a0\x0312(\x03https://example.com\x0312)\x03\x02\x02123",
		},
		{
			name:     "hex color reset before trailing hex chars inserts bold guard",
			input:    "[v1](https://example.com)abcdef",
			linkText: "\x04112233",
			linkURL:  "",
			want:     "\x04112233v1\x04\u00a0\x04112233(\x04https://example.com\x04112233)\x04\x02\x02abcdef",
		},
		{
			name:     "URL-only mIRC color reset before trailing digits inserts bold guard",
			input:    "[v1](https://example.com)123",
			linkText: "",
			linkURL:  "\x0314",
			want:     "v1\u00a0\x0314(https://example.com)\x03\x02\x02123",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := ProcessMessageOpts{
				DisableEmoji:   true,
				InlineCodeChar: tc.inlineCode,
				LinkText:       tc.linkText,
				LinkURL:        tc.linkURL,
			}

			if got := FormatMarkdownAndEmojiWithOpts(tc.input, opts); got != tc.want {
				t.Errorf("FormatMarkdownAndEmojiWithOpts(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

//nolint:goconst
func TestFormatLink(t *testing.T) {
	tests := []struct {
		name     string
		label    string
		url      string
		linkText string
		linkURL  string
		want     string
	}{
		{
			name:     "default underline text and plain URL",
			label:    "[file: report.txt, 12 KBytes]",
			url:      "https://example.com/report.txt",
			linkText: "\x1f",
			linkURL:  "",
			want:     "\x1f[file: report.txt, 12 KBytes]\x1f\u00a0(https://example.com/report.txt)",
		},
		{
			name:     "plain text and plain URL when both empty",
			label:    "[file: report.txt]",
			url:      "https://example.com/report.txt",
			linkText: "",
			linkURL:  "",
			want:     "[file: report.txt]\u00a0(https://example.com/report.txt)",
		},
		{
			name:     "color-only text and color-only URL carry color to parens",
			label:    "[file: report.txt, 12 KBytes]",
			url:      "https://example.com/report.txt",
			linkText: "\x0312",
			linkURL:  "\x0314",
			want:     "\x0312[file: report.txt, 12 KBytes]\x03\u00a0\x0312(\x03\x0314https://example.com/report.txt\x03\x0312)\x03",
		},
		{
			name:     "underline plus color carries color only to parens",
			label:    "[file: report.txt]",
			url:      "https://example.com/report.txt",
			linkText: "\x1f\x0314",
			linkURL:  "",
			want:     "\x1f\x0314[file: report.txt]\x1f\x03\u00a0\x0314(\x03https://example.com/report.txt\x0314)\x03",
		},
		{
			name:     "bold plus fg and bg color carries to parens",
			label:    "[file: report.txt]",
			url:      "https://example.com/report.txt",
			linkText: "\x02\x0300,12",
			linkURL:  "\x0314",
			want:     "\x02\x0300,12[file: report.txt]\x02\x03\u00a0\x02\x0300,12(\x02\x03\x0314https://example.com/report.txt\x03\x02\x0300,12)\x02\x03",
		},
		{
			name:     "hex color carries to parens",
			label:    "[file: report.txt]",
			url:      "https://example.com/report.txt",
			linkText: "\x045d89ef",
			linkURL:  "\x04888888",
			want:     "\x045d89ef[file: report.txt]\x04\u00a0\x045d89ef(\x04\x04888888https://example.com/report.txt\x04\x045d89ef)\x04",
		},
		{
			name:     "mIRC color reset before numeric URL inserts bold guard",
			label:    "[file: router.cfg]",
			url:      "192.168.1.1/router.cfg",
			linkText: "\x0312",
			linkURL:  "",
			want:     "\x0312[file: router.cfg]\x03\u00a0\x0312(\x03\x02\x02192.168.1.1/router.cfg\x0312)\x03",
		},
		{
			name:     "hex color reset before hex URL inserts bold guard",
			label:    "[file: dump.bin]",
			url:      "abcdef.example/dump.bin",
			linkText: "\x04112233",
			linkURL:  "",
			want:     "\x04112233[file: dump.bin]\x04\u00a0\x04112233(\x04\x02\x02abcdef.example/dump.bin\x04112233)\x04",
		},
		{
			name:     "URL-only color wraps parens and URL",
			label:    "[file: report.txt]",
			url:      "https://example.com/report.txt",
			linkText: "",
			linkURL:  "\x0314",
			want:     "[file: report.txt]\u00a0\x0314(https://example.com/report.txt)\x03",
		},
		{
			name:     "empty URL formats label only",
			label:    "[file: report.txt, 12 KBytes]",
			url:      "",
			linkText: "\x1f",
			linkURL:  "\x0314",
			want:     "\x1f[file: report.txt, 12 KBytes]\x1f",
		},
		{
			name:     "empty URL with empty linkText returns plain label",
			label:    "[file: report.txt]",
			url:      "",
			linkText: "",
			linkURL:  "",
			want:     "[file: report.txt]",
		},
		{
			name:     "empty label formats URL only",
			label:    "",
			url:      "https://example.com/report.txt",
			linkText: "\x1f",
			linkURL:  "\x0314",
			want:     "\x0314https://example.com/report.txt\x03",
		},
		{
			name:     "empty label with empty linkURL returns plain URL",
			label:    "",
			url:      "https://example.com/report.txt",
			linkText: "\x1f",
			linkURL:  "",
			want:     "https://example.com/report.txt",
		},
		{
			name:     "both empty returns empty string",
			label:    "",
			url:      "",
			linkText: "\x1f",
			linkURL:  "\x0314",
			want:     "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatLink(tc.label, tc.url, tc.linkText, tc.linkURL); got != tc.want {
				t.Errorf("FormatLink(%q, %q, %q, %q) = %q, want %q", tc.label, tc.url, tc.linkText, tc.linkURL, got, tc.want)
			}
		})
	}
}

func TestNormalizeMimeTypeAndFormatFileLabel(t *testing.T) {
	mimeTests := []struct {
		raw, want string
	}{
		{"", ""},
		{"   ", ""},
		{"image/png", "image/png"},
		{"IMAGE/JPEG; charset=binary", "image/jpeg"},
		{"TEXT/PLAIN; charset=utf-8", "text/plain"},
		{"audio/ogg; codecs=opus", "audio/ogg"},
		{"text/plain; charset=utf-8", "text/plain"},
		{"pdf", "application/pdf"},
		{"PNG", "image/png"},
		{".png", "image/png"},
		{"UNKNOWNEXT12345", "unknownext12345"},
		{"unknownext12345", "unknownext12345"},
		{"; charset=utf-8", ""},
	}

	for _, tc := range mimeTests {
		if got := NormalizeMimeType(tc.raw); got != tc.want {
			t.Errorf("NormalizeMimeType(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	labelTests := []struct {
		name       string
		kind       string
		emoji      string
		fileName   string
		mimeType   string
		size       int64
		useUnicode bool
		want       string
	}{
		{"file name mime size ascii", "file", "📥", "MMh6kVFu.png", "image/png", 43 * 1024, false, "[file: MMh6kVFu.png, image/png, 43 KBytes]"},
		{"file name mime size unicode", "file", "📥", "MMh6kVFu.png", "image/png", 43 * 1024, true, "[📥file: MMh6kVFu.png, image/png, 43 KBytes]"},
		{"file name size no mime", "file", "📥", "report.txt", "", 12 * 1024, false, "[file: report.txt, 12 KBytes]"},
		{"file name mime unknown size", "file", "📥", "notes.md", "text/markdown", 0, true, "[📥file: notes.md, text/markdown]"},
		{"file sub-1KB rounds up to 1 KBytes", "file", "📥", "tiny.bin", "", 512, false, "[file: tiny.bin, 1 KBytes]"},
		{"file unnamed with mime and size", "file", "📥", "", "image/png", 4096, true, "[📥file: image/png, 4 KBytes]"},
		{"file unnamed with size only", "file", "📥", "", "", 4096, false, "[file: 4 KBytes]"},
		{"file completely empty", "file", "📥", "", "", 0, true, "[📥file]"},
		{"attachment inline photo without filename", "attachment", "📎", "", "image/jpeg", 72 * 1024, false, "[attachment: image/jpeg, 72 KBytes]"},
		{"attachment inline photo unicode", "attachment", "📎", "", "image/jpeg", 72 * 1024, true, "[📎attachment: image/jpeg, 72 KBytes]"},
		{"attachment document with filename", "attachment", "📎", "report.pdf", "application/pdf", 4096, true, "[📎attachment: report.pdf, application/pdf, 4 KBytes]"},
		{"attachment voice note strips params", "attachment", "📎", "", "audio/ogg; codecs=opus", 18 * 1024, true, "[📎attachment: audio/ogg, 18 KBytes]"},
		{"attachment empty metadata", "attachment", "📎", "", "", 0, true, "[📎attachment]"},
	}

	for _, tc := range labelTests {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatFileLabel(tc.kind, tc.emoji, tc.fileName, tc.mimeType, tc.size, tc.useUnicode); got != tc.want {
				t.Errorf("FormatFileLabel() = %q, want %q", got, tc.want)
			}
		})
	}

	dimTests := []struct {
		name       string
		kind       string
		emoji      string
		fileName   string
		mimeType   string
		width      int
		height     int
		size       int64
		useUnicode bool
		want       string
	}{
		{"image name mime dims size unicode", "file", "📥", "PXL_20261226.jpg", "IMAGE/JPEG", 1536, 2040, 2287 * 1024, true, "[📥file: PXL_20261226.jpg, image/jpeg, 1536×2040, 2287 KBytes]"},
		{"image name mime dims size ascii", "file", "📥", "PXL_20261226.jpg", "image/jpeg", 1536, 2040, 2287 * 1024, false, "[file: PXL_20261226.jpg, image/jpeg, 1536x2040, 2287 KBytes]"},
		{"unnamed photo with dims unicode", "file", "📥", "", "image/jpeg", 1542, 2048, 252 * 1024, true, "[📥file: image/jpeg, 1542×2048, 252 KBytes]"},
		{"attachment with dims unicode", "attachment", "📎", "", "image/jpeg", 1204, 1600, 131 * 1024, true, "[📎attachment: image/jpeg, 1204×1600, 131 KBytes]"},
		{"video dims no size", "file", "📥", "clip.mp4", "video/mp4", 1920, 1080, 0, false, "[file: clip.mp4, video/mp4, 1920x1080]"},
		{"dims only", "file", "📥", "", "", 800, 600, 0, true, "[📥file: 800×600]"},
		{"partial zero dims omitted", "file", "📥", "doc.pdf", "application/pdf", 800, 0, 4096, true, "[📥file: doc.pdf, application/pdf, 4 KBytes]"},
		{"negative dims omitted", "file", "📥", "doc.pdf", "application/pdf", -1, 600, 4096, false, "[file: doc.pdf, application/pdf, 4 KBytes]"},
	}

	for _, tc := range dimTests {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatFileLabelWithDimensions(tc.kind, tc.emoji, tc.fileName, tc.mimeType, tc.width, tc.height, tc.size, tc.useUnicode); got != tc.want {
				t.Errorf("FormatFileLabelWithDimensions() = %q, want %q", got, tc.want)
			}
		})
	}

	if got := FormatDimensions(1536, 2040, true); got != "1536×2040" {
		t.Errorf("FormatDimensions(unicode) = %q, want 1536×2040", got)
	}

	if got := FormatDimensions(1536, 2040, false); got != "1536x2040" {
		t.Errorf("FormatDimensions(ascii) = %q, want 1536x2040", got)
	}

	if got := FormatDimensions(0, 2040, true); got != "" {
		t.Errorf("FormatDimensions(0, 2040) = %q, want empty", got)
	}
}

func TestMarkdown2ircInlineCodeAndEscapes(t *testing.T) {
	codeStart, codeEnd := "\x0f`\x11\x02\x030,14", "\x11\x0f`"

	tests := []struct {
		name, input, inlineCode, want string
	}{
		{"bold inside inline code stays literal", "`**bold**`", "", codeStart + "**bold**" + codeEnd},
		{"italic and strike inside inline code stay literal", "`_italic_ and ~~strike~~`", "", codeStart + "_italic_ and ~~strike~~" + codeEnd},
		{"link and image inside inline code stay literal", "`[link](https://example.com)` and `![img](https://example.com/a.png)`", "", codeStart + "[link](https://example.com)" + codeEnd + " and " + codeStart + "![img](https://example.com/a.png)" + codeEnd},
		{"backslashes inside inline code stay literal", "`\\*foo\\*`", "", codeStart + `\*foo\*` + codeEnd},
		{"double backtick span containing single backtick", "``use `**bold**` here``", "", codeStart + "use `**bold**` here" + codeEnd},
		{"double backtick span with single space padding", "`` ` ``", "", codeStart + "`" + codeEnd},
		{"unclosed backtick does not suppress emphasis", "`unclosed **bold**", "", "`unclosed \x02bold\x02"},
		{"emphasis wrapping inline code", "**bold `code` bold**", "", "\x02bold " + codeStart + "code" + codeEnd + "\x02 bold\x02"},
		{"bold ending with inline code does not leak bold", "**bold `code`**", "", "\x02bold " + codeStart + "code" + codeEnd},
		{"italic wrapping inline code", "*italic `code` italic*", "", "\x1ditalic " + codeStart + "code" + codeEnd + "\x1d italic\x1d"},
		{"italic ending with inline code does not leak italic", "*italic `code`*", "", "\x1ditalic " + codeStart + "code" + codeEnd},
		{"strikethrough wrapping inline code", "~~strike `code` strike~~", "", "\x1estrike " + codeStart + "code" + codeEnd + "\x1e strike\x1e"},
		{"strikethrough ending with inline code does not leak strike", "~~strike `code`~~", "", "\x1estrike " + codeStart + "code" + codeEnd},
		{"inline code as link label does not leak underline", "[`repo`](https://example.com) next", "\x02\x030,14", "\x1f\x02\x030,14repo\x11\x0f\u00a0(https://example.com) next"},
		{"inline code inside link label keeps underline balanced", "[see `foo` docs](https://example.com)", "", "\x1fsee " + codeStart + "foo" + codeEnd + "\x1f docs\x1f\u00a0(https://example.com)"},
		{"bold wrapping inline-code link stays balanced without double-bold", "**[`repo`](https://example.com)**", "\x02\x030,14", "\x02\x1f\x030,14repo\x11\x0f\x02\u00a0(https://example.com)\x02"},
		{"bold wrapping custom bold inline code avoids double-bold", "**bold `code` bold**", "\x02\x030,14", "\x02bold \x030,14code\x11\x0f\x02 bold\x02"},
		{"custom inline code without backtick", "`**bold**`", "\x11", "\x11**bold**\x11\x0f"},
		{"escaped italics", `\*not italic\*`, "", "*not italic*"},
		{"escaped bold", `\*\*not bold\*\*`, "", "**not bold**"},
		{"escaped underscores", `\_not italic\_`, "", "_not italic_"},
		{"escaped strikethrough", `\~\~not strike\~\~`, "", "~~not strike~~"},
		{"escaped backticks", "\\`not code\\`", "", "`not code`"},
		{"escaped link", `\[not link](https://example.com)`, "", "[not link](https://example.com)"},
		{"escaped blockquote", `\> not quote`, "", "> not quote"},
		{"escaped backslash before emphasis", `\\*italic*`, "", "\\\x1ditalic\x1d"},
		{"escaped stars inside bold", `**bold \*star\* bold**`, "", "\x02bold *star* bold\x02"},
		{"non-punctuation backslash preserved", `C:\Users\alice\file.txt`, "", `C:\Users\alice\file.txt`},
		{"trailing backslash preserved", `hello\`, "", `hello\`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Markdown2irc(tc.input, "", tc.inlineCode); got != tc.want {
				t.Errorf("Markdown2irc(%q, \"\", %q) = %q, want %q", tc.input, tc.inlineCode, got, tc.want)
			}
		})
	}
}

//nolint:funlen,goconst
func TestProcessMessageTextTables(t *testing.T) {
	codeStart := "\x0f`\x11\x02\x030,14"
	codeEnd := "\x11\x0f`"

	tests := []struct {
		name      string
		opts      ProcessMessageOpts
		input     string
		wantLines []string
	}{
		{
			name: "aligned table with left right center (unicode)",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: true},
			input: "| Name | Score | Status |\n" +
				"| :--- | ---: | :---: |\n" +
				"| Alice | 100 | OK |\n" +
				"| Bob | 9 | Pass |",
			wantLines: []string{
				"┌───────┬───────┬────────┐",
				"│ \x02Name\x02  │ \x02Score\x02 │ \x02Status\x02 │",
				"├───────┼───────┼────────┤",
				"│ Alice │   100 │   OK   │",
				"│ Bob   │     9 │  Pass  │",
				"└───────┴───────┴────────┘",
			},
		},
		{
			name: "aligned table with left right center (ascii)",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: false},
			input: "| Name | Score | Status |\n" +
				"| :--- | ---: | :---: |\n" +
				"| Alice | 100 | OK |\n" +
				"| Bob | 9 | Pass |",
			wantLines: []string{
				"+-------+-------+--------+",
				"| \x02Name\x02  | \x02Score\x02 | \x02Status\x02 |",
				"+-------+-------+--------+",
				"| Alice |   100 |   OK   |",
				"| Bob   |     9 |  Pass  |",
				"+-------+-------+--------+",
			},
		},
		{
			name: "table without outer pipes",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: true},
			input: "Col1 | Col2\n" +
				"--- | ---\n" +
				"a | b",
			wantLines: []string{
				"┌──────┬──────┐",
				"│ \x02Col1\x02 │ \x02Col2\x02 │",
				"├──────┼──────┤",
				"│ a    │ b    │",
				"└──────┴──────┘",
			},
		},
		{
			name: "table with inline markdown, inline code pipe, and escaped pipe",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: true},
			input: "| **Col** | Code | Escaped |\n" +
				"| --- | --- | --- |\n" +
				"| *val* | `a | b` | x \\| y |\n" +
				"| `**no**` | foo \\\\| bar |",
			wantLines: []string{
				"┌──────────┬─────────┬─────────┐",
				"│ \x02Col\x02      │ \x02Code\x02    │ \x02Escaped\x02 │",
				"├──────────┼─────────┼─────────┤",
				"│ \x1dval\x1d      │ " + codeStart + "a | b" + codeEnd + " │ x | y   │",
				"│ " + codeStart + "**no**" + codeEnd + " │ foo \\   │ bar     │",
				"└──────────┴─────────┴─────────┘",
			},
		},
		{
			name: "header-only table without body rows",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: true},
			input: "| A | B |\n" +
				"| - | - |",
			wantLines: []string{
				"┌───┬───┐",
				"│ \x02A\x02 │ \x02B\x02 │",
				"└───┴───┘",
			},
		},
		{
			name: "short body row padded to header column count",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: true},
			input: "| A | B | C |\n" +
				"| - | - | - |\n" +
				"| 1 |",
			wantLines: []string{
				"┌───┬───┬───┐",
				"│ \x02A\x02 │ \x02B\x02 │ \x02C\x02 │",
				"├───┼───┼───┤",
				"│ 1 │   │   │",
				"└───┴───┴───┘",
			},
		},
		{
			name: "non-table pipe lines are emitted normally",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: true},
			input: "echo foo | grep bar\n" +
				"just normal text",
			wantLines: []string{
				"echo foo | grep bar",
				"just normal text",
			},
		},
		{
			name: "table not confused with blockquote when BlockquoteChar is pipe",
			opts: ProcessMessageOpts{DisableEmoji: true, BlockquoteChar: "|"},
			input: "| K | V |\n" +
				"| - | - |\n" +
				"| a | b |",
			wantLines: []string{
				"+---+---+",
				"| \x02K\x02 | \x02V\x02 |",
				"+---+---+",
				"| a | b |",
				"+---+---+",
			},
		},
		{
			name: "quoted table preserves blockquote prefix",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: true, BlockquoteChar: "\x0310🮇\x0f\u00a0"},
			input: "> | A | B |\n" +
				"> | - | - |\n" +
				"> | 1 | 2 |",
			wantLines: []string{
				"\x0310🮇\x0f\u00a0┌───┬───┐",
				"\x0310🮇\x0f\u00a0│ \x02A\x02 │ \x02B\x02 │",
				"\x0310🮇\x0f\u00a0├───┼───┤",
				"\x0310🮇\x0f\u00a0│ 1 │ 2 │",
				"\x0310🮇\x0f\u00a0└───┴───┘",
			},
		},
		{
			name: "table with trailing edited suffix",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: true},
			input: "| A | B |\n" +
				"| - | - |\n" +
				"| 1 | 2 | \x1d(✏️edited)\x1d",
			wantLines: []string{
				"┌───┬───┐",
				"│ \x02A\x02 │ \x02B\x02 │",
				"├───┼───┤",
				"│ 1 │ 2 │",
				"└───┴───┘",
				"\x1d(✏️edited)\x1d",
			},
		},
		{
			name: "table with trailing reply suffix",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: true},
			input: "| A | B |\n" +
				"| - | - |\n" +
				"| 1 | 2 | (re @user: hello)",
			wantLines: []string{
				"┌───┬───┐",
				"│ \x02A\x02 │ \x02B\x02 │",
				"├───┼───┤",
				"│ 1 │ 2 │",
				"└───┴───┘",
				"(re @user: hello)",
			},
		},
		{
			name: "table with colored reply suffix",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: true},
			input: "| A | B |\n" +
				"| - | - |\n" +
				"| 1 | 2 | \x0314(re @user: hello)\x03",
			wantLines: []string{
				"┌───┬───┐",
				"│ \x02A\x02 │ \x02B\x02 │",
				"├───┼───┤",
				"│ 1 │ 2 │",
				"└───┴───┘",
				"\x0314(re @user: hello)\x03",
			},
		},
		{
			name: "table with colored reply and edited suffixes",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: true},
			input: "| A | B |\n" +
				"| - | - |\n" +
				"| 1 | 2 | \x0314(re @user: hello)\x03 \x1d(edited)\x1d",
			wantLines: []string{
				"┌───┬───┐",
				"│ \x02A\x02 │ \x02B\x02 │",
				"├───┼───┤",
				"│ 1 │ 2 │",
				"└───┴───┘",
				"\x0314(re @user: hello)\x03 \x1d(edited)\x1d",
			},
		},
		{
			name: "table with colored unknown-sender reply suffix and end marker",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: true},
			input: "| A | B |\n" +
				"| - | - |\n" +
				"| 1 | 2 | " + ReplyContextStartMarker + "\x0314(re: hello)\x03" + ReplyContextEndMarker,
			wantLines: []string{
				"┌───┬───┐",
				"│ \x02A\x02 │ \x02B\x02 │",
				"├───┼───┤",
				"│ 1 │ 2 │",
				"└───┴───┘",
				ReplyContextStartMarker + "\x0314(re: hello)\x03" + ReplyContextEndMarker,
			},
		},
		{
			name: "table with custom replied highlight colored suffix",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: true},
			input: "| A | B |\n" +
				"| - | - |\n" +
				"| 1 | 2 | \x0314(re replied, @user: hello)\x03" + ReplyContextEndMarker,
			wantLines: []string{
				"┌───┬───┐",
				"│ \x02A\x02 │ \x02B\x02 │",
				"├───┼───┤",
				"│ 1 │ 2 │",
				"└───┴───┘",
				"\x0314(re replied, @user: hello)\x03" + ReplyContextEndMarker,
			},
		},
		{
			name: "pipe-less table cell starting with (re is not stripped as reply suffix",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: true},
			input: "Topic | Note\n" +
				"--- | ---\n" +
				"Build | (re testing)",
			wantLines: []string{
				"┌───────┬──────────────┐",
				"│ \x02Topic\x02 │ \x02Note\x02         │",
				"├───────┼──────────────┤",
				"│ Build │ (re testing) │",
				"└───────┴──────────────┘",
			},
		},
		{
			name: "table surrounded by text and heading",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: true, PreserveNewLines: "max-one"},
			input: "# Report\n\n" +
				"| Item | Qty |\n" +
				"| --- | --: |\n" +
				"| Apples | 12 |\n\n" +
				"---",
			wantLines: []string{
				"═══ \x02Report\x02 ═══",
				"",
				"┌────────┬─────┐",
				"│ \x02Item\x02   │ \x02Qty\x02 │",
				"├────────┼─────┤",
				"│ Apples │  12 │",
				"└────────┴─────┘",
				"",
				horizontalRuleLine,
			},
		},
		{
			name: "escaped backticks inside table cells do not swallow column separator",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: true},
			input: "| A | B |\n" +
				"| - | - |\n" +
				"| \\`a | b\\` |",
			wantLines: []string{
				"┌────┬────┐",
				"│ \x02A\x02  │ \x02B\x02  │",
				"├────┼────┤",
				"│ `a │ b` │",
				"└────┴────┘",
			},
		},
		{
			name: "table surrounded by text and heading (ascii)",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: false, PreserveNewLines: "max-one"},
			input: "# Report\n\n" +
				"| Item | Qty |\n" +
				"| --- | --: |\n" +
				"| Apples | 12 |\n\n" +
				"---",
			wantLines: []string{
				"=== \x02Report\x02 ===",
				"",
				"+--------+-----+",
				"| \x02Item\x02   | \x02Qty\x02 |",
				"+--------+-----+",
				"| Apples |  12 |",
				"+--------+-----+",
				"",
				horizontalRuleLineASCII,
			},
		},
		{
			name: "unicode image inside table preserves column alignment",
			opts: ProcessMessageOpts{DisableEmoji: true, Unicode: true, LinkText: "\x1f"},
			input: "| Kind | Link |\n" +
				"| --- | --- |\n" +
				"| Logo | ![a](https://ex.io) |",
			wantLines: []string{
				"┌──────┬──────────────────────────────┐",
				"│ \x02Kind\x02 │ \x02Link\x02                         │",
				"├──────┼──────────────────────────────┤",
				"│ Logo │ \x1f[🖼️image: a]\x1f\u00a0(https://ex.io) │",
				"└──────┴──────────────────────────────┘",
			},
		},
		{
			name: "disable markdown bypasses table parsing",
			opts: ProcessMessageOpts{DisableMarkdown: true, DisableEmoji: true},
			input: "| A | B |\n" +
				"| - | - |\n" +
				"| 1 | 2 |",
			wantLines: []string{
				"| A | B |",
				"| - | - |",
				"| 1 | 2 |",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := collectProcessedLines(tc.input, tc.opts)
			if !slices.Equal(got, tc.wantLines) {
				t.Errorf("got:\n%q\nwant:\n%q", got, tc.wantLines)
			}
		})
	}
}

//nolint:funlen,goconst
func TestASCIIGridTablesInCodeBlocks(t *testing.T) {
	unicodeOpts := ProcessMessageOpts{DisableEmoji: true, Unicode: true, CodeBlockPrefix: "🮇 "}

	tests := []struct {
		name      string
		opts      ProcessMessageOpts
		input     string
		wantLines []string
	}{
		{
			name:  "untagged grid table with bold header and inner pipe",
			opts:  unicodeOpts,
			input: "```\n$ oslb list\n+-----+--------+\n| cmd | status |\n+-----+--------+\n| a|b | ALLOC  |\n+-----+--------+\n```",
			wantLines: []string{
				"🮇 $ oslb list",
				"🮇 ┌─────┬────────┐",
				"🮇 │ \x02cmd\x02 │ \x02status\x02 │",
				"🮇 ├─────┼────────┤",
				"🮇 │ a|b │ ALLOC  │",
				"🮇 └─────┴────────┘",
			},
		},
		{
			name:  "double-line header separator and bash tag",
			opts:  unicodeOpts,
			input: "```bash\n+---+---+\n| a | b |\n+===+===+\n| 1 | 2 |\n+---+---+\n```",
			wantLines: []string{
				"🮇 \x16bash\x16",
				"🮇 ┌───┬───┐",
				"🮇 │ \x02a\x02 │ \x02b\x02 │",
				"🮇 ╞═══╪═══╡",
				"🮇 │ 1 │ 2 │",
				"🮇 └───┴───┘",
			},
		},
		{
			name:  "single-row box does not bold",
			opts:  unicodeOpts,
			input: "```\n+-------+\n| hello |\n+-------+\n```",
			wantLines: []string{
				"🮇 ┌───────┐",
				"🮇 │ hello │",
				"🮇 └───────┘",
			},
		},
		{
			name:  "unicode false leaves ASCII table unchanged",
			opts:  ProcessMessageOpts{DisableEmoji: true, Unicode: false, CodeBlockPrefix: "| "},
			input: "```\n+---+---+\n| a | b |\n+---+---+\n| 1 | 2 |\n+---+---+\n```",
			wantLines: []string{
				"| +---+---+",
				"| | a | b |",
				"| +---+---+",
				"| | 1 | 2 |",
				"| +---+---+",
			},
		},
		{
			name:  "diff-tagged code block is not converted",
			opts:  unicodeOpts,
			input: "```diff\n+---+---+\n| a | b |\n+---+---+\n```",
			wantLines: []string{
				"🮇 \x16diff\x16",
				"🮇 +---+---+",
				"🮇 | a | b |",
				"🮇 +---+---+",
			},
		},
		{
			name: "titled top border (patronictl style) preserves hyphens in title",
			opts: unicodeOpts,
			input: "```\n" +
				"#### postgresql16/0 ####\n" +
				"+ Cluster: my-pg16 (7711459873796606614) -------+-----------+----+-----------+\n" +
				"| Member         | Host          | Role         | State     | TL | Lag in MB |\n" +
				"+----------------+---------------+--------------+-----------+----+-----------+\n" +
				"| postgresql16-0 | 10.141.38.134 | Sync Standby | streaming | 20 |         0 |\n" +
				"| postgresql16-1 | 10.141.38.85  | Leader       | running   | 20 |           |\n" +
				"+----------------+---------------+--------------+-----------+----+-----------+\n" +
				"Connection to 10.141.38.134 closed.\n" +
				"```",
			wantLines: []string{
				"🮇 #### postgresql16/0 ####",
				"🮇 ┌ Cluster: my-pg16 (7711459873796606614) ───────┬───────────┬────┬───────────┐",
				"🮇 │ \x02Member\x02         │ \x02Host\x02          │ \x02Role\x02         │ \x02State\x02     │ \x02TL\x02 │ \x02Lag in MB\x02 │",
				"🮇 ├────────────────┼───────────────┼──────────────┼───────────┼────┼───────────┤",
				"🮇 │ postgresql16-0 │ 10.141.38.134 │ Sync Standby │ streaming │ 20 │         0 │",
				"🮇 │ postgresql16-1 │ 10.141.38.85  │ Leader       │ running   │ 20 │           │",
				"🮇 └────────────────┴───────────────┴──────────────┴───────────┴────┴───────────┘",
				"🮇 Connection to 10.141.38.134 closed.",
			},
		},
		{
			name:  "single-row titled box does not bold",
			opts:  unicodeOpts,
			input: "```\n+-- Title --+\n| a   | b   |\n+-----+-----+\n```",
			wantLines: []string{
				"🮇 ┌── Title ──┐",
				"🮇 │ a   │ b   │",
				"🮇 └─────┴─────┘",
			},
		},
		{
			name: "titled top border preserves literal plus signs aligned with column boundaries",
			opts: unicodeOpts,
			input: "```\n" +
				"+ C++ --------+\n" +
				"| k| val      |\n" +
				"+--+----------+\n" +
				"| 1| ok       |\n" +
				"+--+----------+\n" +
				"```",
			wantLines: []string{
				"🮇 ┌ C++ ────────┐",
				"🮇 │ \x02k\x02│ \x02val\x02      │",
				"🮇 ├──┼──────────┤",
				"🮇 │ 1│ ok       │",
				"🮇 └──┴──────────┘",
			},
		},
		{
			name: "titled top border preserves space-padded plus inside title while converting border junction",
			opts: unicodeOpts,
			input: "```\n" +
				"+ A + B ---+---+\n" +
				"| x | y    | z |\n" +
				"+---+------+---+\n" +
				"| 1 | 2    | 3 |\n" +
				"+---+------+---+\n" +
				"```",
			wantLines: []string{
				"🮇 ┌ A + B ───┬───┐",
				"🮇 │ \x02x\x02 │ \x02y\x02    │ \x02z\x02 │",
				"🮇 ├───┼──────┼───┤",
				"🮇 │ 1 │ 2    │ 3 │",
				"🮇 └───┴──────┴───┘",
			},
		},
		{
			name: "titled top border measures multi-rune emoji sequences as complete substrings",
			opts: unicodeOpts,
			input: "```\n" +
				"+-- 🇺🇸 ---+\n" +
				"| a  | b  |\n" +
				"+----+----+\n" +
				"| 1  | 2  |\n" +
				"+----+----+\n" +
				"```",
			wantLines: []string{
				"🮇 ┌── 🇺🇸 ───┐",
				"🮇 │ \x02a\x02  │ \x02b\x02  │",
				"🮇 ├────┼────┤",
				"🮇 │ 1  │ 2  │",
				"🮇 └────┴────┘",
			},
		},
		{
			name: "unrecognized chroma lexer info string still formats ASCII grid table",
			opts: unicodeOpts,
			input: "```bashopenstack port list\n" +
				"+----+--------+\n" +
				"| ID | Status |\n" +
				"+----+--------+\n" +
				"| 1  | ACTIVE |\n" +
				"+----+--------+\n" +
				"```",
			wantLines: []string{
				"🮇 \x16bashopenstack port list\x16",
				"🮇 ┌────┬────────┐",
				"🮇 │ \x02ID\x02 │ \x02Status\x02 │",
				"🮇 ├────┼────────┤",
				"🮇 │ 1  │ ACTIVE │",
				"🮇 └────┴────────┘",
			},
		},
		{
			name: "recognized non-table chroma lexer leaves ASCII grid table unchanged",
			opts: unicodeOpts,
			input: "```python\n" +
				"+---+---+\n" +
				"| a | b |\n" +
				"+---+---+\n" +
				"```",
			wantLines: []string{
				"🮇 \x16python\x16",
				"🮇 +---+---+",
				"🮇 | a | b |",
				"🮇 +---+---+",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := collectProcessedLines(tc.input, tc.opts)
			if !slices.Equal(got, tc.wantLines) {
				t.Errorf("got:\n%q\nwant:\n%q", got, tc.wantLines)
			}
		})
	}
}

func TestFormatAndShortenSummaryMultiline(t *testing.T) {
	codeStart, codeEnd := "\x0f`\x11\x02\x030,14", "\x11\x0f`"

	tests := []struct {
		name  string
		opts  SummaryOpts
		input string
		want  string
	}{
		{
			name:  "heading on line 1 does not bleed into body (unicode)",
			opts:  SummaryOpts{DisableEmoji: true, Unicode: true},
			input: "# Title\nBody text",
			want:  "═══ \x02Title\x02 ═══ Body text",
		},
		{
			name:  "heading on line 1 does not bleed into body (ascii)",
			opts:  SummaryOpts{DisableEmoji: true, Unicode: false},
			input: "# Title\nBody text",
			want:  "=== \x02Title\x02 === Body text",
		},
		{
			name:  "multiline list formatted per line (unicode)",
			opts:  SummaryOpts{DisableEmoji: true, Unicode: true},
			input: "- first\n- second",
			want:  "• first • second",
		},
		{
			name:  "multiline list formatted per line (ascii)",
			opts:  SummaryOpts{DisableEmoji: true, Unicode: false},
			input: "- first\n- second",
			want:  "* first * second",
		},
		{
			name:  "fenced code block rendered as inline code",
			opts:  SummaryOpts{DisableEmoji: true, Unicode: true},
			input: "Check:\n```go\nfmt.Println(1)\n```",
			want:  "Check: " + codeStart + "go fmt.Println(1)" + codeEnd,
		},
		{
			name:  "four-backtick fenced code block containing triple backticks",
			opts:  SummaryOpts{DisableEmoji: true, Unicode: true},
			input: "Check:\n````md\n```\ncode\n```\n````",
			want:  "Check: " + codeStart + "md ``` code ```" + codeEnd,
		},
		{
			name:  "disable markdown preserves raw text with spaces",
			opts:  SummaryOpts{DisableMarkdown: true, DisableEmoji: true},
			input: "# Title\n**raw**",
			want:  "# Title **raw**",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatAndShortenSummary(tc.input, tc.opts); got != tc.want {
				t.Errorf("FormatAndShortenSummary(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestParseCodeFenceOpenRejectsInlineBackticks(t *testing.T) {
	if _, _, ok := parseCodeFenceOpen("```inline```"); ok {
		t.Fatal("expected single-line triple-backtick span not to open a fenced code block")
	}

	if _, _, ok := parseCodeFenceOpen("````inline````"); ok {
		t.Fatal("expected single-line four-backtick span not to open a fenced code block")
	}

	marker, lang, ok := parseCodeFenceOpen("```go")
	if !ok || marker != "```" || lang != "go" {
		t.Fatalf("parseCodeFenceOpen(\"```go\") = (%q, %q, %v), want (\"```\", \"go\", true)", marker, lang, ok)
	}
}

//nolint:funlen
func TestIrc2Markdown(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "plain text unchanged",
			input: "hello world",
			want:  "hello world",
		},
		{
			name:  "single emphasis styles",
			input: "\x02bold\x02 \x1ditalic\x1d \x1estrike\x1e \x11mono\x11",
			want:  "**bold** _italic_ ~~strike~~ `mono`",
		},
		{
			name:  "nested emphasis closed in LIFO order",
			input: "\x02\x1dbold italic\x1d\x02",
			want:  "**_bold italic_**",
		},
		{
			name:  "reset closes nested emphasis in LIFO order",
			input: "\x02\x1d\x1e\x11all four\x0f after",
			want:  "**_~~`all four`~~_** after",
		},
		{
			name:  "reset with no open emphasis is stripped",
			input: "\x0fplain\x0f text",
			want:  "plain text",
		},
		{
			name:  "overlapping emphasis closed by reset",
			input: "\x02bold \x1ditalic\x02 still italic\x0f end",
			want:  "**bold _italic** still italic_ end",
		},
		{
			name:  "overlapping emphasis closed by matching toggle",
			input: "\x02bold \x1ditalic\x02 still italic\x1d end",
			want:  "**bold _italic** still italic_ end",
		},
		{
			name:  "unclosed nested emphasis closed at end of string in LIFO order",
			input: "\x02bold \x1ditalic",
			want:  "**bold _italic_**",
		},
		{
			name:  "multiple open and close cycles across reset",
			input: "\x02first\x0f middle \x02second\x02",
			want:  "**first** middle **second**",
		},
		{
			name:  "colors only fast path strips mIRC and hex colors",
			input: "\x0310,14colored\x03 and \x04ff0000,00ff00hex\x04 text",
			want:  "colored and hex text",
		},
		{
			name:  "color code comma without background digits preserves comma",
			input: "\x0310,hello\x03",
			want:  ",hello",
		},
		{
			name:  "bare mIRC color reset preserves trailing comma and digits",
			input: "\x0310red\x03,10",
			want:  "red,10",
		},
		{
			name:  "hex color reset preserves trailing comma and hex-like text (colors-only path)",
			input: "\x04ff0000red\x04,after",
			want:  "red,after",
		},
		{
			name:  "incomplete hex background parameter preserves comma and text (colors-only path)",
			input: "\x04ff0000,af",
			want:  ",af",
		},
		{
			name:  "hex color reset preserves trailing comma and text (emphasis path)",
			input: "\x02\x04ff0000red\x04,after\x02 and \x1d\x04ff0000,af\x1d",
			want:  "**red,after** and _,af_",
		},
		{
			name:  "hex color reset and incomplete background preserve text (link path)",
			input: "\x04ff0000\x1fdocs\x1f (https://example.com)\x04,after \x04ff0000,af",
			want:  "[docs](https://example.com),after ,af",
		},
		{
			name:  "colors mixed with emphasis and reset",
			input: "\x0304\x02red bold\x0f \x0400ff00\x1dgreen italic\x1d\x04",
			want:  "**red bold** _green italic_",
		},
		{
			name:  "underline link reversed and colored link stripped consistently",
			input: "\x0310\x1fdocs\x1f (\x04ff0000,00ff00https://example.com\x04)\x03, ok",
			want:  "[docs](https://example.com), ok",
		},
		{
			name:  "underline link with emphasis and reset",
			input: "\x02see \x1fdocs\x1f (https://example.com)\x0f!",
			want:  "**see [docs](https://example.com)**!",
		},
		{
			name:  "standalone underline and reverse color stripped",
			input: "\x1funder\x1f and \x16reverse\x16",
			want:  "under and reverse",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := Irc2Markdown(tc.input); got != tc.want {
				t.Errorf("Irc2Markdown(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestRestoreTokensNestedEmphasisAndReset(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		input      string
		inlineCode string
		want       string
	}{
		{
			name:  "inline code inside bold re-opens bold after reset",
			input: "**before `code` after**",
			want:  "\x02before \x0f`\x11\x02\x030,14code\x11\x0f`\x02 after\x02",
		},
		{
			name:  "inline code inside bold-italic re-opens both after reset",
			input: "***before `code` after***",
			want:  "\x02\x1dbefore \x0f`\x11\x02\x030,14code\x11\x0f`\x02\x1d after\x1d\x02",
		},
		{
			name:  "inline code at end of bold consumes trailing closing toggle",
			input: "**before `code`**",
			want:  "\x02before \x0f`\x11\x02\x030,14code\x11\x0f`",
		},
		{
			name:       "custom bold inline code inside bold strips redundant leading bold toggle",
			input:      "**before `code` after**",
			inlineCode: "\x02\x0314",
			want:       "\x02before \x0314code\x11\x0f\x02 after\x02",
		},
		{
			name:       "custom bold inline code inside H1 heading keeps heading bold",
			input:      "# Heading `code` tail",
			inlineCode: "\x02\x0314",
			want:       "═══ \x02Heading \x0314code\x11\x0f\x02 tail\x02 ═══",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			opts := ProcessMessageOpts{
				DisableEmoji:   true,
				InlineCodeChar: tc.inlineCode,
				Unicode:        true,
			}

			if got := FormatMarkdownAndEmojiWithOpts(tc.input, opts); got != tc.want {
				t.Errorf("FormatMarkdownAndEmojiWithOpts(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestProcessMessageTextListsAndDiffs(t *testing.T) {
	t.Parallel()

	unicodeOpts := ProcessMessageOpts{
		DisableEmoji:   true,
		Unicode:        true,
		BlockquoteChar: "🮇 ",
	}

	tests := []struct {
		name  string
		input string
		opts  ProcessMessageOpts
		want  []string
	}{
		{
			name: "terraform outputs diff with 6-space indent preserves +/-",
			input: strings.Join([]string{
				"Changes to Outputs:",
				"  ~ member_emails   = [",
				`      - "a@domain.com",`,
				`      - "b@domain.com",`,
				`      + "c@domain.com",`,
				`        "d@domain.com",`,
				`      + "e@domain.com",`,
				"    ]",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"Changes to Outputs:",
				"  ~ member_emails   = [",
				`      - "a@domain.com",`,
				`      - "b@domain.com",`,
				`      + "c@domain.com",`,
				`        "d@domain.com",`,
				`      + "e@domain.com",`,
				"    ]",
			},
		},
		{
			name: "terraform outputs additions only with 6-space indent preserves +",
			input: strings.Join([]string{
				"Changes to Outputs:",
				"  ~ member_emails   = [",
				`      + "a@domain.com",`,
				`      + "b@domain.com",`,
				"    ]",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"Changes to Outputs:",
				"  ~ member_emails   = [",
				`      + "a@domain.com",`,
				`      + "b@domain.com",`,
				"    ]",
			},
		},
		{
			name: "terraform resource actions legend at 2-space indent preserves +/-",
			input: strings.Join([]string{
				"Resource actions are indicated with the following symbols:",
				"  + create",
				"  - destroy",
				"  ~ update in-place",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"Resource actions are indicated with the following symbols:",
				"  + create",
				"  - destroy",
				"  ~ update in-place",
			},
		},
		{
			name: "terraform tilde before plus at 2-space indent preserves +",
			input: strings.Join([]string{
				"Changes to Outputs:",
				`  ~ changed = "a" -> "b"`,
				`  + added   = "c"`,
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"Changes to Outputs:",
				`  ~ changed = "a" -> "b"`,
				`  + added   = "c"`,
			},
		},
		{
			name: "unified diff with headers preserves deletions",
			input: strings.Join([]string{
				"--- a/file.go",
				"+++ b/file.go",
				"@@ -1,3 +1,2 @@",
				" func main() {",
				"-  old()",
				" }",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"--- a/file.go",
				"+++ b/file.go",
				"@@ -1,3 +1,2 @@",
				" func main() {",
				"-  old()",
				" }",
			},
		},
		{
			name: "inline diff at indent 0 preserves +/-",
			input: strings.Join([]string{
				"- old_value",
				"+ new_value",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"- old_value",
				"+ new_value",
			},
		},
		{
			name: "diff lines with pipe preserve +/- after table flush",
			input: strings.Join([]string{
				"- a | b",
				"+ c | d",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"- a | b",
				"+ c | d",
			},
		},
		{
			name: "quoted diff preserves +/-",
			input: strings.Join([]string{
				"> - old_value",
				"> + new_value",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"🮇 - old_value",
				"🮇 + new_value",
			},
		},
		{
			name: "terraform create-only plan preserves 2-space + and # comments",
			input: strings.Join([]string{
				"Terraform used the selected providers to generate the following execution",
				"plan. Resource actions are indicated with the following symbols:",
				"  + create",
				"",
				"Terraform will perform the following actions:",
				"",
				`  # module.foo.openstack_networking_router_route_v2.return_route["prod"] will be created`,
				`  + resource "openstack_networking_router_route_v2" "return_route" {`,
				`      + destination_cidr = "10.152.251.0/24"`,
				"      + id               = (known after apply)",
				"    }",
			}, "\n"),
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				Unicode:          true,
				PreserveNewLines: "max-one",
			},
			want: []string{
				"Terraform used the selected providers to generate the following execution",
				"plan. Resource actions are indicated with the following symbols:",
				"  + create",
				"",
				"Terraform will perform the following actions:",
				"",
				`  # module.foo.openstack_networking_router_route_v2.return_route["prod"] will be created`,
				`  + resource "openstack_networking_router_route_v2" "return_route" {`,
				`      + destination_cidr = "10.152.251.0/24"`,
				"      + id               = (known after apply)",
				"    }",
			},
		},
		{
			name: "terraform update-in-place plan preserves 2-space # comment and ~ block",
			input: strings.Join([]string{
				"  # module.model_default.juju_model.service_model will be updated in-place",
				`  ~ resource "juju_model" "service_model" {`,
				"      ~ config        = {",
				"        }",
				"    }",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"  # module.model_default.juju_model.service_model will be updated in-place",
				`  ~ resource "juju_model" "service_model" {`,
				"      ~ config        = {",
				"        }",
				"    }",
			},
		},
		{
			name: "standalone indented dash is not a list",
			input: strings.Join([]string{
				"  - indented 2 spaces",
				"    - indented code",
				"\t- tabbed code",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"  - indented 2 spaces",
				"    - indented code",
				"\t- tabbed code",
			},
		},
		{
			name: "nested markdown list 0/2/4/6 spaces still formats bullets",
			input: strings.Join([]string{
				"- level 0",
				"  - level 1",
				"    - level 2",
				"      - level 3",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"• level 0",
				"  ◦ level 1",
				"    ▪ level 2",
				"      • level 3",
			},
		},
		{
			name: "nested markdown list with tabs and continuation line still formats bullets",
			input: strings.Join([]string{
				"- top",
				"  continuation",
				"\t- tabbed child",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"• top",
				"  continuation",
				"\t◦ tabbed child",
			},
		},
		{
			name: "nested markdown list mixing dash at 0 and plus at 2 still formats bullets",
			input: strings.Join([]string{
				"- parent",
				"  + child",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"• parent",
				"  ◦ child",
			},
		},
		{
			name: "quoted nested list still formats bullets",
			input: strings.Join([]string{
				"> - parent",
				">   - child",
				">     - grandchild",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"🮇 • parent",
				"🮇   ◦ child",
				"🮇     ▪ grandchild",
			},
		},
		{
			name: "markdown list followed by blank line and diff block",
			input: strings.Join([]string{
				"Summary:",
				"- updated config",
				"- restarted service",
				"",
				"  - old_setting",
				"  + new_setting",
			}, "\n"),
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				Unicode:          true,
				PreserveNewLines: "max-one",
			},
			want: []string{
				"Summary:",
				"• updated config",
				"• restarted service",
				"",
				"  - old_setting",
				"  + new_setting",
			},
		},
		{
			name: "nested list preserved across blank line",
			input: strings.Join([]string{
				"- parent",
				"",
				"  - child",
			}, "\n"),
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				Unicode:          true,
				PreserveNewLines: "max-one",
			},
			want: []string{
				"• parent",
				"",
				"  ◦ child",
			},
		},
		{
			name: "unified diff preserves deletions across space-prefixed blank line",
			input: strings.Join([]string{
				"@@ -1,4 +1,3 @@",
				" before",
				" ",
				"- old",
				" after",
			}, "\n"),
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				Unicode:          true,
				PreserveNewLines: "max-one",
			},
			want: []string{
				"@@ -1,4 +1,3 @@",
				" before",
				"",
				"- old",
				" after",
			},
		},
		{
			name: "deeply indented (16+ spaces) and tab-indented diff markers preserved",
			input: strings.Join([]string{
				"- changes",
				"                - old",
				"                + new",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"- changes",
				"                - old",
				"                + new",
			},
		},
		{
			name: "tab-indented diff markers under list item preserved",
			input: strings.Join([]string{
				"- changes",
				"\t- old",
				"\t+ new",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"- changes",
				"\t- old",
				"\t+ new",
			},
		},
		{
			name: "very deeply indented (64+ spaces) diff markers preserved",
			input: strings.Join([]string{
				"- changes",
				strings.Repeat(" ", 64) + "- old",
				strings.Repeat(" ", 64) + "+ new",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"- changes",
				strings.Repeat(" ", 64) + "- old",
				strings.Repeat(" ", 64) + "+ new",
			},
		},
		{
			name: "quoted blank line separates list items from lookahead",
			input: strings.Join([]string{
				"> - first",
				">",
				"> + second",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"🮇 • first",
				"🮇 ",
				"🮇 • second",
			},
		},
		{
			name: "pre-replaced quote prefix matches raw quote prefix for diff detection",
			input: strings.Join([]string{
				"🮇 - old",
				"> + new",
			}, "\n"),
			opts: ProcessMessageOpts{
				DisableEmoji:   true,
				Unicode:        true,
				BlockquoteChar: "🮇",
			},
			want: []string{
				"🮇 - old",
				"🮇+ new",
			},
		},
		{
			name: "unordered sublist nested under ordered list item",
			input: strings.Join([]string{
				"1. parent",
				"   - child",
				"     - grandchild",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"1. parent",
				"   ◦ child",
				"     ▪ grandchild",
			},
		},
		{
			name: "unordered sublist nested under ordered list item across blank line",
			input: strings.Join([]string{
				"1) parent",
				"",
				"  - child",
			}, "\n"),
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				Unicode:          true,
				PreserveNewLines: "max-one",
			},
			want: []string{
				"1) parent",
				"",
				"  ◦ child",
			},
		},
		{
			name: "unified diff preserves deletion resembling horizontal rule",
			input: strings.Join([]string{
				"@@ -1 +1 @@",
				"- ---",
				"+ replacement",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"@@ -1 +1 @@",
				"- ---",
				"+ replacement",
			},
		},
		{
			name: "unified diff preserves adjacent-dash deletion resembling horizontal rule",
			input: strings.Join([]string{
				"@@ -1 +1 @@",
				"---",
				"+ replacement",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"@@ -1 +1 @@",
				"---",
				"+ replacement",
			},
		},
		{
			name: "inline diff preserves deletion resembling horizontal rule",
			input: strings.Join([]string{
				"- ---",
				"+ replacement",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"- ---",
				"+ replacement",
			},
		},
		{
			name: "nested table inside list preserves parent list context",
			input: strings.Join([]string{
				"- parent",
				"  | A | B |",
				"  | --- | --- |",
				"  - child",
			}, "\n"),
			opts: unicodeOpts,
			want: []string{
				"• parent",
				"  ┌───┬───┐",
				"  │ \x02A\x02 │ \x02B\x02 │",
				"  └───┴───┘",
				"  ◦ child",
			},
		},
		{
			name: "nested code fence inside list preserves parent list context",
			input: strings.Join([]string{
				"- parent",
				"  ```",
				"  code",
				"  ```",
				"  - child",
			}, "\n"),
			opts: ProcessMessageOpts{
				DisableEmoji:    true,
				Unicode:         true,
				CodeBlockPrefix: "🮇 ",
			},
			want: []string{
				"• parent",
				"  🮇 code",
				"  ◦ child",
			},
		},
		{
			name: "quote context key trims leading indentation for raw > quotes",
			input: strings.Join([]string{
				"> - old",
				" > + new",
			}, "\n"),
			opts: ProcessMessageOpts{
				DisableEmoji: true,
				Unicode:      true,
			},
			want: []string{
				"> - old",
				" > + new",
			},
		},
		{
			name: "nested blockquote inside list restores outer list context",
			input: strings.Join([]string{
				"- parent",
				"",
				"  > details",
				"",
				"  - child",
			}, "\n"),
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				Unicode:          true,
				BlockquoteChar:   "🮇 ",
				PreserveNewLines: "max-one",
			},
			want: []string{
				"• parent",
				"",
				"🮇 details",
				"",
				"  ◦ child",
			},
		},
		{
			name: "top-level blockquote exits outer list context",
			input: strings.Join([]string{
				"- parent",
				"",
				"> top-level quote",
				"",
				"  - not a child",
			}, "\n"),
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				Unicode:          true,
				BlockquoteChar:   "🮇 ",
				PreserveNewLines: "max-one",
			},
			want: []string{
				"• parent",
				"",
				"🮇 top-level quote",
				"",
				"  - not a child",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := collectProcessedLines(tc.input, tc.opts)
			if !slices.Equal(got, tc.want) {
				t.Errorf("ProcessMessageText() =\n%q\nwant:\n%q", got, tc.want)
			}
		})
	}
}

func TestNormalizeLexer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input string
		want  string
	}{
		// Empty and whitespace
		{input: "", want: ""},
		{input: "   \t  ", want: ""},

		// Metadata stripping
		{input: `go title="main.go"`, want: "go"},
		{input: `sh linenums hl_lines="1 2"`, want: "sh"},
		{input: "go{1,3-5}", want: "go"},
		{input: "yaml:config.yml", want: "yaml"},
		{input: "rust,no_run", want: "rust"},
		{input: "{.go}", want: ""},

		// Prefix stripping and case preservation
		{input: "language-bash", want: "bash"},
		{input: "LANG-SQL", want: "SQL"},
		{input: "  PostgreSQL  ", want: "PostgreSQL"},
		{input: `language-go title="main.go"`, want: "go"},
		{input: "language-Rakefile", want: "Rakefile"},

		// Exact registered Chroma names with spaces or delimiters preserved
		{input: "Common Lisp", want: "Common Lisp"},
		{input: "  Common Lisp  ", want: "Common Lisp"},
		{input: "1S:Enterprise", want: "1S:Enterprise"},

		// Multiword/delimiter Chroma names composed with trailing metadata
		{input: "Go Template{1,3}", want: "Go Template"},
		{input: `Common Lisp title="example.lisp"`, want: "Common Lisp"},
		{input: `Protocol Buffer Text Format title="msg.textproto"`, want: "Protocol Buffer Text Format"},
		{input: "1S:Enterprise{1,3}", want: "1S:Enterprise"},
		{input: "language-Go Template{1,3}", want: "Go Template"},

		// Case-sensitive filenames preserved
		{input: "Rakefile", want: "Rakefile"},
		{input: "CMakeLists.txt", want: "CMakeLists.txt"},
		{input: `CMakeLists.txt title="root"`, want: "CMakeLists.txt"},

		// Punctuation preserved
		{input: "c++", want: "c++"},
		{input: "c#", want: "c#"},
		{input: "vb.net", want: "vb.net"},
		{input: "pl/pgsql", want: "pl/pgsql"},
		{input: "yaml+jinja", want: "yaml+jinja"},
		{input: ".bashrc", want: ".bashrc"},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			t.Parallel()

			if got := normalizeLexer(tc.input); got != tc.want {
				t.Errorf("normalizeLexer(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestResolveChromaLexer(t *testing.T) {
	t.Parallel()

	for key, wantTarget := range lexerAliases {
		t.Run("alias/"+key, func(t *testing.T) {
			t.Parallel()

			if lexers.Get(wantTarget) == nil {
				t.Fatalf("expected Chroma lexer target %q for alias %q to exist", wantTarget, key)
			}

			got, ok := resolveChromaLexer(key)
			if got != wantTarget || !ok {
				t.Errorf("resolveChromaLexer(%q) = (%q, %v), want (%q, true)", key, got, ok, wantTarget)
			}
		})
	}

	tests := []struct {
		name           string
		input          string
		want           string
		wantOK         bool
		wantChromaName string
	}{
		// Native Chroma lexers, multiword names, and filename/extension fallbacks
		{name: "native/go", input: "go", want: "go", wantOK: true, wantChromaName: "Go"},
		{name: "native/golang", input: "golang", want: "golang", wantOK: true, wantChromaName: "Go"},
		{name: "native/dockerfile", input: "dockerfile", want: "dockerfile", wantOK: true, wantChromaName: "Docker"},
		{name: "native/yml", input: "yml", want: "yml", wantOK: true, wantChromaName: "YAML"},
		{name: "native/YML", input: "YML", want: "yml", wantOK: true, wantChromaName: "YAML"},
		{name: "native/cmd", input: "cmd", want: "cmd", wantOK: true, wantChromaName: "Batchfile"},
		{name: "native/CMD", input: "CMD", want: "cmd", wantOK: true, wantChromaName: "Batchfile"},
		{name: "multiword/Common Lisp", input: "Common Lisp", want: "Common Lisp", wantOK: true, wantChromaName: "Common Lisp"},
		{name: "delimiter/1S:Enterprise", input: "1S:Enterprise", want: "1S:Enterprise", wantOK: true, wantChromaName: "OnesEnterprise"},
		{name: "filename/Rakefile", input: "Rakefile", want: "Rakefile", wantOK: true, wantChromaName: "Ruby"},
		{name: "filename/CMakeLists.txt", input: "CMakeLists.txt", want: "CMakeLists.txt", wantOK: true, wantChromaName: "CMake"},

		// Case-insensitive alias resolution
		{name: "case/JSONC", input: "JSONC", want: "javascript", wantOK: true},
		{name: "case/PgSQL", input: "PgSQL", want: "postgresql", wantOK: true},
		{name: "case/DOS", input: "DOS", want: "bat", wantOK: true},

		// Empty and unknown tags
		{name: "empty", input: "", want: "", wantOK: false},
		{name: "unknown/gcode", input: "gcode", want: "gcode", wantOK: false},
		{name: "unknown/nohighlight", input: "nohighlight", want: "nohighlight", wantOK: false},
		{name: "unknown/none", input: "none", want: "none", wantOK: false},
		{name: "unknown/notalanguage", input: "notalanguage", want: "notalanguage", wantOK: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, ok := resolveChromaLexer(tc.input)
			if got != tc.want || ok != tc.wantOK {
				t.Errorf("resolveChromaLexer(%q) = (%q, %v), want (%q, %v)", tc.input, got, ok, tc.want, tc.wantOK)
			}

			if tc.wantChromaName != "" {
				l := lexers.Get(got)
				if l == nil || l.Config().Name != tc.wantChromaName {
					t.Errorf("lexers.Get(%q) = %v, want Chroma lexer %q", got, l, tc.wantChromaName)
				}
			}
		})
	}
}

func TestIsASCIIGridTableLexer(t *testing.T) {
	t.Parallel()

	wantTrue := []string{
		// Plaintext
		"", "text", "txt", "plain", "plaintext", "no-highlight",
		// Terminal / shell sessions
		"console", "bash-session", "shell-session", "sh-session", "shellsession", "terminal",
		// Unix shells
		"shell", "sh", "bash", "zsh", "ksh", "fish",
		// Windows batch / PowerShell
		"dos", "bat", "batch", "cmd", "powershell", "posh", "pwsh", "ps1",
		// SQL dialects
		"sql", "mysql", "mariadb", "pgsql", "postgres", "postgresql", "plpgsql", "tsql", "t-sql", "sqlite", "sqlite3",
		// Metadata, prefixes, and mixed case
		"language-bash", `sql title="out"`, "PostgreSQL", "DOS", "LANG-SQL", "bash{1,2}", "sh:script.sh",
		// Unknown tags fall through as table-eligible
		"gcode", "nohighlight", "none",
	}

	for _, lexer := range wantTrue {
		t.Run("true/"+lexer, func(t *testing.T) {
			t.Parallel()

			if !isASCIIGridTableLexer(lexer) {
				t.Errorf("isASCIIGridTableLexer(%q) = false, want true", lexer)
			}
		})
	}

	wantFalse := []string{
		"yaml", "yml", "YML", "json", "diff", "patch", "go", "python",
		// Multiword Chroma names and case-sensitive filenames
		"Common Lisp", `Common Lisp title="example.lisp"`, "Go Template{1,3}",
		`Protocol Buffer Text Format title="msg.textproto"`, "1S:Enterprise", "1S:Enterprise{1,3}",
		"Rakefile", "CMakeLists.txt", `CMakeLists.txt title="root"`,
		// Non-table aliased tags
		"less", "jsonc", "json5", "env", "dotenv", "conf",
		"objective_c", "delphi", "pascal", "mustache",
		"coffescript", "dlang", "gnumake", "vbscript", "visualbasic",
	}

	for _, lexer := range wantFalse {
		t.Run("false/"+lexer, func(t *testing.T) {
			t.Parallel()

			if isASCIIGridTableLexer(lexer) {
				t.Errorf("isASCIIGridTableLexer(%q) = true, want false", lexer)
			}
		})
	}
}

func TestCodeBlockFenceMetadataPreservesHeaderAndHighlights(t *testing.T) {
	t.Parallel()

	opts := ProcessMessageOpts{
		DisableEmoji:       true,
		Unicode:            true,
		CodeBlockPrefix:    "🮇 ",
		SyntaxHighlighting: "terminal256:pygments",
	}

	input := "```go title=\"main.go\"\nfunc main() {}\n```"
	got := collectProcessedLines(input, opts)

	if len(got) != 2 {
		t.Fatalf("got %d lines: %q, want 2", len(got), got)
	}

	if wantHeader := "🮇 \x16go title=\"main.go\"\x16"; got[0] != wantHeader {
		t.Errorf("header = %q, want %q", got[0], wantHeader)
	}

	if !strings.Contains(got[1], "\x1b[") {
		t.Errorf("expected ANSI syntax highlighting in %q", got[1])
	}
}

func TestCodeBlockNonTableAliasedTagsHighlightWithoutTableConversion(t *testing.T) {
	t.Parallel()

	opts := ProcessMessageOpts{
		DisableEmoji:       true,
		Unicode:            true,
		CodeBlockPrefix:    "🮇 ",
		SyntaxHighlighting: "terminal256:pygments",
	}

	cases := []struct {
		tag  string
		code string
	}{
		{tag: "jsonc", code: "// comment\n+---+---+\n| a | b |\n+---+---+"},
		{tag: "less", code: "@color: #fff;\n+---+---+\n| a | b |\n+---+---+"},
		{tag: "env", code: "FOO=\"bar\"\n+---+---+\n| a | b |\n+---+---+"},
		{tag: "Common Lisp", code: "(defun hello () \"hi\")\n+---+---+\n| a | b |\n+---+---+"},
		{tag: `Common Lisp title="example.lisp"`, code: "(defun hello () \"hi\")\n+---+---+\n| a | b |\n+---+---+"},
		{tag: "Go Template{1,3}", code: "{{ .Name }}\n+---+---+\n| a | b |\n+---+---+"},
		{tag: "Rakefile", code: "task :default do\n+---+---+\n| a | b |\n+---+---+"},
		{tag: "CMakeLists.txt", code: "cmake_minimum_required(VERSION 3.20)\n+---+---+\n| a | b |\n+---+---+"},
	}

	for _, tc := range cases {
		t.Run(tc.tag, func(t *testing.T) {
			t.Parallel()

			input := "```" + tc.tag + "\n" + tc.code + "\n```"
			got := collectProcessedLines(input, opts)
			joined := strings.Join(got, "\n")

			if got[0] != "🮇 \x16"+tc.tag+"\x16" {
				t.Errorf("header = %q, want %q", got[0], "🮇 \x16"+tc.tag+"\x16")
			}

			if !strings.Contains(got[1], "\x1b[") {
				t.Errorf("expected ANSI syntax highlighting for %q in %q", tc.tag, got[1])
			}

			if strings.Contains(joined, "┌") {
				t.Errorf("expected %q code block not to convert ASCII grid table, got:\n%q", tc.tag, got)
			}
		})
	}
}

func TestCodeBlockTableEligibleAliasedTagsAndMetadata(t *testing.T) {
	t.Parallel()

	opts := ProcessMessageOpts{
		DisableEmoji:       true,
		Unicode:            true,
		CodeBlockPrefix:    "🮇 ",
		SyntaxHighlighting: "terminal256:pygments",
	}

	wantTable := []string{
		"🮇 ┌────┬───────┐",
		"🮇 │ \x02id\x02 │ \x02name\x02  │",
		"🮇 ├────┼───────┤",
		"🮇 │ 1  │ alice │",
		"🮇 └────┴───────┘",
	}

	cases := []struct {
		tag     string
		preLine string
	}{
		{tag: "pgsql", preLine: "SELECT 1;"},
		{tag: "sqlite", preLine: "SELECT 1;"},
		{tag: "dos", preLine: "echo hello"},
		{tag: "shellsession", preLine: "$ echo hello"},
		{tag: `sql title="users"`, preLine: "SELECT * FROM users;"},
	}

	for _, tc := range cases {
		t.Run(tc.tag, func(t *testing.T) {
			t.Parallel()

			input := "```" + tc.tag + "\n" +
				tc.preLine + "\n" +
				"+----+-------+\n" +
				"| id | name  |\n" +
				"+----+-------+\n" +
				"| 1  | alice |\n" +
				"+----+-------+\n" +
				"```"

			got := collectProcessedLines(input, opts)
			if len(got) != 7 {
				t.Fatalf("got %d lines: %q, want 7", len(got), got)
			}

			if got[0] != "🮇 \x16"+tc.tag+"\x16" {
				t.Errorf("header = %q, want %q", got[0], "🮇 \x16"+tc.tag+"\x16")
			}

			if !strings.Contains(got[1], "\x1b[") {
				t.Errorf("expected ANSI syntax highlighting on surrounding line for %q, got %q", tc.tag, got[1])
			}

			if !slices.Equal(got[2:], wantTable) {
				t.Errorf("table lines =\n%q\nwant:\n%q", got[2:], wantTable)
			}
		})
	}
}

func TestCodeBlockYAMLAndJSONDoNotConvertASCIITables(t *testing.T) {
	t.Parallel()

	opts := ProcessMessageOpts{
		DisableEmoji:    true,
		Unicode:         true,
		CodeBlockPrefix: "🮇 ",
	}

	for _, tag := range []string{"yaml", "json"} {
		t.Run(tag, func(t *testing.T) {
			t.Parallel()

			input := "```" + tag + "\n+---+---+\n| a | b |\n+---+---+\n```"
			want := []string{
				"🮇 \x16" + tag + "\x16",
				"🮇 +---+---+",
				"🮇 | a | b |",
				"🮇 +---+---+",
			}

			got := collectProcessedLines(input, opts)
			if !slices.Equal(got, want) {
				t.Errorf("got:\n%q\nwant:\n%q", got, want)
			}
		})
	}
}

func TestProcessMessageTextBlockquoteEmptyLines(t *testing.T) {
	t.Parallel()

	const colorBQ = "\x0310🮇\x0f\u00a0"

	tests := []struct {
		name  string
		input string
		opts  ProcessMessageOpts
		want  []string
	}{
		{
			name: "preserve all with colored blockquote and surrounding prose",
			input: strings.Join([]string{
				"Intro line",
				"",
				"> Hi folks,",
				"",
				"> Second paragraph",
				"",
				"> Third paragraph",
				"",
				"Outro line",
			}, "\n"),
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				Unicode:          true,
				BlockquoteChar:   colorBQ,
				PreserveNewLines: "all",
			},
			want: []string{
				"Intro line",
				"",
				colorBQ + "Hi folks,",
				"\x0310🮇\x0f",
				colorBQ + "Second paragraph",
				"\x0310🮇\x0f",
				colorBQ + "Third paragraph",
				"",
				"Outro line",
			},
		},
		{
			name:  "preserve all keeps multiple blank lines inside blockquote",
			input: "> First\n\n\n> Second",
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				Unicode:          true,
				BlockquoteChar:   "🮇 ",
				PreserveNewLines: "all",
			},
			want: []string{
				"🮇 First",
				"🮇",
				"🮇",
				"🮇 Second",
			},
		},
		{
			name:  "preserve max-one collapses multiple blank lines inside blockquote",
			input: "> First\n\n\n> Second",
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				Unicode:          true,
				BlockquoteChar:   "🮇 ",
				PreserveNewLines: "max-one",
			},
			want: []string{
				"🮇 First",
				"🮇",
				"🮇 Second",
			},
		},
		{
			name:  "preserve none omits blank lines inside blockquote",
			input: "> First\n\n> Second",
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				Unicode:          true,
				BlockquoteChar:   colorBQ,
				PreserveNewLines: "none",
			},
			want: []string{
				colorBQ + "First",
				colorBQ + "Second",
			},
		},
		{
			name:  "preserve zero omits blank lines inside blockquote",
			input: "> First\n\n> Second",
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				Unicode:          true,
				BlockquoteChar:   colorBQ,
				PreserveNewLines: "zero",
			},
			want: []string{
				colorBQ + "First",
				colorBQ + "Second",
			},
		},
		{
			name:  "disable markdown leaves blank lines plain",
			input: "> First\n\n> Second",
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				DisableMarkdown:  true,
				BlockquoteChar:   colorBQ,
				PreserveNewLines: "all",
			},
			want: []string{
				"> First",
				"",
				"> Second",
			},
		},
		{
			name:  "default blockquote char preserves marker on blank line",
			input: "> First\n\n> Second",
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				PreserveNewLines: "all",
			},
			want: []string{
				"> First",
				">",
				"> Second",
			},
		},
		{
			name: "equivalent nested default blockquote spellings preserve depth",
			input: strings.Join([]string{
				"> > First",
				"",
				">> Second",
				"",
				"> > Third",
			}, "\n"),
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				PreserveNewLines: "all",
			},
			want: []string{
				"> > First",
				"> >",
				">> Second",
				">>",
				"> > Third",
			},
		},
		{
			name: "different leading indentation preserves blockquote continuity",
			input: strings.Join([]string{
				"  > First",
				"",
				"> Second",
				"",
				"  > Third",
			}, "\n"),
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				PreserveNewLines: "all",
			},
			want: []string{
				"  > First",
				">",
				"> Second",
				">",
				"  > Third",
			},
		},
		{
			name: "mixed nested default blockquote depths and spacing use shallower depth",
			input: strings.Join([]string{
				"> > > Deep",
				"",
				">> Mid",
				"",
				"> > > Deep again",
			}, "\n"),
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				PreserveNewLines: "all",
			},
			want: []string{
				"> > > Deep",
				">>",
				">> Mid",
				">>",
				"> > > Deep again",
			},
		},
		{
			name: "nested blockquotes use common outer quote level",
			input: strings.Join([]string{
				"> outer 1",
				"",
				"> > inner 1",
				"",
				"> > inner 2",
				"",
				"> outer 2",
			}, "\n"),
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				Unicode:          true,
				BlockquoteChar:   "🮇 ",
				PreserveNewLines: "all",
			},
			want: []string{
				"🮇 outer 1",
				"🮇",
				"🮇 🮇 inner 1",
				"🮇 🮇",
				"🮇 🮇 inner 2",
				"🮇",
				"🮇 outer 2",
			},
		},
		{
			name: "quoted code block preserves quote bar on surrounding blank lines",
			input: strings.Join([]string{
				"> Before",
				"",
				"> ```",
				"> code",
				"> ```",
				"",
				"> After",
			}, "\n"),
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				Unicode:          true,
				BlockquoteChar:   "🮇 ",
				CodeBlockPrefix:  "|",
				PreserveNewLines: "all",
			},
			want: []string{
				"🮇 Before",
				"🮇",
				"🮇 |code",
				"🮇",
				"🮇 After",
			},
		},
		{
			name: "quoted table preserves quote bar on surrounding blank lines",
			input: strings.Join([]string{
				"> Before",
				"",
				"> | A | B |",
				"> |---|---|",
				"> | 1 | 2 |",
				"",
				"> After",
			}, "\n"),
			opts: ProcessMessageOpts{
				DisableEmoji:     true,
				Unicode:          false,
				BlockquoteChar:   "🮇 ",
				PreserveNewLines: "all",
			},
			want: []string{
				"🮇 Before",
				"🮇",
				"🮇 +---+---+",
				"🮇 | \x02A\x02 | \x02B\x02 |",
				"🮇 +---+---+",
				"🮇 | 1 | 2 |",
				"🮇 +---+---+",
				"🮇",
				"🮇 After",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := collectProcessedLines(tc.input, tc.opts)
			if !slices.Equal(got, tc.want) {
				t.Errorf("ProcessMessageText() =\n%q\nwant:\n%q", got, tc.want)
			}
		})
	}
}

func TestRestoreAmbientIRCColor(t *testing.T) {
	t.Parallel()

	const ambient = "\x0314"

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "plain text unchanged",
			in:   "(re @alice: hello world)",
			want: "(re @alice: hello world)",
		},
		{
			name: "inner foreground color reset restores ambient",
			in:   "(re @alice: see \x0312link\x03 here)",
			want: "(re @alice: see \x0312link\x0314 here)",
		},
		{
			name: "inner background color keeps bare reset before restoring ambient",
			in:   "(re @alice: \x030,14code\x03 here)",
			want: "(re @alice: \x030,14code\x03\x0314 here)",
		},
		{
			name: "adjacent link and url colors preserved",
			in:   "\x0312docs\x03\u00a0\x0312(\x03\x0310https://example.com\x03\x0312)\x03 end",
			want: "\x0312docs\x0314\u00a0\x0312(\x03\x0310https://example.com\x03\x0312)\x0314 end",
		},
		{
			name: "hex color reset restores ambient",
			in:   "\x040088ffdocs\x04 here",
			want: "\x040088ffdocs\x04\x0314 here",
		},
		{
			name: "comma digit guarded after mIRC, hex, and full resets",
			in:   "\x0312a\x03,5 \x040088ffb\x04,6 \x0308c\x11\x0f,7 end",
			want: "\x0312a\x0314\x02\x02,5 \x040088ffb\x04\x0314\x02\x02,6 \x0308c\x11\x0f\x0314\x02\x02,7 end",
		},
		{
			name: "default inline code deduplicates trailing color after closing backtick",
			in:   "run \x0f`\x11\x02\x030,14foo\x11\x0f`\x0314 now\x0f ...",
			want: "run \x0f\x0314`\x11\x02\x030,14foo\x11\x0f\x0314` now\x0f\x0314 ...",
		},
		{
			name: "backtick followed by same foreground with background color not corrupted",
			in:   "run \x0f`\x0314,5text",
			want: "run \x0f\x0314`\x0314,5text",
		},
		{
			name: "trailing bare reset not expanded into empty color",
			in:   "\x0312link\x03",
			want: "\x0312link\x03",
		},
		{
			name: "bare mIRC reset before full reset does not emit dead color",
			in:   "\x0312link\x03\x0f ...",
			want: "\x0312link\x03\x0f\x0314 ...",
		},
		{
			name: "bare hex reset before full reset does not emit dead color",
			in:   "\x040088fflink\x04\x0f ...",
			want: "\x040088fflink\x04\x0f\x0314 ...",
		},
		{
			name: "consecutive full resets emit ambient once",
			in:   "a\x0f\x0fb",
			want: "a\x0f\x0f\x0314b",
		},
		{
			name: "bare mIRC reset before bare hex reset preserves mIRC close",
			in:   "\x0312foo\x03\x04",
			want: "\x0312foo\x03\x04",
		},
		{
			name: "bare mIRC reset before bare hex reset and text restores ambient once",
			in:   "\x0312foo\x03\x04 bar",
			want: "\x0312foo\x03\x04\x0314 bar",
		},
		{
			name: "bare mIRC reset before bare hex reset and hex color preserves mIRC close",
			in:   "\x0312foo\x03\x04\x040088ffbar",
			want: "\x0312foo\x03\x04\x040088ffbar",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := RestoreAmbientIRCColor(tc.in, ambient)
			if got != tc.want {
				t.Errorf("RestoreAmbientIRCColor(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	// Single-digit ambient color must not corrupt a two-digit code after backtick.
	if got := RestoreAmbientIRCColor("\x0f`\x0312hi", "\x031"); got != "\x0f\x031`\x0312hi" {
		t.Errorf("RestoreAmbientIRCColor single-digit = %q, want %q", got, "\x0f\x031`\x0312hi")
	}

	// Hex ambient color keeps bare mIRC reset before restoring hex color.
	if got := RestoreAmbientIRCColor("\x0312link\x03 here", "\x040088ff"); got != "\x0312link\x03\x040088ff here" {
		t.Errorf("RestoreAmbientIRCColor hex ambient = %q, want %q", got, "\x0312link\x03\x040088ff here")
	}
}

func TestPrependIRCColor(t *testing.T) {
	t.Parallel()

	if got := PrependIRCColor("\x0314", "hello"); got != "\x0314hello" {
		t.Errorf("PrependIRCColor plain = %q", got)
	}

	if got := PrependIRCColor("\x0314", ",500"); got != "\x0314\x02\x02,500" {
		t.Errorf("PrependIRCColor comma-digit = %q", got)
	}

	if got := PrependIRCColor("\x0314", "\x0303| text"); got != "\x0303| text" {
		t.Errorf("PrependIRCColor already colored = %q", got)
	}
}

func TestPropagateIRCColorAcrossLines(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "single line unchanged",
			in:   "\x0314hello\x03",
			want: "\x0314hello\x03",
		},
		{
			name: "closed color before newline unchanged",
			in:   "\x0303[tag]\x03 line1\nline2",
			want: "\x0303[tag]\x03 line1\nline2",
		},
		{
			name: "open mIRC color closed and reopened across lines",
			in:   "\x0314line1\nline2\nline3\x03",
			want: "\x0314line1\x03\n\x0314line2\x03\n\x0314line3\x03",
		},
		{
			name: "open mIRC color guards comma digit on next line",
			in:   "\x0314line1\n,500 rest\x03",
			want: "\x0314line1\x03\n\x0314\x02\x02,500 rest\x03",
		},
		{
			name: "open hex color closed and reopened across lines",
			in:   "\x040088ffline1\nline2\x04",
			want: "\x040088ffline1\x04\n\x040088ffline2\x04",
		},
		{
			name: "blank line between colored lines does not emit empty color pair",
			in:   "\x0314line1\n\nline3\x03",
			want: "\x0314line1\x03\n\n\x0314line3\x03",
		},
		{
			name: "reset at start of next line does not emit dead color",
			in:   "\x0314line1\n\x0fplain",
			want: "\x0314line1\x03\n\x0fplain",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := PropagateIRCColorAcrossLines(tc.in)
			if got != tc.want {
				t.Errorf("PropagateIRCColorAcrossLines(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	// Colored blockquote prefix followed immediately by restored ambient color keeps both on wrap,
	// while an uncolored blockquote or content color after the space does not pull content color into the prefix.
	wrapped := PropagateIRCColorAcrossLines(WrapMessage("\x0303|\x0314 alpha beta gamma\x03", 18, false))
	if wrapped != "\x0303|\x0314 alpha beta\x03\n\x0303|\x0314 gamma\x03" {
		t.Errorf("colored blockquote wrap = %q", wrapped)
	}

	wrappedHexBQ := PropagateIRCColorAcrossLines(WrapMessage("\x0400aa00|\x04\x0314 alpha beta gamma\x03", 24, false))
	if wrappedHexBQ != "\x0400aa00|\x04\x0314 alpha beta\x03\n\x0400aa00|\x04\x0314 gamma\x03" {
		t.Errorf("hex colored blockquote wrap = %q", wrappedHexBQ)
	}

	wrappedHexBgBQ := PropagateIRCColorAcrossLines(WrapMessage("\x0400aa00,112233|\x04\x0314 alpha beta gamma\x03", 31, false))
	if wrappedHexBgBQ != "\x0400aa00,112233|\x04\x0314 alpha beta\x03\n\x0400aa00,112233|\x04\x0314 gamma\x03" {
		t.Errorf("hex fg+bg blockquote wrap = %q", wrappedHexBgBQ)
	}

	wrappedBgBQ := PropagateIRCColorAcrossLines(WrapMessage("\x0303,01|\x03\x0314 alpha beta gamma\x03", 23, false))
	if wrappedBgBQ != "\x0303,01|\x03\x0314 alpha beta\x03\n\x0303,01|\x03\x0314 gamma\x03" {
		t.Errorf("mIRC bg blockquote wrap = %q", wrappedBgBQ)
	}

	coloredBQContentLink := WrapMessage("\x0303|\x03 \x0312link\x03 alpha beta gamma", 24, false)
	if coloredBQContentLink != "\x0303|\x03 \x0312link\x03 alpha\n\x0303|\x03 beta gamma" {
		t.Errorf("colored blockquote content link wrap = %q", coloredBQContentLink)
	}

	spacelessBQLink := WrapMessage("\x0303|\x03\x0312docs\x03\u00a0\x0312(\x03https://example.com\x0312)\x03 alpha beta gamma", 48, false)
	if spacelessBQLink != "\x0303|\x03\x0312docs\x03\u00a0\x0312(\x03https://example.com\x0312)\x03 alpha\n\x0303|\x03beta gamma" {
		t.Errorf("spaceless colored blockquote link wrap = %q", spacelessBQLink)
	}

	spacelessBQComma := WrapMessage("\x0303|\x03\x0314\x02\x02,5 alpha ,5beta", 18, false)
	if spacelessBQComma != "\x0303|\x03\x0314\x02\x02,5 alpha\n\x0303|\x03,5beta" {
		t.Errorf("spaceless colored blockquote comma wrap = %q", spacelessBQComma)
	}

	// Spaceless colored blockquote after RestoreAmbientIRCColor elides bare \x03 must NOT
	// return an unclosed bar prefix (\x0303|) that bleeds bar color onto wrapped lines.
	spacelessRestored := RestoreAmbientIRCColor("\x0303|\x03alpha beta gamma", "\x0314") + "\x03"

	wrappedSpacelessRestored := PropagateIRCColorAcrossLines(WrapMessage(spacelessRestored, 18, false))
	if wrappedSpacelessRestored != "\x0303|\x0314alpha beta\x03\n\x0314gamma\x03" {
		t.Errorf("spaceless restored colored blockquote wrap = %q", wrappedSpacelessRestored)
	}

	// Bold-only bar prefix (\x02|) is not an unclosed bar color and keeps its prefix before colored content.
	if gotBoldBQ := WrapMessage("\x02| \x0312link\x03 alpha beta gamma\x02", 24, false); gotBoldBQ != "\x02| \x0312link\x03 alpha beta\n\x02| gamma\x02" {
		t.Errorf("bold-only blockquote wrap = %q", gotBoldBQ)
	}

	uncoloredBQ := WrapMessage("| \x0312link\x03 alpha beta gamma", 20, false)
	if uncoloredBQ != "| \x0312link\x03 alpha\n| beta gamma" {
		t.Errorf("uncolored blockquote wrap = %q", uncoloredBQ)
	}
}

func TestHardSplitWrapWordPreservesIRCColors(t *testing.T) {
	t.Parallel()

	// Split boundary lands right between \x03 and "10" in a Markdown link's unbroken NBSP word.
	linkWord := "\x0314" + strings.Repeat("a", 45) + "\x0312(\x03\x0310https://example.com/" + strings.Repeat("x", 40) + "\x03\x0312)\x03"
	got := PropagateIRCColorAcrossLines(WrapMessage(linkWord, 54, true))

	if strings.Contains(got, "\n10https://") {
		t.Fatalf("hard split broke mIRC color code in link URL: %q", got)
	}

	if !strings.Contains(got, "\n\x0310https://example.com/") {
		t.Fatalf("expected intact mIRC URL color on continuation line: %q", got)
	}

	// Split boundary lands inside a 6-digit hex color code.
	hexWord := strings.Repeat("a", 42) + "\x040088ff" + strings.Repeat("b", 40) + "\x04"
	gotHex := PropagateIRCColorAcrossLines(WrapMessage(hexWord, 44, true))

	if !strings.Contains(gotHex, "\n\x040088ffbbbb") {
		t.Fatalf("hard split broke hex color code: %q", gotHex)
	}

	// Split boundary must not detach ReplyContextStartMarker from its opening color code
	// or leave a dangling opening color code at the end of line 1.
	sentinelWord := strings.Repeat("a", 19) + ReplyContextStartMarker + "\x0314(re)"
	gotSentinel := WrapMessage(sentinelWord, 20, true)

	if !strings.Contains(gotSentinel, "\n"+ReplyContextStartMarker+"\x0314(re)") {
		t.Fatalf("hard split detached start sentinel from color code: %q", gotSentinel)
	}

	gotDangling := WrapMessage("aaaa\x0314hell", 7, true)
	if gotDangling != "aaaa\n\x0314hell" {
		t.Fatalf("hard split left dangling opening color code: %q", gotDangling)
	}

	// Splitting between or right after a \x02\x02 color-open guard must back up past the opening color.
	for _, limit := range []int{9, 10} {
		gotGuard := WrapMessage("aaaaa\x0314\x02\x02,599999\x03", limit, true)
		if !strings.HasPrefix(gotGuard, "aaaaa\n\x0314\x02\x02,5") {
			t.Fatalf("limit=%d split color-open guard: %q", limit, gotGuard)
		}
	}

	// Consecutive opening color codes must back up past the full opening sequence.
	gotConsec := WrapMessage("aaa\x1a\x0314\x0312hel", 10, true)
	if gotConsec != "aaa\n\x1a\x0314\x0312hel" {
		t.Fatalf("consecutive opening color codes left dangling prefix: %q", gotConsec)
	}

	// Tiny budget smaller than the color code still makes forward progress without splitting the code.
	gotTiny := WrapMessage("\x040088ff,112233ab", 3, true)
	if gotTiny != "\x040088ff,112233a\nb" {
		t.Fatalf("tiny budget hard split = %q, want %q", gotTiny, "\x040088ff,112233a\nb")
	}

	// Repeated control/color sequences must stay bounded instead of consuming unbounded tokens past maxLen.
	repeatedHex := "| " + strings.Repeat(" ", 180) + strings.Repeat("\x040088ff,112233", 50) + "a"
	for line := range strings.SplitSeq(WrapMessage(repeatedHex, 191, true), "\n") {
		if len(line) > 205 {
			t.Fatalf("repeated hex codes bypassed hard split limit: len=%d", len(line))
		}
	}

	repeatedResets := "\x0304" + strings.Repeat("\x03", 600) + "a"
	for line := range strings.SplitSeq(WrapMessage(repeatedResets, 3, true), "\n") {
		if len(line) > 3 {
			t.Fatalf("repeated bare resets bypassed hard split limit: len=%d (%q)", len(line), line)
		}
	}
}

func TestHardSplitWrapWordRepeatedControlCodesAndBoldGuard(t *testing.T) {
	t.Parallel()

	// Repeated opening color codes or start sentinels must stay bounded in line count (no line amplification).
	for _, tc := range []struct {
		name     string
		in       string
		maxLines int
	}{
		{name: "repeated opening colors", in: strings.Repeat("\x0314", 500) + "a", maxLines: 5},
		{name: "leading char + repeated opening colors", in: "x" + strings.Repeat("\x0314", 500) + "a", maxLines: 6},
		{name: "repeated start sentinels", in: strings.Repeat(ReplyContextStartMarker, 5000) + "a", maxLines: 15},
	} {
		lines := strings.Split(WrapMessage(tc.in, 460, true), "\n")
		if len(lines) > tc.maxLines {
			t.Fatalf("%s amplified lines: got %d lines (max %d)", tc.name, len(lines), tc.maxLines)
		}

		for i, line := range lines {
			if len(line) > 460 {
				t.Fatalf("%s line %d exceeded 460: len=%d", tc.name, i, len(line))
			}
		}
	}

	// Standalone \x02\x02 guard at chunkLimit == 1 and double \x02\x02 after a color code must stay paired.
	if gotBoldGuard := WrapMessage("\x02\x02a", 1, true); gotBoldGuard != "\x02\x02\na" {
		t.Fatalf("chunkLimit=1 split standalone bold guard: %q", gotBoldGuard)
	}

	for line := range strings.SplitSeq(WrapMessage("\x0314\x02\x02\x02\x02aaaaaa", 6, true), "\n") {
		if strings.Count(line, "\x02")%2 != 0 {
			t.Fatalf("unbalanced bold guard after color code: %q", line)
		}
	}

	// Plain-text wide prefix at maxLen == 21 drops oversized prefix so multi-byte runes stay within maxLen.
	for line := range strings.SplitSeq(WrapMessage("| "+strings.Repeat(" ", 18)+"😀b", 21, true), "\n") {
		if len(line) > 21 {
			t.Fatalf("plain-text wide prefix exceeded maxLen=21: len=%d (%q)", len(line), line)
		}
	}

	// A hex color code on a later line must not force line 1's plain-text blockquote prefix to be dropped.
	if gotCrossLine := WrapMessage("| alpha beta gamma delta\n\x040088ffred\x04", 22, true); gotCrossLine != "| alpha beta gamma\n| delta\n\x040088ffred\x04" {
		t.Fatalf("later-line hex color wrongly dropped line 1 prefix: %q", gotCrossLine)
	}
}

func TestReverseLinksLinearComplexityAndEdgeCases(t *testing.T) {
	// Semantic parity with italic markers inside/around schemes and prefixes.
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "italic inside scheme",
			in:   "\x1fdocs\x1f (https:\x1d/\x1d/example.com/a\x1db)",
			want: "[docs](https://example.com/ab)",
		},
		{
			name: "italic before and inside mailto",
			in:   "\x1fmail\x1f (\x1dmai\x1dlto:alice@example.com)",
			want: "[mail](mailto:alice@example.com)",
		},
		{
			name: "italic inside www prefix",
			in:   "\x1fsite\x1f (w\x1dww.example.com)",
			want: "[site](www.example.com)",
		},
		{
			name: "italic-only paren not a link",
			in:   "\x1fword\x1f (\x1d\x1d\x1d)",
			want: "\x1fword\x1f (\x1d\x1d\x1d)",
		},
		{
			name: "whitespace inside paren rejected",
			in:   "\x1fword\x1f (https://example.com foo)",
			want: "\x1fword\x1f (https://example.com foo)",
		},
		{
			name: "empty parens rejected",
			in:   "\x1fa\x1f()",
			want: "\x1fa\x1f()",
		},
		{
			name: "cached scheme after rejected candidate reused by later link",
			in:   "\x1fa\x1f(foo)\x1fb\x1f(https://ok)",
			want: "\x1fa\x1f(foo)[b](https://ok)",
		},
		{
			name: "colon slash before scheme still matches",
			in:   "\x1fa\x1f(https:/://ok)",
			want: "[a](https:/://ok)",
		},
		{
			name: "double colon slash not a scheme",
			in:   "\x1fa\x1f(https::/ok)",
			want: "\x1fa\x1f(https::/ok)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := reverseLinks(tc.in); got != tc.want {
				t.Errorf("reverseLinks(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	// Hostile nested "\x1fa\x1f(" inputs with whitespace and without whitespace+\x1d must stay linear.
	const n = 5000

	hostileWithWS := strings.Repeat("\x1fa\x1f(", n) + "not a url \x1d" + strings.Repeat(")", n)
	if got := reverseLinks(hostileWithWS); got != hostileWithWS {
		t.Fatal("hostileWithWS should remain unchanged")
	}

	hostileNoWS := strings.Repeat("\x1fa\x1f(", n) + strings.Repeat("x", n) + "\x1d" + strings.Repeat(")", n)
	if got := reverseLinks(hostileNoWS); got != hostileNoWS {
		t.Fatal("hostileNoWS should remain unchanged")
	}

	allocs := testing.AllocsPerRun(3, func() {
		_ = reverseLinks(hostileNoWS)
	})
	if allocs > 200 {
		t.Fatalf("reverseLinks allocated too much on hostile nested input: %.0f allocs", allocs)
	}
}
