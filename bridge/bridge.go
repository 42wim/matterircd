package bridge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/42wim/matterircd/config"
	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/sirupsen/logrus"
)

// ErrAuthExpired indicates that a bridge's authentication session has expired
// or been revoked and cannot be recovered without re-authenticating.
var ErrAuthExpired = errors.New("authentication expired")

type authExpiredError struct {
	err error
}

func (e authExpiredError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}

	return ErrAuthExpired.Error()
}

func (e authExpiredError) Unwrap() []error {
	if e.err == nil {
		return []error{ErrAuthExpired}
	}

	return []error{ErrAuthExpired, e.err}
}

// WrapAuthExpired tags err with ErrAuthExpired while preserving its message
// and unwrap chain.
func WrapAuthExpired(err error) error {
	if errors.Is(err, ErrAuthExpired) {
		return err
	}

	return authExpiredError{err: err}
}

// ErrRoutineReconnect indicates an expected server- or TTL-initiated socket
// recycle rather than an unexpected network or server failure.
var ErrRoutineReconnect = errors.New("routine connection recycle")

type routineReconnectError struct {
	err error
}

func (e routineReconnectError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}

	return ErrRoutineReconnect.Error()
}

func (e routineReconnectError) Unwrap() []error {
	if e.err == nil {
		return []error{ErrRoutineReconnect}
	}

	return []error{ErrRoutineReconnect, e.err}
}

// WrapRoutineReconnect tags err with ErrRoutineReconnect while preserving its
// message and unwrap chain.
func WrapRoutineReconnect(err error) error {
	if errors.Is(err, ErrRoutineReconnect) {
		return err
	}

	return routineReconnectError{err: err}
}

type Bridger interface { //nolint:interfacebloat
	Invite(ctx context.Context, channelID, username string) error
	Join(ctx context.Context, channelName string) (string, string, error)
	List(ctx context.Context) (map[string]string, error)
	Part(ctx context.Context, channel string) error
	SetTopic(ctx context.Context, channelID, text string) error
	Topic(ctx context.Context, channelID string) string
	Kick(ctx context.Context, channelID, username string) error
	Nick(ctx context.Context, name string) error

	UpdateChannels(ctx context.Context) error
	Logout(ctx context.Context) error
	Connected() bool

	MsgUser(ctx context.Context, userID, text string) (string, error)
	MsgUserThread(ctx context.Context, userID, parentID, text string) (string, error)
	MsgChannel(ctx context.Context, channelID, text string) (string, error)
	MsgChannelThread(ctx context.Context, channelID, parentID, text string) (string, error)

	AddReaction(ctx context.Context, msgID, emoji string) error
	RemoveReaction(ctx context.Context, msgID, emoji string) error

	HasCustomStatus(userID string) bool
	IsOnline(status string) bool
	StatusUser(ctx context.Context, userID string) (string, error)
	StatusUsers(ctx context.Context) (map[string]string, error)
	SetStatus(ctx context.Context, status string) error

	Protocol() string

	CreateChannel(ctx context.Context, channelName string, channelType string) (*ChannelInfo, error)
	GetChannels() []*ChannelInfo
	GetChannel(ctx context.Context, channelID string) (*ChannelInfo, error)
	GetChannelCount() int
	GetChannelName(ctx context.Context, channelID string) string
	GetLastViewedAt(ctx context.Context, channelID string) int64
	UpdateLastViewed(ctx context.Context, channelID string)
	UpdateLastViewedUser(ctx context.Context, userID string) error
	GetChannelID(ctx context.Context, name, teamID string) string

	GetChannelUsers(ctx context.Context, channelID string) ([]*UserInfo, error)
	GetUsers() []*UserInfo
	GetUser(ctx context.Context, userID string) *UserInfo
	GetUserChannels(ctx context.Context, userID string) ([]string, error)
	GetUserCount() int
	GetMe() *UserInfo
	GetUserByUsername(ctx context.Context, username string) *UserInfo
	SearchUsers(ctx context.Context, query string) ([]*UserInfo, error)

	GetDMChannelID(ctx context.Context, userID string) string
	GetDMChannelName(userID1 string, userID2 string) string
	GetDMUser(ctx context.Context, channelName string) *UserInfo
	GetDMUserIDs(channelName string) (string, string, bool)
	GetDMOtherUserID(channelName, myUserID string) (string, bool)
	IsDMChannelName(channelName string) bool

	GetTeamName(ctx context.Context, teamID string) string

	GetPostsSince(ctx context.Context, channelID string, since int64) []*Event
	GetPosts(ctx context.Context, channelID string, limit int) []*Event
	GetPostChannelID(ctx context.Context, postID string) string
	GetPostSizeLimit() int
	GetPostThread(ctx context.Context, postID string) []*Event
	GetReplayEvents(ctx context.Context, channelID string, since int64) []*Event
	SearchPosts(ctx context.Context, search string) []*Event

	ModifyPost(ctx context.Context, msgID, text string) error
	GetFilesInfo(ctx context.Context, fileIDs []string) []*File

	GetLastSentMsgs() []string

	Config() any
	BridgeConfig() *config.BridgeConfig
	FormatterConfig() *config.FormatterConfig

	IsChannelMember(channelID string) bool

	Ping(ctx context.Context, proto ...string) error

	NormalizePostID(msgID string) string
	SendTyping(ctx context.Context, channelName string)
}

