package whatsappclient

import (
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func drainMessages(ch <-chan *Message) []*Message {
	var out []*Message

	for {
		select {
		case msg := <-ch:
			out = append(out, msg)
		default:
			return out
		}
	}
}

func makeTextMessageEvent(chat, sender types.JID, id, text string) *events.Message {
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:    chat,
				Sender:  sender,
				IsGroup: chat.Server == types.GroupServer,
			},
			ID:        id,
			Timestamp: time.UnixMilli(1700000000000),
		},
		Message: &waE2E.Message{
			Conversation: new(text),
		},
	}
}

func TestHandleMessageEventDeduplicatesPosted(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{JID: "15550000001@s.whatsapp.net", Me: true}

	chat1 := types.NewJID("15550000002", types.DefaultUserServer)
	chat2 := types.NewJID("120363000000000001", types.GroupServer)
	sender := types.NewJID("15550000002", types.DefaultUserServer)

	// Duplicate EventPosted for the same (conv, msgID) must be emitted once.
	evt := makeTextMessageEvent(chat1, sender, "MSG-DUP-1", "hello once")
	c.handleMessageEvent(evt)
	c.handleMessageEvent(evt)

	msgs := drainMessages(c.MessageChan)
	if len(msgs) != 1 {
		t.Fatalf("expected 1 EventPosted for duplicate stanza, got %d", len(msgs))
	}

	if msgs[0].Type != EventPosted || msgs[0].Post == nil || msgs[0].Post.ID != "MSG-DUP-1" {
		t.Fatalf("unexpected first message: %+v", msgs[0])
	}

	// Same msgID in a different conversation must still be emitted.
	otherChatEvt := makeTextMessageEvent(chat2, sender, "MSG-DUP-1", "hello group")
	c.handleMessageEvent(otherChatEvt)

	msgs = drainMessages(c.MessageChan)
	if len(msgs) != 1 || msgs[0].Type != EventPosted || msgs[0].ConvID != chat2.String() {
		t.Fatalf("expected EventPosted in second conversation, got %+v", msgs)
	}

	// Edits and deletes referencing the already-emitted msgID must still pass through.
	editType := waE2E.ProtocolMessage_MESSAGE_EDIT
	editEvt := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat1, Sender: sender},
			ID:            "MSG-EDIT-1",
			Timestamp:     time.UnixMilli(1700000001000),
		},
		Message: &waE2E.Message{
			ProtocolMessage: &waE2E.ProtocolMessage{
				Type: &editType,
				Key: &waCommon.MessageKey{
					ID: new("MSG-DUP-1"),
				},
				EditedMessage: &waE2E.Message{
					Conversation: new("hello edited"),
				},
			},
		},
	}
	c.handleMessageEvent(editEvt)

	revokeType := waE2E.ProtocolMessage_REVOKE
	revokeEvt := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat1, Sender: sender},
			ID:            "MSG-REVOKE-1",
			Timestamp:     time.UnixMilli(1700000002000),
		},
		Message: &waE2E.Message{
			ProtocolMessage: &waE2E.ProtocolMessage{
				Type: &revokeType,
				Key: &waCommon.MessageKey{
					ID:     new("MSG-DUP-1"),
					FromMe: new(true),
				},
			},
		},
	}
	c.handleMessageEvent(revokeEvt)

	msgs = drainMessages(c.MessageChan)
	if len(msgs) != 2 {
		t.Fatalf("expected edit + delete events, got %d (%+v)", len(msgs), msgs)
	}

	if msgs[0].Type != EventPostEdited || msgs[1].Type != EventPostDeleted {
		t.Fatalf("expected [post_edited, post_deleted], got [%s, %s]", msgs[0].Type, msgs[1].Type)
	}

	// Empty message ID must not suppress subsequent empty-ID messages.
	emptyEvt1 := makeTextMessageEvent(chat1, sender, "", "empty id 1")
	emptyEvt2 := makeTextMessageEvent(chat1, sender, "", "empty id 2")

	c.handleMessageEvent(emptyEvt1)
	c.handleMessageEvent(emptyEvt2)

	msgs = drainMessages(c.MessageChan)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 events for empty-ID messages, got %d", len(msgs))
	}
}

func TestHandleMessageEventConcurrentDedupAndSessionReset(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{JID: "15550000001@s.whatsapp.net", Me: true}

	chat := types.NewJID("15550000002", types.DefaultUserServer)
	sender := types.NewJID("15550000002", types.DefaultUserServer)

	const workers = 16

	start := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(workers)

	for range workers {
		go func() {
			defer wg.Done()

			<-start
			c.handleMessageEvent(makeTextMessageEvent(chat, sender, "MSG-RACE-1", "concurrent dup"))
		}()
	}

	close(start)
	wg.Wait()

	msgs := drainMessages(c.MessageChan)
	if len(msgs) != 1 {
		t.Fatalf("expected exactly 1 EventPosted under concurrent duplicate delivery, got %d", len(msgs))
	}

	// Session teardown clears emittedPosted so a fresh session can deliver again.
	c.Lock()
	_ = c.takeSessionResourcesLocked()
	c.Unlock()

	// Simulate starting a fresh session (Login clears closing and sets User).
	c.User = &User{JID: "15550000001@s.whatsapp.net", Me: true}
	c.closing.Store(false)
	c.handleMessageEvent(makeTextMessageEvent(chat, sender, "MSG-RACE-1", "after reset"))

	msgs = drainMessages(c.MessageChan)
	if len(msgs) != 1 {
		t.Fatalf("expected 1 EventPosted after session reset, got %d", len(msgs))
	}
}
