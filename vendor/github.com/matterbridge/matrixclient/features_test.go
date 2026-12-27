package matrixclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type matrixDeadlineTransport struct {
	base       http.RoundTripper
	onDeadline func(path string, remaining time.Duration, hasDeadline bool)
}

func (rt *matrixDeadlineTransport) RoundTrip(req *http.Request) (*http.Response, error) {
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

func newMockMatrixClient(t *testing.T, handler http.HandlerFunc, onDeadline func(path string, remaining time.Duration, hasDeadline bool)) *Client {
	t.Helper()

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	mc, err := mautrix.NewClient(srv.URL, "@me:example.org", "tok")
	if err != nil {
		t.Fatalf("mautrix.NewClient failed: %v", err)
	}

	mc.Client = &http.Client{
		Transport: &matrixDeadlineTransport{
			base:       srv.Client().Transport,
			onDeadline: onDeadline,
		},
	}

	return &Client{
		mc:              mc,
		channels:        make(map[id.RoomID]*Channel),
		users:           make(map[id.UserID]*User),
		presence:        make(map[id.UserID]Presence),
		presenceFetched: make(map[id.UserID]int64),
		avatarCache:     make(map[id.UserID]avatarCacheEntry),
		avatarInFlight:  make(map[id.UserID]chan struct{}),
	}
}

func TestStatusVerifiedAtAndExpirePresence(t *testing.T) {
	c := &Client{
		users:    map[id.UserID]*User{"@alice:example.org": {ID: "@alice:example.org"}},
		presence: make(map[id.UserID]Presence),
	}

	c.setPresence("@alice:example.org", event.PresenceUnavailable, "", 30*60*1000)

	if c.StatusVerifiedAt("@alice:example.org") == 0 {
		t.Fatal("expected StatusVerifiedAt to be stamped when last_active_ago > 0")
	}

	// Local expirePresence downgrade must clear verifiedAt so fallback won't treat it as server-verified.
	c.expirePresence(time.Now())

	if c.GetStatus("@alice:example.org") != StatusOffline {
		t.Fatalf("expected offline after expirePresence, got %q", c.GetStatus("@alice:example.org"))
	}

	if c.StatusVerifiedAt("@alice:example.org") != 0 {
		t.Fatalf("expected expirePresence to clear verifiedAt, got %d", c.StatusVerifiedAt("@alice:example.org"))
	}

	// Presence without last_active_ago leaves StatusVerifiedAt == 0.
	c.setPresence("@alice:example.org", event.PresenceOnline, "", 0)

	if c.StatusVerifiedAt("@alice:example.org") != 0 {
		t.Fatalf("expected StatusVerifiedAt == 0 when agoMS == 0, got %d", c.StatusVerifiedAt("@alice:example.org"))
	}
}

func TestUpdateStatusDeadlineAndCooldown(t *testing.T) {
	var (
		calls       atomic.Int32
		sawDeadline atomic.Bool
		withinCap   atomic.Bool
	)

	c := newMockMatrixClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path != "/_matrix/client/v3/presence/@alice:example.org/status" {
			http.NotFound(w, r)

			return
		}

		calls.Add(1)

		_, _ = w.Write([]byte(`{"presence":"unavailable","last_active_ago":2400000}`))
	}, func(path string, remaining time.Duration, hasDeadline bool) {
		if path == "/_matrix/client/v3/presence/@alice:example.org/status" && hasDeadline {
			sawDeadline.Store(true)

			if remaining > 0 && remaining <= inactiveFetchTimeout {
				withinCap.Store(true)
			}
		}
	})

	err := c.UpdateStatus(t.Context(), "@alice:example.org")
	if err != nil {
		t.Fatalf("UpdateStatus failed: %v", err)
	}

	if calls.Load() != 1 || !sawDeadline.Load() || !withinCap.Load() || c.StatusVerifiedAt("@alice:example.org") == 0 {
		t.Fatalf("unexpected UpdateStatus state: calls=%d deadline=%v/%v verified=%d",
			calls.Load(), sawDeadline.Load(), withinCap.Load(), c.StatusVerifiedAt("@alice:example.org"))
	}

	// Subsequent call within 30s cooldown reuses cache.
	err = c.UpdateStatus(t.Context(), "@alice:example.org")
	if err != nil || calls.Load() != 1 {
		t.Fatalf("expected cooldown hit with 0 extra calls, err=%v calls=%d", err, calls.Load())
	}
}

func TestUpdateStatusCancelDoesNotPoisonCooldown(t *testing.T) {
	var (
		calls   atomic.Int32
		started = make(chan struct{}, 1)
		release = make(chan struct{})
	)
	defer close(release)

	c := newMockMatrixClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path != "/_matrix/client/v3/presence/@alice:example.org/status" {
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

		_, _ = w.Write([]byte(`{"presence":"unavailable","last_active_ago":2400000}`))
	}, nil)

	c.presence["@alice:example.org"] = Presence{Status: StatusOffline, LastActivityAt: time.Now().Add(-time.Hour).UnixMilli()}

	// Pre-canceled ctx falls back to cache without making an HTTP call or stamping cooldown.
	preCanceled, cancelPre := context.WithCancel(t.Context())
	cancelPre()

	err := c.UpdateStatus(preCanceled, "@alice:example.org")
	if err != nil || calls.Load() != 0 {
		t.Fatalf("expected cached fallback with 0 calls on pre-canceled ctx, err=%v calls=%d", err, calls.Load())
	}

	// Mid-flight caller cancel clears cooldown so an immediate retry succeeds and stamps verifiedAt.
	reqCtx, cancelReq := context.WithCancel(t.Context())

	go func() {
		<-started
		cancelReq()
	}()

	err = c.UpdateStatus(reqCtx, "@alice:example.org")
	if err != nil {
		t.Fatalf("expected cached fallback on mid-flight cancel, got %v", err)
	}

	err = c.UpdateStatus(t.Context(), "@alice:example.org")
	if err != nil || calls.Load() != 2 || c.StatusVerifiedAt("@alice:example.org") == 0 {
		t.Fatalf("expected immediate retry after caller cancel, err=%v calls=%d verified=%d",
			err, calls.Load(), c.StatusVerifiedAt("@alice:example.org"))
	}
}

