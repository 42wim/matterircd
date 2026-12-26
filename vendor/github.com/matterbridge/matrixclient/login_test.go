package matrixclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/sirupsen/logrus"
)

const (
	testLoginUser = "alice"
	testLoginPass = "secret"
)

var errTestUnimplemented = errors.New("unimplemented in test stub")

func TestNewTransportTimeouts(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		rt := newTransport(&options{})

		st, ok := rt.(*splitTransport)
		if !ok {
			t.Fatalf("got %T, want *splitTransport", rt)
		}

		if st.api.ResponseHeaderTimeout != defaultAPIResponseTimeout {
			t.Fatalf("api ResponseHeaderTimeout = %v, want %v", st.api.ResponseHeaderTimeout, defaultAPIResponseTimeout)
		}

		if st.sync.ResponseHeaderTimeout != syncResponseTimeout {
			t.Fatalf("sync ResponseHeaderTimeout = %v, want %v", st.sync.ResponseHeaderTimeout, syncResponseTimeout)
		}

		if st.api.TLSHandshakeTimeout != defaultDialTimeout {
			t.Fatalf("api TLSHandshakeTimeout = %v, want %v", st.api.TLSHandshakeTimeout, defaultDialTimeout)
		}
	})

	t.Run("smaller WithTimeout preserves default API response header timeout", func(t *testing.T) {
		var o options
		WithTimeout(10 * time.Second)(&o)

		st, ok := newTransport(&o).(*splitTransport)
		if !ok {
			t.Fatal("expected *splitTransport")
		}

		if st.api.ResponseHeaderTimeout != defaultAPIResponseTimeout {
			t.Fatalf("api ResponseHeaderTimeout = %v, want %v", st.api.ResponseHeaderTimeout, defaultAPIResponseTimeout)
		}

		if st.api.TLSHandshakeTimeout != 10*time.Second {
			t.Fatalf("api TLSHandshakeTimeout = %v, want 10s", st.api.TLSHandshakeTimeout)
		}
	})

	t.Run("larger WithTimeout raises API response header timeout", func(t *testing.T) {
		var o options
		WithTimeout(45 * time.Second)(&o)

		st, ok := newTransport(&o).(*splitTransport)
		if !ok {
			t.Fatal("expected *splitTransport")
		}

		if st.api.ResponseHeaderTimeout != 45*time.Second {
			t.Fatalf("api ResponseHeaderTimeout = %v, want 45s", st.api.ResponseHeaderTimeout)
		}

		if st.sync.ResponseHeaderTimeout != syncResponseTimeout {
			t.Fatalf("sync ResponseHeaderTimeout = %v, want %v", st.sync.ResponseHeaderTimeout, syncResponseTimeout)
		}
	})
}

func newTestLoginClient(t *testing.T, serverURL string, cred Credentials, headerTimeout time.Duration) *Client {
	t.Helper()

	mc, err := mautrix.NewClient(serverURL, "", "")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	rootLogger, rootAPILogger := newLoggers()
	rootLogger.SetOutput(io.Discard)
	rootAPILogger.SetOutput(io.Discard)

	base := &http.Transport{
		ResponseHeaderTimeout: headerTimeout,
	}
	apiEntry := logrus.NewEntry(rootAPILogger)
	mc.Client.Transport = newAPILogTransport(base, apiEntry, nil)
	mc.DefaultHTTPBackoff = 10 * time.Millisecond

	return &Client{
		mc:            mc,
		cred:          cred,
		rootLogger:    rootLogger,
		logger:        logrus.NewEntry(rootLogger),
		rootAPILogger: rootAPILogger,
		apiLogger:     apiEntry,
	}
}

