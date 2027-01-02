package slack

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	"github.com/davecgh/go-spew/spew"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/slackclient"
	"github.com/sirupsen/logrus"
	"github.com/slack-go/slack"
)

const (
	slackThreadRootCacheSize = 4096
	slackParentCacheSize     = 2048
	slackLastSentCacheSize   = 128
	slackTypingCacheSize     = 512
	slackLastSentSummaryLen  = 90

	slackReconnectRefreshAttempts  = 3
	slackReconnectDeferredAttempts = 3

	slackbotUserID        = "USLACKBOT"
	subTypeBotMessage     = "bot_message"
	subTypeMeMessage      = "me_message"
	subTypeMessageChanged = "message_changed"
	subTypeMessageDeleted = "message_deleted"
	subTypePinAdded       = "pin_added"
	subTypePinRemoved     = "pin_removed"
	eventChannelTopic     = "channel_topic"
	eventGroupTopic       = "group_topic"
	eventDMTopic          = "dm_topic"
	eventChannelPurpose   = "channel_purpose"
	eventGroupPurpose     = "group_purpose"
	eventUserUpdated      = "user_updated"
)

var _ bridge.RedactLogSetter = (*slackclient.Client)(nil)

type slackCachedPost struct {
	rootTS  string
	sender  *bridge.UserInfo
	message string
}

type slackLastSentEntry struct {
	msgID   string
	summary string
}

var (
	slackReconnectRefreshBackoff = 500 * time.Millisecond
	slackReconnectDeferredRetry  = 15 * time.Second
)

type Slack struct {
	sync.RWMutex

	sc                      *slackclient.Client
	connected               atomic.Bool
	loggedOut               atomic.Bool
	authExpired             atomic.Bool
	usersReady              atomic.Bool
	credentials             bridge.Credentials
	eventChan               chan *bridge.Event
	done                    chan struct{}
	closeDoneOnce           sync.Once
	onConnect               func()
	onWsError               func(error)
	wasDisconnected         atomic.Bool
	disconnectedAt          atomic.Int64
	unregisterReloadHook    func()
	logState                bridge.ClientLogState
	logoutOnce              sync.Once
	workerMu                sync.Mutex
	wg                      sync.WaitGroup
	wsCtx                   context.Context //nolint:containedctx // Session context canceled on Logout.
	wsCancel                context.CancelFunc
	onConnectMu             sync.Mutex
	onConnectRunning        bool
	onConnectPending        bool
	onConnectPendingRefresh bool
	reconnectRetryCancel    context.CancelFunc
	reconnectRetryGen       uint64
	reconnectRetryID        uint64
	reconnectRefreshGen     atomic.Uint64
	userByNick              map[string]string
	nickByUser              map[string]string
	msgThreadRootCache      *lru.Cache[string, string]
	msgParentCache          *lru.Cache[string, slackCachedPost]
	msgLastSentCache        *lru.Cache[string, slackLastSentEntry]
	typingMu                sync.Mutex
	lastTypingSent          *lru.Cache[string, int64]

	cfg *config.Config
}

const (
	systemUser            = "system"
	slackUserPrefetchWait = 2 * time.Second
)

var logger = newLogger()

func newLogger() *logrus.Entry {
	return bridge.NewLogger("bridge/slack")
}

func New(ctx context.Context, cfg *config.Config, cred bridge.Credentials, eventChan chan *bridge.Event, onConnect func(), onWsError ...func(error)) (bridge.Bridger, error) {
	threadRootCache, _ := lru.New[string, string](slackThreadRootCacheSize)
	parentCache, _ := lru.New[string, slackCachedPost](slackParentCacheSize)
	lastSentCache, _ := lru.New[string, slackLastSentEntry](slackLastSentCacheSize)
	typingCache, _ := lru.New[string, int64](slackTypingCacheSize)

	var wsErrFn func(error)
	if len(onWsError) > 0 {
		wsErrFn = onWsError[0]
	}

	s := &Slack{
		credentials:        cred,
		eventChan:          eventChan,
		done:               make(chan struct{}),
		onConnect:          onConnect,
		onWsError:          wsErrFn,
		userByNick:         make(map[string]string),
		nickByUser:         make(map[string]string),
		msgThreadRootCache: threadRootCache,
		msgParentCache:     parentCache,
		msgLastSentCache:   lastSentCache,
		lastTypingSent:     typingCache,
		cfg:                cfg,
	}

	rc := cfg.Current()
	ourlog := logger.Logger

	if rc.Debug {
		ourlog.SetLevel(logrus.DebugLevel)
	}

	if rc.Trace {
		ourlog.SetLevel(logrus.TraceLevel)
	}

	_, err := s.loginToSlack(ctx, ourlog)
	if err != nil {
		return nil, err
	}

	return s, nil
}

func configureBridgeLogging(ourlog *logrus.Logger, sc *slackclient.Client, rc *config.RuntimeConfig) {
	configureBridgeLoggingWithState(ourlog, sc, nil, rc)
}

func configureBridgeLoggingWithState(ourlog *logrus.Logger, sc *slackclient.Client, logState *bridge.ClientLogState, rc *config.RuntimeConfig) {
	switch {
	case rc.Trace:
		ourlog.SetLevel(logrus.TraceLevel)
	case rc.Debug:
		ourlog.SetLevel(logrus.DebugLevel)
	default:
		ourlog.SetLevel(logrus.InfoLevel)
	}

	if sc != nil {
		logState.Apply(logger, "slackclient", sc, rc, &rc.Slack.SharedConfig)
	}
}

func isSlackIDWithPrefix(id string, prefixes ...byte) bool {
	if len(id) < 2 {
		return false
	}

	first := id[0]
	if first >= 'a' && first <= 'z' {
		if len(id) < 9 {
			return false
		}

		first -= 'a' - 'A'
	}

	if !slices.Contains(prefixes, first) {
		return false
	}

	hasDigit := false

	for i := 1; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case c >= 'A' && c <= 'Z':
		case c >= 'a' && c <= 'z' && len(id) >= 9:
		default:
			return false
		}
	}

	return hasDigit
}

func (s *Slack) sendEvent(ev *bridge.Event) {
	if s.eventChan == nil || ev == nil || s.loggedOut.Load() {
		return
	}

	select {
	case s.eventChan <- ev:
	case <-s.done:
	}
}

func (s *Slack) Invite(ctx context.Context, channelID, username string) error {
	if !isSlackIDWithPrefix(username, 'U', 'W') {
		if u := s.GetUserByUsername(ctx, username); u != nil && u.User != "" {
			username = u.User
		}
	}

	return s.sc.InviteContext(ctx, channelID, username)
}

func (s *Slack) IsChannelMember(channelID string) bool {
	return s.sc.IsChannelMember(channelID)
}

func (s *Slack) Join(ctx context.Context, channelName string) (string, string, error) {
	return s.sc.JoinChannel(ctx, channelName)
}

func (s *Slack) List(ctx context.Context) (map[string]string, error) {
	err := s.sc.EnsurePublicChannels(ctx)
	if err != nil {
		return nil, err
	}

	channelinfo := make(map[string]string)

	conversations, err := s.sc.GetConversationsContext(ctx)
	if err != nil {
		return nil, err
	}

	for _, channel := range conversations {
		if channel.IsIM || channel.IsMpIM || channel.IsArchived || channel.Name == "" {
			continue
		}

		channelinfo["#"+channel.Name] = strings.ReplaceAll(channel.Topic.Value, "\n", " | ")
	}

	return channelinfo, nil
}

func (s *Slack) Part(ctx context.Context, channelID string) error {
	return s.sc.LeaveChannelContext(ctx, channelID)
}

func (s *Slack) UpdateChannels(ctx context.Context) error {
	_, err := s.sc.RefreshConversationsContext(ctx)
	return err
}

func (s *Slack) Logout(ctx context.Context) error {
	s.logoutOnce.Do(func() {
		s.logout(ctx)
	})

	return nil
}

func (s *Slack) logout(ctx context.Context) {
	s.workerMu.Lock()
	s.loggedOut.Store(true)
	s.workerMu.Unlock()

	s.connected.Store(false)
	s.usersReady.Store(false)

	if s.unregisterReloadHook != nil {
		s.unregisterReloadHook()
	}

	s.sendLogoutEvent(ctx)
	s.closeDone()
	s.cancelReconnectRefreshRetry()

	if s.wsCancel != nil {
		s.wsCancel()
	}

	if sc := s.sc; sc != nil {
		_ = sc.Logout()
	}

	s.wg.Wait()
	s.purgeSessionCaches()
}

func (s *Slack) closeDone() {
	s.closeDoneOnce.Do(func() {
		if s.done != nil {
			close(s.done)
		}
	})
}

func (s *Slack) purgeSessionCaches() {
	s.Lock()
	clear(s.userByNick)
	clear(s.nickByUser)
	s.Unlock()

	s.typingMu.Lock()
	if s.lastTypingSent != nil {
		s.lastTypingSent.Purge()
	}
	s.typingMu.Unlock()

	if s.msgThreadRootCache != nil {
		s.msgThreadRootCache.Purge()
	}

	if s.msgParentCache != nil {
		s.msgParentCache.Purge()
	}

	if s.msgLastSentCache != nil {
		s.msgLastSentCache.Purge()
	}
}

// sendLogoutEvent tells the event loop that we're done. The loop may never have started, or
// it ended already when the user disconnected (ctx is canceled then), so don't wait for it forever.
func (s *Slack) sendLogoutEvent(ctx context.Context) {
	if s.eventChan == nil {
		return
	}

	timer := time.NewTimer(time.Second)
	defer timer.Stop()

	select {
	case s.eventChan <- &bridge.Event{Type: "logout", Data: &bridge.LogoutEvent{}}:
	case <-ctx.Done():
	case <-timer.C:
	}
}

func slackActionText(text string) string {
	// CTCP ACTION (/me)
	if after, ok := strings.CutPrefix(text, "\x01ACTION "); ok {
		text = strings.TrimSuffix(after, "\x01")
		return "*" + text + "*"
	}

	return text
}

func (s *Slack) MsgUser(ctx context.Context, username, text string) (string, error) {
	return s.MsgUserThread(ctx, username, "", text)
}

func (s *Slack) MsgChannel(ctx context.Context, channelID, text string) (string, error) {
	return s.MsgChannelThread(ctx, channelID, "", text)
}

func (s *Slack) Topic(ctx context.Context, channelID string) string {
	return s.sc.TopicContext(ctx, channelID)
}

func (s *Slack) SetTopic(ctx context.Context, channelID, text string) error {
	return s.sc.SetTopicContext(ctx, channelID, text)
}

const (
	statusOnline = "online"
	statusAway   = "away"
)

func (s *Slack) HasCustomStatus(userID string) bool {
	return s.sc.HasUserCustomStatus(userID)
}

func slackTimezoneLocation(tz slackclient.UserTimezone) *time.Location {
	if tz.TZ != "" {
		if loc, ok := utils.LoadLocation(tz.TZ); ok {
			return loc
		}
	}

	if tz.TZOffset != 0 || tz.TZLabel != "" {
		return time.FixedZone(tz.TZLabel, tz.TZOffset)
	}

	return nil
}

func (s *Slack) formatCustomStatus(ctx context.Context, userID string, userLoc *time.Location, now time.Time) string {
	cs, ok := s.sc.GetUserRawCustomStatusContext(ctx, userID)
	if !ok {
		return ""
	}

	var base string

	switch {
	case cs.Emoji != "" && cs.Text != "":
		base = cs.Emoji + " " + cs.Text
	case cs.Emoji != "":
		base = cs.Emoji
	default:
		base = cs.Text
	}

	if cs.ExpiresAt.IsZero() {
		return base
	}

	viewerLoc := slackTimezoneLocation(s.sc.GetSelfTimezoneContext(ctx))

	return utils.FormatCustomStatusWithLocations(base, cs.ExpiresAt, viewerLoc, userLoc, now)
}

func (s *Slack) IsOnline(status string) bool {
	if status == statusOnline || status == "active" {
		return true
	}

	return (strings.HasPrefix(status, statusOnline+" (") || strings.HasPrefix(status, "active (")) && !strings.Contains(status, "): ")
}

func normalizeSlackPresence(presence string) string {
	switch presence {
	case "active":
		return statusOnline
	case statusAway:
		return statusAway
	default:
		return presence
	}
}

func formatSlackUserStatus(prefix, localTime, custom string, lastActivity int64) string {
	var lastOnline string

	if lastActivity > 0 {
		diff := max(0, time.Now().Unix()-lastActivity)
		if prefix == statusOnline {
			lastOnline = utils.FormatLastOnline(lastActivity, true)
		} else if diff >= 20*60 {
			lastOnline = utils.FormatLastOnline(lastActivity)
		}
	}

	var details string

	switch {
	case lastOnline != "" && localTime != "":
		details = lastOnline + ", local time: " + localTime
	case lastOnline != "":
		details = lastOnline
	case localTime != "":
		details = "local time: " + localTime
	}

	status := prefix
	if details != "" {
		status += " (" + details + ")"
	}

	if custom != "" {
		status += ": " + custom
	}

	return status
}

func (s *Slack) StatusUser(ctx context.Context, userID string) (string, error) {
	if userID == "" || s.sc == nil {
		return "", nil
	}

	up, err := s.sc.GetUserPresence(ctx, userID)
	if err != nil {
		return "", err
	}

	if up == nil {
		return "", nil
	}

	prefix := normalizeSlackPresence(up.Presence)
	if prefix == "" {
		if up.Online {
			prefix = statusOnline
		} else {
			prefix = statusAway
		}
	}

	now := time.Now()
	userLoc := slackTimezoneLocation(s.sc.GetUserTimezoneContext(ctx, userID))
	localTime := utils.FormatLocalTimeInLocation(userLoc, now)
	custom := s.formatCustomStatus(ctx, userID, userLoc, now)

	return formatSlackUserStatus(prefix, localTime, custom, int64(up.LastActivity)), nil
}

func (s *Slack) StatusUsers(ctx context.Context) (map[string]string, error) {
	return s.sc.GetStatuses(), nil
}

func (s *Slack) Protocol() string {
	return "slack"
}

func (s *Slack) Kick(ctx context.Context, channelID, username string) error {
	if !isSlackIDWithPrefix(username, 'U', 'W') {
		if u := s.GetUserByUsername(ctx, username); u != nil && u.User != "" {
			username = u.User
		}
	}

	return s.sc.KickContext(ctx, channelID, username)
}

func (s *Slack) SetStatus(ctx context.Context, status string) error {
	return s.sc.SetStatusContext(ctx, status)
}

func (s *Slack) Nick(ctx context.Context, name string) error {
	err := s.sc.SetNick(ctx, name)
	if err != nil {
		return err
	}

	if me := s.getMeContext(ctx); me != nil && me.User != "" {
		s.sendEvent(&bridge.Event{
			Type: eventUserUpdated,
			Data: &bridge.UserUpdateEvent{
				User: me,
			},
		})
	}

	return nil
}

func (s *Slack) GetChannelName(ctx context.Context, channelID string) string {
	return s.sc.GetChannelNameContext(ctx, channelID)
}

func (s *Slack) GetChannelUsers(ctx context.Context, channelID string) ([]*bridge.UserInfo, error) {
	susers, err := s.sc.GetChannelUsersContext(ctx, channelID)
	if err != nil {
		return nil, err
	}

	users := make([]*bridge.UserInfo, 0, len(susers)+1)
	for _, suser := range susers {
		users = append(users, s.createUser(suser))
	}

	users = append(users, s.getMeContext(ctx))

	return users, nil
}

func (s *Slack) GetDMChannelID(ctx context.Context, userID string) string {
	if userID == "" {
		return ""
	}

	if isSlackIDWithPrefix(userID, 'D') {
		return strings.ToUpper(userID)
	}

	if chID := s.sc.GetCachedDMChannelID(userID); chID != "" {
		return chID
	}

	if !isSlackIDWithPrefix(userID, 'U', 'W') {
		if u := s.GetUserByUsername(ctx, userID); u != nil && u.User != "" {
			userID = u.User
		} else if s.sc.GetCachedUser(userID) == nil {
			return ""
		}
	}

	chID, err := s.sc.OpenDMChannel(ctx, strings.ToUpper(userID))
	if err != nil {
		logger.Debugf("GetDMChannelID %s: %s", userID, s.redactErr(err))
		return ""
	}

	return chID
}

func (s *Slack) GetDMChannelName(userID1 string, userID2 string) string {
	if userID2 != "" && userID2 != s.sc.UserID() {
		return userID2
	}

	return userID1
}

func (s *Slack) resolveDMPeer(ctx context.Context, channelName string) *bridge.UserInfo {
	if !s.IsDMChannelName(channelName) || s.sc == nil {
		return nil
	}

	otherUserID, ok := s.sc.GetDMOtherUserIDContext(ctx, channelName, s.sc.UserID())
	if !ok || otherUserID == "" {
		return nil
	}

	if u := s.sc.GetUserContext(ctx, otherUserID); u != nil {
		return s.createUser(u)
	}

	return nil
}

func (s *Slack) GetDMUser(ctx context.Context, channelName string) *bridge.UserInfo {
	return s.resolveDMPeer(ctx, channelName)
}

func (s *Slack) GetDMUserIDs(channelName string) (string, string, bool) {
	if s.sc == nil {
		return "", "", false
	}

	myID := s.sc.UserID()

	otherID, ok := s.GetDMOtherUserID(channelName, myID)
	if !ok {
		return "", "", false
	}

	return myID, otherID, true
}

func (s *Slack) GetDMOtherUserID(channelName, myUserID string) (string, bool) {
	if s.sc == nil {
		return "", false
	}

	return s.sc.GetCachedDMOtherUserID(channelName, myUserID)
}

func (s *Slack) GetUsers() []*bridge.UserInfo {
	susers := s.sc.GetUsers()
	users := make([]*bridge.UserInfo, 0, len(susers))

	for i := range susers {
		users = append(users, s.createUser(&susers[i]))
	}

	return users
}

func slackChannelToInfo(teamID string, ch *slack.Channel) *bridge.ChannelInfo {
	if ch == nil {
		return nil
	}

	var lastPostAt int64
	if ch.Latest != nil && ch.Latest.Timestamp != "" {
		lastPostAt = slackTSMillis(ch.Latest.Timestamp)
	}

	name := ch.Name
	if (ch.IsIM || isSlackIDWithPrefix(ch.ID, 'D')) && name == "" {
		name = ch.ID
	}

	return &bridge.ChannelInfo{
		Name:        name,
		ID:          ch.ID,
		TeamID:      teamID,
		DM:          ch.IsIM || ch.IsMpIM,
		Private:     ch.IsPrivate || ch.IsGroup,
		DisplayName: ch.Name,
		LastPostAt:  lastPostAt,
	}
}

