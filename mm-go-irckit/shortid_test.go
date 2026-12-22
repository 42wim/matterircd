package irckit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/sorcix/irc"
)

func TestShortenThreadIDAndAutoExtend(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	id1 := "6d4ml89abc1234567890abcdef"
	id2 := "6d4mx99def1234567890abcdef"
	mx1 := "$AbCdEfGhIjKlMnOpQrStUvWxYz0123456789abcdef"
	mx2 := "$AbCdZzGhIjKlMnOpQrStUvWxYz0123456789abcdef"

	u.recordSeenID("ch1", id1, true)

	if got := u.shortenThreadID("ch1", id1, 3, false); got != "6d4" {
		t.Fatalf("expected 6d4, got %q", got)
	}

	if got := u.shortenThreadID("ch1", id1, 3, true); got != "6d4…" {
		t.Fatalf("expected 6d4…, got %q", got)
	}

	// Recording a colliding ID causes auto-extension to the shortest unique prefix.
	u.recordSeenID("ch1", id2, true)

	if got := u.shortenThreadID("ch1", id2, 3, false); got != "6d4mx" {
		t.Fatalf("expected auto-extended 6d4mx, got %q", got)
	}

	if got := u.shortenThreadID("ch1", id1, 3, true); got != "6d4ml…" {
		t.Fatalf("expected auto-extended 6d4ml…, got %q", got)
	}

	// Matrix leading '$' is stripped on display and re-added transparently on input.
	mxBr := &replayTestBridge{protocol: serviceMatrix}
	mxUser, _ := newTestUserBridge(t, "ShortenThreadID = 3\n", mxBr)

	mxUser.recordSeenID("ch1", mx1, true)

	if got := mxUser.shortenThreadID("ch1", mx1, 3, false); got != "AbC" {
		t.Fatalf("expected AbC, got %q", got)
	}

	mxUser.recordSeenID("ch1", mx2, true)

	if got := mxUser.shortenThreadID("ch1", mx2, 3, false); got != "AbCdZ" {
		t.Fatalf("expected auto-extended AbCdZ, got %q", got)
	}

	resolved, err := mxUser.resolveShortID("ch1", "AbCdZ")
	if err != nil {
		t.Fatalf("unexpected error resolving Matrix short ID without '$': %v", err)
	}

	if resolved != mx2 {
		t.Fatalf("expected %q, got %q", mx2, resolved)
	}

	resolvedWithDollar, err := mxUser.resolveShortID("ch1", "$AbCdE")
	if err != nil {
		t.Fatalf("unexpected error resolving Matrix short ID with '$': %v", err)
	}

	if resolvedWithDollar != mx1 {
		t.Fatalf("expected %q, got %q", mx1, resolvedWithDollar)
	}

	// ShortenThreadID = 1 clamps to shortIDMinPrefix (2) so displayed IDs stay resolvable.
	if got := u.shortenThreadID("ch1", "xyz9876543210abcdefghijklm", 1, false); got != "xy" {
		t.Fatalf("expected clamped 2-char prefix xy, got %q", got)
	}
}

func TestShortIDEvictedDirtyStillSearchableAndRepliedClearAmbiguous(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "ShortenThreadID = 3\n", br)

	oldID := "abc11111111111111111111111"
	newID := "abc22222222222222222222222"

	u.recordSeenID("ch1", oldID, true)
	// Simulate eviction from ch.entries while still pending in ch.dirty.
	u.shortIDMu.Lock()
	delete(u.shortIDs["ch1"].entries, oldID)
	u.shortIDMu.Unlock()

	u.recordSeenID("ch1", newID, true)

	if got := u.shortenThreadID("ch1", newID, 3, false); got != "abc2" {
		t.Fatalf("expected collision with pending dirty ID to auto-extend to abc2, got %q", got)
	}

	_, err := u.resolveShortID("ch1", "abc")
	if !isAmbiguousPostIDErr(err) {
		t.Fatalf("expected AmbiguousPostIDError against pending dirty ID, got %v", err)
	}

	// REPLIED CLEAR must propagate ambiguity without deleting any tracked threads.
	u.repliedMu.Lock()
	u.repliedThreads["ch1"] = []string{oldID, newID}
	u.repliedMu.Unlock()

	removed, err := u.removeRepliedThreads("ch1", []string{"abc"})
	if !isAmbiguousPostIDErr(err) {
		t.Fatalf("expected AmbiguousPostIDError from removeRepliedThreads, got %v", err)
	}

	if removed != 0 {
		t.Fatalf("expected 0 removed on ambiguity, got %d", removed)
	}

	u.repliedMu.Lock()
	remaining := len(u.repliedThreads["ch1"])
	u.repliedMu.Unlock()

	if remaining != 2 {
		t.Fatalf("expected both replied threads preserved after ambiguity error, got %d", remaining)
	}
}

func TestResolveShortIDUniqueAndAmbiguous(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "ShortenThreadID = 3\n", br)

	id1 := "6d4ml89abc1234567890abcdef"
	id2 := "6d4mx99def1234567890abcdef"

	u.recordSeenID("ch1", id1, true)
	u.recordSeenID("ch1", id2, true)

	got, err := u.resolveShortID("ch1", "6d4ml…")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got != id1 {
		t.Fatalf("expected %q, got %q", id1, got)
	}

	_, err = u.resolveShortID("ch1", "6d4")
	if !isAmbiguousPostIDErr(err) {
		t.Fatalf("expected AmbiguousPostIDError, got %v", err)
	}

	if !strings.Contains(err.Error(), "6d4ml") || !strings.Contains(err.Error(), "6d4mx") {
		t.Fatalf("expected both colliding candidates in error, got %q", err.Error())
	}

	rewritten, err := u.resolvePostIDRefs(nil, "ch1", "@@6d4ml hello")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if rewritten != "@@"+id1+" hello" {
		t.Fatalf("expected rewritten reply, got %q", rewritten)
	}

	rewritten, err = u.resolvePostIDRefs(nil, "ch1", "s/6d4mx/fixed")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if rewritten != "s/"+id2+"/fixed" {
		t.Fatalf("expected rewritten modify, got %q", rewritten)
	}

	_, err = u.resolvePostIDRefs(nil, "ch1", "@@6d4 hello")
	if !isAmbiguousPostIDErr(err) {
		t.Fatalf("expected ambiguity error from resolvePostIDRefs, got %v", err)
	}
}

