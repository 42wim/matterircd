package matterclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
)

// GetCachedUser returns the user from local cache without triggering a REST API lookup.
func (m *Client) GetCachedUser(userID string) *model.User {
	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	return m.Users.users[userID]
}

// GetCachedUserName returns the cached username if available, or empty string.
func (m *Client) GetCachedUserName(userID string) string {
	if u := m.GetCachedUser(userID); u != nil {
		return u.Username
	}

	return ""
}

func (m *Client) GetNickName(ctx context.Context, userID string) string {
	if user := m.GetUser(ctx, userID); user != nil {
		return user.Nickname
	}

	return ""
}

func (m *Client) GetStatus(ctx context.Context, userID string) string {
	return m.getStatus(ctx, userID, false)
}

// GetStatusFresh is GetStatus but bypasses the status TTL, for paths that show
// last-online info (RPL_AWAY, WHOIS). Calls within freshStatusMinInterval of the
// last fetch for the user reuse the cache.
func (m *Client) GetStatusFresh(ctx context.Context, userID string) string {
	return m.getStatus(ctx, userID, true)
}

//nolint:funlen,gocognit,gocyclo
func (m *Client) getStatus(ctx context.Context, userID string, force bool) string {
	const (
		activeThreshold  = 20 * time.Minute
		offlineThreshold = 2 * time.Hour
		statusTTL        = 5 * time.Minute
		// Offline/away users send no websocket activity, so their cached
		// last_activity_at goes stale; re-fetch sooner.
		inactiveStatusTTL = 30 * time.Second
		// Bound the extra latency a refresh can add to a DM.
		inactiveFetchTimeout = 3 * time.Second
		// Rate limit for forced refreshes, per user.
		freshStatusMinInterval = 30 * time.Second
	)

	m.Users.mu.RLock()
	lastActive := m.Users.lastUserActivity[userID]
	status, ok := m.Users.statuses[userID]
	lastFetched := m.Users.statusLastUpdated[userID]
	m.Users.mu.RUnlock()

	if force {
		// Bounds the status request and any user lookup that follows it.
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, inactiveFetchTimeout)
		defer cancel()
	}

	userName := m.GetCachedUserName(userID)

	ttl := statusTTL
	if status != model.StatusOnline {
		ttl = inactiveStatusTTL
	}

	sinceFetch := time.Since(time.Unix(lastFetched, 0))
	isStale := !ok || lastFetched == 0 || sinceFetch > ttl

	// The REST attempt is reserved under the lock, so concurrent forced calls
	// can't both pass the interval check.
	m.Users.mu.Lock()

	if force && ok {
		lastREST := m.Users.statusRESTFetched[userID]
		isStale = lastREST == 0 || time.Since(time.Unix(lastREST, 0)) > freshStatusMinInterval
	}

	if isStale {
		if m.Users.statusRESTFetched == nil {
			m.Users.statusRESTFetched = make(map[string]int64, 1000)
		}

		m.Users.statusRESTFetched[userID] = time.Now().Unix()
	} else if force {
		// A concurrent refresh may have updated these since the initial snapshot.
		lastActive = m.Users.lastUserActivity[userID]
		status = m.Users.statuses[userID]
	}

	m.Users.mu.Unlock()

	if isStale { //nolint:nestif
		fetchCtx := ctx
		maxRetries := 10

		// Refreshing an already cached inactive user is best effort: one attempt
		// with a short timeout, falling back to the cached value.
		if force || (ok && ttl == inactiveStatusTTL) {
			maxRetries = 0
		}

		if !force && maxRetries == 0 {
			var cancel context.CancelFunc

			fetchCtx, cancel = context.WithTimeout(ctx, inactiveFetchTimeout)
			defer cancel()
		}

		retryCount := 0

		for {
			if m.apiDebugEnabled() {
				m.apiLogger.Debugf("GetStatus: GetUserStatus: User: %s (%s) #%d", m.redactUser(userName), userID, retryCount)
			}

			res, resp, err := m.Client.GetUserStatus(fetchCtx, userID, "")
			if err == nil {
				// SetUserStatus only raises last activity; the API value is authoritative, so a
				// wrongly high cached value (e.g. from a bulk load) is lowered, but only if no
				// newer websocket activity replaced the value seen before the request.
				m.Users.mu.Lock()

				key := m.Users.userIDKey(userID)
				cur := m.Users.lastUserActivity[key]
				apiActive := res.LastActivityAt / 1000

				status = m.setUserStatus(userID, res.Status, true, "GetUserStatus", apiActive)

				if apiActive > 0 && apiActive < cur && cur == lastActive {
					m.logActivityChange(key, cur, apiActive, "GetUserStatus (replace)")
					m.Users.lastUserActivity[key] = apiActive
				}

				m.markStatusVerifiedLocked(userID, apiActive)

				m.Users.mu.Unlock()

				break
			}

			shouldRetry, hErr := m.HandleRetry(fetchCtx, "GetUserStatus", err, retryCount, maxRetries, resp)
			if hErr == nil && shouldRetry {
				retryCount++

				continue
			}

			// Fallback to existing cached status if HTTP API fails completely
			m.Users.mu.Lock()
			if m.Users.statusLastUpdated == nil {
				m.Users.statusLastUpdated = make(map[string]int64, 1000)
			}

			m.Users.statusLastUpdated[userID] = time.Now().Unix()

			status = m.Users.statuses[userID]
			if status == "" {
				status = model.StatusOffline
				m.Users.statuses[userID] = status
			}

			m.Users.mu.Unlock()

			break
		}

		m.Users.mu.RLock()
		lastActive = m.Users.lastUserActivity[userID]
		m.Users.mu.RUnlock()
	}

	if m.GetCachedUser(userID) == nil {
		m.GetUser(ctx, userID)

		m.Users.mu.RLock()

		if lastActive == 0 {
			lastActive = m.Users.lastUserActivity[userID]
		}

		m.Users.mu.RUnlock()
	}

	// Only let recent activity override if the user is marked offline;
	// never override explicit server states like "away", "dnd", or "ooo" (OutOfOffice).
	if status == model.StatusOffline && lastActive > 0 && time.Since(time.Unix(lastActive, 0)) < activeThreshold {
		status = model.StatusOnline
	}

	// Downgrade zombie online sessions with no activity for > offlineThreshold to offline (bots exempt)
	if !m.IsBot(userID) && status == model.StatusOnline && lastActive > 0 && time.Since(time.Unix(lastActive, 0)) > offlineThreshold {
		status = model.StatusOffline
	}

	return status
}