func TestLoginRetriesTransientTimeout(t *testing.T) {
	var attempts atomic.Int32

	releaseFirst := make(chan struct{})
	defer close(releaseFirst)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_matrix/client/v3/login" {
			http.NotFound(w, r)

			return
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}

		var req mautrix.ReqLogin

		err = json.Unmarshal(body, &req)
		if err != nil || req.Identifier.User != testLoginUser || req.Password != testLoginPass {
			t.Errorf("unexpected login payload %q (err=%v)", string(body), err)
		}

		if attempts.Add(1) == 1 {
			select {
			case <-releaseFirst:
			case <-r.Context().Done():
			}

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"user_id":"@alice:example.com","device_id":"DEV1","access_token":"tok1"}`))
	}))
	defer srv.Close()

	c := newTestLoginClient(t, srv.URL, Credentials{Login: testLoginUser, Pass: testLoginPass}, 50*time.Millisecond)

	err := c.login(t.Context(), nil)
	if err != nil {
		t.Fatalf("login failed after transient timeout: %v", err)
	}

	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}

	if c.mc.UserID != "@alice:example.com" || c.mc.DeviceID != "DEV1" || c.mc.AccessToken != "tok1" {
		t.Fatalf("unexpected credentials stored: user=%s device=%s token=%s", c.mc.UserID, c.mc.DeviceID, c.mc.AccessToken)
	}
}

func TestLoginRetriesTransient503AndFailsFastOn403(t *testing.T) {
	t.Run("503 retries and succeeds", func(t *testing.T) {
		var attempts atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) <= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN","error":"busy"}`))

				return
			}

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"user_id":"@alice:example.com","device_id":"DEV2","access_token":"tok2"}`))
		}))
		defer srv.Close()

		c := newTestLoginClient(t, srv.URL, Credentials{Login: testLoginUser, Pass: testLoginPass}, time.Second)

		err := c.login(t.Context(), nil)
		if err != nil {
			t.Fatalf("login failed after 503s: %v", err)
		}

		if got := attempts.Load(); got != 3 {
			t.Fatalf("attempts = %d, want 3", got)
		}
	})

	t.Run("403 fails fast without retries", func(t *testing.T) {
		var attempts atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errcode":"M_FORBIDDEN","error":"Invalid password"}`))
		}))
		defer srv.Close()

		c := newTestLoginClient(t, srv.URL, Credentials{Login: testLoginUser, Pass: "wrong"}, time.Second)

		err := c.login(t.Context(), nil)
		if err == nil {
			t.Fatal("expected error for 403 login")
		}

		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d, want 1 (no retries on 403)", got)
		}
	})
}

func TestLoginTokenRetriesTransient503(t *testing.T) {
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_matrix/client/v3/account/whoami" {
			http.NotFound(w, r)

			return
		}

		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"user_id":"@alice:example.com","device_id":"DEVT"}`))
	}))
	defer srv.Close()

	c := newTestLoginClient(t, srv.URL, Credentials{Token: "tok"}, time.Second)

	err := c.login(t.Context(), nil)
	if err != nil {
		t.Fatalf("token login failed after transient 503: %v", err)
	}

	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
}

type testCrypto struct {
	mc               *mautrix.Client
	req              *mautrix.ReqLogin
	initHasRetryCtx  bool
	verifyHasRetryCt bool
}

func (tc *testCrypto) Init(ctx context.Context) error {
	_, tc.initHasRetryCtx = ctx.Value(mautrix.MaxAttemptsContextKey).(int)

	_, err := tc.mc.Login(ctx, tc.req)

	return err
}

func (tc *testCrypto) ProcessSyncResponse(context.Context, *mautrix.RespSync, string) error {
	return nil
}

func (tc *testCrypto) Encrypt(context.Context, id.RoomID, event.Type, any) (*event.EncryptedEventContent, error) {
	return nil, errTestUnimplemented
}

func (tc *testCrypto) Decrypt(context.Context, *event.Event) (*event.Event, error) {
	return nil, errTestUnimplemented
}

func (tc *testCrypto) WaitForSession(context.Context, id.RoomID, id.SenderKey, id.SessionID, time.Duration) bool {
	return false
}

func (tc *testCrypto) RequestSession(context.Context, id.RoomID, id.SenderKey, id.SessionID, id.UserID, id.DeviceID) {
}

func (tc *testCrypto) Close() error {
	return nil
}

func (tc *testCrypto) InitVerification(ctx context.Context, _ func(*Verification)) (VerificationController, error) {
	_, tc.verifyHasRetryCt = ctx.Value(mautrix.MaxAttemptsContextKey).(int)

	return nil, nil //nolint:nilnil
}

type testVerifyHandler struct{}

func (testVerifyHandler) Ready()               {}
func (testVerifyHandler) OnMessage(*Message)   {}
func (testVerifyHandler) OnReaction(*Reaction) {}
func (testVerifyHandler) OnVerification(*Verification) {
}

func TestLoginCryptoRetriesInitWithoutLeakingContextToVerification(t *testing.T) {
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusGatewayTimeout)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"user_id":"@alice:example.com","device_id":"DEVE2EE","access_token":"toke2ee"}`))
	}))
	defer srv.Close()

	c := newTestLoginClient(t, srv.URL, Credentials{Login: testLoginUser, Pass: testLoginPass}, time.Second)
	c.handler = testVerifyHandler{}

	var tc *testCrypto

	factory := func(mc *mautrix.Client, req *mautrix.ReqLogin) (Crypto, error) {
		tc = &testCrypto{mc: mc, req: req}

		return tc, nil
	}

	err := c.login(t.Context(), factory)
	if err != nil {
		t.Fatalf("crypto login failed after transient 504: %v", err)
	}

	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}

	if !tc.initHasRetryCtx {
		t.Fatal("expected Crypto.Init to receive retry-enabled context")
	}

	if tc.verifyHasRetryCt {
		t.Fatal("expected InitVerification to receive unwrapped session context")
	}
}
