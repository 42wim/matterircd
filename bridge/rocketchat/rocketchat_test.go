package rocketchat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	"github.com/gorilla/websocket"
	"github.com/matterbridge/rocketchatclient"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

const (
	testFieldMsg      = "msg"
	testFieldID       = "_id"
	testFieldRID      = "rid"
	testFieldUsername = "username"
	testFieldName     = "name"
	testFieldSuccess  = "success"
	testFieldActive   = "active"
	testFieldRoles    = "roles"
	testUserMeID      = "uMe"
	testUserMeNick    = "hloeung"
	testUserMeName    = "Haw Loeung"
	testUserAliceID   = "uAlice"
	testUserAlice     = "alice"
	testGenRoomID     = "GEN12345678901234"
	testDMRoomID      = "DM123456789012345"
	testTS1           = "2026-11-16T01:00:00Z"
	testReportPDF     = "report.pdf"
)

func loadTestConfig(t *testing.T, tomlContent string) *config.Config {
	t.Helper()

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(tomlContent), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	return cfg
}

func writeJSON(t *testing.T, w http.ResponseWriter, payload any) {
	t.Helper()

	w.Header().Set("Content-Type", "application/json")

	err := json.NewEncoder(w).Encode(payload)
	if err != nil {
		t.Fatal(err)
	}
}

func serveMockDDP(w http.ResponseWriter, r *http.Request) {
	upgrader := websocket.Upgrader{}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	for {
		_, raw, readErr := conn.ReadMessage()
		if readErr != nil {
			return
		}

		var frame struct {
			Msg  string   `json:"msg"`
			ID   string   `json:"id"`
			Subs []string `json:"subs"`
		}

		if json.Unmarshal(raw, &frame) != nil {
			continue
		}

		switch frame.Msg {
		case "connect":
			_ = conn.WriteJSON(map[string]any{testFieldMsg: "connected", "session": "s1"})
		case "method":
			_ = conn.WriteJSON(map[string]any{testFieldMsg: "result", "id": frame.ID, "result": map[string]any{"id": testUserMeID}})
		case "sub":
			_ = conn.WriteJSON(map[string]any{testFieldMsg: "ready", "subs": []string{frame.ID}})
		case "ping":
			_ = conn.WriteJSON(map[string]any{testFieldMsg: "pong", "id": frame.ID})
		}
	}
}

func writeHydrateResponse(t *testing.T, w http.ResponseWriter, path string) bool {
	t.Helper()

	switch path {
	case "/api/v1/me":
		writeJSON(t, w, map[string]any{
			testFieldID:       testUserMeID,
			testFieldUsername: testUserMeNick,
			testFieldName:     testUserMeName,
			"emails":          []map[string]any{{"address": "haw@example.com", "verified": true}},
			testFieldActive:   true,
			testFieldSuccess:  true,
		})
	case "/api/v1/subscriptions.get":
		writeJSON(t, w, map[string]any{
			testFieldSuccess: true,
			"update": []map[string]any{
				{testFieldID: "sub1", testFieldRID: testGenRoomID, testFieldName: "general", "t": "c", "open": true, "ls": testTS1, "_updatedAt": testTS1},
				{testFieldID: "subDM", testFieldRID: testDMRoomID, testFieldName: testUserAlice, "t": "d", "open": true, "ls": testTS1, "_updatedAt": testTS1},
			},
		})
	case "/api/v1/rooms.get":
		writeJSON(t, w, map[string]any{
			testFieldSuccess: true,
			"update": []map[string]any{
				{testFieldID: testGenRoomID, "t": "c", testFieldName: "general", "topic": "Initial topic"},
				{testFieldID: testDMRoomID, "t": "d", "uids": []string{testUserMeID, testUserAliceID}, "usernames": []string{testUserMeNick, testUserAlice}},
			},
		})
	case "/api/v1/users.list":
		writeJSON(t, w, map[string]any{
			testFieldSuccess: true,
			"total":          2,
			"users": []map[string]any{
				{testFieldID: testUserMeID, testFieldUsername: testUserMeNick, testFieldName: testUserMeName, testFieldActive: true, testFieldRoles: []string{"admin"}},
				{testFieldID: testUserAliceID, testFieldUsername: testUserAlice, testFieldName: "AliceDev", testFieldActive: true, "type": "bot"},
			},
		})
	default:
		return false
	}

	return true
}

func newTestBridge(t *testing.T, tomlContent string, extra http.HandlerFunc) (*RocketChat, chan *bridge.Event, string) {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/websocket" {
			serveMockDDP(w, r)

			return
		}

		if writeHydrateResponse(t, w, r.URL.Path) {
			return
		}

		if extra != nil {
			extra(w, r)

			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	cfg := loadTestConfig(t, tomlContent)
	evCh := make(chan *bridge.Event, 64)
	ready := make(chan struct{})

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	br, _, err := New(ctx, cfg, bridge.Credentials{Server: srv.URL, Token: testUserMeID + ":secretToken"}, evCh, func() {
		close(ready)
	})
	if err != nil {
		t.Fatal(err)
	}

	rc, ok := br.(*RocketChat)
	if !ok {
		t.Fatalf("expected *RocketChat, got %T", br)
	}

	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for RocketChat Ready callback")
	}

	waitTestUsersLoaded(t, rc, evCh)

	t.Cleanup(func() {
		_ = rc.Logout(t.Context())
	})

	return rc, evCh, srv.URL
}

func waitTestUsersLoaded(t *testing.T, rc *RocketChat, evCh chan *bridge.Event) {
	t.Helper()

	if !rc.UsersReady() {
		select {
		case ev := <-evCh:
			if _, ok := ev.Data.(*bridge.UsersLoadedEvent); !ok {
				t.Fatalf("expected startup UsersLoadedEvent, got %T", ev.Data)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for RocketChat UsersLoadedEvent")
		}

		return
	}

	select {
	case ev := <-evCh:
		if _, ok := ev.Data.(*bridge.UsersLoadedEvent); !ok {
			t.Fatalf("expected startup UsersLoadedEvent, got %T", ev.Data)
		}
	default:
	}
}

func TestRocketChatUserInfoRolesDirectoryAndDM(t *testing.T) {
	tomlCfg := "[rocketchat]\nDirectoryURL = \"https://dir.example.com/u/{username}?nick={nick}\"\nPreferNickname = true\n"

	rc, _, baseURL := newTestBridge(t, tomlCfg, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/channels.members":
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"total":          2,
				"members": []map[string]any{
					{testFieldID: testUserMeID, testFieldUsername: testUserMeNick, testFieldName: "Haw", testFieldRoles: []string{"admin"}},
					{testFieldID: testUserAliceID, testFieldUsername: testUserAlice, testFieldName: "AliceDev", "type": "bot"},
				},
			})
		case "/api/v1/channels.roles":
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				testFieldRoles: []map[string]any{
					{testFieldID: "rr1", testFieldRID: testGenRoomID, "u": map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice}, testFieldRoles: []string{"moderator"}},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	me := rc.GetMe()
	if !assert.NotNil(t, me) {
		return
	}

	assert.Equal(t, []string{testUserMeNick, testUserMeName, testUserMeID}, me.MentionKeys)
	assert.Empty(t, me.Email)
	assert.Empty(t, me.Photo)
	assert.Empty(t, me.Directory)

	meDetails := rc.UserDetails(t.Context(), testUserMeID)
	assert.Equal(t, "haw@example.com", meDetails.Email)
	assert.Equal(t, baseURL+"/avatar/"+testUserMeNick, meDetails.Photo)
	assert.Equal(t, "https://dir.example.com/u/hloeung?nick=hloeung", meDetails.Directory)

	alice := rc.GetUser(t.Context(), testUserAliceID)
	if !assert.NotNil(t, alice) {
		return
	}

	assert.Equal(t, "AliceDev", alice.Nick)
	assert.Contains(t, alice.Roles, "bot")
	assert.Empty(t, alice.Photo)

	aliceDetails := rc.UserDetails(t.Context(), testUserAliceID)
	assert.Equal(t, baseURL+"/avatar/"+testUserAlice, aliceDetails.Photo)
	assert.Empty(t, aliceDetails.Directory)

	members, err := rc.GetChannelUsers(t.Context(), testGenRoomID)
	if err != nil {
		t.Fatal(err)
	}

	assert.Len(t, members, 2)
	assert.Equal(t, "@", rc.ChannelUserPrefix(testGenRoomID, testUserMeID))
	assert.Equal(t, "+", rc.ChannelUserPrefix(testGenRoomID, testUserAliceID))

	assert.Equal(t, testGenRoomID, rc.GetChannelID(t.Context(), "#general", ""))
	assert.Equal(t, testDMRoomID, rc.GetChannelID(t.Context(), testUserAlice, ""))
	assert.Empty(t, rc.GetChannelID(t.Context(), "#"+testUserAlice, ""))
}

func TestRocketChatMentionsAndRichAttachments(t *testing.T) {
	rc, _, _ := newTestBridge(t, "[rocketchat]\nDisableDefaultMentions = true\n", nil)

	linkMsg := &rocketchatclient.Message{
		ID:        "linkMsg1234567890",
		RoomID:    testGenRoomID,
		Text:      "hey <@uAlice> and @all check https://example.com",
		Timestamp: rocketchatclient.Timestamp{Time: time.UnixMilli(1700000000000)},
		User:      rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice},
		Mentions:  []rocketchatclient.UserRef{{ID: testUserAliceID, Username: testUserAlice}, {ID: "all", Username: "all"}},
		Attachments: []rocketchatclient.Attachment{
			{Title: "Example", TitleLink: "https://example.com", ImageURL: "https://example.com/og.png"},
			{AuthorName: testUserAlice, Text: "quoted text", MessageLink: "https://rocket.example.com/channel/general?msg=m1", Color: "good"},
		},
	}

	assert.Empty(t, rc.extractFiles(linkMsg))

	text, msgType := rc.formatIncomingText(t.Context(), linkMsg, false)
	assert.Empty(t, msgType)
	assert.Contains(t, text, "@"+testUserAlice)
	assert.NotContains(t, text, "@all")
	assert.Contains(t, text, utils.AttachmentMarkerStart)
	assert.Contains(t, text, "quoted text")
}

func TestRocketChatFileUploads(t *testing.T) {
	rc, evCh, _ := newTestBridge(t, "", nil)

	fileMsg := &rocketchatclient.Message{
		ID:        "fileMsg1234567890",
		RoomID:    testGenRoomID,
		Timestamp: rocketchatclient.Timestamp{Time: time.UnixMilli(1700000001000)},
		User:      rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice},
		File:      &rocketchatclient.File{ID: "f123", Name: testReportPDF},
		Attachments: []rocketchatclient.Attachment{
			{Title: testReportPDF, TitleLink: "/file-upload/f123/report.pdf", Description: "Quarterly report", ImageSize: 4096},
		},
	}
	rc.OnMessage(fileMsg)

	var seenText, seenFile bool

	for range 2 {
		ev := <-evCh
		switch e := ev.Data.(type) {
		case *bridge.ChannelMessageEvent:
			seenText = e.Text == "Quarterly report"
		case *bridge.FileEvent:
			seenFile = len(e.Files) == 1 && e.Files[0].Name == testReportPDF && strings.Contains(e.Files[0].URL, "/file-upload/f123/report.pdf")
		}
	}

	assert.True(t, seenText)
	assert.True(t, seenFile)

	// Image upload with ImageDimensions & ImageType propagates Width/Height/MimeType on both msg.File and attachment-only paths.
	imgMsg := &rocketchatclient.Message{
		ID:   "imgMsg1234567890",
		File: &rocketchatclient.File{ID: "img1", Name: "pic.jpg"},
		Attachments: []rocketchatclient.Attachment{
			{
				Title:           "pic.jpg",
				ImageURL:        "/file-upload/img1/pic.jpg",
				ImageType:       "image/jpeg",
				ImageSize:       43 * 1024,
				ImageDimensions: &rocketchatclient.ImageDimensions{Width: 1536, Height: 2040},
			},
		},
	}

	imgFiles := rc.extractFiles(imgMsg)
	if len(imgFiles) != 1 {
		t.Fatalf("expected 1 image file, got %d", len(imgFiles))
	}

	assert.Equal(t, "image/jpeg", imgFiles[0].MimeType)
	assert.Equal(t, 1536, imgFiles[0].Width)
	assert.Equal(t, 2040, imgFiles[0].Height)

	attOnlyFiles := rc.extractFiles(&rocketchatclient.Message{
		ID:          "attOnly1234567890",
		Attachments: imgMsg.Attachments,
	})
	if len(attOnlyFiles) != 1 {
		t.Fatalf("expected 1 attachment-only file, got %d", len(attOnlyFiles))
	}

	assert.Equal(t, "image/jpeg", attOnlyFiles[0].MimeType)
	assert.Equal(t, 1536, attOnlyFiles[0].Width)
	assert.Equal(t, 2040, attOnlyFiles[0].Height)

	// Multi-file upload with a leading quote attachment and an unfurled link preview matches each file by ID.
	multiMsg := &rocketchatclient.Message{
		ID: "multiMsg1234567890",
		Files: []rocketchatclient.File{
			{ID: "doc1", Name: "notes.pdf", Type: "application/pdf"},
			{ID: "img2", Name: "photo.png"},
		},
		Attachments: []rocketchatclient.Attachment{
			{AuthorName: testUserAlice, Text: "quoted", MessageLink: "https://rocket.example.com/channel/general?msg=m1"},
			{Title: "Example", TitleLink: "https://example.com", ImageURL: "https://example.com/og.png", ImageDimensions: &rocketchatclient.ImageDimensions{Width: 1200, Height: 630}},
			{Title: "photo.png", ImageURL: "/file-upload/img2/photo.png", ImageType: "image/png", ImageSize: 8192, ImageDimensions: &rocketchatclient.ImageDimensions{Width: 800, Height: 600}},
			{Title: "notes.pdf", TitleLink: "/file-upload/doc1/notes.pdf", ImageSize: 2048},
		},
	}

	multiFiles := rc.extractFiles(multiMsg)
	if len(multiFiles) != 2 {
		t.Fatalf("expected 2 multi-upload files, got %d", len(multiFiles))
	}

	assert.Equal(t, "application/pdf", multiFiles[0].MimeType)
	assert.Equal(t, int64(2048), multiFiles[0].Size)
	assert.Equal(t, 0, multiFiles[0].Width)
	assert.Equal(t, 0, multiFiles[0].Height)
	assert.Equal(t, "image/png", multiFiles[1].MimeType)
	assert.Equal(t, int64(8192), multiFiles[1].Size)
	assert.Equal(t, 800, multiFiles[1].Width)
	assert.Equal(t, 600, multiFiles[1].Height)

	// Prefix-collision guard: file ID "f1" must not match "/file-upload/f12/...",
	// and f.Type takes precedence over att.ImageType when both are set.
	prefixFiles := rc.extractFiles(&rocketchatclient.Message{
		ID: "prefixMsg1234567890",
		Files: []rocketchatclient.File{
			{ID: "f1", Name: "small.bin", Type: "application/octet-stream"},
			{ID: "f12", Name: "banner.webp", Type: "image/webp"},
		},
		Attachments: []rocketchatclient.Attachment{
			{Title: "banner.webp", ImageURL: "/file-upload/f12/banner.webp", ImageType: "image/png", ImageSize: 4096, ImageDimensions: &rocketchatclient.ImageDimensions{Width: 640, Height: 480}},
		},
	})
	if len(prefixFiles) != 2 {
		t.Fatalf("expected 2 prefix-test files, got %d", len(prefixFiles))
	}

	assert.Equal(t, int64(0), prefixFiles[0].Size)
	assert.Equal(t, 0, prefixFiles[0].Width)
	assert.Equal(t, 0, prefixFiles[0].Height)
	assert.Equal(t, "image/webp", prefixFiles[1].MimeType)
	assert.Equal(t, int64(4096), prefixFiles[1].Size)
	assert.Equal(t, 640, prefixFiles[1].Width)
	assert.Equal(t, 480, prefixFiles[1].Height)

	// URL-less attachment fallback works even when msg.File is an empty-ID stub and msg.Files[0] carries the real file.
	fallbackFiles := rc.extractFiles(&rocketchatclient.Message{
		ID:    "fallbackMsg1234567890",
		File:  &rocketchatclient.File{},
		Files: []rocketchatclient.File{{ID: "f99", Name: "snap.jpg"}},
		Attachments: []rocketchatclient.Attachment{
			{ImageType: "image/jpeg", ImageSize: 16384, ImageDimensions: &rocketchatclient.ImageDimensions{Width: 1024, Height: 768}},
		},
	})
	if len(fallbackFiles) != 1 {
		t.Fatalf("expected 1 fallback file, got %d", len(fallbackFiles))
	}

	assert.Equal(t, "image/jpeg", fallbackFiles[0].MimeType)
	assert.Equal(t, int64(16384), fallbackFiles[0].Size)
	assert.Equal(t, 1024, fallbackFiles[0].Width)
	assert.Equal(t, 768, fallbackFiles[0].Height)
}

