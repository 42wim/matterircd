package whatsappclient

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunConnectionResetClearsStaleTokenWithoutClobberingNewGen(t *testing.T) {
	c := New(Credentials{})
	c.connected.Store(true)
	c.connectGen.Store(2)

	var resetCalls atomic.Int32

	c.resetConnectionFunc = func() {
		resetCalls.Add(1)
	}

	// Case 1: Stale gen=1 holds token=2 after connectGen advanced to 2;
	// runConnectionReset must release both keepAliveResetInFlight and resetInFlightGen
	// so gen=2 resets are NOT wedged.
	c.keepAliveResetInFlight.Store(true)
	c.resetInFlightGen.Store(2)
	c.runConnectionReset(t.Context(), 1, c.resetConnectionFunc)

	if c.keepAliveResetInFlight.Load() || c.resetInFlightGen.Load() != 0 {
		t.Fatalf("expected stale reset state to clear, got inFlight=%v token=%d", c.keepAliveResetInFlight.Load(), c.resetInFlightGen.Load())
	}

	if got := resetCalls.Load(); got != 0 {
		t.Fatalf("expected stale reset not to invoke resetFn, got %d", got)
	}

	// Subsequent reset on current gen=2 succeeds cleanly.
	done := make(chan struct{})
	c.resetConnectionFunc = func() {
		resetCalls.Add(1)
		close(done)
	}

	c.triggerConnectionReset(t.Context(), nil, nil)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("expected gen=2 reset to invoke resetFn after stale token cleared")
	}

	// Case 2: Stale gen=1 exiting while gen=2 already holds token=3 (or manual guard)
	// must NOT clobber keepAliveResetInFlight or token=3.
	c.keepAliveResetInFlight.Store(true)
	c.resetInFlightGen.Store(3)
	c.runConnectionReset(t.Context(), 1, func() {
		t.Error("stale gen=1 must not call resetFn")
	})

	if !c.keepAliveResetInFlight.Load() || c.resetInFlightGen.Load() != 3 {
		t.Fatalf("expected gen=2 reset state to remain intact, got inFlight=%v token=%d", c.keepAliveResetInFlight.Load(), c.resetInFlightGen.Load())
	}
}

func TestEmitUnblocksImmediatelyOnLogout(t *testing.T) {
	c := New(Credentials{})
	c.MessageChan = make(chan *Message, 1)

	loginCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	c.Lock()
	c.Ctx = loginCtx
	c.loginCancel = cancel
	c.Unlock()

	// Fill MessageChan so the next emit blocks on the fallback select.
	c.emit(&Message{Type: EventPosted})

	done := make(chan struct{})

	go func() {
		defer close(done)

		c.emit(&Message{Type: EventPosted})
	}()

	time.Sleep(20 * time.Millisecond)

	start := time.Now()

	err := c.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout returned error: %v", err)
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("emit did not unblock on Logout")
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Logout stalled for %s waiting on emit", elapsed)
	}

	// Post-Logout emit returns immediately without pushing to MessageChan.
	<-c.MessageChan
	c.emit(&Message{Type: EventPosted})

	if len(c.MessageChan) != 0 {
		t.Fatalf("expected post-Logout emit to be dropped, got len=%d", len(c.MessageChan))
	}
}
