package msteams

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	"github.com/matterbridge/msteamsclient"
)

var msTeamsBroadcastMentionRegexp = regexp.MustCompile(`(?i)(?:^|\s)@(?:all|channel|here|everyone)\b`)

const (
	channelTypeDirect = "D"
	channelTypePublic = "O"
	channelTypeGroup  = "G"

	eventPostEdited  = "post_edited"
	eventPostDeleted = "post_deleted"

	emotionLike      = "like"
	emotionHeart     = "heart"
	emotionLaugh     = "laugh"
	emotionSurprised = "surprised"
	emotionSad       = "sad"
	emotionAngry     = "angry"
)

func (m *MSTeams) handleMSTeams() {
	for {
		select {
		case <-m.done:
			return
		case msg, ok := <-m.mc.MessageChan:
			if !ok {
				return
			}

			if msg == nil {
				continue
			}

			m.dispatchClientMessage(msg)
		}
	}
}

func (m *MSTeams) dispatchClientMessage(msg *msteamsclient.Message) {
	switch msg.Type {
	case msteamsclient.EventPosted:
		m.handlePosted(msg)
	case msteamsclient.EventPostEdited:
		m.handlePostEdited(msg)
	case msteamsclient.EventPostDeleted:
		m.handlePostDeleted(msg)
	case msteamsclient.EventReactionAdded:
		m.handleReaction(msg, true)
	case msteamsclient.EventReactionRemoved:
		m.handleReaction(msg, false)
	case msteamsclient.EventTyping:
		m.handleTyping(msg)
	case msteamsclient.EventChannelTopic:
		m.handleTopicChange(msg)
	case msteamsclient.EventMemberAdded:
		m.handleMemberChange(msg, true)
	case msteamsclient.EventMemberRemoved:
		m.handleMemberChange(msg, false)
	case msteamsclient.EventConversationUpdate:
		m.handleConversationUpdate(msg)
	case msteamsclient.EventPresenceChange:
		m.handlePresenceChange(msg)
	case msteamsclient.EventConnected:
		m.handleConnected()
	case msteamsclient.EventDisconnected:
		m.handleDisconnected(msg.Err)
	}
}

func (m *MSTeams) handleConnected() {
	m.startupMu.Lock()
	defer m.startupMu.Unlock()

	if !m.isSessionActive() {
		m.connected.Store(false)

		return
	}

	if !m.isClientWsConnected() {
		return
	}

	m.connected.Store(true)
}

func (m *MSTeams) handleDisconnected(err error) {
	m.startupMu.Lock()
	if errors.Is(err, msteamsclient.ErrAuthExpired) {
		_ = m.recordAuthExpired(err)
	} else if m.mc == nil || !m.isClientWsConnected() {
		m.connected.Store(false)
	}
	m.startupMu.Unlock()

	if logger != nil {
		logger.Debugf("Trouter disconnected: %v", m.redactErr(err))
	}
}

func (m *MSTeams) sendEvent(ev *bridge.Event) {
	if m.loggedOut.Load() || m.eventChan == nil {
		return
	}

	select {
	case m.eventChan <- ev:
	case <-m.done:
	}
}

