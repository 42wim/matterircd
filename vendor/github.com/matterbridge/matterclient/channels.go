package matterclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
)

func (m *Client) CreateChannel(ctx context.Context, teamID string, channelName string, channelType model.ChannelType) (*model.Channel, error) {
	if channelType == "" {
		channelType = model.ChannelTypeOpen
	}

	m.Users.mu.RLock()

	// Check existing channelData cache first
	for _, ch := range m.Users.channelData {
		if ch.TeamId == teamID && ch.Name == channelName {
			m.Users.mu.RUnlock()
			return ch, nil
		}
	}

	m.Users.mu.RUnlock()

	// Fallback to creating the channel via REST API
	channelReq := &model.Channel{
		Name:        channelName,
		DisplayName: channelName,
		Type:        channelType,
		TeamId:      teamID,
	}

	retryCount := 0

	for {
		if m.apiDebugEnabled() {
			m.apiLogger.Debugf("CreateChannel: CreateChannel for %s #%d", m.redactTeam(channelName), retryCount)
		}

		mmchannel, resp, err := m.Client.CreateChannel(ctx, channelReq)
		if err == nil {
			// Cache it so subsequent GetChannel calls are fast
			m.Users.mu.Lock()
			m.Users.channelData[mmchannel.Id] = mmchannel
			m.Users.mu.Unlock()

			return mmchannel, nil
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "CreateChannel", err, retryCount, 10, resp)
		if hErr == nil && shouldRetry {
			retryCount++
			continue
		}

		m.logger.Errorf("CreateChannel failed for %s: %v", m.redactTeam(channelName), m.redactErr(err))

		return nil, err
	}
}

func (m *Client) CreateDirectChannel(ctx context.Context, userID1, userID2 string) (*model.Channel, error) {
	dmName := model.GetDMNameFromIds(userID1, userID2)

	m.Users.mu.RLock()

	// Check existing channelData cache first
	for _, ch := range m.Users.channelData {
		if ch.Type == model.ChannelTypeDirect && ch.Name == dmName {
			m.Users.mu.RUnlock()
			return ch, nil
		}
	}

	m.Users.mu.RUnlock()

	// Fallback to REST API
	retryCount := 0
	for {
		m.apiLogger.Debugf("CreateDirectChannel for users %s and %s (%s) #%d", userID1, userID2, dmName, retryCount)

		mmchannel, resp, err := m.Client.CreateDirectChannel(ctx, userID1, userID2)
		if err == nil {
			// Cache the DM channel so GetChannel is fast
			m.Users.mu.Lock()
			m.Users.channelData[mmchannel.Id] = mmchannel
			m.Users.mu.Unlock()

			return mmchannel, nil
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "CreateDirectChannel", err, retryCount, 10, resp)
		if hErr == nil && shouldRetry {
			retryCount++
			continue
		}

		m.logger.Errorf("CreateDirectChannel failed for %s, %s (%s): %v", userID1, userID2, dmName, m.redactErr(err))

		return nil, err
	}
}

// GetCachedChannel returns the channel from local cache without triggering a REST API lookup.
func (m *Client) GetCachedChannel(channelID string) *model.Channel {
	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	return m.Users.channelData[channelID]
}

// GetCachedChannelName returns the normalised channel name if cached, or empty string.
func (m *Client) GetCachedChannelName(channelID string) string {
	// getNormalisedName reads the users/channels caches, which are modified concurrently.
	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	if ch := m.Users.channelData[channelID]; ch != nil {
		return m.getNormalisedName(ch)
	}

	return ""
}

// GetCachedChannelID returns the channel ID for a channel name and team ID from cache.
func (m *Client) GetCachedChannelID(channelName, teamID string) string {
	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	for _, ch := range m.Users.channelData {
		if (ch.TeamId == teamID || ch.Type == model.ChannelTypeGroup) && (ch.Name == channelName || (ch.Type == model.ChannelTypeGroup && m.getNormalisedName(ch) == channelName)) {
			return ch.Id
		}
	}

	return ""
}

// GetCachedDirectChannelID returns the channel ID for a DM with the given username from cache.
func (m *Client) GetCachedDirectChannelID(username string) string {
	return m.GetCachedDirectChannelIDByNick(username, false)
}

// GetCachedDirectChannelIDByNick returns the channel ID for a DM matching name
// (by Username, or also by Nickname when preferNickname is true) from cache.
func (m *Client) GetCachedDirectChannelIDByNick(name string, preferNickname bool) string {
	myID := m.currentUserID()
	if myID == "" || name == "" {
		return ""
	}

	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	targetUser := m.findCachedUserByNickLocked(name, preferNickname)
	if targetUser == nil {
		return ""
	}

	dmName := m.GetDMChannelName(myID, targetUser.Id)
	for _, ch := range m.Users.channelData {
		if ch != nil && ch.Type == model.ChannelTypeDirect && ch.Name == dmName {
			return ch.Id
		}
	}

	return ""
}

func nickMatchRank(u *model.User, name string, preferNickname bool) int {
	if preferNickname {
		if u.Nickname == name {
			return 4
		}

		if u.Nickname != "" && strings.EqualFold(u.Nickname, name) {
			return 3
		}
	}

	if u.Username == name {
		return 2
	}

	if strings.EqualFold(u.Username, name) {
		return 1
	}

	return 0
}

func (m *Client) findCachedUserByNickLocked(name string, preferNickname bool) *model.User {
	var (
		targetUser *model.User
		bestRank   int
	)

	for _, u := range m.Users.users {
		if u == nil {
			continue
		}

		rank := nickMatchRank(u, name, preferNickname)
		if rank > bestRank {
			bestRank = rank
			targetUser = u

			if rank == 4 || (!preferNickname && rank == 2) {
				return targetUser
			}
		}
	}

	return targetUser
}

const maxChannelSummaryBytes = 16 << 20

func decodeChannelSummary(body io.Reader) (*ChannelSummary, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxChannelSummaryBytes))
	if err != nil {
		return nil, err
	}

	var summary ChannelSummary

	err = json.Unmarshal(raw, &summary)
	if err != nil {
		return nil, err
	}

	if summary.Id == "" {
		return nil, errors.New("empty channel id in response")
	}

	return &summary, nil
}

