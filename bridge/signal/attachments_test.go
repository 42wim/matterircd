//go:build signal

package signal

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/media"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/signalclient"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func newTestSignalForAttachments(t *testing.T, tomlCfg ...string) (*Signal, *signalclient.Client) {
	t.Helper()
	initLogger(&config.RuntimeConfig{})

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")
	if len(tomlCfg) > 0 && tomlCfg[0] != "" {
		err := os.WriteFile(cfgPath, []byte(tomlCfg[0]), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-signal-att", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	sc := signalclient.New(signalclient.Credentials{})
	sc.User = &signalclient.User{ACI: "aci-me", ProfileName: "Me", Me: true}
	sc.CacheUser(sc.User)

	metaCache, _ := lru.New[string, msgMeta](64)
	lastSent, _ := lru.New[string, lastSentEntry](16)

	s := &Signal{
		sc:               sc,
		cfg:              cfg,
		ctx:              ctx,
		cancel:           cancel,
		done:             make(chan struct{}),
		eventChan:        make(chan *bridge.Event, 32),
		msgMetaCache:     metaCache,
		msgLastSentCache: lastSent,
		history:          newHistoryStore(50),
		lastTyping:       make(map[string]time.Time),
		chanByID:         make(map[string]string),
		idByChan:         make(map[string]string),
		nickByACI:        make(map[string]string),
		aciByNick:        make(map[string]string),
		realByACI:        make(map[string]string),
		fallbackNicks:    make(map[string]string),
		groupSnapshots:   make(map[string]*signalclient.Group),
	}
	s.initialLoginDone.Store(true)

	return s, sc
}

func drainSignalEvents(ch <-chan *bridge.Event) []*bridge.Event {
	var out []*bridge.Event

	for {
		select {
		case ev := <-ch:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func doSignalMediaGet(t *testing.T, rawURL string) (int, http.Header, []byte) {
	t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	return resp.StatusCode, resp.Header.Clone(), body
}

func newSignalTestMediaManager(t *testing.T) (*media.Manager, string) {
	t.Helper()

	mgr := media.NewManager(nil)
	t.Cleanup(mgr.Stop)

	ts := httptest.NewServer(mgr)
	t.Cleanup(ts.Close)

	mgr.Configure(config.MediaConfig{
		Enabled:         true,
		BaseURL:         ts.URL,
		TTL:             time.Hour,
		MaxSize:         1024 * 1024,
		MaxCacheEntries: 32,
		MaxCacheBytes:   4 * 1024 * 1024,
	})

	return mgr, ts.URL
}

func mustSignalFileEventURL(t *testing.T, ev *bridge.Event) string {
	t.Helper()

	fe, ok := ev.Data.(*bridge.FileEvent)
	if !ok || len(fe.Files) == 0 {
		t.Fatalf("expected *bridge.FileEvent with at least 1 file, got %#v", ev.Data)
	}

	return fe.Files[0].URL
}

func mustSignalChannelMessageEvent(t *testing.T, ev *bridge.Event) *bridge.ChannelMessageEvent {
	t.Helper()

	chEv, ok := ev.Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected *bridge.ChannelMessageEvent, got %T", ev.Data)
	}

	return chEv
}

func payloadSize(b []byte) uint32 {
	return uint32(min(len(b), math.MaxUint32)) //nolint:gosec // Clamped to [0, math.MaxUint32].
}

func TestSignalAttachmentHTTPProxyHistorySearchAndDownload(t *testing.T) {
	s, sc := newTestSignalForAttachments(t)
	sc.CacheUser(&signalclient.User{ACI: "aci-alice", ProfileName: "Alice"})

	mgr, baseURL := newSignalTestMediaManager(t)
	s.SetMediaRegistrar(mgr)

	payload := []byte("\x89PNG\r\n\x1a\nsignal-image-bytes")

	var dlCalls atomic.Int32

	s.isAttachmentDownloadableFn = func(_ signalclient.Attachment) bool { return true }
	s.downloadAttachmentFn = func(_ context.Context, _ signalclient.Attachment) ([]byte, error) {
		dlCalls.Add(1)

		return payload, nil
	}

	const (
		convID = "grp-1"
		ts1    = uint64(1700000001000)
	)

	// Attachment-only group post must emit only a FileEvent live, store Files in history,
	// and preserve searchable/quotable filename metadata.
	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPosted,
		Post: &signalclient.ChatMessage{
			Timestamp: ts1,
			ConvID:    convID,
			IsGroup:   true,
			SenderACI: "aci-alice",
			Attachments: []signalclient.Attachment{{
				ID:          "cdn-1",
				Filename:    "quarterly-chart.png",
				ContentType: "image/png",
				Size:        payloadSize(payload),
				Width:       1542,
				Height:      2048,
			}},
		},
	})

	evs := drainSignalEvents(s.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 FileEvent for attachment-only message, got %d", len(evs))
	}

	fe, ok := evs[0].Data.(*bridge.FileEvent)
	if !ok {
		t.Fatalf("expected *bridge.FileEvent, got %T", evs[0].Data)
	}

	msgID := encodeSignalID(convID, "aci-alice", ts1)
	assert.Equal(t, msgID, fe.MessageID)
	assert.Equal(t, "G", fe.ChannelType)

	if len(fe.Files) != 1 {
		t.Fatalf("expected 1 file, got %d", len(fe.Files))
	}

	assert.True(t, strings.HasPrefix(fe.Files[0].URL, baseURL+"/media/"), "got URL %q", fe.Files[0].URL)
	assert.Equal(t, 1542, fe.Files[0].Width)
	assert.Equal(t, 2048, fe.Files[0].Height)

	status, hdr, body := doSignalMediaGet(t, fe.Files[0].URL)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, payload, body)
	assert.Equal(t, "image/png", hdr.Get("Content-Type"))
	assert.Equal(t, int32(1), dlCalls.Load())

	// History, thread (DETAILS), SearchPosts, and GetPost must all see the attachment.
	threadEvs := s.GetPostThread(context.Background(), msgID)
	if len(threadEvs) != 1 {
		t.Fatalf("expected 1 thread event, got %d", len(threadEvs))
	}

	chHist := mustSignalChannelMessageEvent(t, threadEvs[0])
	if len(chHist.Files) != 1 {
		t.Fatalf("expected 1 file in history, got %d", len(chHist.Files))
	}

	assert.Equal(t, fe.Files[0].URL, chHist.Files[0].URL)
	assert.Equal(t, 1542, chHist.Files[0].Width)
	assert.Equal(t, 2048, chHist.Files[0].Height)

	searchEvs := s.SearchPosts(context.Background(), "quarterly-chart")
	assert.Len(t, searchEvs, 1)

	quoted, err := s.GetPost(context.Background(), convID, msgID)
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, quoted.Text, "quarterly-chart.png")
	assert.Contains(t, quoted.Text, "1542x2048")

	// ListAttachments and DownloadAttachment accept @@-prefixed and uppercase IDs.
	infos, err := s.ListAttachments(context.Background(), "@@"+strings.ToUpper(msgID))
	if err != nil {
		t.Fatal(err)
	}

	if len(infos) != 1 {
		t.Fatalf("expected 1 listed attachment, got %d", len(infos))
	}

	assert.Equal(t, fe.Files[0].URL, infos[0].URL)
	assert.Equal(t, 1542, infos[0].Width)
	assert.Equal(t, 2048, infos[0].Height)

	info, gotData, err := s.DownloadAttachment(context.Background(), "@@"+msgID, 0)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "quarterly-chart.png", info.Filename)
	assert.Equal(t, 1542, info.Width)
	assert.Equal(t, 2048, info.Height)
	assert.Equal(t, payload, gotData)
	assert.Equal(t, int32(2), dlCalls.Load())

	// Caption + attachment in a DM emits DirectMessageEvent (without Files) followed by FileEvent (ChannelType "D").
	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPosted,
		Post: &signalclient.ChatMessage{
			Timestamp: ts1 + 1000,
			ConvID:    "aci-alice",
			IsGroup:   false,
			SenderACI: "aci-alice",
			Text:      "look at this",
			Attachments: []signalclient.Attachment{{
				ID:          "cdn-2",
				Filename:    "photo.jpg",
				ContentType: "image/jpeg",
				Size:        payloadSize(payload),
			}},
		},
	})

	evs = drainSignalEvents(s.eventChan)
	if len(evs) != 2 {
		t.Fatalf("expected 2 events (DirectMessageEvent + FileEvent), got %d", len(evs))
	}

	dmEv, ok := evs[0].Data.(*bridge.DirectMessageEvent)
	if !ok {
		t.Fatalf("expected *bridge.DirectMessageEvent first, got %T", evs[0].Data)
	}

	assert.Equal(t, "look at this", dmEv.Text)
	assert.Empty(t, dmEv.Files)

	dmFileEv, ok := evs[1].Data.(*bridge.FileEvent)
	if !ok {
		t.Fatalf("expected *bridge.FileEvent second, got %T", evs[1].Data)
	}

	assert.Equal(t, "D", dmFileEv.ChannelType)
	assert.NotNil(t, dmFileEv.Receiver)
	assert.True(t, dmFileEv.Receiver.Me)
	assert.Len(t, dmFileEv.Files, 1)
}

