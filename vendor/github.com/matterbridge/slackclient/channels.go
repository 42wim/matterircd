package slackclient

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/slack-go/slack"
)

func (c *Client) Invite(channelID, username string) error {
	return c.InviteContext(context.Background(), channelID, username)
}

func (c *Client) InviteContext(ctx context.Context, channelID, username string) error {
	sc := c.apiClient()
	if sc == nil {
		return errNotConnected
	}

	_, err := sc.InviteUsersToConversationContext(ctx, strings.ToUpper(channelID), username)

	return err
}

const (
	channelsCacheTTL       = 5 * time.Minute
	channelMembersCacheTTL = 5 * time.Minute
	userChannelsCacheTTL   = 5 * time.Minute
	userChannelsTimeout    = 5 * time.Second
	clientCountsTimeout    = 15 * time.Second
	edgeChannelsTimeout    = 10 * time.Second
	edgeChannelsSearchMax  = 30
	conversationPageLimit  = 200
	maxIMInfoFallback      = 50
	convTypePublicChannel  = "public_channel"
)

func isActiveConversation(ch slack.Channel) bool {
	return ch.IsMember || (ch.IsIM && ch.IsOpen && !ch.IsUserDeleted)
}

func normalizeChannelID(channelID string) string {
	return strings.ToUpper(strings.TrimSpace(channelID))
}

// IsChannelMember reports whether the authenticated user is cached as an active
// member of channelID. Unlike GetConversationInfo, it never performs network I/O.
func (c *Client) IsChannelMember(channelID string) bool {
	upperID := normalizeChannelID(channelID)
	if upperID == "" {
		return false
	}

	c.RLock()
	member := c.joinedChannels[upperID]
	c.RUnlock()

	return member
}

// HasChannelMembership reports whether membership state for channelID is already
// cached locally (either joined or explicitly non-member).
func (c *Client) HasChannelMembership(channelID string) bool {
	upperID := normalizeChannelID(channelID)
	if upperID == "" {
		return false
	}

	c.RLock()
	_, ok := c.joinedChannels[upperID]
	c.RUnlock()

	return ok
}

// SetDMChannelOpen records an open 1:1 DM channel in local membership and DM maps
// without overwriting richer cached metadata (such as Latest) if already present.
func (c *Client) SetDMChannelOpen(channelID, userID string) {
	upperID := normalizeChannelID(channelID)
	if upperID == "" {
		return
	}

	c.Lock()
	if userID != "" {
		c.dmChannels[userID] = upperID
	}

	c.joinedChannels[upperID] = true

	ch := c.channelData[upperID]
	ch.ID = upperID
	ch.IsIM = true
	ch.IsOpen = true

	if userID != "" {
		ch.User = userID
	}

	c.channelData[upperID] = ch
	c.Unlock()
}

func (c *Client) cacheChannel(ch slack.Channel) {
	if ch.ID == "" {
		return
	}

	c.Lock()
	if ch.Name != "" && !ch.IsIM {
		c.channels[ch.ID] = "#" + ch.Name
	}

	if ch.IsIM && ch.User != "" {
		c.dmChannels[ch.User] = ch.ID
	}

	c.channelData[ch.ID] = ch
	c.joinedChannels[ch.ID] = isActiveConversation(ch)
	c.Unlock()
}

// InvalidateChannels clears cached conversation freshness so the next
// GetConversations/GetChannels call re-fetches current channel metadata
// (such as latest timestamps) on reconnect without flushing membership caches.
func (c *Client) InvalidateChannels() {
	c.Lock()
	c.channelsFetchedAt = 0
	clear(c.topicFetchedAt)
	c.Unlock()
}

// InvalidateCaches clears cached conversation freshness, public channel sync
// state, and membership TTL maps so subsequent lookups re-fetch from the Slack
// API after a long disconnect.
func (c *Client) InvalidateCaches() {
	c.Lock()
	c.channelsFetchedAt = 0
	c.publicChannelsSynced = false
	clear(c.channelMembers)
	clear(c.userChannels)
	clear(c.topicFetchedAt)
	c.Unlock()
}

func isSlackChannelID(s string) bool {
	if len(s) < 9 {
		return false
	}

	if s[0] != 'C' && s[0] != 'G' {
		return false
	}

	hasDigit := false

	for i := 1; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch >= '0' && ch <= '9':
			hasDigit = true
		case ch >= 'A' && ch <= 'Z':
		default:
			return false
		}
	}

	return hasDigit
}

func (c *Client) JoinChannel(ctx context.Context, channelName string) (string, string, error) {
	channelID := strings.TrimSpace(channelName)
	if resolved := c.GetCachedChannelID(channelID); resolved != "" {
		channelID = resolved
	} else if !isSlackChannelID(channelID) {
		if resolved := c.GetChannelID(ctx, channelID); resolved != "" {
			channelID = resolved
		}
	}

	c.RLock()
	existing, hasExisting := c.channelData[channelID]
	alreadyJoined := c.joinedChannels[channelID]
	c.RUnlock()

	if hasExisting && (alreadyJoined || existing.IsMember) && (existing.IsPrivate || existing.IsGroup || existing.IsMpIM) {
		return existing.ID, existing.Topic.Value, nil
	}

	sc := c.apiClient()
	if sc == nil {
		if hasExisting {
			c.SetChannelJoined(existing.ID, true)
			return existing.ID, existing.Topic.Value, nil
		}

		return "", "", errors.New("cannot join channel (+i): slackclient not connected")
	}

	mychan, _, _, err := sc.JoinConversationContext(ctx, channelID)
	if err != nil {
		return "", "", fmt.Errorf("cannot join channel (+i): %w", err)
	}

	mychan.IsMember = true
	c.cacheChannel(*mychan)

	return mychan.ID, mychan.Topic.Value, nil
}

func (c *Client) GetConversations() ([]slack.Channel, error) {
	return c.GetConversationsContext(context.Background())
}

func (c *Client) GetConversationsContext(ctx context.Context) ([]slack.Channel, error) {
	return c.getConversations(ctx)
}

func (c *Client) getConversations(ctx context.Context) ([]slack.Channel, error) {
	now := time.Now().Unix()

	c.RLock()

	sc := c.sc
	fresh := c.channelsFetchedAt > 0 && now-c.channelsFetchedAt < int64(channelsCacheTTL.Seconds())

	if (fresh || sc == nil) && len(c.channelData) > 0 {
		channels := make([]slack.Channel, 0, len(c.channelData))
		for _, ch := range c.channelData {
			channels = append(channels, ch)
		}

		c.RUnlock()

		return channels, nil
	}

	c.RUnlock()

	if sc == nil {
		return nil, nil
	}

	return c.refreshConversations(ctx)
}