func (m *MSTeams) handlePosted(msg *msteamsclient.Message) {
	post := msg.Post
	if post == nil {
		return
	}

	// Suppress echoes of messages sent by this IRC session.
	if m.mc.IsOwnMessageEcho(post.ClientMessageID, post.ID) {
		return
	}

	m.ensureConversationSynced(m.ctx, post.ConversationID)

	ev := m.chatMessageToEvent(m.ctx, post, "posted")
	if ev != nil && (len(post.Attachments) == 0 || hasNonEmptyEventText(ev)) {
		m.sendEvent(ev)
	}

	if len(post.Attachments) > 0 {
		m.emitFileEvent(post)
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

func (m *MSTeams) handlePostEdited(msg *msteamsclient.Message) {
	post := msg.Post
	if post == nil {
		return
	}

	encodedID := encodeTeamsID(post.ConversationID, post.ID)
	m.updateLastSentIfPresent(encodedID, post.ContentText)

	if post.RootMessageID == "" && m.msgParentCache != nil {
		if cached, ok := m.msgParentCache.Get(encodedID); ok {
			if rawRootID := decodeCachedRootID(encodedID, cached); rawRootID != "" {
				cp := *post
				cp.RootMessageID = rawRootID
				post = &cp
			}
		}
	}

	rc := m.cfg.Current()
	if rc.MSTeams.DisableShowOwnModified && m.isOwnMRI(post.FromMRI) {
		m.rememberMessageConv(encodedID, post.ConversationID)

		parentID := ""
		if post.RootMessageID != "" {
			parentID = encodeTeamsID(post.ConversationID, post.RootMessageID)
			m.rememberMessageConv(parentID, post.ConversationID)
		}

		sender := m.GetMe()
		if sender == nil {
			sender = m.resolveUserInfo(m.ctx, post.FromMRI, post.DisplayName)
		}

		if sender != nil {
			m.cachePostContext(encodedID, parentID, sender, post.ContentText, rc.MSTeams.ShortenRepliesTo)
		}

		return
	}

	m.ensureConversationSynced(m.ctx, post.ConversationID)

	ev := m.chatMessageToEvent(m.ctx, post, eventPostEdited)
	if ev != nil {
		m.sendEvent(ev)
	}
}

func (m *MSTeams) handlePostDeleted(msg *msteamsclient.Message) {
	post := msg.Post
	if post == nil {
		return
	}

	encodedID := encodeTeamsID(post.ConversationID, post.ID)
	m.removeLastSent(encodedID)

	if m.msgParentCache != nil {
		if cached, ok := m.msgParentCache.Get(encodedID); ok {
			post = enrichDeletedPost(post, encodedID, cached)
		}

		m.msgParentCache.Remove(encodedID)
	}

	rc := m.cfg.Current()
	if rc.MSTeams.DisableShowOwnModified && m.isOwnMRI(post.FromMRI) {
		return
	}

	m.ensureConversationSynced(m.ctx, post.ConversationID)

	ev := m.chatMessageToEvent(m.ctx, post, eventPostDeleted)
	if ev != nil {
		m.sendEvent(ev)
	}
}

func decodeCachedRootID(encodedID string, cached CachedPost) string {
	if cached.RootID == "" || cached.RootID == encodedID {
		return ""
	}

	if rawRootID, _, ok := decodeTeamsID(cached.RootID); ok {
		return rawRootID
	}

	return cached.RootID
}

func enrichDeletedPost(post *msteamsclient.ChatMessage, encodedID string, cached CachedPost) *msteamsclient.ChatMessage {
	needText := post.ContentText == "" && cached.ReplyMsg != ""
	needAuthor := post.FromMRI == "" && cached.ParentUser != nil && cached.ParentUser.User != ""

	cachedRootID := ""
	if post.RootMessageID == "" {
		cachedRootID = decodeCachedRootID(encodedID, cached)
	}

	needRoot := cachedRootID != ""

	if !needText && !needAuthor && !needRoot {
		return post
	}

	cp := *post
	if needText {
		cp.ContentText = cached.ReplyMsg
	}

	if needAuthor {
		cp.FromMRI = cached.ParentUser.User
		if cp.DisplayName == "" {
			cp.DisplayName = cmp.Or(cached.ParentUser.Real, cached.ParentUser.Nick)
		}
	}

	if needRoot {
		cp.RootMessageID = cachedRootID
	}

	return &cp
}

func (m *MSTeams) handleReaction(msg *msteamsclient.Message, added bool) {
	rc := m.cfg.Current()

	if msg.Reaction == nil {
		return
	}

	r := msg.Reaction
	isOwn := m.isOwnMRI(r.UserMRI)

	if !rc.MSTeams.ShowOwnReactions && isOwn {
		return
	}

	m.ensureConversationSynced(m.ctx, r.ConversationID)

	sender := m.resolveUserInfo(m.ctx, r.UserMRI, "")
	if sender == nil {
		return
	}

	encodedMsgID := encodeTeamsID(r.ConversationID, r.MessageID)
	m.rememberMessageConv(encodedMsgID, r.ConversationID)

	parentID := ""
	if r.RootMessageID != "" {
		parentID = encodeTeamsID(r.ConversationID, r.RootMessageID)
		m.rememberMessageConv(parentID, r.ConversationID)
	}

	parentUser, replySuffix := m.buildReactionReplySuffix(m.ctx, r.ConversationID, r.MessageID, encodedMsgID, msg.Post, rc)

	evData := &bridge.ReactionAddEvent{
		Receiver:    m.dmReceiverFor(m.ctx, r.ConversationID, sender),
		Sender:      sender,
		ChannelID:   r.ConversationID,
		MessageID:   encodedMsgID,
		Reaction:    teamsEmotionToIRC(r.Key),
		ChannelType: m.bridgeChannelType(r.ConversationID),
		ParentUser:  parentUser,
		Message:     replySuffix,
		ParentID:    parentID,
	}

	if added {
		m.sendEvent(&bridge.Event{Type: "reaction_add", Data: evData})

		return
	}

	rem := bridge.ReactionRemoveEvent(*evData)
	m.sendEvent(&bridge.Event{Type: "reaction_remove", Data: &rem})
}

func (m *MSTeams) buildReactionReplySuffix(ctx context.Context, convID, rawMsgID, encodedMsgID string, post *msteamsclient.ChatMessage, rc *config.RuntimeConfig) (*bridge.UserInfo, string) {
	if rc.MSTeams.HideReactions {
		return nil, ""
	}

	parentUser, parentText := m.reactionParentContext(ctx, convID, rawMsgID, encodedMsgID, post, rc.MSTeams.ShortenRepliesTo)
	if rc.MSTeams.HideReplies || parentText == "" {
		return parentUser, ""
	}

	if rc.MSTeams.DisableDefaultMentions {
		parentText = utils.SanitizeDefaultMentions(parentText, rc.MSTeams.Formatter.Unicode)
	}

	if parentUser != nil && parentUser.Nick != "" {
		return parentUser, " (re @" + parentUser.Nick + ": " + parentText + ")"
	}

	return parentUser, " (re: " + parentText + ")"
}

func (m *MSTeams) reactionParentContext(ctx context.Context, convID, rawMsgID, encodedMsgID string, post *msteamsclient.ChatMessage, shorten int) (*bridge.UserInfo, string) {
	if m.msgParentCache != nil {
		if cached, ok := m.msgParentCache.Get(encodedMsgID); ok {
			return cached.ParentUser, cached.ReplyMsg
		}
	}

	if post != nil {
		parentUser := m.resolveUserInfo(ctx, post.FromMRI, post.DisplayName)
		summary := m.formatSummary(post.ContentText, shorten)

		if post.ContentText != "" {
			parentRoot := ""
			if post.RootMessageID != "" {
				parentRoot = encodeTeamsID(convID, post.RootMessageID)
			}

			m.cachePostContext(encodedMsgID, parentRoot, parentUser, post.ContentText, shorten)
		}

		return parentUser, summary
	}

	if parent, ok := m.resolveParentPost(ctx, convID, rawMsgID, encodedMsgID, shorten); ok {
		return parent.ParentUser, parent.ReplyMsg
	}

	return nil, ""
}

func (m *MSTeams) resolveParentPost(ctx context.Context, convID, rawMsgID, encodedID string, shorten int) (CachedPost, bool) {
	if encodedID != "" && m.msgParentCache != nil {
		if cached, ok := m.msgParentCache.Get(encodedID); ok {
			return cached, true
		}
	}

	if m.mc == nil || convID == "" || rawMsgID == "" {
		return CachedPost{}, false
	}

	parentMsg, err := m.mc.GetMessage(ctx, convID, rawMsgID)
	if err != nil || parentMsg == nil || parentMsg.ContentText == "" {
		return CachedPost{}, false
	}

	parentUser := m.resolveUserInfo(ctx, parentMsg.FromMRI, parentMsg.DisplayName)

	parentRoot := ""
	if parentMsg.RootMessageID != "" {
		parentRoot = encodeTeamsID(convID, parentMsg.RootMessageID)
	}

	m.cachePostContext(encodedID, parentRoot, parentUser, parentMsg.ContentText, shorten)

	if m.msgParentCache != nil {
		if cached, ok := m.msgParentCache.Get(encodedID); ok {
			return cached, true
		}
	}

	return CachedPost{
		RootID:     encodedID,
		ParentUser: parentUser,
		ReplyMsg:   m.formatSummary(parentMsg.ContentText, shorten),
	}, true
}

func (m *MSTeams) handleTyping(msg *msteamsclient.Message) {
	if !m.cfg.Current().EnableTyping || msg.Channel == "" || m.isOwnMRI(msg.UserID) {
		return
	}

	if m.mc == nil || m.mc.GetChannel(msg.Channel) == nil {
		return
	}

	sender := m.cachedUserInfo(msg.UserID, msg.Username)
	if sender == nil {
		return
	}

	m.sendEvent(&bridge.Event{
		Type: "typing",
		Data: &bridge.TypingEvent{
			ChannelID:   msg.Channel,
			ChannelType: m.bridgeChannelType(msg.Channel),
			Receiver:    m.dmReceiverFor(m.ctx, msg.Channel, sender),
			Sender:      sender,
		},
	})
}

func (m *MSTeams) handleTopicChange(msg *msteamsclient.Message) {
	if msg.Channel == "" {
		return
	}

	diff := m.rebuildNamesWithDiff()
	m.emitRenamedChannels(diff.renamed, "")
	m.emitUpdatedUsers(diff.changedUsers)

	m.sendEvent(&bridge.Event{
		Type: "channel_topic",
		Data: &bridge.ChannelTopicEvent{
			Text:      msg.Topic,
			ChannelID: msg.Channel,
			UserID:    msg.UserID,
		},
	})
}

func (m *MSTeams) prefetchMemberChangeUsers(msg *msteamsclient.Message) {
	allMRIs := make([]string, 0, len(msg.Members)+1)
	if msg.UserID != "" {
		allMRIs = append(allMRIs, msg.UserID)
	}

	allMRIs = append(allMRIs, msg.Members...)

	resolveCtx, cancel := context.WithTimeout(m.ctx, memberResolveTimeout)
	_, _ = m.prefetchUsers(resolveCtx, allMRIs)

	cancel()
}

func (m *MSTeams) buildMemberChangeUsers(msg *msteamsclient.Message, added bool) (*bridge.UserInfo, []*bridge.UserInfo, bool) {
	actor := m.cachedUserInfo(msg.UserID, "")
	users := make([]*bridge.UserInfo, 0, len(msg.Members))
	selfRemoved := false

	for _, mri := range msg.Members {
		if !added && m.isOwnMRI(mri) {
			selfRemoved = true
		}

		if info := m.cachedUserInfo(mri, ""); info != nil {
			users = append(users, info)
		}
	}

	return actor, users, selfRemoved
}

func (m *MSTeams) handleMemberChange(msg *msteamsclient.Message, added bool) {
	if msg.Channel == "" || len(msg.Members) == 0 || m.isDMConversation(msg.Channel) {
		return
	}

	if added {
		m.ensureConversationSynced(m.ctx, msg.Channel)
	}

	m.prefetchMemberChangeUsers(msg)

	diff := m.rebuildNamesWithDiff()
	m.emitUpdatedUsers(diff.changedUsers)

	actor, users, selfRemoved := m.buildMemberChangeUsers(msg, added)
	if len(users) == 0 {
		return
	}

	ts := time.Now().UnixMilli()
	if !msg.Timestamp.IsZero() {
		ts = msg.Timestamp.UnixMilli()
	}

	if added {
		m.sendEvent(&bridge.Event{
			Type: "channel_add",
			Data: &bridge.ChannelAddEvent{
				Adder:     actor,
				Added:     users,
				ChannelID: msg.Channel,
				CreateAt:  ts,
			},
		})
		m.emitRenamedChannels(diff.renamed, "")

		return
	}

	m.sendEvent(&bridge.Event{
		Type: "channel_remove",
		Data: &bridge.ChannelRemoveEvent{
			Remover:   actor,
			Removed:   users,
			ChannelID: msg.Channel,
			CreateAt:  ts,
		},
	})
	m.finishMemberRemoval(msg.Channel, selfRemoved, diff)
}

func (m *MSTeams) finishMemberRemoval(convID string, selfRemoved bool, diff nameDiff) {
	if !selfRemoved {
		m.emitRenamedChannels(diff.renamed, "")

		return
	}

	m.pruneRemovedConversationState(convID)

	if slices.Contains(diff.removed, convID) {
		m.emitDeletedChannels([]string{convID}, "")
	}

	m.emitRenamedChannels(diff.renamed, convID)
}

func (m *MSTeams) handleConversationUpdate(msg *msteamsclient.Message) {
	if msg.Channel == "" || m.isDMConversation(msg.Channel) {
		return
	}

	diff := m.rebuildNamesWithDiff()
	m.emitRenamedChannels(diff.renamed, "")
	m.emitUpdatedUsers(diff.changedUsers)
}

func (m *MSTeams) handlePresenceChange(msg *msteamsclient.Message) {
	if msg.UserID == "" || msg.Text == "" {
		return
	}

	m.sendEvent(&bridge.Event{
		Type: "status_change",
		Data: &bridge.StatusChangeEvent{
			UserID: msg.UserID,
			Status: msg.Text,
		},
	})
}

func (m *MSTeams) chatMessageToEvent(ctx context.Context, post *msteamsclient.ChatMessage, eventKind string) *bridge.Event {
	return m.chatMessageToEventWithBatch(ctx, post, eventKind, nil, false)
}

func (m *MSTeams) chatMessageToEventWithBatch(ctx context.Context, post *msteamsclient.ChatMessage, eventKind string, attempted map[string]struct{}, batchFailed bool) *bridge.Event {
	if post == nil || post.ConversationID == "" {
		return nil
	}

	var sender *bridge.UserInfo
	if _, alreadyTried := attempted[post.FromMRI]; alreadyTried {
		sender = m.resolveCachedOrBatchUserInfo(post.FromMRI, post.DisplayName, batchFailed)
	} else {
		sender = m.resolveUserInfo(ctx, post.FromMRI, post.DisplayName)
	}

	if sender == nil {
		return nil
	}

	encodedID := encodeTeamsID(post.ConversationID, post.ID)
	m.rememberMessageConv(encodedID, post.ConversationID)

	parentID := ""
	if post.RootMessageID != "" {
		parentID = encodeTeamsID(post.ConversationID, post.RootMessageID)
		m.rememberMessageConv(parentID, post.ConversationID)
	}

	rc := m.cfg.Current()
	text := m.formatIncomingText(ctx, post, eventKind, parentID, rc)

	files := attachmentsToBridgeFiles(post.Attachments, m.postMessageURL(post))
	if text == "" && len(files) == 0 {
		return nil
	}

	if eventKind != eventPostDeleted {
		m.cachePostContext(encodedID, parentID, sender, post.ContentText, rc.MSTeams.ShortenRepliesTo)
	}

	return m.buildMessageBridgeEvent(ctx, post, sender, files, text, encodedID, parentID, eventKind)
}

func effectivePostCreateAt(post *msteamsclient.ChatMessage, eventKind string) int64 {
	if post == nil {
		return 0
	}

	if post.CreateAt > 0 {
		return post.CreateAt
	}

	switch eventKind {
	case "posted", eventPostEdited, eventPostDeleted, "file_event":
		if eventKind == eventPostDeleted && post.DeleteAt > 0 {
			return post.DeleteAt
		}

		if post.EditAt > 0 {
			return post.EditAt
		}

		return time.Now().UnixMilli()
	default:
		return 0
	}
}

func (m *MSTeams) buildMessageBridgeEvent(ctx context.Context, post *msteamsclient.ChatMessage, sender *bridge.UserInfo, files []*bridge.File, text, encodedID, parentID, eventKind string) *bridge.Event {
	createAt := effectivePostCreateAt(post, eventKind)

	if m.isDMConversation(post.ConversationID) {
		return &bridge.Event{
			Type: "direct_message",
			Data: &bridge.DirectMessageEvent{
				Text:      text,
				ChannelID: post.ConversationID,
				Receiver:  m.dmReceiverFor(ctx, post.ConversationID, sender),
				Sender:    sender,
				Files:     files,
				MessageID: encodedID,
				Event:     eventKind,
				ParentID:  parentID,
				CreateAt:  createAt,
			},
		}
	}

	msgType := ""
	if !m.cfg.MSTeams().DisableDefaultMentions && hasMSTeamsBroadcastMention(post.Mentions, text) {
		msgType = "notice"
	}

	return &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			Text:        text,
			ChannelID:   post.ConversationID,
			Sender:      sender,
			ChannelType: m.bridgeChannelType(post.ConversationID),
			MessageType: msgType,
			Files:       files,
			MessageID:   encodedID,
			Event:       eventKind,
			ParentID:    parentID,
			CreateAt:    createAt,
		},
	}
}

