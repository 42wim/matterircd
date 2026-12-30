package rocketchatclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testFieldSuccess = "success"
	testFieldMsgs    = "messages"
	testFieldID      = "_id"
	testFieldRID     = "rid"
	testUserBob      = "bob"
	testUserAlice    = "alice"
	testRoomGeneral  = "general"
	testRoomID       = "R1"
	testRootID       = "rootMsg1234567890"
	testReplID       = "replMsg1234567890"
)

type recordingHandler struct {
	mu        sync.Mutex
	ready     int
	messages  []*Message
	edits     []*Message
	deletes   []string
	reactions []*ReactionEvent
	rooms     []*Room
	members   []*MemberEvent
	presences []string
	typings   []string
	invites   []*Invitation
}

func (h *recordingHandler) Ready() {
	h.mu.Lock()
	h.ready++
	h.mu.Unlock()
}

func (h *recordingHandler) OnMessage(msg *Message) {
	h.mu.Lock()
	h.messages = append(h.messages, msg)
	h.mu.Unlock()
}

func (h *recordingHandler) OnEdit(msg *Message) {
	h.mu.Lock()
	h.edits = append(h.edits, msg)
	h.mu.Unlock()
}

func (h *recordingHandler) OnDelete(roomID, msgID string) {
	h.mu.Lock()
	h.deletes = append(h.deletes, roomID+":"+msgID)
	h.mu.Unlock()
}

func (h *recordingHandler) OnReaction(ev *ReactionEvent) {
	h.mu.Lock()
	h.reactions = append(h.reactions, ev)
	h.mu.Unlock()
}

func (h *recordingHandler) OnRoomChange(room *Room) {
	h.mu.Lock()
	h.rooms = append(h.rooms, room)
	h.mu.Unlock()
}

func (h *recordingHandler) OnPresence(userID, status string) {
	h.mu.Lock()
	h.presences = append(h.presences, userID+":"+status)
	h.mu.Unlock()
}

func (h *recordingHandler) OnMember(ev *MemberEvent) {
	h.mu.Lock()
	h.members = append(h.members, ev)
	h.mu.Unlock()
}

func (h *recordingHandler) OnTyping(roomID, username string) {
	h.mu.Lock()
	h.typings = append(h.typings, roomID+":"+username)
	h.mu.Unlock()
}

func (h *recordingHandler) OnInvite(inv *Invitation) {
	h.mu.Lock()
	h.invites = append(h.invites, inv)
	h.mu.Unlock()
}

func newUnitClient(t *testing.T, baseURL string, h Handler) *Client {
	t.Helper()

	cache, err := newStateCache(256, 256, 256)
	if err != nil {
		t.Fatal(err)
	}

	rootLogger, rootAPILogger := newLoggers()
	rootLogger.SetLevel(0)
	rootAPILogger.SetLevel(0)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	return &Client{
		httpURL:        baseURL,
		httpClient:     &http.Client{Timeout: 5 * time.Second},
		handler:        h,
		ctx:            ctx,
		cancel:         cancel,
		userID:         "uMe",
		authToken:      "tokMe",
		me:             &User{ID: "uMe", Username: "me", Name: "Me User", Active: true},
		rootLogger:     rootLogger,
		logger:         rootLogger.WithField("test", true),
		rootAPILogger:  rootAPILogger,
		apiLogger:      rootAPILogger.WithField("test", true),
		cache:          cache,
		eventCh:        make(chan ddpEvent, eventQueueSize),
		roomDeleteSubs: make(map[string]string),
		roomTypingSubs: make(map[string]string),
	}
}

func writeJSONResponse(t *testing.T, w http.ResponseWriter, status int, payload any) {
	t.Helper()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	err := json.NewEncoder(w).Encode(payload)
	if err != nil {
		t.Fatal(err)
	}
}

func testUserMap(id, username, name string) map[string]any {
	m := map[string]any{testFieldID: id, "username": username}
	if name != "" {
		m["name"] = name
	}

	return m
}

