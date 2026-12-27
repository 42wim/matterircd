package msteamsclient

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTestAuthenticatedClient(t *testing.T, srvURL string) *Client {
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
			},
		},
	})
	c.DisableTrouter = true

	scope := c.middleTierScope()

	c.authMu.Lock()
	c.tokenState = *c.cred.TokenState
	c.scopeTokens[scope] = accessTokenEntry{ //nolint:gosec // mock token in test
		token:     "mock-mt-token",
		expiresAt: time.Now().Add(time.Hour),
	}
	c.authMu.Unlock()

	return c
}

func TestEmitPostedDeduplicatesDuplicateNewMessageAndPollOverlap(t *testing.T) {
	c := New(Credentials{AccountType: AccountWork})

	raw := &rawChatMessage{
		ID:                  "1700000000100",
		ConversationID:      "19:chan1@thread.tacv2",
		From:                "8:orgid:alice",
		IMDisplayName:       "Alice",
		MessageType:         "Text",
		Content:             "hello teams",
		OriginalArrivalTime: "1700000000100",
	}

	// Two duplicate NewMessage frames for the same (conv, id) emit only once.
	c.dispatchChatMessageEvent("NewMessage", raw)
	c.dispatchChatMessageEvent("NewMessage", raw)

	// Poll fallback emitting the same message is also suppressed.
	c.emitChatEvent(EventPosted, "", &ChatMessage{
		ID:             raw.ID,
		ConversationID: raw.ConversationID,
		FromMRI:        raw.From,
		ContentText:    raw.Content,
		CreateAt:       1700000000100,
	}, time.UnixMilli(1700000000100))

	// Same ID in a different conversation must still be emitted.
	rawOtherConv := *raw
	rawOtherConv.ConversationID = "19:chan2@thread.tacv2"
	c.dispatchChatMessageEvent("NewMessage", &rawOtherConv)

	// Edits and deletes for the original message must never be suppressed.
	rawEdited := *raw
	rawEdited.Content = "hello teams edited"
	rawEdited.Properties.EditTime = json.RawMessage(`"1700000000200"`)
	c.dispatchChatMessageEvent("MessageUpdate", &rawEdited)

	rawDeleted := *raw
	rawDeleted.Properties.DeleteTime = json.RawMessage(`"1700000000300"`)
	c.dispatchChatMessageEvent("MessageUpdate", &rawDeleted)

	var got []struct {
		typ  string
		conv string
	}

	for len(c.MessageChan) > 0 {
		m := <-c.MessageChan
		got = append(got, struct {
			typ  string
			conv string
		}{typ: m.Type, conv: m.Channel})
	}

	want := []struct {
		typ  string
		conv string
	}{
		{EventPosted, "19:chan1@thread.tacv2"},
		{EventPosted, "19:chan2@thread.tacv2"},
		{EventPostEdited, "19:chan1@thread.tacv2"},
		{EventPostDeleted, "19:chan1@thread.tacv2"},
	}

	if len(got) != len(want) {
		t.Fatalf("got %d events %+v, want %d %+v", len(got), got, len(want), want)
	}

	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestGetMessagesSinceReturnsErrorOnSecondPageFailure(t *testing.T) {
	var srvURL string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"page 2 failed"}`))

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"messages": []map[string]any{
				{
					"id":                  "1700000000500",
					"conversationid":      "19:chan@thread.tacv2",
					"from":                "8:orgid:alice",
					"messagetype":         "Text",
					"content":             "newest",
					"originalarrivaltime": "1700000000500",
				},
			},
			"_metadata": map[string]any{
				"backwardLink": srvURL + "/v1/users/ME/conversations/19%3Achan%40thread.tacv2/messages?page=2",
			},
		})
	}))
	t.Cleanup(srv.Close)

	srvURL = srv.URL

	c := newTestAuthenticatedClient(t, srv.URL)

	msgs, err := c.GetMessagesSince(t.Context(), "19:chan@thread.tacv2", 1700000000100)
	if err == nil {
		t.Fatalf("expected error on page 2 failure, got nil (msgs=%d)", len(msgs))
	}

	if msgs != nil {
		t.Fatalf("expected nil slice on page 2 failure, got %d messages", len(msgs))
	}
}

func TestGetMessagesSinceStopsAtSinceAndSortsChronologically(t *testing.T) {
	var (
		srvURL      string
		page3Called atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Query().Get("page") {
		case "":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"messages": []map[string]any{
					{
						"id":                  "1700000000500",
						"conversationid":      "19:chan@thread.tacv2",
						"from":                "8:orgid:alice",
						"messagetype":         "Text",
						"content":             "msg-3",
						"originalarrivaltime": "1700000000500",
					},
					{
						"id":                  "1700000000400",
						"conversationid":      "19:chan@thread.tacv2",
						"from":                "8:orgid:alice",
						"messagetype":         "Text",
						"content":             "msg-2",
						"originalarrivaltime": "1700000000400",
					},
				},
				"_metadata": map[string]any{
					"backwardLink": srvURL + "/v1/users/ME/conversations/19%3Achan%40thread.tacv2/messages?page=2",
				},
			})
		case "2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"messages": []map[string]any{
					{
						"id":                  "1700000000300",
						"conversationid":      "19:chan@thread.tacv2",
						"from":                "8:orgid:alice",
						"messagetype":         "Text",
						"content":             "msg-1",
						"originalarrivaltime": "1700000000300",
					},
					{
						"id":                  "1700000000200",
						"conversationid":      "19:chan@thread.tacv2",
						"from":                "8:orgid:alice",
						"messagetype":         "Text",
						"content":             "at-since",
						"originalarrivaltime": "1700000000200",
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

	c := newTestAuthenticatedClient(t, srv.URL)

	msgs, err := c.GetMessagesSince(t.Context(), "19:chan@thread.tacv2", 1700000000200)
	if err != nil {
		t.Fatalf("GetMessagesSince failed: %v", err)
	}

	if page3Called.Load() {
		t.Fatal("expected pagination to stop once page 2 reached since")
	}

	if len(msgs) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(msgs))
	}

	if msgs[0].ID != "1700000000300" || msgs[1].ID != "1700000000400" || msgs[2].ID != "1700000000500" {
		t.Fatalf("unexpected chronological order: %s, %s, %s", msgs[0].ID, msgs[1].ID, msgs[2].ID)
	}

	// No messages newer than since returns an empty non-nil slice.
	empty, err := c.GetMessagesSince(t.Context(), "19:chan@thread.tacv2", 1700000000500)
	if err != nil {
		t.Fatalf("GetMessagesSince(no new) failed: %v", err)
	}

	if empty == nil || len(empty) != 0 {
		t.Fatalf("expected empty non-nil slice, got %#v", empty)
	}
}

func TestResolveUsersReturnsErrorOnFetchShortProfileFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"bad request"}`))
	}))
	t.Cleanup(srv.Close)

	c := newTestAuthenticatedClient(t, srv.URL)
	c.CacheUser(&User{MRI: "8:orgid:cached", DisplayName: "Cached User"})

	resolved, err := c.ResolveUsers(t.Context(), []string{"8:orgid:cached", "8:orgid:missing"})
	if err == nil {
		t.Fatal("expected error from ResolveUsers when fetchShortProfile fails")
	}

	if resolved["8:orgid:cached"] == nil {
		t.Fatal("expected cached user to remain present in partial result")
	}

	if resolved["8:orgid:missing"] != nil {
		t.Fatal("did not expect unresolved user in result")
	}
}

