package irckit

import (
	"context"
	"strings"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
)

const maxFilteredMsgIDs = 64

func appendNonEmpty(dst []string, s string) []string {
	if s == "" {
		return dst
	}

	return append(dst, s)
}

func isSyntheticSystemSender(info *bridge.UserInfo) bool {
	return info != nil && info.User == "" && strings.EqualFold(info.Nick, systemUser)
}

func filteredMsgKey(scope, msgID string) string {
	return scope + "\x00" + msgID
}

func (u *User) resetFilteredMsgIDs() {
	if u == nil || u.UserBridge == nil {
		return
	}

	u.filteredMsgMu.Lock()
	u.filteredMsgSet = nil
	u.filteredMsgOrder = nil
	u.filteredMsgHead = 0
	u.filteredMsgMu.Unlock()
}

func (u *User) recordFilteredMsgID(scope, msgID string) {
	if u == nil || u.UserBridge == nil || msgID == "" {
		return
	}

	u.filteredMsgMu.Lock()

	if u.filteredMsgSet == nil {
		u.filteredMsgSet = make(map[string]struct{}, maxFilteredMsgIDs)
	}

	recordBoundedID(u.filteredMsgSet, &u.filteredMsgOrder, &u.filteredMsgHead, filteredMsgKey(scope, msgID), maxFilteredMsgIDs)
	u.filteredMsgMu.Unlock()
}

func (u *User) isFilteredMsgID(scope, msgID string) bool {
	if u == nil || u.UserBridge == nil || msgID == "" {
		return false
	}

	u.filteredMsgMu.Lock()
	_, ok := u.filteredMsgSet[filteredMsgKey(scope, msgID)]
	u.filteredMsgMu.Unlock()

	return ok
}

func (u *User) collectFilterUserKeys(br bridge.Bridger, sender *bridge.UserInfo, sanitizedNick string, buf *[7]string) []string {
	keys := appendNonEmpty(buf[:0], sanitizedNick)
	if sender == nil {
		return keys
	}

	if sender.Me {
		keys = appendNonEmpty(keys, u.getNick())
	}

	keys = appendNonEmpty(keys, sender.Nick)
	keys = appendNonEmpty(keys, sender.User)

	proto := bridgeProtocolOf(br)
	keys = appendNonEmpty(keys, formatLogUserHost(proto, sender.Ident, sender.Host))

	if isFederatedProtocol(proto) {
		if proto == serviceMatrix {
			keys = appendNonEmpty(keys, sender.Username)
			keys = appendNonEmpty(keys, matrixMXIDFromUser(sender.User))
		}

		return keys
	}

	keys = appendNonEmpty(keys, sender.Username)
	keys = appendNonEmpty(keys, sender.Ident)

	return keys
}

func (u *User) knownServerChannelName(channelID string) (string, bool) {
	if u == nil || u.Srv == nil || channelID == "" {
		return "", false
	}

	ch, ok := u.Srv.HasChannel(channelID)
	if !ok || ch == nil {
		return "", false
	}

	return ch.String(), true
}

func (u *User) matchesMessageFilter(br bridge.Bridger, brCfg *config.BridgeConfig, isDM bool, channels []string, sender *bridge.UserInfo, nick, text string) bool {
	if isSyntheticSystemSender(sender) || !brCfg.HasMessageFilters() {
		return false
	}

	var userBuf [7]string

	users := u.collectFilterUserKeys(br, sender, nick, &userBuf)

	return brCfg.MatchesMessageFilter(isDM, channels, users, text)
}

func (u *User) isFilteredChannelMessage(br bridge.Bridger, brCfg *config.BridgeConfig, event *bridge.ChannelMessageEvent, nick string) (bool, string) {
	if event == nil || event.Event == eventChannelPurpose || isSyntheticSystemSender(event.Sender) || !brCfg.HasMessageFilters() {
		return false, ""
	}

	var userBuf [7]string

	users := u.collectFilterUserKeys(br, event.Sender, nick, &userBuf)

	if event.ChannelType == "D" {
		return brCfg.MatchesMessageFilter(true, nil, users, event.Text), ""
	}

	var chanBuf [2]string

	channels := appendNonEmpty(chanBuf[:0], event.ChannelID)
	srvName, hasServerChan := u.knownServerChannelName(event.ChannelID)
	channels = appendNonEmpty(channels, srvName)

	if brCfg.MatchesMessageFilter(false, channels, users, event.Text) {
		return true, srvName
	}

	if hasServerChan || br == nil || event.ChannelID == "" || !brCfg.MatchesAnyChannelFilterUserAndText(users, event.Text) {
		return false, ""
	}

	if chName := br.GetChannelName(u.sessionContext(), event.ChannelID); chName != "" && chName != event.ChannelID {
		resolved := [1]string{chName}

		return brCfg.MatchesMessageFilter(false, resolved[:], users, event.Text), chName
	}

	return false, ""
}

func (u *User) replayFilterChannelKeys(ctx context.Context, br bridge.Bridger, brchannel *bridge.ChannelInfo, buf *[3]string) []string {
	if brchannel == nil {
		return nil
	}

	channels := appendNonEmpty(buf[:0], brchannel.ID)

	if srvName, ok := u.knownServerChannelName(brchannel.ID); ok {
		return appendNonEmpty(channels, srvName)
	}

	resolved := ""

	if br != nil && brchannel.ID != "" {
		if name := br.GetChannelName(ctx, brchannel.ID); name != "" && name != brchannel.ID {
			resolved = name
			channels = append(channels, name)
		}
	}

	if resolved == "" && brchannel.Name != "" && (br == nil || brchannel.TeamID == "" || br.GetMe() == nil || brchannel.TeamID == br.GetMe().TeamID) {
		channels = append(channels, brchannel.Name)
	}

	return channels
}

func (u *User) advanceFilteredCursor(sessionGen uint64, channelID string, isDM bool, createAt int64) {
	resolvedAt := resolveEventCreateAt(createAt)

	u.afterOutboundFlushForSession(sessionGen, func(err error) {
		if err != nil {
			return
		}

		if channelID != "" && (isDM || u.hasJoinedChannel(channelID)) {
			if u.hasSharedCfg() && !u.sharedCfg().DisableAutoView {
				u.updateLastViewed(channelID)
			}

			u.saveLastViewedAt(channelID, resolvedAt)
		}

		if createAt > 0 {
			u.updateLastEventTime(createAt)
		}
	})
}