func historyTestHandler(t *testing.T) http.HandlerFunc {
	t1 := "2026-11-16T01:00:00Z"
	t2 := "2026-11-16T02:00:00Z"

	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/channels.history":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				testFieldSuccess: true,
				testFieldMsgs: []map[string]any{
					{testFieldID: testReplID, testFieldRID: testRoomID, ddpFieldMsg: "second", "ts": t2, "u": testUserMap("u2", testUserBob, "Bob")},
					{testFieldID: testRootID, testFieldRID: testRoomID, ddpFieldMsg: "first", "ts": t1, "u": testUserMap("u1", testUserAlice, "Alice"), "mentions": []map[string]any{testUserMap("u3", "carol", "Carol")}},
				},
			})
		case "/api/v1/chat.getMessage":
			msg := map[string]any{testFieldID: testRootID, testFieldRID: testRoomID, ddpFieldMsg: "root", "ts": t1, "u": testUserMap("u1", testUserAlice, "")}
			if r.URL.Query().Get("msgId") == testReplID {
				msg = map[string]any{testFieldID: testReplID, testFieldRID: testRoomID, "tmid": testRootID, ddpFieldMsg: "reply", "ts": t2, "u": testUserMap("u2", testUserBob, "")}
			}

			writeJSONResponse(t, w, http.StatusOK, map[string]any{testFieldSuccess: true, "message": msg})
		case "/api/v1/chat.getThreadMessages":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				testFieldSuccess: true,
				testFieldMsgs:    []map[string]any{{testFieldID: testReplID, testFieldRID: testRoomID, "tmid": testRootID, ddpFieldMsg: "reply", "ts": t2, "u": testUserMap("u2", testUserBob, "")}},
			})
		case "/api/v1/chat.search":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				testFieldSuccess: true,
				testFieldMsgs: []map[string]any{
					{testFieldID: testReplID, testFieldRID: testRoomID, ddpFieldMsg: "second match", "ts": t2, "u": testUserMap("u2", testUserBob, "")},
					{testFieldID: testRootID, testFieldRID: testRoomID, ddpFieldMsg: "first match", "ts": t1, "u": testUserMap("u1", testUserAlice, "")},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func TestGetHistoryAndThreadAndSearch(t *testing.T) {
	srv := httptest.NewServer(historyTestHandler(t))
	defer srv.Close()

	c := newUnitClient(t, srv.URL, nil)
	c.cache.upsertRoom(&Room{ID: testRoomID, Type: RoomTypeChannel, Name: testRoomGeneral})

	msgs, err := c.GetHistory(t.Context(), testRoomID, 10, time.Time{})
	if err != nil || len(msgs) != 2 || msgs[0].ID != testRootID || msgs[1].ID != testReplID {
		t.Fatalf("unexpected GetHistory result: err=%v msgs=%+v", err, msgs)
	}

	if u, ok := c.User("u3"); !ok || u.Username != "carol" {
		t.Fatalf("expected carol seeded from mentions, got ok=%v u=%+v", ok, u)
	}

	c.cache.forgetMessage(testReplID)
	c.cache.forgetMessage(testRootID)

	thread, err := c.GetThreadMessages(t.Context(), testReplID)
	if err != nil || len(thread) != 2 || thread[0].ID != testRootID || thread[1].ID != testReplID {
		t.Fatalf("unexpected GetThreadMessages result: err=%v thread=%+v", err, thread)
	}

	found, err := c.SearchMessages(t.Context(), testRoomID, "match", 10)
	if err != nil || len(found) != 2 || found[0].ID != testRootID || found[1].ID != testReplID {
		t.Fatalf("unexpected SearchMessages result: err=%v found=%+v", err, found)
	}
}

func statusRolesTestHandler(t *testing.T, attempts *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/subscriptions.read", "/api/v1/users.setStatus", "/api/v1/users.updateOwnBasicInfo":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{testFieldSuccess: true})
		case "/api/v1/channels.roles":
			if attempts.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				writeJSONResponse(t, w, http.StatusTooManyRequests, map[string]any{testFieldSuccess: false, "error": "rate"})

				return
			}

			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				testFieldSuccess: true,
				"roles":          []map[string]any{{testFieldID: "rr1", testFieldRID: testRoomID, "u": testUserMap("u1", testUserAlice, ""), "roles": []string{"owner"}}},
			})
		case "/api/v1/channels.members":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				testFieldSuccess: true,
				"total":          1,
				"members":        []map[string]any{{testFieldID: "u1", "username": testUserAlice, "active": true}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func TestMarkReadAndStatus(t *testing.T) {
	var attempts atomic.Int32

	srv := httptest.NewServer(statusRolesTestHandler(t, &attempts))
	defer srv.Close()

	c := newUnitClient(t, srv.URL, nil)
	c.cache.upsertRoom(&Room{ID: testRoomID, Type: RoomTypeChannel, Name: testRoomGeneral})
	c.cache.upsertSubscription(&Subscription{
		RoomID:   testRoomID,
		Name:     testRoomGeneral,
		Type:     RoomTypeChannel,
		Open:     true,
		Alert:    true,
		Unread:   4,
		LastSeen: Timestamp{Time: time.Unix(1000, 0).UTC()},
	})

	err := c.MarkRead(t.Context(), testRoomID)
	if err != nil {
		t.Fatalf("MarkRead failed: %v", err)
	}

	sub, ok := c.Subscription(testRoomID)
	if !ok || sub.Alert || sub.Unread != 0 || sub.LastSeen.Time.Unix() <= 1000 {
		t.Fatalf("expected subscription LastSeen updated, got %+v", sub)
	}

	err = c.SetStatus(t.Context(), StatusAway, "")
	if err != nil {
		t.Fatalf("SetStatus failed: %v", err)
	}

	err = c.SetDisplayName(t.Context(), "Renamed Me")
	if err != nil {
		t.Fatalf("SetDisplayName failed: %v", err)
	}

	if me := c.Me(); me == nil || me.Name != "Renamed Me" {
		t.Fatalf("expected Me().Name updated, got %+v", me)
	}
}

func TestRoomMembersRolesAndURLs(t *testing.T) {
	var attempts atomic.Int32

	srv := httptest.NewServer(statusRolesTestHandler(t, &attempts))
	defer srv.Close()

	c := newUnitClient(t, srv.URL, nil)
	c.cache.upsertRoom(&Room{ID: testRoomID, Type: RoomTypeChannel, Name: testRoomGeneral})

	members, err := c.GetRoomMembers(t.Context(), testRoomID)
	if err != nil {
		t.Fatalf("GetRoomMembers failed: %v", err)
	}

	if len(members) != 1 || members[0].Username != testUserAlice {
		t.Fatalf("unexpected GetRoomMembers: %+v", members)
	}

	if roles := c.RoomUserRoles(testRoomID, "u1"); len(roles) != 1 || roles[0] != "owner" {
		t.Fatalf("expected owner role after 429 retry, got %v", roles)
	}

	if got := c.ResolveAttachmentURL("/file-upload/f1/pic.png"); got != srv.URL+"/file-upload/f1/pic.png" {
		t.Fatalf("unexpected ResolveAttachmentURL: %s", got)
	}

	var att Attachment

	err = json.Unmarshal([]byte(`{"title":"pic.png","image_url":"/file-upload/f1/pic.png","image_type":"image/png","image_size":43008,"image_dimensions":{"width":1536,"height":2040}}`), &att)
	if err != nil {
		t.Fatalf("unmarshal Attachment failed: %v", err)
	}

	if att.ImageType != "image/png" || att.ImageSize != 43008 || att.ImageDimensions == nil || att.ImageDimensions.Width != 1536 || att.ImageDimensions.Height != 2040 {
		t.Fatalf("unexpected Attachment metadata: %+v", att)
	}
}

func TestDDPMessageAndNotificationDispatch(t *testing.T) {
	h := &recordingHandler{}
	c := newUnitClient(t, "https://chat.example.com", h)

	meMsg := &Message{
		ID:     "meMsg123456789012",
		RoomID: testRoomID,
		Type:   "me",
		Text:   "waves",
		User:   UserRef{ID: "u1", Username: testUserAlice},
	}
	c.processIncomingMessage(t.Context(), meMsg)

	if len(h.messages) != 1 || h.messages[0].Type != "me" {
		t.Fatalf("expected /me message delivered to OnMessage, got %+v", h.messages)
	}

	c.cache.markSent("send:selfMsg1234567890")
	c.processIncomingMessage(t.Context(), &Message{ID: "selfMsg1234567890", RoomID: testRoomID, Text: "echo"})

	if len(h.messages) != 1 {
		t.Fatalf("expected self-echo dropped, got %d messages", len(h.messages))
	}

	c.handleNotifyRoom(&ddpFields{
		EventName: testRoomID + "/typing",
		Args:      []json.RawMessage{json.RawMessage(`"alice"`), json.RawMessage(`true`)},
	}, true)

	if len(h.typings) != 1 || h.typings[0] != "R1:alice" {
		t.Fatalf("expected typing event R1:alice, got %v", h.typings)
	}

	const thumbsUp = ":+1:"

	msgWithReact := &Message{
		ID:        "reactMsg123456789",
		RoomID:    testRoomID,
		Text:      "hi",
		User:      UserRef{ID: "u1", Username: testUserAlice},
		Reactions: map[string]ReactionSet{thumbsUp: {Usernames: []string{testUserAlice}}},
	}
	c.processIncomingMessage(t.Context(), msgWithReact)
	msgWithReact.Reactions = map[string]ReactionSet{thumbsUp: {Usernames: []string{testUserAlice, testUserBob}}}
	c.processIncomingMessage(t.Context(), msgWithReact)
	msgWithReact.Reactions = map[string]ReactionSet{thumbsUp: {Usernames: []string{testUserBob}}}
	c.processIncomingMessage(t.Context(), msgWithReact)

	if len(h.reactions) != 2 || !h.reactions[0].Added || h.reactions[0].Username != testUserBob || h.reactions[1].Added || h.reactions[1].Username != testUserAlice {
		t.Fatalf("unexpected reaction diff events: %+v", h.reactions)
	}
}

func TestSubscriptionSeedsRoomAndSuppressesSelfSystemJoin(t *testing.T) {
	h := &recordingHandler{}
	c := newUnitClient(t, "https://chat.example.com", h)

	// Subscription event arriving before rooms-changed must immediately make Room() available.
	c.handleSubscriptionsChanged("inserted", json.RawMessage(`{"rid":"NEWROOM1234567890","name":"sandbox","t":"c","open":true}`), true)

	room, ok := c.Room("NEWROOM1234567890")
	if !ok || room.Name != "sandbox" || room.Type != RoomTypeChannel {
		t.Fatalf("expected seeded room sandbox from subscription, got ok=%v room=%+v", ok, room)
	}

	if len(h.members) != 1 || h.members[0].Action != memberActionJoin {
		t.Fatalf("expected 1 join MemberEvent from subscription, got %+v", h.members)
	}

	// Subsequent self "uj" system message must not emit a duplicate self join.
	c.handleSystemMessage(t.Context(), &Message{
		ID:     "ujMsg123456789012",
		RoomID: "NEWROOM1234567890",
		Type:   "uj",
		User:   UserRef{ID: c.UserID(), Username: "me"},
	})

	if len(h.members) != 1 {
		t.Fatalf("expected duplicate self uj suppressed, got %d MemberEvents", len(h.members))
	}
}

func TestRoomMemberIDsAndIsolation(t *testing.T) {
	var memberCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api/v1/channels.members":
			memberCalls.Add(1)

			_ = json.NewEncoder(w).Encode(map[string]any{
				testFieldSuccess: true,
				"total":          2,
				"members": []map[string]any{
					{testFieldID: "u1", "username": testUserAlice, "name": "Alice", "status": StatusOnline, "roles": []string{"user"}},
					{testFieldID: "u2", "username": testUserBob, "name": "Bob", "status": StatusAway, "roles": []string{"admin"}},
				},
			})
		case "/api/v1/channels.roles":
			_ = json.NewEncoder(w).Encode(map[string]any{testFieldSuccess: true, "roles": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newUnitClient(t, srv.URL, nil)
	c.cache.upsertRoom(&Room{ID: testRoomID, Type: RoomTypeChannel, Name: testRoomGeneral})

	// Cache miss fetches members once and returns member IDs.
	ids, err := c.RoomMemberIDs(t.Context(), testRoomID)
	if err != nil {
		t.Fatalf("RoomMemberIDs miss failed: %v", err)
	}

	if len(ids) != 2 || memberCalls.Load() != 1 {
		t.Fatalf("expected 2 member IDs from 1 REST call, got ids=%v calls=%d", ids, memberCalls.Load())
	}

	// Mutating returned slice must not corrupt cache; second call hits cache without HTTP.
	ids[0] = "mutated"

	cachedIDs, err := c.RoomMemberIDs(t.Context(), testRoomID)
	if err != nil {
		t.Fatalf("RoomMemberIDs hit failed: %v", err)
	}

	if memberCalls.Load() != 1 || cachedIDs[0] != "u1" {
		t.Fatalf("expected cached member IDs isolated from mutation, got %v (calls=%d)", cachedIDs, memberCalls.Load())
	}

	// Returned GetRoomMembers users must remain isolated from cached users.
	members, err := c.GetRoomMembers(t.Context(), testRoomID)
	if err != nil {
		t.Fatalf("GetRoomMembers failed: %v", err)
	}

	members[0].Username = "tampered"

	cachedAlice, ok := c.User("u1")
	if !ok || cachedAlice.Username != testUserAlice {
		t.Fatalf("mutating GetRoomMembers result corrupted cache: ok=%v user=%+v", ok, cachedAlice)
	}
}

func TestCacheForEachUserAndUserStatuses(t *testing.T) {
	c := newUnitClient(t, "https://chat.example.com", nil)
	c.cache.upsertUsers([]User{
		{ID: "u1", Username: testUserAlice, Name: "Alice", Status: StatusOnline, Roles: []string{"user"}},
		{ID: "u2", Username: testUserBob, Name: "Bob", Status: StatusAway, Roles: []string{"admin"}},
	})

	visited := 0

	c.ForEachUser(func(u User) bool {
		visited++

		return u.ID != ""
	})

	if visited != 2 {
		t.Fatalf("expected ForEachUser to visit 2 users, got %d", visited)
	}

	stopped := 0

	c.ForEachUser(func(User) bool {
		stopped++

		return false
	})

	if stopped != 1 {
		t.Fatalf("expected ForEachUser early stop after 1 user, got %d", stopped)
	}

	statuses := c.UserStatuses()
	if statuses["u1"] != StatusOnline || statuses["u2"] != StatusAway || len(statuses) != 2 {
		t.Fatalf("unexpected UserStatuses: %+v", statuses)
	}
}

func TestRoomMemberIDsEmptyRoomAndDeduplication(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api/v1/channels.members":
			_ = json.NewEncoder(w).Encode(map[string]any{
				testFieldSuccess: true,
				"total":          3,
				"members": []map[string]any{
					{testFieldID: "u1", "username": testUserAlice},
					{testFieldID: "u1", "username": testUserAlice},
					{testFieldID: "u2", "username": testUserBob},
				},
			})
		case "/api/v1/channels.roles":
			_ = json.NewEncoder(w).Encode(map[string]any{testFieldSuccess: true, "roles": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newUnitClient(t, srv.URL, nil)
	c.cache.upsertRoom(&Room{ID: testRoomID, Type: RoomTypeChannel, Name: testRoomGeneral})

	_, err := c.RoomMemberIDs(t.Context(), "")
	if err == nil {
		t.Fatal("expected error for empty roomID")
	}

	ids, err := c.RoomMemberIDs(t.Context(), testRoomID)
	if err != nil {
		t.Fatalf("RoomMemberIDs failed: %v", err)
	}

	if len(ids) != 2 || ids[0] != "u1" || ids[1] != "u2" {
		t.Fatalf("expected deduplicated [u1 u2], got %v", ids)
	}
}

func TestGetUserInfoFreshSelfRefresh(t *testing.T) {
	var (
		infoCalls atomic.Int32
		meCalls   atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/users.info":
			infoCalls.Add(1)
			http.NotFound(w, r)
		case "/api/v1/me":
			meCalls.Add(1)
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				testFieldID:      "uMe",
				"username":       "me",
				"name":           "Me User",
				"status":         StatusOnline,
				"statusText":     "Available",
				"emails":         []map[string]any{{"address": "me@example.com", "verified": true}},
				testFieldSuccess: true,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newUnitClient(t, srv.URL, nil)
	c.cache.upsertUser(&User{ID: "uMe", Username: "me", Name: "Me User", Status: StatusOffline})

	me, err := c.GetUserInfoFresh(t.Context(), "uMe")
	if err != nil {
		t.Fatalf("GetUserInfoFresh(self) failed: %v", err)
	}

	if me.Status != StatusOnline || me.StatusText != "Available" {
		t.Fatalf("unexpected self refresh: %+v", me)
	}

	if meCalls.Load() != 1 || infoCalls.Load() != 0 {
		t.Fatalf("expected 1 /api/v1/me call and 0 users.info calls, got me=%d info=%d", meCalls.Load(), infoCalls.Load())
	}

	storedMe := c.Me()
	if storedMe == nil || len(storedMe.Emails) != 1 || storedMe.Emails[0].Address != "me@example.com" {
		t.Fatalf("expected Me() updated with email, got %+v", storedMe)
	}

	// Partial bulk upsert preserves existing emails.
	c.cache.upsertUsers([]User{{ID: "uMe", Username: "me", Name: "Me User"}})

	cachedMe, ok := c.User("uMe")
	if !ok || len(cachedMe.Emails) != 1 || cachedMe.Emails[0].Address != "me@example.com" {
		t.Fatalf("expected upsertUsers to preserve Emails, got %+v", cachedMe)
	}
}

func TestGetUserInfoFreshCooldownAndVerification(t *testing.T) {
	var infoCalls atomic.Int32

	lastLogin := time.Now().Add(-45 * time.Minute).UTC().Truncate(time.Second)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/users.info" {
			http.NotFound(w, r)

			return
		}

		infoCalls.Add(1)

		uid := r.URL.Query().Get("userId")
		writeJSONResponse(t, w, http.StatusOK, map[string]any{
			testFieldSuccess: true,
			"user": map[string]any{
				testFieldID:  uid,
				"username":   testUserAlice,
				"name":       "Alice Example",
				"status":     StatusAway,
				"statusText": "In a meeting",
				"utcOffset":  10,
				"emails":     []map[string]any{{"address": "alice@example.com", "verified": true}},
				"roles":      []string{"user"},
				"lastLogin":  lastLogin.Format(time.RFC3339),
			},
		})
	}))
	defer srv.Close()

	c := newUnitClient(t, srv.URL, nil)
	c.cache.seedUserRef(UserRef{ID: "uAlice", Username: testUserAlice, Name: "Alice"})

	if c.StatusVerifiedAt("uAlice") != 0 {
		t.Fatalf("expected unverified seeded stub, got %d", c.StatusVerifiedAt("uAlice"))
	}

	// Concurrent GetUserInfoFresh calls for a cached stub issue only 1 REST call and backfill fields.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			_, _ = c.GetUserInfoFresh(t.Context(), "uAlice")
		})
	}

	wg.Wait()

	if infoCalls.Load() != 1 {
		t.Fatalf("expected 1 users.info call across concurrent refreshes, got %d", infoCalls.Load())
	}

	alice, err := c.GetUserInfoFresh(t.Context(), "uAlice")
	if err != nil {
		t.Fatalf("GetUserInfoFresh(alice) cached cooldown failed: %v", err)
	}

	if infoCalls.Load() != 1 || alice.Status != StatusAway || alice.StatusText != "In a meeting" {
		t.Fatalf("unexpected cached fresh user: alice=%+v infoCalls=%d", alice, infoCalls.Load())
	}

	if len(alice.Emails) != 1 || c.StatusVerifiedAt("uAlice") == 0 {
		t.Fatalf("expected backfilled email and verified status, alice=%+v verified=%d", alice, c.StatusVerifiedAt("uAlice"))
	}

	// Unverified bulk load raising lastActivity invalidates previous verification.
	newerBulk := lastLogin.Add(10 * time.Minute)
	c.cache.upsertUsers([]User{{ID: "uAlice", Username: testUserAlice, LastLogin: Timestamp{Time: newerBulk}}})

	if c.StatusVerifiedAt("uAlice") != 0 {
		t.Fatalf("expected StatusVerifiedAt invalidated by bulk activity update, got %d", c.StatusVerifiedAt("uAlice"))
	}
}

