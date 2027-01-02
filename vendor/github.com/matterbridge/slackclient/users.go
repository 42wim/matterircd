package slackclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/slack-go/slack"
)

const (
	presenceActive     = "active"
	presenceAway       = "away"
	userListPageLimit  = 200
	edgeUsersBatchSize = 100
	edgeUsersTimeout   = 15 * time.Second
	edgeAPIUsersPrefix = "https://edgeapi.slack.com/cache/"
)

var errNoPresence = errors.New("slackclient: presence unavailable")

type userInitRun struct {
	done      chan struct{}
	completed atomic.Bool
}

// InitUsers paginates users.list into the client cache synchronously.
func (c *Client) InitUsers() {
	c.InitUsersContext(context.Background())
}

// InitUsersContext paginates users.list into the client cache page-by-page,
// deduplicating concurrent callers and respecting context cancellation.
func (c *Client) InitUsersContext(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}

		sc := c.apiClient()
		if sc == nil {
			return
		}

		c.initUsersMu.Lock()
		if inFlight := c.initUsersRun; inFlight != nil {
			c.initUsersMu.Unlock()

			select {
			case <-inFlight.done:
			case <-ctx.Done():
				return
			}

			if inFlight.completed.Load() {
				return
			}

			// The prior run was canceled (e.g. replaced by a newer StartUserPrefetch);
			// retry claiming initUsersRun so users.list completes instead of leaving
			// usersLoaded false.
			continue
		}

		run := &userInitRun{done: make(chan struct{})}
		c.initUsersRun = run
		c.initUsersMu.Unlock()

		c.executeInitUsers(ctx, sc, run)

		return
	}
}

func (c *Client) executeInitUsers(ctx context.Context, sc *slack.Client, run *userInitRun) {
	defer func() {
		c.initUsersMu.Lock()
		c.initUsersRun = nil
		c.initUsersMu.Unlock()

		close(run.done)
	}()

	loaded := c.paginateUsers(ctx, sc)

	if ctx.Err() == nil && c.apiClient() == sc {
		c.usersLoaded.Store(true)
		run.completed.Store(true)
		c.logger.Infof("found %d users%s", loaded, c.teamLogSuffix())
	}
}

func (c *Client) paginateUsers(ctx context.Context, sc *slack.Client) int {
	p := sc.GetUsersPaginated(slack.GetUsersOptionLimit(userListPageLimit))
	loaded := 0
	rateRetries := 0

	for range maxPaginationPages {
		if ctx.Err() != nil {
			return loaded
		}

		prevCursor := p.Cursor

		nextPage, err := p.Next(ctx)
		if err == nil {
			rateRetries = 0
			p = nextPage

			if !c.upsertUsersFor(sc, p.Users) {
				return loaded
			}

			loaded += len(p.Users)

			if prevCursor != "" && p.Cursor == prevCursor {
				return loaded
			}

			continue
		}

		if p.Done(err) {
			return loaded
		}

		if rlErr, ok := errors.AsType[*slack.RateLimitedError](err); ok && rateRetries < maxRateLimitRetries {
			rateRetries++

			if !sleepContext(ctx, max(rlErr.RetryAfter, minRateLimitRetryWait)) {
				return loaded
			}

			continue
		}

		if ctx.Err() == nil {
			c.logger.Warnf("users.list stopped after %d user(s): %s", loaded, c.redactErr(err))
		}

		return loaded
	}

	return loaded
}

// StartUserPrefetch starts paginated users.list prefetching in the background,
// waiting up to waitBudget before returning so small workspaces finish inline
// while large workspaces do not stall login. onDone is called when prefetching
// completes (unless canceled).
func (c *Client) StartUserPrefetch(ctx context.Context, waitBudget time.Duration, onDone func()) {
	prefetchCtx, cancel := context.WithCancel(ctx)

	c.initUsersMu.Lock()
	prev := c.initUsersCancel
	c.initUsersCancel = cancel
	c.initUsersMu.Unlock()

	if prev != nil {
		prev()
	}

	finished := make(chan struct{})

	go func() {
		defer close(finished)
		defer cancel()

		c.InitUsersContext(prefetchCtx)

		if prefetchCtx.Err() == nil && onDone != nil {
			onDone()
		}
	}()

	if waitBudget <= 0 {
		return
	}

	timer := time.NewTimer(waitBudget)
	defer timer.Stop()

	select {
	case <-finished:
	case <-timer.C:
	case <-ctx.Done():
	}
}

