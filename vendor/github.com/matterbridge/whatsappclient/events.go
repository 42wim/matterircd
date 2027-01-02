package whatsappclient

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func (c *Client) handleWhatsAppEvent(rawEvt any) {
	if c.handleConnectionEvent(rawEvt) {
		return
	}

	switch evt := rawEvt.(type) {
	case *events.Message:
		c.handleMessageEvent(evt)
	case *events.PushName:
		c.handlePushNameEvent(evt)
	case *events.Contact:
		c.handleContactEvent(evt)
	case *events.JoinedGroup:
		c.handleJoinedGroupEvent(evt)
	case *events.GroupInfo:
		c.handleGroupInfoEvent(evt)
	case *events.ChatPresence:
		c.handleChatPresenceEvent(evt)
	case *events.Presence:
		c.handlePresenceEvent(evt)
	case *events.Picture:
		c.handlePictureEvent(evt)
	case *events.UserAbout:
		c.handleUserAboutEvent(evt)
	case *events.DeleteForMe:
		c.handleDeleteForMeEvent(evt)
	case *events.AppStateSyncComplete:
		c.handleAppStateSyncComplete(evt)
	case *events.HistorySync:
		c.handleHistorySyncEvent(evt)
	}
}

func (c *Client) handleAppStateSyncComplete(evt *events.AppStateSyncComplete) {
	if c.presencePending.Load() && c.enablePresence.Load() {
		c.announcePresenceAsync()
	}

	dirty := c.fullSyncContactsDirty.Swap(false)
	if evt != nil && evt.Name == appstate.WAPatchCriticalUnblockLow {
		c.SyncContacts(c.eventCtx())

		dirty = true
	}

	if dirty {
		c.emit(&Message{Type: EventContactUpdate})
	}
}

func (c *Client) handleConnectionEvent(rawEvt any) bool {
	switch evt := rawEvt.(type) {
	case *events.Connected:
		c.handleConnectedEvent()

		return true
	case *events.Disconnected:
		c.clearResetInFlight()
		c.notifyDisconnect(EventDisconnected, nil, false)

		return true
	case *events.KeepAliveTimeout:
		c.handleKeepAliveTimeout(evt)

		return true
	case *events.KeepAliveRestored:
		c.clearResetInFlight()
		c.logger.Debug("WhatsApp keepalive restored")

		return true
	case *events.StreamReplaced:
		c.notifyDisconnect(EventDisconnected, fmt.Errorf("%w: stream replaced by another connection", ErrAuthExpired), true)
		c.teardownCurrentSessionAsync()

		return true
	case *events.LoggedOut:
		c.notifyDisconnect(EventLoggedOut, ErrAuthExpired, true)
		c.teardownCurrentSessionAsync()

		return true
	case *events.ClientOutdated:
		c.notifyDisconnect(EventClientOutdated, ErrClientOutdated, true)
		c.teardownCurrentSessionAsync()

		return true
	case *events.TemporaryBan:
		c.notifyDisconnect(EventDisconnected, fmt.Errorf("%w: temporarily banned (%s)", ErrAuthExpired, evt.String()), true)
		c.teardownCurrentSessionAsync()

		return true
	case *events.ConnectFailure:
		c.notifyDisconnect(EventDisconnected, fmt.Errorf("%w: connect failure (%s)", ErrAuthExpired, evt.Reason.String()), true)
		c.teardownCurrentSessionAsync()

		return true
	default:
		return false
	}
}

func (c *Client) handleConnectedEvent() {
	if c.closing.Load() || c.sessionExpired.Load() {
		return
	}

	c.resetSuspendWatchdog()
	c.resetMu.Lock()
	c.connectGen.Add(1)
	c.connected.Store(true)
	c.initialConnected.Store(true)
	c.keepAliveResetInFlight.Store(false)
	c.resetInFlightGen.Store(0)
	c.resetMu.Unlock()
	c.resetPresenceState()
	c.signalConnectReady(nil)

	if c.enablePresence.Load() {
		c.announcePresenceAsync()
	}

	c.emit(&Message{Type: EventConnected})
	c.enqueueConnectCallback()
}

func (c *Client) handleKeepAliveTimeout(evt *events.KeepAliveTimeout) {
	if evt == nil || !c.connected.Load() {
		return
	}

	if evt.ErrorCount < keepAliveTimeoutResetThreshold {
		if !evt.LastSuccess.IsZero() {
			c.logger.Warnf("WhatsApp keepalive timed out (%d/%d, last success %s ago)",
				evt.ErrorCount, keepAliveTimeoutResetThreshold, time.Since(evt.LastSuccess).Round(time.Second))
		} else {
			c.logger.Warnf("WhatsApp keepalive timed out (%d/%d)", evt.ErrorCount, keepAliveTimeoutResetThreshold)
		}

		return
	}

	c.RLock()
	ctx := c.Ctx
	c.RUnlock()

	if ctx == nil {
		return
	}

	c.triggerConnectionReset(ctx, nil, func() {
		if !evt.LastSuccess.IsZero() {
			c.logger.Warnf("WhatsApp keepalive timed out %d consecutive times (last success %s ago); forcing reconnect",
				evt.ErrorCount, time.Since(evt.LastSuccess).Round(time.Second))
		} else {
			c.logger.Warnf("WhatsApp keepalive timed out %d consecutive times; forcing reconnect", evt.ErrorCount)
		}
	})
}

func (c *Client) announcePresenceAsync() {
	c.RLock()
	wa := c.wa
	ctx := c.Ctx
	c.RUnlock()

	if wa == nil || ctx == nil || ctx.Err() != nil {
		return
	}

	c.presencePending.Store(true)

	go func() {
		err := c.sendPresenceOn(ctx, wa, true)

		c.RLock()
		stillCurrent := c.wa == wa
		c.RUnlock()

		if !stillCurrent {
			return
		}

		if errors.Is(err, whatsmeow.ErrNoPushName) {
			c.logger.Debugf("deferring WhatsApp presence announcement until push name syncs: %v", err)

			return
		}

		c.presencePending.Store(false)

		if err != nil {
			c.logger.Warnf("failed to announce WhatsApp presence: %v", c.redactErr(err))
		}
	}()
}

