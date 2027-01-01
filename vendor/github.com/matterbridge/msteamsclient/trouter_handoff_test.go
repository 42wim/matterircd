package msteamsclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type handoffWSConn struct {
	id     int
	conn   *websocket.Conn
	writeM sync.Mutex
	closed chan struct{}
	pings  chan string
}

func (h *handoffWSConn) sendText(frame string) error {
	h.writeM.Lock()
	defer h.writeM.Unlock()

	return h.conn.WriteMessage(websocket.TextMessage, []byte(frame))
}

func (h *handoffWSConn) mustSendText(t *testing.T, frame string) {
	t.Helper()

	err := h.sendText(frame)
	if err != nil {
		t.Fatalf("conn%d sendText: %v", h.id, err)
	}
}

func (h *handoffWSConn) waitPing(t *testing.T) string {
	t.Helper()

	select {
	case id := <-h.pings:
		return id
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for ping on conn%d", h.id)

		return ""
	}
}

func (h *handoffWSConn) close() {
	_ = h.conn.Close()
}

type handoffTestServer struct {
	srv            *httptest.Server
	url            string
	conns          chan *handoffWSConn
	allocCount     atomic.Int32
	endpointCount  atomic.Int32
	registrarCount atomic.Int32
	convSyncCount  atomic.Int32
	onAlloc        func(attempt int, w http.ResponseWriter, r *http.Request) bool
	onEndpoint     func(attempt int, w http.ResponseWriter, r *http.Request) bool
	onConvSync     func(w http.ResponseWriter, r *http.Request) bool
	registrarOK    atomic.Bool
	autoAckPings   atomic.Bool
}

type handoffRoundTripFunc func(*http.Request) (*http.Response, error)

func (f handoffRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func newHandoffTestServer(t *testing.T) *handoffTestServer {
	t.Helper()

	h := &handoffTestServer{
		conns: make(chan *handoffWSConn, 8),
	}
	h.autoAckPings.Store(true)

	upgrader := websocket.Upgrader{
		CheckOrigin: func(*http.Request) bool { return true },
	}

	var connSeq atomic.Int32

	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/v4/a"):
			attempt := int(h.allocCount.Add(1))
			if h.onAlloc != nil && h.onAlloc(attempt, w, r) {
				return
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ccid":     fmt.Sprintf("ccid-%d", attempt),
				"socketio": h.url,
				"surl":     fmt.Sprintf("%s/surl/%d", h.url, attempt),
				"ttl":      "60",
			})
		case strings.HasPrefix(r.URL.Path, "/socket.io/1/websocket/"):
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}

			hc := &handoffWSConn{
				id:     int(connSeq.Add(1)),
				conn:   ws,
				closed: make(chan struct{}),
				pings:  make(chan string, 16),
			}

			h.conns <- hc

			h.serveWSConn(hc)
		case strings.HasPrefix(r.URL.Path, "/socket.io/1/"):
			_, _ = w.Write([]byte("sid123:60:60:websocket"))
		case strings.Contains(r.URL.Path, "/endpoints"):
			attempt := int(h.endpointCount.Add(1))
			if h.onEndpoint != nil && h.onEndpoint(attempt, w, r) {
				return
			}

			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"ep-1"}`))
		case strings.Contains(r.URL.Path, "/conversations"):
			h.convSyncCount.Add(1)

			if h.onConvSync != nil && h.onConvSync(w, r) {
				return
			}

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"conversations":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(h.srv.Close)

	h.url = h.srv.URL

	return h
}

func (h *handoffTestServer) serveWSConn(hc *handoffWSConn) {
	defer func() {
		_ = hc.conn.Close()

		close(hc.closed)
	}()

	for {
		_, data, err := hc.conn.ReadMessage()
		if err != nil {
			return
		}

		ackID, ok := parseSocketIOPingID(string(data))
		if !ok {
			continue
		}

		select {
		case hc.pings <- ackID:
		default:
		}

		if h.autoAckPings.Load() {
			_ = hc.sendText("6:::" + ackID)
		}
	}
}

func (h *handoffTestServer) waitConn(t *testing.T) *handoffWSConn {
	t.Helper()

	select {
	case hc := <-h.conns:
		return hc
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Trouter WebSocket connection")

		return nil
	}
}

type fakeClockTicker struct {
	mu      sync.Mutex
	now     time.Time
	ticksMu sync.Mutex
	ticks   []chan time.Time
	created chan chan time.Time
}

func newFakeClockTicker(base time.Time) *fakeClockTicker {
	return &fakeClockTicker{
		now:     base,
		created: make(chan chan time.Time, 8),
	}
}

func (f *fakeClockTicker) nowFn() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.now
}

func (f *fakeClockTicker) advance(d time.Duration) time.Time {
	f.mu.Lock()
	f.now = f.now.Add(d)
	cur := f.now
	f.mu.Unlock()

	return cur
}

func (f *fakeClockTicker) newTicker(_ time.Duration) (<-chan time.Time, func()) {
	ch := make(chan time.Time, 4)

	f.ticksMu.Lock()
	f.ticks = append(f.ticks, ch)
	f.ticksMu.Unlock()

	f.created <- ch

	return ch, func() {}
}

func (f *fakeClockTicker) waitTicker(t *testing.T) chan time.Time {
	t.Helper()

	select {
	case ch := <-f.created:
		return ch
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for keepalive ticker creation")

		return nil
	}
}

func newHandoffTestClient(t *testing.T, srv *handoffTestServer, clock *fakeClockTicker) *Client {
	t.Helper()

	c := newAuditAuthClient(t, srv.url, "")
	c.connected.Store(true)
	c.watchdogClock = clock.nowFn
	c.trouterTickerFn = clock.newTicker

	baseRT := srv.srv.Client().Transport
	c.httpClient.Transport = handoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "teams.microsoft.com" || r.URL.Host == "edge.skype.com" {
			srv.registrarCount.Add(1)

			if srv.registrarOK.Load() {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{}`)),
					Header:     http.Header{"Content-Type": {"application/json"}},
					Request:    r,
				}, nil
			}

			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader("mock registrar disabled")),
				Header:     make(http.Header),
				Request:    r,
			}, nil
		}

		return baseRT.RoundTrip(r)
	})

	c.authMu.Lock()
	c.tokenState.Endpoints.Trouter = srv.url
	c.authMu.Unlock()

	return c
}

