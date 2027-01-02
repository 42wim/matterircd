//go:build signal

package signalclient

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/mautrix-signal/pkg/libsignalgo"
	"go.mau.fi/mautrix-signal/pkg/signalmeow"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/protobuf/signalpb"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/types"

	"github.com/google/uuid"
)

type cachedChatMessage struct {
	post      *ChatMessage
	expiresAt time.Time
}

func sentCacheKey(convID string, ts uint64) string {
	return convID + ":" + strconv.FormatUint(ts, 10)
}

func msgCacheKey(convID, authorACI string, ts uint64) string {
	return convID + ":" + authorACI + ":" + strconv.FormatUint(ts, 10)
}

func (c *Client) nextTimestamp() uint64 {
	now := uint64(max(time.Now().UnixMilli(), 1))

	for {
		prev := c.lastSentTS.Load()
		next := max(now, prev+1)

		if c.lastSentTS.CompareAndSwap(prev, next) {
			return next
		}
	}
}

// IsOwnMessageEcho reports whether (convID, timestamp) was sent by this client session.
func (c *Client) IsOwnMessageEcho(convID string, ts uint64) bool {
	if c.sentCache == nil || ts == 0 {
		return false
	}

	return c.sentCache.Contains(sentCacheKey(convID, ts))
}

func messageExpiry(ts uint64, expiresInSeconds uint32) time.Time {
	if expiresInSeconds == 0 {
		return time.Time{}
	}

	now := time.Now()
	base := now

	if ts > 0 {
		msgTime := time.UnixMilli(int64(ts)) //nolint:gosec // Unix millisecond timestamps fit in int64.
		if msgTime.Before(now) {
			base = msgTime
		}
	}

	return base.Add(time.Duration(expiresInSeconds) * time.Second)
}

func (c *Client) groupExpireTimer(groupID string) uint32 {
	if g := c.GetGroup(groupID); g != nil {
		return g.DisappearingMessagesDuration
	}

	return 0
}

func (c *Client) resolveEditExpireTimer(convID string, isGroup bool, targetTS uint64) uint32 {
	if isGroup {
		if dur := c.groupExpireTimer(convID); dur > 0 {
			return dur
		}
	}

	if me := c.Me(); me != nil && me.ACI != "" {
		if cached := c.GetCachedMessage(convID, me.ACI, targetTS); cached != nil && cached.ExpiresInSeconds > 0 {
			return cached.ExpiresInSeconds
		}
	}

	return 0
}

// CacheMessage stores a normalized ChatMessage in the bounded msgCache for
// later quote, reaction, edit, and delete lookups.
func (c *Client) CacheMessage(post *ChatMessage) {
	if c.msgCache == nil || post == nil || post.ConvID == "" || post.Timestamp == 0 {
		return
	}

	expiresAt := messageExpiry(post.Timestamp, post.ExpiresInSeconds)
	if !expiresAt.IsZero() && !time.Now().Before(expiresAt) {
		return
	}

	cp := *post

	c.msgCache.Add(msgCacheKey(post.ConvID, post.SenderACI, post.Timestamp), cachedChatMessage{
		post:      &cp,
		expiresAt: expiresAt,
	})
}

func (c *Client) updateCachedMessage(convID, authorACI string, ts uint64, text string, mentions []Mention, styles []TextStyle, quote *Quote) {
	if c.msgCache == nil || convID == "" || ts == 0 {
		return
	}

	key := msgCacheKey(convID, authorACI, ts)

	entry, ok := c.msgCache.Get(key)
	if !ok || entry.post == nil {
		return
	}

	if !entry.expiresAt.IsZero() && !time.Now().Before(entry.expiresAt) {
		c.msgCache.Remove(key)

		return
	}

	cp := *entry.post
	cp.Text = text
	cp.Mentions = mentions
	cp.TextStyles = styles

	if quote != nil {
		cp.Quote = quote
	}

	c.msgCache.Add(key, cachedChatMessage{
		post:      &cp,
		expiresAt: entry.expiresAt,
	})
}