func (s *Slack) sessionCtx() context.Context {
	if s.wsCtx != nil {
		return s.wsCtx
	}

	return context.Background()
}

func (s *Slack) GetChannels() []*bridge.ChannelInfo {
	rawChannels := s.sc.GetChannelsContext(s.sessionCtx())
	channels := make([]*bridge.ChannelInfo, 0, len(rawChannels))
	teamID := s.sc.TeamID()

	for i := range rawChannels {
		channels = append(channels, slackChannelToInfo(teamID, &rawChannels[i]))
	}

	return channels
}

func (s *Slack) CreateChannel(ctx context.Context, channelName string, channelType string) (*bridge.ChannelInfo, error) {
	isPrivate := strings.EqualFold(channelType, "private") || strings.EqualFold(channelType, "P")

	ch, err := s.sc.CreateChannel(ctx, strings.TrimPrefix(channelName, "#"), isPrivate)
	if err != nil {
		return nil, err
	}

	return &bridge.ChannelInfo{
		ID:          ch.ID,
		Name:        ch.Name,
		DisplayName: ch.Name,
		TeamID:      s.sc.TeamID(),
		Private:     ch.IsPrivate,
	}, nil
}

func (s *Slack) GetChannel(ctx context.Context, channelID string) (*bridge.ChannelInfo, error) {
	if channelID == "" || strings.HasPrefix(channelID, "&") {
		return nil, errors.New("invalid channel id")
	}

	if strings.HasPrefix(channelID, "#") {
		chID := s.GetChannelID(ctx, channelID, "")
		if chID == "" {
			return nil, errors.New("channel not found")
		}

		channelID = chID
	}

	teamID := s.sc.TeamID()
	rawChannels := s.sc.GetChannelsContext(ctx)

	for i := range rawChannels {
		if rawChannels[i].ID == channelID {
			return slackChannelToInfo(teamID, &rawChannels[i]), nil
		}
	}

	if s.sc != nil {
		ch, err := s.sc.GetConversationInfo(ctx, channelID)
		if err == nil && ch != nil {
			return slackChannelToInfo(teamID, ch), nil
		}
	}

	return nil, errors.New("channel not found")
}

func (s *Slack) GetChannelCount() int {
	return s.sc.GetChannelCount()
}

func (s *Slack) GetUser(ctx context.Context, userID string) *bridge.UserInfo {
	return s.createUser(s.sc.GetUserContext(ctx, userID))
}

// UserDetails implements bridge.UserDetailer for on-demand WHOIS details.
func (s *Slack) UserDetails(ctx context.Context, userID string) bridge.UserDetails {
	if s.sc == nil || userID == "" {
		return bridge.UserDetails{}
	}

	slackuser := s.sc.GetUserContext(ctx, userID)
	if slackuser == nil {
		return bridge.UserDetails{}
	}

	rc := s.cfg.Current()
	nick := s.resolveSlackNick(slackuser, rc)
	teamID := s.sc.TeamID()
	teamDomain := s.sc.TeamDomain()

	isBot := isSlackBotUser(slackuser)
	details := bridge.UserDetails{
		Photo: slackUserPhoto(slackuser),
		IsBot: isBot,
	}

	if !isBot {
		details.Email = slackuser.Profile.Email
		details.Phone = slackuser.Profile.Phone
		details.Directory = slackDirectoryURL(slackuser, nick, teamID, teamDomain, rc)
		details.Position = slackuser.Profile.Title
	}

	return details
}

func isPublicSlackChannel(ch slack.Channel) bool {
	return !ch.IsPrivate && !ch.IsGroup && !ch.IsIM && !ch.IsMpIM
}

func (s *Slack) GetUserChannels(ctx context.Context, userID string) ([]string, error) {
	if userID == "" {
		return []string{}, nil
	}

	if userID == s.sc.UserID() {
		chs := s.sc.GetChannelsContext(ctx)
		names := make([]string, 0, len(chs))

		for _, ch := range chs {
			if isPublicSlackChannel(ch) {
				names = append(names, ch.Name)
			}
		}

		return names, nil
	}

	return s.sc.GetUserChannels(ctx, userID)
}

func (s *Slack) GetUserCount() int {
	return s.sc.GetUserCount()
}

// GetAPIStats returns cumulative outbound REST API call statistics for Slack.
func (s *Slack) GetAPIStats() bridge.APIStats {
	if s == nil || s.sc == nil {
		return bridge.APIStats{}
	}

	st := s.sc.APIStats()

	return bridge.APIStats{
		Calls:      st.Calls,
		Errors:     st.Errors,
		RateLimits: st.RateLimits,
		TotalMs:    st.TotalMs,
	}
}

func (s *Slack) GetMe() *bridge.UserInfo {
	return s.getMeContext(s.sessionCtx())
}

func (s *Slack) getMeContext(ctx context.Context) *bridge.UserInfo {
	return s.createUser(s.sc.GetMeContext(ctx))
}

func (s *Slack) lookupUserIDByNick(nick string) string {
	if nick == "" {
		return ""
	}

	lower := strings.ToLower(nick)

	s.RLock()
	uid := s.userByNick[lower]
	s.RUnlock()

	return uid
}

func (s *Slack) GetUserByUsername(ctx context.Context, username string) *bridge.UserInfo {
	if uid := s.lookupUserIDByNick(username); uid != "" {
		if u := s.sc.GetUserContext(ctx, uid); u != nil {
			return s.createUser(u)
		}
	}

	u := s.sc.GetUserByUsernameContext(ctx, username)
	if u == nil {
		return nil
	}

	return s.createUser(u)
}

func (s *Slack) GetTeamName(ctx context.Context, teamID string) string {
	return s.sc.TeamName()
}

func (s *Slack) GetLastViewedAt(ctx context.Context, channelID string) int64 {
	info, err := s.sc.GetConversationInfo(ctx, channelID)
	if err != nil || info == nil || info.LastRead == "" {
		return 0
	}

	return slackTSMillis(info.LastRead)
}

func compareSlackTS(a, b string) int {
	if a == b {
		return 0
	}

	ta, okA := parseStandardSlackTS(a)
	tb, okB := parseStandardSlackTS(b)

	if okA && okB {
		if c := cmp.Compare(ta, tb); c != 0 {
			return c
		}
	}

	return strings.Compare(a, b)
}

func wrapSlackMeMessage(text string) string {
	trimmed := strings.TrimRight(text, "\r\n")
	if strings.TrimSpace(trimmed) == "" {
		return ""
	}

	if strings.HasPrefix(trimmed, "\x01ACTION ") {
		return trimmed
	}

	return "\x01ACTION " + trimmed + "\x01"
}

func (s *Slack) msgsToEvents(ctx context.Context, channelID string, msgs []slack.Message) []*bridge.Event {
	sorted := slices.Clone(msgs)
	slices.SortStableFunc(sorted, func(a, b slack.Message) int {
		return compareSlackTS(a.Timestamp, b.Timestamp)
	})

	events := make([]*bridge.Event, 0, len(sorted))
	for _, m := range sorted {
		if ev := s.slackMsgToEvent(ctx, channelID, m.Msg); ev != nil {
			events = append(events, ev)
		}
	}

	return events
}

func (s *Slack) GetPostsSince(ctx context.Context, channelID string, since int64) []*bridge.Event {
	if channelID == "" {
		return []*bridge.Event{}
	}

	oldest := ""
	if since > 0 {
		// Append 999us so the last millisecond-truncated message is not replayed again.
		oldest = fmt.Sprintf("%d.%06d", since/1000, (since%1000)*1000+999)
	}

	msgs, err := s.sc.GetConversationHistory(ctx, channelID, oldest, 0)
	if err != nil {
		logger.Errorf("slack: GetPostsSince %s: %s", channelID, s.redactErr(err))

		// nil, unlike an empty slice, tells replay that the fetch failed.
		return nil
	}

	return s.msgsToEvents(ctx, channelID, msgs)
}

func (s *Slack) IsDMChannelName(channelName string) bool {
	return isSlackIDWithPrefix(channelName, 'D')
}

func (s *Slack) SearchPosts(ctx context.Context, search string) []*bridge.Event {
	matches, err := s.sc.SearchMessages(ctx, search, 100)
	if err != nil {
		logger.Errorf("slack: SearchPosts %q: %s", s.redactVal(search), s.redactErr(err))
		return []*bridge.Event{}
	}

	sorted := slices.Clone(matches)
	slices.SortStableFunc(sorted, func(a, b slack.SearchMessage) int {
		if c := compareSlackTS(a.Timestamp, b.Timestamp); c != 0 {
			return c
		}

		return strings.Compare(a.Permalink, b.Permalink)
	})

	events := make([]*bridge.Event, 0, len(sorted))
	for _, m := range sorted {
		if m.Channel.ID != "" && m.Channel.Name != "" && !s.IsDMChannelName(m.Channel.ID) {
			s.sc.UpdateChannel(m.Channel.ID, m.Channel.Name)
		}

		msg := slack.Msg{
			Timestamp:       m.Timestamp,
			ThreadTimestamp: threadTSFromPermalink(m.Permalink),
			User:            m.User,
			Username:        m.Username,
			Text:            m.Text,
			Attachments:     m.Attachments,
			Blocks:          m.Blocks,
		}
		if ev := s.slackMsgToEvent(ctx, m.Channel.ID, msg); ev != nil {
			events = append(events, ev)
		}
	}

	return events
}

func (s *Slack) updateLastViewed(ctx context.Context, channelID string) error {
	msgs, err := s.sc.GetConversationHistory(ctx, channelID, "", 1)
	if err != nil {
		return err
	}

	if len(msgs) == 0 || msgs[0].Timestamp == "" {
		return nil
	}

	return s.sc.MarkConversation(ctx, channelID, msgs[0].Timestamp)
}

func (s *Slack) UpdateLastViewed(ctx context.Context, channelID string) {
	err := s.updateLastViewed(ctx, channelID)
	if err != nil {
		logger.Debugf("UpdateLastViewed %s: %s", channelID, s.redactErr(err))
	}
}

func (s *Slack) UpdateLastViewedUser(ctx context.Context, userID string) error {
	chID := s.GetDMChannelID(ctx, userID)
	if chID == "" {
		return errors.New("DM channel not found")
	}

	return s.updateLastViewed(ctx, chID)
}

func slackFileToBridgeFile(f *slack.File) *bridge.File {
	if f == nil {
		return nil
	}

	fileURL := cmp.Or(f.URLPrivateDownload, f.URLPrivate, f.Permalink)
	if fileURL == "" {
		return nil
	}

	name := cmp.Or(f.Name, f.Title, f.ID)

	return &bridge.File{
		Name:     name,
		Size:     int64(f.Size),
		URL:      fileURL,
		MimeType: f.Mimetype,
		Width:    f.OriginalW,
		Height:   f.OriginalH,
	}
}

func slackFilesToBridgeFiles(files []slack.File) []*bridge.File {
	if len(files) == 0 {
		return nil
	}

	out := make([]*bridge.File, 0, len(files))

	for i := range files {
		if bf := slackFileToBridgeFile(&files[i]); bf != nil {
			out = append(out, bf)
		}
	}

	return out
}

func (s *Slack) GetFilesInfo(ctx context.Context, fileIDs []string) []*bridge.File {
	files := make([]*bridge.File, 0, len(fileIDs))

	for _, id := range fileIDs {
		f, err := s.sc.GetFileInfo(ctx, id)
		if err != nil {
			continue
		}

		if bf := slackFileToBridgeFile(f); bf != nil {
			files = append(files, bf)
		}
	}

	return files
}

func (s *Slack) SearchUsers(ctx context.Context, query string) ([]*bridge.UserInfo, error) {
	susers := s.sc.SearchUsersContext(ctx, query)
	users := make([]*bridge.UserInfo, 0, len(susers))

	for i := range susers {
		users = append(users, s.createUser(&susers[i]))
	}

	return users, nil
}

func (s *Slack) GetPosts(ctx context.Context, channelID string, limit int) []*bridge.Event {
	if channelID == "" {
		return []*bridge.Event{}
	}

	if limit <= 0 {
		limit = 60
	}

	limit = min(limit, 1000)

	msgs, err := s.sc.GetConversationHistory(ctx, channelID, "", limit)
	if err != nil {
		logger.Errorf("slack: GetPosts %s: %s", channelID, s.redactErr(err))
		return []*bridge.Event{}
	}

	return s.msgsToEvents(ctx, channelID, msgs)
}

func (s *Slack) cacheThreadRoot(channelID, msgTS, rootTS string) {
	if s.msgThreadRootCache == nil || channelID == "" || msgTS == "" || rootTS == "" {
		return
	}

	if id := encodeSlackID(channelID, msgTS); id != "" {
		s.msgThreadRootCache.Add(id, rootTS)
	}
}

func (s *Slack) cachePost(channelID, ts, rootTS string, sender *bridge.UserInfo, message string) {
	if channelID == "" || ts == "" {
		return
	}

	if rootTS == "" {
		rootTS = ts
	}

	s.cacheThreadRoot(channelID, ts, rootTS)

	if s.msgParentCache == nil {
		return
	}

	if id := encodeSlackID(channelID, ts); id != "" {
		s.msgParentCache.Add(id, slackCachedPost{
			rootTS:  rootTS,
			sender:  sender,
			message: message,
		})
	}
}

func (s *Slack) msgAuthorGhost(ctx context.Context, m *slack.Msg) *bridge.UserInfo {
	if m == nil {
		return &bridge.UserInfo{Nick: systemUser}
	}

	botName := m.Username
	botID := m.BotID

	if m.BotProfile != nil {
		if botName == "" {
			botName = m.BotProfile.Name
		}

		if botID == "" {
			botID = m.BotProfile.ID
		}
	}

	switch {
	case m.User == slackbotUserID || (m.SubType == subTypeBotMessage && m.BotID == "B01" && botName == ""):
		return &bridge.UserInfo{Nick: systemUser}
	case m.User != "":
		return s.GetUser(ctx, m.User)
	case botID != "" || botName != "":
		nick := firstNonEmpty(botName, "bot")
		return &bridge.UserInfo{Nick: nick, User: botID, Host: s.slackHost(), Ghost: true}
	default:
		return &bridge.UserInfo{Nick: systemUser}
	}
}

func (s *Slack) getCachedPostOnly(channelID, ts string) (slackCachedPost, bool) {
	if channelID == "" || ts == "" || s.msgParentCache == nil {
		return slackCachedPost{}, false
	}

	id := encodeSlackID(channelID, ts)
	if id == "" {
		return slackCachedPost{}, false
	}

	return s.msgParentCache.Get(id)
}

func (s *Slack) evictCachedPost(channelID, ts string) {
	if channelID == "" || ts == "" {
		return
	}

	id := encodeSlackID(channelID, ts)
	if id == "" {
		return
	}

	if s.msgParentCache != nil {
		s.msgParentCache.Remove(id)
	}

	if s.msgThreadRootCache != nil {
		s.msgThreadRootCache.Remove(id)
	}
}

func withSlackEventLookupTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}

	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}

	return context.WithTimeout(ctx, slackEventLookupTimeout)
}

func (s *Slack) getCachedPost(ctx context.Context, channelID, ts string) (slackCachedPost, bool) {
	if cp, ok := s.getCachedPostOnly(channelID, ts); ok {
		return cp, true
	}

	if s.sc == nil {
		return slackCachedPost{}, false
	}

	lookupCtx, cancel := withSlackEventLookupTimeout(ctx)
	defer cancel()

	m, err := s.sc.GetConversationReply(lookupCtx, channelID, ts)
	if err != nil || m == nil {
		return slackCachedPost{}, false
	}

	rootTS := m.Timestamp

	if m.ThreadTimestamp != "" {
		rootTS = m.ThreadTimestamp
	}

	cleanMsg := ""
	shortFieldMaxLen, omitFieldTitles := s.attachmentFormattingOpts()

	if rawText, ok := formatSlackMsgOpts(&m.Msg, shortFieldMaxLen, omitFieldTitles); ok {
		cleanMsg = s.cleanupMessage(lookupCtx, rawText)
	}

	ghost := s.msgAuthorGhost(lookupCtx, &m.Msg)
	s.cachePost(channelID, ts, rootTS, ghost, cleanMsg)

	return slackCachedPost{
		rootTS:  rootTS,
		sender:  ghost,
		message: cleanMsg,
	}, true
}

func slackSummaryOpts(rc *config.RuntimeConfig) utils.SummaryOpts {
	return utils.SummaryOpts{
		DisableEmoji:    true,
		DisableMarkdown: true,
		MaxLength:       rc.Slack.ShortenRepliesTo,
		UncountedPrefix: "@",
		Unicode:         rc.Slack.Formatter.Unicode,
	}
}

func formatReplySummary(rc *config.RuntimeConfig, cp slackCachedPost) string {
	if rc == nil || rc.Slack.HideReplies {
		return ""
	}

	summary := utils.FormatAndShortenSummary(cp.message, slackSummaryOpts(rc))
	if rc.Slack.DisableDefaultMentions {
		summary = utils.SanitizeDefaultMentions(summary, rc.Slack.Formatter.Unicode)
	}

	if cp.sender == nil || cp.sender.Nick == "" {
		return " (re: " + summary + ")"
	}

	return " (re @" + cp.sender.Nick + ": " + summary + ")"
}

var slackChannelMentionsRegExp = regexp.MustCompile(`@(?:channel|all|here|everyone)(?:\W|$)`)

func (s *Slack) channelMessageType(text string) string {
	if s.cfg != nil && !s.cfg.Current().Slack.DisableDefaultMentions && slackChannelMentionsRegExp.MatchString(text) {
		return "notice"
	}

	return ""
}

func (s *Slack) formatReplySuffix(ctx context.Context, channelID, ts string) string {
	if s.cfg == nil || channelID == "" || ts == "" {
		return ""
	}

	rc := s.cfg.Current()
	if rc.Slack.HideReplies {
		return ""
	}

	cp, ok := s.getCachedPost(ctx, channelID, ts)
	if !ok {
		return ""
	}

	return formatReplySummary(rc, cp)
}

