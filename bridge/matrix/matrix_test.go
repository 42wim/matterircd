package matrix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/matrixclient"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func loadTestConfig(t *testing.T, tomlContent string) *config.Config {
	t.Helper()

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(tomlContent), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	return cfg
}

func TestMatrixOnReconnect(t *testing.T) {
	tests := []struct {
		name     string
		toml     string
		ready    bool
		downtime time.Duration
		wantCall bool
	}{
		{name: "skips when not ready", ready: false, downtime: 30 * time.Minute},
		{name: "skips brief disconnect below default 15m", ready: true, downtime: 10 * time.Minute},
		{name: "triggers at default 15m threshold", ready: true, downtime: 15 * time.Minute, wantCall: true},
		{name: "skips below 5m HeavySyncThreshold", toml: "[matrix]\nHeavySyncThreshold = \"5m\"\n", ready: true, downtime: 4 * time.Minute},
		{name: "triggers at 5m HeavySyncThreshold", toml: "[matrix]\nHeavySyncThreshold = \"5m\"\n", ready: true, downtime: 5 * time.Minute, wantCall: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadTestConfig(t, tc.toml)
			if tc.toml != "" {
				assert.Equal(t, 5*time.Minute, cfg.Matrix().HeavySyncThreshold)
			}

			called := make(chan struct{}, 1)
			eventChan := make(chan *bridge.Event, 1)
			m := &Matrix{cfg: cfg, ctx: context.Background(), eventChan: eventChan, onConnect: func() { called <- struct{}{} }}
			m.ready.Store(tc.ready)
			m.OnReconnect(tc.downtime)

			if tc.ready {
				select {
				case ev := <-eventChan:
					assert.IsType(t, &bridge.ReconnectEvent{}, ev.Data)
				case <-time.After(time.Second):
					t.Fatal("expected ReconnectEvent to be emitted")
				}
			} else {
				select {
				case ev := <-eventChan:
					t.Fatalf("unexpected event %T when not ready", ev.Data)
				case <-time.After(50 * time.Millisecond):
				}
			}

			if tc.wantCall {
				select {
				case <-called:
				case <-time.After(time.Second):
					t.Fatal("expected onConnect to be called")
				}

				return
			}

			select {
			case <-called:
				t.Fatal("onConnect should not be called")
			case <-time.After(50 * time.Millisecond):
			}
		})
	}
}

//nolint:goconst
func TestExtractEventBody(t *testing.T) {
	codeBlock := "```bash\nTesting\nTesting again\nTesting bash code block...\n```" //nolint:dupword

	ev := &event.Event{
		Content: event.Content{
			Raw: map[string]any{
				"body": "> <@alice:example.org> parent\n\n" + codeBlock,
			},
		},
	}
	assert.Equal(t, codeBlock, extractEventBody(ev))

	editedEv := &event.Event{
		Content: event.Content{
			Raw: map[string]any{
				"body": "* original",
				"m.new_content": map[string]any{
					"body": codeBlock,
				},
			},
		},
	}
	assert.Equal(t, codeBlock, extractEventBody(editedEv))
	assert.Empty(t, extractEventBody(nil))
}

func TestMatrixPinFormatting(t *testing.T) {
	cfgUnicode := loadTestConfig(t, "[matrix]\nUnicode = true\n")
	mUnicode := &Matrix{cfg: cfgUnicode}
	assert.Equal(t, " \x1d(📌pinned)\x1d", mUnicode.formatSuffix(utils.SuffixPinned))
	assert.Equal(t, " \x1d(📌unpinned)\x1d", mUnicode.formatSuffix(utils.SuffixUnpinned))

	cfgASCII := loadTestConfig(t, "[matrix]\nUnicode = false\n")
	mASCII := &Matrix{cfg: cfgASCII}
	assert.Equal(t, " \x1d(pinned)\x1d", mASCII.formatSuffix(utils.SuffixPinned))
	assert.Equal(t, " \x1d(unpinned)\x1d", mASCII.formatSuffix(utils.SuffixUnpinned))
}

func TestMatrixDirectoryURL(t *testing.T) {
	cfg := loadTestConfig(t, "[matrix]\nDefaultProvider = \"ubuntu.com\"\nDirectoryURL = \"https://directory.mydomain.local/people/{nick}\"\n")
	m := &Matrix{
		cfg:             cfg,
		defaultProvider: cfg.Matrix().DefaultProvider,
	}

	assert.Equal(t, "https://directory.mydomain.local/people/hloeung", m.directoryURL("ubuntu.com", "ubuntu.com", "hloeung", "hloeung"))
	assert.Empty(t, m.directoryURL("matrix.org", "ubuntu.com", "hloeung[matrix.org]", "hloeung"))

	// When DefaultProvider is unset, fall back to myHomeserver.
	cfgNoProvider := loadTestConfig(t, "[matrix]\nDirectoryURL = \"https://directory.mydomain.local/people/{nick}\"\n")
	mNoProvider := &Matrix{cfg: cfgNoProvider}

	assert.Equal(t, "https://directory.mydomain.local/people/hloeung", mNoProvider.directoryURL("ubuntu.com", "ubuntu.com", "hloeung", "hloeung"))
	assert.Empty(t, mNoProvider.directoryURL("matrix.org", "ubuntu.com", "hloeung[matrix.org]", "hloeung"))
	assert.Empty(t, mNoProvider.directoryURL("ubuntu.com", "", "hloeung", "hloeung"))
}

func TestStatusUserSelfWithEmptyDirectory(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/_matrix/client/v3/account/whoami":
			_, _ = w.Write([]byte(`{"user_id":"@alice:example.org","device_id":"DEV1"}`))
		case "/_matrix/client/v3/presence/@alice:example.org/status":
			_, _ = w.Write([]byte(`{"presence":"unavailable"}`))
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
	assert.Equal(t, "~alice/example.org", me.User)
	assert.Equal(t, "alice", me.Ident)
	assert.Equal(t, "example.org", me.Host)

	uid, ok := m.resolveUserID(me.User)
	assert.True(t, ok)
	assert.Equal(t, id.UserID("@alice:example.org"), uid)

	status, err := m.StatusUser(t.Context(), me.User)
	if err != nil {
		t.Fatalf("StatusUser failed: %v", err)
	}

	assert.Equal(t, matrixclient.StatusAway, status)
}

