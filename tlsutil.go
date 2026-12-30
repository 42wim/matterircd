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
	doneCh   chan struct{}
	sigCh    chan os.Signal
}

func logTLSInfof(format string, args ...any) {
	if l := logger; l != nil {
		l.Infof(format, args...)

		return
	}

	log.Printf(format, args...)
}

func logTLSWarnf(format string, args ...any) {
	if l := logger; l != nil {
		l.Warnf(format, args...)

		return
	}

	log.Printf(format, args...)
}

func NewKeypairReloader(certPath, keyPath string) (*keypairReloader, error) {
	result := &keypairReloader{
		certPath: certPath,
		keyPath:  keyPath,
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
		sigCh:    make(chan os.Signal, 1),
	}

	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, err
	}

	result.cert = &cert

	signal.Notify(result.sigCh, syscall.SIGHUP)

	go func() {
		defer close(result.doneCh)

		for {
			select {
			case <-result.stopCh:
				return
			case <-result.sigCh:
				select {
				case <-result.stopCh:
					return
				default:
				}

				logTLSInfof("Received SIGHUP, reloading TLS certificate and key from %q and %q", certPath, keyPath)

				err := result.maybeReload()
				if err != nil {
					logTLSWarnf("Keeping old TLS certificate because the new one could not be loaded: %v", err)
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
		<-kpr.doneCh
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
