package matrix

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/utils"
	"github.com/matterbridge/matrixclient"
)

func (m *Matrix) formatSuffix(kind utils.ActionSuffixKind) string {
	return utils.FormatActionSuffix(kind, m.cfg.Matrix().Formatter.Unicode)
}

// shortText returns the start of the first line, enough to recognize a message when it is
// deleted or pinned, without holding whole messages in memory.
func (m *Matrix) shortText(text string) string {
	// Replies start with the quoted parent as plaintext fallback.
	text = event.TrimReplyFallbackText(text)

	text, rest, multiline := strings.Cut(text, "\n")
	if text == "" {
		return ""
	}

	truncated := multiline && strings.TrimSpace(rest) != ""

	// A summary of ShortenRepliesTo characters needs at most 4 bytes per character.
	limit := msgTextMaxBytes
	if n := m.cfg.Matrix().ShortenRepliesTo; n > 0 {
		limit = min(n*4, msgTextMaxBytes)
	}

	if len(text) > limit {
		text = strings.ToValidUTF8(text[:limit], "")
		truncated = true
	}

	// Detach from the backing array of the whole message.
	text = strings.Clone(text)

	if truncated {
		if m.cfg.Matrix().Formatter.Unicode {
			text += "…"
		} else {
			text += "..."
		}
	}

	return text
}

// cacheText replaces the cached text of a message, for live messages and edits.
func (m *Matrix) cacheText(eventID id.EventID, text string) {
	text = m.shortText(text)
	if text == "" {
		m.msgTextCache.Remove(eventID)

		return
	}

	m.msgTextCache.Add(eventID, text)
}

// cacheTextIfAbsent keeps an existing entry, as fetched history may predate an edit.
// ContainsOrAdd is atomic, unlike a separate presence check.
func (m *Matrix) cacheTextIfAbsent(eventID id.EventID, text string) {
	text = m.shortText(text)
	if text != "" {
		m.msgTextCache.ContainsOrAdd(eventID, text)
	}
}

// allowPinFetch bounds the lookups for pins, which are delivered one by one from the sync
// goroutine, so that a bulk pin change cannot stall the sync on a slow homeserver.
func (m *Matrix) allowPinFetch() bool {
	m.pinFetchMu.Lock()
	defer m.pinFetchMu.Unlock()

	now := time.Now()
	if now.Sub(m.pinFetchStart) > pinFetchWindow {
		m.pinFetchStart = now
		m.pinFetchCount = 0
	}

	if m.pinFetchCount >= pinFetchMax {
		return false
	}

	m.pinFetchCount++

	return true
}

// cachedSummary returns the cached text of a message, shortened for display.
func (m *Matrix) cachedSummary(text string) string {
	if text == "" {
		return ""
	}

	return m.formatSummary(text, m.cfg.Matrix().ShortenRepliesTo, "")
}

// OnEdit implements matrixclient.EditHandler.
func (m *Matrix) OnEdit(e *matrixclient.Edit) {
	m.enqueueEvent(e)
}

func (m *Matrix) handleEdit(e *matrixclient.Edit, direct bool, peer id.UserID) {
	ghost := m.createUser(e.Sender)
	if ghost == nil {
		return
	}

	// Cached before the echo check, as edits sent from IRC must update the text too.
	m.editMu.Lock()
	m.cacheText(e.TargetID, e.Text)
	m.editEventIDs.Add(e.EventID, e.TargetID)
	m.latestEditIDs.Add(e.TargetID, e.EventID)
	m.editMu.Unlock()

	// Replies to the edited message must show the new text.
	m.msgParentCache.Remove(e.TargetID)
	m.msgRoomCache.Add(e.TargetID, e.RoomID)

	parentID := m.resolveThreadRoot(m.ctx, e.RoomID, e.TargetID)
	if parentID == e.TargetID {
		parentID = ""
	}

	mxCfg := m.cfg.Matrix()

	if ghost.Me && mxCfg.DisableShowOwnModified {
		return
	}

	text := applyMatrixFontColors(e.Text, e.FormattedBody, mxCfg.Formatter)

	if !mxCfg.HideReplies && parentID != "" {
		logExcluded := m.shouldSuppressRoomDebug(e.Sender, ghost, direct, e.RoomID)

		message, err := m.addParentMsg(m.ctx, e.RoomID, parentID, text, mxCfg.ShortenRepliesTo, "@", logExcluded)
		if err != nil {
			logger.Errorf("Unable to get parent post for %s: %s", e.TargetID, m.redactErr(err))
		} else {
			text = message
		}
	}

	text = utils.AppendMessageSuffix(text, m.formatSuffix(utils.SuffixEdited))

	m.sendText(ghost, e.RoomID, direct, peer, e.TargetID, parentID, text, "post_edited", m.messageType(e.Text), e.Timestamp)
}

