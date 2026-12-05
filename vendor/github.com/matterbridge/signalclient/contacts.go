//go:build signal

package signalclient

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/types"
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
		merged := *existing
		if u.PNI != "" {
			merged.PNI = u.PNI
		}

		if u.PhoneNumber != "" {
			merged.PhoneNumber = u.PhoneNumber
		}

		if u.Username != "" {
			merged.Username = u.Username
		}

		if u.ContactName != "" {
			merged.ContactName = u.ContactName
		}

		if u.ProfileName != "" {
			merged.ProfileName = u.ProfileName
		}

		if u.Me {
			merged.Me = true
		}

		c.Users.users[u.ACI] = &merged
		c.indexUserAliasesLocked(&merged)

		return
	}

	cp := *u
	c.Users.users[u.ACI] = &cp
	c.indexUserAliasesLocked(&cp)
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

	sm.QueueStorageSync(ctx)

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
		Username:    r.Username,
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
