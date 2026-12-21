package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/gorilla/websocket"
	"github.com/matterbridge/matterclient"
	"github.com/mattermost/mattermost/server/public/model"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

const (
	testMeID    = "me000000000000000000000001"
	testPeerID  = "peer0000000000000000000002"
	testAliceID = "alice000000000000000000003"
	testBobID   = "bob00000000000000000000004"
	testCarolID = "carol000000000000000000005"
	testDMName  = testMeID + "__" + testPeerID
)

func newBenchMattermostWithCache(tb testing.TB) (*Mattermost, func()) {
	tb.Helper()

	return newMattermostWithCacheConfig(tb, "", nil)
}

func newMattermostWithCacheConfig(tb testing.TB, tomlCfg string, missingHits *atomic.Int32) (*Mattermost, func()) {
	tb.Helper()

	loggerOnce.Do(func() {
		l := logrus.New()
		l.SetOutput(io.Discard)
		logger = logrus.NewEntry(l)
	})

	cfgPath := filepath.Join(tb.TempDir(), "matterircd.toml")
	if tomlCfg != "" {
		err := os.WriteFile(cfgPath, []byte(tomlCfg), 0o600)
		if err != nil {
			tb.Fatal(err)
		}
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("bench", pflag.ContinueOnError))
	if err != nil {
		tb.Fatal(err)
	}

	channels := map[string]*model.Channel{
		"ch-main": {
			Id:     "ch-main",
			TeamId: "team-main",
			Type:   model.ChannelTypeOpen,
			Name:   "town-square",
		},
		"ch-other": {
			Id:     "ch-other",
			TeamId: "team-other",
			Type:   model.ChannelTypePrivate,
			Name:   "ops-alerts",
		},
		"ch-group": {
			Id:          "ch-group",
			Type:        model.ChannelTypeGroup,
			Name:        "gm-hash-123",
			DisplayName: "alice, bob, carol",
		},
		"ch-dm": {
			Id:   "ch-dm",
			Type: model.ChannelTypeDirect,
			Name: testDMName,
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for id, ch := range channels {
			if r.URL.Path == "/api/v4/channels/"+id {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(ch)

				return
			}
		}

		if missingHits != nil && strings.HasPrefix(r.URL.Path, "/api/v4/channels/") {
			missingHits.Add(1)
		}

		w.WriteHeader(http.StatusNotFound)
	}))

	mc := matterclient.New("me", "pass", "mainteam", srv.Listener.Addr().String(), "")
	mc.Client = model.NewAPIv4Client(srv.URL)
	mc.User = &model.User{Id: testMeID, Username: "me", Nickname: "me"}

	mainTeam := &matterclient.Team{
		ID:   "team-main",
		Team: &model.Team{Id: "team-main", Name: "mainteam"},
	}
	otherTeam := &matterclient.Team{
		ID:   "team-other",
		Team: &model.Team{Id: "team-other", Name: "otherteam"},
	}
	mc.Team = mainTeam
	mc.OtherTeams = map[string]*matterclient.Team{
		mainTeam.ID:  mainTeam,
		otherTeam.ID: otherTeam,
	}

	mc.UpdateUser(mc.User)
	mc.UpdateUser(&model.User{Id: testPeerID, Username: "peer", Nickname: "peer"})
	mc.UpdateUser(&model.User{Id: testAliceID, Username: "alice", FirstName: "Alice", LastName: "Smith"})
	mc.UpdateUser(&model.User{Id: testBobID, Username: "bob", FirstName: "Bob", LastName: "Jones"})
	mc.UpdateUser(&model.User{Id: testCarolID, Username: "carol", FirstName: "Carol", LastName: "Lee"})

	ctx := context.Background()
	for id := range channels {
		if ch := mc.GetChannel(ctx, id); ch == nil {
			tb.Fatalf("failed to warm cache for channel %s", id)
		}
	}

	m := &Mattermost{
		mc:        mc,
		cfg:       cfg,
		eventChan: make(chan *bridge.Event, 16),
		done:      make(chan struct{}),
	}

	return m, srv.Close
}

func TestHandleWsActionPostUsesPredecodedPostAndFallsBack(t *testing.T) {
	m, cleanup := newBenchMattermostWithCache(t)
	defer cleanup()

	l := logrus.New()
	l.SetOutput(io.Discard)
	entry := logrus.NewEntry(l)
	ctx := context.Background()

	// Predecoded post must be reused without touching raw JSON (even if raw JSON is invalid).
	evPredecoded := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-main", "ch-main", "", nil, "")
	evPredecoded.Add("post", "{intentionally-invalid-json")
	evPredecoded.Add("channel_type", "O")

	pre := &model.Post{
		Id:        "pre-1",
		ChannelId: "ch-main",
		UserId:    testAliceID,
		CreateAt:  1700000000000,
		Message:   "from predecoded",
	}

	m.handleWsActionPost(ctx, evPredecoded, pre, nil, entry)

	ev := <-m.eventChan
	assert.Equal(t, "channel_message", ev.Type)

	cm, ok := ev.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "pre-1", cm.MessageID)
	assert.Equal(t, "from predecoded", cm.Text)
	assert.Equal(t, "alice", cm.Sender.Nick)

	// Nil predecoded falls back to JSON string unmarshaling.
	raw, err := json.Marshal(&model.Post{
		Id:        "raw-1",
		ChannelId: "ch-main",
		UserId:    testBobID,
		CreateAt:  1700000001000,
		Message:   "from json",
	})
	if err != nil {
		t.Fatal(err)
	}

	evRaw := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-main", "ch-main", "", nil, "")
	evRaw.Add("post", string(raw))
	evRaw.Add("channel_type", "O")

	m.handleWsActionPost(ctx, evRaw, nil, nil, entry)

	ev = <-m.eventChan
	cm, ok = ev.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "raw-1", cm.MessageID)
	assert.Equal(t, "from json", cm.Text)
	assert.Equal(t, "bob", cm.Sender.Nick)

	// Nil predecoded with *model.Post directly in wsData["post"] also works.
	evPtr := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-main", "ch-main", "", nil, "")
	evPtr.Add("post", &model.Post{
		Id:        "ptr-1",
		ChannelId: "ch-main",
		UserId:    testCarolID,
		CreateAt:  1700000002000,
		Message:   "from ptr",
	})
	evPtr.Add("channel_type", "O")

	m.handleWsActionPost(ctx, evPtr, nil, nil, entry)

	ev = <-m.eventChan
	cm, ok = ev.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "ptr-1", cm.MessageID)
	assert.Equal(t, "from ptr", cm.Text)
	assert.Equal(t, "carol", cm.Sender.Nick)

	// Nil predecoded with malformed JSON logs and returns without emitting.
	m.handleWsActionPost(ctx, evPredecoded, nil, nil, entry)
	assert.Empty(t, m.eventChan)
}

