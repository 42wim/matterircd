//go:build signal

package signal

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	lru "github.com/hashicorp/golang-lru/v2"
	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/matterbridge/signalclient"
	"github.com/sirupsen/logrus"
)

const (
	protocolName         = "signal"
	defaultPostSizeLimit = 2000
	defaultStateSaveFile = "matterircd-signal.db"
)

// ErrNotCompiled is exported for build parity with signal_stub.go.
var ErrNotCompiled = signalclient.ErrNotCompiled

// Enabled reports whether Signal support was compiled into this binary.
func Enabled() bool {
	return true
}

type Signal struct {
	sc          *signalclient.Client
	credentials bridge.Credentials
	eventChan   chan *bridge.Event
	connected   atomic.Bool

	done       chan struct{}
	logoutOnce sync.Once

	unregisterReloadHook func()

	msgLastSentCache *lru.Cache[string, string]

	namesMu   sync.RWMutex
	chanByID  map[string]string
	idByChan  map[string]string
	nickByACI map[string]string
	aciByNick map[string]string

	cfg *config.Config

	//nolint:containedctx // Tied to bridge lifecycle, matching bridge/mattermost and bridge/msteams.
	ctx    context.Context
	cancel context.CancelFunc
}

var (
	logger     *logrus.Entry
	loggerOnce sync.Once
)

func initLogger(rc *config.RuntimeConfig) *logrus.Logger {
	loggerOnce.Do(func() {
		l := logrus.New()
		l.SetFormatter(&prefixed.TextFormatter{
			PrefixPadding: 13,
			DisableColors: false,
			FullTimestamp: true,
		})
		logger = l.WithFields(logrus.Fields{"prefix": "bridge/signal"})
	})

	ourlog := logger.Logger
	applyBridgeLogLevel(ourlog, rc)

	return ourlog
}

func resolveStatePath(rc *config.RuntimeConfig) string {
	if p := strings.TrimSpace(rc.Signal.StateSaveFile); p != "" {
		return p
	}

	return defaultStateSaveFile
}

// Link performs secondary-device provisioning for Signal, persists the linked
// device to StateSaveFile, and returns the linked user and generated login password.
func Link(
	ctx context.Context,
	cfg *config.Config,
	deviceName string,
	onLinkPrompt func(string),
) (*signalclient.User, string, error) {
	rc := cfg.Current()
	initLogger(rc)

	name := strings.TrimSpace(deviceName)
	if name == "" {
		name = strings.TrimSpace(rc.Signal.DeviceName)
	}

	sc := signalclient.New(signalclient.Credentials{
		StatePath:  resolveStatePath(rc),
		DeviceName: name,
	})
	applyClientLogLevels(sc, rc)
	sc.OnLinkPrompt = onLinkPrompt

	return sc.Link(ctx, name)
}

