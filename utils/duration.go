package utils

import (
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	dayDuration  = uint64(24 * time.Hour)
	weekDuration = uint64(7 * 24 * time.Hour)
	maxMag       = uint64(1 << 63)
)

var durationUnitMap = map[string]uint64{
	"ns": uint64(time.Nanosecond),
	"us": uint64(time.Microsecond),
	"µs": uint64(time.Microsecond), // U+00B5 = micro symbol
	"μs": uint64(time.Microsecond), // U+03BC = Greek letter mu
	"ms": uint64(time.Millisecond),
	"s":  uint64(time.Second),
	"m":  uint64(time.Minute),
	"h":  uint64(time.Hour),
	"d":  dayDuration,
	"w":  weekDuration,
}

// ParseDuration parses a duration string using Go's time.ParseDuration syntax
// plus "d" (24h) and "w" (7*24h) units (e.g. "90d", "2w", "1d12h", "1.5d").
func ParseDuration(s string) (time.Duration, error) {
	if !strings.ContainsAny(s, "dw") {
		return time.ParseDuration(s)
	}

	orig := s

	if s == "" {
		return 0, fmt.Errorf("time: invalid duration %q", orig)
	}

	neg := false
	if s[0] == '-' || s[0] == '+' {
		neg = s[0] == '-'
		s = s[1:]
	}

	if s == "0" {
		return 0, nil
	}

	if s == "" {
		return 0, fmt.Errorf("time: invalid duration %q", orig)
	}

	var d uint64

	for s != "" {
		v, rest, err := parseDurationSegment(s, orig)
		if err != nil {
			return 0, err
		}

		if v > maxMag-d {
			return 0, fmt.Errorf("time: invalid duration %q", orig)
		}

		d += v
		s = rest
	}

	if neg {
		if d == maxMag {
			return math.MinInt64, nil
		}

		return -time.Duration(d), nil
	}

	if d > math.MaxInt64 {
		return 0, fmt.Errorf("time: invalid duration %q", orig)
	}

	return time.Duration(d), nil
}

func parseDurationUnit(s, orig string) (uint64, string, error) {
	i := 0
	for ; i < len(s); i++ {
		c := s[i]
		if c == '.' || ('0' <= c && c <= '9') {
			break
		}
	}

	if i == 0 {
		return 0, "", fmt.Errorf("time: missing unit in duration %q", orig)
	}

	u := s[:i]

	unit, ok := durationUnitMap[u]
	if !ok {
		return 0, "", fmt.Errorf("time: unknown unit %q in duration %q", u, orig)
	}

	return unit, s[i:], nil
}

func parseDurationSegment(s, orig string) (uint64, string, error) {
	if s[0] != '.' && (s[0] < '0' || s[0] > '9') {
		return 0, "", fmt.Errorf("time: invalid duration %q", orig)
	}

	pl := len(s)

	v, s, overflow := leadingDurationInt(s)
	if overflow {
		return 0, "", fmt.Errorf("time: invalid duration %q", orig)
	}

	pre := pl != len(s)

	var (
		f     uint64
		scale float64 = 1
		post  bool
	)

	if s != "" && s[0] == '.' {
		s = s[1:]
		pl = len(s)
		f, scale, s = leadingDurationFraction(s)
		post = pl != len(s)
	}

	if !pre && !post {
		return 0, "", fmt.Errorf("time: invalid duration %q", orig)
	}

	unit, rest, err := parseDurationUnit(s, orig)
	if err != nil {
		return 0, "", err
	}

	if v > (maxMag-1)/unit {
		return 0, "", fmt.Errorf("time: invalid duration %q", orig)
	}

	v *= unit

	if f > 0 {
		frac := uint64(float64(f) * (float64(unit) / scale))
		if frac > maxMag-v {
			return 0, "", fmt.Errorf("time: invalid duration %q", orig)
		}

		v += frac
	}

	return v, rest, nil
}

func leadingDurationInt(s string) (uint64, string, bool) {
	var x uint64

	i := 0
	for ; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			break
		}

		if x > (maxMag-1)/10 {
			return 0, "", true
		}

		x = x*10 + uint64(c) - '0'
		if x > maxMag {
			return 0, "", true
		}
	}

	return x, s[i:], false
}

func leadingDurationFraction(s string) (uint64, float64, string) {
	var (
		x        uint64
		scale    float64 = 1
		overflow bool
	)

	i := 0
	for ; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			break
		}

		if overflow {
			continue
		}

		if x > (maxMag-1)/10 {
			overflow = true

			continue
		}

		y := x*10 + uint64(c) - '0'
		if y > maxMag {
			overflow = true

			continue
		}

		x = y
		scale *= 10
	}

	return x, scale, s[i:]
}
