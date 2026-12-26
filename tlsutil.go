package main

import (
	"crypto/tls"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"
)

type keypairReloader struct {
	certMu   sync.RWMutex
	cert     *tls.Certificate
	certPath string
	keyPath  string
	stopOnce sync.Once
	stopCh   chan struct{}
	sigCh    chan os.Signal
}

func NewKeypairReloader(certPath, keyPath string) (*keypairReloader, error) {
	result := &keypairReloader{
		certPath: certPath,
		keyPath:  keyPath,
		stopCh:   make(chan struct{}),
		sigCh:    make(chan os.Signal, 1),
	}

	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, err
	}

	result.cert = &cert

	signal.Notify(result.sigCh, syscall.SIGHUP)

	go func() {
		for {
			select {
			case <-result.stopCh:
				return
			case <-result.sigCh:
				log.Printf("Received SIGHUP, reloading TLS certificate and key from %q and %q", certPath, keyPath)

				err := result.maybeReload()
				if err != nil {
					log.Printf("Keeping old TLS certificate because the new one could not be loaded: %v", err)
				}
			}
		}
	}()

	return result, nil
}

func (kpr *keypairReloader) Close() {
	if kpr == nil {
		return
	}

	kpr.stopOnce.Do(func() {
		signal.Stop(kpr.sigCh)
		close(kpr.stopCh)
	})
}

func (kpr *keypairReloader) maybeReload() error {
	newCert, err := tls.LoadX509KeyPair(kpr.certPath, kpr.keyPath)
	if err != nil {
		return err
	}

	kpr.certMu.Lock()
	defer kpr.certMu.Unlock()

	kpr.cert = &newCert

	return nil
}

func (kpr *keypairReloader) GetCertificateFunc() func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return func(clientHello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		kpr.certMu.RLock()
		defer kpr.certMu.RUnlock()

		return kpr.cert, nil
	}
}