//nolint:funlen,gocognit,gocyclo
func (m *Client) GetStatuses(ctx context.Context) map[string]string {
	const (
		activeThreshold  = 20 * time.Minute
		offlineThreshold = 2 * time.Hour
	)

	now := time.Now()

	m.Users.mu.RLock()
	statuses := make(map[string]string, len(m.Users.users))

	var missingIDs []string

	for id := range m.Users.users {
		status, ok := m.Users.statuses[id]
		lastActive := m.Users.lastUserActivity[id]

		if !m.IsBot(id, true) && ok && status == model.StatusOnline && lastActive > 0 && now.Sub(time.Unix(lastActive, 0)) > offlineThreshold {
			statuses[id] = model.StatusOffline

			continue
		}

		if ok && status != model.StatusOffline {
			statuses[id] = status

			continue
		}

		if lastActive > 0 && now.Sub(time.Unix(lastActive, 0)) < activeThreshold {
			statuses[id] = model.StatusOnline

			continue
		}

		if ok {
			statuses[id] = status
		} else {
			missingIDs = append(missingIDs, id)
		}
	}

	m.Users.mu.RUnlock()

	if len(missingIDs) == 0 {
		return statuses
	}

	const batchSize = 5000

	succeededIDs := make([]string, 0, len(missingIDs))

	for i := 0; i < len(missingIDs); i += batchSize {
		if ctx.Err() != nil || m.IsAborted(ctx) {
			break
		}

		end := min(i+batchSize, len(missingIDs))
		batch := missingIDs[i:end]

		retryCount := 0

		for {
			if len(batch) <= 8 {
				m.apiLogger.Debugf("GetStatuses: GetUsersStatusesByIds: Batch: %d %v #%d", len(batch), batch, retryCount)
			} else {
				m.apiLogger.Debugf("GetStatuses: GetUsersStatusesByIds: Batch: %d #%d", len(batch), retryCount)
			}

			res, resp, err := m.Client.GetUsersStatusesByIds(ctx, batch)
			if err == nil {
				m.Users.mu.Lock()
				for _, st := range res {
					statuses[st.UserId] = m.setUserStatus(st.UserId, st.Status, true, "GetUsersStatusesByIds", st.LastActivityAt/1000)
				}
				m.Users.mu.Unlock()

				succeededIDs = append(succeededIDs, batch...)

				break // Break the retry loop on success to move to the next batch
			}

			shouldRetry, hErr := m.HandleRetry(ctx, "GetUsersStatusesByIds", err, retryCount, 10, resp)
			if hErr == nil && shouldRetry {
				retryCount++

				continue
			}

			// If it completely fails after retries, break the loop and continue to the next batch
			m.logger.Errorf("GetStatuses failed for batch starting at index %d: %v", i, m.redactErr(err))

			break
		}
	}

	if len(succeededIDs) > 0 {
		m.Users.mu.Lock()
		for _, id := range succeededIDs {
			if _, ok := statuses[id]; !ok {
				statuses[id] = m.SetUserStatus(id, model.StatusOffline, true, 0)
			}
		}
		m.Users.mu.Unlock()
	}

	return statuses
}

// GetCachedTeamByName returns a joined team matching name from the local cache
// without issuing a REST request.
func (m *Client) GetCachedTeamByName(name string) *model.Team {
	if name == "" {
		return nil
	}

	m.RLock()
	defer m.RUnlock()

	if m.Team != nil && m.Team.Team != nil && strings.EqualFold(m.Team.Team.Name, name) {
		return m.Team.Team
	}

	for _, t := range m.OtherTeams {
		if t != nil && t.Team != nil && strings.EqualFold(t.Team.Name, name) {
			return t.Team
		}
	}

	return nil
}

func (m *Client) GetTeamByName(ctx context.Context, name string) (*model.Team, error) {
	if team := m.GetCachedTeamByName(name); team != nil {
		return team, nil
	}

	retryCount := 0

	for {
		if m.apiDebugEnabled() {
			m.apiLogger.Debugf("GetTeamByName: TeamName: %s #%d", m.redactTeam(name), retryCount)
		}

		team, resp, err := m.Client.GetTeamByName(ctx, name, "")
		if err == nil {
			return team, nil
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "GetTeamByName", err, retryCount, 10, resp)
		if hErr == nil && shouldRetry {
			retryCount++

			continue
		}

		m.logger.Errorf("GetTeamByName failed for %s: %v", m.redactTeam(name), m.redactErr(err))

		return nil, err
	}
}

