package mastodon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/mattn/go-mastodon"
	logger "github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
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
	case ev := <-m.eventChan:
		assert.Equal(t, "logout", ev.Type)

		_, ok := ev.Data.(*bridge.LogoutEvent)
		assert.True(t, ok)
	default:
		t.Fatal("expected LogoutEvent to be emitted")
	}

	assert.Empty(t, m.eventChan)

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
	assert.Equal(t, "alice@remote.example", cm1.Sender.User)
	assert.Equal(t, "alice", cm1.Sender.Ident)
	assert.Equal(t, "Alice", cm1.Sender.Real)
	assert.Equal(t, "remote.example", cm1.Sender.Host)
	assert.Equal(t, "bot", cm1.Sender.Roles)

	ev2 := <-evCh
	cm2, ok := ev2.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "Second line", cm2.Text)

	// Local account uses cached serverHost without url.Parse and falls back to username for blank Real.
	localUser := m.createUser(&mastodon.Account{Username: "bob", Acct: "bob", DisplayName: "   "})
	assert.Equal(t, "bob", localUser.Nick)
	assert.Equal(t, "bob@mastodon.example", localUser.User)
	assert.Equal(t, "bob", localUser.Ident)
	assert.Equal(t, "bob", localUser.Real)
	assert.Equal(t, "mastodon.example", localUser.Host)

	// GetMe fallback carries serverHost before m.me is populated.
	fallbackMe := m.GetMe()
	assert.Equal(t, "me", fallbackMe.User)
	assert.Equal(t, "mastodon.example", fallbackMe.Host)

	// Self uses qualified username@instance as canonical User, username as Ident, and DisplayName as Real.
	m.me = &mastodon.Account{
		Username:    "testuser",
		Acct:        "testuser",
		DisplayName: "Test User",
		Avatar:      "https://mastodon.example/avatar.png",
	}

	me := m.GetMe()
	assert.Equal(t, "testuser@mastodon.example", me.User)
	assert.Equal(t, "testuser", me.Ident)
	assert.Equal(t, "Test User", me.Real)
	assert.Equal(t, "mastodon.example", me.Host)
	assert.Equal(t, "https://mastodon.example/avatar.png", me.Photo)

	gotSelf := m.GetUser(context.Background(), "testuser@mastodon.example")
	assert.NotNil(t, gotSelf)
	assert.Equal(t, "testuser@mastodon.example", gotSelf.User)
	assert.Equal(t, "testuser", gotSelf.Ident)
	assert.Equal(t, "mastodon.example", gotSelf.Host)

	// Federated user sharing the same username must not match self in GetUser.
	assert.Nil(t, m.GetUser(context.Background(), "testuser@remote.example"))
	assert.Nil(t, m.GetUser(context.Background(), "testuser"))
}

func TestMastodonLogoutDrainsUnbufferedStreamSender(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	evIn := make(chan mastodon.Event)
	producerDone := make(chan struct{})

	// Simulate go-mastodon's streaming goroutine blocking on q <- &ErrorEvent{err}
	// after ctx cancellation before closing resp.Body and q.
	go func() {
		defer close(producerDone)
		defer close(evIn)

		<-ctx.Done()

		evIn <- &mastodon.ErrorEvent{Err: ctx.Err()}
	}()

	m := &Mastodon{
		ctx:          ctx,
		cancel:       cancel,
		eventChan:    make(chan *bridge.Event, 4),
		eventChanIn:  evIn,
		drainTimeout: 2 * time.Second,
	}
	m.connected.Store(true)

	loopDone := make(chan struct{})

	go func() {
		defer close(loopDone)

		m.handleMastodon()
	}()

	err := m.Logout(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-loopDone:
	case <-time.After(time.Second):
		t.Fatal("handleMastodon did not exit after Logout")
	}

	select {
	case <-producerDone:
	case <-time.After(time.Second):
		t.Fatal("streaming producer goroutine remained blocked on unbuffered eventChanIn")
	}
}