func TestGetUserInfoFreshFallbackAndVerification(t *testing.T) {
	var infoCalls atomic.Int32

	lastLogin := time.Now().Add(-45 * time.Minute).UTC().Truncate(time.Second)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/users.info" {
			infoCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)

			return
		}

		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := newUnitClient(t, srv.URL, nil)
	c.cache.upsertUsers([]User{{
		ID:        "uAlice",
		Username:  testUserAlice,
		Status:    StatusAway,
		LastLogin: Timestamp{Time: lastLogin},
	}})

	// Failed single-attempt refresh falls back to cache without retrying or verifying.
	fallback, err := c.GetUserInfoFresh(t.Context(), "uAlice")
	if err != nil {
		t.Fatalf("expected cached fallback on error, got err=%v", err)
	}

	if fallback == nil || fallback.Status != StatusAway || infoCalls.Load() != 1 {
		t.Fatalf("expected single-attempt fallback without retry, fallback=%+v infoCalls=%d", fallback, infoCalls.Load())
	}

	if c.StatusVerifiedAt("uAlice") != 0 {
		t.Fatalf("expected failed refresh not to verify status, got %d", c.StatusVerifiedAt("uAlice"))
	}

	// Uncached user error returns error and clears cooldown.
	_, err = c.GetUserInfoFresh(t.Context(), "uMissing")
	if err == nil {
		t.Fatal("expected error for uncached user when users.info fails")
	}

	if infoCalls.Load() != 2 {
		t.Fatalf("expected 1 single attempt for uncached user, got total calls=%d", infoCalls.Load())
	}

	// Transitioning away -> offline with only a bulk LastLogin must not verify stale LastLogin.
	c.cache.updateUserPresence("uAlice", testUserAlice, StatusOffline, "", false)

	if c.StatusVerifiedAt("uAlice") != 0 {
		t.Fatalf("expected away->offline with bulk LastLogin to remain unverified, got %d", c.StatusVerifiedAt("uAlice"))
	}

	// Transitioning from online -> offline records live activity and verifies status.
	c.cache.upsertUsers([]User{{ID: "uBob", Username: testUserBob, Status: StatusOnline, LastLogin: Timestamp{Time: lastLogin}}})

	beforeMS := lastLogin.UnixMilli()

	changed, _ := c.cache.updateUserPresence("uBob", testUserBob, StatusOffline, "", false)
	if !changed || c.StatusVerifiedAt("uBob") == 0 || c.GetUserLastActivity("uBob") <= beforeMS {
		t.Fatalf("expected online->offline to record live activity and verify: changed=%v verified=%d last=%d", changed, c.StatusVerifiedAt("uBob"), c.GetUserLastActivity("uBob"))
	}
}