func (m *Client) GetChannel(ctx context.Context, channelID string) *model.Channel {
	m.Users.mu.RLock()
	ch, exists := m.Users.channelData[channelID]
	m.Users.mu.RUnlock()

	if exists {
		return ch
	}

	query := "/channels/" + channelID
	retryCount := 0

	for {
		m.apiLogger.Debugf("GetChannel: DoAPIGet: query %s #%d", query, retryCount)

		resp, err := m.Client.DoAPIGet(ctx, query, "")
		if err == nil {
			summary, decodeErr := decodeChannelSummary(resp.Body)
			resp.Body.Close()

			if decodeErr == nil {
				m.Users.mu.Lock()
				mmchannel := m.Users.cacheChannelLocked(summary.TeamId, summary)
				m.Users.mu.Unlock()

				return mmchannel
			}

			m.logger.Errorf("GetChannel decode failed for %s: %v", channelID, m.redactErr(decodeErr))

			return nil
		}

		var mResp *model.Response
		if resp != nil {
			mResp = model.BuildResponse(resp)
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "GetChannel", err, retryCount, 10, mResp)

		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}

		if hErr == nil && shouldRetry {
			retryCount++

			continue
		}

		m.logger.Errorf("GetChannel failed for %s: %v", channelID, m.redactErr(err))

		return nil
	}
}

// GetChannelCount returns the number of active joined channels for the current user.
func (m *Client) GetChannelCount() int {
	if m == nil || m.Users == nil {
		return 0
	}

	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	var count int

	for id, ch := range m.Users.channelData {
		if ch.DeleteAt != 0 {
			continue
		}

		if _, joined := m.Users.joinedChannels[id]; joined {
			count++
		}
	}

	return count
}

// GetChannels returns all channels we're members off
func (m *Client) GetChannels() []*model.Channel {
	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	channels := make([]*model.Channel, 0, len(m.Users.joinedChannels))
	for id := range m.Users.joinedChannels {
		if ch, exists := m.Users.channelData[id]; exists {
			channels = append(channels, ch)
		}
	}

	return channels
}

func (m *Client) GetChannelHeader(ctx context.Context, channelID string) string {
	if ch := m.GetChannel(ctx, channelID); ch != nil {
		return ch.Header
	}

	return ""
}

func (m *Client) getNormalisedName(channel *model.Channel) string {
	if channel.Type == model.ChannelTypeGroup {
		if channel.DisplayName != "" {
			res := strings.ReplaceAll(channel.DisplayName, ", ", "-")
			res = strings.ReplaceAll(res, " ", "_")

			return res
		}

		if groupName := m.getGroupChannelName(channel.Id); groupName != "" {
			return groupName
		}
	}

	return channel.Name
}

func (m *Client) GetChannelID(ctx context.Context, name string, teamID string) string {
	if teamID != "" {
		return m.getChannelIDTeam(ctx, name, teamID)
	}

	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	for _, ch := range m.Users.channelData {
		if ch.Name == name || (ch.Type == model.ChannelTypeGroup && m.getNormalisedName(ch) == name) {
			return ch.Id
		}
	}

	return ""
}

//nolint:funlen,gocognit,gocyclo
func (m *Client) getChannelIDTeam(ctx context.Context, name string, teamID string) string {
	m.Users.mu.RLock()

	for _, ch := range m.Users.channelData {
		if ch.TeamId != teamID && ch.Type != model.ChannelTypeDirect && ch.Type != model.ChannelTypeGroup {
			continue
		}

		// Check raw channel name first
		if strings.EqualFold(ch.Name, name) {
			m.Users.mu.RUnlock()

			return ch.Id
		}

		// Check normalized name only if type is group
		if ch.Type == model.ChannelTypeGroup {
			if strings.EqualFold(m.getNormalisedName(ch), name) {
				m.Users.mu.RUnlock()

				return ch.Id
			}

			// Renamed Group DM fallback: match by member usernames
			groupName := m.getGroupChannelName(ch.Id)
			if groupName != "" && strings.EqualFold(groupName, name) {
				m.Users.mu.RUnlock()

				return ch.Id
			}
		}
	}

	m.Users.mu.RUnlock()

	query := "/teams/" + teamID + "/channels/name/" + url.PathEscape(strings.ToLower(name))
	retryCount := 0

	for {
		if m.apiDebugEnabled() {
			m.apiLogger.Debugf("getChannelIDTeam: DoAPIGet: query %s #%d", redactAPIPath(m.redactLevel(), query), retryCount)
		}

		resp, err := m.Client.DoAPIGet(ctx, query, "")
		if err == nil {
			summary, decodeErr := decodeChannelSummary(resp.Body)
			resp.Body.Close()

			if decodeErr == nil {
				m.Users.mu.Lock()
				channel := m.Users.cacheChannelLocked(summary.TeamId, summary)
				m.Users.mu.Unlock()

				return channel.Id
			}

			m.logger.Errorf("getChannelIDTeam decode failed for %s: %v", m.redactTeam(name), m.redactErr(decodeErr))

			return ""
		}

		var mResp *model.Response
		if resp != nil {
			mResp = model.BuildResponse(resp)
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "getChannelIDTeam", err, retryCount, 10, mResp)

		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}

		if hErr == nil && shouldRetry {
			retryCount++
			continue
		}

		if mResp != nil && mResp.StatusCode == http.StatusNotFound {
			m.logger.Warnf("getChannelIDTeam failed for %s: %v", m.redactTeam(name), m.redactErr(err))
		} else {
			m.logger.Errorf("getChannelIDTeam failed for %s: %v", m.redactTeam(name), m.redactErr(err))
		}

		return ""
	}
}

func (m *Client) getGroupChannelName(channelID string) string {
	usersMap, ok := m.Users.channels[channelID]
	if !ok || len(usersMap) == 0 {
		return ""
	}

	nicks := make([]string, 0, len(usersMap))
	for userID := range usersMap {
		if u, exists := m.Users.users[userID]; exists && u.Username != "" {
			nicks = append(nicks, u.Username)
		}
	}

	if len(nicks) == 0 {
		return ""
	}

	sort.Strings(nicks)

	return strings.Join(nicks, "-")
}

// GetChannelNameAndTeam resolves a channel's normalised name and team ID ("G"
// for group channels, "" for direct channels) in a single cache lookup,
// triggering background name healing when the resolved name is still incomplete.
func (m *Client) GetChannelNameAndTeam(ctx context.Context, channelID string) (string, string, bool) {
	m.Users.mu.RLock()

	ch, exists := m.Users.channelData[channelID]
	if exists && ch != nil && ch.Type != model.ChannelTypeDirect {
		name, teamID, chID, unresolved := m.channelNameAndTeamLocked(ch, "")

		m.Users.mu.RUnlock()

		if unresolved {
			m.healChannelName(ctx, chID)
		}

		return name, teamID, true
	}

	m.Users.mu.RUnlock()

	if !exists || ch == nil {
		ch = m.GetChannel(ctx, channelID)
		if ch == nil {
			return "", "", false
		}
	}

	// Either a cached direct channel or a cold miss; fetch myID before
	// re-acquiring Users.mu to preserve lock order without reading ch.Type unlocked.
	myID := m.currentUserID()

	m.Users.mu.RLock()

	if cur := m.Users.channelData[channelID]; cur != nil {
		ch = cur
	}

	name, teamID, chID, unresolved := m.channelNameAndTeamLocked(ch, myID)

	m.Users.mu.RUnlock()

	if unresolved {
		m.healChannelName(ctx, chID)
	}

	return name, teamID, true
}

