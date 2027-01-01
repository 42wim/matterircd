package bridge

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/42wim/matterircd/config"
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

// ResolveClientLogLevels resolves the effective base and API call log levels
// for an upstream bridge client and logs when non-default levels are enabled.
func ResolveClientLogLevels(log *logrus.Entry, clientName string, rc *config.RuntimeConfig, sc *config.SharedConfig) (string, string) {
	clientLevel := "info"
	apiExplicit := ""

	if sc != nil {
		if trimmed := strings.TrimSpace(sc.ClientLogLevel); trimmed != "" {
			if log != nil {
				log.Infof("enabling %s logging: level: %s", clientName, trimmed)
			}

			clientLevel = strings.ToLower(trimmed)
		}

		apiExplicit = sc.ClientAPILogLevel
	}

	apiLevel, logAPI := rc.ResolveClientAPILogLevel(apiExplicit)
	if logAPI && log != nil {
		log.Infof("enabling %s API logging: level: %s", clientName, apiLevel)
	}

	if rc != nil && rc.RedactMessageLogs && log != nil {
		clientVerbose := config.IsVerboseClientLogLevel(clientLevel)
		apiSensitive := config.IsSensitiveClientAPILogLevel(apiLevel)

		switch {
		case clientVerbose && apiSensitive:
			log.Warnf("RedactMessageLogs is enabled, but %s ClientLogLevel=%s and ClientAPILogLevel=%s — upstream client/SDK and API request logs are not redacted and may contain sensitive content", clientName, clientLevel, apiLevel)
		case clientVerbose:
			log.Warnf("RedactMessageLogs is enabled, but %s ClientLogLevel=%s — upstream client/SDK debug/trace logs are not redacted and may contain sensitive content", clientName, clientLevel)
		case apiSensitive:
			log.Warnf("RedactMessageLogs is enabled, but %s ClientAPILogLevel=%s — upstream API request logs are not redacted and may contain sensitive content", clientName, apiLevel)
		}
	}

	return clientLevel, apiLevel
}

// ApplyClientLogLevels resolves and applies base and API call log levels to c.
func ApplyClientLogLevels(log *logrus.Entry, clientName string, c LogLevelSetter, rc *config.RuntimeConfig, sc *config.SharedConfig) {
	if c == nil {
		return
	}

	clientLevel, apiLevel := ResolveClientLogLevels(log, clientName, rc, sc)
	c.SetLogLevel(clientLevel)
	c.SetLogAPICalls(apiLevel)
}