func hasMSTeamsBroadcastMention(mentions []msteamsclient.Mention, text string) bool {
	for _, m := range mentions {
		if strings.EqualFold(m.Type, "everyone") {
			return true
		}
	}

	if strings.IndexByte(text, '@') < 0 {
		return false
	}

	return msTeamsBroadcastMentionRegexp.MatchString(text)
}

func (m *MSTeams) formatIncomingText(ctx context.Context, post *msteamsclient.ChatMessage, eventKind, parentID string, rc *config.RuntimeConfig) string {
	text := m.rewriteIncomingMentions(post.ContentText, post.Mentions)
	useUnicode := rc.MSTeams.Formatter.Unicode

	if parentID != "" && !rc.MSTeams.HideReplies {
		parent, ok := m.resolveParentPost(ctx, post.ConversationID, post.RootMessageID, parentID, rc.MSTeams.ShortenRepliesTo)
		if ok && parent.ParentUser != nil && parent.ReplyMsg != "" {
			replyMsg := parent.ReplyMsg
			if rc.MSTeams.DisableDefaultMentions {
				replyMsg = utils.SanitizeDefaultMentions(replyMsg, useUnicode)
			}

			text = text + " (re @" + parent.ParentUser.Nick + ": " + replyMsg + ")"
		}
	}

	switch eventKind {
	case eventPostEdited:
		text = utils.AppendMessageSuffix(text, utils.FormatActionSuffix(utils.SuffixEdited, useUnicode))
	case eventPostDeleted:
		text = utils.AppendMessageSuffix(text, utils.FormatActionSuffix(utils.SuffixDeleted, useUnicode))
	}

	return text
}