func TestMatrixEventIDNormalizationAndLastSent(t *testing.T) {
	msgRoomCache, _ := lru.New[id.EventID, id.RoomID](16)
	msgLastSentCache, _ := lru.New[string, string](16)

	v4Body := "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789abcdef0"
	v4ID := "$" + v4Body
	v1Body := "143273582443PhrSn:example.org"
	v1ID := "$" + v1Body
	v1LocalhostBody := "143273582443PhrSn:localhost"
	v1LocalhostID := "$" + v1LocalhostBody
	v1IPv6Body := "143273582443PhrSn:[2001:db8::1]:8448"
	v1IPv6ID := "$" + v1IPv6Body
	shortBody := "customShortID"
	shortID := "$" + shortBody

	roomID := id.RoomID("!room:example.org")
	msgRoomCache.Add(id.EventID(v4ID), roomID)
	msgRoomCache.Add(id.EventID(shortID), roomID)
	msgLastSentCache.Add(v4ID, "#general: hello")

	m := &Matrix{
		msgRoomCache:     msgRoomCache,
		msgLastSentCache: msgLastSentCache,
	}

	assert.Equal(t, id.EventID(""), ensureEventID(""))
	assert.Equal(t, id.EventID(v4ID), ensureEventID(v4Body))
	assert.Equal(t, id.EventID(v4ID), ensureEventID(v4ID))

	assert.Equal(t, v4ID, m.ResolvePostID(roomID.String(), v4Body))
	assert.Equal(t, v4ID, m.ResolvePostID(roomID.String(), v4ID))
	assert.Equal(t, v4ID, m.ResolvePostID(roomID.String(), "AbCdEf"))
	assert.Equal(t, shortID, m.ResolvePostID(roomID.String(), shortBody))
	assert.Equal(t, v1ID, m.NormalizePostID(v1Body))
	assert.Equal(t, v1ID, m.NormalizePostID(v1ID))
	assert.Equal(t, v1LocalhostID, m.NormalizePostID(v1LocalhostBody))
	assert.Equal(t, v1IPv6ID, m.NormalizePostID(v1IPv6Body))
	assert.Equal(t, "$143273582443PhrSn:synapse:8448", m.NormalizePostID("143273582443PhrSn:synapse:8448"))
	assert.Equal(t, "$143273582443PhrSn:192.0.2.1", m.NormalizePostID("143273582443PhrSn:192.0.2.1"))
	assert.Empty(t, m.NormalizePostID("foo:bar"))
	assert.Empty(t, m.NormalizePostID("AbCd/dir:src"))
	assert.Empty(t, m.NormalizePostID("AbCd/dir:example.org"))
	assert.Empty(t, m.NormalizePostID("/note:example.org"))
	assert.Empty(t, m.NormalizePostID("foo:bar:baz"))

	assert.Equal(t, roomID.String(), m.GetPostChannelID(t.Context(), v4Body))
	assert.Equal(t, roomID.String(), m.GetPostChannelID(t.Context(), v4ID))
	assert.Equal(t, []string{"[@@" + v4ID + "] #general: hello"}, m.GetLastSentMsgs())
}

func TestMatrixSetStatusPreservesCustomStatusAndOnlineOnConnect(t *testing.T) {
	var (
		mu       sync.Mutex
		putBody  []byte
		putCount int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/_matrix/client/v3/account/whoami":
			_, _ = w.Write([]byte(`{"user_id":"@alice:example.org","device_id":"DEV1"}`))
		case "/_matrix/client/v3/presence/@alice:example.org/status":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`{"presence":"offline","status_msg":"In a meeting"}`))

				return
			}

			if r.Method == http.MethodPut {
				body, _ := io.ReadAll(r.Body)

				mu.Lock()
				putBody = body
				putCount++
				mu.Unlock()

				_, _ = w.Write([]byte(`{}`))

				return
			}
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

	var setter bridge.ConnectPresenceSetter = m
	assert.True(t, setter.SetOnlineOnConnect())

	me := m.GetMe()

	status, err := m.StatusUser(t.Context(), me.User)
	if err != nil {
		t.Fatalf("StatusUser failed: %v", err)
	}

	assert.Equal(t, "offline: In a meeting", status)

	err = m.SetStatus(t.Context(), matrixclient.StatusOnline)
	if err != nil {
		t.Fatalf("SetStatus failed: %v", err)
	}

	mu.Lock()
	gotCount := putCount

	gotBody := append([]byte(nil), putBody...)
	mu.Unlock()

	assert.Equal(t, 1, gotCount)

	var req map[string]any

	err = json.Unmarshal(gotBody, &req)
	if err != nil {
		t.Fatalf("unmarshal presence PUT body: %v", err)
	}

	assert.Equal(t, "online", req["presence"])
	assert.Equal(t, "In a meeting", req["status_msg"])
}

func TestMatrixDisconnectHandlerAuthExpiredCancelsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	m := &Matrix{
		ctx:     ctx,
		cancel:  cancel,
		readyCh: make(chan struct{}),
	}
	m.connected.Store(true)

	var gotErr error

	handler := m.disconnectHandler([]func(error){func(err error) {
		gotErr = err
	}})

	handler(matrixclient.ErrAuthExpired)

	assert.True(t, m.authExpired.Load())
	assert.False(t, m.connected.Load())
	assert.False(t, m.WaitReady(t.Context()))

	if !errors.Is(m.ctx.Err(), context.Canceled) {
		t.Fatalf("expected m.ctx canceled, got %v", m.ctx.Err())
	}

	if !errors.Is(gotErr, bridge.ErrAuthExpired) {
		t.Fatalf("expected wrapped bridge.ErrAuthExpired, got %v", gotErr)
	}
}

type testSyncReadyHandler struct {
	ready chan struct{}
	once  sync.Once
}

func (h *testSyncReadyHandler) OnMessage(*matrixclient.Message) {}
func (h *testSyncReadyHandler) OnReaction(*matrixclient.Reaction) {
}

func (h *testSyncReadyHandler) Ready() {
	h.once.Do(func() { close(h.ready) })
}

func newTestMatrixWithSync(t *testing.T, syncPayload map[string]any, onExtraRequest func(http.ResponseWriter, *http.Request) bool) (*Matrix, func()) {
	t.Helper()

	var synced atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if onExtraRequest != nil && onExtraRequest(w, r) {
			return
		}

		switch {
		case r.URL.Path == "/_matrix/client/v3/account/whoami":
			_, _ = w.Write([]byte(`{"user_id":"@alice:example.org","device_id":"DEV1"}`))
		case strings.HasPrefix(r.URL.Path, "/_matrix/client/v3/user/") && strings.HasSuffix(r.URL.Path, "/filter"):
			_, _ = w.Write([]byte(`{"filter_id":"f1"}`))
		case r.URL.Path == "/_matrix/client/v3/sync":
			if synced.CompareAndSwap(false, true) {
				raw, err := json.Marshal(syncPayload)
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)

					return
				}

				_, _ = w.Write(raw)

				return
			}

			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))

	ctx, cancel := context.WithCancel(t.Context())
	h := &testSyncReadyHandler{ready: make(chan struct{})}

	mc, err := matrixclient.New(ctx, matrixclient.Credentials{
		Server: srv.URL,
		Token:  "test-token",
	}, h)
	if err != nil {
		cancel()
		srv.Close()
		t.Fatalf("matrixclient.New failed: %v", err)
	}

	select {
	case <-h.ready:
	case <-time.After(3 * time.Second):
		mc.Logout()
		cancel()
		srv.Close()
		t.Fatal("timed out waiting for initial matrix sync")
	}

	userInfoCache, _ := lru.New[id.UserID, cachedUser](32)
	resolveCache, _ := lru.New[string, id.UserID](32)
	msgRoomCache, _ := lru.New[id.EventID, id.RoomID](32)
	msgTextCache, _ := lru.New[id.EventID, string](32)
	msgThreadRootCache, _ := lru.New[id.EventID, id.EventID](32)
	msgParentCache, _ := lru.New[id.EventID, string](32)
	reactionCache, _ := lru.New[string, id.EventID](32)
	reactionMetaCache, _ := lru.New[id.EventID, reactionMeta](32)
	sentCache, _ := lru.New[id.EventID, struct{}](32)

	m := &Matrix{
		mc:                 mc,
		cfg:                loadTestConfig(t, ""),
		ctx:                ctx,
		cancel:             cancel,
		eventChan:          make(chan *bridge.Event, 16),
		defaultProvider:    "example.org",
		userInfoCache:      userInfoCache,
		userResolveCache:   resolveCache,
		msgRoomCache:       msgRoomCache,
		msgTextCache:       msgTextCache,
		msgThreadRootCache: msgThreadRootCache,
		msgParentCache:     msgParentCache,
		reactionCache:      reactionCache,
		reactionMetaCache:  reactionMetaCache,
		sentCache:          sentCache,
	}
	m.ready.Store(true)

	cleanup := func() {
		mc.Logout()
		cancel()
		srv.Close()
	}

	return m, cleanup
}

