package mastodon

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func loadMastodonTestConfig(t *testing.T, toml string) *config.Config {
	t.Helper()

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(toml), 0o600)
	if err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}

	return cfg
}

func TestMastodonLogoutLatchesConnectedPurgesCachesAndBlocksEvents(t *testing.T) {
	// Bare nil-field Logout must not panic.
	bare := &Mastodon{}

	err := bare.Logout(context.TODO())
	if err != nil {
		t.Fatalf("unexpected bare Logout error: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	evCh := make(chan *bridge.Event, 4)

	var connectCalls atomic.Int32

	m := &Mastodon{
		ctx:        ctx,
		cancel:     cancel,
		eventChan:  evCh,
		serverHost: "mastodon.example",
		me:         &mastodon.Account{ID: "1", Username: "me", Acct: "me"},
		onConnect: func() {
			connectCalls.Add(1)
		},
	}
	m.connected.Store(true)
	m.activeStreams.Store(1)
	m.cacheAccount(&mastodon.Account{ID: "2", Username: "alice", Acct: "alice"})
	m.stampAccountCacheUntil("alice@mastodon.example", time.Minute)

	assert.True(t, m.Connected())

	err = m.Logout(t.Context())
	if err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	assert.False(t, m.Connected())
	assert.Nil(t, m.cachedAccount("alice@mastodon.example"))
	assert.Nil(t, m.me)

	// Drain logout event.
	for len(evCh) > 0 {
		<-evCh
	}

	// Post-logout stream events and reconnect probes must not flip Connected() or emit events.
	m.dispatchMastodonEvent(&mastodon.UpdateEvent{
		Status: &mastodon.Status{
			ID:      "999",
			Account: mastodon.Account{ID: "2", Username: "alice", Acct: "alice"},
			Content: "<p>late</p>",
		},
	})
	assert.False(t, m.maybeMarkStreamReconnected())
	assert.False(t, m.Connected())
	assert.Equal(t, int32(0), connectCalls.Load())
	assert.Empty(t, evCh)

	// Post-logout notifyWsError is suppressed.
	var errCalls atomic.Int32

	m.onWsError = func(error) {
		errCalls.Add(1)
	}
	m.notifyWsError(errors.New("late stream error"))
	assert.Equal(t, int32(0), errCalls.Load())

	// Auth expiry latch also keeps Connected() false.
	m2 := &Mastodon{}
	m2.connected.Store(true)
	m2.authExpired.Store(true)
	assert.False(t, m2.Connected())
}

func TestMastodonSelfUpdateMarksSenderMeAndSetsIDAndCreateAt(t *testing.T) {
	evCh := make(chan *bridge.Event, 4)
	m := &Mastodon{
		eventChan:  evCh,
		serverHost: "mastodon.example",
		me:         &mastodon.Account{ID: "1", Username: "alice", Acct: "alice"},
	}

	ts := time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC)

	m.handleMastodonUpdate(&mastodon.UpdateEvent{
		Status: &mastodon.Status{
			ID:        "self-status-1",
			CreatedAt: ts,
			Account:   mastodon.Account{ID: "1", Username: "alice", Acct: "alice"},
			Content:   "<p>my own toot</p>",
		},
	})

	assert.Len(t, evCh, 1)

	ev := <-evCh
	cm, ok := ev.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "self-status-1", cm.MessageID)
	assert.Equal(t, ts.UnixMilli(), cm.CreateAt)
	assert.True(t, cm.Sender.Me)
	assert.False(t, cm.Sender.Ghost)
}

