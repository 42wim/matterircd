package whatsappclient

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const (
	whoisFetchTimeout          = 3 * time.Second
	whoisCacheTTL              = 5 * time.Minute
	whoisErrorCooldown         = 30 * time.Second
	defaultPresenceWaitTimeout = 750 * time.Millisecond
	maxWhoisCacheEntries       = 4096
)

type avatarFlight struct {
	done      chan struct{}
	url       string
	completed bool
}

type userInfoFlight struct {
	done      chan struct{}
	user      *User
	completed bool
}

type presenceSubFlight struct {
	done      chan struct{}
	presence  *Presence
	completed bool
}

// IsBotJID reports whether rawJID identifies an official WhatsApp/Meta AI bot.
func IsBotJID(rawJID string) bool {
	if rawJID == "" {
		return false
	}

	jid, err := types.ParseJID(rawJID)

	return err == nil && jid.IsBot()
}

// IsBot reports whether the user JID identifies an official WhatsApp/Meta AI bot.
func (u *User) IsBot() bool {
	if u == nil {
		return false
	}

	return IsBotJID(u.JID)
}

func clonePresence(p *Presence) *Presence {
	if p == nil {
		return nil
	}

	cp := *p

	return &cp
}

func isUserJID(jid types.JID) bool {
	return !jid.IsEmpty() && (jid.Server == types.DefaultUserServer || jid.Server == types.HiddenUserServer)
}

func (c *Client) resolveUserJID(userID string) (types.JID, string, bool) {
	c.Users.mu.RLock()
	target := c.Users.resolveJIDLocked(userID)
	c.Users.mu.RUnlock()

	jid, err := types.ParseJID(target)
	if err != nil {
		return types.EmptyJID, "", false
	}

	nonAD := jid.ToNonAD()
	if !isUserJID(nonAD) {
		return types.EmptyJID, "", false
	}

	return nonAD, nonAD.String(), true
}

func (c *Client) sessionClosed(sessionDone <-chan struct{}) bool {
	if c.closing.Load() {
		return true
	}

	if sessionDone == nil {
		return false
	}

	select {
	case <-sessionDone:
		return true
	default:
		return false
	}
}

func (c *Client) canFetchWhatsAppLocked(hasHook bool) bool {
	if hasHook {
		return true
	}

	if !c.connected.Load() || c.closing.Load() {
		return false
	}

	return c.wa != nil && c.wa.IsConnected()
}

func (c *Client) withBoundedSessionCtx(ctx, sessionCtx context.Context) (context.Context, <-chan struct{}, context.CancelFunc) {
	fetchCtx, cancel := context.WithTimeout(ctx, whoisFetchTimeout)
	if sessionCtx == nil {
		return fetchCtx, nil, cancel
	}

	stop := context.AfterFunc(sessionCtx, cancel)

	return fetchCtx, sessionCtx.Done(), func() {
		stop()
		cancel()
	}
}

func stampCacheUntilLocked(m map[string]time.Time, key string, now, until time.Time, onEvict func(string)) bool {
	if _, exists := m[key]; !exists && len(m) >= maxWhoisCacheEntries {
		for id, exp := range m {
			if !now.Before(exp) {
				delete(m, id)

				if onEvict != nil {
					onEvict(id)
				}
			}
		}

		if len(m) >= maxWhoisCacheEntries {
			return false
		}
	}

	m[key] = until

	return true
}

// GetUserGroupIDs returns the IDs of cached groups containing userID (canonical JID,
// LID, or phone number) without cloning Group structs or member slices.
func (c *Client) GetUserGroupIDs(userID string) []string {
	if c == nil || c.Users == nil || userID == "" {
		return nil
	}

	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	target := c.Users.resolveJIDLocked(userID)

	var out []string

	for id, g := range c.Users.groups {
		if g != nil && slices.Contains(g.Members, target) {
			out = append(out, id)
		}
	}

	return out
}

