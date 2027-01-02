package matrixclient

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

const (
	initialSyncReconnectDelay = 250 * time.Millisecond
	maxSyncBackoff            = 30 * time.Second
	maxSyncRetryWait          = 30 * time.Second
	maxInitialLoginRetries    = 2
	maxLoginRetries           = 10
	maxAPIRetries             = 10
	defaultRateLimit          = 3 * time.Second

	// Users not seen active for this long are reported offline, matching matterclient.
	activeThreshold = 20 * time.Minute
	maintainEvery   = time.Minute

	// Bounds and rate-limits per-user status, avatar, and timezone lookups, matching matterclient.
	inactiveFetchTimeout   = 3 * time.Second
	freshStatusMinInterval = 30 * time.Second
	timezoneTTL            = 5 * time.Minute
	maxSharedTimezones     = 1024
	maxTZCacheEntries      = 4096
	avatarTTL              = 5 * time.Minute
	ownDeviceConfirmTTL    = time.Minute
	maxAvatarCacheEntries  = 4096

	lastViewedDebounce = 3 * time.Second
	typingDebounce     = 4 * time.Second
	debounceMapLimit   = 1024
)

// viewedMark is the last read receipt we sent for a room.
type viewedMark struct {
	eventID id.EventID
	at      time.Time
}

func loginReq(cred Credentials, deviceID id.DeviceID) *mautrix.ReqLogin {
	return &mautrix.ReqLogin{
		Type:             mautrix.AuthTypePassword,
		Identifier:       mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: cred.Login},
		Password:         cred.Pass,
		DeviceID:         deviceID,
		StoreCredentials: true,

		InitialDeviceDisplayName: cred.DeviceName,
	}
}

// applyDeviceName renames our device when it differs, as the login name only
// applies to newly created devices. Failure is not fatal.
func (c *Client) applyDeviceName(ctx context.Context) {
	if c.cred.DeviceName == "" || c.mc.DeviceID == "" {
		return
	}

	gen := c.ownDeviceConfirmGeneration()

	info, err := c.mc.GetDeviceInfo(ctx, c.mc.DeviceID)
	if err == nil {
		c.noteOwnDeviceConfirmed(c.mc.DeviceID, gen)

		if info.DisplayName == c.cred.DeviceName {
			return
		}
	}

	gen = c.ownDeviceConfirmGeneration()

	err = c.mc.SetDeviceInfo(ctx, c.mc.DeviceID, &mautrix.ReqDeviceInfo{DisplayName: c.cred.DeviceName})
	if err != nil {
		if errors.Is(err, mautrix.MUnknownToken) || errors.Is(err, mautrix.MNotFound) {
			c.clearOwnDeviceConfirmed()
		}

		c.logger.Warnf("could not set device name: %s", c.redactErr(err))

		return
	}

	c.noteOwnDeviceConfirmed(c.mc.DeviceID, gen)
}

func (c *Client) ownDeviceConfirmGeneration() uint64 {
	c.ownDeviceConfirmMu.Lock()
	gen := c.ownDeviceConfirmGen
	c.ownDeviceConfirmMu.Unlock()

	return gen
}

func (c *Client) noteOwnDeviceConfirmed(deviceID id.DeviceID, expectedGen uint64) {
	if deviceID == "" {
		return
	}

	c.ownDeviceConfirmMu.Lock()
	if c.ownDeviceConfirmGen == expectedGen && !c.sessionExpired.Load() {
		c.ownDeviceConfirmedID = deviceID
		c.ownDeviceConfirmedAt = c.watchdogNow().Round(0)
	}
	c.ownDeviceConfirmMu.Unlock()
}

func (c *Client) clearOwnDeviceConfirmed() {
	c.ownDeviceConfirmMu.Lock()
	c.ownDeviceConfirmGen++
	c.ownDeviceConfirmedID = ""
	c.ownDeviceConfirmedAt = time.Time{}
	c.ownDeviceConfirmMu.Unlock()
}

func (c *Client) confirmOwnDevice(ctx context.Context) error {
	deviceID := c.mc.DeviceID
	if deviceID == "" {
		return errors.New("get own device from server: empty device ID")
	}

	now := c.watchdogNow().Round(0)

	c.ownDeviceConfirmMu.Lock()
	gen := c.ownDeviceConfirmGen
	elapsed := now.Sub(c.ownDeviceConfirmedAt)
	fresh := c.ownDeviceConfirmedID == deviceID &&
		!c.ownDeviceConfirmedAt.IsZero() &&
		elapsed >= 0 &&
		elapsed < ownDeviceConfirmTTL
	c.ownDeviceConfirmMu.Unlock()

	if fresh {
		return nil
	}

	_, err := c.mc.GetDeviceInfo(ctx, deviceID)
	if err != nil {
		c.clearOwnDeviceConfirmed()

		return fmt.Errorf("get own device %s from server: %w", deviceID, err)
	}

	c.noteOwnDeviceConfirmed(deviceID, gen)

	return nil
}

