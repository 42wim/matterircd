package whatsappclient

import (
	"context"
	"slices"
	"strings"

	"go.mau.fi/whatsmeow/types"
)

// CacheUser inserts or merges a user record into UsersCache and indexes LID/phone aliases.
func (c *Client) CacheUser(u *User) {
	_ = c.cacheUserPushNameChanged(u)
}

func (c *Client) cacheUserPushNameChanged(u *User) bool {
	if u == nil || u.JID == "" {
		return false
	}

	c.Users.mu.Lock()
	defer c.Users.mu.Unlock()

	if canonical, ok := c.Users.lidToJID[u.JID]; ok && canonical != u.JID {
		cp := *u
		if cp.LID == "" {
			cp.LID = u.JID
		}

		cp.JID = canonical
		u = &cp
	}

	prevPushName := ""

	if u.LID != "" && u.JID != u.LID {
		if oldLID, hasOld := c.Users.users[u.LID]; hasOld && oldLID != nil {
			prevPushName = oldLID.PushName
			u = mergeUser(oldLID, u)
			delete(c.Users.users, u.LID)
		}
	}

	if existing, ok := c.Users.users[u.JID]; ok && existing != nil {
		if existing.PushName != "" {
			prevPushName = existing.PushName
		}

		u = mergeUser(existing, u)
		c.Users.users[u.JID] = u
	} else {
		cp := *u
		c.Users.users[u.JID] = &cp
		u = &cp
	}

	c.Users.indexAliasesLocked(u)

	return u.PushName != "" && u.PushName != prevPushName
}

func (uc *UsersCache) indexAliasesLocked(u *User) {
	if u.LID != "" {
		uc.lidToJID[u.LID] = u.JID
	}

	if u.PhoneNumber != "" {
		uc.phoneToJID[normalizeDigits(u.PhoneNumber)] = u.JID
	}
}

func mergeUser(existing, incoming *User) *User {
	merged := *existing
	if incoming.JID != "" {
		merged.JID = incoming.JID
	}

	if incoming.LID != "" {
		merged.LID = incoming.LID
	}

	if incoming.PhoneNumber != "" {
		merged.PhoneNumber = incoming.PhoneNumber
	}

	if incoming.ContactName != "" {
		merged.ContactName = incoming.ContactName
	}

	if incoming.PushName != "" {
		merged.PushName = incoming.PushName
	}

	if incoming.BusinessName != "" {
		merged.BusinessName = incoming.BusinessName
	}

	if incoming.About != "" {
		merged.About = incoming.About
	}

	if incoming.Me {
		merged.Me = true
	}

	return &merged
}

func (uc *UsersCache) resolveJIDLocked(id string) string {
	if _, ok := uc.users[id]; ok {
		return id
	}

	if jid, ok := uc.lidToJID[id]; ok {
		if _, found := uc.users[jid]; found {
			return jid
		}
	}

	if strings.Contains(id, "@") {
		return id
	}

	if digits := normalizeDigits(id); digits != "" {
		if jid, ok := uc.phoneToJID[digits]; ok {
			if _, found := uc.users[jid]; found {
				return jid
			}
		}
	}

	return id
}

func cloneUser(u *User) *User {
	if u == nil {
		return nil
	}

	cp := *u

	return &cp
}

// Purge clears all cached contacts, groups, aliases, profile metadata, and presences.
func (uc *UsersCache) Purge() {
	if uc == nil {
		return
	}

	uc.mu.Lock()
	clear(uc.users)
	clear(uc.lidToJID)
	clear(uc.phoneToJID)
	clear(uc.groups)
	clear(uc.avatarURL)
	clear(uc.avatarCacheUntil)
	clear(uc.infoCacheUntil)
	clear(uc.presences)
	clear(uc.presenceSubUntil)
	clear(uc.presenceSubGen)
	uc.mu.Unlock()
}

// Get returns a copy of the cached user matching a canonical JID, LID, or phone number.
func (uc *UsersCache) Get(id string) *User {
	if uc == nil || id == "" {
		return nil
	}

	uc.mu.RLock()
	defer uc.mu.RUnlock()

	return cloneUser(uc.users[uc.resolveJIDLocked(id)])
}

// All returns copies of all cached users.
func (uc *UsersCache) All() []*User {
	uc.mu.RLock()
	defer uc.mu.RUnlock()

	out := make([]*User, 0, len(uc.users))
	for _, u := range uc.users {
		cp := *u
		out = append(out, &cp)
	}

	return out
}