type clientCountsEntry struct {
	ID         string          `json:"id"`
	LastRead   string          `json:"last_read"`
	Latest     json.RawMessage `json:"latest"`
	HasUnreads bool            `json:"has_unreads"`
}

type clientCountsResponse struct {
	slack.SlackResponse

	Channels []clientCountsEntry `json:"channels"`
	MPIMs    []clientCountsEntry `json:"mpims"`
	IMs      []clientCountsEntry `json:"ims"`
}

func slackLatestTS(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}

	if trimmed[0] == '"' {
		var ts string

		err := json.Unmarshal(raw, &ts)
		if err == nil {
			return ts
		}

		return ""
	}

	if trimmed[0] == '{' {
		var msg struct {
			Timestamp string `json:"ts"`
		}

		err := json.Unmarshal(raw, &msg)
		if err == nil {
			return msg.Timestamp
		}
	}

	return ""
}

func (c *Client) fetchClientCounts(ctx context.Context) (map[string]clientCountsEntry, bool) {
	c.RLock()
	hc := c.httpClient
	token := c.token
	c.RUnlock()

	if hc == nil || token == "" {
		return nil, false
	}

	form := url.Values{"token": {token}}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, slack.APIURL+"client.counts", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, false
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := hc.Do(req)
	if err != nil {
		if c.debugEnabled() {
			c.logger.Debugf("client.counts: %s", c.redactErr(err))
		}

		return nil, false
	}

	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, false
	}

	var parsed clientCountsResponse

	err = json.Unmarshal(body, &parsed)
	if err != nil || !parsed.Ok {
		if c.debugEnabled() {
			c.logger.Debugf("client.counts unavailable: err=%v slack_err=%s", c.redactErr(err), c.redactContent(parsed.Error))
		}

		return nil, false
	}

	counts := make(map[string]clientCountsEntry, len(parsed.Channels)+len(parsed.MPIMs)+len(parsed.IMs))
	for _, list := range [][]clientCountsEntry{parsed.Channels, parsed.MPIMs, parsed.IMs} {
		for _, entry := range list {
			if entry.ID != "" {
				counts[entry.ID] = entry
			}
		}
	}

	return counts, true
}

func applyClientCounts(channels []slack.Channel, counts map[string]clientCountsEntry) {
	for i := range channels {
		entry, ok := counts[channels[i].ID]
		if !ok {
			continue
		}

		if entry.LastRead != "" && channels[i].LastRead == "" {
			channels[i].LastRead = entry.LastRead
		}

		if ts := slackLatestTS(entry.Latest); ts != "" {
			if channels[i].Latest == nil {
				channels[i].Latest = &slack.Message{}
			}

			channels[i].Latest.Timestamp = ts
		}

		if channels[i].IsIM && !channels[i].IsUserDeleted && (entry.HasUnreads || (channels[i].Latest != nil && channels[i].Latest.Timestamp != "")) {
			channels[i].IsOpen = true
		}
	}
}

func (c *Client) enrichConversationLatest(parentCtx context.Context, channels []slack.Channel) {
	ctx, cancel := context.WithTimeout(parentCtx, clientCountsTimeout)
	defer cancel()

	if counts, ok := c.fetchClientCounts(ctx); ok {
		applyClientCounts(channels, counts)

		return
	}

	// Fallback for non-cookie tokens where client.counts is unavailable: hydrate
	// open IMs via conversations.info so offline DMs still carry Latest timestamps.
	sc := c.apiClient()
	if sc == nil {
		return
	}

	fetched := 0

	for i := range channels {
		if fetched >= maxIMInfoFallback {
			break
		}

		ch := &channels[i]
		if !ch.IsIM || !ch.IsOpen || ch.IsUserDeleted || (ch.Latest != nil && ch.Latest.Timestamp != "") {
			continue
		}

		info, err := sc.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{
			ChannelID: ch.ID,
		})
		if err != nil {
			c.debugErrTarget("GetConversationInfo", ch.ID, err)

			break
		}

		fetched++

		if info != nil {
			if info.Latest != nil && info.Latest.Timestamp != "" {
				ch.Latest = info.Latest
			}

			if info.LastRead != "" {
				ch.LastRead = info.LastRead
			}
		}
	}
}

const (
	maxPaginationPages    = 500
	maxRateLimitRetries   = 10
	minRateLimitRetryWait = time.Second
)

func (c *Client) paginateConversations(
	ctx context.Context,
	fetch func(ctx context.Context, cursor string) ([]slack.Channel, string, error),
) ([]slack.Channel, error) {
	var (
		channels    []slack.Channel
		cursor      string
		rateRetries int
	)

	for range maxPaginationPages {
		if ctx.Err() != nil {
			return channels, ctx.Err()
		}

		conversations, nextCursor, err := fetch(ctx, cursor)
		if err != nil {
			if rlErr, ok := errors.AsType[*slack.RateLimitedError](err); ok && rateRetries < maxRateLimitRetries {
				rateRetries++

				if !sleepContext(ctx, max(rlErr.RetryAfter, minRateLimitRetryWait)) {
					return channels, ctx.Err()
				}

				continue
			}

			return channels, err
		}

		rateRetries = 0

		channels = append(channels, conversations...)

		if nextCursor == "" || nextCursor == cursor {
			break
		}

		cursor = nextCursor
	}

	return channels, nil
}

func (c *Client) fetchConversationPages(ctx context.Context, types []string) ([]slack.Channel, error) {
	sc := c.apiClient()
	if sc == nil {
		return nil, errNotConnected
	}

	return c.paginateConversations(ctx, func(ctx context.Context, cursor string) ([]slack.Channel, string, error) {
		return sc.GetConversationsContext(ctx, &slack.GetConversationsParameters{
			Cursor:          cursor,
			ExcludeArchived: true,
			Limit:           conversationPageLimit,
			Types:           types,
		})
	})
}