func (c *Client) notifyDisconnect(evType EventType, err error, fatal bool) {
	c.connected.Store(false)
	c.resetPresenceState()

	if fatal {
		c.storeFatalErr(err)
		c.sessionExpired.Store(true)
		c.signalConnectReady(err)
	}

	c.emit(&Message{Type: evType, Err: err})

	if c.initialConnected.Load() {
		c.enqueueDisconnectCallback(err, fatal)
	}
}

func (c *Client) handleMessageEvent(evt *events.Message) {
	if evt == nil || evt.Message == nil {
		return
	}

	if isIgnoredJID(evt.Info.Chat) || evt.Info.IsIncomingBroadcast() {
		return
	}

	ctx := c.eventCtx()

	chatJID := c.resolveChatJID(ctx, evt.Info.Chat, evt.Info.RecipientAlt, evt.Info.IsGroup)
	if chatJID.IsEmpty() {
		return
	}

	senderJID, senderLID := c.resolveCanonicalJID(ctx, evt.Info.Sender, evt.Info.SenderAlt)
	if senderJID.IsEmpty() {
		return
	}

	// Suppress our own outbound echoes already sent through this client.
	sentKey := chatJID.String() + ":" + evt.Info.ID
	if c.isOutboundEcho(evt, sentKey) {
		return
	}

	me := c.Me()
	isSelfNote := !evt.Info.IsGroup && me != nil && chatJID.String() == me.JID

	c.cacheMessageSender(senderJID, senderLID, evt.Info.PushName, me)

	// Handle reactions, edits, and revokes before regular message extraction.
	if c.handleSpecialMessage(ctx, evt, chatJID, senderJID, isSelfNote) {
		return
	}

	text, attachments, ci, motionParentID := c.extractIncomingMessageContent(evt.Info.ID, evt.Message, evt.RawMessage)
	if text == "" && len(attachments) == 0 {
		return
	}

	post := c.buildChatMessage(ctx, evt, chatJID, senderJID, isSelfNote, text, attachments, ci, motionParentID)
	c.cacheMessage(sentKey, post)
	c.authorCache.Add(sentKey, post.SenderJID)

	if evt.Info.ID != "" && !c.markPostedEmitted(sentKey) {
		return
	}

	c.emit(&Message{
		Type:    EventPosted,
		Post:    post,
		ConvID:  post.ConvID,
		UserID:  post.SenderJID,
		IsGroup: post.IsGroup,
	})
}

// markPostedEmitted records key as an emitted EventPosted and reports whether
// this is the first emission (false for duplicate redelivered stanzas).
func (c *Client) markPostedEmitted(key string) bool {
	if key == "" || c.emittedPosted == nil {
		return true
	}

	existed, _ := c.emittedPosted.ContainsOrAdd(key, struct{}{})

	return !existed
}

// isOutboundEcho reports whether evt is a self-echo of a message sent by this
// client. Edits and revokes carry a non-empty Edit attribute and may reuse the
// original message ID on the wire, so they are never suppressed via sentCache.
func (c *Client) isOutboundEcho(evt *events.Message, sentKey string) bool {
	if !evt.Info.IsFromMe || evt.IsEdit || evt.Info.Edit != types.EditAttributeEmpty {
		return false
	}

	return c.sentCache.Contains(sentKey)
}

func (c *Client) handleDeleteForMeEvent(evt *events.DeleteForMe) {
	if evt == nil || evt.FromFullSync || evt.MessageID == "" || isIgnoredJID(evt.ChatJID) {
		return
	}

	ctx := c.eventCtx()
	isGroup := evt.ChatJID.Server == types.GroupServer

	chatJID := c.resolveChatJID(ctx, evt.ChatJID, types.EmptyJID, isGroup)
	if chatJID.IsEmpty() {
		return
	}

	me := c.Me()
	if me == nil || me.JID == "" {
		return
	}

	isSelfNote := !isGroup && chatJID.String() == me.JID

	targetAuthorJID := c.resolveDeleteForMeAuthor(ctx, evt, chatJID, me.JID, isGroup)

	cacheKey := chatJID.String() + ":" + evt.MessageID
	c.msgCache.Remove(cacheKey)
	c.authorCache.Remove(cacheKey)

	post := &ChatMessage{
		ID:              evt.MessageID,
		TargetID:        evt.MessageID,
		TargetAuthorJID: targetAuthorJID,
		Timestamp:       safeUnixMilli(evt.Timestamp),
		ConvID:          chatJID.String(),
		IsGroup:         isGroup,
		IsSelfNote:      isSelfNote,
		SenderJID:       me.JID,
	}

	c.emit(&Message{
		Type:    EventPostDeleted,
		Post:    post,
		ConvID:  post.ConvID,
		UserID:  post.SenderJID,
		IsGroup: post.IsGroup,
	})
}

func (c *Client) resolveDeleteForMeAuthor(ctx context.Context, evt *events.DeleteForMe, chatJID types.JID, meJID string, isGroup bool) string {
	if evt.IsFromMe {
		return meJID
	}

	if !evt.SenderJID.IsEmpty() {
		resolved, _ := c.resolveCanonicalJID(ctx, evt.SenderJID, types.EmptyJID)
		if !resolved.IsEmpty() {
			return resolved.String()
		}
	} else if !isGroup {
		return chatJID.String()
	}

	return c.cachedMessageAuthorJID(chatJID.String(), evt.MessageID)
}

