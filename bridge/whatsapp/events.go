package whatsapp

import (
	"errors"
	"slices"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/utils"
	"github.com/matterbridge/whatsappclient"
)

const (
	eventPostEdited     = "post_edited"
	eventPostDeleted    = "post_deleted"
	eventChannelMessage = "channel_message"
	eventDirectMessage  = "direct_message"
)

func (w *WhatsApp) handleWhatsApp() {
	for {
		select {
		case <-w.done:
			return
		case msg, ok := <-w.wc.MessageChan:
			if !ok {
				return
			}

			if msg == nil {
				continue
			}

			w.dispatchClientMessage(msg)
		}
	}
}

func (w *WhatsApp) dispatchClientMessage(msg *whatsappclient.Message) {
	switch msg.Type {
	case whatsappclient.EventPosted:
		w.handlePosted(msg)
	case whatsappclient.EventPostEdited:
		w.handlePostEdited(msg)
	case whatsappclient.EventPostDeleted:
		w.handlePostDeleted(msg)
	case whatsappclient.EventReactionAdded:
		w.handleReaction(msg, true)
	case whatsappclient.EventReactionRemoved:
		w.handleReaction(msg, false)
	case whatsappclient.EventTyping:
		w.handleTyping(msg)
	case whatsappclient.EventContactUpdate:
		changedUsers := w.rebuildNicks()
		w.emitUpdatedUsers(changedUsers)
	case whatsappclient.EventGroupUpdate:
		w.handleGroupUpdate(msg)
	case whatsappclient.EventConnected:
		w.handleConnected()
	case whatsappclient.EventDisconnected:
		w.handleDisconnected(msg.Err)
	case whatsappclient.EventLoggedOut:
		w.handleAuthExpired(msg.Err)
	case whatsappclient.EventClientOutdated:
		w.sendEvent(&bridge.Event{
			Type: "banner_change",
			Data: &bridge.BannerChangeEvent{Text: "WhatsApp client version is outdated; upgrade matterircd"},
		})
		w.handleAuthExpired(msg.Err)
	}
}

func (w *WhatsApp) handleConnected() {
	if w.loggedOut.Load() || w.ctx.Err() != nil || w.authExpired.Load() {
		return
	}

	w.connected.Store(true)
}

func (w *WhatsApp) handleDisconnected(err error) {
	if errors.Is(err, whatsappclient.ErrAuthExpired) || errors.Is(err, whatsappclient.ErrClientOutdated) {
		w.handleAuthExpired(err)

		return
	}

	if w.isClientConnected() {
		return
	}

	w.connected.Store(false)
	w.reconnectSyncNeeded.Store(true)
	w.reconnectRefreshGroups.Store(true)

	logger.Debugf("WhatsApp disconnected: %v", w.redactErr(err))
}

func (w *WhatsApp) sendEvent(ev *bridge.Event) {
	if w.eventChan == nil || w.loggedOut.Load() {
		return
	}

	select {
	case w.eventChan <- ev:
	case <-w.done:
	}
}

func (w *WhatsApp) handleTyping(msg *whatsappclient.Message) {
	if !w.cfg.Current().EnableTyping || msg.ConvID == "" || msg.UserID == "" {
		return
	}

	sender := w.GetUser(w.ctx, msg.UserID)
	if sender == nil || sender.Me {
		return
	}

	channelType := "D"
	receiver := w.GetMe()

	if msg.IsGroup {
		channelType = "G"
		receiver = nil
	}

	w.sendEvent(&bridge.Event{
		Type: "typing",
		Data: &bridge.TypingEvent{
			ChannelID:   msg.ConvID,
			Sender:      sender,
			Receiver:    receiver,
			ChannelType: channelType,
		},
	})
}

