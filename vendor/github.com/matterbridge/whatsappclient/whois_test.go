package whatsappclient

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waVnameCert"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestGetUserAvatarURLCachingInvalidationAndSingleflight(t *testing.T) {
	const (
		aliceJID = "15550100111@s.whatsapp.net"
		aliceLID = "111222333@lid"
	)

	var (
		calls       atomic.Int32
		sawDeadline atomic.Bool
		gate        = make(chan struct{})
		entered     = make(chan struct{}, 4)
	)

	c := New(Credentials{})
	c.CacheUser(&User{JID: aliceJID, LID: aliceLID, PhoneNumber: "+15550100111"})

	c.fetchAvatarFunc = func(ctx context.Context, _ types.JID) (*types.ProfilePictureInfo, error) {
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) > 0 && time.Until(dl) <= whoisFetchTimeout {
			sawDeadline.Store(true)
		}

		n := calls.Add(1)
		if n == 1 {
			entered <- struct{}{}

			<-gate

			return &types.ProfilePictureInfo{URL: "https://example.invalid/a1.jpg"}, nil
		}

		return &types.ProfilePictureInfo{URL: "https://example.invalid/a2.jpg"}, nil
	}

	// Concurrent requests deduplicate via singleflight.
	var wg sync.WaitGroup

	results := make([]string, 4)
	for i := range results {
		wg.Go(func() {
			results[i] = c.GetUserAvatarURL(t.Context(), aliceLID)
		})
	}

	<-entered
	close(gate)
	wg.Wait()

	if calls.Load() != 1 || !sawDeadline.Load() {
		t.Fatalf("expected 1 bounded call, calls=%d deadline=%v", calls.Load(), sawDeadline.Load())
	}

	for i, got := range results {
		if got != "https://example.invalid/a1.jpg" {
			t.Fatalf("worker %d got %q", i, got)
		}
	}

	// Subsequent call within TTL hits cache with 0 extra fetches.
	if got := c.GetUserAvatarURL(t.Context(), "+15550100111"); got != "https://example.invalid/a1.jpg" || calls.Load() != 1 {
		t.Fatalf("expected cache hit, got=%q calls=%d", got, calls.Load())
	}

	// *events.Picture invalidates cache (including via LID) and refreshes cleanly.
	lidParsed, _ := types.ParseJID(aliceLID)
	c.handleWhatsAppEvent(&events.Picture{JID: lidParsed, Remove: true})

	if got := c.GetUserAvatarURL(t.Context(), aliceJID); got != "https://example.invalid/a2.jpg" || calls.Load() != 2 {
		t.Fatalf("expected refreshed avatar after Picture event, got=%q calls=%d", got, calls.Load())
	}
}

func TestGetUserAvatarURLNegativeCachingCancelAndCooldown(t *testing.T) {
	const (
		hiddenJID = "15550100222@s.whatsapp.net"
		flakyJID  = "15550100333@s.whatsapp.net"
	)

	var (
		hiddenCalls atomic.Int32
		flakyCalls  atomic.Int32
		started     = make(chan struct{}, 1)
	)

	c := New(Credentials{})
	c.fetchAvatarFunc = func(ctx context.Context, jid types.JID) (*types.ProfilePictureInfo, error) {
		if jid.String() == hiddenJID {
			hiddenCalls.Add(1)

			return nil, whatsmeow.ErrProfilePictureUnauthorized
		}

		if flakyCalls.Add(1) == 1 {
			started <- struct{}{}

			<-ctx.Done()

			return nil, ctx.Err()
		}

		return nil, errors.New("transient timeout")
	}

	// Unauthorized / not-set errors are negative-cached for 5m.
	if got := c.GetUserAvatarURL(t.Context(), hiddenJID); got != "" {
		t.Fatalf("expected empty avatar, got %q", got)
	}

	_ = c.GetUserAvatarURL(t.Context(), hiddenJID)
	if hiddenCalls.Load() != 1 {
		t.Fatalf("expected negative cache hit, got %d calls", hiddenCalls.Load())
	}

	// Leader cancel lets concurrent waiter retry; transient error then applies cooldown.
	leaderCtx, cancelLeader := context.WithCancel(t.Context())
	leaderDone := make(chan string, 1)

	go func() {
		leaderDone <- c.GetUserAvatarURL(leaderCtx, flakyJID)
	}()

	<-started

	waiterDone := make(chan string, 1)

	go func() {
		waiterDone <- c.GetUserAvatarURL(t.Context(), flakyJID)
	}()

	cancelLeader()
	<-leaderDone
	<-waiterDone

	if flakyCalls.Load() != 2 {
		t.Fatalf("expected waiter retry after leader cancel, calls=%d", flakyCalls.Load())
	}

	// Follow-up hits 30s cooldown with 0 extra calls.
	_ = c.GetUserAvatarURL(t.Context(), flakyJID)
	if flakyCalls.Load() != 2 {
		t.Fatalf("expected transient cooldown hit, calls=%d", flakyCalls.Load())
	}
}

