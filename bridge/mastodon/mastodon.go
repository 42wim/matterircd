package mastodon

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/html"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	"github.com/davecgh/go-spew/spew"
	"github.com/hashicorp/golang-lru/v2/simplelru"
	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/mattn/go-mastodon"
	"github.com/sirupsen/logrus"
)

const (
	mastodonVerifyTimeout      = 30 * time.Second
	mastodonInitialBackoff     = time.Second
	mastodonMaxBackoff         = 60 * time.Second
	mastodonStreamDrainTimeout = 30 * time.Second
)

var (
	logger     *logrus.Entry
	loggerOnce sync.Once

	errMastodonUnsupported = errors.New("mastodon: operation not supported")
)

func getMastodonLogger() *logrus.Entry {
	loggerOnce.Do(func() {
		l := logrus.New()
		l.SetFormatter(&prefixed.TextFormatter{
			PrefixPadding: 18,
			DisableColors: false,
			FullTimestamp: true,
		})
		logger = l.WithFields(logrus.Fields{"prefix": "bridge/mastodon"})
	})

	return logger
}

type Mastodon struct {
	sync.RWMutex

	mc                   *mastodon.Client
	me                   *mastodon.Account
	connected            atomic.Bool
	loggedOut            atomic.Bool
	authExpired          atomic.Bool
	activeStreams        atomic.Int32
	streamConnectedCh    chan struct{}
	credentials          bridge.Credentials
	eventChan            chan *bridge.Event
	streamMu             sync.Mutex
	eventChanIn          chan mastodon.Event
	streamCtx            context.Context //nolint:containedctx
	streamCancel         context.CancelFunc
	streamRestarted      bool
	watchdogResetWall    atomic.Int64
	watchdogResetSeq     atomic.Uint64
	watchdogClock        func() time.Time
	streamOpener         func(context.Context) (chan mastodon.Event, error)
	reconnectMu          sync.Mutex
	onConnect            func()
	onWsError            func(error)
	ctx                  context.Context //nolint:containedctx
	cancel               context.CancelFunc
	wg                   sync.WaitGroup
	logoutOnce           sync.Once
	unregisterReloadHook func()
	serverHost           string
	initialBackoff       time.Duration
	maxBackoff           time.Duration
	drainTimeout         time.Duration

	whoisMu           sync.Mutex
	accounts          *simplelru.LRU[string, *mastodon.Account]
	accountCacheUntil map[string]time.Time
	accountInFlight   map[string]*accountFlight

	cfg *config.Config
}

func applyMastodonLogLevel(rc *config.RuntimeConfig) {
	ourlog := getMastodonLogger().Logger

	switch {
	case rc.Trace:
		ourlog.SetLevel(logrus.TraceLevel)
	case rc.Debug:
		ourlog.SetLevel(logrus.DebugLevel)
	default:
		ourlog.SetLevel(logrus.InfoLevel)
	}
}