func TestDispatchWsMessagesUsesPredecodedChannelID(t *testing.T) {
	m, cleanup := newBenchMattermostWithCache(t)
	defer cleanup()

	ev := model.NewWebSocketEvent(model.WebsocketEventPosted, "", "", "", nil, "")
	ev.Add("post", "{invalid-json")

	m.mc.MessageChan <- &matterclient.Message{
		Raw:  ev,
		Post: &model.Post{Id: "p1", ChannelId: "ch-main"},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	quitChan := make(chan struct{})
	defer close(quitChan)

	workChan := make(chan wsWorkItem, 1)

	go m.dispatchWsMessages(ctx, quitChan, workChan)

	item := <-workChan
	assert.NotNil(t, item.turn)
	assert.NotNil(t, item.msg.Post)
	item.turn.cancel()
}

func TestGetChannelNameSingleLookupAndEdgeCases(t *testing.T) {
	var missingHits atomic.Int32

	m, cleanup := newMattermostWithCacheConfig(t, "", &missingHits)
	defer cleanup()

	ctx := context.Background()

	assert.Equal(t, "#town-square", m.GetChannelName(ctx, "ch-main"))
	assert.Equal(t, "#otherteam/ops-alerts", m.GetChannelName(ctx, "ch-other"))
	assert.Equal(t, "#alice-bob-carol", m.GetChannelName(ctx, "ch-group"))
	assert.Equal(t, testDMName, m.GetChannelName(ctx, "ch-dm"))
	assert.Empty(t, m.GetChannelName(ctx, ""))
	assert.Equal(t, "#already", m.GetChannelName(ctx, "#already"))
	assert.Equal(t, "&messages", m.GetChannelName(ctx, "&messages"))
	assert.Equal(t, "me", m.GetChannelName(ctx, "me"))

	// Missing channel must issue only one GetChannel lookup (not three).
	assert.Equal(t, "missing-ch", m.GetChannelName(ctx, "missing-ch"))
	assert.Equal(t, int32(1), missingHits.Load())

	// PrefixMainTeam=true prefixes main team channels, but still keeps group channels unprefixed.
	mPrefixed, cleanupPrefixed := newMattermostWithCacheConfig(t, "[mattermost]\nPrefixMainTeam = true\n", nil)
	defer cleanupPrefixed()

	assert.Equal(t, "#mainteam/town-square", mPrefixed.GetChannelName(ctx, "ch-main"))
	assert.Equal(t, "#otherteam/ops-alerts", mPrefixed.GetChannelName(ctx, "ch-other"))
	assert.Equal(t, "#alice-bob-carol", mPrefixed.GetChannelName(ctx, "ch-group"))
	assert.Equal(t, testDMName, mPrefixed.GetChannelName(ctx, "ch-dm"))
}

func TestPostListToEventsMultiChannelAndWebhookOverride(t *testing.T) {
	m, cleanup := newBenchMattermostWithCache(t)
	defer cleanup()

	botPost := &model.Post{
		Id:        "p3",
		ChannelId: "ch-other",
		UserId:    testAliceID,
		CreateAt:  300,
		Message:   "alert firing",
	}
	botPost.SetProps(model.StringInterface{"override_username": "alertbot"})

	postList := &model.PostList{
		Order: []string{"p4", "p3", "p2", "p1"},
		Posts: map[string]*model.Post{
			"p1": {Id: "p1", ChannelId: "ch-main", UserId: testAliceID, CreateAt: 100, Message: "hi main"},
			"p2": {Id: "p2", ChannelId: "ch-dm", UserId: testPeerID, CreateAt: 200, Message: "hi dm"},
			"p3": botPost,
			"p4": {Id: "p4", ChannelId: "ch-main", UserId: testAliceID, CreateAt: 400, Message: "still alice"},
		},
	}

	events := m.postListToEvents(context.Background(), postList, "search", 0)
	assert.Len(t, events, 4)

	ev1, ok := events[0].Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "alice", ev1.Sender.Nick)
	assert.Equal(t, "ch-main", ev1.ChannelID)

	ev2, ok := events[1].Data.(*bridge.DirectMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "peer", ev2.Sender.Nick)
	assert.Equal(t, "peer", ev2.Receiver.Nick)

	ev3, ok := events[2].Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "alertbot", ev3.Sender.Nick)
	assert.Equal(t, "ch-other", ev3.ChannelID)

	// Webhook override on p3 must not pollute the cached UserInfo for u1 on p4.
	ev4, ok := events[3].Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "alice", ev4.Sender.Nick)
	assert.Equal(t, "ch-main", ev4.ChannelID)
}

