package whatsappclient

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestRunConnectionResetClearsStaleTokenWithoutClobberingNewGen(t *testing.T) {
	c := New(Credentials{})
	c.connected.Store(true)
	c.connectGen.Store(2)

	var resetCalls atomic.Int32

	c.resetConnectionFunc = func() {
		resetCalls.Add(1)
	}

	// Case 1: Stale gen=1 holds token=2 after connectGen advanced to 2;
	// runConnectionReset must release both keepAliveResetInFlight and resetInFlightGen
	// so gen=2 resets are NOT wedged.
	c.keepAliveResetInFlight.Store(true)
	c.resetInFlightGen.Store(2)
	c.runConnectionReset(t.Context(), 1, c.resetConnectionFunc)

	if c.keepAliveResetInFlight.Load() || c.resetInFlightGen.Load() != 0 {
		t.Fatalf("expected stale reset state to clear, got inFlight=%v token=%d", c.keepAliveResetInFlight.Load(), c.resetInFlightGen.Load())
	}

	if got := resetCalls.Load(); got != 0 {
		t.Fatalf("expected stale reset not to invoke resetFn, got %d", got)
	}

	// Subsequent reset on current gen=2 succeeds cleanly.
	done := make(chan struct{})
	c.resetConnectionFunc = func() {
		resetCalls.Add(1)
		close(done)
	}

	c.triggerConnectionReset(t.Context(), nil, nil)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("expected gen=2 reset to invoke resetFn after stale token cleared")
	}

	// Case 2: Stale gen=1 exiting while gen=2 already holds token=3 (or manual guard)
	// must NOT clobber keepAliveResetInFlight or token=3.
	c.keepAliveResetInFlight.Store(true)
	c.resetInFlightGen.Store(3)
	c.runConnectionReset(t.Context(), 1, func() {
		t.Error("stale gen=1 must not call resetFn")
	})

	if !c.keepAliveResetInFlight.Load() || c.resetInFlightGen.Load() != 3 {
		t.Fatalf("expected gen=2 reset state to remain intact, got inFlight=%v token=%d", c.keepAliveResetInFlight.Load(), c.resetInFlightGen.Load())
	}
}

func TestEmitUnblocksImmediatelyOnLogout(t *testing.T) {
	c := New(Credentials{})
	c.MessageChan = make(chan *Message, 1)

	loginCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	c.Lock()
	c.Ctx = loginCtx
	c.loginCancel = cancel
	c.Unlock()

	// Fill MessageChan so the next emit blocks on the fallback select.
	c.emit(&Message{Type: EventPosted})

	done := make(chan struct{})

	go func() {
		defer close(done)

		c.emit(&Message{Type: EventPosted})
	}()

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

func TestSerializedConnCallbacksPreserveFIFOAndSessionExpired(t *testing.T) {
	c := New(Credentials{})

	var (
		mu         sync.Mutex
		order      []string
		discGate   = make(chan struct{})
		discInside = make(chan struct{})
		done       = make(chan struct{})
	)

	c.OnConnect = func() {
		mu.Lock()

		order = append(order, "connect")

		mu.Unlock()
	}

	discCalls := 0
	c.OnDisconnect = func(err error) {
		discCalls++
		if discCalls == 1 {
			close(discInside)
			<-discGate
		}

		label := "disconnect"
		if errors.Is(err, ErrAuthExpired) {
			label = "fatal"
		}

		mu.Lock()

		order = append(order, label)

		mu.Unlock()

		if label == "fatal" {
			close(done)
		}
	}

	c.handleWhatsAppEvent(&events.Connected{})
	c.handleWhatsAppEvent(&events.Disconnected{})

	select {
	case <-discInside:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first OnDisconnect")
	}

	// Queue a reconnect and then a fatal LoggedOut while first OnDisconnect is blocked.
	c.handleWhatsAppEvent(&events.Connected{})
	c.handleWhatsAppEvent(&events.LoggedOut{})

	close(discGate)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for serialized fatal OnDisconnect")
	}

	// Stale Connected after fatal LoggedOut must not flip Connected() back to true.
	c.handleWhatsAppEvent(&events.Connected{})

	if c.Connected() {
		t.Fatal("expected Connected() to remain false after fatal LoggedOut")
	}

	if !errors.Is(c.fatalSessionErr(), ErrAuthExpired) {
		t.Fatalf("expected fatalSessionErr=ErrAuthExpired, got %v", c.fatalSessionErr())
	}

	mu.Lock()
	gotOrder := slices.Clone(order)
	mu.Unlock()

	// The queued non-fatal connect after LoggedOut is suppressed by sessionExpired.
	wantOrder := []string{"connect", "disconnect", "fatal"}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("expected FIFO callback order %v, got %v", wantOrder, gotOrder)
	}
}

