package googlechatclient

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

func encodeTestPresenceResp(userID string, presence int32) []byte {
	uid := protowire.AppendTag(nil, 1, protowire.BytesType)
	uid = protowire.AppendString(uid, userID)

	up := protowire.AppendTag(nil, 1, protowire.BytesType)
	up = protowire.AppendBytes(up, uid)
	up = protowire.AppendTag(up, 2, protowire.VarintType)
	up = protowire.AppendVarint(up, uint64(presence)) //nolint:gosec // test enum

	resp := protowire.AppendTag(nil, 1, protowire.BytesType)
	resp = protowire.AppendBytes(resp, up)

	return resp
}

func encodeTestMembersResp(userID, name, email string) []byte {
	uid := protowire.AppendTag(nil, 1, protowire.BytesType)
	uid = protowire.AppendString(uid, userID)

	u := protowire.AppendTag(nil, 1, protowire.BytesType)
	u = protowire.AppendBytes(u, uid)
	u = protowire.AppendTag(u, 2, protowire.BytesType)
	u = protowire.AppendString(u, name)
	u = protowire.AppendTag(u, 4, protowire.BytesType)
	u = protowire.AppendString(u, email)

	member := protowire.AppendTag(nil, 1, protowire.BytesType)
	member = protowire.AppendBytes(member, u)

	resp := protowire.AppendTag(nil, 1, protowire.BytesType)
	resp = protowire.AppendBytes(resp, member)

	return resp
}

func protoHTTPResp(status int, body []byte) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func TestGetPresenceFreshDeadlineCooldownAndVerifiedAt(t *testing.T) {
	var (
		calls       atomic.Int32
		sawDeadline atomic.Bool
	)

	c := newAuditTestClient(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/api/get_user_presence") {
			if dl, ok := req.Context().Deadline(); ok && time.Until(dl) > 0 && time.Until(dl) <= presenceFetchTimeout {
				sawDeadline.Store(true)
			}

			calls.Add(1)

			return protoHTTPResp(http.StatusOK, encodeTestPresenceResp("u-alice", protoPresenceInactive)), nil
		}

		return protoHTTPResp(http.StatusNotFound, nil), nil
	})

	p, err := c.GetPresenceFresh(t.Context(), "u-alice")
	if err != nil {
		t.Fatalf("GetPresenceFresh failed: %v", err)
	}

	if p == nil || p.Availability != statusAway || p.VerifiedAt == 0 || c.StatusVerifiedAt("u-alice") == 0 {
		t.Fatalf("unexpected GetPresenceFresh result: %+v verified=%d", p, c.StatusVerifiedAt("u-alice"))
	}

	if calls.Load() != 1 || !sawDeadline.Load() {
		t.Fatalf("unexpected call/deadline state: calls=%d deadline=%v", calls.Load(), sawDeadline.Load())
	}

	// Second call within 30s cooldown reuses cache with 0 extra HTTP requests.
	p2, err := c.GetPresenceFresh(t.Context(), "u-alice")
	if err != nil || p2 == nil || calls.Load() != 1 {
		t.Fatalf("expected cooldown hit, p2=%+v err=%v calls=%d", p2, err, calls.Load())
	}
}

func TestGetPresenceFreshConcurrentCooldownReservation(t *testing.T) {
	var (
		calls   atomic.Int32
		gate    = make(chan struct{})
		entered = make(chan struct{}, 4)
	)

	c := newAuditTestClient(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)

		entered <- struct{}{}

		select {
		case <-gate:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}

		return protoHTTPResp(http.StatusOK, encodeTestPresenceResp("u-alice", protoPresenceActive)), nil
	})

	c.cachePresence(&Presence{UserID: "u-alice", Availability: statusOffline})

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			p, err := c.GetPresenceFresh(t.Context(), "u-alice")
			if err != nil || p == nil {
				t.Errorf("concurrent GetPresenceFresh failed: p=%+v err=%v", p, err)
			}
		})
	}

	<-entered
	close(gate)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("expected 1 lock-reserved RPC across concurrent callers, got %d", calls.Load())
	}
}

