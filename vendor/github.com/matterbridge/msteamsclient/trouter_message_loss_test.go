package msteamsclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestFormatSocketIOAckAndEventFrameReply(t *testing.T) {
	if got := formatSocketIOAck("42+"); got != "6:::42+[]" {
		t.Fatalf("expected 6:::42+[], got %q", got)
	}

	if got := formatSocketIOAck("42"); got != "6:::42" {
		t.Fatalf("expected 6:::42, got %q", got)
	}

	received := make(chan string, 4)

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}

		defer ws.Close()

		for {
			_, data, readErr := ws.ReadMessage()
			if readErr != nil {
				return
			}

			received <- string(data)
		}
	}))
	defer srv.Close()

	wsURL := "ws" + srv.URL[len("http"):]

	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if err != nil {
		t.Fatalf("dial test ws: %v", err)
	}

	defer conn.Close()

	c := New(Credentials{})
	sess := &trouterSession{wsConn: conn, connectedAt: time.Now()}

	err = c.handleSocketIOFrame(t.Context(), sess, `5:7+::{"name":"trouter.message_loss","args":[{"droppedIndicators":[{"tag":"messaging","etag":"e1"}]}]}`)
	if err != nil {
		t.Fatalf("handleSocketIOFrame (with +): %v", err)
	}

	err = c.handleSocketIOFrame(t.Context(), sess, `5:8::{"name":"trouter.connected","args":[{"ttl":100}]}`)
	if err != nil {
		t.Fatalf("handleSocketIOFrame (without +): %v", err)
	}

	want := []string{"6:::7+[]", "6:::8"}
	for i, exp := range want {
		select {
		case got := <-received:
			if got != exp {
				t.Fatalf("ack %d: got %q, want %q", i, got, exp)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for ack %d (%q)", i, exp)
		}
	}
}