func TestEditPreservesTTLAttachmentsQuoteAndEvictsExpired(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{JID: "15550000001@s.whatsapp.net", Me: true}

	chat := types.NewJID("15550000002", types.DefaultUserServer)
	sender := types.NewJID("15550000002", types.DefaultUserServer)
	origTS := time.Now().Add(-10 * time.Second).Truncate(time.Millisecond)
	cacheKey := chat.String() + ":MSG-TTL-1"

	origPost := &ChatMessage{
		ID:               "MSG-TTL-1",
		Timestamp:        origTS.UnixMilli(),
		ConvID:           chat.String(),
		SenderJID:        sender.String(),
		Text:             "original caption",
		Attachments:      []Attachment{{Filename: "photo.jpg", ContentType: "image/jpeg", Size: 1024}},
		Quote:            &Quote{ID: "Q-1", AuthorJID: "15550000001@s.whatsapp.net", Text: "quoted"},
		ExpiresInSeconds: 120,
	}
	c.cacheMessage(cacheKey, origPost)

	origEntry, _ := c.msgCache.Peek(cacheKey)

	// Incoming caption edit without attachment/quote/expiration must preserve all three and not extend TTL.
	editType := waE2E.ProtocolMessage_MESSAGE_EDIT
	c.handleMessageEvent(&events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: sender},
			ID:            "MSG-TTL-EDIT-1",
			Timestamp:     origTS.Add(5 * time.Second),
		},
		Message: &waE2E.Message{
			ProtocolMessage: &waE2E.ProtocolMessage{
				Type: &editType,
				Key:  &waCommon.MessageKey{ID: new("MSG-TTL-1")},
				EditedMessage: &waE2E.Message{
					ExtendedTextMessage: &waE2E.ExtendedTextMessage{
						Text: new("updated caption"),
						ContextInfo: &waE2E.ContextInfo{
							Expiration: new(uint32(120)),
						},
					},
				},
			},
		},
	})

	cached := c.GetCachedMessage(chat.String(), "MSG-TTL-1")
	if cached == nil {
		t.Fatal("expected edited message to remain cached")
	}

	if cached.Text != "updated caption" || cached.Timestamp != origTS.UnixMilli() || len(cached.Attachments) != 1 || cached.Quote == nil || cached.Quote.ID != "Q-1" {
		t.Fatalf("edit did not preserve original metadata: %+v", cached)
	}

	afterEntry, _ := c.msgCache.Peek(cacheKey)
	if afterEntry.expiresAt.After(origEntry.expiresAt) {
		t.Fatalf("edit extended TTL: orig=%v after=%v", origEntry.expiresAt, afterEntry.expiresAt)
	}

	// Expired message is evicted on GetCachedMessage.
	expiredKey := chat.String() + ":MSG-EXPIRED"
	c.msgCache.Add(expiredKey, cachedChatMessage{
		post:      &ChatMessage{ID: "MSG-EXPIRED", ConvID: chat.String(), Text: "gone"},
		expiresAt: time.Now().Add(-time.Second),
	})

	if got := c.GetCachedMessage(chat.String(), "MSG-EXPIRED"); got != nil {
		t.Fatalf("expected expired message to return nil, got %+v", got)
	}

	if c.msgCache.Contains(expiredKey) {
		t.Fatal("expected GetCachedMessage to evict expired entry")
	}
}

func TestZeroTimestampsProduceZeroNotNegativeMillis(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{JID: "15550000001@s.whatsapp.net", Me: true}

	chat := types.NewJID("15550000002", types.DefaultUserServer)

	c.handleDeleteForMeEvent(&events.DeleteForMe{
		ChatJID:   chat,
		MessageID: "MSG-ZERO-DEL",
		IsFromMe:  true,
	})

	msgs := drainMessages(c.MessageChan)
	if len(msgs) != 1 || msgs[0].Post == nil || msgs[0].Post.Timestamp != 0 {
		t.Fatalf("expected DeleteForMe zero timestamp to normalize to 0, got %+v", msgs)
	}

	c.handleMessageEvent(&events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: chat},
			ID:            "MSG-ZERO-POST",
		},
		Message: &waE2E.Message{Conversation: new("zero ts post")},
	})

	msgs = drainMessages(c.MessageChan)
	if len(msgs) != 1 || msgs[0].Post == nil || msgs[0].Post.Timestamp != 0 {
		t.Fatalf("expected posted zero timestamp to normalize to 0, got %+v", msgs)
	}
}