type ChannelInfo struct {
	Name        string
	ID          string
	TeamID      string
	DM          bool
	Private     bool
	DisplayName string
	LastPostAt  int64
	DeleteAt    int64
}

type UserInfo struct {
	Nick        string   // From NICK command
	User        string   // Canonical bridge user ID (or from USER command pre-login)
	Ident       string   // Optional IRC wire user/ident override (defaults to User)
	Real        string   // From USER command
	Pass        []string // From PASS command
	Host        string
	Roles       string
	DisplayName string
	Ghost       bool
	Me          bool
	Username    string
	TeamID      string
	FirstName   string
	LastName    string
	Email       string
	Phone       string
	Directory   string
	Position    string
	Photo       string
	MentionKeys []string
}

// UserDetails holds on-demand WHOIS metadata resolved only when queried.
type UserDetails struct {
	Email     string
	Phone     string
	Directory string
	Position  string
	Photo     string
	Secure    bool
	IsBot     bool
}

// UserDetailer is optionally implemented by bridges providing extra WHOIS details
// that are only needed when queried, avoiding per-user allocations during sync.
type UserDetailer interface {
	UserDetails(ctx context.Context, userID string) UserDetails
}

// ChannelRolePrefixer is optionally implemented by bridges reporting per-channel
// IRC membership prefixes ("@", "+") for NAMES replies.
type ChannelRolePrefixer interface {
	ChannelUserPrefix(channelID, userID string) string
}

// AsyncUserLoader is optionally implemented by bridges that prefetch the full
// workspace/team user directory asynchronously after login. When UsersReady
// returns false, mm-go-irckit defers joining the IRC client to &users until the
// bridge emits a UsersLoadedEvent.
type AsyncUserLoader interface {
	UsersReady() bool
}

// ChannelUserIDsGetter is optionally implemented by bridges that can return
// member user IDs for a channel without allocating bridge.UserInfo structs
// for users already known to the IRC server.
type ChannelUserIDsGetter interface {
	GetChannelUserIDs(ctx context.Context, channelID string) ([]string, error)
}

// UserIDsGetter is optionally implemented by bridges that can return cached
// user IDs without allocating bridge.UserInfo structs for users already
// known to the IRC server.
type UserIDsGetter interface {
	GetUserIDs() []string
}

// QuotedPost holds the raw text and author metadata of a post being quoted in a reply.
type QuotedPost struct {
	ID       string
	ParentID string
	Text     string
	Author   *UserInfo
}

// PostGetter is optionally implemented by bridges that can retrieve a single post's
// raw content and author for quote-in-reply formatting. channelID is the channel or
// DM conversation ID where the quote was invoked (may be empty if unknown).
type PostGetter interface {
	GetPost(ctx context.Context, channelID, postID string) (*QuotedPost, error)
}

// PostIDResolver is optionally implemented by bridges that can normalize or expand
// shorthand, prefix, or bridge-specific post references (such as IDs missing a
// leading sigil or cached prefixes) scoped to a channel or DM.
type PostIDResolver interface {
	ResolvePostID(channelID, rawID string) string
}

// QuoteSender is optionally implemented by bridges that support native wire-level
// quoted replies instead of Markdown blockquotes. When threaded is true, threadID
// optionally specifies a target thread different from quotedPostID. It returns the
// created message ID and the thread parent ID (empty when posted unthreaded).
type QuoteSender interface {
	MsgChannelQuote(ctx context.Context, channelID, threadID, quotedPostID string, threaded bool, text string) (string, string, error)
	MsgUserQuote(ctx context.Context, userID, threadID, quotedPostID string, threaded bool, text string) (string, string, error)
}

