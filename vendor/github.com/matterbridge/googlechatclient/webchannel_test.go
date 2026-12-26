package googlechatclient

import (
	"testing"
)

func TestEmitIncomingChatMessageDedupAndEdits(t *testing.T) {
	c := New(Credentials{})
	c.cachePresence(&Presence{UserID: "user-1", Availability: statusOnline})

	msg := &ChatMessage{
		ID:             "msg-1",
		ConversationID: "space/AAA",
		FromID:         "user-1",
		ContentText:    "hello",
		CreateAt:       1000,
	}

	c.emitIncomingChatMessage(msg, "", false, false)

	select {
	case ev := <-c.MessageChan:
		if ev.Type != EventPosted || ev.Post == nil || ev.Post.ID != "msg-1" {
			t.Fatalf("unexpected first event: %+v", ev)
		}
	default:
		t.Fatal("expected initial EventPosted")
	}

	// Duplicate live EventPosted with the same ID must be suppressed.
	c.emitIncomingChatMessage(msg, "", false, false)

	select {
	case ev := <-c.MessageChan:
		t.Fatalf("expected duplicate EventPosted to be suppressed, got %+v", ev)
	default:
	}

	// Subsequent edit of the same message ID must still be emitted.
	edited := &ChatMessage{
		ID:             "msg-1",
		ConversationID: "space/AAA",
		FromID:         "user-1",
		ContentText:    "hello edited",
		CreateAt:       1000,
		EditAt:         2000,
	}

	c.emitIncomingChatMessage(edited, "", false, true)

	select {
	case ev := <-c.MessageChan:
		if ev.Type != EventPostEdited || ev.Post == nil || ev.Post.ContentText != "hello edited" {
			t.Fatalf("unexpected edit event: %+v", ev)
		}
	default:
		t.Fatal("expected EventPostEdited")
	}
}

func TestEmitIncomingChatMessageBackpressureDoesNotPoisonCache(t *testing.T) {
	c := New(Credentials{})
	c.cachePresence(&Presence{UserID: "user-1", Availability: statusOnline})

	c.MessageChan = make(chan *Message, 1)
	c.MessageChan <- &Message{Type: EventConnected}

	msg := &ChatMessage{
		ID:             "msg-backpressure",
		ConversationID: "space/AAA",
		FromID:         "user-1",
		ContentText:    "retry me",
		CreateAt:       1000,
	}

	// Dropped while MessageChan is full: must not poison emittedPostedCache.
	c.emitIncomingChatMessage(msg, "", false, false)

	if c.emittedPostedCache.Contains("msg-backpressure") {
		t.Fatal("expected dropped message ID not to be recorded in emittedPostedCache")
	}

	// Drain the filler event and redeliver the message.
	<-c.MessageChan

	c.emitIncomingChatMessage(msg, "", false, false)

	select {
	case ev := <-c.MessageChan:
		if ev.Type != EventPosted || ev.Post == nil || ev.Post.ID != "msg-backpressure" {
			t.Fatalf("unexpected redelivered event: %+v", ev)
		}
	default:
		t.Fatal("expected redelivered EventPosted after MessageChan drained")
	}

	if !c.emittedPostedCache.Contains("msg-backpressure") {
		t.Fatal("expected emittedPostedCache to record ID after successful enqueue")
	}

	// Further duplicates after successful delivery must now be suppressed.
	c.emitIncomingChatMessage(msg, "", false, false)

	select {
	case ev := <-c.MessageChan:
		t.Fatalf("expected post-delivery duplicate to be suppressed, got %+v", ev)
	default:
	}
}
