package googlechatclient

import (
	"context"
	"crypto/sha1" //nolint:gosec // G505: SHA-1 is required by Google's SAPISIDHASH web auth header format.
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	chatOriginURL              = "https://chat.google.com"
	mailOriginURL              = "https://mail.google.com"
	accountsOriginURL          = "https://accounts.google.com"
	rotateCookiesURL           = "https://accounts.google.com/RotateCookies"
	rotateCookiesBody          = `[0, "-0000000000000000000"]`
	defaultBrowserUA           = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	maxAuthHTMLSize            = 8 << 20 // 8 MiB
	wizGlobalDataStart         = ">window.WIZ_global_data = "
	wizGlobalDataEnd           = ";</script>"
	moleWorldHSParam           = `["h_hs",null,null,[1,0],null,null,"gmail.pinto-server_20230730.06_p0",1,null,[15,38,36,35,26,30,41,18,24,11,21,14,6],null,null,"3Mu86PSulM4.en..es5",0,null,null,[0]]`
	reauthCooldown             = 10 * time.Second
	cookieRotateInterval       = 9 * time.Minute
	cookieRotateMinInterval    = 60 * time.Second
	maxConsecutiveAuthFailures = 2
	compassCookieName          = "COMPASS"
)

// ErrAuthExpired indicates that Google Chat session cookies have expired or
// been revoked and cannot be refreshed automatically without re-authentication.
var ErrAuthExpired = errors.New("googlechatclient: authentication failed (cookies expired or redirected to Google sign-in)")

// ParseCookies parses browser cookies from a JSON TokenState, a browser DevTools
// JSON cookie array ([{"name":...,"value":...}]), a flat JSON object
// ({"SID":...}), or a raw "Cookie:" header string ("SID=...; HSID=...").
func ParseCookies(raw string) map[string]string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}

	if strings.HasPrefix(s, "{") {
		if cookies := parseJSONObjectCookies(s); len(cookies) > 0 {
			return cookies
		}
	}

	if strings.HasPrefix(s, "[") {
		if cookies := parseJSONArrayCookies(s); len(cookies) > 0 {
			return cookies
		}
	}

	return parseRawCookieHeader(s)
}

func parseJSONObjectCookies(raw string) map[string]string {
	var state TokenState

	err := json.Unmarshal([]byte(raw), &state)
	if err == nil && len(state.Cookies) > 0 {
		return cloneStringMap(state.Cookies)
	}

	var flat map[string]any

	err = json.Unmarshal([]byte(raw), &flat)
	if err != nil {
		return nil
	}

	out := make(map[string]string, len(flat))

	for k, v := range flat {
		str, ok := v.(string)
		if ok && strings.TrimSpace(k) != "" && strings.TrimSpace(str) != "" {
			out[strings.TrimSpace(k)] = strings.TrimSpace(str)
		}
	}

	return out
}

func parseJSONArrayCookies(raw string) map[string]string {
	var entries []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
		Path  string `json:"path"`
	}

	err := json.Unmarshal([]byte(raw), &entries)
	if err != nil {
		return nil
	}

	out := make(map[string]string, len(entries))

	for _, e := range entries {
		name := strings.TrimSpace(e.Name)
		val := strings.TrimSpace(e.Value)

		if name == "" || val == "" {
			continue
		}

		// Prefer root-path cookies (especially COMPASS on "/") when multiple paths exist.
		if _, exists := out[name]; exists && e.Path != "/" {
			continue
		}

		out[name] = val
	}

	return out
}

func parseRawCookieHeader(raw string) map[string]string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(s), "cookie:") {
		s = strings.TrimSpace(s[len("cookie:"):])
	}

	out := make(map[string]string)

	for part := range strings.SplitSeq(s, ";") {
		name, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}

		name = strings.TrimSpace(name)
		val = strings.TrimSpace(val)

		if name != "" && val != "" {
			out[name] = val
		}
	}

	return out
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}

	out := make(map[string]string, len(in))
	maps.Copy(out, in)

	return out
}

