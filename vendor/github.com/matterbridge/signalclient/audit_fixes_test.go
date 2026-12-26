//go:build signal

package signalclient

import (
	"context"
	"testing"
	"time"
)

func TestBuildDataMessageAndUpdateCachedMessagePreserveQuote(t *testing.T) {
	const (
		convID    = "grp-1"
		authorACI = "11111111-2222-3333-4444-555555555555"
		quoteACI  = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		origTS    = uint64(1700000000100)
		quoteTS   = uint64(1700000000050)
	)

	quote := &Quote{
		Timestamp: quoteTS,
		AuthorACI: quoteACI,
		Text:      "parent message",
	}

	dm := buildDataMessage("edited reply", origTS+1, SendOptions{Quote: quote})
	if dm.GetQuote() == nil {
		t.Fatal("expected buildDataMessage to populate Quote")
	}

	if dm.GetQuote().GetId() != quoteTS || dm.GetQuote().GetText() != "parent message" {
		t.Fatalf("unexpected quote payload: id=%d text=%q", dm.GetQuote().GetId(), dm.GetQuote().GetText())
	}

	c := New(Credentials{})
	c.CacheMessage(&ChatMessage{
		Timestamp: origTS,
		ConvID:    convID,
		IsGroup:   true,
		SenderACI: authorACI,
		Text:      "initial reply",
		Quote:     quote,
	})

	// Updating without a quote preserves the cached quote.
	c.updateCachedMessage(convID, authorACI, origTS, "edited reply", nil, nil, nil)

	cached := c.GetCachedMessage(convID, authorACI, origTS)
	if cached == nil || cached.Text != "edited reply" || cached.Quote == nil || cached.Quote.Timestamp != quoteTS {
		t.Fatalf("expected cached quote to be preserved, got %#v", cached)
	}

	// Updating with a new quote updates it cleanly.
	updatedQuote := &Quote{Timestamp: quoteTS + 1, AuthorACI: quoteACI, Text: "updated parent"}
	c.updateCachedMessage(convID, authorACI, origTS, "edited reply 2", nil, nil, updatedQuote)

	cached = c.GetCachedMessage(convID, authorACI, origTS)
	if cached == nil || cached.Quote == nil || cached.Quote.Timestamp != quoteTS+1 {
		t.Fatalf("expected updated cached quote, got %#v", cached)
	}
}

func TestEmitUnblocksImmediatelyOnLogout(t *testing.T) {
	c := New(Credentials{})
	c.MessageChan = make(chan *Message, 1)

	loginCtx, cancel := context.WithCancel(t.Context())

	c.Lock()
	c.Ctx = loginCtx
	c.loginCancel = cancel
	c.Unlock()

	// Fill MessageChan so the next emit blocks on the fallback select.
	c.emit(&Message{Type: EventPosted})

	done := make(chan struct{})

	c.wg.Go(func() {
		defer close(done)

		c.emit(&Message{Type: EventPosted})
	})

	// Give the goroutine a moment to enter the blocking select, then trigger Logout.
	time.Sleep(20 * time.Millisecond)

	start := time.Now()

	err := c.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout returned error: %v", err)
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("emit did not unblock on Logout")
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Logout stalled for %s waiting on emit", elapsed)
	}

	// Post-Logout emit returns immediately without pushing to MessageChan.
	<-c.MessageChan
	c.emit(&Message{Type: EventPosted})

	if len(c.MessageChan) != 0 {
		t.Fatalf("expected post-Logout emit to be dropped, got len=%d", len(c.MessageChan))
	}
}