func (c *Client) buildChatMessage(
	ctx context.Context,
	evt *events.Message,
	chatJID, senderJID types.JID,
	isSelfNote bool,
	text string,
	attachments []Attachment,
	ci *waE2E.ContextInfo,
	motionParentID string,
) *ChatMessage {
	mentions, normText := c.extractMentions(ctx, ci, text)
	quote, expiresIn := c.applyMotionParentDefaults(chatJID, senderJID, motionParentID, c.extractQuote(ctx, ci), ci.GetExpiration())

	return &ChatMessage{
		ID:               evt.Info.ID,
		Timestamp:        safeUnixMilli(evt.Info.Timestamp),
		ConvID:           chatJID.String(),
		IsGroup:          evt.Info.IsGroup,
		IsSelfNote:       isSelfNote,
		SenderJID:        senderJID.String(),
		Text:             normText,
		Attachments:      attachments,
		Mentions:         mentions,
		Quote:            quote,
		ExpiresInSeconds: expiresIn,
	}
}

func (c *Client) applyMotionParentDefaults(
	chatJID, senderJID types.JID,
	motionParentID string,
	quote *Quote,
	expiresIn uint32,
) (*Quote, uint32) {
	if motionParentID == "" {
		return quote, expiresIn
	}

	var parent *ChatMessage

	if entry, ok := c.msgCache.Peek(chatJID.String() + ":" + motionParentID); ok && entry.post != nil && !entry.isExpired(time.Now()) {
		parent = entry.post
	}

	if quote == nil {
		authorJID := senderJID.String()
		if parent != nil && parent.SenderJID != "" {
			authorJID = parent.SenderJID
		}

		quote = &Quote{
			ID:        motionParentID,
			AuthorJID: authorJID,
		}
	}

	if expiresIn == 0 && parent != nil {
		expiresIn = parent.ExpiresInSeconds
	}

	return quote, expiresIn
}

func (c *Client) handleSpecialMessage(ctx context.Context, evt *events.Message, chatJID, senderJID types.JID, isSelfNote bool) bool {
	msg := unwrapMessageContainer(evt.Message)

	if react := msg.GetReactionMessage(); react != nil {
		c.handleIncomingReaction(ctx, evt, chatJID, senderJID, isSelfNote, react)

		return true
	}

	if encReact := msg.GetEncReactionMessage(); encReact != nil {
		c.handleIncomingEncReaction(ctx, evt, chatJID, senderJID, isSelfNote, encReact)

		return true
	}

	if secEnc := msg.GetSecretEncryptedMessage(); secEnc != nil && secEnc.GetSecretEncType() == waE2E.SecretEncryptedMessage_MESSAGE_EDIT {
		c.handleIncomingSecretEdit(ctx, evt, chatJID, senderJID, isSelfNote, secEnc)

		return true
	}

	protoMsg := msg.GetProtocolMessage()
	if protoMsg == nil {
		if ed := msg.GetEditedMessage().GetMessage(); ed != nil {
			protoMsg = ed.GetProtocolMessage()
		}
	}

	if protoMsg == nil {
		return false
	}

	switch protoMsg.GetType() {
	case waE2E.ProtocolMessage_MESSAGE_EDIT:
		c.handleIncomingEdit(ctx, evt, chatJID, senderJID, isSelfNote, protoMsg)

		return true
	case waE2E.ProtocolMessage_REVOKE:
		c.handleIncomingRevoke(ctx, evt, chatJID, senderJID, isSelfNote, protoMsg)

		return true
	default:
		return false
	}
}

func (c *Client) handleIncomingEncReaction(
	ctx context.Context,
	evt *events.Message,
	chatJID, senderJID types.JID,
	isSelfNote bool,
	encReact *waE2E.EncReactionMessage,
) {
	c.RLock()
	wa := c.wa
	c.RUnlock()

	if wa == nil {
		return
	}

	react, err := wa.DecryptReaction(ctx, evt)
	if err != nil {
		if c.debugEnabled() {
			c.logger.Debugf("failed to decrypt WhatsApp reaction in %s: %v", c.redactJID(chatJID), c.redactErr(err))
		}

		return
	}

	if react.GetKey() == nil {
		react.Key = encReact.GetTargetMessageKey()
	}

	c.handleIncomingReaction(ctx, evt, chatJID, senderJID, isSelfNote, react)
}

func (c *Client) handleIncomingSecretEdit(
	ctx context.Context,
	evt *events.Message,
	chatJID, senderJID types.JID,
	isSelfNote bool,
	secEnc *waE2E.SecretEncryptedMessage,
) {
	c.RLock()
	wa := c.wa
	c.RUnlock()

	if wa == nil {
		return
	}

	decrypted, err := wa.DecryptSecretEncryptedMessage(ctx, evt)
	if err != nil {
		if c.debugEnabled() {
			c.logger.Debugf("failed to decrypt WhatsApp secret edit in %s: %v", c.redactJID(chatJID), c.redactErr(err))
		}

		return
	}

	protoMsg := decrypted.GetProtocolMessage()
	if protoMsg == nil {
		if ed := decrypted.GetEditedMessage().GetMessage(); ed != nil {
			protoMsg = ed.GetProtocolMessage()
		}
	}

	if protoMsg == nil {
		protoMsg = &waE2E.ProtocolMessage{
			Key:           secEnc.GetTargetMessageKey(),
			Type:          waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
			EditedMessage: decrypted,
		}
	} else if protoMsg.GetKey() == nil {
		protoMsg.Key = secEnc.GetTargetMessageKey()
	}

	c.handleIncomingEdit(ctx, evt, chatJID, senderJID, isSelfNote, protoMsg)
}

