package msteamsclient

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