func TestGetUserInfoFreshBulkVsLiveVerification(t *testing.T) {
	lastLogin := time.Now().Add(-7 * 24 * time.Hour).UTC().Truncate(time.Second)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/users.info" {
			http.NotFound(w, r)

			return
		}

		// Non-admin users.info response omitting lastLogin.
		writeJSONResponse(t, w, http.StatusOK, map[string]any{
			testFieldSuccess: true,
			"user": map[string]any{
				testFieldID: "uAlice",
				"username":  testUserAlice,
				"status":    StatusOffline,
			},
		})
	}))
	defer srv.Close()

	c := newUnitClient(t, srv.URL, nil)
	c.cache.upsertUsers([]User{{
		ID:        "uAlice",
		Username:  testUserAlice,
		Status:    StatusOffline,
		LastLogin: Timestamp{Time: lastLogin},
	}})

	_, err := c.GetUserInfoFresh(t.Context(), "uAlice")
	if err != nil {
		t.Fatalf("GetUserInfoFresh failed: %v", err)
	}

	if c.StatusVerifiedAt("uAlice") != 0 {
		t.Fatalf("expected users.info without lastLogin not to verify stale bulk LastLogin, got %d", c.StatusVerifiedAt("uAlice"))
	}

	// After observed live activity, a subsequent users.info without lastLogin verifies it.
	c.cache.clearStatusFetch("uAlice")
	c.cache.recordUserActivity("uAlice", time.Now().Add(-30*time.Minute).UnixMilli())

	_, err = c.GetUserInfoFresh(t.Context(), "uAlice")
	if err != nil {
		t.Fatalf("GetUserInfoFresh after live activity failed: %v", err)
	}

	if c.StatusVerifiedAt("uAlice") == 0 {
		t.Fatal("expected users.info to verify observed live activity")
	}
}