func TestMastodonHandleStreamErrorAuthExpiredAndBackoff(t *testing.T) {
	t.Run("auth expired cancels stream and wraps ErrAuthExpired", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		evIn := make(chan mastodon.Event, 2)
		errCh := make(chan error, 1)

		m := &Mastodon{
			ctx:            ctx,
			cancel:         cancel,
			eventChan:      make(chan *bridge.Event, 4),
			eventChanIn:    evIn,
			initialBackoff: 5 * time.Millisecond,
			maxBackoff:     20 * time.Millisecond,
			onWsError: func(err error) {
				errCh <- err
			},
		}
		m.connected.Store(true)

		done := make(chan struct{})

		go func() {
			defer close(done)

			m.handleMastodon()
		}()

		evIn <- &mastodon.ErrorEvent{Err: &mastodon.APIError{StatusCode: http.StatusUnauthorized, Message: "invalid token"}}

		close(evIn)

		select {
		case gotErr := <-errCh:
			if !errors.Is(gotErr, bridge.ErrAuthExpired) {
				t.Fatalf("expected ErrAuthExpired, got %v", gotErr)
			}
		case <-time.After(time.Second):
			t.Fatal("expected auth expired callback")
		}

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("handleMastodon did not stop on auth expiry")
		}

		assert.False(t, m.Connected())
		assert.Error(t, ctx.Err())
	})

	t.Run("transient error backs off and notifies reconnect on next event", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		evIn := make(chan mastodon.Event)
		wsErrs := make(chan error, 4)

		var reconnects atomic.Int32

		m := &Mastodon{
			ctx:            ctx,
			cancel:         cancel,
			eventChan:      make(chan *bridge.Event, 4),
			eventChanIn:    evIn,
			initialBackoff: 20 * time.Millisecond,
			maxBackoff:     40 * time.Millisecond,
			onConnect: func() {
				reconnects.Add(1)
			},
			onWsError: func(err error) {
				wsErrs <- err
			},
		}
		m.connected.Store(true)

		done := make(chan struct{})

		go func() {
			defer close(done)

			m.handleMastodon()
		}()

		start := time.Now()

		evIn <- &mastodon.ErrorEvent{Err: errors.New("temporary EOF")}

		evIn <- &mastodon.ErrorEvent{Err: errors.New("temporary EOF 2")}

		assert.GreaterOrEqual(t, time.Since(start), 15*time.Millisecond)
		assert.False(t, m.Connected())
		assert.Len(t, wsErrs, 1)

		evIn <- &mastodon.UpdateEvent{
			Status: &mastodon.Status{
				Account: mastodon.Account{Username: "alice", Acct: "alice"},
				Content: "<p>back online</p>",
			},
		}

		close(evIn)

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("handleMastodon did not exit after channel close")
		}

		assert.True(t, m.Connected())
		assert.Eventually(t, func() bool {
			return reconnects.Load() == 1
		}, time.Second, 5*time.Millisecond)
	})
}

func TestMastodonLoginVerifiesCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/accounts/verify_credentials" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"The access token is invalid"}`))

			return
		}

		http.NotFound(w, r)
	}))
	defer srv.Close()

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")
	cfgContent := fmt.Sprintf("[mastodon]\nDefaultServer = %q\nAccessToken = \"bad-token\"\n", srv.URL)

	err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	_, err = New(t.Context(), cfg, bridge.Credentials{}, make(chan *bridge.Event, 4), nil)
	assert.ErrorIs(t, err, bridge.ErrAuthExpired)
}

func TestMastodonNewRespectsCallerContextCancellation(t *testing.T) {
	reqEntered := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/accounts/verify_credentials" {
			select {
			case reqEntered <- struct{}{}:
			default:
			}

			<-r.Context().Done()

			return
		}

		http.NotFound(w, r)
	}))
	defer srv.Close()

	cfg := newMastodonTestConfig(t, srv.URL)
	ctx, cancel := context.WithCancel(t.Context())

	errCh := make(chan error, 1)

	go func() {
		_, err := New(ctx, cfg, bridge.Credentials{}, make(chan *bridge.Event, 4), nil)
		errCh <- err
	}()

	select {
	case <-reqEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for verify_credentials request")
	}

	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("New did not abort promptly when caller context was canceled")
	}
}