func (m *Client) GetTeamID() string {
	m.RLock()
	defer m.RUnlock()

	if m.Team == nil {
		return ""
	}

	return m.Team.ID
}

// GetTeamName returns the name of the specified teamId
func (m *Client) GetTeamName(ctx context.Context, teamID string) string {
	m.RLock()
	defer m.RUnlock()

	if t, ok := m.OtherTeams[teamID]; ok && t != nil && t.Team != nil {
		return t.Team.Name
	}

	if m.Team != nil && m.Team.ID == teamID && m.Team.Team != nil {
		return m.Team.Team.Name
	}

	for _, t := range m.OtherTeams {
		if t != nil && t.ID == teamID && t.Team != nil {
			return t.Team.Name
		}
	}

	return ""
}

// GetUser for backwards compatibility
func (m *Client) GetUser(ctx context.Context, userID string) *model.User {
	return m.GetUserByUserID(ctx, userID)
}

func (m *Client) GetUserByUserID(ctx context.Context, userID string) *model.User {
	m.Users.mu.RLock()
	user, exists := m.Users.users[userID]
	m.Users.mu.RUnlock()

	if exists {
		return user
	}

	var mmuser *model.User

	retryCount := 0
	for {
		m.apiLogger.Debugf("GetUser: UserID: %s #%d", userID, retryCount)

		res, resp, err := m.Client.GetUser(ctx, userID, "")
		if err == nil {
			mmuser = res
			break
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "GetUser", err, retryCount, 10, resp)
		if hErr == nil && shouldRetry {
			retryCount++
			continue
		}

		if m.debugEnabled() {
			m.logger.Debugf("GetUser failed to fetch missing user %s: %s", userID, m.redactErr(err))
		}

		return nil
	}

	m.UpdateUser(mmuser)

	return mmuser
}

func (m *Client) getCachedUserByUsername(username string) *model.User {
	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	if u, ok := m.Users.users[username]; ok {
		return u
	}

	for _, u := range m.Users.users {
		if u.Username == username {
			return u
		}
	}

	return nil
}

func (m *Client) GetUserByUsername(ctx context.Context, username string) *model.User {
	if u := m.getCachedUserByUsername(username); u != nil {
		return u
	}

	var mmuser *model.User

	// Query API by Username (handles genuine 26-character usernames)
	retryCount := 0

	for {
		m.logAPIDebugUsername("GetUserByUsername", username, retryCount)

		res, resp, err := m.Client.GetUserByUsername(ctx, username, "")
		if err == nil {
			mmuser = res
			break
		}

		// If user not found and the string looks like an ID, cascade to GetUser
		if resp != nil && resp.StatusCode == http.StatusNotFound && model.IsValidId(username) {
			m.logDebugUserNotFound(username)

			return m.GetUser(ctx, username)
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "GetUserByUsername", err, retryCount, 10, resp)
		if hErr == nil && shouldRetry {
			retryCount++
			continue
		}

		// Fallback attempt by ID only on non-fatal client errors (e.g. 400/404), not cancellation or 5xx/auth expiry.
		if ctx.Err() == nil && !m.IsAborted(ctx) && resp != nil && resp.StatusCode < http.StatusInternalServerError && model.IsValidId(username) {
			return m.GetUser(ctx, username)
		}

		m.logDebugUserLookupFailed(username, err)

		return nil
	}

	m.UpdateUser(mmuser)

	return mmuser
}

func (m *Client) GetUserChannels(ctx context.Context, userID string) ([]*model.Channel, error) {
	teamID := m.GetTeamID()
	if teamID == "" || userID == "" {
		return nil, nil
	}

	userName := m.GetCachedUserName(userID)
	retryCount := 0

	for {
		if m.apiDebugEnabled() {
			m.apiLogger.Debugf("GetUserChannels: GetChannelsForTeamForUser: User: %s (%s) #%d", m.redactUser(userName), userID, retryCount)
		}

		channels, resp, err := m.Client.GetChannelsForTeamForUser(ctx, teamID, userID, false, "")
		if err == nil {
			return channels, nil
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "GetUserChannels", err, retryCount, 10, resp)
		if hErr == nil && shouldRetry {
			retryCount++

			continue
		}

		if m.debugEnabled() {
			m.logger.Debugf("GetUserChannels failed for %s (%s): %s", m.redactUser(userName), userID, m.redactErr(err))
		}

		return nil, err
	}
}

// GetUserCount returns the total number of cached team users.
func (m *Client) GetUserCount() int {
	if m == nil || m.Users == nil {
		return 0
	}

	m.Users.mu.RLock()
	n := len(m.Users.users)
	m.Users.mu.RUnlock()

	return n
}

func hasCustomStatusJSON(rawJSON string) bool {
	return rawJSON != "" && rawJSON != "{}" && rawJSON != "null"
}

