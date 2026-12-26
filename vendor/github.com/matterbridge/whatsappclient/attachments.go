package whatsappclient

import (
	"bytes"
	"context"
	"errors"
	"strings"

	"go.mau.fi/whatsmeow"
)

type downloadableHandle struct {
	directPath    string
	mediaKey      []byte
	fileSHA256    []byte
	fileEncSHA256 []byte
	mediaType     whatsmeow.MediaType
}

func (d *downloadableHandle) GetDirectPath() string             { return d.directPath }
func (d *downloadableHandle) GetMediaKey() []byte               { return d.mediaKey }
func (d *downloadableHandle) GetFileSHA256() []byte             { return d.fileSHA256 }
func (d *downloadableHandle) GetFileEncSHA256() []byte          { return d.fileEncSHA256 }
func (d *downloadableHandle) GetMediaType() whatsmeow.MediaType { return d.mediaType }

type attachmentRef struct {
	handle *downloadableHandle
}

func (r attachmentRef) valid() bool {
	return r.handle != nil && strings.HasPrefix(r.handle.directPath, "/") && r.handle.mediaType != ""
}

func newAttachmentRef(msg whatsmeow.DownloadableMessage, mediaType whatsmeow.MediaType) attachmentRef {
	if msg == nil || !strings.HasPrefix(msg.GetDirectPath(), "/") || mediaType == "" {
		return attachmentRef{}
	}

	// Copy only the fields required by whatsmeow.Client.Download so thumbnails
	// and full protobuf message graphs are not retained in memory.
	return attachmentRef{
		handle: &downloadableHandle{
			directPath:    msg.GetDirectPath(),
			mediaKey:      bytes.Clone(msg.GetMediaKey()),
			fileSHA256:    bytes.Clone(msg.GetFileSHA256()),
			fileEncSHA256: bytes.Clone(msg.GetFileEncSHA256()),
			mediaType:     mediaType,
		},
	}
}

// DownloadAttachment downloads and decrypts the given WhatsApp media attachment.
func (c *Client) DownloadAttachment(ctx context.Context, att Attachment) ([]byte, error) {
	if !att.Downloadable() {
		return nil, ErrAttachmentNotDownloadable
	}

	c.RLock()
	wa := c.wa
	dlFn := c.downloadAttachmentFunc
	sessionCtx := c.Ctx
	closing := c.closing.Load()
	c.RUnlock()

	if closing {
		return nil, errors.New("whatsappclient: client is logged out")
	}

	if sessionCtx != nil {
		var cancel context.CancelFunc

		ctx, cancel = context.WithCancel(ctx)
		defer cancel()

		// Propagate session logout cancellation from c.Ctx onto the caller's context.
		stop := context.AfterFunc(sessionCtx, cancel) //nolint:contextcheck
		defer stop()
	}

	if dlFn != nil {
		return dlFn(ctx, att.ref.handle)
	}

	if wa == nil {
		return nil, errors.New("whatsappclient: client not logged in")
	}

	return wa.Download(ctx, att.ref.handle)
}