func (w *WhatsApp) handleGroupUpdate(msg *whatsappclient.Message) {
	g := msg.Group
	if g == nil || g.ID == "" {
		return
	}

	prev := w.swapGroupSnapshot(g)
	renamed, changedUsers := w.rebuildNamesWithDiff()

	if prev == nil {
		if w.evictGroupIfRemoved(g, renamed) {
			w.emitUpdatedUsers(changedUsers)

			return
		}

		// Emit displaced-channel renames before the new group's ChannelCreateEvent
		// so IRC parts/renames any displaced channel before joining the new one.
		w.emitRenamedChannels(renamed, g.ID)
		w.sendEvent(&bridge.Event{
			Type: "channel_create",
			Data: &bridge.ChannelCreateEvent{
				ChannelID: g.ID,
				Name:      "#" + w.channelNameByID(g.ID),
			},
		})
		w.emitUpdatedUsers(changedUsers)

		return
	}

	actor := w.GetUser(w.ctx, msg.UserID)
	w.emitGroupMembershipDiff(g.ID, actor, prev.Members, g.Members)

	if w.evictGroupIfRemoved(g, renamed) {
		w.emitUpdatedUsers(changedUsers)

		return
	}

	w.emitGroupMetadataUpdates(msg, prev, g, renamed)
	w.emitUpdatedUsers(changedUsers)
}

