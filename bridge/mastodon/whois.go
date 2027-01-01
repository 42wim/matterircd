package mastodon

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/hashicorp/golang-lru/v2/simplelru"
	"github.com/mattn/go-mastodon"
	"github.com/sirupsen/logrus"
)

const (
	whoisFetchTimeout      = 3 * time.Second
	whoisCacheTTL          = 5 * time.Minute
	whoisErrorCooldown     = 30 * time.Second
	maxAccountCacheEntries = 4096
	maxMastodonBioRunes    = 300
)

type accountFlight struct {
	done      chan struct{}
	account   *mastodon.Account
	completed bool
}

func cloneAccount(acct *mastodon.Account) *mastodon.Account {
	if acct == nil {
		return nil
	}

	cp := *acct

	return &cp
}

func formatMastodonBio(note string) string {
	collapsed := strings.Join(strings.Fields(stripHTMLTags(note)), " ")
	if collapsed == "" {
		return ""
	}

	runes := []rune(collapsed)
	if len(runes) > maxMastodonBioRunes {
		collapsed = strings.TrimSpace(string(runes[:maxMastodonBioRunes])) + "..."
	}

	return "bio: " + collapsed
}

func (m *Mastodon) resolvedServerHost() string {
	m.RLock()
	host := m.serverHost
	mc := m.mc
	m.RUnlock()

	if host != "" {
		return host
	}

	if mc != nil && mc.Config != nil {
		u, err := url.Parse(mc.Config.Server)
		if err == nil && u.Hostname() != "" {
			return u.Hostname()
		}
	}

	return "unknown"
}

func (m *Mastodon) canonicalAccountKey(acct *mastodon.Account) string {
	if acct == nil || acct.Username == "" {
		return ""
	}

	username := strings.TrimSpace(acct.Username)
	host := m.resolvedServerHost()

	if left, right, ok := strings.Cut(acct.Acct, "@"); ok && !strings.Contains(right, "@") {
		username = strings.TrimSpace(left)
		host = strings.TrimSpace(right)
	}

	if username == "" {
		return ""
	}

	if host != "" {
		return strings.ToLower(username + "@" + host)
	}

	return strings.ToLower(username)
}

func (m *Mastodon) normalizeLookupKey(userID string) string {
	return strings.ToLower(strings.TrimSpace(userID))
}

func (m *Mastodon) ensureAccountsLocked() {
	if m.accounts == nil {
		m.accounts, _ = simplelru.NewLRU[string, *mastodon.Account](maxAccountCacheEntries, func(evictedKey string, _ *mastodon.Account) {
			delete(m.accountCacheUntil, evictedKey)
		})
	}
}

func (m *Mastodon) cacheAccount(acct *mastodon.Account) {
	if m == nil || acct == nil || acct.Username == "" {
		return
	}

	key := m.canonicalAccountKey(acct)
	if key == "" {
		return
	}

	cp := cloneAccount(acct)

	m.whoisMu.Lock()
	m.ensureAccountsLocked()
	m.accounts.Add(key, cp)
	m.whoisMu.Unlock()
}

func (m *Mastodon) cachedAccountLocked(key string) *mastodon.Account {
	if m.accounts == nil || key == "" {
		return nil
	}

	acct, ok := m.accounts.Get(key)
	if !ok {
		return nil
	}

	return cloneAccount(acct)
}

func (m *Mastodon) cachedMeAccount(key string) *mastodon.Account {
	m.RLock()
	me := m.me
	m.RUnlock()

	if me != nil && m.canonicalAccountKey(me) == key {
		return cloneAccount(me)
	}

	return nil
}

func (m *Mastodon) cachedAccount(userID string) *mastodon.Account {
	key := m.normalizeLookupKey(userID)
	if key == "" {
		return nil
	}

	m.whoisMu.Lock()
	acct := m.cachedAccountLocked(key)
	m.whoisMu.Unlock()

	if acct != nil {
		return acct
	}

	return m.cachedMeAccount(key)
}

func (m *Mastodon) isSelfAccount(key string) bool {
	m.RLock()
	me := m.me
	m.RUnlock()

	return me != nil && me.Username != "" && m.canonicalAccountKey(me) == key
}

// UserDetails implements bridge.UserDetailer for Mastodon WHOIS photo, profile URL, and bot status.
func (m *Mastodon) UserDetails(ctx context.Context, userID string) bridge.UserDetails {
	if m == nil || userID == "" {
		return bridge.UserDetails{}
	}

	acct := m.lookupAccount(ctx, userID)
	if acct == nil {
		return bridge.UserDetails{}
	}

	details := bridge.UserDetails{
		Photo: cmp.Or(acct.Avatar, acct.AvatarStatic),
		IsBot: acct.Bot,
	}

	if !details.IsBot {
		details.Directory = strings.TrimSpace(acct.URL)
	}

	return details
}

func (m *Mastodon) lookupAccount(ctx context.Context, userID string) *mastodon.Account {
	key := m.normalizeLookupKey(userID)
	if key == "" {
		return nil
	}

	acct, done, flight := m.acquireAccountFetch(ctx, key)
	if done {
		return acct
	}

	defer func() {
		m.whoisMu.Lock()
		delete(m.accountInFlight, key)
		m.whoisMu.Unlock()
		close(flight.done)
	}()

	return m.executeAccountFetch(ctx, key, strings.TrimSpace(userID), flight)
}