func TestRefreshUserInfoCachingClearAboutAndUserAboutEvent(t *testing.T) {
	const (
		aliceJID = "15550100111@s.whatsapp.net"
		aliceLID = "999888777@lid"
	)

	var calls atomic.Int32

	bizName := "Acme Support"
	lidParsed, _ := types.ParseJID(aliceLID)

	c := New(Credentials{})
	c.CacheUser(&User{JID: aliceJID, PhoneNumber: "+15550100111"})

	c.fetchUserInfoFunc = func(_ context.Context, jids []types.JID) (map[types.JID]types.UserInfo, error) {
		n := calls.Add(1)
		if n == 1 {
			return map[types.JID]types.UserInfo{
				jids[0]: {
					Status: "At the beach",
					LID:    lidParsed,
					VerifiedName: &types.VerifiedName{
						Details: &waVnameCert.VerifiedNameCertificate_Details{
							VerifiedName: &bizName,
						},
					},
				},
			}, nil
		}

		return map[types.JID]types.UserInfo{
			jids[0]: {Status: ""},
		}, nil
	}

	u := c.RefreshUserInfo(t.Context(), "+15550100111")
	if u == nil || u.About != "At the beach" || u.BusinessName != "Acme Support" || u.LID != aliceLID || calls.Load() != 1 {
		t.Fatalf("unexpected refreshed user: %+v calls=%d", u, calls.Load())
	}

	// Second call within TTL hits cache via LID alias.
	u2 := c.RefreshUserInfo(t.Context(), aliceLID)
	if u2 == nil || u2.About != "At the beach" || calls.Load() != 1 {
		t.Fatalf("expected cached user info, got=%+v calls=%d", u2, calls.Load())
	}

	// Live *events.UserAbout updates About authoritatively (including via LID).
	c.handleWhatsAppEvent(&events.UserAbout{JID: lidParsed, Status: "In a meeting"})

	if u3 := c.GetUser(aliceJID); u3 == nil || u3.About != "In a meeting" {
		t.Fatalf("expected updated About from UserAbout event, got %+v", u3)
	}

	// Expire TTL and verify empty Status clears About authoritatively.
	c.Users.mu.Lock()
	c.Users.infoCacheUntil[aliceJID] = time.Now().Add(-time.Second)
	c.Users.mu.Unlock()

	u4 := c.RefreshUserInfo(t.Context(), aliceJID)
	if u4 == nil || u4.About != "" || calls.Load() != 2 {
		t.Fatalf("expected cleared About after TTL refresh, got=%+v calls=%d", u4, calls.Load())
	}
}

