package msteamsclient

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestLoginAuthExpiredSuppressesPreLoginDisconnect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	c := New(Credentials{
		AccountType:    AccountPersonal,
		ChatServiceURL: srv.URL,
		TokenState: &TokenState{ //nolint:gosec // test fixture
			AccountType:      AccountPersonal,
			SkypeToken:       "expired-token",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          "8:live:me",
			DisplayName:      "Me",
			Endpoints: RegionEndpoints{
				ChatService: srv.URL,
			},
		},
	})
	c.DisableTrouter = true

	var disconnectCalls atomic.Int32

	c.OnWsDisconnect = func(error) {
		disconnectCalls.Add(1)
	}

	err := c.Login(t.Context())
	if !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired from Login, got %v", err)
	}

	if disconnectCalls.Load() != 0 {
		t.Fatalf("expected 0 OnWsDisconnect callbacks during failed Login, got %d", disconnectCalls.Load())
	}

	if c.Connected() {
		t.Fatal("expected Connected() == false after auth-expired Login")
	}
}

func TestLogoutPurgesAllClientCaches(t *testing.T) {
	c := newAuditAuthClient(t, "http://127.0.0.1:1", "")
	c.connected.Store(true)

	const convID = "19:purge@thread.v2"

	c.Users.mu.Lock()
	c.Users.users["8:orgid:alice"] = &User{MRI: "8:orgid:alice", DisplayName: "Alice"}
	c.Users.conversations[convID] = &Conversation{ID: convID, Type: ConversationGroup}
	c.Users.teams["team-1"] = &Team{ID: "team-1", DisplayName: "Team 1"}
	c.Users.channelMembers[convID] = map[string]struct{}{"8:orgid:alice": {}}
	c.Users.channelAdmins[convID] = map[string]struct{}{"8:orgid:alice": {}}
	c.Users.joinedChannels[convID] = struct{}{}
	c.Users.channelLastViewedAt[convID] = 1700000000000
	c.Users.presences["8:orgid:alice"] = &Presence{MRI: "8:orgid:alice", Availability: "Available"}
	c.Users.mu.Unlock()

	c.cacheParsedMessage(&ChatMessage{ID: "m1", ConversationID: convID, ContentText: "hello"})
	c.emotionCache.Add(msgCacheKey(convID, "m1"), map[string][]ReactionUser{"like": {{MRI: "8:orgid:alice"}}})
	c.emittedPosted.Add(msgCacheKey(convID, "m1"), struct{}{})
	c.sentCache.Add("c1", struct{}{})

	err := c.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	if len(c.GetUsers()) != 0 || len(c.GetChannels()) != 0 || len(c.GetTeams()) != 0 {
		t.Fatalf("expected UsersCache cleared after Logout")
	}

	if c.postCache.Len() != 0 || c.emotionCache.Len() != 0 || c.emittedPosted.Len() != 0 || c.sentCache.Len() != 0 {
		t.Fatalf("expected LRU caches purged after Logout")
	}
}

func assertConversationCachedState(t *testing.T, c *Client, convID, adminMRI string, wantPresent bool, wantLastViewed int64) {
	t.Helper()

	if c.IsChannelMember(convID) != wantPresent {
		t.Fatalf("IsChannelMember(%s) = %v, want %v", convID, !wantPresent, wantPresent)
	}

	if (c.GetChannel(convID) != nil) != wantPresent {
		t.Fatalf("GetChannel(%s) present = %v, want %v", convID, !wantPresent, wantPresent)
	}

	if c.IsChannelAdmin(convID, adminMRI) != wantPresent {
		t.Fatalf("IsChannelAdmin(%s) = %v, want %v", convID, !wantPresent, wantPresent)
	}

	if got := c.GetChannelLastViewedAt(convID); got != wantLastViewed {
		t.Fatalf("GetChannelLastViewedAt(%s) = %d, want %d", convID, got, wantLastViewed)
	}
}

