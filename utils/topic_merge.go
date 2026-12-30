package utils

import (
	"strings"
	"sync"
)

type topicSpan struct {
	raw        string
	irc        string
	linkAnchor int // for zero-width raw delimiters (irc == ""), index of the paired "](" span; -1 otherwise
}

type topicMergeScratch struct {
	spans      []topicSpan
	offsets    []int
	spanTokens []int
	matchedJ   []int
	dp         []int
}

var topicMergeScratchPool = sync.Pool{
	New: func() any {
		return &topicMergeScratch{
			spans:      make([]topicSpan, 0, stackSpanCap),
			offsets:    make([]int, 0, stackTokenCap),
			spanTokens: make([]int, 0, stackSpanCap),
			matchedJ:   make([]int, 0, stackSpanCap),
			dp:         make([]int, 0, stackDPCap),
		}
	},
}

func getTopicMergeScratch() *topicMergeScratch {
	if s, ok := topicMergeScratchPool.Get().(*topicMergeScratch); ok {
		return s
	}

	return &topicMergeScratch{
		spans:      make([]topicSpan, 0, stackSpanCap),
		offsets:    make([]int, 0, stackTokenCap),
		spanTokens: make([]int, 0, stackSpanCap),
		matchedJ:   make([]int, 0, stackSpanCap),
		dp:         make([]int, 0, stackDPCap),
	}
}

const (
	maxTopicDiffCells   = 1_000_000
	stackSpanCap        = 256
	stackTokenCap       = 256
	stackDPCap          = 1024
	maxPooledTopicSpans = 2048
	maxPooledTopicDP    = 16 * 1024
)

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

	scratch := getTopicMergeScratch()
	defer func() {
		if cap(scratch.dp) > maxPooledTopicDP || cap(scratch.spans) > maxPooledTopicSpans || cap(scratch.offsets) > maxPooledTopicSpans {
			return
		}

		clear(scratch.spans)
		scratch.spans = scratch.spans[:0]
		topicMergeScratchPool.Put(scratch)
	}()

	scratch.spans = alignTopicSpans(rawOld, ircOld, opts, scratch.spans[:0])

	return diffAndMergeTopic(scratch, newIRC)
}

func formatTopicInlineWithOuter(raw, outerOpen, outerClose string, opts ProcessMessageOpts) string {
	if raw == "" {
		return ""
	}

	var topic string
	if opts.DisableMarkdown {
		topic = raw
		if !opts.DisableEmoji {
			topic = EmojiReplaceAliases(topic, opts.CustomEmoji)
		}
	} else {
		topic = formatInlineMarkdownWithOuter(raw, opts.InlineCodeChar, opts.LinkText, opts.LinkURL, outerOpen, outerClose, false, opts.Unicode, opts.DisableEmoji, opts.CustomEmoji)
	}

	if !strings.ContainsAny(topic, "\r\n") {
		return topic
	}

	topic = strings.ReplaceAll(topic, "\r", " ")
	topic = strings.ReplaceAll(topic, "\n", " ")

	return topic
}

func consumeReopenedOuter(irc string, pos int, outerToggles uint8, outerColor string) int {
	if outerToggles != 0 {
		var toggleBuf [4]byte

		reopen := appendIRCToggles(toggleBuf[:0], outerToggles)
		if nextPos, ok := consumePrefix(irc, pos, string(reopen)); ok {
			pos = nextPos
		}
	}

	if outerColor != "" {
		if nextPos, ok := consumePrefix(irc, pos, outerColor); ok {
			pos = nextPos
			if strings.HasPrefix(irc[pos:], "\x02\x02") &&
				needsColorOpenGuard(outerColor, irc[pos+2:]) {
				pos += 2
			}
		}
	}

	return pos
}

