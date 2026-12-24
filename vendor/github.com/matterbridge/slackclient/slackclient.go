// Package slackclient is a small Slack client library used by matterircd
// (and usable by matterbridge), the equivalent of matterclient for Mattermost.
package slackclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/sirupsen/logrus"
	"github.com/slack-go/slack"
)

type Credentials struct {
	Login    string
	Team     string
	Pass     string
	Token    string
	MFAToken string
}

type presenceEntry struct {
	presence   slack.UserPresence
	fetchedAt  int64
	verifiedAt int64
}

type userChannelsEntry struct {
	channels  []string
	fetchedAt int64
}

type channelMembersEntry struct {
	members   []string
	fetchedAt int64
}

type Client struct {
	sync.RWMutex

	LazyPublicChannels bool
	Timeout            int

	cred                 Credentials
	token                string
	httpClient           *httpClient
	sc                   *slack.Client
	rtm                  *slack.RTM
	info                 *slack.Info
	users                map[string]slack.User
	presences            map[string]presenceEntry
	channels             map[string]string
	channelData          map[string]slack.Channel
	channelsFetchedAt    int64
	publicChannelsSynced bool
	publicChannelsMu     sync.Mutex
	joinedChannels       map[string]bool
	channelMembers       map[string]channelMembersEntry
	userChannels         map[string]userChannelsEntry
	dmChannels           map[string]string
	recentSent           map[string][]string
	sending              map[string]int
	sentCh               chan struct{}
	pongCh               chan struct{}
	connected            atomic.Bool
	wsConnected          atomic.Bool
	usersLoaded          atomic.Bool
	initUsersMu          sync.Mutex
	initUsersDone        chan struct{}
	initUsersCancel      context.CancelFunc

	initialChannelsLogged atomic.Bool

	wsConnMu             sync.Mutex
	activeWSConn         net.Conn
	watchdogMu           sync.Mutex
	watchdogCancel       context.CancelFunc
	watchdogDone         chan struct{}
	suspendResetInFlight atomic.Bool

	logger        *logrus.Entry
	rootLogger    *logrus.Logger
	apiLogger     *logrus.Entry
	rootAPILogger *logrus.Logger
}

func New(cred Credentials) *Client {
	// Logger for the rest of slackclient
	rootLogger := logrus.New()
	rootLogger.SetFormatter(&prefixed.TextFormatter{
		PrefixPadding: 13,
		DisableColors: false,
		FullTimestamp: true,
	})
	// Logger for Slack API calls
	rootAPILogger := logrus.New()
	rootAPILogger.SetFormatter(&prefixed.TextFormatter{
		PrefixPadding: 18,
		DisableColors: false,
		FullTimestamp: true,
	})
	// Default to higher than "warn" to not log anything
	rootAPILogger.SetLevel(logrus.ErrorLevel)

	return &Client{
		cred:           cred,
		users:          make(map[string]slack.User),
		presences:      make(map[string]presenceEntry),
		channels:       make(map[string]string),
		channelData:    make(map[string]slack.Channel),
		joinedChannels: make(map[string]bool),
		channelMembers: make(map[string]channelMembersEntry),
		userChannels:   make(map[string]userChannelsEntry),
		dmChannels:     make(map[string]string),
		recentSent:     make(map[string][]string),
		sending:        make(map[string]int),
		sentCh:         make(chan struct{}),
		pongCh:         make(chan struct{}, 1),
		rootLogger:     rootLogger,
		logger:         rootLogger.WithFields(logrus.Fields{"prefix": "slackclient"}),
		rootAPILogger:  rootAPILogger,
		apiLogger:      rootAPILogger.WithFields(logrus.Fields{"prefix": "slackclient: API"}),
	}
}

// ErrAuthExpired indicates that the Slack token or browser session cookie has
// expired or been revoked and cannot be recovered without re-authenticating.
var ErrAuthExpired = errors.New("slackclient: authentication failed (invalid or revoked token/cookie)")

func (c *Client) httpTimeout() time.Duration {
	if c.Timeout > 0 {
		return time.Duration(c.Timeout) * time.Second
	}

	return defaultHTTPTimeout
}

