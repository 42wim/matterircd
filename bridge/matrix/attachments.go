package matrix

import (
	"context"
	"errors"
	"slices"
	"time"

	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/matrixclient"
)

type matrixAttachmentHandle struct {
	mxc  id.ContentURIString
	file *event.EncryptedFileInfo
}

func (m *Matrix) attachmentStore() *bridge.AttachmentStore[matrixAttachmentHandle] {
	m.attachmentsOnce.Do(func() {
		m.attachments = bridge.NewAttachmentStore[matrixAttachmentHandle]("matrix", bridge.DefaultAttachmentStoreSize)
	})

	return m.attachments
}

// SetMediaRegistrar overrides the MediaRegistrar used by this bridge instance
// (primarily for isolated tests; production uses bridge.DefaultMediaRegistrar).
func (m *Matrix) SetMediaRegistrar(r bridge.MediaRegistrar) {
	m.attachmentStore().SetMediaRegistrar(r)
}

func (m *Matrix) maxMediaSize() int64 {
	if m.cfg != nil {
		if maxSz := m.cfg.Media().MaxSize; maxSz > 0 {
			return maxSz
		}
	}

	return 0
}

func cloneEncryptedFileInfo(src *event.EncryptedFileInfo) *event.EncryptedFileInfo {
	if src == nil {
		return nil
	}

	cp := &event.EncryptedFileInfo{
		EncryptedFile: attachment.EncryptedFile{
			Key:        src.Key,
			InitVector: src.InitVector,
			Hashes:     src.Hashes,
			Version:    src.Version,
			FLOEKey:    src.FLOEKey,
			FLOEHeader: src.FLOEHeader,
		},
		URL: src.URL,
	}
	cp.Key.KeyOps = slices.Clone(src.Key.KeyOps)

	return cp
}

func matrixAttachmentID(mxc id.ContentURIString, enc *event.EncryptedFileInfo) string {
	if enc != nil && enc.Hashes.SHA256 != "" {
		return string(mxc) + ":" + enc.Hashes.SHA256
	}

	return string(mxc)
}

func (m *Matrix) bindBridgeContext(ctx context.Context) (context.Context, func()) {
	if m.ctx == nil {
		return ctx, func() {}
	}

	dlCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(m.ctx, cancel)

	return dlCtx, func() {
		stop()
		cancel()
	}
}

func (m *Matrix) downloadAttachmentHandle(ctx context.Context, h matrixAttachmentHandle) ([]byte, error) {
	if m.ctx != nil && m.ctx.Err() != nil {
		return nil, errors.New("matrix bridge is logged out")
	}

	dlCtx, stop := m.bindBridgeContext(ctx)
	defer stop()

	maxSize := bridge.MaxAttachmentBytes(dlCtx)
	if maxSize <= 0 {
		maxSize = m.maxMediaSize()
	}

	if h.file != nil {
		if m.downloadEncryptedFn != nil {
			return m.downloadEncryptedFn(dlCtx, cloneEncryptedFileInfo(h.file))
		}

		if m.mc == nil {
			return nil, errors.New("matrix client not initialized")
		}

		data, err := m.mc.DownloadEncryptedMaxBytes(dlCtx, cloneEncryptedFileInfo(h.file), maxSize)
		if errors.Is(err, matrixclient.ErrAttachmentTooLarge) {
			return nil, bridge.ErrAttachmentTooLarge
		}

		return data, err
	}

	if h.mxc == "" {
		return nil, bridge.ErrAttachmentNotAvailable
	}

	if m.downloadPlainFn != nil {
		return m.downloadPlainFn(dlCtx, h.mxc)
	}

	if m.mc == nil {
		return nil, errors.New("matrix client not initialized")
	}

	data, err := m.mc.DownloadMaxBytes(dlCtx, h.mxc, maxSize)
	if errors.Is(err, matrixclient.ErrAttachmentTooLarge) {
		return nil, bridge.ErrAttachmentTooLarge
	}

	return data, err
}

