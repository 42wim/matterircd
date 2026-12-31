package matrix

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/matrixclient"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func TestEscapeNickPartFastAndUnicodeSep(t *testing.T) {
	assert.Equal(t, "alice.smith", escapeNickPart("alice.smith", "[]"))
	assert.Equal(t, "alice^2bbot^5b1^5d", escapeNickPart("alice+bot[1]", "[]"))
	assert.Equal(t, "a^5eb^7ec", escapeNickPart("a^b~c", "/"))
	assert.Equal(t, "alice^2fbob", escapeNickPart("alice/bob", "/"))
	// Non-ASCII separator uses rune fallback path.
	assert.Equal(t, "alice^b7bob", escapeNickPart("alice·bob", "·"))
	assert.Equal(t, "alice", escapeNickPart("alice", "·"))
}

func TestResolveOutboundMentionsRequiresSepSuffix(t *testing.T) {
	nc, _ := lru.New[string, id.UserID](nickCacheSize)
	m := &Matrix{
		nickSep:   "[]",
		nickCache: nc,
	}
	m.cacheNick("alice[matrix.org]", id.UserID("@alice:matrix.org"))

	// Missing closing ']' is skipped without scanning.
	assert.Equal(t, "check arr[0 and foo[bar", m.resolveOutboundMentions("check arr[0 and foo[bar"))
	// Complete prefix+suffix resolves from nickCache.
	assert.Equal(t, "hi @alice:matrix.org!", m.resolveOutboundMentions("hi alice[matrix.org]!"))
}

func TestAssignRoomNamesPopulatesReverseMap(t *testing.T) {
	m := &Matrix{}

	rooms := []matrixclient.RoomInfo{
		{ID: id.RoomID("!a:example.org"), Name: "#general"},
		{ID: id.RoomID("!b:example.org"), Name: "#ops"},
	}

	names := m.assignRoomNames(rooms)
	assert.Equal(t, "general", names[id.RoomID("!a:example.org")])
	assert.Equal(t, "ops", names[id.RoomID("!b:example.org")])

	m.roomNamesMu.Lock()
	assert.Equal(t, id.RoomID("!a:example.org"), m.roomIDByName["general"])
	assert.Equal(t, id.RoomID("!b:example.org"), m.roomIDByName["ops"])
	m.roomNamesMu.Unlock()

	// Removing a room removes it from roomIDByName as well.
	_ = m.assignRoomNames(rooms[:1])

	m.roomNamesMu.Lock()
	assert.Equal(t, id.RoomID("!a:example.org"), m.roomIDByName["general"])
	_, stillOps := m.roomIDByName["ops"]
	assert.False(t, stillOps)
	m.roomNamesMu.Unlock()
}

func BenchmarkEscapeNickPartClean(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = escapeNickPart("alice.smith", "[]")
	}
}

func BenchmarkEscapeNickPartEscaped(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = escapeNickPart("alice+bot[1]", "[]")
	}
}

func BenchmarkResolveOutboundMentionsCodeSnippet(b *testing.B) {
	nc, _ := lru.New[string, id.UserID](nickCacheSize)
	m := &Matrix{
		nickSep:   "[]",
		nickCache: nc,
	}

	line := "check arr[0 and foo[bar without closing bracket in this message"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = m.resolveOutboundMentions(line)
	}
}

type readyNotifyHandler struct {
	readyCh chan struct{}
	once    sync.Once
}

func (h *readyNotifyHandler) Ready() {
	h.once.Do(func() {
		close(h.readyCh)
	})
}

func (h *readyNotifyHandler) OnMessage(*matrixclient.Message)   {}
func (h *readyNotifyHandler) OnReaction(*matrixclient.Reaction) {}

func TestStatusUserCachesProfileTZNotFoundAndDeduplicatesConcurrent(t *testing.T) {
	var (
		aliceTZCalls atomic.Int32
		bobTZCalls   atomic.Int32
		carolTZCalls atomic.Int32
	)

	bobGate := make(chan struct{})
	bobEntered := make(chan struct{}, 4)
	carolGate := make(chan struct{})
	carolEntered := make(chan struct{}, 2)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/_matrix/client/v3/account/whoami":
			_, _ = w.Write([]byte(`{"user_id":"@alice:example.org","device_id":"DEV1"}`))
		case "/_matrix/client/v3/presence/@alice:example.org/status":
			_, _ = w.Write([]byte(`{"presence":"unavailable"}`))
		case "/_matrix/client/v3/profile/@alice:example.org/m.tz":
			aliceTZCalls.Add(1)
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errcode":"M_NOT_FOUND","error":"Profile field not found"}`))
		case "/_matrix/client/v3/profile/@bob:example.org/m.tz":
			bobTZCalls.Add(1)

			bobEntered <- struct{}{}

			<-bobGate

			_, _ = w.Write([]byte(`{"m.tz":"UTC"}`))
		case "/_matrix/client/v3/profile/@carol:example.org/m.tz":
			call := carolTZCalls.Add(1)
			if call == 1 {
				carolEntered <- struct{}{}

				select {
				case <-r.Context().Done():
					return
				case <-carolGate:
				}
			}

			_, _ = w.Write([]byte(`{"m.tz":"UTC"}`))
		case "/_matrix/client/v3/sync":
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	mc, err := matrixclient.New(ctx, matrixclient.Credentials{
		Server: srv.URL,
		Token:  "test-token",
	}, nil)
	if err != nil {
		t.Fatalf("matrixclient.New failed: %v", err)
	}

	defer mc.Logout()

	userInfoCache, _ := lru.New[id.UserID, cachedUser](16)
	resolveCache, _ := lru.New[string, id.UserID](16)
	m := &Matrix{
		mc:               mc,
		cfg:              loadTestConfig(t, ""),
		ctx:              ctx,
		userInfoCache:    userInfoCache,
		userResolveCache: resolveCache,
	}

	me := m.GetMe()

	// Back-to-back StatusUser calls before initial /sync (c.users empty) must
	// cache the 404 m.tz lookup instead of firing a duplicate HTTP request.
	status1, err := m.StatusUser(t.Context(), me.User)
	if err != nil {
		t.Fatalf("first StatusUser failed: %v", err)
	}

	status2, err := m.StatusUser(t.Context(), me.User)
	if err != nil {
		t.Fatalf("second StatusUser failed: %v", err)
	}

	assert.Equal(t, matrixclient.StatusAway, status1)
	assert.Equal(t, matrixclient.StatusAway, status2)
	assert.Equal(t, int32(1), aliceTZCalls.Load())

	// Concurrent callers for the same uncached user share a single in-flight fetch.
	assertConcurrentTZDedup(t, mc, "@bob:example.org", bobEntered, bobGate, &bobTZCalls)

	// A caller-canceled request must not poison the cache for subsequent callers.
	assertCanceledTZDoesNotPoisonCache(t, mc, "@carol:example.org", carolEntered, carolGate, &carolTZCalls)
}

func assertConcurrentTZDedup(t *testing.T, mc *matrixclient.Client, userID id.UserID, entered <-chan struct{}, gate chan struct{}, calls *atomic.Int32) {
	t.Helper()

	const workers = 4

	results := make([]string, workers)

	var wg sync.WaitGroup

	for i := range workers {
		wg.Go(func() {
			results[i] = mc.GetUserLocalTime(t.Context(), userID)
		})
	}

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s m.tz request", userID)
	}

	close(gate)
	wg.Wait()

	assert.Equal(t, int32(1), calls.Load())

	for i, got := range results {
		assert.NotEmpty(t, got, "worker %d should receive formatted local time", i)
	}
}

func assertCanceledTZDoesNotPoisonCache(t *testing.T, mc *matrixclient.Client, userID id.UserID, entered <-chan struct{}, gate chan struct{}, calls *atomic.Int32) {
	t.Helper()

	cancelCtx, cancelCall := context.WithCancel(t.Context())
	doneCancel := make(chan string, 1)

	go func() {
		doneCancel <- mc.GetUserLocalTime(cancelCtx, userID)
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s m.tz request", userID)
	}

	cancelCall()

	assert.Empty(t, <-doneCancel)
	close(gate)

	assert.NotEmpty(t, mc.GetUserLocalTime(t.Context(), userID))
	assert.Equal(t, int32(2), calls.Load())
}