// OnRedaction implements matrixclient.RedactionHandler.
func (m *Matrix) OnRedaction(r *matrixclient.Redaction) {
	m.enqueueEvent(r)
}

//nolint:funlen,gocyclo
func (m *Matrix) handleRedaction(r *matrixclient.Redaction, direct bool, peer id.UserID) {
	if meta, ok := m.reactionMetaCache.Get(r.TargetID); ok {
		m.handleReactionRemove(r, direct, peer, meta)

		return
	}

	// Redactions of other events, such as topics or pins, are not deleted messages.
	if r.TargetType.Type != "" && r.TargetType != event.EventMessage && r.TargetType != event.EventEncrypted {
		return
	}

	// An edit is a message event too, but redacting it leaves the original message in place.
	// IsEdit is best effort, as homeservers usually prune the relation from a redacted event,
	// so the edits seen by OnEdit are tracked as well.
	m.editMu.Lock()

	target, tracked := m.editEventIDs.Get(r.TargetID)
	if tracked || r.IsEdit {
		// Only the text of the latest edit is cached, an older edit being removed leaves it valid.
		if latest, _ := m.latestEditIDs.Get(target); tracked && latest == r.TargetID {
			m.msgTextCache.Remove(target)
			m.latestEditIDs.Remove(target)
		}

		m.editEventIDs.Remove(r.TargetID)
		m.editMu.Unlock()

		return
	}

	// Redacting the root event invalidates any tracked latest edit so
	// fetchEventWithBody cannot resurrect deleted edited text via the edit event.
	// Keep editEventIDs intact so later redactions of edit events stay suppressed.
	if m.latestEditIDs != nil {
		m.latestEditIDs.Remove(r.TargetID)
	}

	m.editMu.Unlock()

	text, hasText := m.msgTextCache.Get(r.TargetID)
	// Evicted before any early return, so echoes of our own deletions do not leave stale
	// cached reply/summary/LASTSENT entries behind.
	m.msgTextCache.Remove(r.TargetID)
	m.msgParentCache.Remove(r.TargetID)

	if m.msgLastSentCache != nil {
		m.msgLastSentCache.Remove(r.TargetID.String())
	}

	m.attachmentStore().RevokeMessage(r.TargetID.String())

	_, inRoomCache := m.msgRoomCache.Get(r.TargetID)

	// An unknown type, as the lookup failed, must not report a removed reaction as a deleted message.
	if r.TargetType.Type == "" && !inRoomCache && !hasText {
		return
	}

	ghost := m.createUser(r.Sender)
	if ghost == nil {
		return
	}

	parentID := m.resolveThreadRoot(m.ctx, r.RoomID, r.TargetID)
	if parentID == r.TargetID {
		parentID = ""
	}

	summary := m.cachedSummary(text)
	mxCfg := m.cfg.Matrix()

	if ghost.Me && mxCfg.DisableShowOwnModified {
		return
	}

	if !mxCfg.HideReplies && parentID != "" {
		logExcluded := m.shouldSuppressRoomDebug(r.Sender, ghost, direct, r.RoomID)

		message, err := m.addParentMsg(m.ctx, r.RoomID, parentID, summary, mxCfg.ShortenRepliesTo, "@", logExcluded)
		if err != nil {
			logger.Errorf("Unable to get parent post for %s: %s", r.TargetID, m.redactErr(err))
		} else {
			summary = message
		}
	}

	summary = utils.AppendMessageSuffix(summary, m.formatSuffix(utils.SuffixDeleted))

	m.sendText(ghost, r.RoomID, direct, peer, r.TargetID, parentID, summary, "post_deleted", m.messageType(text), r.Timestamp)
}