func assertPresence(t *testing.T, p *Presence, wantStatus string, wantLastSeen int64) {
	if p == nil {
		t.Fatalf("expected non-nil presence, want status=%q", wantStatus)
	}

	if p.Status != wantStatus || p.LastSeen != wantLastSeen || p.VerifiedAt == 0 {
		t.Fatalf("got presence=%+v, want status=%q lastSeen=%d verified>0", p, wantStatus, wantLastSeen)
	}
}

func TestGetPresenceFreshDisabledAndLiveEvents(t *testing.T) {
	const (
		meJID    = "15550100000@s.whatsapp.net"
		aliceJID = "15550100111@s.whatsapp.net"
		aliceLID = "555444333@lid"
	)

	var subCalls atomic.Int32

	lastSeen := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	lidParsed, _ := types.ParseJID(aliceLID)
	trigger := make(chan struct{}, 1)

	c := New(Credentials{})
	c.User = &User{JID: meJID, Me: true}
	c.presenceWaitTimeout = 20 * time.Millisecond
	c.CacheUser(&User{JID: aliceJID, LID: aliceLID, PhoneNumber: "+15550100111"})

	go func() {
		<-trigger
		c.handleWhatsAppEvent(&events.Presence{
			From:        lidParsed,
			Unavailable: true,
			LastSeen:    lastSeen,
		})
	}()

	c.subscribePresenceFunc = func(_ context.Context, _ types.JID) error {
		subCalls.Add(1)

		trigger <- struct{}{}

		return nil
	}

	// Disabled by default (EnableTyping=false): never subscribes and returns nil.
	if p := c.GetPresenceFresh(t.Context(), aliceJID); p != nil || subCalls.Load() != 0 {
		t.Fatalf("expected nil and 0 calls when presence disabled, p=%+v calls=%d", p, subCalls.Load())
	}

	c.SetEnablePresence(true)

	// Self JID returns verified online immediately without subscribing.
	assertPresence(t, c.GetPresenceFresh(t.Context(), meJID), StatusOnline, 0)

	if subCalls.Load() != 0 {
		t.Fatalf("expected 0 subscribe calls for self, got %d", subCalls.Load())
	}

	// First lookup subscribes and receives the live *events.Presence (matched via LID).
	p := c.GetPresenceFresh(t.Context(), aliceJID)
	assertPresence(t, p, StatusOffline, lastSeen.Unix())

	if subCalls.Load() != 1 || c.StatusVerifiedAt(aliceLID) != p.VerifiedAt {
		t.Fatalf("unexpected calls=%d verifiedAt=%d", subCalls.Load(), c.StatusVerifiedAt(aliceLID))
	}

	// Second lookup within 5m on same connectGen hits cache without re-subscribing.
	assertPresence(t, c.GetPresenceFresh(t.Context(), "+15550100111"), StatusOffline, lastSeen.Unix())

	if subCalls.Load() != 1 {
		t.Fatalf("expected cached presence hit, calls=%d", subCalls.Load())
	}
}

func TestGetPresenceFreshReconnectAndDisableReset(t *testing.T) {
	const (
		aliceJID = "15550100111@s.whatsapp.net"
		aliceLID = "555444333@lid"
	)

	var subCalls atomic.Int32

	lidParsed, _ := types.ParseJID(aliceLID)

	c := New(Credentials{})
	c.presenceWaitTimeout = 20 * time.Millisecond
	c.SetEnablePresence(true)
	c.CacheUser(&User{JID: aliceJID, LID: aliceLID, PhoneNumber: "+15550100111"})
	c.subscribePresenceFunc = func(_ context.Context, _ types.JID) error {
		subCalls.Add(1)

		return nil
	}

	// Peer hiding presence times out after presenceWaitTimeout and returns nil.
	if p := c.GetPresenceFresh(t.Context(), aliceJID); p != nil || subCalls.Load() != 1 {
		t.Fatalf("expected nil after hidden presence timeout, p=%+v calls=%d", p, subCalls.Load())
	}

	// Incoming *events.Presence via dispatcher populates verified presence.
	c.handleWhatsAppEvent(&events.Presence{From: lidParsed, Unavailable: false})

	if c.StatusVerifiedAt(aliceJID) == 0 {
		t.Fatal("expected verified presence after *events.Presence event")
	}

	// Reconnect clears stale presence & subscription generation so next lookup re-subscribes.
	c.handleConnectedEvent()

	if c.StatusVerifiedAt(aliceJID) != 0 {
		t.Fatal("expected presence cleared on reconnect")
	}

	_ = c.GetPresenceFresh(t.Context(), aliceJID)
	if subCalls.Load() != 2 {
		t.Fatalf("expected re-subscribe after reconnect, calls=%d", subCalls.Load())
	}

	// Disabling presence clears cached presence state.
	c.handleWhatsAppEvent(&events.Presence{From: lidParsed, Unavailable: false})
	c.SetEnablePresence(false)

	if c.StatusVerifiedAt(aliceJID) != 0 || c.PresenceEnabled() {
		t.Fatal("expected presence state cleared when disabled")
	}
}

