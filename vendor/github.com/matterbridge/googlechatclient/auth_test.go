package googlechatclient

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func makeResponse(status int, header http.Header, body string) *http.Response {
	if header == nil {
		header = make(http.Header)
	}

	return &http.Response{
		StatusCode: status,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func newTestAuthClient(cookies map[string]string, rt roundTripFunc) *Client {
	c := New(Credentials{
		Cookies:  cookies,
		AuthUser: 1,
	})
	c.loadInitialTokenState()
	c.httpClient = &http.Client{
		Transport: rt,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	return c
}

func assertCookieHeaderContains(t *testing.T, header string, expected, forbidden []string) {
	t.Helper()

	for _, item := range expected {
		if !strings.Contains(header, item) {
			t.Fatalf("expected Cookie header to include %s, got %q", item, header)
		}
	}

	for _, item := range forbidden {
		if strings.Contains(header, item) {
			t.Fatalf("expected Cookie header to omit %s, got %q", item, header)
		}
	}
}

func TestRotateCookiesHeadersAndAbsorption(t *testing.T) {
	var (
		gotOrigin     string
		gotReferer    string
		gotAuthUser   string
		gotCookie     string
		gotBody       string
		updatedTokens atomic.Int32
	)

	c := newTestAuthClient(map[string]string{
		"SID":              "sid-val",
		"HSID":             "hsid-val",
		"SSID":             "ssid-val",
		"OSID":             "chat-osid",
		"__Secure-OSID":    "chat-sec-osid",
		"COMPASS":          "dynamite=cs-123",
		"OTZ":              "chat-otz",
		"__Secure-1PSID":   "1psid-val",
		"__Secure-1PSIDTS": "old-1psidts",
		"LSID":             "accounts-lsid",
	}, func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != rotateCookiesURL {
			t.Fatalf("unexpected URL: %s", req.URL.String())
		}

		gotOrigin = req.Header.Get("Origin")
		gotReferer = req.Header.Get("Referer")
		gotAuthUser = req.Header.Get("X-Goog-Authuser")
		gotCookie = req.Header.Get("Cookie")

		rawBody, _ := io.ReadAll(req.Body)
		gotBody = string(rawBody)

		hdr := make(http.Header)
		hdr.Add("Set-Cookie", "__Secure-1PSIDTS=new-1psidts; Path=/; Domain=.google.com; Secure; HttpOnly")
		hdr.Add("Set-Cookie", "__Secure-3PSIDTS=new-3psidts; Path=/; Domain=.google.com; Secure; HttpOnly")

		return makeResponse(http.StatusOK, hdr, `["1",null,null]`), nil
	})
	c.OnTokenUpdate = func(_ TokenState) {
		updatedTokens.Add(1)
	}

	err := c.RotateCookies(t.Context())
	if err != nil {
		t.Fatalf("expected RotateCookies to succeed, got %v", err)
	}

	if gotOrigin != accountsOriginURL || gotReferer != accountsOriginURL+"/" {
		t.Fatalf("unexpected Origin/Referer: %q / %q", gotOrigin, gotReferer)
	}

	if gotAuthUser != "" || gotBody != rotateCookiesBody {
		t.Fatalf("unexpected X-Goog-Authuser=%q body=%q", gotAuthUser, gotBody)
	}

	assertCookieHeaderContains(
		t,
		gotCookie,
		[]string{"SID=sid-val", "__Secure-1PSID=1psid-val", "LSID=accounts-lsid"},
		[]string{"OSID=", "__Secure-OSID=", "COMPASS=", "OTZ="},
	)

	st := c.TokenState()
	if st.Cookies["__Secure-1PSIDTS"] != "new-1psidts" || st.Cookies["__Secure-3PSIDTS"] != "new-3psidts" {
		t.Fatalf("expected rotated PSIDTS cookies to be absorbed, got %+v", st.Cookies)
	}

	if updatedTokens.Load() != 1 || !c.recentlyRotatedCookies() {
		t.Fatalf("expected token update and recent rotate flag, updates=%d", updatedTokens.Load())
	}
}

func TestChatCookieHeaderExcludesAccountsOnlyCookies(t *testing.T) {
	c := newTestAuthClient(map[string]string{
		"SID":           "sid-val",
		"OSID":          "chat-osid",
		"COMPASS":       "dynamite=cs-123",
		"LSID":          "accounts-lsid",
		"__Host-1PLSID": "accounts-1plsid",
	}, nil)

	chatReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, chatOriginURL+"/mole/world", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	c.applyCookieAndAuthUserHeaders(chatReq)

	assertCookieHeaderContains(
		t,
		chatReq.Header.Get("Cookie"),
		[]string{"SID=sid-val", "OSID=chat-osid", "COMPASS=dynamite=cs-123"},
		[]string{"LSID=", "__Host-1PLSID="},
	)

	if chatReq.Header.Get("X-Goog-Authuser") != "1" {
		t.Fatalf("expected X-Goog-Authuser=1 on chat request, got %q", chatReq.Header.Get("X-Goog-Authuser"))
	}
}

func TestRotateCookiesRejectsRedirectAndNon2xx(t *testing.T) {
	c := newTestAuthClient(map[string]string{
		"SID":  "sid-val",
		"HSID": "hsid-val",
		"SSID": "ssid-val",
		"OSID": "osid-val",
	}, func(_ *http.Request) (*http.Response, error) {
		hdr := make(http.Header)
		hdr.Set("Location", "https://accounts.google.com/ServiceLogin")

		return makeResponse(http.StatusFound, hdr, ""), nil
	})

	err := c.RotateCookies(t.Context())
	if err == nil {
		t.Fatal("expected HTTP 302 from RotateCookies to return error")
	}

	if isTransientRotateError(err) {
		t.Fatalf("expected HTTP 302 to be non-transient, got transient for %v", err)
	}

	if c.recentlyRotatedCookies() {
		t.Fatal("expected failed RotateCookies not to update lastCookieRotate")
	}
}

func TestAbsorbResponseCookiesPreservesRootCompass(t *testing.T) {
	c := newTestAuthClient(map[string]string{
		"COMPASS": "dynamite=root-csid",
	}, nil)

	c.absorbResponseCookies([]*http.Cookie{
		{
			Name:     "COMPASS",
			Value:    "chat=subpath-val",
			Path:     "/webchannel",
			Secure:   true,
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
		},
	})

	st := c.TokenState()
	if st.Cookies["COMPASS"] != "dynamite=root-csid" || st.CSessionID != "root-csid" {
		t.Fatalf("expected root COMPASS to be preserved, got cookie=%q csid=%q", st.Cookies["COMPASS"], st.CSessionID)
	}
}

func makeTransientRotateHandler(rotateCalls, xsrfCalls *atomic.Int32) roundTripFunc {
	return func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == rotateCookiesURL {
			switch rotateCalls.Add(1) {
			case 1:
				return nil, errors.New("dial tcp: lookup accounts.google.com: temporary failure")
			case 2:
				return makeResponse(http.StatusTooManyRequests, nil, ""), nil
			default:
				hdr := make(http.Header)
				hdr.Add("Set-Cookie", "__Secure-1PSIDTS=fresh-psidts; Path=/; Domain=.google.com")

				return makeResponse(http.StatusOK, hdr, `["1"]`), nil
			}
		}

		if xsrfCalls.Add(1) <= 2 {
			hdr := make(http.Header)
			hdr.Set("Location", "https://accounts.google.com/ServiceLogin")

			return makeResponse(http.StatusFound, hdr, ""), nil
		}

		return makeResponse(http.StatusOK, nil, `<script>window.WIZ_global_data = {"SMqcke":"fresh-xsrf"};</script>`), nil
	}
}

func TestHandleUnauthorizedDefersExpiryOnTransientRotateError(t *testing.T) {
	var (
		rotateCalls     atomic.Int32
		xsrfCalls       atomic.Int32
		disconnectCalls atomic.Int32
	)

	c := newTestAuthClient(map[string]string{
		"SID":            "sid-val",
		"HSID":           "hsid-val",
		"SSID":           "ssid-val",
		"OSID":           "osid-val",
		"__Secure-1PSID": "1psid-val",
	}, makeTransientRotateHandler(&rotateCalls, &xsrfCalls))
	c.OnWsDisconnect = func(_ error) {
		disconnectCalls.Add(1)
	}

	// Attempts 1 (network error) and 2 (HTTP 429) must defer expiry.
	for attempt := 1; attempt <= 2; attempt++ {
		err := c.handleUnauthorized(t.Context())
		if err == nil || errors.Is(err, ErrAuthExpired) {
			t.Fatalf("attempt %d: expected retryable error, got %v", attempt, err)
		}

		if c.sessionExpired.Load() || disconnectCalls.Load() != 0 {
			t.Fatalf("attempt %d: expected session not to expire", attempt)
		}
	}

	// Attempt 3: RotateCookies succeeds and /mole/world returns fresh XSRF -> full recovery.
	err := c.handleUnauthorized(t.Context())
	if err != nil {
		t.Fatalf("expected recovery on attempt 3, got %v", err)
	}

	st := c.TokenState()
	if c.sessionExpired.Load() || disconnectCalls.Load() != 0 || st.XSRFToken != "fresh-xsrf" || st.Cookies["__Secure-1PSIDTS"] != "fresh-psidts" {
		t.Fatalf("unexpected post-recovery state: expired=%v disc=%d xsrf=%q psidts=%q",
			c.sessionExpired.Load(), disconnectCalls.Load(), st.XSRFToken, st.Cookies["__Secure-1PSIDTS"])
	}
}

func TestHandleUnauthorizedRequiresConsecutiveFailuresBeforeExpiring(t *testing.T) {
	var (
		rotateCalls   atomic.Int32
		disconnectErr atomic.Pointer[error]
	)

	c := newTestAuthClient(map[string]string{
		"SID":  "sid-val",
		"HSID": "hsid-val",
		"SSID": "ssid-val",
		"OSID": "osid-val",
	}, func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == rotateCookiesURL {
			rotateCalls.Add(1)

			return makeResponse(http.StatusUnauthorized, nil, ""), nil
		}

		hdr := make(http.Header)
		hdr.Set("Location", "https://accounts.google.com/ServiceLogin")

		return makeResponse(http.StatusFound, hdr, ""), nil
	})
	c.OnWsDisconnect = func(err error) {
		disconnectErr.Store(&err)
	}

	// First definitive sign-in redirect warns and requests retry without tearing down.
	err := c.handleUnauthorized(t.Context())
	if err == nil || errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected first definitive sign-in redirect to be retryable, got %v", err)
	}

	if c.sessionExpired.Load() || disconnectErr.Load() != nil {
		t.Fatal("expected session not to expire on first consecutive auth failure")
	}

	// Second consecutive definitive sign-in redirect confirms expiry and tears down.
	err = c.handleUnauthorized(t.Context())
	if !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected second consecutive failure to return ErrAuthExpired, got %v", err)
	}

	if !c.sessionExpired.Load() {
		t.Fatal("expected sessionExpired to be true after consecutive auth failures")
	}

	gotDisc := disconnectErr.Load()
	if gotDisc == nil || !errors.Is(*gotDisc, ErrAuthExpired) {
		t.Fatalf("expected OnWsDisconnect(ErrAuthExpired), got %v", gotDisc)
	}

	// Subsequent doProto calls must fast-fail with ErrAuthExpired without hitting HTTP.
	prevRotateCalls := rotateCalls.Load()

	_, protoErr := c.doProto(t.Context(), "get_self_user_status", nil)
	if !errors.Is(protoErr, ErrAuthExpired) {
		t.Fatalf("expected doProto to fast-fail with ErrAuthExpired, got %v", protoErr)
	}

	if rotateCalls.Load() != prevRotateCalls {
		t.Fatal("expected fast-fail doProto not to perform HTTP requests")
	}
}

