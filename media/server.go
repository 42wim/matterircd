package media

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/42wim/matterircd/config"
)

const (
	httpReadHeaderTimeout = 5 * time.Second
	httpReadTimeout       = 10 * time.Second
	httpWriteTimeout      = 2 * time.Minute
	httpIdleTimeout       = 60 * time.Second
	httpShutdownTimeout   = 5 * time.Second
	httpMaxHeaderBytes    = 16 << 10
)

// TLSFallback supplies global TLS paths and an optional reloadable certificate
// provider when [media] TLS is enabled without dedicated cert/key overrides.
type TLSFallback struct {
	Dir        string
	Cert       string
	Key        string
	LoadCertFn func(certPath, keyPath string) (func(*tls.ClientHelloInfo) (*tls.Certificate, error), func(), error)
}

type serverListenConfig struct {
	bind     string
	useTLS   bool
	certPath string
	keyPath  string
}

// ListenAddr returns the bound address of the active HTTP server, or "" if stopped.
func (m *Manager) ListenAddr() string {
	m.srvMu.Lock()
	defer m.srvMu.Unlock()

	return m.listenAdr
}

// ApplyConfig starts, restarts, updates, or stops the media HTTP server to match mc.
func (m *Manager) ApplyConfig(mc config.MediaConfig, tlsFallback TLSFallback) error {
	m.srvMu.Lock()
	defer m.srvMu.Unlock()

	if !mc.Enabled {
		m.stopServerLocked()

		return nil
	}

	listenCfg := resolveListenConfig(mc, tlsFallback)
	if m.srv != nil && m.srvCfg == listenCfg {
		m.mu.Lock()
		m.applyRegistryConfigLocked(mc, m.listenAdr)
		m.ensureSweeperLocked()
		m.mu.Unlock()

		return nil
	}

	// Validate and load TLS credentials before touching any healthy running listener.
	tlsCfg, tlsCloser, err := prepareMediaTLS(listenCfg, tlsFallback.LoadCertFn)
	if err != nil {
		if m.logger != nil {
			m.logger.WithError(err).Errorf("media: failed to configure TLS for HTTP server on %s", listenCfg.bind)
		}

		if m.srv == nil {
			m.disableAndWaitLocked()
		}

		return err
	}

	if m.srv != nil && bindsMayConflict(m.srvCfg.bind, m.listenAdr, listenCfg.bind) {
		return m.applySameBindLocked(mc, listenCfg, tlsCfg, tlsCloser)
	}

	return m.applyNewBindLocked(mc, listenCfg, tlsCfg, tlsCloser)
}

func (m *Manager) applyNewBindLocked(
	mc config.MediaConfig,
	listenCfg serverListenConfig,
	tlsCfg *tls.Config,
	tlsCloser func(),
) error {
	ln, listenErr := listenWithTLS(listenCfg.bind, tlsCfg)
	if listenErr != nil {
		if tlsCloser != nil {
			tlsCloser()
		}

		if m.logger != nil {
			m.logger.WithError(listenErr).Errorf("media: failed to bind HTTP server on %s", listenCfg.bind)
		}

		if m.srv == nil {
			m.disableAndWaitLocked()
		}

		return listenErr
	}

	if m.srv != nil {
		if m.logger != nil {
			m.logger.Infof("media: listener config changed, restarting HTTP server on %s", listenCfg.bind)
		}

		m.stopListenerOnlyLocked()
	}

	m.startServerLocked(mc, listenCfg, ln, tlsCloser)

	return nil
}

func (m *Manager) applySameBindLocked(
	mc config.MediaConfig,
	listenCfg serverListenConfig,
	tlsCfg *tls.Config,
	tlsCloser func(),
) error {
	if m.logger != nil {
		m.logger.Infof("media: listener config changed, restarting HTTP server on %s", listenCfg.bind)
	}

	m.stopListenerOnlyLocked()

	ln, err := listenWithTLS(listenCfg.bind, tlsCfg)
	if err != nil {
		if tlsCloser != nil {
			tlsCloser()
		}

		if m.logger != nil {
			m.logger.WithError(err).Errorf("media: failed to bind HTTP server on %s", listenCfg.bind)
		}

		m.disableAndWaitLocked()

		return err
	}

	m.startServerLocked(mc, listenCfg, ln, tlsCloser)

	return nil
}

func (m *Manager) disableAndWaitLocked() {
	m.mu.Lock()
	m.disableLocked()
	m.mu.Unlock()
	m.wg.Wait()
}

func (m *Manager) startServerLocked(
	mc config.MediaConfig,
	listenCfg serverListenConfig,
	ln net.Listener,
	tlsCloser func(),
) {
	actualAddr := ln.Addr().String()

	m.mu.Lock()
	m.applyRegistryConfigLocked(mc, actualAddr)
	m.ensureSweeperLocked()
	m.mu.Unlock()

	srv := &http.Server{
		Addr:              actualAddr,
		Handler:           m,
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       httpIdleTimeout,
		MaxHeaderBytes:    httpMaxHeaderBytes,
	}

	serveDone := make(chan struct{})

	m.srv = srv
	m.ln = ln
	m.serveDone = serveDone
	m.srvCfg = listenCfg
	m.tlsCloser = tlsCloser
	m.listenAdr = actualAddr

	if m.logger != nil {
		proto := "HTTP"
		if listenCfg.useTLS {
			proto = "HTTPS"
		}

		m.logger.Infof("enabling media server: starting %s server on %s", proto, actualAddr)
	}

	go func(s *http.Server, l net.Listener, done chan struct{}) {
		serveErr := s.Serve(l)

		close(done)

		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			m.handleUnexpectedServeExit(s, serveErr)
		}
	}(srv, ln, serveDone)
}

