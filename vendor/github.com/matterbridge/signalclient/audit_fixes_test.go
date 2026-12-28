//go:build signal

package signalclient

import (
	"context"
	"encoding/base64"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/mautrix-signal/pkg/libsignalgo"
	"go.mau.fi/mautrix-signal/pkg/signalmeow"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/events"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/protobuf/signalpb"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/store"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/types"

	"github.com/google/uuid"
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

func TestQueueGroupFetchAsyncCoalesced(t *testing.T) {
	c := New(Credentials{})

	sessionCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	c.Lock()
	c.Ctx = sessionCtx
	c.loginCancel = cancel
	c.Unlock()

	fetch1Started := make(chan struct{})
	releaseFetch1 := make(chan struct{})

	var (
		fetchCalls atomic.Int32
		hasDL      atomic.Bool
	)

	c.fetchGroupFunc = func(ctx context.Context, groupID string) (*Group, error) {
		if _, ok := ctx.Deadline(); ok {
			hasDL.Store(true)
		}

		n := fetchCalls.Add(1)
		if n == 1 {
			close(fetch1Started)
			<-releaseFetch1
		}

		return &Group{
			ID:       groupID,
			Title:    "Group " + groupID,
			Revision: uint32(n), //nolint:gosec // Small positive test counter.
			Members:  []string{"11111111-2222-3333-4444-555555555555"},
		}, nil
	}

	sender1 := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	sender2 := uuid.MustParse("22222222-3333-4444-5555-666666666666")

	// handleChatEvent must return immediately without blocking on FetchGroup.
	c.handleChatEvent(&events.ChatEvent{
		Info: events.MessageInfo{Sender: sender1, ChatID: "grp-change"},
		Event: &signalpb.DataMessage{
			Timestamp: new(uint64(1700000000001)),
			GroupV2:   &signalpb.GroupContextV2{GroupChange: []byte{1}},
		},
	})

	select {
	case <-fetch1Started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for async FetchGroup #1")
	}

	// Second GroupChange while #1 is in flight coalesces into one follow-up fetch.
	c.handleChatEvent(&events.ChatEvent{
		Info: events.MessageInfo{Sender: sender2, ChatID: "grp-change"},
		Event: &signalpb.DataMessage{
			Timestamp: new(uint64(1700000000002)),
			GroupV2:   &signalpb.GroupContextV2{GroupChange: []byte{2}},
		},
	})

	close(releaseFetch1)

	updates := collectGroupUpdates(t, c.MessageChan, 2)

	if !hasDL.Load() {
		t.Fatal("expected async FetchGroup context to carry a deadline")
	}

	if updates[0].UserID != sender1.String() || updates[1].UserID != sender2.String() {
		t.Fatalf("unexpected group update actors: %q, %q", updates[0].UserID, updates[1].UserID)
	}

	_ = c.Logout(t.Context())
}

func TestQueueGroupFetchUncachedDiscovery(t *testing.T) {
	c := New(Credentials{})

	sessionCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	c.Lock()
	c.Ctx = sessionCtx
	c.loginCancel = cancel
	c.Unlock()

	sender := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	c.fetchGroupFunc = func(_ context.Context, groupID string) (*Group, error) {
		return &Group{
			ID:      groupID,
			Title:   "Offline Group",
			Members: []string{sender.String()},
		}, nil
	}

	// Regular message for an uncached group (no GroupChange bytes) triggers discovery.
	c.handleChatEvent(&events.ChatEvent{
		Info: events.MessageInfo{Sender: sender, ChatID: "grp-offline"},
		Event: &signalpb.DataMessage{
			Timestamp: new(uint64(1700000000003)),
			Body:      new("hello offline group"),
			GroupV2:   &signalpb.GroupContextV2{},
		},
	})

	updates := collectGroupUpdates(t, c.MessageChan, 1)
	if updates[0].ConvID != "grp-offline" || c.GetGroup("grp-offline") == nil {
		t.Fatalf("expected discovered group grp-offline to be emitted and cached, got %#v", updates[0])
	}

	_ = c.Logout(t.Context())
}

func collectGroupUpdates(t *testing.T, ch <-chan *Message, count int) []*Message {
	var updates []*Message

	deadline := time.After(2 * time.Second)

	for len(updates) < count {
		select {
		case msg := <-ch:
			if msg.Type == EventGroupUpdate {
				updates = append(updates, msg)
			}
		case <-deadline:
			t.Fatalf("expected %d EventGroupUpdate events, got %d", count, len(updates))
		}
	}

	return updates
}

func TestQueueGroupFetchErrorCooldownAndLogoutWait(t *testing.T) {
	c := New(Credentials{})

	sessionCtx, cancel := context.WithCancel(t.Context())

	c.Lock()
	c.Ctx = sessionCtx
	c.loginCancel = cancel
	c.Unlock()

	var attempts atomic.Int32

	firstDone := make(chan struct{}, 1)
	secondStarted := make(chan struct{})
	secondCanceled := make(chan struct{})

	c.fetchGroupFunc = func(ctx context.Context, _ string) (*Group, error) {
		n := attempts.Add(1)
		if n == 1 {
			firstDone <- struct{}{}

			return nil, errors.New("transient failure")
		}

		close(secondStarted)
		<-ctx.Done()
		close(secondCanceled)

		return nil, ctx.Err()
	}

	// First uncached probe fails and sets cooldown.
	c.queueGroupFetch("grp-err", "aci-1", false)

	select {
	case <-firstDone:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first fetch attempt")
	}

	// Wait until worker finishes recording the cooldown.
	for range 100 {
		c.groupFetchMu.Lock()
		_, busy := c.groupFetchInFlight["grp-err"]
		_, cooled := c.groupFetchErrUntil["grp-err"]
		c.groupFetchMu.Unlock()

		if !busy && cooled {
			break
		}

		time.Sleep(5 * time.Millisecond)
	}

	// Non-GroupChange probe during cooldown is suppressed.
	c.queueGroupFetch("grp-err", "aci-1", false)

	if attempts.Load() != 1 {
		t.Fatalf("expected cooldown to suppress probe, got %d attempts", attempts.Load())
	}

	// Explicit GroupChange bypasses cooldown and is canceled + awaited by Logout.
	c.queueGroupFetch("grp-err", "aci-2", true)

	select {
	case <-secondStarted:
	case <-time.After(time.Second):
		t.Fatal("expected explicit GroupChange to bypass cooldown")
	}

	err := c.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	select {
	case <-secondCanceled:
	default:
		t.Fatal("expected Logout to cancel and await in-flight FetchGroup before returning")
	}
}

func TestSyncContactsTrackedAndCanceledByLogout(t *testing.T) {
	c := New(Credentials{})

	sessionCtx, cancel := context.WithCancel(t.Context())

	c.Lock()
	c.Ctx = sessionCtx
	c.loginCancel = cancel
	c.Unlock()

	started := make(chan struct{})
	finished := make(chan struct{})

	var calls atomic.Int32

	c.storageSyncFunc = func(ctx context.Context) {
		calls.Add(1)
		close(started)
		<-ctx.Done()
		close(finished)
	}

	// Caller ctx is uncanceled; session logout must still cancel StorageSync and await it.
	syncDone := make(chan struct{})

	go func() {
		c.SyncContacts(context.Background())
		close(syncDone)
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for StorageSync to start")
	}

	err := c.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	select {
	case <-finished:
	default:
		t.Fatal("Logout returned before tracked StorageSync exited")
	}

	select {
	case <-syncDone:
	case <-time.After(time.Second):
		t.Fatal("SyncContacts did not exit after Logout")
	}

	// Post-Logout SyncContacts is a no-op.
	c.SyncContacts(t.Context())

	if calls.Load() != 1 {
		t.Fatalf("expected post-Logout SyncContacts to be skipped, got %d calls", calls.Load())
	}
}

func TestHandleDeleteForMeTimestampNotDroppedAsOwnEcho(t *testing.T) {
	c := New(Credentials{})
	ownACI := "11111111-2222-3333-4444-555555555555"
	rawGroupID := []byte("test-group-id")
	convID := base64.StdEncoding.EncodeToString(rawGroupID)

	c.User = &User{ACI: ownACI, Me: true}

	origTS := uint64(time.Now().Add(-5 * time.Second).UnixMilli()) //nolint:gosec // Positive Unix millisecond timestamp.
	c.sentCache.Add(sentCacheKey(convID, origTS), struct{}{})
	c.CacheMessage(&ChatMessage{
		Timestamp: origTS,
		ConvID:    convID,
		IsGroup:   true,
		SenderACI: ownACI,
		Text:      "sent from matterircd",
	})

	// Explicit envelope timestamp distinct from origTS.
	c.handleDeleteForMe(&events.DeleteForMe{
		Timestamp: origTS + 500,
		SyncMessage_DeleteForMe: &signalpb.SyncMessage_DeleteForMe{
			MessageDeletes: []*signalpb.SyncMessage_DeleteForMe_MessageDeletes{{
				Conversation: &signalpb.ConversationIdentifier{
					Identifier: &signalpb.ConversationIdentifier_ThreadGroupId{ThreadGroupId: rawGroupID},
				},
				Messages: []*signalpb.AddressableMessage{{
					SentTimestamp: new(origTS),
					Author:        &signalpb.AddressableMessage_AuthorServiceId{AuthorServiceId: ownACI},
				}},
			}},
		},
	})

	msg := <-c.MessageChan
	if msg.Type != EventPostDeleted || msg.Post == nil {
		t.Fatalf("expected EventPostDeleted, got %#v", msg)
	}

	if msg.Post.TargetTimestamp != origTS {
		t.Fatalf("TargetTimestamp = %d, want %d", msg.Post.TargetTimestamp, origTS)
	}

	if msg.Post.Timestamp != origTS+500 {
		t.Fatalf("Timestamp = %d, want %d", msg.Post.Timestamp, origTS+500)
	}

	if c.IsOwnMessageEcho(convID, msg.Post.Timestamp) {
		t.Fatal("DeleteForMe post.Timestamp must not match original sentCache entry")
	}

	if c.GetCachedMessage(convID, ownACI, origTS) != nil {
		t.Fatal("expected DeleteForMe to evict original cached message")
	}

	// Zero or colliding envelope timestamp synthesizes a distinct delete timestamp.
	c.handleDeleteForMe(&events.DeleteForMe{
		Timestamp: 0,
		SyncMessage_DeleteForMe: &signalpb.SyncMessage_DeleteForMe{
			MessageDeletes: []*signalpb.SyncMessage_DeleteForMe_MessageDeletes{{
				Conversation: &signalpb.ConversationIdentifier{
					Identifier: &signalpb.ConversationIdentifier_ThreadGroupId{ThreadGroupId: rawGroupID},
				},
				Messages: []*signalpb.AddressableMessage{{
					SentTimestamp: new(origTS),
					Author:        &signalpb.AddressableMessage_AuthorServiceId{AuthorServiceId: ownACI},
				}},
			}},
		},
	})

	msg2 := <-c.MessageChan
	if msg2.Post.Timestamp == origTS || msg2.Post.Timestamp == 0 {
		t.Fatalf("expected synthesized Timestamp != origTS (%d), got %d", origTS, msg2.Post.Timestamp)
	}

	if c.IsOwnMessageEcho(convID, msg2.Post.Timestamp) {
		t.Fatal("synthesized DeleteForMe Timestamp must not match sentCache")
	}
}

func TestConnCallbacksSerializedAndLogoutSafe(t *testing.T) {
	c := New(Credentials{})

	var (
		mu       sync.Mutex
		order    []string
		firstIn  = make(chan struct{})
		release  = make(chan struct{})
		allDone  = make(chan struct{})
		seenDisc atomic.Int32
	)

	c.OnDisconnect = func(_ error) {
		n := seenDisc.Add(1)
		if n == 1 {
			close(firstIn)
			<-release
		}

		mu.Lock()

		order = append(order, "disconnect")
		done := len(order) == 3

		mu.Unlock()

		if done {
			close(allDone)
		}
	}

	c.OnConnect = func() {
		mu.Lock()

		order = append(order, "connect")

		mu.Unlock()
	}

	ctx := t.Context()
	c.handleConnectionStatus(ctx, signalmeow.SignalConnectionStatus{Event: signalmeow.SignalConnectionEventDisconnected})

	select {
	case <-firstIn:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first OnDisconnect")
	}

	// Queue rapid connect -> disconnect while first OnDisconnect is still running.
	c.handleConnectionStatus(ctx, signalmeow.SignalConnectionStatus{Event: signalmeow.SignalConnectionEventConnected})
	c.handleConnectionStatus(ctx, signalmeow.SignalConnectionStatus{Event: signalmeow.SignalConnectionEventDisconnected})

	close(release)

	select {
	case <-allDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for serialized callbacks")
	}

	mu.Lock()
	gotOrder := slices.Clone(order)
	mu.Unlock()

	wantOrder := []string{"disconnect", "connect", "disconnect"}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("callback order = %v, want %v", gotOrder, wantOrder)
	}

	// Fatal ErrAuthExpired callback is preserved even when handleSessionLoggedOut triggers Logout.
	fatalCh := make(chan error, 1)
	c2 := New(Credentials{})
	c2.OnDisconnect = func(err error) {
		fatalCh <- err
	}

	c2.handleSessionLoggedOut(errors.New("unlinked"))

	select {
	case err := <-fatalCh:
		if !errors.Is(err, ErrAuthExpired) {
			t.Fatalf("expected ErrAuthExpired, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fatal OnDisconnect callback")
	}
}

func newTestGroupMutationClient(ownACI, otherACI string) *Client {
	c := New(Credentials{})
	c.User = &User{ACI: ownACI, Me: true}
	c.CacheGroup(&Group{ID: "grp-1", Title: "Ops", Description: "old", Members: []string{ownACI}})

	currentTitle := "Ops"
	currentDesc := "old"
	currentMembers := []string{ownACI}

	c.updateGroupFunc = func(_ context.Context, _ string, change *signalmeow.GroupChange) error {
		if change.ModifyTitle != nil {
			currentTitle = *change.ModifyTitle
		}

		if change.ModifyDescription != nil {
			currentDesc = *change.ModifyDescription
		}

		if len(change.AddPendingMembers) > 0 || len(change.AddMembers) > 0 {
			currentMembers = []string{ownACI, otherACI}
		}

		if len(change.DeleteMembers) > 0 {
			currentMembers = []string{ownACI}
		}

		return nil
	}

	c.fetchGroupFunc = func(_ context.Context, groupID string) (*Group, error) {
		return &Group{
			ID:          groupID,
			Title:       currentTitle,
			Description: currentDesc,
			Members:     slices.Clone(currentMembers),
		}, nil
	}

	return c
}

func TestApplyGroupChangeEmitsEventGroupUpdateExceptLeave(t *testing.T) {
	ownACI := "11111111-2222-3333-4444-555555555555"
	otherACI := "22222222-3333-4444-5555-666666666666"
	c := newTestGroupMutationClient(ownACI, otherACI)

	err := c.UpdateGroupDescription(t.Context(), "grp-1", "new topic")
	if err != nil {
		t.Fatalf("UpdateGroupDescription failed: %v", err)
	}

	msg := <-c.MessageChan
	if msg.Type != EventGroupUpdate || msg.Group == nil || msg.Group.Description != "new topic" || msg.UserID != ownACI {
		t.Fatalf("unexpected UpdateGroupDescription event: %#v", msg)
	}

	err = c.InviteToGroup(t.Context(), "grp-1", otherACI)
	if err != nil {
		t.Fatalf("InviteToGroup failed: %v", err)
	}

	msg = <-c.MessageChan
	if msg.Type != EventGroupUpdate || !slices.Contains(msg.Group.Members, otherACI) {
		t.Fatalf("unexpected InviteToGroup event: %#v", msg)
	}

	err = c.RemoveFromGroup(t.Context(), "grp-1", otherACI)
	if err != nil {
		t.Fatalf("RemoveFromGroup failed: %v", err)
	}

	msg = <-c.MessageChan
	if msg.Type != EventGroupUpdate || slices.Contains(msg.Group.Members, otherACI) {
		t.Fatalf("unexpected RemoveFromGroup event: %#v", msg)
	}

	err = c.LeaveGroup(t.Context(), "grp-1")
	if err != nil {
		t.Fatalf("LeaveGroup failed: %v", err)
	}

	if c.GetGroup("grp-1") != nil || len(c.MessageChan) != 0 {
		t.Fatalf("expected LeaveGroup to clear cache without EventGroupUpdate (len=%d)", len(c.MessageChan))
	}
}

func TestLogoutPurgesCachesAndDisappearingMessageTTL(t *testing.T) {
	c := New(Credentials{})
	ownACI := "11111111-2222-3333-4444-555555555555"

	c.User = &User{ACI: ownACI, PhoneNumber: "+15550100000", Username: "me.01", Me: true}
	c.CacheUser(c.User)

	model := signalGroupToModel(&signalmeow.Group{
		GroupIdentifier:              types.GroupIdentifier("grp-ttl"),
		Title:                        "Secret",
		DisappearingMessagesDuration: 60,
		Members:                      []*signalmeow.GroupMember{{ACI: uuid.MustParse(ownACI)}},
	})
	if model == nil || model.DisappearingMessagesDuration != 60 {
		t.Fatalf("expected DisappearingMessagesDuration=60, got %#v", model)
	}

	c.CacheGroup(model)

	// Offline already-expired disappearing message is not cached.
	expiredTS := uint64(time.Now().Add(-2 * time.Minute).UnixMilli()) //nolint:gosec // Positive Unix millisecond timestamp.
	c.CacheMessage(&ChatMessage{
		Timestamp:        expiredTS,
		ConvID:           "grp-ttl",
		IsGroup:          true,
		SenderACI:        ownACI,
		Text:             "already gone",
		ExpiresInSeconds: 60,
	})

	if c.GetCachedMessage("grp-ttl", ownACI, expiredTS) != nil {
		t.Fatal("expected already-expired offline message not to be cached")
	}

	// Outbound group message inherits group's DisappearingMessagesDuration into ExpireTimer and msgCache.
	liveTS := uint64(time.Now().UnixMilli()) //nolint:gosec // Positive Unix millisecond timestamp.
	opts := SendOptions{ExpiresInSeconds: c.groupExpireTimer("grp-ttl")}
	dm := buildDataMessage("ephemeral", liveTS, opts)

	if dm.GetExpireTimer() != 60 {
		t.Fatalf("dm.ExpireTimer = %d, want 60", dm.GetExpireTimer())
	}

	c.cacheOutbound("grp-ttl", true, liveTS, "ephemeral", opts)
	c.sentCache.Add(sentCacheKey("grp-ttl", liveTS), struct{}{})
	c.markPostedEmitted("grp-ttl", ownACI, liveTS)
	c.recordGroupFetchError("grp-err")

	cached := c.GetCachedMessage("grp-ttl", ownACI, liveTS)
	if cached == nil || cached.ExpiresInSeconds != 60 {
		t.Fatalf("expected cached outbound disappearing message with TTL=60, got %#v", cached)
	}

	err := c.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	if c.Me() != nil || len(c.GetUsers()) != 0 || len(c.GetGroups()) != 0 {
		t.Fatal("expected Logout to purge User, Users, and Groups")
	}

	if c.GetCachedMessage("grp-ttl", ownACI, liveTS) != nil || c.IsOwnMessageEcho("grp-ttl", liveTS) {
		t.Fatal("expected Logout to purge msgCache and sentCache")
	}

	if c.emittedPostedCache.Len() != 0 {
		t.Fatal("expected Logout to purge emittedPostedCache")
	}

	c.groupFetchMu.Lock()
	errEntries := len(c.groupFetchErrUntil)
	c.groupFetchMu.Unlock()

	if errEntries != 0 {
		t.Fatalf("expected Logout to purge groupFetchErrUntil, got %d", errEntries)
	}
}

func TestQueueGroupFetchRevisionBumpWithoutGroupChange(t *testing.T) {
	c := New(Credentials{})

	sessionCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	c.Lock()
	c.Ctx = sessionCtx
	c.loginCancel = cancel
	c.Unlock()

	sender := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	c.CacheGroup(&Group{
		ID:       "grp-rev",
		Title:    "Old Title",
		Revision: 1,
		Members:  []string{sender.String()},
	})

	c.fetchGroupFunc = func(_ context.Context, groupID string) (*Group, error) {
		return &Group{
			ID:                           groupID,
			Title:                        "New Title",
			Revision:                     2,
			DisappearingMessagesDuration: 120,
			Members:                      []string{sender.String()},
		}, nil
	}

	// Regular DataMessage with a higher GroupV2 revision (no GroupChange bytes) refreshes cached Group.
	c.handleChatEvent(&events.ChatEvent{
		Info: events.MessageInfo{Sender: sender, ChatID: "grp-rev"},
		Event: &signalpb.DataMessage{
			Timestamp: new(uint64(1700000000100)),
			Body:      new("hi"),
			GroupV2:   &signalpb.GroupContextV2{Revision: new(uint32(2))},
		},
	})

	updates := collectGroupUpdates(t, c.MessageChan, 1)
	if updates[0].Group == nil || updates[0].Group.Revision != 2 || updates[0].Group.DisappearingMessagesDuration != 120 {
		t.Fatalf("expected refreshed revision 2 with TTL 120, got %#v", updates[0].Group)
	}

	got := c.GetGroup("grp-rev")
	if got == nil || got.Title != "New Title" || got.DisappearingMessagesDuration != 120 {
		t.Fatalf("expected cached group to be updated, got %#v", got)
	}

	_ = c.Logout(t.Context())
}

func TestApplyGroupChangeForbiddenRemovesGroup(t *testing.T) {
	ownACI := "11111111-2222-3333-4444-555555555555"
	c := New(Credentials{})
	c.User = &User{ACI: ownACI, Me: true}
	c.CacheGroup(&Group{ID: "grp-kick", Title: "Ops", Members: []string{ownACI}})

	c.updateGroupFunc = func(_ context.Context, _ string, _ *signalmeow.GroupChange) error {
		return nil
	}
	c.fetchGroupFunc = func(_ context.Context, _ string) (*Group, error) {
		return nil, signalmeow.AuthorizationFailedError
	}

	err := c.RemoveFromGroup(t.Context(), "grp-kick", ownACI)
	if err != nil {
		t.Fatalf("RemoveFromGroup failed: %v", err)
	}

	if c.GetGroup("grp-kick") != nil {
		t.Fatal("expected 403 FetchGroup after RemoveFromGroup to evict group from cache")
	}

	msg := <-c.MessageChan
	if msg.Type != EventGroupUpdate || msg.Group == nil || slices.Contains(msg.Group.Members, ownACI) || msg.UserID != ownACI {
		t.Fatalf("expected self-removal EventGroupUpdate, got %#v", msg)
	}
}

func TestRefreshUserProfileTrackedAndBlockedOnLogout(t *testing.T) {
	c := New(Credentials{})

	sessionCtx, cancel := context.WithCancel(t.Context())

	c.Lock()
	c.Ctx = sessionCtx
	c.loginCancel = cancel
	c.Unlock()

	targetACI := "22222222-3333-4444-5555-666666666666"
	started := make(chan struct{})
	exited := make(chan struct{})

	c.fetchProfileFunc = func(ctx context.Context, _ uuid.UUID, _ time.Duration) (*types.Profile, error) {
		close(started)
		<-ctx.Done()
		close(exited)

		return &types.Profile{Name: "ShouldNotCache", About: "stale"}, nil
	}

	profileDone := make(chan *User, 1)

	go func() {
		profileDone <- c.RefreshUserProfile(context.Background(), targetACI)
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for RefreshUserProfile to start")
	}

	err := c.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	select {
	case <-exited:
	default:
		t.Fatal("Logout returned before tracked RefreshUserProfile exited")
	}

	<-profileDone

	if c.GetUser(targetACI) != nil {
		t.Fatal("expected Users cache to stay empty after Logout")
	}
}

func TestConnCallbackBlockedDoesNotDeadlockLogout(t *testing.T) {
	c := New(Credentials{})

	blocked := make(chan struct{})
	release := make(chan struct{})

	c.OnConnect = func() {
		close(blocked)
		<-release
	}

	c.handleConnectionStatus(t.Context(), signalmeow.SignalConnectionStatus{
		Event: signalmeow.SignalConnectionEventConnected,
	})

	select {
	case <-blocked:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for OnConnect to start")
	}

	logoutDone := make(chan struct{})

	go func() {
		_ = c.Logout(t.Context())

		close(logoutDone)
	}()

	select {
	case <-logoutDone:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("Logout deadlocked while OnConnect callback was blocked")
	}

	close(release)
}

func TestResolveEditExpireTimerAndFutureTimestampClamp(t *testing.T) {
	ownACI := "11111111-2222-3333-4444-555555555555"
	peerACI := "22222222-3333-4444-5555-666666666666"
	c := New(Credentials{})
	c.User = &User{ACI: ownACI, Me: true}
	c.CacheGroup(&Group{ID: "grp-1", Title: "Ops", DisappearingMessagesDuration: 90, Members: []string{ownACI}})

	nowTS := uint64(time.Now().UnixMilli()) //nolint:gosec // Positive Unix millisecond timestamp.
	c.CacheMessage(&ChatMessage{
		Timestamp:        nowTS,
		ConvID:           peerACI,
		IsGroup:          false,
		SenderACI:        ownACI,
		Text:             "dm secret",
		ExpiresInSeconds: 45,
	})

	if got := c.resolveEditExpireTimer("grp-1", true, nowTS); got != 90 {
		t.Fatalf("group edit timer = %d, want 90", got)
	}

	if got := c.resolveEditExpireTimer(peerACI, false, nowTS); got != 45 {
		t.Fatalf("DM edit timer = %d, want 45", got)
	}

	// Future sender timestamp clamps expiry base to now instead of extending TTL.
	futureTS := uint64(time.Now().Add(10 * time.Minute).UnixMilli()) //nolint:gosec // Positive Unix millisecond timestamp.
	exp := messageExpiry(futureTS, 30)
	maxAllowed := time.Now().Add(35 * time.Second)

	if exp.After(maxAllowed) {
		t.Fatalf("future timestamp extended expiry to %s (max %s)", exp, maxAllowed)
	}
}

func TestACIFoundPromotesPNIStubWithoutShadowingOrDuplication(t *testing.T) {
	c := New(Credentials{})
	pniUUID := uuid.MustParse("33333333-4444-5555-6666-777777777777")
	aciUUID := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	pni := pniUUID.String()
	aci := aciUUID.String()

	// Seed a PNI-keyed stub learned before ACIFound.
	c.CacheUser(&User{ACI: pni, PhoneNumber: "+15550100111"})

	c.handleSignalEvent(&events.ACIFound{
		PNI: libsignalgo.NewPNIServiceID(pniUUID),
		ACI: libsignalgo.NewACIServiceID(aciUUID),
	})

	users := c.GetUsers()
	if len(users) != 1 {
		t.Fatalf("expected 1 canonical user after ACIFound, got %d: %#v", len(users), users)
	}

	if users[0].ACI != aci || users[0].PNI != pni || users[0].PhoneNumber != "+15550100111" {
		t.Fatalf("unexpected promoted user: %#v", users[0])
	}

	// Looking up by PNI must resolve via pniToACI to the canonical ACI entry (not a stale PNI stub).
	byPNI := c.GetUser(pni)
	if byPNI == nil || byPNI.ACI != aci || byPNI.PNI != pni {
		t.Fatalf("GetUser(pni) = %#v, want canonical ACI %s", byPNI, aci)
	}

	select {
	case msg := <-c.MessageChan:
		if msg.Type != EventContactUpdate {
			t.Fatalf("expected EventContactUpdate, got %s", msg.Type)
		}
	default:
		t.Fatal("expected ACIFound promotion to emit EventContactUpdate")
	}

	// Repeating ACIFound for an already-bound (PNI, ACI) is idempotent and emits no EventContactUpdate.
	c.handleSignalEvent(&events.ACIFound{
		PNI: libsignalgo.NewPNIServiceID(pniUUID),
		ACI: libsignalgo.NewACIServiceID(aciUUID),
	})

	if len(c.MessageChan) != 0 {
		t.Fatalf("expected duplicate ACIFound to be idempotent, got %d events", len(c.MessageChan))
	}
}

func TestCacheUserCleansUpPNIStubAndStaleAliases(t *testing.T) {
	c := New(Credentials{})
	pni := "44444444-5555-6666-7777-888888888888"
	aci := "22222222-3333-4444-5555-666666666666"

	c.CacheUser(&User{ACI: pni, PhoneNumber: "+15550100222", Username: "old.bob"})
	c.CacheUser(&User{ACI: aci, PNI: pni, PhoneNumber: "+15550100333", Username: "new.bob", ProfileName: "Bob"})

	if len(c.GetUsers()) != 1 {
		t.Fatalf("expected 1 total user after CacheUser PNI cleanup, got %d", len(c.GetUsers()))
	}

	bob := c.GetUser(pni)
	if bob == nil || bob.ACI != aci || bob.PhoneNumber != "+15550100333" || bob.ProfileName != "Bob" {
		t.Fatalf("unexpected migrated Bob: %#v", bob)
	}

	c.Users.mu.RLock()
	_, stalePhone := c.Users.phoneToACI["+15550100222"]
	_, staleUsername := c.Users.usernameToID["old.bob"]
	c.Users.mu.RUnlock()

	if stalePhone || staleUsername {
		t.Fatalf("expected stale PNI stub aliases to be removed (phone=%v username=%v)", stalePhone, staleUsername)
	}
}

func TestSyncGroupsAndRefreshGroupsHonorCtxCancel(t *testing.T) {
	c := New(Credentials{})
	c.CacheGroup(&Group{ID: "grp-1", Title: "One"})
	c.CacheGroup(&Group{ID: "grp-2", Title: "Two"})
	c.CacheGroup(&Group{ID: "grp-3", Title: "Three"})

	ctx, cancel := context.WithCancel(t.Context())

	var calls atomic.Int32

	c.fetchGroupFunc = func(_ context.Context, groupID string) (*Group, error) {
		calls.Add(1)
		cancel()

		return nil, context.Canceled
	}

	c.RefreshGroups(ctx)

	if calls.Load() != 1 {
		t.Fatalf("expected RefreshGroups to stop after ctx cancel (1 call), got %d", calls.Load())
	}

	if len(c.MessageChan) != 0 {
		t.Fatalf("expected no events after canceled RefreshGroups, got %d", len(c.MessageChan))
	}

	// Pre-canceled context makes zero FetchGroup calls for both SyncGroups and RefreshGroups.
	c.SyncGroups(ctx)
	c.RefreshGroups(ctx)

	if calls.Load() != 1 {
		t.Fatalf("expected pre-canceled calls to skip FetchGroup, got %d", calls.Load())
	}
}

func TestRefreshGroupsTrackedAndCanceledByLogout(t *testing.T) {
	c := New(Credentials{})

	sessionCtx, cancel := context.WithCancel(t.Context())

	c.Lock()
	c.Ctx = sessionCtx
	c.loginCancel = cancel
	c.Unlock()

	c.CacheGroup(&Group{ID: "grp-1", Title: "One"})

	started := make(chan struct{})
	exited := make(chan struct{})

	c.fetchGroupFunc = func(ctx context.Context, _ string) (*Group, error) {
		close(started)
		<-ctx.Done()
		close(exited)

		return nil, ctx.Err()
	}

	refreshDone := make(chan struct{})

	go func() {
		c.RefreshGroups(context.Background())
		close(refreshDone)
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for RefreshGroups to start")
	}

	err := c.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	select {
	case <-exited:
	default:
		t.Fatal("Logout returned before tracked RefreshGroups exited")
	}

	select {
	case <-refreshDone:
	case <-time.After(time.Second):
		t.Fatal("RefreshGroups did not exit after Logout")
	}
}

func TestSyncGroupsStopsMidLoopOnCtxCancel(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "signal.db")
	aciUUID := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	aci := aciUUID.String()

	c := New(Credentials{StatePath: statePath})

	rawDB, container, err := c.openStore(t.Context(), statePath)
	if err != nil {
		t.Fatalf("openStore failed: %v", err)
	}
	defer rawDB.Close()

	idKeyPair, err := libsignalgo.GenerateIdentityKeyPair()
	if err != nil {
		t.Fatalf("GenerateIdentityKeyPair failed: %v", err)
	}

	err = container.PutDevice(t.Context(), &store.DeviceData{
		ACI:                aciUUID,
		ACIIdentityKeyPair: idKeyPair,
		Number:             "+15550100000",
	})
	if err != nil {
		t.Fatalf("PutDevice failed: %v", err)
	}

	for _, gid := range []string{"grp-1", "grp-2", "grp-3"} {
		_, err = rawDB.ExecContext(t.Context(), `INSERT INTO signalmeow_groups (account_id, group_identifier, master_key) VALUES (?, ?, ?)`, aci, gid, "k")
		if err != nil {
			t.Fatalf("insert group %s failed: %v", gid, err)
		}
	}

	c.Lock()
	c.rawDB = rawDB
	c.User = &User{ACI: aci, Me: true}
	c.Unlock()

	ctx, cancel := context.WithCancel(t.Context())

	var calls atomic.Int32

	c.fetchGroupFunc = func(_ context.Context, _ string) (*Group, error) {
		calls.Add(1)
		cancel()

		return nil, context.Canceled
	}

	c.SyncGroups(ctx)

	if calls.Load() != 1 {
		t.Fatalf("expected SyncGroups to stop after first canceled group (1 call), got %d", calls.Load())
	}
}