// Count returns the number of cached users without copying.
func (uc *UsersCache) Count() int {
	uc.mu.RLock()
	defer uc.mu.RUnlock()

	return len(uc.users)
}

// GetGroup returns a copy of the cached group for groupID, or nil.
func (uc *UsersCache) GetGroup(groupID string) *Group {
	uc.mu.RLock()
	defer uc.mu.RUnlock()

	g, ok := uc.groups[groupID]
	if !ok {
		return nil
	}

	return cloneGroup(g)
}

// AllGroups returns copies of all cached groups.
func (uc *UsersCache) AllGroups() []*Group {
	uc.mu.RLock()
	defer uc.mu.RUnlock()

	out := make([]*Group, 0, len(uc.groups))
	for _, g := range uc.groups {
		out = append(out, cloneGroup(g))
	}

	return out
}

// SetGroup stores a copy of g in the group cache.
func (uc *UsersCache) SetGroup(g *Group) {
	if g == nil || g.ID == "" {
		return
	}

	uc.mu.Lock()
	defer uc.mu.Unlock()

	uc.groups[g.ID] = cloneGroup(g)
}

// SetGroups replaces the entire cached group snapshot atomically with defensive copies.
func (uc *UsersCache) SetGroups(groups map[string]*Group) {
	copied := make(map[string]*Group, len(groups))
	for id, g := range groups {
		if g != nil && id != "" {
			copied[id] = cloneGroup(g)
		}
	}

	uc.mu.Lock()
	defer uc.mu.Unlock()

	uc.groups = copied
}

// DeleteGroup removes groupID from the group cache.
func (uc *UsersCache) DeleteGroup(groupID string) {
	uc.mu.Lock()
	defer uc.mu.Unlock()

	delete(uc.groups, groupID)
}

// UpdateGroupField mutates a cached group in-place under the cache lock.
func (uc *UsersCache) UpdateGroupField(groupID string, fn func(*Group)) {
	if groupID == "" || fn == nil {
		return
	}

	uc.mu.Lock()
	defer uc.mu.Unlock()

	if g, ok := uc.groups[groupID]; ok && g != nil {
		fn(g)
	}
}

func cloneGroup(g *Group) *Group {
	if g == nil {
		return nil
	}

	cp := *g
	cp.Members = slices.Clone(g.Members)
	cp.Admins = slices.Clone(g.Admins)

	return &cp
}

// GetUser looks up a cached user by canonical JID, LID, or phone number.
func (c *Client) GetUser(id string) *User {
	if c == nil || c.Users == nil {
		return nil
	}

	return c.Users.Get(id)
}

// GetUsers returns all cached contacts.
func (c *Client) GetUsers() []*User {
	if c == nil || c.Users == nil {
		return nil
	}

	return c.Users.All()
}

// GetUserCount returns the number of cached contacts without copying.
func (c *Client) GetUserCount() int {
	if c == nil || c.Users == nil {
		return 0
	}

	return c.Users.Count()
}

// GetGroup returns the cached group for groupID.
func (c *Client) GetGroup(groupID string) *Group {
	if c == nil || c.Users == nil {
		return nil
	}

	return c.Users.GetGroup(groupID)
}

// GetGroups returns all cached groups.
func (c *Client) GetGroups() []*Group {
	if c == nil || c.Users == nil {
		return nil
	}

	return c.Users.AllGroups()
}

// resolveCanonicalJID prefers a phone-number JID (@s.whatsapp.net) over an @lid JID
// when an alternate JID or LIDStore mapping is available.
func (c *Client) resolveCanonicalJID(ctx context.Context, jid, alt types.JID) (types.JID, string) {
	jid = jid.ToNonAD()
	alt = alt.ToNonAD()

	var lidStr string

	if jid.Server == types.HiddenUserServer {
		lidStr = jid.String()
	} else if alt.Server == types.HiddenUserServer {
		lidStr = alt.String()
	}

	if jid.Server == types.DefaultUserServer {
		return jid, lidStr
	}

	if alt.Server == types.DefaultUserServer {
		return alt, lidStr
	}

	if jid.Server == types.HiddenUserServer {
		c.RLock()
		wa := c.wa
		c.RUnlock()

		if wa != nil && wa.Store != nil && wa.Store.LIDs != nil {
			pn, err := wa.Store.LIDs.GetPNForLID(ctx, jid)
			if err == nil && !pn.IsEmpty() {
				return pn.ToNonAD(), lidStr
			}
		}
	}

	return jid, lidStr
}

