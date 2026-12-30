//go:build signal

package signalclient

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/mautrix-signal/pkg/signalmeow"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/types"

	"github.com/google/uuid"
)

func assertRefreshedUser(t *testing.T, u *User, wantName, wantAbout string, gotCalls, wantCalls int32) {
	if u == nil {
		t.Fatalf("expected non-nil user, calls=%d", gotCalls)
	}

	if u.ProfileName != wantName || u.AboutText() != wantAbout || gotCalls != wantCalls {
		t.Fatalf("got user=%+v calls=%d, want name=%q about=%q calls=%d", u, gotCalls, wantName, wantAbout, wantCalls)
	}
}

func TestRefreshUserProfileDeadlineCachingAndClearAbout(t *testing.T) {
	const aliceACI = "11111111-2222-3333-4444-555555555555"

	var (
		calls       atomic.Int32
		sawDeadline atomic.Bool
	)

	c := New(Credentials{})
	c.CacheUser(&User{
		ACI:         aliceACI,
		PhoneNumber: "+15550100111",
		ContactName: "Alice",
	})
	c.fetchProfileFunc = func(ctx context.Context, _ uuid.UUID, _ time.Duration) (*types.Profile, error) {
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) > 0 && time.Until(dl) <= profileFetchTimeout {
			sawDeadline.Store(true)
		}

		if calls.Add(1) == 1 {
			return &types.Profile{
				Name:       "Alice Smith",
				About:      "Hiking",
				AboutEmoji: "🏔️",
			}, nil
		}

		return &types.Profile{Name: "Alice Smith"}, nil
	}

	u := c.RefreshUserProfile(t.Context(), "+15550100111")
	assertRefreshedUser(t, u, "Alice Smith", "🏔️ Hiking", calls.Load(), 1)

	if !sawDeadline.Load() {
		t.Fatal("expected bounded fetch deadline")
	}

	// Second call within 5m TTL hits cache with 0 extra fetches.
	u2 := c.RefreshUserProfile(t.Context(), aliceACI)
	assertRefreshedUser(t, u2, "Alice Smith", "🏔️ Hiking", calls.Load(), 1)

	// After TTL expiry, clearing About/AboutEmoji authoritatively replaces previous values.
	c.Users.mu.Lock()
	c.Users.profileCacheUntil[aliceACI] = time.Now().Add(-time.Second)
	c.Users.mu.Unlock()

	u3 := c.RefreshUserProfile(t.Context(), aliceACI)
	assertRefreshedUser(t, u3, "Alice Smith", "", calls.Load(), 2)
}

func TestRefreshUserProfileSingleflightAndTransientErrorDedup(t *testing.T) {
	const bobACI = "22222222-3333-4444-5555-666666666666"

	var (
		calls   atomic.Int32
		gate    = make(chan struct{})
		entered = make(chan struct{}, 4)
	)

	c := New(Credentials{})
	c.CacheUser(&User{ACI: bobACI, ContactName: "Bob", About: "Cached"})
	c.fetchProfileFunc = func(_ context.Context, _ uuid.UUID, _ time.Duration) (*types.Profile, error) {
		calls.Add(1)

		entered <- struct{}{}

		<-gate

		return nil, errors.New("transient network error")
	}

	var wg sync.WaitGroup

	results := make([]*User, 4)
	for i := range results {
		wg.Go(func() {
			results[i] = c.RefreshUserProfile(t.Context(), bobACI)
		})
	}

	<-entered
	close(gate)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("expected 1 deduplicated fetch on transient error, got %d", calls.Load())
	}

	for i, got := range results {
		if got == nil || got.About != "Cached" {
			t.Fatalf("worker %d expected cached fallback, got %+v", i, got)
		}
	}

	// Transient error applies short cooldown (preventing back-to-back WHOIS double-stalls)
	// and retries cleanly once the cooldown expires.
	c.fetchProfileFunc = func(_ context.Context, _ uuid.UUID, _ time.Duration) (*types.Profile, error) {
		calls.Add(1)

		return &types.Profile{Name: "Bob Fresh", About: "Back"}, nil
	}

	if got := c.RefreshUserProfile(t.Context(), bobACI); got == nil || got.About != "Cached" || calls.Load() != 1 {
		t.Fatalf("expected cooldown hit after transient error, got=%+v calls=%d", got, calls.Load())
	}

	c.Users.mu.Lock()
	c.Users.profileCacheUntil[bobACI] = time.Now().Add(-time.Second)
	c.Users.mu.Unlock()

	if got := c.RefreshUserProfile(t.Context(), bobACI); got == nil || got.About != "Back" || calls.Load() != 2 {
		t.Fatalf("expected retry after transient cooldown expiry, got=%+v calls=%d", got, calls.Load())
	}
}