func TestHandleUnauthorizedSkipsRedundantRecentRotateCookies(t *testing.T) {
	var rotateCalls atomic.Int32

	c := newTestAuthClient(map[string]string{
		"SID":            "sid-val",
		"HSID":           "hsid-val",
		"SSID":           "ssid-val",
		"OSID":           "osid-val",
		"__Secure-1PSID": "1psid-val",
	}, func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == rotateCookiesURL {
			rotateCalls.Add(1)

			return makeResponse(http.StatusOK, nil, `["1"]`), nil
		}

		return makeResponse(http.StatusOK, nil, `<script>window.WIZ_global_data = {"SMqcke":"ok-xsrf"};</script>`), nil
	})

	// Simulate rotateCookiesIfStale having just succeeded.
	c.authMu.Lock()
	c.lastCookieRotate = time.Now().UTC()
	c.authMu.Unlock()

	err := c.handleUnauthorized(t.Context())
	if err != nil {
		t.Fatalf("expected handleUnauthorized to succeed, got %v", err)
	}

	if rotateCalls.Load() != 0 {
		t.Fatalf("expected handleUnauthorized to skip redundant RotateCookies, got %d calls", rotateCalls.Load())
	}
}

func TestRotateCookiesFailureHint(t *testing.T) {
	cMissing := newTestAuthClient(map[string]string{"SID": "sid-val"}, nil)

	hint := cMissing.rotateCookiesFailureHint(&rotateCookiesStatusError{statusCode: http.StatusUnauthorized})
	if !strings.Contains(hint, "__Secure-1PSID") {
		t.Fatalf("expected missing PSID hint on 401, got %q", hint)
	}

	if got := cMissing.rotateCookiesFailureHint(&rotateCookiesStatusError{statusCode: http.StatusTooManyRequests}); got != "" {
		t.Fatalf("expected empty hint on 429, got %q", got)
	}

	cPresent := newTestAuthClient(map[string]string{"SID": "sid-val", "__Secure-1PSID": "1psid"}, nil)
	if got := cPresent.rotateCookiesFailureHint(&rotateCookiesStatusError{statusCode: http.StatusUnauthorized}); got != "" {
		t.Fatalf("expected empty hint when __Secure-1PSID is present, got %q", got)
	}
}