func TestMatrixGroupDMRoutesAsChannelAndPreservesOwnMessages(t *testing.T) {
	syncPayload := map[string]any{
		"next_batch": "s1",
		"account_data": map[string]any{
			"events": []map[string]any{
				{
					"type": "m.direct",
					"content": map[string]any{
						"@bob:example.org":   []string{"!dm1:example.org", "!gdm:example.org"},
						"@carol:example.org": []string{"!gdm:example.org"},
					},
				},
			},
		},
		"rooms": map[string]any{
			"join": map[string]any{
				"!dm1:example.org": map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{
								"type":      "m.room.member",
								"state_key": "@bob:example.org",
								"sender":    "@bob:example.org",
								"content":   map[string]any{"membership": "join", "displayname": "Bob"},
							},
						},
					},
				},
				"!gdm:example.org": map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{
								"type":      "m.room.name",
								"state_key": "",
								"sender":    "@alice:example.org",
								"content":   map[string]any{"name": "group-chat"},
							},
							{
								"type":      "m.room.member",
								"state_key": "@bob:example.org",
								"sender":    "@bob:example.org",
								"content":   map[string]any{"membership": "join", "displayname": "Bob"},
							},
							{
								"type":      "m.room.member",
								"state_key": "@carol:example.org",
								"sender":    "@carol:example.org",
								"content":   map[string]any{"membership": "join", "displayname": "Carol"},
							},
						},
					},
				},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, nil)
	defer cleanup()

	assert.True(t, m.IsDMChannelName("!dm1:example.org"))
	assert.False(t, m.IsDMChannelName("!gdm:example.org"))
	assert.Empty(t, m.cachedChannelIDByName("!dm1:example.org", true))
	assert.Equal(t, "!dm1:example.org", m.cachedChannelIDByName("!dm1:example.org", false))
	assert.Equal(t, "!gdm:example.org", m.cachedChannelIDByName("!gdm:example.org", true))
	assert.Empty(t, m.GetChannelID(t.Context(), "#!dm1:example.org", ""))
	assert.Equal(t, "!dm1:example.org", m.GetChannelID(t.Context(), "!dm1:example.org", ""))

	chGDM, err := m.GetChannel(t.Context(), "!gdm:example.org")
	if err != nil {
		t.Fatalf("GetChannel(!gdm) failed: %v", err)
	}

	assert.False(t, chGDM.DM)
	assert.Equal(t, "#group-chat", m.GetChannelName(t.Context(), "!gdm:example.org"))

	// Own message sent from another client in a Group DM must route as a channel message, not be dropped.
	ownMsg := &matrixclient.Message{
		RoomID:    "!gdm:example.org",
		EventID:   "$own1",
		Sender:    "@alice:example.org",
		Text:      "hello group from phone",
		Direct:    true,
		Timestamp: 1000,
	}

	qOwn := m.snapshot(ownMsg)
	assert.False(t, qOwn.direct)
	m.handleEvent(qOwn)

	// Peer message in Group DM also routes as a channel message, not a 1:1 PRIVMSG.
	peerMsg := &matrixclient.Message{
		RoomID:    "!gdm:example.org",
		EventID:   "$peer1",
		Sender:    "@bob:example.org",
		Text:      "hi everyone",
		Direct:    true,
		Timestamp: 1001,
	}

	qPeer := m.snapshot(peerMsg)
	assert.False(t, qPeer.direct)
	m.handleEvent(qPeer)

	if len(m.eventChan) != 2 {
		t.Fatalf("expected 2 channel_message events, got %d", len(m.eventChan))
	}

	ev1 := <-m.eventChan
	cm1, ok := ev1.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "channel_message", ev1.Type)
	assert.Equal(t, "!gdm:example.org", cm1.ChannelID)
	assert.Equal(t, "hello group from phone", cm1.Text)

	ev2 := <-m.eventChan
	cm2, ok := ev2.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "channel_message", ev2.Type)
	assert.Equal(t, "hi everyone", cm2.Text)

	// Replay/scrollback conversion matches live routing for Group DM vs 1:1 DM.
	replayGDM := m.msgToEvent(ownMsg, "replay")
	assert.NotNil(t, replayGDM)
	assert.Equal(t, "channel_message", replayGDM.Type)

	replay1to1 := m.msgToEvent(&matrixclient.Message{
		RoomID:    "!dm1:example.org",
		EventID:   "$dmown1",
		Sender:    "@alice:example.org",
		Text:      "private note",
		Direct:    true,
		Timestamp: 1002,
	}, "replay")
	assert.NotNil(t, replay1to1)
	assert.Equal(t, "direct_message", replay1to1.Type)
}

func TestMatrixJoinDoesNotCollideWithOneToOneDM(t *testing.T) {
	var (
		mu         sync.Mutex
		joinedPath string
	)

	syncPayload := map[string]any{
		"next_batch": "s1",
		"account_data": map[string]any{
			"events": []map[string]any{
				{
					"type": "m.direct",
					"content": map[string]any{
						"@bob:example.org": []string{"!dm-bob:example.org"},
					},
				},
			},
		},
		"rooms": map[string]any{
			"join": map[string]any{
				"!dm-bob:example.org": map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{
								"type":      "m.room.member",
								"state_key": "@bob:example.org",
								"content":   map[string]any{"membership": "join", "displayname": "Bob"},
							},
						},
					},
				},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/_matrix/client/v3/join/") {
			mu.Lock()
			joinedPath = r.URL.EscapedPath()
			mu.Unlock()

			_, _ = w.Write([]byte(`{"room_id":"!public-bob:example.org"}`))

			return true
		}

		return false
	})
	defer cleanup()

	// Explicit '#' lookup suppresses DM fallback, while bare user lookup keeps DM resolution.
	assert.Empty(t, m.GetChannelID(t.Context(), "#bob", ""))
	assert.Equal(t, "!dm-bob:example.org", m.GetChannelID(t.Context(), "bob", ""))

	roomID, _, err := m.Join(t.Context(), "bob")
	if err != nil {
		t.Fatalf("Join(bob) failed: %v", err)
	}

	assert.Equal(t, "!public-bob:example.org", roomID)

	mu.Lock()
	gotJoinPath := joinedPath
	mu.Unlock()

	assert.Equal(t, "/_matrix/client/v3/join/%23bob", gotJoinPath)
}

