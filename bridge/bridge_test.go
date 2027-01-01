package bridge

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/42wim/matterircd/config"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
)

type stubLogLevelSetter struct {
	level    string
	apiLevel string
}

func (s *stubLogLevelSetter) SetLogLevel(level string)    { s.level = level }
func (s *stubLogLevelSetter) SetLogAPICalls(level string) { s.apiLevel = level }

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
