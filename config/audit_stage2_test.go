package config

import (
	goflag "flag"
	"math"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func TestWatchReloadThroughSymlinkedDirAlias(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	linkDir := filepath.Join(base, "link")

	err := os.MkdirAll(realDir, 0o755)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(realDir, linkDir)
	if err != nil {
		t.Fatal(err)
	}

	targetFile := filepath.Join(realDir, "prod.toml")
	writeTestFile(t, targetFile, "debug = false\n")

	// Symlink inside realDir pointing to prod.toml, accessed via symlinked directory linkDir.
	cfgSymlink := filepath.Join(linkDir, "matterircd.toml")

	err = os.Symlink("prod.toml", cfgSymlink)
	if err != nil {
		t.Fatal(err)
	}

	realConfigFile, err := filepath.EvalSymlinks(cfgSymlink)
	if err != nil {
		t.Fatal(err)
	}

	realConfigFile = filepath.Clean(realConfigFile)

	// Event emitted through the symlinked directory alias (/.../link/prod.toml)
	// must match realConfigFile (/.../real/prod.toml).
	reload, _, _ := shouldReloadForWatchEvent(
		fsnotify.Event{Name: filepath.Join(linkDir, "prod.toml"), Op: fsnotify.Write},
		cfgSymlink,
		&realConfigFile,
	)
	assert.True(t, reload)

	// Unrelated sibling file must not trigger a reload.
	reload, _, _ = shouldReloadForWatchEvent(
		fsnotify.Event{Name: filepath.Join(linkDir, "other.toml"), Op: fsnotify.Write},
		cfgSymlink,
		&realConfigFile,
	)
	assert.False(t, reload)

	// End-to-end live watch reload through the symlinked directory alias.
	cfg, err := Load(cfgSymlink, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfg.Close)

	assert.False(t, cfg.Current().Debug)

	writeTestFile(t, targetFile, "debug = true\n")

	assert.Eventually(t, func() bool {
		return cfg.Current().Debug
	}, 3*time.Second, 25*time.Millisecond)
}

func TestConfigCloseStopsWatcherAndPendingDebounce(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "matterircd.toml")
	writeTestFile(t, cfgPath, "MaxLineLength = 400\n")

	cfg, err := Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	var hookCalls atomic.Int32

	unreg := cfg.RegisterReloadHook(func(_ *RuntimeConfig) {
		hookCalls.Add(1)
	})
	defer unreg()

	// Trigger a file write, then immediately Close() before the 500ms debounce fires.
	writeTestFile(t, cfgPath, "MaxLineLength = 420\n")
	cfg.Close()
	cfg.Close() // idempotent

	time.Sleep(watchDebounceDelay + 150*time.Millisecond)
	assert.Equal(t, int32(0), hookCalls.Load(), "pending debounce reload must not fire after Close()")
	assert.Equal(t, 400, cfg.Current().MaxLineLength)
}

func TestUnregisteredHookSkippedMidReloadSnapshot(t *testing.T) {
	cfg, cfgPath := loadTestTOML(t, "MaxLineLength = 400\n")

	var (
		hook2Called atomic.Bool
		unreg2      func()
	)

	unreg1 := cfg.RegisterReloadHook(func(_ *RuntimeConfig) {
		if unreg2 != nil {
			unreg2()
		}
	})
	defer unreg1()

	unreg2 = cfg.RegisterReloadHook(func(_ *RuntimeConfig) {
		hook2Called.Store(true)
	})
	defer unreg2()

	writeTestFile(t, cfgPath, "MaxLineLength = 410\n")

	err := cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.False(t, hook2Called.Load(), "hook unregistered by an earlier hook must not run in the same reload snapshot")
}

