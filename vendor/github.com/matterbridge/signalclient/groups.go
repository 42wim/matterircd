//go:build signal

package signalclient

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.mau.fi/mautrix-signal/pkg/libsignalgo"
	"go.mau.fi/mautrix-signal/pkg/signalmeow"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/types"

	"github.com/google/uuid"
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

// GetUserGroupIDs returns the IDs of cached groups containing userID (ACI,
// PNI, phone number, or username) without cloning Group structs or slices.
func (c *Client) GetUserGroupIDs(userID string) []string {
	if c == nil || c.Users == nil || userID == "" {
		return nil
	}

	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	target := c.resolveACILocked(userID)

	var out []string

	for id, g := range c.Users.groups {
		if g != nil && slices.Contains(g.Members, target) {
			out = append(out, id)
		}
	}

	return out
}

func (c *Client) beginGroupSync(ctx context.Context) (context.Context, func(), bool) {
	if !c.enterWorker() {
		return nil, nil, false
	}

	c.RLock()
	sm := c.sm
	sessionCtx := c.Ctx
	fetchFn := c.fetchGroupFunc
	c.RUnlock()

	if (sm == nil && fetchFn == nil) || ctx.Err() != nil || c.closing.Load() {
		c.wg.Done()

		return nil, nil, false
	}

	syncCtx, cancel := context.WithCancel(ctx)

	var stop func() bool
	if sessionCtx != nil && sessionCtx != ctx {
		stop = context.AfterFunc(sessionCtx, cancel)
	}

	cleanup := func() {
		if stop != nil {
			stop()
		}

		cancel()
		c.wg.Done()
	}

	return syncCtx, cleanup, true
}

// SyncGroups loads known Signal Groups v2 from the local group store and refreshes metadata.
func (c *Client) SyncGroups(ctx context.Context) {
	syncCtx, cleanup, ok := c.beginGroupSync(ctx)
	if !ok {
		return
	}
	defer cleanup()

	for _, gid := range c.storedGroupIDs(syncCtx) {
		if syncCtx.Err() != nil || c.closing.Load() {
			return
		}

		_, fetchErr := c.FetchGroup(syncCtx, gid)
		if fetchErr != nil && c.debugEnabled() {
			c.logger.Debugf("FetchGroup(%s) failed: %v", gid, c.redactErr(fetchErr))
		}
	}
}

// RefreshGroups queries all known groups from both the persistent store and
// local cache, invalidates signalmeow's in-memory group cache, fetches fresh
// state from the Signal server, and emits EventGroupUpdate for each group so
// consumers can reconcile changes serially.
func (c *Client) RefreshGroups(ctx context.Context) {
	syncCtx, cleanup, ok := c.beginGroupSync(ctx)
	if !ok {
		return
	}
	defer cleanup()

	for _, id := range c.knownGroupIDs(syncCtx) {
		if syncCtx.Err() != nil || c.closing.Load() {
			return
		}

		updated, err := c.FetchGroup(syncCtx, id)
		if err != nil {
			if syncCtx.Err() != nil || c.closing.Load() {
				return
			}

			if isGroupForbiddenOrNotFound(err) {
				c.handleGroupRemoved(id, "")
			} else if c.debugEnabled() {
				c.logger.Debugf("RefreshGroups FetchGroup(%s) failed: %v", id, c.redactErr(err))
			}

			continue
		}

		if updated != nil {
			c.emit(&Message{
				Type:    EventGroupUpdate,
				Group:   updated,
				ConvID:  updated.ID,
				IsGroup: true,
			})
		}
	}
}

func (c *Client) knownGroupIDs(ctx context.Context) []string {
	seen := make(map[string]struct{})
	groupIDs := make([]string, 0)

	for _, gid := range c.storedGroupIDs(ctx) {
		if _, ok := seen[gid]; !ok {
			seen[gid] = struct{}{}
			groupIDs = append(groupIDs, gid)
		}
	}

	for _, g := range c.GetGroups() {
		if g == nil || g.ID == "" {
			continue
		}

		if _, ok := seen[g.ID]; !ok {
			seen[g.ID] = struct{}{}
			groupIDs = append(groupIDs, g.ID)
		}
	}

	return groupIDs
}

