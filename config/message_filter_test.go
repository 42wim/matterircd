package config

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func TestMessageFilterInheritanceOverridesAndReload(t *testing.T) {
	logBuf := captureConfigLogs(t)
	cfg, cfgPath := loadTestTOML(t, `[common]
MessageFilter = [
  { Channel = "#common-noise", User = "common-bot", Match = "common-drop" },
]

[bridge]
MessageFilter = [
  { Channel = " #Is-Flux-Notifications ", User = " Is-Flux-Bot ", Match = "connection is shut down" },
  { Channel = "#is-flux-notifications", User = "is-flux-bot", Match = "canceled while waiting for connection (Client.Timeout" },
]

[matrix]
MessageFilter = []

[[slack.MessageFilter]]
Channel = "#ci-alerts"
User = "slack-bot"
Match = "i/o timeout"
IgnoreCase = true

[[slack.MessageFilter]]
Channel = "*"
User = "health-bot"
Match = "^healthcheck (ok|pass)$"
Regex = true
IgnoreCase = true
`)

	assert.Empty(t, logBuf.String())

	rc := cfg.Current()

	// [bridge] overrides [common] and applies to all inheriting protocols.
	for _, bc := range []*BridgeConfig{
		&rc.Mattermost.Bridge,
		&rc.MSTeams.Bridge,
		&rc.GoogleChat.Bridge,
		&rc.RocketChat.Bridge,
		&rc.Signal.Bridge,
		&rc.WhatsApp.Bridge,
		&rc.Mastodon.Bridge,
	} {
		assert.True(t, bc.HasMessageFilters())
		assert.True(t, bc.HasChannelScopedMessageFilters())
		assert.True(t, bc.MatchesMessageFilter(false, []string{"#is-flux-notifications"}, []string{"is-flux-bot"}, "fatal: connection is shut down cleanly"))
		assert.True(t, bc.MatchesMessageFilter(false, []string{"~IS-FLUX-NOTIFICATIONS"}, []string{"IS-FLUX-BOT"}, "canceled while waiting for connection (Client.Timeout exceeded)"))
		// Case-sensitive by default.
		assert.False(t, bc.MatchesMessageFilter(false, []string{"#is-flux-notifications"}, []string{"is-flux-bot"}, "CONNECTION IS SHUT DOWN"))
		// [common] rule was replaced by [bridge].
		assert.False(t, bc.MatchesMessageFilter(false, []string{"#common-noise"}, []string{"common-bot"}, "common-drop"))
		// Channel-specific rule never matches DMs.
		assert.False(t, bc.MatchesMessageFilter(true, []string{"#is-flux-notifications"}, []string{"is-flux-bot"}, "connection is shut down"))
	}

	// Explicit empty list in [matrix] clears inherited rules.
	assert.False(t, rc.Matrix.Bridge.HasMessageFilters())
	assert.False(t, rc.Matrix.Bridge.HasChannelScopedMessageFilters())
	assert.False(t, rc.Matrix.Bridge.MatchesMessageFilter(false, []string{"#is-flux-notifications"}, []string{"is-flux-bot"}, "connection is shut down"))

	// Protocol-specific array-of-tables replaces [bridge] rules.
	assert.True(t, rc.Slack.Bridge.HasMessageFilters())
	assert.False(t, rc.Slack.Bridge.MatchesMessageFilter(false, []string{"#is-flux-notifications"}, []string{"is-flux-bot"}, "connection is shut down"))
	assert.True(t, rc.Slack.Bridge.MatchesMessageFilter(false, []string{"ci-alerts"}, []string{"slack-bot"}, "read tcp: I/O TIMEOUT"))
	assert.True(t, rc.Slack.Bridge.MatchesMessageFilter(false, []string{"#random"}, []string{"health-bot"}, "Healthcheck PASS"))
	assert.True(t, rc.Slack.Bridge.MatchesMessageFilter(true, nil, []string{"health-bot"}, "healthcheck ok"))
	assert.False(t, rc.Slack.Bridge.MatchesMessageFilter(true, nil, []string{"health-bot"}, "healthcheck fail"))

	// Live reload updates and clears rules cleanly.
	writeTestFile(t, cfgPath, `[[mattermost.MessageFilter]]
Channel = "*"
User = "*"
Match = "reloaded-noise"
`)

	err := cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	rc = cfg.Current()
	assert.False(t, rc.Slack.Bridge.HasMessageFilters())
	assert.True(t, rc.Mattermost.Bridge.HasMessageFilters())
	assert.False(t, rc.Mattermost.Bridge.HasChannelScopedMessageFilters())
	assert.True(t, rc.Mattermost.Bridge.MatchesMessageFilter(false, []string{"#any"}, []string{"anyone"}, "prefix reloaded-noise suffix"))
	assert.True(t, rc.Mattermost.Bridge.MatchesMessageFilter(true, nil, []string{"anyone"}, "reloaded-noise"))
	assert.False(t, rc.Mattermost.Bridge.MatchesMessageFilter(false, []string{"#is-flux-notifications"}, []string{"is-flux-bot"}, "connection is shut down"))
}

