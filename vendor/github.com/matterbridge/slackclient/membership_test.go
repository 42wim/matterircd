package slackclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/slack-go/slack"
)

func newMockMembershipSlackClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c := New(Credentials{Token: "xoxp-test"}) //nolint:gosec // test token
	c.sc = slack.New("xoxp-test", slack.OptionAPIURL(srv.URL+"/"))

	return c
}

func mockConversationsInfoHandler(infoCalls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/conversations.info" {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		infoCalls.Add(1)

		_ = r.ParseForm()
		chID := r.FormValue("channel")

		w.Header().Set("Content-Type", "application/json")

		switch chID {
		case "C_JOINED":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"channel": map[string]any{
					"id":         "C_JOINED",
					"name":       "general",
					"is_channel": true,
					"is_member":  true,
				},
			})
		case "D_OPEN":
			// Slack frequently omits/sets is_member: false on open 1:1 IMs.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"channel": map[string]any{
					"id":        "D_OPEN",
					"is_im":     true,
					"is_open":   true,
					"is_member": false,
					"user":      "U_ALICE",
				},
			})
		case "C_MISSING":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":    false,
				"error": "channel_not_found",
			})
		case "C_ERR500":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func TestIsChannelMemberPureCacheAndGetConversationInfoCaching(t *testing.T) {
	var infoCalls atomic.Int32

	c := newMockMembershipSlackClient(t, mockConversationsInfoHandler(&infoCalls))

	// IsChannelMember must never perform network I/O on a cache miss.
	if c.IsChannelMember("C_JOINED") {
		t.Fatal("expected uncached C_JOINED to return false from IsChannelMember")
	}

	if infoCalls.Load() != 0 {
		t.Fatalf("IsChannelMember must not call conversations.info, got %d calls", infoCalls.Load())
	}

	// GetConversationInfo caches regular channels so subsequent IsChannelMember is O(1).
	ch, err := c.GetConversationInfo(t.Context(), "C_JOINED")
	if err != nil || ch == nil {
		t.Fatalf("GetConversationInfo(C_JOINED) failed: %v", err)
	}

	if !c.HasChannelMembership("C_JOINED") || !c.IsChannelMember("C_JOINED") {
		t.Fatal("expected GetConversationInfo(C_JOINED) to populate joinedChannels=true")
	}

	// GetConversationInfo caches open 1:1 IMs via isActiveConversation (even when is_member=false).
	dm, err := c.GetConversationInfo(t.Context(), "D_OPEN")
	if err != nil || dm == nil {
		t.Fatalf("GetConversationInfo(D_OPEN) failed: %v", err)
	}

	if !c.IsChannelMember("D_OPEN") {
		t.Fatal("expected open IM D_OPEN to report IsChannelMember=true immediately after GetConversationInfo")
	}

	if infoCalls.Load() != 2 {
		t.Fatalf("expected 2 conversations.info calls, got %d", infoCalls.Load())
	}
}

func TestGetConversationInfoNegativeCachesChannelNotFoundOnly(t *testing.T) {
	var infoCalls atomic.Int32

	c := newMockMembershipSlackClient(t, mockConversationsInfoHandler(&infoCalls))

	// channel_not_found is negative-cached in joinedChannels.
	_, err := c.GetConversationInfo(t.Context(), "C_MISSING")
	if err == nil {
		t.Fatal("expected error for C_MISSING")
	}

	if !c.HasChannelMembership("C_MISSING") || c.IsChannelMember("C_MISSING") {
		t.Fatal("expected channel_not_found to negative-cache joinedChannels[C_MISSING]=false")
	}

	// Transient HTTP errors and canceled contexts do NOT negative-cache membership.
	_, err = c.GetConversationInfo(t.Context(), "C_ERR500")
	if err == nil {
		t.Fatal("expected error for C_ERR500")
	}

	if c.HasChannelMembership("C_ERR500") {
		t.Fatal("transient 500 error must not negative-cache membership")
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err = c.GetConversationInfo(canceledCtx, "C_CANCELED")
	if err == nil {
		t.Fatal("expected error on canceled context")
	}

	if c.HasChannelMembership("C_CANCELED") {
		t.Fatal("canceled context must not negative-cache membership")
	}

	if infoCalls.Load() != 2 {
		t.Fatalf("expected 2 conversations.info calls, got %d", infoCalls.Load())
	}
}

func mockOpenDMHandler(openCalls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/conversations.open" {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		openCalls.Add(1)

		_ = r.ParseForm()
		users := r.FormValue("users")

		chID := "D_NEW"
		if users == "U_BOB" {
			chID = "D_EXISTING"
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":      true,
			"channel": map[string]any{"id": chID},
		})
	}
}