func (m *MSTeams) rewriteIncomingMentions(text string, mentions []msteamsclient.Mention) string {
	if text == "" || len(mentions) == 0 {
		return text
	}

	ordered := mentions
	if len(mentions) > 1 {
		ordered = slices.Clone(mentions)
		slices.SortStableFunc(ordered, func(a, b msteamsclient.Mention) int {
			la := len(strings.TrimPrefix(strings.TrimSpace(a.DisplayName), "@"))
			lb := len(strings.TrimPrefix(strings.TrimSpace(b.DisplayName), "@"))

			return lb - la
		})
	}

	for _, mention := range ordered {
		name := strings.TrimPrefix(strings.TrimSpace(mention.DisplayName), "@")
		if name == "" {
			continue
		}

		repl := m.mentionReplacement(mention, name)
		if repl == "" {
			continue
		}

		if updated, ok := replaceMentionToken(text, "@"+name, repl); ok {
			text = updated
		} else if updated, ok := replaceMentionToken(text, name, repl); ok {
			text = updated
		}
	}

	return text
}

func isMentionWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

func replaceMentionToken(text, target, repl string) (string, bool) {
	if target == "" || !strings.Contains(text, target) {
		return text, false
	}

	var b strings.Builder

	replaced := false
	searchFrom := 0
	lastWrite := 0

	for searchFrom <= len(text)-len(target) {
		rel := strings.Index(text[searchFrom:], target)
		if rel < 0 {
			break
		}

		idx := searchFrom + rel
		end := idx + len(target)

		if mentionBoundariesOK(text, idx, end) {
			if target == repl {
				return text, true
			}

			if !replaced {
				b.Grow(len(text))
			}

			b.WriteString(text[lastWrite:idx])
			b.WriteString(repl)

			lastWrite = end
			searchFrom = end
			replaced = true

			continue
		}

		_, size := utf8.DecodeRuneInString(text[idx:])
		searchFrom = idx + max(size, 1)
	}

	if !replaced {
		return text, false
	}

	b.WriteString(text[lastWrite:])

	return b.String(), true
}

