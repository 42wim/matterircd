package msteamsclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type presenceDeadlineTransport struct {
	base       http.RoundTripper
	onDeadline func(path string, remaining time.Duration, hasDeadline bool)
}

func (rt *presenceDeadlineTransport) RoundTrip(req *http.Request) (*http.Response, error) {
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

func newTestPresenceClient(t *testing.T, handler http.HandlerFunc, onDeadline func(path string, remaining time.Duration, hasDeadline bool)) *Client {
	t.Helper()

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c := newTestAuthenticatedClient(t, srv.URL)

	c.authMu.Lock()
	c.tokenState.Endpoints.Presence = srv.URL
	c.scopeTokens[ScopePresence] = accessTokenEntry{ //nolint:gosec // mock token in test
		token:     "mock-presence-token",
		expiresAt: time.Now().Add(time.Hour),
	}
	c.authMu.Unlock()

	c.httpClient = &http.Client{
		Transport: &presenceDeadlineTransport{
			base:       srv.Client().Transport,
			onDeadline: onDeadline,
		},
	}

	return c
}

func TestGetPresenceFreshDeadlineAndCooldown(t *testing.T) {
	var (
		calls       atomic.Int32
		sawDeadline atomic.Bool
		withinCap   atomic.Bool
	)

	lastActive := time.Now().Add(-40 * time.Minute).UTC().Format(time.RFC3339)

	c := newTestPresenceClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path != "/v1/presence/getpresence/" {
			http.NotFound(w, r)

			return
		}

		calls.Add(1)

		_ = json.NewEncoder(w).Encode([]map[string]any{{
			"mri": "8:orgid:alice",
			"presence": map[string]any{
				"availability":   "Away",
				"lastActiveTime": lastActive,
			},
		}})
	}, func(path string, remaining time.Duration, hasDeadline bool) {
		if path == "/v1/presence/getpresence/" && hasDeadline {
			sawDeadline.Store(true)

			if remaining > 0 && remaining <= presenceFetchTimeout {
				withinCap.Store(true)
			}
		}
	})

	p := c.GetPresenceFresh(t.Context(), "8:orgid:alice")
	if p == nil || p.Availability != "Away" || p.VerifiedAt == 0 || c.StatusVerifiedAt("8:orgid:alice") == 0 {
		t.Fatalf("unexpected GetPresenceFresh result: %+v verified=%d", p, c.StatusVerifiedAt("8:orgid:alice"))
	}

	if calls.Load() != 1 || !sawDeadline.Load() || !withinCap.Load() {
		t.Fatalf("unexpected deadline/call state: calls=%d deadline=%v/%v", calls.Load(), sawDeadline.Load(), withinCap.Load())
	}

	// Subsequent call within 30s cooldown reuses cache with 0 extra HTTP requests.
	p2 := c.GetPresenceFresh(t.Context(), "8:orgid:alice")
	if p2 == nil || calls.Load() != 1 {
		t.Fatalf("expected cooldown hit, p2=%+v calls=%d", p2, calls.Load())
	}
}

func TestGetPresenceFreshConcurrentCooldownReservation(t *testing.T) {
	var (
		calls   atomic.Int32
		gate    = make(chan struct{})
		entered = make(chan struct{}, 4)
		release = make(chan struct{})
	)
	defer close(release)

	lastActive := time.Now().Add(-40 * time.Minute).UTC().Format(time.RFC3339)

	c := newTestPresenceClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		w.Header().Set("Content-Type", "application/json")
		calls.Add(1)

		entered <- struct{}{}

		select {
		case <-gate:
		case <-release:
		}

		_ = json.NewEncoder(w).Encode([]map[string]any{{
			"mri": "8:orgid:alice",
			"presence": map[string]any{
				"availability":   "Away",
				"lastActiveTime": lastActive,
			},
		}})
	}, nil)

	c.Users.mu.Lock()
	c.Users.presences["8:orgid:alice"] = &Presence{
		MRI:          "8:orgid:alice",
		Availability: "Offline",
		UpdatedAt:    time.Now().Add(-time.Hour).Unix(),
	}
	c.Users.mu.Unlock()

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			if got := c.GetPresenceFresh(t.Context(), "8:orgid:alice"); got == nil {
				t.Error("expected non-nil presence from concurrent GetPresenceFresh")
			}
		})
	}

	<-entered
	close(gate)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("expected 1 lock-reserved HTTP call across concurrent callers, got %d", calls.Load())
	}
}