// GetUserAvatarURL fetches the profile picture URL for userID (JID, LID, or phone number),
// bounding lookups to 3s, deduplicating concurrent requests per JID, and caching
// positive and negative results for 5m (invalidated on *events.Picture).
func (c *Client) GetUserAvatarURL(ctx context.Context, userID string) string {
	if c == nil || c.Users == nil || userID == "" {
		return ""
	}

	nonAD, key, ok := c.resolveUserJID(userID)
	if !ok {
		return ""
	}

	url, done, flight := c.acquireAvatarFetch(ctx, key)
	if done {
		return url
	}

	defer func() {
		c.Users.mu.Lock()
		delete(c.Users.avatarInFlight, key)
		c.Users.mu.Unlock()
		close(flight.done)
	}()

	return c.executeAvatarFetch(ctx, nonAD, key, flight)
}

func (c *Client) acquireAvatarFetch(ctx context.Context, key string) (string, bool, *avatarFlight) {
	for {
		c.Users.mu.Lock()
		cached := c.Users.avatarURL[key]

		if until := c.Users.avatarCacheUntil[key]; !until.IsZero() && time.Now().Before(until) {
			c.Users.mu.Unlock()

			return cached, true, nil
		}

		if flight, busy := c.Users.avatarInFlight[key]; busy {
			c.Users.mu.Unlock()

			select {
			case <-flight.done:
				if flight.completed {
					return flight.url, true, nil
				}

				continue
			case <-ctx.Done():
				return cached, true, nil
			}
		}

		if ctx.Err() != nil {
			c.Users.mu.Unlock()

			return cached, true, nil
		}

		if c.Users.avatarInFlight == nil {
			c.Users.avatarInFlight = make(map[string]*avatarFlight)
		}

		flight := &avatarFlight{done: make(chan struct{})}
		c.Users.avatarInFlight[key] = flight
		c.Users.mu.Unlock()

		return "", false, flight
	}
}

func (c *Client) finishAvatarFlight(flight *avatarFlight, url string) string {
	flight.url = url
	flight.completed = true

	return url
}

func (c *Client) cachedAvatarURL(key string) string {
	c.Users.mu.RLock()
	url := c.Users.avatarURL[c.Users.resolveJIDLocked(key)]
	c.Users.mu.RUnlock()

	return url
}

func (c *Client) executeAvatarFetch(ctx context.Context, nonAD types.JID, key string, flight *avatarFlight) string {
	c.RLock()
	wa := c.wa
	sessionCtx := c.Ctx
	fetchFn := c.fetchAvatarFunc
	canFetch := c.canFetchWhatsAppLocked(fetchFn != nil)
	c.RUnlock()

	if !canFetch {
		return c.finishAvatarFlight(flight, c.cachedAvatarURL(key))
	}

	fetchCtx, sessionDone, cancel := c.withBoundedSessionCtx(ctx, sessionCtx)
	defer cancel()

	start := time.Now()

	var (
		info *types.ProfilePictureInfo
		err  error
	)

	if fetchFn != nil {
		info, err = fetchFn(fetchCtx, nonAD)
	} else {
		info, err = wa.GetProfilePictureInfo(fetchCtx, nonAD, nil)
	}

	c.logAPICall("GetProfilePictureInfo", 0, start, err)

	if ctx.Err() != nil {
		return c.cachedAvatarURL(key)
	}

	if c.sessionClosed(sessionDone) {
		return c.finishAvatarFlight(flight, c.cachedAvatarURL(key))
	}

	if err == nil {
		url := ""
		if info != nil {
			url = info.URL
		}

		c.storeAvatarResult(sessionDone, key, url, whoisCacheTTL, true)

		return c.finishAvatarFlight(flight, url)
	}

	if errors.Is(err, whatsmeow.ErrProfilePictureNotSet) || errors.Is(err, whatsmeow.ErrProfilePictureUnauthorized) {
		c.storeAvatarResult(sessionDone, key, "", whoisCacheTTL, true)

		return c.finishAvatarFlight(flight, "")
	}

	c.storeAvatarResult(sessionDone, key, "", whoisErrorCooldown, false)

	return c.finishAvatarFlight(flight, c.cachedAvatarURL(key))
}