func TestMastodonStatusFormattingBoostMediaCWAndHTML(t *testing.T) {
	assert.Equal(t, "First\nSecond", stripHTMLTags("<p>First</p><p>Second</p>"))
	assert.Equal(t, "Line 1\nLine 2", stripHTMLTags("<p>Line 1<br/>Line 2</p>"))

	evCh := make(chan *bridge.Event, 8)
	m := &Mastodon{
		eventChan:  evCh,
		serverHost: "mastodon.example",
	}

	// Boost with CW, multi-paragraph body, and media attachment.
	m.handleMastodonUpdate(&mastodon.UpdateEvent{
		Status: &mastodon.Status{
			Account: mastodon.Account{Username: "booster", Acct: "booster"},
			Content: "",
			Reblog: &mastodon.Status{
				Account:     mastodon.Account{Username: "bob", Acct: "bob@remote.example"},
				SpoilerText: "food pic",
				Content:     "<p>First</p><p>Second</p>",
				MediaAttachments: []mastodon.Attachment{
					{
						Type:        "image",
						URL:         "https://cdn.example/ramen.jpg",
						Description: "Bowl of\nramen",
					},
				},
			},
		},
	})

	var got []string

	for len(evCh) > 0 {
		ev := <-evCh
		cm, ok := ev.Data.(*bridge.ChannelMessageEvent)
		assert.True(t, ok)
		assert.Equal(t, "booster", cm.Sender.Nick)
		got = append(got, cm.Text)
	}

	assert.Equal(t, []string{
		"RT @bob@remote.example: [CW: food pic]",
		"First",
		"Second",
		"[image: Bowl of ramen] https://cdn.example/ramen.jpg",
	}, got)

	// Media-only post with empty Content still emits attachment URL.
	m.handleMastodonUpdate(&mastodon.UpdateEvent{
		Status: &mastodon.Status{
			Account: mastodon.Account{Username: "alice", Acct: "alice"},
			Content: "",
			MediaAttachments: []mastodon.Attachment{
				{Type: "video", RemoteURL: "https://cdn.example/clip.mp4"},
			},
		},
	})

	assert.Len(t, evCh, 1)
	ev := <-evCh
	cm, ok := ev.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "[video] https://cdn.example/clip.mp4", cm.Text)

	// Media attachments with Original Width/Height include formatted dimensions.
	dimStatus := &mastodon.Status{
		Account: mastodon.Account{Username: "alice", Acct: "alice"},
		MediaAttachments: []mastodon.Attachment{
			{
				Type:        "image",
				URL:         "https://cdn.example/ramen.jpg",
				Description: "Bowl of ramen",
				Meta: mastodon.AttachmentMeta{
					Original: mastodon.AttachmentSize{Width: 1536, Height: 2040},
				},
			},
			{
				Type: "video",
				URL:  "https://cdn.example/clip.mp4",
				Meta: mastodon.AttachmentMeta{
					Original: mastodon.AttachmentSize{Width: 1920, Height: 1080},
				},
			},
		},
	}

	assert.Equal(t, []string{
		"[image: Bowl of ramen, 1536x2040] https://cdn.example/ramen.jpg",
		"[video: 1920x1080] https://cdn.example/clip.mp4",
	}, formatMastodonStatus(dimStatus, false))

	assert.Equal(t, []string{
		"[image: Bowl of ramen, 1536×2040] https://cdn.example/ramen.jpg",
		"[video: 1920×1080] https://cdn.example/clip.mp4",
	}, formatMastodonStatus(dimStatus, true))
}