func TestGetPresenceFreshFastFailFallback(t *testing.T) {
	var calls atomic.Int32

	c := newAuditTestClient(func(_ *http.Request) (*http.Response, error) {
		calls.Add(1)

		return protoHTTPResp(http.StatusInternalServerError, []byte("err")), nil
	})

	c.cachePresence(&Presence{UserID: "u-bob", Availability: statusOnline})

	// HTTP 500 fails fast in 1 attempt, returns cached fallback, and retains cooldown.
	p, err := c.GetPresenceFresh(t.Context(), "u-bob")
	if err != nil || p == nil || p.Availability != statusOnline || calls.Load() != 1 {
		t.Fatalf("expected single-attempt 500 fallback, p=%+v err=%v calls=%d", p, err, calls.Load())
	}

	p, err = c.GetPresenceFresh(t.Context(), "u-bob")
	if err != nil || p == nil || calls.Load() != 1 {
		t.Fatalf("expected cooldown hit after 500 fallback, p=%+v err=%v calls=%d", p, err, calls.Load())
	}
}

func TestGetPresenceFreshCancelSafety(t *testing.T) {
	var (
		calls   atomic.Int32
		started = make(chan struct{}, 1)
	)

	c := newAuditTestClient(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			started <- struct{}{}

			<-req.Context().Done()

			return nil, req.Context().Err()
		}

		return protoHTTPResp(http.StatusOK, encodeTestPresenceResp("u-bob", protoPresenceInactive)), nil
	})

	c.cachePresence(&Presence{UserID: "u-bob", Availability: statusOnline})

	// Pre-canceled ctx falls back to cache with 0 RPC calls; uncached returns ctx.Err().
	preCanceled, cancelPre := context.WithCancel(t.Context())
	cancelPre()

	p, err := c.GetPresenceFresh(preCanceled, "u-bob")
	if err != nil || p == nil || p.Availability != statusOnline || calls.Load() != 0 {
		t.Fatalf("expected cached fallback on pre-canceled ctx, p=%+v err=%v calls=%d", p, err, calls.Load())
	}

	_, uncachedErr := c.GetPresenceFresh(preCanceled, "u-missing")
	if uncachedErr == nil {
		t.Fatal("expected error for pre-canceled uncached user")
	}

	// Mid-flight caller cancel releases reservation so immediate retry succeeds.
	reqCtx, cancelReq := context.WithCancel(t.Context())

	go func() {
		<-started
		cancelReq()
	}()

	p, err = c.GetPresenceFresh(reqCtx, "u-bob")
	if err != nil || p == nil || p.Availability != statusOnline {
		t.Fatalf("expected cached fallback on mid-flight cancel, p=%+v err=%v", p, err)
	}

	p, err = c.GetPresenceFresh(t.Context(), "u-bob")
	if err != nil || p == nil || p.Availability != statusAway || p.VerifiedAt == 0 || calls.Load() != 2 {
		t.Fatalf("expected immediate retry to succeed after cancel, p=%+v err=%v calls=%d", p, err, calls.Load())
	}
}

