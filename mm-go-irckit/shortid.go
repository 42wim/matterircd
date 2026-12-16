package irckit

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

const (
	shortIDMemLimit        = 4096
	shortIDDBLimit         = 8192
	shortIDMinPrefix       = 2
	shortIDMaxAmbigMatches = 5
)

type shortIDEntry struct {
	seenAt    int64
	delivered bool
}

type channelShortIDs struct {
	entries map[string]shortIDEntry
	order   []string
	dirty   map[string]int64
}

// AmbiguousPostIDError is returned when a shortened post/thread ID matches
// more than one seen message ID.
type AmbiguousPostIDError struct {
	Prefix  string
	Matches []string
}

func (e *AmbiguousPostIDError) Error() string {
	return formatAmbiguousIDError(e.Prefix, e.Matches)
}

func seenIDsBucketName(proto string) []byte {
	return []byte("__seen_ids_" + proto + "__")
}

func shortIDPrefixOffset(id string) int {
	if len(id) > 1 && id[0] == '$' {
		return 1
	}

	return 0
}

func displayPostID(id string) string {
	return id[shortIDPrefixOffset(id):]
}

func (u *User) recordSeenID(channelID, fullID string, delivered bool) {
	if u == nil || channelID == "" || fullID == "" {
		return
	}

	now := time.Now().UnixMilli()

	u.shortIDMu.Lock()
	defer u.shortIDMu.Unlock()

	if u.shortIDs == nil {
		u.shortIDs = make(map[string]*channelShortIDs)
	}

	ch := u.shortIDs[channelID]
	if ch == nil {
		ch = &channelShortIDs{
			entries: make(map[string]shortIDEntry),
			dirty:   make(map[string]int64),
		}
		u.shortIDs[channelID] = ch
	}

	if existing, ok := ch.entries[fullID]; ok {
		if delivered && !existing.delivered {
			existing.delivered = true
			existing.seenAt = now
			ch.entries[fullID] = existing
		}

		return
	}

	ch.entries[fullID] = shortIDEntry{seenAt: now, delivered: delivered}
	ch.order = append(ch.order, fullID)
	ch.dirty[fullID] = now

	if len(ch.order) > shortIDMemLimit {
		evict := len(ch.order) - shortIDMemLimit
		for _, oldID := range ch.order[:evict] {
			delete(ch.entries, oldID)
		}

		clear(ch.order[:evict])
		ch.order = ch.order[evict:]
	}

	if len(ch.dirty) > shortIDDBLimit {
		trimDirtyShortIDs(ch.dirty, shortIDDBLimit)
	}
}

func trimDirtyShortIDs(dirty map[string]int64, limit int) {
	if len(dirty) <= limit {
		return
	}

	type kv struct {
		id     string
		seenAt int64
	}

	all := make([]kv, 0, len(dirty))
	for id, ts := range dirty {
		all = append(all, kv{id: id, seenAt: ts})
	}

	slices.SortFunc(all, func(a, b kv) int {
		if a.seenAt < b.seenAt {
			return -1
		}

		if a.seenAt > b.seenAt {
			return 1
		}

		return strings.Compare(a.id, b.id)
	})

	for _, item := range all[:len(all)-limit] {
		delete(dirty, item.id)
	}
}

func (u *User) hasDeliveredID(channelID, msgID string) bool {
	if u == nil || channelID == "" || msgID == "" {
		return false
	}

	u.shortIDMu.Lock()
	defer u.shortIDMu.Unlock()

	ch := u.shortIDs[channelID]
	if ch == nil {
		return false
	}

	entry, ok := ch.entries[msgID]

	return ok && entry.delivered
}

func (u *User) hasOtherIDInMemoryLocked(channelID, prefix, excludeID string) bool {
	if ch := u.shortIDs[channelID]; ch != nil {
		for id := range ch.entries {
			if id != excludeID && strings.HasPrefix(id, prefix) {
				return true
			}
		}

		for id := range ch.dirty {
			if id != excludeID && strings.HasPrefix(id, prefix) {
				return true
			}
		}
	}

	for id := range u.shortIDInFlight[channelID] {
		if id != excludeID && strings.HasPrefix(id, prefix) {
			return true
		}
	}

	return false
}

