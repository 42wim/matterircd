//go:build goolm

package matrix

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/matterbridge/matrixclient"
	"github.com/matterbridge/matrixclient/e2ee"
)

func storeHash(s string) string {
	sum := sha256.Sum256([]byte(s))

	return hex.EncodeToString(sum[:8])
}

func resolveE2EEDBPath(dir, primaryKey, legacyKey string) string {
	primaryPath := filepath.Join(dir, storeHash(primaryKey)+".db")
	if legacyKey != "" && legacyKey != primaryKey {
		legacyPath := filepath.Join(dir, storeHash(legacyKey)+".db")

		_, err := os.Stat(legacyPath)
		if err == nil {
			_, primaryErr := os.Stat(primaryPath)
			if os.IsNotExist(primaryErr) {
				return legacyPath
			}
		}
	}

	return primaryPath
}

func ensureSecureE2EEDBFile(dbPath string) {
	f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		_ = f.Close()
	}

	err = os.Chmod(dbPath, 0o600)
	if err != nil {
		logger.Warnf("matrix: failed to tighten permissions on %s: %s", dbPath, err)
	}
}

// storeKeys derives the primary (and optional legacy) key-database identifiers
// for an account. Token logins use the stable user and device the token belongs
// to, as the token itself changes when replaced.
func (m *Matrix) storeKeys(ctx context.Context, cred bridge.Credentials, normalizedServer string, skipTLSVerify bool) (string, string, error) {
	if cred.Token == "" {
		primary := cred.Login + "@" + normalizedServer
		legacy := cred.Login + "@" + cred.Server

		return primary, legacy, nil
	}

	mc, err := mautrix.NewClient(normalizedServer, "", cred.Token)
	if err != nil {
		return "", "", fmt.Errorf("matrix: cannot look up token owner: %w", err)
	}

	mc.UserAgent = config.UserAgent

	reqTimeout := 30 * time.Second
	if rc := m.cfg.Current(); rc.ClientTimeout > 0 {
		reqTimeout = time.Duration(rc.ClientTimeout) * time.Second
	}

	var transport *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = dt.Clone()
	} else {
		transport = &http.Transport{}
	}

	dialTimeout := min(reqTimeout, 5*time.Second)
	transport.DialContext = (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext
	transport.TLSHandshakeTimeout = dialTimeout
	transport.ResponseHeaderTimeout = max(reqTimeout, 30*time.Second)

	if skipTLSVerify {
		transport.TLSClientConfig = &tls.Config{
			InsecureSkipVerify: true, //nolint:gosec // Explicitly configured via SkipTLSVerify.
		}
	}

	mc.Client = &http.Client{Transport: transport}

	whoamiCtx, cancel := context.WithTimeout(ctx, reqTimeout)
	defer cancel()

	resp, err := mc.Whoami(whoamiCtx)
	if err != nil {
		return "", "", fmt.Errorf("matrix: cannot look up token owner: %w", err)
	}

	prefix := resp.UserID.String() + "/" + resp.DeviceID.String() + "@"

	return prefix + normalizedServer, prefix + cred.Server, nil
}

func (m *Matrix) encryptionOptions(ctx context.Context, cred bridge.Credentials) ([]matrixclient.Option, error) {
	mxCfg := m.cfg.Matrix()
	if mxCfg.EncryptionDir == "" || mxCfg.EncryptionPickleKey == "" {
		logger.Info("matrix: end-to-end encryption NOT ENABLED - EncryptionDir and EncryptionPickleKey must both be set")

		return nil, nil
	}

	err := os.MkdirAll(mxCfg.EncryptionDir, 0o700)
	if err != nil {
		logger.Errorf("matrix: encryption disabled, cannot create %s: %s", mxCfg.EncryptionDir, err)

		return nil, nil
	}

	chmodErr := os.Chmod(mxCfg.EncryptionDir, 0o700)
	if chmodErr != nil {
		logger.Warnf("matrix: failed to tighten permissions on %s: %s", mxCfg.EncryptionDir, chmodErr)
	}

	server := cmp.Or(cred.Server, mxCfg.DefaultServer)
	normalizedServer := normalizeMatrixServer(server, mxCfg.Insecure)

	primaryKey, legacyKey, err := m.storeKeys(ctx, cred, normalizedServer, mxCfg.SkipTLSVerify)
	if err != nil {
		return nil, err
	}

	dbPath := resolveE2EEDBPath(mxCfg.EncryptionDir, primaryKey, legacyKey)
	ensureSecureE2EEDBFile(dbPath)

	return []matrixclient.Option{e2ee.Factory(e2ee.Config{
		DBPath:    dbPath,
		PickleKey: []byte(mxCfg.EncryptionPickleKey),
		OnDecryptError: func(ev *event.Event, err error) {
			logger.Warnf("matrix: cannot decrypt %s in %s: %s", ev.ID, m.roomLabel(ev.RoomID), err)
		},
	})}, nil
}
