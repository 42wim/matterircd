package mastodon

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/net/html"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/davecgh/go-spew/spew"
	"github.com/mattn/go-mastodon"
	logger "github.com/sirupsen/logrus"
)

type Mastodon struct {
	sync.RWMutex

	mc                   *mastodon.Client
	connected            atomic.Bool
	credentials          bridge.Credentials
	eventChan            chan *bridge.Event
	eventChanIn          chan mastodon.Event
	onConnect            func()
	ctx                  context.Context //nolint:containedctx
	cancel               context.CancelFunc
	logoutOnce           sync.Once
	unregisterReloadHook func()
	serverHost           string

	cfg *config.Config
}

func New(cfg *config.Config, cred bridge.Credentials, eventChan chan *bridge.Event, onConnect func()) (bridge.Bridger, error) {
	ctx, cancel := context.WithCancel(context.Background())

	m := &Mastodon{
		credentials: cred,
		eventChan:   eventChan,
		onConnect:   onConnect,
		ctx:         ctx,
		cancel:      cancel,
		cfg:         cfg,
	}

	rc := cfg.Current()

	logger.SetFormatter(&logger.TextFormatter{FullTimestamp: true})

	if rc.Debug {
		logger.SetLevel(logger.DebugLevel)
	}

	if rc.Trace {
		logger.SetLevel(logger.TraceLevel)
	}

	mc, err := m.loginToMastodon()
	if err != nil {
		cancel()

		return nil, err
	}

	// Helper closure to set bridge levels
	setBridgeLogLevels := func(rc *config.RuntimeConfig) {
		switch {
		case rc.Trace:
			logger.SetLevel(logger.TraceLevel)
		case rc.Debug:
			logger.SetLevel(logger.DebugLevel)
		default:
			logger.SetLevel(logger.InfoLevel)
		}
	}

	// Set initial log level
	setBridgeLogLevels(rc)

	// Register hook to update live on reloads
	m.unregisterReloadHook = cfg.RegisterReloadHook(func(newRC *config.RuntimeConfig) {
		setBridgeLogLevels(newRC)
	})

	m.mc = mc

	go m.handleMastodon()
	go m.onConnect()

	m.connected.Store(true)

	return m, nil
}

func (m *Mastodon) Invite(ctx context.Context, channelID, username string) error {
	return nil
}

func (m *Mastodon) IsChannelMember(channelID string) bool {
	// Mastodon only has the single unified timeline "channel"
	return channelID == "mastodon" //nolint:goconst
}

func (m *Mastodon) Join(ctx context.Context, channelName string) (string, string, error) {
	return "", "", nil
}

func (m *Mastodon) List(ctx context.Context) (map[string]string, error) {
	return make(map[string]string), nil
}

func (m *Mastodon) Part(ctx context.Context, channelID string) error {
	return nil
}

func (m *Mastodon) UpdateChannels(ctx context.Context) error {
	return nil
}

func (m *Mastodon) Logout(ctx context.Context) error {
	m.logoutOnce.Do(func() {
		m.connected.Store(false)

		if m.unregisterReloadHook != nil {
			m.unregisterReloadHook()
		}

		if m.cancel != nil {
			m.cancel()
		}
	})

	return nil
}

func (m *Mastodon) MsgUser(ctx context.Context, username, text string) (string, error) {
	return "", nil
}

func (m *Mastodon) MsgChannel(ctx context.Context, channelID, text string) (string, error) {
	s, err := m.mc.PostStatus(ctx, &mastodon.Toot{
		Status: text,
	})
	if err != nil {
		return "", err
	}

	return string(s.ID), nil
}

func (m *Mastodon) HasCustomStatus(userID string) bool {
	return false
}

func (m *Mastodon) IsOnline(status string) bool {
	return status == "online"
}

func (m *Mastodon) StatusUser(ctx context.Context, name string) (string, error) {
	return "", nil
}

func (m *Mastodon) StatusUsers(ctx context.Context) (map[string]string, error) {
	return make(map[string]string), nil
}

func (m *Mastodon) Protocol() string {
	return "mastodon"
}

func (m *Mastodon) Kick(ctx context.Context, channelID, username string) error {
	return nil
}

func (m *Mastodon) SetStatus(ctx context.Context, status string) error {
	return nil
}

func (m *Mastodon) Nick(ctx context.Context, name string) error {
	return nil
}

func (m *Mastodon) GetChannelName(ctx context.Context, channelID string) string {
	if channelID == "mastodon" {
		return "#mastodon"
	}

	return channelID
}

func (m *Mastodon) GetChannelUsers(ctx context.Context, channelID string) ([]*bridge.UserInfo, error) {
	return nil, nil
}

func (m *Mastodon) GetDMChannelID(ctx context.Context, userID string) string {
	return ""
}

func (m *Mastodon) GetDMChannelName(userID1 string, userID2 string) string {
	return ""
}

func (m *Mastodon) GetDMUser(ctx context.Context, channelName string) *bridge.UserInfo {
	return nil
}

