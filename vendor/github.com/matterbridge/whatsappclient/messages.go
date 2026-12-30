package whatsappclient

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

type cachedChatMessage struct {
	post      *ChatMessage
	expiresAt time.Time
}

func (e cachedChatMessage) isExpired(now time.Time) bool {
	return !e.expiresAt.IsZero() && !now.Before(e.expiresAt)
}

func safeUnixMilli(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}

	if ms := t.UnixMilli(); ms > 0 {
		return ms
	}

	return 0
}

func messageExpiry(tsMillis int64, expiresInSeconds uint32) time.Time {
	if expiresInSeconds == 0 {
		return time.Time{}
	}

	now := time.Now()
	base := now

	if tsMillis > 0 {
		msgTime := time.UnixMilli(tsMillis)
		if msgTime.Before(now) {
			base = msgTime
		}
	}

	return base.Add(time.Duration(expiresInSeconds) * time.Second)
}

func minExpiry(a, b time.Time) time.Time {
	switch {
	case a.IsZero():
		return b
	case b.IsZero():
		return a
	case b.Before(a):
		return b
	default:
		return a
	}
}

func cloneChatMessage(msg *ChatMessage) *ChatMessage {
	if msg == nil {
		return nil
	}

	cp := *msg
	cp.Attachments = slices.Clone(msg.Attachments)
	cp.Mentions = slices.Clone(msg.Mentions)

	if msg.Quote != nil {
		q := *msg.Quote
		cp.Quote = &q
	}

	return &cp
}

func (c *Client) cacheMessage(key string, post *ChatMessage) {
	if c.msgCache == nil || key == "" || post == nil {
		return
	}

	expiresAt := messageExpiry(post.Timestamp, post.ExpiresInSeconds)
	if !expiresAt.IsZero() && !time.Now().Before(expiresAt) {
		return
	}

	c.msgCache.Add(key, cachedChatMessage{
		post:      cloneChatMessage(post),
		expiresAt: expiresAt,
	})
}

func hasDownloadableAttachment(atts []Attachment) bool {
	return slices.ContainsFunc(atts, func(a Attachment) bool {
		return a.Downloadable()
	})
}

func remainingExpirySeconds(expiresAt, now time.Time) uint32 {
	if expiresAt.IsZero() {
		return 0
	}

	rem := expiresAt.Sub(now)
	if rem <= 0 {
		return 0
	}

	secs := math.Ceil(rem.Seconds())
	if secs >= math.MaxUint32 {
		return math.MaxUint32
	}

	return uint32(secs)
}

func expirySecondsRelativeTo(expiresAt time.Time, timestampMs int64, now time.Time) uint32 {
	if expiresAt.IsZero() {
		return 0
	}

	base := now

	if timestampMs > 0 {
		msgTime := time.UnixMilli(timestampMs)
		if msgTime.Before(now) {
			base = msgTime
		}
	}

	return max(remainingExpirySeconds(expiresAt, base), 1)
}

func mergeEditedChatMessage(existing, editPost *ChatMessage, targetID string, expiresAt, now time.Time) *ChatMessage {
	cp := cloneChatMessage(existing)
	cp.ID = targetID
	cp.TargetID = ""
	cp.Text = editPost.Text
	cp.Mentions = slices.Clone(editPost.Mentions)

	if len(editPost.Attachments) > 0 && (len(cp.Attachments) == 0 || hasDownloadableAttachment(editPost.Attachments)) {
		cp.Attachments = slices.Clone(editPost.Attachments)
	}

	if editPost.Quote != nil {
		q := *editPost.Quote
		cp.Quote = &q
	}

	// Keep ExpiresInSeconds consistent with cp.Timestamp + expiresAt so
	// downstream caches recomputing expiry from (Timestamp, ExpiresInSeconds)
	// neither expire prematurely when an edit adds a timer nor over-extend
	// when an edit tightens a disappearing timer.
	if !expiresAt.IsZero() {
		cp.ExpiresInSeconds = expirySecondsRelativeTo(expiresAt, cp.Timestamp, now)
	}

	return cp
}