// GetUserRawCustomStatus parses and returns the active raw custom status and
// optional UTC expiry instant for userID from the cached user's Props.
// Returns (CustomStatus{}, time.Time{}, false) when unset, invalid, or expired.
// No timezone loading or display formatting is performed.
func (m *Client) GetUserRawCustomStatus(userID string) (CustomStatus, time.Time, bool) {
	m.Users.mu.RLock()

	var rawJSON string
	if u := m.Users.users[userID]; u != nil && u.Props != nil {
		rawJSON = u.Props["customStatus"]
	}

	m.Users.mu.RUnlock()

	if !hasCustomStatusJSON(rawJSON) {
		return CustomStatus{}, time.Time{}, false
	}

	var status CustomStatus

	err := json.Unmarshal([]byte(rawJSON), &status)
	if err != nil {
		return CustomStatus{}, time.Time{}, false
	}

	if status.Emoji == "" && status.Text == "" {
		return CustomStatus{}, time.Time{}, false
	}

	if status.Duration == "dont_clear" || status.ExpiresAt == "" || status.ExpiresAt == "0001-01-01T00:00:00Z" {
		return status, time.Time{}, true
	}

	expiry, parseErr := time.Parse(time.RFC3339, status.ExpiresAt)
	if parseErr != nil || !expiry.After(time.Now()) {
		return CustomStatus{}, time.Time{}, false
	}

	return status, expiry, true
}

// HasUserCustomStatus reports whether userID currently has an active, unexpired
// custom status without performing timezone lookups or display formatting.
func (m *Client) HasUserCustomStatus(userID string) bool {
	_, _, ok := m.GetUserRawCustomStatus(userID)

	return ok
}

// markStatusVerifiedLocked stamps the user only if the cached last activity equals the positive
// server-provided value, so a retained bulk-loaded or newer value is never marked as confirmed.
//
// The users cache has to be locked.
func (m *Client) markStatusVerifiedLocked(userID string, serverActivity int64) {
	key := m.Users.userIDKey(userID)

	if serverActivity <= 0 || m.Users.lastUserActivity[key] != serverActivity {
		return
	}

	if m.Users.statusVerified == nil {
		m.Users.statusVerified = make(map[string]statusVerification, 1000)
	}

	m.Users.statusVerified[key] = statusVerification{at: time.Now().Unix(), activity: serverActivity}
}

// StatusVerifiedAt returns the unix time the user's status and last activity were last
// confirmed by the server (a successful status fetch or a status_change event), or 0 if
// never. Bulk loads and failed fetches that fall back to the cache don't count, so callers
// can tell whether a last-activity value is trustworthy.
func (m *Client) StatusVerifiedAt(userID string) int64 {
	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	key := m.Users.userIDKey(userID)
	verified := m.Users.statusVerified[key]

	// A later bulk load may have replaced the confirmed activity.
	if verified.activity != m.Users.lastUserActivity[key] {
		return 0
	}

	return verified.at
}

// logActivityChange records which path wrote a lastUserActivity value, to trace stale timestamps.
func (m *Client) logActivityChange(userID string, oldSec, newSec int64, source string) {
	if oldSec == newSec {
		return
	}

	m.logger.Tracef("lastUserActivity: %s: %d -> %d via %s", userID, oldSec, newSec, source)
}

// GetUserLastActivity returns the unix timestamp (in seconds) of the user's last activity.
func (m *Client) GetUserLastActivity(userID string) int64 {
	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	return m.Users.lastUserActivity[userID]
}

func preferredTimezone(tz map[string]string) string {
	if len(tz) == 0 {
		return ""
	}

	if tz["useAutomaticTimezone"] == "true" && tz["automaticTimezone"] != "" {
		return tz["automaticTimezone"]
	}

	return tz["manualTimezone"]
}

// GetUserTimezone returns the preferred raw IANA timezone name for userID from
// the users cache, or "" if unset.
func (m *Client) GetUserTimezone(userID string) string {
	m.Users.mu.RLock()

	var tz string
	if user := m.Users.users[userID]; user != nil {
		tz = preferredTimezone(user.Timezone)
	}

	m.Users.mu.RUnlock()

	return tz
}

// GetSelfTimezone returns the preferred raw IANA timezone name for the
// logged-in user, checking the users cache first so live user_updated changes
// take effect immediately.
func (m *Client) GetSelfTimezone() string {
	m.RLock()

	var (
		selfID string
		selfTZ string
	)

	if m.User != nil {
		selfID = m.User.Id
		selfTZ = preferredTimezone(m.User.Timezone)
	}

	m.RUnlock()

	if selfID != "" {
		m.Users.mu.RLock()

		user := m.Users.users[selfID]
		hasCachedTZ := user != nil && user.Timezone != nil

		var cachedTZ string
		if hasCachedTZ {
			cachedTZ = preferredTimezone(user.Timezone)
		}

		m.Users.mu.RUnlock()

		if hasCachedTZ {
			return cachedTZ
		}
	}

	return selfTZ
}

func (m *Client) GetUserName(ctx context.Context, userID string) string {
	if user := m.GetUser(ctx, userID); user != nil {
		return user.Username
	}

	return ""
}

func (m *Client) GetUsers() map[string]*model.User {
	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	users := make(map[string]*model.User, len(m.Users.users))
	maps.Copy(users, m.Users.users)

	return users
}

// GetUserIDs returns the IDs of all cached users.
func (m *Client) GetUserIDs() []string {
	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	ids := make([]string, 0, len(m.Users.users))
	for id := range m.Users.users {
		ids = append(ids, id)
	}

	return ids
}

// IsBot reports whether the cached user is a bot account safely under the cache lock.
func (m *Client) IsBot(userID string, batchLock ...bool) bool {
	hasBatchLock := len(batchLock) > 0 && batchLock[0]
	if !hasBatchLock {
		m.Users.mu.RLock()
		defer m.Users.mu.RUnlock()
	}

	u := m.Users.users[userID]
	if u == nil {
		return false
	}

	return u.IsBot || u.AuthService == "bot" || strings.Contains(u.Roles, "bot")
}

