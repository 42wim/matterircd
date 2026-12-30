package irckit

import (
	"regexp"
	"strings"

	"github.com/42wim/matterircd/utils"
)

// replyContextWrapReserve is subtracted from the wrap length of messages with a colored reply
// context, so that the added color codes and the IRC prefix do not get a line split again when
// sent, which would lose the color on the remainder.
const replyContextWrapReserve = 64

var (
	// ircColorEndRegExp matches \x03 without a color number, which ends the current color.
	ircColorEndRegExp = regexp.MustCompile(`\x03([^0-9\x03]|$)`)

	// replyContextTrailerRegExp matches what may follow the reply context: action suffixes such as
	// (edited), mention suffixes, and the attachment and CTCP ACTION end markers.
	replyContextTrailerRegExp = regexp.MustCompile(`(?: \x1d\([^\x1d]*\)\x1d| \((?:@|\x{1F514} )[^()]*\))*(?:` + utils.AttachmentMarkerEnd + `)?\x01?$`)
)

// colorizeReaction colors the label and reply context of the text built by handleReactionEvent.
// It runs after message filtering so that MessageFilter rules keep matching the uncolored text.
// Empty colors leave their part as is.
func colorizeReaction(text, labelColor, contextColor string) string {
	label, rest, ok := strings.Cut(strings.TrimPrefix(text, "\x1d"), ":")
	if !ok {
		return text
	}

	reaction, replyContext, ok := strings.Cut(rest, "\x1d")
	if !ok {
		return text
	}

	if labelColor != "" {
		label = labelColor + label + "\x03"
	}

	if contextColor != "" && replyContext != "" {
		replyContext = " " + colorReplyContext(strings.TrimPrefix(replyContext, " "), contextColor)
	}

	return "\x1d" + label + ":" + reaction + "\x1d" + replyContext
}

// colorizeReplyContext colors the trailing "(re @user: message)" which bridges append to replies.
func colorizeReplyContext(text, parentID, color string) string {
	if color == "" || parentID == "" || !strings.Contains(text, "(re") || hasColoredReplyContext(text, color) {
		return text
	}

	end := replyContextTrailerRegExp.FindStringIndex(text)[0]
	if !strings.HasSuffix(text[:end], ")") {
		return text
	}

	// Bridges leave out the nick when the parent's sender is unknown.
	for _, opening := range [...]string{"(re @", "(re: "} {
		start := strings.LastIndex(text[:end], opening)
		if start < 0 || (start > 0 && text[start-1] != ' ') {
			continue
		}

		// Without a quoted message it is the HighlightRepliedThreads tag, which should stand out.
		if !strings.Contains(text[start:end], ":") {
			return text
		}

		return text[:start] + colorReplyContext(text[start:end], color) + text[end:]
	}

	return text
}

func colorReplyContext(replyContext, color string) string {
	// Colored links inside the context must return to its color instead of ending it.
	return color + ircColorEndRegExp.ReplaceAllString(replyContext, color+"${1}") + "\x03"
}

func hasColoredReplyContext(text, color string) bool {
	return color != "" && strings.Contains(text, color+"(re")
}

// wrapReplyMessage is utils.WrapMessage with room for the color codes of a reply context.
func wrapReplyMessage(text string, maxLen int, hardLineSplit bool, color string) string {
	if maxLen > 2*replyContextWrapReserve && hasColoredReplyContext(text, color) {
		maxLen -= replyContextWrapReserve
	}

	return utils.WrapMessage(text, maxLen, hardLineSplit)
}

// keepReplyContextColor keeps the color of a reply context on a formatted output line, as it is
// lost after \x0f resets (inline code, shortened replies) and at the end of each IRC line.
// open tells whether the context started on an earlier line, and is returned for the next line.
func keepReplyContextColor(line string, open bool, color string) (string, bool) {
	if color == "" {
		return line, false
	}

	start := 0

	if !open {
		start = strings.Index(line, color+"(re")
		if start < 0 {
			return line, false
		}
	}

	before, replyContext, after := line[:start], line[start:], "\x03"

	loc := ircColorEndRegExp.FindStringIndex(replyContext)
	if loc != nil {
		replyContext, after = replyContext[:loc[0]], replyContext[loc[0]:]
	}

	replyContext = strings.ReplaceAll(replyContext, "\x0f", "\x0f"+color)
	if open {
		replyContext = color + replyContext
	}

	return before + replyContext + after, loc == nil
}