// Authenticate validates supplied cookies, fetches a fresh XSRF token from
// chat.google.com, identifies the signed-in Google account, and persists the
// updated session snapshot via OnTokenUpdate.
func (c *Client) Authenticate(ctx context.Context) error {
	c.loadInitialTokenState()

	if !c.hasCoreCookies() {
		if c.OnAuthPrompt != nil {
			c.OnAuthPrompt(AuthPrompt{
				Message: "Google Chat requires browser session cookies (SID, HSID, SSID, OSID, SAPISID, COMPASS, and __Secure-1PSID/__Secure-3PSID for automatic rotation) from chat.google.com in TokenSaveFile or via LOGIN cookie <cookies>.",
			})
		}

		return errors.New("googlechatclient: missing required browser cookies (SID, HSID, SSID, OSID)")
	}

	err := c.refreshXSRFWithRecovery(ctx)
	if err != nil {
		return err
	}

	err = c.fetchSelfIdentity(ctx)
	if err != nil {
		return err
	}

	err = c.validateAccountType()
	if err != nil {
		return err
	}

	c.notifyTokenUpdate()

	return nil
}

func (c *Client) loadInitialTokenState() {
	c.authMu.Lock()
	defer c.authMu.Unlock()

	if c.tokenState.Cookies == nil {
		c.tokenState.Cookies = make(map[string]string)
	}

	if c.cred.TokenState != nil {
		st := *c.cred.TokenState
		st.Cookies = cloneStringMap(c.cred.TokenState.Cookies)

		if st.Cookies == nil {
			st.Cookies = make(map[string]string)
		}

		c.tokenState = st
	}

	if c.cred.AuthUser > 0 {
		c.tokenState.AuthUser = c.cred.AuthUser
	}

	if c.cred.AccountType != "" && c.cred.AccountType != AccountAuto {
		c.tokenState.AccountType = c.cred.AccountType
	}

	if c.cred.RawCookies != "" {
		maps.Copy(c.tokenState.Cookies, ParseCookies(c.cred.RawCookies))
	}

	maps.Copy(c.tokenState.Cookies, c.cred.Cookies)

	if csid := extractCSessionID(c.tokenState.Cookies[compassCookieName]); csid != "" {
		c.tokenState.CSessionID = csid
	}

	c.refreshCookieHeadersLocked()

	c.lastCookieRotate = time.Time{}
}

func (c *Client) hasCoreCookies() bool {
	c.authMu.RLock()
	defer c.authMu.RUnlock()

	cookies := c.tokenState.Cookies
	if len(cookies) == 0 {
		return false
	}

	for _, req := range []string{"SID", "HSID", "SSID", "OSID"} {
		if cookies[req] == "" {
			return false
		}
	}

	return true
}

func (c *Client) authUserIndex() int {
	c.authMu.RLock()
	defer c.authMu.RUnlock()

	if c.tokenState.AuthUser > 0 {
		return c.tokenState.AuthUser
	}

	return c.cred.AuthUser
}

func (c *Client) chatBaseURL() string {
	idx := c.authUserIndex()
	if idx > 0 {
		return fmt.Sprintf("%s/u/%d", chatOriginURL, idx)
	}

	return chatOriginURL
}

