package msteams

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/matterbridge/msteamsclient"
)

const (
	maxIRCChannelNameLen = 64
	maxIRCNickLen        = 48
	selfNotesConvID      = "48:notes"
	dmUnqSuffix          = "@unq.gbl.spaces"
)

type nameDiff struct {
	renamed      []string
	removed      []string
	changedUsers []string
}

// rebuildNames computes deterministic, collision-free IRC channel names for all
// cached Teams channels and group chats, and IRC nicks for cached users.
func (m *MSTeams) rebuildNames() {
	_ = m.rebuildNamesWithDiff()
}

// rebuildNamesWithDiff rebuilds IRC names and returns:
//  1. renamed: IDs of non-DM conversations whose IRC channel name changed from a previous
//     non-empty name, ordered so vacated names are released before being claimed.
//  2. removed: IDs of previously known non-DM conversations removed from the active cache.
//  3. changedUsers: MRIs of previously known users whose IRC nick or display/real name changed,
//     ordered so displaced nicks vacate before another user claims them.
func (m *MSTeams) rebuildNamesWithDiff() nameDiff {
	if m.mc == nil {
		return nameDiff{}
	}

	convs := m.mc.GetChannels()
	users := m.mc.GetUsers()
	teams := m.mc.GetTeams()
	prefixMain := m.cfg.MSTeams().PrefixMainTeam

	m.namesMu.Lock()
	defer m.namesMu.Unlock()

	prevChanByID := m.chanByID

	changedUsers := m.rebuildNicksLocked(users)
	m.rebuildChannelNamesLocked(convs, teams, prefixMain)

	return nameDiff{
		renamed:      orderRenamedChannels(prevChanByID, m.chanByID),
		removed:      diffRemovedChannels(prevChanByID, m.chanByID),
		changedUsers: changedUsers,
	}
}

func isDirectConvID(id string) bool {
	return id == selfNotesConvID || strings.HasSuffix(id, dmUnqSuffix)
}

func diffRemovedChannels(prevChanByID, nextChanByID map[string]string) []string {
	var removed []string

	for id, oldName := range prevChanByID {
		if _, exists := nextChanByID[id]; exists {
			continue
		}

		if oldName == "" || oldName == id || isDirectConvID(id) {
			continue
		}

		removed = append(removed, id)
	}

	slices.Sort(removed)

	return removed
}

func orderRenamedChannels(prevChanByID, nextChanByID map[string]string) []string {
	var remaining []string

	for id, newName := range nextChanByID {
		oldName := prevChanByID[id]
		if oldName == "" || oldName == newName || oldName == id || newName == id || isDirectConvID(id) {
			continue
		}

		remaining = append(remaining, id)
	}

	return orderRenamedEntries(remaining, prevChanByID, nextChanByID)
}

func orderRenamedEntries(remaining []string, prevByID, nextByID map[string]string) []string {
	if len(remaining) <= 1 {
		return remaining
	}

	slices.Sort(remaining)

	ordered := make([]string, 0, len(remaining))

	for len(remaining) > 0 {
		oldNames := make(map[string]struct{}, len(remaining))
		for _, id := range remaining {
			if oldName := prevByID[id]; oldName != "" && !strings.EqualFold(oldName, nextByID[id]) {
				oldNames[strings.ToLower(oldName)] = struct{}{}
			}
		}

		var nextRemaining []string

		progressed := false

		for _, id := range remaining {
			if _, occupied := oldNames[strings.ToLower(nextByID[id])]; occupied {
				nextRemaining = append(nextRemaining, id)
			} else {
				ordered = append(ordered, id)
				progressed = true
			}
		}

		if !progressed {
			ordered = append(ordered, nextRemaining...)

			break
		}

		remaining = nextRemaining
	}

	return ordered
}

func realNameForUser(u *msteamsclient.User, nick string) string {
	fullName := strings.TrimSpace(strings.TrimSpace(u.GivenName) + " " + strings.TrimSpace(u.Surname))

	return cmp.Or(strings.TrimSpace(u.DisplayName), fullName, nick)
}

