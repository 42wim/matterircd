package msteams

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/msteamsclient"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func TestEncodeDecodeTeamsIDRoundTrip(t *testing.T) {
	for _, convID := range []string{
		"19:meeting_abc1234567890@thread.v2",
		strings.Repeat("long-conv-id-", 15),
	} {
		const msgID = "1712345678901"

		enc := encodeTeamsID(convID, msgID)
		assert.Len(t, enc, teamsIDEncodedLn)

		gotID, gotFP, ok := decodeTeamsID(enc)
		assert.True(t, ok)
		assert.Equal(t, msgID, gotID)
		assert.Equal(t, convFingerprint(convID), gotFP)

		// Uppercase + surrounding spaces decode identically.
		gotUpperID, gotUpperFP, okUpper := decodeTeamsID("  " + strings.ToUpper(enc) + " ")
		assert.True(t, okUpper)
		assert.Equal(t, msgID, gotUpperID)
		assert.Equal(t, gotFP, gotUpperFP)
	}

	_, _, ok := decodeTeamsID("short")
	assert.False(t, ok)
}

func TestHasMSTeamsBroadcastMention(t *testing.T) {
	assert.False(t, hasMSTeamsBroadcastMention(nil, "plain message without at-sign"))
	assert.False(t, hasMSTeamsBroadcastMention(nil, "email user@example.com"))
	assert.True(t, hasMSTeamsBroadcastMention(nil, "hello @everyone please review"))
	assert.True(t, hasMSTeamsBroadcastMention(nil, "@Channel update"))
	assert.True(t, hasMSTeamsBroadcastMention([]msteamsclient.Mention{{Type: "Everyone"}}, "no at-sign"))
}

func BenchmarkEncodeDecodeTeamsID(b *testing.B) {
	const (
		convID = "19:meeting_abc1234567890@thread.v2"
		msgID  = "1712345678901"
	)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		enc := encodeTeamsID(convID, msgID)
		_, _, _ = decodeTeamsID(enc)
	}
}

func BenchmarkHasMSTeamsBroadcastMentionPlain(b *testing.B) {
	const text = "Hey team, the deployment completed cleanly with zero errors."

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = hasMSTeamsBroadcastMention(nil, text)
	}
}

func loadTestMSTeamsConfig(t *testing.T) *config.Config {
	t.Helper()

	return loadTestMSTeamsConfigWithTOML(t, "")
}

