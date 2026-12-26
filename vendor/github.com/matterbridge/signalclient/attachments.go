//go:build signal

package signalclient

import (
	"bytes"
	"context"
	"errors"
	"strconv"

	"go.mau.fi/mautrix-signal/pkg/signalmeow"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/protobuf/signalpb"
)

const signalAttachmentKeyLen = 64

type attachmentRef struct {
	ptr *signalpb.AttachmentPointer
}

func (r attachmentRef) valid() bool {
	return r.ptr != nil &&
		(r.ptr.GetCdnId() != 0 || r.ptr.GetCdnKey() != "") &&
		len(r.ptr.GetKey()) == signalAttachmentKeyLen
}

func attachmentPointerID(ptr *signalpb.AttachmentPointer) string {
	if ptr == nil {
		return ""
	}

	if id := ptr.GetCdnId(); id != 0 {
		return strconv.FormatUint(id, 10)
	}

	return ptr.GetCdnKey()
}

func newAttachmentRef(ptr *signalpb.AttachmentPointer) attachmentRef {
	if ptr == nil || (ptr.GetCdnId() == 0 && ptr.GetCdnKey() == "") || len(ptr.GetKey()) != signalAttachmentKeyLen {
		return attachmentRef{}
	}

	// Copy only the fields required for CDN download and decryption so thumbnails
	// and unrelated protobuf state are not retained in memory.
	cp := &signalpb.AttachmentPointer{
		Key:    bytes.Clone(ptr.GetKey()),
		Digest: bytes.Clone(ptr.GetDigest()),
	}

	if id := ptr.GetCdnId(); id != 0 {
		cp.AttachmentIdentifier = &signalpb.AttachmentPointer_CdnId{CdnId: id}
	} else if key := ptr.GetCdnKey(); key != "" {
		cp.AttachmentIdentifier = &signalpb.AttachmentPointer_CdnKey{CdnKey: key}
	}

	if ptr.CdnNumber != nil {
		cdnNum := ptr.GetCdnNumber()
		cp.CdnNumber = &cdnNum
	}

	if ptr.Size != nil {
		sz := ptr.GetSize()
		cp.Size = &sz
	}

	return attachmentRef{ptr: cp}
}

// DownloadAttachment downloads and decrypts the given Signal attachment from
// Signal's CDN.
func (c *Client) DownloadAttachment(ctx context.Context, att Attachment) ([]byte, error) {
	if !att.Downloadable() {
		return nil, ErrAttachmentNotDownloadable
	}

	c.RLock()
	sm := c.sm
	dlFn := c.downloadAttachmentFunc
	sessionCtx := c.Ctx
	apiLogger := c.apiLogger
	closing := c.closing.Load()
	c.RUnlock()

	if closing {
		return nil, errors.New("signalclient: client is logged out")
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
		return dlFn(ctx, att.ref.ptr)
	}

	if sm == nil {
		return nil, errors.New("signalclient: client not logged in")
	}

	if apiLogger != nil {
		zlog := newZerologger(apiLogger)
		ctx = zlog.WithContext(ctx)
	}

	return signalmeow.DownloadAttachmentWithPointer(ctx, att.ref.ptr, nil, nil)
}
