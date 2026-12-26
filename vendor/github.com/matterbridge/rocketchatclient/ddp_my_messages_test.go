package rocketchatclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"
)

type myMessagesRecordingHandler struct {
	mu       sync.Mutex
	messages []*Message
	edits    []*Message
	members  []*MemberEvent
}

func (h *myMessagesRecordingHandler) Ready() {}

func (h *myMessagesRecordingHandler) OnMessage(msg *Message) {
	h.mu.Lock()
	h.messages = append(h.messages, msg)
	h.mu.Unlock()
}

func (h *myMessagesRecordingHandler) OnEdit(msg *Message) {
	h.mu.Lock()
	h.edits = append(h.edits, msg)
	h.mu.Unlock()
}

func (h *myMessagesRecordingHandler) OnDelete(_, _ string) {}

func (h *myMessagesRecordingHandler) OnReaction(_ *ReactionEvent) {}

func (h *myMessagesRecordingHandler) OnRoomChange(_ *Room) {}

func (h *myMessagesRecordingHandler) OnPresence(_, _ string) {}

func (h *myMessagesRecordingHandler) OnMember(ev *MemberEvent) {
	h.mu.Lock()
	h.members = append(h.members, ev)
	h.mu.Unlock()
}

func newMyMessagesTestClient(t *testing.T, h Handler) *Client {
	t.Helper()

	cache, err := newStateCache(64, 64, 64)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	rootLogger, rootAPILogger := newLoggers()

	return &Client{
		handler:         h,
		ctx:             ctx,
		cancel:          cancel,
		userID:          "uMe",
		rootLogger:      rootLogger,
		logger:          rootLogger.WithField("prefix", "rocketchatclient"),
		rootAPILogger:   rootAPILogger,
		apiLogger:       rootAPILogger.WithField("prefix", "rocketchatclient: API"),
		cache:           cache,
		roomDeleteSubs:  make(map[string]string),
		roomTypingSubs:  make(map[string]string),
		roomSubInFlight: make(map[string]struct{}),
	}
}

func mustMarshalRaw(t *testing.T, v any) json.RawMessage {
	t.Helper()

	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return data
}