func TestOpenDMChannelAndSetDMChannelOpenPreserveMetadata(t *testing.T) {
	var openCalls atomic.Int32

	c := newMockMembershipSlackClient(t, mockOpenDMHandler(&openCalls))

	// Pre-seed a closed DM (still present in dmChannels) with Latest metadata.
	c.cacheChannel(slack.Channel{
		GroupConversation: slack.GroupConversation{
			Conversation: slack.Conversation{
				ID:     "D_EXISTING",
				IsIM:   true,
				IsOpen: false,
				User:   "U_BOB",
				Latest: &slack.Message{Msg: slack.Msg{Timestamp: "1700000000.000100"}},
			},
		},
	})

	if c.IsChannelMember("D_EXISTING") {
		t.Fatal("closed DM should start with IsChannelMember=false")
	}

	// OpenDMChannel must reopen a previously closed DM even when dmChannels[U_BOB] is cached.
	reopenedID, err := c.OpenDMChannel(t.Context(), "U_BOB")
	if err != nil {
		t.Fatalf("OpenDMChannel(U_BOB) failed: %v", err)
	}

	if reopenedID != "D_EXISTING" || openCalls.Load() != 1 {
		t.Fatalf("expected OpenDMChannel(U_BOB) to reopen D_EXISTING via API, got id=%q calls=%d", reopenedID, openCalls.Load())
	}

	if !c.IsChannelMember("D_EXISTING") {
		t.Fatal("OpenDMChannel should mark reopened D_EXISTING as joined")
	}

	// Second call hits the active fast path without calling conversations.open again.
	reopenedID, err = c.OpenDMChannel(t.Context(), "U_BOB")
	if err != nil || reopenedID != "D_EXISTING" || openCalls.Load() != 1 {
		t.Fatalf("expected cached active DM fast path, got id=%q calls=%d err=%v", reopenedID, openCalls.Load(), err)
	}

	c.RLock()
	existing := c.channelData["D_EXISTING"]
	c.RUnlock()

	if existing.Latest == nil || existing.Latest.Timestamp != "1700000000.000100" {
		t.Fatalf("OpenDMChannel clobbered existing Latest metadata: %+v", existing.Latest)
	}

	chID, err := c.OpenDMChannel(t.Context(), "U_ALICE")
	if err != nil {
		t.Fatalf("OpenDMChannel(U_ALICE) failed: %v", err)
	}

	if chID != "D_NEW" {
		t.Fatalf("OpenDMChannel = %q, want D_NEW", chID)
	}

	if !c.HasChannelMembership("D_NEW") || !c.IsChannelMember("D_NEW") {
		t.Fatal("OpenDMChannel must mark newly opened DM as joined")
	}
}

func TestSetChannelJoinedIMOpenAndNormalization(t *testing.T) {
	c := New(Credentials{})

	c.SetDMChannelOpen(" d_lower ", "U_LOW")

	if !c.HasChannelMembership("d_lower") || !c.IsChannelMember(" d_lower ") {
		t.Fatal("expected normalized lookup for lowercase/whitespace DM ID")
	}

	// SetChannelJoined(false) on a 1:1 IM must also clear channelData.IsOpen.
	c.SetChannelJoined(" d_lower ", false)

	if c.IsChannelMember("D_LOWER") {
		t.Fatal("expected IsChannelMember=false after SetChannelJoined(false)")
	}

	c.RLock()
	closedDM := c.channelData["D_LOWER"]
	c.RUnlock()

	if closedDM.IsOpen {
		t.Fatal("SetChannelJoined(false) must set IsOpen=false on cached 1:1 IM")
	}
}
