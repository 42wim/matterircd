package config

import (
	"errors"
	"fmt"
	"math"
	neturl "net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/42wim/matterircd/utils"
	"github.com/fsnotify/fsnotify"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

var (
	logger   atomic.Pointer[logrus.Entry]
	LogLevel string

	UserAgent string
)

func getLogger() *logrus.Entry {
	return logger.Load()
}

type MediaConfig struct {
	Enabled         bool
	Bind            string
	BaseURL         string
	Dir             string
	TTL             time.Duration
	MaxSize         int64
	MaxCacheEntries int
	MaxCacheBytes   int64
	TLS             bool
	TLSCert         string
	TLSKey          string
}

const (
	DefaultMediaBind            = "127.0.0.1:8080"
	DefaultMediaTTL             = 24 * time.Hour
	DefaultMediaMaxSize         = 50 * 1024 * 1024
	DefaultMediaMaxCacheEntries = 512
	DefaultMediaMaxCacheBytes   = 100 * 1024 * 1024
)

type AIConfig struct {
	Enabled            bool
	Provider           string            // "gemini" (default), "copilot", or "openai"
	Token              string            // Default token for configured Provider
	ClaudeToken        string            // API key for Anthropic Claude
	CopilotToken       string            // GitHub token for Copilot
	DeepSeekToken      string            // API key for DeepSeek
	GeminiToken        string            // API key for Google AI Studio
	HetznerToken       string            // API key for Hetzner
	MuseToken          string            // API key for Meta Muse
	OpenAIToken        string            // API key for OpenAI
	OpenRouterToken    string            // API key for OpenRouter
	XAIToken           string            // API key for xAI (Grok)
	URL                string            // Fallback base URL for configured Provider
	URLs               map[string]string // Provider-specific base URLs
	ServiceAccountFile string            // Gemini / Vertex AI
	Project            string
	Location           string
	Model              string            // Fallback model if not specified in Models map
	Models             map[string]string // Provider-specific models, e.g. { "gemini": "gemini-4-hydrogen", "copilot": "gpt-6-luna" }
	Prompt             string
	DefaultPostLimit   int
	MaxPostLimit       int
}

type Config struct {
	current atomic.Pointer[RuntimeConfig]

	v         *viper.Viper
	cfgFile   string
	reloadMu  sync.Mutex
	reloadGen atomic.Uint64

	// Protected by reloadMu (only accessed from publishRuntimeConfig).
	lastConfigWarnings map[string]struct{}
	lastRedactLevel    RedactLogLevel
	lastRedactInvalid  string
	lastRedactAffected string

	hookRunMu       sync.Mutex
	lastNotifiedGen uint64

	reloadHooks    []reloadHook
	nextReloadHook uint64
	hooksMu        sync.RWMutex

	watchStop chan struct{}
	watchDone chan struct{}
	closeOnce sync.Once
}

type reloadHook struct {
	id      uint64
	fn      func(rc *RuntimeConfig)
	removed *atomic.Bool
}

// RuntimeConfig is immutable.
//
// A new RuntimeConfig is constructed whenever the configuration is
// reloaded and atomically published. Callers must never modify it.
type RuntimeConfig struct {
	GlobalConfig

	AI    AIConfig
	Media MediaConfig

	Mattermost MattermostConfig
	Slack      SlackConfig
	Mastodon   MastodonConfig
	Matrix     MatrixConfig
	MSTeams    MSTeamsConfig
	GoogleChat GoogleChatConfig
	RocketChat RocketChatConfig
	Signal     SignalConfig
	WhatsApp   WhatsAppConfig

	hasCommonLastViewedSaveFile bool
}

type GlobalConfig struct {
	Bind string

	Debug                    bool
	Trace                    bool
	RedactMessageLogs        bool
	RedactMessageLogsLevel   RedactLogLevel
	Gops                     bool
	Profiling                bool
	ProfilingBind            string
	ProfilingSummaryInterval time.Duration

	TLSBind string
	TLSDir  string
	TLSKey  string
	TLSCert string

	HandshakeTimeout int
	ClientTimeout    int

	PasteBufferTimeout int

	HardLineSplit bool
	MaxLineLength int

	EnableTyping      bool
	DisableSendTyping bool
	ServerTime        bool

	AwayCooldown       time.Duration
	SyncAwayStatus     bool
	ShortenThreadID    int
	HideThreadIDPrefix bool
	ThreadContextColor string
}

type BridgeConfig struct {
	Disable  bool
	Restrict []string

	JoinOnly    []string
	JoinExclude []string
	JoinInclude []string
	JoinDM      bool

	ShowJoinPart   bool
	ShowOnlyJoined bool
	PartFake       bool
	DisableAway    bool

	// Threading / context related
	PrefixContext      bool
	SuffixContext      bool
	ThreadContext      string
	ThreadContextColor string
	ShortenThreadID    int
	HideThreadIDPrefix bool
	ReplyPrefix        string
	ShowContextMulti   bool

	// IRC color codes (e.g. "\x0314"), empty when disabled
	ReplyContextColor string
	ReactionColor     string

	// Quote in reply settings
	QuoteThreaded bool
	QuoteAuthor   string

	DirectoryURL string

	LogExcludeUsers         []string
	logExcludeUsersSet      map[string]struct{}
	logExcludeUsersBuilt    bool
	LogExcludeChannels      []string
	logExcludeChannelsSet   map[string]struct{}
	logExcludeChannelsBuilt bool

	MessageFilter      []MessageFilterRule
	messageFilter      *compiledMessageFilter
	messageFilterBuilt bool
}

// NormalizeLogChannelKey normalizes a channel name or ID for LogExcludeChannels
// lookup by trimming whitespace, stripping leading '#'/'~', and lowercasing.
func NormalizeLogChannelKey(ch string) string {
	ch = strings.TrimSpace(ch)
	ch = strings.TrimLeft(ch, "#~")
	ch = strings.TrimSpace(ch)

	return strings.ToLower(ch)
}

// NormalizeLogUserKey normalizes a user identifier for LogExcludeUsers lookup
// by trimming whitespace and lowercasing.
func NormalizeLogUserKey(id string) string {
	return strings.ToLower(strings.TrimSpace(id))
}

func buildNormalizedLogSet(entries []string, normalize func(string) string) map[string]struct{} {
	if len(entries) == 0 {
		return nil
	}

	set := make(map[string]struct{}, len(entries))

	for _, entry := range entries {
		if norm := normalize(entry); norm != "" {
			set[norm] = struct{}{}
		}
	}

	if len(set) == 0 {
		return nil
	}

	return set
}

func hasNormalizedLogEntry(built bool, set map[string]struct{}, entries []string, normalize func(string) string) bool {
	if built {
		return len(set) > 0
	}

	for _, entry := range entries {
		if normalize(entry) != "" {
			return true
		}
	}

	return false
}

func matchesNormalizedLogEntry(built bool, set map[string]struct{}, entries, candidates []string, normalize func(string) string) bool {
	if built {
		if len(set) == 0 {
			return false
		}

		for _, id := range candidates {
			if norm := normalize(id); norm != "" {
				if _, ok := set[norm]; ok {
					return true
				}
			}
		}

		return false
	}

	if len(entries) == 0 {
		return false
	}

	for _, id := range candidates {
		norm := normalize(id)
		if norm == "" {
			continue
		}

		for _, entry := range entries {
			if entryNorm := normalize(entry); entryNorm != "" && norm == entryNorm {
				return true
			}
		}
	}

	return false
}

// HasLogExcludeChannels reports whether any channels are excluded from message debug/trace logging.
func (c *BridgeConfig) HasLogExcludeChannels() bool {
	return c != nil && hasNormalizedLogEntry(c.logExcludeChannelsBuilt, c.logExcludeChannelsSet, c.LogExcludeChannels, NormalizeLogChannelKey)
}

// IsLogExcludedChannel reports whether any non-empty channel name or ID matches
// LogExcludeChannels using case-insensitive exact matching (ignoring leading '#' or '~').
func (c *BridgeConfig) IsLogExcludedChannel(ids ...string) bool {
	return c != nil && matchesNormalizedLogEntry(c.logExcludeChannelsBuilt, c.logExcludeChannelsSet, c.LogExcludeChannels, ids, NormalizeLogChannelKey)
}

// HasLogExcludeUsers reports whether any users are excluded from debug/trace logging.
func (c *BridgeConfig) HasLogExcludeUsers() bool {
	return c != nil && hasNormalizedLogEntry(c.logExcludeUsersBuilt, c.logExcludeUsersSet, c.LogExcludeUsers, NormalizeLogUserKey)
}

// IsLogExcludedUser reports whether any non-empty identifier matches LogExcludeUsers
// using case-insensitive exact matching.
func (c *BridgeConfig) IsLogExcludedUser(ids ...string) bool {
	return c != nil && matchesNormalizedLogEntry(c.logExcludeUsersBuilt, c.logExcludeUsersSet, c.LogExcludeUsers, ids, NormalizeLogUserKey)
}

type FormatterConfig struct {
	DisableEmoji bool
	CustomEmoji  map[string]string

	DisableMarkdown           bool
	DisableMarkdownBlockQuote bool
	MarkdownBlockQuoteChar    string
	MarkdownInlineCode        string
	MarkdownLinkText          string
	MarkdownLinkURL           string

	SyntaxHighlighting     string
	DisableCodeBlockPrefix bool
	CodeBlockPrefix        string
	CodeBlockSeparator     string

	Unicode bool

	EnableIRCHexColors bool
	EnableFontColors   bool

	PreserveNewLines string
}

// SharedConfig holds the options that apply to the chat bridges.
type SharedConfig struct {
	CollapseScrollback bool

	ShowOwnReactions bool

	HideReactions bool

	DisableShowOwnModified bool

	ShowMentions            bool
	HighlightRepliedThreads string
	RepliedThreadsCacheSize int

	DisableDefaultMentions bool

	DisableAutoView  bool
	AntiIdle         bool
	AntiIdleInterval int
	ReplayStrategy   string
	EnableLazyJoin   bool
	LazyJoinExclude  []string
	ReplayExclude    []string

	JoinReplayDuration        time.Duration
	MaxReplayDuration         time.Duration
	LazyJoinDuration          time.Duration
	HeavySyncThreshold        time.Duration
	DisconnectNoticeGrace     time.Duration
	DefaultDMOfflineThreshold time.Duration

	HideBriefReconnects bool

	HideReplies      bool
	ShortenRepliesTo int

	MessageAttachmentShortFieldMaxLineLength int
	MessageAttachmentOmitFieldTitles         bool

	LastViewedSaveFile string
	lastViewedSet      bool
	PreferNickname     bool

	ClientLogLevel       string
	ClientAPILogLevel    string
	SkipTLSVerify        bool
	ForceSyncOnReconnect bool
}

type MattermostConfig struct {
	SharedConfig

	Bridge    BridgeConfig
	Formatter FormatterConfig

	DefaultServer string
	DefaultTeam   string

	Insecure            bool
	IgnoreServerVersion bool

	PrefixMainTeam bool

	// Deprecated: anti-idle is now handled across all bridges via SharedConfig.AntiIdle / AntiIdleInterval.
	ForceAntiIdle   bool
	AntiIdleChannel string
}

type SlackConfig struct {
	SharedConfig

	Bridge    BridgeConfig
	Formatter FormatterConfig

	DenyUsers        []string
	UseDisplayName   bool
	UseRealName      bool
	DefaultWorkspace string
}

type MatrixConfig struct {
	SharedConfig

	Bridge    BridgeConfig
	Formatter FormatterConfig

	DefaultServer string
	Insecure      bool

	// DefaultProvider is left out of channel names, e.g. "ubuntu.com".
	DefaultProvider string

	// ReplaceColonChar separates localpart and homeserver in the nick of remote
	// users instead of Matrix's ':', e.g. "/" gives hloeung/matrix.org. The
	// special value "[]" gives hloeung[matrix.org].
	ReplaceColonChar string

	// Encrypted rooms, needs a build with -tags goolm and cgo.
	EncryptionDir       string
	EncryptionPickleKey string
}

type MSTeamsConfig struct {
	SharedConfig

	Bridge    BridgeConfig
	Formatter FormatterConfig

	AccountType   string // "auto", "work", or "personal"
	TenantID      string
	ClientID      string
	TokenSaveFile string

	PrefixMainTeam bool
	PollFallback   bool
}

type GoogleChatConfig struct {
	SharedConfig

	Bridge    BridgeConfig
	Formatter FormatterConfig

	AccountType   string // "auto", "work", or "personal"
	AuthUser      int
	TokenSaveFile string

	PollFallback bool
}

type RocketChatConfig struct {
	SharedConfig

	Bridge    BridgeConfig
	Formatter FormatterConfig

	DefaultServer string
	Insecure      bool
	ShowTopic     bool
}

type SignalConfig struct {
	SharedConfig

	Bridge    BridgeConfig
	Formatter FormatterConfig

	StateSaveFile        string
	DefaultAccount       string
	DeviceName           string
	SendReadReceipts     bool
	HistoryMaxPerChannel int
}

type WhatsAppConfig struct {
	SharedConfig

	Bridge    BridgeConfig
	Formatter FormatterConfig

	StateSaveFile        string
	DefaultAccount       string
	DeviceName           string
	SendReadReceipts     bool
	HistoryMaxPerChannel int
}

type MastodonConfig struct {
	Bridge    BridgeConfig
	Formatter FormatterConfig

	DefaultServer         string
	SkipTLSVerify         bool
	DisconnectNoticeGrace time.Duration
	HideBriefReconnects   bool

	ClientID     string
	ClientSecret string
	AccessToken  string
}

func (c *Config) key(section, name string) string {
	if k := section + "." + name; c.v.IsSet(k) {
		return k
	}

	if k := sectionBridge + "." + name; c.v.IsSet(k) {
		return k
	}

	return sectionCommon + "." + name
}

func (c *Config) resolveInheritedKey(section, name string) (string, bool) {
	if k := section + "." + name; c.v.IsSet(k) {
		return k, true
	}

	if k := sectionBridge + "." + name; c.v.IsSet(k) {
		return k, true
	}

	if k := sectionCommon + "." + name; c.v.IsSet(k) {
		return k, true
	}

	return "", false
}

func (c *Config) populateLogExcludes(bc *BridgeConfig, section string) {
	users := append([]string(nil), c.v.GetStringSlice(c.key(section, "LogExcludeUsers"))...)
	bc.LogExcludeUsers = users
	bc.logExcludeUsersSet = buildNormalizedLogSet(users, NormalizeLogUserKey)
	bc.logExcludeUsersBuilt = true

	channels := append([]string(nil), c.v.GetStringSlice(c.key(section, "LogExcludeChannels"))...)
	bc.LogExcludeChannels = channels
	bc.logExcludeChannelsSet = buildNormalizedLogSet(channels, NormalizeLogChannelKey)
	bc.logExcludeChannelsBuilt = true
}

func (c *Config) populateColors(bc *BridgeConfig, section string) {
	bc.ThreadContextColor = "off"
	if key, ok := c.resolveInheritedKey(section, "ThreadContextColor"); ok {
		bc.ThreadContextColor = c.v.GetString(key)
	} else if c.v.IsSet("ThreadContextColor") {
		bc.ThreadContextColor = c.v.GetString("ThreadContextColor")
	}

	// Invalid colors are reported once by warnConfigOptions and disabled here.
	bc.ReplyContextColor, _ = parseIRCColor(c.v.GetString(c.key(section, "ReplyContextColor")))
	bc.ReactionColor, _ = parseIRCColor(c.v.GetString(c.key(section, "ReactionColor")))
}

func (c *Config) buildBridgeConfig(section string, msgFilterCache map[string]parsedMessageFilters) BridgeConfig {
	k := func(name string) string { return c.key(section, name) }

	shortenThreadID := 0
	if key, ok := c.resolveInheritedKey(section, keyShortenThreadID); ok {
		shortenThreadID = c.getInt(key)
	} else if c.v.IsSet(keyShortenThreadID) {
		shortenThreadID = c.getInt(keyShortenThreadID)
	}

	hideThreadIDPrefix := false
	if key, ok := c.resolveInheritedKey(section, "HideThreadIDPrefix"); ok {
		hideThreadIDPrefix = c.v.GetBool(key)
	} else if c.v.IsSet("HideThreadIDPrefix") {
		hideThreadIDPrefix = c.v.GetBool("HideThreadIDPrefix")
	}

	quoteThreaded := section != sectionGoogleChat
	if key, ok := c.resolveInheritedKey(section, "QuoteThreaded"); ok {
		quoteThreaded = c.v.GetBool(key)
	}

	bc := BridgeConfig{
		Disable: c.v.GetBool(k("Disable")),
		// Restrict is protocol-specific and intentionally not inherited from [bridge]/[common].
		Restrict: append([]string(nil), c.v.GetStringSlice(section+".Restrict")...),

		JoinOnly:    append([]string(nil), c.v.GetStringSlice(k("JoinOnly"))...),
		JoinExclude: append([]string(nil), c.v.GetStringSlice(k("JoinExclude"))...),
		JoinInclude: append([]string(nil), c.v.GetStringSlice(k("JoinInclude"))...),
		JoinDM:      c.v.GetBool(k("JoinDM")),

		ShowJoinPart:   c.v.GetBool(k("ShowJoinPart")),
		ShowOnlyJoined: c.v.GetBool(k("ShowOnlyJoined")),
		PartFake:       c.v.GetBool(k("PartFake")),
		DisableAway:    c.v.GetBool(k("DisableAway")),

		PrefixContext:      c.v.GetBool(k("PrefixContext")),
		SuffixContext:      c.v.GetBool(k("SuffixContext")),
		ShowContextMulti:   c.v.GetBool(k("ShowContextMulti")),
		ThreadContext:      c.v.GetString(k("ThreadContext")),
		ShortenThreadID:    shortenThreadID,
		HideThreadIDPrefix: hideThreadIDPrefix,
		ReplyPrefix:        c.v.GetString(k("ReplyPrefix")),

		QuoteThreaded: quoteThreaded,
		QuoteAuthor:   c.v.GetString(k("QuoteAuthor")),

		DirectoryURL: c.v.GetString(k("DirectoryURL")),
	}
	c.populateColors(&bc, section)
	c.populateLogExcludes(&bc, section)
	c.populateMessageFilters(&bc, section, msgFilterCache)

	return bc
}

const (
	// DefaultLastViewedSaveFile is the built-in BoltDB filename used when
	// LastViewedSaveFile is unset in configuration.
	DefaultLastViewedSaveFile = "matterircd-lastsaved.db"

	keyShortenThreadID = "ShortenThreadID"

	sectionBridge     = "bridge"
	sectionCommon     = "common"
	sectionAI         = "ai"
	sectionMedia      = "media"
	sectionMattermost = "mattermost"
	sectionSlack      = "slack"
	sectionMatrix     = "matrix"
	sectionMSTeams    = "msteams"
	sectionGoogleChat = "googlechat"
	sectionRocketChat = "rocketchat"
	sectionSignal     = "signal"
	sectionWhatsApp   = "whatsapp"
	sectionMastodon   = "mastodon"
)

func legacyClientLogLevelKey(section string) string {
	switch section {
	case sectionMattermost:
		return "mattermost.MatterclientLogLevel"
	case sectionSlack:
		return "slack.SlackclientLogLevel"
	case sectionMatrix:
		return "matrix.MatrixclientLogLevel"
	case sectionMSTeams:
		return "msteams.MsTeamsclientLogLevel"
	case sectionGoogleChat:
		return "googlechat.GooglechatclientLogLevel"
	case sectionRocketChat:
		return "rocketchat.RocketchatclientLogLevel"
	case sectionSignal:
		return "signal.SignalclientLogLevel"
	case sectionWhatsApp:
		return "whatsapp.WhatsappclientLogLevel"
	default:
		return ""
	}
}

func (c *Config) resolveAntiIdle(section string, disableAutoView bool) bool {
	if key, ok := c.resolveInheritedKey(section, "AntiIdle"); ok {
		return c.v.GetBool(key)
	}

	return section == sectionMattermost && (!disableAutoView || c.v.GetBool(section+".ForceAntiIdle"))
}

func (c *Config) resolveClientLogLevel(section string) string {
	if c.v.IsSet(section + ".ClientLogLevel") {
		if level := strings.TrimSpace(c.v.GetString(section + ".ClientLogLevel")); level != "" {
			return level
		}

		if legacyKey := legacyClientLogLevelKey(section); legacyKey != "" && c.v.IsSet(legacyKey) {
			return strings.TrimSpace(c.v.GetString(legacyKey))
		}

		return ""
	}

	if legacyKey := legacyClientLogLevelKey(section); legacyKey != "" && c.v.IsSet(legacyKey) {
		return strings.TrimSpace(c.v.GetString(legacyKey))
	}

	return strings.TrimSpace(c.v.GetString(c.key(section, "ClientLogLevel")))
}

func (c *Config) buildSharedConfig(section string) SharedConfig {
	k := func(name string) string { return c.key(section, name) }
	disableAutoView := c.v.GetBool(k("DisableAutoView"))
	lastViewed := strings.ReplaceAll(c.v.GetString(k("LastViewedSaveFile")), "{protocol}", section)

	return SharedConfig{
		CollapseScrollback: c.v.GetBool(k("CollapseScrollback")),

		ShowOwnReactions: c.v.GetBool(k("ShowOwnReactions")),

		HideReactions: c.v.GetBool(k("HideReactions")),

		DisableShowOwnModified: c.v.GetBool(k("DisableShowOwnModified")),

		ShowMentions:            c.v.GetBool(k("ShowMentions")),
		HighlightRepliedThreads: c.v.GetString(k("HighlightRepliedThreads")),
		RepliedThreadsCacheSize: c.getInt(k("RepliedThreadsCacheSize")),

		DisableDefaultMentions: c.v.GetBool(k("DisableDefaultMentions")),

		DisableAutoView:  disableAutoView,
		AntiIdle:         c.resolveAntiIdle(section, disableAutoView),
		AntiIdleInterval: c.getInt(k("AntiIdleInterval")),
		ReplayStrategy:   c.v.GetString(k("ReplayStrategy")),
		EnableLazyJoin:   c.v.GetBool(k("EnableLazyJoin")),
		LazyJoinExclude:  append([]string(nil), c.v.GetStringSlice(k("LazyJoinExclude"))...),
		ReplayExclude:    append([]string(nil), c.v.GetStringSlice(k("ReplayExclude"))...),

		JoinReplayDuration:        c.getDuration(k("JoinReplayDuration")),
		MaxReplayDuration:         c.getDuration(k("MaxReplayDuration")),
		LazyJoinDuration:          c.getDuration(k("LazyJoinDuration")),
		HeavySyncThreshold:        c.getDuration(k("HeavySyncThreshold")),
		DisconnectNoticeGrace:     c.getDuration(k("DisconnectNoticeGrace")),
		DefaultDMOfflineThreshold: c.getDuration(k("DefaultDMOfflineThreshold")),

		HideBriefReconnects: c.v.GetBool(k("HideBriefReconnects")),

		HideReplies:      c.v.GetBool(k("HideReplies")),
		ShortenRepliesTo: c.getInt(k("ShortenRepliesTo")),

		MessageAttachmentShortFieldMaxLineLength: c.getInt(k("MessageAttachmentShortFieldMaxLineLength")),
		MessageAttachmentOmitFieldTitles:         c.v.GetBool(k("MessageAttachmentOmitFieldTitles")),

		LastViewedSaveFile: expandHomePath(lastViewed),
		lastViewedSet:      c.v.IsSet(section + ".LastViewedSaveFile"),
		PreferNickname:     c.v.GetBool(k("PreferNickname")),

		ClientLogLevel:    c.resolveClientLogLevel(section),
		ClientAPILogLevel: c.v.GetString(k("ClientAPILogLevel")),
		// SkipTLSVerify is protocol-specific and intentionally not inherited from [bridge]/[common].
		SkipTLSVerify:        c.v.GetBool(section + ".SkipTLSVerify"),
		ForceSyncOnReconnect: c.v.GetBool(k("ForceSyncOnReconnect")),
	}
}

func (c *Config) buildFormatterConfig(section string) FormatterConfig {
	k := func(name string) string { return c.key(section, name) }

	return FormatterConfig{
		DisableEmoji: c.v.GetBool(k("DisableEmoji")),
		CustomEmoji:  parseCustomEmoji(c.v.GetStringSlice(k("CustomEmoji"))),

		DisableMarkdown:           c.v.GetBool(k("DisableMarkdown")),
		DisableMarkdownBlockQuote: c.v.GetBool(k("DisableMarkdownBlockQuote")),
		MarkdownBlockQuoteChar:    unquoteString(c.v.GetString(k("MarkdownBlockQuoteChar"))),
		MarkdownInlineCode:        unquoteString(c.v.GetString(k("MarkdownInlineCode"))),
		MarkdownLinkText:          unquoteString(c.v.GetString(k("MarkdownLinkText"))),
		MarkdownLinkURL:           unquoteString(c.v.GetString(k("MarkdownLinkURL"))),

		DisableCodeBlockPrefix: c.v.GetBool(k("DisableCodeBlockPrefix")),
		CodeBlockPrefix:        unquoteString(c.v.GetString(k("CodeBlockPrefix"))),
		CodeBlockSeparator:     unquoteString(c.v.GetString(k("CodeBlockSeparator"))),
		SyntaxHighlighting:     c.v.GetString(k("SyntaxHighlighting")),

		Unicode: c.v.GetBool(k("Unicode")),

		EnableIRCHexColors: c.v.GetBool(k("EnableIRCHexColors")),
		EnableFontColors:   c.v.GetBool(k("EnableFontColors")),

		PreserveNewLines: c.v.GetString(k("PreserveNewLines")),
	}
}

func (c *Config) collectConfigWarnings() []string {
	var warnings []string

	for _, key := range [...]string{keyShortenThreadID, "ThreadContextColor", "HideThreadIDPrefix"} {
		if c.v.IsSet(key) {
			warnings = append(warnings, fmt.Sprintf("top-level %s is deprecated and will be removed in a future release; move it under [%s] (or [%s])", key, sectionBridge, sectionCommon))
		}
	}

	for _, section := range [...]string{
		sectionMattermost, sectionSlack, sectionMatrix, sectionMSTeams,
		sectionGoogleChat, sectionRocketChat, sectionSignal, sectionWhatsApp,
	} {
		if legacyKey := legacyClientLogLevelKey(section); legacyKey != "" && c.v.IsSet(legacyKey) {
			warnings = append(warnings, fmt.Sprintf("%s is deprecated and will be removed in a future release; use %s.ClientLogLevel (or [%s]/[%s] ClientLogLevel) instead", legacyKey, section, sectionBridge, sectionCommon))
		}
	}

	for _, sharedSec := range [...]string{sectionBridge, sectionCommon} {
		for _, key := range [...]string{"Restrict", "SkipTLSVerify"} {
			if c.v.IsSet(sharedSec + "." + key) {
				warnings = append(warnings, fmt.Sprintf("%s.%s is protocol-specific and ignored under [%s]; set it per protocol section instead", sharedSec, key, sharedSec))
			}
		}
	}

	for _, section := range bridgeConfigSections {
		for _, name := range [...]string{"ReplyContextColor", "ReactionColor"} {
			key := section + "." + name
			if _, ok := parseIRCColor(c.v.GetString(key)); !ok {
				warnings = append(warnings, fmt.Sprintf("invalid color %s=%q, use \"\" / \"off\" or an IRC color number from 0 to %d", key, c.v.GetString(key), maxIRCColor))
			}
		}
	}

	if c.v.IsSet("MessageFilter") {
		warnings = append(warnings, fmt.Sprintf("top-level MessageFilter is ignored; move it under [%s] (or [%s]) or a specific protocol section", sectionBridge, sectionCommon))
	}

	return warnings
}

func (c *Config) warnConfigOptions() {
	l := getLogger()
	if l == nil {
		return
	}

	warnings := c.collectConfigWarnings()
	next := make(map[string]struct{}, len(warnings))

	for _, msg := range warnings {
		next[msg] = struct{}{}

		if _, seen := c.lastConfigWarnings[msg]; !seen {
			l.Warn(msg)
		}
	}

	c.lastConfigWarnings = next
}

// IsVerboseClientLogLevel reports whether level is debug or more verbose (debug/trace).
func IsVerboseClientLogLevel(level string) bool {
	lvl, err := logrus.ParseLevel(strings.TrimSpace(level))

	return err == nil && lvl >= logrus.DebugLevel
}

// IsSensitiveClientAPILogLevel reports whether an API call log level is warn or
// more verbose (warn/info/debug/trace), which can log sensitive request data
// such as search queries, reaction names, and filenames in upstream clients.
func IsSensitiveClientAPILogLevel(level string) bool {
	lvl, err := logrus.ParseLevel(strings.TrimSpace(level))

	return err == nil && lvl >= logrus.WarnLevel
}

func (c *Config) parseRedactMessageLogs() (RedactLogLevel, string, bool) {
	if !c.v.IsSet("RedactMessageLogs") {
		return RedactLogOff, "", true
	}

	raw := c.v.Get("RedactMessageLogs")
	switch v := raw.(type) {
	case nil:
		return RedactLogOff, "", true
	case string:
		lvl, ok := ParseRedactLogLevel(v)

		return lvl, v, ok
	case bool:
		if v {
			return RedactLogContent, "true", true
		}

		return RedactLogOff, "false", true
	default:
		return RedactLogAll, fmt.Sprint(v), false
	}
}

func collectVerboseRedactBridges(rc *RuntimeConfig) string {
	var affected []string

	for _, section := range [...]string{
		sectionMattermost, sectionSlack, sectionMatrix, sectionMSTeams,
		sectionGoogleChat, sectionRocketChat, sectionSignal, sectionWhatsApp,
	} {
		bc, sc := rc.protoConfigs(section)
		if (bc != nil && bc.Disable) || sc == nil {
			continue
		}

		clientLevel := strings.ToLower(strings.TrimSpace(sc.ClientLogLevel))
		apiLevel, _ := rc.ResolveClientAPILogLevel(sc.ClientAPILogLevel)

		clientVerbose := IsVerboseClientLogLevel(clientLevel)
		apiSensitive := IsSensitiveClientAPILogLevel(apiLevel)

		switch {
		case clientVerbose && apiSensitive:
			affected = append(affected, fmt.Sprintf("%s (ClientLogLevel=%s, ClientAPILogLevel=%s)", section, clientLevel, apiLevel))
		case clientVerbose:
			affected = append(affected, fmt.Sprintf("%s (ClientLogLevel=%s)", section, clientLevel))
		case apiSensitive:
			affected = append(affected, fmt.Sprintf("%s (ClientAPILogLevel=%s)", section, apiLevel))
		}
	}

	return strings.Join(affected, ", ")
}

func (c *Config) warnRedactClientLogLevels(rc *RuntimeConfig) {
	l := getLogger()

	_, rawRedact, valid := c.parseRedactMessageLogs()
	if !valid {
		if l != nil && rawRedact != c.lastRedactInvalid {
			l.Warnf("invalid RedactMessageLogs value %q: defaulting to %q", rawRedact, RedactLogAll)
		}

		c.lastRedactInvalid = rawRedact
	} else {
		c.lastRedactInvalid = ""
	}

	level := rc.EffectiveRedactMessageLogs()
	if !level.Enabled() {
		c.lastRedactLevel = RedactLogOff
		c.lastRedactAffected = ""

		return
	}

	if l == nil {
		return
	}

	prevLevel := c.lastRedactLevel
	if level != prevLevel {
		if level < RedactLogAll {
			l.Warnf("RedactMessageLogs=%s is enabled, covering IRC wire, core mm-go-irckit, bridge, media, and upstream matterbridge/*client logs at %q — third-party SDK adapters (slack-go, signalmeow, whatsmeow) require RedactMessageLogs=all", level, level)
		}

		c.lastRedactLevel = level
	}

	if level >= RedactLogAll {
		c.lastRedactAffected = ""

		return
	}

	affectedSummary := collectVerboseRedactBridges(rc)
	if affectedSummary != "" && (affectedSummary != c.lastRedactAffected || level != prevLevel) {
		l.Warnf("RedactMessageLogs=%s is enabled, but verbose upstream client/API logging is active for %s — verbose upstream API metadata and third-party SDK debug/trace logs (slack-go, signalmeow, whatsmeow) are only fully redacted at RedactMessageLogs=all", level, affectedSummary)
	}

	c.lastRedactAffected = affectedSummary
}

// EffectiveRedactMessageLogs returns the effective log redaction tier for rc,
// supporting both the tiered RedactMessageLogsLevel field and legacy
// RedactMessageLogs=true struct literals.
func (rc *RuntimeConfig) EffectiveRedactMessageLogs() RedactLogLevel {
	if rc == nil {
		return RedactLogOff
	}

	if rc.RedactMessageLogsLevel != RedactLogOff {
		return rc.RedactMessageLogsLevel
	}

	if rc.RedactMessageLogs {
		return RedactLogContent
	}

	return RedactLogOff
}

// RedactMessageLogsEnabled reports whether c currently has RedactMessageLogs enabled.
func (c *Config) RedactMessageLogsEnabled() bool {
	return c.RedactMessageLogsLevel().Enabled()
}

// RedactMessageLogsLevel returns the current RedactLogLevel for c.
func (c *Config) RedactMessageLogsLevel() RedactLogLevel {
	if c == nil {
		return RedactLogOff
	}

	return c.Current().EffectiveRedactMessageLogs()
}

// BridgeDisabled reports whether the given protocol is disabled.
func (rc *RuntimeConfig) BridgeDisabled(protocol string) bool {
	if rc == nil {
		return false
	}

	bc, _ := rc.protoConfigs(protocol)

	return bc != nil && bc.Disable
}

// EffectiveLastViewedSaveFile returns the effective BoltDB path for the given
// protocol, applying [bridge]/[common] inheritance, legacy fallback to
// [mattermost].LastViewedSaveFile when unset, and defaultFile as the final
// fallback.
func (rc *RuntimeConfig) EffectiveLastViewedSaveFile(protocol, defaultFile string) string {
	if defaultFile == "" {
		defaultFile = DefaultLastViewedSaveFile
	}

	if rc == nil {
		return defaultFile
	}

	_, sc := rc.protoConfigs(protocol)
	if sc == nil {
		return defaultFile
	}

	if sc.LastViewedSaveFile != "" {
		return sc.LastViewedSaveFile
	}

	if sc.lastViewedSet {
		return defaultFile
	}

	if !rc.hasCommonLastViewedSaveFile && rc.Mattermost.LastViewedSaveFile != "" {
		return rc.Mattermost.LastViewedSaveFile
	}

	return defaultFile
}

// ResolveClientAPILogLevel returns the effective client API call log level and
// whether non-default API logging was requested (explicitly via
// ClientAPILogLevel or implicitly via Profiling with Debug/Trace).
func (rc *RuntimeConfig) ResolveClientAPILogLevel(explicit string) (string, bool) {
	explicit = strings.TrimSpace(explicit)
	if explicit != "" {
		return strings.ToLower(explicit), true
	}

	if rc != nil && rc.Profiling {
		if rc.Trace {
			return "trace", true
		}

		if rc.Debug {
			return "warn", true
		}
	}

	return "error", false
}

func (rc *RuntimeConfig) protoConfigs(protocol string) (*BridgeConfig, *SharedConfig) {
	switch protocol {
	case sectionMattermost:
		return &rc.Mattermost.Bridge, &rc.Mattermost.SharedConfig
	case sectionSlack:
		return &rc.Slack.Bridge, &rc.Slack.SharedConfig
	case sectionMatrix:
		return &rc.Matrix.Bridge, &rc.Matrix.SharedConfig
	case sectionMSTeams:
		return &rc.MSTeams.Bridge, &rc.MSTeams.SharedConfig
	case sectionGoogleChat:
		return &rc.GoogleChat.Bridge, &rc.GoogleChat.SharedConfig
	case sectionRocketChat:
		return &rc.RocketChat.Bridge, &rc.RocketChat.SharedConfig
	case sectionSignal:
		return &rc.Signal.Bridge, &rc.Signal.SharedConfig
	case sectionWhatsApp:
		return &rc.WhatsApp.Bridge, &rc.WhatsApp.SharedConfig
	case sectionMastodon:
		return &rc.Mastodon.Bridge, nil
	default:
		return nil, nil
	}
}

func (c *Config) getFirstString(keys ...string) string {
	for _, k := range keys {
		if c.v.IsSet(k) {
			return c.v.GetString(k)
		}
	}

	return ""
}

func (c *Config) getFirstInt(keys ...string) int {
	for _, k := range keys {
		if c.v.IsSet(k) {
			return c.getInt(k)
		}
	}

	return 0
}

//nolint:funlen
func (c *Config) buildRuntimeCfg() *RuntimeConfig {
	aiURL := c.getFirstString("ai.URL", "ai.BaseURL", "ai.base_url")
	claudeToken := c.getFirstString("ai.ClaudeToken", "ai.claude_token", "ai.AnthropicToken", "ai.anthropic_token")
	copilotToken := c.getFirstString("ai.CopilotToken", "ai.copilot_token")
	deepseekToken := c.getFirstString("ai.DeepSeekToken", "ai.deepseek_token")
	geminiToken := c.getFirstString("ai.GeminiToken", "ai.gemini_token", "ai.GoogleToken", "ai.google_token")
	hetznerToken := c.getFirstString("ai.HetznerToken", "ai.hetzner_token")
	museToken := c.getFirstString("ai.MuseToken", "ai.muse_token", "ai.MetaToken", "ai.meta_token")
	openaiToken := c.getFirstString("ai.OpenAIToken", "ai.openai_token")
	openrouterToken := c.getFirstString("ai.OpenRouterToken", "ai.openrouter_token")
	xaiToken := c.getFirstString("ai.XAIToken", "ai.xai_token", "ai.GrokToken", "ai.grok_token")
	serviceAccountFile := c.getFirstString("ai.ServiceAccountFile", "ai.service_account_file")

	aiCfg := AIConfig{
		Enabled:            c.v.GetBool("ai.Enabled"),
		Provider:           strings.TrimSpace(c.v.GetString("ai.Provider")),
		Token:              c.v.GetString("ai.Token"),
		ClaudeToken:        claudeToken,
		CopilotToken:       copilotToken,
		DeepSeekToken:      deepseekToken,
		GeminiToken:        geminiToken,
		HetznerToken:       hetznerToken,
		MuseToken:          museToken,
		OpenAIToken:        openaiToken,
		OpenRouterToken:    openrouterToken,
		XAIToken:           xaiToken,
		URL:                strings.TrimSpace(aiURL),
		URLs:               c.v.GetStringMapString("ai.URLs"),
		ServiceAccountFile: expandHomePath(strings.TrimSpace(serviceAccountFile)),
		Project:            c.v.GetString("ai.Project"),
		Location:           c.v.GetString("ai.Location"),
		Model:              c.v.GetString("ai.Model"),
		Models:             c.v.GetStringMapString("ai.Models"),
		Prompt:             c.v.GetString("ai.Prompt"),
		DefaultPostLimit:   c.getFirstInt("ai.DefaultPostLimit", "ai.default_post_limit"),
		MaxPostLimit:       c.getFirstInt("ai.MaxPostLimit", "ai.max_post_limit"),
	}

	mediaCfg := c.buildMediaConfig()

	msgFilterCache := make(map[string]parsedMessageFilters)

	mmBridge := c.buildBridgeConfig("mattermost", msgFilterCache)
	slBridge := c.buildBridgeConfig("slack", msgFilterCache)
	mdBridge := c.buildBridgeConfig("mastodon", msgFilterCache)
	mxBridge := c.buildBridgeConfig("matrix", msgFilterCache)
	mtBridge := c.buildBridgeConfig("msteams", msgFilterCache)
	gcBridge := c.buildBridgeConfig("googlechat", msgFilterCache)
	rcBridge := c.buildBridgeConfig("rocketchat", msgFilterCache)
	sgBridge := c.buildBridgeConfig("signal", msgFilterCache)
	waBridge := c.buildBridgeConfig("whatsapp", msgFilterCache)

	mmFormatter := c.buildFormatterConfig("mattermost")
	slFormatter := c.buildFormatterConfig("slack")
	mdFormatter := c.buildFormatterConfig("mastodon")
	mxFormatter := c.buildFormatterConfig("matrix")
	mtFormatter := c.buildFormatterConfig("msteams")
	gcFormatter := c.buildFormatterConfig("googlechat")
	rcFormatter := c.buildFormatterConfig("rocketchat")
	sgFormatter := c.buildFormatterConfig("signal")
	waFormatter := c.buildFormatterConfig("whatsapp")

	rcDefaultServer := c.v.GetString("rocketchat.DefaultServer")
	if rcDefaultServer == "" {
		rcDefaultServer = c.v.GetString("rocketchat.Server")
	}

	mdDefaultServer := c.v.GetString("mastodon.DefaultServer")
	if mdDefaultServer == "" {
		mdDefaultServer = c.v.GetString("mastodon.server")
	}

	globalThreadContextColor := "off"
	if c.v.IsSet("ThreadContextColor") {
		globalThreadContextColor = c.v.GetString("ThreadContextColor")
	}

	redactLevel, _, _ := c.parseRedactMessageLogs()

	return &RuntimeConfig{
		GlobalConfig: GlobalConfig{
			Bind: c.v.GetString("bind"),

			Debug:                    c.v.GetBool("debug"),
			Trace:                    c.v.GetBool("trace"),
			RedactMessageLogs:        redactLevel.Enabled(),
			RedactMessageLogsLevel:   redactLevel,
			Gops:                     c.v.GetBool("gops"),
			Profiling:                c.v.GetBool("profiling"),
			ProfilingBind:            c.v.GetString("profilingbind"),
			ProfilingSummaryInterval: c.getDuration("ProfilingSummaryInterval"),

			TLSBind: c.v.GetString("tlsbind"),
			TLSDir:  expandHomePath(c.v.GetString("tlsdir")),
			TLSKey:  expandHomePath(c.v.GetString("tlskey")),
			TLSCert: expandHomePath(c.v.GetString("tlscert")),

			HandshakeTimeout: c.getInt("HandshakeTimeout"),
			ClientTimeout:    c.getInt("ClientTimeout"),

			PasteBufferTimeout: c.getInt("PasteBufferTimeout"),

			HardLineSplit: c.v.GetBool("HardLineSplit"),
			MaxLineLength: c.getInt("MaxLineLength"),

			EnableTyping:      c.v.GetBool("EnableTyping"),
			DisableSendTyping: c.v.GetBool("DisableSendTyping"),
			ServerTime:        c.v.GetBool("ServerTime"),

			AwayCooldown:       c.getDuration("AwayCooldown"),
			SyncAwayStatus:     c.v.GetBool("SyncAwayStatus"),
			ShortenThreadID:    c.getInt(keyShortenThreadID),
			HideThreadIDPrefix: c.v.GetBool("HideThreadIDPrefix"),
			ThreadContextColor: globalThreadContextColor,
		},

		hasCommonLastViewedSaveFile: c.v.IsSet(sectionBridge+".LastViewedSaveFile") || c.v.IsSet(sectionCommon+".LastViewedSaveFile"),

		AI:    aiCfg,
		Media: mediaCfg,

		Mattermost: MattermostConfig{
			Bridge:       mmBridge,
			Formatter:    mmFormatter,
			SharedConfig: c.buildSharedConfig("mattermost"),

			DefaultServer: c.v.GetString("mattermost.DefaultServer"),
			DefaultTeam:   c.v.GetString("mattermost.DefaultTeam"),

			Insecure:            c.v.GetBool("mattermost.Insecure"),
			IgnoreServerVersion: c.v.GetBool("mattermost.IgnoreServerVersion"),

			PrefixMainTeam: c.v.GetBool("mattermost.PrefixMainTeam"),

			ForceAntiIdle:   c.v.GetBool("mattermost.ForceAntiIdle"),
			AntiIdleChannel: c.v.GetString("mattermost.AntiIdleChannel"),
		},

		Slack: SlackConfig{
			Bridge:       slBridge,
			Formatter:    slFormatter,
			SharedConfig: c.buildSharedConfig("slack"),

			DenyUsers:        append([]string(nil), c.v.GetStringSlice("slack.DenyUsers")...),
			UseDisplayName:   c.v.GetBool("slack.UseDisplayName"),
			UseRealName:      c.v.GetBool("slack.UseRealName"),
			DefaultWorkspace: c.v.GetString("slack.DefaultWorkspace"),
		},

		Matrix: MatrixConfig{
			Bridge:       mxBridge,
			Formatter:    mxFormatter,
			SharedConfig: c.buildSharedConfig("matrix"),

			DefaultServer: c.v.GetString("matrix.DefaultServer"),
			Insecure:      c.v.GetBool("matrix.Insecure"),

			DefaultProvider:  c.v.GetString("matrix.DefaultProvider"),
			ReplaceColonChar: c.v.GetString("matrix.ReplaceColonChar"),

			EncryptionDir:       expandHomePath(c.v.GetString("matrix.EncryptionDir")),
			EncryptionPickleKey: c.v.GetString("matrix.EncryptionPickleKey"),
		},

		MSTeams: MSTeamsConfig{
			Bridge:       mtBridge,
			Formatter:    mtFormatter,
			SharedConfig: c.buildSharedConfig("msteams"),

			AccountType:   c.v.GetString("msteams.AccountType"),
			TenantID:      c.v.GetString("msteams.TenantID"),
			ClientID:      c.v.GetString("msteams.ClientID"),
			TokenSaveFile: expandHomePath(c.v.GetString("msteams.TokenSaveFile")),

			PrefixMainTeam: c.v.GetBool("msteams.PrefixMainTeam"),
			PollFallback:   c.v.GetBool("msteams.PollFallback"),
		},

		GoogleChat: GoogleChatConfig{
			Bridge:       gcBridge,
			Formatter:    gcFormatter,
			SharedConfig: c.buildSharedConfig("googlechat"),

			AccountType:   c.v.GetString("googlechat.AccountType"),
			AuthUser:      c.v.GetInt("googlechat.AuthUser"),
			TokenSaveFile: expandHomePath(c.v.GetString("googlechat.TokenSaveFile")),

			PollFallback: c.v.GetBool("googlechat.PollFallback"),
		},

		RocketChat: RocketChatConfig{
			Bridge:       rcBridge,
			Formatter:    rcFormatter,
			SharedConfig: c.buildSharedConfig("rocketchat"),

			DefaultServer: rcDefaultServer,
			Insecure:      c.v.GetBool("rocketchat.Insecure"),
			ShowTopic:     c.v.GetBool("rocketchat.ShowTopic"),
		},

		Signal: SignalConfig{
			Bridge:       sgBridge,
			Formatter:    sgFormatter,
			SharedConfig: c.buildSharedConfig("signal"),

			StateSaveFile:        expandHomePath(c.v.GetString("signal.StateSaveFile")),
			DefaultAccount:       c.v.GetString("signal.DefaultAccount"),
			DeviceName:           c.v.GetString("signal.DeviceName"),
			SendReadReceipts:     c.v.GetBool("signal.SendReadReceipts"),
			HistoryMaxPerChannel: c.getInt("signal.HistoryMaxPerChannel"),
		},

		WhatsApp: WhatsAppConfig{
			Bridge:       waBridge,
			Formatter:    waFormatter,
			SharedConfig: c.buildSharedConfig("whatsapp"),

			StateSaveFile:        expandHomePath(c.v.GetString("whatsapp.StateSaveFile")),
			DefaultAccount:       c.v.GetString("whatsapp.DefaultAccount"),
			DeviceName:           c.v.GetString("whatsapp.DeviceName"),
			SendReadReceipts:     c.v.GetBool("whatsapp.SendReadReceipts"),
			HistoryMaxPerChannel: c.getInt("whatsapp.HistoryMaxPerChannel"),
		},

		Mastodon: MastodonConfig{
			Bridge:    mdBridge,
			Formatter: mdFormatter,

			DefaultServer:         mdDefaultServer,
			SkipTLSVerify:         c.v.GetBool("mastodon.SkipTLSVerify"),
			DisconnectNoticeGrace: c.getDuration(c.key(sectionMastodon, "DisconnectNoticeGrace")),
			HideBriefReconnects:   c.v.GetBool(c.key(sectionMastodon, "HideBriefReconnects")),

			ClientID:     c.v.GetString("mastodon.clientid"),
			ClientSecret: c.v.GetString("mastodon.clientsecret"),
			AccessToken:  c.v.GetString("mastodon.accesstoken"),
		},
	}
}

func (c *Config) AI() *AIConfig {
	rc := c.Current()
	if rc == nil {
		return nil
	}

	return &rc.AI
}

func (c *Config) Media() *MediaConfig {
	rc := c.Current()
	if rc == nil {
		return nil
	}

	return &rc.Media
}

func (c *Config) Current() *RuntimeConfig {
	if c == nil {
		return nil
	}

	return c.current.Load()
}

func (c *Config) Mattermost() *MattermostConfig {
	rc := c.Current()
	if rc == nil {
		return nil
	}

	return &rc.Mattermost
}

func (c *Config) Slack() *SlackConfig {
	rc := c.Current()
	if rc == nil {
		return nil
	}

	return &rc.Slack
}

func (c *Config) Matrix() *MatrixConfig {
	rc := c.Current()
	if rc == nil {
		return nil
	}

	return &rc.Matrix
}

func (c *Config) MSTeams() *MSTeamsConfig {
	rc := c.Current()
	if rc == nil {
		return nil
	}

	return &rc.MSTeams
}

func (c *Config) GoogleChat() *GoogleChatConfig {
	rc := c.Current()
	if rc == nil {
		return nil
	}

	return &rc.GoogleChat
}

func (c *Config) RocketChat() *RocketChatConfig {
	rc := c.Current()
	if rc == nil {
		return nil
	}

	return &rc.RocketChat
}

func (c *Config) Signal() *SignalConfig {
	rc := c.Current()
	if rc == nil {
		return nil
	}

	return &rc.Signal
}

func (c *Config) WhatsApp() *WhatsAppConfig {
	rc := c.Current()
	if rc == nil {
		return nil
	}

	return &rc.WhatsApp
}

func (c *Config) Mastodon() *MastodonConfig {
	rc := c.Current()
	if rc == nil {
		return nil
	}

	return &rc.Mastodon
}

func setDefaults(v *viper.Viper) {
	v.SetDefault("HandshakeTimeout", 10)
	v.SetDefault("ClientTimeout", 10)
	v.SetDefault("HardLineSplit", true)
	v.SetDefault("MaxLineLength", 460)
	v.SetDefault("ServerTime", false)
	v.SetDefault("AwayCooldown", "20m")
	v.SetDefault("SyncAwayStatus", true)
	v.SetDefault("ProfilingSummaryInterval", "30m")

	v.SetDefault("matrix.ReplaceColonChar", "[]")
	v.SetDefault("msteams.AccountType", "auto")
	v.SetDefault("googlechat.AccountType", "auto")
	v.SetDefault("signal.DeviceName", "matterircd")
	v.SetDefault("signal.HistoryMaxPerChannel", 200)
	v.SetDefault("whatsapp.DeviceName", "matterircd")
	v.SetDefault("whatsapp.HistoryMaxPerChannel", 200)

	// Shared bridge defaults live under [common] (the lowest inheritance layer)
	// so per-protocol and [bridge] IsSet checks accurately detect explicit overrides.
	v.SetDefault(sectionCommon+".AntiIdleInterval", 180)
	v.SetDefault(sectionCommon+".ReplayStrategy", "hybrid")
	v.SetDefault(sectionCommon+".JoinReplayDuration", "15m")
	v.SetDefault(sectionCommon+".MaxReplayDuration", "744h")
	v.SetDefault(sectionCommon+".LazyJoinDuration", "504h")
	v.SetDefault(sectionCommon+".HeavySyncThreshold", "15m")
	v.SetDefault(sectionCommon+".DisconnectNoticeGrace", "20s")
	v.SetDefault(sectionCommon+".DefaultDMOfflineThreshold", "24h")
	v.SetDefault(sectionCommon+".MessageAttachmentShortFieldMaxLineLength", 100)
	v.SetDefault(sectionCommon+".HighlightRepliedThreads", "off")
	v.SetDefault(sectionCommon+".RepliedThreadsCacheSize", 100)
	v.SetDefault(sectionCommon+".QuoteAuthor", "displayname")
	v.SetDefault(sectionCommon+".MarkdownLinkText", "\x1f")
	v.SetDefault(sectionCommon+".PreserveNewLines", "all")
}

var bridgeConfigSections = [...]string{
	sectionBridge,
	sectionCommon,
	sectionMattermost,
	sectionSlack,
	sectionMatrix,
	sectionMSTeams,
	sectionGoogleChat,
	sectionRocketChat,
	sectionSignal,
	sectionWhatsApp,
	sectionMastodon,
}

var includeConfigSections = [...]string{
	"",
	sectionAI,
	sectionMedia,
	sectionBridge,
	sectionCommon,
	sectionMattermost,
	sectionSlack,
	sectionMatrix,
	sectionMSTeams,
	sectionGoogleChat,
	sectionRocketChat,
	sectionSignal,
	sectionWhatsApp,
	sectionMastodon,
}

func bindEnvAliases(v *viper.Viper) {
	// Bind snake_case / alias env vars for multi-word keys so they override
	// PascalCase TOML keys under standard Viper env-over-config precedence.
	_ = v.BindEnv("media.BaseURL", "MATTERIRCD_MEDIA_BASE_URL", "MATTERIRCD_MEDIA_BASEURL")
	_ = v.BindEnv("media.MaxSize", "MATTERIRCD_MEDIA_MAX_SIZE", "MATTERIRCD_MEDIA_MAXSIZE")
	_ = v.BindEnv("media.MaxCacheEntries", "MATTERIRCD_MEDIA_MAX_CACHE_ENTRIES", "MATTERIRCD_MEDIA_MAXCACHEENTRIES")
	_ = v.BindEnv("media.MaxCacheBytes", "MATTERIRCD_MEDIA_MAX_CACHE_BYTES", "MATTERIRCD_MEDIA_MAXCACHEBYTES")
	_ = v.BindEnv("media.TLSCert", "MATTERIRCD_MEDIA_TLS_CERT", "MATTERIRCD_MEDIA_TLSCERT")
	_ = v.BindEnv("media.TLSKey", "MATTERIRCD_MEDIA_TLS_KEY", "MATTERIRCD_MEDIA_TLSKEY")

	_ = v.BindEnv("ai.URL", "MATTERIRCD_AI_URL", "MATTERIRCD_AI_BASE_URL", "MATTERIRCD_AI_BASEURL")
	_ = v.BindEnv("ai.ClaudeToken", "MATTERIRCD_AI_CLAUDE_TOKEN", "MATTERIRCD_AI_CLAUDETOKEN", "MATTERIRCD_AI_ANTHROPIC_TOKEN", "MATTERIRCD_AI_ANTHROPICTOKEN")
	_ = v.BindEnv("ai.CopilotToken", "MATTERIRCD_AI_COPILOT_TOKEN", "MATTERIRCD_AI_COPILOTTOKEN")
	_ = v.BindEnv("ai.DeepSeekToken", "MATTERIRCD_AI_DEEPSEEK_TOKEN", "MATTERIRCD_AI_DEEPSEEKTOKEN")
	_ = v.BindEnv("ai.GeminiToken", "MATTERIRCD_AI_GEMINI_TOKEN", "MATTERIRCD_AI_GEMINITOKEN", "MATTERIRCD_AI_GOOGLE_TOKEN", "MATTERIRCD_AI_GOOGLETOKEN")
	_ = v.BindEnv("ai.HetznerToken", "MATTERIRCD_AI_HETZNER_TOKEN", "MATTERIRCD_AI_HETZNERTOKEN")
	_ = v.BindEnv("ai.MuseToken", "MATTERIRCD_AI_MUSE_TOKEN", "MATTERIRCD_AI_MUSETOKEN", "MATTERIRCD_AI_META_TOKEN", "MATTERIRCD_AI_METATOKEN")
	_ = v.BindEnv("ai.OpenAIToken", "MATTERIRCD_AI_OPENAI_TOKEN", "MATTERIRCD_AI_OPENAITOKEN")
	_ = v.BindEnv("ai.OpenRouterToken", "MATTERIRCD_AI_OPENROUTER_TOKEN", "MATTERIRCD_AI_OPENROUTERTOKEN")
	_ = v.BindEnv("ai.XAIToken", "MATTERIRCD_AI_XAI_TOKEN", "MATTERIRCD_AI_XAITOKEN", "MATTERIRCD_AI_GROK_TOKEN", "MATTERIRCD_AI_GROKTOKEN")
	_ = v.BindEnv("ai.ServiceAccountFile", "MATTERIRCD_AI_SERVICE_ACCOUNT_FILE", "MATTERIRCD_AI_SERVICEACCOUNTFILE")
	_ = v.BindEnv("ai.DefaultPostLimit", "MATTERIRCD_AI_DEFAULT_POST_LIMIT", "MATTERIRCD_AI_DEFAULTPOSTLIMIT")
	_ = v.BindEnv("ai.MaxPostLimit", "MATTERIRCD_AI_MAX_POST_LIMIT", "MATTERIRCD_AI_MAXPOSTLIMIT")

	_ = v.BindEnv("IncludeConfig", "MATTERIRCD_INCLUDE_CONFIG", "MATTERIRCD_INCLUDECONFIG")
	_ = v.BindEnv("RedactMessageLogs", "MATTERIRCD_REDACT_MESSAGE_LOGS", "MATTERIRCD_REDACTMESSAGELOGS")

	for _, section := range includeConfigSections {
		if section == "" {
			continue
		}

		upper := strings.ToUpper(section)
		_ = v.BindEnv(section+".IncludeConfig", "MATTERIRCD_"+upper+"_INCLUDE_CONFIG", "MATTERIRCD_"+upper+"_INCLUDECONFIG")
	}
}

func (c *Config) loadDefaultsOnly() (*Config, error) {
	err := c.applyIncludeConfigs()
	if err != nil {
		return nil, fmt.Errorf("error reading included config file: %w", err)
	}

	err = c.publishRuntimeConfig()
	if err != nil {
		return nil, err
	}

	return c, nil
}

func bindFlags(v *viper.Viper, flags *pflag.FlagSet) error {
	if flags == nil {
		return nil
	}

	err := v.BindPFlags(flags)
	if err != nil {
		return err
	}

	if f := flags.Lookup("redact-logs"); f != nil {
		err = v.BindPFlag("RedactMessageLogs", f)
		if err != nil {
			return err
		}
	}

	return nil
}

func Load(cfgfile string, flags *pflag.FlagSet) (*Config, error) {
	v := viper.New()
	if cfgfile != "" {
		v.SetConfigFile(cfgfile)
	}

	v.SetEnvPrefix("matterircd")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
	// use environment variables
	v.AutomaticEnv()

	bindEnvAliases(v)
	setDefaults(v)

	c := &Config{
		v:       v,
		cfgFile: cfgfile,
	}

	err := bindFlags(c.v, flags)
	if err != nil {
		return nil, err
	}

	if cfgfile == "" {
		return c.loadDefaultsOnly()
	}

	_, err = os.Stat(cfgfile)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("unable to access config file %q: %w", cfgfile, err)
		}

		linfo, lerr := os.Lstat(cfgfile)
		if lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("config file %q is a dangling symlink: %w", cfgfile, err)
		}

		if flags != nil && flags.Changed("conf") {
			return nil, fmt.Errorf("config file %q not found: %w", cfgfile, err)
		}

		if l := getLogger(); l != nil {
			l.Warnf("config file %q not found; starting with default configuration", cfgfile)
		}

		return c.loadDefaultsOnly()
	}

	err = c.Reload()
	if err != nil {
		return nil, fmt.Errorf("error reading config file: %w", err)
	}

	c.watch()

	return c, nil
}