func (c *Client) onSynced() (bool, time.Duration) {
	now := time.Now()
	prevSync := c.lastSync.Swap(now.UnixNano())
	c.resetSuspendWatchdog()
	wasConnected := c.connected.Swap(true)
	wasSynced := c.synced.Swap(true)

	if !wasSynced || wasConnected {
		return false, 0
	}

	var downtime time.Duration
	if prevSync > 0 {
		downtime = now.Sub(time.Unix(0, prevSync))
	}

	return true, downtime
}

func (c *Client) notifyReconnect(info ReconnectInfo) bool {
	if h, ok := c.handler.(ReconnectInfoHandler); ok {
		h.OnReconnectInfo(info)

		return true
	}

	if h, ok := c.handler.(ReconnectHandler); ok {
		h.OnReconnect(info.Downtime)
	}

	return false
}

func (c *Client) notifyLimitedBefore(limited map[id.RoomID]string) {
	if h, ok := c.handler.(LimitedTimelineHandler); ok {
		h.OnLimitedTimelineBefore(limited)
	}
}

func (c *Client) notifyLimitedAfter(limited map[id.RoomID]string) {
	if h, ok := c.handler.(LimitedTimelineHandler); ok {
		h.OnLimitedTimelineAfter(limited)
	}
}

func nextSyncBackoff(wasConnected bool, backoff time.Duration) (time.Duration, time.Duration) {
	if wasConnected {
		return initialSyncReconnectDelay, time.Second
	}

	return backoff, min(backoff*2, maxSyncBackoff)
}

func jitterBackoff(base time.Duration) time.Duration {
	if base <= 1 {
		return base
	}

	jitter, err := rand.Int(rand.Reader, big.NewInt(int64(base/2)+1))
	if err != nil {
		return base
	}

	return base + time.Duration(jitter.Int64())
}

func (c *Client) onSyncFailed(err error, wait time.Duration) {
	wasConnected := c.connected.Swap(false)

	c.resetConnections()

	c.apiLogger.Warnf("sync failed: %s, retrying in %s", c.redactErr(err), wait.Round(time.Millisecond))

	if wasConnected {
		c.notifyDisconnect(err)
	}
}

func (c *Client) notifyDisconnect(err error) {
	if c.onDisconnect == nil || !c.synced.Load() || c.sessionExpired.Load() {
		return
	}

	if c.ctx != nil && c.ctx.Err() != nil {
		return
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		c.onDisconnect(err)
	}()

	if c.ctx == nil {
		<-done

		return
	}

	select {
	case <-done:
	case <-c.ctx.Done():
	}
}

func (c *Client) handleSyncLoopError(err error) (error, bool) {
	if errors.Is(err, mautrix.MUserDeactivated) {
		c.handleSessionExpired(fmt.Errorf("%w: %w", ErrAuthExpired, err))

		return nil, true
	}

	if !errors.Is(err, mautrix.MUnknownToken) && !errors.Is(err, mautrix.MMissingToken) {
		return err, false
	}

	reloginErr := c.relogin(c.ctx)
	if reloginErr == nil {
		return err, false
	}

	c.apiLogger.Errorf("relogin: %s", c.redactErr(reloginErr))

	if errors.Is(reloginErr, ErrAuthExpired) {
		c.handleSessionExpired(reloginErr)

		return nil, true
	}

	return reloginErr, false
}

// ErrAuthExpired indicates that the Matrix access token or credentials have
// expired or been revoked and cannot be renewed without re-authenticating.
var ErrAuthExpired = errors.New("matrixclient: access token expired or revoked and cannot be renewed")

// relogin obtains a new access token, reusing the device. It must only be
// called while the sync loop is not running a sync, as it replaces the token.
func (c *Client) handleSessionExpired(err error) {
	if !c.sessionExpired.CompareAndSwap(false, true) {
		return
	}

	c.apiLogger.Errorf("Matrix session expired; stopping sync loop (re-authentication required): %v", c.redactErr(err))
	c.connected.Store(false)
	c.clearOwnDeviceConfirmed()
	c.cancel()
	c.stopHoldbacks()

	if c.onDisconnect != nil {
		go c.onDisconnect(err)
	}
}

func (c *Client) relogin(ctx context.Context) error {
	c.clearOwnDeviceConfirmed()

	if c.cred.Token != "" {
		return ErrAuthExpired
	}

	req := loginReq(c.cred, c.mc.DeviceID)
	req.StoreCredentials = false

	for attempt := 0; ; attempt++ {
		resp, err := c.mc.Login(ctx, req)
		if err == nil {
			if resp != nil && resp.AccessToken != "" {
				tok := resp.AccessToken
				c.authToken.Store(&tok)
			}

			return nil
		}

		if errors.Is(err, mautrix.MForbidden) || errors.Is(err, mautrix.MUserDeactivated) {
			return fmt.Errorf("%w: %w", ErrAuthExpired, err)
		}

		retry, herr := c.HandleRetry(ctx, "login", err, attempt, maxLoginRetries)
		if herr != nil {
			return herr
		}

		if !retry {
			return err
		}
	}
}

