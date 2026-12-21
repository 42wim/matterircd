package whatsapp

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/whatsappclient"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func TestWhatsAppCachedGroupAdminsAndChannelMember(t *testing.T) {
	w := &WhatsApp{
		chanByID: make(map[string]string),
	}

	// Pre-init empty chanByID with nil groupAdmins must report a cache miss.
	member, cached := w.cachedChannelMember("g1@g.us")
	assert.False(t, member)
	assert.False(t, cached)

	// After an empty rebuild, groupAdmins is non-nil so misses are authoritative.
	w.namesMu.Lock()
	w.rebuildChannelNamesLocked(nil)
	w.namesMu.Unlock()

	member, cached = w.cachedChannelMember("g1@g.us")
	assert.False(t, member)
	assert.True(t, cached)

	groups := []*whatsappclient.Group{
		{
			ID:      "g1@g.us",
			Title:   "Ops",
			Members: []string{"alice@s.whatsapp.net", "bob@s.whatsapp.net"},
			Admins:  []string{"alice@s.whatsapp.net"},
		},
		{
			ID:      "g2@g.us",
			Title:   "NoAdmins",
			Members: []string{"bob@s.whatsapp.net"},
		},
	}

	w.namesMu.Lock()
	w.rebuildChannelNamesLocked(groups)
	w.namesMu.Unlock()

	assert.Equal(t, "@", w.ChannelUserPrefix("g1@g.us", "alice@s.whatsapp.net"))
	assert.Empty(t, w.ChannelUserPrefix("g1@g.us", "bob@s.whatsapp.net"))
	assert.Empty(t, w.ChannelUserPrefix("g2@g.us", "bob@s.whatsapp.net"))
	assert.True(t, w.IsChannelMember("g1@g.us"))
	assert.True(t, w.IsChannelMember("g2@g.us"))
	assert.False(t, w.IsChannelMember("unknown@g.us"))
}

func TestWhatsAppFormatOutboundMessageFastPathAndMarkdown(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	w := &WhatsApp{cfg: cfg}

	out, mentions := w.formatOutboundMessage("plain text message", "g1@g.us", true)
	assert.Equal(t, "plain text message", out)
	assert.Nil(t, mentions)

	out, mentions = w.formatOutboundMessage("hello **bold** and ~~strike~~", "g1@g.us", true)
	assert.Equal(t, "hello *bold* and ~strike~", out)
	assert.Nil(t, mentions)
}

func BenchmarkFormatOutboundMessagePlain(b *testing.B) {
	cfgPath := filepath.Join(b.TempDir(), "matterircd.toml")

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("bench", pflag.ContinueOnError))
	if err != nil {
		b.Fatal(err)
	}

	w := &WhatsApp{cfg: cfg}

	const text = "Sounds good, see you at 3pm tomorrow!"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_, _ = w.formatOutboundMessage(text, "120363000000@g.us", true)
	}
}

func TestWhatsAppQuoteCrossConvGuardReconnectAndNilList(t *testing.T) {
	initLogger(&config.RuntimeConfig{})

	metaCache, _ := lru.New[string, msgMeta](16)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	w := &WhatsApp{
		ctx:            ctx,
		cancel:         cancel,
		done:           make(chan struct{}),
		eventChan:      make(chan *bridge.Event, 8),
		msgMetaCache:   metaCache,
		chanByID:       make(map[string]string),
		idByChan:       make(map[string]string),
		nickByJID:      make(map[string]string),
		jidByNick:      make(map[string]string),
		groupSnapshots: make(map[string]*whatsappclient.Group),
	}

	// List with nil client must return an empty map without panicking.
	listed, err := w.List(ctx)
	if err != nil {
		t.Fatalf("List(nil wc) returned unexpected error: %v", err)
	}

	assert.Empty(t, listed)

	// Cross-conversation quotes and GetPost must be rejected.
	postID := encodeWhatsAppID("dm-secret@s.whatsapp.net", "WA_SECRET_1")
	metaCache.Add(postID, msgMeta{
		convID:    "dm-secret@s.whatsapp.net",
		waMsgID:   "WA_SECRET_1",
		authorJID: "dm-secret@s.whatsapp.net",
	})

	_, err = w.buildQuote("group-a@g.us", postID)
	if err == nil || !strings.Contains(err.Error(), "does not belong to this conversation") {
		t.Fatalf("expected cross-conversation quote error, got %v", err)
	}

	q, err := w.buildQuote("dm-secret@s.whatsapp.net", postID)
	if err != nil {
		t.Fatalf("same-conversation buildQuote failed: %v", err)
	}

	assert.Equal(t, "WA_SECRET_1", q.ID)

	_, err = w.GetPost(ctx, "group-a@g.us", postID)
	if err == nil || !strings.Contains(err.Error(), "does not belong to this conversation") {
		t.Fatalf("expected cross-conversation GetPost error, got %v", err)
	}

	qp, err := w.GetPost(ctx, "dm-secret@s.whatsapp.net", postID)
	if err != nil {
		t.Fatalf("same-conversation GetPost failed: %v", err)
	}

	assert.Equal(t, postID, qp.ID)

	// Initial EventConnected sets connected=true without requiring RefreshGroups,
	// EventDisconnected clears connected and arms reconnectRefreshGroups.
	w.dispatchClientMessage(&whatsappclient.Message{Type: whatsappclient.EventConnected})
	assert.True(t, w.connected.Load())
	assert.False(t, w.reconnectRefreshGroups.Load())

	w.dispatchClientMessage(&whatsappclient.Message{Type: whatsappclient.EventDisconnected})
	assert.False(t, w.connected.Load())
	assert.True(t, w.reconnectRefreshGroups.Load())
	assert.True(t, w.reconnectSyncNeeded.Load())

	// After context cancellation, EventConnected must not flip connected back to true.
	cancel()
	w.dispatchClientMessage(&whatsappclient.Message{Type: whatsappclient.EventConnected})
	assert.False(t, w.connected.Load())

	// Self-removal from a group must evict it from whatsappclient's UsersCache as well.
	wc := whatsappclient.New(whatsappclient.Credentials{})
	wc.User = &whatsappclient.User{JID: "me@s.whatsapp.net"}
	wc.Users.SetGroup(&whatsappclient.Group{
		ID:      "g-left@g.us",
		Title:   "Departed",
		Members: []string{"me@s.whatsapp.net", "alice@s.whatsapp.net"},
	})
	w.wc = wc
	w.groupSnapshots["g-left@g.us"] = &whatsappclient.Group{ID: "g-left@g.us", Title: "Departed"}
	w.rebuildNames()
	assert.True(t, w.IsChannelMember("g-left@g.us"))

	evicted := w.evictGroupIfRemoved(&whatsappclient.Group{
		ID:      "g-left@g.us",
		Title:   "Departed",
		Members: []string{"alice@s.whatsapp.net"},
	}, nil)
	assert.True(t, evicted)
	assert.Nil(t, wc.GetGroup("g-left@g.us"))
	assert.False(t, w.IsChannelMember("g-left@g.us"))
}
