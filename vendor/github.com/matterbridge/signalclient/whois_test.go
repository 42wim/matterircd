//go:build signal

package signalclient

import (
	"context"
	"errors"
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
