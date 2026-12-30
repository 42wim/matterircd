package matterclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/mattermost/mattermost/server/public/model"
)

func TestConnectedStatesAndCloseLocal(t *testing.T) {
	c := New("alice", "pass", "team", "localhost", "")
	if c.Connected() {
		t.Fatal("expected Connected() == false before websocket install")
	}

	ws := &model.WebSocketClient{
		EventChannel:    make(chan *model.WebSocketEvent),
		ResponseChannel: make(chan *model.WebSocketResponse),
	}

	c.wsMu.Lock()
	c.WsClient = ws
	c.WsConnected = true
	c.wsMu.Unlock()

	if !c.Connected() {
		t.Fatal("expected Connected() == true when WsClient != nil && WsConnected")
	}

	c.sessionExpired.Store(true)

	if c.Connected() {
		t.Fatal("expected Connected() == false when sessionExpired")
	}

	c.sessionExpired.Store(false)
	c.loggedOut.Store(true)

	if c.Connected() {
		t.Fatal("expected Connected() == false when loggedOut")
	}

	c.loggedOut.Store(false)

	var logoutCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/users/logout") {
			logoutCalls.Add(1)
		}

		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c.Client = model.NewAPIv4Client(srv.URL)
	c.Client.SetToken("tok")

	loginCtx, loginCancel := context.WithCancel(t.Context())

	c.Lock()
	c.loginCancel = loginCancel
	c.Unlock()
	c.loginCtx.Store(&loginCtx)

	// Clear the synthetic non-dialed ws (whose unexported send chan is nil) before CloseLocal;
	// CloseLocal with a real dialed WebSocketClient is exercised end-to-end in bridge tests.
	c.wsMu.Lock()
	c.WsClient = nil
	c.wsMu.Unlock()

	// CloseLocal tears down local state + cancels loginCtx without calling server /users/logout.
	c.CloseLocal()

	if c.Connected() {
		t.Fatal("expected Connected() == false after CloseLocal")
	}

	if !c.loggedOut.Load() {
		t.Fatal("expected loggedOut == true after CloseLocal")
	}

	if loginCtx.Err() == nil {
		t.Fatal("expected loginCtx canceled after CloseLocal")
	}

	if logoutCalls.Load() != 0 {
		t.Fatalf("expected CloseLocal not to issue /users/logout, got %d calls", logoutCalls.Load())
	}
}

func TestForceSyncAndCacheClearCutoffReconnectFlush(t *testing.T) {
	c := New("alice", "pass", "team", "localhost", "")
	c.SetForceSyncOnReconnect(true)
	c.SetCacheClearCutoff(-5 * time.Minute)

	if got := c.cacheClearCutoff(); got != 0 {
		t.Fatalf("expected negative cutoff clamped to 0, got %v", got)
	}

	c.SetCacheClearCutoff(15 * time.Minute)

	// Concurrent setter/getter race check.
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)

		go func(i int) {
			defer wg.Done()

			c.SetForceSyncOnReconnect(i%2 == 0)
			c.SetCacheClearCutoff(time.Duration(i+1) * time.Minute)
			_ = c.forceSyncOnReconnect()
			_ = c.cacheClearCutoff()
		}(i)
	}

	wg.Wait()

	c.SetForceSyncOnReconnect(true)
	c.SetCacheClearCutoff(15 * time.Minute)

	teamID := "team1"
	chID := "chan1"

	c.Users.mu.Lock()
	c.Users.channels[chID] = map[string]struct{}{"u1": {}}
	c.Users.publicChannelsSynced = map[string]struct{}{teamID: {}}
	c.Users.mu.Unlock()

	// Short blip (< 15m): cache preserved even when ForceSyncOnReconnect is true.
	shortOffline := time.Now().Add(-2 * time.Minute).Unix()
	if flushed := c.flushChannelUserCacheOnReconnect(shortOffline); flushed {
		t.Fatal("expected short blip not to flush channel user cache")
	}

	c.Users.mu.RLock()
	_, hasChan := c.Users.channels[chID]
	_, hasPublic := c.Users.publicChannelsSynced[teamID]
	c.Users.mu.RUnlock()

	if !hasChan || !hasPublic {
		t.Fatal("expected channels and publicChannelsSynced preserved on short blip")
	}

	// Long outage (>= 15m) with ForceSyncOnReconnect disabled: cache preserved.
	c.SetForceSyncOnReconnect(false)

	longOffline := time.Now().Add(-30 * time.Minute).Unix()
	if flushed := c.flushChannelUserCacheOnReconnect(longOffline); flushed {
		t.Fatal("expected flush skipped when ForceSyncOnReconnect is false")
	}

	// Long outage (>= 15m) with ForceSyncOnReconnect enabled: both caches cleared.
	c.SetForceSyncOnReconnect(true)

	if flushed := c.flushChannelUserCacheOnReconnect(longOffline); !flushed {
		t.Fatal("expected flush when offline >= cutoff and ForceSyncOnReconnect is true")
	}

	c.Users.mu.RLock()
	chanCount := len(c.Users.channels)
	publicCount := len(c.Users.publicChannelsSynced)
	c.Users.mu.RUnlock()

	if chanCount != 0 || publicCount != 0 {
		t.Fatalf("expected flushed caches, got channels=%d publicChannelsSynced=%d", chanCount, publicCount)
	}
}