func (s *Slack) resolveThreadRoot(ctx context.Context, channelID, ts string) string {
	if channelID == "" || ts == "" {
		return ts
	}

	if s.msgThreadRootCache != nil {
		if id := encodeSlackID(channelID, ts); id != "" {
			if rootTS, ok := s.msgThreadRootCache.Get(id); ok && rootTS != "" {
				return rootTS
			}
		}
	}

	if s.sc == nil {
		return ts
	}

	lookupCtx, cancel := withSlackEventLookupTimeout(ctx)
	defer cancel()

	m, err := s.sc.GetConversationReply(lookupCtx, channelID, ts)
	if err != nil || m == nil {
		return ts
	}

	rootTS := ts
	if m.ThreadTimestamp != "" {
		rootTS = m.ThreadTimestamp
	}

	s.cacheThreadRoot(channelID, ts, rootTS)

	return rootTS
}

func isSlackIgnoredPinMessageSubtype(subType string) bool {
	return subType == slack.MsgSubTypePinnedItem || subType == slack.MsgSubTypeUnpinnedItem
}

func (s *Slack) slackMsgToEvent(ctx context.Context, channelID string, m slack.Msg) *bridge.Event {
	if isSlackIgnoredPinMessageSubtype(m.SubType) {
		return nil
	}

	ghost := s.msgAuthorGhost(ctx, &m)
	shortFieldMaxLen, omitFieldTitles := s.attachmentFormattingOpts()
	rawText, ok := formatSlackMsgOpts(&m, shortFieldMaxLen, omitFieldTitles)
	files := slackFilesToBridgeFiles(m.Files)

	if !ok && len(files) == 0 {
		return nil
	}

	text := ""
	if ok {
		text = s.cleanupMessage(ctx, rawText)
	}

	msgID := encodeSlackID(channelID, m.Timestamp)
	parentID := ""
	rootTS := m.Timestamp

	if m.ThreadTimestamp != "" && m.ThreadTimestamp != m.Timestamp {
		parentID = encodeSlackID(channelID, m.ThreadTimestamp)
		rootTS = m.ThreadTimestamp
	}

	wrapped := text
	if m.SubType == subTypeMeMessage {
		wrapped = wrapSlackMeMessage(text)
		if wrapped == "" && len(files) == 0 {
			return nil
		}
	}

	if wrapped != "" || m.SubType != subTypeMeMessage {
		s.cachePost(channelID, m.Timestamp, rootTS, ghost, text)
	}

	text = wrapped

	if parentID != "" && text != "" {
		text = utils.AppendMessageSuffix(strings.TrimRight(text, "\n"), s.formatReplySuffix(ctx, channelID, m.ThreadTimestamp))
	}

	return s.buildSlackMsgEvent(ctx, channelID, text, msgID, parentID, ghost, files, slackTSMillis(m.Timestamp))
}

func (s *Slack) buildSlackMsgEvent(
	ctx context.Context,
	channelID, text, msgID, parentID string,
	ghost *bridge.UserInfo,
	files []*bridge.File,
	createAt int64,
) *bridge.Event {
	if strings.HasPrefix(channelID, "D") {
		return &bridge.Event{
			Type: "direct_message",
			Data: &bridge.DirectMessageEvent{
				Text:      text,
				ChannelID: channelID,
				Sender:    ghost,
				Receiver:  s.resolveDMReceiver(ctx, ghost, channelID),
				MessageID: msgID,
				ParentID:  parentID,
				CreateAt:  createAt,
				Files:     files,
			},
		}
	}

	return &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			Text:        text,
			ChannelID:   channelID,
			Sender:      ghost,
			MessageType: s.channelMessageType(text),
			MessageID:   msgID,
			ParentID:    parentID,
			CreateAt:    createAt,
			Files:       files,
		},
	}
}

func (s *Slack) formatQuotedPostText(ctx context.Context, m *slack.Msg) string {
	text := s.cleanupMessage(ctx, m.Text)
	if text != "" {
		return text
	}

	if len(m.Attachments) > 0 {
		fallback := cmp.Or(strings.TrimSpace(m.Attachments[0].Fallback), strings.TrimSpace(m.Attachments[0].Text))
		if fallback != "" {
			return s.cleanupMessage(ctx, fallback)
		}
	}

	shortFieldMaxLen, omitFieldTitles := s.attachmentFormattingOpts()
	if rawText, ok := formatSlackMsgOpts(m, shortFieldMaxLen, omitFieldTitles); ok {
		return s.cleanupMessage(ctx, rawText)
	}

	return ""
}

func (s *Slack) findQuotedPost(ctx context.Context, channelID, postID, ts string, msgs []slack.Message) *bridge.QuotedPost {
	for i := range msgs {
		m := &msgs[i]
		if m.Timestamp != ts {
			continue
		}

		rootTS := ts
		parentID := ""

		if m.ThreadTimestamp != "" && m.ThreadTimestamp != ts {
			rootTS = m.ThreadTimestamp
			parentID = encodeSlackID(channelID, m.ThreadTimestamp)
		}

		text := s.formatQuotedPostText(ctx, &m.Msg)
		author := s.msgAuthorGhost(ctx, &m.Msg)
		s.cachePost(channelID, ts, rootTS, author, text)

		return &bridge.QuotedPost{
			ID:       postID,
			ParentID: parentID,
			Text:     text,
			Author:   author,
		}
	}

	return nil
}

func (s *Slack) cachedThreadRootTS(channelID, ts string) string {
	if s.msgThreadRootCache == nil {
		return ts
	}

	if rootTS, ok := s.msgThreadRootCache.Get(encodeSlackID(channelID, ts)); ok && rootTS != "" {
		return rootTS
	}

	return ts
}

func (s *Slack) GetPost(ctx context.Context, _, postID string) (*bridge.QuotedPost, error) {
	channelID, ts, ok := decodeSlackID(postID)
	if !ok {
		return nil, errors.New("invalid Slack post ID: " + postID)
	}

	if cached, ok := s.getCachedPostOnly(channelID, ts); ok && cached.message != "" {
		parentID := ""
		if cached.rootTS != "" && cached.rootTS != ts {
			parentID = encodeSlackID(channelID, cached.rootTS)
		}

		return &bridge.QuotedPost{
			ID:       postID,
			ParentID: parentID,
			Text:     cached.message,
			Author:   cached.sender,
		}, nil
	}

	if s.sc == nil {
		return nil, errors.New("slack client not initialized")
	}

	lookupTS := s.cachedThreadRootTS(channelID, ts)
	if lookupTS == ts {
		m, err := s.sc.GetConversationReply(ctx, channelID, ts)
		if err != nil {
			return nil, err
		}

		if m == nil {
			return nil, errors.New("post not found: " + postID)
		}

		if quoted := s.findQuotedPost(ctx, channelID, postID, ts, []slack.Message{*m}); quoted != nil {
			return quoted, nil
		}

		if m.ThreadTimestamp == "" || m.ThreadTimestamp == ts {
			return nil, errors.New("post not found: " + postID)
		}

		lookupTS = m.ThreadTimestamp
		s.cacheThreadRoot(channelID, ts, lookupTS)
	}

	msgs, err := s.sc.GetConversationReplies(ctx, channelID, lookupTS)
	if err != nil {
		return nil, err
	}

	if quoted := s.findQuotedPost(ctx, channelID, postID, ts, msgs); quoted != nil {
		return quoted, nil
	}

	return nil, errors.New("post not found: " + postID)
}

func (s *Slack) GetPostThread(ctx context.Context, postID string) []*bridge.Event {
	channelID, ts, ok := decodeSlackID(postID)
	if !ok {
		return []*bridge.Event{}
	}

	rootTS := s.resolveThreadRoot(ctx, channelID, ts)

	msgs, err := s.sc.GetConversationReplies(ctx, channelID, rootTS)
	if err != nil {
		logger.Errorf("slack: fetching thread %s: %s", postID, s.redactErr(err))
		return []*bridge.Event{}
	}

	return s.msgsToEvents(ctx, channelID, msgs)
}

func (s *Slack) GetChannelID(ctx context.Context, name, teamID string) string {
	name, isChan := strings.CutPrefix(name, "#")
	if name == "" {
		return ""
	}

	if isChan {
		if id := s.sc.GetCachedChannelID("#" + name); id != "" {
			return id
		}

		if isSlackIDWithPrefix(name, 'D') && strings.EqualFold(s.sc.GetCachedChannelID(name), name) {
			return ""
		}

		return s.sc.GetChannelID(ctx, "#"+name)
	}

	if chID, resolved := s.resolveNonChannelTarget(ctx, name); resolved {
		return chID
	}

	return s.sc.GetChannelID(ctx, name)
}

func (s *Slack) resolveNonChannelTarget(ctx context.Context, name string) (string, bool) {
	if isSlackIDWithPrefix(name, 'D') {
		return strings.ToUpper(name), true
	}

	if isSlackIDWithPrefix(name, 'U', 'W') {
		return s.GetDMChannelID(ctx, strings.ToUpper(name)), true
	}

	if chID := s.sc.GetCachedChannelID(name); chID != "" {
		return chID, true
	}

	if u := s.GetUserByUsername(ctx, name); u != nil && u.User != "" {
		return s.GetDMChannelID(ctx, u.User), true
	}

	return "", false
}

func (s *Slack) allowedLogin() error {
	rc := s.cfg.Current()
	// we only know which server we are connecting to when we actually are connected.
	// disconnect if we're not allowed
	if len(rc.Slack.Bridge.Restrict) > 0 {
		ok := slices.Contains(rc.Slack.Bridge.Restrict, s.sc.TeamDomain())
		if !ok {
			_ = s.sc.Disconnect()
			return errors.New("Not allowed to connect to " + s.sc.TeamDomain() + " slack")
		}
	}
	// we only know which user we are when we actually are connected.
	// disconnect if we're not allowed
	if len(rc.Slack.DenyUsers) > 0 {
		ok := slices.Contains(rc.Slack.DenyUsers, s.sc.CurrentUserName())
		if ok {
			_ = s.sc.Disconnect()
			return errors.New("not allowed to connect")
		}
	}

	return nil
}

func (s *Slack) loginToSlack(ctx context.Context, ourlog *logrus.Logger) (*slackclient.Client, error) {
	rc := s.cfg.Current()

	sc := slackclient.New(slackclient.Credentials{
		Login:    s.credentials.Login,
		Team:     s.credentials.Team,
		Pass:     s.credentials.Pass,
		Token:    s.credentials.Token,
		MFAToken: s.credentials.MFAToken,
	})
	sc.LazyPublicChannels = true
	sc.SkipTLSVerify = rc.Slack.SkipTLSVerify
	sc.Timeout = rc.ClientTimeout
	sc.UserAgent = config.UserAgent

	// Configure logging before Login() and launching handleSlack so log level
	// writes never race with concurrent client goroutines.
	configureBridgeLoggingWithState(ourlog, sc, &s.logState, rc)

	// Register reload hook before starting background goroutines so Logout
	// always observes a valid unregister function.
	s.unregisterReloadHook = s.cfg.RegisterReloadHook(func(newRC *config.RuntimeConfig) {
		configureBridgeLoggingWithState(ourlog, sc, &s.logState, newRC)
	})

	err := sc.LoginContext(ctx)
	if err != nil {
		s.unregisterReloadHook()
		s.unregisterReloadHook = nil

		return nil, err
	}

	s.sc = sc

	err = s.allowedLogin()
	if err != nil {
		s.unregisterReloadHook()
		s.unregisterReloadHook = nil

		return nil, err
	}

	wsCtx, wsCancel := context.WithCancel(ctx)
	s.wsCtx = wsCtx
	s.wsCancel = wsCancel

	// Prefetch workspace users with a short inline wait budget so small
	// workspaces finish before onConnect while large ones do not stall login.
	sc.StartUserPrefetch(wsCtx, slackUserPrefetchWait, s.onUsersLoaded)

	ctxErr := ctx.Err()
	if ctxErr != nil || s.loggedOut.Load() {
		s.abortStartup(sc, wsCancel)

		return nil, cmp.Or(ctxErr, context.Canceled)
	}

	s.connected.Store(true)

	s.goTracked(func() {
		s.handleSlack(wsCtx)
	})

	s.triggerOnConnect(wsCtx, false)

	return s.sc, nil
}

func (s *Slack) abortStartup(sc *slackclient.Client, wsCancel context.CancelFunc) {
	s.loggedOut.Store(true)
	s.closeDone()
	wsCancel()

	if s.unregisterReloadHook != nil {
		s.unregisterReloadHook()
		s.unregisterReloadHook = nil
	}

	_ = sc.Logout()
}

func (s *Slack) goTracked(fn func()) bool {
	s.workerMu.Lock()
	if s.loggedOut.Load() {
		s.workerMu.Unlock()

		return false
	}

	s.wg.Add(1)
	s.workerMu.Unlock()

	go func() {
		defer s.wg.Done()

		fn()
	}()

	return true
}

func (s *Slack) cachedNickForUser(userID string) string {
	if s == nil || userID == "" {
		return ""
	}

	s.RLock()
	nick := s.nickByUser[userID]
	s.RUnlock()

	return nick
}

func (s *Slack) isLogExcludedUser(userID string, names ...string) bool {
	if s == nil || s.cfg == nil {
		return false
	}

	return s.isLogExcludedUserWithCfg(&s.cfg.Current().Slack.Bridge, userID, names...)
}

func (s *Slack) isLogExcludedUserWithCfg(brCfg *config.BridgeConfig, userID string, names ...string) bool {
	if s == nil || !brCfg.HasLogExcludeUsers() {
		return false
	}

	if brCfg.IsLogExcludedUser(userID) || brCfg.IsLogExcludedUser(names...) {
		return true
	}

	if nick := s.cachedNickForUser(userID); nick != "" && brCfg.IsLogExcludedUser(nick) {
		return true
	}

	if userID != "" && s.sc != nil {
		if u := s.sc.GetCachedUser(userID); u != nil {
			realName := cmp.Or(u.RealName, u.Profile.RealName)

			return brCfg.IsLogExcludedUser(
				u.Name,
				sanitizeSlackNick(u.Name),
				u.Profile.DisplayName,
				sanitizeSlackNick(u.Profile.DisplayName),
				realName,
				sanitizeSlackNick(realName),
			)
		}
	}

	return false
}

func (s *Slack) IsLogExcludedChannelID(channelID string) bool {
	return s.isLogExcludedChannel(channelID)
}

func (s *Slack) isLogExcludedChannel(channelID string) bool {
	if s == nil || s.cfg == nil {
		return false
	}

	return s.isLogExcludedChannelWithCfg(&s.cfg.Current().Slack.Bridge, channelID)
}

func (s *Slack) isLogExcludedChannelWithCfg(brCfg *config.BridgeConfig, channelID string) bool {
	if s == nil || channelID == "" || channelID[0] == 'D' || channelID[0] == 'd' || !brCfg.HasLogExcludeChannels() {
		return false
	}

	if brCfg.IsLogExcludedChannel(channelID) {
		return true
	}

	if s.sc == nil {
		return false
	}

	name := s.sc.GetCachedChannelName(channelID)

	return name != "" && brCfg.IsLogExcludedChannel(name)
}

func isSlackSystemMessageSubtype(subType string) bool {
	switch subType {
	case "channel_join", "channel_leave", "group_join", "group_leave",
		eventChannelTopic, eventGroupTopic, eventChannelPurpose, eventGroupPurpose,
		"channel_name", "group_name", "channel_archive", "group_archive",
		"channel_unarchive", "group_unarchive", "channel_posting_permissions",
		"channel_convert_to_private", "channel_convert_to_public":
		return true
	default:
		return false
	}
}

func (s *Slack) isLogExcludedSlackMsgWithCfg(brCfg *config.BridgeConfig, msg *slack.Msg) bool {
	if s == nil || msg == nil || !brCfg.HasLogExcludeUsers() {
		return false
	}

	if s.isLogExcludedUserWithCfg(brCfg, msg.User, msg.Username, sanitizeSlackNick(msg.Username), msg.BotID) {
		return true
	}

	if msg.BotProfile != nil {
		return s.isLogExcludedUserWithCfg(brCfg, msg.BotProfile.ID, msg.BotProfile.Name, sanitizeSlackNick(msg.BotProfile.Name))
	}

	return false
}

func (s *Slack) isLogExcludedMessageEvent(ev *slack.MessageEvent) bool {
	if s == nil || s.cfg == nil || ev == nil {
		return false
	}

	return s.isLogExcludedMessageEventWithCfg(&s.cfg.Current().Slack.Bridge, ev)
}

func (s *Slack) isLogExcludedMessageEventWithCfg(brCfg *config.BridgeConfig, ev *slack.MessageEvent) bool {
	if s == nil || ev == nil || (!brCfg.HasLogExcludeUsers() && !brCfg.HasLogExcludeChannels()) {
		return false
	}

	if brCfg.HasLogExcludeUsers() &&
		(s.isLogExcludedSlackMsgWithCfg(brCfg, &ev.Msg) ||
			s.isLogExcludedSlackMsgWithCfg(brCfg, ev.SubMessage) ||
			s.isLogExcludedSlackMsgWithCfg(brCfg, ev.PreviousMessage)) {
		return true
	}

	if !brCfg.HasLogExcludeChannels() || isSlackSystemMessageSubtype(ev.SubType) {
		return false
	}

	_, _, isSlackbot := classifySlackMessageAuthor(ev)
	if !isSlackbot && ev.SubType == subTypeMessageDeleted {
		isSlackbot = isSlackbotMessage(ev.PreviousMessage)
	}

	return !isSlackbot && s.isLogExcludedChannelWithCfg(brCfg, ev.Channel)
}

func rtmEventUserAndChannel(data any) (string, string) {
	switch ev := data.(type) {
	case *slack.ReactionAddedEvent:
		if ev != nil {
			return ev.User, ev.Item.Channel
		}
	case *slack.ReactionRemovedEvent:
		if ev != nil {
			return ev.User, ev.Item.Channel
		}
	case *slack.StarAddedEvent:
		if ev != nil {
			return ev.User, ev.Item.Channel
		}
	case *slack.StarRemovedEvent:
		if ev != nil {
			return ev.User, ev.Item.Channel
		}
	case *slack.PinAddedEvent:
		if ev != nil {
			return ev.User, slackPinChannel(ev.Item.Channel, ev.Channel, ev.Item.Message)
		}
	case *slack.PinRemovedEvent:
		if ev != nil {
			return ev.User, slackPinChannel(ev.Item.Channel, ev.Channel, ev.Item.Message)
		}
	case *slack.UserTypingEvent:
		if ev != nil {
			return ev.User, ev.Channel
		}
	}

	return "", ""
}

