package slackclient

import (
	"sync"
	"testing"

	"github.com/slack-go/slack"
)

func TestGetCachedUserAndUserNameNoRecursiveRLock(t *testing.T) {
	c := &Client{
		users: map[string]slack.User{
			"U_DISPLAY": {
				ID:       "U_DISPLAY",
				Name:     "alice",
				RealName: "Alice Smith",
				Profile:  slack.UserProfile{DisplayName: "AliceD"},
			},
			"U_NAME": {
				ID:   "U_NAME",
				Name: "bob",
			},
		},
		info: &slack.Info{
			User: &slack.UserDetails{
				ID:   "U_ME",
				Name: "selfbot",
			},
		},
	}

	if got := c.UserName("U_DISPLAY"); got != "AliceD" {
		t.Fatalf("UserName(U_DISPLAY) = %q, want AliceD", got)
	}

	if got := c.UserName("U_NAME"); got != "bob" {
		t.Fatalf("UserName(U_NAME) = %q, want bob", got)
	}

	if got := c.UserName("U_ME"); got != "selfbot" {
		t.Fatalf("UserName(U_ME) = %q, want selfbot", got)
	}

	if got := c.UserName("B_UNKNOWN"); got != "" {
		t.Fatalf("UserName(B_UNKNOWN) = %q, want empty", got)
	}

	u := c.GetCachedUser("U_DISPLAY")
	if u == nil || u.Name != "alice" || u.RealName != "Alice Smith" {
		t.Fatalf("GetCachedUser(U_DISPLAY) = %#v, want alice", u)
	}

	// Mutating the returned copy must not affect the cached entry.
	u.Name = "mutated"
	if got := c.GetCachedUser("U_DISPLAY"); got == nil || got.Name != "alice" {
		t.Fatalf("GetCachedUser returned aliased entry: %#v", got)
	}

	if got := c.GetCachedUser("B_UNKNOWN"); got != nil {
		t.Fatalf("GetCachedUser(B_UNKNOWN) = %#v, want nil", got)
	}

	// Concurrent reads (missing IDs hitting the c.info fallback) alongside writer
	// locks must never deadlock under Go's sync.RWMutex.
	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			for range 200 {
				_ = c.UserName("B_BOT_MISS")
				_ = c.UserName("U_ME")
				_ = c.GetCachedUser("U_DISPLAY")
			}
		})
	}

	wg.Go(func() {
		for range 200 {
			c.Lock()
			c.users["U_TEMP"] = slack.User{ID: "U_TEMP", Name: "temp"}
			delete(c.users, "U_TEMP")
			c.Unlock()
		}
	})

	wg.Wait()
}

func TestGetCachedChannelName(t *testing.T) {
	c := &Client{
		channels: map[string]string{
			"C12345": "#noisy-alerts",
		},
	}

	if got := c.GetCachedChannelName("C12345"); got != "#noisy-alerts" {
		t.Fatalf("GetCachedChannelName(C12345) = %q, want #noisy-alerts", got)
	}

	if got := c.GetCachedChannelName("c12345"); got != "#noisy-alerts" {
		t.Fatalf("GetCachedChannelName(c12345) = %q, want #noisy-alerts", got)
	}

	if got := c.GetCachedChannelName("C99999"); got != "" {
		t.Fatalf("GetCachedChannelName(C99999) = %q, want empty", got)
	}

	if got := c.GetCachedChannelName(""); got != "" {
		t.Fatalf("GetCachedChannelName('') = %q, want empty", got)
	}
}
