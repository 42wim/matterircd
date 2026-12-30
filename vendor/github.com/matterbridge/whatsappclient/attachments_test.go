package whatsappclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestExtractMediaContentAttachments(t *testing.T) {
	mediaKey := []byte("media-key-32-bytes-0123456789abc")
	sha := []byte("plain-sha256")
	encSHA := []byte("enc-sha256")

	cases := []struct {
		name       string
		msg        *waE2E.Message
		wantType   whatsmeow.MediaType
		wantMIME   string
		wantFile   string
		wantCap    string
		wantBytes  uint64
		wantWidth  uint32
		wantHeight uint32
	}{
		{
			name: "image",
			msg: &waE2E.Message{
				ImageMessage: &waE2E.ImageMessage{
					Caption:       new("sunset"),
					Mimetype:      new("image/jpeg"),
					FileLength:    new(uint64(12345)),
					Width:         new(uint32(1204)),
					Height:        new(uint32(1600)),
					DirectPath:    new("/v/t62.7118-24/image1"),
					MediaKey:      bytes.Clone(mediaKey),
					FileSHA256:    bytes.Clone(sha),
					FileEncSHA256: bytes.Clone(encSHA),
				},
			},
			wantType:   whatsmeow.MediaImage,
			wantMIME:   "image/jpeg",
			wantCap:    "sunset",
			wantBytes:  12345,
			wantWidth:  1204,
			wantHeight: 1600,
		},
		{
			name: "video",
			msg: &waE2E.Message{
				VideoMessage: &waE2E.VideoMessage{
					Caption:       new("clip"),
					Mimetype:      new("video/mp4"),
					FileLength:    new(uint64(54321)),
					Width:         new(uint32(1920)),
					Height:        new(uint32(1080)),
					DirectPath:    new("/v/t62.7161-24/vid1"),
					MediaKey:      bytes.Clone(mediaKey),
					FileSHA256:    bytes.Clone(sha),
					FileEncSHA256: bytes.Clone(encSHA),
				},
			},
			wantType:   whatsmeow.MediaVideo,
			wantMIME:   "video/mp4",
			wantCap:    "clip",
			wantBytes:  54321,
			wantWidth:  1920,
			wantHeight: 1080,
		},
		{
			name: "document",
			msg: &waE2E.Message{
				DocumentMessage: &waE2E.DocumentMessage{
					Caption:       new("specs"),
					FileName:      new("spec.pdf"),
					Mimetype:      new("application/pdf"),
					FileLength:    new(uint64(9999)),
					DirectPath:    new("/v/t62.7119-24/doc1"),
					MediaKey:      bytes.Clone(mediaKey),
					FileSHA256:    bytes.Clone(sha),
					FileEncSHA256: bytes.Clone(encSHA),
				},
			},
			wantType:  whatsmeow.MediaDocument,
			wantMIME:  "application/pdf",
			wantFile:  "spec.pdf",
			wantCap:   "specs",
			wantBytes: 9999,
		},
		{
			name: "audio",
			msg: &waE2E.Message{
				AudioMessage: &waE2E.AudioMessage{
					Mimetype:      new("audio/ogg; codecs=opus"),
					FileLength:    new(uint64(4096)),
					DirectPath:    new("/v/t62.7117-24/aud1"),
					MediaKey:      bytes.Clone(mediaKey),
					FileSHA256:    bytes.Clone(sha),
					FileEncSHA256: bytes.Clone(encSHA),
				},
			},
			wantType:  whatsmeow.MediaAudio,
			wantMIME:  "audio/ogg; codecs=opus",
			wantBytes: 4096,
		},
		{
			name: "sticker",
			msg: &waE2E.Message{
				StickerMessage: &waE2E.StickerMessage{
					Mimetype:      new("image/webp"),
					FileLength:    new(uint64(2048)),
					Width:         new(uint32(512)),
					Height:        new(uint32(512)),
					DirectPath:    new("/v/t62.15575-24/stk1"),
					MediaKey:      bytes.Clone(mediaKey),
					FileSHA256:    bytes.Clone(sha),
					FileEncSHA256: bytes.Clone(encSHA),
				},
			},
			wantType:   whatsmeow.MediaImage,
			wantMIME:   "image/webp",
			wantBytes:  2048,
			wantWidth:  512,
			wantHeight: 512,
		},
	}

	c := New(Credentials{})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capText, atts, _ := extractMediaContent(tc.msg)
			if capText != tc.wantCap || len(atts) != 1 {
				t.Fatalf("extractMediaContent() = (%q, len=%d), want (%q, 1)", capText, len(atts), tc.wantCap)
			}

			att := atts[0]
			wantMeta := Attachment{
				Filename:    tc.wantFile,
				ContentType: tc.wantMIME,
				Size:        tc.wantBytes,
				Width:       tc.wantWidth,
				Height:      tc.wantHeight,
			}

			gotMeta := Attachment{
				Filename:    att.Filename,
				ContentType: att.ContentType,
				Size:        att.Size,
				Width:       att.Width,
				Height:      att.Height,
			}
			if gotMeta != wantMeta {
				t.Fatalf("unexpected attachment metadata: got %+v, want %+v", gotMeta, wantMeta)
			}

			if !att.Downloadable() {
				t.Fatal("expected attachment to be downloadable")
			}

			if gotType := whatsmeow.GetMediaType(att.ref.handle); gotType != tc.wantType {
				t.Fatalf("whatsmeow.GetMediaType() = %q, want %q", gotType, tc.wantType)
			}

			wantPayload := []byte("payload-" + tc.name)
			c.downloadAttachmentFunc = func(_ context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error) {
				if !bytes.Equal(msg.GetMediaKey(), mediaKey) || !bytes.Equal(msg.GetFileSHA256(), sha) || !bytes.Equal(msg.GetFileEncSHA256(), encSHA) {
					t.Fatal("unexpected media handle fields")
				}

				return wantPayload, nil
			}

			got, err := c.DownloadAttachment(context.Background(), att)
			if err != nil {
				t.Fatalf("DownloadAttachment() error: %v", err)
			}

			if !bytes.Equal(got, wantPayload) {
				t.Fatalf("DownloadAttachment() = %q, want %q", got, wantPayload)
			}
		})
	}
}

