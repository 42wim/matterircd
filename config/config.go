package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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

	hookRunMu       sync.Mutex
	lastNotifiedGen uint64

	reloadHooks    []reloadHook
	nextReloadHook uint64
	hooksMu        sync.RWMutex
}

type reloadHook struct {
	id uint64
	fn func(rc *RuntimeConfig)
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

func (c *Config) buildBridgeConfig(section string, msgFilterCache map[string]parsedMessageFilters) BridgeConfig {
	k := func(name string) string { return c.key(section, name) }

	shortenThreadID := 0
	if key, ok := c.resolveInheritedKey(section, "ShortenThreadID"); ok {
		shortenThreadID = c.v.GetInt(key)
	} else if c.v.IsSet("ShortenThreadID") {
		shortenThreadID = c.v.GetInt("ShortenThreadID")
	}

	threadContextColor := "off"
	if key, ok := c.resolveInheritedKey(section, "ThreadContextColor"); ok {
		threadContextColor = c.v.GetString(key)
	} else if c.v.IsSet("ThreadContextColor") {
		threadContextColor = c.v.GetString("ThreadContextColor")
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
		ThreadContextColor: threadContextColor,
		ShortenThreadID:    shortenThreadID,
		HideThreadIDPrefix: hideThreadIDPrefix,
		ReplyPrefix:        c.v.GetString(k("ReplyPrefix")),

		QuoteThreaded: quoteThreaded,
		QuoteAuthor:   c.v.GetString(k("QuoteAuthor")),

		DirectoryURL: c.v.GetString(k("DirectoryURL")),
	}
	c.populateLogExcludes(&bc, section)
	c.populateMessageFilters(&bc, section, msgFilterCache)

	return bc
}

const (
	// DefaultLastViewedSaveFile is the built-in BoltDB filename used when
	// LastViewedSaveFile is unset in configuration.
	DefaultLastViewedSaveFile = "matterircd-lastsaved.db"

	sectionBridge     = "bridge"
	sectionCommon     = "common"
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
		RepliedThreadsCacheSize: c.v.GetInt(k("RepliedThreadsCacheSize")),

		DisableDefaultMentions: c.v.GetBool(k("DisableDefaultMentions")),

		DisableAutoView:  disableAutoView,
		AntiIdle:         c.resolveAntiIdle(section, disableAutoView),
		AntiIdleInterval: c.v.GetInt(k("AntiIdleInterval")),
		ReplayStrategy:   c.v.GetString(k("ReplayStrategy")),
		EnableLazyJoin:   c.v.GetBool(k("EnableLazyJoin")),
		LazyJoinExclude:  append([]string(nil), c.v.GetStringSlice(k("LazyJoinExclude"))...),
		ReplayExclude:    append([]string(nil), c.v.GetStringSlice(k("ReplayExclude"))...),

		JoinReplayDuration:        c.v.GetDuration(k("JoinReplayDuration")),
		MaxReplayDuration:         c.v.GetDuration(k("MaxReplayDuration")),
		LazyJoinDuration:          c.v.GetDuration(k("LazyJoinDuration")),
		HeavySyncThreshold:        c.v.GetDuration(k("HeavySyncThreshold")),
		DisconnectNoticeGrace:     c.v.GetDuration(k("DisconnectNoticeGrace")),
		DefaultDMOfflineThreshold: c.v.GetDuration(k("DefaultDMOfflineThreshold")),

		HideReplies:      c.v.GetBool(k("HideReplies")),
		ShortenRepliesTo: c.v.GetInt(k("ShortenRepliesTo")),

		MessageAttachmentShortFieldMaxLineLength: c.v.GetInt(k("MessageAttachmentShortFieldMaxLineLength")),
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

func (c *Config) warnConfigOptions() {
	l := getLogger()
	if l == nil {
		return
	}

	for _, key := range [...]string{"ShortenThreadID", "ThreadContextColor", "HideThreadIDPrefix"} {
		if c.v.IsSet(key) {
			l.Warnf("top-level %s is deprecated and will be removed in a future release; move it under [%s] (or [%s])", key, sectionBridge, sectionCommon)
		}
	}

	for _, section := range [...]string{
		sectionMattermost, sectionSlack, sectionMatrix, sectionMSTeams,
		sectionGoogleChat, sectionRocketChat, sectionSignal, sectionWhatsApp,
	} {
		if legacyKey := legacyClientLogLevelKey(section); legacyKey != "" && c.v.IsSet(legacyKey) {
			l.Warnf("%s is deprecated and will be removed in a future release; use %s.ClientLogLevel (or [%s]/[%s] ClientLogLevel) instead", legacyKey, section, sectionBridge, sectionCommon)
		}
	}

	for _, sharedSec := range [...]string{sectionBridge, sectionCommon} {
		for _, key := range [...]string{"Restrict", "SkipTLSVerify"} {
			if c.v.IsSet(sharedSec + "." + key) {
				l.Warnf("%s.%s is protocol-specific and ignored under [%s]; set it per protocol section instead", sharedSec, key, sharedSec)
			}
		}
	}

	if c.v.IsSet("MessageFilter") {
		l.Warnf("top-level MessageFilter is ignored; move it under [%s] (or [%s]) or a specific protocol section", sectionBridge, sectionCommon)
	}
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
		if v := c.v.GetString(k); v != "" {
			return v
		}
	}

	return ""
}

func (c *Config) getFirstInt(keys ...string) int {
	for _, k := range keys {
		if v := c.v.GetInt(k); v != 0 {
			return v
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
		Provider:           c.v.GetString("ai.Provider"),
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
		URL:                unquoteString(aiURL),
		URLs:               c.v.GetStringMapString("ai.URLs"),
		ServiceAccountFile: expandHomePath(unquoteString(serviceAccountFile)),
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

	return &RuntimeConfig{
		GlobalConfig: GlobalConfig{
			Bind: c.v.GetString("bind"),

			Debug:                    c.v.GetBool("debug"),
			Trace:                    c.v.GetBool("trace"),
			Gops:                     c.v.GetBool("gops"),
			Profiling:                c.v.GetBool("profiling"),
			ProfilingBind:            c.v.GetString("profilingbind"),
			ProfilingSummaryInterval: c.v.GetDuration("ProfilingSummaryInterval"),

			TLSBind: c.v.GetString("tlsbind"),
			TLSDir:  expandHomePath(c.v.GetString("tlsdir")),
			TLSKey:  expandHomePath(c.v.GetString("tlskey")),
			TLSCert: expandHomePath(c.v.GetString("tlscert")),

			HandshakeTimeout: c.v.GetInt("HandshakeTimeout"),
			ClientTimeout:    c.v.GetInt("ClientTimeout"),

			PasteBufferTimeout: c.v.GetInt("PasteBufferTimeout"),

			HardLineSplit: c.v.GetBool("HardLineSplit"),
			MaxLineLength: c.v.GetInt("MaxLineLength"),

			EnableTyping:      c.v.GetBool("EnableTyping"),
			DisableSendTyping: c.v.GetBool("DisableSendTyping"),
			ServerTime:        c.v.GetBool("ServerTime"),

			AwayCooldown:       c.v.GetDuration("AwayCooldown"),
			SyncAwayStatus:     c.v.GetBool("SyncAwayStatus"),
			ShortenThreadID:    c.v.GetInt("ShortenThreadID"),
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
			HistoryMaxPerChannel: c.v.GetInt("signal.HistoryMaxPerChannel"),
		},

		WhatsApp: WhatsAppConfig{
			Bridge:       waBridge,
			Formatter:    waFormatter,
			SharedConfig: c.buildSharedConfig("whatsapp"),

			StateSaveFile:        expandHomePath(c.v.GetString("whatsapp.StateSaveFile")),
			DefaultAccount:       c.v.GetString("whatsapp.DefaultAccount"),
			DeviceName:           c.v.GetString("whatsapp.DeviceName"),
			SendReadReceipts:     c.v.GetBool("whatsapp.SendReadReceipts"),
			HistoryMaxPerChannel: c.v.GetInt("whatsapp.HistoryMaxPerChannel"),
		},

		Mastodon: MastodonConfig{
			Bridge:    mdBridge,
			Formatter: mdFormatter,

			DefaultServer:         mdDefaultServer,
			SkipTLSVerify:         c.v.GetBool("mastodon.SkipTLSVerify"),
			DisconnectNoticeGrace: c.v.GetDuration(c.key(sectionMastodon, "DisconnectNoticeGrace")),

			ClientID:     c.v.GetString("mastodon.clientid"),
			ClientSecret: c.v.GetString("mastodon.clientsecret"),
			AccessToken:  c.v.GetString("mastodon.accesstoken"),
		},
	}
}

func (c *Config) AI() *AIConfig {
	return &c.Current().AI
}

func (c *Config) Media() *MediaConfig {
	return &c.Current().Media
}

func (c *Config) Current() *RuntimeConfig {
	return c.current.Load()
}

func (c *Config) Mattermost() *MattermostConfig {
	return &c.Current().Mattermost
}

func (c *Config) Slack() *SlackConfig {
	return &c.Current().Slack
}

func (c *Config) Matrix() *MatrixConfig {
	return &c.Current().Matrix
}

func (c *Config) MSTeams() *MSTeamsConfig {
	return &c.Current().MSTeams
}

func (c *Config) GoogleChat() *GoogleChatConfig {
	return &c.Current().GoogleChat
}

func (c *Config) RocketChat() *RocketChatConfig {
	return &c.Current().RocketChat
}

func (c *Config) Signal() *SignalConfig {
	return &c.Current().Signal
}

func (c *Config) WhatsApp() *WhatsAppConfig {
	return &c.Current().WhatsApp
}

func (c *Config) Mastodon() *MastodonConfig {
	return &c.Current().Mastodon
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

func Load(cfgfile string, flags *pflag.FlagSet) (*Config, error) {
	v := viper.New()
	v.SetConfigFile(cfgfile)

	v.SetEnvPrefix("matterircd")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
	// use environment variables
	v.AutomaticEnv()

	// Bind snake_case env aliases for multi-word [media] keys so they override
	// PascalCase TOML keys under standard Viper env-over-config precedence.
	_ = v.BindEnv("media.BaseURL", "MATTERIRCD_MEDIA_BASE_URL", "MATTERIRCD_MEDIA_BASEURL")
	_ = v.BindEnv("media.MaxSize", "MATTERIRCD_MEDIA_MAX_SIZE", "MATTERIRCD_MEDIA_MAXSIZE")
	_ = v.BindEnv("media.MaxCacheEntries", "MATTERIRCD_MEDIA_MAX_CACHE_ENTRIES", "MATTERIRCD_MEDIA_MAXCACHEENTRIES")
	_ = v.BindEnv("media.MaxCacheBytes", "MATTERIRCD_MEDIA_MAX_CACHE_BYTES", "MATTERIRCD_MEDIA_MAXCACHEBYTES")
	_ = v.BindEnv("media.TLSCert", "MATTERIRCD_MEDIA_TLS_CERT", "MATTERIRCD_MEDIA_TLSCERT")
	_ = v.BindEnv("media.TLSKey", "MATTERIRCD_MEDIA_TLS_KEY", "MATTERIRCD_MEDIA_TLSKEY")

	setDefaults(v)

	c := &Config{
		v:       v,
		cfgFile: cfgfile,
	}

	err := c.v.BindPFlags(flags)
	if err != nil {
		return nil, err
	}

	_, err = os.Stat(cfgfile)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("unable to access config file %q: %w", cfgfile, err)
		}

		err = c.publishRuntimeConfig()
		if err != nil {
			return nil, err
		}

		return c, nil
	}

	err = c.Reload()
	if err != nil {
		return nil, fmt.Errorf("error reading config file: %w", err)
	}

	c.watch()

	return c, nil
}

func (c *Config) publishRuntimeConfig() error {
	c.warnConfigOptions()

	runtimeCfg := c.buildRuntimeCfg()

	err := validate(runtimeCfg)
	if err != nil {
		return err
	}

	c.current.Store(runtimeCfg)

	return nil
}

// RegisterReloadHook allows other packages to execute logic when the config file changes.
//
// The returned function unregisters the hook again. A hook keeps everything it
// references alive, so hooks of things with a limited lifetime (like a login
// session) must be unregistered when that lifetime ends.
func (c *Config) RegisterReloadHook(hook func(rc *RuntimeConfig)) func() {
	c.hooksMu.Lock()
	defer c.hooksMu.Unlock()

	id := c.nextReloadHook
	c.nextReloadHook++
	c.reloadHooks = append(c.reloadHooks, reloadHook{id: id, fn: hook})

	var once sync.Once

	return func() {
		once.Do(func() {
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
	c.reloadMu.Lock()

	// If the atomic pointer is currently nil, this is the initial startup load
	isFirstLoad := c.Current() == nil

	err := c.v.ReadInConfig()
	if err != nil {
		c.reloadMu.Unlock()
		return err
	}

	err = c.applyIncludeConfigs()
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

	// Serialize hook delivery and skip stale generations so concurrent reloads
	// can never invoke hooks out of order with an older RuntimeConfig.
	c.hookRunMu.Lock()
	defer c.hookRunMu.Unlock()

	curGen := c.reloadGen.Load()
	if curGen <= c.lastNotifiedGen {
		return nil
	}

	c.lastNotifiedGen = curGen

	// Run hooks from a snapshot without holding hooksMu: a hook is allowed to
	// (un)register hooks itself.
	c.hooksMu.RLock()
	hooks := c.reloadHooks
	c.hooksMu.RUnlock()

	rc := c.Current()
	for _, hook := range hooks {
		hook.fn(rc)
	}

	return nil
}

func getIncludePaths(raw any) []string {
	switch v := raw.(type) {
	case string:
		if s := strings.TrimSpace(v); s != "" {
			return []string{s}
		}
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}

		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if str, ok := item.(string); ok {
				if s := strings.TrimSpace(str); s != "" {
					out = append(out, s)
				}
			}
		}

		return out
	}

	return nil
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
	sections := [...]string{
		"",
		"ai",
		"media",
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

	for _, section := range sections {
		key := "IncludeConfig"
		aliasKey := "include_config"

		if section != "" {
			key = section + ".IncludeConfig"
			aliasKey = section + ".include_config"
		}

		raw := c.v.Get(key)
		if raw == nil {
			raw = c.v.Get(aliasKey)
		}

		for _, incPath := range getIncludePaths(raw) {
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

func validate(runtimeCfg *RuntimeConfig) error {
	return nil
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

	if realDir := filepath.Dir(realConfigFile); realDir != configDir {
		_ = watcher.Add(realDir)
	}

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

	return (eventFile == configFile || eventFile == *realConfigFile) && event.Op&writeOrCreateMask != 0, "", ""
}

func updateWatchedSymlinkDir(watcher *fsnotify.Watcher, configDir, oldRealDir, newRealDir string) {
	if newRealDir == "" || newRealDir == oldRealDir {
		return
	}

	if oldRealDir != "" && oldRealDir != configDir {
		_ = watcher.Remove(oldRealDir)
	}

	if newRealDir != configDir {
		_ = watcher.Add(newRealDir)
	}
}

func (c *Config) runWatchLoop(watcher *fsnotify.Watcher, configFile, realConfigFile string) {
	defer watcher.Close()

	configDir := filepath.Dir(configFile)

	var (
		mu    sync.Mutex
		timer *time.Timer
	)

	scheduleReload := func() {
		mu.Lock()
		defer mu.Unlock()

		if timer != nil {
			timer.Stop()
		}

		timer = time.AfterFunc(500*time.Millisecond, func() {
			err := c.Reload()
			if err != nil {
				if l := getLogger(); l != nil {
					l.WithError(err).Error("config reload failed")
				}
			}
		})
	}

	for {
		select {
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}

			reload, oldRealDir, newRealDir := shouldReloadForWatchEvent(event, configFile, &realConfigFile)
			updateWatchedSymlinkDir(watcher, configDir, oldRealDir, newRealDir)

			if reload {
				scheduleReload()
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