func drainTestMessages(c *Client) []*Message {
	var out []*Message

	for len(c.MessageChan) > 0 {
		out = append(out, <-c.MessageChan)
	}

	return out
}

func TestPostAndEmotionCacheScopedByConversation(t *testing.T) {
	const (
		convDM    = "19:alice_bob@unq.gbl.spaces"
		convChat  = "19:other-chat@thread.v2"
		convPub   = "19:public@thread.tacv2"
		msgID     = "1700000000777"
		replyText = "public reply"
	)

	var (
		mu         sync.Mutex
		postedBody string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		body, _ := io.ReadAll(r.Body)

		mu.Lock()
		postedBody = string(body)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"OriginalArrivalTime": 1700000000999})
	}))
	t.Cleanup(srv.Close)

	c := newTestAuthenticatedClient(t, srv.URL)

	// Cache a DM reply with emotions under convDM.
	c.dispatchChatMessageEvent("NewMessage", &rawChatMessage{
		ID:                  msgID,
		ConversationID:      convDM + ";messageid=1700000000100",
		From:                "8:orgid:alice",
		IMDisplayName:       "Alice",
		MessageType:         "Text",
		Content:             "secret DM body",
		OriginalArrivalTime: msgID,
		Properties: rawMsgProps{
			Emotions: json.RawMessage(`[{"key":"like","users":[{"mri":"8:orgid:alice","time":1700000000780}]}]`),
		},
	})
	_ = drainTestMessages(c)

	// GetMessage in convPub must NOT return convDM's cached secret message.
	_, err := c.GetMessage(t.Context(), convPub, msgID)
	if err == nil {
		t.Fatal("expected GetMessage in convPub to miss convDM cache and return 404 error")
	}

	// SendMessageThread in a non-channel chat must NOT embed convDM's cached snippet or author.
	_, err = c.SendMessageThread(t.Context(), convChat, msgID, replyText)
	if err != nil {
		t.Fatalf("SendMessageThread failed: %v", err)
	}

	mu.Lock()
	gotBody := postedBody
	mu.Unlock()

	if strings.Contains(gotBody, "secret DM body") || strings.Contains(gotBody, "Alice") {
		t.Fatalf("SendMessageThread leaked convDM cached content into %s: %s", convChat, gotBody)
	}

	// cachedThreadRootID must be scoped by conversation.
	if got := c.cachedThreadRootID(convDM, msgID); got != "1700000000100" {
		t.Fatalf("cachedThreadRootID(convDM) = %q, want 1700000000100", got)
	}

	if got := c.cachedThreadRootID(convPub, msgID); got != msgID {
		t.Fatalf("cachedThreadRootID(convPub) = %q, want %q", got, msgID)
	}

	// MessageUpdate with the same emotion in convPub must emit EventReactionAdded
	// because convDM's emotionCache entry is separate.
	c.dispatchChatMessageEvent("MessageUpdate", &rawChatMessage{
		ID:                  msgID,
		ConversationID:      convPub,
		From:                "8:orgid:bob",
		IMDisplayName:       "Bob",
		MessageType:         "Text",
		Content:             "public body",
		OriginalArrivalTime: msgID,
		Properties: rawMsgProps{
			Emotions: json.RawMessage(`[{"key":"like","users":[{"mri":"8:orgid:alice","time":1700000000780}]}]`),
		},
	})

	evs := drainTestMessages(c)
	if len(evs) != 1 || evs[0].Type != EventReactionAdded || evs[0].Channel != convPub {
		t.Fatalf("expected 1 EventReactionAdded in convPub, got %+v", evs)
	}
}

