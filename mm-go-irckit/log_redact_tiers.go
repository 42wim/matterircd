package irckit

import (
	"fmt"
	"strings"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/sorcix/irc"
)

const (
	pseudoChanMessages = "&messages"
	pseudoChanUsers    = "&users"
)

func (u *User) redactLogLevel() config.RedactLogLevel {
	if u == nil || u.userSession == nil || u.cfg == nil {
		return config.RedactLogOff
	}

	return u.cfg.Current().EffectiveRedactMessageLogs()
}

func (u *User) serverName() string {
	if u != nil && u.UserBridge != nil && u.Srv != nil {
		return u.Srv.Name()
	}

	return ""
}

func isSafeLogPseudoChannel(ch string) bool {
	return strings.EqualFold(ch, pseudoChanMessages) || strings.EqualFold(ch, pseudoChanUsers)
}

func (u *User) isSafeLogHost(host string) bool {
	if host == "" || host == serviceName || host == "*" {
		return true
	}

	srvName := u.serverName()

	return srvName != "" && host == srvName
}

func (u *User) isSafeLogUserNick(nick string) bool {
	if nick == "" || nick == "*" || isReservedServiceNick(nick) {
		return true
	}

	srvName := u.serverName()

	return srvName != "" && nick == srvName
}

func (u *User) isSafeLogPrefixOrigin(nick, user, host string) bool {
	if nick == "" && user == "" && host == "" {
		return true
	}

	if nick == "" {
		return false
	}

	srvName := u.serverName()
	isSrv := srvName != "" && nick == srvName

	if user == "" && host == "" {
		if isSrv || isKnownProtocolServerName(nick) || isReservedServiceNick(nick) {
			return true
		}

		return u != nil && nick == u.protocolServerNameLockFree()
	}

	return host == serviceName && user == nick && (isReservedServiceNick(nick) || isSrv)
}

func redactLogUser(level config.RedactLogLevel, nick string) string {
	if !level.RedactUsers() || nick == "" || nick == "*" || isReservedServiceNick(nick) {
		return nick
	}

	return config.RedactLogUser(level, nick)
}

func (u *User) redactLogUserNick(level config.RedactLogLevel, nick string) string {
	if !level.RedactUsers() || u.isSafeLogUserNick(nick) {
		return nick
	}

	return config.RedactLogUser(level, nick)
}

// redactLogUserID redacts hard PII (e.g. WhatsApp phone JIDs, emails) at
// "content" and pseudonymizes all user IDs at "users"+ while keeping safe
// service/server identifiers readable. Matrix MXIDs (@local:host) and idents
// (~local/host) delegate to redactLogID so homeservers stay visible at "users"
// and correlate consistently at "all".
func (u *User) redactLogUserID(level config.RedactLogLevel, id string) string {
	if level.RedactUsers() {
		if id != "" && (id[0] == '@' || id[0] == '~') {
			return redactLogID(level, id)
		}

		return u.redactLogUserNick(level, id)
	}

	return redactLogID(level, id)
}

func isParticipantNamedGMChannel(ch string) bool {
	base := strings.TrimPrefix(ch, "#")

	return (len(base) >= 5 && strings.EqualFold(base[:5], "mpdm-")) ||
		(len(base) >= 3 && strings.EqualFold(base[:3], "dm-"))
}

func redactLogChannel(level config.RedactLogLevel, ch string) string {
	if ch == "" || ch == "*" || ch == "0" || isSafeLogPseudoChannel(ch) {
		return ch
	}

	if level.RedactChannels() {
		return config.RedactLogChannel(level, ch)
	}

	if level.RedactUsers() && isParticipantNamedGMChannel(ch) {
		if base, hasHash := strings.CutPrefix(ch, "#"); hasHash {
			return "#" + config.RedactLogUser(level, base)
		}

		return config.RedactLogUser(level, ch)
	}

	if level.Enabled() {
		return redactHardPIITargetForLog(level, ch)
	}

	return ch
}

func (u *User) redactLogHost(level config.RedactLogLevel, host string) string {
	if !level.RedactChannels() || u.isSafeLogHost(host) {
		return host
	}

	return config.RedactLogHost(level, host)
}

func (u *User) redactLogTarget(level config.RedactLogLevel, target string) string {
	if !level.Enabled() || target == "" || target == "*" || target == "0" || isSafeLogPseudoChannel(target) {
		return target
	}

	if !level.RedactUsers() {
		return redactHardPIITargetForLog(level, target)
	}

	if isChannelTarget(target) || strings.HasPrefix(target, "!") {
		return redactLogChannel(level, target)
	}

	return u.redactLogUserNick(level, target)
}

func redactHardPIITargetForLog(level config.RedactLogLevel, target string) string {
	if !level.Enabled() || target == "" {
		return target
	}

	if rest, hasAtAt := strings.CutPrefix(target, "@@"); hasAtAt {
		if r := redactLogID(level, rest); r != rest {
			return "@@" + r
		}

		return target
	}

	if r := redactLogID(level, target); r != target {
		return r
	}

	if base, hasHash := strings.CutPrefix(target, "#"); hasHash {
		if r := redactLogID(level, base); r != base {
			return "#" + r
		}
	}

	return target
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}

	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}

	return true
}

func isPhoneLikeID(id string) bool {
	if len(id) < 7 || id[0] != '+' {
		return false
	}

	digits := 0

	for i := 1; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c == '-' || c == ' ' || c == '(' || c == ')':
		default:
			return false
		}
	}

	return digits >= 6
}

func isWhatsAppPhoneJID(lower string) bool {
	return strings.HasSuffix(lower, "@s.whatsapp.net") ||
		strings.HasSuffix(lower, "@c.us") ||
		strings.HasSuffix(lower, "@hosted")
}

func isLegacyWhatsAppPhoneGroupJID(lower string) bool {
	before, ok := strings.CutSuffix(lower, "@g.us")
	if !ok {
		return false
	}

	prefix, _, hasDash := strings.Cut(before, "-")

	return hasDash && len(prefix) >= 6 && isAllDigits(prefix)
}

func isEmailLikeID(id, lower string) bool {
	if id == "" || id[0] == '@' || id[0] == '!' || strings.HasPrefix(lower, "19:") {
		return false
	}

	local, domain, ok := strings.Cut(lower, "@")
	if !ok || local == "" || !strings.Contains(domain, ".") {
		return false
	}

	switch domain {
	case "lid", "hosted.lid", "g.us", "thread.tacv2", "thread.v2", "unq.gbl.spaces":
		return false
	default:
		return true
	}
}

func isConsumerTeamsID(lower string) bool {
	if strings.HasPrefix(lower, "8:live:") || strings.HasPrefix(lower, "8:skype:") {
		return true
	}

	return strings.HasPrefix(lower, "19:") && (strings.Contains(lower, "8:live:") || strings.Contains(lower, "8:skype:"))
}

// redactLogID leaves opaque backend IDs plaintext while redacting human-bearing
// identifiers (phone numbers, WhatsApp phone JIDs, legacy creator-phone group
// JIDs, emails, Matrix MXIDs/room IDs/aliases/v1-v2 event hosts, and Teams
// consumer/PSTN MRIs).
func redactLogID(level config.RedactLogLevel, id string) string {
	if !level.Enabled() || id == "" {
		return id
	}

	if isPhoneLikeID(id) {
		if level.RedactUsers() {
			return config.RedactLogUser(level, id)
		}

		return config.RedactLogPayload(id)
	}

	// Fast path: every remaining human- or domain-bearing ID pattern requires
	// leading '~' (Matrix ~local/host ident), '@', or ':'. Skipping
	// strings.ToLower keeps opaque IDs across all bridges (including uppercase
	// Slack, Google Chat, Signal base64, Rocket.Chat) zero-alloc.
	if id[0] != '~' && strings.IndexByte(id, '@') < 0 && strings.IndexByte(id, ':') < 0 {
		return id
	}

	if strings.HasPrefix(id, "4:+") && isPhoneLikeID(id[2:]) {
		if level.RedactUsers() {
			return config.RedactLogUser(level, id)
		}

		return config.RedactLogPayload(id)
	}

	return redactComplexLogID(level, id)
}

