package googlechatclient

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

type errReader struct {
	err error
}

func (e errReader) Read([]byte) (int, error) {
	return 0, e.err
}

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

func TestConsumeWebChannelChunksPooledReader(t *testing.T) {
	c := New(Credentials{})

	for i := range 5 {
		sess := &webChannelSession{}
		payload := fmt.Sprintf(`[[%d,["noop"]]]`, i+1)
		stream := fmt.Sprintf("%d\n%s", len(payload), payload)

		var stats webChannelPollStats

		hadFrames, err := c.consumeWebChannelChunks(t.Context(), sess, strings.NewReader(stream), &stats)
		if err != nil {
			t.Fatalf("iteration %d failed: %v", i, err)
		}

		if !hadFrames || sess.aid.Load() != int64(i+1) || stats.noop != 1 {
			t.Fatalf("iteration %d unexpected result: hadFrames=%v aid=%d stats=%+v", i, hadFrames, sess.aid.Load(), stats)
		}
	}

	// A non-EOF read error must propagate and still leave the pooled reader clean for reuse.
	readBoom := errors.New("stream reset")
	errSess := &webChannelSession{}

	var errStats webChannelPollStats

	_, err := c.consumeWebChannelChunks(t.Context(), errSess, io.MultiReader(strings.NewReader("13\n"), errReader{err: readBoom}), &errStats)
	if !errors.Is(err, readBoom) {
		t.Fatalf("expected read error %v, got %v", readBoom, err)
	}

	afterSess := &webChannelSession{}

	var afterStats webChannelPollStats

	payload := `[[99,["noop"]]]`
	stream := fmt.Sprintf("%d\n%s", len(payload), payload)

	hadFrames, err := c.consumeWebChannelChunks(t.Context(), afterSess, strings.NewReader(stream), &afterStats)
	if err != nil || !hadFrames || afterSess.aid.Load() != 99 || afterStats.noop != 1 {
		t.Fatalf("pooled reader corrupted after error: hadFrames=%v err=%v aid=%d stats=%+v", hadFrames, err, afterSess.aid.Load(), afterStats)
	}
}

func BenchmarkConsumeWebChannelChunksPooled(b *testing.B) {
	c := New(Credentials{})
	payload := `[[1,["noop"]]]`
	stream := fmt.Sprintf("%d\n%s", len(payload), payload)

	var sr strings.Reader

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		sess := &webChannelSession{}

		var stats webChannelPollStats

		sr.Reset(stream)

		_, err := c.consumeWebChannelChunks(b.Context(), sess, &sr, &stats)
		if err != nil {
			b.Fatal(err)
		}
	}
}