func TestCacheMessageSenderEmitsContactUpdateOnPushNameChanges(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{JID: "15550000001@s.whatsapp.net", Me: true}

	chat := types.NewJID("15550000009", types.DefaultUserServer)

	// 1. New sender with PushName emits EventContactUpdate before EventPosted.
	evt1 := makeTextMessageEvent(chat, chat, "PN-1", "hi")
	evt1.Info.PushName = "Alice"
	c.handleMessageEvent(evt1)

	msgs := drainMessages(c.MessageChan)
	if len(msgs) != 2 || msgs[0].Type != EventContactUpdate || msgs[1].Type != EventPosted {
		t.Fatalf("expected [contact_update, posted] for new PushName sender, got %+v", msgs)
	}

	// 2. Unchanged PushName emits only EventPosted.
	evt2 := makeTextMessageEvent(chat, chat, "PN-2", "again")
	evt2.Info.PushName = "Alice"
	c.handleMessageEvent(evt2)

	msgs = drainMessages(c.MessageChan)
	if len(msgs) != 1 || msgs[0].Type != EventPosted {
		t.Fatalf("expected only [posted] for unchanged PushName, got %+v", msgs)
	}

	// 3. Updated PushName emits EventContactUpdate before EventPosted.
	evt3 := makeTextMessageEvent(chat, chat, "PN-3", "renamed")
	evt3.Info.PushName = "Alice Smith"
	c.handleMessageEvent(evt3)

	msgs = drainMessages(c.MessageChan)
	if len(msgs) != 2 || msgs[0].Type != EventContactUpdate || msgs[1].Type != EventPosted {
		t.Fatalf("expected [contact_update, posted] on PushName change, got %+v", msgs)
	}

	// 4. Fatal ClientOutdated stores ErrClientOutdated.
	c.handleWhatsAppEvent(&events.ClientOutdated{})

	if !errors.Is(c.fatalSessionErr(), ErrClientOutdated) {
		t.Fatalf("expected fatalSessionErr=ErrClientOutdated, got %v", c.fatalSessionErr())
	}
}

func TestMediaCaptionEditPreservesDownloadableHandleAndTightensTTL(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{JID: "15550000001@s.whatsapp.net", Me: true}

	chat := types.NewJID("15550000002", types.DefaultUserServer)
	sender := types.NewJID("15550000002", types.DefaultUserServer)
	origTS := time.Now().Add(-10 * time.Second).Truncate(time.Millisecond)
	cacheKey := chat.String() + ":MSG-CAP-1"

	origImg := &waE2E.ImageMessage{
		Mimetype:   new("image/jpeg"),
		DirectPath: new("/v/t62.7118-24/still1"),
		MediaKey:   []byte("media-key-32-bytes-0123456789abc"),
	}
	c.cacheMessage(cacheKey, &ChatMessage{
		ID:               "MSG-CAP-1",
		Timestamp:        origTS.UnixMilli(),
		ConvID:           chat.String(),
		SenderJID:        sender.String(),
		Text:             "old caption",
		Attachments:      []Attachment{{ContentType: "image/jpeg", ref: newAttachmentRef(origImg, whatsmeow.MediaImage)}},
		ExpiresInSeconds: 120,
	})

	origEntry, _ := c.msgCache.Peek(cacheKey)

	// Media caption edit carries an ImageMessage without DirectPath (non-downloadable stub) and omits Expiration.
	editType := waE2E.ProtocolMessage_MESSAGE_EDIT
	c.handleMessageEvent(&events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: sender},
			ID:            "MSG-CAP-EDIT-1",
			Timestamp:     origTS.Add(5 * time.Second),
		},
		Message: &waE2E.Message{
			ProtocolMessage: &waE2E.ProtocolMessage{
				Type: &editType,
				Key:  &waCommon.MessageKey{ID: new("MSG-CAP-1")},
				EditedMessage: &waE2E.Message{
					ImageMessage: &waE2E.ImageMessage{
						Mimetype: new("image/jpeg"),
						Caption:  new("new caption"),
					},
				},
			},
		},
	})

	msgs := drainMessages(c.MessageChan)
	if len(msgs) != 1 || msgs[0].Type != EventPostEdited || msgs[0].Post == nil {
		t.Fatalf("expected single EventPostEdited, got %+v", msgs)
	}

	if len(msgs[0].Post.Attachments) != 0 {
		t.Fatalf("expected non-downloadable caption-edit stub stripped from EventPostEdited, got %+v", msgs[0].Post.Attachments)
	}

	if msgs[0].Post.ExpiresInSeconds == 0 || msgs[0].Post.ExpiresInSeconds > 120 {
		t.Fatalf("expected remaining ExpiresInSeconds in (0, 120], got %d", msgs[0].Post.ExpiresInSeconds)
	}

	cached := c.GetCachedMessage(chat.String(), "MSG-CAP-1")
	if cached == nil || cached.Text != "new caption" || len(cached.Attachments) != 1 || !cached.Attachments[0].Downloadable() {
		t.Fatalf("expected caption edit to preserve downloadable handle: %+v", cached)
	}

	// Second edit with tighter Expiration=30 must tighten cached expiresAt.
	c.handleMessageEvent(&events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: sender},
			ID:            "MSG-CAP-EDIT-2",
			Timestamp:     origTS.Add(10 * time.Second),
		},
		Message: &waE2E.Message{
			ProtocolMessage: &waE2E.ProtocolMessage{
				Type: &editType,
				Key:  &waCommon.MessageKey{ID: new("MSG-CAP-1")},
				EditedMessage: &waE2E.Message{
					ExtendedTextMessage: &waE2E.ExtendedTextMessage{
						Text: new("tighter caption"),
						ContextInfo: &waE2E.ContextInfo{
							Expiration: new(uint32(30)),
						},
					},
				},
			},
		},
	})

	tighterEntry, _ := c.msgCache.Peek(cacheKey)
	if !tighterEntry.expiresAt.Before(origEntry.expiresAt) {
		t.Fatalf("expected shorter edit expiration to tighten TTL: orig=%v after=%v", origEntry.expiresAt, tighterEntry.expiresAt)
	}

	if tighterEntry.post == nil || tighterEntry.post.ExpiresInSeconds != 40 {
		t.Fatalf("expected merged cached ExpiresInSeconds tightened relative to original Timestamp (40s), got %+v", tighterEntry.post)
	}
}