func (m *Client) channelNameAndTeamLocked(ch *model.Channel, myID string) (string, string, string, bool) {
	name := m.getNormalisedName(ch)
	unresolved := m.channelNameUnresolvedLocked(ch, name, myID)

	teamID := ch.TeamId

	switch ch.Type {
	case model.ChannelTypeGroup:
		teamID = "G"
	case model.ChannelTypeDirect:
		teamID = ""
	}

	return name, teamID, ch.Id, unresolved
}

func (m *Client) GetChannelName(ctx context.Context, channelID string) string {
	name, _, _ := m.GetChannelNameAndTeam(ctx, channelID)
	return name
}

const (
	nameHealInitialDelay = 5 * time.Second
	nameHealMaxDelay     = 5 * time.Minute
	nameHealMaxAttempts  = 12
)

var errUserProfileNotLoaded = errors.New("current user profile is not loaded")

// currentUserID returns the current user's ID under the client lock, which guards m.User.
// It must not be called with the users cache lock held.
func (m *Client) currentUserID() string {
	m.RLock()
	defer m.RUnlock()

	if m.User == nil {
		return ""
	}

	return m.User.Id
}

// channelNameUnresolvedLocked reports whether name is still only an ID (or empty), i.e. the
// data needed to build a readable name was missing. The users cache has to be locked.
func (m *Client) channelNameUnresolvedLocked(ch *model.Channel, name, myID string) bool {
	switch ch.Type {
	case model.ChannelTypeGroup:
		if name == "" || name == ch.Name {
			return true
		}

		if ch.DisplayName != "" {
			return false
		}

		// getGroupChannelName omits members without a username, so every member must be known.
		for userID := range m.Users.channels[ch.Id] {
			if u := m.Users.users[userID]; u == nil || u.Username == "" {
				return true
			}
		}

		return false
	case model.ChannelTypeDirect:
		if myID == "" {
			return false
		}

		otherID, ok := m.GetDMOtherUserID(ch.Name, myID)
		if !ok {
			return ch.Name == ""
		}

		u := m.Users.users[otherID]

		return u == nil || u.Username == ""
	default:
		return name == ""
	}
}

// healChannelName starts, at most once per channel, a background retry with exponential backoff
// that refetches the data needed to name the channel. It stops on success, on a 404 (channel
// is gone), after nameHealMaxAttempts, or when the client context is canceled.
func (m *Client) healChannelName(ctx context.Context, channelID string) {
	if _, running := m.nameHealing.LoadOrStore(channelID, struct{}{}); running {
		return
	}

	// Detach from the caller's cancellation (it may be a short-lived request context) but
	// still stop on Logout, which cancels the login context.
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))

	stop := func() bool { return false }

	if lc := m.loginCtx.Load(); lc != nil {
		//nolint:contextcheck // Tied to the long-lived login session, not the caller's context
		stop = context.AfterFunc(*lc, cancel)
	} else if m.Ctx != nil {
		//nolint:contextcheck // Fallback to long-lived client session context before loginCtx is stored
		stop = context.AfterFunc(m.Ctx, cancel)
	}

	go func() {
		defer stop()
		defer cancel()
		defer m.nameHealing.Delete(channelID)

		delay := nameHealInitialDelay

		for attempt := 1; attempt <= nameHealMaxAttempts; attempt++ {
			resolved, final := m.refreshChannelName(ctx, channelID)
			if final {
				return
			}

			if resolved {
				m.logger.Infof("channel name for %s resolved after %d attempt(s)", channelID, attempt)

				if cb := m.OnChannelNameResolved; cb != nil {
					cb(channelID, m.resolvedChannelName(channelID))
				}

				return
			}

			m.logger.Debugf("channel name for %s still unresolved (attempt %d/%d), retrying in %s",
				channelID, attempt, nameHealMaxAttempts, delay)

			if ok, _ := m.sleepWithContext(ctx, delay); !ok {
				return
			}

			delay = min(delay*2, nameHealMaxDelay)
		}

		m.logger.Warnf("giving up resolving channel name for %s", channelID)
	}()
}

// resolvedChannelName returns the readable name of a channel: the peer's username for a DM,
// otherwise the normalised name. GetCachedChannelName keeps returning the raw DM name.
func (m *Client) resolvedChannelName(channelID string) string {
	myID := m.currentUserID()

	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	ch := m.Users.channelData[channelID]
	if ch == nil {
		return ""
	}

	if ch.Type == model.ChannelTypeDirect && myID != "" {
		if otherID, ok := m.GetDMOtherUserID(ch.Name, myID); ok {
			if u := m.Users.users[otherID]; u != nil && u.Username != "" {
				return u.Username
			}
		}
	}

	return m.getNormalisedName(ch)
}

// fetchUserWithName fetches the user from the server unless a cached copy already has a username.
func (m *Client) fetchUserWithName(ctx context.Context, userID string) {
	m.Users.mu.RLock()
	u := m.Users.users[userID]
	hasName := u != nil && u.Username != ""

	m.Users.mu.RUnlock()

	if hasName {
		return
	}

	user, _, err := m.Client.GetUser(ctx, userID, "")
	if err != nil {
		if m.debugEnabled() {
			m.logger.Debugf("fetching user %s for channel name failed: %v", userID, m.redactErr(err))
		}

		return
	}

	m.UpdateUser(user)
}

// refreshChannelName refetches the channel and the users needed for its name. It returns
// whether the name is now resolved, and whether retrying is pointless (channel gone, or
// context canceled).
func (m *Client) refreshChannelName(ctx context.Context, channelID string) (bool, bool) {
	resp, err := m.Client.DoAPIGet(ctx, "/channels/"+channelID, "")
	if err != nil {
		var statusCode int
		if resp != nil {
			statusCode = resp.StatusCode
			resp.Body.Close()
		}

		terminal := statusCode == http.StatusNotFound ||
			statusCode == http.StatusUnauthorized ||
			statusCode == http.StatusForbidden ||
			m.IsAborted(ctx)

		return false, terminal
	}

	var summary ChannelSummary

	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()

	if err == nil {
		err = json.Unmarshal(body, &summary)
	}

	if err != nil {
		return false, ctx.Err() != nil
	}

	m.Users.mu.Lock()
	ch := m.Users.cacheChannelLocked(summary.TeamId, &summary)
	chType, chName := ch.Type, ch.Name
	m.Users.mu.Unlock()

	myID := m.currentUserID()

	switch chType {
	case model.ChannelTypeGroup:
		m.refreshGroupMembers(ctx, channelID)
	case model.ChannelTypeDirect:
		if myID != "" {
			if otherID, ok := m.GetDMOtherUserID(chName, myID); ok {
				m.fetchUserWithName(ctx, otherID)
			}
		}
	}

	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	return !m.channelNameUnresolvedLocked(ch, m.getNormalisedName(ch), myID), ctx.Err() != nil
}