// Close stops the background config file watcher (if running) and releases
// its OS resources. It is safe to call multiple times or on a nil Config.
func (c *Config) Close() {
	if c == nil {
		return
	}

	c.closeOnce.Do(func() {
		if c.watchStop != nil {
			close(c.watchStop)
			<-c.watchDone
		}
	})
}

func (c *Config) publishRuntimeConfig() error {
	err := c.validateRawDurations()
	if err != nil {
		return err
	}

	err = c.validateRawInts()
	if err != nil {
		return err
	}

	runtimeCfg := c.buildRuntimeCfg()

	err = validate(runtimeCfg)
	if err != nil {
		return err
	}

	c.warnConfigOptions()
	c.warnRedactClientLogLevels(runtimeCfg)

	c.current.Store(runtimeCfg)

	return nil
}

// RegisterReloadHook allows other packages to execute logic when the config file changes.
//
// The returned function unregisters the hook again. A hook keeps everything it
// references alive, so hooks of things with a limited lifetime (like a login
// session) must be unregistered when that lifetime ends.
func (c *Config) RegisterReloadHook(hook func(rc *RuntimeConfig)) func() {
	if c == nil || hook == nil {
		return func() {}
	}

	c.hooksMu.Lock()
	defer c.hooksMu.Unlock()

	id := c.nextReloadHook
	c.nextReloadHook++

	removed := &atomic.Bool{}
	c.reloadHooks = append(c.reloadHooks, reloadHook{id: id, fn: hook, removed: removed})

	var once sync.Once

	return func() {
		once.Do(func() {
			removed.Store(true)

			c.hooksMu.Lock()
			defer c.hooksMu.Unlock()

			// Build a new slice, Reload might be running a snapshot of the old one.
			hooks := make([]reloadHook, 0, len(c.reloadHooks))
			for _, h := range c.reloadHooks {
				if h.id != id {
					hooks = append(hooks, h)
				}
			}

			c.reloadHooks = hooks
		})
	}
}

