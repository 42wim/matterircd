package rocketchatclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func newAuditTestDDPClient(t *testing.T, srvURL string, eventBuf int) *Client {
	t.Helper()

	cache, err := newStateCache(64, 64, 64)
	if err != nil {
		t.Fatal(err)
	}

	rootLogger, rootAPILogger := newLoggers()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	wsURL := "ws" + strings.TrimPrefix(srvURL, "http") + "/websocket"
	c := &Client{
		httpURL:         srvURL,
		wsURL:           wsURL,
		opts:            defaultOptions(),
		ctx:             ctx,
		cancel:          cancel,
		rootLogger:      rootLogger,
		logger:          rootLogger.WithField("prefix", "test"),
		rootAPILogger:   rootAPILogger,
		apiLogger:       rootAPILogger.WithField("prefix", "test-api"),
		httpClient:      &http.Client{Timeout: 5 * time.Second},
		cache:           cache,
		eventCh:         make(chan ddpEvent, eventBuf),
		roomDeleteSubs:  make(map[string]string),
		roomTypingSubs:  make(map[string]string),
		roomSubInFlight: make(map[string]struct{}),
	}

	c.authMu.Lock()
	c.userID = "uMe"
	c.authToken = "secret-token"
	c.authMu.Unlock()

	return c
}

