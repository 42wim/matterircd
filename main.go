package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/media"
	irckit "github.com/42wim/matterircd/mm-go-irckit"
	"github.com/google/gops/agent"
	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"

	_ "net/http/pprof" //nolint:gosec
)

var (
	project = "matterircd"
	version = "0.38.0-dev"
	githash string
	logger  *logrus.Entry
	cfg     *config.Config

	LastViewedSaveDBs map[string]*bolt.DB
)

//nolint:funlen
func main() {
	ourlog := logrus.New()
	ourlog.Formatter = &prefixed.TextFormatter{
		PrefixPadding: 11,
		DisableColors: false,
		FullTimestamp: true,
	}
	logger = ourlog.WithFields(logrus.Fields{"prefix": project})
	config.SetLogger(logger)
	setAILogger(logger)

	// config related. instantiate a new config.Config to store flags
	flagConfig := flag.String("conf", "matterircd.toml", "config file")

	// bools for showing version/enabling debug
	flagVersion := flag.Bool("version", false, "show version")
	flag.Bool("debug", false, "enable debug logging")

	// bind related cfg
	flag.String("bind", "127.0.0.1:6667", "interface:port to bind to, or a path to bind to a Unix socket.")

	// TLS related cfg
	flag.String("tlsbind", "", "interface:port to bind to. (e.g 127.0.0.1:6697)")
	flag.String("tlsdir", ".", "directory to look for key.pem and cert.pem.")

	// profiling related cfg
	flag.String("profilingbind", "127.0.0.1:6060", "interface:port to bind the profiling server to.")

	// log redaction
	flag.String("redact-logs", "off", "redact sensitive content in logs: off, content, users, or all")

	pflag.CommandLine.AddGoFlagSet(flag.CommandLine)
	pflag.Parse()

	if *flagVersion {
		fmt.Printf("%s %s %s %s\n", project, version, githash, buildFeatures())
		return
	}

	if tags := buildTags(); tags != "" {
		logger.Infof("Running version %s %s %s", version, githash, tags)
	} else {
		logger.Infof("Running version %s %s", version, githash)
	}

	if strings.Contains(version, "-dev") {
		logger.Infof("WARNING: THIS IS A DEVELOPMENT VERSION. Things may break.")
	}

	userAgent := project + "/" + version
	if githash != "" {
		userAgent = userAgent + " (" + githash + ")"
	}

	config.UserAgent = userAgent
	setAIUserAgent(userAgent)

	// Attempt to load values from the config file
	var err error

	cfg, err = config.Load(*flagConfig, pflag.CommandLine)
	if err != nil {
		logger.Fatal(err)
	}

	rc := cfg.Current()
	if strings.TrimSpace(rc.Bind) == "" && strings.TrimSpace(rc.TLSBind) == "" {
		cfg.Close()
		logger.Fatal("no IRC listener configured (both Bind and TLSBind are empty)")
	}

	// Setup live-reloading subsystems
	stopLogReload := setupLogReloadHook(cfg)
	defer stopLogReload()

	stopProfiling := setupProfilingReloadHook(cfg)
	defer stopProfiling()

	stopMedia := setupMediaReloadHook(cfg)
	defer stopMedia()

	stopGops := setupGopsReloadHook(cfg)
	defer stopGops()

	stopSignals := setupSignalHandling(cfg)
	defer stopSignals()

	defer cfg.Close()

	irckit.SetLogger(logger)

	// We bind before starting goroutines so port conflicts are caught instantly.
	tlsSocket, closeTLSReloader, stdSocket := bindIRCListeners(rc)
	if closeTLSReloader != nil {
		defer closeTLSReloader()
	}

	openedDBs, protoDBs, boundFiles, err := openProtoDBs(rc, config.DefaultLastViewedSaveFile)
	if err != nil {
		closeListeners(tlsSocket, stdSocket)
		logger.Fatal(err)
	}

	stopDBReload := setupDBReloadHook(cfg, boundFiles)
	defer stopDBReload()

	defer func() {
		for _, db := range openedDBs {
			_ = db.Close()
		}
	}()

	LastViewedSaveDBs = protoDBs

	curRC := cfg.Current()
	initAI(logger, curRC.AI, curRC.EffectiveRedactMessageLogs())

	stopCh := make(chan struct{})
	tracker := newConnTracker()

	var acceptWg sync.WaitGroup

	startListeners(rc, tlsSocket, stdSocket, stopCh, tracker, &acceptWg)

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	sig := <-sigChan
	signal.Stop(sigChan)
	logger.Infof("received %s signal, shutting down...", sig)

	stopSignals()
	cfg.Close()

	close(stopCh)
	closeListeners(tlsSocket, stdSocket)

	acceptWg.Wait()
	drainActiveConnections(tracker, shutdownDrainTimeout)
}