func TestCookieHeaderCacheRefreshAndFallback(t *testing.T) {
	c := New(Credentials{
		Cookies: map[string]string{
			"SID":            "sid-1",
			"OSID":           "osid-1",
			"LSID":           "lsid-1",
			"__Secure-1PSID": "psid-1",
		},
	})
	c.loadInitialTokenState()

	req1, err := http.NewRequestWithContext(t.Context(), http.MethodGet, chatOriginURL, nil)
	if err != nil {
		t.Fatal(err)
	}

	c.applyCookieAndAuthUserHeaders(req1)

	gotChat := req1.Header.Get("Cookie")
	if !strings.Contains(gotChat, "SID=sid-1") || !strings.Contains(gotChat, "OSID=osid-1") || strings.Contains(gotChat, "LSID=") {
		t.Fatalf("unexpected cached chat Cookie header: %q", gotChat)
	}

	reqRot, err := http.NewRequestWithContext(t.Context(), http.MethodPost, rotateCookiesURL, nil)
	if err != nil {
		t.Fatal(err)
	}

	c.applyRotateCookieHeader(reqRot)

	gotAcc := reqRot.Header.Get("Cookie")
	if !strings.Contains(gotAcc, "LSID=lsid-1") || strings.Contains(gotAcc, "OSID=") {
		t.Fatalf("unexpected cached accounts Cookie header: %q", gotAcc)
	}

	// Cookie rotation must refresh both cached headers immediately.
	c.absorbResponseCookies([]*http.Cookie{
		{Name: "__Secure-1PSIDTS", Value: "rotated-ts-1", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode},
		{Name: "COMPASS", Value: "dynamite=csess-42", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode},
	})

	req2, err := http.NewRequestWithContext(t.Context(), http.MethodGet, chatOriginURL, nil)
	if err != nil {
		t.Fatal(err)
	}

	c.applyCookieAndAuthUserHeaders(req2)

	gotUpdated := req2.Header.Get("Cookie")
	if !strings.Contains(gotUpdated, "__Secure-1PSIDTS=rotated-ts-1") || !strings.Contains(gotUpdated, "COMPASS=dynamite=csess-42") {
		t.Fatalf("expected refreshed cached Cookie header, got %q", gotUpdated)
	}

	// Clients initialized without loadInitialTokenState must still fall back to formatting.
	rawClient := newTestAuthClient(map[string]string{"SID": "direct-sid"}, nil)

	reqRaw, err := http.NewRequestWithContext(t.Context(), http.MethodGet, chatOriginURL, nil)
	if err != nil {
		t.Fatal(err)
	}

	rawClient.applyCookieAndAuthUserHeaders(reqRaw)

	if got := reqRaw.Header.Get("Cookie"); got != "SID=direct-sid" {
		t.Fatalf("expected fallback cookie header, got %q", got)
	}
}

