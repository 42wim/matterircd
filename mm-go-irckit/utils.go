package irckit

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
)

// sleepContext sleeps for d. It returns false as soon as ctx is done.
func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// regexpCache holds the compiled regular expressions of the configuration
// (pattern -> *regexp.Regexp, nil for patterns that don't compile).
var regexpCache sync.Map

// compileCachedFor compiles pattern only once, it's used on the hot path of every
// incoming message. Patterns come from the configuration file and aren't
// validated, so an invalid one is logged once and never matches.
func compileCachedFor(pattern string, redact bool) *regexp.Regexp {
	if v, ok := regexpCache.Load(pattern); ok {
		re, _ := v.(*regexp.Regexp)
		return re
	}

	re, err := regexp.Compile(pattern)
	if err != nil {
		if redact {
			logger.Errorf("ignoring invalid regular expression %s: %v", config.RedactLogPayload(pattern), config.RedactLogError(true, err))
		} else {
			logger.Errorf("ignoring invalid regular expression %q: %v", pattern, err)
		}
	}

	regexpCache.Store(pattern, re)

	return re
}

func (u *User) stringInRegexp(a string, list []string) bool {
	redact := u != nil && u.redactMessageLogs()

	for _, entry := range list {
		if re := compileCachedFor(entry, redact); re != nil && re.MatchString(a) {
			return true
		}
	}

	return false
}

//nolint:unused
func removeStringInSlice(a string, list []string) []string {
	newlist := []string{}

	for _, b := range list {
		if b != a {
			newlist = append(newlist, b)
		}
	}

	return newlist
}

// Sanitize nick: replace IRC characters with special meanings with "-".
// allowColon keeps a non-leading ':', only used for Matrix when explicitly configured.
func sanitizeNick(nick string, allowColon bool) string {
	sanitize := func(r rune) rune {
		if r < 0x20 || r == 0x7f || strings.ContainsRune("!+%@&#$'\"?*, ", r) || (r == ':' && !allowColon) {
			return '-'
		}

		return r
	}

	nick = strings.Map(sanitize, nick)

	// A leading ':' would start the trailing parameter.
	if strings.HasPrefix(nick, ":") {
		nick = "-" + nick[1:]
	}

	return nick
}

func isReservedServiceNick(nick string) bool {
	lower := strings.ToLower(nick)

	return lower == "matterircd" || lower == systemUser || isServiceBot(lower)
}

func sanitizeNickFor(br bridge.Bridger, nick string) string {
	// The bridge decides once per session, so nicks stay stable across config reloads.
	c, ok := br.(interface{ NickAllowsColon() bool })

	sanitized := sanitizeNick(nick, ok && c.NickAllowsColon())
	if isReservedServiceNick(sanitized) {
		return sanitized + "_"
	}

	return sanitized
}

func (u *User) sanitizeNick(nick string) string {
	return sanitizeNickFor(u.currentBridge(), nick)
}

func sanitizeUserNickFor(br bridge.Bridger, info *bridge.UserInfo) string {
	if info == nil {
		return ""
	}

	// Preserve synthetic system senders emitted by bridges with no remote user ID.
	if info.User == "" && info.Nick == systemUser {
		return systemUser
	}

	return sanitizeNickFor(br, info.Nick)
}

func (u *User) sanitizeUserNick(info *bridge.UserInfo) string {
	return sanitizeUserNickFor(u.currentBridge(), info)
}