func (c *Client) updateCachedMessageOnEdit(key, targetID string, editPost *ChatMessage) (time.Time, bool) {
	if c.msgCache == nil || key == "" || editPost == nil {
		return time.Time{}, false
	}

	now := time.Now()
	editExpiry := messageExpiry(editPost.Timestamp, editPost.ExpiresInSeconds)

	existing, ok := c.msgCache.Get(key)
	if !ok || existing.post == nil {
		cached := cloneChatMessage(editPost)
		cached.ID = targetID
		cached.TargetID = ""
		c.cacheMessage(key, cached)

		if !editExpiry.IsZero() && !now.Before(editExpiry) {
			return time.Time{}, false
		}

		return editExpiry, false
	}

	if existing.isExpired(now) {
		c.msgCache.Remove(key)

		return time.Time{}, false
	}

	expiresAt := minExpiry(existing.expiresAt, editExpiry)
	if !expiresAt.IsZero() && !now.Before(expiresAt) {
		c.msgCache.Remove(key)

		return time.Time{}, false
	}

	dropStubAttachments := len(editPost.Attachments) > 0 &&
		!hasDownloadableAttachment(editPost.Attachments) &&
		hasDownloadableAttachment(existing.post.Attachments)

	c.msgCache.Add(key, cachedChatMessage{
		post:      mergeEditedChatMessage(existing.post, editPost, targetID, expiresAt, now),
		expiresAt: expiresAt,
	})

	return expiresAt, dropStubAttachments
}

func (c *Client) recordEditedMessage(key, targetID string, post *ChatMessage) {
	expiresAt, dropStubAttachments := c.updateCachedMessageOnEdit(key, targetID, post)
	if dropStubAttachments {
		post.Attachments = nil
	}

	if !expiresAt.IsZero() {
		rem := expirySecondsRelativeTo(expiresAt, post.Timestamp, time.Now())
		if post.ExpiresInSeconds == 0 || rem < post.ExpiresInSeconds {
			post.ExpiresInSeconds = rem
		}
	}
}

// SendDirectMessage sends a plain-text WhatsApp direct message to recipientJID.
func (c *Client) SendDirectMessage(ctx context.Context, recipientJID, text string) (*ChatMessage, error) {
	return c.SendDirectMessageWithOptions(ctx, recipientJID, text, SendOptions{})
}

// SendDirectMessageWithOptions sends a WhatsApp direct message with optional quote/mentions.
func (c *Client) SendDirectMessageWithOptions(ctx context.Context, recipientJID, text string, opts SendOptions) (*ChatMessage, error) {
	return c.sendTextMessage(ctx, recipientJID, text, false, opts)
}

// SendGroupMessage sends a plain-text WhatsApp message to groupJID.
func (c *Client) SendGroupMessage(ctx context.Context, groupJID, text string) (*ChatMessage, error) {
	return c.SendGroupMessageWithOptions(ctx, groupJID, text, SendOptions{})
}

// SendGroupMessageWithOptions sends a WhatsApp group message with optional quote/mentions.
func (c *Client) SendGroupMessageWithOptions(ctx context.Context, groupJID, text string, opts SendOptions) (*ChatMessage, error) {
	return c.sendTextMessage(ctx, groupJID, text, true, opts)
}

//nolint:funlen
func (c *Client) sendTextMessage(ctx context.Context, targetID, text string, isGroup bool, opts SendOptions) (*ChatMessage, error) {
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

	expiration := c.resolveOutboundExpiration(targetJID.String(), isGroup, opts)
	payload := buildOutboundTextPayload(text, isGroup, opts, expiration)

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
		ID:               resp.ID,
		Timestamp:        safeUnixMilli(resp.Timestamp),
		ConvID:           targetJID.String(),
		IsGroup:          isGroup,
		IsSelfNote:       !isGroup && me != nil && targetJID.String() == me.JID,
		SenderJID:        senderJID,
		Text:             text,
		Mentions:         opts.Mentions,
		Quote:            opts.Quote,
		ExpiresInSeconds: expiration,
	}

	cacheKey := targetJID.String() + ":" + resp.ID
	c.cacheMessage(cacheKey, post)

	if senderJID != "" {
		c.authorCache.Add(cacheKey, senderJID)
	}

	return post, nil
}

