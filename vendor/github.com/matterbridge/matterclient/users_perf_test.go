package matterclient

import (
	"bytes"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
)

func TestGetUserTimezoneAndSelfTimezone(t *testing.T) {
	c := New("", "", "", "", "")
	c.User = &model.User{
		Id:       "me-id",
		Username: "me",
		Timezone: model.StringMap{
			"useAutomaticTimezone": "true",
			"automaticTimezone":    "Australia/Sydney",
			"manualTimezone":       "UTC",
		},
	}

	if got := c.GetSelfTimezone(); got != "Australia/Sydney" {
		t.Fatalf("expected Australia/Sydney from m.User, got %q", got)
	}

	// Updating the cached self user takes precedence over m.User.
	c.UpdateUser(&model.User{
		Id:       "me-id",
		Username: "me",
		Timezone: model.StringMap{
			"useAutomaticTimezone": "false",
			"automaticTimezone":    "Australia/Sydney",
			"manualTimezone":       "America/New_York",
		},
	})

	if got := c.GetSelfTimezone(); got != "America/New_York" {
		t.Fatalf("expected cached manualTimezone America/New_York, got %q", got)
	}

	if got := c.GetUserTimezone("unknown-id"); got != "" {
		t.Fatalf("expected empty timezone for unknown user, got %q", got)
	}
}

func TestGetUserRawCustomStatusAndExpiry(t *testing.T) {
	c := New("", "", "", "", "")

	future := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	past := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)

	c.UpdateUser(&model.User{
		Id:       "u-active",
		Username: "alice",
		Props: model.StringMap{
			"customStatus": `{"emoji":"palm_tree","text":"On vacation","duration":"date_and_time","expires_at":"` + future.Format(time.RFC3339) + `"}`,
		},
	})

	cs, exp, ok := c.GetUserRawCustomStatus("u-active")
	if !ok || cs.Emoji != "palm_tree" || cs.Text != "On vacation" || !exp.Equal(future) {
		t.Fatalf("unexpected active custom status: cs=%+v exp=%v ok=%v", cs, exp, ok)
	}

	if !c.HasUserCustomStatus("u-active") {
		t.Fatal("expected HasUserCustomStatus to be true")
	}

	// Expired custom status returns false via pure UTC comparison.
	c.UpdateUser(&model.User{
		Id:       "u-expired",
		Username: "bob",
		Props: model.StringMap{
			"customStatus": `{"emoji":"coffee","text":"Break","duration":"thirty_minutes","expires_at":"` + past.Format(time.RFC3339) + `"}`,
		},
	})

	if _, _, ok = c.GetUserRawCustomStatus("u-expired"); ok {
		t.Fatal("expected expired custom status to return false")
	}

	if c.HasUserCustomStatus("u-expired") {
		t.Fatal("expected HasUserCustomStatus to be false for expired status")
	}

	// Clearing via UserUpdated with nil Props clears cached custom status.
	c.applyUserCacheUpdate(model.WebsocketEventUserUpdated, "", "", &model.User{Id: "u-active", Username: "alice", Props: nil}, true)

	if c.HasUserCustomStatus("u-active") {
		t.Fatal("expected custom status to be cleared after nil Props UserUpdated")
	}
}

func TestUpdateUsersFromJSONBatchedAndCallbackUnlocked(t *testing.T) {
	c := New("", "", "", "", "")
	c.User = &model.User{
		Id:       "me-id",
		Username: "me",
		Timezone: model.StringMap{
			"useAutomaticTimezone": "true",
			"automaticTimezone":    "Australia/Sydney",
		},
	}

	const total = 150 // spans 3 batches (64 + 64 + 22)

	var payload bytes.Buffer
	payload.WriteByte('[')

	for i := range total {
		if i > 0 {
			payload.WriteByte(',')
		}

		id := "u" + strconv.Itoa(i)

		entry := map[string]any{
			"id":       id,
			"username": "user" + strconv.Itoa(i),
			"roles":    "system_user",
			"props": map[string]string{
				"customStatus": `{"emoji":"palm_tree","text":"Away","duration":"dont_clear"}`,
			},
			"timezone": map[string]string{
				"useAutomaticTimezone": "true",
				"automaticTimezone":    "Australia/Sydney",
			},
		}

		raw, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}

		payload.Write(raw)
	}

	payload.WriteByte(']')

	seen := 0

	count, err := c.updateUsersFromJSON(&payload, func(u *model.User) {
		seen++

		// Calling GetCachedUser (acquires Users.mu.RLock) inside fn proves fn runs unlocked.
		if cached := c.GetCachedUser(u.Id); cached == nil || cached.Username != u.Username {
			t.Errorf("expected cached user %s inside callback, got %v", u.Id, cached)
		}
	})
	if err != nil {
		t.Fatalf("updateUsersFromJSON failed: %v", err)
	}

	if count != total || seen != total {
		t.Fatalf("expected count=%d seen=%d, got count=%d seen=%d", total, total, count, seen)
	}

	if got := c.GetUserCount(); got != total {
		t.Fatalf("expected %d cached users, got %d", total, got)
	}

	if !c.HasUserCustomStatus("u0") {
		t.Fatal("expected lazy raw custom status to resolve after batched load")
	}
}

