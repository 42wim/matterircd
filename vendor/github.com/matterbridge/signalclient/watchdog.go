//go:build signal

package signalclient

import (
	"context"
	"time"

	"go.mau.fi/mautrix-signal/pkg/signalmeow"
)

const (
	suspendWatchdogInterval = 30 * time.Second
	suspendWatchdogDrift    = 15 * time.Second
)

func (c *Client) runSuspendWatchdog(ctx context.Context, sm *signalmeow.Client) {
	defer c.wg.Done()

	ticker := time.NewTicker(suspendWatchdogInterval)
	defer ticker.Stop()

	c.runSuspendWatchdogLoop(ctx, sm, ticker.C, time.Now, suspendWatchdogInterval+suspendWatchdogDrift)
}

func (c *Client) runSuspendWatchdogLoop(ctx context.Context, sm *signalmeow.Client, tickCh <-chan time.Time, nowFn func() time.Time, threshold time.Duration) {
	// Strip monotonic reading via .Round(0) so wall-clock jumps across laptop
	// suspend/resume are detected immediately on the first tick after wake.
	prevWall := nowFn().Round(0)

	for {
		select {
		case <-ctx.Done():
			return
		case <-tickCh:
			nowWall := nowFn().Round(0)
			wallDelta := nowWall.Sub(prevWall)
			prevWall = nowWall

			if wallDelta <= threshold {
				continue
			}

			c.handleSuspendResume(ctx, sm, wallDelta)
		}
	}
}

func (c *Client) handleSuspendResume(ctx context.Context, sm *signalmeow.Client, wallDelta time.Duration) {
	if ctx.Err() != nil || !c.connected.Load() || c.sessionExpired.Load() {
		return
	}

	if !c.suspendResetInFlight.CompareAndSwap(false, true) {
		return
	}

	// Hold RLock across ForceReconnect so Logout's Lock + StopReceiveLoops
	// (which nils sm.AuthedWS/UnauthedWS/GRPC) cannot race with ForceReconnect.
	c.RLock()
	stillCurrent := (sm == nil || c.sm == sm) && c.Ctx == ctx
	reconnectFn := c.forceReconnectFunc

	if !stillCurrent || ctx.Err() != nil || !c.connected.Load() || c.sessionExpired.Load() {
		c.RUnlock()
		c.suspendResetInFlight.Store(false)

		return
	}

	if reconnectFn == nil {
		if sm == nil {
			c.RUnlock()
			c.suspendResetInFlight.Store(false)

			return
		}

		reconnectFn = sm.ForceReconnect
	}

	c.logger.Warnf("Signal wall-clock jump detected (%s, system suspend/resume); forcing reconnect", wallDelta.Round(time.Second))
	reconnectFn()
	c.RUnlock()
}