func TestShortIDDeliveredTrackingAndBoltDBPersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "shortid.db")

	db, err := bolt.Open(dbPath, 0o600, nil)
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	defer db.Close()

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "ShortenThreadID = 5\n", br)
	u.lastViewedDBs = map[string]*bolt.DB{serviceMattermost: db}

	parentID := "parent1234567890abcdefghij"
	childID := "child9876543210abcdefghijk"

	// Indexing parentID does not mark it delivered until the message itself arrives.
	u.recordSeenID("ch1", parentID, false)
	u.recordSeenID("ch1", childID, true)

	if u.hasDeliveredID("ch1", parentID) {
		t.Fatal("expected parentID not to be marked delivered")
	}

	if !u.hasDeliveredID("ch1", childID) {
		t.Fatal("expected childID to be marked delivered")
	}

	u.recordSeenID("ch1", parentID, true)

	if !u.hasDeliveredID("ch1", parentID) {
		t.Fatal("expected parentID to be marked delivered after message delivery")
	}

	// Flush to BoltDB, clear in-memory cache, and verify resolution still works from BoltDB.
	u.flushShortIDs()
	u.clearAllShortIDs()

	got, err := u.resolveShortID("ch1", "parent")
	if err != nil {
		t.Fatalf("unexpected error resolving from BoltDB: %v", err)
	}

	if got != parentID {
		t.Fatalf("expected %q from BoltDB, got %q", parentID, got)
	}

	// Verify distinct per-ID timestamps and pruning on newly inserted BoltDB keys.
	err = db.Update(func(tx *bolt.Tx) error {
		b, err2 := tx.CreateBucketIfNotExists([]byte("prune_test"))
		if err2 != nil {
			return err2
		}

		for i, id := range []string{"id1", "id2", "id3", "id4"} {
			buf := make([]byte, 8)
			buf[0] = byte(i + 1)

			err2 = b.Put([]byte(id), buf)
			if err2 != nil {
				return err2
			}
		}

		pruneSeenChannelBucket(b, 2)

		if b.Get([]byte("id1")) != nil || b.Get([]byte("id2")) != nil {
			t.Fatal("expected oldest keys id1 and id2 to be pruned")
		}

		if b.Get([]byte("id3")) == nil || b.Get([]byte("id4")) == nil {
			t.Fatal("expected newest keys id3 and id4 to be retained")
		}

		return nil
	})
	if err != nil {
		t.Fatalf("prune test failed: %v", err)
	}
}

type formatterTestBridge struct {
	*replayTestBridge
}

func (b *formatterTestBridge) FormatterConfig() *config.FormatterConfig {
	if b.cfg != nil {
		return &b.cfg.Mattermost().Formatter
	}

	return &config.FormatterConfig{}
}

func TestPrefixContextHideThreadIDPrefix(t *testing.T) {
	parentID := "t3rotutjppy9jrehxaeaohkj7c"
	childID := "gegpd9ijq7nb3xs4tugaubptgh"

	brHidden := &formatterTestBridge{replayTestBridge: &replayTestBridge{protocol: serviceMattermost}}
	uHidden, _ := newTestUserBridge(t, `
ShortenThreadID = 5
HideThreadIDPrefix = true

[mattermost]
ThreadContext = "mattermost+post"
Unicode = true
`, brHidden.replayTestBridge)

	if got := uHidden.prefixContextFor(brHidden, "ch1", parentID, "", "posted"); got != "[t3rot…]" {
		t.Fatalf("expected [t3rot…], got %q", got)
	}

	if got := uHidden.prefixContextFor(brHidden, "ch1", childID, parentID, "posted"); got != "[↪t3rot…,gegpd…]" {
		t.Fatalf("expected [↪t3rot…,gegpd…], got %q", got)
	}

	brShown := &formatterTestBridge{replayTestBridge: &replayTestBridge{protocol: serviceMattermost}}
	uShown, _ := newTestUserBridge(t, `
ShortenThreadID = 5
HideThreadIDPrefix = true

[mattermost]
ThreadContext = "mattermost+post"
HideThreadIDPrefix = false
`, brShown.replayTestBridge)

	if got := uShown.prefixContextFor(brShown, "ch1", parentID, "", "posted"); got != "[@@t3rot]" {
		t.Fatalf("expected [@@t3rot], got %q", got)
	}

	if got := uShown.prefixContextFor(brShown, "ch1", childID, parentID, "posted"); got != "[->@@t3rot,@@gegpd]" {
		t.Fatalf("expected [->@@t3rot,@@gegpd], got %q", got)
	}
}

