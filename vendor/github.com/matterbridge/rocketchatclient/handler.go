package rocketchatclient

import "time"

// Handler receives normalized Rocket.Chat events from the client.
// All callbacks run sequentially on the client's event consumer goroutine and must never block.
type Handler interface {
	Ready()
	OnMessage(msg *Message)
	OnEdit(msg *Message)
	OnDelete(roomID, msgID string)
	OnReaction(ev *ReactionEvent)
	OnRoomChange(room *Room)
	OnPresence(userID, status string)
}

// InviteHandler can optionally be implemented by a Handler to receive room invitations.
type InviteHandler interface {
	OnInvite(invite *Invitation)
}

// MemberHandler can optionally be implemented by a Handler to receive room membership events.
type MemberHandler interface {
	OnMember(ev *MemberEvent)
}

// ReconnectHandler can optionally be implemented by a Handler to be notified when the
// DDP stream recovers after a disconnection.
type ReconnectHandler interface {
	OnReconnect(downtime time.Duration)
}

// TypingHandler can optionally be implemented by a Handler to receive typing notifications.
type TypingHandler interface {
	OnTyping(roomID, username string)
}

// RoomRemoveHandler can optionally be implemented by a Handler to be notified when a
// room is removed from the client's active room set.
type RoomRemoveHandler interface {
	OnRoomRemove(roomID string)
}

// UsersLoadedHandler can optionally be implemented by a Handler to be notified when
// the background workspace user prefetch completes (or falls back to lazy lookups).
type UsersLoadedHandler interface {
	OnUsersLoaded()
}

// UserUpdateHandler can optionally be implemented by a Handler to receive live
// user profile updates (such as display name or username changes).
type UserUpdateHandler interface {
	OnUserUpdate(user *User)
}

// PinHandler can optionally be implemented by a Handler to receive message pin
// and unpin events. msg.Pinned is true when the message was pinned and false
// when it was unpinned.
type PinHandler interface {
	OnPin(msg *Message)
}