func (c *UsersCache) RecordUserActivity(userID string) {
	if userID == "" {
		return
	}

	c.mu.Lock()
	if c.lastUserActivity == nil {
		c.lastUserActivity = make(map[string]int64, 1000)
	}

	c.lastUserActivity[c.userIDKey(userID)] = time.Now().Unix()
	c.mu.Unlock()
}

func (m *Client) SearchUsers(ctx context.Context, search *model.UserSearch) ([]*model.User, error) {
	retryCount := 0
	for {
		m.apiLogger.Debugf("SearchUsers: term_len=%d #%d", len(search.Term), retryCount)

		users, resp, err := m.Client.SearchUsers(ctx, search)
		if err == nil {
			return users, nil
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "SearchUsers", err, retryCount, 10, resp)
		if hErr == nil && shouldRetry {
			retryCount++

			continue
		}

		m.logger.Errorf("SearchUsers failed (term_len=%d): %v", len(search.Term), m.redactErr(err))

		return nil, err
	}
}

func (m *Client) SetUserStatus(userID string, rawStatus string, batchLock bool, lastActivityAt ...int64) string {
	return m.setUserStatus(userID, rawStatus, batchLock, "SetUserStatus", lastActivityAt...)
}

// setUserStatus is SetUserStatus with the origin of lastActivityAt recorded for debug logging.
func (m *Client) setUserStatus(userID string, rawStatus string, batchLock bool, source string, lastActivityAt ...int64) string {
	statusStr := model.StatusOffline

	switch rawStatus {
	case model.StatusOnline:
		statusStr = model.StatusOnline
	case model.StatusAway:
		statusStr = model.StatusAway
	case model.StatusDnd:
		statusStr = model.StatusDnd
	case model.StatusOutOfOffice:
		statusStr = model.StatusOutOfOffice
	}

	if !batchLock {
		m.Users.mu.Lock()
		defer m.Users.mu.Unlock()
	}

	userID = m.Users.userIDKey(userID)

	if m.Users.statusLastUpdated == nil {
		m.Users.statusLastUpdated = make(map[string]int64, 1000)
	}

	m.Users.statuses[userID] = statusStr

	if len(lastActivityAt) > 0 {
		m.Users.statusLastUpdated[userID] = time.Now().Unix()
	}

	if len(lastActivityAt) > 0 && lastActivityAt[0] > 0 {
		if m.Users.lastUserActivity == nil {
			m.Users.lastUserActivity = make(map[string]int64, 1000)
		}

		if lastActivityAt[0] > m.Users.lastUserActivity[userID] {
			m.logActivityChange(userID, m.Users.lastUserActivity[userID], lastActivityAt[0], source)
			m.Users.lastUserActivity[userID] = lastActivityAt[0]
		}
	}

	m.Users.lastUpdated.Store(time.Now().Unix())

	return statusStr
}

func (m *Client) UpdateUsers(ctx context.Context) error {
	const batchSize = mattermostPerPageMax

	idx := 0
	retryCount := 0

	for {
		if m.IsAborted(ctx) {
			return errors.New("login aborted")
		}

		query := "/users?page=" + strconv.Itoa(idx) + "&per_page=" + strconv.Itoa(batchSize)
		m.apiLogger.Debugf("UpdateUsers: DoAPIGet: query %s #%d", query, retryCount)

		resp, err := m.Client.DoAPIGet(ctx, query, "")
		if err != nil {
			var mResp *model.Response
			if resp != nil {
				mResp = model.BuildResponse(resp)
				if resp.Body != nil {
					resp.Body.Close()
				}
			}

			shouldRetry, hErr := m.HandleRetry(ctx, "GetUsers", err, retryCount, 10, mResp)
			if hErr == nil && shouldRetry {
				retryCount++
				continue
			}

			m.logger.Errorf("UpdateUsers failed at batch %d: %v", idx, m.redactErr(err))

			return err
		}

		retryCount = 0

		count, jsonErr := m.updateUsersFromJSON(resp.Body, nil)
		resp.Body.Close()

		if jsonErr != nil {
			return jsonErr
		}

		m.Users.lastUpdated.Store(time.Now().Unix())

		if count < batchSize {
			break
		}

		idx++
	}

	return nil
}

// userUpdateBatchSize bounds how many decoded users updateUsersFromJSON applies
// per UsersCache write-lock acquisition while keeping JSON/network I/O lock-free.
const userUpdateBatchSize = 64

// updateUsersFromJSON caches the users in the JSON array r as they are decoded, instead of decoding the whole page
// into a slice first, and returns the number of users in the array. fn, if not nil, is called with every cached user.
func (m *Client) updateUsersFromJSON(r io.Reader, fn func(*model.User)) (int, error) {
	batch := make([]userSummaryJSON, 0, userUpdateBatchSize)

	var out []*model.User
	if fn != nil {
		out = make([]*model.User, 0, userUpdateBatchSize)
	}

	flush := func() {
		if len(batch) == 0 {
			return
		}

		m.Users.mu.Lock()
		for i := range batch {
			batch[i].UserSummary.Timezone = m.Users.timezoneFromJSON(batch[i].Timezone)

			cachedUser := m.UpdateUserSummary(&batch[i].UserSummary, true)
			if fn != nil {
				out = append(out, cachedUser)
			}
		}
		m.Users.mu.Unlock()

		clear(batch)
		batch = batch[:0]

		if fn != nil {
			for _, cachedUser := range out {
				fn(cachedUser)
			}

			clear(out)
			out = out[:0]
		}
	}

	count, err := decodeJSONArray(r, func(u *userSummaryJSON) {
		batch = append(batch, *u)
		if len(batch) >= userUpdateBatchSize {
			flush()
		}
	})

	flush()

	return count, err
}

