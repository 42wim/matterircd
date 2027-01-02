package msteamsclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	teamsChannelSuffix     = "@thread.tacv2"
	teamsDMUnqSuffix       = "@unq.gbl.spaces"
	teamsGroupThreadSuffix = "@thread.v2"
	selfNotesConvID        = "48:notes"
	maxConversationPages   = 10
	conversationsPageSize  = 200
	maxCSALastPostLookups  = 20
	minEpochMillis         = int64(1_000_000_000_000)
)

type rawConversationsResponse struct {
	Conversations []rawConversation `json:"conversations"`
	Metadata      struct {
		BackwardLink string `json:"backwardLink"`
		SyncState    string `json:"syncState"`
	} `json:"_metadata"`
}

type rawConversation struct {
	ID               string `json:"id"`
	Type             string `json:"type"`
	Version          any    `json:"version"`
	ThreadProperties struct {
		Topic           string `json:"topic"`
		ThreadType      string `json:"threadType"`
		ProductThreadID string `json:"productThreadType"`
		SpaceThreadID   string `json:"spaceThreadTopic"`
		FixedRoster     string `json:"fixedRoster"`
		IsArchived      string `json:"isArchived"`
		MemberCount     string `json:"memberCount"`
	} `json:"threadProperties"`
	Properties struct {
		ConsumptionHorizon string `json:"consumptionhorizon"`
		ClearedAt          string `json:"clearedat"`
		EmptyRoom          string `json:"emptyroom"`
		OneOnOne           string `json:"oneOnOne"`
		IsFollowed         string `json:"isfollowed"`
	} `json:"properties"`
	LastMessage struct {
		ID                  string `json:"id"`
		OriginalArrivalTime string `json:"originalarrivaltime"`
		ComposeTime         string `json:"composetime"`
		From                string `json:"from"`
		IMDisplayName       string `json:"imdisplayname"`
	} `json:"lastMessage"`
	MemberProperties struct {
		Role string `json:"role"`
	} `json:"memberProperties"`
}

type rawCSATeamsResponse struct {
	Teams []rawCSATeam `json:"teams"`
	Chats []rawCSAChat `json:"chats"`
}

type rawCSATeam struct {
	ID          string          `json:"id"`
	DisplayName string          `json:"displayName"`
	Description string          `json:"description"`
	IsArchived  bool            `json:"isArchived"`
	Channels    []rawCSAChannel `json:"channels"`
}

type rawCSAChannel struct {
	ID                     string          `json:"id"`
	DisplayName            string          `json:"displayName"`
	Description            string          `json:"description"`
	IsGeneral              bool            `json:"isGeneral"`
	IsArchived             bool            `json:"isArchived"`
	MembershipType         string          `json:"membershipType"`
	LastMessageArrivalTime string          `json:"lastMessageArrivalTime"`
	LastMessageID          string          `json:"lastMessageId"`
	ConsumptionHorizon     string          `json:"consumptionHorizon"`
	Version                json.RawMessage `json:"version"`
	LastMessage            struct {
		ID                  string `json:"id"`
		OriginalArrivalTime string `json:"originalArrivalTime"`
		ComposeTime         string `json:"composeTime"`
	} `json:"lastMessage"`
}

type rawCSAChat struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Members []struct {
		MRI          string `json:"mri"`
		ObjectID     string `json:"objectId"`
		FriendlyName string `json:"friendlyName"`
	} `json:"members"`
}

type rawThreadResponse struct {
	ID         string `json:"id"`
	Properties struct {
		Topic      string `json:"topic"`
		ThreadType string `json:"threadType"`
	} `json:"properties"`
	Members []struct {
		ID           string `json:"id"`
		FriendlyName string `json:"friendlyName"`
		Role         string `json:"role"`
	} `json:"members"`
}

// IsTeamsChannel reports whether conversationID refers to a Teams channel
// (which uses ;messageid= sub-threading rather than flat chat quote replies).
func IsTeamsChannel(conversationID string) bool {
	return strings.HasSuffix(conversationID, teamsChannelSuffix)
}

