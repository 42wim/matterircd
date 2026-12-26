package matrixclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"maunium.net/go/mautrix"
)

func TestSplitTransportResetConnectionsReplacesPools(t *testing.T) {
	tr, ok := newTransport(&options{timeout: 5 * time.Second, skipTLSVerify: true}).(*splitTransport)
	if !ok {
		t.Fatalf("expected *splitTransport, got %T", tr)
	}

	_, rootAPILogger := newLoggers()
	wrapped := newAPILogTransport(tr, rootAPILogger.WithField("prefix", "test"), nil)

	apiBefore, genBefore := tr.currentTransport(false)
	syncBefore, _ := tr.currentTransport(true)

	type connectionResetter interface {
		ResetConnections()
	}

	resetter, ok := wrapped.(connectionResetter)
	if !ok {
		t.Fatal("expected apiLogTransport to implement ResetConnections")
	}

	resetter.ResetConnections()

	apiAfter, genAfter := tr.currentTransport(false)
	syncAfter, _ := tr.currentTransport(true)

	if genAfter != genBefore+1 {
		t.Fatalf("expected gen %d, got %d", genBefore+1, genAfter)
	}

	if apiAfter == apiBefore {
		t.Fatal("expected api transport pool to be replaced on ResetConnections")
	}

	if syncAfter == syncBefore {
		t.Fatal("expected sync transport pool to be replaced on ResetConnections")
	}

	if !apiAfter.TLSClientConfig.InsecureSkipVerify || !syncAfter.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("expected ResetConnections to preserve skipTLSVerify")
	}
}

func TestOnFailedSyncFatalAuthErrors(t *testing.T) {
	syncer := &readySyncer{
		failed: func(error, time.Duration) {
			t.Fatal("failed callback must not run for fatal auth errors")
		},
	}

	for _, authErr := range []error{mautrix.MUnknownToken, mautrix.MUserDeactivated, mautrix.MMissingToken} {
		wait, err := syncer.OnFailedSync(nil, authErr)
		if wait != 0 || !errors.Is(err, authErr) {
			t.Fatalf("OnFailedSync(%v) = (%s, %v), want (0, %v)", authErr, wait, err, authErr)
		}
	}
}

func TestHandleSyncLoopErrorDeactivatedAndMissingToken(t *testing.T) {
	// M_USER_DEACTIVATED terminates the sync loop with ErrAuthExpired immediately even with password credentials.
	_, rootAPILogger := newLoggers()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	discCh := make(chan error, 1)
	c := &Client{
		ctx:          ctx,
		cancel:       cancel,
		cred:         Credentials{Login: "alice", Pass: "secret"},
		apiLogger:    rootAPILogger.WithField("prefix", "test"),
		onDisconnect: func(err error) { discCh <- err },
	}
	c.connected.Store(true)

	gotErr, stop := c.handleSyncLoopError(mautrix.MUserDeactivated)
	if gotErr != nil || !stop {
		t.Fatalf("handleSyncLoopError(MUserDeactivated) = (%v, %v), want (nil, true)", gotErr, stop)
	}

	if !c.sessionExpired.Load() {
		t.Fatal("expected sessionExpired=true on MUserDeactivated")
	}

	select {
	case discErr := <-discCh:
		if !errors.Is(discErr, ErrAuthExpired) || !errors.Is(discErr, mautrix.MUserDeactivated) {
			t.Fatalf("unexpected disconnect error: %v", discErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ErrAuthExpired callback on MUserDeactivated")
	}

	// M_MISSING_TOKEN on token-based credentials terminates with ErrAuthExpired.
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()

	discCh2 := make(chan error, 1)
	c2 := &Client{
		ctx:          ctx2,
		cancel:       cancel2,
		cred:         Credentials{Token: "tok"},
		apiLogger:    rootAPILogger.WithField("prefix", "test"),
		onDisconnect: func(err error) { discCh2 <- err },
	}
	c2.connected.Store(true)

	gotErr2, stop2 := c2.handleSyncLoopError(mautrix.MMissingToken)
	if gotErr2 != nil || !stop2 {
		t.Fatalf("handleSyncLoopError(MMissingToken) = (%v, %v), want (nil, true)", gotErr2, stop2)
	}

	select {
	case discErr := <-discCh2:
		if !errors.Is(discErr, ErrAuthExpired) {
			t.Fatalf("unexpected disconnect error: %v", discErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ErrAuthExpired callback on MMissingToken")
	}
}

func TestSplitTransportResetConnectionsDuringActiveSync(t *testing.T) {
	var syncCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/_matrix/client/v3/sync":
			if syncCalls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"next_batch":"b1"}`))

				return
			}

			_, _ = w.Write([]byte(`{"next_batch":"b2"}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	tr, ok := newTransport(&options{timeout: 5 * time.Second}).(*splitTransport)
	if !ok {
		t.Fatalf("expected *splitTransport, got %T", tr)
	}

	client := &http.Client{Transport: tr}

	req1, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/_matrix/client/v3/sync", nil)
	if err != nil {
		t.Fatal(err)
	}

	resp1, err := client.Do(req1)
	if err != nil {
		t.Fatal(err)
	}

	// Reset while resp1's body is still open, then close resp1 and issue req2 on the fresh pool.
	tr.ResetConnections()

	err = resp1.Body.Close()
	if err != nil {
		t.Fatal(err)
	}

	req2, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/_matrix/client/v3/sync", nil)
	if err != nil {
		t.Fatal(err)
	}

	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatal(err)
	}

	err = resp2.Body.Close()
	if err != nil {
		t.Fatal(err)
	}

	if syncCalls.Load() != 2 {
		t.Fatalf("expected 2 sync requests, got %d", syncCalls.Load())
	}
}