// refreshGroupMembers makes sure the users of a group channel are cached with their usernames.
func (m *Client) refreshGroupMembers(ctx context.Context, channelID string) {
	m.Users.mu.Lock()
	ids := make([]string, 0, len(m.Users.channels[channelID]))

	for id := range m.Users.channels[channelID] {
		ids = append(ids, id)
	}

	// GetChannelUsers returns an existing (even empty) entry without a request.
	if len(ids) == 0 {
		delete(m.Users.channels, channelID)
	}

	m.Users.mu.Unlock()

	if len(ids) == 0 {
		_, _ = m.GetChannelUsers(ctx, channelID)

		return
	}

	for _, id := range ids {
		m.fetchUserWithName(ctx, id)
	}
}

func (m *Client) GetChannelTeamID(ctx context.Context, id string) string {
	if ch := m.GetChannel(ctx, id); ch != nil {
		return ch.TeamId
	}

	return ""
}

func (m *Client) GetDMChannelName(userID1 string, userID2 string) string {
	return model.GetDMNameFromIds(userID1, userID2)
}

// GetDMUserIDs extracts the two user IDs from a direct message channel name (userID1__userID2).
// It returns ok as false if the channel name does not conform to the DM naming format.
func (m *Client) GetDMUserIDs(channelName string) (string, string, bool) {
	userID1, userID2, ok := strings.Cut(channelName, "__")
	if !ok || len(userID1) != mattermostIDLen || len(userID2) != mattermostIDLen {
		return "", "", false
	}

	return userID1, userID2, true
}

// GetDMOtherUserID extracts the opposite participant's user ID from a DM channel name.
func (m *Client) GetDMOtherUserID(channelName, myUserID string) (string, bool) {
	userID1, userID2, ok := m.GetDMUserIDs(channelName)
	if !ok {
		return "", false
	}

	if userID1 == myUserID {
		return userID2, true
	}

	if userID2 == myUserID {
		return userID1, true
	}

	return "", false
}

//nolint:funlen
func (m *Client) GetChannelUsers(ctx context.Context, channelID string) ([]*model.User, error) {
	m.Users.mu.RLock()

	if userIDs, exists := m.Users.channels[channelID]; exists {
		users := make([]*model.User, 0, len(userIDs))
		for uid := range userIDs {
			if user, ok := m.Users.users[uid]; ok {
				users = append(users, user)
			}
		}

		m.Users.mu.RUnlock()

		return users, nil
	}

	m.Users.mu.RUnlock()

	const batchSize = mattermostPerPageMax

	allUsers := make([]*model.User, 0, batchSize)

	channelName := m.GetCachedChannelName(channelID)
	idx := 0
	retryCount := 0

	// Use GET /api/v4/users?in_channel=<id>&page=N&per_page=200 rather than
	// GET /api/v4/channels/<id>/members:
	//   - /channels/<id>/members only returns ChannelMember rows (user_id/roles,
	//     no usernames or profiles), which would trigger N+1 GET /api/v4/users/<id>
	//     lookups for any member absent from the team user cache (bots, guests,
	//     cross-team users, or channels synced before AsyncUserPrefetch completes).
	//   - /channels/<id>/members also includes deactivated accounts (no active
	//     filter) and shares the same per_page=200 pagination cap.
	//   - Streaming /users?in_channel=<id> through updateUsersFromJSON populates
	//     both channel membership and user caches in one pass.
	//
	// TODO: If lazy-joining 1,500+ member channels becomes a latency bottleneck,
	// consider bounded concurrent pagination of /users?in_channel=<id> (e.g.
	// using /channels/<id>/stats member_count or fanning out after page 0 returns
	// a full batchSize page).
	for {
		if m.IsAborted(ctx) {
			return nil, errors.New("login aborted")
		}

		query := "/users?in_channel=" + channelID + "&page=" + strconv.Itoa(idx) + "&per_page=" + strconv.Itoa(batchSize)
		m.logAPIDebugChannelQuery("GetChannelUsers", channelID, channelName, query, retryCount)

		resp, err := m.Client.DoAPIGet(ctx, query, "")
		if err != nil {
			var mResp *model.Response
			if resp != nil {
				mResp = model.BuildResponse(resp)
				if resp.Body != nil {
					resp.Body.Close()
				}
			}

			shouldRetry, hErr := m.HandleRetry(ctx, "GetUsersInChannel", err, retryCount, 10, mResp)
			if hErr == nil && shouldRetry {
				retryCount++
				continue
			}

			return nil, err
		}

		retryCount = 0

		count, jsonErr := m.updateUsersFromJSON(resp.Body, func(u *model.User) {
			allUsers = append(allUsers, u)
		})
		resp.Body.Close()

		if jsonErr != nil {
			return nil, jsonErr
		}

		if count < batchSize {
			break
		}

		idx++
	}

	m.Users.mu.Lock()
	if m.Users.channels[channelID] == nil {
		m.Users.channels[channelID] = make(map[string]struct{}, len(allUsers))
	}

	for _, u := range allUsers {
		m.Users.channels[channelID][u.Id] = struct{}{}
	}

	m.Users.lastUpdated.Store(time.Now().Unix())
	m.Users.mu.Unlock()

	return allUsers, nil
}

// GetChannelUserIDs returns the member user IDs for channelID, populating the
// channel and user caches via GetChannelUsers on a cache miss.
func (m *Client) GetChannelUserIDs(ctx context.Context, channelID string) ([]string, error) {
	m.Users.mu.RLock()

	if userIDs, exists := m.Users.channels[channelID]; exists {
		ids := make([]string, 0, len(userIDs))
		for uid := range userIDs {
			if _, ok := m.Users.users[uid]; ok {
				ids = append(ids, uid)
			}
		}

		m.Users.mu.RUnlock()

		return ids, nil
	}

	m.Users.mu.RUnlock()

	users, err := m.GetChannelUsers(ctx, channelID)
	if err != nil {
		return nil, err
	}

	ids := make([]string, 0, len(users))
	for _, user := range users {
		if user != nil && user.Id != "" {
			ids = append(ids, user.Id)
		}
	}

	return ids, nil
}