func TestMatrixRoomOfRespectsContextAndCapsScan(t *testing.T) {
	var eventLookups atomic.Int32

	joinRooms := make(map[string]any, 40)

	for i := range 40 {
		roomID := fmt.Sprintf("!room%02d:example.org", i)
		joinRooms[roomID] = map[string]any{
			"state": map[string]any{"events": []map[string]any{}},
			"timeline": map[string]any{
				"events": []map[string]any{
					{
						"type":             "m.room.message",
						"event_id":         fmt.Sprintf("$seed%02d", i),
						"sender":           "@bob:example.org",
						"origin_server_ts": int64(1000 + i),
						"content":          map[string]any{"msgtype": "m.text", "body": "hi"},
					},
				},
			},
		}
	}

	syncPayload := map[string]any{
		"next_batch": "s1",
		"rooms":      map[string]any{"join": joinRooms},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/event/") {
			eventLookups.Add(1)
			http.NotFound(w, r)

			return true
		}

		return false
	})
	defer cleanup()

	// Pre-canceled context makes zero REST lookups.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	_, ok := m.roomOf(canceledCtx, "$missing-canceled")
	assert.False(t, ok)
	assert.Equal(t, int32(0), eventLookups.Load())

	// Missing event with 40 rooms caps fallback REST scan at maxRoomOfScanRooms.
	_, ok = m.roomOf(t.Context(), "$missing-many-rooms")
	assert.False(t, ok)
	assert.Equal(t, int32(maxRoomOfScanRooms), eventLookups.Load())
}

func TestMatrixLogoutEmitsLogoutEventAndClearsRoomMaps(t *testing.T) {
	evCh := make(chan *bridge.Event, 4)
	ctx, cancel := context.WithCancel(t.Context())
	_, roomCancel := context.WithCancel(ctx)

	m := &Matrix{
		ctx:              ctx,
		cancel:           cancel,
		roomUpdateCancel: roomCancel,
		eventChan:        evCh,
		roomProgress:     map[id.RoomID]*roomProgress{"!r1:example.org": {pending: 1}},
		pendingLimited:   map[id.RoomID]string{"!r1:example.org": "prev1"},
	}
	m.connected.Store(true)

	err := m.Logout(t.Context())
	if err != nil {
		t.Fatalf("unexpected Logout error: %v", err)
	}

	assert.False(t, m.connected.Load())

	select {
	case ev := <-evCh:
		assert.Equal(t, "logout", ev.Type)
		assert.IsType(t, &bridge.LogoutEvent{}, ev.Data)
	default:
		t.Fatal("expected LogoutEvent on Logout")
	}

	assert.Empty(t, m.roomProgress)
	assert.Empty(t, m.pendingLimited)
}

func TestMatrixReadyNilOnConnectDoesNotPanic(t *testing.T) {
	syncPayload := map[string]any{"next_batch": "s1", "rooms": map[string]any{"join": map[string]any{}}}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, nil)
	defer cleanup()

	initDone := make(chan struct{})
	close(initDone)

	m.initDone = initDone
	m.onConnect = nil
	m.readyCh = make(chan struct{})
	m.ready.Store(false)

	assert.NotPanics(t, func() {
		m.Ready()
	})
	assert.True(t, m.ready.Load())
}

func TestMatrixForgetRoomPrunesProgressAndPendingLimited(t *testing.T) {
	roomID := id.RoomID("!gone:example.org")
	m := &Matrix{
		roomProgress:   map[id.RoomID]*roomProgress{roomID: {pending: 2}},
		pendingLimited: map[id.RoomID]string{roomID: "prev-batch"},
	}
	m.nameResolveTried.Store(roomID, time.Now())

	m.forgetRoom(roomID)

	_, hasTried := m.nameResolveTried.Load(roomID)
	assert.False(t, hasTried)
	assert.NotContains(t, m.roomProgress, roomID)
	assert.NotContains(t, m.pendingLimited, roomID)
}

func TestMatrixEmoteInboundAndOutboundHelpers(t *testing.T) {
	assert.Equal(t, "\x01ACTION waves\x01", wrapEmoteText("waves"))
	assert.Equal(t, "\x01ACTION waves\nline2\x01", wrapEmoteText("waves\nline2\n"))
	assert.Empty(t, wrapEmoteText("\n\n"))

	body, ok := parseCTCPAction("\x01ACTION waves\x01")
	assert.True(t, ok)
	assert.Equal(t, "waves", body)

	body, ok = parseCTCPAction("\x01ACTION \x01")
	assert.True(t, ok)
	assert.Empty(t, body)

	body, ok = parseCTCPAction("normal message")
	assert.False(t, ok)
	assert.Equal(t, "normal message", body)
}

