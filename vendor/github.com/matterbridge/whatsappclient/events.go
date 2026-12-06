package whatsappclient

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func (c *Client) handleWhatsAppEvent(rawEvt any) {
	switch evt := rawEvt.(type) {
	case *events.Connected:
		c.connected.Store(true)
		c.signalConnectReady(nil)
		c.emit(&Message{Type: EventConnected})

		if cb := c.OnConnect; cb != nil {
			go cb()
		}
	case *events.Disconnected:
		c.notifyDisconnect(EventDisconnected, nil, false)
	case *events.StreamReplaced:
		c.notifyDisconnect(EventDisconnected, errors.New("whatsappclient: stream replaced by another connection"), true)
	case *events.LoggedOut:
		c.notifyDisconnect(EventLoggedOut, ErrAuthExpired, true)
	case *events.ClientOutdated:
		c.notifyDisconnect(EventClientOutdated, ErrClientOutdated, true)
	case *events.TemporaryBan:
		c.notifyDisconnect(EventDisconnected, fmt.Errorf("whatsappclient: temporarily banned (%s)", evt.String()), true)
	case *events.ConnectFailure:
		c.notifyDisconnect(EventDisconnected, fmt.Errorf("whatsappclient: connect failure (%s)", evt.Reason.String()), true)
	case *events.Message:
		c.handleMessageEvent(evt)
	case *events.PushName:
		c.handlePushNameEvent(evt)
	case *events.Contact:
		c.handleContactEvent(evt)
	case *events.HistorySync:
		c.handleHistorySyncEvent(evt)
	}
}

func (c *Client) notifyDisconnect(evType EventType, err error, signalReady bool) {
	c.connected.Store(false)

	if signalReady {
		c.signalConnectReady(err)
	}

	c.emit(&Message{Type: evType, Err: err})

	if cb := c.OnDisconnect; cb != nil {
		go cb(err)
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
	if evt.Info.IsFromMe && c.sentCache.Contains(sentKey) {
		return
	}

	me := c.Me()
	isSelfNote := !evt.Info.IsGroup && me != nil && chatJID.String() == me.JID

	c.cacheMessageSender(senderJID, senderLID, evt.Info.PushName, me)

	text, attachments, expiresSec := extractMessageContent(evt.Message)
	if text == "" && len(attachments) == 0 {
		return
	}

	post := &ChatMessage{
		ID:               evt.Info.ID,
		Timestamp:        evt.Info.Timestamp.UnixMilli(),
		ConvID:           chatJID.String(),
		IsGroup:          evt.Info.IsGroup,
		IsSelfNote:       isSelfNote,
		SenderJID:        senderJID.String(),
		Text:             text,
		Attachments:      attachments,
		ExpiresInSeconds: expiresSec,
	}

	c.msgCache.Add(sentKey, post)

	c.emit(&Message{
		Type:    EventPosted,
		Post:    post,
		ConvID:  post.ConvID,
		UserID:  post.SenderJID,
		IsGroup: post.IsGroup,
	})
}

func (c *Client) resolveChatJID(ctx context.Context, chat, alt types.JID, isGroup bool) types.JID {
	if isGroup {
		return chat.ToNonAD()
	}

	canon, _ := c.resolveCanonicalJID(ctx, chat, alt)

	return canon
}

func (c *Client) cacheMessageSender(senderJID types.JID, senderLID, rawPushName string, me *User) {
	pushName := strings.TrimSpace(rawPushName)
	if pushName == "" && c.Users.Get(senderJID.String()) != nil {
		return
	}

	c.CacheUser(&User{
		JID:         senderJID.String(),
		LID:         senderLID,
		PhoneNumber: phoneFromJID(senderJID),
		PushName:    pushName,
		Me:          me != nil && senderJID.String() == me.JID,
	})
}

func unwrapMessageContainer(msg *waE2E.Message) *waE2E.Message {
	if ephem := msg.GetEphemeralMessage().GetMessage(); ephem != nil {
		return ephem
	}

	if vo := msg.GetViewOnceMessage().GetMessage(); vo != nil {
		return vo
	}

	if vo2 := msg.GetViewOnceMessageV2().GetMessage(); vo2 != nil {
		return vo2
	}

	return msg
}

func extractMessageContent(msg *waE2E.Message) (string, []Attachment, uint32) {
	if msg == nil {
		return "", nil, 0
	}

	msg = unwrapMessageContainer(msg)

	if conv := msg.GetConversation(); conv != "" {
		return conv, nil, 0
	}

	if ext := msg.GetExtendedTextMessage(); ext != nil {
		return ext.GetText(), nil, ext.GetContextInfo().GetExpiration()
	}

	return extractMediaContent(msg)
}

func extractMediaContent(msg *waE2E.Message) (string, []Attachment, uint32) {
	if img := msg.GetImageMessage(); img != nil {
		att := Attachment{ContentType: img.GetMimetype(), Size: img.GetFileLength()}

		return img.GetCaption(), []Attachment{att}, img.GetContextInfo().GetExpiration()
	}

	if vid := msg.GetVideoMessage(); vid != nil {
		att := Attachment{ContentType: vid.GetMimetype(), Size: vid.GetFileLength()}

		return vid.GetCaption(), []Attachment{att}, vid.GetContextInfo().GetExpiration()
	}

	if doc := msg.GetDocumentMessage(); doc != nil {
		att := Attachment{Filename: doc.GetFileName(), ContentType: doc.GetMimetype(), Size: doc.GetFileLength()}

		return doc.GetCaption(), []Attachment{att}, doc.GetContextInfo().GetExpiration()
	}

	if aud := msg.GetAudioMessage(); aud != nil {
		att := Attachment{ContentType: aud.GetMimetype(), Size: aud.GetFileLength()}

		return "", []Attachment{att}, aud.GetContextInfo().GetExpiration()
	}

	if stk := msg.GetStickerMessage(); stk != nil {
		att := Attachment{ContentType: stk.GetMimetype(), Size: stk.GetFileLength()}

		return "", []Attachment{att}, 0
	}

	return "", nil, 0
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

	if !evt.FromFullSync {
		c.emit(&Message{
			Type:   EventContactUpdate,
			UserID: canon.String(),
		})
	}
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
