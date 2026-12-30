package msteamsclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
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

func TestForceSyncOnReconnectCutoffAndPollFallbackSetters(t *testing.T) {
	c := newAuditAuthClient(t, "http://127.0.0.1:1", "")

	if c.cacheClearCutoff() != defaultCacheClearCutoff {
		t.Fatalf("expected default CacheClearCutoff %v, got %v", defaultCacheClearCutoff, c.cacheClearCutoff())
	}

	const convID = "19:sync@thread.v2"

	seedMembers := func() {
		c.Users.mu.Lock()
		c.Users.channelMembers[convID] = map[string]struct{}{"8:orgid:alice": {}}
		c.Users.channelAdmins[convID] = map[string]struct{}{"8:orgid:alice": {}}
		c.Users.mu.Unlock()
	}

	c.SetPollFallback(true)

	if !c.pollFallbackEnabled() {
		t.Fatal("expected PollFallback enabled")
	}

	c.SetPollFallback(false)

	if c.pollFallbackEnabled() {
		t.Fatal("expected PollFallback disabled")
	}

	// Disabled ForceSyncOnReconnect preserves caches even past cutoff.
	seedMembers()
	c.SetForceSyncOnReconnect(false)
	c.SetCacheClearCutoff(5 * time.Minute)
	c.disconnectedAt.Store(time.Now().Add(-10 * time.Minute).UnixNano())

	if c.flushChannelMemberCacheOnReconnect() || !c.IsChannelAdmin(convID, "8:orgid:alice") {
		t.Fatal("expected disabled ForceSyncOnReconnect to preserve caches")
	}

	// Offline duration below cutoff preserves caches.
	c.SetForceSyncOnReconnect(true)
	c.disconnectedAt.Store(time.Now().Add(-time.Minute).UnixNano())

	if c.flushChannelMemberCacheOnReconnect() || !c.IsChannelAdmin(convID, "8:orgid:alice") {
		t.Fatal("expected offline duration below cutoff to preserve caches")
	}

	// Enabled ForceSyncOnReconnect past cutoff flushes channelMembers and channelAdmins.
	c.disconnectedAt.Store(time.Now().Add(-10 * time.Minute).UnixNano())

	if !c.flushChannelMemberCacheOnReconnect() {
		t.Fatal("expected reconnect cache flush when ForceSyncOnReconnect && offline >= cutoff")
	}

	if c.IsChannelAdmin(convID, "8:orgid:alice") {
		t.Fatal("expected channelAdmins cleared after reconnect flush")
	}

	c.Users.mu.RLock()
	memberCount := len(c.Users.channelMembers)
	c.Users.mu.RUnlock()

	if memberCount != 0 {
		t.Fatalf("expected channelMembers cleared after reconnect flush, got %d", memberCount)
	}
}

func TestFlattenSubstrateSearchSortsChronologically(t *testing.T) {
	raw := `{
		"EntitySets": [{
			"ResultSets": [{
				"Results": [
					{"Source": {"MessageId": "1700000002000", "ThreadId": "19:c@thread.v2", "Content": "newest", "DateTimeSent": "2026-12-28T10:02:00Z"}},
					{"Source": {"MessageId": "1700000001000-b", "ThreadId": "19:c@thread.v2", "Content": "tie-b", "DateTimeSent": "2026-12-28T10:01:00Z"}},
					{"Source": {"MessageId": "1700000001000-a", "ThreadId": "19:c@thread.v2", "Content": "tie-a", "DateTimeSent": "2026-12-28T10:01:00Z"}}
				]
			}]
		}]
	}`

	var resp substrateSearchResponse

	err := json.Unmarshal([]byte(raw), &resp)
	if err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}

	got := flattenSubstrateSearch(&resp, nil)
	if len(got) != 3 {
		t.Fatalf("expected 3 results, got %d", len(got))
	}

	wantIDs := []string{"1700000001000-a", "1700000001000-b", "1700000002000"}
	for i, want := range wantIDs {
		if got[i].ID != want {
			t.Fatalf("result[%d].ID = %q, want %q", i, got[i].ID, want)
		}
	}
}