func (c *Client) storeAvatarResult(sessionDone <-chan struct{}, key, url string, ttl time.Duration, replaceURL bool) {
	now := time.Now()

	c.Users.mu.Lock()
	defer c.Users.mu.Unlock()

	if c.sessionClosed(sessionDone) {
		return
	}

	key = c.Users.resolveJIDLocked(key)

	if c.Users.avatarCacheUntil == nil {
		c.Users.avatarCacheUntil = make(map[string]time.Time)
	}

	if !stampCacheUntilLocked(c.Users.avatarCacheUntil, key, now, now.Add(ttl), func(id string) {
		delete(c.Users.avatarURL, id)
	}) {
		return
	}

	if !replaceURL {
		return
	}

	if c.Users.avatarURL == nil {
		c.Users.avatarURL = make(map[string]string)
	}

	if url == "" {
		delete(c.Users.avatarURL, key)

		return
	}

	c.Users.avatarURL[key] = url
}

// RefreshUserInfo fetches WhatsApp user metadata (About status, verified business
// name, and LID mapping) via GetUserInfo on demand, caching results for 5m,
// bounding lookups to 3s, and deduplicating concurrent requests per JID.
func (c *Client) RefreshUserInfo(ctx context.Context, userID string) *User {
	if c == nil || c.Users == nil || userID == "" {
		return nil
	}

	nonAD, key, ok := c.resolveUserJID(userID)
	if !ok {
		return c.Users.Get(userID)
	}

	user, done, flight := c.acquireUserInfoFetch(ctx, key)
	if done {
		return user
	}

	defer func() {
		c.Users.mu.Lock()
		delete(c.Users.infoInFlight, key)
		c.Users.mu.Unlock()
		close(flight.done)
	}()

	return c.executeUserInfoFetch(ctx, nonAD, key, flight)
}

func (c *Client) acquireUserInfoFetch(ctx context.Context, key string) (*User, bool, *userInfoFlight) {
	for {
		c.Users.mu.Lock()
		cached := cloneUser(c.Users.users[key])

		if until := c.Users.infoCacheUntil[key]; !until.IsZero() && time.Now().Before(until) {
			c.Users.mu.Unlock()

			return cached, true, nil
		}

		if flight, busy := c.Users.infoInFlight[key]; busy {
			c.Users.mu.Unlock()

			select {
			case <-flight.done:
				if flight.completed {
					return cloneUser(flight.user), true, nil
				}

				continue
			case <-ctx.Done():
				return cached, true, nil
			}
		}

		if ctx.Err() != nil {
			c.Users.mu.Unlock()

			return cached, true, nil
		}

		if c.Users.infoInFlight == nil {
			c.Users.infoInFlight = make(map[string]*userInfoFlight)
		}

		flight := &userInfoFlight{done: make(chan struct{})}
		c.Users.infoInFlight[key] = flight
		c.Users.mu.Unlock()

		return nil, false, flight
	}
}

func (c *Client) finishUserInfoFlight(flight *userInfoFlight, u *User) *User {
	flight.user = u
	flight.completed = true

	return cloneUser(u)
}

func (c *Client) executeUserInfoFetch(ctx context.Context, nonAD types.JID, key string, flight *userInfoFlight) *User {
	c.RLock()
	wa := c.wa
	sessionCtx := c.Ctx
	fetchFn := c.fetchUserInfoFunc
	canFetch := c.canFetchWhatsAppLocked(fetchFn != nil)
	c.RUnlock()

	if !canFetch {
		return c.finishUserInfoFlight(flight, c.Users.Get(key))
	}

	fetchCtx, sessionDone, cancel := c.withBoundedSessionCtx(ctx, sessionCtx)
	defer cancel()

	start := time.Now()

	var (
		resp map[types.JID]types.UserInfo
		err  error
	)

	if fetchFn != nil {
		resp, err = fetchFn(fetchCtx, []types.JID{nonAD})
	} else {
		resp, err = wa.GetUserInfo(fetchCtx, []types.JID{nonAD})
	}

	c.logAPICall("GetUserInfo", 0, start, err)

	if ctx.Err() != nil {
		return c.Users.Get(key)
	}

	if c.sessionClosed(sessionDone) {
		return c.finishUserInfoFlight(flight, c.Users.Get(key))
	}

	if err == nil {
		info, found := lookupFetchedUserInfo(resp, nonAD)
		if found {
			return c.finishUserInfoFlight(flight, c.applyFetchedUserInfo(sessionDone, nonAD, key, info))
		}

		c.stampInfoCacheUntil(sessionDone, key, whoisCacheTTL)

		return c.finishUserInfoFlight(flight, c.Users.Get(key))
	}

	c.stampInfoCacheUntil(sessionDone, key, whoisErrorCooldown)

	return c.finishUserInfoFlight(flight, c.Users.Get(key))
}