func isTeamsPhoneConversationID(lower string) bool {
	return strings.HasPrefix(lower, "19:") &&
		(strings.Contains(lower, "_4:+") || strings.Contains(lower, ":4:+"))
}

func isHardPIIUserID(id, lower string) bool {
	return isWhatsAppPhoneJID(lower) || isEmailLikeID(id, lower) || isTeamsPhoneConversationID(lower)
}

func redactMatrixMXIDForLog(level config.RedactLogLevel, id string) string {
	if !level.RedactUsers() {
		return id
	}

	if local, host, ok := strings.Cut(id[1:], ":"); ok && local != "" && host != "" {
		if level.RedactChannels() {
			return "@" + config.RedactLogUser(level, local) + ":" + config.RedactLogHost(level, host)
		}

		return "@" + config.RedactLogUser(level, local) + ":" + host
	}

	return config.RedactLogUser(level, id)
}

func redactMatrixUserIdentForLog(level config.RedactLogLevel, id string) string {
	if !level.RedactUsers() {
		return id
	}

	// Matrix localparts may legally contain '/', so split on the last '/'.
	// Reject capLen-truncated idents whose suffix contains '^' (cannot appear
	// in a Matrix homeserver) so truncated localparts never leak at "users".
	if slash := strings.LastIndexByte(id, '/'); slash > 1 && slash+1 < len(id) {
		local := id[1:slash]
		host := id[slash+1:]

		if strings.IndexByte(host, '^') < 0 {
			if level.RedactChannels() {
				return "~" + config.RedactLogUser(level, local) + "/" + config.RedactLogHost(level, host)
			}

			return "~" + config.RedactLogUser(level, local) + "/" + host
		}
	}

	return config.RedactLogUser(level, id)
}

func redactComplexLogID(level config.RedactLogLevel, id string) string {
	lower := strings.ToLower(id)

	if isHardPIIUserID(id, lower) {
		if level.RedactUsers() {
			return config.RedactLogUser(level, id)
		}

		return config.RedactLogPayload(id)
	}

	if isLegacyWhatsAppPhoneGroupJID(lower) {
		if level.RedactChannels() {
			return config.RedactLogChannel(level, id)
		}

		return config.RedactLogPayload(id)
	}

	switch id[0] {
	case '@':
		return redactMatrixMXIDForLog(level, id)
	case '~':
		return redactMatrixUserIdentForLog(level, id)
	case '$':
		return redactPostIDHostForLog(level, id)
	}

	if isConsumerTeamsID(lower) {
		return config.RedactLogUser(level, id)
	}

	if (id[0] == '!' || id[0] == '#') && strings.Contains(id, ":") {
		return config.RedactLogChannel(level, id)
	}

	return id
}

// redactPostIDHostForLog preserves opaque post/thread IDs (0 allocs) and keeps
// Matrix v1/v2 homeserver domains visible at "content"/"users", pseudonymizing
// the homeserver host only at "all" (handling optional "@@" / "$" prefixes).
func redactPostIDHostForLog(level config.RedactLogLevel, postID string) string {
	if !level.RedactChannels() || postID == "" || strings.IndexByte(postID, ':') < 0 {
		return postID
	}

	local, host, ok := strings.Cut(postID, ":")
	if !ok || host == "" {
		return postID
	}

	return local + ":" + config.RedactLogHost(level, host)
}

func hasISO8601Delimiters(val string) bool {
	return val[4] == '-' && val[7] == '-' && (val[10] == 'T' || val[10] == 't') && val[13] == ':' && val[16] == ':'
}

func isSafeIRCv3TimeTailByte(c byte) bool {
	switch c {
	case '.', 'Z', 'z', '+', '-', ':':
		return true
	default:
		return c >= '0' && c <= '9'
	}
}

func isSafeIRCv3TimeTag(val string) bool {
	if len(val) < 20 || len(val) > 32 || !hasISO8601Delimiters(val) {
		return false
	}

	for _, idx := range [...]int{0, 1, 2, 3, 5, 6, 8, 9, 11, 12, 14, 15, 17, 18} {
		if val[idx] < '0' || val[idx] > '9' {
			return false
		}
	}

	for i := 19; i < len(val); i++ {
		if !isSafeIRCv3TimeTailByte(val[i]) {
			return false
		}
	}

	return true
}

func isSafeTypingTagValue(val string) bool {
	return strings.EqualFold(val, "active") || strings.EqualFold(val, "paused") || strings.EqualFold(val, "done")
}

func redactThreadOrReplyIDForLog(level config.RedactLogLevel, val string) string {
	if !level.Enabled() || val == "" {
		return val
	}

	if strings.Contains(val, `\s`) || strings.ContainsAny(val, " \t") {
		return config.RedactLogPayload(val)
	}

	if rest, hasAtAt := strings.CutPrefix(val, "@@"); hasAtAt {
		if r := redactLogID(level, rest); r != rest {
			return "@@" + r
		}

		return redactPostIDHostForLog(level, val)
	}

	if r := redactLogID(level, val); r != val {
		return r
	}

	return redactPostIDHostForLog(level, val)
}

func redactIRCv3TagValue(level config.RedactLogLevel, key, val string) string {
	if val == "" {
		return val
	}

	switch {
	case strings.EqualFold(key, "time"):
		if isSafeIRCv3TimeTag(val) {
			return val
		}

		return config.RedactLogPayload(val)
	case strings.EqualFold(key, "+typing"), strings.EqualFold(key, "+draft/typing"):
		if isSafeTypingTagValue(val) {
			return val
		}

		return config.RedactLogPayload(val)
	case strings.EqualFold(key, "+draft/reply"), strings.EqualFold(key, "+draft/thread"), strings.EqualFold(key, "+thread"):
		return redactThreadOrReplyIDForLog(level, val)
	default:
		return config.RedactLogPayload(val)
	}
}

func isSafeValuelessIRCv3Tag(key string) bool {
	return key == "" || strings.EqualFold(key, "bot") || strings.EqualFold(key, "+bot")
}

func redactIRCv3TagPart(level config.RedactLogLevel, part string) (string, string, bool) {
	key, val, hasEq := strings.Cut(part, "=")
	if !hasEq || val == "" {
		if isSafeValuelessIRCv3Tag(key) {
			return "", "", false
		}

		return "", config.RedactLogPayload(part), true
	}

	redactedVal := redactIRCv3TagValue(level, key, val)
	if redactedVal == val {
		return "", "", false
	}

	return key, redactedVal, true
}

// redactIRCv3TagsForLog redacts unknown client-only tag values and sensitive
// thread/reply IDs while leaving safe server-time and typing tags zero-alloc.
func redactIRCv3TagsForLog(level config.RedactLogLevel, rawTags string) string {
	if !level.Enabled() || !strings.HasPrefix(rawTags, "@") || len(rawTags) == 1 {
		return rawTags
	}

	var (
		b       strings.Builder
		changed bool
	)

	rest := rawTags[1:]
	pos := 1

	for {
		part, after, hasMore := strings.Cut(rest, ";")

		if key, redactedVal, mod := redactIRCv3TagPart(level, part); mod {
			if !changed {
				changed = true

				b.Grow(len(rawTags) + 24)
				b.WriteString(rawTags[:pos])
			}

			if key != "" {
				b.WriteString(key)
				b.WriteByte('=')
			}

			b.WriteString(redactedVal)
		} else if changed {
			b.WriteString(part)
		}

		if !hasMore {
			break
		}

		if changed {
			b.WriteByte(';')
		}

		pos += len(part) + 1
		rest = after
	}

	if !changed {
		return rawTags
	}

	return b.String()
}