func mentionBoundariesOK(text string, start, end int) bool {
	if start > 0 {
		prev, size := utf8.DecodeLastRuneInString(text[:start])
		if isMentionWordRune(prev) || prev == '@' {
			return false
		}

		if (prev == '.' || prev == '-') && start-size > 0 {
			before, _ := utf8.DecodeLastRuneInString(text[:start-size])
			if isMentionWordRune(before) {
				return false
			}
		}
	}

	if end < len(text) {
		next, size := utf8.DecodeRuneInString(text[end:])
		if isMentionWordRune(next) {
			return false
		}

		if (next == '.' || next == '-') && end+size < len(text) {
			after, _ := utf8.DecodeRuneInString(text[end+size:])
			if isMentionWordRune(after) {
				return false
			}
		}
	}

	return true
}

func (m *MSTeams) mentionReplacement(mention msteamsclient.Mention, displayName string) string {
	switch {
	case isValidUserMRI(mention.MRI):
		nick := m.nickForMRI(mention.MRI)
		fallbackNick := "user-" + shortHash(mention.MRI)

		if nick != "" && nick != fallbackNick {
			return "@" + nick
		}

		if clean := strings.TrimPrefix(displayName, "@"); clean != "" {
			if sanitized := sanitizeIRCNick(clean); sanitized != "" {
				return "@" + sanitized
			}

			return "@" + clean
		}

		if nick == "" {
			return ""
		}

		return "@" + nick
	case strings.EqualFold(mention.Type, "everyone"):
		return "@everyone"
	default:
		return "@" + strings.TrimPrefix(displayName, "@")
	}
}

