package main

import (
	"bytes"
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

		start(ln, stopCh)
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

	opened, protoDBs, bound := openProtoDBs(perProtoCfg.Current(), filepath.Join(dir, "default.db"))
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

	sharedOpened, sharedProtoDBs, sharedBound := openProtoDBs(sharedCfg.Current(), sharedDBPath)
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

	pprofResp, err := srv.Client().Get(srv.URL + "/debug/pprof/")
	if err != nil {
		t.Fatal(err)
	}

	defer pprofResp.Body.Close()

	assert.Equal(t, http.StatusOK, pprofResp.StatusCode)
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