// UpdateChannels refreshes Teams, channels, and chat conversations from
// chatsvc (and CSA for Work/School teams & channels) into UsersCache.
func (c *Client) UpdateChannels(ctx context.Context) error {
	ep := c.Endpoints()
	if ep.ChatService == "" {
		return errors.New("msteamsclient: not authenticated")
	}

	convs, convsComplete, err := c.fetchConversations(ctx, ep.ChatService)
	if err != nil {
		return err
	}

	teams, csaChans, csaMembers, csaComplete := c.fetchCSATeams(ctx, ep)

	c.Users.mu.Lock()
	c.updateTeamsLocked(teams, csaComplete)

	for id, ch := range convs {
		if csaCh, ok := csaChans[id]; ok {
			mergeCSAChannel(ch, csaCh)
		}

		c.preserveCachedMembersLocked(id, ch)
		c.Users.conversations[id] = ch
		c.Users.joinedChannels[id] = struct{}{}

		if ch.LastViewedAt > 0 {
			c.Users.channelLastViewedAt[id] = ch.LastViewedAt
		}

		if len(ch.Members) > 0 {
			c.setMembersLocked(id, ch.Members)
		}
	}

	needLastPost := c.mergeCSAChannelsLocked(convs, csaChans)
	c.reconcileRemovedChannelsLocked(convs, csaChans, convsComplete, csaComplete)

	for convID, members := range csaMembers {
		c.setMembersLocked(convID, members)

		if conv, ok := c.Users.conversations[convID]; ok && len(conv.Members) == 0 {
			conv.Members = members
			reclassifyConversation(conv)
		}
	}

	c.Users.lastUpdated.Store(time.Now().Unix())
	c.Users.mu.Unlock()

	c.hydrateCSALastPost(ctx, needLastPost)
	c.logChannelsSummary()

	c.logger.Debugf("Synced %d conversations (%d teams, %d CSA channels)", len(convs), len(teams), len(csaChans))

	return nil
}

func (c *Client) updateTeamsLocked(teams map[string]*Team, csaComplete bool) {
	if csaComplete {
		nextTeams := make(map[string]*Team, len(teams))
		for _, t := range teams {
			nextTeams[t.ID] = t
		}

		c.Users.teams = nextTeams

		return
	}

	for _, t := range teams {
		c.Users.teams[t.ID] = t
	}
}

func (c *Client) logChannelsSummary() {
	c.Users.mu.RLock()

	var joinedChannels, directMessages int

	for id := range c.Users.joinedChannels {
		ch, ok := c.Users.conversations[id]
		if !ok {
			continue
		}

		switch ch.Type {
		case ConversationDM, ConversationGroup, ConversationSelfNote:
			directMessages++
		default:
			joinedChannels++
		}
	}

	userCount := len(c.Users.users)

	c.Users.mu.RUnlock()

	if c.initialSyncLogged.CompareAndSwap(false, true) {
		c.logger.Infof("found %d channels for user (%d channels, %d DMs/GMs)",
			joinedChannels+directMessages, joinedChannels, directMessages)
		c.logger.Infof("found %d users", userCount)
	} else {
		c.logger.Debugf("found %d channels for user (%d channels, %d DMs/GMs)",
			joinedChannels+directMessages, joinedChannels, directMessages)
	}
}

func (c *Client) preserveCachedMembersLocked(id string, ch *Conversation) {
	if len(ch.Members) > 0 {
		return
	}

	if prev, ok := c.Users.conversations[id]; ok && len(prev.Members) > 0 {
		ch.Members = slices.Clone(prev.Members)
		reclassifyConversation(ch)
	}
}

func (c *Client) mergeCSAChannelsLocked(convs, csaChans map[string]*Conversation) []string {
	var needLastPost []string

	for id, ch := range csaChans {
		target := ch
		if existing, exists := c.Users.conversations[id]; exists {
			mergeCSAChannel(existing, ch)
			target = existing
		} else {
			c.Users.conversations[id] = ch
			c.Users.joinedChannels[id] = struct{}{}
		}

		if target.LastViewedAt > 0 {
			c.Users.channelLastViewedAt[id] = max(c.Users.channelLastViewedAt[id], target.LastViewedAt)
		}

		if _, inChatsvc := convs[id]; !inChatsvc && target.LastPostAt == 0 && !target.IsArchived {
			needLastPost = append(needLastPost, id)
		}
	}

	return needLastPost
}

func isRetainedChannel(id string, conv *Conversation, convs, csaChans map[string]*Conversation, csaComplete bool) bool {
	if _, ok := convs[id]; ok {
		return true
	}

	if _, ok := csaChans[id]; ok {
		return true
	}

	return conv != nil && conv.Type == ConversationChannel && !csaComplete
}

func (c *Client) removeConversationLocked(convID string) {
	delete(c.Users.joinedChannels, convID)
	delete(c.Users.conversations, convID)
	delete(c.Users.channelMembers, convID)
	delete(c.Users.channelAdmins, convID)
	delete(c.Users.channelLastViewedAt, convID)
}

func (c *Client) reconcileRemovedChannelsLocked(convs, csaChans map[string]*Conversation, convsComplete, csaComplete bool) {
	if !convsComplete {
		return
	}

	for id := range c.Users.joinedChannels {
		if !isRetainedChannel(id, c.Users.conversations[id], convs, csaChans, csaComplete) {
			delete(c.Users.joinedChannels, id)
		}
	}

	for id, conv := range c.Users.conversations {
		if !isRetainedChannel(id, conv, convs, csaChans, csaComplete) {
			c.removeConversationLocked(id)
		}
	}
}

