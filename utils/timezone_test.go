package utils

import (
	"sync"
	"testing"
	"time"
)

func TestLoadLocationSpecialAndValid(t *testing.T) {
	if loc, ok := LoadLocation(""); ok || loc != nil {
		t.Fatalf("expected (nil, false) for empty tz, got (%v, %v)", loc, ok)
	}

	if loc, ok := LoadLocation("   "); ok || loc != nil {
		t.Fatalf("expected (nil, false) for whitespace tz, got (%v, %v)", loc, ok)
	}

	if loc, ok := LoadLocation("UTC"); !ok || loc != time.UTC {
		t.Fatalf("expected (UTC, true), got (%v, %v)", loc, ok)
	}

	if loc, ok := LoadLocation("Local"); !ok || loc != time.Local {
		t.Fatalf("expected (Local, true), got (%v, %v)", loc, ok)
	}

	loc1, ok := LoadLocation("Australia/Sydney")
	if !ok || loc1 == nil {
		t.Fatalf("expected valid Australia/Sydney, got (%v, %v)", loc1, ok)
	}

	loc2, ok := LoadLocation("Australia/Sydney")
	if !ok || loc2 != loc1 {
		t.Fatalf("expected cached pointer identity, got %p vs %p", loc2, loc1)
	}
}

func TestLoadLocationNegativeAndConcurrent(t *testing.T) {
	if badLoc, ok := LoadLocation("Invalid/Zone_Test"); ok || badLoc != nil {
		t.Fatalf("expected (nil, false) for invalid tz, got (%v, %v)", badLoc, ok)
	}

	tzCacheMu.RLock()

	_, negCached := invalidTZCache["Invalid/Zone_Test"]

	tzCacheMu.RUnlock()

	if !negCached {
		t.Fatal("expected invalid timezone to be negatively cached")
	}

	// Verify repeat negative hit and concurrent safety under -race.
	var wg sync.WaitGroup

	for range 16 {
		wg.Go(func() {
			for range 100 {
				_, _ = LoadLocation("America/New_York")
				_, _ = LoadLocation("Invalid/Zone_Test")
			}
		})
	}

	wg.Wait()
}

func TestFormatLocalTimeAndCustomStatus(t *testing.T) {
	now := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC) // 13:00 AEDT, 21:00 EST (Dec 17)

	if got := FormatLocalTime("Australia/Sydney", now); got != "13:00" {
		t.Fatalf("expected 13:00 in Australia/Sydney, got %q", got)
	}

	if got := FormatLocalTime("", now); got != "" {
		t.Fatalf("expected empty local time for empty tz, got %q", got)
	}

	if got := FormatLocalTime("Invalid/Zone_Test", now); got != "" {
		t.Fatalf("expected empty local time for invalid tz, got %q", got)
	}

	// Empty, no-expiry, and expired statuses return early without calling LoadLocation.
	const uncachedInvalidTZ = "Invalid/Skip_Lookup_CustomStatus_Test"

	if got := FormatCustomStatus("   ", now.Add(time.Hour), uncachedInvalidTZ, nil, now); got != "" {
		t.Fatalf("expected empty string for blank status, got %q", got)
	}

	if got := FormatCustomStatus(":coffee: Break", time.Time{}, uncachedInvalidTZ, nil, now); got != ":coffee: Break" {
		t.Fatalf("unexpected no-expiry status: %q", got)
	}

	if got := FormatCustomStatus(":coffee: Break", now.Add(-time.Minute), uncachedInvalidTZ, nil, now); got != "" {
		t.Fatalf("expected empty string for expired status, got %q", got)
	}

	tzCacheMu.RLock()

	_, lookedUp := invalidTZCache[uncachedInvalidTZ]

	tzCacheMu.RUnlock()

	if lookedUp {
		t.Fatalf("expected FormatCustomStatus not to resolve %q for empty/no-expiry/expired status", uncachedInvalidTZ)
	}

	// Today in viewer TZ (Australia/Sydney) with different user TZ (America/New_York).
	nyLoc, ok := LoadLocation("America/New_York")
	if !ok {
		t.Fatal("expected America/New_York location")
	}

	expToday := time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC) // 17:00 AEDT (Dec 18), 01:00 EST (Dec 18)

	gotToday := FormatCustomStatus(":palm_tree: Lunch", expToday, "Australia/Sydney", nyLoc, now)
	if gotToday != ":palm_tree: Lunch (Until Today at 17:00, local time: 01:00)" {
		t.Fatalf("unexpected today status: %q", gotToday)
	}

	// Tomorrow in viewer TZ with matching user TZ omits duplicate local time.
	sydLoc, ok := LoadLocation("Australia/Sydney")
	if !ok {
		t.Fatal("expected Australia/Sydney location")
	}

	expTomorrow := time.Date(2026, 12, 19, 0, 30, 0, 0, time.UTC) // 11:30 AEDT (Dec 19)

	gotTomorrow := FormatCustomStatus(":palm_tree: OOO", expTomorrow, "Australia/Sydney", sydLoc, now)
	if gotTomorrow != ":palm_tree: OOO (Until Tomorrow at 11:30)" {
		t.Fatalf("unexpected tomorrow status: %q", gotTomorrow)
	}

	// Future date beyond tomorrow uses "Mon, 02 Jan 15:04" in viewer TZ.
	expFuture := time.Date(2027, 1, 3, 21, 0, 0, 0, time.UTC) // Mon, 04 Jan 08:00 AEDT

	gotFuture := FormatCustomStatus(":palm_tree: On a vacation", expFuture, "Australia/Sydney", sydLoc, now)
	if gotFuture != ":palm_tree: On a vacation (Until Mon, 04 Jan 08:00)" {
		t.Fatalf("unexpected future status: %q", gotFuture)
	}
}

