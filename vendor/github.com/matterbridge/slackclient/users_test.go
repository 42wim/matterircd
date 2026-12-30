package slackclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
)

type deadlineInspectTransport struct {
	base       http.RoundTripper
	onDeadline func(path string, remaining time.Duration, hasDeadline bool)
}

func (rt *deadlineInspectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt.onDeadline != nil {
		deadline, ok := req.Context().Deadline()

		var rem time.Duration
		if ok {
			rem = time.Until(deadline)
		}

		rt.onDeadline(req.URL.Path, rem, ok)
	}

	return rt.base.RoundTrip(req)
}

func newMockSlackClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()

	return newMockSlackClientWithInspector(t, handler, nil)
}

func newMockSlackClientWithInspector(t *testing.T, handler http.HandlerFunc, onDeadline func(path string, remaining time.Duration, hasDeadline bool)) *Client {
	t.Helper()

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	hc := &http.Client{
		Transport: &deadlineInspectTransport{
			base:       srv.Client().Transport,
			onDeadline: onDeadline,
		},
	}

	c := New(Credentials{Token: "mock-token"}) //nolint:gosec // test token
	c.sc = slack.New("mock-token", slack.OptionAPIURL(srv.URL+"/"), slack.OptionHTTPClient(hc))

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
	var (
		calls       atomic.Int32
		sawDeadline atomic.Bool
		withinCap   atomic.Bool
		release     = make(chan struct{})
	)
	defer close(release)

	c := newMockSlackClientWithInspector(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users.getPresence" {
			http.NotFound(w, r)

			return
		}

		calls.Add(1)

		if r.FormValue("user") == "U_SLOW" {
			select {
			case <-r.Context().Done():
			case <-release:
			}

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":       true,
			"presence": presenceActive,
			"online":   true,
		})
	}, func(path string, remaining time.Duration, hasDeadline bool) {
		if path == "/users.getPresence" && hasDeadline {
			sawDeadline.Store(true)

			if remaining > 0 && remaining <= presenceFetchTimeout {
				withinCap.Store(true)
			}
		}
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
	assert.True(t, sawDeadline.Load(), "expected GetUserPresence to attach a fetch deadline")
	assert.True(t, withinCap.Load(), "expected GetUserPresence deadline <= presenceFetchTimeout")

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

func TestGetUserPresenceMissedStateTransitions(t *testing.T) {
	var replyPresence atomic.Value

	c := newMockSlackClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users.getPresence" {
			http.NotFound(w, r)

			return
		}

		p, _ := replyPresence.Load().(string)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":       true,
			"presence": p,
			"online":   p == presenceActive,
		})
	})

	oldTS := time.Now().Unix() - 3*3600

	// Missed away -> active transition must advance LastActivity to ~now instead of reusing 3h-old away timestamp.
	c.Lock()
	c.presences["U_BACK"] = presenceEntry{
		presence: slack.UserPresence{
			Presence:     presenceAway,
			LastActivity: slack.JSONTime(oldTS),
		},
		verifiedAt: oldTS,
	}
	// Missed active -> away transition must clear stale LastActivity rather than reporting 3h-old active timestamp.
	c.presences["U_GONE"] = presenceEntry{
		presence: slack.UserPresence{
			Presence:     presenceActive,
			Online:       true,
			LastActivity: slack.JSONTime(oldTS),
		},
		verifiedAt: oldTS,
	}
	c.Unlock()

	replyPresence.Store(presenceActive)

	back, err := c.GetUserPresence(t.Context(), "U_BACK")
	if err != nil {
		t.Fatalf("GetUserPresence(U_BACK) failed: %v", err)
	}

	assert.Equal(t, presenceActive, back.Presence)
	assert.Greater(t, int64(back.LastActivity), oldTS+3600)

	replyPresence.Store(presenceAway)

	gone, err := c.GetUserPresence(t.Context(), "U_GONE")
	if err != nil {
		t.Fatalf("GetUserPresence(U_GONE) failed: %v", err)
	}

	assert.Equal(t, presenceAway, gone.Presence)
	assert.Zero(t, gone.LastActivity)
}

func TestGetUserPresenceMidFlightCancelClearsCooldown(t *testing.T) {
	var (
		calls   atomic.Int32
		started = make(chan struct{}, 1)
		release = make(chan struct{})
	)
	defer close(release)

	c := newMockSlackClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users.getPresence" {
			http.NotFound(w, r)

			return
		}

		if calls.Add(1) == 1 {
			started <- struct{}{}

			select {
			case <-r.Context().Done():
			case <-release:
			}

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":       true,
			"presence": presenceActive,
			"online":   true,
		})
	})

	c.UpdatePresence("U1", presenceAway)

	reqCtx, cancel := context.WithCancel(t.Context())

	go func() {
		<-started
		cancel()
	}()

	fb, err := c.GetUserPresence(reqCtx, "U1")
	if err != nil {
		t.Fatalf("expected cached fallback on mid-flight cancel, got err=%v", err)
	}

	assert.Equal(t, presenceAway, fb.Presence)

	// Cooldown was cleared on caller cancellation, so an immediate fresh call fetches live state.
	fresh, err := c.GetUserPresence(t.Context(), "U1")
	if err != nil {
		t.Fatalf("expected immediate retry after caller cancel, got err=%v", err)
	}

	assert.Equal(t, presenceActive, fresh.Presence)
	assert.Equal(t, int32(2), calls.Load())
}

