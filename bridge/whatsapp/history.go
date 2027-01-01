package whatsapp

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/42wim/matterircd/bridge"
)

const (
	defaultHistoryMaxPerChannel = 200
	maxHistoryConversations     = 512
)

type historyEntry struct {
	event     *bridge.Event
	msgID     string
	waMsgID   string
	parentID  string
	text      string
	authorJID string
	isGroup   bool
	deleted   bool
	createAt  int64
	expiresAt time.Time
}

func (e historyEntry) isExpired(now time.Time) bool {
	return !e.expiresAt.IsZero() && now.After(e.expiresAt)
}

type convHistory struct {
	entries []historyEntry
	updated time.Time
}

// historyStore is an in-memory bounded ring buffer per WhatsApp conversation
// with disappearing-message TTL eviction. No message contents are written to disk.
type historyStore struct {
	mu         sync.RWMutex
	maxPerConv int
	convs      map[string]*convHistory
}

func newHistoryStore(maxPerConv int) *historyStore {
	if maxPerConv <= 0 {
		maxPerConv = defaultHistoryMaxPerChannel
	}

	return &historyStore{
		maxPerConv: maxPerConv,
		convs:      make(map[string]*convHistory),
	}
}

func (h *historyStore) clear() {
	if h == nil {
		return
	}

	h.mu.Lock()
	clear(h.convs)
	h.mu.Unlock()
}

func (h *historyStore) get(convID, msgID string) (historyEntry, bool) {
	if h == nil || convID == "" || msgID == "" {
		return historyEntry{}, false
	}

	now := time.Now()

	h.mu.Lock()
	defer h.mu.Unlock()

	ch, ok := h.convs[convID]
	if !ok {
		return historyEntry{}, false
	}

	ch.entries = pruneExpired(ch.entries, now)

	for _, e := range ch.entries {
		if e.msgID == msgID {
			return e, true
		}
	}

	return historyEntry{}, false
}

// findMetaByID recovers msgMeta for a non-deleted, non-expired message still
// present in historyStore after eviction from the bounded msgMetaCache LRU.
func (h *historyStore) findMetaByID(msgID string) (msgMeta, bool) {
	if h == nil || msgID == "" {
		return msgMeta{}, false
	}

	now := time.Now()

	h.mu.Lock()
	defer h.mu.Unlock()

	for convID, ch := range h.convs {
		ch.entries = pruneExpired(ch.entries, now)

		for _, e := range ch.entries {
			if e.msgID == msgID {
				if e.deleted || e.waMsgID == "" {
					return msgMeta{}, false
				}

				return msgMeta{
					convID:    convID,
					waMsgID:   e.waMsgID,
					authorJID: e.authorJID,
					isGroup:   e.isGroup,
					expiresAt: e.expiresAt,
				}, true
			}
		}
	}

	return msgMeta{}, false
}

func (h *historyStore) add(convID string, entry historyEntry) {
	if h == nil || convID == "" || entry.event == nil {
		return
	}

	now := time.Now()

	h.mu.Lock()
	defer h.mu.Unlock()

	if entry.isExpired(now) {
		return
	}

	ch, ok := h.convs[convID]
	if !ok {
		if len(h.convs) >= maxHistoryConversations {
			h.evictOldestConvLocked()
		}

		ch = &convHistory{}
		h.convs[convID] = ch
	}

	ch.updated = now
	ch.entries = pruneExpired(ch.entries, now)

	// Update existing entry in-place on edit/delete so scrollback reflects the latest text,
	// preserving disappearing-message TTL and parentID when omitted by the update.
	if updated, keyChanged := updateEntry(ch.entries, entry); updated {
		if keyChanged {
			slices.SortFunc(ch.entries, compareHistoryEntry)
		}

		return
	}

	// Keep entries sorted chronologically by (createAt, msgID), with an O(1)
	// append fast path for in-order deliveries.
	if len(ch.entries) == 0 || compareHistoryEntry(ch.entries[len(ch.entries)-1], entry) <= 0 {
		ch.entries = append(ch.entries, entry)
	} else {
		idx, _ := slices.BinarySearchFunc(ch.entries, entry, compareHistoryEntry)
		ch.entries = slices.Insert(ch.entries, idx, entry)
	}

	if len(ch.entries) > h.maxPerConv {
		evict := len(ch.entries) - h.maxPerConv
		clear(ch.entries[:evict])
		ch.entries = ch.entries[evict:]
	}
}

