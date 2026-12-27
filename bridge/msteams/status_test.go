package msteams

import (
	"context"
	"encoding/json"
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
	"github.com/42wim/matterircd/utils"
	"github.com/matterbridge/msteamsclient"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func TestMSTeamsOnDemandTimezoneAndStatusNote(t *testing.T) {
	mc := msteamsclient.New(msteamsclient.Credentials{})
	mc.CacheUser(&msteamsclient.User{
		MRI:      "8:orgid:alice",
		TimeZone: "America/New_York",
	})

	now := time.Date(time.Now().UTC().Year()+1, 12, 18, 2, 0, 0, 0, time.UTC) // 13:00 AEDT, 21:00 EST (Dec 17)
	expFuture := now.Add(4 * time.Hour)                                       // 17:00 AEDT, 01:00 EST

	assert.Equal(t, "America/New_York", mc.GetUserTimezone("8:orgid:alice"))
	assert.Equal(t, "21:00", utils.FormatLocalTime(mc.GetUserTimezone("8:orgid:alice"), now))

	userLoc, ok := utils.LoadLocation(mc.GetUserTimezone("8:orgid:alice"))
	assert.True(t, ok)

	formatted := utils.FormatCustomStatus("In a meeting", expFuture, "Australia/Sydney", userLoc, now)
	assert.Equal(t, "In a meeting (Until Today at 17:00, local time: 01:00)", formatted)
}

func newMSTeamsWhoisTestServer(t *testing.T, presenceCalls *atomic.Int32) *httptest.Server {
	t.Helper()

	lastActive := time.Now().Add(-40 * time.Minute).UTC().Format(time.RFC3339)

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/v1/users/ME/conversations":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"conversations": []map[string]any{
					{
						"id": "19:general@thread.tacv2",
						"threadProperties": map[string]any{
							"topic":             "General",
							"threadType":        "topic",
							"productThreadType": "TeamsChannel",
							"spaceThreadTopic":  "Engineering",
						},
						"members": []map[string]any{
							{"id": "8:orgid:me"},
							{"id": "8:orgid:alice"},
						},
					},
					{
						"id": "19:me_alice@unq.gbl.spaces",
						"threadProperties": map[string]any{
							"threadType":        "chat",
							"productThreadType": "OneOnOneChat",
						},
					},
				},
			})
		case "/v1/threads/19:general@thread.tacv2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"members": []map[string]any{
					{"id": "8:orgid:me", "role": "Admin"},
					{"id": "8:orgid:alice", "role": "User", "friendlyName": "Alice Smith"},
				},
			})
		case "/v1/presence/getpresence/":
			presenceCalls.Add(1)

			var req []struct {
				MRI string `json:"mri"`
			}

			_ = json.Unmarshal(body, &req)
			if len(req) == 0 {
				_, _ = w.Write([]byte(`[]`))

				return
			}

			switch req[0].MRI {
			case "8:orgid:alice":
				_ = json.NewEncoder(w).Encode([]map[string]any{{
					"mri": "8:orgid:alice",
					"presence": map[string]any{
						"availability":   "Away",
						"lastActiveTime": lastActive,
						"note":           map[string]any{"message": "At lunch"},
					},
				}})
			case "8:orgid:bob":
				_ = json.NewEncoder(w).Encode([]map[string]any{{
					"mri": "8:orgid:bob",
					"presence": map[string]any{
						"availability":   "Away",
						"lastActiveTime": lastActive,
					},
				}})
			default:
				_, _ = w.Write([]byte(`[]`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestMSTeamsWhoisParity(t *testing.T) {
	var presenceCalls atomic.Int32

	srv := newMSTeamsWhoisTestServer(t, &presenceCalls)
	t.Cleanup(srv.Close)

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[msteams]\nDirectoryURL = \"https://dir.example.org/{nick}?email={email}&first={firstname}&last={lastname}\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountWork,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
			AccountType:      msteamsclient.AccountWork,
			SkypeToken:       "mock-skype-token",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          "8:orgid:me",
			DisplayName:      "Me",
			Endpoints: msteamsclient.RegionEndpoints{
				ChatService: srv.URL,
				MiddleTier:  srv.URL,
				Presence:    srv.URL,
			},
		},
	})
	mc.DisableTrouter = true

	err = mc.Login(t.Context())
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	t.Cleanup(func() {
		_ = mc.Logout(context.Background())
	})

	_, err = mc.GetChannelMembers(t.Context(), "19:general@thread.tacv2")
	if err != nil {
		t.Fatalf("GetChannelMembers failed: %v", err)
	}

	mc.CacheUser(&msteamsclient.User{
		MRI:         "8:orgid:alice",
		DisplayName: "Alice Smith",
		GivenName:   "Alice",
		Surname:     "Smith",
		Email:       "alice@example.org",
		JobTitle:    "Engineer",
		Location:    "Sydney",
		TimeZone:    "UTC",
	})
	mc.CacheUser(&msteamsclient.User{
		MRI:         "8:orgid:bob",
		DisplayName: "Bob Jones",
		TimeZone:    "UTC",
	})
	mc.CacheUser(&msteamsclient.User{
		MRI:         "8:orgid:nopres",
		DisplayName: "No Presence",
		TimeZone:    "UTC",
	})
	mc.CacheUser(&msteamsclient.User{
		MRI:         "8:orgid:ext",
		DisplayName: "External Guest",
		Email:       "guest@partner.org",
		IsExternal:  true,
	})
	mc.CacheUser(&msteamsclient.User{
		MRI:         "28:bot-helper",
		DisplayName: "Helper Bot",
		Email:       "bot@example.org",
		JobTitle:    "Automation",
		IsBot:       true,
	})

	m := &MSTeams{
		mc:        mc,
		cfg:       cfg,
		chanByID:  map[string]string{"19:general@thread.tacv2": "general"},
		idByChan:  map[string]string{"general": "19:general@thread.tacv2"},
		nickByMRI: map[string]string{"8:orgid:alice": "alice", "8:orgid:ext": "ext", "28:bot-helper": "helperbot"},
		mriByNick: map[string]string{"alice": "8:orgid:alice"},
	}

	// Nil-client safety guards across WHOIS methods.
	mNil := &MSTeams{}

	nilStatus, err := mNil.StatusUser(t.Context(), "8:orgid:alice")
	if err != nil {
		t.Fatalf("StatusUser(nil client) error: %v", err)
	}

	assert.Empty(t, nilStatus)
	assert.Equal(t, bridge.UserDetails{}, mNil.UserDetails(t.Context(), "8:orgid:alice"))

	nilChs, err := mNil.GetUserChannels(t.Context(), "8:orgid:alice")
	if err != nil {
		t.Fatalf("GetUserChannels(nil client) error: %v", err)
	}

	assert.Empty(t, nilChs)

	// Fresh verified presence includes Last online, local time, and custom status note, and respects 30s cooldown.
	aliceStatus, err := m.StatusUser(t.Context(), "8:orgid:alice")
	if err != nil {
		t.Fatalf("StatusUser(alice) error: %v", err)
	}

	assert.Contains(t, aliceStatus, "away (Last online ")
	assert.Contains(t, aliceStatus, "local time: ")
	assert.True(t, strings.HasSuffix(aliceStatus, "): At lunch"), "unexpected status: %q", aliceStatus)

	callsAfterAlice := presenceCalls.Load()
	_, _ = m.StatusUser(t.Context(), "8:orgid:alice")
	assert.Equal(t, callsAfterAlice, presenceCalls.Load())

	// Missing presence (p == nil) still formats local time instead of bare "offline".
	noPresStatus, err := m.StatusUser(t.Context(), "8:orgid:nopres")
	if err != nil {
		t.Fatalf("StatusUser(nopres) error: %v", err)
	}

	assert.Contains(t, noPresStatus, "offline (local time: ")

	// Verified presence for bob shows Last online; when refresh later fails on an unverified/stale cache, Last online is omitted.
	bobStatus, err := m.StatusUser(t.Context(), "8:orgid:bob")
	if err != nil {
		t.Fatalf("StatusUser(bob) error: %v", err)
	}

	assert.Contains(t, bobStatus, "away (Last online ")

	// Local SetPresence leaves VerifiedAt == 0, while UserDetails exposes IsBot and suppresses DirectoryURL for bots & external users.
	dAlice := m.UserDetails(t.Context(), "8:orgid:alice")
	assert.False(t, dAlice.IsBot)
	assert.Equal(t, "alice@example.org", dAlice.Email)
	assert.Equal(t, "Engineer (Sydney)", dAlice.Position)
	assert.Contains(t, dAlice.Directory, "https://dir.example.org/alice?email=alice%40example.org&first=Alice&last=Smith")
	assert.NotEmpty(t, dAlice.Photo)

	dExt := m.UserDetails(t.Context(), "8:orgid:ext")
	assert.False(t, dExt.IsBot)
	assert.Empty(t, dExt.Directory)

	dBot := m.UserDetails(t.Context(), "28:bot-helper")
	assert.True(t, dBot.IsBot)
	assert.Empty(t, dBot.Directory)
	assert.Empty(t, dBot.Email)
	assert.Empty(t, dBot.Position)
	assert.NotEmpty(t, dBot.Photo)

	// GetUserChannels returns joined non-DM channels and excludes 1:1 DM.
	chs, err := m.GetUserChannels(t.Context(), "8:orgid:alice")
	if err != nil {
		t.Fatalf("GetUserChannels(alice) error: %v", err)
	}

	assert.Equal(t, []string{"general"}, chs)
}