func lookupFetchedUserInfo(resp map[types.JID]types.UserInfo, nonAD types.JID) (types.UserInfo, bool) {
	if len(resp) == 0 {
		return types.UserInfo{}, false
	}

	if info, ok := resp[nonAD]; ok {
		return info, true
	}

	if len(resp) == 1 {
		for _, info := range resp {
			return info, true
		}
	}

	return types.UserInfo{}, false
}

func (c *Client) stampInfoCacheUntil(sessionDone <-chan struct{}, key string, ttl time.Duration) {
	now := time.Now()

	c.Users.mu.Lock()
	defer c.Users.mu.Unlock()

	if c.sessionClosed(sessionDone) {
		return
	}

	key = c.Users.resolveJIDLocked(key)

	if c.Users.infoCacheUntil == nil {
		c.Users.infoCacheUntil = make(map[string]time.Time)
	}

	stampCacheUntilLocked(c.Users.infoCacheUntil, key, now, now.Add(ttl), nil)
}

func (c *Client) consolidateUserLIDLocked(u *User) {
	if u.LID == "" || u.JID == u.LID {
		return
	}

	if oldLID, hasOld := c.Users.users[u.LID]; hasOld {
		*u = *mergeUser(oldLID, u)
		delete(c.Users.users, u.LID)
	}
}

func (c *Client) storeUserInfoLocked(key string, u User, now time.Time) *User {
	cp := u
	c.Users.users[key] = &cp

	if cp.LID != "" && cp.LID != cp.JID {
		c.Users.lidToJID[cp.LID] = cp.JID
	}

	if cp.PhoneNumber != "" {
		c.Users.phoneToJID[normalizeDigits(cp.PhoneNumber)] = cp.JID
	}

	if c.Users.infoCacheUntil == nil {
		c.Users.infoCacheUntil = make(map[string]time.Time)
	}

	stampCacheUntilLocked(c.Users.infoCacheUntil, key, now, now.Add(whoisCacheTTL), nil)

	out := cp

	return &out
}

func (c *Client) applyFetchedUserInfo(sessionDone <-chan struct{}, nonAD types.JID, key string, info types.UserInfo) *User {
	now := time.Now()
	me := c.Me()

	c.Users.mu.Lock()
	defer c.Users.mu.Unlock()

	if c.sessionClosed(sessionDone) {
		return nil
	}

	// Re-resolve key under Users.mu in case a concurrent message/contact sync
	// consolidated a LID-only entry to its phone JID while GetUserInfo was in flight.
	key = c.Users.resolveJIDLocked(key)

	var u User
	if existing := c.Users.users[key]; existing != nil {
		u = *existing
	} else {
		u.JID = key
	}

	if u.PhoneNumber == "" {
		u.PhoneNumber = phoneFromJID(nonAD)
	}

	if !info.LID.IsEmpty() {
		u.LID = info.LID.ToNonAD().String()
	}

	if info.VerifiedName != nil && info.VerifiedName.Details != nil {
		if bname := strings.TrimSpace(info.VerifiedName.Details.GetVerifiedName()); bname != "" {
			u.BusinessName = bname
		}
	}

	if me != nil && me.JID == key {
		u.Me = true
	}

	c.consolidateUserLIDLocked(&u)

	// Authoritatively replace About so clearing a WhatsApp About status is reflected.
	u.About = strings.TrimSpace(info.Status)

	return c.storeUserInfoLocked(key, u, now)
}

// StatusVerifiedAt returns the Unix timestamp (seconds) when userID's live presence
// was last observed from WhatsApp, or 0 if not verified.
func (c *Client) StatusVerifiedAt(userID string) int64 {
	if c == nil || c.Users == nil || userID == "" {
		return 0
	}

	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	key := c.Users.resolveJIDLocked(userID)
	if p := c.Users.presences[key]; p != nil {
		return p.VerifiedAt
	}

	return 0
}