func TestHandleStreamRoomMessageFiltersUnjoinedRooms(t *testing.T) {
	h := &myMessagesRecordingHandler{}
	c := newMyMessagesTestClient(t, h)

	const (
		joinedRoomID    = "JOINED12345678901"
		unjoinedRoomID  = "UNJOIN12345678901"
		racedRoomID     = "RACED123456789012"
		explicitRoomID  = "EXPLIC12345678901"
		editedTimestamp = "2026-12-25T06:13:01Z"
	)

	c.cache.upsertSubscription(&Subscription{
		RoomID: joinedRoomID,
		Name:   "general",
		Type:   RoomTypeChannel,
		Open:   true,
	})

	// 1. Explicit roomParticipant: false on __my_messages__ must drop messages, edits, and system messages,
	// including when a stale subscription is still cached locally.
	c.handleStreamRoomMessage(t.Context(), &ddpFields{
		EventName: myMessagesEvent,
		Args: []json.RawMessage{
			mustMarshalRaw(t, map[string]any{
				"_id": "unjoinedMsg123456",
				"rid": unjoinedRoomID,
				"msg": "public channel chatter",
				"u":   map[string]any{"_id": "uBob", "username": "bob"},
			}),
			mustMarshalRaw(t, map[string]any{
				"roomType":        "c",
				"roomParticipant": false,
				"roomName":        "Open-Source-AI-club",
			}),
		},
	}, true)

	c.handleStreamRoomMessage(t.Context(), &ddpFields{
		EventName: myMessagesEvent,
		Args: []json.RawMessage{
			mustMarshalRaw(t, map[string]any{
				"_id": "staleSubMsg123456",
				"rid": joinedRoomID,
				"msg": "left from another client before subscriptions-changed",
				"u":   map[string]any{"_id": "uBob", "username": "bob"},
			}),
			mustMarshalRaw(t, map[string]any{
				"roomType":        "c",
				"roomParticipant": false,
			}),
		},
	}, true)

	c.handleStreamRoomMessage(t.Context(), &ddpFields{
		EventName: myMessagesEvent,
		Args: []json.RawMessage{
			mustMarshalRaw(t, map[string]any{
				"_id":      "unjoinedEdit12345",
				"rid":      unjoinedRoomID,
				"msg":      "edited public chatter",
				"editedAt": editedTimestamp,
				"u":        map[string]any{"_id": "uBob", "username": "bob"},
			}),
			mustMarshalRaw(t, map[string]any{
				"roomType":        "c",
				"roomParticipant": false,
			}),
		},
	}, true)

	c.handleStreamRoomMessage(t.Context(), &ddpFields{
		EventName: myMessagesEvent,
		Args: []json.RawMessage{
			mustMarshalRaw(t, map[string]any{
				"_id": "unjoinedJoin12345",
				"rid": unjoinedRoomID,
				"t":   "uj",
				"u":   map[string]any{"_id": "uBob", "username": "bob"},
			}),
			mustMarshalRaw(t, map[string]any{
				"roomType":        "c",
				"roomParticipant": false,
			}),
		},
	}, true)

	// 2. Missing, partial, null, or malformed args[1] on __my_messages__ must fall back to the subscription cache.
	c.handleStreamRoomMessage(t.Context(), &ddpFields{
		EventName: myMessagesEvent,
		Args: []json.RawMessage{
			mustMarshalRaw(t, map[string]any{
				"_id": "unjoinedNoMeta123",
				"rid": unjoinedRoomID,
				"msg": "unsubscribed without metadata",
				"u":   map[string]any{"_id": "uBob", "username": "bob"},
			}),
		},
	}, true)

	c.handleStreamRoomMessage(t.Context(), &ddpFields{
		EventName: myMessagesEvent,
		Args: []json.RawMessage{
			mustMarshalRaw(t, map[string]any{
				"_id": "unjoinedPartial12",
				"rid": unjoinedRoomID,
				"msg": "unsubscribed without roomParticipant key",
				"u":   map[string]any{"_id": "uBob", "username": "bob"},
			}),
			mustMarshalRaw(t, map[string]any{
				"roomType": "c",
			}),
		},
	}, true)

	for _, tc := range []struct {
		id   string
		meta json.RawMessage
	}{
		{id: "unjoinedNullMeta1", meta: json.RawMessage(`null`)},
		{id: "unjoinedBadMeta12", meta: json.RawMessage(`{invalid`)},
		{id: "unjoinedStrMeta12", meta: json.RawMessage(`{"roomParticipant":"yes"}`)},
	} {
		c.handleStreamRoomMessage(t.Context(), &ddpFields{
			EventName: myMessagesEvent,
			Args: []json.RawMessage{
				mustMarshalRaw(t, map[string]any{
					"_id": tc.id,
					"rid": unjoinedRoomID,
					"msg": "unsubscribed with malformed metadata",
					"u":   map[string]any{"_id": "uBob", "username": "bob"},
				}),
				tc.meta,
			},
		}, true)
	}

	// 3. Messages missing rid must be dropped even with roomParticipant: true or explicit eventName.
	c.handleStreamRoomMessage(t.Context(), &ddpFields{
		EventName: myMessagesEvent,
		Args: []json.RawMessage{
			mustMarshalRaw(t, map[string]any{
				"_id": "emptyRIDMyMsg1234",
				"msg": "missing room id with roomParticipant true",
				"u":   map[string]any{"_id": "uBob", "username": "bob"},
			}),
			mustMarshalRaw(t, map[string]any{
				"roomParticipant": true,
			}),
		},
	}, true)

	c.handleStreamRoomMessage(t.Context(), &ddpFields{
		EventName: explicitRoomID,
		Args: []json.RawMessage{
			mustMarshalRaw(t, map[string]any{
				"_id": "emptyRIDExplicit1",
				"msg": "missing room id on explicit stream",
				"u":   map[string]any{"_id": "uBob", "username": "bob"},
			}),
		},
	}, true)

	for _, droppedID := range []string{
		"unjoinedMsg123456",
		"staleSubMsg123456",
		"unjoinedNoMeta123",
		"unjoinedNullMeta1",
		"unjoinedBadMeta12",
		"unjoinedStrMeta12",
		"emptyRIDMyMsg1234",
		"emptyRIDExplicit1",
	} {
		if _, cached := c.CachedMessage(droppedID); cached {
			t.Fatalf("dropped message %s should not be cached", droppedID)
		}
	}

	if c.lastSync.Load() != 0 {
		t.Fatalf("dropped messages must not advance lastSync, got %d", c.lastSync.Load())
	}

	// 4. Subscribed room without args[1] or with null/malformed args[1] must still be delivered.
	c.handleStreamRoomMessage(t.Context(), &ddpFields{
		EventName: myMessagesEvent,
		Args: []json.RawMessage{
			mustMarshalRaw(t, map[string]any{
				"_id": "joinedMsg12345678",
				"rid": joinedRoomID,
				"msg": "hello joined room",
				"u":   map[string]any{"_id": "uAlice", "username": "alice"},
			}),
		},
	}, true)

	for _, tc := range []struct {
		id   string
		meta json.RawMessage
	}{
		{id: "joinedNullMeta123", meta: json.RawMessage(`null`)},
		{id: "joinedBadMeta1234", meta: json.RawMessage(`{invalid`)},
		{id: "joinedStrMeta1234", meta: json.RawMessage(`{"roomParticipant":"yes"}`)},
	} {
		c.handleStreamRoomMessage(t.Context(), &ddpFields{
			EventName: myMessagesEvent,
			Args: []json.RawMessage{
				mustMarshalRaw(t, map[string]any{
					"_id": tc.id,
					"rid": joinedRoomID,
					"msg": "joined room with malformed metadata",
					"u":   map[string]any{"_id": "uAlice", "username": "alice"},
				}),
				tc.meta,
			},
		}, true)
	}

	// 5. Explicit roomParticipant: true must be delivered even before subscriptions-changed arrives.
	c.handleStreamRoomMessage(t.Context(), &ddpFields{
		EventName: myMessagesEvent,
		Args: []json.RawMessage{
			mustMarshalRaw(t, map[string]any{
				"_id": "racedRoomMsg12345",
				"rid": racedRoomID,
				"msg": "new DM arrived before subscriptions-changed",
				"u":   map[string]any{"_id": "uAlice", "username": "alice"},
			}),
			mustMarshalRaw(t, map[string]any{
				"roomType":        "d",
				"roomParticipant": true,
			}),
		},
	}, true)

	// 6. Explicit per-room stream-room-messages eventName bypasses __my_messages__ filtering.
	c.handleStreamRoomMessage(t.Context(), &ddpFields{
		EventName: explicitRoomID,
		Args: []json.RawMessage{
			mustMarshalRaw(t, map[string]any{
				"_id": "explicitRoomMsg12",
				"rid": explicitRoomID,
				"msg": "explicit room stream message",
				"u":   map[string]any{"_id": "uAlice", "username": "alice"},
			}),
		},
	}, true)

	h.mu.Lock()
	defer h.mu.Unlock()

	if len(h.edits) != 0 {
		t.Fatalf("expected 0 edits, got %d", len(h.edits))
	}

	if len(h.members) != 0 {
		t.Fatalf("expected 0 member events from unjoined room, got %d", len(h.members))
	}

	gotIDs := make([]string, 0, len(h.messages))
	for _, m := range h.messages {
		gotIDs = append(gotIDs, m.ID)
	}

	wantIDs := []string{
		"joinedMsg12345678",
		"joinedNullMeta123",
		"joinedBadMeta1234",
		"joinedStrMeta1234",
		"racedRoomMsg12345",
		"explicitRoomMsg12",
	}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("delivered messages = %v, want %v", gotIDs, wantIDs)
	}
}