func (c *Client) fetchJoinedConversationPages(ctx context.Context, types []string) ([]slack.Channel, error) {
	sc := c.apiClient()
	if sc == nil {
		return nil, errNotConnected
	}

	return c.paginateConversations(ctx, func(ctx context.Context, cursor string) ([]slack.Channel, string, error) {
		return sc.GetConversationsForUserContext(ctx, &slack.GetConversationsForUserParameters{
			Cursor:          cursor,
			ExcludeArchived: true,
			Limit:           conversationPageLimit,
			Types:           types,
		})
	})
}

func (c *Client) RefreshConversations() ([]slack.Channel, error) {
	return c.RefreshConversationsContext(context.Background())
}

func (c *Client) RefreshConversationsContext(ctx context.Context) ([]slack.Channel, error) {
	return c.refreshConversations(ctx)
}

func (c *Client) refreshConversations(ctx context.Context) ([]slack.Channel, error) {
	if c.apiClient() == nil {
		return nil, nil
	}

	if c.LazyPublicChannels {
		return c.refreshJoinedConversations(ctx)
	}

	return c.refreshAllConversations(ctx)
}

func (c *Client) refreshAllConversations(ctx context.Context) ([]slack.Channel, error) {
	//nolint:goconst
	channels, err := c.fetchConversationPages(ctx, []string{convTypePublicChannel, "private_channel", "mpim"})
	if err != nil {
		c.logger.Error("GetConversations", c.redactErr(err))
	}

	// Fetch 1-on-1 DMs separately so tokens lacking im:read still load channels.
	ims, imErr := c.fetchConversationPages(ctx, []string{"im"})
	if imErr != nil {
		c.debugErr("GetConversations(im)", imErr)
	} else {
		channels = append(channels, ims...)
	}

	if ctx.Err() != nil || (err != nil && len(channels) == 0) {
		return c.cachedChannelsSnapshot(), cmp.Or(ctx.Err(), err)
	}

	c.enrichConversationLatest(ctx, channels)

	c.Lock()
	for _, ch := range channels {
		if ch.ID == "" {
			continue
		}

		if ch.Name != "" && !ch.IsIM {
			c.channels[ch.ID] = "#" + ch.Name
		}

		if ch.IsIM && ch.User != "" {
			c.dmChannels[ch.User] = ch.ID
		}

		c.channelData[ch.ID] = ch
		c.joinedChannels[ch.ID] = isActiveConversation(ch)
	}

	if err == nil {
		c.publicChannelsSynced = true
		c.channelsFetchedAt = time.Now().Unix()
	}

	result := channels
	if err != nil {
		result = make([]slack.Channel, 0, len(c.channelData))
		for _, ch := range c.channelData {
			result = append(result, ch)
		}
	}

	c.Unlock()

	c.logChannelsSummary(channels, err == nil)

	return result, err
}

func (c *Client) teamLogSuffix() string {
	c.RLock()
	info := c.info
	c.RUnlock()

	if info != nil && info.Team != nil && info.Team.Name != "" {
		return " in team " + c.redactTeam(info.Team.Name)
	}

	return ""
}

func (c *Client) logChannelsSummary(channels []slack.Channel, includePublic bool) {
	var joinedChannels, directMessages, publicCount int

	for _, ch := range channels {
		if ch.ID == "" {
			continue
		}

		if isActiveConversation(ch) {
			if ch.IsIM || ch.IsMpIM {
				directMessages++
			} else {
				joinedChannels++
			}
		} else if includePublic && !ch.IsIM && !ch.IsMpIM && !ch.IsPrivate && !ch.IsGroup {
			publicCount++
		}
	}

	logf := c.logger.Debugf
	if c.initialChannelsLogged.CompareAndSwap(false, true) {
		logf = c.logger.Infof
	}

	suffix := c.teamLogSuffix()
	logf("found %d channels for user (%d channels, %d DMs/GMs)%s",
		joinedChannels+directMessages, joinedChannels, directMessages, suffix)

	if includePublic {
		logf("found %d public channels%s", publicCount, suffix)
	}
}

func isMissingIMScopeError(err error) bool {
	slackErr, ok := errors.AsType[slack.SlackErrorResponse](err)
	if !ok {
		return false
	}

	switch slackErr.Err {
	case "missing_scope", "invalid_arguments", "invalid_types", "unknown_type":
		return true
	default:
		return false
	}
}

func (c *Client) cachedChannelsSnapshot() []slack.Channel {
	c.RLock()

	snapshot := make([]slack.Channel, 0, len(c.channelData))
	for _, ch := range c.channelData {
		snapshot = append(snapshot, ch)
	}

	c.RUnlock()

	return snapshot
}

func (c *Client) refreshJoinedConversations(ctx context.Context) ([]slack.Channel, error) {
	reconcileNonIM := true
	reconcileIM := true

	channels, err := c.fetchJoinedConversationPages(ctx, []string{convTypePublicChannel, "private_channel", "mpim", "im"})
	if err != nil {
		reconcileIM = false

		if ctx.Err() == nil && isMissingIMScopeError(err) {
			// Fall back to non-IM types so tokens lacking im:read still load channels.
			c.debugErrSuffix("GetConversationsForUser(all)", err, "; retrying without im")

			channels, err = c.fetchJoinedConversationPages(ctx, []string{convTypePublicChannel, "private_channel", "mpim"})
		}

		if err != nil {
			reconcileNonIM = false

			if ctx.Err() == nil {
				c.logger.Error("GetConversationsForUser", c.redactErr(err))
			}
		}
	}

	if ctx.Err() != nil || (!reconcileNonIM && !reconcileIM && len(channels) == 0) {
		return c.cachedChannelsSnapshot(), cmp.Or(ctx.Err(), err)
	}

	// users.conversations omits is_member on some responses; every non-IM
	// channel returned for the authenticated user is joined.
	for i := range channels {
		if !channels[i].IsIM {
			channels[i].IsMember = true
		}
	}

	c.enrichConversationLatest(ctx, channels)

	snapshot := c.applyJoinedConversations(channels, reconcileNonIM, reconcileIM)
	c.logChannelsSummary(channels, false)

	return snapshot, err
}

