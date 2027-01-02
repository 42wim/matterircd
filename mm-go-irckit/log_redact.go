package irckit

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	"github.com/sirupsen/logrus"
	"github.com/sorcix/irc"
)

const (
	remoteStatusNoticePrefix  = "*** Remote status: "
	disconnectedMarker        = "Disconnected from "
	sessionExpiredTail        = " — please re-authenticate"
	disconnectTail            = "), reconnecting..."
	deliveryErrPrefix         = `msg "`
	deliveryErrSentSuffix     = `" could not be sent: `
	deliveryErrModifiedSuffix = `" could not be modified: `
	reactionErrPrefix         = "reaction: "
)

var sessionDurationRe = regexp.MustCompile(`^(?:<1ms|\d+ms|\d+\.\d{2}s|\d+s|\d+m(?:\d+s)?|\d+h(?:\d+m)?|\d+d(?:\d+h)?(?:\d+m)?)$`)

func (u *User) redactMessageLogs() bool {
	return u.redactLogLevel().Enabled()
}

func isKnownBaseStatus(base string) bool {
	switch base {
	case statusOnline, statusActive, statusAvailable,
		statusAway, "ooo", "berightback",
		"dnd", "busy",
		statusOffline, "inactive",
		"unknown":
		return true
	default:
		return false
	}
}

func redactStatusForLog(raw string) string {
	cleaned := strings.TrimSpace(utils.StripIRCFormatting(raw))
	if cleaned == "" {
		return ""
	}

	idx := strings.IndexAny(cleaned, ": ")
	if idx < 0 {
		if isKnownBaseStatus(strings.ToLower(cleaned)) {
			return cleaned
		}

		return config.RedactLogPayload(cleaned)
	}

	base := cleaned[:idx]
	rest := strings.TrimSpace(strings.TrimPrefix(cleaned[idx:], ":"))

	if !isKnownBaseStatus(strings.ToLower(base)) {
		return config.RedactLogPayload(cleaned)
	}

	if rest == "" {
		return base
	}

	return base + ": " + config.RedactLogPayload(rest)
}

func redactRemoteStatusNotice(trailing string) (string, bool) {
	rest, ok := strings.CutPrefix(trailing, remoteStatusNoticePrefix)
	if !ok {
		return trailing, false
	}

	cleaned := strings.TrimSpace(utils.StripIRCFormatting(rest))
	if cleaned == "" {
		return trailing, false
	}

	if isKnownBaseStatus(strings.ToLower(cleaned)) {
		return trailing, false
	}

	return remoteStatusNoticePrefix + redactStatusForLog(cleaned), true
}

func isFormattedSessionDuration(s string) bool {
	return sessionDurationRe.MatchString(s)
}

func redactSessionExpiredNotice(trailing string) (string, bool) {
	idx := strings.LastIndex(trailing, sessionExpiredTail)
	if idx < 0 {
		return trailing, false
	}

	before := trailing[:idx]
	after := trailing[idx+len(sessionExpiredTail):]

	discIdx := strings.Index(before, disconnectedMarker)
	if discIdx < 0 || !strings.HasSuffix(before, ")") {
		return trailing, false
	}

	protoStart := discIdx + len(disconnectedMarker)

	openIdx := strings.Index(before[protoStart:], " (")
	if openIdx < 0 {
		return trailing, false
	}

	reasonStart := protoStart + openIdx + 2

	reason := before[reasonStart : len(before)-1]
	if reason == "" {
		return trailing, false
	}

	return before[:reasonStart] + config.RedactLogPayload(reason) + ")" + sessionExpiredTail + after, true
}

func redactDisconnectNotice(trailing string) (string, bool) {
	before, ok := strings.CutSuffix(trailing, disconnectTail)
	if !ok {
		return trailing, false
	}

	discIdx := strings.Index(before, disconnectedMarker)
	if discIdx < 0 {
		return trailing, false
	}

	protoStart := discIdx + len(disconnectedMarker)

	openIdx := strings.Index(before[protoStart:], " (")
	if openIdx < 0 {
		return trailing, false
	}

	reasonStart := protoStart + openIdx + 2

	inside := before[reasonStart:]
	if inside == "" {
		return trailing, false
	}

	// Only treat the parenthesized detail as safe uptime when the entire detail
	// is purely "up <duration>". Never split on "; up " inside untrusted text;
	// genuine disconnect notices with both reason and uptime pass a pre-redacted
	// log string via sendServerNoticeWithRedactedLog.
	if dur, isUp := strings.CutPrefix(inside, "up "); isUp && isFormattedSessionDuration(dur) {
		return trailing, false
	}

	return before[:reasonStart] + config.RedactLogPayload(inside) + disconnectTail, true
}

