package slackclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/slack-go/slack"
)

func newTestWSServer(t *testing.T, handler func(conn *websocket.Conn, connIdx int)) (string, *atomic.Int32) {
	t.Helper()

	var connCount atomic.Int32

	upgrader := websocket.Upgrader{
		CheckOrigin: func(*http.Request) bool { return true },
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		idx := int(connCount.Add(1))
		handler(conn, idx)
	}))

	t.Cleanup(srv.Close)

	return "ws" + strings.TrimPrefix(srv.URL, "http"), &connCount
}

func respondToPings(conn *websocket.Conn) {
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}

		var ping slack.Ping

		err = json.Unmarshal(data, &ping)
		if err == nil && ping.Type == "ping" {
			_ = conn.WriteJSON(slack.Pong{
				Type:      "pong",
				ReplyTo:   ping.ID,
				Timestamp: ping.Timestamp,
			})
		}
	}
}

func waitForRTMEvent[T any](t *testing.T, ch <-chan slack.RTMEvent, timeout time.Duration) T {
	t.Helper()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				var zero T

				t.Fatalf("incomingEvents closed before receiving %T", zero)
			}

			if typed, ok := ev.Data.(T); ok {
				return typed
			}
		case <-timer.C:
			var zero T

			t.Fatalf("timed out waiting for %T", zero)
		}
	}
}

func newTestRTM(wsURL string, connectFn func(context.Context) (*slack.Info, string, error)) *slackRTM {
	ctx, cancel := context.WithCancel(context.Background())

	if connectFn == nil {
		connectFn = func(context.Context) (*slack.Info, string, error) {
			return &slack.Info{
				Team: &slack.Team{ID: "T1", Name: "TestTeam"},
				User: &slack.UserDetails{ID: "U1", Name: "tester"},
			}, wsURL, nil
		}
	}

	return &slackRTM{
		ctx:            ctx,
		cancel:         cancel,
		done:           make(chan struct{}),
		incomingEvents: make(chan slack.RTMEvent, rtmIncomingBuffer),
		outgoing:       make(chan any, rtmOutgoingBuffer),
		pingInterval:   25 * time.Millisecond,
		deadmanTimeout: 100 * time.Millisecond,
		initialBackoff: 10 * time.Millisecond,
		maxBackoff:     50 * time.Millisecond,
		connectTimeout: 2 * time.Second,
		connectRTM:     connectFn,
		dialWS:         websocket.DefaultDialer.DialContext,
	}
}

func drainReadUntilClose(conn *websocket.Conn) {
	for {
		_, _, err := conn.ReadMessage()
		if err != nil {
			return
		}
	}
}

func assertStaysHealthyWithPongs(t *testing.T, ch <-chan slack.RTMEvent, dur time.Duration) {
	t.Helper()

	timer := time.NewTimer(dur)
	defer timer.Stop()

	pongs := 0

	for {
		select {
		case ev := <-ch:
			switch d := ev.Data.(type) {
			case *slack.LatencyReport:
				pongs++
			case *slack.DisconnectedEvent:
				t.Fatalf("unexpected disconnect on healthy replacement connection: cause=%v", d.Cause)
			}
		case <-timer.C:
			if pongs == 0 {
				t.Fatal("expected at least one pong LatencyReport on replacement connection")
			}

			return
		}
	}
}

