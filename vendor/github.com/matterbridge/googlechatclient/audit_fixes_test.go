package googlechatclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type auditRoundTripFunc func(*http.Request) (*http.Response, error)

func (f auditRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newAuditTestClient(fn auditRoundTripFunc) *Client {
	c := New(Credentials{})
	c.httpClient = &http.Client{Transport: fn}

	return c
}

func TestWebChannelWatchdogNotStalledBySlowKeepalive(t *testing.T) {
	pingStarted := make(chan struct{})
	releasePing := make(chan struct{})

	c := newAuditTestClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/webchannel/events_encoded" {
			close(pingStarted)

			select {
			case <-releasePing:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}

		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(nil)),
		}, nil
	})

	sess := &webChannelSession{sid: "SID-SLOW-KEEPALIVE"}
	sess.rid.Store(1)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		clockMu   sync.Mutex
		clockRead = make(chan struct{}, 8)
		now       = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	)

	nowFn := func() time.Time {
		clockMu.Lock()
		tVal := now
		clockMu.Unlock()

		clockRead <- struct{}{}

		return tVal
	}

	c.lastWsActivity.Store(now.UnixNano())

	pingCh := make(chan time.Time, 1)
	watchCh := make(chan time.Time)
	errCh := make(chan error, 1)

	var wg sync.WaitGroup

	wg.Go(func() {
		c.runWebChannelKeepaliveLoop(ctx, cancel, sess, pingCh, errCh)
	})

	wg.Go(func() {
		c.runWebChannelWatchdogLoop(ctx, cancel, watchCh, nowFn, errCh)
	})

	// Wait for watchdog loop to capture initial prevWall before advancing the clock.
	<-clockRead

	// Trigger a slow keepalive ping that blocks > 15s (which previously stalled
	// the shared select loop and triggered a false wall-clock jump abort).
	pingCh <- now

	<-pingStarted

	// Watchdog ticks advance normally at 30s intervals in its own goroutine while
	// keepalive is still blocked in HTTP I/O.
	for range 3 {
		clockMu.Lock()
		now = now.Add(webChannelWatchdogIntvl)
		tickTime := now
		clockMu.Unlock()

		c.lastWsActivity.Store(tickTime.UnixNano())

		watchCh <- tickTime

		<-clockRead
	}

	close(releasePing)

	// Confirm the keepalive goroutine finishes ping + heartbeat cleanly.
	time.Sleep(20 * time.Millisecond)

	select {
	case err := <-errCh:
		t.Fatalf("unexpected watchdog/keepalive abort during slow ping: %v", err)
	default:
	}

	if ctx.Err() != nil {
		t.Fatalf("expected session context to remain active, got %v", ctx.Err())
	}

	cancel()
	wg.Wait()
}

func TestWebChannelWatchdogDetectsSuspendAndIdle(t *testing.T) {
	t.Run("suspend jump aborts session", func(t *testing.T) {
		c := New(Credentials{})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var (
			clockMu   sync.Mutex
			clockRead = make(chan struct{}, 4)
			now       = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
		)

		nowFn := func() time.Time {
			clockMu.Lock()
			tVal := now
			clockMu.Unlock()

			clockRead <- struct{}{}

			return tVal
		}

		c.lastWsActivity.Store(now.UnixNano())

		watchCh := make(chan time.Time)
		errCh := make(chan error, 1)

		var wg sync.WaitGroup

		wg.Go(func() {
			c.runWebChannelWatchdogLoop(ctx, cancel, watchCh, nowFn, errCh)
		})

		<-clockRead

		clockMu.Lock()
		now = now.Add(2 * time.Minute)
		tickTime := now
		clockMu.Unlock()

		watchCh <- tickTime

		select {
		case err := <-errCh:
			if !strings.Contains(err.Error(), "suspend/resume") {
				t.Fatalf("expected suspend/resume error, got %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for suspend/resume abort")
		}

		wg.Wait()
	})

	t.Run("idle timeout aborts session", func(t *testing.T) {
		c := New(Credentials{})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var (
			clockMu   sync.Mutex
			clockRead = make(chan struct{}, 4)
			now       = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
		)

		nowFn := func() time.Time {
			clockMu.Lock()
			tVal := now
			clockMu.Unlock()

			clockRead <- struct{}{}

			return tVal
		}

		c.lastWsActivity.Store(now.Add(-webChannelIdleTimeout - time.Minute).UnixNano())

		watchCh := make(chan time.Time)
		errCh := make(chan error, 1)

		var wg sync.WaitGroup

		wg.Go(func() {
			c.runWebChannelWatchdogLoop(ctx, cancel, watchCh, nowFn, errCh)
		})

		<-clockRead

		clockMu.Lock()
		now = now.Add(webChannelWatchdogIntvl)
		tickTime := now
		clockMu.Unlock()

		watchCh <- tickTime

		select {
		case err := <-errCh:
			if !strings.Contains(err.Error(), "idle timeout") {
				t.Fatalf("expected idle timeout error, got %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for idle timeout abort")
		}

		wg.Wait()
	})
}

type testWireSeq struct {
	rid int64
	ofs int64
}

func recordMaxConcurrency(inFlight, maxConc *atomic.Int32) {
	cur := inFlight.Add(1)

	for {
		prev := maxConc.Load()
		if cur <= prev || maxConc.CompareAndSwap(prev, cur) {
			return
		}
	}
}

func parseStreamEventSeq(req *http.Request) (testWireSeq, error) {
	rid, err := strconv.ParseInt(req.URL.Query().Get("RID"), 10, 64)
	if err != nil {
		return testWireSeq{}, err
	}

	body, err := io.ReadAll(req.Body)
	if err != nil {
		return testWireSeq{}, err
	}

	form, err := url.ParseQuery(string(body))
	if err != nil {
		return testWireSeq{}, err
	}

	ofs, err := strconv.ParseInt(form.Get("ofs"), 10, 64)
	if err != nil {
		return testWireSeq{}, err
	}

	return testWireSeq{rid: rid, ofs: ofs}, nil
}

func TestSendStreamEventSerializesRIDAndOfs(t *testing.T) {
	var (
		mu       sync.Mutex
		inFlight atomic.Int32
		maxConc  atomic.Int32
		received []testWireSeq
	)

	c := newAuditTestClient(func(req *http.Request) (*http.Response, error) {
		recordMaxConcurrency(&inFlight, &maxConc)
		defer inFlight.Add(-1)

		seq, err := parseStreamEventSeq(req)
		if err != nil {
			return nil, err
		}

		// Brief pause to expose any overlapping forward-channel POSTs.
		time.Sleep(5 * time.Millisecond)

		mu.Lock()

		received = append(received, seq)

		mu.Unlock()

		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(nil)),
		}, nil
	})

	sess := &webChannelSession{sid: "SID-ORDERED"}
	sess.rid.Store(1)

	// Pre-canceled context must NOT advance RID or ofs.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	err := c.sendStreamEvent(canceledCtx, sess, "canceled", encodeStreamPingRequest(false))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	if sess.rid.Load() != 1 || sess.ofs.Load() != 0 {
		t.Fatalf("canceled send mutated counters: rid=%d ofs=%d, want 1/0", sess.rid.Load(), sess.ofs.Load())
	}

	const count = 8

	var wg sync.WaitGroup

	for range count {
		wg.Go(func() {
			sendErr := c.sendStreamEvent(t.Context(), sess, "ping", encodeStreamPingRequest(false))
			if sendErr != nil {
				t.Errorf("sendStreamEvent failed: %v", sendErr)
			}
		})
	}

	wg.Wait()

	if maxConc.Load() != 1 {
		t.Fatalf("expected forward-channel POSTs to be serialized (max concurrency 1), got %d", maxConc.Load())
	}

	if len(received) != count {
		t.Fatalf("expected %d POSTs, got %d", count, len(received))
	}

	for i, seq := range received {
		wantRID := int64(i + 2)
		wantOfs := int64(i)

		if seq.rid != wantRID || seq.ofs != wantOfs {
			t.Fatalf("POST %d arrived out of order: got (RID=%d, ofs=%d), want (RID=%d, ofs=%d)", i, seq.rid, seq.ofs, wantRID, wantOfs)
		}
	}
}

