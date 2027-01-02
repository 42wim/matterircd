package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/gorilla/websocket"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/slackclient"
	"github.com/sirupsen/logrus"
	"github.com/slack-go/slack"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func loadTestSlackConfig(t *testing.T, tomlContent string) *config.Config {
	t.Helper()

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(tomlContent), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	return cfg
}

func TestResolveSlackPostGhostUsesCachedUser(t *testing.T) {
	cfg := loadTestSlackConfig(t, "")
	sc := slackclient.New(slackclient.Credentials{})
	sc.UpdateUser(slack.User{ID: "U_ALICE", Name: "alice"})

	s := &Slack{cfg: cfg, sc: sc, userByNick: make(map[string]string)}

	// Cached user resolves directly without touching RTM/REST GetUserInfo.
	ghost, ok := s.resolveSlackPostGhost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{Channel: "C123", User: "U_ALICE"},
	})
	assert.True(t, ok)
	assert.NotNil(t, ghost)
	assert.Equal(t, "alice", ghost.Nick)
	assert.Equal(t, "U_ALICE", ghost.User)

	// MessageChanged resolves SubMessage.User from cache too.
	changedGhost, ok := s.resolveSlackPostGhost(t.Context(), &slack.MessageEvent{
		Msg:        slack.Msg{Channel: "C123", SubType: subTypeMessageChanged},
		SubMessage: &slack.Msg{User: "U_ALICE"},
	})
	assert.True(t, ok)
	assert.Equal(t, "alice", changedGhost.Nick)

	// Mention token resolves nick without allocating UserInfo.
	assert.Equal(t, "@alice", s.formatSlackToken(t.Context(), "@U_ALICE"))
}

func TestHandleSlackTypingRespectsEnableTyping(t *testing.T) {
	sc := slackclient.New(slackclient.Credentials{})
	sc.UpdateUser(slack.User{ID: "U_ALICE", Name: "alice"})

	evCh := make(chan *bridge.Event, 2)

	// Disabled by default: typing events are dropped before allocating UserInfo.
	sDisabled := &Slack{cfg: loadTestSlackConfig(t, ""), sc: sc, eventChan: evCh, userByNick: make(map[string]string)}
	sDisabled.handleSlackTyping(t.Context(), &slack.UserTypingEvent{User: "U_ALICE", Channel: "C123"})
	assert.Empty(t, evCh)

	// Enabled: typing event is emitted.
	sEnabled := &Slack{cfg: loadTestSlackConfig(t, "EnableTyping = true\n"), sc: sc, eventChan: evCh, userByNick: make(map[string]string)}
	sEnabled.handleSlackTyping(t.Context(), &slack.UserTypingEvent{User: "U_ALICE", Channel: "C123"})

	if len(evCh) != 1 {
		t.Fatalf("expected 1 typing event, got %d", len(evCh))
	}

	ev := <-evCh
	assert.Equal(t, "typing", ev.Type)
}

func TestHandleSlackReactionHiddenSkipsReplySuffix(t *testing.T) {
	cfg := loadTestSlackConfig(t, "[slack]\nHideReactions = true\n")
	sc := slackclient.New(slackclient.Credentials{})
	sc.UpdateUser(slack.User{ID: "U_ALICE", Name: "alice"})

	evCh := make(chan *bridge.Event, 2)
	s := &Slack{cfg: cfg, sc: sc, eventChan: evCh, userByNick: make(map[string]string)}

	// With HideReactions = true and an uncached post, reaction still emits (for
	// mm-go-irckit side effects) without fetching parent message suffix via REST.
	s.handleSlackReaction(context.Background(), "U_ALICE", "C123", "1700000000.123456", "thumbsup", true)

	if len(evCh) != 1 {
		t.Fatalf("expected 1 reaction event, got %d", len(evCh))
	}

	ev := <-evCh
	rx, ok := ev.Data.(*bridge.ReactionAddEvent)
	assert.True(t, ok)
	assert.Empty(t, rx.Message)
	assert.Equal(t, "U_ALICE", rx.Sender.User)
}

func TestSlackIDRoundTripAndPlainHelpers(t *testing.T) {
	// Standard timestamp round-trip.
	id := encodeSlackID("C0123456789", "1700000000.000123")
	ch, ts, ok := decodeSlackID(id)
	assert.True(t, ok)
	assert.Equal(t, "C0123456789", ch)
	assert.Equal(t, "1700000000.000123", ts)

	// Leading-zero timestamp falls back to raw encoding and still round-trips.
	rawID := encodeSlackID("C0123456789", "01700000000.123456")
	ch, ts, ok = decodeSlackID(rawID)
	assert.True(t, ok)
	assert.Equal(t, "C0123456789", ch)
	assert.Equal(t, "01700000000.123456", ts)

	// Plain message fast path.
	text, handled := formatSlackMsgOpts(&slack.Msg{Text: "hello\nworld"}, 0, false)
	assert.True(t, handled)
	assert.Equal(t, "hello\nworld", text)

	// Plain vs whitespace nick sanitization.
	assert.Equal(t, "alice.smith", sanitizeSlackNick("alice.smith"))
	assert.Equal(t, "Alice.Smith", sanitizeSlackNick("  Alice   Smith  "))

	// Archive URL guard and match.
	_, _, ok = parseSlackArchiveURL("https://github.com/42wim/matterircd/pull/1268")
	assert.False(t, ok)

	archCh, archTS, ok := parseSlackArchiveURL("https://team.slack.com/archives/C0123456789/p1700000000123456")
	assert.True(t, ok)
	assert.Equal(t, "C0123456789", archCh)
	assert.Equal(t, "1700000000.123456", archTS)
}

func startMockSlackServer(t *testing.T, apiHandler http.HandlerFunc) {
	t.Helper()

	upgrader := websocket.Upgrader{
		CheckOrigin: func(*http.Request) bool { return true },
	}

	var srv *httptest.Server

	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ws":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()

			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"hello"}`))

			for {
				_, _, readErr := conn.ReadMessage()
				if readErr != nil {
					return
				}
			}
		case "/rtm.connect":
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"

			w.Header().Set("Content-Type", "application/json")

			encErr := json.NewEncoder(w).Encode(map[string]any{
				"ok":   true,
				"url":  wsURL,
				"self": map[string]any{"id": "U_ME", "name": "me"},
				"team": map[string]any{"id": "T_TEST", "name": "TestTeam"},
			})
			if encErr != nil {
				http.Error(w, encErr.Error(), http.StatusInternalServerError)
			}
		case "/users.list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"members":[{"id":"U_ME","name":"me"},{"id":"U_ALICE","name":"alice"}]}`))
		default:
			apiHandler(w, r)
		}
	}))

	targetURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	prevTransport := http.DefaultTransport
	http.DefaultTransport = &rewriteHostTransport{
		base:   prevTransport,
		target: targetURL,
	}

	t.Cleanup(func() {
		http.DefaultTransport = prevTransport

		srv.Close()
	})
}

type rewriteHostTransport struct {
	base   http.RoundTripper
	target *url.URL
}

func (rt *rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.URL.Scheme = rt.target.Scheme
	cloned.URL.Host = rt.target.Host
	cloned.URL.Path = strings.TrimPrefix(cloned.URL.Path, "/api")
	cloned.Host = rt.target.Host

	return rt.base.RoundTrip(cloned)
}