func bindIRCListeners(rc *config.RuntimeConfig) (net.Listener, func(), net.Listener) {
	var (
		tlsSocket        net.Listener
		closeTLSReloader func()
	)

	if strings.TrimSpace(rc.TLSBind) != "" {
		tlsSocket, closeTLSReloader = tlsbind()
	}

	bind := strings.TrimSpace(rc.Bind)
	if bind == "" {
		return tlsSocket, closeTLSReloader, nil
	}

	// Backwards compatible: Bind standard socket synchronously (if configured)
	network := "tcp"
	if strings.ContainsRune(bind, os.PathSeparator) {
		network = "unix"
	}

	stdSocket, err := net.Listen(network, bind)
	if err != nil {
		closeListeners(tlsSocket)

		if closeTLSReloader != nil {
			closeTLSReloader()
		}

		logger.Fatal(err)
	}

	return tlsSocket, closeTLSReloader, stdSocket
}

func startListeners(
	rc *config.RuntimeConfig,
	tlsSocket, stdSocket net.Listener,
	stopCh <-chan struct{},
	tracker *connTracker,
	acceptWg *sync.WaitGroup,
) {
	if tlsSocket != nil {
		logger.Infof("Listening on %s (TLS)", rc.TLSBind)

		acceptWg.Go(func() {
			start(tlsSocket, stopCh, tracker)
		})
	}

	if stdSocket != nil {
		logger.Infof("Listening on %s", rc.Bind)

		acceptWg.Go(func() {
			start(stdSocket, stopCh, tracker)
		})
	}
}

func closeListeners(listeners ...net.Listener) {
	for _, ln := range listeners {
		if ln != nil {
			_ = ln.Close()
		}
	}
}

var dbProtocols = []string{
	"mattermost", "matrix", "slack", "msteams",
	"googlechat", "rocketchat", "signal", "whatsapp",
}

func cleanDBPath(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}

	return filepath.Clean(trimmed)
}

func dbPathKey(path string) string {
	cleaned := cleanDBPath(path)
	if cleaned == "" {
		return ""
	}

	abs, err := filepath.Abs(cleaned)
	if err != nil {
		return cleaned
	}

	return abs
}

func openProtoDBs(rc *config.RuntimeConfig, defaultFile string) (map[string]*bolt.DB, map[string]*bolt.DB, map[string]string, error) {
	protoFiles := resolveProtoDBFiles(rc, defaultFile)
	openedDBs := make(map[string]*bolt.DB)
	protoDBs := make(map[string]*bolt.DB, len(dbProtocols)+1)

	for _, proto := range dbProtocols {
		filePath, ok := protoFiles[proto]
		if !ok || filePath == "" {
			continue
		}

		key := dbPathKey(filePath)

		db, exists := openedDBs[key]
		if !exists {
			var openErr error

			db, openErr = bolt.Open(filePath, 0o600, &bolt.Options{Timeout: 1 * time.Second})
			if openErr != nil {
				for _, opened := range openedDBs {
					_ = opened.Close()
				}

				return nil, nil, nil, fmt.Errorf("failed to open database %s (%s): %w", filePath, proto, openErr)
			}

			openedDBs[key] = db
		}

		protoDBs[proto] = db
	}

	boundFiles := resolveBoundProtoDBPaths(rc, protoFiles, defaultFile)

	for _, proto := range dbProtocols {
		if _, ok := protoDBs[proto]; ok {
			continue
		}

		if path := boundFiles[proto]; path != "" {
			protoDBs[proto] = openedDBs[dbPathKey(path)]
		} else {
			protoDBs[proto] = nil
		}
	}

	protoDBs["default"] = defaultProtoDB(protoDBs)

	return openedDBs, protoDBs, boundFiles, nil
}