// EditMessage edits a previously sent message in convID.
func (c *Client) EditMessage(ctx context.Context, convID string, isGroup bool, targetMsgID, newText string, opts SendOptions) (*ChatMessage, error) {
	c.RLock()
	wa := c.wa
	me := c.User
	c.RUnlock()

	if wa == nil {
		return nil, errors.New("whatsappclient: not logged in")
	}

	if strings.TrimSpace(targetMsgID) == "" {
		return nil, errors.New("whatsappclient: target message ID is required for edit")
	}

	targetJID, err := c.resolveSendTarget(ctx, convID, isGroup)
	if err != nil {
		return nil, err
	}

	expiration := c.resolveEditExpiration(targetJID.String(), isGroup, targetMsgID, opts)
	newPayload := buildOutboundTextPayload(newText, isGroup, opts, expiration)
	editMsg := wa.BuildEdit(targetJID, targetMsgID, newPayload)
	reqID := wa.GenerateMessageID()

	var resp whatsmeow.SendResponse

	err = c.retryAPICall(ctx, "EditMessage", func() error {
		var sendErr error

		resp, sendErr = wa.SendMessage(ctx, targetJID, editMsg, whatsmeow.SendRequestExtra{ID: reqID})

		return sendErr
	})
	if err != nil {
		return nil, fmt.Errorf("whatsappclient: EditMessage: %w", err)
	}

	senderJID := ""
	if me != nil {
		senderJID = me.JID
	}

	post := &ChatMessage{
		ID:               resp.ID,
		TargetID:         targetMsgID,
		Timestamp:        safeUnixMilli(resp.Timestamp),
		ConvID:           targetJID.String(),
		IsGroup:          isGroup,
		IsSelfNote:       !isGroup && me != nil && targetJID.String() == me.JID,
		SenderJID:        senderJID,
		Text:             newText,
		Mentions:         opts.Mentions,
		Quote:            opts.Quote,
		ExpiresInSeconds: expiration,
	}

	c.recordEditedMessage(targetJID.String()+":"+targetMsgID, targetMsgID, post)

	return post, nil
}

// DeleteMessage revokes a previously sent message in convID.
// Pass targetSenderJID empty (or own JID) to revoke an own message, or the
// author's JID to revoke another user's message as a group admin.
func (c *Client) DeleteMessage(ctx context.Context, convID string, isGroup bool, targetSenderJID, targetMsgID string) error {
	c.RLock()
	wa := c.wa
	c.RUnlock()

	if wa == nil {
		return errors.New("whatsappclient: not logged in")
	}

	if strings.TrimSpace(targetMsgID) == "" {
		return errors.New("whatsappclient: target message ID is required for delete")
	}

	targetJID, err := c.resolveSendTarget(ctx, convID, isGroup)
	if err != nil {
		return err
	}

	senderJID, err := parseOptionalSenderJID(targetSenderJID)
	if err != nil {
		return err
	}

	revokeMsg := wa.BuildRevoke(targetJID, senderJID, targetMsgID)
	reqID := wa.GenerateMessageID()

	err = c.retryAPICall(ctx, "DeleteMessage", func() error {
		_, sendErr := wa.SendMessage(ctx, targetJID, revokeMsg, whatsmeow.SendRequestExtra{ID: reqID})

		return sendErr
	})
	if err != nil {
		return fmt.Errorf("whatsappclient: DeleteMessage: %w", err)
	}

	cacheKey := targetJID.String() + ":" + targetMsgID
	c.msgCache.Remove(cacheKey)
	c.authorCache.Remove(cacheKey)

	return nil
}

// SendReaction sends (or removes when emoji is "") a reaction to targetMsgID in convID.
func (c *Client) SendReaction(ctx context.Context, convID string, isGroup bool, targetSenderJID, targetMsgID, emoji string) error {
	c.RLock()
	wa := c.wa
	c.RUnlock()

	if wa == nil {
		return errors.New("whatsappclient: not logged in")
	}

	if strings.TrimSpace(targetMsgID) == "" {
		return errors.New("whatsappclient: target message ID is required for reaction")
	}

	targetJID, err := c.resolveSendTarget(ctx, convID, isGroup)
	if err != nil {
		return err
	}

	senderJID, err := parseOptionalSenderJID(targetSenderJID)
	if err != nil {
		return err
	}

	reactMsg := wa.BuildReaction(targetJID, senderJID, targetMsgID, emoji)
	reqID := wa.GenerateMessageID()

	err = c.retryAPICall(ctx, "SendReaction", func() error {
		_, sendErr := wa.SendMessage(ctx, targetJID, reactMsg, whatsmeow.SendRequestExtra{ID: reqID})

		return sendErr
	})
	if err != nil {
		return fmt.Errorf("whatsappclient: SendReaction: %w", err)
	}

	return nil
}

// SendPresence announces available or unavailable presence to WhatsApp.
// WhatsApp requires PresenceAvailable to deliver inbound ChatPresence (typing) updates.
func (c *Client) SendPresence(ctx context.Context, available bool) error {
	c.RLock()
	wa := c.wa
	c.RUnlock()

	if wa == nil {
		return errors.New("whatsappclient: not logged in")
	}

	return c.sendPresenceOn(ctx, wa, available)
}