func (c *Client) handleIncomingReaction(
	ctx context.Context,
	evt *events.Message,
	chatJID, senderJID types.JID,
	isSelfNote bool,
	react *waE2E.ReactionMessage,
) {
	key := react.GetKey()
	if key == nil || key.GetID() == "" {
		return
	}

	emoji := react.GetText()

	evType := EventReactionAdded
	if emoji == "" {
		evType = EventReactionRemoved
	}

	post := &ChatMessage{
		ID:              evt.Info.ID,
		TargetID:        key.GetID(),
		TargetAuthorJID: c.resolveKeyAuthorJID(ctx, chatJID, senderJID, key.GetID(), key.GetParticipant(), key.GetFromMe(), evt.Info.IsFromMe, evt.Info.IsGroup),
		Timestamp:       safeUnixMilli(evt.Info.Timestamp),
		ConvID:          chatJID.String(),
		IsGroup:         evt.Info.IsGroup,
		IsSelfNote:      isSelfNote,
		SenderJID:       senderJID.String(),
		Emoji:           emoji,
	}

	c.emit(&Message{
		Type:    evType,
		Post:    post,
		ConvID:  post.ConvID,
		UserID:  post.SenderJID,
		IsGroup: post.IsGroup,
	})
}

func (c *Client) handleIncomingEdit(
	ctx context.Context,
	evt *events.Message,
	chatJID, senderJID types.JID,
	isSelfNote bool,
	protoMsg *waE2E.ProtocolMessage,
) {
	targetID := protoMsg.GetKey().GetID()
	if targetID == "" {
		return
	}

	cacheKey := chatJID.String() + ":" + targetID
	if (!evt.Info.IsFromMe || !protoMsg.GetKey().GetFromMe()) && !c.matchesCachedAuthor(ctx, cacheKey, senderJID) {
		if c.debugEnabled() {
			c.logger.Debugf("ignoring WhatsApp edit for %s from unverified/non-author %s", targetID, c.redactJID(senderJID))
		}

		return
	}

	text, attachments, ci := extractMessageContent(protoMsg.GetEditedMessage())
	if text == "" && len(attachments) == 0 {
		return
	}

	mentions, normText := c.extractMentions(ctx, ci, text)

	post := &ChatMessage{
		ID:               evt.Info.ID,
		TargetID:         targetID,
		Timestamp:        safeUnixMilli(evt.Info.Timestamp),
		ConvID:           chatJID.String(),
		IsGroup:          evt.Info.IsGroup,
		IsSelfNote:       isSelfNote,
		SenderJID:        senderJID.String(),
		Text:             normText,
		Attachments:      attachments,
		Mentions:         mentions,
		Quote:            c.extractQuote(ctx, ci),
		ExpiresInSeconds: ci.GetExpiration(),
	}

	c.recordEditedMessage(cacheKey, targetID, post)

	c.emit(&Message{
		Type:    EventPostEdited,
		Post:    post,
		ConvID:  post.ConvID,
		UserID:  post.SenderJID,
		IsGroup: post.IsGroup,
	})
}

func (c *Client) handleIncomingRevoke(
	ctx context.Context,
	evt *events.Message,
	chatJID, senderJID types.JID,
	isSelfNote bool,
	protoMsg *waE2E.ProtocolMessage,
) {
	key := protoMsg.GetKey()
	if key == nil || key.GetID() == "" {
		return
	}

	targetID := key.GetID()
	cacheKey := chatJID.String() + ":" + targetID

	if !c.isAuthorizedRevoke(ctx, chatJID, senderJID, evt.Info.IsFromMe, key.GetFromMe(), evt.Info.IsGroup, cacheKey) {
		return
	}

	targetAuthorJID := c.resolveKeyAuthorJID(ctx, chatJID, senderJID, targetID, key.GetParticipant(), key.GetFromMe(), evt.Info.IsFromMe, evt.Info.IsGroup)

	c.msgCache.Remove(cacheKey)
	c.authorCache.Remove(cacheKey)

	post := &ChatMessage{
		ID:              evt.Info.ID,
		TargetID:        targetID,
		TargetAuthorJID: targetAuthorJID,
		Timestamp:       safeUnixMilli(evt.Info.Timestamp),
		ConvID:          chatJID.String(),
		IsGroup:         evt.Info.IsGroup,
		IsSelfNote:      isSelfNote,
		SenderJID:       senderJID.String(),
	}

	c.emit(&Message{
		Type:    EventPostDeleted,
		Post:    post,
		ConvID:  post.ConvID,
		UserID:  post.SenderJID,
		IsGroup: post.IsGroup,
	})
}

func (c *Client) matchesCachedAuthor(ctx context.Context, cacheKey string, senderJID types.JID) bool {
	cachedAuthor := ""

	if entry, ok := c.msgCache.Get(cacheKey); ok && entry.post != nil {
		if entry.isExpired(time.Now()) {
			c.msgCache.Remove(cacheKey)
		} else if entry.post.SenderJID != "" {
			cachedAuthor = entry.post.SenderJID
		}
	}

	if cachedAuthor == "" {
		if author, ok := c.authorCache.Get(cacheKey); ok && author != "" {
			cachedAuthor = author
		}
	}

	if cachedAuthor == "" {
		return false
	}

	if cachedAuthor == senderJID.String() {
		return true
	}

	parsed, err := types.ParseJID(cachedAuthor)
	if err != nil {
		return false
	}

	canon, _ := c.resolveCanonicalJID(ctx, parsed, types.EmptyJID)

	return !canon.IsEmpty() && canon.String() == senderJID.String()
}

func (c *Client) isAuthorizedRevoke(ctx context.Context, chatJID, senderJID types.JID, evtFromMe, keyFromMe, isGroup bool, cacheKey string) bool {
	if keyFromMe {
		if evtFromMe {
			return true
		}

		if !c.matchesCachedAuthor(ctx, cacheKey, senderJID) {
			if c.debugEnabled() {
				c.logger.Debugf("ignoring WhatsApp own-message revoke for %s from unverified/non-author %s", c.redactCacheKey(chatJID, cacheKey), c.redactJID(senderJID))
			}

			return false
		}

		return true
	}

	if !isGroup {
		return false
	}

	// Always verify against fresh group metadata and fail closed if lookup fails
	// or the sender is not a current group administrator.
	fresh := c.refreshGroupInfo(ctx, chatJID)
	if fresh == nil || !slices.Contains(fresh.Admins, senderJID.String()) {
		if c.debugEnabled() {
			c.logger.Debugf("ignoring WhatsApp admin revoke for %s from unverified/non-admin %s", c.redactCacheKey(chatJID, cacheKey), c.redactJID(senderJID))
		}

		return false
	}

	return true
}