func (m *Client) UpdateUserNick(ctx context.Context, nick string) error {
	m.RLock()

	if m.User == nil {
		m.RUnlock()

		return fmt.Errorf("current user profile is not loaded")
	}

	userClone := *m.User
	m.RUnlock()

	userClone.Nickname = nick

	retryCount := 0

	for {
		if m.apiDebugEnabled() {
			m.apiLogger.Debugf("UpdateUserNick: nick: %s #%d", m.redactUser(nick), retryCount)
		}

		updatedUser, resp, err := m.Client.UpdateUser(ctx, &userClone)
		if err == nil {
			m.Lock()
			m.User = updatedUser
			m.Unlock()
			m.UpdateUser(updatedUser)

			return nil
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "UpdateUser", err, retryCount, 10, resp)
		if hErr == nil && shouldRetry {
			retryCount++

			continue
		}

		m.logger.Errorf("UpdateUserNick failed for %s: %v", m.redactUser(nick), m.redactErr(err))

		return err
	}
}

func (m *Client) UsernamesInChannel(ctx context.Context, channelID string) []string {
	const batchSize = mattermostPerPageMax

	result := make([]string, 0, batchSize)
	channelName := m.GetCachedChannelName(channelID)

	idx := 0

	retryCount := 0

	for {
		if m.apiDebugEnabled() {
			m.apiLogger.Debugf("UsernamesInChannel: GetChannelMembers: Channel: %s (%s), Page: %d, PerPage: %d #%d", m.redactChannelName(channelID, channelName), channelID, idx, batchSize, retryCount)
		}

		res, resp, err := m.Client.GetChannelMembers(ctx, channelID, idx, batchSize, "")
		if err != nil {
			shouldRetry, hErr := m.HandleRetry(ctx, "UsernamesInChannel", err, retryCount, 10, resp)
			if hErr == nil && shouldRetry {
				retryCount++
				continue
			}

			m.logger.Errorf("UsernamesInChannel %s (%s) failed: %s", m.redactChannelName(channelID, channelName), channelID, m.redactErr(err))

			return result
		}

		retryCount = 0

		for _, member := range res {
			user := m.GetUser(ctx, member.UserId)
			if user == nil {
				continue
			}

			if user.Nickname != "" {
				result = append(result, user.Nickname)
			} else {
				result = append(result, user.Username)
			}
		}

		if len(res) < batchSize {
			break
		}

		idx++
	}

	return result
}

func (m *Client) UpdateStatus(ctx context.Context, userID string, status string) error {
	userName := m.GetCachedUserName(userID)
	retryCount := 0

	for {
		if m.apiDebugEnabled() {
			m.apiLogger.Debugf("UpdateStatus: User: %s (%s), Status: %s #%d", m.redactUser(userName), userID, status, retryCount)
		}

		_, resp, err := m.Client.UpdateUserStatus(ctx, userID, &model.Status{
			UserId: userID,
			Status: status,
		})
		if err == nil {
			m.SetUserStatus(userID, status, false)

			// PUT /users/{id}/status does not call UpdateLastActivityAtIfNeeded on the
			// server, leaving webConn.lastUserActivityAt stale when returning online.
			if status == model.StatusOnline && userID != "" && userID == m.currentUserID() {
				if client := m.Client; client != nil {
					_, _, _ = client.GetMe(ctx, "")
				}
			}

			return nil
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "UpdateUserStatus", err, retryCount, 10, resp)
		if hErr == nil && shouldRetry {
			retryCount++

			continue
		}

		m.logger.Errorf("UpdateStatus failed for %s (%s): %v", m.redactUser(userName), userID, m.redactErr(err))

		return err
	}
}

func (m *Client) UpdateTeamUsersCacheRemove(teamID, userID string) {
	m.Users.mu.Lock()
	defer m.Users.mu.Unlock()

	if userMap, exists := m.Users.teams[teamID]; exists {
		delete(userMap, userID)
	}
}

func (m *Client) UpdateUser(user *model.User, batchLock ...bool) *model.User {
	if user == nil || user.Id == "" {
		return nil
	}

	hasBatchLock := len(batchLock) > 0 && batchLock[0]
	if !hasBatchLock {
		m.Users.mu.Lock()
		defer m.Users.mu.Unlock()

		m.Users.lastUpdated.Store(time.Now().Unix())
	}

	return m.updateUserLocked(
		user.Id,
		user.UpdateAt,
		user.DeleteAt,
		user.Username,
		user.Email,
		user.FirstName,
		user.LastName,
		user.Nickname,
		user.Position,
		user.Roles,
		user.Props,
		user.Timezone,
		user.IsBot,
		user.LastActivityAt,
	)
}

func (m *Client) UpdateUserSummary(u *UserSummary, batchLock ...bool) *model.User {
	if u == nil || u.Id == "" {
		return nil
	}

	hasBatchLock := len(batchLock) > 0 && batchLock[0]
	if !hasBatchLock {
		m.Users.mu.Lock()
		defer m.Users.mu.Unlock()

		m.Users.lastUpdated.Store(time.Now().Unix())
	}

	return m.updateUserLocked(
		u.Id,
		u.UpdateAt,
		u.DeleteAt,
		u.Username,
		u.Email,
		u.FirstName,
		u.LastName,
		u.Nickname,
		u.Position,
		u.Roles,
		u.Props,
		u.Timezone,
		u.IsBot,
		u.LastActivityAt,
	)
}