func TestGetPresenceFreshUncachedErrorAndOverlap(t *testing.T) {
	var (
		calls   atomic.Int32
		gate    = make(chan struct{})
		entered = make(chan struct{}, 2)
	)

	c := newAuditTestClient(func(req *http.Request) (*http.Response, error) {
		switch calls.Add(1) {
		case 1:
			return protoHTTPResp(http.StatusInternalServerError, []byte("err")), nil
		case 2:
			entered <- struct{}{}

			select {
			case <-gate:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}

			return protoHTTPResp(http.StatusInternalServerError, []byte("err")), nil
		default:
			return protoHTTPResp(http.StatusOK, encodeTestPresenceResp("u-carol", protoPresenceInactive)), nil
		}
	})

	// Uncached 500 returns error and releases reservation.
	_, err := c.GetPresenceFresh(t.Context(), "u-carol")
	if err == nil || calls.Load() != 1 {
		t.Fatalf("expected error on uncached 500, err=%v calls=%d", err, calls.Load())
	}

	// Overlapping slow failure must not erase a newer succeeding reservation.
	call2Done := make(chan error, 1)

	go func() {
		_, callErr := c.GetPresenceFresh(t.Context(), "u-carol")
		call2Done <- callErr
	}()

	<-entered

	p3, err := c.GetPresenceFresh(t.Context(), "u-carol")
	if err != nil || p3 == nil || p3.Availability != statusAway {
		t.Fatalf("Call 3 expected away, p3=%+v err=%v", p3, err)
	}

	close(gate)

	call2Err := <-call2Done
	if call2Err != nil {
		t.Fatalf("expected Call 2 to fall back to Call 3 cached presence, got %v", call2Err)
	}

	p4, err := c.GetPresenceFresh(t.Context(), "u-carol")
	if err != nil || p4 == nil || calls.Load() != 3 {
		t.Fatalf("expected cooldown hit after overlapping failure, p4=%+v err=%v calls=%d", p4, err, calls.Load())
	}
}

func TestGetPresenceFreshEmptyResponseReleasesCooldown(t *testing.T) {
	c := newAuditTestClient(func(_ *http.Request) (*http.Response, error) {
		return protoHTTPResp(http.StatusOK, nil), nil
	})

	pEmpty, err := c.GetPresenceFresh(t.Context(), "u-bot")
	if err != nil || pEmpty == nil || pEmpty.Availability != statusOffline {
		t.Fatalf("expected offline for empty response, pEmpty=%+v err=%v", pEmpty, err)
	}

	c.Users.mu.RLock()
	_, leaked := c.Users.presenceFetched["u-bot"]
	c.Users.mu.RUnlock()

	if leaked {
		t.Fatal("expected presenceFetched entry to be released after empty response")
	}
}

func TestExpirePresenceRespectsFreshVerifiedAndClearsCooldown(t *testing.T) {
	c := New(Credentials{})
	c.CacheUser(&User{ID: "u-alice", DisplayName: "Alice"})

	now := time.Now()

	c.Users.mu.Lock()
	c.Users.presences["u-alice"] = &Presence{
		UserID:         "u-alice",
		Availability:   statusOnline,
		LastActivityAt: now.Add(-40 * time.Minute).UnixMilli(),
		UpdatedAt:      now.UnixMilli(),
		VerifiedAt:     now.Unix(),
	}
	c.Users.presenceFetched["u-alice"] = now.UnixNano()
	c.Users.mu.Unlock()

	// Within freshStatusMinInterval, expirePresence keeps freshly verified status intact.
	c.expirePresence(now)

	if c.StatusVerifiedAt("u-alice") == 0 {
		t.Fatal("expected freshly verified status to survive expirePresence within cooldown")
	}

	// After freshStatusMinInterval, expirePresence downgrades, clears VerifiedAt, and clears presenceFetched.
	c.expirePresence(now.Add(freshStatusMinInterval + time.Second))

	if c.StatusVerifiedAt("u-alice") != 0 {
		t.Fatalf("expected VerifiedAt == 0 after expirePresence, got %d", c.StatusVerifiedAt("u-alice"))
	}

	c.Users.mu.RLock()
	_, stillFetched := c.Users.presenceFetched["u-alice"]
	avail := c.Users.presences["u-alice"].Availability
	c.Users.mu.RUnlock()

	if avail != statusOffline || stillFetched {
		t.Fatalf("expected offline and cleared presenceFetched, avail=%q stillFetched=%v", avail, stillFetched)
	}
}