func matchInlineCodeSpan(rawOld, ircOld string, i, j int, outerToggles uint8, outerColor string, opts ProcessMessageOpts, spans []topicSpan) ([]topicSpan, int, int, bool) {
	code, nextIdx, ok := parseCodeSpan(rawOld, i)
	if !ok {
		return spans, 0, 0, false
	}

	runLen := 1
	for i+runLen < len(rawOld) && rawOld[i+runLen] == '`' {
		runLen++
	}

	codeStart, codeEnd := inlineCodeDelims(opts.InlineCodeChar)

	pos, matchedStart := consumePrefix(ircOld, j, codeStart)
	if !matchedStart {
		return spans, 0, 0, false
	}

	if !strings.HasPrefix(ircOld[pos:], code) {
		return spans, 0, 0, false
	}

	pos += len(code)

	endStart := pos

	pos, matchedEnd := consumePrefix(ircOld, pos, codeEnd)
	if !matchedEnd {
		return spans, 0, 0, false
	}

	pos = consumeReopenedOuter(ircOld, pos, outerToggles, outerColor)
	endIRC := ircOld[endStart:pos]

	rawInner := rawOld[i+runLen : nextIdx-runLen]
	spans = append(spans, topicSpan{raw: rawOld[i : i+runLen], irc: codeStart, linkAnchor: -1})

	if rawInner == code {
		for k := 0; k < len(code); {
			n := utf8CharLen(code[k])
			if k+n > len(code) {
				n = 1
			}

			s := code[k : k+n]
			spans = append(spans, topicSpan{raw: s, irc: s, linkAnchor: -1})
			k += n
		}
	} else {
		// CommonMark stripped single leading+trailing spaces from code span.
		spans = append(spans, topicSpan{raw: rawInner, irc: code, linkAnchor: -1})
	}

	spans = append(spans, topicSpan{raw: rawOld[nextIdx-runLen : nextIdx], irc: endIRC, linkAnchor: -1})

	return spans, nextIdx - i, pos - j, true
}

func alignTopicSpans(rawOld, ircOld string, opts ProcessMessageOpts, spans []topicSpan) []topicSpan {
	return alignTopicSpansWithOuter(rawOld, ircOld, 0, "", opts, spans)
}