func TestUpdateChannelsTeamRespectsPublicChannelsSyncedAndPrunesDMs(t *testing.T) {
	var publicCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.Contains(r.URL.Path, "/users/me1/teams/team1/channels"):
			_, _ = io.WriteString(w, `[
				{"id":"ch-keep","team_id":"team1","type":"O","name":"town-square","display_name":"Town Square"},
				{"id":"dm-keep","team_id":"","type":"D","name":"me1__u2","display_name":""}
			]`)
		case strings.Contains(r.URL.Path, "/teams/team1/channels"):
			publicCalls.Add(1)

			_, _ = io.WriteString(w, `[]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := New("alice", "pass", "team1", strings.TrimPrefix(srv.URL, "http://"), "")
	c.NoTLS = true
	c.LazyPublicChannels = false
	c.SetForceSyncOnReconnect(true)
	c.Client = model.NewAPIv4Client(srv.URL)
	c.Client.SetToken("tok")
	c.User = &model.User{Id: "me1", Username: "alice"}

	c.Users.mu.Lock()
	c.Users.channelData = map[string]*model.Channel{
		"ch-keep": {Id: "ch-keep", TeamId: "team1", Type: model.ChannelTypeOpen, Name: "town-square"},
		"dm-keep": {Id: "dm-keep", TeamId: "", Type: model.ChannelTypeDirect, Name: "me1__u2"},
		"dm-gone": {Id: "dm-gone", TeamId: "", Type: model.ChannelTypeDirect, Name: "me1__u3"},
		"gm-gone": {Id: "gm-gone", TeamId: "", Type: model.ChannelTypeGroup, Name: "gmhash"},
	}
	c.Users.joinedChannels = map[string]struct{}{
		"ch-keep": {},
		"dm-keep": {},
		"dm-gone": {},
		"gm-gone": {},
	}
	c.Users.publicChannelsSynced = map[string]struct{}{"team1": {}}
	c.Users.mu.Unlock()

	err := c.UpdateChannelsTeam(t.Context(), "team1")
	if err != nil {
		t.Fatalf("UpdateChannelsTeam failed: %v", err)
	}

	// Short blip preserved publicChannelsSynced, so public channel crawl must not run even when ForceSyncOnReconnect=true.
	if publicCalls.Load() != 0 {
		t.Fatalf("expected 0 public channel crawl calls when publicChannelsSynced is set, got %d", publicCalls.Load())
	}

	if !c.IsChannelMember("ch-keep") || !c.IsChannelMember("dm-keep") {
		t.Fatal("expected retained channel and DM to remain joined")
	}

	if c.IsChannelMember("dm-gone") || c.IsChannelMember("gm-gone") {
		t.Fatal("expected departed DM and Group DM channels pruned from joinedChannels")
	}
}

func countStatusCacheStates(c *Client, ids []string) (int, int, int) {
	var onlineCount, offlineCount, unpopulatedCount int

	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	for _, id := range ids {
		st, hasStatus := c.Users.statuses[id]
		_, hasTS := c.Users.statusLastUpdated[id]

		switch {
		case st == model.StatusOnline && hasTS:
			onlineCount++
		case st == model.StatusOffline && hasTS:
			offlineCount++
		case !hasStatus && !hasTS:
			unpopulatedCount++
		}
	}

	return onlineCount, offlineCount, unpopulatedCount
}

func TestGetStatusesNoErrorCachePoisoning(t *testing.T) {
	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v4/users/status/ids" {
			w.WriteHeader(http.StatusNotFound)
			return
		}

		var ids []string

		err := json.NewDecoder(r.Body).Decode(&ids)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		n := calls.Add(1)
		if n == 2 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"id":"err","message":"bad request","status_code":400}`)

			return
		}

		// Batch 1 returns online for first user, omits second user (server-confirmed offline).
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"user_id":"`+ids[0]+`","status":"online"}]`)
	}))
	defer srv.Close()

	c := New("alice", "pass", "team1", strings.TrimPrefix(srv.URL, "http://"), "")
	c.NoTLS = true
	c.Client = model.NewAPIv4Client(srv.URL)
	c.Client.SetToken("tok")

	// Populate 5001 users so batch 1 has 5000 IDs (succeeds) and batch 2 has 1 ID (fails with 400).
	ids := make([]string, 5001)

	c.Users.mu.Lock()
	for i := range ids {
		id := "u-" + time.Duration(i).String()
		ids[i] = id
		c.Users.users[id] = &model.User{Id: id, Username: id}
	}
	c.Users.mu.Unlock()

	c.GetStatuses(t.Context())

	onlineCount, offlineCount, unpopulatedCount := countStatusCacheStates(c, ids)
	if onlineCount != 1 || offlineCount != 4999 || unpopulatedCount != 1 {
		t.Fatalf("expected 1 online, 4999 offline (succeeded batch), 1 unpopulated (failed batch); got online=%d offline=%d unpopulated=%d",
			onlineCount, offlineCount, unpopulatedCount)
	}

	// Canceled context must not poison any IDs.
	c.Users.mu.Lock()
	c.Users.users["canceled-user"] = &model.User{Id: "canceled-user", Username: "canceled-user"}
	c.Users.mu.Unlock()

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	c.GetStatuses(canceledCtx)

	c.Users.mu.RLock()
	_, hasCanceled := c.Users.statuses["canceled-user"]
	c.Users.mu.RUnlock()

	if hasCanceled {
		t.Fatal("expected canceled GetStatuses not to stamp StatusOffline")
	}
}

func TestLivePostedDedupInMatterircdMode(t *testing.T) {
	c := New("alice", "pass", "team", "localhost", "")
	c.Matterircd = true
	c.User = &model.User{Id: "me1", Username: "alice"}

	ws := &model.WebSocketClient{
		EventChannel:    make(chan *model.WebSocketEvent, 10),
		ResponseChannel: make(chan *model.WebSocketResponse, 10),
	}

	c.wsMu.Lock()
	c.WsClient = ws
	c.WsConnected = true
	c.wsMu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan struct{})

	go func() {
		defer close(done)

		c.WsReceiver(ctx)
	}()

	postJSON := `{"id":"post1234567890123456789012","channel_id":"chan1","user_id":"u2","message":"hello"}`

	makeEvent := func(evType model.WebsocketEventType) *model.WebSocketEvent {
		ev := model.NewWebSocketEvent(evType, "team1", "chan1", "", nil, "")
		ev.Add("post", postJSON)

		return ev
	}

	for _, evType := range []model.WebsocketEventType{
		model.WebsocketEventPosted,
		model.WebsocketEventPosted,      // duplicate: must be dropped
		model.WebsocketEventPostEdited,  // edit: must pass through
		model.WebsocketEventPostDeleted, // delete: must pass through
	} {
		ws.EventChannel <- makeEvent(evType)
	}

	var received []model.WebsocketEventType

	timeout := time.After(2 * time.Second)

	for len(received) < 3 {
		select {
		case msg := <-c.MessageChan:
			received = append(received, msg.Raw.EventType())
		case <-timeout:
			t.Fatalf("timed out waiting for events, got %v", received)
		}
	}

	cancel()
	<-done

	if len(received) != 3 ||
		received[0] != model.WebsocketEventPosted ||
		received[1] != model.WebsocketEventPostEdited ||
		received[2] != model.WebsocketEventPostDeleted {
		t.Fatalf("unexpected event sequence: %v", received)
	}
}

func TestMonotonicLastPostAtAndDecodeChannelSummary(t *testing.T) {
	c := New("alice", "pass", "team1", "localhost", "")

	c.Users.mu.Lock()
	c.Users.channelData["ch1"] = &model.Channel{
		Id:         "ch1",
		TeamId:     "team1",
		Name:       "general",
		Type:       model.ChannelTypeOpen,
		LastPostAt: 5000,
		UpdateAt:   5000,
	}
	c.Users.mu.Unlock()

	// Stale channel_updated event must not roll back LastPostAt.
	c.applyChannelCacheUpdate(t.Context(), &model.Channel{
		Id:          "ch1",
		TeamId:      "team1",
		Name:        "general",
		DisplayName: "General Updated",
		Type:        model.ChannelTypeOpen,
		LastPostAt:  1000,
		UpdateAt:    2000,
	})

	ch := c.GetCachedChannel("ch1")
	if ch == nil {
		t.Fatal("expected cached channel ch1")
	}

	if ch.LastPostAt != 5000 {
		t.Fatalf("expected monotonic LastPostAt=5000, got %d", ch.LastPostAt)
	}

	if ch.DisplayName != "General Updated" {
		t.Fatalf("expected updated DisplayName, got %q", ch.DisplayName)
	}

	// Empty ID rejected by decodeChannelSummary and applyChannelCacheUpdate.
	summary, err := decodeChannelSummary(strings.NewReader(`{"id":"","name":"bad"}`))
	if err == nil || summary != nil {
		t.Fatalf("expected error and nil summary for empty id, got summary=%+v err=%v", summary, err)
	}

	c.applyChannelCacheUpdate(t.Context(), &model.Channel{Id: "", Name: "empty"})

	if c.GetCachedChannel("") != nil {
		t.Fatal("expected empty-id channel not cached")
	}
}

func TestPostCacheSyncAndGetCachedPost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/posts/post1"):
			_, _ = io.WriteString(w, `{"id":"post1","channel_id":"ch1","message":"edited"}`)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/posts/post1"):
			_, _ = io.WriteString(w, `{"status":"OK"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := New("alice", "pass", "team1", strings.TrimPrefix(srv.URL, "http://"), "")
	c.NoTLS = true
	c.Client = model.NewAPIv4Client(srv.URL)
	c.Client.SetToken("tok")

	c.postCache.Add("post1", &model.Post{Id: "post1", ChannelId: "ch1", Message: "original"})

	if got := c.GetCachedPost("post1"); got == nil || got.Message != "original" {
		t.Fatalf("expected cached original post, got %+v", got)
	}

	_, err := c.EditMessage(t.Context(), "post1", "edited")
	if err != nil {
		t.Fatalf("EditMessage failed: %v", err)
	}

	if got := c.GetCachedPost("post1"); got == nil || got.Message != "edited" {
		t.Fatalf("expected postCache refreshed after EditMessage, got %+v", got)
	}

	err = c.DeleteMessage(t.Context(), "post1")
	if err != nil {
		t.Fatalf("DeleteMessage failed: %v", err)
	}

	if got := c.GetCachedPost("post1"); got != nil {
		t.Fatalf("expected postCache evicted after DeleteMessage, got %+v", got)
	}
}

