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
	if u != nil && u.Srv != nil {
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
	if nick == "" {
		return true
	}

	srvName := u.serverName()
	isSrv := srvName != "" && nick == srvName

	if user == "" && host == "" {
		if isSrv || isKnownProtocolServerName(nick) || isReservedServiceNick(nick) {
			return true
		}

		return u != nil && nick == u.protocolServerName()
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

func redactLogChannel(level config.RedactLogLevel, ch string) string {
	if !level.RedactChannels() || ch == "" || ch == "*" || ch == "0" || isSafeLogPseudoChannel(ch) {
		return ch
	}

	return config.RedactLogChannel(level, ch)
}

func (u *User) redactLogHost(level config.RedactLogLevel, host string) string {
	if !level.RedactChannels() || u.isSafeLogHost(host) {
		return host
	}

	return config.RedactLogHost(level, host)
}

func (u *User) redactLogTarget(level config.RedactLogLevel, target string) string {
	if !level.RedactUsers() || target == "" || target == "*" || target == "0" || isSafeLogPseudoChannel(target) {
		return target
	}

	if isChannelTarget(target) || strings.HasPrefix(target, "!") {
		return redactLogChannel(level, target)
	}

	return u.redactLogUserNick(level, target)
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
	case "lid", "g.us", "thread.tacv2", "thread.v2", "unq.gbl.spaces":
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
// JIDs, emails, Matrix MXIDs/room IDs, and consumer Teams MRIs).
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

	lower := strings.ToLower(id)

	if isWhatsAppPhoneJID(lower) || isEmailLikeID(id, lower) {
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

	if id[0] == '@' || isConsumerTeamsID(lower) {
		return config.RedactLogUser(level, id)
	}

	if id[0] == '!' && strings.Contains(id, ":") {
		return config.RedactLogChannel(level, id)
	}

	return id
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
	if left, right, ok := strings.Cut(raw, "/#"); ok {
		return u.redactLogUserNick(level, left) + "/" + redactLogChannel(level, "#"+right)
	}

	if isSafeLogPseudoChannel(target) {
		if left, right, ok := strings.Cut(raw, "/"); ok {
			return u.redactLogUserNick(level, left) + "/" + u.redactLogTarget(level, right)
		}
	}

	return u.redactLogUserNick(level, raw)
}

func (u *User) redactPrefixFields(level config.RedactLogLevel, nick, user, host, target string) (string, string, string, bool) {
	if !level.RedactUsers() || u.isSafeLogPrefixOrigin(nick, user, host) {
		return nick, user, host, false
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

func formatPrefixString(nick, user, host string) string {
	var b strings.Builder

	b.Grow(len(nick) + len(user) + len(host) + 2)
	b.WriteString(nick)

	if user != "" {
		b.WriteByte('!')
		b.WriteString(user)
	}

	if host != "" {
		b.WriteByte('@')
		b.WriteString(host)
	}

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

func (u *User) redactOutboundPrefix(msg *irc.Message, level config.RedactLogLevel) *irc.Message {
	if msg == nil || !level.RedactUsers() {
		return msg
	}

	target := ""
	if len(msg.Params) > 0 {
		target = msg.Params[0]
	}

	if msg.Prefix != nil {
		newNick, newUser, newHost, changed := u.redactPrefixFields(level, msg.Name, msg.User, msg.Host, target)
		if !changed {
			return msg
		}

		redacted := *msg
		prefixCopy := *msg.Prefix
		prefixCopy.Name = newNick
		prefixCopy.User = newUser
		prefixCopy.Host = newHost
		redacted.Prefix = &prefixCopy

		return &redacted
	}

	if !strings.HasPrefix(msg.Command, "@") {
		return msg
	}

	tags, rest, ok := strings.Cut(msg.Command, " ")
	if !ok || rest == "" || rest[0] != ':' {
		return msg
	}

	rawPrefix, afterPrefix, hasAfter := strings.Cut(rest[1:], " ")
	nick, user, host := splitRawPrefix(rawPrefix)

	newNick, newUser, newHost, changed := u.redactPrefixFields(level, nick, user, host, target)
	if !changed {
		return msg
	}

	rebuilt := tags + " :" + formatPrefixString(newNick, newUser, newHost)
	if hasAfter {
		rebuilt += " " + afterPrefix
	}

	redacted := *msg
	redacted.Command = rebuilt

	return &redacted
}

func (u *User) redactRawPrefixString(level config.RedactLogLevel, raw string) string {
	nick, user, host := splitRawPrefix(raw)

	newNick, newUser, newHost, changed := u.redactPrefixFields(level, nick, user, host, "")
	if !changed {
		return raw
	}

	return formatPrefixString(newNick, newUser, newHost)
}

func (u *User) redactNickListSpace(level config.RedactLogLevel, list string, stripModePrefix bool) string {
	if !level.RedactUsers() || list == "" {
		return list
	}

	parts := strings.Split(list, " ")
	changed := false

	for i, part := range parts {
		if part == "" {
			continue
		}

		prefixEnd := 0
		if stripModePrefix {
			for prefixEnd < len(part) && isIRCModePrefixByte(part[prefixEnd]) {
				prefixEnd++
			}
		}

		nick := part[prefixEnd:]
		redactedNick := u.redactLogUserNick(level, nick)

		if redactedNick != nick {
			parts[i] = part[:prefixEnd] + redactedNick
			changed = true
		}
	}

	if !changed {
		return list
	}

	return strings.Join(parts, " ")
}

func redactChannelListSpace(level config.RedactLogLevel, list string) string {
	if !level.RedactChannels() || list == "" {
		return list
	}

	parts := strings.Split(list, " ")
	changed := false

	for i, part := range parts {
		if part == "" {
			continue
		}

		prefixEnd := 0
		for prefixEnd < len(part) && part[prefixEnd] != '#' && part[prefixEnd] != '&' && isIRCModePrefixByte(part[prefixEnd]) {
			prefixEnd++
		}

		ch := part[prefixEnd:]
		redactedCh := redactLogChannel(level, ch)

		if redactedCh != ch {
			parts[i] = part[:prefixEnd] + redactedCh
			changed = true
		}
	}

	if !changed {
		return list
	}

	return strings.Join(parts, " ")
}

func redactCommaList(raw string, fn func(string) string) string {
	if raw == "" {
		return raw
	}

	if !strings.Contains(raw, ",") {
		return fn(raw)
	}

	parts := strings.Split(raw, ",")
	changed := false

	for i, part := range parts {
		redacted := fn(part)
		if redacted != part {
			parts[i] = redacted
			changed = true
		}
	}

	if !changed {
		return raw
	}

	return strings.Join(parts, ",")
}

func isNumericCommand(cmd string) bool {
	return len(cmd) == 3 &&
		cmd[0] >= '0' && cmd[0] <= '9' &&
		cmd[1] >= '0' && cmd[1] <= '9' &&
		cmd[2] >= '0' && cmd[2] <= '9'
}

func setRedactedParam(orig *irc.Message, work **irc.Message, clonedParams *bool, idx int, val string) {
	cur := *work
	if idx < 0 || idx >= len(cur.Params) || cur.Params[idx] == val {
		return
	}

	if cur == orig {
		cp := *orig
		*work = &cp
		cur = *work
	}

	if !*clonedParams {
		cur.Params = append([]string(nil), cur.Params...)
		*clonedParams = true
	}

	cur.Params[idx] = val
}

func setRedactedTrailing(orig *irc.Message, work **irc.Message, val string) {
	cur := *work
	if cur.Trailing == val {
		return
	}

	if cur == orig {
		cp := *orig
		*work = &cp
		cur = *work
	}

	cur.Trailing = val
}

func (u *User) redactWhoisUserNumeric(orig *irc.Message, work **irc.Message, clonedParams *bool, level config.RedactLogLevel) {
	params := (*work).Params
	if len(params) >= 4 && params[3] == serviceName && params[2] == params[1] && isReservedServiceNick(params[1]) {
		return
	}

	if len(params) > 1 {
		setRedactedParam(orig, work, clonedParams, 1, u.redactLogUserNick(level, params[1]))
	}

	if len(params) > 2 && params[2] != "" {
		setRedactedParam(orig, work, clonedParams, 2, config.RedactLogUser(level, params[2]))
	}

	if len(params) > 3 {
		setRedactedParam(orig, work, clonedParams, 3, u.redactLogHost(level, params[3]))
	}
}

func (u *User) redactOutboundNumericIdentities(orig *irc.Message, work **irc.Message, clonedParams *bool, cmd string, level config.RedactLogLevel) {
	params := (*work).Params
	if len(params) > 0 {
		setRedactedParam(orig, work, clonedParams, 0, u.redactLogUserNick(level, params[0]))
	}

	switch cmd {
	case irc.RPL_WELCOME:
		if rest, ok := strings.CutPrefix((*work).Trailing, "Welcome! "); ok {
			setRedactedTrailing(orig, work, "Welcome! "+u.redactRawPrefixString(level, rest))
		}

	case irc.RPL_ISON:
		setRedactedTrailing(orig, work, u.redactNickListSpace(level, (*work).Trailing, false))

	case irc.RPL_WHOISUSER:
		u.redactWhoisUserNumeric(orig, work, clonedParams, level)

	case irc.RPL_WHOISCHANNELS:
		setRedactedParam(orig, work, clonedParams, 1, u.redactLogUserNick(level, paramAt(params, 1)))
		setRedactedTrailing(orig, work, redactChannelListSpace(level, (*work).Trailing))

	case irc.RPL_AWAY, irc.RPL_WHOISOPERATOR, irc.RPL_ENDOFWHOIS, RPL_WHOISSPECIAL, RPL_WHOISBOT,
		irc.ERR_ERRONEUSNICKNAME, irc.ERR_NICKNAMEINUSE:
		setRedactedParam(orig, work, clonedParams, 1, u.redactLogUserNick(level, paramAt(params, 1)))

	case irc.RPL_ENDOFWHO, irc.RPL_NOTOPIC, irc.RPL_TOPIC, irc.ERR_NOSUCHNICK, irc.ERR_CANNOTSENDTOCHAN, irc.ERR_CHANOPRIVSNEEDED:
		setRedactedParam(orig, work, clonedParams, 1, u.redactLogTarget(level, paramAt(params, 1)))

	case irc.RPL_WHOREPLY:
		u.redactWhoReplyNumeric(orig, work, clonedParams, level)

	case irc.RPL_NAMREPLY:
		setRedactedParam(orig, work, clonedParams, 2, redactLogChannel(level, paramAt(params, 2)))
		setRedactedTrailing(orig, work, u.redactNickListSpace(level, (*work).Trailing, true))

	case irc.RPL_ENDOFNAMES, irc.RPL_LIST, irc.RPL_CHANNELMODEIS, "329", irc.RPL_ENDOFBANLIST,
		irc.ERR_NOSUCHCHANNEL, irc.ERR_NOTONCHANNEL, irc.ERR_INVITEONLYCHAN, irc.ERR_BANNEDFROMCHAN, irc.ERR_BADCHANNELKEY:
		setRedactedParam(orig, work, clonedParams, 1, redactLogChannel(level, paramAt(params, 1)))

	case "333":
		setRedactedParam(orig, work, clonedParams, 1, redactLogChannel(level, paramAt(params, 1)))
		setRedactedParam(orig, work, clonedParams, 2, u.redactLogUserNick(level, paramAt(params, 2)))

	case irc.RPL_INVITING:
		setRedactedParam(orig, work, clonedParams, 1, u.redactLogUserNick(level, paramAt(params, 1)))
		setRedactedParam(orig, work, clonedParams, 2, redactLogChannel(level, paramAt(params, 2)))
	}
}

func paramAt(params []string, idx int) string {
	if idx < 0 || idx >= len(params) {
		return ""
	}

	return params[idx]
}

func (u *User) redactWhoReplyNumeric(orig *irc.Message, work **irc.Message, clonedParams *bool, level config.RedactLogLevel) {
	params := (*work).Params
	if len(params) > 1 {
		setRedactedParam(orig, work, clonedParams, 1, u.redactLogTarget(level, params[1]))
	}

	if len(params) >= 6 && params[3] == serviceName && params[2] == params[5] && isReservedServiceNick(params[5]) {
		return
	}

	if len(params) > 2 && params[2] != "" {
		setRedactedParam(orig, work, clonedParams, 2, config.RedactLogUser(level, params[2]))
	}

	if len(params) > 3 {
		setRedactedParam(orig, work, clonedParams, 3, u.redactLogHost(level, params[3]))
	}

	if len(params) > 5 {
		setRedactedParam(orig, work, clonedParams, 5, u.redactLogUserNick(level, params[5]))
	}
}

func (u *User) redactOutboundCommandIdentities(orig *irc.Message, work **irc.Message, clonedParams *bool, cmd string, level config.RedactLogLevel) {
	params := (*work).Params

	switch cmd {
	case "CAP":
		setRedactedParam(orig, work, clonedParams, 0, u.redactLogUserNick(level, paramAt(params, 0)))

	case irc.NICK:
		if len(params) > 0 {
			setRedactedParam(orig, work, clonedParams, 0, u.redactLogUserNick(level, params[0]))
		} else if (*work).Trailing != "" {
			setRedactedTrailing(orig, work, u.redactLogUserNick(level, (*work).Trailing))
		}

	case irc.JOIN, irc.PART, irc.TOPIC, irc.PRIVMSG, irc.NOTICE, cmdTagMsg:
		setRedactedParam(orig, work, clonedParams, 0, u.redactLogTarget(level, paramAt(params, 0)))

	case irc.INVITE:
		setRedactedParam(orig, work, clonedParams, 0, u.redactLogUserNick(level, paramAt(params, 0)))
		setRedactedParam(orig, work, clonedParams, 1, redactLogChannel(level, paramAt(params, 1)))

	case irc.KICK:
		setRedactedParam(orig, work, clonedParams, 0, redactLogChannel(level, paramAt(params, 0)))
		setRedactedParam(orig, work, clonedParams, 1, u.redactLogUserNick(level, paramAt(params, 1)))

	case irc.MODE:
		setRedactedParam(orig, work, clonedParams, 0, u.redactLogTarget(level, paramAt(params, 0)))

		for i := 2; i < len(params); i++ {
			setRedactedParam(orig, work, clonedParams, i, u.redactLogUserNick(level, params[i]))
		}
	}
}

func outboundMessageCommand(msg *irc.Message) string {
	cmd, _, _, _ := outboundMessageMeta(msg) //nolint:dogsled

	return cmd
}

func (u *User) redactOutboundIdentitiesForLog(msg *irc.Message, level config.RedactLogLevel) *irc.Message {
	if msg == nil || !level.RedactUsers() {
		return msg
	}

	work := u.redactOutboundPrefix(msg, level)
	clonedParams := false
	cmd := strings.ToUpper(outboundMessageCommand(work))

	if isNumericCommand(cmd) {
		u.redactOutboundNumericIdentities(work, &work, &clonedParams, cmd, level)
	} else {
		u.redactOutboundCommandIdentities(work, &work, &clonedParams, cmd, level)
	}

	return work
}

func (u *User) redactInboundUserCommand(orig *irc.Message, work **irc.Message, clonedParams *bool, offset int, params []string, level config.RedactLogLevel) {
	if len(params) == 0 {
		return
	}

	rawUser := params[0]
	if rawUser != "" {
		setRedactedParam(orig, work, clonedParams, offset, config.RedactLogUser(level, rawUser))
	}

	// Many IRC clients (irssi, WeeChat, HexChat) send `USER <user> <user> <server> :<real>`.
	// Redact params[1] as a user identifier when it echoes params[0] or is a bare non-host
	// token (excluding RFC numeric modes "0"/"8"/"*"), otherwise treat it as a host at "all".
	if len(params) > 1 {
		p1 := params[1]
		if p1 != "" && p1 != "0" && p1 != "8" && p1 != "*" {
			if strings.EqualFold(p1, rawUser) || (!strings.EqualFold(p1, "localhost") && !strings.ContainsAny(p1, ".:")) {
				setRedactedParam(orig, work, clonedParams, offset+1, config.RedactLogUser(level, p1))
			} else {
				setRedactedParam(orig, work, clonedParams, offset+1, u.redactLogHost(level, p1))
			}
		}
	}

	if len(params) > 2 {
		p2 := params[2]
		if p2 != "" && p2 != "*" && p2 != "0" {
			setRedactedParam(orig, work, clonedParams, offset+2, u.redactLogHost(level, p2))
		}
	}
}

func (u *User) redactInboundListOrSingle(orig *irc.Message, work **irc.Message, clonedParams *bool, offset int, params []string, fn func(string) string) {
	if len(params) > 0 {
		setRedactedParam(orig, work, clonedParams, offset, redactCommaList(params[0], fn))

		return
	}

	if (*work).Trailing != "" {
		setRedactedTrailing(orig, work, redactCommaList((*work).Trailing, fn))
	}
}

func (u *User) redactInboundIdentitiesForLog(msg *irc.Message, level config.RedactLogLevel) *irc.Message {
	if msg == nil || !level.RedactUsers() {
		return msg
	}

	work := u.redactOutboundPrefix(msg, level)
	clonedParams := false

	cmd, params := unwrapIncomingCommand(work)
	if cmd == "" {
		return work
	}

	offset := 0
	if strings.HasPrefix(work.Command, "@") {
		offset = 1
	}

	redactTarget := func(t string) string { return u.redactLogTarget(level, t) }
	redactChan := func(ch string) string { return redactLogChannel(level, ch) }
	redactNick := func(n string) string { return u.redactLogUserNick(level, n) }

	switch cmd {
	case irc.PRIVMSG, irc.NOTICE, cmdTagMsg:
		setRedactedParam(work, &work, &clonedParams, offset, redactCommaList(paramAt(params, 0), redactTarget))

	case irc.JOIN, irc.PART, irc.NAMES, irc.LIST:
		u.redactInboundListOrSingle(work, &work, &clonedParams, offset, params, redactChan)

	case irc.TOPIC, irc.WHO:
		setRedactedParam(work, &work, &clonedParams, offset, u.redactLogTarget(level, paramAt(params, 0)))

	case irc.MODE:
		u.redactInboundMode(work, &work, &clonedParams, offset, params, level)

	case irc.NICK:
		u.redactInboundListOrSingle(work, &work, &clonedParams, offset, params, redactNick)

	case irc.USER:
		u.redactInboundUserCommand(work, &work, &clonedParams, offset, params, level)

	case irc.WHOIS:
		u.redactInboundWhois(work, &work, &clonedParams, offset, params, level)

	case irc.INVITE:
		setRedactedParam(work, &work, &clonedParams, offset, u.redactLogUserNick(level, paramAt(params, 0)))
		setRedactedParam(work, &work, &clonedParams, offset+1, redactLogChannel(level, paramAt(params, 1)))

	case irc.KICK:
		setRedactedParam(work, &work, &clonedParams, offset, redactLogChannel(level, paramAt(params, 0)))
		setRedactedParam(work, &work, &clonedParams, offset+1, redactCommaList(paramAt(params, 1), redactNick))

	case irc.ISON:
		u.redactInboundIson(work, &work, &clonedParams, offset, params, level)
	}

	return work
}

func (u *User) redactInboundMode(orig *irc.Message, work **irc.Message, clonedParams *bool, offset int, params []string, level config.RedactLogLevel) {
	setRedactedParam(orig, work, clonedParams, offset, redactCommaList(paramAt(params, 0), func(t string) string {
		return u.redactLogTarget(level, t)
	}))

	for i := 2; i < len(params); i++ {
		setRedactedParam(orig, work, clonedParams, offset+i, u.redactLogUserNick(level, params[i]))
	}
}

func (u *User) redactInboundIson(orig *irc.Message, work **irc.Message, clonedParams *bool, offset int, params []string, level config.RedactLogLevel) {
	if len(params) > 0 {
		for i, p := range params {
			setRedactedParam(orig, work, clonedParams, offset+i, u.redactLogUserNick(level, p))
		}

		return
	}

	if (*work).Trailing != "" {
		setRedactedTrailing(orig, work, u.redactNickListSpace(level, (*work).Trailing, false))
	}
}

func (u *User) redactInboundWhois(orig *irc.Message, work **irc.Message, clonedParams *bool, offset int, params []string, level config.RedactLogLevel) {
	if len(params) == 0 {
		if (*work).Trailing != "" {
			setRedactedTrailing(orig, work, redactCommaList((*work).Trailing, func(n string) string {
				return u.redactLogUserNick(level, n)
			}))
		}

		return
	}

	if len(params) == 1 {
		setRedactedParam(orig, work, clonedParams, offset, redactCommaList(params[0], func(n string) string {
			return u.redactLogUserNick(level, n)
		}))

		return
	}

	// Two-param form: WHOIS <target/server> <nickmask[,nickmask...]>
	setRedactedParam(orig, work, clonedParams, offset, u.redactLogTarget(level, params[0]))

	for i := 1; i < len(params); i++ {
		setRedactedParam(orig, work, clonedParams, offset+i, redactCommaList(params[i], func(n string) string {
			return u.redactLogUserNick(level, n)
		}))
	}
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
	name := redactLogChannel(level, ch.Name)
	displayName := redactLogChannel(level, ch.DisplayName)

	if ch.DM {
		name = redactLogID(level, ch.Name)
		displayName = redactDMDisplayNameForLog(level, ch.DisplayName)
	}

	return fmt.Sprintf("&bridge.ChannelInfo{Name:%q, ID:%q, TeamID:%q, DM:%t, Private:%t, DisplayName:%q, LastPostAt:%d, DeleteAt:%d}",
		name, id, ch.TeamID, ch.DM, ch.Private, displayName, ch.LastPostAt, ch.DeleteAt)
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
	if !level.RedactUsers() || rawCmd == "" {
		return rawCmd
	}

	tags, rest, ok := strings.Cut(rawCmd, " ")
	if !ok || rest == "" || rest[0] != ':' {
		return rawCmd
	}

	rawPrefix, afterPrefix, hasAfter := strings.Cut(rest[1:], " ")
	redactedPrefix := u.redactRawPrefixString(level, rawPrefix)

	if redactedPrefix == rawPrefix {
		return rawCmd
	}

	if hasAfter {
		return tags + " :" + redactedPrefix + " " + afterPrefix
	}

	return tags + " :" + redactedPrefix
}

func redactURLHostForLog(level config.RedactLogLevel, rawURL string) string {
	if !level.RedactChannels() || rawURL == "" {
		return rawURL
	}

	scheme, rest, ok := strings.Cut(rawURL, "://")
	if !ok || rest == "" {
		return config.RedactLogHost(level, rawURL)
	}

	authority := rest
	tail := ""

	if idx := strings.IndexAny(rest, "/?#"); idx >= 0 {
		authority = rest[:idx]
		tail = rest[idx:]
	}

	if authority == "" {
		return rawURL
	}

	return scheme + "://" + config.RedactLogHost(level, authority) + tail
}

func (u *User) redactAIContextLabelForLog(level config.RedactLogLevel, label string) string {
	if !level.RedactUsers() || label == "" {
		return label
	}

	if user, ok := strings.CutPrefix(label, "@"); ok {
		return "@" + u.redactLogUserNick(level, user)
	}

	return u.redactLogTarget(level, label)
}
