package googlechatclient

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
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

type zeroReader struct {
	calls int
}

func (z *zeroReader) Read([]byte) (int, error) {
	z.calls++

	return 0, nil
}

func TestConsumeWebChannelChunksSessionReaderSurvivesGC(t *testing.T) {
	c := New(Credentials{})
	sess := &webChannelSession{}

	var firstReader any

	for i := range 5 {
		if i > 0 {
			runtime.GC()
			runtime.GC()
		}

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

		if firstReader == nil {
			firstReader = sess.chunkReader
		} else if sess.chunkReader != firstReader {
			t.Fatalf("iteration %d: expected session chunkReader to be reused across GC cycles", i)
		}
	}

	// A non-EOF read error must propagate and still leave the session reader clean for reuse.
	readBoom := errors.New("stream reset")

	var errStats webChannelPollStats

	_, err := c.consumeWebChannelChunks(t.Context(), sess, io.MultiReader(strings.NewReader("13\n"), errReader{err: readBoom}), &errStats)
	if !errors.Is(err, readBoom) {
		t.Fatalf("expected read error %v, got %v", readBoom, err)
	}

	var afterStats webChannelPollStats

	payload := `[[99,["noop"]]]`
	stream := fmt.Sprintf("%d\n%s", len(payload), payload)

	hadFrames, err := c.consumeWebChannelChunks(t.Context(), sess, strings.NewReader(stream), &afterStats)
	if err != nil || !hadFrames || sess.aid.Load() != 99 || afterStats.noop != 1 {
		t.Fatalf("session reader corrupted after error: hadFrames=%v err=%v aid=%d stats=%+v", hadFrames, err, sess.aid.Load(), afterStats)
	}
}

func TestDrainResponseBodyBoundedAndZeroAlloc(t *testing.T) {
	var buf [64]byte

	// Stops at maxBytes without reading beyond the cap.
	sr := strings.NewReader(strings.Repeat("a", 200))
	drainResponseBody(sr, 100, buf[:])

	if sr.Len() != 100 {
		t.Fatalf("expected 100 unread bytes remaining after maxBytes=100 cap, got %d", sr.Len())
	}

	// Guards against pathological (0, nil) readers without hanging.
	zr := &zeroReader{}
	drainResponseBody(zr, 100, buf[:])

	if zr.calls == 0 || zr.calls > 20 {
		t.Fatalf("unexpected zeroReader call count: %d", zr.calls)
	}

	// Reusing caller buffer performs zero heap allocations.
	payload := strings.Repeat("b", 128)

	var reusable strings.Reader

	allocs := testing.AllocsPerRun(50, func() {
		reusable.Reset(payload)
		drainResponseBody(&reusable, 1<<20, buf[:])
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs in drainResponseBody, got %v", allocs)
	}
}

func TestSessionChunkReaderNilFallback(t *testing.T) {
	reader := sessionChunkReader(nil, strings.NewReader("hello\n"))
	if reader == nil {
		t.Fatal("expected non-nil reader for nil session")
	}

	line, err := reader.ReadString('\n')
	if err != nil || line != "hello\n" {
		t.Fatalf("unexpected fallback read: line=%q err=%v", line, err)
	}
}

func BenchmarkConsumeWebChannelChunksPooled(b *testing.B) {
	c := New(Credentials{})
	sess := &webChannelSession{}
	payload := `[[1,["noop"]]]`
	stream := fmt.Sprintf("%d\n%s", len(payload), payload)

	var sr strings.Reader

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		var stats webChannelPollStats

		sr.Reset(stream)

		_, err := c.consumeWebChannelChunks(b.Context(), sess, &sr, &stats)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkConsumeWebChannelChunksIdleGC(b *testing.B) {
	c := New(Credentials{})
	sess := &webChannelSession{}
	payload := `[[1,["noop"]]]`
	stream := fmt.Sprintf("%d\n%s", len(payload), payload)

	var sr strings.Reader

	// Warm the session's one-time 64 KiB reader so iterations measure steady-state polls.
	var warmStats webChannelPollStats

	sr.Reset(stream)

	_, err := c.consumeWebChannelChunks(b.Context(), sess, &sr, &warmStats)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		b.StopTimer()
		runtime.GC()
		sr.Reset(stream)
		b.StartTimer()

		var stats webChannelPollStats

		_, err := c.consumeWebChannelChunks(b.Context(), sess, &sr, &stats)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSendStreamEventIdleGC(b *testing.B) {
	bodyText := strings.Repeat("ok", 64)

	var sr strings.Reader

	c := newTestAuthClient(map[string]string{
		"SID":     "sid-val",
		"SAPISID": "sapisid-val",
		"OSID":    "osid-val",
	}, func(_ *http.Request) (*http.Response, error) {
		sr.Reset(bodyText)

		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(&sr),
		}, nil
	})

	sess := &webChannelSession{sid: "sid-bench", sessionID: "csess-bench"}
	pingPayload := encodeStreamPingRequest(true)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		b.StopTimer()
		runtime.GC()
		b.StartTimer()

		err := c.sendStreamEvent(b.Context(), sess, "ping", pingPayload)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func TestWebChannelControlStopReturnsRoutineReconnect(t *testing.T) {
	payload := `[[1,["stop"]]]`
	stream := fmt.Sprintf("%d\n%s", len(payload), payload)

	c := newTestAuthClient(map[string]string{
		"SID":     "sid-val",
		"SAPISID": "sapisid-val",
		"OSID":    "osid-val",
	}, func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(stream)),
		}, nil
	})
	c.streamClient = c.httpClient
	c.wsConnected.Store(true)

	var callbackErr error

	c.OnWsDisconnect = func(err error) {
		callbackErr = err
	}

	sess := &webChannelSession{sid: "sid-stop", sessionID: "csess-stop"}

	err := c.streamWebChannelLoop(t.Context(), sess, make(chan error, 1))
	if !errors.Is(err, ErrRoutineReconnect) {
		t.Fatalf("expected ErrRoutineReconnect on control stop, got %v", err)
	}

	c.markStreamDisconnected(t.Context(), err)

	if !errors.Is(callbackErr, ErrRoutineReconnect) {
		t.Fatalf("expected OnWsDisconnect to receive ErrRoutineReconnect, got %v", callbackErr)
	}

	select {
	case msg := <-c.MessageChan:
		if msg.Type != EventDisconnected || !errors.Is(msg.Err, ErrRoutineReconnect) {
			t.Fatalf("expected EventDisconnected with ErrRoutineReconnect, got %+v", msg)
		}
	default:
		t.Fatal("expected EventDisconnected message")
	}
}