func (c *Client) refreshXSRFToken(ctx context.Context) error {
	params := url.Values{}
	params.Set("origin", mailOriginURL)
	params.Set("shell", "9")
	params.Set("hl", "en")
	params.Set("wfi", "gtn-roster-iframe-id")
	params.Set("hs", moleWorldHSParam)

	targetURL := c.chatBaseURL() + "/mole/world?" + params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, http.NoBody)
	if err != nil {
		return fmt.Errorf("googlechatclient: build xsrf request: %w", err)
	}

	req.Header.Set("Referer", mailOriginURL+"/")
	req.Header.Set("User-Agent", defaultBrowserUA)
	c.applyCookieAndAuthUserHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("googlechatclient: fetch /mole/world: %w", err)
	}

	defer resp.Body.Close()

	c.absorbResponseCookies(resp.Cookies())

	if resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest {
		loc := resp.Header.Get("Location")

		u, parseErr := url.Parse(loc)
		if parseErr == nil && u.Host != "" {
			c.logger.Debugf("/mole/world redirected (%d) to %s%s", resp.StatusCode, u.Host, u.Path)
		}

		if strings.Contains(loc, "accounts.google.com") {
			return ErrAuthExpired
		}

		return fmt.Errorf("googlechatclient: unexpected redirect (%d) from /mole/world", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAuthHTMLSize))
	if err != nil {
		return fmt.Errorf("googlechatclient: read /mole/world response: %w", err)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("googlechatclient: /mole/world returned HTTP %d", resp.StatusCode)
	}

	return c.parseWizGlobalData(string(body))
}

func (c *Client) parseWizGlobalData(htmlBody string) error {
	_, payload, ok := strings.Cut(htmlBody, wizGlobalDataStart)
	if !ok {
		return errors.New("googlechatclient: missing WIZ_global_data in /mole/world response (cookies may be invalid)")
	}

	rawJSON, _, ok := strings.Cut(payload, wizGlobalDataEnd)
	if !ok {
		return errors.New("googlechatclient: unterminated WIZ_global_data in /mole/world response")
	}

	var wiz map[string]any

	err := json.Unmarshal([]byte(rawJSON), &wiz)
	if err != nil {
		return fmt.Errorf("googlechatclient: decode WIZ_global_data: %w", err)
	}

	if uiType, _ := wiz["qwAQke"].(string); uiType == "AccountsSignInUi" {
		return ErrAuthExpired
	}

	xsrf, _ := wiz["SMqcke"].(string)
	if xsrf == "" {
		return errors.New("googlechatclient: missing XSRF token in WIZ_global_data")
	}

	c.authMu.Lock()
	c.tokenState.XSRFToken = xsrf
	c.applyWizTokensLocked(wiz, htmlBody)
	c.tokenState.UpdatedAt = time.Now().UTC()
	c.tokenStateSeq++
	c.authMu.Unlock()
	c.consecutiveAuthFailures.Store(0)

	return nil
}

func (c *Client) applyWizTokensLocked(wiz map[string]any, htmlBody string) {
	if boqAT, _ := wiz["SNlM0e"].(string); boqAT != "" {
		c.boqAT = boqAT
	}

	if boqSID, _ := wiz["FdrFJe"].(string); boqSID != "" {
		c.boqSID = boqSID
	}

	if boqBL, _ := wiz["cfb2h"].(string); boqBL != "" {
		c.boqBL = boqBL
	}

	if keys := extractGoogleAPIKeys(wiz, htmlBody); len(keys) > 0 {
		c.apiKeys = keys
		if c.apiKey != "" && !slices.Contains(keys, c.apiKey) {
			c.apiKey = ""
		}
	}

	if sapisid, _ := wiz["WZsZ1e"].(string); sapisid != "" {
		if c.tokenState.Cookies == nil {
			c.tokenState.Cookies = make(map[string]string)
		}

		if c.tokenState.Cookies["SAPISID"] != sapisid {
			c.tokenState.Cookies["SAPISID"] = sapisid
			c.refreshCookieHeadersLocked()
		}
	}

	if email, _ := wiz["oPEP7c"].(string); email != "" && c.tokenState.Email == "" {
		c.tokenState.Email = email
	}
}

