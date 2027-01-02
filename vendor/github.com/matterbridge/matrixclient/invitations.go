package matrixclient

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// directWriteTimeout bounds a background m.direct write, which is detached from the caller.
const directWriteTimeout = 30 * time.Second

// Invitations returns a snapshot of pending invitations, including direct rooms.
// Read it once the consumer is running to display invitations received offline.
// Joining accepts an invitation; Leave rejects it. A failed request preserves it,
// and a successful request is reflected when the membership is synced.
func (c *Client) Invitations() []Invitation {
	c.RLock()
	defer c.RUnlock()

	invites := make([]Invitation, 0, len(c.invitations))
	for _, invite := range c.invitations {
		invites = append(invites, invite)
	}

	return invites
}

// syncInvitations updates membership before dispatch, so callbacks and room
// listings never treat a pending invitation as a joined room through m.direct.
func (c *Client) syncInvitations(_ context.Context, res *mautrix.RespSync, _ string) bool {
	c.Lock()

	for roomID := range res.Rooms.Join {
		delete(c.leftRooms, roomID)
		c.joinedRooms[roomID] = struct{}{}

		if invite, ok := c.invitations[roomID]; ok && invite.Direct {
			c.acceptedDirect[roomID] = invite.Sender
			c.addDirectLocked(roomID, invite.Sender)
		}

		for _, userID := range c.dmChannels[roomID] {
			c.addDirectLocked(roomID, userID)
		}

		delete(c.invitations, roomID)
	}

	for roomID := range res.Rooms.Leave {
		c.leftRooms[roomID] = struct{}{}
		delete(c.joinedRooms, roomID)
	}

	c.Unlock()

	var notify []Invitation

	for roomID, room := range res.Rooms.Invite {
		invite := c.parseInvitation(roomID, room.State.Events)
		if invite.Sender == "" {
			c.logger.Warnf("invitation for %s has no valid self membership event", roomID)

			continue
		}

		c.Lock()
		previous, exists := c.invitations[roomID]
		c.invitations[roomID] = invite
		c.Unlock()

		if !exists || previous != invite {
			notify = append(notify, invite)
		}
	}

	// Callbacks run after every invitation is cached, so none can see another pending one as joined.
	if h, ok := c.handler.(InviteHandler); ok && c.synced.Load() {
		for i := range notify {
			h.OnInvite(&notify[i])
		}
	}

	return true
}

// persistAcceptedDirect records a joined direct invitation in m.direct, which
// the homeserver does not do, so the DM association survives a restart.
func (c *Client) persistAcceptedDirect(ctx context.Context, roomID id.RoomID) {
	c.Lock()

	var userID id.UserID

	// A current invitation is newer than a historical acceptance of the same room.
	if invite, invited := c.invitations[roomID]; invited && invite.Direct {
		userID = invite.Sender
		c.acceptedDirect[roomID] = userID
	} else if accepted, ok := c.acceptedDirect[roomID]; ok {
		userID = accepted
	} else {
		c.Unlock()

		return
	}

	if p, ok := c.pendingDirect[roomID]; !ok || p.user != userID {
		c.pendingDirect[roomID] = pendingAssoc{user: userID}
	}

	c.queueDirectLocked(ctx, roomID)
	c.Unlock()
}

// queueDirectLocked persists roomID's pending association in the background, if it is
// neither written nor already queued, so concurrent callers do not pile up on
// directWriteMu. The write outlives the calling request, but not the client, and is
// bounded by a timeout. The client lock must be held.
func (c *Client) queueDirectLocked(ctx context.Context, roomID id.RoomID) {
	p, ok := c.pendingDirect[roomID]
	if !ok || p.written || p.writing {
		return
	}

	p.writing = true
	c.pendingDirect[roomID] = p

	// Detached from the caller's cancellation, but still canceled with the client.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), directWriteTimeout)
	stop := context.AfterFunc(c.ctx, cancel) //nolint:contextcheck // the client lifecycle context is deliberate

	started := c.spawnBackground(func() {
		defer cancel()
		defer stop()

		c.recordDirect(wctx, p.user, roomID)
	})
	if !started {
		p.writing = false
		c.pendingDirect[roomID] = p

		stop()
		cancel()
	}
}

