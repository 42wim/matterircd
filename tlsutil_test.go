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
	"syscall"
	"testing"
	"time"
)

func TestKeypairReloaderLoadAndClose(t *testing.T) {
	dir := t.TempDir()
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

	// Close waits for the SIGHUP goroutine and ignores buffered signals after stop.
	kpr.sigCh <- syscall.SIGHUP

	kpr.Close()
	kpr.Close()

	select {
	case <-kpr.doneCh:
	default:
		t.Fatal("expected Close() to wait until SIGHUP goroutine exited")
	}
}