func TestGetUserInfoFreshForbiddenPresenceFallback(t *testing.T) {
	var (
		infoCalls     atomic.Int32
		presenceCalls atomic.Int32
	)

	lastLogin := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/users.info":
			infoCalls.Add(1)
			writeJSONResponse(t, w, http.StatusForbidden, map[string]any{
				testFieldSuccess: false,
				"error":          "unauthorized",
			})
		case "/api/v1/users.presence":
			presenceCalls.Add(1)
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				testFieldSuccess: true,
				"users": []map[string]any{{
					testFieldID:  r.URL.Query().Get("ids"),
					"username":   testUserAlice,
					"name":       "Alice Example",
					"status":     StatusBusy,
					"statusText": "Deep work",
					"utcOffset":  10,
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newUnitClient(t, srv.URL, nil)
	c.cache.upsertUser(&User{
		ID:        "uAlice",
		Username:  testUserAlice,
		Status:    StatusOffline,
		Emails:    []UserEmail{{Address: "alice@example.com"}},
		LastLogin: Timestamp{Time: lastLogin},
	})

	u, err := c.GetUserInfoFresh(t.Context(), "uAlice")
	if err != nil {
		t.Fatalf("GetUserInfoFresh fallback to users.presence failed: %v", err)
	}

	if infoCalls.Load() != 1 || presenceCalls.Load() != 1 {
		t.Fatalf("expected 1 users.info + 1 users.presence call, got info=%d presence=%d", infoCalls.Load(), presenceCalls.Load())
	}

	if u.Status != StatusBusy || u.StatusText != "Deep work" || !u.HasUTCOffset || len(u.Emails) != 1 {
		t.Fatalf("unexpected merged user from users.presence: %+v", u)
	}

	if c.StatusVerifiedAt("uAlice") != 0 {
		t.Fatalf("expected users.presence not to verify stale bulk LastLogin, got %d", c.StatusVerifiedAt("uAlice"))
	}
}

func TestGetUserInfoFresh401ReauthAndTimeout(t *testing.T) {
	var (
		infoCalls  atomic.Int32
		loginCalls atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/users.info":
			n := infoCalls.Add(1)
			if r.Header.Get("X-Auth-Token") == "staleTok" && n == 1 {
				writeJSONResponse(t, w, http.StatusUnauthorized, map[string]any{
					testFieldSuccess: false,
					"error":          "unauthorized",
				})

				return
			}

			if r.URL.Query().Get("userId") == "uSlow" {
				<-r.Context().Done()

				return
			}

			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				testFieldSuccess: true,
				"user": map[string]any{
					testFieldID: "uAlice",
					"username":  testUserAlice,
					"status":    StatusOnline,
				},
			})
		case "/api/v1/login":
			loginCalls.Add(1)
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"status": "success",
				"data": map[string]any{
					"userId":    "uMe",
					"authToken": "freshTok",
					"me":        map[string]any{testFieldID: "uMe", "username": "me"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newUnitClient(t, srv.URL, nil)
	c.cred = Credentials{Login: "me", Pass: "secret"}
	c.authToken = "staleTok"
	c.ready.Store(true)
	c.cache.upsertUsers([]User{
		{ID: "uAlice", Username: testUserAlice, Status: StatusOffline},
		{ID: "uSlow", Username: "slow", Status: StatusAway},
	})

	u, err := c.GetUserInfoFresh(t.Context(), "uAlice")
	if err != nil {
		t.Fatalf("GetUserInfoFresh 401 reauth failed: %v", err)
	}

	if u.Status != StatusOnline || loginCalls.Load() != 1 || infoCalls.Load() != 2 {
		t.Fatalf("unexpected 401 reauth result: u=%+v loginCalls=%d infoCalls=%d", u, loginCalls.Load(), infoCalls.Load())
	}

	// Short deadline falls back cleanly to cache without hanging.
	shortCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	slow, err := c.GetUserInfoFresh(shortCtx, "uSlow")
	if err != nil || slow == nil || slow.Status != StatusAway {
		t.Fatalf("expected cached fallback on timeout, got slow=%+v err=%v", slow, err)
	}
}

func TestGetUserInfoFreshCanceledAndRoomHasCachedMember(t *testing.T) {
	c := newUnitClient(t, "https://chat.example.com", nil)
	c.cache.upsertUsers([]User{{ID: "uAlice", Username: testUserAlice, Status: StatusAway}})

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	uCanceled, err := c.GetUserInfoFresh(canceledCtx, "uAlice")
	if err != nil || uCanceled == nil {
		t.Fatalf("expected cached fallback on canceled ctx, got u=%+v err=%v", uCanceled, err)
	}

	_, err = c.GetUserInfoFresh(canceledCtx, "uMissing")
	if err == nil {
		t.Fatal("expected error on canceled ctx for uncached user")
	}

	c.cache.setRoomMembers(testRoomID, []*User{{ID: "uAlice", Username: testUserAlice}})

	if !c.RoomHasCachedMember(testRoomID, "uAlice") || c.RoomHasCachedMember(testRoomID, "uBob") || c.RoomHasCachedMember("other", "uAlice") {
		t.Fatal("unexpected RoomHasCachedMember result")
	}
}

func TestAuthenticatePrimesFreshSelfStatusCache(t *testing.T) {
	var meCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/me" {
			meCalls.Add(1)
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				testFieldID:      "uMe",
				"username":       "me",
				"name":           "Me User",
				"status":         StatusOnline,
				"statusText":     "Ready",
				testFieldSuccess: true,
			})

			return
		}

		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := newUnitClient(t, srv.URL, nil)
	c.cred.Token = "uMe:tok123"

	err := c.authenticate(t.Context())
	if err != nil {
		t.Fatalf("authenticate failed: %v", err)
	}

	me, err := c.GetUserInfoFresh(t.Context(), "uMe")
	if err != nil {
		t.Fatalf("GetUserInfoFresh(self) failed: %v", err)
	}

	if me == nil || me.Status != StatusOnline || me.StatusText != "Ready" {
		t.Fatalf("unexpected self user: %+v", me)
	}

	if got := meCalls.Load(); got != 1 {
		t.Fatalf("expected 1 /api/v1/me call across login + immediate GetUserInfoFresh, got %d", got)
	}
}