func TestTrouterMessageLossGraceDedupAndMidSessionResync(t *testing.T) {
	var convFetches atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		convFetches.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"conversations": []any{}})
	}))
	defer srv.Close()

	var (
		clockMu sync.Mutex
		now     = time.Date(2027, 1, 2, 7, 0, 0, 0, time.UTC)
	)

	c := New(Credentials{})
	c.httpClient = srv.Client()
	c.msgLossCooldown = 30 * time.Millisecond
	c.watchdogClock = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()

		return now
	}

	c.authMu.Lock()
	c.tokenState = TokenState{
		SkypeToken:       "skype-tok",
		SkypeTokenExpiry: time.Now().Add(time.Hour),
		Endpoints: RegionEndpoints{
			ChatService: srv.URL,
		},
	}
	c.authMu.Unlock()

	wsConnectCh := make(chan struct{}, 8)
	c.OnWsConnect = func() {
		wsConnectCh <- struct{}{}
	}

	sess := &trouterSession{connectedAt: now}
	lossFrame1 := `{"name":"trouter.message_loss","args":[{"droppedIndicators":[{"tag":"messaging","etag":"t1"},{"tag":"","etag":"t0"}]}]}`
	lossFrame1Reordered := `{"name":"trouter.message_loss","args":[{"droppedIndicators":[{"tag":"","etag":"t0"},{"tag":"messaging","etag":"t1"}]}]}`
	lossFrame2 := `{"name":"trouter.message_loss","args":[{"droppedIndicators":[{"tag":"messaging","etag":"t2"}]}]}`
	lossFrame3 := `["trouter.message_loss",{"droppedIndicators":[{"tag":"messaging","etag":"t3"}]}]`

	// 1. Post-connect burst within grace window does not trigger resync.
	c.handleSocketIOEvent(t.Context(), sess, lossFrame1)
	c.handleSocketIOEvent(t.Context(), sess, lossFrame1Reordered)
	c.wg.Wait()

	if got := convFetches.Load(); got != 0 {
		t.Fatalf("expected 0 resyncs during post-connect grace window, got %d", got)
	}

	// 2. Advance past post-connect grace window; identical etag within dedup window is still ignored.
	clockMu.Lock()
	now = now.Add(45 * time.Second)
	clockMu.Unlock()

	c.handleSocketIOEvent(t.Context(), sess, lossFrame1)
	c.wg.Wait()

	if got := convFetches.Load(); got != 0 {
		t.Fatalf("expected duplicate etag within dedup window to be ignored, got %d fetches", got)
	}

	// 3. New mid-session message_loss triggers UpdateChannels + OnWsConnect.
	c.handleSocketIOEvent(t.Context(), sess, lossFrame2)
	c.wg.Wait()

	if got := convFetches.Load(); got != 1 {
		t.Fatalf("expected 1 UpdateChannels resync on mid-session message_loss, got %d", got)
	}

	select {
	case <-wsConnectCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnWsConnect after mid-session message_loss")
	}

	// 4. Distinct etag during cooldown is deferred (not dropped) and coalesced
	// with any additional distinct message_loss arriving during the wait.
	clockMu.Lock()
	now = now.Add(5 * time.Millisecond)
	clockMu.Unlock()

	c.handleSocketIOEvent(t.Context(), sess, lossFrame3)
	c.handleSocketIOEvent(t.Context(), sess, `["trouter.message_loss",{"droppedIndicators":[{"tag":"messaging","etag":"t3b"}]}]`)
	c.wg.Wait()

	if got := convFetches.Load(); got != 2 {
		t.Fatalf("expected 1 deferred coalesced resync after cooldown, got %d total fetches", got)
	}

	select {
	case <-wsConnectCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for deferred OnWsConnect")
	}

	// 5. After cooldown + fresh etag (Socket.IO v4 array format), resync triggers immediately again.
	clockMu.Lock()
	now = now.Add(c.msgLossCooldown + time.Second)
	clockMu.Unlock()

	c.handleSocketIOEvent(t.Context(), sess, `["trouter.message_loss",{"droppedIndicators":[{"tag":"messaging","etag":"t4"}]}]`)
	c.wg.Wait()

	if got := convFetches.Load(); got != 3 {
		t.Fatalf("expected third resync after cooldown expired, got %d", got)
	}

	select {
	case <-wsConnectCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for third OnWsConnect")
	}

	// 6. Canceled context skips resync cleanly and resets msgLossResyncing.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	clockMu.Lock()
	now = now.Add(c.msgLossCooldown + time.Second)
	clockMu.Unlock()

	c.handleSocketIOEvent(canceledCtx, sess, `{"name":"trouter.message_loss","args":[{"droppedIndicators":[{"tag":"messaging","etag":"t5"}]}]}`)
	c.wg.Wait()

	if got := convFetches.Load(); got != 3 {
		t.Fatalf("expected no resync on canceled ctx, got %d", got)
	}
}

func TestTrouterMessageLossBackwardClockStep(t *testing.T) {
	var convFetches atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		convFetches.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"conversations": []any{}})
	}))
	defer srv.Close()

	var (
		clockMu sync.Mutex
		now     = time.Date(2027, 1, 2, 7, 1, 0, 0, time.UTC)
	)

	c := New(Credentials{})
	c.httpClient = srv.Client()
	c.watchdogClock = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()

		return now
	}
	c.authMu.Lock()
	c.tokenState = TokenState{
		SkypeToken:       "skype-tok",
		SkypeTokenExpiry: time.Now().Add(time.Hour),
		Endpoints:        RegionEndpoints{ChatService: srv.URL},
	}
	c.authMu.Unlock()

	wsConnectCh := make(chan struct{}, 2)
	c.OnWsConnect = func() { wsConnectCh <- struct{}{} }

	sess := &trouterSession{connectedAt: now.Add(-time.Minute)}
	frame := `{"name":"trouter.message_loss","args":[{"droppedIndicators":[{"tag":"messaging","etag":"b1"}]}]}`

	c.handleSocketIOEvent(t.Context(), sess, frame)
	c.wg.Wait()

	// Step clock backward (e.g. NTP adjustment): negative elapsed durations must
	// not falsely suppress dedup/grace/cooldown checks.
	clockMu.Lock()
	now = now.Add(-5 * time.Minute)
	clockMu.Unlock()

	c.handleSocketIOEvent(t.Context(), sess, frame)
	c.wg.Wait()

	if got := convFetches.Load(); got != 2 {
		t.Fatalf("expected resync on backward clock step instead of false suppression, got %d", got)
	}

	for i := range 2 {
		select {
		case <-wsConnectCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for OnWsConnect #%d", i+1)
		}
	}
}

