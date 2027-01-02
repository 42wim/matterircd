package whatsappclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow"
)

// whatsappWireOverheadBytes covers AES-256-CBC PKCS#7 padding (up to 16 bytes)
// plus WhatsApp's 10-byte HMAC trailer with headroom.
const whatsappWireOverheadBytes = 64

type attachmentSizeGuardKey struct{}

type attachmentSizeGuard struct {
	wireLimit int64
	exceeded  atomic.Bool
	cancel    context.CancelFunc
}

func (g *attachmentSizeGuard) trip() {
	g.exceeded.Store(true)

	if g.cancel != nil {
		g.cancel()
	}
}

type whatsappAttachmentLimitTransport struct {
	base http.RoundTripper
}

func (t *whatsappAttachmentLimitTransport) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

func newMediaHTTPClient() *http.Client {
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		return &http.Client{
			Transport: &whatsappAttachmentLimitTransport{base: base.Clone()},
		}
	}

	return &http.Client{
		Transport: &whatsappAttachmentLimitTransport{base: http.DefaultTransport},
	}
}

func errAttachmentTooLargeCanceled() error {
	return errors.Join(ErrAttachmentTooLarge, context.Canceled)
}

func (t *whatsappAttachmentLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}

	resp, err := base.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}

	if req.Method != http.MethodGet || resp.StatusCode != http.StatusOK {
		return resp, nil
	}

	guard, _ := req.Context().Value(attachmentSizeGuardKey{}).(*attachmentSizeGuard)
	if guard == nil || guard.wireLimit <= 0 {
		return resp, nil
	}

	if resp.ContentLength > guard.wireLimit {
		guard.trip()

		_ = resp.Body.Close()

		return nil, errAttachmentTooLargeCanceled()
	}

	resp.Body = &whatsappLimitedReadCloser{
		rc:        resp.Body,
		remaining: guard.wireLimit,
		guard:     guard,
	}

	return resp, nil
}

type whatsappLimitedReadCloser struct {
	rc        io.ReadCloser
	remaining int64
	guard     *attachmentSizeGuard
}

func (l *whatsappLimitedReadCloser) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	if l.remaining <= 0 {
		if l.guard.exceeded.Load() {
			return 0, errAttachmentTooLargeCanceled()
		}

		var probe [1]byte

		n, err := l.rc.Read(probe[:])
		if n > 0 {
			l.guard.trip()

			return 0, errAttachmentTooLargeCanceled()
		}

		return 0, err
	}

	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}

	n, err := l.rc.Read(p)
	l.remaining -= int64(n)

	return n, err
}

func (l *whatsappLimitedReadCloser) Close() error {
	return l.rc.Close()
}

func whatsappEncryptedWireLimit(maxBytes int64) int64 {
	if maxBytes <= 0 {
		return 0
	}

	if maxBytes > math.MaxInt64-whatsappWireOverheadBytes {
		return math.MaxInt64
	}

	return maxBytes + whatsappWireOverheadBytes
}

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
	return c.DownloadAttachmentMaxBytes(ctx, att, 0)
}

func bindSessionDownloadContext(ctx, sessionCtx context.Context) (context.Context, func()) {
	if sessionCtx == nil {
		return ctx, func() {}
	}

	dlCtx, cancel := context.WithCancel(ctx)
	// Propagate session logout cancellation from c.Ctx onto the caller's context.
	stop := context.AfterFunc(sessionCtx, cancel)

	return dlCtx, func() {
		stop()
		cancel()
	}
}

func withAttachmentSizeGuard(ctx context.Context, maxBytes int64) (context.Context, *attachmentSizeGuard, context.CancelFunc) {
	if maxBytes <= 0 {
		return ctx, nil, func() {}
	}

	dlCtx, dlCancel := context.WithCancel(ctx)
	guard := &attachmentSizeGuard{
		wireLimit: whatsappEncryptedWireLimit(maxBytes),
		cancel:    dlCancel,
	}

	return context.WithValue(dlCtx, attachmentSizeGuardKey{}, guard), guard, dlCancel
}

func downloadWhatsAppHandle(
	ctx context.Context,
	wa *whatsmeow.Client,
	dlFn func(context.Context, whatsmeow.DownloadableMessage) ([]byte, error),
	handle *downloadableHandle,
) ([]byte, error) {
	if dlFn != nil {
		return dlFn(ctx, handle)
	}

	if wa == nil {
		return nil, errors.New("whatsappclient: client not logged in")
	}

	return wa.Download(ctx, handle)
}

func (c *Client) downloadWhatsAppHandleTracked(
	ctx context.Context,
	wa *whatsmeow.Client,
	dlFn func(context.Context, whatsmeow.DownloadableMessage) ([]byte, error),
	handle *downloadableHandle,
	guard *attachmentSizeGuard,
) ([]byte, error) {
	hasBackend := dlFn != nil || wa != nil
	start := time.Now()

	data, err := downloadWhatsAppHandle(ctx, wa, dlFn, handle)
	tooLarge := (guard != nil && guard.exceeded.Load()) || errors.Is(err, ErrAttachmentTooLarge)

	if tooLarge {
		err = ErrAttachmentTooLarge
		data = nil
	}

	if hasBackend {
		if tooLarge {
			c.recordAPICall(time.Since(start), nil)

			if c.apiDebugEnabled() {
				c.apiLogger.Debugf("DownloadAttachment #0 aborted (%s): %v", time.Since(start).Round(time.Millisecond), c.redactErr(err))
			}
		} else {
			c.logAPICall("DownloadAttachment", start, err)
		}
	}

	return data, err
}

// DownloadAttachmentMaxBytes downloads and decrypts the given WhatsApp media
// attachment, aborting before buffering oversized payloads when maxBytes > 0.
func (c *Client) DownloadAttachmentMaxBytes(ctx context.Context, att Attachment, maxBytes int64) ([]byte, error) {
	if !att.Downloadable() {
		return nil, ErrAttachmentNotDownloadable
	}

	if maxBytes > 0 && att.Size > uint64(maxBytes) {
		return nil, ErrAttachmentTooLarge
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

	ctx, stop := bindSessionDownloadContext(ctx, sessionCtx)
	defer stop()

	ctx, guard, dlCancel := withAttachmentSizeGuard(ctx, maxBytes)
	defer dlCancel()

	data, err := c.downloadWhatsAppHandleTracked(ctx, wa, dlFn, att.ref.handle, guard)
	if err != nil {
		return nil, err
	}

	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, ErrAttachmentTooLarge
	}

	return data, nil
}
