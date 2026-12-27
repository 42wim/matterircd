//go:build signal

package signalclient

import (
	"context"
	"encoding/base64"
	"strings"

	"go.mau.fi/mautrix-signal/pkg/libsignalgo"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/events"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/protobuf/signalpb"

	"github.com/google/uuid"
)

func (c *Client) handleSignalEvent(evt events.SignalEvent) bool {
	switch e := evt.(type) {
	case *events.ChatEvent:
		c.handleChatEvent(e)
	case *events.ContactList:
		me := c.Me()
		updated := false

		for _, r := range e.Contacts {
			if u := recipientToUser(r, me); u != nil {
				c.CacheUser(u)

				updated = true
			}
		}

		if updated {
			c.emit(&Message{Type: EventContactUpdate})
		}
	case *events.ACIFound:
		if u := c.GetUser(e.PNI.UUID.String()); u != nil {
			u.ACI = e.ACI.UUID.String()
			u.PNI = e.PNI.UUID.String()
			c.CacheUser(u)
		}
	case *events.DecryptionError:
		c.emit(&Message{
			Type:   EventDecryptionError,
			UserID: e.Sender.String(),
			Err:    e.Err,
		})
	case *events.IdentityChange:
		c.emit(&Message{
			Type:   EventIdentityChange,
			UserID: e.ServiceID.UUID.String(),
		})
	case *events.ReadSelf:
		for _, m := range e.Messages {
			if m == nil {
				continue
			}

			c.emit(&Message{
				Type:   EventReadReceipt,
				UserID: m.GetSenderAci(),
				Post: &ChatMessage{
					Timestamp:       m.GetTimestamp(),
					TargetTimestamp: m.GetTimestamp(),
					SenderACI:       m.GetSenderAci(),
				},
			})
		}
	case *events.DeleteForMe:
		c.handleDeleteForMe(e)
	case *events.LoggedOut:
		c.handleSessionLoggedOut(e.Error)
	}

	return true
}

func (c *Client) handleDeleteForMe(e *events.DeleteForMe) {
	if e == nil || e.SyncMessage_DeleteForMe == nil {
		return
	}

	me := c.Me()
	ownACI := ""

	if me != nil {
		ownACI = me.ACI
	}

	for _, md := range e.GetMessageDeletes() {
		if md == nil {
			continue
		}

		convID, isGroup := c.resolveDeleteForMeConv(md.GetConversation())
		if convID == "" {
			continue
		}

		isSelfNote := !isGroup && ownACI != "" && convID == ownACI

		for _, m := range md.GetMessages() {
			if m == nil || m.GetSentTimestamp() == 0 {
				continue
			}

			post := &ChatMessage{
				Timestamp:       m.GetSentTimestamp(),
				TargetTimestamp: m.GetSentTimestamp(),
				ConvID:          convID,
				IsGroup:         isGroup,
				IsSelfNote:      isSelfNote,
				SenderACI:       c.resolveDeleteForMeAuthor(m, ownACI),
			}

			c.evictCachedMessage(convID, post.SenderACI, post.TargetTimestamp)
			c.emit(&Message{Type: EventPostDeleted, Post: post, ConvID: convID, IsGroup: isGroup})
		}
	}
}

func (c *Client) resolveDeleteForMeAuthor(m *signalpb.AddressableMessage, ownACI string) string {
	if a := m.GetAuthorServiceId(); a != "" {
		return c.normalizeServiceID(a)
	}

	if id, isPNI := parseServiceIDBinary(m.GetAuthorServiceIdBinary()); id != "" {
		if isPNI {
			return c.resolvePNIToConvID(id)
		}

		return id
	}

	if phone := m.GetAuthorE164(); phone != "" {
		if u := c.GetUser(phone); u != nil && u.ACI != "" {
			return u.ACI
		}
	}

	return ownACI
}

func (c *Client) resolveDeleteForMeConv(conv *signalpb.ConversationIdentifier) (string, bool) {
	if conv == nil {
		return "", false
	}

	if gid := conv.GetThreadGroupId(); len(gid) > 0 {
		return base64.StdEncoding.EncodeToString(gid), true
	}

	if sid := conv.GetThreadServiceId(); sid != "" {
		return c.normalizeServiceID(sid), false
	}

	if id, isPNI := parseServiceIDBinary(conv.GetThreadServiceIdBinary()); id != "" {
		if isPNI {
			return c.resolvePNIToConvID(id), false
		}

		return id, false
	}

	if phone := conv.GetThreadE164(); phone != "" {
		if u := c.GetUser(phone); u != nil && u.ACI != "" {
			return u.ACI, false
		}
	}

	return "", false
}