func TestMatrixFullIDStripAndRestore(t *testing.T) {
	parentBody := "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789abcdef0"
	childBody := "ZyXwVuTsRqPoNmLkJiHgFeDcBa9876543210fedcba1"
	parentID := "$" + parentBody
	childID := "$" + childBody

	mxBr := &replayTestBridge{protocol: serviceMatrix}
	u, _ := newTestUserBridge(t, `
[matrix]
ThreadContext = "matrix+post"
`, mxBr)

	// ShortenThreadID = 0 still strips the leading '$' on display.
	if got := u.shortenThreadID("ch1", parentID, 0, false); got != parentBody {
		t.Fatalf("expected %q, got %q", parentBody, got)
	}

	if got := u.prefixContextFor(mxBr, "ch1", parentID, "", "posted"); got != "[@@"+parentBody+"]" {
		t.Fatalf("expected [@@%s], got %q", parentBody, got)
	}

	if got := u.prefixContextFor(mxBr, "ch1", childID, parentID, "posted"); got != "[->@@"+parentBody+",@@"+childBody+"]" {
		t.Fatalf("expected dual context without '$', got %q", got)
	}

	// Replying, reacting, quoting, and editing without '$' restore the leading '$'.
	cases := []struct {
		in   string
		want string
	}{
		{"@@" + parentBody + " hello", "@@" + parentID + " hello"},
		{"@@" + parentBody + " +:thumbsup:", "@@" + parentID + " +:thumbsup:"},
		{">@@" + childBody + " quoted", ">@@" + childID + " quoted"},
		{"@@" + parentBody + " >@@" + childBody + " cross", "@@" + parentID + " >@@" + childID + " cross"},
		{"s/" + childBody + "/edited", "s/" + childID + "/edited"},
		{"@@" + parentID + " still works", "@@" + parentID + " still works"},
	}

	for _, tc := range cases {
		got, err := u.resolvePostIDRefs(nil, "ch1", tc.in)
		if err != nil {
			t.Fatalf("resolvePostIDRefs(%q) error: %v", tc.in, err)
		}

		if got != tc.want {
			t.Fatalf("resolvePostIDRefs(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestMatrixLastSentColorAndV1Parsers(t *testing.T) {
	parentBody := "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789abcdef0"
	parentID := "$" + parentBody

	mxBr := &replayTestBridge{protocol: serviceMatrix}
	u, _ := newTestUserBridge(t, "", mxBr)
	u.recordSeenID("ch1", parentID, true)

	// LASTSENT strips '$' for display while hashing the canonical '$'-prefixed ID for color.
	lastSentLine := "[@@" + parentID + "] #general: hello"
	if got := colorizeLastSentLine("off", lastSentLine); got != "[@@"+parentBody+"] #general: hello" {
		t.Fatalf("colorizeLastSentLine(off) = %q", got)
	}

	wantColoredTag := formatSingleThreadContext("dark", "@@", parentBody, parentID)
	if got := colorizeLastSentLine("dark", lastSentLine); got != wantColoredTag+" #general: hello" {
		t.Fatalf("colorizeLastSentLine(dark) = %q, want %q", got, wantColoredTag+" #general: hello")
	}

	// Action parsers accept canonical Matrix v1/v2 event IDs (DNS and bracketed IPv6).
	for _, v1ID := range []string{"$143273582443PhrSn:example.org", "$143273582443PhrSn:[2001:db8::1]:8448"} {
		tid, text := parseThreadID(u, &irc.Message{Trailing: "@@" + v1ID + " reply"}, "ch1")
		if tid != v1ID || text != "reply" {
			t.Fatalf("parseThreadID(%q) = (%q, %q)", v1ID, tid, text)
		}

		if !parseReactionToMsgRegExp.MatchString("@@" + v1ID + " +:thumbsup:") {
			t.Fatalf("expected reaction parser to accept %q", v1ID)
		}

		if !parseSelfQuoteMsgRegExp.MatchString("@@" + v1ID + " >@ quoted") {
			t.Fatalf("expected self-quote parser to accept %q", v1ID)
		}

		mod := "s/" + v1ID + "/edited"
		if !parseModifyMsgRegExp.MatchString(mod) || !u.matchesModifyMsg(mod) {
			t.Fatalf("expected modify parser to accept %q", v1ID)
		}
	}
}

func TestShortIDRingEvictionAndDBBloomCollision(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "shortid_bloom.db")

	db, err := bolt.Open(dbPath, 0o600, nil)
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	defer db.Close()

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "ShortenThreadID = 5\n", br)
	u.lastViewedDBs = map[string]*bolt.DB{serviceMattermost: db}

	// Insert beyond shortIDMemLimit to exercise ring-buffer wraparound eviction.
	const extra = 50
	for i := range shortIDMemLimit + extra {
		u.recordSeenID("ch1", makeBenchPostID(i), true)
	}

	u.flushShortIDs()

	u.shortIDMu.Lock()
	ch := u.shortIDs["ch1"]
	memCount := len(ch.entries)
	orderLen := len(ch.order)
	_, oldestInMem := ch.entries[makeBenchPostID(0)]
	_, newestInMem := ch.entries[makeBenchPostID(shortIDMemLimit+extra-1)]
	u.shortIDMu.Unlock()

	if memCount != shortIDMemLimit || orderLen != shortIDMemLimit {
		t.Fatalf("expected ring-capped %d entries and order, got entries=%d order=%d", shortIDMemLimit, memCount, orderLen)
	}

	if oldestInMem || !newestInMem {
		t.Fatalf("expected oldest evicted (%v) and newest retained (%v)", oldestInMem, newestInMem)
	}

	// Colliding with an ID that was evicted from memory but persisted in BoltDB must still auto-extend.
	evictedID := makeBenchPostID(0)
	collidingID := evictedID[:6] + "zzzzzzzzzzzzzzzzzzzz"

	// First warm Bloom at length 5 with a non-colliding ID.
	if got := u.shortenThreadID("ch1", "z9q8w7e6r5t4y3u2i1o0p12345", 5, false); got != "z9q8w" {
		t.Fatalf("expected non-colliding z9q8w, got %q", got)
	}

	// Colliding ID against BoltDB-only evictedID must auto-extend past 6 chars.
	if got := u.shortenThreadID("ch1", collidingID, 5, false); got != collidingID[:7] {
		t.Fatalf("expected DB collision auto-extend to %q, got %q", collidingID[:7], got)
	}

	// Shorter requested length (< dbBloomLen) must rebuild Bloom safely and still detect collisions.
	if got := u.shortenThreadID("ch1", collidingID, 3, false); got != collidingID[:7] {
		t.Fatalf("expected shorter-length DB collision auto-extend to %q, got %q", collidingID[:7], got)
	}

	// Flushing a new ID must update the loaded Bloom so it collides even after memory eviction.
	freshDBID := "qqqqq111111111111111111111"
	u.recordSeenID("ch1", freshDBID, true)
	u.flushShortIDs()

	u.shortIDMu.Lock()
	delete(u.shortIDs["ch1"].entries, freshDBID)
	u.shortIDs["ch1"].removeFromPrefixIndex(freshDBID)
	u.shortIDMu.Unlock()

	if got := u.shortenThreadID("ch1", "qqqqq222222222222222222222", 5, false); got != "qqqqq2" {
		t.Fatalf("expected flushed ID to collide via updated Bloom (qqqqq2), got %q", got)
	}
}

func makeBenchPostID(i int) string {
	// Spreads prefixes across base36 chars like real Mattermost/Slack post IDs.
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

	a := alphabet[i%len(alphabet)]
	b := alphabet[(i/len(alphabet))%len(alphabet)]
	c := alphabet[(i/(len(alphabet)*len(alphabet)))%len(alphabet)]

	return fmt.Sprintf("%c%c%c%023d", a, b, c, i)
}

func BenchmarkShortenThreadIDMem4096(b *testing.B) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u := &User{UserInfo: &bridge.UserInfo{Nick: "bench"}, UserBridge: &UserBridge{}}
	u.br = br

	for i := range shortIDMemLimit {
		u.recordSeenID("ch1", makeBenchPostID(i), true)
	}

	target := makeBenchPostID(1234)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = u.shortenThreadID("ch1", target, 5, false)
	}
}