func (c *Client) resetUserPrefetch() {
	c.usersLoaded.Store(false)
	c.cancelUserPrefetch()
}

func (c *Client) cancelUserPrefetch() {
	c.initUsersMu.Lock()
	cancel := c.initUsersCancel
	c.initUsersCancel = nil
	c.initUsersMu.Unlock()

	if cancel != nil {
		cancel()
	}
}

func (c *Client) isUserPrefetchRunning() bool {
	c.initUsersMu.Lock()
	running := c.initUsersRun != nil
	c.initUsersMu.Unlock()

	return running
}

func (c *Client) upsertUsers(users []slack.User) {
	c.upsertUsersFor(nil, users)
}

func (c *Client) upsertUsersFor(sc *slack.Client, users []slack.User) bool {
	if len(users) == 0 {
		return sc == nil || c.apiClient() == sc
	}

	c.Lock()
	defer c.Unlock()

	if sc != nil && c.sc != sc {
		return false
	}

	for _, mmuser := range users {
		if mmuser.ID == "" {
			continue
		}

		c.users[mmuser.ID] = mmuser

		if mmuser.Presence != "" {
			if _, exists := c.presences[mmuser.ID]; !exists {
				c.presences[mmuser.ID] = presenceEntry{
					presence: slack.UserPresence{
						Presence: mmuser.Presence,
						Online:   mmuser.Presence == presenceActive,
					},
				}
			}
		}
	}

	return true
}

func (c *Client) isCookieSession() bool {
	c.RLock()
	hc := c.httpClient
	token := c.token
	c.RUnlock()

	return hc != nil && hc.cookie != "" && strings.HasPrefix(token, "xoxc-")
}

func (c *Client) teamID() string {
	c.RLock()
	info := c.info
	c.RUnlock()

	if info == nil || info.Team == nil {
		return ""
	}

	return info.Team.ID
}

// fetchEdgeUsersInfo resolves a batch of user IDs via Slack's edgeapi cache
// endpoint for xoxc- cookie sessions, upserting any returned users into c.users.
func (c *Client) fetchEdgeUsersInfo(ctx context.Context, userIDs []string) {
	c.RLock()
	hc := c.httpClient
	token := c.token
	c.RUnlock()

	teamID := c.teamID()
	if hc == nil || hc.cookie == "" || !strings.HasPrefix(token, "xoxc-") || teamID == "" || len(userIDs) == 0 {
		return
	}

	endpoint := edgeAPIUsersPrefix + teamID + "/users/info"

	for start := 0; start < len(userIDs); start += edgeUsersBatchSize {
		if ctx.Err() != nil {
			return
		}

		end := min(start+edgeUsersBatchSize, len(userIDs))
		if !c.fetchEdgeUsersBatch(ctx, hc, endpoint, token, userIDs[start:end]) {
			return
		}
	}
}

func buildEdgeUsersPayload(token string, batch []string) ([]byte, bool) {
	updatedIDs := make(map[string]int64, len(batch))
	for _, uid := range batch {
		if uid != "" {
			updatedIDs[uid] = 0
		}
	}

	if len(updatedIDs) == 0 {
		return nil, false
	}

	payload := struct {
		Token            string           `json:"token"`
		CheckInteraction bool             `json:"check_interaction"`
		UpdatedIDs       map[string]int64 `json:"updated_ids"`
	}{
		Token:            token,
		CheckInteraction: true,
		UpdatedIDs:       updatedIDs,
	}

	reqBody, err := json.Marshal(payload)
	if err != nil {
		return nil, false
	}

	return reqBody, true
}