func redactInboundTagsForLog(msg *irc.Message, level config.RedactLogLevel, owned *bool) *irc.Message {
	if msg == nil || !level.Enabled() || !strings.HasPrefix(msg.Command, "@") {
		return msg
	}

	newTags := redactIRCv3TagsForLog(level, msg.Command)
	if newTags == msg.Command {
		return msg
	}

	work := msg
	if !*owned {
		cp := *msg
		work = &cp
		*owned = true
	}

	work.Command = newTags

	return work
}

func redactOutboundTagsForLog(msg *irc.Message, level config.RedactLogLevel, owned *bool) *irc.Message {
	if msg == nil || !level.Enabled() || !strings.HasPrefix(msg.Command, "@") {
		return msg
	}

	tags, rest, hasRest := strings.Cut(msg.Command, " ")
	newTags := redactIRCv3TagsForLog(level, tags)

	if newTags == tags {
		return msg
	}

	work := msg
	if !*owned {
		cp := *msg
		work = &cp
		*owned = true
	}

	if hasRest {
		work.Command = newTags + " " + rest
	} else {
		work.Command = newTags
	}

	return work
}

func isIRCModePrefixByte(b byte) bool {
	switch b {
	case '@', '+', '%', '~', '&':
		return true
	default:
		return false
	}
}

func (u *User) redactCompositeSenderLabel(level config.RedactLogLevel, raw, target string) string {
	if idx := strings.Index(raw, "/#"); idx >= 0 {
		left := raw[:idx]
		ch := raw[idx+1:]

		return u.redactLogUserNick(level, left) + "/" + redactLogChannel(level, ch)
	}

	if isSafeLogPseudoChannel(target) {
		if left, right, ok := strings.Cut(raw, "/"); ok {
			return u.redactLogUserNick(level, left) + "/" + u.redactLogTarget(level, right)
		}
	}

	return u.redactLogUserNick(level, raw)
}

func (u *User) redactPrefixFields(level config.RedactLogLevel, nick, user, host, target string) (string, string, string, bool) {
	if !level.Enabled() || u.isSafeLogPrefixOrigin(nick, user, host) {
		return nick, user, host, false
	}

	if !level.RedactUsers() {
		newNick := redactLogID(level, nick)
		newUser := redactLogID(level, user)
		newHost := redactLogID(level, host)

		return newNick, newUser, newHost, newNick != nick || newUser != user || newHost != host
	}

	var newNick, newUser string

	if strings.Contains(nick, "/#") || (isSafeLogPseudoChannel(target) && strings.Contains(nick, "/")) {
		newNick = u.redactCompositeSenderLabel(level, nick, target)
		if user != "" {
			newUser = u.redactCompositeSenderLabel(level, user, target)
		}
	} else {
		newNick = u.redactLogUserNick(level, nick)
		if user != "" {
			newUser = config.RedactLogUser(level, user)
		}
	}

	newHost := u.redactLogHost(level, host)
	changed := newNick != nick || newUser != user || newHost != host

	return newNick, newUser, newHost, changed
}

func writePrefixString(b *strings.Builder, nick, user, host string) {
	b.WriteString(nick)

	if user != "" {
		b.WriteByte('!')
		b.WriteString(user)
	}

	if host != "" {
		b.WriteByte('@')
		b.WriteString(host)
	}
}

func formatPrefixString(nick, user, host string) string {
	var b strings.Builder

	b.Grow(len(nick) + len(user) + len(host) + 2)
	writePrefixString(&b, nick, user, host)

	return b.String()
}

func splitRawPrefix(raw string) (string, string, string) {
	bang := strings.IndexByte(raw, '!')
	at := strings.IndexByte(raw, '@')

	switch {
	case bang > 0 && at > bang:
		return raw[:bang], raw[bang+1 : at], raw[at+1:]
	case bang > 0:
		return raw[:bang], raw[bang+1:], ""
	case at > 0:
		return raw[:at], "", raw[at+1:]
	default:
		return raw, "", ""
	}
}

func (u *User) redactMessagePrefixOnly(msg *irc.Message, level config.RedactLogLevel, owned *bool) *irc.Message {
	if msg == nil || msg.Prefix == nil || !level.Enabled() {
		return msg
	}

	target := ""
	if len(msg.Params) > 0 {
		target = msg.Params[0]
	}

	newNick, newUser, newHost, changed := u.redactPrefixFields(level, msg.Name, msg.User, msg.Host, target)
	if !changed {
		return msg
	}

	work := msg
	if !*owned {
		cp := *msg
		work = &cp
		*owned = true
	}

	prefixCopy := *msg.Prefix
	prefixCopy.Name = newNick
	prefixCopy.User = newUser
	prefixCopy.Host = newHost
	work.Prefix = &prefixCopy

	return work
}

func setOwnedCommand(msg *irc.Message, owned *bool, cmd string) *irc.Message {
	work := msg
	if !*owned {
		cp := *msg
		work = &cp
		*owned = true
	}

	work.Command = cmd

	return work
}

func buildRedactedTaggedCommand(tags, nick, user, host, afterPrefix string, hasAfter bool) string {
	var b strings.Builder

	extra := 0
	if hasAfter {
		extra = 1 + len(afterPrefix)
	}

	b.Grow(len(tags) + 2 + len(nick) + len(user) + len(host) + 2 + extra)
	b.WriteString(tags)
	b.WriteString(" :")
	writePrefixString(&b, nick, user, host)

	if hasAfter {
		b.WriteByte(' ')
		b.WriteString(afterPrefix)
	}

	return b.String()
}

func (u *User) redactOutboundPrefixOwned(msg *irc.Message, level config.RedactLogLevel, owned *bool) *irc.Message {
	if msg == nil || !level.Enabled() {
		return msg
	}

	if msg.Prefix != nil {
		work := u.redactMessagePrefixOnly(msg, level, owned)
		if strings.HasPrefix(work.Command, "@") {
			work = redactOutboundTagsForLog(work, level, owned)
		}

		return work
	}

	if !strings.HasPrefix(msg.Command, "@") {
		return msg
	}

	tags, rest, hasRest := strings.Cut(msg.Command, " ")
	newTags := redactIRCv3TagsForLog(level, tags)
	tagsChanged := newTags != tags

	if !hasRest || rest == "" || rest[0] != ':' {
		if !tagsChanged {
			return msg
		}

		if hasRest {
			return setOwnedCommand(msg, owned, newTags+" "+rest)
		}

		return setOwnedCommand(msg, owned, newTags)
	}

	target := ""
	if len(msg.Params) > 0 {
		target = msg.Params[0]
	}

	rawPrefix, afterPrefix, hasAfter := strings.Cut(rest[1:], " ")
	nick, user, host := splitRawPrefix(rawPrefix)

	newNick, newUser, newHost, prefixChanged := u.redactPrefixFields(level, nick, user, host, target)
	if !tagsChanged && !prefixChanged {
		return msg
	}

	return setOwnedCommand(msg, owned, buildRedactedTaggedCommand(newTags, newNick, newUser, newHost, afterPrefix, hasAfter))
}