func TestCookieHeaderCacheWizSAPISIDAndReuse(t *testing.T) {
	c := New(Credentials{
		Cookies: map[string]string{
			"SID":  "sid-1",
			"OSID": "osid-1",
		},
	})
	c.loadInitialTokenState()

	// Updating SAPISID via applyWizTokensLocked must refresh cached headers.
	c.authMu.Lock()
	c.applyWizTokensLocked(map[string]any{"WZsZ1e": "wiz-sapisid-99"}, "")
	c.authMu.Unlock()

	reqWiz, err := http.NewRequestWithContext(t.Context(), http.MethodGet, chatOriginURL, nil)
	if err != nil {
		t.Fatal(err)
	}

	c.applyCookieAndAuthUserHeaders(reqWiz)

	if got := reqWiz.Header.Get("Cookie"); !strings.Contains(got, "SAPISID=wiz-sapisid-99") {
		t.Fatalf("expected SAPISID refresh in cached Cookie header, got %q", got)
	}

	// Repeated applyCookieAndAuthUserHeaders calls must reuse the cached Cookie
	// header without rebuilding it (only http.Header.Set's 1-element slice alloc).
	reqReuse, err := http.NewRequestWithContext(t.Context(), http.MethodGet, chatOriginURL, nil)
	if err != nil {
		t.Fatal(err)
	}

	allocs := testing.AllocsPerRun(50, func() {
		c.applyCookieAndAuthUserHeaders(reqReuse)
	})
	if allocs > 1 {
		t.Fatalf("expected <=1 alloc for cached applyCookieAndAuthUserHeaders, got %v", allocs)
	}

	if !strings.Contains(reqReuse.Header.Get("Cookie"), "SAPISID=wiz-sapisid-99") {
		t.Fatalf("unexpected reused Cookie header: %q", reqReuse.Header.Get("Cookie"))
	}
}