func defaultProtoDB(protoDBs map[string]*bolt.DB) *bolt.DB {
	for _, proto := range dbProtocols {
		if db, ok := protoDBs[proto]; ok && db != nil {
			return db
		}
	}

	return nil
}

func resolveProtoDBFiles(rc *config.RuntimeConfig, defaultFile string) map[string]string {
	files := make(map[string]string, len(dbProtocols))

	for _, proto := range dbProtocols {
		if rc.BridgeDisabled(proto) {
			continue
		}

		files[proto] = cleanDBPath(rc.EffectiveLastViewedSaveFile(proto, defaultFile))
	}

	return files
}

// resolveBoundProtoDBPaths maps each protocol to the startup-opened BoltDB path
// it can safely bind to: enabled protocols bind to their opened file, and
// startup-disabled protocols bind only if their effective path was already
// opened by another enabled protocol (e.g., a shared LastViewedSaveFile).
// Protocols whose per-protocol DB was not opened at startup are omitted ("").
func resolveBoundProtoDBPaths(rc *config.RuntimeConfig, openedFiles map[string]string, defaultFile string) map[string]string {
	openedPaths := make(map[string]struct{}, len(openedFiles))
	bound := make(map[string]string, len(dbProtocols))

	for proto, rawPath := range openedFiles {
		path := cleanDBPath(rawPath)
		if path != "" {
			openedPaths[dbPathKey(path)] = struct{}{}
			bound[proto] = path
		}
	}

	for _, proto := range dbProtocols {
		if _, ok := bound[proto]; ok {
			continue
		}

		target := cleanDBPath(rc.EffectiveLastViewedSaveFile(proto, defaultFile))
		if _, alreadyOpen := openedPaths[dbPathKey(target)]; alreadyOpen {
			bound[proto] = target
		}
	}

	return bound
}

func setupDBReloadHook(cfg *config.Config, openedFiles map[string]string) func() {
	type dbWatcher struct {
		name        string
		startupPath string
		startupKey  string
		lastWarned  atomic.Value
	}

	watchers := make([]*dbWatcher, 0, len(dbProtocols))
	for _, proto := range dbProtocols {
		startupPath := cleanDBPath(openedFiles[proto])
		w := &dbWatcher{
			name:        proto,
			startupPath: startupPath,
			startupKey:  dbPathKey(startupPath),
		}
		w.lastWarned.Store("")
		watchers = append(watchers, w)
	}

	return cfg.RegisterReloadHook(func(newRC *config.RuntimeConfig) {
		for _, w := range watchers {
			if newRC.BridgeDisabled(w.name) {
				w.lastWarned.Store("")

				continue
			}

			next := cleanDBPath(newRC.EffectiveLastViewedSaveFile(w.name, config.DefaultLastViewedSaveFile))
			nextKey := dbPathKey(next)

			if nextKey == w.startupKey {
				w.lastWarned.Store("")

				continue
			}

			if prev, _ := w.lastWarned.Swap(nextKey).(string); prev == nextKey {
				continue
			}

			if w.startupPath == "" {
				logger.Warnf("%s was enabled after startup with LastViewedSaveFile %q, a matterircd restart is required to open its database", w.name, next)
			} else {
				logger.Warnf("%s.LastViewedSaveFile changed from %q to %q, a matterircd restart is required for it to take effect", w.name, w.startupPath, next)
			}
		}
	})
}

func resolveMainLogLevel(rc *config.RuntimeConfig) (logrus.Level, string, string) {
	switch {
	case rc.Trace:
		return logrus.TraceLevel, "trace", "enabling trace"
	case rc.Debug:
		return logrus.DebugLevel, "debug", "enabling debug"
	default:
		return logrus.InfoLevel, "info", ""
	}
}