func BenchmarkShortenThreadIDWithBoltDB(b *testing.B) {
	dbPath := filepath.Join(b.TempDir(), "shortid_bench.db")

	db, err := bolt.Open(dbPath, 0o600, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()

	br := &replayTestBridge{protocol: serviceMattermost}
	u := &User{UserInfo: &bridge.UserInfo{Nick: "bench"}, UserBridge: &UserBridge{}}
	u.br = br
	u.lastViewedDBs = map[string]*bolt.DB{serviceMattermost: db}

	for i := range 2000 {
		u.recordSeenID("ch1", makeBenchPostID(i), true)
	}

	u.flushShortIDs()

	// New live post ID not yet in DB (the common incoming-message case).
	liveID := "z9q8w7e6r5t4y3u2i1o0p12345"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = u.shortenThreadID("ch1", liveID, 5, false)
	}
}

func BenchmarkPruneSeenChannelBucketUnderLimit(b *testing.B) {
	dbPath := filepath.Join(b.TempDir(), "prune_bench.db")

	db, err := bolt.Open(dbPath, 0o600, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()

	err = db.Update(func(tx *bolt.Tx) error {
		bkt, err2 := tx.CreateBucketIfNotExists([]byte("ch1"))
		if err2 != nil {
			return err2
		}

		for i := range 2000 {
			buf := make([]byte, 8)
			buf[0] = byte(i)

			err2 = bkt.Put([]byte(makeBenchPostID(i)), buf)
			if err2 != nil {
				return err2
			}
		}

		return nil
	})
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	err = db.Update(func(tx *bolt.Tx) error {
		bkt := tx.Bucket([]byte("ch1"))

		for b.Loop() {
			pruneSeenChannelBucket(bkt, shortIDDBLimit)
		}

		return nil
	})
	if err != nil {
		b.Fatal(err)
	}
}

func TestShortIDPruneReturnsDeletedAndInvalidatesBloom(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bloom_prune.db")

	db, err := bolt.Open(dbPath, 0o600, nil)
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	defer db.Close()

	var (
		underPruned bool
		overPruned  bool
	)

	err = db.Update(func(tx *bolt.Tx) error {
		bkt, err2 := tx.CreateBucketIfNotExists([]byte("ch1"))
		if err2 != nil {
			return err2
		}

		for i := range 5 {
			buf := make([]byte, 8)
			buf[0] = byte(i)

			err2 = bkt.Put([]byte(makeBenchPostID(i)), buf)
			if err2 != nil {
				return err2
			}
		}

		underPruned = pruneSeenChannelBucket(bkt, 5)
		overPruned = pruneSeenChannelBucket(bkt, 3)

		return nil
	})
	if err != nil {
		t.Fatalf("db.Update: %v", err)
	}

	if underPruned {
		t.Fatal("expected pruneSeenChannelBucket to return false at limit")
	}

	if !overPruned {
		t.Fatal("expected pruneSeenChannelBucket to return true when deleting excess keys")
	}

	ch := &channelShortIDs{
		dbBloomLoaded: true,
		dbBloomLen:    4,
		dbBloom:       new([shortIDBloomWords]uint64),
	}

	recordFlushedBloomLocked(ch, map[string]int64{"cd123": 1}, true)

	if ch.dbBloomLoaded || ch.dbBloom != nil {
		t.Fatal("expected pruned flush to invalidate cached Bloom filter")
	}
}

func TestShortIDBloomUpwardRebuildNoThrash(t *testing.T) {
	ch := &channelShortIDs{
		dbBloomLoaded: true,
		dbBloomLen:    2,
		dbBloom:       new([shortIDBloomWords]uint64),
	}
	bloomAddString(ch.dbBloom, "ab")

	// Interleaved short lookups reset the upward-rebuild streak (no thrashing).
	for range shortIDBloomRebuildStreak - 1 {
		_, needBuild := checkDBBloomLocked(ch, "abcde")
		if needBuild {
			t.Fatal("unexpected early upward rebuild")
		}
	}

	_, needBuild := checkDBBloomLocked(ch, "ab")
	if needBuild || ch.dbBloomLongerHits != 0 {
		t.Fatalf("expected short lookup to reset streak, got needBuild=%v streak=%d", needBuild, ch.dbBloomLongerHits)
	}

	// Consecutive longer lookups trigger upward rebuild from short dbBloomLen.
	rebuilt := false

	for range shortIDBloomRebuildStreak {
		_, needBuild = checkDBBloomLocked(ch, "abcde")
		if needBuild {
			rebuilt = true
		}
	}

	if !rebuilt {
		t.Fatal("expected consecutive longer lookups to trigger Bloom rebuild")
	}
}

func TestResolveShortIDDisabledExactAndEllipsis(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "shortid_gate.db")

	db, err := bolt.Open(dbPath, 0o600, nil)
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	defer db.Close()

	itID1 := "it111111111111111111111111"
	itID2 := "it222222222222222222222222"
	fooID := "foo11111111111111111111111"
	testID := "test1111111111111111111111"

	// Default ShortenThreadID = 0: sed-style s/old/new/ never prefix-matches or errors,
	// while exact IDs (in memory or BoltDB) and explicit '…' short IDs still resolve.
	brDisabled := &replayTestBridge{protocol: serviceMattermost}
	uDisabled, _ := newTestUserBridge(t, "", brDisabled)
	uDisabled.lastViewedDBs = map[string]*bolt.DB{serviceMattermost: db}

	uDisabled.recordSeenID("ch1", itID1, true)
	uDisabled.recordSeenID("ch1", itID2, true)
	uDisabled.recordSeenID("ch1", fooID, true)
	uDisabled.recordSeenID("ch1", testID, true)

	for _, msg := range []string{"s/it/is/", "s/foo/bar/", "s/foo/", "s/test/best/"} {
		got, resolveErr := uDisabled.resolvePostIDRefs(nil, "ch1", msg)
		if resolveErr != nil {
			t.Fatalf("ShortenThreadID=0: resolvePostIDRefs(%q) unexpected error: %v", msg, resolveErr)
		}

		if got != msg {
			t.Fatalf("ShortenThreadID=0: resolvePostIDRefs(%q) = %q, want unchanged", msg, got)
		}
	}

	got, err := uDisabled.resolveShortID("ch1", fooID)
	if err != nil || got != fooID {
		t.Fatalf("ShortenThreadID=0: exact ID in memory = (%q, %v), want (%q, nil)", got, err, fooID)
	}

	uDisabled.flushShortIDs()
	uDisabled.clearAllShortIDs()

	got, err = uDisabled.resolveShortID("ch1", fooID)
	if err != nil || got != fooID {
		t.Fatalf("ShortenThreadID=0: exact ID in BoltDB = (%q, %v), want (%q, nil)", got, err, fooID)
	}

	got, err = uDisabled.resolveShortID("ch1", "foo…")
	if err != nil || got != fooID {
		t.Fatalf("ShortenThreadID=0: explicit ellipsis short ID = (%q, %v), want (%q, nil)", got, err, fooID)
	}

	_, err = uDisabled.resolveShortID("ch1", "it…")
	if !isAmbiguousPostIDErr(err) {
		t.Fatalf("ShortenThreadID=0: expected AmbiguousPostIDError for explicit 'it…', got %v", err)
	}
}

