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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/mattn/go-mastodon"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func captureMastodonLogs(t *testing.T, level logrus.Level) *bytes.Buffer {
	t.Helper()

	ourlog := getMastodonLogger().Logger
	prevOut := ourlog.Out
	prevLevel := ourlog.GetLevel()

	var logBuf bytes.Buffer

	ourlog.SetOutput(&logBuf)
	ourlog.SetLevel(level)
	t.Cleanup(func() {
		ourlog.SetOutput(prevOut)
		ourlog.SetLevel(prevLevel)
	})

	return &logBuf
}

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

	// Multiline HTML status strips HTML once and emits a single multiline event with MessageID and CreateAt.
	createdAt := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	m.handleMastodonUpdate(&mastodon.UpdateEvent{
		Status: &mastodon.Status{
			ID:        "123456789",
			CreatedAt: createdAt,
			Account: mastodon.Account{
				Username:    "alice",
				Acct:        "alice@remote.example",
				DisplayName: "Alice",
				Bot:         true,
			},
			Content: "<p>Hello <b>world</b></p>\n<p>Second line</p>",
		},
	})

	if len(evCh) != 1 {
		t.Fatalf("expected 1 single multiline event, got %d", len(evCh))
	}

	ev1 := <-evCh
	cm1, ok := ev1.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "Hello world\nSecond line", cm1.Text)
	assert.Equal(t, "123456789", cm1.MessageID)
	assert.Equal(t, createdAt.UnixMilli(), cm1.CreateAt)
	assert.Equal(t, "alice|remote.example", cm1.Sender.Nick)
	assert.Equal(t, "alice@remote.example", cm1.Sender.User)
	assert.Equal(t, "alice", cm1.Sender.Ident)
	assert.Equal(t, "Alice", cm1.Sender.Real)
	assert.Equal(t, "remote.example", cm1.Sender.Host)
	assert.Equal(t, "bot", cm1.Sender.Roles)
	assert.False(t, cm1.Sender.Me)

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

	assert.Len(t, evCh, 1)

	evBoost := <-evCh
	cmBoost, ok := evBoost.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "booster", cmBoost.Sender.Nick)
	assert.Equal(t, strings.Join([]string{
		"RT @bob@remote.example: [CW: food pic]",
		"First",
		"Second",
		"[image: Bowl of ramen] https://cdn.example/ramen.jpg",
	}, "\n"), cmBoost.Text)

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

	logBuf := captureMastodonLogs(t, logrus.TraceLevel)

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

	logBuf := captureMastodonLogs(t, logrus.TraceLevel)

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

	logBuf := captureMastodonLogs(t, logrus.TraceLevel)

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

func mustStatusUser(t *testing.T, m *Mastodon, userID string) string {
	t.Helper()

	st, err := m.StatusUser(t.Context(), userID)
	if err != nil {
		t.Fatal(err)
	}

	return st
}

