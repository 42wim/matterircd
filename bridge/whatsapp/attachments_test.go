package whatsapp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/media"
	"github.com/matterbridge/whatsappclient"
	"github.com/stretchr/testify/assert"
)

func doWhatsAppMediaGet(t *testing.T, rawURL string) (int, http.Header, []byte) {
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

func newWhatsAppTestMediaManager(t *testing.T) (*media.Manager, string) {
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

func mustFileEventURL(t *testing.T, ev *bridge.Event) string {
	t.Helper()

	fe, ok := ev.Data.(*bridge.FileEvent)
	if !ok || len(fe.Files) == 0 {
		t.Fatalf("expected *bridge.FileEvent with at least 1 file, got %#v", ev.Data)
	}

	return fe.Files[0].URL
}

func mustChannelMessageEvent(t *testing.T, ev *bridge.Event) *bridge.ChannelMessageEvent {
	t.Helper()

	chEv, ok := ev.Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected *bridge.ChannelMessageEvent, got %T", ev.Data)
	}

	return chEv
}

func TestWhatsAppAttachmentHTTPProxyHistorySearchAndDownload(t *testing.T) {
	w, wc := newTestWhatsApp(t)
	wc.CacheUser(&whatsappclient.User{JID: "alice@s.whatsapp.net", ContactName: "Alice"})

	mgr, baseURL := newWhatsAppTestMediaManager(t)
	w.SetMediaRegistrar(mgr)

	payload := []byte("\x89PNG\r\n\x1a\nwhatsapp-image-bytes")

	var dlCalls atomic.Int32

	w.isAttachmentDownloadableFn = func(_ whatsappclient.Attachment) bool { return true }
	w.downloadAttachmentFn = func(_ context.Context, _ whatsappclient.Attachment) ([]byte, error) {
		dlCalls.Add(1)

		return payload, nil
	}

	const convID = "g1@g.us"

	// Attachment-only group post must emit only a FileEvent live, store Files in history,
	// and preserve searchable/quotable filename metadata.
	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_IMG_1",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: "alice@s.whatsapp.net",
			Timestamp: time.Now().UnixMilli(),
			Attachments: []whatsappclient.Attachment{{
				Filename:    "quarterly-chart.png",
				ContentType: "image/png",
				Size:        uint64(len(payload)),
				Width:       1204,
				Height:      1600,
			}},
		},
	})

	evs := drainBridgeEvents(w.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 FileEvent for attachment-only message, got %d", len(evs))
	}

	fe, ok := evs[0].Data.(*bridge.FileEvent)
	if !ok {
		t.Fatalf("expected *bridge.FileEvent, got %T", evs[0].Data)
	}

	msgID := encodeWhatsAppID(convID, "WA_IMG_1")
	assert.Equal(t, msgID, fe.MessageID)
	assert.Equal(t, "G", fe.ChannelType)

	if len(fe.Files) != 1 {
		t.Fatalf("expected 1 file, got %d", len(fe.Files))
	}

	assert.True(t, strings.HasPrefix(fe.Files[0].URL, baseURL+"/media/"), "got URL %q", fe.Files[0].URL)
	assert.Equal(t, 1204, fe.Files[0].Width)
	assert.Equal(t, 1600, fe.Files[0].Height)

	status, hdr, body := doWhatsAppMediaGet(t, fe.Files[0].URL)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, payload, body)
	assert.Equal(t, "image/png", hdr.Get("Content-Type"))
	assert.Equal(t, int32(1), dlCalls.Load())

	// History, thread (DETAILS), SearchPosts, and GetPost must all see the attachment.
	threadEvs := w.GetPostThread(context.Background(), msgID)
	if len(threadEvs) != 1 {
		t.Fatalf("expected 1 thread event, got %d", len(threadEvs))
	}

	chHist, ok := threadEvs[0].Data.(*bridge.ChannelMessageEvent)
	if !ok || len(chHist.Files) != 1 {
		t.Fatalf("expected ChannelMessageEvent with 1 file in history, got %#v", threadEvs[0].Data)
	}

	assert.Equal(t, fe.Files[0].URL, chHist.Files[0].URL)
	assert.Equal(t, 1204, chHist.Files[0].Width)
	assert.Equal(t, 1600, chHist.Files[0].Height)

	searchEvs := w.SearchPosts(context.Background(), "quarterly-chart")
	assert.Len(t, searchEvs, 1)

	quoted, err := w.GetPost(context.Background(), convID, msgID)
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, quoted.Text, "quarterly-chart.png")
	assert.Contains(t, quoted.Text, "1204x1600")

	// ListAttachments and DownloadAttachment accept @@-prefixed and uppercase IDs.
	infos, err := w.ListAttachments(context.Background(), "@@"+strings.ToUpper(msgID))
	if err != nil {
		t.Fatal(err)
	}

	if len(infos) != 1 {
		t.Fatalf("expected 1 listed attachment, got %d", len(infos))
	}

	assert.Equal(t, fe.Files[0].URL, infos[0].URL)
	assert.Equal(t, 1204, infos[0].Width)
	assert.Equal(t, 1600, infos[0].Height)

	info, gotData, err := w.DownloadAttachment(context.Background(), "@@"+msgID, 0)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "quarterly-chart.png", info.Filename)
	assert.Equal(t, 1204, info.Width)
	assert.Equal(t, 1600, info.Height)
	assert.Equal(t, payload, gotData)
	assert.Equal(t, int32(2), dlCalls.Load())

	// Caption + attachment in a DM emits DirectMessageEvent (without Files) followed by FileEvent (ChannelType "D").
	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_DM_1",
			ConvID:    "alice@s.whatsapp.net",
			IsGroup:   false,
			SenderJID: "alice@s.whatsapp.net",
			Text:      "look at this",
			Timestamp: time.Now().UnixMilli(),
			Attachments: []whatsappclient.Attachment{{
				Filename:    "photo.jpg",
				ContentType: "image/jpeg",
				Size:        uint64(len(payload)),
			}},
		},
	})

	evs = drainBridgeEvents(w.eventChan)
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

