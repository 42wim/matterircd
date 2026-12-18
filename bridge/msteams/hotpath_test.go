package msteams

import (
	"strings"
	"testing"

	"github.com/matterbridge/msteamsclient"
	"github.com/stretchr/testify/assert"
)

func TestEncodeDecodeTeamsIDRoundTrip(t *testing.T) {
	for _, convID := range []string{
		"19:meeting_abc1234567890@thread.v2",
		strings.Repeat("long-conv-id-", 15),
	} {
		const msgID = "1712345678901"

		enc := encodeTeamsID(convID, msgID)
		assert.Len(t, enc, teamsIDEncodedLn)

		gotID, gotFP, ok := decodeTeamsID(enc)
		assert.True(t, ok)
		assert.Equal(t, msgID, gotID)
		assert.Equal(t, convFingerprint(convID), gotFP)

		// Uppercase + surrounding spaces decode identically.
		gotUpperID, gotUpperFP, okUpper := decodeTeamsID("  " + strings.ToUpper(enc) + " ")
		assert.True(t, okUpper)
		assert.Equal(t, msgID, gotUpperID)
		assert.Equal(t, gotFP, gotUpperFP)
	}

	_, _, ok := decodeTeamsID("short")
	assert.False(t, ok)
}

func TestHasMSTeamsBroadcastMention(t *testing.T) {
	assert.False(t, hasMSTeamsBroadcastMention(nil, "plain message without at-sign"))
	assert.False(t, hasMSTeamsBroadcastMention(nil, "email user@example.com"))
	assert.True(t, hasMSTeamsBroadcastMention(nil, "hello @everyone please review"))
	assert.True(t, hasMSTeamsBroadcastMention(nil, "@Channel update"))
	assert.True(t, hasMSTeamsBroadcastMention([]msteamsclient.Mention{{Type: "Everyone"}}, "no at-sign"))
}

func BenchmarkEncodeDecodeTeamsID(b *testing.B) {
	const (
		convID = "19:meeting_abc1234567890@thread.v2"
		msgID  = "1712345678901"
	)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		enc := encodeTeamsID(convID, msgID)
		_, _, _ = decodeTeamsID(enc)
	}
}

func BenchmarkHasMSTeamsBroadcastMentionPlain(b *testing.B) {
	const text = "Hey team, the deployment completed cleanly with zero errors."

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = hasMSTeamsBroadcastMention(nil, text)
	}
}