func (c *Client) applyJoinedConversations(channels []slack.Channel, reconcileNonIM, reconcileIM bool) []slack.Channel {
	seenNonIM, seenIM := collectSeenConversationIDs(channels)

	c.Lock()
	c.reconcileJoinedMembershipLocked(seenNonIM, seenIM, reconcileNonIM, reconcileIM)

	for _, ch := range channels {
		if ch.ID == "" {
			continue
		}

		if ch.Name != "" && !ch.IsIM {
			c.channels[ch.ID] = "#" + ch.Name
		}

		if ch.IsIM && ch.User != "" {
			c.dmChannels[ch.User] = ch.ID
		}

		c.channelData[ch.ID] = ch
		c.joinedChannels[ch.ID] = isActiveConversation(ch)
	}

	if reconcileNonIM || reconcileIM {
		c.channelsFetchedAt = time.Now().Unix()
	}

	snapshot := make([]slack.Channel, 0, len(c.channelData))
	for _, ch := range c.channelData {
		snapshot = append(snapshot, ch)
	}

	c.Unlock()

	return snapshot
}

func collectSeenConversationIDs(channels []slack.Channel) (map[string]struct{}, map[string]struct{}) {
	seenNonIM := make(map[string]struct{}, len(channels))
	seenIM := make(map[string]struct{})

	for _, ch := range channels {
		if ch.ID == "" {
			continue
		}

		if ch.IsIM {
			seenIM[ch.ID] = struct{}{}
		} else {
			seenNonIM[ch.ID] = struct{}{}
		}
	}

	return seenNonIM, seenIM
}

func (c *Client) reconcileJoinedMembershipLocked(seenNonIM, seenIM map[string]struct{}, reconcileNonIM, reconcileIM bool) {
	for id, joined := range c.joinedChannels {
		if !joined {
			continue
		}

		ch, hasCh := c.channelData[id]
		isIM := (hasCh && ch.IsIM) || strings.HasPrefix(id, "D")

		if isIM {
			if !reconcileIM {
				continue
			}

			if _, ok := seenIM[id]; !ok {
				c.joinedChannels[id] = false
			}

			continue
		}

		if !reconcileNonIM {
			continue
		}

		if _, ok := seenNonIM[id]; ok {
			continue
		}

		c.joinedChannels[id] = false

		if hasCh {
			ch.IsMember = false
			c.channelData[id] = ch
		}
	}
}

// EnsurePublicChannels populates the local channel cache with workspace public
// channels if they have not been synced yet. Already-synced caches return
// immediately so subsequent /LIST calls reuse in-memory state (kept up to date
// by RTM lifecycle events).
func (c *Client) EnsurePublicChannels(ctx context.Context) error {
	c.RLock()
	synced := c.publicChannelsSynced
	sc := c.sc
	c.RUnlock()

	if synced || sc == nil {
		return nil
	}

	c.publicChannelsMu.Lock()
	defer c.publicChannelsMu.Unlock()

	c.RLock()
	synced = c.publicChannelsSynced
	sc = c.sc
	c.RUnlock()

	if synced || sc == nil {
		return nil
	}

	channels, err := c.fetchConversationPages(ctx, []string{convTypePublicChannel})
	if err != nil {
		return err
	}

	c.mergePublicChannels(channels)
	c.logger.Infof("found %d public channels%s", len(channels), c.teamLogSuffix())

	return nil
}

func (c *Client) mergePublicChannels(channels []slack.Channel) {
	c.Lock()
	for _, ch := range channels {
		if ch.ID == "" {
			continue
		}

		if ch.Name != "" && !ch.IsIM {
			c.channels[ch.ID] = "#" + ch.Name
		}

		if existing, ok := c.channelData[ch.ID]; ok {
			if ch.Latest == nil && existing.Latest != nil {
				ch.Latest = existing.Latest
			}

			if ch.LastRead == "" && existing.LastRead != "" {
				ch.LastRead = existing.LastRead
			}

			if c.joinedChannels[ch.ID] {
				ch.IsMember = true
			}
		}

		c.channelData[ch.ID] = ch
		if _, known := c.joinedChannels[ch.ID]; !known {
			c.joinedChannels[ch.ID] = isActiveConversation(ch)
		}
	}

	c.publicChannelsSynced = true
	c.Unlock()
}

func (c *Client) GetChannels() []slack.Channel {
	return c.GetChannelsContext(context.Background())
}

func (c *Client) GetChannelsContext(ctx context.Context) []slack.Channel {
	var channels []slack.Channel

	conversations, _ := c.GetConversationsContext(ctx)
	for _, mmchannel := range conversations {
		if !isActiveConversation(mmchannel) {
			continue
		}

		channels = append(channels, mmchannel)
	}

	return channels
}

// GetChannelLatestTS returns the cached latest message timestamp for channelID
// (populated from client.counts or conversation metadata), or ("", false) when
// no latest timestamp is known.
func (c *Client) GetChannelLatestTS(channelID string) (string, bool) {
	upperID := strings.ToUpper(channelID)

	c.RLock()
	ch, ok := c.channelData[upperID]
	c.RUnlock()

	if !ok || ch.Latest == nil || ch.Latest.Timestamp == "" {
		return "", false
	}

	return ch.Latest.Timestamp, true
}

func (c *Client) LeaveChannel(channelID string) error {
	return c.LeaveChannelContext(context.Background(), channelID)
}

const (
	slackErrNotInChannel    = "not_in_channel"
	slackErrChannelNotFound = "channel_not_found"
)

func isNotInChannelCode(code string) bool {
	return code == slackErrNotInChannel || code == slackErrChannelNotFound
}

func isSlackNotInChannelError(err error) bool {
	if slackErr, ok := errors.AsType[slack.SlackErrorResponse](err); ok {
		return isNotInChannelCode(slackErr.Err)
	}

	slackErrPtr, ok := errors.AsType[*slack.SlackErrorResponse](err)

	return ok && slackErrPtr != nil && isNotInChannelCode(slackErrPtr.Err)
}

func (c *Client) restoreChannelMembershipLocked(upperID string, hadJoined, wasJoined, hasCh, prevIsMember, prevIsOpen bool) {
	if hadJoined {
		c.joinedChannels[upperID] = wasJoined
	} else {
		delete(c.joinedChannels, upperID)
	}

	if hasCh {
		if ch, ok := c.channelData[upperID]; ok {
			ch.IsMember = prevIsMember
			ch.IsOpen = prevIsOpen
			c.channelData[upperID] = ch
		}
	}
}