func (u *User) hasOtherIDWithPrefix(channelID, prefix, excludeID string) bool {
	u.shortIDMu.Lock()
	foundMem := u.hasOtherIDInMemoryLocked(channelID, prefix, excludeID)
	u.shortIDMu.Unlock()

	if foundMem {
		return true
	}

	db := u.getDB()
	if db == nil {
		return false
	}

	proto := u.currentProtocol()
	if proto == "" {
		return false
	}

	var found bool

	_ = db.View(func(tx *bolt.Tx) error {
		b := u.seenChannelBucket(tx, proto, channelID)
		if b == nil {
			return nil
		}

		prefixBytes := []byte(prefix)
		c := b.Cursor()

		for k, _ := c.Seek(prefixBytes); k != nil && bytes.HasPrefix(k, prefixBytes); k, _ = c.Next() {
			if string(k) != excludeID {
				found = true
				return nil
			}
		}

		return nil
	})

	return found
}

// shortenThreadID strips any leading '$' prefix (Matrix) for display and,
// when length > 0, shortens fullID to at least length characters while
// auto-extending until unique among seen IDs for the channel.
func (u *User) shortenThreadID(channelID, fullID string, length int, unicode bool) string {
	if fullID == "" {
		return ""
	}

	offset := shortIDPrefixOffset(fullID)
	if length <= 0 {
		return fullID[offset:]
	}

	length = max(length, shortIDMinPrefix)

	n := offset + length
	if n >= len(fullID) {
		return fullID[offset:]
	}

	for n < len(fullID) && u.hasOtherIDWithPrefix(channelID, fullID[:n], fullID) {
		n++
	}

	if n >= len(fullID) {
		return fullID[offset:]
	}

	if unicode {
		return fullID[offset:n] + "…"
	}

	return fullID[offset:n]
}

func (u *User) seenChannelBucket(tx *bolt.Tx, proto, channelID string) *bolt.Bucket {
	userBucket := tx.Bucket(u.dbBucketName())
	if userBucket == nil {
		return nil
	}

	root := userBucket.Bucket(seenIDsBucketName(proto))
	if root == nil {
		return nil
	}

	return root.Bucket([]byte(channelID))
}

func scanIDMap[V any](m map[string]V, prefix string, addMatch func(string) bool) bool {
	if _, exact := m[prefix]; exact {
		return addMatch(prefix)
	}

	for id := range m {
		if strings.HasPrefix(id, prefix) && addMatch(id) {
			return true
		}
	}

	return false
}

func (u *User) scanShortIDsMemoryLocked(channelID, prefix string, addMatch func(string) bool) bool {
	for chID, ch := range u.shortIDs {
		if channelID != "" && chID != channelID {
			continue
		}

		if scanIDMap(ch.entries, prefix, addMatch) || scanIDMap(ch.dirty, prefix, addMatch) {
			return true
		}
	}

	for chID, inFlight := range u.shortIDInFlight {
		if channelID != "" && chID != channelID {
			continue
		}

		if scanIDMap(inFlight, prefix, addMatch) {
			return true
		}
	}

	return false
}

func (u *User) collectShortIDMatches(channelID, prefix string) ([]string, bool) {
	seen := make(map[string]struct{}, shortIDMaxAmbigMatches)
	matches := make([]string, 0, shortIDMaxAmbigMatches)

	addMatch := func(id string) bool {
		if id == prefix {
			matches = []string{id}
			return true
		}

		if _, dup := seen[id]; dup {
			return false
		}

		seen[id] = struct{}{}
		matches = append(matches, id)

		return len(matches) >= shortIDMaxAmbigMatches
	}

	u.shortIDMu.Lock()
	done := u.scanShortIDsMemoryLocked(channelID, prefix, addMatch)
	u.shortIDMu.Unlock()

	if done {
		return matches, len(matches) == 1 && matches[0] == prefix
	}

	u.scanShortIDsDB(channelID, prefix, addMatch)

	return matches, len(matches) == 1 && matches[0] == prefix
}