func extractGoogleAPIKeys(wiz map[string]any, htmlBody string) []string {
	seen := make(map[string]struct{})

	var keys []string

	wizNames := make([]string, 0, len(wiz))
	for k := range wiz {
		wizNames = append(wizNames, k)
	}

	slices.Sort(wizNames)

	for _, name := range wizNames {
		if s, ok := wiz[name].(string); ok && isGoogleAPIKey(s) {
			if _, dup := seen[s]; !dup {
				seen[s] = struct{}{}
				keys = append(keys, s)
			}
		}
	}

	const prefix = "AIzaSy"

	for pos := 0; pos < len(htmlBody); {
		rel := strings.Index(htmlBody[pos:], prefix)
		if rel < 0 {
			break
		}

		start := pos + rel
		end := start + len(prefix)

		for end < len(htmlBody) && end-start < 45 && isAPIKeyChar(htmlBody[end]) {
			end++
		}

		if cand := htmlBody[start:end]; isGoogleAPIKey(cand) {
			if _, dup := seen[cand]; !dup {
				// Detach the key from htmlBody so retaining c.apiKeys does not pin the full /mole/world HTML page.
				cloned := strings.Clone(cand)
				seen[cloned] = struct{}{}
				keys = append(keys, cloned)
			}
		}

		pos = end
	}

	return keys
}

func isAPIKeyChar(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-'
}

func isGoogleAPIKey(s string) bool {
	return strings.HasPrefix(s, "AIzaSy") && len(s) >= 35 && len(s) <= 45
}

func (c *Client) fetchSelfIdentity(ctx context.Context) error {
	respBytes, err := c.doProto(ctx, "get_self_user_status", encodeGetSelfUserStatusRequest())
	if err != nil {
		return fmt.Errorf("googlechatclient: get_self_user_status: %w", err)
	}

	fetchedAt := time.Now()

	st, err := decodeGetSelfUserStatusResponse(respBytes)
	if err != nil {
		return fmt.Errorf("googlechatclient: decode self user status: %w", err)
	}

	if st == nil || st.UserID == "" {
		return errors.New("googlechatclient: get_self_user_status returned empty user ID")
	}

	me := &User{
		ID: st.UserID,
	}

	resolved, resolveErr := c.ResolveUsers(ctx, []string{st.UserID})
	if resolveErr == nil {
		if full := resolved[st.UserID]; full != nil {
			me = full
		}
	}

	c.authMu.Lock()

	if me.Email == "" && c.tokenState.Email != "" {
		me.Email = c.tokenState.Email
	}

	c.tokenState.UserID = me.ID
	c.tokenState.DisplayName = me.DisplayName
	c.tokenState.Email = me.Email
	c.tokenState.OrganizationID = me.OrganizationID
	c.tokenState.AccountType = detectAccountType(me)
	c.tokenState.UpdatedAt = time.Now().UTC()
	c.tokenStateSeq++
	c.authMu.Unlock()

	c.Lock()
	cp := *me
	c.User = &cp
	c.Unlock()

	c.CacheUser(me)
	c.applyUserStatusUpdateWithFetch(st, fetchedAt)

	return nil
}

func detectAccountType(u *User) AccountType {
	if u == nil {
		return AccountPersonal
	}

	if u.IsConsumer {
		return AccountPersonal
	}

	if u.OrganizationID != "" {
		return AccountWork
	}

	lower := strings.ToLower(strings.TrimSpace(u.Email))
	if strings.HasSuffix(lower, "@gmail.com") || strings.HasSuffix(lower, "@googlemail.com") {
		return AccountPersonal
	}

	if lower != "" {
		return AccountWork
	}

	return AccountPersonal
}

func (c *Client) validateAccountType() error {
	desired := c.cred.AccountType
	if desired == "" || desired == AccountAuto {
		return nil
	}

	c.authMu.RLock()
	actual := c.tokenState.AccountType
	c.authMu.RUnlock()

	if actual != "" && actual != desired {
		return fmt.Errorf("googlechatclient: signed-in account is %s, expected %s", actual, desired)
	}

	return nil
}

type rotateCookiesStatusError struct {
	statusCode int
}

