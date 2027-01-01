package googlechat

import (
	"cmp"
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	"github.com/matterbridge/googlechatclient"
	"github.com/sirupsen/logrus"
)

var googleChatBroadcastMentionRegexp = regexp.MustCompile(`(?i)(?:^|\s)@(?:all|channel|here|everyone)\b`)

const (
	systemUser       = "system"
	eventPostDeleted = "post_deleted"

	channelTypeDirect = "D"
	channelTypePublic = "O"
	channelTypeGroup  = "G"

	eventSyncTimeout = 10 * time.Second

	blockquoteCharNonUnicode = "|"
	blockquoteCharUnicode    = "▕"
	previewCharNonUnicode    = "|"
	previewCharUnicode       = "🮇"
	previewSpaceNonUnicode   = " "
	previewSpaceUnicode      = "\u00a0"
)

func (g *GoogleChat) handleGoogleChat() {
	for {
		if g.loggedOut.Load() {
			return
		}

		select {
		case <-g.done:
			return
		case msg, ok := <-g.gc.MessageChan:
			if !ok {
				return
			}

			if msg == nil || g.loggedOut.Load() {
				continue
			}

			g.dispatchClientMessage(msg)
		}
	}
}

func (g *GoogleChat) dispatchClientMessage(msg *googlechatclient.Message) {
	switch msg.Type {
	case googlechatclient.EventPosted:
		g.handlePosted(msg)
	case googlechatclient.EventPostEdited:
		g.handlePostEdited(msg)
	case googlechatclient.EventPostDeleted:
		g.handlePostDeleted(msg)
	case googlechatclient.EventReactionAdded:
		g.handleReaction(msg, true)
	case googlechatclient.EventReactionRemoved:
		g.handleReaction(msg, false)
	case googlechatclient.EventTyping:
		g.handleTyping(msg)
	case googlechatclient.EventChannelTopic:
		g.handleTopicChange(msg)
	case googlechatclient.EventMemberAdded:
		g.handleMemberChange(msg, true)
	case googlechatclient.EventMemberRemoved:
		g.handleMemberChange(msg, false)
	case googlechatclient.EventConversationUpdate:
		g.handleConversationUpdate(msg)
	case googlechatclient.EventChannelDelete:
		g.handleChannelDelete(msg)
	case googlechatclient.EventPresenceChange:
		g.handlePresenceChange(msg)
	case googlechatclient.EventConnected:
		g.handleConnected()
	case googlechatclient.EventDisconnected:
		g.handleDisconnected(msg.Err)
	}
}

func (g *GoogleChat) handleConnected() {
	if g.loggedOut.Load() || g.ctx.Err() != nil || g.authExpired.Load() {
		g.connected.Store(false)

		return
	}

	if g.gc != nil && !g.gc.WsConnected() {
		return
	}

	g.connected.Store(true)
}

func (g *GoogleChat) handleDisconnected(err error) {
	if errors.Is(err, googlechatclient.ErrAuthExpired) {
		g.authExpired.Store(true)
		g.connected.Store(false)
		g.closeTokenWrites()
	} else if g.gc == nil || !g.gc.WsConnected() {
		g.connected.Store(false)
	}

	if logger != nil {
		logger.Debugf("WebChannel disconnected: %v", g.redactErr(err))
	}
}

func (g *GoogleChat) sendEvent(ev *bridge.Event) {
	if g.eventChan == nil || g.loggedOut.Load() {
		return
	}

	select {
	case g.eventChan <- ev:
	case <-g.done:
	}
}

func (g *GoogleChat) handlePosted(msg *googlechatclient.Message) {
	post := msg.Post
	if post == nil {
		return
	}

	// Suppress echoes of messages sent by this IRC session.
	if g.gc.IsOwnMessageEcho(post.ID, post.ClientMessageID) {
		return
	}

	g.ensureConversationSynced(g.ctx, post.ConversationID)

	ev := g.chatMessageToEvent(g.ctx, post, "posted")
	if ev != nil && (len(post.Attachments) == 0 || hasNonEmptyEventText(ev)) {
		g.sendEvent(ev)
	}

	if len(post.Attachments) > 0 {
		g.emitFileEvent(post)
	}
}

func hasNonEmptyEventText(ev *bridge.Event) bool {
	switch d := ev.Data.(type) {
	case *bridge.ChannelMessageEvent:
		return d.Text != ""
	case *bridge.DirectMessageEvent:
		return d.Text != ""
	default:
		return true
	}
}

func (g *GoogleChat) handlePostEdited(msg *googlechatclient.Message) {
	post := msg.Post
	if post == nil {
		return
	}

	encodedID := encodeGoogleChatID(post.ID)
	g.updateLastSentIfPresent(encodedID, post.ContentText)

	if post.RootMessageID == "" && g.msgParentCache != nil {
		if cached, ok := g.msgParentCache.Get(encodedID); ok && cached.RootID != "" && cached.RootID != encodedID {
			cp := *post
			cp.RootMessageID = cached.RootID
			post = &cp
		}
	}

	rc := g.cfg.Current()
	if rc.GoogleChat.DisableShowOwnModified && g.isOwnUserID(post.FromID) {
		isDM := g.isDMConversation(post.ConversationID)
		g.rememberMessageMeta(post.ID, post.ConversationID, cmp.Or(post.TopicID, post.RootMessageID), isDM)

		parentID := ""
		if post.RootMessageID != "" {
			parentID = encodeGoogleChatID(post.RootMessageID)
			g.rememberMessageMeta(post.RootMessageID, post.ConversationID, post.RootMessageID, isDM)
		}

		sender := g.GetMe()
		if sender == nil {
			sender = g.resolveUserInfo(g.ctx, post.FromID, post.DisplayName)
		}

		if sender != nil {
			g.cachePostContext(encodedID, parentID, sender, post.ContentText, rc.GoogleChat.ShortenRepliesTo)
		}

		return
	}

	g.ensureConversationSynced(g.ctx, post.ConversationID)

	ev := g.chatMessageToEvent(g.ctx, post, "post_edited")
	if ev != nil {
		g.sendEvent(ev)
	}
}