// Reload re-reads the config file, updates the atomic pointer, and triggers hooks.
func (c *Config) Reload() error {
	if c == nil || c.v == nil {
		return errors.New("config not initialized")
	}

	c.reloadMu.Lock()

	// If the atomic pointer is currently nil, this is the initial startup load
	isFirstLoad := c.Current() == nil

	if c.cfgFile != "" {
		err := c.v.ReadInConfig()
		if err != nil {
			c.reloadMu.Unlock()
			return err
		}
	} else {
		c.v.SetConfigType("toml")
		_ = c.v.ReadConfig(strings.NewReader(""))
	}

	err := c.applyIncludeConfigs()
	if err != nil {
		c.reloadMu.Unlock()
		return err
	}

	err = c.publishRuntimeConfig()
	if err == nil {
		c.reloadGen.Add(1)
	}

	c.reloadMu.Unlock()

	if err != nil {
		return err
	}

	// Only print the reload message if this isn't the initial boot
	if !isFirstLoad {
		if l := getLogger(); l != nil {
			l.Info("configuration reloaded")
		}
	}

	c.notifyReloadHooks()

	return nil
}

func (c *Config) notifyReloadHooks() {
	// Serialize hook delivery and skip stale generations so concurrent reloads
	// can never invoke hooks out of order with an older RuntimeConfig.
	c.hookRunMu.Lock()
	defer c.hookRunMu.Unlock()

	curGen := c.reloadGen.Load()
	if curGen <= c.lastNotifiedGen {
		return
	}

	c.lastNotifiedGen = curGen

	// Run hooks from a snapshot without holding hooksMu: a hook is allowed to
	// (un)register hooks itself.
	c.hooksMu.RLock()
	hooks := c.reloadHooks
	c.hooksMu.RUnlock()

	rc := c.Current()

	for _, hook := range hooks {
		if hook.removed != nil && hook.removed.Load() {
			continue
		}

		hook.fn(rc)
	}
}

