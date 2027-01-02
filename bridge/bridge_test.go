package bridge

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/42wim/matterircd/config"
	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

type stubLogLevelSetter struct {
	level       string
	apiLevel    string
	redactLevel string
	levelCalls  int
	apiCalls    int
	redactCalls int
	order       []string
}

func (s *stubLogLevelSetter) SetLogLevel(level string) {
	s.level = level
	s.levelCalls++
	s.order = append(s.order, "level:"+level)
}

func (s *stubLogLevelSetter) SetLogAPICalls(level string) {
	s.apiLevel = level
	s.apiCalls++
	s.order = append(s.order, "api:"+level)
}

func (s *stubLogLevelSetter) SetRedactMessageLogs(level string) {
	s.redactLevel = level
	s.redactCalls++
	s.order = append(s.order, "redact:"+level)
}

type minimalLogLevelSetter struct {
	level    string
	apiLevel string
}

func (s *minimalLogLevelSetter) SetLogLevel(level string)    { s.level = level }
func (s *minimalLogLevelSetter) SetLogAPICalls(level string) { s.apiLevel = level }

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
	assert.Equal(t, "off", stub.redactLevel)
	assert.Empty(t, buf.String())

	// Backward compatibility: LogLevelSetter without RedactLogSetter works cleanly.
	minimal := &minimalLogLevelSetter{}
	ApplyClientLogLevels(log, "testclient", minimal, &config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: config.RedactLogAll}}, &config.SharedConfig{})
	assert.Equal(t, "info", minimal.level)
	assert.Equal(t, "error", minimal.apiLevel)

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

	// Safe levels (ClientLogLevel=info/warn, ClientAPILogLevel=error) with RedactMessageLogs="content" emit no warning.
	rc := &config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: config.RedactLogContent}}
	sc := &config.SharedConfig{ClientLogLevel: "warn", ClientAPILogLevel: "error"}
	clientLvl, apiLvl := ResolveClientLogLevels(log, "testclient", rc, sc)
	assert.Equal(t, "warn", clientLvl)
	assert.Equal(t, "error", apiLvl)
	assert.NotContains(t, buf.String(), "level=warning")

	// ClientAPILogLevel="warn" (explicit and implicit Profiling+Debug) emits WARN below "all".
	buf.Reset()

	sc = &config.SharedConfig{ClientLogLevel: "info", ClientAPILogLevel: "warn"}
	clientLvl, apiLvl = ResolveClientLogLevels(log, "matterclient", rc, sc)
	assert.Equal(t, "info", clientLvl)
	assert.Equal(t, "warn", apiLvl)
	assert.Contains(t, buf.String(), "level=warning")
	assert.Contains(t, buf.String(), "RedactMessageLogs=content is enabled, but matterclient ClientAPILogLevel=warn")
	assert.Contains(t, buf.String(), "RedactMessageLogs=all")

	buf.Reset()

	rcProfDebug := &config.RuntimeConfig{GlobalConfig: config.GlobalConfig{
		RedactMessageLogs: config.RedactLogContent,
		Profiling:         true,
		Debug:             true,
	}}
	clientLvl, apiLvl = ResolveClientLogLevels(log, "matterclient", rcProfDebug, &config.SharedConfig{})
	assert.Equal(t, "info", clientLvl)
	assert.Equal(t, "warn", apiLvl)
	assert.Contains(t, buf.String(), "level=warning")
	assert.Contains(t, buf.String(), "RedactMessageLogs=content is enabled, but matterclient ClientAPILogLevel=warn")

	// Verbose ClientLogLevel preserves configured level (trimmed) and emits a prominent WARN below "all".
	buf.Reset()

	sc = &config.SharedConfig{ClientLogLevel: " debug "}
	clientLvl, apiLvl = ResolveClientLogLevels(log, "msteamsclient", rc, sc)
	assert.Equal(t, "debug", clientLvl)
	assert.Equal(t, "error", apiLvl)
	assert.Contains(t, buf.String(), "enabling msteamsclient logging: level: debug")
	assert.Contains(t, buf.String(), "level=warning")
	assert.Contains(t, buf.String(), "RedactMessageLogs=content is enabled, but msteamsclient ClientLogLevel=debug")

	// Verbose ClientAPILogLevel (including implicit Profiling+Trace) preserves level and emits WARN below "all".
	buf.Reset()

	rcProfTrace := &config.RuntimeConfig{GlobalConfig: config.GlobalConfig{
		RedactMessageLogs: config.RedactLogContent,
		Profiling:         true,
		Trace:             true,
	}}
	clientLvl, apiLvl = ResolveClientLogLevels(log, "signalclient", rcProfTrace, &config.SharedConfig{})
	assert.Equal(t, "info", clientLvl)
	assert.Equal(t, "trace", apiLvl)
	assert.Contains(t, buf.String(), "level=warning")
	assert.Contains(t, buf.String(), "RedactMessageLogs=content is enabled, but signalclient ClientAPILogLevel=trace")

	// Both verbose emits combined WARN and keeps both levels intact.
	buf.Reset()

	sc = &config.SharedConfig{ClientLogLevel: "trace", ClientAPILogLevel: "debug"}
	clientLvl, apiLvl = ResolveClientLogLevels(log, "slackclient", rc, sc)
	assert.Equal(t, "trace", clientLvl)
	assert.Equal(t, "debug", apiLvl)
	assert.Contains(t, buf.String(), "level=warning")
	assert.Contains(t, buf.String(), "ClientLogLevel=trace and ClientAPILogLevel=debug")

	// RedactMessageLogs="all" suppresses the SDK warning since SDK adapters redact at "all".
	buf.Reset()

	rcAll := &config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: config.RedactLogAll}}
	clientLvl, apiLvl = ResolveClientLogLevels(log, "slackclient", rcAll, sc)
	assert.Equal(t, "trace", clientLvl)
	assert.Equal(t, "debug", apiLvl)
	assert.NotContains(t, buf.String(), "level=warning")

	// No warning when RedactMessageLogs is off.
	buf.Reset()

	rcNoRedact := &config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: config.RedactLogOff}}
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

	// First Apply logs explicit client level and invokes all setters (including initial redactLevel="off").
	state.Apply(log, "googlechatclient", stub, rc, sc)
	assert.Equal(t, "debug", stub.level)
	assert.Equal(t, "error", stub.apiLevel)
	assert.Equal(t, "off", stub.redactLevel)
	assert.Equal(t, 1, stub.levelCalls)
	assert.Equal(t, 1, stub.apiCalls)
	assert.Equal(t, 1, stub.redactCalls)
	assert.Contains(t, buf.String(), "enabling googlechatclient logging: level: debug")
	assert.NotContains(t, buf.String(), "API logging")

	// Unchanged reload emits no logs and skips redundant setter calls.
	buf.Reset()
	state.Apply(log, "googlechatclient", stub, rc, sc)
	assert.Empty(t, buf.String())
	assert.Equal(t, 1, stub.levelCalls)
	assert.Equal(t, 1, stub.apiCalls)
	assert.Equal(t, 1, stub.redactCalls)

	// Changing only ClientAPILogLevel logs only API logging and calls only SetLogAPICalls.
	buf.Reset()

	scAPI := &config.SharedConfig{ClientLogLevel: "debug", ClientAPILogLevel: "debug"}
	state.Apply(log, "googlechatclient", stub, rc, scAPI)
	assert.Equal(t, "debug", stub.apiLevel)
	assert.Equal(t, 1, stub.levelCalls)
	assert.Equal(t, 2, stub.apiCalls)
	assert.Equal(t, 1, stub.redactCalls)
	assert.NotContains(t, buf.String(), "enabling googlechatclient logging:")
	assert.Contains(t, buf.String(), "enabling googlechatclient API logging: level: debug")

	// Enabling RedactMessageLogs propagates level to SetRedactMessageLogs and warns without re-logging levels.
	buf.Reset()

	rcRedact := &config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: config.RedactLogContent}}
	state.Apply(log, "googlechatclient", stub, rcRedact, scAPI)
	assert.Equal(t, 1, stub.levelCalls)
	assert.Equal(t, 2, stub.apiCalls)
	assert.Equal(t, 2, stub.redactCalls)
	assert.Equal(t, "content", stub.redactLevel)
	assert.NotContains(t, buf.String(), "enabling googlechatclient")
	assert.Contains(t, buf.String(), "RedactMessageLogs=content is enabled, but googlechatclient ClientLogLevel=debug and ClientAPILogLevel=debug")

	// Unchanged reload with RedactMessageLogs still enabled stays silent and skips setters.
	buf.Reset()
	state.Apply(log, "googlechatclient", stub, rcRedact, scAPI)
	assert.Empty(t, buf.String())
	assert.Equal(t, 2, stub.redactCalls)

	// Upgrading RedactMessageLogs to "all" updates SetRedactMessageLogs without emitting a warning.
	buf.Reset()

	rcAll := &config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: config.RedactLogAll}}
	state.Apply(log, "googlechatclient", stub, rcAll, scAPI)
	assert.Equal(t, 3, stub.redactCalls)
	assert.Equal(t, "all", stub.redactLevel)
	assert.NotContains(t, buf.String(), "level=warning")

	// Dropping back to "content" with ClientAPILogLevel="error" emits only client-level warning.
	buf.Reset()
	state.Apply(log, "googlechatclient", stub, rcRedact, &config.SharedConfig{ClientLogLevel: "debug", ClientAPILogLevel: "error"})
	assert.Equal(t, 4, stub.redactCalls)
	assert.Equal(t, "content", stub.redactLevel)
	assert.Contains(t, buf.String(), "enabling googlechatclient API logging: level: error")
	assert.Contains(t, buf.String(), "RedactMessageLogs=content is enabled, but googlechatclient ClientLogLevel=debug —")

	buf.Reset()
	state.Apply(log, "googlechatclient", stub, rcRedact, &config.SharedConfig{ClientLogLevel: "debug", ClientAPILogLevel: "fatal"})
	assert.Equal(t, 4, stub.redactCalls)
	assert.Contains(t, buf.String(), "enabling googlechatclient API logging: level: fatal")
	assert.NotContains(t, buf.String(), "RedactMessageLogs=")

	// Clearing both levels back to defaults logs both transitions and updates setters.
	buf.Reset()
	state.Apply(log, "googlechatclient", stub, rcRedact, &config.SharedConfig{})
	assert.Equal(t, "info", stub.level)
	assert.Equal(t, "error", stub.apiLevel)
	assert.Equal(t, 2, stub.levelCalls)
	assert.Equal(t, 5, stub.apiCalls)
	assert.Equal(t, 4, stub.redactCalls)
	assert.Contains(t, buf.String(), "enabling googlechatclient logging: level: info")
	assert.Contains(t, buf.String(), "enabling googlechatclient API logging: level: error")
	assert.NotContains(t, buf.String(), "RedactMessageLogs=")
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
		{&config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: config.RedactLogUsers}}, &config.SharedConfig{ClientLogLevel: "info", ClientAPILogLevel: "error"}},
		{&config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: config.RedactLogAll}}, &config.SharedConfig{ClientLogLevel: "trace", ClientAPILogLevel: "debug"}},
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

	finalRC := &config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: config.RedactLogUsers}}
	finalSC := &config.SharedConfig{ClientLogLevel: "warn", ClientAPILogLevel: "info"}
	state.Apply(log, "testclient", syncStub, finalRC, finalSC)

	mu.Lock()
	defer mu.Unlock()

	assert.Equal(t, "warn", stub.level)
	assert.Equal(t, "info", stub.apiLevel)
	assert.Equal(t, "users", stub.redactLevel)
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