func TestSlackRTMDeadmanAndRateLimitBackoffDoNotLoop(t *testing.T) {
	// Conn 1 ignores pings (triggering ErrRTMDeadman); Conn 2 replies to pings.
	// Between Conn 1 and Conn 2, connectRTM returns a 429 RateLimitedError whose
	// RetryAfter exceeds deadmanTimeout — reproducing the slack-go bugs where:
	//   1. An orphaned reader goroutine killed Conn 2..N in <1ms (cause=signaled).
	//   2. A stale killChannel signal skipped the 429 backoff.
	//   3. A never-reset pingDeadman killed Conn 2 in <1ms right after backoff.
	wsURL, connCount := newTestWSServer(t, func(conn *websocket.Conn, idx int) {
		if idx == 1 {
			drainReadUntilClose(conn)

			return
		}

		respondToPings(conn)
	})

	var (
		connectCalls atomic.Int32
		retryAfter   = 180 * time.Millisecond
		rateLimitAt  atomic.Int64
		secondDialAt atomic.Int64
	)

	rtm := newTestRTM(wsURL, func(context.Context) (*slack.Info, string, error) {
		call := connectCalls.Add(1)
		if call == 2 {
			rateLimitAt.Store(time.Now().UnixNano())

			return nil, "", &slack.RateLimitedError{RetryAfter: retryAfter}
		}

		if call == 3 {
			secondDialAt.Store(time.Now().UnixNano())
		}

		return &slack.Info{Team: &slack.Team{ID: "T1", Name: "TestTeam"}}, wsURL, nil
	})
	rtm.pingInterval = 20 * time.Millisecond
	rtm.deadmanTimeout = 70 * time.Millisecond

	go rtm.run()

	t.Cleanup(func() { _ = rtm.disconnect(2 * time.Second) })

	conn1 := waitForRTMEvent[*slack.ConnectedEvent](t, rtm.incomingEvents, 2*time.Second)
	if conn1.ConnectionCount != 0 {
		t.Fatalf("expected ConnectionCount=0, got %d", conn1.ConnectionCount)
	}

	disc := waitForRTMEvent[*slack.DisconnectedEvent](t, rtm.incomingEvents, 2*time.Second)
	if disc.Intentional || !errors.Is(disc.Cause, slack.ErrRTMDeadman) {
		t.Fatalf("expected unintentional ErrRTMDeadman, got intentional=%v cause=%v", disc.Intentional, disc.Cause)
	}

	connErr := waitForRTMEvent[*slack.ConnectionErrorEvent](t, rtm.incomingEvents, 2*time.Second)
	if connErr.Backoff < retryAfter {
		t.Fatalf("expected backoff >= %s for 429, got %s", retryAfter, connErr.Backoff)
	}

	conn2 := waitForRTMEvent[*slack.ConnectedEvent](t, rtm.incomingEvents, 2*time.Second)
	if conn2.ConnectionCount != 1 {
		t.Fatalf("expected ConnectionCount=1, got %d", conn2.ConnectionCount)
	}

	// Verify the full 429 RetryAfter was honored (not skipped by a stale signal).
	waited := time.Duration(secondDialAt.Load() - rateLimitAt.Load())
	if waited < retryAfter-25*time.Millisecond {
		t.Fatalf("expected retry wait >= %s, got %s", retryAfter, waited)
	}

	// Conn 2 must stay healthy across >2x deadmanTimeout with multiple pong resets and zero disconnects.
	assertStaysHealthyWithPongs(t, rtm.incomingEvents, 180*time.Millisecond)

	if connCount.Load() != 2 {
		t.Fatalf("expected exactly 2 WS connections (no reconnect storm), got %d", connCount.Load())
	}
}

func TestSlackRTMPingWriteFailureReconnectsCleanly(t *testing.T) {
	// Conn 1 closes its underlying socket right as ping arrives; Conn 2 stays healthy.
	wsURL, connCount := newTestWSServer(t, func(conn *websocket.Conn, idx int) {
		if idx == 1 {
			_ = conn.Close()

			return
		}

		respondToPings(conn)
	})

	rtm := newTestRTM(wsURL, nil)
	rtm.pingInterval = 15 * time.Millisecond
	rtm.deadmanTimeout = 100 * time.Millisecond

	go rtm.run()

	t.Cleanup(func() { _ = rtm.disconnect(2 * time.Second) })

	waitForRTMEvent[*slack.ConnectedEvent](t, rtm.incomingEvents, 2*time.Second)

	disc := waitForRTMEvent[*slack.DisconnectedEvent](t, rtm.incomingEvents, 2*time.Second)
	if disc.Intentional {
		t.Fatal("expected unintentional disconnect on Conn 1 failure")
	}

	conn2 := waitForRTMEvent[*slack.ConnectedEvent](t, rtm.incomingEvents, 2*time.Second)
	if conn2.ConnectionCount != 1 {
		t.Fatalf("expected ConnectionCount=1, got %d", conn2.ConnectionCount)
	}

	// Verify Conn 2 survives without any <1ms domino disconnect.
	waitForRTMEvent[*slack.LatencyReport](t, rtm.incomingEvents, 2*time.Second)

	if connCount.Load() != 2 {
		t.Fatalf("expected exactly 2 WS connections, got %d", connCount.Load())
	}
}