func (c *Client) Login() error {
	return c.LoginContext(context.Background())
}

func (c *Client) LoginContext(ctx context.Context) error {
	var err error

	if c.cred.Token == "" {
		c.cred.Token, err = c.getSlackTokenContext(ctx)
		if err != nil {
			return err
		}
	}

	var cookie string

	token := c.cred.Token

	if strings.HasPrefix(c.cred.Token, "xoxc") {
		token, cookie, err = passwordToTokenAndCookie(c.cred.Token)
		if err != nil {
			return err
		}
	}

	hc := newHTTPClient(cookie, c.httpTimeout(), c.logger, c.apiLogger)

	opts := []slack.Option{
		slack.OptionDebug(true),
		slack.OptionLog(slackLogAdapter{logger: c.apiLogger}),
		slack.OptionHTTPClient(hc),
	}

	rtmOpts := []slack.RTMOption{
		slack.RTMOptionPingInterval(rtmPingInterval),
		slack.RTMOptionDialer(newWebSocketDialerWithHook(cookie, c.setActiveWSConn)),
	}

	sc := slack.New(token, opts...)
	rtm := sc.NewRTM(rtmOpts...)

	c.Lock()
	c.token = token
	c.httpClient = hc
	c.sc = sc
	c.rtm = rtm
	c.resetSessionCachesLocked()
	c.Unlock()
	c.resetUserPrefetch()

	go rtm.ManageConnection()

	err = c.waitForInfo(ctx, rtm)
	if err != nil {
		c.cleanupFailedLogin(rtm)

		return err
	}

	c.connected.Store(true)
	c.wsConnected.Store(true)
	c.suspendResetInFlight.Store(false)
	//nolint:contextcheck // Watchdog lives for the session until Disconnect/Logout, not LoginContext's dial timeout.
	c.startSuspendWatchdog()

	return nil
}

func (c *Client) cleanupFailedLogin(rtm *slack.RTM) {
	c.stopSuspendWatchdog()
	defer c.clearActiveWSConn()

	_ = disconnectRTM(rtm)

	c.Lock()
	if c.rtm == rtm {
		c.sc = nil
		c.rtm = nil
		c.token = ""
		c.httpClient = nil
		c.info = nil
	}
	c.Unlock()
}

func (c *Client) resetSessionCachesLocked() {
	c.users = make(map[string]slack.User)
	c.presences = make(map[string]presenceEntry)
	c.channels = make(map[string]string)
	c.channelData = make(map[string]slack.Channel)
	c.joinedChannels = make(map[string]bool)
	c.channelsFetchedAt = 0
	c.publicChannelsSynced = false
	c.initialChannelsLogged.Store(false)
	c.userChannels = make(map[string]userChannelsEntry)
}

func (c *Client) waitForInfo(ctx context.Context, rtm *slack.RTM) error {
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-rtm.IncomingEvents:
			if !ok {
				return errors.New("couldn't connect in 10 seconds. Check your credentials")
			}

			switch ev := msg.Data.(type) {
			case *slack.ConnectedEvent:
				c.Lock()
				c.info = ev.Info
				c.Unlock()

				if ev.Info != nil && ev.Info.Team != nil {
					c.logger.Infof("found our team %s (id: %s)", ev.Info.Team.Name, ev.Info.Team.ID)
				}

				return nil
			case *slack.InvalidAuthEvent:
				return ErrAuthExpired
			}
		case <-timer.C:
			return errors.New("couldn't connect in 10 seconds. Check your credentials")
		}
	}
}

var errNotConnected = errors.New("slackclient: not connected")

func (c *Client) apiClient() *slack.Client {
	c.RLock()
	sc := c.sc
	c.RUnlock()

	return sc
}

func (c *Client) rtmClient() *slack.RTM {
	c.RLock()
	rtm := c.rtm
	c.RUnlock()

	return rtm
}

func (c *Client) rtmInfo() *slack.Info {
	c.RLock()
	info := c.info
	c.RUnlock()

	return info
}