// recordDirect persists roomID as a direct room of userID. The homeserver does not set
// m.direct, so it is written here to survive a restart. As each write replaces the whole
// value, every pending association is merged into it. An association stays pending until
// handleDM observes it in a synced snapshot, so a delayed older snapshot cannot make a
// later write erase it, and a failed write is retried by later calls.
//
// The room must already be in pendingDirect, see queueDirectLocked. If the association
// is replaced meanwhile (another inviter), userID no longer matches and this write
// neither marks it written nor clears its queued flag.
func (c *Client) recordDirect(ctx context.Context, userID id.UserID, roomID id.RoomID) {
	c.directWriteMu.Lock()
	defer c.directWriteMu.Unlock()

	defer c.clearDirectWriting(userID, roomID)

	c.Lock()
	// Already written or confirmed by a sync while queued, nothing to do.
	if p, ok := c.pendingDirect[roomID]; !ok || p.user != userID || p.written {
		c.Unlock()

		return
	}
	c.Unlock()

	// Fetch fresh server m.direct so a DM created before initial sync completes
	// (or concurrently with another Matrix client) never wipes existing rooms.
	var direct map[id.UserID][]id.RoomID

	err := c.mc.GetAccountData(ctx, event.AccountDataDirectChats.Type, &direct)
	if err != nil {
		if !errors.Is(err, mautrix.MNotFound) {
			c.logger.Errorf("failed to fetch m.direct before persisting %s, it is retried later: %s", roomID, c.redactErr(err))

			return
		}

		direct = nil
	}

	if direct == nil {
		direct = make(map[id.UserID][]id.RoomID)
	}

	unwritten := c.mergePendingDirect(direct)
	if len(unwritten) == 0 {
		return
	}

	err = c.mc.SetAccountData(ctx, event.AccountDataDirectChats.Type, direct)
	if err != nil {
		c.logger.Errorf("failed to persist m.direct for %s, it is retried later: %s", roomID, c.redactErr(err))

		return
	}

	c.Lock()
	c.directData = maps.Clone(direct)

	for pendingRoom, user := range unwritten {
		if p, ok := c.pendingDirect[pendingRoom]; ok && p.user == user {
			p.written = true
			c.pendingDirect[pendingRoom] = p
		}
	}
	c.Unlock()
}

func (c *Client) mergePendingDirect(direct map[id.UserID][]id.RoomID) map[id.RoomID]id.UserID {
	c.Lock()
	defer c.Unlock()

	unwritten := make(map[id.RoomID]id.UserID, len(c.pendingDirect))

	for pendingRoom, p := range c.pendingDirect {
		if slices.Contains(direct[p.user], pendingRoom) {
			delete(c.pendingDirect, pendingRoom)

			continue
		}

		direct[p.user] = append(slices.Clone(direct[p.user]), pendingRoom)

		if !p.written {
			unwritten[pendingRoom] = p.user
		}
	}

	return unwritten
}

// clearDirectWriting marks roomID's queued write as finished, so a failed one can be queued again.
func (c *Client) clearDirectWriting(userID id.UserID, roomID id.RoomID) {
	c.Lock()
	defer c.Unlock()

	if p, ok := c.pendingDirect[roomID]; ok && p.user == userID {
		p.writing = false
		c.pendingDirect[roomID] = p
	}
}

// Leave state can create cache entries while it is dispatched. Remove them
// afterwards so a rejected or revoked invitation never becomes a listed room.
func (c *Client) removeLeftInvitations(res *mautrix.RespSync) {
	c.Lock()
	defer c.Unlock()

	for roomID := range res.Rooms.Leave {
		if _, invited := c.invitations[roomID]; invited {
			delete(c.invitations, roomID)
			delete(c.channels, roomID)
		}
	}
}

func (c *Client) parseInvitation(roomID id.RoomID, events []*event.Event) Invitation {
	invite := Invitation{RoomID: roomID}

	for _, ev := range events {
		ev.Type.Class = event.StateEventType

		if ev.Type != event.StateMember && ev.Type != event.StateRoomName && ev.Type != event.StateCanonicalAlias {
			continue
		}

		err := ev.Content.ParseRaw(ev.Type)
		if err != nil && !errors.Is(err, event.ErrContentAlreadyParsed) {
			c.logger.Warnf("failed to parse %s in invitation for %s: %s", ev.Type, roomID, c.redactErr(err))

			continue
		}

		switch ev.Type {
		case event.StateMember:
			if ev.StateKey == nil || *ev.StateKey != string(c.mc.UserID) {
				continue
			}

			member := ev.Content.AsMember()
			if member.Membership == event.MembershipInvite {
				invite.Sender = ev.Sender
				invite.Reason = member.Reason
				invite.Direct = member.IsDirect
			}
		case event.StateRoomName:
			invite.Name = ev.Content.AsRoomName().Name
		case event.StateCanonicalAlias:
			invite.Alias = ev.Content.AsCanonicalAlias().Alias
		}
	}

	return invite
}