func TestSendTypingResolvesTeamFromCacheWithoutREST(t *testing.T) {
	var teamRESTCalls atomic.Int32

	chOther := &model.Channel{
		Id:     "ch-other-id",
		TeamId: "team-other",
		Type:   model.ChannelTypePrivate,
		Name:   "ops-alerts",
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v4/teams/name/"):
			teamRESTCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		case r.URL.Path == "/api/v4/channels/"+chOther.Id:
			w.Header().Set("Content-Type", "application/json")

			encErr := json.NewEncoder(w).Encode(chOther)
			if encErr != nil {
				http.Error(w, encErr.Error(), http.StatusInternalServerError)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	m, wsReqs := newConnectedMattermost(t, handler)
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("EnableTyping = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	m.cfg = cfg

	mainTeam := &matterclient.Team{ID: "team-main", Team: &model.Team{Id: "team-main", Name: "mainteam"}}
	otherTeam := &matterclient.Team{ID: "team-other", Team: &model.Team{Id: "team-other", Name: "otherteam"}}
	m.mc.Team = mainTeam
	m.mc.OtherTeams = map[string]*matterclient.Team{
		mainTeam.ID:  mainTeam,
		otherTeam.ID: otherTeam,
	}

	ctx := context.Background()
	if ch := m.mc.GetChannel(ctx, chOther.Id); ch == nil {
		t.Fatal("failed to cache otherteam channel")
	}

	// Verify cached team lookups avoid REST completely.
	assert.Equal(t, otherTeam.Team, m.mc.GetCachedTeamByName("otherteam"))
	assert.Equal(t, otherTeam.Team, m.mc.GetCachedTeamByName("OTHERTEAM"))

	team, err := m.mc.GetTeamByName(ctx, "otherteam")
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, otherTeam.Team, team)

	// SendTyping on a #-prefixed cross-team IRC channel resolves from cache without REST.
	m.SendTyping(ctx, "#otherteam/ops-alerts")

	select {
	case req := <-wsReqs:
		assert.Equal(t, "user_typing", req.Action)
		assert.Equal(t, chOther.Id, req.Data["channel_id"])
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for user_typing websocket frame")
	}

	assert.Equal(t, int32(0), teamRESTCalls.Load())
}

func BenchmarkGetChannelNameMainTeam(b *testing.B) {
	m, cleanup := newBenchMattermostWithCache(b)
	defer cleanup()

	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = m.GetChannelName(ctx, "ch-main")
	}
}

func BenchmarkGetChannelNameOtherTeam(b *testing.B) {
	m, cleanup := newBenchMattermostWithCache(b)
	defer cleanup()

	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = m.GetChannelName(ctx, "ch-other")
	}
}

func BenchmarkGetChannelNameDM(b *testing.B) {
	m, cleanup := newBenchMattermostWithCache(b)
	defer cleanup()

	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = m.GetChannelName(ctx, "ch-dm")
	}
}

func BenchmarkPostListToEvents100(b *testing.B) {
	m, cleanup := newBenchMattermostWithCache(b)
	defer cleanup()

	const n = 100

	userIDs := []string{testAliceID, testBobID, testCarolID}
	baseOrder := make([]string, n)
	posts := make(map[string]*model.Post, n)

	for i := range n {
		id := fmt.Sprintf("post-%03d", i)
		baseOrder[i] = id
		posts[id] = &model.Post{
			Id:        id,
			ChannelId: "ch-main",
			UserId:    userIDs[i%len(userIDs)],
			CreateAt:  int64(1000 + (n - i)),
			Message:   "hello world from scrollback",
		}
	}

	orderBuf := make([]string, n)
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		copy(orderBuf, baseOrder)
		pl := &model.PostList{Order: orderBuf, Posts: posts}
		_ = m.postListToEvents(ctx, pl, "scrollback", 0)
	}
}

func BenchmarkPostListToEvents100DM(b *testing.B) {
	m, cleanup := newBenchMattermostWithCache(b)
	defer cleanup()

	const n = 100

	userIDs := []string{testMeID, testPeerID}
	baseOrder := make([]string, n)
	posts := make(map[string]*model.Post, n)

	for i := range n {
		id := fmt.Sprintf("dm-%03d", i)
		baseOrder[i] = id
		posts[id] = &model.Post{
			Id:        id,
			ChannelId: "ch-dm",
			UserId:    userIDs[i%len(userIDs)],
			CreateAt:  int64(1000 + (n - i)),
			Message:   "direct message history line",
		}
	}

	orderBuf := make([]string, n)
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		copy(orderBuf, baseOrder)
		pl := &model.PostList{Order: orderBuf, Posts: posts}
		_ = m.postListToEvents(ctx, pl, "scrollback", 0)
	}
}

func BenchmarkHandleWsActionPost(b *testing.B) {
	m, cleanup := newBenchMattermostWithCache(b)
	defer cleanup()

	post := &model.Post{
		Id:        "post-ws-1",
		ChannelId: "ch-main",
		UserId:    testAliceID,
		CreateAt:  1700000000000,
		Message:   "hello from websocket",
	}

	rawPost, err := json.Marshal(post)
	if err != nil {
		b.Fatal(err)
	}

	ev := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-main", "ch-main", "", nil, "")
	ev.Add("post", string(rawPost))
	ev.Add("channel_type", "O")
	ev.Add("channel_name", "town-square")

	l := logrus.New()
	l.SetOutput(io.Discard)
	l.SetLevel(logrus.InfoLevel)
	entry := logrus.NewEntry(l)
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		m.handleWsActionPost(ctx, ev, post, nil, entry)
		<-m.eventChan
	}
}