func TestWhatsAppAttachmentDisabledServerNonDownloadableAndMixed(t *testing.T) {
	w, wc := newTestWhatsApp(t)
	wc.CacheUser(&whatsappclient.User{JID: "alice@s.whatsapp.net", ContactName: "Alice"})

	payload := []byte("document-bytes")
	w.downloadAttachmentFn = func(_ context.Context, _ whatsappclient.Attachment) ([]byte, error) {
		return payload, nil
	}

	// Disabled media server keeps inline [attachment: ...] metadata while /msg download still works.
	disabledMgr := media.NewManager(nil)
	defer disabledMgr.Stop()

	w.SetMediaRegistrar(disabledMgr)
	w.isAttachmentDownloadableFn = func(a whatsappclient.Attachment) bool {
		return a.Filename != "inline-only.bin"
	}

	const convID = "g1@g.us"

	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_DISABLED",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: "alice@s.whatsapp.net",
			Timestamp: time.Now().UnixMilli(),
			Attachments: []whatsappclient.Attachment{{
				Filename:    "report.pdf",
				ContentType: "application/pdf",
				Size:        uint64(len(payload)),
			}},
		},
	})

	evs := drainBridgeEvents(w.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 inline ChannelMessageEvent when media disabled, got %d", len(evs))
	}

	chEv, ok := evs[0].Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected *bridge.ChannelMessageEvent, got %T", evs[0].Data)
	}

	assert.Contains(t, chEv.Text, "report.pdf")

	disabledID := encodeWhatsAppID(convID, "WA_DISABLED")

	_, got, err := w.DownloadAttachment(context.Background(), disabledID, 0)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, payload, got)

	// Enabled media server with mixed attachments: non-downloadable stays inline, downloadable becomes FileEvent.
	enabledMgr, baseURL := newWhatsAppTestMediaManager(t)
	w.SetMediaRegistrar(enabledMgr)

	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_MIXED",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: "alice@s.whatsapp.net",
			Timestamp: time.Now().UnixMilli(),
			Attachments: []whatsappclient.Attachment{
				{Filename: "inline-only.bin", ContentType: "application/octet-stream", Size: 10},
				{Filename: "playable.mp4", ContentType: "video/mp4", Size: uint64(len(payload))},
			},
		},
	})

	evs = drainBridgeEvents(w.eventChan)
	if len(evs) != 2 {
		t.Fatalf("expected 2 events for mixed attachments, got %d", len(evs))
	}

	mixedMsg, ok := evs[0].Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected *bridge.ChannelMessageEvent first, got %T", evs[0].Data)
	}

	assert.Contains(t, mixedMsg.Text, "inline-only.bin")
	assert.NotContains(t, mixedMsg.Text, "playable.mp4")

	mixedFile, ok := evs[1].Data.(*bridge.FileEvent)
	if !ok || len(mixedFile.Files) != 1 {
		t.Fatalf("expected *bridge.FileEvent with 1 file second, got %#v", evs[1].Data)
	}

	assert.True(t, strings.HasPrefix(mixedFile.Files[0].URL, baseURL+"/media/"))

	mixedID := encodeWhatsAppID(convID, "WA_MIXED")

	_, _, err = w.DownloadAttachment(context.Background(), mixedID, 0)
	if !errors.Is(err, bridge.ErrAttachmentNotAvailable) {
		t.Fatalf("expected ErrAttachmentNotAvailable for non-downloadable item, got %v", err)
	}

	// Empty message ID must not mint an untrackable HTTP token.
	files, fallback := w.registerAttachments("", []whatsappclient.Attachment{{Filename: "anon.png", Size: 5}}, time.Time{})
	assert.Empty(t, files)
	assert.Len(t, fallback, 1)
}