func TestWsPingReconnectsOnServerHTTPError(t *testing.T) {
	t.Run("server HTTP 400 triggers Reconnect on active session", func(t *testing.T) {
		c := newAuditTestClient(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("Unknown SID")),
			}, nil
		})

		sess := &webChannelSession{sid: "SID-DEAD"}
		c.setActiveSession(sess)
		c.wsConnected.Store(true)

		var reconnected atomic.Bool

		c.setActiveStreamCancel(func() {
			reconnected.Store(true)
		})

		err := c.WsPing(t.Context())
		if err == nil || !strings.Contains(err.Error(), "HTTP 400") {
			t.Fatalf("expected HTTP 400 error, got %v", err)
		}

		if !reconnected.Load() {
			t.Fatal("expected WsPing HTTP 400 to trigger Reconnect on active session")
		}
	})

	t.Run("transport error does not trigger Reconnect", func(t *testing.T) {
		c := newAuditTestClient(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("temporary network glitch")
		})

		sess := &webChannelSession{sid: "SID-NET"}
		c.setActiveSession(sess)
		c.wsConnected.Store(true)

		var reconnected atomic.Bool

		c.setActiveStreamCancel(func() {
			reconnected.Store(true)
		})

		err := c.WsPing(t.Context())
		if err == nil {
			t.Fatal("expected transport error")
		}

		if reconnected.Load() {
			t.Fatal("expected transport error not to cancel active WebChannel session")
		}
	})

	t.Run("stale session does not cancel replacement session", func(t *testing.T) {
		sessOld := &webChannelSession{sid: "SID-OLD"}
		sessNew := &webChannelSession{sid: "SID-NEW"}

		var c *Client

		c = newAuditTestClient(func(*http.Request) (*http.Response, error) {
			// Simulate session rotating while WsPing was in flight.
			c.setActiveSession(sessNew)

			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("Unknown SID")),
			}, nil
		})

		c.setActiveSession(sessOld)
		c.wsConnected.Store(true)

		var reconnected atomic.Bool

		c.setActiveStreamCancel(func() {
			reconnected.Store(true)
		})

		err := c.WsPing(t.Context())
		if err == nil {
			t.Fatal("expected HTTP 400 error")
		}

		if reconnected.Load() {
			t.Fatal("expected stale session HTTP error not to cancel replacement session")
		}
	})
}

func TestGetOrCreateDMSelfOnly(t *testing.T) {
	t.Run("returns cached SelfNote without RPC", func(t *testing.T) {
		var rpcHits atomic.Int32

		c := newAuditTestClient(func(*http.Request) (*http.Response, error) {
			rpcHits.Add(1)

			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewReader(nil)),
			}, nil
		})
		c.User = &User{ID: "me-1", DisplayName: "Me"}

		c.Users.mu.Lock()
		c.storeConversationLocked(&Conversation{
			ID:        "dm/self-cached",
			IsDMGroup: true,
			Type:      ConversationSelfNote,
			Members:   []string{"me-1"},
		})
		c.Users.mu.Unlock()

		conv, err := c.GetOrCreateDM(t.Context(), []string{"me-1"})
		if err != nil {
			t.Fatalf("GetOrCreateDM(self) failed: %v", err)
		}

		if conv == nil || conv.ID != "dm/self-cached" {
			t.Fatalf("got conv %+v, want dm/self-cached", conv)
		}

		if rpcHits.Load() != 0 {
			t.Fatalf("expected 0 RPCs for cached SelfNote, got %d", rpcHits.Load())
		}
	})

	t.Run("creates SelfNote via create_dm when uncached", func(t *testing.T) {
		var gotCreateBody []byte

		c := newAuditTestClient(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/api/create_dm" {
				t.Fatalf("unexpected RPC path %q", req.URL.Path)
			}

			var err error

			gotCreateBody, err = io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}

			// Build minimal CreateDmResponse with field 1 = protoGroup (DM ID + self member).
			groupBytes := appendBytesField(nil, 1, encodeGroupID(protoGroupRef{ID: "dm/self-created", IsDM: true}))
			nameUsers := appendBytesField(nil, 1, encodeUserID("me-1"))
			groupBytes = appendBytesField(groupBytes, 34, nameUsers)
			respBytes := appendBytesField(nil, 1, groupBytes)

			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewReader(respBytes)),
			}, nil
		})
		c.User = &User{ID: "me-1", DisplayName: "Me"}

		conv, err := c.GetOrCreateDM(t.Context(), []string{"me-1"})
		if err != nil {
			t.Fatalf("GetOrCreateDM(self) failed: %v", err)
		}

		if conv == nil || conv.ID != "dm/self-created" || conv.Type != ConversationSelfNote {
			t.Fatalf("got conv %+v, want SelfNote dm/self-created", conv)
		}

		if !bytes.Contains(gotCreateBody, []byte("me-1")) {
			t.Fatalf("expected create_dm request to encode self user ID")
		}
	})

	t.Run("empty member list still errors", func(t *testing.T) {
		c := New(Credentials{})
		c.User = &User{ID: "me-1"}

		_, err := c.GetOrCreateDM(t.Context(), []string{"", "   "})
		if err == nil || !strings.Contains(err.Error(), "no target users") {
			t.Fatalf("expected no target users error, got %v", err)
		}
	})
}