func TestConnectOnceDropDuringReconnectSyncReturnsNotConnected(t *testing.T) {
	var (
		wsMu     sync.Mutex
		activeWS *websocket.Conn
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/websocket" {
			serveMockDDPForTest(w, r, func(ws *websocket.Conn) {
				wsMu.Lock()
				activeWS = ws
				wsMu.Unlock()
			})

			return
		}

		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api/v1/subscriptions.get":
			// Drop the WebSocket while syncAfterReconnect is running.
			wsMu.Lock()
			ws := activeWS
			wsMu.Unlock()

			if ws != nil {
				_ = ws.Close()
			}

			// Wait briefly so client readLoop closes conn.closed before sync returns.
			time.Sleep(50 * time.Millisecond)

			_, _ = w.Write([]byte(`{"success":true,"update":[]}`))
		case "/api/v1/rooms.get":
			_, _ = w.Write([]byte(`{"success":true,"update":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	c := newAuditTestDDPClient(t, srv.URL, 16)
	prevSyncNS := time.Now().Add(-2 * time.Minute).UnixNano()
	prevDiscNS := time.Now().Add(-time.Minute).UnixNano()

	c.ready.Store(true)
	c.lastSync.Store(prevSyncNS)
	c.lastDisconnect.Store(prevDiscNS)

	wasConnected, err := c.connectOnce(t.Context())
	if err == nil {
		t.Fatal("expected connectOnce error when socket drops during syncAfterReconnect")
	}

	if wasConnected {
		t.Fatal("expected wasConnected=false when connection closed before finishSessionSync completed")
	}

	if c.Connected() {
		t.Fatal("expected client.Connected() to remain false")
	}

	if got := c.lastDisconnect.Load(); got != prevDiscNS {
		t.Fatalf("expected original lastDisconnect %d to be preserved, got %d", prevDiscNS, got)
	}

	if got := c.lastSync.Load(); got != prevSyncNS {
		t.Fatalf("expected original lastSync %d to be preserved, got %d", prevSyncNS, got)
	}
}

func TestConnectOnceDropWhileEnqueuingReadyResetsState(t *testing.T) {
	wsCh := make(chan *websocket.Conn, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/websocket" {
			serveMockDDPForTest(w, r, func(ws *websocket.Conn) {
				select {
				case wsCh <- ws:
				default:
				}
			})

			return
		}

		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api/v1/subscriptions.get", "/api/v1/rooms.get", "/api/v1/users.list":
			_, _ = w.Write([]byte(`{"success":true,"update":[],"total":0,"users":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	// Buffer size 1, pre-filled so emitReadyOrReconnect blocks on eventCh until ws closes.
	c := newAuditTestDDPClient(t, srv.URL, 1)
	c.eventCh <- ddpEvent{kind: ddpEventSyncStart}

	go func() {
		ws := <-wsCh

		// Wait until emitReadyOrReconnect marks ready=true and blocks on full eventCh.
		deadline := time.Now().Add(3 * time.Second)
		for !c.ready.Load() && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}

		_ = ws.Close()
	}()

	wasConnected, err := c.connectOnce(t.Context())
	if err == nil {
		t.Fatal("expected connectOnce error when socket closes while enqueuing Ready")
	}

	if wasConnected {
		t.Fatal("expected wasConnected=false when Ready could not be enqueued before close")
	}

	if c.Connected() {
		t.Fatal("expected client.Connected() to be false after failed Ready enqueue")
	}

	if c.ready.Load() {
		t.Fatal("expected client.ready to be reset to false after failed Ready enqueue")
	}
}

type auditUserUpdateHandler struct {
	recordingHandler

	userUpdates []*User
}

func (h *auditUserUpdateHandler) OnUserUpdate(u *User) {
	h.mu.Lock()
	h.userUpdates = append(h.userUpdates, cloneUser(u))
	h.mu.Unlock()
}

func TestRefreshRoomsAndSubsPrunesDepartedRoomsAndRoomRoles(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/subscriptions.get":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				testFieldSuccess: true,
				"update": []map[string]any{
					{"rid": "R_KEEP", "name": "keep", "t": RoomTypeChannel, "open": true},
				},
			})
		case "/api/v1/rooms.get":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				testFieldSuccess: true,
				"update": []map[string]any{
					{testFieldID: "R_KEEP", "name": "keep", "t": RoomTypeChannel},
					{testFieldID: "R_PUB_LEFT", "name": "pub-left", "t": RoomTypeChannel},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	c := newUnitClient(t, srv.URL, nil)
	c.cache.upsertRoom(&Room{ID: "R_KEEP", Name: "keep", Type: RoomTypeChannel})
	c.cache.upsertSubscription(&Subscription{RoomID: "R_KEEP", Name: "keep", Type: RoomTypeChannel, Open: true})
	c.cache.setRoomRoles("R_KEEP", []RoomRole{{RoomID: "R_KEEP", User: UserRef{ID: "u1"}, Roles: []string{"owner"}}})

	c.cache.upsertRoom(&Room{ID: "R_GONE", Name: "gone", Type: RoomTypeChannel})
	c.cache.upsertSubscription(&Subscription{RoomID: "R_GONE", Name: "gone", Type: RoomTypeChannel, Open: true})
	c.cache.setRoomRoles("R_GONE", []RoomRole{{RoomID: "R_GONE", User: UserRef{ID: "u2"}, Roles: []string{"moderator"}}})

	// removeSubscription must also clear roomRoles.
	c.cache.removeSubscription("R_GONE")

	if len(c.RoomUserRoles("R_GONE", "u2")) != 0 {
		t.Fatal("expected removeSubscription to clear roomRoles")
	}

	// Re-seed departed room/sub/roles and an unsubscribed public room still listed by rooms.get.
	c.cache.upsertSubscription(&Subscription{RoomID: "R_GONE", Name: "gone", Type: RoomTypeChannel, Open: true})
	c.cache.setRoomRoles("R_GONE", []RoomRole{{RoomID: "R_GONE", User: UserRef{ID: "u2"}, Roles: []string{"moderator"}}})
	c.cache.upsertSubscription(&Subscription{RoomID: "R_PUB_LEFT", Name: "pub-left", Type: RoomTypeChannel, Open: true})
	c.cache.setRoomRoles("R_PUB_LEFT", []RoomRole{{RoomID: "R_PUB_LEFT", User: UserRef{ID: "u2"}, Roles: []string{"owner"}}})

	conn := newDDPConn(nil)
	c.setActiveConn(conn)
	t.Cleanup(conn.close)

	c.connMu.Lock()
	c.roomDeleteSubs["R_PUB_LEFT"] = "sub-del-pub"
	c.roomTypingSubs["R_PUB_LEFT"] = "sub-typ-pub"
	c.connMu.Unlock()

	err := c.RefreshRoomsAndSubs(t.Context())
	if err != nil {
		t.Fatalf("RefreshRoomsAndSubs failed: %v", err)
	}

	if _, ok := c.Room("R_GONE"); ok {
		t.Fatal("expected departed room R_GONE pruned")
	}

	if _, ok := c.Subscription("R_GONE"); ok {
		t.Fatal("expected departed subscription R_GONE pruned")
	}

	if len(c.RoomUserRoles("R_GONE", "u2")) != 0 {
		t.Fatal("expected departed roomRoles for R_GONE pruned")
	}

	if len(c.RoomUserRoles("R_PUB_LEFT", "u2")) != 0 {
		t.Fatal("expected roomRoles pruned for unsubscribed public room R_PUB_LEFT")
	}

	if len(conn.writeCh) != 2 {
		t.Fatalf("expected 2 DDP unsub frames for departed room R_PUB_LEFT, got %d", len(conn.writeCh))
	}

	if !c.RoomUserHasRole("R_KEEP", "u1", "owner") {
		t.Fatal("expected active room R_KEEP roles preserved")
	}
}

func TestLiveUserUpdateSyncsMeAndEmitsHandler(t *testing.T) {
	h := &auditUserUpdateHandler{}
	c := newUnitClient(t, "https://chat.example.com", h)
	c.cache.upsertUser(&User{ID: "uMe", Username: "me", Name: "Me User", Status: StatusOnline})
	c.cache.upsertUser(&User{ID: "u1", Username: testUserAlice, Name: "Alice", Status: StatusOffline})

	// Users:NameChanged for self updates c.Me() and emits OnUserUpdate.
	c.handleNotifyLogged(&ddpFields{
		EventName: "Users:NameChanged",
		Args:      []json.RawMessage{json.RawMessage(`{"_id":"uMe","name":"New Me","username":"me_renamed"}`)},
	}, true)

	me := c.Me()
	if me == nil || me.Name != "New Me" || me.Username != "me_renamed" {
		t.Fatalf("expected c.Me() synced from Users:NameChanged, got %+v", me)
	}

	// Duplicate unchanged Users:NameChanged does not double-emit.
	c.handleNotifyLogged(&ddpFields{
		EventName: "Users:NameChanged",
		Args:      []json.RawMessage{json.RawMessage(`{"_id":"uMe","name":"New Me","username":"me_renamed"}`)},
	}, true)

	// user-status carrying a changed username emits both OnPresence and OnUserUpdate.
	c.handleNotifyLogged(&ddpFields{
		EventName: "user-status",
		Args:      []json.RawMessage{json.RawMessage(`["u1","alice_new",1,"Working"]`)},
	}, true)

	// Self user-status syncs c.Me().Status and c.Me().StatusText.
	c.handleNotifyLogged(&ddpFields{
		EventName: "user-status",
		Args:      []json.RawMessage{json.RawMessage(`["uMe","me_renamed",2,"Lunch"]`)},
	}, true)

	if me = c.Me(); me == nil || me.Status != StatusAway || me.StatusText != "Lunch" {
		t.Fatalf("expected c.Me() status synced from self user-status, got %+v", me)
	}

	// Out-of-order username swap must not delete another user's newly claimed usersByName entry.
	c.cache.upsertUser(&User{ID: "u2", Username: "bob", Name: "Bob"})
	c.handleNotifyLogged(&ddpFields{
		EventName: "Users:NameChanged",
		Args:      []json.RawMessage{json.RawMessage(`{"_id":"u2","username":"alice_new"}`)},
	}, true)
	c.handleNotifyLogged(&ddpFields{
		EventName: "Users:NameChanged",
		Args:      []json.RawMessage{json.RawMessage(`{"_id":"u1","username":"alice_final"}`)},
	}, true)

	if claimed, ok := c.UserByUsername("alice_new"); !ok || claimed.ID != "u2" {
		t.Fatalf("expected u2 to retain alice_new in usersByName, got ok=%v user=%+v", ok, claimed)
	}

	if len(h.presences) != 2 || h.presences[0] != "u1:online" || h.presences[1] != "uMe:away" {
		t.Fatalf("unexpected presences: %v", h.presences)
	}

	if len(h.userUpdates) != 4 || h.userUpdates[0].Name != "New Me" || h.userUpdates[1].Username != "alice_new" {
		t.Fatalf("unexpected OnUserUpdate events: %+v", h.userUpdates)
	}
}

func TestGetRoomMembersMidPaginationErrorDoesNotCacheTruncatedRoster(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/channels.members" {
			http.NotFound(w, r)

			return
		}

		if r.URL.Query().Get("offset") == "0" {
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				testFieldSuccess: true,
				"total":          2,
				"members":        []map[string]any{{testFieldID: "u1", "username": testUserAlice}},
			})

			return
		}

		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"success":false,"error":"page2 failed"}`))
	}))
	t.Cleanup(srv.Close)

	c := newUnitClient(t, srv.URL, nil)
	c.cache.upsertRoom(&Room{ID: testRoomID, Type: RoomTypeChannel, Name: testRoomGeneral})

	members, err := c.GetRoomMembers(t.Context(), testRoomID)
	if err == nil || members != nil {
		t.Fatalf("expected error on page-2 failure, got members=%v err=%v", members, err)
	}

	if c.RoomHasCachedMember(testRoomID, "u1") {
		t.Fatal("expected truncated member list NOT to be cached on mid-pagination error")
	}
}

func TestGetHistoryMidPaginationErrorDoesNotSeedSeenMsgs(t *testing.T) {
	baseTS := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	var firstID string

	page1 := make([]map[string]any, historyPageLimit)
	for i := range historyPageLimit {
		id := "histMsg" + strings.Repeat("0", 8) + string(rune('A'+i/26)) + string(rune('a'+i%26))
		if i == 0 {
			firstID = id
		}

		page1[i] = map[string]any{
			testFieldID:  id,
			testFieldRID: testRoomID,
			ddpFieldMsg:  "msg",
			"ts":         baseTS.Add(-time.Duration(i) * time.Second).Format(time.RFC3339),
			"u":          testUserMap("u1", testUserAlice, "Alice"),
		}
	}

	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/channels.history" {
			http.NotFound(w, r)

			return
		}

		if calls.Add(1) == 1 {
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				testFieldSuccess: true,
				testFieldMsgs:    page1,
			})

			return
		}

		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"success":false,"error":"page2 down"}`))
	}))
	t.Cleanup(srv.Close)

	h := &recordingHandler{}
	c := newUnitClient(t, srv.URL, h)
	c.cache.upsertRoom(&Room{ID: testRoomID, Type: RoomTypeChannel, Name: testRoomGeneral})

	_, err := c.GetHistory(t.Context(), testRoomID, 200, baseTS.Add(-time.Hour))
	if err == nil {
		t.Fatal("expected GetHistory error on page-2 failure")
	}

	if _, ok := c.CachedMessage(firstID); ok {
		t.Fatal("expected page-1 message NOT cached after failed GetHistory")
	}

	// Live delivery of a page-1 message must not be dropped as already seen.
	c.processIncomingMessage(t.Context(), &Message{
		ID:        firstID,
		RoomID:    testRoomID,
		Text:      "live after failed history",
		Timestamp: Timestamp{Time: baseTS},
		UpdatedAt: Timestamp{Time: baseTS},
		User:      UserRef{ID: "u1", Username: testUserAlice},
	})

	if len(h.messages) != 1 || h.messages[0].ID != firstID {
		t.Fatalf("expected live OnMessage after failed GetHistory, got %+v", h.messages)
	}
}