func TestDeleteEvictsCacheAndEnrichesEvent(t *testing.T) {
	const (
		convA  = "19:chatA@thread.v2"
		convB  = "19:chatB@thread.v2"
		rootID = "1700000000100"
		msgID  = "1700000000200"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	c := newTestAuthenticatedClient(t, srv.URL)

	c.dispatchChatMessageEvent("NewMessage", &rawChatMessage{
		ID:                  msgID,
		ConversationID:      convA + ";messageid=" + rootID,
		From:                "8:orgid:alice",
		IMDisplayName:       "Alice",
		MessageType:         "Text",
		Content:             "reply text",
		OriginalArrivalTime: msgID,
		Properties: rawMsgProps{
			Emotions: json.RawMessage(`[{"key":"heart","users":[{"mri":"8:orgid:bob","time":1700000000210}]}]`),
		},
	})
	c.dispatchChatMessageEvent("NewMessage", &rawChatMessage{
		ID:                  msgID,
		ConversationID:      convB,
		From:                "8:orgid:bob",
		IMDisplayName:       "Bob",
		MessageType:         "Text",
		Content:             "other conv message",
		OriginalArrivalTime: msgID,
	})
	_ = drainTestMessages(c)

	// Incoming tombstone with empty body/author/root enriches from prevPost and evicts convA cache only.
	c.dispatchChatMessageEvent("MessageUpdate", &rawChatMessage{
		ID:             msgID,
		ConversationID: convA,
		MessageType:    "Text",
		Properties:     rawMsgProps{DeleteTime: json.RawMessage(`"1700000000300"`)},
	})

	evs := drainTestMessages(c)
	if len(evs) != 1 || evs[0].Type != EventPostDeleted || evs[0].Post == nil {
		t.Fatalf("expected 1 EventPostDeleted, got %+v", evs)
	}

	got := evs[0].Post
	if got.ContentText != "reply text" || got.FromMRI != "8:orgid:alice" || got.RootMessageID != rootID || got.CreateAt != 1700000000200 {
		t.Fatalf("deleted post not enriched: %+v", got)
	}

	keyA := msgCacheKey(convA, msgID)
	if c.postCache.Contains(keyA) || c.emotionCache.Contains(keyA) {
		t.Fatal("expected convA postCache and emotionCache to be evicted on delete")
	}

	keyB := msgCacheKey(convB, msgID)
	if !c.postCache.Contains(keyB) {
		t.Fatal("expected convB cache entry to remain intact")
	}

	// REST DeleteMessage evicts convB cache entry too.
	err := c.DeleteMessage(t.Context(), convB, msgID)
	if err != nil {
		t.Fatalf("DeleteMessage failed: %v", err)
	}

	if c.postCache.Contains(keyB) || c.emotionCache.Contains(keyB) {
		t.Fatal("expected DeleteMessage to evict convB caches")
	}
}

func TestMessageUpdateSuppressesDuplicateEditEvents(t *testing.T) {
	c := New(Credentials{AccountType: AccountWork})

	raw := &rawChatMessage{
		ID:                  "1700000000500",
		ConversationID:      "19:chan@thread.tacv2",
		From:                "8:orgid:alice",
		IMDisplayName:       "Alice",
		MessageType:         "Text",
		Content:             "v1",
		OriginalArrivalTime: "1700000000500",
	}

	c.dispatchChatMessageEvent("NewMessage", raw)
	_ = drainTestMessages(c)

	// First real edit emits EventPostEdited.
	edited := *raw
	edited.Content = "v2"
	edited.Properties.EditTime = json.RawMessage(`"1700000000600"`)
	c.dispatchChatMessageEvent("MessageUpdate", &edited)

	evs := drainTestMessages(c)
	if len(evs) != 1 || evs[0].Type != EventPostEdited {
		t.Fatalf("expected 1 EventPostEdited on first edit, got %+v", evs)
	}

	// Metadata-only / duplicate MessageUpdate with identical content & EditTime must NOT re-emit EventPostEdited.
	c.dispatchChatMessageEvent("MessageUpdate", &edited)

	if dupEvs := drainTestMessages(c); len(dupEvs) != 0 {
		t.Fatalf("expected no duplicate EventPostEdited, got %+v", dupEvs)
	}

	// Reaction update on already-edited post emits only EventReactionAdded.
	withReaction := edited
	withReaction.Properties.Emotions = json.RawMessage(`[{"key":"like","users":[{"mri":"8:orgid:bob","time":1700000000650}]}]`)
	c.dispatchChatMessageEvent("MessageUpdate", &withReaction)

	reactEvs := drainTestMessages(c)
	if len(reactEvs) != 1 || reactEvs[0].Type != EventReactionAdded {
		t.Fatalf("expected only EventReactionAdded, got %+v", reactEvs)
	}

	// Second real edit emits EventPostEdited again.
	edited2 := withReaction
	edited2.Content = "v3"
	edited2.Properties.EditTime = json.RawMessage(`"1700000000700"`)
	c.dispatchChatMessageEvent("MessageUpdate", &edited2)

	edit2Evs := drainTestMessages(c)
	if len(edit2Evs) != 1 || edit2Evs[0].Type != EventPostEdited {
		t.Fatalf("expected EventPostEdited on second edit, got %+v", edit2Evs)
	}
}

func TestParseRawChatMessageCreateAtFallsBackToRawID(t *testing.T) {
	c := New(Credentials{AccountType: AccountWork})

	msg := c.parseRawChatMessage(&rawChatMessage{
		ID:             "1700000000456",
		ConversationID: "19:chan@thread.tacv2",
		From:           "8:orgid:alice",
		MessageType:    "Text",
		Content:        "no timestamps",
	}, "")
	if msg == nil || msg.CreateAt != 1700000000456 {
		t.Fatalf("expected CreateAt=1700000000456 from raw.ID, got %+v", msg)
	}

	nonNumeric := c.parseRawChatMessage(&rawChatMessage{
		ID:             "msg-non-numeric",
		ConversationID: "19:chan@thread.tacv2",
		From:           "8:orgid:alice",
		MessageType:    "Text",
		Content:        "non numeric id",
	}, "")
	if nonNumeric == nil || nonNumeric.CreateAt != 0 {
		t.Fatalf("expected CreateAt=0 for non-numeric ID without timestamps, got %+v", nonNumeric)
	}

	var searchResp substrateSearchResponse

	err := json.Unmarshal([]byte(`{
		"EntitySets": [{
			"ResultSets": [{
				"Results": [{
					"Source": {
						"MessageId": "1700000000888",
						"ThreadId": "19:chan@thread.tacv2",
						"Content": "hit"
					}
				}]
			}]
		}]
	}`), &searchResp)
	if err != nil {
		t.Fatal(err)
	}

	hits := flattenSubstrateSearch(&searchResp, nil)
	if len(hits) != 1 || hits[0].CreateAt != 1700000000888 {
		t.Fatalf("expected substrate search CreateAt fallback to MessageID, got %+v", hits)
	}
}

func TestEditMessageEchoEmitsPostEditedAndSuppressesDuplicate(t *testing.T) {
	const (
		convID = "19:chan@thread.tacv2"
		msgID  = "1700000000500"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	c := newTestAuthenticatedClient(t, srv.URL)

	c.dispatchChatMessageEvent("NewMessage", &rawChatMessage{
		ID:                  msgID,
		ConversationID:      convID,
		From:                "8:orgid:me",
		IMDisplayName:       "Me",
		MessageType:         msgTypeRichTextHTML,
		Content:             TextToHTML("before edit"),
		OriginalArrivalTime: msgID,
	})
	_ = drainTestMessages(c)

	err := c.EditMessage(t.Context(), convID, msgID, "after edit")
	if err != nil {
		t.Fatalf("EditMessage failed: %v", err)
	}

	// Even if the server EditTime lands on the exact same millisecond as EditMessage,
	// EditMessage preserves the prior server-confirmed EditAt so the Trouter echo still emits once.
	serverEditTS := strconv.FormatInt(time.Now().UnixMilli(), 10)
	echo := &rawChatMessage{
		ID:                  msgID,
		ConversationID:      convID,
		From:                "8:orgid:me",
		IMDisplayName:       "Me",
		MessageType:         msgTypeRichTextHTML,
		Content:             TextToHTML("after edit"),
		OriginalArrivalTime: msgID,
		Properties:          rawMsgProps{EditTime: json.RawMessage(`"` + serverEditTS + `"`)},
	}

	c.dispatchChatMessageEvent("MessageUpdate", echo)

	evs := drainTestMessages(c)
	if len(evs) != 1 || evs[0].Type != EventPostEdited {
		t.Fatalf("expected 1 EventPostEdited on Trouter echo after EditMessage, got %+v", evs)
	}

	// A duplicate echo with the same server EditTime and ContentHTML is suppressed.
	c.dispatchChatMessageEvent("MessageUpdate", echo)

	if dupEvs := drainTestMessages(c); len(dupEvs) != 0 {
		t.Fatalf("expected duplicate echo after EditMessage to be suppressed, got %+v", dupEvs)
	}
}
