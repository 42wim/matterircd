package msteamsclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

const (
	defaultMessagesLimit = 50
	maxMessagesLimit     = 200
	maxSincePages        = 10
	typingDebounceWindow = 4 * time.Second

	msgFieldContent     = "content"
	msgFieldContentType = "contenttype"
	msgFieldMessageType = "messagetype"
	msgTypeRichTextHTML = "RichText/Html"
	contentTypeText     = "text"
)

type rawMessagesResponse struct {
	Messages []rawChatMessage `json:"messages"`
	Metadata struct {
		BackwardLink string `json:"backwardLink"`
	} `json:"_metadata"`
}

type rawChatMessage struct {
	ID                  string          `json:"id"`
	ClientMessageID     string          `json:"clientmessageid"`
	ConversationID      string          `json:"conversationid"`
	ConversationLink    string          `json:"conversationLink"`
	From                string          `json:"from"`
	IMDisplayName       string          `json:"imdisplayname"`
	MessageType         string          `json:"messagetype"`
	ContentType         string          `json:"contenttype"`
	Content             string          `json:"content"`
	ComposeTime         string          `json:"composetime"`
	OriginalArrivalTime string          `json:"originalarrivaltime"`
	Version             json.RawMessage `json:"version"`
	Properties          rawMsgProps     `json:"properties"`
	Emotions            []rawEmotion    `json:"emotions"`
}

type rawMsgProps struct {
	EditTime   json.RawMessage `json:"edittime"`
	DeleteTime json.RawMessage `json:"deletetime"`
	Mentions   json.RawMessage `json:"mentions"`
	Files      string          `json:"files"`
	Emotions   json.RawMessage `json:"emotions"`
}

type rawEmotion struct {
	Key   string `json:"key"`
	Users []struct {
		MRI   string `json:"mri"`
		Time  int64  `json:"time"`
		Value string `json:"value"`
	} `json:"users"`
}

type rawMention struct {
	ID          int    `json:"id"`
	ItemID      string `json:"itemid"`
	MRI         string `json:"mri"`
	DisplayName string `json:"displayName"`
	MentionType string `json:"mentionType"`
	MentionText string `json:"mentionText"`
	Mentioned   struct {
		User struct {
			ID          string `json:"id"`
			DisplayName string `json:"displayName"`
			UserType    string `json:"userIdentityType"`
		} `json:"user"`
	} `json:"mentioned"`
}

