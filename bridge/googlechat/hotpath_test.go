package googlechat

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/googlechatclient"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func TestHasGoogleChatBroadcastMention(t *testing.T) {
	assert.False(t, hasGoogleChatBroadcastMention(nil, "plain message without at-sign"))
	assert.False(t, hasGoogleChatBroadcastMention(nil, "contact ops@example.com"))
	assert.True(t, hasGoogleChatBroadcastMention(nil, "ping @all for standup"))
	assert.True(t, hasGoogleChatBroadcastMention(nil, "@HERE deploy starting"))
	assert.True(t, hasGoogleChatBroadcastMention([]googlechatclient.Mention{{All: true}}, "no at-sign"))
}

func TestGoogleChatBuildReactionReplySuffixSkipsWhenHidden(t *testing.T) {
	g := &GoogleChat{}
	rc := &config.RuntimeConfig{}
	rc.GoogleChat.HideReactions = true
	rc.GoogleChat.ShowOwnReactions = true

	parentUser, suffix := g.buildReactionReplySuffix("msg-1", &googlechatclient.ChatMessage{ContentText: "hello"}, rc)
	assert.Nil(t, parentUser)
	assert.Empty(t, suffix)
}

func TestGoogleChatRewriteIncomingMentions(t *testing.T) {
	g := &GoogleChat{
		nickByID: map[string]string{
			"u1": "Al_Smith",
			"u2": "alice",
			"u3": "alice_j",
		},
	}

	// Duplicate mentions and nick-prefixed DisplayName must not double-rewrite.
	got := g.rewriteIncomingMentions("hey @Al and @Al!", []googlechatclient.Mention{
		{UserID: "u1", DisplayName: "Al"},
		{UserID: "u1", DisplayName: "Al"},
	})
	assert.Equal(t, "hey @Al_Smith and @Al_Smith!", got)

	// Must not corrupt substrings inside other words or already-longer @handles.
	got = g.rewriteIncomingMentions("Also @Alice and Al saw it", []googlechatclient.Mention{
		{UserID: "u1", DisplayName: "Al"},
	})
	assert.Equal(t, "Also @Alice and @Al_Smith saw it", got)

	// Longest DisplayName matches first when one name prefixes another.
	got = g.rewriteIncomingMentions("Hi @Alice Jones and @Alice!", []googlechatclient.Mention{
		{UserID: "u2", DisplayName: "Alice"},
		{UserID: "u3", DisplayName: "Alice Jones"},
	})
	assert.Equal(t, "Hi @alice_j and @alice!", got)
}

func TestGoogleChatAllowTypingSendBounded(t *testing.T) {
	g := &GoogleChat{}

	assert.True(t, g.allowTypingSend("@@p1", 1000))
	assert.False(t, g.allowTypingSend("@@p1", 2000))
	assert.True(t, g.allowTypingSend("@@p1", 5000))

	for i := range 500 {
		assert.True(t, g.allowTypingSend(fmt.Sprintf("@@post-%d", i), int64(10000+i)))
	}

	g.lastTypingMu.Lock()
	size := len(g.lastTypingSent)
	g.lastTypingMu.Unlock()

	assert.LessOrEqual(t, size, 256)
}

func TestGoogleChatHandlePostDeletedDoesNotMutateSharedPost(t *testing.T) {
	parentCache, _ := lru.New[string, CachedPost](16)
	metaCache, _ := lru.New[string, msgMeta](16)
	evCh := make(chan *bridge.Event, 4)

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	gc := googlechatclient.New(googlechatclient.Credentials{})
	_ = gc.Logout(t.Context())

	g := &GoogleChat{
		gc:             gc,
		cfg:            cfg,
		ctx:            t.Context(),
		eventChan:      evCh,
		msgParentCache: parentCache,
		msgMetaCache:   metaCache,
		nickByID:       map[string]string{"u1": "alice"},
	}

	encodedID := encodeGoogleChatID("raw-post-1")
	parentCache.Add(encodedID, CachedPost{ReplyMsg: "cached gchat body"})

	sharedPost := &googlechatclient.ChatMessage{
		ID:             "raw-post-1",
		ConversationID: "space/AAA",
		FromID:         "u1",
		DisplayName:    "Alice",
		ContentText:    "",
	}

	g.handlePostDeleted(&googlechatclient.Message{Post: sharedPost})
	assert.Empty(t, sharedPost.ContentText)

	select {
	case ev := <-evCh:
		cm, ok := ev.Data.(*bridge.ChannelMessageEvent)
		if !ok {
			t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
		}

		assert.Contains(t, cm.Text, "cached gchat body")
	default:
		t.Fatal("expected post_deleted event")
	}
}

func BenchmarkHasGoogleChatBroadcastMentionPlain(b *testing.B) {
	const text = "Hey team, the deployment completed cleanly with zero errors."

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = hasGoogleChatBroadcastMention(nil, text)
	}
}

func TestGoogleChatEventConnectedRespectsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	g := &GoogleChat{
		ctx: ctx,
	}

	g.dispatchClientMessage(&googlechatclient.Message{Type: googlechatclient.EventConnected})
	assert.True(t, g.connected.Load())

	cancel()
	g.connected.Store(false)
	g.dispatchClientMessage(&googlechatclient.Message{Type: googlechatclient.EventConnected})
	assert.False(t, g.connected.Load())
}

func BenchmarkGoogleChatOnTokenUpdateRolling(b *testing.B) {
	tmpDir := b.TempDir()
	tokenFile := filepath.Join(tmpDir, "gchat-tokens.json")
	cfgPath := filepath.Join(tmpDir, "matterircd.toml")

	cfgData := fmt.Sprintf("[googlechat]\nTokenSaveFile = %q\n", tokenFile)

	err := os.WriteFile(cfgPath, []byte(cfgData), 0o600)
	if err != nil {
		b.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("bench", pflag.ContinueOnError))
	if err != nil {
		b.Fatal(err)
	}

	g := &GoogleChat{
		cfg:  cfg,
		ctx:  b.Context(),
		done: make(chan struct{}),
	}
	gc := g.buildClient(cfg.Current(), bridge.Credentials{}, nil, nil, nil)
	g.gc = gc

	pad := strings.Repeat("x", 10)
	cookieNames := []string{
		"SID", "HSID", "SSID", "OSID", "SAPISID",
		"__Secure-1PSID", "__Secure-1PSIDTS",
	}
	makeState := func(cc string) googlechatclient.TokenState {
		cookies := make(map[string]string, len(cookieNames)+2)
		for _, name := range cookieNames {
			cookies[name] = strings.ToLower(name) + "-bench-" + pad
		}

		cookies["COMPASS"] = "dynamite=csess-" + pad[:5]
		cookies["__Secure-1PSIDCC"] = cc

		return googlechatclient.TokenState{
			AccountType: googlechatclient.AccountPersonal,
			Cookies:     cookies,
			XSRFToken:   "xsrf-" + pad[:5],
			CSessionID:  "csess-" + pad[:5],
			UserID:      "user-bench",
			Email:       "bench@example.com",
		}
	}

	// Persist initial auth state before measuring steady-state rolling updates.
	gc.OnTokenUpdate(makeState("1psidcc-initial"))

	states := [2]googlechatclient.TokenState{
		makeState("1psidcc-rot-a"),
		makeState("1psidcc-rot-b"),
	}

	i := 0

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		gc.OnTokenUpdate(states[i&1])
		i++
	}

	b.StopTimer()
	_ = g.Logout(b.Context())
}