func TestLoginRespectsSessionLockBeforeVerifyAndStart(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "signal.db")
	aci := uuid.MustParse("11111111-2222-3333-4444-555555555555")

	setupClient := New(Credentials{StatePath: statePath})

	rawDB, container, err := setupClient.openStore(t.Context(), statePath)
	if err != nil {
		t.Fatalf("openStore failed: %v", err)
	}

	idKeyPair, err := libsignalgo.GenerateIdentityKeyPair()
	if err != nil {
		_ = rawDB.Close()

		t.Fatalf("GenerateIdentityKeyPair failed: %v", err)
	}

	err = container.PutDevice(t.Context(), &store.DeviceData{
		ACI:                aci,
		ACIIdentityKeyPair: idKeyPair,
		Number:             "+15550100000",
	})
	if err != nil {
		_ = rawDB.Close()

		t.Fatalf("PutDevice failed: %v", err)
	}

	err = saveDevicePassword(t.Context(), rawDB, aci.String(), "secret-pass")
	if err != nil {
		_ = rawDB.Close()

		t.Fatalf("saveDevicePassword failed: %v", err)
	}

	_ = rawDB.Close()

	// Holding the exclusive session lock blocks Login with ErrSessionLocked.
	lock, err := acquireSessionLock(statePath, aci.String())
	if err != nil {
		t.Fatalf("acquireSessionLock failed: %v", err)
	}

	loginClient := New(Credentials{
		StatePath: statePath,
		Account:   aci.String(),
		Password:  "wrong-pass",
	})

	err = loginClient.Login(t.Context())
	if !errors.Is(err, ErrSessionLocked) {
		lock.Release()
		t.Fatalf("expected ErrSessionLocked while lock is held, got %v", err)
	}

	lock.Release()

	// Once released, Login acquires the lock, reloads DeviceData under lock, and reaches password verification.
	err = loginClient.Login(t.Context())
	if !errors.Is(err, ErrInvalidPassword) {
		t.Fatalf("expected ErrInvalidPassword after lock release and device reload, got %v", err)
	}
}
