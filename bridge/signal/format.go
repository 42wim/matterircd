//go:build signal

package signal

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/42wim/matterircd/utils"
	"github.com/matterbridge/signalclient"
)

const (
	mentionPlaceholder = '\uFFFC'
	styleBold          = "BOLD"
	styleItalic        = "ITALIC"
	styleMonospace     = "MONOSPACE"
)

type utf16Mention struct {
	start int
	end   int
	text  string
}

// formatIncomingBody applies Signal UTF-16 mentions (\uFFFC -> @nick) and
// textStyles (BOLD/ITALIC/STRIKETHROUGH/MONOSPACE/SPOILER -> Markdown).
func (s *Signal) formatIncomingBody(post *signalclient.ChatMessage) string {
	if post == nil || post.Text == "" {
		return ""
	}

	if len(post.Mentions) == 0 && len(post.TextStyles) == 0 {
		return post.Text
	}

	units := utf16.Encode([]rune(post.Text))
	mentions := s.collectMentions(post.Mentions, len(units))
	opens, closes := collectStyleBounds(post.TextStyles, len(units))

	if len(mentions) == 0 && len(opens) == 0 {
		return post.Text
	}

	return renderFormattedUTF16(units, mentions, opens, closes)
}

func (s *Signal) collectMentions(raw []signalclient.Mention, maxLen int) []utf16Mention {
	var mentions []utf16Mention

	for _, m := range raw {
		start := int(m.Start)
		end := start + int(m.Length)

		if start < 0 || end > maxLen || start >= end {
			continue
		}

		nick := s.nickByUserACI(m.AuthorACI)
		mentions = append(mentions, utf16Mention{start: start, end: end, text: "@" + nick})
	}

	slices.SortFunc(mentions, func(a, b utf16Mention) int {
		if a.start != b.start {
			return a.start - b.start
		}

		return a.end - b.end
	})

	return mentions
}

func collectStyleBounds(styles []signalclient.TextStyle, maxLen int) (map[int][]string, map[int][]string) {
	type validStyle struct {
		start int
		end   int
		delim string
	}

	var valid []validStyle

	for _, st := range styles {
		start := int(st.Start)
		end := start + int(st.Length)

		if start < 0 || end > maxLen || start >= end {
			continue
		}

		delim := styleMarkdownDelim(st.Style)
		if delim == "" {
			continue
		}

		valid = append(valid, validStyle{start: start, end: end, delim: delim})
	}

	// Order outermost-first (start ascending, length descending) so prepending
	// closing delimiters always yields LIFO nesting regardless of wire order.
	slices.SortFunc(valid, func(a, b validStyle) int {
		if a.start != b.start {
			return a.start - b.start
		}

		return (b.end - b.start) - (a.end - a.start)
	})

	opens := make(map[int][]string, len(valid))
	closes := make(map[int][]string, len(valid))

	for _, st := range valid {
		opens[st.start] = append(opens[st.start], st.delim)
		closes[st.end] = append([]string{st.delim}, closes[st.end]...)
	}

	return opens, closes
}

func writeStyledNewline(out *strings.Builder, active []string) {
	for _, d := range slices.Backward(active) {
		out.WriteString(d)
	}

	out.WriteByte('\n')

	for _, d := range active {
		out.WriteString(d)
	}
}

func applyStyleBoundsAt(out *strings.Builder, active []string, pos int, opens, closes map[int][]string) []string {
	if len(closes) > 0 {
		for _, d := range closes[pos] {
			out.WriteString(d)
			active = popStyleDelim(active, d)
		}
	}

	if len(opens) > 0 {
		for _, d := range opens[pos] {
			out.WriteString(d)
			active = append(active, d)
		}
	}

	return active
}