func TestEditAddingExpiryToNonDisappearingMessageAdjustsCachedTTL(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{JID: "15550000001@s.whatsapp.net", Me: true}

	chat := types.NewJID("15550000089", types.DefaultUserServer)
	sender := chat
	origTS := time.Now().Add(-5 * time.Minute).Truncate(time.Second)
	editTS := time.Now().Truncate(time.Second)
	cacheKey := chat.String() + ":MSG-NON-DISAPP-1"

	c.cacheMessage(cacheKey, &ChatMessage{
		ID:               "MSG-NON-DISAPP-1",
		Timestamp:        origTS.UnixMilli(),
		ConvID:           chat.String(),
		SenderJID:        sender.String(),
		Text:             "original",
		ExpiresInSeconds: 0,
	})

	editType := waE2E.ProtocolMessage_MESSAGE_EDIT
	c.handleMessageEvent(&events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: sender},
			ID:            "MSG-NON-DISAPP-EDIT",
			Timestamp:     editTS,
		},
		Message: &waE2E.Message{
			ProtocolMessage: &waE2E.ProtocolMessage{
				Type: &editType,
				Key:  &waCommon.MessageKey{ID: new("MSG-NON-DISAPP-1")},
				EditedMessage: &waE2E.Message{
					ExtendedTextMessage: &waE2E.ExtendedTextMessage{
						Text: new("now disappearing"),
						ContextInfo: &waE2E.ContextInfo{
							Expiration: new(uint32(60)),
						},
					},
				},
			},
		},
	})

	cached := c.GetCachedMessage(chat.String(), "MSG-NON-DISAPP-1")
	if cached == nil {
		t.Fatal("expected edited message to remain cached")
	}

	recomputedExpiry := time.UnixMilli(cached.Timestamp).Add(time.Duration(cached.ExpiresInSeconds) * time.Second)
	wantMinExpiry := editTS.Add(59 * time.Second)

	if recomputedExpiry.Before(wantMinExpiry) {
		t.Fatalf("expected Timestamp+ExpiresInSeconds (%v) >= %v (ExpiresInSeconds=%d)",
			recomputedExpiry, wantMinExpiry, cached.ExpiresInSeconds)
	}
}

func TestEditClampsLongerExpirationOnEmittedEvent(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{JID: "15550000001@s.whatsapp.net", Me: true}

	chat := types.NewJID("15550000090", types.DefaultUserServer)
	sender := chat
	origTS := time.Now().Add(-80 * time.Second).Truncate(time.Second)
	editTS := origTS.Add(80 * time.Second)
	cacheKey := chat.String() + ":MSG-CLAMP-1"

	c.cacheMessage(cacheKey, &ChatMessage{
		ID:               "MSG-CLAMP-1",
		Timestamp:        origTS.UnixMilli(),
		ConvID:           chat.String(),
		SenderJID:        sender.String(),
		Text:             "original",
		ExpiresInSeconds: 120,
	})

	editType := waE2E.ProtocolMessage_MESSAGE_EDIT
	c.handleMessageEvent(&events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: sender},
			ID:            "MSG-CLAMP-EDIT",
			Timestamp:     editTS,
		},
		Message: &waE2E.Message{
			ProtocolMessage: &waE2E.ProtocolMessage{
				Type: &editType,
				Key:  &waCommon.MessageKey{ID: new("MSG-CLAMP-1")},
				EditedMessage: &waE2E.Message{
					ExtendedTextMessage: &waE2E.ExtendedTextMessage{
						Text: new("edited with repeated 120s timer"),
						ContextInfo: &waE2E.ContextInfo{
							Expiration: new(uint32(120)),
						},
					},
				},
			},
		},
	})

	msgs := drainMessages(c.MessageChan)
	if len(msgs) != 1 || msgs[0].Type != EventPostEdited || msgs[0].Post == nil {
		t.Fatalf("expected single EventPostEdited, got %+v", msgs)
	}

	if msgs[0].Post.ExpiresInSeconds != 40 {
		t.Fatalf("expected emitted ExpiresInSeconds clamped to remaining 40s, got %d", msgs[0].Post.ExpiresInSeconds)
	}
}

