// Package slackclient is a small Slack client library used by matterircd
// (and usable by matterbridge), the equivalent of matterclient for Mattermost.
package slackclient

import (
	"context"
	"crypto/tls"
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
	SkipTLSVerify      bool
	Timeout            int
	UserAgent          string

	cred                 Credentials
	token                string
	httpClient           *httpClient
	sc                   *slack.Client
	rtm                  *slackRTM
	info                 *slack.Info
	users                map[string]slack.User
	presences            map[string]presenceEntry
	presenceFetched      map[string]int64
	channels             map[string]string
	channelData          map[string]slack.Channel
	channelsFetchedAt    int64
	publicChannelsSynced bool
	publicChannelsMu     sync.Mutex
	joinedChannels       map[string]bool
	channelMembers       map[string]channelMembersEntry
	userChannels         map[string]userChannelsEntry
	topicFetchedAt       map[string]int64
	dmChannels           map[string]string
	recentSent           map[string][]string
	sending              map[string]int
	sentCh               chan struct{}
	connected            atomic.Bool
	wsConnected          atomic.Bool
	usersLoaded          atomic.Bool
	initUsersMu          sync.Mutex
	initUsersRun         *userInitRun
	initUsersCancel      context.CancelFunc

	initialChannelsLogged atomic.Bool
	redactLogs            atomic.Int32
	apiStats              apiStatsCounters

	watchdogMu        sync.Mutex
	watchdogCancel    context.CancelFunc
	watchdogDone      chan struct{}
	watchdogResetWall atomic.Int64
	watchdogResetSeq  atomic.Uint64
	watchdogClock     func() time.Time

	logger        *logrus.Entry
	rootLogger    *logrus.Logger
	apiLogger     *logrus.Entry
	rootAPILogger *logrus.Logger
}

const (
	logPrefix    = "slackclient"
	apiLogPrefix = "slackclient: API"
)

func newPrefixedLogger(prefix string) *logrus.Logger {
	l := logrus.New()
	l.SetFormatter(&prefixed.TextFormatter{
		PrefixPadding: len(prefix) + 1,
		DisableColors: false,
		FullTimestamp: true,
	})

	return l
}

func newLoggers() (*logrus.Logger, *logrus.Logger) {
	// Logger for the rest of slackclient
	rootLogger := newPrefixedLogger(logPrefix)
	// Logger for Slack API calls
	rootAPILogger := newPrefixedLogger(apiLogPrefix)
	// Default to higher than "warn" to not log anything
	rootAPILogger.SetLevel(logrus.ErrorLevel)

	return rootLogger, rootAPILogger
}

func New(cred Credentials) *Client {
	rootLogger, rootAPILogger := newLoggers()

	return &Client{
		cred:            cred,
		users:           make(map[string]slack.User),
		presences:       make(map[string]presenceEntry),
		presenceFetched: make(map[string]int64),
		channels:        make(map[string]string),
		channelData:     make(map[string]slack.Channel),
		joinedChannels:  make(map[string]bool),
		channelMembers:  make(map[string]channelMembersEntry),
		userChannels:    make(map[string]userChannelsEntry),
		topicFetchedAt:  make(map[string]int64),
		dmChannels:      make(map[string]string),
		recentSent:      make(map[string][]string),
		sending:         make(map[string]int),
		sentCh:          make(chan struct{}),
		rootLogger:      rootLogger,
		logger:          rootLogger.WithFields(logrus.Fields{"prefix": logPrefix}),
		rootAPILogger:   rootAPILogger,
		apiLogger:       rootAPILogger.WithFields(logrus.Fields{"prefix": apiLogPrefix}),
	}
}

// ErrAuthExpired indicates that the Slack token or browser session cookie has
// expired or been revoked and cannot be recovered without re-authenticating.
var ErrAuthExpired = errors.New("slackclient: authentication failed (invalid or revoked token/cookie)")