func (u *User) redactRawPrefixString(level config.RedactLogLevel, raw string) string {
	nick, user, host := splitRawPrefix(raw)

	newNick, newUser, newHost, changed := u.redactPrefixFields(level, nick, user, host, "")
	if !changed {
		return raw
	}

	return formatPrefixString(newNick, newUser, newHost)
}

func (u *User) redactNickListPart(level config.RedactLogLevel, part string, stripModePrefix bool) (string, string, bool) {
	if part == "" {
		return "", "", false
	}

	prefixEnd := 0
	if stripModePrefix {
		for prefixEnd < len(part) && isIRCModePrefixByte(part[prefixEnd]) {
			prefixEnd++
		}
	}

	nick := part[prefixEnd:]
	redactedNick := u.redactLogUserNick(level, nick)

	if redactedNick == nick {
		return "", "", false
	}

	return part[:prefixEnd], redactedNick, true
}

func (u *User) redactNickListSpace(level config.RedactLogLevel, list string, stripModePrefix bool) string {
	if !level.RedactUsers() || list == "" {
		return list
	}

	var (
		b       strings.Builder
		changed bool
	)

	rest := list
	pos := 0

	for {
		part, after, hasMore := strings.Cut(rest, " ")

		if modePfx, redactedNick, mod := u.redactNickListPart(level, part, stripModePrefix); mod {
			if !changed {
				changed = true

				b.Grow(len(list) + 32)
				b.WriteString(list[:pos])
			}

			b.WriteString(modePfx)
			b.WriteString(redactedNick)
		} else if changed {
			b.WriteString(part)
		}

		if !hasMore {
			break
		}

		if changed {
			b.WriteByte(' ')
		}

		pos += len(part) + 1
		rest = after
	}

	if !changed {
		return list
	}

	return b.String()
}

func redactChannelListPart(level config.RedactLogLevel, part string) (string, string, bool) {
	if part == "" {
		return "", "", false
	}

	prefixEnd := 0
	for prefixEnd < len(part) && part[prefixEnd] != '#' && isIRCModePrefixByte(part[prefixEnd]) {
		if part[prefixEnd] == '&' && (prefixEnd+1 >= len(part) || (part[prefixEnd+1] != '#' && !isIRCModePrefixByte(part[prefixEnd+1]))) {
			break
		}

		prefixEnd++
	}

	ch := part[prefixEnd:]
	redactedCh := redactLogChannel(level, ch)

	if redactedCh == ch {
		return "", "", false
	}

	return part[:prefixEnd], redactedCh, true
}

func redactChannelListSpace(level config.RedactLogLevel, list string) string {
	if !level.RedactUsers() || list == "" {
		return list
	}

	var (
		b       strings.Builder
		changed bool
	)

	rest := list
	pos := 0

	for {
		part, after, hasMore := strings.Cut(rest, " ")

		if modePfx, redactedCh, mod := redactChannelListPart(level, part); mod {
			if !changed {
				changed = true

				b.Grow(len(list) + 32)
				b.WriteString(list[:pos])
			}

			b.WriteString(modePfx)
			b.WriteString(redactedCh)
		} else if changed {
			b.WriteString(part)
		}

		if !hasMore {
			break
		}

		if changed {
			b.WriteByte(' ')
		}

		pos += len(part) + 1
		rest = after
	}

	if !changed {
		return list
	}

	return b.String()
}

func redactCommaList(raw string, fn func(string) string) string {
	if raw == "" {
		return raw
	}

	if !strings.Contains(raw, ",") {
		return fn(raw)
	}

	var (
		b       strings.Builder
		changed bool
	)

	rest := raw
	pos := 0

	for {
		part, after, hasMore := strings.Cut(rest, ",")

		redacted := fn(part)
		if redacted != part {
			if !changed {
				changed = true

				b.Grow(len(raw) + 24)
				b.WriteString(raw[:pos])
			}

			b.WriteString(redacted)
		} else if changed {
			b.WriteString(part)
		}

		if !hasMore {
			break
		}

		if changed {
			b.WriteByte(',')
		}

		pos += len(part) + 1
		rest = after
	}

	if !changed {
		return raw
	}

	return b.String()
}

func isNumericCommand(cmd string) bool {
	return len(cmd) == 3 &&
		cmd[0] >= '0' && cmd[0] <= '9' &&
		cmd[1] >= '0' && cmd[1] <= '9' &&
		cmd[2] >= '0' && cmd[2] <= '9'
}

func setRedactedParam(work **irc.Message, owned, clonedParams *bool, idx int, val string) {
	cur := *work
	if idx < 0 || idx >= len(cur.Params) || cur.Params[idx] == val {
		return
	}

	if !*owned {
		cp := *cur
		*work = &cp
		*owned = true
		cur = *work
	}

	if !*clonedParams {
		cur.Params = append([]string(nil), cur.Params...)
		*clonedParams = true
	}

	cur.Params[idx] = val
}

func setRedactedTrailing(work **irc.Message, owned *bool, val string) {
	cur := *work
	if cur.Trailing == val {
		return
	}

	if !*owned {
		cp := *cur
		*work = &cp
		*owned = true
		cur = *work
	}

	cur.Trailing = val
}

func (u *User) redactWhoisUserNumeric(work **irc.Message, owned, clonedParams *bool, level config.RedactLogLevel) {
	params := (*work).Params
	if len(params) >= 4 && params[3] == serviceName && params[2] == params[1] && isReservedServiceNick(params[1]) {
		return
	}

	if len(params) > 1 {
		setRedactedParam(work, owned, clonedParams, 1, u.redactLogUserNick(level, params[1]))
	}

	if len(params) > 2 && params[2] != "" {
		setRedactedParam(work, owned, clonedParams, 2, config.RedactLogUser(level, params[2]))
	}

	if len(params) > 3 {
		setRedactedParam(work, owned, clonedParams, 3, u.redactLogHost(level, params[3]))
	}
}

func (u *User) redactOutboundNumericIdentities(work **irc.Message, owned, clonedParams *bool, cmd string, level config.RedactLogLevel) {
	params := (*work).Params
	if len(params) > 0 {
		setRedactedParam(work, owned, clonedParams, 0, u.redactLogUserNick(level, params[0]))
	}

	switch cmd {
	case irc.RPL_WELCOME:
		if rest, ok := strings.CutPrefix((*work).Trailing, "Welcome! "); ok {
			setRedactedTrailing(work, owned, "Welcome! "+u.redactRawPrefixString(level, rest))
		}

	case irc.RPL_ISON:
		setRedactedTrailing(work, owned, u.redactNickListSpace(level, (*work).Trailing, false))

	case irc.RPL_WHOISUSER:
		u.redactWhoisUserNumeric(work, owned, clonedParams, level)

	case irc.RPL_WHOISCHANNELS:
		setRedactedParam(work, owned, clonedParams, 1, u.redactLogUserNick(level, paramAt(params, 1)))
		setRedactedTrailing(work, owned, redactChannelListSpace(level, (*work).Trailing))

	case irc.RPL_AWAY, irc.RPL_WHOISOPERATOR, irc.RPL_ENDOFWHOIS, RPL_WHOISSPECIAL, RPL_WHOISBOT,
		irc.ERR_ERRONEUSNICKNAME, irc.ERR_NICKNAMEINUSE:
		setRedactedParam(work, owned, clonedParams, 1, u.redactLogUserNick(level, paramAt(params, 1)))

	case irc.RPL_ENDOFWHO, irc.RPL_NOTOPIC, irc.RPL_TOPIC, irc.ERR_NOSUCHNICK, irc.ERR_CANNOTSENDTOCHAN, irc.ERR_CHANOPRIVSNEEDED:
		setRedactedParam(work, owned, clonedParams, 1, u.redactLogTarget(level, paramAt(params, 1)))

	case irc.RPL_WHOREPLY:
		u.redactWhoReplyNumeric(work, owned, clonedParams, level)

	case irc.RPL_NAMREPLY:
		setRedactedParam(work, owned, clonedParams, 2, redactLogChannel(level, paramAt(params, 2)))
		setRedactedTrailing(work, owned, u.redactNickListSpace(level, (*work).Trailing, true))

	case irc.RPL_ENDOFNAMES, irc.RPL_LIST, irc.RPL_CHANNELMODEIS, "329", irc.RPL_ENDOFBANLIST,
		irc.ERR_NOSUCHCHANNEL, irc.ERR_NOTONCHANNEL, irc.ERR_INVITEONLYCHAN, irc.ERR_BANNEDFROMCHAN, irc.ERR_BADCHANNELKEY:
		setRedactedParam(work, owned, clonedParams, 1, redactLogChannel(level, paramAt(params, 1)))

	case "333":
		setRedactedParam(work, owned, clonedParams, 1, redactLogChannel(level, paramAt(params, 1)))
		setRedactedParam(work, owned, clonedParams, 2, u.redactLogUserNick(level, paramAt(params, 2)))

	case irc.RPL_INVITING:
		setRedactedParam(work, owned, clonedParams, 1, u.redactLogUserNick(level, paramAt(params, 1)))
		setRedactedParam(work, owned, clonedParams, 2, redactLogChannel(level, paramAt(params, 2)))
	}
}

