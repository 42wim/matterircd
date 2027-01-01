package matrixclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/sirupsen/logrus"
)

var errStubUnused = errors.New("unused in test")

type stubConfirmingCrypto struct {
	verified bool
}

func (s *stubConfirmingCrypto) Init(context.Context) error { return nil }
func (s *stubConfirmingCrypto) Close() error               { return nil }
func (s *stubConfirmingCrypto) ProcessSyncResponse(context.Context, *mautrix.RespSync, string) {
}

func (s *stubConfirmingCrypto) RequestSession(context.Context, id.RoomID, id.SenderKey, id.SessionID, id.UserID, id.DeviceID) {
}

func (s *stubConfirmingCrypto) WaitForSession(context.Context, id.RoomID, id.SenderKey, id.SessionID, time.Duration) bool {
	return false
}

func (s *stubConfirmingCrypto) Decrypt(context.Context, *event.Event) (*event.Event, error) {
	return nil, errStubUnused
}

func (s *stubConfirmingCrypto) Encrypt(context.Context, id.RoomID, event.Type, any) (*event.EncryptedEventContent, error) {
	return nil, errStubUnused
}

func (s *stubConfirmingCrypto) DeviceVerified(context.Context) (bool, error) {
	return s.verified, nil
}

func (s *stubConfirmingCrypto) DeviceVerifiedWithConfirm(ctx context.Context, confirm func(context.Context) error) (bool, error) {
	err := confirm(ctx)
	if err != nil {
		return false, err
	}

	return s.verified, nil
}

type ownDeviceTestEnv struct {
	client      *Client
	getHits     *atomic.Int32
	putHits     *atomic.Int32
	failGet     *atomic.Bool
	putErrCode  *atomic.Pointer[string]
	displayName *atomic.Pointer[string]
	onGet       *atomic.Pointer[func()]
	advance     func(time.Duration)
}

func newOwnDeviceTestEnv(t *testing.T) *ownDeviceTestEnv {
	t.Helper()

	var (
		getHits     atomic.Int32
		putHits     atomic.Int32
		failGet     atomic.Bool
		putErrCode  atomic.Pointer[string]
		displayName atomic.Pointer[string]
		onGet       atomic.Pointer[func()]
	)

	defaultName := "matterircd"
	displayName.Store(&defaultName)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/_matrix/client/v3/devices/DEV1":
			getHits.Add(1)

			if hook := onGet.Load(); hook != nil && *hook != nil {
				(*hook)()
			}

			if failGet.Load() {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"errcode": "M_NOT_FOUND",
					"error":   "device deleted",
				})

				return
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"device_id":    "DEV1",
				"display_name": *displayName.Load(),
			})
		case r.Method == http.MethodPut && r.URL.Path == "/_matrix/client/v3/devices/DEV1":
			putHits.Add(1)

			if errCode := putErrCode.Load(); errCode != nil && *errCode != "" {
				status := http.StatusNotFound
				if *errCode == "M_UNKNOWN_TOKEN" {
					status = http.StatusUnauthorized
				}

				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"errcode": *errCode,
					"error":   "auth or device error",
				})

				return
			}

			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	mc, err := mautrix.NewClient(srv.URL, "@alice:example.com", "tok")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	mc.DeviceID = "DEV1"

	var (
		clockMu sync.Mutex
		now     = time.Date(2027, 1, 2, 6, 35, 9, 0, time.UTC)
	)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	log := logrus.NewEntry(logrus.New())

	c := &Client{
		mc:        mc,
		ctx:       ctx,
		cancel:    cancel,
		cred:      Credentials{DeviceName: "matterircd"},
		crypto:    &stubConfirmingCrypto{verified: true},
		logger:    log,
		apiLogger: log,
		watchdogClock: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()

			return now
		},
	}

	return &ownDeviceTestEnv{
		client:      c,
		getHits:     &getHits,
		putHits:     &putHits,
		failGet:     &failGet,
		putErrCode:  &putErrCode,
		displayName: &displayName,
		onGet:       &onGet,
		advance: func(d time.Duration) {
			clockMu.Lock()
			now = now.Add(d)
			clockMu.Unlock()
		},
	}
}