func (c *Client) evictCachedMessage(convID, authorACI string, ts uint64) {
	if c.msgCache == nil || convID == "" || ts == 0 {
		return
	}

	c.msgCache.Remove(msgCacheKey(convID, authorACI, ts))
}

// GetCachedMessage returns a copy of a cached message by (convID, authorACI, timestamp), or nil.
func (c *Client) GetCachedMessage(convID, authorACI string, ts uint64) *ChatMessage {
	if c.msgCache == nil || convID == "" || ts == 0 {
		return nil
	}

	key := msgCacheKey(convID, authorACI, ts)

	entry, ok := c.msgCache.Get(key)
	if !ok || entry.post == nil {
		return nil
	}

	if !entry.expiresAt.IsZero() && !time.Now().Before(entry.expiresAt) {
		c.msgCache.Remove(key)

		return nil
	}

	cp := *entry.post

	return &cp
}

// SendDirectMessage sends a plain-text Signal DM to peerACI and returns its timestamp.
func (c *Client) SendDirectMessage(ctx context.Context, peerACI, text string) (uint64, error) {
	return c.SendDirectMessageWithOptions(ctx, peerACI, text, SendOptions{})
}

// SendDirectMessageWithOptions sends a Signal DM with optional quote and mentions.
func (c *Client) SendDirectMessageWithOptions(ctx context.Context, peerACI, text string, opts SendOptions) (uint64, error) {
	ts := c.nextTimestamp()
	dm := buildDataMessage(text, ts, opts)

	err := c.sendDirectContent(ctx, peerACI, ts, &signalpb.Content{
		Content: &signalpb.Content_DataMessage{DataMessage: dm},
	})
	if err != nil {
		return 0, err
	}

	c.cacheOutbound(peerACI, false, ts, text, opts)

	return ts, nil
}

// SendGroupMessage sends a plain-text Signal message to groupID and returns its timestamp.
func (c *Client) SendGroupMessage(ctx context.Context, groupID, text string) (uint64, error) {
	return c.SendGroupMessageWithOptions(ctx, groupID, text, SendOptions{})
}

// SendGroupMessageWithOptions sends a Signal group message with optional quote and mentions.
func (c *Client) SendGroupMessageWithOptions(ctx context.Context, groupID, text string, opts SendOptions) (uint64, error) {
	if opts.ExpiresInSeconds == 0 {
		opts.ExpiresInSeconds = c.groupExpireTimer(groupID)
	}

	ts := c.nextTimestamp()
	dm := buildDataMessage(text, ts, opts)

	err := c.sendGroupContent(ctx, groupID, ts, &signalpb.Content{
		Content: &signalpb.Content_DataMessage{DataMessage: dm},
	})
	if err != nil {
		return 0, err
	}

	c.cacheOutbound(groupID, true, ts, text, opts)

	return ts, nil
}

// EditMessage edits a previously sent Signal message identified by targetTS.
func (c *Client) EditMessage(ctx context.Context, convID string, isGroup bool, targetTS uint64, newText string, mentions []Mention) (uint64, error) {
	return c.EditMessageWithOptions(ctx, convID, isGroup, targetTS, newText, SendOptions{Mentions: mentions})
}

