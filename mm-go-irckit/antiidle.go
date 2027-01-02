package irckit

import (
	"context"
	"strings"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/sirupsen/logrus"
	"github.com/sorcix/irc"
)

const (
	minAntiIdleInterval = 30 * time.Second
	antiIdleCallTimeout = 10 * time.Second
)

var antiIdleWakeCooldown = minAntiIdleInterval

type selfStatusKind uint8

const (
	selfStatusUnknown selfStatusKind = iota
	selfStatusOnline
	selfStatusNonOnline
)

const (
	selfStatusKindBits = 2
	selfStatusKindMask = (1 << selfStatusKindBits) - 1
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
	case statusOnline, statusActive, statusAvailable:
		return selfStatusOnline
	case "", "unknown":
		return selfStatusUnknown
	default:
		return selfStatusNonOnline
	}
}

func (u *User) setSelfStatus(status string) {
	kind := uint64(classifySelfStatus(status))

	for {
		cur := u.selfStatus.Load()
		next := ((cur>>selfStatusKindBits)+1)<<selfStatusKindBits | kind

		if u.selfStatus.CompareAndSwap(cur, next) {
			return
		}
	}
}

func (u *User) selfStatusToken() uint64 {
	return u.selfStatus.Load()
}

func (u *User) setSelfStatusIfUnchanged(token uint64, status string) bool {
	next := ((token>>selfStatusKindBits)+1)<<selfStatusKindBits | uint64(classifySelfStatus(status))

	return u.selfStatus.CompareAndSwap(token, next)
}

func (u *User) getSelfStatus() selfStatusKind {
	return selfStatusKind(u.selfStatus.Load() & selfStatusKindMask)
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

// recoversRemoteAway reports whether remote "away" with SyncAwayStatus=false
// should be treated as an automatic idle state rather than a manual away:
// ActivityRefresher bridges preserve manual away server-side, and
// ConnectPresenceSetter bridges (e.g. Matrix) use "unavailable" as an
// automatic idle presence without a manual away flag.
func recoversRemoteAway(br bridge.Bridger) bool {
	if _, ok := br.(bridge.ActivityRefresher); ok {
		return true
	}

	setter, ok := br.(bridge.ConnectPresenceSetter)

	return ok && setter.SetOnlineOnConnect()
}

func (u *User) syncInitialSelfStatus(br bridge.Bridger) {
	u.syncInitialSelfStatusWithCtx(u.sessionContext(), br)
}

func (u *User) syncInitialSelfStatusWithCtx(sessionCtx context.Context, br bridge.Bridger) {
	u.away.Store(false)
	u.setSelfStatus("")
	u.lastActivity.Store(0)

	syncAway := u.cfg.Current().SyncAwayStatus
	if !syncAway && u.antiIdleInterval() <= 0 {
		return
	}

	me := br.GetMe()
	if me == nil || me.User == "" {
		return
	}

	callCtx, cancel := context.WithTimeout(sessionCtx, antiIdleCallTimeout)
	defer cancel()

	status, _ := br.StatusUser(callCtx, me.User)
	if u.isSessionStale(br, sessionCtx) || u.away.Load() {
		return
	}

	base := baseStatus(status)

	// Do not lock out anti-idle on initial "offline" at login time (presence may
	// not have propagated yet), or on remote "away" when SyncAwayStatus is off
	// and the bridge recovers from automatic idle away.
	recovers := recoversRemoteAway(br)
	if base != "" && base != statusOffline && (syncAway || !recovers || base != statusAway) {
		u.setSelfStatus(base)
	}

	if syncAway && base == statusAway && u.away.CompareAndSwap(false, true) {
		_ = u.Srv.EncodeMessage(u, irc.RPL_NOWAWAY, []string{u.getNick()}, "You have been marked as being away")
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
	if u.away.Load() || u.quitting.Load() || u.connState.Load() != connStateConnected {
		return true
	}

	return u.getSelfStatus() == selfStatusNonOnline
}

func (u *User) antiIdleStep(ctx context.Context, br bridge.Bridger, interval time.Duration, force bool) time.Duration {
	if !u.statusMu.LockContext(ctx) {
		return interval
	}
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

	if err != nil {
		if ctx.Err() == nil && logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
			logger.Debugf("anti-idle refresh failed: %v", u.redactErrForLog(err))
		}

		return interval
	}

	if force {
		logger.Debugf("anti-idle: received remote away status while not away (SyncAwayStatus=false); refreshed activity")
		u.sendServerNotice("Received remote away status from server while not away; refreshed activity via anti-idle", br.Protocol())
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

type antiIdleLoop struct {
	user        *User
	br          bridge.Bridger
	timer       *time.Timer
	timerCh     <-chan time.Time
	interval    time.Duration
	lastWake    time.Time
	pendingWake bool
}

func (l *antiIdleLoop) stop() {
	if l.timer != nil {
		l.timer.Stop()
	}
}

func (l *antiIdleLoop) reset(d time.Duration) {
	l.timerCh = armTimer(&l.timer, d)
}

func (l *antiIdleLoop) onReload() {
	newInterval := l.user.antiIdleInterval()
	if newInterval == l.interval {
		return
	}

	l.interval = newInterval
	if l.interval <= 0 {
		l.pendingWake = false
		l.reset(0)

		return
	}

	if !l.pendingWake {
		l.reset(l.interval)
	}
}

func (l *antiIdleLoop) onWake(ctx context.Context) {
	l.interval = l.user.antiIdleInterval()
	if l.interval <= 0 {
		l.pendingWake = false
		l.reset(0)

		return
	}

	if !l.lastWake.IsZero() {
		if rem := antiIdleWakeCooldown - time.Since(l.lastWake); rem > 0 {
			if !l.pendingWake {
				l.pendingWake = true
				l.reset(rem)
			}

			return
		}
	}

	l.pendingWake = false
	l.lastWake = time.Now()
	l.reset(l.user.antiIdleStep(ctx, l.br, l.interval, true))
}

func (l *antiIdleLoop) onTick(ctx context.Context) {
	l.interval = l.user.antiIdleInterval()
	if l.interval <= 0 {
		l.pendingWake = false
		l.reset(0)

		return
	}

	force := l.pendingWake
	l.pendingWake = false

	if force {
		l.lastWake = time.Now()
	}

	l.reset(l.user.antiIdleStep(ctx, l.br, l.interval, force))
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

	loop := antiIdleLoop{
		user:     u,
		br:       br,
		interval: u.antiIdleInterval(),
	}

	loop.reset(loop.interval)
	defer loop.stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-reloadCh:
			loop.onReload()
		case <-u.antiIdleWake:
			loop.onWake(ctx)
		case <-loop.timerCh:
			loop.onTick(ctx)
		}
	}
}