func TestAddAndRemoveChannelMemberSyncsUsersChannels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.Method {
		case http.MethodPost:
			_, _ = io.WriteString(w, `{"channel_id":"ch1","user_id":"u2"}`)
		case http.MethodDelete:
			_, _ = io.WriteString(w, `{"status":"OK"}`)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	c := New("alice", "pass", "team1", strings.TrimPrefix(srv.URL, "http://"), "")
	c.NoTLS = true
	c.Client = model.NewAPIv4Client(srv.URL)
	c.Client.SetToken("tok")
	c.User = &model.User{Id: "me1", Username: "alice"}

	c.Users.mu.Lock()
	c.Users.channels["ch1"] = map[string]struct{}{"me1": {}}
	c.Users.joinedChannels["ch1"] = struct{}{}
	c.Users.mu.Unlock()

	_, err := c.AddChannelMember(t.Context(), "ch1", "u2")
	if err != nil {
		t.Fatalf("AddChannelMember failed: %v", err)
	}

	c.Users.mu.RLock()
	_, added := c.Users.channels["ch1"]["u2"]
	c.Users.mu.RUnlock()

	if !added {
		t.Fatal("expected AddChannelMember to add u2 to Users.channels[ch1]")
	}

	err = c.RemoveUserFromChannel(t.Context(), "ch1", "u2")
	if err != nil {
		t.Fatalf("RemoveUserFromChannel failed: %v", err)
	}

	c.Users.mu.RLock()
	_, stillPresent := c.Users.channels["ch1"]["u2"]
	c.Users.mu.RUnlock()

	if stillPresent {
		t.Fatal("expected RemoveUserFromChannel to remove u2 from Users.channels[ch1]")
	}

	// Self removal also removes ch1 from joinedChannels.
	err = c.RemoveUserFromChannel(t.Context(), "ch1", "me1")
	if err != nil {
		t.Fatalf("RemoveUserFromChannel self failed: %v", err)
	}

	if c.IsChannelMember("ch1") {
		t.Fatal("expected self RemoveUserFromChannel to unmark joinedChannels")
	}
}

