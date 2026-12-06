//go:build signal

package signalclient

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"go.mau.fi/mautrix-signal/pkg/libsignalgo"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/protobuf/signalpb"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/types"

	"github.com/google/uuid"
)

func sentCacheKey(convID string, ts uint64) string {
	return convID + ":" + strconv.FormatUint(ts, 10)
}

// IsOwnMessageEcho reports whether (convID, timestamp) was sent by this client session.
func (c *Client) IsOwnMessageEcho(convID string, ts uint64) bool {
	if c.sentCache == nil || ts == 0 {
		return false
	}

	return c.sentCache.Contains(sentCacheKey(convID, ts))
}

// CacheMessage stores a normalized ChatMessage in the bounded msgCache for
// later quote, reaction, edit, and delete lookups.
func (c *Client) CacheMessage(post *ChatMessage) {
	if c.msgCache == nil || post == nil || post.ConvID == "" || post.Timestamp == 0 {
		return
	}

	cp := *post
	c.msgCache.Add(sentCacheKey(post.ConvID, post.Timestamp), &cp)
}

// GetCachedMessage returns a copy of a cached message by (convID, timestamp), or nil.
func (c *Client) GetCachedMessage(convID string, ts uint64) *ChatMessage {
	if c.msgCache == nil || convID == "" || ts == 0 {
		return nil
	}

	post, ok := c.msgCache.Get(sentCacheKey(convID, ts))
	if !ok || post == nil {
		return nil
	}

	cp := *post

	return &cp
}

// SendDirectMessage sends a plain-text Signal DM to peerACI and returns its timestamp.
func (c *Client) SendDirectMessage(ctx context.Context, peerACI, text string) (uint64, error) {
	return c.SendDirectMessageWithOptions(ctx, peerACI, text, SendOptions{})
}

// SendDirectMessageWithOptions sends a Signal DM with optional quote and mentions.
func (c *Client) SendDirectMessageWithOptions(ctx context.Context, peerACI, text string, opts SendOptions) (uint64, error) {
	ts := uint64(time.Now().UnixMilli())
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
	ts := uint64(time.Now().UnixMilli())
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
	ts := uint64(time.Now().UnixMilli())
	dm := buildDataMessage(newText, ts, SendOptions{Mentions: mentions})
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

	if cached := c.GetCachedMessage(convID, targetTS); cached != nil {
		cached.Text = newText
		c.CacheMessage(cached)
	}

	return ts, nil
}

// DeleteMessage remotely deletes a previously sent Signal message (DeleteForEveryone).
func (c *Client) DeleteMessage(ctx context.Context, convID string, isGroup bool, targetTS uint64) error {
	ts := uint64(time.Now().UnixMilli())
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

	if isGroup {
		return c.sendGroupContent(ctx, convID, ts, content)
	}

	return c.sendDirectContent(ctx, convID, ts, content)
}

// SendReaction adds or removes an emoji reaction on a Signal message.
func (c *Client) SendReaction(ctx context.Context, convID string, isGroup bool, targetAuthorACI string, targetTS uint64, emoji string, remove bool) error {
	ts := uint64(time.Now().UnixMilli())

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

func (c *Client) sendDirectContent(ctx context.Context, peerACI string, ts uint64, content *signalpb.Content) error {
	c.RLock()
	sm := c.sm
	c.RUnlock()

	if sm == nil {
		return ErrNotLinked
	}

	parsed, err := uuid.Parse(peerACI)
	if err != nil {
		return fmt.Errorf("signalclient: invalid peer ACI %q: %w", peerACI, err)
	}

	c.sentCache.Add(sentCacheKey(peerACI, ts), struct{}{})

	res := sm.SendMessage(ctx, libsignalgo.NewACIServiceID(parsed), content)
	if !res.WasSuccessful {
		if res.Error != nil {
			return res.Error
		}

		return errors.New("signalclient: failed to send direct message")
	}

	return nil
}

func (c *Client) sendGroupContent(ctx context.Context, groupID string, ts uint64, content *signalpb.Content) error {
	c.RLock()
	sm := c.sm
	c.RUnlock()

	if sm == nil {
		return ErrNotLinked
	}

	c.sentCache.Add(sentCacheKey(groupID, ts), struct{}{})

	res, err := sm.SendGroupMessage(ctx, types.GroupIdentifier(groupID), content)
	if err != nil {
		return err
	}

	if res != nil {
		failErr := res.FailureError()
		if failErr != nil {
			return failErr
		}
	}

	return nil
}

func buildDataMessage(text string, ts uint64, opts SendOptions) *signalpb.DataMessage {
	dm := &signalpb.DataMessage{
		Body:      new(text),
		Timestamp: new(ts),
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

		dm.Quote = q
	}

	for _, m := range opts.Mentions {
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

		dm.BodyRanges = append(dm.BodyRanges, br)
	}

	return dm
}

func (c *Client) cacheOutbound(convID string, isGroup bool, ts uint64, text string, opts SendOptions) {
	me := c.Me()
	senderACI := ""

	if me != nil {
		senderACI = me.ACI
	}

	c.CacheMessage(&ChatMessage{
		Timestamp:  ts,
		ConvID:     convID,
		IsGroup:    isGroup,
		IsSelfNote: !isGroup && senderACI != "" && convID == senderACI,
		SenderACI:  senderACI,
		Text:       text,
		Mentions:   opts.Mentions,
		Quote:      opts.Quote,
	})
}
