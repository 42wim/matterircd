package irckit

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

type fakeWakeClock struct {
	mu   sync.Mutex
	wall time.Time
	mono time.Duration
}

func newFakeWakeClock(start time.Time) *fakeWakeClock {
	return &fakeWakeClock{
		wall: start.Round(0),
		mono: time.Minute,
	}
}

func (c *fakeWakeClock) sample() (time.Time, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.wall, c.mono
}

func (c *fakeWakeClock) advanceAwake(d time.Duration) {
	c.mu.Lock()
	c.wall = c.wall.Add(d)
	c.mono += d
	c.mu.Unlock()
}

func (c *fakeWakeClock) sleep(sleepDur, awakeDur time.Duration) {
	c.mu.Lock()
	c.wall = c.wall.Add(sleepDur + awakeDur)
	c.mono += awakeDur
	c.mu.Unlock()
}

func (c *fakeWakeClock) stepWall(d time.Duration) {
	c.mu.Lock()
	c.wall = c.wall.Add(d)
	c.mu.Unlock()
}

func TestSuspendWakeTrackerSkewAndWindow(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2027, 1, 2, 8, 14, 0, 0, time.UTC)
	clk := newFakeWakeClock(t0)
	wt := newSuspendWakeTracker(10*time.Second, clk.sample)

	// Unseeded tracker returns zero wake and does not mutate baseline state.
	now, wakeAt, sleepDelta := wt.sampleAndRecentWake()
	assert.Equal(t, t0, now)
	assert.True(t, wakeAt.IsZero())
	assert.Zero(t, sleepDelta)

	wt.seed()

	// Normal awake advance (even exceeding driftThreshold) does not trigger a
	// false wake when monotonic time advances alongside wall time.
	clk.advanceAwake(45 * time.Second)

	_, wakeAt, sleepDelta = wt.sampleAndRecentWake()
	assert.True(t, wakeAt.IsZero())
	assert.Zero(t, sleepDelta)

	// Simulate 3h suspend while monotonic time only advances 4s, detected
	// synchronously before any ticker tick fires.
	clk.sleep(3*time.Hour, 4*time.Second)

	wakeWall := t0.Add(45*time.Second + 3*time.Hour + 4*time.Second)
	now, wakeAt, sleepDelta = wt.sampleAndRecentWake()
	assert.Equal(t, wakeWall, now)
	assert.Equal(t, wakeWall, wakeAt)
	assert.Equal(t, 3*time.Hour, sleepDelta)

	// A subsequent background tick and second caller within wakeWindow keep the
	// same wake event without double-counting or clobbering it.
	clk.advanceAwake(10 * time.Second)
	wt.observeTick()

	now, wakeAt, sleepDelta = wt.sampleAndRecentWake()
	assert.Equal(t, wakeWall.Add(10*time.Second), now)
	assert.Equal(t, wakeWall, wakeAt)
	assert.Equal(t, 3*time.Hour, sleepDelta)

	// Once wakeWindow elapses, recentWake returns zero again.
	clk.advanceAwake(51 * time.Second)

	_, wakeAt, sleepDelta = wt.sampleAndRecentWake()
	assert.True(t, wakeAt.IsZero())
	assert.Zero(t, sleepDelta)
}

func TestSuspendWakeTrackerTickFallbackAndBackwardClock(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2027, 1, 2, 8, 0, 0, 0, time.UTC)
	clk := newFakeWakeClock(t0)
	wt := newSuspendWakeTracker(10*time.Second, clk.sample)
	wt.seed()

	// Normal 10s tick does not trigger a wake.
	clk.advanceAwake(10 * time.Second)
	wt.observeTick()

	_, wakeAt, sleepDelta := wt.sampleAndRecentWake()
	assert.True(t, wakeAt.IsZero())
	assert.Zero(t, sleepDelta)

	// Fallback path: both wall and monotonic jump 3h10s between ticks.
	clk.advanceAwake(3*time.Hour + 10*time.Second)
	wt.observeTick()

	expectedWake := t0.Add(10*time.Second + 3*time.Hour + 10*time.Second)
	_, wakeAt, sleepDelta = wt.sampleAndRecentWake()
	assert.Equal(t, expectedWake, wakeAt)
	assert.Equal(t, 3*time.Hour, sleepDelta)

	// A tiny backward NTP step that stays >= lastWakeAt preserves the active wake window.
	clk.advanceAwake(5 * time.Second)
	wt.observeTick()
	clk.stepWall(-50 * time.Millisecond)

	_, wakeAt, sleepDelta = wt.sampleAndRecentWake()
	assert.Equal(t, expectedWake, wakeAt)
	assert.Equal(t, 3*time.Hour, sleepDelta)

	// A larger backward wall-clock step moving before lastWakeAt clears the wake
	// window so it cannot resurrect when wall time later catches back up.
	clk.stepWall(-5 * time.Minute)
	wt.observeTick()

	_, wakeAt, sleepDelta = wt.sampleAndRecentWake()
	assert.True(t, wakeAt.IsZero())
	assert.Zero(t, sleepDelta)

	// Advancing awake in normal 10s ticks back across expectedWake must not
	// resurrect the cleared wake.
	for range 30 {
		clk.advanceAwake(10 * time.Second)
		wt.observeTick()
	}

	_, wakeAt, sleepDelta = wt.sampleAndRecentWake()
	assert.True(t, wakeAt.IsZero())
	assert.Zero(t, sleepDelta)
}

func TestSuspendWakeTrackerAcquireReleaseLifecycle(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2027, 1, 2, 8, 0, 0, 0, time.UTC)
	clk := newFakeWakeClock(t0)
	wt := newSuspendWakeTracker(5*time.Millisecond, clk.sample)

	wt.acquire()
	wt.acquire()

	clk.sleep(2*time.Hour, 5*time.Millisecond)

	assert.Eventually(t, func() bool {
		_, wakeAt, sleepDelta := wt.sampleAndRecentWake()

		return !wakeAt.IsZero() && sleepDelta == 2*time.Hour
	}, time.Second, 5*time.Millisecond)

	// First release keeps the shared tracker alive for the second session.
	wt.release()

	_, wakeAt, sleepDelta := wt.sampleAndRecentWake()
	assert.False(t, wakeAt.IsZero())
	assert.Equal(t, 2*time.Hour, sleepDelta)

	// Final release stops the background goroutine and clears baseline state.
	wt.release()

	_, wakeAt, sleepDelta = wt.sampleAndRecentWake()
	assert.True(t, wakeAt.IsZero())
	assert.Zero(t, sleepDelta)

	// Extra release is a safe no-op, and re-acquiring starts cleanly.
	wt.release()
	wt.acquire()
	wt.release()
}

func TestSuspendWakeTrackerConcurrentAcquireRelease(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2027, 1, 2, 8, 0, 0, 0, time.UTC)
	clk := newFakeWakeClock(t0)
	wt := newSuspendWakeTracker(2*time.Millisecond, clk.sample)

	var wg sync.WaitGroup

	for range 8 {
		wg.Go(func() {
			for range 20 {
				wt.acquire()
				clk.advanceAwake(time.Millisecond)
				wt.sampleAndRecentWake()
				wt.release()
			}
		})
	}

	wg.Wait()

	wt.mu.Lock()
	refs := wt.refs
	stopCh := wt.stopCh
	hasSample := wt.hasSample
	wt.mu.Unlock()

	assert.Equal(t, 0, refs)
	assert.Nil(t, stopCh)
	assert.False(t, hasSample)
}