func paramAt(params []string, idx int) string {
	if idx < 0 || idx >= len(params) {
		return ""
	}

	return params[idx]
}

func (u *User) redactWhoReplyNumeric(work **irc.Message, owned, clonedParams *bool, level config.RedactLogLevel) {
	params := (*work).Params
	if len(params) > 1 {
		setRedactedParam(work, owned, clonedParams, 1, u.redactLogTarget(level, params[1]))
	}

	if len(params) >= 6 && params[3] == serviceName && params[2] == params[5] && isReservedServiceNick(params[5]) {
		return
	}

	if len(params) > 2 && params[2] != "" {
		setRedactedParam(work, owned, clonedParams, 2, config.RedactLogUser(level, params[2]))
	}

	if len(params) > 3 {
		setRedactedParam(work, owned, clonedParams, 3, u.redactLogHost(level, params[3]))
	}

	if len(params) > 5 {
		setRedactedParam(work, owned, clonedParams, 5, u.redactLogUserNick(level, params[5]))
	}
}

func (u *User) redactOutboundCommandIdentities(work **irc.Message, owned, clonedParams *bool, cmd string, level config.RedactLogLevel) {
	params := (*work).Params

	switch cmd {
	case "CAP":
		setRedactedParam(work, owned, clonedParams, 0, u.redactLogUserNick(level, paramAt(params, 0)))

	case irc.NICK:
		if len(params) > 0 {
			setRedactedParam(work, owned, clonedParams, 0, u.redactLogUserNick(level, params[0]))
		} else if (*work).Trailing != "" {
			setRedactedTrailing(work, owned, u.redactLogUserNick(level, (*work).Trailing))
		}

	case irc.JOIN, irc.PART, irc.TOPIC, irc.PRIVMSG, irc.NOTICE, cmdTagMsg:
		setRedactedParam(work, owned, clonedParams, 0, u.redactLogTarget(level, paramAt(params, 0)))

	case irc.INVITE:
		setRedactedParam(work, owned, clonedParams, 0, u.redactLogUserNick(level, paramAt(params, 0)))
		setRedactedParam(work, owned, clonedParams, 1, redactLogChannel(level, paramAt(params, 1)))

	case irc.KICK:
		setRedactedParam(work, owned, clonedParams, 0, redactLogChannel(level, paramAt(params, 0)))
		setRedactedParam(work, owned, clonedParams, 1, u.redactLogUserNick(level, paramAt(params, 1)))

	case irc.MODE:
		setRedactedParam(work, owned, clonedParams, 0, u.redactLogTarget(level, paramAt(params, 0)))

		for i := 2; i < len(params); i++ {
			setRedactedParam(work, owned, clonedParams, i, u.redactLogUserNick(level, params[i]))
		}
	}
}

func outboundMessageCommand(msg *irc.Message) string {
	cmd, _, _, _ := outboundMessageMeta(msg) //nolint:dogsled

	return cmd
}

func (u *User) redactOutboundIdentitiesForLog(msg *irc.Message, level config.RedactLogLevel) *irc.Message {
	return u.redactOutboundIdentitiesOwned(msg, level, false)
}

// redactOutboundContentPII handles "content"-tier redaction of IRCv3 @tags and
// hard PII (e.g. WhatsApp phone numbers/JIDs, emails) on outbound prefixes,
// targets, 001, 311, 352, and error numerics without allocating on non-PII messages.
func (u *User) redactOutboundContentPII(msg *irc.Message, level config.RedactLogLevel, owned bool) *irc.Message {
	if msg == nil || !level.Enabled() {
		return msg
	}

	cmd := strings.ToUpper(outboundMessageCommand(msg))
	work := u.redactOutboundPrefixOwned(msg, level, &owned)
	clonedParams := false

	switch cmd {
	case irc.RPL_WELCOME:
		if rest, ok := strings.CutPrefix(work.Trailing, "Welcome! "); ok {
			if redacted := u.redactRawPrefixString(level, rest); redacted != rest {
				setRedactedTrailing(&work, &owned, "Welcome! "+redacted)
			}
		}

	case irc.RPL_WHOISUSER:
		redactOutboundParamHardPII(&work, &owned, &clonedParams, level, 1, 2)

	case irc.RPL_WHOREPLY:
		redactOutboundParamHardPII(&work, &owned, &clonedParams, level, 2, 5)

	case irc.PRIVMSG, irc.NOTICE, cmdTagMsg, irc.JOIN, irc.PART, irc.TOPIC, irc.MODE:
		redactOutboundParamHardPII(&work, &owned, &clonedParams, level, 0)

	case irc.KICK, irc.INVITE:
		redactOutboundParamHardPII(&work, &owned, &clonedParams, level, 0, 1)

	case irc.ERR_NOSUCHNICK, irc.ERR_NOSUCHCHANNEL, irc.ERR_CANNOTSENDTOCHAN,
		irc.ERR_NOTONCHANNEL, irc.ERR_INVITEONLYCHAN, irc.ERR_ERRONEUSNICKNAME, irc.ERR_NICKNAMEINUSE,
		irc.RPL_AWAY, irc.RPL_TOPIC, irc.RPL_NOTOPIC:
		redactOutboundParamHardPII(&work, &owned, &clonedParams, level, 1)
	}

	return work
}

func redactOutboundParamHardPII(work **irc.Message, owned, clonedParams *bool, level config.RedactLogLevel, indices ...int) {
	params := (*work).Params
	for _, idx := range indices {
		if idx < len(params) {
			setRedactedParam(work, owned, clonedParams, idx, redactHardPIITargetForLog(level, params[idx]))
		}
	}
}

func redactHardPIISpaceList(level config.RedactLogLevel, list string) string {
	if !level.Enabled() || list == "" {
		return list
	}

	if strings.IndexByte(list, ' ') < 0 {
		return redactHardPIITargetForLog(level, list)
	}

	var (
		b       strings.Builder
		changed bool
	)

	rest := list
	pos := 0

	for {
		part, after, hasMore := strings.Cut(rest, " ")

		redacted := redactHardPIITargetForLog(level, part)
		if redacted != part {
			if !changed {
				changed = true

				b.Grow(len(list) + 32)
				b.WriteString(list[:pos])
			}

			b.WriteString(redacted)
		} else if changed {
			b.WriteString(part)
		}

		if !hasMore {
			break
		}

		if changed {
			b.WriteByte(' ')
		}

		pos += len(part) + 1
		rest = after
	}

	if !changed {
		return list
	}

	return b.String()
}