const disconnectTimeout = 5 * time.Second

func disconnectRTM(rtm *slack.RTM) error {
	if rtm == nil {
		return nil
	}

	done := make(chan error, 1)
	stopDrain := make(chan struct{})

	// Drain IncomingEvents while Disconnect() signals killChannel, because
	// slack-go's handleEvents blocks unconditionally on IncomingEvents <-
	// and never reads killChannel while the 50-event buffer is full.
	go func() {
		for {
			select {
			case <-stopDrain:
				return
			case _, ok := <-rtm.IncomingEvents:
				if !ok {
					return
				}
			}
		}
	}()

	go func() {
		err := rtm.Disconnect()

		close(stopDrain)

		done <- err
	}()

	timer := time.NewTimer(disconnectTimeout)
	defer timer.Stop()

	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errors.New("slackclient: rtm disconnect timed out")
	}
}

func (c *Client) Disconnect() error {
	c.wsConnected.Store(false)

	c.stopSuspendWatchdog()
	defer c.clearActiveWSConn()

	rtm := c.rtmClient()
	if rtm == nil {
		return nil
	}

	return disconnectRTM(rtm)
}

func (c *Client) Logout() error {
	c.logger.Debug("calling logout from slack")

	c.wsConnected.Store(false)
	c.connected.Store(false)

	err := c.Disconnect()
	if err != nil {
		c.logger.Debug("logoutfrom slack", err)
	}

	c.resetUserPrefetch()

	c.Lock()
	c.sc = nil
	c.rtm = nil
	c.token = ""
	c.httpClient = nil
	c.info = nil
	c.channelsFetchedAt = 0
	c.publicChannelsSynced = false
	c.initialChannelsLogged.Store(false)
	c.recentSent = nil
	c.sending = nil
	c.broadcastSentLocked()
	c.Unlock()

	if err != nil {
		return err
	}

	c.logger.Info("logout succeeded")

	return nil
}

func (c *Client) Connected() bool {
	return c.connected.Load()
}

// SetWSConnected updates live RTM WebSocket readiness so SendTyping and WsPing
// fail fast while disconnected or reconnecting instead of filling outgoingMessages.
func (c *Client) SetWSConnected(connected bool) {
	c.wsConnected.Store(connected)
	c.suspendResetInFlight.Store(false)
}

// MarkAuthExpired marks the session and WebSocket disconnected after InvalidAuthEvent.
func (c *Client) MarkAuthExpired() {
	c.wsConnected.Store(false)
	c.connected.Store(false)
	c.stopSuspendWatchdog()
	c.clearActiveWSConn()
}

func (c *Client) NotifyPong() {
	if c.pongCh == nil {
		return
	}

	select {
	case c.pongCh <- struct{}{}:
	default:
	}
}

func (c *Client) HttpPing(ctx context.Context) error {
	sc := c.apiClient()
	if sc == nil || !c.connected.Load() {
		return errNotConnected
	}

	_, err := sc.AuthTestContext(ctx)

	return err
}

func (c *Client) WsPing(ctx context.Context) error {
	rtm := c.rtmClient()
	if rtm == nil || !c.connected.Load() || !c.wsConnected.Load() {
		return errors.New("slackclient: websocket not connected")
	}

	if c.pongCh != nil {
		select {
		case <-c.pongCh:
		default:
		}
	}

	rtm.SendMessage(&slack.OutgoingMessage{Type: "ping"})

	if c.pongCh == nil {
		return nil
	}

	select {
	case <-c.pongCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) Ping(ctx context.Context) error {
	return c.HttpPing(ctx)
}

func (c *Client) IncomingEvents() <-chan slack.RTMEvent {
	rtm := c.rtmClient()
	if rtm == nil {
		return nil
	}

	return rtm.IncomingEvents
}

// SetLogLevel sets the log level of slackclient.
func (c *Client) SetLogLevel(level string) {
	setLevel(c.rootLogger, level)
}

// SetLogAPICalls sets the log level of the Slack API calls.
func (c *Client) SetLogAPICalls(level string) {
	setLevel(c.rootAPILogger, level)
}

func setLevel(l *logrus.Logger, level string) {
	lvl, err := logrus.ParseLevel(level)
	if err != nil {
		l.Warnf("invalid log level %q, keeping %s", level, l.GetLevel())

		return
	}

	l.SetLevel(lvl)
}

//nolint:unused
func (c *Client) ratelimitCheck(err error) {
	if rateLimitedError, ok := err.(*slack.RateLimitedError); ok {
		time.Sleep(rateLimitedError.RetryAfter)
	}
}

func postFormContext(ctx context.Context, client *http.Client, endpoint string, values url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(values.Encode()))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}

	defer resp.Body.Close()

	return io.ReadAll(resp.Body)
}