func TestGetSyncReplayEventsSkipsEmptyInitialBackfill(t *testing.T) {
	const since int64 = 2000

	var (
		mu             sync.Mutex
		messagesCalled = make(map[string]int)
		syncCount      atomic.Int32
	)

	syncPayload := map[string]any{
		"next_batch": "s1",
		"rooms": map[string]any{
			"join": map[string]any{
				"!quiet-msg:example.org": map[string]any{
					"timeline": map[string]any{
						"limited":    true,
						"prev_batch": "pb1",
						"events": []map[string]any{
							{
								"type":             "m.room.message",
								"event_id":         "$old1",
								"sender":           "@bob:example.org",
								"origin_server_ts": 1000,
								"content":          map[string]any{"msgtype": "m.text", "body": "old"},
							},
						},
					},
				},
				"!quiet-unbounded:example.org": map[string]any{
					"timeline": map[string]any{
						"limited": false,
						"events":  []map[string]any{},
					},
				},
				"!quiet-nonmsg-old:example.org": map[string]any{
					"timeline": map[string]any{
						"limited":    true,
						"prev_batch": "pb3",
						"events": []map[string]any{
							{
								"type":             "m.room.member",
								"event_id":         "$mem1",
								"sender":           "@bob:example.org",
								"state_key":        "@bob:example.org",
								"origin_server_ts": 1500,
								"content":          map[string]any{"membership": "join"},
							},
						},
					},
				},
				"!active-msg:example.org": map[string]any{
					"timeline": map[string]any{
						"limited": false,
						"events": []map[string]any{
							{
								"type":             "m.room.message",
								"event_id":         "$new1",
								"sender":           "@bob:example.org",
								"origin_server_ts": 3000,
								"content":          map[string]any{"msgtype": "m.text", "body": "fresh"},
							},
						},
					},
				},
				"!limited-nonmsg-new:example.org": map[string]any{
					"timeline": map[string]any{
						"limited":    true,
						"prev_batch": "pb5",
						"events": []map[string]any{
							{
								"type":             "m.room.member",
								"event_id":         "$mem2",
								"sender":           "@bob:example.org",
								"state_key":        "@bob:example.org",
								"origin_server_ts": 3000,
								"content":          map[string]any{"membership": "join"},
							},
						},
					},
				},
				"!limited-empty:example.org": map[string]any{
					"timeline": map[string]any{
						"limited":    true,
						"prev_batch": "pb6",
						"events":     []map[string]any{},
					},
				},
			},
		},
	}

	syncJSON, err := json.Marshal(syncPayload)
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.URL.Path == "/_matrix/client/v3/account/whoami":
			_, _ = w.Write([]byte(`{"user_id":"@alice:example.org","device_id":"DEV1"}`))
		case strings.HasPrefix(r.URL.Path, "/_matrix/client/v3/user/") && strings.HasSuffix(r.URL.Path, "/filter"):
			_, _ = w.Write([]byte(`{"filter_id":"f1"}`))
		case r.URL.Path == "/_matrix/client/v3/sync":
			if syncCount.Add(1) == 1 {
				_, _ = w.Write(syncJSON)

				return
			}

			<-r.Context().Done()
		case strings.HasPrefix(r.URL.Path, "/_matrix/client/v3/rooms/") && strings.HasSuffix(r.URL.Path, "/messages"):
			roomID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/_matrix/client/v3/rooms/"), "/messages")

			mu.Lock()
			messagesCalled[roomID]++
			mu.Unlock()

			if roomID == "!active-msg:example.org" {
				_, _ = w.Write([]byte(`{"chunk":[{"type":"m.room.message","event_id":"$new1","sender":"@bob:example.org","origin_server_ts":3000,"content":{"msgtype":"m.text","body":"fresh"}}]}`))

				return
			}

			_, _ = w.Write([]byte(`{"chunk":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	h := &readyNotifyHandler{readyCh: make(chan struct{})}

	mc, err := matrixclient.New(ctx, matrixclient.Credentials{
		Server: srv.URL,
		Token:  "test-token",
	}, h)
	if err != nil {
		t.Fatalf("matrixclient.New failed: %v", err)
	}

	defer mc.Logout()

	select {
	case <-h.readyCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial sync Ready")
	}

	userInfoCache, _ := lru.New[id.UserID, cachedUser](16)
	resolveCache, _ := lru.New[string, id.UserID](16)
	msgRoomCache, _ := lru.New[id.EventID, id.RoomID](16)
	msgTextCache, _ := lru.New[id.EventID, string](16)
	msgParentCache, _ := lru.New[id.EventID, string](16)
	nickCache, _ := lru.New[string, id.UserID](16)
	m := &Matrix{
		mc:               mc,
		cfg:              loadTestConfig(t, ""),
		ctx:              ctx,
		userInfoCache:    userInfoCache,
		userResolveCache: resolveCache,
		msgRoomCache:     msgRoomCache,
		msgTextCache:     msgTextCache,
		msgParentCache:   msgParentCache,
		nickCache:        nickCache,
	}

	// Rooms proven empty since cutoff skip /messages and return a non-nil empty slice.
	for _, skippedRoom := range []string{
		"!quiet-msg:example.org",
		"!quiet-unbounded:example.org",
		"!quiet-nonmsg-old:example.org",
	} {
		evs := m.GetSyncReplayEvents(t.Context(), skippedRoom, since, false)
		assert.NotNil(t, evs, "skipped room %s must return non-nil slice", skippedRoom)
		assert.Empty(t, evs)
	}

	// Room with a newer message must fetch /messages and return the event.
	activeEvs := m.GetSyncReplayEvents(t.Context(), "!active-msg:example.org", since, false)
	assert.Len(t, activeEvs, 1)

	// Truncated rooms without proving all older messages are <= since must still fetch.
	for _, conservativeRoom := range []string{
		"!limited-nonmsg-new:example.org",
		"!limited-empty:example.org",
	} {
		evs := m.GetSyncReplayEvents(t.Context(), conservativeRoom, since, false)
		assert.NotNil(t, evs)
		assert.Empty(t, evs)
	}

	// Invalid/unknown inputs never falsely skip.
	assert.False(t, mc.InitialSyncHasNoMessagesSince("!quiet-msg:example.org", 0))
	assert.False(t, mc.InitialSyncHasNoMessagesSince("!unknown:example.org", since))

	mu.Lock()
	assert.Equal(t, 0, messagesCalled["!quiet-msg:example.org"])
	assert.Equal(t, 0, messagesCalled["!quiet-unbounded:example.org"])
	assert.Equal(t, 0, messagesCalled["!quiet-nonmsg-old:example.org"])
	assert.Equal(t, 1, messagesCalled["!active-msg:example.org"])
	assert.Equal(t, 1, messagesCalled["!limited-nonmsg-new:example.org"])
	assert.Equal(t, 1, messagesCalled["!limited-empty:example.org"])
	mu.Unlock()

	// Explicit manual GetReplayEvents must still query /messages (not use initial-sync skip).
	_ = m.GetReplayEvents(t.Context(), "!quiet-msg:example.org", since)

	mu.Lock()
	assert.Equal(t, 1, messagesCalled["!quiet-msg:example.org"])
	mu.Unlock()
}

func TestCachedChannelIDByNameDetectsRoomRename(t *testing.T) {
	const roomID = id.RoomID("!renamed:example.org")

	var (
		syncCount atomic.Int32
		h         readyNotifyHandler
	)

	h.readyCh = make(chan struct{})

	allowRename := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.URL.Path == "/_matrix/client/v3/account/whoami":
			_, _ = w.Write([]byte(`{"user_id":"@alice:example.org","device_id":"DEV1"}`))
		case strings.HasPrefix(r.URL.Path, "/_matrix/client/v3/user/") && strings.HasSuffix(r.URL.Path, "/filter"):
			_, _ = w.Write([]byte(`{"filter_id":"f1"}`))
		case r.URL.Path == "/_matrix/client/v3/sync":
			switch syncCount.Add(1) {
			case 1:
				_, _ = w.Write([]byte(`{
					"next_batch":"s1",
					"rooms":{"join":{"!renamed:example.org":{"state":{"events":[{"type":"m.room.name","state_key":"","sender":"@alice:example.org","origin_server_ts":1000,"content":{"name":"general"}}]},"timeline":{"events":[]}}}}
				}`))
			case 2:
				select {
				case <-allowRename:
				case <-r.Context().Done():
					return
				}

				_, _ = w.Write([]byte(`{
					"next_batch":"s2",
					"rooms":{"join":{"!renamed:example.org":{"state":{"events":[{"type":"m.room.name","state_key":"","sender":"@alice:example.org","origin_server_ts":2000,"content":{"name":"random"}}]},"timeline":{"events":[]}}}}
				}`))
			default:
				<-r.Context().Done()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	mc, err := matrixclient.New(ctx, matrixclient.Credentials{
		Server: srv.URL,
		Token:  "test-token",
	}, &h)
	if err != nil {
		t.Fatalf("matrixclient.New failed: %v", err)
	}

	defer mc.Logout()

	select {
	case <-h.readyCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial sync Ready")
	}

	m := &Matrix{mc: mc}

	rooms := []matrixclient.RoomInfo{{ID: roomID, Name: "#general"}}
	_ = m.assignRoomNames(rooms)

	assert.Equal(t, roomID.String(), m.cachedChannelIDByName("general", true))

	close(allowRename)

	assert.Eventually(t, func() bool {
		room, ok := mc.Room(roomID)
		return ok && strings.TrimPrefix(room.Name, "#") == "random"
	}, 2*time.Second, 10*time.Millisecond)

	// Stale cached entry must miss once room.Name diverges from rn.base.
	assert.Empty(t, m.cachedChannelIDByName("general", true))
}

func TestGetUserLocalTimeTransientErrorNotNegativeCached(t *testing.T) {
	var tzCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/_matrix/client/v3/account/whoami":
			_, _ = w.Write([]byte(`{"user_id":"@alice:example.org","device_id":"DEV1"}`))
		case "/_matrix/client/v3/profile/@dave:example.org/m.tz":
			if tzCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN","error":"temporary error"}`))

				return
			}

			_, _ = w.Write([]byte(`{"m.tz":"UTC"}`))
		case "/_matrix/client/v3/sync":
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	mc, err := matrixclient.New(ctx, matrixclient.Credentials{
		Server: srv.URL,
		Token:  "test-token",
	}, nil)
	if err != nil {
		t.Fatalf("matrixclient.New failed: %v", err)
	}

	defer mc.Logout()

	// Transient 500 must not poison tzCache; the next lookup must retry and succeed.
	assert.Empty(t, mc.GetUserLocalTime(t.Context(), "@dave:example.org"))
	assert.NotEmpty(t, mc.GetUserLocalTime(t.Context(), "@dave:example.org"))
	assert.Equal(t, int32(2), tzCalls.Load())

	// Subsequent call hits the positive cache without another HTTP request.
	assert.NotEmpty(t, mc.GetUserLocalTime(t.Context(), "@dave:example.org"))
	assert.Equal(t, int32(2), tzCalls.Load())
}