func TestMastodonWhoisParityAndCaching(t *testing.T) {
	// Nil/empty guards on zero-value bridge.
	zero := &Mastodon{}
	assert.Nil(t, zero.GetUser(t.Context(), "alice@mastodon.example"))
	assert.Equal(t, bridge.UserDetails{}, zero.UserDetails(t.Context(), ""))
	assert.Equal(t, bridge.UserDetails{}, zero.UserDetails(t.Context(), "alice@mastodon.example"))
	assert.Empty(t, mustStatusUser(t, zero, ""))
	assert.True(t, zero.IsOnline("bio: anything"))

	var (
		verifyCalls atomic.Int32
		acctCalls   atomic.Int32
		lookupCalls atomic.Int32
		clearBio    atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api/v1/accounts/verify_credentials":
			verifyCalls.Add(1)

			_, _ = w.Write([]byte(`{"id":"1","username":"me","acct":"me","display_name":"My Self","url":"https://mastodon.example/@me","avatar":"https://cdn.example/me.png","note":"<p>Self &amp; bio</p>"}`))
		case "/api/v1/accounts/42":
			acctCalls.Add(1)

			note := `<p>Go dev &amp; IRC fan</p><p>Melbourne</p>`
			if clearBio.Load() {
				note = ""
			}

			_, _ = fmt.Fprintf(w, `{"id":"42","username":"alice","acct":"alice@remote.example","display_name":"Alice","url":"https://remote.example/@alice","avatar":"https://cdn.example/alice.png","note":%q}`, note)
		case "/api/v1/accounts/lookup":
			lookupCalls.Add(1)

			switch r.URL.Query().Get("acct") {
			case "newsbot@bots.example":
				_, _ = w.Write([]byte(`{"id":"99","username":"newsbot","acct":"newsbot@bots.example","display_name":"News Bot","url":"https://bots.example/@newsbot","avatar_static":"https://cdn.example/bot.png","bot":true,"note":"<p>Automated updates</p>"}`))
			default:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"Record not found"}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	evCh := make(chan *bridge.Event, 8)
	m := &Mastodon{
		ctx:        t.Context(),
		eventChan:  evCh,
		serverHost: "mastodon.example",
		me:         &mastodon.Account{ID: "1", Username: "me", Acct: "me"},
		mc:         mastodon.NewClient(&mastodon.Config{Server: srv.URL, AccessToken: "tok"}),
	}

	// Timeline update caches account so GetUser returns non-nil UserInfo (enabling CmdWhois -> UserDetails).
	m.handleMastodonUpdate(&mastodon.UpdateEvent{
		Status: &mastodon.Status{
			Account: mastodon.Account{
				ID:          "42",
				Username:    "alice",
				Acct:        "alice@remote.example",
				DisplayName: "Alice",
				Avatar:      "https://cdn.example/old-alice.png",
			},
			Content: "<p>hello</p>",
		},
	})
	<-evCh

	cachedUser := m.GetUser(t.Context(), "alice@remote.example")
	if cachedUser == nil || cachedUser.Nick != "alice|remote.example" || cachedUser.Me {
		t.Fatalf("expected cached timeline user, got %+v", cachedUser)
	}

	selfUser := m.GetUser(t.Context(), "me@mastodon.example")
	if selfUser == nil || !selfUser.Me || selfUser.Ghost {
		t.Fatalf("expected self user, got %+v", selfUser)
	}

	// Self WHOIS refreshes via GetAccountCurrentUser and caches for 5m across UserDetails + StatusUser.
	assert.Equal(t, bridge.UserDetails{
		Photo:     "https://cdn.example/me.png",
		Directory: "https://mastodon.example/@me",
	}, m.UserDetails(t.Context(), "me@mastodon.example"))

	assert.Equal(t, "bio: Self & bio", mustStatusUser(t, m, "me@mastodon.example"))
	assert.Equal(t, int32(1), verifyCalls.Load())

	// Timeline user WHOIS refreshes via GetAccount (by cached ID), caches across UserDetails + StatusUser.
	assert.Equal(t, bridge.UserDetails{
		Photo:     "https://cdn.example/alice.png",
		Directory: "https://remote.example/@alice",
	}, m.UserDetails(t.Context(), "alice@remote.example"))

	st := mustStatusUser(t, m, "alice@remote.example")
	assert.Equal(t, "bio: Go dev & IRC fan Melbourne", st)
	assert.True(t, m.IsOnline(st))
	assert.Equal(t, int32(1), acctCalls.Load())

	// After TTL expiry, cleared Note returns empty status.
	clearBio.Store(true)
	m.whoisMu.Lock()
	m.accountCacheUntil["alice@remote.example"] = time.Now().Add(-time.Second)
	m.whoisMu.Unlock()

	assert.Empty(t, mustStatusUser(t, m, "alice@remote.example"))
	assert.Equal(t, int32(2), acctCalls.Load())

	// Uncached bot falls back to AccountLookup, sets IsBot=true, keeps Photo, and omits Directory.
	assert.Equal(t, bridge.UserDetails{
		Photo: "https://cdn.example/bot.png",
		IsBot: true,
	}, m.UserDetails(t.Context(), "newsbot@bots.example"))
	assert.Equal(t, int32(1), lookupCalls.Load())

	// 404 is negative-cached for 5m.
	assert.Equal(t, bridge.UserDetails{}, m.UserDetails(t.Context(), "missing@remote.example"))
	assert.Equal(t, bridge.UserDetails{}, m.UserDetails(t.Context(), "missing@remote.example"))
	assert.Equal(t, int32(2), lookupCalls.Load())
}

func TestMastodonWhoisSingleflightCancelCooldownAndEviction(t *testing.T) {
	var (
		calls   atomic.Int32
		gate    = make(chan struct{})
		entered = make(chan struct{}, 4)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("acct") {
		case "flaky@remote.example":
			n := calls.Add(1)
			if n == 1 {
				entered <- struct{}{}

				select {
				case <-gate:
				case <-r.Context().Done():
					return
				}
			}

			w.WriteHeader(http.StatusInternalServerError)
		case "cancel@remote.example":
			n := calls.Add(1)
			if n == 1 {
				entered <- struct{}{}

				<-r.Context().Done()

				return
			}

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"7","username":"cancel","acct":"cancel@remote.example","avatar":"https://cdn.example/ok.png","note":"<p>Recovered</p>"}`))
		}
	}))
	defer srv.Close()

	sessionCtx, cancelSession := context.WithCancel(t.Context())
	m := &Mastodon{
		ctx:        sessionCtx,
		serverHost: "mastodon.example",
		mc:         mastodon.NewClient(&mastodon.Config{Server: srv.URL, AccessToken: "tok"}),
	}
	m.cacheAccount(&mastodon.Account{
		Username: "flaky",
		Acct:     "flaky@remote.example",
		Avatar:   "https://cdn.example/cached.png",
	})

	// 1. Singleflight deduplicates concurrent fetches on transient 500 error and applies 30s cooldown.
	var wg sync.WaitGroup

	details := make([]bridge.UserDetails, 4)
	for i := range details {
		wg.Go(func() {
			details[i] = m.UserDetails(t.Context(), "flaky@remote.example")
		})
	}

	<-entered
	close(gate)
	wg.Wait()

	assert.Equal(t, int32(1), calls.Load())

	for _, d := range details {
		assert.Equal(t, "https://cdn.example/cached.png", d.Photo)
	}

	_ = m.UserDetails(t.Context(), "flaky@remote.example")
	assert.Equal(t, int32(1), calls.Load())

	// 2. Leader cancel lets concurrent waiter retry and succeed.
	calls.Store(0)

	leaderCtx, cancelLeader := context.WithCancel(t.Context())
	leaderDone := make(chan bridge.UserDetails, 1)

	go func() {
		leaderDone <- m.UserDetails(leaderCtx, "cancel@remote.example")
	}()

	<-entered

	waiterDone := make(chan bridge.UserDetails, 1)

	go func() {
		waiterDone <- m.UserDetails(t.Context(), "cancel@remote.example")
	}()

	time.Sleep(10 * time.Millisecond)
	cancelLeader()
	<-leaderDone

	assert.Equal(t, bridge.UserDetails{Photo: "https://cdn.example/ok.png"}, <-waiterDone)
	assert.Equal(t, int32(2), calls.Load())

	// 3. Session context cancellation skips network fetches and does not stamp cooldown.
	cancelSession()
	assert.Equal(t, bridge.UserDetails{Photo: "https://cdn.example/cached.png"}, m.UserDetails(t.Context(), "flaky@remote.example"))
	assert.Equal(t, int32(2), calls.Load())

	// 4. Bounded eviction at maxAccountCacheEntries cleans expired entries and caps growth.
	now := time.Now()

	m.whoisMu.Lock()
	m.accountCacheUntil = make(map[string]time.Time, maxAccountCacheEntries)

	for i := range maxAccountCacheEntries - 1 {
		m.accountCacheUntil[fmt.Sprintf("fresh-%d@example", i)] = now.Add(time.Minute)
	}

	m.accountCacheUntil["expired@example"] = now.Add(-time.Second)

	m.stampAccountCacheUntilLocked("new@example", now, now.Add(time.Minute))
	_, hasExpired := m.accountCacheUntil["expired@example"]
	_, hasNew := m.accountCacheUntil["new@example"]

	m.stampAccountCacheUntilLocked("overcap@example", now, now.Add(time.Minute))
	_, hasOverCap := m.accountCacheUntil["overcap@example"]
	total := len(m.accountCacheUntil)
	m.whoisMu.Unlock()

	assert.False(t, hasExpired)
	assert.True(t, hasNew)
	assert.False(t, hasOverCap)
	assert.Equal(t, maxAccountCacheEntries, total)
}

func TestMastodonWhoisBioTruncationGonePreCancelLRUEvictAndLogExclude(t *testing.T) {
	// 1. Long multi-byte UTF-8 bio truncates cleanly at maxMastodonBioRunes with "...".
	longBio := "<p>" + strings.Repeat("🌊", maxMastodonBioRunes+25) + "</p>"
	formatted := formatMastodonBio(longBio)
	assert.True(t, utf8.ValidString(formatted))
	assert.Equal(t, "bio: "+strings.Repeat("🌊", maxMastodonBioRunes)+"...", formatted)

	// 2. HTTP 410 Gone negative caching, pre-canceled ctx, and LogExcludeUsers suppression.
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[mastodon]\nLogExcludeUsers = [\"secret@remote.example\"]\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-whois-exclude", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	var lookupCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lookupCalls.Add(1)

		switch r.URL.Query().Get("acct") {
		case "gone@remote.example":
			w.WriteHeader(http.StatusGone)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	logBuf := captureMastodonLogs(t, logrus.DebugLevel)

	m := &Mastodon{
		ctx:        t.Context(),
		cfg:        cfg,
		serverHost: "mastodon.example",
		mc:         mastodon.NewClient(&mastodon.Config{Server: srv.URL, AccessToken: "tok"}),
	}
	m.cacheAccount(&mastodon.Account{
		Username: "precancel",
		Acct:     "precancel@remote.example",
		Avatar:   "https://cdn.example/pre.png",
	})

	// Pre-canceled context returns cached fallback with 0 HTTP calls.
	preCanceled, cancelPre := context.WithCancel(t.Context())
	cancelPre()

	assert.Equal(t, bridge.UserDetails{Photo: "https://cdn.example/pre.png"}, m.UserDetails(preCanceled, "precancel@remote.example"))
	assert.Equal(t, int32(0), lookupCalls.Load())

	// HTTP 410 Gone is negative-cached across repeated lookups.
	assert.Equal(t, bridge.UserDetails{}, m.UserDetails(t.Context(), "gone@remote.example"))
	assert.Equal(t, bridge.UserDetails{}, m.UserDetails(t.Context(), "gone@remote.example"))
	assert.Equal(t, int32(1), lookupCalls.Load())

	// Excluded user's WHOIS lookup failure does not emit debug log.
	logBuf.Reset()

	_ = m.UserDetails(t.Context(), "secret@remote.example")
	assert.NotContains(t, logBuf.String(), "secret@remote.example")

	// 3. Evicting an account from the LRU clears its accountCacheUntil timestamp so future WHOIS refetches.
	m.storeFetchedAccount("first@remote.example", &mastodon.Account{Username: "first", Acct: "first@remote.example"})

	for i := range maxAccountCacheEntries {
		m.cacheAccount(&mastodon.Account{
			Username: fmt.Sprintf("u%d", i),
			Acct:     fmt.Sprintf("u%d@remote.example", i),
		})
	}

	m.whoisMu.Lock()
	_, stillStamped := m.accountCacheUntil["first@remote.example"]
	m.whoisMu.Unlock()

	assert.False(t, stillStamped)
}

func TestMastodonUpdateEditEvent(t *testing.T) {
	createdAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	editedAt := createdAt.Add(3 * time.Minute)

	for _, tc := range []struct {
		name       string
		unicode    bool
		wantSuffix string
	}{
		{name: "unicode enabled", unicode: true, wantSuffix: " \x1d(✏️edited)\x1d"},
		{name: "unicode disabled", unicode: false, wantSuffix: " \x1d(edited)\x1d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

			err := os.WriteFile(cfgPath, fmt.Appendf(nil, "[mastodon]\nUnicode = %t\n", tc.unicode), 0o600)
			if err != nil {
				t.Fatal(err)
			}

			cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-edit", pflag.ContinueOnError))
			if err != nil {
				t.Fatal(err)
			}

			evCh := make(chan *bridge.Event, 4)

			m := &Mastodon{
				ctx:        t.Context(),
				cfg:        cfg,
				eventChan:  evCh,
				serverHost: "mastodon.example",
				me:         &mastodon.Account{ID: "1", Username: "me", Acct: "me"},
			}

			// 1. Peer status edit emits post_edited with SuffixEdited and EditedAt timestamp.
			m.dispatchMastodonEvent(&mastodon.UpdateEditEvent{
				Status: &mastodon.Status{
					ID:          "st-1",
					SpoilerText: "update",
					Content:     "<p>fixed typo</p>",
					CreatedAt:   createdAt,
					EditedAt:    editedAt,
					Account:     mastodon.Account{ID: "2", Username: "alice", Acct: "alice"},
				},
			})

			ev := <-evCh

			chEv, ok := ev.Data.(*bridge.ChannelMessageEvent)
			if !ok {
				t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
			}

			assert.Equal(t, "post_edited", chEv.Event)
			assert.Equal(t, "st-1", chEv.MessageID)
			assert.Equal(t, "alice", chEv.Sender.Nick)
			assert.Equal(t, "[CW: update]\nfixed typo"+tc.wantSuffix, chEv.Text)
			assert.Equal(t, editedAt.UnixMilli(), chEv.CreateAt)

			// 2. Edit with zero EditedAt falls back to CreatedAt.
			m.dispatchMastodonEvent(&mastodon.UpdateEditEvent{
				Status: &mastodon.Status{
					ID:        "st-2",
					Content:   "<p>fallback ts</p>",
					CreatedAt: createdAt,
					Account:   mastodon.Account{ID: "2", Username: "alice", Acct: "alice"},
				},
			})

			ev = <-evCh

			chEv, ok = ev.Data.(*bridge.ChannelMessageEvent)
			if !ok {
				t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
			}

			assert.Equal(t, "post_edited", chEv.Event)
			assert.Equal(t, "fallback ts"+tc.wantSuffix, chEv.Text)
			assert.Equal(t, createdAt.UnixMilli(), chEv.CreateAt)

			// 3. Self status edit marks Sender.Me = true and Ghost = false.
			m.dispatchMastodonEvent(&mastodon.UpdateEditEvent{
				Status: &mastodon.Status{
					ID:       "st-own",
					Content:  "<p>my edit</p>",
					EditedAt: editedAt,
					Account:  mastodon.Account{ID: "1", Username: "me", Acct: "me"},
				},
			})

			ev = <-evCh

			chEv, ok = ev.Data.(*bridge.ChannelMessageEvent)
			if !ok {
				t.Fatalf("expected ChannelMessageEvent, got %T", ev.Data)
			}

			assert.Equal(t, "post_edited", chEv.Event)
			assert.True(t, chEv.Sender.Me)
			assert.False(t, chEv.Sender.Ghost)
			assert.Equal(t, "my edit"+tc.wantSuffix, chEv.Text)

			// 4. Typed-nil and empty status events are ignored safely.
			m.dispatchMastodonEvent((*mastodon.UpdateEvent)(nil))
			m.dispatchMastodonEvent((*mastodon.UpdateEditEvent)(nil))
			m.dispatchMastodonEvent((*mastodon.NotificationEvent)(nil))
			m.dispatchMastodonEvent(&mastodon.UpdateEditEvent{Status: &mastodon.Status{ID: "empty"}})
			assert.Empty(t, evCh)
		})
	}
}

func TestMastodonRedactMessageLogs(t *testing.T) {
	const (
		secretToot = "top-secret-mastodon-status"
		secretCW   = "secret-content-warning"
		secretErr  = "mastodon stream error: private-dm-body"
	)

	logBuf := captureMastodonLogs(t, logrus.TraceLevel)
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("RedactMessageLogs = \"content\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-masto-redact", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfg.Close)

	m := &Mastodon{
		cfg:        cfg,
		ctx:        t.Context(),
		eventChan:  make(chan *bridge.Event, 8),
		serverHost: "mastodon.example",
	}

	status := &mastodon.Status{
		ID:          "st-red-1",
		Content:     "<p>" + secretToot + "</p>",
		SpoilerText: secretCW,
		Visibility:  "direct",
		Account:     mastodon.Account{ID: "2", Username: "alice", Acct: "alice"},
	}

	updateEv := &mastodon.UpdateEvent{Status: status}
	editEv := &mastodon.UpdateEditEvent{Status: status}
	notifEv := &mastodon.NotificationEvent{
		Notification: &mastodon.Notification{
			ID:      "n-red-1",
			Type:    "mention",
			Account: status.Account,
			Status:  status,
		},
	}

	m.traceMastodonEvent(updateEv)
	m.handleMastodonUpdate(updateEv)
	m.handleMastodonUpdateEdit(editEv)
	m.handleMastodonNotification(notifEv)

	out := logBuf.String()
	assert.NotContains(t, out, secretToot)
	assert.NotContains(t, out, secretCW)
	assert.Contains(t, out, "type=update id=st-red-1 account=alice visibility=direct [redacted]")
	assert.Contains(t, out, "type=update_edit id=st-red-1 account=alice visibility=direct [redacted]")
	assert.Contains(t, out, "type=notification kind=mention id=n-red-1 account=alice [redacted]")
	assert.Equal(t, "type=conversation id=c-1 accounts=1 [redacted]", formatRedactedMastodonEvent(&mastodon.ConversationEvent{
		Conversation: &mastodon.Conversation{ID: "c-1", Accounts: []*mastodon.Account{&status.Account}},
	}))
	assert.Equal(t, "type=delete id=st-del", formatRedactedMastodonEvent(&mastodon.DeleteEvent{ID: "st-del"}))
	assert.Equal(t, "type=*mastodon.ErrorEvent [redacted]", formatRedactedMastodonEvent(&mastodon.ErrorEvent{Err: errors.New(secretErr)}))
	assert.Equal(t, "type=<nil> [redacted]", formatRedactedMastodonEvent(nil))

	// Disabled mode emits verbatim spew.Sdump trace (close watcher before rewriting cfgPath).
	logBuf.Reset()
	cfg.Close()

	err = os.WriteFile(cfgPath, []byte("RedactMessageLogs = \"off\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfgOff, err := config.Load(cfgPath, pflag.NewFlagSet("test-masto-redact-off", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfgOff.Close)

	m.cfg = cfgOff
	m.traceMastodonEvent(updateEv)
	assert.Contains(t, logBuf.String(), secretToot)
}

func TestMastodonStreamAndWhoisErrorRedactLogs(t *testing.T) {
	const (
		sampleStreamErr = "mastodon stream body: confidential-dm-payload"
		sampleWhoisErr  = "mastodon whois body: confidential-acct-error"
	)

	logBuf := captureMastodonLogs(t, logrus.DebugLevel)
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("RedactMessageLogs = \"content\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfgOn, err := config.Load(cfgPath, pflag.NewFlagSet("test-masto-err-on", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"` + sampleWhoisErr + `"}`))
	}))
	defer srv.Close()

	closedCh := make(chan struct{})
	close(closedCh)

	m := &Mastodon{
		cfg:        cfgOn,
		ctx:        t.Context(),
		serverHost: "mastodon.example",
		mc:         mastodon.NewClient(&mastodon.Config{Server: srv.URL, AccessToken: "tok"}),
	}

	// Enabled: WHOIS API error, transient stream retry, and auth stream error are redacted.
	_ = m.lookupAccount(t.Context(), "alice@remote.example")
	m.handleStreamError(errors.New(sampleStreamErr), closedCh, nil, time.Millisecond, time.Millisecond, time.Millisecond)
	m.handleStreamError(&mastodon.APIError{StatusCode: http.StatusUnauthorized, Message: sampleStreamErr}, closedCh, nil, time.Millisecond, time.Millisecond, time.Millisecond)

	out := logBuf.String()
	assert.NotContains(t, out, sampleStreamErr)
	assert.NotContains(t, out, sampleWhoisErr)
	assert.Contains(t, out, "mastodon stream error (retrying in")
	assert.Contains(t, out, "mastodon stream authentication error: [redacted,")
	assert.Contains(t, out, "mastodon WHOIS lookup for alice@remote.example failed: [redacted,")

	// Disabled: errors are logged verbatim (close cfgOn watcher before rewriting cfgPath).
	logBuf.Reset()
	cfgOn.Close()

	err = os.WriteFile(cfgPath, []byte("RedactMessageLogs = \"off\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfgOff, err := config.Load(cfgPath, pflag.NewFlagSet("test-masto-err-off", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(cfgOff.Close)

	mOff := &Mastodon{
		cfg:        cfgOff,
		ctx:        t.Context(),
		serverHost: "mastodon.example",
		mc:         mastodon.NewClient(&mastodon.Config{Server: srv.URL, AccessToken: "tok"}),
	}
	_ = mOff.lookupAccount(t.Context(), "bob@remote.example")
	mOff.handleStreamError(errors.New(sampleStreamErr), closedCh, nil, time.Millisecond, time.Millisecond, time.Millisecond)
	mOff.handleStreamError(&mastodon.APIError{StatusCode: http.StatusUnauthorized, Message: sampleStreamErr}, closedCh, nil, time.Millisecond, time.Millisecond, time.Millisecond)

	plainOut := logBuf.String()
	assert.Contains(t, plainOut, sampleStreamErr)
	assert.Contains(t, plainOut, sampleWhoisErr)
}