func TestWhatsAppAttachmentEditPreservesAndDeleteRevokes(t *testing.T) {
	w, wc := newTestWhatsApp(t)
	wc.CacheUser(&whatsappclient.User{JID: "alice@s.whatsapp.net", ContactName: "Alice"})

	mgr, _ := newWhatsAppTestMediaManager(t)
	w.SetMediaRegistrar(mgr)

	payload := []byte("editable-caption-image")
	w.isAttachmentDownloadableFn = func(_ whatsappclient.Attachment) bool { return true }
	w.downloadAttachmentFn = func(_ context.Context, _ whatsappclient.Attachment) ([]byte, error) {
		return payload, nil
	}

	const convID = "g1@g.us"

	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_EDIT_1",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: "alice@s.whatsapp.net",
			Text:      "initial caption",
			Timestamp: time.Now().UnixMilli(),
			Attachments: []whatsappclient.Attachment{{
				Filename:    "cap.jpg",
				ContentType: "image/jpeg",
				Size:        uint64(len(payload)),
			}},
		},
	})

	evs := drainBridgeEvents(w.eventChan)
	if len(evs) != 2 {
		t.Fatalf("expected 2 events, got %d", len(evs))
	}

	fileURL := mustFileEventURL(t, evs[1])
	msgID := encodeWhatsAppID(convID, "WA_EDIT_1")

	// Caption edit preserves attachment in AttachmentStore and Files in history.
	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPostEdited,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_EDIT_EVT",
			TargetID:  "WA_EDIT_1",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: "alice@s.whatsapp.net",
			Text:      "updated caption",
			Timestamp: time.Now().UnixMilli(),
		},
	})
	_ = drainBridgeEvents(w.eventChan)

	status, _, body := doWhatsAppMediaGet(t, fileURL)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, payload, body)

	threadEvs := w.GetPostThread(context.Background(), msgID)
	if len(threadEvs) != 1 {
		t.Fatalf("expected 1 thread event after edit, got %d", len(threadEvs))
	}

	chEdited := mustChannelMessageEvent(t, threadEvs[0])
	assert.Contains(t, chEdited.Text, "updated caption")
	assert.Len(t, chEdited.Files, 1)

	// Remote EventPostDeleted revokes HTTP token, clears AttachmentStore, and removes Files from history.
	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPostDeleted,
		Post: &whatsappclient.ChatMessage{
			ID:              "WA_DEL_EVT",
			TargetID:        "WA_EDIT_1",
			TargetAuthorJID: "alice@s.whatsapp.net",
			ConvID:          convID,
			IsGroup:         true,
			SenderJID:       "alice@s.whatsapp.net",
			Timestamp:       time.Now().UnixMilli(),
		},
	})
	_ = drainBridgeEvents(w.eventChan)

	status, _, _ = doWhatsAppMediaGet(t, fileURL)
	assert.Equal(t, http.StatusNotFound, status)

	_, err := w.ListAttachments(context.Background(), msgID)
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound after remote delete, got %v", err)
	}

	threadEvs = w.GetPostThread(context.Background(), msgID)
	if len(threadEvs) != 1 {
		t.Fatalf("expected 1 deleted thread event, got %d", len(threadEvs))
	}

	assert.Empty(t, mustChannelMessageEvent(t, threadEvs[0]).Files)

	// Local delete via updateLocalHistory -> syncLocalModifiedCaches also revokes tokens immediately.
	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_LOCAL_DEL",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: "me@s.whatsapp.net",
			Timestamp: time.Now().UnixMilli(),
			Attachments: []whatsappclient.Attachment{{
				Filename:    "mine.png",
				ContentType: "image/png",
				Size:        uint64(len(payload)),
			}},
		},
	})

	evs = drainBridgeEvents(w.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 FileEvent, got %d", len(evs))
	}

	localURL := mustFileEventURL(t, evs[0])
	localID := encodeWhatsAppID(convID, "WA_LOCAL_DEL")

	w.updateLocalHistory(msgMeta{
		convID:    convID,
		waMsgID:   "WA_LOCAL_DEL",
		authorJID: "me@s.whatsapp.net",
		isGroup:   true,
	}, "(message deleted)", eventPostDeleted)

	status, _, _ = doWhatsAppMediaGet(t, localURL)
	assert.Equal(t, http.StatusNotFound, status)

	_, err = w.ListAttachments(context.Background(), localID)
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound after local delete, got %v", err)
	}
}