func (m *Matrix) registerAttachment(
	eventID id.EventID,
	name, mimeType string,
	width, height int,
	size int64,
	mxc id.ContentURIString,
	encFile *event.EncryptedFileInfo,
) string {
	// Skip untrackable registrations when eventID is empty or the bridge is logged out.
	if eventID == "" || (m.ctx != nil && m.ctx.Err() != nil) {
		if m.mc != nil {
			return m.mc.PublicLink(mxc)
		}

		return ""
	}

	att := bridge.StoredAttachment[matrixAttachmentHandle]{
		ID:            matrixAttachmentID(mxc, encFile),
		Filename:      name,
		ContentType:   mimeType,
		Size:          size,
		Width:         width,
		Height:        height,
		Downloadable:  true,
		ProxyOverHTTP: encFile != nil,
		Handle: matrixAttachmentHandle{
			mxc:  mxc,
			file: cloneEncryptedFileInfo(encFile),
		},
	}

	files, _ := m.attachmentStore().RegisterMessage(
		eventID.String(),
		[]bridge.StoredAttachment[matrixAttachmentHandle]{att},
		time.Time{},
		m.downloadAttachmentHandle,
	)

	if m.ctx != nil && m.ctx.Err() != nil {
		m.attachmentStore().Purge()

		if m.mc != nil {
			return m.mc.PublicLink(mxc)
		}

		return ""
	}

	if len(files) > 0 && files[0].URL != "" {
		return files[0].URL
	}

	if m.mc != nil {
		return m.mc.PublicLink(mxc)
	}

	return ""
}

func (m *Matrix) lookupAttachmentEvent(ctx context.Context, eventID id.EventID) *event.Event {
	if eventID == "" || m.mc == nil {
		return nil
	}

	if ev := m.mc.GetCachedEvent(eventID); ev != nil {
		return ev
	}

	if m.msgRoomCache == nil {
		return nil
	}

	lookupCtx, stop := m.bindBridgeContext(ctx)
	defer stop()

	roomID, found := m.roomOf(lookupCtx, eventID.String())
	if !found || roomID == "" {
		return nil
	}

	fetched, err := m.mc.Event(lookupCtx, roomID, eventID)
	if err != nil {
		return nil
	}

	return fetched
}

func (m *Matrix) hydrateAttachmentFromEvent(ctx context.Context, eventID id.EventID) bool {
	if m.ctx != nil && m.ctx.Err() != nil {
		return false
	}

	ev := m.lookupAttachmentEvent(ctx, eventID)
	if ev == nil || ev.Type != event.EventMessage || ev.Unsigned.RedactedBecause != nil {
		return false
	}

	rawContent := ev.Content
	if rawContent.Parsed == nil {
		err := rawContent.ParseRaw(ev.Type)
		if err != nil {
			return false
		}
	}

	content := rawContent.AsMessage()
	if content == nil {
		return false
	}

	mxc := content.URL

	var encFile *event.EncryptedFileInfo

	if mxc == "" && content.File != nil {
		mxc = content.File.URL
		encFile = content.File
	}

	if mxc == "" {
		return false
	}

	var (
		mimeType string
		width    int
		height   int
		size     int64
	)

	if content.Info != nil {
		mimeType = content.Info.MimeType
		width = content.Info.Width
		height = content.Info.Height
		size = int64(content.Info.Size)
	}

	_ = m.registerAttachment(eventID, content.GetFileName(), mimeType, width, height, size, mxc, encFile)

	return true
}

// ListAttachments implements bridge.AttachmentDownloader.
func (m *Matrix) ListAttachments(ctx context.Context, msgID string) ([]bridge.AttachmentInfo, error) {
	eventID := ensureEventID(msgID)
	store := m.attachmentStore()

	infos, err := store.List(eventID.String())
	if errors.Is(err, bridge.ErrAttachmentNotFound) && m.hydrateAttachmentFromEvent(ctx, eventID) {
		infos, err = store.List(eventID.String())
	}

	if err != nil {
		return nil, err
	}

	return infos, nil
}

// DownloadAttachment implements bridge.AttachmentDownloader.
func (m *Matrix) DownloadAttachment(ctx context.Context, msgID string, index int) (bridge.AttachmentInfo, []byte, error) {
	eventID := ensureEventID(msgID)
	store := m.attachmentStore()
	maxSize := m.maxMediaSize()

	info, data, err := store.Download(ctx, eventID.String(), index, maxSize, m.downloadAttachmentHandle)
	if errors.Is(err, bridge.ErrAttachmentNotFound) && m.hydrateAttachmentFromEvent(ctx, eventID) {
		info, data, err = store.Download(ctx, eventID.String(), index, maxSize, m.downloadAttachmentHandle)
	}

	return info, data, err
}

var (
	_ bridge.MediaAware           = (*Matrix)(nil)
	_ bridge.AttachmentDownloader = (*Matrix)(nil)
)
