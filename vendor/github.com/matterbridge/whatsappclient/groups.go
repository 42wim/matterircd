package whatsappclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// CreateGroup creates a new WhatsApp group with the given title and optional member JIDs.
func (c *Client) CreateGroup(ctx context.Context, title string, members []string) (*Group, error) {
	c.RLock()
	wa := c.wa
	c.RUnlock()

	if wa == nil {
		return nil, errors.New("whatsappclient: not logged in")
	}

	title = strings.TrimSpace(title)
	if title == "" {
		return nil, errors.New("whatsappclient: group title is required")
	}

	participants := make([]types.JID, 0, len(members))
	for _, m := range members {
		jid, err := c.resolveSendTarget(ctx, m, false)
		if err != nil {
			return nil, err
		}

		participants = append(participants, jid)
	}

	// Single attempt: whatsmeow CreateGroup has no idempotency key, so retrying
	// an IQ timeout could create duplicate groups.
	start := time.Now()
	gi, err := wa.CreateGroup(ctx, whatsmeow.ReqCreateGroup{
		Name:         title,
		Participants: participants,
	})
	c.logAPICall("CreateGroup", start, err)

	if err != nil {
		return nil, fmt.Errorf("whatsappclient: CreateGroup: %w", err)
	}

	g := c.groupInfoToModel(ctx, gi)
	if g != nil {
		c.Users.SetGroup(g)
	}

	return g, nil
}

// UpdateGroupDescription updates the topic/description of groupID.
func (c *Client) UpdateGroupDescription(ctx context.Context, groupID, description string) error {
	c.RLock()
	wa := c.wa
	c.RUnlock()

	if wa == nil {
		return errors.New("whatsappclient: not logged in")
	}

	groupJID, err := parseTargetJID(groupID, true)
	if err != nil {
		return err
	}

	err = c.retryAPICall(ctx, "SetGroupTopic", func() error {
		return wa.SetGroupTopic(ctx, groupJID, "", "", description)
	})
	if err != nil {
		return fmt.Errorf("whatsappclient: SetGroupTopic: %w", err)
	}

	c.Users.UpdateGroupField(groupJID.String(), func(g *Group) {
		g.Description = description
	})

	return nil
}

// UpdateGroupTitle updates the display name of groupID.
func (c *Client) UpdateGroupTitle(ctx context.Context, groupID, title string) error {
	c.RLock()
	wa := c.wa
	c.RUnlock()

	if wa == nil {
		return errors.New("whatsappclient: not logged in")
	}

	groupJID, err := parseTargetJID(groupID, true)
	if err != nil {
		return err
	}

	err = c.retryAPICall(ctx, "SetGroupName", func() error {
		return wa.SetGroupName(ctx, groupJID, title)
	})
	if err != nil {
		return fmt.Errorf("whatsappclient: SetGroupName: %w", err)
	}

	c.Users.UpdateGroupField(groupJID.String(), func(g *Group) {
		g.Title = title
	})

	return nil
}

// InviteToGroup adds userJID to groupID.
func (c *Client) InviteToGroup(ctx context.Context, groupID, userJID string) error {
	return c.updateGroupMember(ctx, groupID, userJID, whatsmeow.ParticipantChangeAdd, "InviteToGroup")
}

// RemoveFromGroup removes userJID from groupID.
func (c *Client) RemoveFromGroup(ctx context.Context, groupID, userJID string) error {
	return c.updateGroupMember(ctx, groupID, userJID, whatsmeow.ParticipantChangeRemove, "RemoveFromGroup")
}

func (c *Client) updateGroupMember(ctx context.Context, groupID, userJID string, action whatsmeow.ParticipantChange, op string) error {
	c.RLock()
	wa := c.wa
	c.RUnlock()

	if wa == nil {
		return errors.New("whatsappclient: not logged in")
	}

	groupJID, err := parseTargetJID(groupID, true)
	if err != nil {
		return err
	}

	memberJID, err := c.resolveSendTarget(ctx, userJID, false)
	if err != nil {
		return err
	}

	var results []types.GroupParticipant

	err = c.retryAPICall(ctx, op, func() error {
		var callErr error

		results, callErr = wa.UpdateGroupParticipants(ctx, groupJID, []types.JID{memberJID}, action)

		return callErr
	})
	if err != nil {
		return fmt.Errorf("whatsappclient: %s: %w", op, err)
	}

	for _, p := range results {
		if p.Error != 0 {
			return fmt.Errorf("whatsappclient: %s rejected for %s (code %d)", op, p.JID.String(), p.Error)
		}
	}

	_ = c.refreshGroupInfo(ctx, groupJID)

	return nil
}

// LeaveGroup leaves groupID and removes it from the local group cache.
func (c *Client) LeaveGroup(ctx context.Context, groupID string) error {
	c.RLock()
	wa := c.wa
	c.RUnlock()

	if wa == nil {
		return errors.New("whatsappclient: not logged in")
	}

	groupJID, err := parseTargetJID(groupID, true)
	if err != nil {
		return err
	}

	err = c.retryAPICall(ctx, "LeaveGroup", func() error {
		return wa.LeaveGroup(ctx, groupJID)
	})
	if err != nil {
		return fmt.Errorf("whatsappclient: LeaveGroup: %w", err)
	}

	c.Users.DeleteGroup(groupJID.String())

	return nil
}

// RemoveGroup deletes groupID from the local UsersCache.
func (c *Client) RemoveGroup(groupID string) {
	c.Users.DeleteGroup(groupID)
}

// RefreshGroups re-fetches all joined groups and emits EventGroupUpdate for
// each group (including previously cached groups that are no longer joined).
func (c *Client) RefreshGroups(ctx context.Context) {
	c.groupSyncMu.Lock()
	defer c.groupSyncMu.Unlock()

	c.RLock()
	wa := c.wa
	c.RUnlock()

	if wa == nil {
		return
	}

	prevGroups := c.Users.AllGroups()

	var groups []*types.GroupInfo

	err := c.retryAPICall(ctx, "GetJoinedGroups", func() error {
		var callErr error

		groups, callErr = wa.GetJoinedGroups(ctx)

		return callErr
	})
	if err != nil {
		c.logger.Warnf("failed to refresh WhatsApp groups: %v", c.redactErr(err))

		return
	}

	next := make(map[string]*Group, len(groups))

	for _, gi := range groups {
		if gi == nil || gi.IsParent {
			continue
		}

		g := c.groupInfoToModel(ctx, gi)
		if g != nil {
			next[g.ID] = g
		}
	}

	c.Users.SetGroups(next)
	c.emitRefreshedGroups(prevGroups, next)
}

func (c *Client) emitRefreshedGroups(prevGroups []*Group, next map[string]*Group) {
	for _, g := range next {
		c.emit(&Message{
			Type:    EventGroupUpdate,
			Group:   cloneGroup(g),
			ConvID:  g.ID,
			IsGroup: true,
		})
	}

	for _, prev := range prevGroups {
		if _, stillJoined := next[prev.ID]; !stillJoined {
			c.emit(&Message{
				Type: EventGroupUpdate,
				Group: &Group{
					ID:          prev.ID,
					Title:       prev.Title,
					Description: prev.Description,
				},
				ConvID:  prev.ID,
				IsGroup: true,
			})
		}
	}
}