func (c *concurrentLogLevelSetter) SetRedactMessageLogs(level string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.inner.SetRedactMessageLogs(level)
}

func TestClientLogStateResolveThenApply(t *testing.T) {
	var buf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&buf)
	log := logrus.NewEntry(l)

	var state ClientLogState

	rc := &config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: config.RedactLogContent}}
	sc := &config.SharedConfig{ClientLogLevel: "debug", ClientAPILogLevel: "warn"}

	clientLvl, apiLvl, redactLvl := state.ResolveWithRedact(log, "matrixclient", rc, sc)
	assert.Equal(t, "debug", clientLvl)
	assert.Equal(t, "warn", apiLvl)
	assert.Equal(t, "content", redactLvl)
	assert.Contains(t, buf.String(), "enabling matrixclient logging: level: debug")
	assert.Contains(t, buf.String(), "enabling matrixclient API logging: level: warn")

	// First reload with identical config after ResolveWithRedact is a complete no-op.
	buf.Reset()

	stub := &stubLogLevelSetter{}
	state.Apply(log, "matrixclient", stub, rc, sc)
	assert.Empty(t, buf.String())
	assert.Equal(t, 0, stub.levelCalls)
	assert.Equal(t, 0, stub.apiCalls)
	assert.Equal(t, 0, stub.redactCalls)

	// Reload changing API level applies and logs only the change.
	buf.Reset()
	state.Apply(log, "matrixclient", stub, rc, &config.SharedConfig{ClientLogLevel: "debug", ClientAPILogLevel: "error"})
	assert.Equal(t, 0, stub.levelCalls)
	assert.Equal(t, 1, stub.apiCalls)
	assert.Equal(t, 0, stub.redactCalls)
	assert.Equal(t, "error", stub.apiLevel)
	assert.Contains(t, buf.String(), "enabling matrixclient API logging: level: error")

	// Reload changing RedactMessageLogs applies only SetRedactMessageLogs.
	buf.Reset()

	rcAll := &config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: config.RedactLogAll}}
	state.Apply(log, "matrixclient", stub, rcAll, &config.SharedConfig{ClientLogLevel: "debug", ClientAPILogLevel: "error"})
	assert.Equal(t, 0, stub.levelCalls)
	assert.Equal(t, 1, stub.apiCalls)
	assert.Equal(t, 1, stub.redactCalls)
	assert.Equal(t, "all", stub.redactLevel)
	assert.NotContains(t, buf.String(), "enabling matrixclient logging:")

	// Legacy 2-return Resolve leaves redaction untracked so the first Apply
	// with identical config still propagates SetRedactMessageLogs.
	var legacyState ClientLogState

	legacyStub := &stubLogLevelSetter{}
	legacyClientLvl, legacyAPILvl := legacyState.Resolve(log, "legacyclient", rcAll, sc)
	assert.Equal(t, "debug", legacyClientLvl)
	assert.Equal(t, "warn", legacyAPILvl)

	legacyState.Apply(log, "legacyclient", legacyStub, rcAll, sc)
	assert.Equal(t, 0, legacyStub.levelCalls)
	assert.Equal(t, 0, legacyStub.apiCalls)
	assert.Equal(t, 1, legacyStub.redactCalls)
	assert.Equal(t, "all", legacyStub.redactLevel)

	// Subsequent unchanged Apply after legacy Resolve + Apply is a complete no-op.
	legacyState.Apply(log, "legacyclient", legacyStub, rcAll, sc)
	assert.Equal(t, 1, legacyStub.redactCalls)
}

