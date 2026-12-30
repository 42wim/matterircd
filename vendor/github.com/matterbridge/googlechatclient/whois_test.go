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

func TestRetryAPICallNoDoubleUnauthorizedRefresh(t *testing.T) {
	var (
		apiCalls     atomic.Int32
		refreshCalls atomic.Int32
		failRefresh  atomic.Bool
		always401    atomic.Bool
	)

	c := newAuditTestClient(func(req *http.Request) (*http.Response, error) {
		if !strings.Contains(req.URL.Path, "/api/") {
			refreshCalls.Add(1)

			if failRefresh.Load() {
				return protoHTTPResp(http.StatusInternalServerError, []byte("transient")), nil
			}

			return protoHTTPResp(http.StatusOK, []byte(`<script>window.WIZ_global_data = {"SMqcke":"fresh-xsrf"};</script>`)), nil
		}

		n := apiCalls.Add(1)
		if always401.Load() || n == 1 {
			return protoHTTPResp(http.StatusUnauthorized, []byte("unauthorized")), nil
		}

		return protoHTTPResp(http.StatusOK, []byte("ok")), nil
	})
	c.lastCookieRotate = time.Now()

	// Failed refresh on doProto (maxRetries > 0) must invoke refresh only once, not twice.
	failRefresh.Store(true)

	_, err := c.doProto(t.Context(), "get_user_presence", nil)
	if err == nil {
		t.Fatal("expected error when 401 refresh fails")
	}

	if refreshCalls.Load() != 1 || apiCalls.Load() != 1 {
		t.Fatalf("expected 1 refresh attempt and 1 API call, got refresh=%d api=%d", refreshCalls.Load(), apiCalls.Load())
	}

	// Successful 1-shot refresh in doProtoSingleAttempt retries once and succeeds.
	failRefresh.Store(false)
	apiCalls.Store(0)
	refreshCalls.Store(0)

	c.lastReauth = time.Time{}

	got, err := c.doProtoSingleAttempt(t.Context(), "get_user_presence", nil)
	if err != nil || string(got) != "ok" || apiCalls.Load() != 2 || refreshCalls.Load() != 1 {
		t.Fatalf("expected 1-shot 401 refresh retry to succeed, got=%q err=%v api=%d refresh=%d",
			got, err, apiCalls.Load(), refreshCalls.Load())
	}

	// Persistent 401 in doProtoSingleAttempt stops after the single retry.
	always401.Store(true)
	apiCalls.Store(0)
	refreshCalls.Store(0)

	c.lastReauth = time.Time{}

	_, err = c.doProtoSingleAttempt(t.Context(), "get_user_presence", nil)
	if err == nil || apiCalls.Load() != 2 || refreshCalls.Load() != 1 {
		t.Fatalf("expected persistent 401 to stop after 1 retry, err=%v api=%d refresh=%d",
			err, apiCalls.Load(), refreshCalls.Load())
	}
}

func TestGetPresenceFreshSelfAndEnrichFailureClearsVerifiedAt(t *testing.T) {
	var (
		selfCalls atomic.Int32
		started   = make(chan struct{}, 1)
	)

	selfResp := protowire.AppendTag(nil, 1, protowire.BytesType)
	selfResp = protowire.AppendBytes(selfResp, nil)

	c := newAuditTestClient(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(req.URL.Path, "/api/get_self_user_status"):
			if selfCalls.Add(1) == 1 {
				started <- struct{}{}

				<-req.Context().Done()

				return nil, req.Context().Err()
			}

			return protoHTTPResp(http.StatusOK, selfResp), nil
		case strings.Contains(req.URL.Path, "/api/get_user_presence"):
			return protoHTTPResp(http.StatusOK, encodeTestPresenceResp("u-unknown", protoPresenceUnknown)), nil
		case strings.Contains(req.URL.Path, "GetAssistiveFeatures"):
			return protoHTTPResp(http.StatusInternalServerError, []byte("peoplestack down")), nil
		default:
			return protoHTTPResp(http.StatusNotFound, nil), nil
		}
	})
	c.User = &User{ID: "u-me"}
	c.apiKey = "test-api-key"

	// Self mid-flight cancel releases cooldown so immediate retry via get_self_user_status succeeds.
	reqCtx, cancelReq := context.WithCancel(t.Context())

	go func() {
		<-started
		cancelReq()
	}()

	_, cancelErr := c.GetPresenceFresh(reqCtx, "u-me")
	if cancelErr == nil {
		t.Fatal("expected cancel error for uncached self presence")
	}

	pSelf, err := c.GetPresenceFresh(t.Context(), "u-me")
	if err != nil || pSelf == nil || pSelf.VerifiedAt == 0 || selfCalls.Load() != 2 {
		t.Fatalf("expected self presence retry to succeed, pSelf=%+v err=%v calls=%d", pSelf, err, selfCalls.Load())
	}

	// Failed PeopleStack enrichment for protoPresenceUnknown clears VerifiedAt.
	pUnk, err := c.GetPresenceFresh(t.Context(), "u-unknown")
	if err != nil || pUnk == nil {
		t.Fatalf("GetPresenceFresh(u-unknown) failed: p=%+v err=%v", pUnk, err)
	}

	if pUnk.VerifiedAt != 0 || c.StatusVerifiedAt("u-unknown") != 0 {
		t.Fatalf("expected VerifiedAt == 0 when GetAssistiveFeatures fails, p=%d cached=%d",
			pUnk.VerifiedAt, c.StatusVerifiedAt("u-unknown"))
	}
}

