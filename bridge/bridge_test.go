package bridge

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"

	"github.com/42wim/matterircd/config"
	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
)

type stubLogLevelSetter struct {
	level      string
	apiLevel   string
	levelCalls int
	apiCalls   int
}

func (s *stubLogLevelSetter) SetLogLevel(level string) {
	s.level = level
	s.levelCalls++
}

func (s *stubLogLevelSetter) SetLogAPICalls(level string) {
	s.apiLevel = level
	s.apiCalls++
}

func TestApplyClientLogLevels(t *testing.T) {
	var buf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&buf)
	log := logrus.NewEntry(l)

	// Defaults when unset.
	stub := &stubLogLevelSetter{}
	ApplyClientLogLevels(log, "testclient", stub, &config.RuntimeConfig{}, &config.SharedConfig{})
	assert.Equal(t, "info", stub.level)
	assert.Equal(t, "error", stub.apiLevel)
	assert.Empty(t, buf.String())

	// Explicit client and API levels override Profiling+Debug/Trace and log INFO messages.
	rc := &config.RuntimeConfig{GlobalConfig: config.GlobalConfig{Profiling: true, Trace: true}}
	sc := &config.SharedConfig{ClientLogLevel: "WARN", ClientAPILogLevel: "DEBUG"}
	ApplyClientLogLevels(log, "testclient", stub, rc, sc)
	assert.Equal(t, "warn", stub.level)
	assert.Equal(t, "debug", stub.apiLevel)
	assert.Contains(t, buf.String(), "enabling testclient logging: level: WARN")
	assert.Contains(t, buf.String(), "enabling testclient API logging: level: debug")

	// Profiling+Trace fallback when ClientAPILogLevel is unset.
	buf.Reset()
	ApplyClientLogLevels(log, "testclient", stub, rc, &config.SharedConfig{})
	assert.Equal(t, "info", stub.level)
	assert.Equal(t, "trace", stub.apiLevel)
	assert.Contains(t, buf.String(), "enabling testclient API logging: level: trace")

	// Nil-safe for nil client, logger, RuntimeConfig, and SharedConfig.
	ApplyClientLogLevels(nil, "testclient", nil, nil, nil)

	clientLvl, apiLvl := ResolveClientLogLevels(nil, "testclient", nil, nil)
	assert.Equal(t, "info", clientLvl)
	assert.Equal(t, "error", apiLvl)
}

