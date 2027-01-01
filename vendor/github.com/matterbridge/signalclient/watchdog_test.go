//go:build signal

package signalclient

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/mautrix-signal/pkg/signalmeow"

	"github.com/coder/websocket"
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

func TestHandleConnectionStatusRoutineReconnectClassification(t *testing.T) {
	for _, tc := range []struct {
		name        string
		event       signalmeow.SignalConnectionEvent
		err         error
		suspend     bool
		wantRoutine bool
	}{
		{
			name:        "going away idle timeout is routine",
			event:       signalmeow.SignalConnectionEventDisconnected,
			err:         fmt.Errorf("error in readLoop: %w", websocket.CloseError{Code: websocket.StatusGoingAway, Reason: "Connection Idle Timeout"}),
			wantRoutine: true,
		},
		{
			name:        "going away container shutdown is routine",
			event:       signalmeow.SignalConnectionEventDisconnected,
			err:         fmt.Errorf("error in readLoop: %w", websocket.CloseError{Code: websocket.StatusGoingAway, Reason: "Container being shut down"}),
			wantRoutine: true,
		},
		{
			name:        "service restart is routine",
			event:       signalmeow.SignalConnectionEventDisconnected,
			err:         fmt.Errorf("error in readLoop: %w", websocket.CloseError{Code: websocket.StatusServiceRestart, Reason: "restarting"}),
			wantRoutine: true,
		},
		{
			name:        "abnormal closure is not routine",
			event:       signalmeow.SignalConnectionEventDisconnected,
			err:         fmt.Errorf("error in readLoop: %w", websocket.CloseError{Code: websocket.StatusAbnormalClosure, Reason: "eof"}),
			wantRoutine: false,
		},
		{
			name:        "generic io error is not routine",
			event:       signalmeow.SignalConnectionEventDisconnected,
			err:         errors.New("use of closed network connection"),
			wantRoutine: false,
		},
		{
			name:        "going away during suspend reset is not routine",
			event:       signalmeow.SignalConnectionEventDisconnected,
			err:         fmt.Errorf("error in readLoop: %w", websocket.CloseError{Code: websocket.StatusGoingAway, Reason: "Going away"}),
			suspend:     true,
			wantRoutine: false,
		},
		{
			name:        "error event with going away is not routine",
			event:       signalmeow.SignalConnectionEventError,
			err:         websocket.CloseError{Code: websocket.StatusGoingAway, Reason: "Going away"},
			wantRoutine: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := New(Credentials{})
			c.connected.Store(true)
			c.suspendResetInFlight.Store(tc.suspend)

			cbCh := make(chan error, 1)
			c.OnDisconnect = func(err error) {
				cbCh <- err
			}

			c.handleConnectionStatus(t.Context(), signalmeow.SignalConnectionStatus{
				Event: tc.event,
				Err:   tc.err,
			})

			var msg *Message

			select {
			case msg = <-c.MessageChan:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for EventDisconnected")
			}

			if msg.Type != EventDisconnected {
				t.Fatalf("expected EventDisconnected, got %v", msg.Type)
			}

			if got := errors.Is(msg.Err, ErrRoutineReconnect); got != tc.wantRoutine {
				t.Fatalf("MessageChan ErrRoutineReconnect=%v, want %v (err=%v)", got, tc.wantRoutine, msg.Err)
			}

			var cbErr error

			select {
			case cbErr = <-cbCh:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for OnDisconnect callback")
			}

			if got := errors.Is(cbErr, ErrRoutineReconnect); got != tc.wantRoutine {
				t.Fatalf("OnDisconnect ErrRoutineReconnect=%v, want %v (err=%v)", got, tc.wantRoutine, cbErr)
			}

			if tc.err != nil && !errors.Is(cbErr, tc.err) {
				t.Fatalf("expected original error preserved in %v", cbErr)
			}
		})
	}

	if wrapRoutineWSCloseError(nil) != nil {
		t.Fatal("expected nil error to remain nil")
	}

	baseErr := fmt.Errorf("error in readLoop: %w", websocket.CloseError{Code: websocket.StatusGoingAway, Reason: "Going away"})
	wrappedOnce := wrapRoutineWSCloseError(baseErr)

	if !errors.Is(wrappedOnce, ErrRoutineReconnect) || !errors.Is(wrappedOnce, baseErr) {
		t.Fatalf("expected wrapped error to match ErrRoutineReconnect and baseErr, got %v", wrappedOnce)
	}

	wrappedTwice := wrapRoutineWSCloseError(wrappedOnce)
	if wrappedTwice != wrappedOnce {
		t.Fatalf("expected wrapRoutineWSCloseError to be idempotent, got %v (want %v)", wrappedTwice, wrappedOnce)
	}
}

func TestWatchConnectionStatusChannelClosed(t *testing.T) {
	t.Run("closed status channel emits non-routine disconnect", func(t *testing.T) {
		c := New(Credentials{})
		c.connected.Store(true)
		c.suspendResetInFlight.Store(true)

		cbCh := make(chan error, 1)
		c.OnDisconnect = func(err error) {
			cbCh <- err
		}

		statusCh := make(chan signalmeow.SignalConnectionStatus)

		c.wg.Add(1)

		go c.watchConnectionStatus(t.Context(), statusCh)

		close(statusCh)
		c.wg.Wait()

		if c.connected.Load() {
			t.Fatal("expected connected=false after status channel closed")
		}

		if c.suspendResetInFlight.Load() {
			t.Fatal("expected suspendResetInFlight=false after status channel closed")
		}

		var msg *Message

		select {
		case msg = <-c.MessageChan:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for EventDisconnected")
		}

		if msg.Type != EventDisconnected || msg.Err == nil {
			t.Fatalf("expected EventDisconnected with non-nil error, got %+v", msg)
		}

		if errors.Is(msg.Err, ErrRoutineReconnect) {
			t.Fatalf("expected closed status channel not to be ErrRoutineReconnect, got %v", msg.Err)
		}

		select {
		case cbErr := <-cbCh:
			if cbErr == nil || errors.Is(cbErr, ErrRoutineReconnect) {
				t.Fatalf("expected non-routine callback error, got %v", cbErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for OnDisconnect callback")
		}
	})

	t.Run("closed status channel after cancel emits nothing", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		c := New(Credentials{})
		c.connected.Store(true)

		statusCh := make(chan signalmeow.SignalConnectionStatus)

		cancel()
		c.wg.Add(1)

		go c.watchConnectionStatus(ctx, statusCh)

		close(statusCh)
		c.wg.Wait()

		select {
		case msg := <-c.MessageChan:
			t.Fatalf("expected no event after canceled context, got %+v", msg)
		default:
		}
	})
}
