package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func TestIncludeConfigSectionsAndReload(t *testing.T) {
	dir := t.TempDir()

	aiInc := filepath.Join(dir, "ai-configs.toml")
	writeTestFile(t, aiInc, "Token = \"ghu_secret\"\nOpenRouterToken = \"sk-or-secret\"\n\n[Models]\ncopilot = \"gpt-6.1-sol\"\n")

	mxInc := filepath.Join(dir, "matrix-e2ee.toml")
	writeTestFile(t, mxInc, "EncryptionDir = \"/var/lib/matterircd/matrix\"\nEncryptionPickleKey = \"super-secret-key\"\n")

	waInc := filepath.Join(dir, "whatsapp-local.toml")
	writeTestFile(t, waInc, "DefaultAccount = \"+15551234567\"\nDeviceName = \"custom-ircd\"\n")

	mainCfg := filepath.Join(dir, "matterircd.toml")
	mainContent := `[ai]
enabled = true
provider = "copilot"
include_config = ` + strconv.Quote(aiInc) + `

[matrix]
DefaultProvider = "ubuntu.com"
IncludeConfig = "matrix-e2ee.toml"

[whatsapp]
IncludeConfig = "whatsapp-local.toml"
`
	writeTestFile(t, mainCfg, mainContent)

	cfg, err := Load(mainCfg, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	rc := cfg.Current()
	assert.True(t, rc.AI.Enabled)
	assert.Equal(t, "copilot", rc.AI.Provider)
	assert.Equal(t, "ghu_secret", rc.AI.Token)
	assert.Equal(t, "sk-or-secret", rc.AI.OpenRouterToken)
	assert.Equal(t, "gpt-6.1-sol", rc.AI.Models["copilot"])

	assert.Equal(t, "ubuntu.com", rc.Matrix.DefaultProvider)
	assert.Equal(t, "/var/lib/matterircd/matrix", rc.Matrix.EncryptionDir)
	assert.Equal(t, "super-secret-key", rc.Matrix.EncryptionPickleKey)

	assert.Equal(t, "+15551234567", rc.WhatsApp.DefaultAccount)
	assert.Equal(t, "custom-ircd", rc.WhatsApp.DeviceName)

	// Update included file and verify Reload picks up the change.
	writeTestFile(t, aiInc, "token = \"ghu_rotated\"\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	rc = cfg.Current()
	assert.Equal(t, "ghu_rotated", rc.AI.Token)
	assert.Empty(t, rc.AI.OpenRouterToken)
}

func TestIncludeConfigTopLevelAndMissingFile(t *testing.T) {
	dir := t.TempDir()

	rootInc := filepath.Join(dir, "secrets.toml")
	writeTestFile(t, rootInc, "[mastodon]\naccessToken = \"masto-secret\"\n")

	mainCfg := filepath.Join(dir, "matterircd.toml")
	writeTestFile(t, mainCfg, "IncludeConfig = \"secrets.toml\"\n")

	cfg, err := Load(mainCfg, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "masto-secret", cfg.Current().Mastodon.AccessToken)

	// Missing include file should return an error.
	badCfg := filepath.Join(dir, "bad.toml")
	writeTestFile(t, badCfg, "[ai]\nIncludeConfig = \"does-not-exist.toml\"\n")

	_, err = Load(badCfg, pflag.NewFlagSet("test", pflag.ContinueOnError))
	assert.Error(t, err)
}

func TestExpandHomePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	incDir := filepath.Join(home, ".local", "matterircd")

	err := os.MkdirAll(incDir, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	writeTestFile(t, filepath.Join(incDir, "ai.toml"), "Token = \"tilde-secret\"\nServiceAccountFile = \"~/.local/matterircd/sa.json\"\n")

	mainCfg := filepath.Join(t.TempDir(), "matterircd.toml")
	writeTestFile(t, mainCfg, "[ai]\nIncludeConfig = \"~/.local/matterircd/ai.toml\"\n\n[matrix]\nEncryptionDir = \"~/.local/share/matterircd/matrix\"\n")

	cfg, err := Load(mainCfg, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	rc := cfg.Current()
	assert.Equal(t, "tilde-secret", rc.AI.Token)
	assert.Equal(t, filepath.Join(home, ".local", "matterircd", "sa.json"), rc.AI.ServiceAccountFile)
	assert.Equal(t, filepath.Join(home, ".local", "share", "matterircd", "matrix"), rc.Matrix.EncryptionDir)
	assert.Equal(t, "~otheruser/file.toml", expandHomePath("~otheruser/file.toml"))
}

func TestWatchReloadPreservesIncludeConfigUnderConcurrency(t *testing.T) {
	dir := t.TempDir()
	mainCfg := filepath.Join(dir, "matterircd.toml")
	secretCfg := filepath.Join(dir, "ai-secrets.toml")

	writeTestFile(t, secretCfg, "Token = \"keep-me\"\n")
	writeTestFile(t, mainCfg, "debug = false\n\n[ai]\nIncludeConfig = \"ai-secrets.toml\"\n")

	cfg, err := Load(mainCfg, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "keep-me", cfg.Current().AI.Token)

	// Trigger filesystem watcher events while concurrently calling Reload().
	writeTestFile(t, mainCfg, "debug = true\n\n[ai]\nIncludeConfig = \"ai-secrets.toml\"\n")

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 10 {
				_ = cfg.Reload()
			}
		})
	}

	wg.Wait()

	assert.Eventually(t, func() bool {
		rc := cfg.Current()

		return rc.Debug && rc.AI.Token == "keep-me"
	}, 2*time.Second, 25*time.Millisecond)
}