func redactTrustedNoticeTrailing(trailing string) (string, bool) {
	if redacted, changed := redactRemoteStatusNotice(trailing); changed {
		return redacted, true
	}

	if redacted, changed := redactSessionExpiredNotice(trailing); changed {
		return redacted, true
	}

	return redactDisconnectNotice(trailing)
}

func redactWhoisSpecialTrailing(trailing string) (string, bool) {
	if trailing == "" || trailing == "secure: verified" {
		return trailing, false
	}

	for _, prefix := range [...]string{"email: ", "phone: ", "directory: ", "position: ", "photo: "} {
		if val, ok := strings.CutPrefix(trailing, prefix); ok {
			return prefix + config.RedactLogPayload(val), true
		}
	}

	return config.RedactLogPayload(trailing), true
}

func redactWhoReplyTrailing(trailing string) (string, bool) {
	hops, realName, ok := strings.Cut(trailing, " ")
	if !ok || realName == "" {
		return trailing, false
	}

	return hops + " " + config.RedactLogPayload(realName), true
}

func redactDeliveryErrCause(cause string) string {
	// Keep known-safe static local causes; redact remote/wrapped errors because
	// backends (e.g. msteamsclient, rocketchat) can echo message text, reaction
	// keys, or HTTP response bodies in error strings.
	switch cause {
	case "no previous received message found", "no previous message found to modify":
		return cause
	default:
		return config.RedactLogPayload(cause)
	}
}

func redactHandlerErrForLog(err error) error {
	if err == nil || errors.Is(err, ErrUnknownCommand) {
		return err
	}

	return errors.New(config.RedactLogPayload(err.Error()))
}

func (u *User) redactErrForLog(err error) error {
	if err == nil || !u.redactMessageLogs() {
		return err
	}

	return redactHandlerErrForLog(err)
}

func (u *User) logDebugErr(msg string, err error) {
	if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		logger.Debugf("%s: %v", msg, u.redactErrForLog(err))
	}
}

func (u *User) redactJoinTargetForLog(target string) string {
	level := u.redactLogLevel()
	if !level.Enabled() {
		return target
	}

	if strings.ContainsAny(target, " \t") {
		return config.RedactLogPayload(target)
	}

	if redactedID := redactHardPIITargetForLog(level, target); redactedID != target {
		return redactedID
	}

	return redactLogChannel(level, target)
}

func (u *User) redactJoinTargetsForLog(targets []string) []string {
	level := u.redactLogLevel()
	if !level.Enabled() || len(targets) == 0 {
		return targets
	}

	var out []string

	for i, target := range targets {
		redacted := u.redactJoinTargetForLog(target)
		if redacted == target {
			continue
		}

		if out == nil {
			out = append([]string(nil), targets...)
		}

		out[i] = redacted
	}

	if out == nil {
		return targets
	}

	return out
}

func findRightmostSuffix(s string, suffixes []string) (int, string) {
	bestIdx := -1
	bestSuffix := ""

	for _, suffix := range suffixes {
		if idx := strings.LastIndex(s, suffix); idx > bestIdx {
			bestIdx = idx
			bestSuffix = suffix
		}
	}

	return bestIdx, bestSuffix
}

func redactAmbiguousMatchList(level config.RedactLogLevel, matchesStr string) (string, bool) {
	var (
		b       strings.Builder
		changed bool
	)

	rem := matchesStr
	first := true

	for {
		item, next, hasMore := strings.Cut(rem, ", ")
		redactedItem := redactPostIDHostForLog(level, item)

		if redactedItem != item {
			changed = true
		}

		if !first {
			b.WriteString(", ")
		}

		b.WriteString(redactedItem)

		first = false

		if !hasMore {
			break
		}

		rem = next
	}

	return b.String(), changed
}

func redactAmbiguousIDErrorTrailing(level config.RedactLogLevel, trailing string) (string, bool) {
	if !level.RedactChannels() {
		return trailing, false
	}

	rest, ok := strings.CutPrefix(trailing, `ambiguous ID "`)
	if !ok {
		return trailing, false
	}

	prefix, after, ok := strings.Cut(rest, `" matches: `)
	if !ok {
		return trailing, false
	}

	const suffix = " (use more characters)"

	matchesStr, hasSuffix := strings.CutSuffix(after, suffix)
	if !hasSuffix || (strings.IndexByte(prefix, ':') < 0 && strings.IndexByte(matchesStr, ':') < 0) {
		return trailing, false
	}

	redactedPrefix := redactPostIDHostForLog(level, prefix)
	redactedMatches, matchesChanged := redactAmbiguousMatchList(level, matchesStr)

	if redactedPrefix == prefix && !matchesChanged {
		return trailing, false
	}

	return `ambiguous ID "` + redactedPrefix + `" matches: ` + redactedMatches + suffix, true
}