func TestMessageFilterMatchingSemanticsAndUnicode(t *testing.T) {
	logBuf := captureConfigLogs(t)
	cfg, _ := loadTestTOML(t, `[[mattermost.MessageFilter]]
Channel = "#ops"
User = "mute-bot"
Match = "*"

[[mattermost.MessageFilter]]
Channel = "#ops"
User = "regex-star"
Match = "\\*"
Regex = true

[[mattermost.MessageFilter]]
Channel = "#ops"
User = "*"
Match = "Überprüfung"
IgnoreCase = true

[[mattermost.MessageFilter]]
Channel = "!RoomID:example.org"
User = "@bot:example.org"
Match = "<h1>504 Gateway Time-out</h1>"

[[mattermost.MessageFilter]]
Channel = "#ops"
User = "alt-bot"
Match = "alpha|beta"
Regex = true
IgnoreCase = true
`)

	assert.Empty(t, logBuf.String())

	bc := &cfg.Current().Mattermost.Bridge

	// Match = "*" (non-regex) matches any message text, including empty.
	assert.True(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"mute-bot"}, "anything at all"))
	assert.True(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"mute-bot"}, ""))
	assert.False(t, bc.MatchesMessageFilter(false, []string{"#other"}, []string{"mute-bot"}, "anything at all"))

	// Regex = true treats Match = "\*" as literal asterisk regex, not wildcard.
	assert.True(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"regex-star"}, "a * b"))
	assert.False(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"regex-star"}, "no star here"))

	// Non-ASCII IgnoreCase literal match uses Unicode case-folding.
	assert.True(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"alice"}, "System überprüfung abgeschlossen"))
	assert.True(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"alice"}, "ÜBERPRÜFUNG"))
	assert.False(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"alice"}, "normal text"))

	// Channel ID & Matrix MXID matching (case-insensitive) + HTML/punctuation literal match.
	assert.True(t, bc.MatchesMessageFilter(false, []string{"!roomid:example.org"}, []string{"bot[example.org]", "@BOT:example.org"}, "upstream <h1>504 Gateway Time-out</h1> error"))

	// Regex + IgnoreCase wraps alternation properly in (?i:...).
	assert.True(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"alt-bot"}, "BETA release"))
	assert.True(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"alt-bot"}, "ALPHA release"))
	assert.False(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"alt-bot"}, "gamma release"))

	// Pre-check helper matches channel-scoped user+text only.
	assert.True(t, bc.MatchesAnyChannelFilterUserAndText([]string{"mute-bot"}, "hello"))
	assert.False(t, bc.MatchesAnyChannelFilterUserAndText([]string{"nobody"}, "hello"))
}

func TestMessageFilterIncludeConfig(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "mm-filters.toml"), `[[MessageFilter]]
Channel = "#is-flux-notifications"
User = "is-flux-bot"
Match = "connection is shut down"
`)

	mainCfg := filepath.Join(dir, "matterircd.toml")
	writeTestFile(t, mainCfg, `[mattermost]
IncludeConfig = "mm-filters.toml"
`)

	cfg, err := Load(mainCfg, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	rc := cfg.Current()
	assert.True(t, rc.Mattermost.Bridge.HasMessageFilters())
	assert.True(t, rc.Mattermost.Bridge.MatchesMessageFilter(false, []string{"#is-flux-notifications"}, []string{"is-flux-bot"}, "connection is shut down"))
	assert.False(t, rc.Slack.Bridge.HasMessageFilters())
}

