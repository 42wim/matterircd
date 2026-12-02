package utils

import (
	"strings"
	"unicode/utf8"
)

type topicSpan struct {
	raw string
	irc string
}

const maxTopicDiffCells = 1_000_000

// FormatTopic formats a raw channel topic/header for IRC display,
// applying markdown/emoji formatting and flattening newlines to spaces.
func FormatTopic(raw string, opts ProcessMessageOpts) string {
	if raw == "" {
		return ""
	}

	topic := FormatMarkdownAndEmojiWithOpts(raw, opts)
	topic = strings.ReplaceAll(topic, "\r", " ")
	topic = strings.ReplaceAll(topic, "\n", " ")

	return topic
}

// MergeTopicEdit reconciles an IRC-edited topic (newIRC) against the server's
// current raw topic (rawOld). Unchanged portions—including Markdown formatting
// wrappers, links, emoji aliases, and newlines—are preserved from rawOld, while
// newly typed or edited portions are kept as-is (with any stray IRC control
// codes stripped) so users can write Markdown and :emoji: directly in /topic.
func MergeTopicEdit(rawOld, newIRC string, opts ProcessMessageOpts) string {
	if newIRC == "" {
		return ""
	}

	if rawOld == "" {
		return stripIRCFormatting(newIRC)
	}

	ircOld := FormatTopic(rawOld, opts)
	if newIRC == ircOld {
		return rawOld
	}

	spans := alignTopicSpans(rawOld, ircOld, opts)

	return diffAndMergeTopic(spans, newIRC)
}

// alignTopicSpans decomposes rawOld and ircOld into aligned (raw, irc) spans
// such that concatenating all raw fields equals rawOld and concatenating all
// irc fields equals ircOld.
//
//nolint:funlen,gocyclo,gocognit
func alignTopicSpans(rawOld, ircOld string, opts ProcessMessageOpts) []topicSpan {
	spans := make([]topicSpan, 0, len(rawOld))

	i := 0
	j := 0

	for i < len(rawOld) && j < len(ircOld) {
		// 1. Newlines flattened to spaces.
		if (rawOld[i] == '\r' || rawOld[i] == '\n') && ircOld[j] == ' ' {
			spans = append(spans, topicSpan{raw: rawOld[i : i+1], irc: " "})
			i++
			j++

			continue
		}

		// 2. Emoji alias :name: -> rendered emoji.
		if !opts.DisableEmoji && rawOld[i] == ':' {
			if end := findEmojiAliasEnd(rawOld, i); end > i {
				rawAlias := rawOld[i:end]
				rendered := EmojiReplaceAliases(rawAlias, opts.CustomEmoji)

				if rendered != rawAlias && strings.HasPrefix(ircOld[j:], rendered) {
					spans = append(spans, topicSpan{raw: rawAlias, irc: rendered})
					i = end
					j += len(rendered)

					continue
				}
			}
		}

		// 3. Markdown links [text](url) and images ![alt](url).
		if !opts.DisableMarkdown && (rawOld[i] == '[' || (rawOld[i] == '!' && i+1 < len(rawOld) && rawOld[i+1] == '[')) {
			if linkSpans, rawConsumed, ircConsumed, ok := matchMarkdownLinkSpans(rawOld[i:], ircOld[j:], opts); ok {
				spans = append(spans, linkSpans...)
				i += rawConsumed
				j += ircConsumed

				continue
			}
		}

		// 4. Markdown emphasis / inline code delimiters.
		if !opts.DisableMarkdown {
			if rawDel, ircDel, ok := matchMarkdownDelimiter(rawOld[i:], ircOld[j:], opts); ok {
				spans = append(spans, topicSpan{raw: rawDel, irc: ircDel})
				i += len(rawDel)
				j += len(ircDel)

				continue
			}
		}

		// 5. Identical rune in rawOld and ircOld.
		rRaw, rawSize := utf8.DecodeRuneInString(rawOld[i:])
		rIRC, ircSize := utf8.DecodeRuneInString(ircOld[j:])

		if rRaw == rIRC {
			s := rawOld[i : i+rawSize]
			spans = append(spans, topicSpan{raw: s, irc: s})
			i += rawSize
			j += ircSize

			continue
		}

		// 6. Fallback: resync at the next matching rune so any unhandled
		// transformation (e.g. unicode arrows, blockquotes) is kept as one span.
		nextI, nextJ := resyncTopicStrings(rawOld, ircOld, i, j)
		spans = append(spans, topicSpan{raw: rawOld[i:nextI], irc: ircOld[j:nextJ]})
		i = nextI
		j = nextJ
	}

	if i < len(rawOld) || j < len(ircOld) {
		spans = append(spans, topicSpan{raw: rawOld[i:], irc: ircOld[j:]})
	}

	return spans
}

func findEmojiAliasEnd(s string, start int) int {
	for k := start + 1; k < len(s); k++ {
		c := s[k]
		if c == ':' {
			if k > start+1 {
				return k + 1
			}

			return -1
		}

		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			return -1
		}
	}

	return -1
}