func (s *Slack) isLogExcludedSlackUser(u slack.User) bool {
	if s == nil || s.cfg == nil {
		return false
	}

	return s.isLogExcludedSlackUserWithCfg(&s.cfg.Current().Slack.Bridge, u)
}

func (s *Slack) isLogExcludedSlackUserWithCfg(brCfg *config.BridgeConfig, u slack.User) bool {
	if s == nil || !brCfg.HasLogExcludeUsers() {
		return false
	}

	realName := cmp.Or(u.RealName, u.Profile.RealName)

	return s.isLogExcludedUserWithCfg(
		brCfg,
		u.ID,
		u.Name,
		sanitizeSlackNick(u.Name),
		u.Profile.DisplayName,
		sanitizeSlackNick(u.Profile.DisplayName),
		realName,
		sanitizeSlackNick(realName),
	)
}

func (s *Slack) isLogExcludedPresenceChangeWithCfg(brCfg *config.BridgeConfig, ev *slack.PresenceChangeEvent) bool {
	if ev == nil || !brCfg.HasLogExcludeUsers() {
		return false
	}

	if ev.User != "" && s.isLogExcludedUserWithCfg(brCfg, ev.User) {
		return true
	}

	if len(ev.Users) == 0 {
		return false
	}

	for _, uid := range ev.Users {
		if !s.isLogExcludedUserWithCfg(brCfg, uid) {
			return false
		}
	}

	return true
}

func rtmUserStructEvent(data any) (slack.User, bool, bool) {
	switch ev := data.(type) {
	case *slack.UserChangeEvent:
		if ev == nil {
			return slack.User{}, false, true
		}

		return ev.User, true, true
	case *slack.UserProfileChangedEvent:
		if ev == nil {
			return slack.User{}, false, true
		}

		return ev.User, true, true
	case *slack.UserStatusChangedEvent:
		if ev == nil {
			return slack.User{}, false, true
		}

		return ev.User, true, true
	case *slack.TeamJoinEvent:
		if ev == nil {
			return slack.User{}, false, true
		}

		return ev.User, true, true
	default:
		return slack.User{}, false, false
	}
}

func (s *Slack) isLogExcludedRTMUserEventWithCfg(brCfg *config.BridgeConfig, data any) (bool, bool) {
	if u, ok, handled := rtmUserStructEvent(data); handled {
		return ok && s.isLogExcludedSlackUserWithCfg(brCfg, u), true
	}

	switch ev := data.(type) {
	case *slack.MemberJoinedChannelEvent:
		return ev != nil && (s.isLogExcludedUserWithCfg(brCfg, ev.User) || s.isLogExcludedUserWithCfg(brCfg, ev.Inviter)), true
	case *slack.MemberLeftChannelEvent:
		return ev != nil && s.isLogExcludedUserWithCfg(brCfg, ev.User), true
	case *slack.ManualPresenceChangeEvent:
		return ev != nil && s.sc != nil && s.isLogExcludedUserWithCfg(brCfg, s.sc.UserID()), true
	default:
		return false, false
	}
}

func (s *Slack) isLogExcludedRTMEvent(msg slack.RTMEvent) bool {
	if s == nil || s.cfg == nil {
		return false
	}

	brCfg := &s.cfg.Current().Slack.Bridge
	if !brCfg.HasLogExcludeUsers() && !brCfg.HasLogExcludeChannels() {
		return false
	}

	switch ev := msg.Data.(type) {
	case *slack.MessageEvent:
		return s.isLogExcludedMessageEventWithCfg(brCfg, ev)
	case *slack.PresenceChangeEvent:
		return s.isLogExcludedPresenceChangeWithCfg(brCfg, ev)
	case *slack.UnmarshallingErrorEvent:
		if ev == nil {
			return false
		}

		userID, chanID := extractUnmappedUserAndChannel(unmappedRawEvent(ev.ErrorObj))

		return s.isLogExcludedUserWithCfg(brCfg, userID) || s.isLogExcludedChannelWithCfg(brCfg, chanID)
	default:
		if excluded, handled := s.isLogExcludedRTMUserEventWithCfg(brCfg, msg.Data); handled {
			return excluded
		}

		userID, chanID := rtmEventUserAndChannel(msg.Data)

		return s.isLogExcludedUserWithCfg(brCfg, userID) || s.isLogExcludedChannelWithCfg(brCfg, chanID)
	}
}

func (s *Slack) redactLogs() bool {
	return s != nil && s.cfg.RedactMessageLogsEnabled()
}

func (s *Slack) redactVal(v string) string {
	return config.RedactLogValue(s.redactLogs(), v)
}

func (s *Slack) redactErr(err error) error {
	return config.RedactLogError(s.redactLogs(), err)
}

func formatRedactedSlackMsg(rmsg *slack.MessageEvent) string {
	if rmsg == nil {
		return "<nil>"
	}

	return fmt.Sprintf("channel=%s ts=%s threadTS=%s user=%s subType=%s text=%s files=%d",
		rmsg.Channel, rmsg.Timestamp, rmsg.ThreadTimestamp, rmsg.User, rmsg.SubType, config.RedactLogPayload(rmsg.Text), len(rmsg.Files))
}

func (s *Slack) debugReactionEvent(label, userID, channelID, itemTS, reaction string, ev any) {
	if !s.debugUserChannelEnabled(userID, channelID) {
		return
	}

	if s.redactLogs() {
		logger.Debugf("%s user=%s channel=%s itemTS=%s reaction=%s", label, userID, channelID, itemTS, config.RedactLogPayload(reaction))

		return
	}

	logger.Debugf("%s msg %#v", label, ev)
}

func (s *Slack) debugReceivingMessage(rmsg *slack.MessageEvent) {
	if !logger.Logger.IsLevelEnabled(logrus.DebugLevel) || s.isLogExcludedMessageEvent(rmsg) {
		return
	}

	if s.redactLogs() {
		logger.Debugf("handleSlackActionPost: receiving msg %s", formatRedactedSlackMsg(rmsg))

		return
	}

	logger.Debugf("handleSlackActionPost: receiving msg %#v", rmsg)
}

func (s *Slack) debugUserChannelEnabled(userID, channelID string) bool {
	return logger.Logger.IsLevelEnabled(logrus.DebugLevel) && !s.isLogExcludedUser(userID) && !s.isLogExcludedChannel(channelID)
}

func (s *Slack) handleSlack(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-s.sc.IncomingEvents():
			if !ok {
				return
			}

			if logger.Logger.IsLevelEnabled(logrus.TraceLevel) && !s.isLogExcludedRTMEvent(msg) {
				if s.redactLogs() {
					logger.Tracef("handleSlack type=%s dataType=%T [redacted]", msg.Type, msg.Data)
				} else {
					logger.Tracef("handleSlack %s", spew.Sdump(msg))
				}
			}

			s.handleSlackEvent(ctx, msg)
		}
	}
}

func (s *Slack) handleSlackEvent(ctx context.Context, msg slack.RTMEvent) {
	switch ev := msg.Data.(type) {
	case *slack.MessageEvent:
		switch ev.SubType {
		case "group_join", "channel_join", "group_leave", "channel_leave",
			slack.MsgSubTypePinnedItem, slack.MsgSubTypeUnpinnedItem:
		default:
			s.handleSlackActionPost(ctx, ev)
		}
	case *slack.MemberLeftChannelEvent:
		s.handleMemberLeftChannel(ctx, ev)
	case *slack.MemberJoinedChannelEvent:
		s.handleMemberJoinedChannel(ctx, ev)
	case *slack.ReactionAddedEvent:
		s.debugReactionEvent("ReactionAdded", ev.User, ev.Item.Channel, ev.Item.Timestamp, ev.Reaction, ev)
		s.handleSlackReaction(ctx, ev.User, ev.Item.Channel, ev.Item.Timestamp, ev.Reaction, true)
	case *slack.ReactionRemovedEvent:
		s.debugReactionEvent("ReactionRemoved", ev.User, ev.Item.Channel, ev.Item.Timestamp, ev.Reaction, ev)

		s.handleSlackReaction(ctx, ev.User, ev.Item.Channel, ev.Item.Timestamp, ev.Reaction, false)
	case *slack.PresenceChangeEvent:
		s.handlePresenceChange(ev.User, ev.Users, ev.Presence)
	case *slack.ManualPresenceChangeEvent:
		s.handlePresenceChange(s.sc.UserID(), nil, ev.Presence)
	case *slack.UserChangeEvent:
		s.sc.UpdateUser(ev.User)
		s.emitUserUpdate(ctx, ev.User)
	case *slack.UserProfileChangedEvent:
		s.sc.UpdateUser(ev.User)
		s.emitUserUpdate(ctx, ev.User)
	case *slack.UserStatusChangedEvent:
		s.handleUserStatusChanged(ctx, ev.User)
	case *slack.TeamJoinEvent:
		s.sc.UpdateUser(ev.User)
		s.emitUserUpdate(ctx, ev.User)
	case *slack.LatencyReport:
		s.sc.NotifyPong()
	default:
		if !s.handleSlackItemEvent(ctx, msg.Data) {
			s.handleSlackLifecycleEvent(ctx, msg.Data)
		}
	}
}

func (s *Slack) handleSlackConnected(ctx context.Context) {
	if s.loggedOut.Load() || s.authExpired.Load() {
		return
	}

	if s.sc != nil {
		s.sc.SetWSConnected(true)
	}

	if !s.wasDisconnected.CompareAndSwap(true, false) {
		return
	}

	if s.sc != nil {
		s.sc.InvalidateChannels()
	}

	if discAt := s.disconnectedAt.Swap(0); discAt > 0 && s.sc != nil {
		if s.shouldInvalidateCachesOnReconnect(discAt) {
			s.sc.InvalidateCaches()

			s.Lock()
			clear(s.userByNick)
			clear(s.nickByUser)
			s.Unlock()

			s.sc.StartUserPrefetch(ctx, 0, s.onUsersLoaded)
		}
	}

	s.triggerOnConnect(ctx, true)
}

func (s *Slack) triggerOnConnect(ctx context.Context, refreshChannels bool) {
	if s.onConnect == nil || s.loggedOut.Load() || s.authExpired.Load() {
		return
	}

	s.onConnectMu.Lock()
	if s.onConnectRunning {
		s.onConnectPending = true
		s.onConnectPendingRefresh = s.onConnectPendingRefresh || refreshChannels
		s.onConnectMu.Unlock()

		return
	}

	s.onConnectRunning = true
	s.onConnectMu.Unlock()

	// Do not track runOnConnectLoop in s.wg: s.onConnect belongs to mm-go-irckit's
	// lifecycle (u.sessionWg) and can block on login readiness before br.Logout()
	// returns on abort, which would deadlock s.wg.Wait().
	go s.runOnConnectLoop(ctx, refreshChannels)
}

func (s *Slack) clearOnConnectState() {
	s.onConnectMu.Lock()
	s.onConnectRunning = false
	s.onConnectPending = false
	s.onConnectPendingRefresh = false
	s.onConnectMu.Unlock()
}

func (s *Slack) consumePendingOnConnect(ctx context.Context, refreshChannels *bool) bool {
	s.onConnectMu.Lock()
	if !s.onConnectPending || ctx.Err() != nil || s.loggedOut.Load() || s.authExpired.Load() {
		s.onConnectRunning = false
		s.onConnectPending = false
		s.onConnectPendingRefresh = false
		s.onConnectMu.Unlock()

		return false
	}

	*refreshChannels = s.onConnectPendingRefresh
	s.onConnectPending = false
	s.onConnectPendingRefresh = false
	s.onConnectMu.Unlock()

	return true
}

func (s *Slack) runReconnectChannelRefresh(ctx context.Context) bool {
	startGen := s.reconnectRefreshGen.Load()
	if s.refreshChannelsOnReconnect(ctx) {
		if s.canRunDeferredReconnectRefresh(ctx, startGen) && s.reconnectRefreshGen.CompareAndSwap(startGen, startGen+1) {
			s.cancelReconnectRefreshRetry()

			return true
		}

		return false
	}

	s.scheduleReconnectRefreshRetry(ctx, startGen)

	return false
}

func (s *Slack) runOnConnectLoop(ctx context.Context, refreshChannels bool) {
	for {
		if ctx.Err() != nil || s.loggedOut.Load() || s.authExpired.Load() {
			s.clearOnConnectState()

			return
		}

		runConnect := !refreshChannels || s.runReconnectChannelRefresh(ctx)

		if runConnect && ctx.Err() == nil && !s.loggedOut.Load() && !s.authExpired.Load() {
			s.onConnect()
		}

		if !s.consumePendingOnConnect(ctx, &refreshChannels) {
			return
		}
	}
}

func (s *Slack) refreshChannelsOnReconnect(ctx context.Context) bool {
	if s.sc == nil {
		return true
	}

	delay := slackReconnectRefreshBackoff

	for attempt := 1; attempt <= slackReconnectRefreshAttempts; attempt++ {
		if ctx.Err() != nil || s.loggedOut.Load() || s.authExpired.Load() {
			return false
		}

		_, err := s.sc.RefreshConversationsContext(ctx)
		if err == nil {
			return true
		}

		if logger != nil {
			logger.Warnf("slack: reconnect channel refresh attempt %d/%d failed: %v", attempt, slackReconnectRefreshAttempts, s.redactErr(err))
		}

		if attempt == slackReconnectRefreshAttempts {
			s.sc.InvalidateChannels()

			return false
		}

		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()

			return false
		case <-s.done:
			timer.Stop()

			return false
		}

		delay *= 2
	}

	return false
}

func (s *Slack) cancelReconnectRefreshRetry() {
	s.onConnectMu.Lock()
	cancel := s.reconnectRetryCancel
	s.reconnectRetryCancel = nil
	s.onConnectMu.Unlock()

	if cancel != nil {
		cancel()
	}
}

func (s *Slack) finishReconnectRefreshRetry(retryID uint64, cancel context.CancelFunc) {
	cancel()
	s.onConnectMu.Lock()
	if s.reconnectRetryID == retryID {
		s.reconnectRetryCancel = nil
	}
	s.onConnectMu.Unlock()
}

func (s *Slack) scheduleReconnectRefreshRetry(ctx context.Context, startGen uint64) {
	if s.sc == nil || !s.canRunDeferredReconnectRefresh(ctx, startGen) {
		return
	}

	s.onConnectMu.Lock()
	if !s.canRunDeferredReconnectRefresh(ctx, startGen) ||
		(s.reconnectRetryCancel != nil && s.reconnectRetryGen == startGen) {
		s.onConnectMu.Unlock()

		return
	}

	prevCancel := s.reconnectRetryCancel
	retryCtx, cancel := context.WithCancel(ctx)
	s.reconnectRetryID++
	retryID := s.reconnectRetryID
	s.reconnectRetryCancel = cancel
	s.reconnectRetryGen = startGen
	s.onConnectMu.Unlock()

	if prevCancel != nil {
		prevCancel()
	}

	delay := slackReconnectDeferredRetry

	started := s.goTracked(func() {
		defer s.finishReconnectRefreshRetry(retryID, cancel)

		s.runDeferredReconnectRefresh(ctx, retryCtx, startGen, delay)
	})
	if !started {
		s.finishReconnectRefreshRetry(retryID, cancel)
	}
}

func (s *Slack) canRunDeferredReconnectRefresh(ctx context.Context, startGen uint64) bool {
	return ctx.Err() == nil && !s.loggedOut.Load() && !s.authExpired.Load() &&
		!s.wasDisconnected.Load() && s.reconnectRefreshGen.Load() == startGen
}

func (s *Slack) runDeferredReconnectRefresh(parentCtx, retryCtx context.Context, startGen uint64, delay time.Duration) {
	for attempt := 1; attempt <= slackReconnectDeferredAttempts; attempt++ {
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-retryCtx.Done():
			timer.Stop()

			return
		case <-s.done:
			timer.Stop()

			return
		}

		if !s.canRunDeferredReconnectRefresh(retryCtx, startGen) {
			return
		}

		_, err := s.sc.RefreshConversationsContext(retryCtx)
		if err == nil {
			if s.canRunDeferredReconnectRefresh(retryCtx, startGen) && s.reconnectRefreshGen.CompareAndSwap(startGen, startGen+1) {
				s.triggerOnConnect(parentCtx, false)
			}

			return
		}

		if logger != nil {
			logger.Warnf("slack: deferred reconnect channel refresh attempt %d/%d failed: %v", attempt, slackReconnectDeferredAttempts, s.redactErr(err))
		}

		delay *= 2
	}

	if s.canRunDeferredReconnectRefresh(retryCtx, startGen) && s.reconnectRefreshGen.CompareAndSwap(startGen, startGen+1) {
		s.triggerOnConnect(parentCtx, false)
	}
}

func (s *Slack) shouldInvalidateCachesOnReconnect(discAt int64) bool {
	thresh := 15 * time.Minute

	if s.cfg == nil {
		return time.Since(time.Unix(discAt, 0)) >= thresh
	}

	rc := s.cfg.Current()
	if rc == nil {
		return time.Since(time.Unix(discAt, 0)) >= thresh
	}

	if rc.Slack.ForceSyncOnReconnect {
		return true
	}

	if rc.Slack.HeavySyncThreshold > 0 {
		thresh = rc.Slack.HeavySyncThreshold
	}

	return time.Since(time.Unix(discAt, 0)) >= thresh
}

func (s *Slack) handleSlackDisconnected(ev *slack.DisconnectedEvent) {
	if s.loggedOut.Load() {
		return
	}

	if logger != nil {
		logger.Debugf("disconnected event received (intentional=%v, cause=%v)", ev.Intentional, s.redactErr(ev.Cause))
	}

	if s.sc != nil {
		s.sc.SetWSConnected(false)
	}

	if !ev.Intentional {
		if s.wasDisconnected.CompareAndSwap(false, true) {
			s.disconnectedAt.Store(time.Now().Unix())
		}
	}

	s.reconnectRefreshGen.Add(1)
	s.cancelReconnectRefreshRetry()

	if !ev.Intentional && s.onWsError != nil {
		cause := ev.Cause
		if errors.Is(cause, slackclient.ErrRoutineReconnect) {
			cause = bridge.WrapRoutineReconnect(cause)
		}

		s.onWsError(cause)
	}
}