func TestRocketChatThreadedActions(t *testing.T) {
	rc, _, _ := newTestBridge(t, "", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/chat.sendMessage":
			var body struct {
				Message struct {
					Text string `json:"msg"`
					TMID string `json:"tmid"`
				} `json:"message"`
			}

			_ = json.NewDecoder(r.Body).Decode(&body)
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"message":        map[string]any{testFieldID: "sentMsg1234567890", testFieldRID: testGenRoomID, testFieldMsg: body.Message.Text, "tmid": body.Message.TMID},
			})
		case "/api/v1/chat.getMessage":
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"message":        map[string]any{testFieldID: "childReply1234567", testFieldRID: testGenRoomID, "tmid": "rootThread1234567", testFieldMsg: "child"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	msgID, err := rc.MsgChannelThread(t.Context(), testGenRoomID, "childReply1234567", "\x01ACTION waves\x01")
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "sentMsg1234567890", msgID)

	sentCached, ok := rc.rc.CachedMessage("sentMsg1234567890")
	if assert.True(t, ok) {
		assert.Equal(t, "_waves_", sentCached.Text)
		assert.Equal(t, "rootThread1234567", sentCached.ThreadID)
	}
}

func historySearchHandler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/channels.history":
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"messages": []map[string]any{
					{testFieldID: "oldBoundary123456", testFieldRID: testGenRoomID, testFieldMsg: "old", "ts": testTS1, "u": map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice}},
					{testFieldID: "newReplay12345678", testFieldRID: testGenRoomID, testFieldMsg: "new @all", "ts": "2026-11-16T02:00:00Z", "u": map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice}},
				},
			})
		case "/api/v1/subscriptions.read", "/api/v1/users.setStatus", "/api/v1/users.updateOwnBasicInfo":
			writeJSON(t, w, map[string]any{testFieldSuccess: true})
		case "/api/v1/chat.search":
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"messages": []map[string]any{
					{testFieldID: "searchHit12345678", testFieldRID: testGenRoomID, testFieldMsg: "needle", "ts": "2026-11-16T03:00:00Z", "u": map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice}},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func TestRocketChatReplayAndSearch(t *testing.T) {
	rc, evCh, baseURL := newTestBridge(t, "", historySearchHandler(t))

	since := rc.GetLastViewedAt(t.Context(), testGenRoomID)
	assert.Equal(t, time.Date(2026, 11, 16, 1, 0, 0, 0, time.UTC).UnixMilli(), since)

	replay := rc.GetReplayEvents(t.Context(), testGenRoomID, since)
	if !assert.Len(t, replay, 1) {
		return
	}

	chEv, ok := replay[0].Data.(*bridge.ChannelMessageEvent)
	if assert.True(t, ok) {
		assert.Equal(t, "newReplay12345678", chEv.MessageID)
		assert.Equal(t, "notice", chEv.MessageType)
	}

	// GetReplayEvents must not prematurely suppress live OnMessage delivery
	// (post-delivery dedup is handled by mm-go-irckit replayGate / shortid and rocketchatclient seenMsgs).
	rc.OnMessage(&rocketchatclient.Message{
		ID:     "newReplay12345678",
		RoomID: testGenRoomID,
		Text:   "new @all",
		User:   rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice},
	})

	select {
	case ev := <-evCh:
		liveEv, ok := ev.Data.(*bridge.ChannelMessageEvent)
		if assert.True(t, ok) {
			assert.Equal(t, "newReplay12345678", liveEv.MessageID)
			assert.Zero(t, liveEv.CreateAt)
		}
	case <-time.After(time.Second):
		t.Fatal("expected live OnMessage not to be prematurely suppressed by GetReplayEvents")
	}

	err := rc.UpdateLastViewedUser(t.Context(), testUserAliceID)
	if err != nil {
		t.Fatal(err)
	}

	assert.Greater(t, rc.GetLastViewedAt(t.Context(), testDMRoomID), since)

	results := rc.SearchPosts(t.Context(), "#general needle")
	if assert.Len(t, results, 1) {
		assert.Equal(t, baseURL+"/channel/general?msg=searchHit12345678", rc.PostURL(t.Context(), "searchHit12345678", results))
	}
}

func TestRocketChatStatusNickInviteAndTyping(t *testing.T) {
	rc, evCh, _ := newTestBridge(t, "EnableTyping = true\n", historySearchHandler(t))

	err := rc.SetStatus(t.Context(), "away")
	if err != nil {
		t.Fatal(err)
	}

	err = rc.Nick(t.Context(), "Haw")
	if err != nil {
		t.Fatal(err)
	}

	rc.OnInvite(&rocketchatclient.Invitation{RoomID: "PRIV1234567890123", RoomName: "secret", Sender: testUserAlice})

	invEv := <-evCh
	if inv, okInv := invEv.Data.(*bridge.ChannelInviteEvent); assert.True(t, okInv) {
		assert.Equal(t, "PRIV1234567890123", inv.ChannelID)
		assert.Equal(t, "secret", inv.Name)
	}

	rc.OnTyping(testGenRoomID, testUserMeNick)
	rc.OnTyping(testDMRoomID, testUserAlice)

	typEv := <-evCh
	if typ, okTyp := typEv.Data.(*bridge.TypingEvent); assert.True(t, okTyp) {
		assert.Equal(t, "D", typ.ChannelType)
		assert.Equal(t, testUserAliceID, typ.Sender.User)
		assert.Equal(t, testUserMeID, typ.Receiver.User)
	}
}

func TestRocketChatNormalizePostID(t *testing.T) {
	rc := &RocketChat{}

	assert.Equal(t, "f6TRc4aouCzgCxKFb", rc.NormalizePostID("f6TRc4aouCzgCxKFb"))
	assert.Equal(t, "f6TRc4aouCzgCxKFb", rc.NormalizePostID("  f6TRc4aouCzgCxKFb  "))
	assert.Equal(t, "f6TRc4aouCzgCxKFb", rc.NormalizePostID("https://chat.example.com/channel/general?msg=f6TRc4aouCzgCxKFb"))
	assert.Empty(t, rc.NormalizePostID("abc"))
	assert.Empty(t, rc.NormalizePostID("not-a-valid-post-id!"))
	assert.Empty(t, rc.NormalizePostID("https://chat.example.com/channel/general?msg=short"))
}

func TestRocketChatDMReceiverRouting(t *testing.T) {
	rc, evCh, _ := newTestBridge(t, "", historySearchHandler(t))

	peer := &bridge.UserInfo{Nick: testUserAlice, User: testUserAliceID}
	me := rc.GetMe()

	// Inbound DM from peer -> Receiver must be me.
	rc.dispatchText(testDMRoomID, "msg12345678901234", "", "", "", "hi from alice", peer, 1000)

	inEv := <-evCh
	if dm, ok := inEv.Data.(*bridge.DirectMessageEvent); assert.True(t, ok) {
		assert.Equal(t, testUserAliceID, dm.Sender.User)
		assert.Equal(t, testUserMeID, dm.Receiver.User)
	}

	// Outbound DM from me -> Receiver must be peer.
	rc.dispatchText(testDMRoomID, "msg12345678901235", "", "", "", "hi from me", me, 1001)

	outEv := <-evCh
	if dm, ok := outEv.Data.(*bridge.DirectMessageEvent); assert.True(t, ok) {
		assert.Equal(t, testUserMeID, dm.Sender.User)
		assert.Equal(t, testUserAliceID, dm.Receiver.User)
	}

	// Inbound DM reaction from peer -> Receiver must be me.
	rc.OnReaction(&rocketchatclient.ReactionEvent{
		RoomID:    testDMRoomID,
		MessageID: "msg12345678901235",
		Username:  testUserAlice,
		Emoji:     ":+1:",
		Added:     true,
	})

	rxEv := <-evCh
	if rx, ok := rxEv.Data.(*bridge.ReactionAddEvent); assert.True(t, ok) {
		assert.Equal(t, "D", rx.ChannelType)
		assert.Equal(t, testUserAliceID, rx.Sender.User)
		assert.Equal(t, testUserMeID, rx.Receiver.User)
	}
}

func TestRocketChatTypingGatedAndHiddenReactionSkipsParentLookup(t *testing.T) {
	rc, evCh, _ := newTestBridge(t, "[rocketchat]\nHideReactions = true\n", historySearchHandler(t))

	// Typing is dropped when EnableTyping is false (default).
	rc.OnTyping(testDMRoomID, testUserAlice)
	assert.Empty(t, evCh)

	// Cached host matches parsed server host.
	assert.NotEmpty(t, rc.host)
	assert.Equal(t, rc.host, rc.serverHost())

	// Direct DM peer ID lookups resolve from room.UIDs.
	meID, peerID, ok := rc.GetDMUserIDs(testDMRoomID)
	assert.True(t, ok)
	assert.Equal(t, testUserMeID, meID)
	assert.Equal(t, testUserAliceID, peerID)

	otherID, ok := rc.GetDMOtherUserID(testDMRoomID, testUserMeID)
	assert.True(t, ok)
	assert.Equal(t, testUserAliceID, otherID)

	// Own reaction is dropped early when ShowOwnReactions is false.
	rc.OnReaction(&rocketchatclient.ReactionEvent{
		RoomID:    testGenRoomID,
		MessageID: "msg99999999999999",
		UserID:    testUserMeID,
		Emoji:     ":+1:",
		Added:     true,
	})
	assert.Empty(t, evCh)

	// Peer reaction with HideReactions = true still emits event (preserving mm-go-irckit side effects)
	// with empty parent Message summary (skipping parent REST fetch).
	rc.OnReaction(&rocketchatclient.ReactionEvent{
		RoomID:    testDMRoomID,
		MessageID: "msg99999999999999",
		UserID:    testUserAliceID,
		Emoji:     ":+1:",
		Added:     true,
	})

	rxEv := <-evCh
	if rx, ok := rxEv.Data.(*bridge.ReactionAddEvent); assert.True(t, ok) {
		assert.Empty(t, rx.Message)
		assert.Equal(t, testUserAliceID, rx.Sender.User)
	}
}

func newTestBridgeWithUsersList(t *testing.T, usersHandler http.HandlerFunc) *RocketChat {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/websocket" {
			serveMockDDP(w, r)

			return
		}

		if r.URL.Path == "/api/v1/users.list" {
			usersHandler(w, r)

			return
		}

		if writeHydrateResponse(t, w, r.URL.Path) {
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	cfg := loadTestConfig(t, "")
	evCh := make(chan *bridge.Event, 64)
	ready := make(chan struct{})

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	br, _, err := New(ctx, cfg, bridge.Credentials{Server: srv.URL, Token: testUserMeID + ":secretToken"}, evCh, func() {
		close(ready)
	})
	if err != nil {
		t.Fatal(err)
	}

	rc, ok := br.(*RocketChat)
	if !ok {
		t.Fatalf("expected *RocketChat, got %T", br)
	}

	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for RocketChat Ready callback")
	}

	waitTestUsersLoaded(t, rc, evCh)

	t.Cleanup(func() {
		_ = rc.Logout(t.Context())
	})

	return rc
}

func TestRocketChatUsersListProbeCountOneAndPagination(t *testing.T) {
	t.Run("oversized_server_bails_after_count1_probe", func(t *testing.T) {
		var (
			mu    sync.Mutex
			calls []string
		)

		rc := newTestBridgeWithUsersList(t, func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()

			assert.Empty(t, q.Get("query"))
			assert.Empty(t, q.Get("fields"))

			mu.Lock()

			calls = append(calls, q.Get("offset")+":"+q.Get("count"))
			mu.Unlock()

			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"total":          621448,
				"users": []map[string]any{
					{testFieldID: testUserMeID, testFieldUsername: testUserMeNick, testFieldName: testUserMeName, testFieldActive: true},
				},
			})
		})

		partial, total := rc.UsersPartial()
		assert.True(t, partial)
		assert.Equal(t, 621448, total)

		mu.Lock()
		assert.Equal(t, []string{"0:1"}, calls)
		mu.Unlock()
	})

	t.Run("normal_server_paginates_after_count1_probe", func(t *testing.T) {
		allUsers := []map[string]any{
			{testFieldID: testUserMeID, testFieldUsername: testUserMeNick, testFieldName: testUserMeName, testFieldActive: true},
			{testFieldID: testUserAliceID, testFieldUsername: testUserAlice, testFieldName: "Alice", testFieldActive: true},
			{testFieldID: "uBob", testFieldUsername: "bob", testFieldName: "Bob", testFieldActive: true},
		}

		var (
			mu    sync.Mutex
			calls []string
		)

		rc := newTestBridgeWithUsersList(t, func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()

			assert.Empty(t, q.Get("query"))
			assert.Empty(t, q.Get("fields"))

			offset, _ := strconv.Atoi(q.Get("offset"))
			count, _ := strconv.Atoi(q.Get("count"))

			mu.Lock()

			calls = append(calls, q.Get("offset")+":"+q.Get("count"))
			mu.Unlock()

			end := min(offset+count, len(allUsers))
			page := allUsers[min(offset, len(allUsers)):end]

			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"total":          len(allUsers),
				"users":          page,
			})
		})

		partial, total := rc.UsersPartial()
		assert.False(t, partial)
		assert.Equal(t, 3, total)

		mu.Lock()
		assert.Equal(t, []string{"0:1", "1:100"}, calls)
		mu.Unlock()

		bob := rc.GetUser(t.Context(), "uBob")
		assert.NotNil(t, bob)
		assert.Equal(t, "bob", bob.Nick)
	})
}

func TestRocketChatUsersListFiltersInactiveUsers(t *testing.T) {
	allUsers := []map[string]any{
		{testFieldID: testUserMeID, testFieldUsername: testUserMeNick, testFieldName: testUserMeName, testFieldActive: true},
		{testFieldID: "uInactive", testFieldUsername: "deactivated", testFieldName: "Deactivated", testFieldActive: false},
		{testFieldID: "uOmitted", testFieldUsername: "omitted", testFieldName: "Omitted"},
	}

	var (
		mu    sync.Mutex
		calls []string
	)

	rc := newTestBridgeWithUsersList(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		offset, _ := strconv.Atoi(q.Get("offset"))
		count, _ := strconv.Atoi(q.Get("count"))

		mu.Lock()

		calls = append(calls, q.Get("offset")+":"+q.Get("count"))
		mu.Unlock()

		end := min(offset+count, len(allUsers))
		page := allUsers[min(offset, len(allUsers)):end]

		writeJSON(t, w, map[string]any{
			testFieldSuccess: true,
			"total":          len(allUsers),
			"users":          page,
		})
	})

	mu.Lock()
	assert.Equal(t, []string{"0:1", "1:100"}, calls)
	mu.Unlock()

	users := rc.GetUsers()
	byID := make(map[string]string, len(users))

	for _, u := range users {
		byID[u.User] = u.Nick
	}

	assert.Equal(t, testUserMeNick, byID[testUserMeID])
	assert.Equal(t, "omitted", byID["uOmitted"])
	assert.NotContains(t, byID, "uInactive")
}

func TestRocketChatSelfDMAndSyntheticDMClassification(t *testing.T) {
	rc := newTestBridgeWithUsersList(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{
			testFieldSuccess: true,
			"total":          2,
			"users": []map[string]any{
				{testFieldID: testUserMeID, testFieldUsername: testUserMeNick, testFieldName: testUserMeName, testFieldActive: true},
				{testFieldID: testUserAliceID, testFieldUsername: testUserAlice, testFieldName: "Alice", testFieldActive: true},
			},
		})
	})

	// B1: With only a 1:1 DM with Alice cached, GetDMChannelID for self must NOT return Alice's DM.
	assert.Equal(t, testDMRoomID, rc.GetDMChannelID(t.Context(), testUserAliceID))
	assert.Empty(t, rc.GetDMChannelID(t.Context(), testUserMeID))

	// Self-DM helper checks for both [me] and [me, me] representations.
	assert.True(t, isSelfDMRoom(&rocketchatclient.Room{ID: "self1", Type: rocketchatclient.RoomTypeDirect, UIDs: []string{testUserMeID}}, testUserMeID))
	assert.True(t, isSelfDMRoom(&rocketchatclient.Room{ID: "self2", Type: rocketchatclient.RoomTypeDirect, UIDs: []string{testUserMeID, testUserMeID}}, testUserMeID))
	assert.False(t, isSelfDMRoom(&rocketchatclient.Room{ID: testDMRoomID, Type: rocketchatclient.RoomTypeDirect, UIDs: []string{testUserMeID, testUserAliceID}}, testUserMeID))

	peerID, ok := rc.dmPeerID(&rocketchatclient.Room{ID: "self2", Type: rocketchatclient.RoomTypeDirect, UIDs: []string{testUserMeID, testUserMeID}})
	assert.True(t, ok)
	assert.Equal(t, testUserMeID, peerID)

	// Synthetic DM room from subscriptions-changed arriving before rooms-changed (UIDs empty).
	syntheticDM := &rocketchatclient.Room{
		ID:   testUserMeID + "uBb",
		Type: rocketchatclient.RoomTypeDirect,
		Name: "bob",
	}
	assert.True(t, rc.isOneToOneDM(syntheticDM))

	peerID, ok = rc.dmPeerID(syntheticDM)
	assert.True(t, ok)
	assert.Equal(t, "uBb", peerID)

	groupDM := &rocketchatclient.Room{
		ID:         "GROUPDM1234567890",
		Type:       rocketchatclient.RoomTypeDirect,
		Name:       "alice, bob",
		UsersCount: 3,
	}
	assert.False(t, rc.isOneToOneDM(groupDM))
}