func encodeTestSelfUserStatusResp(userID string, presenceShared bool, customText string) []byte {
	uid := protowire.AppendTag(nil, 1, protowire.BytesType)
	uid = protowire.AppendString(uid, userID)

	status := protowire.AppendTag(nil, 1, protowire.BytesType)
	status = protowire.AppendBytes(status, uid)
	status = protowire.AppendTag(status, 5, protowire.VarintType)

	if presenceShared {
		status = protowire.AppendVarint(status, 1)
	} else {
		status = protowire.AppendVarint(status, 0)
	}

	if customText != "" {
		custom := protowire.AppendTag(nil, 1, protowire.BytesType)
		custom = protowire.AppendString(custom, customText)

		status = protowire.AppendTag(status, 6, protowire.BytesType)
		status = protowire.AppendBytes(status, custom)
	}

	resp := protowire.AppendTag(nil, 1, protowire.BytesType)
	resp = protowire.AppendBytes(resp, status)

	return resp
}

func TestFetchSelfIdentityPrimesFreshPresenceCooldown(t *testing.T) {
	var selfCalls atomic.Int32

	selfResp := encodeTestSelfUserStatusResp("u-me", false, "Focusing")

	c := newAuditTestClient(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(req.URL.Path, "/api/get_self_user_status"):
			selfCalls.Add(1)

			return protoHTTPResp(http.StatusOK, selfResp), nil
		case strings.Contains(req.URL.Path, "/api/get_members"):
			return protoHTTPResp(http.StatusOK, nil), nil
		default:
			return protoHTTPResp(http.StatusNotFound, nil), nil
		}
	})
	c.apiKey = "test-api-key"

	err := c.fetchSelfIdentity(t.Context())
	if err != nil {
		t.Fatalf("fetchSelfIdentity failed: %v", err)
	}

	if selfCalls.Load() != 1 {
		t.Fatalf("expected 1 get_self_user_status call from fetchSelfIdentity, got %d", selfCalls.Load())
	}

	// Immediate GetPresenceFresh should reuse the self status fetched during
	// login without issuing a duplicate get_self_user_status RPC.
	p, err := c.GetPresenceFresh(t.Context(), "u-me")
	if err != nil {
		t.Fatalf("GetPresenceFresh failed: %v", err)
	}

	if selfCalls.Load() != 1 {
		t.Fatalf("expected GetPresenceFresh to reuse login self status (1 RPC total), got %d", selfCalls.Load())
	}

	if p == nil || p.Availability != statusAway || p.CustomStatus != "Focusing" || p.VerifiedAt == 0 {
		t.Fatalf("unexpected primed self presence: %+v", p)
	}

	// Once freshStatusMinInterval elapses, GetPresenceFresh queries REST again.
	c.Users.mu.Lock()
	c.Users.presenceFetched["u-me"] = time.Now().Add(-freshStatusMinInterval - time.Second).UnixNano()
	c.Users.mu.Unlock()

	_, err = c.GetPresenceFresh(t.Context(), "u-me")
	if err != nil {
		t.Fatalf("GetPresenceFresh after cooldown expiry failed: %v", err)
	}

	if selfCalls.Load() != 2 {
		t.Fatalf("expected second get_self_user_status call after cooldown expiry, got %d", selfCalls.Load())
	}

	// Non-REST status push (e.g. WebChannel event) does not prime presenceFetched.
	c.Users.mu.Lock()
	delete(c.Users.presenceFetched, "u-me")
	c.Users.mu.Unlock()

	c.applyUserStatusUpdate(&protoUserStatus{
		UserID:            "u-me",
		HasPresenceShared: true,
		PresenceShared:    true,
	})

	_, err = c.GetPresenceFresh(t.Context(), "u-me")
	if err != nil {
		t.Fatalf("GetPresenceFresh after push update failed: %v", err)
	}

	if selfCalls.Load() != 3 {
		t.Fatalf("expected GetPresenceFresh to query REST after non-REST push update, got %d", selfCalls.Load())
	}
}

