package utils

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestParseDurationValid(t *testing.T) {
	const (
		day  = 24 * time.Hour
		week = 7 * 24 * time.Hour
	)

	cases := []struct {
		in   string
		want time.Duration
	}{
		{"0", 0},
		{"+0", 0},
		{"-0", 0},
		{"0d", 0},
		{"0w", 0},
		{"24h", 24 * time.Hour},
		{"1h30m", 90 * time.Minute},
		{"500ms", 500 * time.Millisecond},
		{"10us", 10 * time.Microsecond},
		{"10µs", 10 * time.Microsecond},
		{"10μs", 10 * time.Microsecond},
		{"5ns", 5 * time.Nanosecond},
		{"1d", day},
		{"30d", 30 * day},
		{"90d", 90 * day},
		{"+90d", 90 * day},
		{"-7d", -7 * day},
		{"1w", week},
		{"2w", 2 * week},
		{"-2w", -2 * week},
		{"1w2d3h4m5s", week + 2*day + 3*time.Hour + 4*time.Minute + 5*time.Second},
		{"1.5d", 36 * time.Hour},
		{".5d", 12 * time.Hour},
		{"1.5w", 252 * time.Hour},
		{"2d12h30m", 60*time.Hour + 30*time.Minute},
		{"106751d23h47m16.854775807s", math.MaxInt64},
		{"-106751d23h47m16.854775808s", math.MinInt64},
		{"0." + strings.Repeat("0", 400) + "1d", 0},
	}

	for _, tc := range cases {
		got, err := ParseDuration(tc.in)
		if err != nil {
			t.Errorf("ParseDuration(%q) unexpected error: %v", tc.in, err)

			continue
		}

		if got != tc.want {
			t.Errorf("ParseDuration(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestParseDurationInvalidAndOverflow(t *testing.T) {
	invalid := []string{
		"",
		"+",
		"-",
		".",
		"-.",
		"d",
		"w",
		".d",
		"90days",
		"2weeks",
		"20min",
		"30x",
		"90D",
		"2W",
		"1dw",
		"1d 2h",
		"1d2",
		"1.2.3d",
		"106752d",
		"15251w",
		"999999999999999999999d",
		"106751d23h47m16.854775808s",
		"-106751d23h47m16.854775809s",
		"106751.999999999999999999d",
		"100000d100000d",
	}

	for _, in := range invalid {
		got, err := ParseDuration(in)
		if err == nil {
			t.Errorf("ParseDuration(%q) = %v, want error", in, got)
		}
	}
}