func loadTestMSTeamsConfigWithTOML(t *testing.T, tomlContent string) *config.Config {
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

func TestMSTeamsGetSyncReplayEventsReusesPrefetchAndSkipsQuiet(t *testing.T) {
	const (
		myMRI       = "8:live:me"
		peerMRI     = "8:live:peer"
		dmPrefetch  = "19:dm-prefetch@thread.v2"
		quietConv   = "19:quiet-conv@thread.v2"
		activeConv  = "19:active-conv@thread.v2"
		unknownConv = "48:notes"
		sinceMS     = int64(1700002000000)
	)

	var (
		mu       sync.Mutex
		msgCalls = make(map[string]int)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.URL.Path == "/v1/users/ME/conversations":
			encErr := json.NewEncoder(w).Encode(map[string]any{
				"conversations": []map[string]any{
					{
						"id":          dmPrefetch,
						"properties":  map[string]any{"oneOnOne": "true"},
						"lastMessage": map[string]any{"composetime": "2023-11-14T22:50:00.000Z"},
					},
					{
						"id":          quietConv,
						"properties":  map[string]any{"oneOnOne": "true"},
						"lastMessage": map[string]any{"composetime": "2023-11-14T22:00:00.000Z"},
					},
					{
						"id":          activeConv,
						"properties":  map[string]any{"oneOnOne": "true"},
						"lastMessage": map[string]any{"composetime": "2023-11-14T23:00:00.000Z"},
					},
					{
						"id": unknownConv,
					},
				},
			})
			if encErr != nil {
				http.Error(w, encErr.Error(), http.StatusInternalServerError)
			}
		case r.URL.Path == "/v1/threads/"+dmPrefetch:
			_, _ = w.Write([]byte(`{"members":[{"id":"` + myMRI + `"},{"id":"` + peerMRI + `"}]}`))
		case strings.HasPrefix(r.URL.Path, "/v1/users/ME/conversations/") && strings.HasSuffix(r.URL.Path, "/messages"):
			convID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/users/ME/conversations/"), "/messages")

			mu.Lock()
			msgCalls[convID]++
			mu.Unlock()

			switch convID {
			case dmPrefetch:
				_, _ = w.Write([]byte(`{"messages":[{"id":"1700003000000","messagetype":"Text","from":"https://x/users/` + peerMRI + `","imdisplayname":"Peer User","composetime":"2023-11-14T22:50:00.000Z","content":"hello after since"},{"id":"1700001000000","messagetype":"Text","from":"https://x/users/` + peerMRI + `","imdisplayname":"Peer User","composetime":"2023-11-14T22:16:40.000Z","content":"old before since"}]}`))
			case activeConv:
				_, _ = w.Write([]byte(`{"messages":[{"id":"1700003600000","messagetype":"Text","from":"https://x/users/` + peerMRI + `","imdisplayname":"Peer User","composetime":"2023-11-14T23:00:00.000Z","content":"active msg"}]}`))
			default:
				_, _ = w.Write([]byte(`{"messages":[]}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountPersonal,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
			AccountType:      msteamsclient.AccountPersonal,
			SkypeToken:       "mock-token",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          myMRI,
			DisplayName:      "Me",
		},
	})

	ctx := context.Background()

	err := mc.Authenticate(ctx)
	if err != nil {
		t.Fatalf("Authenticate failed: %v", err)
	}

	err = mc.UpdateChannels(ctx)
	if err != nil {
		t.Fatalf("UpdateChannels failed: %v", err)
	}

	msgParentCache, _ := lru.New[string, CachedPost](16)
	msgLastSentCache, _ := lru.New[string, string](16)
	msgConvCache, _ := lru.New[string, string](16)
	m := &MSTeams{
		mc:               mc,
		cfg:              loadTestMSTeamsConfig(t),
		msgParentCache:   msgParentCache,
		msgLastSentCache: msgLastSentCache,
		msgConvCache:     msgConvCache,
		chanByID:         make(map[string]string),
		idByChan:         make(map[string]string),
		nickByMRI:        make(map[string]string),
		mriByNick:        make(map[string]string),
	}

	// Simulate login DM peer resolution (fetches /messages once for dmPrefetch).
	m.resolveUnnamedDMPeers(ctx, []*msteamsclient.Conversation{mc.GetChannel(dmPrefetch)})

	mu.Lock()
	assert.Equal(t, 1, msgCalls[dmPrefetch])
	mu.Unlock()

	// Startup sync reuses the prefetched messages (0 extra HTTP calls) and filters > since.
	dmEvents := m.GetSyncReplayEvents(ctx, dmPrefetch, sinceMS, false)
	assert.Len(t, dmEvents, 1)

	// Quiet conversation with LastPostAt <= since skips /messages on initial sync.
	quietEvents := m.GetSyncReplayEvents(ctx, quietConv, sinceMS, false)
	assert.NotNil(t, quietEvents)
	assert.Empty(t, quietEvents)

	// Active conversation and unknown-LastPostAt conversation fetch /messages.
	activeEvents := m.GetSyncReplayEvents(ctx, activeConv, sinceMS, false)
	assert.Len(t, activeEvents, 1)

	unknownEvents := m.GetSyncReplayEvents(ctx, unknownConv, sinceMS, false)
	assert.NotNil(t, unknownEvents)
	assert.Empty(t, unknownEvents)

	mu.Lock()
	assert.Equal(t, 1, msgCalls[dmPrefetch])
	assert.Equal(t, 0, msgCalls[quietConv])
	assert.Equal(t, 1, msgCalls[activeConv])
	assert.Equal(t, 1, msgCalls[unknownConv])
	mu.Unlock()

	// Reconnect and explicit manual GetReplayEvents still hit /messages.
	_ = m.GetSyncReplayEvents(ctx, quietConv, sinceMS, true)
	_ = m.GetReplayEvents(ctx, dmPrefetch, sinceMS)

	mu.Lock()
	assert.Equal(t, 1, msgCalls[quietConv])
	assert.Equal(t, 2, msgCalls[dmPrefetch])
	mu.Unlock()
}

func TestMSTeamsPrefetchIncompleteOrZeroCreateAtFallsBack(t *testing.T) {
	const (
		myMRI    = "8:live:me"
		peerMRI  = "8:live:peer"
		dmConvID = "19:dm-partial@thread.v2"
		sinceMS  = int64(1700001000000)
	)

	var (
		mu       sync.Mutex
		msgCalls int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.URL.Path == "/v1/threads/"+dmConvID:
			_, _ = w.Write([]byte(`{"members":[{"id":"` + myMRI + `"},{"id":"` + peerMRI + `"}]}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			mu.Lock()
			msgCalls++
			call := msgCalls
			mu.Unlock()

			// Page 2 fails after page 1 drops a ThreadActivity item and yields 1 text item (> since).
			if call == 1 {
				encErr := json.NewEncoder(w).Encode(map[string]any{
					"messages": []map[string]any{
						{
							"id":          "1700001800000",
							"messagetype": "ThreadActivity/TopicUpdate",
							"composetime": "2023-11-14T22:43:20.000Z",
						},
						{
							"id":            "1700002200000",
							"messagetype":   "Text",
							"from":          "https://x/users/" + peerMRI,
							"imdisplayname": "Peer User",
							"composetime":   "2023-11-14T22:50:00.000Z",
							"content":       "newest",
						},
					},
					"_metadata": map[string]any{
						"backwardLink": "http://" + r.Host + "/v1/users/ME/conversations/" + dmConvID + "/messages?syncState=page2",
					},
				})
				if encErr != nil {
					http.Error(w, encErr.Error(), http.StatusInternalServerError)
				}

				return
			}

			if r.URL.Query().Get("syncState") == "page2" {
				w.WriteHeader(http.StatusBadRequest)

				return
			}

			encErr := json.NewEncoder(w).Encode(map[string]any{
				"messages": []map[string]any{
					{
						"id":            "1700001600000",
						"messagetype":   "Text",
						"from":          "https://x/users/" + peerMRI,
						"imdisplayname": "Peer User",
						"composetime":   "2023-11-14T22:40:00.000Z",
						"content":       "older",
					},
				},
			})
			if encErr != nil {
				http.Error(w, encErr.Error(), http.StatusInternalServerError)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountPersonal,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
			AccountType:      msteamsclient.AccountPersonal,
			SkypeToken:       "mock-token",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          myMRI,
			DisplayName:      "Me",
		},
	})

	ctx := context.Background()

	err := mc.Authenticate(ctx)
	if err != nil {
		t.Fatalf("Authenticate failed: %v", err)
	}

	msgParentCache, _ := lru.New[string, CachedPost](16)
	msgLastSentCache, _ := lru.New[string, string](16)
	msgConvCache, _ := lru.New[string, string](16)
	m := &MSTeams{
		mc:               mc,
		cfg:              loadTestMSTeamsConfig(t),
		msgParentCache:   msgParentCache,
		msgLastSentCache: msgLastSentCache,
		msgConvCache:     msgConvCache,
		chanByID:         make(map[string]string),
		idByChan:         make(map[string]string),
		nickByMRI:        make(map[string]string),
		mriByNick:        make(map[string]string),
	}

	m.resolveUnnamedDMPeers(ctx, []*msteamsclient.Conversation{{ID: dmConvID, Type: msteamsclient.ConversationDM, LastPostAt: 1700003000000}})

	// Because prefetch is not marked complete, GetSyncReplayEvents must fall back to /messages.
	evs := m.GetSyncReplayEvents(ctx, dmConvID, sinceMS, false)
	assert.Len(t, evs, 1)

	mu.Lock()
	assert.Equal(t, 3, msgCalls)
	mu.Unlock()

	// Zero CreateAt with incomplete prefetch must not reuse the slice either.
	m.storePrefetchedMessages(dmConvID, []*msteamsclient.ChatMessage{{ID: "zero-ts"}}, false)

	reused, ok := m.replayPrefetchedMessages(ctx, dmConvID, sinceMS)
	assert.False(t, ok)
	assert.Nil(t, reused)
}

func TestMSTeamsPrefetchCompleteShortDMReusedWhenNewerThanSince(t *testing.T) {
	const (
		myMRI    = "8:live:me"
		peerMRI  = "8:live:peer"
		dmConvID = "19:dm-short-complete@thread.v2"
		sinceMS  = int64(1700001000000)
	)

	var (
		mu       sync.Mutex
		msgCalls int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.URL.Path == "/v1/threads/"+dmConvID:
			_, _ = w.Write([]byte(`{"members":[{"id":"` + myMRI + `"},{"id":"` + peerMRI + `"}]}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			mu.Lock()
			msgCalls++
			mu.Unlock()

			// No backwardLink and < limit: GetMessagesWithStatus reports complete == true.
			encErr := json.NewEncoder(w).Encode(map[string]any{
				"messages": []map[string]any{
					{
						"id":            "1700002200000",
						"messagetype":   "Text",
						"from":          "https://x/users/" + peerMRI,
						"imdisplayname": "Peer User",
						"composetime":   "2023-11-14T22:50:00.000Z",
						"content":       "only message",
					},
				},
			})
			if encErr != nil {
				http.Error(w, encErr.Error(), http.StatusInternalServerError)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountPersonal,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
			AccountType:      msteamsclient.AccountPersonal,
			SkypeToken:       "mock-token",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          myMRI,
			DisplayName:      "Me",
		},
	})

	ctx := context.Background()

	err := mc.Authenticate(ctx)
	if err != nil {
		t.Fatalf("Authenticate failed: %v", err)
	}

	msgParentCache, _ := lru.New[string, CachedPost](16)
	msgLastSentCache, _ := lru.New[string, string](16)
	msgConvCache, _ := lru.New[string, string](16)
	m := &MSTeams{
		mc:               mc,
		cfg:              loadTestMSTeamsConfig(t),
		msgParentCache:   msgParentCache,
		msgLastSentCache: msgLastSentCache,
		msgConvCache:     msgConvCache,
		chanByID:         make(map[string]string),
		idByChan:         make(map[string]string),
		nickByMRI:        make(map[string]string),
		mriByNick:        make(map[string]string),
	}

	m.resolveUnnamedDMPeers(ctx, []*msteamsclient.Conversation{{ID: dmConvID, Type: msteamsclient.ConversationDM, LastPostAt: 1700002200000}})

	// Because GetMessagesWithStatus reported complete == true, GetSyncReplayEvents
	// reuses the prefetch with 0 extra HTTP calls even though CreateAt > sinceMS.
	evs := m.GetSyncReplayEvents(ctx, dmConvID, sinceMS, false)
	assert.Len(t, evs, 1)

	mu.Lock()
	assert.Equal(t, 1, msgCalls)
	mu.Unlock()
}

func TestMSTeamsBuildReactionReplySuffixSkipsWhenHidden(t *testing.T) {
	m := &MSTeams{}
	rc := &config.RuntimeConfig{}
	rc.MSTeams.HideReactions = true
	rc.MSTeams.ShowOwnReactions = true

	parentUser, suffix := m.buildReactionReplySuffix(t.Context(), "19:chan@thread.tacv2", "1700000000100", "msg-1", &msteamsclient.ChatMessage{ContentText: "hello"}, rc)
	assert.Nil(t, parentUser)
	assert.Empty(t, suffix)
}

func TestMSTeamsClientAuthExpiredHandling(t *testing.T) {
	t.Run("Login returns ErrAuthExpired when UpdateChannels hits 401 without refresh token", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		t.Cleanup(srv.Close)

		mc := msteamsclient.New(msteamsclient.Credentials{
			AccountType:    msteamsclient.AccountPersonal,
			ChatServiceURL: srv.URL,
			TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
				AccountType:      msteamsclient.AccountPersonal,
				SkypeToken:       "mock-token",
				SkypeTokenExpiry: time.Now().Add(time.Hour),
				UserMRI:          "8:live:me",
				DisplayName:      "Me",
				Endpoints: msteamsclient.RegionEndpoints{
					ChatService: srv.URL,
					Substrate:   srv.URL,
				},
			},
		})
		mc.DisableTrouter = true

		err := mc.Login(t.Context())
		if !errors.Is(err, msteamsclient.ErrAuthExpired) {
			t.Fatalf("expected ErrAuthExpired from Login, got %v", err)
		}

		assert.False(t, mc.Connected())
		assert.False(t, mc.WsConnected())
	})

	t.Run("skypetoken-only SearchMessages fails fast without expiring active session", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/conversations") {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"conversations":[]}`))

				return
			}

			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		mc := msteamsclient.New(msteamsclient.Credentials{
			AccountType:    msteamsclient.AccountPersonal,
			ChatServiceURL: srv.URL,
			TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
				AccountType:      msteamsclient.AccountPersonal,
				SkypeToken:       "mock-token",
				SkypeTokenExpiry: time.Now().Add(time.Hour),
				UserMRI:          "8:live:me",
				DisplayName:      "Me",
				Endpoints: msteamsclient.RegionEndpoints{
					ChatService: srv.URL,
					Substrate:   srv.URL,
				},
			},
		})
		mc.DisableTrouter = true

		var disconnectErr error

		mc.OnWsDisconnect = func(err error) {
			disconnectErr = err
		}

		err := mc.Login(t.Context())
		if err != nil {
			t.Fatalf("Login failed: %v", err)
		}

		assert.True(t, mc.Connected())

		start := time.Now()

		_, err = mc.SearchMessages(t.Context(), "hello", 5)
		if err == nil {
			t.Fatal("expected error from SearchMessages without refresh token")
		}

		if errors.Is(err, msteamsclient.ErrAuthExpired) {
			t.Fatalf("expected non-ErrAuthExpired error from SearchMessages, got %v", err)
		}

		// Must fail immediately without retrying 6 times with 15s total backoff.
		assert.Less(t, time.Since(start), 2*time.Second)

		if disconnectErr != nil {
			t.Fatalf("expected no OnWsDisconnect callback, got %v", disconnectErr)
		}

		assert.True(t, mc.Connected())
	})

	t.Run("skypetoken-only work Login ignores optional authSkypeAndBearer 401", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/conversations") {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"conversations":[]}`))

				return
			}

			// Simulate optional CSA/profile endpoints rejecting missing Bearer token with 401.
			w.WriteHeader(http.StatusUnauthorized)
		}))
		t.Cleanup(srv.Close)

		mc := msteamsclient.New(msteamsclient.Credentials{
			AccountType:    msteamsclient.AccountWork,
			ChatServiceURL: srv.URL,
			TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
				AccountType:      msteamsclient.AccountWork,
				SkypeToken:       "mock-token",
				SkypeTokenExpiry: time.Now().Add(time.Hour),
				UserMRI:          "8:orgid:me",
				DisplayName:      "Me",
				Endpoints: msteamsclient.RegionEndpoints{
					ChatService: srv.URL,
					ChatsvcAgg:  srv.URL,
				},
			},
		})
		mc.DisableTrouter = true

		var disconnectErr error

		mc.OnWsDisconnect = func(err error) {
			disconnectErr = err
		}

		err := mc.Login(t.Context())
		if err != nil {
			t.Fatalf("Login failed on optional CSA 401: %v", err)
		}

		if disconnectErr != nil {
			t.Fatalf("expected no OnWsDisconnect callback, got %v", disconnectErr)
		}

		assert.True(t, mc.Connected())
	})

	t.Run("shouldRetryHTTP triggers handleSessionExpired without retrying on skypetoken 401", func(t *testing.T) {
		var convCalls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if convCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"conversations":[]}`))

				return
			}

			w.WriteHeader(http.StatusUnauthorized)
		}))
		t.Cleanup(srv.Close)

		mc := msteamsclient.New(msteamsclient.Credentials{
			AccountType:    msteamsclient.AccountPersonal,
			ChatServiceURL: srv.URL,
			TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
				AccountType:      msteamsclient.AccountPersonal,
				SkypeToken:       "mock-token",
				SkypeTokenExpiry: time.Now().Add(time.Hour),
				UserMRI:          "8:live:me",
				DisplayName:      "Me",
				Endpoints: msteamsclient.RegionEndpoints{
					ChatService: srv.URL,
				},
			},
		})
		mc.DisableTrouter = true

		var disconnectErr error

		mc.OnWsDisconnect = func(err error) {
			disconnectErr = err
		}

		err := mc.Login(t.Context())
		if err != nil {
			t.Fatalf("Login failed: %v", err)
		}

		assert.True(t, mc.Connected())

		start := time.Now()
		err = mc.UpdateChannels(t.Context())

		if !errors.Is(err, msteamsclient.ErrAuthExpired) {
			t.Fatalf("expected ErrAuthExpired from UpdateChannels, got %v", err)
		}

		// Must fail immediately instead of retrying 6 times with 15s total backoff.
		assert.Less(t, time.Since(start), 2*time.Second)

		if !errors.Is(disconnectErr, msteamsclient.ErrAuthExpired) {
			t.Fatalf("expected OnWsDisconnect ErrAuthExpired, got %v", disconnectErr)
		}

		assert.False(t, mc.Connected())
		assert.False(t, mc.WsConnected())
	})
}

func TestMSTeamsBuildClientCredentialsClearsStaleTokenState(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "tokens.json")

	saved := &msteamsclient.TokenState{ //nolint:gosec // test fixture
		AccountType:  msteamsclient.AccountWork,
		TenantID:     "tenant-a",
		RefreshToken: "stale-refresh",
		SkypeToken:   "stale-skype",
	}

	raw, err := json.Marshal(saved) //nolint:gosec // test fixture
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(tokenFile, raw, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	rc := &config.RuntimeConfig{}
	rc.MSTeams.TokenSaveFile = tokenFile
	rc.MSTeams.AccountType = "auto"

	// Same account/no token override preserves saved TokenState.
	got := buildClientCredentials(rc, bridge.Credentials{})
	assert.NotNil(t, got.TokenState)

	// Switching AccountType clears stale TokenState.
	got = buildClientCredentials(rc, bridge.Credentials{Server: "personal"})
	assert.Nil(t, got.TokenState)
	assert.Equal(t, msteamsclient.AccountPersonal, got.AccountType)

	// Switching TenantID clears stale TokenState.
	got = buildClientCredentials(rc, bridge.Credentials{Server: "tenant-b"})
	assert.Nil(t, got.TokenState)
	assert.Equal(t, "tenant-b", got.TenantID)

	// Passing an explicit token via default Login clears stale TokenState.
	got = buildClientCredentials(rc, bridge.Credentials{Token: "eyJfresh-skype-token"}) //nolint:gosec // test fixture
	assert.Nil(t, got.TokenState)
	assert.Equal(t, "eyJfresh-skype-token", got.SkypeToken)
}

func TestMSTeamsHandlePostDeletedDoesNotMutateSharedPost(t *testing.T) {
	parentCache, _ := lru.New[string, CachedPost](16)
	convCache, _ := lru.New[string, string](16)
	evCh := make(chan *bridge.Event, 4)

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	mc := msteamsclient.New(msteamsclient.Credentials{AccountType: msteamsclient.AccountWork})
	m := &MSTeams{
		mc:             mc,
		cfg:            cfg,
		ctx:            t.Context(),
		eventChan:      evCh,
		msgParentCache: parentCache,
		msgConvCache:   convCache,
	}

	convID := "19:alice_bob@unq.gbl.spaces"
	assert.Equal(t, channelTypeDirect, m.bridgeChannelType(convID))

	encodedID := encodeTeamsID(convID, "1700000001")
	parentCache.Add(encodedID, CachedPost{ReplyMsg: "cached deleted body"})

	sharedPost := &msteamsclient.ChatMessage{
		ID:             "1700000001",
		ConversationID: convID,
		FromMRI:        "8:orgid:alice",
		DisplayName:    "Alice",
		ContentText:    "",
	}

	m.handlePostDeleted(&msteamsclient.Message{Post: sharedPost})

	// Shared pointer must remain unmodified.
	assert.Empty(t, sharedPost.ContentText)

	select {
	case ev := <-evCh:
		dm, ok := ev.Data.(*bridge.DirectMessageEvent)
		if !ok {
			t.Fatalf("expected DirectMessageEvent for uncached @unq.gbl.spaces DM, got %T", ev.Data)
		}

		assert.Contains(t, dm.Text, "cached deleted body")
	default:
		t.Fatal("expected post_deleted event")
	}
}

func TestMSTeamsThreadMethodsUnwrapReplyIDToRoot(t *testing.T) {
	const (
		convID   = "19:teamchan@thread.tacv2"
		rootID   = "1700000000100"
		replyID  = "1700000000200"
		newMsgID = "1700000000300"
	)

	var (
		mu              sync.Mutex
		postedRootPaths []string
		getThreadPaths  []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/messages/"+replyID):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             replyID,
				"content":        "a reply",
				"messagetype":    "RichText/Html",
				"conversationid": convID + ";messageid=" + rootID,
			})
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/messages"):
			mu.Lock()

			postedRootPaths = append(postedRootPaths, r.URL.Path)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"OriginalArrivalTime": int64(1700000000300)})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/messages"):
			mu.Lock()

			getThreadPaths = append(getThreadPaths, r.URL.Path)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"messages": []map[string]any{
					{"id": rootID, "content": "root msg", "messagetype": "Text", "from": "8:orgid:alice", "imdisplayname": "Alice"},
					{"id": replyID, "content": "reply msg", "messagetype": "Text", "from": "8:orgid:bob", "imdisplayname": "Bob", "conversationid": convID + ";messageid=" + rootID},
				},
			})
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"conversations":[]}`))
		}
	}))
	t.Cleanup(srv.Close)

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountWork,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
			AccountType:      msteamsclient.AccountWork,
			SkypeToken:       "mock-token",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          "8:orgid:me",
			DisplayName:      "Me",
			Endpoints:        msteamsclient.RegionEndpoints{ChatService: srv.URL},
		},
	})
	mc.DisableTrouter = true

	err := mc.Login(t.Context())
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err = os.WriteFile(cfgPath, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	convCache, _ := lru.New[string, string](16)
	parentCache, _ := lru.New[string, CachedPost](16)
	lastSentCache, _ := lru.New[string, string](16)

	m := &MSTeams{
		mc:               mc,
		cfg:              cfg,
		ctx:              t.Context(),
		msgConvCache:     convCache,
		msgParentCache:   parentCache,
		msgLastSentCache: lastSentCache,
		nickByMRI:        make(map[string]string),
		mriByNick:        make(map[string]string),
		chanByID:         make(map[string]string),
		idByChan:         make(map[string]string),
	}

	encodedReply := encodeTeamsID(convID, replyID)
	m.rememberMessageConv(encodedReply, convID)

	gotID, err := m.MsgChannelThread(t.Context(), convID, encodedReply, "follow-up")
	if err != nil {
		t.Fatalf("MsgChannelThread failed: %v", err)
	}

	assert.Equal(t, encodeTeamsID(convID, newMsgID), gotID)

	events := m.GetPostThread(t.Context(), encodedReply)
	assert.Len(t, events, 2)

	mu.Lock()
	assert.NotEmpty(t, postedRootPaths)
	assert.Contains(t, postedRootPaths[0], ";messageid="+rootID)
	assert.NotEmpty(t, getThreadPaths)
	assert.Contains(t, getThreadPaths[0], ";messageid="+rootID)
	mu.Unlock()
}

func TestMSTeamsTypingCacheBoundedAndConnectedShutdownGuard(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	m := &MSTeams{
		ctx: ctx,
	}

	baseNow := int64(1_700_000_000_000)

	// Debounce within 4s window and bound map size at 256 entries.
	assert.True(t, m.allowTypingSend("#ch-0", baseNow))
	assert.False(t, m.allowTypingSend("#ch-0", baseNow+1000))
	assert.True(t, m.allowTypingSend("#ch-0", baseNow+4000))

	for i := range 300 {
		assert.True(t, m.allowTypingSend(fmt.Sprintf("#ch-%d", i+1), baseNow+5000))
	}

	m.lastTypingMu.Lock()
	assert.LessOrEqual(t, len(m.lastTypingSent), 256)
	m.lastTypingMu.Unlock()

	// EventConnected must not flip connected true after ctx cancellation.
	m.dispatchClientMessage(&msteamsclient.Message{Type: msteamsclient.EventConnected})
	assert.True(t, m.connected.Load())

	cancel()
	m.connected.Store(false)
	m.dispatchClientMessage(&msteamsclient.Message{Type: msteamsclient.EventConnected})
	assert.False(t, m.connected.Load())
}