func TestMastodonPing(t *testing.T) {
	var fail atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/accounts/verify_credentials" {
			http.NotFound(w, r)

			return
		}

		if fail.Load() {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","username":"alice","acct":"alice"}`))
	}))
	defer srv.Close()

	// Nil client fails fast.
	m := &Mastodon{}

	err := m.Ping(t.Context())
	if err == nil {
		t.Fatal("expected error for nil Mastodon client")
	}

	sessionCtx, sessionCancel := context.WithCancel(t.Context())
	m.ctx = sessionCtx
	m.mc = mastodon.NewClient(&mastodon.Config{
		Server:      srv.URL,
		AccessToken: "tok",
	})

	// Active session still probes HTTP REST even while streaming is temporarily reconnecting.
	err = m.Ping(t.Context())
	if err != nil {
		t.Fatalf("Ping during stream reconnect failed: %v", err)
	}

	// Connected client performs live verify_credentials round-trip.
	m.connected.Store(true)

	err = m.Ping(t.Context())
	if err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	fail.Store(true)

	err = m.Ping(t.Context())
	if err == nil {
		t.Fatal("expected error on HTTP 401")
	}

	fail.Store(false)

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	err = m.Ping(canceledCtx)
	if err == nil {
		t.Fatal("expected error on canceled context")
	}

	// Logged-out session (canceled m.ctx) fails fast.
	sessionCancel()

	err = m.Ping(t.Context())
	if err == nil {
		t.Fatal("expected error for logged-out Mastodon bridge")
	}
}