func (m *Manager) handleUnexpectedServeExit(s *http.Server, serveErr error) {
	if m.logger != nil {
		m.logger.WithError(serveErr).Error("media: HTTP server exited unexpectedly")
	}

	m.srvMu.Lock()
	defer m.srvMu.Unlock()

	if m.srv != s {
		return
	}

	m.srv = nil
	m.ln = nil
	m.serveDone = nil
	m.listenAdr = ""

	if m.tlsCloser != nil {
		m.tlsCloser()
		m.tlsCloser = nil
	}

	m.mu.Lock()
	m.disableLocked()
	m.mu.Unlock()

	_ = s.Close()
}

// Stop shuts down the HTTP server, cancels active downloads, and clears all cached data.
func (m *Manager) Stop() {
	m.srvMu.Lock()
	defer m.srvMu.Unlock()

	m.stopServerLocked()
}

func (m *Manager) stopListenerOnlyLocked() {
	if m.srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
		err := m.srv.Shutdown(ctx)

		cancel()

		if err != nil {
			if m.logger != nil {
				m.logger.WithError(err).Error("media: failed to gracefully shutdown HTTP server")
			}

			_ = m.srv.Close()
		}

		m.srv = nil
	}

	if m.ln != nil {
		_ = m.ln.Close()
		m.ln = nil
	}

	if m.serveDone != nil {
		<-m.serveDone
		m.serveDone = nil
	}

	if m.tlsCloser != nil {
		m.tlsCloser()
		m.tlsCloser = nil
	}

	m.listenAdr = ""
}

func (m *Manager) stopServerLocked() {
	if m.srv != nil && m.logger != nil {
		m.logger.Infof("disabling media server: shutting down HTTP server on %s", m.listenAdr)
	}

	// Cancel in-flight downloads and reject new requests before Shutdown so active
	// ServeHTTP handlers unblock immediately instead of stalling httpShutdownTimeout.
	m.mu.Lock()
	m.disableLocked()
	m.mu.Unlock()

	m.stopListenerOnlyLocked()
	m.wg.Wait()
}

func (m *Manager) ensureSweeperLocked() {
	if m.sweepCancel != nil {
		return
	}

	sweepCtx, cancel := context.WithCancel(m.sessionCtx)
	m.sweepCancel = cancel

	m.wg.Go(func() {
		ticker := time.NewTicker(sweepInterval)
		defer ticker.Stop()

		for {
			select {
			case <-sweepCtx.Done():
				return
			case <-ticker.C:
				m.sweepExpired()
			}
		}
	})
}

func resolveListenConfig(mc config.MediaConfig, fallback TLSFallback) serverListenConfig {
	bind := strings.TrimSpace(mc.Bind)
	if bind == "" {
		bind = config.DefaultMediaBind
	}

	cfg := serverListenConfig{
		bind:   bind,
		useTLS: mc.TLS,
	}

	if !mc.TLS {
		return cfg
	}

	tlsDir := fallback.Dir
	if tlsDir == "" {
		tlsDir = "."
	}

	certPath := filepath.Join(tlsDir, "cert.pem")
	keyPath := filepath.Join(tlsDir, "key.pem")

	if fallback.Cert != "" {
		certPath = fallback.Cert
	}

	if fallback.Key != "" {
		keyPath = fallback.Key
	}

	if mc.TLSCert != "" {
		certPath = mc.TLSCert
	}

	if mc.TLSKey != "" {
		keyPath = mc.TLSKey
	}

	cfg.certPath = certPath
	cfg.keyPath = keyPath

	return cfg
}

func isWildcardHost(host string) bool {
	return host == "" || host == "0.0.0.0" || host == "::"
}

func bindsMayConflict(oldBind, oldActual, newBind string) bool {
	newHost, newPort, err := net.SplitHostPort(newBind)
	if err != nil || newPort == "" || newPort == "0" {
		return false
	}

	if oldBind == newBind || oldActual == newBind {
		return true
	}

	for _, prev := range []string{oldActual, oldBind} {
		oldHost, oldPort, prevErr := net.SplitHostPort(prev)
		if prevErr != nil || oldPort != newPort {
			continue
		}

		if oldHost == newHost || isWildcardHost(oldHost) || isWildcardHost(newHost) {
			return true
		}
	}

	return false
}

func prepareMediaTLS(
	cfg serverListenConfig,
	loadCertFn func(certPath, keyPath string) (func(*tls.ClientHelloInfo) (*tls.Certificate, error), func(), error),
) (*tls.Config, func(), error) {
	if !cfg.useTLS {
		return nil, nil, nil
	}

	if loadCertFn != nil {
		getCert, closer, err := loadCertFn(cfg.certPath, cfg.keyPath)
		if err != nil {
			return nil, nil, fmt.Errorf("load media TLS keypair (%q, %q): %w", cfg.certPath, cfg.keyPath, err)
		}

		return &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: getCert,
		}, closer, nil
	}

	cert, err := tls.LoadX509KeyPair(cfg.certPath, cfg.keyPath)
	if err != nil {
		return nil, nil, fmt.Errorf("load media TLS keypair (%q, %q): %w", cfg.certPath, cfg.keyPath, err)
	}

	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	}, nil, nil
}

func listenWithTLS(bind string, tlsCfg *tls.Config) (net.Listener, error) {
	if tlsCfg == nil {
		return net.Listen("tcp", bind)
	}

	return tls.Listen("tcp", bind, tlsCfg)
}