// GetPresenceFresh subscribes to live WhatsApp presence updates for userID when
// SetEnablePresence(true) is active and returns the observed Presence, or nil
// when presence is disabled or the peer hides their online/last-seen status.
func (c *Client) GetPresenceFresh(ctx context.Context, userID string) *Presence {
	if c == nil || c.Users == nil || userID == "" || !c.enablePresence.Load() {
		return nil
	}

	nonAD, key, ok := c.resolveUserJID(userID)
	if !ok {
		return nil
	}

	if me := c.Me(); me != nil && key == me.JID {
		return &Presence{
			Status:     StatusOnline,
			VerifiedAt: time.Now().Unix(),
		}
	}

	p, done, flight := c.acquirePresenceSubscribe(ctx, key)
	if done {
		return p
	}

	defer func() {
		c.Users.mu.Lock()
		delete(c.Users.presenceSubInFlight, key)
		c.Users.mu.Unlock()
		close(flight.done)
	}()

	return c.executePresenceSubscribe(ctx, nonAD, key, flight)
}

func (c *Client) acquirePresenceSubscribe(ctx context.Context, key string) (*Presence, bool, *presenceSubFlight) {
	for {
		c.Users.mu.Lock()
		curGen := c.presenceGen.Load()
		cached := clonePresence(c.Users.presences[key])

		if until := c.Users.presenceSubUntil[key]; !until.IsZero() && time.Now().Before(until) && c.Users.presenceSubGen[key] == curGen {
			c.Users.mu.Unlock()

			return cached, true, nil
		}

		if flight, busy := c.Users.presenceSubInFlight[key]; busy {
			c.Users.mu.Unlock()

			select {
			case <-flight.done:
				if flight.completed {
					return clonePresence(flight.presence), true, nil
				}

				continue
			case <-ctx.Done():
				return cached, true, nil
			}
		}

		if ctx.Err() != nil {
			c.Users.mu.Unlock()

			return cached, true, nil
		}

		if c.Users.presenceSubInFlight == nil {
			c.Users.presenceSubInFlight = make(map[string]*presenceSubFlight)
		}

		flight := &presenceSubFlight{done: make(chan struct{})}
		c.Users.presenceSubInFlight[key] = flight
		c.Users.mu.Unlock()

		return nil, false, flight
	}
}

func (c *Client) finishPresenceFlight(flight *presenceSubFlight, p *Presence) *Presence {
	flight.presence = p
	flight.completed = true

	return clonePresence(p)
}

func (c *Client) cachedPresence(key string) *Presence {
	c.Users.mu.RLock()
	p := clonePresence(c.Users.presences[c.Users.resolveJIDLocked(key)])
	c.Users.mu.RUnlock()

	return p
}

func (c *Client) addPresenceWaiter(key string) chan *Presence {
	ch := make(chan *Presence, 1)

	c.Users.mu.Lock()
	if c.Users.presenceWaiters == nil {
		c.Users.presenceWaiters = make(map[string][]chan *Presence)
	}

	c.Users.presenceWaiters[key] = append(c.Users.presenceWaiters[key], ch)
	c.Users.mu.Unlock()

	return ch
}

func (c *Client) removePresenceWaiter(key string, target chan *Presence) {
	c.Users.mu.Lock()
	defer c.Users.mu.Unlock()

	waiters := c.Users.presenceWaiters[key]
	for i, ch := range waiters {
		if ch == target {
			waiters = slices.Delete(waiters, i, i+1)
			break
		}
	}

	if len(waiters) == 0 {
		delete(c.Users.presenceWaiters, key)
	} else {
		c.Users.presenceWaiters[key] = waiters
	}
}