func (e *rotateCookiesStatusError) Error() string {
	return fmt.Sprintf("googlechatclient: RotateCookies returned HTTP %d", e.statusCode)
}

func isTransientRotateError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}

	statusErr, ok := errors.AsType[*rotateCookiesStatusError](err)
	if ok {
		return statusErr.statusCode == http.StatusTooManyRequests ||
			statusErr.statusCode >= http.StatusInternalServerError
	}

	return true
}

func (c *Client) recentlyRotatedCookies() bool {
	c.authMu.RLock()
	lastRotate := c.lastCookieRotate
	c.authMu.RUnlock()

	return !lastRotate.IsZero() && time.Since(lastRotate.Round(0)) < cookieRotateMinInterval
}

func (c *Client) hasPSIDCookies() bool {
	c.authMu.RLock()
	defer c.authMu.RUnlock()

	return c.tokenState.Cookies["__Secure-1PSID"] != "" || c.tokenState.Cookies["__Secure-3PSID"] != ""
}

func (c *Client) rotateCookiesFailureHint(err error) string {
	statusErr, ok := errors.AsType[*rotateCookiesStatusError](err)
	if ok && statusErr.statusCode == http.StatusUnauthorized && !c.hasPSIDCookies() {
		return " (missing __Secure-1PSID/__Secure-3PSID cookies; export full chat.google.com Cookie header for automatic cookie rotation)"
	}

	return ""
}

func (c *Client) handleUnauthorizedAuthExpired(rotErr, authErr error) error {
	if isTransientRotateError(rotErr) {
		c.reauthMu.Unlock()
		c.logger.Warnf("Deferring auth expiry because RotateCookies failed transiently (%v); will retry", rotErr)

		return fmt.Errorf("googlechatclient: transient RotateCookies failure during reauth: %w", rotErr)
	}

	failures := c.consecutiveAuthFailures.Add(1)
	c.reauthMu.Unlock()

	if failures < maxConsecutiveAuthFailures {
		c.logger.Warnf("Google Chat auth refresh redirected to sign-in (%d/%d); will retry before expiring session", failures, maxConsecutiveAuthFailures)

		return fmt.Errorf("googlechatclient: auth refresh attempt %d/%d redirected to sign-in", failures, maxConsecutiveAuthFailures)
	}

	c.handleSessionExpired(authErr)

	return authErr
}

func (c *Client) handleUnauthorized(ctx context.Context) error {
	c.reauthMu.Lock()

	if c.sessionExpired.Load() {
		c.reauthMu.Unlock()

		return ErrAuthExpired
	}

	if !c.lastReauth.IsZero() && time.Since(c.lastReauth) < reauthCooldown {
		c.reauthMu.Unlock()

		return nil
	}

	var rotErr error

	if !c.recentlyRotatedCookies() {
		rotErr = c.RotateCookies(ctx)
		if rotErr != nil && ctx.Err() == nil {
			c.logger.Warnf("RotateCookies during reauth failed: %v%s", rotErr, c.rotateCookiesFailureHint(rotErr))
		}
	}

	err := c.refreshXSRFToken(ctx)
	if err != nil {
		if errors.Is(err, ErrAuthExpired) {
			return c.handleUnauthorizedAuthExpired(rotErr, err)
		}

		c.reauthMu.Unlock()

		return err
	}

	c.consecutiveAuthFailures.Store(0)
	c.lastReauth = time.Now()
	c.reauthMu.Unlock()
	c.notifyTokenUpdate()

	return nil
}

func (c *Client) handleSessionExpired(err error) {
	if !c.sessionExpired.CompareAndSwap(false, true) {
		return
	}

	c.logger.Errorf("Google Chat session expired; stopping background loops (re-authentication required): %v", err)
	c.connected.Store(false)
	c.wsConnected.Store(false)

	c.Lock()
	cancel := c.loginCancel
	c.loginCancel = nil
	c.Unlock()

	if cancel != nil {
		cancel()
	}

	c.cancelActiveStream()
	c.notifyDisconnected(err)
}