func TestMessageFilterWarningsAndInvalidRules(t *testing.T) {
	logBuf := captureConfigLogs(t)
	cfg, _ := loadTestTOML(t, `[bridge]
MessageFilter = [
  { Channel = "#ops", User = "bot", Match = "bad-flag", IgnoreCase = "yes" },
  { Channel = "#ops", User = "bot" },
  { Channel = "#", User = "bot", Match = "x" },
  { Channel = "#ops", User = "bot", Match = "[unclosed", Regex = true },
  { Channel = "#ops", User = "bot", Match = "valid", UnknownField = true },
]
`)

	logs := logBuf.String()

	// Inherited [bridge] warnings must be logged only once, not once per protocol,
	// and preserve exact 1-based TOML rule numbering even after an earlier parse error.
	assert.Equal(t, 1, strings.Count(logs, "bridge.MessageFilter: rule #1: IgnoreCase must be a boolean"))
	assert.Equal(t, 1, strings.Count(logs, "bridge.MessageFilter: rule #2: Channel, User, and Match must all be non-empty"))
	assert.Equal(t, 1, strings.Count(logs, "bridge.MessageFilter: rule #3: Channel"))
	assert.Equal(t, 1, strings.Count(logs, "normalizes to empty"))
	assert.Equal(t, 1, strings.Count(logs, "bridge.MessageFilter: rule #4: invalid regex"))
	assert.Equal(t, 1, strings.Count(logs, "bridge.MessageFilter: rule #5: ignoring unknown field"))

	// Only rule #4 survives validation and works normally.
	bc := &cfg.Current().Mattermost.Bridge
	assert.True(t, bc.HasMessageFilters())
	assert.True(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"bot"}, "this is valid"))
	assert.False(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"bot"}, "bad-flag"))

	// Nil receiver and struct-literal fallback (without buildBridgeConfig) are safe.
	var nilCfg *BridgeConfig
	assert.False(t, nilCfg.HasMessageFilters())
	assert.False(t, nilCfg.HasChannelScopedMessageFilters())
	assert.False(t, nilCfg.MatchesMessageFilter(false, []string{"#ops"}, []string{"bot"}, "valid"))
	assert.False(t, nilCfg.MatchesAnyChannelFilterUserAndText([]string{"bot"}, "valid"))

	literal := &BridgeConfig{
		MessageFilter: []MessageFilterRule{
			{Channel: "#Ops", User: "AlertBot", Match: "timeout", IgnoreCase: true},
		},
	}
	assert.True(t, literal.HasMessageFilters())
	assert.True(t, literal.HasChannelScopedMessageFilters())
	assert.True(t, literal.MatchesMessageFilter(false, []string{"ops"}, []string{"alertbot"}, "I/O TIMEOUT"))
	assert.False(t, literal.MatchesMessageFilter(true, nil, []string{"alertbot"}, "I/O TIMEOUT"))
}

func TestMessageFilterZeroAllocsHotPath(t *testing.T) {
	cfg, _ := loadTestTOML(t, `[mattermost]
MessageFilter = [
  { Channel = "#is-flux-notifications", User = "is-flux-bot", Match = "connection is shut down" },
  { Channel = "#is-flux-notifications", User = "is-flux-bot", Match = "i/o timeout", IgnoreCase = true },
  { Channel = "*", User = "health-bot", Match = "^ok$", Regex = true },
]
`)

	bc := &cfg.Current().Mattermost.Bridge
	chans := []string{"ch-123", "#is-flux-notifications"}
	users := []string{"is-flux-bot", "is-flux-bot", "u-bot"}

	allocsMatch := testing.AllocsPerRun(100, func() {
		if !bc.MatchesMessageFilter(false, chans, users, "rpc error: I/O TIMEOUT while dialing") {
			t.Fatal("expected match")
		}
	})
	assert.Zero(t, allocsMatch)

	allocsMiss := testing.AllocsPerRun(100, func() {
		if bc.MatchesMessageFilter(false, chans, []string{"alice", "u-alice"}, "normal conversation") {
			t.Fatal("expected miss")
		}
	})
	assert.Zero(t, allocsMiss)
}