func (c *Client) stampPresenceSub(key string, gen uint64, ttl time.Duration) {
	now := time.Now()

	c.Users.mu.Lock()
	defer c.Users.mu.Unlock()

	if c.closing.Load() || !c.enablePresence.Load() || c.presenceGen.Load() != gen {
		return
	}

	key = c.Users.resolveJIDLocked(key)

	if c.Users.presenceSubUntil == nil {
		c.Users.presenceSubUntil = make(map[string]time.Time)
	}

	if !stampCacheUntilLocked(c.Users.presenceSubUntil, key, now, now.Add(ttl), func(id string) {
		delete(c.Users.presenceSubGen, id)
	}) {
		return
	}

	if c.Users.presenceSubGen == nil {
		c.Users.presenceSubGen = make(map[string]uint64)
	}

	c.Users.presenceSubGen[key] = gen
}

func (c *Client) executePresenceSubscribe(ctx context.Context, nonAD types.JID, key string, flight *presenceSubFlight) *Presence {
	c.RLock()
	wa := c.wa
	sessionCtx := c.Ctx
	subFn := c.subscribePresenceFunc
	waitTimeout := c.presenceWaitTimeout
	canFetch := c.enablePresence.Load() && c.canFetchWhatsAppLocked(subFn != nil)
	curGen := c.presenceGen.Load()
	c.RUnlock()

	if !canFetch {
		return c.finishPresenceFlight(flight, c.cachedPresence(key))
	}

	if waitTimeout <= 0 {
		waitTimeout = defaultPresenceWaitTimeout
	}

	waitCh := c.addPresenceWaiter(key)
	defer c.removePresenceWaiter(key, waitCh)

	subCtx, sessionDone, cancel := c.withBoundedSessionCtx(ctx, sessionCtx)
	defer cancel()

	start := time.Now()

	var err error
	if subFn != nil {
		err = subFn(subCtx, nonAD)
	} else {
		err = wa.SubscribePresence(subCtx, nonAD)
	}

	c.logAPICall("SubscribePresence", 0, start, err)

	if ctx.Err() != nil {
		return c.cachedPresence(key)
	}

	if err != nil {
		if !c.sessionClosed(sessionDone) {
			c.stampPresenceSub(key, curGen, whoisErrorCooldown)
		}

		return c.finishPresenceFlight(flight, c.cachedPresence(key))
	}

	return c.waitForPresence(ctx, subCtx, key, curGen, waitCh, waitTimeout, flight)
}

func (c *Client) waitForPresence(
	ctx, subCtx context.Context,
	key string,
	curGen uint64,
	waitCh <-chan *Presence,
	waitTimeout time.Duration,
	flight *presenceSubFlight,
) *Presence {
	timer := time.NewTimer(waitTimeout)
	defer timer.Stop()

	select {
	case p := <-waitCh:
		if !c.enablePresence.Load() || c.presenceGen.Load() != curGen {
			return c.finishPresenceFlight(flight, nil)
		}

		c.stampPresenceSub(key, curGen, whoisCacheTTL)

		return c.finishPresenceFlight(flight, p)
	case <-timer.C:
		c.stampPresenceSub(key, curGen, whoisCacheTTL)

		return c.finishPresenceFlight(flight, c.cachedPresence(key))
	case <-subCtx.Done():
		if ctx.Err() != nil {
			return c.cachedPresence(key)
		}

		c.stampPresenceSub(key, curGen, whoisCacheTTL)

		return c.finishPresenceFlight(flight, c.cachedPresence(key))
	}
}

func (c *Client) storePresenceLocked(key string, p *Presence) {
	if c.Users.presences == nil {
		c.Users.presences = make(map[string]*Presence)
	}

	if _, exists := c.Users.presences[key]; !exists && len(c.Users.presences) >= maxWhoisCacheEntries {
		cutoff := p.VerifiedAt - int64(whoisCacheTTL/time.Second)

		for id, entry := range c.Users.presences {
			if entry == nil || entry.VerifiedAt < cutoff {
				delete(c.Users.presences, id)
			}
		}
	}

	if _, exists := c.Users.presences[key]; exists || len(c.Users.presences) < maxWhoisCacheEntries {
		c.Users.presences[key] = clonePresence(p)
	}
}

