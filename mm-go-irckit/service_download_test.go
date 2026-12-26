package irckit

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/stretchr/testify/assert"
)

type mockAttachmentBridge struct {
	*replayTestBridge

	listFn     func(ctx context.Context, msgID string) ([]bridge.AttachmentInfo, error)
	downloadFn func(ctx context.Context, msgID string, index int) (bridge.AttachmentInfo, []byte, error)
}

func (m *mockAttachmentBridge) NormalizePostID(msgID string) string {
	return msgID
}

func (m *mockAttachmentBridge) ListAttachments(ctx context.Context, msgID string) ([]bridge.AttachmentInfo, error) {
	return m.listFn(ctx, msgID)
}

func (m *mockAttachmentBridge) DownloadAttachment(ctx context.Context, msgID string, index int) (bridge.AttachmentInfo, []byte, error) {
	return m.downloadFn(ctx, msgID, index)
}

func TestDownloadCommandUnsupportedAndHelpAndNilBridge(t *testing.T) {
	u, rc := newRecordingTestUserBridge(t, "", &replayTestBridge{})

	// Unsupported bridge reports clear error.
	downloadAttachmentCmd(u, u, []string{"@@abc"}, serviceMattermost)
	assert.Contains(t, rc.take(), "not supported by this service")

	// Nil bridge returns cleanly without panicking.
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(nil)
	u.eventLoopMutex.Unlock()
	downloadAttachmentCmd(u, u, []string{"@@abc"}, serviceWhatsApp)
	assert.Empty(t, rc.take())
}