func buildTrouterNewMessageFrame(t *testing.T, envID int64, raw rawChatMessage) string {
	t.Helper()

	resBytes, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("marshal rawChatMessage: %v", err)
	}

	bodyPayload := trouterBodyPayload{
		EventMessages: []trouterEventMessage{{
			ID:           envID,
			ResourceType: "NewMessage",
			Resource:     resBytes,
		}},
	}

	bodyBytes, err := json.Marshal(bodyPayload)
	if err != nil {
		t.Fatalf("marshal trouterBodyPayload: %v", err)
	}

	env := trouterEnvelope{
		ID:     envID,
		Method: "POST",
		URL:    "/v1/users/ME/conversations/ALL/messages",
		Body:   bodyBytes,
	}

	envBytes, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal trouterEnvelope: %v", err)
	}

	return "3:::" + string(envBytes)
}

func waitForMessageType(t *testing.T, ch <-chan *Message, wantType string) *Message {
	t.Helper()

	deadline := time.After(3 * time.Second)

	for {
		select {
		case msg := <-ch:
			if msg.Type == wantType {
				return msg
			}
		case <-deadline:
			t.Fatalf("timed out waiting for message type %q", wantType)

			return nil
		}
	}
}

func waitSignal(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()

	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func waitRunDone(t *testing.T, ch <-chan error, desc string) error {
	t.Helper()

	select {
	case err := <-ch:
		return err
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)

		return nil
	}
}

func assertNoUnexpectedRolloverEvents(t *testing.T, msgCh <-chan *Message) {
	t.Helper()

	for len(msgCh) > 0 {
		msg := <-msgCh
		if msg.Type == EventDisconnected || msg.Type == EventConnected {
			t.Fatalf("unexpected lifecycle event %q after initial connect", msg.Type)
		}

		if msg.Type == EventPosted && msg.Post != nil && msg.Post.ID == "m-dup" {
			t.Fatal("received duplicate m-dup event during overlap")
		}
	}
}

func verifyOverlapDualDelivery(t *testing.T, c *Client, conn1, conn2 *handoffWSConn, convID string) {
	t.Helper()

	dupFrame := buildTrouterNewMessageFrame(t, 10, rawChatMessage{
		ID:             "m-dup",
		ConversationID: convID,
		From:           "https://msg/contacts/8:orgid:alice",
		IMDisplayName:  "Alice",
		MessageType:    "Text",
		Content:        "hello overlap",
	})
	onlyNewFrame := buildTrouterNewMessageFrame(t, 11, rawChatMessage{
		ID:             "m-new",
		ConversationID: convID,
		From:           "https://msg/contacts/8:orgid:bob",
		IMDisplayName:  "Bob",
		MessageType:    "Text",
		Content:        "on new socket",
	})

	conn1.mustSendText(t, dupFrame)
	conn2.mustSendText(t, dupFrame)
	conn2.mustSendText(t, onlyNewFrame)

	gotIDs := make(map[string]int)

	for range 2 {
		ev := waitForMessageType(t, c.MessageChan, EventPosted)
		gotIDs[ev.Post.ID]++
	}

	if gotIDs["m-dup"] != 1 || gotIDs["m-new"] != 1 {
		t.Fatalf("unexpected overlap events: %+v", gotIDs)
	}
}