func TestTrouterMessageLossCoalescesInFlightResync(t *testing.T) {
	var (
		fetches      atomic.Int32
		firstEntered = make(chan struct{})
		releaseFirst = make(chan struct{})
		firstOnce    sync.Once
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fetches.Add(1) == 1 {
			firstOnce.Do(func() { close(firstEntered) })
			<-releaseFirst
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"conversations": []any{}})
	}))
	defer srv.Close()

	now := time.Date(2027, 1, 2, 7, 5, 0, 0, time.UTC)

	c := New(Credentials{})
	c.httpClient = srv.Client()
	c.msgLossCooldown = 15 * time.Millisecond
	c.watchdogClock = func() time.Time { return now }
	c.authMu.Lock()
	c.tokenState = TokenState{
		SkypeToken:       "skype-tok",
		SkypeTokenExpiry: time.Now().Add(time.Hour),
		Endpoints:        RegionEndpoints{ChatService: srv.URL},
	}
	c.authMu.Unlock()

	wsConnectCh := make(chan struct{}, 4)
	c.OnWsConnect = func() { wsConnectCh <- struct{}{} }

	sess := &trouterSession{connectedAt: now.Add(-time.Minute)}

	c.handleSocketIOEvent(t.Context(), sess, `{"name":"trouter.message_loss","args":[{"droppedIndicators":[{"tag":"messaging","etag":"in1"}]}]}`)

	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first UpdateChannels request")
	}

	// Two distinct message_loss events arrive while resync #1 is in flight;
	// they must coalesce into a single trailing resync rather than being dropped.
	c.handleSocketIOEvent(t.Context(), sess, `{"name":"trouter.message_loss","args":[{"droppedIndicators":[{"tag":"messaging","etag":"in2"}]}]}`)
	c.handleSocketIOEvent(t.Context(), sess, `{"name":"trouter.message_loss","args":[{"droppedIndicators":[{"tag":"messaging","etag":"in3"}]}]}`)

	close(releaseFirst)
	c.wg.Wait()

	if got := fetches.Load(); got != 2 {
		t.Fatalf("expected 2 total fetches (initial + coalesced trailing), got %d", got)
	}

	for i := range 2 {
		select {
		case <-wsConnectCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for OnWsConnect #%d", i+1)
		}
	}
}