// alignTopicSpansWithOuter decomposes rawOld and ircOld into aligned (raw, irc) spans
// such that concatenating all raw fields equals rawOld and concatenating all
// irc fields equals ircOld. All spans slice directly into rawOld/ircOld with
// zero string allocations.
//
//nolint:funlen,gocyclo,gocognit
func alignTopicSpansWithOuter(rawOld, ircOld string, outerToggles uint8, outerColor string, opts ProcessMessageOpts, spans []topicSpan) []topicSpan {
	i := 0
	j := 0
	lastCloseBracket := strings.LastIndexByte(rawOld, ']')
	nextCloseBracket := -1
	pm := newParenMatcher(rawOld)
	inCodeTicks := 0
	activeToggles := outerToggles

	for i < len(rawOld) && j < len(ircOld) {
		// 1. Newlines flattened to spaces.
		if (rawOld[i] == '\r' || rawOld[i] == '\n') && ircOld[j] == ' ' {
			spans = append(spans, topicSpan{raw: rawOld[i : i+1], irc: " ", linkAnchor: -1})
			i++
			j++

			continue
		}

		// 1b. Full inline code span (`...`): align body verbatim so backslash escapes,
		// emphasis, and :emoji: inside code spans are never misinterpreted.
		if !opts.DisableMarkdown && inCodeTicks == 0 && rawOld[i] == '`' {
			if nextSpans, rawConsumed, ircConsumed, ok := matchInlineCodeSpan(rawOld, ircOld, i, j, activeToggles, outerColor, opts, spans); ok {
				spans = nextSpans
				i += rawConsumed
				j += ircConsumed

				continue
			}
		}

		// 2. Backslash-escaped Markdown punctuation (e.g. \* -> *).
		if !opts.DisableMarkdown && inCodeTicks == 0 && rawOld[i] == '\\' && i+1 < len(rawOld) && rawOld[i+1] == ircOld[j] {
			spans = append(spans, topicSpan{raw: rawOld[i : i+2], irc: ircOld[j : j+1], linkAnchor: -1})
			i += 2
			j++

			continue
		}

		// 3. Emoji alias :name: -> rendered emoji.
		if !opts.DisableEmoji && inCodeTicks == 0 && rawOld[i] == ':' {
			if end := findEmojiAliasEnd(rawOld, i); end > i {
				rawAlias := rawOld[i:end]

				if rendered, ok := EmojiFromAlias(rawAlias, opts.CustomEmoji); ok && strings.HasPrefix(ircOld[j:], rendered) {
					spans = append(spans, topicSpan{raw: rawAlias, irc: ircOld[j : j+len(rendered)], linkAnchor: -1})
					i = end
					j += len(rendered)

					continue
				}
			}
		}

		// 4. Markdown links [text](url) and images ![alt](url).
		if !opts.DisableMarkdown && inCodeTicks == 0 && i < lastCloseBracket && i < pm.lastClose && isMarkdownLinkStart(rawOld, i) {
			nextCloseBracket = advanceNextCloseBracket(rawOld, i, nextCloseBracket)

			if nextCloseBracket < len(rawOld) {
				if nextSpans, rawConsumed, ircConsumed, ok := matchMarkdownLinkSpans(rawOld[i:], ircOld[j:], i, nextCloseBracket-i, &pm, opts, spans); ok {
					spans = nextSpans
					i += rawConsumed
					j += ircConsumed

					continue
				}
			}
		}

		// 5. Markdown emphasis / inline code delimiters.
		if !opts.DisableMarkdown {
			if rawDel, ircDel, ok := matchMarkdownDelimiter(rawOld[i:], ircOld[j:], opts); ok {
				inCodeTicks = updateCodeTicks(inCodeTicks, rawDel)
				if rawDel[0] != '`' && len(ircDel) == 1 {
					activeToggles ^= ircToggleBit(ircDel[0])
				}

				spans = append(spans, topicSpan{raw: rawDel, irc: ircDel, linkAnchor: -1})
				i += len(rawDel)
				j += len(ircDel)

				continue
			}
		}

		// 6. Identical character/byte in rawOld and ircOld.
		if rawOld[i] == ircOld[j] {
			n := utf8CharLen(rawOld[i])
			if i+n <= len(rawOld) && j+n <= len(ircOld) && rawOld[i:i+n] == ircOld[j:j+n] {
				s := rawOld[i : i+n]
				spans = append(spans, topicSpan{raw: s, irc: s, linkAnchor: -1})
				i += n
				j += n

				continue
			}
		}

		// 7. Fallback: resync at the next matching character so any unhandled
		// transformation (e.g. unicode arrows, blockquotes) is kept as one span,
		// including the matching displayed character when nextJ == j.
		nextI, nextJ := resyncTopicStrings(rawOld, ircOld, i, j)
		spans = append(spans, topicSpan{raw: rawOld[i:nextI], irc: ircOld[j:nextJ], linkAnchor: -1})
		i = nextI
		j = nextJ
	}

	if i < len(rawOld) || j < len(ircOld) {
		spans = append(spans, topicSpan{raw: rawOld[i:], irc: ircOld[j:], linkAnchor: -1})
	}

	return spans
}