func (c *Client) refreshGroupInfo(ctx context.Context, groupJID types.JID) *Group {
	c.RLock()
	wa := c.wa
	getFn := c.getGroupInfoFunc
	c.RUnlock()

	if wa == nil && getFn == nil {
		return nil
	}

	reqCtx, cancel := context.WithTimeout(ctx, groupInfoRefreshTimeout)
	defer cancel()

	var (
		gi  *types.GroupInfo
		err error
	)

	start := time.Now()

	if getFn != nil {
		gi, err = getFn(reqCtx, groupJID)
	} else {
		gi, err = wa.GetGroupInfo(reqCtx, groupJID)
	}

	dur := time.Since(start)
	c.recordAPICall(dur, err)

	if err != nil {
		if c.apiDebugEnabled() {
			c.apiLogger.Debugf("GetGroupInfo #0 failed (%s): %v", dur.Round(time.Millisecond), c.redactErr(err))
		}
	} else if c.apiWarnEnabled() {
		c.apiLogger.Warnf("GetGroupInfo #0 (%s)", dur.Round(time.Millisecond))
	}

	if err != nil || gi == nil || gi.IsParent {
		return nil
	}

	fresh := c.groupInfoToModel(reqCtx, gi)
	if fresh != nil {
		c.Users.SetGroup(fresh)
	}

	return fresh
}

func (c *Client) resolveKeyAuthorJID(ctx context.Context, chatJID, senderJID types.JID, targetID, participant string, keyFromMe, evtFromMe, isGroup bool) string {
	if participant != "" {
		jid, err := types.ParseJID(participant)
		if err == nil {
			canon, _ := c.resolveCanonicalJID(ctx, jid, types.EmptyJID)
			if !canon.IsEmpty() {
				return canon.String()
			}
		}
	}

	// key.FromMe is relative to the event sender, not this client.
	if keyFromMe {
		return senderJID.String()
	}

	if !isGroup {
		if evtFromMe {
			return chatJID.String()
		}

		if me := c.Me(); me != nil {
			return me.JID
		}
	}

	if targetID != "" && !chatJID.IsEmpty() {
		return c.cachedMessageAuthorJID(chatJID.String(), targetID)
	}

	return ""
}

func (c *Client) cachedMessageAuthorJID(convID, msgID string) string {
	if c.authorCache != nil {
		if author, ok := c.authorCache.Get(convID + ":" + msgID); ok && author != "" {
			return author
		}
	}

	if cached := c.GetCachedMessage(convID, msgID); cached != nil && cached.SenderJID != "" {
		return cached.SenderJID
	}

	return ""
}

func (c *Client) extractMentions(ctx context.Context, ci *waE2E.ContextInfo, text string) ([]string, string) {
	if ci == nil || len(ci.GetMentionedJID()) == 0 {
		return nil, text
	}

	raw := ci.GetMentionedJID()
	out := make([]string, 0, len(raw))
	remaps := make(map[string]string)

	for _, s := range raw {
		jid, err := types.ParseJID(s)
		if err != nil {
			continue
		}

		canon, _ := c.resolveCanonicalJID(ctx, jid, types.EmptyJID)
		if !canon.IsEmpty() {
			out = append(out, canon.String())

			if jid.User != "" && canon.User != "" && jid.User != canon.User {
				remaps[jid.User] = canon.User
			}
		}
	}

	if len(remaps) > 0 && text != "" {
		text = rewriteMentionTokens(text, remaps)
	}

	return out, text
}

func rewriteMentionTokens(text string, remaps map[string]string) string {
	var out strings.Builder

	for i := 0; i < len(text); {
		if nextIdx, ok := matchCodeOrURLSpan(text, i); ok {
			out.WriteString(text[i:nextIdx])

			i = nextIdx

			continue
		}

		if text[i] == '@' && canStartMentionByte(text, i) {
			j := i + 1
			for j < len(text) && isASCIIWordByte(text[j]) {
				j++
			}

			if repl, end, ok := lookupRemapToken(text, i, j, remaps); ok {
				out.WriteByte('@')
				out.WriteString(repl)

				i = end

				continue
			}
		}

		out.WriteByte(text[i])
		i++
	}

	return out.String()
}

func canStartMentionByte(text string, i int) bool {
	if i == 0 || !isASCIIWordByte(text[i-1]) {
		return true
	}

	return text[i-1] == '_' && (i == 1 || !isASCIIWordByte(text[i-2]))
}

func lookupRemapToken(text string, atIdx, maxEnd int, remaps map[string]string) (string, int, bool) {
	for end := maxEnd; end > atIdx+1; end-- {
		if end < maxEnd && text[end] != '.' && text[end] != '_' {
			break
		}

		if repl, ok := remaps[text[atIdx+1:end]]; ok {
			return repl, end, true
		}
	}

	return "", 0, false
}

func matchCodeOrURLSpan(text string, i int) (int, bool) {
	if strings.HasPrefix(text[i:], "```") {
		if end := strings.Index(text[i+3:], "```"); end >= 0 {
			return i + 3 + end + 3, true
		}

		return len(text), true
	}

	if text[i] == '`' {
		if end := strings.IndexByte(text[i+1:], '`'); end >= 0 {
			return i + 1 + end + 1, true
		}

		return i + 1, true
	}

	if strings.HasPrefix(text[i:], "http://") || strings.HasPrefix(text[i:], "https://") {
		j := i
		for j < len(text) && text[j] != ' ' && text[j] != '\t' && text[j] != '\n' && text[j] != '\r' {
			j++
		}

		return j, true
	}

	return i, false
}

func isASCIIWordByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == '-' || b == '.'
}

func (c *Client) extractQuote(ctx context.Context, ci *waE2E.ContextInfo) *Quote {
	if ci == nil || ci.GetStanzaID() == "" {
		return nil
	}

	authorJID := ""

	if p := ci.GetParticipant(); p != "" {
		jid, err := types.ParseJID(p)
		if err == nil {
			canon, _ := c.resolveCanonicalJID(ctx, jid, types.EmptyJID)
			if !canon.IsEmpty() {
				authorJID = canon.String()
			}
		}
	}

	qText, _, _ := extractMessageContent(ci.GetQuotedMessage())

	return &Quote{
		ID:        ci.GetStanzaID(),
		AuthorJID: authorJID,
		Text:      qText,
	}
}

func (c *Client) resolveChatJID(ctx context.Context, chat, alt types.JID, isGroup bool) types.JID {
	if isGroup {
		return chat.ToNonAD()
	}

	canon, _ := c.resolveCanonicalJID(ctx, chat, alt)

	return canon
}

func (c *Client) cacheMessageSender(senderJID types.JID, senderLID, rawPushName string, me *User) {
	jidStr := senderJID.String()
	pushName := strings.TrimSpace(rawPushName)

	if pushName == "" {
		if existing := c.Users.Get(jidStr); existing != nil && (senderLID == "" || existing.LID == senderLID) {
			return
		}
	}

	pushNameChanged := c.cacheUserPushNameChanged(&User{
		JID:         jidStr,
		LID:         senderLID,
		PhoneNumber: phoneFromJID(senderJID),
		PushName:    pushName,
		Me:          me != nil && jidStr == me.JID,
	})

	if pushNameChanged {
		c.emit(&Message{
			Type:   EventContactUpdate,
			UserID: jidStr,
		})
	}
}

const maxUnwrapDepth = 8

func nextContainerMessage(msg *waE2E.Message) *waE2E.Message {
	if dsm := msg.GetDeviceSentMessage().GetMessage(); dsm != nil {
		return dsm
	}

	if ephem := msg.GetEphemeralMessage().GetMessage(); ephem != nil {
		return ephem
	}

	if vo := msg.GetViewOnceMessage().GetMessage(); vo != nil {
		return vo
	}

	if vo2 := msg.GetViewOnceMessageV2().GetMessage(); vo2 != nil {
		return vo2
	}

	if vo2Ext := msg.GetViewOnceMessageV2Extension().GetMessage(); vo2Ext != nil {
		return vo2Ext
	}

	return nil
}

func unwrapMessageContainer(msg *waE2E.Message) *waE2E.Message {
	for range maxUnwrapDepth {
		next := nextContainerMessage(msg)
		if next == nil || next == msg {
			return msg
		}

		msg = next
	}

	return msg
}

func findMessageAssociation(root *waE2E.Message) *waE2E.MessageAssociation {
	cur := root
	for range maxUnwrapDepth {
		if cur == nil {
			return nil
		}

		if assoc := cur.GetMessageContextInfo().GetMessageAssociation(); assoc != nil {
			return assoc
		}

		next := nextContainerMessage(cur)
		if next == nil {
			next = cur.GetAssociatedChildMessage().GetMessage()
		}

		if next == nil || next == cur {
			return nil
		}

		cur = next
	}

	return nil
}

func extractMessageAssociation(msg, rawMsg *waE2E.Message) *waE2E.MessageAssociation {
	if assoc := findMessageAssociation(msg); assoc != nil {
		return assoc
	}

	return findMessageAssociation(rawMsg)
}

func isMotionPhotoChild(assoc *waE2E.MessageAssociation, msg *waE2E.Message) bool {
	if assoc.GetAssociationType() == waE2E.MessageAssociation_MOTION_PHOTO {
		return true
	}

	return msg.GetVideoMessage().GetContextInfo().GetPairedMediaType() == waE2E.ContextInfo_MOTION_PHOTO_CHILD
}

func applyMotionPhotoFilenames(atts []Attachment) {
	for i := range atts {
		if atts[i].Filename != "" {
			continue
		}

		ct := strings.ToLower(strings.TrimSpace(atts[i].ContentType))
		if ct == "" || ct == "video/mp4" || strings.HasPrefix(ct, "video/mp4;") {
			atts[i].Filename = "motion-photo.mp4"
		} else if strings.HasPrefix(ct, "video/") {
			atts[i].Filename = "motion-photo"
		}
	}
}

func (c *Client) extractIncomingMessageContent(
	msgID string,
	msg, rawMsg *waE2E.Message,
) (string, []Attachment, *waE2E.ContextInfo, string) {
	if msg == nil {
		return "", nil, nil, ""
	}

	msg = unwrapMessageContainer(msg)
	assoc := extractMessageAssociation(msg, rawMsg)

	if child := msg.GetAssociatedChildMessage().GetMessage(); child != nil {
		child = unwrapMessageContainer(child)
		if !isMotionPhotoChild(assoc, child) {
			c.logger.Debugf("ignoring WhatsApp AssociatedChildMessage id=%s association=%s", msgID, assoc.GetAssociationType())

			return "", nil, nil, ""
		}

		text, attachments, ci := extractMessageContent(child)
		applyMotionPhotoFilenames(attachments)

		parentID := assoc.GetParentMessageKey().GetID()
		c.logger.Debugf("extracting WhatsApp motion photo child id=%s parent=%s", msgID, parentID)

		return text, attachments, ci, parentID
	}

	text, attachments, ci := extractMessageContent(msg)
	if isMotionPhotoChild(assoc, msg) {
		applyMotionPhotoFilenames(attachments)

		parentID := assoc.GetParentMessageKey().GetID()
		c.logger.Debugf("extracting WhatsApp motion photo child id=%s parent=%s", msgID, parentID)

		return text, attachments, ci, parentID
	}

	return text, attachments, ci, ""
}

