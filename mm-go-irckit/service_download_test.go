package irckit

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/stretchr/testify/assert"
)

type mockAttachmentBridge struct {
	*replayTestBridge

	listFn     func(ctx context.Context, msgID string) ([]bridge.AttachmentInfo, error)
	downloadFn func(ctx context.Context, msgID string, index int) (bridge.AttachmentInfo, []byte, error)
	threadEvs  []*bridge.Event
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

func (m *mockAttachmentBridge) GetPostThread(_ context.Context, _ string) []*bridge.Event {
	return m.threadEvs
}

func TestDownloadCommandUnsupportedHelpDispatchAndNilBridge(t *testing.T) {
	u, rc := newRecordingTestUserBridge(t, "", &replayTestBridge{protocol: serviceMattermost})

	// Unsupported bridge reports clear error.
	downloadAttachmentCmd(u, u, []string{"@@abc"}, serviceMattermost)
	assert.Contains(t, rc.take(), "not supported by this service")

	// handleServiceBot enforces maxParams: 2 and routes 0-arg download to help.
	u.handleServiceBot(serviceMattermost, u, "download @@id 1 2")
	assert.Contains(t, rc.take(), "download takes at most 2 arguments")

	// Nil bridge returns cleanly without panicking.
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(nil)
	u.eventLoopMutex.Unlock()
	downloadAttachmentCmd(u, u, []string{"@@abc"}, serviceWhatsApp)
	assert.Empty(t, rc.take())
}

func newDownloadTestBridge(base *replayTestBridge, oversizedCalls *atomic.Int32) *mockAttachmentBridge {
	return &mockAttachmentBridge{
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
					{Index: 0, Filename: "one.txt", ContentType: "text/plain", Size: 0},
					{Index: 1, Filename: "two.png", ContentType: "image/png", Size: 4096},
				}, nil
			case "huge-id":
				return []bridge.AttachmentInfo{
					{Index: 0, Filename: "huge.bin", ContentType: "application/octet-stream", Size: 5 * 1024 * 1024},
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
				return bridge.AttachmentInfo{Index: 0, Filename: "one.txt", ContentType: "text/plain"}, []byte{}, nil
			case msgID == "multi-sig-id-1234567890" && index == 1:
				return bridge.AttachmentInfo{Index: 1, Filename: "two.png", ContentType: "image/png"}, []byte("png-2"), nil
			case msgID == "huge-id":
				oversizedCalls.Add(1)

				return bridge.AttachmentInfo{}, nil, nil
			default:
				return bridge.AttachmentInfo{}, nil, bridge.ErrAttachmentNotFound
			}
		},
	}
}

func TestDownloadCommandListSaveMultiAndZeroByte(t *testing.T) {
	dlDir := filepath.Join(t.TempDir(), "media-dl")
	cfgTOML := "ShortenThreadID = 5\n\n[media]\nDir = \"" + filepath.ToSlash(dlDir) + "\"\nMaxSize = \"1MB\"\n"

	var oversizedCalls atomic.Int32

	base := &replayTestBridge{}
	br := newDownloadTestBridge(base, &oversizedCalls)

	u, rc := newRecordingTestUserBridge(t, cfgTOML, base)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br)
	u.eventLoopMutex.Unlock()
	u.recordSeenID("ch1", "full-wa-id-1234567890", true)
	u.recordSeenID("ch1", "multi-sig-id-1234567890", true)

	// Help and 0-arg usage.
	downloadAttachmentCmd(u, u, []string{"help"}, serviceWhatsApp)
	assert.Contains(t, rc.take(), "usage: DOWNLOAD <msgID>")

	downloadAttachmentCmd(u, u, nil, serviceWhatsApp)
	assert.Contains(t, rc.take(), "usage: DOWNLOAD <msgID>")

	// LIST resolves shortened ID (with ellipsis).
	downloadAttachmentCmd(u, u, []string{"list", "@@full-…"}, serviceWhatsApp)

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

	info, err := os.Stat(savedPath)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	data, err := os.ReadFile(savedPath)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, []byte("jpeg-bytes"), data)

	// Multi-attachment without selector prompts with list; invalid indices rejected.
	downloadAttachmentCmd(u, u, []string{"@@multi"}, serviceSignal)

	out = rc.take()
	assert.Contains(t, out, "Message has 2 attachments")
	assert.Contains(t, out, "one.txt")
	assert.Contains(t, out, "two.png")

	for _, badIdx := range []string{"0", "-1", "9"} {
		downloadAttachmentCmd(u, u, []string{"@@multi", badIdx}, serviceSignal)
		assert.Contains(t, rc.take(), "invalid attachment index")
	}

	// DOWNLOAD <id> all saves both files, reporting "0 Bytes" for empty file.
	downloadAttachmentCmd(u, u, []string{"@@multi", "all"}, serviceSignal)

	out = rc.take()
	assert.True(t, strings.Contains(out, "one.txt") && strings.Contains(out, "two.png"))
	assert.Contains(t, out, "0 Bytes")

	// Declared oversized attachment is rejected BEFORE invoking DownloadAttachment.
	downloadAttachmentCmd(u, u, []string{"huge-id"}, serviceSignal)
	assert.Contains(t, rc.take(), "media.MaxSize")
	assert.Equal(t, int32(0), oversizedCalls.Load())

	// Expired attachment error is formatted cleanly.
	downloadAttachmentCmd(u, u, []string{"expired-id"}, serviceSignal)
	assert.Contains(t, rc.take(), "expired")
}