func TestConfigReloadHookOrderingMonotonic(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "matterircd.toml")

	writeTestFile(t, cfgPath, "MaxLineLength = 100\n")

	cfg, err := Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		observed []int
	)

	unreg := cfg.RegisterReloadHook(func(rc *RuntimeConfig) {
		mu.Lock()

		observed = append(observed, rc.MaxLineLength)

		mu.Unlock()
	})
	defer unreg()

	for n := 101; n <= 110; n++ {
		writeTestFile(t, cfgPath, "MaxLineLength = "+strconv.Itoa(n)+"\n")

		var wg sync.WaitGroup

		for range 3 {
			wg.Go(func() {
				_ = cfg.Reload()
			})
		}

		wg.Wait()
	}

	mu.Lock()
	defer mu.Unlock()

	assert.NotEmpty(t, observed)

	for i := 1; i < len(observed); i++ {
		assert.GreaterOrEqual(t, observed[i], observed[i-1], "reload hooks must never observe an older config after a newer one")
	}

	assert.Equal(t, 110, observed[len(observed)-1])
}

func TestShouldReloadForWatchEventTracksSymlinkDirChange(t *testing.T) {
	base := t.TempDir()
	dirA := filepath.Join(base, "v1")
	dirB := filepath.Join(base, "v2")

	err := os.MkdirAll(dirA, 0o755)
	if err != nil {
		t.Fatal(err)
	}

	err = os.MkdirAll(dirB, 0o755)
	if err != nil {
		t.Fatal(err)
	}

	fileA := filepath.Join(dirA, "matterircd.toml")
	fileB := filepath.Join(dirB, "matterircd.toml")

	writeTestFile(t, fileA, "debug = false\n")
	writeTestFile(t, fileB, "debug = true\n")

	linkPath := filepath.Join(base, "matterircd.toml")

	err = os.Symlink(fileA, linkPath)
	if err != nil {
		t.Fatal(err)
	}

	realFile, err := filepath.EvalSymlinks(linkPath)
	if err != nil {
		t.Fatal(err)
	}

	realFile = filepath.Clean(realFile)

	// Flip symlink from v1 to v2 atomically via temp link rename.
	tmpLink := filepath.Join(base, "matterircd.toml.tmp")

	err = os.Symlink(fileB, tmpLink)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Rename(tmpLink, linkPath)
	if err != nil {
		t.Fatal(err)
	}

	reload, oldDir, newDir := shouldReloadForWatchEvent(
		fsnotify.Event{Name: linkPath, Op: fsnotify.Create},
		linkPath,
		&realFile,
	)

	assert.True(t, reload)
	assert.Equal(t, dirA, oldDir)
	assert.Equal(t, dirB, newDir)
	assert.Equal(t, fileB, realFile)
}

func captureConfigLogs(t *testing.T) *bytes.Buffer {
	t.Helper()

	prev := logger
	buf := &bytes.Buffer{}
	l := logrus.New()
	l.SetOutput(buf)
	l.SetLevel(logrus.WarnLevel)
	logger = logrus.NewEntry(l)

	t.Cleanup(func() {
		logger = prev
	})

	return buf
}

