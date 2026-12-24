package slack

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/slackclient"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
)

func TestSlackMembershipLifecycleEventsAndLazyPostCache(t *testing.T) {
	var infoCalls atomic.Int32

	startMockSlackServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		_ = r.ParseForm()

		switch r.URL.Path {
		case "/conversations.info":
			infoCalls.Add(1)

			chID := r.FormValue("channel")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"channel": map[string]any{
					"id":         chID,
					"name":       "newly-joined",
					"is_channel": true,
					"is_member":  true,
				},
			})
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})

	sc := slackclient.New(slackclient.Credentials{Token: "mock-token"}) //nolint:gosec // mock token in test
	sc.LazyPublicChannels = true

	err := sc.Login()
	if err != nil {
		t.Fatalf("slackclient Login failed: %v", err)
	}

	t.Cleanup(func() {
		_ = sc.Logout()
	})

	selfID := sc.UserID()
	sc.UpdateUser(slack.User{ID: selfID, Name: "me"})
	sc.UpdateUser(slack.User{ID: "U_ALICE", Name: "alice"})

	cfg := loadTestSlackConfig(t, "")
	evCh := make(chan *bridge.Event, 16)

	s, err := newTestSlackBridge(cfg, sc, evCh)
	if err != nil {
		t.Fatalf("newTestSlackBridge: %v", err)
	}

	// 1. MemberJoinedChannel / MemberLeftChannel updates joinedChannels only for self.
	s.handleSlackEvent(t.Context(), slack.RTMEvent{
		Data: &slack.MemberJoinedChannelEvent{Channel: "C_SELF", User: "U_ALICE"},
	})
	assert.False(t, s.IsChannelMember("C_SELF"))

	s.handleSlackEvent(t.Context(), slack.RTMEvent{
		Data: &slack.MemberJoinedChannelEvent{Channel: "C_SELF", User: selfID},
	})
	assert.True(t, s.IsChannelMember("C_SELF"))

	s.handleSlackEvent(t.Context(), slack.RTMEvent{
		Data: &slack.MemberLeftChannelEvent{Channel: "C_SELF", User: "U_ALICE"},
	})
	assert.True(t, s.IsChannelMember("C_SELF"))

	s.handleSlackEvent(t.Context(), slack.RTMEvent{
		Data: &slack.MemberLeftChannelEvent{Channel: "C_SELF", User: selfID},
	})
	assert.False(t, s.IsChannelMember("C_SELF"))

	// 2. IMCreated, IMOpen, IMClose, and GroupOpen keep joinedChannels aligned without corrupting DM peers.
	sc.SetDMChannelOpen("D_SELF_NOTE", selfID)

	s.handleSlackEvent(t.Context(), slack.RTMEvent{
		Data: &slack.IMCreatedEvent{User: "U_ALICE", Channel: slack.ChannelCreatedInfo{ID: "D_CREATED"}},
	})
	assert.True(t, s.IsChannelMember("D_CREATED"))

	s.handleSlackEvent(t.Context(), slack.RTMEvent{
		Data: &slack.IMCloseEvent{Channel: "D_CREATED", User: selfID},
	})
	assert.False(t, s.IsChannelMember("D_CREATED"))

	// im_open.user is self (the opening user), so it must reopen D_CREATED without
	// overwriting D_CREATED's peer ("U_ALICE") or self's DM channel ("D_SELF_NOTE").
	s.handleSlackEvent(t.Context(), slack.RTMEvent{
		Data: &slack.IMOpenEvent{Channel: "D_CREATED", User: selfID},
	})
	assert.True(t, s.IsChannelMember("D_CREATED"))

	peerID, ok := sc.GetDMOtherUserIDContext(t.Context(), "D_CREATED", selfID)
	assert.True(t, ok)
	assert.Equal(t, "U_ALICE", peerID)
	assert.Equal(t, "D_SELF_NOTE", s.GetDMChannelID(t.Context(), selfID))

	// Self-initiated im_created must not overwrite self's DM mapping either.
	s.handleSlackEvent(t.Context(), slack.RTMEvent{
		Data: &slack.IMCreatedEvent{User: selfID, Channel: slack.ChannelCreatedInfo{ID: "D_SELF_CREATED"}},
	})
	assert.True(t, s.IsChannelMember("D_SELF_CREATED"))
	assert.Equal(t, "D_SELF_NOTE", s.GetDMChannelID(t.Context(), selfID))

	s.handleSlackEvent(t.Context(), slack.RTMEvent{
		Data: &slack.GroupOpenEvent{Channel: "G_MPIM"},
	})
	assert.True(t, s.IsChannelMember("G_MPIM"))

	s.handleSlackEvent(t.Context(), slack.RTMEvent{
		Data: &slack.GroupCloseEvent{Channel: "G_MPIM"},
	})
	assert.True(t, s.IsChannelMember("G_MPIM"))

	// 3. Uncached channels on incoming posts, topics, and reactions are warmed once via GetConversationInfo.
	assert.Zero(t, infoCalls.Load())
	assert.False(t, s.IsChannelMember("C_RACED"))
	assert.Zero(t, infoCalls.Load())

	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{
			Channel:   "C_RACED",
			User:      "U_ALICE",
			Text:      "hello raced channel",
			Timestamp: "1700000001.000100",
		},
	})

	assert.Equal(t, int32(1), infoCalls.Load())
	assert.True(t, s.IsChannelMember("C_RACED"))

	// Second message in the now-cached channel must not hit conversations.info again.
	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{
			Channel:   "C_RACED",
			User:      "U_ALICE",
			Text:      "second message",
			Timestamp: "1700000002.000100",
		},
	})

	assert.Equal(t, int32(1), infoCalls.Load())

	// Topic event on an uncached channel warms membership once.
	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{
			Channel:   "C_TOPIC_RACED",
			User:      "U_ALICE",
			SubType:   eventChannelTopic,
			Topic:     "new topic",
			Timestamp: "1700000003.000100",
		},
	})

	assert.Equal(t, int32(2), infoCalls.Load())
	assert.True(t, s.IsChannelMember("C_TOPIC_RACED"))

	// Reaction event on an uncached channel warms membership once.
	s.handleSlackReaction(t.Context(), "U_ALICE", "C_REACT_RACED", "1700000004.000100", "thumbsup", true)

	assert.Equal(t, int32(3), infoCalls.Load())
	assert.True(t, s.IsChannelMember("C_REACT_RACED"))
}
