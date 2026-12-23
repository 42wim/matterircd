//go:build signal

package signal

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/utils"
	"github.com/matterbridge/signalclient"
)

const (
	eventPostEdited     = "post_edited"
	eventPostDeleted    = "post_deleted"
	eventChannelMessage = "channel_message"
	eventDirectMessage  = "direct_message"
)

func (s *Signal) handleSignal() {
	for {
		select {
		case <-s.done:
			return
		case msg, ok := <-s.sc.MessageChan:
			if !ok {
				return
			}

			if msg == nil {
				continue
			}

			s.dispatchClientMessage(msg)
		}
	}
}

func (s *Signal) dispatchClientMessage(msg *signalclient.Message) {
	switch msg.Type {
	case signalclient.EventPosted:
		s.handlePosted(msg)
	case signalclient.EventPostEdited:
		s.handlePostEdited(msg)
	case signalclient.EventPostDeleted:
		s.handlePostDeleted(msg)
	case signalclient.EventReactionAdded:
		s.handleReaction(msg, true)
	case signalclient.EventReactionRemoved:
		s.handleReaction(msg, false)
	case signalclient.EventTyping:
		s.handleTyping(msg)
	case signalclient.EventContactUpdate:
		renamed, changedUsers := s.rebuildNamesWithDiff()
		s.emitRenamedChannels(renamed, "")
		s.emitUpdatedUsers(changedUsers)
	case signalclient.EventGroupUpdate:
		s.handleGroupUpdate(msg)
	case signalclient.EventConnected:
		s.handleConnected()
	case signalclient.EventDisconnected:
		s.handleDisconnected(msg.Err)
	case signalclient.EventLoggedOut:
		s.handleAuthExpired(msg.Err)

		s.sendEvent(&bridge.Event{
			Type: "banner_change",
			Data: &bridge.BannerChangeEvent{Text: "Signal session logged out; re-link with /msg signal link"},
		})
	case signalclient.EventDecryptionError:
		logger.Warnf("Signal decryption error from %s: %v", msg.UserID, msg.Err)
	case signalclient.EventIdentityChange:
		s.sendEvent(&bridge.Event{
			Type: "banner_change",
			Data: &bridge.BannerChangeEvent{Text: fmt.Sprintf("Signal safety number changed for %s", s.nickByUserACI(msg.UserID))},
		})
	}
}

func (s *Signal) handleConnected() {
	if s.loggedOut.Load() || s.ctx.Err() != nil || s.authExpired.Load() {
		return
	}

	s.connected.Store(true)

	if s.reconnectRefreshGroups.Swap(false) && s.sc != nil {
		s.goTracked(func() {
			s.sc.RefreshGroups(s.ctx)
		})
	}
}

func (s *Signal) handleDisconnected(err error) {
	s.connected.Store(false)
	s.reconnectSyncNeeded.Store(true)
	s.reconnectRefreshGroups.Store(true)

	logger.Debugf("Signal disconnected: %v", err)
}

func (s *Signal) sendEvent(ev *bridge.Event) {
	select {
	case s.eventChan <- ev:
	case <-s.done:
	}
}

func (s *Signal) handleTyping(msg *signalclient.Message) {
	if !s.cfg.Current().EnableTyping || msg.ConvID == "" || msg.UserID == "" {
		return
	}

	sender := s.GetUser(s.ctx, msg.UserID)
	if sender == nil || sender.Me {
		return
	}

	channelType := "D"
	receiver := s.GetMe()

	if msg.IsGroup {
		channelType = "G"
		receiver = nil
	}

	s.sendEvent(&bridge.Event{
		Type: "typing",
		Data: &bridge.TypingEvent{
			ChannelID:   msg.ConvID,
			ChannelType: channelType,
			Receiver:    receiver,
			Sender:      sender,
		},
	})
}

