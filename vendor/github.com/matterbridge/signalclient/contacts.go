//go:build signal

package signalclient

import (
	"context"
	"errors"
	"strings"
	"time"

	"go.mau.fi/mautrix-signal/pkg/signalmeow"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/types"

	"github.com/google/uuid"
)

const (
	profileFetchTimeout    = 3 * time.Second
	profileRefreshTTL      = 5 * time.Minute
	profileErrorCooldown   = 30 * time.Second
	storageSyncTimeout     = 15 * time.Second
	maxProfileFetchEntries = 4096
)

type profileFlight struct {
	done      chan struct{}
	user      *User
	completed bool // true when leader finished via server/store result or error (not caller ctx cancel)
}

// CacheUser inserts or merges a User into UsersCache and updates alias indexes.
func (c *Client) CacheUser(u *User) {
	if u == nil || u.ACI == "" {
		return
	}

	c.Users.mu.Lock()
	defer c.Users.mu.Unlock()

	if u.PNI != "" && u.PNI != u.ACI {
		if stub := c.Users.users[u.PNI]; stub != nil {
			stubCopy := *stub
			stubCopy.ACI = u.ACI
			stubCopy.PNI = u.PNI
			mergedFromStub := mergeUser(&stubCopy, u)
			u = &mergedFromStub

			c.cleanupPNIStubAliasesLocked(u.PNI, stub)
		}
	}

	existing, ok := c.Users.users[u.ACI]
	if ok && existing != nil {
		merged := mergeUser(existing, u)
		c.Users.users[u.ACI] = &merged
		c.indexUserAliasesLocked(&merged)

		return
	}

	cp := *u
	c.Users.users[u.ACI] = &cp
	c.indexUserAliasesLocked(&cp)
}

// promotePNIToACI migrates any cached PNI stub to its canonical ACI entry,
// merging metadata without leaving a duplicate PNI key that would shadow pniToACI.
func (c *Client) promotePNIToACI(pni, aci string) bool {
	if c == nil || c.Users == nil || pni == "" || aci == "" || pni == aci {
		return false
	}

	c.Users.mu.Lock()
	defer c.Users.mu.Unlock()

	stub := c.Users.users[pni]
	existing := c.Users.users[aci]

	if stub == nil && existing == nil {
		return false
	}

	if stub == nil && existing.PNI == pni && c.Users.pniToACI[pni] == aci {
		return false
	}

	var merged User
	if existing != nil {
		merged = *existing
	}

	if stub != nil {
		stubCopy := *stub
		stubCopy.ACI = aci
		stubCopy.PNI = pni
		merged = mergeUser(&stubCopy, &merged)

		c.cleanupPNIStubAliasesLocked(pni, stub)
	}

	merged.ACI = aci
	merged.PNI = pni
	c.Users.users[aci] = &merged
	c.indexUserAliasesLocked(&merged)

	return true
}

func (c *Client) cleanupPNIStubAliasesLocked(pni string, stub *User) {
	delete(c.Users.users, pni)
	delete(c.Users.profileCacheUntil, pni)

	if stub == nil {
		return
	}

	if stub.PhoneNumber != "" && c.Users.phoneToACI[stub.PhoneNumber] == pni {
		delete(c.Users.phoneToACI, stub.PhoneNumber)
	}

	if stub.Username != "" {
		key := strings.ToLower(stub.Username)
		if c.Users.usernameToID[key] == pni {
			delete(c.Users.usernameToID, key)
		}
	}
}

func mergeUser(existing, incoming *User) User {
	merged := *existing
	if incoming.PNI != "" {
		merged.PNI = incoming.PNI
	}

	if incoming.PhoneNumber != "" {
		merged.PhoneNumber = incoming.PhoneNumber
	}

	if incoming.Username != "" {
		merged.Username = incoming.Username
	}

	if incoming.ContactName != "" {
		merged.ContactName = incoming.ContactName
	}

	if incoming.ProfileName != "" {
		merged.ProfileName = incoming.ProfileName
	}

	if incoming.About != "" {
		merged.About = incoming.About
	}

	if incoming.AboutEmoji != "" {
		merged.AboutEmoji = incoming.AboutEmoji
	}

	if incoming.Me {
		merged.Me = true
	}

	return merged
}

func (c *Client) indexUserAliasesLocked(u *User) {
	if u.PNI != "" {
		c.Users.pniToACI[u.PNI] = u.ACI
	}

	if u.PhoneNumber != "" {
		c.Users.phoneToACI[u.PhoneNumber] = u.ACI
	}

	if u.Username != "" {
		c.Users.usernameToID[strings.ToLower(u.Username)] = u.ACI
	}
}