//nolint:funlen
func (c *Client) getSlackTokenContext(ctx context.Context) (string, error) {
	type findTeamResponseFull struct {
		slack.SlackResponse

		SSO    bool   `json:"sso"`
		TeamID string `json:"team_id"`
	}

	type loginResponseFull struct {
		slack.SlackResponse

		Token string `json:"token"`
	}

	client := &http.Client{Timeout: c.httpTimeout()}

	body, err := postFormContext(ctx, client, "https://slack.com/api/auth.findTeam", url.Values{"domain": {c.cred.Team}})
	if err != nil {
		return "", err
	}

	var findTeamResponse findTeamResponseFull

	err = json.Unmarshal(body, &findTeamResponse)
	if err != nil {
		return "", err
	}

	if !findTeamResponse.Ok {
		return "", errors.New(findTeamResponse.Error)
	}

	if findTeamResponse.SSO {
		return "", errors.New("SSO teams not yet supported")
	}

	signinValues := url.Values{
		"team":     {findTeamResponse.TeamID},
		"email":    {c.cred.Login},
		"password": {c.cred.Pass},
	}
	if c.cred.MFAToken != "" {
		signinValues.Set("pin", c.cred.MFAToken)
	}

	body, err = postFormContext(ctx, client, "https://slack.com/api/auth.signin", signinValues)
	if err != nil {
		return "", err
	}

	var loginResponse loginResponseFull

	err = json.Unmarshal(body, &loginResponse)
	if err != nil {
		return "", err
	}

	if !loginResponse.Ok {
		return "", errors.New(loginResponse.Error)
	}

	return loginResponse.Token, nil
}

// passwordToTokenAndCookie parses the password specified by the user into a
// Slack token and optionally a cookie Auth cookies can be specified by
// appending a "|" symbol and the base64-encoded auth cookie to the Slack token.
// taken from https://github.com/insomniacslk/irc-slack/blob/master/pkg/ircslack/irc_server.go
func passwordToTokenAndCookie(p string) (string, string, error) {
	parts := strings.Split(p, "|")

	switch len(parts) {
	case 1:
		// XXX should check that the token starts with xoxp- ?
		return parts[0], "", nil
	case 2:
		if !strings.HasPrefix(parts[0], "xoxc-") {
			return "", "", errors.New("auth cookie is set, but token does not start with xoxc-")
		}

		if parts[1] == "" {
			return "", "", errors.New("auth cookie is empty")
		}

		if !strings.HasPrefix(parts[1], "d=") || !strings.HasSuffix(parts[1], ";") {
			return "", "", errors.New("auth cookie must have the format 'd=XXX;'")
		}

		return parts[0], parts[1], nil
	default:
		return "", "", fmt.Errorf("failed to parse password into token and cookie, got %d components, want 1 or 2", len(parts))
	}
}

const (
	defaultHTTPTimeout   = 30 * time.Second
	slackDialTimeout     = 15 * time.Second
	slackKeepAlive       = 30 * time.Second
	slackIdleConnTimeout = 120 * time.Second
	slackH2SendPing      = 45 * time.Second
	slackH2PingTimeout   = 15 * time.Second
	rtmPingInterval      = 15 * time.Second
)

