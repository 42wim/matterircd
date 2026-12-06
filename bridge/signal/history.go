//go:build signal

package signal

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
	parentID  string
	text      string
	authorACI string
	timestamp uint64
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

// historyStore is an in-memory bounded ring buffer per Signal conversation with
// disappearing-message TTL eviction. No message contents are written to disk.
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

func (h *historyStore) add(convID string, entry historyEntry) {
	if h == nil || convID == "" || entry.event == nil {
		return
	}

	now := time.Now()

	h.mu.Lock()
	defer h.mu.Unlock()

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
	if updateEntry(ch.entries, entry) {
		return
	}

	ch.entries = append(ch.entries, entry)
	if len(ch.entries) > h.maxPerConv {
		ch.entries = ch.entries[len(ch.entries)-h.maxPerConv:]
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
		out = append(out, e.event)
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
			out = append(out, e.event)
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

	out := make([]*bridge.Event, 0)

	for _, ch := range h.convs {
		ch.entries = pruneExpired(ch.entries, now)

		for _, e := range ch.entries {
			if e.msgID == postID || e.parentID == postID {
				out = append(out, e.event)
			}
		}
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

	type match struct {
		createAt int64
		event    *bridge.Event
	}

	var matches []match

	for _, ch := range h.convs {
		ch.entries = pruneExpired(ch.entries, now)

		for _, e := range ch.entries {
			if strings.Contains(strings.ToLower(e.text), q) {
				matches = append(matches, match{createAt: e.createAt, event: e.event})
			}
		}
	}

	slices.SortFunc(matches, func(a, b match) int {
		if a.createAt < b.createAt {
			return -1
		}

		if a.createAt > b.createAt {
			return 1
		}

		return 0
	})

	out := make([]*bridge.Event, 0, len(matches))
	for _, m := range matches {
		out = append(out, m.event)
	}

	return out
}

func (h *historyStore) setExpiry(convID, msgID string, expiresAt time.Time) {
	if h == nil || convID == "" || msgID == "" || expiresAt.IsZero() {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	ch, ok := h.convs[convID]
	if !ok {
		return
	}

	for i := range ch.entries {
		if ch.entries[i].msgID == msgID {
			ch.entries[i].expiresAt = expiresAt

			return
		}
	}
}

func updateEntry(entries []historyEntry, entry historyEntry) bool {
	if entry.msgID == "" {
		return false
	}

	for i := range entries {
		if entries[i].msgID != entry.msgID {
			continue
		}

		existing := entries[i]
		if entry.expiresAt.IsZero() {
			entry.expiresAt = existing.expiresAt
		}

		if entry.parentID == "" {
			entry.parentID = existing.parentID
			preserveEventParentID(entry.event, existing.parentID)
		}

		entries[i] = entry

		return true
	}

	return false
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

func pruneExpired(entries []historyEntry, now time.Time) []historyEntry {
	n := 0

	for _, e := range entries {
		if !e.isExpired(now) {
			entries[n] = e
			n++
		}
	}

	return entries[:n]
}
