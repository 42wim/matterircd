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
	"github.com/stretchr/testify/assert"
)

func TestMatrixE2EEDefaultServerInsecureSkipTLSAndPerms(t *testing.T) {
	whoamiHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/_matrix/client/v3/account/whoami", r.URL.Path)
		assert.Equal(t, "Bearer test-secret-token", r.Header.Get("Authorization"))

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
}