func (m *Client) GetLastViewedAt(ctx context.Context, channelID string) int64 {
	m.Users.mu.RLock()
	// Check if the channel is deleted
	ch, channelExists := m.Users.channelData[channelID]
	if channelExists && ch.DeleteAt > 0 {
		m.Users.mu.RUnlock()
		return 0
	}

	// Check our view cache
	if viewedAt, ok := m.Users.channelLastViewedAt[channelID]; ok {
		m.Users.mu.RUnlock()
		return viewedAt
	}

	// Get CreateAt while we still have the read lock, just in case we need it
	var createAt int64
	if channelExists {
		createAt = ch.CreateAt
	}

	m.Users.mu.RUnlock()

	userID := m.currentUserID()
	if userID == "" {
		return 0
	}

	channelName := m.GetCachedChannelName(channelID)
	userName := m.GetCachedUserName(userID)
	retryCount := 0

	for {
		m.logAPIDebugChannelUser("GetLastViewedAt", channelID, channelName, userID, userName, retryCount)

		res, resp, err := m.Client.GetChannelMember(ctx, channelID, userID, "")
		if err == nil {
			viewedAt := res.LastViewedAt
			if viewedAt == 0 && createAt > 0 {
				viewedAt = createAt
			}

			m.Users.mu.Lock()
			m.Users.channelLastViewedAt[channelID] = viewedAt
			m.Users.mu.Unlock()

			return viewedAt
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "GetChannelMember", err, retryCount, 10, resp)
		if hErr == nil && shouldRetry {
			retryCount++
			continue
		}

		m.logger.Errorf("GetChannelMember failed for %s (%s): %v", m.redactChannelName(channelID, channelName), channelID, m.redactErr(err))

		// Fallback on error: Return CreateAt if we know it, otherwise 0 so callers
		// preserve their saved cursor instead of advancing to now.
		if createAt > 0 {
			return createAt
		}

		return 0
	}
}

// GetMoreChannels returns existing channels where we're not a member of.
func (m *Client) GetMoreChannels() []*model.Channel {
	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	capSize := max(0, len(m.Users.channelData)-len(m.Users.joinedChannels))
	channels := make([]*model.Channel, 0, capSize)

	for id, ch := range m.Users.channelData {
		if _, joined := m.Users.joinedChannels[id]; !joined {
			channels = append(channels, ch)
		}
	}

	return channels
}

// GetTeamFromChannel returns teamId belonging to channel (DM channels have no teamId).
func (m *Client) GetTeamFromChannel(ctx context.Context, channelID string) string {
	if ch := m.GetChannel(ctx, channelID); ch != nil {
		if ch.Type == model.ChannelTypeGroup {
			return "G"
		}

		return ch.TeamId
	}

	return ""
}

// IsChannelMember returns true if the user is a member of the given channel ID.
func (m *Client) IsChannelMember(channelID string) bool {
	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	if m.Users.joinedChannels == nil {
		return false
	}

	_, exists := m.Users.joinedChannels[channelID]

	return exists
}

// IsDMChannelName reports whether the given channel name matches the Mattermost
// direct message naming convention.
func (m *Client) IsDMChannelName(channelName string) bool {
	_, _, ok := m.GetDMUserIDs(channelName)

	return ok
}

func (m *Client) JoinChannel(ctx context.Context, channelID string) error {
	m.Users.mu.RLock()
	_, joined := m.Users.joinedChannels[channelID]
	m.Users.mu.RUnlock()

	if joined {
		if m.debugEnabled() {
			channelName := m.GetCachedChannelName(channelID)
			m.logger.Debugf("Not joining %s (%s) already joined.", m.redactChannelName(channelID, channelName), channelID)
		}

		return nil
	}

	userID := m.currentUserID()
	if userID == "" {
		return errUserProfileNotLoaded
	}

	if m.debugEnabled() {
		channelName := m.GetCachedChannelName(channelID)
		m.logger.Debugf("Joining %s (%s)", m.redactChannelName(channelID, channelName), channelID)
	}

	_, err := m.AddChannelMember(ctx, channelID, userID)
	if err == nil {
		m.Users.mu.Lock()
		m.Users.markJoinedLocked(channelID)
		m.Users.mu.Unlock()

		return nil
	}

	return err
}

func (m *Client) AddChannelMember(ctx context.Context, channelID, userID string) (*model.ChannelMember, error) {
	channelName := m.GetCachedChannelName(channelID)
	userName := m.GetCachedUserName(userID)
	retryCount := 0

	for {
		if m.apiDebugEnabled() {
			m.apiLogger.Debugf("AddChannelMember: Channel: %s (%s), User: %s (%s) #%d", m.redactChannelName(channelID, channelName), channelID, m.redactUser(userName), userID, retryCount)
		}

		member, resp, err := m.Client.AddChannelMember(ctx, channelID, userID)
		if err == nil {
			isCurrentUser := userID != "" && userID == m.currentUserID()

			m.Users.mu.Lock()
			if userMap, cached := m.Users.channels[channelID]; cached && userID != "" {
				userMap[userID] = struct{}{}
			}

			if isCurrentUser {
				m.Users.markJoinedLocked(channelID)
			}
			m.Users.mu.Unlock()

			return member, nil
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "AddChannelMember", err, retryCount, 10, resp)
		if hErr == nil && shouldRetry {
			retryCount++

			continue
		}

		m.logger.Errorf("AddChannelMember failed for channel %s (%s) (user %s (%s)): %v", m.redactChannelName(channelID, channelName), channelID, m.redactUser(userName), userID, m.redactErr(err))

		return nil, err
	}
}

func (m *Client) RemoveUserFromChannel(ctx context.Context, channelID, userID string) error {
	channelName := m.GetCachedChannelName(channelID)
	userName := m.GetCachedUserName(userID)
	retryCount := 0

	for {
		if m.apiDebugEnabled() {
			m.apiLogger.Debugf("RemoveUserFromChannel: Channel: %s (%s), User: %s (%s) #%d", m.redactChannelName(channelID, channelName), channelID, m.redactUser(userName), userID, retryCount)
		}

		resp, err := m.Client.RemoveUserFromChannel(ctx, channelID, userID)
		if err == nil {
			isCurrentUser := userID != "" && userID == m.currentUserID()

			m.Users.mu.Lock()
			if userMap, cached := m.Users.channels[channelID]; cached && userID != "" {
				delete(userMap, userID)
			}

			if isCurrentUser {
				m.Users.markLeftLocked(channelID)
			}
			m.Users.mu.Unlock()

			return nil
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "RemoveUserFromChannel", err, retryCount, 10, resp)
		if hErr == nil && shouldRetry {
			retryCount++
			continue
		}

		m.logger.Errorf("RemoveUserFromChannel failed for channel %s (%s) (user %s (%s)): %v", m.redactChannelName(channelID, channelName), channelID, m.redactUser(userName), userID, m.redactErr(err))

		return err
	}
}