func redactInboundContentPII(msg *irc.Message, level config.RedactLogLevel, owned *bool, trailingRedacted bool) *irc.Message {
	if msg == nil || !level.Enabled() {
		return msg
	}

	cmd, params, offset := unwrapIncomingCommandOffset(msg)
	if cmd == "" {
		return msg
	}

	work := msg
	clonedParams := false

	switch cmd {
	case irc.PRIVMSG, irc.NOTICE, irc.TOPIC, irc.JOIN, irc.PART, irc.NAMES, irc.LIST, cmdTagMsg,
		irc.WHO, irc.MODE, irc.NICK, irc.USER, irc.INVITE, irc.KICK,
		irc.WHOIS, cmdWhowas, cmdUserhost, cmdMonitor, irc.ISON:
		redactItem := func(s string) string { return redactHardPIITargetForLog(level, s) }

		for i, p := range params {
			if i == 0 && cmd == cmdMonitor && len(p) <= 1 {
				continue
			}

			setRedactedParam(&work, owned, &clonedParams, offset+i, redactCommaList(p, redactItem))
		}

		if !trailingRedacted && work.Trailing != "" {
			if cmd == irc.ISON || cmd == cmdWhowas || cmd == cmdUserhost {
				setRedactedTrailing(&work, owned, redactHardPIISpaceList(level, work.Trailing))
			} else {
				setRedactedTrailing(&work, owned, redactCommaList(work.Trailing, redactItem))
			}
		}
	}

	return work
}

func (u *User) redactOutboundIdentitiesOwned(msg *irc.Message, level config.RedactLogLevel, owned bool) *irc.Message {
	if msg == nil || !level.RedactUsers() {
		return msg
	}

	cmd := strings.ToUpper(outboundMessageCommand(msg))
	work := u.redactOutboundPrefixOwned(msg, level, &owned)
	clonedParams := false

	if isNumericCommand(cmd) {
		u.redactOutboundNumericIdentities(&work, &owned, &clonedParams, cmd, level)
	} else {
		u.redactOutboundCommandIdentities(&work, &owned, &clonedParams, cmd, level)
	}

	return work
}

func (u *User) redactInboundUserCommand(work **irc.Message, owned, clonedParams *bool, offset int, params []string, level config.RedactLogLevel) {
	if len(params) == 0 {
		return
	}

	rawUser := params[0]
	if rawUser != "" {
		setRedactedParam(work, owned, clonedParams, offset, config.RedactLogUser(level, rawUser))
	}

	// Many IRC clients (irssi, WeeChat, HexChat) send `USER <user> <user> <server> :<real>`.
	// Redact params[1] as a user identifier when it echoes params[0] or is a bare non-host
	// token (excluding RFC numeric modes "0"/"8"/"*"), otherwise treat it as a host at "all".
	if len(params) > 1 {
		p1 := params[1]
		if p1 != "" && p1 != "0" && p1 != "8" && p1 != "*" {
			if strings.EqualFold(p1, rawUser) || (!strings.EqualFold(p1, "localhost") && !strings.ContainsAny(p1, ".:")) {
				setRedactedParam(work, owned, clonedParams, offset+1, config.RedactLogUser(level, p1))
			} else {
				setRedactedParam(work, owned, clonedParams, offset+1, u.redactLogHost(level, p1))
			}
		}
	}

	if len(params) > 2 {
		p2 := params[2]
		if p2 != "" && p2 != "*" && p2 != "0" {
			setRedactedParam(work, owned, clonedParams, offset+2, u.redactLogHost(level, p2))
		}
	}
}

func (u *User) redactInboundListOrSingle(work **irc.Message, owned, clonedParams *bool, offset int, params []string, fn func(string) string, trailingRedacted bool) {
	if len(params) > 0 {
		setRedactedParam(work, owned, clonedParams, offset, redactCommaList(params[0], fn))

		if !trailingRedacted && (*work).Trailing != "" {
			setRedactedTrailing(work, owned, config.RedactLogPayload((*work).Trailing))
		}

		return
	}

	if !trailingRedacted && (*work).Trailing != "" {
		if strings.ContainsAny((*work).Trailing, " \t") {
			setRedactedTrailing(work, owned, config.RedactLogPayload((*work).Trailing))

			return
		}

		setRedactedTrailing(work, owned, redactCommaList((*work).Trailing, fn))
	}
}

func (u *User) redactInboundIdentitiesForLog(msg *irc.Message, level config.RedactLogLevel) *irc.Message {
	return u.redactInboundIdentitiesWithState(msg, level, false, false, false)
}

func (u *User) redactInboundIdentitiesWithState(msg *irc.Message, level config.RedactLogLevel, owned, trailingRedacted, fromContentPass bool) *irc.Message {
	if msg == nil || !level.RedactUsers() {
		return msg
	}

	work := msg
	if strings.HasPrefix(work.Command, "@") {
		work = redactInboundTagsForLog(work, level, &owned)
	}

	work = u.redactMessagePrefixOnly(work, level, &owned)
	clonedParams := false

	cmd, params, offset := unwrapIncomingCommandOffset(work)
	if cmd == "" {
		return work
	}

	u.redactInboundCommandIdentities(&work, &owned, &clonedParams, cmd, params, offset, level, trailingRedacted, fromContentPass)

	return work
}

func (u *User) redactInboundCommandIdentities(work **irc.Message, owned, clonedParams *bool, cmd string, params []string, offset int, level config.RedactLogLevel, trailingRedacted, fromContentPass bool) {
	redactTarget := func(t string) string { return u.redactLogTarget(level, t) }
	redactChan := func(ch string) string { return redactLogChannel(level, ch) }
	redactNick := func(n string) string { return u.redactLogUserNick(level, n) }

	switch cmd {
	case irc.PRIVMSG, irc.NOTICE:
		setRedactedParam(work, owned, clonedParams, offset, redactCommaList(paramAt(params, 0), redactTarget))

	case cmdTagMsg:
		u.redactInboundTagMsg(work, owned, clonedParams, offset, params, level, trailingRedacted, fromContentPass)

	case irc.JOIN, irc.PART:
		u.redactInboundListOrSingle(work, owned, clonedParams, offset, params, redactChan, trailingRedacted)

	case irc.NAMES, irc.LIST:
		u.redactInboundNamesOrList(work, owned, clonedParams, offset, params, redactChan, level, trailingRedacted)

	case irc.TOPIC:
		setRedactedParam(work, owned, clonedParams, offset, u.redactLogTarget(level, paramAt(params, 0)))

	case irc.WHO:
		u.redactInboundWho(work, owned, clonedParams, offset, params, level)

	case irc.MODE:
		u.redactInboundMode(work, owned, clonedParams, offset, params, level)

	case irc.NICK:
		u.redactInboundNick(work, owned, clonedParams, offset, params, redactNick, trailingRedacted)

	case irc.USER:
		u.redactInboundUserCommand(work, owned, clonedParams, offset, params, level)

	case irc.INVITE:
		u.redactInboundInvite(work, owned, clonedParams, offset, params, level)

	case irc.KICK:
		u.redactInboundKick(work, owned, clonedParams, offset, params, level, trailingRedacted)

	default:
		u.redactInboundQueryCommandIdentities(work, owned, clonedParams, cmd, params, offset, level, redactNick)
	}
}

