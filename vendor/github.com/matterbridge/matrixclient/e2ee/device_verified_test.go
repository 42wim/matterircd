package e2ee

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/id"
)

func newTestHelper(t *testing.T) (helper, *crypto.MemoryStore, *atomic.Int32, *atomic.Bool) {
	t.Helper()

	var (
		deviceInfoHits atomic.Int32
		failDeviceInfo atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/_matrix/client/v3/keys/query":
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/_matrix/client/v3/keys/upload":
			_, _ = w.Write([]byte(`{"one_time_key_counts":{"signed_curve25519":50}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/_matrix/client/v3/devices/DEV1":
			deviceInfoHits.Add(1)

			if failDeviceInfo.Load() {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"errcode": "M_NOT_FOUND",
					"error":   "device deleted",
				})

				return
			}

			_ = json.NewEncoder(w).Encode(map[string]string{
				"device_id": "DEV1",
			})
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
	mc.StateStore = mautrix.NewMemoryStateStore()

	memStore := crypto.NewMemoryStore(nil)

	ch, err := cryptohelper.NewCryptoHelper(mc, []byte("test-pickle-key"), memStore)
	if err != nil {
		t.Fatalf("NewCryptoHelper: %v", err)
	}

	err = ch.Init(t.Context())
	if err != nil {
		t.Fatalf("CryptoHelper.Init: %v", err)
	}

	return helper{CryptoHelper: ch, client: mc}, memStore, &deviceInfoHits, &failDeviceInfo
}

func TestHelperDeviceVerifiedWithConfirm(t *testing.T) {
	t.Run("ownDevice check runs before confirm callback", func(t *testing.T) {
		h, memStore, deviceInfoHits, _ := newTestHelper(t)

		err := memStore.PutDevices(t.Context(), h.client.UserID, map[id.DeviceID]*id.Device{})
		if err != nil {
			t.Fatalf("PutDevices: %v", err)
		}

		var confirmCalls atomic.Int32

		verified, err := h.DeviceVerifiedWithConfirm(t.Context(), func(context.Context) error {
			confirmCalls.Add(1)

			return nil
		})
		if err == nil || verified {
			t.Fatalf("expected ownDevice error when device missing from crypto store, got verified=%v err=%v", verified, err)
		}

		if got := confirmCalls.Load(); got != 0 {
			t.Fatalf("expected confirm callback not called when ownDevice fails, got %d", got)
		}

		if got := deviceInfoHits.Load(); got != 0 {
			t.Fatalf("expected 0 GetDeviceInfo calls when ownDevice fails, got %d", got)
		}
	})

	t.Run("uses confirm callback instead of GetDeviceInfo and propagates error", func(t *testing.T) {
		h, memStore, deviceInfoHits, _ := newTestHelper(t)

		ownID := h.Machine().OwnIdentity()
		ownID.Trust = id.TrustStateVerified

		err := memStore.PutDevice(t.Context(), h.client.UserID, ownID)
		if err != nil {
			t.Fatalf("PutDevice: %v", err)
		}

		var confirmCalls atomic.Int32

		verified, err := h.DeviceVerifiedWithConfirm(t.Context(), func(context.Context) error {
			confirmCalls.Add(1)

			return nil
		})
		if err != nil || !verified {
			t.Fatalf("expected verified=true err=nil, got verified=%v err=%v", verified, err)
		}

		if got := confirmCalls.Load(); got != 1 {
			t.Fatalf("expected 1 confirm call, got %d", got)
		}

		if got := deviceInfoHits.Load(); got != 0 {
			t.Fatalf("expected 0 direct GetDeviceInfo calls when confirm is supplied, got %d", got)
		}

		confirmBoom := errors.New("confirm failed")

		verified, err = h.DeviceVerifiedWithConfirm(t.Context(), func(context.Context) error {
			return confirmBoom
		})
		if !errors.Is(err, confirmBoom) || verified {
			t.Fatalf("expected confirmBoom error, got verified=%v err=%v", verified, err)
		}
	})
}

func TestHelperDeviceVerifiedFallback(t *testing.T) {
	h, memStore, deviceInfoHits, failDeviceInfo := newTestHelper(t)

	ownID := h.Machine().OwnIdentity()
	ownID.Trust = id.TrustStateVerified

	err := memStore.PutDevice(t.Context(), h.client.UserID, ownID)
	if err != nil {
		t.Fatalf("PutDevice: %v", err)
	}

	verified, err := h.DeviceVerified(t.Context())
	if err != nil || !verified {
		t.Fatalf("expected verified=true via fallback GetDeviceInfo, got verified=%v err=%v", verified, err)
	}

	if got := deviceInfoHits.Load(); got != 1 {
		t.Fatalf("expected 1 fallback GetDeviceInfo call, got %d", got)
	}

	failDeviceInfo.Store(true)

	verified, err = h.DeviceVerified(t.Context())
	if err == nil || verified {
		t.Fatalf("expected error on fallback GetDeviceInfo 404, got verified=%v err=%v", verified, err)
	}

	if got := deviceInfoHits.Load(); got != 2 {
		t.Fatalf("expected 2 fallback GetDeviceInfo calls, got %d", got)
	}
}