func TestFormatCustomStatusDSTSpringForward(t *testing.T) {
	sydLoc, ok := LoadLocation("Australia/Sydney")
	if !ok {
		t.Fatal("expected Australia/Sydney location")
	}

	// 2026-10-04 is a 23-hour DST spring-forward day in Australia/Sydney (02:00 AEST -> 03:00 AEDT).
	now := time.Date(2026, 10, 4, 10, 0, 0, 0, sydLoc)
	expTomorrow := time.Date(2026, 10, 5, 9, 0, 0, 0, sydLoc)
	expTwoDays := time.Date(2026, 10, 6, 9, 0, 0, 0, sydLoc)

	gotTomorrow := FormatCustomStatusWithLocations("OOO", expTomorrow, sydLoc, sydLoc, now)
	if gotTomorrow != "OOO (Until Tomorrow at 09:00)" {
		t.Fatalf("unexpected spring-forward tomorrow status: %q", gotTomorrow)
	}

	gotTwoDays := FormatCustomStatusWithLocations("OOO", expTwoDays, sydLoc, sydLoc, now)
	if gotTwoDays != "OOO (Until Tue, 06 Oct 09:00)" {
		t.Fatalf("unexpected spring-forward +2 day status: %q", gotTwoDays)
	}

	// 2026-04-05 is a 25-hour DST fall-back day in Australia/Sydney (03:00 AEDT -> 02:00 AEST).
	nowFall := time.Date(2026, 4, 5, 10, 0, 0, 0, sydLoc)
	expFallTomorrow := time.Date(2026, 4, 6, 9, 0, 0, 0, sydLoc)

	gotFallTomorrow := FormatCustomStatusWithLocations("OOO", expFallTomorrow, sydLoc, sydLoc, nowFall)
	if gotFallTomorrow != "OOO (Until Tomorrow at 09:00)" {
		t.Fatalf("unexpected fall-back tomorrow status: %q", gotFallTomorrow)
	}
}

func BenchmarkLoadLocationHit(b *testing.B) {
	_, _ = LoadLocation("Australia/Sydney")

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_, _ = LoadLocation("Australia/Sydney")
	}
}

func BenchmarkLoadLocationNegativeHit(b *testing.B) {
	_, _ = LoadLocation("Invalid/BenchZone")

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_, _ = LoadLocation("Invalid/BenchZone")
	}
}