func getIncludePaths(key string, raw any) ([]string, error) {
	switch v := raw.(type) {
	case nil:
		return nil, nil
	case string:
		if s := strings.TrimSpace(v); s != "" {
			return []string{s}, nil
		}

		return nil, nil
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}

		return out, nil
	case []any:
		out := make([]string, 0, len(v))
		for i, item := range v {
			str, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("invalid %s[%d]: expected string path, got %T", key, i, item)
			}

			if s := strings.TrimSpace(str); s != "" {
				out = append(out, s)
			}
		}

		return out, nil
	default:
		return nil, fmt.Errorf("invalid %s: expected string or list of strings, got %T", key, raw)
	}
}

func expandHomePath(p string) string {
	if p == "" || p[0] != '~' {
		return p
	}

	if len(p) > 1 && p[1] != '/' && p[1] != filepath.Separator {
		return p
	}

	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}

	if len(p) == 1 {
		return home
	}

	return filepath.Join(home, p[2:])
}

type aliasGroup struct {
	canonical string
	aliases   []string
}

var aiIncludeAliases = []aliasGroup{
	{"url", []string{"baseurl", "base_url"}},
	{"claudetoken", []string{"claude_token", "anthropictoken", "anthropic_token"}},
	{"copilottoken", []string{"copilot_token"}},
	{"deepseektoken", []string{"deepseek_token"}},
	{"geminitoken", []string{"gemini_token", "googletoken", "google_token"}},
	{"hetznertoken", []string{"hetzner_token"}},
	{"musetoken", []string{"muse_token", "metatoken", "meta_token"}},
	{"openaitoken", []string{"openai_token"}},
	{"openroutertoken", []string{"openrouter_token"}},
	{"xaitoken", []string{"xai_token", "groktoken", "grok_token"}},
	{"serviceaccountfile", []string{"service_account_file"}},
	{"defaultpostlimit", []string{"default_post_limit"}},
	{"maxpostlimit", []string{"max_post_limit"}},
}