// GetUsers returns a snapshot of all cached Signal users.
func (c *Client) GetUsers() []*User {
	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	out := make([]*User, 0, len(c.Users.users))
	for _, u := range c.Users.users {
		cp := *u
		out = append(out, &cp)
	}

	return out
}

// GetUserCount returns the number of cached Signal users without copying.
func (c *Client) GetUserCount() int {
	if c == nil || c.Users == nil {
		return 0
	}

	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	return len(c.Users.users)
}

func (c *Client) resolveACILocked(id string) string {
	if _, ok := c.Users.users[id]; ok {
		return id
	}

	if aci, ok := c.Users.pniToACI[id]; ok {
		if _, found := c.Users.users[aci]; found {
			return aci
		}
	}

	if aci, ok := c.Users.phoneToACI[id]; ok {
		if _, found := c.Users.users[aci]; found {
			return aci
		}
	}

	if aci, ok := c.Users.usernameToID[strings.ToLower(id)]; ok {
		if _, found := c.Users.users[aci]; found {
			return aci
		}
	}

	return id
}

// GetUser looks up a cached user by ACI, PNI, phone number, or username.
func (c *Client) GetUser(id string) *User {
	if c == nil || c.Users == nil || id == "" {
		return nil
	}

	c.Users.mu.RLock()
	defer c.Users.mu.RUnlock()

	return cloneUser(c.Users.users[c.resolveACILocked(id)])
}

// SyncContacts performs a bounded storage/contact sync against Signal under
// Client's tracked worker lifecycle and loads refreshed recipients from the store.
func (c *Client) SyncContacts(ctx context.Context) {
	if !c.enterWorker() {
		return
	}
	defer c.wg.Done()

	c.RLock()
	sm := c.sm
	sessionCtx := c.Ctx
	storageSyncFn := c.storageSyncFunc
	c.RUnlock()

	if (sm == nil && storageSyncFn == nil) || c.closing.Load() {
		return
	}

	syncCtx, cancel := context.WithTimeout(ctx, storageSyncTimeout)
	defer cancel()

	if sessionCtx != nil && sessionCtx != ctx {
		stop := context.AfterFunc(sessionCtx, cancel) //nolint:contextcheck // Propagates session logout cancellation onto caller ctx.
		defer stop()
	}

	if syncCtx.Err() != nil {
		return
	}

	logCtx := c.withLogCtx(syncCtx)
	if storageSyncFn != nil {
		storageSyncFn(logCtx)
	} else {
		sm.StorageSync(logCtx)
	}

	if syncCtx.Err() != nil || c.closing.Load() {
		return
	}

	c.loadContactsFromStore(syncCtx, sm)
}

func (c *Client) loadContactsFromStore(ctx context.Context, sm *signalmeow.Client) {
	if sm == nil || sm.Store == nil || sm.Store.RecipientStore == nil {
		return
	}

	recipients, err := sm.Store.RecipientStore.LoadAllContacts(ctx)
	if err != nil {
		if c.debugEnabled() {
			c.logger.Debugf("LoadAllContacts failed: %v", c.redactErr(err))
		}

		return
	}

	me := c.Me()

	for _, r := range recipients {
		if u := recipientToUser(r, me); u != nil {
			c.CacheUser(u)
		}
	}
}

func recipientToUser(r *types.Recipient, me *User) *User {
	if r == nil || r.ACI == uuid.Nil {
		return nil
	}

	aci := r.ACI.String()
	u := &User{
		ACI:         aci,
		PhoneNumber: r.E164,
		Username:    r.Nickname,
		ContactName: r.ContactName,
		ProfileName: strings.TrimSpace(r.Profile.Name),
		About:       strings.TrimSpace(r.Profile.About),
		AboutEmoji:  strings.TrimSpace(r.Profile.AboutEmoji),
	}

	if r.PNI != uuid.Nil {
		u.PNI = r.PNI.String()
	}

	if me != nil && me.ACI == aci {
		u.Me = true
	}

	return u
}

// RefreshUserProfile fetches and decrypts the Signal profile (ProfileName,
// About, and AboutEmoji) for userID on demand, caching results for
// profileRefreshTTL (5m), bounding lookups to profileFetchTimeout (3s), and
// deduplicating concurrent lookups per ACI. Falls back to cached User on error.
func (c *Client) RefreshUserProfile(ctx context.Context, userID string) *User {
	if c == nil || c.Users == nil || userID == "" {
		return nil
	}

	cached := c.GetUser(userID)

	aci := userID
	if cached != nil && cached.ACI != "" {
		aci = cached.ACI
	}

	parsed, err := uuid.Parse(aci)
	if err != nil || parsed == uuid.Nil {
		return cached
	}

	aci = parsed.String()

	user, done, flight := c.acquireProfileFetch(ctx, aci)
	if done {
		return user
	}

	defer func() {
		c.Users.mu.Lock()
		delete(c.Users.profileInFlight, aci)
		c.Users.mu.Unlock()
		close(flight.done)
	}()

	return c.executeProfileFetch(ctx, parsed, aci, flight)
}

