package irckit

import (
	"sync"
	"time"
)

const (
	// suspendWakePollInterval is how often the shared wake tracker samples the
	// clock to detect system suspend/resume wall-clock jumps.
	suspendWakePollInterval = 10 * time.Second

	// suspendWakeDriftThreshold is the minimum unexplained forward wall-clock
	// jump (beyond elapsed monotonic time or poll interval) treated as a
	// system suspend/resume wake event.
	suspendWakeDriftThreshold = 30 * time.Second

	// suspendWakeWindow is how long after a detected wake event newly arriving
	// disconnects from pre-sleep bridge sessions are attributed to that sleep.
	suspendWakeWindow = 60 * time.Second
)

var (
	wakeMonoEpoch = time.Now()

	// sharedWakeTracker is a process-wide wake detector shared by all active
	// IRC sessions (one background ticker while at least one session is active).
	sharedWakeTracker = newSuspendWakeTracker(suspendWakePollInterval, defaultWakeSample)
)

func defaultWakeSample() (time.Time, time.Duration) {
	now := time.Now()

	return now.Round(0), now.Sub(wakeMonoEpoch)
}

// suspendWakeTracker detects system suspend/resume wall-clock jumps so
// post-wake bridge disconnects backdate disconnectedAt to pre-sleep time
// instead of treating a multi-hour sleep as a brief disconnect within
// DisconnectNoticeGrace.
type suspendWakeTracker struct {
	interval       time.Duration
	driftThreshold time.Duration
	wakeWindow     time.Duration
	sampleFn       func() (time.Time, time.Duration)

	mu             sync.Mutex
	refs           int
	stopCh         chan struct{}
	doneCh         chan struct{}
	hasSample      bool
	lastSampleWall time.Time
	lastSampleMono time.Duration
	lastTickWall   time.Time
	lastWakeAt     time.Time
	lastSleepDelta time.Duration
}

func newSuspendWakeTracker(
	interval time.Duration,
	sampleFn func() (time.Time, time.Duration),
) *suspendWakeTracker {
	if interval <= 0 {
		interval = suspendWakePollInterval
	}

	if sampleFn == nil {
		sampleFn = defaultWakeSample
	}

	return &suspendWakeTracker{
		interval:       interval,
		driftThreshold: suspendWakeDriftThreshold,
		wakeWindow:     suspendWakeWindow,
		sampleFn:       sampleFn,
	}
}

func (w *suspendWakeTracker) sample() (time.Time, time.Duration) {
	if w == nil || w.sampleFn == nil {
		return defaultWakeSample()
	}

	wall, mono := w.sampleFn()

	return wall.Round(0), mono
}

func (w *suspendWakeTracker) now() time.Time {
	wall, _ := w.sample()

	return wall
}

// acquire increments the active-session reference count and starts the
// background poll loop on the 0 -> 1 transition.
func (w *suspendWakeTracker) acquire() {
	if w == nil {
		return
	}

	w.mu.Lock()
	w.refs++

	if w.refs == 1 && w.stopCh == nil {
		wall, mono := w.sample()
		w.hasSample = true
		w.lastSampleWall = wall
		w.lastSampleMono = mono
		w.lastTickWall = wall

		stopCh := make(chan struct{})
		doneCh := make(chan struct{})
		w.stopCh = stopCh
		w.doneCh = doneCh

		go w.run(stopCh, doneCh)
	}

	w.mu.Unlock()
}

// release decrements the active-session reference count and stops and joins
// the background poll loop on the 1 -> 0 transition.
func (w *suspendWakeTracker) release() {
	if w == nil {
		return
	}

	w.mu.Lock()
	if w.refs <= 0 {
		w.mu.Unlock()

		return
	}

	w.refs--
	if w.refs > 0 {
		w.mu.Unlock()

		return
	}

	stopCh := w.stopCh
	doneCh := w.doneCh
	w.stopCh = nil
	w.doneCh = nil
	w.hasSample = false
	w.lastSampleWall = time.Time{}
	w.lastSampleMono = 0
	w.lastTickWall = time.Time{}
	w.lastWakeAt = time.Time{}
	w.lastSleepDelta = 0
	w.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}

	if doneCh != nil {
		<-doneCh
	}
}

func (w *suspendWakeTracker) run(stopCh <-chan struct{}, doneCh chan<- struct{}) {
	defer close(doneCh)

	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			w.observeTickFor(stopCh)
		}
	}
}