func (m *Mastodon) acquireAccountFetch(ctx context.Context, key string) (*mastodon.Account, bool, *accountFlight) {
	for {
		m.whoisMu.Lock()
		cached := m.cachedAccountLocked(key)

		if until := m.accountCacheUntil[key]; !until.IsZero() && time.Now().Before(until) {
			m.whoisMu.Unlock()

			if cached != nil {
				return cached, true, nil
			}

			return m.cachedMeAccount(key), true, nil
		}

		if flight, busy := m.accountInFlight[key]; busy {
			m.whoisMu.Unlock()

			select {
			case <-flight.done:
				if flight.completed {
					return cloneAccount(flight.account), true, nil
				}

				continue
			case <-ctx.Done():
				if cached != nil {
					return cached, true, nil
				}

				return m.cachedMeAccount(key), true, nil
			}
		}

		if ctx.Err() != nil {
			m.whoisMu.Unlock()

			if cached != nil {
				return cached, true, nil
			}

			return m.cachedMeAccount(key), true, nil
		}

		if m.accountInFlight == nil {
			m.accountInFlight = make(map[string]*accountFlight)
		}

		flight := &accountFlight{done: make(chan struct{})}
		m.accountInFlight[key] = flight
		m.whoisMu.Unlock()

		return nil, false, flight
	}
}

func finishAccountFlight(flight *accountFlight, acct *mastodon.Account) *mastodon.Account {
	flight.account = acct
	flight.completed = true

	return acct
}

func (m *Mastodon) fetchAccountFromAPI(
	ctx, sessionCtx context.Context,
	mc *mastodon.Client,
	isSelf bool,
	cached *mastodon.Account,
	rawUserID string,
) (*mastodon.Account, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, whoisFetchTimeout)
	defer cancel()

	if sessionCtx != nil {
		stop := context.AfterFunc(sessionCtx, cancel)
		defer stop()
	}

	switch {
	case isSelf:
		return mc.GetAccountCurrentUser(fetchCtx)
	case cached != nil && cached.ID != "":
		return mc.GetAccount(fetchCtx, cached.ID)
	default:
		return mc.AccountLookup(fetchCtx, rawUserID)
	}
}

func isNegativeCacheableMastodonError(err error) bool {
	if err == nil {
		return false
	}

	apiErr, ok := errors.AsType[*mastodon.APIError](err)
	if !ok {
		return false
	}

	return apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusGone
}

func (m *Mastodon) executeAccountFetch(ctx context.Context, key, rawUserID string, flight *accountFlight) *mastodon.Account {
	m.RLock()
	mc := m.mc
	sessionCtx := m.ctx
	m.RUnlock()

	cached := m.cachedAccount(key)

	if mc == nil || m.isSessionDone() {
		return finishAccountFlight(flight, cached)
	}

	isSelf := m.isSelfAccount(key)

	fetched, err := m.fetchAccountFromAPI(ctx, sessionCtx, mc, isSelf, cached, rawUserID)
	if ctx.Err() != nil || m.isSessionDone() {
		return cached
	}

	if err == nil && fetched != nil {
		if isSelf {
			m.Lock()
			if !m.loggedOut.Load() {
				m.me = cloneAccount(fetched)
			}
			m.Unlock()
		}

		m.storeFetchedAccount(key, fetched)

		return finishAccountFlight(flight, cloneAccount(fetched))
	}

	if err != nil && !m.isLogExcludedKey(key, cached) {
		log := getMastodonLogger()
		if log.Logger.IsLevelEnabled(logrus.DebugLevel) {
			log.Debugf("mastodon WHOIS lookup for %s failed: %v", key, m.redactErr(err))
		}
	}

	if isNegativeCacheableMastodonError(err) {
		m.stampAccountCacheUntil(key, whoisCacheTTL)
	} else if !m.isSessionDone() {
		m.stampAccountCacheUntil(key, whoisErrorCooldown)
	}

	return finishAccountFlight(flight, cached)
}

func (m *Mastodon) isLogExcludedKey(key string, cached *mastodon.Account) bool {
	if m.isLogExcludedAccount(cached) {
		return true
	}

	if m == nil || m.cfg == nil {
		return false
	}

	brCfg := &m.cfg.Current().Mastodon.Bridge
	if !brCfg.HasLogExcludeUsers() {
		return false
	}

	return brCfg.IsLogExcludedUser(key, strings.ReplaceAll(key, "@", "|"))
}

func (m *Mastodon) storeFetchedAccount(key string, acct *mastodon.Account) {
	now := time.Now()
	cp := cloneAccount(acct)
	canonKey := m.canonicalAccountKey(cp)

	m.whoisMu.Lock()
	m.ensureAccountsLocked()
	m.accounts.Add(key, cp)

	if canonKey != "" && canonKey != key {
		m.accounts.Add(canonKey, cp)
	}

	m.stampAccountCacheUntilLocked(key, now, now.Add(whoisCacheTTL))
	m.whoisMu.Unlock()
}

func (m *Mastodon) stampAccountCacheUntil(key string, ttl time.Duration) {
	now := time.Now()

	m.whoisMu.Lock()
	m.stampAccountCacheUntilLocked(key, now, now.Add(ttl))
	m.whoisMu.Unlock()
}

func (m *Mastodon) stampAccountCacheUntilLocked(key string, now, until time.Time) {
	if m.accountCacheUntil == nil {
		m.accountCacheUntil = make(map[string]time.Time)
	}

	if _, exists := m.accountCacheUntil[key]; !exists && len(m.accountCacheUntil) >= maxAccountCacheEntries {
		for id, exp := range m.accountCacheUntil {
			if !now.Before(exp) {
				delete(m.accountCacheUntil, id)
			}
		}

		if len(m.accountCacheUntil) >= maxAccountCacheEntries {
			return
		}
	}

	m.accountCacheUntil[key] = until
}