func TestGetUserAvatarURLCachingAndNotFound(t *testing.T) {
	var (
		aliceCalls  atomic.Int32
		missingCall atomic.Int32
		sawDeadline atomic.Bool
		withinCap   atomic.Bool
	)

	c := newMockMatrixClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/_matrix/client/v3/profile/@alice:example.org/avatar_url":
			aliceCalls.Add(1)

			_, _ = w.Write([]byte(`{"avatar_url":"mxc://example.org/alice123"}`))
		case "/_matrix/client/v3/profile/@missing:example.org/avatar_url":
			missingCall.Add(1)
			w.WriteHeader(http.StatusNotFound)

			_, _ = w.Write([]byte(`{"errcode":"M_NOT_FOUND","error":"not found"}`))
		default:
			http.NotFound(w, r)
		}
	}, func(path string, remaining time.Duration, hasDeadline bool) {
		if path == "/_matrix/client/v3/profile/@alice:example.org/avatar_url" && hasDeadline {
			sawDeadline.Store(true)

			if remaining > 0 && remaining <= inactiveFetchTimeout {
				withinCap.Store(true)
			}
		}
	})

	u1 := c.GetUserAvatarURL(t.Context(), "@alice:example.org")
	u2 := c.GetUserAvatarURL(t.Context(), "@alice:example.org")

	if u1 == "" || u1 != u2 || aliceCalls.Load() != 1 || !sawDeadline.Load() || !withinCap.Load() {
		t.Fatalf("unexpected avatar cache result: u1=%q u2=%q calls=%d deadline=%v/%v",
			u1, u2, aliceCalls.Load(), sawDeadline.Load(), withinCap.Load())
	}

	if got := c.GetUserAvatarURL(t.Context(), "@missing:example.org"); got != "" {
		t.Fatalf("expected empty avatar for M_NOT_FOUND, got %q", got)
	}

	if got := c.GetUserAvatarURL(t.Context(), "@missing:example.org"); got != "" || missingCall.Load() != 1 {
		t.Fatalf("expected negative cache hit, got=%q calls=%d", got, missingCall.Load())
	}
}

func TestGetUserAvatarURLSingleflightDedup(t *testing.T) {
	var (
		bobCalls   atomic.Int32
		bobGate    = make(chan struct{})
		bobEntered = make(chan struct{}, 4)
		release    = make(chan struct{})
	)
	defer close(release)

	c := newMockMatrixClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path != "/_matrix/client/v3/profile/@bob:example.org/avatar_url" {
			http.NotFound(w, r)

			return
		}

		bobCalls.Add(1)

		bobEntered <- struct{}{}

		select {
		case <-bobGate:
		case <-release:
		}

		_, _ = w.Write([]byte(`{"avatar_url":"mxc://example.org/bob456"}`))
	}, nil)

	var wg sync.WaitGroup

	results := make([]string, 4)
	for i := range results {
		wg.Go(func() {
			results[i] = c.GetUserAvatarURL(t.Context(), "@bob:example.org")
		})
	}

	<-bobEntered
	close(bobGate)
	wg.Wait()

	if bobCalls.Load() != 1 {
		t.Fatalf("expected 1 singleflight avatar call, got %d", bobCalls.Load())
	}

	for i, got := range results {
		if got == "" || got != results[0] {
			t.Fatalf("worker %d got %q, want %q", i, got, results[0])
		}
	}
}

func TestGetUserAvatarURLStaleFallbackAndRoomHasCachedMember(t *testing.T) {
	c := newMockMatrixClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}, nil)

	// Expired cached avatar URL is returned as fallback when refresh fails with 500.
	c.avatarCache["@alice:example.org"] = avatarCacheEntry{
		url:       "https://example.org/media/alice",
		fetchedAt: time.Now().Add(-time.Hour).Unix(),
	}

	if got := c.GetUserAvatarURL(t.Context(), "@alice:example.org"); got != "https://example.org/media/alice" {
		t.Fatalf("expected stale avatar fallback on 500, got %q", got)
	}

	// RoomHasCachedMember checks ch.Members without network I/O.
	c.channels["!room:example.org"] = &Channel{
		ID:      "!room:example.org",
		Members: map[id.UserID]*User{"@alice:example.org": {ID: "@alice:example.org"}},
	}

	if !c.RoomHasCachedMember("!room:example.org", "@alice:example.org") ||
		c.RoomHasCachedMember("!room:example.org", "@bob:example.org") ||
		c.RoomHasCachedMember("!other:example.org", "@alice:example.org") {
		t.Fatal("unexpected RoomHasCachedMember result")
	}
}
