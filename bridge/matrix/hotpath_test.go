package matrix

import (
	"testing"

	"maunium.net/go/mautrix/id"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/matrixclient"
	"github.com/stretchr/testify/assert"
)

func TestEscapeNickPartFastAndUnicodeSep(t *testing.T) {
	assert.Equal(t, "alice.smith", escapeNickPart("alice.smith", "[]"))
	assert.Equal(t, "alice^2bbot^5b1^5d", escapeNickPart("alice+bot[1]", "[]"))
	assert.Equal(t, "a^5eb^7ec", escapeNickPart("a^b~c", "/"))
	assert.Equal(t, "alice^2fbob", escapeNickPart("alice/bob", "/"))
	// Non-ASCII separator uses rune fallback path.
	assert.Equal(t, "alice^b7bob", escapeNickPart("alice·bob", "·"))
	assert.Equal(t, "alice", escapeNickPart("alice", "·"))
}

func TestResolveOutboundMentionsRequiresSepSuffix(t *testing.T) {
	nc, _ := lru.New[string, id.UserID](nickCacheSize)
	m := &Matrix{
		nickSep:   "[]",
		nickCache: nc,
	}
	m.cacheNick("alice[matrix.org]", id.UserID("@alice:matrix.org"))

	// Missing closing ']' is skipped without scanning.
	assert.Equal(t, "check arr[0 and foo[bar", m.resolveOutboundMentions("check arr[0 and foo[bar"))
	// Complete prefix+suffix resolves from nickCache.
	assert.Equal(t, "hi @alice:matrix.org!", m.resolveOutboundMentions("hi alice[matrix.org]!"))
}

func TestAssignRoomNamesPopulatesReverseMap(t *testing.T) {
	m := &Matrix{}

	rooms := []matrixclient.RoomInfo{
		{ID: id.RoomID("!a:example.org"), Name: "#general"},
		{ID: id.RoomID("!b:example.org"), Name: "#ops"},
	}

	names := m.assignRoomNames(rooms)
	assert.Equal(t, "general", names[id.RoomID("!a:example.org")])
	assert.Equal(t, "ops", names[id.RoomID("!b:example.org")])

	m.roomNamesMu.Lock()
	assert.Equal(t, id.RoomID("!a:example.org"), m.roomIDByName["general"])
	assert.Equal(t, id.RoomID("!b:example.org"), m.roomIDByName["ops"])
	m.roomNamesMu.Unlock()

	// Removing a room removes it from roomIDByName as well.
	_ = m.assignRoomNames(rooms[:1])

	m.roomNamesMu.Lock()
	assert.Equal(t, id.RoomID("!a:example.org"), m.roomIDByName["general"])
	_, stillOps := m.roomIDByName["ops"]
	assert.False(t, stillOps)
	m.roomNamesMu.Unlock()
}

func BenchmarkEscapeNickPartClean(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = escapeNickPart("alice.smith", "[]")
	}
}

func BenchmarkEscapeNickPartEscaped(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = escapeNickPart("alice+bot[1]", "[]")
	}
}

func BenchmarkResolveOutboundMentionsCodeSnippet(b *testing.B) {
	nc, _ := lru.New[string, id.UserID](nickCacheSize)
	m := &Matrix{
		nickSep:   "[]",
		nickCache: nc,
	}

	line := "check arr[0 and foo[bar without closing bracket in this message"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = m.resolveOutboundMentions(line)
	}
}