func extractMessageContent(msg *waE2E.Message) (string, []Attachment, *waE2E.ContextInfo) {
	if msg == nil {
		return "", nil, nil
	}

	msg = unwrapMessageContainer(msg)

	if conv := msg.GetConversation(); conv != "" {
		return conv, nil, nil
	}

	if ext := msg.GetExtendedTextMessage(); ext != nil {
		return ext.GetText(), nil, ext.GetContextInfo()
	}

	return extractMediaContent(msg)
}

func extractMediaContent(msg *waE2E.Message) (string, []Attachment, *waE2E.ContextInfo) {
	if img := msg.GetImageMessage(); img != nil {
		att := Attachment{
			ContentType: img.GetMimetype(),
			Size:        img.GetFileLength(),
			Width:       img.GetWidth(),
			Height:      img.GetHeight(),
			ref:         newAttachmentRef(img, whatsmeow.MediaImage),
		}

		return img.GetCaption(), []Attachment{att}, img.GetContextInfo()
	}

	if vid := msg.GetVideoMessage(); vid != nil {
		att := Attachment{
			ContentType: vid.GetMimetype(),
			Size:        vid.GetFileLength(),
			Width:       vid.GetWidth(),
			Height:      vid.GetHeight(),
			ref:         newAttachmentRef(vid, whatsmeow.MediaVideo),
		}

		return vid.GetCaption(), []Attachment{att}, vid.GetContextInfo()
	}

	if doc := msg.GetDocumentMessage(); doc != nil {
		att := Attachment{
			Filename:    doc.GetFileName(),
			ContentType: doc.GetMimetype(),
			Size:        doc.GetFileLength(),
			ref:         newAttachmentRef(doc, whatsmeow.MediaDocument),
		}

		return doc.GetCaption(), []Attachment{att}, doc.GetContextInfo()
	}

	if aud := msg.GetAudioMessage(); aud != nil {
		att := Attachment{
			ContentType: aud.GetMimetype(),
			Size:        aud.GetFileLength(),
			ref:         newAttachmentRef(aud, whatsmeow.MediaAudio),
		}

		return "", []Attachment{att}, aud.GetContextInfo()
	}

	if stk := msg.GetStickerMessage(); stk != nil {
		att := Attachment{
			ContentType: stk.GetMimetype(),
			Size:        stk.GetFileLength(),
			Width:       stk.GetWidth(),
			Height:      stk.GetHeight(),
			ref:         newAttachmentRef(stk, whatsmeow.MediaImage),
		}

		return "", []Attachment{att}, stk.GetContextInfo()
	}

	return "", nil, nil
}

func (c *Client) handlePushNameEvent(evt *events.PushName) {
	if evt == nil || isIgnoredJID(evt.JID) {
		return
	}

	canon, lidStr := c.resolveCanonicalJID(c.eventCtx(), evt.JID, evt.JIDAlt)
	if canon.IsEmpty() {
		return
	}

	c.CacheUser(&User{
		JID:         canon.String(),
		LID:         lidStr,
		PhoneNumber: phoneFromJID(canon),
		PushName:    strings.TrimSpace(evt.NewPushName),
	})

	c.emit(&Message{
		Type:   EventContactUpdate,
		UserID: canon.String(),
	})
}

func (c *Client) handleContactEvent(evt *events.Contact) {
	if evt == nil || isIgnoredJID(evt.JID) || evt.Action == nil {
		return
	}

	canon, lidStr := c.resolveCanonicalJID(c.eventCtx(), evt.JID, types.EmptyJID)
	if canon.IsEmpty() {
		return
	}

	name := strings.TrimSpace(evt.Action.GetFullName())
	if name == "" {
		name = strings.TrimSpace(evt.Action.GetFirstName())
	}

	c.CacheUser(&User{
		JID:         canon.String(),
		LID:         lidStr,
		PhoneNumber: phoneFromJID(canon),
		ContactName: name,
	})

	if evt.FromFullSync {
		c.fullSyncContactsDirty.Store(true)
	} else {
		c.emit(&Message{
			Type:   EventContactUpdate,
			UserID: canon.String(),
		})
	}
}

func (c *Client) handleJoinedGroupEvent(evt *events.JoinedGroup) {
	if evt == nil || evt.IsParent {
		return
	}

	c.groupSyncMu.Lock()
	defer c.groupSyncMu.Unlock()

	ctx := c.eventCtx()

	g := c.groupInfoToModel(ctx, &evt.GroupInfo)
	if g == nil {
		return
	}

	c.Users.SetGroup(g)

	actorJID := c.resolveOptionalEventSender(ctx, evt.Sender, evt.SenderPN)

	c.emit(&Message{
		Type:    EventGroupUpdate,
		Group:   cloneGroup(g),
		ConvID:  g.ID,
		UserID:  actorJID,
		IsGroup: true,
	})
}

//nolint:funlen
func (c *Client) handleGroupInfoEvent(evt *events.GroupInfo) {
	if evt == nil || evt.JID.IsEmpty() {
		return
	}

	c.groupSyncMu.Lock()
	defer c.groupSyncMu.Unlock()

	ctx := c.eventCtx()
	groupID := evt.JID.ToNonAD().String()
	actorJID := c.resolveOptionalEventSender(ctx, evt.Sender, evt.SenderPN)

	if evt.Delete != nil {
		prev := c.Users.GetGroup(groupID)
		c.Users.DeleteGroup(groupID)

		title := ""
		if prev != nil {
			title = prev.Title
		}

		c.emit(&Message{
			Type:    EventGroupUpdate,
			Group:   &Group{ID: groupID, Title: title},
			ConvID:  groupID,
			UserID:  actorJID,
			IsGroup: true,
		})

		return
	}

	g := c.refreshGroupInfo(ctx, evt.JID)
	if g == nil {
		// If GetGroupInfo fails (e.g. after self-removal or transient IQ timeout),
		// apply the available event deltas to the cached snapshot.
		if prev := c.Users.GetGroup(groupID); prev != nil {
			g = c.applyGroupInfoDelta(ctx, prev, evt)
		}
	}

	if g == nil {
		return
	}

	if me := c.Me(); me != nil && (c.jidListContainsMe(ctx, evt.Leave, me) || !slices.Contains(g.Members, me.JID)) {
		isMe := func(id string) bool {
			return id == me.JID || (me.LID != "" && id == me.LID)
		}
		g.Members = slices.DeleteFunc(g.Members, isMe)
		g.Admins = slices.DeleteFunc(g.Admins, isMe)

		c.Users.DeleteGroup(groupID)
	} else {
		c.Users.SetGroup(g)
	}

	c.emit(&Message{
		Type:    EventGroupUpdate,
		Group:   cloneGroup(g),
		ConvID:  g.ID,
		UserID:  actorJID,
		IsGroup: true,
	})
}

