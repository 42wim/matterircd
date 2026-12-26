//go:build signal

package signalclient

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/mautrix-signal/pkg/signalmeow"
)

func TestSignalSuspendWatchdogSkipsPostWakeReconnect(t *testing.T) {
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

	c := New(Credentials{})
	c.Ctx = ctx
	c.watchdogClock = pureNow
	c.connected.Store(true)

	resetCh := make(chan struct{}, 4)

	var resets atomic.Int32

	c.forceReconnectFunc = func() {
		resets.Add(1)

		resetCh <- struct{}{}
	}

	tickCh := make(chan time.Time)
	done := make(chan struct{})

	go func() {
		defer close(done)

		c.runSuspendWatchdogLoop(ctx, nil, tickCh, nowFn, suspendWatchdogInterval+suspendWatchdogDrift)
	}()

	<-nowCalled

	// Simulate 12-minute suspend followed by an automatic post-wake reconnect
	// 15 seconds before the standalone 30s watchdog ticker fires.
	advance(11*time.Minute + 46*time.Second)
	c.handleConnectionStatus(ctx, signalmeow.SignalConnectionStatus{
		Event: signalmeow.SignalConnectionEventConnected,
	})

	tickCh <- advance(15 * time.Second)

	<-nowCalled

	if resets.Load() != 0 {
		t.Fatalf("expected 0 suspend reconnects after post-wake reconnect, got %d", resets.Load())
	}

	// Stale resetSeq from a racing tick must not force-reconnect a newly established connection.
	staleSeq := c.watchdogResetSeq.Load()
	c.handleConnectionStatus(ctx, signalmeow.SignalConnectionStatus{
		Event: signalmeow.SignalConnectionEventConnected,
	})
	c.handleSuspendResumeForSeq(ctx, nil, 12*time.Minute, staleSeq)

	if resets.Load() != 0 {
		t.Fatalf("expected stale resetSeq to skip force reconnect, got %d", resets.Load())
	}

	// Direct handleSuspendResume with a canceled context remains a safe no-op.
	canceledCtx, cancelNow := context.WithCancel(t.Context())
	cancelNow()
	c.handleSuspendResume(canceledCtx, nil, 12*time.Minute)

	if resets.Load() != 0 {
		t.Fatalf("expected canceled handleSuspendResume to skip force reconnect, got %d", resets.Load())
	}

	// Pre-sleep reconnect followed by a 12-minute sleep must still force reconnect.
	advance(3 * time.Second)
	c.handleConnectionStatus(ctx, signalmeow.SignalConnectionStatus{
		Event: signalmeow.SignalConnectionEventConnected,
	})

	tickCh <- advance(12 * time.Minute)

	<-nowCalled

	select {
	case <-resetCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected pre-sleep reconnect to trigger force reconnect after subsequent suspend")
	}

	if resets.Load() != 1 {
		t.Fatalf("expected 1 total reconnect after subsequent sleep, got %d", resets.Load())
	}

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("suspend watchdog did not exit on context cancellation")
	}
}