func TestSlackCombinedUsersConversationsAndEmptySyncReplaySkip(t *testing.T) {
	const sinceMS int64 = 1700002000000

	var (
		mu             sync.Mutex
		convTypeCalls  []string
		historyCalls   = make(map[string]int)
		rejectIMInConv bool
	)

	startMockSlackServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		err := r.ParseForm()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		switch r.URL.Path {
		case "/users.conversations":
			typesParam := r.FormValue("types")

			mu.Lock()

			convTypeCalls = append(convTypeCalls, typesParam)
			rejectIM := rejectIMInConv
			mu.Unlock()

			if rejectIM && slices.Contains(strings.Split(typesParam, ","), "im") {
				_, _ = w.Write([]byte(`{"ok":false,"error":"missing_scope"}`))

				return
			}

			_, _ = w.Write([]byte(`{"ok":true,"channels":[{"id":"C_QUIET","name":"quiet","is_channel":true,"is_member":true},{"id":"C_EMPTY","name":"empty","is_channel":true,"is_member":true},{"id":"C_ACTIVE","name":"active","is_channel":true,"is_member":true},{"id":"C_UNKNOWN","name":"unknown","is_channel":true,"is_member":true},{"id":"D_ALICE","is_im":true,"user":"U_ALICE","is_open":true}]}`))
		case "/client.counts":
			_, _ = w.Write([]byte(`{"ok":true,"channels":[{"id":"C_QUIET","latest":"1700000000.000000"},{"id":"C_EMPTY","latest":"0000000000.000000"},{"id":"C_ACTIVE","latest":"1700005000.000000"}],"ims":[{"id":"D_ALICE","latest":"1700001000.000000"}]}`))
		case "/conversations.replies":
			_, _ = w.Write([]byte(`{"ok":true,"messages":[{"type":"message","user":"U_ALICE","text":"reply2","ts":"1700000000.000300","thread_ts":"1700000000.000100"},{"type":"message","user":"U_ALICE","text":"root","ts":"1700000000.000100","thread_ts":"1700000000.000100"}]}`))
		case "/search.messages":
			_, _ = w.Write([]byte(`{"ok":true,"messages":{"matches":[{"channel":{"id":"C12345678","name":"general"},"user":"U_ALICE","text":"hit2","ts":"1700000000.000200","permalink":"https://t.slack.com/archives/C12345678/p1700000000000200"},{"channel":{"id":"C12345678","name":"general"},"user":"U_ALICE","text":"hit1","ts":"1700000000.000100","permalink":"https://t.slack.com/archives/C12345678/p1700000000000100"}]}}`))
		case "/conversations.history":
			chID := r.FormValue("channel")

			mu.Lock()
			historyCalls[chID]++
			mu.Unlock()

			if chID == "C_ACTIVE" {
				_, _ = w.Write([]byte(`{"ok":true,"messages":[{"type":"message","user":"U_ALICE","text":"fresh","ts":"1700005000.000000"}]}`))

				return
			}

			_, _ = w.Write([]byte(`{"ok":true,"messages":[]}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})

	sc := slackclient.New(slackclient.Credentials{Token: "mock-token"}) //nolint:gosec // mock token in test
	sc.LazyPublicChannels = true

	err := sc.Login()
	if err != nil {
		t.Fatalf("slackclient Login failed: %v", err)
	}

	t.Cleanup(func() {
		_ = sc.Logout()
	})

	s := &Slack{
		cfg:        loadTestSlackConfig(t, ""),
		sc:         sc,
		userByNick: make(map[string]string),
	}

	chs := s.GetChannels()
	assert.Len(t, chs, 5)

	// Single combined users.conversations request covering channels, mpim, and im.
	mu.Lock()
	assert.Equal(t, []string{"public_channel,private_channel,mpim,im"}, convTypeCalls)
	mu.Unlock()

	// Quiet channels and quiet DM skip conversations.history on initial sync.
	for _, quietID := range []string{"C_QUIET", "C_EMPTY", "D_ALICE"} {
		evs := s.GetSyncReplayEvents(t.Context(), quietID, sinceMS, false)
		assert.NotNil(t, evs)
		assert.Empty(t, evs)
	}

	// Active channel and channel without known latest timestamp fetch history.
	activeEvs := s.GetSyncReplayEvents(t.Context(), "C_ACTIVE", sinceMS, false)
	assert.Len(t, activeEvs, 1)

	unknownEvs := s.GetSyncReplayEvents(t.Context(), "C_UNKNOWN", sinceMS, false)
	assert.NotNil(t, unknownEvs)
	assert.Empty(t, unknownEvs)

	mu.Lock()
	assert.Equal(t, 0, historyCalls["C_QUIET"])
	assert.Equal(t, 0, historyCalls["C_EMPTY"])
	assert.Equal(t, 0, historyCalls["D_ALICE"])
	assert.Equal(t, 1, historyCalls["C_ACTIVE"])
	assert.Equal(t, 1, historyCalls["C_UNKNOWN"])
	mu.Unlock()

	// Reconnect and explicit manual GetReplayEvents must still query conversations.history.
	_ = s.GetSyncReplayEvents(t.Context(), "C_QUIET", sinceMS, true)
	_ = s.GetReplayEvents(t.Context(), "C_QUIET", sinceMS)

	mu.Lock()
	assert.Equal(t, 2, historyCalls["C_QUIET"])

	rejectIMInConv = true
	convTypeCalls = nil
	mu.Unlock()

	// Fallback when token lacks im:read retries without im and still loads channels.
	sc.InvalidateChannels()

	fallbackChs := s.GetChannels()
	assert.NotEmpty(t, fallbackChs)

	mu.Lock()
	assert.Equal(t, []string{"public_channel,private_channel,mpim,im", "public_channel,private_channel,mpim"}, convTypeCalls)
	mu.Unlock()
}

func TestSlackTransientUsersConversationsErrorSkipsFallbackAndCounts(t *testing.T) {
	var (
		mu            sync.Mutex
		failTransient bool
		convCalls     []string
		countsCalls   int
	)

	startMockSlackServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		err := r.ParseForm()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		switch r.URL.Path {
		case "/users.conversations":
			mu.Lock()

			convCalls = append(convCalls, r.FormValue("types"))
			shouldFail := failTransient
			mu.Unlock()

			if shouldFail {
				_, _ = w.Write([]byte(`{"ok":false,"error":"internal_error"}`))

				return
			}

			_, _ = w.Write([]byte(`{"ok":true,"channels":[{"id":"C_ONE","name":"one","is_channel":true,"is_member":true},{"id":"D_ALICE","is_im":true,"user":"U_ALICE","is_open":true}]}`))
		case "/client.counts":
			mu.Lock()
			countsCalls++
			mu.Unlock()

			_, _ = w.Write([]byte(`{"ok":true,"channels":[{"id":"C_ONE","latest":"1700000000.000000"}],"ims":[{"id":"D_ALICE","latest":"1700000000.000000"}]}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})

	sc := slackclient.New(slackclient.Credentials{Token: "mock-token"}) //nolint:gosec // mock token in test
	sc.LazyPublicChannels = true

	err := sc.Login()
	if err != nil {
		t.Fatalf("slackclient Login failed: %v", err)
	}

	t.Cleanup(func() {
		_ = sc.Logout()
	})

	initial, err := sc.GetConversations()
	if err != nil {
		t.Fatalf("initial GetConversations failed: %v", err)
	}

	assert.Len(t, initial, 2)

	mu.Lock()
	failTransient = true
	convCalls = nil
	countsCalls = 0
	mu.Unlock()

	// Transient non-scope failure must not retry without im and must skip client.counts.
	snapshot, err := sc.RefreshConversations()
	if err == nil {
		t.Fatal("expected RefreshConversations error on transient failure")
	}

	assert.Len(t, snapshot, 2)

	mu.Lock()
	assert.Equal(t, []string{"public_channel,private_channel,mpim,im"}, convCalls)
	assert.Equal(t, 0, countsCalls)
	mu.Unlock()
}

func TestSlackTSMillisOKAndMalformedLatestTSDoesNotSkipReplay(t *testing.T) {
	ms, ok := slackTSMillisOK("1700000000.000000")
	assert.True(t, ok)
	assert.Equal(t, int64(1700000000000), ms)

	ms, ok = slackTSMillisOK("0000000000.000000")
	assert.True(t, ok)
	assert.Equal(t, int64(0), ms)

	for _, bad := range []string{"", "invalid", "abc.def", "1700000000", "-1.000000"} {
		got, valid := slackTSMillisOK(bad)
		assert.False(t, valid, "expected %q to fail parsing", bad)
		assert.Equal(t, int64(0), got)
	}

	var (
		mu           sync.Mutex
		historyCalls int
	)

	startMockSlackServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/users.conversations":
			_, _ = w.Write([]byte(`{"ok":true,"channels":[{"id":"C_BADTS","name":"badts","is_channel":true,"is_member":true}]}`))
		case "/client.counts":
			_, _ = w.Write([]byte(`{"ok":true,"channels":[{"id":"C_BADTS","latest":"not-a-timestamp"}]}`))
		case "/conversations.replies":
			_, _ = w.Write([]byte(`{"ok":true,"messages":[{"type":"message","user":"U_ALICE","text":"reply2","ts":"1700000000.000300","thread_ts":"1700000000.000100"},{"type":"message","user":"U_ALICE","text":"root","ts":"1700000000.000100","thread_ts":"1700000000.000100"}]}`))
		case "/search.messages":
			_, _ = w.Write([]byte(`{"ok":true,"messages":{"matches":[{"channel":{"id":"C12345678","name":"general"},"user":"U_ALICE","text":"hit2","ts":"1700000000.000200","permalink":"https://t.slack.com/archives/C12345678/p1700000000000200"},{"channel":{"id":"C12345678","name":"general"},"user":"U_ALICE","text":"hit1","ts":"1700000000.000100","permalink":"https://t.slack.com/archives/C12345678/p1700000000000100"}]}}`))
		case "/conversations.history":
			mu.Lock()
			historyCalls++
			mu.Unlock()

			_, _ = w.Write([]byte(`{"ok":true,"messages":[]}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})

	sc := slackclient.New(slackclient.Credentials{Token: "mock-token"}) //nolint:gosec // mock token in test
	sc.LazyPublicChannels = true

	err := sc.Login()
	if err != nil {
		t.Fatalf("slackclient Login failed: %v", err)
	}

	t.Cleanup(func() {
		_ = sc.Logout()
	})

	s := &Slack{
		cfg:        loadTestSlackConfig(t, ""),
		sc:         sc,
		userByNick: make(map[string]string),
	}

	_ = s.GetChannels()
	_ = s.GetSyncReplayEvents(t.Context(), "C_BADTS", 1700002000000, false)

	mu.Lock()
	assert.Equal(t, 1, historyCalls)
	mu.Unlock()
}

func TestSlackSelfDMBotEditAndDisconnectedGuards(t *testing.T) {
	startMockSlackServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/users.conversations":
			_, _ = w.Write([]byte(`{"ok":true,"channels":[{"id":"D_SELF","is_im":true,"user":"U_ME","is_open":true}]}`))
		case "/client.counts":
			_, _ = w.Write([]byte(`{"ok":true,"ims":[{"id":"D_SELF","latest":"1700000000.000000"}]}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})

	sc := slackclient.New(slackclient.Credentials{Token: "mock-token"}) //nolint:gosec // mock token in test
	sc.LazyPublicChannels = true

	err := sc.Login()
	if err != nil {
		t.Fatalf("slackclient Login failed: %v", err)
	}

	t.Cleanup(func() {
		_ = sc.Logout()
	})

	_, err = sc.GetConversations()
	if err != nil {
		t.Fatalf("GetConversations failed: %v", err)
	}

	// Self-DM must resolve to selfID from cache without falling through to REST.
	otherID, ok := sc.GetDMOtherUserID("D_SELF", "U_ME")
	assert.True(t, ok)
	assert.Equal(t, "U_ME", otherID)

	// Bot message edits (message_changed with SubMessage) and modern app posts
	// with empty User and non-empty BotID must resolve without panicking or erroring.
	botEdit, err := sc.GetUserFromMessage(&slack.MessageEvent{
		Msg: slack.Msg{SubType: "message_changed"},
		SubMessage: &slack.Msg{
			SubType:  "bot_message",
			BotID:    "B_CI",
			Username: "ci-bot",
		},
	})
	if err != nil {
		t.Fatalf("GetUserFromMessage bot edit failed: %v", err)
	}

	assert.True(t, botEdit.IsBot)
	assert.Equal(t, "ci-bot", botEdit.Name)

	// Nil SubMessage on message_changed must not panic.
	_, _ = sc.GetUserFromMessage(&slack.MessageEvent{
		Msg: slack.Msg{SubType: "message_changed"},
	})

	// Disconnected WebSocket must fail WsPing fast instead of blocking on outgoingMessages.
	sc.SetWSConnected(false)

	err = sc.WsPing(t.Context())
	if err == nil {
		t.Fatal("expected WsPing error when WebSocket is disconnected")
	}

	sc.MarkAuthExpired()
	assert.False(t, sc.Connected())
}

func TestSlackFormatQuotedPostPreservesAttachmentSpaces(t *testing.T) {
	s := &Slack{
		cfg: loadTestSlackConfig(t, ""),
	}

	// Fallback-only attachment must preserve spaces rather than applying sanitizeSlackNick dots.
	fallbackOnly := &slack.Msg{
		Attachments: []slack.Attachment{
			{Fallback: "Build failed on master branch"},
		},
	}
	assert.Equal(t, "Build failed on master branch", s.formatQuotedPostText(t.Context(), fallbackOnly))

	// Text attachment must also preserve spaces and formatting cleanly.
	withText := &slack.Msg{
		Attachments: []slack.Attachment{
			{Text: "Deployment finished for prod cluster"},
		},
	}
	assert.Equal(t, "Deployment finished for prod cluster", s.formatQuotedPostText(t.Context(), withText))
}

func TestSlackResolveNickEvictsStaleRenameEntry(t *testing.T) {
	cfg := loadTestSlackConfig(t, "")
	rc := cfg.Current()

	s := &Slack{
		cfg:        cfg,
		userByNick: make(map[string]string),
		nickByUser: make(map[string]string),
	}

	u1 := &slack.User{ID: "U1", Name: "alice"}
	assert.Equal(t, "alice", s.resolveSlackNick(u1, rc))

	// U1 renames to alicia; old "alice" mapping must be released.
	u1Renamed := &slack.User{ID: "U1", Name: "alicia"}
	assert.Equal(t, "alicia", s.resolveSlackNick(u1Renamed, rc))

	// U2 claiming "alice" must NOT collide with U1's stale nick.
	u2 := &slack.User{ID: "U2", Name: "alice"}
	assert.Equal(t, "alice", s.resolveSlackNick(u2, rc))

	s.RLock()
	assert.Equal(t, "U2", s.userByNick["alice"])
	assert.Equal(t, "U1", s.userByNick["alicia"])
	s.RUnlock()
}

func TestSlackResolveBotEditsAppPostsAndTypingCacheBound(t *testing.T) {
	cfg := loadTestSlackConfig(t, "")
	sc := slackclient.New(slackclient.Credentials{Token: "xoxb-test"})
	s := &Slack{
		cfg:        cfg,
		sc:         sc,
		userByNick: make(map[string]string),
		nickByUser: make(map[string]string),
	}

	// Bot edit via message_changed resolves ghost without polluting slackclient user cache.
	ghost, ok := s.resolveSlackPostGhost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{Channel: "C1", SubType: subTypeMessageChanged},
		SubMessage: &slack.Msg{
			SubType:  subTypeBotMessage,
			BotID:    "B_DEPLOY",
			Username: "deploy-bot",
		},
	})
	assert.True(t, ok)
	assert.Equal(t, "deploy-bot", ghost.Nick)
	assert.Nil(t, sc.GetUser("B_DEPLOY"))

	// Modern Slack app message with BotProfile (empty User/Username/BotID) resolves app name and ID.
	appMsg := &slack.Msg{
		BotProfile: &slack.BotProfile{ID: "B_APP", Name: "PagerDuty"},
	}

	botUser, err := sc.GetUserFromMessage(&slack.MessageEvent{Msg: *appMsg})
	if err != nil {
		t.Fatalf("GetUserFromMessage returned unexpected error: %v", err)
	}

	assert.NotNil(t, botUser)
	assert.Equal(t, "B_APP", botUser.ID)
	assert.Equal(t, "PagerDuty", botUser.Name)

	appGhost := s.msgAuthorGhost(t.Context(), appMsg)
	assert.Equal(t, "PagerDuty", appGhost.Nick)
	assert.Equal(t, "B_APP", appGhost.User)

	// allowSendTyping debounces within 4s and stays bounded by slackTypingCacheSize.
	assert.True(t, s.allowSendTyping("#general", 100))
	assert.False(t, s.allowSendTyping("#general", 103))
	assert.True(t, s.allowSendTyping("#general", 104))

	for i := range slackTypingCacheSize + 100 {
		_ = s.allowSendTyping(fmt.Sprintf("#chan-%d", i), 200)
	}

	s.typingMu.Lock()
	cacheLen := s.lastTypingSent.Len()
	s.typingMu.Unlock()

	assert.Equal(t, slackTypingCacheSize, cacheLen)
}

func TestSlackPR5aUserInfoDedupReactionMissAndUpdateLastViewed(t *testing.T) {
	var (
		mu            sync.Mutex
		userInfoCalls int
		repliesCalls  int
		markCalls     int
		lastMarkedTS  string
		historyMode   string
	)

	startMockSlackServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		err := r.ParseForm()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		switch r.URL.Path {
		case "/users.info":
			mu.Lock()
			userInfoCalls++
			mu.Unlock()

			_, _ = w.Write([]byte(`{"ok":false,"error":"user_not_found"}`))
		case "/conversations.replies":
			mu.Lock()
			repliesCalls++
			mu.Unlock()

			_, _ = w.Write([]byte(`{"ok":false,"error":"thread_not_found"}`))
		case "/conversations.history":
			mu.Lock()
			mode := historyMode
			mu.Unlock()

			switch mode {
			case "error":
				_, _ = w.Write([]byte(`{"ok":false,"error":"ratelimited"}`))
			case "empty":
				_, _ = w.Write([]byte(`{"ok":true,"messages":[]}`))
			default:
				_, _ = w.Write([]byte(`{"ok":true,"messages":[{"type":"message","user":"U_ALICE","text":"hi","ts":"1700009999.000123"}]}`))
			}
		case "/conversations.mark":
			mu.Lock()
			markCalls++
			lastMarkedTS = r.FormValue("ts")
			mu.Unlock()

			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})

	sc := slackclient.New(slackclient.Credentials{Token: "mock-token"}) //nolint:gosec // mock token in test
	sc.LazyPublicChannels = true

	err := sc.Login()
	if err != nil {
		t.Fatalf("slackclient Login failed: %v", err)
	}

	t.Cleanup(func() {
		_ = sc.Logout()
	})

	cfg := loadTestSlackConfig(t, "")
	s := &Slack{
		cfg:        cfg,
		sc:         sc,
		eventChan:  make(chan *bridge.Event, 8),
		done:       make(chan struct{}),
		userByNick: make(map[string]string),
		nickByUser: make(map[string]string),
	}

	// Each missing-user lookup must issue at most one users.info HTTP request (not two).
	_, ok := s.resolveSlackPostGhost(t.Context(), &slack.MessageEvent{Msg: slack.Msg{Channel: "C1", User: "U_MISS1"}})
	assert.False(t, ok)

	s.handleSlackReaction(t.Context(), "U_MISS2", "C1", "1700000000.000001", "thumbsup", true)
	s.handleItemPin(t.Context(), "U_MISS3", "C1", &slack.Message{Msg: slack.Msg{Text: "msg", Timestamp: "1700000000.000001"}}, "", subTypePinAdded)

	mu.Lock()
	gotUserInfoCalls := userInfoCalls
	mu.Unlock()

	assert.Equal(t, 3, gotUserInfoCalls)

	// Reaction context miss must issue only one conversations.replies request (not two).
	_, suffix, _ := s.resolveReactionContext(t.Context(), "C1", "1700000000.000002", false, false)
	assert.Empty(t, suffix)

	mu.Lock()
	gotRepliesCalls := repliesCalls
	mu.Unlock()

	assert.Equal(t, 1, gotRepliesCalls)

	// UpdateLastViewed must not fabricate a cursor on error or empty history.
	mu.Lock()
	historyMode = "error"
	mu.Unlock()

	s.UpdateLastViewed(t.Context(), "C1")

	mu.Lock()
	historyMode = "empty"
	mu.Unlock()

	s.UpdateLastViewed(t.Context(), "C1")

	mu.Lock()
	gotMarkCalls := markCalls
	mu.Unlock()

	assert.Equal(t, 0, gotMarkCalls)

	// UpdateLastViewed marks the exact latest message timestamp when history succeeds.
	mu.Lock()
	historyMode = "ok"
	mu.Unlock()

	s.UpdateLastViewed(t.Context(), "C1")

	mu.Lock()
	gotMarkCalls = markCalls
	gotMarkedTS := lastMarkedTS
	mu.Unlock()

	assert.Equal(t, 1, gotMarkCalls)
	assert.Equal(t, "1700009999.000123", gotMarkedTS)
}