func (c *Client) fetchEdgeUsersBatch(ctx context.Context, hc *httpClient, endpoint, token string, batch []string) bool {
	reqBody, ok := buildEdgeUsersPayload(token, batch)
	if !ok {
		return true
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return false
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := hc.Do(req)
	if err != nil {
		if c.debugEnabled() {
			c.logger.Debugf("edgeapi users/info: %s", c.redactErr(err))
		}

		return false
	}

	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return false
	}

	if resp.StatusCode != http.StatusOK {
		c.logger.Debugf("edgeapi users/info: HTTP %d", resp.StatusCode)

		return false
	}

	var parsed struct {
		Results []slack.User `json:"results"`
	}

	err = json.Unmarshal(body, &parsed)
	if err != nil {
		if c.debugEnabled() {
			c.logger.Debugf("edgeapi users/info decode: %s", c.redactErr(err))
		}

		return false
	}

	c.upsertUsers(parsed.Results)

	return true
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}

	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (c *Client) GetUsers() []slack.User {
	c.RLock()
	defer c.RUnlock()

	selfID := ""
	if c.info != nil && c.info.User != nil {
		selfID = c.info.User.ID
	}

	users := make([]slack.User, 0, len(c.users))
	for _, user := range c.users {
		if selfID != "" && user.ID == selfID {
			continue
		}

		users = append(users, user)
	}

	return users
}

func (c *Client) GetUser(userID string) *slack.User {
	return c.GetUserContext(context.Background(), userID)
}

func (c *Client) GetUserContext(ctx context.Context, userID string) *slack.User {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil
	}

	c.RLock()

	if user, ok := c.users[userID]; ok {
		c.RUnlock()

		return &user
	}

	c.RUnlock()

	sc := c.apiClient()
	if sc == nil {
		return nil
	}

	c.logger.Debugf("user %s not in cache, asking slack", userID)

	user, err := sc.GetUserInfoContext(ctx, userID)
	if err != nil {
		return nil
	}

	c.Lock()
	c.users[user.ID] = *user
	c.Unlock()

	return user
}

func (c *Client) GetUserInfo(userID string) (*slack.User, error) {
	return c.GetUserInfoContext(context.Background(), userID)
}

func (c *Client) GetUserInfoContext(ctx context.Context, userID string) (*slack.User, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, errors.New("slackclient: empty user ID")
	}

	sc := c.apiClient()
	if sc == nil {
		return nil, errNotConnected
	}

	return sc.GetUserInfoContext(ctx, userID)
}

// GetCachedMe returns the authenticated user from local cache (or RTM info
// fallback) without performing any network requests.
func (c *Client) GetCachedMe() *slack.User {
	info := c.rtmInfo()
	if info == nil || info.User == nil || info.User.ID == "" {
		return nil
	}

	myID := info.User.ID

	c.RLock()
	u, ok := c.users[myID]
	c.RUnlock()

	if ok {
		return &u
	}

	return &slack.User{
		ID:   myID,
		Name: info.User.Name,
	}
}

func (c *Client) GetMe() *slack.User {
	return c.GetMeContext(context.Background())
}

func (c *Client) GetMeContext(ctx context.Context) *slack.User {
	info := c.rtmInfo()
	if info == nil || info.User == nil {
		return nil
	}

	myID := info.User.ID

	c.RLock()
	u, ok := c.users[myID]
	c.RUnlock()

	if ok {
		return &u
	}

	sc := c.apiClient()
	if sc == nil {
		return nil
	}

	me, err := sc.GetUserInfoContext(ctx, myID)
	if err != nil || me == nil {
		return nil
	}

	c.Lock()
	c.users[myID] = *me
	c.Unlock()

	return me
}

func (c *Client) GetUserFromMessage(rmsg *slack.MessageEvent) (*slack.User, error) {
	return c.GetUserFromMessageContext(context.Background(), rmsg)
}

func (c *Client) GetUserFromMessageContext(ctx context.Context, rmsg *slack.MessageEvent) (*slack.User, error) {
	if rmsg == nil {
		return nil, errors.New("slackclient: nil message event")
	}

	effective := &rmsg.Msg
	if rmsg.SubType == "message_changed" && rmsg.SubMessage != nil {
		effective = rmsg.SubMessage
	}

	usr := effective.User
	if rmsg.SubType == "message_deleted" {
		usr = "USLACKBOT"
	}

	if effective.SubType == "bot_message" || (usr == "" && (effective.BotID != "" || effective.Username != "" || effective.BotProfile != nil)) {
		return c.botUserFromMsgContext(ctx, effective), nil
	}

	sc := c.apiClient()
	if sc == nil {
		return nil, errNotConnected
	}

	return sc.GetUserInfoContext(ctx, usr)
}