func (u *User) scanShortIDsDB(channelID, prefix string, addMatch func(string) bool) {
	db := u.getDB()
	if db == nil {
		return
	}

	proto := u.currentProtocol()
	if proto == "" {
		return
	}

	prefixBytes := []byte(prefix)

	scanBucket := func(b *bolt.Bucket) bool {
		c := b.Cursor()
		for k, _ := c.Seek(prefixBytes); k != nil && bytes.HasPrefix(k, prefixBytes); k, _ = c.Next() {
			if addMatch(string(k)) {
				return true
			}
		}

		return false
	}

	_ = db.View(func(tx *bolt.Tx) error {
		userBucket := tx.Bucket(u.dbBucketName())
		if userBucket == nil {
			return nil
		}

		root := userBucket.Bucket(seenIDsBucketName(proto))
		if root == nil {
			return nil
		}

		if channelID != "" {
			if chBucket := root.Bucket([]byte(channelID)); chBucket != nil {
				scanBucket(chBucket)
			}

			return nil
		}

		c := root.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			if v != nil {
				continue
			}

			if chBucket := root.Bucket(k); chBucket != nil && scanBucket(chBucket) {
				return nil
			}
		}

		return nil
	})
}

func (u *User) resolveShortID(channelID, raw string) (string, error) {
	if u == nil {
		return "", nil
	}

	clean := strings.TrimSuffix(strings.TrimSpace(raw), "…")
	if clean == "" || clean == "!!" || clean == "!$" {
		return "", nil
	}

	if len(clean) < shortIDPrefixOffset(clean)+shortIDMinPrefix {
		return "", nil
	}

	matches, exact := u.collectShortIDMatches(channelID, clean)
	if len(matches) == 0 && !strings.HasPrefix(clean, "$") && u.currentProtocol() == serviceMatrix {
		matches, exact = u.collectShortIDMatches(channelID, "$"+clean)
	}

	if exact || len(matches) == 1 {
		return matches[0], nil
	}

	if len(matches) > 1 {
		slices.Sort(matches)

		return "", &AmbiguousPostIDError{Prefix: clean, Matches: matches}
	}

	return "", nil
}

func (u *User) recordSentIDs(channelID, msgID, parentID string, toUser bool) {
	key := channelID
	if toUser && u.br != nil {
		key = cmp.Or(u.br.GetDMChannelID(u.ctx, channelID), u.br.GetChannelID(u.ctx, channelID, ""), channelID)
	}

	u.recordSeenID(key, parentID, false)
	u.recordSeenID(key, msgID, true)
}

func formatAmbiguousIDError(prefix string, matches []string) string {
	stripDollar := !strings.HasPrefix(prefix, "$")

	normalized := make([]string, len(matches))
	for i, m := range matches {
		if stripDollar {
			normalized[i] = strings.TrimPrefix(m, "$")
		} else {
			normalized[i] = m
		}
	}

	displayLen := len(prefix) + 2

	for _, m := range normalized {
		for _, other := range normalized {
			if m == other {
				continue
			}

			common := 0
			for common < len(m) && common < len(other) && m[common] == other[common] {
				common++
			}

			displayLen = max(displayLen, common+1)
		}
	}

	formatted := make([]string, len(normalized))
	for i, m := range normalized {
		if displayLen < len(m) {
			formatted[i] = m[:displayLen]
		} else {
			formatted[i] = m
		}
	}

	return fmt.Sprintf("ambiguous ID %q matches: %s (use more characters)", prefix, strings.Join(formatted, ", "))
}