type Credentials struct {
	Login    string
	Team     string
	Pass     string
	Server   string
	Token    string
	MFAToken string
}

type BannerChangeEvent struct {
	Text string
}

type Event struct {
	Type string
	Data any
}

type ChannelAddEvent struct {
	Adder     *UserInfo
	Added     []*UserInfo
	ChannelID string
	Text      string
	CreateAt  int64
}

type ChannelInviteEvent struct {
	Inviter   *UserInfo
	ChannelID string
	Name      string
	Alias     string
	Reason    string
	Direct    bool
}

type ChannelRemoveEvent struct {
	Remover   *UserInfo
	Removed   []*UserInfo
	ChannelID string
	Text      string
	CreateAt  int64
}

type ChannelCreateEvent struct {
	ChannelID string
	// Name is the IRC channel name as of the event, for bridges whose rooms can change
	// between event and handling (a restored room that is a DM again by then). Empty
	// means the current name is looked up.
	Name string
}

type ChannelDeleteEvent struct {
	ChannelID string
}

type ChannelMessageEvent struct {
	Text        string
	ChannelID   string
	Sender      *UserInfo
	MessageType string
	ChannelType string
	Files       []*File
	MessageID   string
	Event       string
	ParentID    string
	CreateAt    int64
}

type ChannelTopicEvent struct {
	Text      string
	ChannelID string
	UserID    string
}

type ChannelUpdateEvent struct {
	ChannelID   string
	Name        string
	DisplayName string
}

type DirectMessageEvent struct {
	Text      string
	ChannelID string
	Receiver  *UserInfo
	Sender    *UserInfo
	Files     []*File
	MessageID string
	Event     string
	ParentID  string
	CreateAt  int64
}

type FileEvent struct {
	Receiver    *UserInfo
	Sender      *UserInfo
	ChannelID   string
	ChannelType string
	Files       []*File
	MessageID   string
	ParentID    string
	CreateAt    int64
}

type ReactionAddEvent struct {
	Receiver    *UserInfo
	Sender      *UserInfo
	ChannelID   string
	MessageID   string
	Reaction    string
	ChannelType string
	ParentUser  *UserInfo
	Message     string
	ParentID    string
}

type ReactionRemoveEvent ReactionAddEvent

type UserUpdateEvent struct {
	User *UserInfo
}

type UsersLoadedEvent struct{}

// PartialUserLoader is optionally implemented by bridges whose cached user list
// may be a subset of the server's full user directory (for example, when a
// server is too large to prefetch in full or only room members are loaded).
type PartialUserLoader interface {
	UsersPartial() (partial bool, serverTotal int)
}

type StatusChangeEvent struct {
	UserID string
	Status string
}

type TypingEvent struct {
	ChannelID   string
	ChannelType string
	Receiver    *UserInfo
	Sender      *UserInfo
	ParentID    string
}

type LogoutEvent struct{}

type ReconnectEvent struct{}

type File struct {
	Name     string
	Size     int64
	URL      string
	MimeType string
	Width    int
	Height   int
}

type Message struct {
	Text      string    `json:"text"`
	Channel   string    `json:"channel"`
	Username  string    `json:"username"`
	UserID    string    `json:"userid"` // userid on the bridge
	Account   string    `json:"account"`
	Event     string    `json:"event"`
	Protocol  string    `json:"protocol"`
	ParentID  string    `json:"parent_id"`
	Timestamp time.Time `json:"timestamp"`
	ID        string    `json:"id"`
	Extra     map[string][]any
}

// SharedConfigurer is implemented by bridges that expose config.SharedConfig.
type SharedConfigurer interface {
	SharedConfig() *config.SharedConfig
}

// ActivityRefresher is optionally implemented by bridges that support a
// non-manual anti-idle heartbeat (refreshing server activity without overriding
// manually set away/dnd/offline states or marking channels read).
// Bridges that do not implement this fall back to SetStatus(ctx, "online").
type ActivityRefresher interface {
	RefreshActivity(ctx context.Context) error
}

