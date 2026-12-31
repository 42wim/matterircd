package irckit

import (
	"math"
	"strings"

	"github.com/42wim/matterircd/utils"
)

const (
	// replyContextColorReserve reserves a small margin on lines that may be re-wrapped
	// at wire time so closing/reopening color codes fit within the wire budget.
	replyContextColorReserve = 12

	replyContextEndByte = utils.ReplyContextEndByte
	unicodeBellPrefix   = " (\U0001F514 "
)

// colorizeReaction colors the label and reply context of the text built by handleReactionEvent.
// It runs after message filtering so that MessageFilter rules keep matching the uncolored text.
// Empty colors leave their part as is.
func colorizeReaction(text, labelColor, contextColor string) string {
	if labelColor == "" && contextColor == "" {
		return text
	}

	trimmed, ok := strings.CutPrefix(text, "\x1d")
	if !ok {
		return text
	}

	label, rest, ok := strings.Cut(trimmed, ":")
	if !ok {
		return text
	}

	reaction, replyContext, ok := strings.Cut(rest, "\x1d")
	if !ok {
		return text
	}

	trimmedCtx := strings.TrimPrefix(replyContext, " ")
	colorCtx := contextColor != "" && trimmedCtx != ""

	if labelColor == "" && !colorCtx {
		return text
	}

	var b strings.Builder

	b.Grow(len(text) + len(labelColor) + len(contextColor) + 4)
	b.WriteByte('\x1d')

	if labelColor != "" {
		b.WriteString(labelColor)
		b.WriteString(label)
		b.WriteByte('\x03')
	} else {
		b.WriteString(label)
	}

	b.WriteByte(':')
	b.WriteString(reaction)
	b.WriteByte('\x1d')

	if colorCtx {
		b.WriteByte(' ')
		b.WriteString(contextColor)
		b.WriteString(trimmedCtx)
		b.WriteByte('\x03')
		b.WriteByte(replyContextEndByte)
	} else {
		b.WriteString(replyContext)
	}

	return b.String()
}

// trimReplyTrailers returns the end offset of text before trailing suffixes that
// may follow a reply context: action suffixes (\x1d(...)\x1d), mention/highlight
// suffixes ((@...), (🔔 ...), standalone (re ...)), AttachmentMarkerEnd, and CTCP \x01.
func trimReplyTrailers(text string) int {
	end := len(text)
	if end > 0 && text[end-1] == '\x01' {
		end--
	}

	for end > 0 {
		if strings.HasSuffix(text[:end], utils.AttachmentMarkerEnd) {
			end -= len(utils.AttachmentMarkerEnd)

			continue
		}

		if next, ok := trimActionSuffix(text[:end]); ok {
			end = next

			continue
		}

		if next, ok := trimParenTrailer(text[:end]); ok {
			end = next

			continue
		}

		break
	}

	return end
}

func trimActionSuffix(s string) (int, bool) {
	if !strings.HasSuffix(s, ")\x1d") {
		return 0, false
	}

	idx := strings.LastIndex(s[:len(s)-2], " \x1d(")
	if idx < 0 {
		return 0, false
	}

	if strings.IndexByte(s[idx+3:len(s)-2], '\x1d') >= 0 {
		return 0, false
	}

	return idx, true
}

func trimParenTrailer(s string) (int, bool) {
	if len(s) < 4 || s[len(s)-1] != ')' {
		return 0, false
	}

	openIdx := strings.LastIndexByte(s[:len(s)-1], '(')
	if openIdx <= 0 || s[openIdx-1] != ' ' {
		return 0, false
	}

	inner := s[openIdx+1 : len(s)-1]
	if strings.IndexByte(inner, ')') >= 0 {
		return 0, false
	}

	trailer := s[openIdx-1:]
	switch {
	case strings.HasPrefix(trailer, " (@"):
		return openIdx - 1, true
	case strings.HasPrefix(trailer, unicodeBellPrefix):
		return openIdx - 1, true
	case strings.HasPrefix(trailer, " (re ") && strings.IndexByte(inner, ':') < 0:
		return openIdx - 1, true
	default:
		return 0, false
	}
}

func isReplyContextOpener(s string) bool {
	if strings.HasPrefix(s, "(re: ") {
		return true
	}

	if strings.HasPrefix(s, "(re @") {
		return strings.IndexByte(s[5:], ':') > 0
	}

	if strings.HasPrefix(s, "(re ") {
		if colon := strings.IndexByte(s[4:], ':'); colon > 0 {
			return strings.Contains(s[4:4+colon], ", @")
		}
	}

	return false
}

func isReplyContextOpenerAt(text string, i, end int) bool {
	return (i == 0 || text[i-1] == ' ') && isReplyContextOpener(text[i:end])
}