// New logs in to Signal using the linked device in StateSaveFile and returns a
// bridge.Bridger plus the underlying signalclient.Client.
//
//nolint:funlen
func New(
	ctx context.Context,
	cfg *config.Config,
	cred bridge.Credentials,
	eventChan chan *bridge.Event,
	onWsConnect func(),
	onWsDisconnect func(error),
) (bridge.Bridger, *signalclient.Client, error) {
	rc := cfg.Current()
	ourlog := initLogger(rc)

	bridgeCtx, bridgeCancel := context.WithCancel(ctx)

	s := &Signal{
		credentials: cred,
		eventChan:   eventChan,
		cfg:         cfg,
		done:        make(chan struct{}),
		ctx:         bridgeCtx,
		cancel:      bridgeCancel,
		chanByID:    make(map[string]string),
		idByChan:    make(map[string]string),
		nickByACI:   make(map[string]string),
		aciByNick:   make(map[string]string),
	}

	s.msgLastSentCache, _ = lru.New[string, string](128)

	account := strings.TrimSpace(cred.Login)
	if account == "" {
		account = strings.TrimSpace(rc.Signal.DefaultAccount)
	}

	sc := signalclient.New(signalclient.Credentials{
		StatePath:  resolveStatePath(rc),
		Account:    account,
		Password:   cred.Pass,
		DeviceName: rc.Signal.DeviceName,
	})
	sc.ForceSyncOnReconnect = rc.Signal.ForceSyncOnReconnect
	sc.OnConnect = func() {
		if rc.Signal.ForceSyncOnReconnect {
			sc.SyncContacts(s.ctx)
			sc.SyncGroups(s.ctx)
			s.rebuildNames()
		}

		if onWsConnect != nil {
			onWsConnect()
		}
	}
	sc.OnDisconnect = onWsDisconnect

	setBridgeLogLevels := func(rc *config.RuntimeConfig) {
		applyBridgeLogLevel(ourlog, rc)
		applyClientLogLevels(sc, rc)
	}

	setBridgeLogLevels(rc)
	s.unregisterReloadHook = cfg.RegisterReloadHook(setBridgeLogLevels)

	err := sc.Login(bridgeCtx)
	if err != nil {
		s.unregisterReloadHook()
		bridgeCancel()

		return nil, nil, err
	}

	s.sc = sc
	s.connected.Store(true)
	s.rebuildNames()

	go s.handleSignal()

	return s, sc, nil
}

func applyBridgeLogLevel(ourlog *logrus.Logger, rc *config.RuntimeConfig) {
	switch {
	case rc.Trace:
		ourlog.SetLevel(logrus.TraceLevel)
	case rc.Debug:
		ourlog.SetLevel(logrus.DebugLevel)
	default:
		ourlog.SetLevel(logrus.InfoLevel)
	}
}

func applyClientLogLevels(sc *signalclient.Client, rc *config.RuntimeConfig) {
	sc.SetLogLevel("info")

	if rc.Signal.ClientLogLevel != "" {
		logger.Infof("enabling signalclient logging: level: %s", rc.Signal.ClientLogLevel)
		sc.SetLogLevel(strings.ToLower(rc.Signal.ClientLogLevel))
	}

	sc.SetLogAPICalls("error")

	if rc.Profiling {
		if rc.Trace {
			sc.SetLogAPICalls("trace")
		} else if rc.Debug {
			sc.SetLogAPICalls("warn")
		}
	}
}

func (s *Signal) Protocol() string {
	return protocolName
}

func (s *Signal) Connected() bool {
	return s.connected.Load() && s.sc != nil && s.sc.Connected()
}

func (s *Signal) Logout(ctx context.Context) error {
	var err error

	s.logoutOnce.Do(func() {
		s.connected.Store(false)

		if s.unregisterReloadHook != nil {
			s.unregisterReloadHook()
		}

		close(s.done)
		s.cancel()

		if s.sc != nil {
			err = s.sc.Logout(ctx)
		}
	})

	return err
}

func (s *Signal) Ping(ctx context.Context, _ ...string) error {
	if s.sc == nil {
		return errors.New("signal: not connected")
	}

	return s.sc.Ping(ctx)
}

func (s *Signal) Config() any {
	return s.cfg.Signal()
}

func (s *Signal) BridgeConfig() *config.BridgeConfig {
	return &s.cfg.Signal().Bridge
}

func (s *Signal) FormatterConfig() *config.FormatterConfig {
	return &s.cfg.Signal().Formatter
}

func (s *Signal) SharedConfig() *config.SharedConfig {
	return &s.cfg.Signal().SharedConfig
}

func (s *Signal) UpdateChannels(ctx context.Context) error {
	if s.sc == nil {
		return nil
	}

	s.sc.SyncContacts(ctx)
	s.sc.SyncGroups(ctx)
	s.rebuildNames()

	return nil
}