func (m *MSTeams) rebuildNicksLocked(users []*msteamsclient.User) []string {
	slices.SortFunc(users, func(a, b *msteamsclient.User) int {
		return strings.Compare(a.MRI, b.MRI)
	})

	prevNickByMRI := m.nickByMRI
	prevRealByMRI := m.realByMRI
	nickByMRI := make(map[string]string, len(users))
	mriByNick := make(map[string]string, len(users))
	realByMRI := make(map[string]string, len(users))

	var changed []string

	for _, u := range users {
		if u == nil || u.MRI == "" {
			continue
		}

		base := baseNickForUser(u)
		nick := deduplicateName(base, u.MRI, mriByNick, maxIRCNickLen)
		realName := realNameForUser(u, nick)

		nickByMRI[u.MRI] = nick
		mriByNick[strings.ToLower(nick)] = u.MRI
		realByMRI[u.MRI] = realName

		if prevNick, hadPrev := prevNickByMRI[u.MRI]; hadPrev {
			prevReal, hadPrevReal := prevRealByMRI[u.MRI]
			if prevNick != nick || (hadPrevReal && prevReal != realName) {
				changed = append(changed, u.MRI)
			}
		}
	}

	m.nickByMRI = nickByMRI
	m.mriByNick = mriByNick
	m.realByMRI = realByMRI

	return orderRenamedEntries(changed, prevNickByMRI, nickByMRI)
}

func (m *MSTeams) rebuildChannelNamesLocked(convs []*msteamsclient.Conversation, teams []*msteamsclient.Team, prefixMain bool) {
	slices.SortFunc(convs, func(a, b *msteamsclient.Conversation) int {
		return strings.Compare(a.ID, b.ID)
	})

	primaryTeamID := ""

	if len(teams) > 0 {
		slices.SortFunc(teams, func(a, b *msteamsclient.Team) int {
			return strings.Compare(a.ID, b.ID)
		})
		primaryTeamID = teams[0].ID
	}

	multiTeam := len(teams) > 1

	chanByID := make(map[string]string, len(convs))
	idByChan := make(map[string]string, len(convs))

	for _, conv := range convs {
		if conv == nil || conv.ID == "" {
			continue
		}

		if conv.Type == msteamsclient.ConversationDM || conv.Type == msteamsclient.ConversationSelfNote {
			chanByID[conv.ID] = conv.ID

			continue
		}

		base := m.baseChannelNameLocked(conv, primaryTeamID, multiTeam, prefixMain)
		name := deduplicateName(base, conv.ID, idByChan, maxIRCChannelNameLen)

		chanByID[conv.ID] = name
		idByChan[strings.ToLower(name)] = conv.ID
	}

	m.chanByID = chanByID
	m.idByChan = idByChan
}

func (m *MSTeams) baseChannelNameLocked(conv *msteamsclient.Conversation, primaryTeamID string, multiTeam, prefixMain bool) string {
	switch conv.Type {
	case msteamsclient.ConversationChannel:
		chSlug := sanitizeIRCChannelPart(conv.DisplayName)
		if chSlug == "" {
			chSlug = shortHash(conv.ID)
		}

		teamSlug := sanitizeIRCChannelPart(conv.TeamName)
		if teamSlug != "" && (prefixMain || multiTeam || (primaryTeamID != "" && conv.TeamID != primaryTeamID)) {
			return teamSlug + "-" + chSlug
		}

		return chSlug

	default:
		// Named group/meeting chats use #<topic>; unnamed ones use #<member1-member2-...>
		// matching Mattermost's group-DM channel naming.
		topicSlug := sanitizeIRCChannelPart(conv.Topic)
		if topicSlug == "" {
			topicSlug = sanitizeIRCChannelPart(conv.DisplayName)
		}

		if topicSlug != "" {
			return topicSlug
		}

		return m.groupMembersSlugLocked(conv)
	}
}

func (m *MSTeams) groupMembersSlugLocked(conv *msteamsclient.Conversation) string {
	me := m.mc.Me()

	myMRI := ""
	if me != nil {
		myMRI = me.MRI
	}

	parts := make([]string, 0, len(conv.Members))

	for _, mri := range conv.Members {
		if mri == "" || mri == myMRI {
			continue
		}

		nick := m.nickByMRI[mri]
		if nick == "" {
			if u := m.mc.GetUser(mri); u != nil {
				nick = baseNickForUser(u)
			} else {
				nick = shortHash(mri)
			}
		}

		slug := sanitizeIRCChannelPart(nick)
		if slug != "" {
			parts = append(parts, slug)
		}
	}

	if len(parts) == 0 {
		return shortHash(conv.ID)
	}

	slices.Sort(parts)

	return strings.Join(parts, "-")
}

func (m *MSTeams) ircChannelName(convID string) string {
	m.namesMu.RLock()
	name := m.chanByID[convID]
	m.namesMu.RUnlock()

	if name != "" {
		return name
	}

	// Lazily compute if a new conversation arrived since the last sync.
	m.rebuildNames()

	m.namesMu.RLock()
	name = m.chanByID[convID]
	m.namesMu.RUnlock()

	if name != "" {
		return name
	}

	return convID
}

