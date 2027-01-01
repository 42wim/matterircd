package msteamsclient

import (
	"context"
	"time"

	"github.com/gorilla/websocket"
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

func (c *Client) claimSuspendWS() *websocket.Conn {
	conn, _ := c.claimSuspendAction(c.watchdogResetSeq.Load())

	return conn
}

func (c *Client) claimSuspendAction(resetSeq uint64) (*websocket.Conn, bool) {
	c.wsMu.Lock()
	if c.watchdogResetSeq.Load() != resetSeq {
		c.wsMu.Unlock()

		return nil, false
	}

	conn := c.wsConn
	if conn == nil || !c.wsConnected.Load() {
		c.wsMu.Unlock()

		// WebSocket is already disconnected/redialing; still backdate
		// disconnectedAt and evict stale pooled HTTP sockets for this jump.
		return nil, true
	}

	if c.activeSess != nil && c.activeSess.wsConn == conn {
		c.activeSess.suspendDetected.Store(true)
	}

	c.wsConn = nil
	c.activeSess = nil
	c.wsConnected.Store(false)
	c.wsMu.Unlock()

	c.failWsPingWaitersFor(conn, errTrouterClosed)

	return conn, true
}

func (c *Client) backdateDisconnectedAt(wallDelta time.Duration) {
	discWall := c.watchdogNow().Round(0).Add(-wallDelta).UnixNano()
	if discWall <= 0 {
		return
	}

	for {
		prev := c.disconnectedAt.Load()
		if prev > 0 && prev <= discWall {
			return
		}

		if c.disconnectedAt.CompareAndSwap(prev, discWall) {
			return
		}
	}
}

func (c *Client) closeIdleConnections() {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func (c *Client) runSuspendWatchdog(ctx context.Context) {
	ticker := time.NewTicker(suspendWatchdogInterval)
	defer ticker.Stop()

	c.runSuspendWatchdogLoop(ctx, ticker.C, c.watchdogNow, suspendWatchdogInterval+suspendWatchdogDrift)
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
	if ctx.Err() != nil || c.sessionExpired.Load() || c.loggedOut.Load() || !c.connected.Load() {
		return
	}

	conn, handled := c.claimSuspendAction(resetSeq)
	if !handled {
		return
	}

	// Backdate disconnectedAt to the pre-sleep wall-clock time before closing
	// Trouter so flushChannelMemberCacheOnReconnect measures the full suspend
	// duration instead of trouterSupervisor's post-wake timestamp.
	c.backdateDisconnectedAt(wallDelta)

	// Evict stale pooled HTTP sockets before closing Trouter so allocateTrouter
	// and endpoint registration never reuse a dead pre-sleep connection.
	c.closeIdleConnections()

	if conn == nil {
		if c.logger != nil {
			c.logger.Warnf("MS Teams wall-clock jump detected (%s, system suspend/resume); refreshed HTTP pool and disconnect timestamp", wallDelta.Round(time.Second))
		}

		return
	}

	if c.logger != nil {
		c.logger.Warnf("MS Teams wall-clock jump detected (%s, system suspend/resume); forcing reconnect", wallDelta.Round(time.Second))
	}

	_ = conn.Close()
}