func TestRocketChatJoinDoesNotMatchDMUser(t *testing.T) {
	var (
		mu             sync.Mutex
		usersInfoCalls int
		joinBody       map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/websocket":
			serveMockDDP(w, r)
		case "/api/v1/me":
			writeJSON(t, w, map[string]any{testFieldSuccess: true, testFieldID: testUserMeID, testFieldUsername: testUserMeNick, testFieldName: testUserMeName})
		case "/api/v1/subscriptions.get":
			writeJSON(t, w, map[string]any{testFieldSuccess: true, "update": []map[string]any{
				{testFieldRID: testDMRoomID, "t": "d", testFieldName: testUserAlice, "open": true},
			}})
		case "/api/v1/rooms.get":
			writeJSON(t, w, map[string]any{testFieldSuccess: true, "update": []map[string]any{
				{testFieldID: testDMRoomID, "t": "d", "uids": []string{testUserMeID, testUserAliceID}},
			}})
		case "/api/v1/users.list":
			writeJSON(t, w, map[string]any{testFieldSuccess: true, "total": 1, "users": []map[string]any{
				{testFieldID: testUserMeID, testFieldUsername: testUserMeNick, testFieldName: testUserMeName, testFieldActive: true},
			}})
		case "/api/v1/users.info":
			mu.Lock()
			usersInfoCalls++
			mu.Unlock()
			writeJSON(t, w, map[string]any{testFieldSuccess: false})
		case "/api/v1/channels.info":
			writeJSON(t, w, map[string]any{testFieldSuccess: true, "channel": map[string]any{testFieldID: "CHAN_ALICE", testFieldName: testUserAlice, "t": "c"}})
		case "/api/v1/channels.join":
			_ = json.NewDecoder(r.Body).Decode(&joinBody)

			writeJSON(t, w, map[string]any{testFieldSuccess: true, "channel": map[string]any{testFieldID: "CHAN_ALICE", testFieldName: testUserAlice, "t": "c", "topic": "channel topic"}})
		default:
			writeJSON(t, w, map[string]any{testFieldSuccess: true})
		}
	}))
	t.Cleanup(srv.Close)

	cfg := loadTestConfig(t, "")
	evCh := make(chan *bridge.Event, 64)

	br, _, err := New(t.Context(), cfg, bridge.Credentials{
		Server: srv.URL,
		Login:  testUserMeID,
		Token:  testUserMeID + ":tok",
	}, evCh, nil, nil)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	rc, ok := br.(*RocketChat)
	if !ok {
		t.Fatalf("expected *RocketChat, got %T", br)
	}

	t.Cleanup(func() { _ = rc.Logout(t.Context()) })

	roomID, topic, err := rc.Join(t.Context(), testUserAlice)
	if err != nil {
		t.Fatalf("Join failed: %v", err)
	}

	assert.Equal(t, "CHAN_ALICE", roomID)
	assert.Equal(t, "channel topic", topic)

	mu.Lock()
	assert.Equal(t, 0, usersInfoCalls)
	assert.Equal(t, "CHAN_ALICE", joinBody["roomId"])
	mu.Unlock()
}

func TestRocketChatChannelUserPrefixAndUserCount(t *testing.T) {
	rc, _, _ := newTestBridge(t, "", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/channels.members":
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"total":          3,
				"members": []map[string]any{
					{testFieldID: testUserMeID, testFieldUsername: testUserMeNick, testFieldName: "Haw", testFieldRoles: []string{"admin"}},
					{testFieldID: testUserAliceID, testFieldUsername: testUserAlice, testFieldName: "AliceDev", "type": "bot"},
					{testFieldID: "uOwner", testFieldUsername: "owner", testFieldName: "Room Owner"},
					{testFieldID: "uRegular", testFieldUsername: "regular", testFieldName: "Regular User"},
				},
			})
		case "/api/v1/channels.roles":
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				testFieldRoles: []map[string]any{
					{testFieldID: "rr1", testFieldRID: testGenRoomID, "u": map[string]any{testFieldID: "uOwner", testFieldUsername: "owner"}, testFieldRoles: []string{"owner"}},
					{testFieldID: "rr2", testFieldRID: testGenRoomID, "u": map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice}, testFieldRoles: []string{"moderator"}},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	_, err := rc.GetChannelUsers(t.Context(), testGenRoomID)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "@", rc.ChannelUserPrefix(testGenRoomID, "uOwner"))
	assert.Equal(t, "+", rc.ChannelUserPrefix(testGenRoomID, testUserAliceID))
	assert.Equal(t, "@", rc.ChannelUserPrefix(testGenRoomID, testUserMeID))
	assert.Empty(t, rc.ChannelUserPrefix(testGenRoomID, "uRegular"))
	assert.Empty(t, rc.ChannelUserPrefix(testGenRoomID, "uMissing"))
	assert.Empty(t, rc.ChannelUserPrefix("", "uOwner"))
	assert.Empty(t, rc.ChannelUserPrefix(testGenRoomID, ""))

	assert.Equal(t, len(rc.rc.Users()), rc.GetUserCount())
	assert.Equal(t, 4, rc.GetUserCount())
}

func newBenchRocketChatBridge(b *testing.B, numUsers int) *RocketChat {
	b.Helper()

	users := make([]map[string]any, 0, numUsers)
	users = append(users, map[string]any{
		testFieldID:       testUserMeID,
		testFieldUsername: testUserMeNick,
		testFieldName:     testUserMeName,
		testFieldActive:   true,
		testFieldRoles:    []string{"admin"},
	})

	for i := 1; i < numUsers; i++ {
		id := "u" + strconv.Itoa(i)
		users = append(users, map[string]any{
			testFieldID:       id,
			testFieldUsername: "user" + strconv.Itoa(i),
			testFieldName:     "User " + strconv.Itoa(i),
			testFieldActive:   true,
			testFieldRoles:    []string{"user"},
		})
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/websocket" {
			serveMockDDP(w, r)

			return
		}

		w.Header().Set("Content-Type", "application/json")

		var payload any

		switch r.URL.Path {
		case "/api/v1/me":
			payload = map[string]any{testFieldID: testUserMeID, testFieldUsername: testUserMeNick, testFieldName: testUserMeName, testFieldActive: true, testFieldSuccess: true}
		case "/api/v1/subscriptions.get":
			payload = map[string]any{testFieldSuccess: true, "update": []map[string]any{{testFieldID: "sub1", testFieldRID: testGenRoomID, testFieldName: "general", "t": "c", "open": true}}}
		case "/api/v1/rooms.get":
			payload = map[string]any{testFieldSuccess: true, "update": []map[string]any{{testFieldID: testGenRoomID, "t": "c", testFieldName: "general"}}}
		case "/api/v1/users.list":
			payload = map[string]any{testFieldSuccess: true, "total": len(users), "users": users}
		case "/api/v1/channels.roles":
			payload = map[string]any{
				testFieldSuccess: true,
				testFieldRoles: []map[string]any{
					{testFieldID: "rr1", testFieldRID: testGenRoomID, "u": map[string]any{testFieldID: "u1", testFieldUsername: "user1"}, testFieldRoles: []string{"moderator"}},
				},
			}
		case "/api/v1/channels.members":
			payload = map[string]any{testFieldSuccess: true, "total": len(users), "members": users}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}

		_ = json.NewEncoder(w).Encode(payload)
	}))
	b.Cleanup(srv.Close)

	cfgPath := filepath.Join(b.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(""), 0o600)
	if err != nil {
		b.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("bench", pflag.ContinueOnError))
	if err != nil {
		b.Fatal(err)
	}

	evCh := make(chan *bridge.Event, 64)
	ready := make(chan struct{})

	br, _, err := New(b.Context(), cfg, bridge.Credentials{Server: srv.URL, Token: testUserMeID + ":secretToken"}, evCh, func() {
		close(ready)
	})
	if err != nil {
		b.Fatal(err)
	}

	rc, ok := br.(*RocketChat)
	if !ok {
		b.Fatalf("expected *RocketChat, got %T", br)
	}

	b.Cleanup(func() { _ = rc.Logout(b.Context()) })

	<-ready

	_, err = rc.GetChannelUsers(b.Context(), testGenRoomID)
	if err != nil {
		b.Fatal(err)
	}

	return rc
}

func BenchmarkRocketChatChannelUserPrefix(b *testing.B) {
	rc := newBenchRocketChatBridge(b, 100)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = rc.ChannelUserPrefix(testGenRoomID, "u2")
	}
}

func BenchmarkRocketChatGetUserCount(b *testing.B) {
	rc := newBenchRocketChatBridge(b, 100)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = rc.GetUserCount()
	}
}

func TestRocketChatOnReconnect(t *testing.T) {
	tests := []struct {
		name     string
		toml     string
		ready    bool
		downtime time.Duration
		wantCall bool
	}{
		{name: "skips when not ready", ready: false, downtime: 30 * time.Minute},
		{name: "skips brief disconnect below default 15m", ready: true, downtime: 10 * time.Second},
		{name: "triggers at default 15m threshold", ready: true, downtime: 15 * time.Minute, wantCall: true},
		{name: "skips below 5m HeavySyncThreshold", toml: "[rocketchat]\nHeavySyncThreshold = \"5m\"\n", ready: true, downtime: 4 * time.Minute},
		{name: "triggers at 5m HeavySyncThreshold", toml: "[rocketchat]\nHeavySyncThreshold = \"5m\"\n", ready: true, downtime: 5 * time.Minute, wantCall: true},
		{name: "triggers on brief disconnect with ForceSyncOnReconnect", toml: "[rocketchat]\nForceSyncOnReconnect = true\n", ready: true, downtime: 10 * time.Second, wantCall: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadTestConfig(t, tc.toml)

			called := make(chan struct{}, 1)
			eventChan := make(chan *bridge.Event, 1)
			r := &RocketChat{
				cfg:       cfg,
				ctx:       t.Context(),
				eventChan: eventChan,
				onConnect: func() { called <- struct{}{} },
			}
			r.ready.Store(tc.ready)
			r.OnReconnect(tc.downtime)

			if tc.ready {
				select {
				case ev := <-eventChan:
					assert.IsType(t, &bridge.ReconnectEvent{}, ev.Data)
				case <-time.After(time.Second):
					t.Fatal("expected ReconnectEvent to be emitted")
				}
			} else {
				select {
				case ev := <-eventChan:
					t.Fatalf("unexpected event %T when not ready", ev.Data)
				case <-time.After(50 * time.Millisecond):
				}
			}

			if tc.wantCall {
				select {
				case <-called:
				case <-time.After(time.Second):
					t.Fatal("expected onConnect to be called")
				}

				return
			}

			select {
			case <-called:
				t.Fatal("onConnect should not be called")
			case <-time.After(50 * time.Millisecond):
			}
		})
	}
}

type testDDPConn struct {
	conn *websocket.Conn
	mu   sync.Mutex
}

func (c *testDDPConn) writeJSON(v any) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.conn.WriteJSON(v)
}

func (c *testDDPConn) close() error {
	return c.conn.Close()
}

func serveControllableDDP(w http.ResponseWriter, r *http.Request, onConn func(conn *testDDPConn)) {
	upgrader := websocket.Upgrader{}

	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()

	conn := &testDDPConn{conn: ws}

	if onConn != nil {
		onConn(conn)
	}

	for {
		_, raw, readErr := ws.ReadMessage()
		if readErr != nil {
			return
		}

		var frame struct {
			Msg  string   `json:"msg"`
			ID   string   `json:"id"`
			Subs []string `json:"subs"`
		}

		if json.Unmarshal(raw, &frame) != nil {
			continue
		}

		switch frame.Msg {
		case "connect":
			_ = conn.writeJSON(map[string]any{testFieldMsg: "connected", "session": "s1"})
		case "method":
			_ = conn.writeJSON(map[string]any{testFieldMsg: "result", "id": frame.ID, "result": map[string]any{"id": testUserMeID}})
		case "sub":
			_ = conn.writeJSON(map[string]any{testFieldMsg: "ready", "subs": []string{frame.ID}})
		case "ping":
			_ = conn.writeJSON(map[string]any{testFieldMsg: "pong", "id": frame.ID})
		}
	}
}

func newControllableTestBridge(t *testing.T, tomlContent string, extra http.HandlerFunc) (*RocketChat, chan *bridge.Event, chan struct{}, chan *testDDPConn) {
	t.Helper()

	connCh := make(chan *testDDPConn, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/websocket" {
			serveControllableDDP(w, r, func(conn *testDDPConn) {
				select {
				case connCh <- conn:
				default:
				}
			})

			return
		}

		if writeHydrateResponse(t, w, r.URL.Path) {
			return
		}

		if extra != nil {
			extra(w, r)

			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	cfg := loadTestConfig(t, tomlContent)
	evCh := make(chan *bridge.Event, 64)
	onConnectCh := make(chan struct{}, 4)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	br, _, err := New(ctx, cfg, bridge.Credentials{Server: srv.URL, Token: testUserMeID + ":secretToken"}, evCh, func() {
		onConnectCh <- struct{}{}
	})
	if err != nil {
		t.Fatal(err)
	}

	rc, ok := br.(*RocketChat)
	if !ok {
		t.Fatalf("expected *RocketChat, got %T", br)
	}

	t.Cleanup(func() { _ = rc.Logout(t.Context()) })

	select {
	case <-onConnectCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial Ready onConnect")
	}

	waitTestUsersLoaded(t, rc, evCh)

	return rc, evCh, onConnectCh, connCh
}

func collectUntilReconnect(t *testing.T, evCh <-chan *bridge.Event) []*bridge.ChannelMessageEvent {
	t.Helper()

	var (
		msgEvents []*bridge.ChannelMessageEvent
		deadline  = time.After(5 * time.Second)
	)

	for {
		select {
		case ev := <-evCh:
			switch data := ev.Data.(type) {
			case *bridge.ReconnectEvent:
				return msgEvents
			case *bridge.ChannelMessageEvent:
				msgEvents = append(msgEvents, data)
			case *bridge.ChannelAddEvent:
				t.Fatalf("unexpected old system join event replayed: %+v", data)
			}
		case <-deadline:
			t.Fatal("timed out waiting for ReconnectEvent after brief disconnect")
		}
	}
}

func TestRocketChatReconnectSyncSkipsOldUpdatedMessagesAndKeepsMemberCache(t *testing.T) {
	var (
		memberCalls atomic.Int32
		syncCalls   atomic.Int32
	)

	now := time.Now().UTC()
	oldTS := now.Add(-30 * 24 * time.Hour).Format(time.RFC3339Nano)
	oldEditTS := now.Add(-48 * time.Hour).Format(time.RFC3339Nano)
	nowTS := now.Add(time.Second).Format(time.RFC3339Nano)

	rc, evCh, onConnectCh, connCh := newControllableTestBridge(t, "", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/channels.members":
			memberCalls.Add(1)
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"total":          2,
				"members": []map[string]any{
					{testFieldID: testUserMeID, testFieldUsername: testUserMeNick, testFieldName: testUserMeName},
					{testFieldID: testUserAliceID, testFieldUsername: testUserAlice, testFieldName: "AliceDev"},
				},
			})
		case "/api/v1/channels.roles":
			writeJSON(t, w, map[string]any{testFieldSuccess: true, testFieldRoles: []map[string]any{}})
		case "/api/v1/chat.syncMessages":
			syncCalls.Add(1)

			if r.URL.Query().Get("roomId") != testGenRoomID {
				writeJSON(t, w, map[string]any{testFieldSuccess: true, "result": map[string]any{"updated": []any{}, "deleted": []any{}}})

				return
			}

			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"result": map[string]any{
					"updated": []map[string]any{
						{
							testFieldID:  "oldRoot1234567890",
							testFieldRID: testGenRoomID,
							testFieldMsg: "six week old thread parent",
							"ts":         oldTS,
							"_updatedAt": nowTS,
							"tcount":     1,
							"u":          map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice},
						},
						{
							testFieldID:  "oldEdited12345678",
							testFieldRID: testGenRoomID,
							testFieldMsg: "edited two days ago then reacted",
							"ts":         oldTS,
							"editedAt":   oldEditTS,
							"_updatedAt": nowTS,
							"u":          map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice},
						},
						{
							testFieldID:  "oldSys12345678901",
							testFieldRID: testGenRoomID,
							testFieldMsg: testUserAlice,
							"t":          "uj",
							"ts":         oldTS,
							"_updatedAt": nowTS,
							"u":          map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice},
						},
						{
							testFieldID:  "oldEditedNow12345",
							testFieldRID: testGenRoomID,
							testFieldMsg: "edited while disconnected",
							"ts":         oldTS,
							"editedAt":   nowTS,
							"_updatedAt": nowTS,
							"u":          map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice},
						},
						{
							testFieldID:  "newReply123456789",
							testFieldRID: testGenRoomID,
							testFieldMsg: "fresh reply in thread",
							"ts":         nowTS,
							"_updatedAt": nowTS,
							"tmid":       "oldRoot1234567890",
							"u":          map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice},
						},
					},
					"deleted": []any{},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// Populate roomMembers cache before disconnecting.
	_, err := rc.GetChannelUsers(t.Context(), testGenRoomID)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, int32(1), memberCalls.Load())

	// Force a brief WebSocket drop to trigger reconnect recovery.
	firstConn := <-connCh
	_ = firstConn.close()

	msgEvents := collectUntilReconnect(t, evCh)

	assert.GreaterOrEqual(t, syncCalls.Load(), int32(1), "brief reconnect should use chat.syncMessages")

	// Brief reconnect must NOT trigger a second onConnect (channel sync).
	select {
	case <-onConnectCh:
		t.Fatal("brief reconnect below HeavySyncThreshold must not trigger onConnect")
	case <-time.After(150 * time.Millisecond):
	}

	if assert.Len(t, msgEvents, 2) {
		assert.Equal(t, "oldEditedNow12345", msgEvents[0].MessageID)
		assert.Equal(t, "post_edited", msgEvents[0].Event)
		assert.Equal(t, "newReply123456789", msgEvents[1].MessageID)
		assert.Empty(t, msgEvents[1].Event)
		assert.Equal(t, "oldRoot1234567890", msgEvents[1].ParentID)
	}

	// The skipped old thread root should still be cached for reply context lookups.
	cachedRoot, ok := rc.rc.CachedMessage("oldRoot1234567890")
	assert.True(t, ok)

	if ok {
		assert.Equal(t, "six week old thread parent", cachedRoot.Text)
	}

	// Room member cache must remain intact after a brief reconnect.
	_, err = rc.GetChannelUsers(t.Context(), testGenRoomID)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, int32(1), memberCalls.Load())
}

