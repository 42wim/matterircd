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

	replyContextStartByte   = utils.ReplyContextStartByte
	replyContextStartMarker = utils.ReplyContextStartMarker
	replyContextEndByte     = utils.ReplyContextEndByte
	unicodeBellPrefix       = " (\U0001F514 "
)

func parseReactionParts(text string) (string, string, string, bool) {
	trimmed, ok := strings.CutPrefix(text, "\x1d")
	if !ok {
		return "", "", "", false
	}

	label, rest, ok := strings.Cut(trimmed, ":")
	if !ok {
		return "", "", "", false
	}

	reaction, replyContext, ok := strings.Cut(rest, "\x1d")
	if !ok {
		return "", "", "", false
	}

	return label, reaction, replyContext, true
}

func splitReactionReplyContext(replyContext string) (bool, string, string) {
	ctxEnd := trimReplyTrailers(replyContext)
	ctxRaw := replyContext[:ctxEnd]

	return strings.HasPrefix(ctxRaw, " "), strings.TrimPrefix(ctxRaw, " "), replyContext[ctxEnd:]
}

// colorizeReaction colors the label and reply context of the text built by handleReactionEvent.
// It runs after message filtering and ShowMentions so filter rules and mention keys match
// uncolored text, and reports whether a colored reply context span was emitted.
// Empty colors leave their part as is.
func colorizeReaction(text, labelColor, contextColor string) (string, bool) {
	if labelColor == "" && contextColor == "" {
		return text, false
	}

	label, reaction, replyContext, ok := parseReactionParts(text)
	if !ok {
		return text, false
	}

	hasLeadingSpace, ctxPart, ctxTrailer := splitReactionReplyContext(replyContext)
	colorCtx := contextColor != "" && ctxPart != ""

	if labelColor == "" && !colorCtx {
		return text, false
	}

	if colorCtx {
		label = stripReplyContextMarkers(label)
		reaction = stripReplyContextMarkers(reaction)
	}

	var b strings.Builder

	b.Grow(len(text) + len(labelColor) + len(contextColor) + 5)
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

	if !colorCtx {
		b.WriteString(replyContext)

		return b.String(), false
	}

	if hasLeadingSpace {
		b.WriteByte(' ')
	}

	b.WriteByte(replyContextStartByte)
	b.WriteString(contextColor)
	b.WriteString(stripReplyContextMarkers(ctxPart))
	b.WriteByte('\x03')
	b.WriteByte(replyContextEndByte)
	b.WriteString(stripReplyContextMarkers(ctxTrailer))

	return b.String(), true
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

// colorizeReplyContext colors the trailing "(re @user: message)" which bridges append to replies,
// returning the updated text and whether a colored reply context span is present.
func colorizeReplyContext(text, parentID, color string) (string, bool) {
	if color == "" || parentID == "" {
		return text, false
	}

	start, end, ok := findReplyContextSpan(text)
	if !ok {
		return text, false
	}

	var b strings.Builder

	b.Grow(len(text) + len(color) + 3)
	b.WriteString(stripReplyContextMarkers(text[:start]))
	b.WriteByte(replyContextStartByte)
	b.WriteString(color)
	b.WriteString(stripReplyContextMarkers(text[start:end]))
	b.WriteByte('\x03')
	b.WriteByte(replyContextEndByte)
	b.WriteString(stripReplyContextMarkers(text[end:]))

	return b.String(), true
}

func stripReplyContextMarkers(s string) string {
	hasStart := strings.Contains(s, replyContextStartMarker)
	endIdx := strings.IndexByte(s, replyContextEndByte)

	if !hasStart && endIdx < 0 {
		return s
	}

	if !hasStart && endIdx == len(s)-1 {
		return s[:endIdx]
	}

	var b strings.Builder

	b.Grow(len(s))

	for i := range len(s) {
		if s[i] == replyContextStartByte || s[i] == replyContextEndByte {
			continue
		}

		b.WriteByte(s[i])
	}

	return b.String()
}

func buildColoredReplyLine(prefix, inner, after, color string) string {
	var b strings.Builder

	b.Grow(len(prefix) + len(inner) + len(after) + len(color) + 4)
	b.WriteString(prefix)
	utils.WriteIRCColor(&b, color, inner)
	b.WriteString(inner)
	b.WriteByte('\x03')
	b.WriteString(after)

	return b.String()
}

func findReplyContextStart(line, color string) (int, int, bool, bool) {
	start := strings.IndexByte(line, replyContextStartByte)
	if start < 0 {
		return 0, 0, false, false
	}

	innerStart := start + 1
	hasOpenColor := strings.HasPrefix(line[innerStart:], color)

	if hasOpenColor {
		innerStart += len(color)
	}

	return start, innerStart, hasOpenColor, true
}

func canContinueOrOverrideIRCColor(c byte) bool {
	return c == ',' || c == '\x03' || c == '\x04' || (c >= '0' && c <= '9')
}

func finishReplyContextLine(line, color string, open, hasOpenColor bool, prefixEnd, innerStart, markerPos int) string {
	closePos := markerPos
	hasClose := closePos > innerStart && line[closePos-1] == '\x03'

	if hasClose {
		closePos--
	}

	rawSlice := line[innerStart:closePos]
	inner := utils.RestoreAmbientIRCColor(stripReplyContextMarkers(rawSlice), color)
	prefix := stripReplyContextMarkers(line[:prefixEnd])
	after := stripReplyContextMarkers(line[markerPos+1:])

	if inner == "" {
		return prefix + after
	}

	// Zero-allocation fast path when the colored reply context starts at column 0
	// with no inner resets, no trailing text, and cannot collide with the opening color code.
	if !open && prefixEnd == 0 && hasOpenColor && hasClose && after == "" &&
		inner == rawSlice && !canContinueOrOverrideIRCColor(inner[0]) {
		return line[1:markerPos]
	}

	return buildColoredReplyLine(prefix, inner, after, color)
}

// keepReplyContextColor keeps the color of a reply context across inner resets
// (\x03, \x04, \x0f) and wrapped output lines until the reply context end marker
// is reached. open tells whether the context started on an earlier line, and is
// returned for the next line.
func keepReplyContextColor(line string, open bool, color string) (string, bool) {
	if color == "" {
		return line, false
	}

	var (
		prefixEnd, innerStart int
		hasOpenColor          bool
	)

	if !open {
		var ok bool

		prefixEnd, innerStart, hasOpenColor, ok = findReplyContextStart(line, color)
		if !ok {
			return stripReplyContextMarkers(line), false
		}
	}

	markerRel := strings.IndexByte(line[innerStart:], replyContextEndByte)
	if markerRel < 0 {
		prefix := stripReplyContextMarkers(line[:prefixEnd])

		inner := utils.RestoreAmbientIRCColor(stripReplyContextMarkers(line[innerStart:]), color)
		if inner == "" {
			return prefix, true
		}

		return buildColoredReplyLine(prefix, inner, "", color), true
	}

	return finishReplyContextLine(line, color, open, hasOpenColor, prefixEnd, innerStart, innerStart+markerRel), false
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

	// Worst-case bytes PropagateIRCColorAcrossLines adds to a continuation line:
	// mIRC: "\x03NN,M\x02\x02" (8) + closing "\x03" (1) = 9 bytes.
	// Hex:  "\x04RRGGBB,RRGGBB" (14) + closing "\x04" (1) = 15 bytes.
	reserve := 9
	if strings.IndexByte(text, '\x04') >= 0 {
		reserve = 15
	}

	wrapLimit := limit
	if wrapLimit > reserve {
		wrapLimit -= reserve
	} else if hardSplit {
		wrapLimit = 1
	}

	return utils.PropagateIRCColorAcrossLines(utils.WrapMessage(text, wrapLimit, hardSplit))
}
