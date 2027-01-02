package config

import (
	"bytes"
	"errors"
	"flag"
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

	t.Cleanup(cfg.Close)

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

	t.Cleanup(cfg.Close)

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

	t.Cleanup(cfg.Close)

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

	t.Cleanup(cfg.Close)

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

	t.Cleanup(cfg.Close)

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

func loadTestTOML(t *testing.T, content string) (*Config, string) {
	t.Helper()

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")
	writeTestFile(t, cfgPath, content)

	cfg, err := Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfg.Close)

	return cfg, cfgPath
}

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func (b *lockedLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.buf.Reset()
}

func captureConfigLogs(t *testing.T) *lockedLogBuffer {
	t.Helper()

	prev := getLogger()
	buf := &lockedLogBuffer{}
	l := logrus.New()
	l.SetOutput(buf)
	l.SetLevel(logrus.WarnLevel)
	SetLogger(logrus.NewEntry(l))

	t.Cleanup(func() { SetLogger(prev) })

	return buf
}

func TestBridgeAndCommonSectionInheritanceAndOverrides(t *testing.T) {
	logBuf := captureConfigLogs(t)
	cfg, cfgPath := loadTestTOML(t, `[common]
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
`)

	rc := cfg.Current()

	// Protocol-specific defaults preserved when AntiIdle / QuoteThreaded are unset in [bridge]/[common].
	assert.True(t, rc.Mattermost.AntiIdle)
	assert.False(t, rc.Slack.AntiIdle)
	assert.True(t, rc.Matrix.AntiIdle)
	assert.False(t, rc.GoogleChat.Bridge.QuoteThreaded)
	assert.True(t, rc.Mattermost.Bridge.QuoteThreaded)

	// Disable inherits from [bridge], overridable with Disable = false.
	assert.False(t, rc.BridgeDisabled("mattermost"))
	assert.False(t, rc.BridgeDisabled("mastodon"))
	assert.True(t, rc.BridgeDisabled("msteams"))

	// Restrict and SkipTLSVerify are strictly protocol-specific and warn if set in [bridge]/[common].
	assert.Equal(t, []string{"mm.example.com"}, rc.Mattermost.Bridge.Restrict)
	assert.True(t, rc.Mattermost.SkipTLSVerify)
	assert.Empty(t, rc.Matrix.Bridge.Restrict)
	assert.False(t, rc.Matrix.SkipTLSVerify)
	assert.Contains(t, logBuf.String(), "common.Restrict is protocol-specific")
	assert.Contains(t, logBuf.String(), "common.SkipTLSVerify is protocol-specific")

	// [bridge] > [common] precedence (and Mastodon inherits BridgeConfig + FormatterConfig).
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
	assert.True(t, rc.Mastodon.Formatter.Unicode)
	assert.Equal(t, 5, rc.Mastodon.Bridge.ShortenThreadID)

	// Explicit falsy/zero/empty overrides beat [bridge]/[common]; slices & CustomEmoji replace.
	assert.False(t, rc.Matrix.Formatter.Unicode)
	assert.Equal(t, 0, rc.Matrix.Bridge.ShortenThreadID)
	assert.False(t, rc.Matrix.Bridge.HideThreadIDPrefix)
	assert.Empty(t, rc.Matrix.Bridge.ReplyPrefix)
	assert.Empty(t, rc.Matrix.Bridge.JoinExclude)
	assert.Empty(t, rc.Matrix.Formatter.CustomEmoji)
	assert.Empty(t, rc.Matrix.ClientLogLevel)
	assert.Equal(t, "trace", rc.Matrix.ClientAPILogLevel)
	assert.Equal(t, []string{"#slack-only"}, rc.Slack.Bridge.JoinExclude)
	assert.Equal(t, map[string]string{"slack": "two"}, rc.Slack.Formatter.CustomEmoji)

	// Live reload removing [matrix] overrides reverts cleanly to [bridge]; explicit [bridge] AntiIdle/QuoteThreaded apply.
	writeTestFile(t, cfgPath, "[bridge]\nDisable = true\nUnicode = true\nShortenThreadID = 5\nAntiIdle = true\nQuoteThreaded = true\n\n[matrix]\n\n[googlechat]\nQuoteThreaded = false\n")

	err := cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	rc = cfg.Current()
	assert.True(t, rc.BridgeDisabled("mastodon"))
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

	cfg, cfgPath := loadTestTOML(t, "")
	assert.Equal(t, DefaultLastViewedSaveFile, cfg.Current().EffectiveLastViewedSaveFile("mattermost", DefaultLastViewedSaveFile))
	assert.Equal(t, DefaultLastViewedSaveFile, cfg.Current().EffectiveLastViewedSaveFile("matrix", DefaultLastViewedSaveFile))

	// Legacy [mattermost].LastViewedSaveFile fallback.
	writeTestFile(t, cfgPath, "[mattermost]\nLastViewedSaveFile = \"/var/lib/legacy.db\"\n")

	err := cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "/var/lib/legacy.db", cfg.Current().EffectiveLastViewedSaveFile("matrix", DefaultLastViewedSaveFile))

	// {protocol} substitution + explicit protocol override + explicit empty override.
	writeTestFile(t, cfgPath, "[bridge]\nLastViewedSaveFile = \"~/dbs/matterircd-lastsaved-{protocol}.db\"\n\n[slack]\nLastViewedSaveFile = \"/tmp/custom-slack.db\"\n\n[matrix]\nLastViewedSaveFile = \"\"\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	rc := cfg.Current()
	assert.Equal(t, filepath.Join(home, "dbs", "matterircd-lastsaved-mattermost.db"), rc.EffectiveLastViewedSaveFile("mattermost", DefaultLastViewedSaveFile))
	assert.Equal(t, filepath.Join(home, "dbs", "matterircd-lastsaved-whatsapp.db"), rc.EffectiveLastViewedSaveFile("whatsapp", DefaultLastViewedSaveFile))
	assert.Equal(t, "/tmp/custom-slack.db", rc.EffectiveLastViewedSaveFile("slack", DefaultLastViewedSaveFile))
	assert.Equal(t, DefaultLastViewedSaveFile, rc.EffectiveLastViewedSaveFile("matrix", DefaultLastViewedSaveFile))
}