func TestRocketChatForceSyncOnReconnectSkipsSyncMessagesAndTriggersOnConnect(t *testing.T) {
	var (
		memberCalls atomic.Int32
		syncCalls   atomic.Int32
	)

	rc, evCh, onConnectCh, connCh := newControllableTestBridge(t, "[rocketchat]\nForceSyncOnReconnect = true\n", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/channels.members":
			memberCalls.Add(1)
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"total":          1,
				"members": []map[string]any{
					{testFieldID: testUserMeID, testFieldUsername: testUserMeNick, testFieldName: testUserMeName},
				},
			})
		case "/api/v1/channels.roles":
			writeJSON(t, w, map[string]any{testFieldSuccess: true, testFieldRoles: []map[string]any{}})
		case "/api/v1/chat.syncMessages":
			syncCalls.Add(1)
			writeJSON(t, w, map[string]any{testFieldSuccess: true, "result": map[string]any{"updated": []any{}, "deleted": []any{}}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	_, err := rc.GetChannelUsers(t.Context(), testGenRoomID)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, int32(1), memberCalls.Load())

	firstConn := <-connCh
	_ = firstConn.close()

	select {
	case ev := <-evCh:
		assert.IsType(t, &bridge.ReconnectEvent{}, ev.Data)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ReconnectEvent")
	}

	select {
	case <-onConnectCh:
	case <-time.After(5 * time.Second):
		t.Fatal("expected onConnect on ForceSyncOnReconnect")
	}

	assert.Equal(t, int32(0), syncCalls.Load(), "ForceSyncOnReconnect must skip chat.syncMessages so history replay handles missed messages")

	// Member cache should have been invalidated for heavy/forced reconnect.
	_, err = rc.GetChannelUsers(t.Context(), testGenRoomID)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, int32(2), memberCalls.Load())
}