func setupLogReloadHook(cfg *config.Config) func() {
	var (
		mu          sync.Mutex
		initialized bool
		lastLevel   logrus.Level
		lastRedact  config.RedactLogLevel
	)

	setLogLevels := func(rc *config.RuntimeConfig) {
		mu.Lock()
		defer mu.Unlock()

		level, ircLevel, announce := resolveMainLogLevel(rc)
		redact := rc.EffectiveRedactMessageLogs()
		levelChanged := !initialized || lastLevel != level
		redactChanged := !initialized || lastRedact != redact

		if !levelChanged && !redactChanged {
			return
		}

		wasInitialized := initialized
		initialized = true
		lastLevel = level
		lastRedact = redact

		if levelChanged {
			if announce != "" {
				logger.Info(announce)
			}

			config.SetLogLevel(level)
			irckit.SetLogLevel(ircLevel)
		}

		if redactChanged {
			setAIRedactMessageLogs(redact.Enabled())

			if redact.Enabled() {
				logger.Infof("enabling message log redaction (level: %s)", redact)
			} else if wasInitialized {
				logger.Info("disabling message log redaction")
			}
		}
	}

	setLogLevels(cfg.Current())

	return cfg.RegisterReloadHook(setLogLevels)
}

const (
	// Sample blocking events averaging 1 per millisecond and 1% of contended
	// mutexes so leaving Profiling enabled stays low-overhead while still
	// capturing real stalls and lock contention.
	blockProfileRateNs   = int(time.Millisecond)
	mutexProfileFraction = 100

	profilingReadHeaderTimeout = 3 * time.Second
	profilingIdleTimeout       = 60 * time.Second
	profilingShutdownTimeout   = 5 * time.Second
	profilingMaxHeaderBytes    = 16 << 10
	shutdownDrainTimeout       = 10 * time.Second
)

var minProfilingSummaryInterval = 10 * time.Second

func shutdownProfilingServer(srv *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), profilingShutdownTimeout)
	defer cancel()

	err := srv.Shutdown(ctx)
	if err != nil {
		logger.WithError(err).Error("profiling: Failed to gracefully shutdown server")

		_ = srv.Close()
	}
}

func handleProfilingStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)

		return
	}

	snap := irckit.CollectProfilingSnapshot()

	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		http.Error(w, "failed to encode profiling stats", http.StatusInternalServerError)

		return
	}

	data = append(data, '\n')

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))

	if r.Method == http.MethodHead {
		return
	}

	_, _ = w.Write(data)
}

func newProfilingHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/stats", handleProfilingStats)
	mux.HandleFunc("/debug/pprof/", func(w http.ResponseWriter, r *http.Request) {
		irckit.RecordProfilingScrape()
		http.DefaultServeMux.ServeHTTP(w, r)
	})
	mux.Handle("/", http.DefaultServeMux)

	return mux
}

func startProfilingSummaryLoop(interval time.Duration) (chan struct{}, chan struct{}) {
	if interval <= 0 {
		interval = minProfilingSummaryInterval
	}

	stop := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)

		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		prev := irckit.CollectProfilingSnapshot()

		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				cur := irckit.CollectProfilingSnapshot()
				logger.Info(irckit.FormatProfilingSummary(prev, cur))
				prev = cur
			}
		}
	}()

	return stop, done
}

type profilingController struct {
	// Lock order: opMu serializes apply/stop and always precedes mu.
	// mu guards state fields only and must never be held across blocking
	// shutdown or wait operations, so handleUnexpectedServeExit cannot deadlock.
	opMu            sync.Mutex
	mu              sync.Mutex
	stopped         bool
	server          *http.Server
	ln              net.Listener
	serveDone       chan struct{}
	serveWG         sync.WaitGroup
	bindAddr        string
	actualAddr      string
	summaryStop     chan struct{}
	summaryDone     chan struct{}
	summaryInterval time.Duration
}