func TestSignalAttachmentDisabledServerNonDownloadableAndMixed(t *testing.T) {
	s, sc := newTestSignalForAttachments(t)
	sc.CacheUser(&signalclient.User{ACI: "aci-alice", ProfileName: "Alice"})

	payload := []byte("document-bytes")
	s.downloadAttachmentFn = func(_ context.Context, _ signalclient.Attachment) ([]byte, error) {
		return payload, nil
	}

	// Disabled media server keeps inline [attachment: ...] metadata while /msg download still works.
	disabledMgr := media.NewManager(nil)
	defer disabledMgr.Stop()

	s.SetMediaRegistrar(disabledMgr)
	s.isAttachmentDownloadableFn = func(a signalclient.Attachment) bool {
		return a.Filename != "inline-only.bin"
	}

	const (
		convID = "grp-1"
		ts1    = uint64(1700000010000)
	)

	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPosted,
		Post: &signalclient.ChatMessage{
			Timestamp: ts1,
			ConvID:    convID,
			IsGroup:   true,
			SenderACI: "aci-alice",
			Attachments: []signalclient.Attachment{{
				ID:          "cdn-disabled",
				Filename:    "report.pdf",
				ContentType: "application/pdf",
				Size:        payloadSize(payload),
			}},
		},
	})

	evs := drainSignalEvents(s.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 inline ChannelMessageEvent when media disabled, got %d", len(evs))
	}

	chEv := mustSignalChannelMessageEvent(t, evs[0])
	assert.Contains(t, chEv.Text, "report.pdf")

	disabledID := encodeSignalID(convID, "aci-alice", ts1)

	_, got, err := s.DownloadAttachment(context.Background(), disabledID, 0)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, payload, got)

	// Enabled media server with mixed attachments: non-downloadable stays inline, downloadable becomes FileEvent.
	enabledMgr, baseURL := newSignalTestMediaManager(t)
	s.SetMediaRegistrar(enabledMgr)

	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPosted,
		Post: &signalclient.ChatMessage{
			Timestamp: ts1 + 1000,
			ConvID:    convID,
			IsGroup:   true,
			SenderACI: "aci-alice",
			Attachments: []signalclient.Attachment{
				{ID: "cdn-no", Filename: "inline-only.bin", ContentType: "application/octet-stream", Size: 10},
				{ID: "cdn-yes", Filename: "playable.mp4", ContentType: "video/mp4", Size: payloadSize(payload)},
			},
		},
	})

	evs = drainSignalEvents(s.eventChan)
	if len(evs) != 2 {
		t.Fatalf("expected 2 events for mixed attachments, got %d", len(evs))
	}

	mixedMsg := mustSignalChannelMessageEvent(t, evs[0])
	assert.Contains(t, mixedMsg.Text, "inline-only.bin")
	assert.NotContains(t, mixedMsg.Text, "playable.mp4")

	mixedURL := mustSignalFileEventURL(t, evs[1])
	assert.True(t, strings.HasPrefix(mixedURL, baseURL+"/media/"))

	mixedID := encodeSignalID(convID, "aci-alice", ts1+1000)

	_, _, err = s.DownloadAttachment(context.Background(), mixedID, 0)
	if !errors.Is(err, bridge.ErrAttachmentNotAvailable) {
		t.Fatalf("expected ErrAttachmentNotAvailable for non-downloadable item, got %v", err)
	}

	// Empty message ID must not mint an untrackable HTTP token.
	files, fallback := s.registerAttachments("", []signalclient.Attachment{{Filename: "anon.png", Size: 5}}, time.Time{})
	assert.Empty(t, files)
	assert.Len(t, fallback, 1)
}