func TestApplyUserStatusUpdateWithFetchEdgeCases(t *testing.T) {
	var selfCalls atomic.Int32

	selfResp := encodeTestSelfUserStatusResp("u-me", false, "")

	c := newAuditTestClient(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(req.URL.Path, "/api/get_self_user_status"):
			selfCalls.Add(1)

			return protoHTTPResp(http.StatusOK, selfResp), nil
		case strings.Contains(req.URL.Path, "/api/get_members"),
			strings.Contains(req.URL.Path, "/api/set_dnd_duration"),
			strings.Contains(req.URL.Path, "/api/set_presence_shared"):
			return protoHTTPResp(http.StatusOK, nil), nil
		default:
			return protoHTTPResp(http.StatusNotFound, nil), nil
		}
	})
	c.apiKey = "test-api-key"

	err := c.fetchSelfIdentity(t.Context())
	if err != nil {
		t.Fatalf("fetchSelfIdentity failed: %v", err)
	}

	// SetPresence within the primed cooldown updates the cached self presence
	// immediately without triggering an extra get_self_user_status RPC.
	err = c.SetPresence(t.Context(), statusOnline)
	if err != nil {
		t.Fatalf("SetPresence failed: %v", err)
	}

	p, err := c.GetPresenceFresh(t.Context(), "u-me")
	if err != nil {
		t.Fatalf("GetPresenceFresh after SetPresence failed: %v", err)
	}

	if selfCalls.Load() != 1 || p == nil || p.Availability != statusOnline {
		t.Fatalf("expected updated cached self presence with 1 RPC, got calls=%d p=%+v", selfCalls.Load(), p)
	}

	// An older fetchedAt must not regress a newer presenceFetched timestamp.
	c.Users.mu.RLock()
	recordedFetch := c.Users.presenceFetched["u-me"]
	c.Users.mu.RUnlock()

	c.applyUserStatusUpdateWithFetch(&protoUserStatus{
		UserID:            "u-me",
		HasPresenceShared: true,
		PresenceShared:    true,
	}, time.Unix(0, recordedFetch).Add(-10*time.Second))

	c.Users.mu.RLock()
	afterOlderFetch := c.Users.presenceFetched["u-me"]
	c.Users.mu.RUnlock()

	if afterOlderFetch != recordedFetch {
		t.Fatalf("expected presenceFetched to remain monotonic (%d), got %d", recordedFetch, afterOlderFetch)
	}

	// Zero-value UsersCache (nil presences and presenceFetched maps) is initialized safely.
	bare := &Client{Users: &UsersCache{}}
	now := time.Now()

	got := bare.applyUserStatusUpdateWithFetch(&protoUserStatus{
		UserID:            "u-bare",
		HasPresenceShared: true,
		PresenceShared:    true,
	}, now)
	if got == nil || bare.Users.presences["u-bare"] == nil || bare.Users.presenceFetched["u-bare"] != now.UnixNano() {
		t.Fatalf("expected zero-value UsersCache maps to be initialized, got=%+v", got)
	}
}

func TestGetActiveUserCountZeroAlloc(t *testing.T) {
	var nilClient *Client
	if got := nilClient.GetActiveUserCount(); got != 0 {
		t.Fatalf("nil Client.GetActiveUserCount() = %d, want 0", got)
	}

	if got := (&Client{}).GetActiveUserCount(); got != 0 {
		t.Fatalf("zero Client.GetActiveUserCount() = %d, want 0", got)
	}

	c := New(Credentials{})
	c.CacheUser(&User{ID: "u1", DisplayName: "Alice"})
	c.CacheUser(&User{ID: "u2", DisplayName: "Bob"})
	c.CacheUser(&User{ID: "u3", DisplayName: "Deleted User", Deleted: true})

	if got := c.GetUserCount(); got != 3 {
		t.Fatalf("GetUserCount() = %d, want 3", got)
	}

	if got := c.GetActiveUserCount(); got != 2 {
		t.Fatalf("GetActiveUserCount() = %d, want 2", got)
	}

	allocs := testing.AllocsPerRun(50, func() {
		if c.GetActiveUserCount() != 2 {
			t.Fatal("unexpected active user count")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op from GetActiveUserCount, got %v", allocs)
	}
}
