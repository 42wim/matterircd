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
