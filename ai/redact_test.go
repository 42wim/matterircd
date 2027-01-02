package ai

import (
	"bytes"
	"errors"
	"net/http"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
)

func TestSetRedactMessageLogsRedactsTransportErrors(t *testing.T) {
	prevLogger := logger.Load()
	prevRedact := redactMessageLogs.Load()

	t.Cleanup(func() {
		logger.Store(prevLogger)
		redactMessageLogs.Store(prevRedact)
	})

	var buf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&buf)
	SetLogger(logrus.NewEntry(l))

	sampleErr := errors.New("dial tcp: lookup internal-llm.corp.example: no such host")

	SetRedactMessageLogs(false)
	assert.Equal(t, sampleErr, redactAILogError(sampleErr))

	_, ok, _ := computeRetryDelay(t.Context(), "openai", sampleErr, 0, 2, nil)
	assert.True(t, ok)
	assert.Contains(t, buf.String(), "internal-llm.corp.example")

	buf.Reset()
	SetRedactMessageLogs(true)

	_, ok, _ = computeRetryDelay(t.Context(), "openai", sampleErr, 0, 2, (*http.Response)(nil))
	assert.True(t, ok)
	assert.NotContains(t, buf.String(), "internal-llm.corp.example")
	assert.Contains(t, buf.String(), "[redacted, ")

	if !testing.Short() {
		SetRedactMessageLogs(false)

		allocs := testing.AllocsPerRun(100, func() {
			_ = redactAILogError(sampleErr)
		})
		assert.Zero(t, allocs, "redactAILogError disabled")

		SetRedactMessageLogs(true)

		allocs = testing.AllocsPerRun(100, func() {
			_ = redactAILogError(sampleErr)
		})
		assert.Zero(t, allocs, "redactAILogError short wrap")
	}
}