func (m *MSTeams) conversationIDByName(name string) string {
	raw := strings.TrimSpace(name)
	explicitChannel := strings.HasPrefix(raw, "#")

	trimmed := strings.TrimPrefix(raw, "#")
	if trimmed == "" {
		return ""
	}

	m.namesMu.RLock()
	id := m.idByChan[strings.ToLower(trimmed)]
	m.namesMu.RUnlock()

	if id != "" {
		if explicitChannel && m.isDMConversation(id) {
			return ""
		}

		return id
	}

	if m.mc != nil && m.mc.GetChannel(trimmed) != nil {
		if explicitChannel && m.isDMConversation(trimmed) {
			return ""
		}

		return trimmed
	}

	return ""
}

func (m *MSTeams) nickForMRI(mri string) string {
	if mri == "" {
		return ""
	}

	m.namesMu.RLock()
	nick := m.nickByMRI[mri]
	m.namesMu.RUnlock()

	if nick != "" {
		return nick
	}

	if m.mc == nil {
		return "user-" + shortHash(mri)
	}

	u := m.mc.GetUser(mri)
	if u == nil {
		return "user-" + shortHash(mri)
	}

	base := baseNickForUser(u)

	m.namesMu.Lock()
	if existing := m.nickByMRI[mri]; existing != "" {
		m.namesMu.Unlock()

		return existing
	}

	nick = deduplicateName(base, mri, m.mriByNick, maxIRCNickLen)
	m.nickByMRI[mri] = nick
	m.mriByNick[strings.ToLower(nick)] = mri

	if m.realByMRI == nil {
		m.realByMRI = make(map[string]string)
	}

	m.realByMRI[mri] = realNameForUser(u, nick)
	m.namesMu.Unlock()

	return nick
}

func (m *MSTeams) mriForNick(nick string) string {
	if nick == "" {
		return ""
	}

	m.namesMu.RLock()
	mri := m.mriByNick[strings.ToLower(nick)]
	m.namesMu.RUnlock()

	return mri
}

func baseNickForUser(u *msteamsclient.User) string {
	if u.Email != "" {
		local, _, _ := strings.Cut(u.Email, "@")
		if nick := sanitizeIRCNick(local); nick != "" {
			return nick
		}
	}

	if u.UPN != "" {
		local, _, _ := strings.Cut(u.UPN, "@")
		if nick := sanitizeIRCNick(local); nick != "" {
			return nick
		}
	}

	if nick := sanitizeIRCNick(u.DisplayName); nick != "" {
		return nick
	}

	return "user-" + shortHash(u.MRI)
}

func sanitizeIRCNick(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}

	var b strings.Builder

	b.Grow(len(raw))

	lastSep := false
	for _, r := range raw {
		lastSep = writeSanitizedNickRune(&b, r, lastSep)
	}

	nick := strings.TrimRight(b.String(), ".-_")
	if nick == "" {
		return ""
	}

	if nick[0] >= '0' && nick[0] <= '9' {
		nick = "u" + nick
	}

	if len(nick) > maxIRCNickLen {
		nick = truncateUTF8(nick, maxIRCNickLen)
	}

	return nick
}

func writeSanitizedNickRune(b *strings.Builder, r rune, lastSep bool) bool {
	if unicode.IsLetter(r) || unicode.IsDigit(r) {
		b.WriteRune(unicode.ToLower(r))

		return false
	}

	if b.Len() == 0 || lastSep {
		return lastSep
	}

	switch {
	case r == '.' || r == '-' || r == '_':
		b.WriteRune(r)

		return true
	case unicode.IsSpace(r):
		b.WriteByte('.')

		return true
	default:
		return lastSep
	}
}

func sanitizeIRCChannelPart(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}

	var b strings.Builder

	b.Grow(len(raw))

	lastDash := false

	for _, r := range raw {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(unicode.ToLower(r))

			lastDash = false
		case r == '_' || r == '.':
			if b.Len() > 0 && !lastDash {
				b.WriteRune(r)

				lastDash = true
			}
		default:
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')

				lastDash = true
			}
		}
	}

	return strings.Trim(b.String(), "-_.")
}

func deduplicateName(base, uniqueKey string, used map[string]string, maxLen int) string {
	if len(base) > maxLen {
		base = strings.TrimRight(truncateUTF8(base, maxLen), "-_.")
	}

	if base == "" {
		base = shortHash(uniqueKey)
	}

	lower := strings.ToLower(base)
	if existing, taken := used[lower]; !taken || existing == uniqueKey {
		return base
	}

	suffix := "-" + shortHash(uniqueKey)
	prefixMax := max(maxLen-len(suffix), 1)

	prefix := base
	if len(prefix) > prefixMax {
		prefix = strings.TrimRight(truncateUTF8(prefix, prefixMax), "-_.")
	}

	return prefix + suffix
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}

	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}

	return s[:end]
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))

	return hex.EncodeToString(sum[:2])
}