func TestMatrixInboundEmoteAndOutboundActionAndLastSentLabel(t *testing.T) {
	var (
		mu       sync.Mutex
		sentBody []map[string]any
	)

	syncPayload := map[string]any{
		"next_batch": "s1",
		"account_data": map[string]any{
			"events": []map[string]any{
				{
					"type":    "m.direct",
					"content": map[string]any{"@bob:example.org": []string{"!dm1:example.org"}},
				},
			},
		},
		"rooms": map[string]any{
			"join": map[string]any{
				"!room1:example.org": map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{
								"type":      "m.room.member",
								"state_key": "@bob:example.org",
								"sender":    "@bob:example.org",
								"content":   map[string]any{"membership": "join", "displayname": "Bob"},
							},
						},
					},
				},
				"!dm1:example.org": map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{
								"type":      "m.room.member",
								"state_key": "@alice:example.org",
								"sender":    "@alice:example.org",
								"content":   map[string]any{"membership": "join"},
							},
							{
								"type":      "m.room.member",
								"state_key": "@bob:example.org",
								"sender":    "@bob:example.org",
								"content":   map[string]any{"membership": "join", "displayname": "Bob"},
							},
						},
					},
				},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/send/m.room.message/") {
			raw, _ := io.ReadAll(r.Body)

			var payload map[string]any

			_ = json.Unmarshal(raw, &payload)

			mu.Lock()

			sentBody = append(sentBody, payload)
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"event_id":"$sent-emote"}`))

			return true
		}

		return false
	})
	defer cleanup()

	m.pendingSends = make(map[string]int)
	m.msgLastSentCache, _ = lru.New[string, string](10)
	m.nickCache, _ = lru.New[string, id.UserID](32)

	// Inbound emote via msgToEvent (replay/scrollback).
	replayed := m.msgToEvent(&matrixclient.Message{
		RoomID:    "!room1:example.org",
		EventID:   "$ev-emote-1",
		Sender:    "@bob:example.org",
		Text:      "waves hello",
		MsgType:   event.MsgEmote,
		Timestamp: 1700000000000,
	}, "replay")
	if replayed == nil {
		t.Fatal("expected non-nil replayed emote event")
	}

	cm, ok := replayed.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "\x01ACTION waves hello\x01", cm.Text)

	// Inbound live emote via handleMessage (including @room, which must remain PRIVMSG, not NOTICE).
	m.handleMessage(&matrixclient.Message{
		RoomID:    "!room1:example.org",
		EventID:   "$ev-emote-2",
		Sender:    "@bob:example.org",
		Text:      "dances for @room",
		MsgType:   event.MsgEmote,
		Timestamp: 1700000001000,
	}, false, false, "")

	select {
	case ev := <-m.eventChan:
		liveCM, ok := ev.Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Equal(t, "\x01ACTION dances for @room\x01", liveCM.Text)
		assert.Empty(t, liveCM.MessageType)
	case <-time.After(time.Second):
		t.Fatal("expected live emote event")
	}

	// Empty-body or newline-only live emotes must not emit a bogus "\x01ACTION \x01" or empty event.
	assert.Empty(t, wrapEmoteText(""))
	assert.Empty(t, wrapEmoteText("\n"))

	m.handleMessage(&matrixclient.Message{
		RoomID:    "!room1:example.org",
		EventID:   "$ev-emote-empty",
		Sender:    "@bob:example.org",
		Text:      "",
		MsgType:   event.MsgEmote,
		Timestamp: 1700000001500,
	}, false, false, "")
	m.handleMessage(&matrixclient.Message{
		RoomID:    "!room1:example.org",
		EventID:   "$ev-emote-newlines",
		Sender:    "@bob:example.org",
		Text:      "\n\n",
		MsgType:   event.MsgEmote,
		Timestamp: 1700000001600,
	}, false, false, "")

	assert.Empty(t, m.eventChan)

	// Outbound /me in channel sends m.emote without literal CTCP bytes and suppresses its echo.
	sentID, err := m.MsgChannel(t.Context(), "!room1:example.org", "\x01ACTION nods\x01")
	if err != nil {
		t.Fatalf("MsgChannel emote failed: %v", err)
	}

	assert.True(t, m.isSentEcho(id.EventID(sentID), "nods"))

	// Outbound /me in DM sends m.emote and records non-empty DM peer label in LASTSENT.
	_, err = m.MsgUser(t.Context(), "@bob:example.org", "\x01ACTION waves back\x01")
	if err != nil {
		t.Fatalf("MsgUser emote failed: %v", err)
	}

	// Outbound quoted /me in channel and DM sends m.emote with reply relation.
	_, _, err = m.MsgChannelQuote(t.Context(), "!room1:example.org", "", "$ev-emote-1", false, "\x01ACTION agrees\x01")
	if err != nil {
		t.Fatalf("MsgChannelQuote emote failed: %v", err)
	}

	m.msgRoomCache.Add("$ev-dm-emote-1", "!dm1:example.org")

	_, _, err = m.MsgUserQuote(t.Context(), "@bob:example.org", "", "$ev-dm-emote-1", false, "\x01ACTION cheers\x01")
	if err != nil {
		t.Fatalf("MsgUserQuote emote failed: %v", err)
	}

	mu.Lock()
	assert.Len(t, sentBody, 4)
	assert.Equal(t, string(event.MsgEmote), sentBody[0]["msgtype"])
	assert.Equal(t, "nods", sentBody[0]["body"])
	assert.Equal(t, string(event.MsgEmote), sentBody[1]["msgtype"])
	assert.Equal(t, "waves back", sentBody[1]["body"])
	assert.Equal(t, string(event.MsgEmote), sentBody[2]["msgtype"])
	assert.Equal(t, "agrees", sentBody[2]["body"])
	assert.NotNil(t, sentBody[2]["m.relates_to"])
	assert.Equal(t, string(event.MsgEmote), sentBody[3]["msgtype"])
	assert.Equal(t, "cheers", sentBody[3]["body"])
	assert.NotNil(t, sentBody[3]["m.relates_to"])
	mu.Unlock()

	lastSent := m.GetLastSentMsgs()
	assert.NotEmpty(t, lastSent)
	assert.NotContains(t, lastSent[len(lastSent)-1], "] : ")
}

func TestMatrixPartPreservesRoomMapsOnLeaveError(t *testing.T) {
	syncPayload := map[string]any{
		"next_batch": "s1",
		"rooms": map[string]any{
			"join": map[string]any{
				"!stay:example.org": map[string]any{},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/leave") {
			http.Error(w, `{"errcode":"M_FORBIDDEN","error":"cannot leave"}`, http.StatusForbidden)

			return true
		}

		return false
	})
	defer cleanup()

	roomID := id.RoomID("!stay:example.org")
	m.roomProgress = map[id.RoomID]*roomProgress{roomID: {pending: 1}}
	m.pendingLimited = map[id.RoomID]string{roomID: "prev-1"}

	err := m.Part(t.Context(), roomID.String())
	if err == nil {
		t.Fatal("expected Part to return leave error")
	}

	assert.Contains(t, m.roomProgress, roomID)
	assert.Contains(t, m.pendingLimited, roomID)
}

func TestMatrixEventHandledRetryTrackedByLogout(t *testing.T) {
	receiptStarted := make(chan struct{}, 1)
	releaseReceipt := make(chan struct{})

	syncPayload := map[string]any{
		"next_batch": "s1",
		"rooms": map[string]any{
			"join": map[string]any{
				"!r1:example.org": map[string]any{
					"timeline": map[string]any{
						"events": []map[string]any{
							{
								"type":             "m.room.message",
								"event_id":         "$ev1",
								"sender":           "@bob:example.org",
								"origin_server_ts": int64(1700000000000),
								"content":          map[string]any{"msgtype": "m.text", "body": "hello"},
							},
						},
					},
				},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/read_markers") || strings.Contains(r.URL.Path, "/receipt/") {
			select {
			case receiptStarted <- struct{}{}:
			default:
			}

			select {
			case <-releaseReceipt:
			case <-r.Context().Done():
			}

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))

			return true
		}

		return false
	})
	defer cleanup()

	roomID := id.RoomID("!r1:example.org")
	m.roomProgress = map[id.RoomID]*roomProgress{
		roomID: {pending: 1, readWish: true},
	}

	// Simulate eventLoop draining the last pending event and spawning the tracked retry.
	m.eventHandled(&queuedEvent{
		room: roomID,
		ev:   &matrixclient.Message{RoomID: roomID, EventID: "$ev1"},
	})

	select {
	case <-receiptStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("expected deferred UpdateLastViewed retry to start")
	}

	// Logout cancels m.ctx and waits on m.wg before returning without racing or hanging.
	close(releaseReceipt)

	err := m.Logout(t.Context())
	if err != nil {
		t.Fatalf("unexpected Logout error: %v", err)
	}
}

func TestMatrixNewAppliesUserAgentOption(t *testing.T) {
	prevUA := config.UserAgent
	config.UserAgent = "matterircd-test/1.0"

	t.Cleanup(func() { config.UserAgent = prevUA })

	var (
		mu    sync.Mutex
		gotUA string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if gotUA == "" {
			gotUA = r.Header.Get("User-Agent")
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/_matrix/client/v3/account/whoami":
			_, _ = w.Write([]byte(`{"user_id":"@alice:example.org","device_id":"DEV1"}`))
		case "/_matrix/client/v3/sync":
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := loadTestConfig(t, "ClientTimeout = 15\n")
	evCh := make(chan *bridge.Event, 4)

	br, _, err := New(t.Context(), cfg, bridge.Credentials{
		Server: srv.URL,
		Token:  "test-token",
	}, evCh, nil, nil)
	if err != nil {
		t.Fatalf("matrix.New failed: %v", err)
	}

	defer func() { _ = br.Logout(t.Context()) }()

	mu.Lock()
	assert.Equal(t, config.UserAgent, gotUA)
	mu.Unlock()
}

func TestMatrixEventTimestampsForwarded(t *testing.T) {
	syncPayload := map[string]any{
		"next_batch": "s1",
		"rooms": map[string]any{
			"join": map[string]any{
				"!room1:example.org": map[string]any{},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, nil)
	defer cleanup()

	m.editEventIDs, _ = lru.New[id.EventID, id.EventID](16)
	m.latestEditIDs, _ = lru.New[id.EventID, id.EventID](16)
	m.cacheText("$target", "hello world")

	const wantTS int64 = 1700000123456

	m.handleRedaction(&matrixclient.Redaction{
		RoomID:    "!room1:example.org",
		TargetID:  "$target",
		Sender:    "@bob:example.org",
		Timestamp: wantTS,
	}, false, "")

	select {
	case ev := <-m.eventChan:
		cm, ok := ev.Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Equal(t, wantTS, cm.CreateAt)
	case <-time.After(time.Second):
		t.Fatal("expected post_deleted event")
	}

	m.handlePin(&matrixclient.PinChange{
		RoomID:    "!room1:example.org",
		EventID:   "$target",
		Sender:    "@bob:example.org",
		Pinned:    true,
		Timestamp: wantTS + 1,
	}, false, "")

	select {
	case ev := <-m.eventChan:
		cm, ok := ev.Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Equal(t, wantTS+1, cm.CreateAt)
	case <-time.After(time.Second):
		t.Fatal("expected pin event")
	}

	m.handleTopic(&matrixclient.TopicChange{
		RoomID:    "!room1:example.org",
		Sender:    "@bob:example.org",
		Topic:     "new dm topic",
		Timestamp: wantTS + 2,
	}, true, "@bob:example.org")

	select {
	case ev := <-m.eventChan:
		dm, ok := ev.Data.(*bridge.DirectMessageEvent)
		assert.True(t, ok)
		assert.Equal(t, wantTS+2, dm.CreateAt)
	case <-time.After(time.Second):
		t.Fatal("expected dm_topic event")
	}
}

func TestMatrixPingNilClientGuard(t *testing.T) {
	m := &Matrix{}

	err := m.Ping(t.Context())
	assert.Error(t, err)
}

func TestMatrixLogExcludeUsers(t *testing.T) {
	cfg := loadTestConfig(t, "[matrix]\nLogExcludeUsers = [\"@ci-bot:example.org\"]\n")

	parentCache, err := lru.New[id.EventID, string](16)
	if err != nil {
		t.Fatal(err)
	}

	parentCache.Add("$parent1", " (re @alice: hello)")

	m := &Matrix{
		cfg:            cfg,
		msgParentCache: parentCache,
	}

	prevLogger := logger

	var logBuf bytes.Buffer

	testLog := newLogger()
	testLog.Logger.SetOutput(&logBuf)
	testLog.Logger.SetLevel(logrus.DebugLevel)
	logger = testLog

	t.Cleanup(func() {
		logger = prevLogger
	})

	excludedBot := &bridge.UserInfo{
		Nick:     "ci-bot/example.org",
		Username: "@ci-bot:example.org",
		User:     "@ci-bot:example.org",
		Ident:    "ci-bot",
	}
	assert.True(t, m.isLogExcludedUserInfo(excludedBot))

	out, err := m.addParentMsg(t.Context(), "!room1:example.org", "$parent1", "noisy reply", 0, "@", m.isLogExcludedUserInfo(excludedBot))
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "noisy reply (re @alice: hello)", out)
	assert.Empty(t, logBuf.String())

	normalUser := &bridge.UserInfo{
		Nick:     "alice",
		Username: "@alice:example.org",
		User:     "@alice:example.org",
		Ident:    "alice",
	}
	assert.False(t, m.isLogExcludedUserInfo(normalUser))

	out, err = m.addParentMsg(t.Context(), "!room1:example.org", "$parent1", "hello reply", 0, "@", m.isLogExcludedUserInfo(normalUser))
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "hello reply (re @alice: hello)", out)
	assert.Contains(t, logBuf.String(), "Found saved reply for parent post $parent1")
}

func TestMatrixLogExcludeChannels(t *testing.T) {
	cfg := loadTestConfig(t, "[matrix]\nLogExcludeChannels = [\"#is-flux-notifications\", \"!byid:example.org\"]\n")

	parentCache, err := lru.New[id.EventID, string](16)
	if err != nil {
		t.Fatal(err)
	}

	parentCache.Add("$parent1", " (re @alice: hello)")

	m := &Matrix{
		cfg:            cfg,
		msgParentCache: parentCache,
		roomNames: map[id.RoomID]roomName{
			"!flux:example.org": {name: "is-flux-notifications"},
			"!ops:example.org":  {name: "ops"},
		},
	}

	assert.True(t, m.isLogExcludedRoom("!flux:example.org"))
	assert.True(t, m.isLogExcludedRoom("!byid:example.org"))
	assert.False(t, m.isLogExcludedRoom("!ops:example.org"))

	prevLogger := logger

	var logBuf bytes.Buffer

	testLog := newLogger()
	testLog.Logger.SetOutput(&logBuf)
	testLog.Logger.SetLevel(logrus.DebugLevel)
	logger = testLog

	t.Cleanup(func() {
		logger = prevLogger
	})

	out, err := m.addParentMsg(t.Context(), "!flux:example.org", "$parent1", "noisy reply", 0, "@", m.isLogExcludedRoom("!flux:example.org"))
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "noisy reply (re @alice: hello)", out)
	assert.Empty(t, logBuf.String())

	out, err = m.addParentMsg(t.Context(), "!ops:example.org", "$parent1", "ops reply", 0, "@", m.isLogExcludedRoom("!ops:example.org"))
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "ops reply (re @alice: hello)", out)
	assert.Contains(t, logBuf.String(), "Found saved reply for parent post $parent1")
}

func newMatrixLogExcludeFixture(t *testing.T, tomlCfg string) (*Matrix, *bytes.Buffer, func()) {
	t.Helper()

	syncPayload := map[string]any{
		"next_batch": "s1",
		"account_data": map[string]any{
			"events": []map[string]any{
				{
					"type":    "m.direct",
					"content": map[string]any{"@ci-bot:other.org": []string{"!dmbot:example.org"}},
				},
			},
		},
		"rooms": map[string]any{
			"join": map[string]any{
				"!space1:example.org": map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{"type": "m.room.create", "state_key": "", "content": map[string]any{"type": "m.space"}},
							{"type": "m.room.name", "state_key": "", "content": map[string]any{"name": "eng"}},
							{"type": "m.space.child", "state_key": "!spaceroom:example.org", "content": map[string]any{"via": []string{"example.org"}}},
							{"type": "m.space.child", "state_key": "!spacealias:example.org", "content": map[string]any{"via": []string{"example.org"}}},
							{"type": "m.space.child", "state_key": "!spacecoll:example.org", "content": map[string]any{"via": []string{"example.org"}}},
						},
					},
				},
				"!spaceroom:example.org": map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{"type": "m.room.name", "state_key": "", "content": map[string]any{"name": "alerts"}},
						},
					},
				},
				"!spacealias:example.org": map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{"type": "m.room.canonical_alias", "state_key": "", "content": map[string]any{"alias": "#alias-alerts:example.org"}},
						},
					},
				},
				"!spacecoll:example.org": map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{"type": "m.room.name", "state_key": "", "content": map[string]any{"name": "coll-alerts"}},
						},
					},
				},
				"!uncached:example.org": map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{"type": "m.room.name", "state_key": "", "content": map[string]any{"name": "raw-noise"}},
						},
					},
				},
				"!dmbot:example.org": map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{"type": "m.room.member", "state_key": "@alice:example.org", "sender": "@alice:example.org", "content": map[string]any{"membership": "join"}},
							{"type": "m.room.member", "state_key": "@ci-bot:other.org", "sender": "@ci-bot:other.org", "content": map[string]any{"membership": "join", "displayname": "CI Bot"}},
						},
					},
				},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/send/m.room.message/") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"event_id":"$sent-1"}`))

			return true
		}

		return false
	})

	m.cfg = loadTestConfig(t, tomlCfg)
	m.pendingSends = make(map[string]int)
	m.msgLastSentCache, _ = lru.New[string, string](16)
	m.nickCache, _ = lru.New[string, id.UserID](32)
	m.msgParentCache.Add("$parent1", " (re @alice: hello)")
	m.msgTextCache.Add("$pin1", "pinned text")
	m.roomNames = map[id.RoomID]roomName{
		"!spaceroom:example.org": {base: "alerts", name: "alerts"},
		"!spacecoll:example.org": {base: "coll-alerts", name: "coll-alerts-9999"},
		"!basecoll:example.org":  {base: "dup-base", name: "dup-base-1234"},
	}

	prevLogger := logger
	logBuf := &bytes.Buffer{}

	testLog := newLogger()
	testLog.Logger.SetOutput(logBuf)
	testLog.Logger.SetLevel(logrus.DebugLevel)
	logger = testLog

	t.Cleanup(func() {
		logger = prevLogger
	})

	return m, logBuf, cleanup
}