func TestEmitIncomingChatMessageUnhidesAndSubscribes(t *testing.T) {
	subCh := make(chan string, 4)

	c := newAuditTestClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/webchannel/events_encoded" {
			subCh <- req.URL.Query().Get("SID")
		}

		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(nil)),
		}, nil
	})
	c.Ctx = t.Context()

	sess := &webChannelSession{
		sid:        "SID-SUB",
		subscribed: make(map[string]struct{}),
	}
	sess.rid.Store(1)
	c.setActiveSession(sess)

	c.Users.mu.Lock()
	c.storeConversationLocked(&Conversation{
		ID:        "dm/hidden-peer",
		IsDMGroup: true,
		Type:      ConversationDM,
		IsHidden:  true,
	})
	c.Users.mu.Unlock()

	c.emitIncomingChatMessage(&ChatMessage{
		ID:             "msg-unhide-1",
		ConversationID: "dm/hidden-peer",
		FromID:         "peer-1",
		ContentText:    "hello again",
		CreateAt:       1000,
	}, "", false, false)

	select {
	case sid := <-subCh:
		if sid != "SID-SUB" {
			t.Fatalf("expected subscribe POST on SID-SUB, got %q", sid)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for async subscribeGroup after unhiding conversation")
	}

	c.wg.Wait()

	conv := c.GetChannel("dm/hidden-peer")
	if conv == nil || conv.IsHidden {
		t.Fatalf("expected conversation to be unhidden, got %+v", conv)
	}

	// Second message on now-visible conversation must NOT send another subscribe.
	c.emitIncomingChatMessage(&ChatMessage{
		ID:             "msg-unhide-2",
		ConversationID: "dm/hidden-peer",
		FromID:         "peer-1",
		ContentText:    "second msg",
		CreateAt:       2000,
	}, "", false, false)

	c.wg.Wait()

	select {
	case sid := <-subCh:
		t.Fatalf("unexpected duplicate subscribe POST on visible conversation: %q", sid)
	default:
	}
}

func expectNextMessage(t *testing.T, ch <-chan *Message, wantType string) *Message {
	select {
	case msg := <-ch:
		if msg == nil || msg.Type != wantType {
			t.Fatalf("got message %+v, want type %q", msg, wantType)
		}

		return msg
	default:
		t.Fatalf("expected %s event", wantType)

		return nil
	}
}

func expectNoMessage(t *testing.T, ch <-chan *Message) {
	select {
	case msg := <-ch:
		t.Fatalf("unexpected message %+v", msg)
	default:
	}
}

func TestHandleMessageDeletedBodyRecoversCacheAndEvicts(t *testing.T) {
	c := New(Credentials{})
	c.cachePost(&ChatMessage{
		ID:             "reply-1",
		TopicID:        "topic-1",
		RootMessageID:  "topic-1",
		ConversationID: "space/AAA",
		FromID:         "u-alice",
		DisplayName:    "Alice",
		ContentText:    "hello reply",
		CreateAt:       1700000000000,
		Reactions: map[string][]ReactionUser{
			"👍": {{UserID: "u-bob", Time: 1700000001000}},
		},
	})

	ev := &protoEvent{
		Group:      protoGroupRef{ID: "space/AAA"},
		Type:       protoEventMessageDeleted,
		RevisionTs: 1700000005000000,
	}
	body := &protoEventBody{
		EventType:      protoEventMessageDeleted,
		DeletedGroup:   protoGroupRef{ID: "space/AAA"},
		DeletedTopicID: "topic-1",
		DeletedMsgID:   "reply-1",
	}

	c.handleProtoEventBody(ev, body, nil)

	msg := expectNextMessage(t, c.MessageChan, EventPostDeleted)
	if msg.Post == nil {
		t.Fatal("expected non-nil deleted Post")
	}

	if msg.Post.FromID != "u-alice" || msg.Post.DisplayName != "Alice" || msg.Post.ContentText != "hello reply" {
		t.Fatalf("expected cached author/content, got %+v", msg.Post)
	}

	if msg.Post.RootMessageID != "topic-1" || msg.Post.TopicID != "topic-1" {
		t.Fatalf("expected RootMessageID/TopicID topic-1, got %+v", msg.Post)
	}

	if msg.Post.CreateAt != 1700000000000 || msg.Post.DeleteAt != 1700000005000 || msg.Timestamp.UnixMilli() != 1700000005000 {
		t.Fatalf("unexpected timestamps CreateAt=%d DeleteAt=%d EventTs=%v", msg.Post.CreateAt, msg.Post.DeleteAt, msg.Timestamp)
	}

	if c.GetCachedPost("reply-1") != nil || c.reactionCache.Contains("reply-1") {
		t.Fatal("expected postCache and reactionCache entries to be evicted on delete")
	}
}