func (u *User) takeDirtyShortIDs() map[string]map[string]int64 {
	u.shortIDMu.Lock()
	defer u.shortIDMu.Unlock()

	var pending map[string]map[string]int64

	for chID, ch := range u.shortIDs {
		if len(ch.dirty) == 0 {
			continue
		}

		if pending == nil {
			pending = make(map[string]map[string]int64)
		}

		pending[chID] = ch.dirty
		ch.dirty = make(map[string]int64)
	}

	if len(pending) > 0 {
		u.shortIDInFlight = pending
	}

	return pending
}

func (u *User) finishShortIDFlush(pending map[string]map[string]int64, requeue bool) {
	u.shortIDMu.Lock()
	defer u.shortIDMu.Unlock()

	u.shortIDInFlight = nil

	if !requeue {
		return
	}

	for chID, entries := range pending {
		ch := u.shortIDs[chID]
		if ch == nil {
			continue
		}

		for id, seenAt := range entries {
			if _, exists := ch.dirty[id]; !exists {
				ch.dirty[id] = seenAt
			}
		}

		if len(ch.dirty) > shortIDDBLimit {
			trimDirtyShortIDs(ch.dirty, shortIDDBLimit)
		}
	}
}

func (u *User) flushShortIDs() {
	pending := u.takeDirtyShortIDs()
	if len(pending) == 0 {
		return
	}

	db := u.getDB()
	if db == nil {
		u.finishShortIDFlush(pending, false)
		return
	}

	proto := u.currentProtocol()
	if proto == "" {
		u.finishShortIDFlush(pending, false)
		return
	}

	err := db.Update(func(tx *bolt.Tx) error {
		userBucket, err2 := tx.CreateBucketIfNotExists(u.dbBucketName())
		if err2 != nil {
			return err2
		}

		root, err2 := userBucket.CreateBucketIfNotExists(seenIDsBucketName(proto))
		if err2 != nil {
			return err2
		}

		for chID, entries := range pending {
			chBucket, err2 := root.CreateBucketIfNotExists([]byte(chID))
			if err2 != nil {
				return err2
			}

			for id, seenAt := range entries {
				tsBuf := make([]byte, 8)
				binary.LittleEndian.PutUint64(tsBuf, uint64(max(seenAt, 0)))

				err2 = chBucket.Put([]byte(id), tsBuf)
				if err2 != nil {
					return err2
				}
			}

			pruneSeenChannelBucket(chBucket, shortIDDBLimit)
		}

		return nil
	})
	if err != nil {
		logger.Debugf("short IDs flush failed: %v", err)
		u.finishShortIDFlush(pending, true)

		return
	}

	u.finishShortIDFlush(pending, false)
}

func pruneSeenChannelBucket(b *bolt.Bucket, limit int) {
	type kv struct {
		key    []byte
		seenAt uint64
	}

	all := make([]kv, 0, max(b.Stats().KeyN, 0))

	c := b.Cursor()
	for k, v := c.First(); k != nil; k, v = c.Next() {
		var ts uint64
		if len(v) == 8 {
			ts = binary.LittleEndian.Uint64(v)
		}

		all = append(all, kv{key: bytes.Clone(k), seenAt: ts})
	}

	if len(all) <= limit {
		return
	}

	slices.SortFunc(all, func(a, b kv) int {
		if a.seenAt < b.seenAt {
			return -1
		}

		if a.seenAt > b.seenAt {
			return 1
		}

		return bytes.Compare(a.key, b.key)
	})

	for _, item := range all[:len(all)-limit] {
		_ = b.Delete(item.key)
	}
}

func (u *User) clearChannelShortIDs(channelID string) {
	u.shortIDMu.Lock()
	delete(u.shortIDs, channelID)
	u.shortIDMu.Unlock()
}

func (u *User) clearAllShortIDs() {
	u.shortIDMu.Lock()
	clear(u.shortIDs)
	u.shortIDInFlight = nil
	u.shortIDMu.Unlock()
}

func isAmbiguousPostIDErr(err error) bool {
	var ambErr *AmbiguousPostIDError
	return errors.As(err, &ambErr)
}
