//go:build signal

package signal

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/signalclient"
)

func (s *Signal) attachmentStore() *bridge.AttachmentStore[signalclient.Attachment] {
	s.attachmentsOnce.Do(func() {
		s.attachments = bridge.NewAttachmentStore[signalclient.Attachment](protocolName, bridge.DefaultAttachmentStoreSize)
	})

	return s.attachments
}

// SetMediaRegistrar overrides the MediaRegistrar used by this bridge instance
// (primarily for isolated tests; production uses bridge.DefaultMediaRegistrar).
func (s *Signal) SetMediaRegistrar(r bridge.MediaRegistrar) {
	s.attachmentStore().SetMediaRegistrar(r)
}

func (s *Signal) maxMediaSize() int64 {
	if s.cfg != nil {
		if maxSz := s.cfg.Media().MaxSize; maxSz > 0 {
			return maxSz
		}
	}

	return 0
}

func (s *Signal) isSessionClosed() bool {
	return s.loggedOut.Load() || s.authExpired.Load() || (s.ctx != nil && s.ctx.Err() != nil)
}

func (s *Signal) isAttachmentDownloadable(att signalclient.Attachment) bool {
	if s.isAttachmentDownloadableFn != nil {
		return s.isAttachmentDownloadableFn(att)
	}

	return att.Downloadable()
}

func (s *Signal) bindBridgeContext(ctx context.Context) (context.Context, func()) {
	if s.ctx == nil {
		return ctx, func() {}
	}

	dlCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)

	return dlCtx, func() {
		stop()
		cancel()
	}
}

func (s *Signal) downloadAttachmentHandle(ctx context.Context, att signalclient.Attachment) ([]byte, error) {
	if s.isSessionClosed() {
		return nil, errors.New("signal: bridge is logged out")
	}

	dlCtx, stop := s.bindBridgeContext(ctx)
	defer stop()

	maxSize := bridge.MaxAttachmentBytes(dlCtx)
	if maxSize <= 0 {
		maxSize = s.maxMediaSize()
	}

	var (
		data []byte
		err  error
	)

	if s.downloadAttachmentFn != nil {
		data, err = s.downloadAttachmentFn(dlCtx, att)
	} else {
		if s.sc == nil {
			return nil, errors.New("signal: not connected")
		}

		data, err = s.sc.DownloadAttachmentMaxBytes(dlCtx, att, maxSize)
	}

	if errors.Is(err, signalclient.ErrAttachmentNotDownloadable) {
		return nil, bridge.ErrAttachmentNotAvailable
	}

	if errors.Is(err, signalclient.ErrAttachmentTooLarge) {
		return nil, bridge.ErrAttachmentTooLarge
	}

	return data, err
}

func uint32DimToInt(v uint32) int {
	if uint64(v) > math.MaxInt {
		return 0
	}

	return int(min(uint64(v), math.MaxInt))
}

func (s *Signal) registerAttachments(
	msgID string,
	atts []signalclient.Attachment,
	expiresAt time.Time,
) ([]*bridge.File, []signalclient.Attachment) {
	if len(atts) == 0 {
		return nil, nil
	}

	// Skip untrackable registrations when msgID is empty or the session is closed.
	if msgID == "" || s.isSessionClosed() {
		return nil, atts
	}

	stored := make([]bridge.StoredAttachment[signalclient.Attachment], 0, len(atts))
	for i, a := range atts {
		id := a.ID
		if id == "" {
			id = strconv.Itoa(i)
		}

		stored = append(stored, bridge.StoredAttachment[signalclient.Attachment]{
			ID:            id,
			Filename:      a.Filename,
			ContentType:   a.ContentType,
			Size:          int64(a.Size),
			Width:         uint32DimToInt(a.Width),
			Height:        uint32DimToInt(a.Height),
			Downloadable:  s.isAttachmentDownloadable(a),
			ProxyOverHTTP: true,
			Handle:        a,
		})
	}

	files, fallbackStored := s.attachmentStore().RegisterMessage(msgID, stored, expiresAt, s.downloadAttachmentHandle)

	if s.isSessionClosed() {
		s.attachmentStore().Purge()

		return nil, atts
	}

	if len(fallbackStored) == 0 {
		return files, nil
	}

	fallback := make([]signalclient.Attachment, 0, len(fallbackStored))
	for _, item := range fallbackStored {
		fallback = append(fallback, item.Handle)
	}

	return files, fallback
}

func (s *Signal) resolveAttachmentMsgID(msgID string) string {
	if id := s.NormalizePostID(msgID); id != "" {
		return id
	}

	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(msgID), "@@"))
}

func (s *Signal) lookupCachedMessage(convID, authorACI string, ts uint64) *signalclient.ChatMessage {
	if s.getCachedMessageFn != nil {
		return s.getCachedMessageFn(convID, authorACI, ts)
	}

	return s.getNonExpiredCachedMessage(convID, authorACI, ts)
}

func (s *Signal) hydrateAttachmentFromCache(msgID string) bool {
	if msgID == "" || s.isSessionClosed() {
		return false
	}

	meta, ok := s.resolvePostMeta("", msgID)
	if !ok {
		return false
	}

	cached := s.lookupCachedMessage(meta.convID, meta.authorACI, meta.timestamp)
	if cached == nil || len(cached.Attachments) == 0 {
		return false
	}

	expiresAt := computeMessageExpiry(int64(cached.Timestamp), cached.ExpiresInSeconds) //nolint:gosec // Unix millisecond timestamps fit in int64.
	if !meta.expiresAt.IsZero() && (expiresAt.IsZero() || meta.expiresAt.Before(expiresAt)) {
		expiresAt = meta.expiresAt
	}

	files, fallback := s.registerAttachments(msgID, cached.Attachments, expiresAt)

	return len(files) > 0 || len(fallback) > 0
}

// ListAttachments implements bridge.AttachmentDownloader.
func (s *Signal) ListAttachments(_ context.Context, msgID string) ([]bridge.AttachmentInfo, error) {
	if s.isSessionClosed() {
		return nil, bridge.ErrAttachmentNotFound
	}

	id := s.resolveAttachmentMsgID(msgID)
	store := s.attachmentStore()

	infos, err := store.List(id)
	if errors.Is(err, bridge.ErrAttachmentNotFound) && s.hydrateAttachmentFromCache(id) {
		infos, err = store.List(id)
	}

	if err != nil {
		return nil, err
	}

	return infos, nil
}

// DownloadAttachment implements bridge.AttachmentDownloader.
func (s *Signal) DownloadAttachment(ctx context.Context, msgID string, index int) (bridge.AttachmentInfo, []byte, error) {
	if s.isSessionClosed() {
		return bridge.AttachmentInfo{}, nil, bridge.ErrAttachmentNotFound
	}

	id := s.resolveAttachmentMsgID(msgID)
	store := s.attachmentStore()
	maxSize := s.maxMediaSize()

	info, data, err := store.Download(ctx, id, index, maxSize, s.downloadAttachmentHandle)
	if errors.Is(err, bridge.ErrAttachmentNotFound) && s.hydrateAttachmentFromCache(id) {
		info, data, err = store.Download(ctx, id, index, maxSize, s.downloadAttachmentHandle)
	}

	return info, data, err
}

var (
	_ bridge.MediaAware           = (*Signal)(nil)
	_ bridge.AttachmentDownloader = (*Signal)(nil)
)
