package config

import (
	"math"
	"strconv"
	"strings"
	"time"
)

func (c *Config) buildMediaConfig() MediaConfig {
	bind := strings.TrimSpace(c.v.GetString("media.Bind"))
	if bind == "" {
		bind = DefaultMediaBind
	}

	baseURL := strings.TrimRight(strings.TrimSpace(c.getFirstString("media.BaseURL", "media.base_url")), "/")
	dir := expandHomePath(strings.TrimSpace(c.v.GetString("media.Dir")))
	tlsCert := expandHomePath(strings.TrimSpace(c.getFirstString("media.TLSCert", "media.tls_cert")))
	tlsKey := expandHomePath(strings.TrimSpace(c.getFirstString("media.TLSKey", "media.tls_key")))

	ttl := c.resolveMediaDuration(DefaultMediaTTL, "media.TTL")
	maxSize := c.resolveMediaByteSize(DefaultMediaMaxSize, "media.MaxSize", "media.max_size")
	maxCacheBytes := c.resolveMediaByteSize(DefaultMediaMaxCacheBytes, "media.MaxCacheBytes", "media.max_cache_bytes")
	maxEntries := c.resolveMediaPositiveInt(DefaultMediaMaxCacheEntries, "media.MaxCacheEntries", "media.max_cache_entries")

	return MediaConfig{
		Enabled:         c.v.GetBool("media.Enabled"),
		Bind:            bind,
		BaseURL:         baseURL,
		Dir:             dir,
		TTL:             ttl,
		MaxSize:         maxSize,
		MaxCacheEntries: maxEntries,
		MaxCacheBytes:   maxCacheBytes,
		TLS:             c.v.GetBool("media.TLS"),
		TLSCert:         tlsCert,
		TLSKey:          tlsKey,
	}
}

func (c *Config) resolveMediaDuration(fallback time.Duration, key string) time.Duration {
	if !c.v.IsSet(key) {
		return fallback
	}

	d, err := parseConfigDuration(key, c.v.Get(key))
	if err == nil && d > 0 {
		return d
	}

	if l := getLogger(); l != nil {
		l.Warnf("invalid duration %q=%v, using default %s", key, c.v.Get(key), fallback)
	}

	return fallback
}

func (c *Config) resolveMediaPositiveInt(fallback int, keys ...string) int {
	for _, k := range keys {
		if !c.v.IsSet(k) {
			continue
		}

		v := c.v.GetInt(k)
		if v > 0 {
			return v
		}

		if l := getLogger(); l != nil {
			l.Warnf("invalid integer %q=%v, using default %d", k, c.v.Get(k), fallback)
		}

		return fallback
	}

	return fallback
}

func (c *Config) resolveMediaByteSize(fallback int64, keys ...string) int64 {
	for _, k := range keys {
		if !c.v.IsSet(k) {
			continue
		}

		raw := c.v.Get(k)
		if raw == nil {
			continue
		}

		if size, ok := parseByteSize(raw); ok && size > 0 {
			return size
		}

		if l := getLogger(); l != nil {
			l.Warnf("invalid byte size %q=%v, using default %d", k, raw, fallback)
		}

		return fallback
	}

	return fallback
}

// parseByteSize parses integer byte counts or human-readable sizes such as
// "50MB", "50MiB", "10M", "512KB", or "1GB" using binary (1024-based) units.
func parseByteSize(raw any) (int64, bool) {
	switch v := raw.(type) {
	case int:
		if v <= 0 {
			return 0, false
		}

		return int64(v), true
	case int64:
		if v <= 0 {
			return 0, false
		}

		return v, true
	case uint64:
		if v == 0 || v > math.MaxInt64 {
			return 0, false
		}

		return int64(v), true
	case float64:
		if v < 1 || math.IsNaN(v) || math.IsInf(v, 0) || v >= float64(math.MaxInt64) || math.Trunc(v) != v {
			return 0, false
		}

		return int64(v), true
	case string:
		return parseByteSizeString(v)
	default:
		return 0, false
	}
}

func parseByteSizeString(s string) (int64, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return 0, false
	}

	idx := 0
	for idx < len(trimmed) && (trimmed[idx] >= '0' && trimmed[idx] <= '9') {
		idx++
	}

	if idx == 0 {
		return 0, false
	}

	num, err := strconv.ParseInt(trimmed[:idx], 10, 64)
	if err != nil || num <= 0 {
		return 0, false
	}

	unit := strings.ToUpper(strings.TrimSpace(trimmed[idx:]))

	var mult int64

	switch unit {
	case "", "B":
		mult = 1
	case "K", "KB", "KIB":
		mult = 1024
	case "M", "MB", "MIB":
		mult = 1024 * 1024
	case "G", "GB", "GIB":
		mult = 1024 * 1024 * 1024
	default:
		return 0, false
	}

	if num > math.MaxInt64/mult {
		return 0, false
	}

	return num * mult, true
}