func TestWebChannelNonStopErrorsAreNotRoutineReconnect(t *testing.T) {
	c := newTestAuthClient(map[string]string{
		"SID":     "sid-val",
		"SAPISID": "sapisid-val",
		"OSID":    "osid-val",
	}, func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadGateway,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("bad gateway")),
		}, nil
	})
	c.streamClient = c.httpClient

	sess := &webChannelSession{sid: "sid-err", sessionID: "csess-err"}

	err := c.streamWebChannelLoop(t.Context(), sess, make(chan error, 1))
	if err == nil || errors.Is(err, ErrRoutineReconnect) {
		t.Fatalf("expected non-routine HTTP 502 error, got %v", err)
	}

	// Keepalive/watchdog error (e.g. suspend/resume) arriving during a long-poll
	// takes precedence over a concurrent control stop frame.
	payload := `[[1,["stop"]]]`
	stream := fmt.Sprintf("%d\n%s", len(payload), payload)
	suspendErr := errors.New("WebChannel wall-clock jump detected (10m0s, system suspend/resume)")
	keepaliveErrCh := make(chan error, 1)
	polls := 0

	c2 := newTestAuthClient(map[string]string{
		"SID":     "sid-val",
		"SAPISID": "sapisid-val",
		"OSID":    "osid-val",
	}, func(_ *http.Request) (*http.Response, error) {
		polls++

		keepaliveErrCh <- suspendErr

		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(stream)),
		}, nil
	})
	c2.streamClient = c2.httpClient

	err = c2.streamWebChannelLoop(t.Context(), sess, keepaliveErrCh)
	if polls != 1 || !errors.Is(err, suspendErr) || errors.Is(err, ErrRoutineReconnect) {
		t.Fatalf("expected post-read suspend error after 1 poll, got polls=%d err=%v", polls, err)
	}
}