func (w *WhatsApp) emitGroupMetadataUpdates(
	msg *whatsappclient.Message,
	prev, g *whatsappclient.Group,
	renamed []string,
) {
	if prev.Description != g.Description {
		w.sendEvent(&bridge.Event{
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
		w.emitRenamedChannels(renamed, g.ID)
		w.sendEvent(&bridge.Event{
			Type: "channel_update",
			Data: &bridge.ChannelUpdateEvent{
				ChannelID:   g.ID,
				Name:        w.channelNameByID(g.ID),
				DisplayName: g.Title,
			},
		})

		return
	}

	w.emitRenamedChannels(renamed, "")
}

func (w *WhatsApp) evictGroupIfRemoved(g *whatsappclient.Group, prevRenamed []string) bool {
	if w.wc == nil {
		return false
	}

	me := w.wc.Me()
	if me == nil || me.JID == "" || slices.Contains(g.Members, me.JID) {
		return false
	}

	w.wc.RemoveGroup(g.ID)

	w.namesMu.Lock()
	delete(w.groupSnapshots, g.ID)
	w.namesMu.Unlock()

	evictRenamed := w.rebuildNames()
	allRenamed := mergeUniqueStrings(prevRenamed, evictRenamed)
	w.emitRenamedChannels(allRenamed, g.ID)

	return true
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

func (w *WhatsApp) emitGroupMembershipDiff(groupID string, actor *bridge.UserInfo, oldMembers, newMembers []string) {
	added, removed := diffGroupMembers(oldMembers, newMembers)
	now := time.Now().UnixMilli()

	if len(added) > 0 {
		users := w.resolveUserInfos(added)
		if len(users) > 0 {
			w.sendEvent(&bridge.Event{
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
		users := w.resolveUserInfos(removed)
		if len(users) > 0 {
			w.sendEvent(&bridge.Event{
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

func (w *WhatsApp) emitUpdatedUsers(jids []string) {
	if w.wc == nil || !w.initialLoginDone.Load() || w.loggedOut.Load() {
		return
	}

	for _, jid := range jids {
		if u := w.GetUser(w.ctx, jid); u != nil {
			w.sendEvent(&bridge.Event{
				Type: "user_updated",
				Data: &bridge.UserUpdateEvent{
					User: u,
				},
			})
		}
	}
}

func (w *WhatsApp) resolveUserInfos(jids []string) []*bridge.UserInfo {
	users := make([]*bridge.UserInfo, 0, len(jids))
	for _, jid := range jids {
		if u := w.GetUser(w.ctx, jid); u != nil {
			users = append(users, u)
		}
	}

	return users
}

func (w *WhatsApp) emitRenamedChannels(renamed []string, skipID string) {
	for _, id := range renamed {
		if id == skipID {
			continue
		}

		displayName := ""

		if w.wc != nil {
			if grp := w.wc.GetGroup(id); grp != nil {
				displayName = grp.Title
			}
		}

		w.sendEvent(&bridge.Event{
			Type: "channel_update",
			Data: &bridge.ChannelUpdateEvent{
				ChannelID:   id,
				Name:        w.channelNameByID(id),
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

func (w *WhatsApp) handlePosted(msg *whatsappclient.Message) {
	if msg.Post == nil {
		return
	}

	w.emitChatPost(msg.Post, "posted", false)
}

func (w *WhatsApp) handlePostEdited(msg *whatsappclient.Message) {
	post := msg.Post
	if post == nil {
		return
	}

	suppressLive := w.isOwnModifiedSuppressed(post.SenderJID)
	w.emitChatPost(post, eventPostEdited, suppressLive)
}

func (w *WhatsApp) handlePostDeleted(msg *whatsappclient.Message) {
	post := msg.Post
	if post == nil {
		return
	}

	waID := post.ID
	if post.TargetID != "" {
		waID = post.TargetID
	}

	msgID := encodeWhatsAppID(post.ConvID, waID)
	if msgID == "" {
		msgID = waID
	}

	w.attachmentStore().RevokeMessage(msgID)

	suppressLive := w.isOwnModifiedSuppressed(post.SenderJID)
	w.emitChatPost(post, eventPostDeleted, suppressLive)
}

func (w *WhatsApp) isOwnModifiedSuppressed(senderJID string) bool {
	if !w.cfg.WhatsApp().DisableShowOwnModified || w.wc == nil {
		return false
	}

	me := w.wc.Me()

	return me != nil && senderJID == me.JID
}

func (w *WhatsApp) handleReaction(msg *whatsappclient.Message, added bool) {
	post := msg.Post
	if post == nil {
		return
	}

	sender := w.GetUser(w.ctx, post.SenderJID)
	if sender == nil {
		return
	}

	if sender.Me && !w.cfg.WhatsApp().ShowOwnReactions {
		return
	}

	w.emitReactionEvent(post.ConvID, post.IsGroup, post.IsSelfNote, sender, post.TargetAuthorJID, post.TargetID, post.Emoji, added)
}

func (w *WhatsApp) emitReactionEvent(convID string, isGroup, isSelfNote bool, sender *bridge.UserInfo, targetAuthorJID, targetWaID, emoji string, added bool) {
	targetID := encodeWhatsAppID(convID, targetWaID)
	if targetID != "" && targetWaID != "" && w.msgMetaCache != nil && !w.msgMetaCache.Contains(targetID) {
		w.msgMetaCache.Add(targetID, msgMeta{
			convID:    convID,
			waMsgID:   targetWaID,
			authorJID: targetAuthorJID,
			isGroup:   isGroup,
		})
	}

	channelType := "D"

	if isGroup {
		channelType = "G"
	}

	var receiver *bridge.UserInfo
	if !isGroup {
		receiver = w.GetMe()
		if sender.Me && !isSelfNote {
			receiver = w.GetUser(w.ctx, convID)
		}
	}

	var parentUser *bridge.UserInfo
	if targetAuthorJID != "" {
		parentUser = w.GetUser(w.ctx, targetAuthorJID)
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
		w.sendEvent(&bridge.Event{Type: "reaction_add", Data: &data})

		return
	}

	rm := bridge.ReactionRemoveEvent(data)
	w.sendEvent(&bridge.Event{Type: "reaction_remove", Data: &rm})
}

func (w *WhatsApp) hasDownloadableAttachment(atts []whatsappclient.Attachment) bool {
	return slices.ContainsFunc(atts, w.isAttachmentDownloadable)
}

func (w *WhatsApp) hasRegisteredAttachments(msgID string) bool {
	infos, err := w.attachmentStore().List(msgID)

	return err == nil && len(infos) > 0
}

func (w *WhatsApp) shouldRegisterPostAttachments(eventType, msgID string, atts []whatsappclient.Attachment) bool {
	if eventType == eventPostDeleted || len(atts) == 0 {
		return false
	}

	return eventType != eventPostEdited || w.hasDownloadableAttachment(atts) || !w.hasRegisteredAttachments(msgID)
}

func (w *WhatsApp) clampedMessageExpiry(eventType, convID, msgID string, createAt int64, expiresIn uint32) time.Time {
	expiresAt := computeMessageExpiry(createAt, expiresIn)
	if eventType == eventPostDeleted {
		return expiresAt
	}

	if w.msgMetaCache != nil {
		if existing, ok := w.msgMetaCache.Peek(msgID); ok && !existing.expiresAt.IsZero() {
			return minExpiry(existing.expiresAt, expiresAt)
		}
	}

	if entry, ok := w.history.get(convID, msgID); ok {
		return minExpiry(entry.expiresAt, expiresAt)
	}

	return expiresAt
}

func (w *WhatsApp) registerPostAttachments(
	eventType, msgID string,
	atts []whatsappclient.Attachment,
	expiresAt time.Time,
) ([]*bridge.File, []whatsappclient.Attachment) {
	if !w.shouldRegisterPostAttachments(eventType, msgID, atts) {
		return nil, nil
	}

	return w.registerAttachments(msgID, atts, expiresAt)
}

func (w *WhatsApp) buildHistoryChatEvent(
	post *whatsappclient.ChatMessage,
	sender *bridge.UserInfo,
	msgID, parentID, eventType string,
	createAt int64,
) *bridge.Event {
	if post.IsGroup {
		return &bridge.Event{
			Type: eventChannelMessage,
			Data: &bridge.ChannelMessageEvent{
				ChannelID:   post.ConvID,
				Sender:      sender,
				ChannelType: "G",
				MessageID:   msgID,
				ParentID:    parentID,
				Event:       eventType,
				CreateAt:    createAt,
			},
		}
	}

	receiver := w.GetMe()
	if sender.Me && !post.IsSelfNote {
		receiver = w.GetUser(w.ctx, post.ConvID)
	}

	return &bridge.Event{
		Type: eventDirectMessage,
		Data: &bridge.DirectMessageEvent{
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

func (w *WhatsApp) updateHistoryForEmptyEdit(
	post *whatsappclient.ChatMessage,
	sender *bridge.UserInfo,
	msgID, waID string,
	createAt int64,
	expiresAt time.Time,
) {
	parentID := w.resolveChatPostParentID(post, eventPostEdited, msgID)
	historyEv := w.buildHistoryChatEvent(post, sender, msgID, parentID, eventPostEdited, createAt)
	w.recordHistory(post.ConvID, eventPostEdited, historyEntry{
		event:     cloneBridgeEvent(historyEv),
		msgID:     msgID,
		waMsgID:   waID,
		parentID:  parentID,
		text:      w.formatAttachmentsText(post.Attachments),
		authorJID: post.SenderJID,
		isGroup:   post.IsGroup,
		createAt:  createAt,
		expiresAt: expiresAt,
	})
}

func (w *WhatsApp) emitChatPost(post *whatsappclient.ChatMessage, eventType string, suppressLive bool) {
	sender := w.GetUser(w.ctx, post.SenderJID)
	if sender == nil {
		return
	}

	waID := post.ID
	if (eventType == eventPostEdited || eventType == eventPostDeleted) && post.TargetID != "" {
		waID = post.TargetID
	}

	msgID := encodeWhatsAppID(post.ConvID, waID)
	if msgID == "" {
		msgID = waID
	}

	createAt := normalizeTimestampMillis(post.Timestamp)
	expiresAt := w.clampedMessageExpiry(eventType, post.ConvID, msgID, createAt, post.ExpiresInSeconds)
	files, fallback := w.registerPostAttachments(eventType, msgID, post.Attachments, expiresAt)

	texts, ok := w.resolveChatPostTexts(post, fallback, files, msgID, eventType, suppressLive)
	if !ok {
		if eventType == eventPostEdited {
			w.updatePostCachesForEvent(post, eventType, msgID, waID, post.SenderJID, "", expiresAt)
			w.updateHistoryForEmptyEdit(post, sender, msgID, waID, createAt, expiresAt)
		}

		return
	}

	authorJID := post.SenderJID
	if eventType == eventPostDeleted && post.TargetAuthorJID != "" {
		authorJID = post.TargetAuthorJID
	}

	w.updatePostCachesForEvent(post, eventType, msgID, waID, authorJID, texts.raw, expiresAt)

	parentID := w.resolveChatPostParentID(post, eventType, msgID)
	w.dispatchChatEvent(post, sender, texts.history, texts.live, texts.search, msgID, parentID, eventType, files, createAt, expiresAt, suppressLive)
}

func (w *WhatsApp) resolveChatPostParentID(post *whatsappclient.ChatMessage, eventType, msgID string) string {
	if post.Quote != nil && post.Quote.ID != "" {
		parentID := encodeWhatsAppID(post.ConvID, post.Quote.ID)
		if parentID != "" && w.msgMetaCache != nil && !w.msgMetaCache.Contains(parentID) {
			w.msgMetaCache.Add(parentID, msgMeta{
				convID:    post.ConvID,
				waMsgID:   post.Quote.ID,
				authorJID: post.Quote.AuthorJID,
				isGroup:   post.IsGroup,
			})
		}

		return parentID
	}

	if eventType == eventPostEdited || eventType == eventPostDeleted {
		if existing, ok := w.history.get(post.ConvID, msgID); ok {
			return existing.parentID
		}
	}

	return ""
}

func normalizeTimestampMillis(ts int64) int64 {
	if ts <= 0 {
		return time.Now().UnixMilli()
	}

	return ts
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

func (w *WhatsApp) updateLastSentCacheOnEdit(post *whatsappclient.ChatMessage, msgID, text string, expiresAt time.Time) {
	if w.msgLastSentCache == nil {
		return
	}

	prev, ok := w.msgLastSentCache.Peek(msgID)
	if !ok {
		return
	}

	formatted := formatLastSentText(text)
	if formatted == "" {
		formatted = formatLastSentText(w.formatAttachmentsText(post.Attachments))
	}

	clampedExp := minExpiry(prev.expiresAt, expiresAt)
	if formatted == "" || (!clampedExp.IsZero() && !clampedExp.After(time.Now())) {
		w.msgLastSentCache.Remove(msgID)

		return
	}

	w.msgLastSentCache.Add(msgID, lastSentEntry{
		text:      formatted,
		expiresAt: clampedExp,
	})
}

func (w *WhatsApp) updatePostCachesForEvent(
	post *whatsappclient.ChatMessage,
	eventType, msgID, waID, authorJID, text string,
	expiresAt time.Time,
) {
	if eventType == eventPostDeleted {
		if w.msgMetaCache != nil {
			w.msgMetaCache.Remove(msgID)
		}

		if w.msgLastSentCache != nil {
			w.msgLastSentCache.Remove(msgID)
		}

		w.attachmentStore().RevokeMessage(msgID)

		return
	}

	if w.msgMetaCache != nil {
		if existing, ok := w.msgMetaCache.Peek(msgID); ok {
			expiresAt = minExpiry(existing.expiresAt, expiresAt)
		}

		if !expiresAt.IsZero() && !expiresAt.After(time.Now()) {
			w.msgMetaCache.Remove(msgID)
		} else {
			w.msgMetaCache.Add(msgID, msgMeta{
				convID:    post.ConvID,
				waMsgID:   waID,
				authorJID: authorJID,
				isGroup:   post.IsGroup,
				expiresAt: expiresAt,
			})
		}
	}

	if !expiresAt.IsZero() {
		w.attachmentStore().SetExpiry(msgID, expiresAt)
	}

	if eventType == eventPostEdited {
		w.updateLastSentCacheOnEdit(post, msgID, text, expiresAt)
	}
}

func (w *WhatsApp) appendActionSuffix(text, eventType string) string {
	useUnicode := w.cfg != nil && w.cfg.WhatsApp().Formatter.Unicode

	switch eventType {
	case eventPostEdited:
		return utils.AppendMessageSuffix(text, utils.FormatActionSuffix(utils.SuffixEdited, useUnicode))
	case eventPostDeleted:
		return utils.AppendMessageSuffix(text, utils.FormatActionSuffix(utils.SuffixDeleted, useUnicode))
	default:
		return text
	}
}

func (w *WhatsApp) formatSummary(msg string) string {
	if msg == "" {
		return ""
	}

	if w.cfg == nil {
		return utils.FormatAndShortenSummary(msg, utils.SummaryOpts{})
	}

	wc := w.cfg.WhatsApp()
	fc := &wc.Formatter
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
		MaxLength:       wc.ShortenRepliesTo,
		Unicode:         unicode,
	})
	if wc.DisableDefaultMentions {
		summary = utils.SanitizeDefaultMentions(summary, unicode)
	}

	return summary
}

func (w *WhatsApp) formatDeleteSummary(convID, msgID string) string {
	entry, found := w.history.get(convID, msgID)
	if !found || entry.deleted || entry.text == "" {
		return ""
	}

	orig := entry.text
	if body, ok := unwrapCTCPAction(orig); ok {
		orig = body
	}

	return w.formatSummary(orig)
}

type resolvedPostTexts struct {
	raw     string
	history string
	live    string
	search  string
}

func (w *WhatsApp) resolveChatPostTexts(
	post *whatsappclient.ChatMessage,
	fallback []whatsappclient.Attachment,
	files []*bridge.File,
	msgID, eventType string,
	suppressLive bool,
) (resolvedPostTexts, bool) {
	if eventType == eventPostDeleted {
		tombstone := w.appendActionSuffix("", eventPostDeleted)
		live := tombstone

		if !suppressLive {
			live = w.appendActionSuffix(w.formatDeleteSummary(post.ConvID, msgID), eventPostDeleted)
		}

		return resolvedPostTexts{
			history: tombstone,
			live:    live,
		}, true
	}

	rawText := w.composePostTextWithAttachments(post, fallback)
	if rawText == "" && len(files) == 0 {
		return resolvedPostTexts{}, false
	}

	var formatted string
	if rawText != "" {
		formatted = w.appendActionSuffix(rawText, eventType)
	}

	searchText := rawText
	if searchText == "" && len(files) > 0 {
		searchText = w.formatAttachmentsText(post.Attachments)
	}

	return resolvedPostTexts{
		raw:     rawText,
		history: formatted,
		live:    formatted,
		search:  searchText,
	}, true
}

func (w *WhatsApp) formatAttachmentsText(atts []whatsappclient.Attachment) string {
	if len(atts) == 0 {
		return ""
	}

	var (
		useUnicode bool
		linkText   string
	)

	if w.cfg != nil {
		fc := w.FormatterConfig()
		useUnicode = fc.Unicode
		linkText = fc.MarkdownLinkText
	}

	return formatAttachmentMetadata(atts, useUnicode, linkText)
}

func (w *WhatsApp) composePostText(post *whatsappclient.ChatMessage) string {
	if post == nil {
		return ""
	}

	return w.composePostTextWithAttachments(post, post.Attachments)
}

func (w *WhatsApp) composePostTextWithAttachments(post *whatsappclient.ChatMessage, fallbackAtts []whatsappclient.Attachment) string {
	text := w.formatIncomingBody(post)
	if len(fallbackAtts) == 0 {
		return text
	}

	attText := w.formatAttachmentsText(fallbackAtts)
	if text == "" {
		return attText
	}

	return text + " " + attText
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

func (w *WhatsApp) buildChatEvents(
	post *whatsappclient.ChatMessage,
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

	receiver := w.GetMe()
	if sender.Me && !post.IsSelfNote {
		receiver = w.GetUser(w.ctx, post.ConvID)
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

func (w *WhatsApp) dispatchChatEvent(
	post *whatsappclient.ChatMessage,
	sender *bridge.UserInfo,
	historyText, liveText, searchText, msgID, parentID, eventType string,
	files []*bridge.File,
	createAt int64,
	expiresAt time.Time,
	suppressLive bool,
) {
	createAt = normalizeTimestampMillis(createAt)
	historyEv, liveEv, receiver, channelType := w.buildChatEvents(post, sender, historyText, liveText, msgID, parentID, eventType, files, createAt)

	waID := post.ID
	if (eventType == eventPostEdited || eventType == eventPostDeleted) && post.TargetID != "" {
		waID = post.TargetID
	}

	w.recordHistory(post.ConvID, eventType, historyEntry{
		event:     cloneBridgeEvent(historyEv),
		msgID:     msgID,
		waMsgID:   waID,
		parentID:  parentID,
		text:      searchText,
		authorJID: post.SenderJID,
		isGroup:   post.IsGroup,
		deleted:   eventType == eventPostDeleted,
		createAt:  createAt,
		expiresAt: expiresAt,
	})

	if suppressLive {
		return
	}

	if liveEv != nil {
		w.sendEvent(liveEv)
	}

	if len(files) > 0 {
		w.sendEvent(&bridge.Event{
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

func (w *WhatsApp) recordHistory(convID, eventType string, entry historyEntry) {
	if eventType == eventPostEdited || eventType == eventPostDeleted {
		w.history.update(convID, entry)

		return
	}

	w.history.add(convID, entry)
}
