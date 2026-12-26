package matrixclient

import (
	"context"
	"errors"
	"time"
)

const (
	suspendWatchdogInterval = 30 * time.Second
	suspendWatchdogDrift    = 15 * time.Second
)

var errSuspendResume = errors.New("system suspend/resume")

func (c *Client) watchdogNow() time.Time {
	if c.watchdogClock != nil {
		return c.watchdogClock()
	}

	return time.Now()
}

func (c *Client) resetSuspendWatchdog() {
	c.resetSuspendWatchdogAt(c.watchdogNow())
}

func (c *Client) resetSuspendWatchdogAt(now time.Time) {
	c.watchdogResetWall.Store(now.Round(0).UnixNano())
	c.watchdogResetSeq.Add(1)
}

func (c *Client) beginSyncAttempt() (context.Context, context.CancelFunc) {
	syncCtx, cancel := context.WithCancel(c.ctx)

	c.syncCancelMu.Lock()
	c.resetSuspendWatchdog()
	c.syncCancel = cancel
	c.syncRestarted = false
	c.syncCancelMu.Unlock()

	return syncCtx, cancel
}

func (c *Client) endSyncAttempt(cancel context.CancelFunc) bool {
	c.syncCancelMu.Lock()
	restarted := c.syncRestarted
	c.syncCancel = nil
	c.syncRestarted = false
	c.syncCancelMu.Unlock()

	cancel()

	return restarted
}

func (c *Client) claimActiveSyncCancel(resetSeq uint64) context.CancelFunc {
	c.syncCancelMu.Lock()
	defer c.syncCancelMu.Unlock()

	if c.syncCancel == nil || c.syncRestarted || c.watchdogResetSeq.Load() != resetSeq {
		return nil
	}

	c.syncRestarted = true

	return c.syncCancel
}

func (c *Client) handleSuspendRestart(restarted bool, err error) bool {
	if !restarted || (err != nil && !errors.Is(err, context.Canceled)) {
		return false
	}

	if c.connected.Swap(false) {
		c.notifyDisconnect(errSuspendResume)
	}

	return true
}

func (c *Client) resetConnections() {
	if c.mc == nil || c.mc.Client == nil {
		return
	}

	type connectionResetter interface {
		ResetConnections()
	}

	if r, ok := c.mc.Client.Transport.(connectionResetter); ok {
		r.ResetConnections()

		return
	}

	c.mc.Client.CloseIdleConnections()
}

func (c *Client) runSuspendWatchdog() {
	ticker := time.NewTicker(suspendWatchdogInterval)
	defer ticker.Stop()

	c.runSuspendWatchdogLoop(c.ctx, ticker.C, c.watchdogNow, suspendWatchdogInterval+suspendWatchdogDrift)
}

func (c *Client) runSuspendWatchdogLoop(ctx context.Context, tickCh <-chan time.Time, nowFn func() time.Time, threshold time.Duration) {
	// Strip monotonic reading via .Round(0) so wall-clock jumps across laptop
	// suspend/resume are detected immediately on the first tick after wake.
	prevWall := nowFn().Round(0)

	for {
		select {
		case <-ctx.Done():
			return
		case <-tickCh:
			resetSeq := c.watchdogResetSeq.Load()
			nowWall := nowFn().Round(0)

			effectivePrev := prevWall

			if resetNano := c.watchdogResetWall.Load(); resetNano != 0 {
				resetWall := time.Unix(0, resetNano)
				if resetWall.After(effectivePrev) && !resetWall.After(nowWall) {
					effectivePrev = resetWall
				}
			}

			wallDelta := nowWall.Sub(effectivePrev)
			prevWall = nowWall

			if wallDelta <= threshold {
				continue
			}

			if c.watchdogResetSeq.Load() != resetSeq {
				continue
			}

			c.handleSuspendResumeForSeq(ctx, wallDelta, resetSeq)
		}
	}
}

func (c *Client) handleSuspendResume(ctx context.Context, wallDelta time.Duration) {
	c.handleSuspendResumeForSeq(ctx, wallDelta, c.watchdogResetSeq.Load())
}

func (c *Client) handleSuspendResumeForSeq(ctx context.Context, wallDelta time.Duration, resetSeq uint64) {
	if ctx.Err() != nil || c.sessionExpired.Load() || !c.synced.Load() {
		return
	}

	cancel := c.claimActiveSyncCancel(resetSeq)
	if cancel == nil {
		return
	}

	if c.logger != nil {
		c.logger.Warnf("Matrix wall-clock jump detected (%s, system suspend/resume); restarting sync", wallDelta.Round(time.Second))
	}

	// Replace pooled HTTP/2 transports before canceling syncCtx so the immediately
	// redialed /sync request never multiplexes onto a dead pre-sleep ClientConn.
	c.resetConnections()
	cancel()
}