func TestUnseenStreamMessageSuppressesReactionsAndStaleEdits(t *testing.T) {
	h := &recordingHandler{}
	c := newUnitClient(t, "https://chat.example.com", h)
	now := time.Now().UTC().Truncate(time.Second)

	// 1. Reaction on unseen old message seeds reactions without re-emitting OnMessage.
	reactMsg := &Message{
		ID:        "oldReact123456789",
		RoomID:    testRoomID,
		Text:      "old post",
		Timestamp: Timestamp{Time: now.Add(-time.Hour)},
		UpdatedAt: Timestamp{Time: now},
		User:      UserRef{ID: "u1", Username: testUserAlice},
		Reactions: map[string]ReactionSet{":+1:": {Usernames: []string{testUserBob}}},
	}
	c.processIncomingMessage(t.Context(), reactMsg)

	// Subsequent reaction on that now-seen message emits OnReaction cleanly.
	reactMsg.Reactions = map[string]ReactionSet{":+1:": {Usernames: []string{testUserBob, testUserAlice}}}
	c.processIncomingMessage(t.Context(), reactMsg)

	// 2. Last reaction removed on unseen old message (UpdatedAt >> Timestamp) must not emit OnMessage.
	c.processIncomingMessage(t.Context(), &Message{
		ID:        "oldUnreact1234567",
		RoomID:    testRoomID,
		Text:      "old post unreact",
		Timestamp: Timestamp{Time: now.Add(-10 * time.Minute)},
		UpdatedAt: Timestamp{Time: now},
		User:      UserRef{ID: "u1", Username: testUserAlice},
	})

	// 3. Reaction/reply on unseen previously-edited message (UpdatedAt >> EditedAt) must not emit stale OnEdit.
	oldEditAt := Timestamp{Time: now.Add(-10 * time.Minute)}
	c.processIncomingMessage(t.Context(), &Message{
		ID:          "oldEdited12345678",
		RoomID:      testRoomID,
		Text:        "edited long ago",
		Timestamp:   Timestamp{Time: now.Add(-time.Hour)},
		EditedAt:    &oldEditAt,
		UpdatedAt:   Timestamp{Time: now},
		ThreadCount: 1,
		User:        UserRef{ID: "u1", Username: testUserAlice},
	})

	// 4. Genuine live edit on unseen message (UpdatedAt ~= EditedAt) emits OnEdit.
	freshEditAt := Timestamp{Time: now}
	c.processIncomingMessage(t.Context(), &Message{
		ID:        "freshEdit12345678",
		RoomID:    testRoomID,
		Text:      "edited right now",
		Timestamp: Timestamp{Time: now.Add(-time.Hour)},
		EditedAt:  &freshEditAt,
		UpdatedAt: Timestamp{Time: now.Add(500 * time.Millisecond)},
		User:      UserRef{ID: "u1", Username: testUserAlice},
	})

	// 5. Genuine new message emits OnMessage.
	c.processIncomingMessage(t.Context(), &Message{
		ID:        "brandNew123456789",
		RoomID:    testRoomID,
		Text:      "hello world",
		Timestamp: Timestamp{Time: now},
		UpdatedAt: Timestamp{Time: now.Add(100 * time.Millisecond)},
		User:      UserRef{ID: "u1", Username: testUserAlice},
	})

	if len(h.messages) != 1 || h.messages[0].ID != "brandNew123456789" {
		t.Fatalf("expected only brandNew OnMessage, got %+v", h.messages)
	}

	if len(h.edits) != 1 || h.edits[0].ID != "freshEdit12345678" {
		t.Fatalf("expected only freshEdit OnEdit, got %+v", h.edits)
	}

	if len(h.reactions) != 1 || !h.reactions[0].Added || h.reactions[0].Username != testUserAlice {
		t.Fatalf("expected 1 subsequent OnReaction for alice, got %+v", h.reactions)
	}
}