func TestDownloadAttachmentErrorsAndIsolation(t *testing.T) {
	c := New(Credentials{})

	// Attachment without DirectPath or without leading '/' is not downloadable.
	for _, path := range []string{"", "relative/path"} {
		_, atts, _ := extractMediaContent(&waE2E.Message{
			ImageMessage: &waE2E.ImageMessage{
				Mimetype:   new("image/png"),
				DirectPath: new(path),
			},
		})
		if len(atts) != 1 || atts[0].Downloadable() {
			t.Fatalf("expected DirectPath=%q not to be downloadable: %+v", path, atts)
		}

		_, err := c.DownloadAttachment(context.Background(), atts[0])
		if !errors.Is(err, ErrAttachmentNotDownloadable) {
			t.Fatalf("DirectPath=%q: expected ErrAttachmentNotDownloadable, got %v", path, err)
		}
	}

	// Mutating source protobuf slices after extraction does not affect retained handle.
	srcKey := []byte("media-key-32-bytes-0123456789abc")
	srcSHA := []byte("plain-sha256")
	srcEnc := []byte("enc-sha256")
	imgMsg := &waE2E.Message{
		ImageMessage: &waE2E.ImageMessage{
			Mimetype:      new("image/jpeg"),
			DirectPath:    new("/v/t62.7118-24/clone-check"),
			MediaKey:      srcKey,
			FileSHA256:    srcSHA,
			FileEncSHA256: srcEnc,
		},
	}

	_, validAtts, _ := extractMediaContent(imgMsg)
	srcKey[0] = 'X'
	srcSHA[0] = 'Y'
	srcEnc[0] = 'Z'

	if validAtts[0].ref.handle.GetMediaKey()[0] == 'X' ||
		validAtts[0].ref.handle.GetFileSHA256()[0] == 'Y' ||
		validAtts[0].ref.handle.GetFileEncSHA256()[0] == 'Z' {
		t.Fatal("expected retained media handle slices to be isolated from source protobuf")
	}

	// Logged-out / nil wa rejects downloads.
	_, err := c.DownloadAttachment(context.Background(), validAtts[0])
	if err == nil {
		t.Fatal("expected error when client is not logged in")
	}

	// Session context cancellation cancels in-flight downloads.
	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	c.Ctx = sessionCtx
	c.downloadAttachmentFunc = func(ctx context.Context, _ whatsmeow.DownloadableMessage) ([]byte, error) {
		sessionCancel()
		<-ctx.Done()

		return nil, ctx.Err()
	}

	_, err = c.DownloadAttachment(context.Background(), validAtts[0])
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on session cancellation, got %v", err)
	}

	// Closing client rejects downloads even with hook.
	c.Ctx = nil
	c.downloadAttachmentFunc = func(context.Context, whatsmeow.DownloadableMessage) ([]byte, error) {
		return []byte("nope"), nil
	}
	c.closing.Store(true)

	_, err = c.DownloadAttachment(context.Background(), validAtts[0])
	if err == nil {
		t.Fatal("expected error when client is closing")
	}
}

