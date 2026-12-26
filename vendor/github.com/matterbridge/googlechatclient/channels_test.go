package googlechatclient

import (
	"fmt"
	"testing"
)

func TestGetDMConversationIDSelfNoteDoesNotMatchPeerDM(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{ID: "me-1", DisplayName: "Me"}

	c.Users.mu.Lock()
	for i := range 20 {
		peerID := fmt.Sprintf("peer-%d", i)
		c.storeConversationLocked(&Conversation{
			ID:        fmt.Sprintf("dm/peer-%d", i),
			IsDMGroup: true,
			Type:      ConversationDM,
			Members:   []string{"me-1", peerID},
		})
	}
	c.Users.mu.Unlock()

	// Without a SelfNote conversation, looking up myID must never match a peer 1:1 DM.
	for range 20 {
		got := c.GetDMConversationID("me-1")
		if got != "" {
			t.Fatalf("GetDMConversationID(myID) without SelfNote = %q, want empty", got)
		}
	}

	c.Users.mu.Lock()
	c.storeConversationLocked(&Conversation{
		ID:        "dm/self-note",
		IsDMGroup: true,
		Type:      ConversationSelfNote,
		Members:   []string{"me-1"},
	})
	c.Users.mu.Unlock()

	// With both peer 1:1 DMs and a SelfNote cached, myID must always resolve to SelfNote.
	for range 50 {
		got := c.GetDMConversationID("me-1")
		if got != "dm/self-note" {
			t.Fatalf("GetDMConversationID(myID) = %q, want %q", got, "dm/self-note")
		}
	}

	// SelfNote remains resolvable even if hidden, because create_dm cannot reopen self DMs.
	c.Users.mu.Lock()
	c.Users.conversations["dm/self-note"].IsHidden = true
	c.Users.mu.Unlock()

	got := c.GetDMConversationID("me-1")
	if got != "dm/self-note" {
		t.Fatalf("GetDMConversationID(myID) when SelfNote hidden = %q, want %q", got, "dm/self-note")
	}
}

func TestGetDMConversationIDSkipsHiddenPeerDM(t *testing.T) {
	c := New(Credentials{})
	c.User = &User{ID: "me-1", DisplayName: "Me"}

	c.Users.mu.Lock()
	c.storeConversationLocked(&Conversation{
		ID:        "dm/hidden",
		IsDMGroup: true,
		Type:      ConversationDM,
		Members:   []string{"me-1", "peer-hidden"},
		IsHidden:  true,
	})
	c.storeConversationLocked(&Conversation{
		ID:        "dm/active",
		IsDMGroup: true,
		Type:      ConversationDM,
		Members:   []string{"me-1", "peer-active"},
		IsHidden:  false,
	})
	c.Users.mu.Unlock()

	if got := c.GetDMConversationID("peer-hidden"); got != "" {
		t.Fatalf("GetDMConversationID(peer-hidden) = %q, want empty", got)
	}

	if got := c.GetDMConversationID("peer-active"); got != "dm/active" {
		t.Fatalf("GetDMConversationID(peer-active) = %q, want %q", got, "dm/active")
	}
}

func TestTouchConversationReportsWasHidden(t *testing.T) {
	c := New(Credentials{})

	c.Users.mu.Lock()
	c.storeConversationLocked(&Conversation{
		ID:         "dm/self-note",
		IsDMGroup:  true,
		Type:       ConversationSelfNote,
		IsHidden:   true,
		LastPostAt: 100,
	})
	c.Users.mu.Unlock()

	if !c.touchConversation("dm/self-note", 200) {
		t.Fatal("expected first touchConversation on hidden conversation to return true")
	}

	conv := c.GetChannel("dm/self-note")
	if conv == nil {
		t.Fatal("expected cached conversation")
	}

	if conv.IsHidden {
		t.Fatal("expected touchConversation to clear IsHidden")
	}

	if conv.LastPostAt != 200 {
		t.Fatalf("LastPostAt = %d, want 200", conv.LastPostAt)
	}

	if c.touchConversation("dm/self-note", 300) {
		t.Fatal("expected second touchConversation on visible conversation to return false")
	}

	if c.touchConversation("", 400) || c.touchConversation("dm/unknown", 400) {
		t.Fatal("expected touchConversation on empty/unknown conversation to return false")
	}
}