func TestBridgeAndCommonSectionInheritanceAndOverrides(t *testing.T) {
	logBuf := captureConfigLogs(t)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "matterircd.toml")

	// [bridge] takes precedence over [common]; [<protocol>] overrides both,
	// including explicit falsy/zero/empty values and empty slices.
	initial := `[common]
Unicode = true
PrefixContext = true
ShortenThreadID = 6
ThreadContextColor = "dark"
HideThreadIDPrefix = true
ReplyPrefix = ">"
JoinExclude = ["#common-only"]
CustomEmoji = ["foo=bar", "baz=qux"]
ReplayStrategy = "saved"
MaxReplayDuration = "48h"
HighlightRepliedThreads = "nick"
ClientLogLevel = "warn"
ClientAPILogLevel = "info"
Restrict = ["ignored-common"]
SkipTLSVerify = true

[bridge]
Disable = true
ShortenThreadID = 5
ThreadContextColor = "light"
JoinExclude = ["#bridge-spam", "#noise"]
CustomEmoji = ["bridge=one"]
ClientLogLevel = "debug"

[mattermost]
Disable = false
Restrict = ["mm.example.com"]
SkipTLSVerify = true

[matrix]
Disable = false
Unicode = false
ShortenThreadID = 0
HideThreadIDPrefix = false
ReplyPrefix = ""
JoinExclude = []
CustomEmoji = []
ClientLogLevel = ""
ClientAPILogLevel = "trace"
AntiIdle = true

[googlechat]
Disable = false

[slack]
Disable = false
JoinExclude = ["#slack-only"]
CustomEmoji = ["slack=two"]

[mastodon]
Disable = false
`
	writeTestFile(t, cfgPath, initial)

	cfg, err := Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	rc := cfg.Current()

	// Protocol-specific defaults preserved when AntiIdle / QuoteThreaded are unset in [bridge]/[common].
	assert.True(t, rc.Mattermost.AntiIdle, "Mattermost AntiIdle should default to !DisableAutoView")
	assert.False(t, rc.Slack.AntiIdle, "non-Mattermost AntiIdle should default to false")
	assert.True(t, rc.Matrix.AntiIdle, "explicit Matrix AntiIdle = true should apply")
	assert.False(t, rc.GoogleChat.Bridge.QuoteThreaded, "Google Chat QuoteThreaded should default to false")
	assert.True(t, rc.Mattermost.Bridge.QuoteThreaded, "other bridges QuoteThreaded should default to true")

	// Disable inherits from [bridge], overridable with Disable = false.
	assert.False(t, rc.Mattermost.Bridge.Disable)
	assert.False(t, rc.Matrix.Bridge.Disable)
	assert.False(t, rc.Mastodon.Bridge.Disable)
	assert.True(t, rc.MSTeams.Bridge.Disable)
	assert.True(t, rc.RocketChat.Bridge.Disable)

	// Restrict and SkipTLSVerify are strictly protocol-specific and NOT inherited.
	assert.Equal(t, []string{"mm.example.com"}, rc.Mattermost.Bridge.Restrict)
	assert.True(t, rc.Mattermost.SkipTLSVerify)
	assert.Empty(t, rc.Matrix.Bridge.Restrict)
	assert.False(t, rc.Matrix.SkipTLSVerify)
	assert.Empty(t, rc.Mastodon.Bridge.Restrict)
	assert.False(t, rc.Mastodon.SkipTLSVerify)

	// Warnings logged for protocol-specific keys placed under [common].
	logs := logBuf.String()
	assert.Contains(t, logs, "common.Restrict is protocol-specific")
	assert.Contains(t, logs, "common.SkipTLSVerify is protocol-specific")

	// [bridge] > [common] precedence.
	assert.True(t, rc.Mattermost.Formatter.Unicode)
	assert.True(t, rc.Mattermost.Bridge.PrefixContext)
	assert.Equal(t, 5, rc.Mattermost.Bridge.ShortenThreadID)
	assert.Equal(t, "light", rc.Mattermost.Bridge.ThreadContextColor)
	assert.True(t, rc.Mattermost.Bridge.HideThreadIDPrefix)
	assert.Equal(t, ">", rc.Mattermost.Bridge.ReplyPrefix)
	assert.Equal(t, []string{"#bridge-spam", "#noise"}, rc.Mattermost.Bridge.JoinExclude)
	assert.Equal(t, map[string]string{"bridge": "one"}, rc.Mattermost.Formatter.CustomEmoji)
	assert.Equal(t, "saved", rc.Mattermost.ReplayStrategy)
	assert.Equal(t, 48*time.Hour, rc.Mattermost.MaxReplayDuration)
	assert.Equal(t, "nick", rc.Mattermost.HighlightRepliedThreads)
	assert.Equal(t, "debug", rc.Mattermost.ClientLogLevel)
	assert.Equal(t, "info", rc.Mattermost.ClientAPILogLevel)

	// Mastodon inherits BridgeConfig & FormatterConfig.
	assert.True(t, rc.Mastodon.Formatter.Unicode)
	assert.Equal(t, 5, rc.Mastodon.Bridge.ShortenThreadID)

	// Explicit falsy/zero/empty overrides in [matrix] beat [bridge]/[common].
	assert.False(t, rc.Matrix.Formatter.Unicode)
	assert.Equal(t, 0, rc.Matrix.Bridge.ShortenThreadID)
	assert.False(t, rc.Matrix.Bridge.HideThreadIDPrefix)
	assert.Empty(t, rc.Matrix.Bridge.ReplyPrefix)
	assert.Empty(t, rc.Matrix.Bridge.JoinExclude)
	assert.Empty(t, rc.Matrix.Formatter.CustomEmoji)
	assert.Empty(t, rc.Matrix.ClientLogLevel)
	assert.Equal(t, "trace", rc.Matrix.ClientAPILogLevel)

	// Slices and CustomEmoji replace rather than merge in [slack].
	assert.Equal(t, []string{"#slack-only"}, rc.Slack.Bridge.JoinExclude)
	assert.Equal(t, map[string]string{"slack": "two"}, rc.Slack.Formatter.CustomEmoji)

	// Live reload: removing [matrix] overrides reverts cleanly to [bridge]/[common],
	// and setting AntiIdle / QuoteThreaded under [bridge] applies across bridges.
	reloaded := `[bridge]
Unicode = true
ShortenThreadID = 5
AntiIdle = true
QuoteThreaded = true

[matrix]

[googlechat]
QuoteThreaded = false
`
	writeTestFile(t, cfgPath, reloaded)

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	rc = cfg.Current()
	assert.True(t, rc.Matrix.Formatter.Unicode)
	assert.Equal(t, 5, rc.Matrix.Bridge.ShortenThreadID)
	assert.True(t, rc.Slack.AntiIdle)
	assert.True(t, rc.Matrix.Bridge.QuoteThreaded)
	assert.False(t, rc.GoogleChat.Bridge.QuoteThreaded)
}

