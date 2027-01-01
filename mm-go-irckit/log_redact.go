package irckit

import (
	"cmp"
	"fmt"
	"strings"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	"github.com/sorcix/irc"
)

const (
	remoteStatusMarker        = "Remote status: "
	deliveryErrPrefix         = `msg "`
	deliveryErrSentSuffix     = `" could not be sent: `
	deliveryErrModifiedSuffix = `" could not be modified: `
	reactionErrPrefix         = "reaction: "
)

func (u *User) redactMessageLogs() bool {
	if u == nil || u.userSession == nil || u.cfg == nil {
		return false
	}

	rc := u.cfg.Current()

	return rc != nil && rc.RedactMessageLogs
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
	prefix, rest, ok := strings.Cut(trailing, remoteStatusMarker)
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

	return prefix + remoteStatusMarker + redactStatusForLog(cleaned), true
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

func redactReactionErrCause(cause string) string {
	// Keep known-safe static local causes; redact remote/wrapped errors because
	// clients such as msteamsclient repeat the reaction key in error strings.
	if cause == "no previous received message found" {
		return cause
	}

	return config.RedactLogPayload(cause)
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

func redactDeliveryErrorTrailing(trailing string) (string, bool) {
	if rest, ok := strings.CutPrefix(trailing, deliveryErrPrefix); ok {
		if idx, suffix := findRightmostSuffix(rest, []string{deliveryErrSentSuffix, deliveryErrModifiedSuffix}); idx >= 0 {
			snippet := rest[:idx]
			verb := strings.TrimPrefix(suffix, `" `)
			cause := rest[idx+len(suffix):]

			return "msg " + config.RedactLogPayloadBytes(len(snippet)) + " " + verb + cause, true
		}

		return config.RedactLogPayload(trailing), true
	}

	if rest, ok := strings.CutPrefix(trailing, reactionErrPrefix); ok {
		if idx, suffix := findRightmostSuffix(rest, []string{" could not be added: ", " could not be removed: "}); idx >= 0 {
			emoji := rest[:idx]
			cause := rest[idx+len(suffix):]

			return reactionErrPrefix + config.RedactLogPayloadBytes(len(emoji)) + suffix + redactReactionErrCause(cause), true
		}

		return config.RedactLogPayload(trailing), true
	}

	return trailing, false
}

func copyWithRedactedTrailing(msg *irc.Message, trailing string) *irc.Message {
	redacted := *msg
	redacted.Trailing = trailing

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

func redactOutboundNoticeForLog(msg *irc.Message, baseNick, user, host string) *irc.Message {
	if msg.Trailing == "" {
		return msg
	}

	// Operational server notices (empty user/host, excluding synthetic system
	// chat/webhook messages) and genuine local service-bot notices remain
	// unredacted for troubleshooting and profiling. Requiring isServiceBot
	// alongside host == serviceName prevents ordinary remote senders on a
	// homeserver/server literally named "service" from bypassing redaction.
	//
	// Non-ACTION server/service CTCP NOTICE replies (PING, VERSION, TIME,
	// service USERINFO) are intentionally left unredacted: they carry only
	// operational diagnostics (timestamps, version/build features, bridge name),
	// whereas CTCP ACTION (/me) travels as PRIVMSG and ghost-targeted CTCP
	// NOTICE replies carry non-service user/host prefixes and are already
	// redacted.
	isServerOrigin := user == "" && host == "" && !strings.EqualFold(baseNick, systemUser)
	isServiceOrigin := host == serviceName && isServiceBot(baseNick)

	if isServerOrigin || isServiceOrigin {
		if redacted, changed := redactRemoteStatusNotice(msg.Trailing); changed {
			return copyWithRedactedTrailing(msg, redacted)
		}

		return msg
	}

	return copyWithRedactedTrailing(msg, config.RedactLogPayload(msg.Trailing))
}

func redactOutboundMsgForLog(msg *irc.Message) *irc.Message {
	if msg == nil {
		return nil
	}

	cmd, nick, user, host := outboundMessageMeta(msg)
	baseNick, _, _ := strings.Cut(nick, "/#")

	switch strings.ToUpper(cmd) {
	case irc.PRIVMSG, irc.TOPIC, irc.RPL_TOPIC, irc.RPL_LIST, irc.RPL_AWAY, irc.RPL_WHOISUSER, irc.PART, irc.QUIT, irc.KICK:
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
		return redactOutboundNoticeForLog(msg, baseNick, user, host)

	case RPL_WHOISSPECIAL:
		if redacted, changed := redactWhoisSpecialTrailing(msg.Trailing); changed {
			return copyWithRedactedTrailing(msg, redacted)
		}

		return msg

	case irc.ERR_CANNOTSENDTOCHAN:
		if redacted, changed := redactDeliveryErrorTrailing(msg.Trailing); changed {
			return copyWithRedactedTrailing(msg, redacted)
		}

		return msg

	default:
		return msg
	}
}

func inboundPayloadKeepParams(cmd string) (int, bool) {
	switch cmd {
	case irc.PRIVMSG, irc.NOTICE, irc.TOPIC, irc.PART:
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

	hasNonEmptyParam := false

	for _, p := range msg.Params {
		if p != "" {
			hasNonEmptyParam = true
			break
		}
	}

	if !hasNonEmptyParam && msg.Trailing == "" {
		return msg
	}

	redacted := *msg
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

func redactInboundContentMsgWithServiceCheck(msg *irc.Message, isService func(string) bool) *irc.Message {
	if msg == nil {
		return nil
	}

	cmd, params := unwrapIncomingCommand(msg)
	if cmd == "" {
		return redactMalformedInboundMsg(msg)
	}

	keepParams, ok := inboundPayloadKeepParams(cmd)
	if !ok {
		if hasLeadingEmptyTaggedParam(msg) {
			return redactMalformedInboundMsg(msg)
		}

		return msg
	}

	keptCount := min(keepParams, len(params))
	extraParams := params[keptCount:]

	payload := joinInboundPayload(extraParams, msg.Trailing)
	if payload == "" {
		return msg
	}

	replacement := config.RedactLogPayload(payload)
	if cmd == irc.PRIVMSG && len(params) > 0 && isService != nil && isService(params[0]) {
		replacement = redactServiceBotPayload(payload)
	}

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
		case len(extraParams) > 0:
			redacted.Params = append([]string(nil), params[:keptCount]...)
		}
	}

	redacted.Trailing = replacement

	return &redacted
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

func (u *User) redactIncomingMsgForLog(msg *irc.Message) *irc.Message {
	if isSensitiveIncomingMsg(msg) {
		return redactIncomingMsg(msg)
	}

	if !u.redactMessageLogs() {
		return msg
	}

	return redactInboundContentMsgWithServiceCheck(msg, u.isActiveServiceBotTarget)
}

func (u *User) incomingLogLineFor(msg *irc.Message) string {
	if !u.redactMessageLogs() || isSensitiveIncomingMsg(msg) {
		return incomingLogLine(msg)
	}

	redacted := redactInboundContentMsgWithServiceCheck(msg, u.isActiveServiceBotTarget)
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

func formatRedactedChannelOrDMEvent(eventType string, data any) (string, bool) {
	switch e := data.(type) {
	case *bridge.ChannelMessageEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s channelType=%s msgID=%s parentID=%s sender=%s event=%s text=%s files=%d",
			eventType, e.ChannelID, e.ChannelType, e.MessageID, e.ParentID, senderLogLabel(e.Sender), e.Event, config.RedactLogPayload(e.Text), len(e.Files)), true

	case *bridge.DirectMessageEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s msgID=%s parentID=%s sender=%s receiver=%s event=%s text=%s files=%d",
			eventType, e.ChannelID, e.MessageID, e.ParentID, senderLogLabel(e.Sender), senderLogLabel(e.Receiver), e.Event, config.RedactLogPayload(e.Text), len(e.Files)), true

	case *bridge.FileEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s channelType=%s msgID=%s parentID=%s sender=%s files=%d",
			eventType, e.ChannelID, e.ChannelType, e.MessageID, e.ParentID, senderLogLabel(e.Sender), len(e.Files)), true

	case *bridge.ReactionAddEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s channelType=%s msgID=%s parentID=%s sender=%s reaction=%s message=%s",
			eventType, e.ChannelID, e.ChannelType, e.MessageID, e.ParentID, senderLogLabel(e.Sender), config.RedactLogPayload(e.Reaction), config.RedactLogPayload(e.Message)), true

	case *bridge.ReactionRemoveEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s channelType=%s msgID=%s parentID=%s sender=%s reaction=%s message=%s",
			eventType, e.ChannelID, e.ChannelType, e.MessageID, e.ParentID, senderLogLabel(e.Sender), config.RedactLogPayload(e.Reaction), config.RedactLogPayload(e.Message)), true

	default:
		return "", false
	}
}