func TestSignalAttachmentEditPreservesAndDeleteRevokes(t *testing.T) {
	s, sc := newTestSignalForAttachments(t)
	sc.CacheUser(&signalclient.User{ACI: "aci-alice", ProfileName: "Alice"})

	mgr, _ := newSignalTestMediaManager(t)
	s.SetMediaRegistrar(mgr)

	payload := []byte("editable-caption-image")
	s.isAttachmentDownloadableFn = func(_ signalclient.Attachment) bool { return true }
	s.downloadAttachmentFn = func(_ context.Context, _ signalclient.Attachment) ([]byte, error) {
		return payload, nil
	}

	const (
		convID = "grp-1"
		tsEdit = uint64(1700000020000)
		tsMine = uint64(1700000025000)
	)

	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPosted,
		Post: &signalclient.ChatMessage{
			Timestamp: tsEdit,
			ConvID:    convID,
			IsGroup:   true,
			SenderACI: "aci-alice",
			Text:      "initial caption",
			Attachments: []signalclient.Attachment{{
				ID:          "cdn-edit",
				Filename:    "cap.jpg",
				ContentType: "image/jpeg",
				Size:        payloadSize(payload),
			}},
		},
	})

	evs := drainSignalEvents(s.eventChan)
	if len(evs) != 2 {
		t.Fatalf("expected 2 events, got %d", len(evs))
	}

	fileURL := mustSignalFileEventURL(t, evs[1])
	msgID := encodeSignalID(convID, "aci-alice", tsEdit)

	// Caption edit preserves attachment in AttachmentStore and Files in history.
	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPostEdited,
		Post: &signalclient.ChatMessage{
			Timestamp:       tsEdit + 100,
			TargetTimestamp: tsEdit,
			ConvID:          convID,
			IsGroup:         true,
			SenderACI:       "aci-alice",
			Text:            "updated caption",
		},
	})
	_ = drainSignalEvents(s.eventChan)

	status, _, body := doSignalMediaGet(t, fileURL)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, payload, body)

	threadEvs := s.GetPostThread(context.Background(), msgID)
	if len(threadEvs) != 1 {
		t.Fatalf("expected 1 thread event after edit, got %d", len(threadEvs))
	}

	chEdited := mustSignalChannelMessageEvent(t, threadEvs[0])
	assert.Contains(t, chEdited.Text, "updated caption")
	assert.Len(t, chEdited.Files, 1)

	// Remote EventPostDeleted revokes HTTP token, clears AttachmentStore, and removes Files from history.
	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPostDeleted,
		Post: &signalclient.ChatMessage{
			Timestamp:       tsEdit + 200,
			TargetTimestamp: tsEdit,
			ConvID:          convID,
			IsGroup:         true,
			SenderACI:       "aci-alice",
		},
	})
	_ = drainSignalEvents(s.eventChan)

	status, _, _ = doSignalMediaGet(t, fileURL)
	assert.Equal(t, http.StatusNotFound, status)

	_, err := s.ListAttachments(context.Background(), msgID)
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound after remote delete, got %v", err)
	}

	threadEvs = s.GetPostThread(context.Background(), msgID)
	if len(threadEvs) != 1 {
		t.Fatalf("expected 1 deleted thread event, got %d", len(threadEvs))
	}

	assert.Empty(t, mustSignalChannelMessageEvent(t, threadEvs[0]).Files)

	// Local delete via updateLocalHistory -> syncLocalModifiedCaches also revokes tokens immediately.
	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPosted,
		Post: &signalclient.ChatMessage{
			Timestamp: tsMine,
			ConvID:    convID,
			IsGroup:   true,
			SenderACI: "aci-me",
			Attachments: []signalclient.Attachment{{
				ID:          "cdn-mine",
				Filename:    "mine.png",
				ContentType: "image/png",
				Size:        payloadSize(payload),
			}},
		},
	})

	evs = drainSignalEvents(s.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 FileEvent, got %d", len(evs))
	}

	localURL := mustSignalFileEventURL(t, evs[0])
	localID := encodeSignalID(convID, "aci-me", tsMine)

	s.updateLocalHistory(msgMeta{
		convID:    convID,
		timestamp: tsMine,
		authorACI: "aci-me",
		isGroup:   true,
	}, "(message deleted)", eventPostDeleted)

	status, _, _ = doSignalMediaGet(t, localURL)
	assert.Equal(t, http.StatusNotFound, status)

	_, err = s.ListAttachments(context.Background(), localID)
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound after local delete, got %v", err)
	}
}

