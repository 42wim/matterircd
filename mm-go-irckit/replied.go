package irckit

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	bolt "go.etcd.io/bbolt"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/utils"
)

const (
	defaultRepliedThreadCacheSize = 100
	repliedModeOff                = "off"
	repliedModeFalse              = "false"
	repliedModeTrue               = "true"
	repliedModeNick               = "nick"
	eventReaction                 = "reaction"
	eventPostEdited               = "post_edited"
	eventPostDeleted              = "post_deleted"
	eventChannelPurpose           = "channel_purpose"
	eventDMTopic                  = "dm_topic"
)

func (u *User) repliedThreadCacheSizeFor(br bridge.Bridger) int {
	if u.hasSharedCfgFor(br) && u.sharedCfgFor(br).RepliedThreadsCacheSize > 0 {
		return u.sharedCfgFor(br).RepliedThreadsCacheSize
	}

	return defaultRepliedThreadCacheSize
}

func threadOrMsgID(parentID, msgID string) string {
	return cmp.Or(parentID, msgID)
}

func repliedThreadsKey(proto string) []byte {
	return []byte("__replied_threads_" + proto + "__")
}

func (u *User) repliedHighlightTag() string {
	if !u.hasSharedCfg() {
		return ""
	}

	nick := u.getNick()

	raw := u.sharedCfg().HighlightRepliedThreads
	switch raw {
	case "", repliedModeOff, repliedModeFalse:
		return ""
	case threadColorModeOn, repliedModeTrue, repliedModeNick:
		if nick == "" {
			return ""
		}

		return "@" + nick
	}

	mode := strings.TrimSpace(raw)
	switch strings.ToLower(mode) {
	case "", repliedModeOff, repliedModeFalse:
		return ""
	case threadColorModeOn, repliedModeTrue, repliedModeNick:
		if nick == "" {
			return ""
		}

		return "@" + nick
	default:
		return mode
	}
}

func (u *User) canMutateRepliedLocked(br bridge.Bridger) bool {
	if br == nil || u.currentBridgeLockFree() != br {
		return false
	}

	return u.repliedBridge == nil || u.repliedBridge == br
}

func (u *User) addRepliedThread(channelID, threadID string) {
	u.addRepliedThreadFor(u.currentBridgeLockFree(), channelID, threadID)
}

func (u *User) addRepliedThreadFor(br bridge.Bridger, channelID, threadID string) {
	if br == nil || channelID == "" || threadID == "" || u.repliedHighlightTag() == "" {
		return
	}

	u.repliedMu.Lock()
	defer u.repliedMu.Unlock()

	if !u.canMutateRepliedLocked(br) {
		return
	}

	if u.repliedThreads == nil {
		u.repliedThreads = make(map[string][]string)
	}

	ids := u.repliedThreads[channelID]
	if idx := slices.Index(ids, threadID); idx >= 0 {
		if idx == len(ids)-1 {
			return
		}

		ids = slices.Delete(ids, idx, idx+1)
	}

	maxSize := u.repliedThreadCacheSizeFor(br)

	ids = append(ids, threadID)
	if len(ids) > maxSize {
		ids = slices.Clone(ids[len(ids)-maxSize:])
	}

	if u.repliedBridge == nil && br != nil {
		u.repliedBridge = br
	}

	u.repliedThreads[channelID] = ids
	u.repliedDirty = true
}

func (u *User) isRepliedThread(channelID, threadID string) bool {
	if channelID == "" || threadID == "" {
		return false
	}

	u.repliedMu.Lock()
	defer u.repliedMu.Unlock()

	return slices.Contains(u.repliedThreads[channelID], threadID)
}

func (u *User) formatHighlightSuffix(tag string) string {
	if br := u.currentBridge(); br != nil && br.FormatterConfig().Unicode {
		return " (\U0001F514 " + tag + ")"
	}

	return " (re " + tag + ")"
}

func (u *User) formatMentionSuffix(nick string) string {
	if br := u.currentBridge(); br != nil && br.FormatterConfig().Unicode {
		return " (\U0001F514 " + nick + ")"
	}

	return " (@" + nick + ")"
}

func (u *User) textAlreadyHighlights(text, tag string) bool {
	if strings.Contains(text, tag) {
		return true
	}

	nick := u.getNick()
	if nick != "" && (strings.Contains(text, "@"+nick) || strings.Contains(text, u.formatMentionSuffix(nick))) {
		return true
	}

	for _, m := range u.getMentionKeys() {
		if m != "" && strings.Contains(text, m) {
			return true
		}
	}

	return false
}

