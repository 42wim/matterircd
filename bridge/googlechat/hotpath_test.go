package googlechat

import (
	"testing"

	"github.com/42wim/matterircd/config"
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

func TestGoogleChatBuildReactionReplySuffixSkipsWhenHidden(t *testing.T) {
	g := &GoogleChat{}
	rc := &config.RuntimeConfig{}
	rc.GoogleChat.HideReactions = true
	rc.GoogleChat.ShowOwnReactions = true

	parentUser, suffix := g.buildReactionReplySuffix("msg-1", &googlechatclient.ChatMessage{ContentText: "hello"}, rc)
	assert.Nil(t, parentUser)
	assert.Empty(t, suffix)
}

func BenchmarkHasGoogleChatBroadcastMentionPlain(b *testing.B) {
	const text = "Hey team, the deployment completed cleanly with zero errors."

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = hasGoogleChatBroadcastMention(nil, text)
	}
}