func TestDownloadCommandWithoutMediaDirAndMixedURLs(t *testing.T) {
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
				{
					Index:       1,
					Filename:    "local-only.bin",
					ContentType: "application/octet-stream",
					Size:        1024,
					URL:         "",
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

	downloadAttachmentCmd(u, u, []string{"msg1", "all"}, serviceWhatsApp)

	out := rc.take()
	assert.Contains(t, out, "http://127.0.0.1:8080/media/tok2/clip.mp4")
	assert.Contains(t, out, "1 selected attachment(s) have no HTTP URL")
}

func TestDownloadCommandCanceledOnLogoutAndDetailsFiles(t *testing.T) {
	dlDir := filepath.Join(t.TempDir(), "logout-dl")
	cfgTOML := "[media]\nDir = \"" + filepath.ToSlash(dlDir) + "\"\n"

	started := make(chan struct{})
	canceled := make(chan struct{})

	base := &replayTestBridge{}
	br := &mockAttachmentBridge{
		replayTestBridge: base,
		listFn: func(_ context.Context, _ string) ([]bridge.AttachmentInfo, error) {
			return []bridge.AttachmentInfo{
				{Index: 0, Filename: "secret.jpg", ContentType: "image/jpeg", Size: 128},
			}, nil
		},
		downloadFn: func(ctx context.Context, _ string, _ int) (bridge.AttachmentInfo, []byte, error) {
			close(started)
			<-ctx.Done()
			close(canceled)

			return bridge.AttachmentInfo{}, nil, ctx.Err()
		},
		threadEvs: []*bridge.Event{
			{
				Data: &bridge.ChannelMessageEvent{
					ChannelID: "ch1",
					Sender:    &bridge.UserInfo{Nick: "alice", User: "u1"},
					CreateAt:  1700000000000,
					Files: []*bridge.File{
						nil,
						{Name: "pic.png", MimeType: "image/png", Size: 2048, URL: "http://127.0.0.1:8080/media/t/pic.png"},
					},
				},
			},
		},
	}

	u, rc := newRecordingTestUserBridge(t, cfgTOML, base)
	sessionCtx, sessionCancel := context.WithCancel(context.Background())

	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br)
	u.sessionCtx = sessionCtx
	u.sessionCancel = sessionCancel
	u.eventLoopMutex.Unlock()

	// DETAILS renders file-only messages and safely skips nil files.
	details(u, u, []string{"p1"}, serviceWhatsApp)

	detailOut := rc.take()
	assert.Contains(t, detailOut, "pic.png")
	assert.Contains(t, detailOut, "http://127.0.0.1:8080/media/t/pic.png")

	// Session logout cancels in-flight download without writing to disk or replying.
	done := make(chan struct{})

	go func() {
		defer close(done)

		downloadAttachmentCmd(u, u, []string{"msg1"}, serviceWhatsApp)
	}()

	<-started

	u.eventLoopMutex.Lock()
	u.setBridgeLocked(nil)
	u.eventLoopMutex.Unlock()
	sessionCancel()

	<-canceled
	<-done

	assert.Empty(t, rc.take())

	_, statErr := os.Stat(filepath.Join(dlDir, "secret.jpg"))
	assert.True(t, os.IsNotExist(statErr))
}