func TestTrouterMakeBeforeBreakSeamlessRollover(t *testing.T) {
	srv := newHandoffTestServer(t)
	clock := newFakeClockTicker(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	c := newHandoffTestClient(t, srv, clock)

	overlapEntered := make(chan struct{}, 2)
	overlapRelease := make(chan struct{})

	c.trouterOverlapWait = func(oldSessCtx, nextCtx context.Context, nextExited <-chan struct{}) {
		overlapEntered <- struct{}{}

		select {
		case <-oldSessCtx.Done():
		case <-nextCtx.Done():
		case <-nextExited:
		case <-overlapRelease:
		}
	}

	var (
		connectCount    atomic.Int32
		disconnectCount atomic.Int32
	)

	c.OnWsConnect = func() { connectCount.Add(1) }
	c.OnWsDisconnect = func(error) { disconnectCount.Add(1) }

	runCtx, cancelRun := context.WithCancel(t.Context())
	runDone := make(chan error, 1)

	go func() {
		runDone <- c.runTrouterSession(runCtx, false)
	}()

	conn1 := srv.waitConn(t)
	tick1 := clock.waitTicker(t)

	waitForMessageType(t, c.MessageChan, EventConnected)

	// Tick 1 (+20s): below 30s expiresAt; normal heartbeat ping only.
	tick1 <- clock.advance(20 * time.Second)

	_ = conn1.waitPing(t)

	// Tick 2 (+20s -> +40s > 30s): triggers proactive rollover conn1 -> conn2.
	tick1 <- clock.advance(20 * time.Second)

	conn2 := srv.waitConn(t)
	tick2 := clock.waitTicker(t)

	waitSignal(t, overlapEntered, "first rollover overlap")

	if !c.WsConnected() {
		t.Fatal("expected WsConnected() to stay true during overlap")
	}

	convID := "19:chan-rollover@thread.tacv2"
	verifyOverlapDualDelivery(t, c, conn1, conn2, convID)

	// Release overlap; conn1 closes cleanly while conn2 remains active.
	overlapRelease <- struct{}{}

	waitSignal(t, conn1.closed, "conn1 close after overlap")

	if !c.WsConnected() {
		t.Fatal("expected WsConnected() to stay true after conn1 closed")
	}

	// Trigger a second chained rollover conn2 -> conn3 (+20s then +20s -> +80s > 70s).
	tick2 <- clock.advance(20 * time.Second)

	_ = conn2.waitPing(t)

	tick2 <- clock.advance(20 * time.Second)

	conn3 := srv.waitConn(t)
	_ = clock.waitTicker(t)

	waitSignal(t, overlapEntered, "second rollover overlap")

	overlapRelease <- struct{}{}

	waitSignal(t, conn2.closed, "conn2 close after second overlap")

	conn3.mustSendText(t, buildTrouterNewMessageFrame(t, 12, rawChatMessage{
		ID:             "m-conn3",
		ConversationID: convID,
		From:           "https://msg/contacts/8:orgid:carol",
		IMDisplayName:  "Carol",
		MessageType:    "Text",
		Content:        "after second rollover",
	}))

	ev3 := waitForMessageType(t, c.MessageChan, EventPosted)
	if ev3.Post.ID != "m-conn3" {
		t.Fatalf("expected m-conn3, got %s", ev3.Post.ID)
	}

	cancelRun()
	c.closeActiveWS()

	_ = waitRunDone(t, runDone, "runTrouterSession shutdown")

	c.wg.Wait()

	if got := disconnectCount.Load(); got != 0 {
		t.Fatalf("expected 0 OnWsDisconnect calls across rollovers, got %d", got)
	}

	if got := connectCount.Load(); got != 1 {
		t.Fatalf("expected 1 OnWsConnect call (initial only), got %d", got)
	}

	if got := srv.convSyncCount.Load(); got != 0 {
		t.Fatalf("expected 0 UpdateChannels calls across rollovers, got %d", got)
	}

	assertNoUnexpectedRolloverEvents(t, c.MessageChan)
}

func dispatchDuplicateConcurrently(t *testing.T, c *Client, resourceType string, raw rawChatMessage) []*Message {
	t.Helper()

	resBytes, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("marshal rawChatMessage: %v", err)
	}

	ev := &trouterEventMessage{
		ResourceType: resourceType,
		Resource:     resBytes,
	}

	start := make(chan struct{})

	var wg sync.WaitGroup

	for range 2 {
		wg.Go(func() {
			<-start
			c.handleTrouterEvent(ev)
		})
	}

	close(start)
	wg.Wait()

	return drainMessageTypes(c.MessageChan)
}

func drainMessageTypes(ch <-chan *Message) []*Message {
	var out []*Message
	for len(ch) > 0 {
		out = append(out, <-ch)
	}

	return out
}

func TestTrouterOverlapChatEventDeduplication(t *testing.T) {
	c := New(Credentials{})
	convID := "19:overlap-dedup@thread.tacv2"

	evs := dispatchDuplicateConcurrently(t, c, "NewMessage", rawChatMessage{
		ID:             "m1",
		ConversationID: convID,
		From:           "https://msg/contacts/8:orgid:alice",
		IMDisplayName:  "Alice",
		MessageType:    "Text",
		Content:        "original",
	})
	if len(evs) != 1 || evs[0].Type != EventPosted {
		t.Fatalf("expected 1 EventPosted, got %d (%+v)", len(evs), evs)
	}

	evs = dispatchDuplicateConcurrently(t, c, "MessageUpdate", rawChatMessage{
		ID:             "m1",
		ConversationID: convID,
		From:           "https://msg/contacts/8:orgid:alice",
		IMDisplayName:  "Alice",
		MessageType:    "Text",
		Content:        "edited body",
		Properties:     rawMsgProps{EditTime: json.RawMessage(`"1700000001000"`)},
	})
	if len(evs) != 1 || evs[0].Type != EventPostEdited {
		t.Fatalf("expected 1 EventPostEdited, got %d (%+v)", len(evs), evs)
	}

	evs = dispatchDuplicateConcurrently(t, c, "MessageUpdate", rawChatMessage{
		ID:             "m1",
		ConversationID: convID,
		From:           "https://msg/contacts/8:orgid:alice",
		IMDisplayName:  "Alice",
		MessageType:    "Text",
		Content:        "edited body",
		Properties: rawMsgProps{
			EditTime: json.RawMessage(`"1700000001000"`),
			Emotions: json.RawMessage(`[{"key":"like","users":[{"mri":"8:orgid:bob","time":1700000002000}]}]`),
		},
	})
	if len(evs) != 1 || evs[0].Type != EventReactionAdded {
		t.Fatalf("expected 1 EventReactionAdded, got %d (%+v)", len(evs), evs)
	}

	evs = dispatchDuplicateConcurrently(t, c, "MessageUpdate", rawChatMessage{
		ID:             "m1",
		ConversationID: convID,
		From:           "https://msg/contacts/8:orgid:alice",
		IMDisplayName:  "Alice",
		MessageType:    "Text",
		Content:        "edited body",
		Properties: rawMsgProps{
			EditTime: json.RawMessage(`"1700000001000"`),
			Emotions: json.RawMessage(`[]`),
		},
	})
	if len(evs) != 1 || evs[0].Type != EventReactionRemoved {
		t.Fatalf("expected 1 EventReactionRemoved, got %d (%+v)", len(evs), evs)
	}

	evs = dispatchDuplicateConcurrently(t, c, "MessageUpdate", rawChatMessage{
		ID:             "m1",
		ConversationID: convID,
		From:           "https://msg/contacts/8:orgid:alice",
		MessageType:    "Text",
		Content:        "",
		Properties:     rawMsgProps{DeleteTime: json.RawMessage(`"1700000003000"`)},
	})
	if len(evs) != 1 || evs[0].Type != EventPostDeleted {
		t.Fatalf("expected 1 EventPostDeleted, got %d (%+v)", len(evs), evs)
	}

	if evs[0].Post == nil || evs[0].Post.ContentText != "edited body" {
		t.Fatalf("expected enriched deleted content 'edited body', got %+v", evs[0].Post)
	}
}

