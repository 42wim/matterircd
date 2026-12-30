package config

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func TestMediaConfigDefaultsAndParsing(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "matterircd.toml")
	writeTestFile(t, cfgPath, "")

	cfg, err := Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfg.Close)

	mc := cfg.Media()
	assert.False(t, mc.Enabled)
	assert.Equal(t, DefaultMediaBind, mc.Bind)
	assert.Empty(t, mc.BaseURL)
	assert.Empty(t, mc.Dir)
	assert.Equal(t, DefaultMediaTTL, mc.TTL)
	assert.Equal(t, int64(DefaultMediaMaxSize), mc.MaxSize)
	assert.Equal(t, DefaultMediaMaxCacheEntries, mc.MaxCacheEntries)
	assert.Equal(t, int64(DefaultMediaMaxCacheBytes), mc.MaxCacheBytes)
	assert.False(t, mc.TLS)

	writeTestFile(t, cfgPath, `[media]
Enabled = true
Bind = "127.0.0.1:9090"
BaseURL = "https://media.example.com/"
Dir = "/tmp/matterircd-media"
TTL = "6h"
MaxSize = "25MB"
MaxCacheEntries = 256
MaxCacheBytes = "64MiB"
TLS = true
TLSCert = "/etc/ssl/media.crt"
TLSKey = "/etc/ssl/media.key"
`)

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	mc = cfg.Media()
	assert.True(t, mc.Enabled)
	assert.Equal(t, "127.0.0.1:9090", mc.Bind)
	assert.Equal(t, "https://media.example.com", mc.BaseURL)
	assert.Equal(t, "/tmp/matterircd-media", mc.Dir)
	assert.Equal(t, 6*time.Hour, mc.TTL)
	assert.Equal(t, int64(25*1024*1024), mc.MaxSize)
	assert.Equal(t, 256, mc.MaxCacheEntries)
	assert.Equal(t, int64(64*1024*1024), mc.MaxCacheBytes)
	assert.True(t, mc.TLS)
	assert.Equal(t, "/etc/ssl/media.crt", mc.TLSCert)
	assert.Equal(t, "/etc/ssl/media.key", mc.TLSKey)

	// Reloading an empty config reverts values back to defaults cleanly.
	writeTestFile(t, cfgPath, "")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	mc = cfg.Media()
	assert.False(t, mc.Enabled)
	assert.Equal(t, DefaultMediaBind, mc.Bind)
	assert.Equal(t, DefaultMediaTTL, mc.TTL)
	assert.Equal(t, int64(DefaultMediaMaxSize), mc.MaxSize)
	assert.Equal(t, DefaultMediaMaxCacheEntries, mc.MaxCacheEntries)
	assert.Equal(t, int64(DefaultMediaMaxCacheBytes), mc.MaxCacheBytes)
}

func TestMediaConfigSnakeCaseIncludeAndEnv(t *testing.T) {
	dir := t.TempDir()
	incPath := filepath.Join(dir, "media.toml")
	writeTestFile(t, incPath, `
enabled = true
bind = "127.0.0.1:9191"
base_url = "https://snake.example.com/"
dir = "~/media-dl"
ttl = "3h"
max_size = "12MB"
max_cache_entries = 128
max_cache_bytes = "32MiB"
tls = true
tls_cert = "/etc/ssl/snake.crt"
tls_key = "/etc/ssl/snake.key"
`)

	cfgPath := filepath.Join(dir, "matterircd.toml")
	writeTestFile(t, cfgPath, "[media]\ninclude_config = \"media.toml\"\n")

	cfg, err := Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfg.Close)

	mc := cfg.Media()
	assert.True(t, mc.Enabled)
	assert.Equal(t, "127.0.0.1:9191", mc.Bind)
	assert.Equal(t, "https://snake.example.com", mc.BaseURL)
	assert.NotEqual(t, "~/media-dl", mc.Dir)
	assert.Equal(t, 3*time.Hour, mc.TTL)
	assert.Equal(t, int64(12*1024*1024), mc.MaxSize)
	assert.Equal(t, 128, mc.MaxCacheEntries)
	assert.Equal(t, int64(32*1024*1024), mc.MaxCacheBytes)
	assert.True(t, mc.TLS)
	assert.Equal(t, "/etc/ssl/snake.crt", mc.TLSCert)
	assert.Equal(t, "/etc/ssl/snake.key", mc.TLSKey)

	// Invalid TTL, MaxSize, and MaxCacheEntries fall back to defaults.
	writeTestFile(t, cfgPath, "[media]\nTTL = \"-5s\"\nMaxSize = \"bogus\"\nMaxCacheEntries = -3\n")

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	mc = cfg.Media()
	assert.Equal(t, DefaultMediaTTL, mc.TTL)
	assert.Equal(t, int64(DefaultMediaMaxSize), mc.MaxSize)
	assert.Equal(t, DefaultMediaMaxCacheEntries, mc.MaxCacheEntries)

	// Environment variable overrides take precedence over PascalCase TOML keys.
	t.Setenv("MATTERIRCD_MEDIA_MAX_SIZE", "8MB")
	t.Setenv("MATTERIRCD_MEDIA_MAX_CACHE_ENTRIES", "64")
	t.Setenv("MATTERIRCD_MEDIA_BASE_URL", "https://env.example.com/")

	envCfgPath := filepath.Join(dir, "env.toml")
	writeTestFile(t, envCfgPath, "[media]\nMaxSize = \"50MB\"\nMaxCacheEntries = 512\nBaseURL = \"https://toml.example.com\"\n")

	envCfg, err := Load(envCfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(envCfg.Close)

	assert.Equal(t, int64(8*1024*1024), envCfg.Media().MaxSize)
	assert.Equal(t, 64, envCfg.Media().MaxCacheEntries)
	assert.Equal(t, "https://env.example.com", envCfg.Media().BaseURL)
}

func TestParseByteSize(t *testing.T) {
	tests := []struct {
		in   any
		want int64
		ok   bool
	}{
		{in: 1024, want: 1024, ok: true},
		{in: -5, want: 0, ok: false},
		{in: int64(4096), want: 4096, ok: true},
		{in: int64(-1), want: 0, ok: false},
		{in: uint64(0), want: 0, ok: false},
		{in: uint64(math.MaxUint64), want: 0, ok: false},
		{in: float64(1024), want: 1024, ok: true},
		{in: float64(0.5), want: 0, ok: false},
		{in: float64(10.5), want: 0, ok: false},
		{in: float64(1 << 63), want: 0, ok: false},
		{in: math.NaN(), want: 0, ok: false},
		{in: math.Inf(1), want: 0, ok: false},
		{in: "512KB", want: 512 * 1024, ok: true},
		{in: " 50 MB ", want: 50 * 1024 * 1024, ok: true},
		{in: "10m", want: 10 * 1024 * 1024, ok: true},
		{in: "2GiB", want: 2 * 1024 * 1024 * 1024, ok: true},
		{in: "100B", want: 100, ok: true},
		{in: "9000000000GB", want: 0, ok: false},
		{in: "0", want: 0, ok: false},
		{in: "-5MB", want: 0, ok: false},
		{in: "bad", want: 0, ok: false},
	}

	for _, tc := range tests {
		got, ok := parseByteSize(tc.in)
		assert.Equal(t, tc.ok, ok, "input=%v", tc.in)
		assert.Equal(t, tc.want, got, "input=%v", tc.in)
	}
}