var mediaIncludeAliases = []aliasGroup{
	{"baseurl", []string{"base_url"}},
	{"maxsize", []string{"max_size"}},
	{"maxcacheentries", []string{"max_cache_entries"}},
	{"maxcachebytes", []string{"max_cache_bytes"}},
	{"tlscert", []string{"tls_cert"}},
	{"tlskey", []string{"tls_key"}},
}

var serverIncludeAliases = []aliasGroup{
	{"defaultserver", []string{"server"}},
}

func normalizeSectionAliases(m map[string]any, groups []aliasGroup) {
	if len(m) == 0 {
		return
	}

	for _, g := range groups {
		_, hasCanonical := m[g.canonical]

		for _, alias := range g.aliases {
			val, ok := m[alias]
			if !ok {
				continue
			}

			if !hasCanonical {
				m[g.canonical] = val
				hasCanonical = true
			}

			delete(m, alias)
		}
	}
}

func normalizeIncludeSettings(section string, settings map[string]any) {
	switch section {
	case sectionAI:
		normalizeSectionAliases(settings, aiIncludeAliases)
	case sectionMedia:
		normalizeSectionAliases(settings, mediaIncludeAliases)
	case sectionRocketChat, sectionMastodon:
		normalizeSectionAliases(settings, serverIncludeAliases)
	case "":
		for _, sec := range [...]struct {
			name   string
			groups []aliasGroup
		}{
			{sectionAI, aiIncludeAliases},
			{sectionMedia, mediaIncludeAliases},
			{sectionRocketChat, serverIncludeAliases},
			{sectionMastodon, serverIncludeAliases},
		} {
			if sub, ok := settings[sec.name].(map[string]any); ok {
				normalizeSectionAliases(sub, sec.groups)
			}
		}
	}
}

