package irckit

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/42wim/matterircd/bridge"
)

const (
	shortIDMemLimit        = 4096
	shortIDDBLimit         = 8192
	shortIDFileDedupLimit  = 2048
	shortIDMinPrefix       = 2
	shortIDMaxAmbigMatches = 5
	// shortIDBloomWords is 1024 * 64 = 65,536 bits (8 KB) per DB-backed channel.
	// With k = 4 probes (Kirsch-Mitzenmacher double hashing), false-positive rate
	// stays ~2.4% even at the full shortIDDBLimit (8,192 keys).
	shortIDBloomWords         = 1024
	shortIDBloomMask          = shortIDBloomWords*64 - 1
	shortIDBloomHashes        = 4
	shortIDBloomMinRebuildLen = 4
	shortIDBloomRebuildStreak = 4
)

type shortIDEntry struct {
	seenAt    int64
	delivered bool
}

type channelShortIDs struct {
	entries   map[string]shortIDEntry
	order     []string
	orderHead int
	dirty     map[string]int64
	byPrefix  map[string][]string

	deliveredFiles     map[string]struct{}
	deliveredFileOrder []string
	deliveredFileHead  int

	dbGen             uint64
	dbBloomLoaded     bool
	dbEmpty           bool
	dbBloomLen        int
	dbBloomLongerHits uint8
	dbBloom           *[shortIDBloomWords]uint64
}

func shortIDPrefixKey(s string) string {
	end := shortIDPrefixOffset(s) + shortIDMinPrefix
	if len(s) < end {
		return s
	}

	return s[:end]
}

func (ch *channelShortIDs) addToPrefixIndex(id string) {
	if ch.byPrefix == nil {
		ch.byPrefix = make(map[string][]string)
	}

	key := shortIDPrefixKey(id)
	bucket := ch.byPrefix[key]

	if slices.Contains(bucket, id) {
		return
	}

	ch.byPrefix[key] = append(bucket, id)
}

func (ch *channelShortIDs) removeFromPrefixIndex(id string) {
	if ch.byPrefix == nil {
		return
	}

	key := shortIDPrefixKey(id)

	bucket, ok := ch.byPrefix[key]
	if !ok {
		return
	}

	idx := slices.Index(bucket, id)
	if idx < 0 {
		return
	}

	last := len(bucket) - 1
	bucket[idx] = bucket[last]
	bucket[last] = ""
	bucket = bucket[:last]

	if len(bucket) == 0 {
		delete(ch.byPrefix, key)
	} else {
		ch.byPrefix[key] = bucket
	}
}

func bloomHashes(s string) (uint64, uint64) {
	const (
		fnvOffset = 14695981039346656037
		fnvPrime  = 1099511628211
		mixOffset = 0x9e3779b97f4a7c15
		mixPrime  = 0xbf58476d1ce4e5b9
	)

	var (
		h1 uint64 = fnvOffset
		h2 uint64 = mixOffset
	)

	for i := range len(s) {
		b := uint64(s[i])
		h1 = (h1 ^ b) * fnvPrime
		h2 = (h2 ^ b) * mixPrime
	}

	h1 ^= h1 >> 33
	h2 ^= h2 >> 29

	return h1, h2 | 1
}

func bloomHashesBytes(bs []byte) (uint64, uint64) {
	const (
		fnvOffset = 14695981039346656037
		fnvPrime  = 1099511628211
		mixOffset = 0x9e3779b97f4a7c15
		mixPrime  = 0xbf58476d1ce4e5b9
	)

	var (
		h1 uint64 = fnvOffset
		h2 uint64 = mixOffset
	)

	for _, c := range bs {
		b := uint64(c)
		h1 = (h1 ^ b) * fnvPrime
		h2 = (h2 ^ b) * mixPrime
	}

	h1 ^= h1 >> 33
	h2 ^= h2 >> 29

	return h1, h2 | 1
}

func bloomAdd(bloom *[shortIDBloomWords]uint64, h1, h2 uint64) {
	for i := range uint64(shortIDBloomHashes) {
		bit := (h1 + i*h2) & shortIDBloomMask
		bloom[bit>>6] |= 1 << (bit & 63)
	}
}

