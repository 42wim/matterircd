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
	logger   *logrus.Entry
	LogLevel string

	UserAgent string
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

	AI AIConfig

	Mattermost MattermostConfig
	Slack      SlackConfig
	Mastodon   MastodonConfig
	Matrix     MatrixConfig
	MSTeams    MSTeamsConfig
	GoogleChat GoogleChatConfig
	RocketChat RocketChatConfig
	Signal     SignalConfig
	WhatsApp   WhatsAppConfig
}

type GlobalConfig struct {
	Bind string

	Debug         bool
	Trace         bool
	Gops          bool
	Profiling     bool
	ProfilingBind string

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
	DefaultDMOfflineThreshold time.Duration

	HideReplies      bool
	ShortenRepliesTo int

	MessageAttachmentShortFieldMaxLineLength int
	MessageAttachmentOmitFieldTitles         bool

	LastViewedSaveFile string
	PreferNickname     bool

	ClientLogLevel       string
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

	DefaultServer string
	SkipTLSVerify bool

	ClientID     string
	ClientSecret string
	AccessToken  string
}

func (c *Config) buildBridgeConfig(section string) BridgeConfig {
	shortenThreadID := c.v.GetInt("ShortenThreadID")
	if c.v.IsSet(section + ".ShortenThreadID") {
		shortenThreadID = c.v.GetInt(section + ".ShortenThreadID")
	}

	threadContextColor := c.v.GetString("ThreadContextColor")
	if c.v.IsSet(section + ".ThreadContextColor") {
		threadContextColor = c.v.GetString(section + ".ThreadContextColor")
	}

	hideThreadIDPrefix := c.v.GetBool("HideThreadIDPrefix")
	if c.v.IsSet(section + ".HideThreadIDPrefix") {
		hideThreadIDPrefix = c.v.GetBool(section + ".HideThreadIDPrefix")
	}

	return BridgeConfig{
		Disable:  c.v.GetBool(section + ".Disable"),
		Restrict: append([]string(nil), c.v.GetStringSlice(section+".Restrict")...),

		JoinOnly:    append([]string(nil), c.v.GetStringSlice(section+".JoinOnly")...),
		JoinExclude: append([]string(nil), c.v.GetStringSlice(section+".JoinExclude")...),
		JoinInclude: append([]string(nil), c.v.GetStringSlice(section+".JoinInclude")...),
		JoinDM:      c.v.GetBool(section + ".JoinDM"),

		ShowJoinPart:   c.v.GetBool(section + ".ShowJoinPart"),
		ShowOnlyJoined: c.v.GetBool(section + ".ShowOnlyJoined"),
		PartFake:       c.v.GetBool(section + ".PartFake"),
		DisableAway:    c.v.GetBool(section + ".DisableAway"),

		PrefixContext:      c.v.GetBool(section + ".PrefixContext"),
		SuffixContext:      c.v.GetBool(section + ".SuffixContext"),
		ShowContextMulti:   c.v.GetBool(section + ".ShowContextMulti"),
		ThreadContext:      c.v.GetString(section + ".ThreadContext"),
		ThreadContextColor: threadContextColor,
		ShortenThreadID:    shortenThreadID,
		HideThreadIDPrefix: hideThreadIDPrefix,
		ReplyPrefix:        c.v.GetString(section + ".ReplyPrefix"),

		QuoteThreaded: c.v.GetBool(section + ".QuoteThreaded"),
		QuoteAuthor:   c.v.GetString(section + ".QuoteAuthor"),

		DirectoryURL: c.v.GetString(section + ".DirectoryURL"),
	}
}