// ConnectPresenceSetter is optionally implemented by bridges whose transport
// does not automatically mark the user online on connect/reconnect (e.g.
// Matrix, which polls /sync with set_presence=offline and uses "unavailable"
// as an automatic idle state). When implemented, mm-go-irckit calls
// SetStatus(ctx, "online") on connect and reconnect if the IRC user is not
// locally away and the remote status is "offline" (or "away" when
// SyncAwayStatus is disabled), and lets anti-idle recover from remote "away"
// when SyncAwayStatus is disabled.
type ConnectPresenceSetter interface {
	SetOnlineOnConnect() bool
}

// LogLevelSetter is implemented by upstream chat clients that allow updating
// their base and API call log levels dynamically.
type LogLevelSetter interface {
	SetLogLevel(level string)
	SetLogAPICalls(level string)
}

// RedactLogSetter is optionally implemented by upstream chat clients that
// support tiered sensitive log redaction ("off", "content", "users", "all").
type RedactLogSetter interface {
	SetRedactMessageLogs(level string)
}

// LogExcludedChannelChecker is optionally implemented by bridges to check
// whether a channel ID maps to a channel listed in LogExcludeChannels using
// in-memory caches only (without network I/O), so unjoined channels still
// suppress trace/debug log output.
type LogExcludedChannelChecker interface {
	IsLogExcludedChannelID(channelID string) bool
}

// APIStats captures cumulative outbound REST/RPC API call statistics for a
// bridge, excluding long-lived streaming and long-poll endpoints.
type APIStats struct {
	Calls      int64
	Errors     int64
	RateLimits int64
	TotalMs    int64
}

// APIStatsProvider is optionally implemented by bridges that track cumulative
// outbound REST/RPC API call statistics.
type APIStatsProvider interface {
	GetAPIStats() APIStats
}

// NewLogger creates a formatted logrus.Entry for prefix (e.g. "bridge/signal")
// with PrefixPadding calculated from len(prefix)+1 so logrus-prefixed-formatter
// emits exactly one space after "<prefix>:" without triggering its
// PrefixPadding == 0 format-string mismatch.
func NewLogger(prefix string) *logrus.Entry {
	l := logrus.New()
	l.SetFormatter(&prefixed.TextFormatter{
		PrefixPadding: len(prefix) + 1,
		DisableColors: false,
		FullTimestamp: true,
	})

	return l.WithFields(logrus.Fields{"prefix": prefix})
}

// ClientLogState tracks the last applied client and API log levels (and
// RedactMessageLogs level/warning state) for a bridge session so live config
// reloads only log and re-apply settings that actually changed.
type ClientLogState struct {
	mu                sync.Mutex
	initialized       bool
	redactInitialized bool
	clientLevel       string
	apiLevel          string
	redactLevel       config.RedactLogLevel
	lastRedactWarn    string
}

type resolvedClientLogLevels struct {
	clientLevel    string
	clientLabel    string
	explicitClient bool
	apiLevel       string
	logAPI         bool
	redactLevel    config.RedactLogLevel
	redactWarn     string
}

func computeClientLogLevels(clientName string, rc *config.RuntimeConfig, sc *config.SharedConfig) resolvedClientLogLevels {
	res := resolvedClientLogLevels{
		clientLevel: "info",
		redactLevel: config.RedactLogOff,
	}

	apiExplicit := ""

	if sc != nil {
		if trimmed := strings.TrimSpace(sc.ClientLogLevel); trimmed != "" {
			res.clientLabel = trimmed
			res.clientLevel = strings.ToLower(trimmed)
			res.explicitClient = true
		}

		apiExplicit = sc.ClientAPILogLevel
	}

	res.apiLevel, res.logAPI = rc.ResolveClientAPILogLevel(apiExplicit)

	redactLevel := rc.EffectiveRedactMessageLogs()
	res.redactLevel = redactLevel

	if redactLevel.Enabled() && redactLevel < config.RedactLogAll {
		res.redactWarn = formatRedactClientLogWarning(clientName, redactLevel, res.clientLevel, res.apiLevel)
	}

	return res
}