func TestMSTeamsPR2LogoutOrderingAndConnectedRaceGuard(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"conversations":[]}`))
	}))
	t.Cleanup(srv.Close)

	cfg := loadTestMSTeamsConfig(t)
	evCh := make(chan *bridge.Event, 4)

	var wsConnectCalls, wsDisconnectCalls atomic.Int32

	ctx, cancel := context.WithCancel(t.Context())
	m := &MSTeams{
		cfg:            cfg,
		eventChan:      evCh,
		done:           make(chan struct{}),
		ctx:            ctx,
		cancel:         cancel,
		chanByID:       make(map[string]string),
		idByChan:       make(map[string]string),
		nickByMRI:      make(map[string]string),
		mriByNick:      make(map[string]string),
		lastTypingSent: map[string]int64{"#general": 1},
		convSyncLast:   map[string]time.Time{"19:c@thread.tacv2": time.Now()},
		prefetchedMsgs: map[string]prefetchedConvMsgs{"19:c@thread.tacv2": {}},
	}

	mc := m.buildClient(cfg.Current(), bridge.Credentials{}, func() {
		wsConnectCalls.Add(1)
	}, func(error) {
		wsDisconnectCalls.Add(1)
	}, nil)
	m.mc = mc
	m.connected.Store(true)
	m.wg.Go(m.handleMSTeams)

	err := m.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	assert.False(t, m.Connected())

	select {
	case ev := <-evCh:
		assert.Equal(t, "logout", ev.Type)
	default:
		t.Fatal("expected logout event to be emitted")
	}

	// Late EventConnected / WS callbacks must not flip state or fire after Logout.
	m.handleConnected()
	assert.False(t, m.Connected())

	mc.OnWsConnect()
	mc.OnWsDisconnect(errors.New("late disconnect"))
	assert.Zero(t, wsConnectCalls.Load())
	assert.Zero(t, wsDisconnectCalls.Load())

	m.convSyncMu.Lock()
	assert.Nil(t, m.convSyncLast)
	m.convSyncMu.Unlock()
}

func TestMSTeamsPR2ResolveUserInfoNoCachePoisoningAndMRIValidation(t *testing.T) {
	var (
		profileCalls atomic.Int32
		failProfile  atomic.Bool
	)

	failProfile.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/users/fetchShortProfile") {
			profileCalls.Add(1)

			if failProfile.Load() {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"transient"}`))

				return
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"mri":         "8:orgid:alice",
						"displayName": "Alice Example",
						"email":       "alice@example.com",
					},
				},
			})

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"conversations":[]}`))
	}))
	t.Cleanup(srv.Close)

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountWork,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
			AccountType:      msteamsclient.AccountWork,
			SkypeToken:       "mock-token",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          "8:orgid:me",
			DisplayName:      "Me",
			Endpoints: msteamsclient.RegionEndpoints{
				ChatService: srv.URL,
				MiddleTier:  srv.URL,
			},
		},
	})
	mc.DisableTrouter = true

	err := mc.Login(t.Context())
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	evCh := make(chan *bridge.Event, 4)
	m := &MSTeams{
		mc:        mc,
		cfg:       loadTestMSTeamsConfig(t),
		ctx:       t.Context(),
		eventChan: evCh,
		chanByID:  make(map[string]string),
		idByChan:  make(map[string]string),
		nickByMRI: make(map[string]string),
		mriByNick: make(map[string]string),
	}
	m.connected.Store(true)
	m.initialLoginDone.Store(true)

	// Invalid MRI must not call fetchShortProfile or poison UsersCache.
	assert.Nil(t, m.GetUser(t.Context(), "not-a-valid-mri"))
	assert.Zero(t, profileCalls.Load())
	assert.Nil(t, mc.GetUser("not-a-valid-mri"))

	// Transient ResolveUsers failure must not cache an empty stub.
	stub := m.resolveUserInfo(t.Context(), "8:orgid:alice", "")
	if stub == nil {
		t.Fatal("expected fallback UserInfo on transient failure")
	}

	assert.Nil(t, mc.GetUser("8:orgid:alice"))
	assert.Equal(t, int32(1), profileCalls.Load())
	assert.Empty(t, evCh)

	// Once the server recovers, the next lookup resolves, caches, and emits a
	// UserUpdateEvent so any existing user-<hash> ghost is renamed.
	failProfile.Store(false)

	resolved := m.resolveUserInfo(t.Context(), "8:orgid:alice", "")
	if resolved == nil {
		t.Fatal("expected resolved UserInfo after recovery")
	}

	assert.Equal(t, "alice", resolved.Nick)
	assert.Equal(t, "Alice Example", resolved.Real)
	assert.NotNil(t, mc.GetUser("8:orgid:alice"))
	assert.Equal(t, int32(2), profileCalls.Load())

	select {
	case ev := <-evCh:
		upd, ok := ev.Data.(*bridge.UserUpdateEvent)
		if !ok {
			t.Fatalf("expected UserUpdateEvent, got %T", ev.Data)
		}

		assert.Equal(t, "alice", upd.User.Nick)
	default:
		t.Fatal("expected UserUpdateEvent after transient lookup recovery")
	}
}

func TestMSTeamsPR2EnsureConversationSyncedCooldownAndSkipRemoval(t *testing.T) {
	var convCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/conversations") {
			convCalls.Add(1)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"conversations":[]}`))
	}))
	t.Cleanup(srv.Close)

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountWork,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
			AccountType:      msteamsclient.AccountWork,
			SkypeToken:       "mock-token",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          "8:orgid:me",
			DisplayName:      "Me",
			Endpoints:        msteamsclient.RegionEndpoints{ChatService: srv.URL},
		},
	})
	mc.DisableTrouter = true

	err := mc.Login(t.Context())
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	convCalls.Store(0)

	evCh := make(chan *bridge.Event, 4)
	m := &MSTeams{
		mc:        mc,
		cfg:       loadTestMSTeamsConfig(t),
		ctx:       t.Context(),
		done:      make(chan struct{}),
		eventChan: evCh,
		chanByID:  make(map[string]string),
		idByChan:  make(map[string]string),
		nickByMRI: make(map[string]string),
		mriByNick: make(map[string]string),
	}

	// Member removal must not trigger ensureConversationSynced.
	m.handleMemberChange(&msteamsclient.Message{
		Channel:   "19:removed@thread.tacv2",
		UserID:    "8:orgid:me",
		Members:   []string{"8:orgid:me"},
		Timestamp: time.Now(),
	}, false)
	assert.Zero(t, convCalls.Load())

	// Repeated syncs for an unknown conversation are throttled by cooldown.
	m.ensureConversationSynced(t.Context(), "19:unknown@thread.tacv2")
	m.ensureConversationSynced(t.Context(), "19:unknown@thread.tacv2")
	assert.Equal(t, int32(1), convCalls.Load())

	// allowConvSync re-allows after cooldown and stays bounded at maxConvSyncEntries.
	base := time.Now().Add(time.Minute)
	assert.True(t, m.allowConvSync("19:c0@thread.tacv2", base))
	assert.False(t, m.allowConvSync("19:c0@thread.tacv2", base.Add(convSyncCooldown-time.Second)))
	assert.True(t, m.allowConvSync("19:c0@thread.tacv2", base.Add(convSyncCooldown)))

	for i := range maxConvSyncEntries + 10 {
		assert.True(t, m.allowConvSync(fmt.Sprintf("19:cap-%d@thread.tacv2", i), base.Add(2*convSyncCooldown)))
	}

	m.convSyncMu.Lock()
	assert.LessOrEqual(t, len(m.convSyncLast), maxConvSyncEntries)
	m.convSyncMu.Unlock()
}

