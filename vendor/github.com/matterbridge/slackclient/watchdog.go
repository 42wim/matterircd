package slackclient

import (
	"context"
	"net"
	"time"
)

const (
	suspendWatchdogInterval = 30 * time.Second
	suspendWatchdogDrift    = 15 * time.Second
)

func (c *Client) setActiveWSConn(conn net.Conn) {
	c.wsConnMu.Lock()
	c.activeWSConn = conn
	c.wsConnMu.Unlock()

	c.suspendResetInFlight.Store(false)
}

func (c *Client) clearActiveWSConn() {
	c.wsConnMu.Lock()
	c.activeWSConn = nil
	c.wsConnMu.Unlock()
}

func (c *Client) takeActiveWSConn() net.Conn {
	c.wsConnMu.Lock()
	conn := c.activeWSConn
	c.activeWSConn = nil
	c.wsConnMu.Unlock()

	return conn
}

func (c *Client) restoreActiveWSConn(conn net.Conn) {
	c.wsConnMu.Lock()
	if c.activeWSConn == nil {
		c.activeWSConn = conn
	}
	c.wsConnMu.Unlock()
}

func (c *Client) startSuspendWatchdog() {
	c.watchdogMu.Lock()
	defer c.watchdogMu.Unlock()

	c.stopSuspendWatchdogLocked()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	c.watchdogCancel = cancel
	c.watchdogDone = done

	go func() {
		defer close(done)

		c.runSuspendWatchdog(ctx)
	}()
}

func (c *Client) stopSuspendWatchdog() {
	c.watchdogMu.Lock()
	defer c.watchdogMu.Unlock()

	c.stopSuspendWatchdogLocked()
}

func (c *Client) stopSuspendWatchdogLocked() {
	cancel := c.watchdogCancel
	done := c.watchdogDone
	c.watchdogCancel = nil
	c.watchdogDone = nil

	if cancel != nil {
		cancel()
	}

	if done != nil {
		<-done
	}

	c.suspendResetInFlight.Store(false)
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
	if ctx.Err() != nil || !c.connected.Load() || !c.wsConnected.Load() {
		return
	}

	if !c.suspendResetInFlight.CompareAndSwap(false, true) {
		return
	}

	conn := c.takeActiveWSConn()
	if conn == nil {
		c.suspendResetInFlight.Store(false)

		return
	}

	if ctx.Err() != nil || !c.connected.Load() || !c.wsConnected.Load() {
		if ctx.Err() == nil && c.connected.Load() {
			c.restoreActiveWSConn(conn)
		}

		c.suspendResetInFlight.Store(false)

		return
	}

	c.logger.Warnf("Slack wall-clock jump detected (%s, system suspend/resume); forcing reconnect", wallDelta.Round(time.Second))

	// Closing the underlying TCP connection unblocks slack-go's ReadJSON with an
	// unintentional error so ManageConnection immediately dials a fresh RTM socket.
	_ = conn.Close()
}