func TestMatrixGetChannelUserIDsAndSlimCachedUser(t *testing.T) {
	var _ bridge.ChannelUserIDsGetter = (*Matrix)(nil)

	assert.Less(t, unsafe.Sizeof(cachedUser{}), unsafe.Sizeof(bridge.UserInfo{})/2,
		"cachedUser should stay compact rather than embedding full bridge.UserInfo")

	const roomID = id.RoomID("!room:example.org")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/_matrix/client/v3/account/whoami":
			_, _ = w.Write([]byte(`{"user_id":"@me:example.org","device_id":"DEV1"}`))
		case "/_matrix/client/v3/rooms/!room:example.org/joined_members":
			_, _ = w.Write([]byte(`{"joined":{"@me:example.org":{"display_name":"Me"},"@alice:example.org":{"display_name":"Alice"}}}`))
		case "/_matrix/client/v3/sync":
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	mc, err := matrixclient.New(ctx, matrixclient.Credentials{
		Server: srv.URL,
		Token:  "test-token",
	}, nil)
	if err != nil {
		t.Fatalf("matrixclient.New failed: %v", err)
	}

	defer mc.Logout()

	userInfoCache, _ := lru.New[id.UserID, cachedUser](16)
	resolveCache, _ := lru.New[string, id.UserID](16)
	nickCache, _ := lru.New[string, id.UserID](16)

	m := &Matrix{
		mc:               mc,
		cfg:              loadTestConfig(t, ""),
		ctx:              ctx,
		nickSep:          "[]",
		userInfoCache:    userInfoCache,
		userResolveCache: resolveCache,
		nickCache:        nickCache,
	}

	// Populate cache for @me and verify MentionKeys survive cache hits.
	meFirst := m.createUser("@me:example.org")
	meSecond := m.createUser("@me:example.org")

	assert.NotNil(t, meFirst)
	assert.Equal(t, meFirst, meSecond)
	assert.Equal(t, []string{"me", "me@example.org", "@me:example.org"}, meSecond.MentionKeys)

	// GetChannelUserIDs returns IRC idents without populating userInfoCache for uncached users,
	// and seeds userResolveCache so GetUser(ctx, ident) resolves them directly.
	ids, err := m.GetChannelUserIDs(t.Context(), string(roomID))
	if err != nil {
		t.Fatalf("GetChannelUserIDs failed: %v", err)
	}

	assert.ElementsMatch(t, []string{"~me/example.org", "~alice/example.org"}, ids)
	assert.False(t, m.userInfoCache.Contains("@alice:example.org"))

	alice := m.GetUser(t.Context(), "~alice/example.org")
	if assert.NotNil(t, alice) {
		assert.Equal(t, "~alice/example.org", alice.User)
		assert.Equal(t, "alice", alice.Nick)
	}

	// GetChannelUserIDs and cachedUserIdent tolerate a nil userInfoCache safely.
	mNilCache := &Matrix{mc: mc, cfg: m.cfg, ctx: ctx, nickSep: "[]"}

	nilCacheIDs, err := mNilCache.GetChannelUserIDs(t.Context(), string(roomID))
	if err != nil {
		t.Fatalf("GetChannelUserIDs with nil userInfoCache failed: %v", err)
	}

	assert.ElementsMatch(t, []string{"~me/example.org", "~alice/example.org"}, nilCacheIDs)
	assert.Equal(t, "~alice/example.org", mNilCache.cachedUserIdent("@alice:example.org"))
}