func (g *GoogleChat) handlePostDeleted(msg *googlechatclient.Message) {
	post := msg.Post
	if post == nil {
		return
	}

	encodedID := encodeGoogleChatID(post.ID)
	g.removeLastSent(encodedID)
	g.removeMessageMeta(post.ID)

	if g.msgParentCache != nil {
		if cached, ok := g.msgParentCache.Get(encodedID); ok {
			post = enrichDeletedPost(post, encodedID, cached)
		}

		g.msgParentCache.Remove(encodedID)
	}

	rc := g.cfg.Current()
	if rc.GoogleChat.DisableShowOwnModified && g.isOwnUserID(post.FromID) {
		return
	}

	g.ensureConversationSynced(g.ctx, post.ConversationID)

	ev := g.chatMessageToEvent(g.ctx, post, eventPostDeleted)
	if ev != nil {
		g.sendEvent(ev)
	}
}

func enrichDeletedPost(post *googlechatclient.ChatMessage, encodedID string, cached CachedPost) *googlechatclient.ChatMessage {
	needText := post.ContentText == "" && cached.ReplyMsg != ""
	needAuthor := post.FromID == "" && cached.ParentUser != nil && cached.ParentUser.User != ""
	needRoot := post.RootMessageID == "" && cached.RootID != "" && cached.RootID != encodedID

	if !needText && !needAuthor && !needRoot {
		return post
	}

	cp := *post
	if needText {
		cp.ContentText = cached.ReplyMsg
	}

	if needAuthor {
		cp.FromID = cached.ParentUser.User
		if cp.DisplayName == "" {
			cp.DisplayName = cmp.Or(cached.ParentUser.Real, cached.ParentUser.Nick)
		}
	}

	if needRoot {
		cp.RootMessageID = cached.RootID
	}

	return &cp
}

func (g *GoogleChat) handleReaction(msg *googlechatclient.Message, added bool) {
	rc := g.cfg.Current()

	if msg.Reaction == nil {
		return
	}

	r := msg.Reaction
	isOwn := g.isOwnUserID(r.UserID)

	if !rc.GoogleChat.ShowOwnReactions && isOwn {
		return
	}

	g.ensureConversationSynced(g.ctx, r.ConversationID)

	sender := g.resolveUserInfo(g.ctx, r.UserID, "")
	if sender == nil {
		return
	}

	isDM := g.isDMConversation(r.ConversationID)
	encodedMsgID := encodeGoogleChatID(r.MessageID)
	g.rememberMessageMeta(r.MessageID, r.ConversationID, r.TopicID, isDM)

	parentID := ""
	if r.RootMessageID != "" {
		parentID = encodeGoogleChatID(r.RootMessageID)
		g.rememberMessageMeta(r.RootMessageID, r.ConversationID, r.RootMessageID, isDM)
	}

	parentUser, replySuffix := g.buildReactionReplySuffix(encodedMsgID, msg.Post, rc)

	evData := &bridge.ReactionAddEvent{
		Receiver:    g.dmReceiverFor(g.ctx, r.ConversationID, sender),
		Sender:      sender,
		ChannelID:   r.ConversationID,
		MessageID:   encodedMsgID,
		Reaction:    r.Key,
		ChannelType: g.bridgeChannelType(r.ConversationID),
		ParentUser:  parentUser,
		Message:     replySuffix,
		ParentID:    parentID,
	}

	if added {
		g.sendEvent(&bridge.Event{Type: "reaction_add", Data: evData})

		return
	}

	rem := bridge.ReactionRemoveEvent(*evData)
	g.sendEvent(&bridge.Event{Type: "reaction_remove", Data: &rem})
}

func (g *GoogleChat) buildReactionReplySuffix(encodedMsgID string, post *googlechatclient.ChatMessage, rc *config.RuntimeConfig) (*bridge.UserInfo, string) {
	if rc.GoogleChat.HideReactions {
		return nil, ""
	}

	parentUser, parentText := g.reactionParentContext(encodedMsgID, post, rc.GoogleChat.ShortenRepliesTo)
	if rc.GoogleChat.HideReplies || parentText == "" {
		return parentUser, ""
	}

	if rc.GoogleChat.DisableDefaultMentions {
		parentText = utils.SanitizeDefaultMentions(parentText, rc.GoogleChat.Formatter.Unicode)
	}

	if parentUser != nil && parentUser.Nick != "" {
		return parentUser, " (re @" + parentUser.Nick + ": " + parentText + ")"
	}

	return parentUser, " (re: " + parentText + ")"
}

func (g *GoogleChat) reactionParentContext(encodedMsgID string, post *googlechatclient.ChatMessage, shorten int) (*bridge.UserInfo, string) {
	if cached, ok := g.msgParentCache.Get(encodedMsgID); ok {
		return cached.ParentUser, cached.ReplyMsg
	}

	if post == nil {
		rawID, ok := decodeGoogleChatID(encodedMsgID)
		if ok {
			post = g.gc.GetCachedPost(rawID)
		}
	}

	if post == nil {
		return nil, ""
	}

	return g.resolveUserInfo(g.ctx, post.FromID, post.DisplayName), g.formatSummary(post.ContentText, shorten)
}

