package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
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
	flag.Bool("version", false, "show version")
	flag.Bool("debug", false, "enable debug logging")

	// bind related cfg
	flag.String("bind", "127.0.0.1:6667", "interface:port to bind to, or a path to bind to a Unix socket.")

	// TLS related cfg
	flag.String("tlsbind", "", "interface:port to bind to. (e.g 127.0.0.1:6697)")
	flag.String("tlsdir", ".", "directory to look for key.pem and cert.pem.")

	// profiling related cfg
	flag.String("profilingbind", "127.0.0.1:6060", "interface:port to bind the profiling server to.")

	pflag.CommandLine.AddGoFlagSet(flag.CommandLine)
	pflag.Parse()

	if flag.Lookup("version").Value.String() == "true" {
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
		log.Fatal(err)
	}

	rc := cfg.Current()

	// Setup live-reloading subsystems
	setupLogReloadHook(cfg)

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
	var (
		tlsSocket        net.Listener
		closeTLSReloader func()
	)

	if rc.TLSBind != "" {
		tlsSocket, closeTLSReloader = tlsbind()
		defer closeTLSReloader()
	}

	// Backwards compatible: Bind standard socket synchronously (if configured)
	var stdSocket net.Listener

	if rc.Bind != "" {
		var network string
		if strings.ContainsRune(rc.Bind, os.PathSeparator) {
			network = "unix"
		} else {
			network = "tcp"
		}

		var err error

		stdSocket, err = net.Listen(network, rc.Bind)
		if err != nil {
			logger.Fatal(err)
		}
	}

	openedDBs, protoDBs, boundFiles := openProtoDBs(rc, config.DefaultLastViewedSaveFile)
	setupDBReloadHook(cfg, boundFiles)

	defer func() {
		for _, db := range openedDBs {
			_ = db.Close()
		}
	}()

	LastViewedSaveDBs = protoDBs

	initAI(logger, cfg.Current().AI)

	stopCh := make(chan struct{})

	var acceptWg sync.WaitGroup

	// Start serving connections asynchronously
	if tlsSocket != nil {
		logger.Infof("Listening on %s (TLS)", rc.TLSBind)

		acceptWg.Go(func() {
			start(tlsSocket, stopCh)
		})
	}

	// Backwards compatible
	if stdSocket != nil {
		logger.Infof("Listening on %s", rc.Bind)

		acceptWg.Go(func() {
			start(stdSocket, stopCh)
		})
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	sig := <-sigChan
	signal.Stop(sigChan)
	logger.Infof("received %s signal, shutting down...", sig)

	stopSignals()
	cfg.Close()

	close(stopCh)

	if tlsSocket != nil {
		_ = tlsSocket.Close()
	}

	if stdSocket != nil {
		_ = stdSocket.Close()
	}

	acceptWg.Wait()
}

var dbProtocols = []string{
	"mattermost", "matrix", "slack", "msteams",
	"googlechat", "rocketchat", "signal", "whatsapp",
}

func openProtoDBs(rc *config.RuntimeConfig, defaultFile string) (map[string]*bolt.DB, map[string]*bolt.DB, map[string]string) {
	protoFiles := resolveProtoDBFiles(rc, defaultFile)
	openedDBs := make(map[string]*bolt.DB)
	protoDBs := make(map[string]*bolt.DB, len(dbProtocols)+1)

	for proto, filePath := range protoFiles {
		db, ok := openedDBs[filePath]
		if !ok {
			var openErr error

			db, openErr = bolt.Open(filePath, 0o600, &bolt.Options{Timeout: 1 * time.Second})
			if openErr != nil {
				logger.Fatalf("Database lock failed for %s (%s): %v", filePath, proto, openErr)
			}

			openedDBs[filePath] = db
		}

		protoDBs[proto] = db
	}

	boundFiles := resolveBoundProtoDBPaths(rc, protoFiles, defaultFile)

	for _, proto := range dbProtocols {
		if _, ok := protoDBs[proto]; ok {
			continue
		}

		if path := boundFiles[proto]; path != "" {
			protoDBs[proto] = openedDBs[path]
		} else {
			protoDBs[proto] = nil
		}
	}

	protoDBs["default"] = defaultProtoDB(protoDBs)

	return openedDBs, protoDBs, boundFiles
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

		files[proto] = rc.EffectiveLastViewedSaveFile(proto, defaultFile)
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

	for proto, path := range openedFiles {
		if path != "" {
			openedPaths[path] = struct{}{}
			bound[proto] = path
		}
	}

	for _, proto := range dbProtocols {
		if _, ok := bound[proto]; ok {
			continue
		}

		target := rc.EffectiveLastViewedSaveFile(proto, defaultFile)
		if _, alreadyOpen := openedPaths[target]; alreadyOpen {
			bound[proto] = target
		}
	}

	return bound
}