func (u *User) redactInboundQueryCommandIdentities(work **irc.Message, owned, clonedParams *bool, cmd string, params []string, offset int, level config.RedactLogLevel, redactNick func(string) string) {
	switch cmd {
	case irc.WHOIS:
		u.redactInboundWhois(work, owned, clonedParams, offset, params, level)

	case cmdWhowas, cmdUserhost:
		u.redactInboundNickListCmd(work, owned, clonedParams, offset, params, redactNick, level)

	case cmdMonitor:
		u.redactInboundMonitor(work, owned, clonedParams, offset, params, redactNick)

	case irc.ISON:
		u.redactInboundIson(work, owned, clonedParams, offset, params, level)
	}
}

func (u *User) redactInboundNamesOrList(work **irc.Message, owned, clonedParams *bool, offset int, params []string, redactChan func(string) string, level config.RedactLogLevel, trailingRedacted bool) {
	u.redactInboundListOrSingle(work, owned, clonedParams, offset, params, redactChan, trailingRedacted)

	for i := 1; i < len(params); i++ {
		setRedactedParam(work, owned, clonedParams, offset+i, u.redactLogHost(level, params[i]))
	}
}

func (u *User) redactInboundNickListCmd(work **irc.Message, owned, clonedParams *bool, offset int, params []string, redactNick func(string) string, level config.RedactLogLevel) {
	for i, p := range params {
		setRedactedParam(work, owned, clonedParams, offset+i, redactCommaList(p, redactNick))
	}

	if (*work).Trailing != "" {
		setRedactedTrailing(work, owned, u.redactNickListSpace(level, (*work).Trailing, false))
	}
}

func (u *User) redactInboundMonitor(work **irc.Message, owned, clonedParams *bool, offset int, params []string, redactNick func(string) string) {
	if len(params) > 0 && len(params[0]) > 1 {
		setRedactedParam(work, owned, clonedParams, offset, redactCommaList(params[0], redactNick))
	}

	for i := 1; i < len(params); i++ {
		setRedactedParam(work, owned, clonedParams, offset+i, redactCommaList(params[i], redactNick))
	}

	if (*work).Trailing != "" {
		setRedactedTrailing(work, owned, redactCommaList((*work).Trailing, redactNick))
	}
}

func (u *User) redactInboundNick(work **irc.Message, owned, clonedParams *bool, offset int, params []string, redactNick func(string) string, trailingRedacted bool) {
	u.redactInboundListOrSingle(work, owned, clonedParams, offset, params, redactNick, trailingRedacted)

	for i := 1; i < len(params); i++ {
		setRedactedParam(work, owned, clonedParams, offset+i, config.RedactLogPayload(params[i]))
	}
}

func (u *User) redactInboundTagMsg(work **irc.Message, owned, clonedParams *bool, offset int, params []string, level config.RedactLogLevel, trailingRedacted, fromContentPass bool) {
	redactTarget := func(t string) string { return u.redactLogTarget(level, t) }

	if len(params) == 0 {
		if !trailingRedacted && (*work).Trailing != "" {
			setRedactedTrailing(work, owned, redactCommaList((*work).Trailing, redactTarget))
		}

		return
	}

	setRedactedParam(work, owned, clonedParams, offset, redactCommaList(params[0], redactTarget))

	if fromContentPass {
		return
	}

	if len(params) > 1 {
		setRedactedParam(work, owned, clonedParams, offset+1, redactThreadOrReplyIDForLog(level, params[1]))
	}

	for i := 2; i < len(params); i++ {
		setRedactedParam(work, owned, clonedParams, offset+i, config.RedactLogPayload(params[i]))
	}

	if !trailingRedacted && (*work).Trailing != "" {
		setRedactedTrailing(work, owned, config.RedactLogPayload((*work).Trailing))
	}
}

func (u *User) redactInboundWho(work **irc.Message, owned, clonedParams *bool, offset int, params []string, level config.RedactLogLevel) {
	if len(params) == 0 {
		if (*work).Trailing != "" {
			if strings.ContainsAny((*work).Trailing, " \t") {
				setRedactedTrailing(work, owned, config.RedactLogPayload((*work).Trailing))

				return
			}

			setRedactedTrailing(work, owned, u.redactLogTarget(level, (*work).Trailing))
		}

		return
	}

	setRedactedParam(work, owned, clonedParams, offset, u.redactLogTarget(level, params[0]))

	for i := 1; i < len(params); i++ {
		if params[i] != "o" {
			setRedactedParam(work, owned, clonedParams, offset+i, config.RedactLogPayload(params[i]))
		}
	}

	if (*work).Trailing != "" && (*work).Trailing != "o" {
		setRedactedTrailing(work, owned, config.RedactLogPayload((*work).Trailing))
	}
}

func (u *User) redactInboundInvite(work **irc.Message, owned, clonedParams *bool, offset int, params []string, level config.RedactLogLevel) {
	switch len(params) {
	case 0:
		if (*work).Trailing != "" {
			if strings.ContainsAny((*work).Trailing, " \t") {
				setRedactedTrailing(work, owned, config.RedactLogPayload((*work).Trailing))

				return
			}

			setRedactedTrailing(work, owned, u.redactLogUserNick(level, (*work).Trailing))
		}
	case 1:
		setRedactedParam(work, owned, clonedParams, offset, u.redactLogUserNick(level, params[0]))

		if (*work).Trailing != "" {
			if strings.ContainsAny((*work).Trailing, " \t") {
				setRedactedTrailing(work, owned, config.RedactLogPayload((*work).Trailing))

				return
			}

			setRedactedTrailing(work, owned, redactLogChannel(level, (*work).Trailing))
		}
	default:
		setRedactedParam(work, owned, clonedParams, offset, u.redactLogUserNick(level, params[0]))
		setRedactedParam(work, owned, clonedParams, offset+1, redactLogChannel(level, params[1]))

		for i := 2; i < len(params); i++ {
			setRedactedParam(work, owned, clonedParams, offset+i, config.RedactLogPayload(params[i]))
		}

		if (*work).Trailing != "" {
			setRedactedTrailing(work, owned, config.RedactLogPayload((*work).Trailing))
		}
	}
}

func (u *User) redactInboundKick(work **irc.Message, owned, clonedParams *bool, offset int, params []string, level config.RedactLogLevel, trailingRedacted bool) {
	redactNick := func(n string) string { return u.redactLogUserNick(level, n) }

	if len(params) == 0 {
		if !trailingRedacted && (*work).Trailing != "" {
			setRedactedTrailing(work, owned, redactLogChannel(level, (*work).Trailing))
		}

		return
	}

	setRedactedParam(work, owned, clonedParams, offset, redactLogChannel(level, params[0]))

	if len(params) > 1 {
		setRedactedParam(work, owned, clonedParams, offset+1, redactCommaList(params[1], redactNick))
	}
}

func isSimpleModeFlag(s string) bool {
	if len(s) < 2 || (s[0] != '+' && s[0] != '-') {
		return false
	}

	for i := 1; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}

	return true
}

func (u *User) redactInboundMode(work **irc.Message, owned, clonedParams *bool, offset int, params []string, level config.RedactLogLevel) {
	redactTarget := func(t string) string { return u.redactLogTarget(level, t) }

	if len(params) == 0 {
		if (*work).Trailing != "" {
			if strings.ContainsAny((*work).Trailing, " \t") {
				setRedactedTrailing(work, owned, config.RedactLogPayload((*work).Trailing))

				return
			}

			setRedactedTrailing(work, owned, redactCommaList((*work).Trailing, redactTarget))
		}

		return
	}

	setRedactedParam(work, owned, clonedParams, offset, redactCommaList(params[0], redactTarget))

	if len(params) > 1 && len(params[1]) > 1 && !isSimpleModeFlag(params[1]) {
		setRedactedParam(work, owned, clonedParams, offset+1, config.RedactLogPayload(params[1]))
	}

	for i := 2; i < len(params); i++ {
		setRedactedParam(work, owned, clonedParams, offset+i, u.redactLogUserNick(level, params[i]))
	}

	if (*work).Trailing != "" {
		if len(params) >= 2 {
			setRedactedTrailing(work, owned, u.redactLogUserNick(level, (*work).Trailing))
		} else if !isSimpleModeFlag((*work).Trailing) {
			setRedactedTrailing(work, owned, config.RedactLogPayload((*work).Trailing))
		}
	}
}