func TestMSTeamsPR2ParentPostFallbackAndSafeMentionRewriting(t *testing.T) {
	const (
		convID  = "19:chan@thread.tacv2"
		rootID  = "1700000000100"
		replyID = "1700000000200"
	)

	var getMsgCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/messages/"+rootID) {
			getMsgCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                  rootID,
				"conversationid":      convID,
				"from":                "8:orgid:alice",
				"imdisplayname":       "Alice",
				"messagetype":         "Text",
				"content":             "original root message",
				"originalarrivaltime": rootID,
			})

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"conversations":[]}`))
	}))
	t.Cleanup(srv.Close)

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountWork,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
			AccountType:      msteamsclient.AccountWork,
			SkypeToken:       "mock-token",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          "8:orgid:me",
			DisplayName:      "Me",
			Endpoints:        msteamsclient.RegionEndpoints{ChatService: srv.URL},
		},
	})
	mc.DisableTrouter = true

	err := mc.Login(t.Context())
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	mc.CacheUser(&msteamsclient.User{MRI: "8:orgid:alice", DisplayName: "Alice", Email: "alice@example.com"})
	mc.CacheUser(&msteamsclient.User{MRI: "8:orgid:al", DisplayName: "Al", Email: "al.jones@example.com"})
	mc.CacheUser(&msteamsclient.User{MRI: "8:orgid:alsmith", DisplayName: "Al Smith", Email: "al.smith@example.com"})

	parentCache, _ := lru.New[string, CachedPost](16)
	convCache, _ := lru.New[string, string](16)

	m := &MSTeams{
		mc:             mc,
		cfg:            loadTestMSTeamsConfig(t),
		ctx:            t.Context(),
		msgParentCache: parentCache,
		msgConvCache:   convCache,
		chanByID:       make(map[string]string),
		idByChan:       make(map[string]string),
		nickByMRI:      make(map[string]string),
		mriByNick:      make(map[string]string),
	}
	m.rebuildNames()

	// Reply text falls back to m.mc.GetMessage on msgParentCache miss and caches it.
	encodedRoot := encodeTeamsID(convID, rootID)
	replyPost := &msteamsclient.ChatMessage{
		ID:             replyID,
		ConversationID: convID,
		RootMessageID:  rootID,
		FromMRI:        "8:orgid:al",
		DisplayName:    "Al",
		ContentText:    "sounds good",
	}

	formatted := m.formatIncomingText(t.Context(), replyPost, "posted", encodedRoot, m.cfg.Current())
	assert.Equal(t, "sounds good (re @alice: original root message)", formatted)
	assert.Equal(t, int32(1), getMsgCalls.Load())

	// Reaction parent context hits the newly populated msgParentCache (or falls back when cleared).
	parentCache.Purge()

	parentUser, parentText := m.reactionParentContext(t.Context(), convID, rootID, encodedRoot, nil, 0)
	if parentUser == nil {
		t.Fatal("expected reactionParentContext fallback to resolve parent user")
	}

	assert.Equal(t, "alice", parentUser.Nick)
	assert.Equal(t, "original root message", parentText)

	// Boundary-safe mention rewriting must not corrupt substrings, emails, or longer names,
	// and uncached 8:/28: MRIs must fall back to displayName rather than @user-<hash>.
	mentions := []msteamsclient.Mention{
		{MRI: "8:orgid:al", DisplayName: "Al"},
		{MRI: "8:orgid:alsmith", DisplayName: "Al Smith"},
		{MRI: "8:orgid:uncached-guest", DisplayName: "Bob Guest"},
	}

	got := m.rewriteIncomingMentions("Hi Al Smith and Al, Also ask Bob Guest via email@Al.com or @Alice", mentions)
	assert.Equal(t, "Hi @al.smith and @al.jones, Also ask @bob.guest via email@Al.com or @Alice", got)

	// Dotted/hyphenated nicks (e.g. @al.smith, al-bot, foo.al) must not be corrupted by a shorter mention,
	// while trailing sentence punctuation ("al.") must still rewrite cleanly.
	lowerMentions := []msteamsclient.Mention{
		{MRI: "8:orgid:al", DisplayName: "al"},
		{MRI: "8:orgid:alsmith", DisplayName: "Al Smith"},
	}

	gotLower := m.rewriteIncomingMentions("Hi Al Smith and al. Ping al-bot or foo.al.", lowerMentions)
	assert.Equal(t, "Hi @al.smith and @al.jones. Ping al-bot or foo.al.", gotLower)
}

func TestMSTeamsUserIdentAndHost(t *testing.T) {
	mc := msteamsclient.New(msteamsclient.Credentials{})
	mc.User = &msteamsclient.User{
		MRI:         "8:live:.cid.0123456789abcdef",
		DisplayName: "Test User",
		Email:       "test.user@example.com",
	}

	m := &MSTeams{
		mc:        mc,
		nickByMRI: make(map[string]string),
		mriByNick: make(map[string]string),
	}

	me := m.GetMe()
	assert.Equal(t, "8:live:.cid.0123456789abcdef", me.User)
	assert.Equal(t, "0123456789abcdef", me.Ident)
	assert.Equal(t, "teams.live.com", me.Host)

	orgUser := m.userToUserInfo(&msteamsclient.User{
		MRI:         "8:orgid:11111111-2222-3333-4444-555555555555",
		DisplayName: "Work User",
		Email:       "work.user@example.org",
	})
	assert.Equal(t, "8:orgid:11111111-2222-3333-4444-555555555555", orgUser.User)
	assert.Equal(t, "11111111-2222-3333-4444-555555555555", orgUser.Ident)
	assert.Equal(t, "teams.microsoft.com", orgUser.Host)

	liveLegacy := m.userToUserInfo(&msteamsclient.User{
		MRI:         "8:live:alice.live",
		DisplayName: "Alice",
	})
	assert.Equal(t, "alice.live", liveLegacy.Ident)
	assert.Equal(t, "teams.live.com", liveLegacy.Host)

	botUser := m.userToUserInfo(&msteamsclient.User{
		MRI:         "28:bot-1234",
		DisplayName: "Helper Bot",
		IsBot:       true,
	})
	assert.Equal(t, "bot-1234", botUser.Ident)
	assert.Equal(t, "teams.microsoft.com", botUser.Host)

	givenSurnameFallback := m.userToUserInfo(&msteamsclient.User{
		MRI:         "8:orgid:22222222-3333-4444-5555-666666666666",
		DisplayName: "   ",
		GivenName:   " Jane ",
		Surname:     " Doe ",
	})
	assert.Equal(t, "Jane Doe", givenSurnameFallback.Real)
	assert.Equal(t, "Jane Doe", givenSurnameFallback.DisplayName)
}

func TestMSTeamsPingProtocolRouting(t *testing.T) {
	nilBridge := &MSTeams{}

	err := nilBridge.Ping(t.Context())
	if err == nil || err.Error() != "client not initialized" {
		t.Fatalf("expected client not initialized, got %v", err)
	}

	m := &MSTeams{
		mc: msteamsclient.New(msteamsclient.Credentials{}),
	}

	// Default and explicit "ws" route to WsPing (Trouter WebSocket probe).
	for _, proto := range [][]string{nil, {"WS"}} {
		err = m.Ping(t.Context(), proto...)
		if err == nil || !strings.Contains(err.Error(), "websocket not connected") {
			t.Fatalf("Ping(%v): expected websocket not connected, got %v", proto, err)
		}
	}

	// "http" and "rest" route to HttpPing (chatsvc REST probe).
	for _, proto := range []string{"http", "REST"} {
		err = m.Ping(t.Context(), proto)
		if err == nil || !strings.Contains(err.Error(), "not authenticated") {
			t.Fatalf("Ping(%q): expected not authenticated, got %v", proto, err)
		}
	}
}

func TestMSTeamsOwnEditAndDeleteParentCache(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(`
[msteams]
DisableShowOwnModified = true
`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	mc := msteamsclient.New(msteamsclient.Credentials{AccountType: msteamsclient.AccountWork})
	mc.User = &msteamsclient.User{MRI: "8:orgid:me", DisplayName: "Me"}
	mc.CacheUser(mc.User)
	mc.CacheUser(&msteamsclient.User{MRI: "8:orgid:alice", DisplayName: "Alice"})

	parentCache, _ := lru.New[string, CachedPost](16)
	msgConvCache, _ := lru.New[string, string](16)
	evCh := make(chan *bridge.Event, 4)

	m := &MSTeams{
		mc:             mc,
		cfg:            cfg,
		ctx:            t.Context(),
		eventChan:      evCh,
		done:           make(chan struct{}),
		msgParentCache: parentCache,
		msgConvCache:   msgConvCache,
		chanByID:       map[string]string{"19:chan@thread.tacv2": "general"},
		idByChan:       map[string]string{"general": "19:chan@thread.tacv2"},
		nickByMRI:      map[string]string{"8:orgid:me": "me", "8:orgid:alice": "alice"},
		mriByNick:      map[string]string{"me": "8:orgid:me", "alice": "8:orgid:alice"},
		convSyncLast:   make(map[string]time.Time),
	}

	const convID = "19:chan@thread.tacv2"

	ownEnc := encodeTeamsID(convID, "1700000000100")
	parentCache.Add(ownEnc, CachedPost{
		RootID:     ownEnc,
		ParentUser: &bridge.UserInfo{Nick: "me", User: "8:orgid:me", Real: "Me", Me: true},
		ReplyMsg:   "before edit",
	})

	// Own edit under DisableShowOwnModified refreshes msgParentCache without emitting an event.
	m.handlePostEdited(&msteamsclient.Message{
		Post: &msteamsclient.ChatMessage{
			ID:             "1700000000100",
			ConversationID: convID,
			FromMRI:        "8:orgid:me",
			DisplayName:    "Me",
			ContentText:    "after edit",
		},
	})

	assert.Empty(t, evCh)

	cachedOwn, ok := parentCache.Get(ownEnc)
	assert.True(t, ok)
	assert.Equal(t, "after edit", cachedOwn.ReplyMsg)

	// Own delete with empty FromMRI enriches FromMRI from msgParentCache, evicts cache, and suppresses event.
	m.handlePostDeleted(&msteamsclient.Message{
		Post: &msteamsclient.ChatMessage{
			ID:             "1700000000100",
			ConversationID: convID,
		},
	})

	assert.False(t, parentCache.Contains(ownEnc))
	assert.Empty(t, evCh)

	// Peer delete with empty FromMRI and ContentText recovers both from msgParentCache, evicts cache, and emits post_deleted.
	peerEnc := encodeTeamsID(convID, "1700000000200")
	parentCache.Add(peerEnc, CachedPost{
		RootID:     peerEnc,
		ParentUser: &bridge.UserInfo{Nick: "alice", User: "8:orgid:alice", Real: "Alice"},
		ReplyMsg:   "deleted text",
	})

	// Throttle ensureConversationSynced for convID so no network call runs.
	m.convSyncLast[convID] = time.Now()

	m.handlePostDeleted(&msteamsclient.Message{
		Post: &msteamsclient.ChatMessage{
			ID:             "1700000000200",
			ConversationID: convID,
		},
	})

	assert.False(t, parentCache.Contains(peerEnc))

	select {
	case ev := <-evCh:
		assert.Equal(t, "channel_message", ev.Type)

		cm, ok := ev.Data.(*bridge.ChannelMessageEvent)
		if !ok {
			t.Fatalf("unexpected event data %T", ev.Data)
		}

		assert.Equal(t, "post_deleted", cm.Event)
		assert.Equal(t, "8:orgid:alice", cm.Sender.User)
		assert.Contains(t, cm.Text, "deleted text")
	default:
		t.Fatal("expected post_deleted event for peer message")
	}
}

func TestMSTeamsIsLogExcludedChannelID(t *testing.T) {
	var _ bridge.LogExcludedChannelChecker = (*MSTeams)(nil)

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(`
[msteams]
LogExcludeChannels = ["#noisy-channel", "19:by-id@thread.tacv2"]
`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	mc := msteamsclient.New(msteamsclient.Credentials{AccountType: msteamsclient.AccountWork})
	m := &MSTeams{
		mc:        mc,
		cfg:       cfg,
		chanByID:  map[string]string{"19:noisy@thread.tacv2": "noisy-channel", "19:ops@thread.tacv2": "ops"},
		idByChan:  map[string]string{"noisy-channel": "19:noisy@thread.tacv2", "ops": "19:ops@thread.tacv2"},
		nickByMRI: map[string]string{"8:orgid:alice": "alice", "8:orgid:bob": "bob"},
		mriByNick: make(map[string]string),
	}

	assert.True(t, m.IsLogExcludedChannelID("19:noisy@thread.tacv2"))
	assert.True(t, m.IsLogExcludedChannelID("19:by-id@thread.tacv2"))
	assert.False(t, m.IsLogExcludedChannelID("19:ops@thread.tacv2"))
	assert.False(t, m.IsLogExcludedChannelID("48:notes"))
	assert.False(t, m.IsLogExcludedChannelID("19:user1_user2@unq.gbl.spaces"))
	assert.False(t, m.IsLogExcludedChannelID(""))

	// cachedIRCChannelName falls back read-only without mutating chanByID.
	longName := m.cachedIRCChannelName("19:long@thread.tacv2", &msteamsclient.Conversation{
		ID:          "19:long@thread.tacv2",
		Type:        msteamsclient.ConversationChannel,
		DisplayName: "Very Long Channel " + strings.Repeat("alerts-", 15),
	})
	assert.LessOrEqual(t, len(longName), maxIRCChannelNameLen)
	assert.True(t, strings.HasPrefix(longName, "very-long-channel-"))

	groupName := m.cachedIRCChannelName("19:grp@thread.v2", &msteamsclient.Conversation{
		ID:      "19:grp@thread.v2",
		Type:    msteamsclient.ConversationGroup,
		Members: []string{"8:orgid:alice", "8:orgid:bob"},
	})
	assert.Equal(t, "alice-bob", groupName)

	m.namesMu.RLock()
	_, mutatedLong := m.chanByID["19:long@thread.tacv2"]
	_, mutatedGrp := m.chanByID["19:grp@thread.v2"]
	m.namesMu.RUnlock()
	assert.False(t, mutatedLong)
	assert.False(t, mutatedGrp)
}

func TestMSTeamsAttachmentsToBridgeFilesDimensions(t *testing.T) {
	const msgURL = "https://teams.live.com/l/message/19%3Aconv%40thread.v2/1798342815037"

	files := attachmentsToBridgeFiles([]msteamsclient.Attachment{
		{
			Name:        "MMh6kVFu.png",
			ContentType: "image/png",
			URL:         "https://tenant.sharepoint.com/MMh6kVFu.png",
			Size:        44032,
			Width:       652,
			Height:      437,
		},
		{
			Name:        "notes.pdf",
			ContentType: "application/pdf",
			URL:         "https://tenant.sharepoint.com/notes.pdf",
		},
		{
			ContentType: "image/png",
			URL:         "https://us-api.asm.skype.com/v1/objects/0-cus-d1-abc/views/imgo",
			Width:       1536,
			Height:      2040,
		},
		{
			Name:        "pasted.jpg",
			ContentType: "image/jpeg",
			URL:         "https://eu-prod.asyncgw.teams.microsoft.com/v1/objects/0-weu-d2-def/views/imgo",
			Width:       1204,
			Height:      1600,
		},
	}, msgURL)
	if len(files) != 4 {
		t.Fatalf("expected 4 files, got %d", len(files))
	}

	assert.Equal(t, "https://tenant.sharepoint.com/MMh6kVFu.png", files[0].URL)
	assert.Equal(t, int64(44032), files[0].Size)
	assert.Equal(t, 652, files[0].Width)
	assert.Equal(t, 437, files[0].Height)
	assert.Equal(t, "https://tenant.sharepoint.com/notes.pdf", files[1].URL)
	assert.Equal(t, 0, files[1].Width)
	assert.Equal(t, 0, files[1].Height)
	// Auth-gated inline AMS URLs fall back to the Teams message deep link so browser clicks work without skypetoken.
	assert.Equal(t, msgURL, files[2].URL)
	assert.Equal(t, 1536, files[2].Width)
	assert.Equal(t, 2040, files[2].Height)
	assert.Equal(t, msgURL, files[3].URL)
	assert.Equal(t, 1204, files[3].Width)
	assert.Equal(t, 1600, files[3].Height)

	// Without a message URL, the raw AMS URL is preserved.
	fallback := attachmentsToBridgeFiles([]msteamsclient.Attachment{{
		ContentType: "image/png",
		URL:         "https://us-api.asm.skype.com/v1/objects/0-cus-d1-abc/views/imgo",
	}}, "")
	if len(fallback) != 1 {
		t.Fatalf("expected 1 fallback file, got %d", len(fallback))
	}

	assert.Equal(t, "https://us-api.asm.skype.com/v1/objects/0-cus-d1-abc/views/imgo", fallback[0].URL)
	assert.False(t, isTeamsAMSURL("javascript://us-api.asm.skype.com/v1/objects/0-cus-d1-abc/views/imgo"))
}

func TestMSTeamsPostMessageURLAndAMSEventRewrite(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"conversations":[]}`))
	}))
	t.Cleanup(srv.Close)

	newTestTeams := func(acctType msteamsclient.AccountType) (*MSTeams, chan *bridge.Event) {
		mc := msteamsclient.New(msteamsclient.Credentials{
			AccountType:    acctType,
			ChatServiceURL: srv.URL,
			TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
				AccountType:      acctType,
				SkypeToken:       "mock-token",
				SkypeTokenExpiry: time.Now().Add(time.Hour),
				UserMRI:          "8:orgid:me",
				DisplayName:      "Me",
				Endpoints: msteamsclient.RegionEndpoints{
					ChatService: srv.URL,
					MiddleTier:  srv.URL,
				},
			},
		})
		mc.DisableTrouter = true

		err := mc.Login(t.Context())
		if err != nil {
			t.Fatalf("Login failed: %v", err)
		}

		t.Cleanup(func() {
			_ = mc.Logout(context.Background())
		})

		mc.CacheUser(&msteamsclient.User{MRI: "8:orgid:alice", DisplayName: "Alice"})

		msgParentCache, _ := lru.New[string, CachedPost](16)
		msgConvCache, _ := lru.New[string, string](16)
		evCh := make(chan *bridge.Event, 4)
		m := &MSTeams{
			mc:             mc,
			cfg:            loadTestMSTeamsConfig(t),
			ctx:            t.Context(),
			eventChan:      evCh,
			msgParentCache: msgParentCache,
			msgConvCache:   msgConvCache,
			chanByID:       make(map[string]string),
			idByChan:       make(map[string]string),
			nickByMRI:      map[string]string{"8:orgid:alice": "alice"},
			mriByNick:      map[string]string{"alice": "8:orgid:alice"},
		}
		m.connected.Store(true)

		return m, evCh
	}

	post := &msteamsclient.ChatMessage{
		ID:             "1798342815037",
		ConversationID: "19:conv@thread.v2",
		FromMRI:        "8:orgid:alice",
		DisplayName:    "Alice",
		Attachments: []msteamsclient.Attachment{{
			ContentType: "image/png",
			URL:         "https://us-api.asm.skype.com/v1/objects/0-cus-d1-abc/views/imgo",
			Width:       1536,
			Height:      2040,
		}},
	}

	// Nil receiver, nil client, and nil post safety.
	var nilBridge *MSTeams

	wantWorkURL := "https://teams.microsoft.com/l/message/19:conv@thread.v2/1798342815037"
	assert.Equal(t, wantWorkURL, nilBridge.postMessageURL(post))
	assert.Empty(t, (&MSTeams{}).postMessageURL(nil))

	// Personal account rewrites AMS URL to teams.live.com in emitFileEvent and chatMessageToEvent.
	personal, personalCh := newTestTeams(msteamsclient.AccountPersonal)
	wantPersonalURL := "https://teams.live.com/l/message/19:conv@thread.v2/1798342815037"
	assert.Equal(t, wantPersonalURL, personal.postMessageURL(post))

	personal.emitFileEvent(post)

	fileEv := <-personalCh

	fe, ok := fileEv.Data.(*bridge.FileEvent)
	if !ok || len(fe.Files) != 1 {
		t.Fatalf("expected FileEvent with 1 file, got %#v", fileEv.Data)
	}

	assert.Equal(t, wantPersonalURL, fe.Files[0].URL)
	assert.Equal(t, 1536, fe.Files[0].Width)
	assert.Equal(t, 2040, fe.Files[0].Height)

	histEv := personal.chatMessageToEvent(t.Context(), post, "scrollback")
	if histEv == nil {
		t.Fatal("expected scrollback event")
	}

	cm, ok := histEv.Data.(*bridge.ChannelMessageEvent)
	if !ok || len(cm.Files) != 1 {
		t.Fatalf("expected ChannelMessageEvent with 1 file, got %#v", histEv.Data)
	}

	assert.Equal(t, wantPersonalURL, cm.Files[0].URL)

	// Work account rewrites AMS URL to teams.microsoft.com.
	work, _ := newTestTeams(msteamsclient.AccountWork)
	assert.Equal(t, wantWorkURL, work.postMessageURL(post))
}

