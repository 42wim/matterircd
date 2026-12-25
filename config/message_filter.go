package config

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const messageFilterWildcard = "*"

// MessageFilterRule defines a single incoming message suppression rule.
// All three criteria (Channel, User, Match) must match for a message to be filtered.
// Channel and User accept "*" to match any channel (including DMs) or any user.
// Match matches as a literal case-sensitive substring by default, accepts "*"
// (when Regex is false) to match any message text, and supports optional
// IgnoreCase and Regex flags.
type MessageFilterRule struct {
	Channel    string
	User       string
	Match      string
	IgnoreCase bool
	Regex      bool
}

type compiledMessageFilterRule struct {
	anyChannel      bool
	anyUser         bool
	anyMatch        bool
	ignoreCaseASCII bool
	channel         string
	user            string
	match           string
	regex           *regexp.Regexp
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}

	return true
}

func lowerASCIIByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}

	return b
}

// containsFoldASCII reports whether s contains lowerNeedle (a lowercased ASCII
// string) using ASCII case-insensitive matching with zero allocations.
func containsFoldASCII(s, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}

	if len(s) < n {
		return false
	}

	first := lowerNeedle[0]

	firstUpper := first
	if first >= 'a' && first <= 'z' {
		firstUpper = first - ('a' - 'A')
	}

	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		b := s[i]
		if b != first && b != firstUpper {
			continue
		}

		matched := true

		for j := 1; j < n; j++ {
			if lowerASCIIByte(s[i+j]) != lowerNeedle[j] {
				matched = false
				break
			}
		}

		if matched {
			return true
		}
	}

	return false
}

type compiledMessageFilter struct {
	byChannel    map[string][]compiledMessageFilterRule
	wildcardChan []compiledMessageFilterRule
}

type parsedMessageFilters struct {
	rules    []MessageFilterRule
	compiled *compiledMessageFilter
}

func warnMessageFilterf(warnKey, format string, args ...any) {
	l := getLogger()
	if warnKey == "" || l == nil {
		return
	}

	l.Warnf("%s: "+format, append([]any{warnKey}, args...)...)
}

func (f *compiledMessageFilter) add(compiled compiledMessageFilterRule) {
	if compiled.anyChannel {
		f.wildcardChan = append(f.wildcardChan, compiled)
		return
	}

	if f.byChannel == nil {
		f.byChannel = make(map[string][]compiledMessageFilterRule)
	}

	f.byChannel[compiled.channel] = append(f.byChannel[compiled.channel], compiled)
}

func parseMessageFilterMap(m map[string]any, idx int, warnKey string) (MessageFilterRule, bool) {
	var rule MessageFilterRule

	setString := func(dst *string, name string, v any) bool {
		s, ok := v.(string)
		if !ok {
			warnMessageFilterf(warnKey, "rule #%d: %s must be a string, got %T; skipping", idx+1, name, v)
			return false
		}

		*dst = s

		return true
	}

	setBool := func(dst *bool, name string, v any) bool {
		b, ok := v.(bool)
		if !ok {
			warnMessageFilterf(warnKey, "rule #%d: %s must be a boolean, got %T; skipping", idx+1, name, v)
			return false
		}

		*dst = b

		return true
	}

	for k, v := range m {
		switch strings.ToLower(k) {
		case "channel":
			if !setString(&rule.Channel, "Channel", v) {
				return MessageFilterRule{}, false
			}
		case "user":
			if !setString(&rule.User, "User", v) {
				return MessageFilterRule{}, false
			}
		case "match":
			if !setString(&rule.Match, "Match", v) {
				return MessageFilterRule{}, false
			}
		case "ignorecase", "ignore_case":
			if !setBool(&rule.IgnoreCase, "IgnoreCase", v) {
				return MessageFilterRule{}, false
			}
		case "regex":
			if !setBool(&rule.Regex, "Regex", v) {
				return MessageFilterRule{}, false
			}
		default:
			warnMessageFilterf(warnKey, "rule #%d: ignoring unknown field %q", idx+1, k)
		}
	}

	return rule, true
}

