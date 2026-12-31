//go:build !noai

package irckit

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/42wim/matterircd/ai"
	"github.com/42wim/matterircd/bridge"
	"github.com/stretchr/testify/assert"
)

type summarizeTestBridge struct {
	*replayTestBridge

	dmChannels   map[string]*bridge.ChannelInfo
	channelPosts map[string][]*bridge.Event
	threadPosts  map[string][]*bridge.Event
	lastThreadID string
}

func (b *summarizeTestBridge) GetPostThread(_ context.Context, postID string) []*bridge.Event {
	b.lastThreadID = postID
	if b.threadPosts != nil {
		return b.threadPosts[postID]
	}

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
			"bob": {ID: "dm-bob", Name: "bob", DM: true},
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

func summarizeEventText(t *testing.T, ev *bridge.Event) string {
	t.Helper()

	msg, ok := ev.Data.(*bridge.ChannelMessageEvent)
	if !ok {
		t.Fatalf("expected *bridge.ChannelMessageEvent, got %T", ev.Data)
	}

	return msg.Text
}

func TestCapSummarizeThreadEventsAppliesSinceAndCount(t *testing.T) {
	t.Parallel()

	events := make([]*bridge.Event, 0, 10)
	for i := range 10 {
		events = append(events, &bridge.Event{
			Data: &bridge.ChannelMessageEvent{
				CreateAt: int64((i + 1) * 1000),
				Text:     "msg-" + string(rune('0'+i)),
			},
		})
	}

	// Count + MaxCount preserves the thread root alongside the most recent replies.
	capped := capSummarizeThreadEvents(events, summarizeQuery{Count: 4, MaxCount: 10})
	if len(capped) != 4 {
		t.Fatalf("expected 4 thread events, got %d", len(capped))
	}

	wantTexts := []string{"msg-0", "msg-7", "msg-8", "msg-9"}

	for i, want := range wantTexts {
		if got := summarizeEventText(t, capped[i]); got != want {
			t.Fatalf("capped[%d] = %q, want %q", i, got, want)
		}
	}

	// Since preserves root + replies >= Since, and MaxCount clamps over-large Count.
	sinceCapped := capSummarizeThreadEvents(events, summarizeQuery{Since: 7000, Count: 50, MaxCount: 3})
	if len(sinceCapped) != 3 {
		t.Fatalf("expected 3 thread events after Since+MaxCount, got %d", len(sinceCapped))
	}

	if summarizeEventText(t, sinceCapped[0]) != "msg-0" ||
		summarizeEventText(t, sinceCapped[1]) != "msg-8" ||
		summarizeEventText(t, sinceCapped[2]) != "msg-9" {
		t.Fatalf("unexpected Since+MaxCount slice: %+v", sinceCapped)
	}

	// limit == 1 returns the newest post.
	single := capSummarizeThreadEvents(events, summarizeQuery{Count: 1})
	if len(single) != 1 || summarizeEventText(t, single[0]) != "msg-9" {
		t.Fatalf("expected newest post for limit=1, got %+v", single)
	}

	// End-to-end through getSummarizeEvents("@@root-1", query).
	br := &summarizeTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		threadPosts: map[string][]*bridge.Event{
			"root-1": events,
		},
	}

	u, _ := newTestUserBridge(t, "", br.replayTestBridge)
	u.br = br
	u.recordSeenID("ch1", "root-1", true)

	_, gotEvents, err := u.getSummarizeEvents("@@root-1", summarizeQuery{Count: 3, MaxCount: 5})
	if err != nil {
		t.Fatalf("getSummarizeEvents failed: %v", err)
	}

	if len(gotEvents) != 3 {
		t.Fatalf("expected thread summarize to cap at 3 events, got %d", len(gotEvents))
	}
}

func assertSingleLineTranscriptBounds(t *testing.T, u *User) {
	t.Helper()

	oversized := []*bridge.Event{
		{Data: &bridge.ChannelMessageEvent{Sender: &bridge.UserInfo{Nick: "alice"}, Text: strings.Repeat("🔥", 20)}},
	}

	trunc, truncCount := u.buildSummarizeTranscript(oversized, 24)
	if truncCount != 1 || len(trunc) > 24 || !utf8.ValidString(trunc) || !strings.HasSuffix(trunc, "\n") {
		t.Fatalf("expected valid UTF-8 truncated single line <= 24 bytes, got count=%d len=%d valid=%v %q", truncCount, len(trunc), utf8.ValidString(trunc), trunc)
	}

	trunc1, trunc1Count := u.buildSummarizeTranscript(oversized, 1)
	if trunc1Count != 1 || len(trunc1) != 1 || trunc1 != "\n" {
		t.Fatalf("expected maxBytes=1 to return 1-byte newline, got count=%d len=%d %q", trunc1Count, len(trunc1), trunc1)
	}
}

