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

	ctx, cancel := context.WithCancel(t.Context())

	c := New(Credentials{})
	c.Ctx = ctx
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

	// Wait for initial prevWall capture before advancing the fake clock.
	<-nowCalled

	// Normal tick (30s), boundary drift (45s), and backward NTP jump must not trigger reconnect.
	step(tickCh, 30*time.Second)
	step(tickCh, 45*time.Second)
	step(tickCh, -5*time.Minute)
	step(tickCh, 30*time.Second)

	if resets.Load() != 0 {
		t.Fatalf("expected 0 reconnects for normal/backward ticks, got %d", resets.Load())
	}

	// Forward jump >45s forces reconnect.
	step(tickCh, 2*time.Minute)

	select {
	case <-resetCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for suspend/resume reconnect")
	}

	// Second jump while reconnect is still in flight is deduplicated.
	step(tickCh, 2*time.Minute)

	if resets.Load() != 1 {
		t.Fatalf("expected deduplicated 1 reconnect while in flight, got %d", resets.Load())
	}

	// Disconnect clears the in-flight guard and suppresses reconnects while offline.
	c.handleConnectionStatus(ctx, signalmeow.SignalConnectionStatus{
		Event: signalmeow.SignalConnectionEventDisconnected,
	})

	if c.suspendResetInFlight.Load() {
		t.Fatal("Disconnected must clear suspendResetInFlight")
	}

	step(tickCh, 2*time.Minute)

	if resets.Load() != 1 {
		t.Fatalf("expected no reconnect while disconnected, got %d", resets.Load())
	}

	// Reconnecting re-enables suspend/resume forced reconnects.
	c.handleConnectionStatus(ctx, signalmeow.SignalConnectionStatus{
		Event: signalmeow.SignalConnectionEventConnected,
	})
	step(tickCh, 2*time.Minute)

	select {
	case <-resetCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second suspend/resume reconnect")
	}

	if resets.Load() != 2 {
		t.Fatalf("expected 2 total reconnects, got %d", resets.Load())
	}

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("suspend watchdog did not exit on context cancellation")
	}
}

func TestHandleSuspendResumeGuards(t *testing.T) {
	t.Run("ignores stale signalmeow client", func(t *testing.T) {
		ctx := t.Context()

		c := New(Credentials{})
		c.Ctx = ctx
		c.sm = &signalmeow.Client{}
		c.connected.Store(true)

		var resets atomic.Int32

		c.forceReconnectFunc = func() {
			resets.Add(1)
		}

		c.handleSuspendResume(ctx, &signalmeow.Client{}, 2*time.Minute)

		if resets.Load() != 0 {
			t.Fatalf("expected 0 reconnects for stale client, got %d", resets.Load())
		}

		if c.suspendResetInFlight.Load() {
			t.Fatal("suspendResetInFlight must be cleared for stale client")
		}
	})

	t.Run("ignores expired session and nil client without hook", func(t *testing.T) {
		ctx := t.Context()

		c := New(Credentials{})
		c.Ctx = ctx
		c.connected.Store(true)
		c.sessionExpired.Store(true)

		var resets atomic.Int32

		c.forceReconnectFunc = func() {
			resets.Add(1)
		}

		c.handleSuspendResume(ctx, nil, 2*time.Minute)

		if resets.Load() != 0 {
			t.Fatalf("expected 0 reconnects for expired session, got %d", resets.Load())
		}

		// Active session with nil sm and nil forceReconnectFunc clears guard safely.
		c.sessionExpired.Store(false)
		c.forceReconnectFunc = nil
		c.handleSuspendResume(ctx, nil, 2*time.Minute)

		if c.suspendResetInFlight.Load() {
			t.Fatal("suspendResetInFlight must be cleared when sm is nil")
		}
	})
}