func TestHandleStreamRoomMessageDoesNotSubscribeUnjoinedRoom(t *testing.T) {
	h := &myMessagesRecordingHandler{}
	c := newMyMessagesTestClient(t, h)

	conn := newDDPConn(nil)
	c.setActiveConn(conn)
	t.Cleanup(conn.close)

	const unjoinedRoomID = "UNJOIN98765432101"

	c.handleStreamRoomMessage(t.Context(), &ddpFields{
		EventName: myMessagesEvent,
		Args: []json.RawMessage{
			mustMarshalRaw(t, map[string]any{
				"_id": "unjoinedSubCheck1",
				"rid": unjoinedRoomID,
				"msg": "should not trigger SubscribeRoom",
				"u":   map[string]any{"_id": "uBob", "username": "bob"},
			}),
			mustMarshalRaw(t, map[string]any{
				"roomType":        "c",
				"roomParticipant": false,
			}),
		},
	}, true)

	c.wg.Wait()

	select {
	case frame := <-conn.writeCh:
		t.Fatalf("expected no DDP subscribe frame for unjoined room, got %s", string(frame))
	default:
	}
}

func TestHandleStreamRoomMessageDeferredDuringReconnectSync(t *testing.T) {
	h := &myMessagesRecordingHandler{}
	c := newMyMessagesTestClient(t, h)

	const (
		keptRoomID    = "KEPT1234567890123"
		removedRoomID = "REMOV123456789012"
		joinedRoomID  = "NEWLY123456789012"
	)

	c.cache.upsertSubscription(&Subscription{RoomID: keptRoomID, Name: "kept", Type: RoomTypeChannel, Open: true})
	c.cache.upsertSubscription(&Subscription{RoomID: removedRoomID, Name: "removed", Type: RoomTypeChannel, Open: true})

	consumerReady := true
	syncBuffering := false

	var deferred []ddpEvent

	c.handleLoopEvent(t.Context(), &ddpEvent{kind: ddpEventSyncStart}, &consumerReady, &syncBuffering, &deferred)

	// Buffer __my_messages__ frames without roomParticipant while reconnect sync is in flight.
	for _, tc := range []struct {
		id     string
		roomID string
		text   string
	}{
		{id: "keptSyncMsg123456", roomID: keptRoomID, text: "still joined"},
		{id: "removedSyncMsg123", roomID: removedRoomID, text: "left during disconnect"},
		{id: "joinedSyncMsg1234", roomID: joinedRoomID, text: "joined during disconnect"},
	} {
		c.handleLoopEvent(t.Context(), &ddpEvent{
			kind:       ddpEventChanged,
			collection: streamRoomMessages,
			fields: &ddpFields{
				EventName: myMessagesEvent,
				Args: []json.RawMessage{
					mustMarshalRaw(t, map[string]any{
						"_id": tc.id,
						"rid": tc.roomID,
						"msg": tc.text,
						"u":   map[string]any{"_id": "uAlice", "username": "alice"},
					}),
				},
			},
		}, &consumerReady, &syncBuffering, &deferred)
	}

	// Simulate applyReconnectSubscriptions updating subscription state before ddpEventSyncEnd.
	c.cache.removeSubscription(removedRoomID)
	c.cache.upsertSubscription(&Subscription{RoomID: joinedRoomID, Name: "newly-joined", Type: RoomTypeChannel, Open: true})

	c.handleLoopEvent(t.Context(), &ddpEvent{kind: ddpEventSyncEnd}, &consumerReady, &syncBuffering, &deferred)

	h.mu.Lock()
	defer h.mu.Unlock()

	gotIDs := make([]string, 0, len(h.messages))
	for _, m := range h.messages {
		gotIDs = append(gotIDs, m.ID)
	}

	wantIDs := []string{"keptSyncMsg123456", "joinedSyncMsg1234"}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("flushed deferred messages = %v, want %v", gotIDs, wantIDs)
	}
}