func TestSignalAttachmentDisappearingTTLAndSelfEchoExpiry(t *testing.T) {
	s, sc := newTestSignalForAttachments(t)
	sc.CacheUser(&signalclient.User{ACI: "aci-alice", ProfileName: "Alice"})

	mgr, _ := newSignalTestMediaManager(t)
	s.SetMediaRegistrar(mgr)

	payload := []byte("ephemeral-bytes")
	s.isAttachmentDownloadableFn = func(_ signalclient.Attachment) bool { return true }
	s.downloadAttachmentFn = func(_ context.Context, _ signalclient.Attachment) ([]byte, error) {
		return payload, nil
	}

	const convID = "grp-1"

	// Already-expired disappearing attachment must not emit a FileEvent or register.
	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPosted,
		Post: &signalclient.ChatMessage{
			Timestamp:        uint64(time.Now().Add(-10 * time.Second).UnixMilli()), //nolint:gosec // Positive Unix timestamp.
			ConvID:           convID,
			IsGroup:          true,
			SenderACI:        "aci-alice",
			ExpiresInSeconds: 5,
			Attachments: []signalclient.Attachment{{
				ID:          "cdn-expired",
				Filename:    "gone.png",
				ContentType: "image/png",
				Size:        payloadSize(payload),
			}},
		},
	})

	assert.Empty(t, drainSignalEvents(s.eventChan))

	// Short-TTL disappearing attachment expires from both HTTP server and DownloadAttachment.
	shortTS := uint64(time.Now().Add(-920 * time.Millisecond).UnixMilli()) //nolint:gosec // Positive Unix timestamp.

	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPosted,
		Post: &signalclient.ChatMessage{
			Timestamp:        shortTS,
			ConvID:           convID,
			IsGroup:          true,
			SenderACI:        "aci-alice",
			ExpiresInSeconds: 1,
			Attachments: []signalclient.Attachment{{
				ID:          "cdn-short",
				Filename:    "soon.png",
				ContentType: "image/png",
				Size:        payloadSize(payload),
			}},
		},
	})

	evs := drainSignalEvents(s.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 FileEvent for unexpired disappearing attachment, got %d", len(evs))
	}

	shortURL := mustSignalFileEventURL(t, evs[0])
	shortID := encodeSignalID(convID, "aci-alice", shortTS)

	time.Sleep(150 * time.Millisecond)

	status, _, _ := doSignalMediaGet(t, shortURL)
	assert.Equal(t, http.StatusNotFound, status)

	_, _, err := s.DownloadAttachment(context.Background(), shortID, 0)
	if !errors.Is(err, bridge.ErrAttachmentExpired) {
		t.Fatalf("expected ErrAttachmentExpired after TTL, got %v", err)
	}

	// applyExpiryToCaches propagates tightened deadlines into AttachmentStore.
	tightTS := uint64(time.Now().UnixMilli()) //nolint:gosec // Positive Unix timestamp.
	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPosted,
		Post: &signalclient.ChatMessage{
			Timestamp: tightTS,
			ConvID:    convID,
			IsGroup:   true,
			SenderACI: "aci-alice",
			Attachments: []signalclient.Attachment{{
				ID:          "cdn-tight",
				Filename:    "tight.png",
				ContentType: "image/png",
				Size:        payloadSize(payload),
			}},
		},
	})

	evs = drainSignalEvents(s.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 FileEvent, got %d", len(evs))
	}

	tightURL := mustSignalFileEventURL(t, evs[0])
	tightID := encodeSignalID(convID, "aci-alice", tightTS)

	s.applyExpiryToCaches(tightID, time.Now().Add(-time.Second))

	status, _, _ = doSignalMediaGet(t, tightURL)
	assert.Equal(t, http.StatusNotFound, status)
}