func bloomAddString(bloom *[shortIDBloomWords]uint64, s string) {
	h1, h2 := bloomHashes(s)
	bloomAdd(bloom, h1, h2)
}

func bloomAddBytes(bloom *[shortIDBloomWords]uint64, bs []byte) {
	h1, h2 := bloomHashesBytes(bs)
	bloomAdd(bloom, h1, h2)
}

func bloomMayContain(bloom *[shortIDBloomWords]uint64, s string) bool {
	h1, h2 := bloomHashes(s)
	for i := range uint64(shortIDBloomHashes) {
		bit := (h1 + i*h2) & shortIDBloomMask
		if bloom[bit>>6]&(1<<(bit&63)) == 0 {
			return false
		}
	}

	return true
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
			entries:  make(map[string]shortIDEntry),
			dirty:    make(map[string]int64),
			byPrefix: make(map[string][]string),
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
	ch.dirty[fullID] = now
	ch.addToPrefixIndex(fullID)

	if len(ch.order) < shortIDMemLimit {
		ch.order = append(ch.order, fullID)
	} else {
		oldID := ch.order[ch.orderHead]
		ch.order[ch.orderHead] = fullID
		ch.orderHead = (ch.orderHead + 1) % shortIDMemLimit

		delete(ch.entries, oldID)

		if _, stillDirty := ch.dirty[oldID]; !stillDirty {
			ch.removeFromPrefixIndex(oldID)
		}
	}

	if len(ch.dirty) > shortIDDBLimit {
		trimDirtyShortIDs(ch, shortIDDBLimit)
	}
}

