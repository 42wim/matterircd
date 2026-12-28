package slack

import (
	"cmp"
	"context"
	"html"
	"strings"
)

func sanitizeSlackNick(name string) string {
	hasSpace := false

	for i := range len(name) {
		b := name[i]
		if b <= ' ' || b >= 0x7f {
			hasSpace = true

			break
		}
	}

	if !hasSpace {
		return name
	}

	return strings.Join(strings.Fields(name), ".")
}

func (s *Slack) formatSlackToken(ctx context.Context, inner string) string {
	if inner == "" {
		return ""
	}

	switch inner[0] {
	case '@':
		id, label, _ := strings.Cut(inner[1:], "|")

		if id != "" {
			if su := s.sc.GetUserContext(ctx, id); su != nil {
				if nick := s.resolveSlackNick(su, s.cfg.Current()); nick != "" {
					return "@" + nick
				}
			}

			if name := s.sc.UserName(id); name != "" {
				return "@" + name
			}
		}

		if fallback := cmp.Or(label, id); fallback != "" {
			return "@" + fallback
		}

		return ""
	case '#':
		id, label, hasLabel := strings.Cut(inner[1:], "|")
		if hasLabel && label != "" {
			return "#" + label
		}

		return s.sc.GetChannelNameContext(ctx, id)
	case '!':
		id, label, hasLabel := strings.Cut(inner[1:], "|")
		if hasLabel && label != "" {
			return "@" + strings.TrimPrefix(label, "@")
		}

		return "@" + id
	default:
		link, _, _ := strings.Cut(inner, "|")
		if ch, ts, ok := parseSlackArchiveURL(link); ok {
			return link + " (" + encodeSlackID(ch, ts) + ")"
		}

		return link
	}
}

func (s *Slack) cleanupMessage(ctx context.Context, msg string) string {
	if !strings.ContainsRune(msg, '<') {
		return html.UnescapeString(msg)
	}

	var b strings.Builder

	b.Grow(len(msg))

	for i := 0; i < len(msg); {
		relStart := strings.IndexByte(msg[i:], '<')
		if relStart == -1 {
			b.WriteString(msg[i:])
			break
		}

		start := i + relStart
		b.WriteString(msg[i:start])

		relEnd := strings.IndexByte(msg[start+1:], '>')
		if relEnd == -1 {
			b.WriteString(msg[start:])
			break
		}

		inner := msg[start+1 : start+1+relEnd]
		if nextOpen := strings.IndexByte(inner, '<'); nextOpen != -1 {
			b.WriteString(msg[start : start+1+nextOpen])
			i = start + 1 + nextOpen

			continue
		}

		b.WriteString(s.formatSlackToken(ctx, inner))

		i = start + 1 + relEnd + 1
	}

	return html.UnescapeString(b.String())
}