func (c *Client) refreshXSRFWithRecovery(ctx context.Context) error {
	err := c.refreshXSRFToken(ctx)
	if err == nil {
		return nil
	}

	// Attempt a cookie rotation in case __Secure-1PSIDTS/__Secure-3PSIDTS expired
	// while the underlying session cookies are still valid.
	rotErr := c.RotateCookies(ctx)
	if rotErr != nil {
		c.logger.Warnf("RotateCookies during auth recovery failed: %v%s", rotErr, c.rotateCookiesFailureHint(rotErr))

		return err
	}

	return c.refreshXSRFToken(ctx)
}

func (c *Client) applyAuthHeaders(req *http.Request) {
	c.applyCookieAndAuthUserHeaders(req)

	c.authMu.RLock()
	xsrf := c.tokenState.XSRFToken

	sapisid := c.tokenState.Cookies["SAPISID"]
	if sapisid == "" {
		sapisid = c.tokenState.Cookies["__Secure-3PAPISID"]
	}

	c.authMu.RUnlock()

	if xsrf != "" {
		req.Header.Set("X-Framework-Xsrf-Token", xsrf)
	}

	if sapisid != "" {
		req.Header.Set("Authorization", sapisidAuthHeader(sapisid, chatOriginURL, time.Now()))
	}

	req.Header.Set("Origin", chatOriginURL)
	req.Header.Set("Referer", chatOriginURL+"/")
	req.Header.Set("User-Agent", defaultBrowserUA)
}

func (c *Client) refreshCookieHeadersLocked() {
	c.cachedChatCookieHeader = formatCookieHeader(c.tokenState.Cookies, c.tokenState.CSessionID, isAccountsHostOnlyCookie)
	c.chatCookieHeaderReady = true
	c.accountsCookieHeaderReady = false
}

func (c *Client) applyCookieAndAuthUserHeaders(req *http.Request) {
	c.authMu.RLock()

	cookieHeader := c.cachedChatCookieHeader
	if !c.chatCookieHeaderReady {
		cookieHeader = formatCookieHeader(c.tokenState.Cookies, c.tokenState.CSessionID, isAccountsHostOnlyCookie)
	}

	authUser := c.tokenState.AuthUser
	c.authMu.RUnlock()

	if cookieHeader != "" {
		req.Header.Set("Cookie", cookieHeader)
	}

	if authUser > 0 {
		req.Header.Set("X-Goog-Authuser", strconv.Itoa(authUser))
	}
}

func (c *Client) applyRotateCookieHeader(req *http.Request) {
	c.authMu.RLock()
	ready := c.accountsCookieHeaderReady
	cookieHeader := c.cachedAccountsCookieHeader
	c.authMu.RUnlock()

	if !ready {
		c.authMu.Lock()

		if !c.accountsCookieHeaderReady {
			c.cachedAccountsCookieHeader = formatCookieHeader(c.tokenState.Cookies, "", isChatHostOnlyCookie)
			c.accountsCookieHeaderReady = true
		}

		cookieHeader = c.cachedAccountsCookieHeader
		c.authMu.Unlock()
	}

	if cookieHeader != "" {
		req.Header.Set("Cookie", cookieHeader)
	}
}

// RotateCookies calls accounts.google.com/RotateCookies to refresh short-lived
// session security cookies (__Secure-1PSIDTS / __Secure-3PSIDTS) and persists
// any updated cookies via OnTokenUpdate.
func (c *Client) RotateCookies(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rotateCookiesURL, strings.NewReader(rotateCookiesBody))
	if err != nil {
		return fmt.Errorf("googlechatclient: build RotateCookies request: %w", err)
	}

	// RotateCookies is called from the same-origin accounts.google.com/RotateCookiesPage
	// iframe in browsers; sending Origin/Referer from chat.google.com triggers 401/403.
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", accountsOriginURL)
	req.Header.Set("Referer", accountsOriginURL+"/")
	req.Header.Set("User-Agent", defaultBrowserUA)
	c.applyRotateCookieHeader(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("googlechatclient: RotateCookies: %w", sanitizeRequestError(err))
	}

	defer resp.Body.Close()

	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	c.absorbResponseCookies(resp.Cookies())

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return &rotateCookiesStatusError{statusCode: resp.StatusCode}
	}

	c.authMu.Lock()
	c.lastCookieRotate = time.Now().UTC()
	c.authMu.Unlock()

	return nil
}