func TestEditWithFutureSkewedTimestampPreservesTTL(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	futureTS := now.Add(10 * time.Second)
	expiresAt := now.Add(60 * time.Second)

	got := expirySecondsRelativeTo(expiresAt, futureTS.UnixMilli(), now)
	if got != 60 {
		t.Fatalf("expected future-skewed timestamp clamped to now (60s), got %d", got)
	}
}

func TestCacheMessageSenderConcurrentPushNameSingleEmit(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{JID: "15550000001@s.whatsapp.net", Me: true}

	chat := types.NewJID("15550000077", types.DefaultUserServer)

	const workers = 16

	start := make(chan struct{})

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			<-start

			evt := makeTextMessageEvent(chat, chat, "CONC-PN-1", "hi")
			evt.Info.PushName = "ConcurrentBob"
			c.handleMessageEvent(evt)
		})
	}

	close(start)
	wg.Wait()

	var contactUpdates, posted int

	for _, msg := range drainMessages(c.MessageChan) {
		switch msg.Type {
		case EventContactUpdate:
			contactUpdates++
		case EventPosted:
			posted++
		}
	}

	if contactUpdates != 1 || posted != 1 {
		t.Fatalf("expected exactly 1 contact_update and 1 posted under concurrent delivery, got contact_update=%d posted=%d", contactUpdates, posted)
	}
}

func TestRefreshGroupInfoTimeoutAndDisappearingGroupMetadata(t *testing.T) {
	c := New(Credentials{})
	groupJID := types.NewJID("120363000999", types.GroupServer)

	var (
		hasDeadline bool
		remaining   time.Duration
	)

	c.getGroupInfoFunc = func(ctx context.Context, jid types.JID) (*types.GroupInfo, error) {
		dl, ok := ctx.Deadline()
		hasDeadline = ok
		remaining = time.Until(dl)

		return &types.GroupInfo{
			JID:       jid,
			GroupName: types.GroupName{Name: "Ephemeral Ops"},
			GroupEphemeral: types.GroupEphemeral{
				IsEphemeral:       true,
				DisappearingTimer: 86400,
			},
		}, nil
	}

	g := c.refreshGroupInfo(t.Context(), groupJID)
	if !hasDeadline || remaining <= 0 || remaining > groupInfoRefreshTimeout+time.Second {
		t.Fatalf("expected bounded refreshGroupInfo deadline <= %s, got ok=%v rem=%s", groupInfoRefreshTimeout, hasDeadline, remaining)
	}

	if g == nil || g.DisappearingTimer != 86400 {
		t.Fatalf("expected DisappearingTimer=86400 from GroupInfo, got %+v", g)
	}

	// applyGroupInfoDelta tracks disappearing timer enable/disable updates.
	updated := c.applyGroupInfoDelta(t.Context(), g, &events.GroupInfo{
		Ephemeral: &types.GroupEphemeral{IsEphemeral: true, DisappearingTimer: 3600},
	})
	if updated.DisappearingTimer != 3600 {
		t.Fatalf("expected delta DisappearingTimer=3600, got %d", updated.DisappearingTimer)
	}

	disabled := c.applyGroupInfoDelta(t.Context(), updated, &events.GroupInfo{
		Ephemeral: &types.GroupEphemeral{IsEphemeral: false, DisappearingTimer: 3600},
	})
	if disabled.DisappearingTimer != 0 {
		t.Fatalf("expected disabled ephemeral delta to clear DisappearingTimer, got %d", disabled.DisappearingTimer)
	}
}