func (m *Matrix) handleReactionRemove(r *matrixclient.Redaction, direct bool, peer id.UserID, meta reactionMeta) {
	m.reactionMetaCache.Remove(r.TargetID)

	cacheKey := meta.parentID.String() + "\x00" + meta.key
	if cachedID, ok := m.reactionCache.Get(cacheKey); ok && cachedID == r.TargetID {
		m.reactionCache.Remove(cacheKey)
	}

	ghost := m.createUser(r.Sender)
	if ghost == nil || (ghost.Me && !m.cfg.Matrix().ShowOwnReactions) {
		return
	}

	rc, ok := m.buildReactionContext(r.Sender, ghost, r.RoomID, meta.parentID, direct, peer)
	if !ok {
		return
	}

	m.sendEvent(&bridge.Event{
		Type: "reaction_remove",
		Data: &bridge.ReactionRemoveEvent{
			ChannelID:   r.RoomID.String(),
			MessageID:   string(meta.parentID),
			Receiver:    rc.receiver,
			Sender:      ghost,
			Reaction:    meta.key,
			ChannelType: rc.channelType,
			ParentUser:  rc.parentUser,
			Message:     rc.text,
			ParentID:    rc.threadParentID.String(),
		},
	})
}

func extractEventBody(ev *event.Event) string {
	if ev == nil {
		return ""
	}

	if newContent, ok := ev.Content.Raw["m.new_content"].(map[string]any); ok {
		if body, ok := newContent["body"].(string); ok && body != "" {
			return event.TrimReplyFallbackText(body)
		}
	}

	body, _ := ev.Content.Raw["body"].(string)

	return event.TrimReplyFallbackText(body)
}

// fetchEventWithBody fetches eventID (or its latest tracked edit) and extracts its body.
func (m *Matrix) fetchEventWithBody(ctx context.Context, roomID id.RoomID, eventID id.EventID) (*event.Event, string, error) {
	var (
		latestEditID id.EventID
		hasEdit      bool
	)

	if m.latestEditIDs != nil {
		m.editMu.Lock()
		latestEditID, hasEdit = m.latestEditIDs.Get(eventID)
		m.editMu.Unlock()
	}

	if hasEdit && latestEditID != "" {
		ev, err := m.mc.Event(ctx, roomID, latestEditID)
		if err == nil {
			body := extractEventBody(ev)
			if body != "" {
				return ev, body, nil
			}
		}
	}

	ev, err := m.mc.Event(ctx, roomID, eventID)
	if err != nil {
		return nil, "", err
	}

	return ev, extractEventBody(ev), nil
}

// fetchText looks up the full text of a message for pin notifications and seeds the
// short-text cache if absent. It returns ("", false) when the lookup fails or the
// event cannot be decrypted (allowing callers to fall back to the cached summary),
// and ("", true) when the event is redacted so callers suppress cache fallback.
func (m *Matrix) fetchText(roomID id.RoomID, eventID id.EventID, logExcluded bool) (string, bool) {
	if m.mc == nil || !m.allowPinFetch() {
		return "", false
	}

	ctx, cancel := context.WithTimeout(m.ctx, fetchTextTimeout)
	defer cancel()

	// Undecryptable events leave no plaintext body to show.
	resp, body, err := m.fetchEventWithBody(ctx, roomID, eventID)
	if err != nil {
		if !logExcluded {
			logger.Debugf("Unable to get post %s for pin: %s", eventID, m.redactErr(err))
		}

		return "", false
	}

	redacted := resp != nil && resp.Unsigned.RedactedBecause != nil
	if !redacted {
		m.cacheTextIfAbsent(eventID, body)
	}

	return body, redacted
}

// OnPin implements matrixclient.PinHandler.
func (m *Matrix) OnPin(p *matrixclient.PinChange) {
	m.enqueueEvent(p)
}