func (m *Client) PatchChannel(ctx context.Context, channelID string, patch *model.ChannelPatch) (*model.Channel, error) {
	channelName := m.GetCachedChannelName(channelID)
	retryCount := 0

	for {
		if m.apiDebugEnabled() {
			m.apiLogger.Debugf("PatchChannel: Channel: %s (%s) #%d", m.redactChannelName(channelID, channelName), channelID, retryCount)
		}

		channel, resp, err := m.Client.PatchChannel(ctx, channelID, patch)
		if err == nil {
			// Update local cache so GetChannel immediately reflects the updated topic/header
			if channel != nil && channel.Id != "" {
				m.Users.mu.Lock()
				m.Users.cacheChannelModelLocked(channel)
				m.Users.mu.Unlock()
			}

			return channel, nil
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "PatchChannel", err, retryCount, 10, resp)
		if hErr == nil && shouldRetry {
			retryCount++

			continue
		}

		m.logger.Errorf("PatchChannel failed for %s (%s): %v", m.redactChannelName(channelID, channelName), channelID, m.redactErr(err))

		return nil, err
	}
}

//nolint:funlen,gocognit,gocyclo
func (m *Client) UpdateChannelsTeam(ctx context.Context, teamID string) error {
	var joinedSummaries []ChannelSummary

	// WebSocket events applied while the request is in flight are newer than its response.
	deltas, stopWatching := m.Users.watchMembership()
	defer stopWatching()

	userID := m.currentUserID()
	if userID == "" {
		return errUserProfileNotLoaded
	}

	retryCount := 0

	for {
		if m.IsAborted(ctx) {
			return errors.New("login aborted")
		}

		joinedSummaries = joinedSummaries[:0]

		query := "/users/" + userID + "/teams/" + teamID + "/channels"
		m.apiLogger.Debugf("UpdateChannelsTeam: DoAPIGet: query %s #%d", query, retryCount)

		resp, err := m.Client.DoAPIGet(ctx, query, "")
		if err != nil {
			var mResp *model.Response
			if resp != nil {
				mResp = model.BuildResponse(resp)
				if resp.Body != nil {
					resp.Body.Close()
				}
			}

			shouldRetry, hErr := m.HandleRetry(ctx, "GetChannelsForTeamForUser", err, retryCount, 10, mResp)
			if hErr == nil && shouldRetry {
				retryCount++
				continue
			}

			return err
		}

		_, jsonErr := decodeJSONArray(resp.Body, func(c *ChannelSummary) {
			joinedSummaries = append(joinedSummaries, *c)
		})
		resp.Body.Close()

		if jsonErr != nil {
			return jsonErr
		}

		break
	}

	m.Users.mu.Lock()

	if m.Users.channelData == nil {
		m.Users.channelData = make(map[string]*model.Channel, len(joinedSummaries))
		m.Users.joinedChannels = make(map[string]struct{}, len(joinedSummaries))
	} else {
		for chanID := range m.Users.joinedChannels {
			if joined, changed := deltas[chanID]; changed && joined {
				// Joined by an event during the request, the response can't know about it.
				continue
			}

			if ch, ok := m.Users.channelData[chanID]; ok && ch != nil &&
				(ch.TeamId == teamID || ch.Type == model.ChannelTypeDirect || ch.Type == model.ChannelTypeGroup) {
				delete(m.Users.joinedChannels, chanID)
			}
		}
	}

	for i := range joinedSummaries {
		id := m.Users.cacheChannelLocked(teamID, &joinedSummaries[i]).Id

		if joined, changed := deltas[id]; changed && !joined {
			// Left by an event during the request, don't resurrect it from the stale response.
			continue
		}

		m.Users.joinedChannels[id] = struct{}{}
	}

	_, hasCache := m.Users.publicChannelsSynced[teamID]
	m.Users.mu.Unlock()

	// Skip the heavy public channel crawl when lazy loading is enabled or we already have a cache.
	// Reconnects that exceed CacheClearCutoff with ForceSyncOnReconnect enabled clear
	// publicChannelsSynced in flushChannelUserCacheOnReconnect so this falls through to refetch.
	switch {
	case m.LazyPublicChannels:
		m.logger.Debug("UpdateChannelsTeam: skipping public channel fetch (lazy loading enabled)")
	case hasCache:
		m.logger.Debug("UpdateChannelsTeam: skipping public channel fetch (using cache)")
	default:
		m.logger.Trace("UpdateChannelsTeam: fetching public channels (cache empty)")

		err := m.updatePublicChannels(ctx, teamID)
		if err != nil {
			return err
		}
	}

	m.Users.lastUpdated.Store(time.Now().Unix())

	m.Lock()
	if team, exists := m.OtherTeams[teamID]; exists {
		team.LastChannelSync = time.Now()
	}
	m.Unlock()

	return nil
}

// EnsurePublicChannels populates the local channel cache with public channels for any of the
// user's teams that have not been synced yet. Already-synced teams are skipped so subsequent
// calls reuse the in-memory cache (kept up to date by WebSocket events).
func (m *Client) EnsurePublicChannels(ctx context.Context) error {
	teamIDs, err := m.teamIDsForPublicSync()
	if err != nil {
		return err
	}

	if len(m.unsyncedPublicTeams(teamIDs)) == 0 {
		return nil
	}

	m.publicChannelsMu.Lock()
	defer m.publicChannelsMu.Unlock()

	pending := m.unsyncedPublicTeams(teamIDs)
	if len(pending) == 0 {
		return nil
	}

	if len(pending) == 1 {
		return m.updatePublicChannels(ctx, pending[0])
	}

	fetchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)

	for _, teamID := range pending {
		wg.Add(1)

		go func(tid string) {
			defer wg.Done()

			syncErr := m.updatePublicChannels(fetchCtx, tid)
			if syncErr != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = syncErr

					cancel()
				}
				errMu.Unlock()
			}
		}(teamID)
	}

	wg.Wait()

	return firstErr
}