func newMatrixWhoisTestServer(t *testing.T, avatarCalls, joinedMembersCalls *atomic.Int32) *httptest.Server {
	t.Helper()

	var syncSent atomic.Bool

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/_matrix/client/v3/account/whoami":
			_, _ = w.Write([]byte(`{"user_id":"@me:example.org","device_id":"DEV1"}`))
		case "/_matrix/client/v3/user/@me:example.org/filter":
			_, _ = w.Write([]byte(`{"filter_id":"f1"}`))
		case "/_matrix/client/v3/presence/@alice:example.org/status":
			_, _ = w.Write([]byte(`{"presence":"unavailable","last_active_ago":2400000,"status_msg":"Lunch"}`))
		case "/_matrix/client/v3/presence/@bob:example.org/status":
			w.WriteHeader(http.StatusInternalServerError)
		case "/_matrix/client/v3/profile/@alice:example.org/m.tz", "/_matrix/client/v3/profile/@bob:example.org/m.tz":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errcode":"M_NOT_FOUND","error":"not found"}`))
		case "/_matrix/client/v3/profile/@alice:example.org/avatar_url":
			avatarCalls.Add(1)

			_, _ = w.Write([]byte(`{"avatar_url":"mxc://example.org/alice123"}`))
		case "/_matrix/client/v3/profile/@bot:example.org/avatar_url":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errcode":"M_NOT_FOUND","error":"not found"}`))
		case "/_matrix/client/v3/rooms/!room:example.org/joined_members", "/_matrix/client/v3/rooms/!dm:example.org/joined_members":
			joinedMembersCalls.Add(1)

			_, _ = w.Write([]byte(`{"joined":{}}`))
		case "/_matrix/client/v3/sync":
			if !syncSent.Swap(true) {
				_, _ = w.Write([]byte(`{
					"next_batch":"s1",
					"account_data":{"events":[{"type":"m.direct","content":{"@alice:example.org":["!dm:example.org"]}}]},
					"presence":{"events":[{"type":"m.presence","sender":"@bob:example.org","content":{"presence":"unavailable","last_active_ago":3600000}}]},
					"rooms":{"join":{
						"!room:example.org":{
							"state":{"events":[
								{"type":"m.room.name","state_key":"","sender":"@me:example.org","content":{"name":"general"}},
								{"type":"m.room.member","state_key":"@me:example.org","sender":"@me:example.org","content":{"membership":"join"}},
								{"type":"m.room.member","state_key":"@alice:example.org","sender":"@alice:example.org","content":{"membership":"join","displayname":"Alice"}},
								{"type":"m.room.member","state_key":"@bob:example.org","sender":"@bob:example.org","content":{"membership":"join","displayname":"Bob"}},
								{"type":"m.room.member","state_key":"@bot:example.org","sender":"@bot:example.org","content":{"membership":"join","displayname":"NotifyBot"}}
							]},
							"timeline":{"events":[
								{"type":"m.room.message","event_id":"$bot1","sender":"@bot:example.org","origin_server_ts":1700000000000,"content":{"msgtype":"m.notice","body":"hello"}}
							]}
						},
						"!dm:example.org":{
							"state":{"events":[
								{"type":"m.room.member","state_key":"@me:example.org","sender":"@me:example.org","content":{"membership":"join"}},
								{"type":"m.room.member","state_key":"@alice:example.org","sender":"@alice:example.org","content":{"membership":"join","displayname":"Alice"}}
							]}
						}
					}}
				}`))

				return
			}

			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestMatrixWhoisParity(t *testing.T) {
	var (
		avatarCalls        atomic.Int32
		joinedMembersCalls atomic.Int32
	)

	srv := newMatrixWhoisTestServer(t, &avatarCalls, &joinedMembersCalls)
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	readyCh := make(chan struct{})

	mc, err := matrixclient.New(ctx, matrixclient.Credentials{
		Server: srv.URL,
		Token:  "test-token",
	}, &readyNotifyHandler{readyCh: readyCh})
	if err != nil {
		t.Fatalf("matrixclient.New failed: %v", err)
	}

	defer mc.Logout()

	select {
	case <-readyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Matrix sync Ready")
	}

	userInfoCache, _ := lru.New[id.UserID, cachedUser](16)
	resolveCache, _ := lru.New[string, id.UserID](16)
	m := &Matrix{
		mc:               mc,
		cfg:              loadTestConfig(t, "[matrix]\nDirectoryURL = \"https://dir.example.org/{nick}\"\n"),
		ctx:              ctx,
		userInfoCache:    userInfoCache,
		userResolveCache: resolveCache,
	}

	// Nil-client safety guards.
	mNil := &Matrix{}

	nilStatus, err := mNil.StatusUser(t.Context(), "~alice/example.org")
	if err != nil {
		t.Fatalf("StatusUser(nil client) unexpected error: %v", err)
	}

	assert.Empty(t, nilStatus)
	assert.Equal(t, bridge.UserDetails{}, mNil.UserDetails(t.Context(), "~alice/example.org"))

	nilChannels, err := mNil.GetUserChannels(t.Context(), "~alice/example.org")
	if err != nil {
		t.Fatalf("GetUserChannels(nil client) unexpected error: %v", err)
	}

	assert.Empty(t, nilChannels)

	// Verified presence includes Last online and custom status.
	status, err := m.StatusUser(t.Context(), "~alice/example.org")
	if err != nil {
		t.Fatalf("StatusUser(alice) failed: %v", err)
	}

	assert.Contains(t, status, "away (Last online ")
	assert.True(t, strings.HasSuffix(status, "): Lunch"), "unexpected status: %q", status)

	// Recently-verified /sync presence fallback still shows Last online, while stale (>5m) omits it.
	bobStatus, err := m.StatusUser(t.Context(), "~bob/example.org")
	if err != nil {
		t.Fatalf("StatusUser(bob) fallback failed: %v", err)
	}

	assert.Contains(t, bobStatus, "away (Last online ")
	assert.Zero(t, m.verifiedLastActivity("@bob:example.org", matrixclient.StatusAway, time.Now().Add(10*time.Minute)))

	// Back-to-back UserDetails caches avatar_url (only 1 HTTP request) and expands DirectoryURL.
	d1 := m.UserDetails(t.Context(), "~alice/example.org")
	d2 := m.UserDetails(t.Context(), "~alice/example.org")

	assert.False(t, d1.IsBot)
	assert.Equal(t, "https://dir.example.org/alice", d1.Directory)
	assert.NotEmpty(t, d1.Photo)
	assert.Equal(t, d1.Photo, d2.Photo)
	assert.Equal(t, int32(1), avatarCalls.Load())

	// Bot users set IsBot=true and suppress DirectoryURL.
	dBot := m.UserDetails(t.Context(), "~bot/example.org")
	assert.True(t, dBot.IsBot)
	assert.Empty(t, dBot.Directory)

	// GetUserChannels returns joined non-DM rooms from cache without calling /joined_members, excluding 1:1 DMs.
	chs, err := m.GetUserChannels(t.Context(), "~alice/example.org")
	if err != nil {
		t.Fatalf("GetUserChannels(alice) failed: %v", err)
	}

	assert.Equal(t, []string{"#general"}, chs)
	assert.Zero(t, joinedMembersCalls.Load())
}

func newLimitedTimelineTestServer(t *testing.T, replayCalls *atomic.Int32, lastFrom *atomic.Value) *httptest.Server {
	t.Helper()

	var syncCalls atomic.Int32

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/_matrix/client/v3/account/whoami":
			_, _ = w.Write([]byte(`{"user_id":"@me:example.org","device_id":"DEV1"}`))
		case "/_matrix/client/v3/user/@me:example.org/filter":
			_, _ = w.Write([]byte(`{"filter_id":"f1"}`))
		case "/_matrix/client/v3/rooms/!limited:example.org/messages":
			replayCalls.Add(1)
			lastFrom.Store(r.URL.Query().Get("from"))

			_, _ = w.Write([]byte(`{
				"chunk":[{
					"type":"m.room.message",
					"event_id":"$gap1",
					"sender":"@bob:example.org",
					"origin_server_ts":1700000000050,
					"content":{"msgtype":"m.text","body":"missed gap"}
				}],
				"end":""
			}`))
		case "/_matrix/client/v3/sync":
			switch syncCalls.Add(1) {
			case 1:
				_, _ = w.Write([]byte(`{
					"next_batch":"s1",
					"rooms":{"join":{
						"!limited:example.org":{"state":{"events":[
							{"type":"m.room.name","state_key":"","sender":"@me:example.org","content":{"name":"limited"}},
							{"type":"m.room.member","state_key":"@me:example.org","sender":"@me:example.org","content":{"membership":"join"}},
							{"type":"m.room.member","state_key":"@bob:example.org","sender":"@bob:example.org","content":{"membership":"join","displayname":"Bob"}}
						]}},
						"!normal:example.org":{"state":{"events":[
							{"type":"m.room.name","state_key":"","sender":"@me:example.org","content":{"name":"normal"}},
							{"type":"m.room.member","state_key":"@me:example.org","sender":"@me:example.org","content":{"membership":"join"}},
							{"type":"m.room.member","state_key":"@bob:example.org","sender":"@bob:example.org","content":{"membership":"join","displayname":"Bob"}}
						]}}
					}}
				}`))
			case 2:
				// Connected burst with Timeline.Limited == true for !limited and normal event for !normal.
				_, _ = w.Write([]byte(`{
					"next_batch":"s2",
					"rooms":{"join":{
						"!limited:example.org":{"timeline":{
							"limited":true,
							"prev_batch":"prev-gap-tok",
							"events":[
								{"type":"m.room.message","event_id":"$tail1","sender":"@bob:example.org","origin_server_ts":1700000000100,"content":{"msgtype":"m.text","body":"tail 1"}},
								{"type":"m.room.message","event_id":"$tail2","sender":"@bob:example.org","origin_server_ts":1700000000101,"content":{"msgtype":"m.text","body":"tail 2"}}
							]
						}},
						"!normal:example.org":{"timeline":{
							"events":[
								{"type":"m.room.message","event_id":"$norm1","sender":"@bob:example.org","origin_server_ts":1700000000102,"content":{"msgtype":"m.text","body":"normal msg"}}
							]
						}}
					}}
				}`))
			default:
				<-r.Context().Done()
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func expectChannelMessage(t *testing.T, evCh <-chan *bridge.Event) *bridge.ChannelMessageEvent {
	t.Helper()

	select {
	case ev := <-evCh:
		cm, ok := ev.Data.(*bridge.ChannelMessageEvent)
		if !ok {
			t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
		}

		return cm
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ChannelMessageEvent")

		return nil
	}
}

func TestMatrixLimitedTimelineHoldsTailUntilOnConnectArmsReplay(t *testing.T) {
	const (
		limitedRoom = id.RoomID("!limited:example.org")
		normalRoom  = id.RoomID("!normal:example.org")
	)

	var (
		replayCalls atomic.Int32
		lastFrom    atomic.Value
	)

	srv := newLimitedTimelineTestServer(t, &replayCalls, &lastFrom)
	defer srv.Close()

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[matrix]\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	evCh := make(chan *bridge.Event, 16)
	onConnectEntered := make(chan struct{}, 4)
	releaseOnConnect := make(chan struct{})

	var connectCount atomic.Int32

	br, _, err := New(t.Context(), cfg, bridge.Credentials{Server: srv.URL, Token: "tok"}, evCh, func() {
		if connectCount.Add(1) == 2 {
			onConnectEntered <- struct{}{}

			<-releaseOnConnect
		}
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	m := br.(*Matrix) //nolint:forcetypeassert
	defer func() { _ = m.Logout(t.Context()) }()

	// Wait for the burst sync's onConnect to start (simulating mm-go-irckit about to arm pendingReplay).
	select {
	case <-onConnectEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for limited-timeline onConnect")
	}

	// Non-limited room event must flow immediately while !limited's tail is still held.
	normCM := expectChannelMessage(t, evCh)
	assert.Equal(t, string(normalRoom), normCM.ChannelID)
	assert.Equal(t, "normal msg", normCM.Text)

	// !limited's tail events must NOT have reached eventChan yet.
	select {
	case ev := <-evCh:
		t.Fatalf("limited room tail leaked to eventChan before onConnect armed replay gates: %#v", ev.Data)
	case <-time.After(50 * time.Millisecond):
	}

	// Unblock onConnect (replay gates armed) and verify replay fetches gap with prev_batch and tail flushes in order.
	close(releaseOnConnect)

	gotIDs := []string{
		expectChannelMessage(t, evCh).MessageID,
		expectChannelMessage(t, evCh).MessageID,
	}

	assert.Equal(t, []string{"$tail1", "$tail2"}, gotIDs)

	gapEvents := m.GetSyncReplayEvents(t.Context(), string(limitedRoom), 1700000000010, true)
	assert.Len(t, gapEvents, 1)
	assert.Equal(t, int32(1), replayCalls.Load())
	assert.Equal(t, "prev-gap-tok", lastFrom.Load())
}

func TestMatrixEventLookupTimeoutAndMemberCreateAt(t *testing.T) {
	// withEventLookupTimeout handles nil contexts, bounds unbounded contexts, and preserves tighter caller deadlines.
	nilBounded, nilCancel := withEventLookupTimeout(nil) //nolint:staticcheck // intentionally testing nil-context safety
	defer nilCancel()

	nilDeadline, ok := nilBounded.Deadline()
	assert.True(t, ok)
	assert.LessOrEqual(t, time.Until(nilDeadline), eventLookupTimeout+100*time.Millisecond)

	bounded, cancel := withEventLookupTimeout(t.Context())
	defer cancel()

	deadline, ok := bounded.Deadline()
	assert.True(t, ok)
	assert.LessOrEqual(t, time.Until(deadline), eventLookupTimeout+100*time.Millisecond)

	tightCtx, tightCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer tightCancel()

	kept, keptCancel := withEventLookupTimeout(tightCtx)
	defer keptCancel()

	keptDeadline, ok := kept.Deadline()
	assert.True(t, ok)
	assert.LessOrEqual(t, time.Until(keptDeadline), 100*time.Millisecond)

	// handleMember populates CreateAt from MemberChange.Timestamp and falls back to wall-clock ms when 0.
	syncPayload := map[string]any{
		"next_batch": "s1",
		"rooms": map[string]any{
			"join": map[string]any{
				"!room:example.org": map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{"type": "m.room.member", "state_key": "@alice:example.org", "sender": "@alice:example.org", "content": map[string]any{"membership": "join", "displayname": "Alice"}},
							{"type": "m.room.member", "state_key": "@bob:example.org", "sender": "@bob:example.org", "content": map[string]any{"membership": "join", "displayname": "Bob"}},
						},
					},
				},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, nil)
	defer cleanup()

	evCh := make(chan *bridge.Event, 4)
	m.eventChan = evCh
	m.ready.Store(true)

	m.handleMember(&matrixclient.MemberChange{
		RoomID:     "!room:example.org",
		UserID:     "@alice:example.org",
		Sender:     "@bob:example.org",
		Membership: event.MembershipJoin,
		Timestamp:  1700000000777,
	})

	ev := <-evCh

	addEv, ok := ev.Data.(*bridge.ChannelAddEvent)
	if !ok {
		t.Fatalf("expected ChannelAddEvent, got %T", ev.Data)
	}

	assert.Equal(t, int64(1700000000777), addEv.CreateAt)

	m.handleMember(&matrixclient.MemberChange{
		RoomID:     "!room:example.org",
		UserID:     "@alice:example.org",
		Sender:     "@bob:example.org",
		Membership: event.MembershipLeave,
		Reason:     "bye",
	})

	ev = <-evCh

	remEv, ok := ev.Data.(*bridge.ChannelRemoveEvent)
	if !ok {
		t.Fatalf("expected ChannelRemoveEvent, got %T", ev.Data)
	}

	assert.Positive(t, remEv.CreateAt)
	assert.Equal(t, "bye", remEv.Text)
}

func TestMatrixIsChannelMemberUsesIsJoinedAndPreLoginLogLevels(t *testing.T) {
	var (
		syncSent   atomic.Bool
		stateCalls atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/_matrix/client/v3/account/whoami":
			_, _ = w.Write([]byte(`{"user_id":"@me:example.org","device_id":"DEV1"}`))
		case "/_matrix/client/v3/user/@me:example.org/filter":
			_, _ = w.Write([]byte(`{"filter_id":"f1"}`))
		case "/_matrix/client/v3/sync":
			if !syncSent.Swap(true) {
				_, _ = w.Write([]byte(`{
					"next_batch":"s1",
					"account_data":{"events":[{"type":"m.direct","content":{"@alice:example.org":["!dm:example.org","!leftdm:example.org","!unjoineddm:example.org"]}}]},
					"rooms":{
						"join":{
							"!joined:example.org":{"state":{"events":[
								{"type":"m.room.name","state_key":"","sender":"@me:example.org","content":{"name":"Joined"}},
								{"type":"m.room.member","state_key":"@me:example.org","sender":"@me:example.org","content":{"membership":"join"}},
								{"type":"m.room.member","state_key":"@alice:example.org","sender":"@alice:example.org","content":{"membership":"join"}},
								{"type":"m.room.member","state_key":"@bob:example.org","sender":"@bob:example.org","content":{"membership":"join"}}
							]}},
							"!dm:example.org":{"state":{"events":[
								{"type":"m.room.member","state_key":"@me:example.org","sender":"@me:example.org","content":{"membership":"join"}},
								{"type":"m.room.member","state_key":"@alice:example.org","sender":"@alice:example.org","content":{"membership":"join"}}
							]}}
						},
						"leave":{
							"!leftdm:example.org":{"state":{"events":[
								{"type":"m.room.member","state_key":"@me:example.org","sender":"@me:example.org","content":{"membership":"leave"}}
							]}}
						},
						"invite":{
							"!invited:example.org":{"invite_state":{"events":[
								{"type":"m.room.member","state_key":"@me:example.org","sender":"@alice:example.org","content":{"membership":"invite","is_direct":true}}
							]}}
						}
					}
				}`))

				return
			}

			<-r.Context().Done()
		default:
			if strings.Contains(r.URL.Path, "/state") {
				stateCalls.Add(1)
			}

			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[matrix]\nClientLogLevel = \"debug\"\nClientAPILogLevel = \"warn\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	ready := make(chan struct{})

	br, _, err := New(t.Context(), cfg, bridge.Credentials{Server: srv.URL, Token: "tok"}, make(chan *bridge.Event, 8), func() {
		close(ready)
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	m := br.(*Matrix) //nolint:forcetypeassert
	defer func() { _ = m.Logout(t.Context()) }()

	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial sync")
	}

	assert.True(t, m.IsChannelMember("!joined:example.org"))
	assert.True(t, m.IsChannelMember("!dm:example.org"))
	assert.False(t, m.IsChannelMember("!leftdm:example.org"))
	assert.False(t, m.IsChannelMember("!unjoineddm:example.org"))
	assert.False(t, m.IsChannelMember("!invited:example.org"))
	assert.False(t, m.IsChannelMember("!unknown:example.org"))
	assert.Zero(t, stateCalls.Load(), "IsChannelMember must not trigger room-name healing /state calls")
}

func TestMatrixLimitedReconnectAndOverlappingGenerations(t *testing.T) {
	const roomID = id.RoomID("!reconn:example.org")

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[matrix]\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	evCh := make(chan *bridge.Event, 8)
	reconnStarted := make(chan struct{}, 2)
	releaseFirst := make(chan struct{})
	releaseSecond := make(chan struct{})

	var calls atomic.Int32

	m := &Matrix{
		cfg:              cfg,
		ctx:              t.Context(),
		eventChan:        evCh,
		pendingLimited:   make(map[id.RoomID]string),
		limitedHold:      make(map[id.RoomID]*limitedRoomHold),
		limitedReleaseCh: make(chan struct{}, 1),
		onConnect: func() {
			n := calls.Add(1)

			reconnStarted <- struct{}{}

			if n == 1 {
				<-releaseFirst
			} else {
				<-releaseSecond
			}
		},
	}
	m.ready.Store(true)

	// Truncated reconnect: OnLimitedTimelineBefore arms gen 1, then OnReconnectInfo emits ReconnectEvent
	// without double-recording prev_batch to "".
	m.OnLimitedTimelineBefore(map[id.RoomID]string{roomID: "prev-1"})
	m.OnReconnectInfo(matrixclient.ReconnectInfo{
		Downtime:     5 * time.Second,
		LimitedRooms: map[id.RoomID]string{roomID: "prev-1"},
	})

	select {
	case ev := <-evCh:
		assert.IsType(t, &bridge.ReconnectEvent{}, ev.Data)
	case <-time.After(time.Second):
		t.Fatal("expected ReconnectEvent on truncated reconnect")
	}

	<-reconnStarted

	m.reconnectMu.Lock()
	assert.Equal(t, "prev-1", m.pendingLimited[roomID], "OnReconnectInfo must not clobber prev_batch recorded by OnLimitedTimelineBefore")
	m.reconnectMu.Unlock()

	// Queue a tail event while gen 1 holds the room.
	tail1 := &queuedEvent{room: roomID, ev: &matrixclient.Message{RoomID: roomID, EventID: "$t1"}}
	m.processQueuedEvent(tail1)

	// Second overlapping truncated sync arrives before gen 1 releases -> bumps to gen 2 and falls back prev_batch to "".
	m.OnLimitedTimelineBefore(map[id.RoomID]string{roomID: "prev-2"})
	m.OnLimitedTimelineAfter(map[id.RoomID]string{roomID: "prev-2"})

	<-reconnStarted

	tail2 := &queuedEvent{room: roomID, ev: &matrixclient.Message{RoomID: roomID, EventID: "$t2"}}
	m.processQueuedEvent(tail2)

	// Releasing gen 1 must NOT release the room while gen 2 is still active.
	close(releaseFirst)
	time.Sleep(20 * time.Millisecond)

	m.reconnectMu.Lock()
	assert.Empty(t, m.pendingLimited[roomID], "overlapping truncated syncs must fall back prev_batch to empty")
	assert.Contains(t, m.limitedHold, roomID)
	assert.Len(t, m.limitedHold[roomID].events, 2)
	assert.Empty(t, m.limitedReady)
	m.reconnectMu.Unlock()

	// Releasing gen 2 flushes both held tail events in order.
	close(releaseSecond)

	assert.Eventually(t, func() bool {
		m.reconnectMu.Lock()
		defer m.reconnectMu.Unlock()

		return len(m.limitedHold) == 0 && len(m.limitedReady) == 2
	}, 2*time.Second, 5*time.Millisecond)
}

func TestMatrixCreateParentReplyAndResolveThreadRootAbortOnHungEventServer(t *testing.T) {
	unblock := make(chan struct{})
	defer close(unblock)

	syncPayload := map[string]any{
		"next_batch": "s1",
		"rooms": map[string]any{
			"join": map[string]any{
				"!hung:example.org": map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{"type": "m.room.member", "state_key": "@alice:example.org", "sender": "@alice:example.org", "content": map[string]any{"membership": "join"}},
						},
					},
				},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/event/") {
			select {
			case <-r.Context().Done():
			case <-unblock:
			}

			return true
		}

		return false
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()

	_, err := m.createParentReply(ctx, "!hung:example.org", "$parent-hung", 0, "@")
	if err == nil {
		t.Fatal("expected createParentReply to fail when /event hangs past context deadline")
	}

	assert.Less(t, time.Since(start), time.Second)

	ctx2, cancel2 := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel2()

	start2 := time.Now()
	gotRoot := m.resolveThreadRoot(ctx2, "!hung:example.org", "$reply-hung")
	assert.Equal(t, id.EventID("$reply-hung"), gotRoot)
	assert.Less(t, time.Since(start2), time.Second)
}

func TestMatrixLifecycleGuardsAndFullLogoutCachePurge(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	evCh := make(chan *bridge.Event, 4)

	var connectCalls atomic.Int32

	m := &Matrix{
		ctx:                ctx,
		cancel:             cancel,
		eventChan:          evCh,
		initDone:           make(chan struct{}),
		readyCh:            make(chan struct{}),
		onConnect:          func() { connectCalls.Add(1) },
		roomNames:          map[id.RoomID]roomName{"!r1:example.org": {name: "general"}},
		roomIDByName:       map[string]id.RoomID{"general": "!r1:example.org"},
		roomUpdates:        []*roomUpdate{{ev: &bridge.ChannelUpdateEvent{ChannelID: "!r1:example.org"}}},
		pendingSends:       map[string]int{"hi": 1},
		roomProgress:       map[id.RoomID]*roomProgress{"!r1:example.org": {pending: 1}},
		pendingLimited:     map[id.RoomID]string{"!r1:example.org": "p1"},
		limitedHold:        map[id.RoomID]*limitedRoomHold{"!r1:example.org": {}},
		limitedReady:       []*queuedEvent{{room: "!r1:example.org"}},
		msgParentCache:     mustNewLRU[id.EventID, string](t, 8),
		msgLastSentCache:   mustNewLRU[string, string](t, 8),
		msgRoomCache:       mustNewLRU[id.EventID, id.RoomID](t, 8),
		msgTextCache:       mustNewLRU[id.EventID, string](t, 8),
		msgThreadRootCache: mustNewLRU[id.EventID, id.EventID](t, 8),
		editEventIDs:       mustNewLRU[id.EventID, id.EventID](t, 8),
		latestEditIDs:      mustNewLRU[id.EventID, id.EventID](t, 8),
		reactionCache:      mustNewLRU[string, id.EventID](t, 8),
		reactionMetaCache:  mustNewLRU[id.EventID, reactionMeta](t, 8),
		sentCache:          mustNewLRU[id.EventID, struct{}](t, 8),
		syncedMsgIDs:       mustNewLRU[id.EventID, struct{}](t, 8),
		userResolveCache:   mustNewLRU[string, id.UserID](t, 8),
		userInfoCache:      mustNewLRU[id.UserID, cachedUser](t, 8),
		nickCache:          mustNewLRU[string, id.UserID](t, 8),
	}
	close(m.initDone)

	m.connected.Store(true)
	assert.True(t, m.Connected())

	m.msgParentCache.Add("$e1", "p")
	m.msgLastSentCache.Add("$e1", "hi")
	m.msgRoomCache.Add("$e1", "!r1:example.org")
	m.msgTextCache.Add("$e1", "hi")
	m.msgThreadRootCache.Add("$e1", "$e1")
	m.editEventIDs.Add("$ed1", "$e1")
	m.latestEditIDs.Add("$e1", "$ed1")
	m.reactionCache.Add("$e1\x00👍", "$rx1")
	m.reactionMetaCache.Add("$rx1", reactionMeta{parentID: "$e1", key: "👍"})
	m.sentCache.Add("$e1", struct{}{})
	m.syncedMsgIDs.Add("$e1", struct{}{})
	m.userResolveCache.Add("alice", "@alice:example.org")
	m.userInfoCache.Add("@alice:example.org", cachedUser{nick: "alice"})
	m.nickCache.Add("alice", "@alice:example.org")

	err := m.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	assert.False(t, m.Connected())
	assert.True(t, m.loggedOut.Load())

	// Ready and sendEventCtx must both be no-ops after Logout/cancel.
	m.Ready()
	assert.Zero(t, connectCalls.Load())

	// Drain LogoutEvent first, then confirm sendEventCtx drops post-logout events.
	<-evCh

	m.ready.Store(true)
	m.sendEventCtx(t.Context(), &bridge.Event{Type: "channel_message"})
	assert.Empty(t, evCh)

	assert.Zero(t, m.msgParentCache.Len())
	assert.Zero(t, m.msgLastSentCache.Len())
	assert.Zero(t, m.msgRoomCache.Len())
	assert.Zero(t, m.msgTextCache.Len())
	assert.Zero(t, m.msgThreadRootCache.Len())
	assert.Zero(t, m.editEventIDs.Len())
	assert.Zero(t, m.latestEditIDs.Len())
	assert.Zero(t, m.reactionCache.Len())
	assert.Zero(t, m.reactionMetaCache.Len())
	assert.Zero(t, m.sentCache.Len())
	assert.Zero(t, m.syncedMsgIDs.Len())
	assert.Empty(t, m.roomNames)
	assert.Empty(t, m.roomIDByName)
	assert.Empty(t, m.roomUpdates)
	assert.Empty(t, m.pendingSends)
}

func mustNewLRU[K comparable, V any](t *testing.T, size int) *lru.Cache[K, V] {
	t.Helper()

	c, err := lru.New[K, V](size)
	if err != nil {
		t.Fatal(err)
	}

	return c
}

func TestMatrixUserUpdateReactionsDeleteAndCrossRoomQuote(t *testing.T) {
	const (
		roomA = id.RoomID("!roomA:example.org")
		roomB = id.RoomID("!roomB:example.org")
	)

	syncPayload := map[string]any{
		"next_batch": "s1",
		"rooms": map[string]any{
			"join": map[string]any{
				string(roomA): map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{"type": "m.room.name", "state_key": "", "sender": "@alice:example.org", "content": map[string]any{"name": "roomA"}},
							{"type": "m.room.member", "state_key": "@alice:example.org", "sender": "@alice:example.org", "content": map[string]any{"membership": "join", "displayname": "Alice New"}},
							{"type": "m.room.member", "state_key": "@bob:example.org", "sender": "@bob:example.org", "content": map[string]any{"membership": "join", "displayname": "Bob"}},
						},
					},
					"timeline": map[string]any{
						"events": []map[string]any{
							{"type": "m.room.message", "event_id": "$rootA", "sender": "@bob:example.org", "origin_server_ts": 1700000000100, "content": map[string]any{"msgtype": "m.text", "body": "thread root"}},
							{
								"type":             "m.room.message",
								"event_id":         "$replyA",
								"sender":           "@bob:example.org",
								"origin_server_ts": 1700000000200,
								"content": map[string]any{
									"msgtype": "m.text",
									"body":    "threaded child",
									"m.relates_to": map[string]any{
										"rel_type": "m.thread",
										"event_id": "$rootA",
									},
								},
							},
						},
					},
				},
				string(roomB): map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{"type": "m.room.name", "state_key": "", "sender": "@alice:example.org", "content": map[string]any{"name": "roomB"}},
							{"type": "m.room.member", "state_key": "@alice:example.org", "sender": "@alice:example.org", "content": map[string]any{"membership": "join", "displayname": "Alice New"}},
						},
					},
				},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, nil)
	defer cleanup()

	evCh := make(chan *bridge.Event, 16)
	m.eventChan = evCh
	m.ready.Store(true)

	// 1. UserUpdate evicts old displayname from userResolveCache and emits user_updated.
	m.userResolveCache.Add("alice old", "@alice:example.org")
	m.userInfoCache.Add("@alice:example.org", cachedUser{nick: "alice", realName: "Alice Old", displayName: "Alice Old"})

	m.handleUserUpdate(&matrixclient.UserUpdate{
		UserID:         "@alice:example.org",
		DisplayName:    "Alice New",
		OldDisplayName: "Alice Old",
	})

	assert.False(t, m.userResolveCache.Contains("alice old"))

	uEv := <-evCh

	upd, ok := uEv.Data.(*bridge.UserUpdateEvent)
	if !ok {
		t.Fatalf("expected UserUpdateEvent, got %T", uEv.Data)
	}

	assert.Equal(t, "Alice New", upd.User.Real)

	// 2. Threaded reaction sets ParentID and ParentUser on reaction_add and reaction_remove.
	m.msgThreadRootCache.Add("$replyA", "$rootA")
	m.handleReaction(&matrixclient.Reaction{
		RoomID:   roomA,
		EventID:  "$rx1",
		ParentID: "$replyA",
		Sender:   "@bob:example.org",
		Key:      "👍",
	}, false, "")

	addRxEv := <-evCh

	addRx, ok := addRxEv.Data.(*bridge.ReactionAddEvent)
	if !ok {
		t.Fatalf("expected ReactionAddEvent, got %T", addRxEv.Data)
	}

	assert.Equal(t, "$rootA", addRx.ParentID)

	if assert.NotNil(t, addRx.ParentUser) {
		assert.Equal(t, "bob", addRx.ParentUser.Nick)
	}

	m.handleRedaction(&matrixclient.Redaction{
		RoomID:     roomA,
		TargetID:   "$rx1",
		Sender:     "@bob:example.org",
		TargetType: event.EventReaction,
	}, false, "")

	remRxEv := <-evCh

	remRx, ok := remRxEv.Data.(*bridge.ReactionRemoveEvent)
	if !ok {
		t.Fatalf("expected ReactionRemoveEvent, got %T", remRxEv.Data)
	}

	assert.Equal(t, "$rootA", remRx.ParentID)

	if assert.NotNil(t, remRx.ParentUser) {
		assert.Equal(t, "bob", remRx.ParentUser.Nick)
	}

	// 3. Own reaction under ShowOwnReactions=false still caches reactionMetaCache so redaction is not a deleted post.
	m.handleReaction(&matrixclient.Reaction{
		RoomID:   roomA,
		EventID:  "$ownRx",
		ParentID: "$replyA",
		Sender:   "@alice:example.org",
		Key:      "🔥",
	}, false, "")
	assert.Empty(t, evCh)
	assert.True(t, m.reactionMetaCache.Contains("$ownRx"))

	m.handleRedaction(&matrixclient.Redaction{
		RoomID:   roomA,
		TargetID: "$ownRx",
		Sender:   "@alice:example.org",
	}, false, "")
	assert.Empty(t, evCh)

	// 4. Empty live and historical messages emit nothing.
	m.handleMessage(&matrixclient.Message{
		RoomID:  roomA,
		EventID: "$emptyLive",
		Sender:  "@bob:example.org",
	}, false, false, "")
	assert.Empty(t, evCh)
	assert.Nil(t, m.msgToEvent(&matrixclient.Message{
		RoomID:  roomA,
		EventID: "$emptyHist",
		Sender:  "@bob:example.org",
	}, "scrollback"))

	// 5. Cross-room quote guards in GetPost and MsgChannelQuote.
	m.msgRoomCache.Add("$rootA", roomA)

	_, err := m.GetPost(t.Context(), "nonexistent-channel", "$rootA")
	if err == nil {
		t.Fatal("expected GetPost to reject unresolved non-empty channelID")
	}

	_, err = m.GetPost(t.Context(), string(roomB), "$rootA")
	if err == nil {
		t.Fatal("expected GetPost to reject event cached in a different room")
	}

	_, _, err = m.MsgChannelQuote(t.Context(), string(roomB), "", "$rootA", true, "leak?")
	if err == nil {
		t.Fatal("expected MsgChannelQuote to reject foreign quotedPostID")
	}

	_, _, err = m.MsgChannelQuote(t.Context(), string(roomB), "$rootA", "$replyB", true, "leak?")
	if err == nil {
		t.Fatal("expected MsgChannelQuote to reject foreign threadID")
	}
}

func TestMatrixRedactionEvictsLastSentAndParentCacheWhenOwnModifiedHidden(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[matrix]\nDisableShowOwnModified = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	syncPayload := map[string]any{
		"next_batch": "s1",
		"rooms": map[string]any{
			"join": map[string]any{
				"!room:example.org": map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{"type": "m.room.member", "state_key": "@alice:example.org", "sender": "@alice:example.org", "content": map[string]any{"membership": "join", "displayname": "Alice"}},
						},
					},
				},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, nil)
	defer cleanup()

	m.cfg = cfg

	evCh := make(chan *bridge.Event, 4)
	m.eventChan = evCh
	m.ready.Store(true)

	m.msgLastSentCache, err = lru.New[string, string](8)
	if err != nil {
		t.Fatal(err)
	}

	m.editEventIDs, err = lru.New[id.EventID, id.EventID](8)
	if err != nil {
		t.Fatal(err)
	}

	m.latestEditIDs, err = lru.New[id.EventID, id.EventID](8)
	if err != nil {
		t.Fatal(err)
	}

	m.msgTextCache.Add("$own1", "secret")
	m.msgParentCache.Add("$own1", " (re @alice: secret)")
	m.msgLastSentCache.Add("$own1", "#room: secret")
	m.msgRoomCache.Add("$own1", "!room:example.org")

	m.handleRedaction(&matrixclient.Redaction{
		RoomID:     "!room:example.org",
		TargetID:   "$own1",
		Sender:     "@alice:example.org",
		TargetType: event.EventMessage,
	}, false, "")

	assert.Empty(t, evCh)
	assert.False(t, m.msgParentCache.Contains("$own1"))
	assert.False(t, m.msgLastSentCache.Contains("$own1"))
	assert.False(t, m.msgTextCache.Contains("$own1"))
}