func TestHandleMessageDeletedBodyTombstoneAndFallbacks(t *testing.T) {
	c := New(Credentials{})

	ev := &protoEvent{
		Group: protoGroupRef{ID: "space/AAA"},
		Type:  protoEventMessageDeleted,
	}
	body := &protoEventBody{
		EventType:      protoEventMessageDeleted,
		DeletedGroup:   protoGroupRef{ID: "space/AAA"},
		DeletedTopicID: "topic-2",
		DeletedMsgID:   "reply-2",
		Tombstone: &protoMessage{
			Group:          protoGroupRef{ID: "space/AAA"},
			TopicID:        "topic-2",
			MessageID:      "reply-2",
			Creator:        &protoUser{ID: "u-bob", Name: "Bob"},
			CreateTimeUsec: 1700000010000000,
			DeleteTimeUsec: 1700000020000000,
		},
	}

	c.handleProtoEventBody(ev, body, nil)

	msg := expectNextMessage(t, c.MessageChan, EventPostDeleted)
	if msg.Post == nil || msg.Post.FromID != "u-bob" || msg.Post.DisplayName != "Bob" || msg.Post.RootMessageID != "topic-2" {
		t.Fatalf("expected tombstone metadata, got %+v", msg.Post)
	}

	if msg.Post.CreateAt != 1700000010000 || msg.Post.DeleteAt != 1700000020000 {
		t.Fatalf("unexpected tombstone timestamps CreateAt=%d DeleteAt=%d", msg.Post.CreateAt, msg.Post.DeleteAt)
	}

	// When neither cache, tombstone, nor revision timestamp is present, CreateAt still falls back to DeleteAt (> 0).
	c.handleProtoEventBody(&protoEvent{Group: protoGroupRef{ID: "space/AAA"}, Type: protoEventMessageDeleted}, &protoEventBody{
		EventType:    protoEventMessageDeleted,
		DeletedMsgID: "bare-del-1",
	}, nil)

	bare := expectNextMessage(t, c.MessageChan, EventPostDeleted)
	if bare.Post == nil || bare.Post.CreateAt <= 0 || bare.Post.DeleteAt <= 0 || bare.Post.CreateAt != bare.Post.DeleteAt {
		t.Fatalf("expected non-zero CreateAt == DeleteAt fallback, got %+v", bare.Post)
	}
}

func TestDeleteMessageEvictsPostAndReactionCaches(t *testing.T) {
	c := newAuditTestClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/delete_message" {
			t.Fatalf("unexpected RPC path %q", req.URL.Path)
		}

		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(nil)),
		}, nil
	})
	c.cachePost(&ChatMessage{
		ID:             "del-rpc-1",
		TopicID:        "del-rpc-1",
		ConversationID: "space/AAA",
		Reactions: map[string][]ReactionUser{
			"🔥": {{UserID: "u-1", Time: 1000}},
		},
	})

	err := c.DeleteMessage(t.Context(), "space/AAA", "del-rpc-1", "del-rpc-1")
	if err != nil {
		t.Fatalf("DeleteMessage failed: %v", err)
	}

	if c.GetCachedPost("del-rpc-1") != nil || c.reactionCache.Contains("del-rpc-1") {
		t.Fatal("expected DeleteMessage to evict postCache and reactionCache")
	}
}

func TestHandleGroupDeletedAndGroupUpdatedHide(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{ID: "me-1", DisplayName: "Me"}

	c.CacheChannel(&Conversation{
		ID:              "space/AAA",
		Type:            ConversationSpace,
		DisplayName:     "General",
		Members:         []string{"me-1", "u-alice"},
		Admins:          []string{"me-1"},
		MembershipState: protoMembershipJoined,
	})
	c.Users.mu.Lock()
	c.Users.membersSynced["space/AAA"] = struct{}{}
	c.Users.mu.Unlock()
	c.CacheChannel(&Conversation{
		ID:              "space/CCC",
		Type:            ConversationSpace,
		DisplayName:     "To Hide",
		Members:         []string{"me-1"},
		MembershipState: protoMembershipJoined,
	})

	// 1. GroupDeleted removes the Space from all caches and emits EventChannelDelete.
	c.handleProtoEventBody(&protoEvent{Type: protoEventGroupDeleted, UserID: "u-admin"}, &protoEventBody{
		EventType:     protoEventGroupDeleted,
		DeletedGroups: []protoGroupRef{{ID: "space/AAA"}},
	}, nil)

	delMsg := expectNextMessage(t, c.MessageChan, EventChannelDelete)
	if delMsg.Channel != "space/AAA" {
		t.Fatalf("unexpected delete channel %q", delMsg.Channel)
	}

	if c.GetChannel("space/AAA") != nil || c.IsChannelMember("space/AAA", "me-1") || c.IsChannelAdmin("space/AAA", "me-1") {
		t.Fatal("expected deleted space to be purged from client caches")
	}

	// 2. GroupUpdated transitioning a visible Space to hidden emits EventChannelDelete.
	c.handleProtoEventBody(&protoEvent{Type: protoEventGroupUpdated}, &protoEventBody{
		EventType: protoEventGroupUpdated,
		GroupUpdated: &protoGroup{
			Group:        protoGroupRef{ID: "space/CCC"},
			Name:         "To Hide",
			SortTimeUsec: 1000,
			ReadState: &protoGroupReadState{
				HideTimeUsec: 2000,
			},
		},
	}, nil)

	hideMsg := expectNextMessage(t, c.MessageChan, EventChannelDelete)
	if hideMsg.Channel != "space/CCC" {
		t.Fatalf("unexpected hidden GroupUpdated channel %q", hideMsg.Channel)
	}
}