func redactOtherDeliveryErrorTrailing(level config.RedactLogLevel, trailing string) (string, bool) {
	if cause, ok := strings.CutPrefix(trailing, "could not delete message: "); ok {
		return "could not delete message: " + redactDeliveryErrCause(cause), true
	}

	if rest, ok := strings.CutPrefix(trailing, "could not reply to thread "); ok {
		// Check the parenthesized fallback before the colon-delimited error form
		// because backend errors inside "(...)" can themselves contain ": ".
		if before, ok2 := strings.CutSuffix(rest, "), sending as regular message"); ok2 {
			if id, cause, found := strings.Cut(before, " ("); found {
				return "could not reply to thread " + redactPostIDHostForLog(level, id) + " (" + redactDeliveryErrCause(cause) + "), sending as regular message", true
			}
		}

		if id, cause, found := strings.Cut(rest, ": "); found {
			return "could not reply to thread " + redactPostIDHostForLog(level, id) + ": " + redactDeliveryErrCause(cause), true
		}
	}

	if rest, ok := strings.CutPrefix(trailing, "could not quote post "); ok {
		if id, cause, found := strings.Cut(rest, ": "); found {
			return "could not quote post " + redactPostIDHostForLog(level, id) + ": " + redactDeliveryErrCause(cause), true
		}
	}

	return redactAmbiguousIDErrorTrailing(level, trailing)
}

func redactDeliveryErrorTrailing(level config.RedactLogLevel, trailing string) (string, bool) {
	if rest, ok := strings.CutPrefix(trailing, deliveryErrPrefix); ok {
		if idx, suffix := findRightmostSuffix(rest, []string{deliveryErrSentSuffix, deliveryErrModifiedSuffix}); idx >= 0 {
			snippet := rest[:idx]
			verb := strings.TrimPrefix(suffix, `" `)
			cause := rest[idx+len(suffix):]

			return "msg " + config.RedactLogPayloadBytes(len(snippet)) + " " + verb + redactDeliveryErrCause(cause), true
		}

		return config.RedactLogPayload(trailing), true
	}

	if rest, ok := strings.CutPrefix(trailing, reactionErrPrefix); ok {
		if idx, suffix := findRightmostSuffix(rest, []string{" could not be added: ", " could not be removed: "}); idx >= 0 {
			emoji := rest[:idx]
			cause := rest[idx+len(suffix):]

			return reactionErrPrefix + config.RedactLogPayloadBytes(len(emoji)) + suffix + redactDeliveryErrCause(cause), true
		}

		return config.RedactLogPayload(trailing), true
	}

	return redactOtherDeliveryErrorTrailing(level, trailing)
}

func copyWithRedactedTrailing(msg *irc.Message, trailing string) *irc.Message {
	redacted := *msg
	redacted.Trailing = trailing

	return &redacted
}

func redactWhitespaceParamsForLog(msg *irc.Message) *irc.Message {
	if msg == nil {
		return nil
	}

	var newParams []string

	for i, p := range msg.Params {
		if !strings.ContainsAny(p, " \t") {
			continue
		}

		if newParams == nil {
			newParams = append([]string(nil), msg.Params...)
		}

		newParams[i] = config.RedactLogPayload(p)
	}

	if newParams == nil {
		return msg
	}

	redacted := *msg
	redacted.Params = newParams

	return &redacted
}

func redactServerNoticeForLog(msg *irc.Message) *irc.Message {
	if msg == nil || msg.Trailing == "" || msg.Trailing == "***" {
		return msg
	}

	if body, ok := strings.CutPrefix(msg.Trailing, "*** "); ok {
		if body == "" {
			return msg
		}

		return copyWithRedactedTrailing(msg, "*** "+config.RedactLogPayload(body))
	}

	return copyWithRedactedTrailing(msg, config.RedactLogPayload(msg.Trailing))
}

func isChannelTarget(target string) bool {
	return strings.HasPrefix(target, "#") || strings.HasPrefix(target, "&")
}