var (
	_ bridge.ChannelUserIDsGetter = (*Mattermost)(nil)
	_ bridge.UserIDsGetter        = (*Mattermost)(nil)
)

type testWireUser struct {
	ID        string `json:"id"`
	Username  string `json:"username"`
	Nickname  string `json:"nickname,omitempty"`
	Email     string `json:"email,omitempty"`
	FirstName string `json:"first_name,omitempty"`
	LastName  string `json:"last_name,omitempty"`
	Roles     string `json:"roles,omitempty"`
}

func TestLoginSeedsSelfUserCache(t *testing.T) {
	tests := []struct {
		name string
		pass string
	}{
		{name: "token_login", pass: "token=secret-token"},
		{name: "password_login", pass: "secret-pass"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var selfUserGETCalls atomic.Int32

			selfUser := testWireUser{
				ID:       testMeID,
				Username: "me",
				Nickname: "me",
				Email:    "me@example.com",
			}

			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Version-Id", "9.0.0.0")

				switch {
				case r.URL.Path == "/api/v4/users/logout":
					_, _ = w.Write([]byte(`{"status":"OK"}`))
				case r.URL.Path == "/api/v4/users/me" || r.URL.Path == "/api/v4/users/login":
					w.Header().Set("Token", "session-token")

					encErr := json.NewEncoder(w).Encode(selfUser)
					if encErr != nil {
						http.Error(w, encErr.Error(), http.StatusInternalServerError)
					}
				case r.URL.Path == "/api/v4/users/"+testMeID:
					selfUserGETCalls.Add(1)

					encErr := json.NewEncoder(w).Encode(selfUser)
					if encErr != nil {
						http.Error(w, encErr.Error(), http.StatusInternalServerError)
					}
				case r.URL.Path == "/api/v4/users/"+testMeID+"/teams":
					_ = json.NewEncoder(w).Encode([]*model.Team{{Id: "team-main", Name: "mainteam"}})
				case strings.HasPrefix(r.URL.Path, "/api/v4/users/"+testMeID+"/teams/"):
					_, _ = w.Write([]byte(`[]`))
				case r.URL.Path == "/api/v4/users":
					_, _ = w.Write([]byte(`[]`))
				default:
					_, _ = w.Write([]byte(`[]`))
				}
			})

			srv, _ := startMockMMServer(t, handler)

			mc := matterclient.New("me", tc.pass, "mainteam", strings.TrimPrefix(srv.URL, "http://"), "")
			mc.NoTLS = true
			mc.AsyncUserPrefetch = true
			mc.LazyPublicChannels = true
			mc.Ctx = context.Background()

			t.Cleanup(func() {
				_ = mc.Logout(context.Background())
			})

			err := mc.Login(t.Context())
			if err != nil {
				t.Fatalf("Login failed: %v", err)
			}

			got := mc.GetUser(t.Context(), testMeID)
			if got == nil {
				t.Fatal("expected cached self user after login")
			}

			assert.Equal(t, testMeID, got.Id)
			assert.Equal(t, "me", got.Username)
			assert.Equal(t, int32(0), selfUserGETCalls.Load())
		})
	}
}

func TestGetChannelUserIDsAndGetUserIDs(t *testing.T) {
	var (
		channelUsersCalls atomic.Int32
		singleUserCalls   atomic.Int32
	)

	channelMembers := []testWireUser{
		{ID: testAliceID, Username: "alice", FirstName: "Alice", LastName: "Smith"},
		{ID: testBobID, Username: "bob", FirstName: "Bob", LastName: "Jones"},
		{ID: testCarolID, Username: "carol", FirstName: "Carol", LastName: "Lee"},
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.URL.Path == "/api/v4/users" && r.URL.Query().Get("in_channel") == "ch-ids":
			channelUsersCalls.Add(1)

			encErr := json.NewEncoder(w).Encode(channelMembers)
			if encErr != nil {
				http.Error(w, encErr.Error(), http.StatusInternalServerError)
			}
		case strings.HasPrefix(r.URL.Path, "/api/v4/users/"):
			singleUserCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	mc := matterclient.New("me", "pass", "mainteam", strings.TrimPrefix(srv.URL, "http://"), "")
	mc.Client = model.NewAPIv4Client(srv.URL)
	mc.User = &model.User{Id: testMeID, Username: "me"}
	mc.UpdateUser(mc.User)

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	m := &Mattermost{mc: mc, cfg: cfg}
	ctx := t.Context()

	// Cache miss populates both channel and user caches.
	ids, err := m.GetChannelUserIDs(ctx, "ch-ids")
	if err != nil {
		t.Fatalf("GetChannelUserIDs miss failed: %v", err)
	}

	sort.Strings(ids)
	assert.Equal(t, []string{testAliceID, testBobID, testCarolID}, ids)
	assert.Equal(t, int32(1), channelUsersCalls.Load())

	// Cache hit returns the same member IDs without any HTTP request.
	idsCached, err := m.GetChannelUserIDs(ctx, "ch-ids")
	if err != nil {
		t.Fatalf("GetChannelUserIDs hit failed: %v", err)
	}

	sort.Strings(idsCached)
	assert.Equal(t, []string{testAliceID, testBobID, testCarolID}, idsCached)
	assert.Equal(t, int32(1), channelUsersCalls.Load())

	// Every returned member ID resolves locally via GetUser with zero HTTP calls.
	for _, uid := range idsCached {
		info := m.GetUser(ctx, uid)
		assert.Equal(t, uid, info.User)
	}

	assert.Equal(t, int32(0), singleUserCalls.Load())

	// GetUserIDs returns all cached user IDs (self + channel members).
	allIDs := m.GetUserIDs()
	sort.Strings(allIDs)
	assert.Equal(t, []string{testAliceID, testBobID, testCarolID, testMeID}, allIDs)
}

func newBenchMattermostWith500ChannelUsers(b *testing.B) (*Mattermost, func()) {
	b.Helper()

	const n = 500

	members := make([]testWireUser, n)
	for i := range n {
		id := fmt.Sprintf("u%025d", i)
		members[i] = testWireUser{
			ID:        id,
			Username:  fmt.Sprintf("user%03d", i),
			FirstName: "First",
			LastName:  "Last",
			Roles:     "system_user",
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v4/users" && r.URL.Query().Get("in_channel") == "ch-500" {
			var start int

			switch r.URL.Query().Get("page") {
			case "0":
				start = 0
			case "1":
				start = 200
			case "2":
				start = 400
			default:
				start = n
			}

			end := min(start+200, n)

			w.Header().Set("Content-Type", "application/json")

			encErr := json.NewEncoder(w).Encode(members[start:end])
			if encErr != nil {
				http.Error(w, encErr.Error(), http.StatusInternalServerError)
			}

			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))

	cfgPath := filepath.Join(b.TempDir(), "matterircd.toml")

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("bench", pflag.ContinueOnError))
	if err != nil {
		b.Fatal(err)
	}

	mc := matterclient.New("me", "pass", "mainteam", strings.TrimPrefix(srv.URL, "http://"), "")
	mc.Client = model.NewAPIv4Client(srv.URL)
	mc.User = &model.User{Id: testMeID, Username: "me"}
	mc.UpdateUser(mc.User)

	ctx := context.Background()

	_, err = mc.GetChannelUsers(ctx, "ch-500")
	if err != nil {
		srv.Close()
		b.Fatal(err)
	}

	m := &Mattermost{mc: mc, cfg: cfg}

	return m, srv.Close
}