func TestBuildSummarizeTranscriptBoundsBytesAndSkipsEmpty(t *testing.T) {
	t.Parallel()

	br := &summarizeTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		dmChannels: map[string]*bridge.ChannelInfo{
			"#empty": {ID: "ch-empty", Name: "empty"},
		},
		channelPosts: map[string][]*bridge.Event{
			"ch-empty": {
				{Data: &bridge.ChannelMessageEvent{Sender: &bridge.UserInfo{Nick: "alice"}, Text: "   "}},
				{Data: &bridge.ChannelTopicEvent{ChannelID: "ch-empty", Text: "topic only"}},
			},
		},
	}

	var aiCalls atomic.Int32

	aiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		aiCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer aiSrv.Close()

	tomlCfg := "[ai]\nEnabled = true\nProvider = \"openai\"\nModel = \"gpt-4o-mini\"\nOpenAIToken = \"test-token\"\nURL = \"" + aiSrv.URL + "\"\n"

	u, rc := newRecordingTestUserBridge(t, tomlCfg, br.replayTestBridge)
	u.br = br

	// Multi-message byte budget keeps the newest lines in chronological order.
	events := []*bridge.Event{
		{Data: &bridge.ChannelMessageEvent{Sender: &bridge.UserInfo{Nick: "alice"}, Text: "first-old-message"}},
		{Data: &bridge.ChannelMessageEvent{Sender: &bridge.UserInfo{Nick: "bob"}, Text: "second-mid"}},
		{Data: &bridge.ChannelMessageEvent{Sender: &bridge.UserInfo{Nick: "carol"}, Text: "third-new"}},
	}

	transcript, count := u.buildSummarizeTranscript(events, 50)
	if count != 2 {
		t.Fatalf("expected 2 newest messages to fit in 50 bytes, got %d (%q)", count, transcript)
	}

	if len(transcript) > 50 {
		t.Fatalf("transcript exceeded byte budget: len=%d > 50", len(transcript))
	}

	if strings.Contains(transcript, "first-old-message") || !strings.Contains(transcript, "second-mid") || !strings.Contains(transcript, "third-new") {
		t.Fatalf("expected newest two lines in order, got %q", transcript)
	}

	if strings.Index(transcript, "second-mid") > strings.Index(transcript, "third-new") {
		t.Fatalf("expected chronological ordering, got %q", transcript)
	}

	// Single oversized UTF-8 message truncates cleanly on a valid UTF-8 rune boundary.
	assertSingleLineTranscriptBounds(t, u)

	// Empty transcript skips the AI HTTP request entirely and replies clearly.
	svc := NewUser(nil)
	svc.UserInfo = &bridge.UserInfo{Nick: serviceMattermost, User: serviceMattermost, Host: serviceName, Real: serviceMattermost}

	summarize(u, svc, []string{"#empty"}, serviceMattermost)

	if aiCalls.Load() != 0 {
		t.Fatalf("expected 0 AI HTTP requests for empty transcript, got %d", aiCalls.Load())
	}

	if out := rc.take(); !strings.Contains(out, "No messages found to summarize.") {
		t.Fatalf("expected empty-transcript notice, got %q", out)
	}
}

