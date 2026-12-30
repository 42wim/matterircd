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
	"go.mau.fi/mautrix-signal/pkg/signalmeow/web"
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

	// Zeroed outer att.Size with ptr.Size > maxBytes still rejects before calling downloader.
	zeroedAtt := post.Attachments[0]
	zeroedAtt.Size = 0

	_, err = c.DownloadAttachmentMaxBytes(context.Background(), zeroedAtt, 100)
	if !errors.Is(err, ErrAttachmentTooLarge) || called {
		t.Fatalf("pointer size overflow: err=%v called=%v", err, called)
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

func TestAttachmentInvalidCDNNumberRejected(t *testing.T) {
	if len(web.CDNHosts) != 4 {
		t.Fatalf("unexpected web.CDNHosts length %d; update test bounds", len(web.CDNHosts))
	}

	key := sampleSignalAttachmentKey()
	validMaxCDN := uint32(3)
	offByOneCDN := uint32(4)
	outOfRangeCDN := uint32(9)

	dm := &signalpb.DataMessage{
		Timestamp: new(uint64(1712345678903)),
		Attachments: []*signalpb.AttachmentPointer{
			{
				AttachmentIdentifier: &signalpb.AttachmentPointer_CdnId{CdnId: 100},
				CdnNumber:            &validMaxCDN,
				Key:                  bytes.Clone(key),
			},
			{
				AttachmentIdentifier: &signalpb.AttachmentPointer_CdnId{CdnId: 101},
				CdnNumber:            &offByOneCDN,
				Key:                  bytes.Clone(key),
			},
			{
				AttachmentIdentifier: &signalpb.AttachmentPointer_CdnId{CdnId: 102},
				CdnNumber:            &outOfRangeCDN,
				Key:                  bytes.Clone(key),
			},
		},
	}

	post := dataMessageToChatMessage(dm, "conv-1", "sender-1", false, false)
	if len(post.Attachments) != 3 {
		t.Fatalf("expected 3 attachments, got %d", len(post.Attachments))
	}

	if !post.Attachments[0].Downloadable() {
		t.Fatalf("expected CdnNumber=%d to be downloadable", validMaxCDN)
	}

	if post.Attachments[1].Downloadable() {
		t.Fatalf("expected CdnNumber=%d (len(CDNHosts)) not to be downloadable", offByOneCDN)
	}

	if post.Attachments[2].Downloadable() {
		t.Fatalf("expected CdnNumber=%d not to be downloadable", outOfRangeCDN)
	}

	c := New(Credentials{})

	var called bool

	c.downloadAttachmentFunc = func(_ context.Context, _ *signalpb.AttachmentPointer) ([]byte, error) {
		called = true

		return []byte("unexpected"), nil
	}

	// Manually crafted attachmentRef with CdnNumber == len(CDNHosts) must also be rejected.
	crafted := Attachment{
		ID: "101",
		ref: attachmentRef{
			ptr: &signalpb.AttachmentPointer{
				AttachmentIdentifier: &signalpb.AttachmentPointer_CdnId{CdnId: 101},
				CdnNumber:            &offByOneCDN,
				Key:                  bytes.Clone(key),
			},
		},
	}

	for _, att := range []Attachment{post.Attachments[1], post.Attachments[2], crafted} {
		_, err := c.DownloadAttachmentMaxBytes(context.Background(), att, 1024)
		if !errors.Is(err, ErrAttachmentNotDownloadable) || called {
			t.Fatalf("expected ErrAttachmentNotDownloadable without downloader call, got err=%v called=%v", err, called)
		}
	}
}

func TestSignalAttachmentLimitTransportShortContentLengthRejected(t *testing.T) {
	// Content-Length < IV+MAC (48 bytes) must be rejected before reading body,
	// both when wireLimit > 0 and when wireLimit == 0 (maxBytes == 0).
	for _, wireLimit := range []int64{0, 1024} {
		for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
			for _, length := range []int{0, 16, 31, signalMinEncryptedAttachmentBytes - 1} {
				body := &signalCountingBody{data: bytes.Repeat([]byte("S"), length)}
				tr := newSignalTestLimitTransport(status, int64(length), body)
				guard := &attachmentSizeGuard{wireLimit: wireLimit}
				req, _ := http.NewRequestWithContext(
					context.WithValue(context.Background(), attachmentSizeGuardKey{}, guard),
					http.MethodGet,
					"https://cdn.signal.org/attachments/short",
					nil,
				)

				resp, err := tr.RoundTrip(req)
				if resp != nil {
					_ = resp.Body.Close()
				}

				if !errors.Is(err, errAttachmentTooShort) || body.reads != 0 {
					t.Fatalf("wireLimit=%d status=%d len=%d: got err=%v reads=%d, want errAttachmentTooShort with 0 reads",
						wireLimit, status, length, err, body.reads)
				}
			}
		}
	}
}