func TestMidPaginationAuthExpiredAndGetPresencesError(t *testing.T) {
	var srvURL string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Get("page") == "2":
			w.WriteHeader(http.StatusUnauthorized)
		case strings.Contains(r.URL.Path, "/messages"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"messages": []map[string]any{
					{"id": "1700000001000", "conversationid": "19:c@thread.v2", "messagetype": "Text", "content": "p1"},
				},
				"_metadata": map[string]any{"backwardLink": srvURL + "/v1/users/ME/conversations/19:c@thread.v2/messages?page=2"},
			})
		case strings.Contains(r.URL.Path, "/conversations"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"conversations": []map[string]any{
					{"id": "19:c@thread.v2", "threadProperties": map[string]any{"topic": "Room", "threadType": "chat"}},
				},
				"_metadata": map[string]any{"backwardLink": srvURL + "/v1/users/ME/conversations?page=2"},
			})
		case strings.Contains(r.URL.Path, "/getpresence/"):
			w.WriteHeader(http.StatusBadRequest)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	srvURL = srv.URL

	// 1. Mid-pagination 401 in fetchConversations propagates ErrAuthExpired.
	c1 := newAuditAuthClient(t, srv.URL, "")

	err := c1.UpdateChannels(t.Context())
	if !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired on page-2 conversation 401, got %v", err)
	}

	// 2. Mid-pagination 401 in GetMessagesWithStatus propagates ErrAuthExpired.
	c2 := newAuditAuthClient(t, srv.URL, "")

	_, _, err = c2.GetMessagesWithStatus(t.Context(), "19:c@thread.v2", 10)
	if !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired on page-2 messages 401, got %v", err)
	}

	// 3. GetPresence / GetPresences propagates batch HTTP errors instead of returning nil.
	c3 := newAuditAuthClient(t, srv.URL, "")
	c3.authMu.Lock()
	c3.tokenState.Endpoints.Presence = srv.URL
	c3.authMu.Unlock()

	_, err = c3.GetPresence(t.Context(), "8:orgid:alice")
	if err == nil {
		t.Fatal("expected error from GetPresence on HTTP 400")
	}
}