func trimDirtyShortIDs(ch *channelShortIDs, limit int) {
	dirty := ch.dirty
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

		if _, inMem := ch.entries[item.id]; !inMem {
			ch.removeFromPrefixIndex(item.id)
		}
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

func (u *User) hasDeliveredFile(channelID, msgID string, f *bridge.File) bool {
	if u == nil || channelID == "" || msgID == "" || f == nil {
		return false
	}

	key := replayFileKey(msgID, f)

	u.shortIDMu.Lock()
	defer u.shortIDMu.Unlock()

	ch := u.shortIDs[channelID]
	if ch == nil || len(ch.deliveredFiles) == 0 {
		return false
	}

	_, ok := ch.deliveredFiles[key]

	return ok
}

func (u *User) recordDeliveredFiles(channelID, msgID string, files []*bridge.File) {
	if u == nil || channelID == "" || msgID == "" || len(files) == 0 {
		return
	}

	u.shortIDMu.Lock()
	defer u.shortIDMu.Unlock()

	if u.shortIDs == nil {
		u.shortIDs = make(map[string]*channelShortIDs)
	}

	ch := u.shortIDs[channelID]
	if ch == nil {
		ch = &channelShortIDs{
			entries:  make(map[string]shortIDEntry),
			dirty:    make(map[string]int64),
			byPrefix: make(map[string][]string),
		}
		u.shortIDs[channelID] = ch
	}

	if ch.deliveredFiles == nil {
		ch.deliveredFiles = make(map[string]struct{})
	}

	for _, f := range files {
		if f == nil {
			continue
		}

		recordBoundedID(ch.deliveredFiles, &ch.deliveredFileOrder, &ch.deliveredFileHead, replayFileKey(msgID, f), shortIDFileDedupLimit)
	}
}

func channelHasOtherID(ch *channelShortIDs, prefix, excludeID string) bool {
	if ch == nil {
		return false
	}

	if ch.byPrefix != nil && len(prefix) >= shortIDPrefixOffset(prefix)+shortIDMinPrefix {
		for _, id := range ch.byPrefix[shortIDPrefixKey(prefix)] {
			if id != excludeID && strings.HasPrefix(id, prefix) {
				return true
			}
		}

		return false
	}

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

	return false
}

func (u *User) hasOtherIDInMemoryLocked(channelID, prefix, excludeID string) bool {
	if channelHasOtherID(u.shortIDs[channelID], prefix, excludeID) {
		return true
	}

	for id := range u.shortIDInFlight[channelID] {
		if id != excludeID && strings.HasPrefix(id, prefix) {
			return true
		}
	}

	return false
}

func checkDBBloomLocked(ch *channelShortIDs, prefix string) (bool, bool) {
	if ch == nil {
		return false, false
	}

	if !ch.dbBloomLoaded {
		return false, true
	}

	if ch.dbEmpty {
		return true, false
	}

	if ch.dbBloom == nil || len(prefix) < ch.dbBloomLen {
		ch.dbBloomLongerHits = 0

		return false, true
	}

	// Avoid permanently latching dbBloomLen down to a very short prefix (e.g. 2-3 chars)
	// if subsequent lookups consistently use longer prefixes.
	if len(prefix) > ch.dbBloomLen && ch.dbBloomLen < shortIDBloomMinRebuildLen {
		ch.dbBloomLongerHits++
		if ch.dbBloomLongerHits >= shortIDBloomRebuildStreak {
			ch.dbBloomLongerHits = 0

			return false, true
		}
	} else {
		ch.dbBloomLongerHits = 0
	}

	return !bloomMayContain(ch.dbBloom, prefix[:ch.dbBloomLen]), false
}

func (u *User) hasOtherIDWithPrefix(channelID, prefix, excludeID string) bool {
	u.shortIDMu.Lock()

	if u.hasOtherIDInMemoryLocked(channelID, prefix, excludeID) {
		u.shortIDMu.Unlock()

		return true
	}

	ch := u.shortIDs[channelID]
	definitiveMiss, needBuildBloom := checkDBBloomLocked(ch, prefix)

	var gen uint64
	if ch != nil {
		gen = ch.dbGen
	}

	u.shortIDMu.Unlock()

	if definitiveMiss {
		return false
	}

	db, proto, bucket, ok := u.currentShortIDTarget()
	if !ok {
		return false
	}

	if needBuildBloom {
		return u.loadDBBloomAndCheck(db, proto, bucket, channelID, prefix, excludeID, ch, gen)
	}

	return u.hasOtherIDInDB(db, proto, bucket, channelID, prefix, excludeID)
}

func (u *User) currentShortIDTarget() (*bolt.DB, string, []byte, bool) {
	return u.shortIDTargetFor(u.currentBridge())
}

func (u *User) shortIDTargetFor(br bridge.Bridger) (*bolt.DB, string, []byte, bool) {
	if br == nil {
		return nil, "", nil, false
	}

	proto := br.Protocol()
	if proto == "" {
		return nil, "", nil, false
	}

	db := u.getDB(proto)
	if db == nil {
		return nil, "", nil, false
	}

	return db, proto, u.dbBucketNameFor(proto), true
}

func (u *User) hasOtherIDInDB(db *bolt.DB, proto string, bucket []byte, channelID, prefix, excludeID string) bool {
	var found bool

	prefixBytes := []byte(prefix)
	excludeBytes := []byte(excludeID)

	_ = db.View(func(tx *bolt.Tx) error {
		b := seenChannelBucket(tx, bucket, proto, channelID)
		if b == nil {
			return nil
		}

		c := b.Cursor()
		for k, _ := c.Seek(prefixBytes); k != nil && bytes.HasPrefix(k, prefixBytes); k, _ = c.Next() {
			if !bytes.Equal(k, excludeBytes) {
				found = true
				return nil
			}
		}

		return nil
	})

	return found
}

func (u *User) loadDBBloomAndCheck(db *bolt.DB, proto string, bucket []byte, channelID, prefix, excludeID string, ch *channelShortIDs, gen uint64) bool {
	var (
		found        bool
		empty        bool
		bloom        *[shortIDBloomWords]uint64
		bloomLen     = len(prefix)
		prefixBytes  = []byte(prefix)
		excludeBytes = []byte(excludeID)
	)

	err := db.View(func(tx *bolt.Tx) error {
		b := seenChannelBucket(tx, bucket, proto, channelID)
		if b == nil {
			empty = true
			return nil
		}

		c := b.Cursor()
		k, _ := c.First()

		if k == nil {
			empty = true
			return nil
		}

		bloom = new([shortIDBloomWords]uint64)

		for ; k != nil; k, _ = c.Next() {
			if len(k) >= bloomLen {
				bloomAddBytes(bloom, k[:bloomLen])
			}

			if !found && bytes.HasPrefix(k, prefixBytes) && !bytes.Equal(k, excludeBytes) {
				found = true
			}
		}

		return nil
	})
	if err != nil {
		return found
	}

	u.shortIDMu.Lock()
	if u.shortIDs[channelID] == ch && ch.dbGen == gen {
		ch.dbBloomLoaded = true
		ch.dbEmpty = empty
		ch.dbBloom = bloom
		ch.dbBloomLen = bloomLen
		ch.dbBloomLongerHits = 0
	}
	u.shortIDMu.Unlock()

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

func seenChannelBucket(tx *bolt.Tx, bucket []byte, proto, channelID string) *bolt.Bucket {
	userBucket := tx.Bucket(bucket)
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

func scanChannelShortIDs(ch *channelShortIDs, prefix string, addMatch func(string) bool) bool {
	if _, exact := ch.entries[prefix]; exact {
		return addMatch(prefix)
	}

	if _, exact := ch.dirty[prefix]; exact {
		return addMatch(prefix)
	}

	if ch.byPrefix != nil && len(prefix) >= shortIDPrefixOffset(prefix)+shortIDMinPrefix {
		for _, id := range ch.byPrefix[shortIDPrefixKey(prefix)] {
			if strings.HasPrefix(id, prefix) && addMatch(id) {
				return true
			}
		}

		return false
	}

	return scanIDMap(ch.entries, prefix, addMatch) || scanIDMap(ch.dirty, prefix, addMatch)
}

func (u *User) scanShortIDsMemoryLocked(channelID, prefix string, addMatch func(string) bool) bool {
	if channelID != "" {
		if ch := u.shortIDs[channelID]; ch != nil && scanChannelShortIDs(ch, prefix, addMatch) {
			return true
		}

		if inFlight := u.shortIDInFlight[channelID]; len(inFlight) > 0 && scanIDMap(inFlight, prefix, addMatch) {
			return true
		}

		return false
	}

	for _, ch := range u.shortIDs {
		if scanChannelShortIDs(ch, prefix, addMatch) {
			return true
		}
	}

	for _, inFlight := range u.shortIDInFlight {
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
		if len(matches) == 1 && matches[0] == prefix {
			return matches, true
		}

		if u.hasExactShortIDDB(channelID, prefix) {
			return []string{prefix}, true
		}

		return matches, false
	}

	u.scanShortIDsDB(channelID, prefix, addMatch)

	if len(matches) == 1 && matches[0] == prefix {
		return matches, true
	}

	if len(matches) >= shortIDMaxAmbigMatches && u.hasExactShortIDDB(channelID, prefix) {
		return []string{prefix}, true
	}

	return matches, false
}

func (u *User) scanShortIDsDB(channelID, prefix string, addMatch func(string) bool) {
	db, proto, bucket, ok := u.currentShortIDTarget()
	if !ok {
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
		userBucket := tx.Bucket(bucket)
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

func channelHasExactID(ch *channelShortIDs, id string) bool {
	if ch == nil {
		return false
	}

	if _, ok := ch.entries[id]; ok {
		return true
	}

	_, ok := ch.dirty[id]

	return ok
}

func (u *User) hasExactShortIDMemoryLocked(channelID, id string) bool {
	if channelID != "" {
		if channelHasExactID(u.shortIDs[channelID], id) {
			return true
		}

		_, ok := u.shortIDInFlight[channelID][id]

		return ok
	}

	for _, ch := range u.shortIDs {
		if channelHasExactID(ch, id) {
			return true
		}
	}

	for _, inFlight := range u.shortIDInFlight {
		if _, ok := inFlight[id]; ok {
			return true
		}
	}

	return false
}

func (u *User) hasExactShortIDDB(channelID, id string) bool {
	db, proto, bucket, ok := u.currentShortIDTarget()
	if !ok {
		return false
	}

	key := []byte(id)
	found := false

	_ = db.View(func(tx *bolt.Tx) error {
		userBucket := tx.Bucket(bucket)
		if userBucket == nil {
			return nil
		}

		root := userBucket.Bucket(seenIDsBucketName(proto))
		if root == nil {
			return nil
		}

		if channelID != "" {
			if chBucket := root.Bucket([]byte(channelID)); chBucket != nil && chBucket.Get(key) != nil {
				found = true
			}

			return nil
		}

		c := root.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			if v != nil {
				continue
			}

			if chBucket := root.Bucket(k); chBucket != nil && chBucket.Get(key) != nil {
				found = true
				return nil
			}
		}

		return nil
	})

	return found
}

func (u *User) hasExactShortID(channelID, id string) bool {
	u.shortIDMu.Lock()
	found := u.hasExactShortIDMemoryLocked(channelID, id)
	u.shortIDMu.Unlock()

	if found {
		return true
	}

	return u.hasExactShortIDDB(channelID, id)
}

func (u *User) lookupExactShortID(channelID, clean string) string {
	if u == nil || clean == "" {
		return ""
	}

	if u.hasExactShortID(channelID, clean) {
		return clean
	}

	if !strings.HasPrefix(clean, "$") && u.currentProtocol() == serviceMatrix && u.hasExactShortID(channelID, "$"+clean) {
		return "$" + clean
	}

	return ""
}

func (u *User) shortIDResolveMinPrefix(hasEllipsis bool) int {
	if hasEllipsis {
		return shortIDMinPrefix
	}

	br := u.currentBridge()
	if br == nil {
		return 0
	}

	brCfg := br.BridgeConfig()
	if brCfg == nil || brCfg.ShortenThreadID <= 0 {
		return 0
	}

	return max(brCfg.ShortenThreadID, shortIDMinPrefix)
}

func (u *User) resolveShortID(channelID, raw string) (string, error) {
	if u == nil {
		return "", nil
	}

	trimmed := strings.TrimSpace(raw)
	clean, hasEllipsis := strings.CutSuffix(trimmed, "…")

	if clean == "" || clean == "!!" || clean == "!$" {
		return "", nil
	}

	minPrefix := u.shortIDResolveMinPrefix(hasEllipsis)
	if minPrefix == 0 || len(clean) < shortIDPrefixOffset(clean)+minPrefix {
		return u.lookupExactShortID(channelID, clean), nil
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

func (u *User) resolveSentDMKey(ctx context.Context, br bridge.Bridger, channelID string) (string, bool) {
	dmKey := br.GetDMChannelID(ctx, channelID)
	if u.isSessionStale(br, ctx) {
		return "", false
	}

	if dmKey != "" {
		return dmKey, true
	}

	dmKey = br.GetChannelID(ctx, channelID, "")
	if u.isSessionStale(br, ctx) {
		return "", false
	}

	if dmKey != "" {
		return dmKey, true
	}

	return channelID, true
}

func (u *User) recordSentIDs(ctx context.Context, br bridge.Bridger, channelID, msgID, parentID string, toUser bool) {
	key := channelID

	if toUser && br != nil {
		var ok bool

		key, ok = u.resolveSentDMKey(ctx, br, channelID)
		if !ok {
			return
		}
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

		for id := range pending[chID] {
			if _, inMem := ch.entries[id]; !inMem {
				ch.removeFromPrefixIndex(id)
			}
		}
	}

	if len(pending) > 0 {
		u.shortIDInFlight = pending
	}

	return pending
}

func recordFlushedBloomLocked(ch *channelShortIDs, entries map[string]int64, pruned bool) {
	ch.dbGen++

	if !ch.dbBloomLoaded {
		return
	}

	if ch.dbEmpty || pruned {
		ch.dbBloomLoaded = false
		ch.dbEmpty = false
		ch.dbBloom = nil
		ch.dbBloomLongerHits = 0

		return
	}

	if ch.dbBloom == nil || ch.dbBloomLen <= 0 {
		return
	}

	for id := range entries {
		if len(id) >= ch.dbBloomLen {
			bloomAddString(ch.dbBloom, id[:ch.dbBloomLen])
		}
	}
}

func requeuePendingLocked(ch *channelShortIDs, entries map[string]int64) {
	for id, seenAt := range entries {
		if _, exists := ch.dirty[id]; !exists {
			ch.dirty[id] = seenAt
		}

		if _, inMem := ch.entries[id]; !inMem {
			ch.addToPrefixIndex(id)
		}
	}

	if len(ch.dirty) > shortIDDBLimit {
		trimDirtyShortIDs(ch, shortIDDBLimit)
	}
}

func (u *User) finishShortIDFlush(pending map[string]map[string]int64, pruned map[string]struct{}, requeue bool) {
	u.shortIDMu.Lock()
	defer u.shortIDMu.Unlock()

	u.shortIDInFlight = nil

	for chID, entries := range pending {
		ch := u.shortIDs[chID]
		if ch == nil {
			continue
		}

		if requeue {
			requeuePendingLocked(ch, entries)
		} else {
			_, wasPruned := pruned[chID]
			recordFlushedBloomLocked(ch, entries, wasPruned)
		}
	}
}

func putChannelShortIDs(chBucket *bolt.Bucket, entries map[string]int64) error {
	tsSlab := make([]byte, len(entries)*8)
	idx := 0

	for id, seenAt := range entries {
		tsBuf := tsSlab[idx*8 : (idx+1)*8]
		binary.LittleEndian.PutUint64(tsBuf, uint64(max(seenAt, 0)))

		idx++

		err := chBucket.Put([]byte(id), tsBuf)
		if err != nil {
			return err
		}
	}

	return nil
}

func (u *User) flushShortIDs() {
	u.flushShortIDsFor(u.currentBridge())
}

func (u *User) flushShortIDsFor(br bridge.Bridger) {
	u.shortIDFlushMu.Lock()
	defer u.shortIDFlushMu.Unlock()

	pending := u.takeDirtyShortIDs()
	if len(pending) == 0 {
		return
	}

	db, proto, bucket, ok := u.shortIDTargetFor(br)
	if !ok {
		u.finishShortIDFlush(pending, nil, false)
		return
	}

	var pruned map[string]struct{}

	err := db.Update(func(tx *bolt.Tx) error {
		userBucket, err2 := tx.CreateBucketIfNotExists(bucket)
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

			err2 = putChannelShortIDs(chBucket, entries)
			if err2 != nil {
				return err2
			}

			if pruneSeenChannelBucket(chBucket, shortIDDBLimit) {
				if pruned == nil {
					pruned = make(map[string]struct{})
				}

				pruned[chID] = struct{}{}
			}
		}

		return nil
	})
	recordBoltShortIDFlush(err)

	if err != nil {
		logger.Debugf("short IDs flush failed: %v", err)
		u.finishShortIDFlush(pending, nil, true)

		return
	}

	u.finishShortIDFlush(pending, pruned, false)
}

func pruneSeenChannelBucket(b *bolt.Bucket, limit int) bool {
	count := 0

	c := b.Cursor()
	for k, _ := c.First(); k != nil; k, _ = c.Next() {
		count++
	}

	if count <= limit {
		return false
	}

	type kv struct {
		key    []byte
		seenAt uint64
	}

	all := make([]kv, 0, count)

	for k, v := c.First(); k != nil; k, v = c.Next() {
		var ts uint64
		if len(v) == 8 {
			ts = binary.LittleEndian.Uint64(v)
		}

		all = append(all, kv{key: bytes.Clone(k), seenAt: ts})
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

	return true
}

func (u *User) clearChannelShortIDs(channelID string) {
	u.shortIDMu.Lock()
	delete(u.shortIDs, channelID)
	u.shortIDMu.Unlock()
}

func (u *User) clearAllShortIDs() {
	u.shortIDFlushMu.Lock()
	defer u.shortIDFlushMu.Unlock()

	u.shortIDMu.Lock()
	clear(u.shortIDs)
	u.shortIDInFlight = nil
	u.shortIDMu.Unlock()
}

func isAmbiguousPostIDErr(err error) bool {
	var ambErr *AmbiguousPostIDError
	return errors.As(err, &ambErr)
}