func TestMastodonLogExcludeUsers(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[mastodon]\nLogExcludeUsers = [\"noisy-bot\", \"bot@remote.example\"]\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	evCh := make(chan *bridge.Event, 4)
	m := &Mastodon{
		cfg:        cfg,
		eventChan:  evCh,
		serverHost: "mastodon.example",
	}

	prevOut := logger.StandardLogger().Out
	prevLevel := logger.GetLevel()

	var logBuf bytes.Buffer

	logger.SetOutput(&logBuf)
	logger.SetLevel(logger.TraceLevel)
	t.Cleanup(func() {
		logger.SetOutput(prevOut)
		logger.SetLevel(prevLevel)
	})

	excludedEv := &mastodon.UpdateEvent{
		Status: &mastodon.Status{
			Account: mastodon.Account{ID: "99", Username: "noisy-bot", Acct: "noisy-bot"},
			Content: "<p>noisy toot</p>",
		},
	}
	assert.True(t, m.isLogExcludedEvent(excludedEv))
	m.handleMastodonUpdate(excludedEv)
	assert.Empty(t, logBuf.String())
	assert.Len(t, evCh, 1)
	<-evCh

	remoteExcluded := &mastodon.NotificationEvent{
		Notification: &mastodon.Notification{
			Account: mastodon.Account{ID: "100", Username: "bot", Acct: "bot@remote.example"},
		},
	}
	assert.True(t, m.isLogExcludedEvent(remoteExcluded))
	m.handleMastodonNotification(remoteExcluded)
	assert.Empty(t, logBuf.String())

	normalEv := &mastodon.UpdateEvent{
		Status: &mastodon.Status{
			Account: mastodon.Account{ID: "101", Username: "alice", Acct: "alice"},
			Content: "<p>hello mastodon</p>",
		},
	}
	assert.False(t, m.isLogExcludedEvent(normalEv))
	m.handleMastodonUpdate(normalEv)
	assert.Contains(t, logBuf.String(), "handleMastodonUpdate")
	assert.Len(t, evCh, 1)
}

func TestMastodonLogExcludeChannels(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[mastodon]\nLogExcludeChannels = [\"#mastodon\"]\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	evCh := make(chan *bridge.Event, 4)
	m := &Mastodon{
		cfg:        cfg,
		eventChan:  evCh,
		serverHost: "mastodon.example",
	}

	prevOut := logger.StandardLogger().Out
	prevLevel := logger.GetLevel()

	var logBuf bytes.Buffer

	logger.SetOutput(&logBuf)
	logger.SetLevel(logger.TraceLevel)
	t.Cleanup(func() {
		logger.SetOutput(prevOut)
		logger.SetLevel(prevLevel)
	})

	updateEv := &mastodon.UpdateEvent{
		Status: &mastodon.Status{
			Account: mastodon.Account{ID: "1", Username: "alice", Acct: "alice"},
			Content: "<p>timeline toot</p>",
		},
	}
	assert.True(t, m.isLogExcludedEvent(updateEv))
	m.handleMastodonUpdate(updateEv)
	assert.Empty(t, logBuf.String())
	assert.Len(t, evCh, 1)

	notifEv := &mastodon.NotificationEvent{
		Notification: &mastodon.Notification{
			Account: mastodon.Account{ID: "1", Username: "alice", Acct: "alice"},
		},
	}
	assert.False(t, m.isLogExcludedEvent(notifEv))
	m.handleMastodonNotification(notifEv)
	assert.Contains(t, logBuf.String(), "handleMastodonNotification")
}

func TestMastodonLogExcludeFederatedAndAdditionalEvents(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[mastodon]\nLogExcludeUsers = [\"bot|remote.example\", \"local-bot@mastodon.example\", \"local-only\"]\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	m := &Mastodon{
		cfg:        cfg,
		serverHost: "mastodon.example",
	}

	prevOut := logger.StandardLogger().Out
	prevLevel := logger.GetLevel()

	var logBuf bytes.Buffer

	logger.SetOutput(&logBuf)
	logger.SetLevel(logger.TraceLevel)
	t.Cleanup(func() {
		logger.SetOutput(prevOut)
		logger.SetLevel(prevLevel)
	})

	// Remote IRC nick ("bot|remote.example") and local qualified ("local-bot@mastodon.example") match.
	assert.True(t, m.isLogExcludedAccount(&mastodon.Account{ID: "1", Username: "bot", Acct: "bot@remote.example"}))
	assert.True(t, m.isLogExcludedAccount(&mastodon.Account{ID: "2", Username: "local-bot", Acct: "local-bot"}))

	// Local bare username ("local-only") matches local account, NOT unrelated remote account with same localpart.
	assert.True(t, m.isLogExcludedAccount(&mastodon.Account{ID: "3", Username: "local-only", Acct: "local-only"}))
	assert.False(t, m.isLogExcludedAccount(&mastodon.Account{ID: "4", Username: "local-only", Acct: "local-only@other.example"}))

	// UpdateEditEvent and ConversationEvent are suppressed by traceMastodonEvent.
	editEv := &mastodon.UpdateEditEvent{
		Status: &mastodon.Status{
			Account: mastodon.Account{ID: "1", Username: "bot", Acct: "bot@remote.example"},
		},
	}
	convEv := &mastodon.ConversationEvent{
		Conversation: &mastodon.Conversation{
			LastStatus: &mastodon.Status{
				Account: mastodon.Account{ID: "2", Username: "local-bot", Acct: "local-bot"},
			},
		},
	}
	convAcctEv := &mastodon.ConversationEvent{
		Conversation: &mastodon.Conversation{
			Accounts: []*mastodon.Account{
				{ID: "3", Username: "local-only", Acct: "local-only"},
			},
		},
	}

	m.traceMastodonEvent(editEv)
	m.traceMastodonEvent(convEv)
	m.traceMastodonEvent(convAcctEv)
	assert.Empty(t, logBuf.String())

	// Non-excluded UpdateEditEvent logs normally.
	normalEdit := &mastodon.UpdateEditEvent{
		Status: &mastodon.Status{
			Account: mastodon.Account{ID: "5", Username: "alice", Acct: "alice"},
		},
	}
	m.traceMastodonEvent(normalEdit)
	assert.Contains(t, logBuf.String(), "handleMastodon")

	// Typed-nil event pointers must not panic.
	for _, ev := range []mastodon.Event{
		(*mastodon.UpdateEvent)(nil),
		(*mastodon.UpdateEditEvent)(nil),
		(*mastodon.NotificationEvent)(nil),
		(*mastodon.ConversationEvent)(nil),
	} {
		assert.False(t, m.isLogExcludedEvent(ev))
	}
}
