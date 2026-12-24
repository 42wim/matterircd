package rocketchatclient

import (
	"context"
	"time"
)

const (
	suspendWatchdogInterval = 30 * time.Second
	suspendWatchdogDrift    = 15 * time.Second
)

func (c *Client) claimSuspendConn() *ddpConn {
	c.connMu.Lock()
	conn := c.activeConn
	c.connMu.Unlock()

	if conn == nil || !conn.suspendClosed.CompareAndSwap(false, true) {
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

	c.runSuspendWatchdogLoop(c.ctx, ticker.C, time.Now, suspendWatchdogInterval+suspendWatchdogDrift)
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
			nowWall := nowFn().Round(0)
			wallDelta := nowWall.Sub(prevWall)
			prevWall = nowWall

			if wallDelta <= threshold {
				continue
			}

			c.handleSuspendResume(ctx, wallDelta)
		}
	}
}

func (c *Client) handleSuspendResume(ctx context.Context, wallDelta time.Duration) {
	if ctx.Err() != nil || c.sessionExpired.Load() || !c.connected.Load() || !c.ready.Load() {
		return
	}

	conn := c.claimSuspendConn()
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