func (c *Client) botUserFromMsgContext(ctx context.Context, msg *slack.Msg) *slack.User {
	teamID := c.TeamID()

	botID := msg.BotID
	if botID == "" && msg.BotProfile != nil {
		botID = msg.BotProfile.ID
	}

	name := msg.Username
	if name == "" && msg.BotProfile != nil {
		name = msg.BotProfile.Name
	}

	if name == "" && botID != "" {
		if sc := c.apiClient(); sc != nil {
			bot, err := sc.GetBotInfoContext(ctx, slack.GetBotInfoParameters{Bot: botID})
			if err == nil && bot != nil && bot.Name != "" {
				name = bot.Name
			}
		}
	}

	if name == "" {
		name = "bot" //nolint:goconst
	}

	return &slack.User{
		ID:     botID,
		TeamID: teamID,
		IsBot:  true,
		Profile: slack.UserProfile{
			FirstName:   "bot",
			LastName:    "bot",
			RealName:    "bot",
			DisplayName: name,
		},
		Name: name,
	}
}

// GetCachedUser returns a copy of the cached Slack user for id without
// triggering network requests, or nil if not cached.
func (c *Client) GetCachedUser(id string) *slack.User {
	if id == "" {
		return nil
	}

	c.RLock()
	defer c.RUnlock()

	u, ok := c.users[id]
	if !ok {
		return nil
	}

	cp := u

	return &cp
}

func (c *Client) UserName(id string) string {
	if id == "" {
		return ""
	}

	c.RLock()
	defer c.RUnlock()

	if us, ok := c.users[id]; ok {
		if us.Profile.DisplayName != "" {
			return us.Profile.DisplayName
		}

		return us.Name
	}

	if c.info != nil && c.info.User != nil && id == c.info.User.ID {
		return c.info.User.Name
	}

	return ""
}

func (c *Client) SetStatus(status string) error {
	return c.SetStatusContext(context.Background(), status)
}

func (c *Client) SetStatusContext(ctx context.Context, status string) error {
	sc := c.apiClient()
	if sc == nil {
		return errNotConnected
	}

	switch status {
	case "online":
		return sc.SetUserPresenceContext(ctx, "auto")
	case presenceAway:
		return sc.SetUserPresenceContext(ctx, presenceAway)
	}

	return nil
}

func (c *Client) UserID() string {
	info := c.rtmInfo()
	if info == nil || info.User == nil {
		return ""
	}

	return info.User.ID
}

func (c *Client) CurrentUserName() string {
	info := c.rtmInfo()
	if info == nil || info.User == nil {
		return ""
	}

	return info.User.Name
}

func (c *Client) TeamID() string {
	info := c.rtmInfo()
	if info == nil || info.Team == nil {
		return ""
	}

	return info.Team.ID
}

func (c *Client) TeamName() string {
	info := c.rtmInfo()
	if info == nil || info.Team == nil {
		return ""
	}

	return info.Team.Name
}

func (c *Client) TeamDomain() string {
	info := c.rtmInfo()
	if info == nil || info.Team == nil {
		return ""
	}

	return info.Team.Domain
}

func (c *Client) SearchUsers(query string) []slack.User {
	return c.SearchUsersContext(context.Background(), query)
}

func (c *Client) SearchUsersContext(ctx context.Context, query string) []slack.User {
	c.RLock()
	empty := len(c.users) == 0
	c.RUnlock()

	if empty && !c.usersLoaded.Load() && !c.isUserPrefetchRunning() {
		c.InitUsersContext(ctx)
	}

	q := strings.ToLower(strings.TrimSpace(query))

	c.RLock()
	defer c.RUnlock()

	var matches []slack.User

	for _, u := range c.users {
		if q == "" ||
			strings.Contains(strings.ToLower(u.Name), q) ||
			strings.Contains(strings.ToLower(u.RealName), q) ||
			strings.Contains(strings.ToLower(u.Profile.RealName), q) ||
			strings.Contains(strings.ToLower(u.Profile.DisplayName), q) ||
			strings.Contains(strings.ToLower(u.Profile.Email), q) {
			matches = append(matches, u)
		}
	}

	return matches
}

