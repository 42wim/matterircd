package matterclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
)

func newPart1TestClient(t *testing.T, srvURL string) *Client {
	t.Helper()

	host := strings.TrimPrefix(srvURL, "http://")
	c := New("alice", "secret", "team1", host, "")
	c.NoTLS = true
	c.Client = model.NewAPIv4Client(srvURL)
	c.User = &model.User{Id: "myuserid123456789012345678", Username: "alice"}

	return c
}

func TestSyncJoinedChannelsCacheAndChannelLifecycle(t *testing.T) {
	const (
		myID     = "myuserid123456789012345678"
		pubChID  = "pubchan1234567890123456789"
		gmChID   = "gmchan01234567890123456789"
		dmChID   = "dmchan01234567890123456789"
		kickedID = "kickch01234567890123456789"
	)

	c := New("alice", "secret", "team1", "chat.example.com", "")
	c.User = &model.User{Id: myID, Username: "alice"}

	// 1. Public channel_created with only channel_id must NOT mark user joined.
	evPub := model.NewWebSocketEvent(model.WebsocketEventChannelCreated, "team1", "", "", nil, "")
	evPub.Add("channel_id", pubChID)
	c.syncJoinedChannelsCache(evPub)

	if c.IsChannelMember(pubChID) {
		t.Fatal("expected public channel_created not to mark user joined")
	}

	// 2. group_added and direct_added with channel_id fallback DO mark user joined.
	evGM := model.NewWebSocketEvent(model.WebsocketEventGroupAdded, "", "", myID, nil, "")
	evGM.Add("channel_id", gmChID)
	c.syncJoinedChannelsCache(evGM)

	if !c.IsChannelMember(gmChID) {
		t.Fatal("expected group_added to mark user joined")
	}

	evDM := model.NewWebSocketEvent(model.WebsocketEventDirectAdded, "", dmChID, myID, nil, "")
	c.syncJoinedChannelsCache(evDM)

	if !c.IsChannelMember(dmChID) {
		t.Fatal("expected direct_added to mark user joined")
	}

	// 3. User-targeted self user_removed (broadcast.UserId == myID, data["channel_id"], no data["user_id"]).
	c.Users.mu.Lock()
	c.Users.markJoinedLocked(kickedID)
	c.Users.channels[kickedID] = map[string]struct{}{myID: {}}
	c.Users.channelData[kickedID] = &model.Channel{Id: kickedID, Name: "ops", Type: model.ChannelTypeOpen}
	c.Users.mu.Unlock()

	evRemoved := model.NewWebSocketEvent(model.WebsocketEventUserRemoved, "", "", myID, nil, "")
	evRemoved.Add("channel_id", kickedID)
	c.syncJoinedChannelsCache(evRemoved)
	c.maintainUsersCache(t.Context(), &Message{Raw: evRemoved})

	if c.IsChannelMember(kickedID) {
		t.Fatal("expected user-targeted self user_removed to mark channel left")
	}

	c.Users.mu.RLock()
	_, stillMember := c.Users.channels[kickedID][myID]
	c.Users.mu.RUnlock()

	if stillMember {
		t.Fatal("expected user-targeted self user_removed to remove self from Users.channels")
	}

	// 4. channel_deleted marks left + sets DeleteAt > 0; channel_restored clears DeleteAt.
	c.Users.mu.Lock()
	c.Users.markJoinedLocked(kickedID)
	c.Users.mu.Unlock()

	evDel := model.NewWebSocketEvent(model.WebsocketEventChannelDeleted, "team1", "", "", nil, "")
	evDel.Add("channel_id", kickedID)
	evDel.Add("delete_at", float64(1700000000000))
	c.syncJoinedChannelsCache(evDel)
	c.maintainUsersCache(t.Context(), &Message{Raw: evDel})

	if c.IsChannelMember(kickedID) {
		t.Fatal("expected channel_deleted to mark channel left")
	}

	if ch := c.GetCachedChannel(kickedID); ch == nil || ch.DeleteAt == 0 {
		t.Fatalf("expected channel_deleted to set DeleteAt > 0, got %+v", ch)
	}

	evRestore := model.NewWebSocketEvent(model.WebsocketEventChannelRestored, "team1", "", "", nil, "")
	evRestore.Add("channel_id", kickedID)
	c.maintainUsersCache(t.Context(), &Message{Raw: evRestore})

	if ch := c.GetCachedChannel(kickedID); ch == nil || ch.DeleteAt != 0 {
		t.Fatalf("expected channel_restored to clear DeleteAt, got %+v", ch)
	}
}