func (p *profilingController) startServerLocked(bindAddr string) {
	ln, err := net.Listen("tcp", bindAddr)
	if err != nil {
		logger.WithError(err).Errorf("profiling: Failed to bind HTTP server on %s", bindAddr)

		return
	}

	actualAddr := ln.Addr().String()
	logger.Infof("enabling profiling: starting HTTP server: %s", actualAddr)
	runtime.SetBlockProfileRate(blockProfileRateNs)
	runtime.SetMutexProfileFraction(mutexProfileFraction)

	srv := &http.Server{
		Addr:              actualAddr,
		Handler:           newProfilingHandler(),
		ReadHeaderTimeout: profilingReadHeaderTimeout,
		IdleTimeout:       profilingIdleTimeout,
		MaxHeaderBytes:    profilingMaxHeaderBytes,
	}

	serveDone := make(chan struct{})

	p.mu.Lock()
	p.server = srv
	p.ln = ln
	p.serveDone = serveDone
	p.bindAddr = bindAddr
	p.actualAddr = actualAddr
	p.mu.Unlock()

	p.serveWG.Add(1)

	go func(s *http.Server, l net.Listener, done chan struct{}) {
		defer p.serveWG.Done()
		defer close(done)

		serveErr := s.Serve(l)
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			p.handleUnexpectedServeExit(s, serveErr)
		}
	}(srv, ln, serveDone)
}

func (p *profilingController) handleUnexpectedServeExit(s *http.Server, serveErr error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if s == nil || p.server != s {
		return
	}

	logger.WithError(serveErr).Error("profiling: HTTP server exited unexpectedly")

	runtime.SetBlockProfileRate(0)
	runtime.SetMutexProfileFraction(0)

	ln := p.ln
	p.server = nil
	p.ln = nil
	p.serveDone = nil
	p.bindAddr = ""
	p.actualAddr = ""

	_ = s.Close()

	if ln != nil {
		_ = ln.Close()
	}
}

func (p *profilingController) stopSummaryLocked() {
	p.mu.Lock()
	stopCh := p.summaryStop
	doneCh := p.summaryDone
	p.summaryStop = nil
	p.summaryDone = nil
	p.summaryInterval = 0
	p.mu.Unlock()

	if stopCh == nil {
		return
	}

	close(stopCh)
	<-doneCh
}

func (p *profilingController) stopServerLocked() {
	p.mu.Lock()
	srv := p.server
	ln := p.ln
	serveDone := p.serveDone
	actualAddr := p.actualAddr
	p.server = nil
	p.ln = nil
	p.serveDone = nil
	p.bindAddr = ""
	p.actualAddr = ""
	p.mu.Unlock()

	if srv != nil {
		logger.Infof("disabling profiling: shutting down HTTP server: %s", actualAddr)
		runtime.SetBlockProfileRate(0)
		runtime.SetMutexProfileFraction(0)
		shutdownProfilingServer(srv)
	}

	if ln != nil {
		_ = ln.Close()
	}

	if serveDone != nil {
		<-serveDone
	}

	p.serveWG.Wait()
}

func (p *profilingController) apply(rc *config.RuntimeConfig) {
	p.opMu.Lock()
	defer p.opMu.Unlock()

	if p.stopped {
		return
	}

	// Get the bind address, fallback to localhost if empty
	bindAddr := strings.TrimSpace(rc.ProfilingBind)
	if bindAddr == "" {
		bindAddr = "127.0.0.1:6060"
	}

	if !rc.Profiling {
		p.stopSummaryLocked()
		p.stopServerLocked()

		return
	}

	p.mu.Lock()
	hasServer := p.server != nil
	curBindAddr := p.bindAddr
	p.mu.Unlock()

	if hasServer && curBindAddr != bindAddr {
		logger.Infof("profiling bind address changed, restarting server...")
		p.stopServerLocked()

		hasServer = false
	}

	if !hasServer {
		p.serveWG.Wait()
		p.startServerLocked(bindAddr)
	}

	p.applySummaryLocked(rc.ProfilingSummaryInterval)
}