func TestResolveClientLogLevelsRedactMessageLogsWarning(t *testing.T) {
	var buf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&buf)
	log := logrus.NewEntry(l)

	// Safe levels (ClientLogLevel=info/warn, ClientAPILogLevel=error) with RedactMessageLogs=true emit no warning.
	rc := &config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: true}}
	sc := &config.SharedConfig{ClientLogLevel: "warn", ClientAPILogLevel: "error"}
	clientLvl, apiLvl := ResolveClientLogLevels(log, "testclient", rc, sc)
	assert.Equal(t, "warn", clientLvl)
	assert.Equal(t, "error", apiLvl)
	assert.NotContains(t, buf.String(), "level=warning")

	// ClientAPILogLevel="warn" (explicit and implicit Profiling+Debug) emits WARN about API request logs.
	buf.Reset()

	sc = &config.SharedConfig{ClientLogLevel: "info", ClientAPILogLevel: "warn"}
	clientLvl, apiLvl = ResolveClientLogLevels(log, "matterclient", rc, sc)
	assert.Equal(t, "info", clientLvl)
	assert.Equal(t, "warn", apiLvl)
	assert.Contains(t, buf.String(), "level=warning")
	assert.Contains(t, buf.String(), "RedactMessageLogs is enabled, but matterclient ClientAPILogLevel=warn")
	assert.Contains(t, buf.String(), "API request logs")

	buf.Reset()

	rcProfDebug := &config.RuntimeConfig{GlobalConfig: config.GlobalConfig{
		RedactMessageLogs: true,
		Profiling:         true,
		Debug:             true,
	}}
	clientLvl, apiLvl = ResolveClientLogLevels(log, "matterclient", rcProfDebug, &config.SharedConfig{})
	assert.Equal(t, "info", clientLvl)
	assert.Equal(t, "warn", apiLvl)
	assert.Contains(t, buf.String(), "level=warning")
	assert.Contains(t, buf.String(), "RedactMessageLogs is enabled, but matterclient ClientAPILogLevel=warn")

	// Verbose ClientLogLevel preserves configured level (trimmed) and emits a prominent WARN.
	buf.Reset()

	sc = &config.SharedConfig{ClientLogLevel: " debug "}
	clientLvl, apiLvl = ResolveClientLogLevels(log, "msteamsclient", rc, sc)
	assert.Equal(t, "debug", clientLvl)
	assert.Equal(t, "error", apiLvl)
	assert.Contains(t, buf.String(), "enabling msteamsclient logging: level: debug")
	assert.Contains(t, buf.String(), "level=warning")
	assert.Contains(t, buf.String(), "RedactMessageLogs is enabled, but msteamsclient ClientLogLevel=debug")

	// Verbose ClientAPILogLevel (including implicit Profiling+Trace) preserves level and emits WARN.
	buf.Reset()

	rcProfTrace := &config.RuntimeConfig{GlobalConfig: config.GlobalConfig{
		RedactMessageLogs: true,
		Profiling:         true,
		Trace:             true,
	}}
	clientLvl, apiLvl = ResolveClientLogLevels(log, "signalclient", rcProfTrace, &config.SharedConfig{})
	assert.Equal(t, "info", clientLvl)
	assert.Equal(t, "trace", apiLvl)
	assert.Contains(t, buf.String(), "level=warning")
	assert.Contains(t, buf.String(), "RedactMessageLogs is enabled, but signalclient ClientAPILogLevel=trace")

	// Both verbose emits combined WARN and keeps both levels intact.
	buf.Reset()

	sc = &config.SharedConfig{ClientLogLevel: "trace", ClientAPILogLevel: "debug"}
	clientLvl, apiLvl = ResolveClientLogLevels(log, "slackclient", rc, sc)
	assert.Equal(t, "trace", clientLvl)
	assert.Equal(t, "debug", apiLvl)
	assert.Contains(t, buf.String(), "level=warning")
	assert.Contains(t, buf.String(), "ClientLogLevel=trace and ClientAPILogLevel=debug")

	// No warning when RedactMessageLogs is false.
	buf.Reset()

	rcNoRedact := &config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: false}}
	clientLvl, apiLvl = ResolveClientLogLevels(log, "slackclient", rcNoRedact, sc)
	assert.Equal(t, "trace", clientLvl)
	assert.Equal(t, "debug", apiLvl)
	assert.NotContains(t, buf.String(), "level=warning")
}

func TestWrapRoutineReconnect(t *testing.T) {
	inner := errors.New("goodbye detected")
	wrapped := WrapRoutineReconnect(inner)

	if !errors.Is(wrapped, ErrRoutineReconnect) || !errors.Is(wrapped, inner) {
		t.Fatalf("expected wrapped error matching ErrRoutineReconnect and inner, got %v", wrapped)
	}

	assert.Equal(t, "goodbye detected", wrapped.Error())

	// Wrapping an already-tagged error is idempotent.
	assert.Equal(t, wrapped, WrapRoutineReconnect(wrapped))

	alreadyWrapped := fmt.Errorf("%w: extra", ErrRoutineReconnect)
	assert.Equal(t, alreadyWrapped, WrapRoutineReconnect(alreadyWrapped))

	// Nil wraps cleanly with default ErrRoutineReconnect message.
	nilWrapped := WrapRoutineReconnect(nil)
	if !errors.Is(nilWrapped, ErrRoutineReconnect) {
		t.Fatalf("expected nilWrapped to match ErrRoutineReconnect, got %v", nilWrapped)
	}

	assert.Equal(t, ErrRoutineReconnect.Error(), nilWrapped.Error())
}