func TestRocketChatLiveStreamSkipsUnseenThreadRootUpdate(t *testing.T) {
	rc, evCh, _, connCh := newControllableTestBridge(t, "", nil)

	conn := <-connCh
	nowTS := time.Now().UTC().Format(time.RFC3339Nano)

	// Rocket.Chat broadcasts the updated thread root (tcount > 0) alongside a live thread reply.
	err := conn.writeJSON(map[string]any{
		testFieldMsg: "changed",
		"collection": "stream-room-messages",
		"fields": map[string]any{
			"eventName": "__my_messages__",
			"args": []any{
				map[string]any{
					testFieldID:  "preLoginRoot12345",
					testFieldRID: testGenRoomID,
					testFieldMsg: "ancient thread root",
					"ts":         testTS1,
					"tcount":     2,
					"u":          map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	err = conn.writeJSON(map[string]any{
		testFieldMsg: "changed",
		"collection": "stream-room-messages",
		"fields": map[string]any{
			"eventName": "__my_messages__",
			"args": []any{
				map[string]any{
					testFieldID:  "liveReply12345678",
					testFieldRID: testGenRoomID,
					testFieldMsg: "live reply text",
					"ts":         nowTS,
					"tmid":       "preLoginRoot12345",
					"u":          map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	select {
	case ev := <-evCh:
		msgEv, ok := ev.Data.(*bridge.ChannelMessageEvent)
		if !assert.True(t, ok, "expected ChannelMessageEvent, got %T", ev.Data) {
			return
		}

		assert.Equal(t, "liveReply12345678", msgEv.MessageID)
		assert.Equal(t, "preLoginRoot12345", msgEv.ParentID)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for live thread reply event")
	}

	cachedRoot, ok := rc.rc.CachedMessage("preLoginRoot12345")
	assert.True(t, ok)

	if ok {
		assert.Equal(t, "ancient thread root", cachedRoot.Text)
	}
}

func TestRocketChatPR4aCacheOnlyTypingAndParityFixes(t *testing.T) {
	var (
		userInfoCalls atomic.Int32
		lastStatus    atomic.Value
	)

	rc, evCh, _ := newTestBridge(t, "EnableTyping = true\nClientTimeout = 17\n", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/users.info":
			userInfoCalls.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case "/api/v1/users.setStatus":
			var body struct {
				Status string `json:"status"`
			}

			_ = json.NewDecoder(r.Body).Decode(&body)
			lastStatus.Store(body.Status)
			writeJSON(t, w, map[string]any{testFieldSuccess: true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// Drain any startup events (e.g. users_loaded).
	for len(evCh) > 0 {
		<-evCh
	}

	// OnTyping for an uncached user must be cache-only (0 users.info HTTP calls).
	rc.OnTyping(testGenRoomID, "uncached_typer")
	assert.Zero(t, userInfoCalls.Load())
	assert.Empty(t, evCh)

	// OnTyping for a cached user emits a typing event.
	rc.OnTyping(testGenRoomID, testUserAlice)

	select {
	case ev := <-evCh:
		typingEv, ok := ev.Data.(*bridge.TypingEvent)
		if !ok {
			t.Fatalf("expected TypingEvent, got %T", ev.Data)
		}

		assert.Equal(t, testGenRoomID, typingEv.ChannelID)
		assert.Equal(t, testUserAlice, typingEv.Sender.Nick)
	case <-time.After(time.Second):
		t.Fatal("expected TypingEvent for cached user")
	}

	// SetStatus("dnd") maps to Rocket.Chat StatusBusy rather than StatusAway.
	err := rc.SetStatus(t.Context(), "dnd")
	if err != nil {
		t.Fatalf("SetStatus(dnd) failed: %v", err)
	}

	assert.Equal(t, rocketchatclient.StatusBusy, lastStatus.Load())

	// Ping performs live DDP WebSocket (default/"ws") and REST ("http") probes and respects canceled ctx.
	err = rc.Ping(t.Context())
	if err != nil {
		t.Fatalf("Ping(ws default) failed: %v", err)
	}

	err = rc.Ping(t.Context(), "http")
	if err != nil {
		t.Fatalf("Ping(http) failed: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	err = rc.Ping(canceledCtx)
	if err == nil {
		t.Fatal("expected Ping(ws) to fail with canceled ctx")
	}

	err = rc.Ping(canceledCtx, "http")
	if err == nil {
		t.Fatal("expected Ping(http) to fail with canceled ctx")
	}

	// During a transient WS reconnect, HTTP REST Ping still succeeds while WS Ping fails fast.
	rc.connected.Store(false)

	err = rc.Ping(t.Context(), "http")
	if err != nil {
		t.Fatalf("expected Ping(http) to succeed during transient WS reconnect, got %v", err)
	}

	err = rc.Ping(t.Context(), "ws")
	if err == nil {
		t.Fatal("expected Ping(ws) to fail while WS is disconnected")
	}

	rc.connected.Store(true)

	// GetLastSentMsgs formats [@@id] and preserves LRU order across repeated calls.
	rc.msgLastSentCache.Add("msg11111111111111", "#general: first")
	rc.msgLastSentCache.Add("msg22222222222222", "#general: second")

	wantLastSent := []string{
		"[@@msg22222222222222] #general: second",
		"[@@msg11111111111111] #general: first",
	}
	assert.Equal(t, wantLastSent, rc.GetLastSentMsgs())
	assert.Equal(t, wantLastSent, rc.GetLastSentMsgs())

	// GetDMOtherUserID honors the caller-provided myUserID parameter.
	otherForMe, ok := rc.GetDMOtherUserID(testDMRoomID, testUserMeID)
	assert.True(t, ok)
	assert.Equal(t, testUserAliceID, otherForMe)

	otherForAlice, ok := rc.GetDMOtherUserID(testDMRoomID, testUserAliceID)
	assert.True(t, ok)
	assert.Equal(t, testUserMeID, otherForAlice)

	// History conversion and DM peer resolution respect caller ctx cancellation without hitting the network.
	assert.Nil(t, rc.dmPeer(canceledCtx, &rocketchatclient.Room{
		ID:   "DM_UNCACHED_12345",
		Type: rocketchatclient.RoomTypeDirect,
		UIDs: []string{testUserMeID, "uUncachedDM"},
	}))
	assert.NotNil(t, rc.GetDMUser(t.Context(), testDMRoomID))

	evts := rc.msgsToEvents(canceledCtx, []rocketchatclient.Message{
		{
			ID:        "histMsg1234567890",
			RoomID:    testGenRoomID,
			Text:      "reply",
			ThreadID:  "missingParent1234",
			User:      rocketchatclient.UserRef{ID: "uUncached", Username: "ghost"},
			Timestamp: rocketchatclient.Timestamp{Time: time.Now()},
		},
	}, "replay", 0)
	assert.Len(t, evts, 1)
	assert.Zero(t, userInfoCalls.Load())
}

func recordMaxConcurrent(inFlight, maxSeen *atomic.Int32) func() {
	cur := inFlight.Add(1)

	for {
		prev := maxSeen.Load()
		if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
			break
		}
	}

	return func() {
		inFlight.Add(-1)
	}
}

func waitSignal(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()

	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func TestRocketChatPR4aTeardownReadyReconnectAndTransientDisconnect(t *testing.T) {
	var (
		inFlightReconnect atomic.Int32
		maxConcurrent     atomic.Int32
		reconnectCalls    atomic.Int32
		disconnectCalls   atomic.Int32
	)

	logoutStarted := make(chan struct{}, 1)
	releaseLogout := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/websocket":
			serveMockDDP(w, r)
		case r.URL.Path == "/api/v1/login":
			writeJSON(t, w, map[string]any{
				"status": "success",
				"data": map[string]any{
					"userId":    testUserMeID,
					"authToken": "session-tok",
				},
			})
		case r.URL.Path == "/api/v1/logout":
			select {
			case logoutStarted <- struct{}{}:
			default:
			}

			<-releaseLogout
			writeJSON(t, w, map[string]any{testFieldSuccess: true})
		case writeHydrateResponse(t, w, r.URL.Path):
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(releaseLogout) })

	cfg := loadTestConfig(t, "[rocketchat]\nForceSyncOnReconnect = true\n")
	evCh := make(chan *bridge.Event, 32)
	onConnectStarted := make(chan struct{}, 8)
	onConnectCh := make(chan struct{}, 8)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	// Password login ensures rocketchatclient.Logout() actually calls /api/v1/logout.
	br, _, err := New(ctx, cfg, bridge.Credentials{Server: srv.URL, Login: testUserMeNick, Pass: "secret-pass"}, evCh, func() {
		defer recordMaxConcurrent(&inFlightReconnect, &maxConcurrent)()

		select {
		case onConnectStarted <- struct{}{}:
		default:
		}

		reconnectCalls.Add(1)
		time.Sleep(25 * time.Millisecond)

		select {
		case onConnectCh <- struct{}{}:
		default:
		}
	}, func(error) {
		disconnectCalls.Add(1)
	})
	if err != nil {
		t.Fatal(err)
	}

	rc, ok := br.(*RocketChat)
	if !ok {
		t.Fatalf("expected *RocketChat, got %T", br)
	}

	waitSignal(t, onConnectStarted, "initial onConnect start")
	waitSignal(t, onConnectCh, "initial onConnect")

	// Calling Ready a second time must not panic or invoke onConnect again.
	callsBefore := reconnectCalls.Load()

	rc.Ready()
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, callsBefore, reconnectCalls.Load())

	// Rapid overlapping OnReconnect calls while pass 1 is in flight serialize and coalesce into one trailing pass.
	rc.OnReconnect(20 * time.Minute)
	waitSignal(t, onConnectStarted, "first serialized reconnect start")
	rc.OnReconnect(25 * time.Minute)
	rc.OnReconnect(30 * time.Minute)

	waitSignal(t, onConnectCh, "first serialized reconnect onConnect")
	waitSignal(t, onConnectCh, "coalesced trailing reconnect onConnect")
	assert.Equal(t, int32(1), maxConcurrent.Load(), "heavy reconnect onConnect calls must never overlap")

	// Logout returns promptly even while /api/v1/logout is blocked, and suppresses post-logout callbacks.
	start := time.Now()

	err = rc.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	assert.Less(t, time.Since(start), 500*time.Millisecond, "Logout must not block on slow /api/v1/logout")
	assert.False(t, rc.Connected())
	waitSignal(t, logoutStarted, "async /api/v1/logout request")

	// Late Ready() after Logout must not flip ready back to true.
	rc.Ready()
	assert.False(t, rc.ready.Load())

	// Late disconnect callback after Logout must be suppressed.
	discBefore := disconnectCalls.Load()

	rc.disconnectHandler([]func(error){func(error) { disconnectCalls.Add(1) }})(context.DeadlineExceeded)
	assert.Equal(t, discBefore, disconnectCalls.Load())
}

func TestRocketChatPR4bOwnDeleteAttributionAndDisableShowOwnModified(t *testing.T) {
	const (
		sentMsg1 = "sentOwnMsg1234567"
		sentMsg2 = "sentOwnMsg2345678"
	)

	var sendSeq atomic.Int32

	handler := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/chat.sendMessage":
			id := sentMsg1
			if sendSeq.Add(1) > 1 {
				id = sentMsg2
			}

			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"message": map[string]any{
					testFieldID:  id,
					testFieldRID: testGenRoomID,
				},
			})
		case "/api/v1/chat.delete":
			writeJSON(t, w, map[string]any{testFieldSuccess: true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}

	// With DisableShowOwnModified = false, own delete is attributed to Me with non-zero CreateAt.
	rcShow, evChShow, _ := newTestBridge(t, "", handler)

	for len(evChShow) > 0 {
		<-evChShow
	}

	msgID, err := rcShow.MsgChannel(t.Context(), testGenRoomID, "my own message")
	if err != nil {
		t.Fatalf("MsgChannel failed: %v", err)
	}

	assert.Equal(t, sentMsg1, msgID)
	rcShow.OnDelete(testGenRoomID, msgID)

	select {
	case ev := <-evChShow:
		chEv, ok := ev.Data.(*bridge.ChannelMessageEvent)
		if !ok {
			t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
		}

		assert.Equal(t, "post_deleted", chEv.Event)
		assert.Equal(t, testUserMeID, chEv.Sender.User)
		assert.True(t, chEv.Sender.Me)
		assert.Contains(t, chEv.Text, "my own message")
		assert.Positive(t, chEv.CreateAt)
	case <-time.After(time.Second):
		t.Fatal("expected own post_deleted event")
	}

	// With DisableShowOwnModified = true, own ModifyPost delete + DDP OnDelete echo is suppressed.
	sendSeq.Store(0)

	rcHide, evChHide, _ := newTestBridge(t, "[rocketchat]\nDisableShowOwnModified = true\n", handler)

	for len(evChHide) > 0 {
		<-evChHide
	}

	msgID2, err := rcHide.MsgChannel(t.Context(), testGenRoomID, "suppress my delete")
	if err != nil {
		t.Fatalf("MsgChannel failed: %v", err)
	}

	err = rcHide.ModifyPost(t.Context(), msgID2, "")
	if err != nil {
		t.Fatalf("ModifyPost delete failed: %v", err)
	}

	rcHide.OnDelete(testGenRoomID, msgID2)
	assert.Empty(t, evChHide)
}

func TestRocketChatPR4bRoomRemoveDeleteEventAndSeedRoomMetaPruning(t *testing.T) {
	var (
		failLeave   atomic.Bool
		onLeaveHook atomic.Value
	)

	rc, evCh, _ := newTestBridge(t, "", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/channels.leave":
			if fn, ok := onLeaveHook.Load().(func()); ok && fn != nil {
				fn()
			}

			if failLeave.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"success":false,"error":"leave failed"}`))

				return
			}

			writeJSON(t, w, map[string]any{testFieldSuccess: true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	for len(evCh) > 0 {
		<-evCh
	}

	// seedRoomMeta prunes stale rooms no longer in rc.Rooms().
	rc.roomMetaMu.Lock()
	rc.roomMeta["STALE_ROOM_123456"] = roomSnapshot{name: "stale"}
	rc.roomMetaMu.Unlock()

	rc.seedRoomMeta()

	rc.roomMetaMu.Lock()
	_, hasStale := rc.roomMeta["STALE_ROOM_123456"]
	_, hasGen := rc.roomMeta[testGenRoomID]
	rc.roomMetaMu.Unlock()

	assert.False(t, hasStale)
	assert.True(t, hasGen)

	// OnRoomRemove on a tracked non-DM channel emits ChannelDeleteEvent once.
	rc.OnRoomRemove(testGenRoomID)

	select {
	case ev := <-evCh:
		delEv, ok := ev.Data.(*bridge.ChannelDeleteEvent)
		if !ok {
			t.Fatalf("expected ChannelDeleteEvent, got %T", ev.Data)
		}

		assert.Equal(t, testGenRoomID, delEv.ChannelID)
	case <-time.After(time.Second):
		t.Fatal("expected ChannelDeleteEvent on OnRoomRemove")
	}

	// Duplicate OnRoomRemove for the same room is a no-op.
	rc.OnRoomRemove(testGenRoomID)
	assert.Empty(t, evCh)

	// OnRoomRemove for a 1:1 DM cleans metadata without emitting ChannelDeleteEvent.
	rc.OnRoomRemove(testDMRoomID)
	assert.Empty(t, evCh)

	// Failed Part restores roomMeta so a subsequent server-side OnRoomRemove still emits ChannelDeleteEvent.
	rc.seedRoomMeta()
	failLeave.Store(true)

	err := rc.Part(t.Context(), testGenRoomID)
	if err == nil {
		t.Fatal("expected Part error when /api/v1/channels.leave fails")
	}

	rc.roomMetaMu.Lock()
	_, restored := rc.roomMeta[testGenRoomID]
	rc.roomMetaMu.Unlock()
	assert.True(t, restored)

	// User-initiated Part removes roomMeta before LeaveRoom so a DDP OnRoomRemove arriving
	// mid-HTTP does not emit a spurious ChannelDeleteEvent.
	failLeave.Store(false)
	onLeaveHook.Store(func() {
		rc.OnRoomRemove(testGenRoomID)
	})

	err = rc.Part(t.Context(), testGenRoomID)
	if err != nil {
		t.Fatalf("Part failed: %v", err)
	}

	rc.OnRoomRemove(testGenRoomID)
	assert.Empty(t, evCh)
}

func TestRocketChatPR4bReactionParentContextZeroTimestampAndEmptyMessage(t *testing.T) {
	const (
		rootMsgID  = "rootThread1234567"
		replyMsgID = "replyThread123456"
	)

	rc, evCh, _ := newTestBridge(t, "", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/chat.getMessage":
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"message": map[string]any{
					testFieldID:  replyMsgID,
					testFieldRID: testGenRoomID,
					testFieldMsg: "thread reply body",
					"tmid":       rootMsgID,
					"u": map[string]any{
						testFieldID:       testUserAliceID,
						testFieldUsername: testUserAlice,
						testFieldName:     "AliceDev",
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	for len(evCh) > 0 {
		<-evCh
	}

	// OnReaction populates ParentID, ParentUser, and Message on both add and remove.
	rc.OnReaction(&rocketchatclient.ReactionEvent{
		RoomID:    testGenRoomID,
		MessageID: replyMsgID,
		UserID:    testUserAliceID,
		Username:  testUserAlice,
		Emoji:     ":thumbsup:",
		Added:     true,
	})

	select {
	case ev := <-evCh:
		rx, ok := ev.Data.(*bridge.ReactionAddEvent)
		if !ok {
			t.Fatalf("expected ReactionAddEvent, got %T", ev.Data)
		}

		assert.Equal(t, rootMsgID, rx.ParentID)
		assert.NotNil(t, rx.ParentUser)
		assert.Equal(t, testUserAliceID, rx.ParentUser.User)
		assert.Contains(t, rx.Message, "thread reply body")
	case <-time.After(time.Second):
		t.Fatal("expected ReactionAddEvent")
	}

	rc.OnReaction(&rocketchatclient.ReactionEvent{
		RoomID:    testGenRoomID,
		MessageID: replyMsgID,
		UserID:    testUserAliceID,
		Username:  testUserAlice,
		Emoji:     ":thumbsup:",
		Added:     false,
	})

	select {
	case ev := <-evCh:
		rx, ok := ev.Data.(*bridge.ReactionRemoveEvent)
		if !ok {
			t.Fatalf("expected ReactionRemoveEvent, got %T", ev.Data)
		}

		assert.Equal(t, rootMsgID, rx.ParentID)
		assert.NotNil(t, rx.ParentUser)
		assert.Equal(t, testUserAliceID, rx.ParentUser.User)
	case <-time.After(time.Second):
		t.Fatal("expected ReactionRemoveEvent")
	}

	// HideReplies = true still populates ParentID and ParentUser while omitting Message.
	hideRepliesCfg := *rc.cfg.RocketChat()
	hideRepliesCfg.HideReplies = true

	pID, pUser, pText := rc.reactionParentContext(t.Context(), replyMsgID, &hideRepliesCfg)
	assert.Equal(t, rootMsgID, pID)
	assert.NotNil(t, pUser)
	assert.Equal(t, testUserAliceID, pUser.User)
	assert.Empty(t, pText)

	// Zero timestamps must emit CreateAt == 0 (never negative -62135596800000).
	rc.OnEdit(&rocketchatclient.Message{
		ID:     "zeroTsEdit1234567",
		RoomID: testGenRoomID,
		Text:   "edited without ts",
		User:   rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice},
	})

	select {
	case ev := <-evCh:
		chEv, ok := ev.Data.(*bridge.ChannelMessageEvent)
		if !ok {
			t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
		}

		assert.Zero(t, chEv.CreateAt)
	case <-time.After(time.Second):
		t.Fatal("expected post_edited event")
	}

	histEv := rc.msgToEvent(t.Context(), &rocketchatclient.Message{
		ID:     "zeroTsHist1234567",
		RoomID: testGenRoomID,
		Text:   "hist without ts",
		User:   rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice},
	}, "scrollback", 0)
	if histEv == nil {
		t.Fatal("expected historical event")
	}

	histChEv, ok := histEv.Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected ChannelMessageEvent, got %T", histEv.Data)
	}

	assert.Zero(t, histChEv.CreateAt)

	// Live OnMessage with empty text and no files must be dropped (matching msgToEvent).
	rc.OnMessage(&rocketchatclient.Message{
		ID:     "emptyLiveMsg12345",
		RoomID: testGenRoomID,
		Text:   "",
		User:   rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice},
	})
	assert.Empty(t, evCh)
}

func TestRocketChatGetMeFallbackIncludesServerHost(t *testing.T) {
	r := &RocketChat{
		rc:   &rocketchatclient.Client{},
		host: "chat.example.org",
	}

	me := r.GetMe()
	assert.True(t, me.Me)
	assert.Equal(t, "chat.example.org", me.Host)
}

func TestRocketChatLiveStreamDropsUnjoinedPublicRoomMessages(t *testing.T) {
	var (
		infoCalls   atomic.Int32
		memberCalls atomic.Int32
	)

	rc, evCh, _, connCh := newControllableTestBridge(t, "", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/channels.info":
			infoCalls.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case "/api/v1/channels.members":
			memberCalls.Add(1)
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	conn := <-connCh
	nowTS := time.Now().UTC().Format(time.RFC3339Nano)

	const unjoinedRoomID = "663472b1b5475c114258da1c"

	// Unjoined public channel edit tagged with roomParticipant: false must be dropped.
	err := conn.writeJSON(map[string]any{
		testFieldMsg: "changed",
		"collection": "stream-room-messages",
		"fields": map[string]any{
			"eventName": "__my_messages__",
			"args": []any{
				map[string]any{
					testFieldID:  "bQkRhpytP3ZTMYqPj",
					testFieldRID: unjoinedRoomID,
					testFieldMsg: "Hi everyone from an unjoined public channel",
					"ts":         nowTS,
					"editedAt":   nowTS,
					"u":          map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice},
				},
				map[string]any{
					"roomType":        "c",
					"roomParticipant": false,
					"roomName":        "Open-Source-AI-club",
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Unjoined public channel message without args[1] metadata must also be dropped.
	err = conn.writeJSON(map[string]any{
		testFieldMsg: "changed",
		"collection": "stream-room-messages",
		"fields": map[string]any{
			"eventName": "__my_messages__",
			"args": []any{
				map[string]any{
					testFieldID:  "unjoinedNoArg2Msg",
					testFieldRID: unjoinedRoomID,
					testFieldMsg: "Unjoined message without extraData",
					"ts":         nowTS,
					"u":          map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Follow with a joined room message as a barrier to confirm the unjoined frames were processed and dropped.
	err = conn.writeJSON(map[string]any{
		testFieldMsg: "changed",
		"collection": "stream-room-messages",
		"fields": map[string]any{
			"eventName": "__my_messages__",
			"args": []any{
				map[string]any{
					testFieldID:  "joinedAfterDrop12",
					testFieldRID: testGenRoomID,
					testFieldMsg: "hello in joined general",
					"ts":         nowTS,
					"u":          map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice},
				},
				map[string]any{
					"roomType":        "c",
					"roomParticipant": true,
					"roomName":        "general",
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	select {
	case ev := <-evCh:
		msgEv, ok := ev.Data.(*bridge.ChannelMessageEvent)
		if !assert.True(t, ok, "expected ChannelMessageEvent, got %T", ev.Data) {
			return
		}

		assert.Equal(t, testGenRoomID, msgEv.ChannelID)
		assert.Equal(t, "joinedAfterDrop12", msgEv.MessageID)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for joined channel message")
	}

	assert.Empty(t, evCh)
	assert.Zero(t, infoCalls.Load())
	assert.Zero(t, memberCalls.Load())
	assert.False(t, rc.IsChannelMember(unjoinedRoomID))
}

func TestRocketChatDisconnectHandlerGatesStartupAndAuthExpired(t *testing.T) {
	var (
		gotMu   sync.Mutex
		gotErrs []error
	)

	r := &RocketChat{}
	r.connected.Store(true)

	h := r.disconnectHandler([]func(error){func(err error) {
		gotMu.Lock()

		gotErrs = append(gotErrs, err)

		gotMu.Unlock()
	}})

	// Non-auth disconnect before Ready() is suppressed.
	h(context.DeadlineExceeded)
	assert.Empty(t, gotErrs)
	assert.False(t, r.authExpired.Load())
	assert.True(t, r.connected.Load())

	// ErrAuthExpired before initialLoginDone marks authExpired and clears connected
	// without invoking onDisconnect (New() returns the error directly).
	h(rocketchatclient.ErrAuthExpired)
	assert.True(t, r.authExpired.Load())
	assert.False(t, r.connected.Load())
	assert.Empty(t, gotErrs)

	if !errors.Is(r.storedAuthExpiredErr(), bridge.ErrAuthExpired) {
		t.Fatalf("expected stored bridge.ErrAuthExpired, got %v", r.storedAuthExpiredErr())
	}

	// ErrAuthExpired after initialLoginDone (even before Ready()) notifies caller once.
	r.authExpired.Store(false)
	r.authExpiredErr = nil
	r.connected.Store(true)
	r.initialLoginDone.Store(true)
	r.ready.Store(true)

	// Routine WS close wraps into bridge.ErrRoutineReconnect; ordinary error does not.
	h(errors.Join(rocketchatclient.ErrRoutineReconnect, errors.New("close 1001")))
	h(errors.New("connection closed"))

	gotMu.Lock()
	assert.Len(t, gotErrs, 2)

	if !errors.Is(gotErrs[0], bridge.ErrRoutineReconnect) || !errors.Is(gotErrs[0], rocketchatclient.ErrRoutineReconnect) {
		gotMu.Unlock()
		t.Fatalf("expected bridge.ErrRoutineReconnect wrapping rocketchatclient.ErrRoutineReconnect, got %v", gotErrs[0])
	}

	if errors.Is(gotErrs[1], bridge.ErrRoutineReconnect) {
		gotMu.Unlock()
		t.Fatalf("expected non-routine error, got %v", gotErrs[1])
	}

	gotErrs = nil
	gotMu.Unlock()

	r.ready.Store(false)

	h(rocketchatclient.ErrAuthExpired)
	h(rocketchatclient.ErrAuthExpired)
	assert.True(t, r.authExpired.Load())
	assert.False(t, r.connected.Load())

	if len(gotErrs) != 1 || !errors.Is(gotErrs[0], bridge.ErrAuthExpired) {
		t.Fatalf("expected 1 wrapped bridge.ErrAuthExpired, got %v", gotErrs)
	}

	// Non-auth disconnect after initialLoginDone + Ready() is forwarded.
	r.authExpired.Store(false)
	r.connected.Store(true)
	r.ready.Store(true)

	h(context.DeadlineExceeded)

	if len(gotErrs) != 2 || !errors.Is(gotErrs[1], context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded after Ready, got %v", gotErrs)
	}

	// Trailing non-auth disconnect after authExpired is suppressed.
	r.authExpired.Store(true)

	h(context.DeadlineExceeded)
	assert.Len(t, gotErrs, 2)

	// All disconnects after Logout are suppressed (including ErrAuthExpired).
	r.authExpired.Store(false)
	r.loggedOut.Store(true)

	h(rocketchatclient.ErrAuthExpired)
	assert.Len(t, gotErrs, 2)
}

func TestRocketChatIsLogExcludedChannelID(t *testing.T) {
	var _ bridge.LogExcludedChannelChecker = (*RocketChat)(nil)

	var infoCalls atomic.Int32

	rc, _, _ := newTestBridge(t, `
[rocketchat]
LogExcludeChannels = ["#general", "byIDRoom999", "#meta-only"]
`, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/channels.info" {
			infoCalls.Add(1)
		}

		w.WriteHeader(http.StatusNotFound)
	})

	// Cached public channel matches by IRC name; canonical ID matches even when uncached.
	assert.True(t, rc.IsLogExcludedChannelID(testGenRoomID))
	assert.True(t, rc.IsLogExcludedChannelID("byIDRoom999"))

	// 1:1 DM is never excluded as a channel.
	assert.False(t, rc.IsLogExcludedChannelID(testDMRoomID))

	// Uncached room does not match and never triggers network REST lookups.
	assert.False(t, rc.IsLogExcludedChannelID("uncachedRoom42"))
	assert.False(t, rc.IsLogExcludedChannelID(""))
	assert.Zero(t, infoCalls.Load())

	// Snapshot roomMeta fallback matches cached non-DM room and skips cached DM snapshot.
	rc.roomMetaMu.Lock()
	rc.roomMeta["metaRoom1"] = roomSnapshot{name: "meta-only", isDM: false}
	rc.roomMeta["metaDM1"] = roomSnapshot{name: "meta-only", isDM: true}
	rc.roomMetaMu.Unlock()

	assert.True(t, rc.IsLogExcludedChannelID("metaRoom1"))
	assert.False(t, rc.IsLogExcludedChannelID("metaDM1"))
	assert.Zero(t, infoCalls.Load())
}

func TestRocketChatGetChannelUserIDsAndVisitors(t *testing.T) {
	var _ bridge.ChannelUserIDsGetter = (*RocketChat)(nil)

	var memberCalls atomic.Int32

	rc, _, _ := newTestBridge(t, "", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/channels.members":
			memberCalls.Add(1)
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"total":          2,
				"members": []map[string]any{
					{testFieldID: testUserMeID, testFieldUsername: testUserMeNick, "name": testUserMeName, "status": rocketchatclient.StatusOnline},
					{testFieldID: testUserAliceID, testFieldUsername: testUserAlice, "name": "Alice", "status": rocketchatclient.StatusOnline},
				},
			})
		case "/api/v1/channels.roles":
			writeJSON(t, w, map[string]any{testFieldSuccess: true, "roles": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	ids, err := rc.GetChannelUserIDs(t.Context(), testGenRoomID)
	if err != nil {
		t.Fatalf("GetChannelUserIDs failed: %v", err)
	}

	assert.ElementsMatch(t, []string{testUserMeID, testUserAliceID}, ids)
	assert.Equal(t, int32(1), memberCalls.Load())

	// Second call hits cache without another REST call.
	cachedIDs, err := rc.GetChannelUserIDs(t.Context(), testGenRoomID)
	if err != nil {
		t.Fatalf("GetChannelUserIDs cached failed: %v", err)
	}

	assert.ElementsMatch(t, []string{testUserMeID, testUserAliceID}, cachedIDs)
	assert.Equal(t, int32(1), memberCalls.Load())

	// DM room falls back to room.UIDs when im.members returns 404.
	dmIDs, err := rc.GetChannelUserIDs(t.Context(), testDMRoomID)
	if err != nil {
		t.Fatalf("GetChannelUserIDs DM fallback failed: %v", err)
	}

	assert.ElementsMatch(t, []string{testUserMeID, testUserAliceID}, dmIDs)

	users := rc.GetUsers()
	assert.Len(t, users, rc.GetUserCount())

	found, err := rc.SearchUsers(t.Context(), testUserAlice)
	if err != nil {
		t.Fatalf("SearchUsers failed: %v", err)
	}

	if assert.Len(t, found, 1) {
		assert.Equal(t, testUserAliceID, found[0].User)
	}

	statuses, err := rc.StatusUsers(t.Context())
	if err != nil {
		t.Fatalf("StatusUsers failed: %v", err)
	}

	assert.NotEmpty(t, statuses)
}

func TestRocketChatWhoisParity(t *testing.T) {
	var (
		infoCalls atomic.Int32
		failInfo  atomic.Bool
	)

	lastLogin := time.Now().Add(-45 * time.Minute).UTC().Truncate(time.Second)

	const (
		bobID   = "uBob"
		bobNick = "bob"
	)

	tomlCfg := "[rocketchat]\nDirectoryURL = \"https://dir.example.com/{firstname}.{lastname}?u={username}\"\n"

	rc, _, _ := newTestBridge(t, tomlCfg, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/users.info":
			infoCalls.Add(1)

			if failInfo.Load() {
				w.WriteHeader(http.StatusInternalServerError)

				return
			}

			w.WriteHeader(http.StatusNotFound)
		case "/api/v1/channels.members":
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"total":          2,
				"members": []map[string]any{
					{testFieldID: testUserMeID, testFieldUsername: testUserMeNick, testFieldName: testUserMeName},
					{testFieldID: bobID, testFieldUsername: bobNick, testFieldName: "Bob Smith", "status": rocketchatclient.StatusOffline, "lastLogin": lastLogin.Format(time.RFC3339)},
				},
			})
		case "/api/v1/channels.roles":
			writeJSON(t, w, map[string]any{testFieldSuccess: true, testFieldRoles: []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// Hydrate non-DM channel members so Bob is cached (with unverified bulk LastLogin) and roomMembers is populated.
	_, err := rc.GetChannelUsers(t.Context(), testGenRoomID)
	if err != nil {
		t.Fatalf("GetChannelUsers failed: %v", err)
	}

	// GetUserChannels finds non-DM channels for Bob from cached roomMembers, not just room.UIDs.
	channels, err := rc.GetUserChannels(t.Context(), bobID)
	if err != nil {
		t.Fatalf("GetUserChannels failed: %v", err)
	}

	assert.Equal(t, []string{"#general"}, channels)

	// When users.info fails for a bulk-loaded offline user, StatusUser falls back to cache
	// and omits the unverified "Last online" detail.
	failInfo.Store(true)

	statusFallback, err := rc.StatusUser(t.Context(), bobID)
	if err != nil {
		t.Fatalf("StatusUser fallback failed: %v", err)
	}

	assert.Equal(t, rocketchatclient.StatusOffline, statusFallback)
	assert.NotContains(t, statusFallback, "Last online")
	assert.Equal(t, int32(1), infoCalls.Load())

	// Second call within the 30s cooldown reuses cache without another REST call.
	_, _ = rc.StatusUser(t.Context(), bobID)
	assert.Equal(t, int32(1), infoCalls.Load())

	// Back-to-back UserDetails + StatusUser (as in CmdWhois) refreshes once via users.info
	// for a partially cached member and populates email, {firstname}/{lastname} DirectoryURL,
	// verified Last online, local time, and statusText.
	rc2, _, baseURL2 := newTestBridge(t, tomlCfg, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/users.info":
			infoCalls.Add(1)
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"user": map[string]any{
					testFieldID:       bobID,
					testFieldUsername: bobNick,
					testFieldName:     "Bob Smith",
					"emails":          []map[string]any{{"address": "bob@example.com", "verified": true}},
					"status":          rocketchatclient.StatusAway,
					"statusText":      "Lunch",
					"utcOffset":       0,
					"lastLogin":       lastLogin.Format(time.RFC3339),
				},
			})
		case "/api/v1/channels.members":
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"total":          1,
				"members": []map[string]any{
					{testFieldID: bobID, testFieldUsername: bobNick, testFieldName: "Bob"},
				},
			})
		case "/api/v1/channels.roles":
			writeJSON(t, w, map[string]any{testFieldSuccess: true, testFieldRoles: []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	_, err = rc2.GetChannelUsers(t.Context(), testGenRoomID)
	if err != nil {
		t.Fatalf("rc2.GetChannelUsers failed: %v", err)
	}

	beforeCalls := infoCalls.Load()
	details := rc2.UserDetails(t.Context(), bobID)
	assert.Equal(t, "bob@example.com", details.Email)
	assert.Equal(t, baseURL2+"/avatar/"+bobNick, details.Photo)
	assert.Equal(t, "https://dir.example.com/Bob.Smith?u=bob", details.Directory)

	statusFresh, err := rc2.StatusUser(t.Context(), bobID)
	if err != nil {
		t.Fatalf("rc2.StatusUser failed: %v", err)
	}

	assert.Equal(t, beforeCalls+1, infoCalls.Load(), "UserDetails + StatusUser should share the 30s refresh cooldown")
	assert.Contains(t, statusFresh, "away (Last online ")
	assert.Contains(t, statusFresh, "local time: ")
	assert.True(t, strings.HasSuffix(statusFresh, "): Lunch"), "unexpected statusFresh: %q", statusFresh)
}

func TestRocketChatWhoisStubBotAndUnverifiedBulkLastLogin(t *testing.T) {
	lastLogin := time.Now().Add(-72 * time.Hour).UTC().Truncate(time.Second)

	const (
		botID     = "uStubBot"
		botNick   = "stubbot"
		carolID   = "uCarol"
		carolNick = "carol"
	)

	tomlCfg := "[rocketchat]\nDirectoryURL = \"https://dir.example.com/{username}\"\n"

	rc, _, baseURL := newTestBridge(t, tomlCfg, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/users.info":
			switch r.URL.Query().Get("userId") {
			case botID:
				writeJSON(t, w, map[string]any{
					testFieldSuccess: true,
					"user": map[string]any{
						testFieldID:       botID,
						testFieldUsername: botNick,
						testFieldName:     "Stub Bot",
						"type":            "bot",
						"emails":          []map[string]any{{"address": "bot@example.com"}},
					},
				})
			case carolID:
				// Non-admin response omitting lastLogin.
				writeJSON(t, w, map[string]any{
					testFieldSuccess: true,
					"user": map[string]any{
						testFieldID:       carolID,
						testFieldUsername: carolNick,
						testFieldName:     "Carol",
						"status":          rocketchatclient.StatusOffline,
						"utcOffset":       0,
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		case "/api/v1/channels.members":
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"total":          2,
				"members": []map[string]any{
					{testFieldID: botID, testFieldUsername: botNick, testFieldName: "Stub Bot"},
					{testFieldID: carolID, testFieldUsername: carolNick, testFieldName: "Carol", "status": rocketchatclient.StatusOffline, "lastLogin": lastLogin.Format(time.RFC3339)},
				},
			})
		case "/api/v1/channels.roles":
			writeJSON(t, w, map[string]any{testFieldSuccess: true, testFieldRoles: []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	_, err := rc.GetChannelUsers(t.Context(), testGenRoomID)
	if err != nil {
		t.Fatalf("GetChannelUsers failed: %v", err)
	}

	// Stubbed bot without roles in initial member cache resolves IsBot on first UserDetails.
	botDetails := rc.UserDetails(t.Context(), botID)
	assert.True(t, botDetails.IsBot)
	assert.Empty(t, botDetails.Email)
	assert.Empty(t, botDetails.Directory)
	assert.Equal(t, baseURL+"/avatar/"+botNick, botDetails.Photo)

	// Bulk-loaded offline user whose users.info omits lastLogin must omit unverified Last online.
	carolStatus, err := rc.StatusUser(t.Context(), carolID)
	if err != nil {
		t.Fatalf("StatusUser(carol) failed: %v", err)
	}

	assert.NotContains(t, carolStatus, "Last online")
	assert.Contains(t, carolStatus, "offline (local time: ")
}

func TestRocketChatOnUserUpdateEmitsUserUpdatedEvent(t *testing.T) {
	rc, evCh, _ := newTestBridge(t, "", nil)

	for len(evCh) > 0 {
		<-evCh
	}

	rc.OnUserUpdate(&rocketchatclient.User{
		ID:       testUserAliceID,
		Username: "alice_renamed",
		Name:     "Alice Renamed",
	})

	select {
	case ev := <-evCh:
		assert.Equal(t, "user_updated", ev.Type)

		upd, ok := ev.Data.(*bridge.UserUpdateEvent)
		if !ok {
			t.Fatalf("expected UserUpdateEvent, got %T", ev.Data)
		}

		assert.Equal(t, testUserAliceID, upd.User.User)
		assert.Equal(t, "alice_renamed", upd.User.Nick)
		assert.Equal(t, "Alice Renamed", upd.User.Real)
	case <-time.After(time.Second):
		t.Fatal("expected user_updated event from OnUserUpdate")
	}
}

func TestRocketChatDeleteCachesAndParentIDPreservation(t *testing.T) {
	const (
		topMsgID   = "topMsg12345678901"
		rootMsgID  = "rootMsg1234567890"
		replyMsgID = "replMsg1234567890"
	)

	var failModify atomic.Bool

	rc, evCh, _ := newTestBridge(t, "", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/chat.sendMessage":
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"message": map[string]any{
					testFieldID:  topMsgID,
					testFieldRID: testGenRoomID,
					testFieldMsg: "original body",
					"u":          map[string]any{testFieldID: testUserMeID, testFieldUsername: testUserMeNick},
				},
			})
		case "/api/v1/chat.update", "/api/v1/chat.delete":
			if failModify.Load() {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(t, w, map[string]any{testFieldSuccess: false, "error": "rejected"})

				return
			}

			writeJSON(t, w, map[string]any{testFieldSuccess: true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	for len(evCh) > 0 {
		<-evCh
	}

	sentID, err := rc.MsgChannel(t.Context(), testGenRoomID, "original body")
	if err != nil {
		t.Fatalf("MsgChannel failed: %v", err)
	}

	assert.Equal(t, topMsgID, sentID)
	assert.Contains(t, strings.Join(rc.GetLastSentMsgs(), "\n"), "original body")

	// Failed ModifyPost edit/delete must leave caches untouched.
	rc.msgParentCache.Add(topMsgID, cachedParent{reply: " (re @me: original body)"})
	failModify.Store(true)

	err = rc.ModifyPost(t.Context(), topMsgID, "should fail")
	if err == nil {
		t.Fatal("expected ModifyPost edit error")
	}

	err = rc.ModifyPost(t.Context(), topMsgID, "")
	if err == nil {
		t.Fatal("expected ModifyPost delete error")
	}

	assert.True(t, rc.msgParentCache.Contains(topMsgID))
	assert.True(t, rc.msgRoomCache.Contains(topMsgID))
	assert.Contains(t, strings.Join(rc.GetLastSentMsgs(), "\n"), "original body")

	failModify.Store(false)

	// ModifyPost edit refreshes LASTSENT; empty first line removes stale msgTextCache.
	err = rc.ModifyPost(t.Context(), topMsgID, "edited body")
	if err != nil {
		t.Fatalf("ModifyPost edit failed: %v", err)
	}

	assert.Contains(t, strings.Join(rc.GetLastSentMsgs(), "\n"), "edited body")

	err = rc.ModifyPost(t.Context(), topMsgID, "\nsecond line only")
	if err != nil {
		t.Fatalf("ModifyPost empty-first-line edit failed: %v", err)
	}

	assert.False(t, rc.msgTextCache.Contains(topMsgID))

	// ModifyPost delete evicts LASTSENT and metadata caches (while keeping msgAuthorCache for OnDelete echo).
	err = rc.ModifyPost(t.Context(), topMsgID, "")
	if err != nil {
		t.Fatalf("ModifyPost delete failed: %v", err)
	}

	assert.NotContains(t, strings.Join(rc.GetLastSentMsgs(), "\n"), topMsgID)
	assert.False(t, rc.msgRoomCache.Contains(topMsgID))
	assert.False(t, rc.msgTextCache.Contains(topMsgID))
	assert.True(t, rc.msgAuthorCache.Contains(topMsgID))

	// Remote OnDelete on a thread reply preserves ParentID and evicts all metadata + LASTSENT caches.
	rc.OnMessage(&rocketchatclient.Message{
		ID:        replyMsgID,
		RoomID:    testGenRoomID,
		ThreadID:  rootMsgID,
		Text:      "thread reply text",
		Timestamp: rocketchatclient.Timestamp{Time: time.Now().UTC()},
		User:      rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice},
	})
	rc.msgLastSentCache.Add(replyMsgID, "#general: thread reply text")

	for len(evCh) > 0 {
		<-evCh
	}

	rc.OnDelete(testGenRoomID, replyMsgID)

	select {
	case ev := <-evCh:
		chEv, ok := ev.Data.(*bridge.ChannelMessageEvent)
		if !ok {
			t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
		}

		assert.Equal(t, "post_deleted", chEv.Event)
		assert.Equal(t, rootMsgID, chEv.ParentID)
		assert.Contains(t, chEv.Text, "thread reply text")
	case <-time.After(time.Second):
		t.Fatal("expected post_deleted event with ParentID")
	}

	assert.False(t, rc.msgRoomCache.Contains(replyMsgID))
	assert.False(t, rc.msgTextCache.Contains(replyMsgID))
	assert.False(t, rc.msgAuthorCache.Contains(replyMsgID))
	assert.False(t, rc.msgThreadCache.Contains(replyMsgID))
	assert.False(t, rc.msgLastSentCache.Contains(replyMsgID))
}

func TestRocketChatLogoutAwaitsWorkersBeforePurgingCaches(t *testing.T) {
	workerStarted := make(chan struct{}, 1)
	workerDone := make(chan struct{})

	rc, _, _ := newTestBridge(t, "", nil)
	rc.onConnect = func() {
		defer close(workerDone)

		select {
		case workerStarted <- struct{}{}:
		default:
		}

		// Simulate a worker populating a cache right as r.ctx cancels before exiting.
		<-rc.ctx.Done()
		rc.msgRoomCache.Add("lateMsg1234567890", testGenRoomID)
	}

	rc.OnReconnect(20 * time.Minute)
	waitSignal(t, workerStarted, "heavy reconnect worker start")

	err := rc.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	select {
	case <-workerDone:
	default:
		t.Fatal("expected Logout to wait for runHeavyReconnect worker exit")
	}

	assert.Zero(t, rc.msgRoomCache.Len(), "expected purgeCaches to run after workers exited")

	// SendTyping after Logout must be a no-op and spawn no workers.
	rc.SendTyping(t.Context(), "#general")
	rc.wg.Wait()
}

func serveStallingTypingDDP(w http.ResponseWriter, r *http.Request, typingBlocked chan<- struct{}) {
	upgrader := websocket.Upgrader{}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	for {
		_, raw, readErr := conn.ReadMessage()
		if readErr != nil {
			return
		}

		var frame struct {
			Msg    string `json:"msg"`
			ID     string `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(raw, &frame) != nil {
			continue
		}

		switch frame.Msg {
		case "connect":
			_ = conn.WriteJSON(map[string]any{"msg": "connected", "session": "s1"})
		case "method":
			if frame.Method == "stream-notify-room" {
				// Stall typing method response until Logout cancels r.ctx.
				select {
				case typingBlocked <- struct{}{}:
				default:
				}

				continue
			}

			_ = conn.WriteJSON(map[string]any{"msg": "result", "id": frame.ID, "result": map[string]any{"id": testUserMeID}})
		case "sub":
			_ = conn.WriteJSON(map[string]any{"msg": "ready", "subs": []string{frame.ID}})
		case "ping":
			_ = conn.WriteJSON(map[string]any{"msg": "pong", "id": frame.ID})
		}
	}
}

func TestRocketChatLogoutCancelsInFlightTypingAndPurgesClientCacheAfterWorkers(t *testing.T) {
	workerStarted := make(chan struct{}, 1)
	typingBlocked := make(chan struct{}, 1)

	var workerDone atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/websocket":
			serveStallingTypingDDP(w, r, typingBlocked)
		case writeHydrateResponse(t, w, r.URL.Path):
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	cfg := loadTestConfig(t, "EnableTyping = true\n[rocketchat]\nForceSyncOnReconnect = true\n")
	evCh := make(chan *bridge.Event, 32)
	readyCh := make(chan struct{}, 2)

	br, _, err := New(t.Context(), cfg, bridge.Credentials{Server: srv.URL, Token: testUserMeID + ":tok"}, evCh, func() {
		select {
		case readyCh <- struct{}{}:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	rc, ok := br.(*RocketChat)
	if !ok {
		t.Fatalf("expected *RocketChat, got %T", br)
	}

	waitSignal(t, readyCh, "initial ready")

	uncanceledCtx := context.WithoutCancel(t.Context())

	// Start an in-flight SendTyping with an uncanceled caller context; Logout must cancel it via r.ctx.
	rc.SendTyping(uncanceledCtx, "#general")
	waitSignal(t, typingBlocked, "in-flight SendTyping method")

	// Start a heavy-reconnect worker that refreshes rc.cache right as r.ctx cancels;
	// rc.Logout() must run AFTER r.wg.Wait() so late responses cannot leave stale cache entries.
	rc.onConnect = func() {
		select {
		case workerStarted <- struct{}{}:
		default:
		}

		<-rc.ctx.Done()

		_ = rc.rc.RefreshRoomsAndSubs(uncanceledCtx)

		workerDone.Store(true)
	}

	rc.OnReconnect(20 * time.Minute)
	waitSignal(t, workerStarted, "heavy reconnect worker")

	start := time.Now()

	err = rc.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	assert.Less(t, time.Since(start), 2*time.Second, "Logout should cancel in-flight SendTyping promptly")
	assert.True(t, workerDone.Load(), "expected Logout to await heavy reconnect worker")
	assert.Empty(t, rc.rc.Rooms(), "expected rc.Logout() cache purge to run after bridge workers exited")
}

func TestRocketChatAuthExpiredGatesLifecycleAndReconnect(t *testing.T) {
	rc, evCh, _ := newTestBridge(t, "EnableTyping = true\n[rocketchat]\nForceSyncOnReconnect = true\n", nil)

	var (
		disconnectCalls atomic.Int32
		reconnectSynced atomic.Bool
	)

	rc.onConnect = func() {
		reconnectSynced.Store(true)
	}

	// Simulate auth expiring during startup before initialLoginDone is published.
	rc.initialLoginDone.Store(false)

	cause := errors.Join(rocketchatclient.ErrAuthExpired, errors.New("token revoked"))
	h := rc.disconnectHandler([]func(error){func(error) {
		disconnectCalls.Add(1)
	}})
	h(cause)

	assert.Equal(t, int32(0), disconnectCalls.Load(), "startup ErrAuthExpired must not double-notify before New returns")

	storedErr := rc.storedAuthExpiredErr()
	if !errors.Is(storedErr, bridge.ErrAuthExpired) {
		t.Fatalf("expected stored bridge.ErrAuthExpired, got %v", storedErr)
	}

	assert.Contains(t, storedErr.Error(), "token revoked")

	for len(evCh) > 0 {
		<-evCh
	}

	// Auth-expired bridge must suppress lifecycle callbacks, reconnect sync, user updates, and typing.
	rc.OnUsersLoaded()
	rc.OnReconnect(20 * time.Minute)
	rc.runHeavyReconnect()
	rc.OnUserUpdate(&rocketchatclient.User{ID: testUserAliceID, Username: "alice2", Name: "Alice Two"})
	rc.SendTyping(t.Context(), "#general")
	rc.wg.Wait()

	assert.False(t, reconnectSynced.Load(), "authExpired must suppress runHeavyReconnect onConnect")
	assert.Empty(t, evCh, "authExpired must suppress events")

	// Ready() skips onConnect when authExpired is already set.
	var readyCalled atomic.Bool

	closedInit := make(chan struct{})
	close(closedInit)

	expiredBridge := &RocketChat{
		rc:        rc.rc,
		ctx:       t.Context(),
		initDone:  closedInit,
		onConnect: func() { readyCalled.Store(true) },
	}
	expiredBridge.authExpired.Store(true)
	expiredBridge.Ready()

	assert.False(t, expiredBridge.ready.Load())
	assert.False(t, readyCalled.Load())

	// finalizeStartup aborts cleanly and preserves wrapped authExpired error without calling onDisconnect.
	var startupDisconnects atomic.Int32

	abortCtx, abortCancel := context.WithCancel(t.Context())
	defer abortCancel()

	startupBridge := &RocketChat{
		cfg:    rc.cfg,
		ctx:    abortCtx,
		cancel: abortCancel,
	}
	startupBridge.initCaches()
	_ = startupBridge.recordAuthExpired(cause)

	br, client, err := startupBridge.finalizeStartup(rc.rc, rc.cfg, []func(error){func(error) {
		startupDisconnects.Add(1)
	}})
	assert.Nil(t, br)
	assert.Nil(t, client)
	assert.Zero(t, startupDisconnects.Load())
	assert.True(t, startupBridge.loggedOut.Load())
	assert.False(t, startupBridge.connected.Load())

	if !errors.Is(err, bridge.ErrAuthExpired) {
		t.Fatalf("expected finalizeStartup bridge.ErrAuthExpired, got %v", err)
	}

	assert.Contains(t, err.Error(), "token revoked")
}

func TestRocketChatMemberEventCreateAt(t *testing.T) {
	rc, evCh, _ := newTestBridge(t, "", nil)

	for len(evCh) > 0 {
		<-evCh
	}

	joinTS := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	rc.OnMember(&rocketchatclient.MemberEvent{
		RoomID:    testGenRoomID,
		UserID:    testUserAliceID,
		Username:  testUserAlice,
		Sender:    testUserMeID,
		Action:    "join",
		Timestamp: joinTS,
	})

	ev := <-evCh

	addEv, ok := ev.Data.(*bridge.ChannelAddEvent)
	if !ok {
		t.Fatalf("expected ChannelAddEvent, got %T", ev.Data)
	}

	assert.Equal(t, joinTS.UnixMilli(), addEv.CreateAt)

	before := time.Now().UnixMilli()

	rc.OnMember(&rocketchatclient.MemberEvent{
		RoomID:   testGenRoomID,
		UserID:   testUserAliceID,
		Username: testUserAlice,
		Action:   "leave",
	})

	ev = <-evCh

	remEv, ok := ev.Data.(*bridge.ChannelRemoveEvent)
	if !ok {
		t.Fatalf("expected ChannelRemoveEvent, got %T", ev.Data)
	}

	assert.GreaterOrEqual(t, remEv.CreateAt, before)
}

func TestRocketChatSendTypingBoundedByRoomID(t *testing.T) {
	rc, _, _ := newTestBridge(t, "EnableTyping = true\n", nil)

	rc.msgRoomCache.Add("post1_12345678901", testGenRoomID)
	rc.msgRoomCache.Add("post2_12345678901", testGenRoomID)

	// Unknown targets and explicit #<dmRoomID> must not populate lastTypingSent.
	rc.SendTyping(t.Context(), "#does-not-exist")
	rc.SendTyping(t.Context(), "@@unknownPost123456")
	rc.SendTyping(t.Context(), "#"+testDMRoomID)
	rc.wg.Wait()

	rc.typingMu.Lock()
	assert.Zero(t, rc.lastTypingSent.Len())
	rc.typingMu.Unlock()

	// Multiple @@<postID> threads in the same room share one roomID debounce entry.
	rc.SendTyping(t.Context(), "@@post1_12345678901")
	rc.SendTyping(t.Context(), "@@post2_12345678901")
	rc.wg.Wait()

	rc.typingMu.Lock()
	assert.Equal(t, 1, rc.lastTypingSent.Len())
	assert.True(t, rc.lastTypingSent.Contains(testGenRoomID))
	rc.typingMu.Unlock()

	// Cache size is strictly bounded by typingCacheSize.
	now := time.Now().Unix()
	for i := range typingCacheSize + 40 {
		rc.allowSendTyping("ROOM_"+strconv.Itoa(i), now)
	}

	rc.typingMu.Lock()
	assert.Equal(t, typingCacheSize, rc.lastTypingSent.Len())
	rc.typingMu.Unlock()
}

func TestRocketChatSendTypingDMCollisionAndPreferNickname(t *testing.T) {
	const chanAliceID = "CHAN_ALICE1234567"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/websocket":
			serveMockDDP(w, r)
		case "/api/v1/me":
			writeJSON(t, w, map[string]any{testFieldSuccess: true, testFieldID: testUserMeID, testFieldUsername: testUserMeNick, testFieldName: testUserMeName})
		case "/api/v1/subscriptions.get":
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"update": []map[string]any{
					{testFieldID: "s1", testFieldRID: chanAliceID, testFieldName: testUserAlice, "t": "c", "open": true},
					{testFieldID: "s2", testFieldRID: testDMRoomID, testFieldName: testUserAlice, "t": "d", "open": true},
				},
			})
		case "/api/v1/rooms.get":
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"update": []map[string]any{
					{testFieldID: chanAliceID, testFieldName: testUserAlice, "t": "c"},
					{testFieldID: testDMRoomID, "t": "d", "uids": []string{testUserMeID, testUserAliceID}},
				},
			})
		case "/api/v1/users.list":
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"total":          2,
				"users": []map[string]any{
					{testFieldID: testUserMeID, testFieldUsername: testUserMeNick, testFieldName: testUserMeName},
					{testFieldID: testUserAliceID, testFieldUsername: testUserAlice, testFieldName: "AliceSmith"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	cfg := loadTestConfig(t, "EnableTyping = true\n[rocketchat]\nPreferNickname = true\n")
	evCh := make(chan *bridge.Event, 16)
	readyCh := make(chan struct{}, 2)

	br, _, err := New(t.Context(), cfg, bridge.Credentials{Server: srv.URL, Token: testUserMeID + ":tok"}, evCh, func() {
		select {
		case readyCh <- struct{}{}:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	rc, ok := br.(*RocketChat)
	if !ok {
		t.Fatalf("expected *RocketChat, got %T", br)
	}

	t.Cleanup(func() { _ = rc.Logout(t.Context()) })
	waitSignal(t, readyCh, "initial ready")
	waitTestUsersLoaded(t, rc, evCh)

	// Bare DM target must resolve to the 1:1 DM, never to a colliding public #alice channel.
	assert.Equal(t, testDMRoomID, rc.resolveTypingRoomID(t.Context(), testUserAlice))
	assert.Equal(t, testDMRoomID, rc.resolveTypingRoomID(t.Context(), "AliceSmith"))
	assert.Equal(t, testDMRoomID, rc.resolveTypingRoomID(t.Context(), testDMRoomID))

	// Explicit #alice resolves to the public channel, while #<dmRoomID> is rejected.
	assert.Equal(t, chanAliceID, rc.resolveTypingRoomID(t.Context(), "#"+testUserAlice))
	assert.Empty(t, rc.resolveTypingRoomID(t.Context(), "#"+testDMRoomID))
}

func TestRocketChatGetChannelIDAndJoinRejectExplicitDM(t *testing.T) {
	var joinOrInfoCalls atomic.Int32

	rc, _, _ := newTestBridge(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/channels.info" || r.URL.Path == "/api/v1/channels.join" {
			joinOrInfoCalls.Add(1)
		}

		w.WriteHeader(http.StatusNotFound)
	})

	assert.Empty(t, rc.GetChannelID(t.Context(), "", ""))
	assert.Empty(t, rc.GetChannelID(t.Context(), "#", ""))
	assert.Empty(t, rc.GetChannelID(t.Context(), "#"+testDMRoomID, ""))
	assert.Equal(t, testDMRoomID, rc.GetChannelID(t.Context(), testDMRoomID, ""))
	assert.Equal(t, testGenRoomID, rc.GetChannelID(t.Context(), "#general", ""))

	_, _, err := rc.Join(t.Context(), "#"+testDMRoomID)
	if err == nil {
		t.Fatal("expected Join(#<dmRoomID>) to fail")
	}

	assert.Zero(t, joinOrInfoCalls.Load(), "Join(#<dmRoomID>) must fail without REST calls")
}

func TestRocketChatHiddenReactionUsesCachedThreadRoot(t *testing.T) {
	const (
		rootID        = "rootMsg1234567890"
		replyID       = "replyMsg123456789"
		cachedReplyID = "cachedReply123456"
	)

	var getMsgCalls atomic.Int32

	rc, evCh, _ := newTestBridge(t, "[rocketchat]\nHideReactions = true\n", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/chat.getMessage" {
			getMsgCalls.Add(1)

			if r.URL.Query().Get("msgId") == cachedReplyID {
				writeJSON(t, w, map[string]any{
					testFieldSuccess: true,
					"message": map[string]any{
						testFieldID:  cachedReplyID,
						testFieldRID: testGenRoomID,
						"tmid":       rootID,
						testFieldMsg: "from client cache",
						"u":          map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice, testFieldName: "Alice"},
					},
				})

				return
			}
		}

		w.WriteHeader(http.StatusNotFound)
	})

	// Case 1: msgThreadCache + msgAuthorCache populated via OnMessage (without msgParentCache).
	rc.OnMessage(&rocketchatclient.Message{
		ID:        replyID,
		RoomID:    testGenRoomID,
		ThreadID:  rootID,
		Text:      "reply body",
		Timestamp: rocketchatclient.Timestamp{Time: time.Now().UTC()},
		User:      rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice, Name: "Alice"},
	})

	for len(evCh) > 0 {
		<-evCh
	}

	getMsgCalls.Store(0)

	rc.OnReaction(&rocketchatclient.ReactionEvent{
		RoomID:    testGenRoomID,
		MessageID: replyID,
		UserID:    testUserAliceID,
		Emoji:     ":thumbsup:",
		Added:     true,
	})

	ev := <-evCh

	rx, ok := ev.Data.(*bridge.ReactionAddEvent)
	if !ok {
		t.Fatalf("expected ReactionAddEvent, got %T", ev.Data)
	}

	assert.Zero(t, getMsgCalls.Load(), "HideReactions must not perform chat.getMessage REST lookup")
	assert.Empty(t, rx.Message)
	assert.Equal(t, rootID, rx.ParentID)

	if assert.NotNil(t, rx.ParentUser) {
		assert.Equal(t, testUserAliceID, rx.ParentUser.User)
	}

	// Case 2: Only rc.rc.CachedMessage holds the reply (msgThreadCache/msgParentCache empty).
	_, err := rc.rc.GetMessage(t.Context(), cachedReplyID)
	if err != nil {
		t.Fatalf("GetMessage seed failed: %v", err)
	}

	getMsgCalls.Store(0)

	rc.OnReaction(&rocketchatclient.ReactionEvent{
		RoomID:    testGenRoomID,
		MessageID: cachedReplyID,
		UserID:    testUserAliceID,
		Emoji:     ":heart:",
		Added:     true,
	})

	ev = <-evCh

	rx2, ok := ev.Data.(*bridge.ReactionAddEvent)
	if !ok {
		t.Fatalf("expected ReactionAddEvent, got %T", ev.Data)
	}

	assert.Zero(t, getMsgCalls.Load(), "HideReactions must use rc.CachedMessage without REST lookup")
	assert.Empty(t, rx2.Message)
	assert.Equal(t, rootID, rx2.ParentID)

	if assert.NotNil(t, rx2.ParentUser) {
		assert.Equal(t, testUserAliceID, rx2.ParentUser.User)
	}

	// cachedSenderInfo must not misclassify an empty ref.ID with nil rc as Me, and
	// resolves self via GetMe() even when missing from usersByID cache.
	emptyClient := &RocketChat{}
	unknownUser := emptyClient.cachedSenderInfo(rocketchatclient.UserRef{Username: "ghost"})
	assert.NotNil(t, unknownUser)
	assert.False(t, unknownUser.Me)
	assert.True(t, unknownUser.Ghost)

	meInfo := rc.cachedSenderInfo(rocketchatclient.UserRef{ID: testUserMeID})
	if assert.NotNil(t, meInfo) {
		assert.True(t, meInfo.Me)
		assert.Equal(t, rc.host, meInfo.Host)
	}
}

func TestRocketChatCrossRoomQuoteAndThreadGuards(t *testing.T) {
	const (
		foreignMsgID    = "foreignMsg1234567"
		sameRoomRootID  = "sameRoot123456789"
		sameRoomReplyID = "sameReply12345678"
	)

	var (
		mu       sync.Mutex
		sentTMID []string
		sentText []string
	)

	rc, _, _ := newTestBridge(t, "", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/chat.getMessage":
			switch r.URL.Query().Get("msgId") {
			case foreignMsgID:
				writeJSON(t, w, map[string]any{
					testFieldSuccess: true,
					"message":        map[string]any{testFieldID: foreignMsgID, testFieldRID: testDMRoomID, testFieldMsg: "from dm"},
				})
			case sameRoomReplyID:
				writeJSON(t, w, map[string]any{
					testFieldSuccess: true,
					"message":        map[string]any{testFieldID: sameRoomReplyID, testFieldRID: testGenRoomID, "tmid": sameRoomRootID, testFieldMsg: "reply"},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		case "/api/v1/chat.sendMessage":
			var body struct {
				Message struct {
					RID  string `json:"rid"`
					TMID string `json:"tmid"`
					Msg  string `json:"msg"`
				} `json:"message"`
			}

			_ = json.NewDecoder(r.Body).Decode(&body)

			mu.Lock()

			sentTMID = append(sentTMID, body.Message.TMID)
			sentText = append(sentText, body.Message.Msg)

			mu.Unlock()

			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"message": map[string]any{
					testFieldID:  "sentQuote12345678",
					testFieldRID: body.Message.RID,
					"tmid":       body.Message.TMID,
					testFieldMsg: body.Message.Msg,
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// Implicit cross-room threaded quote falls back to an unthreaded permalink quote (empty tmid).
	_, parentID, err := rc.MsgChannelQuote(t.Context(), testGenRoomID, "", foreignMsgID, true, "cross-room note")
	if err != nil {
		t.Fatalf("expected unthreaded cross-room quote to succeed, got %v", err)
	}

	assert.Empty(t, parentID)

	// Explicit cross-room threadID in MsgChannelQuote is rejected.
	_, _, err = rc.MsgChannelQuote(t.Context(), testGenRoomID, foreignMsgID, sameRoomReplyID, true, "bad thread")
	if err == nil {
		t.Fatal("expected error for explicit cross-room threadID in MsgChannelQuote")
	}

	// Cross-room MsgChannelThread is rejected.
	_, err = rc.MsgChannelThread(t.Context(), testGenRoomID, foreignMsgID, "bad reply")
	if err == nil {
		t.Fatal("expected error for cross-room MsgChannelThread")
	}

	// Explicit same-room threadID quoting a foreign message keeps normalized tmid and permalink.
	_, parentID, err = rc.MsgChannelQuote(t.Context(), testGenRoomID, sameRoomReplyID, foreignMsgID, true, "in valid thread")
	if err != nil {
		t.Fatalf("expected cross-room quote inside valid same-room thread to succeed, got %v", err)
	}

	assert.Equal(t, sameRoomRootID, parentID)

	mu.Lock()
	defer mu.Unlock()

	assert.Equal(t, []string{"", sameRoomRootID}, sentTMID)

	if assert.Len(t, sentText, 2) {
		assert.Contains(t, sentText[0], "/direct/"+testDMRoomID+"?msg="+foreignMsgID)
		assert.Contains(t, sentText[1], "/direct/"+testDMRoomID+"?msg="+foreignMsgID)
	}
}

func TestRocketChatHeavyReconnectUsesStaleRoomRefresh(t *testing.T) {
	var (
		subsCalls  atomic.Int32
		roomsCalls atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/websocket":
			serveMockDDP(w, r)

			return
		case "/api/v1/subscriptions.get":
			subsCalls.Add(1)
		case "/api/v1/rooms.get":
			roomsCalls.Add(1)
		}

		if writeHydrateResponse(t, w, r.URL.Path) {
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	cfg := loadTestConfig(t, "")
	evCh := make(chan *bridge.Event, 64)
	connected := make(chan struct{}, 4)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	br, _, err := New(ctx, cfg, bridge.Credentials{Server: srv.URL, Token: testUserMeID + ":secretToken"}, evCh, func() {
		connected <- struct{}{}
	})
	if err != nil {
		t.Fatal(err)
	}

	rc, ok := br.(*RocketChat)
	if !ok {
		t.Fatalf("expected *RocketChat, got %T", br)
	}

	t.Cleanup(func() {
		_ = rc.Logout(context.Background())
	})

	select {
	case <-connected:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial connect")
	}

	initialSubs := subsCalls.Load()
	initialRooms := roomsCalls.Load()

	// First heavy reconnect refreshes rooms and subscriptions because no prior
	// reconnect sync has stamped freshness yet.
	rc.OnReconnect(20 * time.Minute)

	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		t.Fatal("expected first heavy reconnect onConnect")
	}

	rc.wg.Wait()

	afterFirstSubs := subsCalls.Load()
	afterFirstRooms := roomsCalls.Load()

	assert.Equal(t, initialSubs+1, afterFirstSubs)
	assert.Equal(t, initialRooms+1, afterFirstRooms)

	// Immediate second heavy reconnect within the freshness window reuses the
	// just-refreshed rooms/subscriptions without issuing duplicate REST calls.
	rc.OnReconnect(20 * time.Minute)

	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		t.Fatal("expected second heavy reconnect onConnect")
	}

	rc.wg.Wait()

	assert.Equal(t, afterFirstSubs, subsCalls.Load(), "expected fresh heavy reconnect to skip duplicate subscriptions.get")
	assert.Equal(t, afterFirstRooms, roomsCalls.Load(), "expected fresh heavy reconnect to skip duplicate rooms.get")
}

var _ rocketchatclient.PinHandler = (*RocketChat)(nil)

func TestRocketChatOnPinChannelAndUnicodeModes(t *testing.T) {
	for _, tc := range []struct {
		name         string
		toml         string
		wantPinned   string
		wantUnpinned string
	}{
		{
			name:         "unicode enabled",
			toml:         "[rocketchat]\nUnicode = true\nDisableShowOwnModified = true\n",
			wantPinned:   " \x1d(📌pinned)\x1d",
			wantUnpinned: " \x1d(📌unpinned)\x1d",
		},
		{
			name:         "unicode disabled",
			toml:         "[rocketchat]\nUnicode = false\nDisableShowOwnModified = true\n",
			wantPinned:   " \x1d(pinned)\x1d",
			wantUnpinned: " \x1d(unpinned)\x1d",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rootID := "pinRoot1234567890"
			rc, evCh, _ := newTestBridge(t, tc.toml, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/chat.getMessage" && r.URL.Query().Get("msgId") == rootID {
					writeJSON(t, w, map[string]any{
						testFieldSuccess: true,
						"message": map[string]any{
							testFieldID:  rootID,
							testFieldRID: testGenRoomID,
							testFieldMsg: "root topic",
							"ts":         testTS1,
							"u":          map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice},
						},
					})

					return
				}

				historySearchHandler(t)(w, r)
			})

			origTS := time.Date(2026, 11, 16, 1, 0, 0, 0, time.UTC)
			pinTS := origTS.Add(2 * time.Minute)
			unpinTS := origTS.Add(5 * time.Minute)

			// 1. Channel pin uses PinnedBy as sender, appends SuffixPinned, and stamps PinnedAt.
			rc.OnPin(&rocketchatclient.Message{
				ID:        "pinMsg12345678901",
				RoomID:    testGenRoomID,
				ThreadID:  rootID,
				Text:      "release checklist",
				Timestamp: rocketchatclient.Timestamp{Time: origTS},
				UpdatedAt: rocketchatclient.Timestamp{Time: pinTS},
				Pinned:    true,
				PinnedAt:  &rocketchatclient.Timestamp{Time: pinTS},
				PinnedBy:  &rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice},
				User:      rocketchatclient.UserRef{ID: testUserMeID, Username: testUserMeNick},
			})

			ev := <-evCh

			chEv, ok := ev.Data.(*bridge.ChannelMessageEvent)
			if !ok {
				t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
			}

			assert.Equal(t, "post_edited", chEv.Event)
			assert.Equal(t, testUserAlice, chEv.Sender.Nick)
			assert.Equal(t, rootID, chEv.ParentID)
			assert.Equal(t, "release checklist (re @alice: root topic)"+tc.wantPinned, chEv.Text)
			assert.Equal(t, pinTS.UnixMilli(), chEv.CreateAt)

			// 2. Unpin with nil PinnedBy falls back to msg.User (even when self with DisableShowOwnModified=true)
			// and uses UpdatedAt as CreateAt.
			rc.OnPin(&rocketchatclient.Message{
				ID:        "pinMsg12345678901",
				RoomID:    testGenRoomID,
				Text:      "release checklist",
				Timestamp: rocketchatclient.Timestamp{Time: origTS},
				UpdatedAt: rocketchatclient.Timestamp{Time: unpinTS},
				Pinned:    false,
				User:      rocketchatclient.UserRef{ID: testUserMeID, Username: testUserMeNick},
			})

			ev = <-evCh

			chEv, ok = ev.Data.(*bridge.ChannelMessageEvent)
			if !ok {
				t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
			}

			assert.Equal(t, "post_edited", chEv.Event)
			assert.Equal(t, testUserMeNick, chEv.Sender.Nick)
			assert.Equal(t, "release checklist"+tc.wantUnpinned, chEv.Text)
			assert.Equal(t, unpinTS.UnixMilli(), chEv.CreateAt)

			// 3. /me action pin places suffix inside CTCP ACTION envelope.
			rc.OnPin(&rocketchatclient.Message{
				ID:        "pinAction12345678",
				RoomID:    testGenRoomID,
				Type:      "me",
				Text:      "waves",
				Timestamp: rocketchatclient.Timestamp{Time: origTS},
				UpdatedAt: rocketchatclient.Timestamp{Time: pinTS},
				Pinned:    true,
				PinnedAt:  &rocketchatclient.Timestamp{Time: pinTS},
				PinnedBy:  &rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice},
				User:      rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice},
			})

			ev = <-evCh

			chEv, ok = ev.Data.(*bridge.ChannelMessageEvent)
			if !ok {
				t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
			}

			assert.Equal(t, "\x01ACTION waves"+tc.wantPinned+"\x01", chEv.Text)
		})
	}
}

func TestRocketChatOnPinDMEdgeCasesAndGuards(t *testing.T) {
	rootID := "filePinRoot123456"
	rc, evCh, _ := newTestBridge(t, "[rocketchat]\nUnicode = true\n", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/chat.getMessage" && r.URL.Query().Get("msgId") == rootID {
			writeJSON(t, w, map[string]any{
				testFieldSuccess: true,
				"message": map[string]any{
					testFieldID:  rootID,
					testFieldRID: testGenRoomID,
					testFieldMsg: "root topic",
					"ts":         testTS1,
					"u":          map[string]any{testFieldID: testUserAliceID, testFieldUsername: testUserAlice},
				},
			})

			return
		}

		historySearchHandler(t)(w, r)
	})

	pinTS := time.Date(2026, 11, 16, 1, 5, 0, 0, time.UTC)
	unpinTS := pinTS.Add(time.Minute)

	// 1. DM pin emits DirectMessageEvent with peer as sender and me as receiver.
	rc.OnPin(&rocketchatclient.Message{
		ID:        "dmPin123456789012",
		RoomID:    testDMRoomID,
		Text:      "meet at 3pm",
		Pinned:    true,
		PinnedAt:  &rocketchatclient.Timestamp{Time: pinTS},
		PinnedBy:  &rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice},
		User:      rocketchatclient.UserRef{ID: testUserMeID, Username: testUserMeNick},
		UpdatedAt: rocketchatclient.Timestamp{Time: pinTS},
	})

	ev := <-evCh

	dmEv, ok := ev.Data.(*bridge.DirectMessageEvent)
	if !ok {
		t.Fatalf("expected DirectMessageEvent, got %T", ev.Data)
	}

	assert.Equal(t, "post_edited", dmEv.Event)
	assert.Equal(t, testUserAlice, dmEv.Sender.Nick)
	assert.True(t, dmEv.Receiver.Me)
	assert.Equal(t, "meet at 3pm \x1d(📌pinned)\x1d", dmEv.Text)
	assert.Equal(t, pinTS.UnixMilli(), dmEv.CreateAt)

	// 2. DM unpin with nil PinnedBy falls back to msg.User (self) and routes Receiver to the DM peer.
	rc.OnPin(&rocketchatclient.Message{
		ID:        "dmPin123456789012",
		RoomID:    testDMRoomID,
		Text:      "meet at 3pm",
		Pinned:    false,
		User:      rocketchatclient.UserRef{ID: testUserMeID, Username: testUserMeNick},
		UpdatedAt: rocketchatclient.Timestamp{Time: unpinTS},
	})

	ev = <-evCh

	dmEv, ok = ev.Data.(*bridge.DirectMessageEvent)
	if !ok {
		t.Fatalf("expected DirectMessageEvent, got %T", ev.Data)
	}

	assert.True(t, dmEv.Sender.Me)
	assert.Equal(t, testUserAlice, dmEv.Receiver.Nick)
	assert.Equal(t, "meet at 3pm \x1d(📌unpinned)\x1d", dmEv.Text)
	assert.Equal(t, unpinTS.UnixMilli(), dmEv.CreateAt)

	// 3. Top-level and threaded file-only pinned messages preserve the file name and reply context.
	rc.OnPin(&rocketchatclient.Message{
		ID:        "filePin1234567890",
		RoomID:    testGenRoomID,
		Pinned:    true,
		PinnedAt:  &rocketchatclient.Timestamp{Time: pinTS},
		PinnedBy:  &rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice},
		User:      rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice},
		File:      &rocketchatclient.File{ID: "f1", Name: testReportPDF},
		UpdatedAt: rocketchatclient.Timestamp{Time: pinTS},
	})

	ev = <-evCh

	chEv, ok := ev.Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
	}

	assert.Equal(t, testReportPDF+" \x1d(📌pinned)\x1d", chEv.Text)

	rc.OnPin(&rocketchatclient.Message{
		ID:        "fileThreadPin1234",
		RoomID:    testGenRoomID,
		ThreadID:  rootID,
		Pinned:    true,
		PinnedAt:  &rocketchatclient.Timestamp{Time: pinTS},
		PinnedBy:  &rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice},
		User:      rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice},
		File:      &rocketchatclient.File{ID: "f2", Name: testReportPDF},
		UpdatedAt: rocketchatclient.Timestamp{Time: pinTS},
	})

	ev = <-evCh

	chEv, ok = ev.Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
	}

	assert.Equal(t, rootID, chEv.ParentID)
	assert.Equal(t, testReportPDF+" (re @alice: root topic) \x1d(📌pinned)\x1d", chEv.Text)

	// 4. Empty message (top-level and threaded) strips leading space and handles zero timestamps.
	rc.OnPin(&rocketchatclient.Message{
		ID:     "emptyPin123456789",
		RoomID: testGenRoomID,
		Pinned: true,
		User:   rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice},
	})

	ev = <-evCh

	chEv, ok = ev.Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
	}

	assert.Equal(t, "\x1d(📌pinned)\x1d", chEv.Text)
	assert.Zero(t, chEv.CreateAt)

	rc.OnPin(&rocketchatclient.Message{
		ID:       "emptyThreadPin123",
		RoomID:   testGenRoomID,
		ThreadID: rootID,
		Pinned:   true,
		User:     rocketchatclient.UserRef{ID: testUserAliceID, Username: testUserAlice},
	})

	ev = <-evCh

	chEv, ok = ev.Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
	}

	assert.Equal(t, "(re @alice: root topic) \x1d(📌pinned)\x1d", chEv.Text)

	// 5. Guards: nil message, empty RoomID, and not-ready bridge are ignored safely.
	rc.OnPin(nil)
	rc.OnPin(&rocketchatclient.Message{ID: "noRoom12345678901", Pinned: true})
	rc.ready.Store(false)
	rc.OnPin(&rocketchatclient.Message{ID: "notReady123456789", RoomID: testGenRoomID, Text: "ignored", Pinned: true})
	assert.Empty(t, evCh)
}

