package e2ee

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/matterbridge/matrixclient"
)

func TestRoomHelperCloseCancelsTimersAndAwaitsInFlightExpiry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	rh := &roomHelper{
		session: ctx,
		timers:  make(map[id.VerificationTransactionID]*time.Timer),
	}

	var (
		cancelledFired atomic.Bool
		inFlightDone   atomic.Bool
	)

	started := make(chan struct{})
	release := make(chan struct{})

	// Pending timer far in the future must be stopped and never fire after Close.
	rh.scheduleExpiry("txn-pending", time.Hour, func(context.Context, id.VerificationTransactionID) {
		cancelledFired.Store(true)
	})

	// In-flight expiry must complete before Close returns.
	rh.scheduleExpiry("txn-inflight", time.Millisecond, func(context.Context, id.VerificationTransactionID) {
		close(started)
		<-release
		inFlightDone.Store(true)
	})

	<-started

	closeDone := make(chan struct{})

	go func() {
		defer close(closeDone)

		rh.Close()
	}()

	select {
	case <-closeDone:
		t.Fatal("Close returned while in-flight expiry was still running")
	case <-time.After(30 * time.Millisecond):
	}

	// Scheduling after Close must be a no-op.
	rh.scheduleExpiry("txn-after-close", time.Millisecond, func(context.Context, id.VerificationTransactionID) {
		cancelledFired.Store(true)
	})

	close(release)

	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for roomHelper.Close")
	}

	if !inFlightDone.Load() {
		t.Fatal("expected in-flight expiry to finish before Close returned")
	}

	if cancelledFired.Load() {
		t.Fatal("expected pending or post-close timer not to fire")
	}

	rh.timersMu.Lock()
	remaining := len(rh.timers)
	rh.timersMu.Unlock()

	if remaining != 0 {
		t.Fatalf("expected all timers cleared after Close, got %d", remaining)
	}
}

func TestRoomHelperTerminalCallbacksAndOverwriteCleanTimers(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	rh := &roomHelper{
		session: ctx,
		timers:  make(map[id.VerificationTransactionID]*time.Timer),
	}

	var notifications []*matrixclient.Verification

	cb := verificationCallbacks{
		ctx: ctx,
		notify: func(v *matrixclient.Verification) {
			notifications = append(notifications, v)
		},
		onTerminal: rh.stopTimer,
	}

	var overwrittenFired atomic.Bool

	rh.scheduleExpiry("txn-done", 20*time.Millisecond, func(context.Context, id.VerificationTransactionID) {
		overwrittenFired.Store(true)
	})
	// Overwriting the same transaction ID stops the first timer.
	rh.scheduleExpiry("txn-done", time.Hour, func(context.Context, id.VerificationTransactionID) {})
	rh.scheduleExpiry("txn-cancel", time.Hour, func(context.Context, id.VerificationTransactionID) {})

	cb.VerificationDone(ctx, "txn-done", event.VerificationMethodSAS)
	cb.VerificationCancelled(ctx, "txn-cancel", event.VerificationCancelCodeUser, "canceled")

	rh.timersMu.Lock()
	remaining := len(rh.timers)
	rh.timersMu.Unlock()

	if remaining != 0 {
		t.Fatalf("expected terminal callbacks to clear timers, got %d remaining", remaining)
	}

	if len(notifications) != 2 {
		t.Fatalf("expected 2 notifications, got %d", len(notifications))
	}

	time.Sleep(40 * time.Millisecond)

	if overwrittenFired.Load() {
		t.Fatal("expected overwritten timer to be stopped")
	}
}