func BenchmarkGetChannelUsersCached500(b *testing.B) {
	m, cleanup := newBenchMattermostWith500ChannelUsers(b)
	defer cleanup()

	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		users, err := m.GetChannelUsers(ctx, "ch-500")
		if err != nil || len(users) != 500 {
			b.Fatalf("unexpected result: len=%d err=%v", len(users), err)
		}
	}
}

func BenchmarkGetChannelUserIDsCached500(b *testing.B) {
	m, cleanup := newBenchMattermostWith500ChannelUsers(b)
	defer cleanup()

	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		ids, err := m.GetChannelUserIDs(ctx, "ch-500")
		if err != nil || len(ids) != 500 {
			b.Fatalf("unexpected result: len=%d err=%v", len(ids), err)
		}
	}
}

func BenchmarkGetUsersCached500(b *testing.B) {
	m, cleanup := newBenchMattermostWith500ChannelUsers(b)
	defer cleanup()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		users := m.GetUsers()
		if len(users) != 501 {
			b.Fatalf("unexpected len: %d", len(users))
		}
	}
}

func BenchmarkGetUserIDsCached500(b *testing.B) {
	m, cleanup := newBenchMattermostWith500ChannelUsers(b)
	defer cleanup()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		ids := m.GetUserIDs()
		if len(ids) != 501 {
			b.Fatalf("unexpected len: %d", len(ids))
		}
	}
}

func TestMyUserIDAndMainTeamIDConcurrent(t *testing.T) {
	nilBridge := &Mattermost{}
	assert.Empty(t, nilBridge.myUserID())
	assert.Empty(t, nilBridge.mainTeamID())
	assert.False(t, nilBridge.isOwnUserName("alice"))

	mc := &matterclient.Client{
		User: &model.User{Id: "u1", Username: "alice", Nickname: "ali"},
		Team: &matterclient.Team{ID: "t1"},
	}
	m := &Mattermost{mc: mc}

	assert.Equal(t, "u1", m.myUserID())
	assert.Equal(t, "t1", m.mainTeamID())
	assert.True(t, m.isOwnUserName("alice"))
	assert.True(t, m.isOwnUserName("ali"))
	assert.False(t, m.isOwnUserName("bob"))

	var wg sync.WaitGroup

	wg.Go(func() {
		for i := range 200 {
			mc.Lock()
			if i%2 == 0 {
				mc.User = &model.User{Id: "u2", Username: "alice", Nickname: "ali"}
				mc.Team = &matterclient.Team{ID: "t2"}
			} else {
				mc.User = nil
				mc.Team = nil
			}
			mc.Unlock()
		}
	})

	wg.Go(func() {
		for range 200 {
			_ = m.myUserID()
			_ = m.mainTeamID()
			_ = m.isOwnUserName("alice")
		}
	})

	wg.Wait()
}