func TestCreateDMSeedsSubscriptionCacheWithoutClobberingExisting(t *testing.T) {
	const (
		newDMID      = "NEWDM123456789012"
		existingDMID = "OLDDM123456789012"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/im.create" {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		var req struct {
			Username string `json:"username"`
		}

		_ = json.NewDecoder(r.Body).Decode(&req)

		room := map[string]any{
			"_id":       newDMID,
			"t":         "d",
			"uids":      []string{"uMe", "uPeer"},
			"usernames": []string{"me", req.Username},
		}
		if req.Username == "bob" {
			room["_id"] = existingDMID
			room["name"] = req.Username
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"room":    room,
		})
	}))
	t.Cleanup(srv.Close)

	c := newMyMessagesTestClient(t, &myMessagesRecordingHandler{})
	c.httpURL = srv.URL
	c.httpClient = srv.Client()
	c.authToken = "tok"

	seenAt := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	c.cache.upsertSubscription(&Subscription{
		RoomID:   existingDMID,
		Name:     "bob",
		Type:     RoomTypeDirect,
		Open:     true,
		LastSeen: Timestamp{Time: seenAt},
	})

	_, err := c.CreateDM(t.Context(), "alice")
	if err != nil {
		t.Fatal(err)
	}

	newSub, ok := c.Subscription(newDMID)
	if !ok {
		t.Fatal("CreateDM should seed subscription cache for newly created DM")
	}

	if newSub.Name != "alice" {
		t.Fatalf("seeded DM subscription Name = %q, want %q", newSub.Name, "alice")
	}

	_, err = c.CreateDM(t.Context(), "bob")
	if err != nil {
		t.Fatal(err)
	}

	sub, ok := c.Subscription(existingDMID)
	if !ok {
		t.Fatal("existing DM subscription should remain cached")
	}

	if !sub.LastSeen.Time.Equal(seenAt) {
		t.Fatalf("existing DM LastSeen clobbered: got %v, want %v", sub.LastSeen.Time, seenAt)
	}
}