func (c *Client) runCookieRotation(ctx context.Context) {
	ticker := time.NewTicker(cookieRotateInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			err := c.RotateCookies(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}

				if !c.cookieRotateWarned.Swap(true) {
					c.logger.Warnf("Background RotateCookies failed: %v%s", err, c.rotateCookiesFailureHint(err))
				} else {
					c.logger.Debugf("Background RotateCookies failed: %v", err)
				}

				continue
			}

			if c.cookieRotateWarned.Swap(false) {
				c.logger.Info("Background RotateCookies recovered")
			}
		}
	}
}

func (c *Client) absorbCookieLocked(ck *http.Cookie, now time.Time) (bool, bool, bool) {
	if isStaleCookie(ck, now) {
		return false, false, false
	}

	// Preserve root-path COMPASS (carrying dynamite=<csessionid>) against
	// non-root subpath COMPASS cookies.
	if ck.Name == compassCookieName && ck.Path != "" && ck.Path != "/" && extractCSessionID(ck.Value) == "" {
		return false, false, false
	}

	var chatChanged, accountsChanged, persistChanged bool

	if c.tokenState.Cookies[ck.Name] != ck.Value {
		c.tokenState.Cookies[ck.Name] = ck.Value
		chatChanged = !isAccountsHostOnlyCookie(ck.Name)
		accountsChanged = !isChatHostOnlyCookie(ck.Name)
		persistChanged = !isVolatileCookie(ck.Name)
	}

	if ck.Name == compassCookieName {
		if csid := extractCSessionID(ck.Value); csid != "" && csid != c.tokenState.CSessionID {
			c.tokenState.CSessionID = csid
			chatChanged = true
			persistChanged = true
		}
	}

	return chatChanged, accountsChanged, persistChanged
}

func (c *Client) absorbResponseCookies(cookies []*http.Cookie) {
	if len(cookies) == 0 {
		return
	}

	now := time.Now()

	var chatChanged, accountsChanged, persistChanged bool

	c.authMu.Lock()

	if c.tokenState.Cookies == nil {
		c.tokenState.Cookies = make(map[string]string)
	}

	for _, ck := range cookies {
		cc, ac, pc := c.absorbCookieLocked(ck, now)
		if cc {
			chatChanged = true
		}

		if ac {
			accountsChanged = true
		}

		if pc {
			persistChanged = true
		}
	}

	if chatChanged {
		c.cachedChatCookieHeader = formatCookieHeader(c.tokenState.Cookies, c.tokenState.CSessionID, isAccountsHostOnlyCookie)
		c.chatCookieHeaderReady = true
	}

	if accountsChanged {
		c.accountsCookieHeaderReady = false
	}

	var notifySeq uint64

	if persistChanged {
		c.tokenState.UpdatedAt = now.UTC()
		c.tokenStateSeq++
		notifySeq = c.tokenStateSeq
	}

	c.authMu.Unlock()

	if notifySeq != 0 {
		c.deliverTokenUpdate(notifySeq)
	}
}

// isVolatileCookie reports ephemeral non-auth/telemetry cookies rotated
// frequently on Google responses. They remain absorbed into in-memory Cookie
// headers, but changing them alone does not require persisting TokenState.
func isVolatileCookie(name string) bool {
	switch name {
	case "OTZ", "NID", "AEC", "1P_JAR":
		return true
	default:
		return false
	}
}