func TestSlackPR5aOwnEditUpdatesParentCacheWhenDisableShowOwnModified(t *testing.T) {
	startMockSlackServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	sc := slackclient.New(slackclient.Credentials{Token: "mock-token"}) //nolint:gosec // mock token in test
	sc.LazyPublicChannels = true

	err := sc.Login()
	if err != nil {
		t.Fatalf("slackclient Login failed: %v", err)
	}

	t.Cleanup(func() {
		_ = sc.Logout()
	})

	sc.UpdateUser(slack.User{ID: "U_ME", Name: "me"})

	cfg := loadTestSlackConfig(t, "[slack]\nDisableShowOwnModified = true\n")
	parentCache, _ := lru.New[string, slackCachedPost](16)
	rootCache, _ := lru.New[string, string](16)
	evCh := make(chan *bridge.Event, 4)

	s := &Slack{
		cfg:                cfg,
		sc:                 sc,
		eventChan:          evCh,
		done:               make(chan struct{}),
		userByNick:         make(map[string]string),
		nickByUser:         make(map[string]string),
		msgParentCache:     parentCache,
		msgThreadRootCache: rootCache,
	}

	me := &bridge.UserInfo{Nick: "me", User: "U_ME", Me: true}
	s.cachePost("C1", "1700000000.000100", "1700000000.000050", me, "before edit")

	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{
			Channel:   "C1",
			SubType:   subTypeMessageChanged,
			Timestamp: "1700000001.000000",
		},
		SubMessage: &slack.Msg{
			User:      "U_ME",
			Timestamp: "1700000000.000100",
			Text:      "after edit",
			Edited:    &slack.Edited{User: "U_ME", Timestamp: "1700000001.000000"},
		},
		PreviousMessage: &slack.Msg{
			User:      "U_ME",
			Timestamp: "1700000000.000100",
			Text:      "before edit",
		},
	})

	assert.Empty(t, evCh)

	cp, ok := s.getCachedPostOnly("C1", "1700000000.000100")
	assert.True(t, ok)
	assert.Equal(t, "after edit", cp.message)
	assert.Equal(t, "1700000000.000050", cp.rootTS)
}

func TestSlackPR5aLogoutOrderAndRTMConnectionEvents(t *testing.T) {
	cfg := loadTestSlackConfig(t, "[slack]\nForceSyncOnReconnect = true\n")
	wsCtx, wsCancel := context.WithCancel(t.Context())
	evCh := make(chan *bridge.Event, 4)

	var (
		mu          sync.Mutex
		wsErrors    []error
		connectDone = make(chan struct{}, 2)
	)

	s := &Slack{
		cfg:        cfg,
		sc:         slackclient.New(slackclient.Credentials{}),
		eventChan:  evCh,
		done:       make(chan struct{}),
		wsCancel:   wsCancel,
		userByNick: make(map[string]string),
		nickByUser: make(map[string]string),
		onConnect: func() {
			connectDone <- struct{}{}
		},
		onWsError: func(err error) {
			mu.Lock()

			wsErrors = append(wsErrors, err)

			mu.Unlock()
		},
	}

	s.claimSlackNick("U_ALICE", "Alice")
	assert.Equal(t, "U_ALICE", s.lookupUserIDByNick("ALICE"))

	// ConnectionErrorEvent marks disconnected and invokes onWsError.
	connErr := fmt.Errorf("dial failed")
	s.handleSlackConnectionEvent(wsCtx, &slack.ConnectionErrorEvent{Attempt: 1, Backoff: time.Second, ErrorObj: connErr})
	assert.True(t, s.wasDisconnected.Load())
	assert.Positive(t, s.disconnectedAt.Load())

	mu.Lock()
	gotErrs := len(wsErrors)
	mu.Unlock()

	assert.Equal(t, 1, gotErrs)

	// Other RTM error events are logged safely without panicking.
	s.handleSlackConnectionEvent(wsCtx, &slack.RTMError{Code: 1, Msg: "err"})
	s.handleSlackConnectionEvent(wsCtx, &slack.IncomingEventError{ErrorObj: connErr})
	s.handleSlackConnectionEvent(wsCtx, &slack.UnmarshallingErrorEvent{ErrorObj: connErr})
	s.handleSlackConnectionEvent(wsCtx, &slack.RateLimitEvent{})

	// Heavy reconnect clears nick maps, triggers user prefetch, and invokes onConnect.
	s.handleSlackConnectionEvent(wsCtx, &slack.ConnectedEvent{})

	select {
	case <-connectDone:
	case <-time.After(2 * time.Second):
		t.Fatal("expected onConnect after reconnect")
	}

	select {
	case ev := <-evCh:
		assert.Equal(t, "users_loaded", ev.Type)
	case <-time.After(2 * time.Second):
		t.Fatal("expected users_loaded after heavy reconnect")
	}

	assert.Empty(t, s.lookupUserIDByNick("alice"))

	// Tracked worker exits before Logout returns, and LogoutEvent is emitted.
	workerExited := make(chan struct{})

	s.goTracked(func() {
		<-wsCtx.Done()
		close(workerExited)
	})

	err := s.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	select {
	case <-workerExited:
	default:
		t.Fatal("expected Logout to wait for tracked handleSlack worker")
	}

	select {
	case ev := <-evCh:
		assert.Equal(t, "logout", ev.Type)
	default:
		t.Fatal("expected logout event on eventChan")
	}

	// Post-logout callbacks must be suppressed.
	s.wasDisconnected.Store(true)
	s.handleSlackConnectionEvent(wsCtx, &slack.ConnectedEvent{})
	s.handleSlackConnectionEvent(wsCtx, &slack.ConnectionErrorEvent{Attempt: 2, ErrorObj: connErr})
	s.handleSlackConnectionEvent(wsCtx, &slack.DisconnectedEvent{Cause: connErr})
	s.handleSlackConnectionEvent(wsCtx, &slack.InvalidAuthEvent{})
	s.onUsersLoaded()
	assert.False(t, s.UsersReady())
	assert.False(t, s.authExpired.Load())
	assert.Empty(t, connectDone)

	mu.Lock()
	gotErrs = len(wsErrors)
	mu.Unlock()

	assert.Equal(t, 1, gotErrs)
}

func assertSlackCanceled(t *testing.T, name string, err error) {
	t.Helper()

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("%s: expected context.Canceled, got %v", name, err)
	}
}

func TestSlackPR5bNewContextClientTimeoutAndMethodCancellation(t *testing.T) {
	startMockSlackServer(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}

		w.WriteHeader(http.StatusGatewayTimeout)
	})

	cfg := loadTestSlackConfig(t, "ClientTimeout = 17\nEnableTyping = true\n")
	evCh := make(chan *bridge.Event, 8)

	connCtx, connCancel := context.WithCancel(t.Context())
	defer connCancel()

	connected := make(chan struct{}, 1)

	br, err := New(connCtx, cfg, bridge.Credentials{Token: "mock-token"}, evCh, func() { //nolint:gosec // mock token in test
		connected <- struct{}{}
	})
	if err != nil {
		t.Fatalf("slack.New failed: %v", err)
	}

	s, ok := br.(*Slack)
	assert.True(t, ok)
	assert.Equal(t, 17, s.sc.Timeout)

	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		t.Fatal("expected onConnect callback")
	}

	select {
	case ev := <-evCh:
		assert.Equal(t, "users_loaded", ev.Type)
	case <-time.After(2 * time.Second):
		t.Fatal("expected users_loaded event")
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	assertSlackCanceled(t, "Invite", s.Invite(canceledCtx, "C123", "U123"))
	assertSlackCanceled(t, "Part", s.Part(canceledCtx, "C123"))
	assertSlackCanceled(t, "Kick", s.Kick(canceledCtx, "C123", "U123"))
	assertSlackCanceled(t, "SetTopic", s.SetTopic(canceledCtx, "C123", "topic"))
	assertSlackCanceled(t, "SetStatus", s.SetStatus(canceledCtx, "away"))

	assert.Empty(t, s.Topic(canceledCtx, "C_MISSING"))
	assert.Equal(t, "C_MISSING", s.GetChannelName(canceledCtx, "C_MISSING"))
	assert.Nil(t, s.GetDMUser(canceledCtx, "D0123456789"))
	assert.Empty(t, s.GetUser(canceledCtx, "U_MISSING").User)
	assert.Empty(t, s.UserDetails(canceledCtx, "U_MISSING").Email)

	s.claimSlackNick("U_MISSING", "missing")
	assert.Nil(t, s.GetUserByUsername(canceledCtx, "missing"))

	_, err = s.StatusUser(canceledCtx, "U_MISSING")
	assertSlackCanceled(t, "StatusUser", err)

	// Event handlers and token formatting return immediately on canceled ctx without stalling.
	assert.Equal(t, "@U_MISSING", s.cleanupMessage(canceledCtx, "<@U_MISSING>"))

	_, ok = s.resolveSlackPostGhost(canceledCtx, &slack.MessageEvent{Msg: slack.Msg{Channel: "C123", User: "U_MISSING"}})
	assert.False(t, ok)

	s.handleSlackTyping(canceledCtx, &slack.UserTypingEvent{User: "U_MISSING", Channel: "C123"})
	s.handleSlackReaction(canceledCtx, "U_MISSING", "C123", "1700000000.000001", "thumbsup", true)
	s.handleItemPin(canceledCtx, "U_MISSING", "C123", &slack.Message{Msg: slack.Msg{Text: "msg", Timestamp: "1700000000.000001"}}, "", subTypePinAdded)
	assert.Empty(t, evCh)

	// Canceling New's parent ctx cancels wsCtx and lets handleSlack exit cleanly.
	connCancel()

	err = s.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	// New with a pre-canceled ctx fails immediately without hanging.
	_, err = New(canceledCtx, cfg, bridge.Credentials{Team: "example", Login: "u", Pass: "p"}, evCh, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("New(canceledCtx): expected context.Canceled, got %v", err)
	}
}

func TestSlackUserHostFallback(t *testing.T) {
	info := buildSlackUserInfo(&slack.User{ID: "U0123456789", Name: "testuser"}, "testuser", "T1", true)
	assert.Equal(t, "U0123456789", info.User)
	assert.Equal(t, "slack.com", info.Host)
	assert.Equal(t, "testuser", info.Real)

	nameFallback := buildSlackUserInfo(&slack.User{
		ID:       "U0123456790",
		Name:     "jdoe",
		RealName: "   ",
		Profile: slack.UserProfile{
			RealName:  " ",
			FirstName: " Jane ",
			LastName:  " Doe ",
		},
	}, "jdoe", "T1", false)
	assert.Equal(t, "Jane Doe", nameFallback.Real)

	displayFallback := buildSlackUserInfo(&slack.User{
		ID:   "U0123456791",
		Name: "ops",
		Profile: slack.UserProfile{
			DisplayName: "Ops Team",
		},
	}, "ops", "T1", false)
	assert.Equal(t, "Ops Team", displayFallback.Real)

	var s Slack

	assert.Equal(t, "slack.com", s.slackHost())
}

func TestSlackUserDetailsIncludesPhone(t *testing.T) {
	cfg := loadTestSlackConfig(t, "")
	sc := slackclient.New(slackclient.Credentials{})
	sc.UpdateUser(slack.User{
		ID:   "U0123456789",
		Name: "alice",
		Profile: slack.UserProfile{
			Email:         "alice@example.com",
			Phone:         "+15550100123",
			Title:         "Staff Engineer",
			ImageOriginal: "https://example.com/alice.png",
		},
	})
	sc.UpdateUser(slack.User{
		ID:    "U_BOT",
		Name:  "helperbot",
		IsBot: true,
		Profile: slack.UserProfile{
			Email:         "bot@example.com",
			Phone:         "+15550100999",
			Title:         "Automated",
			ImageOriginal: "https://example.com/bot.png",
		},
	})

	s := &Slack{cfg: cfg, sc: sc, userByNick: make(map[string]string)}

	userDetails := s.UserDetails(t.Context(), "U0123456789")
	assert.Equal(t, "alice@example.com", userDetails.Email)
	assert.Equal(t, "+15550100123", userDetails.Phone)
	assert.Equal(t, "Staff Engineer", userDetails.Position)
	assert.Equal(t, "https://example.com/alice.png", userDetails.Photo)

	botDetails := s.UserDetails(t.Context(), "U_BOT")
	assert.Empty(t, botDetails.Email)
	assert.Empty(t, botDetails.Phone)
	assert.Empty(t, botDetails.Position)
	assert.Equal(t, "https://example.com/bot.png", botDetails.Photo)
}

func TestLogSlackUnmarshallingError(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	entry := newLogger()
	entry.Logger.SetOutput(&buf)
	entry.Logger.SetLevel(logrus.DebugLevel)

	raw := json.RawMessage(`{"type":"clear_megaphone_notification","id":"M123"}`)
	unmappedErr := slack.NewUnmappedError("RTM Error", "clear_megaphone_notification", raw)

	logSlackUnmarshallingError(entry, &slack.UnmarshallingErrorEvent{ErrorObj: unmappedErr})
	assert.Contains(t, buf.String(), `slack RTM unmarshalling error: RTM Error: Received unmapped event "clear_megaphone_notification": {"type":"clear_megaphone_notification","id":"M123"}`)

	buf.Reset()

	// Wrapped *slack.UnmappedError still logs the raw payload.
	wrappedPtrErr := errors.Join(errors.New("rtm decode"), unmappedErr)
	logSlackUnmarshallingError(entry, &slack.UnmarshallingErrorEvent{ErrorObj: wrappedPtrErr})
	assert.Contains(t, buf.String(), `RTM Error: Received unmapped event "clear_megaphone_notification": {"type":"clear_megaphone_notification","id":"M123"}`)

	buf.Reset()

	// Value slack.UnmappedError (direct and wrapped) also logs the raw payload.
	valErr := *unmappedErr
	logSlackUnmarshallingError(entry, &slack.UnmarshallingErrorEvent{ErrorObj: valErr})
	assert.Contains(t, buf.String(), `slack RTM unmarshalling error: RTM Error: Received unmapped event "clear_megaphone_notification": {"type":"clear_megaphone_notification","id":"M123"}`)

	buf.Reset()

	wrappedValErr := fmt.Errorf("rtm decode: %w", valErr)
	logSlackUnmarshallingError(entry, &slack.UnmarshallingErrorEvent{ErrorObj: wrappedValErr})
	assert.Contains(t, buf.String(), `rtm decode: RTM Error: Received unmapped event "clear_megaphone_notification": {"type":"clear_megaphone_notification","id":"M123"}`)

	buf.Reset()

	// Oversized raw payloads are truncated on a valid UTF-8 boundary.
	oversized := json.RawMessage(strings.Repeat("a", slackMaxUnmappedRawLogBytes-2) + "📣tail")
	oversizedErr := slack.NewUnmappedError("RTM Error", "megaphone_notification", oversized)
	logSlackUnmarshallingError(entry, &slack.UnmarshallingErrorEvent{ErrorObj: oversizedErr})

	gotOversized := buf.String()
	assert.True(t, utf8.ValidString(gotOversized))
	assert.Contains(t, gotOversized, "... (truncated 8 bytes)")
	assert.NotContains(t, gotOversized, "📣")

	buf.Reset()

	emptyRawErr := slack.NewUnmappedError("RTM Error", "user_interaction_changed", nil)
	logSlackUnmarshallingError(entry, &slack.UnmarshallingErrorEvent{ErrorObj: emptyRawErr})
	assert.Contains(t, buf.String(), `slack RTM unmarshalling error: RTM Error: Received unmapped event "user_interaction_changed"`)
	assert.NotContains(t, buf.String(), `"user_interaction_changed": `)

	buf.Reset()

	logSlackUnmarshallingError(entry, &slack.UnmarshallingErrorEvent{ErrorObj: errors.New("bad json")})
	assert.Contains(t, buf.String(), "slack RTM unmarshalling error: bad json")

	buf.Reset()

	logSlackUnmarshallingError(entry, &slack.UnmarshallingErrorEvent{ErrorObj: nil})
	assert.Contains(t, buf.String(), "slack RTM unmarshalling error: <nil>")

	buf.Reset()

	logSlackUnmarshallingError(entry, nil)
	logSlackUnmarshallingError(nil, &slack.UnmarshallingErrorEvent{ErrorObj: unmappedErr})
	assert.Empty(t, buf.String())

	entry.Logger.SetLevel(logrus.InfoLevel)
	logSlackUnmarshallingError(entry, &slack.UnmarshallingErrorEvent{ErrorObj: unmappedErr})
	assert.Empty(t, buf.String())
}