func applyGroupInfoMetaDelta(g *Group, evt *events.GroupInfo) {
	if evt.Name != nil {
		g.Title = evt.Name.Name
	}

	if evt.Topic != nil {
		g.Description = evt.Topic.Topic
	}

	if evt.Locked != nil {
		g.IsLocked = evt.Locked.IsLocked
	}

	if evt.Announce != nil {
		g.IsAnnounce = evt.Announce.IsAnnounce
	}

	if evt.Ephemeral != nil {
		if evt.Ephemeral.IsEphemeral {
			g.DisappearingTimer = evt.Ephemeral.DisappearingTimer
		} else {
			g.DisappearingTimer = 0
		}
	}
}

func (c *Client) applyGroupInfoDelta(ctx context.Context, g *Group, evt *events.GroupInfo) *Group {
	applyGroupInfoMetaDelta(g, evt)

	for _, jid := range evt.Join {
		canon, _ := c.resolveCanonicalJID(ctx, jid, types.EmptyJID)
		if !canon.IsEmpty() && !slices.Contains(g.Members, canon.String()) {
			g.Members = append(g.Members, canon.String())
		}
	}

	for _, jid := range evt.Leave {
		canon, _ := c.resolveCanonicalJID(ctx, jid, types.EmptyJID)
		if !canon.IsEmpty() {
			s := canon.String()
			g.Members = slices.DeleteFunc(g.Members, func(m string) bool { return m == s })
			g.Admins = slices.DeleteFunc(g.Admins, func(a string) bool { return a == s })
		}
	}

	for _, jid := range evt.Promote {
		canon, _ := c.resolveCanonicalJID(ctx, jid, types.EmptyJID)
		if !canon.IsEmpty() && !slices.Contains(g.Admins, canon.String()) {
			g.Admins = append(g.Admins, canon.String())
		}
	}

	for _, jid := range evt.Demote {
		canon, _ := c.resolveCanonicalJID(ctx, jid, types.EmptyJID)
		if !canon.IsEmpty() {
			s := canon.String()
			g.Admins = slices.DeleteFunc(g.Admins, func(a string) bool { return a == s })
		}
	}

	return g
}

func (c *Client) resolveOptionalEventSender(ctx context.Context, sender, senderPN *types.JID) string {
	var s, alt types.JID
	if sender != nil {
		s = *sender
	}

	if senderPN != nil {
		alt = *senderPN
	}

	if s.IsEmpty() && alt.IsEmpty() {
		return ""
	}

	canon, _ := c.resolveCanonicalJID(ctx, s, alt)
	if canon.IsEmpty() {
		return ""
	}

	return canon.String()
}

func (c *Client) jidListContainsMe(ctx context.Context, list []types.JID, me *User) bool {
	if me == nil {
		return false
	}

	for _, jid := range list {
		canon, _ := c.resolveCanonicalJID(ctx, jid, types.EmptyJID)
		if canon.String() == me.JID || (me.LID != "" && jid.ToNonAD().String() == me.LID) {
			return true
		}
	}

	return false
}

func (c *Client) handleChatPresenceEvent(evt *events.ChatPresence) {
	if evt == nil || evt.State != types.ChatPresenceComposing || evt.IsFromMe {
		return
	}

	if isIgnoredJID(evt.Chat) || evt.IsIncomingBroadcast() {
		return
	}

	ctx := c.eventCtx()

	chatJID := c.resolveChatJID(ctx, evt.Chat, evt.SenderAlt, evt.IsGroup)
	if chatJID.IsEmpty() {
		return
	}

	senderJID, _ := c.resolveCanonicalJID(ctx, evt.Sender, evt.SenderAlt)
	if senderJID.IsEmpty() {
		return
	}

	c.emit(&Message{
		Type:    EventTyping,
		ConvID:  chatJID.String(),
		UserID:  senderJID.String(),
		IsGroup: evt.IsGroup,
	})
}

func (c *Client) handleHistorySyncEvent(evt *events.HistorySync) {
	if evt == nil || evt.Data == nil {
		return
	}

	updated := false

	for _, pn := range evt.Data.GetPushnames() {
		jid, err := types.ParseJID(pn.GetID())
		if err != nil || isIgnoredJID(jid) || jid.Server == types.GroupServer {
			continue
		}

		canon, lidStr := c.resolveCanonicalJID(c.eventCtx(), jid, types.EmptyJID)
		if canon.IsEmpty() {
			continue
		}

		pushName := strings.TrimSpace(pn.GetPushname())
		if pushName == "" {
			continue
		}

		c.CacheUser(&User{
			JID:         canon.String(),
			LID:         lidStr,
			PhoneNumber: phoneFromJID(canon),
			PushName:    pushName,
		})

		updated = true
	}

	if updated {
		c.emit(&Message{Type: EventContactUpdate})
	}
}

func (c *Client) eventCtx() context.Context {
	c.RLock()
	ctx := c.Ctx
	c.RUnlock()

	if ctx == nil {
		return context.Background()
	}

	return ctx
}