func (w *suspendWakeTracker) observeTickFor(stopCh <-chan struct{}) {
	w.mu.Lock()
	if w.stopCh != stopCh {
		w.mu.Unlock()

		return
	}

	wall, mono := w.sample()
	w.observeLocked(wall, mono, true)
	w.mu.Unlock()
}

// seed initializes the tracker baseline from sampleFn without starting a
// background ticker (used by deterministic tests).
func (w *suspendWakeTracker) seed() {
	if w == nil {
		return
	}

	w.mu.Lock()
	wall, mono := w.sample()
	w.hasSample = true
	w.lastSampleWall = wall
	w.lastSampleMono = mono
	w.lastTickWall = wall
	w.lastWakeAt = time.Time{}
	w.lastSleepDelta = 0
	w.mu.Unlock()
}

// observeTick records a manual tick sample from sampleFn (used by tests).
func (w *suspendWakeTracker) observeTick() {
	if w == nil {
		return
	}

	w.mu.Lock()
	wall, mono := w.sample()
	w.observeLocked(wall, mono, true)
	w.mu.Unlock()
}

// sampleAndRecentWake captures the current wall-clock sample, checks it
// synchronously for monotonic-vs-wall skew (catching suspend/resume even
// before the next background tick fires), and returns the sample wall time
// along with the most recent wake timestamp and sleep duration if still within
// wakeWindow.
//
// When no baseline has been seeded (e.g. sharedWakeTracker with no active
// sessions), it returns the current wall time and zero wake values without
// mutating tracker state.
func (w *suspendWakeTracker) sampleAndRecentWake() (time.Time, time.Time, time.Duration) {
	if w == nil {
		wall, _ := defaultWakeSample()

		return wall, time.Time{}, 0
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	wall, mono := w.sample()

	if !w.hasSample {
		return wall, time.Time{}, 0
	}

	w.observeLocked(wall, mono, false)

	if w.lastWakeAt.IsZero() || w.lastSleepDelta <= 0 {
		return wall, time.Time{}, 0
	}

	sinceWake := wall.Sub(w.lastWakeAt)
	if sinceWake < 0 || sinceWake > w.wakeWindow {
		return wall, time.Time{}, 0
	}

	return wall, w.lastWakeAt, w.lastSleepDelta
}

func (w *suspendWakeTracker) observeLocked(nowWall time.Time, nowMono time.Duration, isTick bool) {
	if !w.hasSample {
		w.hasSample = true
		w.lastSampleWall = nowWall
		w.lastSampleMono = nowMono
		w.lastTickWall = nowWall

		return
	}

	wallDelta := nowWall.Sub(w.lastSampleWall)
	monoDelta := nowMono - w.lastSampleMono

	// Guard against backward wall-clock steps (e.g. NTP adjustment): reset
	// baselines without recording a wake event, and invalidate any pending wake
	// timestamp that is now in the future so it cannot resurrect later.
	if wallDelta < 0 {
		w.lastSampleWall = nowWall
		w.lastSampleMono = nowMono
		w.lastTickWall = nowWall

		if !w.lastWakeAt.IsZero() && nowWall.Before(w.lastWakeAt) {
			w.lastWakeAt = time.Time{}
			w.lastSleepDelta = 0
		}

		return
	}

	// Primary detector: monotonic-vs-wall skew. On Linux (CLOCK_MONOTONIC) and
	// macOS (CLOCK_UPTIME_RAW), Go's monotonic clock pauses during suspend while
	// wall time advances. Checking wallDelta - monoDelta catches suspend/resume
	// synchronously on the first disconnect callback before the next tick and
	// avoids false positives from normal awake delays.
	if monoDelta >= 0 {
		skew := wallDelta - monoDelta
		if skew > w.driftThreshold {
			w.lastWakeAt = nowWall
			w.lastSleepDelta = skew
			w.lastSampleWall = nowWall
			w.lastSampleMono = nowMono
			w.lastTickWall = nowWall

			return
		}
	}

	// Fallback detector (ticker ticks only): catches suspend/resume when
	// monotonic time also advances across sleep.
	if isTick {
		tickWallDelta := nowWall.Sub(w.lastTickWall)
		if tickWallDelta > w.interval+w.driftThreshold {
			w.lastWakeAt = nowWall
			w.lastSleepDelta = tickWallDelta - w.interval
		}

		w.lastSampleWall = nowWall
		w.lastSampleMono = nowMono
		w.lastTickWall = nowWall
	}
}