func parseMessageFilterEntry(entry any, idx int, warnKey string) (MessageFilterRule, bool) {
	switch m := entry.(type) {
	case map[string]any:
		return parseMessageFilterMap(m, idx, warnKey)
	case map[any]any:
		strMap := make(map[string]any, len(m))
		for k, v := range m {
			strMap[fmt.Sprint(k)] = v
		}

		return parseMessageFilterMap(strMap, idx, warnKey)
	default:
		warnMessageFilterf(warnKey, "rule #%d: expected table, got %T; skipping", idx+1, entry)
		return MessageFilterRule{}, false
	}
}

func compileMessageFilterMatch(rule MessageFilterRule, idx int, warnKey string, compiled *compiledMessageFilterRule) bool {
	switch {
	case rule.Match == messageFilterWildcard && !rule.Regex:
		compiled.anyMatch = true
	case !rule.Regex && rule.IgnoreCase && isASCII(rule.Match):
		compiled.ignoreCaseASCII = true
		compiled.match = strings.ToLower(rule.Match)
	case rule.Regex || rule.IgnoreCase:
		pattern := rule.Match
		if !rule.Regex {
			pattern = regexp.QuoteMeta(pattern)
		}

		if rule.IgnoreCase {
			pattern = "(?i)" + pattern
		}

		re, err := regexp.Compile(pattern)
		if err != nil {
			warnMessageFilterf(warnKey, "rule #%d: invalid regex %q: %v; skipping", idx+1, rule.Match, err)
			return false
		}

		compiled.regex = re
	default:
		compiled.match = rule.Match
	}

	return true
}

func compileMessageFilterRule(rule MessageFilterRule, idx int, warnKey string) (compiledMessageFilterRule, bool) {
	rawChannel := strings.TrimSpace(rule.Channel)
	rawUser := strings.TrimSpace(rule.User)

	if rawChannel == "" || rawUser == "" || rule.Match == "" {
		warnMessageFilterf(warnKey, "rule #%d: Channel, User, and Match must all be non-empty; skipping", idx+1)
		return compiledMessageFilterRule{}, false
	}

	var compiled compiledMessageFilterRule

	if rawChannel == messageFilterWildcard {
		compiled.anyChannel = true
	} else {
		normChan := NormalizeLogChannelKey(rawChannel)
		if normChan == "" {
			warnMessageFilterf(warnKey, "rule #%d: Channel %q normalizes to empty; skipping", idx+1, rule.Channel)
			return compiledMessageFilterRule{}, false
		}

		compiled.channel = normChan
	}

	if rawUser == messageFilterWildcard {
		compiled.anyUser = true
	} else {
		compiled.user = NormalizeLogUserKey(rawUser)
	}

	if !compileMessageFilterMatch(rule, idx, warnKey, &compiled) {
		return compiledMessageFilterRule{}, false
	}

	return compiled, true
}

func parseAndCompileMessageFilters(raw any, warnKey string) ([]MessageFilterRule, *compiledMessageFilter) {
	if raw == nil {
		return nil, nil
	}

	var (
		rules []MessageFilterRule
		out   compiledMessageFilter
	)

	addRule := func(rule MessageFilterRule, idx int) {
		rules = append(rules, rule)

		if compiled, ok := compileMessageFilterRule(rule, idx, warnKey); ok {
			out.add(compiled)
		}
	}

	switch entries := raw.(type) {
	case []any:
		for idx, entry := range entries {
			if rule, ok := parseMessageFilterEntry(entry, idx, warnKey); ok {
				addRule(rule, idx)
			}
		}
	case []map[string]any:
		for idx, entry := range entries {
			if rule, ok := parseMessageFilterMap(entry, idx, warnKey); ok {
				addRule(rule, idx)
			}
		}
	default:
		warnMessageFilterf(warnKey, "expected a list of rule tables, got %T; ignoring", raw)
		return nil, nil
	}

	if !out.hasRules() {
		return rules, nil
	}

	return rules, &out
}

