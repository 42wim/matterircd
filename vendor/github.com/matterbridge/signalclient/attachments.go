//go:build signal

package signalclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"go.mau.fi/mautrix-signal/pkg/signalmeow"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/protobuf/signalpb"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/web"

	"github.com/sirupsen/logrus"
)

const (
	signalAttachmentKeyLen            = 64
	signalMinEncryptedAttachmentBytes = signalmeow.IVLength + signalmeow.MACLength // 16-byte IV + 32-byte HMAC-SHA256
	signalMinWireLimitBytes           = 1024
	signalWireOverheadBytes           = 128
	signalPaddingExtraShift           = 4 // >= 1/16 (6.25%), covering Signal's 5% exponential padding
)

var errAttachmentTooShort = errors.New("signalclient: attachment payload too short")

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

func isFollowedRedirect(resp *http.Response) bool {
	switch resp.StatusCode {
	case http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect:
		return resp.Header.Get("Location") != ""
	default:
		return false
	}
}

func isGuardedSignalDownloadResponse(resp *http.Response) bool {
	// signalmeow.DownloadAttachment only treats StatusCode > 400 as an HTTP error
	// and attempts to read/decrypt every 200..400 response returned by http.Client.
	if resp.StatusCode < http.StatusOK || resp.StatusCode > http.StatusBadRequest {
		return false
	}

	return !isFollowedRedirect(resp)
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

	if req.Method != http.MethodGet || !isGuardedSignalDownloadResponse(resp) {
		return resp, nil
	}

	guard, _ := req.Context().Value(attachmentSizeGuardKey{}).(*attachmentSizeGuard)
	if guard == nil {
		return resp, nil
	}

	if guard.wireLimit > 0 && resp.ContentLength > guard.wireLimit {
		guard.exceeded.Store(true)

		_ = resp.Body.Close()

		return nil, ErrAttachmentTooLarge
	}

	if resp.ContentLength >= 0 && resp.ContentLength < signalMinEncryptedAttachmentBytes {
		_ = resp.Body.Close()

		return nil, fmt.Errorf("%w (%d bytes)", errAttachmentTooShort, resp.ContentLength)
	}

	resp.Body = &signalLimitedReadCloser{
		rc:        resp.Body,
		remaining: guard.wireLimit,
		hasLimit:  guard.wireLimit > 0,
		minBytes:  signalMinEncryptedAttachmentBytes,
		exceeded:  &guard.exceeded,
	}

	return resp, nil
}

type signalLimitedReadCloser struct {
	rc        io.ReadCloser
	remaining int64
	hasLimit  bool
	minBytes  int64
	readBytes int64
	exceeded  *atomic.Bool
}

func (l *signalLimitedReadCloser) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	if l.hasLimit && l.remaining <= 0 {
		if l.exceeded.Load() {
			return 0, ErrAttachmentTooLarge
		}

		var probe [1]byte

		n, err := l.rc.Read(probe[:])
		if n > 0 {
			l.exceeded.Store(true)

			return 0, ErrAttachmentTooLarge
		}

		if errors.Is(err, io.EOF) && l.readBytes < l.minBytes {
			return 0, fmt.Errorf("%w (%d bytes)", errAttachmentTooShort, l.readBytes)
		}

		return 0, err
	}

	if l.hasLimit && int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}

	n, err := l.rc.Read(p)
	l.readBytes += int64(n)

	if l.hasLimit {
		l.remaining -= int64(n)
	}

	if errors.Is(err, io.EOF) && l.readBytes < l.minBytes {
		return n, fmt.Errorf("%w (%d bytes)", errAttachmentTooShort, l.readBytes)
	}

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

func isValidAttachmentPointer(ptr *signalpb.AttachmentPointer) bool {
	// Guard against signalmeow web.GetAttachment's off-by-one CDNHosts[cdnNumber]
	// index when cdnNumber == len(web.CDNHosts) (4) as well as unsupported CDNs.
	return ptr != nil &&
		(ptr.GetCdnId() != 0 || ptr.GetCdnKey() != "") &&
		len(ptr.GetKey()) == signalAttachmentKeyLen &&
		int64(ptr.GetCdnNumber()) < int64(len(web.CDNHosts))
}

