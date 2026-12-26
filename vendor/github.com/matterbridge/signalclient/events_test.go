//go:build signal

package signalclient

import (
	"testing"

	"go.mau.fi/mautrix-signal/pkg/signalmeow/events"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/protobuf/signalpb"

	"github.com/google/uuid"
)

func TestHandleDataMessageDeduplicatesEventPosted(t *testing.T) {
	c := New(Credentials{})
	senderUUID := uuid.MustParse("11111111-2222-3333-4444-555555555555")

	makeChatEvent := func(ts uint64, body string) *events.ChatEvent {
		return &events.ChatEvent{
			Info: events.MessageInfo{
				Sender: senderUUID,
				ChatID: "grp-1",
			},
			Event: &signalpb.DataMessage{
				Timestamp: new(ts),
				Body:      new(body),
				GroupV2:   &signalpb.GroupContextV2{},
			},
		}
	}

	// First delivery emits EventPosted.
	c.handleChatEvent(makeChatEvent(1712345678901, "hello"))

	// Duplicate envelope / multi-device sync retry with same (convID, senderACI, timestamp) is suppressed.
	c.handleChatEvent(makeChatEvent(1712345678901, "hello"))

	// Different timestamp in same conversation still emits.
	c.handleChatEvent(makeChatEvent(1712345678902, "second"))

	// Different sender with same timestamp still emits.
	otherUUID := uuid.MustParse("22222222-3333-4444-5555-666666666666")
	otherEv := makeChatEvent(1712345678901, "from-other")
	otherEv.Info.Sender = otherUUID
	c.handleChatEvent(otherEv)

	// Edit, reaction, and delete targeting the same message are not suppressed by emittedPostedCache.
	c.handleChatEvent(&events.ChatEvent{
		Info: events.MessageInfo{
			Sender: senderUUID,
			ChatID: "grp-1",
		},
		Event: &signalpb.EditMessage{
			TargetSentTimestamp: new(uint64(1712345678901)),
			DataMessage: &signalpb.DataMessage{
				Timestamp: new(uint64(1712345678903)),
				Body:      new("edited"),
				GroupV2:   &signalpb.GroupContextV2{},
			},
		},
	})

	c.handleChatEvent(&events.ChatEvent{
		Info: events.MessageInfo{
			Sender: senderUUID,
			ChatID: "grp-1",
		},
		Event: &signalpb.DataMessage{
			Timestamp: new(uint64(1712345678904)),
			GroupV2:   &signalpb.GroupContextV2{},
			Reaction: &signalpb.DataMessage_Reaction{
				Emoji:               new("👍"),
				TargetSentTimestamp: new(uint64(1712345678901)),
			},
		},
	})

	c.handleChatEvent(&events.ChatEvent{
		Info: events.MessageInfo{
			Sender: senderUUID,
			ChatID: "grp-1",
		},
		Event: &signalpb.DataMessage{
			Timestamp: new(uint64(1712345678905)),
			GroupV2:   &signalpb.GroupContextV2{},
			Delete: &signalpb.DataMessage_Delete{
				TargetSentTimestamp: new(uint64(1712345678901)),
			},
		},
	})

	var got []EventType
	for len(c.MessageChan) > 0 {
		got = append(got, (<-c.MessageChan).Type)
	}

	want := []EventType{
		EventPosted,
		EventPosted,
		EventPosted,
		EventPostEdited,
		EventReactionAdded,
		EventPostDeleted,
	}

	if len(got) != len(want) {
		t.Fatalf("got %d events %v, want %d events %v", len(got), got, len(want), want)
	}

	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event[%d] = %s, want %s (all=%v)", i, got[i], want[i], got)
		}
	}
}