// HandleRetry decides whether a failed API call should be retried, sleeping
// before returning true. Rate limits respect the server's retry_after_ms and
// other 4xx errors are not retried. It returns an error only when ctx is done.
func (c *Client) HandleRetry(ctx context.Context, name string, err error, current, maxLimit int) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}

	if current >= maxLimit {
		return false, nil
	}

	wait := time.Duration(current+1) * time.Second

	var httpErr mautrix.HTTPError
	if errors.As(err, &httpErr) && httpErr.Response != nil {
		status := httpErr.Response.StatusCode

		switch {
		case status == http.StatusTooManyRequests:
			wait = defaultRateLimit

			if httpErr.RespError != nil {
				if ms, ok := httpErr.RespError.ExtraData["retry_after_ms"].(float64); ok && ms > 0 {
					wait = time.Duration(ms) * time.Millisecond
				}
			}
		case status < http.StatusInternalServerError:
			return false, nil
		}
	}

	c.logger.Warnf("%s failed: %s, retrying in %s (attempt %d/%d)", name, c.redactErr(err), wait, current+1, maxLimit)

	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-time.After(wait):
		return true, nil
	}
}

// Reconnect restarts the sync and logs in again, reusing the device. It
// returns immediately, the sync goroutine does the work so the access token
// is never replaced while a request is using it.
func (c *Client) Reconnect() {
	c.forceRelogin.Store(true)
	c.mc.StopSync()
}

// HttpPing checks that the homeserver is reachable and our access token is valid
// by performing a live /account/whoami request.
func (c *Client) HttpPing(ctx context.Context) error {
	if c.mc == nil {
		return errors.New("matrixclient: client not initialized")
	}

	_, err := c.mc.Whoami(ctx)

	return err
}

// Ping checks that the homeserver is reachable and our access token is valid.
func (c *Client) Ping(ctx context.Context) error {
	return c.HttpPing(ctx)
}

// ServerVersions returns the Matrix spec versions supported by the homeserver.
func (c *Client) ServerVersions(ctx context.Context) ([]string, error) {
	var (
		resp *mautrix.RespVersions
		err  error
	)

	for attempt := 0; ; attempt++ {
		resp, err = c.mc.Versions(ctx)
		if err == nil {
			break
		}

		retry, herr := c.HandleRetry(ctx, "ServerVersions", err, attempt, maxAPIRetries)
		if herr != nil {
			return nil, herr
		}

		if !retry {
			return nil, err
		}
	}

	versions := make([]string, 0, len(resp.Versions))
	for _, v := range resp.Versions {
		versions = append(versions, v.String())
	}

	return versions, nil
}

// LastSync returns when the last sync response was processed, the zero time if none yet.
func (c *Client) LastSync() time.Time {
	ns := c.lastSync.Load()
	if ns == 0 {
		return time.Time{}
	}

	return time.Unix(0, ns)
}

// maintainPresence reports users without recent activity as offline and drops
// presence of users we no longer share a room with.
func (c *Client) maintainPresence() {
	ticker := time.NewTicker(maintainEvery)
	defer ticker.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			c.expirePresence(time.Now())
		}
	}
}

func (c *Client) expirePresence(now time.Time) {
	cutoff := now.Add(-activeThreshold).UnixMilli()

	c.Lock()
	defer c.Unlock()

	for userID, p := range c.presence {
		if _, ok := c.users[userID]; !ok {
			delete(c.presence, userID)
			delete(c.presenceFetched, userID)

			continue
		}

		if p.Status != StatusOffline && p.LastActivityAt > 0 && p.LastActivityAt < cutoff {
			// Don't immediately downgrade a server-confirmed status that is still
			// inside the forced-refresh cooldown window.
			if p.verifiedAt > 0 && now.Sub(time.Unix(p.verifiedAt, 0)) <= freshStatusMinInterval {
				continue
			}

			p.Status = StatusOffline
			p.verifiedAt = 0
			c.presence[userID] = p
			delete(c.presenceFetched, userID)
		}
	}
}

// logSyncSummary explains what woke a sync up, to tell short back to back syncs apart.
func (c *Client) logSyncSummary(res *mautrix.RespSync) {
	c.apiLogger.Tracef("sync content: joined=%d invited=%d left=%d presence=%d to_device=%d account_data=%d devices_changed=%d otk=%v",
		len(res.Rooms.Join), len(res.Rooms.Invite), len(res.Rooms.Leave), len(res.Presence.Events),
		len(res.ToDevice.Events), len(res.AccountData.Events), len(res.DeviceLists.Changed), res.DeviceOTKCount)
}