func TestWhoisHelpersZeroClientBotAndGroups(t *testing.T) {
	// Zero-value Client (nil Users) must not panic across WHOIS helpers.
	zero := &Client{}
	if zero.GetUser("x") != nil || zero.GetUserAvatarURL(t.Context(), "x") != "" || zero.RefreshUserInfo(t.Context(), "x") != nil {
		t.Fatal("expected safe empty user/avatar/info defaults for zero-value Client")
	}

	if zero.GetPresenceFresh(t.Context(), "x") != nil || zero.StatusVerifiedAt("x") != 0 || len(zero.GetUserGroupIDs("x")) != 0 {
		t.Fatal("expected safe empty presence/group defaults for zero-value Client")
	}

	// IsBot detects official WhatsApp / Meta AI bots only.
	if !(&User{JID: "13135550002@s.whatsapp.net"}).IsBot() || !(&User{JID: "meta@bot"}).IsBot() {
		t.Fatal("expected Meta AI / @bot JIDs to report IsBot=true")
	}

	if (&User{JID: "15550100111@s.whatsapp.net"}).IsBot() || (*User)(nil).IsBot() {
		t.Fatal("expected normal/nil user to report IsBot=false")
	}

	// Zero-copy GetUserGroupIDs resolves aliases (LID/phone) cleanly.
	const (
		aliceJID = "15550100111@s.whatsapp.net"
		aliceLID = "777888999@lid"
	)

	c := New(Credentials{})
	c.CacheUser(&User{JID: aliceJID, LID: aliceLID, PhoneNumber: "+15550100111"})
	c.Users.SetGroup(&Group{ID: "g1@g.us", Title: "Ops", Members: []string{aliceJID}})
	c.Users.SetGroup(&Group{ID: "g2@g.us", Title: "Other", Members: []string{"15550100999@s.whatsapp.net"}})
	c.Users.SetGroup(&Group{ID: "g3@g.us", Title: "Team", Members: []string{aliceJID}})

	got := c.GetUserGroupIDs(aliceLID)
	slices.Sort(got)

	if !slices.Equal(got, []string{"g1@g.us", "g3@g.us"}) {
		t.Fatalf("GetUserGroupIDs = %v, want [g1@g.us g3@g.us]", got)
	}
}