func isIgnoredJID(jid types.JID) bool {
	if jid.IsEmpty() {
		return true
	}

	switch jid.Server {
	case types.BroadcastServer, types.NewsletterServer:
		return true
	default:
		return false
	}
}

func phoneFromJID(jid types.JID) string {
	if jid.Server == types.DefaultUserServer && jid.User != "" {
		return "+" + jid.User
	}

	return ""
}

// SyncContacts hydrates UsersCache from whatsmeow's local SQLite ContactStore.
func (c *Client) SyncContacts(ctx context.Context) {
	c.RLock()
	wa := c.wa
	c.RUnlock()

	if wa == nil || wa.Store == nil || wa.Store.Contacts == nil {
		return
	}

	contacts, err := wa.Store.Contacts.GetAllContacts(ctx)
	if err != nil {
		c.logger.Warnf("failed to load WhatsApp contacts from store: %v", c.redactErr(err))

		return
	}

	me := c.Me()

	for jid, info := range contacts {
		if isIgnoredJID(jid) || jid.Server == types.GroupServer {
			continue
		}

		canon, lidStr := c.resolveCanonicalJID(ctx, jid, types.EmptyJID)
		if canon.IsEmpty() {
			continue
		}

		contactName := strings.TrimSpace(info.FullName)
		if contactName == "" {
			contactName = strings.TrimSpace(info.FirstName)
		}

		u := &User{
			JID:          canon.String(),
			LID:          lidStr,
			PhoneNumber:  phoneFromJID(canon),
			ContactName:  contactName,
			PushName:     strings.TrimSpace(info.PushName),
			BusinessName: strings.TrimSpace(info.BusinessName),
			Me:           me != nil && canon.String() == me.JID,
		}

		c.CacheUser(u)
	}
}

// SyncGroups fetches all joined WhatsApp groups and populates UsersCache.
func (c *Client) SyncGroups(ctx context.Context) {
	c.groupSyncMu.Lock()
	defer c.groupSyncMu.Unlock()

	c.RLock()
	wa := c.wa
	c.RUnlock()

	if wa == nil {
		return
	}

	var groups []*types.GroupInfo

	err := c.retryAPICall(ctx, "GetJoinedGroups", func() error {
		var callErr error

		groups, callErr = wa.GetJoinedGroups(ctx)

		return callErr
	})
	if err != nil {
		c.logger.Warnf("failed to sync WhatsApp groups: %v", c.redactErr(err))

		return
	}

	next := make(map[string]*Group, len(groups))

	for _, gi := range groups {
		if gi == nil || gi.IsParent {
			// Skip WhatsApp Community parent containers (not regular chat rooms).
			continue
		}

		g := c.groupInfoToModel(ctx, gi)
		if g != nil {
			next[g.ID] = g
		}
	}

	c.Users.SetGroups(next)
}

func (c *Client) groupInfoToModel(ctx context.Context, gi *types.GroupInfo) *Group {
	if gi == nil || gi.JID.IsEmpty() {
		return nil
	}

	members := make([]string, 0, len(gi.Participants))
	admins := make([]string, 0)

	for _, p := range gi.Participants {
		if p.Error != 0 {
			continue
		}

		canon, lidStr := c.resolveCanonicalJID(ctx, p.JID, p.PhoneNumber)
		if canon.IsEmpty() {
			continue
		}

		if lidStr == "" && !p.LID.IsEmpty() {
			lidStr = p.LID.ToNonAD().String()
		}

		jidStr := canon.String()
		members = append(members, jidStr)

		if p.IsAdmin || p.IsSuperAdmin {
			admins = append(admins, jidStr)
		}

		if c.Users.Get(jidStr) == nil {
			c.CacheUser(&User{
				JID:         jidStr,
				LID:         lidStr,
				PhoneNumber: phoneFromJID(canon),
			})
		} else if lidStr != "" {
			c.CacheUser(&User{
				JID: jidStr,
				LID: lidStr,
			})
		}
	}

	var disappearingTimer uint32
	if gi.IsEphemeral {
		disappearingTimer = gi.DisappearingTimer
	}

	return &Group{
		ID:                gi.JID.ToNonAD().String(),
		Title:             gi.Name,
		Description:       gi.Topic,
		Members:           members,
		Admins:            admins,
		IsAnnounce:        gi.IsAnnounce,
		IsLocked:          gi.IsLocked,
		DisappearingTimer: disappearingTimer,
	}
}