func TestGetPresenceFreshFastFailFallback(t *testing.T) {
	var calls atomic.Int32

	c := newTestPresenceClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}, nil)

	c.Users.mu.Lock()
	c.Users.presences["8:orgid:bob"] = &Presence{
		MRI:          "8:orgid:bob",
		Availability: "Away",
		LastActiveAt: time.Now().Add(-time.Hour).Unix(),
		UpdatedAt:    time.Now().Add(-time.Hour).Unix(),
	}
	c.Users.mu.Unlock()

	// HTTP 500 fails fast in a single attempt (no retry backoff) and keeps cooldown.
	if got := c.GetPresenceFresh(t.Context(), "8:orgid:bob"); got == nil || got.Availability != "Away" || calls.Load() != 1 {
		t.Fatalf("expected single-attempt 500 fallback, got=%+v calls=%d", got, calls.Load())
	}

	if got := c.GetPresenceFresh(t.Context(), "8:orgid:bob"); got == nil || calls.Load() != 1 {
		t.Fatalf("expected cooldown hit after 500 fallback, got=%+v calls=%d", got, calls.Load())
	}
}

func TestGetPresenceFreshCancelDoesNotPoisonCooldown(t *testing.T) {
	var (
		calls   atomic.Int32
		started = make(chan struct{}, 1)
		release = make(chan struct{})
	)
	defer close(release)

	lastActive := time.Now().Add(-45 * time.Minute).UTC().Format(time.RFC3339)

	c := newTestPresenceClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		w.Header().Set("Content-Type", "application/json")

		if calls.Add(1) == 1 {
			started <- struct{}{}

			select {
			case <-r.Context().Done():
			case <-release:
			}

			return
		}

		_ = json.NewEncoder(w).Encode([]map[string]any{{
			"mri": "8:orgid:bob",
			"presence": map[string]any{
				"availability":   "Offline",
				"lastActiveTime": lastActive,
			},
		}})
	}, nil)

	c.Users.mu.Lock()
	c.Users.presences["8:orgid:bob"] = &Presence{
		MRI:          "8:orgid:bob",
		Availability: "Away",
		LastActiveAt: time.Now().Add(-time.Hour).Unix(),
		UpdatedAt:    time.Now().Add(-time.Hour).Unix(),
	}
	c.Users.mu.Unlock()

	// Pre-canceled ctx falls back to cache without calling HTTP or stamping cooldown.
	preCanceled, cancelPre := context.WithCancel(t.Context())
	cancelPre()

	if got := c.GetPresenceFresh(preCanceled, "8:orgid:bob"); got == nil || got.Availability != "Away" || calls.Load() != 0 {
		t.Fatalf("expected cached fallback with 0 calls on pre-canceled ctx, got=%+v calls=%d", got, calls.Load())
	}

	// Mid-flight caller cancel releases reservation so immediate retry succeeds.
	reqCtx, cancelReq := context.WithCancel(t.Context())

	go func() {
		<-started
		cancelReq()
	}()

	if got := c.GetPresenceFresh(reqCtx, "8:orgid:bob"); got == nil || got.Availability != "Away" {
		t.Fatalf("expected cached fallback on mid-flight cancel, got=%+v", got)
	}

	got := c.GetPresenceFresh(t.Context(), "8:orgid:bob")
	if got == nil || got.Availability != "Offline" || got.VerifiedAt == 0 || calls.Load() != 2 {
		t.Fatalf("expected immediate retry to succeed after cancel, got=%+v calls=%d", got, calls.Load())
	}
}