func TestMSTeamsCrossConversationQuoteAndThreadRejected(t *testing.T) {
	const (
		convDM      = "19:alice_me@unq.gbl.spaces"
		convPub     = "19:public@thread.tacv2"
		convUnknown = "19:secret-other@unq.gbl.spaces"
		msgID       = "1700000000777"
		msgID2      = "1700000000778"
	)

	var (
		mu       sync.Mutex
		requests []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()

		requests = append(requests, r.Method+" "+r.URL.Path)

		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "alice_me") && strings.HasSuffix(r.URL.Path, "/"+msgID):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                  msgID,
				"conversationid":      convDM,
				"from":                "8:orgid:alice",
				"imdisplayname":       "Alice",
				"messagetype":         "Text",
				"content":             "private DM secret",
				"originalarrivaltime": msgID,
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "alice_me") && strings.HasSuffix(r.URL.Path, "/"+msgID2):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                  msgID2,
				"conversationid":      convDM,
				"from":                "8:orgid:alice",
				"imdisplayname":       "Alice",
				"messagetype":         "Text",
				"content":             "second DM message",
				"originalarrivaltime": msgID2,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountWork,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
			AccountType:      msteamsclient.AccountWork,
			SkypeToken:       "mock-token",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          "8:orgid:me",
			DisplayName:      "Me",
			Endpoints:        msteamsclient.RegionEndpoints{ChatService: srv.URL},
		},
	})
	mc.DisableTrouter = true

	err := mc.Login(t.Context())
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	cfg := loadTestMSTeamsConfig(t)
	convCache, _ := lru.New[string, string](16)
	parentCache, _ := lru.New[string, CachedPost](16)
	lastSentCache, _ := lru.New[string, string](16)

	m := &MSTeams{
		mc:               mc,
		cfg:              cfg,
		ctx:              t.Context(),
		msgConvCache:     convCache,
		msgParentCache:   parentCache,
		msgLastSentCache: lastSentCache,
		nickByMRI:        map[string]string{"8:orgid:me": "me", "8:orgid:alice": "alice"},
		mriByNick:        map[string]string{"me": "8:orgid:me", "alice": "8:orgid:alice"},
		chanByID:         make(map[string]string),
		idByChan:         make(map[string]string),
	}

	dmEnc := encodeTeamsID(convDM, msgID)
	m.rememberMessageConv(dmEnc, convDM)

	// Same-channel GetPost succeeds and populates msteamsclient postCache under convDM.
	qp, err := m.GetPost(t.Context(), convDM, dmEnc)
	if err != nil {
		t.Fatalf("same-channel GetPost failed: %v", err)
	}

	assert.Equal(t, "private DM secret", qp.Text)

	// Same-channel uncached encoded ID still resolves via conversation fingerprint match.
	qp2, err := m.GetPost(t.Context(), convDM, encodeTeamsID(convDM, msgID2))
	if err != nil {
		t.Fatalf("same-channel uncached GetPost failed: %v", err)
	}

	assert.Equal(t, "second DM message", qp2.Text)

	mu.Lock()
	requests = nil
	mu.Unlock()

	uncachedForeignEnc := encodeTeamsID(convUnknown, msgID)
	dmURL := "https://teams.microsoft.com/l/message/" + convDM + "/" + msgID
	pubValidEnc := encodeTeamsID(convPub, msgID)

	for _, foreignID := range []string{dmEnc, uncachedForeignEnc, dmURL} {
		_, err = m.GetPost(t.Context(), convPub, foreignID)
		if err == nil {
			t.Fatalf("GetPost must reject foreign ID %s", foreignID)
		}

		_, _, err = m.MsgChannelQuote(t.Context(), convPub, "", foreignID, true, "leak?")
		if err == nil {
			t.Fatalf("MsgChannelQuote must reject foreign ID %s", foreignID)
		}

		_, _, err = m.MsgChannelQuote(t.Context(), convPub, foreignID, pubValidEnc, true, "foreign thread?")
		if err == nil {
			t.Fatalf("MsgChannelQuote must reject foreign threadID %s", foreignID)
		}

		_, err = m.MsgChannelThread(t.Context(), convPub, foreignID, "hijack?")
		if err == nil {
			t.Fatalf("MsgChannelThread must reject foreign ID %s", foreignID)
		}
	}

	mu.Lock()
	assert.Empty(t, requests, "cross-conversation quote/thread attempts must not issue HTTP calls")
	mu.Unlock()
}

func TestMSTeamsModifyAndDeleteLastSentAndReplyParentPreserved(t *testing.T) {
	const (
		convID  = "19:chan@thread.tacv2"
		rootID  = "1700000000100"
		replyID = "1700000000200"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.Method {
		case http.MethodPost:
			_ = json.NewEncoder(w).Encode(map[string]any{"OriginalArrivalTime": 1700000000200})
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                  rootID,
				"conversationid":      convID,
				"from":                "8:orgid:alice",
				"imdisplayname":       "Alice",
				"messagetype":         "Text",
				"content":             "thread root",
				"originalarrivaltime": rootID,
			})
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountWork,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
			AccountType:      msteamsclient.AccountWork,
			SkypeToken:       "mock-token",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          "8:orgid:me",
			DisplayName:      "Me",
			Endpoints:        msteamsclient.RegionEndpoints{ChatService: srv.URL},
		},
	})
	mc.DisableTrouter = true

	err := mc.Login(t.Context())
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	mc.CacheUser(&msteamsclient.User{MRI: "8:orgid:alice", DisplayName: "Alice"})

	cfg := loadTestMSTeamsConfig(t)
	convCache, _ := lru.New[string, string](16)
	parentCache, _ := lru.New[string, CachedPost](16)
	lastSentCache, _ := lru.New[string, string](16)
	evCh := make(chan *bridge.Event, 8)

	m := &MSTeams{
		mc:               mc,
		cfg:              cfg,
		ctx:              t.Context(),
		eventChan:        evCh,
		done:             make(chan struct{}),
		msgConvCache:     convCache,
		msgParentCache:   parentCache,
		msgLastSentCache: lastSentCache,
		nickByMRI:        map[string]string{"8:orgid:me": "me", "8:orgid:alice": "alice"},
		mriByNick:        map[string]string{"me": "8:orgid:me", "alice": "8:orgid:alice"},
		chanByID:         map[string]string{convID: "general"},
		idByChan:         map[string]string{"general": convID},
		convSyncLast:     map[string]time.Time{convID: time.Now()},
	}

	rootEnc := encodeTeamsID(convID, rootID)
	m.rememberMessageConv(rootEnc, convID)

	replyEnc, err := m.MsgChannelThread(t.Context(), convID, rootEnc, "initial reply")
	if err != nil {
		t.Fatalf("MsgChannelThread failed: %v", err)
	}

	assert.Equal(t, encodeTeamsID(convID, replyID), replyEnc)

	// recordSentPost must preserve the reply's RootID in msgParentCache and record LASTSENT.
	cached, ok := parentCache.Get(replyEnc)
	assert.True(t, ok)
	assert.Equal(t, rootEnc, cached.RootID)
	assert.Contains(t, m.GetLastSentMsgs(), "[@@"+replyEnc+"] initial reply")

	// Local ModifyPost edit updates both LASTSENT and msgParentCache while keeping RootID.
	err = m.ModifyPost(t.Context(), replyEnc, "edited reply")
	if err != nil {
		t.Fatalf("ModifyPost edit failed: %v", err)
	}

	assert.Contains(t, m.GetLastSentMsgs(), "[@@"+replyEnc+"] edited reply")

	cached, ok = parentCache.Get(replyEnc)
	assert.True(t, ok)
	assert.Equal(t, rootEnc, cached.RootID)
	assert.Equal(t, "edited reply", cached.ReplyMsg)

	// Remote edit event refreshes LASTSENT and preserves ParentID when RootMessageID is omitted.
	m.handlePostEdited(&msteamsclient.Message{
		Post: &msteamsclient.ChatMessage{
			ID:             replyID,
			ConversationID: convID,
			FromMRI:        "8:orgid:me",
			DisplayName:    "Me",
			ContentText:    "remote edited reply",
			CreateAt:       1700000000200,
		},
	})
	assert.Contains(t, m.GetLastSentMsgs(), "[@@"+replyEnc+"] remote edited reply")

	select {
	case editEv := <-evCh:
		cm, ok := editEv.Data.(*bridge.ChannelMessageEvent)
		if !ok {
			t.Fatalf("expected ChannelMessageEvent, got %T", editEv.Data)
		}

		assert.Equal(t, "post_edited", cm.Event)
		assert.Equal(t, rootEnc, cm.ParentID)
	default:
		t.Fatal("expected post_edited event")
	}

	// Local ModifyPost delete immediately evicts LASTSENT.
	err = m.ModifyPost(t.Context(), replyEnc, "")
	if err != nil {
		t.Fatalf("ModifyPost delete failed: %v", err)
	}

	assert.Empty(t, m.GetLastSentMsgs())

	// MsgChannelQuote caches the quoted root in msgParentCache for both threaded channel and chat quotes.
	quotedEnc, quotedRoot, err := m.MsgChannelQuote(t.Context(), convID, "", rootEnc, true, "channel quote")
	if err != nil {
		t.Fatalf("MsgChannelQuote(threaded) failed: %v", err)
	}

	assert.Equal(t, rootEnc, quotedRoot)

	cachedQuote, ok := parentCache.Get(quotedEnc)
	assert.True(t, ok)
	assert.Equal(t, rootEnc, cachedQuote.RootID)
	assert.Contains(t, m.GetLastSentMsgs(), "[@@"+quotedEnc+"] channel quote")

	const chatConvID = "19:group-quote@thread.v2"

	chatTargetEnc := encodeTeamsID(chatConvID, rootID)
	m.rememberMessageConv(chatTargetEnc, chatConvID)

	chatQuoteEnc, chatQuoteRoot, err := m.MsgChannelQuote(t.Context(), chatConvID, "", chatTargetEnc, false, "chat quote")
	if err != nil {
		t.Fatalf("MsgChannelQuote(chat) failed: %v", err)
	}

	assert.Empty(t, chatQuoteRoot)

	cachedChatQuote, ok := parentCache.Get(chatQuoteEnc)
	assert.True(t, ok)
	assert.Equal(t, chatTargetEnc, cachedChatQuote.RootID)

	// Peer deleted reply with empty body/author/root restores all three from msgParentCache and evicts LASTSENT.
	peerReplyEnc := encodeTeamsID(convID, "1700000000300")
	parentCache.Add(peerReplyEnc, CachedPost{
		RootID:     rootEnc,
		ParentUser: &bridge.UserInfo{Nick: "alice", User: "8:orgid:alice", Real: "Alice"},
		ReplyMsg:   "peer reply body",
	})
	lastSentCache.Add(peerReplyEnc, "peer reply body")

	m.handlePostDeleted(&msteamsclient.Message{
		Post: &msteamsclient.ChatMessage{
			ID:             "1700000000300",
			ConversationID: convID,
			DeleteAt:       1700000000900,
		},
	})

	assert.False(t, lastSentCache.Contains(peerReplyEnc))

	select {
	case ev := <-evCh:
		cm, ok := ev.Data.(*bridge.ChannelMessageEvent)
		if !ok {
			t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
		}

		assert.Equal(t, "post_deleted", cm.Event)
		assert.Equal(t, rootEnc, cm.ParentID)
		assert.Equal(t, int64(1700000000900), cm.CreateAt)
		assert.Contains(t, cm.Text, "peer reply body")
	default:
		t.Fatal("expected post_deleted event for peer reply")
	}
}