const (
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

func (c *Config) buildSharedConfig(section string) SharedConfig {
	disableAutoView := c.v.GetBool(section + ".DisableAutoView")

	var antiIdle bool

	switch {
	case c.v.IsSet(section + ".AntiIdle"):
		antiIdle = c.v.GetBool(section + ".AntiIdle")
	case section == "mattermost":
		antiIdle = !disableAutoView || c.v.GetBool(section+".ForceAntiIdle")
	}

	clientLogLevel := c.v.GetString(section + ".ClientLogLevel")
	if clientLogLevel == "" {
		if legacyKey := legacyClientLogLevelKey(section); legacyKey != "" {
			clientLogLevel = c.v.GetString(legacyKey)
		}
	}

	return SharedConfig{
		CollapseScrollback: c.v.GetBool(section + ".CollapseScrollback"),

		ShowOwnReactions: c.v.GetBool(section + ".ShowOwnReactions"),

		HideReactions: c.v.GetBool(section + ".HideReactions"),

		DisableShowOwnModified: c.v.GetBool(section + ".DisableShowOwnModified"),

		ShowMentions:            c.v.GetBool(section + ".ShowMentions"),
		HighlightRepliedThreads: c.v.GetString(section + ".HighlightRepliedThreads"),
		RepliedThreadsCacheSize: c.v.GetInt(section + ".RepliedThreadsCacheSize"),

		DisableDefaultMentions: c.v.GetBool(section + ".DisableDefaultMentions"),

		DisableAutoView:  disableAutoView,
		AntiIdle:         antiIdle,
		AntiIdleInterval: c.v.GetInt(section + ".AntiIdleInterval"),
		ReplayStrategy:   c.v.GetString(section + ".ReplayStrategy"),
		EnableLazyJoin:   c.v.GetBool(section + ".EnableLazyJoin"),
		LazyJoinExclude:  append([]string(nil), c.v.GetStringSlice(section+".LazyJoinExclude")...),
		ReplayExclude:    append([]string(nil), c.v.GetStringSlice(section+".ReplayExclude")...),

		JoinReplayDuration:        c.v.GetDuration(section + ".JoinReplayDuration"),
		MaxReplayDuration:         c.v.GetDuration(section + ".MaxReplayDuration"),
		LazyJoinDuration:          c.v.GetDuration(section + ".LazyJoinDuration"),
		HeavySyncThreshold:        c.v.GetDuration(section + ".HeavySyncThreshold"),
		DefaultDMOfflineThreshold: c.v.GetDuration(section + ".DefaultDMOfflineThreshold"),

		HideReplies:      c.v.GetBool(section + ".HideReplies"),
		ShortenRepliesTo: c.v.GetInt(section + ".ShortenRepliesTo"),

		MessageAttachmentShortFieldMaxLineLength: c.v.GetInt(section + ".MessageAttachmentShortFieldMaxLineLength"),
		MessageAttachmentOmitFieldTitles:         c.v.GetBool(section + ".MessageAttachmentOmitFieldTitles"),

		LastViewedSaveFile: expandHomePath(c.v.GetString(section + ".LastViewedSaveFile")),
		PreferNickname:     c.v.GetBool(section + ".PreferNickname"),

		ClientLogLevel:       clientLogLevel,
		SkipTLSVerify:        c.v.GetBool(section + ".SkipTLSVerify"),
		ForceSyncOnReconnect: c.v.GetBool(section + ".ForceSyncOnReconnect"),
	}
}

func (c *Config) buildFormatterConfig(section string) FormatterConfig {
	return FormatterConfig{
		DisableEmoji: c.v.GetBool(section + ".DisableEmoji"),
		CustomEmoji:  parseCustomEmoji(c.v.GetStringSlice(section + ".CustomEmoji")),

		DisableMarkdown:           c.v.GetBool(section + ".DisableMarkdown"),
		DisableMarkdownBlockQuote: c.v.GetBool(section + ".DisableMarkdownBlockQuote"),
		MarkdownBlockQuoteChar:    unquoteString(c.v.GetString(section + ".MarkdownBlockQuoteChar")),
		MarkdownInlineCode:        unquoteString(c.v.GetString(section + ".MarkdownInlineCode")),
		MarkdownLinkText:          unquoteString(c.v.GetString(section + ".MarkdownLinkText")),
		MarkdownLinkURL:           unquoteString(c.v.GetString(section + ".MarkdownLinkURL")),

		DisableCodeBlockPrefix: c.v.GetBool(section + ".DisableCodeBlockPrefix"),
		CodeBlockPrefix:        unquoteString(c.v.GetString(section + ".CodeBlockPrefix")),
		CodeBlockSeparator:     unquoteString(c.v.GetString(section + ".CodeBlockSeparator")),
		SyntaxHighlighting:     c.v.GetString(section + ".SyntaxHighlighting"),

		Unicode: c.v.GetBool(section + ".Unicode"),

		EnableIRCHexColors: c.v.GetBool(section + ".EnableIRCHexColors"),
		EnableFontColors:   c.v.GetBool(section + ".EnableFontColors"),

		PreserveNewLines: c.v.GetString(section + ".PreserveNewLines"),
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

	mmBridge := c.buildBridgeConfig("mattermost")
	slBridge := c.buildBridgeConfig("slack")
	mdBridge := c.buildBridgeConfig("mastodon")
	mxBridge := c.buildBridgeConfig("matrix")
	mtBridge := c.buildBridgeConfig("msteams")
	gcBridge := c.buildBridgeConfig("googlechat")
	rcBridge := c.buildBridgeConfig("rocketchat")
	sgBridge := c.buildBridgeConfig("signal")
	waBridge := c.buildBridgeConfig("whatsapp")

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

	return &RuntimeConfig{
		GlobalConfig: GlobalConfig{
			Bind: c.v.GetString("bind"),

			Debug:         c.v.GetBool("debug"),
			Trace:         c.v.GetBool("trace"),
			Gops:          c.v.GetBool("gops"),
			Profiling:     c.v.GetBool("profiling"),
			ProfilingBind: c.v.GetString("profilingbind"),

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
			ThreadContextColor: c.v.GetString("ThreadContextColor"),
		},

		AI: aiCfg,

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

			DefaultServer: mdDefaultServer,
			SkipTLSVerify: c.v.GetBool("mastodon.SkipTLSVerify"),

			ClientID:     c.v.GetString("mastodon.clientid"),
			ClientSecret: c.v.GetString("mastodon.clientsecret"),
			AccessToken:  c.v.GetString("mastodon.accesstoken"),
		},
	}
}

func (c *Config) AI() *AIConfig {
	return &c.Current().AI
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
	v.SetDefault("ThreadContextColor", "off")

	v.SetDefault("matrix.ReplaceColonChar", "[]")
	v.SetDefault("msteams.AccountType", "auto")
	v.SetDefault("googlechat.AccountType", "auto")
	v.SetDefault("signal.DeviceName", "matterircd")
	v.SetDefault("signal.HistoryMaxPerChannel", 200)
	v.SetDefault("whatsapp.DeviceName", "matterircd")
	v.SetDefault("whatsapp.HistoryMaxPerChannel", 200)

	sharedSections := []string{"mattermost", "slack", "matrix", "msteams", "googlechat", "rocketchat", "signal", "whatsapp"}
	for _, section := range sharedSections {
		v.SetDefault(section+".AntiIdleInterval", 180)
		v.SetDefault(section+".ReplayStrategy", "hybrid")
		v.SetDefault(section+".JoinReplayDuration", "15m")
		v.SetDefault(section+".MaxReplayDuration", "744h")
		v.SetDefault(section+".LazyJoinDuration", "504h")
		v.SetDefault(section+".HeavySyncThreshold", "15m")
		v.SetDefault(section+".DefaultDMOfflineThreshold", "24h")
		v.SetDefault(section+".MessageAttachmentShortFieldMaxLineLength", 100)
	}

	allSections := append([]string{"mastodon"}, sharedSections...)
	for _, section := range allSections {
		v.SetDefault(section+".HighlightRepliedThreads", "off")
		v.SetDefault(section+".RepliedThreadsCacheSize", 100)
		v.SetDefault(section+".QuoteThreaded", section != "googlechat")
		v.SetDefault(section+".QuoteAuthor", "displayname")
		v.SetDefault(section+".MarkdownLinkText", "\x1f")
		v.SetDefault(section+".PreserveNewLines", "all")
	}
}

func Load(cfgfile string, flags *pflag.FlagSet) (*Config, error) {
	v := viper.New()
	v.SetConfigFile(cfgfile)

	v.SetEnvPrefix("matterircd")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
	// use environment variables
	v.AutomaticEnv()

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
	if !isFirstLoad && logger != nil {
		logger.Info("configuration reloaded")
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
	logger = l
}

func SetLogLevel(level logrus.Level) {
	if logger != nil {
		logger.Logger.SetLevel(level)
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
		if logger != nil {
			logger.WithError(err).Error("config watcher init failed")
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

		if logger != nil {
			logger.WithError(err).Error("config watcher failed to watch directory")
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
			if err != nil && logger != nil {
				logger.WithError(err).Error("config reload failed")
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

			if logger != nil {
				logger.WithError(err).Error("config watcher error")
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