func (p *profilingController) applySummaryLocked(interval time.Duration) {
	if interval > 0 && interval < minProfilingSummaryInterval {
		logger.Warnf("profiling: ProfilingSummaryInterval %s is too small, clamping to %s", interval, minProfilingSummaryInterval)
		interval = minProfilingSummaryInterval
	}

	if interval <= 0 {
		p.stopSummaryLocked()

		return
	}

	p.mu.Lock()
	needRestartSummary := p.summaryStop == nil || p.summaryInterval != interval
	p.mu.Unlock()

	if needRestartSummary {
		p.stopSummaryLocked()
		logger.Infof("profiling: periodic summary enabled (interval %s)", interval)

		summaryStop, summaryDone := startProfilingSummaryLoop(interval)

		p.mu.Lock()
		p.summaryStop = summaryStop
		p.summaryDone = summaryDone
		p.summaryInterval = interval
		p.mu.Unlock()
	}
}

func (p *profilingController) stop() {
	p.opMu.Lock()
	defer p.opMu.Unlock()

	p.stopped = true
	p.stopSummaryLocked()
	p.stopServerLocked()
}

func setupProfilingReloadHook(cfg *config.Config) func() {
	ctrl := &profilingController{}
	ctrl.apply(cfg.Current())
	unregister := cfg.RegisterReloadHook(ctrl.apply)

	return func() {
		unregister()
		ctrl.stop()
	}
}

func setupMediaReloadHook(cfg *config.Config) func() {
	mgr := media.NewManager(logger)
	bridge.SetDefaultMediaRegistrar(mgr)

	loadCert := func(certPath, keyPath string) (func(*tls.ClientHelloInfo) (*tls.Certificate, error), func(), error) {
		kpr, err := NewKeypairReloader(certPath, keyPath)
		if err != nil {
			return nil, nil, err
		}

		return kpr.GetCertificateFunc(), kpr.Close, nil
	}

	var (
		mu      sync.Mutex
		stopped bool
	)

	apply := func(rc *config.RuntimeConfig) {
		mu.Lock()
		defer mu.Unlock()

		if stopped {
			return
		}

		mgr.SetRedactMessageLogs(rc.EffectiveRedactMessageLogs().Enabled())

		fallback := media.TLSFallback{
			Dir:        rc.TLSDir,
			Cert:       rc.TLSCert,
			Key:        rc.TLSKey,
			LoadCertFn: loadCert,
		}

		_ = mgr.ApplyConfig(rc.Media, fallback)
	}

	apply(cfg.Current())
	unregister := cfg.RegisterReloadHook(apply)

	return func() {
		unregister()

		mu.Lock()
		defer mu.Unlock()

		if stopped {
			return
		}

		stopped = true

		bridge.SetDefaultMediaRegistrar(nil)
		mgr.Stop()
	}
}

func setupGopsReloadHook(cfg *config.Config) func() {
	var (
		gopsRunning bool
		gopsStopped bool
		gopsMu      sync.Mutex
	)

	setGops := func(rc *config.RuntimeConfig) {
		gopsMu.Lock()
		defer gopsMu.Unlock()

		if gopsStopped {
			return
		}

		if rc.Gops { //nolint:nestif
			if !gopsRunning {
				logger.Info("enabling gops agent")

				err := agent.Listen(agent.Options{})
				if err != nil {
					logger.WithError(err).Error("failed to start gops agent")
				} else {
					gopsRunning = true
				}
			}
		} else if gopsRunning {
			logger.Info("disabling gops agent")
			agent.Close()

			gopsRunning = false
		}
	}

	setGops(cfg.Current())
	unregister := cfg.RegisterReloadHook(setGops)

	return func() {
		unregister()

		gopsMu.Lock()
		defer gopsMu.Unlock()

		gopsStopped = true

		if gopsRunning {
			agent.Close()

			gopsRunning = false
		}
	}
}