func New(ctx context.Context, cfg *config.Config, cred bridge.Credentials, eventChan chan *bridge.Event, onConnect func(), onWsError ...func(error)) (bridge.Bridger, error) {
	bridgeCtx, cancel := context.WithCancel(ctx)

	var wsErrCb func(error)
	if len(onWsError) > 0 {
		wsErrCb = onWsError[0]
	}

	m := &Mastodon{
		credentials:       cred,
		eventChan:         eventChan,
		streamConnectedCh: make(chan struct{}, 1),
		onConnect:         onConnect,
		onWsError:         wsErrCb,
		ctx:               bridgeCtx,
		cancel:            cancel,
		cfg:               cfg,
	}

	rc := cfg.Current()
	applyMastodonLogLevel(rc)

	mc, err := m.loginToMastodon(bridgeCtx)
	if err != nil {
		if isMastodonAuthError(err) {
			m.authExpired.Store(true)
		}

		m.loggedOut.Store(true)
		cancel()

		return nil, err
	}

	if bridgeCtx.Err() != nil || m.authExpired.Load() || m.loggedOut.Load() {
		m.loggedOut.Store(true)
		cancel()
		m.drainEventChanIn()
		mc.CloseIdleConnections()

		if m.authExpired.Load() {
			return nil, bridge.WrapAuthExpired(errors.New("mastodon: authentication expired during startup"))
		}

		return nil, cmp.Or(bridgeCtx.Err(), context.Canceled)
	}

	// Register hook to update live on reloads
	m.unregisterReloadHook = cfg.RegisterReloadHook(applyMastodonLogLevel)

	m.mc = mc
	m.connected.Store(true)

	m.wg.Go(m.handleMastodon)
	m.wg.Go(m.runSuspendWatchdog)

	if m.onConnect != nil {
		go m.runOnConnect()
	}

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
	if m.GetChannelID(ctx, channelName, "") == "mastodon" {
		return "mastodon", "", nil
	}

	return "", "", fmt.Errorf("mastodon: channel %q not found", channelName)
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
		m.loggedOut.Store(true)
		m.connected.Store(false)

		if m.unregisterReloadHook != nil {
			m.unregisterReloadHook()
		}

		m.sendLogoutEvent(ctx)

		if m.cancel != nil {
			m.cancel()
		}

		m.drainEventChanIn()
		m.wg.Wait()

		m.RLock()
		mc := m.mc
		m.RUnlock()

		if mc != nil {
			mc.CloseIdleConnections()
		}

		m.purgeCaches()
	})

	return nil
}

func (m *Mastodon) purgeCaches() {
	m.whoisMu.Lock()
	if m.accounts != nil {
		m.accounts.Purge()
	}

	clear(m.accountCacheUntil)
	m.whoisMu.Unlock()

	m.Lock()
	m.me = nil
	m.Unlock()
}

func (m *Mastodon) sendLogoutEvent(ctx context.Context) {
	if m.eventChan == nil {
		return
	}

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	timer := time.NewTimer(time.Second)
	defer timer.Stop()

	select {
	case m.eventChan <- &bridge.Event{Type: "logout", Data: &bridge.LogoutEvent{}}:
	case <-ctxDone:
	case <-timer.C:
	}
}

func (m *Mastodon) MsgUser(ctx context.Context, username, text string) (string, error) {
	return "", errMastodonUnsupported
}