func TestHandleGroupHideChangedEvents(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{ID: "me-1", DisplayName: "Me"}

	c.CacheChannel(&Conversation{
		ID:              "dm/BBB",
		IsDMGroup:       true,
		Type:            ConversationDM,
		Members:         []string{"me-1", "u-alice"},
		MembershipState: protoMembershipJoined,
	})

	// 1. GroupHideChanged(hidden=true) marks hidden, removes membership, emits EventChannelDelete once.
	c.handleProtoEventBody(&protoEvent{Type: protoEventGroupHideChanged}, &protoEventBody{
		EventType:   protoEventGroupHideChanged,
		HiddenGroup: protoGroupRef{ID: "dm/BBB", IsDM: true},
		Hidden:      true,
	}, nil)

	hideMsg := expectNextMessage(t, c.MessageChan, EventChannelDelete)
	if hideMsg.Channel != "dm/BBB" {
		t.Fatalf("unexpected hide channel %q", hideMsg.Channel)
	}

	conv := c.GetChannel("dm/BBB")
	if conv == nil || !conv.IsHidden || c.IsChannelMember("dm/BBB", "me-1") {
		t.Fatalf("expected hidden DM to remain marked hidden and not joined, got %+v", conv)
	}

	// Duplicate hide emits no duplicate EventChannelDelete.
	c.handleProtoEventBody(&protoEvent{Type: protoEventGroupHideChanged}, &protoEventBody{
		EventType:   protoEventGroupHideChanged,
		HiddenGroup: protoGroupRef{ID: "dm/BBB", IsDM: true},
		Hidden:      true,
	}, nil)
	expectNoMessage(t, c.MessageChan)

	// 2. GroupHideChanged(hidden=false) unhides and emits EventConversationUpdate.
	c.handleProtoEventBody(&protoEvent{Type: protoEventGroupHideChanged}, &protoEventBody{
		EventType:   protoEventGroupHideChanged,
		HiddenGroup: protoGroupRef{ID: "dm/BBB", IsDM: true},
		Hidden:      false,
	}, nil)

	unhideMsg := expectNextMessage(t, c.MessageChan, EventConversationUpdate)
	if unhideMsg.Channel != "dm/BBB" || !c.IsChannelMember("dm/BBB", "me-1") {
		t.Fatalf("expected unhidden DM to rejoin and emit conversation_update, got %+v", unhideMsg)
	}
}

func TestReconnectForceSyncInvalidatesMembersSynced(t *testing.T) {
	c := newAuditTestClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/api/paginated_world" {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewReader(nil)),
			}, nil
		}

		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(nil)),
		}, nil
	})

	c.Users.mu.Lock()
	c.storeConversationLocked(&Conversation{
		ID:              "space/AAA",
		Type:            ConversationSpace,
		DisplayName:     "General",
		Members:         []string{"u-1"},
		MembershipState: protoMembershipJoined,
	})
	c.Users.membersSynced["space/AAA"] = struct{}{}
	c.Users.mu.Unlock()

	// Offline longer than cutoff, but ForceSyncOnReconnect is false -> preserve cache.
	c.SetCacheClearCutoff(10 * time.Minute)
	c.SetForceSyncOnReconnect(false)
	c.disconnectedAt.Store(time.Now().Add(-20 * time.Minute).UnixNano())

	if c.flushChannelMemberCacheOnReconnect() {
		t.Fatal("expected flush to be skipped when ForceSyncOnReconnect is false")
	}

	if _, ready := c.cachedSyncedMembers("space/AAA"); !ready {
		t.Fatal("expected membersSynced to remain populated when ForceSyncOnReconnect is false")
	}

	// ForceSyncOnReconnect is true, but offline duration < cutoff -> preserve cache.
	c.SetForceSyncOnReconnect(true)
	c.disconnectedAt.Store(time.Now().Add(-2 * time.Minute).UnixNano())

	if c.flushChannelMemberCacheOnReconnect() {
		t.Fatal("expected flush to be skipped when offline duration is below CacheClearCutoff")
	}

	if _, ready := c.cachedSyncedMembers("space/AAA"); !ready {
		t.Fatal("expected membersSynced to remain populated below cutoff")
	}

	// ForceSyncOnReconnect is true and offline duration >= cutoff -> resyncAfterReconnect flushes membersSynced and clears disconnectedAt.
	c.disconnectedAt.Store(time.Now().Add(-20 * time.Minute).UnixNano())

	sess := &webChannelSession{sid: "SID-RECONNECT", subscribed: make(map[string]struct{})}
	c.setActiveSession(sess)

	c.resyncAfterReconnect(t.Context(), sess)

	if _, ready := c.cachedSyncedMembers("space/AAA"); ready {
		t.Fatal("expected membersSynced to be invalidated after heavy reconnect")
	}

	if c.disconnectedAt.Load() != 0 {
		t.Fatalf("expected disconnectedAt to reset after successful reconnect resync, got %d", c.disconnectedAt.Load())
	}

	// Thread-safe runtime setters under concurrent reads.
	var wg sync.WaitGroup

	for range 8 {
		wg.Go(func() {
			c.SetForceSyncOnReconnect(true)
			_ = c.forceSyncOnReconnect()
			c.SetCacheClearCutoff(5 * time.Minute)
			_ = c.cacheClearCutoff()
			c.SetPollFallback(true)
			_ = c.pollFallback()
		})
	}

	wg.Wait()
}

func TestWsPingConcurrentWithSetPollFallback(t *testing.T) {
	c := newAuditTestClient(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(nil)),
		}, nil
	})
	c.wsConnected.Store(true)

	var canceled atomic.Int32

	c.setActiveStreamCancel(func() {
		canceled.Add(1)
	})

	var wg sync.WaitGroup

	for i := range 8 {
		wg.Go(func() {
			for j := range 25 {
				c.SetPollFallback((i+j)%2 == 0)
				_ = c.WsPing(t.Context())
			}
		})
	}

	wg.Wait()

	if canceled.Load() == 0 {
		t.Fatal("expected SetPollFallback mode toggle to trigger stream cancel")
	}
}