func TestResolveUsersOnceDeadlineAndFastFail(t *testing.T) {
	var (
		calls       atomic.Int32
		sawDeadline atomic.Bool
	)

	c := newAuditTestClient(func(req *http.Request) (*http.Response, error) {
		if dl, ok := req.Context().Deadline(); ok && time.Until(dl) > 0 && time.Until(dl) <= presenceFetchTimeout {
			sawDeadline.Store(true)
		}

		if calls.Add(1) == 1 {
			return protoHTTPResp(http.StatusInternalServerError, []byte("err")), nil
		}

		return protoHTTPResp(http.StatusOK, encodeTestMembersResp("u-dave", "Dave Example", "dave@example.org")), nil
	})

	res, err := c.ResolveUsersOnce(t.Context(), []string{"u-dave"})
	if err == nil {
		t.Fatal("expected error on 500")
	}

	if res["u-dave"] != nil || calls.Load() != 1 || !sawDeadline.Load() {
		t.Fatalf("expected fast-fail 500 with <=3s deadline, res=%+v calls=%d deadline=%v", res, calls.Load(), sawDeadline.Load())
	}

	res, err = c.ResolveUsersOnce(t.Context(), []string{"u-dave"})
	if err != nil {
		t.Fatalf("ResolveUsersOnce failed: %v", err)
	}

	if u := res["u-dave"]; u == nil || u.DisplayName != "Dave Example" {
		t.Fatalf("expected resolved user, got %+v", u)
	}

	res2, err := c.ResolveUsersOnce(t.Context(), []string{"u-dave"})
	if err != nil || res2["u-dave"] == nil || calls.Load() != 2 {
		t.Fatalf("expected cache hit on second ResolveUsersOnce, res2=%+v err=%v calls=%d", res2, err, calls.Load())
	}
}

func TestStatusNoteWithExpiryAndGetUserChannelIDs(t *testing.T) {
	future := time.Now().Add(2 * time.Hour).Truncate(time.Second)

	base, exp, ok := StatusNoteWithExpiry(&Presence{
		CustomEmoji:           "🍽️",
		CustomStatus:          "Lunch",
		CustomStatusExpiresAt: future.UnixMilli(),
	})
	if !ok || base != "🍽️ Lunch" || !exp.Equal(future.UTC()) {
		t.Fatalf("unexpected StatusNoteWithExpiry: base=%q exp=%v ok=%v", base, exp, ok)
	}

	if _, _, expiredOK := StatusNoteWithExpiry(&Presence{
		CustomStatus:          "Old",
		CustomStatusExpiresAt: time.Now().Add(-time.Minute).UnixMilli(),
	}); expiredOK {
		t.Fatal("expected expired custom status to return ok=false")
	}

	var nilClient *Client
	if ids := nilClient.GetUserChannelIDs("u-alice"); len(ids) != 0 {
		t.Fatalf("expected empty for nil client, got %v", ids)
	}

	c := New(Credentials{})
	c.User = &User{ID: "u-me"}

	c.Users.mu.Lock()
	c.Users.conversations["space/A"] = &Conversation{ID: "space/A", Type: ConversationSpace}
	c.Users.joinedChannels["space/A"] = struct{}{}
	c.Users.channelMembers["space/A"] = map[string]struct{}{"u-alice": {}}
	c.Users.conversations["group/B"] = &Conversation{ID: "group/B", Type: ConversationGroupDM, Members: []string{"u-alice"}}
	c.Users.conversations["space/Hidden"] = &Conversation{ID: "space/Hidden", Type: ConversationSpace, IsHidden: true, Members: []string{"u-alice"}}
	c.Users.joinedChannels["space/Hidden"] = struct{}{}
	c.Users.conversations["dm/C"] = &Conversation{ID: "dm/C", Type: ConversationDM, Members: []string{"u-alice", "u-me"}}
	c.Users.conversations["self/D"] = &Conversation{ID: "self/D", Type: ConversationSelfNote, Members: []string{"u-me"}}
	c.Users.mu.Unlock()

	aliceChs := c.GetUserChannelIDs("u-alice")
	slices.Sort(aliceChs)

	if !slices.Equal(aliceChs, []string{"group/B", "space/A"}) {
		t.Fatalf("alice GetUserChannelIDs = %v, want [group/B space/A]", aliceChs)
	}

	if meChs := c.GetUserChannelIDs("u-me"); !slices.Equal(meChs, []string{"space/A"}) {
		t.Fatalf("self GetUserChannelIDs = %v, want [space/A]", meChs)
	}
}