func setupSignalHandling(cfg *config.Config) func() {
	sighupChan := make(chan os.Signal, 1)
	signal.Notify(sighupChan, syscall.SIGHUP)

	stopCh := make(chan struct{})
	doneCh := make(chan struct{})

	go func() {
		defer close(doneCh)

		for {
			select {
			case <-stopCh:
				return
			case <-sighupChan:
				select {
				case <-stopCh:
					return
				default:
				}

				logger.Info("received SIGHUP signal, triggering config reload...")

				err := cfg.Reload()
				if err != nil {
					logger.WithError(err).Error("SIGHUP config reload failed")
				}
			}
		}
	}()

	var stopOnce sync.Once

	return func() {
		stopOnce.Do(func() {
			signal.Stop(sighupChan)
			close(stopCh)
			<-doneCh
		})
	}
}

func resolveTLSPaths(rc *config.RuntimeConfig) (string, string) {
	tlsDir := strings.TrimSpace(rc.TLSDir)
	if tlsDir == "" {
		tlsDir = "."
	}

	certPath := filepath.Join(tlsDir, "cert.pem")
	keyPath := filepath.Join(tlsDir, "key.pem")

	if cert := strings.TrimSpace(rc.TLSCert); cert != "" {
		certPath = cert
	}

	if key := strings.TrimSpace(rc.TLSKey); key != "" {
		keyPath = key
	}

	return certPath, keyPath
}

func tlsbind() (net.Listener, func()) {
	rc := cfg.Current()
	certPath, keyPath := resolveTLSPaths(rc)

	kpr, err := NewKeypairReloader(certPath, keyPath)
	if err != nil {
		logger.Fatalf("could not load TLS, incorrect directory? Error: %s", err)
	}

	tlsConfig := tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: kpr.GetCertificateFunc(),
	}

	listenerTLS, err := tls.Listen("tcp", strings.TrimSpace(rc.TLSBind), &tlsConfig)
	if err != nil {
		kpr.Close()
		logger.Fatal(err)
	}

	return listenerTLS, kpr.Close
}

type trackedConn struct {
	net.Conn

	once    sync.Once
	onClose func()
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()

	c.once.Do(c.onClose)

	return err
}

type connTracker struct {
	mu       sync.Mutex
	closed   bool
	conns    map[*trackedConn]struct{}
	inFlight int
	zeroCh   chan struct{}
}

func newConnTracker() *connTracker {
	return &connTracker{
		conns: make(map[*trackedConn]struct{}),
	}
}

func (t *connTracker) startConn(conn net.Conn, handle func(net.Conn)) bool {
	if t == nil {
		go handle(conn)

		return true
	}

	var tc *trackedConn

	tc = &trackedConn{
		Conn: conn,
		onClose: func() {
			t.mu.Lock()
			delete(t.conns, tc)
			t.mu.Unlock()
		},
	}

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()

		_ = conn.Close()

		return false
	}

	t.conns[tc] = struct{}{}
	if t.inFlight == 0 {
		t.zeroCh = make(chan struct{})
	}

	t.inFlight++
	t.mu.Unlock()

	go func() {
		defer t.doneHandshake()

		handle(tc)
	}()

	return true
}

func (t *connTracker) doneHandshake() {
	t.mu.Lock()
	t.inFlight--

	if t.inFlight == 0 && t.zeroCh != nil {
		close(t.zeroCh)
		t.zeroCh = nil
	}

	t.mu.Unlock()
}

func (t *connTracker) closeAll() {
	if t == nil {
		return
	}

	t.mu.Lock()
	t.closed = true
	toClose := make([]*trackedConn, 0, len(t.conns))

	for tc := range t.conns {
		toClose = append(toClose, tc)
	}

	clear(t.conns)
	t.mu.Unlock()

	for _, tc := range toClose {
		_ = tc.Close()
	}
}

