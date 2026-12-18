package slack

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/matterbridge/slackclient"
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
	ghost, ok := s.resolveSlackPostGhost(&slack.MessageEvent{
		Msg: slack.Msg{Channel: "C123", User: "U_ALICE"},
	})
	assert.True(t, ok)
	assert.NotNil(t, ghost)
	assert.Equal(t, "alice", ghost.Nick)
	assert.Equal(t, "U_ALICE", ghost.User)

	// MessageChanged resolves SubMessage.User from cache too.
	changedGhost, ok := s.resolveSlackPostGhost(&slack.MessageEvent{
		Msg:        slack.Msg{Channel: "C123", SubType: subTypeMessageChanged},
		SubMessage: &slack.Msg{User: "U_ALICE"},
	})
	assert.True(t, ok)
	assert.Equal(t, "alice", changedGhost.Nick)

	// Mention token resolves nick without allocating UserInfo.
	assert.Equal(t, "@alice", s.formatSlackToken("@U_ALICE"))
}

func TestHandleSlackTypingRespectsEnableTyping(t *testing.T) {
	sc := slackclient.New(slackclient.Credentials{})
	sc.UpdateUser(slack.User{ID: "U_ALICE", Name: "alice"})

	evCh := make(chan *bridge.Event, 2)

	// Disabled by default: typing events are dropped before allocating UserInfo.
	sDisabled := &Slack{cfg: loadTestSlackConfig(t, ""), sc: sc, eventChan: evCh, userByNick: make(map[string]string)}
	sDisabled.handleSlackTyping(&slack.UserTypingEvent{User: "U_ALICE", Channel: "C123"})
	assert.Empty(t, evCh)

	// Enabled: typing event is emitted.
	sEnabled := &Slack{cfg: loadTestSlackConfig(t, "EnableTyping = true\n"), sc: sc, eventChan: evCh, userByNick: make(map[string]string)}
	sEnabled.handleSlackTyping(&slack.UserTypingEvent{User: "U_ALICE", Channel: "C123"})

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