func (c *Client) GetUserCount() int {
	c.RLock()
	defer c.RUnlock()

	return len(c.users)
}

func matchesSlackUsername(u slack.User, username string) bool {
	dotSanitize := func(s string) string {
		return strings.Join(strings.Fields(s), ".")
	}

	return strings.EqualFold(u.Name, username) ||
		strings.EqualFold(u.Profile.DisplayName, username) ||
		strings.EqualFold(u.RealName, username) ||
		strings.EqualFold(u.Profile.RealName, username) ||
		strings.EqualFold(dotSanitize(u.Profile.DisplayName), username) ||
		strings.EqualFold(dotSanitize(u.RealName), username) ||
		strings.EqualFold(dotSanitize(u.Profile.RealName), username)
}

// GetCachedUserByUsername resolves a user by username/displayname from local
// cache without triggering InitUsersContext or any network requests.
func (c *Client) GetCachedUserByUsername(username string) *slack.User {
	if username == "" {
		return nil
	}

	c.RLock()
	defer c.RUnlock()

	for _, u := range c.users {
		if matchesSlackUsername(u, username) {
			user := u

			return &user
		}
	}

	return nil
}

func (c *Client) GetUserByUsername(username string) *slack.User {
	return c.GetUserByUsernameContext(context.Background(), username)
}

func (c *Client) GetUserByUsernameContext(ctx context.Context, username string) *slack.User {
	if username == "" {
		return nil
	}

	c.RLock()
	empty := len(c.users) == 0
	c.RUnlock()

	if empty && c.apiClient() != nil && !c.usersLoaded.Load() && !c.isUserPrefetchRunning() {
		c.InitUsersContext(ctx)
	}

	c.RLock()
	defer c.RUnlock()

	for _, u := range c.users {
		if matchesSlackUsername(u, username) {
			user := u
			return &user
		}
	}

	return nil
}

func (c *Client) updateSelfDisplayName(name string) {
	info := c.rtmInfo()
	if info == nil || info.User == nil || info.User.ID == "" {
		return
	}

	myID := info.User.ID

	c.Lock()
	defer c.Unlock()

	u, ok := c.users[myID]
	if !ok {
		u = slack.User{
			ID:   myID,
			Name: info.User.Name,
		}
	}

	u.Profile.DisplayName = name
	u.Profile.DisplayNameNormalized = name
	c.users[myID] = u
}

func (c *Client) SetNick(ctx context.Context, name string) error {
	sc := c.apiClient()
	if sc == nil {
		return errNotConnected
	}

	err := sc.SetUserProfileContext(ctx, "", &slack.UserProfile{
		DisplayName: name,
	})
	if err != nil {
		return err
	}

	c.updateSelfDisplayName(name)

	return nil
}

const (
	presenceCacheTTL     = 30 * time.Second
	presenceStaleTTL     = 5 * time.Minute
	presenceFetchTimeout = 3 * time.Second
)

func mergeSlackUser(existing, updated slack.User) slack.User {
	if updated.Name == "" {
		updated.Name = existing.Name
	}

	if updated.RealName == "" {
		if updated.Profile.RealName != "" {
			updated.RealName = updated.Profile.RealName
		} else {
			updated.RealName = existing.RealName
		}
	}

	if updated.TeamID == "" {
		updated.TeamID = existing.TeamID
	}

	if updated.TZ == "" {
		updated.TZ = existing.TZ
		updated.TZLabel = existing.TZLabel
		updated.TZOffset = existing.TZOffset
	}

	if !updated.IsBot && existing.IsBot {
		updated.IsBot = existing.IsBot
	}

	return updated
}

func (c *Client) UpdateUser(user slack.User) {
	if user.ID == "" {
		return
	}

	c.Lock()
	if existing, ok := c.users[user.ID]; ok {
		user = mergeSlackUser(existing, user)
	}

	c.users[user.ID] = user
	c.Unlock()
}