func (m *Mastodon) GetDMUserIDs(channelName string) (string, string, bool) {
	return "", "", false
}

func (m *Mastodon) GetDMOtherUserID(channelName, myUserID string) (string, bool) {
	return "", false
}

func (m *Mastodon) GetUsers() []*bridge.UserInfo {
	return []*bridge.UserInfo{}
}

func (m *Mastodon) GetChannels() []*bridge.ChannelInfo {
	return nil
}

func (m *Mastodon) CreateChannel(ctx context.Context, channelName string, channelType string) (*bridge.ChannelInfo, error) {
	return nil, errors.New("not implemented yet")
}

func (m *Mastodon) GetChannel(ctx context.Context, channelID string) (*bridge.ChannelInfo, error) {
	if channelID != "mastodon" {
		return nil, fmt.Errorf("channel not found")
	}

	return &bridge.ChannelInfo{
		ID:      "mastodon",
		Name:    "#mastodon",
		TeamID:  "mastodon",
		DM:      false,
		Private: false,
	}, nil
}

func (m *Mastodon) GetChannelCount() int {
	return 0
}

func (m *Mastodon) GetUser(ctx context.Context, userID string) *bridge.UserInfo {
	return nil
}

func (m *Mastodon) GetUserChannels(ctx context.Context, userID string) ([]string, error) {
	return []string{}, nil
}

func (m *Mastodon) GetUserCount() int {
	return 0
}

func (m *Mastodon) GetMe() *bridge.UserInfo {
	return &bridge.UserInfo{Nick: "me", Username: "me", Me: true, User: "me"}
}

func (m *Mastodon) GetUserByUsername(ctx context.Context, username string) *bridge.UserInfo {
	return nil
}

func (m *Mastodon) GetTeamName(ctx context.Context, teamID string) string {
	return ""
}

func (m *Mastodon) GetLastViewedAt(ctx context.Context, channelID string) int64 {
	return 0
}

func (m *Mastodon) GetPostsSince(ctx context.Context, channelID string, since int64) []*bridge.Event {
	return []*bridge.Event{}
}

func (m *Mastodon) SearchPosts(ctx context.Context, search string) []*bridge.Event {
	return []*bridge.Event{}
}

func (m *Mastodon) UpdateLastViewed(ctx context.Context, channelID string) {
}

func (m *Mastodon) UpdateLastViewedUser(ctx context.Context, userID string) error {
	return nil
}

func (m *Mastodon) GetFilesInfo(ctx context.Context, fileIDs []string) []*bridge.File {
	return []*bridge.File{}
}

func (m *Mastodon) SearchUsers(ctx context.Context, query string) ([]*bridge.UserInfo, error) {
	return nil, nil
}

func (m *Mastodon) GetPosts(ctx context.Context, channelID string, limit int) []*bridge.Event {
	return []*bridge.Event{}
}

func (m *Mastodon) GetPostThread(ctx context.Context, postID string) []*bridge.Event {
	return []*bridge.Event{}
}

func (m *Mastodon) GetChannelID(ctx context.Context, name, teamID string) string {
	return ""
}

func (m *Mastodon) IsDMChannelName(channelName string) bool {
	return false
}

func (m *Mastodon) loginToMastodon() (*mastodon.Client, error) {
	rc := m.cfg.Current()

	mc := mastodon.NewClient(&mastodon.Config{
		Server:       rc.Mastodon.DefaultServer,
		ClientID:     rc.Mastodon.ClientID,
		ClientSecret: rc.Mastodon.ClientSecret,
		AccessToken:  rc.Mastodon.AccessToken,
	})

	if rc.Mastodon.SkipTLSVerify {
		if baseTransport, ok := http.DefaultTransport.(*http.Transport); ok {
			transport := baseTransport.Clone()
			transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec
			mc.Transport = transport
		}
	}

	u, parseErr := url.Parse(rc.Mastodon.DefaultServer)
	if parseErr == nil {
		m.serverHost = u.Hostname()
	}

	streamCtx := m.ctx
	if streamCtx == nil {
		streamCtx = context.Background()
	}

	// events, err := mc.StreamingPublic(streamCtx, false)
	events, err := mc.StreamingUser(streamCtx)
	if err != nil {
		return nil, err
	}

	m.eventChanIn = events

	return mc, nil
}

func (m *Mastodon) handleMastodon() {
	var ctxDone <-chan struct{}
	if m.ctx != nil {
		ctxDone = m.ctx.Done()
	}

	for {
		select {
		case <-ctxDone:
			return
		case event, ok := <-m.eventChanIn:
			if !ok {
				return
			}

			if logger.IsLevelEnabled(logger.TraceLevel) {
				logger.Tracef("handleMastodon %s", spew.Sdump(event))
			}

			switch event := event.(type) {
			case *mastodon.UpdateEvent:
				m.handleMastodonUpdate(event)
			case *mastodon.NotificationEvent:
				m.handleMastodonNotification(event)
				/*				case *mastodon.DeleteEvent:
								m.handleMastodonDelete(event)
				*/
			}
		}
	}
}