func (c *Client) handlePresenceEvent(evt *events.Presence) {
	if evt == nil || !c.enablePresence.Load() || evt.From.IsEmpty() || isIgnoredJID(evt.From) || evt.From.Server == types.GroupServer {
		return
	}

	curGen := c.presenceGen.Load()

	canon, _ := c.resolveCanonicalJID(c.eventCtx(), evt.From, types.EmptyJID)
	if !isUserJID(canon) {
		return
	}

	status := StatusOnline

	var lastSeen int64

	if evt.Unavailable {
		status = StatusOffline

		if !evt.LastSeen.IsZero() {
			lastSeen = evt.LastSeen.Unix()
		}
	}

	p := &Presence{
		Status:     status,
		LastSeen:   lastSeen,
		VerifiedAt: time.Now().Unix(),
	}

	rawKey := evt.From.ToNonAD().String()

	c.Users.mu.Lock()
	defer c.Users.mu.Unlock()

	if c.closing.Load() || !c.enablePresence.Load() || c.presenceGen.Load() != curGen {
		return
	}

	key := c.Users.resolveJIDLocked(canon.String())
	c.storePresenceLocked(key, p)
	c.notifyPresenceWaitersLocked(key, p)

	if rawKey != "" && rawKey != key {
		c.notifyPresenceWaitersLocked(rawKey, p)
	}
}

func (c *Client) notifyPresenceWaitersLocked(key string, p *Presence) {
	waiters := c.Users.presenceWaiters[key]
	if len(waiters) == 0 {
		return
	}

	for _, ch := range waiters {
		select {
		case ch <- clonePresence(p):
		default:
		}
	}

	delete(c.Users.presenceWaiters, key)
}

func (c *Client) invalidateAvatarLocked(key string, remove bool) {
	delete(c.Users.avatarCacheUntil, key)

	if remove {
		delete(c.Users.avatarURL, key)
	}
}

func (c *Client) handlePictureEvent(evt *events.Picture) {
	if evt == nil || evt.JID.IsEmpty() || isIgnoredJID(evt.JID) || evt.JID.Server == types.GroupServer {
		return
	}

	canon, _ := c.resolveCanonicalJID(c.eventCtx(), evt.JID, types.EmptyJID)
	rawKey := evt.JID.ToNonAD().String()

	c.Users.mu.Lock()
	defer c.Users.mu.Unlock()

	if c.closing.Load() {
		return
	}

	key := c.Users.resolveJIDLocked(canon.String())
	c.invalidateAvatarLocked(key, evt.Remove)

	if rawKey != "" && rawKey != key {
		c.invalidateAvatarLocked(rawKey, evt.Remove)
	}
}

func (c *Client) handleUserAboutEvent(evt *events.UserAbout) {
	if evt == nil || evt.JID.IsEmpty() || isIgnoredJID(evt.JID) || evt.JID.Server == types.GroupServer {
		return
	}

	canon, lidStr := c.resolveCanonicalJID(c.eventCtx(), evt.JID, types.EmptyJID)
	if !isUserJID(canon) {
		return
	}

	now := time.Now()
	me := c.Me()

	c.Users.mu.Lock()
	defer c.Users.mu.Unlock()

	if c.closing.Load() {
		return
	}

	key := c.Users.resolveJIDLocked(canon.String())

	var u User
	if existing := c.Users.users[key]; existing != nil {
		u = *existing
	} else {
		u.JID = key
		u.PhoneNumber = phoneFromJID(canon)
	}

	if lidStr != "" && u.LID == "" {
		u.LID = lidStr
	}

	if me != nil && me.JID == key {
		u.Me = true
	}

	c.consolidateUserLIDLocked(&u)

	u.About = strings.TrimSpace(evt.Status)

	_ = c.storeUserInfoLocked(key, u, now)
}

func (c *Client) resetPresenceState() {
	if c == nil || c.Users == nil {
		return
	}

	c.Users.mu.Lock()
	c.presenceGen.Add(1)
	clear(c.Users.presences)
	clear(c.Users.presenceSubUntil)
	clear(c.Users.presenceSubGen)

	for key, waiters := range c.Users.presenceWaiters {
		for _, ch := range waiters {
			select {
			case ch <- nil:
			default:
			}
		}

		delete(c.Users.presenceWaiters, key)
	}

	c.Users.mu.Unlock()
}