// utf8CharLen returns the byte length of the UTF-8 character starting with lead byte b.
func utf8CharLen(b byte) int {
	switch {
	case b < 0x80:
		return 1
	case b&0xe0 == 0xc0:
		return 2
	case b&0xf0 == 0xe0:
		return 3
	case b&0xf8 == 0xf0:
		return 4
	default:
		return 1
	}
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

func consumePrefix(s string, pos int, prefix string) (int, bool) {
	if !strings.HasPrefix(s[pos:], prefix) {
		return pos, false
	}

	return pos + len(prefix), true
}

func updateCodeTicks(inCodeTicks int, rawDel string) int {
	if rawDel[0] != '`' {
		return inCodeTicks
	}

	if inCodeTicks == 0 {
		return len(rawDel)
	}

	if len(rawDel) == inCodeTicks {
		return 0
	}

	return inCodeTicks
}

func consumeLinkSep(irc string, pos int, lf linkFormat, urlRaw string) (int, bool) {
	if lf.parenOpen == "" {
		return consumePrefixes(irc, pos, lf.urlOpen, "(")
	}

	var firstURLByte byte
	if len(urlRaw) > 0 {
		firstURLByte = urlRaw[0]
	}

	pos, ok := consumePrefixes(irc, pos, lf.parenOpen, "(", lf.parenClose)
	if !ok {
		return pos, false
	}

	if lf.urlOpen == "" && needsColorResetGuard(lf.parenClose, firstURLByte) {
		pos, ok = consumePrefix(irc, pos, "\x02\x02")
		if !ok {
			return pos, false
		}
	}

	pos, ok = consumePrefix(irc, pos, lf.urlOpen)
	if !ok {
		return pos, false
	}

	if lf.urlOpen != "" && needsColorOpenGuard(lf.urlOpen, urlRaw) {
		return consumePrefix(irc, pos, "\x02\x02")
	}

	return pos, true
}

func consumeLinkClose(irc string, pos int, lf linkFormat) (int, bool) {
	closeCode := lf.urlClose
	if lf.parenOpen != "" {
		var ok bool

		pos, ok = consumePrefixes(irc, pos, lf.urlClose, lf.parenOpen, ")", lf.parenClose)
		if !ok {
			return pos, false
		}

		closeCode = lf.parenClose
	} else {
		var ok bool

		pos, ok = consumePrefixes(irc, pos, ")", lf.urlClose)
		if !ok {
			return pos, false
		}
	}

	if strings.HasPrefix(irc[pos:], "\x02\x02") && needsColorResetGuard(closeCode, byteAt(irc, pos+2)) {
		return pos + 2, true
	}

	if needsColorResetGuard(closeCode, byteAt(irc, pos)) {
		return pos, false
	}

	return pos, true
}

func consumePrefixes(s string, pos int, prefixes ...string) (int, bool) {
	var ok bool

	for _, p := range prefixes {
		pos, ok = consumePrefix(s, pos, p)
		if !ok {
			return pos, false
		}
	}

	return pos, true
}

func isMarkdownLinkStart(s string, i int) bool {
	return s[i] == '[' || (s[i] == '!' && i+1 < len(s) && s[i+1] == '[')
}

func advanceNextCloseBracket(rawOld string, i, nextCloseBracket int) int {
	openBracket := i
	if rawOld[i] == '!' {
		openBracket = i + 1
	}

	if nextCloseBracket > openBracket {
		return nextCloseBracket
	}

	if off := strings.IndexByte(rawOld[openBracket+1:], ']'); off >= 0 {
		return openBracket + 1 + off
	}

	return len(rawOld)
}

// matchMarkdownLinkSpans aligns a markdown link [label](url) or image
// ![alt](url) at the start of raw against irc by mirroring writeLinkOrImage
// directly against irc with zero intermediate string allocations.
//
//nolint:funlen,gocyclo,gocognit
func matchMarkdownLinkSpans(raw, irc string, rawOffset, closeBracket int, pm *parenMatcher, opts ProcessMessageOpts, out []topicSpan) ([]topicSpan, int, int, bool) {
	isImage := strings.HasPrefix(raw, "![")

	openBracket := 0
	if isImage {
		openBracket = 1
	}

	if closeBracket <= openBracket || closeBracket+1 >= len(raw) || raw[closeBracket+1] != '(' {
		return out, 0, 0, false
	}

	closeParenAbs := pm.match(rawOffset + closeBracket + 1)
	if closeParenAbs == -1 {
		return out, 0, 0, false
	}

	closeParen := closeParenAbs - rawOffset

	rawConsumed := closeParen + 1
	labelRaw := raw[openBracket+1 : closeBracket]
	urlRaw := raw[closeBracket+2 : closeParen]

	if urlRaw == "" || (!isImage && labelRaw == "") || strings.IndexByte(labelRaw, '[') >= 0 {
		return out, 0, 0, false
	}

	// Handle redundant links [url](url) rendered directly as url without parens.
	if !isImage && isRedundantLinkLabel(labelRaw, urlRaw) {
		if strings.HasPrefix(irc, urlRaw) {
			return append(out, topicSpan{raw: raw[:rawConsumed], irc: irc[:len(urlRaw)], linkAnchor: -1}), rawConsumed, len(urlRaw), true
		}

		return out, 0, 0, false
	}

	lf := makeLinkFormat(opts.LinkText, opts.LinkURL)

	pos, ok := consumePrefix(irc, 0, lf.textOpen)
	if !ok {
		return out, 0, 0, false
	}

	if isImage {
		pos, ok = consumePrefix(irc, pos, imageLabelPrefix(opts.Unicode, labelRaw != ""))
		if !ok {
			return out, 0, 0, false
		}
	}

	labelStart, pos, ok := matchLinkLabelIRC(irc, pos, labelRaw, isImage, lf, opts)
	if !ok {
		return out, 0, 0, false
	}

	openIRC := irc[:labelStart]
	labelEnd := pos
	sepStart := pos

	if isImage && labelRaw != "" {
		pos, ok = consumePrefix(irc, pos, "]")
		if !ok {
			return out, 0, 0, false
		}
	}

	if pos, ok = consumePrefix(irc, pos, lf.textClose); !ok {
		// restoreTokens consumes trailing toggle/color closes already cleared by
		// an inline-code \x0f reset at the end of a non-image link label.
		labelRendered := irc[labelStart:labelEnd]
		if isImage || strings.IndexByte(labelRendered, '\x0f') < 0 || hasOpenIRCFormatting(labelRendered) {
			return out, 0, 0, false
		}
	}

	if pos, ok = consumePrefix(irc, pos, "\u00a0"); !ok {
		return out, 0, 0, false
	}

	// Mirror writeLinkOrImage's parenOpen branch exactly.
	if pos, ok = consumeLinkSep(irc, pos, lf, urlRaw); !ok {
		return out, 0, 0, false
	}

	sepIRC := irc[sepStart:pos]

	if pos, ok = consumePrefix(irc, pos, urlRaw); !ok {
		return out, 0, 0, false
	}

	closeStart := pos

	if pos, ok = consumeLinkClose(irc, pos, lf); !ok {
		return out, 0, 0, false
	}

	closeIRC := irc[closeStart:pos]

	openRaw := "["
	if isImage {
		openRaw = "!["
	}

	openIdx := len(out)
	out = append(out, topicSpan{raw: openRaw, irc: openIRC, linkAnchor: -1})

	if labelRaw != "" {
		out = alignTopicSpansWithOuter(labelRaw, irc[labelStart:labelEnd], ircToggleMask(lf.textOpen), extractTrailingColorCode(lf.textOpen), opts, out)
	}

	sepIdx := len(out)
	out[openIdx].linkAnchor = sepIdx

	out = append(out, topicSpan{raw: "](", irc: sepIRC, linkAnchor: -1})

	for k := 0; k < len(urlRaw); {
		n := utf8CharLen(urlRaw[k])
		if k+n > len(urlRaw) {
			n = 1
		}

		s := urlRaw[k : k+n]
		out = append(out, topicSpan{raw: s, irc: s, linkAnchor: -1})
		k += n
	}

	out = append(out, topicSpan{raw: ")", irc: closeIRC, linkAnchor: -1})

	return out, rawConsumed, pos, true
}

func matchLinkLabelIRC(irc string, pos int, labelRaw string, isImage bool, lf linkFormat, opts ProcessMessageOpts) (int, int, bool) {
	if labelRaw == "" {
		return pos, pos, true
	}

	// Fast path: plain label (with optional opening color guard) matches verbatim.
	if !isImage && needsColorOpenGuard(lf.textOpen, labelRaw) {
		if afterGuard, ok := consumePrefix(irc, pos, "\x02\x02"); ok && strings.HasPrefix(irc[afterGuard:], labelRaw) {
			return afterGuard, afterGuard + len(labelRaw), true
		}
	} else if strings.HasPrefix(irc[pos:], labelRaw) {
		return pos, pos + len(labelRaw), true
	}

	full := formatTopicInlineWithOuter(labelRaw, lf.textOpen, lf.textClose, opts)
	full = strings.TrimPrefix(full, lf.textOpen)
	labelIRC := strings.TrimSuffix(full, lf.textClose)

	var ok bool
	if !isImage && needsColorOpenGuard(lf.textOpen, labelIRC) {
		pos, ok = consumePrefix(irc, pos, "\x02\x02")
		if !ok {
			return pos, pos, false
		}
	}

	labelStart := pos

	pos, ok = consumePrefix(irc, pos, labelIRC)
	if !ok {
		return labelStart, pos, false
	}

	return labelStart, pos, true
}

//nolint:gocyclo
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
		n := 1
		for n < len(raw) && raw[n] == '`' {
			n++
		}

		codeStart, codeEnd := inlineCodeDelims(opts.InlineCodeChar)
		if strings.HasPrefix(irc, codeStart) {
			return raw[:n], codeStart, true
		}

		if strings.HasPrefix(irc, codeEnd) {
			return raw[:n], codeEnd, true
		}
	}

	return "", "", false
}