func (m *MSTeams) cachePostContext(encodedID, parentID string, sender *bridge.UserInfo, plainText string, shorten int) {
	if encodedID == "" || plainText == "" || m.msgParentCache == nil {
		return
	}

	rootID := parentID
	if rootID == "" {
		rootID = encodedID
	}

	m.msgParentCache.Add(encodedID, CachedPost{
		RootID:     rootID,
		ParentUser: sender,
		ReplyMsg:   m.formatSummary(plainText, shorten),
	})
}

func (m *MSTeams) emitFileEvent(post *msteamsclient.ChatMessage) {
	files := attachmentsToBridgeFiles(post.Attachments, m.postMessageURL(post))
	if len(files) == 0 {
		return
	}

	sender := m.resolveUserInfo(m.ctx, post.FromMRI, post.DisplayName)
	if sender == nil {
		return
	}

	encodedID := encodeTeamsID(post.ConversationID, post.ID)

	parentID := ""
	if post.RootMessageID != "" {
		parentID = encodeTeamsID(post.ConversationID, post.RootMessageID)
	}

	m.sendEvent(&bridge.Event{
		Type: "file_event",
		Data: &bridge.FileEvent{
			Receiver:    m.dmReceiverFor(m.ctx, post.ConversationID, sender),
			Sender:      sender,
			ChannelID:   post.ConversationID,
			ChannelType: m.bridgeChannelType(post.ConversationID),
			Files:       files,
			MessageID:   encodedID,
			ParentID:    parentID,
			CreateAt:    effectivePostCreateAt(post, "file_event"),
		},
	})
}

