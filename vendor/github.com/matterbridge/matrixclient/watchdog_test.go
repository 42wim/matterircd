package matrixclient

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSuspendWatchdogLoop(t *testing.T) {
	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)
	)

	nowCalled := make(chan struct{}, 16)
	nowFn := func() time.Time {
		clockMu.Lock()
		cur := now
		clockMu.Unlock()

		nowCalled <- struct{}{}

		return cur
	}
	step := func(tickCh chan<- time.Time, d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		cur := now
		clockMu.Unlock()

		tickCh <- cur

		<-nowCalled
	}

	rootLogger, _ := newLoggers()
	ctx, cancel := context.WithCancel(t.Context())

	c := &Client{
		ctx:    ctx,
		cancel: cancel,
		logger: rootLogger.WithField("prefix", "matrixclient"),
	}

	syncCtx1, cancelSync1 := c.beginSyncAttempt()
	defer cancelSync1()

	tickCh := make(chan time.Time)
	done := make(chan struct{})

	go func() {
		defer close(done)

		c.runSuspendWatchdogLoop(ctx, tickCh, nowFn, suspendWatchdogInterval+suspendWatchdogDrift)
	}()

	// Wait for initial prevWall capture before advancing the fake clock.
	<-nowCalled

	// Jump before initial sync completes must not cancel the active sync.
	step(tickCh, 2*time.Minute)

	if syncCtx1.Err() != nil {
		t.Fatalf("expected syncCtx1 untouched before initial sync, got %v", syncCtx1.Err())
	}

	c.synced.Store(true)

	// Normal tick (30s), boundary drift (45s), and backward NTP jump must not cancel sync.
	step(tickCh, 30*time.Second)
	step(tickCh, 45*time.Second)
	step(tickCh, -5*time.Minute)
	step(tickCh, 30*time.Second)

	if syncCtx1.Err() != nil {
		t.Fatalf("expected syncCtx1 untouched for normal/backward ticks, got %v", syncCtx1.Err())
	}

	// Forward jump >45s cancels the active /sync context.
	step(tickCh, 2*time.Minute)

	select {
	case <-syncCtx1.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for suspend/resume sync cancel")
	}

	// Subsequent jump while restart is already in flight is deduplicated.
	step(tickCh, 2*time.Minute)

	if !c.endSyncAttempt(cancelSync1) {
		t.Fatal("expected endSyncAttempt to report restarted=true")
	}

	// A fresh sync attempt can be canceled by a later suspend/resume jump.
	syncCtx2, cancelSync2 := c.beginSyncAttempt()
	defer cancelSync2()

	step(tickCh, 2*time.Minute)

	select {
	case <-syncCtx2.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second suspend/resume sync cancel")
	}

	if !c.endSyncAttempt(cancelSync2) {
		t.Fatal("expected second endSyncAttempt to report restarted=true")
	}

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("suspend watchdog did not exit on context cancellation")
	}
}

func waitSignal(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()

	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

type orderedSyncTestHandler struct {
	*syncTestHandler

	onReconnect func()
}

func (h *orderedSyncTestHandler) OnReconnectInfo(info ReconnectInfo) {
	if h.onReconnect != nil {
		h.onReconnect()
	}

	h.syncTestHandler.OnReconnectInfo(info)
}

func TestSuspendWatchdogRestartsHungSync(t *testing.T) {
	var syncCalls atomic.Int32

	hungEntered := make(chan struct{}, 1)
	hungCanceled := make(chan struct{}, 1)

	srv := newSyncTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch syncCalls.Add(1) {
		case 1:
			_, _ = w.Write([]byte(`{"next_batch":"b1"}`))
		case 2:
			hungEntered <- struct{}{}

			<-r.Context().Done()

			hungCanceled <- struct{}{}
		case 3:
			_, _ = w.Write([]byte(`{"next_batch":"b2"}`))
		default:
			<-r.Context().Done()
		}
	})
	defer srv.Close()

	var (
		orderMu sync.Mutex
		order   []string
	)

	record := func(ev string) {
		orderMu.Lock()

		order = append(order, ev)

		orderMu.Unlock()
	}

	baseHandler := newSyncTestHandler()
	h := &orderedSyncTestHandler{
		syncTestHandler: baseHandler,
		onReconnect: func() {
			record("reconnect")
		},
	}
	discCh := make(chan error, 4)

	c, err := New(t.Context(), Credentials{
		Server: srv.URL,
		Token:  "test-token",
	}, h, WithOnDisconnect(func(err error) {
		// Delay briefly to verify syncLoop waits for onDisconnect before redialing /sync.
		time.Sleep(25 * time.Millisecond)
		record("disconnect")

		discCh <- err
	}))
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	defer c.Logout()

	waitSignal(t, baseHandler.readyCh, "initial sync Ready")
	waitSignal(t, hungEntered, "hung /sync request")

	// Simulate laptop wake after 2 minutes of sleep.
	c.handleSuspendResume(c.ctx, 2*time.Minute)

	waitSignal(t, hungCanceled, "hung /sync cancel on suspend/resume")

	select {
	case err := <-discCh:
		if !errors.Is(err, errSuspendResume) {
			t.Fatalf("expected errSuspendResume, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for suspend/resume onDisconnect")
	}

	// The third /sync must be dialed immediately (no backoff delay) and trigger OnReconnectInfo.
	select {
	case <-baseHandler.reconnCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for immediate recovery OnReconnectInfo")
	}

	orderMu.Lock()

	gotOrder := append([]string(nil), order...)

	orderMu.Unlock()

	if len(gotOrder) != 2 || gotOrder[0] != "disconnect" || gotOrder[1] != "reconnect" {
		t.Fatalf("expected [disconnect reconnect] ordering, got %v", gotOrder)
	}

	c.Logout()

	select {
	case err := <-discCh:
		t.Fatalf("unexpected onDisconnect after Logout: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
}

type fakeIdleCloserTransport struct {
	closed atomic.Int32
}

func (f *fakeIdleCloserTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, http.ErrNotSupported
}

func (f *fakeIdleCloserTransport) CloseIdleConnections() {
	f.closed.Add(1)
}

func TestAPILogAndSplitTransportCloseIdleConnections(t *testing.T) {
	fake := &fakeIdleCloserTransport{}
	_, rootAPILogger := newLoggers()

	rt := newAPILogTransport(fake, rootAPILogger.WithField("prefix", "test"), nil)

	client := &http.Client{Transport: rt}
	client.CloseIdleConnections()

	if fake.closed.Load() != 1 {
		t.Fatalf("expected CloseIdleConnections delegated once, got %d", fake.closed.Load())
	}

	// Ensure splitTransport handles CloseIdleConnections safely via apiLogTransport.
	splitClient := &http.Client{
		Transport: newAPILogTransport(newTransport(&options{}), rootAPILogger.WithField("prefix", "test"), nil),
	}
	splitClient.CloseIdleConnections()
}