func TestReplyContextAndReactionColors(t *testing.T) {
	logBuf := captureConfigLogs(t)
	cfg, cfgPath := loadTestTOML(t, "[bridge]\nReplyContextColor = \"14\"\nReactionColor = 6\n\n[matrix]\nReplyContextColor = \"off\"\nReactionColor = \"0\"\n\n[slack]\nReplyContextColor = \"\"\n")

	rc := cfg.Current()
	assert.Empty(t, rc.Slack.Bridge.ReplyContextColor)
	assert.Equal(t, "\x0306", rc.Slack.Bridge.ReactionColor)
	assert.Equal(t, "\x0314", rc.Mattermost.Bridge.ReplyContextColor)
	assert.Empty(t, rc.Matrix.Bridge.ReplyContextColor)
	assert.Equal(t, "\x0300", rc.Matrix.Bridge.ReactionColor)
	assert.Empty(t, logBuf.String())

	// Invalid colors are disabled, with a single warning even when all bridges inherit them.
	writeTestFile(t, cfgPath, "[bridge]\nReplyContextColor = \"grey\"\n\n[slack]\nReactionColor = \"99\"\n\n[matrix]\nReplyContextColor = \"+14\"\nReactionColor = \"014\"\n")

	err := cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	rc = cfg.Current()
	assert.Empty(t, rc.Slack.Bridge.ReplyContextColor)
	assert.Empty(t, rc.Slack.Bridge.ReactionColor)
	assert.Empty(t, rc.Matrix.Bridge.ReplyContextColor)
	assert.Empty(t, rc.Matrix.Bridge.ReactionColor)
	assert.Equal(t, 1, strings.Count(logBuf.String(), "invalid color bridge.ReplyContextColor"))
	assert.Equal(t, 1, strings.Count(logBuf.String(), "invalid color slack.ReactionColor"))
	assert.Equal(t, 1, strings.Count(logBuf.String(), "invalid color matrix.ReplyContextColor"))
	assert.Equal(t, 1, strings.Count(logBuf.String(), "invalid color matrix.ReactionColor"))
}