func TestReconnectFlushClearsNonDMMembersAcrossUpdateChannels(t *testing.T) {
	const (
		groupID = "19:group@thread.v2"
		dmID    = "19:dm@thread.v2"
		peerMRI = "8:orgid:peer"
	)

	var threadCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.Contains(r.URL.Path, "/conversations"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"conversations": []map[string]any{
					{"id": groupID, "threadProperties": map[string]any{"topic": "Team Room", "threadType": "chat"}},
					{"id": dmID, "properties": map[string]any{"oneOnOne": "true"}},
				},
			})
		case strings.Contains(r.URL.Path, "/v1/threads/"):
			threadCalls.Add(1)

			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": groupID,
				"members": []map[string]any{
					{"id": "8:orgid:me", "role": "User"},
					{"id": "8:orgid:charlie", "role": "Admin", "friendlyName": "Charlie"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	c := newAuditAuthClient(t, srv.URL, "")
	c.SetForceSyncOnReconnect(true)
	c.SetCacheClearCutoff(5 * time.Minute)
	c.Users.mu.Lock()
	c.Users.conversations[groupID] = &Conversation{
		ID:      groupID,
		Type:    ConversationGroup,
		Members: []string{"8:orgid:me", "8:orgid:alice"},
	}
	c.Users.channelMembers[groupID] = map[string]struct{}{"8:orgid:me": {}, "8:orgid:alice": {}}
	c.Users.channelAdmins[groupID] = map[string]struct{}{"8:orgid:alice": {}}
	c.Users.conversations[dmID] = &Conversation{
		ID:      dmID,
		Type:    ConversationDM,
		Members: []string{"8:orgid:me", peerMRI},
	}
	c.Users.channelMembers[dmID] = map[string]struct{}{"8:orgid:me": {}, peerMRI: {}}
	c.Users.mu.Unlock()
	c.disconnectedAt.Store(time.Now().Add(-10 * time.Minute).UnixNano())

	if !c.flushChannelMemberCacheOnReconnect() {
		t.Fatal("expected reconnect cache flush")
	}

	err := c.UpdateChannels(t.Context())
	if err != nil {
		t.Fatalf("UpdateChannels failed: %v", err)
	}

	// Immutable 1:1 DM members stay preserved across reconnect flush + UpdateChannels.
	if got := c.GetDMConversationID(peerMRI); got != dmID {
		t.Fatalf("expected DM conversation %q preserved, got %q", dmID, got)
	}

	// Non-DM stale members must NOT be resurrected by preserveCachedMembersLocked.
	if got := c.GetUserChannelIDs("8:orgid:alice"); len(got) != 0 {
		t.Fatalf("expected stale member cleared from group, got channels %v", got)
	}

	// Subsequent GetChannelMembers must re-fetch /v1/threads and repopulate both members and admins.
	members, err := c.GetChannelMembers(t.Context(), groupID)
	if err != nil {
		t.Fatalf("GetChannelMembers failed: %v", err)
	}

	if threadCalls.Load() != 1 {
		t.Fatalf("expected 1 /v1/threads fetch after reconnect flush, got %d", threadCalls.Load())
	}

	if !slices.Contains(members, "8:orgid:charlie") || slices.Contains(members, "8:orgid:alice") {
		t.Fatalf("unexpected refreshed members: %v", members)
	}

	if !c.IsChannelAdmin(groupID, "8:orgid:charlie") || c.IsChannelAdmin(groupID, "8:orgid:alice") {
		t.Fatal("expected refreshed channelAdmins for charlie only")
	}
}

func TestClearDisconnectedIfCurrentWS(t *testing.T) {
	c := newAuditAuthClient(t, "http://127.0.0.1:1", "")
	currentConn := &websocket.Conn{}
	staleConn := &websocket.Conn{}

	c.wsMu.Lock()
	c.wsConn = currentConn
	c.wsMu.Unlock()

	c.disconnectedAt.Store(12345)

	if c.clearDisconnectedIfCurrentWS(staleConn) || c.disconnectedAt.Load() != 12345 {
		t.Fatal("expected stale wsConn not to clear disconnectedAt")
	}

	if !c.clearDisconnectedIfCurrentWS(currentConn) || c.disconnectedAt.Load() != 0 {
		t.Fatal("expected current wsConn to clear disconnectedAt atomically")
	}
}

func TestMidPaginationCancelSessionExpiredAndPartialPresenceErrors(t *testing.T) {
	var (
		srvURL   string
		cancelFn context.CancelFunc
		onPage2  func()
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Get("page") == "2":
			if onPage2 != nil {
				onPage2()
			}

			if cancelFn != nil {
				cancelFn()
			}

			w.WriteHeader(http.StatusInternalServerError)
		case strings.Contains(r.URL.Path, "/messages"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"messages": []map[string]any{
					{"id": "1700000001000", "conversationid": "19:c@thread.v2", "messagetype": "Text", "content": "p1"},
				},
				"_metadata": map[string]any{"backwardLink": srvURL + "/v1/users/ME/conversations/19:c@thread.v2/messages?page=2"},
			})
		case strings.Contains(r.URL.Path, "/conversations"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"conversations": []map[string]any{
					{"id": "19:c@thread.v2", "threadProperties": map[string]any{"topic": "Room", "threadType": "chat"}},
				},
				"_metadata": map[string]any{"backwardLink": srvURL + "/v1/users/ME/conversations?page=2"},
			})
		case strings.Contains(r.URL.Path, "/getpresence/"):
			w.WriteHeader(http.StatusBadRequest)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	srvURL = srv.URL

	// 1. Mid-pagination context cancellation propagates context.Canceled instead of partial results.
	c1 := newAuditAuthClient(t, srv.URL, "")
	ctx1, cancel1 := context.WithCancel(t.Context())
	cancelFn = cancel1
	onPage2 = nil

	_, _, err := c1.GetMessagesWithStatus(ctx1, "19:c@thread.v2", 10)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on page-2 cancel, got %v", err)
	}

	// 2. Concurrent sessionExpired during page-2 cancel surfaces ErrAuthExpired (not bare context.Canceled).
	c2 := newAuditAuthClient(t, srv.URL, "")
	ctx2, cancel2 := context.WithCancel(t.Context())
	cancelFn = cancel2
	onPage2 = func() {
		c2.handleSessionExpired(ErrAuthExpired)
	}

	err = c2.UpdateChannels(ctx2)
	if !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired when sessionExpired fires mid-pagination, got %v", err)
	}

	// 3. GetPresences returns partial cached entries alongside non-fatal batch error,
	//    and returns (nil, ErrAuthExpired) when no cached entries exist and session expired.
	c3 := newAuditAuthClient(t, srv.URL, "")
	c3.authMu.Lock()
	c3.tokenState.Endpoints.Presence = srv.URL
	c3.authMu.Unlock()
	c3.Users.mu.Lock()
	c3.Users.presences["8:orgid:cached"] = &Presence{
		MRI:          "8:orgid:cached",
		Availability: "Available",
		UpdatedAt:    time.Now().Unix(),
	}
	c3.Users.mu.Unlock()

	partial, err := c3.GetPresences(t.Context(), []string{"8:orgid:cached", "8:orgid:stale"})
	if err == nil || len(partial) != 1 || partial["8:orgid:cached"] == nil {
		t.Fatalf("expected partial cached result with error, got (%+v, %v)", partial, err)
	}

	c3.handleSessionExpired(ErrAuthExpired)

	res, err := c3.GetPresences(t.Context(), []string{"8:orgid:stale"})
	if res != nil || !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected (nil, ErrAuthExpired) on empty fatal GetPresences, got (%+v, %v)", res, err)
	}
}