func TestSignalAttachmentLogoutAuthExpiredAndInFlightCancel(t *testing.T) {
	s, sc := newTestSignalForAttachments(t)
	sc.CacheUser(&signalclient.User{ACI: "aci-alice", ProfileName: "Alice"})

	mgr, _ := newSignalTestMediaManager(t)
	s.SetMediaRegistrar(mgr)

	started := make(chan struct{})
	s.isAttachmentDownloadableFn = func(_ signalclient.Attachment) bool { return true }
	s.downloadAttachmentFn = func(dlCtx context.Context, _ signalclient.Attachment) ([]byte, error) {
		close(started)
		<-dlCtx.Done()

		return nil, dlCtx.Err()
	}

	const (
		convID = "grp-1"
		ts1    = uint64(1700000030000)
	)

	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPosted,
		Post: &signalclient.ChatMessage{
			Timestamp: ts1,
			ConvID:    convID,
			IsGroup:   true,
			SenderACI: "aci-alice",
			Attachments: []signalclient.Attachment{{
				ID:          "cdn-slow",
				Filename:    "slow.bin",
				ContentType: "application/octet-stream",
				Size:        16,
			}},
		},
	})

	evs := drainSignalEvents(s.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 FileEvent, got %d", len(evs))
	}

	fileURL := mustSignalFileEventURL(t, evs[0])
	msgID := encodeSignalID(convID, "aci-alice", ts1)

	errCh := make(chan error, 1)

	go func() {
		_, _, err := s.DownloadAttachment(context.Background(), msgID, 0)
		errCh <- err
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("download did not start")
	}

	err := s.Logout(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	select {
	case dlErr := <-errCh:
		if !errors.Is(dlErr, context.Canceled) {
			t.Fatalf("expected context.Canceled after Logout, got %v", dlErr)
		}
	case <-time.After(time.Second):
		t.Fatal("in-flight download did not unblock on Logout")
	}

	status, _, _ := doSignalMediaGet(t, fileURL)
	assert.Equal(t, http.StatusNotFound, status)

	_, err = s.ListAttachments(context.Background(), msgID)
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound after Logout, got %v", err)
	}

	// handleAuthExpired must immediately revoke HTTP tokens too.
	s2, sc2 := newTestSignalForAttachments(t)
	sc2.CacheUser(&signalclient.User{ACI: "aci-alice", ProfileName: "Alice"})
	s2.SetMediaRegistrar(mgr)
	s2.isAttachmentDownloadableFn = func(_ signalclient.Attachment) bool { return true }
	s2.downloadAttachmentFn = func(_ context.Context, _ signalclient.Attachment) ([]byte, error) {
		return []byte("ok"), nil
	}

	s2.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPosted,
		Post: &signalclient.ChatMessage{
			Timestamp: ts1 + 1000,
			ConvID:    convID,
			IsGroup:   true,
			SenderACI: "aci-alice",
			Attachments: []signalclient.Attachment{{
				ID:          "cdn-auth",
				Filename:    "auth.bin",
				ContentType: "application/octet-stream",
				Size:        2,
			}},
		},
	})

	evs2 := drainSignalEvents(s2.eventChan)
	if len(evs2) != 1 {
		t.Fatalf("expected 1 FileEvent, got %d", len(evs2))
	}

	authURL := mustSignalFileEventURL(t, evs2[0])
	authID := encodeSignalID(convID, "aci-alice", ts1+1000)

	s2.handleAuthExpired(signalclient.ErrAuthExpired)

	status, _, _ = doSignalMediaGet(t, authURL)
	assert.Equal(t, http.StatusNotFound, status)

	_, err = s2.ListAttachments(context.Background(), authID)
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound after handleAuthExpired, got %v", err)
	}
}