func (c *Client) hydrateCSALastPost(ctx context.Context, convIDs []string) {
	if len(convIDs) == 0 {
		return
	}

	limit := min(len(convIDs), maxCSALastPostLookups)
	for i := range limit {
		if ctx.Err() != nil {
			return
		}

		convID := convIDs[i]

		msgs, err := c.GetMessages(ctx, convID, 1)
		if err != nil || len(msgs) == 0 || msgs[0] == nil || msgs[0].CreateAt <= 0 {
			continue
		}

		c.Users.mu.Lock()
		if conv, ok := c.Users.conversations[convID]; ok && msgs[0].CreateAt > conv.LastPostAt {
			conv.LastPostAt = msgs[0].CreateAt
		}
		c.Users.mu.Unlock()
	}
}

func (c *Client) fetchConversations(ctx context.Context, chatService string) (map[string]*Conversation, bool, error) {
	result := make(map[string]*Conversation)
	complete := true
	nextURL := fmt.Sprintf(
		"%s/v1/users/ME/conversations?view=msnp24Equivalent%%7CsupportsMessageProperties&pageSize=%d&targetType=Passport%%7CSkype%%7CLync%%7CThread%%7CPSTN%%7CAgent",
		chatService,
		conversationsPageSize,
	)

	for range maxConversationPages {
		if nextURL == "" {
			break
		}

		var resp rawConversationsResponse

		err := c.doJSON(ctx, http.MethodGet, nextURL, authSkypeToken, "", nil, &resp)
		if err != nil {
			normErr, fatal := c.fatalPaginationErr(ctx, err)
			if fatal || len(result) == 0 {
				return nil, false, fmt.Errorf("msteamsclient: list conversations: %w", normErr)
			}

			c.logger.Warnf("Partial conversation sync (%d loaded): %v", len(result), c.redactErr(normErr))

			complete = false

			break
		}

		for i := range resp.Conversations {
			raw := &resp.Conversations[i]
			if fromMRI := extractMRIFromURL(raw.LastMessage.From); fromMRI != "" && raw.LastMessage.IMDisplayName != "" {
				c.CacheUser(&User{MRI: fromMRI, DisplayName: raw.LastMessage.IMDisplayName})
			}

			conv := parseRawConversation(raw)
			if conv == nil {
				continue
			}

			result[conv.ID] = conv
		}

		if resp.Metadata.BackwardLink == "" || resp.Metadata.BackwardLink == nextURL || len(resp.Conversations) == 0 {
			nextURL = ""

			break
		}

		nextURL = resp.Metadata.BackwardLink
	}

	if nextURL != "" {
		complete = false
	}

	return result, complete, nil
}

func (c *Client) fetchCSATeams(ctx context.Context, ep RegionEndpoints) (map[string]*Team, map[string]*Conversation, map[string][]string, bool) {
	teams := make(map[string]*Team)
	channels := make(map[string]*Conversation)
	chatMembers := make(map[string][]string)

	if c.effectiveAccountType() == AccountPersonal {
		return teams, channels, chatMembers, true
	}

	if ep.ChatsvcAgg == "" {
		return teams, channels, chatMembers, false
	}

	csaURL := ep.ChatsvcAgg + "/api/v1/teams/users/me?isPrefetch=false&enableMembershipSummary=true"

	var resp rawCSATeamsResponse

	err := c.doJSON(ctx, http.MethodGet, csaURL, authSkypeAndBearer, ScopeChatsvcAgg, nil, &resp)
	if err != nil {
		if c.debugEnabled() {
			c.logger.Debugf("CSA teams/users/me sync skipped or unavailable: %v", c.redactErr(err))
		}

		return teams, channels, chatMembers, false
	}

	c.collectCSATeams(resp.Teams, teams, channels)
	c.collectCSAChatMembers(resp.Chats, chatMembers)

	return teams, channels, chatMembers, true
}

