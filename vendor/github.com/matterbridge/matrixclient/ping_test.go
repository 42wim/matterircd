package matrixclient

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"maunium.net/go/mautrix"

	"github.com/sirupsen/logrus"
)

func TestPingPerformsLiveWhoamiAndLogsAPI(t *testing.T) {
	var (
		whoamiCalls atomic.Int32
		fail        atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_matrix/client/v3/account/whoami" {
			http.NotFound(w, r)

			return
		}

		whoamiCalls.Add(1)

		if fail.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN_TOKEN","error":"Invalid access token"}`))

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"user_id":"@alice:example.org"}`))
	}))
	defer srv.Close()

	mc, err := mautrix.NewClient(srv.URL, "@alice:example.org", "test-token")
	if err != nil {
		t.Fatalf("mautrix.NewClient failed: %v", err)
	}

	var apiLogBuf bytes.Buffer

	rootLogger, rootAPILogger := newLoggers()
	rootAPILogger.SetOutput(&apiLogBuf)

	apiLogger := rootAPILogger.WithFields(logrus.Fields{"prefix": "matrixclient: API"})
	mc.Client = &http.Client{
		Timeout:   5 * time.Second,
		Transport: newAPILogTransport(http.DefaultTransport, apiLogger, nil),
	}

	c := &Client{
		mc:            mc,
		rootLogger:    rootLogger,
		logger:        rootLogger.WithFields(logrus.Fields{"prefix": "matrixclient"}),
		rootAPILogger: rootAPILogger,
		apiLogger:     apiLogger,
	}
	c.SetLogAPICalls("warn")

	// Even when connected and just synced, Ping must perform a real Whoami round-trip.
	c.connected.Store(true)
	c.lastSync.Store(time.Now().UnixNano())

	err = c.Ping(t.Context())
	if err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	err = c.HttpPing(t.Context())
	if err != nil {
		t.Fatalf("HttpPing failed: %v", err)
	}

	if got := whoamiCalls.Load(); got != 2 {
		t.Fatalf("expected 2 live /account/whoami calls, got %d", got)
	}

	if !strings.Contains(apiLogBuf.String(), "GET /_matrix/client/v3/account/whoami: 200") {
		t.Fatalf("expected REST API log entry, got %q", apiLogBuf.String())
	}

	// Server error propagates without multi-second retries.
	fail.Store(true)

	err = c.Ping(t.Context())
	if err == nil {
		t.Fatal("expected Ping to fail on 401")
	}

	// Canceled context fails immediately.
	fail.Store(false)

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	err = c.Ping(canceledCtx)
	if err == nil {
		t.Fatal("expected Ping to fail on canceled context")
	}

	// Nil underlying mautrix client fails cleanly instead of panicking.
	nilClient := &Client{}

	err = nilClient.Ping(t.Context())
	if err == nil {
		t.Fatal("expected Ping error when mautrix client is nil")
	}
}