func TestRefreshUserProfileCancelSafetyAndNegativeCaching(t *testing.T) {
	const (
		carolACI   = "33333333-4444-5555-6666-777777777777"
		missingACI = "44444444-5555-6666-7777-888888888888"
	)

	var (
		carolCalls   atomic.Int32
		missingCalls atomic.Int32
		started      = make(chan struct{}, 1)
	)

	c := New(Credentials{})
	c.CacheUser(&User{ACI: carolACI, ContactName: "Carol"})
	c.fetchProfileFunc = func(ctx context.Context, aci uuid.UUID, _ time.Duration) (*types.Profile, error) {
		if aci.String() == missingACI {
			missingCalls.Add(1)

			return nil, signalmeow.ErrProfileNotFound
		}

		if carolCalls.Add(1) == 1 {
			started <- struct{}{}

			<-ctx.Done()

			return nil, ctx.Err()
		}

		return &types.Profile{Name: "Carol", About: "Online"}, nil
	}

	// Pre-canceled ctx returns cached fallback with 0 calls.
	preCanceled, cancelPre := context.WithCancel(t.Context())
	cancelPre()

	if got := c.RefreshUserProfile(preCanceled, carolACI); got == nil || carolCalls.Load() != 0 {
		t.Fatalf("expected cached fallback on pre-canceled ctx, got=%+v calls=%d", got, carolCalls.Load())
	}

	// Mid-flight leader cancel lets a concurrent waiter retry and succeed.
	leaderCtx, cancelLeader := context.WithCancel(t.Context())
	leaderDone := make(chan *User, 1)

	go func() {
		leaderDone <- c.RefreshUserProfile(leaderCtx, carolACI)
	}()

	<-started

	waiterDone := make(chan *User, 1)

	go func() {
		waiterDone <- c.RefreshUserProfile(t.Context(), carolACI)
	}()

	select {
	case got := <-waiterDone:
		t.Fatalf("waiter returned before leader finished: %+v", got)
	case <-time.After(10 * time.Millisecond):
	}

	cancelLeader()
	<-leaderDone

	if got := <-waiterDone; got == nil || got.About != "Online" || carolCalls.Load() != 2 {
		t.Fatalf("expected waiter retry after leader cancel, got=%+v calls=%d", got, carolCalls.Load())
	}

	// ErrProfileNotFound is negative-cached for profileRefreshTTL.
	_ = c.RefreshUserProfile(t.Context(), missingACI)
	_ = c.RefreshUserProfile(t.Context(), missingACI)

	if missingCalls.Load() != 1 {
		t.Fatalf("expected negative cache hit for ErrProfileNotFound, calls=%d", missingCalls.Load())
	}
}