func TestMSTeamsChannelLookupRejectsExplicitHashDMAndSelfNote(t *testing.T) {
	const (
		chanID   = "19:general@thread.tacv2"
		dmUnqID  = "19:alice_me@unq.gbl.spaces"
		dmV2ID   = "19:dm-thread@thread.v2"
		selfNote = "48:notes"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if strings.Contains(r.URL.Path, "/conversations") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"conversations": []map[string]any{
					{
						"id": chanID,
						"threadProperties": map[string]any{
							"topic":      "General",
							"threadType": "topic",
						},
					},
					{
						"id": dmUnqID,
						"threadProperties": map[string]any{
							"threadType": "chat",
						},
					},
					{
						"id": dmV2ID,
						"threadProperties": map[string]any{
							"threadType":  "chat",
							"memberCount": "2",
						},
					},
					{
						"id": selfNote,
						"threadProperties": map[string]any{
							"threadType": "chat",
						},
					},
				},
			})

			return
		}

		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountWork,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
			AccountType:      msteamsclient.AccountWork,
			SkypeToken:       "mock-token",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          "8:orgid:me",
			DisplayName:      "Me",
			Endpoints:        msteamsclient.RegionEndpoints{ChatService: srv.URL},
		},
	})
	mc.DisableTrouter = true

	err := mc.Login(t.Context())
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	err = mc.UpdateChannels(t.Context())
	if err != nil {
		t.Fatalf("UpdateChannels failed: %v", err)
	}

	cfg := loadTestMSTeamsConfig(t)
	dmCache, _ := lru.New[string, string](16)

	m := &MSTeams{
		mc:             mc,
		cfg:            cfg,
		ctx:            t.Context(),
		dmChannelCache: dmCache,
		nickByMRI:      make(map[string]string),
		mriByNick:      make(map[string]string),
		chanByID:       make(map[string]string),
		idByChan:       make(map[string]string),
	}
	m.rebuildNames()

	// IsDMChannelName rejects #-prefixed (including leading-whitespace) DM IDs while still accepting bare DM IDs.
	assert.True(t, m.IsDMChannelName(dmUnqID))
	assert.False(t, m.IsDMChannelName("#"+dmUnqID))
	assert.False(t, m.IsDMChannelName(" #"+dmUnqID))
	assert.True(t, m.IsDMChannelName(selfNote))
	assert.False(t, m.IsDMChannelName("#"+selfNote))
	assert.True(t, m.IsDMChannelName(dmV2ID))
	assert.False(t, m.IsDMChannelName("#"+dmV2ID))

	// Explicit #channel lookup must never resolve DM or Note-to-Self conversations.
	assert.Empty(t, m.GetChannelID(t.Context(), "#"+selfNote, ""))
	assert.Empty(t, m.GetChannelID(t.Context(), "#"+dmUnqID, ""))
	assert.Empty(t, m.GetChannelID(t.Context(), "#"+dmV2ID, ""))

	// Bare DM IDs still resolve via GetChannelID, and regular channels resolve with or without #.
	assert.Equal(t, selfNote, m.GetChannelID(t.Context(), selfNote, ""))
	assert.Equal(t, dmUnqID, m.GetChannelID(t.Context(), dmUnqID, ""))
	assert.Equal(t, chanID, m.GetChannelID(t.Context(), "#general", ""))

	// Join and Part must reject DM and SelfNote conversations (with or without #),
	// and Part must reject empty/whitespace targets even when PartFake is enabled.
	for _, target := range []string{"#" + selfNote, selfNote, "#" + dmUnqID, dmUnqID, "#" + dmV2ID, dmV2ID} {
		_, _, err = m.Join(t.Context(), target)
		if err == nil {
			t.Fatalf("Join must reject DM/SelfNote %s", target)
		}

		err = m.Part(t.Context(), target)
		if err == nil {
			t.Fatalf("Part must reject DM/SelfNote %s", target)
		}
	}

	for _, emptyTarget := range []string{"", "   "} {
		err = m.Part(t.Context(), emptyTarget)
		if err == nil {
			t.Fatalf("Part must reject empty target %q", emptyTarget)
		}
	}

	partFakePath := filepath.Join(t.TempDir(), "partfake.toml")

	err = os.WriteFile(partFakePath, []byte("[msteams]\nPartFake = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	partFakeCfg, err := config.Load(partFakePath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	m.cfg = partFakeCfg

	err = m.Part(t.Context(), "")
	if err == nil {
		t.Fatal("Part(\"\") must return an error even when PartFake is true")
	}

	m.cfg = cfg

	gotID, _, err := m.Join(t.Context(), "#general")
	if err != nil {
		t.Fatalf("Join(#general) failed: %v", err)
	}

	assert.Equal(t, chanID, gotID)
}

func TestMSTeamsCreateAtTimestampsZeroSafe(t *testing.T) {
	cfg := loadTestMSTeamsConfig(t)
	mc := msteamsclient.New(msteamsclient.Credentials{AccountType: msteamsclient.AccountWork})
	mc.User = &msteamsclient.User{MRI: "8:orgid:me", DisplayName: "Me"}
	mc.CacheUser(mc.User)
	mc.CacheUser(&msteamsclient.User{MRI: "8:orgid:alice", DisplayName: "Alice"})

	convCache, _ := lru.New[string, string](16)
	parentCache, _ := lru.New[string, CachedPost](16)
	evCh := make(chan *bridge.Event, 8)

	const convID = "19:chan@thread.tacv2"

	m := &MSTeams{
		mc:             mc,
		cfg:            cfg,
		ctx:            t.Context(),
		eventChan:      evCh,
		done:           make(chan struct{}),
		msgConvCache:   convCache,
		msgParentCache: parentCache,
		nickByMRI:      map[string]string{"8:orgid:me": "me", "8:orgid:alice": "alice"},
		mriByNick:      map[string]string{"me": "8:orgid:me", "alice": "8:orgid:alice"},
		chanByID:       map[string]string{convID: "general"},
		idByChan:       map[string]string{"general": convID},
		convSyncLast:   map[string]time.Time{convID: time.Now()},
	}

	// Zero msg.Timestamp on member change must fall back to wall-clock ms, never -62135596800000.
	m.handleMemberChange(&msteamsclient.Message{
		Channel: convID,
		UserID:  "8:orgid:me",
		Members: []string{"8:orgid:alice"},
	}, true)

	ev := <-evCh

	addEv, ok := ev.Data.(*bridge.ChannelAddEvent)
	if !ok {
		t.Fatalf("expected ChannelAddEvent, got %T", ev.Data)
	}

	assert.Positive(t, addEv.CreateAt)

	// Non-zero msg.Timestamp is preserved verbatim.
	explicitTS := time.UnixMilli(1700000000444)
	m.handleMemberChange(&msteamsclient.Message{
		Channel:   convID,
		UserID:    "8:orgid:me",
		Members:   []string{"8:orgid:alice"},
		Timestamp: explicitTS,
	}, false)

	ev = <-evCh

	remEv, ok := ev.Data.(*bridge.ChannelRemoveEvent)
	if !ok {
		t.Fatalf("expected ChannelRemoveEvent, got %T", ev.Data)
	}

	assert.Equal(t, int64(1700000000444), remEv.CreateAt)

	// Live events with zero CreateAt fall back to EditAt/DeleteAt/now; historical scrollback stays 0.
	zeroPost := &msteamsclient.ChatMessage{
		ID:             "non-numeric",
		ConversationID: convID,
		FromMRI:        "8:orgid:alice",
		DisplayName:    "Alice",
		ContentText:    "hello",
		Attachments:    []msteamsclient.Attachment{{Name: "a.png", URL: "https://example.com/a.png"}},
	}

	liveEv := m.chatMessageToEvent(t.Context(), zeroPost, "posted")

	liveCM, ok := liveEv.Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected ChannelMessageEvent, got %T", liveEv.Data)
	}

	assert.Positive(t, liveCM.CreateAt)

	editedPost := *zeroPost
	editedPost.EditAt = 1700000000555

	editEv := m.chatMessageToEvent(t.Context(), &editedPost, "post_edited")

	editCM, ok := editEv.Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected ChannelMessageEvent, got %T", editEv.Data)
	}

	assert.Equal(t, int64(1700000000555), editCM.CreateAt)

	m.emitFileEvent(zeroPost)

	fileEv := <-evCh

	fe, ok := fileEv.Data.(*bridge.FileEvent)
	if !ok {
		t.Fatalf("expected FileEvent, got %T", fileEv.Data)
	}

	assert.Positive(t, fe.CreateAt)

	histEv := m.chatMessageToEvent(t.Context(), zeroPost, "scrollback")

	histCM, ok := histEv.Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected ChannelMessageEvent, got %T", histEv.Data)
	}

	assert.Zero(t, histCM.CreateAt)
}

