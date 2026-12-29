package irckit

import (
	"fmt"
	"strings"
	"testing"

	"github.com/42wim/matterircd/bridge"
)

func TestApplyRepliedHighlight(t *testing.T) {
	tomlCfg := "[mattermost]\nHighlightRepliedThreads = \"@replied\"\n"
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, tomlCfg, br)

	u.addRepliedThread("ch1", "root1")

	other := &bridge.UserInfo{Nick: "barryprice", User: "u2"}
	self := &bridge.UserInfo{Nick: u.Nick, User: u.User, Me: true}
	sys := &bridge.UserInfo{Nick: systemUser}
	realSystem := &bridge.UserInfo{Nick: systemUser, User: "u-real-system"}

	tests := []struct {
		name  string
		event *bridge.ChannelMessageEvent
		want  string
	}{
		{
			name: "reply in tracked thread with re suffix",
			event: &bridge.ChannelMessageEvent{
				ChannelID: "ch1",
				MessageID: "reply1",
				ParentID:  "root1",
				Sender:    other,
				Text:      "we should move to RSA-4096 (re @pjdc: good times)",
			},
			want: "we should move to RSA-4096 (re @replied, @pjdc: good times)",
		},
		{
			name: "edited reply in tracked thread with re suffix",
			event: &bridge.ChannelMessageEvent{
				ChannelID: "ch1",
				MessageID: "reply1",
				ParentID:  "root1",
				Event:     eventPostEdited,
				Sender:    other,
				Text:      "we should move to RSA-3072/4096 (re @pjdc: good times) \x1d(✏️edited)\x1d",
			},
			want: "we should move to RSA-3072/4096 (re @replied, @pjdc: good times) \x1d(✏️edited)\x1d",
		},
		{
			name: "deleted reply in tracked thread with re suffix",
			event: &bridge.ChannelMessageEvent{
				ChannelID: "ch1",
				MessageID: "reply1",
				ParentID:  "root1",
				Event:     eventPostDeleted,
				Sender:    other,
				Text:      "we should move to RSA-3072/4096 (re @pjdc: good times) \x1d(🗑️deleted)\x1d",
			},
			want: "we should move to RSA-3072/4096 (re @replied, @pjdc: good times) \x1d(🗑️deleted)\x1d",
		},
		{
			name: "edited reply in tracked thread without re suffix",
			event: &bridge.ChannelMessageEvent{
				ChannelID: "ch1",
				MessageID: "reply1",
				ParentID:  "root1",
				Event:     eventPostEdited,
				Sender:    other,
				Text:      "updated text \x1d(edited)\x1d",
			},
			want: "updated text \x1d(edited)\x1d (re @replied)",
		},
		{
			name: "deleted reply in tracked thread without re suffix",
			event: &bridge.ChannelMessageEvent{
				ChannelID: "ch1",
				MessageID: "reply1",
				ParentID:  "root1",
				Event:     eventPostDeleted,
				Sender:    other,
				Text:      "deleted text \x1d(deleted)\x1d",
			},
			want: "deleted text \x1d(deleted)\x1d (re @replied)",
		},
		{
			name: "edited root post of tracked thread",
			event: &bridge.ChannelMessageEvent{
				ChannelID: "ch1",
				MessageID: "root1",
				Event:     eventPostEdited,
				Sender:    other,
				Text:      "good times updated \x1d(✏️edited)\x1d",
			},
			want: "good times updated \x1d(✏️edited)\x1d (re @replied)",
		},
		{
			name: "deleted root post of tracked thread",
			event: &bridge.ChannelMessageEvent{
				ChannelID: "ch1",
				MessageID: "root1",
				Event:     eventPostDeleted,
				Sender:    other,
				Text:      "good times \x1d(🗑️deleted)\x1d",
			},
			want: "good times \x1d(🗑️deleted)\x1d (re @replied)",
		},
		{
			name: "new root post is not highlighted",
			event: &bridge.ChannelMessageEvent{
				ChannelID: "ch1",
				MessageID: "root1",
				Sender:    other,
				Text:      "good times",
			},
			want: "good times",
		},
		{
			name: "edited post in untracked thread is not highlighted",
			event: &bridge.ChannelMessageEvent{
				ChannelID: "ch1",
				MessageID: "reply2",
				ParentID:  "root2",
				Event:     eventPostEdited,
				Sender:    other,
				Text:      "other thread \x1d(edited)\x1d",
			},
			want: "other thread \x1d(edited)\x1d",
		},
		{
			name: "reaction in tracked thread is skipped",
			event: &bridge.ChannelMessageEvent{
				ChannelID: "ch1",
				MessageID: "reply1",
				ParentID:  "root1",
				Event:     eventReaction,
				Sender:    other,
				Text:      "\x1dadded reaction: +1\x1d",
			},
			want: "\x1dadded reaction: +1\x1d",
		},
		{
			name: "channel purpose in tracked thread is skipped",
			event: &bridge.ChannelMessageEvent{
				ChannelID: "ch1",
				MessageID: "reply1",
				ParentID:  "root1",
				Event:     eventChannelPurpose,
				Sender:    other,
				Text:      "updated channel purpose",
			},
			want: "updated channel purpose",
		},
		{
			name: "edited own reply is skipped",
			event: &bridge.ChannelMessageEvent{
				ChannelID: "ch1",
				MessageID: "reply1",
				ParentID:  "root1",
				Event:     eventPostEdited,
				Sender:    self,
				Text:      "my edited reply \x1d(edited)\x1d",
			},
			want: "my edited reply \x1d(edited)\x1d",
		},
		{
			name: "edited system message is skipped",
			event: &bridge.ChannelMessageEvent{
				ChannelID: "ch1",
				MessageID: "reply1",
				ParentID:  "root1",
				Event:     eventPostEdited,
				Sender:    sys,
				Text:      "system notice \x1d(edited)\x1d",
			},
			want: "system notice \x1d(edited)\x1d",
		},
		{
			name: "real user named system is highlighted",
			event: &bridge.ChannelMessageEvent{
				ChannelID: "ch1",
				MessageID: "reply1",
				ParentID:  "root1",
				Sender:    realSystem,
				Text:      "real user reply",
			},
			want: "real user reply (re @replied)",
		},
		{
			name: "edited DM is skipped",
			event: &bridge.ChannelMessageEvent{
				ChannelID:   "ch1",
				ChannelType: "D",
				MessageID:   "reply1",
				ParentID:    "root1",
				Event:       eventPostEdited,
				Sender:      other,
				Text:        "dm edit \x1d(edited)\x1d",
			},
			want: "dm edit \x1d(edited)\x1d",
		},
		{
			name: "edited reply already mentioning user is not double-highlighted",
			event: &bridge.ChannelMessageEvent{
				ChannelID: "ch1",
				MessageID: "reply1",
				ParentID:  "root1",
				Event:     eventPostEdited,
				Sender:    other,
				Text:      "hey @" + u.Nick + " updated \x1d(edited)\x1d",
			},
			want: "hey @" + u.Nick + " updated \x1d(edited)\x1d",
		},
		{
			name: "CTCP ACTION keeps closing delimiter at end",
			event: &bridge.ChannelMessageEvent{
				ChannelID: "ch1",
				MessageID: "reply2",
				ParentID:  "root1",
				Sender:    other,
				Text:      "\x01ACTION waves\x01",
			},
			want: "\x01ACTION waves (re @replied)\x01",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u.applyRepliedHighlight(tc.event)

			if tc.event.Text != tc.want {
				t.Fatalf("got %q, want %q", tc.event.Text, tc.want)
			}
		})
	}
}