func (s *Signal) MsgUser(ctx context.Context, userID, text string) (string, error) {
	if s.sc == nil {
		return "", errors.New("signal: not connected")
	}

	ts, err := s.sc.SendDirectMessage(ctx, userID, text)
	if err != nil {
		return "", err
	}

	id := strconv.FormatUint(ts, 10)
	s.msgLastSentCache.Add(id, text)

	return id, nil
}

func (s *Signal) MsgUserThread(ctx context.Context, userID, _ string, text string) (string, error) {
	return s.MsgUser(ctx, userID, text)
}

func (s *Signal) MsgChannel(ctx context.Context, channelID, text string) (string, error) {
	if s.sc == nil {
		return "", errors.New("signal: not connected")
	}

	ts, err := s.sc.SendGroupMessage(ctx, channelID, text)
	if err != nil {
		return "", err
	}

	id := strconv.FormatUint(ts, 10)
	s.msgLastSentCache.Add(id, text)

	return id, nil
}

func (s *Signal) MsgChannelThread(ctx context.Context, channelID, _ string, text string) (string, error) {
	return s.MsgChannel(ctx, channelID, text)
}

func (s *Signal) GetMe() *bridge.UserInfo {
	if s.sc == nil {
		return &bridge.UserInfo{Me: true}
	}

	me := s.sc.Me()
	if me == nil {
		return &bridge.UserInfo{Me: true}
	}

	return s.userToBridgeInfo(me)
}

func (s *Signal) GetUsers() []*bridge.UserInfo {
	if s.sc == nil {
		return nil
	}

	users := s.sc.GetUsers()
	out := make([]*bridge.UserInfo, 0, len(users))

	for _, u := range users {
		out = append(out, s.userToBridgeInfo(u))
	}

	return out
}

func (s *Signal) GetUser(_ context.Context, userID string) *bridge.UserInfo {
	if s.sc == nil || userID == "" {
		return nil
	}

	u := s.sc.GetUser(userID)
	if u == nil {
		return &bridge.UserInfo{
			Nick:     shortACI(userID),
			User:     userID,
			Username: userID,
			Host:     protocolName,
			Ghost:    true,
		}
	}

	return s.userToBridgeInfo(u)
}

func (s *Signal) GetUserByUsername(ctx context.Context, username string) *bridge.UserInfo {
	if s.sc == nil || username == "" {
		return nil
	}

	if aci := s.aciByIRCNick(username); aci != "" {
		return s.GetUser(ctx, aci)
	}

	if u := s.sc.GetUser(username); u != nil {
		return s.userToBridgeInfo(u)
	}

	return nil
}

func (s *Signal) GetUserCount() int {
	if s.sc == nil {
		return 0
	}

	return len(s.sc.GetUsers())
}

func (s *Signal) SearchUsers(_ context.Context, query string) ([]*bridge.UserInfo, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	users := s.GetUsers()
	out := make([]*bridge.UserInfo, 0)

	for _, u := range users {
		if q == "" ||
			strings.Contains(strings.ToLower(u.Nick), q) ||
			strings.Contains(strings.ToLower(u.DisplayName), q) ||
			strings.Contains(strings.ToLower(u.Username), q) {
			out = append(out, u)
		}
	}

	return out, nil
}

func (s *Signal) GetChannels() []*bridge.ChannelInfo {
	if s.sc == nil {
		return nil
	}

	groups := s.sc.GetGroups()
	out := make([]*bridge.ChannelInfo, 0, len(groups))

	for _, g := range groups {
		out = append(out, &bridge.ChannelInfo{
			Name:        s.channelNameByID(g.ID),
			ID:          g.ID,
			Private:     true,
			DisplayName: g.Title,
		})
	}

	return out
}

func (s *Signal) GetChannel(_ context.Context, channelID string) (*bridge.ChannelInfo, error) {
	if s.sc == nil {
		return nil, errors.New("signal: not connected")
	}

	if g := s.sc.GetGroup(channelID); g != nil {
		return &bridge.ChannelInfo{
			Name:        s.channelNameByID(g.ID),
			ID:          g.ID,
			Private:     true,
			DisplayName: g.Title,
		}, nil
	}

	return nil, fmt.Errorf("signal: channel %q not found", channelID)
}

