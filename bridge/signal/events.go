//go:build signal

package signal

import (
	"errors"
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
		logger.Warnf("Signal decryption error from %s: %v", msg.UserID, s.redactErr(msg.Err))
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
}

func (s *Signal) handleDisconnected(err error) {
	if errors.Is(err, signalclient.ErrAuthExpired) {
		s.handleAuthExpired(err)

		return
	}

	if s.isClientConnected() {
		return
	}

	s.connected.Store(false)
	s.reconnectSyncNeeded.Store(true)
	s.reconnectRefreshGroups.Store(true)

	logger.Debugf("Signal disconnected: %v", s.redactErr(err))
}

func (s *Signal) sendEvent(ev *bridge.Event) {
	if s.eventChan == nil || s.loggedOut.Load() {
		return
	}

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

		// Emit displaced-channel renames before the new group's ChannelCreateEvent
		// so IRC parts/renames any displaced channel before joining the new one.
		s.emitRenamedChannels(renamed, g.ID)
		s.sendEvent(&bridge.Event{
			Type: "channel_create",
			Data: &bridge.ChannelCreateEvent{
				ChannelID: g.ID,
				Name:      "#" + s.channelNameByID(g.ID),
			},
		})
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

	if prev.Title != g.Title {
		// Emit displaced-channel renames before this group's ChannelUpdateEvent
		// so IRC vacates any colliding channel name before moving this group into it.
		s.emitRenamedChannels(renamed, g.ID)
		s.sendEvent(&bridge.Event{
			Type: "channel_update",
			Data: &bridge.ChannelUpdateEvent{
				ChannelID:   g.ID,
				Name:        s.channelNameByID(g.ID),
				DisplayName: g.Title,
			},
		})
	} else {
		s.emitRenamedChannels(renamed, "")
	}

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
	if s.sc == nil || !s.initialLoginDone.Load() || s.loggedOut.Load() {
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
			expiresAt := computeMessageExpiry(int64(post.Timestamp), post.ExpiresInSeconds) //nolint:gosec // Unix millisecond timestamps fit in int64.
			s.history.setExpiry(post.ConvID, msgID, expiresAt)
			s.applyExpiryToCaches(msgID, expiresAt)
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

	ts := post.Timestamp
	if post.TargetTimestamp != 0 {
		ts = post.TargetTimestamp
	}

	msgID := encodeSignalID(post.ConvID, post.SenderACI, ts)
	if msgID == "" {
		msgID = strconv.FormatUint(ts, 10)
	}

	s.attachmentStore().RevokeMessage(msgID)

	suppressLive := s.isOwnModifiedSuppressed(post.SenderACI)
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
	useUnicode := s.cfg != nil && s.cfg.Signal().Formatter.Unicode

	switch eventType {
	case eventPostEdited:
		return utils.AppendMessageSuffix(text, utils.FormatActionSuffix(utils.SuffixEdited, useUnicode))
	case eventPostDeleted:
		return utils.AppendMessageSuffix(text, utils.FormatActionSuffix(utils.SuffixDeleted, useUnicode))
	default:
		return text
	}
}

func (s *Signal) formatSummary(msg string) string {
	if msg == "" {
		return ""
	}

	if s.cfg == nil {
		return utils.FormatAndShortenSummary(msg, utils.SummaryOpts{})
	}

	sc := s.cfg.Signal()
	fc := &sc.Formatter
	unicode := fc.Unicode

	blockquoteChar := "|"

	switch {
	case fc.DisableMarkdownBlockQuote || fc.DisableMarkdown:
		blockquoteChar = utils.BlockQuoteCharDefault
	case fc.MarkdownBlockQuoteChar != "":
		blockquoteChar = fc.MarkdownBlockQuoteChar
	case unicode:
		blockquoteChar = "▕"
	}

	summary := utils.FormatAndShortenSummary(msg, utils.SummaryOpts{
		DisableMarkdown: fc.DisableMarkdown,
		DisableEmoji:    fc.DisableEmoji,
		CustomEmoji:     fc.CustomEmoji,
		BlockquoteChar:  blockquoteChar,
		InlineCodeChar:  fc.MarkdownInlineCode,
		LinkText:        fc.MarkdownLinkText,
		LinkURL:         fc.MarkdownLinkURL,
		MaxLength:       sc.ShortenRepliesTo,
		Unicode:         unicode,
	})
	if sc.DisableDefaultMentions {
		summary = utils.SanitizeDefaultMentions(summary, unicode)
	}

	return summary
}

func (s *Signal) formatDeleteSummary(convID, msgID string) string {
	entry, found := s.history.get(convID, msgID)
	if !found || entry.deleted || entry.text == "" {
		return ""
	}

	orig := entry.text
	if body, ok := unwrapCTCPAction(orig); ok {
		orig = body
	}

	return s.formatSummary(orig)
}

type resolvedPostTexts struct {
	raw     string
	history string
	live    string
	search  string
}

func (s *Signal) resolveChatPostTexts(
	post *signalclient.ChatMessage,
	fallback []signalclient.Attachment,
	files []*bridge.File,
	msgID, eventType string,
	suppressLive bool,
) (resolvedPostTexts, bool) {
	if eventType == eventPostDeleted {
		tombstone := s.appendActionSuffix("", eventPostDeleted)
		live := tombstone

		if !suppressLive {
			live = s.appendActionSuffix(s.formatDeleteSummary(post.ConvID, msgID), eventPostDeleted)
		}

		return resolvedPostTexts{
			history: tombstone,
			live:    live,
		}, true
	}

	rawText := s.composePostTextWithAttachments(post, fallback)
	if rawText == "" && len(files) == 0 {
		return resolvedPostTexts{}, false
	}

	var formatted string
	if rawText != "" {
		formatted = s.appendActionSuffix(rawText, eventType)
	}

	searchText := rawText
	if searchText == "" && len(files) > 0 {
		searchText = s.formatAttachmentsText(post.Attachments)
	}

	return resolvedPostTexts{
		raw:     rawText,
		history: formatted,
		live:    formatted,
		search:  searchText,
	}, true
}

func computeMessageExpiry(createAt int64, expiresInSeconds uint32) time.Time {
	if expiresInSeconds == 0 {
		return time.Time{}
	}

	baseTime := time.Now()
	if createAt > 0 {
		baseTime = time.UnixMilli(createAt)
	}

	return baseTime.Add(time.Duration(expiresInSeconds) * time.Second)
}

func (s *Signal) applyExpiryToCaches(msgID string, expiresAt time.Time) {
	if msgID == "" || expiresAt.IsZero() {
		return
	}

	if s.msgMetaCache != nil {
		if meta, ok := s.msgMetaCache.Peek(msgID); ok {
			if next := minExpiry(meta.expiresAt, expiresAt); !next.Equal(meta.expiresAt) {
				meta.expiresAt = next
				s.msgMetaCache.Add(msgID, meta)
			}
		}
	}

	if s.msgLastSentCache != nil {
		if prev, ok := s.msgLastSentCache.Peek(msgID); ok {
			if next := minExpiry(prev.expiresAt, expiresAt); !next.Equal(prev.expiresAt) {
				prev.expiresAt = next
				s.msgLastSentCache.Add(msgID, prev)
			}
		}
	}

	s.attachmentStore().SetExpiry(msgID, expiresAt)
}

func (s *Signal) emitChatPost(post *signalclient.ChatMessage, eventType string, suppressLive bool) {
	sender := s.GetUser(s.ctx, post.SenderACI)
	if sender == nil {
		return
	}

	ts := post.Timestamp
	if (eventType == eventPostEdited || eventType == eventPostDeleted) && post.TargetTimestamp != 0 {
		ts = post.TargetTimestamp
	}

	msgID := encodeSignalID(post.ConvID, post.SenderACI, ts)
	if msgID == "" {
		msgID = strconv.FormatUint(ts, 10)
	}

	createAt := int64(post.Timestamp)                                   //nolint:gosec // Unix millisecond timestamps fit in int64.
	expiresAt := computeMessageExpiry(int64(ts), post.ExpiresInSeconds) //nolint:gosec // Unix millisecond timestamps fit in int64.

	var (
		files    []*bridge.File
		fallback []signalclient.Attachment
	)

	if eventType != eventPostDeleted && len(post.Attachments) > 0 {
		files, fallback = s.registerAttachments(msgID, post.Attachments, expiresAt)
	}

	texts, ok := s.resolveChatPostTexts(post, fallback, files, msgID, eventType, suppressLive)
	if !ok {
		return
	}

	s.updatePostCachesForEvent(post, eventType, msgID, ts, texts.raw, expiresAt)

	parentID := s.resolveChatPostParentID(post, eventType, msgID)
	s.dispatchChatEvent(post, sender, texts.history, texts.live, texts.search, msgID, parentID, eventType, files, ts, createAt, expiresAt, suppressLive)
}

func (s *Signal) formatAttachmentsText(atts []signalclient.Attachment) string {
	if len(atts) == 0 {
		return ""
	}

	var (
		useUnicode bool
		linkText   string
	)

	if s.cfg != nil {
		fc := s.FormatterConfig()
		useUnicode = fc.Unicode
		linkText = fc.MarkdownLinkText
	}

	return formatAttachmentMetadata(atts, useUnicode, linkText)
}

func (s *Signal) composePostText(post *signalclient.ChatMessage) string {
	if post == nil {
		return ""
	}

	return s.composePostTextWithAttachments(post, post.Attachments)
}

func (s *Signal) composePostTextWithAttachments(post *signalclient.ChatMessage, fallbackAtts []signalclient.Attachment) string {
	text := s.formatIncomingBody(post)
	if len(fallbackAtts) == 0 {
		return text
	}

	attText := s.formatAttachmentsText(fallbackAtts)
	if text == "" {
		return attText
	}

	return text + " " + attText
}

func (s *Signal) resolveChatPostParentID(post *signalclient.ChatMessage, eventType, msgID string) string {
	if post.Quote != nil && post.Quote.Timestamp != 0 {
		parentID := encodeSignalID(post.ConvID, post.Quote.AuthorACI, post.Quote.Timestamp)
		if parentID != "" && s.msgMetaCache != nil && !s.msgMetaCache.Contains(parentID) {
			s.msgMetaCache.Add(parentID, msgMeta{
				convID:    post.ConvID,
				timestamp: post.Quote.Timestamp,
				authorACI: post.Quote.AuthorACI,
				isGroup:   post.IsGroup,
			})
		}

		return parentID
	}

	if eventType == eventPostEdited || eventType == eventPostDeleted {
		if existing, ok := s.history.get(post.ConvID, msgID); ok {
			return existing.parentID
		}
	}

	return ""
}

func minExpiry(a, b time.Time) time.Time {
	switch {
	case a.IsZero():
		return b
	case b.IsZero():
		return a
	case b.Before(a):
		return b
	default:
		return a
	}
}

func (s *Signal) updatePostCachesForEvent(
	post *signalclient.ChatMessage,
	eventType, msgID string,
	ts uint64,
	rawText string,
	expiresAt time.Time,
) {
	if eventType == eventPostDeleted {
		if s.msgMetaCache != nil {
			// Retain a tombstone so self-decoding resolvePostMeta cannot resurrect
			// deleted Signal IDs via decodeSignalID.
			s.msgMetaCache.Add(msgID, msgMeta{deleted: true})
		}

		if s.msgLastSentCache != nil {
			s.msgLastSentCache.Remove(msgID)
		}

		s.attachmentStore().RevokeMessage(msgID)

		return
	}

	if s.msgMetaCache != nil {
		if existing, ok := s.msgMetaCache.Peek(msgID); ok {
			expiresAt = minExpiry(existing.expiresAt, expiresAt)
		}

		s.msgMetaCache.Add(msgID, msgMeta{
			convID:    post.ConvID,
			timestamp: ts,
			authorACI: post.SenderACI,
			isGroup:   post.IsGroup,
			expiresAt: expiresAt,
		})
	}

	if !expiresAt.IsZero() {
		s.attachmentStore().SetExpiry(msgID, expiresAt)
	}

	if eventType == eventPostEdited && s.msgLastSentCache != nil {
		if prev, ok := s.msgLastSentCache.Peek(msgID); ok {
			s.msgLastSentCache.Add(msgID, lastSentEntry{
				text:      formatLastSentText(rawText),
				expiresAt: minExpiry(prev.expiresAt, expiresAt),
			})
		}
	}
}

func (s *Signal) buildChatEvents(
	post *signalclient.ChatMessage,
	sender *bridge.UserInfo,
	historyText, liveText, msgID, parentID, eventType string,
	files []*bridge.File,
	createAt int64,
) (*bridge.Event, *bridge.Event, *bridge.UserInfo, string) {
	if post.IsGroup {
		chEv := &bridge.ChannelMessageEvent{
			Text:        historyText,
			ChannelID:   post.ConvID,
			Sender:      sender,
			ChannelType: "G",
			Files:       files,
			MessageID:   msgID,
			ParentID:    parentID,
			Event:       eventType,
			CreateAt:    createAt,
		}
		historyEv := &bridge.Event{Type: eventChannelMessage, Data: chEv}

		var liveEv *bridge.Event

		if liveText != "" {
			liveCopy := *chEv
			liveCopy.Text = liveText
			liveCopy.Files = nil
			liveEv = &bridge.Event{Type: eventChannelMessage, Data: &liveCopy}
		}

		return historyEv, liveEv, nil, "G"
	}

	receiver := s.GetMe()
	if sender.Me && !post.IsSelfNote {
		receiver = s.GetUser(s.ctx, post.ConvID)
	}

	dmEv := &bridge.DirectMessageEvent{
		Text:      historyText,
		ChannelID: post.ConvID,
		Sender:    sender,
		Receiver:  receiver,
		Files:     files,
		MessageID: msgID,
		ParentID:  parentID,
		Event:     eventType,
		CreateAt:  createAt,
	}
	historyEv := &bridge.Event{Type: eventDirectMessage, Data: dmEv}

	var liveEv *bridge.Event

	if liveText != "" {
		liveCopy := *dmEv
		liveCopy.Text = liveText
		liveCopy.Files = nil
		liveEv = &bridge.Event{Type: eventDirectMessage, Data: &liveCopy}
	}

	return historyEv, liveEv, receiver, "D"
}

func (s *Signal) dispatchChatEvent(
	post *signalclient.ChatMessage,
	sender *bridge.UserInfo,
	historyText, liveText, searchText, msgID, parentID, eventType string,
	files []*bridge.File,
	ts uint64,
	createAt int64,
	expiresAt time.Time,
	suppressLive bool,
) {
	historyEv, liveEv, receiver, channelType := s.buildChatEvents(post, sender, historyText, liveText, msgID, parentID, eventType, files, createAt)

	s.recordHistory(post.ConvID, eventType, historyEntry{
		event:     cloneBridgeEvent(historyEv),
		msgID:     msgID,
		parentID:  parentID,
		text:      searchText,
		authorACI: post.SenderACI,
		deleted:   eventType == eventPostDeleted,
		timestamp: ts,
		createAt:  createAt,
		expiresAt: expiresAt,
	})

	if suppressLive {
		return
	}

	if liveEv != nil {
		s.sendEvent(liveEv)
	}

	if len(files) > 0 {
		s.sendEvent(&bridge.Event{
			Type: "file_event",
			Data: &bridge.FileEvent{
				Receiver:    receiver,
				Sender:      sender,
				ChannelID:   post.ConvID,
				ChannelType: channelType,
				Files:       cloneBridgeFiles(files),
				MessageID:   msgID,
				ParentID:    parentID,
				CreateAt:    createAt,
			},
		})
	}
}

func (s *Signal) recordHistory(convID, eventType string, entry historyEntry) {
	if eventType == eventPostEdited || eventType == eventPostDeleted {
		s.history.update(convID, entry)

		return
	}

	s.history.add(convID, entry)
}

func formatAttachmentMetadata(atts []signalclient.Attachment, useUnicode bool, linkText string) string {
	parts := make([]string, 0, len(atts))

	for _, a := range atts {
		label := utils.FormatFileLabelWithDimensions("attachment", "📎", a.Filename, a.ContentType, uint32DimToInt(a.Width), uint32DimToInt(a.Height), int64(a.Size), useUnicode)
		parts = append(parts, utils.FormatLink(label, "", linkText, ""))
	}

	return strings.Join(parts, " ")
}
