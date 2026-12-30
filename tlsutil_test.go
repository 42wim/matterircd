package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
)

func writeTestSelfSignedKeypair(t *testing.T, dir string) (string, string) {
	t.Helper()

	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}

	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	err = os.WriteFile(certPath, certPEM, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(keyPath, keyPEM, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return certPath, keyPath
}

func TestKeypairReloaderLoadAndClose(t *testing.T) {
	certPath, keyPath := writeTestSelfSignedKeypair(t, t.TempDir())

	kpr, err := NewKeypairReloader(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}

	cert, err := kpr.GetCertificateFunc()(nil)
	if err != nil || cert == nil {
		t.Fatalf("GetCertificateFunc() = (%v, %v), want non-nil cert", cert, err)
	}

	// maybeReload succeeds on valid keypair and preserves existing cert on invalid files.
	err = kpr.maybeReload()
	if err != nil {
		t.Fatalf("maybeReload() unexpected error: %v", err)
	}

	err = os.WriteFile(certPath, []byte("corrupt-pem"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = kpr.maybeReload()
	if err == nil {
		t.Fatal("expected maybeReload() to fail on corrupt cert")
	}

	keptCert, err := kpr.GetCertificateFunc()(nil)
	if err != nil || keptCert == nil {
		t.Fatalf("expected previous cert preserved after failed reload, got (%v, %v)", keptCert, err)
	}

	// SIGHUP logs through the structured logger when set, and Close waits for goroutine exit.
	prevLogger := logger
	logBuf := &syncBuffer{}

	l := logrus.New()
	l.SetFormatter(&logrus.TextFormatter{DisableQuote: true})
	l.SetOutput(logBuf)
	logger = logrus.NewEntry(l)

	t.Cleanup(func() { logger = prevLogger })

	kpr.sigCh <- syscall.SIGHUP

	// Wait briefly for the SIGHUP loop to process the corrupt cert reload, then verify Close sync.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && !strings.Contains(logBuf.String(), "Keeping old TLS certificate") {
		time.Sleep(5 * time.Millisecond)
	}

	kpr.Close()
	kpr.Close()

	select {
	case <-kpr.doneCh:
	default:
		t.Fatal("expected Close() to wait until SIGHUP goroutine exited")
	}

	if !strings.Contains(logBuf.String(), "Received SIGHUP") || !strings.Contains(logBuf.String(), "Keeping old TLS certificate") {
		t.Fatalf("expected structured TLS reload logs, got: %s", logBuf.String())
	}
}