// ErrRoutineReconnect indicates an expected server-initiated socket recycle
// (such as an RTM goodbye event or a clean Going Away / Service Restart close)
// rather than an unexpected network or server failure.
var ErrRoutineReconnect = errors.New("slackclient: routine connection recycle")

func (c *Client) httpTimeout() time.Duration {
	if c.Timeout > 0 {
		return time.Duration(c.Timeout) * time.Second
	}

	return defaultHTTPTimeout
}

func (c *Client) connectTimeout() time.Duration {
	if c.Timeout > 0 {
		return time.Duration(c.Timeout) * time.Second
	}

	return rtmConnectTimeout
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

	hc := newHTTPClientWithOpts(cookie, c.UserAgent, c.httpTimeout(), c.SkipTLSVerify, c.logger, c.apiLogger, &c.apiStats)
	hc.redactLogs = &c.redactLogs

	opts := []slack.Option{
		slack.OptionDebug(true),
		slack.OptionLog(slackLogAdapter{logger: c.apiLogger, redactLogs: &c.redactLogs}),
		slack.OptionHTTPClient(hc),
	}

	sc := slack.New(token, opts...)
	rtm := newSlackRTM(sc, newWebSocketDialerWithTLS(cookie, c.SkipTLSVerify), hc, c.setRTMInfo, c.logger, c.apiLogger)
	rtm.redactLogs = &c.redactLogs
	rtm.userAgent = c.UserAgent
	rtm.connectTimeout = c.connectTimeout()
	rtm.onConnect = c.resetSuspendWatchdog

	c.Lock()
	c.token = token
	c.httpClient = hc
	c.sc = sc
	c.rtm = rtm
	c.resetSessionCachesLocked()
	c.Unlock()
	c.resetUserPrefetch()

	//nolint:contextcheck // RTM loop lives for the session until Disconnect/Logout, not LoginContext's dial timeout.
	go rtm.run()

	err = c.waitForInfo(ctx, rtm)
	if err != nil {
		c.cleanupFailedLogin(rtm)

		return err
	}

	c.connected.Store(true)
	c.wsConnected.Store(true)
	//nolint:contextcheck // Watchdog lives for the session until Disconnect/Logout, not LoginContext's dial timeout.
	c.startSuspendWatchdog()

	return nil
}

func (c *Client) setRTMInfo(info *slack.Info) {
	c.Lock()
	c.info = info
	c.Unlock()
}

func (c *Client) cleanupFailedLogin(rtm *slackRTM) {
	c.stopSuspendWatchdog()

	_ = rtm.disconnect(disconnectTimeout)

	var hc *httpClient

	c.Lock()
	if c.rtm == rtm {
		hc = c.httpClient
		c.sc = nil
		c.rtm = nil
		c.token = ""
		c.httpClient = nil
		c.info = nil
	}
	c.Unlock()

	if hc != nil {
		hc.closeIdleConnections()
	}
}

func (c *Client) resetSessionCachesLocked() {
	c.users = make(map[string]slack.User)
	c.presences = make(map[string]presenceEntry)
	c.presenceFetched = make(map[string]int64)
	c.channels = make(map[string]string)
	c.channelData = make(map[string]slack.Channel)
	c.joinedChannels = make(map[string]bool)
	c.channelMembers = make(map[string]channelMembersEntry)
	c.userChannels = make(map[string]userChannelsEntry)
	c.topicFetchedAt = make(map[string]int64)
	c.dmChannels = make(map[string]string)
	c.recentSent = make(map[string][]string)
	c.sending = make(map[string]int)
	c.channelsFetchedAt = 0
	c.publicChannelsSynced = false
	c.initialChannelsLogged.Store(false)
}