// update updates an existing history entry in-place (for edits/deletes) without
// re-inserting messages that have already expired or been evicted.
func (h *historyStore) update(convID string, entry historyEntry) {
	if h == nil || convID == "" || entry.event == nil || entry.msgID == "" {
		return
	}

	now := time.Now()

	h.mu.Lock()
	defer h.mu.Unlock()

	ch, ok := h.convs[convID]
	if !ok {
		return
	}

	ch.entries = pruneExpired(ch.entries, now)
	if updated, keyChanged := updateEntry(ch.entries, entry); updated {
		ch.entries = pruneExpired(ch.entries, now)
		if keyChanged {
			slices.SortFunc(ch.entries, compareHistoryEntry)
		}

		ch.updated = now
	}
}

func (h *historyStore) evictOldestConvLocked() {
	var (
		oldestID   string
		oldestTime time.Time
	)

	for id, ch := range h.convs {
		if oldestID == "" || ch.updated.Before(oldestTime) {
			oldestID = id
			oldestTime = ch.updated
		}
	}

	if oldestID != "" {
		delete(h.convs, oldestID)
	}
}

func (h *historyStore) getRecent(convID string, limit int) []*bridge.Event {
	if h == nil || convID == "" {
		return []*bridge.Event{}
	}

	now := time.Now()

	h.mu.Lock()
	defer h.mu.Unlock()

	ch, ok := h.convs[convID]
	if !ok {
		return []*bridge.Event{}
	}

	ch.entries = pruneExpired(ch.entries, now)

	entries := ch.entries
	if limit > 0 && len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}

	out := make([]*bridge.Event, 0, len(entries))
	for _, e := range entries {
		out = append(out, cloneBridgeEvent(e.event))
	}

	return out
}

func (h *historyStore) getSince(convID string, since int64) []*bridge.Event {
	if h == nil || convID == "" {
		return []*bridge.Event{}
	}

	now := time.Now()

	h.mu.Lock()
	defer h.mu.Unlock()

	ch, ok := h.convs[convID]
	if !ok {
		return []*bridge.Event{}
	}

	ch.entries = pruneExpired(ch.entries, now)

	out := make([]*bridge.Event, 0)

	for _, e := range ch.entries {
		if e.createAt > since {
			out = append(out, cloneBridgeEvent(e.event))
		}
	}

	return out
}

func (h *historyStore) getThread(postID string) []*bridge.Event {
	if h == nil || postID == "" {
		return []*bridge.Event{}
	}

	now := time.Now()

	h.mu.Lock()
	defer h.mu.Unlock()

	var matches []historyEntry

	for _, ch := range h.convs {
		ch.entries = pruneExpired(ch.entries, now)

		for _, e := range ch.entries {
			if e.msgID == postID || e.parentID == postID {
				matches = append(matches, e)
			}
		}
	}

	slices.SortFunc(matches, compareHistoryEntry)

	out := make([]*bridge.Event, 0, len(matches))
	for _, m := range matches {
		out = append(out, cloneBridgeEvent(m.event))
	}

	return out
}

func (h *historyStore) search(query string) []*bridge.Event {
	q := strings.ToLower(strings.TrimSpace(query))
	if h == nil || q == "" {
		return []*bridge.Event{}
	}

	now := time.Now()

	h.mu.Lock()
	defer h.mu.Unlock()

	var matches []historyEntry

	for _, ch := range h.convs {
		ch.entries = pruneExpired(ch.entries, now)

		for _, e := range ch.entries {
			if !e.deleted && strings.Contains(strings.ToLower(e.text), q) {
				matches = append(matches, e)
			}
		}
	}

	slices.SortFunc(matches, compareHistoryEntry)

	out := make([]*bridge.Event, 0, len(matches))
	for _, m := range matches {
		out = append(out, cloneBridgeEvent(m.event))
	}

	return out
}

func cloneUserInfo(u *bridge.UserInfo) *bridge.UserInfo {
	if u == nil {
		return nil
	}

	cp := *u
	cp.Pass = slices.Clone(u.Pass)
	cp.MentionKeys = slices.Clone(u.MentionKeys)

	return &cp
}

func cloneBridgeFiles(files []*bridge.File) []*bridge.File {
	if len(files) == 0 {
		return nil
	}

	cp := make([]*bridge.File, len(files))
	for i, f := range files {
		if f != nil {
			fc := *f
			cp[i] = &fc
		}
	}

	return cp
}

