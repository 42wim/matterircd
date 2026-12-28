package slackclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/slack-go/slack"
)

func TestIsFatalRTMAuthError(t *testing.T) {
	fatalCodes := []string{
		"invalid_auth",
		"account_inactive",
		"not_authed",
		"token_revoked",
		"token_expired",
		"user_removed_from_team",
		"team_access_not_granted",
		"ekm_access_denied",
	}

	for _, code := range fatalCodes {
		if !isFatalRTMAuthError(errors.New(code)) {
			t.Errorf("expected bare %q to be fatal", code)
		}

		wrappedVal := fmt.Errorf("rtm.connect: %w", slack.SlackErrorResponse{Err: code})
		if !isFatalRTMAuthError(wrappedVal) {
			t.Errorf("expected wrapped SlackErrorResponse(%q) to be fatal", code)
		}

		wrappedPtr := fmt.Errorf("rtm.connect: %w", &slack.SlackErrorResponse{Err: code})
		if !isFatalRTMAuthError(wrappedPtr) {
			t.Errorf("expected wrapped *SlackErrorResponse(%q) to be fatal", code)
		}
	}

	if !isFatalRTMAuthError(slack.StatusCodeError{Code: http.StatusNotFound, Status: "404 Not Found"}) {
		t.Error("expected HTTP 404 StatusCodeError to be fatal")
	}

	for _, transient := range []error{
		nil,
		errors.New("internal_error"),
		fmt.Errorf("rtm.connect: %w", slack.SlackErrorResponse{Err: "ratelimited"}),
		slack.StatusCodeError{Code: http.StatusServiceUnavailable, Status: "503"},
	} {
		if isFatalRTMAuthError(transient) {
			t.Errorf("expected %v not to be classified as fatal auth error", transient)
		}
	}
}

func startControlledPongWSServer(t *testing.T, pingSeen chan<- slack.Ping, releasePong <-chan int, closeConn <-chan struct{}) string {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// Send an unrelated keepalive pong first; it must not wake WsPing waiters.
		_ = conn.WriteJSON(slack.Pong{Type: "pong", ReplyTo: 99999, Timestamp: time.Now().Unix()})

		go func() {
			for {
				select {
				case id := <-releasePong:
					_ = conn.WriteJSON(slack.Pong{Type: "pong", ReplyTo: id, Timestamp: time.Now().Unix()})
				case <-closeConn:
					_ = conn.Close()

					return
				}
			}
		}()

		for {
			_, data, readErr := conn.ReadMessage()
			if readErr != nil {
				return
			}

			var p slack.Ping

			unmarshalErr := json.Unmarshal(data, &p)
			if unmarshalErr == nil && p.Type == "ping" {
				pingSeen <- p
			}
		}
	}))
	t.Cleanup(srv.Close)

	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func waitForConnectedEvent(t *testing.T, ch <-chan slack.RTMEvent) {
	t.Helper()

	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()

	for {
		select {
		case ev := <-ch:
			if _, ok := ev.Data.(*slack.ConnectedEvent); ok {
				return
			}
		case <-timer.C:
			t.Fatal("timed out waiting for ConnectedEvent")
		}
	}
}

