package matrixclient

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestMatrixSuspendWatchdogSkipsPostWakeReconnect(t *testing.T) {
	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 26, 7, 23, 49, 0, time.UTC)
	)

	pureNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()

		return now
	}

	nowCalled := make(chan struct{}, 16)
	nowFn := func() time.Time {
		cur := pureNow()

		nowCalled <- struct{}{}

		return cur
	}
	advance := func(d time.Duration) time.Time {
		clockMu.Lock()
		now = now.Add(d)
		cur := now
		clockMu.Unlock()

		return cur
	}

	ctx, cancel := context.WithCancel(t.Context())
	c := &Client{
		ctx:           ctx,
		cancel:        cancel,
		watchdogClock: pureNow,
	}
	c.synced.Store(true)
	c.connected.Store(true)

	syncCtx1, cancelSync1 := c.beginSyncAttempt()
	defer cancelSync1()

	tickCh := make(chan time.Time)
	done := make(chan struct{})

	go func() {
		defer close(done)

		c.runSuspendWatchdogLoop(ctx, tickCh, nowFn, suspendWatchdogInterval+suspendWatchdogDrift)
	}()

	<-nowCalled

	// Simulate 12-minute suspend followed by an automatic post-wake sync restart
	// 15 seconds before the standalone 30s watchdog ticker fires.
	advance(11*time.Minute + 46*time.Second)

	c.endSyncAttempt(cancelSync1)

	syncCtx2, cancelSync2 := c.beginSyncAttempt()
	defer cancelSync2()

	tickCh <- advance(15 * time.Second)

	<-nowCalled

	if syncCtx2.Err() != nil {
		t.Fatalf("expected post-wake restarted syncCtx2 untouched, got %v", syncCtx2.Err())
	}

	// Completing a fresh /sync response post-wake also advances the watchdog baseline.
	advance(11*time.Minute + 46*time.Second)
	c.onSynced()

	tickCh <- advance(15 * time.Second)

	<-nowCalled

	if syncCtx2.Err() != nil {
		t.Fatalf("expected freshly synced syncCtx2 untouched, got %v", syncCtx2.Err())
	}

	// Stale resetSeq from a racing tick must not cancel a newly started sync attempt.
	staleSeq := c.watchdogResetSeq.Load()
	c.endSyncAttempt(cancelSync2)

	syncCtx3, cancelSync3 := c.beginSyncAttempt()
	defer cancelSync3()

	c.handleSuspendResumeForSeq(ctx, 12*time.Minute, staleSeq)

	if syncCtx3.Err() != nil {
		t.Fatalf("expected stale resetSeq to skip canceling syncCtx3, got %v", syncCtx3.Err())
	}

	// Direct handleSuspendResume with a canceled context remains a safe no-op.
	canceledCtx, cancelNow := context.WithCancel(t.Context())
	cancelNow()
	c.handleSuspendResume(canceledCtx, 12*time.Minute)

	if syncCtx3.Err() != nil {
		t.Fatalf("expected canceled handleSuspendResume to leave syncCtx3 untouched, got %v", syncCtx3.Err())
	}

	// Pre-sleep sync start followed by a 12-minute sleep must still cancel syncCtx3.
	advance(3 * time.Second)
	c.onSynced()

	tickCh <- advance(12 * time.Minute)

	<-nowCalled

	select {
	case <-syncCtx3.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("expected pre-sleep syncCtx3 to cancel after subsequent suspend")
	}

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("suspend watchdog did not exit on context cancellation")
	}

	_ = syncCtx1
}
