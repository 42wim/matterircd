package config

import (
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
}

func TestParseByteSize(t *testing.T) {
	tests := []struct {
		in   any
		want int64
		ok   bool
	}{
		{in: 1024, want: 1024, ok: true},
		{in: int64(4096), want: 4096, ok: true},
		{in: "512KB", want: 512 * 1024, ok: true},
		{in: "50MB", want: 50 * 1024 * 1024, ok: true},
		{in: "2GiB", want: 2 * 1024 * 1024 * 1024, ok: true},
		{in: "100B", want: 100, ok: true},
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