func TestDeprecationWarningsAndClientLogLevels(t *testing.T) {
	logBuf := captureConfigLogs(t)
	cfg, cfgPath := loadTestTOML(t, "[bridge]\nShortenThreadID = 4\nThreadContextColor = \"auto\"\nHideThreadIDPrefix = true\n")
	assert.Empty(t, logBuf.String())

	writeTestTOML := "ShortenThreadID = 3\nThreadContextColor = \"dark\"\nHideThreadIDPrefix = true\n\n[bridge]\nClientLogLevel = \"warn\"\n\n[mattermost]\nClientLogLevel = \"\"\nMatterclientLogLevel = \"debug\"\n\n[matrix]\nMatrixclientLogLevel = \"error\"\nClientLogLevel = \"trace\"\n"
	writeTestFile(t, cfgPath, writeTestTOML)

	err := cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	rc := cfg.Current()
	assert.Equal(t, 3, rc.Mattermost.Bridge.ShortenThreadID)
	assert.Equal(t, "dark", rc.Mattermost.Bridge.ThreadContextColor)
	assert.True(t, rc.Mattermost.Bridge.HideThreadIDPrefix)
	assert.Equal(t, "debug", rc.Mattermost.ClientLogLevel)
	assert.Equal(t, "trace", rc.Matrix.ClientLogLevel)
	assert.Equal(t, "warn", rc.Slack.ClientLogLevel)

	for _, want := range []string{
		"top-level ShortenThreadID is deprecated",
		"top-level ThreadContextColor is deprecated",
		"top-level HideThreadIDPrefix is deprecated",
		"mattermost.MatterclientLogLevel is deprecated",
		"matrix.MatrixclientLogLevel is deprecated",
	} {
		assert.Equal(t, 1, strings.Count(logBuf.String(), want), want)
	}

	// Reloading with the same deprecated keys does not re-emit duplicate warnings.
	logBuf.Reset()

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.NotContains(t, logBuf.String(), "level=warning")

	// Clearing a deprecated key and later re-introducing it emits the warning again.
	logBuf.Reset()
	writeTestFile(t, cfgPath, "[bridge]\nShortenThreadID = 3\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.NotContains(t, logBuf.String(), "level=warning")

	logBuf.Reset()
	writeTestFile(t, cfgPath, "ShortenThreadID = 3\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, 1, strings.Count(logBuf.String(), "top-level ShortenThreadID is deprecated"))

	// Keeping an existing deprecated key while adding a new one emits only the new warning.
	logBuf.Reset()
	writeTestFile(t, cfgPath, "ShortenThreadID = 3\nHideThreadIDPrefix = true\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.NotContains(t, logBuf.String(), "top-level ShortenThreadID is deprecated")
	assert.Equal(t, 1, strings.Count(logBuf.String(), "top-level HideThreadIDPrefix is deprecated"))

	// A rejected reload must not emit warnings or advance warning deduplication state.
	logBuf.Reset()
	writeTestFile(t, cfgPath, "ShortenThreadID = 3\nHideThreadIDPrefix = true\nThreadContextColor = \"dark\"\n[media]\nBaseURL = \"ftp://invalid\"\n")

	err = cfg.Reload()
	if err == nil {
		t.Fatal("expected reload with invalid media.BaseURL to fail")
	}

	assert.NotContains(t, logBuf.String(), "top-level ThreadContextColor is deprecated")

	logBuf.Reset()
	writeTestFile(t, cfgPath, "ShortenThreadID = 3\nHideThreadIDPrefix = true\nThreadContextColor = \"dark\"\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.NotContains(t, logBuf.String(), "top-level ShortenThreadID is deprecated")
	assert.NotContains(t, logBuf.String(), "top-level HideThreadIDPrefix is deprecated")
	assert.Equal(t, 1, strings.Count(logBuf.String(), "top-level ThreadContextColor is deprecated"))

	for _, tc := range []struct {
		rc      RuntimeConfig
		val     string
		want    string
		enabled bool
	}{
		{RuntimeConfig{}, "", "error", false},
		{RuntimeConfig{}, "   ", "error", false},
		{RuntimeConfig{}, " DEBUG ", "debug", true},
		{RuntimeConfig{GlobalConfig: GlobalConfig{Profiling: true, Debug: true}}, "", "warn", true},
		{RuntimeConfig{GlobalConfig: GlobalConfig{Profiling: true, Trace: true}}, "", "trace", true},
		{RuntimeConfig{GlobalConfig: GlobalConfig{Profiling: true, Trace: true}}, "info", "info", true},
	} {
		level, enabled := tc.rc.ResolveClientAPILogLevel(tc.val)
		assert.Equal(t, tc.want, level)
		assert.Equal(t, tc.enabled, enabled)
	}
}

func TestBridgeAndCommonIncludeConfigAndEnvVars(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "bridge-defaults.toml"), "Unicode = true\nShortenThreadID = 5\n")
	writeTestFile(t, filepath.Join(dir, "common-defaults.toml"), "PrefixContext = true\nShortenThreadID = 7\n")

	mainCfg := filepath.Join(dir, "matterircd.toml")
	writeTestFile(t, mainCfg, "[bridge]\nIncludeConfig = \"bridge-defaults.toml\"\n\n[common]\nIncludeConfig = \"common-defaults.toml\"\n")

	t.Setenv("MATTERIRCD_COMMON_REPLAYSTRATEGY", "server")
	t.Setenv("MATTERIRCD_MATRIX_UNICODE", "false")

	cfg, err := Load(mainCfg, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfg.Close)

	rc := cfg.Current()
	assert.True(t, rc.Mattermost.Formatter.Unicode)
	assert.False(t, rc.Matrix.Formatter.Unicode)
	assert.True(t, rc.Mattermost.Bridge.PrefixContext)
	assert.Equal(t, 5, rc.Mattermost.Bridge.ShortenThreadID)
	assert.Equal(t, "server", rc.Mattermost.ReplayStrategy)
}

func TestDisconnectNoticeGraceConfig(t *testing.T) {
	cfg, cfgPath := loadTestTOML(t, "")

	rc := cfg.Current()
	assert.Equal(t, 20*time.Second, rc.Mattermost.DisconnectNoticeGrace)
	assert.Equal(t, 20*time.Second, rc.Signal.DisconnectNoticeGrace)
	assert.Equal(t, 20*time.Second, rc.WhatsApp.DisconnectNoticeGrace)
	assert.Equal(t, 20*time.Second, rc.RocketChat.DisconnectNoticeGrace)
	assert.Equal(t, 20*time.Second, rc.Mastodon.DisconnectNoticeGrace)

	writeTestFile(t, cfgPath, `[bridge]
DisconnectNoticeGrace = "30s"

[signal]
DisconnectNoticeGrace = "0s"

[whatsapp]
DisconnectNoticeGrace = "10s"
`)

	err := cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	rc = cfg.Current()
	assert.Equal(t, 30*time.Second, rc.Mattermost.DisconnectNoticeGrace)
	assert.Equal(t, 30*time.Second, rc.RocketChat.DisconnectNoticeGrace)
	assert.Equal(t, 30*time.Second, rc.Mastodon.DisconnectNoticeGrace)
	assert.Equal(t, time.Duration(0), rc.Signal.DisconnectNoticeGrace)
	assert.Equal(t, 10*time.Second, rc.WhatsApp.DisconnectNoticeGrace)

	writeTestFile(t, cfgPath, `[bridge]
DisconnectNoticeGrace = "30s"

[mastodon]
DisconnectNoticeGrace = "12s"
`)

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	rc = cfg.Current()
	assert.Equal(t, 12*time.Second, rc.Mastodon.DisconnectNoticeGrace)
}

func TestHideBriefReconnectsConfig(t *testing.T) {
	cfg, cfgPath := loadTestTOML(t, "")

	rc := cfg.Current()
	assert.False(t, rc.Slack.HideBriefReconnects)
	assert.False(t, rc.Mastodon.HideBriefReconnects)

	writeTestFile(t, cfgPath, `[bridge]
HideBriefReconnects = true

[signal]
HideBriefReconnects = false
`)

	err := cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	rc = cfg.Current()
	assert.True(t, rc.Slack.HideBriefReconnects)
	assert.True(t, rc.Mastodon.HideBriefReconnects)
	assert.False(t, rc.Signal.HideBriefReconnects)

	writeTestFile(t, cfgPath, `[bridge]
HideBriefReconnects = true

[mastodon]
HideBriefReconnects = false
`)

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	rc = cfg.Current()
	assert.True(t, rc.Slack.HideBriefReconnects)
	assert.False(t, rc.Mastodon.HideBriefReconnects)
}

func TestLogExcludeUsersConfig(t *testing.T) {
	cfg, cfgPath := loadTestTOML(t, `[common]
LogExcludeUsers = ["common-bot"]

[bridge]
LogExcludeUsers = [" Is-Flux-Bot ", "55n7z5xprfrj5qza7m1rqj7zpe"]

[matrix]
LogExcludeUsers = []

[slack]
LogExcludeUsers = ["slack-ci-bot"]
`)

	rc := cfg.Current()

	// [bridge] overrides [common] and applies to all 9 bridges.
	assert.True(t, rc.Mattermost.Bridge.HasLogExcludeUsers())
	assert.True(t, rc.Mattermost.Bridge.IsLogExcludedUser("is-flux-bot"))
	assert.True(t, rc.Mattermost.Bridge.IsLogExcludedUser("  IS-FLUX-BOT  "))
	assert.True(t, rc.Mattermost.Bridge.IsLogExcludedUser("", "55N7Z5XPRFRJ5QZA7M1RQJ7ZPE"))
	assert.False(t, rc.Mattermost.Bridge.IsLogExcludedUser("is-flux-bot2"))
	assert.False(t, rc.Mattermost.Bridge.IsLogExcludedUser("flux-bot"))
	assert.False(t, rc.Mattermost.Bridge.IsLogExcludedUser("common-bot"))
	assert.True(t, rc.GoogleChat.Bridge.IsLogExcludedUser("is-flux-bot"))
	assert.True(t, rc.Signal.Bridge.IsLogExcludedUser("is-flux-bot"))
	assert.True(t, rc.Mastodon.Bridge.IsLogExcludedUser("is-flux-bot"))
	assert.True(t, rc.WhatsApp.Bridge.IsLogExcludedUser("is-flux-bot"))
	assert.True(t, rc.MSTeams.Bridge.IsLogExcludedUser("is-flux-bot"))
	assert.True(t, rc.RocketChat.Bridge.IsLogExcludedUser("is-flux-bot"))

	// Explicit empty override clears inherited list; protocol-specific list replaces it.
	assert.False(t, rc.Matrix.Bridge.HasLogExcludeUsers())
	assert.False(t, rc.Matrix.Bridge.IsLogExcludedUser("is-flux-bot"))
	assert.True(t, rc.Slack.Bridge.IsLogExcludedUser("SLACK-CI-BOT"))
	assert.False(t, rc.Slack.Bridge.IsLogExcludedUser("is-flux-bot"))

	// Whitespace-only entries are ignored cleanly on reload.
	writeTestFile(t, cfgPath, `[bridge]
LogExcludeUsers = ["   "]

[mattermost]
LogExcludeUsers = ["reloaded-bot"]
`)

	err := cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	rc = cfg.Current()
	assert.False(t, rc.Slack.Bridge.HasLogExcludeUsers())
	assert.False(t, rc.Slack.Bridge.IsLogExcludedUser("slack-ci-bot"))
	assert.True(t, rc.Mattermost.Bridge.IsLogExcludedUser("reloaded-bot"))
	assert.False(t, rc.Mattermost.Bridge.IsLogExcludedUser("is-flux-bot"))

	// Struct-literal fallback (without buildBridgeConfig) and nil receiver are safe.
	var nilCfg *BridgeConfig
	assert.False(t, nilCfg.HasLogExcludeUsers())
	assert.False(t, nilCfg.IsLogExcludedUser("is-flux-bot"))

	literal := &BridgeConfig{LogExcludeUsers: []string{" AlertBot "}}
	assert.True(t, literal.HasLogExcludeUsers())
	assert.True(t, literal.IsLogExcludedUser("alertbot"))
	assert.True(t, literal.IsLogExcludedUser("  ALERTBOT  "))
	assert.False(t, literal.IsLogExcludedUser("alertbot2"))

	whitespaceOnly := &BridgeConfig{LogExcludeUsers: []string{"   ", "\t"}}
	assert.False(t, whitespaceOnly.HasLogExcludeUsers())
	assert.False(t, whitespaceOnly.IsLogExcludedUser("   "))

	assert.Equal(t, "alertbot", NormalizeLogUserKey("  AlertBot  "))
	assert.Empty(t, NormalizeLogUserKey("   "))
}

func TestLogExcludeChannelsConfig(t *testing.T) {
	cfg, cfgPath := loadTestTOML(t, `[common]
LogExcludeChannels = ["#common-noise"]

[bridge]
LogExcludeChannels = [" #Is-Flux-Notifications ", "!room123:example.org"]

[matrix]
LogExcludeChannels = []

[slack]
LogExcludeChannels = ["ci-alerts"]
`)

	rc := cfg.Current()

	// [bridge] overrides [common] and applies to all 9 bridges.
	assert.True(t, rc.Mattermost.Bridge.HasLogExcludeChannels())
	assert.True(t, rc.Mattermost.Bridge.IsLogExcludedChannel("#is-flux-notifications"))
	assert.True(t, rc.Mattermost.Bridge.IsLogExcludedChannel("is-flux-notifications"))
	assert.True(t, rc.Mattermost.Bridge.IsLogExcludedChannel("~IS-FLUX-NOTIFICATIONS"))
	assert.True(t, rc.Mattermost.Bridge.IsLogExcludedChannel("!ROOM123:EXAMPLE.ORG"))
	assert.False(t, rc.Mattermost.Bridge.IsLogExcludedChannel("#is-flux-notifications-2"))
	assert.False(t, rc.Mattermost.Bridge.IsLogExcludedChannel("#common-noise"))
	assert.True(t, rc.GoogleChat.Bridge.IsLogExcludedChannel("#is-flux-notifications"))
	assert.True(t, rc.Signal.Bridge.IsLogExcludedChannel("#is-flux-notifications"))
	assert.True(t, rc.Mastodon.Bridge.IsLogExcludedChannel("#is-flux-notifications"))
	assert.True(t, rc.WhatsApp.Bridge.IsLogExcludedChannel("#is-flux-notifications"))
	assert.True(t, rc.MSTeams.Bridge.IsLogExcludedChannel("#is-flux-notifications"))
	assert.True(t, rc.RocketChat.Bridge.IsLogExcludedChannel("#is-flux-notifications"))

	// Explicit empty override clears inherited list; protocol-specific list replaces it.
	assert.False(t, rc.Matrix.Bridge.HasLogExcludeChannels())
	assert.False(t, rc.Matrix.Bridge.IsLogExcludedChannel("#is-flux-notifications"))
	assert.True(t, rc.Slack.Bridge.IsLogExcludedChannel("#ci-alerts"))
	assert.False(t, rc.Slack.Bridge.IsLogExcludedChannel("#is-flux-notifications"))

	// Whitespace/hash-only entries are ignored cleanly on reload.
	writeTestFile(t, cfgPath, `[bridge]
LogExcludeChannels = [" # ", "   "]

[mattermost]
LogExcludeChannels = ["#reloaded-noise"]
`)

	err := cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	rc = cfg.Current()
	assert.False(t, rc.Slack.Bridge.HasLogExcludeChannels())
	assert.True(t, rc.Mattermost.Bridge.IsLogExcludedChannel("reloaded-noise"))
	assert.False(t, rc.Mattermost.Bridge.IsLogExcludedChannel("#is-flux-notifications"))

	// Struct-literal fallback and nil receiver are safe.
	var nilCfg *BridgeConfig
	assert.False(t, nilCfg.HasLogExcludeChannels())
	assert.False(t, nilCfg.IsLogExcludedChannel("#is-flux-notifications"))

	literal := &BridgeConfig{LogExcludeChannels: []string{" #Alert-Feed "}}
	assert.True(t, literal.HasLogExcludeChannels())
	assert.True(t, literal.IsLogExcludedChannel("alert-feed"))
	assert.False(t, literal.IsLogExcludedChannel("alert-feed-2"))

	prefixOnly := &BridgeConfig{LogExcludeChannels: []string{" # ", "~~", "   "}}
	assert.False(t, prefixOnly.HasLogExcludeChannels())
	assert.False(t, prefixOnly.IsLogExcludedChannel("#"))

	assert.Equal(t, "ops", NormalizeLogChannelKey(" #~Ops "))
	assert.Equal(t, "ops", NormalizeLogChannelKey("# ops "))
	assert.Empty(t, NormalizeLogChannelKey(" ### "))
}

func TestWarnTopLevelMessageFilter(t *testing.T) {
	logBuf := captureConfigLogs(t)
	loadTestTOML(t, `[[MessageFilter]]
Channel = "#alerts"
User = "bot"
Match = "noise"
`)

	assert.Contains(t, logBuf.String(), "top-level MessageFilter is ignored")
}

func TestProfilingSummaryIntervalConfig(t *testing.T) {
	// Default when omitted is 30m.
	cfg, cfgPath := loadTestTOML(t, "profiling = true\n")
	assert.Equal(t, 30*time.Minute, cfg.Current().ProfilingSummaryInterval)

	// Custom interval reloads cleanly.
	writeTestFile(t, cfgPath, "profiling = true\nProfilingSummaryInterval = \"15m\"\n")

	err := cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, 15*time.Minute, cfg.Current().ProfilingSummaryInterval)

	// Explicit "0" disables periodic summary logging.
	writeTestFile(t, cfgPath, "profiling = true\nProfilingSummaryInterval = \"0\"\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, time.Duration(0), cfg.Current().ProfilingSummaryInterval)

	// Integer 0 and "0s" also disable periodic summary logging.
	writeTestFile(t, cfgPath, "profiling = true\nProfilingSummaryInterval = 0\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, time.Duration(0), cfg.Current().ProfilingSummaryInterval)

	writeTestFile(t, cfgPath, "profiling = true\nProfilingSummaryInterval = \"0s\"\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, time.Duration(0), cfg.Current().ProfilingSummaryInterval)
}

func TestRedactLogPayloadHelpers(t *testing.T) {
	assert.Empty(t, RedactLogPayload(""))
	assert.Equal(t, "[redacted, 5B]", RedactLogPayload("hello"))
	assert.Equal(t, "[redacted, 4B]", RedactLogPayload("🔒"))
	assert.Equal(t, "[redacted, 0B]", RedactLogPayloadBytes(0))
	assert.Equal(t, "[redacted, 0B]", RedactLogPayloadBytes(-5))
	assert.Equal(t, "[redacted, 84B]", RedactLogPayloadBytes(84))
	assert.Equal(t, "hello", RedactLogValue(false, "hello"))
	assert.Equal(t, "[redacted, 5B]", RedactLogValue(true, "hello"))
	assert.Empty(t, RedactLogValue(true, ""))

	sampleErr := errors.New("secret backend error")
	assert.Equal(t, sampleErr, RedactLogError(false, sampleErr))

	nilRedacted := RedactLogError(true, nil)
	if nilRedacted != nil {
		t.Fatalf("expected nil error, got %v", nilRedacted)
	}

	assert.Equal(t, "[redacted, 20B]", RedactLogError(true, sampleErr).Error())
	assert.Equal(t, "[redacted, 0B]", RedactLogError(true, errors.New("")).Error())

	var nilCfg *Config
	assert.False(t, nilCfg.RedactMessageLogsEnabled())
	assert.Equal(t, RedactLogOff, nilCfg.RedactMessageLogsLevel())
}

func TestRedactMessageLogsConfigReloadFlagEnvAndWarnings(t *testing.T) {
	var logBuf bytes.Buffer

	prevLogger := getLogger()
	l := logrus.New()
	l.SetOutput(&logBuf)
	SetLogger(logrus.NewEntry(l))
	t.Cleanup(func() { SetLogger(prevLogger) })

	// Default is off; live reload toggles cleanly and warns on verbose client levels below "all".
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")
	writeTestFile(t, cfgPath, "debug = true\n[mattermost]\nClientLogLevel = \"debug\"\n[slack]\nDisable = true\nClientLogLevel = \"trace\"\n")

	flags := pflag.NewFlagSet("test-redact", pflag.ContinueOnError)
	flags.String("redact-logs", "off", "")

	cfg, err := Load(cfgPath, flags)
	if err != nil {
		t.Fatal(err)
	}

	// Stop the background fsnotify watcher immediately so asynchronous reloads
	// cannot race with logBuf while this test drives Reload() synchronously.
	cfg.Close()

	assert.Equal(t, RedactLogOff, cfg.Current().RedactMessageLogs)
	assert.False(t, cfg.RedactMessageLogsEnabled())
	assert.Equal(t, RedactLogOff, cfg.RedactMessageLogsLevel())
	assert.NotContains(t, logBuf.String(), "RedactMessageLogs=")

	// Enable "content" and reload: should warn for enabled mattermost, skip disabled slack.
	logBuf.Reset()
	writeTestFile(t, cfgPath, "debug = true\nRedactMessageLogs = \"content\"\n[mattermost]\nClientLogLevel = \"debug\"\n[slack]\nDisable = true\nClientLogLevel = \"trace\"\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, RedactLogContent, cfg.Current().RedactMessageLogs)
	assert.True(t, cfg.RedactMessageLogsEnabled())
	assert.Equal(t, RedactLogContent, cfg.RedactMessageLogsLevel())
	assert.Contains(t, logBuf.String(), "level=warning")
	assert.Contains(t, logBuf.String(), "RedactMessageLogs=content is enabled")
	assert.Contains(t, logBuf.String(), "mattermost (ClientLogLevel=debug)")
	assert.NotContains(t, logBuf.String(), "slack (")

	// Reloading with unchanged RedactMessageLogs and client levels suppresses duplicate warnings.
	logBuf.Reset()

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.NotContains(t, logBuf.String(), "RedactMessageLogs=")

	// Upgrading to "users" updates level and announces new tier once.
	logBuf.Reset()
	writeTestFile(t, cfgPath, "debug = true\nRedactMessageLogs = \"users\"\n[mattermost]\nClientLogLevel = \"debug\"\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, RedactLogUsers, cfg.Current().RedactMessageLogs)
	assert.Equal(t, RedactLogUsers, cfg.RedactMessageLogsLevel())
	assert.Contains(t, logBuf.String(), "RedactMessageLogs=users is enabled")

	// Upgrading to "all" suppresses the verbose client/SDK warning while noting current daemon coverage once.
	logBuf.Reset()
	writeTestFile(t, cfgPath, "debug = true\nRedactMessageLogs = \"all\"\n[mattermost]\nClientLogLevel = \"debug\"\nClientAPILogLevel = \"trace\"\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, RedactLogAll, cfg.Current().RedactMessageLogs)
	assert.Equal(t, RedactLogAll, cfg.RedactMessageLogsLevel())
	assert.Contains(t, logBuf.String(), "RedactMessageLogs=all is enabled")
	assert.NotContains(t, logBuf.String(), "verbose upstream client/API logging")

	// Unchanged reload at "all" emits no RedactMessageLogs warnings.
	logBuf.Reset()

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.NotContains(t, logBuf.String(), "level=warning")
	assert.NotContains(t, logBuf.String(), "RedactMessageLogs=")

	// Explicit ClientAPILogLevel="warn" and implicit Profiling+Debug ("warn") warn at "content".
	logBuf.Reset()
	writeTestFile(t, cfgPath, "debug = true\nprofiling = true\nRedactMessageLogs = \"content\"\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, RedactLogContent, cfg.RedactMessageLogsLevel())
	assert.Contains(t, logBuf.String(), "ClientAPILogLevel=warn")

	// Explicit ClientAPILogLevel="error" with ClientLogLevel="info" does not trigger the verbose client/API warning.
	logBuf.Reset()
	writeTestFile(t, cfgPath, "debug = false\nRedactMessageLogs = \"content\"\n[mattermost]\nClientLogLevel = \"info\"\nClientAPILogLevel = \"error\"\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.NotContains(t, logBuf.String(), "verbose upstream client/API logging")

	// Disable via TOML and reload, then re-enable: re-enabling emits the tier notice again.
	logBuf.Reset()
	writeTestFile(t, cfgPath, "debug = true\nRedactMessageLogs = \"off\"\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, RedactLogOff, cfg.Current().RedactMessageLogs)
	assert.Equal(t, RedactLogOff, cfg.RedactMessageLogsLevel())
	assert.NotContains(t, logBuf.String(), "RedactMessageLogs=")

	logBuf.Reset()
	writeTestFile(t, cfgPath, "debug = false\nRedactMessageLogs = \"content\"\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, RedactLogContent, cfg.RedactMessageLogsLevel())
	assert.Contains(t, logBuf.String(), "RedactMessageLogs=content is enabled")
}

func TestRedactMessageLogsInvalidValuesAndNilLogger(t *testing.T) {
	var logBuf bytes.Buffer

	prevLogger := getLogger()
	l := logrus.New()
	l.SetOutput(&logBuf)
	SetLogger(logrus.NewEntry(l))
	t.Cleanup(func() { SetLogger(prevLogger) })

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")
	writeTestFile(t, cfgPath, "debug = false\n")

	cfg, err := Load(cfgPath, pflag.NewFlagSet("test-redact-invalid", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	cfg.Close()

	// Invalid non-empty values (typo, TOML bool, int, array) warn and fail safe to "all".
	for _, tc := range []struct {
		name string
		toml string
	}{
		{"typo", "debug = true\nRedactMessageLogs = \"typo-tier\"\n"},
		{"bool-true", "debug = true\nRedactMessageLogs = true\n"},
		{"bool-false", "debug = true\nRedactMessageLogs = false\n"},
		{"int-1", "debug = true\nRedactMessageLogs = 1\n"},
		{"array", "debug = true\nRedactMessageLogs = [\"users\"]\n"},
	} {
		logBuf.Reset()
		writeTestFile(t, cfgPath, tc.toml)

		err = cfg.Reload()
		if err != nil {
			t.Fatal(err)
		}

		assert.Equal(t, RedactLogAll, cfg.RedactMessageLogsLevel(), tc.name)
		assert.Contains(t, logBuf.String(), "invalid RedactMessageLogs value", tc.name)

		// Unchanged invalid value on reload does not spam duplicate warnings.
		logBuf.Reset()

		err = cfg.Reload()
		if err != nil {
			t.Fatal(err)
		}

		assert.NotContains(t, logBuf.String(), "invalid RedactMessageLogs value", tc.name)
	}

	// Resetting to valid ("") then returning to the same invalid value re-emits the warning.
	writeTestFile(t, cfgPath, "debug = false\nRedactMessageLogs = \"\"\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, RedactLogOff, cfg.RedactMessageLogsLevel())

	logBuf.Reset()
	writeTestFile(t, cfgPath, "debug = true\nRedactMessageLogs = \"typo-tier\"\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, RedactLogAll, cfg.RedactMessageLogsLevel())
	assert.Contains(t, logBuf.String(), "invalid RedactMessageLogs value")

	// Loading an invalid value with nil logger must not poison lastRedactInvalid
	// once a logger is attached and Reload runs.
	nilLogPath := filepath.Join(t.TempDir(), "nil-logger.toml")
	writeTestFile(t, nilLogPath, "RedactMessageLogs = \"bad-boot\"\n")

	SetLogger(nil)

	cfgNilLog, err := Load(nilLogPath, pflag.NewFlagSet("test-nil-log", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	cfgNilLog.Close()
	assert.Equal(t, RedactLogAll, cfgNilLog.RedactMessageLogsLevel())

	logBuf.Reset()
	SetLogger(logrus.NewEntry(l))

	err = cfgNilLog.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, logBuf.String(), "invalid RedactMessageLogs value")

	// Failed Reload() validation preserves the active RedactMessageLogs level
	// and warning deduplication state untouched.
	logBuf.Reset()
	writeTestFile(t, cfgPath, "RedactMessageLogs = \"off\"\nProfilingSummaryInterval = \"not-a-duration\"\n")

	err = cfg.Reload()
	if err == nil {
		t.Fatal("expected Reload to fail on invalid ProfilingSummaryInterval")
	}

	assert.Equal(t, RedactLogAll, cfg.RedactMessageLogsLevel())
	assert.NotContains(t, logBuf.String(), "RedactMessageLogs=")
}

func TestRedactMessageLogsFlagsEnvRevertAndIncludeConfig(t *testing.T) {
	newRedactFlagSet := func(name string) *pflag.FlagSet {
		goFS := flag.NewFlagSet(name+"-go", flag.ContinueOnError)
		goFS.String("redact-logs", "off", "")

		fs := pflag.NewFlagSet(name, pflag.ContinueOnError)
		fs.AddGoFlagSet(goFS)

		return fs
	}

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")
	writeTestFile(t, cfgPath, "debug = true\nRedactMessageLogs = \"off\"\n")

	// Both space-separated ("--redact-logs all") and "="-separated ("--redact-logs=users")
	// work identically and override TOML.
	cliCases := []struct {
		name     string
		toml     string
		args     []string
		want     RedactLogLevel
		wantArgs int
	}{
		{"space-all", "RedactMessageLogs = \"off\"\n", []string{"--redact-logs", "all"}, RedactLogAll, 0},
		{"space-users", "RedactMessageLogs = \"off\"\n", []string{"--redact-logs", "users"}, RedactLogUsers, 0},
		{"space-content", "RedactMessageLogs = \"off\"\n", []string{"--redact-logs", "content"}, RedactLogContent, 0},
		{"space-off", "RedactMessageLogs = \"all\"\n", []string{"--redact-logs", "off"}, RedactLogOff, 0},
		{"eq-users", "RedactMessageLogs = \"off\"\n", []string{"--redact-logs=users"}, RedactLogUsers, 0},
		{"eq-off", "RedactMessageLogs = \"all\"\n", []string{"--redact-logs=off"}, RedactLogOff, 0},
		{"eq-empty", "RedactMessageLogs = \"all\"\n", []string{"--redact-logs="}, RedactLogOff, 0},
		{"eq-typo-fails-safe", "RedactMessageLogs = \"off\"\n", []string{"--redact-logs=typo"}, RedactLogAll, 0},
	}

	for _, tc := range cliCases {
		writeTestFile(t, cfgPath, tc.toml)

		fs := newRedactFlagSet("test-redact-" + tc.name)

		err := fs.Parse(tc.args)
		if err != nil {
			t.Fatalf("%s: Parse(%v): %v", tc.name, tc.args, err)
		}

		assert.Equal(t, tc.wantArgs, fs.NArg(), tc.name)

		cfgCLI, loadErr := Load(cfgPath, fs)
		if loadErr != nil {
			t.Fatalf("%s: Load: %v", tc.name, loadErr)
		}

		cfgCLI.Close()
		assert.Equal(t, tc.want, cfgCLI.Current().RedactMessageLogs, tc.name)
		assert.Equal(t, tc.want, cfgCLI.RedactMessageLogsLevel(), tc.name)
	}

	// Environment variable MATTERIRCD_REDACT_MESSAGE_LOGS accepts tiered strings.
	writeTestFile(t, cfgPath, "debug = true\n")
	t.Setenv("MATTERIRCD_REDACT_MESSAGE_LOGS", "users")

	cfgEnv, err := Load(cfgPath, newRedactFlagSet("test-redact-env"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfgEnv.Close)
	assert.Equal(t, RedactLogUsers, cfgEnv.Current().RedactMessageLogs)
	assert.Equal(t, RedactLogUsers, cfgEnv.RedactMessageLogsLevel())

	// Removing RedactMessageLogs from TOML on reload reverts it to off.
	t.Setenv("MATTERIRCD_REDACT_MESSAGE_LOGS", "")
	writeTestFile(t, cfgPath, "RedactMessageLogs = \"all\"\n")

	cfgRevert, err := Load(cfgPath, newRedactFlagSet("test-redact-revert"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfgRevert.Close)
	assert.Equal(t, RedactLogAll, cfgRevert.RedactMessageLogsLevel())

	writeTestFile(t, cfgPath, "debug = true\n")

	err = cfgRevert.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, RedactLogOff, cfgRevert.Current().RedactMessageLogs)
	assert.Equal(t, RedactLogOff, cfgRevert.RedactMessageLogsLevel())

	// IncludeConfig override upgrades RedactMessageLogs.
	incPath := filepath.Join(t.TempDir(), "override.toml")
	writeTestFile(t, incPath, "RedactMessageLogs = \"all\"\n")
	writeTestFile(t, cfgPath, "RedactMessageLogs = \"off\"\nIncludeConfig = \""+filepath.ToSlash(incPath)+"\"\n")

	cfgInc, err := Load(cfgPath, pflag.NewFlagSet("test-redact-inc", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfgInc.Close)
	assert.Equal(t, RedactLogAll, cfgInc.RedactMessageLogsLevel())

	// MATTERIRCD_REDACTMESSAGELOGS (no underscores) also binds cleanly.
	writeTestFile(t, cfgPath, "debug = true\n")
	t.Setenv("MATTERIRCD_REDACTMESSAGELOGS", "all")

	cfgEnvCompact, err := Load(cfgPath, pflag.NewFlagSet("test-redact-env-compact", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfgEnvCompact.Close)
	assert.Equal(t, RedactLogAll, cfgEnvCompact.RedactMessageLogsLevel())
}