func formatRedactedChannelStateEvent(eventType string, data any) (string, bool) {
	switch e := data.(type) {
	case *bridge.ChannelTopicEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s userID=%s text=%s",
			eventType, e.ChannelID, e.UserID, config.RedactLogPayload(e.Text)), true

	case *bridge.ChannelAddEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s adder=%s added=%d text=%s",
			eventType, e.ChannelID, senderLogLabel(e.Adder), len(e.Added), config.RedactLogPayload(e.Text)), true

	case *bridge.ChannelRemoveEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s remover=%s removed=%d text=%s",
			eventType, e.ChannelID, senderLogLabel(e.Remover), len(e.Removed), config.RedactLogPayload(e.Text)), true

	case *bridge.ChannelInviteEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s name=%s direct=%t inviter=%s reason=%s",
			eventType, e.ChannelID, e.Name, e.Direct, senderLogLabel(e.Inviter), config.RedactLogPayload(e.Reason)), true

	case *bridge.ChannelCreateEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s name=%s", eventType, e.ChannelID, e.Name), true

	case *bridge.ChannelDeleteEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s", eventType, e.ChannelID), true

	case *bridge.ChannelUpdateEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", eventType), true
		}

		return fmt.Sprintf("type=%s channel=%s name=%s", eventType, e.ChannelID, e.Name), true

	default:
		return "", false
	}
}

func formatRedactedBridgeEvent(event *bridge.Event) string {
	if event == nil {
		return "<nil>"
	}

	if summary, ok := formatRedactedChannelOrDMEvent(event.Type, event.Data); ok {
		return summary
	}

	if summary, ok := formatRedactedChannelStateEvent(event.Type, event.Data); ok {
		return summary
	}

	switch e := event.Data.(type) {
	case *bridge.StatusChangeEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", event.Type)
		}

		return fmt.Sprintf("type=%s userID=%s status=%s", event.Type, e.UserID, redactStatusForLog(e.Status))

	case *bridge.TypingEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", event.Type)
		}

		return fmt.Sprintf("type=%s channel=%s channelType=%s sender=%s", event.Type, e.ChannelID, e.ChannelType, senderLogLabel(e.Sender))

	case *bridge.UserUpdateEvent:
		if e == nil {
			return fmt.Sprintf("type=%s data=<nil>", event.Type)
		}

		return fmt.Sprintf("type=%s user=%s", event.Type, senderLogLabel(e.User))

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