func (c *Client) acquireProfileFetch(ctx context.Context, aci string) (*User, bool, *profileFlight) {
	for {
		c.Users.mu.Lock()
		cachedCopy := cloneUser(c.Users.users[aci])

		if until := c.Users.profileCacheUntil[aci]; !until.IsZero() && time.Now().Before(until) {
			c.Users.mu.Unlock()

			return cachedCopy, true, nil
		}

		if flight, busy := c.Users.profileInFlight[aci]; busy {
			c.Users.mu.Unlock()

			select {
			case <-flight.done:
				if flight.completed {
					return cloneUser(flight.user), true, nil
				}

				continue
			case <-ctx.Done():
				return cachedCopy, true, nil
			}
		}

		if ctx.Err() != nil {
			c.Users.mu.Unlock()

			return cachedCopy, true, nil
		}

		if c.Users.profileInFlight == nil {
			c.Users.profileInFlight = make(map[string]*profileFlight)
		}

		flight := &profileFlight{done: make(chan struct{})}
		c.Users.profileInFlight[aci] = flight
		c.Users.mu.Unlock()

		return nil, false, flight
	}
}

func cloneUser(u *User) *User {
	if u == nil {
		return nil
	}

	cp := *u

	return &cp
}

func (c *Client) canFetchProfileLocked() bool {
	if c.fetchProfileFunc != nil {
		return true
	}

	if !c.connected.Load() || c.sessionExpired.Load() || c.closing.Load() {
		return false
	}

	return c.sm != nil && c.sm.UnauthedWS != nil && c.sm.UnauthedWS.IsConnected()
}

func (c *Client) finishProfileFlight(flight *profileFlight, user *User) *User {
	flight.user = user
	flight.completed = true

	return user
}

func (c *Client) fetchProfileOnce(
	ctx, sessionCtx context.Context,
	sm *signalmeow.Client,
	fetchFn func(context.Context, uuid.UUID, time.Duration) (*types.Profile, error),
	parsed uuid.UUID,
) (*types.Profile, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, profileFetchTimeout)
	defer cancel()

	if sessionCtx != nil {
		stop := context.AfterFunc(sessionCtx, cancel)
		defer stop()
	}

	start := time.Now()

	var (
		profile *types.Profile
		err     error
	)

	if fetchFn != nil {
		profile, err = fetchFn(fetchCtx, parsed, profileRefreshTTL)
	} else {
		profile, err = sm.RetrieveProfileByID(c.withLogCtx(fetchCtx), parsed, profileRefreshTTL)
	}

	c.logAPICall("RetrieveProfile", start, err)

	return profile, err
}

func (c *Client) executeProfileFetch(ctx context.Context, parsed uuid.UUID, aci string, flight *profileFlight) *User {
	if !c.enterWorker() {
		return c.finishProfileFlight(flight, nil)
	}
	defer c.wg.Done()

	c.RLock()
	sm := c.sm
	sessionCtx := c.Ctx
	fetchFn := c.fetchProfileFunc
	canFetch := c.canFetchProfileLocked()
	c.RUnlock()

	if !canFetch {
		return c.finishProfileFlight(flight, c.GetUser(aci))
	}

	profile, err := c.fetchProfileOnce(ctx, sessionCtx, sm, fetchFn, parsed)
	if ctx.Err() != nil {
		return c.GetUser(aci)
	}

	if err == nil && profile != nil {
		recipient := c.persistFetchedProfile(ctx, sessionCtx, sm, parsed, profile)

		return c.finishProfileFlight(flight, c.applyFetchedProfile(aci, profile, recipient))
	}

	if isNegativeCacheableProfileError(err) {
		c.stampProfileCacheUntil(aci, time.Now().Add(profileRefreshTTL))
	} else if !c.closing.Load() && (sessionCtx == nil || sessionCtx.Err() == nil) {
		c.stampProfileCacheUntil(aci, time.Now().Add(profileErrorCooldown))
	}

	return c.finishProfileFlight(flight, c.GetUser(aci))
}

