package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	irckit "github.com/42wim/matterircd/mm-go-irckit"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

type transientErrorListener struct {
	mu       sync.Mutex
	attempts int
	maxErrs  int
	closed   bool
}

func (l *transientErrorListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.closed {
		return nil, net.ErrClosed
	}

	l.attempts++
	if l.attempts <= l.maxErrs {
		return nil, errors.New("too many open files")
	}

	l.closed = true

	return nil, net.ErrClosed
}

func (l *transientErrorListener) Close() error {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()

	return nil
}

func (l *transientErrorListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}
}

func (l *transientErrorListener) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.attempts
}

func setTestMainLogger(t *testing.T) {
	t.Helper()

	prev := logger
	l := logrus.New()
	l.SetOutput(io.Discard)
	logger = logrus.NewEntry(l)

	t.Cleanup(func() {
		logger = prev
	})
}

func TestSetupProfilingReloadHookConcurrentToggle(t *testing.T) {
	setTestMainLogger(t)

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("profiling = false\nprofilingbind = \"127.0.0.1:0\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	testCfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(testCfg.Close)

	stopProfiling := setupProfilingReloadHook(testCfg)
	defer stopProfiling()

	var toggle atomic.Bool

	for range 6 {
		next := toggle.Swap(!toggle.Load())

		content := "profiling = false\nprofilingbind = \"127.0.0.1:0\"\n"
		if next {
			content = "profiling = true\nprofilingbind = \"127.0.0.1:0\"\n"
		}

		err = os.WriteFile(cfgPath, []byte(content), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		err = testCfg.Reload()
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestStartRetriesTransientAcceptErrorAndStopsCleanly(t *testing.T) {
	setTestMainLogger(t)

	ln := &transientErrorListener{maxErrs: 2}
	stopCh := make(chan struct{})

	done := make(chan struct{})

	go func() {
		defer close(done)

		start(ln, stopCh, nil)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		close(stopCh)
		t.Fatal("start() did not exit after net.ErrClosed")
	}

	assert.Equal(t, 3, ln.count(), "start() should retry transient Accept() errors before exiting on net.ErrClosed")
}

func TestResolveProtoDBFilesAndReloadWarning(t *testing.T) {
	prevLogger := logger
	buf := &bytes.Buffer{}
	l := logrus.New()
	l.SetFormatter(&logrus.TextFormatter{DisableQuote: true})
	l.SetOutput(buf)
	logger = logrus.NewEntry(l)

	t.Cleanup(func() { logger = prevLogger })

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")
	initial := "[bridge]\nDisable = true\nLastViewedSaveFile = \"matterircd-lastsaved-{protocol}.db\"\n\n[mattermost]\nDisable = false\n\n[matrix]\nDisable = false\n\n[slack]\nDisable = false\nLastViewedSaveFile = \"custom-slack.db\"\n"

	err := os.WriteFile(cfgPath, []byte(initial), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	testCfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(testCfg.Close)

	opened := resolveProtoDBFiles(testCfg.Current(), config.DefaultLastViewedSaveFile)
	assert.Equal(t, map[string]string{
		"mattermost": "matterircd-lastsaved-mattermost.db",
		"matrix":     "matterircd-lastsaved-matrix.db",
		"slack":      "custom-slack.db",
	}, opened)

	setupDBReloadHook(testCfg, opened)

	// Enabling a protocol disabled at startup (msteams) and changing [bridge].LastViewedSaveFile both warn.
	reloaded := "[bridge]\nDisable = true\nLastViewedSaveFile = \"/tmp/new-{protocol}.db\"\n\n[mattermost]\nDisable = false\n\n[matrix]\nDisable = false\n\n[msteams]\nDisable = false\n"

	err = os.WriteFile(cfgPath, []byte(reloaded), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = testCfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	logs := buf.String()
	assert.Contains(t, logs, "mattermost.LastViewedSaveFile changed from \"matterircd-lastsaved-mattermost.db\" to \"/tmp/new-mattermost.db\"")
	assert.Contains(t, logs, "matrix.LastViewedSaveFile changed from \"matterircd-lastsaved-matrix.db\" to \"/tmp/new-matrix.db\"")
	assert.Contains(t, logs, "msteams was enabled after startup with LastViewedSaveFile \"/tmp/new-msteams.db\"")
	assert.NotContains(t, logs, "whatsapp")

	// Reverting back to startup DB paths does not emit a spurious restart warning.
	buf.Reset()

	err = os.WriteFile(cfgPath, []byte(initial), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = testCfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Empty(t, buf.String())

	// Shared default DB: a protocol disabled at startup binds to the already-opened
	// shared DB and does not emit a false-positive restart warning when enabled later.
	sharedCfgPath := filepath.Join(t.TempDir(), "shared.toml")
	sharedInitial := "[bridge]\nDisable = true\n\n[mattermost]\nDisable = false\n"

	err = os.WriteFile(sharedCfgPath, []byte(sharedInitial), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	sharedCfg, err := config.Load(sharedCfgPath, pflag.NewFlagSet("test-shared", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(sharedCfg.Close)

	sharedOpened := resolveProtoDBFiles(sharedCfg.Current(), config.DefaultLastViewedSaveFile)
	sharedBound := resolveBoundProtoDBPaths(sharedCfg.Current(), sharedOpened, config.DefaultLastViewedSaveFile)
	assert.Equal(t, config.DefaultLastViewedSaveFile, sharedBound["msteams"])

	buf.Reset()
	setupDBReloadHook(sharedCfg, sharedBound)

	err = os.WriteFile(sharedCfgPath, []byte(sharedInitial+"\n[msteams]\nDisable = false\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = sharedCfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Empty(t, buf.String())

	// defaultProtoDB skips explicit nil entries for startup-disabled protocols.
	assert.Nil(t, defaultProtoDB(map[string]*bolt.DB{"mattermost": nil, "matrix": nil}))
}

func TestOpenProtoDBsIsolationAndSharedReuse(t *testing.T) {
	setTestMainLogger(t)

	// Per-protocol {protocol} DB: disabled protocol gets explicit nil entry (never another protocol's DB).
	dir := t.TempDir()
	perProtoCfgPath := filepath.Join(dir, "per-proto.toml")
	perProtoTOML := "[bridge]\nDisable = true\nLastViewedSaveFile = " +
		"\"" + filepath.Join(dir, "lastsaved-{protocol}.db") + "\"\n\n[mattermost]\nDisable = false\n"

	err := os.WriteFile(perProtoCfgPath, []byte(perProtoTOML), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	perProtoCfg, err := config.Load(perProtoCfgPath, pflag.NewFlagSet("test-open-per-proto", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(perProtoCfg.Close)

	opened, protoDBs, bound, err := openProtoDBs(perProtoCfg.Current(), filepath.Join(dir, "default.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, db := range opened {
			_ = db.Close()
		}
	}()

	assert.Len(t, opened, 1)
	assert.NotNil(t, protoDBs["mattermost"])
	assert.Equal(t, protoDBs["mattermost"], protoDBs["default"])

	teamsDB, hasTeams := protoDBs["msteams"]
	assert.True(t, hasTeams)
	assert.Nil(t, teamsDB)
	assert.Empty(t, bound["msteams"])

	// Shared DB: disabled protocol reuses the already-opened shared *bolt.DB.
	sharedDir := t.TempDir()
	sharedDBPath := filepath.Join(sharedDir, "shared.db")
	sharedCfgPath := filepath.Join(sharedDir, "shared.toml")
	sharedTOML := "[bridge]\nDisable = true\nLastViewedSaveFile = \"" + sharedDBPath + "\"\n\n[mattermost]\nDisable = false\n"

	err = os.WriteFile(sharedCfgPath, []byte(sharedTOML), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	sharedCfg, err := config.Load(sharedCfgPath, pflag.NewFlagSet("test-open-shared", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(sharedCfg.Close)

	sharedOpened, sharedProtoDBs, sharedBound, err := openProtoDBs(sharedCfg.Current(), sharedDBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, db := range sharedOpened {
			_ = db.Close()
		}
	}()

	assert.Len(t, sharedOpened, 1)
	assert.NotNil(t, sharedProtoDBs["mattermost"])
	assert.Equal(t, sharedProtoDBs["mattermost"], sharedProtoDBs["msteams"])
	assert.Equal(t, sharedDBPath, sharedBound["msteams"])
}

func TestHandleProfilingStats(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/debug/stats", nil)
	rec := httptest.NewRecorder()

	handleProfilingStats(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

	var snap irckit.ProfilingSnapshot

	err := json.Unmarshal(rec.Body.Bytes(), &snap)
	if err != nil {
		t.Fatal(err)
	}

	assert.Positive(t, snap.PID)
	assert.False(t, snap.StartedAt.IsZero())
	assert.False(t, snap.Timestamp.IsZero())
	assert.Positive(t, snap.Runtime.Goroutines)
	assert.NotNil(t, snap.Bridges)

	headReq := httptest.NewRequest(http.MethodHead, "/debug/stats", nil)
	headRec := httptest.NewRecorder()
	handleProfilingStats(headRec, headReq)
	assert.Equal(t, http.StatusOK, headRec.Code)
	assert.NotEmpty(t, headRec.Header().Get("Content-Length"))
	assert.Empty(t, headRec.Body.Bytes())

	postReq := httptest.NewRequest(http.MethodPost, "/debug/stats", nil)
	postRec := httptest.NewRecorder()
	handleProfilingStats(postRec, postReq)
	assert.Equal(t, http.StatusMethodNotAllowed, postRec.Code)
	assert.Equal(t, "GET, HEAD", postRec.Header().Get("Allow"))
}

func TestProfilingHandlerRoutes(t *testing.T) {
	srv := httptest.NewServer(newProfilingHandler())
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL + "/debug/stats")
	if err != nil {
		t.Fatal(err)
	}

	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json; charset=utf-8", resp.Header.Get("Content-Type"))

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	var snap irckit.ProfilingSnapshot

	err = json.Unmarshal(body, &snap)
	if err != nil {
		t.Fatal(err)
	}

	assert.Positive(t, snap.PID)

	beforeScrapes := snap.PprofScrapes

	// Scraping /debug/stats must not count as a /debug/pprof/ scrape.
	statsResp2, err := srv.Client().Get(srv.URL + "/debug/stats")
	if err != nil {
		t.Fatal(err)
	}

	defer statsResp2.Body.Close()

	body2, err := io.ReadAll(statsResp2.Body)
	if err != nil {
		t.Fatal(err)
	}

	var snap2 irckit.ProfilingSnapshot

	err = json.Unmarshal(body2, &snap2)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, beforeScrapes, snap2.PprofScrapes)

	pprofResp, err := srv.Client().Get(srv.URL + "/debug/pprof/")
	if err != nil {
		t.Fatal(err)
	}

	defer pprofResp.Body.Close()

	assert.Equal(t, http.StatusOK, pprofResp.StatusCode)

	cmdlineResp, err := srv.Client().Get(srv.URL + "/debug/pprof/cmdline")
	if err != nil {
		t.Fatal(err)
	}

	defer cmdlineResp.Body.Close()

	assert.Equal(t, http.StatusOK, cmdlineResp.StatusCode)

	afterSnap := irckit.CollectProfilingSnapshot()
	assert.Equal(t, beforeScrapes+2, afterSnap.PprofScrapes)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.buf.Reset()
}

func TestSetupProfilingSummaryReloadLifecycle(t *testing.T) {
	prevLogger := logger
	prevMin := minProfilingSummaryInterval
	minProfilingSummaryInterval = 15 * time.Millisecond

	buf := &syncBuffer{}
	l := logrus.New()
	l.SetFormatter(&logrus.TextFormatter{DisableQuote: true})
	l.SetOutput(buf)
	logger = logrus.NewEntry(l)

	t.Cleanup(func() {
		logger = prevLogger
		minProfilingSummaryInterval = prevMin
	})

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")
	initial := "profiling = true\nprofilingbind = \"127.0.0.1:0\"\nProfilingSummaryInterval = \"20ms\"\n"

	err := os.WriteFile(cfgPath, []byte(initial), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	testCfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-summary", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(testCfg.Close)

	stopProfiling := setupProfilingReloadHook(testCfg)
	defer stopProfiling()

	if !assert.Eventually(t, func() bool {
		return strings.Contains(buf.String(), "profiling summary (last ")
	}, 2*time.Second, 15*time.Millisecond) {
		return
	}

	// Sub-minimum intervals (such as bare integer 30 -> 30ns from Viper) are clamped with a warning.
	err = os.WriteFile(cfgPath, []byte("profiling = true\nprofilingbind = \"127.0.0.1:0\"\nProfilingSummaryInterval = 30\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = testCfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, buf.String(), "too small, clamping to 15ms")

	// Disabling summary interval via "0" stops periodic logging cleanly.
	err = os.WriteFile(cfgPath, []byte("profiling = true\nprofilingbind = \"127.0.0.1:0\"\nProfilingSummaryInterval = \"0\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = testCfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	countAfterDisable := strings.Count(buf.String(), "profiling summary (last ")

	time.Sleep(80 * time.Millisecond)
	assert.Equal(t, countAfterDisable, strings.Count(buf.String(), "profiling summary (last "))
}

func TestReloadHookNoPostStopResurrection(t *testing.T) {
	setTestMainLogger(t)

	// Profiling controller must not restart server or summary loop if apply() races after stop().
	ctrl := &profilingController{}
	ctrl.stop()
	ctrl.apply(&config.RuntimeConfig{
		GlobalConfig: config.GlobalConfig{
			Profiling:                true,
			ProfilingBind:            "127.0.0.1:0",
			ProfilingSummaryInterval: 20 * time.Millisecond,
		},
	})

	ctrl.mu.Lock()
	assert.Nil(t, ctrl.server)
	assert.Nil(t, ctrl.summaryStop)
	ctrl.mu.Unlock()

	// Media and gops reload hooks must not resurrect after their stop functions run.
	prevLogger := logger
	logBuf := &syncBuffer{}
	l := logrus.New()
	l.SetOutput(logBuf)
	logger = logrus.NewEntry(l)

	t.Cleanup(func() { logger = prevLogger })

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("gops = false\n[media]\nEnabled = false\nBind = \"127.0.0.1:0\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	testCfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-resurrect", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(testCfg.Close)

	stopMedia := setupMediaReloadHook(testCfg)
	stopMedia()
	stopMedia() // idempotent

	stopGops := setupGopsReloadHook(testCfg)
	stopGops()
	stopGops() // idempotent

	// Re-enabling media and gops on disk and reloading must not re-start stopped hooks.
	err = os.WriteFile(cfgPath, []byte("gops = true\n[media]\nEnabled = true\nBind = \"127.0.0.1:0\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = testCfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.NotContains(t, logBuf.String(), "enabling gops agent")
	assert.NotContains(t, logBuf.String(), "enabling media server")

	stopSignals := setupSignalHandling(testCfg)
	stopSignals()
	stopSignals() // idempotent
}

func TestResolveTLSPaths(t *testing.T) {
	cert, key := resolveTLSPaths(&config.RuntimeConfig{})
	assert.Equal(t, "cert.pem", cert)
	assert.Equal(t, "key.pem", key)

	cert, key = resolveTLSPaths(&config.RuntimeConfig{
		GlobalConfig: config.GlobalConfig{TLSDir: "/etc/matterircd"},
	})
	assert.Equal(t, filepath.Join("/etc/matterircd", "cert.pem"), cert)
	assert.Equal(t, filepath.Join("/etc/matterircd", "key.pem"), key)

	cert, key = resolveTLSPaths(&config.RuntimeConfig{
		GlobalConfig: config.GlobalConfig{
			TLSDir:  "/etc/matterircd",
			TLSCert: "  /custom/fullchain.pem  ",
			TLSKey:  "  /custom/privkey.pem  ",
		},
	})
	assert.Equal(t, "/custom/fullchain.pem", cert)
	assert.Equal(t, "/custom/privkey.pem", key)
}

func TestOpenProtoDBsCanonicalizesEquivalentPathsAndCleansUpOnError(t *testing.T) {
	prevLogger := logger
	buf := &syncBuffer{}
	l := logrus.New()
	l.SetFormatter(&logrus.TextFormatter{DisableQuote: true})
	l.SetOutput(buf)
	logger = logrus.NewEntry(l)

	t.Cleanup(func() { logger = prevLogger })

	dir := t.TempDir()
	t.Chdir(dir)

	basePath := filepath.Join(dir, "shared.db")
	messyPath := "  " + filepath.FromSlash(filepath.ToSlash(dir)+"/./sub/../shared.db") + "  "
	assert.NotEqual(t, basePath, messyPath)

	cfgPath := filepath.Join(dir, "equiv.toml")
	toml := "[bridge]\nDisable = true\n\n[mattermost]\nDisable = false\nLastViewedSaveFile = \"shared.db\"\n\n[matrix]\nDisable = false\nLastViewedSaveFile = \"" + messyPath + "\"\n\n[slack]\nDisable = false\nLastViewedSaveFile = \"" + basePath + "\"\n"

	err := os.WriteFile(cfgPath, []byte(toml), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	testCfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-equiv", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(testCfg.Close)

	opened, protoDBs, bound, err := openProtoDBs(testCfg.Current(), basePath)
	if err != nil {
		t.Fatalf("expected equivalent DB paths to share one handle without lock failure, got: %v", err)
	}
	defer func() {
		for _, db := range opened {
			_ = db.Close()
		}
	}()

	assert.Len(t, opened, 1)
	assert.Equal(t, protoDBs["mattermost"], protoDBs["matrix"])
	assert.Equal(t, protoDBs["mattermost"], protoDBs["slack"])
	assert.Equal(t, basePath, bound["matrix"])

	// Reloading mattermost from relative "shared.db" to equivalent absolute path must not warn.
	stopDBReload := setupDBReloadHook(testCfg, bound)
	defer stopDBReload()

	reloadedTOML := "[bridge]\nDisable = true\n\n[mattermost]\nDisable = false\nLastViewedSaveFile = \"" + basePath + "\"\n\n[matrix]\nDisable = false\nLastViewedSaveFile = \"shared.db\"\n\n[slack]\nDisable = false\nLastViewedSaveFile = \"" + basePath + "\"\n"

	err = os.WriteFile(cfgPath, []byte(reloadedTOML), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = testCfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Empty(t, buf.String())

	// Error opening a second DB closes already-opened handles and returns an error.
	missingDirDB := filepath.Join(dir, "no-such-dir", "slack.db")
	errCfgPath := filepath.Join(dir, "err.toml")
	errTOML := "[bridge]\nDisable = true\n\n[mattermost]\nDisable = false\nLastViewedSaveFile = \"" + filepath.Join(dir, "ok.db") + "\"\n\n[slack]\nDisable = false\nLastViewedSaveFile = \"" + missingDirDB + "\"\n"

	err = os.WriteFile(errCfgPath, []byte(errTOML), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	errCfg, err := config.Load(errCfgPath, pflag.NewFlagSet("test-err", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(errCfg.Close)

	errOpened, _, _, err := openProtoDBs(errCfg.Current(), basePath)
	if err == nil {
		t.Fatal("expected openProtoDBs to fail for missing parent directory")
	}

	assert.Nil(t, errOpened)

	// Verify ok.db was closed cleanly by reopening it without hitting a lock timeout.
	reopen, openErr := bolt.Open(filepath.Join(dir, "ok.db"), 0o600, &bolt.Options{Timeout: 200 * time.Millisecond})
	if openErr != nil {
		t.Fatalf("expected ok.db to be unlocked after partial openProtoDBs failure, got: %v", openErr)
	}

	_ = reopen.Close()
}

func TestProfilingControllerImmediateRestartAndUnexpectedExit(t *testing.T) {
	setTestMainLogger(t)

	ctrl := &profilingController{}
	defer ctrl.stop()

	ctrl.apply(&config.RuntimeConfig{
		GlobalConfig: config.GlobalConfig{
			Profiling:     true,
			ProfilingBind: "127.0.0.1:0",
		},
	})

	ctrl.mu.Lock()
	firstSrv := ctrl.server
	addr := ctrl.actualAddr
	ctrl.mu.Unlock()

	if firstSrv == nil || addr == "" {
		t.Fatalf("expected running profiling server with bound address, got srv=%v addr=%q", firstSrv, addr)
	}

	// Unrelated reload keeping "127.0.0.1:0" must not spuriously restart the server.
	ctrl.apply(&config.RuntimeConfig{
		GlobalConfig: config.GlobalConfig{
			Profiling:     true,
			ProfilingBind: "127.0.0.1:0",
		},
	})

	ctrl.mu.Lock()
	assert.Same(t, firstSrv, ctrl.server)
	ctrl.mu.Unlock()

	// Immediate same-port stop + start must not hit EADDRINUSE.
	for range 10 {
		ctrl.apply(&config.RuntimeConfig{
			GlobalConfig: config.GlobalConfig{
				Profiling:     false,
				ProfilingBind: addr,
			},
		})
		ctrl.apply(&config.RuntimeConfig{
			GlobalConfig: config.GlobalConfig{
				Profiling:     true,
				ProfilingBind: addr,
			},
		})

		ctrl.mu.Lock()
		gotAddr := ctrl.actualAddr
		ctrl.mu.Unlock()
		assert.Equal(t, addr, gotAddr)
	}

	// Unexpected serve exit clears state and closes the listener so subsequent reload restarts cleanly.
	ctrl.mu.Lock()
	activeSrv := ctrl.server
	serveDone := ctrl.serveDone
	ctrl.mu.Unlock()

	ctrl.handleUnexpectedServeExit(activeSrv, errors.New("boom"))
	<-serveDone

	ctrl.mu.Lock()
	assert.Nil(t, ctrl.server)
	assert.Nil(t, ctrl.ln)
	ctrl.mu.Unlock()

	ctrl.apply(&config.RuntimeConfig{
		GlobalConfig: config.GlobalConfig{
			Profiling:     true,
			ProfilingBind: addr,
		},
	})

	ctrl.mu.Lock()
	restarted := ctrl.server
	ctrl.mu.Unlock()
	assert.NotNil(t, restarted)
}

func TestProfilingControllerUnexpectedServeExitCompletesBeforeServeDone(t *testing.T) {
	prevLogger := logger
	buf := &syncBuffer{}
	l := logrus.New()
	l.SetOutput(buf)
	logger = logrus.NewEntry(l)

	t.Cleanup(func() { logger = prevLogger })

	ctrl := &profilingController{}
	defer ctrl.stop()

	ctrl.apply(&config.RuntimeConfig{
		GlobalConfig: config.GlobalConfig{
			Profiling:     true,
			ProfilingBind: "127.0.0.1:0",
		},
	})

	ctrl.mu.Lock()
	activeSrv := ctrl.server
	activeLn := ctrl.ln
	serveDone := ctrl.serveDone
	addr := ctrl.actualAddr
	ctrl.mu.Unlock()

	if activeSrv == nil || activeLn == nil || serveDone == nil {
		t.Fatal("expected running profiling server")
	}

	// Closing the listener directly forces s.Serve(l) to exit with a non-ErrServerClosed error.
	_ = activeLn.Close()

	<-serveDone

	// serveDone must not close until handleUnexpectedServeExit finishes clearing state and logging.
	ctrl.mu.Lock()
	assert.Nil(t, ctrl.server)
	assert.Nil(t, ctrl.ln)
	ctrl.mu.Unlock()

	assert.Equal(t, 1, strings.Count(buf.String(), "profiling: HTTP server exited unexpectedly"))

	// Calling handleUnexpectedServeExit with a stale or nil server must not log or disrupt a restarted server.
	ctrl.apply(&config.RuntimeConfig{
		GlobalConfig: config.GlobalConfig{
			Profiling:     true,
			ProfilingBind: addr,
		},
	})

	ctrl.mu.Lock()
	restarted := ctrl.server
	ctrl.mu.Unlock()
	assert.NotNil(t, restarted)

	ctrl.handleUnexpectedServeExit(activeSrv, errors.New("stale"))
	ctrl.handleUnexpectedServeExit(nil, errors.New("nil"))

	ctrl.mu.Lock()
	assert.Same(t, restarted, ctrl.server)
	ctrl.mu.Unlock()

	assert.Equal(t, 1, strings.Count(buf.String(), "profiling: HTTP server exited unexpectedly"))
}

func TestProfilingControllerUnexpectedExitConcurrentWithStop(t *testing.T) {
	for range 20 {
		setTestMainLogger(t)

		ctrl := &profilingController{}

		ctrl.apply(&config.RuntimeConfig{
			GlobalConfig: config.GlobalConfig{
				Profiling:     true,
				ProfilingBind: "127.0.0.1:0",
			},
		})

		ctrl.mu.Lock()
		activeLn := ctrl.ln
		serveDone := ctrl.serveDone
		ctrl.mu.Unlock()

		if activeLn == nil || serveDone == nil {
			t.Fatal("expected active profiling listener")
		}

		var wg sync.WaitGroup
		wg.Add(2)

		go func() {
			defer wg.Done()

			_ = activeLn.Close()
		}()

		go func() {
			defer wg.Done()

			ctrl.stop()
		}()

		wg.Wait()

		select {
		case <-serveDone:
		default:
			t.Fatal("expected serveDone to be closed before stop returned")
		}

		ctrl.mu.Lock()
		assert.Nil(t, ctrl.server)
		assert.Nil(t, ctrl.ln)
		ctrl.mu.Unlock()
	}
}

func TestConnTrackerCleanupAndGracefulDrain(t *testing.T) {
	setTestMainLogger(t)

	tracker := newConnTracker()

	// Normal client disconnect removes connection from tracker immediately.
	c1, s1 := net.Pipe()
	done1 := make(chan struct{})

	ok := tracker.startConn(s1, func(c net.Conn) {
		_ = c.Close()

		close(done1)
	})
	assert.True(t, ok)

	<-done1

	_ = c1.Close()

	tracker.mu.Lock()
	assert.Empty(t, tracker.conns)
	tracker.mu.Unlock()

	// Active connection is closed and awaited by drainActiveConnections.
	c2, s2 := net.Pipe()
	defer c2.Close()

	started := make(chan struct{})
	exited := make(chan struct{})

	ok = tracker.startConn(s2, func(c net.Conn) {
		close(started)

		var buf [1]byte

		_, _ = c.Read(buf[:])

		close(exited)
	})
	assert.True(t, ok)

	<-started

	drainActiveConnections(tracker, 2*time.Second)

	select {
	case <-exited:
	default:
		t.Fatal("expected drainActiveConnections to wait for in-flight handler exit")
	}

	// Connections accepted after closeAll are immediately closed and rejected.
	c3, s3 := net.Pipe()
	defer c3.Close()

	assert.False(t, tracker.startConn(s3, func(_ net.Conn) {
		t.Error("handler must not run after closeAll")
	}))

	err := tracker.waitHandshakes(context.Background())
	assert.NoError(t, err)
}

func TestSetupLogReloadHookDeduplicatesUnchangedLevel(t *testing.T) {
	prevLogger := logger
	buf := &syncBuffer{}
	l := logrus.New()
	l.SetFormatter(&logrus.TextFormatter{DisableQuote: true})
	l.SetOutput(buf)
	logger = logrus.NewEntry(l)

	t.Cleanup(func() { logger = prevLogger })

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("debug = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	testCfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-log-reload", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(testCfg.Close)

	stop := setupLogReloadHook(testCfg)
	defer stop()

	assert.Equal(t, 1, strings.Count(buf.String(), "enabling debug"))

	// Unrelated reload with debug still true must not re-log "enabling debug".
	err = os.WriteFile(cfgPath, []byte("debug = true\ngops = false\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = testCfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, 1, strings.Count(buf.String(), "enabling debug"))

	// Switching to trace logs "enabling trace" once.
	err = os.WriteFile(cfgPath, []byte("trace = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = testCfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, 1, strings.Count(buf.String(), "enabling trace"))
}

func TestDrainActiveConnectionsClosesLiveIRCSession(t *testing.T) {
	setTestMainLogger(t)
	irckit.SetLogger(logger)

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("debug = false\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	testCfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-live-drain", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(testCfg.Close)

	tracker := newConnTracker()

	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()

	connected := make(chan error, 1)

	ok := tracker.startConn(serverConn, func(c net.Conn) {
		srv := irckit.ServerConfig{Name: "matterircd-test", Version: "test"}.Server()

		user := irckit.NewUserBridge(c, srv, testCfg, nil)
		connected <- srv.Connect(user)
	})
	assert.True(t, ok)

	// Drain server output while performing minimal IRC registration.
	clientDone := make(chan struct{})

	go func() {
		defer close(clientDone)

		_, _ = io.Copy(io.Discard, clientConn)
	}()

	_, err = clientConn.Write([]byte("NICK alice\r\nUSER alice 0 * :Alice\r\n"))
	if err != nil {
		t.Fatal(err)
	}

	select {
	case err = <-connected:
		if err != nil {
			t.Fatalf("Connect() failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for IRC session Connect()")
	}

	// drainActiveConnections must close the live socket and wait for s.handle(u) teardown.
	drainActiveConnections(tracker, 5*time.Second)

	<-clientDone

	waitCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	assert.NoError(t, irckit.WaitActiveSessions(waitCtx))
}

func TestSetupLogReloadHookRedactMessageLogs(t *testing.T) {
	prev := logger
	prevAIRedact := aiRedactMessageLogsEnabled()

	var logBuf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&logBuf)
	logger = logrus.NewEntry(l)

	t.Cleanup(func() {
		logger = prev

		config.SetLogLevel(logrus.InfoLevel)
		irckit.SetLogLevel("info")

		if prevAIRedact {
			setAIRedactMessageLogs(config.RedactLogContent)
		} else {
			setAIRedactMessageLogs(config.RedactLogOff)
		}
	})

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("debug = false\nRedactMessageLogs = \"off\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	testCfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-log-hook", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	// Stop the background watcher immediately so asynchronous reloads cannot
	// race with logBuf while this test drives Reload() synchronously.
	testCfg.Close()

	stopLog := setupLogReloadHook(testCfg)
	defer stopLog()

	// Initial startup with RedactMessageLogs="off" must not announce disabling.
	assert.NotContains(t, logBuf.String(), "message log redaction")

	// Live reload enabling RedactMessageLogs announces enabling.
	logBuf.Reset()

	err = os.WriteFile(cfgPath, []byte("debug = true\nRedactMessageLogs = \"content\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = testCfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, logBuf.String(), "enabling debug")
	assert.Contains(t, logBuf.String(), "enabling message log redaction (level: content)")

	// Unrelated reload with RedactMessageLogs still content does not re-announce.
	logBuf.Reset()

	err = testCfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.NotContains(t, logBuf.String(), "message log redaction")

	// Live reload upgrading tier from content -> users -> all announces each tier change.
	for _, tier := range []string{"users", "all"} {
		logBuf.Reset()

		err = os.WriteFile(cfgPath, []byte("debug = true\nRedactMessageLogs = \""+tier+"\"\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		err = testCfg.Reload()
		if err != nil {
			t.Fatal(err)
		}

		assert.Contains(t, logBuf.String(), "enabling message log redaction (level: "+tier+")")
	}

	// Live reload disabling RedactMessageLogs announces disabling.
	logBuf.Reset()

	err = os.WriteFile(cfgPath, []byte("debug = true\nRedactMessageLogs = \"off\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = testCfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, logBuf.String(), "disabling message log redaction")
	assert.False(t, aiRedactMessageLogsEnabled())

	// Initial startup with RedactMessageLogs="users" announces enabling immediately with level.
	logBuf.Reset()

	startTruePath := filepath.Join(t.TempDir(), "start-true.toml")

	err = os.WriteFile(startTruePath, []byte("debug = true\nRedactMessageLogs = \"users\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfgTrue, err := config.Load(startTruePath, pflag.NewFlagSet("test-log-hook-true", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	cfgTrue.Close()

	stopTrue := setupLogReloadHook(cfgTrue)
	defer stopTrue()

	assert.Contains(t, logBuf.String(), "enabling message log redaction (level: users)")

	if aiEnabled {
		assert.True(t, aiRedactMessageLogsEnabled())
	}
}

func TestSetupMediaReloadHookUpdatesRedactMessageLogs(t *testing.T) {
	const (
		sampleFile = "private-reload-attachment.pdf"
		sampleErr  = "media reload error: confidential-doc"
	)

	prevLogger := logger
	prevReg := bridge.DefaultMediaRegistrar()
	logBuf := &syncBuffer{}
	l := logrus.New()
	l.SetOutput(logBuf)
	logger = logrus.NewEntry(l)

	t.Cleanup(func() {
		bridge.SetDefaultMediaRegistrar(prevReg)

		logger = prevLogger
	})

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")
	enabledTOML := func(redact bool) string {
		if redact {
			return "RedactMessageLogs = \"content\"\n[media]\nEnabled = true\nBind = \"127.0.0.1:0\"\n"
		}

		return "RedactMessageLogs = \"off\"\n[media]\nEnabled = true\nBind = \"127.0.0.1:0\"\n"
	}

	err := os.WriteFile(cfgPath, []byte(enabledTOML(true)), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	testCfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-media-redact", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	testCfg.Close()

	stopMedia := setupMediaReloadHook(testCfg)
	defer stopMedia()

	reg := bridge.DefaultMediaRegistrar()

	handler, ok := reg.(http.Handler)
	if !ok {
		t.Fatalf("expected DefaultMediaRegistrar to implement http.Handler, got %T", reg)
	}

	_, mediaURL, registered := reg.Register("main-redact-test", bridge.MediaEntry{
		Filename:    sampleFile,
		ContentType: "application/pdf",
		Download: func(_ context.Context) ([]byte, error) {
			return nil, errors.New(sampleErr)
		},
	})
	if !registered {
		t.Fatal("expected Register to succeed")
	}

	reqPath := strings.TrimPrefix(mediaURL, "http://"+strings.Split(strings.TrimPrefix(mediaURL, "http://"), "/")[0])

	// Startup with RedactMessageLogs="content" redacts media failure logs.
	logBuf.Reset()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, reqPath, http.NoBody))
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.NotContains(t, logBuf.String(), sampleFile)
	assert.NotContains(t, logBuf.String(), sampleErr)
	assert.Contains(t, logBuf.String(), "[redacted,")

	// Live reload toggling RedactMessageLogs="off" restores verbatim media failure logs.
	err = os.WriteFile(cfgPath, []byte(enabledTOML(false)), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = testCfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	logBuf.Reset()

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, reqPath, http.NoBody))
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Contains(t, logBuf.String(), sampleFile)
	assert.Contains(t, logBuf.String(), sampleErr)
}

func TestRedactRemoteAddrForLog(t *testing.T) {
	v4 := &net.TCPAddr{IP: net.ParseIP("203.0.113.10"), Port: 41234}
	v6 := &net.TCPAddr{IP: net.ParseIP("2001:db8::1"), Port: 54321}
	unixAddr := &net.UnixAddr{Name: "/run/matterircd.sock", Net: "unix"}

	assert.Equal(t, "<nil>", redactRemoteAddrForLog(config.RedactLogAll, nil))
	assert.Equal(t, "203.0.113.10:41234", redactRemoteAddrForLog(config.RedactLogOff, v4))
	assert.Equal(t, "203.0.113.10:41234", redactRemoteAddrForLog(config.RedactLogUsers, v4))

	v4Redacted := redactRemoteAddrForLog(config.RedactLogAll, v4)
	assert.Equal(t, "["+config.RedactLogHost(config.RedactLogAll, "203.0.113.10")+"]:41234", v4Redacted)
	assert.NotContains(t, v4Redacted, "203.0.113.10")

	v6Redacted := redactRemoteAddrForLog(config.RedactLogAll, v6)
	assert.Equal(t, "["+config.RedactLogHost(config.RedactLogAll, "2001:db8::1")+"]:54321", v6Redacted)
	assert.NotContains(t, v6Redacted, "2001:db8")

	unixRedacted := redactRemoteAddrForLog(config.RedactLogAll, unixAddr)
	assert.Equal(t, config.RedactLogHost(config.RedactLogAll, "/run/matterircd.sock"), unixRedacted)
}
