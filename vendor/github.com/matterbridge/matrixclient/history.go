package matrixclient

import (
	"context"
	"slices"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const (
	historyPageSize = 100
	historyMaxPages = 20 // bounds GetMessagesSince on busy rooms
)

// UserInfo is a user found in the homeserver user directory.
type UserInfo struct {
	ID          id.UserID
	DisplayName string
}

// messageFromEvent converts a fetched event, returning nil for anything that
// is not a plain message, decrypting it first if needed (edits are folded into their original by the server).
func (c *Client) messageFromEvent(ctx context.Context, ev *event.Event) *Message {
	// Undecryptable history, e.g. a missing room key, is skipped like any non-message.
	dec, err := c.decryptEvent(ctx, ev)
	if err != nil {
		return nil
	}

	ev = dec

	if ev == nil || ev.Type != event.EventMessage {
		return nil
	}

	// The crypto helper returns decrypted events already parsed.
	if ev.Content.Parsed == nil {
		err := ev.Content.ParseRaw(ev.Type)
		if err != nil {
			return nil
		}
	}

	content := ev.Content.AsMessage()
	if content == nil || content.RelatesTo.GetReplaceID() != "" {
		return nil
	}

	c.cacheEvent(ev)

	var formattedBody string
	if content.Format == event.FormatHTML {
		formattedBody = content.FormattedBody
	}

	msg := &Message{
		RoomID:        ev.RoomID,
		EventID:       ev.ID,
		Sender:        ev.Sender,
		Text:          content.Body,
		FormattedBody: formattedBody,
		Direct:        c.IsDirect(ev.RoomID),
		Timestamp:     ev.Timestamp,
		MsgType:       content.MsgType,
		URL:           content.URL,
		FileName:      content.GetFileName(),
		Info:          content.Info,
		File:          content.File,
	}
	if content.RelatesTo != nil {
		msg.ParentID = content.RelatesTo.EventID
	}

	return msg
}

func (c *Client) messagesFromEvents(ctx context.Context, events []*event.Event) []*Message {
	msgs := make([]*Message, 0, len(events))

	for _, ev := range events {
		msg := c.messageFromEvent(ctx, ev)
		if msg != nil {
			msgs = append(msgs, msg)
		}
	}

	return msgs
}

// GetMessages returns up to limit of the latest messages of a room, oldest first.
func (c *Client) GetMessages(ctx context.Context, roomID id.RoomID, limit int) ([]*Message, error) {
	msgs := make([]*Message, 0, limit)
	token := ""

	// Undecryptable events add no messages, so the page count is bounded as in GetMessagesSince.
	for range historyMaxPages {
		if len(msgs) >= limit {
			break
		}

		page, next, err := c.messagesPage(ctx, roomID, token, historyPageSize)
		if err != nil {
			return nil, err
		}

		// Pages are newest first, so stopping at limit keeps the newest and avoids decrypting the surplus.
		for _, ev := range page {
			if len(msgs) >= limit {
				break
			}

			msg := c.messageFromEvent(ctx, ev)
			if msg != nil {
				msgs = append(msgs, msg)
			}
		}

		if next == "" || len(page) == 0 {
			break
		}

		token = next
	}

	slices.Reverse(msgs)

	return msgs, nil
}

// InitialSyncHasNoMessagesSince reports whether the initial /sync timeline for
// roomID already proves there are no message events newer than since (unix
// milliseconds), allowing startup replay to skip GET /rooms/{id}/messages.
func (c *Client) InitialSyncHasNoMessagesSince(roomID id.RoomID, since int64) bool {
	if since <= 0 {
		return false
	}

	c.RLock()
	ch, ok := c.channels[roomID]
	c.RUnlock()

	if !ok {
		return false
	}

	ch.RLock()
	seen := ch.initialSyncSeen
	limited := ch.initialSyncLimited
	hasMsg := ch.initialSyncHasMsg
	maxMsgTS := ch.initialSyncMaxMsgTS
	maxEventTS := ch.initialSyncMaxEventTS
	ch.RUnlock()

	if !seen {
		return false
	}

	if hasMsg {
		return maxMsgTS <= since
	}

	if !limited {
		return true
	}

	return maxEventTS > 0 && maxEventTS <= since
}

// GetMessagesSince returns the messages of a room newer than since (unix
// milliseconds), oldest first. At most historyMaxPages pages are fetched.
func (c *Client) GetMessagesSince(ctx context.Context, roomID id.RoomID, since int64) ([]*Message, error) {
	return c.getMessagesSince(ctx, roomID, since, "")
}

// GetMessagesSinceFrom returns the messages of a room newer than since (unix
// milliseconds) older than the pagination token from (or the latest event when
// empty), oldest first. At most historyMaxPages pages are fetched.
func (c *Client) GetMessagesSinceFrom(ctx context.Context, roomID id.RoomID, since int64, from string) ([]*Message, error) {
	return c.getMessagesSince(ctx, roomID, since, from)
}

func (c *Client) getMessagesSince(ctx context.Context, roomID id.RoomID, since int64, token string) ([]*Message, error) {
	var msgs []*Message

	for range historyMaxPages {
		page, next, err := c.messagesPage(ctx, roomID, token, historyPageSize)
		if err != nil {
			return nil, err
		}

		done := next == "" || len(page) == 0

		for _, ev := range page {
			// Checked on the raw event so undecryptable pages still hit the cutoff.
			if ev.Timestamp <= since {
				done = true

				break
			}

			msg := c.messageFromEvent(ctx, ev)
			if msg != nil {
				msgs = append(msgs, msg)
			}
		}

		if done {
			break
		}

		token = next
	}

	slices.Reverse(msgs)

	return msgs, nil
}

// messagesPage returns a page of events, newest first, and the token of the next page.
func (c *Client) messagesPage(ctx context.Context, roomID id.RoomID, from string, limit int) ([]*event.Event, string, error) {
	types := []event.Type{event.EventMessage}
	if c.crypto != nil {
		types = append(types, event.EventEncrypted)
	}

	filter := &mautrix.FilterPart{Types: types}

	for attempt := 0; ; attempt++ {
		resp, err := c.mc.Messages(ctx, roomID, from, "", mautrix.DirectionBackward, filter, limit)
		if err == nil {
			for _, ev := range resp.Chunk {
				if ev != nil && ev.RoomID == "" {
					ev.RoomID = roomID
				}
			}

			return resp.Chunk, resp.End, nil
		}

		retry, herr := c.HandleRetry(ctx, "Messages", err, attempt, maxAPIRetries)
		if herr != nil {
			return nil, "", herr
		}

		if !retry {
			return nil, "", err
		}
	}
}

// GetThread returns the root message of a thread followed by its replies, oldest first.
func (c *Client) GetThread(ctx context.Context, roomID id.RoomID, rootID id.EventID) ([]*Message, error) {
	root, err := c.Event(ctx, roomID, rootID)
	if err != nil {
		return nil, err
	}

	if root.RoomID == "" {
		root.RoomID = roomID
	}

	msgs := c.messagesFromEvents(ctx, []*event.Event{root})
	token := ""

	for range historyMaxPages {
		req := &mautrix.ReqGetRelations{
			RelationType: event.RelThread,
			Dir:          mautrix.DirectionForward,
			From:         token,
			Limit:        historyPageSize,
		}

		var (
			resp *mautrix.RespGetRelations
			err  error
		)

		for attempt := 0; ; attempt++ {
			resp, err = c.mc.GetRelations(ctx, roomID, rootID, req)
			if err == nil {
				break
			}

			retry, herr := c.HandleRetry(ctx, "GetRelations", err, attempt, maxAPIRetries)
			if herr != nil {
				return nil, herr
			}

			if !retry {
				return nil, err
			}
		}

		for _, ev := range resp.Chunk {
			if ev.RoomID == "" {
				ev.RoomID = roomID
			}
		}

		msgs = append(msgs, c.messagesFromEvents(ctx, resp.Chunk)...)

		if resp.NextBatch == "" {
			break
		}

		token = resp.NextBatch
	}

	return msgs, nil
}

// SearchMessages does a full text search over the messages of the joined rooms, best match first.
func (c *Client) SearchMessages(ctx context.Context, query string) ([]*Message, error) {
	req := &mautrix.ReqSearch{SearchTerm: query, OrderBy: "rank"}

	var (
		resp *mautrix.RespSearch
		err  error
	)

	for attempt := 0; ; attempt++ {
		resp, err = c.mc.Search(ctx, req)
		if err == nil {
			break
		}

		retry, herr := c.HandleRetry(ctx, "SearchMessages", err, attempt, maxAPIRetries)
		if herr != nil {
			return nil, herr
		}

		if !retry {
			return nil, err
		}
	}

	if resp == nil {
		return nil, nil
	}

	events := make([]*event.Event, 0, len(resp.Results))
	for _, r := range resp.Results {
		events = append(events, r.Event)
	}

	return c.messagesFromEvents(ctx, events), nil
}

// SearchUsers searches the homeserver user directory.
func (c *Client) SearchUsers(ctx context.Context, query string, limit int) ([]UserInfo, error) {
	for attempt := 0; ; attempt++ {
		resp, err := c.mc.SearchUserDirectory(ctx, query, limit)
		if err == nil {
			users := make([]UserInfo, 0, len(resp.Results))

			for _, u := range resp.Results {
				users = append(users, UserInfo{ID: u.UserID, DisplayName: u.DisplayName})
			}

			return users, nil
		}

		retry, herr := c.HandleRetry(ctx, "SearchUsers", err, attempt, maxAPIRetries)
		if herr != nil {
			return nil, herr
		}

		if !retry {
			return nil, err
		}
	}
}