func TestWhatsAppAttachmentDisappearingTTL(t *testing.T) {
	w, wc := newTestWhatsApp(t)
	wc.CacheUser(&whatsappclient.User{JID: "alice@s.whatsapp.net", ContactName: "Alice"})

	mgr, _ := newWhatsAppTestMediaManager(t)
	w.SetMediaRegistrar(mgr)

	payload := []byte("ephemeral-bytes")
	w.isAttachmentDownloadableFn = func(_ whatsappclient.Attachment) bool { return true }
	w.downloadAttachmentFn = func(_ context.Context, _ whatsappclient.Attachment) ([]byte, error) {
		return payload, nil
	}

	const convID = "g1@g.us"

	// Already-expired disappearing attachment must not emit a FileEvent or register.
	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:               "WA_EXPIRED",
			ConvID:           convID,
			IsGroup:          true,
			SenderJID:        "alice@s.whatsapp.net",
			Timestamp:        time.Now().Add(-10 * time.Second).UnixMilli(),
			ExpiresInSeconds: 5,
			Attachments: []whatsappclient.Attachment{{
				Filename:    "gone.png",
				ContentType: "image/png",
				Size:        uint64(len(payload)),
			}},
		},
	})

	assert.Empty(t, drainBridgeEvents(w.eventChan))

	// Short-TTL disappearing attachment expires from both HTTP server and DownloadAttachment.
	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:               "WA_SHORT_TTL",
			ConvID:           convID,
			IsGroup:          true,
			SenderJID:        "alice@s.whatsapp.net",
			Timestamp:        time.Now().Add(-920 * time.Millisecond).UnixMilli(),
			ExpiresInSeconds: 1,
			Attachments: []whatsappclient.Attachment{{
				Filename:    "soon.png",
				ContentType: "image/png",
				Size:        uint64(len(payload)),
			}},
		},
	})

	evs := drainBridgeEvents(w.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 FileEvent for unexpired disappearing attachment, got %d", len(evs))
	}

	shortURL := mustFileEventURL(t, evs[0])
	shortID := encodeWhatsAppID(convID, "WA_SHORT_TTL")

	time.Sleep(150 * time.Millisecond)

	status, _, _ := doWhatsAppMediaGet(t, shortURL)
	assert.Equal(t, http.StatusNotFound, status)

	_, _, err := w.DownloadAttachment(context.Background(), shortID, 0)
	if !errors.Is(err, bridge.ErrAttachmentExpired) {
		t.Fatalf("expected ErrAttachmentExpired after TTL, got %v", err)
	}
}

