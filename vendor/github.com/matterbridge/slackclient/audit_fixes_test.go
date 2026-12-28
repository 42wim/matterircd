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

	// Empty channel ID or timestamp returns an error without hitting the network.
	msg, err = c.GetConversationReply(t.Context(), " ", "1700000000.000100")
	if err == nil || msg != nil {
		t.Fatalf("expected error for empty channel, got (%+v, %v)", msg, err)
	}

	msg, err = c.GetConversationReply(t.Context(), "C12345678", "")
	if err == nil || msg != nil {
		t.Fatalf("expected error for empty ts, got (%+v, %v)", msg, err)
	}

	if hits.Load() != 1 {
		t.Fatalf("expected still 1 API request after empty guards, got %d", hits.Load())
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

func TestCacheOnlyDMClosedAndCachedMePrecedence(t *testing.T) {
	c := New(Credentials{})
	c.info = &slack.Info{User: &slack.UserDetails{ID: "UME1", Name: "me"}}
	c.users["UME1"] = slack.User{ID: "UME1", Name: "me", Profile: slack.UserProfile{DisplayName: "Me Full"}}
	c.dmChannels["UPEER1"] = "DDM123456"
	c.joinedChannels["DDM123456"] = false
	c.channelData["DDM123456"] = slack.Channel{GroupConversation: slack.GroupConversation{Conversation: slack.Conversation{ID: "DDM123456", IsIM: true, User: "UPEER1"}}}

	// Cached c.users[myID] takes precedence over rtmInfo fallback.
	if me := c.GetCachedMe(); me == nil || me.Profile.DisplayName != "Me Full" {
		t.Fatalf("expected cached self user from c.users, got %+v", me)
	}

	// Closed DM (joinedChannels == false) must be skipped by GetCachedDMChannelID.
	if chID := c.GetCachedDMChannelID("UPEER1"); chID != "" {
		t.Fatalf("expected closed DM to be skipped, got %q", chID)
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

	// Verify default SkipTLSVerify=false rejects self-signed TLS certs on both HTTP and WS.
	strictHC := newHTTPClientWithOpts("", wantUA, 5*time.Second, false, nil, nil)

	strictReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api", nil)
	if err != nil {
		t.Fatal(err)
	}

	strictResp, err := strictHC.Do(strictReq)
	if err == nil {
		_ = strictResp.Body.Close()

		t.Fatal("expected HTTP Do with SkipTLSVerify=false to reject self-signed cert")
	}

	strictDialer := newWebSocketDialerWithTLS("", false)
	strictRTM := newSlackRTM(slack.New("xoxp-test"), strictDialer, strictHC, nil, nil, nil)
	strictRTM.connectRTM = rtm.connectRTM

	_, strictConn, err := strictRTM.dialOnce()
	if err == nil {
		_ = strictConn.Close()

		t.Fatal("expected WS dialOnce with SkipTLSVerify=false to reject self-signed cert")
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

func TestLeaveChannelNotInChannelAndLogoutRace(t *testing.T) {
	var mode atomic.Value

	mode.Store("not_in_channel")

	inRPC := make(chan struct{})
	releaseRPC := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		modeStr, _ := mode.Load().(string)
		switch modeStr {
		case "not_in_channel":
			_, _ = w.Write([]byte(`{"ok":false,"error":"not_in_channel"}`))
		case "channel_not_found":
			_, _ = w.Write([]byte(`{"ok":false,"error":"channel_not_found"}`))
		default:
			close(inRPC)
			<-releaseRPC

			_, _ = w.Write([]byte(`{"ok":false,"error":"internal_error"}`))
		}
	}))
	t.Cleanup(srv.Close)

	c := New(Credentials{})
	c.sc = slack.New("xoxp-test", slack.OptionAPIURL(srv.URL+"/"))
	c.SetChannelJoined("C12345678", true)

	err := c.LeaveChannelContext(t.Context(), "C12345678")
	if err == nil || c.IsChannelMember("C12345678") {
		t.Fatalf("expected not_in_channel to return error and keep membership false, err=%v member=%v", err, c.IsChannelMember("C12345678"))
	}

	c.SetChannelJoined("C12345678", true)
	mode.Store("channel_not_found")

	err = c.LeaveChannelContext(t.Context(), "C12345678")
	if err == nil || c.IsChannelMember("C12345678") {
		t.Fatalf("expected channel_not_found to return error and keep membership false, err=%v member=%v", err, c.IsChannelMember("C12345678"))
	}

	// Logout racing with an in-flight failed LeaveChannelContext must not resurrect joinedChannels.
	c.SetChannelJoined("C12345678", true)
	mode.Store("block")

	leaveDone := make(chan error, 1)

	go func() {
		leaveDone <- c.LeaveChannelContext(t.Context(), "C12345678")
	}()

	<-inRPC

	logoutErr := c.Logout()
	if logoutErr != nil {
		t.Fatalf("Logout failed: %v", logoutErr)
	}

	close(releaseRPC)

	leaveErr := <-leaveDone
	if leaveErr == nil {
		t.Fatal("expected blocked leave RPC to return internal_error")
	}

	c.RLock()
	joinedLen := len(c.joinedChannels)
	c.RUnlock()

	if joinedLen != 0 || c.IsChannelMember("C12345678") {
		t.Fatalf("expected Logout to keep joinedChannels empty after in-flight leave failure, len=%d", joinedLen)
	}
}

func TestLogoutRaceWithInFlightInitUsersDoesNotRepopulateCache(t *testing.T) {
	inRPC := make(chan struct{})
	releaseRPC := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(inRPC)
		<-releaseRPC

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"members":[{"id":"U1","name":"alice","presence":"active"}]}`))
	}))
	t.Cleanup(srv.Close)

	c := New(Credentials{})
	c.sc = slack.New("xoxp-test", slack.OptionAPIURL(srv.URL+"/"))

	initDone := make(chan struct{})

	go func() {
		defer close(initDone)

		c.InitUsersContext(t.Context())
	}()

	<-inRPC

	err := c.Logout()
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	close(releaseRPC)
	<-initDone

	c.RLock()
	usersLen := len(c.users)
	presLen := len(c.presences)
	c.RUnlock()

	if usersLen != 0 || presLen != 0 || c.usersLoaded.Load() {
		t.Fatalf("expected post-logout caches empty and usersLoaded=false, got users=%d presences=%d loaded=%v", usersLen, presLen, c.usersLoaded.Load())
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
	c.topicFetchedAt["C1"] = 123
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
		len(c.channelMembers) != 0 || len(c.userChannels) != 0 || len(c.topicFetchedAt) != 0 ||
		len(c.dmChannels) != 0 || len(c.recentSent) != 0 || len(c.sending) != 0 {
		t.Fatalf("expected all session caches purged on Logout")
	}
}

func TestSlackRTMDeduplicatesLiveMessageEvents(t *testing.T) {
	rtm := newSlackRTM(slack.New("xoxp-test"), newWebSocketDialer(""), nil, nil, nil, nil)
	connCtx := t.Context()

	rawMsg := []byte(`{"type":"message","channel":"C12345678","user":"U1","text":"hello","ts":"1700000000.000100"}`)
	rawEdit1 := []byte(`{"type":"message","subtype":"message_changed","channel":"C12345678","ts":"1700000001.000100","event_ts":"1700000001.000100","message":{"user":"U1","text":"edit 1","ts":"1700000000.000100"}}`)
	rawEdit2 := []byte(`{"type":"message","subtype":"message_changed","channel":"C12345678","ts":"1700000002.000100","event_ts":"1700000002.000100","message":{"user":"U1","text":"edit 2","ts":"1700000000.000100"}}`)
	rawDel := []byte(`{"type":"message","subtype":"message_deleted","channel":"C12345678","deleted_ts":"1700000000.000100","ts":"1700000003.000100"}`)

	// Duplicate normal message is dropped.
	rtm.handleMappedEvent(connCtx, "message", rawMsg)
	rtm.handleMappedEvent(connCtx, "message", rawMsg)

	// Two distinct edits pass through; duplicate edit1 is dropped.
	rtm.handleMappedEvent(connCtx, "message", rawEdit1)
	rtm.handleMappedEvent(connCtx, "message", rawEdit1)
	rtm.handleMappedEvent(connCtx, "message", rawEdit2)

	// First delete passes through; duplicate delete is dropped.
	rtm.handleMappedEvent(connCtx, "message", rawDel)
	rtm.handleMappedEvent(connCtx, "message", rawDel)

	if got := len(rtm.incomingEvents); got != 4 {
		t.Fatalf("expected 4 unique message events (1 post, 2 distinct edits, 1 delete), got %d", got)
	}

	// message_replied does not consume dedup ring slots, and ring wrap-around evicts oldest keys.
	if key := slackMessageDedupKey(&slack.MessageEvent{Msg: slack.Msg{Channel: "C12345678", SubType: "message_replied", EventTimestamp: "1700000004.000100"}}); key != "" {
		t.Fatalf("expected empty dedup key for message_replied, got %q", key)
	}

	var dedup rtmDedupCache

	for i := range rtmMsgDedupCap + 1 {
		key := fmt.Sprintf("C1||%d", i)
		if dedup.addAndCheckDuplicate(key) {
			t.Fatalf("unexpected duplicate on initial insert %q", key)
		}
	}

	if dedup.addAndCheckDuplicate("C1||0") {
		t.Fatal("expected oldest key C1||0 to be evicted after wrap-around")
	}

	if !dedup.addAndCheckDuplicate("C1||2") {
		t.Fatal("expected recent key C1||2 to remain in dedup cache")
	}
}

func TestSlackClientPart2HistoryRetryTopicTTLAndRefreshAllErrors(t *testing.T) {
	var (
		historyHits atomic.Int32
		infoHits    atomic.Int32
		seenChan    atomic.Value
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/conversations.history":
			_ = r.ParseForm()
			seenChan.Store(r.FormValue("channel"))

			if historyHits.Add(1) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)

				return
			}

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"messages":[{"type":"message","user":"U1","text":"hi","ts":"1700000000.000100"}]}`))
		case "/conversations.info":
			infoHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"channel":{"id":"C12345678","name":"general","is_member":true,"topic":{"value":"fresh topic"}}}`))
		case "/conversations.list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":false,"error":"internal_error"}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	t.Cleanup(srv.Close)

	c := New(Credentials{})
	c.sc = slack.New("xoxp-test", slack.OptionAPIURL(srv.URL+"/"))

	// GetConversationHistory normalizes lowercase channel ID and retries on HTTP 429.
	msgs, err := c.GetConversationHistory(t.Context(), " c12345678 ", "", 10)
	if err != nil {
		t.Fatalf("GetConversationHistory failed: %v", err)
	}

	if len(msgs) != 1 || seenChan.Load() != "C12345678" || historyHits.Load() != 2 {
		t.Fatalf("unexpected history result: len=%d chan=%v hits=%d", len(msgs), seenChan.Load(), historyHits.Load())
	}

	// TopicContext populates per-channel topicFetchedAt so repeated calls do not thrash conversations.info.
	if topic := c.TopicContext(t.Context(), "c12345678"); topic != "fresh topic" {
		t.Fatalf("expected fresh topic, got %q", topic)
	}

	if topic := c.TopicContext(t.Context(), "C12345678"); topic != "fresh topic" {
		t.Fatalf("expected cached topic, got %q", topic)
	}

	if infoHits.Load() != 1 {
		t.Fatalf("expected 1 conversations.info hit, got %d", infoHits.Load())
	}
}

func TestSlackClientPart2TopicInvalidationAndRefreshAllErrors(t *testing.T) {
	var infoHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/conversations.info":
			infoHits.Add(1)

			_, _ = w.Write([]byte(`{"ok":true,"channel":{"id":"C12345678","name":"general","is_member":true,"topic":{"value":"fresh topic"}}}`))
		case "/conversations.list":
			_ = r.ParseForm()
			if r.FormValue("types") == "im" {
				_, _ = w.Write([]byte(`{"ok":true,"channels":[{"id":"D12345678","is_im":true,"is_open":true,"user":"UPEER1"}]}`))

				return
			}

			_, _ = w.Write([]byte(`{"ok":false,"error":"internal_error"}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	t.Cleanup(srv.Close)

	c := New(Credentials{})
	c.sc = slack.New("xoxp-test", slack.OptionAPIURL(srv.URL+"/"))

	// UpdateTopic on an uncached channel must not mark topicFetchedAt fresh, and InvalidateChannels clears topicFetchedAt.
	c.UpdateTopic("C_UNCACHED", "ignored")
	c.UpdateChannel("C_UNCACHED", "uncached")
	_ = c.TopicContext(t.Context(), "C_UNCACHED")

	if infoHits.Load() != 1 {
		t.Fatalf("expected TopicContext to fetch uncached channel after UpdateTopic, got %d hits", infoHits.Load())
	}

	_ = c.TopicContext(t.Context(), "C12345678")
	c.InvalidateChannels()
	_ = c.TopicContext(t.Context(), "C12345678")

	if infoHits.Load() != 3 {
		t.Fatalf("expected InvalidateChannels to clear topicFetchedAt, got %d hits", infoHits.Load())
	}

	// refreshAllConversations propagates errors, does not mark channelsFetchedAt fresh,
	// and preserves full cached snapshot (both non-IM and IM) on partial failure.
	c.LazyPublicChannels = false

	gotChans, err := c.RefreshConversationsContext(t.Context())
	if err == nil {
		t.Fatal("expected refreshAllConversations to propagate API error")
	}

	if len(gotChans) < 3 {
		t.Fatalf("expected refreshAllConversations to return full cached snapshot (non-IM + IM), got %d channels", len(gotChans))
	}

	c.RLock()
	fetchedAt := c.channelsFetchedAt
	c.RUnlock()

	if fetchedAt != 0 {
		t.Fatalf("expected channelsFetchedAt to remain 0 on failure, got %d", fetchedAt)
	}
}