func TestAuthenticatePasswordSelfStatusCache(t *testing.T) {
	cases := []struct {
		name           string
		loginMe        map[string]any
		meRespStatus   string
		meRespText     string
		wantStatus     string
		wantStatusText string
		wantMeCalls    int32
	}{
		{
			name: "data.Me with status skips redundant /api/v1/me",
			loginMe: map[string]any{
				testFieldID:  "uMe",
				"username":   "me",
				"name":       "Me User",
				"status":     StatusBusy,
				"statusText": "In a meeting",
			},
			wantStatus:     StatusBusy,
			wantStatusText: "In a meeting",
			wantMeCalls:    0,
		},
		{
			name: "data.Me omitting status still allows GetUserInfoFresh",
			loginMe: map[string]any{
				testFieldID: "uMe",
				"username":  "me",
				"name":      "Me User",
			},
			meRespStatus:   StatusAway,
			meRespText:     "Lunch",
			wantStatus:     StatusAway,
			wantStatusText: "Lunch",
			wantMeCalls:    1,
		},
		{
			name:           "nil data.Me falls back to /api/v1/me and primes cache",
			meRespStatus:   StatusOnline,
			meRespText:     "Active",
			wantStatus:     StatusOnline,
			wantStatusText: "Active",
			wantMeCalls:    1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var meCalls atomic.Int32

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/login":
					data := map[string]any{
						"userId":    "uMe",
						"authToken": "tok-pw",
					}
					if tc.loginMe != nil {
						data["me"] = tc.loginMe
					}

					writeJSONResponse(t, w, http.StatusOK, map[string]any{
						"status": "success",
						"data":   data,
					})
				case "/api/v1/me":
					meCalls.Add(1)
					writeJSONResponse(t, w, http.StatusOK, map[string]any{
						testFieldID:      "uMe",
						"username":       "me",
						"name":           "Me User",
						"status":         tc.meRespStatus,
						"statusText":     tc.meRespText,
						testFieldSuccess: true,
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			c := newUnitClient(t, srv.URL, nil)
			c.cred.Login = "me"
			c.cred.Pass = "secret"

			err := c.authenticate(t.Context())
			if err != nil {
				t.Fatalf("authenticate failed: %v", err)
			}

			me, err := c.GetUserInfoFresh(t.Context(), "uMe")
			if err != nil {
				t.Fatalf("GetUserInfoFresh(self) failed: %v", err)
			}

			if me == nil || me.Status != tc.wantStatus || me.StatusText != tc.wantStatusText {
				t.Fatalf("unexpected self user: got %+v, want status=%q text=%q", me, tc.wantStatus, tc.wantStatusText)
			}

			if got := meCalls.Load(); got != tc.wantMeCalls {
				t.Fatalf("expected %d /api/v1/me calls, got %d", tc.wantMeCalls, got)
			}
		})
	}
}

func TestPrefetchUsersProbeTimeoutSingleAttempt(t *testing.T) {
	prevTimeout := userProbeTimeout
	userProbeTimeout = 40 * time.Millisecond

	t.Cleanup(func() { userProbeTimeout = prevTimeout })

	var listCalls atomic.Int32

	release := make(chan struct{})
	defer close(release)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/users.list" {
			listCalls.Add(1)

			select {
			case <-release:
			case <-r.Context().Done():
			}

			return
		}

		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := newUnitClient(t, srv.URL, nil)

	start := time.Now()

	c.wg.Add(1)
	c.prefetchUsers(t.Context())

	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Fatalf("expected probe to time out quickly under userProbeTimeout, took %s", elapsed)
	}

	if got := listCalls.Load(); got != 1 {
		t.Fatalf("expected single users.list probe attempt on deadline timeout, got %d", got)
	}

	partial, _ := c.UsersPartial()
	if !partial {
		t.Fatal("expected UsersPartial() to be true after probe timeout")
	}

	select {
	case ev := <-c.eventCh:
		if ev.kind != ddpEventUsersLoaded {
			t.Fatalf("expected ddpEventUsersLoaded, got %v", ev.kind)
		}
	default:
		t.Fatal("expected ddpEventUsersLoaded to be emitted after probe timeout")
	}
}

