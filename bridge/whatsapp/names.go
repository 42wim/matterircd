package whatsapp

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"unicode"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/whatsappclient"
)

const (
	maxIRCChannelNameLen = 64
	maxIRCNickLen        = 48
	maxFallbackNicks     = 4096
)

func (w *WhatsApp) rebuildNicks() []string {
	if w.wc == nil {
		return nil
	}

	users := w.wc.GetUsers()

	w.namesMu.Lock()
	defer w.namesMu.Unlock()

	return w.rebuildNicksLocked(users)
}

func (w *WhatsApp) rebuildNames() []string {
	renamed, _ := w.rebuildNamesWithDiff()

	return renamed
}

func (w *WhatsApp) rebuildNamesWithDiff() ([]string, []string) {
	if w.wc == nil {
		return nil, nil
	}

	users := w.wc.GetUsers()
	groups := w.wc.GetGroups()

	w.namesMu.Lock()
	defer w.namesMu.Unlock()

	changedUsers := w.rebuildNicksLocked(users)
	renamedChans := w.rebuildChannelNamesLocked(groups)

	return renamedChans, changedUsers
}

func (w *WhatsApp) rebuildNicksLocked(users []*whatsappclient.User) []string {
	slices.SortFunc(users, func(a, b *whatsappclient.User) int {
		return strings.Compare(a.JID, b.JID)
	})

	prevNickByJID := w.nickByJID
	prevRealByJID := w.realByJID
	prevIdentByJID := w.identByJID
	nickByJID := make(map[string]string, len(users))
	jidByNick := make(map[string]string, len(users))
	realByJID := make(map[string]string, len(users))
	identByJID := make(map[string]string, len(users))

	var changed []string

	for _, u := range users {
		if u == nil || u.JID == "" {
			continue
		}

		base := baseNickForUser(u)
		nick := deduplicateName(base, u.JID, jidByNick, maxIRCNickLen)
		display := firstNonEmpty(u.ContactName, u.PushName, u.BusinessName, u.PhoneNumber, nick)
		realName := formatUserRealName(u, display)
		ident := whatsappIdent(u)

		nickByJID[u.JID] = nick
		jidByNick[strings.ToLower(nick)] = u.JID
		realByJID[u.JID] = realName
		identByJID[u.JID] = ident

		prevNick, hadPrev := prevNickByJID[u.JID]
		if !hadPrev && w.fallbackNicks != nil {
			prevNick, hadPrev = w.fallbackNicks[u.JID]
			if hadPrev {
				delete(w.fallbackNicks, u.JID)
			}
		}

		if hadPrev {
			prevReal, hadPrevReal := prevRealByJID[u.JID]
			prevIdent, hadPrevIdent := prevIdentByJID[u.JID]

			if prevNick != nick || (hadPrevReal && prevReal != realName) || (hadPrevIdent && prevIdent != ident) {
				changed = append(changed, u.JID)
			}
		}
	}

	w.nickByJID = nickByJID
	w.jidByNick = jidByNick
	w.realByJID = realByJID
	w.identByJID = identByJID

	return changed
}

func (w *WhatsApp) rebuildChannelNamesLocked(groups []*whatsappclient.Group) []string {
	slices.SortFunc(groups, func(a, b *whatsappclient.Group) int {
		return strings.Compare(a.ID, b.ID)
	})

	prevByID := w.chanByID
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

	w.chanByID = chanByID
	w.idByChan = idByChan
	w.groupAdmins = groupAdmins

	return renamed
}

func (w *WhatsApp) nickByUserJID(jid string) string {
	w.namesMu.RLock()
	nick := w.nickByJID[jid]
	w.namesMu.RUnlock()

	if nick != "" {
		return nick
	}

	fallback := shortJID(jid)
	w.recordFallbackNick(jid, fallback)

	return fallback
}