func isStaleCookie(ck *http.Cookie, now time.Time) bool {
	if ck == nil || ck.Name == "" || ck.Value == "" {
		return true
	}

	// Ignore deletion/expired Set-Cookie directives so valid session tokens
	// are never overwritten with empty/expired markers.
	return ck.MaxAge < 0 || strings.EqualFold(ck.Value, "deleted") || (!ck.Expires.IsZero() && ck.Expires.Before(now))
}

func isChatHostOnlyCookie(name string) bool {
	switch name {
	case "OSID", "__Secure-OSID", compassCookieName, "OTZ":
		return true
	default:
		return false
	}
}

func isAccountsHostOnlyCookie(name string) bool {
	switch name {
	case "LSID", "__Host-1PLSID", "__Host-3PLSID", "__Host-GAPS", "ACCOUNT_CHOOSER":
		return true
	default:
		return false
	}
}

func cookieHeaderSize(cookies map[string]string, csessionid string, skip func(string) bool) (int, bool) {
	hasCompass := false
	size := 0

	for k, v := range cookies {
		if k == "" || v == "" || (skip != nil && skip(k)) {
			continue
		}

		if k == compassCookieName {
			hasCompass = true
		}

		if size > 0 {
			size += 2
		}

		size += len(k) + 1 + len(v)
	}

	if !hasCompass && csessionid != "" {
		if size > 0 {
			size += 2
		}

		size += len("COMPASS=dynamite=") + len(csessionid)
	}

	return size, hasCompass
}

func formatCookieHeader(cookies map[string]string, csessionid string, skip func(string) bool) string {
	if len(cookies) == 0 && csessionid == "" {
		return ""
	}

	size, hasCompass := cookieHeaderSize(cookies, csessionid, skip)
	if size == 0 {
		return ""
	}

	var b strings.Builder
	b.Grow(size)

	for k, v := range cookies {
		if k == "" || v == "" || (skip != nil && skip(k)) {
			continue
		}

		if b.Len() > 0 {
			b.WriteString("; ")
		}

		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(v)
	}

	if !hasCompass && csessionid != "" {
		if b.Len() > 0 {
			b.WriteString("; ")
		}

		b.WriteString("COMPASS=dynamite=")
		b.WriteString(csessionid)
	}

	return b.String()
}

func extractCSessionID(compassVal string) string {
	val := strings.TrimSpace(compassVal)
	if after, ok := strings.CutPrefix(val, "dynamite="); ok {
		return after
	}

	if after, ok := strings.CutPrefix(val, "dynamite-ui="); ok {
		return after
	}

	return ""
}

func sapisidAuthHeader(sapisid, origin string, now time.Time) string {
	ts := strconv.FormatInt(now.Unix(), 10)
	//nolint:gosec // G401: SHA-1 digest is defined by Google's SAPISIDHASH protocol.
	sum := sha1.Sum([]byte(ts + " " + sapisid + " " + origin))
	hash := ts + "_" + hex.EncodeToString(sum[:])

	return "SAPISIDHASH " + hash + " SAPISID1PHASH " + hash + " SAPISID3PHASH " + hash
}

func (c *Client) notifyTokenUpdate() {
	c.deliverTokenUpdate(0)
}

func (c *Client) deliverTokenUpdate(minSeq uint64) {
	onTokenUpdate := c.OnTokenUpdate
	if onTokenUpdate == nil {
		return
	}

	c.tokenNotifyMu.Lock()
	defer c.tokenNotifyMu.Unlock()

	if minSeq > 0 && minSeq <= c.lastNotifiedTokenSeq {
		return
	}

	state, seq := c.tokenStateWithSeq()
	if minSeq > 0 && seq <= c.lastNotifiedTokenSeq {
		return
	}

	onTokenUpdate(state)

	if seq > c.lastNotifiedTokenSeq {
		c.lastNotifiedTokenSeq = seq
	}
}