func TestPrefetchUsersProbeRetriesTransientErrorWithinTimeout(t *testing.T) {
	prevTimeout := userProbeTimeout
	userProbeTimeout = 3 * time.Second

	t.Cleanup(func() { userProbeTimeout = prevTimeout })

	var listCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/users.list" {
			if listCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)

				return
			}

			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"users": []map[string]any{
					{testFieldID: "uAlice", "username": testUserAlice, "status": StatusOnline},
				},
				"count":          1,
				"offset":         0,
				"total":          1,
				testFieldSuccess: true,
			})

			return
		}

		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := newUnitClient(t, srv.URL, nil)

	c.wg.Add(1)
	c.prefetchUsers(t.Context())

	if got := listCalls.Load(); got != 2 {
		t.Fatalf("expected probe to retry once on transient 503, got %d calls", got)
	}

	partial, total := c.UsersPartial()
	if partial || total != 1 {
		t.Fatalf("expected full user load after transient 503 retry, got partial=%v total=%d", partial, total)
	}

	if _, ok := c.User("uAlice"); !ok {
		t.Fatal("expected uAlice to be cached after probe retry succeeded")
	}
}

func TestRefreshRoomsAndSubsIfStale(t *testing.T) {
	var (
		subsCalls  atomic.Int32
		roomsCalls atomic.Int32
		failRooms  atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/subscriptions.get":
			subsCalls.Add(1)
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"update": []map[string]any{
					{"rid": "r1", "name": "general", "t": RoomTypeChannel, "open": true},
				},
				testFieldSuccess: true,
			})
		case "/api/v1/rooms.get":
			roomsCalls.Add(1)

			if failRooms.Load() {
				w.WriteHeader(http.StatusInternalServerError)

				return
			}

			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"update": []map[string]any{
					{testFieldID: "r1", "name": "general", "t": RoomTypeChannel},
				},
				testFieldSuccess: true,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	assertCalls := func(step string, wantSubs, wantRooms int32) {
		t.Helper()

		if subsCalls.Load() != wantSubs || roomsCalls.Load() != wantRooms {
			t.Fatalf("%s: got subs=%d rooms=%d, want subs=%d rooms=%d",
				step, subsCalls.Load(), roomsCalls.Load(), wantSubs, wantRooms)
		}
	}

	c := newUnitClient(t, srv.URL, nil)
	c.SetReconnectMessageSyncLimit(15 * time.Minute)

	conn := &ddpConn{closed: make(chan struct{})}

	// Successful reconnect sync records freshness so an immediate
	// RefreshRoomsAndSubsIfStale skips duplicate subscriptions.get/rooms.get calls.
	c.syncAfterReconnect(t.Context(), conn, time.Now().Add(-30*time.Minute), 30*time.Minute)
	assertCalls("syncAfterReconnect", 1, 1)

	err := c.RefreshRoomsAndSubsIfStale(t.Context(), 30*time.Second)
	if err != nil {
		t.Fatalf("RefreshRoomsAndSubsIfStale (fresh) failed: %v", err)
	}

	assertCalls("fresh RefreshRoomsAndSubsIfStale", 1, 1)

	// Stale timestamp triggers a full refresh.
	c.lastReconnectRoomsSync.Store(time.Now().Add(-time.Minute).UnixNano())

	err = c.RefreshRoomsAndSubsIfStale(t.Context(), 30*time.Second)
	if err != nil {
		t.Fatalf("RefreshRoomsAndSubsIfStale (stale) failed: %v", err)
	}

	assertCalls("stale RefreshRoomsAndSubsIfStale", 2, 2)

	// Failed reconnect sync clears freshness so fallback refresh runs immediately.
	failRooms.Store(true)
	c.syncAfterReconnect(t.Context(), conn, time.Now().Add(-30*time.Minute), 30*time.Minute)

	if got := c.lastReconnectRoomsSync.Load(); got != 0 {
		t.Fatalf("expected failed syncAfterReconnect to clear freshness, got %d", got)
	}

	failRooms.Store(false)

	beforeSubs := subsCalls.Load()
	beforeRooms := roomsCalls.Load()

	err = c.RefreshRoomsAndSubsIfStale(t.Context(), 30*time.Second)
	if err != nil {
		t.Fatalf("RefreshRoomsAndSubsIfStale (post-failure fallback) failed: %v", err)
	}

	assertCalls("post-failure fallback RefreshRoomsAndSubsIfStale", beforeSubs+1, beforeRooms+1)
}
