package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/42wim/matterircd/config"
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

func TestResolveProtoDBFiles(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "matterircd.toml")

	content := `[bridge]
Disable = true
LastViewedSaveFile = "matterircd-lastsaved-{protocol}.db"

[mattermost]
Disable = false

[matrix]
Disable = false

[slack]
Disable = false
LastViewedSaveFile = "custom-slack.db"
`

	err := os.WriteFile(cfgPath, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	testCfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	files := resolveProtoDBFiles(testCfg.Current(), config.DefaultLastViewedSaveFile)
	assert.Equal(t, map[string]string{
		"mattermost": "matterircd-lastsaved-mattermost.db",
		"matrix":     "matterircd-lastsaved-matrix.db",
		"slack":      "custom-slack.db",
	}, files)
}

func TestSetupDBReloadHookWarnsOnBridgeLastViewedChange(t *testing.T) {
	prevLogger := logger
	buf := &bytes.Buffer{}
	l := logrus.New()
	l.SetOutput(buf)
	logger = logrus.NewEntry(l)

	t.Cleanup(func() {
		logger = prevLogger
	})

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(""), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	testCfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	setupDBReloadHook(testCfg)

	err = os.WriteFile(cfgPath, []byte("[bridge]\nLastViewedSaveFile = \"matterircd-lastsaved-{protocol}.db\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = testCfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	logs := buf.String()
	assert.Contains(t, logs, "mattermost.LastViewedSaveFile changed")
	assert.Contains(t, logs, "matrix.LastViewedSaveFile changed")
	assert.Contains(t, logs, "a matterircd restart is required for it to take effect")
}
