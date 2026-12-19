package whatsapp

import (
	"path/filepath"
	"testing"

	"github.com/42wim/matterircd/config"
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
