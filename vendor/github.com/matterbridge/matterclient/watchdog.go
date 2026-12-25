package matterclient

import (
	"context"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
)

const (
	suspendWatchdogInterval = 30 * time.Second
	suspendWatchdogDrift    = 15 * time.Second
)

func (m *Client) watchdogNow() time.Time {
	if m.watchdogClock != nil {
		return m.watchdogClock()
	}

	return time.Now()
}

func (m *Client) resetSuspendWatchdog() {
	m.resetSuspendWatchdogAt(m.watchdogNow())
}

func (m *Client) resetSuspendWatchdogAt(now time.Time) {
	m.watchdogResetWall.Store(now.Round(0).UnixNano())
	m.watchdogResetSeq.Add(1)
}

func (m *Client) claimSuspendWs(resetSeq uint64) *model.WebSocketClient {
	m.wsMu.Lock()
	defer m.wsMu.Unlock()

	if m.WsQuit || !m.WsConnected || m.WsClient == nil || m.suspendClosedWs == m.WsClient || m.watchdogResetSeq.Load() != resetSeq {
		return nil
	}

	m.suspendClosedWs = m.WsClient

	return m.WsClient
}

func (m *Client) closeIdleConnections() {
	if m.Client != nil && m.Client.HTTPClient != nil {
		m.Client.HTTPClient.CloseIdleConnections()
	}
}

func (m *Client) runSuspendWatchdog(ctx context.Context) {
	ticker := time.NewTicker(suspendWatchdogInterval)
	defer ticker.Stop()

	m.runSuspendWatchdogLoop(ctx, ticker.C, m.watchdogNow, suspendWatchdogInterval+suspendWatchdogDrift)
}

func (m *Client) runSuspendWatchdogLoop(ctx context.Context, tickCh <-chan time.Time, nowFn func() time.Time, threshold time.Duration) {
	// Strip monotonic reading via .Round(0) so wall-clock jumps across laptop
	// suspend/resume are detected immediately on the first tick after wake.
	prevWall := nowFn().Round(0)

	for {
		select {
		case <-ctx.Done():
			return
		case <-tickCh:
			resetSeq := m.watchdogResetSeq.Load()
			nowWall := nowFn().Round(0)

			effectivePrev := prevWall

			if resetNano := m.watchdogResetWall.Load(); resetNano != 0 {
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

			if m.watchdogResetSeq.Load() != resetSeq {
				continue
			}

			m.handleSuspendResume(ctx, wallDelta, resetSeq)
		}
	}
}

func (m *Client) handleSuspendResume(ctx context.Context, wallDelta time.Duration, resetSeq uint64) {
	if ctx.Err() != nil || m.isWsQuit() || m.loggedOut.Load() || m.sessionExpired.Load() {
		return
	}

	ws := m.claimSuspendWs(resetSeq)
	if ws == nil {
		return
	}

	if m.logger != nil {
		m.logger.Warnf("Mattermost wall-clock jump detected (%s, system suspend/resume); forcing reconnect", wallDelta.Round(time.Second))
	}

	// Evict stale pooled HTTP sockets before closing the WebSocket so GetMe
	// and WebSocket redial inside recoverWs never reuse a dead connection.
	m.closeIdleConnections()

	// Closing the underlying WebSocket transport unblocks the SDK's Listen()
	// reader so WsReceiver emits OnWsDisconnect once and runs recoverWs.
	_ = wsSafely(func() { _ = ws.Conn.Close() })
}
