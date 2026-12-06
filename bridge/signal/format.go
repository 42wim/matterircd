//go:build signal

package signal

import (
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/42wim/matterircd/utils"
	"github.com/matterbridge/signalclient"
)

const mentionPlaceholder = '\uFFFC'

type utf16Replacement struct {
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

	var reps []utf16Replacement

	for _, m := range post.Mentions {
		start := int(m.Start)
		end := start + int(m.Length)

		if start < 0 || end > len(units) || start >= end {
			continue
		}

		nick := s.nickByUserACI(m.AuthorACI)
		reps = append(reps, utf16Replacement{start: start, end: end, text: "@" + nick})
	}

	for _, st := range post.TextStyles {
		start := int(st.Start)
		end := start + int(st.Length)

		if start < 0 || end > len(units) || start >= end {
			continue
		}

		delim := styleMarkdownDelim(st.Style)
		if delim == "" {
			continue
		}

		sliceText := string(utf16.Decode(units[start:end]))
		reps = append(reps, utf16Replacement{start: start, end: end, text: delim + sliceText + delim})
	}

	if len(reps) == 0 {
		return post.Text
	}

	return applyUTF16Replacements(units, reps)
}

func applyUTF16Replacements(units []uint16, reps []utf16Replacement) string {
	// Sort descending by start offset so non-overlapping replacements can be applied in-place.
	slices.SortFunc(reps, func(a, b utf16Replacement) int {
		if a.start != b.start {
			return b.start - a.start
		}

		return b.end - a.end
	})

	lastStart := len(units) + 1
	outUnits := append([]uint16(nil), units...)

	for _, r := range reps {
		if r.end > lastStart {
			continue
		}

		repUnits := utf16.Encode([]rune(r.text))
		next := make([]uint16, 0, len(outUnits)-(r.end-r.start)+len(repUnits))
		next = append(next, outUnits[:r.start]...)
		next = append(next, repUnits...)
		next = append(next, outUnits[r.end:]...)
		outUnits = next
		lastStart = r.start
	}

	return string(utf16.Decode(outUnits))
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
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.'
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