func formatRedactClientLogWarning(clientName string, redactLevel config.RedactLogLevel, clientLevel, apiLevel string) string {
	clientVerbose := config.IsVerboseClientLogLevel(clientLevel)
	apiSensitive := config.IsSensitiveClientAPILogLevel(apiLevel)

	switch {
	case clientVerbose && apiSensitive:
		return fmt.Sprintf("RedactMessageLogs=%s is enabled, but %s ClientLogLevel=%s and ClientAPILogLevel=%s — verbose client/SDK debug/trace logs and upstream API metadata are only fully redacted at RedactMessageLogs=all", redactLevel, clientName, clientLevel, apiLevel)
	case clientVerbose:
		return fmt.Sprintf("RedactMessageLogs=%s is enabled, but %s ClientLogLevel=%s — verbose client/SDK debug/trace logs are only fully redacted at RedactMessageLogs=all", redactLevel, clientName, clientLevel)
	case apiSensitive:
		return fmt.Sprintf("RedactMessageLogs=%s is enabled, but %s ClientAPILogLevel=%s — upstream API request logs may still include user/channel metadata below RedactMessageLogs=all", redactLevel, clientName, apiLevel)
	default:
		return ""
	}
}

type clientLogDelta struct {
	wasInitialized bool
	clientChanged  bool
	apiChanged     bool
	redactChanged  bool
	redactWarn     string
}

func (d clientLogDelta) shouldLogClient(res resolvedClientLogLevels) bool {
	if d.wasInitialized {
		return d.clientChanged
	}

	return res.explicitClient
}

func (d clientLogDelta) shouldLogAPI(res resolvedClientLogLevels) bool {
	if d.wasInitialized {
		return d.apiChanged
	}

	return res.logAPI
}

func logClientLogLevels(log *logrus.Entry, clientName string, res resolvedClientLogLevels, delta clientLogDelta) {
	if log == nil {
		return
	}

	if delta.shouldLogClient(res) {
		label := res.clientLevel
		if res.explicitClient {
			label = res.clientLabel
		}

		log.Infof("enabling %s logging: level: %s", clientName, label)
	}

	if delta.shouldLogAPI(res) {
		log.Infof("enabling %s API logging: level: %s", clientName, res.apiLevel)
	}

	if delta.redactWarn != "" {
		log.Warn(delta.redactWarn)
	}
}

func (s *ClientLogState) transitionLocked(res resolvedClientLogLevels, trackRedact bool) clientLogDelta {
	redactWarn := ""
	if res.redactWarn != "" && res.redactWarn != s.lastRedactWarn {
		redactWarn = res.redactWarn
	}

	delta := clientLogDelta{
		wasInitialized: s.initialized,
		clientChanged:  !s.initialized || s.clientLevel != res.clientLevel,
		apiChanged:     !s.initialized || s.apiLevel != res.apiLevel,
		redactChanged:  !s.redactInitialized || s.redactLevel != res.redactLevel,
		redactWarn:     redactWarn,
	}

	s.initialized = true
	s.clientLevel = res.clientLevel
	s.apiLevel = res.apiLevel
	s.lastRedactWarn = res.redactWarn

	if trackRedact {
		s.redactInitialized = true
		s.redactLevel = res.redactLevel
	}

	return delta
}

func (s *ClientLogState) applyLocked(c LogLevelSetter, res resolvedClientLogLevels) clientLogDelta {
	s.mu.Lock()
	defer s.mu.Unlock()

	prevRedact := s.redactLevel
	wasRedactInit := s.redactInitialized
	delta := s.transitionLocked(res, true)

	rs, hasRedact := c.(RedactLogSetter)
	tightening := !wasRedactInit || res.redactLevel > prevRedact

	// Tighten redaction before raising verbosity so active client goroutines
	// cannot emit unredacted debug/trace frames during a combined reload.
	if hasRedact && tightening && delta.redactChanged {
		rs.SetRedactMessageLogs(res.redactLevel.String())
	}

	if !delta.wasInitialized || delta.clientChanged {
		c.SetLogLevel(res.clientLevel)
	}

	if !delta.wasInitialized || delta.apiChanged {
		c.SetLogAPICalls(res.apiLevel)
	}

	// Lower verbosity before loosening redaction for the inverse reload.
	if hasRedact && !tightening && delta.redactChanged {
		rs.SetRedactMessageLogs(res.redactLevel.String())
	}

	return delta
}

func (s *ClientLogState) resolve(log *logrus.Entry, clientName string, rc *config.RuntimeConfig, sc *config.SharedConfig, trackRedact bool) (string, string, string) {
	res := computeClientLogLevels(clientName, rc, sc)

	if s == nil {
		logClientLogLevels(log, clientName, res, clientLogDelta{clientChanged: true, apiChanged: true, redactChanged: true, redactWarn: res.redactWarn})

		return res.clientLevel, res.apiLevel, res.redactLevel.String()
	}

	s.mu.Lock()
	delta := s.transitionLocked(res, trackRedact)
	s.mu.Unlock()

	logClientLogLevels(log, clientName, res, delta)

	return res.clientLevel, res.apiLevel, res.redactLevel.String()
}