func (m *Matrix) handlePin(p *matrixclient.PinChange, direct bool, peer id.UserID) {
	ghost := m.createUser(p.Sender)
	if ghost == nil {
		return
	}

	logExcluded := m.shouldSuppressRoomDebug(p.Sender, ghost, direct, p.RoomID)

	text, redacted := m.fetchText(p.RoomID, p.EventID, logExcluded)
	rawText := text

	if text == "" && !redacted {
		cached, _ := m.msgTextCache.Get(p.EventID)
		rawText = cached
		text = m.cachedSummary(cached)
	} else {
		text = strings.TrimRight(text, "\n")
	}

	parentID := m.resolveThreadRoot(m.ctx, p.RoomID, p.EventID)
	if parentID == p.EventID {
		parentID = ""
	}

	mxCfg := m.cfg.Matrix()
	if !mxCfg.HideReplies && parentID != "" {
		message, err := m.addParentMsg(m.ctx, p.RoomID, parentID, text, mxCfg.ShortenRepliesTo, "@", logExcluded)
		if err != nil {
			logger.Errorf("Unable to get parent post for %s: %s", p.EventID, m.redactErr(err))
		} else {
			text = message
		}
	}

	kind := utils.SuffixUnpinned
	if p.Pinned {
		kind = utils.SuffixPinned
	}

	text = utils.AppendMessageSuffix(text, m.formatSuffix(kind))

	m.msgRoomCache.Add(p.EventID, p.RoomID)
	m.sendText(ghost, p.RoomID, direct, peer, p.EventID, parentID, text, "post_edited", m.messageType(rawText), p.Timestamp)
}

// OnTyping implements matrixclient.TypingHandler.
func (m *Matrix) OnTyping(t *matrixclient.Typing) {
	m.enqueueEvent(t)
}

// OnPresence implements matrixclient.PresenceHandler.
func (m *Matrix) OnPresence(p *matrixclient.PresenceChange) {
	m.enqueueEvent(p)
}

// OnUserUpdate implements matrixclient.UserUpdateHandler.
func (m *Matrix) OnUserUpdate(u *matrixclient.UserUpdate) {
	if u == nil || u.UserID == "" {
		return
	}

	m.enqueueEvent(u)
}

func (m *Matrix) evictUserCaches(userID id.UserID, oldDisplayName string) {
	if m.userInfoCache != nil {
		prev, ok := m.userInfoCache.Get(userID)
		m.userInfoCache.Remove(userID)

		if ok {
			m.removeResolveAlias(prev.displayName)
			m.removeResolveAlias(prev.realName)
		}
	}

	m.removeResolveAlias(oldDisplayName)
}

func (m *Matrix) removeResolveAlias(name string) {
	if m.userResolveCache != nil && name != "" {
		m.userResolveCache.Remove(strings.ToLower(name))
	}
}

func (m *Matrix) handleUserUpdate(u *matrixclient.UserUpdate) {
	if u == nil || u.UserID == "" {
		return
	}

	m.evictUserCaches(u.UserID, u.OldDisplayName)

	info := m.createUser(u.UserID)
	if info == nil {
		return
	}

	m.sendEvent(&bridge.Event{
		Type: "user_updated",
		Data: &bridge.UserUpdateEvent{
			User: info,
		},
	})
}

func (m *Matrix) handleTyping(t *matrixclient.Typing, direct bool) {
	channelType := ""
	if direct {
		channelType = "D"
	}

	me := m.GetMe()

	for _, userID := range t.Users {
		ghost := m.createUser(userID)
		if ghost == nil {
			continue
		}

		m.sendEvent(&bridge.Event{
			Type: "typing",
			Data: &bridge.TypingEvent{
				ChannelID:   t.RoomID.String(),
				ChannelType: channelType,
				Receiver:    me,
				Sender:      ghost,
			},
		})
	}
}

// OnTopic implements matrixclient.TopicHandler.
func (m *Matrix) OnTopic(t *matrixclient.TopicChange) {
	m.enqueueEvent(t)
}

func (m *Matrix) handleTopic(t *matrixclient.TopicChange, direct bool, peer id.UserID) {
	ghost := m.createUser(t.Sender)
	if ghost == nil {
		return
	}

	if direct {
		receiver := m.dmReceiver(ghost, true, peer)
		if receiver == nil {
			return
		}

		topicText := "\x01ACTION updated topic to: " + t.Topic + "\x01"
		if t.Topic == "" {
			topicText = "\x01ACTION cleared topic\x01"
		}

		m.sendEvent(&bridge.Event{
			Type: "direct_message", //nolint:goconst
			Data: &bridge.DirectMessageEvent{
				Text:      topicText,
				ChannelID: t.RoomID.String(),
				Sender:    ghost,
				Receiver:  receiver,
				Event:     "dm_topic",
				CreateAt:  t.Timestamp,
			},
		})
	}

	m.sendEvent(&bridge.Event{
		Type: "channel_topic",
		Data: &bridge.ChannelTopicEvent{
			Text:      t.Topic,
			ChannelID: t.RoomID.String(),
			UserID:    ghost.User,
		},
	})
}