func TestLeaveChannelPreRPCRemovalRollbackAndPruning(t *testing.T) {
	const convID = "19:leave-me@thread.v2"

	var (
		failDelete      atomic.Bool
		sawMemberInHTTP atomic.Bool
		c               *Client
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/members/") {
			if c.IsChannelMember(convID) {
				sawMemberInHTTP.Store(true)
			}

			if failDelete.Load() {
				w.WriteHeader(http.StatusBadRequest)

				return
			}

			w.WriteHeader(http.StatusOK)

			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	c = newAuditAuthClient(t, srv.URL, "")
	c.User = &User{MRI: "8:orgid:me", DisplayName: "Me"}

	c.Users.mu.Lock()
	c.Users.conversations[convID] = &Conversation{ID: convID, Type: ConversationGroup, Members: []string{"8:orgid:me", "8:orgid:alice"}}
	c.Users.joinedChannels[convID] = struct{}{}
	c.Users.channelMembers[convID] = map[string]struct{}{"8:orgid:me": {}, "8:orgid:alice": {}}
	c.Users.channelAdmins[convID] = map[string]struct{}{"8:orgid:me": {}}
	c.Users.channelLastViewedAt[convID] = 1700000001000
	c.Users.mu.Unlock()

	// Failed LeaveChannel must restore full conversation snapshot.
	failDelete.Store(true)

	err := c.LeaveChannel(t.Context(), convID)
	if err == nil {
		t.Fatal("expected LeaveChannel error")
	}

	if sawMemberInHTTP.Load() {
		t.Fatal("expected local membership to be cleared before HTTP DELETE")
	}

	assertConversationCachedState(t, c, convID, "8:orgid:me", true, 1700000001000)

	// Successful LeaveChannel removes conversation, members, admins, and lastViewedAt.
	failDelete.Store(false)

	err = c.LeaveChannel(t.Context(), convID)
	if err != nil {
		t.Fatalf("LeaveChannel failed: %v", err)
	}

	assertConversationCachedState(t, c, convID, "8:orgid:me", false, 0)

	// Failed LeaveChannel after concurrent Logout must not resurrect purged caches.
	c.Users.mu.Lock()
	c.Users.conversations[convID] = &Conversation{ID: convID, Type: ConversationGroup}
	c.Users.joinedChannels[convID] = struct{}{}
	c.Users.mu.Unlock()

	failDelete.Store(true)
	c.loggedOut.Store(true)

	err = c.LeaveChannel(t.Context(), convID)
	if err == nil {
		t.Fatal("expected LeaveChannel error after Logout")
	}

	assertConversationCachedState(t, c, convID, "8:orgid:me", false, 0)
}

func TestApplyMemberActivitySelfRemoveAndTeamAdminPruning(t *testing.T) {
	const (
		convID  = "19:group@thread.v2"
		otherID = "19:removed-chan@thread.tacv2"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/api/v1/teams/users/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"teams": []map[string]any{{"id": "team-kept", "displayName": "Kept", "channels": []any{}}},
				"chats": []any{},
			})

			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"conversations": []any{}})
	}))
	t.Cleanup(srv.Close)

	c := newAuditAuthClient(t, srv.URL, srv.URL)
	c.User = &User{MRI: "8:orgid:me", DisplayName: "Me"}

	c.Users.mu.Lock()
	c.Users.teams["team-old"] = &Team{ID: "team-old", DisplayName: "Old"}
	c.Users.conversations[convID] = &Conversation{ID: convID, Type: ConversationGroup, Members: []string{"8:orgid:me", "8:orgid:alice"}}
	c.Users.joinedChannels[convID] = struct{}{}
	c.Users.channelMembers[convID] = map[string]struct{}{"8:orgid:me": {}, "8:orgid:alice": {}}
	c.Users.channelAdmins[convID] = map[string]struct{}{"8:orgid:me": {}, "8:orgid:alice": {}}
	c.Users.conversations[otherID] = &Conversation{ID: otherID, Type: ConversationChannel}
	c.Users.joinedChannels[otherID] = struct{}{}
	c.Users.channelAdmins[otherID] = map[string]struct{}{"8:orgid:me": {}}
	c.Users.mu.Unlock()

	// Removing peer prunes peer from members and admins without removing the room.
	c.Users.mu.Lock()
	c.applyMemberActivityLocked(convID, []string{"8:orgid:alice"}, "8:orgid:me", false)
	c.Users.mu.Unlock()

	if c.IsChannelAdmin(convID, "8:orgid:alice") || !c.IsChannelMember(convID) {
		t.Fatal("expected peer removal to prune peer admin role while keeping room")
	}

	// Self removal prunes the entire conversation from cache.
	c.Users.mu.Lock()
	c.applyMemberActivityLocked(convID, []string{"8:orgid:me"}, "8:orgid:me", false)
	c.Users.mu.Unlock()

	if c.IsChannelMember(convID) || c.GetChannel(convID) != nil || c.IsChannelAdmin(convID, "8:orgid:me") {
		t.Fatal("expected self removal to prune entire conversation state")
	}

	// Complete UpdateChannels prunes departed teams and channelAdmins.
	err := c.UpdateChannels(t.Context())
	if err != nil {
		t.Fatalf("UpdateChannels failed: %v", err)
	}

	if c.IsChannelAdmin(otherID, "8:orgid:me") {
		t.Fatal("expected reconcileRemovedChannelsLocked to prune channelAdmins")
	}

	teams := c.GetTeams()
	if len(teams) != 1 || teams[0].ID != "team-kept" {
		t.Fatalf("expected only team-kept after complete CSA sync, got %+v", teams)
	}
}