func (c *Client) sendPresenceOn(ctx context.Context, wa *whatsmeow.Client, available bool) error {
	state := types.PresenceUnavailable
	if available {
		state = types.PresenceAvailable
	}

	start := time.Now()
	err := wa.SendPresence(ctx, state)
	c.logAPICall("SendPresence", 0, start, err)

	if err != nil {
		return fmt.Errorf("whatsappclient: SendPresence: %w", err)
	}

	return nil
}

// SendTyping sends a typing (composing/paused) chat presence update to convID.
func (c *Client) SendTyping(ctx context.Context, convID string, isGroup, composing bool) error {
	c.RLock()
	wa := c.wa
	c.RUnlock()

	if wa == nil {
		return errors.New("whatsappclient: not logged in")
	}

	targetJID, err := c.resolveSendTarget(ctx, convID, isGroup)
	if err != nil {
		return err
	}

	state := types.ChatPresencePaused
	if composing {
		state = types.ChatPresenceComposing
	}

	start := time.Now()
	err = wa.SendChatPresence(ctx, targetJID, state, types.ChatPresenceMediaText)
	c.logAPICall("SendChatPresence", 0, start, err)

	if err != nil {
		return fmt.Errorf("whatsappclient: SendChatPresence: %w", err)
	}

	return nil
}

// GetCachedMessage returns a copy of a recently seen or sent message from msgCache, or nil.
func (c *Client) GetCachedMessage(convID, msgID string) *ChatMessage {
	if c.msgCache == nil || convID == "" || msgID == "" {
		return nil
	}

	key := convID + ":" + msgID

	entry, ok := c.msgCache.Get(key)
	if !ok || entry.post == nil {
		return nil
	}

	if entry.isExpired(time.Now()) {
		c.msgCache.Remove(key)

		return nil
	}

	return cloneChatMessage(entry.post)
}

func (c *Client) resolveOutboundExpiration(convID string, isGroup bool, opts SendOptions) uint32 {
	if opts.Expiration > 0 {
		return opts.Expiration
	}

	if isGroup {
		if g := c.GetGroup(convID); g != nil && g.DisappearingTimer > 0 {
			return g.DisappearingTimer
		}
	}

	return 0
}

func (c *Client) resolveEditExpiration(convID string, isGroup bool, targetMsgID string, opts SendOptions) uint32 {
	if opts.Expiration > 0 {
		return opts.Expiration
	}

	if cached := c.GetCachedMessage(convID, targetMsgID); cached != nil && cached.ExpiresInSeconds > 0 {
		return cached.ExpiresInSeconds
	}

	return c.resolveOutboundExpiration(convID, isGroup, opts)
}

func buildOutboundTextPayload(text string, isGroup bool, opts SendOptions, expiration uint32) *waE2E.Message {
	if opts.Quote == nil && len(opts.Mentions) == 0 && expiration == 0 {
		return &waE2E.Message{
			Conversation: new(text),
		}
	}

	ci := &waE2E.ContextInfo{}
	if len(opts.Mentions) > 0 {
		ci.MentionedJID = opts.Mentions
	}

	if expiration > 0 {
		ci.Expiration = new(expiration)
	}

	if opts.Quote != nil && opts.Quote.ID != "" {
		ci.StanzaID = new(opts.Quote.ID)
		if opts.Quote.AuthorJID != "" && (isGroup || strings.Contains(opts.Quote.AuthorJID, "@")) {
			ci.Participant = new(opts.Quote.AuthorJID)
		}

		if opts.Quote.Text != "" {
			ci.QuotedMessage = &waE2E.Message{
				Conversation: new(opts.Quote.Text),
			}
		}
	}

	return &waE2E.Message{
		ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text:        new(text),
			ContextInfo: ci,
		},
	}
}

func parseOptionalSenderJID(raw string) (types.JID, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return types.EmptyJID, nil
	}

	if strings.Count(raw, "@") != 1 {
		return types.EmptyJID, fmt.Errorf("whatsappclient: invalid sender JID %q", raw)
	}

	jid, err := types.ParseJID(raw)
	if err != nil || jid.User == "" || jid.Server == "" {
		return types.EmptyJID, fmt.Errorf("whatsappclient: invalid sender JID %q", raw)
	}

	return jid.ToNonAD(), nil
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