func (c *Client) collectCSATeams(rawTeams []rawCSATeam, teams map[string]*Team, channels map[string]*Conversation) {
	for i := range rawTeams {
		rt := &rawTeams[i]
		team := &Team{
			ID:          rt.ID,
			DisplayName: rt.DisplayName,
			Description: rt.Description,
		}

		for j := range rt.Channels {
			rc := &rt.Channels[j]
			conv := &Conversation{
				ID:           rc.ID,
				Type:         ConversationChannel,
				TeamID:       rt.ID,
				TeamName:     rt.DisplayName,
				DisplayName:  rc.DisplayName,
				Topic:        rc.Description,
				IsGeneral:    rc.IsGeneral,
				IsPrivate:    strings.EqualFold(rc.MembershipType, "private") || strings.EqualFold(rc.MembershipType, "shared"),
				IsArchived:   rc.IsArchived || rt.IsArchived,
				LastPostAt:   parseCSAChannelLastPost(rc),
				LastViewedAt: parseConsumptionHorizon(rc.ConsumptionHorizon),
			}

			team.Channels = append(team.Channels, conv)
			channels[conv.ID] = conv
		}

		teams[team.ID] = team
	}
}

func (c *Client) collectCSAChatMembers(rawChats []rawCSAChat, chatMembers map[string][]string) {
	for i := range rawChats {
		rc := &rawChats[i]
		if rc.ID == "" {
			continue
		}

		members := make([]string, 0, len(rc.Members))
		for _, m := range rc.Members {
			if m.MRI == "" {
				continue
			}

			members = append(members, m.MRI)

			if m.FriendlyName != "" {
				c.CacheUser(&User{
					MRI:         m.MRI,
					ObjectID:    m.ObjectID,
					DisplayName: m.FriendlyName,
				})
			}
		}

		if len(members) > 0 {
			chatMembers[rc.ID] = members
		}
	}
}

func isInternalPseudoConversation(convID string) bool {
	if strings.HasPrefix(convID, "48:") && convID != selfNotesConvID {
		return true
	}

	// Teams internal activity/mentions/followed-thread stream threads.
	return strings.HasPrefix(convID, "19:stream01_")
}

func parseRawConversation(rc *rawConversation) *Conversation {
	if rc.ID == "" {
		return nil
	}

	// Skip internal system/notification pseudo-conversations.
	if isInternalPseudoConversation(rc.ID) {
		return nil
	}

	conv := &Conversation{
		ID:           rc.ID,
		DisplayName:  strings.TrimSpace(rc.ThreadProperties.Topic),
		Topic:        strings.TrimSpace(rc.ThreadProperties.Topic),
		LastPostAt:   parseTeamsTimeMillis(rc.LastMessage.ComposeTime, rc.LastMessage.OriginalArrivalTime),
		LastViewedAt: parseConsumptionHorizon(rc.Properties.ConsumptionHorizon),
		IsArchived:   strings.EqualFold(rc.ThreadProperties.IsArchived, "true"),
	}

	if conv.DisplayName == "" && rc.ThreadProperties.SpaceThreadID != "" {
		conv.DisplayName = strings.TrimSpace(rc.ThreadProperties.SpaceThreadID)
	}

	classifyRawConversation(conv, rc)

	return conv
}

func classifyRawConversation(conv *Conversation, rc *rawConversation) {
	switch {
	case rc.ID == selfNotesConvID:
		conv.Type = ConversationSelfNote
		if conv.DisplayName == "" {
			conv.DisplayName = "You"
		}
	case IsTeamsChannel(rc.ID):
		conv.Type = ConversationChannel
	case strings.HasSuffix(rc.ID, teamsDMUnqSuffix):
		conv.Type = ConversationDM
		conv.Members = extractUnqDMMembers(rc.ID)
	case strings.EqualFold(rc.ThreadProperties.ThreadType, "meeting"):
		conv.Type = ConversationMeeting
	case strings.EqualFold(rc.Properties.OneOnOne, "true") || strings.EqualFold(rc.ThreadProperties.ProductThreadID, "OneToOne"):
		conv.Type = ConversationDM
	default:
		count, err := strconv.Atoi(rc.ThreadProperties.MemberCount)
		if err == nil && count == 2 && conv.Topic == "" {
			conv.Type = ConversationDM
		} else {
			conv.Type = ConversationGroup
		}
	}
}

func parseCSAChannelLastPost(rc *rawCSAChannel) int64 {
	if ts := parseTeamsTimeMillis(rc.LastMessage.ComposeTime, rc.LastMessage.OriginalArrivalTime); ts > 0 {
		return ts
	}

	if ts := parseTeamsTimeMillis(rc.LastMessageArrivalTime, rc.LastMessage.ID); ts > 0 {
		return ts
	}

	if ts := parseTeamsTimeMillis(rc.LastMessageID, ""); ts > 0 {
		return ts
	}

	return parseTeamsVersionMillis(rc.Version)
}

func parseTeamsVersionMillis(raw json.RawMessage) int64 {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0
	}

	if s[0] == '"' {
		var str string

		err := json.Unmarshal(raw, &str)
		if err != nil {
			return 0
		}

		s = strings.TrimSpace(str)
	}

	ms, err := strconv.ParseInt(s, 10, 64)
	if err != nil || ms < minEpochMillis {
		return 0
	}

	return ms
}

