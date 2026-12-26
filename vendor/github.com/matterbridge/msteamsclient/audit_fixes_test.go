package msteamsclient

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func newAuditAuthClient(t *testing.T, srvURL, csaURL string) *Client {
	t.Helper()

	c := New(Credentials{
		AccountType:    AccountWork,
		ChatServiceURL: srvURL,
		TokenState: &TokenState{ //nolint:gosec // mock token in test
			AccountType:      AccountWork,
			SkypeToken:       "mock-skype-token",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          "8:orgid:me",
			DisplayName:      "Me",
			Endpoints: RegionEndpoints{
				ChatService: srvURL,
				MiddleTier:  srvURL,
				ChatsvcAgg:  csaURL,
			},
		},
	})
	c.DisableTrouter = true
	c.User = &User{MRI: "8:orgid:me", DisplayName: "Me"}

	c.authMu.Lock()
	c.tokenState = *c.cred.TokenState
	c.scopeTokens[ScopeChatsvcAgg] = accessTokenEntry{ //nolint:gosec // mock token in test
		token:     "mock-csa-token",
		expiresAt: time.Now().Add(time.Hour),
	}
	c.authMu.Unlock()

	return c
}

func TestGetMessagesSinceDoesNotStopEarlyOnEditedOldMessage(t *testing.T) {
	var (
		srvURL      string
		page3Called atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Query().Get("page") {
		case "":
			// Page 1 has an old message (CreateAt < since) modified after since (Version > since).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"messages": []map[string]any{
					{
						"id":                  "1700000000100",
						"conversationid":      "19:chan@thread.tacv2",
						"from":                "8:orgid:alice",
						"messagetype":         "Text",
						"content":             "old edited message",
						"originalarrivaltime": "1700000000100",
						"version":             "1700000000900",
					},
				},
				"_metadata": map[string]any{
					"backwardLink": srvURL + "/v1/users/ME/conversations/19%3Achan%40thread.tacv2/messages?page=2",
				},
			})
		case "2":
			// Page 2 has genuinely new messages plus an unmodified message at since.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"messages": []map[string]any{
					{
						"id":                  "1700000000600",
						"conversationid":      "19:chan@thread.tacv2",
						"from":                "8:orgid:alice",
						"messagetype":         "Text",
						"content":             "new message",
						"originalarrivaltime": "1700000000600",
						"version":             "1700000000600",
					},
					{
						"id":                  "1700000000500",
						"conversationid":      "19:chan@thread.tacv2",
						"from":                "8:orgid:alice",
						"messagetype":         "Text",
						"content":             "at since",
						"originalarrivaltime": "1700000000500",
						"version":             "1700000000500",
					},
				},
				"_metadata": map[string]any{
					"backwardLink": srvURL + "/v1/users/ME/conversations/19%3Achan%40thread.tacv2/messages?page=3",
				},
			})
		default:
			page3Called.Store(true)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)

	srvURL = srv.URL

	c := newAuditAuthClient(t, srv.URL, "")

	msgs, err := c.GetMessagesSince(t.Context(), "19:chan@thread.tacv2", 1700000000500)
	if err != nil {
		t.Fatalf("GetMessagesSince failed: %v", err)
	}

	if page3Called.Load() {
		t.Fatal("expected pagination to stop after page 2 reached unmodified since")
	}

	if len(msgs) != 1 || msgs[0].ID != "1700000000600" {
		t.Fatalf("expected only new message 1700000000600, got %+v", msgs)
	}
}

func TestEmitChatEventBackpressureDoesNotPoisonDedup(t *testing.T) {
	c := New(Credentials{AccountType: AccountWork})
	c.MessageChan = make(chan *Message, 1)

	c.MessageChan <- &Message{Type: EventConnected}

	msg := &ChatMessage{
		ID:             "1700000000999",
		ConversationID: "19:chan@thread.tacv2",
		FromMRI:        "8:orgid:alice",
		ContentText:    "retry after drain",
		CreateAt:       1700000000999,
	}

	// Dropped while MessageChan is full: must NOT poison emittedPosted.
	c.emitChatEvent(EventPosted, "", msg, time.UnixMilli(msg.CreateAt))

	if c.isPostedEmitted(msg) {
		t.Fatal("expected dropped EventPosted not to be recorded in emittedPosted")
	}

	// Drain filler event and redeliver: must succeed and now record dedup key.
	<-c.MessageChan

	c.emitChatEvent(EventPosted, "", msg, time.UnixMilli(msg.CreateAt))

	select {
	case ev := <-c.MessageChan:
		if ev.Type != EventPosted || ev.Post == nil || ev.Post.ID != msg.ID {
			t.Fatalf("unexpected redelivered event: %+v", ev)
		}
	default:
		t.Fatal("expected redelivered EventPosted after MessageChan drained")
	}

	if !c.isPostedEmitted(msg) {
		t.Fatal("expected delivered EventPosted to be recorded in emittedPosted")
	}

	// Duplicate after successful delivery must be suppressed.
	c.emitChatEvent(EventPosted, "", msg, time.UnixMilli(msg.CreateAt))

	select {
	case ev := <-c.MessageChan:
		t.Fatalf("expected duplicate EventPosted to be suppressed, got %+v", ev)
	default:
	}
}