//nolint:funlen
func (s *Signal) handleGroupUpdate(msg *signalclient.Message) {
	g := msg.Group
	if g == nil || g.ID == "" {
		renamed, changedUsers := s.rebuildNamesWithDiff()
		s.emitRenamedChannels(renamed, "")
		s.emitUpdatedUsers(changedUsers)

		return
	}

	prev := s.swapGroupSnapshot(g)
	renamed, changedUsers := s.rebuildNamesWithDiff()

	isNew := prev == nil
	if isNew {
		prev = &signalclient.Group{}
	}

	selfRemoved := false

	if s.sc != nil {
		if me := s.sc.Me(); me != nil && me.ACI != "" && !slices.Contains(g.Members, me.ACI) {
			selfRemoved = true
		}
	}

	if isNew {
		if selfRemoved {
			s.sc.RemoveGroup(g.ID)

			s.namesMu.Lock()
			delete(s.groupSnapshots, g.ID)
			s.namesMu.Unlock()

			evictRenamed := s.rebuildNames()
			s.emitRenamedChannels(mergeUniqueStrings(renamed, evictRenamed), g.ID)
			s.emitUpdatedUsers(changedUsers)

			return
		}

		s.sendEvent(&bridge.Event{
			Type: "channel_create",
			Data: &bridge.ChannelCreateEvent{
				ChannelID: g.ID,
				Name:      s.channelNameByID(g.ID),
			},
		})
		s.emitRenamedChannels(renamed, g.ID)
		s.emitUpdatedUsers(changedUsers)

		return
	}

	actor := s.GetUser(s.ctx, msg.UserID)
	s.emitGroupMembershipDiff(g.ID, actor, prev.Members, g.Members)

	// If the authenticated account is no longer a member, evict the group from
	// local caches so GetChannels/IsChannelMember no longer report it.
	if selfRemoved {
		s.sc.RemoveGroup(g.ID)

		s.namesMu.Lock()
		delete(s.groupSnapshots, g.ID)
		s.namesMu.Unlock()

		evictRenamed := s.rebuildNames()
		s.emitRenamedChannels(mergeUniqueStrings(renamed, evictRenamed), g.ID)
		s.emitUpdatedUsers(changedUsers)

		return
	}

	if prev.Description != g.Description {
		s.sendEvent(&bridge.Event{
			Type: "channel_topic",
			Data: &bridge.ChannelTopicEvent{
				Text:      g.Description,
				ChannelID: g.ID,
				UserID:    msg.UserID,
			},
		})
	}

	skipID := ""

	if prev.Title != g.Title {
		s.sendEvent(&bridge.Event{
			Type: "channel_update",
			Data: &bridge.ChannelUpdateEvent{
				ChannelID:   g.ID,
				Name:        s.channelNameByID(g.ID),
				DisplayName: g.Title,
			},
		})

		skipID = g.ID
	}

	s.emitRenamedChannels(renamed, skipID)
	s.emitUpdatedUsers(changedUsers)
}

func mergeUniqueStrings(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	seen := make(map[string]struct{}, len(a)+len(b))

	for _, s := range a {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}

	for _, s := range b {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}

	return out
}

func (s *Signal) emitGroupMembershipDiff(groupID string, actor *bridge.UserInfo, oldMembers, newMembers []string) {
	added, removed := diffGroupMembers(oldMembers, newMembers)
	now := time.Now().UnixMilli()

	if len(added) > 0 {
		users := s.resolveUserInfos(added)
		if len(users) > 0 {
			s.sendEvent(&bridge.Event{
				Type: "channel_add",
				Data: &bridge.ChannelAddEvent{
					Adder:     actor,
					Added:     users,
					ChannelID: groupID,
					CreateAt:  now,
				},
			})
		}
	}

	if len(removed) > 0 {
		users := s.resolveUserInfos(removed)
		if len(users) > 0 {
			s.sendEvent(&bridge.Event{
				Type: "channel_remove",
				Data: &bridge.ChannelRemoveEvent{
					Remover:   actor,
					Removed:   users,
					ChannelID: groupID,
					CreateAt:  now,
				},
			})
		}
	}
}

func (s *Signal) emitUpdatedUsers(acis []string) {
	if s.sc == nil {
		return
	}

	for _, aci := range acis {
		if u := s.GetUser(s.ctx, aci); u != nil {
			s.sendEvent(&bridge.Event{
				Type: "user_updated",
				Data: &bridge.UserUpdateEvent{
					User: u,
				},
			})
		}
	}
}

func (s *Signal) resolveUserInfos(acis []string) []*bridge.UserInfo {
	users := make([]*bridge.UserInfo, 0, len(acis))
	for _, aci := range acis {
		if u := s.GetUser(s.ctx, aci); u != nil {
			users = append(users, u)
		}
	}

	return users
}

func (s *Signal) emitRenamedChannels(renamed []string, skipID string) {
	for _, id := range renamed {
		if id == skipID {
			continue
		}

		displayName := ""

		if s.sc != nil {
			if grp := s.sc.GetGroup(id); grp != nil {
				displayName = grp.Title
			}
		}

		s.sendEvent(&bridge.Event{
			Type: "channel_update",
			Data: &bridge.ChannelUpdateEvent{
				ChannelID:   id,
				Name:        s.channelNameByID(id),
				DisplayName: displayName,
			},
		})
	}
}