func TestMastodonMsgChannelGuardsActionAndTimeout(t *testing.T) {
	var (
		gotStatus   string
		gotUA       string
		slowMode    atomic.Bool
		releaseSlow = make(chan struct{})
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if slowMode.Load() {
			select {
			case <-r.Context().Done():
			case <-releaseSlow:
			}

			return
		}

		gotUA = r.Header.Get("User-Agent")

		err := r.ParseForm()
		if err == nil {
			gotStatus = r.FormValue("status")
		}

		w.Header().Set("Content-Type", "application/json")

		encErr := json.NewEncoder(w).Encode(map[string]any{"id": "post-42"})
		if encErr != nil {
			http.Error(w, encErr.Error(), http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	defer close(releaseSlow)

	cfg := loadMastodonTestConfig(t, "ClientTimeout = 1\n")

	mc := mastodon.NewClient(&mastodon.Config{Server: srv.URL, AccessToken: "tok"})
	mc.Transport = newMastodonTransport(false, nil, nil)

	m := &Mastodon{
		ctx: t.Context(),
		cfg: cfg,
		mc:  mc,
	}

	// Unknown channel rejected.
	_, err := m.MsgChannel(t.Context(), "other", "hello")
	if err == nil {
		t.Fatal("expected error for unknown channelID")
	}

	// Empty CTCP ACTION is rejected without hitting the API.
	_, err = m.MsgChannel(t.Context(), "mastodon", "\x01ACTION   \x01")
	if err == nil {
		t.Fatal("expected error for blank CTCP ACTION")
	}

	// CTCP ACTION is unwrapped and config.UserAgent is attached.
	id, err := m.MsgChannel(t.Context(), "mastodon", "\x01ACTION waves hello\x01")
	if err != nil {
		t.Fatalf("MsgChannel failed: %v", err)
	}

	assert.Equal(t, "post-42", id)
	assert.Equal(t, "waves hello", gotStatus)
	assert.Equal(t, config.UserAgent, gotUA)

	// Slow request is bounded by ClientTimeout (1s) instead of hanging.
	slowMode.Store(true)

	start := time.Now()

	_, err = m.MsgChannel(t.Context(), "mastodon", "slow")
	if err == nil {
		t.Fatal("expected timeout error from slow PostStatus")
	}

	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("expected MsgChannel bounded by ClientTimeout (1s), took %v", elapsed)
	}

	// Logged-out bridge refuses MsgChannel.
	m.loggedOut.Store(true)

	_, err = m.MsgChannel(t.Context(), "mastodon", "after logout")
	if err == nil {
		t.Fatal("expected error after logout")
	}
}

func TestMastodonJoinGetChannelIDAndUnsupportedStubs(t *testing.T) {
	m := &Mastodon{}

	assert.Equal(t, "mastodon", m.GetChannelID(t.Context(), "#mastodon", ""))
	assert.Equal(t, "mastodon", m.GetChannelID(t.Context(), "mastodon", ""))
	assert.Equal(t, "mastodon", m.GetChannelID(t.Context(), "#MASTODON", ""))
	assert.Empty(t, m.GetChannelID(t.Context(), "#other", ""))

	id, topic, err := m.Join(t.Context(), "#mastodon")
	if err != nil {
		t.Fatalf("Join(#mastodon) failed: %v", err)
	}

	assert.Equal(t, "mastodon", id)
	assert.Empty(t, topic)

	_, _, err = m.Join(t.Context(), "#other")
	if err == nil {
		t.Fatal("expected Join(#other) to fail")
	}

	for _, opErr := range []error{
		func() error { _, err := m.MsgUser(t.Context(), "alice", "hi"); return err }(),
		func() error { _, err := m.MsgUserThread(t.Context(), "alice", "1", "hi"); return err }(),
		func() error { _, err := m.MsgChannelThread(t.Context(), "mastodon", "1", "hi"); return err }(),
		m.ModifyPost(t.Context(), "1", "edited"),
		m.AddReaction(t.Context(), "1", "+1"),
		m.RemoveReaction(t.Context(), "1", "+1"),
		m.SetTopic(t.Context(), "mastodon", "topic"),
	} {
		if !errors.Is(opErr, errMastodonUnsupported) {
			t.Fatalf("expected errMastodonUnsupported, got %v", opErr)
		}
	}
}

func TestMastodonIsolatedLoggerDoesNotMutateStandardLogger(t *testing.T) {
	prevStd := logrus.StandardLogger().GetLevel()
	logrus.StandardLogger().SetLevel(logrus.WarnLevel)
	t.Cleanup(func() {
		logrus.StandardLogger().SetLevel(prevStd)
	})

	prevBridge := getMastodonLogger().Logger.GetLevel()

	t.Cleanup(func() {
		getMastodonLogger().Logger.SetLevel(prevBridge)
	})

	cfg := loadMastodonTestConfig(t, "Debug = true\n")
	applyMastodonLogLevel(cfg.Current())

	assert.Equal(t, logrus.DebugLevel, getMastodonLogger().Logger.GetLevel())
	assert.Equal(t, logrus.WarnLevel, logrus.StandardLogger().GetLevel())
}

func TestMastodonTransportRoundTripNilHeaderSetsUserAgent(t *testing.T) {
	var gotUA string

	tr := &mastodonStreamTransport{
		api: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			gotUA = req.Header.Get("User-Agent")

			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}),
	}

	req := &http.Request{Method: http.MethodGet}

	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip with nil Header failed: %v", err)
	}

	_ = resp.Body.Close()

	assert.Equal(t, config.UserAgent, gotUA)
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