func (g *GoogleChat) handleTyping(msg *googlechatclient.Message) {
	if !g.cfg.Current().EnableTyping || msg.Channel == "" || g.isOwnUserID(msg.UserID) {
		return
	}

	sender := g.userInfoFromCacheWithFallback(msg.UserID, msg.Username)
	if sender == nil {
		return
	}

	parentID := ""
	if msg.Topic != "" {
		parentID = encodeGoogleChatID(msg.Topic)
	}

	if logger != nil && logger.Logger != nil && logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
		excluded := false

		if g.cfg != nil {
			brCfg := &g.cfg.Current().GoogleChat.Bridge
			excluded = brCfg.IsLogExcludedUser(sender.Nick, sender.Username, sender.User, sender.Ident, msg.UserID, msg.Username) ||
				g.isLogExcludedChannel(msg.Channel)
		}

		if !excluded {
			logger.Tracef("Received typing from %s in %s (topic=%s)", sender.Nick, msg.Channel, msg.Topic)
		}
	}

	g.sendEvent(&bridge.Event{
		Type: "typing",
		Data: &bridge.TypingEvent{
			ChannelID:   msg.Channel,
			ChannelType: g.bridgeChannelType(msg.Channel),
			Receiver:    g.dmReceiverFromCache(msg.Channel, sender),
			Sender:      sender,
			ParentID:    parentID,
		},
	})
}

func (g *GoogleChat) handleTopicChange(msg *googlechatclient.Message) {
	if msg.Channel == "" {
		return
	}

	g.ensureConversationSynced(g.ctx, msg.Channel)

	g.sendEvent(&bridge.Event{
		Type: "channel_topic",
		Data: &bridge.ChannelTopicEvent{
			Text:      msg.Topic,
			ChannelID: msg.Channel,
			UserID:    msg.UserID,
		},
	})
}

func (g *GoogleChat) handleMemberChange(msg *googlechatclient.Message, added bool) {
	if msg.Channel == "" || len(msg.Members) == 0 || g.isDMConversation(msg.Channel) {
		return
	}

	g.ensureConversationSynced(g.ctx, msg.Channel)

	if g.isDMConversation(msg.Channel) {
		return
	}

	g.batchResolveUsers(g.ctx, msg.UserID, msg.Members)

	renamed, changedUsers := g.rebuildNamesWithDiff()
	if added {
		g.emitRenamedChannels(renamed, "")
	}

	g.emitUpdatedUsers(changedUsers)

	actor := g.userInfoFromCache(msg.UserID)
	users := make([]*bridge.UserInfo, 0, len(msg.Members))

	for _, uid := range msg.Members {
		if info := g.userInfoFromCache(uid); info != nil {
			users = append(users, info)
		}
	}

	if len(users) == 0 {
		if !added {
			g.emitRenamedChannels(renamed, "")
		}

		return
	}

	g.emitMemberChangeEvent(msg, added, actor, users)

	if !added {
		g.emitRenamedChannels(renamed, "")
	}
}

func (g *GoogleChat) emitMemberChangeEvent(msg *googlechatclient.Message, added bool, actor *bridge.UserInfo, users []*bridge.UserInfo) {
	ts := msg.Timestamp.UnixMilli()
	if msg.Timestamp.IsZero() || ts <= 0 {
		ts = time.Now().UnixMilli()
	}

	if added {
		g.sendEvent(&bridge.Event{
			Type: "channel_add",
			Data: &bridge.ChannelAddEvent{
				Adder:     actor,
				Added:     users,
				ChannelID: msg.Channel,
				CreateAt:  ts,
			},
		})

		return
	}

	g.sendEvent(&bridge.Event{
		Type: "channel_remove",
		Data: &bridge.ChannelRemoveEvent{
			Remover:   actor,
			Removed:   users,
			ChannelID: msg.Channel,
			CreateAt:  ts,
		},
	})
}

func (g *GoogleChat) emitRenamedChannels(renamed []string, excludeID string) {
	g.sendRenamedChannels(renamed, excludeID, g.sendEvent)
}

func (g *GoogleChat) tryEmitRenamedChannels(renamed []string, excludeID string) {
	g.sendRenamedChannels(renamed, excludeID, g.trySendEvent)
}

func (g *GoogleChat) sendRenamedChannels(renamed []string, excludeID string, send func(*bridge.Event)) {
	for _, id := range renamed {
		if id == "" || id == excludeID {
			continue
		}

		conv := g.gc.GetChannel(id)
		if conv == nil || conv.IsHidden || conv.Type == googlechatclient.ConversationDM || conv.Type == googlechatclient.ConversationSelfNote {
			continue
		}

		send(&bridge.Event{
			Type: "channel_update",
			Data: &bridge.ChannelUpdateEvent{
				ChannelID:   conv.ID,
				Name:        g.ircChannelName(conv.ID),
				DisplayName: conv.DisplayName,
			},
		})
	}
}

func (g *GoogleChat) handleConversationUpdate(msg *googlechatclient.Message) {
	if msg.Channel == "" {
		return
	}

	renamed, changedUsers := g.rebuildNamesWithDiff()

	conv := g.gc.GetChannel(msg.Channel)
	if conv == nil || conv.IsHidden || conv.Type == googlechatclient.ConversationDM || conv.Type == googlechatclient.ConversationSelfNote {
		g.emitRenamedChannels(renamed, "")
		g.emitUpdatedUsers(changedUsers)

		return
	}

	if slices.Contains(renamed, conv.ID) {
		g.emitRenamedChannels(renamed, "")
		g.emitUpdatedUsers(changedUsers)

		return
	}

	g.emitRenamedChannels(renamed, conv.ID)

	g.sendEvent(&bridge.Event{
		Type: "channel_update",
		Data: &bridge.ChannelUpdateEvent{
			ChannelID:   conv.ID,
			Name:        g.ircChannelName(conv.ID),
			DisplayName: conv.DisplayName,
		},
	})

	g.emitUpdatedUsers(changedUsers)
}