func TestRocketChatRedactMessageLogs(t *testing.T) {
	const secretErr = "rocketchat-confidential-search-failure"

	r, _, _ := newTestBridge(t, "RedactMessageLogs = \"content\"\n", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"success":false,"error":"` + secretErr + `"}`))
	})

	prevOut := logger.Logger.Out
	prevLevel := logger.Logger.GetLevel()

	var logBuf bytes.Buffer

	logger.Logger.SetOutput(&logBuf)
	logger.Logger.SetLevel(logrus.DebugLevel)
	t.Cleanup(func() {
		logger.Logger.SetOutput(prevOut)
		logger.Logger.SetLevel(prevLevel)
	})

	_ = r.GetPosts(t.Context(), testGenRoomID, 10)
	assert.NotContains(t, logBuf.String(), secretErr)
	assert.Contains(t, logBuf.String(), "rocketchat: GetPosts "+testGenRoomID+": [redacted,")

	logBuf.Reset()

	r.cfg = loadTestConfig(t, "RedactMessageLogs = \"off\"\n")
	_ = r.GetPosts(t.Context(), testGenRoomID, 10)
	assert.Contains(t, logBuf.String(), secretErr)
}

func TestRocketChatBuildClientOptionsAndStartupReconcileRedactLogs(t *testing.T) {
	// Verify buildClientOptions resolves RedactMessageLogs into logState and
	// passes WithRedactMessageLogs, and finalizeStartup reconciles a config
	// reload that occurs during startup before RegisterReloadHook.
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("RedactMessageLogs = \"content\"\n[rocketchat]\nClientLogLevel = \"debug\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("rc-redact-startup", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	cfg.Close()

	prevOut := logger.Logger.Out
	prevLevel := logger.Logger.GetLevel()

	var logBuf bytes.Buffer

	logger.Logger.SetOutput(&logBuf)
	logger.Logger.SetLevel(logrus.InfoLevel)
	t.Cleanup(func() {
		logger.Logger.SetOutput(prevOut)
		logger.Logger.SetLevel(prevLevel)
	})

	bridgeCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	r := &RocketChat{
		cfg:      cfg,
		ctx:      bridgeCtx,
		cancel:   cancel,
		initDone: make(chan struct{}),
	}
	close(r.initDone)

	// Simulate startup building client options at RedactMessageLogs="content"
	// with ClientLogLevel="debug": ResolveWithRedact logs the below-"all" WARN.
	opts := r.buildClientOptions(cfg.Current(), nil)
	assert.NotEmpty(t, opts)
	assert.Contains(t, logBuf.String(), "RedactMessageLogs=content is enabled, but rocketchatclient ClientLogLevel=debug")

	// Simulate live reload upgrading RedactMessageLogs="all" while startup I/O
	// is in flight (before finalizeStartup registers the reload hook).
	err = os.WriteFile(cfgPath, []byte("RedactMessageLogs = \"all\"\n[rocketchat]\nClientLogLevel = \"debug\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	// Provide a minimal rocketchatclient.Client so finalizeStartup reconciles
	// cfg.Current() immediately without missing the in-flight reload.
	other, _, _ := newTestBridge(t, "RedactMessageLogs = \"off\"\n", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	logBuf.Reset()

	_, _, err = r.finalizeStartup(other.rc, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if r.unregisterReloadHook != nil {
			r.unregisterReloadHook()
		}
	})

	// Reconciliation transitioned logState from "content" -> "all" cleanly with
	// no warning and no duplicate ClientLogLevel log.
	assert.NotContains(t, logBuf.String(), "level=warning")
	assert.NotContains(t, logBuf.String(), "enabling rocketchatclient logging:")

	// Reloading back to "content" via the registered hook MUST re-emit the
	// ClientLogLevel=debug warning — proving finalizeStartup actually reconciled
	// "all" (otherwise ClientLogState would have deduplicated the warning).
	logBuf.Reset()

	err = os.WriteFile(cfgPath, []byte("RedactMessageLogs = \"content\"\n[rocketchat]\nClientLogLevel = \"debug\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, logBuf.String(), "RedactMessageLogs=content is enabled, but rocketchatclient ClientLogLevel=debug")
}