func TestResolveShortIDDisabledMatrixExact(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "shortid_gate_matrix.db")

	db, err := bolt.Open(dbPath, 0o600, nil)
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	defer db.Close()

	// Matrix with ShortenThreadID = 0 restores '$' for exact full IDs (memory and BoltDB)
	// without matching short prefixes.
	mxBody := "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789abcdef0"
	mxID := "$" + mxBody

	mxBr := &replayTestBridge{protocol: serviceMatrix}
	mxUser, _ := newTestUserBridge(t, "", mxBr)
	mxUser.lastViewedDBs = map[string]*bolt.DB{serviceMatrix: db}
	mxUser.recordSeenID("ch1", mxID, true)

	got, err := mxUser.resolveShortID("ch1", "AbCd")
	if err != nil || got != "" {
		t.Fatalf("Matrix ShortenThreadID=0: short prefix = (%q, %v), want (\"\", nil)", got, err)
	}

	mxUser.flushShortIDs()
	mxUser.clearAllShortIDs()

	got, err = mxUser.resolveShortID("ch1", mxBody)
	if err != nil || got != mxID {
		t.Fatalf("Matrix ShortenThreadID=0: exact '$'-less ID from BoltDB = (%q, %v), want (%q, nil)", got, err, mxID)
	}
}

func TestResolveShortIDRespectsMinPrefix(t *testing.T) {
	// ShortenThreadID = 5: tokens shorter than 5 chars never prefix-match or error,
	// while 5+ char prefixes resolve and report ambiguity as expected.
	brFive := &replayTestBridge{protocol: serviceMattermost}
	uFive, _ := newTestUserBridge(t, "ShortenThreadID = 5\n", brFive)

	id1 := "6d4ml89abc1234567890abcdef"
	id2 := "6d4mx99def1234567890abcdef"
	id3 := "6d4m189abc1234567890abcdef"
	id4 := "6d4m199def1234567890abcdef"

	uFive.recordSeenID("ch1", "it111111111111111111111111", true)
	uFive.recordSeenID("ch1", "it222222222222222222222222", true)
	uFive.recordSeenID("ch1", "foo11111111111111111111111", true)
	uFive.recordSeenID("ch1", "test1111111111111111111111", true)
	uFive.recordSeenID("ch1", id1, true)
	uFive.recordSeenID("ch1", id2, true)
	uFive.recordSeenID("ch1", id3, true)
	uFive.recordSeenID("ch1", id4, true)

	for _, msg := range []string{"s/it/is/", "s/foo/bar/", "s/test/best/"} {
		got, resolveErr := uFive.resolvePostIDRefs(nil, "ch1", msg)
		if resolveErr != nil {
			t.Fatalf("ShortenThreadID=5: resolvePostIDRefs(%q) unexpected error: %v", msg, resolveErr)
		}

		if got != msg {
			t.Fatalf("ShortenThreadID=5: resolvePostIDRefs(%q) = %q, want unchanged", msg, got)
		}
	}

	got, err := uFive.resolvePostIDRefs(nil, "ch1", "@@6d4ml hello")
	if err != nil || got != "@@"+id1+" hello" {
		t.Fatalf("ShortenThreadID=5: 5-char reply = (%q, %v), want %q", got, err, "@@"+id1+" hello")
	}

	got, err = uFive.resolvePostIDRefs(nil, "ch1", "s/6d4mx/fixed")
	if err != nil || got != "s/"+id2+"/fixed" {
		t.Fatalf("ShortenThreadID=5: 5-char modify = (%q, %v), want %q", got, err, "s/"+id2+"/fixed")
	}

	_, err = uFive.resolveShortID("ch1", "6d4m1")
	if !isAmbiguousPostIDErr(err) {
		t.Fatalf("ShortenThreadID=5: expected AmbiguousPostIDError for 5-char collision, got %v", err)
	}

	// ShortenThreadID = 1 clamps minimum prefix to shortIDMinPrefix (2), matching shortenThreadID.
	brOne := &replayTestBridge{protocol: serviceMattermost}
	uOne, _ := newTestUserBridge(t, "ShortenThreadID = 1\n", brOne)
	uOne.recordSeenID("ch1", "xyz9876543210abcdefghijklm", true)

	got, err = uOne.resolveShortID("ch1", "x")
	if err != nil || got != "" {
		t.Fatalf("ShortenThreadID=1: 1-char prefix = (%q, %v), want (\"\", nil)", got, err)
	}

	got, err = uOne.resolveShortID("ch1", "xy")
	if err != nil || got != "xyz9876543210abcdefghijklm" {
		t.Fatalf("ShortenThreadID=1: 2-char prefix = (%q, %v), want full ID", got, err)
	}
}