func (u *User) isTrustedServerNoticeOrigin(msg *irc.Message, nick string) bool {
	// Remote users with incomplete sender metadata (e.g. username-only
	// Rocket.Chat senders) can also have empty ident and host, so verify
	// against trusted local server identities instead of assuming empty
	// user/host means server origin. Channel-targeted notices (such as
	// channel rename banners) carry channel names/display names and are
	// never trusted verbatim.
	if len(msg.Params) > 0 && isChannelTarget(msg.Params[0]) {
		return false
	}

	isGlobalTarget := len(msg.Params) > 0 && msg.Params[0] == "*"

	if u != nil && u.Srv != nil && nick == u.Srv.Name() {
		if isGlobalTarget {
			return true
		}

		// Local "matterircd" service user is registered with Host == serviceName;
		// reject if a non-service remote ghost collided with the local server name.
		if usr, exists := u.Srv.HasUser(nick); exists && usr.getHost() != serviceName {
			return false
		}

		return true
	}

	// Protocol server notices from sendServerNotice always target "*".
	if !isGlobalTarget {
		return false
	}

	if isKnownProtocolServerName(nick) {
		return true
	}

	return u != nil && nick == u.protocolServerName()
}

func (u *User) isTrustedServiceNoticeOrigin(msg *irc.Message, nick, user, host string) bool {
	// Genuine local service-bot notices have Name == User == <service> and
	// Host == serviceName, never target channels, and come from an active
	// service bot (or the local server service user).
	if host != serviceName || user != nick {
		return false
	}

	if len(msg.Params) > 0 && isChannelTarget(msg.Params[0]) {
		return false
	}

	if u != nil && u.Srv != nil && nick == u.Srv.Name() {
		return true
	}

	return u.isActiveServiceBot(nick)
}

func (u *User) isTrustedNoticeOrigin(msg *irc.Message, nick, user, host string) bool {
	if user == "" && host == "" {
		return u.isTrustedServerNoticeOrigin(msg, nick)
	}

	return u.isTrustedServiceNoticeOrigin(msg, nick, user, host)
}

func (u *User) redactOutboundNoticeForLog(msg *irc.Message, nick, user, host string) *irc.Message {
	if msg.Trailing == "" {
		return msg
	}

	// Operational server notices (verified local server or protocol-server
	// identity, excluding synthetic system chat/webhook senders and remote
	// senders with incomplete metadata) and genuine local service-bot notices
	// remain unredacted for troubleshooting and profiling.
	//
	// Non-ACTION server/service CTCP NOTICE replies without client-supplied
	// text (VERSION, TIME, service USERINFO, and generated-timestamp PING) are
	// intentionally left unredacted: they carry only operational diagnostics
	// (timestamps, version/build features, bridge name). Client-supplied CTCP
	// PING arguments are routed through encodeRedactedNotice in parseCTCP,
	// CTCP ACTION (/me) travels as PRIVMSG, and ghost/non-service CTCP NOTICE
	// replies are redacted by origin.
	if u.isTrustedNoticeOrigin(msg, nick, user, host) {
		if redacted, changed := redactTrustedNoticeTrailing(msg.Trailing); changed {
			return copyWithRedactedTrailing(msg, redacted)
		}

		return msg
	}

	return copyWithRedactedTrailing(msg, config.RedactLogPayload(msg.Trailing))
}

func (u *User) redactOutboundMsgForLog(msg *irc.Message) *irc.Message {
	return u.redactOutboundMsgForLogWithLevel(msg, u.redactLogLevel())
}

func (u *User) redactOutboundMsgForLogWithLevel(msg *irc.Message, level config.RedactLogLevel) *irc.Message {
	if msg == nil {
		return nil
	}

	msg = redactWhitespaceParamsForLog(msg)
	cmd, nick, user, host := outboundMessageMeta(msg)

	switch strings.ToUpper(cmd) {
	case irc.PRIVMSG, irc.TOPIC, irc.RPL_TOPIC, irc.RPL_LIST, irc.RPL_AWAY, irc.RPL_WHOISUSER, irc.ERR_CHANOPRIVSNEEDED, irc.PART, irc.QUIT, irc.KICK:
		if msg.Trailing == "" {
			return msg
		}

		return copyWithRedactedTrailing(msg, config.RedactLogPayload(msg.Trailing))

	case irc.RPL_WHOREPLY:
		if redacted, changed := redactWhoReplyTrailing(msg.Trailing); changed {
			return copyWithRedactedTrailing(msg, redacted)
		}

		return msg

	case irc.NOTICE:
		return u.redactOutboundNoticeForLog(msg, nick, user, host)

	case RPL_WHOISSPECIAL:
		if redacted, changed := redactWhoisSpecialTrailing(msg.Trailing); changed {
			return copyWithRedactedTrailing(msg, redacted)
		}

		return msg

	case irc.ERR_CANNOTSENDTOCHAN:
		if redacted, changed := redactDeliveryErrorTrailing(level, msg.Trailing); changed {
			return copyWithRedactedTrailing(msg, redacted)
		}

		return msg

	case irc.ERR_ERRONEUSNICKNAME:
		if msg.Trailing == "" || msg.Trailing == "Erroneous nickname" {
			return msg
		}

		return copyWithRedactedTrailing(msg, config.RedactLogPayload(msg.Trailing))

	default:
		return msg
	}
}