func (c *Client) LeaveChannelContext(ctx context.Context, channelID string) error {
	sc := c.apiClient()
	if sc == nil {
		return errNotConnected
	}

	upperID := normalizeChannelID(channelID)
	if upperID == "" {
		return errors.New("slackclient: empty channel ID")
	}

	c.Lock()
	wasJoined, hadJoined := c.joinedChannels[upperID]
	c.joinedChannels[upperID] = false

	var (
		prevIsMember bool
		prevIsOpen   bool
		hasCh        bool
	)

	if ch, ok := c.channelData[upperID]; ok {
		hasCh = true
		prevIsMember = ch.IsMember
		prevIsOpen = ch.IsOpen
		ch.IsMember = false

		if ch.IsIM {
			ch.IsOpen = false
		}

		c.channelData[upperID] = ch
	}

	c.Unlock()

	_, err := sc.LeaveConversationContext(ctx, upperID)
	if err != nil && !isSlackNotInChannelError(err) {
		c.Lock()
		if c.sc == sc {
			c.restoreChannelMembershipLocked(upperID, hadJoined, wasJoined, hasCh, prevIsMember, prevIsOpen)
		}
		c.Unlock()
	}

	return err
}

func (c *Client) Kick(channelID, username string) error {
	return c.KickContext(context.Background(), channelID, username)
}

func (c *Client) KickContext(ctx context.Context, channelID, username string) error {
	sc := c.apiClient()
	if sc == nil {
		return errNotConnected
	}

	return sc.KickUserFromConversationContext(ctx, strings.ToUpper(channelID), username)
}

func (c *Client) Topic(channelID string) string {
	return c.TopicContext(context.Background(), channelID)
}

func (c *Client) TopicContext(ctx context.Context, channelID string) string {
	upperID := normalizeChannelID(channelID)
	if upperID == "" {
		return ""
	}

	now := time.Now().Unix()
	ttl := int64(channelsCacheTTL.Seconds())

	c.RLock()
	ch, ok := c.channelData[upperID]
	topicAt := c.topicFetchedAt[upperID]
	fresh := (c.channelsFetchedAt > 0 && now-c.channelsFetchedAt < ttl) || (topicAt > 0 && now-topicAt < ttl)
	c.RUnlock()

	if ok && fresh {
		return ch.Topic.Value
	}

	sc := c.apiClient()
	if sc == nil {
		return ""
	}

	info, err := sc.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{
		ChannelID: upperID,
	})
	if err != nil {
		c.logger.Errorf("error getting topic of %s: %s", channelID, c.redactErr(err))
		return ""
	}

	if info != nil {
		c.cacheChannel(*info)
		c.Lock()
		if c.topicFetchedAt == nil {
			c.topicFetchedAt = make(map[string]int64)
		}

		c.topicFetchedAt[upperID] = time.Now().Unix()
		c.Unlock()

		return info.Topic.Value
	}

	return ""
}

func (c *Client) UpdateTopic(channelID, text string) {
	upperID := normalizeChannelID(channelID)
	if upperID == "" {
		return
	}

	c.Lock()
	if ch, ok := c.channelData[upperID]; ok {
		ch.Topic.Value = text
		c.channelData[upperID] = ch

		if c.topicFetchedAt == nil {
			c.topicFetchedAt = make(map[string]int64)
		}

		c.topicFetchedAt[upperID] = time.Now().Unix()
	}
	c.Unlock()
}

func (c *Client) SetTopic(channelID, text string) error {
	return c.SetTopicContext(context.Background(), channelID, text)
}

func (c *Client) SetTopicContext(ctx context.Context, channelID, text string) error {
	sc := c.apiClient()
	if sc == nil {
		return errNotConnected
	}

	upperID := strings.ToUpper(channelID)

	_, err := sc.SetTopicOfConversationContext(ctx, upperID, text)
	if err == nil {
		c.UpdateTopic(upperID, text)
	}

	return err
}

func (c *Client) GetChannelName(channelID string) string {
	return c.GetChannelNameContext(context.Background(), channelID)
}

func (c *Client) GetChannelNameContext(ctx context.Context, channelID string) string {
	if channelID == "" || strings.HasPrefix(channelID, "&") || strings.HasPrefix(channelID, "#") {
		return channelID
	}

	c.RLock()

	if name, ok := c.channels[channelID]; ok {
		c.RUnlock()
		return name
	}

	if ch, ok := c.channelData[channelID]; ok && (ch.IsIM || ch.Name == "") {
		c.RUnlock()
		return channelID
	}

	c.RUnlock()

	sc := c.apiClient()
	if strings.HasPrefix(strings.ToUpper(channelID), "D") || sc == nil {
		return channelID
	}

	info, err := sc.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{
		ChannelID: channelID,
	})
	if err != nil || info == nil {
		return channelID
	}

	c.cacheChannel(*info)

	if info.IsIM || info.Name == "" {
		return channelID
	}

	return "#" + info.Name
}

func (c *Client) CreateChannel(ctx context.Context, name string, isPrivate bool) (*slack.Channel, error) {
	sc := c.apiClient()
	if sc == nil {
		return nil, errNotConnected
	}

	ch, err := sc.CreateConversationContext(ctx, slack.CreateConversationParams{
		ChannelName: name,
		IsPrivate:   isPrivate,
	})
	if err != nil {
		return nil, err
	}

	ch.IsMember = true
	c.cacheChannel(*ch)

	return ch, nil
}

// GetCachedChannelName returns the cached IRC channel name (with leading '#')
// for channelID without triggering any network requests.
func (c *Client) GetCachedChannelName(channelID string) string {
	if channelID == "" {
		return ""
	}

	c.RLock()
	defer c.RUnlock()

	if name := c.channels[channelID]; name != "" {
		return name
	}

	return c.channels[normalizeChannelID(channelID)]
}

// GetCachedChannelID resolves a channel ID or name from the local cache without
// triggering any network requests.
func (c *Client) GetCachedChannelID(name string) string {
	trimmed := strings.TrimSpace(name)
	clean, explicitChannel := strings.CutPrefix(trimmed, "#")

	if clean == "" {
		return ""
	}

	target := "#" + clean
	upper := strings.ToUpper(clean)

	c.RLock()
	defer c.RUnlock()

	if _, ok := c.channels[upper]; ok {
		return upper
	}

	if ch, ok := c.channelData[upper]; ok && (!explicitChannel || (!ch.IsIM && !strings.HasPrefix(upper, "D"))) {
		return upper
	}

	for id, chName := range c.channels {
		if strings.EqualFold(chName, target) {
			return id
		}
	}

	return ""
}