type colonCapturingResolver struct {
	calls int
}

func (r *colonCapturingResolver) ResolvePostID(_, rawID string) string {
	r.calls++

	if strings.Contains(rawID, ":") {
		return "$" + rawID
	}

	return ""
}

func TestResolveModifyPostIDRefSkipsLastMessageShorthands(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMatrix}
	u, _ := newTestUserBridge(t, "ShortenThreadID = 5\n", br)

	resolver := &colonCapturingResolver{}

	for _, msg := range []string{"s//", "s//note:a/b", "s/!!/", "s/!!/note:a/b"} {
		got, err := u.resolvePostIDRefs(resolver, "ch1", msg)
		if err != nil {
			t.Fatalf("resolvePostIDRefs(%q) unexpected error: %v", msg, err)
		}

		if got != msg {
			t.Fatalf("resolvePostIDRefs(%q) = %q, want unchanged", msg, got)
		}
	}

	if resolver.calls != 0 {
		t.Fatalf("expected resolver not to be called for s// and s/!!/, got %d calls", resolver.calls)
	}
}

type failAfterNConn struct {
	mu        sync.Mutex
	failAfter int
	lines     []string
}

func (c *failAfterNConn) Close() error                       { return nil }
func (c *failAfterNConn) Decode() (*irc.Message, error)      { return nil, io.EOF }
func (c *failAfterNConn) ResolveHost() string                { return testResolveHost }
func (c *failAfterNConn) SetWriteDeadline(_ time.Time) error { return nil }
func (c *failAfterNConn) Encode(msg *irc.Message) error {
	if msg.Command != irc.PRIVMSG {
		return nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.failAfter >= 0 && len(c.lines) >= c.failAfter {
		return errors.New("simulated write failure")
	}

	c.lines = append(c.lines, msg.Trailing)

	return nil
}

func TestLiveMessageDedupDM(t *testing.T) {
	br := &replayTestBridge{protocol: serviceGoogleChat}
	u, _ := newTestUserBridge(t, "", br)

	conn := &syncLineCaptureConn{}
	u.Conn = conn

	me := &bridge.UserInfo{Nick: "hloeung", User: "u-me", Me: true}
	peer := &bridge.UserInfo{Nick: "lisadiep3", User: "u-peer"}

	// Duplicate live DM (e.g. own message sent from Google Chat app delivered twice).
	dm1 := &bridge.DirectMessageEvent{
		ChannelID: "dm-1",
		Sender:    me,
		Receiver:  peer,
		MessageID: "iuE7-pyMCdY",
		Event:     "posted",
		Text:      "ok, she's trying now",
	}
	dmDup := *dm1
	dmDupEmptyEvent := *dm1
	dmDupEmptyEvent.Event = ""

	if !u.handleDirectMessageEvent(br, 0, dm1) {
		t.Fatal("first DM delivery failed")
	}

	if !u.handleDirectMessageEvent(br, 0, &dmDup) {
		t.Fatal("duplicate DM handling returned false")
	}

	if !u.handleDirectMessageEvent(br, 0, &dmDupEmptyEvent) {
		t.Fatal("duplicate DM with empty event returned false")
	}

	// Edits, deletes, unfurls, reactions, and dm_topic with the same MessageID must pass through.
	for _, evKind := range []string{eventPostEdited, eventPostDeleted, "post_unfurl", eventReaction, eventDMTopic} {
		followUp := *dm1
		followUp.Event = evKind
		followUp.Text = "followup-" + evKind

		if !u.handleDirectMessageEvent(br, 0, &followUp) {
			t.Fatalf("DM follow-up %s failed", evKind)
		}
	}

	err := u.flushOutboundContext(context.Background())
	if err != nil {
		t.Fatalf("flushOutboundContext: %v", err)
	}

	got := strings.Join(conn.snapshot(), "\n")

	if count := strings.Count(got, "ok, she's trying now"); count != 1 {
		t.Fatalf("expected DM message once, got %d in:\n%s", count, got)
	}

	for _, evKind := range []string{eventPostEdited, eventPostDeleted, "post_unfurl", eventReaction, eventDMTopic} {
		if !strings.Contains(got, "followup-"+evKind) {
			t.Fatalf("expected DM follow-up %s to be delivered, got:\n%s", evKind, got)
		}
	}
}

func TestLiveMessageDedupChannel(t *testing.T) {
	br := &replayTestBridge{protocol: serviceGoogleChat}
	u, _ := newTestUserBridge(t, "", br)

	conn := &syncLineCaptureConn{}
	u.Conn = conn

	ch := u.Srv.Channel("ch-live")
	_ = ch.Join(u)

	peer := &bridge.UserInfo{Nick: "lisadiep3", User: "u-peer"}

	// Duplicate live channel message is suppressed; non-new events and empty MessageID pass through.
	chMsg := &bridge.ChannelMessageEvent{
		ChannelID: "ch-live",
		Sender:    peer,
		MessageID: "ch-msg-1",
		Event:     "posted",
		Text:      "hello channel",
	}
	chMsgDup := *chMsg

	if !u.handleChannelMessageEvent(br, 0, chMsg) {
		t.Fatal("first channel message delivery failed")
	}

	if !u.handleChannelMessageEvent(br, 0, &chMsgDup) {
		t.Fatal("duplicate channel message returned false")
	}

	chEdit := *chMsg
	chEdit.Event = eventPostEdited
	chEdit.Text = "hello channel (edited)"

	if !u.handleChannelMessageEvent(br, 0, &chEdit) {
		t.Fatal("channel edit failed")
	}

	// Empty MessageID (e.g. system messages or Mastodon) must never be deduplicated.
	sys1 := &bridge.ChannelMessageEvent{ChannelID: "ch-live", Sender: peer, Event: "posted", Text: "no-id-1"}
	sys2 := &bridge.ChannelMessageEvent{ChannelID: "ch-live", Sender: peer, Event: "posted", Text: "no-id-2"}

	if !u.handleChannelMessageEvent(br, 0, sys1) || !u.handleChannelMessageEvent(br, 0, sys2) {
		t.Fatal("empty MessageID messages failed")
	}

	err := u.flushOutboundContext(context.Background())
	if err != nil {
		t.Fatalf("flushOutboundContext: %v", err)
	}

	got := strings.Join(conn.snapshot(), "\n")

	if count := strings.Count(got, "hello channel\n"); count != 1 {
		t.Fatalf("expected original channel message once, got %d in:\n%s", count, got)
	}

	if !strings.Contains(got, "hello channel (edited)") {
		t.Fatalf("expected channel edit to be delivered, got:\n%s", got)
	}

	if !strings.Contains(got, "no-id-1") || !strings.Contains(got, "no-id-2") {
		t.Fatalf("expected empty-ID messages to be delivered, got:\n%s", got)
	}
}

func TestLiveMessageDedupParentBeforeChildAndWriteFailure(t *testing.T) {
	br := &replayTestBridge{protocol: serviceGoogleChat}
	u, _ := newTestUserBridge(t, "", br)

	conn := &syncLineCaptureConn{}
	u.Conn = conn

	ch := u.Srv.Channel("ch-order")
	_ = ch.Join(u)

	peer := &bridge.UserInfo{Nick: "alice", User: "u-alice"}

	// Reply arrives referencing parentID before parent itself is delivered.
	reply := &bridge.ChannelMessageEvent{
		ChannelID: "ch-order",
		Sender:    peer,
		MessageID: "child-1",
		ParentID:  "parent-1",
		Event:     "posted",
		Text:      "reply text",
	}

	if !u.handleChannelMessageEvent(br, 0, reply) {
		t.Fatal("reply failed")
	}

	// Parent message arrives later: must NOT be suppressed just because it was indexed as ParentID.
	parent := &bridge.ChannelMessageEvent{
		ChannelID: "ch-order",
		Sender:    peer,
		MessageID: "parent-1",
		Event:     "posted",
		Text:      "parent text",
	}
	parentDup := *parent

	if !u.handleChannelMessageEvent(br, 0, parent) {
		t.Fatal("parent delivery failed")
	}

	if !u.handleChannelMessageEvent(br, 0, &parentDup) {
		t.Fatal("duplicate parent handling returned false")
	}

	// Write failure must NOT mark a message as delivered, so a subsequent retry delivers it.
	u.Conn = &failingEncodeConn{err: errors.New("broken pipe")}

	retryMsg := &bridge.ChannelMessageEvent{
		ChannelID: "ch-order",
		Sender:    peer,
		MessageID: "retry-1",
		Event:     "posted",
		Text:      "retry text",
	}

	if u.handleChannelMessageEvent(br, 0, retryMsg) {
		t.Fatal("expected write failure to return false")
	}

	if u.hasDeliveredID("ch-order", "retry-1") {
		t.Fatal("failed write must not mark message delivered")
	}

	u.Conn = conn

	if !u.handleChannelMessageEvent(br, 0, retryMsg) {
		t.Fatal("retry delivery failed")
	}

	if !u.hasDeliveredID("ch-order", "retry-1") {
		t.Fatal("successful retry must mark message delivered")
	}

	err := u.flushOutboundContext(context.Background())
	if err != nil {
		t.Fatalf("flushOutboundContext: %v", err)
	}

	lines := conn.snapshot()
	got := strings.Join(lines, "\n")

	if count := strings.Count(got, "parent text"); count != 1 {
		t.Fatalf("expected parent text once, got %d in:\n%s", count, got)
	}

	if count := strings.Count(got, "retry text"); count != 1 {
		t.Fatalf("expected retry text once, got %d in:\n%s", count, got)
	}
}

func TestLiveFileDedupMatrixCaptionsAndEdits(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMatrix}
	u, _ := newTestUserBridge(t, "", br)

	conn := &syncLineCaptureConn{}
	u.Conn = conn

	ch := u.Srv.Channel("ch-files")
	_ = ch.Join(u)

	peer := &bridge.UserInfo{Nick: "bob", User: "u-bob"}
	file1 := &bridge.File{Name: "photo.jpg", URL: "https://example.com/1", Size: 2048}
	file2 := &bridge.File{Name: "extra.pdf", URL: "https://example.com/2", Size: 4096}

	// Matrix emits FileEvent BEFORE caption ChannelMessageEvent with the same MessageID.
	fe := &bridge.FileEvent{
		ChannelID: "ch-files",
		Sender:    peer,
		MessageID: "$evt-cap-1",
		Files:     []*bridge.File{file1},
	}

	if !u.handleFileEvent(br, 0, fe) {
		t.Fatal("initial FileEvent failed")
	}

	if u.hasDeliveredID("ch-files", "$evt-cap-1") {
		t.Fatal("FileEvent must not mark text MessageID delivered")
	}

	caption := &bridge.ChannelMessageEvent{
		ChannelID: "ch-files",
		Sender:    peer,
		MessageID: "$evt-cap-1",
		Event:     "posted",
		Text:      "photo caption",
	}

	if !u.handleChannelMessageEvent(br, 0, caption) {
		t.Fatal("caption message after FileEvent failed")
	}

	// Duplicate FileEvent + duplicate caption must both be suppressed.
	if !u.handleFileEvent(br, 0, fe) {
		t.Fatal("duplicate FileEvent returned false")
	}

	captionDup := *caption
	if !u.handleChannelMessageEvent(br, 0, &captionDup) {
		t.Fatal("duplicate caption returned false")
	}

	// Edited post adding file2 alongside file1: file1 is skipped, file2 is delivered.
	feEdited := &bridge.FileEvent{
		ChannelID: "ch-files",
		Sender:    peer,
		MessageID: "$evt-cap-1",
		Files:     []*bridge.File{file1, file2},
	}

	if !u.handleFileEvent(br, 0, feEdited) {
		t.Fatal("edited FileEvent with new attachment failed")
	}

	err := u.flushOutboundContext(context.Background())
	if err != nil {
		t.Fatalf("flushOutboundContext: %v", err)
	}

	got := strings.Join(conn.snapshot(), "\n")

	if count := strings.Count(got, "https://example.com/1"); count != 1 {
		t.Fatalf("expected file1 once, got %d in:\n%s", count, got)
	}

	if count := strings.Count(got, "photo caption"); count != 1 {
		t.Fatalf("expected caption once, got %d in:\n%s", count, got)
	}

	if count := strings.Count(got, "https://example.com/2"); count != 1 {
		t.Fatalf("expected file2 once, got %d in:\n%s", count, got)
	}
}

