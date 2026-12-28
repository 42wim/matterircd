package whatsapp

import (
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/42wim/matterircd/utils"
	"github.com/matterbridge/whatsappclient"
)

const (
	protectedSentinelPrefix = "\x00WA"
	protectedSentinelSuffix = "\x00"
	boldTempSentinel        = "\x00WAB\x00"
)

// formatIncomingBody resolves WhatsApp @mentions to IRC @nicks and converts
// WhatsApp inline formatting (*bold*, _italic_, ~strike~) to standard Markdown,
// leaving fenced code blocks, inline code, and URLs untouched while still
// allowing formatting spans to wrap protected tokens.
func (w *WhatsApp) formatIncomingBody(post *whatsappclient.ChatMessage) string {
	if post == nil || post.Text == "" {
		return ""
	}

	masked, spans := maskProtectedSpans(post.Text)
	if len(post.Mentions) > 0 {
		masked = w.resolveIncomingMentions(masked, post.Mentions)
	}

	masked = convertWhatsAppToMarkdownMasked(masked)

	return restoreProtectedSpans(masked, spans)
}

func (w *WhatsApp) resolveIncomingMentions(text string, mentions []string) string {
	byUser := make(map[string]string, len(mentions))
	for _, jid := range mentions {
		userPart, _, ok := strings.Cut(jid, "@")
		if !ok || userPart == "" {
			continue
		}

		nick := w.nickByUserJID(jid)
		if nick != "" {
			byUser[userPart] = nick
		}
	}

	if len(byUser) == 0 {
		return text
	}

	runes := []rune(text)

	var out strings.Builder

	for i := 0; i < len(runes); {
		if canStartMention(runes, i) {
			j := i + 1
			for j < len(runes) && isMentionWordRune(runes[j]) {
				j++
			}

			if nick, end, ok := matchIncomingMentionToken(runes, i, j, byUser); ok {
				out.WriteByte('@')
				out.WriteString(nick)

				i = end

				continue
			}
		}

		out.WriteRune(runes[i])
		i++
	}

	return out.String()
}

func matchIncomingMentionToken(runes []rune, atIdx, maxEnd int, byUser map[string]string) (string, int, bool) {
	for end := maxEnd; end > atIdx+1; end-- {
		if end < maxEnd && runes[end] != '.' && runes[end] != '_' {
			break
		}

		if nick, ok := byUser[string(runes[atIdx+1:end])]; ok {
			return nick, end, true
		}
	}

	return "", 0, false
}

func unwrapCTCPAction(text string) (string, bool) {
	after, ok := strings.CutPrefix(text, "\x01ACTION ")
	if !ok {
		return text, false
	}

	return strings.TrimSuffix(after, "\x01"), true
}

func formatLastSentText(text string) string {
	if body, ok := unwrapCTCPAction(text); ok {
		if body == "" {
			return ""
		}

		return "*" + body + "*"
	}

	return text
}

func wrapWhatsAppActionItalic(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return text
	}

	if !strings.Contains(text, "\n") {
		return "_" + trimmed + "_"
	}

	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if lineTrimmed := strings.TrimSpace(line); lineTrimmed != "" {
			lines[i] = "_" + lineTrimmed + "_"
		}
	}

	return strings.Join(lines, "\n")
}

// formatOutboundMessage unwraps IRC CTCP ACTION (/me), converts IRC Markdown
// (**bold**, *italic*, ~~strike~~) to WhatsApp inline syntax (*bold*, _italic_,
// ~strike~) when Markdown is enabled, and resolves group @nick mentions outside
// code blocks and URLs.
func (w *WhatsApp) formatOutboundMessage(text, convID string, isGroup bool) (string, []string) {
	body, isAction := unwrapCTCPAction(text)
	if body == "" {
		return "", nil
	}

	hasMention := isGroup && w.wc != nil && strings.IndexByte(body, '@') >= 0
	if !isAction && !hasMention && (w.FormatterConfig().DisableMarkdown || !strings.ContainsAny(body, "*_~`")) {
		return body, nil
	}

	masked, spans := maskProtectedSpans(body)

	if !w.FormatterConfig().DisableMarkdown {
		if isAction {
			masked = convertMarkdownToWhatsAppActionMasked(masked)
		} else {
			masked = convertMarkdownToWhatsAppMasked(masked)
		}
	}

	var mentions []string
	if hasMention {
		masked, mentions = w.resolveOutboundGroupMentions(masked, convID)
	}

	out := restoreProtectedSpans(masked, spans)
	if isAction {
		out = wrapWhatsAppActionItalic(out)
	}

	return out, mentions
}

func (w *WhatsApp) resolveOutboundGroupMentions(masked, convID string) (string, []string) {
	if strings.IndexByte(masked, '@') < 0 {
		return masked, nil
	}

	g := w.wc.GetGroup(convID)
	if g == nil || len(g.Members) == 0 {
		return masked, nil
	}

	memberSet := make(map[string]struct{}, len(g.Members))
	for _, m := range g.Members {
		memberSet[m] = struct{}{}
	}

	return w.extractOutboundMentions(masked, memberSet)
}