func TestSlackLogExcludeUsers(t *testing.T) {
	cfg := loadTestSlackConfig(t, "[slack]\nLogExcludeUsers = [\"is-flux-bot\", \"U_NOISY_ID\"]\n")

	s := &Slack{
		cfg: cfg,
		nickByUser: map[string]string{
			"U_FLUX": "is-flux-bot",
			"U_GOOD": "alice",
		},
	}

	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{Msg: slack.Msg{User: "U_FLUX", Text: "noise"}},
	}))
	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{Msg: slack.Msg{Username: "IS-FLUX-BOT", Text: "bot noise"}},
	}))
	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{SubMessage: &slack.Msg{User: "U_NOISY_ID"}},
	}))
	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.ReactionAddedEvent{User: "U_FLUX"},
	}))
	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.StarAddedEvent{User: "U_NOISY_ID"},
	}))
	assert.False(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{Msg: slack.Msg{User: "U_GOOD", Text: "hello"}},
	}))

	prevLogger := logger

	var logBuf bytes.Buffer

	testLog := newLogger()
	testLog.Logger.SetOutput(&logBuf)
	testLog.Logger.SetLevel(logrus.DebugLevel)
	logger = testLog

	t.Cleanup(func() {
		logger = prevLogger
	})

	// Excluded user's item event logs nothing; non-excluded user logs normally.
	s.handleSlackItemEvent(t.Context(), &slack.PinAddedEvent{User: "U_FLUX"})
	assert.Empty(t, logBuf.String())

	s.handleSlackItemEvent(t.Context(), &slack.PinAddedEvent{User: "U_GOOD"})
	assert.Contains(t, logBuf.String(), "PinAdded msg")
}

func TestSlackLogExcludeChannels(t *testing.T) {
	cfg := loadTestSlackConfig(t, "[slack]\nLogExcludeChannels = [\"#is-flux-notifications\", \"C_BY_ID\"]\n")

	sc := slackclient.New(slackclient.Credentials{})
	sc.UpdateChannel("C_FLUX", "is-flux-notifications")
	sc.UpdateChannel("C_OPS", "ops")

	s := &Slack{
		cfg:        cfg,
		sc:         sc,
		nickByUser: make(map[string]string),
	}

	// Normal messages and reactions in excluded channels are suppressed.
	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{Msg: slack.Msg{Channel: "C_FLUX", User: "U1", Text: "noise"}},
	}))
	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{Msg: slack.Msg{Channel: "C_BY_ID", User: "U1", Text: "noise"}},
	}))
	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.ReactionAddedEvent{User: "U1", Item: slack.ReactionItem{Channel: "C_FLUX"}},
	}))

	// Joins, parts, topics, purposes, and system/slackbot messages stay logged.
	assert.False(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MemberJoinedChannelEvent{Channel: "C_FLUX", User: "U1"},
	}))
	assert.False(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{Msg: slack.Msg{Channel: "C_FLUX", SubType: eventChannelTopic, Text: "new topic"}},
	}))
	assert.False(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{Msg: slack.Msg{Channel: "C_FLUX", SubType: eventChannelPurpose, Text: "new purpose"}},
	}))
	assert.False(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{Msg: slack.Msg{Channel: "C_FLUX", SubType: "channel_join"}},
	}))

	// Non-excluded channel stays logged.
	assert.False(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{Msg: slack.Msg{Channel: "C_OPS", User: "U1", Text: "hello"}},
	}))
}

func TestSlackLogExcludeEdgeCasesAndCache(t *testing.T) {
	cfg := loadTestSlackConfig(t, `
[slack]
LogExcludeUsers = ["deploy.bot", "B_PROF", "U_BATCH1", "U_BATCH2", "cached.slack.user"]
LogExcludeChannels = ["~#flux-tilde", "#ops-renamed"]
`)

	sc := slackclient.New(slackclient.Credentials{})
	sc.UpdateChannel("C_TILDE", "flux-tilde")
	sc.UpdateChannel("C_REN", "ops-old")
	sc.UpdateChannel("D_DM1", "flux-tilde")
	sc.UpdateUser(slack.User{
		ID:       "U_SLACKCLIENT",
		Name:     "cached slack user",
		RealName: "Cached Real Name",
		Profile:  slack.UserProfile{DisplayName: "CachedDisplay"},
	})

	s := &Slack{
		cfg:        cfg,
		sc:         sc,
		nickByUser: map[string]string{"U_SLACKCLIENT": "CachedDisplay"},
	}

	// message_deleted checks PreviousMessage author; BotProfile checks ID and sanitized Name.
	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{
			Msg:             slack.Msg{SubType: subTypeMessageDeleted, Channel: "C_OTHER"},
			PreviousMessage: &slack.Msg{Username: "Deploy Bot"},
		},
	}))
	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{
			Msg: slack.Msg{
				Channel:    "C_OTHER",
				BotProfile: &slack.BotProfile{ID: "B_PROF", Name: "Other Name"},
			},
		},
	}))
	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{
			Msg: slack.Msg{
				Channel:    "C_OTHER",
				BotProfile: &slack.BotProfile{ID: "B_OTHER", Name: "Deploy Bot"},
			},
		},
	}))

	// Cached nickByUser that differs from Slack Name (e.g. DisplayName) still matches Slack Name via GetCachedUser.
	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{Msg: slack.Msg{Channel: "C_OTHER", User: "U_SLACKCLIENT", Text: "hi"}},
	}))

	// User-only lifecycle events suppress excluded users while leaving non-excluded users logged.
	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MemberJoinedChannelEvent{User: "U_SLACKCLIENT", Channel: "C_OTHER"},
	}))
	assert.False(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MemberJoinedChannelEvent{User: "U_NORMAL", Channel: "C_TILDE"},
	}))
	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MemberLeftChannelEvent{User: "U_SLACKCLIENT", Channel: "C_OTHER"},
	}))

	// PresenceChangeEvent suppresses batch when every user is excluded, not when mixed.
	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.PresenceChangeEvent{Users: []string{"U_BATCH1", "U_BATCH2"}},
	}))
	assert.False(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.PresenceChangeEvent{Users: []string{"U_BATCH1", "U_NORMAL"}},
	}))

	// ~/#~ channel prefix normalization works, while D* DMs are never excluded by channel name.
	assert.True(t, s.isLogExcludedChannel("C_TILDE"))
	assert.False(t, s.isLogExcludedChannel("D_DM1"))

	// PinAddedEvent falls back to top-level ev.Channel when Item.Channel is empty;
	// UserTypingEvent in an excluded channel is suppressed.
	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.PinAddedEvent{User: "U_NORMAL", Channel: "C_TILDE"},
	}))
	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.UserTypingEvent{User: "U_NORMAL", Channel: "C_TILDE"},
	}))

	// Slackbot (B01 bot_message with empty username) and channel_posting_permissions stay logged.
	assert.False(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{Msg: slack.Msg{Channel: "C_TILDE", SubType: subTypeBotMessage, BotID: "B01"}},
	}))
	assert.False(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{Msg: slack.Msg{Channel: "C_TILDE", SubType: "channel_posting_permissions"}},
	}))

	// Channel rename is reflected immediately without any secondary cache invalidation.
	assert.False(t, s.isLogExcludedChannel("C_REN"))
	sc.UpdateChannel("C_REN", "ops-renamed")
	assert.True(t, s.isLogExcludedChannel("C_REN"))

	// handleSlackActionPost and handleSlackItemEvent suppress debug logs for excluded channels.
	prevLogger := logger

	var logBuf bytes.Buffer

	testLog := newLogger()
	testLog.Logger.SetOutput(&logBuf)
	testLog.Logger.SetLevel(logrus.DebugLevel)
	logger = testLog

	t.Cleanup(func() {
		logger = prevLogger
	})

	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{Channel: "C_TILDE", User: "U_NORMAL", Text: "noisy alert", SubType: "channel_join"},
	})
	assert.Contains(t, logBuf.String(), "handleSlackActionPost")

	logBuf.Reset()
	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{Channel: "C_TILDE", User: "U_NORMAL", Text: "noisy alert", SubType: "unknown_noop_ignored"},
	})
	// Unknown non-empty subtype still enters handleSlackActionPost, and excluded channel suppresses its initial debug line.
	assert.NotContains(t, logBuf.String(), "handleSlackActionPost")

	// PinAddedEvent / PinRemovedEvent debug logs honor top-level ev.Channel and Item.Message.Channel fallbacks.
	logBuf.Reset()
	assert.True(t, s.handleSlackItemEvent(t.Context(), &slack.PinAddedEvent{User: "U_NORMAL", Channel: "C_TILDE"}))
	assert.True(t, s.handleSlackItemEvent(t.Context(), &slack.PinRemovedEvent{User: "U_NORMAL", Channel: "C_TILDE"}))
	pinMsgFallback := &slack.PinAddedEvent{
		User: "U_NORMAL",
		Item: slack.Item{Message: &slack.Message{Msg: slack.Msg{Channel: "C_TILDE"}}},
	}
	assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{Data: pinMsgFallback}))
	assert.True(t, s.handleSlackItemEvent(t.Context(), pinMsgFallback))
	assert.Empty(t, logBuf.String())

	// Deleted Slackbot message in an excluded channel stays logged, matching non-deleted Slackbot posts.
	assert.False(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{
			Msg:             slack.Msg{SubType: subTypeMessageDeleted, Channel: "C_TILDE"},
			PreviousMessage: &slack.Msg{User: slackbotUserID},
		},
	}))
	assert.False(t, s.isLogExcludedRTMEvent(slack.RTMEvent{
		Data: &slack.MessageEvent{
			Msg:             slack.Msg{SubType: subTypeMessageDeleted, Channel: "C_TILDE"},
			PreviousMessage: &slack.Msg{SubType: subTypeBotMessage, BotID: "B01"},
		},
	}))

	// Lowercase DM channel IDs are never excluded by LogExcludeChannels.
	assert.False(t, s.isLogExcludedChannel("d_dm1"))

	// Typed-nil RTM event pointers must not panic.
	for _, ev := range []any{
		(*slack.MessageEvent)(nil),
		(*slack.PresenceChangeEvent)(nil),
		(*slack.UserChangeEvent)(nil),
		(*slack.UserProfileChangedEvent)(nil),
		(*slack.UserStatusChangedEvent)(nil),
		(*slack.TeamJoinEvent)(nil),
		(*slack.MemberJoinedChannelEvent)(nil),
		(*slack.MemberLeftChannelEvent)(nil),
		(*slack.ManualPresenceChangeEvent)(nil),
		(*slack.ReactionAddedEvent)(nil),
		(*slack.ReactionRemovedEvent)(nil),
		(*slack.StarAddedEvent)(nil),
		(*slack.StarRemovedEvent)(nil),
		(*slack.PinAddedEvent)(nil),
		(*slack.PinRemovedEvent)(nil),
		(*slack.UserTypingEvent)(nil),
	} {
		assert.False(t, s.isLogExcludedRTMEvent(slack.RTMEvent{Data: ev}))
	}

	// Empty and asymmetric config fast paths return expected results without panicking.
	emptyCfg := loadTestSlackConfig(t, "[slack]\n")
	emptySlack := &Slack{cfg: emptyCfg}
	assert.False(t, emptySlack.isLogExcludedMessageEvent(&slack.MessageEvent{
		Msg: slack.Msg{Channel: "C_TILDE", User: "U_SLACKCLIENT", Username: "Deploy Bot"},
	}))
	assert.False(t, emptySlack.isLogExcludedSlackUser(slack.User{ID: "U_SLACKCLIENT", Name: "Deploy Bot"}))

	usersOnlySlack := &Slack{cfg: loadTestSlackConfig(t, "[slack]\nLogExcludeUsers = [\"deploy.bot\"]\n"), sc: sc}
	assert.True(t, usersOnlySlack.isLogExcludedMessageEvent(&slack.MessageEvent{
		Msg: slack.Msg{Channel: "C_TILDE", Username: "Deploy Bot"},
	}))
	assert.False(t, usersOnlySlack.isLogExcludedMessageEvent(&slack.MessageEvent{
		Msg: slack.Msg{Channel: "C_TILDE", User: "U_NORMAL"},
	}))

	chansOnlySlack := &Slack{cfg: loadTestSlackConfig(t, "[slack]\nLogExcludeChannels = [\"#flux-tilde\"]\n"), sc: sc}
	assert.True(t, chansOnlySlack.isLogExcludedMessageEvent(&slack.MessageEvent{
		Msg: slack.Msg{Channel: "C_TILDE", User: "U_NORMAL"},
	}))
	assert.False(t, chansOnlySlack.isLogExcludedMessageEvent(&slack.MessageEvent{
		Msg: slack.Msg{Channel: "C_OTHER", Username: "Deploy Bot"},
	}))
}

