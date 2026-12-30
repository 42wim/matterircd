// Package whatsappclient is a WhatsApp client library used by matterircd
// (and usable by matterbridge), modeled on matterclient, matrixclient, and
// signalclient, wrapping go.mau.fi/whatsmeow.
package whatsappclient

import "errors"

// ErrNotLinked is returned when no linked WhatsApp device exists in the state store.
var ErrNotLinked = errors.New("whatsappclient: no linked WhatsApp device found (run LINK first)")

// ErrSessionLocked is returned when another session already holds the exclusive lock on StatePath.
var ErrSessionLocked = errors.New("whatsappclient: state database is already locked by another active session")

// ErrInvalidPassword is returned when the supplied password does not match the linked device's stored password.
var ErrInvalidPassword = errors.New("whatsappclient: invalid password")

// ErrPasswordNotSet is returned when a linked device has no password stored (re-link with LINK).
var ErrPasswordNotSet = errors.New("whatsappclient: no password set for linked device (re-link with LINK)")

// ErrAuthExpired indicates that the linked WhatsApp session was logged out or unlinked and requires re-linking.
var ErrAuthExpired = errors.New("whatsappclient: session logged out or device unlinked")

// ErrClientOutdated indicates that WhatsApp rejected the client version and whatsmeow must be updated.
var ErrClientOutdated = errors.New("whatsappclient: WhatsApp client version is outdated; upgrade matterircd")

// ErrAttachmentNotDownloadable is returned when an Attachment does not carry a WhatsApp media download handle.
var ErrAttachmentNotDownloadable = errors.New("whatsappclient: attachment has no download handle")

// ErrAttachmentTooLarge is returned when a WhatsApp attachment exceeds the configured maximum allowed byte size.
var ErrAttachmentTooLarge = errors.New("whatsappclient: attachment exceeds maximum allowed size")

// EventType identifies normalized events emitted on Client.MessageChan.
type EventType string

const (
	EventPosted          EventType = "posted"
	EventPostEdited      EventType = "post_edited"
	EventPostDeleted     EventType = "post_deleted"
	EventReactionAdded   EventType = "reaction_added"
	EventReactionRemoved EventType = "reaction_removed"
	EventTyping          EventType = "typing"
	EventReadReceipt     EventType = "read_receipt"
	EventGroupUpdate     EventType = "group_update"
	EventContactUpdate   EventType = "contact_update"
	EventConnected       EventType = "connected"
	EventDisconnected    EventType = "disconnected"
	EventLoggedOut       EventType = "logged_out"
	EventClientOutdated  EventType = "client_outdated"
)

// Credentials configures a WhatsApp client session.
type Credentials struct {
	StatePath  string // Path to the SQLite device/session database (mode 0600)
	Account    string // Optional JID or phone number; auto-selected when sole device in store
	Password   string // Per-account password verified against whatsappclient_auth in StatePath
	DeviceName string // Linked device name used during Link() (defaults to "matterircd")
}

// StatusOnline and StatusOffline are normalized WhatsApp presence strings.
const (
	StatusOnline  = "online"
	StatusOffline = "offline"
)

// User represents a WhatsApp contact or account.
type User struct {
	JID          string // Canonical non-AD JID (e.g. "15551234567@s.whatsapp.net" or "<id>@lid")
	LID          string // Optional Linked Identity JID ("<id>@lid")
	PhoneNumber  string // E.164-like phone number with leading "+" when known
	ContactName  string // Address book / synced contact full name
	PushName     string // WhatsApp profile push name
	BusinessName string // Verified business name (optional)
	About        string // WhatsApp profile "About" text (optional)
	Me           bool
}

// Presence represents a WhatsApp user's live presence state received via
// SubscribePresence and *events.Presence when SetEnablePresence(true) is active.
type Presence struct {
	Status     string // StatusOnline or StatusOffline
	LastSeen   int64  // Unix seconds when last seen offline (0 when hidden or online)
	VerifiedAt int64  // Unix seconds when this presence was observed from WhatsApp
}

// Group represents a WhatsApp group conversation.
type Group struct {
	ID                string // Group JID (e.g. "120363...@g.us")
	Title             string
	Description       string
	Members           []string // Member canonical JIDs
	Admins            []string // Admin canonical JIDs
	IsAnnounce        bool
	IsLocked          bool
	DisappearingTimer uint32 // Group disappearing-message duration in seconds (0 = disabled)
}

// Attachment holds metadata and an opaque download handle for a WhatsApp media attachment.
type Attachment struct {
	Filename    string
	ContentType string
	Size        uint64
	Width       uint32
	Height      uint32

	ref attachmentRef
}

// Downloadable reports whether the attachment carries a WhatsApp media handle
// that can be passed to Client.DownloadAttachment.
func (a Attachment) Downloadable() bool {
	return a.ref.valid()
}

// Quote describes a native WhatsApp quoted reply.
type Quote struct {
	ID        string
	AuthorJID string
	Text      string
}

// SendOptions configures optional quote, mention, and disappearing-message metadata on outbound messages.
type SendOptions struct {
	Quote      *Quote
	Mentions   []string // Canonical JIDs mentioned in the message body
	Expiration uint32   // Optional disappearing-message duration in seconds (auto-populated for disappearing groups)
}

// ChatMessage represents a normalized WhatsApp DM or group message.
type ChatMessage struct {
	ID               string // Native WhatsApp message ID
	TargetID         string // Target native WhatsApp message ID for edits, deletes, and reactions
	TargetAuthorJID  string // Canonical JID of the target message's author (when known)
	Timestamp        int64  // Unix milliseconds
	ConvID           string // Group JID for group chats, or peer canonical JID for DMs
	IsGroup          bool
	IsSelfNote       bool
	SenderJID        string
	Text             string
	Emoji            string // Set for reaction events
	Attachments      []Attachment
	Mentions         []string // Canonical JIDs mentioned in the message
	Quote            *Quote
	ExpiresInSeconds uint32
}

// Message is the envelope pushed onto Client.MessageChan.
type Message struct {
	Type    EventType
	Post    *ChatMessage
	Group   *Group
	User    *User
	ConvID  string
	UserID  string
	IsGroup bool
	Err     error
}