// maxSharedTimezones bounds the number of different timezones timezoneFromJSON keeps track of.
const maxSharedTimezones = 1024

// userSummaryJSON is a UserSummary as it is decoded from an API response, except for the timezone, which is kept as the
// JSON it came in. See timezoneFromJSON.
type userSummaryJSON struct {
	UserSummary

	Timezone json.RawMessage `json:"timezone"`
}

// timezoneFromJSON returns the timezone settings in the JSON of a user. Almost all the users of a team have one of a
// handful of timezones, usually the default, yet decoding the settings of a user into a map takes a few hundred bytes
// that every user would hold on to. Users with the same JSON are given the same map instead, and the map is only built
// for the first of them. As the maps are shared, the timezone of a cached user must never be modified, only replaced.
//
// The settings of a user that are not valid are ignored.
//
// The users cache has to be locked.
func (c *UsersCache) timezoneFromJSON(raw json.RawMessage) map[string]string {
	if len(raw) == 0 {
		return nil
	}

	if tz, ok := c.timezones[string(raw)]; ok {
		return tz
	}

	var tz map[string]string

	err := json.Unmarshal(raw, &tz)
	if err != nil {
		return nil
	}

	if len(c.timezones) < maxSharedTimezones {
		if c.timezones == nil {
			c.timezones = make(map[string]map[string]string)
		}

		c.timezones[string(raw)] = tz
	}

	return tz
}

// userIDKey returns the cached copy of the ID of the user, if the user is cached. Using it as the key for the maps
// of per user data makes them share a single copy of every ID, instead of each keeping alive whichever string it was last updated with.
//
// The users cache has to be locked.
func (c *UsersCache) userIDKey(userID string) string {
	if u, ok := c.users[userID]; ok {
		return u.Id
	}

	return userID
}

//nolint:funlen
func (m *Client) updateUserLocked(id string, updateAt int64, deleteAt int64, username, email, firstName, lastName, nickname, position, roles string, props map[string]string, timezone map[string]string, isBot bool, lastActivityAt ...int64) *model.User {
	switch roles {
	case "system_user":
		roles = "system_user"
	case "system_admin system_user":
		roles = "system_admin system_user"
	}

	var rawActivity int64
	if len(lastActivityAt) > 0 {
		rawActivity = lastActivityAt[0]
	}

	cachedUser, exists := m.Users.users[id]
	if !exists { //nolint:nestif
		cachedUser = &model.User{
			Id:             id,
			UpdateAt:       max(0, updateAt),
			DeleteAt:       max(0, deleteAt),
			Username:       username,
			Email:          email,
			FirstName:      firstName,
			LastName:       lastName,
			Nickname:       nickname,
			Position:       position,
			Roles:          roles,
			Props:          props,
			Timezone:       timezone,
			IsBot:          isBot,
			LastActivityAt: max(0, rawActivity),
		}
		m.Users.users[id] = cachedUser

		if rawActivity > 0 {
			actSec := rawActivity / 1000

			if m.Users.lastUserActivity == nil {
				m.Users.lastUserActivity = make(map[string]int64, 1000)
			}

			if actSec > m.Users.lastUserActivity[id] {
				m.logActivityChange(id, m.Users.lastUserActivity[id], actSec, "user load (new user)")
				m.Users.lastUserActivity[id] = actSec
			}
		}

		return cachedUser
	}

	if rawActivity > 0 {
		actSec := rawActivity / 1000

		if m.Users.lastUserActivity == nil {
			m.Users.lastUserActivity = make(map[string]int64, 1000)
		}

		if actSec > m.Users.lastUserActivity[id] {
			m.logActivityChange(id, m.Users.lastUserActivity[id], actSec, "user load (cached user)")
			m.Users.lastUserActivity[id] = actSec
		}
	}

	if updateAt > 0 && cachedUser.UpdateAt > 0 && updateAt < cachedUser.UpdateAt {
		return cachedUser
	}

	if !userNeedsUpdate(cachedUser, updateAt, deleteAt, username, email, firstName, lastName, nickname, position, roles, props, timezone, isBot, rawActivity) {
		return cachedUser
	}

	updated := *cachedUser
	applyUserFieldUpdates(&updated, updateAt, deleteAt, username, email, firstName, lastName, nickname, position, roles, props, timezone, isBot, rawActivity)

	m.Users.users[id] = &updated

	return &updated
}

func userStringsChanged(cached *model.User, username, email, firstName, lastName, nickname, position, roles string) bool {
	return cached.Username != username ||
		cached.Email != email ||
		cached.FirstName != firstName ||
		cached.LastName != lastName ||
		cached.Nickname != nickname ||
		cached.Position != position ||
		cached.Roles != roles
}

func userNeedsUpdate(cached *model.User, updateAt, deleteAt int64, username, email, firstName, lastName, nickname, position, roles string, props, timezone map[string]string, isBot bool, rawActivity int64) bool {
	if isBot != cached.IsBot ||
		rawActivity > cached.LastActivityAt ||
		(updateAt > 0 && cached.UpdateAt != updateAt) ||
		(deleteAt >= 0 && cached.DeleteAt != deleteAt) ||
		userStringsChanged(cached, username, email, firstName, lastName, nickname, position, roles) {
		return true
	}

	if timezone != nil && !maps.Equal(cached.Timezone, timezone) {
		return true
	}

	if props != nil && !maps.Equal(cached.Props, props) {
		return true
	}

	return false
}