func TestHandleTrouterConversationUpdateFiltersReadReceiptsAndDMs(t *testing.T) {
	c := newAuditAuthClient(t, "http://127.0.0.1:1", "")

	const (
		dmID    = "19:alice_me@unq.gbl.spaces"
		groupID = "19:grp@thread.v2"
	)

	c.Users.mu.Lock()
	c.Users.conversations[dmID] = &Conversation{ID: dmID, Type: ConversationDM}
	c.Users.conversations[groupID] = &Conversation{ID: groupID, Type: ConversationGroup, Topic: "Old Topic"}
	c.Users.mu.Unlock()

	// Read-receipt-only update on group chat updates LastViewedAt and emits NO EventConversationUpdate.
	c.handleTrouterConversationUpdate(json.RawMessage(`{"id":"` + groupID + `","properties":{"consumptionhorizon":"1700000001000;1700000001000;1700000001000"}}`))

	if got := c.GetChannelLastViewedAt(groupID); got != 1700000001000 {
		t.Fatalf("expected group LastViewedAt updated, got %d", got)
	}

	// Unchanged topic echo emits NO EventConversationUpdate.
	c.handleTrouterConversationUpdate(json.RawMessage(`{"id":"` + groupID + `","threadProperties":{"topic":"Old Topic"}}`))

	// 1:1 DM update updates LastViewedAt and emits NO EventConversationUpdate even with a topic field.
	c.handleTrouterConversationUpdate(json.RawMessage(`{"id":"` + dmID + `","threadProperties":{"topic":"DM"},"properties":{"consumptionhorizon":"1700000002000;1700000002000;1700000002000"}}`))

	if got := c.GetChannelLastViewedAt(dmID); got != 1700000002000 {
		t.Fatalf("expected DM LastViewedAt updated, got %d", got)
	}

	if dmConv := c.GetChannel(dmID); dmConv == nil || dmConv.Topic != "" || dmConv.DisplayName != "" {
		t.Fatalf("expected 1:1 DM Topic/DisplayName unchanged, got %+v", dmConv)
	}

	if len(c.MessageChan) != 0 {
		t.Fatalf("expected 0 EventConversationUpdate for read receipts/DMs/unchanged topics, got %d", len(c.MessageChan))
	}

	// Real group topic rename emits EventConversationUpdate.
	c.handleTrouterConversationUpdate(json.RawMessage(`{"id":"` + groupID + `","threadProperties":{"topic":"New Topic"}}`))

	if len(c.MessageChan) != 1 {
		t.Fatalf("expected 1 EventConversationUpdate on real group rename, got %d", len(c.MessageChan))
	}

	ev := <-c.MessageChan
	if ev.Type != EventConversationUpdate || ev.Channel != groupID || ev.Topic != "New Topic" {
		t.Fatalf("unexpected event: %+v", ev)
	}
}