func (s *Signal) GetChannelCount() int {
	if s.sc == nil {
		return 0
	}

	return len(s.sc.GetGroups())
}

func (s *Signal) GetChannelName(_ context.Context, channelID string) string {
	if channelID == "" || strings.HasPrefix(channelID, "&") || strings.HasPrefix(channelID, "#") {
		return channelID
	}

	if s.IsDMChannelName(channelID) {
		return channelID
	}

	return "#" + s.channelNameByID(channelID)
}

func (s *Signal) GetChannelID(_ context.Context, name, _ string) string {
	clean := strings.TrimPrefix(name, "#")
	if id := s.channelIDByName(clean); id != "" {
		return id
	}

	return clean
}

func (s *Signal) GetChannelUsers(ctx context.Context, channelID string) ([]*bridge.UserInfo, error) {
	if s.sc == nil {
		return nil, nil
	}

	g := s.sc.GetGroup(channelID)
	if g == nil {
		return nil, nil
	}

	out := make([]*bridge.UserInfo, 0, len(g.Members))
	for _, aci := range g.Members {
		if u := s.GetUser(ctx, aci); u != nil {
			out = append(out, u)
		}
	}

	return out, nil
}

func (s *Signal) ChannelUserPrefix(channelID, userID string) string {
	if s.sc == nil {
		return ""
	}

	g := s.sc.GetGroup(channelID)
	if g == nil {
		return ""
	}

	if slices.Contains(g.Admins, userID) {
		return "@"
	}

	return ""
}

func (s *Signal) IsChannelMember(channelID string) bool {
	if s.sc == nil {
		return false
	}

	return s.sc.GetGroup(channelID) != nil
}

func (s *Signal) GetUserChannels(_ context.Context, userID string) ([]string, error) {
	if s.sc == nil {
		return nil, nil
	}

	groups := s.sc.GetGroups()
	out := make([]string, 0)

	for _, g := range groups {
		if slices.Contains(g.Members, userID) {
			out = append(out, g.ID)
		}
	}

	return out, nil
}

func (s *Signal) List(_ context.Context) (map[string]string, error) {
	out := make(map[string]string)

	for _, g := range s.sc.GetGroups() {
		out["#"+s.channelNameByID(g.ID)] = g.Description
	}

	return out, nil
}

func (s *Signal) Join(ctx context.Context, channelName string) (string, string, error) {
	clean := strings.TrimPrefix(channelName, "#")

	id := s.channelIDByName(clean)
	if id == "" {
		return "", "", fmt.Errorf("signal: unknown group %q", channelName)
	}

	return id, s.Topic(ctx, id), nil
}

func (s *Signal) Part(_ context.Context, _ string) error {
	if s.cfg.Signal().Bridge.PartFake {
		return nil
	}

	return errors.New("signal: leaving groups is not implemented yet (set PartFake = true to close channel locally)")
}

func (s *Signal) Topic(_ context.Context, channelID string) string {
	if s.sc == nil {
		return ""
	}

	if g := s.sc.GetGroup(channelID); g != nil {
		return g.Description
	}

	return ""
}

func (s *Signal) SetTopic(_ context.Context, _, _ string) error {
	return errors.New("signal: setting group topic is not implemented yet")
}

func (s *Signal) Invite(_ context.Context, _, _ string) error {
	return errors.New("signal: inviting to groups is not implemented yet")
}

func (s *Signal) Kick(_ context.Context, _, _ string) error {
	return errors.New("signal: removing group members is not implemented yet")
}

func (s *Signal) Nick(_ context.Context, _ string) error {
	return errors.New("signal: changing profile nick is not implemented yet")
}

