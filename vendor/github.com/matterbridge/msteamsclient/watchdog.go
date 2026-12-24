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

func (c *Client) claimSuspendWS() *websocket.Conn {
	c.wsMu.Lock()
	conn := c.wsConn

	if conn == nil || !c.wsConnected.Load() {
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

	c.runSuspendWatchdogLoop(ctx, ticker.C, time.Now, suspendWatchdogInterval+suspendWatchdogDrift)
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
	if ctx.Err() != nil || c.sessionExpired.Load() || !c.connected.Load() || !c.wsConnected.Load() {
		return
	}

	conn := c.claimSuspendWS()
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