func TestClientLogoutIdempotentPurgesCachesAndAsyncREST(t *testing.T) {
	var logoutCalls atomic.Int32

	logoutStarted := make(chan struct{}, 2)
	releaseLogout := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/logout" {
			logoutCalls.Add(1)

			select {
			case logoutStarted <- struct{}{}:
			default:
			}

			<-releaseLogout
			writeJSONResponse(t, w, http.StatusOK, map[string]any{testFieldSuccess: true})

			return
		}

		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(releaseLogout) })

	c := newUnitClient(t, srv.URL, nil)
	c.cache.upsertUser(&User{ID: "u1", Username: testUserAlice})
	c.cache.upsertRoom(&Room{ID: testRoomID, Name: testRoomGeneral, Type: RoomTypeChannel})
	c.cache.cacheMessage(&Message{ID: testRootID, RoomID: testRoomID, Text: "cached"})

	start := time.Now()

	c.Logout()
	c.Logout()

	if time.Since(start) >= 500*time.Millisecond {
		t.Fatalf("expected Logout not to block on slow /api/v1/logout, took %s", time.Since(start))
	}

	select {
	case <-logoutStarted:
	case <-time.After(time.Second):
		t.Fatal("expected async /api/v1/logout call")
	}

	if logoutCalls.Load() != 1 {
		t.Fatalf("expected idempotent Logout to call /api/v1/logout once, got %d", logoutCalls.Load())
	}

	if c.UserCount() != 0 || len(c.Rooms()) != 0 {
		t.Fatalf("expected stateCache purged on Logout: users=%d rooms=%d", c.UserCount(), len(c.Rooms()))
	}

	if _, ok := c.CachedMessage(testRootID); ok {
		t.Fatal("expected msgCache purged on Logout")
	}
}