func TestDownloadCommandListSaveAndMultiAttachment(t *testing.T) {
	dlDir := filepath.Join(t.TempDir(), "media-dl")
	cfgTOML := "ShortenThreadID = 5\n\n[media]\nDir = \"" + filepath.ToSlash(dlDir) + "\"\nMaxSize = \"1MB\"\n"

	base := &replayTestBridge{}
	br := &mockAttachmentBridge{
		replayTestBridge: base,
		listFn: func(_ context.Context, msgID string) ([]bridge.AttachmentInfo, error) {
			switch msgID {
			case "full-wa-id-1234567890":
				return []bridge.AttachmentInfo{
					{
						Index:       0,
						Filename:    "photo.jpg",
						ContentType: "image/jpeg",
						Size:        2048,
						URL:         "http://127.0.0.1:8080/media/tok1/photo.jpg",
					},
				}, nil
			case "multi-sig-id-1234567890":
				return []bridge.AttachmentInfo{
					{Index: 0, Filename: "one.txt", ContentType: "text/plain", Size: 100},
					{Index: 1, Filename: "two.png", ContentType: "image/png", Size: 4096},
				}, nil
			case "expired-id":
				return nil, bridge.ErrAttachmentExpired
			default:
				return nil, bridge.ErrAttachmentNotFound
			}
		},
		downloadFn: func(_ context.Context, msgID string, index int) (bridge.AttachmentInfo, []byte, error) {
			switch {
			case msgID == "full-wa-id-1234567890" && index == 0:
				return bridge.AttachmentInfo{
					Index:       0,
					Filename:    "photo.jpg",
					ContentType: "image/jpeg",
					Size:        2048,
					URL:         "http://127.0.0.1:8080/media/tok1/photo.jpg",
				}, []byte("jpeg-bytes"), nil
			case msgID == "multi-sig-id-1234567890" && index == 0:
				return bridge.AttachmentInfo{Index: 0, Filename: "one.txt", ContentType: "text/plain"}, []byte("hello-1"), nil
			case msgID == "multi-sig-id-1234567890" && index == 1:
				return bridge.AttachmentInfo{Index: 1, Filename: "two.png", ContentType: "image/png"}, []byte("png-2"), nil
			default:
				return bridge.AttachmentInfo{}, nil, bridge.ErrAttachmentNotFound
			}
		},
	}

	u, rc := newRecordingTestUserBridge(t, cfgTOML, base)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br)
	u.eventLoopMutex.Unlock()
	u.recordSeenID("ch1", "full-wa-id-1234567890", true)
	u.recordSeenID("ch1", "multi-sig-id-1234567890", true)

	// Help
	downloadAttachmentCmd(u, u, []string{"help"}, serviceWhatsApp)
	assert.Contains(t, rc.take(), "usage: DOWNLOAD <msgID>")

	// LIST resolves shortened ID.
	downloadAttachmentCmd(u, u, []string{"list", "@@full-"}, serviceWhatsApp)

	out := rc.take()
	assert.Contains(t, out, "[1]")
	assert.Contains(t, out, "photo.jpg")
	assert.Contains(t, out, "http://127.0.0.1:8080/media/tok1/photo.jpg")

	// Single-attachment DOWNLOAD saves to media.Dir with 0600 permissions.
	downloadAttachmentCmd(u, u, []string{"@@full-"}, serviceWhatsApp)

	out = rc.take()
	assert.Contains(t, out, "Saved attachment [1] to ")
	assert.Contains(t, out, "image/jpeg")
	assert.Contains(t, out, "URL: http://127.0.0.1:8080/media/tok1/photo.jpg")

	savedPath := filepath.Join(dlDir, "photo.jpg")

	data, err := os.ReadFile(savedPath)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, []byte("jpeg-bytes"), data)

	// Multi-attachment without selector prompts with list.
	downloadAttachmentCmd(u, u, []string{"@@multi"}, serviceSignal)

	out = rc.take()
	assert.Contains(t, out, "Message has 2 attachments")
	assert.Contains(t, out, "one.txt")
	assert.Contains(t, out, "two.png")

	// Invalid index reports clear error.
	downloadAttachmentCmd(u, u, []string{"@@multi", "9"}, serviceSignal)
	assert.Contains(t, rc.take(), "invalid attachment index")

	// DOWNLOAD <id> all saves both files.
	downloadAttachmentCmd(u, u, []string{"@@multi", "all"}, serviceSignal)

	out = rc.take()
	assert.True(t, strings.Contains(out, "one.txt") && strings.Contains(out, "two.png"))

	b1, err := os.ReadFile(filepath.Join(dlDir, "one.txt"))
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, []byte("hello-1"), b1)

	b2, err := os.ReadFile(filepath.Join(dlDir, "two.png"))
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, []byte("png-2"), b2)

	// Expired attachment error is formatted cleanly.
	downloadAttachmentCmd(u, u, []string{"expired-id"}, serviceSignal)
	assert.Contains(t, rc.take(), "expired")
}

func TestDownloadCommandWithoutMediaDirFallsBackToURL(t *testing.T) {
	base := &replayTestBridge{}
	br := &mockAttachmentBridge{
		replayTestBridge: base,
		listFn: func(_ context.Context, _ string) ([]bridge.AttachmentInfo, error) {
			return []bridge.AttachmentInfo{
				{
					Index:       0,
					Filename:    "clip.mp4",
					ContentType: "video/mp4",
					Size:        8192,
					URL:         "http://127.0.0.1:8080/media/tok2/clip.mp4",
				},
			}, nil
		},
		downloadFn: func(_ context.Context, _ string, _ int) (bridge.AttachmentInfo, []byte, error) {
			t.Fatal("DownloadAttachment should not be invoked when media.Dir is unset")

			return bridge.AttachmentInfo{}, nil, nil
		},
	}

	u, rc := newRecordingTestUserBridge(t, "", base)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br)
	u.eventLoopMutex.Unlock()
	downloadAttachmentCmd(u, u, []string{"msg1"}, serviceWhatsApp)

	out := rc.take()
	assert.Contains(t, out, "http://127.0.0.1:8080/media/tok2/clip.mp4")
	assert.Contains(t, out, "media.Dir is not configured")
}
