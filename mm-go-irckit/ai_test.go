//go:build !noai

package irckit

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
)

type summarizeTestBridge struct {
	*replayTestBridge

	dmChannels   map[string]*bridge.ChannelInfo
	channelPosts map[string][]*bridge.Event
	lastThreadID string
}

func (b *summarizeTestBridge) GetPostThread(_ context.Context, postID string) []*bridge.Event {
	b.lastThreadID = postID
	return nil
}

func (b *summarizeTestBridge) GetChannelID(_ context.Context, name, _ string) string {
	if ch, ok := b.dmChannels[name]; ok {
		return ch.ID
	}

	return ""
}

func (b *summarizeTestBridge) GetChannel(_ context.Context, channelID string) (*bridge.ChannelInfo, error) {
	for _, ch := range b.dmChannels {
		if ch.ID == channelID {
			return ch, nil
		}
	}

	return nil, errors.New("not found")
}

func (b *summarizeTestBridge) GetPosts(_ context.Context, channelID string, _ int) []*bridge.Event {
	return b.channelPosts[channelID]
}

func (b *summarizeTestBridge) GetPostsSince(_ context.Context, channelID string, _ int64) []*bridge.Event {
	return b.channelPosts[channelID]
}

func TestMatrixSummarizeBareShortID(t *testing.T) {
	t.Parallel()

	parentBody := "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789abcdef0"
	parentID := "$" + parentBody

	mxBr := &summarizeTestBridge{replayTestBridge: &replayTestBridge{protocol: serviceMatrix}}
	u, _ := newTestUserBridge(t, "ShortenThreadID = 2\n", mxBr.replayTestBridge)
	u.br = mxBr
	u.recordSeenID("ch1", parentID, true)

	// SUMMARIZE resolves bare 2-char shortened IDs when ShortenThreadID is enabled
	// and reports ambiguity instead of falling through to DM lookup.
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

	// With ShortenThreadID = 0, bare short prefixes do not resolve as post IDs,
	// while full '$'-less Matrix IDs and explicit '…' short IDs still do.
	mxBrDisabled := &summarizeTestBridge{replayTestBridge: &replayTestBridge{protocol: serviceMatrix}}
	uDisabled, _ := newTestUserBridge(t, "", mxBrDisabled.replayTestBridge)
	uDisabled.br = mxBrDisabled
	uDisabled.recordSeenID("ch1", parentID, true)

	_, _, err = uDisabled.getSummarizeEvents("Ab", summarizeQuery{})
	if err == nil || !strings.Contains(err.Error(), "user '@Ab' not found") {
		t.Fatalf("ShortenThreadID=0: expected bare 'Ab' not to match short ID, got %v", err)
	}

	_, _, err = uDisabled.getSummarizeEvents(parentBody, summarizeQuery{})
	if err == nil || !strings.Contains(err.Error(), "thread '@@"+parentBody+"' not found") || mxBrDisabled.lastThreadID != parentID {
		t.Fatalf("ShortenThreadID=0: expected full '$'-less ID to resolve to %q, got threadID=%q err=%v", parentID, mxBrDisabled.lastThreadID, err)
	}

	mxBrDisabled.lastThreadID = ""

	_, _, err = uDisabled.getSummarizeEvents("Ab…", summarizeQuery{})
	if err == nil || !strings.Contains(err.Error(), "thread '@@"+parentBody+"' not found") || mxBrDisabled.lastThreadID != parentID {
		t.Fatalf("ShortenThreadID=0: expected explicit 'Ab…' to resolve to %q, got threadID=%q err=%v", parentID, mxBrDisabled.lastThreadID, err)
	}
}

func TestSummarizePrefersDMOverShortID(t *testing.T) {
	dmEv := &bridge.Event{Data: &bridge.DirectMessageEvent{Text: "hello from bob"}}

	br := &summarizeTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		dmChannels: map[string]*bridge.ChannelInfo{
			"bob": {ID: "dm-bob", Name: "bob"},
		},
		channelPosts: map[string][]*bridge.Event{
			"dm-bob": {dmEv},
		},
	}

	u, _ := newTestUserBridge(t, "ShortenThreadID = 3\n", br.replayTestBridge)
	u.br = br

	// Seen post IDs in other channels sharing the prefix "bob" must not hijack SUMMARIZE bob.
	bobPost1 := "bob11111111111111111111111"
	bobPost2 := "bob22222222222222222222222"

	u.recordSeenID("ch1", bobPost1, true)
	u.recordSeenID("ch2", bobPost2, true)

	label, events, err := u.getSummarizeEvents("bob", summarizeQuery{Count: 10})
	if err != nil {
		t.Fatalf("SUMMARIZE bob returned unexpected error: %v", err)
	}

	if label != "@bob" || len(events) != 1 || events[0] != dmEv {
		t.Fatalf("SUMMARIZE bob = (%q, %v), want DM @bob", label, events)
	}

	// Explicit @@bob still resolves as a thread ID (and reports ambiguity here).
	_, _, err = u.getSummarizeEvents("@@bob", summarizeQuery{})
	if !isAmbiguousPostIDErr(err) {
		t.Fatalf("expected AmbiguousPostIDError for explicit '@@bob', got %v", err)
	}

	// Exact seen full post ID still resolves as a thread.
	_, _, err = u.getSummarizeEvents(bobPost1, summarizeQuery{})
	if err == nil || !strings.Contains(err.Error(), "thread '@@"+bobPost1+"' not found") || br.lastThreadID != bobPost1 {
		t.Fatalf("expected exact full post ID to resolve as thread, got threadID=%q err=%v", br.lastThreadID, err)
	}
}