func setupDBReloadHook(cfg *config.Config, openedFiles map[string]string) {
	type dbWatcher struct {
		name        string
		startupPath string
		lastWarned  atomic.Value
	}

	watchers := make([]*dbWatcher, 0, len(dbProtocols))
	for _, proto := range dbProtocols {
		w := &dbWatcher{
			name:        proto,
			startupPath: openedFiles[proto],
		}
		w.lastWarned.Store("")
		watchers = append(watchers, w)
	}

	cfg.RegisterReloadHook(func(newRC *config.RuntimeConfig) {
		for _, w := range watchers {
			if newRC.BridgeDisabled(w.name) {
				w.lastWarned.Store("")

				continue
			}

			next := newRC.EffectiveLastViewedSaveFile(w.name, config.DefaultLastViewedSaveFile)
			if next == w.startupPath {
				w.lastWarned.Store("")

				continue
			}

			if prev, _ := w.lastWarned.Swap(next).(string); prev == next {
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

func setupLogReloadHook(cfg *config.Config) {
	setLogLevels := func(rc *config.RuntimeConfig) {
		switch {
		case rc.Trace:
			logger.Info("enabling trace")
			config.SetLogLevel(logrus.TraceLevel)
			irckit.SetLogLevel("trace")
		case rc.Debug:
			logger.Info("enabling debug")
			config.SetLogLevel(logrus.DebugLevel)
			irckit.SetLogLevel("debug")
		default:
			// Fallback to Info when Debug/Trace are toggled off live
			config.SetLogLevel(logrus.InfoLevel)
			irckit.SetLogLevel("info")
		}
	}

	setLogLevels(cfg.Current())
	cfg.RegisterReloadHook(setLogLevels)
}

const (
	// Sample blocking events averaging 1 per millisecond and 1% of contended
	// mutexes so leaving Profiling enabled stays low-overhead while still
	// capturing real stalls and lock contention.
	blockProfileRateNs   = int(time.Millisecond)
	mutexProfileFraction = 100
)

var minProfilingSummaryInterval = 10 * time.Second

func shutdownProfilingServer(srv *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := srv.Shutdown(ctx)
	if err != nil {
		logger.WithError(err).Error("profiling: Failed to gracefully shutdown server")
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
	mux.Handle("/", http.DefaultServeMux)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Del("Content-Encoding")
		mux.ServeHTTP(w, r)
	})
}

func startProfilingServer(bindAddr string) *http.Server {
	ln, err := net.Listen("tcp", bindAddr)
	if err != nil {
		logger.WithError(err).Errorf("profiling: Failed to bind HTTP server on %s", bindAddr)

		return nil
	}

	logger.Infof("enabling profiling: starting HTTP server: %s", bindAddr)
	runtime.SetBlockProfileRate(blockProfileRateNs)
	runtime.SetMutexProfileFraction(mutexProfileFraction)

	srv := &http.Server{
		Addr:              bindAddr,
		Handler:           newProfilingHandler(),
		ReadHeaderTimeout: 3 * time.Second,
	}

	go func(srv *http.Server, ln net.Listener) {
		err := srv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.WithError(err).Error("profiling: HTTP server exited unexpectedly")
		}
	}(srv, ln)

	return srv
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
	mu              sync.Mutex
	stopped         bool
	server          *http.Server
	summaryStop     chan struct{}
	summaryDone     chan struct{}
	summaryInterval time.Duration
}

func (p *profilingController) stopSummaryLocked() {
	if p.summaryStop == nil {
		return
	}

	close(p.summaryStop)
	<-p.summaryDone

	p.summaryStop = nil
	p.summaryDone = nil
	p.summaryInterval = 0
}

func (p *profilingController) stopServerLocked() {
	if p.server == nil {
		return
	}

	logger.Infof("disabling profiling: shutting down HTTP server: %s", p.server.Addr)
	runtime.SetBlockProfileRate(0)
	runtime.SetMutexProfileFraction(0)
	shutdownProfilingServer(p.server)

	p.server = nil
}

func (p *profilingController) apply(rc *config.RuntimeConfig) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.stopped {
		return
	}

	// Get the bind address, fallback to localhost if empty
	bindAddr := rc.ProfilingBind
	if bindAddr == "" {
		bindAddr = "127.0.0.1:6060"
	}

	if !rc.Profiling {
		p.stopSummaryLocked()
		p.stopServerLocked()

		return
	}

	if p.server != nil && p.server.Addr != bindAddr {
		logger.Infof("profiling bind address changed, restarting server...")
		p.stopServerLocked()
	}

	if p.server == nil {
		p.server = startProfilingServer(bindAddr)
	}

	interval := rc.ProfilingSummaryInterval
	if interval > 0 && interval < minProfilingSummaryInterval {
		logger.Warnf("profiling: ProfilingSummaryInterval %s is too small, clamping to %s", interval, minProfilingSummaryInterval)
		interval = minProfilingSummaryInterval
	}

	if interval <= 0 {
		p.stopSummaryLocked()
	} else if p.summaryStop == nil || p.summaryInterval != interval {
		p.stopSummaryLocked()
		logger.Infof("profiling: periodic summary enabled (interval %s)", interval)
		p.summaryStop, p.summaryDone = startProfilingSummaryLoop(interval)
		p.summaryInterval = interval
	}
}

func (p *profilingController) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()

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
		GetCertificate: kpr.GetCertificateFunc(),
	}

	listenerTLS, err := tls.Listen("tcp", rc.TLSBind, &tlsConfig)
	if err != nil {
		kpr.Close()
		logger.Fatal(err)
	}

	return listenerTLS, kpr.Close
}

func start(socket net.Listener, stopCh <-chan struct{}) {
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

			if backoff == 0 {
				backoff = 5 * time.Millisecond
			} else {
				backoff = min(backoff*2, time.Second)
			}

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

		go func(conn net.Conn) {
			newsrv := irckit.ServerConfig{Name: project, Version: fullVersion, Features: features}.Server()

			logger.Infof("New connection: %s", conn.RemoteAddr())

			user := irckit.NewUserBridge(conn, newsrv, cfg, LastViewedSaveDBs)

			err := newsrv.Connect(user)
			if err != nil {
				logger.Errorf("Failed to join: %v", err)
				return
			}
		}(conn)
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