func TestWhoisCacheBoundedEviction(t *testing.T) {
	c := New(Credentials{})
	now := time.Now()

	c.Users.mu.Lock()
	c.Users.avatarCacheUntil = make(map[string]time.Time, maxWhoisCacheEntries)
	c.Users.avatarURL = make(map[string]string, maxWhoisCacheEntries)

	for i := range maxWhoisCacheEntries - 1 {
		id := fmt.Sprintf("fresh-%d@s.whatsapp.net", i)
		c.Users.avatarCacheUntil[id] = now.Add(time.Minute)
		c.Users.avatarURL[id] = "https://example.invalid/keep.jpg"
	}

	c.Users.avatarCacheUntil["expired@s.whatsapp.net"] = now.Add(-time.Second)
	c.Users.avatarURL["expired@s.whatsapp.net"] = "https://example.invalid/old.jpg"

	ok1 := stampCacheUntilLocked(c.Users.avatarCacheUntil, "new@s.whatsapp.net", now, now.Add(time.Minute), func(id string) {
		delete(c.Users.avatarURL, id)
	})
	ok2 := stampCacheUntilLocked(c.Users.avatarCacheUntil, "overcap@s.whatsapp.net", now, now.Add(time.Minute), nil)
	_, hasExpiredURL := c.Users.avatarURL["expired@s.whatsapp.net"]
	total := len(c.Users.avatarCacheUntil)
	c.Users.mu.Unlock()

	if !ok1 || ok2 || hasExpiredURL || total != maxWhoisCacheEntries {
		t.Fatalf("unexpected eviction state: ok1=%v ok2=%v hasExpiredURL=%v total=%d", ok1, ok2, hasExpiredURL, total)
	}
}

func TestRefreshUserInfoConsolidatesLIDAndCooldown(t *testing.T) {
	const (
		aliceJID = "15550100111@s.whatsapp.net"
		aliceLID = "321654987@lid"
		bobJID   = "15550100222@s.whatsapp.net"
	)

	lidParsed, _ := types.ParseJID(aliceLID)
	c := New(Credentials{})

	// Pre-populate LID-only user (e.g. from group membership before PN was known).
	c.CacheUser(&User{JID: aliceLID, PushName: "Alice", About: "StaleAbout"})

	var bobCalls atomic.Int32

	c.fetchUserInfoFunc = func(_ context.Context, jids []types.JID) (map[types.JID]types.UserInfo, error) {
		if jids[0].String() == bobJID {
			bobCalls.Add(1)

			return nil, errors.New("usync failed")
		}

		return map[types.JID]types.UserInfo{
			jids[0]: {
				Status: "FreshAbout",
				LID:    lidParsed,
			},
		}, nil
	}

	u := c.RefreshUserInfo(t.Context(), aliceJID)
	if u == nil || u.PushName != "Alice" || u.About != "FreshAbout" || u.LID != aliceLID {
		t.Fatalf("expected consolidated LID user, got %+v", u)
	}

	// Old LID entry must be removed so GetUsers has no duplicate and LID resolves to canonical JID.
	if len(c.GetUsers()) != 1 {
		t.Fatalf("expected 1 consolidated user, got %d", len(c.GetUsers()))
	}

	viaLID := c.GetUser(aliceLID)
	if viaLID == nil || viaLID.JID != aliceJID || viaLID.About != "FreshAbout" {
		t.Fatalf("expected LID lookup to resolve canonical user, got %+v", viaLID)
	}

	// Transient error applies 30s cooldown on RefreshUserInfo.
	c.CacheUser(&User{JID: bobJID, About: "CachedBob"})

	if got := c.RefreshUserInfo(t.Context(), bobJID); got == nil || got.About != "CachedBob" {
		t.Fatalf("expected cached fallback for bob, got %+v", got)
	}

	_ = c.RefreshUserInfo(t.Context(), bobJID)
	if bobCalls.Load() != 1 {
		t.Fatalf("expected 30s cooldown hit on RefreshUserInfo, calls=%d", bobCalls.Load())
	}
}