func TestClientLogStateDeduplicatesReloads(t *testing.T) {
	var buf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&buf)
	log := logrus.NewEntry(l)

	var state ClientLogState

	stub := &stubLogLevelSetter{}
	rc := &config.RuntimeConfig{}
	sc := &config.SharedConfig{ClientLogLevel: "debug"}

	// First Apply logs explicit client level and invokes both setters.
	state.Apply(log, "googlechatclient", stub, rc, sc)
	assert.Equal(t, "debug", stub.level)
	assert.Equal(t, "error", stub.apiLevel)
	assert.Equal(t, 1, stub.levelCalls)
	assert.Equal(t, 1, stub.apiCalls)
	assert.Contains(t, buf.String(), "enabling googlechatclient logging: level: debug")
	assert.NotContains(t, buf.String(), "API logging")

	// Unchanged reload emits no logs and skips redundant setter calls.
	buf.Reset()
	state.Apply(log, "googlechatclient", stub, rc, sc)
	assert.Empty(t, buf.String())
	assert.Equal(t, 1, stub.levelCalls)
	assert.Equal(t, 1, stub.apiCalls)

	// Changing only ClientAPILogLevel logs only API logging and calls only SetLogAPICalls.
	buf.Reset()

	scAPI := &config.SharedConfig{ClientLogLevel: "debug", ClientAPILogLevel: "debug"}
	state.Apply(log, "googlechatclient", stub, rc, scAPI)
	assert.Equal(t, "debug", stub.apiLevel)
	assert.Equal(t, 1, stub.levelCalls)
	assert.Equal(t, 2, stub.apiCalls)
	assert.NotContains(t, buf.String(), "enabling googlechatclient logging:")
	assert.Contains(t, buf.String(), "enabling googlechatclient API logging: level: debug")

	// Enabling RedactMessageLogs emits only the redaction warning without re-logging levels.
	buf.Reset()

	rcRedact := &config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: true}}
	state.Apply(log, "googlechatclient", stub, rcRedact, scAPI)
	assert.Equal(t, 1, stub.levelCalls)
	assert.Equal(t, 2, stub.apiCalls)
	assert.NotContains(t, buf.String(), "enabling googlechatclient")
	assert.Contains(t, buf.String(), "RedactMessageLogs is enabled, but googlechatclient ClientLogLevel=debug and ClientAPILogLevel=debug")

	// Unchanged reload with RedactMessageLogs still enabled stays silent.
	buf.Reset()
	state.Apply(log, "googlechatclient", stub, rcRedact, scAPI)
	assert.Empty(t, buf.String())

	// Changing an unrelated non-sensitive level does not repeat the identical redaction warning.
	buf.Reset()
	state.Apply(log, "googlechatclient", stub, rcRedact, &config.SharedConfig{ClientLogLevel: "debug", ClientAPILogLevel: "error"})
	assert.Contains(t, buf.String(), "enabling googlechatclient API logging: level: error")
	assert.Contains(t, buf.String(), "RedactMessageLogs is enabled, but googlechatclient ClientLogLevel=debug —")

	buf.Reset()
	state.Apply(log, "googlechatclient", stub, rcRedact, &config.SharedConfig{ClientLogLevel: "debug", ClientAPILogLevel: "fatal"})
	assert.Contains(t, buf.String(), "enabling googlechatclient API logging: level: fatal")
	assert.NotContains(t, buf.String(), "RedactMessageLogs is enabled")

	// Clearing both levels back to defaults logs both transitions and updates setters.
	buf.Reset()
	state.Apply(log, "googlechatclient", stub, rcRedact, &config.SharedConfig{})
	assert.Equal(t, "info", stub.level)
	assert.Equal(t, "error", stub.apiLevel)
	assert.Equal(t, 2, stub.levelCalls)
	assert.Equal(t, 5, stub.apiCalls)
	assert.Contains(t, buf.String(), "enabling googlechatclient logging: level: info")
	assert.Contains(t, buf.String(), "enabling googlechatclient API logging: level: error")
	assert.NotContains(t, buf.String(), "RedactMessageLogs is enabled")
}