func cloneBridgeEvent(ev *bridge.Event) *bridge.Event {
	if ev == nil {
		return nil
	}

	cp := *ev

	switch d := ev.Data.(type) {
	case *bridge.ChannelMessageEvent:
		if d != nil {
			dc := *d
			dc.Sender = cloneUserInfo(d.Sender)
			dc.Files = cloneBridgeFiles(d.Files)
			cp.Data = &dc
		}
	case *bridge.DirectMessageEvent:
		if d != nil {
			dc := *d
			dc.Sender = cloneUserInfo(d.Sender)
			dc.Receiver = cloneUserInfo(d.Receiver)
			dc.Files = cloneBridgeFiles(d.Files)
			cp.Data = &dc
		}
	}

	return &cp
}

func compareHistoryEntry(a, b historyEntry) int {
	if a.createAt < b.createAt {
		return -1
	}

	if a.createAt > b.createAt {
		return 1
	}

	return strings.Compare(a.msgID, b.msgID)
}

func updateEntry(entries []historyEntry, entry historyEntry) (bool, bool) {
	if entry.msgID == "" {
		return false, false
	}

	for i := range entries {
		if entries[i].msgID != entry.msgID {
			continue
		}

		existing := entries[i]
		if existing.deleted {
			entries[i].expiresAt = minExpiry(existing.expiresAt, entry.expiresAt)

			return true, false
		}

		entry.expiresAt = minExpiry(existing.expiresAt, entry.expiresAt)

		if entry.waMsgID == "" {
			entry.waMsgID = existing.waMsgID
		}

		if !entry.isGroup {
			entry.isGroup = existing.isGroup
		}

		if entry.parentID == "" {
			entry.parentID = existing.parentID
			preserveEventParentID(entry.event, existing.parentID)
		}

		preserveEventFiles(entry.event, existing.event)

		keyChanged := false

		if existing.createAt > 0 {
			entry.createAt = existing.createAt
			preserveEventCreateAt(entry.event, existing.event)
		} else if entry.createAt != existing.createAt {
			keyChanged = true
		}

		entries[i] = entry

		return true, keyChanged
	}

	return false, false
}

func preserveEventCreateAt(dst, src *bridge.Event) {
	if dst == nil || src == nil {
		return
	}

	var origCreateAt int64

	switch s := src.Data.(type) {
	case *bridge.ChannelMessageEvent:
		if s != nil {
			origCreateAt = s.CreateAt
		}
	case *bridge.DirectMessageEvent:
		if s != nil {
			origCreateAt = s.CreateAt
		}
	}

	if origCreateAt == 0 {
		return
	}

	switch d := dst.Data.(type) {
	case *bridge.ChannelMessageEvent:
		if d != nil {
			d.CreateAt = origCreateAt
		}
	case *bridge.DirectMessageEvent:
		if d != nil {
			d.CreateAt = origCreateAt
		}
	}
}

func preserveEventParentID(ev *bridge.Event, parentID string) {
	if ev == nil || parentID == "" {
		return
	}

	switch d := ev.Data.(type) {
	case *bridge.ChannelMessageEvent:
		if d.ParentID == "" {
			d.ParentID = parentID
		}
	case *bridge.DirectMessageEvent:
		if d.ParentID == "" {
			d.ParentID = parentID
		}
	}
}

func eventFiles(ev *bridge.Event) []*bridge.File {
	if ev == nil {
		return nil
	}

	switch e := ev.Data.(type) {
	case *bridge.ChannelMessageEvent:
		if e != nil {
			return e.Files
		}
	case *bridge.DirectMessageEvent:
		if e != nil {
			return e.Files
		}
	}

	return nil
}

func preserveEventFiles(dst, src *bridge.Event) {
	if dst == nil {
		return
	}

	srcFiles := eventFiles(src)
	if len(srcFiles) == 0 {
		return
	}

	switch d := dst.Data.(type) {
	case *bridge.ChannelMessageEvent:
		if d != nil && d.Event != eventPostDeleted && len(d.Files) == 0 {
			d.Files = cloneBridgeFiles(srcFiles)
		}
	case *bridge.DirectMessageEvent:
		if d != nil && d.Event != eventPostDeleted && len(d.Files) == 0 {
			d.Files = cloneBridgeFiles(srcFiles)
		}
	}
}

func pruneExpired(entries []historyEntry, now time.Time) []historyEntry {
	n := 0

	for _, e := range entries {
		if !e.isExpired(now) {
			entries[n] = e
			n++
		}
	}

	clear(entries[n:])

	return entries[:n]
}