func TestGetUserChannelsTimeoutBound(t *testing.T) {
	var (
		sawDeadline atomic.Bool
		withinCap   atomic.Bool
		release     = make(chan struct{})
	)
	defer close(release)

	c := newMockSlackClientWithInspector(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users.conversations" {
			http.NotFound(w, r)

			return
		}

		if r.FormValue("user") == "U_SLOW" {
			select {
			case <-r.Context().Done():
			case <-release:
			}

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":       true,
			"channels": []map[string]any{{"id": "C1", "name": "general"}},
		})
	}, func(path string, remaining time.Duration, hasDeadline bool) {
		if path == "/users.conversations" && hasDeadline {
			sawDeadline.Store(true)

			if remaining > 0 && remaining <= userChannelsTimeout {
				withinCap.Store(true)
			}
		}
	})

	chs, err := c.GetUserChannels(t.Context(), "U1")
	if err != nil {
		t.Fatalf("GetUserChannels failed: %v", err)
	}

	assert.Equal(t, []string{"general"}, chs)
	assert.True(t, sawDeadline.Load(), "expected GetUserChannels to attach a fetch deadline")
	assert.True(t, withinCap.Load(), "expected GetUserChannels deadline <= userChannelsTimeout")

	// Cached stale entry is returned on timeout fallback.
	c.Lock()
	c.userChannels["U_SLOW"] = userChannelsEntry{
		channels:  []string{"cached-chan"},
		fetchedAt: time.Now().Add(-time.Hour).Unix(),
	}
	c.Unlock()

	shortCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	fb, err := c.GetUserChannels(shortCtx, "U_SLOW")
	if err != nil {
		t.Fatalf("expected cached fallback on GetUserChannels timeout, got err=%v", err)
	}

	assert.Equal(t, []string{"cached-chan"}, fb)
}

func TestStartUserPrefetchReplacementCompletesUsersList(t *testing.T) {
	var (
		callCount    atomic.Int32
		firstStarted = make(chan struct{}, 1)
		release      = make(chan struct{})
		firstDone    atomic.Int32
		secondDone   atomic.Int32
	)
	defer close(release)

	c := newMockSlackClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users.list" {
			http.NotFound(w, r)

			return
		}

		n := callCount.Add(1)
		if n == 1 {
			firstStarted <- struct{}{}

			select {
			case <-r.Context().Done():
			case <-release:
			}

			return
		}

		w.Header().Set("Content-Type", "application/json")

		if r.FormValue("cursor") == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":                true,
				"members":           []map[string]any{{"id": "U1", "name": "alice"}},
				"response_metadata": map[string]any{"next_cursor": "page2"},
			})

			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":                true,
			"members":           []map[string]any{{"id": "U2", "name": "bob"}},
			"response_metadata": map[string]any{"next_cursor": ""},
		})
	})

	c.StartUserPrefetch(t.Context(), 0, func() { firstDone.Add(1) })
	<-firstStarted

	c.StartUserPrefetch(t.Context(), 2*time.Second, func() { secondDone.Add(1) })

	assert.True(t, c.usersLoaded.Load(), "replacement prefetch must complete pagination and set usersLoaded=true")
	assert.Zero(t, firstDone.Load(), "canceled first prefetch must not fire onDone")
	assert.Equal(t, int32(1), secondDone.Load(), "replacement prefetch must fire onDone once")
	assert.NotNil(t, c.GetUser("U1"))
	assert.NotNil(t, c.GetUser("U2"))

	// Deterministic wait-then-retry check: a waiter observing an in-flight run that
	// exits without completing (completed=false) must claim initUsersRun and paginate
	// even when usersLoaded was already true from an earlier login.
	var (
		retryCalls atomic.Int32
		retryDone  atomic.Int32
	)

	c2 := newMockSlackClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users.list" {
			http.NotFound(w, r)

			return
		}

		retryCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":      true,
			"members": []map[string]any{{"id": "U3", "name": "charlie"}},
		})
	})
	c2.usersLoaded.Store(true)

	canceledRun := &userInitRun{done: make(chan struct{})}

	c2.initUsersMu.Lock()
	c2.initUsersRun = canceledRun
	c2.initUsersMu.Unlock()

	go func() {
		time.Sleep(20 * time.Millisecond)

		c2.initUsersMu.Lock()
		c2.initUsersRun = nil
		c2.initUsersMu.Unlock()

		close(canceledRun.done)
	}()

	c2.StartUserPrefetch(t.Context(), 2*time.Second, func() { retryDone.Add(1) })

	assert.Equal(t, int32(1), retryCalls.Load(), "waiter must paginate after canceled in-flight run exits")
	assert.Equal(t, int32(1), retryDone.Load())
	assert.NotNil(t, c2.GetUser("U3"))
}

func TestRefreshJoinedConversationsReturnsCanceledError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	c := newMockSlackClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users.conversations" {
			http.NotFound(w, r)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":       true,
			"channels": []map[string]any{{"id": "C_NEW", "name": "newchan"}},
		})

		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}

		// Cancel ctx as the page completes so fetchJoinedConversationPages can
		// return err == nil while ctx.Err() == context.Canceled.
		cancel()
	})

	_, err := c.refreshJoinedConversations(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	c.RLock()
	_, cached := c.channelData["C_NEW"]
	c.RUnlock()

	assert.False(t, cached, "canceled refresh must not apply partial snapshot")
}