func (s *Slack) handleSlackConnectionError(ev *slack.ConnectionErrorEvent) {
	if s.loggedOut.Load() || ev == nil {
		return
	}

	if logger != nil {
		logger.Warnf("slack RTM connection error (attempt %d, backoff %s): %v", ev.Attempt, ev.Backoff, s.redactErr(ev.ErrorObj))
	}

	if s.sc != nil {
		s.sc.SetWSConnected(false)
	}

	if s.wasDisconnected.CompareAndSwap(false, true) {
		s.disconnectedAt.Store(time.Now().Unix())
	}

	s.reconnectRefreshGen.Add(1)
	s.cancelReconnectRefreshRetry()

	if s.onWsError != nil {
		s.onWsError(ev.ErrorObj)
	}
}

func (s *Slack) handleSlackInvalidAuth() {
	if s.loggedOut.Load() || !s.authExpired.CompareAndSwap(false, true) {
		return
	}

	if logger != nil {
		logger.Warn("invalid auth event received — Slack session expired or revoked")
	}

	s.connected.Store(false)
	s.reconnectRefreshGen.Add(1)
	s.cancelReconnectRefreshRetry()

	if s.sc != nil {
		s.sc.MarkAuthExpired()
	}

	if s.onWsError != nil {
		s.onWsError(bridge.WrapAuthExpired(slackclient.ErrAuthExpired))
	}
}

func (s *Slack) handleUserStatusChanged(ctx context.Context, user slack.User) {
	s.sc.UpdateUser(user)
	s.emitUserUpdate(ctx, user)

	if user.ID != "" && user.ID != s.sc.UserID() && !s.HasCustomStatus(user.ID) && s.eventChan != nil {
		s.sendEvent(&bridge.Event{
			Type: "status_change",
			Data: &bridge.StatusChangeEvent{
				UserID: user.ID,
				Status: statusOnline,
			},
		})
	}
}

func (s *Slack) emitUserUpdate(ctx context.Context, user slack.User) {
	if s.eventChan == nil {
		return
	}

	target := &user
	if user.ID != "" && s.sc != nil {
		if cached := s.sc.GetUserContext(ctx, user.ID); cached != nil {
			target = cached
		}
	}

	info := s.createUser(target)
	if info == nil || info.User == "" {
		return
	}

	s.sendEvent(&bridge.Event{
		Type: eventUserUpdated,
		Data: &bridge.UserUpdateEvent{
			User: info,
		},
	})
}

func slackPinChannel(itemChannel, evChannel string, itemMsg *slack.Message) string {
	if ch := cmp.Or(itemChannel, evChannel); ch != "" {
		return ch
	}

	if itemMsg != nil {
		return itemMsg.Channel
	}

	return ""
}

func (s *Slack) dispatchPinEvent(ctx context.Context, label, userID, channelID string, ev any, itemMsg *slack.Message, fallbackTS, kind string) {
	if s.debugUserChannelEnabled(userID, channelID) {
		if s.redactLogs() {
			ts := fallbackTS
			if itemMsg != nil && itemMsg.Timestamp != "" {
				ts = itemMsg.Timestamp
			}

			logger.Debugf("%s user=%s channel=%s ts=%s [redacted]", label, userID, channelID, ts)
		} else {
			logger.Debugf("%s msg %#v", label, ev)
		}
	}

	if itemMsg != nil && channelID != "" {
		s.handleItemPin(ctx, userID, channelID, itemMsg, fallbackTS, kind)
	}
}

func (s *Slack) handleSlackItemEvent(ctx context.Context, data any) bool {
	switch ev := data.(type) {
	case *slack.PinAddedEvent:
		if ev != nil {
			s.dispatchPinEvent(ctx, "PinAdded", ev.User, slackPinChannel(ev.Item.Channel, ev.Channel, ev.Item.Message), ev, ev.Item.Message, ev.Item.Timestamp, subTypePinAdded)
		}

		return true
	case *slack.PinRemovedEvent:
		if ev != nil {
			s.dispatchPinEvent(ctx, "PinRemoved", ev.User, slackPinChannel(ev.Item.Channel, ev.Channel, ev.Item.Message), ev, ev.Item.Message, ev.Item.Timestamp, subTypePinRemoved)
		}

		return true
	default:
		return false
	}
}

func (s *Slack) handleSlackLifecycleEvent(ctx context.Context, data any) {
	switch ev := data.(type) {
	case *slack.ChannelCreatedEvent:
		s.emitChannelCreate(ev.Channel.ID, ev.Channel.Name, s.isSelfUserID(ev.Channel.Creator))
	case *slack.GroupCreatedEvent:
		s.emitChannelCreate(ev.Channel.ID, ev.Channel.Name, true)
	case *slack.ChannelRenameEvent:
		s.emitChannelUpdate(ev.Channel.ID, ev.Channel.Name)
	case *slack.GroupRenameEvent:
		s.emitChannelUpdate(ev.Group.ID, ev.Group.Name)
	case *slack.ChannelDeletedEvent:
		s.emitChannelDelete(ev.Channel)
	case *slack.ChannelArchiveEvent:
		s.emitChannelDelete(ev.Channel)
	case *slack.GroupArchiveEvent:
		s.emitChannelDelete(ev.Channel)
	case *slack.ChannelJoinedEvent:
		s.emitChannelAdd(ctx, ev.Channel.ID, ev.Channel.Name)
	case *slack.GroupJoinedEvent:
		s.emitChannelAdd(ctx, ev.Channel.ID, ev.Channel.Name)
	case *slack.ChannelLeftEvent:
		s.emitChannelRemove(ctx, ev.Channel)
	case *slack.GroupLeftEvent:
		s.emitChannelRemove(ctx, ev.Channel)
	case *slack.UserTypingEvent:
		s.handleSlackTyping(ctx, ev)
	default:
		if !s.handleSlackIMLifecycleEvent(data) {
			s.handleSlackConnectionEvent(ctx, data)
		}
	}
}

func (s *Slack) handleSlackIMLifecycleEvent(data any) bool {
	if s.sc == nil {
		return false
	}

	switch ev := data.(type) {
	case *slack.IMCreatedEvent:
		peerID := ""
		if !s.isSelfUserID(ev.User) {
			peerID = ev.User
		}

		s.sc.SetDMChannelOpen(ev.Channel.ID, peerID)

		return true
	case *slack.IMOpenEvent:
		// im_open.user is the actor who opened the DM (self), not the DM peer.
		s.sc.SetDMChannelOpen(ev.Channel, "")

		return true
	case *slack.IMCloseEvent:
		s.sc.SetChannelJoined(ev.Channel, false)

		return true
	case *slack.GroupOpenEvent:
		s.sc.SetChannelJoined(ev.Channel, true)

		return true
	default:
		return false
	}
}

const slackEventLookupTimeout = 5 * time.Second

func (s *Slack) ensureChannelMembershipCached(ctx context.Context, channelID string) {
	if channelID == "" || s.sc == nil || s.sc.HasChannelMembership(channelID) {
		return
	}

	lookupCtx, cancel := context.WithTimeout(ctx, slackEventLookupTimeout)
	defer cancel()

	_, _ = s.sc.GetConversationInfo(lookupCtx, channelID)
}

func (s *Slack) handleSlackConnectionEvent(ctx context.Context, data any) {
	switch ev := data.(type) {
	case *slack.ConnectedEvent:
		s.handleSlackConnected(ctx)
	case *slack.DisconnectedEvent:
		s.handleSlackDisconnected(ev)
	case *slack.ConnectionErrorEvent:
		s.handleSlackConnectionError(ev)
	case *slack.InvalidAuthEvent:
		s.handleSlackInvalidAuth()
	case *slack.RTMError:
		logger.Warnf("slack RTM error (code %d): %s", ev.Code, s.redactVal(ev.Msg))
	case *slack.IncomingEventError:
		logger.Warnf("slack RTM incoming event error: %v", s.redactErr(ev.ErrorObj))
	case *slack.UnmarshallingErrorEvent:
		s.logSlackUnmarshallingError(logger, ev)
	case *slack.RateLimitEvent:
		logger.Warn("slack RTM rate limit warning")
	}
}

const slackMaxUnmappedRawLogBytes = 4096

var slackTokenRegexp = regexp.MustCompile(`xox[a-z]-[A-Za-z0-9._%+/=-]+`)

func redactSlackTokensBytes(b []byte) []byte {
	if !bytes.Contains(b, []byte("xox")) {
		return b
	}

	return slackTokenRegexp.ReplaceAll(b, []byte("[REDACTED]"))
}

func redactSlackTokensString(s string) string {
	if !strings.Contains(s, "xox") {
		return s
	}

	return slackTokenRegexp.ReplaceAllString(s, "[REDACTED]")
}

func extractJSONStringOrID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}

	var s string

	err := json.Unmarshal(raw, &s)
	if err == nil {
		return s
	}

	var obj struct {
		ID string `json:"id"`
	}

	err = json.Unmarshal(raw, &obj)
	if err == nil {
		return obj.ID
	}

	return ""
}

func extractUnmappedUserAndChannel(raw json.RawMessage) (string, string) {
	if len(raw) == 0 {
		return "", ""
	}

	var fields struct {
		User      json.RawMessage `json:"user"`
		UserID    json.RawMessage `json:"user_id"`
		Channel   json.RawMessage `json:"channel"`
		ChannelID json.RawMessage `json:"channel_id"`
	}

	err := json.Unmarshal(raw, &fields)
	if err != nil {
		return "", ""
	}

	userID := cmp.Or(extractJSONStringOrID(fields.User), extractJSONStringOrID(fields.UserID))
	chanID := cmp.Or(extractJSONStringOrID(fields.Channel), extractJSONStringOrID(fields.ChannelID))

	return userID, chanID
}

func (s *Slack) isLogExcludedUnmarshallingError(ev *slack.UnmarshallingErrorEvent) bool {
	if s == nil || s.cfg == nil || ev == nil {
		return false
	}

	brCfg := &s.cfg.Current().Slack.Bridge
	if !brCfg.HasLogExcludeUsers() && !brCfg.HasLogExcludeChannels() {
		return false
	}

	userID, chanID := extractUnmappedUserAndChannel(unmappedRawEvent(ev.ErrorObj))

	return s.isLogExcludedUserWithCfg(brCfg, userID) || s.isLogExcludedChannelWithCfg(brCfg, chanID)
}

func (s *Slack) logSlackUnmarshallingError(log *logrus.Entry, ev *slack.UnmarshallingErrorEvent) {
	if log == nil || log.Logger == nil || ev == nil || !log.Logger.IsLevelEnabled(logrus.DebugLevel) {
		return
	}

	if s.isLogExcludedUnmarshallingError(ev) {
		return
	}

	logSlackUnmarshallingErrorWithRedact(log, ev, s.redactLogs())
}

func logSlackUnmarshallingError(log *logrus.Entry, ev *slack.UnmarshallingErrorEvent) {
	logSlackUnmarshallingErrorWithRedact(log, ev, false)
}

func logSlackUnmarshallingErrorWithRedact(log *logrus.Entry, ev *slack.UnmarshallingErrorEvent, redact bool) {
	if log == nil || log.Logger == nil || ev == nil || !log.Logger.IsLevelEnabled(logrus.DebugLevel) {
		return
	}

	errText := "<nil>"
	if ev.ErrorObj != nil {
		errText = redactSlackTokensString(ev.ErrorObj.Error())
		if redact {
			errText = config.RedactLogPayload(errText)
		}
	}

	raw := unmappedRawEvent(ev.ErrorObj)
	if len(raw) > 0 {
		if redact {
			log.Debugf("slack RTM unmarshalling error: %s: %s", errText, config.RedactLogPayloadBytes(len(raw)))

			return
		}

		raw = redactSlackTokensBytes(raw)
		if len(raw) > slackMaxUnmappedRawLogBytes {
			prefix := truncateUTF8Bytes(raw, slackMaxUnmappedRawLogBytes)
			log.Debugf("slack RTM unmarshalling error: %s: %s... (truncated %d bytes)", errText, string(prefix), len(raw)-len(prefix))

			return
		}

		log.Debugf("slack RTM unmarshalling error: %s: %s", errText, string(raw))

		return
	}

	log.Debugf("slack RTM unmarshalling error: %s", errText)
}

func unmappedRawEvent(err error) json.RawMessage {
	unmapped, ok := errors.AsType[*slack.UnmappedError](err)
	if ok && unmapped != nil {
		return unmapped.RawEvent
	}

	unmappedVal, ok := errors.AsType[slack.UnmappedError](err)
	if ok {
		return unmappedVal.RawEvent
	}

	return nil
}

func truncateUTF8Bytes(b []byte, maxBytes int) []byte {
	if len(b) <= maxBytes {
		return b
	}

	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(b[cut]) {
		cut--
	}

	return b[:cut]
}

func (s *Slack) handleSlackTyping(_ context.Context, ev *slack.UserTypingEvent) {
	if s.cfg != nil && !s.cfg.Current().EnableTyping {
		return
	}

	if ev == nil || ev.User == "" || ev.Channel == "" || ev.User == s.sc.UserID() {
		return
	}

	sender := s.createUser(s.sc.GetCachedUser(ev.User))
	if sender == nil || sender.User == "" {
		return
	}

	channelType := ""
	receiver := sender

	if strings.HasPrefix(ev.Channel, "D") {
		channelType = "D"
		receiver = s.createUser(s.sc.GetCachedMe())
	}

	s.sendEvent(&bridge.Event{
		Type: "typing",
		Data: &bridge.TypingEvent{
			ChannelID:   ev.Channel,
			ChannelType: channelType,
			Receiver:    receiver,
			Sender:      sender,
		},
	})
}

func (s *Slack) isSelfUserID(userID string) bool {
	return userID != "" && s.sc != nil && userID == s.sc.UserID()
}

func (s *Slack) emitChannelCreate(channelID, name string, joined bool) {
	if channelID == "" {
		return
	}

	s.sc.UpdateChannel(channelID, name)
	s.sc.InvalidateUserChannels("")

	if !joined {
		return
	}

	s.sc.SetChannelJoined(channelID, true)

	chName := ""
	if name != "" {
		chName = "#" + strings.TrimPrefix(name, "#")
	}

	s.sendEvent(&bridge.Event{
		Type: "channel_create",
		Data: &bridge.ChannelCreateEvent{
			ChannelID: channelID,
			Name:      chName,
		},
	})
}

func (s *Slack) emitChannelUpdate(channelID, name string) {
	if channelID == "" || name == "" {
		return
	}

	cleanName := strings.TrimPrefix(name, "#")

	s.sc.UpdateChannel(channelID, cleanName)
	s.sc.InvalidateUserChannels("")

	s.sendEvent(&bridge.Event{
		Type: "channel_update",
		Data: &bridge.ChannelUpdateEvent{
			ChannelID:   channelID,
			Name:        cleanName,
			DisplayName: cleanName,
		},
	})
}

func (s *Slack) emitChannelDelete(channelID string) {
	if channelID == "" {
		return
	}

	s.sc.RemoveChannel(channelID)
	s.sc.InvalidateUserChannels("")

	s.sendEvent(&bridge.Event{
		Type: "channel_delete",
		Data: &bridge.ChannelDeleteEvent{
			ChannelID: channelID,
		},
	})
}

func (s *Slack) emitChannelAdd(ctx context.Context, channelID, name string) {
	if channelID == "" {
		return
	}

	s.sc.UpdateChannel(channelID, name)
	s.sc.SetChannelJoined(channelID, true)

	me := s.getMeContext(ctx)

	s.sendEvent(&bridge.Event{
		Type: "channel_add",
		Data: &bridge.ChannelAddEvent{
			Adder:     me,
			Added:     []*bridge.UserInfo{me},
			ChannelID: channelID,
			CreateAt:  time.Now().UnixMilli(),
		},
	})
}

func (s *Slack) emitChannelRemove(ctx context.Context, channelID string) {
	if channelID == "" {
		return
	}

	s.sc.SetChannelJoined(channelID, false)

	me := s.getMeContext(ctx)

	s.sendEvent(&bridge.Event{
		Type: "channel_remove",
		Data: &bridge.ChannelRemoveEvent{
			Remover:   me,
			Removed:   []*bridge.UserInfo{me},
			ChannelID: channelID,
			CreateAt:  time.Now().UnixMilli(),
		},
	})
}

func (s *Slack) handlePresenceChange(user string, users []string, presence string) {
	targets := users
	if len(targets) == 0 && user != "" {
		targets = []string{user}
	}

	normalized := normalizeSlackPresence(presence)

	for _, uid := range targets {
		if uid == "" {
			continue
		}

		s.sc.UpdatePresence(uid, presence)

		s.sendEvent(&bridge.Event{
			Type: "status_change",
			Data: &bridge.StatusChangeEvent{
				UserID: uid,
				Status: normalized,
			},
		})
	}
}

func (s *Slack) resolveDMReceiver(ctx context.Context, ghost *bridge.UserInfo, channelID string) *bridge.UserInfo {
	receiver := ghost
	if ghost != nil && ghost.Me {
		if dmUser := s.resolveDMPeer(ctx, channelID); dmUser != nil && dmUser.User != "" {
			return dmUser
		}

		meID := s.sc.UserID()

		members, _ := s.sc.GetUsersInConversationContext(ctx, channelID)
		for _, member := range members {
			if member == meID {
				continue
			}

			return s.createUser(s.sc.GetUserContext(ctx, member))
		}
	}

	return receiver
}

func (s *Slack) cachedParentID(channelID, ts string) string {
	if s.msgThreadRootCache == nil || channelID == "" || ts == "" {
		return ""
	}

	msgID := encodeSlackID(channelID, ts)
	if msgID == "" {
		return ""
	}

	if rootTS, ok := s.msgThreadRootCache.Get(msgID); ok && rootTS != "" && rootTS != ts {
		return encodeSlackID(channelID, rootTS)
	}

	return ""
}

func (s *Slack) reactionFlags() (bool, bool) {
	if s.cfg == nil {
		return false, false
	}

	rc := s.cfg.Current()

	return rc.Slack.HideReactions, rc.Slack.ShowOwnReactions
}

func (s *Slack) resolveReactionContext(ctx context.Context, channelID, ts string, hideReactions, needSelfParent bool) (string, string, *bridge.UserInfo) {
	parentID := s.cachedParentID(channelID, ts)

	var (
		cp slackCachedPost
		ok bool
	)

	if !hideReactions || needSelfParent {
		cp, ok = s.getCachedPost(ctx, channelID, ts)
	} else {
		cp, ok = s.getCachedPostOnly(channelID, ts)
	}

	if ok && cp.rootTS != "" && cp.rootTS != ts {
		parentID = encodeSlackID(channelID, cp.rootTS)
	}

	var parentUser *bridge.UserInfo
	if ok {
		parentUser = cp.sender
	}

	if hideReactions || !ok || s.cfg == nil {
		return parentID, "", parentUser
	}

	return parentID, formatReplySummary(s.cfg.Current(), cp), parentUser
}