func TestMatterclientClearedSelfTZAndChannelNameAndTeamConcurrent(t *testing.T) {
	dmName := testMeID + "__" + testPeerID

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api/v4/channels/ch-dm":
			_ = json.NewEncoder(w).Encode(&model.Channel{Id: "ch-dm", Name: dmName, Type: model.ChannelTypeDirect})
		case "/api/v4/users/me/teams/team-main/channels":
			_ = json.NewEncoder(w).Encode([]*model.Channel{{Id: "ch-dm", Name: dmName, Type: model.ChannelTypeDirect}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	mc := matterclient.New("me", "pass", "mainteam", strings.TrimPrefix(srv.URL, "http://"), "")
	mc.NoTLS = true
	mc.Client = model.NewAPIv4Client(srv.URL)
	mc.User = &model.User{
		Id:       testMeID,
		Username: "me",
		Timezone: model.StringMap{"useAutomaticTimezone": "false", "manualTimezone": "Australia/Sydney"},
	}
	mc.Team = &matterclient.Team{ID: "team-main", Team: &model.Team{Id: "team-main", Name: "mainteam"}}

	mc.UpdateUser(mc.User)
	mc.UpdateUser(&model.User{Id: testPeerID, Username: "peer", Nickname: "peer"})

	// Initial self timezone resolves from login user, then clearing cached Timezone returns "".
	assert.Equal(t, "Australia/Sydney", mc.GetSelfTimezone())

	mc.UpdateUser(&model.User{
		Id:       testMeID,
		Username: "me",
		Timezone: model.StringMap{"useAutomaticTimezone": "false", "manualTimezone": ""},
	})
	assert.Empty(t, mc.GetSelfTimezone())

	ctx := t.Context()
	if ch := mc.GetChannel(ctx, "ch-dm"); ch == nil {
		t.Fatal("failed to warm ch-dm cache")
	}

	// Concurrent GetChannelNameAndTeam and UpdateChannels must be race-free on DM channels.
	var wg sync.WaitGroup

	wg.Go(func() {
		for range 50 {
			_ = mc.UpdateChannels(ctx)
		}
	})

	wg.Go(func() {
		for range 100 {
			name, teamID, found := mc.GetChannelNameAndTeam(ctx, "ch-dm")
			assert.True(t, found)
			assert.Equal(t, dmName, name)
			assert.Empty(t, teamID)
		}
	})

	wg.Wait()
}

func TestMatterclientWsUserUpdatedClearsStaleProps(t *testing.T) {
	pushCh := make(chan string, 4)
	upgrader := websocket.Upgrader{
		CheckOrigin: func(*http.Request) bool { return true },
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		for {
			select {
			case payload := <-pushCh:
				writeErr := conn.WriteMessage(websocket.TextMessage, []byte(payload))
				if writeErr != nil {
					return
				}
			case <-r.Context().Done():
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	wsClient, err := model.NewWebSocketClient4("ws"+strings.TrimPrefix(srv.URL, "http"), "test-token")
	if err != nil {
		t.Fatalf("NewWebSocketClient4 failed: %v", err)
	}

	wsClient.Listen()

	mc := matterclient.New("me", "pass", "mainteam", strings.TrimPrefix(srv.URL, "http://"), "")
	mc.NoTLS = true
	mc.Client = model.NewAPIv4Client(srv.URL)
	mc.WsClient = wsClient
	mc.WsConnected = true
	mc.User = &model.User{Id: testMeID, Username: "me"}
	mc.UpdateUser(&model.User{
		Id:       testAliceID,
		Username: "alice",
		UpdateAt: 1000,
		Props:    model.StringMap{"customStatus": `{"emoji":"coffee","text":"Break"}`},
	})

	cs, _, hasCS := mc.GetUserRawCustomStatus(testAliceID)
	assert.True(t, hasCS)
	assert.Equal(t, "Break", cs.Text)

	wsCtx, wsCancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		mc.WsReceiver(wsCtx)
	}()

	t.Cleanup(func() {
		wsCancel()

		_ = wsClient.Conn.Close()
		wsClient.Close()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	})

	// Omitted "props" on user_updated must clear stale cached Props.
	pushCh <- `{"event":"user_updated","data":{"user":{"id":"` + testAliceID + `","username":"alice","update_at":2000}},"broadcast":{},"seq":1}`

	select {
	case <-mc.MessageChan:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first user_updated event")
	}

	_, _, hasCS = mc.GetUserRawCustomStatus(testAliceID)
	assert.False(t, hasCS)

	// Re-seed Props and verify explicit "props": null clears them as well.
	mc.UpdateUser(&model.User{
		Id:       testAliceID,
		Username: "alice",
		UpdateAt: 2500,
		Props:    model.StringMap{"customStatus": `{"emoji":"palm_tree","text":"OOO"}`},
	})

	cs, _, hasCS = mc.GetUserRawCustomStatus(testAliceID)
	assert.True(t, hasCS)
	assert.Equal(t, "OOO", cs.Text)

	pushCh <- `{"event":"user_updated","data":{"user":{"id":"` + testAliceID + `","username":"alice","update_at":3000,"props":null}},"broadcast":{},"seq":2}`

	select {
	case <-mc.MessageChan:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second user_updated event")
	}

	_, _, hasCS = mc.GetUserRawCustomStatus(testAliceID)
	assert.False(t, hasCS)
}

func TestHandleStatusChangeEventIgnoresEmptyStatus(t *testing.T) {
	m := &Mattermost{
		eventChan: make(chan *bridge.Event, 4),
		done:      make(chan struct{}),
	}

	emptyStatus := model.NewWebSocketEvent(model.WebsocketEventStatusChange, "", "", testAliceID, nil, "")
	emptyStatus.Add("user_id", testAliceID)
	emptyStatus.Add("status", "")
	m.handleStatusChangeEvent(emptyStatus)

	assert.Empty(t, m.eventChan)

	validStatus := model.NewWebSocketEvent(model.WebsocketEventStatusChange, "", "", testAliceID, nil, "")
	validStatus.Add("user_id", testAliceID)
	validStatus.Add("status", "away")
	m.handleStatusChangeEvent(validStatus)

	assert.Len(t, m.eventChan, 1)
}

func TestHandleWsActionPostTraceLevelConcurrentPropsAccess(t *testing.T) {
	m, cleanup := newBenchMattermostWithCache(t)
	defer cleanup()

	l := logrus.New()
	l.SetOutput(io.Discard)
	l.SetLevel(logrus.TraceLevel)
	entry := logrus.NewEntry(l)

	post := &model.Post{
		Id:        "trace-post-1",
		ChannelId: "ch-main",
		UserId:    testAliceID,
		CreateAt:  1700000000000,
		Message:   "hello trace",
		Props:     model.StringInterface{"k": "v"},
	}

	ev := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-main", "ch-main", "", nil, "")
	ev.Add("channel_type", "O")

	var wg sync.WaitGroup

	wg.Go(func() {
		for range 100 {
			_ = post.GetProps()
			_ = post.Attachments()
		}
	})

	wg.Go(func() {
		for range 100 {
			m.handleWsActionPost(context.Background(), ev, post, nil, entry)

			select {
			case <-m.eventChan:
			default:
			}
		}
	})

	wg.Wait()
}

func newTestAuthFailureServer(t *testing.T, statusCode int, loginHits *atomic.Int32) *httptest.Server {
	t.Helper()

	upgrader := websocket.Upgrader{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v4/websocket" {
			conn, upErr := upgrader.Upgrade(w, r, nil)
			if upErr != nil {
				return
			}
			defer conn.Close()

			for {
				_, _, readErr := conn.ReadMessage()
				if readErr != nil {
					return
				}
			}
		}

		if r.URL.Path == "/api/v4/users/me" {
			loginHits.Add(1)
			w.WriteHeader(statusCode)
			_, _ = w.Write([]byte(`{"id":"api.context.session_expired.app_error","message":"Invalid or expired session","status_code":401}`))

			return
		}

		w.Header().Set("X-Version-Id", "9.0.0.0")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"OK"}`))
	}))
	t.Cleanup(srv.Close)

	return srv
}

func TestMatterclientReconnectAuthFailureWrapsErrAuthExpired(t *testing.T) {
	for _, statusCode := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(statusCode), func(t *testing.T) {
			var loginHits atomic.Int32

			srv := newTestAuthFailureServer(t, statusCode, &loginHits)

			wsClient, err := model.NewWebSocketClient4("ws"+strings.TrimPrefix(srv.URL, "http"), "test-token")
			if err != nil {
				t.Fatalf("NewWebSocketClient4 failed: %v", err)
			}

			wsClient.Listen()

			mc := matterclient.New("me", "token=revoked-pat", "mainteam", strings.TrimPrefix(srv.URL, "http://"), "")
			mc.NoTLS = true
			mc.Ctx = t.Context()
			mc.Client = model.NewAPIv4Client(srv.URL)
			// Non-nil WsClient signals a reconnect (!firstConnection).
			mc.WsClient = wsClient

			authExpiredCh := make(chan error, 1)
			mc.OnWsDisconnect = func(err error) {
				if errors.Is(err, matterclient.ErrAuthExpired) {
					select {
					case authExpiredCh <- err:
					default:
					}
				}
			}

			done := make(chan struct{})

			go func() {
				defer close(done)

				mc.Reconnect(t.Context())
			}()

			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("Reconnect did not stop on auth failure")
			}

			select {
			case err = <-authExpiredCh:
				if !errors.Is(err, matterclient.ErrAuthExpired) {
					t.Fatalf("expected ErrAuthExpired from OnWsDisconnect, got %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("expected OnWsDisconnect to receive ErrAuthExpired")
			}

			assert.Equal(t, int32(1), loginHits.Load())

			// Subsequent reconnect Login on the expired client must stay failed without hitting the server.
			err = mc.Login(t.Context())
			if !errors.Is(err, matterclient.ErrAuthExpired) {
				t.Fatalf("expected ErrAuthExpired from subsequent reconnect Login, got %v", err)
			}

			assert.Equal(t, int32(1), loginHits.Load())
		})
	}
}

func TestMattermostGetPostsPaginationOver200AndConcurrentUserCache(t *testing.T) {
	const (
		chID       = "ch-paginated"
		totalPosts = 250
	)

	var perPages []string

	var mu sync.Mutex

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v4/channels/"+chID+"/posts" {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		q := r.URL.Query()
		page, _ := strconv.Atoi(q.Get("page"))
		perPage, _ := strconv.Atoi(q.Get("per_page"))

		mu.Lock()

		perPages = append(perPages, q.Get("per_page"))
		mu.Unlock()

		start := page * perPage
		end := min(start+perPage, totalPosts)

		pl := &model.PostList{
			Order: make([]string, 0, max(0, end-start)),
			Posts: make(map[string]*model.Post, max(0, end-start)),
		}

		for i := start; i < end; i++ {
			id := fmt.Sprintf("p-%03d", i)
			pl.Order = append(pl.Order, id)
			pl.Posts[id] = &model.Post{
				Id:        id,
				ChannelId: chID,
				CreateAt:  int64(10000 - i),
				Message:   "msg " + id,
			}
		}

		w.Header().Set("Content-Type", "application/json")

		err := json.NewEncoder(w).Encode(pl)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	m, _ := newConnectedMattermost(t, handler)
	pl := m.mc.GetPosts(t.Context(), chID, totalPosts)

	if pl == nil {
		t.Fatal("expected non-nil PostList")
	}

	assert.Len(t, pl.Order, totalPosts)
	assert.Len(t, pl.Posts, totalPosts)

	mu.Lock()
	assert.Equal(t, []string{"200", "200"}, perPages)
	mu.Unlock()

	// Concurrent GetUsers and UpdateUser must remain race-free and copy-on-write.
	initial := &model.User{Id: testAliceID, Username: "alice", Nickname: "old"}
	m.mc.UpdateUser(initial)
	snapBefore := m.mc.GetUsers()[testAliceID]

	var wg sync.WaitGroup

	wg.Go(func() {
		for i := range 100 {
			m.mc.UpdateUser(&model.User{
				Id:       testAliceID,
				Username: "alice",
				Nickname: fmt.Sprintf("nick-%d", i),
			})
		}
	})

	wg.Go(func() {
		for range 100 {
			users := m.mc.GetUsers()
			if u := users[testAliceID]; u != nil {
				_ = u.Nickname
			}
		}
	})

	wg.Wait()

	// Original snapshot pointer must not have been mutated in place.
	assert.Equal(t, "old", snapBefore.Nickname)
}

func checkTestBearerAuth(w http.ResponseWriter, r *http.Request, expectedToken *atomic.Pointer[string]) bool {
	want := ""
	if p := expectedToken.Load(); p != nil {
		want = model.HeaderBearer + " " + *p
	}

	if r.Header.Get(model.HeaderAuth) != want {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"id":"api.context.session_expired.app_error","status_code":401}`))

		return false
	}

	return true
}

