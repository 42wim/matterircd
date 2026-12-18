package mastodon

import (
	"context"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/mattn/go-mastodon"
	"github.com/stretchr/testify/assert"
)

func TestMastodonLogoutIdempotentAndCancelsStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	evIn := make(chan mastodon.Event)
	unregistered := 0

	m := &Mastodon{
		ctx:         ctx,
		cancel:      cancel,
		eventChan:   make(chan *bridge.Event, 4),
		eventChanIn: evIn,
		unregisterReloadHook: func() {
			unregistered++
		},
	}
	m.connected.Store(true)

	done := make(chan struct{})

	go func() {
		defer close(done)

		m.handleMastodon()
	}()

	err := m.Logout(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	err = m.Logout(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	assert.False(t, m.Connected())
	assert.Equal(t, 1, unregistered)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("handleMastodon did not exit after Logout")
	}
}

func TestMastodonHandleUpdateAndCreateUser(t *testing.T) {
	evCh := make(chan *bridge.Event, 4)

	m := &Mastodon{
		eventChan:  evCh,
		serverHost: "mastodon.example",
	}

	// Empty content emits nothing.
	m.handleMastodonUpdate(&mastodon.UpdateEvent{
		Status: &mastodon.Status{
			Account: mastodon.Account{Username: "alice", Acct: "alice"},
			Content: "",
		},
	})
	assert.Empty(t, evCh)

	// Multiline HTML status strips HTML once and emits one event per line.
	m.handleMastodonUpdate(&mastodon.UpdateEvent{
		Status: &mastodon.Status{
			Account: mastodon.Account{
				Username:    "alice",
				Acct:        "alice@remote.example",
				DisplayName: "Alice",
				Bot:         true,
			},
			Content: "<p>Hello <b>world</b></p>\n<p>Second line</p>",
		},
	})

	if len(evCh) != 2 {
		t.Fatalf("expected 2 events, got %d", len(evCh))
	}

	ev1 := <-evCh
	cm1, ok := ev1.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "Hello world", cm1.Text)
	assert.Equal(t, "alice|remote.example", cm1.Sender.Nick)
	assert.Equal(t, "remote.example", cm1.Sender.Host)
	assert.Equal(t, "bot", cm1.Sender.Roles)

	ev2 := <-evCh
	cm2, ok := ev2.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "Second line", cm2.Text)

	// Local account uses cached serverHost without url.Parse.
	localUser := m.createUser(&mastodon.Account{Username: "bob", Acct: "bob"})
	assert.Equal(t, "bob", localUser.Nick)
	assert.Equal(t, "mastodon.example", localUser.Host)
}