func mergeCSAChannel(dst, src *Conversation) {
	dst.Type = ConversationChannel
	dst.TeamID = src.TeamID
	dst.TeamName = src.TeamName
	dst.IsGeneral = src.IsGeneral
	dst.IsPrivate = src.IsPrivate
	dst.IsArchived = dst.IsArchived || src.IsArchived

	if src.DisplayName != "" {
		dst.DisplayName = src.DisplayName
	}

	if dst.Topic == "" && src.Topic != "" {
		dst.Topic = src.Topic
	}

	if src.LastPostAt > dst.LastPostAt {
		dst.LastPostAt = src.LastPostAt
	}

	if src.LastViewedAt > dst.LastViewedAt {
		dst.LastViewedAt = src.LastViewedAt
	}
}

func reclassifyConversation(conv *Conversation) {
	if conv.Type == ConversationGroup && conv.Topic == "" && len(conv.Members) == 2 && strings.HasSuffix(conv.ID, teamsGroupThreadSuffix) {
		conv.Type = ConversationDM
	}
}

// extractUnqDMMembers parses "19:<id1>_<id2>@unq.gbl.spaces" into two user MRIs.
func extractUnqDMMembers(convID string) []string {
	trimmed := strings.TrimPrefix(convID, "19:")
	trimmed = strings.TrimSuffix(trimmed, teamsDMUnqSuffix)

	left, right, ok := strings.Cut(trimmed, "_")
	if !ok || left == "" || right == "" {
		return nil
	}

	return []string{normalizeMemberID(left), normalizeMemberID(right)}
}

func normalizeMemberID(raw string) string {
	if strings.HasPrefix(raw, "8:") || strings.HasPrefix(raw, "28:") {
		return raw
	}

	return "8:orgid:" + raw
}

func parseConsumptionHorizon(raw string) int64 {
	if raw == "" {
		return 0
	}

	first, _, _ := strings.Cut(raw, ";")

	ms, err := strconv.ParseInt(strings.TrimSpace(first), 10, 64)
	if err != nil {
		return 0
	}

	return ms
}

func (c *Client) setMembersLocked(convID string, members []string) {
	set := make(map[string]struct{}, len(members))
	for _, m := range members {
		if m != "" {
			set[m] = struct{}{}
		}
	}

	c.Users.channelMembers[convID] = set
}

// GetChannels returns copies of all cached conversations and channels.
func (c *Client) GetChannels() []*Conversation {
	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	out := make([]*Conversation, 0, len(c.Users.conversations))
	for _, ch := range c.Users.conversations {
		cp := *ch
		cp.Members = slices.Clone(ch.Members)
		out = append(out, &cp)
	}

	return out
}

// GetChannel returns a copy of a single cached conversation by ID, or nil.
func (c *Client) GetChannel(channelID string) *Conversation {
	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	ch, ok := c.Users.conversations[channelID]
	if !ok {
		return nil
	}

	cp := *ch
	cp.Members = slices.Clone(ch.Members)

	return &cp
}

// GetUserChannelIDs returns the IDs of cached non-DM conversations containing
// mri without copying Conversation structs or member slices.
func (c *Client) GetUserChannelIDs(mri string) []string {
	if c == nil || c.Users == nil || mri == "" {
		return nil
	}

	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	var out []string

	for convID, conv := range c.Users.conversations {
		if conv == nil || conv.Type == ConversationDM || conv.Type == ConversationSelfNote {
			continue
		}

		if members, ok := c.Users.channelMembers[convID]; ok {
			if _, present := members[mri]; present {
				out = append(out, convID)
			}

			continue
		}

		if slices.Contains(conv.Members, mri) {
			out = append(out, convID)
		}
	}

	return out
}

// GetChannelName returns the display name/topic of a conversation, or its ID if unknown.
func (c *Client) GetChannelName(channelID string) string {
	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	if ch, ok := c.Users.conversations[channelID]; ok && ch.DisplayName != "" {
		return ch.DisplayName
	}

	return channelID
}

// GetTeams returns copies of all cached Teams.
func (c *Client) GetTeams() []*Team {
	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	out := make([]*Team, 0, len(c.Users.teams))
	for _, t := range c.Users.teams {
		cp := *t
		out = append(out, &cp)
	}

	return out
}

// GetTeamName returns the display name of teamID, or "" if unknown.
func (c *Client) GetTeamName(teamID string) string {
	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	if t, ok := c.Users.teams[teamID]; ok {
		return t.DisplayName
	}

	return ""
}

// GetChannelLastViewedAt returns the cached consumption horizon (epoch ms) for channelID.
func (c *Client) GetChannelLastViewedAt(channelID string) int64 {
	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	return c.Users.channelLastViewedAt[channelID]
}