func newTestMatterclientReconnectServer(t *testing.T, expectedToken *atomic.Pointer[string], logoutAuthSeen, logoutCookieSeen *atomic.Int32) *httptest.Server {
	t.Helper()

	upgrader := websocket.Upgrader{}
	loginCount := atomic.Int32{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Version-Id", "9.0.0.0")
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api/v4/websocket":
			conn, upErr := upgrader.Upgrade(w, r, nil)
			if upErr != nil {
				return
			}
			defer conn.Close()

			for {
				_, _, readErr := conn.ReadMessage()
				if readErr != nil {
					return
				}
			}
		case "/api/v4/users/logout":
			if r.Header.Get(model.HeaderAuth) != "" {
				logoutAuthSeen.Add(1)
			}

			_, cookieErr := r.Cookie(model.SessionCookieToken)
			if cookieErr == nil {
				logoutCookieSeen.Add(1)
			}

			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"OK"}`))
		case "/api/v4/users/login":
			n := loginCount.Add(1)
			tok := fmt.Sprintf("tok-%d", n)
			expectedToken.Store(&tok)
			w.Header().Set(model.HeaderToken, tok)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"u1","username":"alice"}`))
		case "/api/v4/users/me":
			if !checkTestBearerAuth(w, r, expectedToken) {
				return
			}

			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"u1","username":"alice"}`))
		case "/api/v4/users/u1/teams":
			if !checkTestBearerAuth(w, r, expectedToken) {
				return
			}

			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[{"id":"t1","name":"mainteam","display_name":"Main"}]`))
		case "/api/v4/users/u1/teams/t1/channels", "/api/v4/teams/t1/channels":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(srv.Close)

	return srv
}

