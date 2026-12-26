package whatsappclient

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types/events"
)

func TestSuspendWatchdogLoop(t *testing.T) {
	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 24, 17, 0, 0, 0, time.UTC)
	)

	nowCalled := make(chan struct{}, 16)
	nowFn := func() time.Time {
		clockMu.Lock()
		cur := now
		clockMu.Unlock()

		nowCalled <- struct{}{}

		return cur
	}
	step := func(tickCh chan<- time.Time, d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		cur := now
		clockMu.Unlock()

		tickCh <- cur

		<-nowCalled
	}

	c := New(Credentials{})
	c.connected.Store(true)

	resetCh := make(chan struct{}, 4)

	var resets atomic.Int32

	c.resetConnectionFunc = func() {
		resets.Add(1)

		resetCh <- struct{}{}
	}

	ctx, cancel := context.WithCancel(t.Context())
	tickCh := make(chan time.Time)
	done := make(chan struct{})

	go func() {
		defer close(done)

		c.runSuspendWatchdogLoop(ctx, nil, tickCh, nowFn, suspendWatchdogInterval+suspendWatchdogDrift)
	}()

	// Wait for initial prevWall capture before advancing the fake clock.
	<-nowCalled

	// Normal tick within threshold (30s) and boundary drift (45s) must not trigger reset.
	step(tickCh, 30*time.Second)
	step(tickCh, 45*time.Second)

	// Backward NTP clock adjustment must not trigger reset.
	step(tickCh, -5*time.Minute)
	step(tickCh, 30*time.Second)

	if resets.Load() != 0 {
		t.Fatalf("expected 0 resets for normal/backward ticks, got %d", resets.Load())
	}

	// Forward wall-clock jump exceeding threshold (2m > 45s) triggers forced reconnect.
	step(tickCh, 2*time.Minute)

	select {
	case <-resetCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for suspend/resume reconnect reset")
	}

	// Second jump while reset is still in flight is deduplicated.
	step(tickCh, 2*time.Minute)

	if resets.Load() != 1 {
		t.Fatalf("expected deduplicated 1 reset while in flight, got %d", resets.Load())
	}

	// Forward jump while disconnected must not trigger reset or leave guard set.
	c.handleWhatsAppEvent(&events.Disconnected{})
	step(tickCh, 2*time.Minute)

	if resets.Load() != 1 {
		t.Fatalf("expected no reset while disconnected, got %d", resets.Load())
	}

	if c.keepAliveResetInFlight.Load() {
		t.Fatal("keepAliveResetInFlight should remain false while disconnected")
	}

	// Reconnecting re-enables suspend/resume resets.
	c.handleWhatsAppEvent(&events.Connected{})
	step(tickCh, 2*time.Minute)

	select {
	case <-resetCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second suspend/resume reset after reconnect")
	}

	if resets.Load() != 2 {
		t.Fatalf("expected 2 total resets, got %d", resets.Load())
	}

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("suspend watchdog did not exit on context cancellation")
	}
}

func TestHandleSuspendResumeIgnoresStaleClient(t *testing.T) {
	c := New(Credentials{})
	c.connected.Store(true)
	c.wa = &whatsmeow.Client{}

	staleWA := &whatsmeow.Client{}

	var resets atomic.Int32

	c.resetConnectionFunc = func() {
		resets.Add(1)
	}

	c.handleSuspendResume(t.Context(), staleWA, 2*time.Minute)

	if resets.Load() != 0 {
		t.Fatalf("expected 0 resets for stale whatsmeow client, got %d", resets.Load())
	}

	if c.keepAliveResetInFlight.Load() {
		t.Fatal("keepAliveResetInFlight must be cleared for stale client")
	}
}
