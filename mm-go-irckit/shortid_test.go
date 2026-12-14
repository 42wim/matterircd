package irckit

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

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
	mxUser, _ := newTestUserBridge(t, "", mxBr)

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
	u, _ := newTestUserBridge(t, "", br)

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
	u, _ := newTestUserBridge(t, "", br)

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
	u, _ := newTestUserBridge(t, "", br)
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

type summarizeTestBridge struct {
	*replayTestBridge

	lastThreadID string
}

func (b *summarizeTestBridge) GetPostThread(_ context.Context, postID string) []*bridge.Event {
	b.lastThreadID = postID
	return nil
}

func (b *summarizeTestBridge) GetChannelID(_ context.Context, _, _ string) string {
	return ""
}

func (b *summarizeTestBridge) GetChannel(_ context.Context, _ string) (*bridge.ChannelInfo, error) {
	return nil, errors.New("not found")
}

func TestMatrixLastSentColorV1ParsersAndSummarize(t *testing.T) {
	parentBody := "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789abcdef0"
	parentID := "$" + parentBody

	mxBr := &summarizeTestBridge{replayTestBridge: &replayTestBridge{protocol: serviceMatrix}}
	u, _ := newTestUserBridge(t, "", mxBr.replayTestBridge)
	u.br = mxBr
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

func TestMatrixSummarizeBareShortID(t *testing.T) {
	parentBody := "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789abcdef0"
	parentID := "$" + parentBody

	mxBr := &summarizeTestBridge{replayTestBridge: &replayTestBridge{protocol: serviceMatrix}}
	u, _ := newTestUserBridge(t, "", mxBr.replayTestBridge)
	u.br = mxBr
	u.recordSeenID("ch1", parentID, true)

	// SUMMARIZE resolves bare 2-char shortened IDs and reports ambiguity instead of falling through to DM lookup.
	_, _, err := u.getSummarizeEvents("Ab", summarizeQuery{})
	if err == nil || !strings.Contains(err.Error(), "thread '@@"+parentBody+"' not found") || mxBr.lastThreadID != parentID {
		t.Fatalf("expected bare short ID 'Ab' to resolve to %q, got threadID=%q err=%v", parentID, mxBr.lastThreadID, err)
	}

	u.recordSeenID("ch1", "$AbZzEfGhIjKlMnOpQrStUvWxYz0123456789abcdef", true)

	_, _, err = u.getSummarizeEvents("Ab", summarizeQuery{})
	if !isAmbiguousPostIDErr(err) {
		t.Fatalf("expected AmbiguousPostIDError for ambiguous bare short ID, got %v", err)
	}

	_, _, err = u.getSummarizeEvents("@Ab", summarizeQuery{})
	if err == nil || !strings.Contains(err.Error(), "user '@Ab' not found") {
		t.Fatalf("expected explicit '@Ab' to stay a DM lookup, got %v", err)
	}
}