func (s *Signal) CreateChannel(_ context.Context, _, _ string) (*bridge.ChannelInfo, error) {
	return nil, errors.New("signal: creating groups is not implemented yet")
}

func (s *Signal) AddReaction(_ context.Context, _, _ string) error {
	return errors.New("signal: reactions are not implemented yet")
}

func (s *Signal) RemoveReaction(_ context.Context, _, _ string) error {
	return errors.New("signal: reactions are not implemented yet")
}

func (s *Signal) ModifyPost(_ context.Context, _, _ string) error {
	return errors.New("signal: editing/deleting messages is not implemented yet")
}

func (s *Signal) HasCustomStatus(_ string) bool                          { return false }
func (s *Signal) IsOnline(_ string) bool                                 { return true }
func (s *Signal) StatusUser(_ context.Context, _ string) (string, error) { return "online", nil }
func (s *Signal) StatusUsers(_ context.Context) (map[string]string, error) {
	return map[string]string{}, nil
}
func (s *Signal) SetStatus(_ context.Context, _ string) error            { return nil }
func (s *Signal) GetLastViewedAt(_ context.Context, _ string) int64      { return 0 }
func (s *Signal) UpdateLastViewed(_ context.Context, _ string)           {}
func (s *Signal) UpdateLastViewedUser(_ context.Context, _ string) error { return nil }

func (s *Signal) GetDMChannelID(_ context.Context, userID string) string {
	return userID
}

func (s *Signal) GetDMChannelName(userID1, userID2 string) string {
	me := s.GetMe()
	if me != nil && userID1 == me.User {
		return userID2
	}

	return userID1
}

func (s *Signal) GetDMUser(ctx context.Context, channelName string) *bridge.UserInfo {
	return s.GetUser(ctx, channelName)
}

func (s *Signal) GetDMUserIDs(channelName string) (string, string, bool) {
	me := s.GetMe()
	if me == nil || channelName == "" {
		return "", "", false
	}

	return me.User, channelName, true
}

func (s *Signal) GetDMOtherUserID(channelName, myUserID string) (string, bool) {
	if channelName == "" {
		return "", false
	}

	if channelName == myUserID {
		return myUserID, true
	}

	return channelName, true
}

func (s *Signal) IsDMChannelName(channelName string) bool {
	return s.sc != nil && s.sc.GetGroup(channelName) == nil
}

func (s *Signal) GetTeamName(_ context.Context, _ string) string { return "" }
func (s *Signal) GetPostsSince(_ context.Context, _ string, _ int64) []*bridge.Event {
	return []*bridge.Event{}
}

func (s *Signal) GetPosts(_ context.Context, _ string, _ int) []*bridge.Event {
	return []*bridge.Event{}
}

func (s *Signal) GetPostChannelID(_ context.Context, _ string) string { return "" }
func (s *Signal) GetPostSizeLimit() int                               { return defaultPostSizeLimit }

func (s *Signal) GetPostThread(_ context.Context, _ string) []*bridge.Event { return []*bridge.Event{} }

func (s *Signal) GetReplayEvents(_ context.Context, _ string, _ int64) []*bridge.Event {
	return []*bridge.Event{}
}

func (s *Signal) SearchPosts(_ context.Context, _ string) []*bridge.Event { return []*bridge.Event{} }

func (s *Signal) GetFilesInfo(_ context.Context, _ []string) []*bridge.File {
	return nil
}

func (s *Signal) GetLastSentMsgs() []string {
	if s.msgLastSentCache == nil {
		return nil
	}

	keys := s.msgLastSentCache.Keys()
	out := make([]string, 0, len(keys))

	for _, k := range keys {
		if v, ok := s.msgLastSentCache.Peek(k); ok {
			out = append(out, v)
		}
	}

	return out
}

func (s *Signal) NormalizePostID(msgID string) string {
	return strings.TrimSpace(msgID)
}

func (s *Signal) SendTyping(_ context.Context, _ string) {}