func TestGetPresenceFreshUncachedErrorAndOverlappingReservation(t *testing.T) {
	var (
		calls   atomic.Int32
		gate    = make(chan struct{})
		entered = make(chan struct{}, 2)
		release = make(chan struct{})
	)
	defer close(release)

	lastActive := time.Now().Add(-30 * time.Minute).UTC().Format(time.RFC3339)

	c := newTestPresenceClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		w.Header().Set("Content-Type", "application/json")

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
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"mri": "8:orgid:carol",
				"presence": map[string]any{
					"availability":   "Away",
					"lastActiveTime": lastActive,
				},
			}})
		}
	}, nil)

	// Uncached 500 returns nil and clears presenceFetched so retry proceeds immediately.
	if got := c.GetPresenceFresh(t.Context(), "8:orgid:carol"); got != nil || calls.Load() != 1 {
		t.Fatalf("expected nil on uncached 500, got=%+v calls=%d", got, calls.Load())
	}

	// Start slow failing Call 2 while still uncached, then let Call 3 succeed before Call 2 exits.
	call2Done := make(chan *Presence, 1)

	go func() {
		call2Done <- c.GetPresenceFresh(t.Context(), "8:orgid:carol")
	}()

	<-entered

	p3 := c.GetPresenceFresh(t.Context(), "8:orgid:carol")
	if p3 == nil || p3.Availability != "Away" {
		t.Fatalf("Call 3 expected Away, got %+v", p3)
	}

	close(gate)
	<-call2Done

	// Call 2's late error cleanup must not erase Call 3's active cooldown reservation.
	if p4 := c.GetPresenceFresh(t.Context(), "8:orgid:carol"); p4 == nil || calls.Load() != 3 {
		t.Fatalf("expected cooldown hit after overlapping failure, p4=%+v calls=%d", p4, calls.Load())
	}
}

