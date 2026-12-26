package config

import (
	"math"
	"strconv"
	"strings"
)

func (c *Config) buildMediaConfig() MediaConfig {
	bind := strings.TrimSpace(c.getFirstString("media.Bind", "media.bind"))
	if bind == "" {
		bind = DefaultMediaBind
	}

	baseURL := strings.TrimRight(strings.TrimSpace(c.getFirstString("media.BaseURL", "media.base_url")), "/")
	dir := expandHomePath(strings.TrimSpace(c.getFirstString("media.Dir", "media.dir")))
	tlsCert := expandHomePath(strings.TrimSpace(c.getFirstString("media.TLSCert", "media.tls_cert")))
	tlsKey := expandHomePath(strings.TrimSpace(c.getFirstString("media.TLSKey", "media.tls_key")))

	ttl := c.v.GetDuration("media.TTL")
	if ttl <= 0 {
		ttl = DefaultMediaTTL
	}

	maxSize := c.resolveMediaByteSize(DefaultMediaMaxSize, "media.MaxSize", "media.max_size")
	maxCacheBytes := c.resolveMediaByteSize(DefaultMediaMaxCacheBytes, "media.MaxCacheBytes", "media.max_cache_bytes")

	maxEntries := c.getFirstInt("media.MaxCacheEntries", "media.max_cache_entries")
	if maxEntries <= 0 {
		maxEntries = DefaultMediaMaxCacheEntries
	}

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
		return int64(v), v > 0
	case int64:
		return v, v > 0
	case uint64:
		if v == 0 || v > math.MaxInt64 {
			return 0, false
		}

		return int64(v), true
	case float64:
		if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) || v > float64(math.MaxInt64) {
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