func inboundPayloadKeepParams(cmd string) (int, bool) {
	switch cmd {
	case irc.PRIVMSG, irc.NOTICE, irc.TOPIC, irc.PART, irc.JOIN:
		return 1, true
	case irc.AWAY, irc.QUIT:
		return 0, true
	case irc.KICK:
		return 2, true
	case irc.USER:
		return 3, true
	default:
		return 0, false
	}
}

func joinInboundPayload(extraParams []string, trailing string) string {
	switch len(extraParams) {
	case 0:
		return trailing
	case 1:
		if trailing == "" {
			return extraParams[0]
		}

		return extraParams[0] + " " + trailing
	default:
		joined := strings.Join(extraParams, " ")
		if trailing == "" {
			return joined
		}

		return joined + " " + trailing
	}
}

func redactServiceBotPayload(payload string) string {
	trimmed := strings.TrimSpace(payload)
	if trimmed == "" {
		return ""
	}

	rawVerb := trimmed
	rest := ""

	if idx := strings.IndexAny(trimmed, " \t"); idx >= 0 {
		rawVerb = trimmed[:idx]
		rest = strings.TrimSpace(trimmed[idx+1:])
	}

	cleanVerb := strings.ToLower(strings.TrimSpace(utils.StripIRCFormatting(rawVerb)))
	if _, known := cmds[cleanVerb]; !known {
		return config.RedactLogPayload(payload)
	}

	if cleanVerb == serviceCmdLogin {
		return redactedLoginTrailing
	}

	if rest == "" {
		return cleanVerb
	}

	return cleanVerb + " " + config.RedactLogPayload(rest)
}

func hasLeadingEmptyTaggedParam(msg *irc.Message) bool {
	return msg != nil && strings.HasPrefix(msg.Command, "@") && len(msg.Params) > 0 && msg.Params[0] == ""
}

func redactMalformedInboundMsg(msg *irc.Message) *irc.Message {
	if msg == nil {
		return nil
	}

	hasWhitespaceCmd := strings.ContainsAny(msg.Command, " \t")
	hasNonEmptyParam := false

	for _, p := range msg.Params {
		if p != "" {
			hasNonEmptyParam = true
			break
		}
	}

	if !hasWhitespaceCmd && !hasNonEmptyParam && msg.Trailing == "" {
		return msg
	}

	redacted := *msg
	if hasWhitespaceCmd {
		redacted.Command = config.RedactLogPayload(msg.Command)
	}

	if hasNonEmptyParam {
		newParams := make([]string, 0, len(msg.Params))
		for _, p := range msg.Params {
			if p != "" {
				newParams = append(newParams, config.RedactLogPayload(p))
			}
		}

		redacted.Params = newParams
	}

	if msg.Trailing != "" {
		redacted.Trailing = config.RedactLogPayload(msg.Trailing)
	}

	return &redacted
}

func copyRedactedInboundMsg(msg *irc.Message, cmd string, params []string, keptCount, extraCount int, replacement string) *irc.Message {
	redacted := *msg

	if strings.HasPrefix(msg.Command, "@") {
		newParams := make([]string, 0, 1+keptCount)
		newParams = append(newParams, cmd)
		newParams = append(newParams, params[:keptCount]...)
		redacted.Params = newParams
	} else {
		switch {
		case keptCount == 0:
			redacted.Params = nil
		case extraCount > 0:
			redacted.Params = append([]string(nil), params[:keptCount]...)
		}
	}

	redacted.Trailing = replacement

	return &redacted
}

func isTrailingOnlyChannelList(cmd string, params []string, trailing string) bool {
	return (cmd == irc.JOIN || cmd == irc.PART) && len(params) == 0 && !strings.ContainsAny(trailing, " \t")
}

func redactMalformedWithTrailingFlag(msg *irc.Message) (*irc.Message, bool) {
	redacted := redactMalformedInboundMsg(msg)

	return redacted, redacted != msg && redacted.Trailing != ""
}

func redactInboundTagMsgContent(msg *irc.Message, level config.RedactLogLevel, params []string, offset int) (*irc.Message, bool) {
	work := msg
	owned := false
	clonedParams := false
	trailingRedacted := false

	if len(params) > 1 {
		setRedactedParam(&work, &owned, &clonedParams, offset+1, redactThreadOrReplyIDForLog(level, params[1]))
	}

	for i := 2; i < len(params); i++ {
		setRedactedParam(&work, &owned, &clonedParams, offset+i, config.RedactLogPayload(params[i]))
	}

	if work.Trailing != "" && (len(params) > 0 || strings.ContainsAny(work.Trailing, " \t")) {
		setRedactedTrailing(&work, &owned, config.RedactLogPayload(work.Trailing))

		trailingRedacted = true
	}

	return work, trailingRedacted
}