// EditMessageWithOptions edits a previously sent Signal message with optional quote, mentions, and text styles.
func (c *Client) EditMessageWithOptions(ctx context.Context, convID string, isGroup bool, targetTS uint64, newText string, opts SendOptions) (uint64, error) {
	if opts.ExpiresInSeconds == 0 {
		opts.ExpiresInSeconds = c.resolveEditExpireTimer(convID, isGroup, targetTS)
	}

	ts := c.nextTimestamp()
	dm := buildDataMessage(newText, ts, opts)
	content := &signalpb.Content{
		Content: &signalpb.Content_EditMessage{
			EditMessage: &signalpb.EditMessage{
				TargetSentTimestamp: new(targetTS),
				DataMessage:         dm,
			},
		},
	}

	var err error
	if isGroup {
		err = c.sendGroupContent(ctx, convID, ts, content)
	} else {
		err = c.sendDirectContent(ctx, convID, ts, content)
	}

	if err != nil {
		return 0, err
	}

	ownACI := ""
	if me := c.Me(); me != nil {
		ownACI = me.ACI
	}

	c.updateCachedMessage(convID, ownACI, targetTS, newText, opts.Mentions, opts.TextStyles, opts.Quote)

	return ts, nil
}

// DeleteMessage remotely deletes a previously sent Signal message (DeleteForEveryone).
func (c *Client) DeleteMessage(ctx context.Context, convID string, isGroup bool, targetTS uint64) error {
	ts := c.nextTimestamp()
	content := &signalpb.Content{
		Content: &signalpb.Content_DataMessage{
			DataMessage: &signalpb.DataMessage{
				Timestamp: new(ts),
				Delete: &signalpb.DataMessage_Delete{
					TargetSentTimestamp: new(targetTS),
				},
			},
		},
	}

	var err error
	if isGroup {
		err = c.sendGroupContent(ctx, convID, ts, content)
	} else {
		err = c.sendDirectContent(ctx, convID, ts, content)
	}

	if err != nil {
		return err
	}

	ownACI := ""
	if me := c.Me(); me != nil {
		ownACI = me.ACI
	}

	c.evictCachedMessage(convID, ownACI, targetTS)

	return nil
}

// SendReaction adds or removes an emoji reaction on a Signal message.
func (c *Client) SendReaction(ctx context.Context, convID string, isGroup bool, targetAuthorACI string, targetTS uint64, emoji string, remove bool) error {
	ts := c.nextTimestamp()

	reaction := &signalpb.DataMessage_Reaction{
		Emoji:               new(emoji),
		Remove:              new(remove),
		TargetSentTimestamp: new(targetTS),
	}

	if targetAuthorACI != "" {
		reaction.TargetAuthorAci = new(targetAuthorACI)

		parsed, err := uuid.Parse(targetAuthorACI)
		if err == nil {
			reaction.TargetAuthorAciBinary = parsed[:]
		}
	}

	content := &signalpb.Content{
		Content: &signalpb.Content_DataMessage{
			DataMessage: &signalpb.DataMessage{
				Timestamp: new(ts),
				Reaction:  reaction,
			},
		},
	}

	if isGroup {
		return c.sendGroupContent(ctx, convID, ts, content)
	}

	return c.sendDirectContent(ctx, convID, ts, content)
}

// SendTyping sends a Signal typing indicator (started or stopped) to a DM or group.
func (c *Client) SendTyping(ctx context.Context, convID string, isGroup, started bool) error {
	ts := c.nextTimestamp()
	action := signalpb.TypingMessage_STOPPED

	if started {
		action = signalpb.TypingMessage_STARTED
	}

	tm := &signalpb.TypingMessage{
		Timestamp: new(ts),
		Action:    new(action),
	}

	if isGroup {
		rawID, err := base64.StdEncoding.DecodeString(convID)
		if err != nil {
			return fmt.Errorf("signalclient: invalid group ID %q: %w", convID, err)
		}

		tm.GroupId = rawID
	}

	content := &signalpb.Content{
		Content: &signalpb.Content_TypingMessage{TypingMessage: tm},
	}

	if isGroup {
		return c.sendGroupContent(ctx, convID, ts, content)
	}

	return c.sendDirectContent(ctx, convID, ts, content)
}