// IsChannelMember reports whether the current user belongs to channelID.
func (c *Client) IsChannelMember(channelID string) bool {
	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	_, ok := c.Users.joinedChannels[channelID]

	return ok
}

// IsChannelAdmin reports whether mri has an Admin or Owner role in channelID.
func (c *Client) IsChannelAdmin(channelID, mri string) bool {
	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	admins, ok := c.Users.channelAdmins[channelID]
	if !ok {
		return false
	}

	_, isAdmin := admins[mri]

	return isAdmin
}

// GetChannelMembers returns the member MRIs of conversationID, fetching them
// from chatsvc if not already cached.
func (c *Client) GetChannelMembers(ctx context.Context, conversationID string) ([]string, error) {
	if members := c.cachedChannelMembers(conversationID); len(members) > 0 {
		return members, nil
	}

	if conversationID == selfNotesConvID {
		if me := c.Me(); me != nil {
			return []string{me.MRI}, nil
		}

		return nil, nil
	}

	ep := c.Endpoints()
	if ep.ChatService == "" {
		return nil, errors.New("msteamsclient: not authenticated")
	}

	threadURL := fmt.Sprintf("%s/v1/threads/%s?view=msnp24Equivalent", ep.ChatService, url.PathEscape(conversationID))

	var resp rawThreadResponse

	err := c.doJSON(ctx, http.MethodGet, threadURL, authSkypeToken, "", nil, &resp)
	if err != nil {
		return nil, fmt.Errorf("msteamsclient: get thread members for %s: %w", conversationID, err)
	}

	members := make([]string, 0, len(resp.Members))
	admins := make([]string, 0)

	for _, m := range resp.Members {
		if !isUserMRI(m.ID) {
			continue
		}

		members = append(members, m.ID)

		if strings.EqualFold(m.Role, "admin") || strings.EqualFold(m.Role, "owner") {
			admins = append(admins, m.ID)
		}

		if m.FriendlyName != "" {
			c.CacheUser(&User{
				MRI:         m.ID,
				DisplayName: m.FriendlyName,
			})
		}
	}

	c.updateThreadMembersCache(conversationID, members, admins, resp.Properties.Topic)

	return members, nil
}

func (c *Client) cachedChannelMembers(conversationID string) []string {
	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	set, ok := c.Users.channelMembers[conversationID]
	if !ok || len(set) == 0 {
		return nil
	}

	members := make([]string, 0, len(set))
	for m := range set {
		members = append(members, m)
	}

	return members
}

func (c *Client) updateThreadMembersCache(conversationID string, members, admins []string, topic string) {
	c.Users.mu.Lock()
	defer c.Users.mu.Unlock()

	c.setMembersLocked(conversationID, members)

	if len(admins) > 0 {
		adminSet := make(map[string]struct{}, len(admins))
		for _, a := range admins {
			adminSet[a] = struct{}{}
		}

		c.Users.channelAdmins[conversationID] = adminSet
	} else {
		delete(c.Users.channelAdmins, conversationID)
	}

	if conv, ok := c.Users.conversations[conversationID]; ok {
		conv.Members = slices.Clone(members)
		if conv.Topic == "" && topic != "" {
			conv.Topic = topic
			if conv.Type != ConversationChannel {
				conv.DisplayName = topic
			}
		}

		reclassifyConversation(conv)
	}
}

// GetDMConversationID returns the cached 1:1 DM conversation ID with otherMRI, or "".
func (c *Client) GetDMConversationID(otherMRI string) string {
	me := c.Me()

	myMRI := ""
	if me != nil {
		myMRI = me.MRI
	}

	if otherMRI == myMRI && myMRI != "" {
		return selfNotesConvID
	}

	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	for _, conv := range c.Users.conversations {
		if conv.Type != ConversationDM {
			continue
		}

		if slices.Contains(conv.Members, otherMRI) {
			return conv.ID
		}
	}

	return ""
}

// GetOrCreateDM returns an existing 1:1 DM conversation ID with otherMRI, or
// creates a new 1:1 chat thread via chatsvc.
func (c *Client) GetOrCreateDM(ctx context.Context, otherMRI string) (string, error) {
	if existing := c.GetDMConversationID(otherMRI); existing != "" {
		return existing, nil
	}

	me := c.Me()
	if me == nil || me.MRI == "" {
		return "", errors.New("msteamsclient: current user MRI unknown")
	}

	conv, err := c.createThread(ctx, []string{me.MRI, otherMRI}, "", true)
	if err != nil {
		return "", err
	}

	return conv.ID, nil
}