func (c *Config) mergeIncludeFile(section, incPath string) error {
	incPath = expandHomePath(incPath)

	if !filepath.IsAbs(incPath) && c.cfgFile != "" {
		incPath = filepath.Join(filepath.Dir(c.cfgFile), incPath)
	}

	sub := viper.New()
	sub.SetConfigType("toml")
	sub.SetConfigFile(incPath)

	err := sub.ReadInConfig()
	if err != nil {
		return fmt.Errorf("failed to read IncludeConfig %q: %w", incPath, err)
	}

	settings := sub.AllSettings()
	normalizeIncludeSettings(section, settings)

	if section != "" {
		settings = map[string]any{section: settings}
	}

	err = c.v.MergeConfigMap(settings)
	if err != nil {
		return fmt.Errorf("failed to merge IncludeConfig %q: %w", incPath, err)
	}

	return nil
}

func (c *Config) applyIncludeConfigs() error {
	for _, section := range includeConfigSections {
		key := "IncludeConfig"
		aliasKey := "include_config"

		if section != "" {
			key = section + ".IncludeConfig"
			aliasKey = section + ".include_config"
		}

		activeKey := key

		raw := c.v.Get(key)
		if raw == nil {
			raw = c.v.Get(aliasKey)
			activeKey = aliasKey
		}

		paths, err := getIncludePaths(activeKey, raw)
		if err != nil {
			return err
		}

		for _, incPath := range paths {
			err := c.mergeIncludeFile(section, incPath)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func SetLogger(l *logrus.Entry) {
	logger.Store(l)
}

func SetLogLevel(level logrus.Level) {
	if l := getLogger(); l != nil {
		l.Logger.SetLevel(level)
	}
}

func unquoteString(s string) string {
	if s == "" || !strings.ContainsRune(s, '\\') {
		return s
	}

	unq, err := strconv.Unquote(`"` + s + `"`)
	if err == nil {
		return unq
	}

	return s
}

// maxIRCColor is the highest IRC color number, as 99 stands for the client's default color.
const maxIRCColor = 98

// parseIRCColor returns the color code for an IRC color number, or an empty string when it is
// unset, empty, or "off". The number is always two digits, so that digits following it stay text.
func parseIRCColor(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if value == "" || strings.EqualFold(value, "off") {
		return "", true
	}

	if len(value) > 2 {
		return "", false
	}

	color := 0

	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			return "", false
		}

		color = color*10 + int(value[i]-'0')
	}

	if color > maxIRCColor {
		return "", false
	}

	return fmt.Sprintf("\x03%02d", color), true
}

func parseConfigDurationString(key, raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}

	n, err := strconv.ParseInt(s, 10, 64)
	if err == nil {
		if n < 0 {
			return 0, fmt.Errorf("%s must be non-negative (got %q)", key, raw)
		}

		return time.Duration(n), nil
	}

	d, err := utils.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration for %s=%q: %w", key, raw, err)
	}

	if d < 0 {
		return 0, fmt.Errorf("%s must be non-negative (got %q)", key, raw)
	}

	return d, nil
}