func buildEdgeChannelSearchPayload(token, cleanName string) ([]byte, error) {
	payload := struct {
		Token           string `json:"token"`
		Query           string `json:"query"`
		Count           int    `json:"count"`
		Fuzz            int    `json:"fuzz"`
		CheckMembership bool   `json:"check_membership"`
	}{
		Token:           token,
		Query:           cleanName,
		Count:           edgeChannelsSearchMax,
		Fuzz:            0,
		CheckMembership: true,
	}

	return json.Marshal(payload)
}

// searchEdgeChannelID resolves an unjoined channel name via Slack's edgeapi
// channels/search endpoint for xoxc- cookie sessions, caching the matched
// channel on exact hit.
func (c *Client) searchEdgeChannelID(ctx context.Context, cleanName string) string {
	c.RLock()
	hc := c.httpClient
	token := c.token
	c.RUnlock()

	teamID := c.teamID()
	if hc == nil || hc.cookie == "" || !strings.HasPrefix(token, "xoxc-") || teamID == "" || cleanName == "" {
		return ""
	}

	reqBody, err := buildEdgeChannelSearchPayload(token, cleanName)
	if err != nil {
		return ""
	}

	reqCtx, cancel := context.WithTimeout(ctx, edgeChannelsTimeout)
	defer cancel()

	endpoint := edgeAPIUsersPrefix + teamID + "/channels/search"

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return ""
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := hc.Do(req)
	if err != nil {
		if c.debugEnabled() {
			c.logger.Debugf("edgeapi channels/search: %s", c.redactErr(err))
		}

		return ""
	}

	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return ""
	}

	if resp.StatusCode != http.StatusOK {
		c.logger.Debugf("edgeapi channels/search: HTTP %d", resp.StatusCode)

		return ""
	}

	ch, ok := c.parseEdgeChannelSearchMatch(body, cleanName)
	if !ok {
		return ""
	}

	c.cacheChannel(ch)

	return ch.ID
}

func (c *Client) parseEdgeChannelSearchMatch(body []byte, cleanName string) (slack.Channel, bool) {
	var parsed struct {
		Results  []slack.Channel `json:"results"`
		Channels []slack.Channel `json:"channels"`
	}

	err := json.Unmarshal(body, &parsed)
	if err != nil {
		if c.debugEnabled() {
			c.logger.Debugf("edgeapi channels/search decode: %s", c.redactErr(err))
		}

		return slack.Channel{}, false
	}

	candidates := parsed.Results
	if len(candidates) == 0 {
		candidates = parsed.Channels
	}

	for _, ch := range candidates {
		if ch.ID == "" || ch.IsArchived {
			continue
		}

		if strings.EqualFold(ch.Name, cleanName) || strings.EqualFold(ch.NameNormalized, cleanName) {
			return ch, true
		}
	}

	return slack.Channel{}, false
}

func (c *Client) GetChannelID(ctx context.Context, name string) string {
	if id := c.GetCachedChannelID(name); id != "" {
		return id
	}

	trimmed := strings.TrimSpace(name)
	clean, explicitChannel := strings.CutPrefix(trimmed, "#")

	if clean == "" {
		return ""
	}

	c.RLock()
	sc := c.sc
	fetchedAt := c.channelsFetchedAt
	publicSynced := c.publicChannelsSynced
	lazy := c.LazyPublicChannels
	c.RUnlock()

	if sc == nil {
		return ""
	}

	if !lazy || fetchedAt == 0 {
		channels, _ := c.getConversations(ctx)
		for _, ch := range channels {
			if explicitChannel && ch.IsIM {
				continue
			}

			if strings.EqualFold(ch.Name, clean) {
				return ch.ID
			}
		}

		if !lazy {
			return ""
		}
	}

	if !publicSynced {
		if chID := c.searchEdgeChannelID(ctx, clean); chID != "" {
			return chID
		}

		err := c.EnsurePublicChannels(ctx)
		if err == nil {
			if explicitChannel {
				return c.GetCachedChannelID("#" + clean)
			}

			return c.GetCachedChannelID(clean)
		}
	}

	return ""
}

func isSlackChannelNotFoundError(err error) bool {
	slackErr, ok := errors.AsType[slack.SlackErrorResponse](err)

	return ok && slackErr.Err == slackErrChannelNotFound
}

func (c *Client) GetConversationInfo(ctx context.Context, channelID string) (*slack.Channel, error) {
	upperID := normalizeChannelID(channelID)
	if upperID == "" {
		return nil, errors.New("slackclient: empty channel ID")
	}

	sc := c.apiClient()
	if sc == nil {
		return nil, errNotConnected
	}

	info, err := sc.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{
		ChannelID: upperID,
	})
	if err != nil {
		if isSlackChannelNotFoundError(err) {
			c.SetChannelJoined(upperID, false)
		}

		return nil, err
	}

	if info != nil {
		c.cacheChannel(*info)
	}

	return info, nil
}

func (c *Client) MarkConversation(ctx context.Context, channelID, ts string) error {
	sc := c.apiClient()
	if sc == nil {
		return errNotConnected
	}

	return sc.MarkConversationContext(ctx, channelID, ts)
}

func (c *Client) resolveChannelUsersContext(ctx context.Context, members []string) []*slack.User {
	selfID := c.UserID()

	users, missing := c.cachedChannelUsers(members, selfID)
	if len(missing) == 0 {
		return users
	}

	if c.isCookieSession() {
		edgeCtx, cancel := context.WithTimeout(ctx, edgeUsersTimeout)
		c.fetchEdgeUsersInfo(edgeCtx, missing)
		cancel()

		users, missing = c.cachedChannelUsers(members, selfID)
	}

	// Avoid firing N sequential users.info calls while background users.list
	// is still running; missing passive members will be backfilled once loaded.
	if len(missing) == 0 || !c.usersLoaded.Load() {
		return users
	}

	for _, uid := range missing {
		if ctx.Err() != nil {
			break
		}

		if u := c.GetUserContext(ctx, uid); u != nil {
			users = append(users, u)
		}
	}

	return users
}

func (c *Client) cachedChannelUsers(members []string, selfID string) ([]*slack.User, []string) {
	users := make([]*slack.User, 0, len(members))

	var missing []string

	c.RLock()
	defer c.RUnlock()

	for _, uid := range members {
		if uid == "" || (selfID != "" && selfID == uid) {
			continue
		}

		if u, ok := c.users[uid]; ok {
			cp := u
			users = append(users, &cp)
		} else {
			missing = append(missing, uid)
		}
	}

	return users, missing
}