func TestFormatTokenNumberHandlesMinIntAndNegatives(t *testing.T) {
	t.Parallel()

	minIntWant := "-9,223,372,036,854,775,808"
	if strconv.IntSize == 32 {
		minIntWant = "-2,147,483,648"
	}

	tests := []struct {
		in   int
		want string
	}{
		{0, "0"},
		{999, "999"},
		{1000, "1,000"},
		{1234567, "1,234,567"},
		{-5, "-5"},
		{-1000, "-1,000"},
		{-100000, "-100,000"},
		{-1234567, "-1,234,567"},
		{math.MinInt, minIntWant},
	}

	for _, tt := range tests {
		if got := formatTokenNumber(tt.in); got != tt.want {
			t.Errorf("formatTokenNumber(%d) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestParseSummarizeLimitNegativeAndInvertedBounds(t *testing.T) {
	t.Parallel()

	q, err := parseSummarizeLimit(nil, -5, -10)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if q.Count != 30 || q.MaxCount != 100 {
		t.Fatalf("negative bounds = (%d, %d), want (30, 100)", q.Count, q.MaxCount)
	}

	q, err = parseSummarizeLimit(nil, 80, 20)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if q.Count != 20 || q.MaxCount != 20 {
		t.Fatalf("inverted bounds = (%d, %d), want (20, 20)", q.Count, q.MaxCount)
	}
}

func TestSummarizeHelpUnknownProviderModelIsolationAndGeminiFallback(t *testing.T) {
	t.Parallel()

	br := &summarizeTestBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		dmChannels: map[string]*bridge.ChannelInfo{
			"#dev": {ID: "ch-dev", Name: "dev"},
		},
		channelPosts: map[string][]*bridge.Event{
			"ch-dev": {
				{Data: &bridge.ChannelMessageEvent{Sender: &bridge.UserInfo{Nick: "alice"}, Text: "hello world"}},
			},
		},
	}

	svc := NewUser(nil)
	svc.UserInfo = &bridge.UserInfo{Nick: serviceMattermost, User: serviceMattermost, Host: serviceName, Real: serviceMattermost}

	t.Run("summarize help prints usage", func(t *testing.T) {
		u, rc := newRecordingTestUserBridge(t, "[ai]\nEnabled = true\n", br.replayTestBridge)
		u.br = br

		summarize(u, svc, []string{"help"}, serviceMattermost)

		if out := rc.take(); !strings.Contains(out, "Usage: SUMMARIZE") {
			t.Fatalf("expected usage help for 'summarize help', got %q", out)
		}
	})

	t.Run("unknown provider does not fall through to gemini", func(t *testing.T) {
		u, rc := newRecordingTestUserBridge(t, "[ai]\nEnabled = true\nProvider = \"typo-provider\"\nToken = \"tok\"\n", br.replayTestBridge)
		u.br = br

		summarize(u, svc, []string{"#dev"}, serviceMattermost)

		if out := rc.take(); !strings.Contains(out, `Unknown AI provider "typo-provider".`) {
			t.Fatalf("expected unknown provider error, got %q", out)
		}
	})

	t.Run("cross-provider model isolation uses target default model", func(t *testing.T) {
		var gotModel atomic.Value

		aiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Model string `json:"model"`
			}

			_ = json.NewDecoder(r.Body).Decode(&body)
			gotModel.Store(body.Model)

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model":"` + body.Model + `","choices":[{"message":{"content":"ok"}}]}`))
		}))
		defer aiSrv.Close()

		tomlCfg := "[ai]\nEnabled = true\nProvider = \"gemini\"\nModel = \"gemini-2.5-pro\"\nOpenAIToken = \"tok\"\n[ai.URLs]\nopenai = \"" + aiSrv.URL + "\"\n"

		u, _ := newRecordingTestUserBridge(t, tomlCfg, br.replayTestBridge)
		u.br = br

		summarize(u, svc, []string{"#dev", "openai"}, serviceMattermost)

		if m, _ := gotModel.Load().(string); m != ai.DefaultOpenAIModel {
			t.Fatalf("OpenAI request model = %q, want %q (not gemini-2.5-pro)", m, ai.DefaultOpenAIModel)
		}
	})

	t.Run("gemini ResolveModel uses defaultModel as fallback prefix", func(t *testing.T) {
		var gotPath atomic.Value

		geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/models") {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"models":[]}`))

				return
			}

			gotPath.Store(r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`))
		}))
		defer geminiSrv.Close()

		tomlCfg := "[ai]\nEnabled = true\nProvider = \"gemini\"\nGeminiToken = \"tok\"\nURL = \"" + geminiSrv.URL + "\"\n[ai.Models]\ngemini = \"gemini-3-pro\"\n"

		u, _ := newRecordingTestUserBridge(t, tomlCfg, br.replayTestBridge)
		u.br = br

		summarize(u, svc, []string{"#dev", "gemini", "customshort"}, serviceMattermost)

		if p, _ := gotPath.Load().(string); !strings.Contains(p, "/models/gemini-3-customshort:generateContent") {
			t.Fatalf("Gemini generate path = %q, want gemini-3-customshort derived from defaultModel", p)
		}
	})
}

func TestParseSummarizeLimitSupportsDayAndWeekDurations(t *testing.T) {
	t.Parallel()

	before := time.Now()

	for _, tc := range []struct {
		arg  string
		want time.Duration
	}{
		{"7d", 7 * 24 * time.Hour},
		{"2w", 14 * 24 * time.Hour},
		{"90d", maxSummarizeDuration}, // clamped to 30d
	} {
		q, err := parseSummarizeLimit([]string{tc.arg}, 50, 200)
		if err != nil {
			t.Fatalf("parseSummarizeLimit(%q) unexpected error: %v", tc.arg, err)
		}

		delta := before.Sub(time.UnixMilli(q.Since))
		if q.Count != 0 || delta < tc.want-time.Minute || delta > tc.want+time.Minute {
			t.Fatalf("parseSummarizeLimit(%q): count=%d delta=%v want ~%v", tc.arg, q.Count, delta, tc.want)
		}
	}

	for _, badArg := range []string{"-2d", "4d-model"} {
		_, err := parseSummarizeLimit([]string{badArg}, 50, 200)
		if err == nil {
			t.Fatalf("expected error for %q", badArg)
		}
	}

	// Model names containing 'd' or 'w' must not be misparsed as durations.
	for _, tc := range []struct {
		args  []string
		model string
	}{
		{[]string{"gemini-4-hydrogen"}, "gemini-4-hydrogen"},
		{[]string{"ollama", "qwen-3-72b"}, "qwen-3-72b"},
	} {
		q, err := parseSummarizeLimit(tc.args, 50, 200)
		if err != nil || q.Model != tc.model || q.Since != 0 {
			t.Fatalf("parseSummarizeLimit(%v) = (%+v, %v), want model=%q since=0", tc.args, q, err, tc.model)
		}
	}
}

func TestSummarizeCancelsAndSuppressesOutputAcrossBridgeSwitch(t *testing.T) {
	t.Parallel()

	reqEntered := make(chan struct{})
	releaseSrv := make(chan struct{})
	reqCanceled := atomic.Bool{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		close(reqEntered)

		select {
		case <-r.Context().Done():
			reqCanceled.Store(true)
		case <-releaseSrv:
		}

		w.WriteHeader(http.StatusRequestTimeout)
	}))
	defer srv.Close()
	defer close(releaseSrv)

	brA := &stage4bBlockingBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		release:          make(chan struct{}),
		returnAfterWait:  true,
		channelResult:    &bridge.ChannelInfo{ID: "ch-dev", Name: "dev"},
		eventsResult: []*bridge.Event{{
			Data: &bridge.ChannelMessageEvent{
				ChannelID: "ch-dev",
				Sender:    &bridge.UserInfo{Nick: "alice", User: "u-alice"},
				Text:      "important decision",
				MessageID: "post-sum",
				CreateAt:  time.Now().UnixMilli(),
			},
		}},
	}
	close(brA.release)

	brB := &replayTestBridge{protocol: serviceMatrix}

	tomlCfg := "[ai]\nEnabled = true\nProvider = \"openai\"\nModel = \"gpt-4o-mini\"\n" +
		"OpenAIToken = \"test-token\"\nURL = \"" + srv.URL + "\"\n"

	u, rc := newRecordingTestUserBridge(t, tomlCfg, brA.replayTestBridge)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(brA)
	u.beginBridgeSessionLocked()
	u.eventLoopMutex.Unlock()

	svc := newStage4bServiceUser()
	u.Srv.Add(svc)
	rc.take()

	done := make(chan struct{})

	go func() {
		defer close(done)

		summarize(u, svc, []string{"#dev", "5"}, serviceMattermost)
	}()

	select {
	case <-reqEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("summarize did not issue AI HTTP request")
	}

	rc.take() // discard initial "Fetching messages..." notice

	u.stopSyncWorkers()
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(brB)
	u.beginBridgeSessionLocked()
	u.eventLoopMutex.Unlock()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("summarize did not exit promptly after session switch")
	}

	assert.Eventually(t, reqCanceled.Load, time.Second, 5*time.Millisecond, "expected AI HTTP request context to cancel on session switch")
	assert.Empty(t, rc.take(), "stale summarize must not emit failure or summary into new session")
}