func (m *Client) teamIDsForPublicSync() ([]string, error) {
	m.RLock()

	teamIDs := make([]string, 0, len(m.OtherTeams))
	for _, t := range m.OtherTeams {
		teamIDs = append(teamIDs, t.ID)
	}

	if len(teamIDs) == 0 && m.Team != nil && m.Team.ID != "" {
		teamIDs = append(teamIDs, m.Team.ID)
	}

	m.RUnlock()

	if len(teamIDs) == 0 {
		return nil, errors.New("cannot fetch public channels: no teams available")
	}

	return teamIDs, nil
}

func (m *Client) unsyncedPublicTeams(teamIDs []string) []string {
	m.Users.mu.RLock()
	defer m.Users.mu.RUnlock()

	var pending []string

	for _, id := range teamIDs {
		if _, synced := m.Users.publicChannelsSynced[id]; !synced {
			pending = append(pending, id)
		}
	}

	return pending
}

// updatePublicChannels caches the public channels of the team one page at a time. Every page is decoded into the same
// slice, and cached before the next page is fetched, so only a page of channels is held on to besides the cache itself.
// The team is only marked as synced once its last page is cached, so a crawl that fails part way is retried.
//
//nolint:funlen
func (m *Client) updatePublicChannels(ctx context.Context, teamID string) error {
	const batchSize = mattermostPerPageMax

	page := make([]ChannelSummary, 0, batchSize)

	idx := 0
	retryCount := 0
	total := 0

	for {
		if m.IsAborted(ctx) {
			if ctx != nil && ctx.Err() != nil {
				return ctx.Err()
			}

			return errors.New("login aborted")
		}

		query := "/teams/" + teamID + "/channels?page=" + strconv.Itoa(idx) + "&per_page=" + strconv.Itoa(batchSize)
		m.apiLogger.Debugf("UpdateChannelsTeam: DoAPIGet: query %s #%d", query, retryCount)

		resp, err := m.Client.DoAPIGet(ctx, query, "")
		if err != nil {
			var mResp *model.Response
			if resp != nil {
				mResp = model.BuildResponse(resp)
			}

			shouldRetry, hErr := m.HandleRetry(ctx, "GetPublicChannelsForTeam", err, retryCount, 10, mResp)

			if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}

			if hErr == nil && shouldRetry {
				retryCount++

				continue
			}

			return err
		}

		retryCount = 0

		page = page[:0]

		count, jsonErr := decodeJSONArray(resp.Body, func(c *ChannelSummary) {
			page = append(page, *c)
		})
		resp.Body.Close()

		if jsonErr != nil {
			return jsonErr
		}

		total += len(page)
		isLast := count < batchSize
		m.cachePublicChannelsPage(teamID, page, isLast)

		if isLast {
			m.logPublicChannelsFound(ctx, teamID, total)

			return nil
		}

		idx++
	}
}

func (m *Client) logPublicChannelsFound(ctx context.Context, teamID string, count int) {
	if !m.LazyPublicChannels {
		return
	}

	teamName := m.GetTeamName(ctx, teamID)
	if teamName == "" {
		teamName = teamID
	} else {
		teamName = m.redactTeam(teamName)
	}

	m.logger.Infof("found %d public channels in team %s", count, teamName)
}

func (m *Client) cachePublicChannelsPage(teamID string, page []ChannelSummary, isLast bool) {
	m.Users.mu.Lock()
	defer m.Users.mu.Unlock()

	if m.Users.channelData == nil {
		m.Users.channelData = make(map[string]*model.Channel, len(page))
	}

	for i := range page {
		m.Users.cacheChannelLocked(teamID, &page[i])
	}

	if isLast {
		if m.Users.publicChannelsSynced == nil {
			m.Users.publicChannelsSynced = make(map[string]struct{})
		}

		m.Users.publicChannelsSynced[teamID] = struct{}{}
	}
}

// internChannelType returns the constant for the highly repetitive channel types, instead of a copy of the string.
func internChannelType(t string) model.ChannelType {
	switch t {
	case "O":
		return model.ChannelTypeOpen
	case "P":
		return model.ChannelTypePrivate
	case "D":
		return model.ChannelTypeDirect
	}

	return model.ChannelType(t)
}

// cacheChannelModelLocked merges a decoded *model.Channel into channelData,
// preserving monotonic LastPostAt/UpdateAt and clearing TeamId on DMs/GMs.
func (c *UsersCache) cacheChannelModelLocked(ch *model.Channel) *model.Channel {
	if ch == nil || ch.Id == "" {
		return nil
	}

	summary := ChannelSummary{
		Id:          ch.Id,
		UpdateAt:    ch.UpdateAt,
		DeleteAt:    ch.DeleteAt,
		TeamId:      ch.TeamId,
		Type:        string(ch.Type),
		DisplayName: ch.DisplayName,
		Name:        ch.Name,
		Header:      ch.Header,
		Purpose:     ch.Purpose,
		LastPostAt:  ch.LastPostAt,
		CreatorId:   ch.CreatorId,
	}

	return c.cacheChannelLocked(ch.TeamId, &summary)
}

// cacheChannelLocked adds the channel to the channels of the team in the cache, or brings the cached channel up to date
// if there already is one, and returns it. The users cache has to be locked.
func (c *UsersCache) cacheChannelLocked(teamID string, ch *ChannelSummary) *model.Channel {
	chType := internChannelType(ch.Type)

	// Direct and Group DM channels are teamless in Mattermost; never stamp a team ID onto them.
	effectiveTeamID := teamID
	if chType == model.ChannelTypeDirect || chType == model.ChannelTypeGroup {
		effectiveTeamID = ""
	}

	cached, exists := c.channelData[ch.Id]
	if !exists {
		cached = &model.Channel{
			Id:          ch.Id,
			UpdateAt:    ch.UpdateAt,
			DeleteAt:    ch.DeleteAt,
			TeamId:      effectiveTeamID,
			Type:        chType,
			DisplayName: ch.DisplayName,
			Name:        ch.Name,
			Header:      ch.Header,
			Purpose:     ch.Purpose,
			LastPostAt:  ch.LastPostAt,
			CreatorId:   c.userIDKey(ch.CreatorId),
		}
		c.channelData[cached.Id] = cached

		return cached
	}

	updated := *cached
	if !applyChannelSummaryChanges(&updated, ch, chType, effectiveTeamID) {
		return cached
	}

	c.channelData[ch.Id] = &updated

	return &updated
}

