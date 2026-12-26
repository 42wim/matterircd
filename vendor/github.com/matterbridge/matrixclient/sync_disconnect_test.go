package matrixclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type syncTestHandler struct {
	readyOnce sync.Once
	readyCh   chan struct{}
	reconnCh  chan ReconnectInfo
}

func newSyncTestHandler() *syncTestHandler {
	return &syncTestHandler{
		readyCh:  make(chan struct{}),
		reconnCh: make(chan ReconnectInfo, 4),
	}
}

func (h *syncTestHandler) Ready() {
	h.readyOnce.Do(func() { close(h.readyCh) })
}

func (h *syncTestHandler) OnMessage(*Message)   {}
func (h *syncTestHandler) OnReaction(*Reaction) {}

func (h *syncTestHandler) OnReconnectInfo(info ReconnectInfo) {
	h.reconnCh <- info
}

func TestOnSyncFailedNotifiesDisconnectOnce(t *testing.T) {
	_, rootAPILogger := newLoggers()
	discCh := make(chan error, 4)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	c := &Client{
		ctx:          ctx,
		cancel:       cancel,
		apiLogger:    rootAPILogger.WithField("prefix", "test"),
		onDisconnect: func(err error) { discCh <- err },
	}
	c.connected.Store(true)

	// Failure before initial sync must not emit transient onDisconnect because
	// onSynced() will not emit a paired reconnect notification.
	c.onSyncFailed(errors.New("pre-sync error"), time.Second)

	if c.connected.Load() {
		t.Fatal("expected connected=false after onSyncFailed")
	}

	select {
	case err := <-discCh:
		t.Fatalf("unexpected onDisconnect before initial sync: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	// Complete initial sync.
	c.onSynced()

	// First failure after initial sync notifies onDisconnect once.
	err1 := errors.New("502 bad gateway")
	c.onSyncFailed(err1, time.Second)

	select {
	case got := <-discCh:
		if !errors.Is(got, err1) {
			t.Fatalf("got disconnect err %v, want %v", got, err1)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for transient onDisconnect")
	}

	// Consecutive failure while already disconnected must not re-notify.
	c.onSyncFailed(errors.New("still down"), 2*time.Second)

	select {
	case err := <-discCh:
		t.Fatalf("unexpected duplicate onDisconnect while already disconnected: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	// Recovery via onSynced re-arms disconnect notifications.
	reconnected, _ := c.onSynced()
	if !reconnected {
		t.Fatal("expected reconnected=true after recovery sync")
	}

	err2 := errors.New("connection reset")
	c.onSyncFailed(err2, time.Second)

	select {
	case got := <-discCh:
		if !errors.Is(got, err2) {
			t.Fatalf("got second disconnect err %v, want %v", got, err2)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second transient onDisconnect")
	}

	// Canceled session context suppresses transient onDisconnect (e.g. Logout).
	c.onSynced()
	cancel()
	c.onSyncFailed(errors.New("after logout"), time.Second)

	select {
	case err := <-discCh:
		t.Fatalf("unexpected onDisconnect after context cancellation: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
}

func newSyncTestServer(t *testing.T, onSync func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/_matrix/client/v3/account/whoami":
			_, _ = w.Write([]byte(`{"user_id":"@alice:example.org","device_id":"DEV1"}`))
		case "/_matrix/client/v3/user/@alice:example.org/filter":
			_, _ = w.Write([]byte(`{"filter_id":"f1"}`))
		case "/_matrix/client/v3/sync":
			onSync(w, r)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestSyncLoopTransientDisconnectAndRecovery(t *testing.T) {
	var syncCalls atomic.Int32

	srv := newSyncTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch syncCalls.Add(1) {
		case 1:
			_, _ = w.Write([]byte(`{"next_batch":"b1"}`))
		case 2:
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN","error":"bad gateway"}`))
		case 3:
			_, _ = w.Write([]byte(`{"next_batch":"b2"}`))
		default:
			<-r.Context().Done()
		}
	})
	defer srv.Close()

	h := newSyncTestHandler()
	discCh := make(chan error, 4)

	c, err := New(t.Context(), Credentials{
		Server: srv.URL,
		Token:  "test-token",
	}, h, WithOnDisconnect(func(err error) {
		discCh <- err
	}))
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	defer c.Logout()

	select {
	case <-h.readyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial sync Ready")
	}

	select {
	case err := <-discCh:
		if err == nil || errors.Is(err, ErrAuthExpired) {
			t.Fatalf("expected non-nil transient error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for transient onDisconnect")
	}

	select {
	case <-h.reconnCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OnReconnectInfo after sync recovery")
	}

	c.Logout()

	select {
	case err := <-discCh:
		t.Fatalf("unexpected onDisconnect after Logout: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestSyncLoopUnknownTokenDoesNotDoubleNotify(t *testing.T) {
	var syncCalls atomic.Int32

	srv := newSyncTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		if syncCalls.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"next_batch":"b1"}`))

			return
		}

		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN_TOKEN","error":"Invalid access token passed."}`))
	})
	defer srv.Close()

	h := newSyncTestHandler()
	discCh := make(chan error, 4)

	c, err := New(t.Context(), Credentials{
		Server: srv.URL,
		Token:  "revoked-token",
	}, h, WithOnDisconnect(func(err error) {
		discCh <- err
	}))
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	defer c.Logout()

	select {
	case <-h.readyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial sync Ready")
	}

	select {
	case err := <-discCh:
		if !errors.Is(err, ErrAuthExpired) {
			t.Fatalf("expected ErrAuthExpired on M_UNKNOWN_TOKEN, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ErrAuthExpired onDisconnect")
	}

	// Ensure no duplicate disconnect callback was emitted.
	select {
	case err := <-discCh:
		t.Fatalf("unexpected second onDisconnect callback: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestOnDisconnectLogoutDoesNotDeadlock(t *testing.T) {
	var syncCalls atomic.Int32

	srv := newSyncTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		if syncCalls.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"next_batch":"b1"}`))

			return
		}

		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN","error":"bad gateway"}`))
	})
	defer srv.Close()

	h := newSyncTestHandler()
	clientReady := make(chan *Client, 1)
	logoutDone := make(chan struct{})

	c, err := New(t.Context(), Credentials{
		Server: srv.URL,
		Token:  "test-token",
	}, h, WithOnDisconnect(func(error) {
		cli := <-clientReady
		cli.Logout()
		close(logoutDone)
	}))
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	clientReady <- c

	defer c.Logout()

	select {
	case <-logoutDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Logout inside onDisconnect deadlocked or timed out")
	}
}

func TestJitterBackoff(t *testing.T) {
	for _, edge := range []time.Duration{-time.Second, 0, 1} {
		if got := jitterBackoff(edge); got != edge {
			t.Fatalf("jitterBackoff(%v) = %v, want %v", edge, got, edge)
		}
	}

	for _, base := range []time.Duration{time.Second, maxSyncRetryWait, maxSyncBackoff} {
		maxWait := base + base/2
		seen := make(map[time.Duration]struct{}, 64)

		for range 64 {
			got := jitterBackoff(base)
			if got < base || got > maxWait {
				t.Fatalf("jitterBackoff(%s) = %s, want within [%s, %s]", base, got, base, maxWait)
			}

			seen[got] = struct{}{}
		}

		if len(seen) < 2 {
			t.Fatalf("expected jittered distribution for base=%s, got constant %v", base, seen)
		}
	}
}