func (s *Slack) handleSlackReaction(ctx context.Context, userID, channelID, ts, reaction string, added bool) {
	if channelID == "" || ts == "" {
		return
	}

	hideReactions, showOwnReactions := s.reactionFlags()
	if userID != "" && userID == s.sc.UserID() && !showOwnReactions {
		return
	}

	suser := s.sc.GetUserContext(ctx, userID)
	if suser == nil {
		return
	}

	ghost := s.createUser(suser)
	if ghost.Me && !showOwnReactions {
		return
	}

	msgID := encodeSlackID(channelID, ts)
	parentID, replyMsg, parentUser := s.resolveReactionContext(ctx, channelID, ts, hideReactions, ghost.Me && added)

	channelType := ""
	receiver := ghost

	if strings.HasPrefix(channelID, "D") {
		channelType = "D"
		receiver = s.resolveDMReceiver(ctx, ghost, channelID)
	}

	s.ensureChannelMembershipCached(ctx, channelID)

	if added {
		s.sendEvent(&bridge.Event{
			Type: "reaction_add",
			Data: &bridge.ReactionAddEvent{
				ChannelID: channelID, MessageID: msgID, ParentID: parentID,
				ParentUser: parentUser, Message: replyMsg, Receiver: receiver,
				Sender: ghost, Reaction: reaction, ChannelType: channelType,
			},
		})

		return
	}

	s.sendEvent(&bridge.Event{
		Type: "reaction_remove",
		Data: &bridge.ReactionRemoveEvent{
			ChannelID: channelID, MessageID: msgID, ParentID: parentID,
			ParentUser: parentUser, Message: replyMsg, Receiver: receiver,
			Sender: ghost, Reaction: reaction, ChannelType: channelType,
		},
	})
}

func (s *Slack) resolveItemParent(ctx context.Context, channelID string, itemMsg *slack.Message, msgTS string) (string, string) {
	parentTS := ""
	if itemMsg.ThreadTimestamp != "" && itemMsg.ThreadTimestamp != msgTS {
		parentTS = itemMsg.ThreadTimestamp
	}

	parentID := s.cachedParentID(channelID, msgTS)
	if parentID == "" && parentTS != "" {
		parentID = encodeSlackID(channelID, parentTS)
	} else if parentTS == "" && parentID != "" {
		if _, cachedRootTS, ok := decodeSlackID(parentID); ok {
			parentTS = cachedRootTS
		}
	}

	replySuffix := ""
	if parentTS != "" {
		replySuffix = s.formatReplySuffix(ctx, channelID, parentTS)
	}

	return parentID, replySuffix
}

func formatPinnedSlackMsg(cleanup func(string) string, unicode bool, itemMsg *slack.Message, replySuffix, kind string, shortFieldMaxLen int, omitFieldTitles bool) string {
	rawText, msghandled := formatSlackMsgOpts(&itemMsg.Msg, shortFieldMaxLen, omitFieldTitles)
	if !msghandled {
		rawText = itemMsg.Text
	}

	if cleanup != nil {
		rawText = cleanup(rawText)
	}

	if itemMsg.SubType == subTypeMeMessage {
		rawText = wrapSlackMeMessage(rawText)
	}

	msg := utils.AppendMessageSuffix(rawText, replySuffix)

	return utils.AppendMessageSuffix(msg, slackActionSuffix(unicode, kind))
}

func (s *Slack) handleItemPin(ctx context.Context, userID, channelID string, itemMsg *slack.Message, fallbackTS, kind string) {
	if s.sc == nil {
		return
	}

	suser := s.sc.GetUserContext(ctx, userID)
	if suser == nil {
		return
	}

	ghost := s.createUser(suser)
	msgTS := cmp.Or(itemMsg.Timestamp, fallbackTS)
	msgID := encodeSlackID(channelID, msgTS)
	parentID, replySuffix := s.resolveItemParent(ctx, channelID, itemMsg, msgTS)
	shortFieldMaxLen, omitFieldTitles := s.attachmentFormattingOpts()
	unicode := s.cfg != nil && s.FormatterConfig().Unicode
	msg := formatPinnedSlackMsg(
		func(m string) string { return s.cleanupMessage(ctx, m) },
		unicode,
		itemMsg,
		replySuffix,
		kind,
		shortFieldMaxLen,
		omitFieldTitles,
	)

	s.ensureChannelMembershipCached(ctx, channelID)

	createAt := slackTSMillis(msgTS)

	if strings.HasPrefix(channelID, "D") {
		receiver := s.resolveDMReceiver(ctx, ghost, channelID)
		s.sendDirectMessage(ghost, receiver, msg, channelID, msgID, parentID, "post_edited", createAt)

		return
	}

	s.sendPublicMessage(ghost, msg, channelID, msgID, parentID, "post_edited", createAt)
}

func (s *Slack) handleMemberLeftChannel(ctx context.Context, rmsg *slack.MemberLeftChannelEvent) {
	s.sc.RemoveChannelMember(rmsg.Channel, rmsg.User)

	if s.isSelfUserID(rmsg.User) {
		s.sc.SetChannelJoined(rmsg.Channel, false)
	}

	event := &bridge.Event{
		Type: "channel_remove",
		Data: &bridge.ChannelRemoveEvent{
			Removed: []*bridge.UserInfo{
				s.GetUser(ctx, rmsg.User),
			},
			ChannelID: rmsg.Channel,
			CreateAt:  time.Now().UnixMilli(),
		},
	}

	s.sendEvent(event)
}

func (s *Slack) handleMemberJoinedChannel(ctx context.Context, rmsg *slack.MemberJoinedChannelEvent) {
	s.sc.AddChannelMember(rmsg.Channel, rmsg.User)

	if s.isSelfUserID(rmsg.User) {
		s.sc.SetChannelJoined(rmsg.Channel, true)
	}

	var adder *bridge.UserInfo

	if rmsg.Inviter != "" {
		adder = s.GetUser(ctx, rmsg.Inviter)
	}

	event := &bridge.Event{
		Type: "channel_add",
		Data: &bridge.ChannelAddEvent{
			Added: []*bridge.UserInfo{
				s.GetUser(ctx, rmsg.User),
			},
			Adder:     adder,
			ChannelID: rmsg.Channel,
			CreateAt:  time.Now().UnixMilli(),
		},
	}
	s.sendEvent(event)
}

func (s *Slack) sendDirectMessage(sender, receiver *bridge.UserInfo, msg, channelID, msgID, parentID, eventType string, createAt int64) {
	event := &bridge.Event{
		Type: "direct_message",
	}

	d := &bridge.DirectMessageEvent{
		Text:      msg,
		ChannelID: channelID,
		MessageID: msgID,
		ParentID:  parentID,
		Event:     eventType,
		CreateAt:  createAt,
	}

	d.Sender = sender
	d.Receiver = receiver

	event.Data = d

	s.sendEvent(event)
}

func (s *Slack) sendPublicMessage(ghost *bridge.UserInfo, msg, channelID, msgID, parentID, eventType string, createAt int64) {
	event := &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			Text:        msg,
			ChannelID:   channelID,
			Sender:      ghost,
			MessageType: s.channelMessageType(msg),
			MessageID:   msgID,
			ParentID:    parentID,
			Event:       eventType,
			CreateAt:    createAt,
		},
	}

	s.sendEvent(event)
}

func (s *Slack) attachmentFormattingOpts() (int, bool) {
	if s.cfg == nil {
		return 0, false
	}

	sc := s.cfg.Current().Slack

	return sc.MessageAttachmentShortFieldMaxLineLength, sc.MessageAttachmentOmitFieldTitles
}

func formatSlackAttachmentFields(fields []slack.AttachmentField, shortFieldMaxLen int, omitFieldTitles bool) []string {
	if len(fields) == 0 {
		return nil
	}

	if shortFieldMaxLen <= 0 {
		shortFieldMaxLen = 100
	}

	var (
		lines    []string
		shortBuf string
	)

	flushShort := func() {
		if shortBuf != "" {
			lines = append(lines, "> "+shortBuf)
			shortBuf = ""
		}
	}

	for _, f := range fields {
		entry := f.Value
		if !omitFieldTitles && f.Title != "" {
			if entry != "" {
				entry = f.Title + ": " + entry
			} else {
				entry = f.Title
			}
		}

		if entry == "" {
			continue
		}

		if !f.Short {
			flushShort()

			lines = append(lines, "> "+entry)

			continue
		}

		switch {
		case shortBuf == "":
			shortBuf = entry
		case len(shortBuf)+3+len(entry) <= shortFieldMaxLen:
			shortBuf += " | " + entry
		default:
			flushShort()

			shortBuf = entry
		}
	}

	flushShort()

	return lines
}

func formatSlackAttachmentHeader(attach slack.Attachment) []string {
	var lines []string

	if attach.AuthorName != "" {
		if attach.AuthorLink != "" {
			lines = append(lines, "> "+attach.AuthorName+" ("+attach.AuthorLink+")")
		} else {
			lines = append(lines, "> "+attach.AuthorName)
		}
	}

	if attach.Title != "" {
		if attach.TitleLink != "" {
			lines = append(lines, "> "+attach.Title+" ("+attach.TitleLink+")")
		} else {
			lines = append(lines, "> "+attach.Title)
		}
	}

	return lines
}

func formatSlackAttachment(attach slack.Attachment, shortFieldMaxLen int, omitFieldTitles bool) []string {
	var lines []string

	if attach.Pretext != "" {
		lines = append(lines, strings.Split(attach.Pretext, "\n")...)
	}

	lines = append(lines, formatSlackAttachmentHeader(attach)...)

	if attach.Text != "" {
		for i, row := range strings.Split(attach.Text, "\n") {
			lines = append(lines, "> "+row)

			if i > 4 {
				lines = append(lines, "> ...")
				break
			}
		}
	}

	if fieldLines := formatSlackAttachmentFields(attach.Fields, shortFieldMaxLen, omitFieldTitles); len(fieldLines) > 0 {
		lines = append(lines, fieldLines...)
	}

	if attach.ImageURL != "" {
		lines = append(lines, "> "+attach.ImageURL)
	}

	if len(lines) == 0 && attach.Fallback != "" {
		for row := range strings.SplitSeq(attach.Fallback, "\n") {
			lines = append(lines, "> "+row)
		}
	}

	return lines
}

func formatRichTextInline(elems []slack.RichTextSectionElement) string {
	var b strings.Builder

	for _, elem := range elems {
		switch se := elem.(type) {
		case *slack.RichTextSectionTextElement:
			b.WriteString(se.Text)
		case *slack.RichTextSectionLinkElement:
			if se.Text != "" && se.Text != se.URL {
				b.WriteString("<" + se.URL + "|" + se.Text + ">")
			} else {
				b.WriteString(se.URL)
			}
		case *slack.RichTextSectionUserElement:
			b.WriteString("<@" + se.UserID + ">")
		case *slack.RichTextSectionChannelElement:
			b.WriteString("<#" + se.ChannelID + ">")
		case *slack.RichTextSectionBroadcastElement:
			b.WriteString("<!" + se.Range + ">")
		case *slack.RichTextSectionEmojiElement:
			b.WriteString(":" + se.Name + ":")
		case *slack.RichTextSectionUserGroupElement:
			b.WriteString("<!subteam^" + se.UsergroupID + ">")
		}
	}

	return b.String()
}

func formatRichTextElements(elems []slack.RichTextElement) []string {
	var lines []string

	for _, elem := range elems {
		switch rt := elem.(type) {
		case *slack.RichTextSection:
			if text := formatRichTextInline(rt.Elements); text != "" {
				lines = append(lines, strings.Split(text, "\n")...)
			}
		case *slack.RichTextQuote:
			if text := formatRichTextInline(rt.Elements); text != "" {
				for row := range strings.SplitSeq(text, "\n") {
					lines = append(lines, "> "+row)
				}
			}
		case *slack.RichTextPreformatted:
			if text := formatRichTextInline(rt.Elements); text != "" {
				lines = append(lines, strings.Split(text, "\n")...)
			}
		case *slack.RichTextList:
			for _, item := range formatRichTextElements(rt.Elements) {
				lines = append(lines, "- "+item)
			}
		}
	}

	return lines
}

func formatSlackContextBlock(b *slack.ContextBlock) []string {
	var parts []string

	for _, elem := range b.ContextElements.Elements {
		switch el := elem.(type) {
		case *slack.TextBlockObject:
			if el != nil && el.Text != "" {
				parts = append(parts, el.Text)
			}
		case slack.TextBlockObject:
			if el.Text != "" {
				parts = append(parts, el.Text)
			}
		case *slack.ImageBlockElement:
			if el != nil && el.ImageURL != nil && *el.ImageURL != "" {
				parts = append(parts, *el.ImageURL)
			}
		}
	}

	if len(parts) == 0 {
		return nil
	}

	return strings.Split(strings.Join(parts, " "), "\n")
}

func formatSlackSectionBlock(b *slack.SectionBlock) []string {
	var lines []string

	if b.Text != nil && b.Text.Text != "" {
		lines = append(lines, strings.Split(b.Text.Text, "\n")...)
	}

	for _, f := range b.Fields {
		if f != nil && f.Text != "" {
			lines = append(lines, strings.Split(f.Text, "\n")...)
		}
	}

	return lines
}

func formatSlackBlocks(blocks slack.Blocks) []string {
	var lines []string

	for _, blk := range blocks.BlockSet {
		switch b := blk.(type) {
		case *slack.HeaderBlock:
			if b.Text != nil && b.Text.Text != "" {
				lines = append(lines, strings.Split(b.Text.Text, "\n")...)
			}
		case *slack.SectionBlock:
			lines = append(lines, formatSlackSectionBlock(b)...)
		case *slack.ContextBlock:
			lines = append(lines, formatSlackContextBlock(b)...)
		case *slack.RichTextBlock:
			lines = append(lines, formatRichTextElements(b.Elements)...)
		case *slack.MarkdownBlock:
			if b.Text != "" {
				lines = append(lines, strings.Split(b.Text, "\n")...)
			}
		case *slack.ImageBlock:
			if b.ImageURL != "" {
				lines = append(lines, b.ImageURL)
			}
		}
	}

	return lines
}

func formatSlackMsg(m *slack.Msg) (string, bool) {
	return formatSlackMsgOpts(m, 0, false)
}

func formatSlackMsgOpts(m *slack.Msg, shortFieldMaxLen int, omitFieldTitles bool) (string, bool) {
	if m == nil {
		return "", false
	}

	if m.Text != "" && len(m.Attachments) == 0 {
		return m.Text, true
	}

	var msgs []string

	msghandled := false

	if m.Text != "" {
		msgs = append(msgs, strings.Split(m.Text, "\n")...)
		msghandled = true
	} else if blockLines := formatSlackBlocks(m.Blocks); len(blockLines) > 0 {
		msgs = append(msgs, blockLines...)
		msghandled = true
	}

	for _, attach := range m.Attachments {
		if attachLines := formatSlackAttachment(attach, shortFieldMaxLen, omitFieldTitles); len(attachLines) > 0 {
			msgs = append(msgs, attachLines...)
			msghandled = true
		}
	}

	if !msghandled {
		return "", false
	}

	return strings.Join(msgs, "\n"), true
}

func slackActionSuffix(unicode bool, kind string) string {
	switch kind {
	case subTypeMessageChanged:
		return utils.FormatActionSuffix(utils.SuffixEdited, unicode)
	case subTypeMessageDeleted:
		return utils.FormatActionSuffix(utils.SuffixDeleted, unicode)
	case subTypePinAdded:
		return utils.FormatActionSuffix(utils.SuffixPinned, unicode)
	case subTypePinRemoved:
		return utils.FormatActionSuffix(utils.SuffixUnpinned, unicode)
	default:
		return ""
	}
}

func formatDeletedSlackMsg(rc *config.RuntimeConfig, origMsg, replySuffix string) string {
	summary := origMsg
	if origMsg != "" && rc != nil {
		summary = utils.FormatAndShortenSummary(origMsg, slackSummaryOpts(rc))
	}

	unicode := rc != nil && rc.Slack.Formatter.Unicode

	return utils.AppendMessageSuffix(summary+replySuffix, slackActionSuffix(unicode, subTypeMessageDeleted))
}

func isSlackbotMessage(msg *slack.Msg) bool {
	if msg == nil {
		return false
	}

	return msg.User == slackbotUserID ||
		(msg.SubType == subTypeBotMessage && msg.BotID == "B01" && msg.Username == "")
}

func classifySlackMessageAuthor(rmsg *slack.MessageEvent) (string, bool, bool) {
	effective := &rmsg.Msg
	if rmsg.SubType == subTypeMessageChanged && rmsg.SubMessage != nil {
		effective = rmsg.SubMessage
	}

	userID := effective.User
	isBot := effective.SubType == subTypeBotMessage ||
		(userID == "" && (effective.BotID != "" || effective.Username != "" || effective.BotProfile != nil))
	isSlackbot := isSlackbotMessage(effective)

	return userID, isBot, isSlackbot
}

func (s *Slack) resolveSlackPostGhost(ctx context.Context, rmsg *slack.MessageEvent) (*bridge.UserInfo, bool) {
	isDM := strings.HasPrefix(rmsg.Channel, "D")
	userID, isBot, isSlackbot := classifySlackMessageAuthor(rmsg)

	if !isDM && isSlackbot {
		return &bridge.UserInfo{Nick: systemUser}, true
	}

	if userID != "" && !isBot && rmsg.SubType != subTypeMessageDeleted {
		if suser := s.sc.GetUserContext(ctx, userID); suser != nil {
			return s.createUser(suser), true
		}

		if s.redactLogs() {
			logger.Errorf("couldn't find user %s in message %s", userID, formatRedactedSlackMsg(rmsg))
		} else {
			logger.Errorf("couldn't find user %s in message %#v", userID, spew.Sdump(rmsg))
		}

		return nil, false
	}

	suser, err := s.sc.GetUserFromMessageContext(ctx, rmsg)
	if err != nil {
		if s.redactLogs() {
			logger.Errorf("couldn't find user in message %s: %s", formatRedactedSlackMsg(rmsg), config.RedactLogError(true, err))
		} else {
			logger.Errorf("couldn't find user in message %#v: %s", spew.Sdump(rmsg), err)
		}

		return nil, false
	}

	if !isBot && suser != nil && suser.ID != "" {
		s.sc.UpdateUser(*suser)
	}

	return s.createUser(suser), true
}