func TestLoadMissingConfigDanglingSymlinkAndEnvInclude(t *testing.T) {
	dir := t.TempDir()
	missingPath := filepath.Join(dir, "does-not-exist.toml")

	// Explicit --conf CLI flag (wired via AddGoFlagSet just like main.go) pointing to a missing file fails fast.
	goFS := goflag.NewFlagSet("cli", goflag.ContinueOnError)
	goFS.String("conf", "matterircd.toml", "config file")

	explicitFlags := pflag.NewFlagSet("cli", pflag.ContinueOnError)
	explicitFlags.AddGoFlagSet(goFS)

	err := explicitFlags.Parse([]string{"--conf", missingPath})
	if err != nil {
		t.Fatal(err)
	}

	_, err = Load(missingPath, explicitFlags)
	if err == nil {
		t.Fatal("expected error when --conf explicitly points to a missing file")
	}

	// Unchanged default --conf pointing to a dangling symlink fails fast.
	dangling := filepath.Join(dir, "matterircd.toml")

	err = os.Symlink(filepath.Join(dir, "gone.toml"), dangling)
	if err != nil {
		t.Fatal(err)
	}

	defaultFlags := pflag.NewFlagSet("cli", pflag.ContinueOnError)
	defaultFlags.String("conf", dangling, "config file")

	_, err = Load(dangling, defaultFlags)
	if err == nil {
		t.Fatal("expected error for dangling symlink config file")
	}

	assert.Contains(t, err.Error(), "dangling symlink")

	// Unchanged default --conf genuinely absent succeeds with warning and still honors env IncludeConfig.
	logBuf := captureConfigLogs(t)
	incPath := filepath.Join(dir, "env-inc.toml")
	writeTestFile(t, incPath, "[ai]\nEnabled = true\nProvider = \"openai\"\n")
	t.Setenv("MATTERIRCD_INCLUDECONFIG", incPath)

	absentDefault := filepath.Join(dir, "absent.toml")
	absentFlags := pflag.NewFlagSet("cli", pflag.ContinueOnError)
	absentFlags.String("conf", absentDefault, "config file")

	cfg, err := Load(absentDefault, absentFlags)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfg.Close)

	assert.Contains(t, logBuf.String(), "starting with default configuration")
	assert.True(t, cfg.AI().Enabled)
	assert.Equal(t, "openai", cfg.AI().Provider)

	// Empty cfgfile ("") also loads defaults and env IncludeConfig cleanly,
	// and Reload() drops keys removed from the included file.
	writeTestFile(t, incPath, "[ai]\nEnabled = true\nOpenRouterToken = \"k1\"\n")

	emptyCfg, err := Load("", nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(emptyCfg.Close)

	assert.True(t, emptyCfg.AI().Enabled)
	assert.Equal(t, "k1", emptyCfg.AI().OpenRouterToken)

	writeTestFile(t, incPath, "[ai]\nEnabled = true\n")

	err = emptyCfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Empty(t, emptyCfg.AI().OpenRouterToken)
}