func parseNonNegInt64(key string, v int64) (int64, error) {
	if v < 0 {
		return 0, fmt.Errorf("%s must be non-negative (got %d)", key, v)
	}

	return v, nil
}

func parseNonNegFloatDuration(key string, v float64) (time.Duration, error) {
	if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) || v >= float64(math.MaxInt64) {
		return 0, fmt.Errorf("%s must be a non-negative duration (got %v)", key, v)
	}

	return time.Duration(v), nil
}

func parseConfigDuration(key string, raw any) (time.Duration, error) {
	switch v := raw.(type) {
	case nil:
		return 0, nil
	case time.Duration:
		n, err := parseNonNegInt64(key, int64(v))

		return time.Duration(n), err
	case int:
		n, err := parseNonNegInt64(key, int64(v))

		return time.Duration(n), err
	case int64:
		n, err := parseNonNegInt64(key, v)

		return time.Duration(n), err
	case uint64:
		if v > math.MaxInt64 {
			return 0, fmt.Errorf("%s overflows duration (got %d)", key, v)
		}

		return time.Duration(v), nil
	case float64:
		return parseNonNegFloatDuration(key, v)
	case string:
		return parseConfigDurationString(key, v)
	default:
		return 0, fmt.Errorf("invalid duration type for %s=%v", key, raw)
	}
}

func (c *Config) getDuration(key string) time.Duration {
	d, err := parseConfigDuration(key, c.v.Get(key))
	if err != nil {
		return 0
	}

	return d
}

func (c *Config) checkDurationKey(key string) error {
	if !c.v.IsSet(key) {
		return nil
	}

	_, err := parseConfigDuration(key, c.v.Get(key))

	return err
}

func parseConfigIntString(key, raw string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}

	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("invalid integer for %s=%q: %w", key, raw, err)
	}

	if n < 0 {
		return 0, fmt.Errorf("%s must be non-negative (got %q)", key, raw)
	}

	return n, nil
}

func parseNonNegFloatInt(key string, v float64) (int, error) {
	if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v >= float64(math.MaxInt) {
		return 0, fmt.Errorf("%s must be a non-negative integer (got %v)", key, v)
	}

	return int(v), nil
}

func parseConfigInt(key string, raw any) (int, error) {
	switch v := raw.(type) {
	case nil:
		return 0, nil
	case int:
		return v, validateNonNegativeInt(key, v)
	case int64:
		if v < 0 || v > math.MaxInt {
			return 0, fmt.Errorf("%s must be a non-negative integer (got %d)", key, v)
		}

		return int(v), nil
	case uint64:
		if v > math.MaxInt {
			return 0, fmt.Errorf("%s overflows integer (got %d)", key, v)
		}

		return int(v), nil
	case float64:
		return parseNonNegFloatInt(key, v)
	case string:
		return parseConfigIntString(key, v)
	default:
		return 0, fmt.Errorf("invalid integer type for %s=%v", key, raw)
	}
}

func (c *Config) getInt(key string) int {
	n, err := parseConfigInt(key, c.v.Get(key))
	if err != nil {
		return 0
	}

	return n
}

func (c *Config) checkIntKey(key string) error {
	if !c.v.IsSet(key) {
		return nil
	}

	_, err := parseConfigInt(key, c.v.Get(key))

	return err
}

func (c *Config) validateRawInts() error {
	for _, key := range [...]string{
		"HandshakeTimeout",
		"ClientTimeout",
		"PasteBufferTimeout",
		"MaxLineLength",
		keyShortenThreadID,
		"ai.DefaultPostLimit",
		"ai.default_post_limit",
		"ai.MaxPostLimit",
		"ai.max_post_limit",
		"signal.HistoryMaxPerChannel",
		"whatsapp.HistoryMaxPerChannel",
	} {
		err := c.checkIntKey(key)
		if err != nil {
			return err
		}
	}

	sharedIntNames := [...]string{
		"AntiIdleInterval",
		"RepliedThreadsCacheSize",
		"ShortenRepliesTo",
		"MessageAttachmentShortFieldMaxLineLength",
	}

	sections := [...]string{
		sectionCommon,
		sectionBridge,
		sectionMattermost,
		sectionSlack,
		sectionMatrix,
		sectionMSTeams,
		sectionGoogleChat,
		sectionRocketChat,
		sectionSignal,
		sectionWhatsApp,
	}

	for _, sec := range sections {
		err := c.checkIntKey(sec + ".ShortenThreadID")
		if err != nil {
			return err
		}

		for _, name := range sharedIntNames {
			err := c.checkIntKey(sec + "." + name)
			if err != nil {
				return err
			}
		}
	}

	return c.checkIntKey(sectionMastodon + ".ShortenThreadID")
}