func makeMotionPhotoChildMessage(parentID string, mediaKey, sha, encSHA []byte) *waE2E.Message {
	return &waE2E.Message{
		MessageContextInfo: &waE2E.MessageContextInfo{
			MessageAssociation: &waE2E.MessageAssociation{
				AssociationType: waE2E.MessageAssociation_MOTION_PHOTO.Enum(),
				ParentMessageKey: &waCommon.MessageKey{
					ID: new(parentID),
				},
			},
		},
		AssociatedChildMessage: &waE2E.FutureProofMessage{
			Message: &waE2E.Message{
				VideoMessage: &waE2E.VideoMessage{
					Mimetype:                        new("video/mp4"),
					FileLength:                      new(uint64(1420 * 1024)),
					Width:                           new(uint32(1080)),
					Height:                          new(uint32(1440)),
					MotionPhotoPresentationOffsetMS: new(uint64(500)),
					DirectPath:                      new("/v/t62.7161-24/motion1"),
					MediaKey:                        bytes.Clone(mediaKey),
					FileSHA256:                      bytes.Clone(sha),
					FileEncSHA256:                   bytes.Clone(encSHA),
					ContextInfo: &waE2E.ContextInfo{
						PairedMediaType: waE2E.ContextInfo_MOTION_PHOTO_CHILD.Enum(),
					},
				},
			},
		},
	}
}

func TestMotionPhotoAssociatedChildMessageExtraction(t *testing.T) {
	c := New(Credentials{})
	mediaKey := []byte("media-key-32-bytes-0123456789abc")
	sha := []byte("plain-sha256")
	encSHA := []byte("enc-sha256")
	chatJID := types.NewJID("15551234567", types.DefaultUserServer)

	now := time.Now().Truncate(time.Second)

	c.handleMessageEvent(&events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chatJID, Sender: chatJID},
			ID:            "WA_MOTION_PARENT",
			Timestamp:     now,
		},
		Message: &waE2E.Message{
			ImageMessage: &waE2E.ImageMessage{
				Mimetype:      new("image/jpeg"),
				FileLength:    new(uint64(252 * 1024)),
				Width:         new(uint32(1536)),
				Height:        new(uint32(2040)),
				DirectPath:    new("/v/t62.7118-24/still1"),
				MediaKey:      bytes.Clone(mediaKey),
				FileSHA256:    bytes.Clone(sha),
				FileEncSHA256: bytes.Clone(encSHA),
				ContextInfo: &waE2E.ContextInfo{
					Expiration:      new(uint32(86400)),
					PairedMediaType: waE2E.ContextInfo_MOTION_PHOTO_PARENT.Enum(),
				},
			},
		},
	})

	parentMsg := <-c.MessageChan
	if parentMsg.Type != EventPosted || parentMsg.Post == nil || len(parentMsg.Post.Attachments) != 1 {
		t.Fatalf("unexpected parent event: %+v", parentMsg)
	}

	c.handleMessageEvent(&events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chatJID, Sender: chatJID},
			ID:            "WA_MOTION_CHILD",
			Timestamp:     now.Add(time.Second),
		},
		Message: makeMotionPhotoChildMessage("WA_MOTION_PARENT", mediaKey, sha, encSHA),
	})

	childMsg := <-c.MessageChan
	if childMsg.Type != EventPosted || childMsg.Post == nil || len(childMsg.Post.Attachments) != 1 {
		t.Fatalf("unexpected child event: %+v", childMsg)
	}

	att := childMsg.Post.Attachments[0]
	wantMeta := Attachment{
		Filename:    "motion-photo.mp4",
		ContentType: "video/mp4",
		Size:        1420 * 1024,
		Width:       1080,
		Height:      1440,
	}
	gotMeta := Attachment{
		Filename:    att.Filename,
		ContentType: att.ContentType,
		Size:        att.Size,
		Width:       att.Width,
		Height:      att.Height,
	}

	if gotMeta != wantMeta {
		t.Fatalf("unexpected motion photo metadata: got %+v, want %+v", gotMeta, wantMeta)
	}

	if !att.Downloadable() || whatsmeow.GetMediaType(att.ref.handle) != whatsmeow.MediaVideo {
		t.Fatalf("expected downloadable MediaVideo handle, got %+v", att)
	}

	if childMsg.Post.Quote == nil || childMsg.Post.Quote.ID != "WA_MOTION_PARENT" {
		t.Fatalf("expected Quote.ID=WA_MOTION_PARENT, got %+v", childMsg.Post.Quote)
	}

	if childMsg.Post.ExpiresInSeconds != 86400 {
		t.Fatalf("expected inherited ExpiresInSeconds=86400, got %d", childMsg.Post.ExpiresInSeconds)
	}
}