func TestAIEnvAndSnakeCaseIncludePrecedenceAndPaths(t *testing.T) {
	dir := t.TempDir()

	// Snake_case / alias keys in [ai] and [media] IncludeConfig override PascalCase main TOML keys.
	aiInc := filepath.Join(dir, "ai-override.toml")
	writeTestFile(t, aiInc, `
anthropic_token = "from-include-claude"
base_url = "https://inc.example.com/v1"
service_account_file = 'C:\temp\new\sa.json'
default_post_limit = 25
max_post_limit = 80
`)

	mediaInc := filepath.Join(dir, "media-override.toml")
	writeTestFile(t, mediaInc, "base_url = \"https://media-inc.example.com\"\nmax_size = \"12MB\"\n")

	mainCfg := filepath.Join(dir, "matterircd.toml")
	writeTestFile(t, mainCfg, `[ai]
Provider = "  claude  "
ClaudeToken = "from-main-claude"
URL = "https://main.example.com/v1"
DefaultPostLimit = 40
MaxPostLimit = 100
IncludeConfig = "ai-override.toml"

[media]
BaseURL = "https://media-main.example.com"
MaxSize = "50MB"
IncludeConfig = "media-override.toml"
`)

	cfg, err := Load(mainCfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfg.Close)

	assert.Equal(t, "claude", cfg.AI().Provider)
	assert.Equal(t, "from-include-claude", cfg.AI().ClaudeToken)
	assert.Equal(t, "https://inc.example.com/v1", cfg.AI().URL)
	assert.Equal(t, `C:\temp\new\sa.json`, cfg.AI().ServiceAccountFile)
	assert.Equal(t, 25, cfg.AI().DefaultPostLimit)
	assert.Equal(t, 80, cfg.AI().MaxPostLimit)
	assert.Equal(t, "https://media-inc.example.com", cfg.Media().BaseURL)
	assert.Equal(t, int64(12*1024*1024), cfg.Media().MaxSize)

	// Snake_case and alias [ai] env vars override PascalCase TOML and IncludeConfig keys.
	t.Setenv("MATTERIRCD_AI_ANTHROPIC_TOKEN", "from-env-anthropic")
	t.Setenv("MATTERIRCD_AI_BASE_URL", "https://env.example.com/v1")
	t.Setenv("MATTERIRCD_AI_DEFAULT_POST_LIMIT", "15")

	envCfg, err := Load(mainCfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(envCfg.Close)

	assert.Equal(t, "from-env-anthropic", envCfg.AI().ClaudeToken)
	assert.Equal(t, "https://env.example.com/v1", envCfg.AI().URL)
	assert.Equal(t, 15, envCfg.AI().DefaultPostLimit)

	// Explicit empty "" and 0 overrides in IncludeConfig clear snake_case keys set in main TOML.
	clearInc := filepath.Join(dir, "ai-clear.toml")
	writeTestFile(t, clearInc, "claude_token = \"\"\ndefault_post_limit = 0\n")

	clearMain := filepath.Join(dir, "clear-main.toml")
	writeTestFile(t, clearMain, "[ai]\nclaude_token = \"old-secret\"\ndefault_post_limit = 50\ninclude_config = \"ai-clear.toml\"\n")

	t.Setenv("MATTERIRCD_AI_ANTHROPIC_TOKEN", "")
	t.Setenv("MATTERIRCD_AI_DEFAULT_POST_LIMIT", "")

	clearCfg, err := Load(clearMain, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(clearCfg.Close)

	assert.Empty(t, clearCfg.AI().ClaudeToken)
	assert.Equal(t, 0, clearCfg.AI().DefaultPostLimit)
}

func TestConfigValidationAndLastGoodPreservation(t *testing.T) {
	cfg, cfgPath := loadTestTOML(t, "HandshakeTimeout = 12\n")
	assert.Equal(t, 12, cfg.Current().HandshakeTimeout)

	invalidCases := []struct {
		name string
		toml string
	}{
		{name: "invalid duration unit", toml: "[mattermost]\nMaxReplayDuration = \"30x\"\n"},
		{name: "invalid duration typo", toml: "AwayCooldown = \"20min\"\n"},
		{name: "negative duration", toml: "[bridge]\nLazyJoinDuration = \"-1h\"\n"},
		{name: "negative day duration", toml: "[slack]\nMaxReplayDuration = \"-7d\"\n"},
		{name: "overflow day duration", toml: "[slack]\nMaxReplayDuration = \"200000d\"\n"},
		{name: "negative handshake timeout", toml: "HandshakeTimeout = -1\n"},
		{name: "negative client timeout", toml: "ClientTimeout = -5\n"},
		{name: "negative ai default post limit", toml: "[ai]\nDefaultPostLimit = -1\n"},
		{name: "ai default exceeds max post limit", toml: "[ai]\nDefaultPostLimit = 200\nMaxPostLimit = 100\n"},
		{name: "media base url missing scheme", toml: "[media]\nBaseURL = \"media.example.com\"\n"},
		{name: "media base url bad scheme", toml: "[media]\nBaseURL = \"javascript:alert(1)\"\n"},
		{name: "media base url missing host", toml: "[media]\nBaseURL = \"https://\"\n"},
		{name: "media base url port-only empty host", toml: "[media]\nBaseURL = \"https://:8080\"\n"},
		{name: "media base url with query", toml: "[media]\nBaseURL = \"https://media.example.com?x=1\"\n"},
		{name: "media base url with fragment", toml: "[media]\nBaseURL = \"https://media.example.com#frag\"\n"},
		{name: "non-integer handshake timeout string", toml: "HandshakeTimeout = \"10s\"\n"},
		{name: "non-integer client timeout string", toml: "ClientTimeout = \"30s\"\n"},
		{name: "non-integer ai post limit string", toml: "[ai]\nDefaultPostLimit = \"fifty\"\n"},
		{name: "non-integer shared anti-idle interval", toml: "[mattermost]\nAntiIdleInterval = \"3m\"\n"},
		{name: "non-string include_config entry", toml: "IncludeConfig = [123]\n"},
		{name: "non-string include_config scalar", toml: "IncludeConfig = 42\n"},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			writeTestFile(t, cfgPath, tc.toml)

			err := cfg.Reload()
			if err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}

			assert.Equal(t, 12, cfg.Current().HandshakeTimeout, "failed reload must preserve last good RuntimeConfig")
		})
	}

	// Whitespace-padded duration (including d/w units) and integer strings parse identically in validation and RuntimeConfig.
	writeTestFile(t, cfgPath, "AwayCooldown = \" 5m \"\nHandshakeTimeout = \" 15 \"\n\n[mattermost]\nMaxReplayDuration = \" 24h \"\n\n[slack]\nMaxReplayDuration = \" 90d \"\nLazyJoinDuration = \"2w\"\n\n[media]\nTTL = \"7d\"\n")

	err := cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, 5*time.Minute, cfg.Current().AwayCooldown)
	assert.Equal(t, 15, cfg.Current().HandshakeTimeout)
	assert.Equal(t, 24*time.Hour, cfg.Mattermost().MaxReplayDuration)
	assert.Equal(t, 90*24*time.Hour, cfg.Slack().MaxReplayDuration)
	assert.Equal(t, 14*24*time.Hour, cfg.Slack().LazyJoinDuration)
	assert.Equal(t, 7*24*time.Hour, cfg.Media().TTL)

	// Invalid media.TTL using day units warns and falls back to DefaultMediaTTL.
	for _, badTTL := range []string{"-2d", "200000d"} {
		writeTestFile(t, cfgPath, "[media]\nTTL = \""+badTTL+"\"\n")

		err = cfg.Reload()
		if err != nil {
			t.Fatalf("media.TTL=%q reload failed unexpectedly: %v", badTTL, err)
		}

		assert.Equal(t, DefaultMediaTTL, cfg.Media().TTL, "media.TTL=%q", badTTL)
	}

	// Overflowing numeric durations and integers are rejected cleanly.
	_, err = parseConfigDuration("AwayCooldown", uint64(math.MaxUint64))
	if err == nil {
		t.Fatal("expected overflow error for uint64 MaxUint64 duration")
	}

	_, err = parseConfigDuration("AwayCooldown", float64(1e30))
	if err == nil {
		t.Fatal("expected overflow error for huge float64 duration")
	}

	_, err = parseConfigInt("HandshakeTimeout", float64(10.5))
	if err == nil {
		t.Fatal("expected error for non-integral float64 integer")
	}
}