func TestSlackRTMPingWaitersKeyedByReplyToAndFailedOnDisconnect(t *testing.T) {
	pingSeen := make(chan slack.Ping, 4)
	releasePong := make(chan int, 4)
	closeConn := make(chan struct{})

	wsURL := startControlledPongWSServer(t, pingSeen, releasePong, closeConn)

	rtmCtx, rtmCancel := context.WithCancel(t.Context())
	defer rtmCancel()

	rtm := &slackRTM{
		ctx:            rtmCtx,
		cancel:         rtmCancel,
		done:           make(chan struct{}),
		incomingEvents: make(chan slack.RTMEvent, rtmIncomingBuffer),
		outgoing:       make(chan any, rtmOutgoingBuffer),
		pingInterval:   time.Hour,
		deadmanTimeout: time.Hour,
		initialBackoff: 10 * time.Millisecond,
		maxBackoff:     50 * time.Millisecond,
		connectTimeout: 2 * time.Second,
		connectRTM: func(context.Context) (*slack.Info, string, error) {
			return &slack.Info{Team: &slack.Team{ID: "T1"}, User: &slack.UserDetails{ID: "U1"}}, wsURL, nil
		},
		dialWS: websocket.DefaultDialer.DialContext,
	}

	c := New(Credentials{})
	c.rtm = rtm
	c.connected.Store(true)
	c.wsConnected.Store(true)

	go rtm.run()

	t.Cleanup(func() { _ = rtm.disconnect(2 * time.Second) })

	waitForConnectedEvent(t, rtm.incomingEvents)

	// Start two concurrent WsPing calls; neither relies on NotifyPong().
	res1 := make(chan error, 1)
	res2 := make(chan error, 1)

	go func() { res1 <- c.WsPing(t.Context()) }()
	go func() { res2 <- c.WsPing(t.Context()) }()

	p1 := <-pingSeen
	p2 := <-pingSeen

	// Neither should have resolved from the unrelated ReplyTo=99999 pong.
	select {
	case err := <-res1:
		t.Fatalf("WsPing 1 resolved early: %v", err)
	case err := <-res2:
		t.Fatalf("WsPing 2 resolved early: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	// Resolve in reverse order to prove ReplyTo routing is per-ID.
	releasePong <- p2.ID

	releasePong <- p1.ID

	err := <-res1
	if err != nil {
		t.Fatalf("WsPing 1 failed: %v", err)
	}

	err = <-res2
	if err != nil {
		t.Fatalf("WsPing 2 failed: %v", err)
	}

	// A third WsPing must fail immediately with ErrRTMDisconnected when the socket drops.
	res3 := make(chan error, 1)

	go func() {
		pingCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		res3 <- c.WsPing(pingCtx)
	}()

	<-pingSeen
	close(closeConn)

	select {
	case dropErr := <-res3:
		if !errors.Is(dropErr, slack.ErrRTMDisconnected) {
			t.Fatalf("expected ErrRTMDisconnected on drop, got %v", dropErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WsPing did not fail promptly on connection drop")
	}
}

func TestSlackRTMServeConnectionClosesIdleHTTPOnUnintentionalDrop(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}

		// Close immediately to trigger an unintentional disconnect (overrideCause == nil).
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	conn, resp, err := websocket.DefaultDialer.DialContext(t.Context(), wsURL, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}

	var idleClosed atomic.Int32

	rtmCtx, rtmCancel := context.WithCancel(t.Context())
	defer rtmCancel()

	rtm := &slackRTM{
		ctx:            rtmCtx,
		cancel:         rtmCancel,
		done:           make(chan struct{}),
		incomingEvents: make(chan slack.RTMEvent, rtmIncomingBuffer),
		outgoing:       make(chan any, rtmOutgoingBuffer),
		pingInterval:   time.Hour,
		deadmanTimeout: time.Hour,
		closeIdleHTTP:  func() { idleClosed.Add(1) },
	}

	connCtx, connCancel := rtm.beginConnection(conn)

	var wg sync.WaitGroup

	wg.Go(func() {
		// Drain incomingEvents so serveConnection cannot block.
		for range rtm.incomingEvents {
		}
	})

	stopped := rtm.serveConnection(connCtx, connCancel, conn)
	close(rtm.incomingEvents)
	wg.Wait()

	if stopped {
		t.Fatal("expected serveConnection to return false on unintentional disconnect")
	}

	if idleClosed.Load() != 1 {
		t.Fatalf("expected closeIdleHTTP called once on unintentional drop, got %d", idleClosed.Load())
	}
}

func TestGetConversationReplySinglePageLimitOne(t *testing.T) {
	var (
		hits      atomic.Int32
		seenLimit atomic.Value
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)

		_ = r.ParseForm()
		seenLimit.Store(r.FormValue("limit"))

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"has_more":true,"response_metadata":{"next_cursor":"c2"},"messages":[{"type":"message","user":"U1","text":"root msg","ts":"1700000000.000100","thread_ts":"1700000000.000100"}]}`))
	}))
	t.Cleanup(srv.Close)

	c := New(Credentials{})
	c.sc = slack.New("xoxp-test", slack.OptionAPIURL(srv.URL+"/"))

	msg, err := c.GetConversationReply(t.Context(), "c12345678", "1700000000.000100")
	if err != nil {
		t.Fatalf("GetConversationReply failed: %v", err)
	}

	if msg == nil || msg.Text != "root msg" {
		t.Fatalf("unexpected reply: %+v", msg)
	}

	if hits.Load() != 1 {
		t.Fatalf("expected exactly 1 API request, got %d", hits.Load())
	}

	if got, _ := seenLimit.Load().(string); got != "1" {
		t.Fatalf("expected limit=1, got %q", got)
	}
}

func TestCacheOnlyDMAndUserLookupsDoNotIssueRPCs(t *testing.T) {
	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, "unexpected RPC", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	c := New(Credentials{})
	c.sc = slack.New("xoxp-test", slack.OptionAPIURL(srv.URL+"/"))
	c.info = &slack.Info{User: &slack.UserDetails{ID: "UME1", Name: "me"}}
	c.users["UPEER1"] = slack.User{ID: "UPEER1", Name: "bob", Profile: slack.UserProfile{DisplayName: "Bob"}}
	c.dmChannels["UPEER1"] = "DDM123456"
	c.joinedChannels["DDM123456"] = true
	c.channelData["DDM123456"] = slack.Channel{GroupConversation: slack.GroupConversation{Conversation: slack.Conversation{ID: "DDM123456", IsIM: true, User: "UPEER1"}}}

	if peer, ok := c.GetCachedDMOtherUserID("ddm123456", "UME1"); !ok || peer != "UPEER1" {
		t.Fatalf("expected cached DM peer UPEER1, got (%q, %v)", peer, ok)
	}

	if _, ok := c.GetCachedDMOtherUserID("DUNKNOWN99", "UME1"); ok {
		t.Fatal("expected uncached DM peer lookup to miss without RPC")
	}

	if chID := c.GetCachedDMChannelID("upeer1"); chID != "DDM123456" {
		t.Fatalf("expected cached DM channel DDM123456, got %q", chID)
	}

	if chID := c.GetCachedDMChannelID("UUNKNOWN"); chID != "" {
		t.Fatalf("expected empty cached DM channel for unknown user, got %q", chID)
	}

	if u := c.GetCachedUserByUsername("bob"); u == nil || u.ID != "UPEER1" {
		t.Fatalf("expected cached user UPEER1, got %+v", u)
	}

	if u := c.GetCachedUserByUsername("nobody"); u != nil {
		t.Fatalf("expected nil for uncached user, got %+v", u)
	}

	if me := c.GetCachedMe(); me == nil || me.ID != "UME1" || me.Name != "me" {
		t.Fatalf("expected cached self fallback from rtmInfo, got %+v", me)
	}

	if hits.Load() != 0 {
		t.Fatalf("expected 0 network RPCs for cache-only helpers, got %d", hits.Load())
	}
}

func TestSkipTLSVerifyAndUserAgentTransportAndWS(t *testing.T) {
	var (
		httpUA atomic.Value
		formUA atomic.Value
		wsUA   atomic.Value
	)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ws":
			wsUA.Store(r.Header.Get("User-Agent"))

			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}

			_ = conn.Close()
		case "/form":
			formUA.Store(r.Header.Get("User-Agent"))

			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			httpUA.Store(r.Header.Get("User-Agent"))

			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	t.Cleanup(srv.Close)

	const wantUA = "matterircd/test-agent"

	hc := newHTTPClientWithOpts("", wantUA, 5*time.Second, true, nil, nil)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api", nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("HTTP Do with SkipTLSVerify failed: %v", err)
	}

	_ = resp.Body.Close()

	if got, _ := httpUA.Load().(string); got != wantUA {
		t.Fatalf("expected HTTP User-Agent %q, got %q", wantUA, got)
	}

	formClient := &http.Client{Timeout: 5 * time.Second, Transport: newHTTPTransportWithTLS(true)}

	_, err = postFormContext(t.Context(), formClient, srv.URL+"/form", wantUA, url.Values{"k": {"v"}})
	if err != nil {
		t.Fatalf("postFormContext with SkipTLSVerify failed: %v", err)
	}

	if got, _ := formUA.Load().(string); got != wantUA {
		t.Fatalf("expected form User-Agent %q, got %q", wantUA, got)
	}

	dialer := newWebSocketDialerWithTLS("", true)
	rtm := newSlackRTM(slack.New("xoxp-test"), dialer, hc, nil, nil, nil)
	rtm.userAgent = wantUA
	rtm.connectRTM = func(context.Context) (*slack.Info, string, error) {
		return &slack.Info{}, "wss" + strings.TrimPrefix(srv.URL, "https") + "/ws", nil
	}

	_, conn, err := rtm.dialOnce()
	if err != nil {
		t.Fatalf("WS connect with SkipTLSVerify failed: %v", err)
	}

	_ = conn.Close()

	if got, _ := wsUA.Load().(string); got != wantUA {
		t.Fatalf("expected WS User-Agent %q, got %q", wantUA, got)
	}
}

func TestLeaveChannelUpdatesMembershipBeforeRPCAndRestoresOnError(t *testing.T) {
	var (
		failRPC        atomic.Bool
		memberDuringOp atomic.Bool
	)

	c := New(Credentials{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		memberDuringOp.Store(c.IsChannelMember("C12345678"))

		w.Header().Set("Content-Type", "application/json")

		if failRPC.Load() {
			_, _ = w.Write([]byte(`{"ok":false,"error":"internal_error"}`))

			return
		}

		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)

	c.sc = slack.New("xoxp-test", slack.OptionAPIURL(srv.URL+"/"))
	c.SetChannelJoined("C12345678", true)

	// On server error: membership is false during RPC, then restored to true.
	failRPC.Store(true)

	err := c.LeaveChannelContext(t.Context(), "c12345678")
	if err == nil {
		t.Fatal("expected LeaveChannelContext to return server error")
	}

	if memberDuringOp.Load() {
		t.Fatal("expected IsChannelMember to be false before LeaveConversationContext RPC runs")
	}

	if !c.IsChannelMember("C12345678") {
		t.Fatal("expected IsChannelMember to be restored to true after leave error")
	}

	// On success: membership stays false.
	failRPC.Store(false)

	err = c.LeaveChannelContext(t.Context(), "c12345678")
	if err != nil {
		t.Fatalf("LeaveChannelContext failed: %v", err)
	}

	if c.IsChannelMember("C12345678") {
		t.Fatal("expected IsChannelMember to remain false after leave succeeds")
	}
}

func TestLogoutPurgesAllSessionCaches(t *testing.T) {
	c := New(Credentials{})
	c.users["U1"] = slack.User{ID: "U1", Name: "alice"}
	c.presences["U1"] = presenceEntry{presence: slack.UserPresence{Presence: "active", Online: true}}
	c.presenceFetched["U1"] = 123
	c.channels["C1"] = "#general"
	c.channelData["C1"] = slack.Channel{GroupConversation: slack.GroupConversation{Conversation: slack.Conversation{ID: "C1"}}}
	c.joinedChannels["C1"] = true
	c.channelMembers["C1"] = channelMembersEntry{members: []string{"U1"}, fetchedAt: 123}
	c.userChannels["U1"] = userChannelsEntry{channels: []string{"general"}, fetchedAt: 123}
	c.dmChannels["U1"] = "D1"
	c.recentSent["C1"] = []string{"1.1"}
	c.sending["C1"] = 1

	err := c.Logout()
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	c.RLock()
	defer c.RUnlock()

	if len(c.users) != 0 || len(c.presences) != 0 || len(c.presenceFetched) != 0 ||
		len(c.channels) != 0 || len(c.channelData) != 0 || len(c.joinedChannels) != 0 ||
		len(c.channelMembers) != 0 || len(c.userChannels) != 0 || len(c.dmChannels) != 0 ||
		len(c.recentSent) != 0 || len(c.sending) != 0 {
		t.Fatalf("expected all session caches purged on Logout")
	}
}