func (c *Client) storedGroupIDs(ctx context.Context) []string {
	c.RLock()
	rawDB := c.rawDB
	me := c.User
	c.RUnlock()

	if rawDB == nil || me == nil {
		return nil
	}

	rows, err := rawDB.QueryContext(ctx, `SELECT group_identifier FROM signalmeow_groups WHERE account_id=?`, me.ACI)
	if err != nil {
		if c.debugEnabled() {
			c.logger.Debugf("query signalmeow_groups failed: %v", c.redactErr(err))
		}

		return nil
	}
	defer rows.Close()

	var groupIDs []string

	for rows.Next() {
		var gid string

		scanErr := rows.Scan(&gid)
		if scanErr != nil || gid == "" {
			continue
		}

		groupIDs = append(groupIDs, gid)
	}

	rowsErr := rows.Err()
	if rowsErr != nil && c.debugEnabled() {
		c.logger.Debugf("iterate signalmeow_groups failed: %v", c.redactErr(rowsErr))
	}

	return groupIDs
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
		ID:                           string(grp.GroupIdentifier),
		Title:                        grp.Title,
		Description:                  grp.Description,
		Revision:                     grp.Revision,
		DisappearingMessagesDuration: grp.DisappearingMessagesDuration,
		Members:                      members,
		Admins:                       admins,
	}
}

const defaultGroupFetchTimeout = 30 * time.Second

func (c *Client) beginFetchGroupCall(ctx context.Context) (
	context.Context,
	*signalmeow.Client,
	func(context.Context, string) (*Group, error),
	func(),
	error,
) {
	if !c.enterWorker() {
		return nil, nil, nil, nil, ErrNotLinked
	}

	c.RLock()
	sm := c.sm
	sessionCtx := c.Ctx
	fetchFn := c.fetchGroupFunc
	c.RUnlock()

	if sm == nil && fetchFn == nil {
		c.wg.Done()

		return nil, nil, nil, nil, ErrNotLinked
	}

	callCtx, stopSession := bindSessionContext(ctx, sessionCtx)

	return callCtx, sm, fetchFn, func() {
		stopSession()
		c.wg.Done()
	}, nil
}

func (c *Client) beginGroupUpdateCall(ctx context.Context) (
	context.Context,
	*signalmeow.Client,
	*User,
	func(context.Context, string, *signalmeow.GroupChange) error,
	func(),
	error,
) {
	if !c.enterWorker() {
		return nil, nil, nil, nil, nil, ErrNotLinked
	}

	c.RLock()
	sm := c.sm
	me := c.User
	sessionCtx := c.Ctx
	updateFn := c.updateGroupFunc
	c.RUnlock()

	if sm == nil && updateFn == nil {
		c.wg.Done()

		return nil, nil, nil, nil, nil, ErrNotLinked
	}

	callCtx, stopSession := bindSessionContext(ctx, sessionCtx)

	return callCtx, sm, me, updateFn, func() {
		stopSession()
		c.wg.Done()
	}, nil
}

// FetchGroup fetches and caches a Signal group by ID, bypassing signalmeow's
// in-memory group cache so remote Groups v2 revisions are always retrieved.
func (c *Client) FetchGroup(ctx context.Context, groupID string) (*Group, error) {
	ctx, sm, fetchFn, done, err := c.beginFetchGroupCall(ctx)
	if err != nil {
		return nil, err
	}
	defer done()

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, defaultGroupFetchTimeout)
		defer cancel()
	}

	var g *Group

	if fetchFn != nil {
		g, err = fetchFn(ctx, groupID)
		if err != nil {
			return nil, err
		}
	} else {
		gid := types.GroupIdentifier(groupID)
		sm.GroupCache.Delete(gid)

		var grp *signalmeow.Group

		logCtx := c.withLogCtx(ctx)

		err = c.retryAPICall(ctx, "RetrieveGroupByID", func() error {
			var fetchErr error

			grp, _, fetchErr = sm.RetrieveGroupByID(logCtx, gid, 0)

			return fetchErr
		})
		if err != nil {
			return nil, err
		}

		g = signalGroupToModel(grp)
	}

	if g != nil {
		me := c.Me()
		if me != nil && me.ACI != "" && !slices.Contains(g.Members, me.ACI) {
			c.RemoveGroup(g.ID)
		} else {
			c.CacheGroup(g)
		}
	}

	return g, nil
}