func (c *Client) handleChatEvent(e *events.ChatEvent) {
	if e == nil || e.Event == nil {
		return
	}

	senderACI := e.Info.Sender.String()
	convID := e.Info.ChatID
	isGroup := chatEventIsGroup(e)

	if !isGroup {
		convID = c.normalizeServiceID(convID)
	}

	if senderACI != "" && c.GetUser(senderACI) == nil {
		c.CacheUser(&User{ACI: senderACI})
	}

	if !isGroup && convID != "" && convID != senderACI && c.GetUser(convID) == nil {
		c.CacheUser(&User{ACI: convID})
	}

	me := c.Me()
	isSelfNote := !isGroup && me != nil && convID == me.ACI

	switch content := e.Event.(type) {
	case *signalpb.DataMessage:
		c.handleDataMessage(content, convID, senderACI, isGroup, isSelfNote)
	case *signalpb.EditMessage:
		if content.GetDataMessage() == nil {
			return
		}

		post := dataMessageToChatMessage(content.GetDataMessage(), convID, senderACI, isGroup, isSelfNote)
		post.TargetTimestamp = content.GetTargetSentTimestamp()

		c.updateCachedMessage(convID, senderACI, post.TargetTimestamp, post.Text, post.Mentions, post.TextStyles, post.Quote)

		c.emit(&Message{Type: EventPostEdited, Post: post, ConvID: convID, IsGroup: isGroup})
	case *signalpb.TypingMessage:
		if content.GetAction() == signalpb.TypingMessage_STARTED {
			c.emit(&Message{
				Type:    EventTyping,
				ConvID:  convID,
				UserID:  senderACI,
				IsGroup: isGroup,
			})
		}
	}
}

func (c *Client) handleDataMessage(dm *signalpb.DataMessage, convID, senderACI string, isGroup, isSelfNote bool) {
	if dm == nil {
		return
	}

	if del := dm.GetDelete(); del != nil {
		post := &ChatMessage{
			Timestamp:       dm.GetTimestamp(),
			TargetTimestamp: del.GetTargetSentTimestamp(),
			ConvID:          convID,
			IsGroup:         isGroup,
			IsSelfNote:      isSelfNote,
			SenderACI:       senderACI,
		}

		c.evictCachedMessage(convID, senderACI, post.TargetTimestamp)
		c.emit(&Message{Type: EventPostDeleted, Post: post, ConvID: convID, IsGroup: isGroup})

		return
	}

	if react := dm.GetReaction(); react != nil {
		evType := EventReactionAdded
		if react.GetRemove() {
			evType = EventReactionRemoved
		}

		targetAuthor := resolveACI(react.GetTargetAuthorAci(), react.GetTargetAuthorAciBinary())
		post := &ChatMessage{
			Timestamp:       dm.GetTimestamp(),
			TargetTimestamp: react.GetTargetSentTimestamp(),
			TargetAuthorACI: targetAuthor,
			ConvID:          convID,
			IsGroup:         isGroup,
			IsSelfNote:      isSelfNote,
			SenderACI:       senderACI,
			Emoji:           react.GetEmoji(),
		}
		c.emit(&Message{Type: evType, Post: post, ConvID: convID, IsGroup: isGroup})

		return
	}

	if gv2 := dm.GetGroupV2(); isGroup && gv2 != nil && len(gv2.GetGroupChange()) > 0 {
		c.handleGroupChange(convID, senderACI)
	}

	post := dataMessageToChatMessage(dm, convID, senderACI, isGroup, isSelfNote)
	if post.Text == "" && len(post.Attachments) == 0 {
		return
	}

	if !c.markPostedEmitted(convID, senderACI, post.Timestamp) {
		c.logger.Debugf("skipping duplicate Signal posted event (%s, %s, %d)", convID, senderACI, post.Timestamp)

		return
	}

	c.CacheMessage(post)
	c.emit(&Message{Type: EventPosted, Post: post, ConvID: convID, IsGroup: isGroup})
}

func (c *Client) markPostedEmitted(convID, senderACI string, ts uint64) bool {
	if c.emittedPostedCache == nil || convID == "" || ts == 0 {
		return true
	}

	seen, _ := c.emittedPostedCache.ContainsOrAdd(msgCacheKey(convID, senderACI, ts), struct{}{})

	return !seen
}

func (c *Client) handleGroupChange(convID, senderACI string) {
	c.RLock()
	ctx := c.Ctx
	c.RUnlock()

	if ctx == nil {
		ctx = context.Background()
	}

	updated, fetchErr := c.FetchGroup(ctx, convID)
	if fetchErr != nil {
		if isGroupForbiddenOrNotFound(fetchErr) {
			c.handleGroupRemoved(convID, senderACI)
		} else {
			c.logger.Debugf("FetchGroup(%s) on GroupChange failed: %v", convID, fetchErr)
		}

		return
	}

	if updated != nil {
		c.emit(&Message{
			Type:    EventGroupUpdate,
			Group:   updated,
			ConvID:  convID,
			IsGroup: true,
			UserID:  senderACI,
		})
	}
}