func (c *Client) fetchChannelMembersContext(ctx context.Context, channelID string) ([]string, error) {
	sc := c.apiClient()
	if sc == nil {
		return nil, errNotConnected
	}

	const limit = 100

	params := slack.GetUsersInConversationParameters{
		ChannelID: channelID,
		Cursor:    "",
		Limit:     limit,
	}

	var allMembers []string

	for range maxPaginationPages {
		prevCursor := params.Cursor

		members, nextCursor, err := sc.GetUsersInConversationContext(ctx, &params)
		if err != nil {
			return nil, err
		}

		allMembers = append(allMembers, members...)

		if nextCursor == "" || nextCursor == prevCursor {
			break
		}

		params.Cursor = nextCursor
	}

	c.Lock()
	c.channelMembers[channelID] = channelMembersEntry{
		members:   slices.Clone(allMembers),
		fetchedAt: time.Now().Unix(),
	}
	c.Unlock()

	return allMembers, nil
}

func (c *Client) GetChannelUsers(channelID string) ([]*slack.User, error) {
	return c.GetChannelUsersContext(context.Background(), channelID)
}

func (c *Client) GetChannelUsersContext(ctx context.Context, channelID string) ([]*slack.User, error) {
	if channelID == "" {
		return nil, nil
	}

	now := time.Now().Unix()

	c.RLock()
	entry, hasMembers := c.channelMembers[channelID]
	_, hasChannel := c.channelData[channelID]
	c.RUnlock()

	sc := c.apiClient()

	if hasMembers && ((entry.fetchedAt > 0 && now-entry.fetchedAt < int64(channelMembersCacheTTL.Seconds())) || sc == nil) {
		return c.resolveChannelUsersContext(ctx, entry.members), nil
	}

	if sc == nil {
		return nil, nil
	}

	if !hasChannel {
		info, err := sc.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{
			ChannelID: channelID,
		})
		if err != nil {
			return nil, err
		}

		if info == nil {
			return nil, errors.New("Unknown channel seen (" + channelID + ")")
		}

		c.cacheChannel(*info)
	}

	allMembers, err := c.fetchChannelMembersContext(ctx, channelID)
	if err != nil {
		return nil, err
	}

	return c.resolveChannelUsersContext(ctx, allMembers), nil
}

func (c *Client) GetUsersInConversation(channelID string) ([]string, error) {
	return c.GetUsersInConversationContext(context.Background(), channelID)
}

func (c *Client) GetUsersInConversationContext(ctx context.Context, channelID string) ([]string, error) {
	sc := c.apiClient()
	if sc == nil {
		return nil, errNotConnected
	}

	members, _, err := sc.GetUsersInConversationContext(ctx, &slack.GetUsersInConversationParameters{
		ChannelID: channelID,
	})

	return members, err
}

func (c *Client) cachedDMOtherUserID(upperID, selfID string) (string, bool) {
	c.RLock()
	defer c.RUnlock()

	if uid, ok := c.cachedDMOtherPeerLocked(upperID, selfID); ok {
		return uid, true
	}

	if selfID != "" && c.isCachedSelfDMLocked(upperID, selfID) {
		return selfID, true
	}

	return "", false
}

func (c *Client) cachedDMOtherPeerLocked(upperID, selfID string) (string, bool) {
	if ch, ok := c.channelData[upperID]; ok && ch.User != "" && ch.User != selfID {
		return ch.User, true
	}

	for uid, dmChID := range c.dmChannels {
		if strings.EqualFold(dmChID, upperID) && uid != "" && uid != selfID {
			return uid, true
		}
	}

	if entry, ok := c.channelMembers[upperID]; ok {
		for _, m := range entry.members {
			if m != "" && m != selfID {
				return m, true
			}
		}
	}

	return "", false
}

func (c *Client) isCachedSelfDMLocked(upperID, selfID string) bool {
	if ch, ok := c.channelData[upperID]; ok && ch.User == selfID {
		return true
	}

	if dmChID, ok := c.dmChannels[selfID]; ok && strings.EqualFold(dmChID, upperID) {
		return true
	}

	if entry, ok := c.channelMembers[upperID]; ok && len(entry.members) == 1 && entry.members[0] == selfID {
		return true
	}

	return false
}

func (c *Client) CacheDMChannel(userID, channelID string) {
	if userID == "" || channelID == "" {
		return
	}

	c.Lock()
	c.dmChannels[userID] = strings.ToUpper(channelID)
	c.Unlock()
}

// GetCachedDMChannelID resolves an open DM channel ID for userID from local
// cache without triggering any network requests (such as conversations.open).
func (c *Client) GetCachedDMChannelID(userID string) string {
	upperUserID := strings.ToUpper(strings.TrimSpace(userID))
	if upperUserID == "" {
		return ""
	}

	c.RLock()
	defer c.RUnlock()

	if chID, ok := c.dmChannels[upperUserID]; ok && chID != "" {
		if joined, known := c.joinedChannels[chID]; !known || joined {
			return chID
		}
	}

	for id, ch := range c.channelData {
		if ch.IsIM && strings.EqualFold(ch.User, upperUserID) {
			if joined, known := c.joinedChannels[id]; !known || joined {
				return id
			}
		}
	}

	return ""
}

// GetCachedDMOtherUserID returns the peer user ID for a cached DM channel
// without performing any network requests.
func (c *Client) GetCachedDMOtherUserID(channelID, myUserID string) (string, bool) {
	upperID := strings.ToUpper(strings.TrimSpace(channelID))
	if !strings.HasPrefix(upperID, "D") {
		return "", false
	}

	selfID := myUserID
	if selfID == "" {
		selfID = c.UserID()
	}

	return c.cachedDMOtherUserID(upperID, selfID)
}

func (c *Client) GetDMOtherUserID(channelID, myUserID string) (string, bool) {
	return c.GetDMOtherUserIDContext(context.Background(), channelID, myUserID)
}

