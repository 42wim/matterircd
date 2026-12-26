package irckit

import (
	"cmp"
	"context"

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
	wireIdent := effectiveLogIdent(proto, sender.Ident, sender.User)
	keys = appendNonEmpty(keys, formatLogUserHost(proto, wireIdent, sender.Host))

	if isFederatedProtocol(proto) {
		if proto == serviceMatrix {
			keys = appendNonEmpty(keys, sender.Username)
			keys = appendNonEmpty(keys, cmp.Or(matrixMXIDFromUser(sender.User), formatMatrixMXID(sender.Ident, sender.Host)))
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
	if isSystemSender(sender) || !brCfg.HasMessageFilters() {
		return false
	}

	var userBuf [7]string

	users := u.collectFilterUserKeys(br, sender, nick, &userBuf)

	return brCfg.MatchesMessageFilter(isDM, channels, users, text)
}

func (u *User) isFilteredTargetText(br bridge.Bridger, brCfg *config.BridgeConfig, isDM bool, channelID string, sender *bridge.UserInfo, nick, text string) (bool, string) {
	if isSystemSender(sender) || !brCfg.HasMessageFilters() {
		return false, ""
	}

	var userBuf [7]string

	users := u.collectFilterUserKeys(br, sender, nick, &userBuf)

	if isDM {
		return brCfg.MatchesMessageFilter(true, nil, users, text), ""
	}

	var chanBuf [2]string

	channels := appendNonEmpty(chanBuf[:0], channelID)
	srvName, hasServerChan := u.knownServerChannelName(channelID)
	channels = appendNonEmpty(channels, srvName)

	if brCfg.MatchesMessageFilter(false, channels, users, text) {
		return true, srvName
	}

	if hasServerChan || br == nil || channelID == "" || !brCfg.MatchesAnyChannelFilterUserAndText(users, text) {
		return false, ""
	}

	if chName := br.GetChannelName(u.sessionContext(), channelID); chName != "" && chName != channelID {
		resolved := [1]string{chName}

		return brCfg.MatchesMessageFilter(false, resolved[:], users, text), chName
	}

	return false, ""
}

func (u *User) isFilteredChannelMessage(br bridge.Bridger, brCfg *config.BridgeConfig, event *bridge.ChannelMessageEvent, nick string) (bool, string) {
	if event == nil || event.Event == eventChannelPurpose {
		return false, ""
	}

	return u.isFilteredTargetText(br, brCfg, event.ChannelType == "D", event.ChannelID, event.Sender, nick, event.Text)
}

func (u *User) filterFileEventFiles(br bridge.Bridger, brCfg *config.BridgeConfig, event *bridge.FileEvent, nick string) ([]*bridge.File, bool, string) {
	if event == nil {
		return nil, false, ""
	}

	if isSystemSender(event.Sender) || !brCfg.HasMessageFilters() {
		return event.Files, false, ""
	}

	isDM := event.ChannelType == "D"

	var (
		kept         []*bridge.File
		resolvedChan string
		nonNilCount  int
		filteredAny  bool
	)

	for i, f := range event.Files {
		if f == nil {
			continue
		}

		nonNilCount++

		matched, chName := u.isFilteredTargetText(br, brCfg, isDM, event.ChannelID, event.Sender, nick, formatFileDownloadText(f))
		if matched {
			if resolvedChan == "" {
				resolvedChan = chName
			}

			if !filteredAny {
				filteredAny = true
				kept = make([]*bridge.File, 0, len(event.Files)-1)

				for j := range i {
					if event.Files[j] != nil {
						kept = append(kept, event.Files[j])
					}
				}
			}

			continue
		}

		if filteredAny {
			kept = append(kept, f)
		}
	}

	if !filteredAny {
		return event.Files, false, ""
	}

	return kept, nonNilCount > 0 && len(kept) == 0, resolvedChan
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