func TestMatrixReplyFallbackTrimHashChannelGetPostUncreatedDMQuoteAndModifyDelete(t *testing.T) {
	const roomA = id.RoomID("!roomA:example.org")

	syncPayload := map[string]any{
		"next_batch": "s1",
		"rooms": map[string]any{
			"join": map[string]any{
				string(roomA): map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{"type": "m.room.name", "state_key": "", "sender": "@alice:example.org", "content": map[string]any{"name": "roomA"}},
							{"type": "m.room.member", "state_key": "@alice:example.org", "sender": "@alice:example.org", "content": map[string]any{"membership": "join", "displayname": "Alice"}},
							{"type": "m.room.member", "state_key": "@bob:example.org", "sender": "@bob:example.org", "content": map[string]any{"membership": "join", "displayname": "Bob"}},
						},
					},
					"timeline": map[string]any{
						"events": []map[string]any{
							{"type": "m.room.message", "event_id": "$origA", "sender": "@bob:example.org", "origin_server_ts": 1700000000100, "content": map[string]any{"msgtype": "m.text", "body": "parent body"}},
						},
					},
				},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/redact/") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"event_id":"$red1"}`))

			return true
		}

		return false
	})
	defer cleanup()

	evCh := make(chan *bridge.Event, 8)
	m.eventChan = evCh
	m.ready.Store(true)
	m.msgLastSentCache = mustNewLRU[string, string](t, 8)

	// 1. Non-threaded Matrix rich reply trims plaintext fallback in live and fetched paths (no duplicate quote).
	replyMsg := &matrixclient.Message{
		RoomID:    roomA,
		EventID:   "$reply1",
		ParentID:  "$origA",
		Sender:    "@bob:example.org",
		Text:      "> <@bob:example.org> parent body\n\nmy reply",
		Timestamp: 1700000000200,
	}

	m.handleMessage(replyMsg, false, false, "")

	liveEv := <-evCh

	liveCM, ok := liveEv.Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected ChannelMessageEvent, got %T", liveEv.Data)
	}

	assert.Equal(t, "my reply (re @bob: parent body)", liveCM.Text)
	assert.Equal(t, "$origA", liveCM.ParentID)

	histEv := m.msgToEvent(replyMsg, "scrollback")
	if histEv == nil {
		t.Fatal("expected non-nil historical reply event")
	}

	histCM, ok := histEv.Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected ChannelMessageEvent, got %T", histEv.Data)
	}

	assert.Equal(t, "my reply", histCM.Text)
	assert.Equal(t, "$origA", histCM.ParentID)

	// 2. GetPost resolves #channel names and returns the post cleanly.
	m.msgRoomCache.Add("$origA", roomA)

	qp, err := m.GetPost(t.Context(), "#roomA", "$origA")
	if err != nil {
		t.Fatalf("expected GetPost(#roomA, $origA) to succeed, got: %v", err)
	}

	assert.Equal(t, "parent body", qp.Text)

	// 3. MsgUserQuote rejects foreign channel events even when no DM room exists yet (DirectRoom == "").
	_, _, err = m.MsgUserQuote(t.Context(), "@bob:example.org", "", "$origA", false, "leak?")
	if err == nil {
		t.Fatal("expected MsgUserQuote to reject foreign event when no DM room exists yet")
	}

	_, _, err = m.MsgUserQuote(t.Context(), "@bob:example.org", "$origA", "$uncached", true, "leak?")
	if err == nil {
		t.Fatal("expected MsgUserQuote to reject foreign threadID when no DM room exists yet")
	}

	// 4. ModifyPost delete evicts msgLastSentCache.
	m.msgRoomCache.Add("$ownDel", roomA)
	m.msgLastSentCache.Add("$ownDel", "#roomA: hello")

	err = m.ModifyPost(t.Context(), "$ownDel", "")
	if err != nil {
		t.Fatalf("ModifyPost delete failed: %v", err)
	}

	assert.False(t, m.msgLastSentCache.Contains("$ownDel"))
}