// OnRoomName implements matrixclient.RoomNameHandler.
func (m *Matrix) OnRoomName(r *matrixclient.RoomRename) {
	// Queued directly, without coalescing via queueRoomUpdate, so a drop or restore
	// stays in sync order after messages synced ahead of it.
	m.enqueueEvent(newRoomUpdate(r.RoomID, r.Name, r.DisplayName, r.Kind))
}

// onRoomNameResolved is the matrixclient.WithRoomNameResolved callback, which
// must not block.
func (m *Matrix) onRoomNameResolved(roomID id.RoomID, name string) {
	m.nameResolveTried.Delete(roomID)
	m.queueRoomUpdate(roomID, name, "", matrixclient.RoomRenamed)
}

func newRoomUpdate(roomID id.RoomID, name, displayName string, kind matrixclient.RoomRenameKind) *roomUpdate {
	name = strings.TrimPrefix(name, "#")
	if displayName == "" {
		displayName = name
	}

	return &roomUpdate{
		kind: kind,
		ev: &bridge.ChannelUpdateEvent{
			ChannelID:   roomID.String(),
			Name:        name,
			DisplayName: displayName,
		},
	}
}

// queueRoomUpdate hands a rename to roomUpdateLoop. matrixclient serializes its
// callbacks, so queueing in call order and keeping only the newest name of
// consecutive renames of a room stops a stale name from being applied last.
// Drops and restores are never merged, the IRC side has to see each transition
// in order to part, unlink and recreate the channel. It never blocks.
func (m *Matrix) queueRoomUpdate(roomID id.RoomID, name, displayName string, kind matrixclient.RoomRenameKind) {
	update := newRoomUpdate(roomID, name, displayName, kind)

	m.roomUpdateMu.Lock()

	merged := false

	if kind == matrixclient.RoomRenamed {
		for i, queued := range slices.Backward(m.roomUpdates) {
			if queued.ev.ChannelID != update.ev.ChannelID {
				continue
			}

			if queued.kind == matrixclient.RoomRenamed {
				m.roomUpdates[i] = update
				merged = true
			}

			break
		}
	}

	if !merged {
		m.roomUpdates = append(m.roomUpdates, update)
	}

	m.roomUpdateMu.Unlock()

	select {
	case m.roomUpdateWake <- struct{}{}:
	default:
	}
}

// roomUpdateLoop forwards coalesced background renames to eventLoop until ctx is done.
func (m *Matrix) roomUpdateLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.roomUpdateWake:
		}

		for {
			m.roomUpdateMu.Lock()

			if len(m.roomUpdates) == 0 {
				m.roomUpdateMu.Unlock()

				break
			}

			update := m.roomUpdates[0]
			m.roomUpdates[0] = nil
			m.roomUpdates = m.roomUpdates[1:]
			m.roomUpdateMu.Unlock()

			m.enqueueEvent(update)
		}
	}
}

// sendRoomUpdate dispatches on the kind captured by matrixclient, not on the live
// DM state, which may have changed again since the update was queued.
func (m *Matrix) sendRoomUpdate(ctx context.Context, update *roomUpdate) {
	ev := update.ev

	switch update.kind {
	case matrixclient.RoomDropped:
		m.sendEventCtx(ctx, &bridge.Event{
			Type: "channel_delete",
			Data: &bridge.ChannelDeleteEvent{ChannelID: ev.ChannelID},
		})
	case matrixclient.RoomRestored:
		// Created with the name of the transition even if the room is a DM again by now: the
		// messages synced in between are for this channel, and the drop queued behind this
		// one removes it again. The live name is a raw room ID then.
		name := ""
		if ev.Name != "" {
			name = "#" + ev.Name
		}

		info, err := m.GetChannel(ctx, ev.ChannelID)

		switch {
		case err != nil:
		case !info.DM:
			name = "#" + info.Name
		case name == "":
			return
		}

		m.sendEventCtx(ctx, &bridge.Event{
			Type: "channel_create",
			Data: &bridge.ChannelCreateEvent{ChannelID: ev.ChannelID, Name: name},
		})
	case matrixclient.RoomRenamed:
		// The name may have been given a suffix to keep it unique.
		info, err := m.GetChannel(ctx, ev.ChannelID)
		if err == nil && !info.DM {
			ev.Name = info.Name
		}

		m.sendEventCtx(ctx, &bridge.Event{Type: "channel_update", Data: ev})
	}
}

