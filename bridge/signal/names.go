//go:build signal

package signal

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/signalclient"
)

const (
	maxIRCChannelNameLen = 64
	maxIRCNickLen        = 48
	maxFallbackNicks     = 4096
)

func (s *Signal) rebuildNames() []string {
	renamed, _ := s.rebuildNamesWithDiff()

	return renamed
}

func (s *Signal) rebuildNamesWithDiff() ([]string, []string) {
	if s.sc == nil {
		return nil, nil
	}

	users := s.sc.GetUsers()
	groups := s.sc.GetGroups()

	s.namesMu.Lock()
	defer s.namesMu.Unlock()

	changedUsers := s.rebuildNicksLocked(users)
	renamedChans := s.rebuildChannelNamesLocked(groups)

	return renamedChans, changedUsers
}

func (s *Signal) rebuildNicksLocked(users []*signalclient.User) []string {
	slices.SortFunc(users, func(a, b *signalclient.User) int {
		return strings.Compare(a.ACI, b.ACI)
	})

	prevNickByACI := s.nickByACI
	prevRealByACI := s.realByACI
	nickByACI := make(map[string]string, len(users))
	aciByNick := make(map[string]string, len(users))
	realByACI := make(map[string]string, len(users))

	var changed []string

	for _, u := range users {
		if u == nil || u.ACI == "" {
			continue
		}

		base := baseNickForUser(u)
		nick := deduplicateName(base, u.ACI, aciByNick, maxIRCNickLen)
		display := firstNonEmpty(u.ContactName, u.ProfileName, u.Username, u.PhoneNumber, nick)
		realName := formatUserRealName(u, display)

		nickByACI[u.ACI] = nick
		aciByNick[strings.ToLower(nick)] = u.ACI
		realByACI[u.ACI] = realName

		prevNick, hadPrev := prevNickByACI[u.ACI]
		if !hadPrev && s.fallbackNicks != nil {
			prevNick, hadPrev = s.fallbackNicks[u.ACI]
			if hadPrev {
				delete(s.fallbackNicks, u.ACI)
			}
		}

		if hadPrev {
			prevReal, hadPrevReal := prevRealByACI[u.ACI]
			if prevNick != nick || (hadPrevReal && prevReal != realName) {
				changed = append(changed, u.ACI)
			}
		}
	}

	s.nickByACI = nickByACI
	s.aciByNick = aciByNick
	s.realByACI = realByACI

	return changed
}

func (s *Signal) rebuildChannelNamesLocked(groups []*signalclient.Group) []string {
	slices.SortFunc(groups, func(a, b *signalclient.Group) int {
		return strings.Compare(a.ID, b.ID)
	})

	prevByID := s.chanByID
	chanByID := make(map[string]string, len(groups))
	idByChan := make(map[string]string, len(groups))
	groupAdmins := make(map[string]map[string]struct{}, len(groups))

	var renamed []string

	for _, g := range groups {
		if g == nil || g.ID == "" {
			continue
		}

		base := sanitizeIRCName(g.Title)
		if base == "" {
			base = "group-" + shortHash(g.ID)
		}

		name := deduplicateName(base, g.ID, idByChan, maxIRCChannelNameLen)
		chanByID[g.ID] = name
		idByChan[strings.ToLower(name)] = g.ID

		if len(g.Admins) > 0 {
			admins := make(map[string]struct{}, len(g.Admins))
			for _, a := range g.Admins {
				admins[a] = struct{}{}
			}

			groupAdmins[g.ID] = admins
		} else {
			groupAdmins[g.ID] = nil
		}

		if prev, hadPrev := prevByID[g.ID]; hadPrev && prev != name {
			renamed = append(renamed, g.ID)
		}
	}

	s.chanByID = chanByID
	s.idByChan = idByChan
	s.groupAdmins = groupAdmins

	return renamed
}

func (s *Signal) nickByUserACI(aci string) string {
	s.namesMu.RLock()
	nick := s.nickByACI[aci]
	s.namesMu.RUnlock()

	if nick != "" {
		return nick
	}

	fallback := shortACI(aci)
	s.recordFallbackNick(aci, fallback)

	return fallback
}