func TestWhatsAppAttachmentLogoutAuthExpiredAndInFlightCancel(t *testing.T) {
	// Verify Logout revokes tokens, blocks post-logout registration, and cancels in-flight downloads.
	w, wc := newTestWhatsApp(t)
	wc.CacheUser(&whatsappclient.User{JID: "alice@s.whatsapp.net", ContactName: "Alice"})

	mgr, _ := newWhatsAppTestMediaManager(t)
	w.SetMediaRegistrar(mgr)

	started := make(chan struct{})
	w.isAttachmentDownloadableFn = func(_ whatsappclient.Attachment) bool { return true }
	w.downloadAttachmentFn = func(dlCtx context.Context, _ whatsappclient.Attachment) ([]byte, error) {
		close(started)
		<-dlCtx.Done()

		return nil, dlCtx.Err()
	}

	const convID = "g1@g.us"

	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_INFLIGHT",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: "alice@s.whatsapp.net",
			Timestamp: time.Now().UnixMilli(),
			Attachments: []whatsappclient.Attachment{{
				Filename:    "slow.bin",
				ContentType: "application/octet-stream",
				Size:        16,
			}},
		},
	})

	evs := drainBridgeEvents(w.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 FileEvent, got %d", len(evs))
	}

	fileURL := mustFileEventURL(t, evs[0])
	msgID := encodeWhatsAppID(convID, "WA_INFLIGHT")

	errCh := make(chan error, 1)

	go func() {
		_, _, err := w.DownloadAttachment(context.Background(), msgID, 0)
		errCh <- err
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("download did not start")
	}

	err := w.Logout(context.Background())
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

	status, _, _ := doWhatsAppMediaGet(t, fileURL)
	assert.Equal(t, http.StatusNotFound, status)

	_, err = w.ListAttachments(context.Background(), msgID)
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound after Logout, got %v", err)
	}

	// handleAuthExpired must immediately revoke HTTP tokens too.
	w2, wc2 := newTestWhatsApp(t)
	wc2.CacheUser(&whatsappclient.User{JID: "alice@s.whatsapp.net", ContactName: "Alice"})
	w2.SetMediaRegistrar(mgr)
	w2.isAttachmentDownloadableFn = func(_ whatsappclient.Attachment) bool { return true }
	w2.downloadAttachmentFn = func(_ context.Context, _ whatsappclient.Attachment) ([]byte, error) {
		return []byte("ok"), nil
	}

	w2.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_AUTH_EXP",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: "alice@s.whatsapp.net",
			Timestamp: time.Now().UnixMilli(),
			Attachments: []whatsappclient.Attachment{{
				Filename:    "auth.bin",
				ContentType: "application/octet-stream",
				Size:        2,
			}},
		},
	})

	evs2 := drainBridgeEvents(w2.eventChan)
	if len(evs2) != 1 {
		t.Fatalf("expected 1 FileEvent, got %d", len(evs2))
	}

	authURL := mustFileEventURL(t, evs2[0])
	authID := encodeWhatsAppID(convID, "WA_AUTH_EXP")

	w2.handleAuthExpired(whatsappclient.ErrAuthExpired)

	status, _, _ = doWhatsAppMediaGet(t, authURL)
	assert.Equal(t, http.StatusNotFound, status)

	_, err = w2.ListAttachments(context.Background(), authID)
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound after handleAuthExpired, got %v", err)
	}
}

func TestWhatsAppAttachmentMaxSizeEnforcement(t *testing.T) {
	w, wc := newTestWhatsApp(t, "[media]\nMaxSize = 10\n")
	wc.CacheUser(&whatsappclient.User{JID: "alice@s.whatsapp.net", ContactName: "Alice"})

	w.isAttachmentDownloadableFn = func(_ whatsappclient.Attachment) bool { return true }
	w.downloadAttachmentFn = func(_ context.Context, _ whatsappclient.Attachment) ([]byte, error) {
		return bytes.Repeat([]byte("a"), 20), nil
	}

	const convID = "g1@g.us"

	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_DECLARED_BIG",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: "alice@s.whatsapp.net",
			Timestamp: time.Now().UnixMilli(),
			Attachments: []whatsappclient.Attachment{{
				Filename:    "huge.bin",
				ContentType: "application/octet-stream",
				Size:        100,
			}},
		},
	})

	_, _, err := w.DownloadAttachment(context.Background(), encodeWhatsAppID(convID, "WA_DECLARED_BIG"), 0)
	if !errors.Is(err, bridge.ErrAttachmentTooLarge) {
		t.Fatalf("expected ErrAttachmentTooLarge for declared size, got %v", err)
	}

	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_ACTUAL_BIG",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: "alice@s.whatsapp.net",
			Timestamp: time.Now().UnixMilli(),
			Attachments: []whatsappclient.Attachment{{
				Filename:    "sneaky.bin",
				ContentType: "application/octet-stream",
				Size:        5,
			}},
		},
	})

	_, _, err = w.DownloadAttachment(context.Background(), encodeWhatsAppID(convID, "WA_ACTUAL_BIG"), 0)
	if !errors.Is(err, bridge.ErrAttachmentTooLarge) {
		t.Fatalf("expected ErrAttachmentTooLarge for actual size, got %v", err)
	}
}

