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