func testCookie(name, value string) *http.Cookie {
	return &http.Cookie{
		Name:     name,
		Value:    value,
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
}

func TestAbsorbResponseCookiesSelectiveHeadersAndVolatileSkip(t *testing.T) {
	var (
		updates   atomic.Int32
		lastState TokenState
	)

	c := newBenchCookieClient()
	c.OnTokenUpdate = func(st TokenState) {
		updates.Add(1)

		lastState = st
	}

	// Populate cached accounts header so we can verify selective invalidation.
	reqAcc, err := http.NewRequestWithContext(t.Context(), http.MethodPost, rotateCookiesURL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	c.applyRotateCookieHeader(reqAcc)

	c.authMu.RLock()
	origAccountsHeader := c.cachedAccountsCookieHeader
	origUpdatedAt := c.tokenState.UpdatedAt
	c.authMu.RUnlock()

	// 1. Volatile chat-only cookie (OTZ) updates cached chat header in memory,
	// does NOT invalidate accounts header, does NOT fire OnTokenUpdate, and
	// does NOT advance UpdatedAt.
	c.absorbResponseCookies([]*http.Cookie{testCookie("OTZ", "otz-new-1")})

	if updates.Load() != 0 {
		t.Fatalf("expected volatile OTZ cookie not to trigger OnTokenUpdate, got %d", updates.Load())
	}

	c.authMu.RLock()
	chatHeaderAfterOTZ := c.cachedChatCookieHeader
	accReadyAfterOTZ := c.accountsCookieHeaderReady
	accHeaderAfterOTZ := c.cachedAccountsCookieHeader
	updatedAtAfterOTZ := c.tokenState.UpdatedAt
	c.authMu.RUnlock()

	if !strings.Contains(chatHeaderAfterOTZ, "OTZ=otz-new-1") {
		t.Fatalf("expected chat Cookie header to include new OTZ, got %q", chatHeaderAfterOTZ)
	}

	if !accReadyAfterOTZ || accHeaderAfterOTZ != origAccountsHeader || !updatedAtAfterOTZ.Equal(origUpdatedAt) {
		t.Fatalf("expected OTZ not to invalidate accounts header or UpdatedAt: ready=%v updated=%v", accReadyAfterOTZ, updatedAtAfterOTZ)
	}

	// 2. Accounts-only cookie (LSID) invalidates accounts header lazily, leaves
	// cached chat header untouched, and fires OnTokenUpdate.
	c.absorbResponseCookies([]*http.Cookie{testCookie("LSID", "lsid-rotated-2")})

	if updates.Load() != 1 || lastState.Cookies["LSID"] != "lsid-rotated-2" {
		t.Fatalf("expected LSID update to trigger OnTokenUpdate, updates=%d got=%q", updates.Load(), lastState.Cookies["LSID"])
	}

	c.authMu.RLock()
	chatHeaderAfterLSID := c.cachedChatCookieHeader
	accReadyAfterLSID := c.accountsCookieHeaderReady
	c.authMu.RUnlock()

	if chatHeaderAfterLSID != chatHeaderAfterOTZ || accReadyAfterLSID {
		t.Fatalf("expected LSID to leave chat header intact and mark accounts header dirty: accReady=%v", accReadyAfterLSID)
	}

	c.applyRotateCookieHeader(reqAcc)

	if got := reqAcc.Header.Get("Cookie"); !strings.Contains(got, "LSID=lsid-rotated-2") {
		t.Fatalf("expected lazy accounts header rebuild to include new LSID, got %q", got)
	}
}

func TestAbsorbResponseCookiesMixedBatchAndConsentCookie(t *testing.T) {
	var (
		updates   atomic.Int32
		lastState TokenState
	)

	c := newBenchCookieClient()
	c.OnTokenUpdate = func(st TokenState) {
		updates.Add(1)

		lastState = st
	}

	// Mixed batch (volatile OTZ + critical __Secure-1PSIDTS) persists both.
	c.absorbResponseCookies([]*http.Cookie{
		testCookie("OTZ", "otz-new-3"),
		testCookie("__Secure-1PSIDTS", "1psidts-rotated-3"),
	})

	if updates.Load() != 1 || lastState.Cookies["OTZ"] != "otz-new-3" || lastState.Cookies["__Secure-1PSIDTS"] != "1psidts-rotated-3" {
		t.Fatalf("expected mixed batch to persist both cookies: updates=%d cookies=%+v", updates.Load(), lastState.Cookies)
	}

	// EU consent cookie (SOCS) is not treated as volatile and triggers OnTokenUpdate.
	c.absorbResponseCookies([]*http.Cookie{testCookie("SOCS", "socs-eu-1")})

	if updates.Load() != 2 || lastState.Cookies["SOCS"] != "socs-eu-1" {
		t.Fatalf("expected SOCS update to trigger OnTokenUpdate, updates=%d got=%q", updates.Load(), lastState.Cookies["SOCS"])
	}
}

func TestApplyRotateCookieHeaderConcurrentLazyBuild(t *testing.T) {
	c := newBenchCookieClient()
	c.absorbResponseCookies([]*http.Cookie{testCookie("LSID", "lsid-concurrent")})

	const workers = 8

	var wg sync.WaitGroup

	errCh := make(chan error, workers)

	for range workers {
		wg.Go(func() {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, rotateCookiesURL, http.NoBody)
			if err != nil {
				errCh <- err

				return
			}

			c.applyRotateCookieHeader(req)

			got := req.Header.Get("Cookie")
			if !strings.Contains(got, "LSID=lsid-concurrent") || strings.Contains(got, "OTZ=") {
				errCh <- errors.New("unexpected accounts Cookie header: " + got)
			}
		})
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}
}

func TestAbsorbResponseCookiesSerializesAndOrdersOnTokenUpdate(t *testing.T) {
	c := New(Credentials{
		Cookies: map[string]string{
			"SID":              "sid-1",
			"__Secure-1PSIDTS": "v0",
		},
	})
	c.loadInitialTokenState()

	var (
		inCallback   atomic.Int32
		maxConc      atomic.Int32
		firstEntered = make(chan struct{})
		releaseFirst = make(chan struct{})
		once         sync.Once
		mu           sync.Mutex
		delivered    []string
	)

	c.OnTokenUpdate = func(st TokenState) {
		cur := inCallback.Add(1)

		for {
			prev := maxConc.Load()
			if cur <= prev || maxConc.CompareAndSwap(prev, cur) {
				break
			}
		}

		defer inCallback.Add(-1)

		once.Do(func() {
			close(firstEntered)
			<-releaseFirst
		})

		mu.Lock()

		delivered = append(delivered, st.Cookies["__Secure-1PSIDTS"])
		mu.Unlock()
	}

	var wg sync.WaitGroup

	wg.Go(func() {
		c.absorbResponseCookies([]*http.Cookie{testCookie("__Secure-1PSIDTS", "v1")})
	})

	<-firstEntered

	// While v1's callback is blocked, absorb v2 then v3 concurrently.
	v2Done := make(chan struct{})

	go func() {
		c.absorbResponseCookies([]*http.Cookie{testCookie("__Secure-1PSIDTS", "v2")})
		close(v2Done)
	}()

	// Wait until v2 is absorbed under authMu before applying v3 so v3 is strictly newest.
	deadline := time.Now().Add(2 * time.Second)
	for c.TokenState().Cookies["__Secure-1PSIDTS"] != "v2" {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for v2 cookie absorption")
		}

		time.Sleep(time.Millisecond)
	}

	v3Done := make(chan struct{})

	go func() {
		c.absorbResponseCookies([]*http.Cookie{testCookie("__Secure-1PSIDTS", "v3")})
		close(v3Done)
	}()

	deadline = time.Now().Add(2 * time.Second)
	for c.TokenState().Cookies["__Secure-1PSIDTS"] != "v3" {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for v3 cookie absorption")
		}

		time.Sleep(time.Millisecond)
	}

	close(releaseFirst)
	wg.Wait()
	<-v2Done
	<-v3Done

	if maxConc.Load() != 1 {
		t.Fatalf("expected serialized OnTokenUpdate delivery (max concurrency 1), got %d", maxConc.Load())
	}

	mu.Lock()

	got := append([]string(nil), delivered...)
	mu.Unlock()

	if len(got) == 0 || got[len(got)-1] != "v3" {
		t.Fatalf("expected final delivered __Secure-1PSIDTS to be v3, got sequence %v", got)
	}

	// A delayed goroutine arriving with a superseded sequence must not re-deliver or regress state.
	beforeCount := len(got)

	c.deliverTokenUpdate(1)

	mu.Lock()
	afterCount := len(delivered)
	mu.Unlock()

	if afterCount != beforeCount {
		t.Fatalf("expected superseded seq=1 delivery to be skipped, got count %d -> %d", beforeCount, afterCount)
	}
}