func TestApplyShowMentionsPreservesCTCPAction(t *testing.T) {
	u, _ := newTestUserBridge(t, "[mattermost]\nShowMentions = true\n", &replayTestBridge{protocol: serviceMattermost})
	u.Nick = "alice"
	u.MentionKeys = []string{"deploy"}

	got := u.applyShowMentions("\x01ACTION kicks off deploy\x01")

	want := "\x01ACTION kicks off deploy (@alice)\x01"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRepliedListWrapsLongLines(t *testing.T) {
	u, rc := newRecordingTestUserBridge(t, "[mattermost]\nHighlightRepliedThreads = \"on\"\n", &replayTestBridge{protocol: serviceMattermost})

	for i := range 40 {
		u.addRepliedThread("ch1", fmt.Sprintf("1234567890123456789012%04d", i))
	}

	serviceBot, ok := u.Srv.HasUser(serviceMattermost)
	if !ok {
		t.Fatal("expected mattermost service bot")
	}

	u.repliedList(serviceBot, "")

	raw := rc.take()

	lines := strings.Split(strings.TrimSpace(raw), "\r\n")
	if len(lines) < 3 {
		t.Fatalf("expected wrapped output across multiple IRC lines, got %d line(s): %q", len(lines), raw)
	}

	for _, line := range lines {
		if len(line) > 510 {
			t.Fatalf("IRC line exceeds 510 bytes (%d): %q", len(line), line)
		}
	}
}
