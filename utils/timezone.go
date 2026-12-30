package utils

import (
	"strings"
	"sync"
	"time"
)

const (
	// maxValidTimezones covers all ~590 IANA zoneinfo entries and legacy aliases.
	maxValidTimezones = 600
	// maxInvalidTimezones bounds negative caching for malformed timezone names.
	maxInvalidTimezones = 128
	// maxTimezoneNameLen caps lookup inputs above the longest IANA zone name (~32B).
	maxTimezoneNameLen = 64
)

var (
	tzCacheMu      sync.RWMutex
	validTZCache   = make(map[string]*time.Location, 64)
	invalidTZCache = make(map[string]struct{}, 16)
)

// LoadLocation resolves an IANA timezone name using a bounded in-memory cache.
// Empty strings return (nil, false) without touching the cache or disk.
// Both valid locations and invalid names are cached within fixed caps so
// on-demand WHOIS/AWAY lookups do not repeatedly read /usr/share/zoneinfo.
func LoadLocation(tz string) (*time.Location, bool) {
	tz = strings.TrimSpace(tz)
	if tz == "" || len(tz) > maxTimezoneNameLen {
		return nil, false
	}

	switch tz {
	case "UTC":
		return time.UTC, true
	case "Local":
		return time.Local, true
	}

	tzCacheMu.RLock()

	if loc, ok := validTZCache[tz]; ok {
		tzCacheMu.RUnlock()

		return loc, true
	}

	if _, bad := invalidTZCache[tz]; bad {
		tzCacheMu.RUnlock()

		return nil, false
	}

	tzCacheMu.RUnlock()

	loc, err := time.LoadLocation(tz)

	tzCacheMu.Lock()
	if err == nil && loc != nil {
		if len(validTZCache) < maxValidTimezones {
			validTZCache[tz] = loc
		}

		tzCacheMu.Unlock()

		return loc, true
	}

	if len(invalidTZCache) >= maxInvalidTimezones {
		clear(invalidTZCache)
	}

	invalidTZCache[strings.Clone(tz)] = struct{}{}

	tzCacheMu.Unlock()

	return nil, false
}

// ResolveViewerLocation returns the *time.Location for viewerTZ when valid,
// falling back to time.Local when unset or invalid.
func ResolveViewerLocation(viewerTZ string) *time.Location {
	if loc, ok := LoadLocation(viewerTZ); ok {
		return loc
	}

	return time.Local
}

// FormatLocalTime formats now as "15:04" in tz, or returns "" when tz is unset
// or invalid.
func FormatLocalTime(tz string, now time.Time) string {
	loc, ok := LoadLocation(tz)
	if !ok {
		return ""
	}

	return now.In(loc).Format("15:04")
}

// FormatLocalTimeInLocation formats now as "15:04" in loc, or returns "" when
// loc is nil.
func FormatLocalTimeInLocation(loc *time.Location, now time.Time) string {
	if loc == nil {
		return ""
	}

	return now.In(loc).Format("15:04")
}

// FormatCustomStatus formats baseText with an optional expiry suffix computed
// in viewerTZ (falling back to time.Local) and annotated with the user's own
// local expiry time when userLoc differs from viewerLoc.
// Returns "" if baseText is empty or expiresAt is non-zero and not after now.
func FormatCustomStatus(baseText string, expiresAt time.Time, viewerTZ string, userLoc *time.Location, now time.Time) string {
	baseText = strings.TrimSpace(baseText)
	if baseText == "" {
		return ""
	}

	if expiresAt.IsZero() {
		return baseText
	}

	if !expiresAt.After(now) {
		return ""
	}

	return FormatCustomStatusWithLocations(baseText, expiresAt, ResolveViewerLocation(viewerTZ), userLoc, now)
}

// FormatCustomStatusWithLocations is FormatCustomStatus accepting a pre-resolved
// viewerLoc (defaulting to time.Local when nil), useful for bridges that also
// support fixed UTC offset fallbacks (e.g., Slack TZOffset).
func FormatCustomStatusWithLocations(baseText string, expiresAt time.Time, viewerLoc, userLoc *time.Location, now time.Time) string {
	baseText = strings.TrimSpace(baseText)
	if baseText == "" {
		return ""
	}

	if expiresAt.IsZero() {
		return baseText
	}

	if !expiresAt.After(now) {
		return ""
	}

	if viewerLoc == nil {
		viewerLoc = time.Local
	}

	nowViewer := now.In(viewerLoc)
	expViewer := expiresAt.In(viewerLoc)
	timeStr := expViewer.Format("15:04")

	nowDate := time.Date(nowViewer.Year(), nowViewer.Month(), nowViewer.Day(), 0, 0, 0, 0, time.UTC)
	expDate := time.Date(expViewer.Year(), expViewer.Month(), expViewer.Day(), 0, 0, 0, 0, time.UTC)
	daysDiff := int(expDate.Sub(nowDate) / (24 * time.Hour))

	var dateStr string

	switch daysDiff {
	case 0:
		dateStr = "Today at " + timeStr
	case 1:
		dateStr = "Tomorrow at " + timeStr
	default:
		dateStr = expViewer.Format("Mon, 02 Jan 15:04")
	}

	if userLoc != nil {
		expUser := expiresAt.In(userLoc)
		userTimeStr := expUser.Format("15:04")
		sameDay := expUser.Year() == expViewer.Year() && expUser.YearDay() == expViewer.YearDay()

		if !sameDay {
			dateStr += ", local time: " + expUser.Format("Mon, 02 Jan 15:04")
		} else if userTimeStr != timeStr {
			dateStr += ", local time: " + userTimeStr
		}
	}

	return baseText + " (Until " + dateStr + ")"
}
