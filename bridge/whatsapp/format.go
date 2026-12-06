package whatsapp

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/42wim/matterircd/utils"
	"github.com/matterbridge/whatsappclient"
)

// formatIncomingBody resolves WhatsApp @mentions to IRC @nicks and converts
// WhatsApp inline formatting (*bold*, _italic_, ~strike~) to standard Markdown,
// leaving fenced code blocks, inline code, and URLs untouched.
func (w *WhatsApp) formatIncomingBody(post *whatsappclient.ChatMessage) string {
	if post == nil || post.Text == "" {
		return ""
	}

	text := post.Text
	if len(post.Mentions) > 0 {
		text = w.resolveIncomingMentions(text, post.Mentions)
	}

	return convertWhatsAppToMarkdown(text)
}

func (w *WhatsApp) resolveIncomingMentions(text string, mentions []string) string {
	for _, jid := range mentions {
		userPart, _, ok := strings.Cut(jid, "@")
		if !ok || userPart == "" {
			continue
		}

		nick := w.nickByUserJID(jid)
		if nick == "" {
			continue
		}

		text = strings.ReplaceAll(text, "@"+userPart, "@"+nick)
	}

	return text
}

// formatOutboundMessage converts IRC Markdown (**bold**, ~~strike~~) to
// WhatsApp inline syntax (*bold*, ~strike~) and resolves group @nick mentions
// into WhatsApp @<user> + MentionedJID entries.
func (w *WhatsApp) formatOutboundMessage(text, convID string, isGroup bool) (string, []string) {
	if text == "" {
		return "", nil
	}

	converted := convertMarkdownToWhatsApp(text)
	if !isGroup || w.wc == nil {
		return converted, nil
	}

	g := w.wc.GetGroup(convID)
	if g == nil || len(g.Members) == 0 {
		return converted, nil
	}

	memberSet := make(map[string]struct{}, len(g.Members))
	for _, m := range g.Members {
		memberSet[m] = struct{}{}
	}

	return w.extractOutboundMentions(converted, memberSet)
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
	if runes[i] != '@' || (i > 0 && isMentionWordRune(runes[i-1])) {
		return "", 0, false
	}

	j := i + 1
	for j < len(runes) && isMentionWordRune(runes[j]) {
		j++
	}

	if j == i+1 {
		return "", 0, false
	}

	jid := w.jidByIRCNick(string(runes[i+1 : j]))
	if jid == "" {
		return "", 0, false
	}

	if _, ok := memberSet[jid]; !ok {
		return "", 0, false
	}

	return jid, j, true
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

func formatAttachmentMetadata(atts []whatsappclient.Attachment) string {
	parts := make([]string, 0, len(atts))

	for _, a := range atts {
		name := a.Filename
		if name == "" {
			name = "attachment"
		}

		ct := a.ContentType
		if ct == "" {
			ct = "application/octet-stream"
		}

		sizeKB := max(a.Size/1024, 1)
		parts = append(parts, fmt.Sprintf("[attachment: %s (%s, %d KB)]", name, ct, sizeKB))
	}

	return strings.Join(parts, " ")
}

// convertWhatsAppToMarkdown converts WhatsApp *bold*, _italic_, and ~strike~
// to standard Markdown (**bold**, *italic*, ~~strike~~) while preserving code
// blocks, inline code, and URLs.
func convertWhatsAppToMarkdown(text string) string {
	return transformOutsideCodeAndURLs(text, func(seg string) string {
		seg = replaceDelimitedSpan(seg, "*", "**")
		seg = replaceDelimitedSpan(seg, "_", "*")
		seg = replaceDelimitedSpan(seg, "~", "~~")

		return seg
	})
}

// convertMarkdownToWhatsApp converts standard Markdown **bold** and ~~strike~~
// to WhatsApp *bold* and ~strike~ while preserving code blocks, inline code,
// and URLs.
func convertMarkdownToWhatsApp(text string) string {
	return transformOutsideCodeAndURLs(text, func(seg string) string {
		seg = replaceDelimitedSpan(seg, "**", "*")
		seg = replaceDelimitedSpan(seg, "~~", "~")

		return seg
	})
}

func transformOutsideCodeAndURLs(text string, fn func(string) string) string {
	var (
		out   strings.Builder
		plain strings.Builder
	)

	flushPlain := func() {
		if plain.Len() > 0 {
			out.WriteString(fn(plain.String()))
			plain.Reset()
		}
	}

	for i := 0; i < len(text); {
		if token, nextIdx, ok := matchProtectedSpan(text, i); ok {
			flushPlain()
			out.WriteString(token)

			i = nextIdx

			continue
		}

		plain.WriteByte(text[i])
		i++
	}

	flushPlain()

	return out.String()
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
		for j < len(text) && !unicode.IsSpace(rune(text[j])) {
			j++
		}

		return text[i:j], j, true
	}

	return "", i, false
}

func replaceDelimitedSpan(s, openDelim, replDelim string) string {
	dlen := len(openDelim)
	if len(s) < 2*dlen+1 {
		return s
	}

	var out strings.Builder

	for i := 0; i < len(s); {
		if strings.HasPrefix(s[i:], openDelim) && isOpenBoundary(s, i) {
			contentStart := i + dlen
			if contentStart < len(s) && !unicode.IsSpace(rune(s[contentStart])) {
				if closeIdx := findCloseDelim(s, contentStart, openDelim); closeIdx > contentStart {
					out.WriteString(replDelim)
					out.WriteString(s[contentStart:closeIdx])
					out.WriteString(replDelim)

					i = closeIdx + dlen

					continue
				}
			}
		}

		out.WriteByte(s[i])
		i++
	}

	return out.String()
}

func isOpenBoundary(s string, idx int) bool {
	if idx == 0 {
		return true
	}

	prev := rune(s[idx-1])

	return !unicode.IsLetter(prev) && !unicode.IsDigit(prev) && prev != '*' && prev != '_' && prev != '~'
}

func isCloseBoundary(s string, endIdx int) bool {
	if endIdx >= len(s) {
		return true
	}

	next := rune(s[endIdx])

	return !unicode.IsLetter(next) && !unicode.IsDigit(next) && next != '*' && next != '_' && next != '~'
}

func findCloseDelim(s string, from int, delim string) int {
	dlen := len(delim)

	for pos := from; pos+dlen <= len(s); pos++ {
		if s[pos] == '\n' {
			return -1
		}

		if strings.HasPrefix(s[pos:], delim) && pos > from && !unicode.IsSpace(rune(s[pos-1])) && isCloseBoundary(s, pos+dlen) {
			return pos
		}
	}

	return -1
}
