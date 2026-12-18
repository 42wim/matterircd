package mattermost

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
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
