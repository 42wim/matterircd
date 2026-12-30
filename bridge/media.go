package bridge

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"
)

var (
	// ErrAttachmentNotFound indicates that no attachment metadata was found for a message ID or index.
	ErrAttachmentNotFound = errors.New("attachment not found")
	// ErrAttachmentExpired indicates that the attachment belonged to a disappearing message whose TTL elapsed.
	ErrAttachmentExpired = errors.New("attachment has expired")
	// ErrAttachmentNotAvailable indicates that the attachment has no downloadable payload handle.
	ErrAttachmentNotAvailable = errors.New("attachment is not downloadable")
	// ErrAttachmentTooLarge indicates that an attachment exceeds the configured maximum download size.
	ErrAttachmentTooLarge = errors.New("attachment exceeds maximum allowed size")
)

type maxAttachmentBytesKey struct{}

// WithMaxAttachmentBytes returns a context carrying a maximum allowed
// attachment download size in bytes so bridge downloaders can enforce the
// limit before buffering full payloads into memory. Non-positive values leave
// ctx unchanged.
func WithMaxAttachmentBytes(ctx context.Context, maxBytes int64) context.Context {
	if ctx == nil || maxBytes <= 0 {
		return ctx
	}

	return context.WithValue(ctx, maxAttachmentBytesKey{}, maxBytes)
}

// MaxAttachmentBytes returns the maximum allowed attachment size stored in
// ctx via WithMaxAttachmentBytes, or 0 if unset.
func MaxAttachmentBytes(ctx context.Context) int64 {
	if ctx == nil {
		return 0
	}

	v, _ := ctx.Value(maxAttachmentBytesKey{}).(int64)
	if v <= 0 {
		return 0
	}

	return v
}

// MediaEntry describes a lazily downloadable attachment registered with the
// built-in media HTTP server.
type MediaEntry struct {
	Filename    string
	ContentType string
	Size        int64
	ExpiresAt   time.Time
	Download    func(ctx context.Context) ([]byte, error)
}

// MediaRegistrar registers lazily downloadable attachments for active bridge
// sessions and returns clickable HTTP URLs.
type MediaRegistrar interface {
	Enabled() bool
	Register(owner string, entry MediaEntry) (token, url string, ok bool)
	URL(token string) (string, bool)
	SetExpiry(token string, expiresAt time.Time)
	Revoke(token string)
	RevokeOwner(owner string)
}

// MediaAware is optionally implemented by bridges that register downloadable
// attachments with a MediaRegistrar when the media HTTP server is active.
type MediaAware interface {
	SetMediaRegistrar(r MediaRegistrar)
}

// AttachmentInfo describes a downloadable attachment associated with a message.
type AttachmentInfo struct {
	Index       int
	Filename    string
	ContentType string
	Size        int64
	Width       int
	Height      int
	URL         string
}

// AttachmentDownloader is optionally implemented by bridges that can list and
// download/decrypt message attachments on demand (for /msg <bridge> download).
// ListAttachments returns items with dense 0-based indices (0..len-1).
type AttachmentDownloader interface {
	ListAttachments(ctx context.Context, msgID string) ([]AttachmentInfo, error)
	DownloadAttachment(ctx context.Context, msgID string, index int) (AttachmentInfo, []byte, error)
}

type mediaRegistrarHolder struct {
	r MediaRegistrar
}

var (
	defaultMediaRegistrar atomic.Pointer[mediaRegistrarHolder]
	nextMediaOwnerSeq     atomic.Uint64
)

// SetDefaultMediaRegistrar sets the process-wide MediaRegistrar used by bridges
// unless overridden via MediaAware.SetMediaRegistrar.
func SetDefaultMediaRegistrar(r MediaRegistrar) {
	if r == nil {
		defaultMediaRegistrar.Store(nil)

		return
	}

	defaultMediaRegistrar.Store(&mediaRegistrarHolder{r: r})
}

// DefaultMediaRegistrar returns the process-wide MediaRegistrar, or nil if unset.
func DefaultMediaRegistrar() MediaRegistrar {
	h := defaultMediaRegistrar.Load()
	if h == nil {
		return nil
	}

	return h.r
}

// NextMediaOwnerID returns a unique session owner key for MediaRegistrar
// registration and logout revocation.
func NextMediaOwnerID(protocol string) string {
	if protocol == "" {
		protocol = "bridge"
	}

	return fmt.Sprintf("%s-%d", protocol, nextMediaOwnerSeq.Add(1))
}