func TestMSTeamsStatusUserOmitsUnverifiedLastOnline(t *testing.T) {
	now := time.Now()
	staleActivity := now.Add(-time.Hour).Unix()

	assert.Empty(t, verifiedLastOnline("8:orgid:bob", "away", staleActivity, 0, now))
	assert.Empty(t, verifiedLastOnline("8:orgid:bob", "away", staleActivity, now.Add(-10*time.Minute).Unix(), now))
	assert.Empty(t, verifiedLastOnline("8:orgid:bob", "away", now.Add(-5*time.Minute).Unix(), now.Add(-30*time.Second).Unix(), now))
	assert.Contains(t, verifiedLastOnline("8:orgid:bob", "away", staleActivity, now.Add(-30*time.Second).Unix(), now), "Last online ")
	assert.Contains(t, verifiedLastOnline("8:orgid:bob", "online", staleActivity, 0, now), "Last activity ")
}

func TestMSTeamsWhoisStaleFallbackAndUncachedDetails(t *testing.T) {
	var profileCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/v1/users/ME/conversations":
			_, _ = w.Write([]byte(`{"conversations":[]}`))
		case "/v1/me/forceavailability/":
			w.WriteHeader(http.StatusOK)
		case "/v1/presence/getpresence/":
			w.WriteHeader(http.StatusInternalServerError)
		case "/beta/users/fetchShortProfile":
			profileCalls.Add(1)

			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{{
					"mri":            "8:orgid:uncached",
					"displayName":    "Uncached User",
					"givenName":      "Uncached",
					"surname":        "User",
					"email":          "uncached@example.org",
					"jobTitle":       "SRE",
					"officeLocation": "Melbourne",
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	mc := msteamsclient.New(msteamsclient.Credentials{
		AccountType:    msteamsclient.AccountWork,
		ChatServiceURL: srv.URL,
		TokenState: &msteamsclient.TokenState{ //nolint:gosec // mock token in test
			AccountType:      msteamsclient.AccountWork,
			SkypeToken:       "mock-skype-token",
			SkypeTokenExpiry: time.Now().Add(time.Hour),
			UserMRI:          "8:orgid:me",
			DisplayName:      "Me",
			Endpoints: msteamsclient.RegionEndpoints{
				ChatService: srv.URL,
				MiddleTier:  srv.URL,
				Presence:    srv.URL,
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

	mc.CacheUser(&msteamsclient.User{MRI: "8:orgid:me", DisplayName: "Me", TimeZone: "UTC"})

	// Seed an unverified cached presence via SetPresence (VerifiedAt == 0), then fail /getpresence/ with 500.
	err = mc.SetPresence(t.Context(), "away")
	if err != nil {
		t.Fatalf("SetPresence failed: %v", err)
	}

	m := &MSTeams{
		mc:        mc,
		cfg:       loadTestMSTeamsConfig(t),
		chanByID:  make(map[string]string),
		idByChan:  make(map[string]string),
		nickByMRI: make(map[string]string),
		mriByNick: make(map[string]string),
	}

	// End-to-end 500 fallback keeps cached status and local time without showing unverified Last online.
	status, err := m.StatusUser(t.Context(), "8:orgid:me")
	if err != nil {
		t.Fatalf("StatusUser(me) error: %v", err)
	}

	assert.Contains(t, status, "away (local time: ")
	assert.NotContains(t, status, "Last online")

	// Uncached UserDetails resolves via ResolveUserOnce and caches the profile.
	d := m.UserDetails(t.Context(), "8:orgid:uncached")
	assert.False(t, d.IsBot)
	assert.Equal(t, "uncached@example.org", d.Email)
	assert.Equal(t, "SRE (Melbourne)", d.Position)
	assert.Equal(t, int32(1), profileCalls.Load())

	// Second UserDetails hits cache with 0 extra fetchShortProfile calls.
	d2 := m.UserDetails(t.Context(), "8:orgid:uncached")
	assert.Equal(t, d, d2)
	assert.Equal(t, int32(1), profileCalls.Load())
}