func (g *GoogleChat) handleChannelDelete(msg *googlechatclient.Message) {
	if msg.Channel == "" {
		return
	}

	g.evictDMChannelCache(msg.Channel)

	isDM := g.isDMConversation(msg.Channel)

	g.namesMu.RLock()
	_, wasIRCChannel := g.chanByID[msg.Channel]
	g.namesMu.RUnlock()

	renamed, changedUsers := g.rebuildNamesWithDiff()

	if isDM {
		g.emitRenamedChannels(renamed, "")
		g.emitUpdatedUsers(changedUsers)

		return
	}

	conv := g.gc.GetChannel(msg.Channel)
	if wasIRCChannel || (conv != nil && conv.IsHidden) {
		g.sendEvent(&bridge.Event{
			Type: "channel_delete",
			Data: &bridge.ChannelDeleteEvent{
				ChannelID: msg.Channel,
			},
		})
	}

	// Emit un-displaced renames after retiring the deleted channel so IRC frees
	// its name before another colliding Space claims it.
	g.emitRenamedChannels(renamed, msg.Channel)
	g.emitUpdatedUsers(changedUsers)
}

func (g *GoogleChat) handlePresenceChange(msg *googlechatclient.Message) {
	if msg.UserID == "" {
		return
	}

	status := msg.Text
	if status == "" && msg.Presence != nil {
		base := googlechatclient.MapAvailabilityToStatus(msg.Presence)

		note := formatGoogleChatStatusNote(msg.Presence, time.Now())
		if note != "" {
			status = base + ": " + note
		} else {
			status = base
		}
	}

	if status == "" {
		return
	}

	g.sendEvent(&bridge.Event{
		Type: "status_change",
		Data: &bridge.StatusChangeEvent{
			UserID: msg.UserID,
			Status: status,
		},
	})
}

func (g *GoogleChat) chatMessageToEvent(ctx context.Context, post *googlechatclient.ChatMessage, eventKind string) *bridge.Event {
	if post == nil || post.ConversationID == "" {
		return nil
	}

	isDM := g.isDMConversation(post.ConversationID)

	if post.TopicChanged && !isDM && (post.ContentText == "" || post.ContentText == "Space Updated") {
		return &bridge.Event{
			Type: "channel_topic",
			Data: &bridge.ChannelTopicEvent{
				ChannelID: post.ConversationID,
				Text:      post.NewTopic,
				UserID:    post.FromID,
			},
		}
	}

	if post.IsSystem {
		return g.systemMessageToEvent(ctx, post, isDM, eventKind)
	}

	sender := g.resolveUserInfo(ctx, post.FromID, post.DisplayName)
	if sender == nil {
		return nil
	}

	encodedID := encodeGoogleChatID(post.ID)
	if eventKind != eventPostDeleted {
		g.rememberMessageMeta(post.ID, post.ConversationID, cmp.Or(post.TopicID, post.RootMessageID), isDM)
	}

	rc := g.cfg.Current()
	parentID := g.resolveIncomingParentID(ctx, post, isDM, rc.GoogleChat.ShortenRepliesTo)
	text := g.formatIncomingText(ctx, post, eventKind, parentID, rc)

	files := attachmentsToBridgeFiles(post.Attachments)
	if text == "" && len(files) == 0 {
		return nil
	}

	if eventKind != eventPostDeleted {
		g.cachePostContext(encodedID, parentID, sender, post.ContentText, rc.GoogleChat.ShortenRepliesTo)
	}

	return g.buildMessageBridgeEvent(ctx, post, sender, files, text, encodedID, parentID, eventKind, isDM)
}

func (g *GoogleChat) systemMessageToEvent(
	ctx context.Context,
	post *googlechatclient.ChatMessage,
	isDM bool,
	eventKind string,
) *bridge.Event {
	text := strings.TrimSpace(post.ContentText)
	if text == "" {
		return nil
	}

	var sender *bridge.UserInfo
	if isDM {
		sender = g.resolveUserInfo(ctx, post.FromID, post.DisplayName)
	} else {
		sender = &bridge.UserInfo{Nick: systemUser}
	}

	if sender == nil {
		return nil
	}

	return g.buildMessageBridgeEvent(ctx, post, sender, nil, text, "", "", eventKind, isDM)
}

func (g *GoogleChat) buildMessageBridgeEvent(
	ctx context.Context,
	post *googlechatclient.ChatMessage,
	sender *bridge.UserInfo,
	files []*bridge.File,
	text, encodedID, parentID, eventKind string,
	isDM bool,
) *bridge.Event {
	if isDM {
		return &bridge.Event{
			Type: "direct_message",
			Data: &bridge.DirectMessageEvent{
				Text:      text,
				ChannelID: post.ConversationID,
				Receiver:  g.dmReceiverFor(ctx, post.ConversationID, sender),
				Sender:    sender,
				Files:     files,
				MessageID: encodedID,
				Event:     eventKind,
				ParentID:  parentID,
				CreateAt:  post.CreateAt,
			},
		}
	}

	msgType := ""
	if !g.cfg.GoogleChat().DisableDefaultMentions && hasGoogleChatBroadcastMention(post.Mentions, text) {
		msgType = "notice"
	}

	return &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			Text:        text,
			ChannelID:   post.ConversationID,
			Sender:      sender,
			ChannelType: g.bridgeChannelType(post.ConversationID),
			MessageType: msgType,
			Files:       files,
			MessageID:   encodedID,
			Event:       eventKind,
			ParentID:    parentID,
			CreateAt:    post.CreateAt,
		},
	}
}

func hasGoogleChatBroadcastMention(mentions []googlechatclient.Mention, text string) bool {
	for _, m := range mentions {
		if m.All {
			return true
		}
	}

	if strings.IndexByte(text, '@') < 0 {
		return false
	}

	return googleChatBroadcastMentionRegexp.MatchString(text)
}

func (g *GoogleChat) resolveIncomingParentID(
	ctx context.Context,
	post *googlechatclient.ChatMessage,
	isDM bool,
	shorten int,
) string {
	quotedEncoded := ""
	if post.QuotedMessage != nil && post.QuotedMessage.ID != "" {
		quotedEncoded = g.cacheQuotedContext(ctx, post, isDM, shorten)
	}

	if post.RootMessageID != "" {
		parentID := encodeGoogleChatID(post.RootMessageID)
		g.rememberMessageMeta(post.RootMessageID, post.ConversationID, post.RootMessageID, isDM)

		return parentID
	}

	if post.QuotedMessage != nil && post.QuotedMessage.IsForwarded {
		return ""
	}

	return quotedEncoded
}