func isKnownNonPayloadInboundCmd(cmd string) bool {
	switch cmd {
	case irc.CAP, irc.ISON, irc.INVITE, irc.LIST, irc.LUSERS, irc.MODE, irc.MOTD,
		irc.NAMES, irc.NICK, irc.PING, irc.PONG, irc.WHO, irc.WHOIS,
		cmdWhowas, cmdUserhost, cmdMonitor, cmdTagMsg:
		return true
	default:
		return false
	}
}

func isValidIRCCommandWord(cmd string) bool {
	if cmd == "" {
		return false
	}

	if len(cmd) == 3 && isAllDigits(cmd) {
		return true
	}

	for i := range len(cmd) {
		c := cmd[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
			return false
		}
	}

	return true
}

func redactUnknownInboundCmd(msg *irc.Message, cmd string, offset int) (*irc.Message, bool) {
	if !isValidIRCCommandWord(cmd) {
		redacted := redactMalformedInboundMsg(msg)
		if offset == 0 && redacted != nil && redacted.Command == msg.Command {
			cp := *redacted
			cp.Command = config.RedactLogPayload(msg.Command)
			redacted = &cp
		}

		return redacted, redacted != nil && redacted != msg && redacted.Trailing != ""
	}

	hasNonEmptyParam := false

	for i := offset; i < len(msg.Params); i++ {
		if msg.Params[i] != "" {
			hasNonEmptyParam = true

			break
		}
	}

	if !hasNonEmptyParam && msg.Trailing == "" {
		return msg, false
	}

	redacted := *msg

	if hasNonEmptyParam {
		newParams := make([]string, len(msg.Params))
		copy(newParams[:offset], msg.Params[:offset])

		for i := offset; i < len(msg.Params); i++ {
			if msg.Params[i] != "" {
				newParams[i] = config.RedactLogPayload(msg.Params[i])
			}
		}

		redacted.Params = newParams
	}

	if msg.Trailing != "" {
		redacted.Trailing = config.RedactLogPayload(msg.Trailing)
	}

	return &redacted, msg.Trailing != ""
}

func redactInboundNonPayloadCmd(msg *irc.Message, level config.RedactLogLevel, cmd string, params []string, offset int) (*irc.Message, bool) {
	if hasLeadingEmptyTaggedParam(msg) {
		return redactMalformedWithTrailingFlag(msg)
	}

	if !isKnownNonPayloadInboundCmd(cmd) {
		return redactUnknownInboundCmd(msg, cmd, offset)
	}

	if cmd == cmdTagMsg {
		return redactInboundTagMsgContent(msg, level, params, offset)
	}

	return msg, false
}

func redactInboundContentMsgWithServiceCheck(msg *irc.Message, isService func(string) bool) *irc.Message {
	redacted, _ := redactInboundContentMsgForLevel(msg, config.RedactLogContent, isService)

	return redacted
}

func redactInboundContentMsgForLevel(msg *irc.Message, level config.RedactLogLevel, isService func(string) bool) (*irc.Message, bool) {
	if msg == nil {
		return nil, false
	}

	if strings.ContainsAny(msg.Command, " \t") {
		return redactMalformedWithTrailingFlag(msg)
	}

	cmd, params, offset := unwrapIncomingCommandOffset(msg)
	if cmd == "" {
		return redactMalformedWithTrailingFlag(msg)
	}

	keepParams, ok := inboundPayloadKeepParams(cmd)
	if !ok {
		return redactInboundNonPayloadCmd(msg, level, cmd, params, offset)
	}

	// RFC 2812 allows JOIN :#chan and PART :#chan with the channel list in Trailing
	// and no key/reason; whitespace in a trailing-only JOIN/PART indicates extra payload.
	if isTrailingOnlyChannelList(cmd, params, msg.Trailing) {
		if hasLeadingEmptyTaggedParam(msg) {
			return redactMalformedWithTrailingFlag(msg)
		}

		return msg, false
	}

	keptCount := min(keepParams, len(params))
	extraParams := params[keptCount:]

	payload := joinInboundPayload(extraParams, msg.Trailing)
	if payload == "" {
		if hasLeadingEmptyTaggedParam(msg) {
			return redactMalformedWithTrailingFlag(msg)
		}

		return msg, false
	}

	replacement := config.RedactLogPayload(payload)
	if cmd == irc.PRIVMSG && len(params) > 0 && isService != nil && isService(params[0]) {
		replacement = redactServiceBotPayload(payload)
	}

	return copyRedactedInboundMsg(msg, cmd, params, keptCount, len(extraParams), replacement), true
}