func renderFormattedUTF16(units []uint16, mentions []utf16Mention, opens, closes map[int][]string) string {
	var (
		out    strings.Builder
		active []string
		mi     int
	)

	out.Grow(len(units) + len(opens)*4 + len(closes)*4)

	hasBounds := len(opens) > 0 || len(closes) > 0

	for pos := 0; pos < len(units); {
		if hasBounds {
			active = applyStyleBoundsAt(&out, active, pos, opens, closes)
		}

		for mi < len(mentions) && mentions[mi].start < pos {
			mi++
		}

		if mi < len(mentions) && mentions[mi].start == pos {
			out.WriteString(mentions[mi].text)
			pos = mentions[mi].end
			mi++

			continue
		}

		var r rune
		if utf16.IsSurrogate(rune(units[pos])) && pos+1 < len(units) {
			r = utf16.DecodeRune(rune(units[pos]), rune(units[pos+1]))
			pos += 2
		} else {
			r = rune(units[pos])
			pos++
		}

		if r == '\n' && len(active) > 0 {
			writeStyledNewline(&out, active)

			continue
		}

		out.WriteRune(r)
	}

	if len(closes) > 0 {
		for _, d := range closes[len(units)] {
			out.WriteString(d)
		}
	}

	return out.String()
}

func popStyleDelim(active []string, delim string) []string {
	for i, d := range slices.Backward(active) {
		if d == delim {
			return append(active[:i], active[i+1:]...)
		}
	}

	return active
}

func styleMarkdownDelim(style string) string {
	switch style {
	case styleBold:
		return "**"
	case styleItalic:
		return "*"
	case "STRIKETHROUGH":
		return "~~"
	case styleMonospace:
		return "`"
	case "SPOILER":
		return "||"
	default:
		return ""
	}
}

func unwrapCTCPAction(text string) (string, bool) {
	after, ok := strings.CutPrefix(text, "\x01ACTION ")
	if !ok {
		return text, false
	}

	return strings.TrimSuffix(after, "\x01"), true
}

func utf16StringLen(s string) uint32 {
	var n uint32
	for _, r := range s {
		n += runeUTF16Len(r)
	}

	return n
}

// formatOutboundMessage unwraps IRC CTCP ACTION (/me), parses outbound Markdown
// into Signal TextStyles (when DisableMarkdown is false), and, for groups,
// resolves @nick mentions into \uFFFC placeholders while adjusting style UTF-16 offsets.
func (s *Signal) formatOutboundMessage(text, convID string, isGroup bool) (string, []signalclient.Mention, []signalclient.TextStyle) {
	body, isAction := unwrapCTCPAction(text)

	var styles []signalclient.TextStyle

	if !s.FormatterConfig().DisableMarkdown {
		body, styles = parseOutboundMarkdown(body)
	}

	if isAction {
		if totalLen := utf16StringLen(body); totalLen > 0 {
			styles = slices.DeleteFunc(styles, func(st signalclient.TextStyle) bool {
				return st.Style == styleItalic
			})
			styles = append([]signalclient.TextStyle{{
				Style:  styleItalic,
				Start:  0,
				Length: totalLen,
			}}, styles...)
		}
	}

	if !isGroup {
		return body, nil, styles
	}

	body, mentions, styles := s.buildOutboundMentionsWithStyles(body, convID, styles)

	return body, mentions, styles
}

type mdDelim struct {
	token  string
	styles []string
}

var outboundMDDelims = []mdDelim{
	{token: "***", styles: []string{styleBold, styleItalic}},
	{token: "**", styles: []string{styleBold}},
	{token: "~~", styles: []string{"STRIKETHROUGH"}},
	{token: "||", styles: []string{"SPOILER"}},
	{token: "`", styles: []string{styleMonospace}},
	{token: "*", styles: []string{styleItalic}},
	{token: "_", styles: []string{styleItalic}},
}

// parseOutboundMarkdown converts inline Markdown (**bold**, *italic*, _italic_,
// ~~strike~~, ||spoiler||, `code`) into plain text plus UTF-16 TextStyle ranges,
// supporting nested non-code spans and backslash escapes.
func parseOutboundMarkdown(text string) (string, []signalclient.TextStyle) {
	if !strings.ContainsAny(text, "*_~|`\\") {
		return text, nil
	}

	out, styles := parseMarkdownSpan(text)
	if len(styles) == 0 && out == text {
		return text, nil
	}

	return out, styles
}

