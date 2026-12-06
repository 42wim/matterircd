//go:build signal

package signalclient

import (
	"context"

	"go.mau.fi/mautrix-signal/pkg/signalmeow"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/types"
)

// CacheGroup inserts or updates a Group in UsersCache.
func (c *Client) CacheGroup(g *Group) {
	if g == nil || g.ID == "" {
		return
	}

	c.Users.mu.Lock()
	defer c.Users.mu.Unlock()

	cp := *g
	cp.Members = append([]string(nil), g.Members...)
	cp.Admins = append([]string(nil), g.Admins...)
	c.Users.groups[g.ID] = &cp
}

// GetGroups returns a snapshot of all cached Signal groups.
func (c *Client) GetGroups() []*Group {
	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	out := make([]*Group, 0, len(c.Users.groups))
	for _, g := range c.Users.groups {
		cp := *g
		cp.Members = append([]string(nil), g.Members...)
		cp.Admins = append([]string(nil), g.Admins...)
		out = append(out, &cp)
	}

	return out
}

// GetGroup returns a copy of a cached Signal group by ID.
func (c *Client) GetGroup(groupID string) *Group {
	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	g, ok := c.Users.groups[groupID]
	if !ok || g == nil {
		return nil
	}

	cp := *g
	cp.Members = append([]string(nil), g.Members...)
	cp.Admins = append([]string(nil), g.Admins...)

	return &cp
}

// SyncGroups loads known Signal Groups v2 from the local group store and refreshes metadata.
func (c *Client) SyncGroups(ctx context.Context) {
	c.RLock()
	sm := c.sm
	rawDB := c.rawDB
	me := c.User
	c.RUnlock()

	if sm == nil || rawDB == nil || me == nil {
		return
	}

	rows, err := rawDB.QueryContext(ctx, `SELECT group_identifier FROM signalmeow_groups WHERE account_id=?`, me.ACI)
	if err != nil {
		c.logger.Debugf("query signalmeow_groups failed: %v", err)

		return
	}
	defer rows.Close()

	var groupIDs []types.GroupIdentifier

	for rows.Next() {
		var gid string

		scanErr := rows.Scan(&gid)
		if scanErr != nil {
			continue
		}

		if gid != "" {
			groupIDs = append(groupIDs, types.GroupIdentifier(gid))
		}
	}

	rowsErr := rows.Err()
	if rowsErr != nil {
		c.logger.Debugf("iterate signalmeow_groups failed: %v", rowsErr)
	}

	for _, gid := range groupIDs {
		grp, _, fetchErr := sm.RetrieveGroupByID(ctx, gid, 0)
		if fetchErr != nil {
			c.logger.Debugf("RetrieveGroupByID(%s) failed: %v", gid, fetchErr)

			continue
		}

		if g := signalGroupToModel(grp); g != nil {
			c.CacheGroup(g)
		}
	}
}

func signalGroupToModel(grp *signalmeow.Group) *Group {
	if grp == nil || grp.GroupIdentifier == "" {
		return nil
	}

	members := make([]string, 0, len(grp.Members))
	admins := make([]string, 0)

	for _, m := range grp.Members {
		if m == nil {
			continue
		}

		aci := m.ACI.String()
		members = append(members, aci)

		if m.Role == signalmeow.GroupMember_ADMINISTRATOR {
			admins = append(admins, aci)
		}
	}

	return &Group{
		ID:          string(grp.GroupIdentifier),
		Title:       grp.Title,
		Description: grp.Description,
		Revision:    grp.Revision,
		Members:     members,
		Admins:      admins,
	}
}

// FetchGroup fetches and caches a Signal group by ID.
func (c *Client) FetchGroup(ctx context.Context, groupID string) (*Group, error) {
	c.RLock()
	sm := c.sm
	c.RUnlock()

	if sm == nil {
		return nil, ErrNotLinked
	}

	grp, _, err := sm.RetrieveGroupByID(ctx, types.GroupIdentifier(groupID), 0)
	if err != nil {
		return nil, err
	}

	g := signalGroupToModel(grp)
	if g != nil {
		c.CacheGroup(g)
	}

	return g, nil
}