func applyChannelSummaryChanges(updated *model.Channel, ch *ChannelSummary, chType model.ChannelType, effectiveTeamID string) bool {
	changed := false

	if updated.TeamId != effectiveTeamID && (chType == model.ChannelTypeDirect || chType == model.ChannelTypeGroup) {
		updated.TeamId = effectiveTeamID
		changed = true
	}

	if updated.DisplayName != ch.DisplayName {
		updated.DisplayName = ch.DisplayName
		changed = true
	}

	if updated.Name != ch.Name {
		updated.Name = ch.Name
		changed = true
	}

	if updated.Header != ch.Header {
		updated.Header = ch.Header
		changed = true
	}

	if updated.Purpose != ch.Purpose {
		updated.Purpose = ch.Purpose
		changed = true
	}

	if updated.UpdateAt < ch.UpdateAt {
		updated.UpdateAt = ch.UpdateAt
		changed = true
	}

	if updated.DeleteAt != ch.DeleteAt {
		updated.DeleteAt = ch.DeleteAt
		changed = true
	}

	if updated.LastPostAt < ch.LastPostAt {
		updated.LastPostAt = ch.LastPostAt
		changed = true
	}

	if updated.Type != chType {
		updated.Type = chType
		changed = true
	}

	return changed
}

func (m *Client) UpdateChannels(ctx context.Context) error {
	m.RLock()
	primaryTeam := m.Team

	otherTeamIDs := make([]string, 0, len(m.OtherTeams))
	for _, t := range m.OtherTeams {
		if t != nil && (primaryTeam == nil || t.ID != primaryTeam.ID) {
			otherTeamIDs = append(otherTeamIDs, t.ID)
		}
	}

	m.RUnlock()

	if primaryTeam == nil {
		m.logger.Errorf("cannot update channels: primary team is nil")
		return errors.New("cannot update channels: primary team is nil")
	}

	err := m.UpdateChannelsTeam(ctx, primaryTeam.ID)
	if err != nil {
		return err
	}

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)

	for _, teamID := range otherTeamIDs {
		wg.Add(1)

		go func(tID string) {
			defer wg.Done()

			err := m.UpdateChannelsTeam(ctx, tID)
			if err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
			}
		}(teamID)
	}

	wg.Wait()

	return firstErr
}

func (m *Client) UpdateChannelHeader(ctx context.Context, channelID string, header string) {
	channel := &model.Channel{Id: channelID, Header: header}
	if m.debugEnabled() {
		m.logger.Debugf("updating channelheader %#v, %#v", channelID, m.redactContent(header))
	}

	channelName := m.GetCachedChannelName(channelID)
	retryCount := 0

	for {
		if m.apiDebugEnabled() {
			m.apiLogger.Debugf("UpdateChannelHeader: Channel: %s (%s) #%d", m.redactChannelName(channelID, channelName), channelID, retryCount)
		}

		_, resp, err := m.Client.UpdateChannel(ctx, channel)
		if err == nil {
			return
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "UpdateChannel", err, retryCount, 10, resp)
		if hErr == nil && shouldRetry {
			retryCount++

			continue
		}

		m.logger.Errorf("UpdateChannelHeader failed for %s (%s): %v", m.redactChannelName(channelID, channelName), channelID, m.redactErr(err))

		return
	}
}

func (m *Client) UpdateChannelUsersCache(channelID string, user *model.User) {
	if user == nil || user.Id == "" {
		return
	}

	m.Users.mu.Lock()
	defer m.Users.mu.Unlock()

	m.UpdateUser(user, true)

	if channelID != "" {
		if m.Users.channels[channelID] != nil {
			m.Users.channels[channelID][user.Id] = struct{}{}
		}
	}

	m.Users.lastUpdated.Store(time.Now().Unix())
}

func (m *Client) UpdateChannelUsersCacheRemove(channelID string, userID string) {
	m.Users.mu.Lock()
	defer m.Users.mu.Unlock()

	if m.Users.channels != nil && m.Users.channels[channelID] != nil {
		delete(m.Users.channels[channelID], userID)
	}
}

func (m *Client) UpdateLastViewed(ctx context.Context, channelID string) error {
	m.Users.mu.RLock()
	lastViewed := m.Users.channelLastViewedAt[channelID]
	m.Users.mu.RUnlock()

	// Skip API call if this specific channel was marked viewed within the last 3 seconds
	if lastViewed > 0 && time.Since(time.UnixMilli(lastViewed)) < 3*time.Second {
		return nil
	}

	userID := m.currentUserID()
	if userID == "" {
		return errUserProfileNotLoaded
	}

	channelName := m.GetCachedChannelName(channelID)
	userName := m.GetCachedUserName(userID)

	if m.debugEnabled() {
		m.logger.Debugf("posting lastview %s %#v", m.redactChannelName(channelID, channelName), channelID)
	}

	view := &model.ChannelView{ChannelId: channelID}

	retryCount := 0

	for {
		if m.apiDebugEnabled() {
			m.apiLogger.Debugf("UpdateLastViewed: Channel: %s (%s), User: %s (%s) #%d", m.redactChannelName(channelID, channelName), channelID, m.redactUser(userName), userID, retryCount)
		}

		_, resp, err := m.Client.ViewChannel(ctx, userID, view)
		if err == nil {
			m.Users.mu.Lock()
			m.Users.channelLastViewedAt[channelID] = time.Now().UnixMilli()
			m.Users.mu.Unlock()

			return nil
		}

		shouldRetry, hErr := m.HandleRetry(ctx, "ViewChannel", err, retryCount, 10, resp)
		if hErr == nil && shouldRetry {
			retryCount++
			continue
		}

		m.logger.Errorf("ChannelView update for %s (%s) failed: %v", m.redactChannelName(channelID, channelName), channelID, m.redactErr(err))

		return err
	}
}

// markJoinedLocked records that the user joined the channel. The users cache has to be locked.
func (c *UsersCache) markJoinedLocked(channelID string) {
	c.joinedChannels[channelID] = struct{}{}

	for _, deltas := range c.membershipWatchers {
		deltas[channelID] = true
	}
}

// markLeftLocked records that the user left the channel. The users cache has to be locked.
func (c *UsersCache) markLeftLocked(channelID string) {
	delete(c.joinedChannels, channelID)

	for _, deltas := range c.membershipWatchers {
		deltas[channelID] = false
	}
}

// watchMembership starts collecting the membership changes made from now on, including those of channels the cache
// doesn't know about yet. The returned map is only safe to read with the users cache locked, and the stop function
// has to be called to release it.
func (c *UsersCache) watchMembership() (map[string]bool, func()) {
	deltas := make(map[string]bool)

	c.mu.Lock()
	if c.membershipWatchers == nil {
		c.membershipWatchers = make(map[int]map[string]bool)
	}

	id := c.nextWatcherID
	c.nextWatcherID++
	c.membershipWatchers[id] = deltas
	c.mu.Unlock()

	return deltas, func() {
		c.mu.Lock()
		delete(c.membershipWatchers, id)
		c.mu.Unlock()
	}
}
