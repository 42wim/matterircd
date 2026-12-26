package matrixclient

import (
	"sync"
	"testing"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func TestGetCachedRoomName(t *testing.T) {
	t.Parallel()

	var nilClient *Client
	if name, ok := nilClient.GetCachedRoomName("!r:example.org"); ok || name != "" {
		t.Fatalf("expected empty result for nil client, got (%q, %v)", name, ok)
	}

	c := &Client{
		mc:              &mautrix.Client{UserID: "@me:example.org"},
		defaultProvider: "example.org",
		channels: map[id.RoomID]*Channel{
			"!alias-local:example.org": {
				ID:    "!alias-local:example.org",
				Alias: "#alerts:example.org",
			},
			"!alias-remote:example.org": {
				ID:    "!alias-remote:example.org",
				Alias: "#alerts:other.org",
			},
			"!named:example.org": {
				ID:   "!named:example.org",
				Name: "#ops:prod",
			},
			"!unnamed-members:example.org": {
				ID: "!unnamed-members:example.org",
				Members: map[id.UserID]*User{
					"@me:example.org":    {},
					"@alice:example.org": {},
				},
			},
			"!unnamed-heroes-overflow:example.org": {
				ID: "!unnamed-heroes-overflow:example.org",
				Members: map[id.UserID]*User{
					"@me:example.org":    {},
					"@alice:example.org": {},
					"@bob:example.org":   {},
					"@carol:example.org": {},
					"@dave:example.org":  {},
				},
				heroes: []id.UserID{"@dave:example.org", "@carol:example.org", "@bob:example.org"},
			},
			"!unnamed-empty:example.org": {
				ID: "!unnamed-empty:example.org",
			},
			"!nil-entry:example.org": nil,
			"!invited:example.org": {
				ID:   "!invited:example.org",
				Name: "#invited-room",
			},
			"!left:example.org": {
				ID:   "!left:example.org",
				Name: "#left-room",
			},
		},
		users: map[id.UserID]*User{
			"@alice:example.org": {MemberEventContent: &event.MemberEventContent{Displayname: "Alice"}},
			"@bob:example.org":   {MemberEventContent: &event.MemberEventContent{Displayname: "Bob"}},
			"@carol:example.org": {MemberEventContent: &event.MemberEventContent{Displayname: "Carol"}},
			"@dave:example.org":  {MemberEventContent: &event.MemberEventContent{Displayname: "Dave"}},
		},
		invitations: map[id.RoomID]Invitation{
			"!invited:example.org": {},
		},
		leftRooms: map[id.RoomID]struct{}{
			"!left:example.org": {},
		},
	}

	tests := []struct {
		name     string
		roomID   id.RoomID
		wantName string
		wantOK   bool
	}{
		{name: "empty roomID", roomID: "", wantName: "", wantOK: false},
		{name: "unknown room", roomID: "!missing:example.org", wantName: "", wantOK: false},
		{name: "nil channel entry", roomID: "!nil-entry:example.org", wantName: "", wantOK: false},
		{name: "invited room excluded", roomID: "!invited:example.org", wantName: "", wantOK: false},
		{name: "left room excluded", roomID: "!left:example.org", wantName: "", wantOK: false},
		{name: "local canonical alias strips default provider", roomID: "!alias-local:example.org", wantName: "#alerts", wantOK: true},
		{name: "remote canonical alias converts colon", roomID: "!alias-remote:example.org", wantName: "#alerts/other.org", wantOK: true},
		{name: "named room converts colon", roomID: "!named:example.org", wantName: "#ops/prod", wantOK: true},
		{name: "unnamed room uses member label", roomID: "!unnamed-members:example.org", wantName: "#Alice", wantOK: true},
		{name: "unnamed room prefers heroes and adds overflow", roomID: "!unnamed-heroes-overflow:example.org", wantName: "#Dave-Carol-Bob+1", wantOK: true},
		{name: "unnamed empty room uses short ID", roomID: "!unnamed-empty:example.org", wantName: "#unnamed-unnamed-", wantOK: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotName, gotOK := c.GetCachedRoomName(tc.roomID)
			if gotOK != tc.wantOK || gotName != tc.wantName {
				t.Fatalf("GetCachedRoomName(%q) = (%q, %v), want (%q, %v)", tc.roomID, gotName, gotOK, tc.wantName, tc.wantOK)
			}
		})
	}

	// Verify nil mautrix client is handled safely when resolving member-based room names.
	noMC := &Client{
		channels: map[id.RoomID]*Channel{
			"!unnamed-nomc:example.org": {
				ID: "!unnamed-nomc:example.org",
				Members: map[id.UserID]*User{
					"@alice:example.org": {},
				},
			},
		},
	}

	gotName, gotOK := noMC.GetCachedRoomName("!unnamed-nomc:example.org")
	if !gotOK || gotName != "#alice" {
		t.Fatalf("GetCachedRoomName with nil mc = (%q, %v), want (%q, true)", gotName, gotOK, "#alice")
	}

	// Verify GetCachedRoomName is strictly side-effect-free on unnamed rooms:
	// no listing/reporting state mutation and no background healRoomName goroutine.
	for _, roomID := range []id.RoomID{"!unnamed-members:example.org", "!unnamed-heroes-overflow:example.org", "!unnamed-empty:example.org"} {
		ch := c.channels[roomID]
		if ch.listedAsChannel || ch.reportedName != "" || ch.droppedAsDirect {
			t.Fatalf("GetCachedRoomName(%q) mutated channel state: listed=%v reported=%q dropped=%v",
				roomID, ch.listedAsChannel, ch.reportedName, ch.droppedAsDirect)
		}

		if _, healing := c.nameHealing.Load(roomID); healing {
			t.Fatalf("GetCachedRoomName(%q) unexpectedly launched healRoomName", roomID)
		}
	}
}

