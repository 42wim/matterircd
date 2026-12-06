//go:build signal

package signalclient

import (
	"context"
	"encoding/base64"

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
		for _, r := range e.Contacts {
			if u := recipientToUser(r, me); u != nil {
				c.CacheUser(u)
				c.emit(&Message{Type: EventContactUpdate, User: u})
			}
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
		c.connected.Store(false)
		c.emit(&Message{Type: EventLoggedOut, Err: e.Error})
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

			c.emit(&Message{Type: EventPostDeleted, Post: post, ConvID: convID, IsGroup: isGroup})
		}
	}
}

func (c *Client) resolveDeleteForMeAuthor(m *signalpb.AddressableMessage, ownACI string) string {
	if a := m.GetAuthorServiceId(); a != "" {
		return a
	}

	if b := m.GetAuthorServiceIdBinary(); len(b) == 16 {
		u, err := uuid.FromBytes(b)
		if err == nil {
			return u.String()
		}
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
		return sid, false
	}

	if b := conv.GetThreadServiceIdBinary(); len(b) == 16 {
		u, err := uuid.FromBytes(b)
		if err == nil {
			return u.String(), false
		}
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
	isGroup := false

	_, parseErr := uuid.Parse(convID)
	if parseErr != nil && convID != "" {
		isGroup = true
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

		if cached := c.GetCachedMessage(convID, senderACI, post.TargetTimestamp); cached != nil {
			cached.Text = post.Text
			cached.Mentions = post.Mentions
			cached.TextStyles = post.TextStyles
			c.CacheMessage(cached)
		}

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

//nolint:funlen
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
		ctx := c.Ctx
		if ctx == nil {
			ctx = context.Background()
		}

		updated, fetchErr := c.FetchGroup(ctx, convID)
		if fetchErr != nil {
			c.logger.Debugf("FetchGroup(%s) on GroupChange failed: %v", convID, fetchErr)
		} else if updated != nil {
			c.emit(&Message{
				Type:    EventGroupUpdate,
				Group:   updated,
				ConvID:  convID,
				IsGroup: true,
				UserID:  senderACI,
			})
		}
	}

	post := dataMessageToChatMessage(dm, convID, senderACI, isGroup, isSelfNote)
	if post.Text == "" && len(post.Attachments) == 0 {
		return
	}

	c.CacheMessage(post)
	c.emit(&Message{Type: EventPosted, Post: post, ConvID: convID, IsGroup: isGroup})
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
			Filename:    att.GetFileName(),
			ContentType: att.GetContentType(),
			Size:        att.GetSize(),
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

func resolveACI(aciStr string, aciBin []byte) string {
	if aciStr != "" {
		return aciStr
	}

	if len(aciBin) == 16 {
		parsed, err := uuid.FromBytes(aciBin)
		if err == nil {
			return parsed.String()
		}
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