func TestMatrixLogExcludeRealCreateUserAndSpaces(t *testing.T) {
	m, logBuf, cleanup := newMatrixLogExcludeFixture(t, `
[matrix]
LogExcludeUsers = ["@ci-bot:other.org"]
LogExcludeChannels = ["#eng/alerts", "#eng/alias-alerts/example.org", "#eng/coll-alerts", "#dup-base", "#raw-noise", "!dmbot:example.org"]
`)
	defer cleanup()

	// Real createUser produces Nick="ci-bot[other.org]", User="~ci-bot/other.org", Ident="ci-bot".
	// It must match "@ci-bot:other.org" while "@ci-bot:corp.org" (same bare Ident) must NOT collide.
	excludedBot := m.createUser("@ci-bot:other.org")
	otherServerBot := m.createUser("@ci-bot:corp.org")

	assert.True(t, m.isLogExcludedUserInfo(excludedBot))
	assert.True(t, m.isLogExcludedRoomEvent("@ci-bot:other.org", excludedBot, false, "!normal:example.org"))
	assert.False(t, m.isLogExcludedUserInfo(otherServerBot))
	assert.False(t, m.isLogExcludedRoomEvent("@ci-bot:corp.org", otherServerBot, false, "!normal:example.org"))

	// Space-prefixed room, uncached canonical-alias room in a Space (info.Name has leading '#'),
	// collision-suffixed room in a Space (rn.base), rn.base, and uncached mc.Room fallback all match;
	// 1:1 DM room ID is never excluded by LogExcludeChannels.
	assert.True(t, m.isLogExcludedRoom("!spaceroom:example.org"))
	assert.True(t, m.isLogExcludedRoom("!spacealias:example.org"))
	assert.True(t, m.isLogExcludedRoom("!spacecoll:example.org"))
	assert.True(t, m.isLogExcludedRoom("!basecoll:example.org"))
	assert.True(t, m.isLogExcludedRoom("!uncached:example.org"))
	assert.False(t, m.isLogExcludedRoom("!dmbot:example.org"))

	// handlePin in an excluded room suppresses addParentMsg debug log while still emitting the event.
	m.msgThreadRootCache.Add("$pin1", "$parent1")
	m.handlePin(&matrixclient.PinChange{
		RoomID:  "!spaceroom:example.org",
		EventID: "$pin1",
		Sender:  "@bob:example.org",
		Pinned:  true,
	}, false, "")
	assert.Empty(t, logBuf.String())
	<-m.eventChan
}