func TestTrouterOverlapActivityEventDeduplication(t *testing.T) {
	c := New(Credentials{})
	convID := "19:overlap-act@thread.tacv2"

	c.Users.mu.Lock()
	c.Users.conversations[convID] = &Conversation{
		ID:    convID,
		Type:  ConversationChannel,
		Topic: "initial",
	}
	c.Users.mu.Unlock()

	cases := []struct {
		id       string
		msgType  string
		content  string
		wantType string
	}{
		{id: "act-topic-1", msgType: "ThreadActivity/TopicUpdate", content: "<topicupdate><value>new topic</value></topicupdate>", wantType: EventChannelTopic},
		{id: "act-topic-2", msgType: "ThreadActivity/TopicUpdate", content: "<topicupdate><value>new topic</value></topicupdate>", wantType: EventChannelTopic},
		{id: "act-add-1", msgType: "ThreadActivity/AddMember", content: "<addmember><target>8:orgid:bob</target></addmember>", wantType: EventMemberAdded},
		{id: "act-del-1", msgType: "ThreadActivity/DeleteMember", content: "<deletemember><target>8:orgid:bob</target></deletemember>", wantType: EventMemberRemoved},
	}

	for _, tc := range cases {
		evs := dispatchDuplicateConcurrently(t, c, "NewMessage", rawChatMessage{
			ID:             tc.id,
			ConversationID: convID,
			From:           "https://msg/contacts/8:orgid:alice",
			MessageType:    tc.msgType,
			Content:        tc.content,
		})
		if len(evs) != 1 || evs[0].Type != tc.wantType {
			t.Fatalf("%s: expected 1 %s, got %d (%+v)", tc.id, tc.wantType, len(evs), evs)
		}
	}
}