func TestRegisterAndReconcileReloadHookConcurrentReload(t *testing.T) {
	// Nil-safe no-op.
	RegisterAndReconcileReloadHook(nil, nil)()

	l := logrus.New()
	l.SetOutput(io.Discard)
	log := logrus.NewEntry(l)

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	for iter := range 10 {
		err := os.WriteFile(cfgPath, []byte("RedactMessageLogs = \"off\"\n[matrix]\nClientLogLevel = \"info\"\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-reconcile", pflag.ContinueOnError))
		if err != nil {
			t.Fatal(err)
		}

		cfg.Close()

		var (
			state ClientLogState
			mu    sync.Mutex
			wg    sync.WaitGroup
		)

		stub := &stubLogLevelSetter{}
		syncStub := &concurrentLogLevelSetter{mu: &mu, inner: stub}

		startCh := make(chan struct{})

		wg.Go(func() {
			<-startCh

			for _, tier := range []string{"content", "users", "all"} {
				writeErr := os.WriteFile(cfgPath, []byte("RedactMessageLogs = \""+tier+"\"\n[matrix]\nClientLogLevel = \"debug\"\n"), 0o600)
				if writeErr != nil {
					t.Errorf("iter %d: WriteFile: %v", iter, writeErr)

					return
				}

				reloadErr := cfg.Reload()
				if reloadErr != nil {
					t.Errorf("iter %d: Reload: %v", iter, reloadErr)

					return
				}
			}
		})

		close(startCh)

		unregister := RegisterAndReconcileReloadHook(cfg, func(rc *config.RuntimeConfig) {
			state.Apply(log, "matrixclient", syncStub, rc, &rc.Matrix.SharedConfig)
		})

		wg.Wait()
		unregister()

		mu.Lock()
		gotRedact := stub.redactLevel
		gotLevel := stub.level
		mu.Unlock()

		assert.Equal(t, "all", gotRedact, "iter %d: stale startup snapshot must never overwrite latest reload", iter)
		assert.Equal(t, "debug", gotLevel, "iter %d: stale startup snapshot must never overwrite latest reload", iter)
	}
}