func (u *User) applyRepliedHighlight(event *bridge.ChannelMessageEvent) {
	tag := u.repliedHighlightTag()
	if tag == "" || event == nil || event.ChannelType == "D" {
		return
	}

	if event.Sender == nil || event.Sender.Me || isSystemSender(event.Sender) {
		return
	}

	switch event.Event {
	case eventReaction, eventChannelPurpose:
		return
	}

	threadID := event.ParentID
	if threadID == "" && (event.Event == eventPostEdited || event.Event == eventPostDeleted) {
		threadID = event.MessageID
	}

	if threadID == "" || !u.isRepliedThread(event.ChannelID, threadID) || u.textAlreadyHighlights(event.Text, tag) {
		return
	}

	if idx := strings.LastIndex(event.Text, " (re @"); idx >= 0 {
		event.Text = event.Text[:idx] + " (re " + tag + ", @" + event.Text[idx+len(" (re @"):]
		return
	}

	event.Text = utils.AppendMessageSuffix(event.Text, u.formatHighlightSuffix(tag))
}

func (u *User) readRepliedThreadsFromDB(br bridge.Bridger, protocol string) map[string][]string {
	db := u.getDB(protocol)
	if db == nil {
		return make(map[string][]string)
	}

	bucket := u.dbBucketNameFor(protocol)

	var raw []byte

	_ = db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucket)
		if b != nil {
			if v := b.Get(repliedThreadsKey(protocol)); len(v) > 0 {
				raw = bytes.Clone(v)
			}
		}

		return nil
	})

	if len(raw) == 0 {
		return make(map[string][]string)
	}

	var loaded map[string][]string

	err := json.Unmarshal(raw, &loaded)
	if err != nil {
		logger.Debugf("replied threads load failed: %v", err)

		return make(map[string][]string)
	}

	if loaded == nil {
		return make(map[string][]string)
	}

	maxSize := u.repliedThreadCacheSizeFor(br)

	for chID, ids := range loaded {
		if len(ids) > maxSize {
			loaded[chID] = slices.Clone(ids[len(ids)-maxSize:])
		}
	}

	return loaded
}

func (u *User) loadRepliedThreadsFor(br bridge.Bridger, protocol string) {
	u.repliedFlushMu.Lock()
	defer u.repliedFlushMu.Unlock()

	loaded := u.readRepliedThreadsFromDB(br, protocol)

	u.repliedMu.Lock()
	if cur := u.currentBridgeLockFree(); cur == nil || cur == br {
		u.repliedBridge = br
		u.repliedThreads = loaded
		u.repliedDirty = false
	}
	u.repliedMu.Unlock()
}

func (u *User) flushRepliedThreads() {
	u.flushRepliedThreadsFor(u.currentBridge())
}

func (u *User) takeDirtyRepliedThreadsFor(br bridge.Bridger) (map[string][]string, bool) {
	u.repliedMu.Lock()
	defer u.repliedMu.Unlock()

	if !u.repliedDirty || (u.repliedBridge != nil && u.repliedBridge != br) {
		return nil, false
	}

	snap := make(map[string][]string, len(u.repliedThreads))
	for chID, ids := range u.repliedThreads {
		if len(ids) > 0 {
			snap[chID] = slices.Clone(ids)
		}
	}

	u.repliedDirty = false

	return snap, true
}

func (u *User) restoreDirtyRepliedThreadsFor(br bridge.Bridger) {
	u.repliedMu.Lock()
	if u.repliedBridge == nil || u.repliedBridge == br {
		u.repliedDirty = true
	}
	u.repliedMu.Unlock()
}

func (u *User) flushRepliedThreadsFor(br bridge.Bridger) {
	u.repliedFlushMu.Lock()
	defer u.repliedFlushMu.Unlock()

	if br == nil {
		return
	}

	proto := br.Protocol()
	if proto == "" {
		return
	}

	db := u.getDB(proto)
	if db == nil {
		return
	}

	snap, dirty := u.takeDirtyRepliedThreadsFor(br)
	if !dirty {
		return
	}

	bucket := u.dbBucketNameFor(proto)

	data, err := json.Marshal(snap)
	if err != nil {
		logger.Debugf("replied threads marshal failed: %v", err)
		u.restoreDirtyRepliedThreadsFor(br)

		return
	}

	err = db.Update(func(tx *bolt.Tx) error {
		b, err2 := tx.CreateBucketIfNotExists(bucket)
		if err2 != nil {
			return err2
		}

		return b.Put(repliedThreadsKey(proto), data)
	})
	recordBoltRepliedThreadsFlush(err)

	if err != nil {
		logger.Debugf("replied threads flush failed: %v", err)
		u.restoreDirtyRepliedThreadsFor(br)
	}
}

func (u *User) clearRepliedThreadsCache() {
	u.repliedFlushMu.Lock()
	defer u.repliedFlushMu.Unlock()

	u.repliedMu.Lock()
	u.repliedBridge = nil
	clear(u.repliedThreads)
	u.repliedDirty = false
	u.repliedMu.Unlock()
}