func TestHandleMessageDeletedBodyAdminDeleteAndCrossConvIsolation(t *testing.T) {
	c := New(Credentials{})
	c.cachePost(&ChatMessage{
		ID:             "peer-msg-1",
		TopicID:        "topic-1",
		ConversationID: "space/AAA",
		FromID:         "u-alice",
		DisplayName:    "Alice",
		ContentText:    "alice text",
		CreateAt:       1700000000000,
	})
	c.cachePost(&ChatMessage{
		ID:             "other-conv-msg",
		TopicID:        "other-conv-msg",
		ConversationID: "space/BBB",
		FromID:         "u-bob",
		DisplayName:    "Bob",
		ContentText:    "bob text",
		CreateAt:       1700000000000,
	})

	// Admin deletes Alice's message: DisplayName must NOT mix Alice onto u-admin.
	c.handleProtoEventBody(&protoEvent{
		Group:  protoGroupRef{ID: "space/AAA"},
		Type:   protoEventMessageDeleted,
		UserID: "u-admin",
	}, &protoEventBody{
		EventType:      protoEventMessageDeleted,
		DeletedGroup:   protoGroupRef{ID: "space/AAA"},
		DeletedTopicID: "topic-1",
		DeletedMsgID:   "peer-msg-1",
	}, nil)

	msg := expectNextMessage(t, c.MessageChan, EventPostDeleted)
	if msg.Post == nil || msg.Post.FromID != "u-admin" || msg.Post.DisplayName != "" {
		t.Fatalf("expected FromID=u-admin with empty DisplayName, got %+v", msg.Post)
	}

	if msg.Post.ContentText != "alice text" {
		t.Fatalf("expected recovered ContentText, got %q", msg.Post.ContentText)
	}

	// Delete event targeting space/AAA for an ID cached under space/BBB must not evict space/BBB's cached post.
	c.handleProtoEventBody(&protoEvent{
		Group: protoGroupRef{ID: "space/AAA"},
		Type:  protoEventMessageDeleted,
	}, &protoEventBody{
		EventType:    protoEventMessageDeleted,
		DeletedGroup: protoGroupRef{ID: "space/AAA"},
		DeletedMsgID: "other-conv-msg",
	}, nil)

	_ = expectNextMessage(t, c.MessageChan, EventPostDeleted)

	if c.GetCachedPost("other-conv-msg") == nil {
		t.Fatal("expected cross-conversation postCache entry to remain intact")
	}
}

func TestHandleGroupUpdatedNotAMemberEmitsChannelDeleteAndClearsMembersSynced(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{ID: "me-1", DisplayName: "Me"}

	c.CacheChannel(&Conversation{
		ID:              "space/KICK",
		Type:            ConversationSpace,
		DisplayName:     "Kicked Space",
		Members:         []string{"me-1"},
		MembershipState: protoMembershipJoined,
	})
	c.Users.mu.Lock()
	c.Users.membersSynced["space/KICK"] = struct{}{}
	c.Users.mu.Unlock()

	c.handleProtoEventBody(&protoEvent{Type: protoEventGroupUpdated}, &protoEventBody{
		EventType: protoEventGroupUpdated,
		GroupUpdated: &protoGroup{
			Group: protoGroupRef{ID: "space/KICK"},
			Name:  "Kicked Space",
			ReadState: &protoGroupReadState{
				MembershipState: protoMembershipNotAMember,
			},
		},
	}, nil)

	delMsg := expectNextMessage(t, c.MessageChan, EventChannelDelete)
	if delMsg.Channel != "space/KICK" {
		t.Fatalf("unexpected channel_delete channel %q", delMsg.Channel)
	}

	if _, ready := c.cachedSyncedMembers("space/KICK"); ready {
		t.Fatal("expected membersSynced to be cleared when self is no longer a member")
	}
}

func TestPollFallbackEmitDedupAndZeroCreateAt(t *testing.T) {
	c := New(Credentials{})

	base := time.UnixMilli(1700000000000)
	t1 := base.Add(10 * time.Second)
	t2 := base.Add(20 * time.Second)
	lastSeen := map[string]time.Time{"space/AAA": base}

	// 1. Normal message emits once, records emittedPostedCache, and advances lastSeen.
	msg1 := &ChatMessage{ID: "poll-msg-1", ConversationID: "space/AAA", FromID: "u-1", ContentText: "first", CreateAt: t1.UnixMilli()}
	c.emitPolledMessage("space/AAA", base, lastSeen, msg1)

	ev1 := expectNextMessage(t, c.MessageChan, EventPosted)
	if ev1.Post == nil || ev1.Post.ID != "poll-msg-1" || !lastSeen["space/AAA"].Equal(t1) {
		t.Fatalf("unexpected first poll result: ev=%+v lastSeen=%v", ev1, lastSeen["space/AAA"])
	}

	// Duplicate delivery of msg1 is suppressed by emittedPostedCache.
	c.emitPolledMessage("space/AAA", base, lastSeen, msg1)
	expectNoMessage(t, c.MessageChan)

	// 2. Message already emitted over WebChannel is not re-emitted, while lastSeen still advances past it.
	c.recordEmittedPosted("poll-msg-ws")
	c.emitPolledMessage("space/AAA", base, lastSeen, &ChatMessage{
		ID: "poll-msg-ws", ConversationID: "space/AAA", FromID: "u-1", ContentText: "from ws", CreateAt: t2.UnixMilli(),
	})
	expectNoMessage(t, c.MessageChan)

	if !lastSeen["space/AAA"].Equal(t2) {
		t.Fatalf("expected lastSeen to advance to %v for already-emitted msg, got %v", t2, lastSeen["space/AAA"])
	}

	// 3. Zero CreateAt message emits once without advancing lastSeen to wall-clock time.Now().
	msgZero := &ChatMessage{ID: "poll-msg-zero", ConversationID: "space/AAA", FromID: "u-1", ContentText: "zero ts", CreateAt: 0}
	c.emitPolledMessage("space/AAA", t1, lastSeen, msgZero)

	evZero := expectNextMessage(t, c.MessageChan, EventPosted)
	if evZero.Post == nil || evZero.Post.ID != "poll-msg-zero" || evZero.Timestamp.IsZero() {
		t.Fatalf("unexpected zero-CreateAt poll event: %+v", evZero)
	}

	if !lastSeen["space/AAA"].Equal(t2) {
		t.Fatalf("zero CreateAt must not advance lastSeen: got %v, want %v", lastSeen["space/AAA"], t2)
	}

	// Second tick with the same zero-CreateAt message is deduplicated.
	c.emitPolledMessage("space/AAA", t1, lastSeen, msgZero)
	expectNoMessage(t, c.MessageChan)

	// 4. Synthetic message with both zero CreateAt and empty ID is ignored rather than re-emitted forever.
	if !c.emitPolledMessage("space/AAA", t1, lastSeen, &ChatMessage{ConversationID: "space/AAA", ContentText: "idless"}) {
		t.Fatal("expected idless zero-CreateAt message to be skipped without triggering backpressure")
	}

	expectNoMessage(t, c.MessageChan)
}