func (w *WhatsApp) extractOutboundMentions(text string, memberSet map[string]struct{}) (string, []string) {
	runes := []rune(text)

	var (
		out      strings.Builder
		mentions []string
		seen     = make(map[string]struct{})
	)

	for i := 0; i < len(runes); {
		if jid, nextIdx, ok := w.matchMentionAt(runes, i, memberSet); ok {
			userPart, _, hasAt := strings.Cut(jid, "@")
			if hasAt && userPart != "" {
				out.WriteByte('@')
				out.WriteString(userPart)

				if _, dup := seen[jid]; !dup {
					seen[jid] = struct{}{}
					mentions = append(mentions, jid)
				}

				i = nextIdx

				continue
			}
		}

		out.WriteRune(runes[i])
		i++
	}

	return out.String(), mentions
}

func (w *WhatsApp) matchMentionAt(runes []rune, i int, memberSet map[string]struct{}) (string, int, bool) {
	if !canStartMention(runes, i) {
		return "", 0, false
	}

	j := i + 1
	for j < len(runes) && isMentionWordRune(runes[j]) {
		j++
	}

	// Try the full token first, then trim trailing '.' or '_' punctuation
	// (e.g. "@alice." or "_@alice_") so punctuation/formatting remains in the body.
	for end := j; end > i+1; end-- {
		if end < j && runes[end] != '.' && runes[end] != '_' {
			break
		}

		jid := w.jidByIRCNick(string(runes[i+1 : end]))
		if jid == "" {
			continue
		}

		if _, ok := memberSet[jid]; ok {
			return jid, end, true
		}
	}

	return "", 0, false
}

func canStartMention(runes []rune, i int) bool {
	if runes[i] != '@' {
		return false
	}

	if i == 0 || !isMentionWordRune(runes[i-1]) {
		return true
	}

	// Allow an opening '_' italic delimiter immediately before '@' (e.g. "_@alice_").
	return runes[i-1] == '_' && (i == 1 || !isMentionWordRune(runes[i-2]))
}

func isMentionWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.'
}

func (w *WhatsApp) resolveReactionEmoji(raw string) string {
	cleaned := strings.Trim(strings.TrimSpace(raw), ":")
	if cleaned == "" {
		return raw
	}

	if emoji, ok := utils.EmojiFromAlias(cleaned, w.FormatterConfig().CustomEmoji); ok && emoji != "" {
		return emoji
	}

	return raw
}

func uint32DimToInt(v uint32) int {
	if uint64(v) > math.MaxInt {
		return 0
	}

	return int(min(uint64(v), math.MaxInt))
}

func formatAttachmentMetadata(atts []whatsappclient.Attachment, useUnicode bool, linkText string) string {
	parts := make([]string, 0, len(atts))

	for _, a := range atts {
		size := int64(min(a.Size, math.MaxInt64))
		label := utils.FormatFileLabelWithDimensions("attachment", "📎", a.Filename, a.ContentType, uint32DimToInt(a.Width), uint32DimToInt(a.Height), size, useUnicode)
		parts = append(parts, utils.FormatLink(label, "", linkText, ""))
	}

	return strings.Join(parts, " ")
}

func convertWhatsAppToMarkdownMasked(text string) string {
	text = replaceDelimitedSpan(text, "*", "**")
	text = replaceDelimitedSpan(text, "_", "*")
	text = replaceDelimitedSpan(text, "~", "~~")

	return text
}

func convertMarkdownToWhatsAppMasked(text string) string {
	// Convert **bold** to a temporary sentinel first so *italic* -> _italic_
	// cannot collide with bold markers.
	text = replaceDelimitedSpan(text, "**", boldTempSentinel)
	text = replaceDelimitedSpan(text, "*", "_")
	text = strings.ReplaceAll(text, boldTempSentinel, "*")
	text = replaceDelimitedSpan(text, "~~", "~")

	return text
}

func convertMarkdownToWhatsAppActionMasked(text string) string {
	// Action bodies are wrapped in outer WhatsApp _italic_ delimiters, so strip
	// inner *italic* / _italic_ markers to avoid breaking the outer span while
	// still converting **bold** and ~~strike~~.
	text = replaceDelimitedSpan(text, "**", boldTempSentinel)
	text = replaceDelimitedSpan(text, "*", "")
	text = replaceDelimitedSpan(text, "_", "")
	text = strings.ReplaceAll(text, boldTempSentinel, "*")
	text = replaceDelimitedSpan(text, "~~", "~")

	return text
}

func maskProtectedSpans(text string) (string, []string) {
	var (
		out   strings.Builder
		spans []string
	)

	for i := 0; i < len(text); {
		if token, nextIdx, ok := matchProtectedSpan(text, i); ok {
			out.WriteString(protectedSentinelPrefix)
			out.WriteString(strconv.Itoa(len(spans)))
			out.WriteString(protectedSentinelSuffix)

			spans = append(spans, token)
			i = nextIdx

			continue
		}

		r, size := utf8.DecodeRuneInString(text[i:])
		out.WriteRune(r)

		i += size
	}

	return out.String(), spans
}

