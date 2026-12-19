package matrix

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/matrixclient"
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