func (m *Mastodon) MsgChannel(ctx context.Context, channelID, text string) (string, error) {
	if m == nil || m.mc == nil || m.isSessionDone() {
		return "", errors.New("mastodon: not connected")
	}

	if channelID != "" && channelID != "mastodon" {
		return "", fmt.Errorf("mastodon: unknown channel %q", channelID)
	}

	if after, ok := strings.CutPrefix(text, "\x01ACTION "); ok {
		text = strings.TrimSuffix(after, "\x01")
		if strings.TrimSpace(text) == "" {
			return "", errors.New("mastodon: empty status")
		}
	}

	timeout := 10 * time.Second

	if m.cfg != nil {
		if sec := m.cfg.Current().ClientTimeout; sec > 0 {
			timeout = time.Duration(sec) * time.Second
		}
	}

	postCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if m.ctx != nil {
		stop := context.AfterFunc(m.ctx, cancel) //nolint:contextcheck // cancel outbound post if bridge session logs out
		defer stop()
	}

	s, err := m.mc.PostStatus(postCtx, &mastodon.Toot{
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

func (m *Mastodon) IsOnline(_ string) bool {
	return true
}

func (m *Mastodon) StatusUser(ctx context.Context, userID string) (string, error) {
	if m == nil || userID == "" {
		return "", nil
	}

	acct := m.lookupAccount(ctx, userID)
	if acct == nil {
		return "", nil
	}

	return formatMastodonBio(acct.Note), nil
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

func (m *Mastodon) GetUser(_ context.Context, userID string) *bridge.UserInfo {
	if m == nil || userID == "" {
		return nil
	}

	m.RLock()
	me := m.me
	m.RUnlock()

	if me != nil && me.Username != "" {
		info := m.createUser(me)
		if info.User != "" && strings.EqualFold(userID, info.User) {
			info.Ghost = false
			info.Me = true

			return info
		}
	}

	if acct := m.cachedAccount(userID); acct != nil {
		return m.createUser(acct)
	}

	return nil
}

func (m *Mastodon) GetUserChannels(ctx context.Context, userID string) ([]string, error) {
	return []string{}, nil
}

func (m *Mastodon) GetUserCount() int {
	return 0
}

// GetAPIStats returns cumulative outbound REST API call statistics for Mastodon,
// excluding long-lived /api/v1/streaming/ requests.
func (m *Mastodon) GetAPIStats() bridge.APIStats {
	if m == nil {
		return bridge.APIStats{}
	}

	m.RLock()
	mc := m.mc
	m.RUnlock()

	if mc == nil {
		return bridge.APIStats{}
	}

	if rt, ok := mc.Transport.(*mastodonStreamTransport); ok {
		return rt.APIStats()
	}

	return bridge.APIStats{}
}

func (m *Mastodon) GetMe() *bridge.UserInfo {
	m.RLock()
	me := m.me
	serverHost := m.serverHost
	m.RUnlock()

	if me != nil && me.Username != "" {
		info := m.createUser(me)
		info.Ghost = false
		info.Me = true

		return info
	}

	return &bridge.UserInfo{Nick: "me", Username: "me", Me: true, User: "me", Host: serverHost}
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
	trimmed := strings.TrimPrefix(strings.TrimSpace(name), "#")
	if strings.EqualFold(trimmed, "mastodon") {
		return "mastodon"
	}

	return ""
}

func (m *Mastodon) IsDMChannelName(channelName string) bool {
	return false
}

func (m *Mastodon) loginToMastodon(ctx context.Context) (*mastodon.Client, error) {
	rc := m.cfg.Current()

	mc := mastodon.NewClient(&mastodon.Config{
		Server:       rc.Mastodon.DefaultServer,
		ClientID:     rc.Mastodon.ClientID,
		ClientSecret: rc.Mastodon.ClientSecret,
		AccessToken:  rc.Mastodon.AccessToken,
	})
	mc.Transport = newMastodonTransport(rc.Mastodon.SkipTLSVerify, m.onStreamConnected, m.onStreamEnded)

	u, parseErr := url.Parse(rc.Mastodon.DefaultServer)
	if parseErr == nil {
		m.serverHost = u.Hostname()
	}

	verifyCtx, verifyCancel := context.WithTimeout(ctx, mastodonVerifyTimeout)
	defer verifyCancel()

	account, err := mc.GetAccountCurrentUser(verifyCtx)
	if err != nil {
		if isMastodonAuthError(err) {
			return nil, bridge.WrapAuthExpired(err)
		}

		return nil, fmt.Errorf("mastodon credential verification failed: %w", err)
	}

	m.Lock()
	m.me = account
	m.Unlock()
	m.cacheAccount(account)

	streamCtx, streamCancel := m.beginStreamAttemptFor(ctx)

	// events, err := mc.StreamingPublic(streamCtx, false)
	events, err := m.openStream(streamCtx, mc)
	if err != nil {
		m.endStreamAttempt(streamCancel)

		return nil, err
	}

	m.setEventChanIn(events)

	return mc, nil
}

func isMastodonAuthError(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, bridge.ErrAuthExpired) {
		return true
	}

	if apiErr, ok := errors.AsType[*mastodon.APIError](err); ok {
		return apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden
	}

	return false
}

func (m *Mastodon) notifyWsError(err error) {
	if m.onWsError == nil || m.loggedOut.Load() {
		return
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		m.onWsError(err)
	}()

	if m.ctx == nil {
		<-done

		return
	}

	select {
	case <-done:
	case <-m.ctx.Done():
	}
}

func (m *Mastodon) drainEventChanIn() {
	m.drainStreamChan(m.takeEventChanIn())
}

func (m *Mastodon) streamBackoffBounds() (time.Duration, time.Duration) {
	baseBackoff := m.initialBackoff
	if baseBackoff <= 0 {
		baseBackoff = mastodonInitialBackoff
	}

	maxBackoff := m.maxBackoff
	if maxBackoff <= 0 {
		maxBackoff = mastodonMaxBackoff
	}

	return baseBackoff, maxBackoff
}

func (m *Mastodon) runOnConnect() {
	if m.onConnect == nil {
		return
	}

	m.reconnectMu.Lock()
	defer m.reconnectMu.Unlock()

	if m.isSessionDone() {
		return
	}

	m.onConnect()
}

func (m *Mastodon) dispatchMastodonEvent(event mastodon.Event) {
	if m.isSessionDone() {
		return
	}

	if !m.connected.Swap(true) && m.onConnect != nil {
		go m.runOnConnect()
	}

	switch event := event.(type) {
	case *mastodon.UpdateEvent:
		m.handleMastodonUpdate(event)
	case *mastodon.UpdateEditEvent:
		m.handleMastodonUpdateEdit(event)
	case *mastodon.NotificationEvent:
		m.handleMastodonNotification(event)
	}
}

func (m *Mastodon) isSessionDone() bool {
	return m.loggedOut.Load() || m.authExpired.Load() || (m.ctx != nil && m.ctx.Err() != nil)
}

func (m *Mastodon) restartStream(oldCh chan mastodon.Event, oldCancel context.CancelFunc, ctxDone <-chan struct{}, baseBackoff, maxBackoff time.Duration) (chan mastodon.Event, context.CancelFunc, <-chan struct{}, bool) {
	m.endStreamAttempt(oldCancel)
	m.drainStreamChan(oldCh)

	if m.isSessionDone() {
		return nil, nil, nil, false
	}

	if m.connected.Swap(false) {
		m.notifyWsError(errSuspendResume)
	}

	if m.isSessionDone() {
		return nil, nil, nil, false
	}

	backoff := baseBackoff

	for {
		streamCtx, streamCancel := m.beginStreamAttempt()

		newCh, err := m.openStream(streamCtx, m.mc)
		if err == nil {
			m.setEventChanIn(newCh)

			return newCh, streamCancel, streamCtx.Done(), true
		}

		m.endStreamAttempt(streamCancel)

		stop, nextBackoff := m.handleStreamError(err, ctxDone, nil, backoff, baseBackoff, maxBackoff)
		if stop {
			return nil, nil, nil, false
		}

		backoff = nextBackoff
	}
}

type streamSession struct {
	ch         chan mastodon.Event
	cancel     context.CancelFunc
	done       <-chan struct{}
	backoff    time.Duration
	base       time.Duration
	maxBackoff time.Duration
	ctxDone    <-chan struct{}
}

func (m *Mastodon) restartStreamSession(s *streamSession) bool {
	ch, cancel, done, ok := m.restartStream(s.ch, s.cancel, s.ctxDone, s.base, s.maxBackoff)
	if !ok {
		return false
	}

	s.ch = ch
	s.cancel = cancel
	s.done = done
	s.backoff = s.base

	return true
}

func (m *Mastodon) handleErrorEvent(s *streamSession, err error) bool {
	if m.isStreamRestarted() && !isMastodonAuthError(err) {
		return m.restartStreamSession(s)
	}

	stop, nextBackoff := m.handleStreamError(err, s.ctxDone, s.done, s.backoff, s.base, s.maxBackoff)
	if stop {
		m.endStreamAttempt(s.cancel)

		return false
	}

	if m.isStreamRestarted() {
		return m.restartStreamSession(s)
	}

	s.backoff = nextBackoff

	return true
}

func (m *Mastodon) newStreamSession() *streamSession {
	var ctxDone <-chan struct{}
	if m.ctx != nil {
		ctxDone = m.ctx.Done()
	}

	baseBackoff, maxBackoff := m.streamBackoffBounds()
	curCh, curCancel, streamDone := m.currentStreamState()

	return &streamSession{
		ch:         curCh,
		cancel:     curCancel,
		done:       streamDone,
		backoff:    baseBackoff,
		base:       baseBackoff,
		maxBackoff: maxBackoff,
		ctxDone:    ctxDone,
	}
}

func (m *Mastodon) handleMastodon() {
	defer m.drainEventChanIn()

	s := m.newStreamSession()

	for {
		select {
		case <-s.ctxDone:
			m.endStreamAttempt(s.cancel)

			return
		case <-m.streamConnectedCh:
			if m.maybeMarkStreamReconnected() {
				s.backoff = s.base
			}
		case event, ok := <-s.ch:
			if m.isSessionDone() {
				m.endStreamAttempt(s.cancel)

				return
			}

			if !ok {
				if !m.isStreamRestarted() {
					m.endStreamAttempt(s.cancel)

					return
				}

				if !m.restartStreamSession(s) {
					return
				}

				continue
			}

			m.traceMastodonEvent(event)

			if errEv, isErr := event.(*mastodon.ErrorEvent); isErr {
				if !m.handleErrorEvent(s, errEv.Err) {
					return
				}

				continue
			}

			s.backoff = s.base

			m.dispatchMastodonEvent(event)
		}
	}
}

func (m *Mastodon) handleStreamError(err error, ctxDone, streamDone <-chan struct{}, backoff, baseBackoff, maxBackoff time.Duration) (bool, time.Duration) {
	log := getMastodonLogger()

	if isMastodonAuthError(err) {
		log.Errorf("mastodon stream authentication error: %v", m.redactErr(err))
		m.authExpired.Store(true)
		m.connected.Store(false)
		m.notifyWsError(bridge.WrapAuthExpired(err))

		if m.cancel != nil {
			m.cancel()
		}

		return true, backoff
	}

	if m.connected.Swap(false) {
		backoff = baseBackoff

		m.notifyWsError(err)
	}

	if m.isSessionDone() {
		return true, backoff
	}

	if m.maybeMarkStreamReconnected() {
		return false, baseBackoff
	}

	m.resetConnections()

	wait := jitterBackoff(backoff)
	log.Warnf("mastodon stream error (retrying in %s): %v", wait.Round(time.Millisecond), m.redactErr(err))

	timer := time.NewTimer(wait)
	defer timer.Stop()

	for {
		select {
		case <-ctxDone:
			return true, backoff
		case <-streamDone:
			return false, baseBackoff
		case <-m.streamConnectedCh:
			if m.maybeMarkStreamReconnected() {
				return false, baseBackoff
			}
		case <-timer.C:
			return false, min(backoff*2, maxBackoff)
		}
	}
}

func isBlockBreakTag(tagName []byte) bool {
	switch string(tagName) {
	case "p", "div", "li", "blockquote":
		return true
	default:
		return false
	}
}

func stripHTMLTags(s string) string {
	if !strings.ContainsAny(s, "<&") {
		return s
	}

	var (
		b         strings.Builder
		needBreak bool
	)

	b.Grow(len(s))

	z := html.NewTokenizer(strings.NewReader(s))

	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}

		switch tt {
		case html.TextToken:
			text := z.Text()
			if needBreak {
				text = bytes.TrimLeft(text, "\r\n")
				if len(text) == 0 {
					continue
				}

				if b.Len() > 0 {
					b.WriteByte('\n')
				}

				needBreak = false
			}

			b.Write(text)
		case html.StartTagToken, html.SelfClosingTagToken:
			tagName, _ := z.TagName()
			if string(tagName) == "br" {
				b.WriteByte('\n')

				needBreak = false
			}
		case html.EndTagToken:
			tagName, _ := z.TagName()
			if isBlockBreakTag(tagName) && b.Len() > 0 {
				needBreak = true
			}
		}
	}

	return b.String()
}

func (m *Mastodon) sendPublicMessage(ghost *bridge.UserInfo, msg, channelID, msgID, eventKind string, createAt int64) {
	if m.isSessionDone() || m.eventChan == nil {
		return
	}

	event := &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			Text:      msg,
			ChannelID: channelID,
			Sender:    ghost,
			MessageID: msgID,
			Event:     eventKind,
			CreateAt:  createAt,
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

func (m *Mastodon) redactLogs() bool {
	return m != nil && m.cfg.RedactMessageLogsEnabled()
}

func (m *Mastodon) redactErr(err error) error {
	return config.RedactLogError(m.redactLogs(), err)
}

func formatRedactedMastodonEvent(event mastodon.Event) string {
	switch ev := event.(type) {
	case *mastodon.UpdateEvent:
		if ev != nil && ev.Status != nil {
			return fmt.Sprintf("type=update id=%s account=%s visibility=%s [redacted]", ev.Status.ID, ev.Status.Account.Acct, ev.Status.Visibility)
		}
	case *mastodon.UpdateEditEvent:
		if ev != nil && ev.Status != nil {
			return fmt.Sprintf("type=update_edit id=%s account=%s visibility=%s [redacted]", ev.Status.ID, ev.Status.Account.Acct, ev.Status.Visibility)
		}
	case *mastodon.NotificationEvent:
		if ev != nil && ev.Notification != nil {
			return fmt.Sprintf("type=notification kind=%s id=%s account=%s [redacted]", ev.Notification.Type, ev.Notification.ID, ev.Notification.Account.Acct)
		}
	case *mastodon.ConversationEvent:
		if ev != nil && ev.Conversation != nil {
			return fmt.Sprintf("type=conversation id=%s accounts=%d [redacted]", ev.Conversation.ID, len(ev.Conversation.Accounts))
		}
	case *mastodon.DeleteEvent:
		if ev != nil {
			return fmt.Sprintf("type=delete id=%s", ev.ID)
		}
	}

	return fmt.Sprintf("type=%T [redacted]", event)
}

func (m *Mastodon) traceMastodonEvent(event mastodon.Event) {
	log := getMastodonLogger()
	if log.Logger.IsLevelEnabled(logrus.TraceLevel) && !m.isLogExcludedEvent(event) {
		if m.redactLogs() {
			log.Tracef("handleMastodon %s", formatRedactedMastodonEvent(event))
		} else {
			log.Tracef("handleMastodon %s", spew.Sdump(event))
		}
	}
}

func (m *Mastodon) isLogExcludedAccount(acct *mastodon.Account) bool {
	if m == nil || m.cfg == nil || acct == nil {
		return false
	}

	brCfg := &m.cfg.Current().Mastodon.Bridge
	if !brCfg.HasLogExcludeUsers() {
		return false
	}

	ircNick := strings.ReplaceAll(acct.Acct, "@", "|")
	localUser := ""
	qualified := ""

	if !strings.Contains(acct.Acct, "@") {
		localUser = acct.Username

		if acct.Username != "" {
			m.RLock()
			host := m.serverHost
			m.RUnlock()

			if host != "" {
				qualified = acct.Username + "@" + host
			}
		}
	}

	return brCfg.IsLogExcludedUser(string(acct.ID), localUser, acct.Acct, ircNick, qualified)
}

func (m *Mastodon) isLogExcludedChannel(channelID string) bool {
	if m == nil || m.cfg == nil {
		return false
	}

	return m.cfg.Current().Mastodon.Bridge.IsLogExcludedChannel(channelID)
}

func (m *Mastodon) isLogExcludedConversation(conv *mastodon.Conversation) bool {
	if conv == nil {
		return false
	}

	if conv.LastStatus != nil && m.isLogExcludedAccount(&conv.LastStatus.Account) {
		return true
	}

	if len(conv.Accounts) == 0 {
		return false
	}

	matchedAny := false

	for _, acct := range conv.Accounts {
		if acct == nil {
			continue
		}

		if !m.isLogExcludedAccount(acct) {
			return false
		}

		matchedAny = true
	}

	return matchedAny
}

func (m *Mastodon) isLogExcludedEvent(event mastodon.Event) bool {
	switch ev := event.(type) {
	case *mastodon.UpdateEvent:
		if ev != nil && ev.Status != nil {
			return m.isLogExcludedAccount(&ev.Status.Account) || m.isLogExcludedChannel("mastodon")
		}
	case *mastodon.UpdateEditEvent:
		if ev != nil && ev.Status != nil {
			return m.isLogExcludedAccount(&ev.Status.Account) || m.isLogExcludedChannel("mastodon")
		}
	case *mastodon.NotificationEvent:
		if ev != nil && ev.Notification != nil {
			return m.isLogExcludedAccount(&ev.Notification.Account)
		}
	case *mastodon.ConversationEvent:
		if ev != nil {
			return m.isLogExcludedConversation(ev.Conversation)
		}
	}

	return false
}

func (m *Mastodon) handleMastodonNotification(event *mastodon.NotificationEvent) {
	if event == nil || event.Notification == nil {
		return
	}

	log := getMastodonLogger()
	if log.Logger.IsLevelEnabled(logrus.TraceLevel) && !m.isLogExcludedAccount(&event.Notification.Account) {
		if m.redactLogs() {
			log.Tracef("handleMastodonNotification %s", formatRedactedMastodonEvent(event))
		} else {
			log.Tracef("handleMastodonNotification %s", spew.Sdump(event))
		}
	}
}

func formatMastodonStatus(s *mastodon.Status, useUnicode bool) []string {
	if s == nil {
		return nil
	}

	var boostPrefix string

	target := s
	if s.Reblog != nil {
		target = s.Reblog

		acct := cmp.Or(target.Account.Acct, target.Account.Username)
		if acct != "" {
			boostPrefix = fmt.Sprintf("RT @%s: ", acct)
		} else {
			boostPrefix = "RT: "
		}
	}

	var lines []string

	if spoiler := strings.TrimSpace(strings.Join(strings.Fields(target.SpoilerText), " ")); spoiler != "" {
		lines = append(lines, fmt.Sprintf("[CW: %s]", spoiler))
	}

	if body := strings.TrimSpace(stripHTMLTags(target.Content)); body != "" {
		for line := range strings.SplitSeq(body, "\n") {
			lines = append(lines, line)
		}
	}

	for i := range target.MediaAttachments {
		if line := formatMastodonAttachmentLine(&target.MediaAttachments[i], useUnicode); line != "" {
			lines = append(lines, line)
		}
	}

	if len(lines) == 0 {
		return nil
	}

	if boostPrefix != "" {
		lines[0] = boostPrefix + lines[0]
	}

	return lines
}

func formatMastodonAttachmentLine(att *mastodon.Attachment, useUnicode bool) string {
	mediaURL := cmp.Or(att.URL, att.RemoteURL, att.PreviewURL, att.TextURL)
	if mediaURL == "" {
		return ""
	}

	mediaType := cmp.Or(att.Type, "media")
	desc := strings.TrimSpace(strings.Join(strings.Fields(att.Description), " "))

	var dim string

	if w, h := att.Meta.Original.Width, att.Meta.Original.Height; w > 0 && h > 0 && w <= math.MaxInt && h <= math.MaxInt {
		dim = utils.FormatDimensions(int(w), int(h), useUnicode)
	}

	var meta string

	switch {
	case desc != "" && dim != "":
		meta = desc + ", " + dim
	case desc != "":
		meta = desc
	default:
		meta = dim
	}

	if meta != "" {
		return fmt.Sprintf("[%s: %s] %s", mediaType, meta, mediaURL)
	}

	return fmt.Sprintf("[%s] %s", mediaType, mediaURL)
}

func (m *Mastodon) handleMastodonUpdate(event *mastodon.UpdateEvent) {
	if event == nil || event.Status == nil {
		return
	}

	m.handleMastodonStatus(event, event.Status, false)
}

func (m *Mastodon) handleMastodonUpdateEdit(event *mastodon.UpdateEditEvent) {
	if event == nil || event.Status == nil {
		return
	}

	m.handleMastodonStatus(event, event.Status, true)
}

func (m *Mastodon) traceStatusEvent(event mastodon.Event, edited bool) {
	log := getMastodonLogger()
	if !log.Logger.IsLevelEnabled(logrus.TraceLevel) || m.isLogExcludedEvent(event) {
		return
	}

	label := "handleMastodonUpdate"
	if edited {
		label = "handleMastodonUpdateEdit"
	}

	if m.redactLogs() {
		log.Tracef("%s %s", label, formatRedactedMastodonEvent(event))

		return
	}

	log.Tracef("%s %s", label, spew.Sdump(event))
}

func (m *Mastodon) handleMastodonStatus(event mastodon.Event, status *mastodon.Status, edited bool) {
	m.traceStatusEvent(event, edited)

	useUnicode := m.cfg != nil && m.FormatterConfig().Unicode

	lines := formatMastodonStatus(status, useUnicode)
	if len(lines) == 0 {
		return
	}

	m.cacheAccount(&status.Account)

	if status.Reblog != nil {
		m.cacheAccount(&status.Reblog.Account)
	}

	ghost := m.createUser(&status.Account)
	if m.isSelfAccount(m.canonicalAccountKey(&status.Account)) {
		ghost.Ghost = false
		ghost.Me = true
	}

	text := strings.Join(lines, "\n")
	eventKind := ""

	var createAt int64

	if edited {
		text = utils.AppendMessageSuffix(text, utils.FormatActionSuffix(utils.SuffixEdited, useUnicode))
		eventKind = "post_edited"

		if !status.EditedAt.IsZero() {
			createAt = status.EditedAt.UnixMilli()
		} else if !status.CreatedAt.IsZero() {
			createAt = status.CreatedAt.UnixMilli()
		}
	} else if !status.CreatedAt.IsZero() {
		createAt = status.CreatedAt.UnixMilli()
	}

	const channelID = "mastodon"

	m.sendPublicMessage(ghost, text, channelID, string(status.ID), eventKind, createAt)
}

func (m *Mastodon) createUser(muser *mastodon.Account) *bridge.UserInfo {
	if muser.Username == "" {
		return &bridge.UserInfo{}
	}

	m.RLock()
	host := m.serverHost
	m.RUnlock()

	username := muser.Username

	if host == "" {
		host = "unknown"

		if m.mc != nil {
			u, err := url.Parse(m.mc.Config.Server)
			if err == nil && u.Hostname() != "" {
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

	canonicalUser := username
	if host != "" {
		canonicalUser = username + "@" + host
	}

	info := &bridge.UserInfo{
		Nick:        strings.ReplaceAll(muser.Acct, "@", "|"),
		User:        canonicalUser,
		Ident:       username,
		Real:        cmp.Or(strings.TrimSpace(muser.DisplayName), username),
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
	return !m.loggedOut.Load() && !m.authExpired.Load() && m.connected.Load()
}

func (m *Mastodon) MsgUserThread(ctx context.Context, username, parentID, text string) (string, error) {
	return "", errMastodonUnsupported
}

func (m *Mastodon) MsgChannelThread(ctx context.Context, username, parentID, text string) (string, error) {
	return "", errMastodonUnsupported
}

func (m *Mastodon) ModifyPost(ctx context.Context, channelID, text string) error {
	return errMastodonUnsupported
}

func (m *Mastodon) AddReaction(ctx context.Context, msgID, emoji string) error {
	return errMastodonUnsupported
}

func (m *Mastodon) RemoveReaction(ctx context.Context, msgID, emoji string) error {
	return errMastodonUnsupported
}

func (m *Mastodon) SetTopic(ctx context.Context, channelID, text string) error {
	return errMastodonUnsupported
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

func (m *Mastodon) Ping(ctx context.Context, _ ...string) error {
	if m.mc == nil || (m.ctx != nil && m.ctx.Err() != nil) {
		return errors.New("mastodon: not connected")
	}

	_, err := m.mc.GetAccountCurrentUser(ctx)

	return err
}

func (m *Mastodon) NormalizePostID(msgID string) string {
	return msgID
}

func (m *Mastodon) SendTyping(ctx context.Context, channelName string) {
}