func (u *User) repliedChannelLabelFor(ctx context.Context, br bridge.Bridger, channelID string) string {
	if br != nil {
		ch, err := br.GetChannel(ctx, channelID)
		if err == nil && ch != nil && ch.Name != "" {
			return "#" + ch.Name
		}
	}

	return channelID
}

func (u *User) resolveRepliedIDFor(br bridge.Bridger, channelID, raw string) (string, error) {
	id := strings.TrimPrefix(raw, "@@")

	resolved, err := u.resolveShortID(channelID, id)
	if err != nil {
		return "", err
	}

	if resolved != "" {
		return resolved, nil
	}

	if br != nil {
		if norm := br.NormalizePostID(id); norm != "" {
			return norm, nil
		}
	}

	return id, nil
}

func (u *User) repliedList(toUser *User, filterChannelID string) {
	u.repliedMu.Lock()

	snap := make(map[string][]string, len(u.repliedThreads))
	for chID, ids := range u.repliedThreads {
		if filterChannelID != "" && chID != filterChannelID {
			continue
		}

		if len(ids) > 0 {
			snap[chID] = slices.Clone(ids)
		}
	}

	u.repliedMu.Unlock()

	if len(snap) == 0 {
		u.MsgUser(toUser, "replied thread cache is empty")
		return
	}

	br := u.currentBridge()
	ctx := u.sessionContext()

	type entry struct {
		label string
		ids   []string
	}

	entries := make([]entry, 0, len(snap))
	for chID, ids := range snap {
		label := u.repliedChannelLabelFor(ctx, br, chID)
		if br != nil && u.isSessionStale(br, ctx) {
			return
		}

		entries = append(entries, entry{label: label, ids: ids})
	}

	slices.SortFunc(entries, func(a, b entry) int {
		return strings.Compare(a.label, b.label)
	})

	colorMode := ""
	if br != nil {
		colorMode = br.BridgeConfig().ThreadContextColor
	}

	maxLen := u.maxLineLength()
	if maxLen <= 0 {
		maxLen = 400
	}

	for _, e := range entries {
		u.emitRepliedChannelLines(toUser, e.label, e.ids, colorMode, maxLen)
	}
}

func (u *User) emitRepliedChannelLines(toUser *User, label string, ids []string, colorMode string, maxLen int) {
	var line strings.Builder

	fmt.Fprintf(&line, "%s (%d): ", label, len(ids))

	count := 0

	for _, id := range ids {
		tok := formatSingleThreadContext(colorMode, "@@", displayPostID(id), id)
		if count > 0 && line.Len()+1+len(tok) > maxLen {
			u.MsgUser(toUser, line.String())
			line.Reset()
			line.WriteString("  ")

			count = 0
		}

		if count > 0 {
			line.WriteByte(' ')
		}

		line.WriteString(tok)

		count++
	}

	if count > 0 {
		u.MsgUser(toUser, line.String())
	}
}

func (u *User) resolveRepliedChannelArg(toUser *User, channelArg string) (string, bool) {
	return u.resolveRepliedChannelArgFor(u.currentBridge(), toUser, channelArg)
}

func (u *User) resolveRepliedChannelArgFor(br bridge.Bridger, toUser *User, channelArg string) (string, bool) {
	if br == nil {
		return "", false
	}

	if ch, ok := u.Srv.HasChannel(channelArg); ok {
		return ch.ID(), true
	}

	if lower := strings.ToLower(channelArg); lower != channelArg {
		if ch, ok := u.Srv.HasChannel(lower); ok {
			return ch.ID(), true
		}
	}

	for _, ch := range u.Channels() {
		if strings.EqualFold(ch.String(), channelArg) {
			return ch.ID(), true
		}
	}

	ctx := u.sessionContext()

	var teamID string
	if me := br.GetMe(); me != nil {
		teamID = me.TeamID
	}

	channelID := br.GetChannelID(ctx, channelArg, teamID)
	if u.isSessionStale(br, ctx) {
		return "", false
	}

	if channelID == "" {
		u.MsgUser(toUser, channelArg+" not found")
		return "", false
	}

	return channelID, true
}