func diffGroupMembers(oldMembers, newMembers []string) ([]string, []string) {
	oldSet := make(map[string]struct{}, len(oldMembers))
	for _, m := range oldMembers {
		oldSet[m] = struct{}{}
	}

	newSet := make(map[string]struct{}, len(newMembers))
	for _, m := range newMembers {
		newSet[m] = struct{}{}
	}

	var added []string

	for _, m := range newMembers {
		if _, ok := oldSet[m]; !ok {
			added = append(added, m)
		}
	}

	var removed []string

	for _, m := range oldMembers {
		if _, ok := newSet[m]; !ok {
			removed = append(removed, m)
		}
	}

	return added, removed
}

func (s *Signal) isOwnMessageEcho(post *signalclient.ChatMessage) bool {
	if s.sc == nil || post == nil {
		return false
	}

	me := s.sc.Me()

	return me != nil && post.SenderACI == me.ACI && s.sc.IsOwnMessageEcho(post.ConvID, post.Timestamp)
}

func (s *Signal) handlePosted(msg *signalclient.Message) {
	post := msg.Post
	if post == nil {
		return
	}

	if s.isOwnMessageEcho(post) {
		if post.ExpiresInSeconds > 0 {
			msgID := encodeSignalID(post.ConvID, post.SenderACI, post.Timestamp)
			s.history.setExpiry(post.ConvID, msgID, time.Now().Add(time.Duration(post.ExpiresInSeconds)*time.Second))
		}

		return
	}

	s.emitChatPost(post, "posted", false)
}

func (s *Signal) handlePostEdited(msg *signalclient.Message) {
	post := msg.Post
	if post == nil {
		return
	}

	if s.isOwnMessageEcho(post) {
		return
	}

	s.emitChatPost(post, eventPostEdited, s.isOwnModifiedSuppressed(post.SenderACI))
}

func (s *Signal) handleReaction(msg *signalclient.Message, added bool) {
	post := msg.Post
	if post == nil {
		return
	}

	if s.isOwnMessageEcho(post) {
		return
	}

	sender := s.GetUser(s.ctx, post.SenderACI)
	if sender == nil {
		return
	}

	if sender.Me && !s.cfg.Signal().ShowOwnReactions {
		return
	}

	s.emitReactionEvent(post.ConvID, post.IsGroup, post.IsSelfNote, sender, post.TargetAuthorACI, post.TargetTimestamp, post.Emoji, added)
}

func (s *Signal) emitReactionEvent(convID string, isGroup, isSelfNote bool, sender *bridge.UserInfo, targetAuthorACI string, targetTS uint64, emoji string, added bool) {
	targetID := encodeSignalID(convID, targetAuthorACI, targetTS)
	channelType := "D"

	if isGroup {
		channelType = "G"
	}

	var receiver *bridge.UserInfo
	if !isGroup {
		receiver = s.GetMe()
		if sender.Me && !isSelfNote {
			receiver = s.GetUser(s.ctx, convID)
		}
	}

	var parentUser *bridge.UserInfo
	if targetAuthorACI != "" {
		parentUser = s.GetUser(s.ctx, targetAuthorACI)
	}

	data := bridge.ReactionAddEvent{
		Receiver:    receiver,
		Sender:      sender,
		ChannelID:   convID,
		MessageID:   targetID,
		Reaction:    emoji,
		ChannelType: channelType,
		ParentUser:  parentUser,
		ParentID:    targetID,
	}

	if added {
		s.sendEvent(&bridge.Event{Type: "reaction_add", Data: &data})

		return
	}

	rm := bridge.ReactionRemoveEvent(data)
	s.sendEvent(&bridge.Event{Type: "reaction_remove", Data: &rm})
}

func (s *Signal) handlePostDeleted(msg *signalclient.Message) {
	post := msg.Post
	if post == nil {
		return
	}

	if s.isOwnMessageEcho(post) {
		return
	}

	suppressLive := s.isOwnModifiedSuppressed(post.SenderACI)
	post.Text = "(message deleted)"
	s.emitChatPost(post, eventPostDeleted, suppressLive)
}

