package slackclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
)

func newMockSlackClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c := New(Credentials{Token: "mock-token"}) //nolint:gosec // test token
	c.sc = slack.New("mock-token", slack.OptionAPIURL(srv.URL+"/"))

	return c
}

func TestStaleFilteredPresence(t *testing.T) {
	now := time.Now().Unix()

	// Away entry with unverified timestamp omits LastActivity.
	unverified := presenceEntry{
		presence: slack.UserPresence{
			Presence:     presenceAway,
			LastActivity: slack.JSONTime(now - 3600),
		},
	}
	assert.Zero(t, staleFilteredPresence(unverified, now).LastActivity)

	// Away entry verified > 5 minutes ago omits LastActivity.
	stale := presenceEntry{
		presence: slack.UserPresence{
			Presence:     presenceAway,
			LastActivity: slack.JSONTime(now - 3600),
		},
		verifiedAt: now - int64(presenceStaleTTL.Seconds()) - 1,
	}
	assert.Zero(t, staleFilteredPresence(stale, now).LastActivity)

	// Away entry verified within 5 minutes preserves LastActivity.
	fresh := presenceEntry{
		presence: slack.UserPresence{
			Presence:     presenceAway,
			LastActivity: slack.JSONTime(now - 3600),
		},
		verifiedAt: now - 60,
	}
	assert.Equal(t, slack.JSONTime(now-3600), staleFilteredPresence(fresh, now).LastActivity)

	// Active entry preserves LastActivity.
	active := presenceEntry{
		presence: slack.UserPresence{
			Presence:     presenceActive,
			Online:       true,
			LastActivity: slack.JSONTime(now - 10),
		},
	}
	assert.Equal(t, slack.JSONTime(now-10), staleFilteredPresence(active, now).LastActivity)
}

func TestGetUserPresenceConcurrentCooldownAndTimeout(t *testing.T) {
	var calls atomic.Int32

	c := newMockSlackClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users.getPresence" {
			http.NotFound(w, r)

			return
		}

		calls.Add(1)

		if r.FormValue("user") == "U_SLOW" {
			<-r.Context().Done()

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":       true,
			"presence": presenceActive,
			"online":   true,
		})
	})

	c.UpdatePresence("U_CACHED", presenceAway)
	c.UpdatePresence("U_SLOW", presenceAway)

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			_, _ = c.GetUserPresence(t.Context(), "U_CACHED")
		})
	}

	wg.Wait()

	assert.Equal(t, int32(1), calls.Load())

	shortCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	slow, err := c.GetUserPresence(shortCtx, "U_SLOW")
	if err != nil {
		t.Fatalf("expected cached fallback on timeout, got err=%v", err)
	}

	assert.Equal(t, presenceAway, slow.Presence)
}

func TestGetUserPresencePreservesLiveLastActivityAndFiltersStaleFallback(t *testing.T) {
	var (
		calls atomic.Int32
		fail  atomic.Bool
	)

	c := newMockSlackClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users.getPresence" {
			http.NotFound(w, r)

			return
		}

		calls.Add(1)

		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)

			return
		}

		// Peer users.getPresence omits last_activity (0).
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":       true,
			"presence": presenceAway,
			"online":   false,
		})
	})

	// active -> away records live LastActivity, and users.getPresence with last_activity=0 preserves it.
	c.UpdatePresence("U1", presenceActive)
	c.UpdatePresence("U1", presenceAway)

	up, err := c.GetUserPresence(t.Context(), "U1")
	if err != nil {
		t.Fatalf("GetUserPresence failed: %v", err)
	}

	assert.Equal(t, presenceAway, up.Presence)
	assert.NotZero(t, up.LastActivity)

	// Stale unverified fallback must stay filtered on both the failing call and cooldown hits.
	staleTime := time.Now().Unix() - int64(presenceStaleTTL.Seconds()) - 60

	c.Lock()
	c.presences["U2"] = presenceEntry{
		presence: slack.UserPresence{
			Presence:     presenceAway,
			LastActivity: slack.JSONTime(staleTime),
		},
		verifiedAt: staleTime,
	}
	c.Unlock()
	fail.Store(true)

	fb1, err := c.GetUserPresence(t.Context(), "U2")
	if err != nil {
		t.Fatalf("expected stale fallback on error, got err=%v", err)
	}

	assert.Zero(t, fb1.LastActivity)

	beforeCooldown := calls.Load()

	fb2, err := c.GetUserPresence(t.Context(), "U2")
	if err != nil {
		t.Fatalf("expected cooldown fallback on error, got err=%v", err)
	}

	assert.Zero(t, fb2.LastActivity)
	assert.Equal(t, beforeCooldown, calls.Load())
}

func TestGetUserPresenceCanceledContext(t *testing.T) {
	c := newMockSlackClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	c.UpdatePresence("U1", presenceActive)

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	cached, err := c.GetUserPresence(canceledCtx, "U1")
	if err != nil || cached == nil {
		t.Fatalf("expected cached fallback on canceled ctx, got cached=%+v err=%v", cached, err)
	}

	assert.Equal(t, presenceActive, cached.Presence)

	_, err = c.GetUserPresence(canceledCtx, "U_MISSING")
	assert.ErrorIs(t, err, context.Canceled)
}