func (m *MSTeams) formatSummary(text string, maxLen int) string {
	rc := m.cfg.Current()

	bq := "|"

	switch {
	case rc.MSTeams.Formatter.DisableMarkdownBlockQuote || rc.MSTeams.Formatter.DisableMarkdown:
		bq = utils.BlockQuoteCharDefault
	case rc.MSTeams.Formatter.MarkdownBlockQuoteChar != "":
		bq = rc.MSTeams.Formatter.MarkdownBlockQuoteChar
	case rc.MSTeams.Formatter.Unicode:
		bq = "▕"
	}

	return utils.FormatAndShortenSummary(text, utils.SummaryOpts{
		MaxLength:       maxLen,
		DisableMarkdown: rc.MSTeams.Formatter.DisableMarkdown,
		DisableEmoji:    rc.MSTeams.Formatter.DisableEmoji,
		BlockquoteChar:  bq,
		InlineCodeChar:  rc.MSTeams.Formatter.MarkdownInlineCode,
		LinkText:        rc.MSTeams.Formatter.MarkdownLinkText,
		LinkURL:         rc.MSTeams.Formatter.MarkdownLinkURL,
		CustomEmoji:     rc.MSTeams.Formatter.CustomEmoji,
		Unicode:         rc.MSTeams.Formatter.Unicode,
	})
}

func (m *MSTeams) postMessageURL(post *msteamsclient.ChatMessage) string {
	if post == nil {
		return ""
	}

	var acctType msteamsclient.AccountType
	if m != nil && m.mc != nil {
		acctType = m.mc.TokenState().AccountType
	}

	return teamsMessageURL(acctType, post.ConversationID, post.ID)
}

func isTeamsAMSURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return false
	}

	if !strings.Contains(u.Path, "/v1/objects/") && !strings.Contains(u.Path, "/hostedContents/") {
		return false
	}

	host := strings.ToLower(u.Hostname())

	return host == "graph.microsoft.com" ||
		host == "asm.skype.com" ||
		strings.HasSuffix(host, ".asm.skype.com") ||
		strings.HasSuffix(host, ".teams.microsoft.com") ||
		strings.HasSuffix(host, ".teams.live.com") ||
		strings.HasSuffix(host, ".spaces.skype.com")
}

func attachmentsToBridgeFiles(atts []msteamsclient.Attachment, msgURL string) []*bridge.File {
	if len(atts) == 0 {
		return nil
	}

	out := make([]*bridge.File, 0, len(atts))
	for _, a := range atts {
		if a.URL == "" && a.Name == "" {
			continue
		}

		link := a.URL
		if msgURL != "" && isTeamsAMSURL(link) {
			link = msgURL
		}

		out = append(out, &bridge.File{
			Name:     a.Name,
			Size:     a.Size,
			URL:      link,
			MimeType: a.ContentType,
			Width:    a.Width,
			Height:   a.Height,
		})
	}

	return out
}

func teamsEmotionToIRC(key string) string {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case emotionLike:
		return "thumbsup"
	case emotionHeart:
		return emotionHeart
	case emotionLaugh:
		return "laughing"
	case emotionSurprised:
		return "open_mouth"
	case emotionSad:
		return "cry"
	case emotionAngry:
		return emotionAngry
	case "hearteyes":
		return "heart_eyes"
	case "thumbsdown":
		return "-1"
	case "clap":
		return "clap"
	case "100":
		return "100"
	default:
		return key
	}
}

func ircEmojiToTeamsEmotion(emoji string, customEmoji map[string]string) string {
	clean := strings.Trim(strings.TrimSpace(emoji), ":")
	switch strings.ToLower(clean) {
	case "+1", "thumbsup", emotionLike:
		return emotionLike
	case emotionHeart, "red_heart":
		return emotionHeart
	case "laughing", emotionLaugh, "joy", "rofl":
		return emotionLaugh
	case "open_mouth", emotionSurprised, "astonished":
		return emotionSurprised
	case "cry", emotionSad, "sob":
		return emotionSad
	case emotionAngry, "rage":
		return emotionAngry
	default:
		if unicodeEmoji, ok := utils.EmojiFromAlias(clean, customEmoji); ok && unicodeEmoji != "" {
			return unicodeEmoji
		}

		return clean
	}
}