// matchMarkdownLinkSpans attempts to align a markdown link [label](url) or
// image ![alt](url) at the start of raw against irc, decomposing it into
// delimiter spans and inner label/url spans so edits inside the label or URL
// preserve the surrounding [ ]( ) syntax.
//
//nolint:funlen
func matchMarkdownLinkSpans(raw, irc string, opts ProcessMessageOpts) ([]topicSpan, int, int, bool) {
	isImage := strings.HasPrefix(raw, "![")

	openBracket := 0
	if isImage {
		openBracket = 1
	}

	closeBracket := strings.IndexByte(raw[openBracket+1:], ']')
	if closeBracket == -1 {
		return nil, 0, 0, false
	}

	closeBracket += openBracket + 1
	if closeBracket+1 >= len(raw) || raw[closeBracket+1] != '(' {
		return nil, 0, 0, false
	}

	closeParen := findClosingParen(raw, closeBracket+2)
	if closeParen == -1 {
		return nil, 0, 0, false
	}

	rawLink := raw[:closeParen+1]
	formattedLink := FormatTopic(rawLink, opts)

	if !strings.HasPrefix(irc, formattedLink) {
		return nil, 0, 0, false
	}

	labelRaw := raw[openBracket+1 : closeBracket]
	urlRaw := raw[closeBracket+2 : closeParen]

	// For images or empty labels, keep as a single span.
	if isImage || labelRaw == "" {
		return []topicSpan{{raw: rawLink, irc: formattedLink}}, len(rawLink), len(formattedLink), true
	}

	labelIRC := FormatTopic(labelRaw, opts)

	labelIdx := strings.Index(formattedLink, labelIRC)
	if labelIdx == -1 {
		return []topicSpan{{raw: rawLink, irc: formattedLink}}, len(rawLink), len(formattedLink), true
	}

	afterLabel := labelIdx + len(labelIRC)

	urlIdx := strings.Index(formattedLink[afterLabel:], urlRaw)
	if urlIdx == -1 {
		return []topicSpan{{raw: rawLink, irc: formattedLink}}, len(rawLink), len(formattedLink), true
	}

	urlIdx += afterLabel
	afterURL := urlIdx + len(urlRaw)

	var out []topicSpan

	labelSpans := alignTopicSpans(labelRaw, labelIRC, opts)
	if labelIdx > 0 {
		out = append(out, topicSpan{raw: "[", irc: formattedLink[:labelIdx]})
		out = append(out, labelSpans...)
	} else if len(labelSpans) > 0 {
		labelSpans[0].raw = "[" + labelSpans[0].raw
		out = append(out, labelSpans...)
	}

	out = append(out, topicSpan{raw: "](", irc: formattedLink[afterLabel:urlIdx]})

	for _, r := range urlRaw {
		s := string(r)
		out = append(out, topicSpan{raw: s, irc: s})
	}

	out = append(out, topicSpan{raw: ")", irc: formattedLink[afterURL:]})

	return out, len(rawLink), len(formattedLink), true
}

func findClosingParen(s string, start int) int {
	depth := 1

	for k := start; k < len(s); k++ {
		switch s[k] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return k
			}
		case ' ', '\t', '\r', '\n':
			return -1
		}
	}

	return -1
}

func matchMarkdownDelimiter(raw, irc string, opts ProcessMessageOpts) (string, string, bool) {
	switch {
	case strings.HasPrefix(raw, "~~") && strings.HasPrefix(irc, "\x1e"):
		return "~~", "\x1e", true
	case strings.HasPrefix(raw, "**") && strings.HasPrefix(irc, "\x02"):
		return "**", "\x02", true
	case strings.HasPrefix(raw, "__") && strings.HasPrefix(irc, "\x02"):
		return "__", "\x02", true
	case strings.HasPrefix(raw, "*") && strings.HasPrefix(irc, "\x1d"):
		return "*", "\x1d", true
	case strings.HasPrefix(raw, "_") && strings.HasPrefix(irc, "\x1d"):
		return "_", "\x1d", true
	case strings.HasPrefix(raw, "`"):
		if opts.InlineCodeChar != "" && strings.HasPrefix(irc, opts.InlineCodeChar) {
			return "`", opts.InlineCodeChar, true
		}

		if strings.HasPrefix(irc, "\x11") {
			return "`", "\x11", true
		}
	}

	return "", "", false
}

func resyncTopicStrings(rawOld, ircOld string, i, j int) (int, int) {
	// Advance one rune in rawOld and search for it in a small window of ircOld.
	_, rawSize := utf8.DecodeRuneInString(rawOld[i:])

	for ni := i + rawSize; ni < len(rawOld); {
		r, sz := utf8.DecodeRuneInString(rawOld[ni:])
		if idx := strings.IndexRune(ircOld[j:], r); idx >= 0 && idx < 64 {
			return ni, j + idx
		}

		ni += sz
	}

	return len(rawOld), len(ircOld)
}

