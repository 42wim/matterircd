package irckit

import (
	"context"
	"strings"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/sorcix/irc"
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

func (u *User) setSelfStatus(status string) {
	base := baseStatus(status)
	if base == "" {
		u.selfStatus.Store(nil)

		return
	}

	u.selfStatus.Store(&base)
}

func (u *User) getSelfStatus() string {
	if p := u.selfStatus.Load(); p != nil {
		return *p
	}

	return ""
}

func (u *User) touchActivity() {
	u.lastActivity.Store(time.Now().UnixNano())
}

func isActiveCommand(cmd string) bool {
	switch cmd {
	case irc.PRIVMSG, "TAGMSG", irc.JOIN, irc.PART, irc.TOPIC, irc.INVITE, irc.KICK, irc.NICK: //nolint:goconst
		return true
	default:
		return false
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

	return time.Duration(sc.AntiIdleInterval) * time.Second
}

func (u *User) shouldSkipAntiIdle() bool {
	if u.away.Load() || u.quitting.Load() || u.disconnected.Load() {
		return true
	}

	status := u.getSelfStatus()
	if status != "" && status != statusOnline {
		return true
	}

	return false
}

func (u *User) antiIdleStep(ctx context.Context, br bridge.Bridger, interval time.Duration) time.Duration {
	if u.shouldSkipAntiIdle() {
		return interval
	}

	if lastAct := u.lastActivity.Load(); lastAct > 0 {
		elapsed := time.Since(time.Unix(0, lastAct))
		if elapsed >= 0 && elapsed < interval {
			return interval - elapsed
		}
	}

	err := br.SetStatus(ctx, statusOnline)
	if err != nil && ctx.Err() == nil {
		logger.Debugf("anti-idle SetStatus failed: %v", err)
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

	timerCh := armTimer(&timer, u.antiIdleInterval())

	for {
		select {
		case <-ctx.Done():
			return
		case <-reloadCh:
			timerCh = armTimer(&timer, u.antiIdleInterval())
		case <-timerCh:
			interval := u.antiIdleInterval()
			if interval <= 0 {
				timerCh = armTimer(&timer, 0)

				continue
			}

			next := u.antiIdleStep(ctx, br, interval)
			timerCh = armTimer(&timer, next)
		}
	}
}