func TestLogoutPurgesCachesAndAwaitsWatchdog(t *testing.T) {
	c := New(Credentials{})

	loginCtx, cancel := context.WithCancel(t.Context())

	c.Lock()
	c.Ctx = loginCtx
	c.loginCancel = cancel
	c.Unlock()

	c.CacheUser(&User{JID: "15550000002@s.whatsapp.net", PushName: "Alice"})
	c.Users.SetGroup(&Group{ID: "1203630001@g.us", Title: "Ops"})
	c.cacheMessage("15550000002@s.whatsapp.net:M1", &ChatMessage{ID: "M1", ConvID: "15550000002@s.whatsapp.net", Text: "secret"})
	c.authorCache.Add("15550000002@s.whatsapp.net:M1", "15550000002@s.whatsapp.net")
	c.sentCache.Add("15550000002@s.whatsapp.net:M1", struct{}{})
	c.emittedPosted.Add("15550000002@s.whatsapp.net:M1", struct{}{})

	var watchdogExited atomic.Bool

	c.wg.Go(func() {
		c.runSuspendWatchdog(loginCtx, nil)
		watchdogExited.Store(true)
	})

	err := c.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout returned error: %v", err)
	}

	if !watchdogExited.Load() {
		t.Fatal("expected Logout to wait for runSuspendWatchdog exit")
	}

	if c.msgCache.Len() != 0 || c.authorCache.Len() != 0 || c.sentCache.Len() != 0 || c.emittedPosted.Len() != 0 {
		t.Fatalf("expected all LRU caches purged on Logout: msg=%d author=%d sent=%d emitted=%d",
			c.msgCache.Len(), c.authorCache.Len(), c.sentCache.Len(), c.emittedPosted.Len())
	}

	if len(c.Users.All()) != 0 || len(c.Users.AllGroups()) != 0 {
		t.Fatalf("expected UsersCache purged on Logout: users=%d groups=%d", len(c.Users.All()), len(c.Users.AllGroups()))
	}
}

func TestResolveKeyAuthorJIDAuthorCacheFallbackAndOutboundExpiration(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{JID: "15550000001@s.whatsapp.net", Me: true}

	groupJID := types.NewJID("1203630001", types.GroupServer)
	reactorJID := types.NewJID("15550000003", types.DefaultUserServer)
	authorJID := "15550000002@s.whatsapp.net"

	c.authorCache.Add(groupJID.String()+":MSG-GRP-1", authorJID)

	// Group reaction omitting key.Participant resolves TargetAuthorJID from authorCache.
	c.handleMessageEvent(&events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: groupJID, Sender: reactorJID, IsGroup: true},
			ID:            "REACT-1",
			Timestamp:     time.Now(),
		},
		Message: &waE2E.Message{
			ReactionMessage: &waE2E.ReactionMessage{
				Key:  &waCommon.MessageKey{ID: new("MSG-GRP-1"), FromMe: new(false)},
				Text: new("👍"),
			},
		},
	})

	msgs := drainMessages(c.MessageChan)
	if len(msgs) != 1 || msgs[0].Type != EventReactionAdded || msgs[0].Post == nil || msgs[0].Post.TargetAuthorJID != authorJID {
		t.Fatalf("expected reaction TargetAuthorJID=%s from authorCache fallback, got %+v", authorJID, msgs)
	}

	// Outbound payload in disappearing group sets ContextInfo.Expiration.
	c.Users.SetGroup(&Group{ID: groupJID.String(), Title: "Secret", DisappearingTimer: 86400})

	exp := c.resolveOutboundExpiration(groupJID.String(), true, SendOptions{})
	if exp != 86400 {
		t.Fatalf("expected outbound expiration=86400 for disappearing group, got %d", exp)
	}

	payload := buildOutboundTextPayload("disappearing hi", true, SendOptions{}, exp)
	if payload.GetExtendedTextMessage().GetContextInfo().GetExpiration() != 86400 {
		t.Fatalf("expected ContextInfo.Expiration=86400, got %+v", payload)
	}

	plain := buildOutboundTextPayload("plain hi", true, SendOptions{}, 0)
	if plain.GetConversation() != "plain hi" {
		t.Fatalf("expected compact Conversation when expiration=0, got %+v", plain)
	}

	// Edit in a DM inherits cached original ExpiresInSeconds when opts.Expiration is 0.
	dmKey := authorJID + ":DM-TTL-1"
	c.cacheMessage(dmKey, &ChatMessage{
		ID:               "DM-TTL-1",
		ConvID:           authorJID,
		Timestamp:        time.Now().UnixMilli(),
		ExpiresInSeconds: 600,
	})

	if editExp := c.resolveEditExpiration(authorJID, false, "DM-TTL-1", SendOptions{}); editExp != 600 {
		t.Fatalf("expected resolveEditExpiration=600 from cached DM message, got %d", editExp)
	}
}