func (s *Slack) deletedMsgSender(ctx context.Context, rmsg *slack.MessageEvent, cp slackCachedPost, hasCached bool) *bridge.UserInfo {
	switch {
	case rmsg.PreviousMessage != nil && (rmsg.PreviousMessage.User != "" || rmsg.PreviousMessage.BotID != "" || rmsg.PreviousMessage.Username != ""):
		return s.msgAuthorGhost(ctx, rmsg.PreviousMessage)
	case hasCached && cp.sender != nil:
		return cp.sender
	case rmsg.User != "":
		if ghost, ok := s.resolveSlackPostGhost(ctx, rmsg); ok {
			return ghost
		}
	}

	return &bridge.UserInfo{Nick: systemUser}
}

func (s *Slack) deletedMsgOrigText(ctx context.Context, rmsg *slack.MessageEvent, cp slackCachedPost, hasCached bool) string {
	if rmsg.PreviousMessage != nil {
		if rawText, ok := formatSlackMsg(rmsg.PreviousMessage); ok {
			return s.cleanupMessage(ctx, rawText)
		}
	}

	if hasCached {
		return cp.message
	}

	return ""
}

func deletedMsgParentTS(rmsg *slack.MessageEvent, cp slackCachedPost, hasCached bool, msgTS string) string {
	if rmsg.ThreadTimestamp != "" && rmsg.ThreadTimestamp != msgTS {
		return rmsg.ThreadTimestamp
	}

	if rmsg.PreviousMessage != nil && rmsg.PreviousMessage.ThreadTimestamp != "" && rmsg.PreviousMessage.ThreadTimestamp != msgTS {
		return rmsg.PreviousMessage.ThreadTimestamp
	}

	if hasCached && cp.rootTS != "" && cp.rootTS != msgTS {
		return cp.rootTS
	}

	return ""
}

func (s *Slack) handleSlackMessageDeleted(ctx context.Context, rmsg *slack.MessageEvent) {
	if rmsg.PreviousMessage != nil && isSlackIgnoredPinMessageSubtype(rmsg.PreviousMessage.SubType) {
		return
	}

	channelID := rmsg.Channel

	msgTS := rmsg.DeletedTimestamp
	if msgTS == "" {
		msgTS = rmsg.Timestamp
	}

	msgID := encodeSlackID(channelID, msgTS)
	cp, hasCached := s.getCachedPostOnly(channelID, msgTS)
	parentTS := deletedMsgParentTS(rmsg, cp, hasCached, msgTS)

	parentID := ""
	if parentTS != "" {
		parentID = encodeSlackID(channelID, parentTS)
	}

	ghost := s.deletedMsgSender(ctx, rmsg, cp, hasCached)
	origMsg := s.deletedMsgOrigText(ctx, rmsg, cp, hasCached)

	replySuffix := ""
	if parentID != "" {
		replySuffix = s.formatReplySuffix(ctx, channelID, parentTS)
	}

	var rc *config.RuntimeConfig
	if s.cfg != nil {
		rc = s.cfg.Current()
	}

	s.evictCachedPost(channelID, msgTS)
	s.evictLastSent(msgID, parentID)

	if ghost != nil && ghost.Me && rc != nil && rc.Slack.DisableShowOwnModified {
		return
	}

	msg := formatDeletedSlackMsg(rc, origMsg, replySuffix)
	createAt := slackTSMillis(msgTS)

	s.ensureChannelMembershipCached(ctx, channelID)

	if strings.HasPrefix(channelID, "D") {
		receiver := s.resolveDMReceiver(ctx, ghost, channelID)
		s.sendDirectMessage(ghost, receiver, msg, channelID, msgID, parentID, "post_deleted", createAt)

		return
	}

	s.sendPublicMessage(ghost, msg, channelID, msgID, parentID, "post_deleted", createAt)
}

func isSlackLinkUnfurl(rmsg *slack.MessageEvent) bool {
	return rmsg.SubType == subTypeMessageChanged &&
		rmsg.SubMessage != nil &&
		rmsg.PreviousMessage != nil &&
		rmsg.SubMessage.Edited == nil &&
		rmsg.SubMessage.Text == rmsg.PreviousMessage.Text &&
		len(rmsg.SubMessage.Attachments) > len(rmsg.PreviousMessage.Attachments)
}

type slackChangedUpdate struct {
	text    string
	handled bool
	hasText bool
	skip    bool
}

// formatSlackChangedUpdate evaluates a message_changed event against
// PreviousMessage, reporting skip=true when the update produces the same
// visible content without a new edit marker (e.g. metadata updates Slack emits
// after a thread_broadcast reply or on subsequent thread/pin activity). When
// skip=false and hasText=true, text/handled carry the formatted output so
// callers avoid formatting the message a second time.
func formatSlackChangedUpdate(
	rmsg *slack.MessageEvent,
	isUnfurl bool,
	shortFieldMaxLen int,
	omitFieldTitles bool,
) slackChangedUpdate {
	if rmsg.SubType != subTypeMessageChanged || rmsg.SubMessage == nil || rmsg.PreviousMessage == nil {
		return slackChangedUpdate{}
	}

	edited, prevEdited := rmsg.SubMessage.Edited, rmsg.PreviousMessage.Edited
	if edited != nil && (prevEdited == nil || *edited != *prevEdited) {
		return slackChangedUpdate{}
	}

	if isUnfurl {
		newAttachments := rmsg.SubMessage.Attachments[len(rmsg.PreviousMessage.Attachments):]
		text, handled := formatSlackMsgOpts(&slack.Msg{Attachments: newAttachments}, shortFieldMaxLen, omitFieldTitles)

		return slackChangedUpdate{
			text:    text,
			handled: handled,
			hasText: true,
			skip:    !handled,
		}
	}

	text, handled := formatSlackMsgOpts(rmsg.SubMessage, shortFieldMaxLen, omitFieldTitles)
	prevText, _ := formatSlackMsgOpts(rmsg.PreviousMessage, shortFieldMaxLen, omitFieldTitles)

	return slackChangedUpdate{
		text:    text,
		handled: handled,
		hasText: true,
		skip:    text == prevText,
	}
}

func isSlackUnchangedUpdate(rmsg *slack.MessageEvent, shortFieldMaxLen int, omitFieldTitles bool) bool {
	return formatSlackChangedUpdate(rmsg, isSlackLinkUnfurl(rmsg), shortFieldMaxLen, omitFieldTitles).skip
}

func (s *Slack) evalSlackChangedUpdate(
	rmsg *slack.MessageEvent,
	isUnfurl bool,
	shortFieldMaxLen int,
	omitFieldTitles bool,
) slackChangedUpdate {
	res := formatSlackChangedUpdate(rmsg, isUnfurl, shortFieldMaxLen, omitFieldTitles)
	if res.skip && logger.Logger.IsLevelEnabled(logrus.DebugLevel) && !s.isLogExcludedMessageEvent(rmsg) {
		logger.Debugf("handleSlackActionPost: ignoring update without changes to %s in %s", rmsg.SubMessage.Timestamp, rmsg.Channel)
	}

	return res
}

func formatSlackActionPostText(rmsg *slack.MessageEvent, isUnfurl bool, shortFieldMaxLen int, omitFieldTitles bool) (string, bool) {
	if isUnfurl {
		newAttachments := rmsg.SubMessage.Attachments[len(rmsg.PreviousMessage.Attachments):]

		return formatSlackMsgOpts(&slack.Msg{Attachments: newAttachments}, shortFieldMaxLen, omitFieldTitles)
	}

	if rmsg.SubType == subTypeMessageChanged && rmsg.SubMessage != nil {
		return formatSlackMsgOpts(rmsg.SubMessage, shortFieldMaxLen, omitFieldTitles)
	}

	return formatSlackMsgOpts(&rmsg.Msg, shortFieldMaxLen, omitFieldTitles)
}

func (s *Slack) handleSlackTopicEvent(ctx context.Context, rmsg *slack.MessageEvent) (string, bool) {
	if rmsg.SubType != eventChannelTopic && rmsg.SubType != eventGroupTopic {
		return "", false
	}

	topic := s.cleanupMessage(ctx, rmsg.Topic)
	s.sc.UpdateTopic(rmsg.Channel, topic)

	if !strings.HasPrefix(rmsg.Channel, "D") {
		s.ensureChannelMembershipCached(ctx, rmsg.Channel)

		s.sendEvent(&bridge.Event{
			Type: eventChannelTopic,
			Data: &bridge.ChannelTopicEvent{
				Text:      topic,
				ChannelID: rmsg.Channel,
				UserID:    rmsg.User,
			},
		})

		return "", true
	}

	if topic == "" {
		return "\x01ACTION cleared topic\x01", false
	}

	return "\x01ACTION updated topic to: " + topic + "\x01", false
}

func (s *Slack) shouldSuppressOwnModified(rmsg *slack.MessageEvent, isUnfurl bool, ghost *bridge.UserInfo) bool {
	return rmsg.SubType == subTypeMessageChanged &&
		!isUnfurl &&
		ghost.Me &&
		s.cfg != nil &&
		s.cfg.Current().Slack.DisableShowOwnModified
}

func (s *Slack) preserveChangedParentTS(channelID, msgTS, subThreadTS, parentTS string) string {
	if subThreadTS != "" {
		return subThreadTS
	}

	if parentTS != "" {
		return parentTS
	}

	if cp, ok := s.getCachedPostOnly(channelID, msgTS); ok && cp.rootTS != "" && cp.rootTS != msgTS {
		return cp.rootTS
	}

	return ""
}

func slackActionEventTypeAndOverride(rmsg *slack.MessageEvent, textOverride string) (string, string) {
	if rmsg.SubType == eventChannelTopic || rmsg.SubType == eventGroupTopic {
		return eventDMTopic, textOverride
	}

	if (rmsg.SubType == eventChannelPurpose || rmsg.SubType == eventGroupPurpose) && !strings.HasPrefix(rmsg.Channel, "D") {
		if rmsg.Purpose != "" {
			textOverride = "set the channel description: " + rmsg.Purpose
		}

		return eventChannelPurpose, textOverride
	}

	return "", textOverride
}

func effectiveSlackMsgSubType(rmsg *slack.MessageEvent) string {
	if rmsg.SubType == subTypeMessageChanged && rmsg.SubMessage != nil {
		return rmsg.SubMessage.SubType
	}

	return rmsg.SubType
}

//nolint:funlen,gocyclo
func (s *Slack) handleSlackActionPost(ctx context.Context, rmsg *slack.MessageEvent) {
	s.debugReceivingMessage(rmsg)

	// Thread metadata updates carry no new message; the actual reply arrives in its own event.
	// Pin/unpin notices are handled via PinAddedEvent / PinRemovedEvent with full message formatting.
	if rmsg.SubType == "message_replied" || isSlackIgnoredPinMessageSubtype(effectiveSlackMsgSubType(rmsg)) {
		return
	}

	// Is this our own message
	if s.sc.IsOwnMessageEcho(rmsg.User, rmsg.Channel, rmsg.Timestamp) {
		return
	}

	if rmsg.SubType == subTypeMessageDeleted {
		s.handleSlackMessageDeleted(ctx, rmsg)
		return
	}

	textOverride, topicHandled := s.handleSlackTopicEvent(ctx, rmsg)
	if topicHandled {
		return
	}

	eventType, textOverride := slackActionEventTypeAndOverride(rmsg, textOverride)

	msgTS := rmsg.Timestamp
	parentTS := rmsg.ThreadTimestamp
	isUnfurl := isSlackLinkUnfurl(rmsg)
	shortFieldMaxLen, omitFieldTitles := s.attachmentFormattingOpts()

	var changed slackChangedUpdate

	if rmsg.SubType == subTypeMessageChanged {
		if rmsg.SubMessage == nil {
			return
		}

		changed = s.evalSlackChangedUpdate(rmsg, isUnfurl, shortFieldMaxLen, omitFieldTitles)
		if changed.skip {
			return
		}

		eventType = "post_edited"
		if isUnfurl {
			eventType = "post_unfurl"
		}

		msgTS = rmsg.SubMessage.Timestamp
		parentTS = s.preserveChangedParentTS(rmsg.Channel, msgTS, rmsg.SubMessage.ThreadTimestamp, parentTS)
	}

	ghost, ok := s.resolveSlackPostGhost(ctx, rmsg)
	if !ok {
		return
	}

	suppressOwnModified := s.shouldSuppressOwnModified(rmsg, isUnfurl, ghost)

	rawText := textOverride
	msghandled := textOverride != ""

	if !msghandled {
		if changed.hasText {
			rawText, msghandled = changed.text, changed.handled
		} else {
			rawText, msghandled = formatSlackActionPostText(rmsg, isUnfurl, shortFieldMaxLen, omitFieldTitles)
		}
	}

	files := slackFilesToBridgeFiles(rmsg.Files)

	if !msghandled && len(files) == 0 {
		return
	}

	channelID := rmsg.Channel
	msgID := encodeSlackID(channelID, msgTS)

	parentID := ""
	rootTS := msgTS

	if parentTS != "" && parentTS != msgTS {
		parentID = encodeSlackID(channelID, parentTS)
		rootTS = parentTS
	}

	if suppressOwnModified {
		if msghandled {
			clean := s.cleanupMessage(ctx, rawText)
			s.cachePost(channelID, msgTS, rootTS, ghost, clean)
			s.updateLastSentIfCached(ctx, channelID, msgID, parentTS, parentID, clean)
		}

		return
	}

	s.ensureChannelMembershipCached(ctx, channelID)

	if msghandled {
		s.sendSlackActionPostMessage(ctx, ghost, rmsg, rawText, channelID, msgTS, rootTS, msgID, parentID, parentTS, eventType, isUnfurl)
	}

	if len(files) > 0 && rmsg.SubType != subTypeMessageChanged {
		s.emitSlackFileEvent(ctx, ghost, channelID, msgID, parentID, files, slackTSMillis(msgTS))
	}
}

func (s *Slack) cacheSlackActionPost(
	ctx context.Context,
	ghost *bridge.UserInfo,
	subType, channelID, msgTS, rootTS, msgID, parentID, parentTS, msg string,
	isUnfurl bool,
) {
	switch subType {
	case eventChannelTopic, eventGroupTopic, eventChannelPurpose, eventGroupPurpose:
		s.cacheThreadRoot(channelID, msgTS, rootTS)
	default:
		if !isUnfurl {
			s.cachePost(channelID, msgTS, rootTS, ghost, msg)

			if subType == subTypeMessageChanged && ghost != nil && ghost.Me {
				s.updateLastSentIfCached(ctx, channelID, msgID, parentTS, parentID, msg)
			}
		}
	}
}

func (s *Slack) sendSlackActionPostMessage(
	ctx context.Context,
	ghost *bridge.UserInfo,
	rmsg *slack.MessageEvent,
	rawText, channelID, msgTS, rootTS, msgID, parentID, parentTS, eventType string,
	isUnfurl bool,
) {
	msg := rawText
	if eventType != eventDMTopic {
		msg = s.cleanupMessage(ctx, rawText)
	}

	wrapped := msg
	if effectiveSlackMsgSubType(rmsg) == subTypeMeMessage && !isUnfurl {
		wrapped = wrapSlackMeMessage(msg)
		if wrapped == "" {
			return
		}
	}

	s.cacheSlackActionPost(ctx, ghost, rmsg.SubType, channelID, msgTS, rootTS, msgID, parentID, parentTS, msg, isUnfurl)
	msg = wrapped

	if parentID != "" {
		msg = utils.AppendMessageSuffix(strings.TrimRight(msg, "\n"), s.formatReplySuffix(ctx, channelID, parentTS))
	}

	if rmsg.SubType == subTypeMessageChanged && !isUnfurl {
		msg = utils.AppendMessageSuffix(msg, slackActionSuffix(s.FormatterConfig().Unicode, subTypeMessageChanged))
	}

	createAt := slackTSMillis(msgTS)

	if strings.HasPrefix(channelID, "D") {
		receiver := s.resolveDMReceiver(ctx, ghost, channelID)
		s.sendDirectMessage(ghost, receiver, msg, channelID, msgID, parentID, eventType, createAt)

		if eventType == eventDMTopic {
			dmTopic := ""
			if after, ok := strings.CutPrefix(rawText, "\x01ACTION updated topic to: "); ok {
				dmTopic = strings.TrimSuffix(after, "\x01")
			}

			s.sendEvent(&bridge.Event{
				Type: eventChannelTopic,
				Data: &bridge.ChannelTopicEvent{
					Text:      dmTopic,
					ChannelID: channelID,
					UserID:    rmsg.User,
				},
			})
		}

		return
	}

	s.sendPublicMessage(ghost, msg, channelID, msgID, parentID, eventType, createAt)
}

func (s *Slack) emitSlackFileEvent(ctx context.Context, ghost *bridge.UserInfo, channelID, msgID, parentID string, files []*bridge.File, createAt int64) {
	channelType := ""
	receiver := ghost

	if strings.HasPrefix(channelID, "D") {
		channelType = "D"
		receiver = s.resolveDMReceiver(ctx, ghost, channelID)
	}

	s.sendEvent(&bridge.Event{
		Type: "file_event",
		Data: &bridge.FileEvent{
			Sender:      ghost,
			Receiver:    receiver,
			ChannelType: channelType,
			ChannelID:   channelID,
			MessageID:   msgID,
			ParentID:    parentID,
			CreateAt:    createAt,
			Files:       files,
		},
	})
}

func isEnterpriseUser(slackuser *slack.User) bool {
	return slackuser.Enterprise.EnterpriseID != "" ||
		strings.HasPrefix(slackuser.ID, "W") ||
		(slackuser.ID != "" && strings.EqualFold(slackuser.Name, slackuser.ID))
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if sanitized := sanitizeSlackNick(v); sanitized != "" {
			return sanitized
		}
	}

	return ""
}