func TestConfigNilAndZeroValueSafety(t *testing.T) {
	var nilCfg *Config
	assert.Nil(t, nilCfg.Current())
	assert.Nil(t, nilCfg.AI())
	assert.Nil(t, nilCfg.Media())
	assert.Nil(t, nilCfg.Mattermost())
	assert.Nil(t, nilCfg.Slack())
	assert.Nil(t, nilCfg.Matrix())
	assert.Nil(t, nilCfg.MSTeams())
	assert.Nil(t, nilCfg.GoogleChat())
	assert.Nil(t, nilCfg.RocketChat())
	assert.Nil(t, nilCfg.Signal())
	assert.Nil(t, nilCfg.WhatsApp())
	assert.Nil(t, nilCfg.Mastodon())

	err := nilCfg.Reload()
	if err == nil {
		t.Fatal("expected error reloading nil Config")
	}

	nilCfg.RegisterReloadHook(func(_ *RuntimeConfig) {})()
	nilCfg.Close()

	zeroCfg := &Config{}
	assert.Nil(t, zeroCfg.Current())
	assert.Nil(t, zeroCfg.AI())
	assert.Nil(t, zeroCfg.Media())
	assert.Nil(t, zeroCfg.Mattermost())

	err = zeroCfg.Reload()
	if err == nil {
		t.Fatal("expected error reloading zero Config")
	}

	zeroCfg.RegisterReloadHook(nil)()
	zeroCfg.Close()
}