func applyUserFieldUpdates(updated *model.User, updateAt, deleteAt int64, username, email, firstName, lastName, nickname, position, roles string, props, timezone map[string]string, isBot bool, rawActivity int64) {
	updated.IsBot = isBot

	if rawActivity > updated.LastActivityAt {
		updated.LastActivityAt = rawActivity
	}

	if updateAt > 0 {
		updated.UpdateAt = updateAt
	}

	if deleteAt >= 0 {
		updated.DeleteAt = deleteAt
	}

	updated.Username = username
	updated.Email = email
	updated.FirstName = firstName
	updated.LastName = lastName
	updated.Nickname = nickname
	updated.Position = position
	updated.Roles = roles

	if timezone != nil {
		updated.Timezone = timezone
	}

	if props != nil {
		updated.Props = props
	}
}

// WsGetStatuses requests all user statuses over the WebSocket.
func (m *Client) WsGetStatuses() {
	ws, sem, connected := m.wsSendSnapshot()
	if ws == nil || !connected {
		return
	}

	sendCtx, cancel := m.wsSendContext()
	defer cancel()

	_ = m.wsSend(sendCtx, ws, sem, func() { ws.GetStatuses() })
}

// WsGetStatusesByIds requests statuses for specific user IDs in batches over the WebSocket.
func (m *Client) WsGetStatusesByIds(userIDs []string) {
	_ = m.wsGetStatusesByIds(m.sessionContext(), nil, userIDs)
}

func (m *Client) wsGetStatusesByIds(ctx context.Context, target *model.WebSocketClient, userIDs []string) error {
	if len(userIDs) == 0 {
		return nil
	}

	var (
		ws        *model.WebSocketClient
		sem       chan struct{}
		connected bool
	)

	if target != nil {
		ws = target
		sem, connected = m.wsSendSnapshotFor(target)
	} else {
		ws, sem, connected = m.wsSendSnapshot()
	}

	if ws == nil || !connected {
		return errors.New("websocket not connected")
	}

	m.logger.Debugf("WsGetStatusesByIds: requesting statuses for %d users", len(userIDs))

	// Mattermost SocketMaxMessageSizeKb   = 8 * 1024 // 8KB
	// 250 user IDs * 29 bytes = ~7.3 KBytes + JSON framing = ~7.5 KBytes
	const batchSize = 250

	for i := 0; i < len(userIDs); i += batchSize {
		if target != nil && !m.isCurrentWs(target) {
			return errors.New("websocket superseded")
		}

		end := min(i+batchSize, len(userIDs))
		batch := userIDs[i:end]

		m.logger.Tracef("WsGetStatusesByIds: batch %d-%d of %d: %v", i+1, end, len(userIDs), batch)

		sendCtx, cancel := context.WithTimeout(ctx, wsSendTimeout)
		err := m.wsSend(sendCtx, ws, sem, func() { ws.GetStatusesByIds(batch) })

		cancel()

		if err != nil {
			if m.debugEnabled() {
				m.logger.Debugf("WsGetStatusesByIds: send failed: %v", m.redactErr(err))
			}

			return err
		}
	}

	return nil
}

func (m *Client) wsUpdateActiveStatus(ctx context.Context, active, manual bool) error {
	ws, sem, connected := m.wsSendSnapshot()
	if ws == nil || !connected {
		return errors.New("websocket not connected")
	}

	data := map[string]any{
		"user_is_active": active,
		"manual":         manual,
	}

	m.logger.Tracef("WsUpdateActiveStatus: user_is_active=%t manual=%t", active, manual)

	return m.wsSend(ctx, ws, sem, func() { ws.SendMessage("user_update_active_status", data) })
}

// WsUpdateActiveStatus sends Mattermost's user_update_active_status WebSocket
// action. With manual=false, Mattermost refreshes status.LastActivityAt and
// restores online from automatic away while preserving manually set statuses
// (away, dnd, offline, ooo).
func (m *Client) WsUpdateActiveStatus(active, manual bool) error {
	sendCtx, cancel := m.wsSendContext()
	defer cancel()

	return m.wsUpdateActiveStatus(sendCtx, active, manual)
}

// RefreshActivity refreshes Mattermost presence without overriding manually set
// statuses (away, dnd, offline, ooo) and without marking any channel as read.
//
// Mattermost tracks status.LastActivityAt and per-WebSocket lastUserActivityAt
// separately: WsUpdateActiveStatus(true, false) refreshes status.LastActivityAt
// across the cluster while respecting status.Manual, and GET /api/v4/users/me
// (without an ETag) invokes UpdateLastActivityAtIfNeeded so another client
// disconnecting on the same hub does not rewind status to away.
func (m *Client) RefreshActivity(ctx context.Context) error {
	wsCtx, cancel := context.WithTimeout(ctx, wsSendTimeout)
	err := m.wsUpdateActiveStatus(wsCtx, true, false)

	cancel()

	if err != nil {
		return err
	}

	client := m.Client
	if client == nil {
		return nil
	}

	retryCount := 0

	for {
		_, resp, err := client.GetMe(ctx, "")
		if err == nil {
			return nil
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "GetMe", err, retryCount, 2, resp)
		if hErr == nil && shouldRetry {
			retryCount++

			continue
		}

		if m.debugEnabled() {
			m.logger.Debugf("RefreshActivity: GetMe failed: %v", m.redactErr(err))
		}

		return err
	}
}