func TestMatrixLogExcludeUncachedUnnamedRoomNoSideEffects(t *testing.T) {
	syncPayload := map[string]any{
		"next_batch": "s2",
		"rooms": map[string]any{
			"join": map[string]any{
				"!unnamed-room:example.org": map[string]any{
					"state": map[string]any{
						"events": []map[string]any{
							{"type": "m.room.member", "state_key": "@alice:example.org", "sender": "@alice:example.org", "content": map[string]any{"membership": "join"}},
						},
					},
				},
			},
		},
	}

	var stateHits atomic.Int32

	m, cleanup := newTestMatrixWithSync(t, syncPayload, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/state") {
			stateHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))

			return true
		}

		return false
	})
	defer cleanup()

	m.cfg = loadTestConfig(t, `
[matrix]
LogExcludeChannels = ["#unnamed-unnamed-"]
`)

	m.mc.SetLogLevel("debug")
	stateHits.Store(0)

	// Calling IsLogExcludedChannelID on an uncached, unnamed room must use GetCachedRoomName
	// (matching "#unnamed-unnamed-") without issuing additional /state requests.
	assert.True(t, m.IsLogExcludedChannelID("!unnamed-room:example.org"))
	assert.Zero(t, stateHits.Load())

	// Empty LogExcludeUsers fast path in isLogExcludedUserInfo returns false cleanly.
	assert.False(t, m.isLogExcludedUserInfo(&bridge.UserInfo{Nick: "alice", User: "~alice/example.org", Ident: "alice", Host: "example.org"}))
}