func TestProcessSyncedMessageDeliversDisconnectWindowMessages(t *testing.T) {
	h := &recordingHandler{}
	c := newUnitClient(t, "https://chat.example.com", h)
	since := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Minute)

	// 1. Missed disconnect-window message that already got a reaction >5s later must still emit OnMessage.
	reacted := &Message{
		ID:        "syncReact12345678",
		RoomID:    testRoomID,
		Text:      "missed with reaction",
		Timestamp: Timestamp{Time: since.Add(30 * time.Second)},
		UpdatedAt: Timestamp{Time: since.Add(60 * time.Second)},
		User:      UserRef{ID: "u1", Username: testUserAlice},
		Reactions: map[string]ReactionSet{":+1:": {Usernames: []string{testUserBob}}},
	}
	c.processSyncedMessage(t.Context(), reacted, since)

	// 2. Missed disconnect-window message that already got a thread reply must still emit OnMessage.
	threaded := &Message{
		ID:          "syncThread1234567",
		RoomID:      testRoomID,
		Text:        "missed with reply",
		Timestamp:   Timestamp{Time: since.Add(40 * time.Second)},
		UpdatedAt:   Timestamp{Time: since.Add(70 * time.Second)},
		ThreadCount: 2,
		User:        UserRef{ID: "u1", Username: testUserAlice},
	}
	c.processSyncedMessage(t.Context(), threaded, since)

	// 3. Missed disconnect-window message edited and later reacted must still emit OnMessage.
	editTS := Timestamp{Time: since.Add(45 * time.Second)}
	editedReacted := &Message{
		ID:        "syncEdReact123456",
		RoomID:    testRoomID,
		Text:      "missed edited then reacted",
		Timestamp: Timestamp{Time: since.Add(42 * time.Second)},
		EditedAt:  &editTS,
		UpdatedAt: Timestamp{Time: since.Add(80 * time.Second)},
		User:      UserRef{ID: "u1", Username: testUserAlice},
		Reactions: map[string]ReactionSet{":heart:": {Usernames: []string{testUserBob}}},
	}
	c.processSyncedMessage(t.Context(), editedReacted, since)

	// 4. Own sent message echo in disconnect window is still suppressed.
	c.cache.markSent("send:syncOwn1234567890")
	c.processSyncedMessage(t.Context(), &Message{
		ID:        "syncOwn1234567890",
		RoomID:    testRoomID,
		Text:      "my own",
		Timestamp: Timestamp{Time: since.Add(50 * time.Second)},
		User:      UserRef{ID: "uMe", Username: "me"},
	}, since)

	// 5. Pre-disconnect old message edited during disconnect emits OnEdit; older edit does not.
	recentEdit := Timestamp{Time: since.Add(55 * time.Second)}
	c.processSyncedMessage(t.Context(), &Message{
		ID:        "oldSyncEdit123456",
		RoomID:    testRoomID,
		Text:      "edited while offline",
		Timestamp: Timestamp{Time: since.Add(-time.Hour)},
		EditedAt:  &recentEdit,
		UpdatedAt: Timestamp{Time: since.Add(90 * time.Second)},
		User:      UserRef{ID: "u1", Username: testUserAlice},
	}, since)

	staleEdit := Timestamp{Time: since.Add(-30 * time.Minute)}
	c.processSyncedMessage(t.Context(), &Message{
		ID:        "oldStaleEdit12345",
		RoomID:    testRoomID,
		Text:      "old edit reacted while offline",
		Timestamp: Timestamp{Time: since.Add(-time.Hour)},
		EditedAt:  &staleEdit,
		UpdatedAt: Timestamp{Time: since.Add(90 * time.Second)},
		User:      UserRef{ID: "u1", Username: testUserAlice},
	}, since)

	if len(h.messages) != 3 {
		t.Fatalf("expected 3 disconnect-window OnMessage deliveries, got %d: %+v", len(h.messages), h.messages)
	}

	if len(h.edits) != 1 || h.edits[0].ID != "oldSyncEdit123456" {
		t.Fatalf("expected 1 OnEdit for oldSyncEdit123456, got %+v", h.edits)
	}
}