func serveEventsTestConn(conn *websocket.Conn, typingSeen chan<- slack.OutgoingMessage) {
	_ = conn.WriteJSON(map[string]any{"type": "hello"})
	_ = conn.WriteJSON(map[string]any{"type": "message", "channel": "C1", "user": "U2", "text": "hi"})
	_ = conn.WriteJSON(map[string]any{"ok": true, "reply_to": 1, "ts": "123.456", "text": "ok"})
	_ = conn.WriteJSON(map[string]any{"ok": false, "error": map[string]any{"code": -1, "msg": "slow down, too many messages..."}})

	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}

		var msg slack.OutgoingMessage

		err = json.Unmarshal(data, &msg)
		if err != nil {
			continue
		}

		switch msg.Type {
		case "ping":
			var ping slack.Ping

			_ = json.Unmarshal(data, &ping)
			_ = conn.WriteJSON(slack.Pong{Type: "pong", ReplyTo: ping.ID, Timestamp: ping.Timestamp})
		case "typing":
			typingSeen <- msg

			_ = conn.WriteJSON(map[string]any{"type": "goodbye"})

			return
		}
	}
}

func TestSlackRTMEventsWsPingTypingAndGoodbye(t *testing.T) {
	typingSeen := make(chan slack.OutgoingMessage, 1)

	wsURL, _ := newTestWSServer(t, func(conn *websocket.Conn, idx int) {
		if idx == 1 {
			serveEventsTestConn(conn, typingSeen)

			return
		}

		respondToPings(conn)
	})

	rtm := newTestRTM(wsURL, nil)
	rtm.pingInterval = time.Hour
	rtm.deadmanTimeout = time.Hour

	c := New(Credentials{})
	c.rtm = rtm
	c.connected.Store(true)
	c.wsConnected.Store(true)

	go rtm.run()

	t.Cleanup(func() { _ = c.Disconnect() })

	waitForRTMEvent[*slack.ConnectedEvent](t, rtm.incomingEvents, 2*time.Second)
	waitForRTMEvent[*slack.HelloEvent](t, rtm.incomingEvents, 2*time.Second)

	msgEv := waitForRTMEvent[*slack.MessageEvent](t, rtm.incomingEvents, 2*time.Second)
	if msgEv.Channel != "C1" || msgEv.Text != "hi" {
		t.Fatalf("unexpected MessageEvent: %#v", msgEv)
	}

	waitForRTMEvent[*slack.AckMessage](t, rtm.incomingEvents, 2*time.Second)
	_ = waitForRTMEvent[*slack.RateLimitEvent](t, rtm.incomingEvents, 2*time.Second)

	// Verify WsPing round-trips through LatencyReport + NotifyPong.
	pingDone := make(chan error, 1)

	go func() {
		pingDone <- c.WsPing(t.Context())
	}()

	waitForRTMEvent[*slack.LatencyReport](t, rtm.incomingEvents, 2*time.Second)
	c.NotifyPong()

	err := <-pingDone
	if err != nil {
		t.Fatalf("WsPing failed: %v", err)
	}

	// SendTyping triggers server goodbye -> ErrRTMGoodbye -> clean reconnect.
	c.SendTyping("c123")

	select {
	case got := <-typingSeen:
		if got.Channel != "C123" || got.Type != "typing" || got.ID == 0 {
			t.Fatalf("unexpected typing payload: %#v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for typing frame")
	}

	disc := waitForRTMEvent[*slack.DisconnectedEvent](t, rtm.incomingEvents, 2*time.Second)
	if disc.Intentional || !errors.Is(disc.Cause, slack.ErrRTMGoodbye) || !errors.Is(disc.Cause, ErrRoutineReconnect) {
		t.Fatalf("expected ErrRoutineReconnect wrapping ErrRTMGoodbye, got intentional=%v cause=%v", disc.Intentional, disc.Cause)
	}

	conn2 := waitForRTMEvent[*slack.ConnectedEvent](t, rtm.incomingEvents, 2*time.Second)
	if conn2.ConnectionCount != 1 {
		t.Fatalf("expected ConnectionCount=1 after goodbye, got %d", conn2.ConnectionCount)
	}
}

func TestSlackRTMInvalidAuthAndDisconnectWithFullBuffer(t *testing.T) {
	// Fatal auth errors stop reconnecting and emit InvalidAuthEvent.
	for _, fatalErr := range []error{
		errors.New("invalid_auth"),
		slack.StatusCodeError{Code: http.StatusNotFound, Status: "404 Not Found"},
	} {
		rtm := newTestRTM("", func(context.Context) (*slack.Info, string, error) {
			return nil, "", fatalErr
		})

		go rtm.run()

		waitForRTMEvent[*slack.InvalidAuthEvent](t, rtm.incomingEvents, 2*time.Second)

		select {
		case <-rtm.done:
		case <-time.After(2 * time.Second):
			t.Fatalf("expected run() to exit on fatal auth error %v", fatalErr)
		}
	}

	// Disconnect never blocks even when incomingEvents (cap 50) is completely full.
	wsURL, _ := newTestWSServer(t, func(conn *websocket.Conn, _ int) {
		for range rtmIncomingBuffer + 10 {
			err := conn.WriteJSON(map[string]any{"type": "hello"})
			if err != nil {
				return
			}
		}

		respondToPings(conn)
	})

	rtm := newTestRTM(wsURL, nil)
	rtm.pingInterval = time.Hour
	rtm.deadmanTimeout = time.Hour

	go rtm.run()

	// Wait until incomingEvents buffer fills completely without draining it.
	deadline := time.Now().Add(2 * time.Second)
	for len(rtm.incomingEvents) < rtmIncomingBuffer && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	if len(rtm.incomingEvents) < rtmIncomingBuffer {
		t.Fatalf("expected full incomingEvents buffer (%d), got %d", rtmIncomingBuffer, len(rtm.incomingEvents))
	}

	err := rtm.disconnect(2 * time.Second)
	if err != nil {
		t.Fatalf("disconnect with full buffer failed: %v", err)
	}
}

func TestSlackHTTPTransportAndCookieDialer(t *testing.T) {
	tr, ok := newHTTPTransport().(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", newHTTPTransport())
	}

	if !tr.ForceAttemptHTTP2 || tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout != slackH2SendPing || tr.HTTP2.PingTimeout != slackH2PingTimeout {
		t.Fatalf("unexpected HTTP transport tuning: %#v", tr)
	}

	d := newWebSocketDialer("d=secret-cookie;")
	if d.HandshakeTimeout != slackDialTimeout || d.Jar == nil {
		t.Fatalf("unexpected websocket dialer config: %#v", d)
	}

	httpsURL, _ := url.Parse("https://wss-primary.slack.com/link")
	cookies := d.Jar.Cookies(httpsURL)

	if len(cookies) != 1 || cookies[0].Name != "d" || cookies[0].Value != "secret-cookie" {
		t.Fatalf("unexpected dialer cookies: %#v", cookies)
	}
}

func TestComputeRTMBackoff(t *testing.T) {
	// computeRTMBackoff respects RateLimitedError.RetryAfter and jitters base backoff.
	rlWait := computeRTMBackoff(&slack.RateLimitedError{RetryAfter: time.Minute}, time.Second, 5*time.Minute)
	if rlWait != time.Minute {
		t.Fatalf("expected 1m RetryAfter wait, got %s", rlWait)
	}

	normalWait := computeRTMBackoff(errors.New("transient"), 2*time.Second, 5*time.Minute)
	if normalWait < 2*time.Second || normalWait > 3*time.Second {
		t.Fatalf("expected jittered backoff in [2s, 3s], got %s", normalWait)
	}

	// Jittered backoff never exceeds maxBackoff when base == maxBackoff.
	for range 32 {
		capped := computeRTMBackoff(errors.New("transient"), 5*time.Minute, 5*time.Minute)
		if capped != 5*time.Minute {
			t.Fatalf("expected backoff capped at 5m, got %s", capped)
		}
	}
}

func TestSlackRTMDrainsBufferedRawFramesOnReadError(t *testing.T) {
	rtm := newTestRTM("", nil)
	rtm.pingInterval = time.Hour
	rtm.deadmanTimeout = time.Hour

	rawCh := make(chan json.RawMessage, 4)
	readErrCh := make(chan error, 1)

	// Pre-populate both rawCh and readErrCh so select can pick readErrCh first;
	// trailing messages and goodbye must still be delivered deterministically.
	rawCh <- json.RawMessage(`{"type":"message","channel":"C1","user":"U2","text":"final"}`)

	rawCh <- json.RawMessage(`{"type":"goodbye"}`)

	readErrCh <- errors.New("unexpected EOF")

	cause := rtm.connectionLoop(t.Context(), nil, rawCh, readErrCh)
	if !errors.Is(cause, slack.ErrRTMGoodbye) {
		t.Fatalf("expected ErrRTMGoodbye after draining rawCh, got %v", cause)
	}

	msgEv := waitForRTMEvent[*slack.MessageEvent](t, rtm.incomingEvents, time.Second)
	if msgEv.Channel != "C1" || msgEv.Text != "final" {
		t.Fatalf("expected trailing message delivered before close, got %#v", msgEv)
	}

	// Without goodbye, trailing messages are still delivered and the read error is returned.
	rawCh2 := make(chan json.RawMessage, 4)
	readErrCh2 := make(chan error, 1)
	readErr := errors.New("connection reset by peer")

	rawCh2 <- json.RawMessage(`{"type":"message","channel":"C2","user":"U3","text":"last"}`)

	readErrCh2 <- readErr

	cause2 := rtm.connectionLoop(t.Context(), nil, rawCh2, readErrCh2)
	if !errors.Is(cause2, readErr) {
		t.Fatalf("expected %v, got %v", readErr, cause2)
	}

	msgEv2 := waitForRTMEvent[*slack.MessageEvent](t, rtm.incomingEvents, time.Second)
	if msgEv2.Channel != "C2" || msgEv2.Text != "last" {
		t.Fatalf("expected trailing message delivered before EOF, got %#v", msgEv2)
	}
}

func TestSlackRTMWritePingErrorAndErrorEvents(t *testing.T) {
	wsURL, _ := newTestWSServer(t, func(conn *websocket.Conn, _ int) {
		drainReadUntilClose(conn)
	})

	conn, resp, err := websocket.DefaultDialer.DialContext(t.Context(), wsURL, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if err != nil {
		t.Fatalf("dial test WS: %v", err)
	}

	// Closing the client conn deterministically forces ticker.C -> writePing to fail.
	_ = conn.Close()

	rtm := newTestRTM(wsURL, nil)
	rtm.pingInterval = 5 * time.Millisecond
	rtm.deadmanTimeout = time.Hour

	cause := rtm.connectionLoop(t.Context(), conn, make(chan json.RawMessage), make(chan error, 1))
	if cause == nil {
		t.Fatal("expected writePing error on closed websocket")
	}

	// Verify malformed JSON, unmapped event, non-rate-limit ack error, and outgoing errors.
	deadman := time.NewTimer(time.Hour)
	defer deadman.Stop()

	rtm.handleRawEvent(t.Context(), json.RawMessage(`{invalid`), deadman, time.Hour)
	_ = waitForRTMEvent[*slack.UnmarshallingErrorEvent](t, rtm.incomingEvents, time.Second)

	rtm.handleRawEvent(t.Context(), json.RawMessage(`{"type":"unknown_future_event"}`), deadman, time.Hour)
	unmapped := waitForRTMEvent[*slack.UnmarshallingErrorEvent](t, rtm.incomingEvents, time.Second)

	_, isUnmapped := errors.AsType[*slack.UnmappedError](unmapped.ErrorObj)
	if !isUnmapped {
		t.Fatalf("expected *slack.UnmappedError, got %T", unmapped.ErrorObj)
	}

	rtm.handleRawEvent(t.Context(), json.RawMessage(`{"ok":false,"reply_to":7,"error":{"code":2,"msg":"bad msg"}}`), deadman, time.Hour)
	ackErr := waitForRTMEvent[*slack.AckErrorEvent](t, rtm.incomingEvents, time.Second)

	if ackErr.ReplyTo != 7 {
		t.Fatalf("expected AckErrorEvent ReplyTo=7, got %d", ackErr.ReplyTo)
	}

	_ = rtm.writeOutgoing(t.Context(), conn, &slack.OutgoingMessage{
		Type: "message",
		Text: strings.Repeat("x", slack.MaxMessageTextLength+1),
	})
	_ = waitForRTMEvent[*slack.MessageTooLongEvent](t, rtm.incomingEvents, time.Second)

	_ = rtm.writeOutgoing(t.Context(), conn, &slack.OutgoingMessage{Type: "typing", Channel: "C1"})
	_ = waitForRTMEvent[*slack.OutgoingErrorEvent](t, rtm.incomingEvents, time.Second)
}

func TestSlackRTMRoutineWSCloseClassification(t *testing.T) {
	for _, code := range []int{websocket.CloseGoingAway, websocket.CloseServiceRestart} {
		wsURL, _ := newTestWSServer(t, func(conn *websocket.Conn, idx int) {
			if idx == 1 {
				_ = conn.WriteControl(
					websocket.CloseMessage,
					websocket.FormatCloseMessage(code, "server recycle"),
					time.Now().Add(time.Second),
				)

				return
			}

			respondToPings(conn)
		})

		rtm := newTestRTM(wsURL, nil)
		rtm.pingInterval = time.Hour
		rtm.deadmanTimeout = time.Hour

		go rtm.run()

		t.Cleanup(func() { _ = rtm.disconnect(2 * time.Second) })

		waitForRTMEvent[*slack.ConnectedEvent](t, rtm.incomingEvents, 2*time.Second)

		disc := waitForRTMEvent[*slack.DisconnectedEvent](t, rtm.incomingEvents, 2*time.Second)
		if disc.Intentional || !errors.Is(disc.Cause, ErrRoutineReconnect) {
			t.Fatalf("close code %d: expected ErrRoutineReconnect, got intentional=%v cause=%v", code, disc.Intentional, disc.Cause)
		}

		closeErr, ok := errors.AsType[*websocket.CloseError](disc.Cause)
		if !ok || closeErr.Code != code {
			t.Fatalf("close code %d: expected wrapped *websocket.CloseError, got %v", code, disc.Cause)
		}

		_ = rtm.disconnect(2 * time.Second)
	}
}

func TestSlackRTMNonRoutineDisconnectClassification(t *testing.T) {
	// Abrupt drops, deadman timeouts, and suspend/resume forced reconnects must not be marked routine.
	if errors.Is(wrapRoutineDisconnectCause(slack.ErrRTMDeadman), ErrRoutineReconnect) {
		t.Fatal("ErrRTMDeadman must not be classified as ErrRoutineReconnect")
	}

	if errors.Is(wrapRoutineDisconnectCause(errSuspendResume), ErrRoutineReconnect) {
		t.Fatal("errSuspendResume must not be classified as ErrRoutineReconnect")
	}

	abruptClose := &websocket.CloseError{Code: websocket.CloseAbnormalClosure, Text: "unexpected EOF"}
	if errors.Is(wrapRoutineDisconnectCause(abruptClose), ErrRoutineReconnect) {
		t.Fatal("CloseAbnormalClosure must not be classified as ErrRoutineReconnect")
	}

	if wrapRoutineDisconnectCause(nil) != nil {
		t.Fatal("expected nil cause to remain nil")
	}

	// Forced reconnect override (e.g. suspend/resume) must not be wrapped as routine.
	wsURL, _ := newTestWSServer(t, func(conn *websocket.Conn, idx int) {
		if idx == 1 {
			drainReadUntilClose(conn)

			return
		}

		respondToPings(conn)
	})

	rtm := newTestRTM(wsURL, nil)
	rtm.pingInterval = time.Hour
	rtm.deadmanTimeout = time.Hour

	go rtm.run()

	t.Cleanup(func() { _ = rtm.disconnect(2 * time.Second) })

	waitForRTMEvent[*slack.ConnectedEvent](t, rtm.incomingEvents, 2*time.Second)

	if !rtm.forceReconnect(errSuspendResume, nil) {
		t.Fatal("expected forceReconnect to close active connection")
	}

	disc := waitForRTMEvent[*slack.DisconnectedEvent](t, rtm.incomingEvents, 2*time.Second)
	if disc.Intentional || !errors.Is(disc.Cause, errSuspendResume) || errors.Is(disc.Cause, ErrRoutineReconnect) {
		t.Fatalf("expected non-routine errSuspendResume, got intentional=%v cause=%v", disc.Intentional, disc.Cause)
	}
}