func TestSignalAttachmentLimitTransportShortChunkedAndPassthrough(t *testing.T) {
	// Chunked responses (Content-Length == -1) delivering < 48 bytes must fail at EOF.
	for _, wireLimit := range []int64{0, 1024} {
		for _, length := range []int{0, 10, 31, signalMinEncryptedAttachmentBytes - 1} {
			body := &signalCountingBody{data: bytes.Repeat([]byte("C"), length)}
			tr := newSignalTestLimitTransport(http.StatusOK, -1, body)
			guard := &attachmentSizeGuard{wireLimit: wireLimit}
			req, _ := http.NewRequestWithContext(
				context.WithValue(context.Background(), attachmentSizeGuardKey{}, guard),
				http.MethodGet,
				"https://cdn.signal.org/attachments/short-chunked",
				nil,
			)

			resp, err := tr.RoundTrip(req)
			if err != nil {
				t.Fatalf("chunked RoundTrip unexpected error: %v", err)
			}

			_, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			if !errors.Is(readErr, errAttachmentTooShort) {
				t.Fatalf("chunked wireLimit=%d len=%d: got err=%v, want errAttachmentTooShort", wireLimit, length, readErr)
			}
		}
	}

	// Unlimited download (wireLimit == 0) with >= 48 bytes passes through without truncation.
	validBody := &signalCountingBody{data: bytes.Repeat([]byte("V"), 2048)}
	tr := newSignalTestLimitTransport(http.StatusOK, -1, validBody)
	guard := &attachmentSizeGuard{wireLimit: 0}
	req, _ := http.NewRequestWithContext(
		context.WithValue(context.Background(), attachmentSizeGuardKey{}, guard),
		http.MethodGet,
		"https://cdn.signal.org/attachments/unlimited",
		nil,
	)

	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("unlimited RoundTrip unexpected error: %v", err)
	}

	got, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if readErr != nil || len(got) != 2048 {
		t.Fatalf("unlimited read failed: len=%d err=%v", len(got), readErr)
	}

	// 3xx redirects with a Location header and 0-byte body pass through so http.Client can follow them.
	redirBody := &signalCountingBody{}
	redirTr := &signalAttachmentLimitTransport{
		base: signalRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusFound,
				ContentLength: 0,
				Header:        http.Header{"Location": {"https://cdn2.signal.org/attachments/target"}},
				Body:          redirBody,
			}, nil
		}),
	}
	redirReq, _ := http.NewRequestWithContext(
		context.WithValue(context.Background(), attachmentSizeGuardKey{}, &attachmentSizeGuard{wireLimit: 1024}),
		http.MethodGet,
		"https://cdn.signal.org/attachments/redir",
		nil,
	)

	redirResp, err := redirTr.RoundTrip(redirReq)
	if err != nil || redirResp == nil {
		t.Fatalf("expected 302 redirect with Location passthrough, got resp=%v err=%v", redirResp, err)
	}

	_ = redirResp.Body.Close()

	// Unfollowed 3xx responses (300, 304, Location-less 302) reach signalmeow's decrypt path
	// and must still be rejected when shorter than 48 bytes.
	for _, status := range []int{http.StatusMultipleChoices, http.StatusNotModified, http.StatusFound} {
		unfollowedBody := &signalCountingBody{}
		unfollowedTr := newSignalTestLimitTransport(status, 0, unfollowedBody)
		unfollowedReq, _ := http.NewRequestWithContext(
			context.WithValue(context.Background(), attachmentSizeGuardKey{}, &attachmentSizeGuard{wireLimit: 1024}),
			http.MethodGet,
			"https://cdn.signal.org/attachments/unfollowed",
			nil,
		)

		unfollowedResp, unfollowedErr := unfollowedTr.RoundTrip(unfollowedReq)
		if unfollowedResp != nil {
			_ = unfollowedResp.Body.Close()
		}

		if !errors.Is(unfollowedErr, errAttachmentTooShort) {
			t.Fatalf("unfollowed status=%d: got err=%v, want errAttachmentTooShort", status, unfollowedErr)
		}
	}

	// Known Content-Length >= 48 that truncates to < 48 bytes before EOF must fail with errAttachmentTooShort.
	truncBody := &signalCountingBody{data: bytes.Repeat([]byte("T"), 10)}
	truncTr := newSignalTestLimitTransport(http.StatusOK, 100, truncBody)
	truncReq, _ := http.NewRequestWithContext(
		context.WithValue(context.Background(), attachmentSizeGuardKey{}, &attachmentSizeGuard{wireLimit: 1024}),
		http.MethodGet,
		"https://cdn.signal.org/attachments/truncated",
		nil,
	)

	truncResp, err := truncTr.RoundTrip(truncReq)
	if err != nil {
		t.Fatalf("truncated RoundTrip unexpected error: %v", err)
	}

	_, truncErr := io.ReadAll(truncResp.Body)
	_ = truncResp.Body.Close()

	if !errors.Is(truncErr, errAttachmentTooShort) {
		t.Fatalf("truncated known-Content-Length read: got err=%v, want errAttachmentTooShort", truncErr)
	}
}

func TestDownloadAttachmentUnlimitedAttachesSizeGuard(t *testing.T) {
	key := sampleSignalAttachmentKey()
	post := dataMessageToChatMessage(&signalpb.DataMessage{
		Timestamp: new(uint64(1712345678904)),
		Attachments: []*signalpb.AttachmentPointer{
			{
				AttachmentIdentifier: &signalpb.AttachmentPointer_CdnKey{CdnKey: "cdn-unlimited"},
				Key:                  bytes.Clone(key),
			},
		},
	}, "conv-1", "sender-1", false, false)

	c := New(Credentials{})

	var sawGuard bool

	c.downloadAttachmentFunc = func(ctx context.Context, _ *signalpb.AttachmentPointer) ([]byte, error) {
		guard, ok := ctx.Value(attachmentSizeGuardKey{}).(*attachmentSizeGuard)
		sawGuard = ok && guard != nil && guard.wireLimit == 0

		return []byte("ok"), nil
	}

	got, err := c.DownloadAttachment(context.Background(), post.Attachments[0])
	if err != nil || string(got) != "ok" || !sawGuard {
		t.Fatalf("DownloadAttachment unlimited guard check failed: got=%q err=%v sawGuard=%v", got, err, sawGuard)
	}
}