func (c *Client) UpdatePresence(userID, presence string) {
	if userID == "" {
		return
	}

	now := time.Now().Unix()

	c.Lock()
	entry := c.presences[userID]
	prev := entry.presence.Presence
	entry.presence.Presence = presence
	entry.presence.Online = presence == presenceActive
	entry.verifiedAt = now

	if presence == presenceActive || prev == presenceActive {
		entry.presence.LastActivity = slack.JSONTime(now)
	}

	c.presences[userID] = entry
	c.Unlock()
}

func staleFilteredPresence(entry presenceEntry, now int64) *slack.UserPresence {
	p := entry.presence
	if p.Presence != presenceActive && p.LastActivity > 0 {
		if entry.verifiedAt == 0 || now-entry.verifiedAt > int64(presenceStaleTTL.Seconds()) {
			p.LastActivity = 0
		}
	}

	return &p
}

func (c *Client) reservePresenceFetch(userID string, now int64) (presenceEntry, bool, *slack.Client, bool) {
	c.Lock()
	defer c.Unlock()

	entry, ok := c.presences[userID]
	lastFetch := max(entry.fetchedAt, c.presenceFetched[userID])

	if ok && lastFetch > 0 && now-lastFetch < int64(presenceCacheTTL.Seconds()) {
		return entry, true, nil, false
	}

	if c.sc == nil {
		return entry, ok, nil, false
	}

	if c.presenceFetched == nil {
		c.presenceFetched = make(map[string]int64)
	}

	c.presenceFetched[userID] = now

	return entry, ok, c.sc, true
}

func (c *Client) storePresence(userID string, up *slack.UserPresence) {
	now := time.Now().Unix()

	c.Lock()
	if up.LastActivity == 0 {
		if existing, hasExisting := c.presences[userID]; hasExisting {
			switch {
			case up.Presence == presenceActive && existing.presence.Presence != presenceActive:
				up.LastActivity = slack.JSONTime(now)
			case up.Presence == existing.presence.Presence && existing.presence.LastActivity > 0:
				up.LastActivity = existing.presence.LastActivity
			}
		}
	}

	if c.presenceFetched == nil {
		c.presenceFetched = make(map[string]int64)
	}

	c.presences[userID] = presenceEntry{
		presence:   *up,
		fetchedAt:  now,
		verifiedAt: now,
	}
	c.presenceFetched[userID] = now
	c.Unlock()
}

func (c *Client) fallbackPresence(userID string, prev presenceEntry, hasPrev, clearCooldown bool) *slack.UserPresence {
	if !hasPrev || clearCooldown {
		c.Lock()
		delete(c.presenceFetched, userID)
		c.Unlock()
	}

	if !hasPrev {
		return nil
	}

	now := time.Now().Unix()

	c.RLock()
	latest, hasLatest := c.presences[userID]
	c.RUnlock()

	if hasLatest {
		return staleFilteredPresence(latest, now)
	}

	return staleFilteredPresence(prev, now)
}

func (c *Client) GetUserPresence(ctx context.Context, userID string) (*slack.UserPresence, error) {
	if userID == "" {
		return nil, errNoPresence
	}

	now := time.Now().Unix()

	if ctx.Err() != nil {
		c.RLock()
		entry, ok := c.presences[userID]
		c.RUnlock()

		if ok {
			return staleFilteredPresence(entry, now), nil
		}

		return nil, ctx.Err()
	}

	entry, ok, sc, shouldFetch := c.reservePresenceFetch(userID, now)
	if !shouldFetch {
		if ok {
			return staleFilteredPresence(entry, now), nil
		}

		return nil, errNoPresence
	}

	fetchCtx, cancel := context.WithTimeout(ctx, presenceFetchTimeout)
	defer cancel()

	up, err := sc.GetUserPresenceContext(fetchCtx, userID)
	if err != nil {
		if fallback := c.fallbackPresence(userID, entry, ok, ctx.Err() != nil); fallback != nil {
			return fallback, nil
		}

		return nil, err
	}

	if up != nil {
		c.storePresence(userID, up)
	} else if !ok {
		c.Lock()
		delete(c.presenceFetched, userID)
		c.Unlock()
	}

	return up, nil
}

// CustomStatus holds the raw, unexpired custom status fields for a Slack user.
type CustomStatus struct {
	Emoji     string
	Text      string
	ExpiresAt time.Time
}

