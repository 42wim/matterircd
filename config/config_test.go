package config

import (
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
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