func TestLastViewedSaveFileSubstitutionAndFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "matterircd.toml")

	// 1. Unset everywhere -> built-in default.
	writeTestFile(t, cfgPath, "")

	cfg, err := Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	rc := cfg.Current()
	assert.Equal(t, DefaultLastViewedSaveFile, rc.EffectiveLastViewedSaveFile("mattermost", DefaultLastViewedSaveFile))
	assert.Equal(t, DefaultLastViewedSaveFile, rc.EffectiveLastViewedSaveFile("matrix", DefaultLastViewedSaveFile))

	// 2. Legacy [mattermost].LastViewedSaveFile -> other protocols fall back to it.
	writeTestFile(t, cfgPath, "[mattermost]\nLastViewedSaveFile = \"/var/lib/legacy.db\"\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	rc = cfg.Current()
	assert.Equal(t, "/var/lib/legacy.db", rc.EffectiveLastViewedSaveFile("mattermost", DefaultLastViewedSaveFile))
	assert.Equal(t, "/var/lib/legacy.db", rc.EffectiveLastViewedSaveFile("matrix", DefaultLastViewedSaveFile))

	// 3. [bridge] with {protocol} substitution + explicit protocol override + explicit empty override.
	writeTestFile(t, cfgPath, `[bridge]
LastViewedSaveFile = "~/dbs/matterircd-lastsaved-{protocol}.db"

[slack]
LastViewedSaveFile = "/tmp/custom-slack.db"

[matrix]
LastViewedSaveFile = ""
`)

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	rc = cfg.Current()
	assert.Equal(t, filepath.Join(home, "dbs", "matterircd-lastsaved-mattermost.db"), rc.EffectiveLastViewedSaveFile("mattermost", DefaultLastViewedSaveFile))
	assert.Equal(t, filepath.Join(home, "dbs", "matterircd-lastsaved-whatsapp.db"), rc.EffectiveLastViewedSaveFile("whatsapp", DefaultLastViewedSaveFile))
	assert.Equal(t, "/tmp/custom-slack.db", rc.EffectiveLastViewedSaveFile("slack", DefaultLastViewedSaveFile))
	assert.Equal(t, DefaultLastViewedSaveFile, rc.EffectiveLastViewedSaveFile("matrix", DefaultLastViewedSaveFile))
}