func TestTrouterEmittedEventsFullChanAndLogoutPurge(t *testing.T) {
	c := New(Credentials{})
	convID := "19:overlap-full@thread.tacv2"

	c.MessageChan = make(chan *Message, 1)

	c.MessageChan <- &Message{Type: EventTyping}

	resBytes, err := json.Marshal(rawChatMessage{
		ID:             "act-full-1",
		ConversationID: convID,
		From:           "https://msg/contacts/8:orgid:alice",
		MessageType:    "ThreadActivity/TopicUpdate",
		Content:        "<topicupdate><value>blocked</value></topicupdate>",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	ev := &trouterEventMessage{ResourceType: "NewMessage", Resource: resBytes}
	c.handleTrouterEvent(ev)

	if c.emittedEvents.Len() != 0 {
		t.Fatal("expected dropped activity event not to poison emittedEvents")
	}

	<-c.MessageChan
	c.handleTrouterEvent(ev)

	if c.emittedEvents.Len() != 1 {
		t.Fatalf("expected emittedEvents len=1 after delivery, got %d", c.emittedEvents.Len())
	}

	err = c.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	if c.emittedEvents.Len() != 0 {
		t.Fatalf("expected Logout to purge emittedEvents, got %d", c.emittedEvents.Len())
	}
}

func TestTrouterRolloverFallbackTransientError(t *testing.T) {
	srv := newHandoffTestServer(t)
	srv.onAlloc = func(attempt int, w http.ResponseWriter, _ *http.Request) bool {
		if attempt == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("edge unavailable"))

			return true
		}

		return false
	}

	clock := newFakeClockTicker(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	c := newHandoffTestClient(t, srv, clock)

	discCh := make(chan error, 2)
	c.OnWsDisconnect = func(err error) { discCh <- err }

	runDone := make(chan error, 1)
	go func() {
		runDone <- c.runTrouterSession(t.Context(), false)
	}()

	_ = srv.waitConn(t)
	tick1 := clock.waitTicker(t)

	waitForMessageType(t, c.MessageChan, EventConnected)

	tick1 <- clock.advance(35 * time.Second)

	runErr := waitRunDone(t, runDone, "fallback disconnect")

	c.wg.Wait()

	if errors.Is(runErr, ErrRoutineReconnect) {
		t.Fatalf("expected failed proactive rollover not to be classified as ErrRoutineReconnect, got %v", runErr)
	}

	if !strings.Contains(runErr.Error(), "HTTP 503") {
		t.Fatalf("expected root-cause HTTP 503 error to be preserved, got %v", runErr)
	}

	if len(discCh) != 1 {
		t.Fatalf("expected 1 OnWsDisconnect call, got %d", len(discCh))
	}

	cbErr := <-discCh
	if errors.Is(cbErr, ErrRoutineReconnect) || !strings.Contains(cbErr.Error(), "HTTP 503") {
		t.Fatalf("expected OnWsDisconnect to carry non-routine HTTP 503 error, got %v", cbErr)
	}

	discEv := waitForMessageType(t, c.MessageChan, EventDisconnected)
	if errors.Is(discEv.Err, ErrRoutineReconnect) || !strings.Contains(discEv.Err.Error(), "HTTP 503") {
		t.Fatalf("expected EventDisconnected to carry non-routine HTTP 503 error, got %v", discEv.Err)
	}
}

func TestTrouterRolloverFallbackAuthExpired(t *testing.T) {
	srv := newHandoffTestServer(t)
	srv.onAlloc = func(attempt int, w http.ResponseWriter, _ *http.Request) bool {
		if attempt == 2 {
			w.WriteHeader(http.StatusUnauthorized)

			return true
		}

		return false
	}

	clock := newFakeClockTicker(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	c := newHandoffTestClient(t, srv, clock)

	var discCount atomic.Int32

	discCh := make(chan error, 4)
	c.OnWsDisconnect = func(err error) {
		discCount.Add(1)

		discCh <- err
	}

	runDone := make(chan error, 1)
	go func() {
		runDone <- c.runTrouterSession(t.Context(), false)
	}()

	_ = srv.waitConn(t)
	tick1 := clock.waitTicker(t)

	waitForMessageType(t, c.MessageChan, EventConnected)

	tick1 <- clock.advance(35 * time.Second)

	runErr := waitRunDone(t, runDone, "ErrAuthExpired exit")

	c.wg.Wait()

	if !errors.Is(runErr, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired, got %v", runErr)
	}

	if !c.sessionExpired.Load() || c.Connected() || c.WsConnected() {
		t.Fatalf("expected session expired and disconnected, expired=%v conn=%v ws=%v",
			c.sessionExpired.Load(), c.Connected(), c.WsConnected())
	}

	if got := discCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 OnWsDisconnect call on auth expiry, got %d", got)
	}

	cbErr := <-discCh
	if !errors.Is(cbErr, ErrAuthExpired) {
		t.Fatalf("expected OnWsDisconnect ErrAuthExpired, got %v", cbErr)
	}
}

func TestTrouterRolloverDeferredWhileResyncPending(t *testing.T) {
	srv := newHandoffTestServer(t)
	resyncStarted := make(chan struct{}, 1)
	resyncRelease := make(chan struct{})

	srv.onConvSync = func(w http.ResponseWriter, r *http.Request) bool {
		select {
		case resyncStarted <- struct{}{}:
		default:
		}

		select {
		case <-r.Context().Done():
		case <-resyncRelease:
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"conversations":[]}`))

		return true
	}

	clock := newFakeClockTicker(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	c := newHandoffTestClient(t, srv, clock)

	runDone := make(chan error, 1)
	go func() {
		runDone <- c.runTrouterSession(t.Context(), true)
	}()

	_ = srv.waitConn(t)
	tick1 := clock.waitTicker(t)

	waitSignal(t, resyncStarted, "resyncAfterReconnect start")

	tick1 <- clock.advance(35 * time.Second)

	runErr := waitRunDone(t, runDone, "fallback while resync pending")

	close(resyncRelease)
	c.wg.Wait()

	if !errors.Is(runErr, ErrRoutineReconnect) {
		t.Fatalf("expected ErrRoutineReconnect while resync pending, got %v", runErr)
	}

	if got := srv.allocCount.Load(); got != 1 {
		t.Fatalf("expected rollover not to allocate replacement while resync pending, allocCount=%d", got)
	}
}

func TestTrouterRolloverRaceSuspendMidDial(t *testing.T) {
	srv := newHandoffTestServer(t)
	alloc2Started := make(chan struct{})
	alloc2Release := make(chan struct{})

	srv.onAlloc = func(attempt int, _ http.ResponseWriter, _ *http.Request) bool {
		if attempt == 2 {
			close(alloc2Started)
			<-alloc2Release
		}

		return false
	}

	clock := newFakeClockTicker(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	c := newHandoffTestClient(t, srv, clock)

	runDone := make(chan error, 1)
	go func() {
		runDone <- c.runTrouterSession(t.Context(), false)
	}()

	conn1 := srv.waitConn(t)
	tick1 := clock.waitTicker(t)

	waitForMessageType(t, c.MessageChan, EventConnected)

	tick1 <- clock.advance(35 * time.Second)

	waitSignal(t, alloc2Started, "replacement /v4/a start")

	claimed := c.claimSuspendWS()
	if claimed == nil {
		t.Fatal("expected claimSuspendWS to claim active conn1")
	}

	_ = claimed.Close()

	close(alloc2Release)

	runErr := waitRunDone(t, runDone, "runTrouterSession after suspend claim")

	c.wg.Wait()

	waitSignal(t, conn1.closed, "conn1 close")

	if errors.Is(runErr, ErrRoutineReconnect) || !errors.Is(runErr, errSuspendResume) {
		t.Fatalf("expected non-routine errSuspendResume, got %v", runErr)
	}

	if c.WsConnected() {
		t.Fatal("expected WsConnected() false after suspend claim")
	}
}

func TestTrouterRolloverRaceSuspendDuringOverlap(t *testing.T) {
	srv := newHandoffTestServer(t)
	clock := newFakeClockTicker(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	c := newHandoffTestClient(t, srv, clock)

	overlapEntered := make(chan struct{})
	overlapExited := make(chan struct{})

	c.trouterOverlapWait = func(oldSessCtx, nextCtx context.Context, nextExited <-chan struct{}) {
		close(overlapEntered)

		select {
		case <-oldSessCtx.Done():
		case <-nextCtx.Done():
		case <-nextExited:
		}

		close(overlapExited)
	}

	runDone := make(chan error, 1)
	go func() {
		runDone <- c.runTrouterSession(t.Context(), false)
	}()

	conn1 := srv.waitConn(t)
	tick1 := clock.waitTicker(t)

	waitForMessageType(t, c.MessageChan, EventConnected)

	tick1 <- clock.advance(35 * time.Second)

	conn2 := srv.waitConn(t)
	_ = clock.waitTicker(t)

	waitSignal(t, overlapEntered, "overlap entry")

	claimed := c.claimSuspendWS()
	if claimed == nil {
		t.Fatal("expected claimSuspendWS to claim swapped conn2")
	}

	_ = claimed.Close()

	waitSignal(t, overlapExited, "overlap abort on conn2 exit")
	waitSignal(t, conn1.closed, "conn1 close")
	waitSignal(t, conn2.closed, "conn2 close")

	runErr := waitRunDone(t, runDone, "runTrouterSession after overlap suspend")

	c.wg.Wait()

	if errors.Is(runErr, ErrRoutineReconnect) || !errors.Is(runErr, errSuspendResume) {
		t.Fatalf("expected errSuspendResume after overlap suspend, got %v", runErr)
	}
}

func TestTrouterRolloverRaceEarlyOldSocketCloseDuringOverlap(t *testing.T) {
	srv := newHandoffTestServer(t)
	clock := newFakeClockTicker(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	c := newHandoffTestClient(t, srv, clock)

	overlapEntered := make(chan struct{})
	overlapExited := make(chan struct{})

	c.trouterOverlapWait = func(oldSessCtx, nextCtx context.Context, nextExited <-chan struct{}) {
		close(overlapEntered)

		select {
		case <-oldSessCtx.Done():
		case <-nextCtx.Done():
		case <-nextExited:
		}

		close(overlapExited)
	}

	var discCount atomic.Int32

	c.OnWsDisconnect = func(error) { discCount.Add(1) }

	runCtx, cancelRun := context.WithCancel(t.Context())
	runDone := make(chan error, 1)

	go func() {
		runDone <- c.runTrouterSession(runCtx, false)
	}()

	conn1 := srv.waitConn(t)
	tick1 := clock.waitTicker(t)

	waitForMessageType(t, c.MessageChan, EventConnected)

	tick1 <- clock.advance(35 * time.Second)

	conn2 := srv.waitConn(t)
	_ = clock.waitTicker(t)

	waitSignal(t, overlapEntered, "overlap entry")

	conn1.mustSendText(t, "0::")

	waitSignal(t, overlapExited, "overlap exit on early conn1 close")
	waitSignal(t, conn1.closed, "conn1 close")

	conn2.mustSendText(t, buildTrouterNewMessageFrame(t, 20, rawChatMessage{
		ID:             "m-after-early-old-close",
		ConversationID: "19:early@thread.tacv2",
		From:           "https://msg/contacts/8:orgid:alice",
		IMDisplayName:  "Alice",
		MessageType:    "Text",
		Content:        "still connected",
	}))

	ev := waitForMessageType(t, c.MessageChan, EventPosted)
	if ev.Post.ID != "m-after-early-old-close" {
		t.Fatalf("unexpected post ID %q", ev.Post.ID)
	}

	cancelRun()
	c.closeActiveWS()

	_ = waitRunDone(t, runDone, "runTrouterSession shutdown")

	c.wg.Wait()

	if got := discCount.Load(); got != 0 {
		t.Fatalf("expected 0 OnWsDisconnect calls, got %d", got)
	}
}

func TestTrouterRolloverRaceLogoutDuringOverlap(t *testing.T) {
	srv := newHandoffTestServer(t)
	clock := newFakeClockTicker(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	c := newHandoffTestClient(t, srv, clock)

	overlapEntered := make(chan struct{})

	c.trouterOverlapWait = func(oldSessCtx, nextCtx context.Context, nextExited <-chan struct{}) {
		close(overlapEntered)

		select {
		case <-oldSessCtx.Done():
		case <-nextCtx.Done():
		case <-nextExited:
		}
	}

	var discCount atomic.Int32

	c.OnWsDisconnect = func(error) { discCount.Add(1) }

	loginCtx, loginCancel := context.WithCancel(t.Context())

	c.Lock()
	c.Ctx = loginCtx
	c.loginCancel = loginCancel
	c.Unlock()

	c.wg.Go(func() {
		_ = c.runTrouterSession(loginCtx, false)
	})

	conn1 := srv.waitConn(t)
	tick1 := clock.waitTicker(t)

	waitForMessageType(t, c.MessageChan, EventConnected)

	tick1 <- clock.advance(35 * time.Second)

	conn2 := srv.waitConn(t)
	_ = clock.waitTicker(t)

	waitSignal(t, overlapEntered, "overlap entry")

	err := c.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	waitSignal(t, conn1.closed, "conn1 close on Logout")
	waitSignal(t, conn2.closed, "conn2 close on Logout")

	if got := discCount.Load(); got != 0 {
		t.Fatalf("expected 0 OnWsDisconnect calls on Logout, got %d", got)
	}
}

func TestTrouterRolloverRaceAbnormalCloseBeforeSwap(t *testing.T) {
	srv := newHandoffTestServer(t)
	alloc2Started := make(chan struct{})
	alloc2Release := make(chan struct{})

	srv.onAlloc = func(attempt int, _ http.ResponseWriter, _ *http.Request) bool {
		if attempt == 2 {
			close(alloc2Started)
			<-alloc2Release
		}

		return false
	}

	clock := newFakeClockTicker(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	c := newHandoffTestClient(t, srv, clock)

	runDone := make(chan error, 1)
	go func() {
		runDone <- c.runTrouterSession(t.Context(), false)
	}()

	conn1 := srv.waitConn(t)
	tick1 := clock.waitTicker(t)

	waitForMessageType(t, c.MessageChan, EventConnected)

	tick1 <- clock.advance(35 * time.Second)

	waitSignal(t, alloc2Started, "alloc2 start")

	conn1.close()

	runErr := waitRunDone(t, runDone, "runTrouterSession after conn1 abnormal close")

	close(alloc2Release)
	c.wg.Wait()

	if errors.Is(runErr, ErrRoutineReconnect) {
		t.Fatalf("expected non-routine error on abnormal conn1 close, got %v", runErr)
	}

	if c.WsConnected() {
		t.Fatal("expected WsConnected() false after abnormal close")
	}
}

func startAsyncWsPing(ctx context.Context, c *Client) <-chan error {
	errCh := make(chan error, 1)

	go func() {
		errCh <- c.WsPing(ctx)
	}()

	return errCh
}

func TestTrouterRolloverWsPingIsolation(t *testing.T) {
	srv := newHandoffTestServer(t)
	srv.autoAckPings.Store(false)

	clock := newFakeClockTicker(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	c := newHandoffTestClient(t, srv, clock)

	overlapEntered := make(chan struct{})
	overlapRelease := make(chan struct{})

	c.trouterOverlapWait = func(oldSessCtx, nextCtx context.Context, nextExited <-chan struct{}) {
		close(overlapEntered)

		select {
		case <-oldSessCtx.Done():
		case <-nextCtx.Done():
		case <-nextExited:
		case <-overlapRelease:
		}
	}

	runCtx, cancelRun := context.WithCancel(t.Context())
	runDone := make(chan error, 1)

	go func() {
		runDone <- c.runTrouterSession(runCtx, false)
	}()

	conn1 := srv.waitConn(t)
	tick1 := clock.waitTicker(t)

	waitForMessageType(t, c.MessageChan, EventConnected)

	// Two in-flight WsPings on conn1 before rollover:
	// - ping1Acked is acknowledged during overlap and must succeed.
	// - ping1Unacked stays unacked until conn1 closes and must fail with errTrouterClosed.
	ping1AckedErr := startAsyncWsPing(t.Context(), c)
	ping1AckID := conn1.waitPing(t)

	ping1UnackedErr := startAsyncWsPing(t.Context(), c)
	_ = conn1.waitPing(t)

	tick1 <- clock.advance(35 * time.Second)

	conn2 := srv.waitConn(t)
	_ = clock.waitTicker(t)

	waitSignal(t, overlapEntered, "overlap entry")

	conn1.mustSendText(t, "6:::"+ping1AckID)

	err := waitRunDone(t, ping1AckedErr, "ping1Acked")
	if err != nil {
		t.Fatalf("expected conn1 ping acked during overlap to succeed, got %v", err)
	}

	ping2Err := startAsyncWsPing(t.Context(), c)
	ping2ID := conn2.waitPing(t)

	close(overlapRelease)
	waitSignal(t, conn1.closed, "conn1 close")

	err = waitRunDone(t, ping1UnackedErr, "ping1Unacked")
	if !errors.Is(err, errTrouterClosed) {
		t.Fatalf("expected ping1Unacked to fail with errTrouterClosed, got %v", err)
	}

	select {
	case pingErr := <-ping2Err:
		t.Fatalf("ping2 on conn2 must not be failed by conn1 close, got %v", pingErr)
	case <-time.After(50 * time.Millisecond):
	}

	conn2.mustSendText(t, "6:::"+ping2ID)

	err = waitRunDone(t, ping2Err, "ping2")
	if err != nil {
		t.Fatalf("expected ping2 on conn2 to succeed, got %v", err)
	}

	cancelRun()
	c.closeActiveWS()

	_ = waitRunDone(t, runDone, "runTrouterSession shutdown")

	c.wg.Wait()
}

func TestTrouterMakeBeforeBreakRegistrarMode(t *testing.T) {
	srv := newHandoffTestServer(t)
	srv.registrarOK.Store(true)

	clock := newFakeClockTicker(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	c := newHandoffTestClient(t, srv, clock)

	c.trouterOverlapWait = func(context.Context, context.Context, <-chan struct{}) {}

	var discCount atomic.Int32

	c.OnWsDisconnect = func(error) { discCount.Add(1) }

	runCtx, cancelRun := context.WithCancel(t.Context())
	runDone := make(chan error, 1)

	go func() {
		runDone <- c.runTrouterSession(runCtx, false)
	}()

	conn1 := srv.waitConn(t)
	tick1 := clock.waitTicker(t)

	waitForMessageType(t, c.MessageChan, EventConnected)

	tick1 <- clock.advance(35 * time.Second)

	conn2 := srv.waitConn(t)
	_ = clock.waitTicker(t)

	waitSignal(t, conn1.closed, "conn1 close after registrar rollover")

	conn2.mustSendText(t, buildTrouterNewMessageFrame(t, 30, rawChatMessage{
		ID:             "m-registrar",
		ConversationID: "19:reg@thread.tacv2",
		From:           "https://msg/contacts/8:orgid:alice",
		IMDisplayName:  "Alice",
		MessageType:    "Text",
		Content:        "via registrar",
	}))

	ev := waitForMessageType(t, c.MessageChan, EventPosted)
	if ev.Post.ID != "m-registrar" {
		t.Fatalf("expected m-registrar, got %q", ev.Post.ID)
	}

	cancelRun()
	c.closeActiveWS()

	_ = waitRunDone(t, runDone, "registrar runTrouterSession shutdown")

	c.wg.Wait()

	if got := srv.registrarCount.Load(); got != 2 {
		t.Fatalf("expected 2 registrar registrations (initial + rollover), got %d", got)
	}

	if got := srv.endpointCount.Load(); got != 0 {
		t.Fatalf("expected 0 legacy /endpoints calls in registrar mode, got %d", got)
	}

	if got := discCount.Load(); got != 0 {
		t.Fatalf("expected 0 OnWsDisconnect calls, got %d", got)
	}
}

func TestTrouterRolloverRaceSwapRejectedClosesReplacement(t *testing.T) {
	srv := newHandoffTestServer(t)
	ep2Started := make(chan struct{})
	ep2Release := make(chan struct{})

	srv.onEndpoint = func(attempt int, _ http.ResponseWriter, _ *http.Request) bool {
		// Initial session invokes PUT /endpoints (1) + POST /active (2);
		// rollover invokes PUT /endpoints (3) after conn2 has already been dialed.
		if attempt == 3 {
			close(ep2Started)
			<-ep2Release
		}

		return false
	}

	clock := newFakeClockTicker(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	c := newHandoffTestClient(t, srv, clock)

	runDone := make(chan error, 1)
	go func() {
		runDone <- c.runTrouterSession(t.Context(), false)
	}()

	conn1 := srv.waitConn(t)
	tick1 := clock.waitTicker(t)

	waitForMessageType(t, c.MessageChan, EventConnected)

	tick1 <- clock.advance(35 * time.Second)

	// Wait until conn2 is dialed and establishTrouter reaches PUT /endpoints.
	conn2 := srv.waitConn(t)
	waitSignal(t, ep2Started, "replacement /endpoints start")

	// Claim suspend without closing conn1 yet so oldSessCtx stays live while
	// establishTrouter completes and enters swapTrouterSession.
	claimed := c.claimSuspendWS()
	if claimed == nil {
		t.Fatal("expected claimSuspendWS to claim conn1")
	}

	close(ep2Release)

	// swapTrouterSession must reject conn2 and close it immediately.
	waitSignal(t, conn2.closed, "rejected replacement conn2 close")

	_ = claimed.Close()

	runErr := waitRunDone(t, runDone, "runTrouterSession after rejected swap")

	c.wg.Wait()

	waitSignal(t, conn1.closed, "conn1 close")

	if errors.Is(runErr, ErrRoutineReconnect) || !errors.Is(runErr, errSuspendResume) {
		t.Fatalf("expected errSuspendResume after rejected swap, got %v", runErr)
	}
}

func TestTrouterRolloverRaceNewSocketFailsDuringOverlap(t *testing.T) {
	srv := newHandoffTestServer(t)
	clock := newFakeClockTicker(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	c := newHandoffTestClient(t, srv, clock)

	overlapEntered := make(chan struct{})
	overlapExited := make(chan struct{})

	c.trouterOverlapWait = func(oldSessCtx, nextCtx context.Context, nextExited <-chan struct{}) {
		close(overlapEntered)

		select {
		case <-oldSessCtx.Done():
		case <-nextCtx.Done():
		case <-nextExited:
		}

		close(overlapExited)
	}

	runDone := make(chan error, 1)
	go func() {
		runDone <- c.runTrouterSession(t.Context(), false)
	}()

	conn1 := srv.waitConn(t)
	tick1 := clock.waitTicker(t)

	waitForMessageType(t, c.MessageChan, EventConnected)

	tick1 <- clock.advance(35 * time.Second)

	conn2 := srv.waitConn(t)
	_ = clock.waitTicker(t)

	waitSignal(t, overlapEntered, "overlap entry")

	// Server abruptly drops conn2 during overlap while conn1 is still open.
	conn2.close()

	waitSignal(t, overlapExited, "overlap abort on conn2 failure")
	waitSignal(t, conn1.closed, "conn1 close after conn2 failure")

	runErr := waitRunDone(t, runDone, "runTrouterSession after conn2 failure")

	c.wg.Wait()

	if errors.Is(runErr, ErrRoutineReconnect) {
		t.Fatalf("expected non-routine error on abnormal conn2 close during overlap, got %v", runErr)
	}

	if c.WsConnected() {
		t.Fatal("expected WsConnected() false after conn2 failure")
	}
}