func (c *Config) validateRawDurations() error {
	for _, key := range [...]string{"AwayCooldown", "ProfilingSummaryInterval"} {
		err := c.checkDurationKey(key)
		if err != nil {
			return err
		}
	}

	sharedDurationNames := [...]string{
		"JoinReplayDuration",
		"MaxReplayDuration",
		"LazyJoinDuration",
		"HeavySyncThreshold",
		"DisconnectNoticeGrace",
		"DefaultDMOfflineThreshold",
	}

	sections := [...]string{
		sectionCommon,
		sectionBridge,
		sectionMattermost,
		sectionSlack,
		sectionMatrix,
		sectionMSTeams,
		sectionGoogleChat,
		sectionRocketChat,
		sectionSignal,
		sectionWhatsApp,
	}

	for _, sec := range sections {
		for _, name := range sharedDurationNames {
			err := c.checkDurationKey(sec + "." + name)
			if err != nil {
				return err
			}
		}
	}

	return c.checkDurationKey(sectionMastodon + ".DisconnectNoticeGrace")
}

func validateNonNegativeInt(name string, v int) error {
	if v < 0 {
		return fmt.Errorf("%s must be non-negative (got %d)", name, v)
	}

	return nil
}

func validateNonNegativeDuration(name string, d time.Duration) error {
	if d < 0 {
		return fmt.Errorf("%s must be non-negative (got %s)", name, d)
	}

	return nil
}

func validateSharedConfig(section string, sc *SharedConfig) error {
	for _, pair := range [...]struct {
		name string
		val  int
	}{
		{"AntiIdleInterval", sc.AntiIdleInterval},
		{"RepliedThreadsCacheSize", sc.RepliedThreadsCacheSize},
		{"ShortenRepliesTo", sc.ShortenRepliesTo},
		{"MessageAttachmentShortFieldMaxLineLength", sc.MessageAttachmentShortFieldMaxLineLength},
	} {
		err := validateNonNegativeInt(section+"."+pair.name, pair.val)
		if err != nil {
			return err
		}
	}

	for _, pair := range [...]struct {
		name string
		val  time.Duration
	}{
		{"JoinReplayDuration", sc.JoinReplayDuration},
		{"MaxReplayDuration", sc.MaxReplayDuration},
		{"LazyJoinDuration", sc.LazyJoinDuration},
		{"HeavySyncThreshold", sc.HeavySyncThreshold},
		{"DisconnectNoticeGrace", sc.DisconnectNoticeGrace},
		{"DefaultDMOfflineThreshold", sc.DefaultDMOfflineThreshold},
	} {
		err := validateNonNegativeDuration(section+"."+pair.name, pair.val)
		if err != nil {
			return err
		}
	}

	return nil
}

func validateGlobalAndAI(rc *RuntimeConfig) error {
	for _, pair := range [...]struct {
		name string
		val  int
	}{
		{"HandshakeTimeout", rc.HandshakeTimeout},
		{"ClientTimeout", rc.ClientTimeout},
		{"PasteBufferTimeout", rc.PasteBufferTimeout},
		{"MaxLineLength", rc.MaxLineLength},
		{keyShortenThreadID, rc.ShortenThreadID},
		{"ai.DefaultPostLimit", rc.AI.DefaultPostLimit},
		{"ai.MaxPostLimit", rc.AI.MaxPostLimit},
		{"signal.HistoryMaxPerChannel", rc.Signal.HistoryMaxPerChannel},
		{"whatsapp.HistoryMaxPerChannel", rc.WhatsApp.HistoryMaxPerChannel},
	} {
		err := validateNonNegativeInt(pair.name, pair.val)
		if err != nil {
			return err
		}
	}

	if rc.AI.DefaultPostLimit > 0 && rc.AI.MaxPostLimit > 0 && rc.AI.DefaultPostLimit > rc.AI.MaxPostLimit {
		return fmt.Errorf("ai.DefaultPostLimit (%d) exceeds ai.MaxPostLimit (%d)", rc.AI.DefaultPostLimit, rc.AI.MaxPostLimit)
	}

	for _, pair := range [...]struct {
		name string
		val  time.Duration
	}{
		{"AwayCooldown", rc.AwayCooldown},
		{"ProfilingSummaryInterval", rc.ProfilingSummaryInterval},
		{"mastodon.DisconnectNoticeGrace", rc.Mastodon.DisconnectNoticeGrace},
	} {
		err := validateNonNegativeDuration(pair.name, pair.val)
		if err != nil {
			return err
		}
	}

	return nil
}

func validate(runtimeCfg *RuntimeConfig) error {
	if runtimeCfg == nil {
		return errors.New("nil runtime config")
	}

	err := validateGlobalAndAI(runtimeCfg)
	if err != nil {
		return err
	}

	if runtimeCfg.Media.BaseURL != "" {
		u, err := neturl.Parse(runtimeCfg.Media.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
			u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("media.BaseURL %q must be an http:// or https:// URL with a host and no query or fragment", runtimeCfg.Media.BaseURL)
		}
	}

	for _, proto := range [...]string{
		sectionMattermost,
		sectionSlack,
		sectionMatrix,
		sectionMSTeams,
		sectionGoogleChat,
		sectionRocketChat,
		sectionSignal,
		sectionWhatsApp,
		sectionMastodon,
	} {
		bc, sc := runtimeCfg.protoConfigs(proto)
		if bc != nil {
			err := validateNonNegativeInt(proto+".ShortenThreadID", bc.ShortenThreadID)
			if err != nil {
				return err
			}
		}

		if sc != nil {
			err := validateSharedConfig(proto, sc)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

const watchDebounceDelay = 500 * time.Millisecond

func sameDirectory(dirA, dirB string) bool {
	cleanA := filepath.Clean(dirA)
	cleanB := filepath.Clean(dirB)

	if cleanA == cleanB {
		return true
	}

	realA, errA := filepath.EvalSymlinks(cleanA)
	realB, errB := filepath.EvalSymlinks(cleanB)

	if errA == nil && errB == nil && filepath.Clean(realA) == filepath.Clean(realB) {
		return true
	}

	fiA, statErrA := os.Stat(cleanA)
	fiB, statErrB := os.Stat(cleanB)

	return statErrA == nil && statErrB == nil && os.SameFile(fiA, fiB)
}

func matchesWatchTarget(eventFile, configFile, realConfigFile string) bool {
	if eventFile == configFile || eventFile == realConfigFile {
		return true
	}

	eventBase := filepath.Base(eventFile)
	eventDir := filepath.Dir(eventFile)

	if eventBase == filepath.Base(realConfigFile) && sameDirectory(eventDir, filepath.Dir(realConfigFile)) {
		return true
	}

	if eventBase == filepath.Base(configFile) && sameDirectory(eventDir, filepath.Dir(configFile)) {
		return true
	}

	return false
}

func (c *Config) watch() {
	if runtime.GOOS == "illumos" || c.cfgFile == "" {
		return
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		if l := getLogger(); l != nil {
			l.WithError(err).Error("config watcher init failed")
		}

		return
	}

	configFile := filepath.Clean(c.cfgFile)

	absPath, absErr := filepath.Abs(configFile)
	if absErr == nil {
		configFile = filepath.Clean(absPath)
	}

	configDir := filepath.Dir(configFile)

	realConfigFile, err := filepath.EvalSymlinks(configFile)
	if err != nil {
		realConfigFile = configFile
	} else {
		realConfigFile = filepath.Clean(realConfigFile)
	}

	err = watcher.Add(configDir)
	if err != nil {
		_ = watcher.Close()

		if l := getLogger(); l != nil {
			l.WithError(err).Error("config watcher failed to watch directory")
		}

		return
	}

	if realDir := filepath.Dir(realConfigFile); !sameDirectory(realDir, configDir) {
		addErr := watcher.Add(realDir)
		if addErr != nil {
			if l := getLogger(); l != nil {
				l.WithError(addErr).Warnf("config watcher failed to watch symlink target directory %q", realDir)
			}
		}
	}

	c.watchStop = make(chan struct{})
	c.watchDone = make(chan struct{})

	go c.runWatchLoop(watcher, configFile, realConfigFile)
}

func shouldReloadForWatchEvent(event fsnotify.Event, configFile string, realConfigFile *string) (bool, string, string) {
	const writeOrCreateMask = fsnotify.Write | fsnotify.Create | fsnotify.Rename

	eventFile := filepath.Clean(event.Name)

	currentReal, err := filepath.EvalSymlinks(configFile)
	if err == nil {
		currentReal = filepath.Clean(currentReal)
	} else {
		currentReal = *realConfigFile
	}

	if currentReal != *realConfigFile {
		oldRealDir := filepath.Dir(*realConfigFile)
		newRealDir := filepath.Dir(currentReal)
		*realConfigFile = currentReal

		return true, oldRealDir, newRealDir
	}

	return matchesWatchTarget(eventFile, configFile, *realConfigFile) && event.Op&writeOrCreateMask != 0, "", ""
}

func updateWatchedSymlinkDir(watcher *fsnotify.Watcher, configDir, oldRealDir, newRealDir string) {
	if newRealDir == "" || sameDirectory(newRealDir, oldRealDir) {
		return
	}

	if oldRealDir != "" && !sameDirectory(oldRealDir, configDir) {
		_ = watcher.Remove(oldRealDir)
	}

	if !sameDirectory(newRealDir, configDir) {
		err := watcher.Add(newRealDir)
		if err != nil {
			if l := getLogger(); l != nil {
				l.WithError(err).Warnf("config watcher failed to watch new symlink target directory %q", newRealDir)
			}
		}
	}
}

func stopAndDrainTimer(t *time.Timer) {
	if t == nil {
		return
	}

	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func resetDebounceTimer(t *time.Timer) (*time.Timer, <-chan time.Time) {
	if t == nil {
		t = time.NewTimer(watchDebounceDelay)

		return t, t.C
	}

	stopAndDrainTimer(t)
	t.Reset(watchDebounceDelay)

	return t, t.C
}

func (c *Config) runWatchLoop(watcher *fsnotify.Watcher, configFile, realConfigFile string) {
	defer close(c.watchDone)
	defer watcher.Close()

	configDir := filepath.Dir(configFile)

	var (
		debounceTimer *time.Timer
		debounceC     <-chan time.Time
	)

	defer func() { stopAndDrainTimer(debounceTimer) }()

	for {
		select {
		case <-c.watchStop:
			return
		case <-debounceC:
			debounceTimer = nil
			debounceC = nil

			err := c.Reload()
			if err != nil {
				if l := getLogger(); l != nil {
					l.WithError(err).Error("config reload failed")
				}
			}
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}

			reload, oldRealDir, newRealDir := shouldReloadForWatchEvent(event, configFile, &realConfigFile)
			updateWatchedSymlinkDir(watcher, configDir, oldRealDir, newRealDir)

			if reload {
				debounceTimer, debounceC = resetDebounceTimer(debounceTimer)
			}
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}

			if l := getLogger(); l != nil {
				l.WithError(err).Error("config watcher error")
			}
		}
	}
}

func parseCustomEmoji(slice []string) map[string]string {
	if len(slice) == 0 {
		return nil
	}

	m := make(map[string]string, len(slice))
	for _, s := range slice {
		if k, v, found := strings.Cut(s, "="); found {
			m[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}

	return m
}