func (c *Client) GetDMOtherUserIDContext(ctx context.Context, channelID, myUserID string) (string, bool) {
	upperID := strings.ToUpper(strings.TrimSpace(channelID))
	if !strings.HasPrefix(upperID, "D") {
		return "", false
	}

	selfID := myUserID
	if selfID == "" {
		selfID = c.UserID()
	}

	if uid, ok := c.cachedDMOtherUserID(upperID, selfID); ok {
		return uid, true
	}

	sc := c.apiClient()
	if sc == nil {
		return "", false
	}

	info, err := sc.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{
		ChannelID: upperID,
	})
	if err == nil && info != nil {
		c.cacheChannel(*info)

		if info.User != "" {
			c.CacheDMChannel(info.User, upperID)
			return info.User, true
		}
	}

	members, err := c.GetUsersInConversationContext(ctx, upperID)
	if err != nil {
		return "", false
	}

	for _, m := range members {
		if m != "" && m != selfID {
			c.CacheDMChannel(m, upperID)
			return m, true
		}
	}

	if len(members) == 1 && members[0] != "" && members[0] == selfID {
		c.CacheDMChannel(selfID, upperID)
		return selfID, true
	}

	return "", false
}

func (c *Client) UpdateChannel(channelID, name string) {
	upperID := normalizeChannelID(channelID)
	if upperID == "" || name == "" {
		return
	}

	cleanName := strings.TrimPrefix(name, "#")
	isIM := strings.HasPrefix(upperID, "D")

	c.Lock()
	if !isIM {
		c.channels[upperID] = "#" + cleanName
	}

	ch, ok := c.channelData[upperID]
	if !ok {
		ch.ID = upperID
		ch.IsIM = isIM
		ch.IsGroup = strings.HasPrefix(upperID, "G")
		ch.IsPrivate = ch.IsGroup
		ch.IsMember = c.joinedChannels[upperID]
	}

	ch.Name = cleanName
	c.channelData[upperID] = ch
	c.Unlock()
}

func (c *Client) RemoveChannel(channelID string) {
	upperID := normalizeChannelID(channelID)
	if upperID == "" {
		return
	}

	c.Lock()
	delete(c.channels, upperID)
	delete(c.channelData, upperID)
	delete(c.joinedChannels, upperID)
	delete(c.channelMembers, upperID)
	delete(c.topicFetchedAt, upperID)

	for uid, dmID := range c.dmChannels {
		if strings.EqualFold(dmID, upperID) {
			delete(c.dmChannels, uid)
		}
	}
	c.Unlock()
}

func (c *Client) SetChannelJoined(channelID string, joined bool) {
	upperID := normalizeChannelID(channelID)
	if upperID == "" {
		return
	}

	c.Lock()
	c.joinedChannels[upperID] = joined

	if ch, ok := c.channelData[upperID]; ok {
		ch.IsMember = joined
		if ch.IsIM {
			ch.IsOpen = joined
		}

		c.channelData[upperID] = ch
	}
	c.Unlock()
}

func (c *Client) AddChannelMember(channelID, userID string) {
	upperID := normalizeChannelID(channelID)
	if upperID == "" || userID == "" {
		return
	}

	c.Lock()
	if entry, ok := c.channelMembers[upperID]; ok && !slices.Contains(entry.members, userID) {
		entry.members = append(entry.members, userID)
		c.channelMembers[upperID] = entry
	}

	delete(c.userChannels, userID)
	c.Unlock()
}

func (c *Client) RemoveChannelMember(channelID, userID string) {
	upperID := normalizeChannelID(channelID)
	if upperID == "" || userID == "" {
		return
	}

	c.Lock()
	if entry, ok := c.channelMembers[upperID]; ok {
		entry.members = slices.DeleteFunc(entry.members, func(id string) bool {
			return id == userID
		})
		c.channelMembers[upperID] = entry
	}

	delete(c.userChannels, userID)
	c.Unlock()
}

// GetChannelCount returns the number of active joined non-DM channels for the current user.
func (c *Client) GetChannelCount() int {
	c.RLock()
	defer c.RUnlock()

	count := 0

	for id, joined := range c.joinedChannels {
		if !joined {
			continue
		}

		if ch, ok := c.channelData[id]; ok {
			if ch.IsArchived || ch.IsIM {
				continue
			}
		}

		count++
	}

	return count
}

func (c *Client) InvalidateUserChannels(userID string) {
	c.Lock()
	if userID == "" {
		clear(c.userChannels)
	} else {
		delete(c.userChannels, userID)
	}
	c.Unlock()
}

func (c *Client) fetchUserPublicChannels(ctx context.Context, userID string) ([]slack.Channel, []string, error) {
	sc := c.apiClient()
	if sc == nil {
		return nil, nil, errNotConnected
	}

	params := slack.GetConversationsForUserParameters{
		UserID:          userID,
		Types:           []string{convTypePublicChannel},
		Limit:           conversationPageLimit,
		ExcludeArchived: true,
	}

	var (
		names  []string
		chMeta []slack.Channel
	)

	for range maxPaginationPages {
		prevCursor := params.Cursor

		channels, nextCursor, err := sc.GetConversationsForUserContext(ctx, &params)
		if err != nil {
			return nil, nil, err
		}

		for _, ch := range channels {
			if ch.Name != "" {
				names = append(names, ch.Name)
			}
		}

		chMeta = append(chMeta, channels...)

		if nextCursor == "" || nextCursor == prevCursor {
			break
		}

		params.Cursor = nextCursor
	}

	return chMeta, names, nil
}

func (c *Client) GetUserChannels(ctx context.Context, userID string) ([]string, error) {
	if userID == "" {
		return []string{}, nil
	}

	now := time.Now().Unix()

	c.RLock()
	entry, ok := c.userChannels[userID]
	c.RUnlock()

	if ok && entry.fetchedAt > 0 && now-entry.fetchedAt < int64(userChannelsCacheTTL.Seconds()) {
		return slices.Clone(entry.channels), nil
	}

	if c.apiClient() == nil {
		if ok {
			return slices.Clone(entry.channels), nil
		}

		return []string{}, nil
	}

	fetchCtx, cancel := context.WithTimeout(ctx, userChannelsTimeout)
	defer cancel()

	chMeta, names, err := c.fetchUserPublicChannels(fetchCtx, userID)
	if err != nil {
		if ok {
			return slices.Clone(entry.channels), nil
		}

		return nil, err
	}

	c.Lock()
	for _, ch := range chMeta {
		if ch.ID != "" && ch.Name != "" {
			c.channels[ch.ID] = "#" + ch.Name
		}
	}

	c.userChannels[userID] = userChannelsEntry{
		channels:  slices.Clone(names),
		fetchedAt: time.Now().Unix(),
	}
	c.Unlock()

	return names, nil
}