func TestSlackUnmappedRTMLogRedactionAndExclusions(t *testing.T) {
	var buf bytes.Buffer

	entry := logrus.NewEntry(logrus.New())
	entry.Logger.SetFormatter(&logrus.TextFormatter{DisableQuote: true})
	entry.Logger.SetOutput(&buf)
	entry.Logger.SetLevel(logrus.DebugLevel)

	// Redact xox[a-z]- tokens (including URL-encoded and raw base64 xoxd- cookies) inside raw JSON and error strings.
	rawWithTokens := json.RawMessage(`{"type":"custom_auth","token":"xoxp-1234-5678-secret","bot":"xoxb-aaa-bbb","cookie":"xoxd-ccc%2Bddd%2Feee%3D","raw":"xoxd-aaa+bbb/ccc=","user":"U_OK","channel":"C_OK"}`)
	tokErr := slack.NewUnmappedError("RTM Error xoxc-inline-secret", "custom_auth", rawWithTokens)

	logSlackUnmarshallingError(entry, &slack.UnmarshallingErrorEvent{ErrorObj: tokErr})

	out := buf.String()
	assert.NotContains(t, out, "xoxp-")
	assert.NotContains(t, out, "xoxb-")
	assert.NotContains(t, out, "xoxd-")
	assert.NotContains(t, out, "xoxc-")
	assert.NotContains(t, out, "%2Bddd")
	assert.NotContains(t, out, "%2Feee")
	assert.NotContains(t, out, "bbb/ccc=")
	assert.Contains(t, out, `"cookie":"[REDACTED]"`)
	assert.Contains(t, out, `"raw":"[REDACTED]"`)

	// Redact tokens spanning the 4096-byte truncation boundary before truncating.
	buf.Reset()

	pad := strings.Repeat("a", slackMaxUnmappedRawLogBytes-30)
	oversizedWithToken := json.RawMessage(`{"pad":"` + pad + `","d":"xoxd-boundary%2Bsecret%3D","tail":"` + strings.Repeat("z", 64) + `"}`)
	logSlackUnmarshallingError(entry, &slack.UnmarshallingErrorEvent{
		ErrorObj: slack.NewUnmappedError("RTM Error", "oversized_auth", oversizedWithToken),
	})
	assert.NotContains(t, buf.String(), "xoxd-")
	assert.NotContains(t, buf.String(), "boundary")
	assert.Contains(t, buf.String(), "[REDACTED]")
	assert.Contains(t, buf.String(), "(truncated ")

	// Honor LogExcludeUsers and LogExcludeChannels on top-level user/user_id and channel/channel_id keys.
	cfg := loadTestSlackConfig(t, "[slack]\nLogExcludeUsers = [\"is-flux-bot\"]\nLogExcludeChannels = [\"#noisy\"]\n")
	sc := slackclient.New(slackclient.Credentials{})
	sc.UpdateChannel("C_NOISY", "noisy")
	sc.UpdateChannel("C_OK", "general")

	s := &Slack{
		cfg: cfg,
		sc:  sc,
		nickByUser: map[string]string{
			"U_FLUX": "is-flux-bot",
			"U_OK":   "alice",
		},
	}

	excludedCases := []json.RawMessage{
		json.RawMessage(`{"type":"foo","user":"U_FLUX","channel":"C_OK"}`),
		json.RawMessage(`{"type":"foo","user_id":"U_FLUX","channel":"C_OK"}`),
		json.RawMessage(`{"type":"foo","user":{"id":"U_FLUX"},"channel":"C_OK"}`),
		json.RawMessage(`{"type":"foo","user":"U_OK","channel":"C_NOISY"}`),
		json.RawMessage(`{"type":"foo","user":"U_OK","channel_id":"C_NOISY"}`),
		json.RawMessage(`{"type":"foo","user":"U_OK","channel":{"id":"C_NOISY"}}`),
	}

	for _, raw := range excludedCases {
		buf.Reset()

		ev := &slack.UnmarshallingErrorEvent{ErrorObj: slack.NewUnmappedError("RTM Error", "foo", raw)}
		s.logSlackUnmarshallingError(entry, ev)
		assert.Empty(t, buf.String())
		assert.True(t, s.isLogExcludedRTMEvent(slack.RTMEvent{Data: ev}))
	}

	buf.Reset()

	allowedEv := &slack.UnmarshallingErrorEvent{
		ErrorObj: slack.NewUnmappedError("RTM Error", "foo", json.RawMessage(`{"type":"foo","user":"U_OK","channel":"C_OK"}`)),
	}
	s.logSlackUnmarshallingError(entry, allowedEv)
	assert.Contains(t, buf.String(), `"type":"foo"`)
	assert.False(t, s.isLogExcludedRTMEvent(slack.RTMEvent{Data: allowedEv}))

	// Debug-disabled loggers return early without emitting output.
	buf.Reset()
	entry.Logger.SetLevel(logrus.InfoLevel)
	s.logSlackUnmarshallingError(entry, allowedEv)
	assert.Empty(t, buf.String())
}

func TestSlackPinChannelFallbackAndMembershipCaching(t *testing.T) {
	var (
		convInfoCalls []string
		callsMu       sync.Mutex
	)

	startMockSlackServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		_ = r.ParseForm()

		switch r.URL.Path {
		case "/conversations.info":
			chID := r.FormValue("channel")

			callsMu.Lock()

			convInfoCalls = append(convInfoCalls, chID)

			callsMu.Unlock()

			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"channel": map[string]any{
					"id":         chID,
					"name":       "chan",
					"is_channel": true,
					"is_member":  true,
				},
			})
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})

	sc := slackclient.New(slackclient.Credentials{Token: "mock-token"}) //nolint:gosec // mock token in test
	sc.LazyPublicChannels = true

	err := sc.Login()
	if err != nil {
		t.Fatalf("slackclient Login failed: %v", err)
	}

	t.Cleanup(func() {
		_ = sc.Logout()
	})

	sc.UpdateUser(slack.User{ID: "U_ALICE", Name: "alice"})
	sc.UpdateUser(slack.User{ID: "U_ME", Name: "me"})

	evCh := make(chan *bridge.Event, 8)

	s, err := newTestSlackBridge(loadTestSlackConfig(t, "[slack]\nDisableShowOwnModified = true\n"), sc, evCh)
	if err != nil {
		t.Fatalf("newTestSlackBridge: %v", err)
	}

	s.msgLastSentCache, err = lru.New[string, slackLastSentEntry](16)
	if err != nil {
		t.Fatal(err)
	}

	// PinAddedEvent and PinRemovedEvent with empty ev.Item.Channel fall back to ev.Channel and populate membership cache.
	s.handleSlackItemEvent(t.Context(), &slack.PinAddedEvent{
		User:    "U_ALICE",
		Channel: "C_PIN_FALLBACK",
		Item: slack.Item{
			Message: &slack.Message{
				Msg: slack.Msg{Text: "pinned text", Timestamp: "1700000000.000100"},
			},
		},
	})

	evPin := <-evCh
	pinMsg, ok := evPin.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "C_PIN_FALLBACK", pinMsg.ChannelID)

	s.handleSlackItemEvent(t.Context(), &slack.PinRemovedEvent{
		User:    "U_ALICE",
		Channel: "C_PIN_REM_FALLBACK",
		Item: slack.Item{
			Message: &slack.Message{
				Msg: slack.Msg{Text: "unpinned text", Timestamp: "1700000000.000150"},
			},
		},
	})

	evPinRem := <-evCh
	pinRemMsg, ok := evPinRem.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "C_PIN_REM_FALLBACK", pinRemMsg.ChannelID)

	// PinAddedEvent recovers channel from Item.Message.Channel, timestamp from Item.Timestamp,
	// and thread reply context from msgThreadRootCache/msgParentCache when ThreadTimestamp is omitted.
	rootTS := "1700000000.000160"
	replyTS := "1700000000.000170"
	alice := &bridge.UserInfo{Nick: "alice", User: "U_ALICE"}
	s.cachePost("C_PIN_FALLBACK", rootTS, rootTS, alice, "pin root")
	s.cachePost("C_PIN_FALLBACK", replyTS, rootTS, alice, "pin reply")

	s.handleSlackItemEvent(t.Context(), &slack.PinAddedEvent{
		User: "U_ALICE",
		Item: slack.Item{
			Timestamp: replyTS,
			Message: &slack.Message{
				Msg: slack.Msg{Channel: "C_PIN_FALLBACK", Text: "pin reply"},
			},
		},
	})

	evPinCached := <-evCh
	pinCachedMsg, ok := evPinCached.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "C_PIN_FALLBACK", pinCachedMsg.ChannelID)
	assert.Equal(t, encodeSlackID("C_PIN_FALLBACK", replyTS), pinCachedMsg.MessageID)
	assert.Equal(t, encodeSlackID("C_PIN_FALLBACK", rootTS), pinCachedMsg.ParentID)
	assert.Equal(t, "pin reply (re @alice: pin root) \x1d(pinned)\x1d", pinCachedMsg.Text)

	// DM PinAddedEvent routes as direct_message with resolved peer receiver.
	sc.SetDMChannelOpen("D12345678", "U_ALICE")
	assert.True(t, s.handleSlackItemEvent(t.Context(), &slack.PinAddedEvent{
		User: "U_ME",
		Item: slack.Item{
			Channel: "D12345678",
			Message: &slack.Message{
				Msg: slack.Msg{Text: "dm pinned", Timestamp: "1700000000.000180"},
			},
		},
	}))

	evPinDM := <-evCh
	assert.Equal(t, "direct_message", evPinDM.Type)

	pinDM, ok := evPinDM.Data.(*bridge.DirectMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "D12345678", pinDM.ChannelID)
	assert.Equal(t, "post_edited", pinDM.Event)
	assert.Equal(t, "U_ME", pinDM.Sender.User)
	assert.Equal(t, "U_ALICE", pinDM.Receiver.User)
	assert.Equal(t, "dm pinned \x1d(pinned)\x1d", pinDM.Text)

	// PinAddedEvent with no channel on any field and nil client are ignored safely.
	assert.True(t, s.handleSlackItemEvent(t.Context(), &slack.PinAddedEvent{
		User: "U_ALICE",
		Item: slack.Item{
			Message: &slack.Message{
				Msg: slack.Msg{Text: "orphan pin", Timestamp: "1700000000.000190"},
			},
		},
	}))
	(&Slack{}).handleItemPin(t.Context(), "U_ALICE", "C_PIN_FALLBACK", &slack.Message{Msg: slack.Msg{Text: "nil client"}}, "", subTypePinAdded)

	// Legacy StarAddedEvent / StarRemovedEvent are ignored and emit no messages.
	assert.False(t, s.handleSlackItemEvent(t.Context(), &slack.StarAddedEvent{
		User: "U_ALICE",
		Item: slack.StarredItem{
			Channel: "C_STAR_IGNORED",
			Message: &slack.Message{
				Msg: slack.Msg{Text: "starred text", Timestamp: "1700000000.000200"},
			},
		},
	}))
	assert.False(t, s.handleSlackItemEvent(t.Context(), &slack.StarRemovedEvent{
		User: "U_ALICE",
		Item: slack.StarredItem{
			Channel: "C_STAR_IGNORED",
			Message: &slack.Message{
				Msg: slack.Msg{Text: "unstarred text", Timestamp: "1700000000.000200"},
			},
		},
	}))
	assert.True(t, s.handleSlackItemEvent(t.Context(), (*slack.PinAddedEvent)(nil)))
	assert.True(t, s.handleSlackItemEvent(t.Context(), (*slack.PinRemovedEvent)(nil)))
	assert.Empty(t, evCh)

	// Deleted message caches channel membership when missing, unless suppressed by DisableShowOwnModified.
	s.handleSlackMessageDeleted(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{
			Channel:          "C_DEL_UNCACHED",
			SubType:          subTypeMessageDeleted,
			DeletedTimestamp: "1700000000.000300",
		},
		PreviousMessage: &slack.Msg{
			User: "U_ALICE",
			Text: "gone",
		},
	})
	<-evCh

	s.handleSlackMessageDeleted(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{
			Channel:          "C_DEL_OWN_SUPPRESSED",
			SubType:          subTypeMessageDeleted,
			DeletedTimestamp: "1700000000.000400",
		},
		PreviousMessage: &slack.Msg{
			User: "U_ME",
			Text: "own gone",
		},
	})
	assert.Empty(t, evCh)

	callsMu.Lock()
	gotCalls := slices.Clone(convInfoCalls)
	callsMu.Unlock()

	assert.Contains(t, gotCalls, "C_PIN_FALLBACK")
	assert.Contains(t, gotCalls, "C_PIN_REM_FALLBACK")
	assert.NotContains(t, gotCalls, "C_STAR_IGNORED")
	assert.Contains(t, gotCalls, "C_DEL_UNCACHED")
	assert.NotContains(t, gotCalls, "C_DEL_OWN_SUPPRESSED")
}