func TestDeprecationWarningsAndClientLogLevels(t *testing.T) {
	logBuf := captureConfigLogs(t)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "matterircd.toml")

	// Clean config without deprecated keys must not emit deprecation warnings.
	writeTestFile(t, cfgPath, "[bridge]\nShortenThreadID = 4\nThreadContextColor = \"auto\"\nHideThreadIDPrefix = true\n")

	cfg, err := Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	assert.Empty(t, logBuf.String(), "no warnings expected when using [bridge]")

	// Top-level deprecated keys + legacy client log level aliases work and warn once per load.
	writeTestFile(t, cfgPath, `ShortenThreadID = 3
ThreadContextColor = "dark"
HideThreadIDPrefix = true

[bridge]
ClientLogLevel = "warn"

[mattermost]
MatterclientLogLevel = "debug"

[matrix]
MatrixclientLogLevel = "error"
ClientLogLevel = "trace"
`)

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	rc := cfg.Current()
	assert.Equal(t, 3, rc.Mattermost.Bridge.ShortenThreadID)
	assert.Equal(t, "dark", rc.Mattermost.Bridge.ThreadContextColor)
	assert.True(t, rc.Mattermost.Bridge.HideThreadIDPrefix)

	// Legacy alias beats [bridge].ClientLogLevel; explicit [protocol].ClientLogLevel beats legacy alias.
	assert.Equal(t, "debug", rc.Mattermost.ClientLogLevel)
	assert.Equal(t, "trace", rc.Matrix.ClientLogLevel)
	assert.Equal(t, "warn", rc.Slack.ClientLogLevel)

	logs := logBuf.String()
	assert.Equal(t, 1, strings.Count(logs, "top-level ShortenThreadID is deprecated"))
	assert.Equal(t, 1, strings.Count(logs, "top-level ThreadContextColor is deprecated"))
	assert.Equal(t, 1, strings.Count(logs, "top-level HideThreadIDPrefix is deprecated"))
	assert.Equal(t, 1, strings.Count(logs, "mattermost.MatterclientLogLevel is deprecated"))
	assert.Equal(t, 1, strings.Count(logs, "matrix.MatrixclientLogLevel is deprecated"))

	// ResolveClientAPILogLevel respects explicit setting over Profiling/Debug/Trace.
	level, enabled := rc.ResolveClientAPILogLevel("")
	assert.Equal(t, "error", level)
	assert.False(t, enabled)

	level, enabled = rc.ResolveClientAPILogLevel("DEBUG")
	assert.Equal(t, "debug", level)
	assert.True(t, enabled)

	profRC := &RuntimeConfig{GlobalConfig: GlobalConfig{Profiling: true, Debug: true}}
	level, enabled = profRC.ResolveClientAPILogLevel("")
	assert.Equal(t, "warn", level)
	assert.True(t, enabled)

	profTraceRC := &RuntimeConfig{GlobalConfig: GlobalConfig{Profiling: true, Trace: true}}
	level, enabled = profTraceRC.ResolveClientAPILogLevel("")
	assert.Equal(t, "trace", level)
	assert.True(t, enabled)

	level, enabled = profTraceRC.ResolveClientAPILogLevel("info")
	assert.Equal(t, "info", level)
	assert.True(t, enabled)
}

func TestBridgeAndCommonIncludeConfigAndEnvVars(t *testing.T) {
	dir := t.TempDir()

	bridgeInc := filepath.Join(dir, "bridge-defaults.toml")
	writeTestFile(t, bridgeInc, "Unicode = true\nShortenThreadID = 5\n")

	commonInc := filepath.Join(dir, "common-defaults.toml")
	writeTestFile(t, commonInc, "PrefixContext = true\nShortenThreadID = 7\n")

	mainCfg := filepath.Join(dir, "matterircd.toml")
	writeTestFile(t, mainCfg, "[bridge]\nIncludeConfig = \"bridge-defaults.toml\"\n\n[common]\nIncludeConfig = \"common-defaults.toml\"\n")

	t.Setenv("MATTERIRCD_COMMON_REPLAYSTRATEGY", "server")
	t.Setenv("MATTERIRCD_MATRIX_UNICODE", "false")

	cfg, err := Load(mainCfg, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	rc := cfg.Current()
	assert.True(t, rc.Mattermost.Formatter.Unicode)
	assert.False(t, rc.Matrix.Formatter.Unicode)
	assert.True(t, rc.Mattermost.Bridge.PrefixContext)
	assert.Equal(t, 5, rc.Mattermost.Bridge.ShortenThreadID)
	assert.Equal(t, "server", rc.Mattermost.ReplayStrategy)
}