// OnInvite implements matrixclient.InviteHandler.
func (m *Matrix) OnInvite(invite *matrixclient.Invitation) {
	m.enqueueEvent(invite)
}

// sendInvite reports an invitation to the IRC layer. Joining the room by its
// ID accepts it, so the ID is always sent, also when a name or alias is known.
func (m *Matrix) sendInvite(invite *matrixclient.Invitation) {
	inviter := m.createUser(invite.Sender)
	if inviter == nil {
		return
	}

	m.sendEvent(&bridge.Event{
		Type: "channel_invite",
		Data: &bridge.ChannelInviteEvent{
			Inviter:   inviter,
			ChannelID: invite.RoomID.String(),
			Name:      invite.Name,
			Alias:     invite.Alias.String(),
			Reason:    invite.Reason,
			Direct:    invite.Direct,
		},
	})
}

// OnMember implements matrixclient.MemberHandler.
func (m *Matrix) OnMember(c *matrixclient.MemberChange) {
	if c.UserID == m.mc.UserID() && c.Membership != event.MembershipJoin {
		m.forgetRoom(c.RoomID)
	}

	// Decided here, as the room may have turned into a channel or a DM by the time the
	// event is handled. Multi-user Group DMs keep channel member join/leave events.
	if m.isOneToOneDM(c.RoomID) {
		return
	}

	m.enqueueEvent(c)
}

func (m *Matrix) handleMember(c *matrixclient.MemberChange) {
	target := m.createUser(c.UserID)
	actor := m.createUser(c.Sender)

	if target == nil || actor == nil {
		return
	}

	ts := c.Timestamp
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}

	switch c.Membership {
	case event.MembershipJoin:
		m.sendEvent(&bridge.Event{
			Type: "channel_add",
			Data: &bridge.ChannelAddEvent{
				Adder:     actor,
				Added:     []*bridge.UserInfo{target},
				ChannelID: c.RoomID.String(),
				CreateAt:  ts,
			},
		})
	case event.MembershipLeave, event.MembershipBan:
		m.sendEvent(&bridge.Event{
			Type: "channel_remove",
			Data: &bridge.ChannelRemoveEvent{
				Remover:   actor,
				Removed:   []*bridge.UserInfo{target},
				ChannelID: c.RoomID.String(),
				Text:      c.Reason,
				CreateAt:  ts,
			},
		})
	}
}

// sendText emits a direct or channel message event. DMs are always shown as
// coming from the other side, as handled by the IRC layer.
func (m *Matrix) sendText(ghost *bridge.UserInfo, roomID id.RoomID, direct bool, peer id.UserID, eventID, parentID id.EventID, text, eventType, messageType string, ts int64) {
	if direct {
		receiver := m.dmReceiver(ghost, true, peer)
		if receiver == nil {
			return
		}

		m.sendEvent(&bridge.Event{
			Type: "direct_message",
			Data: &bridge.DirectMessageEvent{
				Text:      text,
				ChannelID: roomID.String(),
				Sender:    ghost,
				Receiver:  receiver,
				MessageID: eventID.String(),
				Event:     eventType,
				ParentID:  parentID.String(),
				CreateAt:  ts,
			},
		})

		return
	}

	m.sendEvent(&bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			Text:        text,
			ChannelID:   roomID.String(),
			Sender:      ghost,
			ChannelType: "P",
			MessageType: messageType,
			MessageID:   eventID.String(),
			Event:       eventType,
			ParentID:    parentID.String(),
			CreateAt:    ts,
		},
	})
}

// fileFromMessage returns the attachment of a media message, nil for text.
func (m *Matrix) fileFromMessage(msg *matrixclient.Message) *bridge.File {
	mxc := msg.URL
	note := ""

	var encFile *event.EncryptedFileInfo

	if mxc == "" && msg.File != nil {
		mxc = msg.File.URL
		encFile = msg.File
		note = m.formatSuffix(utils.SuffixEncrypted)
	}

	if mxc == "" {
		return nil
	}

	name := msg.FileName
	if name == "" {
		name = msg.Text
	}

	var (
		size     int64
		width    int
		height   int
		mimeType string
	)

	if msg.Info != nil {
		size = int64(msg.Info.Size)
		width = msg.Info.Width
		height = msg.Info.Height
		mimeType = msg.Info.MimeType
	}

	fileURL := m.registerAttachment(msg.EventID, name, mimeType, width, height, size, mxc, encFile)

	return &bridge.File{
		Name:     name + note,
		URL:      fileURL,
		Size:     size,
		MimeType: mimeType,
		Width:    width,
		Height:   height,
	}
}