func TestPollFallbackEmitBackpressureStopsBatch(t *testing.T) {
	c := New(Credentials{})

	base := time.UnixMilli(1700000000000)
	t2 := base.Add(20 * time.Second)
	t3 := base.Add(30 * time.Second)
	t4 := base.Add(40 * time.Second)
	lastSeen := map[string]time.Time{"space/AAA": t2}

	// Backpressure (full MessageChan) stops batch iteration so a later message cannot advance lastSeen past a dropped one.
	c.MessageChan = make(chan *Message, 1)
	c.MessageChan <- &Message{Type: EventConnected}

	batch := []*ChatMessage{
		{ID: "poll-msg-bp1", ConversationID: "space/AAA", FromID: "u-1", ContentText: "first dropped", CreateAt: t3.UnixMilli()},
		{ID: "poll-msg-bp2", ConversationID: "space/AAA", FromID: "u-1", ContentText: "second after free", CreateAt: t4.UnixMilli()},
	}

	for i, msg := range batch {
		if i == 1 {
			// Simulate consumer freeing a slot mid-batch; must never be reached after bp1 dropped.
			<-c.MessageChan
		}

		if !c.emitPolledMessage("space/AAA", t2, lastSeen, msg) {
			break
		}
	}

	if c.isEmittedPosted("poll-msg-bp1") || c.isEmittedPosted("poll-msg-bp2") || !lastSeen["space/AAA"].Equal(t2) {
		t.Fatalf("backpressure batch mutated dedup/lastSeen: bp1=%v bp2=%v lastSeen=%v",
			c.isEmittedPosted("poll-msg-bp1"), c.isEmittedPosted("poll-msg-bp2"), lastSeen["space/AAA"])
	}

	<-c.MessageChan

	for _, msg := range batch {
		if !c.emitPolledMessage("space/AAA", t2, lastSeen, msg) {
			t.Fatalf("unexpected backpressure retry failure on %s", msg.ID)
		}

		ev := expectNextMessage(t, c.MessageChan, EventPosted)
		if ev.Post == nil || ev.Post.ID != msg.ID {
			t.Fatalf("unexpected retried event %+v, want %s", ev, msg.ID)
		}
	}

	if !lastSeen["space/AAA"].Equal(t4) {
		t.Fatalf("expected lastSeen to advance to %v after batch retry, got %v", t4, lastSeen["space/AAA"])
	}
}

func TestUpsertWorldItemPreservesSyncedSpaceRosterAndMetadata(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{ID: "u-me"}

	c.Users.mu.Lock()
	c.storeConversationLocked(&Conversation{
		ID:              "space/SYNC",
		Type:            ConversationSpace,
		DisplayName:     "Engineering",
		Topic:           "Deployments",
		Members:         []string{"u-me", "u-alice", "u-bob", "u-carol"},
		Admins:          []string{"u-me", "u-alice"},
		LastPostAt:      5000,
		LastViewedAt:    4000,
		MembershipState: protoMembershipJoined,
	})
	c.Users.membersSynced["space/SYNC"] = struct{}{}
	c.Users.mu.Unlock()

	// Partial live WorldItemLite omitting RoomName, Description, and most members must not truncate synced roster/admins or wipe metadata.
	updated := c.upsertWorldItem(&protoWorldItem{
		Group: protoGroupRef{ID: "space/SYNC", IsDM: false},
		UserProfiles: []*protoUser{
			{ID: "u-alice", Name: "Alice"},
			{ID: "u-dave", Name: "Dave"},
		},
		SortTimeUsec: 3000 * 1000, // older than existing LastPostAt (5000)
	})
	if updated == nil {
		t.Fatal("expected non-nil conversation from upsertWorldItem")
	}

	if updated.DisplayName != "Engineering" || updated.Topic != "Deployments" {
		t.Fatalf("partial WorldItem overwrote metadata: name=%q topic=%q", updated.DisplayName, updated.Topic)
	}

	if updated.LastPostAt != 5000 || updated.LastViewedAt != 4000 {
		t.Fatalf("partial WorldItem regressed timestamps: post=%d viewed=%d", updated.LastPostAt, updated.LastViewedAt)
	}

	gotMembers := c.GetChannelMembers("space/SYNC")
	if len(gotMembers) != 5 {
		t.Fatalf("expected all 4 synced members + 1 new member (5), got %v", gotMembers)
	}

	if len(updated.Admins) != 2 {
		t.Fatalf("expected 2 preserved admins, got %v", updated.Admins)
	}

	c.Users.mu.RLock()
	_, stillSynced := c.Users.membersSynced["space/SYNC"]
	adminSetLen := len(c.Users.channelAdmins["space/SYNC"])
	c.Users.mu.RUnlock()

	if !stillSynced || adminSetLen != 2 {
		t.Fatalf("expected membersSynced preserved and 2 cached admins, got synced=%v admins=%d", stillSynced, adminSetLen)
	}

	// Transitioning to NotAMember clears joinedChannels and membersSynced.
	c.upsertWorldItem(&protoWorldItem{
		Group: protoGroupRef{ID: "space/SYNC", IsDM: false},
		ReadState: &protoGroupReadState{
			MembershipState: protoMembershipNotAMember,
		},
	})

	c.Users.mu.RLock()
	_, joinedAfter := c.Users.joinedChannels["space/SYNC"]
	_, syncedAfter := c.Users.membersSynced["space/SYNC"]
	c.Users.mu.RUnlock()

	if joinedAfter || syncedAfter {
		t.Fatalf("expected NotAMember WorldItem to clear joined/synced state, got joined=%v synced=%v", joinedAfter, syncedAfter)
	}
}

func TestUpsertWorldItemPreservesPartialGroupDMAndUpdatesAuthoritativeDMs(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{ID: "u-me"}

	c.Users.mu.Lock()
	c.storeConversationLocked(&Conversation{
		ID:              "dm/GROUP",
		IsDMGroup:       true,
		Type:            ConversationGroupDM,
		Members:         []string{"u-me", "u-alice", "u-bob"},
		MembershipState: protoMembershipJoined,
	})
	c.Users.mu.Unlock()

	// Partial WorldItemLite without DMMembers preserves existing GroupDM members and type.
	dmPartial := c.upsertWorldItem(&protoWorldItem{
		Group:        protoGroupRef{ID: "dm/GROUP", IsDM: true},
		UserProfiles: []*protoUser{{ID: "u-alice", Name: "Alice"}},
	})
	if dmPartial == nil || dmPartial.Type != ConversationGroupDM || len(dmPartial.Members) != 3 {
		t.Fatalf("partial DM WorldItem corrupted GroupDM: %+v", dmPartial)
	}

	// Authoritative DMMembers on an unsynced DM updates the participant list.
	dmUpdated := c.upsertWorldItem(&protoWorldItem{
		Group:     protoGroupRef{ID: "dm/GROUP", IsDM: true},
		DMMembers: []string{"u-me", "u-alice"},
	})
	if dmUpdated == nil || len(dmUpdated.Members) != 2 {
		t.Fatalf("expected authoritative DMMembers to update unsynced DM roster, got %+v", dmUpdated)
	}
}

