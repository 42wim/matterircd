//go:build signal

package signalclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"go.mau.fi/mautrix-signal/pkg/signalmeow/protobuf/signalpb"
)

func sampleSignalAttachmentKey() []byte {
	return []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
}

func TestDataMessageAttachmentsExtraction(t *testing.T) {
	key := sampleSignalAttachmentKey()
	digest := []byte("digest-bytes")
	cdnNum := uint32(2)
	size := uint32(4096)
	fileName := "report.pdf"
	contentType := "application/pdf"

	dm := &signalpb.DataMessage{
		Timestamp: new(uint64(1712345678901)),
		Attachments: []*signalpb.AttachmentPointer{
			{
				AttachmentIdentifier: &signalpb.AttachmentPointer_CdnKey{CdnKey: "cdn-key-abc"},
				CdnNumber:            &cdnNum,
				Key:                  key,
				Digest:               digest,
				Size:                 &size,
				FileName:             &fileName,
				ContentType:          &contentType,
				Thumbnail:            []byte("large-thumbnail-should-not-be-kept"),
			},
			{
				AttachmentIdentifier: &signalpb.AttachmentPointer_CdnId{CdnId: 987654321},
				CdnNumber:            new(uint32(0)),
				Key:                  bytes.Clone(key),
				Digest:               bytes.Clone(digest),
				Size:                 new(uint32(1024)),
				Width:                new(uint32(1542)),
				Height:               new(uint32(2048)),
				ContentType:          new("image/png"),
			},
			{
				AttachmentIdentifier: &signalpb.AttachmentPointer_CdnKey{CdnKey: "short-key"},
				Key:                  []byte("too-short"),
			},
		},
	}

	post := dataMessageToChatMessage(dm, "conv-1", "sender-1", false, false)
	if len(post.Attachments) != 3 {
		t.Fatalf("expected 3 attachments, got %d", len(post.Attachments))
	}

	// Mutating source slices must not affect the retained cloned pointer.
	key[0] = 'X'
	digest[0] = 'Y'

	attKey := post.Attachments[0]
	wantKeyMeta := Attachment{ID: "cdn-key-abc", Filename: fileName, ContentType: contentType, Size: size}
	gotKeyMeta := Attachment{ID: attKey.ID, Filename: attKey.Filename, ContentType: attKey.ContentType, Size: attKey.Size, Width: attKey.Width, Height: attKey.Height}

	if gotKeyMeta != wantKeyMeta {
		t.Fatalf("unexpected CdnKey attachment metadata: got %+v, want %+v", gotKeyMeta, wantKeyMeta)
	}

	if !attKey.Downloadable() || len(attKey.ref.ptr.GetThumbnail()) != 0 {
		t.Fatal("expected CdnKey attachment to be downloadable without thumbnail bytes")
	}

	if attKey.ref.ptr.GetKey()[0] == 'X' || attKey.ref.ptr.GetDigest()[0] == 'Y' {
		t.Fatal("expected retained pointer key and digest to be cloned")
	}

	attID := post.Attachments[1]
	wantIDMeta := Attachment{ID: "987654321", ContentType: "image/png", Size: 1024, Width: 1542, Height: 2048}
	gotIDMeta := Attachment{ID: attID.ID, Filename: attID.Filename, ContentType: attID.ContentType, Size: attID.Size, Width: attID.Width, Height: attID.Height}

	if gotIDMeta != wantIDMeta || !attID.Downloadable() || attID.ref.ptr.GetCdnId() != 987654321 {
		t.Fatalf("unexpected CdnId attachment: %+v", attID)
	}

	if post.Attachments[2].Downloadable() {
		t.Fatal("expected attachment with invalid key length not to be downloadable")
	}
}

