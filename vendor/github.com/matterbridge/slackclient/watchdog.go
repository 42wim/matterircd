package slackclient

import (
	"context"
	"time"
)

const (
	suspendWatchdogInterval = 30 * time.Second
	suspendWatchdogDrift    = 15 * time.Second
)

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

	rtm := c.rtmClient()
	if rtm == nil {
		return
	}

	rtm.forceReconnect(errSuspendResume, func() {
		c.logger.Warnf("Slack wall-clock jump detected (%s, system suspend/resume); forcing reconnect", wallDelta.Round(time.Second))
	})
}
