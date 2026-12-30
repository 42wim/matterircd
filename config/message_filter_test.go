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

	assert.NotContains(t, logBuf.String(), "MessageFilter")

	rc := cfg.Current()

	// [bridge] overrides [common] and applies to all inheriting protocols.
	for _, bc := range []*BridgeConfig{
		&rc.Mattermost.Bridge, &rc.MSTeams.Bridge, &rc.GoogleChat.Bridge,
		&rc.RocketChat.Bridge, &rc.Signal.Bridge, &rc.WhatsApp.Bridge, &rc.Mastodon.Bridge,
	} {
		assert.True(t, bc.HasMessageFilters())
		assert.True(t, bc.MatchesMessageFilter(false, []string{"#is-flux-notifications"}, []string{"is-flux-bot"}, "fatal: connection is shut down cleanly"))
		assert.True(t, bc.MatchesMessageFilter(false, []string{"~IS-FLUX-NOTIFICATIONS"}, []string{"IS-FLUX-BOT"}, "canceled while waiting for connection (Client.Timeout exceeded)"))
		assert.False(t, bc.MatchesMessageFilter(false, []string{"#is-flux-notifications"}, []string{"is-flux-bot"}, "CONNECTION IS SHUT DOWN"))
		assert.False(t, bc.MatchesMessageFilter(false, []string{"#common-noise"}, []string{"common-bot"}, "common-drop"))
		assert.False(t, bc.MatchesMessageFilter(true, []string{"#is-flux-notifications"}, []string{"is-flux-bot"}, "connection is shut down"))
	}

	// Explicit empty list clears inherited rules; protocol-specific table replaces them.
	assert.False(t, rc.Matrix.Bridge.HasMessageFilters())
	assert.False(t, rc.Slack.Bridge.MatchesMessageFilter(false, []string{"#is-flux-notifications"}, []string{"is-flux-bot"}, "connection is shut down"))
	assert.True(t, rc.Slack.Bridge.MatchesMessageFilter(false, []string{"ci-alerts"}, []string{"slack-bot"}, "read tcp: I/O TIMEOUT"))
	assert.True(t, rc.Slack.Bridge.MatchesMessageFilter(false, []string{"#random"}, []string{"health-bot"}, "Healthcheck PASS"))
	assert.True(t, rc.Slack.Bridge.MatchesMessageFilter(true, nil, []string{"health-bot"}, "healthcheck ok"))
	assert.False(t, rc.Slack.Bridge.MatchesMessageFilter(true, nil, []string{"health-bot"}, "healthcheck fail"))

	// Live reload updates and clears rules cleanly.
	writeTestFile(t, cfgPath, "[[mattermost.MessageFilter]]\nChannel = \"*\"\nUser = \"*\"\nMatch = \"reloaded-noise\"\n")

	err := cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	rc = cfg.Current()
	assert.False(t, rc.Slack.Bridge.HasMessageFilters())
	assert.True(t, rc.Mattermost.Bridge.MatchesMessageFilter(false, []string{"#any"}, []string{"anyone"}, "prefix reloaded-noise suffix"))
	assert.True(t, rc.Mattermost.Bridge.MatchesMessageFilter(true, nil, []string{"anyone"}, "reloaded-noise"))
	assert.False(t, rc.Mattermost.Bridge.MatchesMessageFilter(false, []string{"#is-flux-notifications"}, []string{"is-flux-bot"}, "connection is shut down"))
}