// UserTimezone holds the raw timezone metadata from a Slack user profile.
type UserTimezone struct {
	TZ       string
	TZLabel  string
	TZOffset int
}

func rawCustomStatusFromUser(user slack.User, nowUnix int64) (CustomStatus, bool) {
	profile := user.Profile
	if profile.StatusExpiration > 0 && nowUnix >= int64(profile.StatusExpiration) {
		return CustomStatus{}, false
	}

	emoji := strings.TrimSpace(profile.StatusEmoji)
	text := strings.TrimSpace(profile.StatusText)

	if emoji == "" && text == "" {
		return CustomStatus{}, false
	}

	var expiresAt time.Time
	if profile.StatusExpiration > 0 {
		expiresAt = time.Unix(int64(profile.StatusExpiration), 0).UTC()
	}

	return CustomStatus{
		Emoji:     emoji,
		Text:      text,
		ExpiresAt: expiresAt,
	}, true
}

// GetUserRawCustomStatus returns the active raw custom status for userID without
// performing timezone lookups or display formatting.
func (c *Client) GetUserRawCustomStatus(userID string) (CustomStatus, bool) {
	return c.GetUserRawCustomStatusContext(context.Background(), userID)
}

// GetUserRawCustomStatusContext returns the active raw custom status for userID
// without performing timezone lookups or display formatting, honoring ctx on cache miss.
func (c *Client) GetUserRawCustomStatusContext(ctx context.Context, userID string) (CustomStatus, bool) {
	if userID == "" {
		return CustomStatus{}, false
	}

	c.RLock()
	user, ok := c.users[userID]
	c.RUnlock()

	if !ok {
		if fetched := c.GetUserContext(ctx, userID); fetched != nil {
			user = *fetched
			ok = true
		}
	}

	if !ok {
		return CustomStatus{}, false
	}

	return rawCustomStatusFromUser(user, time.Now().Unix())
}

// HasUserCustomStatus reports whether userID currently has an active cached
// custom status without triggering REST calls, timezone lookups, or formatting.
func (c *Client) HasUserCustomStatus(userID string) bool {
	if userID == "" {
		return false
	}

	c.RLock()
	user, ok := c.users[userID]
	c.RUnlock()

	if !ok {
		return false
	}

	_, active := rawCustomStatusFromUser(user, time.Now().Unix())

	return active
}

// GetUserTimezone returns the raw timezone metadata for userID.
func (c *Client) GetUserTimezone(userID string) UserTimezone {
	return c.GetUserTimezoneContext(context.Background(), userID)
}

// GetUserTimezoneContext returns the raw timezone metadata for userID, honoring ctx on cache miss.
func (c *Client) GetUserTimezoneContext(ctx context.Context, userID string) UserTimezone {
	if userID == "" {
		return UserTimezone{}
	}

	u := c.GetUserContext(ctx, userID)
	if u == nil {
		return UserTimezone{}
	}

	return UserTimezone{
		TZ:       u.TZ,
		TZLabel:  u.TZLabel,
		TZOffset: u.TZOffset,
	}
}

// GetSelfTimezone returns the raw timezone metadata for the logged-in user.
func (c *Client) GetSelfTimezone() UserTimezone {
	return c.GetSelfTimezoneContext(context.Background())
}

// GetSelfTimezoneContext returns the raw timezone metadata for the logged-in user, honoring ctx on cache miss.
func (c *Client) GetSelfTimezoneContext(ctx context.Context) UserTimezone {
	return c.GetUserTimezoneContext(ctx, c.UserID())
}

func normalizePresence(presence string) string {
	switch presence {
	case presenceActive:
		return "online"
	case presenceAway:
		return presenceAway
	default:
		return presence
	}
}

func (c *Client) GetStatuses() map[string]string {
	c.RLock()
	defer c.RUnlock()

	statuses := make(map[string]string, len(c.users))

	for id, u := range c.users {
		prefix := ""
		if entry, ok := c.presences[id]; ok {
			prefix = normalizePresence(entry.presence.Presence)
		} else if u.Presence != "" {
			prefix = normalizePresence(u.Presence)
		}

		if prefix != "" {
			statuses[id] = prefix
		}
	}

	return statuses
}
