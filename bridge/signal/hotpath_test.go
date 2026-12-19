//go:build signal

package signal

import (
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/signalclient"
	"github.com/stretchr/testify/assert"
)

func TestEncodeDecodeSignalIDRoundTrip(t *testing.T) {
	cases := []struct {
		convID    string
		authorACI string
	}{
		{"group-id-base64-example", "11111111-2222-3333-4444-555555555555"},
		{"dm-aci", ""},
		{strings.Repeat("long-conv-", 15), strings.Repeat("long-aci-", 15)},
	}

	const ts = uint64(1712345678901)

	for _, tc := range cases {
		enc := encodeSignalID(tc.convID, tc.authorACI, ts)
		assert.Len(t, enc, signalIDEncodedLn)

		gotTS, gotFP, ok := decodeSignalID(enc)
		assert.True(t, ok)
		assert.Equal(t, ts, gotTS)
		assert.Equal(t, msgFingerprint(tc.convID, tc.authorACI), gotFP)

		gotUpperTS, gotUpperFP, okUpper := decodeSignalID(" " + strings.ToUpper(enc) + " ")
		assert.True(t, okUpper)
		assert.Equal(t, ts, gotUpperTS)
		assert.Equal(t, gotFP, gotUpperFP)
	}

	_, _, ok := decodeSignalID("bad")
	assert.False(t, ok)
}

func TestSignalCachedGroupAdminsAndChannelMember(t *testing.T) {
	s := &Signal{
		chanByID: make(map[string]string),
	}

	// Pre-init empty chanByID with nil groupAdmins must report a cache miss.
	member, cached := s.cachedChannelMember("grp1")
	assert.False(t, member)
	assert.False(t, cached)

	// After an empty rebuild, groupAdmins is non-nil so misses are authoritative.
	s.namesMu.Lock()
	s.rebuildChannelNamesLocked(nil)
	s.namesMu.Unlock()

	member, cached = s.cachedChannelMember("grp1")
	assert.False(t, member)
	assert.True(t, cached)

	groups := []*signalclient.Group{
		{
			ID:      "grp1",
			Title:   "Ops",
			Members: []string{"aci-alice", "aci-bob"},
			Admins:  []string{"aci-alice"},
		},
		{
			ID:      "grp2",
			Title:   "NoAdmins",
			Members: []string{"aci-bob"},
		},
	}

	s.namesMu.Lock()
	s.rebuildChannelNamesLocked(groups)
	s.namesMu.Unlock()

	assert.Equal(t, "@", s.ChannelUserPrefix("grp1", "aci-alice"))
	assert.Empty(t, s.ChannelUserPrefix("grp1", "aci-bob"))
	assert.Empty(t, s.ChannelUserPrefix("grp2", "aci-bob"))
	assert.True(t, s.IsChannelMember("grp1"))
	assert.True(t, s.IsChannelMember("grp2"))
	assert.False(t, s.IsChannelMember("unknown"))

	// Nil msgMetaCache must not panic in resolvePostMeta.
	_, ok := s.resolvePostMeta("grp1", "bad-id")
	assert.False(t, ok)
}

func TestSignalHistoryPruneClearsExpiredPointers(t *testing.T) {
	now := time.Now()
	backing := []historyEntry{
		{event: &bridge.Event{Type: "a"}, msgID: "1", expiresAt: now.Add(-time.Second)},
		{event: &bridge.Event{Type: "b"}, msgID: "2", expiresAt: now.Add(time.Minute)},
	}

	kept := pruneExpired(backing, now)
	assert.Len(t, kept, 1)
	assert.Equal(t, "2", kept[0].msgID)
	// Tail slot in backing array must be zeroed so expired events are GC-eligible.
	assert.Nil(t, backing[1].event)
	assert.Empty(t, backing[1].msgID)
}

func TestSignalDecodeUTF8RuneAndRenderFormattedUTF16(t *testing.T) {
	r, sz := decodeUTF8Rune("🚀ok")
	assert.Equal(t, '🚀', r)
	assert.Equal(t, 4, sz)

	r, sz = decodeUTF8Rune("")
	assert.Equal(t, rune(0), r)
	assert.Equal(t, 0, sz)

	units := utf16.Encode([]rune("Hello world"))
	opens, closes := collectStyleBounds([]signalclient.TextStyle{
		{Style: "BOLD", Start: 6, Length: 5},
	}, len(units))

	assert.Equal(t, "Hello **world**", renderFormattedUTF16(units, nil, opens, closes))
	assert.Equal(t, "Hello world", renderFormattedUTF16(units, nil, nil, nil))
}

func BenchmarkEncodeDecodeSignalID(b *testing.B) {
	const (
		convID    = "group-id-base64-example"
		authorACI = "11111111-2222-3333-4444-555555555555"
		ts        = uint64(1712345678901)
	)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		enc := encodeSignalID(convID, authorACI, ts)
		_, _, _ = decodeSignalID(enc)
	}
}

func BenchmarkParseOutboundMarkdownUnicode(b *testing.B) {
	const text = "Hello **wörld** 🚀 and _über_ ~~test~~ with émojis 🎉"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_, _ = parseOutboundMarkdown(text)
	}
}

func BenchmarkRenderFormattedUTF16(b *testing.B) {
	units := utf16.Encode([]rune("Hello world, this is a sample Signal message with one styled span!"))
	opens, closes := collectStyleBounds([]signalclient.TextStyle{
		{Style: "BOLD", Start: 6, Length: 5},
	}, len(units))

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = renderFormattedUTF16(units, nil, opens, closes)
	}
}
