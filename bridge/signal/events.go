//go:build signal

package signal

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/signalclient"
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
	case signalclient.EventContactUpdate, signalclient.EventGroupUpdate:
		s.rebuildNames()
	case signalclient.EventConnected:
		s.connected.Store(true)
	case signalclient.EventDisconnected:
		logger.Debugf("Signal disconnected: %v", msg.Err)
	case signalclient.EventLoggedOut:
		s.connected.Store(false)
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

func (s *Signal) sendEvent(ev *bridge.Event) {
	select {
	case s.eventChan <- ev:
	case <-s.done:
	}
}

func (s *Signal) handlePosted(msg *signalclient.Message) {
	post := msg.Post
	if post == nil {
		return
	}

	if me := s.sc.Me(); me != nil && post.SenderACI == me.ACI && s.sc.IsOwnMessageEcho(post.ConvID, post.Timestamp) {
		return
	}

	s.emitChatPost(post, "posted")
}

func (s *Signal) handlePostEdited(msg *signalclient.Message) {
	post := msg.Post
	if post == nil {
		return
	}

	s.emitChatPost(post, "post_edited")
}

func (s *Signal) handlePostDeleted(msg *signalclient.Message) {
	post := msg.Post
	if post == nil {
		return
	}

	post.Text = "(message deleted)"
	s.emitChatPost(post, "post_deleted")
}

func (s *Signal) emitChatPost(post *signalclient.ChatMessage, eventType string) {
	sender := s.GetUser(s.ctx, post.SenderACI)
	if sender == nil {
		return
	}

	text := post.Text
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

	msgID := strconv.FormatUint(post.Timestamp, 10)
	createAt := int64(post.Timestamp) //nolint:gosec // Unix millisecond timestamps fit in int64.

	if post.IsGroup {
		s.sendEvent(&bridge.Event{
			Type: "channel_message",
			Data: &bridge.ChannelMessageEvent{
				Text:        text,
				ChannelID:   post.ConvID,
				Sender:      sender,
				ChannelType: "G",
				MessageID:   msgID,
				Event:       eventType,
				CreateAt:    createAt,
			},
		})

		return
	}

	receiver := s.GetMe()
	if sender.Me && !post.IsSelfNote {
		receiver = s.GetUser(s.ctx, post.ConvID)
	}

	s.sendEvent(&bridge.Event{
		Type: "direct_message",
		Data: &bridge.DirectMessageEvent{
			Text:      text,
			ChannelID: post.ConvID,
			Sender:    sender,
			Receiver:  receiver,
			MessageID: msgID,
			Event:     eventType,
			CreateAt:  createAt,
		},
	})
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
