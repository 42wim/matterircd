//go:build signal

package signal

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/42wim/matterircd/utils"
	"github.com/matterbridge/signalclient"
)

const mentionPlaceholder = '\uFFFC'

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
	opens := make(map[int][]string)
	closes := make(map[int][]string)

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

		opens[start] = append(opens[start], delim)
		// Prepend closing delimiter so nested styles close in LIFO order.
		closes[end] = append([]string{delim}, closes[end]...)
	}

	return opens, closes
}

func renderFormattedUTF16(units []uint16, mentions []utf16Mention, opens, closes map[int][]string) string {
	var (
		out strings.Builder
		mi  int
	)

	for pos := 0; pos < len(units); {
		for _, d := range closes[pos] {
			out.WriteString(d)
		}

		for _, d := range opens[pos] {
			out.WriteString(d)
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

		if utf16.IsSurrogate(rune(units[pos])) && pos+1 < len(units) {
			out.WriteRune(utf16.DecodeRune(rune(units[pos]), rune(units[pos+1])))
			pos += 2
		} else {
			out.WriteRune(rune(units[pos]))
			pos++
		}
	}

	for _, d := range closes[len(units)] {
		out.WriteString(d)
	}

	return out.String()
}

func styleMarkdownDelim(style string) string {
	switch style {
	case "BOLD":
		return "**"
	case "ITALIC":
		return "*"
	case "STRIKETHROUGH":
		return "~~"
	case "MONOSPACE":
		return "`"
	case "SPOILER":
		return "||"
	default:
		return ""
	}
}

// buildOutboundMentions replaces @nick tokens matching known group members with
// Signal's \uFFFC placeholder and returns the corresponding UTF-16 Mention ranges.
func (s *Signal) buildOutboundMentions(text string, groupID string) (string, []signalclient.Mention) {
	if !strings.Contains(text, "@") || s.sc == nil {
		return text, nil
	}

	g := s.sc.GetGroup(groupID)
	if g == nil || len(g.Members) == 0 {
		return text, nil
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

	runes := []rune(text)

	for i := 0; i < len(runes); {
		if aci, nextIdx, ok := s.matchMentionAt(runes, i, memberSet); ok {
			out.WriteRune(mentionPlaceholder)

			mentions = append(mentions, signalclient.Mention{
				AuthorACI: aci,
				Start:     utf16Pos,
				Length:    1,
			})
			utf16Pos++
			i = nextIdx

			continue
		}

		r := runes[i]
		out.WriteRune(r)

		if r > 0xFFFF {
			utf16Pos += 2
		} else {
			utf16Pos++
		}

		i++
	}

	return out.String(), mentions
}

func (s *Signal) matchMentionAt(runes []rune, i int, memberSet map[string]struct{}) (string, int, bool) {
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

	aci := s.aciByIRCNick(string(runes[i+1 : j]))
	if aci == "" {
		return "", 0, false
	}

	if _, ok := memberSet[aci]; !ok {
		return "", 0, false
	}

	return aci, j, true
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
