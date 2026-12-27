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
		avatarInFlight:  make(map[id.UserID]*avatarFlight),
		invitations:     make(map[id.RoomID]Invitation),
		leftRooms:       make(map[id.RoomID]struct{}),
	}
}

func TestStatusVerifiedAtAndExpirePresence(t *testing.T) {
	c := &Client{
		users:           map[id.UserID]*User{"@alice:example.org": {ID: "@alice:example.org"}},
		presence:        make(map[id.UserID]Presence),
		presenceFetched: map[id.UserID]int64{"@alice:example.org": time.Now().UnixNano()},
	}

	c.setPresence("@alice:example.org", event.PresenceUnavailable, "", 30*60*1000)

	if c.StatusVerifiedAt("@alice:example.org") == 0 {
		t.Fatal("expected StatusVerifiedAt to be stamped when last_active_ago > 0")
	}

	// Within freshStatusMinInterval, expirePresence must not downgrade a freshly confirmed status.
	c.expirePresence(time.Now())

	if c.GetStatus("@alice:example.org") != StatusAway || c.StatusVerifiedAt("@alice:example.org") == 0 {
		t.Fatalf("expected freshly verified away to survive expirePresence, status=%q verified=%d",
			c.GetStatus("@alice:example.org"), c.StatusVerifiedAt("@alice:example.org"))
	}

	// After freshStatusMinInterval, local expirePresence downgrade clears verifiedAt and presenceFetched.
	c.expirePresence(time.Now().Add(freshStatusMinInterval + time.Second))

	if c.GetStatus("@alice:example.org") != StatusOffline {
		t.Fatalf("expected offline after expirePresence, got %q", c.GetStatus("@alice:example.org"))
	}

	if c.StatusVerifiedAt("@alice:example.org") != 0 || c.presenceFetched["@alice:example.org"] != 0 {
		t.Fatalf("expected expirePresence to clear verifiedAt and presenceFetched, verified=%d fetched=%d",
			c.StatusVerifiedAt("@alice:example.org"), c.presenceFetched["@alice:example.org"])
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

	// RoomHasCachedMember checks ch.Members without network I/O and excludes nil, invited, and left rooms.
	c.channels["!room:example.org"] = &Channel{
		ID:      "!room:example.org",
		Members: map[id.UserID]*User{"@alice:example.org": {ID: "@alice:example.org"}},
	}
	c.channels["!invited:example.org"] = &Channel{
		ID:      "!invited:example.org",
		Members: map[id.UserID]*User{"@alice:example.org": {ID: "@alice:example.org"}},
	}
	c.invitations["!invited:example.org"] = Invitation{RoomID: "!invited:example.org"}
	c.channels["!left:example.org"] = &Channel{
		ID:      "!left:example.org",
		Members: map[id.UserID]*User{"@alice:example.org": {ID: "@alice:example.org"}},
	}
	c.leftRooms["!left:example.org"] = struct{}{}
	c.channels["!nil:example.org"] = nil

	var nilClient *Client

	if nilClient.RoomHasCachedMember("!room:example.org", "@alice:example.org") ||
		c.RoomHasCachedMember("", "@alice:example.org") ||
		c.RoomHasCachedMember("!room:example.org", "") ||
		!c.RoomHasCachedMember("!room:example.org", "@alice:example.org") ||
		c.RoomHasCachedMember("!room:example.org", "@bob:example.org") ||
		c.RoomHasCachedMember("!other:example.org", "@alice:example.org") ||
		c.RoomHasCachedMember("!invited:example.org", "@alice:example.org") ||
		c.RoomHasCachedMember("!left:example.org", "@alice:example.org") ||
		c.RoomHasCachedMember("!nil:example.org", "@alice:example.org") {
		t.Fatal("unexpected RoomHasCachedMember result")
	}
}

func TestUpdateStatusUncachedErrorAndOverlappingReservation(t *testing.T) {
	var (
		calls   atomic.Int32
		gate    = make(chan struct{})
		entered = make(chan struct{}, 2)
		release = make(chan struct{})
	)
	defer close(release)

	c := newMockMatrixClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path != "/_matrix/client/v3/presence/@alice:example.org/status" {
			http.NotFound(w, r)

			return
		}

		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusInternalServerError)
		case 2:
			entered <- struct{}{}

			select {
			case <-gate:
			case <-release:
			}

			w.WriteHeader(http.StatusInternalServerError)
		default:
			_, _ = w.Write([]byte(`{"presence":"unavailable","last_active_ago":2400000}`))
		}
	}, nil)

	// Uncached 500 returns error and clears presenceFetched so retry proceeds immediately.
	err := c.UpdateStatus(t.Context(), "@alice:example.org")
	if err == nil {
		t.Fatal("expected error for uncached 500")
	}

	// Start slow failing Call 2 while still uncached, then let Call 3 succeed before Call 2 finishes.
	call2Done := make(chan error, 1)

	go func() {
		call2Done <- c.UpdateStatus(t.Context(), "@alice:example.org")
	}()

	<-entered

	err = c.UpdateStatus(t.Context(), "@alice:example.org")
	if err != nil {
		t.Fatalf("Call 3 failed: %v", err)
	}

	close(gate)

	call2Err := <-call2Done
	if call2Err == nil {
		t.Fatal("expected error from failing Call 2")
	}

	// Call 2's late error cleanup must not erase Call 3's active cooldown reservation.
	err = c.UpdateStatus(t.Context(), "@alice:example.org")
	if err != nil || calls.Load() != 3 {
		t.Fatalf("expected cooldown hit after overlapping failure, err=%v calls=%d", err, calls.Load())
	}
}