func TestSyncSpaceMembersIfNeededSkipsSyncedAndNonJoinedSpaces(t *testing.T) {
	var (
		mu       sync.Mutex
		listHits int
	)

	c := newAuditTestClient(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/api/list_members") {
			mu.Lock()
			listHits++
			mu.Unlock()
		}

		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(nil)),
		}, nil
	})

	c.Users.mu.Lock()
	c.storeConversationLocked(&Conversation{
		ID:              "space/ALREADY-SYNCED",
		Type:            ConversationSpace,
		DisplayName:     "Synced",
		MembershipState: protoMembershipJoined,
	})
	c.Users.membersSynced["space/ALREADY-SYNCED"] = struct{}{}

	c.storeConversationLocked(&Conversation{
		ID:              "space/INVITED",
		Type:            ConversationSpace,
		DisplayName:     "Invited",
		MembershipState: protoMembershipInvited,
	})
	c.storeConversationLocked(&Conversation{
		ID:              "space/NOT-MEMBER",
		Type:            ConversationSpace,
		DisplayName:     "Departed",
		MembershipState: protoMembershipNotAMember,
	})
	c.storeConversationLocked(&Conversation{
		ID:              "space/HIDDEN",
		Type:            ConversationSpace,
		DisplayName:     "Hidden",
		IsHidden:        true,
		MembershipState: protoMembershipJoined,
	})
	c.storeConversationLocked(&Conversation{
		ID:              "space/NEEDS-SYNC",
		Type:            ConversationSpace,
		DisplayName:     "NeedsSync",
		MembershipState: protoMembershipJoined,
	})
	c.Users.mu.Unlock()

	c.syncSpaceMembersIfNeeded(t.Context(), map[string]struct{}{
		"space/ALREADY-SYNCED": {},
		"space/INVITED":        {},
		"space/NOT-MEMBER":     {},
		"space/HIDDEN":         {},
		"space/NEEDS-SYNC":     {},
	})

	mu.Lock()
	gotHits := listHits
	mu.Unlock()

	if gotHits != 1 {
		t.Fatalf("expected exactly 1 list_members call (only space/NEEDS-SYNC), got %d", gotHits)
	}
}

func TestAllGroupRefsExcludesNonJoinedSpaces(t *testing.T) {
	c := New(Credentials{})

	c.Users.mu.Lock()
	c.storeConversationLocked(&Conversation{
		ID:              "space/JOINED",
		Type:            ConversationSpace,
		MembershipState: protoMembershipJoined,
	})
	c.storeConversationLocked(&Conversation{
		ID:              "dm/JOINED",
		IsDMGroup:       true,
		Type:            ConversationDM,
		MembershipState: protoMembershipJoined,
	})
	c.storeConversationLocked(&Conversation{
		ID:              "space/INVITED",
		Type:            ConversationSpace,
		MembershipState: protoMembershipInvited,
	})
	c.storeConversationLocked(&Conversation{
		ID:              "space/NOT-MEMBER",
		Type:            ConversationSpace,
		MembershipState: protoMembershipNotAMember,
	})
	c.storeConversationLocked(&Conversation{
		ID:              "space/HIDDEN",
		Type:            ConversationSpace,
		IsHidden:        true,
		MembershipState: protoMembershipJoined,
	})
	c.Users.mu.Unlock()

	refs := c.allGroupRefs()
	got := make(map[string]bool, len(refs))

	for _, ref := range refs {
		got[ref.ID] = true
	}

	if len(got) != 2 || !got["space/JOINED"] || !got["dm/JOINED"] {
		t.Fatalf("expected allGroupRefs to include only joined visible conversations, got %+v", refs)
	}
}

func TestSendStreamEventDoesNotAdvanceOfsOnTransportError(t *testing.T) {
	var (
		attempt atomic.Int32
		mu      sync.Mutex
		sentOfs []string
		sentRID []string
	)

	c := newAuditTestClient(func(req *http.Request) (*http.Response, error) {
		bodyBytes, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}

		form, err := url.ParseQuery(string(bodyBytes))
		if err != nil {
			return nil, err
		}

		mu.Lock()

		sentOfs = append(sentOfs, form.Get("ofs"))
		sentRID = append(sentRID, req.URL.Query().Get("RID"))
		mu.Unlock()

		if attempt.Add(1) == 1 {
			return nil, errors.New("temporary network reset")
		}

		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(nil)),
		}, nil
	})

	sess := &webChannelSession{sid: "SID-OFS"}
	sess.rid.Store(1)
	c.setActiveSession(sess)
	c.wsConnected.Store(true)

	err := c.WsPing(t.Context())
	if err == nil {
		t.Fatal("expected first WsPing to fail with transport error")
	}

	if sess.ofs.Load() != 0 {
		t.Fatalf("expected sess.ofs to stay 0 after transport error, got %d", sess.ofs.Load())
	}

	if sess.rid.Load() != 2 {
		t.Fatalf("expected sess.rid to advance to 2, got %d", sess.rid.Load())
	}

	err = c.WsPing(t.Context())
	if err != nil {
		t.Fatalf("expected retry WsPing to succeed, got %v", err)
	}

	if sess.ofs.Load() != 1 || sess.rid.Load() != 3 {
		t.Fatalf("expected post-retry counters rid=3 ofs=1, got rid=%d ofs=%d", sess.rid.Load(), sess.ofs.Load())
	}

	mu.Lock()
	defer mu.Unlock()

	if len(sentOfs) != 2 || sentOfs[0] != "0" || sentOfs[1] != "0" || sentRID[0] != "2" || sentRID[1] != "3" {
		t.Fatalf("unexpected retry sequence: ofs=%v rid=%v", sentOfs, sentRID)
	}
}