func TestResolveUsersStopsBatchingOnFatalAuthOrCancel(t *testing.T) {
	var (
		calls    atomic.Int32
		onBatch1 func()
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "fetchShortProfile") {
			if calls.Add(1) == 1 && onBatch1 != nil {
				onBatch1()
			}

			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	mris := make([]string, profileBatchSize+10)
	for i := range mris {
		mris[i] = fmt.Sprintf("8:orgid:user-%03d", i)
	}

	// 1. Auth expiry on batch 1 stops immediately without issuing batch 2.
	c1 := newAuditAuthClient(t, srv.URL, "")
	c1.authMu.Lock()
	c1.tokenState.Endpoints.MiddleTier = srv.URL
	c1.authMu.Unlock()

	onBatch1 = func() {
		c1.handleSessionExpired(ErrAuthExpired)
	}

	_, err := c1.ResolveUsersOnce(t.Context(), mris)
	if !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired from ResolveUsersOnce, got %v", err)
	}

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected ResolveUsersOnce to stop after 1 batch on ErrAuthExpired, got %d calls", got)
	}

	// 2. Context cancellation on batch 1 stops immediately without issuing batch 2.
	calls.Store(0)

	c2 := newAuditAuthClient(t, srv.URL, "")
	c2.authMu.Lock()
	c2.tokenState.Endpoints.MiddleTier = srv.URL
	c2.authMu.Unlock()

	ctx2, cancel2 := context.WithCancel(t.Context())
	onBatch1 = cancel2

	_, err = c2.ResolveUsersOnce(ctx2, mris)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from ResolveUsersOnce, got %v", err)
	}

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected ResolveUsersOnce to stop after 1 batch on context cancel, got %d calls", got)
	}
}

func TestLeaveChannelRemovesResurrectedConversation(t *testing.T) {
	const (
		convID = "19:leave-race@thread.v2"
		myMRI  = "8:orgid:me-1"
	)

	var c *Client

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/members/") {
			// Simulate a concurrent UpdateChannels completing with pre-leave state
			// while the DELETE request is in flight.
			c.Users.mu.Lock()
			c.Users.conversations[convID] = &Conversation{ID: convID, DisplayName: "Departed"}
			c.Users.joinedChannels[convID] = struct{}{}
			c.Users.mu.Unlock()

			w.WriteHeader(http.StatusOK)

			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	c = newAuditAuthClient(t, srv.URL, "")
	c.Lock()
	c.User = &User{MRI: myMRI, DisplayName: "Me"}
	c.Unlock()
	c.Users.mu.Lock()
	c.Users.conversations[convID] = &Conversation{ID: convID, DisplayName: "Departed"}
	c.Users.joinedChannels[convID] = struct{}{}
	c.Users.mu.Unlock()

	err := c.LeaveChannel(t.Context(), convID)
	if err != nil {
		t.Fatalf("LeaveChannel failed: %v", err)
	}

	c.Users.mu.RLock()
	stillCached := c.Users.conversations[convID]
	c.Users.mu.RUnlock()

	if stillCached != nil || c.IsChannelMember(convID) {
		t.Fatalf("expected LeaveChannel to remove resurrected conversation, conv=%+v member=%v",
			stillCached, c.IsChannelMember(convID))
	}
}