func TestGetUserAvatarURLTransientErrorDedup(t *testing.T) {
	var (
		calls   atomic.Int32
		gate    = make(chan struct{})
		entered = make(chan struct{}, 4)
		release = make(chan struct{})
	)
	defer close(release)

	c := newMockMatrixClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_matrix/client/v3/profile/@alice:example.org/avatar_url" {
			http.NotFound(w, r)

			return
		}

		calls.Add(1)

		entered <- struct{}{}

		select {
		case <-gate:
		case <-release:
		}

		w.WriteHeader(http.StatusInternalServerError)
	}, nil)

	c.avatarCache["@alice:example.org"] = avatarCacheEntry{
		url:       "https://example.org/media/stale",
		fetchedAt: time.Now().Add(-time.Hour).Unix(),
	}

	// Pre-canceled ctx returns stale fallback without making any HTTP call.
	preCanceled, cancelPre := context.WithCancel(t.Context())
	cancelPre()

	if got := c.GetUserAvatarURL(preCanceled, "@alice:example.org"); got != "https://example.org/media/stale" || calls.Load() != 0 {
		t.Fatalf("expected stale fallback with 0 calls on pre-canceled ctx, got=%q calls=%d", got, calls.Load())
	}

	// Concurrent callers share a single 500 failure instead of cascading retries.
	var wg sync.WaitGroup

	results := make([]string, 4)
	for i := range results {
		wg.Go(func() {
			results[i] = c.GetUserAvatarURL(t.Context(), "@alice:example.org")
		})
	}

	<-entered
	close(gate)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("expected 1 deduplicated HTTP call on transient 500, got %d", calls.Load())
	}

	for i, got := range results {
		if got != "https://example.org/media/stale" {
			t.Fatalf("worker %d got %q, want stale fallback", i, got)
		}
	}
}

func TestGetUserAvatarURLLeaderCancelLetsWaiterRetry(t *testing.T) {
	var (
		calls   atomic.Int32
		entered = make(chan struct{}, 2)
		release = make(chan struct{})
	)
	defer close(release)

	c := newMockMatrixClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path != "/_matrix/client/v3/profile/@carol:example.org/avatar_url" {
			http.NotFound(w, r)

			return
		}

		if calls.Add(1) == 1 {
			entered <- struct{}{}

			select {
			case <-r.Context().Done():
			case <-release:
			}

			return
		}

		_, _ = w.Write([]byte(`{"avatar_url":"mxc://example.org/carol789"}`))
	}, nil)

	leaderCtx, cancelLeader := context.WithCancel(t.Context())
	leaderDone := make(chan string, 1)

	go func() {
		leaderDone <- c.GetUserAvatarURL(leaderCtx, "@carol:example.org")
	}()

	<-entered

	waiterDone := make(chan string, 1)

	go func() {
		waiterDone <- c.GetUserAvatarURL(t.Context(), "@carol:example.org")
	}()

	select {
	case got := <-waiterDone:
		t.Fatalf("waiter returned before leader completed: %q", got)
	case <-time.After(10 * time.Millisecond):
	}

	cancelLeader()

	if got := <-leaderDone; got != "" {
		t.Fatalf("expected empty fallback for canceled leader, got %q", got)
	}

	if got := <-waiterDone; got == "" || calls.Load() != 2 {
		t.Fatalf("expected waiter to retry and succeed after leader cancel, got=%q calls=%d", got, calls.Load())
	}
}