// diffAndMergeTopic aligns spans (whose irc fields form ircOld) against newIRC
// using LCS over spans and newIRC byte offsets. Matched spans emit span.raw;
// unmatched slices of newIRC emit stripIRCFormatting(slice).
//
//nolint:funlen,gocyclo,gocognit
func diffAndMergeTopic(spans []topicSpan, newIRC string) string {
	// Build rune boundary offsets for newIRC so DP steps cleanly on valid UTF-8.
	offsets := make([]int, 0, len(newIRC)+1)
	for idx := range newIRC {
		offsets = append(offsets, idx)
	}

	offsets = append(offsets, len(newIRC))

	n := len(spans)
	m := len(offsets) - 1

	if n == 0 {
		return stripIRCFormatting(newIRC)
	}

	if n*m > maxTopicDiffCells {
		return mergeTopicPrefixSuffix(spans, newIRC)
	}

	// Precompute how many runes each span.irc consumes.
	spanRunes := make([]int, n)
	for i, sp := range spans {
		spanRunes[i] = utf8.RuneCountInString(sp.irc)
	}

	// dp[i][j] = max matched IRC bytes between spans[i:] and newIRC[offsets[j]:].
	cols := m + 1
	dp := make([]int, (n+1)*cols)

	for i := n - 1; i >= 0; i-- {
		sp := spans[i]
		sr := spanRunes[i]
		ircLen := len(sp.irc)

		for j := m - 1; j >= 0; j-- {
			best := dp[(i+1)*cols+j]
			if v := dp[i*cols+(j+1)]; v > best {
				best = v
			}

			if sr > 0 && j+sr <= m {
				byteStart := offsets[j]
				if byteStart+ircLen <= len(newIRC) && newIRC[byteStart:byteStart+ircLen] == sp.irc {
					if v := ircLen + dp[(i+1)*cols+(j+sr)]; v > best {
						best = v
					}
				}
			}

			dp[i*cols+j] = best
		}
	}

	// Backtrack to reconstruct the merged raw topic.
	var b strings.Builder

	b.Grow(len(newIRC) + 32)

	var unmatched strings.Builder

	flushUnmatched := func() {
		if unmatched.Len() > 0 {
			b.WriteString(stripIRCFormatting(unmatched.String()))
			unmatched.Reset()
		}
	}

	i := 0
	j := 0

	for i < n && j < m {
		sp := spans[i]
		sr := spanRunes[i]
		ircLen := len(sp.irc)

		if sr > 0 && j+sr <= m {
			byteStart := offsets[j]
			if byteStart+ircLen <= len(newIRC) && newIRC[byteStart:byteStart+ircLen] == sp.irc &&
				dp[i*cols+j] == ircLen+dp[(i+1)*cols+(j+sr)] {
				flushUnmatched()
				b.WriteString(sp.raw)

				i++
				j += sr

				continue
			}
		}

		if dp[i*cols+j] == dp[(i+1)*cols+j] {
			i++

			continue
		}

		unmatched.WriteString(newIRC[offsets[j]:offsets[j+1]])
		j++
	}

	if j < m {
		unmatched.WriteString(newIRC[offsets[j]:])
	}

	flushUnmatched()

	return b.String()
}

// mergeTopicPrefixSuffix is an O(N+M) fallback for very large topics.
func mergeTopicPrefixSuffix(spans []topicSpan, newIRC string) string {
	prefSpans := 0
	prefBytes := 0

	for prefSpans < len(spans) {
		irc := spans[prefSpans].irc
		if irc == "" || !strings.HasPrefix(newIRC[prefBytes:], irc) {
			break
		}

		prefBytes += len(irc)
		prefSpans++
	}

	suffSpans := len(spans)
	suffBytes := len(newIRC)

	for suffSpans > prefSpans {
		irc := spans[suffSpans-1].irc
		if irc == "" || suffBytes-len(irc) < prefBytes || !strings.HasSuffix(newIRC[:suffBytes], irc) {
			break
		}

		suffBytes -= len(irc)
		suffSpans--
	}

	var b strings.Builder

	b.Grow(len(newIRC) + 32)

	for k := range prefSpans {
		b.WriteString(spans[k].raw)
	}

	b.WriteString(stripIRCFormatting(newIRC[prefBytes:suffBytes]))

	for k := suffSpans; k < len(spans); k++ {
		b.WriteString(spans[k].raw)
	}

	return b.String()
}

// stripIRCFormatting removes IRC formatting/color control codes from s
// without converting them to Markdown.
func stripIRCFormatting(s string) string {
	if !strings.ContainsAny(s, "\x02\x03\x04\x0f\x11\x16\x1d\x1e\x1f") {
		return s
	}

	if strings.Contains(s, "\x03") {
		s = stripIrcColors(s)
	}

	if strings.Contains(s, "\x04") {
		s = stripHexColors(s)
	}

	if !strings.ContainsAny(s, "\x02\x0f\x11\x16\x1d\x1e\x1f") {
		return s
	}

	var b strings.Builder

	b.Grow(len(s))

	for i := range len(s) {
		switch s[i] {
		case '\x02', '\x0f', '\x11', '\x16', '\x1d', '\x1e', '\x1f':
			continue
		default:
			b.WriteByte(s[i])
		}
	}

	return b.String()
}