func TestWhatsAppAttachmentDeleteEmptySenderAndDMRouting(t *testing.T) {
	w, wc := newTestWhatsApp(t)
	wc.CacheUser(&whatsappclient.User{JID: "alice@s.whatsapp.net", ContactName: "Alice"})

	mgr, baseURL := newWhatsAppTestMediaManager(t)
	w.SetMediaRegistrar(mgr)

	payload := []byte("dm-and-empty-sender")
	w.isAttachmentDownloadableFn = func(_ whatsappclient.Attachment) bool { return true }
	w.downloadAttachmentFn = func(_ context.Context, _ whatsappclient.Attachment) ([]byte, error) {
		return payload, nil
	}

	// Own-DM (sender.Me && !IsSelfNote) must route FileEvent Receiver to peer.
	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_OWN_DM",
			ConvID:    "alice@s.whatsapp.net",
			IsGroup:   false,
			SenderJID: "me@s.whatsapp.net",
			Timestamp: time.Now().UnixMilli(),
			Attachments: []whatsappclient.Attachment{{
				Filename:    "sent.jpg",
				ContentType: "image/jpeg",
				Size:        uint64(len(payload)),
			}},
		},
	})

	evs := drainBridgeEvents(w.eventChan)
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

	assert.Equal(t, "alice@s.whatsapp.net", ownDMFile.Receiver.User)
	assert.False(t, ownDMFile.Receiver.Me)

	// Note-to-Self (sender.Me && IsSelfNote) must route FileEvent Receiver to Me.
	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:         "WA_SELF_NOTE",
			ConvID:     "me@s.whatsapp.net",
			IsGroup:    false,
			IsSelfNote: true,
			SenderJID:  "me@s.whatsapp.net",
			Timestamp:  time.Now().UnixMilli(),
			Attachments: []whatsappclient.Attachment{{
				Filename:    "note.png",
				ContentType: "image/png",
				Size:        uint64(len(payload)),
			}},
		},
	})

	evs = drainBridgeEvents(w.eventChan)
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

	// Remote EventPostDeleted with empty SenderJID must still revoke the HTTP token immediately.
	ownDMURL := ownDMFile.Files[0].URL
	ownDMID := encodeWhatsAppID("alice@s.whatsapp.net", "WA_OWN_DM")

	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPostDeleted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_DEL_NOSENDER",
			TargetID:  "WA_OWN_DM",
			ConvID:    "alice@s.whatsapp.net",
			SenderJID: "",
			Timestamp: time.Now().UnixMilli(),
		},
	})

	status, _, _ := doWhatsAppMediaGet(t, ownDMURL)
	assert.Equal(t, http.StatusNotFound, status)

	_, err := w.ListAttachments(context.Background(), ownDMID)
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound after empty-sender delete, got %v", err)
	}
}

func TestWhatsAppAttachmentHydrateFromClientMsgCache(t *testing.T) {
	w, _ := newTestWhatsApp(t)

	mgr, baseURL := newWhatsAppTestMediaManager(t)
	w.SetMediaRegistrar(mgr)

	payload := []byte("recovered-from-whatsappclient-cache")
	w.isAttachmentDownloadableFn = func(_ whatsappclient.Attachment) bool { return true }
	w.downloadAttachmentFn = func(_ context.Context, _ whatsappclient.Attachment) ([]byte, error) {
		return payload, nil
	}

	const convID = "g1@g.us"

	evictedID := encodeWhatsAppID(convID, "WA_EVICTED")
	expiredID := encodeWhatsAppID(convID, "WA_EXPIRED_META")
	textOnlyID := encodeWhatsAppID(convID, "WA_TEXT_ONLY")

	w.msgMetaCache.Add(evictedID, msgMeta{
		convID:  convID,
		waMsgID: "WA_EVICTED",
		isGroup: true,
	})
	w.msgMetaCache.Add(expiredID, msgMeta{
		convID:    convID,
		waMsgID:   "WA_EXPIRED_META",
		isGroup:   true,
		expiresAt: time.Now().Add(-time.Second),
	})
	w.msgMetaCache.Add(textOnlyID, msgMeta{
		convID:  convID,
		waMsgID: "WA_TEXT_ONLY",
		isGroup: true,
	})

	w.getCachedMessageFn = func(cID, waID string) *whatsappclient.ChatMessage {
		if cID != convID {
			return nil
		}

		switch waID {
		case "WA_EVICTED":
			return &whatsappclient.ChatMessage{
				ID:        waID,
				ConvID:    cID,
				Timestamp: time.Now().UnixMilli(),
				Attachments: []whatsappclient.Attachment{{
					Filename:    "archived.pdf",
					ContentType: "application/pdf",
					Size:        uint64(len(payload)),
				}},
			}
		case "WA_TEXT_ONLY":
			return &whatsappclient.ChatMessage{
				ID:        waID,
				ConvID:    cID,
				Text:      "plain text",
				Timestamp: time.Now().UnixMilli(),
			}
		default:
			return nil
		}
	}

	// Evicted from AttachmentStore, hydrated cleanly from client cache with fresh HTTP URL.
	infos, err := w.ListAttachments(context.Background(), "@@"+evictedID)
	if err != nil {
		t.Fatal(err)
	}

	if len(infos) != 1 {
		t.Fatalf("expected 1 hydrated attachment, got %d", len(infos))
	}

	assert.Equal(t, "archived.pdf", infos[0].Filename)
	assert.True(t, strings.HasPrefix(infos[0].URL, baseURL+"/media/"), "got URL %q", infos[0].URL)

	status, _, body := doWhatsAppMediaGet(t, infos[0].URL)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, payload, body)

	_, got, err := w.DownloadAttachment(context.Background(), evictedID, 0)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, payload, got)

	// Expired meta and text-only cached messages must not hydrate.
	_, err = w.ListAttachments(context.Background(), expiredID)
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound for expired meta, got %v", err)
	}

	_, err = w.ListAttachments(context.Background(), textOnlyID)
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound for text-only cached message, got %v", err)
	}
}