func stripHTMLTags(s string) string {
	if !strings.ContainsAny(s, "<&") {
		return s
	}

	var b strings.Builder
	b.Grow(len(s))

	z := html.NewTokenizer(strings.NewReader(s))

	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}

		if tt == html.TextToken {
			b.Write(z.Text())
		}
	}

	return b.String()
}

func (m *Mastodon) sendPublicMessage(ghost *bridge.UserInfo, msg, channelID string) {
	event := &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			Text:      msg,
			ChannelID: channelID,
			Sender:    ghost,
		},
	}

	if m.ctx == nil {
		m.eventChan <- event

		return
	}

	select {
	case m.eventChan <- event:
	case <-m.ctx.Done():
	}
}

func (m *Mastodon) handleMastodonNotification(event *mastodon.NotificationEvent) {
	if event.Notification == nil {
		return
	}

	if logger.IsLevelEnabled(logger.TraceLevel) {
		logger.Tracef("handleMastodonNotification %s", spew.Sdump(event))
	}
}

func (m *Mastodon) handleMastodonUpdate(event *mastodon.UpdateEvent) {
	if event.Status == nil {
		return
	}

	if logger.IsLevelEnabled(logger.TraceLevel) {
		logger.Tracef("handleMastodonUpdate %s", spew.Sdump(event))
	}

	s := event.Status
	if s.Content == "" {
		return
	}

	ghost := m.createUser(&s.Account)
	content := stripHTMLTags(s.Content)

	const channelID = "mastodon"

	for {
		line, rest, found := strings.Cut(content, "\n")
		m.sendPublicMessage(ghost, line, channelID)

		if !found {
			break
		}

		content = rest
	}
}

func (m *Mastodon) createUser(muser *mastodon.Account) *bridge.UserInfo {
	if muser.Username == "" {
		return &bridge.UserInfo{}
	}

	host := m.serverHost
	username := muser.Username

	if host == "" {
		host = "unknown"

		if m.mc != nil {
			u, err := url.Parse(m.mc.Config.Server)
			if err == nil {
				host = u.Hostname()
			}
		}
	}

	if left, right, ok := strings.Cut(muser.Acct, "@"); ok && !strings.Contains(right, "@") {
		username = strings.TrimSpace(left)
		host = strings.TrimSpace(right)
	}

	roles := ""
	if muser.Bot {
		roles = "bot"
	}

	info := &bridge.UserInfo{
		Nick:        strings.ReplaceAll(muser.Acct, "@", "|"),
		User:        username,
		Real:        host,
		Host:        host,
		Roles:       roles,
		DisplayName: muser.DisplayName,
		Ghost:       true,
		Me:          false,
		Username:    muser.Username,
		FirstName:   "",
		LastName:    "",
		Photo:       cmp.Or(muser.Avatar, muser.AvatarStatic),
		TeamID:      "mastodon",
	}

	return info
}

func (m *Mastodon) Connected() bool {
	return m.connected.Load()
}

func (m *Mastodon) MsgUserThread(ctx context.Context, username, parentID, text string) (string, error) {
	return "", nil
}

func (m *Mastodon) MsgChannelThread(ctx context.Context, username, parentID, text string) (string, error) {
	return "", nil
}

func (m *Mastodon) ModifyPost(ctx context.Context, channelID, text string) error {
	return nil
}

func (m *Mastodon) AddReaction(ctx context.Context, msgID, emoji string) error {
	return nil
}

func (m *Mastodon) RemoveReaction(ctx context.Context, msgID, emoji string) error {
	return nil
}

func (m *Mastodon) SetTopic(ctx context.Context, channelID, text string) error {
	return nil
}

func (m *Mastodon) Topic(ctx context.Context, channelID string) string {
	return ""
}

func (m *Mastodon) GetLastSentMsgs() []string {
	return []string{}
}

func (m *Mastodon) Config() any {
	return &m.cfg.Current().Mastodon
}

func (m *Mastodon) BridgeConfig() *config.BridgeConfig {
	return &m.cfg.Current().Mastodon.Bridge
}

func (m *Mastodon) FormatterConfig() *config.FormatterConfig {
	return &m.cfg.Current().Mastodon.Formatter
}

func (m *Mastodon) GetPostChannelID(ctx context.Context, postID string) string {
	return ""
}

func (m *Mastodon) GetPostSizeLimit() int {
	return 500
}

func (m *Mastodon) GetReplayEvents(ctx context.Context, channelID string, since int64) []*bridge.Event {
	return []*bridge.Event{}
}

func (m *Mastodon) Ping(ctx context.Context, proto ...string) error {
	return nil
}

func (m *Mastodon) NormalizePostID(msgID string) string {
	return msgID
}

func (m *Mastodon) SendTyping(ctx context.Context, channelName string) {
}
