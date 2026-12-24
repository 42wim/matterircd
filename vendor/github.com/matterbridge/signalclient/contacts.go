//go:build signal

package signalclient

import (
	"context"
	"strings"

	"go.mau.fi/mautrix-signal/pkg/signalmeow/types"

	"github.com/google/uuid"
)

// CacheUser inserts or merges a User into UsersCache and updates alias indexes.
func (c *Client) CacheUser(u *User) {
	if u == nil || u.ACI == "" {
		return
	}

	c.Users.mu.Lock()
	defer c.Users.mu.Unlock()

	existing, ok := c.Users.users[u.ACI]
	if ok && existing != nil {
		merged := mergeUser(existing, u)
		c.Users.users[u.ACI] = &merged
		c.indexUserAliasesLocked(&merged)

		return
	}

	cp := *u
	c.Users.users[u.ACI] = &cp
	c.indexUserAliasesLocked(&cp)
}

func mergeUser(existing, incoming *User) User {
	merged := *existing
	if incoming.PNI != "" {
		merged.PNI = incoming.PNI
	}

	if incoming.PhoneNumber != "" {
		merged.PhoneNumber = incoming.PhoneNumber
	}

	if incoming.Username != "" {
		merged.Username = incoming.Username
	}

	if incoming.ContactName != "" {
		merged.ContactName = incoming.ContactName
	}

	if incoming.ProfileName != "" {
		merged.ProfileName = incoming.ProfileName
	}

	if incoming.Me {
		merged.Me = true
	}

	return merged
}

func (c *Client) indexUserAliasesLocked(u *User) {
	if u.PNI != "" {
		c.Users.pniToACI[u.PNI] = u.ACI
	}

	if u.PhoneNumber != "" {
		c.Users.phoneToACI[u.PhoneNumber] = u.ACI
	}

	if u.Username != "" {
		c.Users.usernameToID[strings.ToLower(u.Username)] = u.ACI
	}
}

// GetUsers returns a snapshot of all cached Signal users.
func (c *Client) GetUsers() []*User {
	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	out := make([]*User, 0, len(c.Users.users))
	for _, u := range c.Users.users {
		cp := *u
		out = append(out, &cp)
	}

	return out
}

// GetUser looks up a cached user by ACI, PNI, phone number, or username.
func (c *Client) GetUser(id string) *User {
	if id == "" {
		return nil
	}

	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	if u, ok := c.Users.users[id]; ok {
		cp := *u

		return &cp
	}

	if aci, ok := c.Users.pniToACI[id]; ok {
		if u, found := c.Users.users[aci]; found {
			cp := *u

			return &cp
		}
	}

	if aci, ok := c.Users.phoneToACI[id]; ok {
		if u, found := c.Users.users[aci]; found {
			cp := *u

			return &cp
		}
	}

	if aci, ok := c.Users.usernameToID[strings.ToLower(id)]; ok {
		if u, found := c.Users.users[aci]; found {
			cp := *u

			return &cp
		}
	}

	return nil
}

// SyncContacts triggers a storage/contact sync against Signal and loads cached recipients.
func (c *Client) SyncContacts(ctx context.Context) {
	c.RLock()
	sm := c.sm
	c.RUnlock()

	if sm == nil {
		return
	}

	logCtx := c.withLogCtx(ctx)

	sm.QueueStorageSync(logCtx)

	if sm.Store != nil && sm.Store.RecipientStore != nil {
		recipients, err := sm.Store.RecipientStore.LoadAllContacts(ctx)
		if err != nil {
			c.logger.Debugf("LoadAllContacts failed: %v", err)

			return
		}

		for _, r := range recipients {
			if u := recipientToUser(r, c.Me()); u != nil {
				c.CacheUser(u)
			}
		}
	}
}

func recipientToUser(r *types.Recipient, me *User) *User {
	if r == nil || r.ACI == uuid.Nil {
		return nil
	}

	aci := r.ACI.String()
	u := &User{
		ACI:         aci,
		PhoneNumber: r.E164,
		Username:    r.Nickname,
		ContactName: r.ContactName,
		ProfileName: strings.TrimSpace(r.Profile.Name),
	}

	if r.PNI != uuid.Nil {
		u.PNI = r.PNI.String()
	}

	if me != nil && me.ACI == aci {
		u.Me = true
	}

	return u
}

// UserVerified reports whether the Signal identity key for aci is marked
// TRUSTED_VERIFIED in the local signalmeow identity store (or is our own ACI).
func (c *Client) UserVerified(ctx context.Context, aci string) bool {
	if aci == "" {
		return false
	}

	c.RLock()
	rawDB := c.rawDB
	me := c.User
	c.RUnlock()

	if me == nil || me.ACI == "" {
		return false
	}

	if aci == me.ACI {
		return true
	}

	if rawDB == nil {
		return false
	}

	var trustLevel string

	err := rawDB.QueryRowContext(
		ctx,
		`SELECT trust_level FROM signalmeow_identity_keys WHERE account_id=? AND their_service_id=?`,
		me.ACI,
		aci,
	).Scan(&trustLevel)
	if err != nil {
		return false
	}

	return trustLevel == "TRUSTED_VERIFIED"
}
