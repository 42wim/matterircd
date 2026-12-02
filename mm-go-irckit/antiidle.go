package irckit

import (
	"context"
	"strings"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/sorcix/irc"
)

const (
	minAntiIdleInterval = 30 * time.Second
	antiIdleCallTimeout = 10 * time.Second
)

type selfStatusKind int32

const (
	selfStatusUnknown selfStatusKind = iota
	selfStatusOnline
	selfStatusNonOnline
)

// baseStatus extracts the lowercase status token before any custom message or
// metadata suffix (e.g. "away: Lunch" or "online (Local time: ...)").
func baseStatus(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.IndexAny(s, ": "); idx >= 0 {
		s = s[:idx]
	}

	return strings.ToLower(s)
}

func classifySelfStatus(raw string) selfStatusKind {
	switch baseStatus(raw) {
	case statusOnline, "active", "available":
		return selfStatusOnline
	case "", "unknown":
		return selfStatusUnknown
	default:
		return selfStatusNonOnline
	}
}

func (u *User) setSelfStatus(status string) {
	u.selfStatus.Store(int32(classifySelfStatus(status)))
}

func (u *User) getSelfStatus() selfStatusKind {
	return selfStatusKind(u.selfStatus.Load())
}

func (u *User) touchActivity() {
	u.lastActivity.Store(time.Now().UnixNano())
}

func (u *User) wakeAntiIdle() {
	if u.antiIdleWake == nil {
		return
	}

	select {
	case u.antiIdleWake <- struct{}{}:
	default:
	}
}

func (u *User) syncInitialSelfStatus(br bridge.Bridger) {
	u.away.Store(false)
	u.setSelfStatus("")
	u.lastActivity.Store(0)

	syncAway := u.cfg.Current().SyncAwayStatus
	if !syncAway && u.antiIdleInterval() <= 0 {
		return
	}

	status, _ := br.StatusUser(u.ctx, br.GetMe().User)
	base := baseStatus(status)

	// Do not lock out anti-idle on initial "offline" at login time (presence may
	// not have propagated yet), or on remote "away" when SyncAwayStatus is off
	// and the bridge implements ActivityRefresher (non-manual heartbeat that
	// preserves manual away while recovering from automatic away).
	_, refreshes := br.(bridge.ActivityRefresher)
	if base != "" && base != statusOffline && (syncAway || !refreshes || base != statusAway) {
		u.setSelfStatus(base)
	}

	if syncAway && base == statusAway {
		u.away.Store(true)

		_ = u.Srv.EncodeMessage(u, irc.RPL_NOWAWAY, []string{u.Nick}, "You have been marked as being away")
	}
}

func (u *User) antiIdleInterval() time.Duration {
	if u.cfg == nil || !u.hasSharedCfg() {
		return 0
	}

	sc := u.sharedCfg()
	if !sc.AntiIdle || sc.AntiIdleInterval <= 0 {
		return 0
	}

	return max(time.Duration(sc.AntiIdleInterval)*time.Second, minAntiIdleInterval)
}

func (u *User) shouldSkipAntiIdle() bool {
	if u.away.Load() || u.quitting.Load() || u.disconnected.Load() {
		return true
	}

	return u.getSelfStatus() == selfStatusNonOnline
}

func (u *User) antiIdleStep(ctx context.Context, br bridge.Bridger, interval time.Duration, force bool) time.Duration {
	u.statusMu.Lock()
	defer u.statusMu.Unlock()

	if ctx.Err() != nil || u.shouldSkipAntiIdle() {
		return interval
	}

	if !force {
		if lastAct := u.lastActivity.Load(); lastAct > 0 {
			elapsed := time.Since(time.Unix(0, lastAct))
			if elapsed >= 0 && elapsed < interval {
				return interval - elapsed
			}
		}
	}

	callCtx, cancel := context.WithTimeout(ctx, antiIdleCallTimeout)
	defer cancel()

	var err error

	if refresher, ok := br.(bridge.ActivityRefresher); ok {
		err = refresher.RefreshActivity(callCtx)
	} else {
		err = br.SetStatus(callCtx, statusOnline)
	}

	if err != nil && ctx.Err() == nil {
		logger.Debugf("anti-idle refresh failed: %v", err)
	}

	return interval
}

func armTimer(t **time.Timer, d time.Duration) <-chan time.Time {
	if d <= 0 {
		if *t != nil {
			(*t).Stop()
		}

		return nil
	}

	if *t == nil {
		*t = time.NewTimer(d)
	} else {
		(*t).Reset(d)
	}

	return (*t).C
}

func (u *User) runAntiIdle(ctx context.Context, br bridge.Bridger) {
	reloadCh := make(chan struct{}, 1)

	if u.cfg != nil {
		unregister := u.cfg.RegisterReloadHook(func(_ *config.RuntimeConfig) {
			select {
			case reloadCh <- struct{}{}:
			default:
			}
		})
		defer unregister()
	}

	var timer *time.Timer

	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	currentInterval := u.antiIdleInterval()
	timerCh := armTimer(&timer, currentInterval)

	for {
		select {
		case <-ctx.Done():
			return
		case <-reloadCh:
			newInterval := u.antiIdleInterval()
			if newInterval != currentInterval {
				currentInterval = newInterval
				timerCh = armTimer(&timer, currentInterval)
			}
		case <-u.antiIdleWake:
			if last := u.lastReactiveWake.Load(); last > 0 && time.Since(time.Unix(0, last)) < minAntiIdleInterval {
				continue
			}

			currentInterval = u.antiIdleInterval()
			if currentInterval <= 0 {
				timerCh = armTimer(&timer, 0)

				continue
			}

			u.lastReactiveWake.Store(time.Now().UnixNano())
			next := u.antiIdleStep(ctx, br, currentInterval, true)
			timerCh = armTimer(&timer, next)
		case <-timerCh:
			currentInterval = u.antiIdleInterval()
			if currentInterval <= 0 {
				timerCh = armTimer(&timer, 0)

				continue
			}

			next := u.antiIdleStep(ctx, br, currentInterval, false)
			timerCh = armTimer(&timer, next)
		}
	}
}
