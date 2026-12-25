package rocketchatclient

import (
	"context"
	"time"
)

const (
	suspendWatchdogInterval = 30 * time.Second
	suspendWatchdogDrift    = 15 * time.Second
)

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

func (c *Client) claimSuspendConn(resetSeq uint64) *ddpConn {
	c.connMu.Lock()
	conn := c.activeConn
	stale := c.watchdogResetSeq.Load() != resetSeq
	c.connMu.Unlock()

	if stale || conn == nil || !conn.suspendClosed.CompareAndSwap(false, true) {
		return nil
	}

	return conn
}

func (c *Client) closeIdleConnections() {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func (c *Client) runSuspendWatchdog() {
	defer c.wg.Done()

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

			c.handleSuspendResume(ctx, wallDelta, resetSeq)
		}
	}
}

func (c *Client) handleSuspendResume(ctx context.Context, wallDelta time.Duration, resetSeq uint64) {
	if ctx.Err() != nil || c.sessionExpired.Load() || !c.connected.Load() || !c.ready.Load() {
		return
	}

	conn := c.claimSuspendConn(resetSeq)
	if conn == nil {
		return
	}

	if c.logger != nil {
		c.logger.Warnf("Rocket.Chat wall-clock jump detected (%s, system suspend/resume); forcing reconnect", wallDelta.Round(time.Second))
	}

	// Evict stale pooled HTTP sockets before closing the DDP WebSocket so
	// reconnect sync requests never hit a dead pre-sleep connection.
	c.closeIdleConnections()
	conn.close()
}