func TestTrouterMessageLossRetryAndAuthExpired(t *testing.T) {
	t.Run("UpdateChannels retries on transient failure and recovers", func(t *testing.T) {
		var attempts atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) < 3 {
				w.WriteHeader(http.StatusBadGateway)

				return
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"conversations": []any{}})
		}))
		defer srv.Close()

		now := time.Date(2027, 1, 2, 7, 10, 0, 0, time.UTC)

		c := New(Credentials{})
		c.httpClient = srv.Client()
		c.msgLossRetryBase = time.Millisecond
		c.watchdogClock = func() time.Time { return now }
		c.authMu.Lock()
		c.tokenState = TokenState{
			SkypeToken:       "skype-tok",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			Endpoints:        RegionEndpoints{ChatService: srv.URL},
		}
		c.authMu.Unlock()

		wsConnectCh := make(chan struct{}, 1)
		c.OnWsConnect = func() { wsConnectCh <- struct{}{} }

		sess := &trouterSession{connectedAt: now.Add(-time.Minute)}
		c.handleSocketIOEvent(t.Context(), sess, `{"name":"trouter.message_loss","args":[{"droppedIndicators":[{"tag":"messaging","etag":"retry1"}]}]}`)
		c.wg.Wait()

		if got := attempts.Load(); got != 3 {
			t.Fatalf("expected 3 attempts before recovery, got %d", got)
		}

		select {
		case <-wsConnectCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for OnWsConnect after retry recovery")
		}
	})

	t.Run("ErrAuthExpired stops retries and expires session immediately", func(t *testing.T) {
		var attempts atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		now := time.Date(2027, 1, 2, 7, 15, 0, 0, time.UTC)

		c := New(Credentials{})
		c.httpClient = srv.Client()
		c.msgLossRetryBase = time.Millisecond
		c.watchdogClock = func() time.Time { return now }
		c.connected.Store(true)
		c.authMu.Lock()
		c.tokenState = TokenState{
			SkypeToken:       "skype-tok",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			Endpoints:        RegionEndpoints{ChatService: srv.URL},
		}
		c.authMu.Unlock()

		discCh := make(chan error, 1)
		c.OnWsDisconnect = func(err error) { discCh <- err }

		sess := &trouterSession{connectedAt: now.Add(-time.Minute)}
		c.handleSocketIOEvent(t.Context(), sess, `{"name":"trouter.message_loss","args":[{"droppedIndicators":[{"tag":"messaging","etag":"auth1"}]}]}`)
		c.wg.Wait()

		if got := attempts.Load(); got != 1 {
			t.Fatalf("expected immediate stop on ErrAuthExpired (1 attempt), got %d", got)
		}

		if !c.sessionExpired.Load() {
			t.Fatal("expected sessionExpired=true after ErrAuthExpired")
		}

		select {
		case err := <-discCh:
			if !errors.Is(err, ErrAuthExpired) {
				t.Fatalf("expected OnWsDisconnect with ErrAuthExpired, got %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for OnWsDisconnect on ErrAuthExpired")
		}
	})
}

func TestTrouterMessageLossStaleSessionSkipsOnWsConnect(t *testing.T) {
	var fetches atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"conversations": []any{}})
	}))
	defer srv.Close()

	now := time.Date(2027, 1, 2, 7, 20, 0, 0, time.UTC)

	c := New(Credentials{})
	c.httpClient = srv.Client()
	c.watchdogClock = func() time.Time { return now }
	c.authMu.Lock()
	c.tokenState = TokenState{
		SkypeToken:       "skype-tok",
		SkypeTokenExpiry: time.Now().Add(time.Hour),
		Endpoints:        RegionEndpoints{ChatService: srv.URL},
	}
	c.authMu.Unlock()

	var wsConnectCalled atomic.Bool

	c.OnWsConnect = func() { wsConnectCalled.Store(true) }

	// Install a newer wsConn on client while sess still points to an older wsConn.
	c.wsMu.Lock()
	c.wsConn = &websocket.Conn{}
	c.wsMu.Unlock()

	sess := &trouterSession{
		wsConn:      &websocket.Conn{},
		connectedAt: now.Add(-time.Minute),
	}

	c.handleSocketIOEvent(t.Context(), sess, `{"name":"trouter.message_loss","args":[{"droppedIndicators":[{"tag":"messaging","etag":"stale1"}]}]}`)
	c.wg.Wait()

	if got := fetches.Load(); got != 1 {
		t.Fatalf("expected UpdateChannels fetch to run, got %d", got)
	}

	if wsConnectCalled.Load() {
		t.Fatal("expected OnWsConnect to be skipped for stale session wsConn")
	}
}