func TestOwnDeviceConfirmCacheAvoidsDuplicateLoginGetDevice(t *testing.T) {
	t.Run("reuses fresh confirmation from applyDeviceName and refreshes after TTL", func(t *testing.T) {
		env := newOwnDeviceTestEnv(t)

		env.client.applyDeviceName(t.Context())

		if got := env.getHits.Load(); got != 1 {
			t.Fatalf("expected 1 GetDeviceInfo during applyDeviceName, got %d", got)
		}

		if got := env.putHits.Load(); got != 0 {
			t.Fatalf("expected 0 SetDeviceInfo when name matches, got %d", got)
		}

		env.advance(18 * time.Second)

		verified, err := env.client.DeviceVerified(t.Context())
		if err != nil || !verified {
			t.Fatalf("expected verified=true err=nil from cache hit, got verified=%v err=%v", verified, err)
		}

		if got := env.getHits.Load(); got != 1 {
			t.Fatalf("expected duplicate GetDeviceInfo skipped within TTL, got %d total calls", got)
		}

		env.advance(ownDeviceConfirmTTL)

		verified, err = env.client.DeviceVerified(t.Context())
		if err != nil || !verified {
			t.Fatalf("expected verified=true err=nil after TTL refresh, got verified=%v err=%v", verified, err)
		}

		if got := env.getHits.Load(); got != 2 {
			t.Fatalf("expected server re-query after TTL expiry, got %d total calls", got)
		}
	})

	t.Run("server error and logout invalidate cached confirmation", func(t *testing.T) {
		env := newOwnDeviceTestEnv(t)
		env.failGet.Store(true)

		verified, err := env.client.DeviceVerified(t.Context())
		if err == nil || verified {
			t.Fatalf("expected error on server-deleted device, got verified=%v err=%v", verified, err)
		}

		if got := env.getHits.Load(); got != 1 {
			t.Fatalf("expected 1 GetDeviceInfo call on error, got %d", got)
		}

		env.failGet.Store(false)
		env.client.noteOwnDeviceConfirmed("DEV1", env.client.ownDeviceConfirmGeneration())
		env.client.Logout()

		verified, err = env.client.DeviceVerified(t.Context())
		if err != nil || !verified {
			t.Fatalf("expected verified=true after post-logout re-check, got verified=%v err=%v", verified, err)
		}

		if got := env.getHits.Load(); got != 2 {
			t.Fatalf("expected GetDeviceInfo after Logout cleared cache, got %d", got)
		}
	})
}

