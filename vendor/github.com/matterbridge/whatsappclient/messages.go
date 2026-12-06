package whatsappclient

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

// SendDirectMessage sends a plain-text WhatsApp direct message to recipientJID.
func (c *Client) SendDirectMessage(ctx context.Context, recipientJID, text string) (*ChatMessage, error) {
	return c.sendTextMessage(ctx, recipientJID, text, false)
}

// SendGroupMessage sends a plain-text WhatsApp message to groupJID.
func (c *Client) SendGroupMessage(ctx context.Context, groupJID, text string) (*ChatMessage, error) {
	return c.sendTextMessage(ctx, groupJID, text, true)
}

func (c *Client) sendTextMessage(ctx context.Context, targetID, text string, isGroup bool) (*ChatMessage, error) {
	c.RLock()
	wa := c.wa
	me := c.User
	c.RUnlock()

	if wa == nil {
		return nil, errors.New("whatsappclient: not logged in")
	}

	targetJID, err := c.resolveSendTarget(ctx, targetID, isGroup)
	if err != nil {
		return nil, err
	}

	msgID := wa.GenerateMessageID()
	sentKey := targetJID.String() + ":" + msgID
	c.sentCache.Add(sentKey, struct{}{})

	payload := &waE2E.Message{
		Conversation: new(text),
	}

	var resp whatsmeow.SendResponse

	op := "SendDirectMessage"
	if isGroup {
		op = "SendGroupMessage"
	}

	err = c.retryAPICall(ctx, op, func() error {
		var sendErr error

		resp, sendErr = wa.SendMessage(ctx, targetJID, payload, whatsmeow.SendRequestExtra{ID: msgID})

		return sendErr
	})
	if err != nil {
		c.sentCache.Remove(sentKey)

		return nil, fmt.Errorf("whatsappclient: %s: %w", op, err)
	}

	senderJID := ""
	if me != nil {
		senderJID = me.JID
	}

	post := &ChatMessage{
		ID:         resp.ID,
		Timestamp:  resp.Timestamp.UnixMilli(),
		ConvID:     targetJID.String(),
		IsGroup:    isGroup,
		IsSelfNote: !isGroup && me != nil && targetJID.String() == me.JID,
		SenderJID:  senderJID,
		Text:       text,
	}

	c.msgCache.Add(targetJID.String()+":"+resp.ID, post)

	return post, nil
}

func (c *Client) resolveSendTarget(ctx context.Context, targetID string, isGroup bool) (types.JID, error) {
	targetJID, err := parseTargetJID(targetID, isGroup)
	if err != nil {
		return types.EmptyJID, err
	}

	if !isGroup {
		targetJID, _ = c.resolveCanonicalJID(ctx, targetJID, types.EmptyJID)
	}

	return targetJID, nil
}

func parseTargetJID(target string, isGroup bool) (types.JID, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return types.EmptyJID, errors.New("whatsappclient: empty target JID")
	}

	if strings.Contains(target, "@") {
		jid, err := types.ParseJID(target)
		if err != nil {
			return types.EmptyJID, fmt.Errorf("whatsappclient: invalid target JID %q: %w", target, err)
		}

		jid = jid.ToNonAD()
		if isGroup && jid.Server != types.GroupServer {
			return types.EmptyJID, fmt.Errorf("whatsappclient: group target %q is not a group JID", target)
		}

		if !isGroup && (jid.Server == types.GroupServer || isIgnoredJID(jid)) {
			return types.EmptyJID, fmt.Errorf("whatsappclient: direct message target %q is not a user JID", target)
		}

		return jid, nil
	}

	if isGroup {
		return types.NewJID(target, types.GroupServer), nil
	}

	digits := normalizeDigits(target)
	if digits == "" {
		return types.EmptyJID, fmt.Errorf("whatsappclient: invalid recipient %q", target)
	}

	return types.NewJID(digits, types.DefaultUserServer), nil
}