func (u *User) isActiveServiceBotTarget(target string) bool {
	if u == nil || !u.isActiveServiceBot(target) {
		return false
	}

	if u.Srv != nil {
		if usr, ok := u.Srv.HasUser(target); ok && !isServiceUser(usr) {
			return false
		}
	}

	return true
}

func (u *User) redactSensitiveIncomingForLog(msg *irc.Message, level config.RedactLogLevel) *irc.Message {
	redacted := redactIncomingMsg(msg)
	if !level.Enabled() || redacted == nil {
		return redacted
	}

	owned := redacted != msg
	if strings.HasPrefix(redacted.Command, "@") {
		redacted = redactInboundTagsForLog(redacted, level, &owned)
	}

	if redacted.Prefix != nil {
		redacted = u.redactMessagePrefixOnly(redacted, level, &owned)
	}

	return redacted
}

func (u *User) redactNonSensitiveIncomingForLog(msg *irc.Message, level config.RedactLogLevel) *irc.Message {
	redacted, trailingRedacted := redactInboundContentMsgForLevel(msg, level, u.isActiveServiceBotTarget)
	if redacted == nil {
		return nil
	}

	owned := redacted != msg

	if level.RedactUsers() {
		return u.redactInboundIdentitiesWithState(redacted, level, owned, trailingRedacted, true)
	}

	if strings.HasPrefix(redacted.Command, "@") {
		redacted = redactInboundTagsForLog(redacted, level, &owned)
	}

	if redacted.Prefix != nil {
		redacted = u.redactMessagePrefixOnly(redacted, level, &owned)
	}

	return redactInboundContentPII(redacted, level, &owned, trailingRedacted)
}

func (u *User) redactIncomingMsgForLog(msg *irc.Message) *irc.Message {
	level := u.redactLogLevel()

	if isSensitiveIncomingMsg(msg) {
		return u.redactSensitiveIncomingForLog(msg, level)
	}

	if !level.Enabled() {
		return msg
	}

	return u.redactNonSensitiveIncomingForLog(msg, level)
}

func (u *User) incomingLogLineFor(msg *irc.Message) string {
	level := u.redactLogLevel()
	if !level.Enabled() {
		return incomingLogLine(msg)
	}

	if isSensitiveIncomingMsg(msg) {
		needsRedact := msg != nil && ((hasMalformedCommandPayload(msg) && (strings.HasPrefix(msg.Command, "@") || msg.Prefix != nil)) || (level.RedactUsers() && msg.Prefix != nil))
		if !needsRedact {
			return incomingLogLine(msg)
		}

		redacted := u.redactSensitiveIncomingForLog(msg, level)
		if redacted == nil {
			return "<- <nil>"
		}

		return "<- " + redacted.String()
	}

	redacted := u.redactNonSensitiveIncomingForLog(msg, level)
	if redacted == nil {
		return "<- <nil>"
	}

	return "<- " + redacted.String()
}

func senderLogLabel(u *bridge.UserInfo) string {
	if u == nil {
		return ""
	}

	return cmp.Or(u.Nick, u.Username, u.User)
}

func senderLogLabelForLevel(level config.RedactLogLevel, u *bridge.UserInfo) string {
	label := senderLogLabel(u)
	if !level.Enabled() || label == "" {
		return label
	}

	if level.RedactUsers() {
		return redactLogUser(level, label)
	}

	return redactLogID(level, label)
}