func TestSlackPart1CacheOnlyTypingSendTypingDMAndSinglePageReplies(t *testing.T) {
	var (
		rpcHits      atomic.Int32
		repliesHits  atomic.Int32
		repliesLimit atomic.Value
	)

	startMockSlackServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/conversations.replies" {
			repliesHits.Add(1)

			_ = r.ParseForm()
			repliesLimit.Store(r.FormValue("limit"))

			_, _ = w.Write([]byte(`{"ok":true,"has_more":true,"response_metadata":{"next_cursor":"next"},"messages":[{"type":"message","user":"U_ALICE","text":"parent body","ts":"1700000001.000100","thread_ts":"1700000000.000100"}]}`))

			return
		}

		rpcHits.Add(1)
		http.Error(w, "unexpected RPC: "+r.URL.Path, http.StatusInternalServerError)
	})

	sc := slackclient.New(slackclient.Credentials{Token: "mock-token"}) //nolint:gosec // mock token in test
	sc.LazyPublicChannels = true

	err := sc.Login()
	if err != nil {
		t.Fatalf("slackclient Login failed: %v", err)
	}

	t.Cleanup(func() {
		_ = sc.Logout()
	})

	sc.UpdateUser(slack.User{ID: "U_ME", Name: "me"})
	sc.UpdateUser(slack.User{ID: "U_ALICE", Name: "alice"})

	evCh := make(chan *bridge.Event, 4)

	s, err := newTestSlackBridge(loadTestSlackConfig(t, "EnableTyping = true\n"), sc, evCh)
	if err != nil {
		t.Fatalf("newTestSlackBridge: %v", err)
	}

	s.connected.Store(true)

	// Uncached typing user is dropped with zero RPCs; cached DM typing emits with zero RPCs.
	s.handleSlackTyping(t.Context(), &slack.UserTypingEvent{User: "U_UNCACHED", Channel: "C12345678"})
	assert.Empty(t, evCh)

	s.handleSlackTyping(t.Context(), &slack.UserTypingEvent{User: "U_ALICE", Channel: "D12345678"})

	ev := <-evCh
	typEv, ok := ev.Data.(*bridge.TypingEvent)
	assert.True(t, ok)
	assert.Equal(t, "D", typEv.ChannelType)
	assert.Equal(t, "alice", typEv.Sender.Nick)
	assert.Equal(t, "me", typEv.Receiver.Nick)

	// Uncached DM peer lookup and SendTyping targets must never trigger REST RPCs.
	_, ok = s.GetDMOtherUserID("D_UNCACHED1", "U_ME")
	assert.False(t, ok)

	_, _, ok = s.GetDMUserIDs("D_UNCACHED1")
	assert.False(t, ok)

	s.SendTyping(t.Context(), "#uncached-chan")
	s.SendTyping(t.Context(), "uncached-user")
	s.SendTyping(t.Context(), "alice") // cached user without cached DM channel must not call conversations.open

	assert.Zero(t, rpcHits.Load())

	// getCachedPost, resolveThreadRoot, and GetPost use single-page GetConversationReply (limit=1).
	cp, found := s.getCachedPost(t.Context(), "C12345678", "1700000001.000100")
	assert.True(t, found)
	assert.Equal(t, "parent body", cp.message)
	assert.Equal(t, "1700000000.000100", cp.rootTS)
	assert.Equal(t, int32(1), repliesHits.Load())
	assert.Equal(t, "1", repliesLimit.Load())

	s.msgThreadRootCache.Purge()
	rootTS := s.resolveThreadRoot(t.Context(), "C12345678", "1700000001.000100")
	assert.Equal(t, "1700000000.000100", rootTS)
	assert.Equal(t, int32(2), repliesHits.Load())
	assert.Equal(t, "1", repliesLimit.Load())

	s.msgParentCache.Purge()
	s.msgThreadRootCache.Purge()

	quoted, err := s.GetPost(t.Context(), "C12345678", encodeSlackID("C12345678", "1700000001.000100"))
	if err != nil {
		t.Fatalf("GetPost failed: %v", err)
	}

	assert.NotNil(t, quoted)
	assert.Equal(t, "parent body", quoted.Text)
	assert.Equal(t, int32(3), repliesHits.Load())
	assert.Equal(t, "1", repliesLimit.Load())

	// resolveThreadRoot with nil sc safely returns ts.
	nilBridge := &Slack{}
	assert.Equal(t, "1700000001.000100", nilBridge.resolveThreadRoot(t.Context(), "C12345678", "1700000001.000100"))

	// Cached SendTyping target resolution works for #channel, @@postID, and cached DM user with zero RPCs.
	sc.UpdateChannel("C12345678", "general")
	sc.SetDMChannelOpen("DDM_ALICE1", "U_ALICE")
	assert.Equal(t, "C12345678", s.resolveCachedTypingChannelID("#general"))
	assert.Equal(t, "C12345678", s.resolveCachedTypingChannelID("@@"+encodeSlackID("C12345678", "1700000001.000100")))
	assert.Equal(t, "DDM_ALICE1", s.resolveCachedTypingChannelID("alice"))
	assert.Zero(t, rpcHits.Load())
}

