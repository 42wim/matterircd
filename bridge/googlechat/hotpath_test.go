package googlechat

import (
	"testing"

	"github.com/matterbridge/googlechatclient"
	"github.com/stretchr/testify/assert"
)

func TestHasGoogleChatBroadcastMention(t *testing.T) {
	assert.False(t, hasGoogleChatBroadcastMention(nil, "plain message without at-sign"))
	assert.False(t, hasGoogleChatBroadcastMention(nil, "contact ops@example.com"))
	assert.True(t, hasGoogleChatBroadcastMention(nil, "ping @all for standup"))
	assert.True(t, hasGoogleChatBroadcastMention(nil, "@HERE deploy starting"))
	assert.True(t, hasGoogleChatBroadcastMention([]googlechatclient.Mention{{All: true}}, "no at-sign"))
}

func BenchmarkHasGoogleChatBroadcastMentionPlain(b *testing.B) {
	const text = "Hey team, the deployment completed cleanly with zero errors."

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = hasGoogleChatBroadcastMention(nil, text)
	}
}