func (g *GoogleChat) cacheQuotedContext(
	ctx context.Context,
	post *googlechatclient.ChatMessage,
	isDM bool,
	shorten int,
) string {
	q := post.QuotedMessage
	encoded := encodeGoogleChatID(q.ID)

	topicID := q.TopicID
	if topicID == "" {
		topicID = q.ID
	}

	sourceConvID := q.ConversationID
	sourceIsDM := isDM

	if sourceConvID == "" {
		sourceConvID = post.ConversationID
	} else if sourceConvID != post.ConversationID {
		sourceIsDM = g.isDMConversation(sourceConvID)
	}

	g.rememberMessageMeta(q.ID, sourceConvID, topicID, sourceIsDM)

	if !q.IsForwarded && q.Text != "" && !g.msgParentCache.Contains(encoded) {
		quotedUser := g.resolveUserInfo(ctx, q.FromID, q.DisplayName)
		g.cachePostContext(encoded, "", quotedUser, q.Text, shorten)
	}

	return encoded
}

func (g *GoogleChat) formatIncomingText(
	ctx context.Context,
	post *googlechatclient.ChatMessage,
	eventKind, parentID string,
	rc *config.RuntimeConfig,
) string {
	text := g.rewriteIncomingMentions(post.ContentText, post.Mentions)
	useUnicode := rc.GoogleChat.Formatter.Unicode

	if post.QuotedMessage != nil && post.QuotedMessage.IsForwarded {
		text = g.appendForwardedPreview(ctx, text, post.QuotedMessage, rc)
	} else if quoted, ok := g.prependQuotedMessage(ctx, text, post.QuotedMessage, useUnicode); ok {
		text = quoted
	} else if !rc.GoogleChat.HideReplies {
		text = g.appendReplyContext(text, parentID, rc.GoogleChat.DisableDefaultMentions, useUnicode)
	}

	switch eventKind {
	case "post_edited":
		text = utils.AppendMessageSuffix(text, utils.FormatActionSuffix(utils.SuffixEdited, useUnicode))
	case eventPostDeleted:
		text = utils.AppendMessageSuffix(text, utils.FormatActionSuffix(utils.SuffixDeleted, useUnicode))
	}

	return text
}

type mentionReplacement struct {
	name string
	repl string
}

func isMentionWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

func hasMentionWordBoundaryBefore(text string, idx int, allowAt bool) bool {
	if idx <= 0 {
		return true
	}

	r, _ := utf8.DecodeLastRuneInString(text[:idx])
	if !allowAt && r == '@' {
		return false
	}

	return !isMentionWordRune(r)
}

func hasMentionWordBoundaryAfter(text string, end int) bool {
	if end >= len(text) {
		return true
	}

	r, _ := utf8.DecodeRuneInString(text[end:])

	return !isMentionWordRune(r)
}

func matchMentionAt(text string, i int, rules []mentionReplacement) (int, string, bool) {
	if text[i] == '@' {
		if !hasMentionWordBoundaryBefore(text, i, true) {
			return 0, "", false
		}

		for _, rule := range rules {
			end := i + 1 + len(rule.name)
			if end <= len(text) && text[i+1:end] == rule.name && hasMentionWordBoundaryAfter(text, end) {
				return 1 + len(rule.name), rule.repl, true
			}
		}

		return 0, "", false
	}

	if !hasMentionWordBoundaryBefore(text, i, false) {
		return 0, "", false
	}

	for _, rule := range rules {
		end := i + len(rule.name)
		if end <= len(text) && text[i:end] == rule.name && hasMentionWordBoundaryAfter(text, end) {
			return len(rule.name), rule.repl, true
		}
	}

	return 0, "", false
}

func (g *GoogleChat) collectMentionRules(mentions []googlechatclient.Mention) []mentionReplacement {
	rules := make([]mentionReplacement, 0, len(mentions))
	seen := make(map[string]struct{}, len(mentions))

	for _, mention := range mentions {
		if mention.All || mention.UserID == "" {
			continue
		}

		name := strings.TrimSpace(mention.DisplayName)
		if name == "" {
			if u := g.gc.GetUser(mention.UserID); u != nil {
				name = strings.TrimSpace(u.DisplayName)
			}
		}

		if name == "" {
			continue
		}

		if _, dup := seen[name]; dup {
			continue
		}

		nick := g.nickForUserID(mention.UserID)
		if nick == "" {
			continue
		}

		seen[name] = struct{}{}
		rules = append(rules, mentionReplacement{name: name, repl: "@" + nick})
	}

	slices.SortFunc(rules, func(a, b mentionReplacement) int {
		return len(b.name) - len(a.name)
	})

	return rules
}

func (g *GoogleChat) rewriteIncomingMentions(text string, mentions []googlechatclient.Mention) string {
	if text == "" || len(mentions) == 0 {
		return text
	}

	rules := g.collectMentionRules(mentions)
	if len(rules) == 0 {
		return text
	}

	var b strings.Builder

	last := 0

	for i := 0; i < len(text); {
		matchedLen, repl, ok := matchMentionAt(text, i, rules)
		if ok {
			if last == 0 {
				b.Grow(len(text) + 16)
			}

			b.WriteString(text[last:i])
			b.WriteString(repl)

			i += matchedLen
			last = i

			continue
		}

		_, size := utf8.DecodeRuneInString(text[i:])
		i += size
	}

	if last == 0 {
		return text
	}

	b.WriteString(text[last:])

	return b.String()
}