func TestDownloadAttachment(t *testing.T) {
	key := sampleSignalAttachmentKey()
	digest := []byte("digest-bytes")
	cdnNum := uint32(2)

	post := dataMessageToChatMessage(&signalpb.DataMessage{
		Timestamp: new(uint64(1712345678901)),
		Attachments: []*signalpb.AttachmentPointer{
			{
				AttachmentIdentifier: &signalpb.AttachmentPointer_CdnKey{CdnKey: "cdn-key-abc"},
				CdnNumber:            &cdnNum,
				Key:                  bytes.Clone(key),
				Digest:               bytes.Clone(digest),
				Size:                 new(uint32(512)),
			},
		},
	}, "conv-1", "sender-1", false, false)

	att := post.Attachments[0]
	c := New(Credentials{})

	// Non-downloadable attachment returns ErrAttachmentNotDownloadable.
	_, err := c.DownloadAttachment(context.Background(), Attachment{Filename: "plain.txt"})
	if !errors.Is(err, ErrAttachmentNotDownloadable) {
		t.Fatalf("expected ErrAttachmentNotDownloadable, got %v", err)
	}

	// Not-logged-in client returns error.
	_, err = c.DownloadAttachment(context.Background(), att)
	if err == nil {
		t.Fatal("expected error when client is not logged in")
	}

	// Injected downloader receives cloned pointer fields and returns payload.
	want := []byte("decrypted-pdf-bytes")
	c.downloadAttachmentFunc = func(_ context.Context, ptr *signalpb.AttachmentPointer) ([]byte, error) {
		if ptr.GetCdnKey() != "cdn-key-abc" || ptr.GetCdnNumber() != cdnNum || !bytes.Equal(ptr.GetKey(), key) || !bytes.Equal(ptr.GetDigest(), digest) {
			t.Fatalf("unexpected pointer passed to downloader: %+v", ptr)
		}

		return want, nil
	}

	got, err := c.DownloadAttachment(context.Background(), att)
	if err != nil {
		t.Fatalf("DownloadAttachment() unexpected error: %v", err)
	}

	if !bytes.Equal(got, want) {
		t.Fatalf("DownloadAttachment() = %q, want %q", got, want)
	}

	// Session context cancellation cancels in-flight downloads.
	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	c.Ctx = sessionCtx
	c.downloadAttachmentFunc = func(ctx context.Context, _ *signalpb.AttachmentPointer) ([]byte, error) {
		sessionCancel()
		<-ctx.Done()

		return nil, ctx.Err()
	}

	_, err = c.DownloadAttachment(context.Background(), att)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on session cancellation, got %v", err)
	}

	// Closing client rejects downloads even with downloader hook.
	c.Ctx = nil
	c.downloadAttachmentFunc = func(context.Context, *signalpb.AttachmentPointer) ([]byte, error) {
		return want, nil
	}
	c.closing.Store(true)

	_, err = c.DownloadAttachment(context.Background(), att)
	if err == nil {
		t.Fatal("expected error when client is closing")
	}
}

type signalRoundTripFunc func(*http.Request) (*http.Response, error)

func (f signalRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type signalCloseIdleRoundTripper struct {
	base   http.RoundTripper
	closed int
}

func (rt *signalCloseIdleRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return rt.base.RoundTrip(r)
}

func (rt *signalCloseIdleRoundTripper) CloseIdleConnections() {
	rt.closed++
}

type signalCountingBody struct {
	data  []byte
	pos   int
	reads int
}

func (b *signalCountingBody) Read(p []byte) (int, error) {
	b.reads++
	if b.pos >= len(b.data) {
		return 0, io.EOF
	}

	n := copy(p, b.data[b.pos:])
	b.pos += n

	return n, nil
}

func (b *signalCountingBody) Close() error { return nil }

type signalDummyRWC struct {
	signalCountingBody
}

func (d *signalDummyRWC) Write(p []byte) (int, error) {
	return len(p), nil
}

func TestDownloadAttachmentMaxBytes(t *testing.T) {
	key := sampleSignalAttachmentKey()
	post := dataMessageToChatMessage(&signalpb.DataMessage{
		Timestamp: new(uint64(1712345678902)),
		Attachments: []*signalpb.AttachmentPointer{
			{
				AttachmentIdentifier: &signalpb.AttachmentPointer_CdnKey{CdnKey: "cdn-big"},
				Key:                  bytes.Clone(key),
				Size:                 new(uint32(512)),
			},
			{
				AttachmentIdentifier: &signalpb.AttachmentPointer_CdnKey{CdnKey: "cdn-spoof"},
				Key:                  bytes.Clone(key),
				Size:                 new(uint32(0)),
			},
		},
	}, "conv-1", "sender-1", false, false)

	c := New(Credentials{})

	var called bool

	c.downloadAttachmentFunc = func(_ context.Context, _ *signalpb.AttachmentPointer) ([]byte, error) {
		called = true

		return bytes.Repeat([]byte("x"), 200), nil
	}

	// Declared att.Size > maxBytes rejects before calling downloader.
	_, err := c.DownloadAttachmentMaxBytes(context.Background(), post.Attachments[0], 100)
	if !errors.Is(err, ErrAttachmentTooLarge) || called {
		t.Fatalf("declared overflow: err=%v called=%v", err, called)
	}

	// Spoofed Size=0 with decrypted len > maxBytes returns ErrAttachmentTooLarge.
	_, err = c.DownloadAttachmentMaxBytes(context.Background(), post.Attachments[1], 100)
	if !errors.Is(err, ErrAttachmentTooLarge) || !called {
		t.Fatalf("post-decrypt overflow: err=%v called=%v", err, called)
	}

	// Exact limit succeeds.
	got, err := c.DownloadAttachmentMaxBytes(context.Background(), post.Attachments[1], 200)
	if err != nil || len(got) != 200 {
		t.Fatalf("exact limit: len=%d err=%v", len(got), err)
	}
}

func newSignalTestLimitTransport(status int, contentLength int64, body io.ReadCloser) *signalAttachmentLimitTransport {
	return &signalAttachmentLimitTransport{
		base: signalRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    status,
				ContentLength: contentLength,
				Body:          body,
			}, nil
		}),
	}
}