func isGroupForbiddenOrNotFound(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, signalmeow.AuthorizationFailedError) ||
		errors.Is(err, signalmeow.NotFoundError) ||
		errors.Is(err, signalmeow.ErrGroupMasterKeyNotFound) {
		return true
	}

	msg := err.Error()

	return strings.Contains(msg, "unexpected response status: 403") ||
		strings.Contains(msg, "unexpected response status: 404")
}

func (c *Client) handleGroupRemoved(groupID, actorACI string) {
	prev := c.GetGroup(groupID)
	if prev == nil {
		return
	}

	c.RemoveGroup(groupID)

	me := c.Me()
	if me != nil && me.ACI != "" {
		prev.Members = slices.DeleteFunc(prev.Members, func(aci string) bool {
			return aci == me.ACI
		})
		prev.Admins = slices.DeleteFunc(prev.Admins, func(aci string) bool {
			return aci == me.ACI
		})
	}

	c.emit(&Message{
		Type:    EventGroupUpdate,
		Group:   prev,
		ConvID:  groupID,
		IsGroup: true,
		UserID:  actorACI,
	})
}

// RemoveGroup deletes a group from the local cache.
func (c *Client) RemoveGroup(groupID string) {
	if groupID == "" {
		return
	}

	c.Users.mu.Lock()
	defer c.Users.mu.Unlock()

	delete(c.Users.groups, groupID)
}

// CreateGroup creates a new Signal Groups v2 group with the authenticated account as administrator.
//
//nolint:funlen
func (c *Client) CreateGroup(ctx context.Context, title, description string, memberACIs []string) (*Group, error) {
	callCtx, sm, done, err := c.enterSessionSMCall(ctx)
	if err != nil {
		return nil, err
	}
	defer done()

	me := c.Me()
	if me == nil {
		return nil, ErrNotLinked
	}

	ownUUID, err := uuid.Parse(me.ACI)
	if err != nil {
		return nil, fmt.Errorf("signalclient: invalid own ACI %q: %w", me.ACI, err)
	}

	members := []*signalmeow.GroupMember{
		{
			ACI:  ownUUID,
			Role: signalmeow.GroupMember_ADMINISTRATOR,
		},
	}

	logCtx := c.withLogCtx(callCtx)

	ownContact, contactErr := sm.ContactByACI(logCtx, ownUUID)
	if contactErr == nil && ownContact != nil {
		members[0].ProfileKey = ownContact.Profile.Key
	}

	for _, aci := range memberACIs {
		if aci == "" || aci == me.ACI {
			continue
		}

		parsed, parseErr := uuid.Parse(aci)
		if parseErr != nil {
			continue
		}

		gm := &signalmeow.GroupMember{
			ACI:  parsed,
			Role: signalmeow.GroupMember_DEFAULT,
		}

		contact, mErr := sm.ContactByACI(logCtx, parsed)
		if mErr == nil && contact != nil {
			gm.ProfileKey = contact.Profile.Key
		}

		members = append(members, gm)
	}

	start := time.Now()

	created, err := sm.CreateGroup(logCtx, &signalmeow.Group{
		Title:       title,
		Description: description,
		Members:     members,
		AccessControl: &signalmeow.GroupAccessControl{
			Members:           signalmeow.AccessControl_MEMBER,
			Attributes:        signalmeow.AccessControl_MEMBER,
			AddFromInviteLink: signalmeow.AccessControl_UNSATISFIABLE,
		},
	})
	c.logAPICall("CreateGroup", start, err)

	if err != nil {
		return nil, err
	}

	g := signalGroupToModel(created)
	if g != nil {
		c.CacheGroup(g)
	}

	return g, nil
}

// UpdateGroupTitle updates a Signal group's title.
func (c *Client) UpdateGroupTitle(ctx context.Context, groupID, title string) error {
	return c.applyGroupChange(ctx, groupID, &signalmeow.GroupChange{
		ModifyTitle: new(title),
	}, true)
}

// UpdateGroupDescription updates a Signal group's description.
func (c *Client) UpdateGroupDescription(ctx context.Context, groupID, description string) error {
	return c.applyGroupChange(ctx, groupID, &signalmeow.GroupChange{
		ModifyDescription: new(description),
	}, true)
}