func BenchmarkUpdateUsersFromJSON200(b *testing.B) {
	c := New("", "", "", "", "")
	c.User = &model.User{
		Id:       "me-id",
		Username: "me",
		Timezone: model.StringMap{
			"useAutomaticTimezone": "true",
			"automaticTimezone":    "Australia/Sydney",
		},
	}

	var buf bytes.Buffer
	buf.WriteByte('[')

	for i := range 200 {
		if i > 0 {
			buf.WriteByte(',')
		}

		raw, err := json.Marshal(map[string]any{
			"id":       "u" + strconv.Itoa(i),
			"username": "user" + strconv.Itoa(i),
			"roles":    "system_user",
			"props":    map[string]string{"customStatus": `{"emoji":"palm_tree","text":"On vacation","duration":"dont_clear"}`},
			"timezone": map[string]string{
				"useAutomaticTimezone": "true",
				"automaticTimezone":    "Australia/Sydney",
			},
		})
		if err != nil {
			b.Fatal(err)
		}

		buf.Write(raw)
	}

	buf.WriteByte(']')

	data := buf.Bytes()

	_, err := c.updateUsersFromJSON(bytes.NewReader(data), nil)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_, err = c.updateUsersFromJSON(bytes.NewReader(data), nil)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func TestUpdateUserLockedZeroAllocWhenUnchanged(t *testing.T) {
	c := New("", "", "", "", "")
	tz := map[string]string{
		"useAutomaticTimezone": "true",
		"automaticTimezone":    "Australia/Sydney",
	}
	props := map[string]string{"customStatus": `{"text":"working"}`}

	c.Users.mu.Lock()
	first := c.updateUserLocked("u1", 1000, 0, "alice", "a@example.com", "Alice", "Smith", "ali", "eng", "system_user", props, tz, false, 2000)
	c.Users.mu.Unlock()

	if first == nil {
		t.Fatal("expected cached user")
	}

	// Re-applying identical fields (including equal timezone and props maps) must
	// return the existing pointer with zero heap allocations.
	sameTZ := map[string]string{
		"useAutomaticTimezone": "true",
		"automaticTimezone":    "Australia/Sydney",
	}
	sameProps := map[string]string{"customStatus": `{"text":"working"}`}

	var second *model.User

	allocs := testing.AllocsPerRun(50, func() {
		c.Users.mu.Lock()
		second = c.updateUserLocked("u1", 1000, 0, "alice", "a@example.com", "Alice", "Smith", "ali", "eng", "system_user", sameProps, sameTZ, false, 2000)
		c.Users.mu.Unlock()
	})

	if second != first {
		t.Fatalf("expected unchanged updateUserLocked to return same pointer")
	}

	if allocs != 0 {
		t.Fatalf("expected 0 allocs for unchanged updateUserLocked, got %v", allocs)
	}

	// Changing a timezone value must publish a new *model.User copy.
	newTZ := map[string]string{
		"useAutomaticTimezone": "true",
		"automaticTimezone":    "UTC",
	}

	c.Users.mu.Lock()
	updated := c.updateUserLocked("u1", 1000, 0, "alice", "a@example.com", "Alice", "Smith", "ali", "eng", "system_user", sameProps, newTZ, false, 2000)
	c.Users.mu.Unlock()

	if updated == first {
		t.Fatal("expected changed timezone to publish a new *model.User")
	}

	if updated.Timezone["automaticTimezone"] != "UTC" {
		t.Fatalf("expected updated timezone UTC, got %q", updated.Timezone["automaticTimezone"])
	}

	if first.Timezone["automaticTimezone"] != "Australia/Sydney" {
		t.Fatalf("previous snapshot must remain immutable, got %q", first.Timezone["automaticTimezone"])
	}
}

func TestUpdateUserLockedSentinelsAndPropsUpdate(t *testing.T) {
	c := New("", "", "", "", "")
	tz := map[string]string{"automaticTimezone": "Australia/Sydney"}
	props := map[string]string{"customStatus": `{"text":"working"}`}

	c.Users.mu.Lock()
	base := c.updateUserLocked("u1", 1000, 500, "alice", "a@example.com", "Alice", "Smith", "ali", "eng", "system_user", props, tz, false, 2000)
	c.Users.mu.Unlock()

	// Sentinel values (updateAt=0, deleteAt=-1, nil props/timezone, lower rawActivity)
	// must preserve cached fields with zero allocations.
	var kept *model.User

	allocs := testing.AllocsPerRun(50, func() {
		c.Users.mu.Lock()
		kept = c.updateUserLocked("u1", 0, -1, "alice", "a@example.com", "Alice", "Smith", "ali", "eng", "system_user", nil, nil, false, 1500)
		c.Users.mu.Unlock()
	})

	if kept != base || allocs != 0 {
		t.Fatalf("expected sentinel update to reuse cached pointer with 0 allocs, same=%v allocs=%v", kept == base, allocs)
	}

	if kept.UpdateAt != 1000 || kept.DeleteAt != 500 || kept.LastActivityAt != 2000 || kept.Props["customStatus"] != props["customStatus"] || kept.Timezone["automaticTimezone"] != "Australia/Sydney" {
		t.Fatalf("sentinel update unexpectedly altered cached fields: %+v", kept)
	}

	// Updating Props must publish a new snapshot without mutating the prior one.
	newProps := map[string]string{"customStatus": `{"text":"lunch"}`}

	c.Users.mu.Lock()
	afterProps := c.updateUserLocked("u1", 0, -1, "alice", "a@example.com", "Alice", "Smith", "ali", "eng", "system_user", newProps, nil, false, 0)
	c.Users.mu.Unlock()

	if afterProps == base {
		t.Fatal("expected changed props to publish a new *model.User")
	}

	if afterProps.Props["customStatus"] != `{"text":"lunch"}` || base.Props["customStatus"] != `{"text":"working"}` {
		t.Fatalf("props copy-on-write failed: base=%v updated=%v", base.Props, afterProps.Props)
	}
}
