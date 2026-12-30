package whatsapp

import (
	"context"
	"errors"
	"math"
	"strconv"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/whatsappclient"
)

func (w *WhatsApp) attachmentStore() *bridge.AttachmentStore[whatsappclient.Attachment] {
	w.attachmentsOnce.Do(func() {
		w.attachments = bridge.NewAttachmentStore[whatsappclient.Attachment](protocolName, bridge.DefaultAttachmentStoreSize)
	})

	return w.attachments
}

// SetMediaRegistrar overrides the MediaRegistrar used by this bridge instance
// (primarily for isolated tests; production uses bridge.DefaultMediaRegistrar).
func (w *WhatsApp) SetMediaRegistrar(r bridge.MediaRegistrar) {
	w.attachmentStore().SetMediaRegistrar(r)
}

func (w *WhatsApp) maxMediaSize() int64 {
	if w.cfg != nil {
		if maxSz := w.cfg.Media().MaxSize; maxSz > 0 {
			return maxSz
		}
	}

	return 0
}

func (w *WhatsApp) isSessionClosed() bool {
	return w.loggedOut.Load() || w.authExpired.Load() || (w.ctx != nil && w.ctx.Err() != nil)
}

func (w *WhatsApp) isAttachmentDownloadable(att whatsappclient.Attachment) bool {
	if w.isAttachmentDownloadableFn != nil {
		return w.isAttachmentDownloadableFn(att)
	}

	return att.Downloadable()
}

func (w *WhatsApp) bindBridgeContext(ctx context.Context) (context.Context, func()) {
	if w.ctx == nil {
		return ctx, func() {}
	}

	dlCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(w.ctx, cancel)

	return dlCtx, func() {
		stop()
		cancel()
	}
}

func (w *WhatsApp) downloadAttachmentHandle(ctx context.Context, att whatsappclient.Attachment) ([]byte, error) {
	if w.isSessionClosed() {
		return nil, errors.New("whatsapp: bridge is logged out")
	}

	dlCtx, stop := w.bindBridgeContext(ctx)
	defer stop()

	maxSize := bridge.MaxAttachmentBytes(dlCtx)
	if maxSize <= 0 {
		maxSize = w.maxMediaSize()
	}

	var (
		data []byte
		err  error
	)

	if w.downloadAttachmentFn != nil {
		data, err = w.downloadAttachmentFn(dlCtx, att)
	} else {
		if w.wc == nil {
			return nil, errors.New("whatsapp: not connected")
		}

		data, err = w.wc.DownloadAttachmentMaxBytes(dlCtx, att, maxSize)
	}

	if errors.Is(err, whatsappclient.ErrAttachmentNotDownloadable) {
		return nil, bridge.ErrAttachmentNotAvailable
	}

	if errors.Is(err, whatsappclient.ErrAttachmentTooLarge) {
		return nil, bridge.ErrAttachmentTooLarge
	}

	return data, err
}

func (w *WhatsApp) registerAttachments(
	msgID string,
	atts []whatsappclient.Attachment,
	expiresAt time.Time,
) ([]*bridge.File, []whatsappclient.Attachment) {
	if len(atts) == 0 {
		return nil, nil
	}

	// Skip untrackable registrations when msgID is empty or the session is closed.
	if msgID == "" || w.isSessionClosed() {
		return nil, atts
	}

	stored := make([]bridge.StoredAttachment[whatsappclient.Attachment], 0, len(atts))
	for i, a := range atts {
		stored = append(stored, bridge.StoredAttachment[whatsappclient.Attachment]{
			ID:            strconv.Itoa(i),
			Filename:      a.Filename,
			ContentType:   a.ContentType,
			Size:          int64(min(a.Size, math.MaxInt64)),
			Width:         uint32DimToInt(a.Width),
			Height:        uint32DimToInt(a.Height),
			Downloadable:  w.isAttachmentDownloadable(a),
			ProxyOverHTTP: true,
			Handle:        a,
		})
	}

	files, fallbackStored := w.attachmentStore().RegisterMessage(msgID, stored, expiresAt, w.downloadAttachmentHandle)

	if w.isSessionClosed() {
		w.attachmentStore().Purge()

		return nil, atts
	}

	if len(fallbackStored) == 0 {
		return files, nil
	}

	fallback := make([]whatsappclient.Attachment, 0, len(fallbackStored))
	for _, item := range fallbackStored {
		fallback = append(fallback, item.Handle)
	}

	return files, fallback
}

func (w *WhatsApp) resolveAttachmentMsgID(msgID string) string {
	if id := w.NormalizePostID(msgID); id != "" {
		return id
	}

	return cleanWhatsAppID(msgID)
}

func (w *WhatsApp) lookupCachedMessage(convID, waMsgID string) *whatsappclient.ChatMessage {
	if w.getCachedMessageFn != nil {
		return w.getCachedMessageFn(convID, waMsgID)
	}

	return w.getNonExpiredCachedMessage(convID, waMsgID)
}

func (w *WhatsApp) hydrateAttachmentFromCache(msgID string) bool {
	if msgID == "" || w.isSessionClosed() {
		return false
	}

	meta, ok := w.resolvePostMeta(msgID)
	if !ok {
		return false
	}

	cached := w.lookupCachedMessage(meta.convID, meta.waMsgID)
	if cached == nil || len(cached.Attachments) == 0 {
		return false
	}

	expiresAt := computeMessageExpiry(cached.Timestamp, cached.ExpiresInSeconds)
	if expiresAt.IsZero() {
		expiresAt = meta.expiresAt
	}

	files, fallback := w.registerAttachments(msgID, cached.Attachments, expiresAt)

	return len(files) > 0 || len(fallback) > 0
}

// ListAttachments implements bridge.AttachmentDownloader.
func (w *WhatsApp) ListAttachments(_ context.Context, msgID string) ([]bridge.AttachmentInfo, error) {
	if w.isSessionClosed() {
		return nil, bridge.ErrAttachmentNotFound
	}

	id := w.resolveAttachmentMsgID(msgID)
	store := w.attachmentStore()

	infos, err := store.List(id)
	if errors.Is(err, bridge.ErrAttachmentNotFound) && w.hydrateAttachmentFromCache(id) {
		infos, err = store.List(id)
	}

	if err != nil {
		return nil, err
	}

	return infos, nil
}

// DownloadAttachment implements bridge.AttachmentDownloader.
func (w *WhatsApp) DownloadAttachment(ctx context.Context, msgID string, index int) (bridge.AttachmentInfo, []byte, error) {
	if w.isSessionClosed() {
		return bridge.AttachmentInfo{}, nil, bridge.ErrAttachmentNotFound
	}

	id := w.resolveAttachmentMsgID(msgID)
	store := w.attachmentStore()
	maxSize := w.maxMediaSize()

	info, data, err := store.Download(ctx, id, index, maxSize, w.downloadAttachmentHandle)
	if errors.Is(err, bridge.ErrAttachmentNotFound) && w.hydrateAttachmentFromCache(id) {
		info, data, err = store.Download(ctx, id, index, maxSize, w.downloadAttachmentHandle)
	}

	return info, data, err
}

var (
	_ bridge.MediaAware           = (*WhatsApp)(nil)
	_ bridge.AttachmentDownloader = (*WhatsApp)(nil)
)
