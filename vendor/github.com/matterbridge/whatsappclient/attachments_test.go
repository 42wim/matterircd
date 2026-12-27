package whatsappclient

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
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