func TestLiveFileDedupPartialWriteFailure(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMatrix}
	u, _ := newTestUserBridge(t, "", br)

	ch := u.Srv.Channel("ch-files")
	_ = ch.Join(u)

	peer := &bridge.UserInfo{Nick: "bob", User: "u-bob"}
	fileA := &bridge.File{Name: "a.txt", URL: "https://example.com/a", Size: 1024}
	fileB := &bridge.File{Name: "b.txt", URL: "https://example.com/b", Size: 1024}

	// Partial write failure in a multi-file FileEvent records fileA but not fileB.
	u.Conn = &failAfterNConn{failAfter: 1}

	fePartial := &bridge.FileEvent{
		ChannelID: "ch-files",
		Sender:    peer,
		MessageID: "$evt-partial",
		Files:     []*bridge.File{fileA, fileB},
	}

	if u.handleFileEvent(br, 0, fePartial) {
		t.Fatal("expected partial write failure to return false")
	}

	if !u.hasDeliveredFile("ch-files", "$evt-partial", fileA) {
		t.Fatal("expected fileA to be recorded after succeeding")
	}

	if u.hasDeliveredFile("ch-files", "$evt-partial", fileB) {
		t.Fatal("expected fileB not to be recorded after write failure")
	}

	// Retrying fePartial with a working conn delivers only fileB.
	conn := &syncLineCaptureConn{}
	u.Conn = conn

	if !u.handleFileEvent(br, 0, fePartial) {
		t.Fatal("retry of partial FileEvent failed")
	}

	err := u.flushOutboundContext(context.Background())
	if err != nil {
		t.Fatalf("flushOutboundContext: %v", err)
	}

	got := strings.Join(conn.snapshot(), "\n")

	if count := strings.Count(got, "https://example.com/a"); count != 0 {
		t.Fatalf("expected fileA not to be resent on retry, got %d in:\n%s", count, got)
	}

	if count := strings.Count(got, "https://example.com/b"); count != 1 {
		t.Fatalf("expected fileB once on retry, got %d in:\n%s", count, got)
	}
}