// CreateGroupChat creates a new group chat thread with memberMRIs and an optional topic.
func (c *Client) CreateGroupChat(ctx context.Context, memberMRIs []string, topic string) (*Conversation, error) {
	me := c.Me()
	if me == nil || me.MRI == "" {
		return nil, errors.New("msteamsclient: current user MRI unknown")
	}

	members := make([]string, 0, len(memberMRIs)+1)
	members = append(members, me.MRI)

	for _, mri := range memberMRIs {
		if mri != "" && !slices.Contains(members, mri) {
			members = append(members, mri)
		}
	}

	return c.createThread(ctx, members, topic, false)
}

func (c *Client) createThread(ctx context.Context, memberMRIs []string, topic string, oneOnOne bool) (*Conversation, error) {
	ep := c.Endpoints()
	if ep.ChatService == "" {
		return nil, errors.New("msteamsclient: not authenticated")
	}

	payload := buildCreateThreadPayload(memberMRIs, topic, oneOnOne)
	reqURL := ep.ChatService + "/v1/threads"

	existing := c.conversationIDSet()

	var resp struct {
		ID string `json:"id"`
	}

	err := c.doJSON(ctx, http.MethodPost, reqURL, authSkypeToken, "", payload, &resp)
	if err != nil {
		return nil, fmt.Errorf("msteamsclient: create thread: %w", err)
	}

	if resp.ID == "" {
		_ = c.UpdateChannels(ctx)

		if oneOnOne && len(memberMRIs) == 2 {
			if id := c.GetDMConversationID(memberMRIs[1]); id != "" {
				return c.GetChannel(id), nil
			}
		}

		if created := c.findCreatedConversation(existing, topic); created != nil {
			return created, nil
		}

		return nil, errors.New("msteamsclient: create thread succeeded without returning a thread ID")
	}

	convType := ConversationGroup
	if oneOnOne {
		convType = ConversationDM
	}

	conv := &Conversation{
		ID:          resp.ID,
		Type:        convType,
		DisplayName: topic,
		Topic:       topic,
		Members:     slices.Clone(memberMRIs),
	}

	c.Users.mu.Lock()
	c.Users.conversations[conv.ID] = conv
	c.Users.joinedChannels[conv.ID] = struct{}{}
	c.setMembersLocked(conv.ID, memberMRIs)

	cp := *conv
	cp.Members = slices.Clone(conv.Members)
	c.Users.mu.Unlock()

	return &cp, nil
}

func (c *Client) conversationIDSet() map[string]struct{} {
	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	ids := make(map[string]struct{}, len(c.Users.conversations))
	for id := range c.Users.conversations {
		ids[id] = struct{}{}
	}

	return ids
}

func (c *Client) findCreatedConversation(existing map[string]struct{}, topic string) *Conversation {
	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	var fallback *Conversation

	for id, conv := range c.Users.conversations {
		if _, had := existing[id]; had {
			continue
		}

		cp := *conv
		cp.Members = slices.Clone(conv.Members)

		if topic != "" && strings.EqualFold(conv.Topic, topic) {
			return &cp
		}

		if fallback == nil {
			fallback = &cp
		}
	}

	return fallback
}

func isUserMRI(mri string) bool {
	return strings.HasPrefix(mri, "8:") || strings.HasPrefix(mri, "28:")
}

func buildCreateThreadPayload(memberMRIs []string, topic string, oneOnOne bool) map[string]any {
	type threadMember struct {
		ID   string `json:"id"`
		Role string `json:"role"`
	}

	members := make([]threadMember, 0, len(memberMRIs))
	for _, mri := range memberMRIs {
		members = append(members, threadMember{ID: mri, Role: "Admin"})
	}

	props := map[string]string{
		"threadType": "chat",
	}

	if oneOnOne {
		props["fixedRoster"] = "true"
		props["uniqueRosterThread"] = "true"
	}

	if topic != "" {
		props["topic"] = topic
	}

	return map[string]any{
		"members":    members,
		"properties": props,
	}
}

// AddChannelMember invites userMRI to conversationID.
func (c *Client) AddChannelMember(ctx context.Context, conversationID, userMRI string) error {
	ep := c.Endpoints()
	if ep.ChatService == "" {
		return errors.New("msteamsclient: not authenticated")
	}

	reqURL := fmt.Sprintf("%s/v1/threads/%s/members/%s", ep.ChatService, url.PathEscape(conversationID), url.PathEscape(userMRI))
	payload := map[string]string{"role": "Admin"}

	err := c.doJSON(ctx, http.MethodPut, reqURL, authSkypeToken, "", payload, nil)
	if err != nil {
		return fmt.Errorf("msteamsclient: add member %s to %s: %w", userMRI, conversationID, err)
	}

	c.Users.mu.Lock()
	if set, ok := c.Users.channelMembers[conversationID]; ok {
		set[userMRI] = struct{}{}
	}
	c.Users.mu.Unlock()

	return nil
}