func isNegativeCacheableProfileError(err error) bool {
	if err == nil {
		return false
	}

	return errors.Is(err, signalmeow.ErrProfileNotFound) ||
		errors.Is(err, signalmeow.ErrProfileUnauthorized) ||
		errors.Is(err, signalmeow.ErrCachedError) ||
		strings.Contains(err.Error(), "profile key not found")
}

func (c *Client) persistFetchedProfile(ctx, sessionCtx context.Context, sm *signalmeow.Client, aci uuid.UUID, profile *types.Profile) *types.Recipient {
	if sm == nil || sm.Store == nil || sm.Store.RecipientStore == nil || c.closing.Load() || ctx.Err() != nil {
		return nil
	}

	persistCtx, cancel := context.WithTimeout(ctx, profileFetchTimeout)
	defer cancel()

	if sessionCtx != nil {
		stop := context.AfterFunc(sessionCtx, cancel)
		defer stop()
	}

	recipient, err := sm.Store.RecipientStore.LoadAndUpdateRecipient(c.withLogCtx(persistCtx), aci, uuid.Nil, func(recipient *types.Recipient) (bool, error) {
		changed := !recipient.Profile.Equals(profile) || recipient.Profile.FetchedAt.IsZero()
		recipient.Profile = *profile

		return changed, nil
	})
	if err != nil {
		return nil
	}

	return recipient
}

func (c *Client) applyFetchedProfile(aci string, profile *types.Profile, recipient *types.Recipient) *User {
	if c.closing.Load() {
		return nil
	}

	now := time.Now()
	me := c.Me()

	c.Users.mu.Lock()
	defer c.Users.mu.Unlock()

	if c.closing.Load() {
		return nil
	}

	var u User
	if existing := c.Users.users[aci]; existing != nil {
		u = *existing
	} else {
		u.ACI = aci
	}

	if me != nil && me.ACI == aci {
		u.Me = true
	}

	if hydrated := recipientToUser(recipient, me); hydrated != nil {
		u = mergeUser(&u, hydrated)
	}

	if name := strings.TrimSpace(profile.Name); name != "" {
		u.ProfileName = name
	}

	// Authoritatively update About/AboutEmoji so clearing a Signal About text is reflected.
	u.About = strings.TrimSpace(profile.About)
	u.AboutEmoji = strings.TrimSpace(profile.AboutEmoji)

	cp := u
	c.Users.users[aci] = &cp
	c.indexUserAliasesLocked(&cp)
	c.stampProfileCacheUntilLocked(aci, now, now.Add(profileRefreshTTL))

	out := cp

	return &out
}

func (c *Client) stampProfileCacheUntil(aci string, until time.Time) {
	if c.closing.Load() {
		return
	}

	now := time.Now()

	c.Users.mu.Lock()
	if !c.closing.Load() {
		c.stampProfileCacheUntilLocked(aci, now, until)
	}
	c.Users.mu.Unlock()
}

func (c *Client) stampProfileCacheUntilLocked(aci string, now, until time.Time) {
	if c.Users.profileCacheUntil == nil {
		c.Users.profileCacheUntil = make(map[string]time.Time)
	}

	if _, exists := c.Users.profileCacheUntil[aci]; !exists && len(c.Users.profileCacheUntil) >= maxProfileFetchEntries {
		for id, exp := range c.Users.profileCacheUntil {
			if !now.Before(exp) {
				delete(c.Users.profileCacheUntil, id)
			}
		}

		if len(c.Users.profileCacheUntil) >= maxProfileFetchEntries {
			return
		}
	}

	c.Users.profileCacheUntil[aci] = until
}

// UserVerified reports whether the Signal identity key for aci is marked
// TRUSTED_VERIFIED in the local signalmeow identity store (or is our own ACI).
func (c *Client) UserVerified(ctx context.Context, aci string) bool {
	if c == nil || aci == "" {
		return false
	}

	if c.Users != nil {
		c.Users.mu.RLock()
		aci = c.resolveACILocked(aci)
		c.Users.mu.RUnlock()
	}

	c.RLock()
	rawDB := c.rawDB
	me := c.User
	c.RUnlock()

	if me == nil || me.ACI == "" {
		return false
	}

	if aci == me.ACI {
		return true
	}

	if rawDB == nil {
		return false
	}

	var trustLevel string

	err := rawDB.QueryRowContext(
		ctx,
		`SELECT trust_level FROM signalmeow_identity_keys WHERE account_id=? AND their_service_id=?`,
		me.ACI,
		aci,
	).Scan(&trustLevel)
	if err != nil {
		return false
	}

	return trustLevel == "TRUSTED_VERIFIED"
}