func TestClientLogoutSkipsRESTForTokenAndExpiredSessions(t *testing.T) {
	var logoutCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/logout" {
			logoutCalls.Add(1)
			writeJSONResponse(t, w, http.StatusOK, map[string]any{testFieldSuccess: true})

			return
		}

		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	tokenClient := newUnitClient(t, srv.URL, nil)
	tokenClient.tokenLogin = true
	tokenClient.cache.upsertUser(&User{ID: "u1", Username: testUserAlice})
	tokenClient.Logout()

	expiredClient := newUnitClient(t, srv.URL, nil)
	expiredClient.sessionExpired.Store(true)
	expiredClient.cache.upsertUser(&User{ID: "u1", Username: testUserAlice})
	expiredClient.Logout()

	// Defensive Logout on zero-value cancel must not panic.
	nilCancel := &Client{}
	nilCancel.Logout()

	time.Sleep(30 * time.Millisecond)

	if logoutCalls.Load() != 0 {
		t.Fatalf("expected 0 /api/v1/logout calls for token/expired sessions, got %d", logoutCalls.Load())
	}

	if tokenClient.UserCount() != 0 || expiredClient.UserCount() != 0 {
		t.Fatalf("expected caches purged for token (%d) and expired (%d) clients", tokenClient.UserCount(), expiredClient.UserCount())
	}
}