// findReplyContextSpan returns the byte range [start, end) of a trailing quoted
// reply context "(re @user: msg)" / "(re: msg)" (including HighlightRepliedThreads
// merged tags like "(re tag, @user: msg)"), ignoring known trailing suffixes.
func findReplyContextSpan(text string) (int, int, bool) {
	if !strings.Contains(text, "(re") {
		return 0, 0, false
	}

	end := trimReplyTrailers(text)
	if end < 5 || text[end-1] != ')' {
		return 0, 0, false
	}

	depth := 0
	bestStart := -1
	bestDepth := math.MaxInt
	hitZero := false

	for i := end - 1; i >= 0; i-- {
		switch text[i] {
		case ')':
			depth++
		case '(':
			depth--

			if isReplyContextOpenerAt(text, i, end) {
				if hitZero && depth >= 0 {
					continue
				}

				if depth <= 0 {
					return i, end, true
				}

				if depth < bestDepth {
					bestStart = i
					bestDepth = depth
				}
			} else if depth == 0 {
				hitZero = true
			}
		}
	}

	if bestStart >= 0 {
		return bestStart, end, true
	}

	return 0, 0, false
}

// colorizeReplyContext colors the trailing "(re @user: message)" which bridges append to replies.
func colorizeReplyContext(text, parentID, color string) string {
	if color == "" || parentID == "" || hasColoredReplyContext(text, color) {
		return text
	}

	start, end, ok := findReplyContextSpan(text)
	if !ok {
		return text
	}

	var b strings.Builder

	b.Grow(len(text) + len(color) + 2)
	b.WriteString(text[:start])
	b.WriteString(color)
	b.WriteString(text[start:end])
	b.WriteByte('\x03')
	b.WriteByte(replyContextEndByte)
	b.WriteString(text[end:])

	return b.String()
}

func hasColoredReplyContext(text, color string) bool {
	return color != "" && strings.Contains(text, color+"(re")
}

func stripReplyContextEndMarker(s string) string {
	idx := strings.IndexByte(s, replyContextEndByte)
	if idx < 0 {
		return s
	}

	if idx == len(s)-1 {
		return s[:idx]
	}

	return strings.ReplaceAll(s, utils.ReplyContextEndMarker, "")
}

func buildColoredReplyLine(prefix, inner, after, color string, open bool) string {
	var b strings.Builder

	b.Grow(len(prefix) + len(inner) + len(after) + len(color) + 4)
	b.WriteString(prefix)

	if open {
		utils.WriteIRCColor(&b, color, inner)
	}

	b.WriteString(inner)
	b.WriteByte('\x03')
	b.WriteString(after)

	return b.String()
}

// keepReplyContextColor keeps the color of a reply context across inner resets
// (\x03, \x04, \x0f) and wrapped output lines until the reply context end marker
// is reached. open tells whether the context started on an earlier line, and is
// returned for the next line.
func keepReplyContextColor(line string, open bool, color string) (string, bool) {
	if color == "" {
		return line, false
	}

	innerStart := 0

	if !open {
		start := strings.Index(line, color+"(re")
		if start < 0 {
			return stripReplyContextEndMarker(line), false
		}

		innerStart = start + len(color)
	}

	markerRel := strings.IndexByte(line[innerStart:], replyContextEndByte)
	if markerRel < 0 {
		inner := utils.RestoreAmbientIRCColor(line[innerStart:], color)

		return buildColoredReplyLine(line[:innerStart], inner, "", color, open), true
	}

	markerPos := innerStart + markerRel
	closePos := markerPos
	hasClose := closePos > innerStart && line[closePos-1] == '\x03'

	if hasClose {
		closePos--
	}

	innerRaw := line[innerStart:closePos]
	inner := utils.RestoreAmbientIRCColor(innerRaw, color)
	after := line[markerPos+1:]

	if open && inner == "" && after == "" {
		return "", false
	}

	// Zero-allocation fast path: single-line reply with no inner resets and nothing after \x03\x1c.
	if !open && hasClose && inner == innerRaw && after == "" {
		return line[:markerPos], false
	}

	return buildColoredReplyLine(line[:innerStart], inner, stripReplyContextEndMarker(after), color, open), false
}

// wrapWireLine wraps a single formatted IRC line to limit bytes and, if a split
// occurs across an open IRC color span, closes and reopens the color on each
// resulting line while keeping room for the added color bytes.
func wrapWireLine(text string, limit int, hardSplit bool) string {
	if limit <= 0 || len(text) <= limit {
		return text
	}

	if strings.IndexByte(text, '\x03') < 0 && strings.IndexByte(text, '\x04') < 0 {
		return utils.WrapMessage(text, limit, hardSplit)
	}

	reserve := 6
	if strings.IndexByte(text, '\x04') >= 0 {
		reserve = 16
	}

	wrapLimit := limit
	if wrapLimit > 2*reserve {
		wrapLimit -= reserve
	}

	return utils.PropagateIRCColorAcrossLines(utils.WrapMessage(text, wrapLimit, hardSplit))
}