func TestMSTeamsStage9aLifecycleAuthExpiredConnectDedupAndLogoutPurge(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "tokens.json")
	cfg := loadTestMSTeamsConfigWithTOML(t, fmt.Sprintf("[msteams]\nTokenSaveFile = %q\n", tokenFile))

	var (
		convCalls       atomic.Int32
		disconnectCalls atomic.Int32
		connectCalls    atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/conversations") {
			convCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"conversations":[]}`))

			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountPersonal,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
			AccountType:      msteamsclient.AccountPersonal,
			SkypeToken:       "tok",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          "8:live:me",
			DisplayName:      "Me",
			Endpoints:        msteamsclient.RegionEndpoints{ChatService: srv.URL},
		},
	})
	mc.DisableTrouter = true

	err := mc.Login(t.Context())
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	bCtx, bCancel := context.WithCancel(t.Context())
	dmCache, _ := lru.New[string, string](16)
	parentCache, _ := lru.New[string, CachedPost](16)
	lastSentCache, _ := lru.New[string, string](16)
	convCache, _ := lru.New[string, string](16)

	m := &MSTeams{
		mc:               mc,
		cfg:              cfg,
		ctx:              bCtx,
		cancel:           bCancel,
		done:             make(chan struct{}),
		eventChan:        make(chan *bridge.Event, 16),
		dmChannelCache:   dmCache,
		msgParentCache:   parentCache,
		msgLastSentCache: lastSentCache,
		msgConvCache:     convCache,
		chanByID:         map[string]string{"19:c@thread.v2": "grp"},
		idByChan:         map[string]string{"grp": "19:c@thread.v2"},
		nickByMRI:        map[string]string{"8:live:a": "alice"},
		mriByNick:        map[string]string{"alice": "8:live:a"},
	}

	dmCache.Add("8:live:a", "19:a_me@unq.gbl.spaces")
	parentCache.Add("id1", CachedPost{ReplyMsg: "hi"})
	lastSentCache.Add("id1", "hi")
	convCache.Add("id1", "19:c@thread.v2")

	// Pre-login OnWsConnect queues initialConnectPending without invoking callback yet.
	m.wsConnectedFn = func() bool { return true }
	m.handleWsConnect(func() { connectCalls.Add(1) })
	assert.Zero(t, connectCalls.Load())
	assert.True(t, m.initialConnectPending.Load())

	// Pre-login ErrAuthExpired suppresses onWsDisconnect and causes finalizeStartup to abort cleanly.
	cause := fmt.Errorf("%w: token revoked", msteamsclient.ErrAuthExpired)
	m.handleWsDisconnect(cause, func(error) { disconnectCalls.Add(1) })
	assert.Zero(t, disconnectCalls.Load())

	br, client, startErr := m.finalizeStartup(t.Context(), bCtx, bCancel, mc, func() { connectCalls.Add(1) }, func(error) { disconnectCalls.Add(1) })
	assert.Nil(t, br)
	assert.Nil(t, client)
	assert.Zero(t, disconnectCalls.Load())
	assert.False(t, m.Connected())
	assert.False(t, mc.Connected())

	if !errors.Is(startErr, bridge.ErrAuthExpired) {
		t.Fatalf("expected bridge.ErrAuthExpired from finalizeStartup, got %v", startErr)
	}

	assert.Contains(t, startErr.Error(), "token revoked")

	// Post-login session: Connected() checks mc.Connected(), Logout awaits mc.Logout() and purges all caches.
	err = mc.Login(t.Context())
	if err != nil {
		t.Fatalf("second Login failed: %v", err)
	}

	bCtx2, bCancel2 := context.WithCancel(t.Context())
	m2 := &MSTeams{
		cfg:              cfg,
		ctx:              bCtx2,
		cancel:           bCancel2,
		done:             make(chan struct{}),
		eventChan:        make(chan *bridge.Event, 16),
		dmChannelCache:   dmCache,
		msgParentCache:   parentCache,
		msgLastSentCache: lastSentCache,
		msgConvCache:     convCache,
		chanByID:         map[string]string{"19:c@thread.v2": "grp"},
		idByChan:         map[string]string{"grp": "19:c@thread.v2"},
		nickByMRI:        map[string]string{"8:live:a": "alice"},
		mriByNick:        map[string]string{"alice": "8:live:a"},
	}
	built := m2.buildClient(cfg.Current(), bridge.Credentials{}, func() { connectCalls.Add(1) }, func(error) { disconnectCalls.Add(1) }, nil)
	m2.mc = mc
	m2.wsConnectedFn = func() bool { return true }
	m2.connected.Store(true)
	m2.initialLoginDone.Store(true)

	assert.True(t, m2.Connected())

	// First post-New handleWsConnect skips redundant resolveConversationMembers fan-out;
	// a subsequent disconnect + reconnect runs full reconnect sync.
	var wsConnectInvokes atomic.Int32

	m2.handleWsConnect(func() { wsConnectInvokes.Add(1) })
	assert.Equal(t, int32(1), wsConnectInvokes.Load())
	assert.True(t, m2.initialWsConnectSeen.Load())

	m2.handleWsDisconnect(errors.New("transient drop"), nil)
	assert.False(t, m2.Connected())

	// Routine Trouter recycle wraps into bridge.ErrRoutineReconnect while ordinary errors do not.
	var routineGot, normalGot error

	m2.handleWsDisconnect(fmt.Errorf("%w: trouter session TTL expired", msteamsclient.ErrRoutineReconnect), func(err error) {
		routineGot = err
	})

	if !errors.Is(routineGot, bridge.ErrRoutineReconnect) || !errors.Is(routineGot, msteamsclient.ErrRoutineReconnect) {
		t.Fatalf("expected bridge.ErrRoutineReconnect wrapping msteamsclient.ErrRoutineReconnect, got %v", routineGot)
	}

	m2.handleWsDisconnect(errors.New("read timeout"), func(err error) {
		normalGot = err
	})

	if errors.Is(normalGot, bridge.ErrRoutineReconnect) {
		t.Fatalf("expected non-routine error, got %v", normalGot)
	}

	m2.handleWsConnect(func() { wsConnectInvokes.Add(1) })
	assert.Equal(t, int32(2), wsConnectInvokes.Load())
	assert.True(t, m2.Connected())

	// Trailing non-auth disconnect after authExpired is suppressed; authExpired notifies once.
	var authNotifies atomic.Int32

	m2.handleWsDisconnect(cause, func(error) { authNotifies.Add(1) })
	m2.handleWsDisconnect(cause, func(error) { authNotifies.Add(1) })
	m2.handleWsDisconnect(errors.New("trailing eof"), func(error) { authNotifies.Add(1) })
	assert.Equal(t, int32(1), authNotifies.Load())
	assert.False(t, m2.Connected())

	err = m2.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	assert.False(t, mc.Connected())
	assert.Zero(t, dmCache.Len())
	assert.Zero(t, parentCache.Len())
	assert.Zero(t, lastSentCache.Len())
	assert.Zero(t, convCache.Len())

	m2.namesMu.RLock()
	assert.Empty(t, m2.chanByID)
	assert.Empty(t, m2.idByChan)
	assert.Empty(t, m2.nickByMRI)
	assert.Empty(t, m2.mriByNick)
	m2.namesMu.RUnlock()

	// Late OnTokenUpdate after Logout must not write TokenSaveFile.
	if built.OnTokenUpdate != nil {
		built.OnTokenUpdate(msteamsclient.TokenState{SkypeToken: "late"})
	}

	_, statErr := os.Stat(tokenFile)
	assert.True(t, os.IsNotExist(statErr), "late OnTokenUpdate after Logout must not write TokenSaveFile")
}

func TestMSTeamsStage9aCacheOnlyTypingAndBatchedUserResolution(t *testing.T) {
	const convID = "19:batch@thread.v2"

	var (
		convCalls    atomic.Int32
		profileCalls atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.Contains(r.URL.Path, "/conversations"):
			convCalls.Add(1)

			_ = json.NewEncoder(w).Encode(map[string]any{
				"conversations": []map[string]any{
					{
						"id": convID,
						"threadProperties": map[string]any{
							"topic":      "Batch Room",
							"threadType": "chat",
						},
					},
				},
			})
		case strings.Contains(r.URL.Path, "/v1/threads/") && !strings.Contains(r.URL.Path, "/members/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": convID,
				"members": []map[string]any{
					{"id": "8:orgid:u1"},
					{"id": "8:orgid:u2"},
					{"id": "8:orgid:missing"},
				},
			})
		case strings.Contains(r.URL.Path, "/users/fetchShortProfile"):
			profileCalls.Add(1)

			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{"mri": "8:orgid:u1", "displayName": "User One"},
					{"mri": "8:orgid:u2", "displayName": "User Two"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountWork,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // test fixture
			AccountType:      msteamsclient.AccountWork,
			SkypeToken:       "tok",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          "8:orgid:me",
			DisplayName:      "Me",
			Endpoints: msteamsclient.RegionEndpoints{
				ChatService: srv.URL,
				MiddleTier:  srv.URL,
			},
		},
	})
	mc.DisableTrouter = true

	err := mc.Login(t.Context())
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	evCh := make(chan *bridge.Event, 16)
	convCache, _ := lru.New[string, string](32)
	parentCache, _ := lru.New[string, CachedPost](32)
	m := &MSTeams{
		mc:             mc,
		cfg:            loadTestMSTeamsConfigWithTOML(t, "EnableTyping = true\n"),
		ctx:            t.Context(),
		done:           make(chan struct{}),
		eventChan:      evCh,
		msgConvCache:   convCache,
		msgParentCache: parentCache,
		chanByID:       make(map[string]string),
		idByChan:       make(map[string]string),
		nickByMRI:      make(map[string]string),
		mriByNick:      make(map[string]string),
	}
	m.rebuildNames()

	convCalls.Store(0)
	profileCalls.Store(0)

	// 1. handleTyping must make ZERO HTTP calls (drops unsynced conv, uses cache-only sender for synced conv).
	m.handleTyping(&msteamsclient.Message{Channel: "19:unknown@thread.v2", UserID: "8:orgid:u1", Username: "User One"})
	m.handleTyping(&msteamsclient.Message{Channel: convID, UserID: "8:orgid:u1", Username: "User One"})
	assert.Zero(t, convCalls.Load(), "handleTyping must not call UpdateChannels")
	assert.Zero(t, profileCalls.Load(), "handleTyping must not call fetchShortProfile")
	assert.Len(t, evCh, 1)
	<-evCh

	// 2. handleMemberChange batches all uncached MRIs in a single fetchShortProfile POST (no N+1 fallback on missing MRI).
	m.handleMemberChange(&msteamsclient.Message{
		Channel:   convID,
		UserID:    "8:orgid:missing",
		Members:   []string{"8:orgid:u1", "8:orgid:u2", "8:orgid:missing"},
		Timestamp: time.Now(),
	}, false)
	assert.Equal(t, int32(1), profileCalls.Load(), "handleMemberChange must batch ResolveUsers in 1 RPC")

	for len(evCh) > 0 {
		<-evCh
	}

	// 3. GetChannelUsers must not fire N serial ResolveUsersOnce calls for unresolvable MRIs,
	// and must upgrade a previously fallback user-<hash> nick when resolved in batch.
	profileCalls.Store(0)

	m.namesMu.Lock()
	m.nickByMRI["8:orgid:u1"] = "user-" + shortHash("8:orgid:u1")
	m.namesMu.Unlock()

	users, err := m.GetChannelUsers(t.Context(), convID)
	if err != nil {
		t.Fatalf("GetChannelUsers failed: %v", err)
	}

	assert.Len(t, users, 3)
	assert.Equal(t, int32(1), profileCalls.Load(), "GetChannelUsers must only do 1 batch ResolveUsers RPC")
	assert.NotEqual(t, "user-"+shortHash("8:orgid:u1"), users[0].Nick, "expected fallback nick upgraded after batch resolution")

	// 4. chatMessagesToEvents batches all uncached authors in 1 ResolveUsers call (no per-message serial POSTs),
	// and still caches imdisplayname fallback so unresolvable/personal senders get human nicks instead of user-<hash>.
	profileCalls.Store(0)

	msgs := []*msteamsclient.ChatMessage{
		{ID: "1700000001000", ConversationID: convID, FromMRI: "8:orgid:new1", ContentText: "one", CreateAt: 1700000001000},
		{ID: "1700000002000", ConversationID: convID, FromMRI: "8:orgid:new2", ContentText: "two", CreateAt: 1700000002000},
		{ID: "1700000003000", ConversationID: convID, FromMRI: "8:orgid:missing2", DisplayName: "Charlie Fallback", ContentText: "three", CreateAt: 1700000003000},
	}
	events := m.chatMessagesToEvents(t.Context(), msgs, "scrollback")
	assert.Len(t, events, 3)
	assert.Equal(t, int32(1), profileCalls.Load(), "chatMessagesToEvents must batch ResolveUsers in 1 RPC")

	if cm, ok := events[2].Data.(*bridge.ChannelMessageEvent); assert.True(t, ok) {
		assert.Equal(t, "charlie.fallback", cm.Sender.Nick)
	}

	assert.NotNil(t, mc.GetUser("8:orgid:missing2"), "expected DisplayName fallback cached after successful batch ResolveUsers")
}

func TestMSTeamsStage9aChannelLifecyclePartUpdateRenameAndSelfKick(t *testing.T) {
	const (
		grp1ID = "19:grp1@thread.v2"
		grp2ID = "19:grp2@thread.v2"
		dmID   = "19:alice_me@unq.gbl.spaces"
	)

	var (
		mu          sync.Mutex
		serverConvs = []map[string]any{
			{"id": grp1ID, "threadProperties": map[string]any{"topic": "Alpha", "threadType": "chat"}},
			{"id": grp2ID, "threadProperties": map[string]any{"topic": "Beta", "threadType": "chat"}},
			{"id": dmID, "properties": map[string]any{"oneOnOne": "true"}},
		}
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/members/"):
			w.WriteHeader(http.StatusOK)
		case strings.Contains(r.URL.Path, "/conversations"):
			mu.Lock()
			convsCopy := slices.Clone(serverConvs)
			mu.Unlock()

			_ = json.NewEncoder(w).Encode(map[string]any{"conversations": convsCopy})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountPersonal,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // test fixture
			AccountType:      msteamsclient.AccountPersonal,
			SkypeToken:       "tok",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          "8:live:me",
			DisplayName:      "Me",
			Endpoints:        msteamsclient.RegionEndpoints{ChatService: srv.URL},
		},
	})
	mc.DisableTrouter = true

	err := mc.Login(t.Context())
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	evCh := make(chan *bridge.Event, 32)
	dmCache, _ := lru.New[string, string](16)
	m := &MSTeams{
		mc:             mc,
		cfg:            loadTestMSTeamsConfig(t),
		ctx:            t.Context(),
		done:           make(chan struct{}),
		eventChan:      evCh,
		dmChannelCache: dmCache,
		chanByID:       make(map[string]string),
		idByChan:       make(map[string]string),
		nickByMRI:      make(map[string]string),
		mriByNick:      make(map[string]string),
		prefetchedMsgs: map[string]prefetchedConvMsgs{grp1ID: {}, grp2ID: {}},
		convSyncLast:   map[string]time.Time{grp1ID: time.Now(), grp2ID: time.Now()},
	}
	m.rebuildNames()
	m.initialLoginDone.Store(true)

	// 1. handleConversationUpdate ignores 1:1 DMs and unchanged topics.
	m.handleConversationUpdate(&msteamsclient.Message{Channel: dmID})
	m.handleConversationUpdate(&msteamsclient.Message{Channel: grp1ID})
	assert.Empty(t, evCh)

	// 2. handleTopicChange on a group chat emits ChannelUpdateEvent (renamed channel) before ChannelTopicEvent.
	if ch := mc.GetChannel(grp1ID); ch != nil {
		// Mutate topic via SetChannelTopic-equivalent UpdateChannels refresh on grp1.
		mu.Lock()
		serverConvs[0] = map[string]any{"id": grp1ID, "threadProperties": map[string]any{"topic": "AlphaRenamed", "threadType": "chat"}}
		mu.Unlock()
	}

	err = mc.UpdateChannels(t.Context())
	if err != nil {
		t.Fatalf("mc.UpdateChannels failed: %v", err)
	}

	m.handleTopicChange(&msteamsclient.Message{Channel: grp1ID, Topic: "AlphaRenamed", UserID: "8:live:me"})

	if assert.Len(t, evCh, 2) {
		ev1 := <-evCh
		assert.Equal(t, "channel_update", ev1.Type)

		if upd, ok := ev1.Data.(*bridge.ChannelUpdateEvent); assert.True(t, ok) {
			assert.Equal(t, grp1ID, upd.ChannelID)
			assert.Equal(t, "alpharenamed", upd.Name)
		}

		ev2 := <-evCh
		assert.Equal(t, "channel_topic", ev2.Type)
	}

	// 3. Part prunes local state and rebuilds names without emitting ChannelDeleteEvent for the parted room.
	err = m.Part(t.Context(), "#alpharenamed")
	if err != nil {
		t.Fatalf("Part failed: %v", err)
	}

	assert.False(t, mc.IsChannelMember(grp1ID))
	assert.Nil(t, mc.GetChannel(grp1ID))
	assert.Empty(t, evCh)

	m.prefetchMu.Lock()
	_, stillPrefetched := m.prefetchedMsgs[grp1ID]
	m.prefetchMu.Unlock()
	assert.False(t, stillPrefetched)

	// 4. UpdateChannels emits ChannelDeleteEvent and prunes state when grp2 disappears from server.
	mu.Lock()
	serverConvs = []map[string]any{
		{"id": dmID, "properties": map[string]any{"oneOnOne": "true"}},
	}
	mu.Unlock()

	err = m.UpdateChannels(t.Context())
	if err != nil {
		t.Fatalf("UpdateChannels failed: %v", err)
	}

	if assert.Len(t, evCh, 1) {
		ev := <-evCh
		assert.Equal(t, "channel_delete", ev.Type)

		if delEv, ok := ev.Data.(*bridge.ChannelDeleteEvent); assert.True(t, ok) {
			assert.Equal(t, grp2ID, delEv.ChannelID)
		}
	}

	m.convSyncMu.Lock()
	_, stillSynced := m.convSyncLast[grp2ID]
	m.convSyncMu.Unlock()
	assert.False(t, stillSynced)
}

func TestMSTeamsStage9aSelfKickAndCollisionRenameOrder(t *testing.T) {
	const (
		kickID = "19:kicked@thread.v2"
		dmID   = "19:alice_me@unq.gbl.spaces"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/members/"):
			w.WriteHeader(http.StatusOK)
		case strings.Contains(r.URL.Path, "/conversations"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"conversations": []map[string]any{
					{"id": kickID, "threadProperties": map[string]any{"topic": "Kicked", "threadType": "chat"}},
					{"id": dmID, "properties": map[string]any{"oneOnOne": "true"}},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountPersonal,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // test fixture
			AccountType:      msteamsclient.AccountPersonal,
			SkypeToken:       "tok",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          "8:live:me",
			DisplayName:      "Me",
			Endpoints:        msteamsclient.RegionEndpoints{ChatService: srv.URL},
		},
	})
	mc.DisableTrouter = true

	err := mc.Login(t.Context())
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	evCh := make(chan *bridge.Event, 16)
	m := &MSTeams{
		mc:           mc,
		cfg:          loadTestMSTeamsConfig(t),
		ctx:          t.Context(),
		done:         make(chan struct{}),
		eventChan:    evCh,
		chanByID:     make(map[string]string),
		idByChan:     make(map[string]string),
		nickByMRI:    make(map[string]string),
		mriByNick:    make(map[string]string),
		convSyncLast: map[string]time.Time{kickID: time.Now()},
	}
	m.rebuildNames()

	// Remove kickID from client cache (as msteamsclient applyMemberActivityLocked does on self-removal).
	err = mc.LeaveChannel(t.Context(), kickID)
	if err != nil {
		t.Fatalf("LeaveChannel setup failed: %v", err)
	}

	m.handleMemberChange(&msteamsclient.Message{
		Channel:   kickID,
		UserID:    "8:live:admin",
		Members:   []string{"8:live:me"},
		Timestamp: time.Now(),
	}, false)

	if assert.Len(t, evCh, 2) {
		ev1 := <-evCh
		assert.Equal(t, "channel_remove", ev1.Type)

		ev2 := <-evCh
		assert.Equal(t, "channel_delete", ev2.Type)
	}

	m.convSyncMu.Lock()
	_, kickStillSynced := m.convSyncLast[kickID]
	m.convSyncMu.Unlock()
	assert.False(t, kickStillSynced)

	// orderRenamedChannels orders vacated names before channels claiming them.
	ordered := orderRenamedChannels(
		map[string]string{"c1": "foo", "c2": "foo-1"},
		map[string]string{"c1": "foo-2", "c2": "foo"},
	)
	assert.Equal(t, []string{"c1", "c2"}, ordered)
}

func TestMSTeamsStage9bDMReceiverCtxReloadConfigAndUserUpdateGating(t *testing.T) {
	const (
		dmID    = "19:peer_me@unq.gbl.spaces"
		peerMRI = "8:orgid:peer"
	)

	var profileCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.Contains(r.URL.Path, "/conversations"):
			_, _ = w.Write([]byte(`{"conversations":[{"id":"` + dmID + `","properties":{"oneOnOne":"true"}}]}`))
		case strings.Contains(r.URL.Path, "/users/fetchShortProfile"):
			profileCalls.Add(1)

			_, _ = w.Write([]byte(`{"value":[{"mri":"` + peerMRI + `","displayName":"Peer User"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountWork,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // test fixture
			AccountType:      msteamsclient.AccountWork,
			SkypeToken:       "tok",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          "8:orgid:me",
			DisplayName:      "Me",
			Endpoints:        msteamsclient.RegionEndpoints{ChatService: srv.URL, MiddleTier: srv.URL},
		},
	})
	mc.DisableTrouter = true

	err := mc.Login(t.Context())
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	evCh := make(chan *bridge.Event, 32)
	convCache, _ := lru.New[string, string](16)
	parentCache, _ := lru.New[string, CachedPost](16)
	cfg := loadTestMSTeamsConfig(t)

	m := &MSTeams{
		mc:             mc,
		cfg:            cfg,
		ctx:            t.Context(),
		done:           make(chan struct{}),
		eventChan:      evCh,
		msgConvCache:   convCache,
		msgParentCache: parentCache,
		chanByID:       make(map[string]string),
		idByChan:       make(map[string]string),
		nickByMRI:      make(map[string]string),
		mriByNick:      make(map[string]string),
		realByMRI:      make(map[string]string),
	}

	// 1. #8: buildMessageBridgeEvent / dmReceiverFor propagates caller ctx instead of m.ctx.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	ownDMPost := &msteamsclient.ChatMessage{
		ID:             "1700000001000",
		ConversationID: dmID,
		FromMRI:        "8:orgid:me",
		DisplayName:    "Me",
		ContentText:    "hello peer",
		CreateAt:       1700000001000,
	}
	_ = m.chatMessageToEvent(canceledCtx, ownDMPost, "scrollback")

	assert.Zero(t, profileCalls.Load(), "canceled caller ctx must prevent fetchShortProfile in dmReceiverFor")

	evActive := m.chatMessageToEvent(t.Context(), ownDMPost, "scrollback")
	assert.Equal(t, int32(1), profileCalls.Load(), "active caller ctx must resolve uncached DM peer")

	if dmEv, ok := evActive.Data.(*bridge.DirectMessageEvent); assert.True(t, ok) && assert.NotNil(t, dmEv.Receiver) {
		assert.Equal(t, peerMRI, dmEv.Receiver.User)
	}

	// 2. #9: buildClient + setters wire ForceSyncOnReconnect, HeavySyncThreshold, and PollFallback.
	cfg2 := loadTestMSTeamsConfigWithTOML(t, "[msteams]\nForceSyncOnReconnect = true\nHeavySyncThreshold = \"7m\"\nPollFallback = true\n")
	built := m.buildClient(cfg2.Current(), bridge.Credentials{}, nil, nil, nil)
	assert.True(t, built.ForceSyncOnReconnect)
	assert.Equal(t, 7*time.Minute, built.CacheClearCutoff)
	assert.True(t, built.PollFallback)

	built.SetForceSyncOnReconnect(false)
	built.SetCacheClearCutoff(12 * time.Minute)
	built.SetPollFallback(false)
	assert.False(t, built.ForceSyncOnReconnect)
	assert.Equal(t, 12*time.Minute, built.CacheClearCutoff)
	assert.False(t, built.PollFallback)

	// 3. #11: UserUpdateEvent gated on initialLoginDone (not connected), emits on realname-only and displaced-nick updates, suppressed after Logout.
	const (
		u1MRI = "8:orgid:u1"
		u2MRI = "8:orgid:u2"
	)

	mc.CacheUser(&msteamsclient.User{MRI: u1MRI, Email: "alice@example.com", DisplayName: "Alice Old"})
	m.rebuildNames()

	// Pre-initialLoginDone: connected == true must NOT emit user_updated.
	m.connected.Store(true)
	mc.CacheUser(&msteamsclient.User{MRI: u1MRI, Email: "alice@example.com", DisplayName: "Alice PreLogin"})
	_ = m.resolveUserInfo(t.Context(), u1MRI, "")
	assert.Empty(t, evCh, "user_updated must be suppressed before initialLoginDone")

	// Post-initialLoginDone: realname-only change (same nick "alice") emits user_updated.
	m.initialLoginDone.Store(true)
	mc.CacheUser(&msteamsclient.User{MRI: u1MRI, Email: "alice@example.com", DisplayName: "Alice New"})
	_ = m.resolveUserInfo(t.Context(), u1MRI, "")

	if assert.Len(t, evCh, 1) {
		ev := <-evCh
		assert.Equal(t, "user_updated", ev.Type)

		if upd, ok := ev.Data.(*bridge.UserUpdateEvent); assert.True(t, ok) {
			assert.Equal(t, u1MRI, upd.User.User)
			assert.Equal(t, "alice", upd.User.Nick)
			assert.Equal(t, "Alice New", upd.User.Real)
		}
	}

	// Displaced-nick update: u2 arrives with colliding email prefix and sorts after u1,
	// or u2 takes base nick when u1 changes, ordering vacated nick before claimer.
	mc.CacheUser(&msteamsclient.User{MRI: u2MRI, Email: "alice@other.com", DisplayName: "Alice Two"})

	diff := m.rebuildNamesWithDiff()
	assert.Empty(t, diff.changedUsers, "u1 kept alice while new u2 got suffixed nick")

	// Now u1 changes email to bob@example.com, vacating "alice" for u2 -> u1 must emit before u2!
	mc.CacheUser(&msteamsclient.User{MRI: u1MRI, Email: "bob@example.com", DisplayName: "Bob"})

	diff = m.rebuildNamesWithDiff()
	assert.Equal(t, []string{u1MRI, u2MRI}, diff.changedUsers)

	m.emitUpdatedUsers(diff.changedUsers)

	if assert.Len(t, evCh, 2) {
		ev1 := <-evCh
		ev2 := <-evCh

		if u1, ok := ev1.Data.(*bridge.UserUpdateEvent); assert.True(t, ok) {
			assert.Equal(t, u1MRI, u1.User.User)
			assert.Equal(t, "bob", u1.User.Nick)
		}

		if u2, ok := ev2.Data.(*bridge.UserUpdateEvent); assert.True(t, ok) {
			assert.Equal(t, u2MRI, u2.User.User)
			assert.Equal(t, "alice", u2.User.Nick)
		}
	}

	// Post-Logout: user_updated must be suppressed.
	m.loggedOut.Store(true)
	mc.CacheUser(&msteamsclient.User{MRI: u1MRI, Email: "bob@example.com", DisplayName: "Bob LoggedOut"})
	_ = m.resolveUserInfo(t.Context(), u1MRI, "")
	assert.Empty(t, evCh)
}