func TestMotionPhotoEdgeCasesAndNonMotionChildIgnored(t *testing.T) {
	c := New(Credentials{})
	mediaKey := []byte("media-key-32-bytes-0123456789abc")

	// Non-MP4 motion video uses extensionless base filename so downstream sanitizer picks .mov.
	movMsg := &waE2E.Message{
		VideoMessage: &waE2E.VideoMessage{
			Mimetype:   new("video/quicktime"),
			FileLength: new(uint64(512 * 1024)),
			DirectPath: new("/v/t62.7161-24/live1"),
			MediaKey:   bytes.Clone(mediaKey),
			ContextInfo: &waE2E.ContextInfo{
				PairedMediaType: waE2E.ContextInfo_MOTION_PHOTO_CHILD.Enum(),
			},
		},
	}

	movText, movAtts, _, movParentID := c.extractIncomingMessageContent("WA_LIVE_MOV", movMsg, movMsg)
	if movText != "" || movParentID != "" || len(movAtts) != 1 || movAtts[0].Filename != "motion-photo" {
		t.Fatalf("expected extensionless motion-photo filename for video/quicktime, got text=%q parent=%q atts=%+v", movText, movParentID, movAtts)
	}

	// Non-motion AssociatedChildMessage (e.g. HD dual upload) must be ignored.
	hdDup := &waE2E.Message{
		MessageContextInfo: &waE2E.MessageContextInfo{
			MessageAssociation: &waE2E.MessageAssociation{
				AssociationType: waE2E.MessageAssociation_HD_IMAGE_DUAL_UPLOAD.Enum(),
				ParentMessageKey: &waCommon.MessageKey{
					ID: new("WA_MOTION_PARENT"),
				},
			},
		},
		AssociatedChildMessage: &waE2E.FutureProofMessage{
			Message: &waE2E.Message{
				ImageMessage: &waE2E.ImageMessage{
					Mimetype:   new("image/jpeg"),
					DirectPath: new("/v/t62.7118-24/hd-dup"),
					MediaKey:   bytes.Clone(mediaKey),
				},
			},
		},
	}

	text, atts, _, parentID := c.extractIncomingMessageContent("WA_HD_CHILD", hdDup, hdDup)
	if text != "" || len(atts) != 0 || parentID != "" {
		t.Fatalf("expected HD dual-upload child to be ignored, got text=%q atts=%+v parentID=%q", text, atts, parentID)
	}

	// Nested DeviceSentMessage -> EphemeralMessage (association on intermediate layer) -> AssociatedChildMessage -> EphemeralMessage -> VideoMessage.
	innerChild := &waE2E.Message{
		AssociatedChildMessage: &waE2E.FutureProofMessage{
			Message: &waE2E.Message{
				EphemeralMessage: &waE2E.FutureProofMessage{
					Message: &waE2E.Message{
						VideoMessage: &waE2E.VideoMessage{
							Mimetype:   new("video/mp4; codecs=avc1.42E01E"),
							FileLength: new(uint64(640 * 1024)),
							DirectPath: new("/v/t62.7161-24/nested-motion"),
							MediaKey:   bytes.Clone(mediaKey),
						},
					},
				},
			},
		},
	}
	rawNested := &waE2E.Message{
		DeviceSentMessage: &waE2E.DeviceSentMessage{
			Message: &waE2E.Message{
				MessageContextInfo: &waE2E.MessageContextInfo{
					MessageAssociation: &waE2E.MessageAssociation{
						AssociationType: waE2E.MessageAssociation_MOTION_PHOTO.Enum(),
						ParentMessageKey: &waCommon.MessageKey{
							ID: new("WA_NESTED_PARENT"),
						},
					},
				},
				EphemeralMessage: &waE2E.FutureProofMessage{
					Message: innerChild,
				},
			},
		},
	}

	_, nestedAtts, _, nestedParent := c.extractIncomingMessageContent("WA_NESTED_CHILD", innerChild, rawNested)
	if len(nestedAtts) != 1 || nestedAtts[0].Filename != "motion-photo.mp4" || nestedParent != "WA_NESTED_PARENT" {
		t.Fatalf("unexpected nested motion photo extraction: parent=%q atts=%+v", nestedParent, nestedAtts)
	}

	// Association inside AssociatedChildMessage.Message.MessageContextInfo is also detected.
	innerAssocMsg := &waE2E.Message{
		AssociatedChildMessage: &waE2E.FutureProofMessage{
			Message: &waE2E.Message{
				MessageContextInfo: &waE2E.MessageContextInfo{
					MessageAssociation: &waE2E.MessageAssociation{
						AssociationType: waE2E.MessageAssociation_MOTION_PHOTO.Enum(),
						ParentMessageKey: &waCommon.MessageKey{
							ID: new("WA_INNER_PARENT"),
						},
					},
				},
				VideoMessage: &waE2E.VideoMessage{
					Mimetype:   new("video/mp4foo"),
					DirectPath: new("/v/t62.7161-24/inner-assoc"),
					MediaKey:   bytes.Clone(mediaKey),
				},
			},
		},
	}

	_, innerAtts, _, innerParent := c.extractIncomingMessageContent("WA_INNER_CHILD", innerAssocMsg, innerAssocMsg)
	if len(innerAtts) != 1 || innerAtts[0].Filename != "motion-photo" || innerParent != "WA_INNER_PARENT" {
		t.Fatalf("unexpected inner-assoc motion photo extraction: parent=%q atts=%+v", innerParent, innerAtts)
	}
}