func (c *Client) waitForInfo(ctx context.Context, rtm *slackRTM) error {
	timeout := c.connectTimeout()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-rtm.incomingEvents:
			if !ok {
				return fmt.Errorf("couldn't connect in %s. Check your credentials", timeout)
			}

			switch ev := msg.Data.(type) {
			case *slack.ConnectedEvent:
				c.setRTMInfo(ev.Info)

				if ev.Info != nil && ev.Info.Team != nil {
					c.logger.Infof("found our team %s (id: %s)", c.redactTeam(ev.Info.Team.Name), ev.Info.Team.ID)
				}

				return nil
			case *slack.InvalidAuthEvent:
				return ErrAuthExpired
			}
		case <-timer.C:
			return fmt.Errorf("couldn't connect in %s. Check your credentials", timeout)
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

func (c *Client) rtmClient() *slackRTM {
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

func (c *Client) Disconnect() error {
	c.wsConnected.Store(false)

	c.stopSuspendWatchdog()

	rtm := c.rtmClient()
	if rtm == nil {
		return nil
	}

	return rtm.disconnect(disconnectTimeout)
}

func (c *Client) Logout() error {
	c.logger.Debug("calling logout from slack")

	c.wsConnected.Store(false)
	c.connected.Store(false)

	err := c.Disconnect()
	if err != nil && entryEnabled(c.logger, logrus.DebugLevel) {
		c.logger.Debug("logoutfrom slack", c.redactErr(err))
	}

	c.resetUserPrefetch()

	c.Lock()
	hc := c.httpClient
	c.sc = nil
	c.rtm = nil
	c.token = ""
	c.httpClient = nil
	c.info = nil
	c.resetSessionCachesLocked()
	c.broadcastSentLocked()
	c.Unlock()

	if hc != nil {
		hc.closeIdleConnections()
	}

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
// fail fast while disconnected or reconnecting instead of filling outgoing.
func (c *Client) SetWSConnected(connected bool) {
	if connected {
		c.resetSuspendWatchdog()
	}

	c.wsConnected.Store(connected)
}

// MarkAuthExpired marks the session and WebSocket disconnected after InvalidAuthEvent.
func (c *Client) MarkAuthExpired() {
	c.wsConnected.Store(false)
	c.connected.Store(false)
	c.stopSuspendWatchdog()
}

// NotifyPong is retained for backward compatibility; WsPing waiters are
// resolved directly by slackRTM.handlePong keyed by Pong.ReplyTo.
func (c *Client) NotifyPong() {}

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

	return rtm.ping(ctx)
}

func (c *Client) Ping(ctx context.Context) error {
	return c.HttpPing(ctx)
}

func (c *Client) IncomingEvents() <-chan slack.RTMEvent {
	rtm := c.rtmClient()
	if rtm == nil {
		return nil
	}

	return rtm.incomingEvents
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

func postFormContext(ctx context.Context, client *http.Client, endpoint, userAgent string, values url.Values, stats ...*apiStatsCounters) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(values.Encode()))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}

	var s *apiStatsCounters
	if len(stats) > 0 {
		s = stats[0]
	}

	start := time.Now()

	resp, err := client.Do(req)
	s.recordHTTP(time.Since(start), resp, err)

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

	client := &http.Client{
		Timeout:   c.httpTimeout(),
		Transport: newHTTPTransportWithTLS(c.SkipTLSVerify),
	}
	defer client.CloseIdleConnections()

	body, err := postFormContext(ctx, client, "https://slack.com/api/auth.findTeam", c.UserAgent, url.Values{"domain": {c.cred.Team}}, &c.apiStats)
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

	body, err = postFormContext(ctx, client, "https://slack.com/api/auth.signin", c.UserAgent, signinValues, &c.apiStats)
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
	return newHTTPTransportWithTLS(false)
}

func newHTTPTransportWithTLS(skipTLSVerify bool) http.RoundTripper {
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

	if skipTLSVerify {
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}

		tr.TLSClientConfig.InsecureSkipVerify = true
	}

	return tr
}

func newHTTPClient(cookie string, timeout time.Duration, logger, apiLogger *logrus.Entry) *httpClient {
	return newHTTPClientWithOpts(cookie, "", timeout, false, logger, apiLogger)
}