func TestSignalAttachmentMaxSizeEnforcement(t *testing.T) {
	s, sc := newTestSignalForAttachments(t, "[media]\nMaxSize = 10\n")
	sc.CacheUser(&signalclient.User{ACI: "aci-alice", ProfileName: "Alice"})

	s.isAttachmentDownloadableFn = func(_ signalclient.Attachment) bool { return true }
	s.downloadAttachmentFn = func(_ context.Context, _ signalclient.Attachment) ([]byte, error) {
		return bytes.Repeat([]byte("a"), 20), nil
	}

	const (
		convID = "grp-1"
		ts1    = uint64(1700000040000)
	)

	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPosted,
		Post: &signalclient.ChatMessage{
			Timestamp: ts1,
			ConvID:    convID,
			IsGroup:   true,
			SenderACI: "aci-alice",
			Attachments: []signalclient.Attachment{{
				ID:          "cdn-big",
				Filename:    "huge.bin",
				ContentType: "application/octet-stream",
				Size:        100,
			}},
		},
	})

	_, _, err := s.DownloadAttachment(context.Background(), encodeSignalID(convID, "aci-alice", ts1), 0)
	if !errors.Is(err, bridge.ErrAttachmentTooLarge) {
		t.Fatalf("expected ErrAttachmentTooLarge for declared size, got %v", err)
	}

	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPosted,
		Post: &signalclient.ChatMessage{
			Timestamp: ts1 + 1000,
			ConvID:    convID,
			IsGroup:   true,
			SenderACI: "aci-alice",
			Attachments: []signalclient.Attachment{{
				ID:          "cdn-sneaky",
				Filename:    "sneaky.bin",
				ContentType: "application/octet-stream",
				Size:        5,
			}},
		},
	})

	_, _, err = s.DownloadAttachment(context.Background(), encodeSignalID(convID, "aci-alice", ts1+1000), 0)
	if !errors.Is(err, bridge.ErrAttachmentTooLarge) {
		t.Fatalf("expected ErrAttachmentTooLarge for actual size, got %v", err)
	}
}

func TestSignalAttachmentDMRoutingAndHydrateFromClientMsgCache(t *testing.T) {
	s, sc := newTestSignalForAttachments(t)
	sc.CacheUser(&signalclient.User{ACI: "aci-alice", ProfileName: "Alice"})

	mgr, baseURL := newSignalTestMediaManager(t)
	s.SetMediaRegistrar(mgr)

	payload := []byte("signal-dm-and-cache-hydration")
	s.isAttachmentDownloadableFn = func(_ signalclient.Attachment) bool { return true }
	s.downloadAttachmentFn = func(_ context.Context, _ signalclient.Attachment) ([]byte, error) {
		return payload, nil
	}

	const (
		tsOwnDM    = uint64(1700000050000)
		tsSelfNote = uint64(1700000051000)
		tsEvicted  = uint64(1700000052000)
		tsDeleted  = uint64(1700000053000)
		tsTextOnly = uint64(1700000054000)
	)

	// Own-DM (sender.Me && !IsSelfNote) must route FileEvent Receiver to peer.
	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPosted,
		Post: &signalclient.ChatMessage{
			Timestamp: tsOwnDM,
			ConvID:    "aci-alice",
			IsGroup:   false,
			SenderACI: "aci-me",
			Attachments: []signalclient.Attachment{{
				ID:          "cdn-own",
				Filename:    "sent.jpg",
				ContentType: "image/jpeg",
				Size:        payloadSize(payload),
			}},
		},
	})

	evs := drainSignalEvents(s.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 FileEvent for own DM, got %d", len(evs))
	}

	ownDMFile, ok := evs[0].Data.(*bridge.FileEvent)
	if !ok {
		t.Fatalf("expected *bridge.FileEvent, got %T", evs[0].Data)
	}

	assert.Equal(t, "D", ownDMFile.ChannelType)
	assert.True(t, ownDMFile.Sender.Me)

	if ownDMFile.Receiver == nil {
		t.Fatal("expected non-nil peer Receiver for own DM")
	}

	assert.Equal(t, "aci-alice", ownDMFile.Receiver.User)
	assert.False(t, ownDMFile.Receiver.Me)

	// Note-to-Self (sender.Me && IsSelfNote) must route FileEvent Receiver to Me.
	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPosted,
		Post: &signalclient.ChatMessage{
			Timestamp:  tsSelfNote,
			ConvID:     "aci-me",
			IsGroup:    false,
			IsSelfNote: true,
			SenderACI:  "aci-me",
			Attachments: []signalclient.Attachment{{
				ID:          "cdn-note",
				Filename:    "note.png",
				ContentType: "image/png",
				Size:        payloadSize(payload),
			}},
		},
	})

	evs = drainSignalEvents(s.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 FileEvent for Note-to-Self, got %d", len(evs))
	}

	selfFile, ok := evs[0].Data.(*bridge.FileEvent)
	if !ok {
		t.Fatalf("expected *bridge.FileEvent, got %T", evs[0].Data)
	}

	assert.Equal(t, "D", selfFile.ChannelType)
	assert.NotNil(t, selfFile.Receiver)
	assert.True(t, selfFile.Receiver.Me)
	assert.True(t, strings.HasPrefix(selfFile.Files[0].URL, baseURL+"/media/"))

	// Cache-miss hydration from signalclient msgCache.
	const convID = "grp-1"

	evictedID := encodeSignalID(convID, "aci-alice", tsEvicted)
	deletedID := encodeSignalID(convID, "aci-alice", tsDeleted)
	textOnlyID := encodeSignalID(convID, "aci-alice", tsTextOnly)

	s.msgMetaCache.Add(evictedID, msgMeta{
		convID:    convID,
		timestamp: tsEvicted,
		authorACI: "aci-alice",
		isGroup:   true,
	})
	s.msgMetaCache.Add(deletedID, msgMeta{deleted: true})
	s.msgMetaCache.Add(textOnlyID, msgMeta{
		convID:    convID,
		timestamp: tsTextOnly,
		authorACI: "aci-alice",
		isGroup:   true,
	})

	s.getCachedMessageFn = func(cID, authorACI string, ts uint64) *signalclient.ChatMessage {
		if cID != convID || authorACI != "aci-alice" {
			return nil
		}

		switch ts {
		case tsEvicted:
			return &signalclient.ChatMessage{
				Timestamp: ts,
				ConvID:    cID,
				SenderACI: authorACI,
				Attachments: []signalclient.Attachment{{
					ID:          "cdn-arch",
					Filename:    "archived.pdf",
					ContentType: "application/pdf",
					Size:        payloadSize(payload),
				}},
			}
		case tsTextOnly:
			return &signalclient.ChatMessage{
				Timestamp: ts,
				ConvID:    cID,
				SenderACI: authorACI,
				Text:      "plain text",
			}
		default:
			return nil
		}
	}

	infos, err := s.ListAttachments(context.Background(), "@@"+evictedID)
	if err != nil {
		t.Fatal(err)
	}

	if len(infos) != 1 {
		t.Fatalf("expected 1 hydrated attachment, got %d", len(infos))
	}

	assert.Equal(t, "archived.pdf", infos[0].Filename)
	assert.True(t, strings.HasPrefix(infos[0].URL, baseURL+"/media/"), "got URL %q", infos[0].URL)

	status, _, body := doSignalMediaGet(t, infos[0].URL)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, payload, body)

	_, got, err := s.DownloadAttachment(context.Background(), evictedID, 0)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, payload, got)

	// Deleted tombstone and text-only cached messages must not hydrate.
	_, err = s.ListAttachments(context.Background(), deletedID)
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound for deleted tombstone, got %v", err)
	}

	_, err = s.ListAttachments(context.Background(), textOnlyID)
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound for text-only cached message, got %v", err)
	}
}