func (s *Signal) isOwnModifiedSuppressed(senderACI string) bool {
	if !s.cfg.Signal().DisableShowOwnModified || s.sc == nil {
		return false
	}

	me := s.sc.Me()

	return me != nil && senderACI == me.ACI
}

func (s *Signal) appendActionSuffix(text, eventType string) string {
	useUnicode := s.cfg.Signal().Formatter.Unicode

	switch eventType {
	case eventPostEdited:
		return utils.AppendMessageSuffix(text, utils.FormatActionSuffix(utils.SuffixEdited, useUnicode))
	case eventPostDeleted:
		return utils.AppendMessageSuffix(text, utils.FormatActionSuffix(utils.SuffixDeleted, useUnicode))
	default:
		return text
	}
}

//nolint:funlen,gocyclo
func (s *Signal) emitChatPost(post *signalclient.ChatMessage, eventType string, suppressLive bool) {
	sender := s.GetUser(s.ctx, post.SenderACI)
	if sender == nil {
		return
	}

	text := s.formatIncomingBody(post)
	if len(post.Attachments) > 0 {
		attText := formatAttachmentMetadata(post.Attachments)
		if text == "" {
			text = attText
		} else {
			text = text + " " + attText
		}
	}

	if text == "" {
		return
	}

	text = s.appendActionSuffix(text, eventType)

	ts := post.Timestamp
	if (eventType == eventPostEdited || eventType == eventPostDeleted) && post.TargetTimestamp != 0 {
		ts = post.TargetTimestamp
	}

	msgID := encodeSignalID(post.ConvID, post.SenderACI, ts)
	if msgID == "" {
		msgID = strconv.FormatUint(ts, 10)
	}

	s.msgMetaCache.Add(msgID, msgMeta{
		convID:    post.ConvID,
		timestamp: ts,
		authorACI: post.SenderACI,
		isGroup:   post.IsGroup,
	})

	parentID := ""
	if post.Quote != nil && post.Quote.Timestamp != 0 {
		parentID = encodeSignalID(post.ConvID, post.Quote.AuthorACI, post.Quote.Timestamp)
	}

	createAt := int64(post.Timestamp) //nolint:gosec // Unix millisecond timestamps fit in int64.

	var expiresAt time.Time
	if post.ExpiresInSeconds > 0 {
		expiresAt = time.Now().Add(time.Duration(post.ExpiresInSeconds) * time.Second)
	}

	var ev *bridge.Event

	if post.IsGroup {
		ev = &bridge.Event{
			Type: eventChannelMessage,
			Data: &bridge.ChannelMessageEvent{
				Text:        text,
				ChannelID:   post.ConvID,
				Sender:      sender,
				ChannelType: "G",
				MessageID:   msgID,
				ParentID:    parentID,
				Event:       eventType,
				CreateAt:    createAt,
			},
		}
	} else {
		receiver := s.GetMe()
		if sender.Me && !post.IsSelfNote {
			receiver = s.GetUser(s.ctx, post.ConvID)
		}

		ev = &bridge.Event{
			Type: eventDirectMessage,
			Data: &bridge.DirectMessageEvent{
				Text:      text,
				ChannelID: post.ConvID,
				Sender:    sender,
				Receiver:  receiver,
				MessageID: msgID,
				ParentID:  parentID,
				Event:     eventType,
				CreateAt:  createAt,
			},
		}
	}

	s.recordHistory(post.ConvID, eventType, historyEntry{
		event:     cloneBridgeEvent(ev),
		msgID:     msgID,
		parentID:  parentID,
		text:      text,
		authorACI: post.SenderACI,
		timestamp: ts,
		createAt:  createAt,
		expiresAt: expiresAt,
	})

	if !suppressLive {
		s.sendEvent(ev)
	}
}

func (s *Signal) recordHistory(convID, eventType string, entry historyEntry) {
	if eventType == eventPostEdited || eventType == eventPostDeleted {
		s.history.update(convID, entry)

		return
	}

	s.history.add(convID, entry)
}

func formatAttachmentMetadata(atts []signalclient.Attachment) string {
	parts := make([]string, 0, len(atts))

	for _, a := range atts {
		name := a.Filename
		if name == "" {
			name = "attachment"
		}

		ct := a.ContentType
		if ct == "" {
			ct = "application/octet-stream"
		}

		sizeKB := max(a.Size/1024, 1)
		parts = append(parts, fmt.Sprintf("[attachment: %s (%s, %d KB)]", name, ct, sizeKB))
	}

	return strings.Join(parts, " ")
}