func TestMatrixRedactionInvalidatesLatestEditID(t *testing.T) {
	const (
		roomA  = id.RoomID("!roomRedEdit:example.org")
		rootID = id.EventID("$rootEdited")
		editID = id.EventID("$editOfRoot")
		ownID  = id.EventID("$ownRootEdited")
		ownEd  = id.EventID("$ownEditOfRoot")
		e2eeID = id.EventID("$undecryptableE2EE")
	)

	var editFetchCalls atomic.Int32

	syncPayload := map[string]any{
		"next_batch": "s1",
		"rooms": map[string]any{
			"join": map[string]any{
				string(roomA): map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{"type": "m.room.name", "state_key": "", "sender": "@alice:example.org", "content": map[string]any{"name": "roomRedEdit"}},
							{"type": "m.room.member", "state_key": "@alice:example.org", "sender": "@alice:example.org", "content": map[string]any{"membership": "join", "displayname": "Alice"}},
							{"type": "m.room.member", "state_key": "@bob:example.org", "sender": "@bob:example.org", "content": map[string]any{"membership": "join", "displayname": "Bob"}},
						},
					},
				},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/redact/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"event_id":"$red1"}`))

			return true
		case strings.HasSuffix(r.URL.Path, "/event/"+string(editID)):
			editFetchCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$editOfRoot","room_id":"!roomRedEdit:example.org","sender":"@bob:example.org","content":{"msgtype":"m.text","body":"* secret edited text","m.new_content":{"msgtype":"m.text","body":"secret edited text"}}}`))

			return true
		case strings.HasSuffix(r.URL.Path, "/event/"+string(rootID)):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$rootEdited","room_id":"!roomRedEdit:example.org","sender":"@bob:example.org","content":{},"unsigned":{"redacted_because":{"event_id":"$red2"}}}`))

			return true
		case strings.HasSuffix(r.URL.Path, "/event/"+string(ownID)):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$ownRootEdited","room_id":"!roomRedEdit:example.org","sender":"@alice:example.org","content":{},"unsigned":{"redacted_because":{"event_id":"$red1"}}}`))

			return true
		case strings.HasSuffix(r.URL.Path, "/event/"+string(e2eeID)):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"m.room.encrypted","event_id":"$undecryptableE2EE","room_id":"!roomRedEdit:example.org","sender":"@bob:example.org","content":{}}`))

			return true
		default:
			return false
		}
	})
	defer cleanup()

	evCh := make(chan *bridge.Event, 8)
	m.eventChan = evCh
	m.ready.Store(true)
	m.msgLastSentCache = mustNewLRU[string, string](t, 8)
	m.editEventIDs = mustNewLRU[id.EventID, id.EventID](t, 8)
	m.latestEditIDs = mustNewLRU[id.EventID, id.EventID](t, 8)

	// 1. Track an edit on rootID, then redact rootID via sync event.
	m.msgThreadRootCache.Add(rootID, rootID)
	m.handleEdit(&matrixclient.Edit{
		RoomID:   roomA,
		EventID:  editID,
		TargetID: rootID,
		Sender:   "@bob:example.org",
		Text:     "secret edited text",
	}, false, "")
	<-evCh // drain edit event

	m.handleRedaction(&matrixclient.Redaction{
		RoomID:   roomA,
		TargetID: rootID,
		Sender:   "@bob:example.org",
	}, false, "")
	<-evCh // drain post_deleted event

	// latestEditIDs must be cleared so fetchEventWithBody does NOT resurrect edited text,
	// while editEventIDs stays intact so redacting the edit event itself is suppressed.
	_, hasLatest := m.latestEditIDs.Get(rootID)
	assert.False(t, hasLatest)

	_, stillTrackedEdit := m.editEventIDs.Get(editID)
	assert.True(t, stillTrackedEdit)

	_, body, err := m.fetchEventWithBody(t.Context(), roomA, rootID)
	if err != nil {
		t.Fatal(err)
	}

	assert.Empty(t, body)
	assert.Zero(t, editFetchCalls.Load())

	// Redacting the edit event afterward must NOT emit a duplicate post_deleted event.
	m.handleRedaction(&matrixclient.Redaction{
		RoomID:   roomA,
		TargetID: editID,
		Sender:   "@bob:example.org",
	}, false, "")
	assert.Empty(t, evCh)

	// 2. Own deletion via ModifyPost("", ...) immediately clears latestEditIDs while keeping
	// msgTextCache so the own-deletion redaction echo still includes the deleted-message summary.
	m.msgRoomCache.Add(ownID, roomA)
	m.cacheText(ownID, "own edited secret")
	m.editEventIDs.Add(ownEd, ownID)
	m.latestEditIDs.Add(ownID, ownEd)

	err = m.ModifyPost(t.Context(), ownID.String(), "")
	if err != nil {
		t.Fatal(err)
	}

	_, hasOwnLatest := m.latestEditIDs.Get(ownID)
	assert.False(t, hasOwnLatest)

	_, hasOwnText := m.msgTextCache.Get(ownID)
	assert.True(t, hasOwnText)

	_, ownEditStillTracked := m.editEventIDs.Get(ownEd)
	assert.True(t, ownEditStillTracked)

	// Even before the own-deletion redaction echo arrives (while msgTextCache still holds
	// the summary for handleRedaction), GetPost and createParentReply must NOT resurrect
	// redacted text from msgTextCache when unsigned.redacted_because is set.
	quotedOwn, err := m.GetPost(t.Context(), roomA.String(), ownID.String())
	if err != nil {
		t.Fatal(err)
	}

	assert.Empty(t, quotedOwn.Text)

	parentReply, err := m.createParentReply(t.Context(), roomA, ownID, 0, "")
	if err != nil {
		t.Fatal(err)
	}

	assert.NotContains(t, parentReply, "own edited secret")

	// handlePin must also skip msgTextCache fallback when fetchEventWithBody sees unsigned.redacted_because.
	m.handlePin(&matrixclient.PinChange{
		RoomID:  roomA,
		EventID: ownID,
		Sender:  "@alice:example.org",
		Pinned:  true,
	}, false, "")

	pinEv := <-evCh
	pinCM, ok := pinEv.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.NotContains(t, pinCM.Text, "own edited secret")

	// When the own-deletion redaction echo arrives, handleRedaction emits the summary and evicts msgTextCache.
	m.handleRedaction(&matrixclient.Redaction{
		RoomID:   roomA,
		TargetID: ownID,
		Sender:   "@alice:example.org",
	}, false, "")

	delEv := <-evCh
	delCM, ok := delEv.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Contains(t, delCM.Text, "own edited secret")

	_, hasOwnTextAfterEcho := m.msgTextCache.Get(ownID)
	assert.False(t, hasOwnTextAfterEcho)

	// 3. When DisableShowOwnModified is true, deletePost immediately evicts msgTextCache.
	cfgPath := filepath.Join(t.TempDir(), "matrix-disable-own.toml")

	err = os.WriteFile(cfgPath, []byte("[matrix]\nDisableShowOwnModified = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	disableOwnCfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-matrix-disable-own-del", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	m.cfg = disableOwnCfg
	m.cacheText(ownID, "own hidden secret")

	err = m.ModifyPost(t.Context(), ownID.String(), "")
	if err != nil {
		t.Fatal(err)
	}

	_, hasOwnTextWhenDisabled := m.msgTextCache.Get(ownID)
	assert.False(t, hasOwnTextWhenDisabled)

	// 4. Non-redacted undecryptable E2EE event still falls back to msgTextCache across GetPost, createParentReply, and handlePin.
	assertMatrixUndecryptableCacheFallback(t, m, evCh, roomA, e2eeID)
}

func assertMatrixUndecryptableCacheFallback(t *testing.T, m *Matrix, evCh <-chan *bridge.Event, roomA id.RoomID, e2eeID id.EventID) {
	t.Helper()

	m.msgRoomCache.Add(e2eeID, roomA)
	m.cacheText(e2eeID, "cached e2ee plaintext")

	quotedE2EE, err := m.GetPost(t.Context(), roomA.String(), e2eeID.String())
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "cached e2ee plaintext", quotedE2EE.Text)

	e2eeReply, err := m.createParentReply(t.Context(), roomA, e2eeID, 0, "")
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, e2eeReply, "cached e2ee plaintext")

	m.handlePin(&matrixclient.PinChange{
		RoomID:  roomA,
		EventID: e2eeID,
		Sender:  "@bob:example.org",
		Pinned:  true,
	}, false, "")

	e2eePinEv := <-evCh
	e2eePinCM, ok := e2eePinEv.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Contains(t, e2eePinCM.Text, "cached e2ee plaintext")
}