func TestWhatsAppMotionPhotoParentAndChildHTTPProxyAndDownload(t *testing.T) {
	w, wc := newTestWhatsApp(t)
	wc.CacheUser(&whatsappclient.User{JID: "alice@s.whatsapp.net", ContactName: "Alice"})

	mgr, baseURL := newWhatsAppTestMediaManager(t)
	w.SetMediaRegistrar(mgr)

	stillBytes := []byte("\xff\xd8\xff\xe0still-jpeg-payload")
	mp4Bytes := []byte("\x00\x00\x00\x18ftypmp42motion-video-payload")

	w.isAttachmentDownloadableFn = func(_ whatsappclient.Attachment) bool { return true }
	w.downloadAttachmentFn = func(_ context.Context, att whatsappclient.Attachment) ([]byte, error) {
		if att.Filename == "motion-photo.mp4" {
			return mp4Bytes, nil
		}

		return stillBytes, nil
	}

	const convID = "120363000111@g.us"

	ts := time.Now().UnixMilli()

	// 1. Parent still JPEG arrives first.
	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_LIVE_PARENT",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: "alice@s.whatsapp.net",
			Timestamp: ts,
			Attachments: []whatsappclient.Attachment{{
				ContentType: "image/jpeg",
				Size:        uint64(len(stillBytes)),
				Width:       1536,
				Height:      2040,
			}},
		},
	})

	parentEvs := drainBridgeEvents(w.eventChan)
	if len(parentEvs) != 1 {
		t.Fatalf("expected 1 parent file event, got %d", len(parentEvs))
	}

	parentFE, ok := parentEvs[0].Data.(*bridge.FileEvent)
	if !ok || len(parentFE.Files) != 1 {
		t.Fatalf("expected parent FileEvent with 1 file, got %#v", parentEvs[0].Data)
	}

	parentMsgID := parentFE.MessageID
	assert.Empty(t, parentFE.ParentID)
	assert.True(t, strings.HasPrefix(parentFE.Files[0].URL, baseURL+"/media/"))
	assert.True(t, strings.HasSuffix(parentFE.Files[0].URL, "/attachment.jpg"))
	assert.Equal(t, 1536, parentFE.Files[0].Width)
	assert.Equal(t, 2040, parentFE.Files[0].Height)

	stillStatus, stillHdr, stillGot := doWhatsAppMediaGet(t, parentFE.Files[0].URL)
	assert.Equal(t, http.StatusOK, stillStatus)
	assert.Equal(t, "image/jpeg", stillHdr.Get("Content-Type"))
	assert.Contains(t, stillHdr.Get("Content-Security-Policy"), "img-src 'self'")
	assert.Equal(t, stillBytes, stillGot)

	// 2. Companion motion-photo.mp4 child arrives linked to parent via Quote.ID.
	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_LIVE_CHILD",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: "alice@s.whatsapp.net",
			Timestamp: ts + 500,
			Quote: &whatsappclient.Quote{
				ID:        "WA_LIVE_PARENT",
				AuthorJID: "alice@s.whatsapp.net",
			},
			Attachments: []whatsappclient.Attachment{{
				Filename:    "motion-photo.mp4",
				ContentType: "video/mp4",
				Size:        uint64(len(mp4Bytes)),
				Width:       1080,
				Height:      1440,
			}},
		},
	})

	childEvs := drainBridgeEvents(w.eventChan)
	if len(childEvs) != 1 {
		t.Fatalf("expected 1 child file event, got %d", len(childEvs))
	}

	childFE, ok := childEvs[0].Data.(*bridge.FileEvent)
	if !ok || len(childFE.Files) != 1 {
		t.Fatalf("expected child FileEvent with 1 file, got %#v", childEvs[0].Data)
	}

	assert.Equal(t, parentMsgID, childFE.ParentID)
	assert.Equal(t, "motion-photo.mp4", childFE.Files[0].Name)
	assert.True(t, strings.HasSuffix(childFE.Files[0].URL, "/motion-photo.mp4"))
	assert.Equal(t, 1080, childFE.Files[0].Width)
	assert.Equal(t, 1440, childFE.Files[0].Height)

	mp4Status, mp4Hdr, mp4Got := doWhatsAppMediaGet(t, childFE.Files[0].URL)
	assert.Equal(t, http.StatusOK, mp4Status)
	assert.Equal(t, "video/mp4", mp4Hdr.Get("Content-Type"))
	assert.Contains(t, mp4Hdr.Get("Content-Security-Policy"), "media-src 'self'")
	assert.Equal(t, mp4Bytes, mp4Got)

	// Thread view groups both the still photo and companion motion video.
	threadEvs := w.GetPostThread(context.Background(), parentMsgID)
	assert.Len(t, threadEvs, 2)

	// /msg whatsapp download on the child ID returns motion-photo.mp4 bytes.
	info, dlBytes, err := w.DownloadAttachment(context.Background(), "@@"+childFE.MessageID, 0)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "motion-photo.mp4", info.Filename)
	assert.Equal(t, 1080, info.Width)
	assert.Equal(t, 1440, info.Height)
	assert.Equal(t, mp4Bytes, dlBytes)
}