//nolint:funlen
func dataMessageToChatMessage(dm *signalpb.DataMessage, convID, senderACI string, isGroup, isSelfNote bool) *ChatMessage {
	post := &ChatMessage{
		Timestamp:        dm.GetTimestamp(),
		ConvID:           convID,
		IsGroup:          isGroup,
		IsSelfNote:       isSelfNote,
		SenderACI:        senderACI,
		Text:             dm.GetBody(),
		ExpiresInSeconds: dm.GetExpireTimer(),
	}

	for _, att := range dm.GetAttachments() {
		if att == nil {
			continue
		}

		post.Attachments = append(post.Attachments, Attachment{
			ID:          attachmentPointerID(att),
			Filename:    att.GetFileName(),
			ContentType: att.GetContentType(),
			Size:        att.GetSize(),
			Width:       att.GetWidth(),
			Height:      att.GetHeight(),
			ref:         newAttachmentRef(att),
		})
	}

	for _, br := range dm.GetBodyRanges() {
		if br == nil || br.GetLength() == 0 {
			continue
		}

		switch v := br.GetAssociatedValue().(type) {
		case *signalpb.BodyRange_MentionAci:
			post.Mentions = append(post.Mentions, Mention{
				AuthorACI: v.MentionAci,
				Start:     br.GetStart(),
				Length:    br.GetLength(),
			})
		case *signalpb.BodyRange_MentionAciBinary:
			if aci := resolveACI("", v.MentionAciBinary); aci != "" {
				post.Mentions = append(post.Mentions, Mention{
					AuthorACI: aci,
					Start:     br.GetStart(),
					Length:    br.GetLength(),
				})
			}
		case *signalpb.BodyRange_Style_:
			if style := bodyRangeStyleName(v.Style); style != "" {
				post.TextStyles = append(post.TextStyles, TextStyle{
					Style:  style,
					Start:  br.GetStart(),
					Length: br.GetLength(),
				})
			}
		}
	}

	if q := dm.GetQuote(); q != nil {
		post.Quote = &Quote{
			Timestamp: q.GetId(),
			AuthorACI: resolveACI(q.GetAuthorAci(), q.GetAuthorAciBinary()),
			Text:      q.GetText(),
		}
	}

	return post
}

func chatEventIsGroup(e *events.ChatEvent) bool {
	switch content := e.Event.(type) {
	case *signalpb.DataMessage:
		return content.GetGroupV2() != nil
	case *signalpb.EditMessage:
		dm := content.GetDataMessage()

		return dm != nil && dm.GetGroupV2() != nil
	case *signalpb.TypingMessage:
		return len(content.GetGroupId()) > 0
	default:
		return false
	}
}

func (c *Client) normalizeServiceID(sid string) string {
	if len(sid) > 4 && strings.EqualFold(sid[:4], "PNI:") {
		return c.resolvePNIToConvID(sid[4:])
	}

	return sid
}

func (c *Client) resolvePNIToConvID(pni string) string {
	if u := c.GetUser(pni); u != nil && u.ACI != "" {
		return u.ACI
	}

	return pni
}

func parseServiceIDBinary(b []byte) (string, bool) {
	switch len(b) {
	case libsignalgo.ServiceIDUUIDLength:
		parsed, err := uuid.FromBytes(b)
		if err == nil {
			return parsed.String(), false
		}
	case libsignalgo.ServiceIDFixedBytesLength:
		sidType := libsignalgo.ServiceIDType(b[0])
		if sidType != libsignalgo.ServiceIDTypeACI && sidType != libsignalgo.ServiceIDTypePNI {
			return "", false
		}

		parsed, err := uuid.FromBytes(b[1:])
		if err == nil {
			return parsed.String(), sidType == libsignalgo.ServiceIDTypePNI
		}
	}

	return "", false
}

func resolveACI(aciStr string, aciBin []byte) string {
	if aciStr != "" {
		return aciStr
	}

	if id, _ := parseServiceIDBinary(aciBin); id != "" {
		return id
	}

	return ""
}

func bodyRangeStyleName(s signalpb.BodyRange_Style) string {
	switch s {
	case signalpb.BodyRange_BOLD:
		return "BOLD"
	case signalpb.BodyRange_ITALIC:
		return "ITALIC"
	case signalpb.BodyRange_SPOILER:
		return "SPOILER"
	case signalpb.BodyRange_STRIKETHROUGH:
		return "STRIKETHROUGH"
	case signalpb.BodyRange_MONOSPACE:
		return "MONOSPACE"
	default:
		return ""
	}
}
