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
	anyChannel bool
	channel    string
	anyUser    bool
	user       string
	anyMatch   bool
	match      string
	matchLower string
	ignoreCase bool
	regex      *regexp.Regexp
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
	if warnKey == "" || logger == nil {
		return
	}

	logger.Warnf("%s: "+format, append([]any{warnKey}, args...)...)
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

func parseMessageFilterMap(m map[string]any, idx int, warnKey string) (MessageFilterRule, bool) {
	var rule MessageFilterRule

	for k, v := range m {
		switch strings.ToLower(k) {
		case "channel":
			s, ok := v.(string)
			if !ok {
				warnMessageFilterf(warnKey, "rule #%d: Channel must be a string, got %T; skipping", idx+1, v)
				return MessageFilterRule{}, false
			}

			rule.Channel = s
		case "user":
			s, ok := v.(string)
			if !ok {
				warnMessageFilterf(warnKey, "rule #%d: User must be a string, got %T; skipping", idx+1, v)
				return MessageFilterRule{}, false
			}

			rule.User = s
		case "match":
			s, ok := v.(string)
			if !ok {
				warnMessageFilterf(warnKey, "rule #%d: Match must be a string, got %T; skipping", idx+1, v)
				return MessageFilterRule{}, false
			}

			rule.Match = s
		case "ignorecase", "ignore_case":
			b, ok := v.(bool)
			if !ok {
				warnMessageFilterf(warnKey, "rule #%d: IgnoreCase must be a boolean, got %T; skipping", idx+1, v)
				return MessageFilterRule{}, false
			}

			rule.IgnoreCase = b
		case "regex":
			b, ok := v.(bool)
			if !ok {
				warnMessageFilterf(warnKey, "rule #%d: Regex must be a boolean, got %T; skipping", idx+1, v)
				return MessageFilterRule{}, false
			}

			rule.Regex = b
		default:
			warnMessageFilterf(warnKey, "rule #%d: ignoring unknown field %q", idx+1, k)
		}
	}

	return rule, true
}

func compileMessageFilterMatch(compiled *compiledMessageFilterRule, rule MessageFilterRule, idx int, warnKey string) bool {
	switch {
	case rule.Regex:
		pattern := rule.Match
		if rule.IgnoreCase {
			pattern = "(?i:" + pattern + ")"
		}

		re, err := regexp.Compile(pattern)
		if err != nil {
			warnMessageFilterf(warnKey, "rule #%d: invalid regex %q: %v; skipping", idx+1, rule.Match, err)
			return false
		}

		compiled.regex = re
	case rule.Match == messageFilterWildcard:
		compiled.anyMatch = true
	case rule.IgnoreCase:
		if isASCII(rule.Match) {
			compiled.matchLower = strings.ToLower(rule.Match)
			return true
		}

		re, err := regexp.Compile("(?i:" + regexp.QuoteMeta(rule.Match) + ")")
		if err != nil {
			warnMessageFilterf(warnKey, "rule #%d: invalid match pattern %q: %v; skipping", idx+1, rule.Match, err)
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

	compiled := compiledMessageFilterRule{
		ignoreCase: rule.IgnoreCase,
	}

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

	if !compileMessageFilterMatch(&compiled, rule, idx, warnKey) {
		return compiledMessageFilterRule{}, false
	}

	return compiled, true
}

func compileMessageFilters(rules []MessageFilterRule, warnKey string) *compiledMessageFilter {
	if len(rules) == 0 {
		return nil
	}

	var out compiledMessageFilter

	for idx, rule := range rules {
		if compiled, ok := compileMessageFilterRule(rule, idx, warnKey); ok {
			out.add(compiled)
		}
	}

	if !out.hasRules() {
		return nil
	}

	return &out
}

func (c *Config) populateMessageFilters(bc *BridgeConfig, section string, cache map[string]parsedMessageFilters) {
	resolvedKey, ok := c.resolveInheritedKey(section, "MessageFilter")
	if !ok {
		bc.messageFilterBuilt = true
		return
	}

	if cached, exists := cache[resolvedKey]; exists {
		bc.MessageFilter = cached.rules
		bc.messageFilter = cached.compiled
		bc.messageFilterBuilt = true

		return
	}

	rules, compiled := parseAndCompileMessageFilters(c.v.Get(resolvedKey), resolvedKey)
	cache[resolvedKey] = parsedMessageFilters{
		rules:    rules,
		compiled: compiled,
	}

	bc.MessageFilter = rules
	bc.messageFilter = compiled
	bc.messageFilterBuilt = true
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}

	return true
}

func asciiLowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}

	return b
}

func equalNormalizedASCII(trimmed, lowerTarget string) bool {
	if len(trimmed) != len(lowerTarget) {
		return false
	}

	for i := range len(trimmed) {
		if asciiLowerByte(trimmed[i]) != lowerTarget[i] {
			return false
		}
	}

	return true
}

func containsFoldASCII(s, lowerSubstr string) bool {
	subLen := len(lowerSubstr)
	if subLen == 0 {
		return true
	}

	if len(s) < subLen {
		return false
	}

	first := lowerSubstr[0]
	limit := len(s) - subLen

	for i := 0; i <= limit; i++ {
		if asciiLowerByte(s[i]) != first {
			continue
		}

		matched := true

		for j := 1; j < subLen; j++ {
			if asciiLowerByte(s[i+j]) != lowerSubstr[j] {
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

func (r *compiledMessageFilterRule) matchesUser(users []string) bool {
	if r.anyUser {
		return true
	}

	for _, candidate := range users {
		trimmed := strings.TrimSpace(candidate)
		if trimmed == "" {
			continue
		}

		if isASCII(trimmed) {
			if equalNormalizedASCII(trimmed, r.user) {
				return true
			}

			continue
		}

		if strings.ToLower(trimmed) == r.user {
			return true
		}
	}

	return false
}

func (r *compiledMessageFilterRule) matchesText(text string) bool {
	switch {
	case r.anyMatch:
		return true
	case r.regex != nil:
		return r.regex.MatchString(text)
	case r.ignoreCase:
		return containsFoldASCII(text, r.matchLower)
	default:
		return strings.Contains(text, r.match)
	}
}

func (r *compiledMessageFilterRule) matchesUserAndText(users []string, text string) bool {
	return r.matchesUser(users) && r.matchesText(text)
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

func (f *compiledMessageFilter) matchesAnyChannelUserAndText(users []string, text string) bool {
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

	return compileMessageFilters(c.MessageFilter, "")
}

// HasMessageFilters reports whether any valid message filter rules are configured.
func (c *BridgeConfig) HasMessageFilters() bool {
	return c.activeMessageFilter().hasRules()
}

// HasChannelScopedMessageFilters reports whether any valid channel-specific
// (non-wildcard) message filter rules are configured.
func (c *BridgeConfig) HasChannelScopedMessageFilters() bool {
	f := c.activeMessageFilter()

	return f != nil && len(f.byChannel) > 0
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
	return c.activeMessageFilter().matchesAnyChannelUserAndText(users, text)
}