// ResolveWithRedact resolves the effective base, API call, and message-log
// redaction levels and logs only when the effective levels or RedactMessageLogs
// warning have changed since the previous call on s. Callers constructing an
// upstream client with option constructors (e.g. WithRedactMessageLogs) should
// pass the returned redactLevel so ClientLogState stays synchronized with the
// client before subsequent Apply calls. A nil receiver always logs.
func (s *ClientLogState) ResolveWithRedact(log *logrus.Entry, clientName string, rc *config.RuntimeConfig, sc *config.SharedConfig) (string, string, string) {
	return s.resolve(log, clientName, rc, sc, true)
}

// Resolve resolves the effective base and API call log levels and logs only
// when the effective levels or RedactMessageLogs warning have changed since the
// previous call on s. Because Resolve does not return the redaction tier, it
// leaves redaction state untracked so a subsequent Apply will still propagate
// SetRedactMessageLogs; callers constructing a client with WithRedactMessageLogs
// should prefer ResolveWithRedact. A nil receiver always logs (matching
// ResolveClientLogLevels).
func (s *ClientLogState) Resolve(log *logrus.Entry, clientName string, rc *config.RuntimeConfig, sc *config.SharedConfig) (string, string) {
	clientLevel, apiLevel, _ := s.resolve(log, clientName, rc, sc, false)

	return clientLevel, apiLevel
}

// Apply resolves and applies base, API call, and message-log redaction levels
// to c, skipping duplicate logs and redundant setter calls when effective
// settings are unchanged since the previous call on s.
func (s *ClientLogState) Apply(log *logrus.Entry, clientName string, c LogLevelSetter, rc *config.RuntimeConfig, sc *config.SharedConfig) {
	if c == nil {
		return
	}

	res := computeClientLogLevels(clientName, rc, sc)

	if s == nil {
		logClientLogLevels(log, clientName, res, clientLogDelta{clientChanged: true, apiChanged: true, redactChanged: true, redactWarn: res.redactWarn})

		rs, hasRedact := c.(RedactLogSetter)
		if hasRedact && res.redactLevel.Enabled() {
			rs.SetRedactMessageLogs(res.redactLevel.String())
		}

		c.SetLogLevel(res.clientLevel)
		c.SetLogAPICalls(res.apiLevel)

		if hasRedact && !res.redactLevel.Enabled() {
			rs.SetRedactMessageLogs(res.redactLevel.String())
		}

		return
	}

	delta := s.applyLocked(c, res)

	logClientLogLevels(log, clientName, res, delta)
}

// ResolveClientLogLevels resolves the effective base and API call log levels
// for an upstream bridge client and logs when non-default levels are enabled.
func ResolveClientLogLevels(log *logrus.Entry, clientName string, rc *config.RuntimeConfig, sc *config.SharedConfig) (string, string) {
	return (*ClientLogState)(nil).Resolve(log, clientName, rc, sc)
}

// ApplyClientLogLevels resolves and applies base, API call, and message-log
// redaction levels to c.
func ApplyClientLogLevels(log *logrus.Entry, clientName string, c LogLevelSetter, rc *config.RuntimeConfig, sc *config.SharedConfig) {
	(*ClientLogState)(nil).Apply(log, clientName, c, rc, sc)
}

// RegisterAndReconcileReloadHook registers fn as a live config reload hook on
// cfg and immediately reconciles cfg.Current(). Both the hook callback and the
// immediate reconciliation acquire a shared mutex and load cfg.Current() inside
// the lock so an in-flight startup reconciliation can never overwrite a
// concurrent cfg.Reload() with a stale RuntimeConfig snapshot.
func RegisterAndReconcileReloadHook(cfg *config.Config, fn func(*config.RuntimeConfig)) func() {
	if cfg == nil || fn == nil {
		return func() {}
	}

	var mu sync.Mutex

	reconcile := func(_ *config.RuntimeConfig) {
		mu.Lock()
		defer mu.Unlock()

		if cur := cfg.Current(); cur != nil {
			fn(cur)
		}
	}

	unregister := cfg.RegisterReloadHook(reconcile)
	reconcile(nil)

	return unregister
}
