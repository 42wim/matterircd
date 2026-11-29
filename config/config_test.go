package config

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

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

	mainCfg := filepath.Join(dir, "matterircd.toml")
	mainContent := `[ai]
enabled = true
provider = "copilot"
include_config = ` + strconv.Quote(aiInc) + `

[matrix]
DefaultProvider = "ubuntu.com"
IncludeConfig = "matrix-e2ee.toml"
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