func TestUserAboutTextAndGetUserGroupIDs(t *testing.T) {
	if (&User{AboutEmoji: " ☕ ", About: " Coffee "}).AboutText() != "☕ Coffee" {
		t.Fatal("unexpected emoji+about formatting")
	}

	if (&User{About: "Busy"}).AboutText() != "Busy" || (&User{AboutEmoji: "✈️"}).AboutText() != "✈️" {
		t.Fatal("unexpected single-field AboutText")
	}

	if (*User)(nil).AboutText() != "" {
		t.Fatal("expected empty AboutText for nil user")
	}

	var nilClient *Client
	if ids := nilClient.GetUserGroupIDs("11111111-2222-3333-4444-555555555555"); len(ids) != 0 {
		t.Fatalf("expected empty for nil client, got %v", ids)
	}

	const aliceACI = "11111111-2222-3333-4444-555555555555"

	c := New(Credentials{})
	c.CacheUser(&User{ACI: aliceACI, PhoneNumber: "+15550100111", Username: "alice.01"})
	c.CacheGroup(&Group{ID: "grp-a", Title: "Alpha", Members: []string{aliceACI}})
	c.CacheGroup(&Group{ID: "grp-b", Title: "Beta", Members: []string{"other-aci"}})
	c.CacheGroup(&Group{ID: "grp-c", Title: "Gamma", Members: []string{aliceACI}})

	got := c.GetUserGroupIDs("alice.01")
	slices.Sort(got)

	if !slices.Equal(got, []string{"grp-a", "grp-c"}) {
		t.Fatalf("GetUserGroupIDs = %v, want [grp-a grp-c]", got)
	}
}

func TestRefreshUserProfileOfflineAndInvalidIDs(t *testing.T) {
	// Zero-value Client (nil Users) must not panic across WHOIS helpers.
	zero := &Client{}
	if zero.GetUser("x") != nil || zero.RefreshUserProfile(t.Context(), "x") != nil || zero.UserVerified(t.Context(), "x") || len(zero.GetUserGroupIDs("x")) != 0 {
		t.Fatal("expected nil/empty/false results for zero-value Client")
	}

	const (
		meACI    = "55555555-6666-7777-8888-999999999999"
		aliceACI = "11111111-2222-3333-4444-555555555555"
	)

	c := New(Credentials{})
	c.User = &User{ACI: meACI, Me: true}
	c.CacheUser(&User{ACI: aliceACI, About: "OfflineCached"})
	c.CacheUser(&User{ACI: "non-uuid-id", About: "NonUUID"})

	// Offline fallback (no fetchProfileFunc, disconnected/nil sm) returns cached user without stamping cooldown.
	if got := c.RefreshUserProfile(t.Context(), aliceACI); got == nil || got.About != "OfflineCached" {
		t.Fatalf("expected offline cached fallback, got %+v", got)
	}

	c.Users.mu.RLock()
	_, stampedOffline := c.Users.profileCacheUntil[aliceACI]
	c.Users.mu.RUnlock()

	if stampedOffline {
		t.Fatal("offline fallback must not stamp profileCacheUntil")
	}

	// Non-UUID and uuid.Nil inputs return cached/nil without invoking fetchProfileFunc.
	var calls atomic.Int32

	c.fetchProfileFunc = func(_ context.Context, _ uuid.UUID, _ time.Duration) (*types.Profile, error) {
		calls.Add(1)

		return &types.Profile{Name: "Self", About: "MeAbout"}, nil
	}

	if got := c.RefreshUserProfile(t.Context(), "non-uuid-id"); got == nil || got.About != "NonUUID" {
		t.Fatalf("expected cached non-UUID user, got %+v", got)
	}

	if got := c.RefreshUserProfile(t.Context(), uuid.Nil.String()); got != nil || calls.Load() != 0 {
		t.Fatalf("expected nil and 0 calls for uuid.Nil, got=%+v calls=%d", got, calls.Load())
	}

	// Refreshing own ACI without an existing Users entry still sets Me=true.
	selfUser := c.RefreshUserProfile(t.Context(), meACI)
	if selfUser == nil || !selfUser.Me || selfUser.About != "MeAbout" {
		t.Fatalf("expected hydrated self user with Me=true, got %+v", selfUser)
	}
}