// hasCaption reports whether the text of a media message is more than the file name.
func hasCaption(msg *matrixclient.Message) bool {
	return msg.FileName != "" && msg.FileName != msg.Text
}

// msgToEvent converts a fetched message for scrollback, replay, threads and search.
func (m *Matrix) msgToEvent(msg *matrixclient.Message, eventType string) *bridge.Event {
	ghost := m.createUser(msg.Sender)
	if ghost == nil {
		return nil
	}

	m.msgRoomCache.Add(msg.EventID, msg.RoomID)
	m.cacheTextIfAbsent(msg.EventID, msg.Text)

	text := m.formatFetchedText(msg)

	var files []*bridge.File

	if f := m.fileFromMessage(msg); f != nil {
		files = append(files, f)

		if !hasCaption(msg) {
			text = ""
		}
	}

	if len(files) == 0 && text == "" {
		return nil
	}

	if msg.Direct && m.isOneToOneDM(msg.RoomID) {
		return m.directMsgToEvent(msg, ghost, text, files, eventType)
	}

	return &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			Text:        text,
			ChannelID:   msg.RoomID.String(),
			Sender:      ghost,
			ChannelType: "P",
			MessageType: m.messageType(text),
			Files:       files,
			MessageID:   msg.EventID.String(),
			Event:       eventType,
			ParentID:    msg.ParentID.String(),
			CreateAt:    msg.Timestamp,
		},
	}
}

func (m *Matrix) directMsgToEvent(msg *matrixclient.Message, ghost *bridge.UserInfo, text string, files []*bridge.File, eventType string) *bridge.Event {
	receiver := m.GetMe()
	if ghost.Me {
		receiver = m.dmPeer(msg.RoomID)
	}

	if receiver == nil {
		return nil
	}

	return &bridge.Event{
		Type: "direct_message",
		Data: &bridge.DirectMessageEvent{
			Text:      text,
			ChannelID: msg.RoomID.String(),
			Sender:    ghost,
			Receiver:  receiver,
			Files:     files,
			MessageID: msg.EventID.String(),
			Event:     eventType,
			ParentID:  msg.ParentID.String(),
			CreateAt:  msg.Timestamp,
		},
	}
}

func (m *Matrix) formatFetchedText(msg *matrixclient.Message) string {
	text := applyMatrixFontColors(messagePlainText(msg), msg.FormattedBody, m.cfg.Matrix().Formatter)
	if msg.MsgType == event.MsgEmote && text != "" {
		return wrapEmoteText(text)
	}

	return text
}

func (m *Matrix) dmPeer(roomID id.RoomID) *bridge.UserInfo {
	users := m.mc.DirectUsers(roomID)
	if len(users) != 1 {
		return nil
	}

	return m.createUser(users[0])
}

// dmReceiver returns the receiver of a message: the peer for our own messages
// in a DM, as they are sent from another client, otherwise ourselves. The peer is
// the one synced with the event, see queuedEvent.
func (m *Matrix) dmReceiver(ghost *bridge.UserInfo, direct bool, peer id.UserID) *bridge.UserInfo {
	if direct && ghost.Me {
		if peer == "" {
			return nil
		}

		return m.createUser(peer)
	}

	return m.GetMe()
}

func (m *Matrix) msgsToEvents(msgs []*matrixclient.Message, eventType string) []*bridge.Event {
	events := make([]*bridge.Event, 0, len(msgs))

	for _, msg := range msgs {
		if ev := m.msgToEvent(msg, eventType); ev != nil {
			events = append(events, ev)
		}
	}

	return events
}

const (
	roomOfLookupTimeout = 5 * time.Second
	maxRoomOfScanRooms  = 25
)