func TestStatusVerifiedAtTrouterAndLocalMutations(t *testing.T) {
	var nilClient *Client
	if nilClient.StatusVerifiedAt("8:orgid:alice") != 0 {
		t.Fatal("expected 0 for nil client")
	}

	c := newTestPresenceClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		w.WriteHeader(http.StatusOK)
	}, nil)
	c.User = &User{MRI: "8:orgid:me", DisplayName: "Me"}

	lastActive := time.Now().Add(-30 * time.Minute).UTC().Format(time.RFC3339)

	rawWithActivity, err := json.Marshal(map[string]any{
		"mri": "8:orgid:me",
		"presence": map[string]any{
			"availability":   "Away",
			"lastActiveTime": lastActive,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	c.handleTrouterPresenceEvent(rawWithActivity)

	verified := c.StatusVerifiedAt("8:orgid:me")
	if verified == 0 {
		t.Fatal("expected Trouter presence event with lastActiveTime to stamp VerifiedAt")
	}

	// Local SetStatusNote must preserve existing VerifiedAt without extending it.
	c.Users.mu.Lock()
	c.Users.presences["8:orgid:me"].VerifiedAt = verified - 600
	c.Users.mu.Unlock()

	err = c.SetStatusNote(t.Context(), "Focus time", time.Time{})
	if err != nil {
		t.Fatalf("SetStatusNote failed: %v", err)
	}

	if got := c.StatusVerifiedAt("8:orgid:me"); got != verified-600 {
		t.Fatalf("SetStatusNote unexpectedly altered VerifiedAt: got=%d want=%d", got, verified-600)
	}

	// Local SetPresence clears LastActiveAt and VerifiedAt.
	err = c.SetPresence(t.Context(), "away")
	if err != nil {
		t.Fatalf("SetPresence failed: %v", err)
	}

	if got := c.StatusVerifiedAt("8:orgid:me"); got != 0 {
		t.Fatalf("expected SetPresence to leave StatusVerifiedAt == 0, got %d", got)
	}

	// Trouter event without lastActiveTime leaves StatusVerifiedAt == 0.
	c.handleTrouterPresenceEvent(json.RawMessage(`{"mri":"8:orgid:alice","presence":{"availability":"Available"}}`))

	if got := c.StatusVerifiedAt("8:orgid:alice"); got != 0 {
		t.Fatalf("expected StatusVerifiedAt == 0 without lastActiveTime, got %d", got)
	}
}

func TestGetUserChannelIDs(t *testing.T) {
	var nilClient *Client
	if ids := nilClient.GetUserChannelIDs("8:orgid:alice"); len(ids) != 0 {
		t.Fatalf("expected empty for nil client, got %v", ids)
	}

	c := newTestPresenceClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		w.WriteHeader(http.StatusOK)
	}, nil)
	c.User = &User{MRI: "8:orgid:me", DisplayName: "Me"}

	c.Users.mu.Lock()
	c.Users.conversations["19:chan1@thread.tacv2"] = &Conversation{
		ID:      "19:chan1@thread.tacv2",
		Type:    ConversationChannel,
		Members: []string{"8:orgid:alice"},
	}
	c.Users.channelMembers["19:chan1@thread.tacv2"] = map[string]struct{}{
		"8:orgid:alice": {},
	}
	c.Users.conversations["19:group@thread.v2"] = &Conversation{
		ID:      "19:group@thread.v2",
		Type:    ConversationGroup,
		Members: []string{"8:orgid:alice"}, // fallback when channelMembers map is absent
	}
	c.Users.conversations["19:dm@unq.gbl.spaces"] = &Conversation{
		ID:      "19:dm@unq.gbl.spaces",
		Type:    ConversationDM,
		Members: []string{"8:orgid:alice", "8:orgid:me"},
	}
	c.Users.conversations[selfNotesConvID] = &Conversation{
		ID:      selfNotesConvID,
		Type:    ConversationSelfNote,
		Members: []string{"8:orgid:alice"},
	}
	c.Users.mu.Unlock()

	got := c.GetUserChannelIDs("8:orgid:alice")
	slices.Sort(got)

	want := []string{"19:chan1@thread.tacv2", "19:group@thread.v2"}
	if !slices.Equal(got, want) {
		t.Fatalf("GetUserChannelIDs = %v, want %v", got, want)
	}

	// RemoveChannelMember updates channelMembers immediately without touching conv.Members.
	err := c.RemoveChannelMember(t.Context(), "19:chan1@thread.tacv2", "8:orgid:alice")
	if err != nil {
		t.Fatalf("RemoveChannelMember failed: %v", err)
	}

	gotAfter := c.GetUserChannelIDs("8:orgid:alice")
	if !slices.Equal(gotAfter, []string{"19:group@thread.v2"}) {
		t.Fatalf("GetUserChannelIDs after remove = %v, want [19:group@thread.v2]", gotAfter)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func makeHTTPResp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestDoJSONOnceOneShot401Refresh(t *testing.T) {
	var (
		apiCalls     atomic.Int32
		refreshCalls atomic.Int32
		alwaysFail   atomic.Bool
	)

	c := New(Credentials{AccountType: AccountWork})
	c.authMu.Lock()
	c.tokenState = TokenState{ //nolint:gosec // mock token in test
		AccountType:  AccountWork,
		RefreshToken: "ref-1",
	}
	c.scopeTokens[ScopePresence] = accessTokenEntry{ //nolint:gosec // mock token in test
		token:     "stale-tok",
		expiresAt: time.Now().Add(time.Hour),
	}
	c.authMu.Unlock()

	c.httpClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "/oauth2/v2.0/token") {
				refreshCalls.Add(1)

				return makeHTTPResp(http.StatusOK, `{"access_token":"fresh-tok","refresh_token":"ref-2","expires_in":3600}`), nil
			}

			n := apiCalls.Add(1)
			if alwaysFail.Load() || n == 1 {
				return makeHTTPResp(http.StatusUnauthorized, `{"error":"expired"}`), nil
			}

			if req.Header.Get("Authorization") != "Bearer fresh-tok" {
				return makeHTTPResp(http.StatusUnauthorized, `{"error":"missing refreshed token"}`), nil
			}

			return makeHTTPResp(http.StatusOK, `{"ok":true}`), nil
		}),
	}

	var out struct {
		OK bool `json:"ok"`
	}

	err := c.doJSONOnce(t.Context(), http.MethodGet, "https://presence.local/test", authBearerScope, ScopePresence, nil, &out)
	if err != nil || !out.OK || apiCalls.Load() != 2 || refreshCalls.Load() != 1 {
		t.Fatalf("expected 1-shot 401 refresh retry to succeed, err=%v out=%+v api=%d refresh=%d",
			err, out, apiCalls.Load(), refreshCalls.Load())
	}

	// Persistent 401 must terminate after the single retry without looping.
	alwaysFail.Store(true)
	apiCalls.Store(0)
	refreshCalls.Store(0)

	err = c.doJSONOnce(t.Context(), http.MethodGet, "https://presence.local/test", authBearerScope, ScopePresence, nil, &out)
	if err == nil || apiCalls.Load() != 2 || refreshCalls.Load() != 1 {
		t.Fatalf("expected persistent 401 to stop after 1 retry, err=%v api=%d refresh=%d",
			err, apiCalls.Load(), refreshCalls.Load())
	}
}

