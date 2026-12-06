package whatsapp

import (
	"fmt"
	"strings"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/whatsappclient"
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
	case whatsappclient.EventContactUpdate:
		w.rebuildNames()
	case whatsappclient.EventConnected:
		w.connected.Store(true)
	case whatsappclient.EventDisconnected:
		logger.Debugf("WhatsApp disconnected: %v", msg.Err)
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

func (w *WhatsApp) sendEvent(ev *bridge.Event) {
	select {
	case w.eventChan <- ev:
	case <-w.done:
	}
}

func (w *WhatsApp) handlePosted(msg *whatsappclient.Message) {
	post := msg.Post
	if post == nil {
		return
	}

	text := formatIncomingBody(post)
	if text == "" {
		return
	}

	sender := w.GetUser(w.ctx, post.SenderJID)
	if sender == nil {
		return
	}

	createAt := post.Timestamp

	if post.IsGroup {
		w.sendEvent(&bridge.Event{
			Type: "channel_message",
			Data: &bridge.ChannelMessageEvent{
				Text:        text,
				ChannelID:   post.ConvID,
				Sender:      sender,
				ChannelType: "G",
				MessageID:   post.ID,
				Event:       "posted",
				CreateAt:    createAt,
			},
		})

		return
	}

	receiver := w.GetMe()
	if sender.Me && !post.IsSelfNote {
		receiver = w.GetUser(w.ctx, post.ConvID)
	}

	w.sendEvent(&bridge.Event{
		Type: "direct_message",
		Data: &bridge.DirectMessageEvent{
			Text:      text,
			ChannelID: post.ConvID,
			Sender:    sender,
			Receiver:  receiver,
			MessageID: post.ID,
			Event:     "posted",
			CreateAt:  createAt,
		},
	})
}

func formatIncomingBody(post *whatsappclient.ChatMessage) string {
	var parts []string

	if t := strings.TrimSpace(post.Text); t != "" {
		parts = append(parts, post.Text)
	}

	for _, att := range post.Attachments {
		label := att.Filename
		if label == "" {
			label = att.ContentType
		}

		if label == "" {
			label = "attachment"
		}

		if att.Size > 0 {
			parts = append(parts, fmt.Sprintf("[attachment: %s (%d bytes)]", label, att.Size))
		} else {
			parts = append(parts, fmt.Sprintf("[attachment: %s]", label))
		}
	}

	return strings.Join(parts, "\n")
}
