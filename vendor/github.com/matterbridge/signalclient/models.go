// Package signalclient is a Signal client library used by matterircd
// (and usable by matterbridge), modeled on matterclient and matrixclient.
//
// Build with -tags signal and CGO_ENABLED=1 (with libsignal_ffi.a on LIBRARY_PATH)
// to enable the embedded signalmeow backend. Without -tags signal, stub.go is
// compiled with zero CGO or AGPL dependencies.
package signalclient

import (
	"errors"
	"strings"
)

// ErrNotCompiled is returned when signalclient is built without the "signal" build tag.
var ErrNotCompiled = errors.New("signalclient: not compiled with -tags signal")

// ErrNotLinked is returned when no linked Signal device exists in the state store.
var ErrNotLinked = errors.New("signalclient: no linked Signal device found (run LINK first)")

// ErrSessionLocked is returned when another session already holds the exclusive lock on StatePath.
var ErrSessionLocked = errors.New("signalclient: state database is already locked by another active session")

// ErrInvalidPassword is returned when the supplied password does not match the linked device's stored password.
var ErrInvalidPassword = errors.New("signalclient: invalid password")

// ErrPasswordNotSet is returned when a linked device has no password stored (re-link with LINK [device_name]).
var ErrPasswordNotSet = errors.New("signalclient: no password set for linked device (re-link with LINK [device_name])")

// ErrAuthExpired indicates that the linked Signal session was logged out or unlinked and requires re-linking.
var ErrAuthExpired = errors.New("signalclient: session logged out or device unlinked")

// ErrRoutineReconnect indicates an expected server-initiated websocket recycle
// (such as a clean Going Away or Service Restart close) rather than an
// unexpected network or server failure.
var ErrRoutineReconnect = errors.New("signalclient: routine connection recycle")

// ErrAttachmentNotDownloadable is returned when an Attachment does not carry a valid Signal CDN download pointer.
var ErrAttachmentNotDownloadable = errors.New("signalclient: attachment has no download pointer")

// ErrAttachmentTooLarge is returned when a Signal attachment exceeds the configured maximum allowed byte size.
var ErrAttachmentTooLarge = errors.New("signalclient: attachment exceeds maximum allowed size")

// APIStats captures cumulative outbound Signal RPC/API call statistics for a
// Client (excluding signalmeow's internal StorageSync requests, which do not
// surface per-request counts or errors).
type APIStats struct {
	Calls      int64
	Errors     int64
	RateLimits int64
	TotalMs    int64
}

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
	EventDecryptionError EventType = "decryption_error"
	EventIdentityChange  EventType = "identity_change"
)

// Credentials configures a Signal client session.
type Credentials struct {
	StatePath  string // Path to the SQLite device/session database (mode 0600)
	Account    string // Optional ACI UUID or E.164 phone number; auto-selected when sole device in store
	Password   string // Per-account password verified against signalclient_auth in StatePath
	DeviceName string // Linked device name used during Link() (defaults to "matterircd")
}

// User represents a Signal contact or account.
type User struct {
	ACI         string // Canonical Account Identifier UUID
	PNI         string // Phone Number Identifier UUID (optional)
	PhoneNumber string // E.164 phone number (optional)
	Username    string // Signal username (e.g. "alice.01", optional)
	ContactName string // Address book / synced contact name
	ProfileName string // Decrypted Signal profile given + family name
	About       string // Decrypted Signal profile "About" text (optional)
	AboutEmoji  string // Decrypted Signal profile "About" emoji (optional)
	Me          bool
}

// AboutText returns the user's trimmed Signal "About" emoji and text combined,
// or "" if neither is set.
func (u *User) AboutText() string {
	if u == nil {
		return ""
	}

	emoji := strings.TrimSpace(u.AboutEmoji)
	about := strings.TrimSpace(u.About)

	switch {
	case emoji != "" && about != "":
		return emoji + " " + about
	case about != "":
		return about
	default:
		return emoji
	}
}

// Group represents a Signal Groups v2 conversation.
type Group struct {
	ID                           string // Base64-encoded Signal group identifier
	Title                        string
	Description                  string
	Revision                     uint32
	DisappearingMessagesDuration uint32   // Disappearing message timer in seconds (0 = disabled)
	Members                      []string // Member ACI UUIDs
	Admins                       []string // Admin ACI UUIDs
}

// Attachment holds metadata and an opaque download handle for an encrypted Signal attachment.
type Attachment struct {
	ID          string
	Filename    string
	ContentType string
	Size        uint32
	Width       uint32
	Height      uint32

	ref attachmentRef
}

// Downloadable reports whether the attachment carries a Signal CDN pointer
// that can be passed to Client.DownloadAttachment.
func (a Attachment) Downloadable() bool {
	return a.ref.valid()
}

// Mention describes a Signal @mention using UTF-16 code unit offsets.
type Mention struct {
	AuthorACI string
	Start     uint32
	Length    uint32
}

// TextStyle describes a Signal rich-text body range using UTF-16 code unit offsets.
type TextStyle struct {
	Style  string // "BOLD", "ITALIC", "SPOILER", "STRIKETHROUGH", "MONOSPACE"
	Start  uint32
	Length uint32
}

// Quote describes a native Signal quoted reply.
type Quote struct {
	Timestamp  uint64
	AuthorACI  string
	Text       string
	Mentions   []Mention
	TextStyles []TextStyle
}

// SendOptions configures optional quote, mention, text style, and disappearing timer metadata on outbound messages.
type SendOptions struct {
	Quote            *Quote
	Mentions         []Mention
	TextStyles       []TextStyle
	ExpiresInSeconds uint32
}

// ChatMessage represents a normalized Signal DM or group message.
type ChatMessage struct {
	Timestamp        uint64
	TargetTimestamp  uint64 // Set for edits, remote deletes, and reactions
	TargetAuthorACI  string // Set for reactions and quotes
	ConvID           string // Group ID for group chats, or peer ACI UUID for DMs
	IsGroup          bool
	IsSelfNote       bool
	SenderACI        string
	Text             string
	Emoji            string // Set for reactions
	Attachments      []Attachment
	Mentions         []Mention
	TextStyles       []TextStyle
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