func TestSyncReplayMarksDeliveredForLateLiveDedupAndBoundsFileRing(t *testing.T) {
	file1 := &bridge.File{Name: "doc.pdf", URL: "https://example.com/doc", Size: 2048}
	peer := &bridge.UserInfo{Nick: "carol", User: "u-carol"}

	br := &replayTestBridge{
		protocol: serviceGoogleChat,
		getReplayEvents: func(_ context.Context, _ string, _ int64) []*bridge.Event {
			return []*bridge.Event{{
				Data: &bridge.ChannelMessageEvent{
					ChannelID: "ch-sync",
					Sender:    peer,
					MessageID: "replayed-1",
					Event:     "replay",
					Text:      "replayed text",
					Files:     []*bridge.File{file1},
					CreateAt:  1000,
				},
			}}
		},
	}

	u, _ := newTestUserBridge(t, "", br)

	conn := &syncLineCaptureConn{}
	u.Conn = conn

	ch := u.Srv.Channel("ch-sync")
	_ = ch.Join(u)

	_, ok := u.replayHistoryEvents(
		context.Background(),
		br,
		&bridge.ChannelInfo{ID: "ch-sync", Name: "sync"},
		500,
		"test",
		true,
		true,
		u.currentReplayGen(),
	)
	if !ok {
		t.Fatal("replayHistoryEvents failed")
	}

	// Late live duplicate arriving without replayDedupState must still be suppressed.
	if !u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "ch-sync",
		Sender:    peer,
		MessageID: "replayed-1",
		Event:     "posted",
		Text:      "replayed text",
	}) {
		t.Fatal("late duplicate message returned false")
	}

	if !u.handleFileEvent(br, 0, &bridge.FileEvent{
		ChannelID: "ch-sync",
		Sender:    peer,
		MessageID: "replayed-1",
		Files:     []*bridge.File{file1},
	}) {
		t.Fatal("late duplicate FileEvent returned false")
	}

	err := u.flushOutboundContext(context.Background())
	if err != nil {
		t.Fatalf("flushOutboundContext: %v", err)
	}

	got := strings.Join(conn.snapshot(), "\n")
	if count := strings.Count(got, "replayed text"); count != 1 {
		t.Fatalf("expected replayed text once, got %d in:\n%s", count, got)
	}

	if count := strings.Count(got, "https://example.com/doc"); count != 1 {
		t.Fatalf("expected replayed file once, got %d in:\n%s", count, got)
	}

	// Verify deliveredFiles ring stays bounded at shortIDFileDedupLimit.
	for i := range shortIDFileDedupLimit + 5 {
		f := &bridge.File{Name: fmt.Sprintf("f-%d.txt", i), URL: fmt.Sprintf("https://example.com/%d", i)}
		u.recordDeliveredFiles("ch-ring", fmt.Sprintf("m-%d", i), []*bridge.File{f})
	}

	u.shortIDMu.Lock()
	ringLen := len(u.shortIDs["ch-ring"].deliveredFiles)
	u.shortIDMu.Unlock()

	if ringLen != shortIDFileDedupLimit {
		t.Fatalf("expected deliveredFiles bounded at %d, got %d", shortIDFileDedupLimit, ringLen)
	}

	if u.hasDeliveredFile("ch-ring", "m-0", &bridge.File{URL: "https://example.com/0"}) {
		t.Fatal("expected oldest delivered file to be evicted")
	}

	lastIdx := shortIDFileDedupLimit + 4
	if !u.hasDeliveredFile("ch-ring", fmt.Sprintf("m-%d", lastIdx), &bridge.File{URL: fmt.Sprintf("https://example.com/%d", lastIdx)}) {
		t.Fatal("expected newest delivered file to be retained")
	}
}