func TestGetLastViewedAtReturnsZeroOnErrorAndNilUser(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)

	c := newPart1TestClient(t, srv.URL)

	// Nil m.User must not panic and must return 0.
	c.User = nil
	if got := c.GetLastViewedAt(t.Context(), "chan1"); got != 0 {
		t.Fatalf("expected 0 when User is nil, got %d", got)
	}

	// API failure without cached CreateAt must return 0 (never time.Now()).
	c.User = &model.User{Id: "myuserid123456789012345678", Username: "alice"}
	c.Users.mu.Lock()
	c.Users.channelData["chan1"] = &model.Channel{Id: "chan1", Name: "general"}
	c.Users.mu.Unlock()

	if got := c.GetLastViewedAt(t.Context(), "chan1"); got != 0 {
		t.Fatalf("expected 0 on GetChannelMember failure, got %d", got)
	}
}

func TestPruneDepartedTeamsOnLeaveAndReconnect(t *testing.T) {
	const (
		myID    = "myuserid123456789012345678"
		keepID  = "teamkeep012345678901234567"
		goneID  = "teamgone012345678901234567"
		leftID  = "teamleft012345678901234567"
		goneCh  = "changone012345678901234567"
		leftCh  = "chanleft012345678901234567"
		keepNam = "team1"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/teams") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]*model.Team{
				{Id: keepID, Name: keepNam},
			})

			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	c := newPart1TestClient(t, srv.URL)
	c.OtherTeams = map[string]*Team{
		keepID: {ID: keepID, Team: &model.Team{Id: keepID, Name: keepNam}},
		goneID: {ID: goneID, Team: &model.Team{Id: goneID, Name: "gone"}},
		leftID: {ID: leftID, Team: &model.Team{Id: leftID, Name: "left"}},
	}
	c.Team = c.OtherTeams[keepID]
	c.Users.mu.Lock()
	c.Users.publicChannelsSynced = map[string]struct{}{keepID: {}, goneID: {}, leftID: {}}
	c.Users.teams[goneID] = map[string]struct{}{myID: {}}
	c.Users.teams[leftID] = map[string]struct{}{myID: {}}
	c.Users.channelData[goneCh] = &model.Channel{Id: goneCh, TeamId: goneID, Name: "gone-ops", Type: model.ChannelTypeOpen}
	c.Users.channelData[leftCh] = &model.Channel{Id: leftCh, TeamId: leftID, Name: "left-ops", Type: model.ChannelTypeOpen}
	c.Users.channels[goneCh] = map[string]struct{}{myID: {}}
	c.Users.channels[leftCh] = map[string]struct{}{myID: {}}
	c.Users.markJoinedLocked(goneCh)
	c.Users.markJoinedLocked(leftCh)
	c.Users.mu.Unlock()

	// 1. Live WebsocketEventLeaveTeam for self prunes OtherTeams/publicChannelsSynced while
	//    leaving team channels intact for bridge/mattermost's RemoveUserFromTeamChannelsCache.
	evLeave := model.NewWebSocketEvent(model.WebsocketEventLeaveTeam, leftID, "", "", nil, "")
	evLeave.Add("user_id", myID)
	evLeave.Add("team_id", leftID)
	c.maintainUsersCache(t.Context(), &Message{Raw: evLeave})

	if _, exists := c.OtherTeams[leftID]; exists {
		t.Fatal("expected live self leave_team to prune team from OtherTeams")
	}

	removed := c.RemoveUserFromTeamChannelsCache(leftID, myID)
	if !slices.Contains(removed, leftCh) || c.IsChannelMember(leftCh) {
		t.Fatalf("expected RemoveUserFromTeamChannelsCache to return %q and mark left, got %v", leftCh, removed)
	}

	// 2. initUserTeams on reconnect prunes teams absent from GetTeamsForUser AND their joinedChannels.
	_, err := c.initUserTeams(t.Context())
	if err != nil {
		t.Fatalf("initUserTeams failed: %v", err)
	}

	if _, exists := c.OtherTeams[goneID]; exists {
		t.Fatal("expected initUserTeams to prune departed team from OtherTeams")
	}

	if c.IsChannelMember(goneCh) {
		t.Fatal("expected initUserTeams to remove offline-departed team channels from joinedChannels")
	}

	c.Users.mu.RLock()
	_, syncedGone := c.Users.publicChannelsSynced[goneID]
	_, syncedLeft := c.Users.publicChannelsSynced[leftID]
	_, inGoneCh := c.Users.channels[goneCh][myID]
	c.Users.mu.RUnlock()

	if syncedGone || syncedLeft || inGoneCh {
		t.Fatal("expected departed teams pruned from publicChannelsSynced and channel members")
	}
}