func TestGetPostsBoundaryDedupAndPageErrorReturnsNil(t *testing.T) {
	var failSecondPage atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		page := r.URL.Query().Get("page")
		switch page {
		case "0":
			// Return 200 posts so pagination continues to page 1.
			order := make([]string, 200)
			posts := make(map[string]*model.Post, 200)

			for i := range 200 {
				id := "p" + strings.Repeat("0", 3-len(string(rune('0'+i/100)))) + time.Duration(i).String()
				if i == 199 {
					id = "boundary-post"
				}

				order[i] = id
				posts[id] = &model.Post{Id: id, ChannelId: "ch1", Message: id}
			}

			_ = json.NewEncoder(w).Encode(&model.PostList{Order: order, Posts: posts})
		case "1":
			if failSecondPage.Load() {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"id":"err","message":"bad request","status_code":400}`)

				return
			}

			// Duplicate "boundary-post" across pages plus a new post "p-page1".
			_ = json.NewEncoder(w).Encode(&model.PostList{
				Order: []string{"boundary-post", "p-page1"},
				Posts: map[string]*model.Post{
					"boundary-post": {Id: "boundary-post", ChannelId: "ch1", Message: "boundary"},
					"p-page1":       {Id: "p-page1", ChannelId: "ch1", Message: "page1"},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(&model.PostList{})
		}
	}))
	defer srv.Close()

	c := New("alice", "pass", "team1", strings.TrimPrefix(srv.URL, "http://"), "")
	c.NoTLS = true
	c.Client = model.NewAPIv4Client(srv.URL)
	c.Client.SetToken("tok")

	pl := c.GetPosts(t.Context(), "ch1", 210)
	if pl == nil {
		t.Fatal("expected non-nil PostList")
	}

	if len(pl.Order) != 201 {
		t.Fatalf("expected 201 deduplicated posts, got %d", len(pl.Order))
	}

	failSecondPage.Store(true)

	if failed := c.GetPosts(t.Context(), "ch1", 210); failed != nil {
		t.Fatalf("expected nil on page 1 error, got %d posts", len(failed.Order))
	}
}

func TestGetCachedDirectChannelIDByNick(t *testing.T) {
	c := New("alice", "pass", "team1", "localhost", "")
	c.User = &model.User{Id: "me1", Username: "alice"}

	c.Users.mu.Lock()
	c.Users.users["u2"] = &model.User{Id: "u2", Username: "robert", Nickname: "bobby"}
	c.Users.channelData["dm-robert"] = &model.Channel{
		Id:   "dm-robert",
		Type: model.ChannelTypeDirect,
		Name: "me1__u2",
	}
	c.Users.mu.Unlock()

	if got := c.GetCachedDirectChannelIDByNick("robert", false); got != "dm-robert" {
		t.Fatalf("expected username lookup to find dm-robert, got %q", got)
	}

	if got := c.GetCachedDirectChannelIDByNick("bobby", false); got != "" {
		t.Fatalf("expected nickname lookup ignored when preferNickname=false, got %q", got)
	}

	if got := c.GetCachedDirectChannelIDByNick("bobby", true); got != "dm-robert" {
		t.Fatalf("expected nickname lookup to find dm-robert when preferNickname=true, got %q", got)
	}

	if got := c.GetCachedDirectChannelIDByNick("robert", true); got != "dm-robert" {
		t.Fatalf("expected username fallback when preferNickname=true, got %q", got)
	}

	if got := c.GetCachedDirectChannelIDByNick("ROBERT", false); got != "dm-robert" {
		t.Fatalf("expected case-insensitive username lookup to find dm-robert, got %q", got)
	}

	if got := c.GetCachedDirectChannelIDByNick("BOBBY", true); got != "dm-robert" {
		t.Fatalf("expected case-insensitive nickname lookup to find dm-robert, got %q", got)
	}
}

func newBackwardClockPingTestServer(t *testing.T) (*httptest.Server, chan string, *atomic.Int32) {
	t.Helper()

	pingReceived := make(chan string, 4)

	var httpPingCalls atomic.Int32

	upgrader := websocket.Upgrader{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/api/v4/websocket") {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()

			for {
				_, raw, readErr := conn.ReadMessage()
				if readErr != nil {
					return
				}

				var req struct {
					Action string `json:"action"`
				}

				if json.Unmarshal(raw, &req) == nil && req.Action == "ping" {
					pingReceived <- req.Action
				}
			}
		}

		if strings.HasSuffix(r.URL.Path, "/system/ping") {
			httpPingCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"OK"}`)

			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	return srv, pingReceived, &httpPingCalls
}