// InviteToGroup adds a member (or pending invite if no profile key is known) to a Signal group.
func (c *Client) InviteToGroup(ctx context.Context, groupID, memberACI string) error {
	ctx, sm, me, _, done, err := c.beginGroupUpdateCall(ctx)
	if err != nil {
		return err
	}
	defer done()

	if me == nil {
		return ErrNotLinked
	}

	parsed, err := uuid.Parse(memberACI)
	if err != nil {
		return fmt.Errorf("signalclient: invalid member ACI %q: %w", memberACI, err)
	}

	var (
		change  signalmeow.GroupChange
		contact *types.Recipient
	)

	if sm != nil {
		var contactErr error

		contact, contactErr = sm.ContactByACI(c.withLogCtx(ctx), parsed)
		if contactErr != nil {
			contact = nil
		}
	}

	if contact != nil && len(contact.Profile.Key) > 0 {
		change.AddMembers = []*signalmeow.AddMember{
			{
				GroupMember: signalmeow.GroupMember{
					ACI:        parsed,
					Role:       signalmeow.GroupMember_DEFAULT,
					ProfileKey: contact.Profile.Key,
				},
			},
		}
	} else {
		ownUUID, _ := uuid.Parse(me.ACI)
		change.AddPendingMembers = []*signalmeow.PendingMember{
			{
				ServiceID:     libsignalgo.NewACIServiceID(parsed),
				Role:          signalmeow.GroupMember_DEFAULT,
				AddedByUserID: ownUUID,
				Timestamp:     uint64(time.Now().UnixMilli()),
			},
		}
	}

	return c.applyGroupChange(ctx, groupID, &change, true)
}

// RemoveFromGroup removes a member from a Signal group.
func (c *Client) RemoveFromGroup(ctx context.Context, groupID, memberACI string) error {
	parsed, err := uuid.Parse(memberACI)
	if err != nil {
		return fmt.Errorf("signalclient: invalid member ACI %q: %w", memberACI, err)
	}

	return c.applyGroupChange(ctx, groupID, &signalmeow.GroupChange{
		DeleteMembers: []*uuid.UUID{&parsed},
	}, true)
}

// LeaveGroup removes the authenticated account from a Signal group and clears it from the local cache.
func (c *Client) LeaveGroup(ctx context.Context, groupID string) error {
	me := c.Me()
	if me == nil || me.ACI == "" {
		return ErrNotLinked
	}

	parsed, err := uuid.Parse(me.ACI)
	if err != nil {
		return fmt.Errorf("signalclient: invalid own ACI %q: %w", me.ACI, err)
	}

	err = c.applyGroupChange(ctx, groupID, &signalmeow.GroupChange{
		DeleteMembers: []*uuid.UUID{&parsed},
	}, false)
	if err != nil {
		return err
	}

	c.RemoveGroup(groupID)

	return nil
}

func (c *Client) applyGroupChange(ctx context.Context, groupID string, change *signalmeow.GroupChange, emitUpdate bool) error {
	if groupID == "" {
		return errors.New("signalclient: empty group ID")
	}

	ctx, sm, _, updateFn, done, err := c.beginGroupUpdateCall(ctx)
	if err != nil {
		return err
	}
	defer done()

	if updateFn != nil {
		err = updateFn(ctx, groupID, change)
	} else {
		logCtx := c.withLogCtx(ctx)
		err = c.retryAPICall(ctx, "UpdateGroup", func() error {
			_, updateErr := sm.UpdateGroup(logCtx, change, types.GroupIdentifier(groupID))

			return updateErr
		})
	}

	if err != nil {
		return err
	}

	if !emitUpdate {
		return nil
	}

	c.refreshGroupAfterLocalChange(ctx, groupID)

	return nil
}

func (c *Client) refreshGroupAfterLocalChange(ctx context.Context, groupID string) {
	actorACI := ""
	if me := c.Me(); me != nil {
		actorACI = me.ACI
	}

	updated, fetchErr := c.FetchGroup(ctx, groupID)
	if fetchErr != nil {
		if isGroupForbiddenOrNotFound(fetchErr) {
			c.handleGroupRemoved(groupID, actorACI)
		} else if c.debugEnabled() {
			c.logger.Debugf("FetchGroup(%s) after update failed: %v", groupID, c.redactErr(fetchErr))
		}

		return
	}

	if updated != nil {
		c.emit(&Message{
			Type:    EventGroupUpdate,
			Group:   updated,
			ConvID:  groupID,
			IsGroup: true,
			UserID:  actorACI,
		})
	}
}