func deletedQuotePlaceholder(useUnicode bool) string {
	return utils.AppendMessageSuffix("", utils.FormatActionSuffix(utils.SuffixDeleted, useUnicode))
}

func (g *GoogleChat) appendForwardedPreview(
	ctx context.Context,
	baseText string,
	q *googlechatclient.QuotedMessage,
	rc *config.RuntimeConfig,
) string {
	if q == nil {
		return baseText
	}

	body := strings.TrimRight(q.Text, " \t\r\n")
	if body == "" && q.Deleted {
		body = deletedQuotePlaceholder(rc.GoogleChat.Formatter.Unicode)
	}

	if body == "" {
		return baseText
	}

	author := g.forwardedAuthorName(ctx, q)
	channel := g.forwardedChannelName(q)

	var b strings.Builder

	b.Grow(len(baseText) + len(body) + 128)
	b.WriteString(baseText)

	if b.Len() > 0 {
		b.WriteByte('\n')
	}

	b.WriteString(utils.AttachmentMarkerStart)
	b.WriteByte('\n')
	g.renderForwardedPreview(&b, author, channel, body, rc)
	b.WriteByte('\n')
	b.WriteString(utils.AttachmentMarkerEnd)

	return b.String()
}

func (g *GoogleChat) forwardedAuthorName(ctx context.Context, q *googlechatclient.QuotedMessage) string {
	if u := g.resolveUserInfo(ctx, q.FromID, q.DisplayName); u != nil && u.Nick != "" {
		return u.Nick
	}

	if q.DisplayName != "" {
		return q.DisplayName
	}

	return "unknown"
}

func (g *GoogleChat) forwardedChannelName(q *googlechatclient.QuotedMessage) string {
	if q.ConversationID == "" || g.isDMConversation(q.ConversationID) {
		return ""
	}

	if name := g.ircChannelName(q.ConversationID); name != "" {
		return "#" + name
	}

	return ""
}

func forwardedPreviewStyle(fc config.FormatterConfig) (string, utils.ProcessMessageOpts) {
	prefixChar := previewCharNonUnicode
	spaceChar := previewSpaceNonUnicode
	blockquoteChar := blockquoteCharNonUnicode
	codeBlockPrefix := fc.CodeBlockPrefix

	if fc.Unicode {
		prefixChar = previewCharUnicode
		spaceChar = previewSpaceUnicode
		blockquoteChar = blockquoteCharUnicode

		if strings.ContainsAny(codeBlockPrefix, "┃🮇▎") {
			codeBlockPrefix = strings.Replace(codeBlockPrefix, "┃", "│", 1)
			codeBlockPrefix = strings.Replace(codeBlockPrefix, "🮇", "▕", 1)
			codeBlockPrefix = strings.Replace(codeBlockPrefix, "▎", "▏", 1)
		}
	}

	if fc.MarkdownBlockQuoteChar != "" {
		blockquoteChar = fc.MarkdownBlockQuoteChar
	}

	opts := utils.ProcessMessageOpts{
		DisableEmoji:       fc.DisableEmoji,
		CustomEmoji:        fc.CustomEmoji,
		DisableMarkdown:    fc.DisableMarkdown,
		SyntaxHighlighting: fc.SyntaxHighlighting,
		CodeBlockPrefix:    codeBlockPrefix,
		CodeBlockSeparator: fc.CodeBlockSeparator,
		BlockquoteChar:     blockquoteChar,
		InlineCodeChar:     fc.MarkdownInlineCode,
		LinkText:           fc.MarkdownLinkText,
		LinkURL:            fc.MarkdownLinkURL,
		Unicode:            fc.Unicode,
		PreserveNewLines:   fc.PreserveNewLines,
	}

	return prefixChar + spaceChar, opts
}

func (g *GoogleChat) renderForwardedPreview(
	b *strings.Builder,
	author, channel, body string,
	rc *config.RuntimeConfig,
) {
	prefix, opts := forwardedPreviewStyle(rc.GoogleChat.Formatter)

	b.WriteString(prefix)
	b.WriteString("\x02@")
	b.WriteString(author)
	b.WriteString("\x02 wrote")

	if channel != "" {
		b.WriteString(" in \x1d")
		b.WriteString(channel)
		b.WriteByte('\x1d')
	}

	b.WriteByte(':')

	trimmedBQ := strings.TrimSpace(opts.BlockquoteChar)
	trimmedCB := strings.TrimSpace(opts.CodeBlockPrefix)

	var pendingLines []string

	utils.ProcessMessageText(body, opts, func(line string) {
		line = strings.TrimRight(line, " \t\r")
		trimmed := strings.TrimSpace(line)

		if trimmed == "" || trimmed == trimmedCB || trimmed == trimmedBQ {
			pendingLines = append(pendingLines, line)

			return
		}

		for _, pending := range pendingLines {
			b.WriteByte('\n')
			b.WriteString(prefix)
			b.WriteString(pending)
		}

		pendingLines = pendingLines[:0]

		b.WriteByte('\n')
		b.WriteString(prefix)
		b.WriteString(line)
	})
}

func (g *GoogleChat) prependQuotedMessage(
	ctx context.Context,
	baseText string,
	q *googlechatclient.QuotedMessage,
	useUnicode bool,
) (string, bool) {
	if q == nil {
		return baseText, false
	}

	body := strings.ReplaceAll(q.Text, "\r\n", "\n")
	body = strings.Trim(body, "\r\n")

	if body == "" && q.Deleted {
		body = deletedQuotePlaceholder(useUnicode)
	}

	if body == "" {
		return baseText, false
	}

	var author string
	if u := g.resolveUserInfo(ctx, q.FromID, q.DisplayName); u != nil && u.Nick != "" {
		author = "@" + u.Nick
	} else {
		author = strings.TrimSpace(q.DisplayName)
	}

	lines := strings.Split(body, "\n")

	var b strings.Builder

	b.Grow(len(author) + len(body) + len(lines)*2 + len(baseText) + 24)

	if author != "" {
		b.WriteString("> **")
		b.WriteString(author)
		b.WriteString("** wrote:\n")
	}

	for i, line := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}

		if strings.TrimSpace(line) == "" {
			b.WriteByte('>')
		} else {
			b.WriteString("> ")
			b.WriteString(line)
		}
	}

	if baseText != "" {
		b.WriteByte('\n')
		b.WriteString(baseText)
	}

	return b.String(), true
}

