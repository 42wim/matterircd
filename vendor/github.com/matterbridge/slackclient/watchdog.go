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

			c.handleSuspendResumeForSeq(ctx, wallDelta, resetSeq)
		}
	}
}

func (c *Client) handleSuspendResume(ctx context.Context, wallDelta time.Duration) {
	c.handleSuspendResumeForSeq(ctx, wallDelta, c.watchdogResetSeq.Load())
}

func (c *Client) handleSuspendResumeForSeq(ctx context.Context, wallDelta time.Duration, resetSeq uint64) {
	if ctx.Err() != nil || !c.connected.Load() || !c.wsConnected.Load() {
		return
	}

	rtm := c.rtmClient()
	if rtm == nil {
		return
	}

	rtm.forceReconnectIf(errSuspendResume, func() bool {
		return c.watchdogResetSeq.Load() == resetSeq
	}, func() {
		c.logger.Warnf("Slack wall-clock jump detected (%s, system suspend/resume); forcing reconnect", wallDelta.Round(time.Second))
	})
}