func TestRefreshGroupInfoTighterCallerDeadlineAndTimeoutDeltaFallback(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{JID: "15550000001@s.whatsapp.net", Me: true}
	groupJID := types.NewJID("120363000888", types.GroupServer)

	c.Users.SetGroup(&Group{
		ID:      groupJID.String(),
		Title:   "Ops",
		Members: []string{c.User.JID},
	})

	var remaining time.Duration

	c.getGroupInfoFunc = func(ctx context.Context, _ types.JID) (*types.GroupInfo, error) {
		dl, ok := ctx.Deadline()
		if !ok {
			t.Error("expected deadline on refreshGroupInfo ctx")
		}

		remaining = time.Until(dl)

		return nil, context.DeadlineExceeded
	}

	tightCtx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	if got := c.refreshGroupInfo(tightCtx, groupJID); got != nil {
		t.Fatalf("expected nil group on timeout error, got %+v", got)
	}

	if remaining <= 0 || remaining > 250*time.Millisecond {
		t.Fatalf("expected tighter caller deadline preserved, got remaining=%s", remaining)
	}

	// handleGroupInfoEvent falls back to applyGroupInfoDelta when refreshGroupInfo times out.
	c.handleGroupInfoEvent(&events.GroupInfo{
		JID:       groupJID,
		Ephemeral: &types.GroupEphemeral{IsEphemeral: true, DisappearingTimer: 7200},
	})

	updated := c.Users.GetGroup(groupJID.String())
	if updated == nil || updated.DisappearingTimer != 7200 {
		t.Fatalf("expected delta fallback DisappearingTimer=7200, got %+v", updated)
	}
}

func TestRevokeAndDeleteForMeAuthorCacheFallback(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{JID: "15550000001@s.whatsapp.net", Me: true}

	groupJID := types.NewJID("120363000777", types.GroupServer)
	adminJID := types.NewJID("15550000009", types.DefaultUserServer)
	authorJID := "15550000002@s.whatsapp.net"

	c.getGroupInfoFunc = func(_ context.Context, jid types.JID) (*types.GroupInfo, error) {
		return &types.GroupInfo{
			JID: jid,
			Participants: []types.GroupParticipant{
				{JID: adminJID, IsAdmin: true},
			},
		}, nil
	}

	revokeKey := groupJID.String() + ":MSG-REV-1"
	c.cacheMessage(revokeKey, &ChatMessage{ID: "MSG-REV-1", ConvID: groupJID.String(), SenderJID: authorJID})
	c.authorCache.Add(revokeKey, authorJID)

	// Admin revoke omitting key.Participant resolves TargetAuthorJID before purging caches.
	c.handleMessageEvent(&events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: groupJID, Sender: adminJID, IsGroup: true},
			ID:            "REV-EVT-1",
			Timestamp:     time.Now(),
		},
		Message: &waE2E.Message{
			ProtocolMessage: &waE2E.ProtocolMessage{
				Type: waE2E.ProtocolMessage_REVOKE.Enum(),
				Key:  &waCommon.MessageKey{ID: new("MSG-REV-1"), FromMe: new(false)},
			},
		},
	})

	msgs := drainMessages(c.MessageChan)
	if len(msgs) != 1 || msgs[0].Type != EventPostDeleted || msgs[0].Post == nil || msgs[0].Post.TargetAuthorJID != authorJID {
		t.Fatalf("expected revoke TargetAuthorJID=%s from authorCache fallback, got %+v", authorJID, msgs)
	}

	if c.msgCache.Contains(revokeKey) || c.authorCache.Contains(revokeKey) {
		t.Fatal("expected revoke to purge msgCache and authorCache after author resolution")
	}

	// DeleteForMe in a group with empty SenderJID recovers author from authorCache instead of me.JID.
	dfmKey := groupJID.String() + ":MSG-DFM-1"
	c.authorCache.Add(dfmKey, authorJID)
	c.handleDeleteForMeEvent(&events.DeleteForMe{
		ChatJID:   groupJID,
		MessageID: "MSG-DFM-1",
		IsFromMe:  false,
		Timestamp: time.Now(),
	})

	msgs = drainMessages(c.MessageChan)
	if len(msgs) != 1 || msgs[0].Type != EventPostDeleted || msgs[0].Post == nil || msgs[0].Post.TargetAuthorJID != authorJID {
		t.Fatalf("expected DeleteForMe TargetAuthorJID=%s from authorCache, got %+v", authorJID, msgs)
	}

	if c.authorCache.Contains(dfmKey) {
		t.Fatal("expected DeleteForMe to purge authorCache")
	}
}

func TestResolveEditExpirationPrecedence(t *testing.T) {
	c := New(Credentials{})
	groupID := "120363000777@g.us"

	// resolveEditExpiration prefers opts.Expiration > cached message TTL > current group timer.
	c.Users.SetGroup(&Group{ID: groupID, Title: "Secret", DisappearingTimer: 86400})
	c.cacheMessage(groupID+":MSG-ED-1", &ChatMessage{
		ID:               "MSG-ED-1",
		ConvID:           groupID,
		Timestamp:        time.Now().UnixMilli(),
		ExpiresInSeconds: 3600,
	})

	if got := c.resolveEditExpiration(groupID, true, "MSG-ED-1", SendOptions{Expiration: 900}); got != 900 {
		t.Fatalf("expected explicit opts.Expiration=900, got %d", got)
	}

	if got := c.resolveEditExpiration(groupID, true, "MSG-ED-1", SendOptions{}); got != 3600 {
		t.Fatalf("expected cached original ExpiresInSeconds=3600 over newer group timer, got %d", got)
	}

	if got := c.resolveEditExpiration(groupID, true, "MSG-ED-UNCACHED", SendOptions{}); got != 86400 {
		t.Fatalf("expected fallback group DisappearingTimer=86400 for uncached message, got %d", got)
	}
}