func (g *GoogleChat) appendReplyContext(text, parentID string, disableDefaultMentions, useUnicode bool) string {
	if parentID != "" {
		if parent, ok := g.msgParentCache.Get(parentID); ok && parent.ParentUser != nil && parent.ReplyMsg != "" {
			replyMsg := parent.ReplyMsg
			if disableDefaultMentions {
				replyMsg = utils.SanitizeDefaultMentions(replyMsg, useUnicode)
			}

			return text + " (re @" + parent.ParentUser.Nick + ": " + replyMsg + ")"
		}
	}

	return text
}

func (g *GoogleChat) cachePostContext(encodedID, parentID string, sender *bridge.UserInfo, plainText string, shorten int) {
	if encodedID == "" || plainText == "" || g.msgParentCache == nil {
		return
	}

	rootID := parentID
	if rootID == "" {
		rootID = encodedID
	}

	g.msgParentCache.Add(encodedID, CachedPost{
		RootID:     rootID,
		ParentUser: sender,
		ReplyMsg:   g.formatSummary(plainText, shorten),
	})
}

func (g *GoogleChat) emitFileEvent(post *googlechatclient.ChatMessage) {
	files := attachmentsToBridgeFiles(post.Attachments)
	if len(files) == 0 {
		return
	}

	sender := g.resolveUserInfo(g.ctx, post.FromID, post.DisplayName)
	if sender == nil {
		return
	}

	encodedID := encodeGoogleChatID(post.ID)

	parentID := ""
	if post.RootMessageID != "" {
		parentID = encodeGoogleChatID(post.RootMessageID)
	}

	g.sendEvent(&bridge.Event{
		Type: "file_event",
		Data: &bridge.FileEvent{
			Receiver:    g.dmReceiverFor(g.ctx, post.ConversationID, sender),
			Sender:      sender,
			ChannelID:   post.ConversationID,
			ChannelType: g.bridgeChannelType(post.ConversationID),
			Files:       files,
			MessageID:   encodedID,
			ParentID:    parentID,
			CreateAt:    post.CreateAt,
		},
	})
}

func (g *GoogleChat) formatSummary(text string, maxLen int) string {
	rc := g.cfg.Current()

	bq := "|"

	switch {
	case rc.GoogleChat.Formatter.DisableMarkdownBlockQuote || rc.GoogleChat.Formatter.DisableMarkdown:
		bq = utils.BlockQuoteCharDefault
	case rc.GoogleChat.Formatter.MarkdownBlockQuoteChar != "":
		bq = rc.GoogleChat.Formatter.MarkdownBlockQuoteChar
	case rc.GoogleChat.Formatter.Unicode:
		bq = "▕"
	}

	return utils.FormatAndShortenSummary(text, utils.SummaryOpts{
		MaxLength:       maxLen,
		DisableMarkdown: rc.GoogleChat.Formatter.DisableMarkdown,
		DisableEmoji:    rc.GoogleChat.Formatter.DisableEmoji,
		BlockquoteChar:  bq,
		InlineCodeChar:  rc.GoogleChat.Formatter.MarkdownInlineCode,
		LinkText:        rc.GoogleChat.Formatter.MarkdownLinkText,
		LinkURL:         rc.GoogleChat.Formatter.MarkdownLinkURL,
		CustomEmoji:     rc.GoogleChat.Formatter.CustomEmoji,
		Unicode:         rc.GoogleChat.Formatter.Unicode,
	})
}

func attachmentsToBridgeFiles(atts []googlechatclient.Attachment) []*bridge.File {
	if len(atts) == 0 {
		return nil
	}

	out := make([]*bridge.File, 0, len(atts))

	for _, a := range atts {
		if a.URL == "" && a.Name == "" {
			continue
		}

		out = append(out, &bridge.File{
			Name:     a.Name,
			Size:     a.Size,
			URL:      a.URL,
			MimeType: a.ContentType,
			Width:    a.Width,
			Height:   a.Height,
		})
	}

	return out
}

func ircEmojiToGoogleChatEmoji(emoji string, customEmoji map[string]string) string {
	clean := strings.Trim(strings.TrimSpace(emoji), ":")
	if unicodeEmoji, ok := utils.EmojiFromAlias(clean, customEmoji); ok && unicodeEmoji != "" {
		return unicodeEmoji
	}

	return clean
}

func (g *GoogleChat) bridgeChannelType(convID string) string {
	conv := g.gc.GetChannel(convID)
	if conv == nil {
		return channelTypePublic
	}

	switch conv.Type {
	case googlechatclient.ConversationDM, googlechatclient.ConversationSelfNote:
		return channelTypeDirect
	case googlechatclient.ConversationGroupDM:
		return channelTypeGroup
	default:
		return channelTypePublic
	}
}

func (g *GoogleChat) batchResolveUsers(ctx context.Context, actorID string, memberIDs []string) {
	if g.gc == nil || g.gc.IsAborted(ctx) {
		return
	}

	missing := make([]string, 0, len(memberIDs)+1)

	if actorID != "" && g.gc.GetUser(actorID) == nil {
		missing = append(missing, actorID)
	}

	for _, uid := range memberIDs {
		if uid != "" && g.gc.GetUser(uid) == nil {
			missing = append(missing, uid)
		}
	}

	if len(missing) == 0 {
		return
	}

	resolveCtx, cancel := context.WithTimeout(ctx, eventSyncTimeout)
	defer cancel()

	_, err := g.gc.ResolveUsers(resolveCtx, missing)
	if err != nil && logger != nil {
		logger.Debugf("batchResolveUsers(%d) failed: %v", len(missing), g.redactErr(err))
	}
}