func resyncTopicStrings(rawOld, ircOld string, i, j int) (int, int) {
	step := utf8CharLen(rawOld[i])

	for ni := i + step; ni < len(rawOld); {
		sz := utf8CharLen(rawOld[ni])
		if ni+sz > len(rawOld) {
			sz = 1
		}

		ch := rawOld[ni : ni+sz]
		windowEnd := min(j+63+sz, len(ircOld))

		if idx := strings.Index(ircOld[j:windowEnd], ch); idx >= 0 {
			// If idx == 0, include the matching character so the span has non-empty irc.
			if idx == 0 {
				return ni + sz, j + sz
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
		n := utf8CharLen(s[pos])
		if pos+n > len(s) {
			return pos + 1
		}

		return pos + n
	}
}

// isIRCTokenBoundary reports whether byte offset pos in s lies on a complete
// IRC token boundary rather than inside an \x03 or \x04 color parameter.
func isIRCTokenBoundary(s string, pos int) bool {
	if pos <= 0 || pos >= len(s) {
		return true
	}

	start := max(pos-14, 0)

	for k := pos - 1; k >= start; k-- {
		if s[k] == '\x03' || s[k] == '\x04' {
			return nextIRCTokenEnd(s, k) <= pos
		}
	}

	return true
}

func countIRCTokens(s string) int {
	count := 0

	for pos := 0; pos < len(s); {
		pos = nextIRCTokenEnd(s, pos)
		count++
	}

	return count
}

// diffAndMergeTopic aligns spans (whose irc fields form ircOld) against newIRC.
// It first trims common prefix and suffix spans so typical localized edits
// run LCS on only the small changed middle using stack-allocated buffers.
//
//nolint:funlen,gocyclo,gocognit
func diffAndMergeTopic(scratch *topicMergeScratch, newIRC string) string {
	spans := scratch.spans

	totalSpans := len(spans)
	if totalSpans == 0 {
		return stripIRCFormatting(newIRC)
	}

	// 1. Trim common prefix on complete IRC token boundaries (stopping before
	// any zero-width span whose anchor has not yet been verified).
	prefSpans := 0
	prefBytes := 0

	for prefSpans < totalSpans {
		irc := spans[prefSpans].irc
		if irc == "" || !strings.HasPrefix(newIRC[prefBytes:], irc) ||
			!isIRCTokenBoundary(newIRC, prefBytes+len(irc)) {
			break
		}

		prefBytes += len(irc)
		prefSpans++
	}

	// 2. Trim common suffix on complete IRC token boundaries.
	suffSpans := totalSpans
	suffBytes := len(newIRC)

	for suffSpans > prefSpans {
		irc := spans[suffSpans-1].irc
		if irc == "" || suffBytes-len(irc) < prefBytes ||
			!strings.HasSuffix(newIRC[:suffBytes], irc) ||
			!isIRCTokenBoundary(newIRC, suffBytes-len(irc)) {
			break
		}

		suffBytes -= len(irc)
		suffSpans--
	}

	midSpans := spans[prefSpans:suffSpans]
	midIRC := newIRC[prefBytes:suffBytes]

	// Fast path: no middle spans left (pure insertion in the middle) or no
	// middle IRC left (pure deletion in the middle).
	if len(midSpans) == 0 || midIRC == "" {
		return buildMergedTopic(spans, prefSpans, suffSpans, midIRC, nil)
	}

	// Build indivisible IRC token boundaries for midIRC.
	offsets := scratch.offsets[:0]
	for pos := 0; pos < len(midIRC); {
		offsets = append(offsets, pos)
		pos = nextIRCTokenEnd(midIRC, pos)
	}

	offsets = append(offsets, len(midIRC))
	scratch.offsets = offsets

	n := len(midSpans)
	m := len(offsets) - 1

	if m > 0 && n > maxTopicDiffCells/m {
		return buildMergedTopic(spans, prefSpans, suffSpans, midIRC, nil)
	}

	if cap(scratch.spanTokens) < n {
		scratch.spanTokens = make([]int, n)
	}

	spanTokens := scratch.spanTokens[:n]
	for i, sp := range midSpans {
		spanTokens[i] = countIRCTokens(sp.irc)
	}

	cols := m + 1
	dpSize := (n + 1) * cols

	if cap(scratch.dp) < dpSize {
		scratch.dp = make([]int, dpSize)
	}

	dp := scratch.dp[:dpSize]
	clear(dp)

	for i := n - 1; i >= 0; i-- {
		sp := midSpans[i]
		st := spanTokens[i]
		ircLen := len(sp.irc)

		for j := m - 1; j >= 0; j-- {
			best := dp[(i+1)*cols+j]
			if v := dp[i*cols+(j+1)]; v > best {
				best = v
			}

			if st > 0 && j+st <= m {
				byteStart := offsets[j]
				if offsets[j+st] == byteStart+ircLen && midIRC[byteStart:byteStart+ircLen] == sp.irc {
					if v := ircLen + dp[(i+1)*cols+(j+st)]; v > best {
						best = v
					}
				}
			}

			dp[i*cols+j] = best
		}
	}

	if cap(scratch.matchedJ) < n {
		scratch.matchedJ = make([]int, n)
	}

	matchedJ := scratch.matchedJ[:n]
	for k := range matchedJ {
		matchedJ[k] = -1
	}

	i := 0
	j := 0

	for i < n && j < m {
		sp := midSpans[i]
		st := spanTokens[i]
		ircLen := len(sp.irc)

		if st > 0 && j+st <= m {
			byteStart := offsets[j]
			if offsets[j+st] == byteStart+ircLen && midIRC[byteStart:byteStart+ircLen] == sp.irc &&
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

	spanMatched := func(absIdx int) bool {
		if absIdx < 0 || absIdx >= totalSpans {
			return false
		}

		if absIdx < prefSpans || absIdx >= suffSpans {
			return true
		}

		return matchedJ[absIdx-prefSpans] >= 0
	}

	// Reconstruct the full merged raw topic in a single builder allocation.
	var b strings.Builder

	b.Grow(len(newIRC) + 32)

	for k := range prefSpans {
		sp := spans[k]
		if sp.linkAnchor >= 0 && !spanMatched(sp.linkAnchor) {
			continue
		}

		b.WriteString(sp.raw)
	}

	unmatchedStart := -1
	flushUnmatched := func(end int) {
		if unmatchedStart >= 0 && end > unmatchedStart {
			writeStrippedIRC(&b, midIRC[unmatchedStart:end])
			unmatchedStart = -1
		}
	}

	i = 0
	j = 0

	for i < n && j < m {
		sp := midSpans[i]

		if sp.irc == "" {
			// Emit zero-width raw delimiter (e.g. "[") only when its paired
			// link structure ("](") survived the edit.
			if sp.linkAnchor >= 0 && spanMatched(sp.linkAnchor) {
				flushUnmatched(offsets[j])
				b.WriteString(sp.raw)
			}

			i++

			continue
		}

		if matchedJ[i] == j {
			flushUnmatched(offsets[j])

			if sp.linkAnchor >= 0 && !spanMatched(sp.linkAnchor) {
				i++
				j += spanTokens[i-1]

				continue
			}

			// Avoid restoring an isolated newline -> space transformation when
			// neither neighbor matched, so complete replacements don't inherit
			// old newlines.
			absIdx := prefSpans + i
			if sp.irc == " " && sp.raw != " " &&
				!spanMatched(absIdx-1) && !spanMatched(absIdx+1) {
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

		flushUnmatched(len(midIRC))
	} else if unmatchedStart >= 0 {
		flushUnmatched(offsets[j])
	}

	for ; i < n; i++ {
		sp := midSpans[i]
		if sp.irc == "" && sp.linkAnchor >= 0 && spanMatched(sp.linkAnchor) {
			b.WriteString(sp.raw)
		}
	}

	for k := suffSpans; k < totalSpans; k++ {
		sp := spans[k]
		if sp.linkAnchor >= 0 && !spanMatched(sp.linkAnchor) {
			continue
		}

		b.WriteString(sp.raw)
	}

	return b.String()
}

//nolint:gocyclo
func buildMergedTopic(spans []topicSpan, prefSpans, suffSpans int, midIRC string, matchedJ []int) string {
	totalSpans := len(spans)

	spanMatched := func(absIdx int) bool {
		if absIdx < 0 || absIdx >= totalSpans {
			return false
		}

		if absIdx < prefSpans || absIdx >= suffSpans {
			return true
		}

		return matchedJ != nil && matchedJ[absIdx-prefSpans] >= 0
	}

	totalLen := len(midIRC)
	for k := range prefSpans {
		totalLen += len(spans[k].raw)
	}

	for k := suffSpans; k < totalSpans; k++ {
		totalLen += len(spans[k].raw)
	}

	var b strings.Builder

	b.Grow(totalLen)

	for k := range prefSpans {
		sp := spans[k]
		if sp.linkAnchor >= 0 && !spanMatched(sp.linkAnchor) {
			continue
		}

		b.WriteString(sp.raw)
	}

	// Preserve any zero-width opening delimiters in the deleted middle whose
	// paired link structure survived in the suffix.
	for k := prefSpans; k < suffSpans; k++ {
		sp := spans[k]
		if sp.irc == "" && sp.linkAnchor >= 0 && spanMatched(sp.linkAnchor) {
			b.WriteString(sp.raw)
		}
	}

	writeStrippedIRC(&b, midIRC)

	for k := suffSpans; k < totalSpans; k++ {
		sp := spans[k]
		if sp.linkAnchor >= 0 && !spanMatched(sp.linkAnchor) {
			continue
		}

		b.WriteString(sp.raw)
	}

	return b.String()
}

// StripIRCFormatting removes IRC formatting/color control codes from s
// in a single pass without converting them to Markdown.
func StripIRCFormatting(s string) string {
	return stripIRCFormatting(s)
}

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