func (u *User) repliedClear(toUser *User, args []string) {
	br := u.currentBridge()

	if len(args) == 0 || (len(args) == 1 && args[0] == "*") {
		u.repliedMu.Lock()
		if !u.canMutateRepliedLocked(br) {
			u.repliedMu.Unlock()
			u.MsgUser(toUser, "cleared 0 replied thread(s)")

			return
		}

		total := 0
		for _, ids := range u.repliedThreads {
			total += len(ids)
		}

		if u.repliedBridge == nil && br != nil {
			u.repliedBridge = br
		}

		clear(u.repliedThreads)
		u.repliedDirty = true
		u.repliedMu.Unlock()

		u.MsgUser(toUser, fmt.Sprintf("cleared %d replied thread(s)", total))

		return
	}

	var (
		targetChID string
		rawIDs     []string
	)

	if strings.HasPrefix(args[0], "#") {
		var ok bool

		targetChID, ok = u.resolveRepliedChannelArgFor(br, toUser, args[0])
		if !ok {
			return
		}

		rawIDs = args[1:]
	} else {
		rawIDs = args
	}

	removed, err := u.removeRepliedThreadsFor(br, targetChID, rawIDs)
	if err != nil {
		u.MsgUser(toUser, err.Error())
		return
	}

	u.MsgUser(toUser, fmt.Sprintf("cleared %d replied thread(s)", removed))
}

func (u *User) resolveRepliedTargetsFor(br bridge.Bridger, targetChID string, rawIDs []string) (map[string][]string, error) {
	u.repliedMu.Lock()
	if !u.canMutateRepliedLocked(br) {
		u.repliedMu.Unlock()

		return map[string][]string{}, nil
	}

	chIDs := make([]string, 0, len(u.repliedThreads))
	for chID := range u.repliedThreads {
		if targetChID == "" || chID == targetChID {
			chIDs = append(chIDs, chID)
		}
	}

	u.repliedMu.Unlock()

	resolvedByChannel := make(map[string][]string, len(chIDs))

	for _, chID := range chIDs {
		targets := make([]string, len(rawIDs))

		for i, r := range rawIDs {
			resolved, err := u.resolveRepliedIDFor(br, chID, r)
			if err != nil {
				return nil, err
			}

			targets[i] = resolved
		}

		resolvedByChannel[chID] = targets
	}

	return resolvedByChannel, nil
}

func (u *User) removeRepliedChannel(br bridge.Bridger, targetChID string) int {
	u.repliedMu.Lock()
	defer u.repliedMu.Unlock()

	if !u.canMutateRepliedLocked(br) {
		return 0
	}

	n := len(u.repliedThreads[targetChID])
	if n > 0 {
		if u.repliedBridge == nil && br != nil {
			u.repliedBridge = br
		}

		delete(u.repliedThreads, targetChID)
		u.repliedDirty = true
	}

	return n
}

func (u *User) removeRepliedThreads(targetChID string, rawIDs []string) (int, error) {
	return u.removeRepliedThreadsFor(u.currentBridgeLockFree(), targetChID, rawIDs)
}

func (u *User) removeRepliedThreadsFor(br bridge.Bridger, targetChID string, rawIDs []string) (int, error) {
	if br == nil {
		return 0, nil
	}

	if targetChID != "" && len(rawIDs) == 0 {
		return u.removeRepliedChannel(br, targetChID), nil
	}

	resolvedByChannel, err := u.resolveRepliedTargetsFor(br, targetChID, rawIDs)
	if err != nil {
		return 0, err
	}

	u.repliedMu.Lock()
	defer u.repliedMu.Unlock()

	if !u.canMutateRepliedLocked(br) {
		return 0, nil
	}

	removed := 0

	for chID, targets := range resolvedByChannel {
		ids, ok := u.repliedThreads[chID]
		if !ok {
			continue
		}

		kept := make([]string, 0, len(ids))
		for _, id := range ids {
			if slices.Contains(targets, id) {
				removed++
			} else {
				kept = append(kept, id)
			}
		}

		if len(kept) == 0 {
			delete(u.repliedThreads, chID)
		} else {
			u.repliedThreads[chID] = kept
		}
	}

	if removed > 0 {
		if u.repliedBridge == nil && br != nil {
			u.repliedBridge = br
		}

		u.repliedDirty = true
	}

	return removed, nil
}

func repliedCmd(u *User, toUser *User, args []string, _ string) {
	if len(args) > 0 && strings.EqualFold(args[0], helpArg) {
		u.MsgUser(toUser, "usage: REPLIED [#channel]")
		u.MsgUser(toUser, "       REPLIED CLEAR [* | #channel [id...] | <id...>]")

		return
	}

	if len(args) > 0 && strings.EqualFold(args[0], "clear") {
		u.repliedClear(toUser, args[1:])
		return
	}

	if len(args) == 0 {
		u.repliedList(toUser, "")
		return
	}

	if len(args) == 1 && strings.HasPrefix(args[0], "#") {
		channelID, ok := u.resolveRepliedChannelArg(toUser, args[0])
		if !ok {
			return
		}

		u.repliedList(toUser, channelID)

		return
	}

	u.MsgUser(toUser, "usage: REPLIED [#channel] | REPLIED CLEAR [* | #channel [id...] | <id...>]")
}