func (m *MSTeams) bridgeChannelType(convID string) string {
	conv := m.mc.GetChannel(convID)
	if conv == nil {
		if m.isDMConversation(convID) {
			return channelTypeDirect
		}

		return channelTypePublic
	}

	switch conv.Type {
	case msteamsclient.ConversationDM, msteamsclient.ConversationSelfNote:
		return channelTypeDirect
	case msteamsclient.ConversationGroup, msteamsclient.ConversationMeeting:
		return channelTypeGroup
	default:
		return channelTypePublic
	}
}

func (m *MSTeams) ensureConversationSynced(ctx context.Context, convID string) {
	if convID == "" || m.mc == nil || m.mc.GetChannel(convID) != nil {
		return
	}

	if !m.allowConvSync(convID, time.Now()) {
		return
	}

	syncCtx, cancel := context.WithTimeout(ctx, convSyncTimeout)
	defer cancel()

	err := m.UpdateChannels(syncCtx)
	if err != nil && logger != nil {
		logger.Debugf("ensureConversationSynced(%s) failed: %v", convID, m.redactErr(err))
	}
}

func (m *MSTeams) IsLogExcludedChannelID(channelID string) bool {
	return m.isLogExcludedChannel(channelID)
}

func (m *MSTeams) isLogExcludedChannel(convID string) bool {
	if m == nil || m.cfg == nil || convID == "" {
		return false
	}

	brCfg := &m.cfg.Current().MSTeams.Bridge
	if !brCfg.HasLogExcludeChannels() {
		return false
	}

	if isDirectConvID(convID) {
		return false
	}

	var (
		conv        *msteamsclient.Conversation
		displayName string
		topic       string
	)

	if m.mc != nil {
		conv = m.mc.GetChannel(convID)
		if conv != nil {
			if conv.Type == msteamsclient.ConversationDM || conv.Type == msteamsclient.ConversationSelfNote {
				return false
			}

			displayName = conv.DisplayName
			topic = conv.Topic
		}
	}

	ircName := m.cachedIRCChannelName(convID, conv)

	return brCfg.IsLogExcludedChannel(convID, ircName, displayName, topic)
}

func (m *MSTeams) cachedIRCChannelName(convID string, conv *msteamsclient.Conversation) string {
	m.namesMu.RLock()
	ircName := m.chanByID[convID]
	m.namesMu.RUnlock()

	if ircName == "" && conv != nil {
		var (
			primaryTeamID string
			multiTeam     bool
		)

		if conv.Type == msteamsclient.ConversationChannel && m.mc != nil {
			teams := m.mc.GetTeams()
			if len(teams) > 0 {
				slices.SortFunc(teams, func(a, b *msteamsclient.Team) int {
					return strings.Compare(a.ID, b.ID)
				})
				primaryTeamID = teams[0].ID
			}

			multiTeam = len(teams) > 1
		}

		prefixMain := m.cfg != nil && m.cfg.MSTeams().PrefixMainTeam

		m.namesMu.RLock()
		ircName = m.baseChannelNameLocked(conv, primaryTeamID, multiTeam, prefixMain)
		m.namesMu.RUnlock()
	}

	if len(ircName) > maxIRCChannelNameLen {
		ircName = strings.TrimRight(truncateUTF8(ircName, maxIRCChannelNameLen), "-_.")
	}

	return ircName
}

func (m *MSTeams) isDMConversation(convID string) bool {
	trimmed := strings.TrimSpace(convID)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return false
	}

	if isDirectConvID(trimmed) {
		return true
	}

	if m.mc == nil {
		return false
	}

	conv := m.mc.GetChannel(trimmed)
	if conv == nil {
		return false
	}

	return conv.Type == msteamsclient.ConversationDM || conv.Type == msteamsclient.ConversationSelfNote
}

func (m *MSTeams) dmReceiverFor(ctx context.Context, convID string, sender *bridge.UserInfo) *bridge.UserInfo {
	if !m.isDMConversation(convID) {
		return nil
	}

	me := m.GetMe()
	if me == nil {
		return nil
	}

	if sender != nil && sender.User != me.User {
		return me
	}

	otherMRI, ok := m.GetDMOtherUserID(convID, me.User)
	if !ok || otherMRI == "" {
		return me
	}

	if other := m.resolveUserInfo(ctx, otherMRI, ""); other != nil {
		return other
	}

	return me
}