func TestSignalAttachmentEditReusesTokenEmptySenderDeleteAndTighterHydrateExpiry(t *testing.T) {
	s, sc := newTestSignalForAttachments(t)
	sc.CacheUser(&signalclient.User{ACI: "aci-alice", ProfileName: "Alice"})

	mgr, _ := newSignalTestMediaManager(t)
	s.SetMediaRegistrar(mgr)

	payload := []byte("signal-edit-reuse-and-expiry")
	s.isAttachmentDownloadableFn = func(_ signalclient.Attachment) bool { return true }
	s.downloadAttachmentFn = func(_ context.Context, _ signalclient.Attachment) ([]byte, error) {
		return payload, nil
	}

	const (
		convID     = "grp-1"
		tsEdit     = uint64(1700000060000)
		tsNoSender = uint64(1700000061000)
	)

	att := signalclient.Attachment{
		ID:          "cdn-same",
		Filename:    "reused.jpg",
		ContentType: "image/jpeg",
		Size:        payloadSize(payload),
	}

	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPosted,
		Post: &signalclient.ChatMessage{
			Timestamp:   tsEdit,
			ConvID:      convID,
			IsGroup:     true,
			SenderACI:   "aci-alice",
			Text:        "v1 caption",
			Attachments: []signalclient.Attachment{att},
		},
	})

	evs := drainSignalEvents(s.eventChan)
	if len(evs) != 2 {
		t.Fatalf("expected 2 events, got %d", len(evs))
	}

	origURL := mustSignalFileEventURL(t, evs[1])
	editID := encodeSignalID(convID, "aci-alice", tsEdit)

	// Signal EditMessage wraps a full DataMessage that may re-carry the original AttachmentPointer.
	// Re-registering the identical attachment must reuse the live HTTP URL and retain Files in history.
	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPostEdited,
		Post: &signalclient.ChatMessage{
			Timestamp:       tsEdit + 50,
			TargetTimestamp: tsEdit,
			ConvID:          convID,
			IsGroup:         true,
			SenderACI:       "aci-alice",
			Text:            "v2 caption",
			Attachments:     []signalclient.Attachment{att},
		},
	})

	evs = drainSignalEvents(s.eventChan)
	if len(evs) != 2 {
		t.Fatalf("expected 2 events on edit with re-carried attachment, got %d", len(evs))
	}

	assert.Equal(t, origURL, mustSignalFileEventURL(t, evs[1]))

	threadEvs := s.GetPostThread(context.Background(), editID)
	if len(threadEvs) != 1 {
		t.Fatalf("expected 1 thread event, got %d", len(threadEvs))
	}

	chEdited := mustSignalChannelMessageEvent(t, threadEvs[0])
	assert.Contains(t, chEdited.Text, "v2 caption")
	assert.Len(t, chEdited.Files, 1)
	assert.Equal(t, origURL, chEdited.Files[0].URL)

	// EventPostDeleted with empty SenderACI still revokes tokens before emitChatPost's sender lookup.
	noSenderID := encodeSignalID(convID, "", tsNoSender)

	files, _ := s.registerAttachments(noSenderID, []signalclient.Attachment{att}, time.Time{})
	if len(files) != 1 {
		t.Fatalf("expected 1 registered file, got %d", len(files))
	}

	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPostDeleted,
		Post: &signalclient.ChatMessage{
			Timestamp:       tsNoSender + 100,
			TargetTimestamp: tsNoSender,
			ConvID:          convID,
			IsGroup:         true,
			SenderACI:       "",
		},
	})

	status, _, _ := doSignalMediaGet(t, files[0].URL)
	assert.Equal(t, http.StatusNotFound, status)

	_, err := s.ListAttachments(context.Background(), noSenderID)
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound after empty-SenderACI delete, got %v", err)
	}

	// hydrateAttachmentFromCache must prefer an earlier meta.expiresAt over a longer cached.ExpiresInSeconds.
	tightTS := uint64(time.Now().UnixMilli()) //nolint:gosec // Positive Unix timestamp.
	tightID := encodeSignalID(convID, "aci-alice", tightTS)
	tightDeadline := time.Now().Add(80 * time.Millisecond)

	s.msgMetaCache.Add(tightID, msgMeta{
		convID:    convID,
		timestamp: tightTS,
		authorACI: "aci-alice",
		isGroup:   true,
		expiresAt: tightDeadline,
	})
	s.getCachedMessageFn = func(cID, authorACI string, ts uint64) *signalclient.ChatMessage {
		if cID == convID && authorACI == "aci-alice" && ts == tightTS {
			return &signalclient.ChatMessage{
				Timestamp:        ts,
				ConvID:           cID,
				SenderACI:        authorACI,
				ExpiresInSeconds: 3600,
				Attachments:      []signalclient.Attachment{att},
			}
		}

		return nil
	}

	infos, err := s.ListAttachments(context.Background(), tightID)
	if err != nil {
		t.Fatal(err)
	}

	if len(infos) != 1 || infos[0].URL == "" {
		t.Fatalf("expected 1 hydrated attachment with URL, got %+v", infos)
	}

	time.Sleep(120 * time.Millisecond)

	status, _, _ = doSignalMediaGet(t, infos[0].URL)
	assert.Equal(t, http.StatusNotFound, status)

	_, _, err = s.DownloadAttachment(context.Background(), tightID, 0)
	if !errors.Is(err, bridge.ErrAttachmentExpired) {
		t.Fatalf("expected ErrAttachmentExpired honoring tighter meta.expiresAt, got %v", err)
	}
}

