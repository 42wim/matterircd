package msteams

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/msteamsclient"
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

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, nil, 0o600)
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

	parentUser, suffix := m.buildReactionReplySuffix("msg-1", &msteamsclient.ChatMessage{ContentText: "hello"}, rc)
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
			_ = json.NewEncoder(w).Encode(map[string]any{"OriginalArrivalTime": 1700000000300})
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