// SendReadReceipt sends a Signal READ receipt to senderACI for the given message timestamps.
func (c *Client) SendReadReceipt(ctx context.Context, senderACI string, timestamps []uint64) error {
	if senderACI == "" || len(timestamps) == 0 {
		return nil
	}

	ts := uint64(time.Now().UnixMilli())
	content := &signalpb.Content{
		Content: &signalpb.Content_ReceiptMessage{
			ReceiptMessage: &signalpb.ReceiptMessage{
				Type:      new(signalpb.ReceiptMessage_READ),
				Timestamp: timestamps,
			},
		},
	}

	return c.sendDirectContent(ctx, senderACI, ts, content)
}

func (c *Client) sendDirectContent(ctx context.Context, peerACI string, ts uint64, content *signalpb.Content) error {
	callCtx, sm, done, err := c.enterSessionSMCall(ctx)
	if err != nil {
		return err
	}
	defer done()

	parsed, err := uuid.Parse(peerACI)
	if err != nil {
		return fmt.Errorf("signalclient: invalid peer ACI %q: %w", peerACI, err)
	}

	c.sentCache.Add(sentCacheKey(peerACI, ts), struct{}{})

	logCtx := c.withLogCtx(callCtx)

	return c.retryAPICall(callCtx, "SendMessage", func() error {
		res := sm.SendMessage(logCtx, libsignalgo.NewACIServiceID(parsed), content)
		if !res.WasSuccessful {
			if res.Error != nil {
				return res.Error
			}

			return errors.New("signalclient: failed to send direct message")
		}

		return nil
	})
}

func (c *Client) sendGroupContent(ctx context.Context, groupID string, ts uint64, content *signalpb.Content) error {
	callCtx, sm, done, err := c.enterSessionSMCall(ctx)
	if err != nil {
		return err
	}
	defer done()

	c.sentCache.Add(sentCacheKey(groupID, ts), struct{}{})

	logCtx := c.withLogCtx(callCtx)

	return c.retryAPICall(callCtx, "SendGroupMessage", func() error {
		res, err := sm.SendGroupMessage(logCtx, types.GroupIdentifier(groupID), content)
		if err != nil {
			return err
		}

		if res != nil && len(res.FailedToSendTo) > 0 {
			if len(res.SuccessfullySentTo) == 0 {
				if c.debugEnabled() {
					c.logger.Debugf("SendGroupMessage(%s) failed for all %d recipients: %s",
						groupID, len(res.FailedToSendTo), c.formatFailedRecipients(res.FailedToSendTo))
				}

				return res.FailureError()
			}

			if c.debugEnabled() {
				c.logger.Debugf("SendGroupMessage(%s) partially failed (%d/%d recipients): %s",
					groupID, len(res.FailedToSendTo), len(res.SuccessfullySentTo)+len(res.FailedToSendTo), c.formatFailedRecipients(res.FailedToSendTo))
			}
		}

		return nil
	})
}

func (c *Client) formatFailedRecipients(failures []signalmeow.FailedSendResult) string {
	level := c.redactLevel()

	parts := make([]string, 0, len(failures))
	for _, f := range failures {
		id := f.Recipient.String()
		label := id

		// ContactName, ProfileName, PhoneNumber, and Username (populated from
		// private contact Nickname in contacts.go) all carry contact PII, so
		// omit display-name resolution once content redaction is active.
		if level < redactLevelContent && c.Users != nil {
			if u := c.GetUser(f.Recipient.UUID.String()); u != nil {
				if name := userDisplayLabelForLog(level, u); name != "" {
					label = fmt.Sprintf("%s (%s)", name, id)
				}
			}
		}

		parts = append(parts, fmt.Sprintf("%s: %v", label, redactErrValue(level, f.Error)))
	}

	return strings.Join(parts, "; ")
}

func userDisplayLabelForLog(level int32, u *User) string {
	if level >= redactLevelContent {
		return ""
	}

	return userDisplayLabel(u)
}