func TestWhoisOfflineFallbackAndSessionCancelNoCooldown(t *testing.T) {
	const aliceJID = "15550100111@s.whatsapp.net"

	c := New(Credentials{})
	c.SetEnablePresence(true)
	c.CacheUser(&User{JID: aliceJID, About: "OfflineAbout"})

	// Disconnected/nil wa fallback returns cached data without stamping any cooldown.
	if got := c.GetUserAvatarURL(t.Context(), aliceJID); got != "" {
		t.Fatalf("expected empty offline avatar, got %q", got)
	}

	if got := c.RefreshUserInfo(t.Context(), aliceJID); got == nil || got.About != "OfflineAbout" {
		t.Fatalf("expected cached offline user info, got %+v", got)
	}

	if got := c.GetPresenceFresh(t.Context(), aliceJID); got != nil {
		t.Fatalf("expected nil offline presence, got %+v", got)
	}

	c.Users.mu.RLock()
	stamped := len(c.Users.avatarCacheUntil) + len(c.Users.infoCacheUntil) + len(c.Users.presenceSubUntil)
	c.Users.mu.RUnlock()

	if stamped != 0 {
		t.Fatalf("offline fallback must not stamp WHOIS cache/cooldowns, got %d entries", stamped)
	}

	// Session context cancel aborts RefreshUserInfo without stamping 30s cooldown.
	sessionCtx, cancelSession := context.WithCancel(t.Context())

	c.Lock()
	c.Ctx = sessionCtx
	c.Unlock()

	started := make(chan struct{}, 1)
	c.fetchUserInfoFunc = func(ctx context.Context, _ []types.JID) (map[types.JID]types.UserInfo, error) {
		started <- struct{}{}

		<-ctx.Done()

		return nil, ctx.Err()
	}

	done := make(chan *User, 1)

	go func() {
		done <- c.RefreshUserInfo(t.Context(), aliceJID)
	}()

	<-started
	cancelSession()
	<-done

	c.Users.mu.RLock()
	_, stampedInfo := c.Users.infoCacheUntil[aliceJID]
	c.Users.mu.RUnlock()

	if stampedInfo {
		t.Fatal("sessionCtx cancellation must not stamp infoCacheUntil cooldown")
	}
}

