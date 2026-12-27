//go:build goolm

package matrix

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/stretchr/testify/assert"
)

func TestMatrixE2EEDefaultServerInsecureSkipTLSAndPerms(t *testing.T) {
	origUA := config.UserAgent
	config.UserAgent = "matterircd/test"

	t.Cleanup(func() { config.UserAgent = origUA })

	whoamiHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/_matrix/client/v3/account/whoami", r.URL.Path)
		assert.Equal(t, "Bearer test-secret-token", r.Header.Get("Authorization"))
		assert.Equal(t, config.UserAgent, r.Header.Get("User-Agent"))

		w.Header().Set("Content-Type", "application/json")

		err := json.NewEncoder(w).Encode(map[string]string{
			"user_id":   "@alice:example.com",
			"device_id": "DEV123",
		})
		assert.NoError(t, err)
	})

	t.Run("token login with DefaultServer and Insecure normalizes scheme and tightens permissions", func(t *testing.T) {
		srv := httptest.NewServer(whoamiHandler)
		t.Cleanup(srv.Close)

		hostPort := strings.TrimPrefix(srv.URL, "http://")
		encDir := filepath.Join(t.TempDir(), "e2ee")

		err := os.MkdirAll(encDir, 0o755)
		if err != nil {
			t.Fatal(err)
		}

		// Force looser permissions on existing dir to verify Chmod tightens it to 0700.
		err = os.Chmod(encDir, 0o755)
		if err != nil {
			t.Fatal(err)
		}

		tomlCfg := "[matrix]\n" +
			"DefaultServer = \"" + hostPort + "\"\n" +
			"Insecure = true\n" +
			"EncryptionDir = \"" + filepath.ToSlash(encDir) + "\"\n" +
			"EncryptionPickleKey = \"pickle-secret\"\n"
		m := &Matrix{cfg: loadTestConfig(t, tomlCfg)}

		opts, err := m.encryptionOptions(t.Context(), bridge.Credentials{Token: "test-secret-token"})
		if err != nil {
			t.Fatalf("encryptionOptions failed: %v", err)
		}

		assert.Len(t, opts, 1)

		dirInfo, err := os.Stat(encDir)
		if err != nil {
			t.Fatal(err)
		}

		assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())

		expectedDB := filepath.Join(encDir, storeHash("@alice:example.com/DEV123@http://"+hostPort)+".db")

		dbInfo, err := os.Stat(expectedDB)
		if err != nil {
			t.Fatalf("expected E2EE DB at %s: %v", expectedDB, err)
		}

		assert.Equal(t, os.FileMode(0o600), dbInfo.Mode().Perm())
	})

	t.Run("token login respects SkipTLSVerify for self-signed homeserver", func(t *testing.T) {
		srv := httptest.NewTLSServer(whoamiHandler)
		t.Cleanup(srv.Close)

		encDir := filepath.Join(t.TempDir(), "e2ee-tls")
		tomlCfg := "[matrix]\n" +
			"DefaultServer = \"" + srv.URL + "\"\n" +
			"SkipTLSVerify = true\n" +
			"EncryptionDir = \"" + filepath.ToSlash(encDir) + "\"\n" +
			"EncryptionPickleKey = \"pickle-secret\"\n"
		m := &Matrix{cfg: loadTestConfig(t, tomlCfg)}

		opts, err := m.encryptionOptions(t.Context(), bridge.Credentials{Token: "test-secret-token"})
		if err != nil {
			t.Fatalf("encryptionOptions with SkipTLSVerify failed: %v", err)
		}

		assert.Len(t, opts, 1)
	})

	t.Run("password login uses DefaultServer consistently and preserves legacy DB", func(t *testing.T) {
		encDir := filepath.Join(t.TempDir(), "e2ee-pw")

		err := os.MkdirAll(encDir, 0o700)
		if err != nil {
			t.Fatal(err)
		}

		// Without legacy DB, DefaultServer produces the same hash as explicit cred.Server.
		primary := resolveE2EEDBPath(encDir, "alice@matrix.org", "alice@")
		assert.Equal(t, filepath.Join(encDir, storeHash("alice@matrix.org")+".db"), primary)

		// If legacy DB already exists, keep using it so existing E2EE keys are not orphaned.
		legacyPath := filepath.Join(encDir, storeHash("alice@")+".db")

		err = os.WriteFile(legacyPath, []byte("legacy"), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		reused := resolveE2EEDBPath(encDir, "alice@matrix.org", "alice@")
		assert.Equal(t, legacyPath, reused)
	})

	t.Run("relative E2EE DB path opens SQLite and Logout does not deadlock", func(t *testing.T) {
		t.Chdir(t.TempDir())

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")

			switch r.URL.Path {
			case "/_matrix/client/v3/account/whoami":
				_ = json.NewEncoder(w).Encode(map[string]string{
					"user_id":   "@alice:example.com",
					"device_id": "DEVREL",
				})
			case "/_matrix/client/v3/keys/upload":
				_, _ = w.Write([]byte(`{"one_time_key_counts":{"signed_curve25519":50}}`))
			case "/_matrix/client/v3/keys/query":
				_, _ = w.Write([]byte(`{"device_keys":{}}`))
			case "/_matrix/client/v3/sync":
				<-r.Context().Done()
			default:
				_, _ = w.Write([]byte(`{}`))
			}
		}))
		t.Cleanup(srv.Close)

		tomlCfg := "[matrix]\n" +
			"EncryptionDir = \"rel-e2ee\"\n" +
			"EncryptionPickleKey = \"test-pickle-key\"\n"
		cfg := loadTestConfig(t, tomlCfg)

		br, mc, err := New(t.Context(), cfg, bridge.Credentials{
			Server: srv.URL,
			Token:  "test-secret-token",
		}, make(chan *bridge.Event, 1), func() {})
		if err != nil {
			t.Fatalf("matrix.New with relative EncryptionDir failed: %v", err)
		}

		assert.True(t, mc.Encrypted())
		assert.Equal(t, srv.URL+"/_matrix/client/v1/media/download/example.com/abc", mc.DownloadURL("mxc://example.com/abc"))

		err = br.Logout(t.Context())
		assert.NoError(t, err)
	})
}