func TestLoginWsQuitLogoutAndMFAReconnect(t *testing.T) {
	var (
		logoutCalls atomic.Int32
		loginCalls  atomic.Int32
		meCalls     atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.HasSuffix(r.URL.Path, "/users/logout"):
			logoutCalls.Add(1)

			_, _ = w.Write([]byte(`{"status":"OK"}`))
		case strings.HasSuffix(r.URL.Path, "/users/login"):
			loginCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		case strings.HasSuffix(r.URL.Path, "/users/me"):
			meCalls.Add(1)

			_, _ = w.Write([]byte(`{"id":"myuserid123456789012345678","username":"alice"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	c := newPart1TestClient(t, srv.URL)
	c.MFAToken = "123456"
	c.Matterircd = true
	c.storeAuthToken("existing-session-token")

	// 1. reconnectLogout must NOT call HTTP /users/logout and must clear WsConnected.
	c.wsMu.Lock()
	c.WsConnected = true
	c.wsMu.Unlock()

	c.reconnectLogout(t.Context())

	if logoutCalls.Load() != 0 {
		t.Fatalf("expected reconnectLogout not to revoke session, got %d calls", logoutCalls.Load())
	}

	if _, connected := c.wsSnapshot(); connected {
		t.Fatal("expected logoutInternal to clear WsConnected")
	}

	// 2. MFA reconnect validates existing token via GetMe instead of re-sending expired TOTP.
	user, _, tok, err := c.attemptLogin(t.Context(), false)
	if err != nil || user == nil || tok != "existing-session-token" {
		t.Fatalf("expected MFA reconnect via GetMe to succeed, got (%+v, %q, %v)", user, tok, err)
	}

	if meCalls.Load() != 1 || loginCalls.Load() != 0 {
		t.Fatalf("expected 1 GetMe and 0 LoginWithMFA calls, got me=%d login=%d", meCalls.Load(), loginCalls.Load())
	}

	// 3. Explicit Logout with Token/CookieToken skips HTTP /users/logout; IsAborted honors loggedOut.
	c.Token = "pat-token"
	_ = c.Logout(t.Context())

	if logoutCalls.Load() != 0 {
		t.Fatalf("expected token Logout not to call /users/logout, got %d calls", logoutCalls.Load())
	}

	if !c.IsAborted(t.Context()) {
		t.Fatal("expected IsAborted true after Logout")
	}

	// 4. Login with WsQuit == true returns error instead of nil.
	c2 := newPart1TestClient(t, srv.URL)
	c2.setWsQuit(true)

	err = c2.Login(t.Context())
	if err == nil {
		t.Fatal("expected Login to return error when WsQuit is true")
	}

	c2.sessionExpired.Store(true)
	c2.wsMu.Lock()
	c2.WsClient = &model.WebSocketClient{}
	c2.wsMu.Unlock()

	err = c2.Login(t.Context())
	if !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired when sessionExpired is set, got %v", err)
	}
}

func TestCloseLocalPreservesLifecycleFlagsAcrossLoginAndReconnect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	// CloseLocal clearing WsClient = nil must not allow a racing Login() to
	// reset loggedOut or sessionExpired back to false.
	c3 := newPart1TestClient(t, srv.URL)
	c3.CloseLocal()

	err := c3.Login(t.Context())
	if err == nil {
		t.Fatal("expected Login to fail after CloseLocal")
	}

	if !c3.loggedOut.Load() {
		t.Fatal("expected Login after CloseLocal to preserve loggedOut=true")
	}

	c4 := newPart1TestClient(t, srv.URL)
	c4.sessionExpired.Store(true)
	c4.CloseLocal()

	err = c4.Login(t.Context())
	if !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired after sessionExpired + CloseLocal, got %v", err)
	}

	if !c4.sessionExpired.Load() || !c4.loggedOut.Load() {
		t.Fatalf("expected sessionExpired and loggedOut preserved, got expired=%v loggedOut=%v",
			c4.sessionExpired.Load(), c4.loggedOut.Load())
	}

	// Reconnect racing with CloseLocal mid-Login when m.Ctx == nil exits promptly
	// without entering the 10-second retry backoff.
	var (
		c5             *Client
		loginAttempted atomic.Bool
	)

	midLoginSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(model.HeaderVersionId, "11.7.7")
		w.Header().Set("Content-Type", "application/json")

		if strings.HasSuffix(r.URL.Path, "/users/logout") {
			loginAttempted.Store(true)
			c5.CloseLocal()

			_, _ = w.Write([]byte(`{"status":"OK"}`))

			return
		}

		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(midLoginSrv.Close)

	c5 = newPart1TestClient(t, midLoginSrv.URL)
	c5.Ctx = nil

	done := make(chan struct{})

	go func() {
		defer close(done)

		c5.Reconnect(t.Context())
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Reconnect did not exit promptly after mid-Login CloseLocal with nil Ctx")
	}

	if !loginAttempted.Load() {
		t.Fatal("expected Reconnect to enter Login before CloseLocal aborted it")
	}

	if !c5.loggedOut.Load() || !c5.isWsQuit() {
		t.Fatalf("expected loggedOut=true and WsQuit=true after mid-Login CloseLocal, got loggedOut=%v wsQuit=%v",
			c5.loggedOut.Load(), c5.isWsQuit())
	}
}

func TestHandleUnauthorizedAfterRetryAndRatelimitCancel(t *testing.T) {
	// 1. Token client receiving 401 on current > 0 must still trigger handleSessionExpired.
	c := New("alice", "secret", "team1", "chat.example.com", "")
	c.Token = "tok"

	var disconnectErr error

	c.OnWsDisconnect = func(err error) {
		disconnectErr = err
	}

	retry, err := c.HandleRetry(t.Context(), "GetPosts", errors.New("401"), 1, 10, &model.Response{
		StatusCode: http.StatusUnauthorized,
	})
	if err != nil || retry {
		t.Fatalf("expected (false, nil) on token 401, got (%v, %v)", retry, err)
	}

	if !c.sessionExpired.Load() || !errors.Is(disconnectErr, ErrAuthExpired) {
		t.Fatalf("expected sessionExpired + ErrAuthExpired on current=1 401, got expired=%v err=%v", c.sessionExpired.Load(), disconnectErr)
	}

	// 2. Password client within reauthCooldown does not loop on current > 0.
	cPass := New("alice", "secret", "team1", "chat.example.com", "")
	cPass.lastReauth = time.Now()

	if cPass.handleUnauthorized(t.Context(), "GetPosts", 1) {
		t.Fatal("expected handleUnauthorized false when current > 0 and within reauthCooldown")
	}

	// 3. HandleRetry on 429 respects context cancellation instead of ignoring HandleRatelimit error.
	cRL := New("alice", "secret", "team1", "chat.example.com", "")
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	retry, err = cRL.HandleRetry(canceledCtx, "GetPosts", errors.New("429"), 0, 10, &model.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"X-RateLimit-Reset": []string{"60"}},
	})
	if retry || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected (false, context.Canceled) on canceled 429, got (%v, %v)", retry, err)
	}
}