func (s *Slack) claimSlackNick(userID, nick string) string {
	lower := strings.ToLower(nick)

	s.RLock()
	owner, taken := s.userByNick[lower]
	s.RUnlock()

	if taken && owner == userID {
		return nick
	}

	s.Lock()
	defer s.Unlock()

	if s.userByNick == nil {
		s.userByNick = make(map[string]string)
	}

	if s.nickByUser == nil {
		s.nickByUser = make(map[string]string)
	}

	if owner, taken = s.userByNick[lower]; taken && owner != userID {
		nick += "-" + strings.ToLower(userID)
		lower = strings.ToLower(nick)
	}

	if oldLower, ok := s.nickByUser[userID]; ok && oldLower != lower {
		if s.userByNick[oldLower] == userID {
			delete(s.userByNick, oldLower)
		}
	}

	s.userByNick[lower] = userID
	s.nickByUser[userID] = lower

	return nick
}

func (s *Slack) resolveSlackNick(slackuser *slack.User, rc *config.RuntimeConfig) string {
	realName := slackuser.RealName
	if realName == "" {
		realName = slackuser.Profile.RealName
	}

	displayName := slackuser.Profile.DisplayName
	enterprise := isEnterpriseUser(slackuser)

	var nick string

	switch {
	case rc.Slack.UseRealName:
		nick = firstNonEmpty(realName, displayName, slackuser.Name, slackuser.ID)
	case rc.Slack.PreferNickname || rc.Slack.UseDisplayName:
		nick = firstNonEmpty(displayName, realName, slackuser.Name, slackuser.ID)
	case enterprise:
		nick = firstNonEmpty(displayName, realName, slackuser.Name, slackuser.ID)
	default:
		nick = firstNonEmpty(slackuser.Name, slackuser.ID)
	}

	if slackuser.ID == "" {
		return nick
	}

	if enterprise && !strings.EqualFold(nick, slackuser.ID) {
		nick += "-" + strings.ToLower(slackuser.ID)
	}

	return s.claimSlackNick(slackuser.ID, nick)
}

func slackMentionKeys(slackuser *slack.User, nick string) []string {
	if slackuser == nil {
		return nil
	}

	candidates := []string{
		nick,
		slackuser.Name,
		slackuser.Profile.DisplayName,
		cmp.Or(slackuser.RealName, slackuser.Profile.RealName),
		slackuser.ID,
	}

	var keys []string

	for _, c := range candidates {
		c = strings.TrimSpace(c)
		if c != "" && !slices.Contains(keys, c) {
			keys = append(keys, c)
		}
	}

	return keys
}

func isSlackBotUser(slackuser *slack.User) bool {
	return slackuser != nil && (slackuser.ID == slackbotUserID || slackuser.IsBot || slackuser.IsAppUser || slackuser.IsWorkflowBot)
}

func slackUserPhoto(slackuser *slack.User) string {
	if slackuser == nil {
		return ""
	}

	return cmp.Or(
		slackuser.Profile.ImageOriginal,
		slackuser.Profile.Image512,
		slackuser.Profile.Image192,
		slackuser.Profile.Image72,
		slackuser.Profile.Image48,
		slackuser.Profile.Image32,
		slackuser.Profile.Image24,
	)
}

func buildSlackUserInfo(slackuser *slack.User, nick, teamID string, me bool) *bridge.UserInfo {
	roles := ""
	if isSlackBotUser(slackuser) {
		roles = "bot"
	}

	var mentionKeys []string
	if me {
		mentionKeys = slackMentionKeys(slackuser, nick)
	}

	fullName := strings.TrimSpace(strings.TrimSpace(slackuser.Profile.FirstName) + " " + strings.TrimSpace(slackuser.Profile.LastName))

	return &bridge.UserInfo{
		Nick:        nick,
		User:        slackuser.ID,
		Real:        cmp.Or(strings.TrimSpace(slackuser.RealName), strings.TrimSpace(slackuser.Profile.RealName), fullName, strings.TrimSpace(slackuser.Profile.DisplayName), nick),
		Host:        "slack.com",
		Roles:       roles,
		DisplayName: slackuser.Profile.DisplayName,
		Ghost:       true,
		Me:          me,
		Username:    cmp.Or(slackuser.Name, slackuser.Profile.RealName, slackuser.RealName),
		FirstName:   slackuser.Profile.FirstName,
		LastName:    slackuser.Profile.LastName,
		TeamID:      teamID,
		MentionKeys: mentionKeys,
	}
}

// slackDirectoryURL expands slack.DirectoryURL for members of the current workspace,
// excluding external Slack Connect users and (when DefaultWorkspace is set)
// connections to other workspaces.
func slackDirectoryURL(slackuser *slack.User, nick, teamID, teamDomain string, rc *config.RuntimeConfig) string {
	if slackuser == nil || rc == nil || rc.Slack.Bridge.DirectoryURL == "" {
		return ""
	}

	if slackuser.IsStranger || isSlackBotUser(slackuser) {
		return ""
	}

	if userTeam := cmp.Or(slackuser.TeamID, slackuser.Profile.Team); userTeam != "" && teamID != "" && !strings.EqualFold(userTeam, teamID) {
		return ""
	}

	if target := strings.TrimSpace(rc.Slack.DefaultWorkspace); target != "" {
		targetDomain := strings.TrimSuffix(strings.ToLower(target), ".slack.com")
		matchesDomain := teamDomain != "" && strings.EqualFold(teamDomain, targetDomain)
		matchesID := teamID != "" && strings.EqualFold(teamID, target)

		if !matchesDomain && !matchesID {
			return ""
		}
	}

	return utils.ExpandDirectoryURL(
		rc.Slack.Bridge.DirectoryURL,
		nick,
		slackuser.Name,
		slackuser.Profile.Email,
		slackuser.Profile.FirstName,
		slackuser.Profile.LastName,
	)
}

func (s *Slack) slackHost() string {
	if s.sc != nil {
		if teamDomain := s.sc.TeamDomain(); teamDomain != "" {
			return teamDomain + ".slack.com"
		}
	}

	return "slack.com"
}

func (s *Slack) createUser(slackuser *slack.User) *bridge.UserInfo {
	if slackuser == nil {
		return &bridge.UserInfo{}
	}

	rc := s.cfg.Current()
	nick := s.resolveSlackNick(slackuser, rc)

	var (
		me                 bool
		teamID, teamDomain string
	)

	if s.sc != nil {
		me = slackuser.ID != "" && slackuser.ID == s.sc.UserID()
		teamID = s.sc.TeamID()
		teamDomain = s.sc.TeamDomain()
	}

	info := buildSlackUserInfo(slackuser, nick, teamID, me)
	if teamDomain != "" {
		info.Host = teamDomain + ".slack.com"
	}

	return info
}

func (s *Slack) Connected() bool {
	return s.connected.Load() && !s.authExpired.Load() && !s.loggedOut.Load() && s.sc != nil && s.sc.Connected()
}

// UsersReady implements bridge.AsyncUserLoader.
func (s *Slack) UsersReady() bool {
	return s.usersReady.Load()
}

func (s *Slack) onUsersLoaded() {
	if s.loggedOut.Load() || (s.wsCtx != nil && s.wsCtx.Err() != nil) {
		return
	}

	s.usersReady.Store(true)
	s.sendEvent(&bridge.Event{
		Type: "users_loaded",
		Data: &bridge.UsersLoadedEvent{},
	})
}

func (s *Slack) recordSent(ctx context.Context, channelID, msgID, threadTS, parentID, text string) {
	if s.msgLastSentCache == nil || msgID == "" {
		return
	}

	name := s.GetChannelName(ctx, channelID)
	if s.IsDMChannelName(name) {
		if receiver := s.GetDMUser(ctx, name); receiver != nil && receiver.Nick != "" {
			name = receiver.Nick
		}
	}

	if name == "" {
		name = channelID
	}

	var unicode bool
	if s.cfg != nil {
		unicode = s.cfg.Current().Slack.Formatter.Unicode
	}

	summary := utils.FormatAndShortenSummary(text, utils.SummaryOpts{
		DisableEmoji:    true,
		DisableMarkdown: true,
		MaxLength:       slackLastSentSummaryLen,
		UncountedPrefix: "@",
		Unicode:         unicode,
	})

	if threadTS != "" {
		summary += s.formatReplySuffix(ctx, channelID, threadTS)
	}

	key := msgID
	if parentID != "" {
		key = parentID
	}

	s.msgLastSentCache.Add(key, slackLastSentEntry{
		msgID:   msgID,
		summary: name + ": " + summary,
	})
}

func (s *Slack) updateLastSentIfCached(ctx context.Context, channelID, msgID, threadTS, parentID, text string) {
	if s.msgLastSentCache == nil || msgID == "" {
		return
	}

	key := msgID
	if parentID != "" && parentID != msgID {
		key = parentID
	}

	prev, ok := s.msgLastSentCache.Peek(key)
	if !ok || (prev.msgID != "" && prev.msgID != msgID) {
		return
	}

	lookupCtx, cancel := withSlackEventLookupTimeout(ctx)
	defer cancel()

	s.recordSent(lookupCtx, channelID, msgID, threadTS, parentID, text)
}

func (s *Slack) evictLastSent(msgID, parentID string) {
	if s.msgLastSentCache == nil || msgID == "" {
		return
	}

	s.msgLastSentCache.Remove(msgID)

	if parentID != "" && parentID != msgID {
		if prev, ok := s.msgLastSentCache.Peek(parentID); ok && prev.msgID == msgID {
			s.msgLastSentCache.Remove(parentID)
		}

		return
	}

	for _, k := range s.msgLastSentCache.Keys() {
		if prev, ok := s.msgLastSentCache.Peek(k); ok && prev.msgID == msgID {
			s.msgLastSentCache.Remove(k)
		}
	}
}

func (s *Slack) cachedReplyParent(channelID, ts string) (string, string) {
	if cp, ok := s.getCachedPostOnly(channelID, ts); ok && cp.rootTS != "" && cp.rootTS != ts {
		return cp.rootTS, encodeSlackID(channelID, cp.rootTS)
	}

	if rootTS := s.cachedThreadRootTS(channelID, ts); rootTS != "" && rootTS != ts {
		return rootTS, encodeSlackID(channelID, rootTS)
	}

	return "", ""
}

func (s *Slack) MsgUserThread(ctx context.Context, username, parentID, text string) (string, error) {
	channelID := s.GetDMChannelID(ctx, username)
	if channelID == "" {
		return "", errors.New("could not open DM channel for " + username)
	}

	return s.MsgChannelThread(ctx, channelID, parentID, text)
}

func (s *Slack) MsgChannelThread(ctx context.Context, channelID, parentID, text string) (string, error) {
	text = slackActionText(text)

	var threadTS, resolvedParentID string

	if parentID != "" {
		decodedCh, decodedTS, ok := decodeSlackID(parentID)
		if !ok {
			return "", errors.New("invalid Slack thread ID: " + parentID)
		}

		if !strings.EqualFold(decodedCh, channelID) {
			return "", errors.New("thread ID belongs to a different channel")
		}

		threadTS = s.resolveThreadRoot(ctx, channelID, decodedTS)
		resolvedParentID = encodeSlackID(channelID, threadTS)
	}

	ts, err := s.sc.PostMessageThread(ctx, channelID, threadTS, text)
	if err != nil {
		return "", err
	}

	msgID := encodeSlackID(channelID, ts)

	rootTS := ts
	if threadTS != "" {
		rootTS = threadTS
	}

	s.cachePost(channelID, ts, rootTS, s.getMeContext(ctx), text)
	s.recordSent(ctx, channelID, msgID, threadTS, resolvedParentID, text)

	return msgID, nil
}

func (s *Slack) ModifyPost(ctx context.Context, msgID, text string) error {
	channelID, ts, ok := decodeSlackID(msgID)
	if !ok {
		return errors.New("invalid Slack message ID: " + msgID)
	}

	if text == "" {
		err := s.sc.DeleteMessage(ctx, channelID, ts)
		if err == nil {
			_, parentID := s.cachedReplyParent(channelID, ts)
			s.evictLastSent(msgID, parentID)
		}

		return err
	}

	text = slackActionText(text)

	err := s.sc.UpdateMessage(ctx, channelID, ts, text)
	if err == nil {
		clean := s.cleanupMessage(ctx, text)
		parentTS, parentID := s.cachedReplyParent(channelID, ts)

		if cp, ok := s.getCachedPostOnly(channelID, ts); ok {
			s.cachePost(channelID, ts, cp.rootTS, cp.sender, clean)
		}

		s.updateLastSentIfCached(ctx, channelID, msgID, parentTS, parentID, clean)
	}

	return err
}

func (s *Slack) AddReaction(ctx context.Context, msgID, emoji string) error {
	channelID, ts, ok := decodeSlackID(msgID)
	if !ok {
		return errors.New("invalid Slack message ID: " + msgID)
	}

	return s.sc.AddReaction(ctx, channelID, ts, emoji)
}

func (s *Slack) RemoveReaction(ctx context.Context, msgID, emoji string) error {
	channelID, ts, ok := decodeSlackID(msgID)
	if !ok {
		return errors.New("invalid Slack message ID: " + msgID)
	}

	return s.sc.RemoveReaction(ctx, channelID, ts, emoji)
}

func (s *Slack) GetLastSentMsgs() []string {
	if s.msgLastSentCache == nil {
		return []string{}
	}

	keys := s.msgLastSentCache.Keys()
	data := make([]string, 0, len(keys))

	for _, k := range keys {
		if v, ok := s.msgLastSentCache.Get(k); ok {
			data = append(data, fmt.Sprintf("[@@%s] %s", k, v.summary))
		}
	}

	return data
}

func (s *Slack) Config() any {
	return &s.cfg.Current().Slack
}

func (s *Slack) BridgeConfig() *config.BridgeConfig {
	return &s.cfg.Current().Slack.Bridge
}

func (s *Slack) SharedConfig() *config.SharedConfig {
	return &s.cfg.Current().Slack.SharedConfig
}

func (s *Slack) FormatterConfig() *config.FormatterConfig {
	return &s.cfg.Current().Slack.Formatter
}

func (s *Slack) GetPostChannelID(ctx context.Context, postID string) string {
	channelID, _, ok := decodeSlackID(postID)
	if !ok {
		return ""
	}

	return channelID
}

func (s *Slack) GetPostSizeLimit() int {
	return 4000
}

func (s *Slack) GetReplayEvents(ctx context.Context, channelID string, since int64) []*bridge.Event {
	return s.GetPostsSince(ctx, channelID, since)
}

// GetSyncReplayEvents returns history for startup or reconnect channel sync.
// On initial startup (!reconnect), when client.counts or conversation metadata
// already reports a latest message timestamp <= since, skip conversations.history.
func (s *Slack) GetSyncReplayEvents(ctx context.Context, channelID string, since int64, reconnect bool) []*bridge.Event {
	if !reconnect && since > 0 && s.sc != nil {
		if latestTS, ok := s.sc.GetChannelLatestTS(channelID); ok {
			if latestMS, valid := slackTSMillisOK(latestTS); valid && latestMS <= since {
				return []*bridge.Event{}
			}
		}
	}

	return s.GetPostsSince(ctx, channelID, since)
}

func (s *Slack) Ping(ctx context.Context, proto ...string) error {
	if s.sc == nil {
		return errors.New("client not initialized")
	}

	protocol := "ws"
	if len(proto) > 0 && proto[0] != "" {
		protocol = strings.ToLower(proto[0])
	}

	switch protocol {
	case "http", "rest":
		return s.sc.HttpPing(ctx)
	default:
		return s.sc.WsPing(ctx)
	}
}

func firstEventRootTS(events []*bridge.Event) string {
	if len(events) == 0 {
		return ""
	}

	var firstMsgID string

	switch e := events[0].Data.(type) {
	case *bridge.ChannelMessageEvent:
		firstMsgID = e.MessageID
	case *bridge.DirectMessageEvent:
		firstMsgID = e.MessageID
	}

	if firstMsgID == "" {
		return ""
	}

	if _, rootTS, ok := decodeSlackID(firstMsgID); ok {
		return rootTS
	}

	return ""
}

func (s *Slack) PostURL(ctx context.Context, postID string, events []*bridge.Event) string {
	channelID, ts, ok := decodeSlackID(postID)
	if !ok {
		return ""
	}

	if s.sc != nil {
		permalink, err := s.sc.GetPermalink(ctx, channelID, ts)
		if err == nil && permalink != "" {
			return permalink
		}
	}

	rootTS := firstEventRootTS(events)
	if rootTS == "" {
		if parentID := s.cachedParentID(channelID, ts); parentID != "" {
			_, rootTS, _ = decodeSlackID(parentID)
		}
	}

	domain := ""
	if s.sc != nil {
		domain = s.sc.TeamDomain()
	}

	return formatSlackArchiveURL(domain, channelID, ts, rootTS)
}

func (s *Slack) NormalizePostID(msgID string) string {
	if ch, ts, ok := parseSlackArchiveURL(msgID); ok {
		return encodeSlackID(ch, ts)
	}

	msgID = strings.ToLower(msgID)
	if ch, ts, ok := decodeSlackID(msgID); ok {
		return encodeSlackID(ch, ts)
	}

	return ""
}

func (s *Slack) allowSendTyping(target string, now int64) bool {
	const typingDebounceSec = 4

	s.typingMu.Lock()
	defer s.typingMu.Unlock()

	if s.lastTypingSent == nil {
		s.lastTypingSent, _ = lru.New[string, int64](slackTypingCacheSize)
	}

	if last, ok := s.lastTypingSent.Get(target); ok && now-last < typingDebounceSec {
		return false
	}

	s.lastTypingSent.Add(target, now)

	return true
}

func (s *Slack) SendTyping(ctx context.Context, channelName string) {
	if !s.Connected() || s.sc == nil {
		return
	}

	rc := s.cfg.Current()
	if !rc.EnableTyping || rc.DisableSendTyping || strings.HasPrefix(channelName, "&") {
		return
	}

	if !s.allowSendTyping(channelName, time.Now().Unix()) {
		return
	}

	if channelID := s.resolveCachedTypingChannelID(channelName); channelID != "" {
		s.sc.SendTyping(channelID)
	}
}

func (s *Slack) resolveCachedTypingChannelID(channelName string) string {
	if pID, ok := strings.CutPrefix(channelName, "@@"); ok {
		chID, _, _ := decodeSlackID(pID)

		return chID
	}

	if strings.HasPrefix(channelName, "#") {
		return s.sc.GetCachedChannelID(channelName)
	}

	uid := s.lookupUserIDByNick(channelName)
	if uid == "" {
		if u := s.sc.GetCachedUserByUsername(channelName); u != nil {
			uid = u.ID
		}
	}

	if uid == "" {
		return ""
	}

	return s.sc.GetCachedDMChannelID(uid)
}