func userDisplayLabel(u *User) string {
	switch {
	case u.ContactName != "":
		return u.ContactName
	case u.ProfileName != "":
		return u.ProfileName
	case u.Username != "":
		return u.Username
	case u.PhoneNumber != "":
		return u.PhoneNumber
	default:
		return ""
	}
}

func buildDataMessage(text string, ts uint64, opts SendOptions) *signalpb.DataMessage {
	dm := &signalpb.DataMessage{
		Body:      new(text),
		Timestamp: new(ts),
	}

	if opts.ExpiresInSeconds > 0 {
		dm.ExpireTimer = new(opts.ExpiresInSeconds)
	}

	if opts.Quote != nil && opts.Quote.Timestamp != 0 {
		q := &signalpb.DataMessage_Quote{
			Id:   new(opts.Quote.Timestamp),
			Text: new(opts.Quote.Text),
		}
		if opts.Quote.AuthorACI != "" {
			q.AuthorAci = new(opts.Quote.AuthorACI)

			parsed, err := uuid.Parse(opts.Quote.AuthorACI)
			if err == nil {
				q.AuthorAciBinary = parsed[:]
			}
		}

		if len(opts.Quote.Mentions) > 0 || len(opts.Quote.TextStyles) > 0 {
			q.BodyRanges = buildBodyRanges(opts.Quote.Mentions, opts.Quote.TextStyles)
		}

		dm.Quote = q
	}

	dm.BodyRanges = buildBodyRanges(opts.Mentions, opts.TextStyles)

	return dm
}

func buildBodyRanges(mentions []Mention, styles []TextStyle) []*signalpb.BodyRange {
	var ranges []*signalpb.BodyRange

	for _, m := range mentions {
		if m.AuthorACI == "" || m.Length == 0 {
			continue
		}

		br := &signalpb.BodyRange{
			Start:  new(m.Start),
			Length: new(m.Length),
		}

		parsed, err := uuid.Parse(m.AuthorACI)
		if err == nil {
			br.AssociatedValue = &signalpb.BodyRange_MentionAciBinary{MentionAciBinary: parsed[:]}
		} else {
			br.AssociatedValue = &signalpb.BodyRange_MentionAci{MentionAci: m.AuthorACI}
		}

		ranges = append(ranges, br)
	}

	for _, st := range styles {
		if st.Length == 0 {
			continue
		}

		pbStyle, ok := textStyleToProto(st.Style)
		if !ok {
			continue
		}

		ranges = append(ranges, &signalpb.BodyRange{
			Start:           new(st.Start),
			Length:          new(st.Length),
			AssociatedValue: &signalpb.BodyRange_Style_{Style: pbStyle},
		})
	}

	return ranges
}

func textStyleToProto(style string) (signalpb.BodyRange_Style, bool) {
	switch style {
	case "BOLD":
		return signalpb.BodyRange_BOLD, true
	case "ITALIC":
		return signalpb.BodyRange_ITALIC, true
	case "SPOILER":
		return signalpb.BodyRange_SPOILER, true
	case "STRIKETHROUGH":
		return signalpb.BodyRange_STRIKETHROUGH, true
	case "MONOSPACE":
		return signalpb.BodyRange_MONOSPACE, true
	default:
		return signalpb.BodyRange_NONE, false
	}
}

func (c *Client) cacheOutbound(convID string, isGroup bool, ts uint64, text string, opts SendOptions) {
	me := c.Me()
	senderACI := ""

	if me != nil {
		senderACI = me.ACI
	}

	c.CacheMessage(&ChatMessage{
		Timestamp:        ts,
		ConvID:           convID,
		IsGroup:          isGroup,
		IsSelfNote:       !isGroup && senderACI != "" && convID == senderACI,
		SenderACI:        senderACI,
		Text:             text,
		Mentions:         opts.Mentions,
		TextStyles:       opts.TextStyles,
		Quote:            opts.Quote,
		ExpiresInSeconds: opts.ExpiresInSeconds,
	})
}