func TestGetSummarizeEventsNilBridgeReturnsError(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	u.eventLoopMutex.Lock()
	u.br = nil
	u.eventLoopMutex.Unlock()

	_, _, err := u.getSummarizeEvents("#general", summarizeQuery{})
	if err == nil || !strings.Contains(err.Error(), "not logged in") {
		t.Fatalf("expected not logged in error, got %v", err)
	}
}

func TestParseSummarizeLimitRejectsInvalidModelsAndCapsDuration(t *testing.T) {
	for _, bad := range []string{"../../evil", "gemini-4?x=1", "gemini-4#frag", "/leading", "trailing/", "a//b"} {
		_, err := parseSummarizeLimit([]string{"gemini", bad}, 30, 100)
		if err == nil {
			t.Errorf("expected parseSummarizeLimit to reject model %q", bad)
		}
	}

	before := time.Now()

	q, err := parseSummarizeLimit([]string{"99999h"}, 30, 50)
	if err != nil {
		t.Fatalf("unexpected error for large duration: %v", err)
	}

	minExpectedSince := before.Add(-maxSummarizeDuration - time.Minute).UnixMilli()
	if q.Since < minExpectedSince {
		t.Fatalf("expected duration to be clamped to %s, got since=%d (< %d)", maxSummarizeDuration, q.Since, minExpectedSince)
	}

	if q.MaxCount != 50 {
		t.Fatalf("expected MaxCount=50, got %d", q.MaxCount)
	}

	// Verify GetPostsSince results are capped to MaxCount.
	events := make([]*bridge.Event, 120)
	for i := range events {
		events[i] = &bridge.Event{Data: &bridge.ChannelMessageEvent{Text: "msg"}}
	}

	br := &summarizeTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		dmChannels: map[string]*bridge.ChannelInfo{
			"#busy": {ID: "ch-busy", Name: "busy"},
		},
		channelPosts: map[string][]*bridge.Event{
			"ch-busy": events,
		},
	}

	u, _ := newTestUserBridge(t, "", br.replayTestBridge)
	u.br = br

	_, gotEvents, err := u.getSummarizeEvents("#busy", q)
	if err != nil {
		t.Fatalf("getSummarizeEvents failed: %v", err)
	}

	if len(gotEvents) != 50 {
		t.Fatalf("expected duration query events to be capped at 50, got %d", len(gotEvents))
	}
}

func TestGetSummarizeEventsTargetRouting(t *testing.T) {
	pubCh := &bridge.ChannelInfo{ID: "ch-general", Name: "general", DM: false}
	dmCh := &bridge.ChannelInfo{ID: "dm-alice", Name: "dm__alice", DM: true}
	noteDM := &bridge.ChannelInfo{ID: "dm-self", Name: "note-to-self", DM: true}

	br := &summarizeTestBridge{
		replayTestBridge: &replayTestBridge{
			protocol: serviceMattermost,
			isDMChannelName: func(name string) bool {
				return strings.HasPrefix(name, "dm__")
			},
		},
		dmChannels: map[string]*bridge.ChannelInfo{
			"general":       pubCh,
			"#general":      pubCh,
			"alice":         dmCh,
			"#note-to-self": noteDM,
		},
		channelPosts: map[string][]*bridge.Event{
			"ch-general": {{Data: &bridge.ChannelMessageEvent{Text: "pub"}}},
			"dm-alice":   {{Data: &bridge.DirectMessageEvent{Text: "dm"}}},
		},
	}

	u, _ := newTestUserBridge(t, "", br.replayTestBridge)
	u.br = br

	// #alice preserves '#' so GetChannelID skips DM fallback and returns channel not found.
	_, _, err := u.getSummarizeEvents("#alice", summarizeQuery{Count: 10})
	if err == nil || !strings.Contains(err.Error(), "channel '#alice' not found") {
		t.Fatalf("expected #alice to fail as channel not found, got %v", err)
	}

	// #note-to-self with DM=true (even when IsDMChannelName is false) must be rejected as a channel target.
	_, _, err = u.getSummarizeEvents("#note-to-self", summarizeQuery{Count: 10})
	if err == nil || !strings.Contains(err.Error(), "channel '#note-to-self' not found") {
		t.Fatalf("expected #note-to-self DM to fail as channel not found, got %v", err)
	}

	// @general must not resolve to non-DM public channel #general.
	_, _, err = u.getSummarizeEvents("@general", summarizeQuery{Count: 10})
	if err == nil || !strings.Contains(err.Error(), "user '@general' not found") {
		t.Fatalf("expected @general to fail as user not found, got %v", err)
	}

	// Valid #general and @alice still succeed.
	label, evs, err := u.getSummarizeEvents("#general", summarizeQuery{Count: 10})
	if err != nil || label != "#general" || len(evs) != 1 {
		t.Fatalf("expected #general to succeed, got label=%q len=%d err=%v", label, len(evs), err)
	}

	label, evs, err = u.getSummarizeEvents("@alice", summarizeQuery{Count: 10})
	if err != nil || label != "@alice" || len(evs) != 1 {
		t.Fatalf("expected @alice to succeed, got label=%q len=%d err=%v", label, len(evs), err)
	}
}