func newHTTPTransport() http.RoundTripper {
	// Preserve non-*http.Transport overrides (e.g. test host-rewriting RoundTrippers).
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return http.DefaultTransport
	}

	tr := base.Clone()
	tr.Proxy = http.ProxyFromEnvironment
	tr.DialContext = (&net.Dialer{
		Timeout:   slackDialTimeout,
		KeepAlive: slackKeepAlive,
	}).DialContext
	tr.ForceAttemptHTTP2 = true
	tr.MaxIdleConns = 100
	tr.MaxIdleConnsPerHost = 10
	tr.IdleConnTimeout = slackIdleConnTimeout
	tr.TLSHandshakeTimeout = slackDialTimeout
	tr.ExpectContinueTimeout = time.Second
	tr.HTTP2 = &http.HTTP2Config{
		SendPingTimeout: slackH2SendPing,
		PingTimeout:     slackH2PingTimeout,
	}

	return tr
}

func newHTTPClient(cookie string, timeout time.Duration, logger, apiLogger *logrus.Entry) *httpClient {
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}

	return &httpClient{
		c: http.Client{
			Timeout:   timeout,
			Transport: newHTTPTransport(),
		},
		cookie:    cookie,
		logger:    logger,
		apiLogger: apiLogger,
	}
}

// custom HTTP client used to set the auth cookie if requested, and only over
// TLS.
// taken from https://github.com/insomniacslk/irc-slack/blob/master/pkg/ircslack/irc_server.go
type httpClient struct {
	c         http.Client
	cookie    string
	logger    *logrus.Entry
	apiLogger *logrus.Entry
}

// taken from https://github.com/insomniacslk/irc-slack/blob/master/pkg/ircslack/irc_server.go
func (hc *httpClient) Do(req *http.Request) (*http.Response, error) {
	if hc.cookie != "" {
		hc.logger.Trace("Setting auth cookie")

		if strings.ToLower(req.URL.Scheme) == "https" {
			req.Header.Add("Cookie", hc.cookie)
		} else {
			hc.logger.Warning("Cookie is set but connection is not HTTPS, skipping")
		}
	}

	start := time.Now()

	resp, err := hc.c.Do(req)
	duration := time.Since(start).Round(time.Millisecond)

	if err != nil {
		hc.apiLogger.Warnf("%s %s: %s (%s)", req.Method, req.URL.Path, err, duration)
		return resp, err
	}

	// Only the path is logged; the query string or body can carry credentials.
	hc.apiLogger.Warnf("%s %s: %d (%s)", req.Method, req.URL.Path, resp.StatusCode, duration)

	return resp, nil
}

func newWebSocketDialer(cookie string) *websocket.Dialer {
	return newWebSocketDialerWithHook(cookie, nil)
}

func newWebSocketDialerWithHook(cookie string, onDial func(net.Conn)) *websocket.Dialer {
	baseDialer := &net.Dialer{
		Timeout:   slackDialTimeout,
		KeepAlive: slackKeepAlive,
	}

	dialer := *websocket.DefaultDialer
	dialer.HandshakeTimeout = slackDialTimeout
	dialer.NetDialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := baseDialer.DialContext(ctx, network, addr)
		if err == nil && conn != nil && onDial != nil {
			onDial(conn)
		}

		return conn, err
	}

	if cookie != "" {
		val := strings.TrimSuffix(strings.TrimPrefix(cookie, "d="), ";")
		dialer.Jar = &staticCookieJar{
			cookies: []*http.Cookie{{
				Name:     "d",
				Value:    val,
				Secure:   true,
				HttpOnly: true,
				SameSite: http.SameSiteStrictMode,
			}},
		}
	}

	return &dialer
}

type slackLogAdapter struct {
	logger *logrus.Entry
}

func (l slackLogAdapter) Output(_ int, s string) error {
	l.logger.Trace(strings.TrimRight(s, "\r\n"))

	return nil
}

type staticCookieJar struct {
	cookies []*http.Cookie
}

func (j *staticCookieJar) SetCookies(_ *url.URL, _ []*http.Cookie) {}

func (j *staticCookieJar) Cookies(u *url.URL) []*http.Cookie {
	if strings.EqualFold(u.Scheme, "https") {
		return j.cookies
	}

	return nil
}