func TestLogoutPurgesWhoisNoResourceAndConcurrentWatchdogRace(t *testing.T) {
	c := New(Credentials{})
	alice := "15550000002@s.whatsapp.net"

	c.CacheUser(&User{JID: alice, PushName: "Alice"})
	c.Users.mu.Lock()
	c.Users.avatarURL[alice] = "https://example.test/a.jpg"
	c.Users.avatarCacheUntil[alice] = time.Now().Add(time.Minute)
	c.Users.infoCacheUntil[alice] = time.Now().Add(time.Minute)
	c.Users.presences[alice] = &Presence{Status: StatusOnline, VerifiedAt: time.Now().Unix()}
	c.Users.mu.Unlock()

	// Standalone UsersCache.Purge clears presences as well as contacts/avatar/info caches.
	c.Users.Purge()

	c.Users.mu.RLock()
	remainingWhois := len(c.Users.users) + len(c.Users.avatarURL) + len(c.Users.avatarCacheUntil) +
		len(c.Users.infoCacheUntil) + len(c.Users.presences)
	c.Users.mu.RUnlock()

	if remainingWhois != 0 {
		t.Fatalf("expected UsersCache.Purge to clear all maps including presences, remaining=%d", remainingWhois)
	}

	// Logout with done == nil (no active wa/cancel) still purges all LRU and WHOIS caches.
	c.CacheUser(&User{JID: alice, PushName: "Alice"})
	c.msgCache.Add(alice+":M2", cachedChatMessage{post: &ChatMessage{ID: "M2"}})
	c.Users.mu.Lock()
	c.Users.avatarURL[alice] = "https://example.test/b.jpg"
	c.Users.presences[alice] = &Presence{Status: StatusOnline, VerifiedAt: time.Now().Unix()}
	c.Users.mu.Unlock()

	err := c.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout(no resources) failed: %v", err)
	}

	if c.msgCache.Len() != 0 || len(c.Users.All()) != 0 {
		t.Fatalf("expected no-resource Logout to purge caches: msg=%d users=%d", c.msgCache.Len(), len(c.Users.All()))
	}

	// Concurrent startWatchdogIfCurrent vs Logout must never race/panic on sync.WaitGroup.
	for range 20 {
		runConcurrentWatchdogLogout(t, c)
	}
}

func runConcurrentWatchdogLogout(t *testing.T, c *Client) {
	t.Helper()

	loginCtx, cancel := context.WithCancel(t.Context())

	c.Lock()
	c.closing.Store(false)
	c.Ctx = loginCtx
	c.loginCancel = cancel
	gen := c.sessionGen
	c.Unlock()

	var wg sync.WaitGroup
	wg.Go(func() {
		_ = c.startWatchdogIfCurrent(gen, nil, 0, loginCtx)
	})
	wg.Go(func() {
		_ = c.Logout(t.Context())
	})
	wg.Wait()
}

func TestLogoutBlocksInFlightWhoisCacheWriteback(t *testing.T) {
	c := New(Credentials{})
	alice := "15550000002@s.whatsapp.net"
	loginCtx, cancel := context.WithCancel(t.Context())

	c.Lock()
	c.Ctx = loginCtx
	c.loginCancel = cancel
	c.Unlock()

	avatarStarted := make(chan struct{})
	infoStarted := make(chan struct{})
	release := make(chan struct{})

	c.fetchAvatarFunc = func(_ context.Context, _ types.JID) (*types.ProfilePictureInfo, error) {
		close(avatarStarted)
		<-release

		return &types.ProfilePictureInfo{URL: "https://example.test/late.jpg"}, nil
	}
	c.fetchUserInfoFunc = func(_ context.Context, jids []types.JID) (map[types.JID]types.UserInfo, error) {
		close(infoStarted)
		<-release

		return map[types.JID]types.UserInfo{jids[0]: {Status: "late about"}}, nil
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		_ = c.GetUserAvatarURL(t.Context(), alice)
	})
	wg.Go(func() {
		_ = c.RefreshUserInfo(t.Context(), alice)
	})

	<-avatarStarted
	<-infoStarted

	err := c.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout returned error: %v", err)
	}

	close(release)
	wg.Wait()

	c.Users.mu.RLock()
	leaked := len(c.Users.users) + len(c.Users.avatarURL) + len(c.Users.avatarCacheUntil) + len(c.Users.infoCacheUntil)
	c.Users.mu.RUnlock()

	if leaked != 0 {
		t.Fatalf("expected post-Logout WHOIS writebacks to be suppressed, leaked=%d", leaked)
	}
}