func TestDoCheckAliveHandlesBackwardClockJump(t *testing.T) {
	srv, pingReceived, httpPingCalls := newBackwardClockPingTestServer(t)

	wsBaseURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	ws, appErr := model.NewWebSocketClient4(wsBaseURL, "test-token")
	if appErr != nil {
		t.Fatalf("failed to dial test websocket: %v", appErr)
	}

	ws.Listen()
	defer discardWs(ws)

	c := New("alice", "pass", "team1", strings.TrimPrefix(srv.URL, "http://"), "")
	c.NoTLS = true
	c.Client = model.NewAPIv4Client(srv.URL)

	err := c.installWs(t.Context(), ws)
	if err != nil {
		t.Fatalf("installWs failed: %v", err)
	}

	// Simulate NTP backward step: lastWsActivity is 10 minutes in the future.
	futureUnix := time.Now().Add(10 * time.Minute).Unix()
	c.lastWsActivity.Store(futureUnix)

	// Connected socket must send a WebSocket ping and succeed (not tear down a healthy socket)
	// while re-anchoring lastWsActivity out of the future.
	err = c.doCheckAlive(t.Context())
	if err != nil {
		t.Fatalf("expected doCheckAlive to send WS ping on backward clock jump, got error: %v", err)
	}

	select {
	case action := <-pingReceived:
		if action != "ping" {
			t.Fatalf("expected websocket ping action, got %q", action)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for websocket ping frame")
	}

	if httpPingCalls.Load() != 0 {
		t.Fatalf("expected WS ping instead of HTTP GetPing fallback, got %d HTTP calls", httpPingCalls.Load())
	}

	if reanchored := c.lastWsActivity.Load(); reanchored > time.Now().Unix() {
		t.Fatalf("expected lastWsActivity re-anchored out of the future, got %d", reanchored)
	}

	// Half-open connected socket (no pong received after re-anchoring) trips the 45s silence check.
	c.lastWsActivity.Store(time.Now().Add(-50 * time.Second).Unix())

	err = c.doCheckAlive(t.Context())
	if err == nil || !strings.Contains(err.Error(), "websocket silent") {
		t.Fatalf("expected websocket silent error after aging past 45s without pong, got %v", err)
	}

	if httpPingCalls.Load() != 1 {
		t.Fatalf("expected 1 fallback HTTP GetPing call for silent socket, got %d", httpPingCalls.Load())
	}

	// Disconnected socket on a backward clock jump falls through to HTTP GetPing and returns error.
	c.wsMu.Lock()
	c.WsConnected = false
	c.wsMu.Unlock()
	c.lastWsActivity.Store(futureUnix)

	err = c.doCheckAlive(t.Context())
	if err == nil {
		t.Fatal("expected doCheckAlive to fail when WS is disconnected during backward clock jump")
	}

	if httpPingCalls.Load() != 2 {
		t.Fatalf("expected 2 fallback HTTP GetPing calls total, got %d", httpPingCalls.Load())
	}
}

func TestRefreshChannelNameTerminalAuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"id":"err","message":"forbidden","status_code":403}`)
	}))
	defer srv.Close()

	c := New("alice", "pass", "team1", strings.TrimPrefix(srv.URL, "http://"), "")
	c.NoTLS = true
	c.Client = model.NewAPIv4Client(srv.URL)
	c.Client.SetToken("tok")

	resolved, terminal := c.refreshChannelName(t.Context(), "ch1")
	if resolved || !terminal {
		t.Fatalf("expected refreshChannelName to return resolved=false, terminal=true on HTTP 403, got resolved=%v terminal=%v", resolved, terminal)
	}
}

func TestUserCacheGuardsAndSelfUserUpdatedSync(t *testing.T) {
	c := New("alice", "pass", "team1", "localhost", "")
	c.User = &model.User{Id: "me1", Username: "alice", Nickname: "oldnick"}

	// Empty IDs must not be cached.
	c.UpdateUser(&model.User{Id: "", Username: "ghost"})
	c.UpdateUserSummary(&UserSummary{Id: "", Username: "ghost"})
	c.UpdateChannelUsersCache("ch1", &model.User{Id: "", Username: "ghost"})
	c.UpdateTeamUsersCache("team1", &model.User{Id: "", Username: "ghost"})

	if _, ok := c.GetUsers()[""]; ok {
		t.Fatal("expected empty-ID user never cached")
	}

	// Stale UpdateAt must not overwrite newer cached user.
	c.UpdateUser(&model.User{Id: "u2", Username: "bob", Nickname: "new", UpdateAt: 2000})
	c.UpdateUser(&model.User{Id: "u2", Username: "bob", Nickname: "stale", UpdateAt: 1000})

	if got := c.GetCachedUser("u2"); got == nil || got.Nickname != "new" {
		t.Fatalf("expected newer nickname preserved, got %+v", got)
	}

	// Self user_updated keeps m.User in sync.
	c.applyUserCacheUpdateWithProps(model.WebsocketEventUserUpdated, "team1", "", &model.User{
		Id:       "me1",
		Username: "alice",
		Nickname: "newnick",
		UpdateAt: 3000,
	}, false, true, 3000)

	c.RLock()
	nick := c.User.Nickname
	c.RUnlock()

	if nick != "newnick" {
		t.Fatalf("expected m.User.Nickname synced to newnick, got %q", nick)
	}
}

func TestCreateCookieJarNoTLSAndHostname(t *testing.T) {
	c := New("alice", "pass", "team1", "chat.example.com:8065", "")
	c.NoTLS = true

	jar := c.createCookieJar("secret-token")
	if jar == nil {
		t.Fatal("expected non-nil cookie jar")
	}

	u, err := url.Parse("http://chat.example.com:8065/api/v4/users/me")
	if err != nil {
		t.Fatalf("url.Parse failed: %v", err)
	}

	cookies := jar.Cookies(u)
	if len(cookies) != 1 || cookies[0].Name != "MMAUTHTOKEN" || cookies[0].Value != "secret-token" {
		t.Fatalf("expected MMAUTHTOKEN cookie for http://chat.example.com:8065, got %+v", cookies)
	}
}

func TestDecodeJSONArrayNullDrainAndGetUserByUsernameNoCascade(t *testing.T) {
	// Ensure trailing whitespace after JSON null is drained cleanly.
	r := strings.NewReader("null   \n")

	n, err := decodeJSONArray(r, func(*ChannelSummary) {})
	if err != nil {
		t.Fatalf("decodeJSONArray(null) failed: %v", err)
	}

	if n != 0 {
		t.Fatalf("expected 0 elements for null, got %d", n)
	}

	rem, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll failed: %v", err)
	}

	if len(rem) != 0 {
		t.Fatalf("expected trailing bytes drained after null, %d remained", len(rem))
	}

	// GetUserByUsername must not cascade to GetUser on HTTP 500 (bounded ctx avoids long retry sleeps).
	var byIDCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v4/users/username/") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"id":"err","message":"boom","status_code":500}`)

			return
		}

		byIDCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := New("alice", "pass", "team1", strings.TrimPrefix(srv.URL, "http://"), "")
	c.NoTLS = true
	c.Client = model.NewAPIv4Client(srv.URL)
	c.Client.SetToken("tok")

	reqCtx, reqCancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer reqCancel()

	if got := c.GetUserByUsername(reqCtx, "bob"); got != nil {
		t.Fatalf("expected nil on 500, got %+v", got)
	}

	if byIDCalls.Load() != 0 {
		t.Fatalf("expected GetUserByUsername not to cascade to GetUser on 500, got %d calls", byIDCalls.Load())
	}
}