func TestGetPresenceFreshEmptyResponseAndMissingEndpoint(t *testing.T) {
	var calls atomic.Int32

	c := newTestPresenceClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")

		_, _ = w.Write([]byte(`[]`))
	}, nil)

	// HTTP 200 [] for an uncached bot/user must release presenceFetched rather than leaking entries.
	if got := c.GetPresenceFresh(t.Context(), "28:bot-helper"); got != nil || calls.Load() != 1 {
		t.Fatalf("expected nil on empty 200 response, got=%+v calls=%d", got, calls.Load())
	}

	c.Users.mu.RLock()
	_, leaked := c.Users.presenceFetched["28:bot-helper"]
	c.Users.mu.RUnlock()

	if leaked {
		t.Fatal("expected presenceFetched entry to be released after empty 200 response for uncached MRI")
	}

	// Missing Presence endpoint returns cached fallback with 0 HTTP calls and releases presenceFetched.
	c.authMu.Lock()
	c.tokenState.Endpoints.Presence = ""
	c.authMu.Unlock()

	c.Users.mu.Lock()
	c.Users.presences["8:orgid:alice"] = &Presence{MRI: "8:orgid:alice", Availability: "Away"}
	c.Users.mu.Unlock()

	if got := c.GetPresenceFresh(t.Context(), "8:orgid:alice"); got == nil || got.Availability != "Away" || calls.Load() != 1 {
		t.Fatalf("expected cached fallback when Presence endpoint is empty, got=%+v calls=%d", got, calls.Load())
	}

	c.Users.mu.RLock()
	_, leakedEmptyEP := c.Users.presenceFetched["8:orgid:alice"]
	c.Users.mu.RUnlock()

	if leakedEmptyEP {
		t.Fatal("expected presenceFetched entry to be released when Presence endpoint is empty")
	}
}

func checkDeadlineWithinCap(wantPath string, capDur time.Duration, flag *atomic.Bool) func(string, time.Duration, bool) {
	return func(path string, remaining time.Duration, hasDeadline bool) {
		if path == wantPath && hasDeadline && remaining > 0 && remaining <= capDur {
			flag.Store(true)
		}
	}
}

func TestResolveUsersOnceDeadlineAndFastFail(t *testing.T) {
	var (
		calls       atomic.Int32
		sawDeadline atomic.Bool
	)

	c := newTestPresenceClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		w.Header().Set("Content-Type", "application/json")

		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)

			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"value": []map[string]any{{
				"mri":         "8:orgid:dave",
				"displayName": "Dave Example",
				"email":       "dave@example.org",
			}},
		})
	}, checkDeadlineWithinCap("/users/fetchShortProfile", presenceFetchTimeout, &sawDeadline))

	// HTTP 500 fails fast in a single attempt with <=3s deadline.
	res, err := c.ResolveUsersOnce(t.Context(), []string{"8:orgid:dave"})
	if err == nil {
		t.Fatal("expected error on 500")
	}

	if res["8:orgid:dave"] != nil {
		t.Fatalf("unexpected resolved user on 500: %+v", res)
	}

	if calls.Load() != 1 {
		t.Fatalf("expected 1 single-attempt call on 500, got %d", calls.Load())
	}

	if !sawDeadline.Load() {
		t.Fatal("expected <=3s deadline on fetchShortProfile")
	}

	// Subsequent call resolves, caches, and hits cache with 0 extra HTTP requests.
	res, err = c.ResolveUsersOnce(t.Context(), []string{"8:orgid:dave"})
	if err != nil {
		t.Fatalf("ResolveUsersOnce failed: %v", err)
	}

	if u := res["8:orgid:dave"]; u == nil || u.DisplayName != "Dave Example" {
		t.Fatalf("expected resolved user, got %+v", u)
	}

	res2, err := c.ResolveUsersOnce(t.Context(), []string{"8:orgid:dave"})
	if err != nil {
		t.Fatalf("cached ResolveUsersOnce failed: %v", err)
	}

	if res2["8:orgid:dave"] == nil || calls.Load() != 2 {
		t.Fatalf("expected cache hit on second ResolveUsersOnce, res2=%+v calls=%d", res2, calls.Load())
	}
}