func TestInstallTrouterSessionRejectsClosedSession(t *testing.T) {
	conn, _ := dialTestTrouterWS(t)
	sess := &trouterSession{
		wsConn:     conn,
		endpointID: "ep-1",
		alloc:      &trouterAllocResponse{SURL: "https://trouter.example"},
	}

	// Canceled ctx must not publish wsConn or set wsConnected.
	c1 := New(Credentials{})
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	err := c1.installTrouterSession(canceledCtx, sess)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	if c1.WsConnected() || c1.isCurrentWS(conn) {
		t.Fatal("expected canceled installTrouterSession not to publish wsConn")
	}

	// Logged-out client must not publish wsConn or set wsConnected.
	c2 := New(Credentials{})
	c2.loggedOut.Store(true)

	err = c2.installTrouterSession(t.Context(), sess)
	if err == nil {
		t.Fatal("expected error when loggedOut is set")
	}

	if c2.WsConnected() || c2.isCurrentWS(conn) {
		t.Fatal("expected logged-out installTrouterSession not to publish wsConn")
	}

	// Expired session returns ErrAuthExpired and does not publish wsConn.
	c3 := New(Credentials{})
	c3.sessionExpired.Store(true)

	err = c3.installTrouterSession(t.Context(), sess)
	if !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired, got %v", err)
	}

	if c3.WsConnected() || c3.isCurrentWS(conn) {
		t.Fatal("expected expired installTrouterSession not to publish wsConn")
	}
}

func TestRunTrouterSessionClosesRejectedWebSocket(t *testing.T) {
	// End-to-end runTrouterSession check: when Logout races during establishTrouter,
	// runTrouterSession must close the unpublished WebSocket without emitting
	// EventConnected or calling OnWsConnect.
	var (
		c4             *Client
		onWsConnCalled atomic.Bool
		wsServerClosed = make(chan struct{})
		srvURL         string
	)

	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/v4/a"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ccid":     "ccid-1",
				"connId":   "conn-1",
				"socketio": srvURL,
				"surl":     srvURL,
				"ttl":      "43200",
			})
		case strings.HasPrefix(r.URL.Path, "/socket.io/1/websocket/"):
			ws, upErr := upgrader.Upgrade(w, r, nil)
			if upErr != nil {
				return
			}

			defer func() {
				_ = ws.Close()

				close(wsServerClosed)
			}()

			for {
				_, _, rErr := ws.ReadMessage()
				if rErr != nil {
					return
				}
			}
		case strings.HasPrefix(r.URL.Path, "/socket.io/1/"):
			_, _ = w.Write([]byte("sid123:60:60:websocket"))
		case strings.Contains(r.URL.Path, "/endpoints"):
			// Simulate Logout completing right before installTrouterSession runs.
			c4.loggedOut.Store(true)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"ep-1"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	srvURL = srv.URL

	c4 = newAuditAuthClient(t, srv.URL, "")
	c4.authMu.Lock()
	c4.tokenState.Endpoints.Trouter = srv.URL
	c4.authMu.Unlock()
	c4.OnWsConnect = func() { onWsConnCalled.Store(true) }

	err := c4.runTrouterSession(t.Context(), false)
	if err == nil {
		t.Fatal("expected runTrouterSession to fail after Logout during establishTrouter")
	}

	select {
	case <-wsServerClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("expected runTrouterSession to close unpublished WebSocket when installTrouterSession rejects it")
	}

	if c4.WsConnected() || onWsConnCalled.Load() {
		t.Fatalf("expected no connect state/callback on rejected session, wsConnected=%v onWsConnect=%v",
			c4.WsConnected(), onWsConnCalled.Load())
	}

	select {
	case msg := <-c4.MessageChan:
		t.Fatalf("expected no MessageChan event on rejected session, got %+v", msg)
	default:
	}
}