type waRoundTripFunc func(*http.Request) (*http.Response, error)

func (f waRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type waCountingBody struct {
	data  []byte
	pos   int
	reads int
}

func (b *waCountingBody) Read(p []byte) (int, error) {
	b.reads++
	if b.pos >= len(b.data) {
		return 0, io.EOF
	}

	n := copy(p, b.data[b.pos:])
	b.pos += n

	return n, nil
}

func (b *waCountingBody) Close() error { return nil }

func TestDownloadAttachmentMaxBytesAndLimitTransport(t *testing.T) {
	c := New(Credentials{})
	mediaKey := []byte("media-key-32-bytes-0123456789abc")

	declaredBig := &waE2E.Message{
		DocumentMessage: &waE2E.DocumentMessage{
			Mimetype:   new("application/pdf"),
			FileName:   new("big.pdf"),
			FileLength: new(uint64(512)),
			DirectPath: new("/v/t62.7119-24/big"),
			MediaKey:   bytes.Clone(mediaKey),
		},
	}
	spoofZero := &waE2E.Message{
		DocumentMessage: &waE2E.DocumentMessage{
			Mimetype:   new("application/pdf"),
			FileName:   new("spoof.pdf"),
			FileLength: new(uint64(0)),
			DirectPath: new("/v/t62.7119-24/spoof"),
			MediaKey:   bytes.Clone(mediaKey),
		},
	}

	_, bigAtts, _, _ := c.extractIncomingMessageContent("WA_BIG", declaredBig, declaredBig)
	_, spoofAtts, _, _ := c.extractIncomingMessageContent("WA_SPOOF", spoofZero, spoofZero)

	var called bool

	c.downloadAttachmentFunc = func(_ context.Context, _ whatsmeow.DownloadableMessage) ([]byte, error) {
		called = true

		return bytes.Repeat([]byte("z"), 200), nil
	}

	_, err := c.DownloadAttachmentMaxBytes(context.Background(), bigAtts[0], 100)
	if !errors.Is(err, ErrAttachmentTooLarge) || called {
		t.Fatalf("declared overflow: err=%v called=%v", err, called)
	}

	_, err = c.DownloadAttachmentMaxBytes(context.Background(), spoofAtts[0], 100)
	if !errors.Is(err, ErrAttachmentTooLarge) || !called {
		t.Fatalf("post-decrypt overflow: err=%v called=%v", err, called)
	}

	got, err := c.DownloadAttachmentMaxBytes(context.Background(), spoofAtts[0], 200)
	if err != nil || len(got) != 200 {
		t.Fatalf("exact limit: len=%d err=%v", len(got), err)
	}

	// Transport aborts on Content-Length > wireLimit without reading body and cancels ctx.
	clBody := &waCountingBody{data: bytes.Repeat([]byte("A"), 2048)}
	trCL := &whatsappAttachmentLimitTransport{
		base: waRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(clBody.data)),
				Body:          clBody,
			}, nil
		}),
	}

	dlCtx, dlCancel := context.WithCancel(context.Background())
	guardCL := &attachmentSizeGuard{wireLimit: 256, cancel: dlCancel}
	reqCL, _ := http.NewRequestWithContext(context.WithValue(dlCtx, attachmentSizeGuardKey{}, guardCL), http.MethodGet, "https://mmg.whatsapp.net/v/1", nil)

	respCL, err := trCL.RoundTrip(reqCL)
	if respCL != nil {
		_ = respCL.Body.Close()
	}

	if !errors.Is(err, ErrAttachmentTooLarge) || !guardCL.exceeded.Load() || dlCtx.Err() == nil || clBody.reads != 0 {
		t.Fatalf("Content-Length check failed: err=%v exceeded=%v ctxErr=%v reads=%d", err, guardCL.exceeded.Load(), dlCtx.Err(), clBody.reads)
	}

	// Chunked body exceeding wireLimit stops at wireLimit+1 and cancels ctx.
	chunkBody := &waCountingBody{data: bytes.Repeat([]byte("B"), 2048)}
	trChunk := &whatsappAttachmentLimitTransport{
		base: waRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: -1,
				Body:          chunkBody,
			}, nil
		}),
	}

	chunkCtx, chunkCancel := context.WithCancel(context.Background())
	guardChunk := &attachmentSizeGuard{wireLimit: 256, cancel: chunkCancel}
	reqChunk, _ := http.NewRequestWithContext(context.WithValue(chunkCtx, attachmentSizeGuardKey{}, guardChunk), http.MethodGet, "https://mmg.whatsapp.net/v/2", nil)

	respChunk, err := trChunk.RoundTrip(reqChunk)
	if err != nil {
		t.Fatalf("chunked RoundTrip unexpected error: %v", err)
	}
	defer respChunk.Body.Close()

	_, err = io.ReadAll(respChunk.Body)
	if !errors.Is(err, ErrAttachmentTooLarge) || !guardChunk.exceeded.Load() || chunkCtx.Err() == nil || chunkBody.pos > 257 {
		t.Fatalf("chunked limit failed: err=%v exceeded=%v ctxErr=%v pos=%d", err, guardChunk.exceeded.Load(), chunkCtx.Err(), chunkBody.pos)
	}

	// Exact-limit chunked body and POST requests succeed unimpeded.
	exactBody := &waCountingBody{data: bytes.Repeat([]byte("C"), 256)}
	trExact := &whatsappAttachmentLimitTransport{
		base: waRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: -1,
				Body:          exactBody,
			}, nil
		}),
	}

	exactCtx, exactCancel := context.WithCancel(context.Background())
	defer exactCancel()

	guardExact := &attachmentSizeGuard{wireLimit: 256, cancel: exactCancel}
	reqExact, _ := http.NewRequestWithContext(context.WithValue(exactCtx, attachmentSizeGuardKey{}, guardExact), http.MethodGet, "https://mmg.whatsapp.net/v/3", nil)

	respExact, err := trExact.RoundTrip(reqExact)
	if err != nil {
		t.Fatalf("exact RoundTrip unexpected error: %v", err)
	}
	defer respExact.Body.Close()

	gotExact, err := io.ReadAll(respExact.Body)
	if err != nil || len(gotExact) != 256 || guardExact.exceeded.Load() {
		t.Fatalf("exact chunked read failed: len=%d err=%v exceeded=%v", len(gotExact), err, guardExact.exceeded.Load())
	}
}