func TestSlackPart1ModifyPostDeleteEditAndLastSentHygiene(t *testing.T) {
	startMockSlackServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/chat.delete":
			_, _ = w.Write([]byte(`{"ok":true,"channel":"C12345678","ts":"1700000000.000100"}`))
		case "/chat.update":
			_, _ = w.Write([]byte(`{"ok":true,"channel":"C12345678","ts":"1700000000.000200"}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})

	sc := slackclient.New(slackclient.Credentials{Token: "mock-token"}) //nolint:gosec // mock token in test
	sc.LazyPublicChannels = true

	err := sc.Login()
	if err != nil {
		t.Fatalf("slackclient Login failed: %v", err)
	}

	t.Cleanup(func() {
		_ = sc.Logout()
	})

	sc.UpdateUser(slack.User{ID: "U_ME", Name: "me"})
	sc.UpdateUser(slack.User{ID: "U_ALICE", Name: "alice"})
	sc.UpdateChannel("C12345678", "general")

	evCh := make(chan *bridge.Event, 8)

	s, err := newTestSlackBridge(loadTestSlackConfig(t, "[slack]\nDisableShowOwnModified = true\n"), sc, evCh)
	if err != nil {
		t.Fatalf("newTestSlackBridge: %v", err)
	}

	s.msgLastSentCache, err = lru.New[string, slackLastSentEntry](16)
	if err != nil {
		t.Fatal(err)
	}

	me := &bridge.UserInfo{Nick: "me", User: "U_ME", Me: true}
	delTS := "1700000000.000100"
	delID := encodeSlackID("C12345678", delTS)
	s.cachePost("C12345678", delTS, delTS, me, "secret msg")
	s.recordSent(t.Context(), "C12345678", delID, "", "", "secret msg")

	// ModifyPost delete evicts LASTSENT immediately but keeps msgParentCache until RTM message_deleted arrives.
	err = s.ModifyPost(t.Context(), delID, "")
	if err != nil {
		t.Fatalf("ModifyPost delete failed: %v", err)
	}

	assert.False(t, s.msgLastSentCache.Contains(delID))
	assert.True(t, s.msgParentCache.Contains(delID))

	// When RTM message_deleted arrives without PreviousMessage, cached sender attributes ghost.Me == true
	// so DisableShowOwnModified suppresses the echo and then evicts msgParentCache.
	s.handleSlackMessageDeleted(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{
			Channel:          "C12345678",
			SubType:          subTypeMessageDeleted,
			DeletedTimestamp: delTS,
		},
	})
	assert.Empty(t, evCh)
	assert.False(t, s.msgParentCache.Contains(delID))

	// ModifyPost edit updates existing LASTSENT entry.
	editTS := "1700000000.000200"
	editID := encodeSlackID("C12345678", editTS)
	s.cachePost("C12345678", editTS, editTS, me, "before edit")
	s.recordSent(t.Context(), "C12345678", editID, "", "", "before edit")

	err = s.ModifyPost(t.Context(), editID, "after edit")
	if err != nil {
		t.Fatalf("ModifyPost edit failed: %v", err)
	}

	gotEntry, ok := s.msgLastSentCache.Get(editID)
	assert.True(t, ok)
	assert.Contains(t, gotEntry.summary, "after edit")

	// RTM message_changed under DisableShowOwnModified also refreshes existing LASTSENT entry.
	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{
			Channel: "C12345678",
			SubType: subTypeMessageChanged,
		},
		SubMessage: &slack.Msg{
			User:      "U_ME",
			Timestamp: editTS,
			Text:      "edited from phone",
		},
	})
	assert.Empty(t, evCh)

	gotEntry, ok = s.msgLastSentCache.Get(editID)
	assert.True(t, ok)
	assert.Contains(t, gotEntry.summary, "edited from phone")

	// Foreign user editing a reply in a thread whose root is in LASTSENT must NOT overwrite LASTSENT.
	rootTS := "1700000000.000300"
	rootID := encodeSlackID("C12345678", rootTS)
	reply1TS := "1700000000.000301"
	reply1ID := encodeSlackID("C12345678", reply1TS)
	reply2TS := "1700000000.000302"
	reply2ID := encodeSlackID("C12345678", reply2TS)
	aliceReplyTS := "1700000000.000303"

	s.cachePost("C12345678", rootTS, rootTS, me, "thread root")
	s.cachePost("C12345678", reply1TS, rootTS, me, "my first reply")
	s.cachePost("C12345678", reply2TS, rootTS, me, "my second reply")
	s.recordSent(t.Context(), "C12345678", reply2ID, rootTS, rootID, "my second reply")

	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{
			Channel: "C12345678",
			SubType: subTypeMessageChanged,
		},
		SubMessage: &slack.Msg{
			User:            "U_ALICE",
			Timestamp:       aliceReplyTS,
			ThreadTimestamp: rootTS,
			Text:            "alice edited reply",
		},
	})
	<-evCh

	gotEntry, ok = s.msgLastSentCache.Get(rootID)
	assert.True(t, ok)
	assert.Equal(t, reply2ID, gotEntry.msgID)
	assert.Contains(t, gotEntry.summary, "my second reply")

	// Editing an own reply still updates LASTSENT even after msgParentCache eviction via msgThreadRootCache.
	s.msgParentCache.Remove(reply2ID)

	err = s.ModifyPost(t.Context(), reply2ID, "my second reply edited")
	if err != nil {
		t.Fatalf("ModifyPost reply edit failed: %v", err)
	}

	gotEntry, ok = s.msgLastSentCache.Get(rootID)
	assert.True(t, ok)
	assert.Contains(t, gotEntry.summary, "my second reply edited")

	// Deleting an older reply does NOT evict the newer reply's LASTSENT entry.
	err = s.ModifyPost(t.Context(), reply1ID, "")
	if err != nil {
		t.Fatalf("ModifyPost older reply delete failed: %v", err)
	}

	assert.True(t, s.msgLastSentCache.Contains(rootID))

	// Deleting the active last-sent reply evicts the parentID LASTSENT entry.
	err = s.ModifyPost(t.Context(), reply2ID, "")
	if err != nil {
		t.Fatalf("ModifyPost active reply delete failed: %v", err)
	}

	assert.False(t, s.msgLastSentCache.Contains(rootID))
}

func TestSlackPart1LifecycleConnectedInvalidAuthDedupLogoutPurgeAndSerializedOnConnect(t *testing.T) {
	var (
		wsErrCalls    atomic.Int32
		activeConnect atomic.Int32
		maxConcurrent atomic.Int32
		totalConnects atomic.Int32
		firstEntered  = make(chan struct{})
		releaseFirst  = make(chan struct{})
	)

	sc := slackclient.New(slackclient.Credentials{})
	evCh := make(chan *bridge.Event, 4)
	threadRootCache, _ := lru.New[string, string](16)
	parentCache, _ := lru.New[string, slackCachedPost](16)
	lastSentCache, _ := lru.New[string, slackLastSentEntry](16)
	typingCache, _ := lru.New[string, int64](16)

	wsCtx, wsCancel := context.WithCancel(t.Context())
	defer wsCancel()

	s := &Slack{
		sc:                 sc,
		cfg:                loadTestSlackConfig(t, "[slack]\n"),
		eventChan:          evCh,
		done:               make(chan struct{}),
		wsCtx:              wsCtx,
		wsCancel:           wsCancel,
		userByNick:         map[string]string{"alice": "U1"},
		nickByUser:         map[string]string{"U1": "alice"},
		msgThreadRootCache: threadRootCache,
		msgParentCache:     parentCache,
		msgLastSentCache:   lastSentCache,
		lastTypingSent:     typingCache,
		onWsError:          func(error) { wsErrCalls.Add(1) },
		onConnect: func() {
			cur := activeConnect.Add(1)

			for {
				prev := maxConcurrent.Load()
				if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
					break
				}
			}

			n := totalConnects.Add(1)
			if n == 1 {
				close(firstEntered)
				<-releaseFirst
			}

			activeConnect.Add(-1)
		},
	}

	// Connected requires non-nil sc and sc.Connected() as well as bridge flags.
	nilSC := &Slack{}
	nilSC.connected.Store(true)
	assert.False(t, nilSC.Connected())

	s.connected.Store(true)
	assert.False(t, s.Connected())

	// Overlapping triggerOnConnect calls are serialized and coalesced into one rerun.
	s.triggerOnConnect(wsCtx, false)
	<-firstEntered
	s.triggerOnConnect(wsCtx, false)
	s.triggerOnConnect(wsCtx, false)
	close(releaseFirst)

	assert.Eventually(t, func() bool {
		return totalConnects.Load() == 2 && activeConnect.Load() == 0
	}, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, int32(1), maxConcurrent.Load())

	// Duplicate handleSlackInvalidAuth calls only fire onWsError once.
	s.handleSlackInvalidAuth()
	s.handleSlackInvalidAuth()
	assert.Equal(t, int32(1), wsErrCalls.Load())
	assert.False(t, s.Connected())

	// Logout purges all session caches and blocks subsequent sendEvent.
	s.msgThreadRootCache.Add("k1", "v1")
	s.msgParentCache.Add("k1", slackCachedPost{message: "m"})
	s.msgLastSentCache.Add("k1", slackLastSentEntry{msgID: "k1", summary: "s"})
	s.lastTypingSent.Add("#general", 100)

	err := s.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	assert.True(t, s.loggedOut.Load())
	assert.Zero(t, s.msgThreadRootCache.Len())
	assert.Zero(t, s.msgParentCache.Len())
	assert.Zero(t, s.msgLastSentCache.Len())
	assert.Zero(t, s.lastTypingSent.Len())
	assert.Empty(t, s.userByNick)
	assert.Empty(t, s.nickByUser)

	// Drain LogoutEvent and verify post-logout sendEvent is dropped.
	<-evCh
	s.sendEvent(&bridge.Event{Type: "channel_message"})
	assert.Empty(t, evCh)
}

func TestSlackLogoutDoesNotDeadlockWhileOnConnectBlocksOnReadiness(t *testing.T) {
	entered := make(chan struct{})
	releaseOnConnect := make(chan struct{})
	onConnectDone := make(chan struct{})

	wsCtx, wsCancel := context.WithCancel(t.Context())
	defer wsCancel()

	s := &Slack{
		sc:       slackclient.New(slackclient.Credentials{}),
		cfg:      loadTestSlackConfig(t, "[slack]\n"),
		done:     make(chan struct{}),
		wsCtx:    wsCtx,
		wsCancel: wsCancel,
		onConnect: func() {
			defer close(onConnectDone)

			close(entered)
			<-releaseOnConnect
		},
	}

	s.triggerOnConnect(wsCtx, false)
	<-entered

	logoutDone := make(chan error, 1)

	go func() {
		logoutDone <- s.Logout(t.Context())
	}()

	select {
	case err := <-logoutDone:
		if err != nil {
			t.Fatalf("Logout failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(releaseOnConnect)
		t.Fatal("Logout deadlocked while onConnect was waiting for external login readiness")
	}

	close(releaseOnConnect)
	<-onConnectDone
}

func TestSlackReconnectRefreshWithholdsOnConnectUntilDeferredRetrySucceeds(t *testing.T) {
	origBackoff := slackReconnectRefreshBackoff
	origDeferred := slackReconnectDeferredRetry
	slackReconnectRefreshBackoff = time.Millisecond
	slackReconnectDeferredRetry = 5 * time.Millisecond

	t.Cleanup(func() {
		slackReconnectRefreshBackoff = origBackoff
		slackReconnectDeferredRetry = origDeferred
	})

	var (
		refreshHits  atomic.Int32
		onConnectHit atomic.Int32
	)

	startMockSlackServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/users.conversations" {
			n := refreshHits.Add(1)
			if n <= slackReconnectRefreshAttempts {
				_, _ = w.Write([]byte(`{"ok":false,"error":"internal_error"}`))

				return
			}

			_, _ = w.Write([]byte(`{"ok":true,"channels":[{"id":"C12345678","name":"general","is_member":true}]}`))

			return
		}

		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	sc := slackclient.New(slackclient.Credentials{Token: "mock-token"}) //nolint:gosec // mock token in test
	sc.LazyPublicChannels = true

	err := sc.Login()
	if err != nil {
		t.Fatalf("slackclient Login failed: %v", err)
	}

	t.Cleanup(func() {
		_ = sc.Logout()
	})

	wsCtx, wsCancel := context.WithCancel(t.Context())
	defer wsCancel()

	s := &Slack{
		sc:       sc,
		cfg:      loadTestSlackConfig(t, "[slack]\n"),
		done:     make(chan struct{}),
		wsCtx:    wsCtx,
		wsCancel: wsCancel,
		onConnect: func() {
			onConnectHit.Add(1)
		},
	}

	s.triggerOnConnect(wsCtx, true)

	assert.Eventually(t, func() bool {
		return onConnectHit.Load() == 1
	}, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, int32(slackReconnectRefreshAttempts+1), refreshHits.Load())

	err = s.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}
}

func TestSlackAbortStartupBlocksLateOnUsersLoaded(t *testing.T) {
	wsCtx, wsCancel := context.WithCancel(t.Context())

	evCh := make(chan *bridge.Event) // unbuffered: would block forever if done were left open
	s := &Slack{
		eventChan: evCh,
		done:      make(chan struct{}),
		wsCtx:     wsCtx,
		wsCancel:  wsCancel,
	}

	sc := slackclient.New(slackclient.Credentials{})
	s.abortStartup(sc, wsCancel)

	assert.True(t, s.loggedOut.Load())

	select {
	case <-s.done:
	default:
		t.Fatal("expected abortStartup to close s.done")
	}

	// Late onUsersLoaded callback must be a no-op without emitting or blocking.
	s.onUsersLoaded()
	assert.False(t, s.UsersReady())
}

func TestSlackPart2ReactionsParentUserMeMessageAndEventFidelity(t *testing.T) {
	startMockSlackServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	sc := slackclient.New(slackclient.Credentials{Token: "mock-token"}) //nolint:gosec // mock token in test
	sc.LazyPublicChannels = true

	err := sc.Login()
	if err != nil {
		t.Fatalf("slackclient Login failed: %v", err)
	}

	t.Cleanup(func() {
		_ = sc.Logout()
	})

	sc.UpdateUser(slack.User{ID: "U_ME", Name: "me"})
	sc.UpdateUser(slack.User{ID: "U_ALICE", Name: "alice"})
	sc.UpdateUser(slack.User{ID: "U_BOB", Name: "bob"})
	sc.UpdateChannel("C12345678", "general")
	sc.SetChannelJoined("C12345678", true)

	evCh := make(chan *bridge.Event, 16)

	s, err := newTestSlackBridge(loadTestSlackConfig(t, "[slack]\n"), sc, evCh)
	if err != nil {
		t.Fatalf("newTestSlackBridge: %v", err)
	}

	alice := &bridge.UserInfo{Nick: "alice", User: "U_ALICE"}
	rootTS := "1700000000.000100"
	s.cachePost("C12345678", rootTS, rootTS, alice, "original root")

	// Reaction add and remove populate ParentUser from cached parent post.
	s.handleSlackReaction(t.Context(), "U_BOB", "C12345678", rootTS, "thumbsup", true)
	s.handleSlackReaction(t.Context(), "U_BOB", "C12345678", rootTS, "thumbsup", false)

	addEv, ok := (<-evCh).Data.(*bridge.ReactionAddEvent)
	assert.True(t, ok)

	if assert.NotNil(t, addEv.ParentUser) {
		assert.Equal(t, "U_ALICE", addEv.ParentUser.User)
	}

	remEv, ok := (<-evCh).Data.(*bridge.ReactionRemoveEvent)
	assert.True(t, ok)

	if assert.NotNil(t, remEv.ParentUser) {
		assert.Equal(t, "U_ALICE", remEv.ParentUser.User)
	}

	// With HideReactions = true, resolveReactionContext still populates ParentUser from cache with zero RPCs.
	_, hiddenMsg, hiddenParentUser := s.resolveReactionContext(t.Context(), "C12345678", rootTS, true, false)
	assert.Empty(t, hiddenMsg)

	if assert.NotNil(t, hiddenParentUser) {
		assert.Equal(t, "U_ALICE", hiddenParentUser.User)
	}

	// Inbound me_message wraps in CTCP ACTION on both live RTM (threaded/edited) and history,
	// while keeping msgParentCache plain and suppressing empty/whitespace me_message.
	meTS := "1700000001.000100"
	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{
			Channel:         "C12345678",
			SubType:         subTypeMeMessage,
			User:            "U_BOB",
			Timestamp:       meTS,
			ThreadTimestamp: rootTS,
			Text:            "waves hello",
		},
	})

	liveMe, ok := (<-evCh).Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "\x01ACTION waves hello (re @alice: original root)\x01", liveMe.Text)

	cachedMe, found := s.getCachedPostOnly("C12345678", meTS)
	assert.True(t, found)
	assert.Equal(t, "waves hello", cachedMe.message)

	// Edited me_message preserves CTCP ACTION envelope around the edited suffix.
	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{
			Channel: "C12345678",
			SubType: subTypeMessageChanged,
		},
		SubMessage: &slack.Msg{
			SubType:   subTypeMeMessage,
			User:      "U_BOB",
			Timestamp: meTS,
			Text:      "waves again",
		},
	})

	editedMe, ok := (<-evCh).Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.True(t, strings.HasPrefix(editedMe.Text, "\x01ACTION waves again"))
	assert.True(t, strings.HasSuffix(editedMe.Text, "\x01"))

	emptyMeTS := "1700000001.000200"
	s.handleSlackActionPost(t.Context(), &slack.MessageEvent{
		Msg: slack.Msg{
			Channel:   "C12345678",
			SubType:   subTypeMeMessage,
			User:      "U_BOB",
			Timestamp: emptyMeTS,
			Text:      "   \n",
		},
	})
	assert.Empty(t, evCh)
	assert.False(t, s.msgParentCache.Contains(encodeSlackID("C12345678", emptyMeTS)))

	histEv := s.slackMsgToEvent(t.Context(), "C12345678", slack.Msg{
		SubType:   subTypeMeMessage,
		User:      "U_BOB",
		Timestamp: "1700000002.000100",
		Text:      "nods",
	})
	if assert.NotNil(t, histEv) {
		cm, ok := histEv.Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Equal(t, "\x01ACTION nods\x01", cm.Text)
	}

	// Live ChannelAddEvent / ChannelRemoveEvent populate CreateAt, and user updates use "user_updated".
	s.emitChannelAdd(t.Context(), "C12345678", "general")

	chAddEv, ok := (<-evCh).Data.(*bridge.ChannelAddEvent)
	assert.True(t, ok)
	assert.Positive(t, chAddEv.CreateAt)

	s.emitChannelRemove(t.Context(), "C12345678")

	chRemEv, ok := (<-evCh).Data.(*bridge.ChannelRemoveEvent)
	assert.True(t, ok)
	assert.Positive(t, chRemEv.CreateAt)

	s.handleMemberJoinedChannel(t.Context(), &slack.MemberJoinedChannelEvent{Channel: "C12345678", User: "U_BOB", Inviter: "U_ALICE"})

	mJoinEv, ok := (<-evCh).Data.(*bridge.ChannelAddEvent)
	assert.True(t, ok)
	assert.Positive(t, mJoinEv.CreateAt)

	s.handleMemberLeftChannel(t.Context(), &slack.MemberLeftChannelEvent{Channel: "C12345678", User: "U_BOB"})

	mLeftEv, ok := (<-evCh).Data.(*bridge.ChannelRemoveEvent)
	assert.True(t, ok)
	assert.Positive(t, mLeftEv.CreateAt)

	s.emitUserUpdate(t.Context(), slack.User{ID: "U_BOB", Name: "bob"})

	updEv := <-evCh
	assert.Equal(t, "user_updated", updEv.Type)
}

func assertSlackChanMsgContains(t *testing.T, evs []*bridge.Event, wants ...string) {
	t.Helper()

	if !assert.Len(t, evs, len(wants)) {
		return
	}

	for i, want := range wants {
		cm, ok := evs[i].Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Contains(t, cm.Text, want)
	}
}

func TestSlackPart2SortingListErrorsIDGuardsMentionsAndNoMutation(t *testing.T) {
	var (
		openDMCalls atomic.Int32
		listFail    atomic.Bool
		markFail    atomic.Bool
	)

	startMockSlackServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/conversations.open":
			openDMCalls.Add(1)

			_, _ = w.Write([]byte(`{"ok":true,"channel":{"id":"D_UNEXPECTED"}}`))
		case "/users.conversations", "/conversations.list":
			if listFail.Load() {
				_, _ = w.Write([]byte(`{"ok":false,"error":"internal_error"}`))

				return
			}

			_, _ = w.Write([]byte(`{"ok":true,"channels":[]}`))
		case "/conversations.replies":
			_, _ = w.Write([]byte(`{"ok":true,"messages":[{"type":"message","user":"U_ALICE","text":"reply2","ts":"1700000000.000300","thread_ts":"1700000000.000100"},{"type":"message","user":"U_ALICE","text":"root","ts":"1700000000.000100","thread_ts":"1700000000.000100"}]}`))
		case "/search.messages":
			_, _ = w.Write([]byte(`{"ok":true,"messages":{"matches":[{"channel":{"id":"C12345678","name":"general"},"user":"U_ALICE","text":"hit2","ts":"1700000000.000200","permalink":"https://t.slack.com/archives/C12345678/p1700000000000200"},{"channel":{"id":"C12345678","name":"general"},"user":"U_ALICE","text":"hit1","ts":"1700000000.000100","permalink":"https://t.slack.com/archives/C12345678/p1700000000000100"}]}}`))
		case "/conversations.history":
			_, _ = w.Write([]byte(`{"ok":true,"messages":[{"type":"message","user":"U_ALICE","text":"hi","ts":"1700000000.000100"}]}`))
		case "/conversations.mark":
			if markFail.Load() {
				_, _ = w.Write([]byte(`{"ok":false,"error":"channel_not_found"}`))

				return
			}

			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/users.info":
			_, _ = w.Write([]byte(`{"ok":false,"error":"user_not_found"}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})

	sc := slackclient.New(slackclient.Credentials{Token: "mock-token"}) //nolint:gosec // mock token in test
	sc.LazyPublicChannels = true

	err := sc.Login()
	if err != nil {
		t.Fatalf("slackclient Login failed: %v", err)
	}

	t.Cleanup(func() {
		_ = sc.Logout()
	})

	sc.UpdateUser(slack.User{ID: "U_ME", Name: "me"})
	sc.UpdateUser(slack.User{ID: "U_ALICE", Name: "alice"})
	sc.SetDMChannelOpen("D12345678", "U_ALICE")
	sc.SetChannelJoined("G12345678", true)

	evCh := make(chan *bridge.Event, 8)

	s, err := newTestSlackBridge(loadTestSlackConfig(t, "[slack]\n"), sc, evCh)
	if err != nil {
		t.Fatalf("newTestSlackBridge: %v", err)
	}

	// msgsToEvents sorts chronologically with microsecond precision.
	unsorted := []slack.Message{
		{Msg: slack.Msg{User: "U_ALICE", Timestamp: "1700000000.000200", Text: "second"}},
		{Msg: slack.Msg{User: "U_ALICE", Timestamp: "1700000000.000100", Text: "first"}},
	}

	assertSlackChanMsgContains(t, s.msgsToEvents(t.Context(), "C12345678", unsorted), "first", "second")

	// GetPostThread and SearchPosts also return events in chronological order.
	s.cacheThreadRoot("C12345678", "1700000000.000100", "1700000000.000100")

	assertSlackChanMsgContains(t, s.GetPostThread(t.Context(), encodeSlackID("C12345678", "1700000000.000100")), "root", "reply2")
	assertSlackChanMsgContains(t, s.SearchPosts(t.Context(), "hit"), "hit1", "hit2")

	// Explicit #D... DM lookup returns empty, and unknown nick in GetDMChannelID does not call conversations.open.
	assert.Empty(t, s.GetChannelID(t.Context(), "#D12345678", ""))
	assert.Empty(t, s.GetDMChannelID(t.Context(), "nonexistent-nick"))
	assert.Zero(t, openDMCalls.Load())

	// Mentions fall back to label or ID and never emit bare "@".
	assert.Equal(t, "hi @alice_lbl and @U99999999 and @onlylbl and ",
		s.cleanupMessage(t.Context(), "hi <@U99999998|alice_lbl> and <@U99999999> and <@|onlylbl> and <@>"))

	// DM topic and group purpose events do not mutate *slack.MessageEvent in place,
	// do not double-unescape entities/mentions, and do not pollute msgParentCache.
	dmTopicEv := &slack.MessageEvent{
		Msg: slack.Msg{
			Channel:   "D12345678",
			SubType:   eventChannelTopic,
			User:      "U_ALICE",
			Timestamp: "1700000003.000100",
			Topic:     "literal &lt;@U_ALICE&gt; &amp;lt; ok",
			Text:      "raw original",
		},
	}
	s.handleSlackActionPost(t.Context(), dmTopicEv)
	assert.Equal(t, "raw original", dmTopicEv.Text)

	dmEv, ok := (<-evCh).Data.(*bridge.DirectMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "\x01ACTION updated topic to: literal <@U_ALICE> &lt; ok\x01", dmEv.Text)

	dmTopicNotif, ok := (<-evCh).Data.(*bridge.ChannelTopicEvent)
	assert.True(t, ok)
	assert.Equal(t, "literal <@U_ALICE> &lt; ok", dmTopicNotif.Text)

	groupPurposeEv := &slack.MessageEvent{
		Msg: slack.Msg{
			Channel:   "G12345678",
			SubType:   eventGroupPurpose,
			User:      "U_ALICE",
			Timestamp: "1700000004.000100",
			Purpose:   "private desc",
			Text:      "raw purpose",
		},
	}
	s.handleSlackActionPost(t.Context(), groupPurposeEv)
	assert.Equal(t, "raw purpose", groupPurposeEv.Text)
	assert.False(t, s.msgParentCache.Contains(encodeSlackID("G12345678", "1700000004.000100")))

	// List propagates GetConversationsContext errors and UpdateLastViewedUser propagates MarkConversation errors.
	listFail.Store(true)

	_, err = s.List(t.Context())
	if err == nil {
		t.Fatal("expected List to propagate GetConversationsContext error")
	}

	markFail.Store(true)

	err = s.UpdateLastViewedUser(t.Context(), "D12345678")
	if err == nil {
		t.Fatal("expected UpdateLastViewedUser to propagate MarkConversation error")
	}
}