func newBenchCookieClient() *Client {
	pad := strings.Repeat("x", 16)
	c := New(Credentials{
		Cookies: map[string]string{
			"SID":              "sid-benchmark-value-" + pad,
			"HSID":             "hsid-benchmark-value-" + pad,
			"SSID":             "ssid-benchmark-value-" + pad,
			"APISID":           "apisid-benchmark-value-" + pad,
			"SAPISID":          "sapisid-benchmark-value-" + pad,
			"OSID":             "osid-benchmark-value-" + pad,
			"__Secure-OSID":    "sec-osid-benchmark-value-" + pad,
			"COMPASS":          "dynamite=csession-benchmark-value-" + pad,
			"OTZ":              "7890123_44_44__44_",
			"__Secure-1PSID":   "1psid-benchmark-value-" + pad,
			"__Secure-3PSID":   "3psid-benchmark-value-" + pad,
			"__Secure-1PSIDTS": "1psidts-benchmark-value-" + pad,
			"__Secure-3PSIDTS": "3psidts-benchmark-value-" + pad,
			"__Secure-1PSIDCC": "1psidcc-benchmark-value-a",
			"__Secure-3PSIDCC": "3psidcc-benchmark-value-a",
			"LSID":             "lsid-benchmark-value-" + pad,
		},
	})
	c.loadInitialTokenState()
	c.OnTokenUpdate = func(_ TokenState) {}

	return c
}

func BenchmarkAbsorbResponseCookiesVolatileOTZ(b *testing.B) {
	c := newBenchCookieClient()
	batches := [2][]*http.Cookie{
		{testCookie("OTZ", "7890123_44_44__45_")},
		{testCookie("OTZ", "7890123_44_44__46_")},
	}

	i := 0

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		c.absorbResponseCookies(batches[i&1])
		i++
	}
}

func BenchmarkAbsorbResponseCookiesRollingPSIDCC(b *testing.B) {
	c := newBenchCookieClient()
	batches := [2][]*http.Cookie{
		{testCookie("__Secure-1PSIDCC", "1psidcc-benchmark-value-b")},
		{testCookie("__Secure-1PSIDCC", "1psidcc-benchmark-value-c")},
	}

	i := 0

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		c.absorbResponseCookies(batches[i&1])
		i++
	}
}