func TestClientLogStateApplyOrdering(t *testing.T) {
	l := logrus.New()
	l.SetOutput(io.Discard)
	log := logrus.NewEntry(l)

	var state ClientLogState

	stub := &stubLogLevelSetter{}

	// Initial Apply configures redaction before client/API log levels.
	state.Apply(log, "testclient", stub,
		&config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: config.RedactLogOff}},
		&config.SharedConfig{ClientLogLevel: "info", ClientAPILogLevel: "error"},
	)
	assert.Equal(t, []string{"redact:off", "level:info", "api:error"}, stub.order)

	// Combined reload tightening redaction and raising verbosity applies
	// SetRedactMessageLogs BEFORE SetLogLevel and SetLogAPICalls.
	stub.order = nil
	state.Apply(log, "testclient", stub,
		&config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: config.RedactLogAll}},
		&config.SharedConfig{ClientLogLevel: "trace", ClientAPILogLevel: "trace"},
	)
	assert.Equal(t, []string{"redact:all", "level:trace", "api:trace"}, stub.order)

	// Combined reload lowering verbosity and loosening redaction lowers
	// SetLogLevel and SetLogAPICalls BEFORE SetRedactMessageLogs.
	stub.order = nil
	state.Apply(log, "testclient", stub,
		&config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: config.RedactLogOff}},
		&config.SharedConfig{ClientLogLevel: "info", ClientAPILogLevel: "error"},
	)
	assert.Equal(t, []string{"level:info", "api:error", "redact:off"}, stub.order)

	// Stateless ApplyClientLogLevels (nil state) applies redaction first when
	// enabled, and last when disabled.
	stub.order = nil
	ApplyClientLogLevels(log, "testclient", stub,
		&config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: config.RedactLogUsers}},
		&config.SharedConfig{ClientLogLevel: "debug", ClientAPILogLevel: "warn"},
	)
	assert.Equal(t, []string{"redact:users", "level:debug", "api:warn"}, stub.order)

	stub.order = nil
	ApplyClientLogLevels(log, "testclient", stub,
		&config.RuntimeConfig{GlobalConfig: config.GlobalConfig{RedactMessageLogs: config.RedactLogOff}},
		&config.SharedConfig{ClientLogLevel: "info", ClientAPILogLevel: "error"},
	)
	assert.Equal(t, []string{"level:info", "api:error", "redact:off"}, stub.order)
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