func (g *GoogleChat) userInfoFromCache(userID string) *bridge.UserInfo {
	return g.userInfoFromCacheWithFallback(userID, "")
}

func (g *GoogleChat) userInfoFromCacheWithFallback(userID, fallbackDisplay string) *bridge.UserInfo {
	if userID == "" {
		return nil
	}

	if u := g.gc.GetUser(userID); u != nil {
		if u.DisplayName == "" && fallbackDisplay != "" {
			cp := *u
			cp.DisplayName = fallbackDisplay
			u = &cp
		}

		return g.userToUserInfo(u)
	}

	return g.userToUserInfo(&googlechatclient.User{
		ID:          userID,
		DisplayName: fallbackDisplay,
	})
}

func (g *GoogleChat) dmReceiverFromCache(convID string, sender *bridge.UserInfo) *bridge.UserInfo {
	if !g.isDMConversation(convID) {
		return nil
	}

	me := g.GetMe()
	if me == nil {
		return nil
	}

	if sender != nil && sender.User != me.User {
		return me
	}

	otherID, ok := g.GetDMOtherUserID(convID, me.User)
	if !ok || otherID == "" {
		return me
	}

	if other := g.userInfoFromCache(otherID); other != nil {
		return other
	}

	return me
}

func (g *GoogleChat) isSyncCoolingDown(convID string, now time.Time) bool {
	g.syncFailMu.Lock()
	defer g.syncFailMu.Unlock()

	until, ok := g.syncFailUntil[convID]

	return ok && now.Before(until)
}

func (g *GoogleChat) recordSyncFailure(convID string, now time.Time) {
	g.syncFailMu.Lock()
	defer g.syncFailMu.Unlock()

	if g.syncFailUntil == nil {
		g.syncFailUntil = make(map[string]time.Time)
	}

	if len(g.syncFailUntil) >= maxSyncFailEntries {
		for k, until := range g.syncFailUntil {
			if !now.Before(until) {
				delete(g.syncFailUntil, k)
			}
		}

		if len(g.syncFailUntil) >= maxSyncFailEntries {
			clear(g.syncFailUntil)
		}
	}

	g.syncFailUntil[convID] = now.Add(convSyncFailCooldown)
}

func (g *GoogleChat) clearSyncFailure(convID string) {
	g.syncFailMu.Lock()
	delete(g.syncFailUntil, convID)
	g.syncFailMu.Unlock()
}

func (g *GoogleChat) ensureConversationSynced(ctx context.Context, convID string) {
	if convID == "" || g.gc.GetChannel(convID) != nil || g.gc.IsAborted(ctx) {
		return
	}

	now := time.Now()
	if g.isSyncCoolingDown(convID, now) {
		return
	}

	syncCtx, cancel := context.WithTimeout(ctx, eventSyncTimeout)
	defer cancel()

	_, err := g.gc.SyncConversationMetadata(syncCtx, convID)
	if err != nil {
		if ctx.Err() == nil {
			g.recordSyncFailure(convID, time.Now())
		}

		if logger != nil {
			logger.Debugf("ensureConversationSynced(%s) failed: %v", convID, g.redactErr(err))
		}

		return
	}

	g.clearSyncFailure(convID)

	renamed, changedUsers := g.rebuildNamesWithDiff()
	if g.initialLoginDone.Load() {
		g.emitRenamedChannels(renamed, "")
		g.emitUpdatedUsers(changedUsers)
	}
}

func (g *GoogleChat) IsLogExcludedChannelID(channelID string) bool {
	return g.isLogExcludedChannel(channelID)
}

func (g *GoogleChat) isLogExcludedChannel(convID string) bool {
	if g == nil || g.cfg == nil || convID == "" {
		return false
	}

	brCfg := &g.cfg.Current().GoogleChat.Bridge
	if !brCfg.HasLogExcludeChannels() {
		return false
	}

	var (
		conv        *googlechatclient.Conversation
		displayName string
	)

	if g.gc != nil {
		conv = g.gc.GetChannel(convID)
		if conv != nil {
			if conv.Type == googlechatclient.ConversationDM || conv.Type == googlechatclient.ConversationSelfNote {
				return false
			}

			displayName = conv.DisplayName
		}
	}

	ircName := g.cachedIRCChannelName(convID, conv)

	return brCfg.IsLogExcludedChannel(convID, ircName, displayName)
}

func (g *GoogleChat) cachedIRCChannelName(convID string, conv *googlechatclient.Conversation) string {
	g.namesMu.RLock()

	ircName := g.chanByID[convID]
	if ircName == "" && conv != nil {
		ircName = g.baseChannelNameLocked(conv)
	}

	g.namesMu.RUnlock()

	if len(ircName) > maxIRCChannelNameLen {
		ircName = strings.TrimRight(truncateUTF8(ircName, maxIRCChannelNameLen), "-_.")
	}

	return ircName
}

func (g *GoogleChat) isDMConversation(convID string) bool {
	conv := g.gc.GetChannel(convID)
	if conv == nil {
		return false
	}

	return conv.Type == googlechatclient.ConversationDM || conv.Type == googlechatclient.ConversationSelfNote
}

func (g *GoogleChat) dmReceiverFor(ctx context.Context, convID string, sender *bridge.UserInfo) *bridge.UserInfo {
	if !g.isDMConversation(convID) {
		return nil
	}

	me := g.GetMe()
	if me == nil {
		return nil
	}

	if sender != nil && sender.User != me.User {
		return me
	}

	otherID, ok := g.GetDMOtherUserID(convID, me.User)
	if !ok || otherID == "" {
		return me
	}

	if other := g.resolveUserInfo(ctx, otherID, ""); other != nil {
		return other
	}

	return me
}
