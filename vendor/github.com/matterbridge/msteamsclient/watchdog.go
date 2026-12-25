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
	return c.claimSuspendWSForSeq(c.watchdogResetSeq.Load())
}

func (c *Client) claimSuspendWSForSeq(resetSeq uint64) *websocket.Conn {
	c.wsMu.Lock()
	conn := c.wsConn

	if conn == nil || !c.wsConnected.Load() || c.watchdogResetSeq.Load() != resetSeq {
		c.wsMu.Unlock()

		return nil
	}

	c.wsConn = nil
	c.wsConnected.Store(false)
	c.wsMu.Unlock()

	c.failWsPingWaiters(errTrouterClosed)

	return conn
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
	if ctx.Err() != nil || c.sessionExpired.Load() || !c.connected.Load() || !c.wsConnected.Load() {
		return
	}

	conn := c.claimSuspendWSForSeq(resetSeq)
	if conn == nil {
		return
	}

	if c.logger != nil {
		c.logger.Warnf("MS Teams wall-clock jump detected (%s, system suspend/resume); forcing reconnect", wallDelta.Round(time.Second))
	}

	// Evict stale pooled HTTP sockets before closing Trouter so allocateTrouter
	// and endpoint registration never reuse a dead pre-sleep connection.
	c.closeIdleConnections()

	_ = conn.Close()
}