type rawFileAttachment struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	FileName  string `json:"fileName"`
	FileType  string `json:"fileType"`
	ObjectURL string `json:"objectUrl"`
	Size      int64  `json:"size"`
	FileSize  int64  `json:"fileSize"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	FileInfo  struct {
		FileURL  string `json:"fileUrl"`
		FileSize int64  `json:"fileSize"`
		Size     int64  `json:"size"`
	} `json:"fileInfo"`
	FilePreview struct {
		Width         int `json:"width"`
		Height        int `json:"height"`
		PreviewWidth  int `json:"previewWidth"`
		PreviewHeight int `json:"previewHeight"`
	} `json:"filePreview"`
}

type sendMessageResponse struct {
	OriginalArrivalTime int64 `json:"OriginalArrivalTime"`
}

type substrateSearchResponse struct {
	EntitySets []struct {
		ResultSets []struct {
			Results []struct {
				Source struct {
					ClientThreadID string `json:"ClientThreadId"`
					ThreadID       string `json:"ThreadId"`
					MessageID      string `json:"MessageId"`
					SenderName     string `json:"SenderName"`
					SenderMRI      string `json:"From"`
					Content        string `json:"Content"`
					DateTimeSent   string `json:"DateTimeSent"`
				} `json:"Source"`
			} `json:"Results"`
		} `json:"ResultSets"`
	} `json:"EntitySets"`
}

// SendMessage posts a message to conversationID and returns the created ChatMessage.
func (c *Client) SendMessage(ctx context.Context, conversationID, text string) (*ChatMessage, error) {
	return c.postMessage(ctx, conversationID, "", TextToHTML(text), text)
}

// SendMessageThread posts a reply to parentID inside conversationID.
// For Teams channels (@thread.tacv2), chatsvc uses ";messageid=<parentID>".
// For 1:1, group, and meeting chats, it embeds a Teams Reply blockquote.
func (c *Client) SendMessageThread(ctx context.Context, conversationID, parentID, text string) (*ChatMessage, error) {
	if parentID == "" {
		return c.SendMessage(ctx, conversationID, text)
	}

	bodyHTML := TextToHTML(text)

	if IsTeamsChannel(conversationID) {
		return c.postMessage(ctx, conversationID, parentID, bodyHTML, text)
	}

	parentMRI := ""
	parentAuthor := ""
	parentSnippet := ""

	if key := msgCacheKey(conversationID, parentID); key != "" {
		if cached, ok := c.postCache.Get(key); ok && cached != nil {
			parentMRI = cached.FromMRI
			parentAuthor = cached.DisplayName
			parentSnippet = firstLineSnippet(cached.ContentText, 120)
		}
	}

	quotedHTML := WrapReplyQuoteHTML(parentMRI, parentAuthor, parentID, parentSnippet, bodyHTML)

	return c.postMessage(ctx, conversationID, "", quotedHTML, text)
}

// SendQuotedMessage posts a message embedding a native Teams Reply blockquote referencing
// quotedMessageID. For Teams channels (@thread.tacv2) with rootMessageID set, the message
// is posted inside that channel thread; for 1:1, group, and meeting chats, rootMessageID is ignored.
func (c *Client) SendQuotedMessage(ctx context.Context, conversationID, rootMessageID, quotedMessageID, text string) (*ChatMessage, error) {
	if quotedMessageID == "" {
		return nil, errors.New("msteamsclient: quoted message ID is required")
	}

	quoted, err := c.GetMessage(ctx, conversationID, quotedMessageID)
	if err != nil {
		return nil, err
	}

	parentMRI := ""
	parentAuthor := ""
	parentSnippet := ""

	if quoted != nil {
		parentMRI = quoted.FromMRI
		parentAuthor = quoted.DisplayName
		parentSnippet = firstLineSnippet(quoted.ContentText, 120)

		if parentAuthor == "" && parentMRI != "" {
			if u := c.GetUser(parentMRI); u != nil && u.DisplayName != "" {
				parentAuthor = u.DisplayName
			}
		}
	}

	bodyHTML := TextToHTML(text)
	quotedHTML := WrapReplyQuoteHTML(parentMRI, parentAuthor, quotedMessageID, parentSnippet, bodyHTML)

	targetRoot := ""
	if IsTeamsChannel(conversationID) {
		targetRoot = rootMessageID
	}

	return c.postMessage(ctx, conversationID, targetRoot, quotedHTML, text)
}

func (c *Client) postMessage(ctx context.Context, conversationID, rootMessageID, htmlContent, plainText string) (*ChatMessage, error) {
	ep := c.Endpoints()
	if ep.ChatService == "" {
		return nil, errors.New("msteamsclient: not authenticated")
	}

	targetConv := conversationID
	if rootMessageID != "" {
		targetConv = conversationID + ";messageid=" + rootMessageID
	}

	clientMsgID := strconv.FormatInt(time.Now().UnixNano(), 10)
	c.recordSent(clientMsgID, "")

	myMRI, displayName := c.selfIdentity()

	payload := map[string]any{
		msgFieldContent:     htmlContent,
		msgFieldMessageType: msgTypeRichTextHTML,
		msgFieldContentType: contentTypeText,
		"clientmessageid":   clientMsgID,
		"imdisplayname":     displayName,
		"properties":        map[string]any{"importance": ""},
	}

	reqURL := fmt.Sprintf("%s/v1/users/ME/conversations/%s/messages", ep.ChatService, url.PathEscape(targetConv))

	var resp sendMessageResponse

	err := c.doJSON(ctx, http.MethodPost, reqURL, authSkypeToken, "", payload, &resp)
	if err != nil {
		return nil, fmt.Errorf("msteamsclient: send message to %s: %w", conversationID, err)
	}

	return c.buildSentMessage(conversationID, rootMessageID, clientMsgID, myMRI, displayName, htmlContent, plainText, resp.OriginalArrivalTime), nil
}

func (c *Client) selfIdentity() (string, string) {
	if me := c.Me(); me != nil {
		return me.MRI, me.DisplayName
	}

	return "", ""
}

func (c *Client) buildSentMessage(convID, rootID, clientMsgID, myMRI, displayName, htmlContent, plainText string, arrivalTime int64) *ChatMessage {
	msgID := ""
	if arrivalTime > 0 {
		msgID = strconv.FormatInt(arrivalTime, 10)
		c.recordSent(clientMsgID, msgID)
	}

	createAt := arrivalTime
	if createAt == 0 {
		createAt = time.Now().UnixMilli()
	}

	msg := &ChatMessage{
		ID:              msgID,
		ClientMessageID: clientMsgID,
		ConversationID:  convID,
		RootMessageID:   rootID,
		FromMRI:         myMRI,
		DisplayName:     displayName,
		MessageType:     msgTypeRichTextHTML,
		ContentType:     contentTypeText,
		ContentHTML:     htmlContent,
		ContentText:     plainText,
		CreateAt:        createAt,
	}

	if key := msgCacheKey(convID, msgID); key != "" {
		cp := *msg
		c.postCache.Add(key, &cp)
	}

	return msg
}

// EditMessage replaces the content of messageID in conversationID.
func (c *Client) EditMessage(ctx context.Context, conversationID, messageID, text string) error {
	ep := c.Endpoints()
	if ep.ChatService == "" {
		return errors.New("msteamsclient: not authenticated")
	}

	htmlContent := TextToHTML(text)
	payload := map[string]any{
		msgFieldContent:     htmlContent,
		msgFieldMessageType: msgTypeRichTextHTML,
		msgFieldContentType: contentTypeText,
		"skypeeditedid":     messageID,
	}

	reqURL := fmt.Sprintf(
		"%s/v1/users/ME/conversations/%s/messages/%s",
		ep.ChatService,
		url.PathEscape(conversationID),
		url.PathEscape(messageID),
	)

	err := c.doJSON(ctx, http.MethodPut, reqURL, authSkypeToken, "", payload, nil)
	if err != nil {
		return fmt.Errorf("msteamsclient: edit message %s: %w", messageID, err)
	}

	if key := msgCacheKey(conversationID, messageID); key != "" {
		if cached, ok := c.postCache.Get(key); ok && cached != nil {
			cp := *cached
			cp.ContentHTML = htmlContent
			cp.ContentText = text
			c.postCache.Add(key, &cp)
		}
	}

	return nil
}

// DeleteMessage deletes messageID in conversationID.
func (c *Client) DeleteMessage(ctx context.Context, conversationID, messageID string) error {
	ep := c.Endpoints()
	if ep.ChatService == "" {
		return errors.New("msteamsclient: not authenticated")
	}

	reqURL := fmt.Sprintf(
		"%s/v1/users/ME/conversations/%s/messages/%s",
		ep.ChatService,
		url.PathEscape(conversationID),
		url.PathEscape(messageID),
	)

	err := c.doJSON(ctx, http.MethodDelete, reqURL, authSkypeToken, "", nil, nil)
	if err != nil {
		return fmt.Errorf("msteamsclient: delete message %s: %w", messageID, err)
	}

	if key := msgCacheKey(conversationID, messageID); key != "" {
		c.postCache.Remove(key)
		c.emotionCache.Remove(key)
	}

	return nil
}

// AddReaction adds an emotion/reaction key (e.g. "like", "heart", "laugh", or
// a Unicode emoji) to messageID in conversationID.
func (c *Client) AddReaction(ctx context.Context, conversationID, messageID, key string) error {
	ep := c.Endpoints()
	if ep.ChatService == "" {
		return errors.New("msteamsclient: not authenticated")
	}

	reqURL := fmt.Sprintf(
		"%s/v1/users/ME/conversations/%s/messages/%s/properties?name=emotions",
		ep.ChatService,
		url.PathEscape(conversationID),
		url.PathEscape(messageID),
	)

	payload := map[string]any{
		"emotions": map[string]string{
			"key":   key,
			"value": strconv.FormatInt(time.Now().UnixMilli(), 10),
		},
	}

	err := c.doJSON(ctx, http.MethodPut, reqURL, authSkypeToken, "", payload, nil)
	if err != nil {
		return fmt.Errorf("msteamsclient: add reaction %q on %s: %w", key, messageID, err)
	}

	return nil
}

// RemoveReaction removes an emotion/reaction key from messageID in conversationID.
func (c *Client) RemoveReaction(ctx context.Context, conversationID, messageID, key string) error {
	ep := c.Endpoints()
	if ep.ChatService == "" {
		return errors.New("msteamsclient: not authenticated")
	}

	reqURL := fmt.Sprintf(
		"%s/v1/users/ME/conversations/%s/messages/%s/properties?name=emotions",
		ep.ChatService,
		url.PathEscape(conversationID),
		url.PathEscape(messageID),
	)

	payload := map[string]any{
		"emotions": map[string]string{
			"key": key,
		},
	}

	err := c.doJSON(ctx, http.MethodDelete, reqURL, authSkypeToken, "", payload, nil)
	if err != nil {
		return fmt.Errorf("msteamsclient: remove reaction %q on %s: %w", key, messageID, err)
	}

	return nil
}

// GetMessages fetches up to limit recent messages in conversationID, returned
// in chronological (oldest-first) order.
func (c *Client) GetMessages(ctx context.Context, conversationID string, limit int) ([]*ChatMessage, error) {
	msgs, _, err := c.GetMessagesWithStatus(ctx, conversationID, limit)

	return msgs, err
}

// GetMessagesWithStatus fetches up to limit recent messages in conversationID
// in chronological (oldest-first) order and reports complete == true only when
// pagination reached the beginning of the conversation without hitting limit or
// swallowing a subsequent-page error.
func (c *Client) GetMessagesWithStatus(ctx context.Context, conversationID string, limit int) ([]*ChatMessage, bool, error) {
	ep := c.Endpoints()
	if ep.ChatService == "" {
		return nil, false, errors.New("msteamsclient: not authenticated")
	}

	if limit <= 0 {
		limit = defaultMessagesLimit
	}

	pageSize := min(limit, maxMessagesLimit)
	nextURL := fmt.Sprintf(
		"%s/v1/users/ME/conversations/%s/messages?pageSize=%d&view=msnp24Equivalent%%7CsupportsMessageProperties",
		ep.ChatService,
		url.PathEscape(conversationID),
		pageSize,
	)

	var (
		collected []*ChatMessage
		complete  bool
	)

	for len(collected) < limit && nextURL != "" {
		var resp rawMessagesResponse

		err := c.doJSON(ctx, http.MethodGet, nextURL, authSkypeToken, "", nil, &resp)
		if err != nil {
			normErr, fatal := c.fatalPaginationErr(ctx, err)
			if fatal || len(collected) == 0 {
				return nil, false, fmt.Errorf("msteamsclient: get messages for %s: %w", conversationID, normErr)
			}

			break
		}

		if len(resp.Messages) == 0 {
			complete = true

			break
		}

		var hitLimit bool

		collected, hitLimit = c.appendParsedMessages(collected, resp.Messages, conversationID, limit)

		noMorePages := resp.Metadata.BackwardLink == "" || resp.Metadata.BackwardLink == nextURL
		if hitLimit || noMorePages {
			complete = !hitLimit

			break
		}

		nextURL = resp.Metadata.BackwardLink
	}

	sortMessagesChronologically(collected)

	return collected, complete, nil
}

func (c *Client) appendParsedMessages(dst []*ChatMessage, raw []rawChatMessage, fallbackConvID string, limit int) ([]*ChatMessage, bool) {
	for i := range raw {
		msg := c.parseRawChatMessage(&raw[i], fallbackConvID)
		if msg == nil {
			continue
		}

		if len(dst) >= limit {
			return dst, true
		}

		dst = append(dst, msg)
	}

	return dst, false
}

func sortMessagesChronologically(msgs []*ChatMessage) {
	slices.SortFunc(msgs, func(a, b *ChatMessage) int {
		if a.CreateAt < b.CreateAt {
			return -1
		}

		if a.CreateAt > b.CreateAt {
			return 1
		}

		return strings.Compare(a.ID, b.ID)
	})
}

// GetMessagesSince returns messages in conversationID created strictly after
// since (epoch milliseconds), in chronological order. Returns nil on any page
// API error so callers do not advance read state past missed history.
func (c *Client) GetMessagesSince(ctx context.Context, conversationID string, since int64) ([]*ChatMessage, error) {
	ep := c.Endpoints()
	if ep.ChatService == "" {
		return nil, errors.New("msteamsclient: not authenticated")
	}

	nextURL := fmt.Sprintf(
		"%s/v1/users/ME/conversations/%s/messages?pageSize=%d&view=msnp24Equivalent%%7CsupportsMessageProperties",
		ep.ChatService,
		url.PathEscape(conversationID),
		maxMessagesLimit,
	)

	out := make([]*ChatMessage, 0)

	for pages := 0; pages < maxSincePages && len(out) < maxMessagesLimit && nextURL != ""; pages++ {
		var resp rawMessagesResponse

		err := c.doJSON(ctx, http.MethodGet, nextURL, authSkypeToken, "", nil, &resp)
		if err != nil {
			return nil, fmt.Errorf("msteamsclient: get messages since for %s: %w", conversationID, err)
		}

		if len(resp.Messages) == 0 {
			break
		}

		var reachedSince, hitLimit bool

		out, reachedSince, hitLimit = c.appendMessagesSince(out, resp.Messages, conversationID, since, maxMessagesLimit)
		if reachedSince || hitLimit || resp.Metadata.BackwardLink == "" || resp.Metadata.BackwardLink == nextURL {
			break
		}

		nextURL = resp.Metadata.BackwardLink
	}

	sortMessagesChronologically(out)

	return out, nil
}

func (c *Client) appendMessagesSince(dst []*ChatMessage, raw []rawChatMessage, fallbackConvID string, since int64, limit int) ([]*ChatMessage, bool, bool) {
	reachedSince := false

	for i := range raw {
		rawTS := parseTeamsTimeMillis(raw[i].OriginalArrivalTime, raw[i].ComposeTime)
		if rawTS == 0 {
			rawTS = parseTeamsTimeMillis(raw[i].ID, "")
		}

		// Teams orders /messages pages by version timestamp (which advances on edits
		// and reactions), so an older message modified after since can appear ahead
		// of newer messages and must not terminate pagination early.
		verTS := parseTeamsVersionMillis(raw[i].Version)
		orderTS := max(rawTS, verTS)

		if since > 0 && orderTS > 0 && orderTS <= since {
			reachedSince = true
		}

		msg := c.parseRawChatMessage(&raw[i], fallbackConvID)
		if msg == nil {
			continue
		}

		if msg.CreateAt <= since {
			effectiveTS := max(msg.CreateAt, verTS)
			if since > 0 && effectiveTS > 0 && effectiveTS <= since {
				reachedSince = true
			}

			continue
		}

		if len(dst) >= limit {
			return dst, reachedSince, true
		}

		dst = append(dst, msg)
	}

	return dst, reachedSince, false
}

// GetThreadMessages returns the root post and replies for a thread.
func (c *Client) GetThreadMessages(ctx context.Context, conversationID, rootMessageID string, limit int) ([]*ChatMessage, error) {
	if limit <= 0 {
		limit = defaultMessagesLimit
	}

	rootMessageID = c.cachedThreadRootID(conversationID, rootMessageID)

	if IsTeamsChannel(conversationID) {
		return c.getChannelThreadMessages(ctx, conversationID, rootMessageID, limit)
	}

	msgs, err := c.GetMessages(ctx, conversationID, max(limit, 100))
	if err != nil {
		return nil, err
	}

	out := filterThreadMessages(msgs, rootMessageID)
	if len(out) <= 1 {
		if resolvedRoot := findThreadRootInMessages(msgs, rootMessageID); resolvedRoot != "" {
			return filterThreadMessages(msgs, resolvedRoot), nil
		}
	}

	return out, nil
}

func (c *Client) cachedThreadRootID(conversationID, messageID string) string {
	if key := msgCacheKey(conversationID, messageID); key != "" {
		if cached, ok := c.postCache.Get(key); ok && cached != nil && cached.RootMessageID != "" {
			return cached.RootMessageID
		}
	}

	return messageID
}

func (c *Client) getChannelThreadMessages(ctx context.Context, conversationID, rootMessageID string, limit int) ([]*ChatMessage, error) {
	msgs, err := c.GetMessages(ctx, conversationID+";messageid="+rootMessageID, limit)
	if err == nil && len(msgs) > 0 {
		return msgs, nil
	}

	resolved, getErr := c.GetMessage(ctx, conversationID, rootMessageID)
	if getErr == nil && resolved != nil && resolved.RootMessageID != "" && resolved.RootMessageID != rootMessageID {
		return c.GetMessages(ctx, conversationID+";messageid="+resolved.RootMessageID, limit)
	}

	return msgs, err
}

func findThreadRootInMessages(msgs []*ChatMessage, messageID string) string {
	for _, msg := range msgs {
		if msg.ID == messageID && msg.RootMessageID != "" && msg.RootMessageID != messageID {
			return msg.RootMessageID
		}
	}

	return ""
}

func filterThreadMessages(msgs []*ChatMessage, rootMessageID string) []*ChatMessage {
	out := make([]*ChatMessage, 0)

	for _, msg := range msgs {
		if msg.ID == rootMessageID || msg.RootMessageID == rootMessageID {
			out = append(out, msg)
		}
	}

	return out
}

// GetMessage returns a single message by ID, checking postCache first.
func (c *Client) GetMessage(ctx context.Context, conversationID, messageID string) (*ChatMessage, error) {
	baseConv, _ := splitMessageIDParam(conversationID)
	if key := msgCacheKey(baseConv, messageID); key != "" {
		if cached, ok := c.postCache.Get(key); ok && cached != nil && cached.ConversationID == baseConv {
			cp := *cached

			return &cp, nil
		}
	}

	ep := c.Endpoints()
	if ep.ChatService == "" {
		return nil, errors.New("msteamsclient: not authenticated")
	}

	reqURL := fmt.Sprintf(
		"%s/v1/users/ME/conversations/%s/messages/%s?view=msnp24Equivalent%%7CsupportsMessageProperties",
		ep.ChatService,
		url.PathEscape(conversationID),
		url.PathEscape(messageID),
	)

	var raw rawChatMessage

	err := c.doJSON(ctx, http.MethodGet, reqURL, authSkypeToken, "", nil, &raw)
	if err != nil {
		return nil, fmt.Errorf("msteamsclient: get message %s: %w", messageID, err)
	}

	msg := c.parseRawChatMessage(&raw, conversationID)
	if msg == nil {
		return nil, errors.New("msteamsclient: empty message returned")
	}

	return msg, nil
}

// MarkConversationRead updates the user's consumption horizon for conversationID.
func (c *Client) MarkConversationRead(ctx context.Context, conversationID string, timestamp int64) error {
	ep := c.Endpoints()
	if ep.ChatService == "" {
		return errors.New("msteamsclient: not authenticated")
	}

	if timestamp <= 0 {
		timestamp = time.Now().UnixMilli()
	}

	ts := strconv.FormatInt(timestamp, 10)
	horizon := ts + ";" + ts + ";" + ts

	reqURL := fmt.Sprintf(
		"%s/v1/users/ME/conversations/%s/properties?name=consumptionhorizon",
		ep.ChatService,
		url.PathEscape(conversationID),
	)

	payload := map[string]string{
		"consumptionhorizon": horizon,
	}

	err := c.doJSON(ctx, http.MethodPut, reqURL, authSkypeToken, "", payload, nil)
	if err != nil {
		return fmt.Errorf("msteamsclient: mark read %s: %w", conversationID, err)
	}

	c.Users.mu.Lock()

	c.Users.channelLastViewedAt[conversationID] = timestamp
	if conv, ok := c.Users.conversations[conversationID]; ok {
		conv.LastViewedAt = timestamp
	}

	c.Users.mu.Unlock()

	return nil
}

// SendTyping sends a debounced Control/Typing indicator to conversationID.
func (c *Client) SendTyping(ctx context.Context, conversationID string) error {
	ep := c.Endpoints()
	if ep.ChatService == "" {
		return errors.New("msteamsclient: not authenticated")
	}

	const maxTypingCacheSize = 256

	now := time.Now()

	c.typingLock.Lock()
	if last, ok := c.lastTypingSent[conversationID]; ok && now.Sub(last) < typingDebounceWindow {
		c.typingLock.Unlock()

		return nil
	}

	if len(c.lastTypingSent) >= maxTypingCacheSize {
		for k, ts := range c.lastTypingSent {
			if now.Sub(ts) >= typingDebounceWindow {
				delete(c.lastTypingSent, k)
			}
		}

		if len(c.lastTypingSent) >= maxTypingCacheSize {
			clear(c.lastTypingSent)
		}
	}

	c.lastTypingSent[conversationID] = now
	c.typingLock.Unlock()

	reqURL := fmt.Sprintf("%s/v1/users/ME/conversations/%s/messages", ep.ChatService, url.PathEscape(conversationID))
	payload := map[string]any{
		msgFieldContent:     "",
		msgFieldMessageType: "Control/Typing",
		msgFieldContentType: "Application/Message",
	}

	return c.doJSON(ctx, http.MethodPost, reqURL, authSkypeToken, "", payload, nil)
}

// SearchMessages queries Microsoft Substrate for messages matching query.
func (c *Client) SearchMessages(ctx context.Context, query string, limit int) ([]*ChatMessage, error) {
	ep := c.Endpoints()
	if ep.Substrate == "" {
		return nil, errors.New("msteamsclient: substrate endpoint unavailable")
	}

	if limit <= 0 {
		limit = 25
	}

	payload := map[string]any{
		"EntityRequests": []map[string]any{
			{
				"EntityType": "ChatMessage",
				"Query":      map[string]string{"QueryString": query},
				"From":       0,
				"Size":       limit,
			},
		},
		"Scenario": map[string]string{
			"Name": "Teams.Search",
		},
	}

	var resp substrateSearchResponse

	err := c.doJSON(ctx, http.MethodPost, ep.Substrate+"/search/api/v2/query", authBearerScope, ScopeSubstrate, payload, &resp)
	if err != nil {
		return nil, fmt.Errorf("msteamsclient: search messages: %w", err)
	}

	return flattenSubstrateSearch(&resp, c.FormatFontColor), nil
}

func flattenSubstrateSearch(resp *substrateSearchResponse, formatColor func(rgbHex string) (openDelim, closeDelim string)) []*ChatMessage {
	out := make([]*ChatMessage, 0)

	for _, es := range resp.EntitySets {
		for _, rs := range es.ResultSets {
			for _, r := range rs.Results {
				src := r.Source

				convID := src.ClientThreadID
				if convID == "" {
					convID = src.ThreadID
				}

				if convID == "" || src.MessageID == "" {
					continue
				}

				out = append(out, &ChatMessage{
					ID:             src.MessageID,
					ConversationID: convID,
					FromMRI:        extractMRIFromURL(src.SenderMRI),
					DisplayName:    src.SenderName,
					ContentHTML:    src.Content,
					ContentText:    HTMLToTextWithColor(src.Content, formatColor),
					CreateAt:       parseTeamsTimeMillis(src.DateTimeSent, src.MessageID),
				})
			}
		}
	}

	sortMessagesChronologically(out)

	return out
}

// IsOwnMessageEcho reports whether a message was recently sent by this client.
func (c *Client) IsOwnMessageEcho(clientMsgID, serverMsgID string) bool {
	if clientMsgID != "" && c.sentCache.Contains(clientMsgID) {
		return true
	}

	if serverMsgID != "" && c.sentCache.Contains(serverMsgID) {
		return true
	}

	return false
}

func (c *Client) recordSent(clientMsgID, serverMsgID string) {
	if clientMsgID != "" {
		c.sentCache.Add(clientMsgID, struct{}{})
	}

	if serverMsgID != "" {
		c.sentCache.Add(serverMsgID, struct{}{})
	}
}

// parseRawChatMessage normalizes a raw chatsvc/Trouter message payload.
func (c *Client) parseRawChatMessage(raw *rawChatMessage, fallbackConvID string) *ChatMessage {
	if raw == nil || strings.HasPrefix(raw.MessageType, "Control/") || strings.HasPrefix(raw.MessageType, "ThreadActivity/") {
		return nil
	}

	convID, rootID := splitConversationAndRoot(raw.ConversationID, raw.ConversationLink, fallbackConvID)
	if convID == "" {
		return nil
	}

	if rootID == "" && raw.Content != "" {
		rootID = ExtractReplyParentID(raw.Content)
	}

	// A channel root post may carry ;messageid=<its own ID>; clear self-parent.
	if rootID == raw.ID {
		rootID = ""
	}

	fromMRI := extractMRIFromURL(raw.From)
	if fromMRI != "" && raw.IMDisplayName != "" {
		c.CacheUser(&User{MRI: fromMRI, DisplayName: raw.IMDisplayName})
	}

	text := raw.Content
	if strings.EqualFold(raw.MessageType, msgTypeRichTextHTML) || strings.ContainsRune(raw.Content, '<') {
		text = HTMLToTextWithColor(raw.Content, c.FormatFontColor)
	}

	emotions := parseRawEmotions(raw.Properties.Emotions, raw.Emotions)
	htmlAtts := extractHTMLImageAttachments(raw.Content)

	c.traceMessageAttachments(raw.ID, raw.Properties.Files, htmlAtts)

	createAt := parseTeamsTimeMillis(raw.ComposeTime, raw.OriginalArrivalTime)
	if createAt == 0 {
		createAt = parseTeamsTimeMillis(raw.ID, "")
	}

	msg := &ChatMessage{
		ID:              raw.ID,
		ClientMessageID: raw.ClientMessageID,
		ConversationID:  convID,
		RootMessageID:   rootID,
		FromMRI:         fromMRI,
		DisplayName:     raw.IMDisplayName,
		MessageType:     raw.MessageType,
		ContentType:     raw.ContentType,
		ContentHTML:     raw.Content,
		ContentText:     text,
		CreateAt:        createAt,
		EditAt:          parseRawMillis(raw.Properties.EditTime),
		DeleteAt:        parseRawMillis(raw.Properties.DeleteTime),
		Version:         parseRawString(raw.Version),
		Mentions:        parseRawMentions(raw.Properties.Mentions),
		Attachments:     mergeAttachments(parseRawFiles(raw.Properties.Files), htmlAtts),
		Emotions:        emotions,
	}

	c.cacheParsedMessage(msg)

	return msg
}

func msgCacheKey(convID, msgID string) string {
	baseConv, _ := splitMessageIDParam(convID)
	if baseConv == "" || msgID == "" {
		return ""
	}

	return baseConv + "\x00" + msgID
}

func (c *Client) cacheParsedMessage(msg *ChatMessage) {
	key := msgCacheKey(msg.ConversationID, msg.ID)
	if key == "" {
		return
	}

	if msg.DeleteAt > 0 {
		c.postCache.Remove(key)
		c.emotionCache.Remove(key)

		return
	}

	cp := *msg
	c.postCache.Add(key, &cp)

	if len(msg.Emotions) > 0 {
		c.emotionCache.Add(key, msg.Emotions)
	}
}

func splitConversationAndRoot(convID, convLink, fallback string) (string, string) {
	raw := convID
	if raw == "" && convLink != "" {
		if idx := strings.LastIndex(convLink, "/conversations/"); idx >= 0 {
			rest := convLink[idx+len("/conversations/"):]
			rest, _, _ = strings.Cut(rest, "/")
			rest, _, _ = strings.Cut(rest, "?")

			unescaped, err := url.PathUnescape(rest)
			if err == nil {
				raw = unescaped
			} else {
				raw = rest
			}
		}
	}

	if raw == "" {
		raw = fallback
	}

	baseConv, rootID := splitMessageIDParam(raw)
	if rootID == "" && convLink != "" {
		if _, linkRoot := splitMessageIDParam(convLink); linkRoot != "" {
			rootID = linkRoot
		}
	}

	return baseConv, rootID
}

func splitMessageIDParam(s string) (string, string) {
	before, after, found := strings.Cut(s, ";messageid=")
	if !found {
		return s, ""
	}

	rootID, _, _ := strings.Cut(after, "/")
	rootID, _, _ = strings.Cut(rootID, "?")
	rootID, _, _ = strings.Cut(rootID, ";")

	return before, rootID
}

func extractMRIFromURL(raw string) string {
	if raw == "" {
		return ""
	}

	if idx := strings.LastIndex(raw, "/contacts/"); idx >= 0 {
		mri := raw[idx+len("/contacts/"):]
		mri, _, _ = strings.Cut(mri, "?")

		unescaped, err := url.PathUnescape(mri)
		if err == nil {
			return unescaped
		}

		return mri
	}

	return raw
}

func parseTeamsTimeMillis(primary, fallback string) int64 {
	for _, s := range []string{primary, fallback} {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}

		ms, err := strconv.ParseInt(s, 10, 64)
		if err == nil && ms > 0 {
			return ms
		}

		t, err := time.Parse(time.RFC3339Nano, s)
		if err == nil {
			return t.UnixMilli()
		}

		t, err = time.Parse(time.RFC3339, s)
		if err == nil {
			return t.UnixMilli()
		}
	}

	return 0
}

func parseRawString(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}

	if trimmed[0] == '"' {
		var s string

		err := json.Unmarshal(trimmed, &s)
		if err == nil {
			return s
		}
	}

	return string(trimmed)
}

func parseRawMillis(raw json.RawMessage) int64 {
	s := strings.TrimSpace(parseRawString(raw))
	if s == "" {
		return 0
	}

	ms, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}

	return ms
}

func decodeRawEmotions(raw json.RawMessage) []rawEmotion {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}

	if trimmed[0] == '"' {
		var unquoted string

		err := json.Unmarshal(trimmed, &unquoted)
		if err != nil {
			return nil
		}

		trimmed = bytes.TrimSpace([]byte(unquoted))
	}

	var list []rawEmotion

	err := json.Unmarshal(trimmed, &list)
	if err != nil {
		return nil
	}

	return list
}

func parseRawEmotions(propRaw json.RawMessage, topEmotions []rawEmotion) map[string][]ReactionUser {
	src := decodeRawEmotions(propRaw)
	if len(src) == 0 {
		src = topEmotions
	}

	if len(src) == 0 {
		return nil
	}

	out := make(map[string][]ReactionUser, len(src))
	for _, em := range src {
		if em.Key == "" || len(em.Users) == 0 {
			continue
		}

		users := make([]ReactionUser, 0, len(em.Users))
		for _, u := range em.Users {
			mri := extractMRIFromURL(u.MRI)
			if mri == "" {
				continue
			}

			users = append(users, ReactionUser{
				MRI:  mri,
				Time: u.Time,
			})
		}

		if len(users) > 0 {
			out[em.Key] = users
		}
	}

	return out
}

func parseRawMentions(raw json.RawMessage) []Mention {
	if len(raw) == 0 {
		return nil
	}

	data := raw

	var encoded string
	if json.Unmarshal(raw, &encoded) == nil {
		if encoded == "" {
			return nil
		}

		data = []byte(encoded)
	}

	var parsed []rawMention

	err := json.Unmarshal(data, &parsed)
	if err != nil || len(parsed) == 0 {
		return nil
	}

	out := make([]Mention, 0, len(parsed))
	for _, m := range parsed {
		mri := m.MRI
		if mri == "" {
			mri = m.Mentioned.User.ID
		}

		displayName := m.DisplayName
		if displayName == "" {
			displayName = m.MentionText
		}

		if displayName == "" {
			displayName = m.Mentioned.User.DisplayName
		}

		mtype := m.MentionType
		if mtype == "" {
			mtype = m.Mentioned.User.UserType
		}

		if mri == "" && displayName == "" {
			continue
		}

		out = append(out, Mention{
			MRI:         mri,
			DisplayName: displayName,
			Type:        mtype,
		})
	}

	return out
}

const maxTraceAttachmentLogLen = 4096

func (c *Client) traceMessageAttachments(msgID, rawFiles string, htmlAtts []Attachment) {
	if c.rootLogger == nil || !c.rootLogger.IsLevelEnabled(logrus.TraceLevel) {
		return
	}

	if rawFiles != "" {
		if c.redactLevel() >= redactLevelContent {
			c.logger.Tracef("Message %s properties.files: %s", msgID, redactPayloadBytes(len(rawFiles)))
		} else {
			logged := rawFiles
			if len(logged) > maxTraceAttachmentLogLen {
				logged = logged[:maxTraceAttachmentLogLen] + "..."
			}

			c.logger.Tracef("Message %s properties.files: %s", msgID, logged)
		}
	}

	for _, att := range htmlAtts {
		c.logger.Tracef("Message %s inline HTML image: id=%q name=%q mime=%q %dx%d url=%s",
			msgID, att.ID, c.redactContent(att.Name), att.ContentType, att.Width, att.Height, c.redactContent(att.URL))
	}
}

func parseRawFiles(raw string) []Attachment {
	if raw == "" {
		return nil
	}

	var parsed []rawFileAttachment

	err := json.Unmarshal([]byte(raw), &parsed)
	if err != nil || len(parsed) == 0 {
		return nil
	}

	out := make([]Attachment, 0, len(parsed))
	for _, f := range parsed {
		link := f.ObjectURL
		if link == "" {
			link = f.FileInfo.FileURL
		}

		name := f.Title
		if name == "" {
			name = f.FileName
		}

		if link == "" && name == "" {
			continue
		}

		size := firstPositiveInt64(f.FileSize, f.Size, f.FileInfo.FileSize, f.FileInfo.Size)
		width, height := firstPositiveDimPair(
			[2]int{f.Width, f.Height},
			[2]int{f.FilePreview.Width, f.FilePreview.Height},
			[2]int{f.FilePreview.PreviewWidth, f.FilePreview.PreviewHeight},
		)

		out = append(out, Attachment{
			ID:          f.ID,
			Name:        name,
			ContentType: f.FileType,
			URL:         sanitizeAttachmentURL(link),
			Size:        size,
			Width:       width,
			Height:      height,
		})
	}

	return out
}

func firstPositiveDimPair(pairs ...[2]int) (int, int) {
	for _, p := range pairs {
		if p[0] > 0 && p[1] > 0 {
			return p[0], p[1]
		}
	}

	return 0, 0
}

func firstPositiveInt64(vals ...int64) int64 {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}

	return 0
}

func mergeAttachments(base, extra []Attachment) []Attachment {
	if len(extra) == 0 {
		return base
	}

	out := slices.Clone(base)

	for _, att := range extra {
		if idx := findMatchingAttachment(out, att); idx >= 0 {
			mergeAttachmentMeta(&out[idx], att)

			continue
		}

		out = append(out, att)
	}

	return out
}

func findMatchingAttachment(list []Attachment, target Attachment) int {
	for i := range list {
		if target.ID != "" && list[i].ID == target.ID {
			return i
		}

		if target.URL != "" && list[i].URL == target.URL {
			return i
		}
	}

	return -1
}

func mergeAttachmentMeta(dst *Attachment, src Attachment) {
	if dst.Name == "" {
		dst.Name = src.Name
	}

	if dst.ContentType == "" {
		dst.ContentType = src.ContentType
	}

	if dst.Size <= 0 && src.Size > 0 {
		dst.Size = src.Size
	}

	if (dst.Width <= 0 || dst.Height <= 0) && src.Width > 0 && src.Height > 0 {
		dst.Width = src.Width
		dst.Height = src.Height
	}
}

func sanitizeAttachmentURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return strings.ReplaceAll(trimmed, " ", "%20")
	}

	return u.String()
}

func firstLineSnippet(text string, maxLen int) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	if maxLen <= 0 || len(line) <= maxLen {
		return line
	}

	cut := 0

	for i := range line {
		if i > maxLen {
			break
		}

		cut = i
	}

	if cut == 0 {
		return line
	}

	return line[:cut] + "..."
}