func TestMessageFilterMatchingIncludeAndWarnings(t *testing.T) {
	t.Run("matching semantics and Unicode", func(t *testing.T) {
		logBuf := captureConfigLogs(t)
		cfg, _ := loadTestTOML(t, `[mattermost]
MessageFilter = [
  { Channel = "#ops", User = "mute-bot", Match = "*" },
  { Channel = "#ops", User = "regex-star", Match = "\\*", Regex = true },
  { Channel = "#ops", User = "*", Match = "Überprüfung", IgnoreCase = true },
  { Channel = "!RoomID:example.org", User = "@bot:example.org", Match = "<h1>504 Gateway Time-out</h1>" },
  { Channel = "#ops", User = "alt-bot", Match = "alpha|beta", Regex = true, IgnoreCase = true },
]
`)

		assert.NotContains(t, logBuf.String(), "MessageFilter")

		bc := &cfg.Current().Mattermost.Bridge
		assert.True(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"mute-bot"}, ""))
		assert.False(t, bc.MatchesMessageFilter(false, []string{"#other"}, []string{"mute-bot"}, "anything"))
		assert.True(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"regex-star"}, "a * b"))
		assert.False(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"regex-star"}, "no star"))
		assert.True(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"alice"}, "System überprüfung abgeschlossen"))
		assert.True(t, bc.MatchesMessageFilter(false, []string{"!roomid:example.org"}, []string{"@BOT:example.org"}, "upstream <h1>504 Gateway Time-out</h1>"))
		assert.True(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"alt-bot"}, "BETA release"))
		assert.False(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"alt-bot"}, "gamma release"))
		assert.True(t, bc.MatchesAnyChannelFilterUserAndText([]string{"mute-bot"}, "hello"))
		assert.False(t, bc.MatchesAnyChannelFilterUserAndText([]string{"nobody"}, "hello"))
	})

	t.Run("IncludeConfig", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, "mm-filters.toml"), "[[MessageFilter]]\nChannel = \"#is-flux-notifications\"\nUser = \"is-flux-bot\"\nMatch = \"connection is shut down\"\n")

		mainCfg := filepath.Join(dir, "matterircd.toml")
		writeTestFile(t, mainCfg, "[mattermost]\nIncludeConfig = \"mm-filters.toml\"\n")

		cfg, err := Load(mainCfg, pflag.NewFlagSet("test", pflag.ContinueOnError))
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(cfg.Close)

		assert.True(t, cfg.Current().Mattermost.Bridge.MatchesMessageFilter(false, []string{"#is-flux-notifications"}, []string{"is-flux-bot"}, "connection is shut down"))
		assert.False(t, cfg.Current().Slack.Bridge.HasMessageFilters())
	})

	t.Run("warnings invalid rules and literal fallback", func(t *testing.T) {
		logBuf := captureConfigLogs(t)
		cfg, _ := loadTestTOML(t, `[bridge]
MessageFilter = [
  { Channel = "#ops", User = "bot", Match = "bad-flag", IgnoreCase = "yes" },
  { Channel = "#ops", User = "bot" },
  { Channel = "#", User = "bot", Match = "x" },
  { Channel = "#ops", User = "bot", Match = "[unclosed", Regex = true },
  { Channel = "#ops", User = "bot", Match = "foo)(bar", Regex = true, IgnoreCase = true },
  { Channel = "#ops", User = "bot", Match = "valid", UnknownField = true },
]
`)

		logs := logBuf.String()
		assert.Equal(t, 1, strings.Count(logs, "bridge.MessageFilter: rule #1: IgnoreCase must be a boolean"))
		assert.Equal(t, 1, strings.Count(logs, "bridge.MessageFilter: rule #2: Channel, User, and Match must all be non-empty"))
		assert.Equal(t, 1, strings.Count(logs, "bridge.MessageFilter: rule #3: Channel"))
		assert.Equal(t, 1, strings.Count(logs, "bridge.MessageFilter: rule #4: invalid regex"))
		assert.Equal(t, 1, strings.Count(logs, "bridge.MessageFilter: rule #5: invalid regex"))
		assert.Equal(t, 1, strings.Count(logs, "bridge.MessageFilter: rule #6: ignoring unknown field"))

		bc := &cfg.Current().Mattermost.Bridge
		assert.True(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"bot"}, "this is valid"))
		assert.False(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"bot"}, "foobar"))
		assert.False(t, bc.MatchesMessageFilter(false, []string{"#ops"}, []string{"bot"}, "bad-flag"))

		var nilCfg *BridgeConfig
		assert.False(t, nilCfg.HasMessageFilters())
		assert.False(t, nilCfg.MatchesMessageFilter(false, []string{"#ops"}, []string{"bot"}, "valid"))
		assert.False(t, nilCfg.MatchesAnyChannelFilterUserAndText([]string{"bot"}, "valid"))

		literal := &BridgeConfig{MessageFilter: []MessageFilterRule{{Channel: "#Ops", User: "AlertBot", Match: "timeout", IgnoreCase: true}}}
		assert.True(t, literal.HasMessageFilters())
		assert.True(t, literal.MatchesMessageFilter(false, []string{"ops"}, []string{"alertbot"}, "I/O TIMEOUT"))
		assert.False(t, literal.MatchesMessageFilter(true, nil, []string{"alertbot"}, "I/O TIMEOUT"))
	})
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
	users := []string{"is-flux-bot", "u-bot"}

	assert.Zero(t, testing.AllocsPerRun(100, func() {
		if !bc.MatchesMessageFilter(false, chans, users, "rpc error: connection is shut down cleanly") {
			t.Fatal("expected literal match")
		}
	}))
	assert.Zero(t, testing.AllocsPerRun(100, func() {
		if !bc.MatchesMessageFilter(false, chans, users, "🚨 rpc error: iI/O TIMEOUT while dialing") {
			t.Fatal("expected ignore-case ASCII match")
		}
	}))
	assert.Zero(t, testing.AllocsPerRun(100, func() {
		if bc.MatchesMessageFilter(false, chans, users, "short") {
			t.Fatal("expected short miss")
		}
	}))
	assert.Zero(t, testing.AllocsPerRun(100, func() {
		if bc.MatchesMessageFilter(false, chans, []string{"alice", "u-alice"}, "normal conversation") {
			t.Fatal("expected miss")
		}
	}))
}