func formatRedactedChannelOrDMEvent(level config.RedactLogLevel, eventType string, data any) (string, bool) {
	switch e := data.(type) {
	case *bridge.ChannelMessageEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s channelType=%s msgID=%s parentID=%s sender=%s event=%s text=%s files=%d",
			eventType, redactLogID(level, e.ChannelID), e.ChannelType, redactLogID(level, e.MessageID), redactLogID(level, e.ParentID), senderLogLabelForLevel(level, e.Sender), e.Event, config.RedactLogPayload(e.Text), len(e.Files)), true

	case *bridge.DirectMessageEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s msgID=%s parentID=%s sender=%s receiver=%s event=%s text=%s files=%d",
			eventType, redactLogID(level, e.ChannelID), redactLogID(level, e.MessageID), redactLogID(level, e.ParentID), senderLogLabelForLevel(level, e.Sender), senderLogLabelForLevel(level, e.Receiver), e.Event, config.RedactLogPayload(e.Text), len(e.Files)), true

	case *bridge.FileEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s channelType=%s msgID=%s parentID=%s sender=%s files=%d",
			eventType, redactLogID(level, e.ChannelID), e.ChannelType, redactLogID(level, e.MessageID), redactLogID(level, e.ParentID), senderLogLabelForLevel(level, e.Sender), len(e.Files)), true

	case *bridge.ReactionAddEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s channelType=%s msgID=%s parentID=%s sender=%s reaction=%s message=%s",
			eventType, redactLogID(level, e.ChannelID), e.ChannelType, redactLogID(level, e.MessageID), redactLogID(level, e.ParentID), senderLogLabelForLevel(level, e.Sender), config.RedactLogPayload(e.Reaction), config.RedactLogPayload(e.Message)), true

	case *bridge.ReactionRemoveEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s channelType=%s msgID=%s parentID=%s sender=%s reaction=%s message=%s",
			eventType, redactLogID(level, e.ChannelID), e.ChannelType, redactLogID(level, e.MessageID), redactLogID(level, e.ParentID), senderLogLabelForLevel(level, e.Sender), config.RedactLogPayload(e.Reaction), config.RedactLogPayload(e.Message)), true

	default:
		return "", false
	}
}

func inviteNameForLog(level config.RedactLogLevel, name string, direct bool) string {
	if direct {
		return redactDMNameForLog(level, name, "")
	}

	return redactLogChannel(level, name)
}

func formatRedactedChannelStateEvent(level config.RedactLogLevel, eventType string, data any) (string, bool) {
	switch e := data.(type) {
	case *bridge.ChannelTopicEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s userID=%s text=%s",
			eventType, redactLogID(level, e.ChannelID), redactLogID(level, e.UserID), config.RedactLogPayload(e.Text)), true

	case *bridge.ChannelAddEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s adder=%s added=%d text=%s",
			eventType, redactLogID(level, e.ChannelID), senderLogLabelForLevel(level, e.Adder), len(e.Added), config.RedactLogPayload(e.Text)), true

	case *bridge.ChannelRemoveEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s remover=%s removed=%d text=%s",
			eventType, redactLogID(level, e.ChannelID), senderLogLabelForLevel(level, e.Remover), len(e.Removed), config.RedactLogPayload(e.Text)), true

	case *bridge.ChannelInviteEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s name=%s direct=%t inviter=%s reason=%s",
			eventType, redactLogID(level, e.ChannelID), inviteNameForLog(level, e.Name, e.Direct), e.Direct, senderLogLabelForLevel(level, e.Inviter), config.RedactLogPayload(e.Reason)), true

	case *bridge.ChannelCreateEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s name=%s", eventType, redactLogID(level, e.ChannelID), redactLogChannel(level, e.Name)), true

	case *bridge.ChannelDeleteEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s", eventType, redactLogID(level, e.ChannelID)), true

	case *bridge.ChannelUpdateEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s name=%s", eventType, redactLogID(level, e.ChannelID), redactLogChannel(level, e.Name)), true

	default:
		return "", false
	}
}

func formatRedactedBridgeEvent(event *bridge.Event) string {
	return formatRedactedBridgeEventWithLevel(config.RedactLogContent, event)
}

func formatRedactedBridgeEventWithLevel(level config.RedactLogLevel, event *bridge.Event) string {
	if event == nil {
		return "<nil>"
	}

	if summary, ok := formatRedactedChannelOrDMEvent(level, event.Type, event.Data); ok {
		return summary
	}

	if summary, ok := formatRedactedChannelStateEvent(level, event.Type, event.Data); ok {
		return summary
	}

	switch e := event.Data.(type) {
	case *bridge.StatusChangeEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", event.Type)
		}

		return fmt.Sprintf("type=%s userID=%s status=%s", event.Type, redactLogID(level, e.UserID), redactStatusForLog(e.Status))

	case *bridge.TypingEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", event.Type)
		}

		return fmt.Sprintf("type=%s channel=%s channelType=%s sender=%s", event.Type, redactLogID(level, e.ChannelID), e.ChannelType, senderLogLabelForLevel(level, e.Sender))

	case *bridge.UserUpdateEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", event.Type)
		}

		return fmt.Sprintf("type=%s user=%s", event.Type, senderLogLabelForLevel(level, e.User))

	case *bridge.BannerChangeEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", event.Type)
		}

		return fmt.Sprintf("type=%s text=%s", event.Type, config.RedactLogPayload(e.Text))

	case *bridge.UsersLoadedEvent, *bridge.LogoutEvent, *bridge.ReconnectEvent:
		return fmt.Sprintf("type=%s", event.Type)

	default:
		return fmt.Sprintf("type=%s dataType=%T [redacted]", event.Type, event.Data)
	}
}