func TestGetPresenceFreshGenGuardLeaderCancelAndErrorCooldown(t *testing.T) {
	const (
		aliceJID = "15550100111@s.whatsapp.net"
		bobJID   = "15550100222@s.whatsapp.net"
	)

	aliceParsed, _ := types.ParseJID(aliceJID)

	// 1. Live toggle SetEnablePresence(false)->(true) mid-subscribe invalidates stale gen.
	c := New(Credentials{})
	c.presenceWaitTimeout = 20 * time.Millisecond
	c.SetEnablePresence(true)

	var (
		subCalls atomic.Int32
		gate     = make(chan struct{})
		entered  = make(chan struct{}, 1)
	)

	c.subscribePresenceFunc = func(_ context.Context, jid types.JID) error {
		if jid.String() == bobJID {
			subCalls.Add(1)

			return errors.New("subscribe failed")
		}

		if subCalls.Add(1) == 1 {
			entered <- struct{}{}

			<-gate
		}

		return nil
	}

	done := make(chan *Presence, 1)

	go func() {
		done <- c.GetPresenceFresh(t.Context(), aliceJID)
	}()

	<-entered
	c.SetEnablePresence(false)
	c.SetEnablePresence(true)
	close(gate)
	<-done

	// Next lookup must re-subscribe (not be blocked by stale pre-toggle stamp).
	_ = c.GetPresenceFresh(t.Context(), aliceJID)
	if subCalls.Load() != 2 {
		t.Fatalf("expected re-subscribe after presence toggle, calls=%d", subCalls.Load())
	}

	// 2. Subscribe error stamps 30s cooldown.
	_ = c.GetPresenceFresh(t.Context(), bobJID)
	_ = c.GetPresenceFresh(t.Context(), bobJID)

	if subCalls.Load() != 3 {
		t.Fatalf("expected error cooldown on bobJID, total calls=%d", subCalls.Load())
	}

	// 3. Leader cancel during waitForPresence lets concurrent waiter retry and receive event.
	c2 := New(Credentials{})
	c2.presenceWaitTimeout = 200 * time.Millisecond
	c2.SetEnablePresence(true)

	var (
		c2Calls atomic.Int32
		c2Start = make(chan struct{}, 2)
		deliver = make(chan struct{}, 1)
	)

	go func() {
		<-deliver
		c2.handleWhatsAppEvent(&events.Presence{From: aliceParsed, Unavailable: false})
	}()

	c2.subscribePresenceFunc = func(_ context.Context, _ types.JID) error {
		n := c2Calls.Add(1)

		c2Start <- struct{}{}

		if n == 2 {
			deliver <- struct{}{}
		}

		return nil
	}

	leaderCtx, cancelLeader := context.WithCancel(t.Context())
	leaderDone := make(chan *Presence, 1)

	go func() {
		leaderDone <- c2.GetPresenceFresh(leaderCtx, aliceJID)
	}()

	<-c2Start

	waiterDone := make(chan *Presence, 1)

	go func() {
		waiterDone <- c2.GetPresenceFresh(t.Context(), aliceJID)
	}()

	time.Sleep(10 * time.Millisecond)
	cancelLeader()
	<-leaderDone

	got := <-waiterDone
	assertPresence(t, got, StatusOnline, 0)

	if c2Calls.Load() != 2 {
		t.Fatalf("expected waiter retry after leader cancel, calls=%d", c2Calls.Load())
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
	c.CacheUser(&User{JID: "15550100111@s.whatsapp.net", PushName: "Alice"})
	c.CacheUser(&User{JID: "15550100222@s.whatsapp.net", PushName: "Bob"})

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

func TestApplyFetchedUserInfoReResolvesConsolidatedLID(t *testing.T) {
	const (
		lidStr = "12345@lid"
		pnStr  = "15551234567@s.whatsapp.net"
	)

	lidJID := types.NewJID("12345", types.HiddenUserServer)

	c := New(Credentials{})
	c.CacheUser(&User{JID: lidStr, LID: lidStr})

	c.fetchUserInfoFunc = func(_ context.Context, _ []types.JID) (map[types.JID]types.UserInfo, error) {
		// Simulate a concurrent message or contact sync consolidating the LID
		// to its phone-number JID while GetUserInfo is in flight.
		c.CacheUser(&User{
			JID:         pnStr,
			LID:         lidStr,
			PhoneNumber: "+15551234567",
			ContactName: "Alice",
		})

		return map[types.JID]types.UserInfo{
			lidJID: {
				Status: "In a meeting",
				LID:    lidJID,
			},
		}, nil
	}

	got := c.RefreshUserInfo(t.Context(), lidStr)
	if got == nil || got.JID != pnStr || got.ContactName != "Alice" || got.About != "In a meeting" {
		t.Fatalf("unexpected consolidated user from RefreshUserInfo: %+v", got)
	}

	if count := c.GetUserCount(); count != 1 {
		t.Fatalf("expected 1 consolidated user (no duplicate LID ghost), got %d", count)
	}

	c.Users.mu.RLock()
	mapped := c.Users.lidToJID[lidStr]
	_, hasDupLID := c.Users.users[lidStr]
	c.Users.mu.RUnlock()

	if mapped != pnStr || hasDupLID {
		t.Fatalf("expected lidToJID[%q]=%q without duplicate LID entry, got mapped=%q hasDupLID=%v",
			lidStr, pnStr, mapped, hasDupLID)
	}
}

func TestWhoisFlightClonesLeaderReturn(t *testing.T) {
	c := New(Credentials{})

	// Singleflight leader return must be cloned so mutating it cannot race with waiters.
	uf := &userInfoFlight{done: make(chan struct{})}
	origUser := &User{JID: "15550100111@s.whatsapp.net", About: "original"}

	leaderUser := c.finishUserInfoFlight(uf, origUser)
	leaderUser.About = "mutated"

	if uf.user.About != "original" {
		t.Fatalf("mutating leader *User corrupted flight.user: %q", uf.user.About)
	}

	pf := &presenceSubFlight{done: make(chan struct{})}
	origPres := &Presence{Status: StatusOnline, VerifiedAt: 100}

	leaderPres := c.finishPresenceFlight(pf, origPres)
	leaderPres.Status = StatusOffline

	if pf.presence.Status != StatusOnline {
		t.Fatalf("mutating leader *Presence corrupted flight.presence: %q", pf.presence.Status)
	}
}

func TestWhoisCacheWritersSkipWhenClosing(t *testing.T) {
	c := New(Credentials{})
	c.SetEnablePresence(true)
	c.closing.Store(true)

	jid := types.NewJID("15550100111", types.DefaultUserServer)
	if u := c.applyFetchedUserInfo(nil, jid, jid.String(), types.UserInfo{Status: "late"}); u != nil {
		t.Fatalf("expected nil from applyFetchedUserInfo when closing, got %+v", u)
	}

	c.stampInfoCacheUntil(nil, jid.String(), whoisCacheTTL)
	c.storeAvatarResult(nil, jid.String(), "https://example.test/avatar.jpg", whoisCacheTTL, true)
	c.stampPresenceSub(jid.String(), c.presenceGen.Load(), whoisCacheTTL)
	c.handlePresenceEvent(&events.Presence{From: jid})
	c.handleUserAboutEvent(&events.UserAbout{JID: jid, Status: "late about"})

	// Also guard against a stale sessionDone after same-Client Logout -> Login clears closing.
	c.closing.Store(false)

	staleSessionDone := make(chan struct{})
	close(staleSessionDone)

	if u := c.applyFetchedUserInfo(staleSessionDone, jid, jid.String(), types.UserInfo{Status: "stale"}); u != nil {
		t.Fatalf("expected nil from applyFetchedUserInfo with closed sessionDone, got %+v", u)
	}

	c.stampInfoCacheUntil(staleSessionDone, jid.String(), whoisCacheTTL)
	c.storeAvatarResult(staleSessionDone, jid.String(), "https://example.test/stale.jpg", whoisCacheTTL, true)

	c.Users.mu.RLock()
	usersLen := len(c.Users.users)
	infoLen := len(c.Users.infoCacheUntil)
	avatarLen := len(c.Users.avatarURL)
	avatarUntilLen := len(c.Users.avatarCacheUntil)
	presLen := len(c.Users.presences)
	presSubLen := len(c.Users.presenceSubUntil)
	c.Users.mu.RUnlock()

	if usersLen != 0 || infoLen != 0 || avatarLen != 0 || avatarUntilLen != 0 || presLen != 0 || presSubLen != 0 {
		t.Fatalf("expected empty WHOIS caches after closing/stale session, got users=%d info=%d avatar=%d avatarUntil=%d pres=%d presSub=%d",
			usersLen, infoLen, avatarLen, avatarUntilLen, presLen, presSubLen)
	}
}

func TestCachedAvatarAndPresenceReResolveConsolidatedLID(t *testing.T) {
	const (
		lidStr = "54321@lid"
		pnStr  = "15559876543@s.whatsapp.net"
	)

	c := New(Credentials{})
	c.CacheUser(&User{JID: pnStr, LID: lidStr, PhoneNumber: "+15559876543"})
	c.storeAvatarResult(nil, pnStr, "https://example.test/alice.jpg", whoisCacheTTL, true)

	c.Users.mu.Lock()
	c.storePresenceLocked(pnStr, &Presence{Status: StatusOnline, VerifiedAt: 200})
	c.Users.mu.Unlock()

	if got := c.cachedAvatarURL(lidStr); got != "https://example.test/alice.jpg" {
		t.Fatalf("expected cachedAvatarURL(%q) to resolve consolidated LID, got %q", lidStr, got)
	}

	p := c.cachedPresence(lidStr)
	if p == nil || p.Status != StatusOnline || p.VerifiedAt != 200 {
		t.Fatalf("expected cachedPresence(%q) to resolve consolidated LID, got %+v", lidStr, p)
	}
}