func TestSlackGetChannelIDAllowsDPrefixedChannelNames(t *testing.T) {
	startMockSlackServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/users.conversations":
			_, _ = w.Write([]byte(`{"ok":true,"channels":[` +
				`{"id":"C_DESIGN","name":"design2026","is_channel":true,"is_member":true},` +
				`{"id":"C_DEVOPS","name":"devops123","is_channel":true,"is_member":true}` +
				`]}`))
		case "/conversations.list":
			_, _ = w.Write([]byte(`{"ok":true,"channels":[` +
				`{"id":"C_DESIGN","name":"design2026","is_channel":true,"is_member":true},` +
				`{"id":"C_DEVOPS","name":"devops123","is_channel":true,"is_member":true},` +
				`{"id":"C_UNJOINED","name":"data20260","is_channel":true,"is_member":false}` +
				`]}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})

	sc := slackclient.New(slackclient.Credentials{Token: "mock-token"}) //nolint:gosec // mock token in test
	sc.LazyPublicChannels = true

	err := sc.Login()
	if err != nil {
		t.Fatalf("slackclient Login failed: %v", err)
	}

	t.Cleanup(func() {
		_ = sc.Logout()
	})

	sc.SetDMChannelOpen("D12345678", "U_ALICE")

	s, err := newTestSlackBridge(loadTestSlackConfig(t, "[slack]\n"), sc, make(chan *bridge.Event, 4))
	if err != nil {
		t.Fatalf("newTestSlackBridge: %v", err)
	}

	assert.Equal(t, "C_DESIGN", s.GetChannelID(t.Context(), "#design2026", ""))
	assert.Equal(t, "C_DEVOPS", s.GetChannelID(t.Context(), "#devops123", ""))
	assert.Equal(t, "C_UNJOINED", s.GetChannelID(t.Context(), "#data20260", ""))
	assert.Empty(t, s.GetChannelID(t.Context(), "#D12345678", ""))
}

func TestSlackDeferredReconnectRefreshCancelsOnDisconnect(t *testing.T) {
	origDeferred := slackReconnectDeferredRetry
	slackReconnectDeferredRetry = 5 * time.Millisecond

	t.Cleanup(func() {
		slackReconnectDeferredRetry = origDeferred
	})

	var (
		refreshEntered = make(chan struct{})
		releaseRefresh = make(chan struct{})
		once           sync.Once
		onConnectCalls atomic.Int32
	)

	startMockSlackServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/users.conversations" || r.URL.Path == "/conversations.list" {
			once.Do(func() {
				close(refreshEntered)
				<-releaseRefresh
			})

			_, _ = w.Write([]byte(`{"ok":true,"channels":[]}`))

			return
		}

		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	sc := slackclient.New(slackclient.Credentials{Token: "mock-token"}) //nolint:gosec // mock token in test
	sc.LazyPublicChannels = true

	err := sc.Login()
	if err != nil {
		t.Fatalf("slackclient Login failed: %v", err)
	}

	t.Cleanup(func() {
		_ = sc.Logout()
	})

	s, err := newTestSlackBridge(loadTestSlackConfig(t, "[slack]\n"), sc, make(chan *bridge.Event, 4))
	if err != nil {
		t.Fatalf("newTestSlackBridge: %v", err)
	}

	s.onConnect = func() {
		onConnectCalls.Add(1)
	}

	startGen := s.reconnectRefreshGen.Load()
	done := make(chan struct{})

	go func() {
		defer close(done)

		s.runDeferredReconnectRefresh(t.Context(), t.Context(), startGen, 5*time.Millisecond)
	}()

	<-refreshEntered

	// A disconnect while RefreshConversationsContext is in flight bumps reconnectRefreshGen
	// and sets wasDisconnected, so runDeferredReconnectRefresh must NOT trigger onConnect.
	s.handleSlackDisconnected(&slack.DisconnectedEvent{Intentional: false, Cause: errors.New("ws dropped")})
	close(releaseRefresh)
	<-done

	assert.Zero(t, onConnectCalls.Load())
	assert.NotEqual(t, startGen, s.reconnectRefreshGen.Load())

	// ConnectionError also bumps reconnectRefreshGen and suppresses deferred onConnect.
	beforeGen := s.reconnectRefreshGen.Load()
	s.handleSlackConnectionError(&slack.ConnectionErrorEvent{Attempt: 1, ErrorObj: errors.New("dial failed")})
	assert.NotEqual(t, beforeGen, s.reconnectRefreshGen.Load())
}

func TestSlackRapidDisconnectReconnectReschedulesDeferredRefresh(t *testing.T) {
	origDeferred := slackReconnectDeferredRetry

	t.Cleanup(func() {
		slackReconnectDeferredRetry = origDeferred
	})

	startMockSlackServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"channels":[]}`))
	})

	sc := slackclient.New(slackclient.Credentials{Token: "mock-token"}) //nolint:gosec // mock token in test
	sc.LazyPublicChannels = true

	err := sc.Login()
	if err != nil {
		t.Fatalf("slackclient Login failed: %v", err)
	}

	t.Cleanup(func() {
		_ = sc.Logout()
	})

	onConnectDone := make(chan struct{}, 2)

	s, err := newTestSlackBridge(loadTestSlackConfig(t, "[slack]\n"), sc, make(chan *bridge.Event, 4))
	if err != nil {
		t.Fatalf("newTestSlackBridge: %v", err)
	}

	s.onConnect = func() {
		onConnectDone <- struct{}{}
	}

	// Reconnect #1 schedules a sleeping deferred retry (long delay) for gen0.
	slackReconnectDeferredRetry = 5 * time.Second
	gen0 := s.reconnectRefreshGen.Load()
	s.scheduleReconnectRefreshRetry(t.Context(), gen0)

	// Disconnect cancels the sleeping gen0 retry immediately and advances reconnectRefreshGen.
	s.handleSlackDisconnected(&slack.DisconnectedEvent{Intentional: false, Cause: errors.New("drop")})
	assert.True(t, s.wasDisconnected.Load())

	// Verify gen0's 5s sleeping worker exited immediately on disconnect (before Logout).
	gen0Done := make(chan struct{})

	go func() {
		s.wg.Wait()
		close(gen0Done)
	}()

	select {
	case <-gen0Done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("gen0 sleeping deferred retry did not exit promptly on disconnect")
	}

	// Reconnect #2 clears wasDisconnected and schedules its own deferred retry for gen1.
	s.wasDisconnected.Store(false)

	slackReconnectDeferredRetry = 5 * time.Millisecond

	gen1 := s.reconnectRefreshGen.Load()
	assert.NotEqual(t, gen0, gen1)
	s.scheduleReconnectRefreshRetry(t.Context(), gen1)

	select {
	case <-onConnectDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for rescheduled deferred reconnect refresh to invoke onConnect")
	}

	// Cleanup Logout drains tracked goroutines promptly.
	err = s.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}
}

func TestSlackRunOnConnectLoopCapturesGenerationBeforeRefresh(t *testing.T) {
	origBackoff := slackReconnectRefreshBackoff
	origDeferred := slackReconnectDeferredRetry
	slackReconnectRefreshBackoff = time.Millisecond
	slackReconnectDeferredRetry = 5 * time.Millisecond

	t.Cleanup(func() {
		slackReconnectRefreshBackoff = origBackoff
		slackReconnectDeferredRetry = origDeferred
	})

	for _, succeedRefresh := range []bool{false, true} {
		name := "failed_refresh_does_not_adopt_new_gen"
		if succeedRefresh {
			name = "succeeded_refresh_after_disconnect_skips_stale_onConnect"
		}

		t.Run(name, func(t *testing.T) {
			var (
				refreshEntered = make(chan struct{})
				releaseRefresh = make(chan struct{})
				once           sync.Once
				onConnectCalls atomic.Int32
			)

			startMockSlackServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")

				if r.URL.Path == "/users.conversations" || r.URL.Path == "/conversations.list" {
					once.Do(func() {
						close(refreshEntered)
						<-releaseRefresh
					})

					if succeedRefresh {
						_, _ = w.Write([]byte(`{"ok":true,"channels":[]}`))
					} else {
						_, _ = w.Write([]byte(`{"ok":false,"error":"ratelimited"}`))
					}

					return
				}

				_, _ = w.Write([]byte(`{"ok":true}`))
			})

			sc := slackclient.New(slackclient.Credentials{Token: "mock-token"}) //nolint:gosec // mock token in test
			sc.LazyPublicChannels = true

			err := sc.Login()
			if err != nil {
				t.Fatalf("slackclient Login failed: %v", err)
			}

			t.Cleanup(func() {
				_ = sc.Logout()
			})

			s, err := newTestSlackBridge(loadTestSlackConfig(t, "[slack]\n"), sc, make(chan *bridge.Event, 4))
			if err != nil {
				t.Fatalf("newTestSlackBridge: %v", err)
			}

			s.onConnect = func() {
				onConnectCalls.Add(1)
			}

			loopDone := make(chan struct{})

			go func() {
				defer close(loopDone)

				s.runOnConnectLoop(t.Context(), true)
			}()

			<-refreshEntered

			// Disconnect then immediately clear wasDisconnected (simulating a racing Reconnect #2
			// at the bumped generation) while Reconnect #1's refreshChannelsOnReconnect is still running.
			s.handleSlackDisconnected(&slack.DisconnectedEvent{Intentional: false, Cause: errors.New("drop")})
			s.wasDisconnected.Store(false)

			close(releaseRefresh)
			<-loopDone

			// Wait to ensure no stale deferred retry from Reconnect #1 adopted the new generation.
			s.wg.Wait()
			s.onConnectMu.Lock()
			retryCancel := s.reconnectRetryCancel
			s.onConnectMu.Unlock()
			assert.Nil(t, retryCancel)
			assert.Zero(t, onConnectCalls.Load())
		})
	}
}

func TestSlackRedactMessageLogs(t *testing.T) {
	const (
		secretText  = "top-secret-slack-payload"
		secretEmoji = "secret_slack_emoji"
		secretErr   = "upstream slack error: confidential-room"
	)

	var buf bytes.Buffer

	prevOut := logger.Logger.Out
	prevLevel := logger.Logger.GetLevel()
	logger.Logger.SetOutput(&buf)
	logger.Logger.SetLevel(logrus.TraceLevel)
	t.Cleanup(func() {
		logger.Logger.SetOutput(prevOut)
		logger.Logger.SetLevel(prevLevel)
	})

	sc := slackclient.New(slackclient.Credentials{})
	sc.UpdateChannel("C_RED", "general")

	s, err := newTestSlackBridge(loadTestSlackConfig(t, "RedactMessageLogs = \"content\"\n[slack]\n"), sc, make(chan *bridge.Event, 8))
	if err != nil {
		t.Fatalf("newTestSlackBridge: %v", err)
	}

	// 1. Unmarshalling error redacts both raw JSON payload and error message.
	raw := json.RawMessage(`{"type":"foo","text":"` + secretText + `","user":"U_OK","channel":"C_RED"}`)
	s.logSlackUnmarshallingError(logger, &slack.UnmarshallingErrorEvent{
		ErrorObj: slack.NewUnmappedError(secretErr, "foo", raw),
	})

	// 2. Reaction, pin (with itemMsg), receiving message, connection, and RTM errors redact sensitive payloads.
	s.handleSlackEvent(t.Context(), slack.RTMEvent{
		Data: &slack.ReactionAddedEvent{
			User:     "U_OK",
			Reaction: secretEmoji,
			Item:     slack.ReactionItem{Channel: "C_RED", Timestamp: "1700000001.000100"},
		},
	})
	s.dispatchPinEvent(t.Context(), "PinAdded", "U_OK", "C_RED",
		&slack.PinAddedEvent{User: "U_OK", Channel: "C_RED", Item: slack.Item{Message: &slack.Message{Msg: slack.Msg{Text: secretText, Timestamp: "1700000001.000100"}}}},
		&slack.Message{Msg: slack.Msg{Text: secretText, Timestamp: "1700000001.000100"}}, "1700000001.000100", subTypePinAdded)
	s.debugReceivingMessage(&slack.MessageEvent{Msg: slack.Msg{Channel: "C_RED", Timestamp: "1700000001.000100", User: "U_OK", Text: secretText}})
	s.handleSlackConnectionEvent(t.Context(), &slack.RTMError{Code: 500, Msg: secretErr})
	s.handleSlackConnectionEvent(t.Context(), &slack.IncomingEventError{ErrorObj: errors.New(secretErr)})
	s.handleSlackConnectionEvent(t.Context(), &slack.DisconnectedEvent{Intentional: false, Cause: errors.New(secretErr)})

	out := buf.String()
	assert.NotContains(t, out, secretText)
	assert.NotContains(t, out, secretEmoji)
	assert.NotContains(t, out, secretErr)
	assert.Contains(t, out, "ReactionAdded user=U_OK channel=C_RED")
	assert.Contains(t, out, "PinAdded user=U_OK channel=C_RED ts=1700000001.000100 [redacted]")
	assert.Contains(t, out, "handleSlackActionPost: receiving msg channel=C_RED")
	assert.Contains(t, out, "[redacted,")

	// 3. formatRedactedSlackMsg handles both nil and populated messages.
	assert.Equal(t, "<nil>", formatRedactedSlackMsg(nil))

	msgSummary := formatRedactedSlackMsg(&slack.MessageEvent{Msg: slack.Msg{Channel: "C_RED", Timestamp: "1.0", User: "U_OK", Text: secretText}})
	assert.NotContains(t, msgSummary, secretText)
	assert.Contains(t, msgSummary, "channel=C_RED")
	assert.Contains(t, msgSummary, "[redacted,")

	// 4. Disabled mode preserves verbatim reaction/unmarshalling logs.
	buf.Reset()

	s.cfg = loadTestSlackConfig(t, "RedactMessageLogs = \"off\"\n[slack]\n")
	s.logSlackUnmarshallingError(logger, &slack.UnmarshallingErrorEvent{
		ErrorObj: slack.NewUnmappedError(secretErr, "foo", raw),
	})
	assert.Contains(t, buf.String(), secretText)
}