//nolint:funlen
func parseMarkdownSpan(text string) (string, []signalclient.TextStyle) {
	var (
		out      strings.Builder
		styles   []signalclient.TextStyle
		utf16Pos uint32
	)

	for i := 0; i < len(text); {
		if text[i] == '\\' && i+1 < len(text) && isEscapableMDChar(text[i+1]) {
			r, size := decodeUTF8Rune(text[i+1:])
			out.WriteRune(r)
			utf16Pos += runeUTF16Len(r)
			i += 1 + size

			continue
		}

		if d, endIdx, ok := matchMDDelim(text, i); ok {
			inner := text[i+len(d.token) : endIdx]
			startPos := utf16Pos

			var (
				rendered string
				nested   []signalclient.TextStyle
			)

			if len(d.styles) == 1 && d.styles[0] == styleMonospace {
				rendered = inner
			} else {
				rendered, nested = parseMarkdownSpan(inner)
			}

			for _, r := range rendered {
				out.WriteRune(r)
				utf16Pos += runeUTF16Len(r)
			}

			if utf16Pos > startPos {
				for _, stName := range d.styles {
					styles = append(styles, signalclient.TextStyle{
						Style:  stName,
						Start:  startPos,
						Length: utf16Pos - startPos,
					})
				}

				for _, st := range nested {
					st.Start += startPos
					styles = append(styles, st)
				}
			}

			i = endIdx + len(d.token)

			continue
		}

		r, size := decodeUTF8Rune(text[i:])
		out.WriteRune(r)
		utf16Pos += runeUTF16Len(r)
		i += size
	}

	return out.String(), styles
}

func matchMDDelim(text string, i int) (mdDelim, int, bool) {
	rest := text[i:]

	for _, d := range outboundMDDelims {
		if !strings.HasPrefix(rest, d.token) {
			continue
		}

		afterOpen := i + len(d.token)
		if afterOpen >= len(text) {
			continue
		}

		if !validOpeningDelim(text, i, afterOpen, d.token) {
			continue
		}

		closeIdx := findClosingDelim(text, afterOpen, d.token)
		if closeIdx <= afterOpen {
			continue
		}

		return d, closeIdx, true
	}

	return mdDelim{}, 0, false
}

func validOpeningDelim(text string, openIdx, afterOpen int, token string) bool {
	if token == "*" && (text[afterOpen] == '*' || text[afterOpen] == ' ') {
		return false
	}

	if token == "_" {
		if text[afterOpen] == '_' || text[afterOpen] == ' ' {
			return false
		}

		if openIdx > 0 && isWordByte(text[openIdx-1]) {
			return false
		}
	}

	return true
}

func findClosingDelim(text string, start int, token string) int {
	for j := start; j < len(text); {
		if token != "`" && text[j] == '\\' && j+1 < len(text) {
			j += 2

			continue
		}

		if strings.HasPrefix(text[j:], token) && validClosingDelim(text, j, token) {
			return j
		}

		j++
	}

	return -1
}

func validClosingDelim(text string, j int, token string) bool {
	switch token {
	case "**":
		// In a "***" run closing a nested "*italic*" inside "**bold ...**",
		// leave the first "*" for the inner italic span and close "**" at j+1.
		return j+2 >= len(text) || text[j+2] != '*'
	case "*":
		return text[j-1] != ' ' && (j+1 >= len(text) || text[j+1] != '*')
	case "_":
		afterClose := j + len(token)

		return text[j-1] != ' ' && (afterClose >= len(text) || !isWordByte(text[afterClose]))
	default:
		return true
	}
}

func isEscapableMDChar(b byte) bool {
	return b == '*' || b == '_' || b == '~' || b == '|' || b == '`' || b == '\\'
}

func isWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func runeUTF16Len(r rune) uint32 {
	if r > 0xFFFF {
		return 2
	}

	return 1
}

func decodeUTF8Rune(s string) (rune, int) {
	if s == "" {
		return 0, 0
	}

	return utf8.DecodeRuneInString(s)
}

// buildOutboundMentionsWithStyles replaces @nick tokens matching known group
// members with Signal's \uFFFC placeholder and adjusts any TextStyle UTF-16 ranges.
func (s *Signal) buildOutboundMentionsWithStyles(text, groupID string, styles []signalclient.TextStyle) (string, []signalclient.Mention, []signalclient.TextStyle) {
	if !strings.Contains(text, "@") || s.sc == nil {
		return text, nil, styles
	}

	g := s.sc.GetGroup(groupID)
	if g == nil || len(g.Members) == 0 {
		return text, nil, styles
	}

	memberSet := make(map[string]struct{}, len(g.Members))
	for _, aci := range g.Members {
		memberSet[aci] = struct{}{}
	}

	var (
		out      strings.Builder
		mentions []signalclient.Mention
		utf16Pos uint32
	)

	adjStyles := append([]signalclient.TextStyle(nil), styles...)
	runes := []rune(text)

	for i := 0; i < len(runes); {
		if aci, nextIdx, ok := s.matchMentionAt(runes, i, memberSet); ok {
			origLen := utf16SliceLen(runes[i:nextIdx])

			out.WriteRune(mentionPlaceholder)

			mentions = append(mentions, signalclient.Mention{
				AuthorACI: aci,
				Start:     utf16Pos,
				Length:    1,
			})
			adjustStylesForReplacement(adjStyles, utf16Pos, origLen, 1)
			utf16Pos++
			i = nextIdx

			continue
		}

		r := runes[i]
		out.WriteRune(r)
		utf16Pos += runeUTF16Len(r)
		i++
	}

	return out.String(), mentions, adjStyles
}

func utf16SliceLen(runes []rune) uint32 {
	var n uint32
	for _, r := range runes {
		n += runeUTF16Len(r)
	}

	return n
}

func adjustStylesForReplacement(styles []signalclient.TextStyle, start, origLen, newLen uint32) {
	if origLen == newLen {
		return
	}

	diff := int64(newLen) - int64(origLen)
	origEnd := start + origLen
	newEnd := start + newLen

	for i := range styles {
		sStart := mapReplacementBoundary(styles[i].Start, start, origEnd, newEnd, diff)
		sEnd := mapReplacementBoundary(styles[i].Start+styles[i].Length, start, origEnd, newEnd, diff)
		styles[i].Start = sStart

		if sEnd > sStart {
			styles[i].Length = sEnd - sStart
		} else {
			styles[i].Length = 0
		}
	}
}

func mapReplacementBoundary(pos, start, origEnd, newEnd uint32, diff int64) uint32 {
	if pos <= start {
		return pos
	}

	if pos >= origEnd {
		return uint32(int64(pos) + diff) //nolint:gosec // Bounded by text length.
	}

	return newEnd
}

func (s *Signal) matchMentionAt(runes []rune, i int, memberSet map[string]struct{}) (string, int, bool) {
	if runes[i] != '@' || (i > 0 && isMentionWordRune(runes[i-1])) {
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

		aci := s.aciByIRCNick(string(runes[i+1 : end]))
		if aci == "" {
			continue
		}

		if _, ok := memberSet[aci]; ok {
			return aci, end, true
		}
	}

	return "", 0, false
}

func isMentionWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.'
}

func (s *Signal) resolveReactionEmoji(raw string) string {
	cleaned := strings.Trim(strings.TrimSpace(raw), ":")
	if cleaned == "" {
		return raw
	}

	if emoji, ok := utils.EmojiFromAlias(cleaned, s.FormatterConfig().CustomEmoji); ok && emoji != "" {
		return emoji
	}

	return raw
}