func (r attachmentRef) valid() bool {
	return isValidAttachmentPointer(r.ptr)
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
	if !isValidAttachmentPointer(ptr) {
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

func withAttachmentSizeGuard(ctx context.Context, maxBytes int64) (context.Context, *attachmentSizeGuard) {
	// Always attach the guard (with wireLimit == 0 when maxBytes <= 0) so
	// signalAttachmentLimitTransport still enforces the minimum encrypted
	// attachment length before signalmeow's macAndAESDecrypt runs.
	guard := &attachmentSizeGuard{wireLimit: signalEncryptedWireLimit(maxBytes)}

	return context.WithValue(ctx, attachmentSizeGuardKey{}, guard), guard
}

func downloadSignalPointer(
	ctx context.Context,
	sm *signalmeow.Client,
	dlFn func(context.Context, *signalpb.AttachmentPointer) ([]byte, error),
	apiLogger *logrus.Entry,
	redactLogs *atomic.Int32,
	ptr *signalpb.AttachmentPointer,
) ([]byte, error) {
	if dlFn != nil {
		return dlFn(ctx, ptr)
	}

	if sm == nil {
		return nil, errors.New("signalclient: client not logged in")
	}

	configureSignalNetwork()

	if apiLogger != nil {
		zlog := newZerologger(apiLogger, redactLogs)
		ctx = zlog.WithContext(ctx)
	}

	return signalmeow.DownloadAttachmentWithPointer(ctx, ptr, nil, nil)
}

func (c *Client) downloadSignalPointerTracked(
	ctx context.Context,
	sm *signalmeow.Client,
	dlFn func(context.Context, *signalpb.AttachmentPointer) ([]byte, error),
	apiLogger *logrus.Entry,
	ptr *signalpb.AttachmentPointer,
	guard *attachmentSizeGuard,
) ([]byte, error) {
	hasBackend := dlFn != nil || sm != nil
	start := time.Now()

	data, err := downloadSignalPointer(ctx, sm, dlFn, apiLogger, &c.redactLogs, ptr)
	tooLarge := (guard != nil && guard.exceeded.Load()) || errors.Is(err, ErrAttachmentTooLarge)

	if tooLarge {
		err = ErrAttachmentTooLarge
		data = nil
	}

	if hasBackend {
		if tooLarge {
			c.recordAPICall(time.Since(start), nil)

			if entryEnabled(c.apiLogger, logrus.DebugLevel) {
				c.apiLogger.Debugf("DownloadAttachment #0 aborted (%s): %v", time.Since(start).Round(time.Millisecond), c.redactErr(err))
			}
		} else {
			c.logAPICall("DownloadAttachment", start, err)
		}
	}

	return data, err
}

// DownloadAttachmentMaxBytes downloads and decrypts the given Signal attachment
// from Signal's CDN, aborting before buffering oversized payloads when
// maxBytes > 0.
func (c *Client) DownloadAttachmentMaxBytes(ctx context.Context, att Attachment, maxBytes int64) ([]byte, error) {
	if !att.Downloadable() {
		return nil, ErrAttachmentNotDownloadable
	}

	declaredSize := max(int64(att.Size), int64(att.ref.ptr.GetSize()))
	if declaredSize > int64(math.MaxInt) {
		return nil, ErrAttachmentTooLarge
	}

	if maxBytes > 0 && declaredSize > maxBytes {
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

	ctx, stop := bindSessionContext(ctx, sessionCtx)
	defer stop()

	ctx, guard := withAttachmentSizeGuard(ctx, maxBytes)

	data, err := c.downloadSignalPointerTracked(ctx, sm, dlFn, apiLogger, att.ref.ptr, guard)
	if err != nil {
		return nil, err
	}

	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, ErrAttachmentTooLarge
	}

	return data, nil
}
