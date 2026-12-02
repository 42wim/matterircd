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
	if !strings.ContainsAny(topic, "\r\n") {
		return topic
	}

	topic = strings.ReplaceAll(topic, "\r", " ")
	topic = strings.ReplaceAll(topic, "\n", " ")

	return topic
}

// MergeTopicEdit reconciles an IRC-edited topic (newIRC) against the server's
// current raw topic (rawOld). Unchanged portions—including Markdown formatting
// wrappers, links, images, emoji aliases, and newlines—are preserved from rawOld,
// while newly typed or edited portions are kept as-is (with any stray IRC
// control codes stripped) so users can write Markdown and :emoji: directly in /topic.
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

	var spanBuf [64]topicSpan

	spans := alignTopicSpans(rawOld, ircOld, opts, spanBuf[:0])

	return diffAndMergeTopic(spans, newIRC)
}

// alignTopicSpans decomposes rawOld and ircOld into aligned (raw, irc) spans
// such that concatenating all raw fields equals rawOld and concatenating all
// irc fields equals ircOld.
//
//nolint:funlen,gocyclo,gocognit
func alignTopicSpans(rawOld, ircOld string, opts ProcessMessageOpts, spans []topicSpan) []topicSpan {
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

		// 2. Backslash-escaped Markdown punctuation (e.g. \* -> *).
		if !opts.DisableMarkdown && rawOld[i] == '\\' && i+1 < len(rawOld) && rawOld[i+1] == ircOld[j] {
			spans = append(spans, topicSpan{raw: rawOld[i : i+2], irc: ircOld[j : j+1]})
			i += 2
			j++

			continue
		}

		// 3. Emoji alias :name: -> rendered emoji.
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

		// 4. Markdown links [text](url) and images ![alt](url).
		if !opts.DisableMarkdown && (rawOld[i] == '[' || (rawOld[i] == '!' && i+1 < len(rawOld) && rawOld[i+1] == '[')) {
			if nextSpans, rawConsumed, ircConsumed, ok := matchMarkdownLinkSpans(rawOld[i:], ircOld[j:], opts, spans); ok {
				spans = nextSpans
				i += rawConsumed
				j += ircConsumed

				continue
			}
		}

		// 5. Markdown emphasis / inline code delimiters.
		if !opts.DisableMarkdown {
			if rawDel, ircDel, ok := matchMarkdownDelimiter(rawOld[i:], ircOld[j:], opts); ok {
				spans = append(spans, topicSpan{raw: rawDel, irc: ircDel})
				i += len(rawDel)
				j += len(ircDel)

				continue
			}
		}

		// 6. Identical rune in rawOld and ircOld.
		rRaw, rawSize := utf8.DecodeRuneInString(rawOld[i:])
		rIRC, ircSize := utf8.DecodeRuneInString(ircOld[j:])

		if rRaw == rIRC {
			s := rawOld[i : i+rawSize]
			spans = append(spans, topicSpan{raw: s, irc: s})
			i += rawSize
			j += ircSize

			continue
		}

		// 7. Fallback: resync at the next matching rune so any unhandled
		// transformation (e.g. unicode arrows, blockquotes) is kept as one span,
		// including the matching displayed rune when nextJ == j.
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
// delimiter spans and inner label/url spans using the exact linkFormat offsets
// so edits inside the label or URL preserve the surrounding Markdown syntax.
//
//nolint:funlen,gocyclo
func matchMarkdownLinkSpans(raw, irc string, opts ProcessMessageOpts, out []topicSpan) ([]topicSpan, int, int, bool) {
	isImage := strings.HasPrefix(raw, "![")

	openBracket := 0
	if isImage {
		openBracket = 1
	}

	closeBracket := strings.IndexByte(raw[openBracket+1:], ']')
	if closeBracket == -1 {
		return out, 0, 0, false
	}

	closeBracket += openBracket + 1
	if closeBracket+1 >= len(raw) || raw[closeBracket+1] != '(' {
		return out, 0, 0, false
	}

	closeParen := findClosingParen(raw, closeBracket+2)
	if closeParen == -1 {
		return out, 0, 0, false
	}

	rawLink := raw[:closeParen+1]
	formattedLink := FormatTopic(rawLink, opts)

	if !strings.HasPrefix(irc, formattedLink) {
		return out, 0, 0, false
	}

	labelRaw := raw[openBracket+1 : closeBracket]
	urlRaw := raw[closeBracket+2 : closeParen]

	linkTextOpen := opts.LinkText
	parenOpen := ircLinkParenFormat(linkTextOpen)
	lf := linkFormat{
		textOpen:   linkTextOpen,
		textClose:  ircFormatClose(linkTextOpen),
		urlOpen:    opts.LinkURL,
		urlClose:   ircFormatClose(opts.LinkURL),
		parenOpen:  parenOpen,
		parenClose: ircFormatClose(parenOpen),
	}

	openRaw := "["
	openPrefix := lf.textOpen

	if isImage {
		openRaw = "!["

		if labelRaw != "" {
			openPrefix += "[image: "
		} else {
			openPrefix += "[image"
		}
	}

	labelIRC := FormatTopic(labelRaw, opts)
	labelStart := len(openPrefix)
	labelEnd := labelStart + len(labelIRC)

	closeLabelPrefix := lf.textClose
	if isImage {
		closeLabelPrefix = "]" + closeLabelPrefix
	}

	sepIRC := closeLabelPrefix + "\u00a0" + lf.parenOpen + "(" + lf.parenClose + lf.urlOpen
	urlStart := labelEnd + len(sepIRC)
	urlEnd := urlStart + len(urlRaw)

	if urlEnd > len(formattedLink) ||
		!strings.HasPrefix(formattedLink, openPrefix) ||
		formattedLink[labelStart:labelEnd] != labelIRC ||
		formattedLink[labelEnd:urlStart] != sepIRC ||
		formattedLink[urlStart:urlEnd] != urlRaw {
		return append(out, topicSpan{raw: rawLink, irc: formattedLink}), len(rawLink), len(formattedLink), true
	}

	out = append(out, topicSpan{raw: openRaw, irc: openPrefix})
	if labelRaw != "" {
		out = alignTopicSpans(labelRaw, labelIRC, opts, out)
	}

	out = append(out, topicSpan{raw: "](", irc: sepIRC})

	for _, r := range urlRaw {
		s := string(r)
		out = append(out, topicSpan{raw: s, irc: s})
	}

	out = append(out, topicSpan{raw: ")", irc: formattedLink[urlEnd:]})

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
	_, rawSize := utf8.DecodeRuneInString(rawOld[i:])

	for ni := i + rawSize; ni < len(rawOld); {
		r, sz := utf8.DecodeRuneInString(rawOld[ni:])
		if idx := strings.IndexRune(ircOld[j:], r); idx >= 0 && idx < 64 {
			// If idx == 0, include the matching rune so the span has non-empty irc.
			if idx == 0 {
				return ni + sz, j + utf8.RuneLen(r)
			}

			return ni, j + idx
		}

		ni += sz
	}

	return len(rawOld), len(ircOld)
}

// nextIRCTokenEnd returns the byte offset after the next indivisible IRC token
// starting at s[pos:]. Complete mIRC (\x03) and hex (\x04) color sequences
// with their parameters are treated as single tokens so digits inside color
// codes never match literal digits in the raw topic.
func nextIRCTokenEnd(s string, pos int) int {
	switch s[pos] {
	case '\x03':
		return skipIRCColorDigits(s, pos+1)
	case '\x04':
		return skipIRCHexDigits(s, pos+1)
	case '\x02', '\x0f', '\x11', '\x16', '\x1d', '\x1e', '\x1f':
		return pos + 1
	default:
		_, size := utf8.DecodeRuneInString(s[pos:])

		return pos + size
	}
}

func countIRCTokens(s string) int {
	count := 0

	for pos := 0; pos < len(s); {
		pos = nextIRCTokenEnd(s, pos)
		count++
	}

	return count
}

// diffAndMergeTopic aligns spans (whose irc fields form ircOld) against newIRC
// using LCS over spans and indivisible IRC token offsets. Matched spans emit
// span.raw; unmatched slices of newIRC emit stripIRCFormatting(slice).
//
//nolint:funlen,gocyclo,gocognit
func diffAndMergeTopic(spans []topicSpan, newIRC string) string {
	var offsetBuf [128]int

	offsets := offsetBuf[:0]

	for pos := 0; pos < len(newIRC); {
		offsets = append(offsets, pos)
		pos = nextIRCTokenEnd(newIRC, pos)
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

	var spanTokenBuf [64]int

	var spanTokens []int
	if n <= len(spanTokenBuf) {
		spanTokens = spanTokenBuf[:n]
	} else {
		spanTokens = make([]int, n)
	}

	for i, sp := range spans {
		spanTokens[i] = countIRCTokens(sp.irc)
	}

	// dp[i][j] = max matched IRC bytes between spans[i:] and newIRC[offsets[j]:].
	cols := m + 1
	dp := make([]int, (n+1)*cols)

	for i := n - 1; i >= 0; i-- {
		sp := spans[i]
		st := spanTokens[i]
		ircLen := len(sp.irc)

		for j := m - 1; j >= 0; j-- {
			best := dp[(i+1)*cols+j]
			if v := dp[i*cols+(j+1)]; v > best {
				best = v
			}

			if st > 0 && j+st <= m {
				byteStart := offsets[j]
				if byteStart+ircLen <= len(newIRC) && newIRC[byteStart:byteStart+ircLen] == sp.irc {
					if v := ircLen + dp[(i+1)*cols+(j+st)]; v > best {
						best = v
					}
				}
			}

			dp[i*cols+j] = best
		}
	}

	// Collect matched span indices so we can handle zero-width spans (e.g. "["
	// when MarkdownLinkText is empty) and isolated transformed spans (e.g. "\n"
	// -> " " without surrounding matched context).
	var matchedBuf [64]int

	var matchedJ []int
	if n <= len(matchedBuf) {
		matchedJ = matchedBuf[:n]
	} else {
		matchedJ = make([]int, n)
	}

	for k := range matchedJ {
		matchedJ[k] = -1
	}

	i := 0
	j := 0

	for i < n && j < m {
		sp := spans[i]
		st := spanTokens[i]
		ircLen := len(sp.irc)

		if st > 0 && j+st <= m {
			byteStart := offsets[j]
			if byteStart+ircLen <= len(newIRC) && newIRC[byteStart:byteStart+ircLen] == sp.irc &&
				dp[i*cols+j] == ircLen+dp[(i+1)*cols+(j+st)] {
				matchedJ[i] = j
				i++
				j += st

				continue
			}
		}

		if dp[i*cols+j] == dp[(i+1)*cols+j] {
			i++

			continue
		}

		j++
	}

	// Reconstruct the merged raw topic in a single builder pass.
	var b strings.Builder

	b.Grow(len(newIRC) + 32)

	unmatchedStart := -1
	flushUnmatched := func(end int) {
		if unmatchedStart >= 0 && end > unmatchedStart {
			writeStrippedIRC(&b, newIRC[unmatchedStart:end])
			unmatchedStart = -1
		}
	}

	i = 0
	j = 0

	for i < n && j < m {
		if spans[i].irc == "" {
			// Emit zero-width raw delimiter (e.g. "[") if an adjacent span matched.
			if (i > 0 && matchedJ[i-1] >= 0) || (i+1 < n && matchedJ[i+1] >= 0) {
				flushUnmatched(offsets[j])
				b.WriteString(spans[i].raw)
			}

			i++

			continue
		}

		if matchedJ[i] == j {
			sp := spans[i]

			flushUnmatched(offsets[j])

			// Avoid restoring an isolated newline -> space transformation when
			// neither neighbor matched, so complete replacements don't inherit
			// old newlines.
			if sp.irc == " " && sp.raw != " " &&
				(i == 0 || matchedJ[i-1] < 0) && (i+1 >= n || matchedJ[i+1] < 0) {
				b.WriteString(sp.irc)
			} else {
				b.WriteString(sp.raw)
			}

			i++
			j += spanTokens[i-1]

			continue
		}

		if dp[i*cols+j] == dp[(i+1)*cols+j] {
			i++

			continue
		}

		if unmatchedStart == -1 {
			unmatchedStart = offsets[j]
		}

		j++
	}

	if j < m {
		if unmatchedStart == -1 {
			unmatchedStart = offsets[j]
		}

		flushUnmatched(len(newIRC))
	} else if unmatchedStart >= 0 {
		flushUnmatched(offsets[j])
	}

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

	writeStrippedIRC(&b, newIRC[prefBytes:suffBytes])

	for k := suffSpans; k < len(spans); k++ {
		b.WriteString(spans[k].raw)
	}

	return b.String()
}

// stripIRCFormatting removes IRC formatting/color control codes from s
// in a single pass without converting them to Markdown.
func stripIRCFormatting(s string) string {
	if !strings.ContainsAny(s, "\x02\x03\x04\x0f\x11\x16\x1d\x1e\x1f") {
		return s
	}

	var b strings.Builder

	b.Grow(len(s))
	writeStrippedIRC(&b, s)

	return b.String()
}

func writeStrippedIRC(b *strings.Builder, s string) {
	for i := 0; i < len(s); {
		switch s[i] {
		case '\x03':
			i = skipIRCColorDigits(s, i+1)
		case '\x04':
			i = skipIRCHexDigits(s, i+1)
		case '\x02', '\x0f', '\x11', '\x16', '\x1d', '\x1e', '\x1f':
			i++
		default:
			b.WriteByte(s[i])

			i++
		}
	}
}