func TestHandleMemberActivityUpdatesSelfJoinedChannels(t *testing.T) {
	c := New(Credentials{AccountType: AccountWork})
	c.User = &User{MRI: "8:orgid:me", DisplayName: "Me"}

	const convID = "19:group1@thread.v2"

	c.Users.mu.Lock()
	c.Users.conversations[convID] = &Conversation{
		ID:      convID,
		Type:    ConversationGroup,
		Members: []string{"8:orgid:alice"},
	}
	c.Users.mu.Unlock()

	// Adding another user does not mark self joined.
	c.handleMemberActivity(convID, "8:orgid:alice", "<addmember><target>8:orgid:bob</target></addmember>", true)

	if c.IsChannelMember(convID) {
		t.Fatal("expected non-self add not to mark self as joined")
	}

	// Adding self marks joinedChannels[convID].
	c.handleMemberActivity(convID, "8:orgid:alice", "<addmember><target>8:orgid:me</target></addmember>", true)

	if !c.IsChannelMember(convID) {
		t.Fatal("expected self add to mark self as joined")
	}

	// Removing another user keeps self joined.
	c.handleMemberActivity(convID, "8:orgid:alice", "<deletemember><target>8:orgid:bob</target></deletemember>", false)

	if !c.IsChannelMember(convID) {
		t.Fatal("expected non-self removal to keep self joined")
	}

	// Removing self clears joinedChannels[convID].
	c.handleMemberActivity(convID, "8:orgid:alice", "<deletemember><target>8:orgid:me</target></deletemember>", false)

	if c.IsChannelMember(convID) {
		t.Fatal("expected self removal to clear joinedChannels")
	}
}

func TestUpdateChannelsReconcilesRemovedChats(t *testing.T) {
	t.Run("complete sync removes departed chats and channels", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")

			if r.URL.Path == "/api/v1/teams/users/me" {
				_ = json.NewEncoder(w).Encode(map[string]any{"teams": []any{}, "chats": []any{}})

				return
			}

			_ = json.NewEncoder(w).Encode(map[string]any{
				"conversations": []map[string]any{
					{
						"id": "19:kept-chat@thread.v2",
						"threadProperties": map[string]any{
							"topic":      "Kept Chat",
							"threadType": "chat",
						},
					},
				},
			})
		}))
		t.Cleanup(srv.Close)

		c := newAuditAuthClient(t, srv.URL, srv.URL)

		c.Users.mu.Lock()
		c.Users.conversations["19:removed-chat@thread.v2"] = &Conversation{ID: "19:removed-chat@thread.v2", Type: ConversationGroup}
		c.Users.joinedChannels["19:removed-chat@thread.v2"] = struct{}{}
		c.Users.conversations["19:removed-chan@thread.tacv2"] = &Conversation{ID: "19:removed-chan@thread.tacv2", Type: ConversationChannel}
		c.Users.joinedChannels["19:removed-chan@thread.tacv2"] = struct{}{}
		c.Users.mu.Unlock()

		err := c.UpdateChannels(t.Context())
		if err != nil {
			t.Fatalf("UpdateChannels failed: %v", err)
		}

		if !c.IsChannelMember("19:kept-chat@thread.v2") {
			t.Fatal("expected kept chat to remain joined")
		}

		if c.IsChannelMember("19:removed-chat@thread.v2") || c.GetChannel("19:removed-chat@thread.v2") != nil {
			t.Fatal("expected removed chat to be reconciled out of cache")
		}

		if c.IsChannelMember("19:removed-chan@thread.tacv2") || c.GetChannel("19:removed-chan@thread.tacv2") != nil {
			t.Fatal("expected removed channel to be reconciled when CSA sync completed")
		}
	})

	t.Run("failed CSA sync preserves cached Teams channels while reconciling chats", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/teams/users/me" {
				w.WriteHeader(http.StatusBadRequest)

				return
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"conversations": []any{}})
		}))
		t.Cleanup(srv.Close)

		c := newAuditAuthClient(t, srv.URL, srv.URL)

		c.Users.mu.Lock()
		c.Users.conversations["19:removed-chat@thread.v2"] = &Conversation{ID: "19:removed-chat@thread.v2", Type: ConversationGroup}
		c.Users.joinedChannels["19:removed-chat@thread.v2"] = struct{}{}
		c.Users.conversations["19:csa-chan@thread.tacv2"] = &Conversation{ID: "19:csa-chan@thread.tacv2", Type: ConversationChannel}
		c.Users.joinedChannels["19:csa-chan@thread.tacv2"] = struct{}{}
		c.Users.mu.Unlock()

		err := c.UpdateChannels(t.Context())
		if err != nil {
			t.Fatalf("UpdateChannels failed: %v", err)
		}

		if c.IsChannelMember("19:removed-chat@thread.v2") {
			t.Fatal("expected departed chat to be reconciled")
		}

		if !c.IsChannelMember("19:csa-chan@thread.tacv2") || c.GetChannel("19:csa-chan@thread.tacv2") == nil {
			t.Fatal("expected Teams channel to be preserved when CSA sync failed")
		}
	})
}

func TestUpdateChannelsPartialPaginationPreservesCachedChats(t *testing.T) {
	var srvURL string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"conversations": []map[string]any{
				{
					"id": "19:page1@thread.v2",
					"threadProperties": map[string]any{
						"topic":      "Page 1",
						"threadType": "chat",
					},
				},
			},
			"_metadata": map[string]any{
				"backwardLink": srvURL + "/v1/users/ME/conversations?page=2",
			},
		})
	}))
	t.Cleanup(srv.Close)

	srvURL = srv.URL

	c := newAuditAuthClient(t, srv.URL, "")

	c.Users.mu.Lock()
	c.Users.conversations["19:page2-cached@thread.v2"] = &Conversation{ID: "19:page2-cached@thread.v2", Type: ConversationGroup}
	c.Users.joinedChannels["19:page2-cached@thread.v2"] = struct{}{}
	c.Users.mu.Unlock()

	err := c.UpdateChannels(t.Context())
	if err != nil {
		t.Fatalf("UpdateChannels failed: %v", err)
	}

	if !c.IsChannelMember("19:page2-cached@thread.v2") {
		t.Fatal("expected partial pagination not to evict cached chats")
	}
}