func TestMatrixRoomProgressForgetAndRejoinDoesNotUnderflow(t *testing.T) {
	const roomID = id.RoomID("!r-rejoin:example.org")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	m := &Matrix{
		ctx:          ctx,
		cancel:       cancel,
		eventQueue:   make(chan *queuedEvent, 4),
		roomProgress: make(map[id.RoomID]*roomProgress),
	}

	// Enqueue pre-leave event E1.
	m.enqueueEvent(&matrixclient.Edit{RoomID: roomID, EventID: "$e1"})

	q1 := <-m.eventQueue

	// User parts room while E1 is still queued, then rejoins and receives E2.
	m.forgetRoom(roomID)
	m.enqueueEvent(&matrixclient.Edit{RoomID: roomID, EventID: "$e2"})

	q2 := <-m.eventQueue

	// Draining pre-leave E1 must NOT decrement the new post-rejoin roomProgress.
	m.eventHandled(q1)

	m.roomProgressMu.Lock()
	assert.Equal(t, 1, m.roomProgress[roomID].pending)
	m.roomProgressMu.Unlock()

	// Draining E2 brings pending cleanly to 0 (never -1).
	m.eventHandled(q2)

	m.roomProgressMu.Lock()
	assert.Equal(t, 0, m.roomProgress[roomID].pending)
	assert.Equal(t, id.EventID("$e2"), m.roomProgress[roomID].delivered)
	m.roomProgressMu.Unlock()

	// Full-queue cancellation after forgetRoom must NOT recreate roomProgress with pending=-1.
	mFull := &Matrix{
		ctx:          ctx,
		cancel:       cancel,
		eventQueue:   make(chan *queuedEvent, 1),
		roomProgress: make(map[id.RoomID]*roomProgress),
	}
	mFull.eventQueue <- &queuedEvent{}

	done := make(chan struct{})

	go func() {
		defer close(done)

		mFull.enqueueEvent(&matrixclient.Edit{RoomID: roomID, EventID: "$e3"})
	}()

	assert.Eventually(t, func() bool {
		mFull.roomProgressMu.Lock()
		defer mFull.roomProgressMu.Unlock()

		return mFull.roomProgress[roomID] != nil
	}, time.Second, 5*time.Millisecond)

	mFull.forgetRoom(roomID)
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("enqueueEvent did not unblock on ctx cancel")
	}

	mFull.roomProgressMu.Lock()
	assert.NotContains(t, mFull.roomProgress, roomID)
	mFull.roomProgressMu.Unlock()
}

func TestMatrixHandleMessageCaptionBeforeFile(t *testing.T) {
	syncPayload := map[string]any{
		"next_batch": "s1",
		"rooms": map[string]any{
			"join": map[string]any{
				"!room-files:example.org": map[string]any{},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, nil)
	defer cleanup()

	// Captioned media message emits text (channel_message) BEFORE attachment (file).
	m.handleMessage(&matrixclient.Message{
		RoomID:    "!room-files:example.org",
		EventID:   "$cap1",
		Sender:    "@bob:example.org",
		Text:      "deploy artifact caption",
		FileName:  "artifact.tar.gz",
		URL:       id.ContentURIString("mxc://example.org/artifact"),
		Info:      &event.FileInfo{Size: 4096},
		Timestamp: 1700000000000,
	}, false, false, "")

	ev1 := <-m.eventChan
	ev2 := <-m.eventChan

	assert.Equal(t, "channel_message", ev1.Type)
	assert.Equal(t, "file_event", ev2.Type)

	// Uncaptioned media message (Text == FileName) emits only the file event.
	m.handleMessage(&matrixclient.Message{
		RoomID:    "!room-files:example.org",
		EventID:   "$nocap1",
		Sender:    "@bob:example.org",
		Text:      "photo.png",
		FileName:  "photo.png",
		URL:       id.ContentURIString("mxc://example.org/photo"),
		Info:      &event.FileInfo{Size: 2048},
		Timestamp: 1700000001000,
	}, false, false, "")

	ev3 := <-m.eventChan
	assert.Equal(t, "file_event", ev3.Type)
	assert.Empty(t, m.eventChan)
}

func TestMatrixRedactMessageLogs(t *testing.T) {
	const (
		sampleReply = " (re @alice: private matrix parent)"
		sampleBody  = "top-private-matrix-body"
		sampleErr   = "matrix homeserver leaked: confidential room"
	)

	m, logBuf, cleanup := newMatrixLogExcludeFixture(t, "RedactMessageLogs = \"content\"\n")
	defer cleanup()

	logger.Logger.SetLevel(logrus.DebugLevel)

	// 1. addParentMsg redacts cached reply text while preserving event ID metadata.
	m.msgParentCache.Add(id.EventID("$parent-red"), sampleReply)

	out, err := m.addParentMsg(t.Context(), "!ops:example.org", "$parent-red", "hello", 0, "@", false)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "hello"+sampleReply, out)
	assert.NotContains(t, logBuf.String(), "private matrix parent")
	assert.Contains(t, logBuf.String(), "$parent-red")
	assert.Contains(t, logBuf.String(), "[redacted,")

	// 2. MsgUserThread, MsgUserQuote, and sendLogErr redact sensitive payloads.
	logBuf.Reset()

	_, threadErr := m.MsgUserThread(t.Context(), "unknown-user", "$root1", sampleBody)
	if threadErr == nil {
		t.Fatal("expected error for unknown user in MsgUserThread")
	}

	_, _, quoteErr := m.MsgUserQuote(t.Context(), "unknown-user", "$root1", "$quote1", true, sampleBody)
	if quoteErr == nil {
		t.Fatal("expected error for unknown user in MsgUserQuote")
	}

	m.sendLogErr("sending message", errors.New(sampleErr))

	logs := logBuf.String()
	assert.NotContains(t, logs, sampleBody)
	assert.NotContains(t, logs, sampleErr)
	assert.Contains(t, logs, "[redacted,")

	// 3. Disabled mode keeps verbatim logs.
	logBuf.Reset()

	m.cfg = loadTestConfig(t, "RedactMessageLogs = \"off\"\n")
	_, _ = m.MsgUserThread(t.Context(), "unknown-user", "$root1", sampleBody)
	m.sendLogErr("sending message", errors.New(sampleErr))

	plainLogs := logBuf.String()
	assert.Contains(t, plainLogs, sampleBody)
	assert.Contains(t, plainLogs, sampleErr)
}