func TestClientLogStateConcurrentApply(t *testing.T) {
	l := logrus.New()
	l.SetOutput(io.Discard)
	log := logrus.NewEntry(l)

	var (
		state ClientLogState
		mu    sync.Mutex
		wg    sync.WaitGroup
	)

	stub := &stubLogLevelSetter{}
	syncStub := &concurrentLogLevelSetter{mu: &mu, inner: stub}

	configs := []struct {
		rc *config.RuntimeConfig
		sc *config.SharedConfig
	}{
		{&config.RuntimeConfig{}, &config.SharedConfig{ClientLogLevel: "debug", ClientAPILogLevel: "warn"}},
		{&config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: true}}, &config.SharedConfig{ClientLogLevel: "info", ClientAPILogLevel: "error"}},
		{&config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: true}}, &config.SharedConfig{ClientLogLevel: "trace", ClientAPILogLevel: "debug"}},
	}

	for g := range 8 {
		wg.Add(1)

		go func(id int) {
			defer wg.Done()

			for i := range 25 {
				tc := configs[(id+i)%len(configs)]
				state.Apply(log, "testclient", syncStub, tc.rc, tc.sc)
			}
		}(g)
	}

	wg.Wait()

	finalRC := &config.RuntimeConfig{}
	finalSC := &config.SharedConfig{ClientLogLevel: "warn", ClientAPILogLevel: "info"}
	state.Apply(log, "testclient", syncStub, finalRC, finalSC)

	mu.Lock()
	defer mu.Unlock()

	assert.Equal(t, "warn", stub.level)
	assert.Equal(t, "info", stub.apiLevel)
}

type concurrentLogLevelSetter struct {
	mu    *sync.Mutex
	inner *stubLogLevelSetter
}

func (c *concurrentLogLevelSetter) SetLogLevel(level string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.inner.SetLogLevel(level)
}

func (c *concurrentLogLevelSetter) SetLogAPICalls(level string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.inner.SetLogAPICalls(level)
}

func TestClientLogStateResolveThenApply(t *testing.T) {
	var buf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&buf)
	log := logrus.NewEntry(l)

	var state ClientLogState

	rc := &config.RuntimeConfig{}
	sc := &config.SharedConfig{ClientLogLevel: "debug", ClientAPILogLevel: "warn"}

	clientLvl, apiLvl := state.Resolve(log, "matrixclient", rc, sc)
	assert.Equal(t, "debug", clientLvl)
	assert.Equal(t, "warn", apiLvl)
	assert.Contains(t, buf.String(), "enabling matrixclient logging: level: debug")
	assert.Contains(t, buf.String(), "enabling matrixclient API logging: level: warn")

	// First reload with identical config after Resolve is a complete no-op.
	buf.Reset()

	stub := &stubLogLevelSetter{}
	state.Apply(log, "matrixclient", stub, rc, sc)
	assert.Empty(t, buf.String())
	assert.Equal(t, 0, stub.levelCalls)
	assert.Equal(t, 0, stub.apiCalls)

	// Reload changing API level applies and logs only the change.
	buf.Reset()
	state.Apply(log, "matrixclient", stub, rc, &config.SharedConfig{ClientLogLevel: "debug", ClientAPILogLevel: "error"})
	assert.Equal(t, 0, stub.levelCalls)
	assert.Equal(t, 1, stub.apiCalls)
	assert.Equal(t, "error", stub.apiLevel)
	assert.Contains(t, buf.String(), "enabling matrixclient API logging: level: error")
	assert.NotContains(t, buf.String(), "enabling matrixclient logging:")
}

func TestNewLoggerCalculatesPrefixPadding(t *testing.T) {
	for _, prefix := range []string{
		"bridge/im",
		"bridge/slack",
		"bridge/signal",
		"bridge/matrix",
		"bridge/msteams",
		"bridge/mastodon",
		"bridge/whatsapp",
		"bridge/googlechat",
		"bridge/mattermost",
		"bridge/rocketchat",
	} {
		entry := NewLogger(prefix)
		tf, ok := entry.Logger.Formatter.(*prefixed.TextFormatter)
		assert.True(t, ok, "expected *prefixed.TextFormatter for %s", prefix)
		assert.Equal(t, len(prefix)+1, tf.PrefixPadding, "PrefixPadding mismatch for %s", prefix)

		var buf bytes.Buffer

		tf.ForceFormatting = true
		tf.DisableColors = true

		entry.Logger.SetOutput(&buf)
		entry.Info("hello")

		out := buf.String()
		assert.Contains(t, out, " "+prefix+": hello\n", "expected single space after %s:", prefix)
		assert.NotContains(t, out, "%!(EXTRA")
	}
}