func (w *WhatsApp) recordFallbackNick(jid, fallback string) {
	if jid == "" || fallback == "" {
		return
	}

	w.namesMu.Lock()
	if w.nickByJID[jid] == "" {
		if w.fallbackNicks == nil {
			w.fallbackNicks = make(map[string]string)
		}

		if _, exists := w.fallbackNicks[jid]; !exists && len(w.fallbackNicks) < maxFallbackNicks {
			w.fallbackNicks[jid] = fallback
		}
	}
	w.namesMu.Unlock()
}

func (w *WhatsApp) jidByIRCNick(nick string) string {
	w.namesMu.RLock()
	jid := w.jidByNick[strings.ToLower(nick)]
	w.namesMu.RUnlock()

	return jid
}

func (w *WhatsApp) channelNameByID(groupID string) string {
	w.namesMu.RLock()
	name := w.chanByID[groupID]
	w.namesMu.RUnlock()

	if name != "" {
		return name
	}

	return "group-" + shortHash(groupID)
}

func (w *WhatsApp) channelIDByName(name string) string {
	w.namesMu.RLock()
	id := w.idByChan[strings.ToLower(name)]
	w.namesMu.RUnlock()

	return id
}

func isASCIIPhoneDigits(s string) bool {
	if s == "" {
		return false
	}

	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}

	return true
}

func jidLocalpart(jid string) string {
	local, _, _ := strings.Cut(jid, "@")
	return local
}

func jidIdentFallback(jid string) string {
	local, domain, ok := strings.Cut(jid, "@")
	if local == "" {
		return ""
	}

	if ok && strings.EqualFold(domain, "s.whatsapp.net") && isASCIIPhoneDigits(local) {
		return "+" + local
	}

	return local
}

func lidLocalpart(jid string) string {
	local, domain, ok := strings.Cut(jid, "@")
	if ok && strings.EqualFold(domain, "lid") {
		return local
	}

	return ""
}

func whatsappIdent(u *whatsappclient.User) string {
	if u == nil {
		return ""
	}

	if lid := jidLocalpart(u.LID); lid != "" {
		return lid
	}

	if lid := lidLocalpart(u.JID); lid != "" {
		return lid
	}

	return firstNonEmpty(u.PhoneNumber, jidIdentFallback(u.JID))
}

func (w *WhatsApp) userToBridgeInfo(u *whatsappclient.User) *bridge.UserInfo {
	nick := w.nickByUserJID(u.JID)
	display := firstNonEmpty(u.ContactName, u.PushName, u.BusinessName, u.PhoneNumber, nick)

	return &bridge.UserInfo{
		Nick:        nick,
		User:        u.JID,
		Ident:       whatsappIdent(u),
		Real:        formatUserRealName(u, display),
		DisplayName: display,
		Username:    firstNonEmpty(u.PhoneNumber, u.JID),
		Host:        ircHost,
		Me:          u.Me,
		Ghost:       !u.Me,
	}
}

func formatUserRealName(u *whatsappclient.User, display string) string {
	var extras []string

	if u.PushName != "" && !strings.EqualFold(u.PushName, display) {
		extras = append(extras, u.PushName)
	}

	if u.BusinessName != "" && !strings.EqualFold(u.BusinessName, display) {
		extras = append(extras, u.BusinessName)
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

func baseNickForUser(u *whatsappclient.User) string {
	for _, candidate := range []string{u.ContactName, u.PushName, u.BusinessName, u.PhoneNumber} {
		if slug := sanitizeIRCName(candidate); slug != "" {
			return slug
		}
	}

	return shortJID(u.JID)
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
	base = truncateRunes(base, maxLen)

	if existing, taken := used[strings.ToLower(base)]; !taken || existing == uniqueID {
		return base
	}

	suffix := "-" + shortHash(uniqueID)
	trim := max(maxLen-len(suffix), 1)
	base = truncateRunes(base, trim)

	return base + suffix
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}

	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}

		count++
	}

	return s
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))

	return hex.EncodeToString(sum[:3])
}

func shortJID(jid string) string {
	if user, _, ok := strings.Cut(jid, "@"); ok && user != "" {
		if len(user) > 12 {
			return "wa-" + strings.ToLower(user[:12])
		}

		return "wa-" + strings.ToLower(user)
	}

	return "wa-" + shortHash(jid)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}

	return ""
}