func (u *User) redactInboundIson(work **irc.Message, owned, clonedParams *bool, offset int, params []string, level config.RedactLogLevel) {
	for i, p := range params {
		setRedactedParam(work, owned, clonedParams, offset+i, u.redactLogUserNick(level, p))
	}

	if (*work).Trailing != "" {
		setRedactedTrailing(work, owned, u.redactNickListSpace(level, (*work).Trailing, false))
	}
}

func (u *User) redactInboundWhois(work **irc.Message, owned, clonedParams *bool, offset int, params []string, level config.RedactLogLevel) {
	redactNick := func(n string) string { return u.redactLogUserNick(level, n) }

	if len(params) == 0 {
		if (*work).Trailing != "" {
			setRedactedTrailing(work, owned, redactCommaList((*work).Trailing, redactNick))
		}

		return
	}

	if len(params) == 1 && (*work).Trailing == "" {
		setRedactedParam(work, owned, clonedParams, offset, redactCommaList(params[0], redactNick))

		return
	}

	// Two-param or param+trailing form: WHOIS <target/server> <nickmask[,nickmask...]>
	setRedactedParam(work, owned, clonedParams, offset, u.redactLogTarget(level, params[0]))

	for i := 1; i < len(params); i++ {
		setRedactedParam(work, owned, clonedParams, offset+i, redactCommaList(params[i], redactNick))
	}

	if (*work).Trailing != "" {
		setRedactedTrailing(work, owned, redactCommaList((*work).Trailing, redactNick))
	}
}

func isLowerAlnum(s string) bool {
	if s == "" {
		return false
	}

	for i := range len(s) {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}

	return true
}

func isLowerHex(s string) bool {
	if s == "" {
		return false
	}

	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

func isOpaqueMattermostDMOrGMName(name string) bool {
	if left, right, ok := strings.Cut(name, "__"); ok && len(left) == 26 && len(right) == 26 {
		return isLowerAlnum(left) && isLowerAlnum(right)
	}

	return len(name) == 40 && isLowerHex(name)
}

func redactDMNameForLog(level config.RedactLogLevel, name, id string) string {
	if !level.Enabled() || name == "" {
		return name
	}

	if name == id || isOpaqueMattermostDMOrGMName(name) {
		return redactLogID(level, name)
	}

	if level.RedactUsers() {
		return config.RedactLogUser(level, name)
	}

	if strings.ContainsAny(name, " \t") {
		return config.RedactLogPayload(name)
	}

	return redactLogID(level, name)
}

func redactDMDisplayNameForLog(level config.RedactLogLevel, displayName string) string {
	if displayName == "" {
		return ""
	}

	if level.RedactUsers() {
		return config.RedactLogUser(level, displayName)
	}

	return config.RedactLogPayload(displayName)
}

func formatChannelInfoForLog(level config.RedactLogLevel, ch *bridge.ChannelInfo) string {
	if !level.Enabled() || ch == nil {
		return fmt.Sprintf("%#v", ch)
	}

	id := redactLogID(level, ch.ID)
	teamID := redactLogID(level, ch.TeamID)
	name := redactLogChannel(level, ch.Name)
	displayName := redactLogChannel(level, ch.DisplayName)

	if ch.DM {
		name = redactDMNameForLog(level, ch.Name, ch.ID)
		displayName = redactDMDisplayNameForLog(level, ch.DisplayName)
	} else if isParticipantNamedGMChannel(ch.Name) || (ch.TeamID == "" && isOpaqueMattermostDMOrGMName(ch.Name)) {
		displayName = redactDMDisplayNameForLog(level, ch.DisplayName)
	}

	return fmt.Sprintf("&bridge.ChannelInfo{Name:%q, ID:%q, TeamID:%q, DM:%t, Private:%t, DisplayName:%q, LastPostAt:%d, DeleteAt:%d}",
		name, id, teamID, ch.DM, ch.Private, displayName, ch.LastPostAt, ch.DeleteAt)
}

func redactBucketNameForLog(level config.RedactLogLevel, bucket string) string {
	if !level.RedactUsers() || bucket == "" {
		return bucket
	}

	proto, rest, ok := strings.Cut(bucket, ":")
	if !ok {
		return config.RedactLogUser(level, bucket)
	}

	return proto + ":" + config.RedactLogUser(level, rest)
}

func redactStringSliceForLog(level config.RedactLogLevel, items []string, fn func(config.RedactLogLevel, string) string) []string {
	if len(items) == 0 {
		return items
	}

	var out []string

	for i, item := range items {
		redacted := fn(level, item)
		if redacted == item {
			continue
		}

		if out == nil {
			out = append([]string(nil), items...)
		}

		out[i] = redacted
	}

	if out == nil {
		return items
	}

	return out
}

func (u *User) redactTypingCmdForLog(level config.RedactLogLevel, rawCmd string) string {
	if !level.Enabled() || rawCmd == "" {
		return rawCmd
	}

	tags, rest, ok := strings.Cut(rawCmd, " ")
	newTags := redactIRCv3TagsForLog(level, tags)
	tagsChanged := newTags != tags

	if !ok || rest == "" || rest[0] != ':' {
		if !tagsChanged {
			return rawCmd
		}

		if ok {
			return newTags + " " + rest
		}

		return newTags
	}

	rawPrefix, afterPrefix, hasAfter := strings.Cut(rest[1:], " ")
	redactedPrefix := u.redactRawPrefixString(level, rawPrefix)

	if !tagsChanged && redactedPrefix == rawPrefix {
		return rawCmd
	}

	var b strings.Builder

	extra := 0
	if hasAfter {
		extra = 1 + len(afterPrefix)
	}

	b.Grow(len(newTags) + 2 + len(redactedPrefix) + extra)
	b.WriteString(newTags)
	b.WriteString(" :")
	b.WriteString(redactedPrefix)

	if hasAfter {
		b.WriteByte(' ')
		b.WriteString(afterPrefix)
	}

	return b.String()
}

func (u *User) redactLoginFieldForLog(level config.RedactLogLevel, raw string, isHost bool) string {
	if !level.Enabled() || raw == "" {
		return raw
	}

	if strings.Contains(raw, "://") {
		return config.RedactLogURLHost(level, raw)
	}

	if isHost {
		if level.RedactChannels() {
			return u.redactLogHost(level, raw)
		}
	} else if level.RedactChannels() {
		return config.RedactLogTeam(level, raw)
	}

	return redactLogID(level, raw)
}

func (u *User) redactAIContextLabelForLog(level config.RedactLogLevel, label string) string {
	if !level.Enabled() || label == "" {
		return label
	}

	if threadID, ok := strings.CutPrefix(label, "thread "); ok {
		return "thread " + redactPostIDHostForLog(level, threadID)
	}

	if user, ok := strings.CutPrefix(label, "@"); ok {
		if level.RedactUsers() {
			return "@" + u.redactLogUserNick(level, user)
		}

		return "@" + redactLogID(level, user)
	}

	return u.redactLogTarget(level, label)
}
