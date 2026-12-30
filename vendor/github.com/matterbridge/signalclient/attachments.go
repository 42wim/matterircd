//go:build signal

package signalclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"sync/atomic"

	"go.mau.fi/mautrix-signal/pkg/signalmeow"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/protobuf/signalpb"

	"github.com/sirupsen/logrus"
)

const (
	signalAttachmentKeyLen  = 64
	signalMinWireLimitBytes = 1024
	signalWireOverheadBytes = 128
	signalPaddingExtraShift = 4 // >= 1/16 (6.25%), covering Signal's 5% exponential padding
)

type attachmentSizeGuardKey struct{}

type attachmentSizeGuard struct {
	wireLimit int64
	exceeded  atomic.Bool
}

type signalAttachmentLimitTransport struct {
	base http.RoundTripper
}

func (t *signalAttachmentLimitTransport) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

func isGuardedSignalDownloadStatus(statusCode int) bool {
	return (statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices) ||
		statusCode == http.StatusBadRequest
}

func (t *signalAttachmentLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}

	resp, err := base.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}

	if req.Method != http.MethodGet || !isGuardedSignalDownloadStatus(resp.StatusCode) {
		return resp, nil
	}

	guard, _ := req.Context().Value(attachmentSizeGuardKey{}).(*attachmentSizeGuard)
	if guard == nil || guard.wireLimit <= 0 {
		return resp, nil
	}

	if resp.ContentLength > guard.wireLimit {
		guard.exceeded.Store(true)

		_ = resp.Body.Close()

		return nil, ErrAttachmentTooLarge
	}

	resp.Body = &signalLimitedReadCloser{
		rc:        resp.Body,
		remaining: guard.wireLimit,
		exceeded:  &guard.exceeded,
	}

	return resp, nil
}

type signalLimitedReadCloser struct {
	rc        io.ReadCloser
	remaining int64
	exceeded  *atomic.Bool
}

func (l *signalLimitedReadCloser) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	if l.remaining <= 0 {
		if l.exceeded.Load() {
			return 0, ErrAttachmentTooLarge
		}

		var probe [1]byte

		n, err := l.rc.Read(probe[:])
		if n > 0 {
			l.exceeded.Store(true)

			return 0, ErrAttachmentTooLarge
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

func (l *signalLimitedReadCloser) Close() error {
	return l.rc.Close()
}

func signalEncryptedWireLimit(maxBytes int64) int64 {
	if maxBytes <= 0 {
		return 0
	}

	extra := (maxBytes >> signalPaddingExtraShift) + signalWireOverheadBytes
	if maxBytes > math.MaxInt64-extra {
		return math.MaxInt64
	}

	return max(maxBytes+extra, signalMinWireLimitBytes)
}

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

func withAttachmentSizeGuard(ctx context.Context, maxBytes int64) (context.Context, *attachmentSizeGuard) {
	if maxBytes <= 0 {
		return ctx, nil
	}

	guard := &attachmentSizeGuard{wireLimit: signalEncryptedWireLimit(maxBytes)}

	return context.WithValue(ctx, attachmentSizeGuardKey{}, guard), guard
}

func downloadSignalPointer(
	ctx context.Context,
	sm *signalmeow.Client,
	dlFn func(context.Context, *signalpb.AttachmentPointer) ([]byte, error),
	apiLogger *logrus.Entry,
	ptr *signalpb.AttachmentPointer,
) ([]byte, error) {
	if dlFn != nil {
		return dlFn(ctx, ptr)
	}

	if sm == nil {
		return nil, errors.New("signalclient: client not logged in")
	}

	if apiLogger != nil {
		zlog := newZerologger(apiLogger)
		ctx = zlog.WithContext(ctx)
	}

	return signalmeow.DownloadAttachmentWithPointer(ctx, ptr, nil, nil)
}

// DownloadAttachmentMaxBytes downloads and decrypts the given Signal attachment
// from Signal's CDN, aborting before buffering oversized payloads when
// maxBytes > 0.
func (c *Client) DownloadAttachmentMaxBytes(ctx context.Context, att Attachment, maxBytes int64) ([]byte, error) {
	if !att.Downloadable() {
		return nil, ErrAttachmentNotDownloadable
	}

	if maxBytes > 0 && int64(att.Size) > maxBytes {
		return nil, ErrAttachmentTooLarge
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

	ctx, stop := bindSessionDownloadContext(ctx, sessionCtx)
	defer stop()

	ctx, guard := withAttachmentSizeGuard(ctx, maxBytes)

	data, err := downloadSignalPointer(ctx, sm, dlFn, apiLogger, att.ref.ptr)
	if (guard != nil && guard.exceeded.Load()) || errors.Is(err, ErrAttachmentTooLarge) {
		return nil, ErrAttachmentTooLarge
	}

	if err != nil {
		return nil, err
	}

	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, ErrAttachmentTooLarge
	}

	return data, nil
}