func TestSignalAttachmentPreDownloadMaxSizePropagationAndTranslation(t *testing.T) {
	s, sc := newTestSignalForAttachments(t, "[media]\nMaxSize = \"256B\"\n")
	sc.CacheUser(&signalclient.User{ACI: "aci-alice", ProfileName: "Alice"})

	mgr := media.NewManager(nil)
	t.Cleanup(mgr.Stop)

	ts := httptest.NewServer(mgr)
	t.Cleanup(ts.Close)

	mgr.Configure(config.MediaConfig{
		Enabled:         true,
		BaseURL:         ts.URL,
		TTL:             time.Hour,
		MaxSize:         256,
		MaxCacheEntries: 16,
		MaxCacheBytes:   4096,
	})
	s.SetMediaRegistrar(mgr)

	var seenMax atomic.Int64

	s.isAttachmentDownloadableFn = func(_ signalclient.Attachment) bool { return true }
	s.downloadAttachmentFn = func(ctx context.Context, _ signalclient.Attachment) ([]byte, error) {
		seenMax.Store(bridge.MaxAttachmentBytes(ctx))

		return nil, signalclient.ErrAttachmentTooLarge
	}

	const (
		convID = "grp-1"
		ts1    = uint64(1700000099000)
	)

	s.dispatchClientMessage(&signalclient.Message{
		Type: signalclient.EventPosted,
		Post: &signalclient.ChatMessage{
			Timestamp: ts1,
			ConvID:    convID,
			IsGroup:   true,
			SenderACI: "aci-alice",
			Attachments: []signalclient.Attachment{{
				ID:          "cdn-spoof-zero",
				Filename:    "spoofed.bin",
				ContentType: "application/octet-stream",
				Size:        0,
			}},
		},
	})

	evs := drainSignalEvents(s.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 file event, got %d", len(evs))
	}

	fe, ok := evs[0].Data.(*bridge.FileEvent)
	if !ok || len(fe.Files) != 1 {
		t.Fatalf("expected FileEvent with 1 file, got %#v", evs[0].Data)
	}

	msgID := encodeSignalID(convID, "aci-alice", ts1)

	_, _, err := s.DownloadAttachment(context.Background(), msgID, 0)
	if !errors.Is(err, bridge.ErrAttachmentTooLarge) {
		t.Fatalf("DownloadAttachment: got %v, want ErrAttachmentTooLarge", err)
	}

	assert.Equal(t, int64(256), seenMax.Load())

	seenMax.Store(0)

	st, _, _ := doSignalMediaGet(t, fe.Files[0].URL)
	assert.Equal(t, http.StatusRequestEntityTooLarge, st)
	assert.Equal(t, int64(256), seenMax.Load())

	// Clearing the test hook exercises s.sc.DownloadAttachmentMaxBytes directly.
	s.downloadAttachmentFn = nil

	_, _, err = s.DownloadAttachment(context.Background(), msgID, 0)
	if !errors.Is(err, bridge.ErrAttachmentNotAvailable) {
		t.Fatalf("unhooked DownloadAttachmentMaxBytes: got %v, want ErrAttachmentNotAvailable", err)
	}
}