func (c *Config) populateMessageFilters(bc *BridgeConfig, section string, cache map[string]parsedMessageFilters) {
	resolvedKey, ok := c.resolveInheritedKey(section, "MessageFilter")
	if !ok {
		bc.messageFilterBuilt = true
		return
	}

	cached, exists := cache[resolvedKey]
	if !exists {
		rules, compiled := parseAndCompileMessageFilters(c.v.Get(resolvedKey), resolvedKey)
		cached = parsedMessageFilters{rules: rules, compiled: compiled}
		cache[resolvedKey] = cached
	}

	bc.MessageFilter = cached.rules
	bc.messageFilter = cached.compiled
	bc.messageFilterBuilt = true
}

func (r *compiledMessageFilterRule) matchesUserAndText(users []string, text string) bool {
	if !r.anyUser {
		matchedUser := false

		for _, candidate := range users {
			if trimmed := strings.TrimSpace(candidate); trimmed != "" && strings.EqualFold(trimmed, r.user) {
				matchedUser = true
				break
			}
		}

		if !matchedUser {
			return false
		}
	}

	switch {
	case r.anyMatch:
		return true
	case r.ignoreCaseASCII:
		return containsFoldASCII(text, r.match)
	case r.regex != nil:
		return r.regex.MatchString(text)
	default:
		return strings.Contains(text, r.match)
	}
}

func (f *compiledMessageFilter) hasRules() bool {
	return f != nil && (len(f.wildcardChan) > 0 || len(f.byChannel) > 0)
}

func (f *compiledMessageFilter) matches(isDM bool, channels, users []string, text string) bool {
	if f == nil {
		return false
	}

	for i := range f.wildcardChan {
		if f.wildcardChan[i].matchesUserAndText(users, text) {
			return true
		}
	}

	if isDM || len(f.byChannel) == 0 {
		return false
	}

	for _, ch := range channels {
		norm := NormalizeLogChannelKey(ch)
		if norm == "" {
			continue
		}

		rules := f.byChannel[norm]
		for i := range rules {
			if rules[i].matchesUserAndText(users, text) {
				return true
			}
		}
	}

	return false
}

func (c *BridgeConfig) activeMessageFilter() *compiledMessageFilter {
	if c == nil {
		return nil
	}

	if c.messageFilterBuilt {
		return c.messageFilter
	}

	if len(c.MessageFilter) == 0 {
		return nil
	}

	var out compiledMessageFilter

	for idx, rule := range c.MessageFilter {
		if compiled, ok := compileMessageFilterRule(rule, idx, ""); ok {
			out.add(compiled)
		}
	}

	if !out.hasRules() {
		return nil
	}

	return &out
}

// HasMessageFilters reports whether any valid message filter rules are configured.
func (c *BridgeConfig) HasMessageFilters() bool {
	return c.activeMessageFilter().hasRules()
}

// MatchesMessageFilter reports whether a message matches any configured filter rule.
// Direct messages (isDM=true) only match rules with Channel = "*".
func (c *BridgeConfig) MatchesMessageFilter(isDM bool, channels, users []string, text string) bool {
	return c.activeMessageFilter().matches(isDM, channels, users, text)
}

// MatchesAnyChannelFilterUserAndText reports whether any channel-scoped rule matches
// the given user identifiers and message text, allowing callers to skip expensive
// channel name lookups when no rule could possibly match.
func (c *BridgeConfig) MatchesAnyChannelFilterUserAndText(users []string, text string) bool {
	f := c.activeMessageFilter()
	if f == nil || len(f.byChannel) == 0 {
		return false
	}

	for _, rules := range f.byChannel {
		for i := range rules {
			if rules[i].matchesUserAndText(users, text) {
				return true
			}
		}
	}

	return false
}