func TestMemberEventPopulatesTimestamp(t *testing.T) {
	h := &recordingHandler{}
	c := newUnitClient(t, "http://127.0.0.1:1", h)
	c.userID = "uMe"
	c.cache.upsertUser(&User{ID: "uBob", Username: "bob"})

	ts1 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	ts2 := time.Date(2026, 12, 28, 10, 1, 0, 0, time.UTC)
	ts3 := time.Date(2026, 12, 28, 10, 2, 0, 0, time.UTC)
	ts4 := time.Date(2026, 12, 28, 10, 3, 0, 0, time.UTC)
	ts5 := time.Date(2026, 12, 28, 10, 4, 0, 0, time.UTC)
	ts6 := time.Date(2026, 12, 28, 10, 5, 0, 0, time.UTC)
	ts7 := time.Date(2026, 12, 28, 10, 6, 0, 0, time.UTC)
	ts8 := time.Date(2026, 12, 28, 10, 7, 0, 0, time.UTC)

	c.handleSystemMessage(t.Context(), &Message{
		RoomID:    testRoomID,
		Type:      "uj",
		Timestamp: Timestamp{Time: ts1},
		User:      UserRef{ID: "uAlice", Username: testUserAlice},
	})
	c.handleSystemMessage(t.Context(), &Message{
		RoomID:    testRoomID,
		Type:      "ul",
		Timestamp: Timestamp{Time: ts2},
		User:      UserRef{ID: "uAlice", Username: testUserAlice},
	})
	c.handleSystemMessage(t.Context(), &Message{
		RoomID:    testRoomID,
		Type:      "au",
		Text:      "bob",
		Timestamp: Timestamp{Time: ts3},
		User:      UserRef{ID: "uMe", Username: "me"},
	})
	c.handleSystemMessage(t.Context(), &Message{
		RoomID:    testRoomID,
		Type:      "ru",
		Text:      "bob",
		Timestamp: Timestamp{Time: ts4},
		User:      UserRef{ID: "uMe", Username: "me"},
	})

	subRaw, err := json.Marshal(map[string]any{
		testFieldRID: "R_SUB1",
		"open":       false,
		"_updatedAt": ts5.Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}

	c.handleSubscriptionsChanged("inserted", subRaw, true)

	subFallbackRaw, err := json.Marshal(map[string]any{
		testFieldRID: "R_SUB1",
		"ts":         ts6.Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}

	c.handleSubscriptionsChanged(actionRemoved, subFallbackRaw, true)

	conn := &ddpConn{closed: make(chan struct{})}
	c.applyReconnectSubscriptions(t.Context(), conn, &SubscriptionsResponse{
		Remove: []Subscription{{RoomID: "R_REM", Timestamp: Timestamp{Time: ts7}}},
		Update: []Subscription{{RoomID: "R_ADD", Open: false, UpdatedAt: Timestamp{Time: ts8}}},
	})

	for len(c.eventCh) > 0 {
		ev := <-c.eventCh
		if ev.kind == ddpEventMember && ev.member != nil {
			c.emitMember(ev.member)
		}
	}

	h.mu.Lock()
	members := append([]*MemberEvent(nil), h.members...)
	h.mu.Unlock()

	wantTS := []time.Time{ts1, ts2, ts3, ts4, ts5, ts6, ts7, ts8}
	if len(members) != len(wantTS) {
		t.Fatalf("expected %d member events, got %d: %+v", len(wantTS), len(members), members)
	}

	for i, want := range wantTS {
		if !members[i].Timestamp.Equal(want) {
			t.Fatalf("member[%d] timestamp = %v, want %v", i, members[i].Timestamp, want)
		}
	}
}