func (s *Signal) recordFallbackNick(aci, fallback string) {
	if aci == "" || fallback == "" {
		return
	}

	s.namesMu.Lock()
	if s.nickByACI[aci] == "" {
		if s.fallbackNicks == nil {
			s.fallbackNicks = make(map[string]string)
		}

		if _, exists := s.fallbackNicks[aci]; !exists && len(s.fallbackNicks) < maxFallbackNicks {
			s.fallbackNicks[aci] = fallback
		}
	}
	s.namesMu.Unlock()
}

func (s *Signal) aciByIRCNick(nick string) string {
	s.namesMu.RLock()
	aci := s.aciByNick[strings.ToLower(nick)]
	s.namesMu.RUnlock()

	return aci
}

func (s *Signal) channelNameByID(groupID string) string {
	s.namesMu.RLock()
	name := s.chanByID[groupID]
	s.namesMu.RUnlock()

	if name != "" {
		return name
	}

	return "group-" + shortHash(groupID)
}

func (s *Signal) channelIDByName(name string) string {
	s.namesMu.RLock()
	id := s.idByChan[strings.ToLower(name)]
	s.namesMu.RUnlock()

	return id
}

func (s *Signal) userToBridgeInfo(u *signalclient.User) *bridge.UserInfo {
	nick := s.nickByUserACI(u.ACI)
	display := firstNonEmpty(u.ContactName, u.ProfileName, u.Username, u.PhoneNumber, nick)

	return &bridge.UserInfo{
		Nick:        nick,
		User:        u.ACI,
		Ident:       firstNonEmpty(u.ACI, u.PhoneNumber),
		Real:        formatUserRealName(u, display),
		DisplayName: display,
		Username:    firstNonEmpty(u.Username, u.PhoneNumber, u.ACI),
		Host:        ircHost,
		Me:          u.Me,
		Ghost:       !u.Me,
	}
}

func formatUserRealName(u *signalclient.User, display string) string {
	var extras []string

	if u.ProfileName != "" && !strings.EqualFold(u.ProfileName, display) {
		extras = append(extras, u.ProfileName)
	}

	if u.Username != "" && !strings.EqualFold(u.Username, display) {
		extras = append(extras, u.Username)
	}

	out := display
	if len(extras) > 0 {
		out = display + " (" + strings.Join(extras, ", ") + ")"
	}

	return sanitizeRealName(out)
}

func sanitizeRealName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\x00' {
			return ' '
		}

		return r
	}, s)
}

func baseNickForUser(u *signalclient.User) string {
	for _, candidate := range []string{u.Username, u.ContactName, u.ProfileName, u.PhoneNumber} {
		if slug := sanitizeIRCName(candidate); slug != "" {
			return slug
		}
	}

	return shortACI(u.ACI)
}

func sanitizeIRCName(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}

	var b strings.Builder

	prevDash := false

	for _, r := range raw {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(unicode.ToLower(r))

			prevDash = false
		case r == '-' || r == '_' || r == '.':
			if b.Len() > 0 && !prevDash {
				b.WriteRune(r)

				prevDash = true
			}
		default:
			if b.Len() > 0 && !prevDash {
				b.WriteByte('-')

				prevDash = true
			}
		}
	}

	return strings.Trim(b.String(), "-_.")
}

func deduplicateName(base, uniqueID string, used map[string]string, maxLen int) string {
	base = truncateUTF8Bytes(base, maxLen)

	if existing, taken := used[strings.ToLower(base)]; !taken || existing == uniqueID {
		return base
	}

	suffix := "-" + shortHash(uniqueID)
	trim := max(maxLen-len(suffix), 1)
	base = truncateUTF8Bytes(base, trim)

	return base + suffix
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}

	if len(s) <= maxBytes {
		return s
	}

	end := 0

	for i, r := range s {
		next := i + utf8.RuneLen(r)
		if next > maxBytes {
			break
		}

		end = next
	}

	return s[:end]
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))

	return hex.EncodeToString(sum[:3])
}

func shortACI(aci string) string {
	if len(aci) >= 8 {
		return "sig-" + strings.ToLower(aci[:8])
	}

	return "sig-" + shortHash(aci)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}

	return ""
}