func TestOwnDeviceConfirmCacheSetDeviceInfoAndClockStep(t *testing.T) {
	t.Run("backward clock jump forces fresh server confirmation", func(t *testing.T) {
		env := newOwnDeviceTestEnv(t)
		env.client.noteOwnDeviceConfirmed("DEV1", env.client.ownDeviceConfirmGeneration())

		env.advance(-5 * time.Second)

		verified, err := env.client.DeviceVerified(t.Context())
		if err != nil || !verified {
			t.Fatalf("expected verified=true on backward clock refresh, got verified=%v err=%v", verified, err)
		}

		if got := env.getHits.Load(); got != 1 {
			t.Fatalf("expected server re-query on backward clock jump, got %d", got)
		}
	})

	t.Run("SetDeviceInfo primes cache and auth or missing-device failure invalidates it", func(t *testing.T) {
		env := newOwnDeviceTestEnv(t)
		oldName := "old-name"
		env.displayName.Store(&oldName)

		// GetDeviceInfo fails, SetDeviceInfo succeeds -> cache is still primed.
		env.failGet.Store(true)
		env.client.applyDeviceName(t.Context())

		if got := env.putHits.Load(); got != 1 {
			t.Fatalf("expected 1 SetDeviceInfo call, got %d", got)
		}

		env.failGet.Store(false)

		verified, err := env.client.DeviceVerified(t.Context())
		if err != nil || !verified {
			t.Fatalf("expected verified=true from SetDeviceInfo cache prime, got verified=%v err=%v", verified, err)
		}

		if got := env.getHits.Load(); got != 1 {
			t.Fatalf("expected no extra GetDeviceInfo after SetDeviceInfo primed cache, got %d", got)
		}

		// GetDeviceInfo succeeds with mismatched name, then SetDeviceInfo returns M_NOT_FOUND
		// -> cache must be invalidated rather than left primed from GetDeviceInfo.
		notFound := "M_NOT_FOUND"
		env.putErrCode.Store(&notFound)
		env.client.applyDeviceName(t.Context())

		if got := env.getHits.Load(); got != 2 {
			t.Fatalf("expected GetDeviceInfo call during applyDeviceName, got %d", got)
		}

		verified, err = env.client.DeviceVerified(t.Context())
		if err != nil || !verified {
			t.Fatalf("expected verified=true after invalidated cache re-query, got verified=%v err=%v", verified, err)
		}

		if got := env.getHits.Load(); got != 3 {
			t.Fatalf("expected GetDeviceInfo re-query after SetDeviceInfo M_NOT_FOUND cleared cache, got %d", got)
		}
	})
}

func TestOwnDeviceConfirmCacheRejectsStaleInFlight(t *testing.T) {
	t.Run("in-flight confirmOwnDevice cannot repopulate cache after Logout", func(t *testing.T) {
		env := newOwnDeviceTestEnv(t)

		inFlight := make(chan struct{})
		release := make(chan struct{})

		var once sync.Once

		hook := func() {
			once.Do(func() {
				close(inFlight)
				<-release
			})
		}
		env.onGet.Store(&hook)

		errCh := make(chan error, 1)

		go func() {
			errCh <- env.client.confirmOwnDevice(t.Context())
		}()

		select {
		case <-inFlight:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for in-flight GetDeviceInfo")
		}

		env.client.Logout()
		close(release)

		err := <-errCh
		if err != nil {
			t.Fatalf("expected in-flight confirmOwnDevice to complete cleanly, got %v", err)
		}

		env.client.ownDeviceConfirmMu.Lock()
		cachedID := env.client.ownDeviceConfirmedID
		env.client.ownDeviceConfirmMu.Unlock()

		if cachedID != "" {
			t.Fatalf("expected stale in-flight confirmOwnDevice not to repopulate cache after Logout, got %q", cachedID)
		}
	})

	t.Run("in-flight confirmOwnDevice cannot repopulate cache after handleSessionExpired", func(t *testing.T) {
		env := newOwnDeviceTestEnv(t)

		inFlight := make(chan struct{})
		release := make(chan struct{})

		var once sync.Once

		hook := func() {
			once.Do(func() {
				close(inFlight)
				<-release
			})
		}
		env.onGet.Store(&hook)

		errCh := make(chan error, 1)

		go func() {
			errCh <- env.client.confirmOwnDevice(t.Context())
		}()

		select {
		case <-inFlight:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for in-flight GetDeviceInfo")
		}

		env.client.handleSessionExpired(ErrAuthExpired)
		close(release)

		err := <-errCh
		if err != nil {
			t.Fatalf("expected in-flight confirmOwnDevice to complete cleanly, got %v", err)
		}

		env.client.ownDeviceConfirmMu.Lock()
		cachedID := env.client.ownDeviceConfirmedID
		env.client.ownDeviceConfirmMu.Unlock()

		if cachedID != "" {
			t.Fatalf("expected stale in-flight confirmOwnDevice not to repopulate cache after session expiry, got %q", cachedID)
		}
	})
}
