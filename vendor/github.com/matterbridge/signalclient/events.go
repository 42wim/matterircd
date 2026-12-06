//go:build signal

package signalclient

import (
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
	case *events.LoggedOut:
		c.connected.Store(false)
		c.emit(&Message{Type: EventLoggedOut, Err: e.Error})
	}

	return true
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
		c.emit(&Message{Type: EventPostEdited, Post: post, ConvID: convID, IsGroup: isGroup})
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
		c.emit(&Message{Type: EventPostDeleted, Post: post, ConvID: convID, IsGroup: isGroup})

		return
	}

	if react := dm.GetReaction(); react != nil {
		evType := EventReactionAdded
		if react.GetRemove() {
			evType = EventReactionRemoved
		}

		post := &ChatMessage{
			Timestamp:       dm.GetTimestamp(),
			TargetTimestamp: react.GetTargetSentTimestamp(),
			TargetAuthorACI: react.GetTargetAuthorAci(),
			ConvID:          convID,
			IsGroup:         isGroup,
			IsSelfNote:      isSelfNote,
			SenderACI:       senderACI,
			Emoji:           react.GetEmoji(),
		}
		c.emit(&Message{Type: evType, Post: post, ConvID: convID, IsGroup: isGroup})

		return
	}

	post := dataMessageToChatMessage(dm, convID, senderACI, isGroup, isSelfNote)
	if post.Text == "" && len(post.Attachments) == 0 {
		return
	}

	c.emit(&Message{Type: EventPosted, Post: post, ConvID: convID, IsGroup: isGroup})
}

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

	if q := dm.GetQuote(); q != nil {
		post.Quote = &Quote{
			Timestamp: q.GetId(),
			AuthorACI: q.GetAuthorAci(),
			Text:      q.GetText(),
		}
	}

	return post
}