func TestWhatsAppAttachmentPreDownloadMaxSizePropagationAndTranslation(t *testing.T) {
	w, wc := newTestWhatsApp(t, "[media]\nMaxSize = \"256B\"\n")
	wc.CacheUser(&whatsappclient.User{JID: "alice@s.whatsapp.net", ContactName: "Alice"})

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
	w.SetMediaRegistrar(mgr)

	var seenMax atomic.Int64

	w.isAttachmentDownloadableFn = func(_ whatsappclient.Attachment) bool { return true }
	w.downloadAttachmentFn = func(ctx context.Context, _ whatsappclient.Attachment) ([]byte, error) {
		seenMax.Store(bridge.MaxAttachmentBytes(ctx))

		return nil, whatsappclient.ErrAttachmentTooLarge
	}

	const convID = "g1@g.us"

	w.dispatchClientMessage(&whatsappclient.Message{
		Type: whatsappclient.EventPosted,
		Post: &whatsappclient.ChatMessage{
			ID:        "WA_SPOOF_ZERO",
			ConvID:    convID,
			IsGroup:   true,
			SenderJID: "alice@s.whatsapp.net",
			Timestamp: time.Now().UnixMilli(),
			Attachments: []whatsappclient.Attachment{{
				Filename:    "spoofed.bin",
				ContentType: "application/octet-stream",
				Size:        0,
			}},
		},
	})

	evs := drainBridgeEvents(w.eventChan)
	if len(evs) != 1 {
		t.Fatalf("expected 1 file event, got %d", len(evs))
	}

	mediaURL := mustFileEventURL(t, evs[0])

	_, _, err := w.DownloadAttachment(context.Background(), encodeWhatsAppID(convID, "WA_SPOOF_ZERO"), 0)
	if !errors.Is(err, bridge.ErrAttachmentTooLarge) {
		t.Fatalf("DownloadAttachment: got %v, want ErrAttachmentTooLarge", err)
	}

	assert.Equal(t, int64(256), seenMax.Load())

	seenMax.Store(0)

	st, _, _ := doWhatsAppMediaGet(t, mediaURL)
	assert.Equal(t, http.StatusRequestEntityTooLarge, st)
	assert.Equal(t, int64(256), seenMax.Load())

	// Clearing the test hook exercises w.wc.DownloadAttachmentMaxBytes directly.
	w.downloadAttachmentFn = nil

	_, _, err = w.DownloadAttachment(context.Background(), encodeWhatsAppID(convID, "WA_SPOOF_ZERO"), 0)
	if !errors.Is(err, bridge.ErrAttachmentNotAvailable) {
		t.Fatalf("unhooked DownloadAttachmentMaxBytes: got %v, want ErrAttachmentNotAvailable", err)
	}
}