func TestRefreshUserProfileSessionCancelNoCooldown(t *testing.T) {
	const aliceACI = "11111111-2222-3333-4444-555555555555"

	c := New(Credentials{})
	c.CacheUser(&User{ACI: aliceACI, About: "OfflineCached"})

	sessionCtx, cancelSession := context.WithCancel(t.Context())

	c.Lock()
	c.Ctx = sessionCtx
	c.Unlock()

	started := make(chan struct{}, 1)
	c.fetchProfileFunc = func(ctx context.Context, _ uuid.UUID, _ time.Duration) (*types.Profile, error) {
		started <- struct{}{}

		<-ctx.Done()

		return nil, ctx.Err()
	}

	done := make(chan *User, 1)

	go func() {
		done <- c.RefreshUserProfile(t.Context(), aliceACI)
	}()

	<-started
	cancelSession()

	if got := <-done; got == nil || got.About != "OfflineCached" {
		t.Fatalf("expected cached fallback on session cancel, got %+v", got)
	}

	c.Users.mu.RLock()
	_, stampedAfterSessionCancel := c.Users.profileCacheUntil[aliceACI]
	c.Users.mu.RUnlock()

	if stampedAfterSessionCancel {
		t.Fatal("sessionCtx cancellation must not stamp profileCacheUntil cooldown")
	}
}

func TestRefreshUserProfileNegativeCacheVariantsAndEviction(t *testing.T) {
	cases := []struct {
		aci string
		err error
	}{
		{"66666666-1111-2222-3333-444444444441", signalmeow.ErrProfileUnauthorized},
		{"66666666-1111-2222-3333-444444444442", fmt.Errorf("%w: %w", signalmeow.ErrCachedError, signalmeow.ErrProfileUnauthorized)},
		{"66666666-1111-2222-3333-444444444443", errors.New("profile key not found")},
	}

	c := New(Credentials{})

	for _, tc := range cases {
		var calls atomic.Int32

		c.fetchProfileFunc = func(_ context.Context, _ uuid.UUID, _ time.Duration) (*types.Profile, error) {
			calls.Add(1)

			return nil, tc.err
		}

		_ = c.RefreshUserProfile(t.Context(), tc.aci)
		_ = c.RefreshUserProfile(t.Context(), tc.aci)

		if calls.Load() != 1 {
			t.Fatalf("expected negative cache hit for %v, got %d calls", tc.err, calls.Load())
		}
	}

	// Verify eviction of expired entries at maxProfileFetchEntries and hard cap when full.
	now := time.Now()

	c.Users.mu.Lock()
	c.Users.profileCacheUntil = make(map[string]time.Time, maxProfileFetchEntries)

	for i := range maxProfileFetchEntries - 1 {
		c.Users.profileCacheUntil[fmt.Sprintf("fresh-%d", i)] = now.Add(time.Minute)
	}

	c.Users.profileCacheUntil["expired-0"] = now.Add(-time.Second)

	c.stampProfileCacheUntilLocked("new-after-evict", now, now.Add(time.Minute))
	_, hasExpired := c.Users.profileCacheUntil["expired-0"]
	_, hasNew := c.Users.profileCacheUntil["new-after-evict"]

	c.stampProfileCacheUntilLocked("over-cap", now, now.Add(time.Minute))
	_, hasOverCap := c.Users.profileCacheUntil["over-cap"]
	total := len(c.Users.profileCacheUntil)
	c.Users.mu.Unlock()

	if hasExpired || !hasNew || hasOverCap || total != maxProfileFetchEntries {
		t.Fatalf("unexpected eviction state: hasExpired=%v hasNew=%v hasOverCap=%v total=%d", hasExpired, hasNew, hasOverCap, total)
	}
}

func TestGetUserCountZeroAlloc(t *testing.T) {
	var nilClient *Client
	if got := nilClient.GetUserCount(); got != 0 {
		t.Fatalf("nil Client.GetUserCount() = %d, want 0", got)
	}

	if got := (&Client{}).GetUserCount(); got != 0 {
		t.Fatalf("zero Client.GetUserCount() = %d, want 0", got)
	}

	c := New(Credentials{})
	c.CacheUser(&User{ACI: "11111111-2222-3333-4444-555555555555", ContactName: "Alice"})
	c.CacheUser(&User{ACI: "22222222-2222-3333-4444-555555555555", ContactName: "Bob"})

	if got := c.GetUserCount(); got != 2 {
		t.Fatalf("GetUserCount() = %d, want 2", got)
	}

	allocs := testing.AllocsPerRun(50, func() {
		if c.GetUserCount() != 2 {
			t.Fatal("unexpected user count")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op from GetUserCount, got %v", allocs)
	}
}