func restoreProtectedSpans(text string, spans []string) string {
	if len(spans) == 0 {
		return text
	}

	for idx, token := range spans {
		placeholder := protectedSentinelPrefix + strconv.Itoa(idx) + protectedSentinelSuffix
		text = strings.ReplaceAll(text, placeholder, token)
	}

	return text
}

func matchProtectedSpan(text string, i int) (string, int, bool) {
	if strings.HasPrefix(text[i:], "```") {
		end := strings.Index(text[i+3:], "```")
		if end >= 0 {
			return text[i : i+3+end+3], i + 3 + end + 3, true
		}

		return text[i:], len(text), true
	}

	if text[i] == '`' {
		end := strings.IndexByte(text[i+1:], '`')
		if end >= 0 {
			return text[i : i+1+end+1], i + 1 + end + 1, true
		}

		return "`", i + 1, true
	}

	if strings.HasPrefix(text[i:], "http://") || strings.HasPrefix(text[i:], "https://") {
		j := i
		for j < len(text) {
			r, size := utf8.DecodeRuneInString(text[j:])
			if unicode.IsSpace(r) {
				break
			}

			j += size
		}

		j = trimEnclosingURLDelims(text, i, j)

		return text[i:j], j, true
	}

	return "", i, false
}

// trimEnclosingURLDelims keeps trailing sentence punctuation and closing
// formatting delimiters (*, _, ~) that match an earlier opener on the same line
// outside the protected URL span (e.g. "**https://example.org**." or
// "**visit https://example.org**").
func trimEnclosingURLDelims(text string, start, end int) int {
	lineStart := strings.LastIndexByte(text[:start], '\n') + 1
	prefix := text[lineStart:start]

	for end > start {
		last := text[end-1]
		if isTrailingURLPunct(last, text[start:end]) {
			end--

			continue
		}

		if (last == '*' || last == '_' || last == '~') && strings.IndexByte(prefix, last) >= 0 {
			end--

			continue
		}

		break
	}

	return end
}

func isTrailingURLPunct(b byte, urlSpan string) bool {
	switch b {
	case '.', ',', ';', ':', '!', '?':
		return true
	case ')':
		return strings.Count(urlSpan, ")") > strings.Count(urlSpan, "(")
	case ']':
		return strings.Count(urlSpan, "]") > strings.Count(urlSpan, "[")
	default:
		return false
	}
}

func replaceDelimitedSpan(s, openDelim, replDelim string) string {
	dlen := len(openDelim)
	if len(s) < 2*dlen+1 {
		return s
	}

	var out strings.Builder

	for i := 0; i < len(s); {
		if content, nextIdx, ok := matchDelimitedSpan(s, i, openDelim); ok {
			out.WriteString(replDelim)
			out.WriteString(content)
			out.WriteString(replDelim)

			i = nextIdx

			continue
		}

		r, size := utf8.DecodeRuneInString(s[i:])
		out.WriteRune(r)

		i += size
	}

	return out.String()
}

func matchDelimitedSpan(s string, i int, openDelim string) (string, int, bool) {
	if !strings.HasPrefix(s[i:], openDelim) || !isOpenBoundary(s, i) {
		return "", i, false
	}

	dlen := len(openDelim)
	contentStart := i + dlen

	if contentStart >= len(s) {
		return "", i, false
	}

	firstRune, _ := utf8.DecodeRuneInString(s[contentStart:])
	if unicode.IsSpace(firstRune) {
		return "", i, false
	}

	closeIdx := findCloseDelim(s, contentStart, openDelim)
	if closeIdx <= contentStart {
		return "", i, false
	}

	return s[contentStart:closeIdx], closeIdx + dlen, true
}

func isOpenBoundary(s string, idx int) bool {
	if idx == 0 {
		return true
	}

	prev, _ := utf8.DecodeLastRuneInString(s[:idx])

	return !unicode.IsLetter(prev) && !unicode.IsDigit(prev) && prev != '*' && prev != '_' && prev != '~'
}

func isCloseBoundary(s string, endIdx int) bool {
	if endIdx >= len(s) {
		return true
	}

	next, _ := utf8.DecodeRuneInString(s[endIdx:])

	return !unicode.IsLetter(next) && !unicode.IsDigit(next) && next != '*' && next != '_' && next != '~'
}

func findCloseDelim(s string, from int, delim string) int {
	dlen := len(delim)

	for pos := from; pos+dlen <= len(s); {
		if s[pos] == '\n' {
			return -1
		}

		if strings.HasPrefix(s[pos:], delim) && pos > from {
			prevRune, _ := utf8.DecodeLastRuneInString(s[:pos])
			if !unicode.IsSpace(prevRune) && isCloseBoundary(s, pos+dlen) {
				return pos
			}
		}

		_, size := utf8.DecodeRuneInString(s[pos:])
		pos += size
	}

	return -1
}