func TestMSTeamsStage9bConfigReloadHook(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[msteams]\nForceSyncOnReconnect = true\nHeavySyncThreshold = \"7m\"\nPollFallback = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	mc := msteamsclient.New(msteamsclient.Credentials{AccountType: msteamsclient.AccountWork})
	m := &MSTeams{mc: mc, cfg: cfg}

	m.applyRuntimeConfig(nil, cfg.Current())
	unreg := cfg.RegisterReloadHook(func(next *config.RuntimeConfig) {
		m.applyRuntimeConfig(nil, next)
	})
	t.Cleanup(unreg)

	assert.True(t, mc.ForceSyncOnReconnect)
	assert.Equal(t, 7*time.Minute, mc.CacheClearCutoff)
	assert.True(t, mc.PollFallback)

	err = os.WriteFile(cfgPath, []byte("[msteams]\nForceSyncOnReconnect = false\nHeavySyncThreshold = \"12m\"\nPollFallback = false\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = cfg.Reload()
	if err != nil {
		t.Fatalf("cfg.Reload failed: %v", err)
	}

	assert.False(t, mc.ForceSyncOnReconnect)
	assert.Equal(t, 12*time.Minute, mc.CacheClearCutoff)
	assert.False(t, mc.PollFallback)
}

func TestMSTeamsStage9bEmailOnlyNickChangeAndChannelRename(t *testing.T) {
	const (
		groupID = "19:unnamed-group@thread.v2"
		u1MRI   = "8:orgid:u1"
		u2MRI   = "8:orgid:u2"
		u3MRI   = "8:orgid:u3"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.Contains(r.URL.Path, "/conversations"):
			_, _ = w.Write([]byte(`{"conversations":[{"id":"` + groupID + `","threadProperties":{"threadType":"chat","memberCount":"3"}}]}`))
		case strings.Contains(r.URL.Path, "/v1/threads/"):
			_, _ = w.Write([]byte(`{"id":"` + groupID + `","members":[{"id":"8:orgid:me"},{"id":"` + u1MRI + `","friendlyName":"Alice Smith"},{"id":"` + u2MRI + `","friendlyName":"Carol"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountWork,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // test fixture
			AccountType:      msteamsclient.AccountWork,
			SkypeToken:       "tok",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          "8:orgid:me",
			DisplayName:      "Me",
			Endpoints:        msteamsclient.RegionEndpoints{ChatService: srv.URL, MiddleTier: srv.URL},
		},
	})
	mc.DisableTrouter = true

	err := mc.Login(t.Context())
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	_, err = mc.GetChannelMembers(t.Context(), groupID)
	if err != nil {
		t.Fatalf("GetChannelMembers failed: %v", err)
	}

	evCh := make(chan *bridge.Event, 16)
	m := &MSTeams{
		mc:        mc,
		cfg:       loadTestMSTeamsConfig(t),
		ctx:       t.Context(),
		done:      make(chan struct{}),
		eventChan: evCh,
		chanByID:  make(map[string]string),
		idByChan:  make(map[string]string),
		nickByMRI: make(map[string]string),
		mriByNick: make(map[string]string),
		realByMRI: make(map[string]string),
	}

	m.rebuildNames()
	m.connected.Store(true)
	m.initialLoginDone.Store(true)
	assert.Equal(t, "alice.smith", m.nickForMRI(u1MRI))

	// Email-only enrichment (DisplayName unchanged) must rebuild nicks, emit user_updated,
	// and emit channel_update for the unnamed group chat whose member slug changed.
	mc.CacheUser(&msteamsclient.User{MRI: u1MRI, Email: "asmith@example.com", DisplayName: "Alice Smith"})

	info := m.resolveUserInfo(t.Context(), u1MRI, "")
	if assert.NotNil(t, info) {
		assert.Equal(t, "asmith", info.Nick)
		assert.Equal(t, "Alice Smith", info.Real)
	}

	var sawUserUpdate, sawChanUpdate bool

	for len(evCh) > 0 {
		ev := <-evCh
		if upd, ok := ev.Data.(*bridge.UserUpdateEvent); ok && ev.Type == "user_updated" {
			sawUserUpdate = sawUserUpdate || (upd.User.User == u1MRI && upd.User.Nick == "asmith")
		}

		if cu, ok := ev.Data.(*bridge.ChannelUpdateEvent); ok && ev.Type == "channel_update" {
			sawChanUpdate = sawChanUpdate || (cu.ChannelID == groupID && cu.Name == "asmith-carol")
		}
	}

	assert.True(t, sawUserUpdate, "expected user_updated for email-only nick change")
	assert.True(t, sawChanUpdate, "expected channel_update for unnamed group chat rename")

	// Deduplicated colliding user whose base nick did not change must NOT trigger spurious rebuilds.
	mc.CacheUser(&msteamsclient.User{MRI: u3MRI, Email: "asmith@other.com", DisplayName: "Alice Other"})
	m.rebuildNames()

	collidedNick := m.nickForMRI(u3MRI)
	assert.True(t, strings.HasPrefix(collidedNick, "asmith-"))
	assert.False(t, shouldRebuildUserNick(mc.GetUser(u3MRI), collidedNick, "Alice Other", "user-"+shortHash(u3MRI), false))
}

func TestMSTeamsStartupAuthExpiredAtomicityAndStaleConnectedGuard(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	mc := msteamsclient.New(msteamsclient.Credentials{})

	m := &MSTeams{
		mc:        mc,
		cfg:       loadTestMSTeamsConfig(t),
		ctx:       ctx,
		cancel:    cancel,
		done:      make(chan struct{}),
		eventChan: make(chan *bridge.Event, 8),
		chanByID:  make(map[string]string),
		idByChan:  make(map[string]string),
		nickByMRI: make(map[string]string),
		mriByNick: make(map[string]string),
		realByMRI: make(map[string]string),
	}

	// 1. Stale EventConnected and async OnWsConnect while mc.WsConnected() is false
	// must not flip m.connected true or clear preLoginDisconnected.
	m.connected.Store(false)
	m.handleConnected()
	assert.False(t, m.connected.Load())

	m.preLoginDisconnected.Store(true)
	assert.False(t, m.prepareWsConnect())
	assert.True(t, m.preLoginDisconnected.Load())
	assert.False(t, m.initialConnectPending.Load())

	m.initialLoginDone.Store(true)
	assert.False(t, m.prepareWsConnect())
	assert.False(t, m.connected.Load())
	m.initialLoginDone.Store(false)

	// handleDisconnected clears m.connected when Trouter WS is down.
	m.connected.Store(true)
	m.handleDisconnected(errors.New("trouter dropped"))
	assert.False(t, m.connected.Load())

	// 2. Auth expiry firing while finalizeStartup is waiting on startupMu (after passing
	// rebuildNames and the pre-lock authExpired check) must abort startup under startupMu.
	const syncMarkerMRI = "8:orgid:sync-marker"

	mc.CacheUser(&msteamsclient.User{MRI: syncMarkerMRI, DisplayName: "Sync Marker"})

	m.startupMu.Lock()

	type finalizeRes struct {
		br     bridge.Bridger
		client *msteamsclient.Client
		err    error
	}

	resCh := make(chan finalizeRes, 1)

	go func() {
		br, client, err := m.finalizeStartup(t.Context(), ctx, cancel, mc, nil, nil)
		resCh <- finalizeRes{br: br, client: client, err: err}
	}()

	// Wait deterministically for finalizeStartup to complete rebuildNames() and reach startupMu.Lock().
	assert.Eventually(t, func() bool {
		return m.nickForMRI(syncMarkerMRI) != ""
	}, time.Second, time.Millisecond, "finalizeStartup did not reach rebuildNames")
	time.Sleep(10 * time.Millisecond)

	wrapped := m.recordAuthExpired(msteamsclient.ErrAuthExpired)
	assert.True(t, m.authExpired.Load())

	if !errors.Is(wrapped, bridge.ErrAuthExpired) {
		m.startupMu.Unlock()
		t.Fatalf("expected bridge.ErrAuthExpired, got %v", wrapped)
	}

	m.startupMu.Unlock()

	res := <-resCh
	assert.Nil(t, res.br)
	assert.Nil(t, res.client)

	if !errors.Is(res.err, bridge.ErrAuthExpired) {
		t.Fatalf("expected bridge.ErrAuthExpired from finalizeStartup, got %v", res.err)
	}

	// prepareWsDisconnect also records authExpired under startupMu before returning.
	mDisc := &MSTeams{
		mc:        mc,
		cfg:       loadTestMSTeamsConfig(t),
		ctx:       t.Context(),
		done:      make(chan struct{}),
		eventChan: make(chan *bridge.Event, 8),
	}

	isAuth, shouldNotify, wrappedDisc := mDisc.prepareWsDisconnect(msteamsclient.ErrAuthExpired)
	assert.True(t, isAuth)
	assert.False(t, shouldNotify)
	assert.True(t, mDisc.authExpired.Load())

	if !errors.Is(wrappedDisc, bridge.ErrAuthExpired) {
		t.Fatalf("expected bridge.ErrAuthExpired, got %v", wrappedDisc)
	}
}

func TestMSTeamsRedactMessageLogs(t *testing.T) {
	const sampleErr = "trouter frame error: confidential-teams-chat"

	var logBuf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&logBuf)
	l.SetLevel(logrus.DebugLevel)

	prevLogger := logger
	logger = logrus.NewEntry(l)

	t.Cleanup(func() { logger = prevLogger })

	m := &MSTeams{
		cfg: loadTestMSTeamsConfigWithTOML(t, "RedactMessageLogs = \"content\"\n"),
	}

	m.handleDisconnected(errors.New(sampleErr))
	assert.NotContains(t, logBuf.String(), sampleErr)
	assert.Contains(t, logBuf.String(), "Trouter disconnected: [redacted,")

	logBuf.Reset()

	m.cfg = loadTestMSTeamsConfigWithTOML(t, "RedactMessageLogs = \"off\"\n")
	m.handleDisconnected(errors.New(sampleErr))
	assert.Contains(t, logBuf.String(), sampleErr)
}