func TestSignalAttachmentLimitTransportContentLengthOverflow(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
		clBody := &signalCountingBody{data: bytes.Repeat([]byte("A"), 5000)}
		tr := newSignalTestLimitTransport(status, int64(len(clBody.data)), clBody)
		guard := &attachmentSizeGuard{wireLimit: 1024}
		req, _ := http.NewRequestWithContext(
			context.WithValue(context.Background(), attachmentSizeGuardKey{}, guard),
			http.MethodGet,
			"https://cdn.signal.org/attachments/1",
			nil,
		)

		resp, err := tr.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}

		if !errors.Is(err, ErrAttachmentTooLarge) || !guard.exceeded.Load() || clBody.reads != 0 {
			t.Fatalf("status=%d Content-Length check failed: err=%v exceeded=%v reads=%d", status, err, guard.exceeded.Load(), clBody.reads)
		}
	}
}

func TestSignalAttachmentLimitTransportChunkedOverflow(t *testing.T) {
	chunkBody := &signalCountingBody{data: bytes.Repeat([]byte("B"), 4096)}
	tr := newSignalTestLimitTransport(http.StatusOK, -1, chunkBody)
	guard := &attachmentSizeGuard{wireLimit: 1024}
	req, _ := http.NewRequestWithContext(
		context.WithValue(context.Background(), attachmentSizeGuardKey{}, guard),
		http.MethodGet,
		"https://cdn.signal.org/attachments/2",
		nil,
	)

	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("chunked RoundTrip unexpected error: %v", err)
	}
	defer resp.Body.Close()

	_, err = io.ReadAll(resp.Body)
	if !errors.Is(err, ErrAttachmentTooLarge) || !guard.exceeded.Load() || chunkBody.pos > 1025 {
		t.Fatalf("chunked limit failed: err=%v exceeded=%v readPos=%d", err, guard.exceeded.Load(), chunkBody.pos)
	}

	readsAfterTrip := chunkBody.reads

	var buf [8]byte

	_, err = resp.Body.Read(buf[:])
	if !errors.Is(err, ErrAttachmentTooLarge) || chunkBody.reads != readsAfterTrip {
		t.Fatalf("repeat read after overflow: err=%v reads=%d want=%d", err, chunkBody.reads, readsAfterTrip)
	}
}

func TestSignalAttachmentLimitTransportExactChunked(t *testing.T) {
	exactBody := &signalCountingBody{data: bytes.Repeat([]byte("C"), 1024)}
	tr := newSignalTestLimitTransport(http.StatusOK, -1, exactBody)
	guard := &attachmentSizeGuard{wireLimit: 1024}
	req, _ := http.NewRequestWithContext(
		context.WithValue(context.Background(), attachmentSizeGuardKey{}, guard),
		http.MethodGet,
		"https://cdn.signal.org/attachments/3",
		nil,
	)

	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("exact RoundTrip unexpected error: %v", err)
	}
	defer resp.Body.Close()

	got, err := io.ReadAll(resp.Body)
	if err != nil || len(got) != 1024 || guard.exceeded.Load() {
		t.Fatalf("exact chunked read failed: len=%d err=%v exceeded=%v", len(got), err, guard.exceeded.Load())
	}
}

func TestSignalAttachmentLimitTransportPassthroughAndCloseIdle(t *testing.T) {
	wsBody := &signalDummyRWC{}
	closeRT := &signalCloseIdleRoundTripper{
		base: signalRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost {
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: 8192,
					Body:          &signalCountingBody{data: bytes.Repeat([]byte("P"), 8192)},
				}, nil
			}

			return &http.Response{
				StatusCode:    http.StatusSwitchingProtocols,
				ContentLength: -1,
				Body:          wsBody,
			}, nil
		}),
	}

	tr := &signalAttachmentLimitTransport{base: closeRT}
	guard := &attachmentSizeGuard{wireLimit: 1024}
	ctx := context.WithValue(context.Background(), attachmentSizeGuardKey{}, guard)

	postReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://cdn.signal.org/upload", nil)

	postResp, err := tr.RoundTrip(postReq)
	if err != nil || postResp == nil {
		t.Fatalf("POST passthrough failed: resp=%v err=%v", postResp, err)
	}

	_ = postResp.Body.Close()

	wsReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://chat.signal.org/v1/websocket/", nil)

	wsResp, err := tr.RoundTrip(wsReq)
	if err != nil || wsResp == nil {
		t.Fatalf("101 passthrough failed: resp=%v err=%v", wsResp, err)
	}

	defer wsResp.Body.Close()

	if _, ok := wsResp.Body.(io.ReadWriteCloser); !ok {
		t.Fatalf("expected 101 response body to remain io.ReadWriteCloser, got %T", wsResp.Body)
	}

	tr.CloseIdleConnections()

	if closeRT.closed != 1 {
		t.Fatalf("expected CloseIdleConnections forwarded once, got %d", closeRT.closed)
	}
}