// roomOf resolves the room of an event ID seen earlier.
func (m *Matrix) roomOf(ctx context.Context, eventID string) (id.RoomID, bool) {
	evID := ensureEventID(eventID)
	if evID == "" {
		return "", false
	}

	if roomID, ok := m.msgRoomCache.Get(evID); ok && roomID != "" {
		return roomID, true
	}

	if m.mc == nil {
		return "", false
	}

	if ev := m.mc.GetCachedEvent(evID); ev != nil && ev.RoomID != "" {
		m.msgRoomCache.Add(evID, ev.RoomID)

		return ev.RoomID, true
	}

	rooms := m.mc.Rooms()
	if len(rooms) == 0 {
		return "", false
	}

	// Search most recently active rooms first and cap the fallback REST scan so
	// unknown event IDs cannot trigger unbounded sequential requests.
	slices.SortFunc(rooms, func(a, b matrixclient.RoomInfo) int {
		return cmp.Compare(b.LastActivity, a.LastActivity)
	})

	if len(rooms) > maxRoomOfScanRooms {
		rooms = rooms[:maxRoomOfScanRooms]
	}

	if ctx == nil {
		return "", false
	}

	lookupCtx, cancel := context.WithTimeout(ctx, roomOfLookupTimeout)
	defer cancel()

	for _, r := range rooms {
		if lookupCtx.Err() != nil {
			return "", false
		}

		ev, err := m.mc.Event(lookupCtx, r.ID, evID)
		if err == nil && ev != nil {
			m.msgRoomCache.Add(evID, r.ID)

			return r.ID, true
		}
	}

	return "", false
}

// resolveUserID maps a Matrix ID, the "~localpart" IRC user of a ghost, a nick
// or a display name to a user ID.
func (m *Matrix) resolveUserID(name string) (id.UserID, bool) {
	if strings.HasPrefix(name, "@") && strings.Contains(name, ":") {
		return id.UserID(name), true
	}

	lookupKey := strings.ToLower(name)
	if cachedID, ok := m.userResolveCache.Get(lookupKey); ok {
		return cachedID, true
	}

	isIdent := strings.HasPrefix(name, "~")
	myID := m.mc.UserID()
	myLocalpart, myHomeserver, myErr := myID.Parse()

	if isIdent && myErr == nil && matchUserIdent(myLocalpart, myHomeserver, myID, name) {
		return myID, true
	}

	userID, found := m.mc.FindUser(func(userID id.UserID, displayName string) bool {
		localpart, homeserver, err := userID.Parse()
		if err != nil {
			return false
		}

		if isIdent {
			return matchUserIdent(localpart, homeserver, userID, name)
		}

		return m.matchUserNickOrReal(localpart, homeserver, userID, myHomeserver, displayName, name)
	})
	if found {
		m.userResolveCache.Add(lookupKey, userID)

		return userID, true
	}

	return "", false
}

func matchUserIdent(localpart, homeserver string, userID id.UserID, name string) bool {
	if len(userID) <= maxIdentLen {
		return len(name) == len(userID) &&
			name[0] == '~' &&
			name[1+len(localpart)] == '/' &&
			strings.EqualFold(name[1:1+len(localpart)], localpart) &&
			strings.EqualFold(name[2+len(localpart):], homeserver)
	}

	return strings.EqualFold(userIdent(localpart, homeserver, userID), name)
}

func (m *Matrix) matchUserNickOrReal(localpart, homeserver string, userID id.UserID, myHomeserver, displayName, name string) bool {
	if displayName != "" {
		if strings.EqualFold(displayName, name) {
			return true
		}
	} else if len(name) == len(userID)-1 &&
		name[len(localpart)] == '@' &&
		strings.EqualFold(name[:len(localpart)], localpart) &&
		strings.EqualFold(name[len(localpart)+1:], homeserver) {
		return true
	}

	return strings.EqualFold(m.userNick(localpart, homeserver, userID, myHomeserver), name)
}

// dmRoom returns the direct room with a user, "" if there is none.
func (m *Matrix) dmRoom(userID string) id.RoomID {
	uid, ok := m.resolveUserID(userID)
	if !ok {
		return ""
	}

	return m.mc.DirectRoom(uid)
}

// sendLogErr logs a failed best-effort call.
func (m *Matrix) sendLogErr(what string, err error) {
	if err != nil {
		logger.Errorf("matrix: %s: %s", what, m.redactErr(err))
	}
}