func TestSlackClientPart2IDGuardsTimeoutAndNormalization(t *testing.T) {
	c := New(Credentials{})
	if c.connectTimeout() != rtmConnectTimeout {
		t.Fatalf("expected default connectTimeout %s, got %s", rtmConnectTimeout, c.connectTimeout())
	}

	c.Timeout = 45
	if c.connectTimeout() != 45*time.Second {
		t.Fatalf("expected connectTimeout 45s from Client.Timeout, got %s", c.connectTimeout())
	}

	closedRTM := newSlackRTM(slack.New("xoxp-test"), newWebSocketDialer(""), nil, nil, nil, nil)
	close(closedRTM.incomingEvents)

	waitErr := c.waitForInfo(t.Context(), closedRTM)
	if waitErr == nil || !strings.Contains(waitErr.Error(), "45s") {
		t.Fatalf("expected waitForInfo error to reflect Client.Timeout (45s), got %v", waitErr)
	}

	// Explicit #D... lookup must not match an IM channel in GetCachedChannelID.
	c.SetDMChannelOpen("D12345678", "UPEER1")

	if got := c.GetCachedChannelID("#D12345678"); got != "" {
		t.Fatalf("expected explicit #D12345678 lookup to return empty, got %q", got)
	}

	if got := c.GetCachedChannelID("D12345678"); got != "D12345678" {
		t.Fatalf("expected bare D12345678 lookup to resolve, got %q", got)
	}

	// Empty user IDs do not fire network requests.
	if u := c.GetUserContext(t.Context(), " "); u != nil {
		t.Fatalf("expected nil for empty GetUserContext, got %+v", u)
	}

	_, err := c.GetUserInfoContext(t.Context(), "")
	if err == nil {
		t.Fatal("expected error for empty GetUserInfoContext")
	}

	// UpdateChannel, AddChannelMember, RemoveChannelMember, and RemoveChannel normalize IDs.
	c.UpdateChannel(" c12345678 ", "#general")
	c.channelMembers["C12345678"] = channelMembersEntry{members: []string{"U1"}, fetchedAt: 1}
	c.AddChannelMember("c12345678", "U2")
	c.RemoveChannelMember(" c12345678 ", "U1")

	c.RLock()
	members := c.channelMembers["C12345678"].members
	chName := c.channels["C12345678"]
	c.RUnlock()

	if chName != "#general" || len(members) != 1 || members[0] != "U2" {
		t.Fatalf("unexpected normalized channel state: name=%q members=%v", chName, members)
	}

	c.RemoveChannel(" d12345678 ")

	if got := c.GetCachedDMChannelID("UPEER1"); got != "" {
		t.Fatalf("expected RemoveChannel to clean dmChannels entry, got %q", got)
	}
}