// RemoveChannelMember removes userMRI from conversationID.
func (c *Client) RemoveChannelMember(ctx context.Context, conversationID, userMRI string) error {
	ep := c.Endpoints()
	if ep.ChatService == "" {
		return errors.New("msteamsclient: not authenticated")
	}

	reqURL := fmt.Sprintf("%s/v1/threads/%s/members/%s", ep.ChatService, url.PathEscape(conversationID), url.PathEscape(userMRI))

	err := c.doJSON(ctx, http.MethodDelete, reqURL, authSkypeToken, "", nil, nil)
	if err != nil {
		return fmt.Errorf("msteamsclient: remove member %s from %s: %w", userMRI, conversationID, err)
	}

	c.Users.mu.Lock()
	if set, ok := c.Users.channelMembers[conversationID]; ok {
		delete(set, userMRI)
	}

	if admins, ok := c.Users.channelAdmins[conversationID]; ok {
		delete(admins, userMRI)
	}

	if conv, ok := c.Users.conversations[conversationID]; ok {
		conv.Members = slices.DeleteFunc(conv.Members, func(m string) bool {
			return m == userMRI
		})
	}
	c.Users.mu.Unlock()

	return nil
}

type conversationSnapshot struct {
	conv          *Conversation
	joined        bool
	members       map[string]struct{}
	admins        map[string]struct{}
	lastViewedAt  int64
	hasLastViewed bool
}

func (c *Client) snapshotConversationLocked(convID string) conversationSnapshot {
	snap := conversationSnapshot{
		conv: c.Users.conversations[convID],
	}

	_, snap.joined = c.Users.joinedChannels[convID]
	snap.members = c.Users.channelMembers[convID]
	snap.admins = c.Users.channelAdmins[convID]
	snap.lastViewedAt, snap.hasLastViewed = c.Users.channelLastViewedAt[convID]

	return snap
}

func (c *Client) restoreConversationLocked(convID string, snap conversationSnapshot) {
	if snap.conv != nil {
		c.Users.conversations[convID] = snap.conv
	}

	if snap.joined {
		c.Users.joinedChannels[convID] = struct{}{}
	}

	if snap.members != nil {
		c.Users.channelMembers[convID] = snap.members
	}

	if snap.admins != nil {
		c.Users.channelAdmins[convID] = snap.admins
	}

	if snap.hasLastViewed {
		c.Users.channelLastViewedAt[convID] = snap.lastViewedAt
	}
}

// LeaveChannel removes the current user from conversationID.
// Local membership is removed before the HTTP request and restored on error so
// concurrent Trouter events cannot observe stale membership during teardown.
func (c *Client) LeaveChannel(ctx context.Context, conversationID string) error {
	me := c.Me()
	if me == nil || me.MRI == "" {
		return errors.New("msteamsclient: current user MRI unknown")
	}

	c.Users.mu.Lock()
	snap := c.snapshotConversationLocked(conversationID)
	c.removeConversationLocked(conversationID)
	c.Users.mu.Unlock()

	err := c.RemoveChannelMember(ctx, conversationID, me.MRI)
	if err != nil {
		c.Users.mu.Lock()
		if !c.loggedOut.Load() {
			c.restoreConversationLocked(conversationID, snap)
		}
		c.Users.mu.Unlock()

		return err
	}

	// Re-remove after the server DELETE succeeds so a concurrent UpdateChannels
	// carrying pre-leave server state cannot leave the departed conversation cached.
	c.Users.mu.Lock()
	c.removeConversationLocked(conversationID)
	c.Users.mu.Unlock()

	return nil
}

// SetChannelTopic updates the topic of a group chat or conversation.
func (c *Client) SetChannelTopic(ctx context.Context, conversationID, topic string) error {
	ep := c.Endpoints()
	if ep.ChatService == "" {
		return errors.New("msteamsclient: not authenticated")
	}

	reqURL := fmt.Sprintf("%s/v1/threads/%s/properties?name=topic", ep.ChatService, url.PathEscape(conversationID))
	payload := map[string]string{"topic": topic}

	err := c.doJSON(ctx, http.MethodPut, reqURL, authSkypeToken, "", payload, nil)
	if err != nil {
		return fmt.Errorf("msteamsclient: set topic on %s: %w", conversationID, err)
	}

	c.Users.mu.Lock()
	if conv, ok := c.Users.conversations[conversationID]; ok {
		conv.Topic = topic
		if conv.Type != ConversationChannel {
			conv.DisplayName = topic
		}
	}
	c.Users.mu.Unlock()

	return nil
}