func newHTTPClientWithOpts(cookie, userAgent string, timeout time.Duration, skipTLSVerify bool, logger, apiLogger *logrus.Entry, stats ...*apiStatsCounters) *httpClient {
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}

	var s *apiStatsCounters
	if len(stats) > 0 {
		s = stats[0]
	}

	return &httpClient{
		c: http.Client{
			Timeout:   timeout,
			Transport: newHTTPTransportWithTLS(skipTLSVerify),
		},
		cookie:    cookie,
		userAgent: userAgent,
		logger:    logger,
		apiLogger: apiLogger,
		stats:     s,
	}
}

// custom HTTP client used to set the auth cookie if requested, and only over
// TLS.
// taken from https://github.com/insomniacslk/irc-slack/blob/master/pkg/ircslack/irc_server.go
type httpClient struct {
	c          http.Client
	cookie     string
	userAgent  string
	logger     *logrus.Entry
	apiLogger  *logrus.Entry
	redactLogs *atomic.Int32
	stats      *apiStatsCounters
}

// taken from https://github.com/insomniacslk/irc-slack/blob/master/pkg/ircslack/irc_server.go
func (hc *httpClient) Do(req *http.Request) (*http.Response, error) {
	if hc.userAgent != "" {
		req.Header.Set("User-Agent", hc.userAgent)
	}

	if hc.cookie != "" {
		if entryEnabled(hc.logger, logrus.TraceLevel) {
			hc.logger.Trace("Setting auth cookie")
		}

		if strings.ToLower(req.URL.Scheme) == "https" {
			req.Header.Add("Cookie", hc.cookie)
		} else if hc.logger != nil {
			hc.logger.Warning("Cookie is set but connection is not HTTPS, skipping")
		}
	}

	start := time.Now()

	resp, err := hc.c.Do(req)
	rawDuration := time.Since(start)
	hc.stats.recordHTTP(rawDuration, resp, err)
	hc.logAPIResult(req, resp, err, rawDuration)

	return resp, err
}

func (hc *httpClient) logAPIResult(req *http.Request, resp *http.Response, err error, rawDuration time.Duration) {
	if !entryEnabled(hc.apiLogger, logrus.WarnLevel) {
		return
	}

	var path string
	if req != nil && req.URL != nil {
		path = req.URL.Path
	}

	duration := rawDuration.Round(time.Millisecond)
	if err != nil {
		hc.apiLogger.Warnf("%s %s: %s (%s)", req.Method, path, redactErrValue(redactLevelFromAtomic(hc.redactLogs), err), duration)

		return
	}

	// Only the path is logged; the query string or body can carry credentials.
	hc.apiLogger.Warnf("%s %s: %d (%s)", req.Method, path, resp.StatusCode, duration)
}

func (hc *httpClient) closeIdleConnections() {
	if hc == nil {
		return
	}

	hc.c.CloseIdleConnections()
}

func newWebSocketDialer(cookie string) *websocket.Dialer {
	return newWebSocketDialerWithTLS(cookie, false)
}

func newWebSocketDialerWithTLS(cookie string, skipTLSVerify bool) *websocket.Dialer {
	baseDialer := &net.Dialer{
		Timeout:   slackDialTimeout,
		KeepAlive: slackKeepAlive,
	}

	dialer := *websocket.DefaultDialer
	dialer.HandshakeTimeout = slackDialTimeout
	dialer.NetDialContext = baseDialer.DialContext
	dialer.TLSClientConfig = &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: skipTLSVerify, //nolint:gosec // Explicitly configured via SkipTLSVerify.
		NextProtos:         []string{"http/1.1"},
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
	logger     *logrus.Entry
	redactLogs *atomic.Int32
}

func (l slackLogAdapter) Output(_ int, s string) error {
	if !entryEnabled(l.logger, logrus.TraceLevel) {
		return nil
	}

	trimmed := strings.TrimRight(s, "\r\n")
	if redactLevelFromAtomic(l.redactLogs) >= redactLevelAll {
		l.logger.Tracef("slack SDK: %s", redactPayloadBytes(len(trimmed)))

		return nil
	}

	l.logger.Trace(trimmed)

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