func (t *connTracker) waitHandshakes(ctx context.Context) error {
	if t == nil {
		return nil
	}

	for {
		t.mu.Lock()
		if t.inFlight == 0 {
			t.mu.Unlock()

			return nil
		}

		ch := t.zeroCh
		t.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func drainActiveConnections(tracker *connTracker, timeout time.Duration) {
	if tracker != nil {
		tracker.closeAll()
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	if tracker != nil {
		err := tracker.waitHandshakes(ctx)
		if err != nil {
			logger.WithError(err).Warn("timed out waiting for in-flight IRC handshakes to finish during shutdown")

			return
		}
	}

	err := irckit.WaitActiveSessions(ctx)
	if err != nil {
		logger.WithError(err).Warn("timed out waiting for active IRC sessions to drain during shutdown")
	}
}

func nextAcceptBackoff(prev time.Duration) time.Duration {
	if prev == 0 {
		return 5 * time.Millisecond
	}

	return min(prev*2, time.Second)
}

func redactRemoteAddrForLog(level config.RedactLogLevel, addr net.Addr) string {
	if addr == nil {
		return "<nil>"
	}

	raw := addr.String()
	if !level.RedactChannels() || raw == "" {
		return raw
	}

	host, port, err := net.SplitHostPort(raw)
	if err == nil && host != "" {
		return net.JoinHostPort(config.RedactLogHost(level, host), port)
	}

	return config.RedactLogHost(level, raw)
}

func serveIRCConn(c net.Conn, fullVersion, features string) {
	newsrv := irckit.ServerConfig{Name: project, Version: fullVersion, Features: features}.Server()

	logger.Infof("New connection: %s", redactRemoteAddrForLog(cfg.RedactMessageLogsLevel(), c.RemoteAddr()))

	user := irckit.NewUserBridge(c, newsrv, cfg, LastViewedSaveDBs)

	err := newsrv.Connect(user)
	if err != nil {
		logger.Errorf("Failed to join: %v", config.RedactLogError(cfg.RedactMessageLogsEnabled(), err))
	}
}

func start(socket net.Listener, stopCh <-chan struct{}, tracker *connTracker) {
	fullVersion := version
	if githash != "" {
		fullVersion = version + " (" + githash + ")"
	}

	_, enabled, _ := buildFeatureInfo()
	features := strings.Join(enabled, ", ")

	var backoff time.Duration

	for {
		conn, err := socket.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}

			select {
			case <-stopCh:
				return
			default:
			}

			backoff = nextAcceptBackoff(backoff)
			logger.Errorf("Failed to accept connection: %v; retrying in %s", err, backoff)

			timer := time.NewTimer(backoff)

			select {
			case <-stopCh:
				timer.Stop()

				return
			case <-timer.C:
			}

			continue
		}

		backoff = 0

		tracker.startConn(conn, func(c net.Conn) {
			serveIRCConn(c, fullVersion, features)
		})
	}
}

func buildFeatureInfo() ([]string, []string, []string) {
	var (
		tags     []string
		enabled  []string
		disabled []string
		hasGoolm bool
	)

	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "-tags" {
				if setting.Value != "" {
					tags = strings.Split(setting.Value, ",")
					hasGoolm = slices.Contains(tags, "goolm")
				}

				break
			}
		}
	}

	if hasGoolm {
		enabled = append(enabled, "E2EE")
	} else {
		disabled = append(disabled, "E2EE")
	}

	if aiEnabled {
		enabled = append(enabled, "AI")
	} else {
		disabled = append(disabled, "AI")
	}

	return tags, enabled, disabled
}

func buildTags() string {
	tags, _, _ := buildFeatureInfo()
	if len(tags) == 0 {
		return ""
	}

	return "[" + strings.Join(tags, ", ") + "]"
}

func buildFeatures() string {
	tags, enabled, disabled := buildFeatureInfo()

	var statusParts []string
	if len(enabled) > 0 {
		statusParts = append(statusParts, "enabled: "+strings.Join(enabled, ", "))
	}

	if len(disabled) > 0 {
		statusParts = append(statusParts, "disabled: "+strings.Join(disabled, ", "))
	}

	featureStatus := "[" + strings.Join(statusParts, "; ") + "]"

	if len(tags) > 0 {
		return "[" + strings.Join(tags, ", ") + "] " + featureStatus
	}

	return featureStatus
}