func TestGetCachedRoomNameConcurrent(t *testing.T) {
	t.Parallel()

	roomID := id.RoomID("!concurrent:example.org")
	toggleID := id.RoomID("!toggle:example.org")
	ch := &Channel{
		ID:   roomID,
		Name: "#ops",
	}
	toggleCh := &Channel{
		ID: toggleID,
		Members: map[id.UserID]*User{
			"@alice:example.org": {},
		},
	}
	c := &Client{
		channels: map[id.RoomID]*Channel{
			roomID:   ch,
			toggleID: toggleCh,
		},
		users: map[id.UserID]*User{
			"@alice:example.org": {MemberEventContent: &event.MemberEventContent{Displayname: "Alice"}},
		},
		leftRooms: make(map[id.RoomID]struct{}),
	}

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			for range 200 {
				name, ok := c.GetCachedRoomName(roomID)
				if !ok || (name != "#ops" && name != "#ops-renamed") {
					t.Errorf("unexpected cached room name (%q, %v)", name, ok)
					return
				}

				toggleName, toggleOK := c.GetCachedRoomName(toggleID)
				if toggleOK && toggleName != "#Alice" && toggleName != "#Alice2" {
					t.Errorf("unexpected toggled room name (%q, %v)", toggleName, toggleOK)
					return
				}
			}
		})
	}

	roomNames := [2]string{"#ops-renamed", "#ops"}

	wg.Go(func() {
		for i := range 200 {
			ch.Lock()
			ch.Name = roomNames[i%2]
			ch.Unlock()
		}
	})

	aliceUsers := [2]*User{
		{MemberEventContent: &event.MemberEventContent{Displayname: "Alice2"}},
		{MemberEventContent: &event.MemberEventContent{Displayname: "Alice"}},
	}

	wg.Go(func() {
		for i := range 200 {
			c.Lock()

			if i%2 == 0 {
				c.leftRooms[toggleID] = struct{}{}
			} else {
				delete(c.leftRooms, toggleID)
			}

			c.users["@alice:example.org"] = aliceUsers[i%2]
			c.Unlock()
		}
	})

	wg.Wait()
}