func TestMatterclientReconnectPreservesAuthAndUnauthenticatedServerAlive(t *testing.T) {
	t.Run("password full reconnect keeps m.Client authenticated after serverAlive", func(t *testing.T) {
		var (
			expectedToken    atomic.Pointer[string]
			logoutAuthSeen   atomic.Int32
			logoutCookieSeen atomic.Int32
		)

		srv := newTestMatterclientReconnectServer(t, &expectedToken, &logoutAuthSeen, &logoutCookieSeen)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		mc := matterclient.New("alice", "secret", "mainteam", strings.TrimPrefix(srv.URL, "http://"), "")
		mc.NoTLS = true
		mc.Ctx = ctx
		mc.LazyPublicChannels = true
		mc.AsyncUserPrefetch = true

		err := mc.Login(ctx)
		if err != nil {
			t.Fatalf("initial Login failed: %v", err)
		}

		// Simulate a full reconnect: mc.Client and mc.WsClient are already non-nil.
		err = mc.Login(ctx)
		if err != nil {
			t.Fatalf("reconnect Login failed: %v", err)
		}

		assert.Equal(t, int32(0), logoutAuthSeen.Load())
		assert.Equal(t, int32(0), logoutCookieSeen.Load())

		gotTok := expectedToken.Load()
		if gotTok == nil || *gotTok != "tok-2" {
			t.Fatalf("expected reconnect to issue tok-2, got %v", gotTok)
		}

		_ = mc.Logout(context.Background())
	})

	t.Run("MMAUTHTOKEN reconnect never sends auth or cookie to serverAlive logout probe", func(t *testing.T) {
		var (
			expectedToken    atomic.Pointer[string]
			logoutAuthSeen   atomic.Int32
			logoutCookieSeen atomic.Int32
		)

		cookieTok := "browser-session-tok"
		expectedToken.Store(&cookieTok)

		srv := newTestMatterclientReconnectServer(t, &expectedToken, &logoutAuthSeen, &logoutCookieSeen)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		mc := matterclient.New("alice", "MMAUTHTOKEN="+cookieTok, "mainteam", strings.TrimPrefix(srv.URL, "http://"), "")
		mc.NoTLS = true
		mc.Ctx = ctx
		mc.LazyPublicChannels = true
		mc.AsyncUserPrefetch = true

		err := mc.Login(ctx)
		if err != nil {
			t.Fatalf("initial MMAUTHTOKEN Login failed: %v", err)
		}

		err = mc.Login(ctx)
		if err != nil {
			t.Fatalf("reconnect MMAUTHTOKEN Login failed: %v", err)
		}

		assert.Equal(t, int32(0), logoutAuthSeen.Load())
		assert.Equal(t, int32(0), logoutCookieSeen.Load())

		_ = mc.Logout(context.Background())
	})
}
