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
	prevModelFn := redactModelFn.Load()

	t.Cleanup(func() {
		logger.Store(prevLogger)
		redactMessageLogs.Store(prevRedact)
		redactModelFn.Store(prevModelFn)
	})

	var buf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&buf)
	SetLogger(logrus.NewEntry(l))
	SetRedactModelFunc(nil)

	sampleErr := errors.New("dial tcp: lookup internal-llm.corp.example: no such host")

	SetRedactMessageLogs(false)
	assert.False(t, RedactMessageLogsEnabled())
	assert.Equal(t, sampleErr, redactAILogError(sampleErr))

	vertexModel := "projects/my-secret-gcp-project/locations/us-central1/publishers/google/models/gemini-2.5-pro"
	assert.Equal(t, vertexModel, redactAIModelForLog(vertexModel))

	_, ok, _ := computeRetryDelay(t.Context(), "openai", sampleErr, 0, 2, nil)
	assert.True(t, ok)
	assert.Contains(t, buf.String(), "internal-llm.corp.example")

	buf.Reset()
	SetRedactMessageLogs(true)
	assert.True(t, RedactMessageLogsEnabled())
	assert.Equal(t, "projects/[redacted, 21B]/locations/us-central1/publishers/google/models/gemini-2.5-pro", redactAIModelForLog(vertexModel))
	assert.NotContains(t, redactAIModelForLog(vertexModel), "my-secret-gcp-project")
	assert.NotContains(t, redactAIModelForLog("PROJECTS/my-secret-gcp-project/locations/us-east5/publishers/anthropic/models/claude-3-5-sonnet"), "my-secret-gcp-project")
	assert.NotContains(t, redactAIModelForLog("projects//v1/projects/my-secret-gcp-project/locations/us-central1/models/gemini-2.5-pro"), "my-secret-gcp-project")
	assert.Equal(t, "gemini-2.5-pro", redactAIModelForLog("gemini-2.5-pro"))

	// Optional model-redactor callback (used at RedactMessageLogs="all") overrides fallback format,
	// and is skipped when redaction is disabled or model is empty.
	called := false

	SetRedactModelFunc(func(m string) string {
		called = true

		return "projects/t:deadbeef/..."
	})
	assert.Equal(t, "projects/t:deadbeef/...", redactAIModelForLog(vertexModel))
	assert.True(t, called)

	called = false

	assert.Empty(t, redactAIModelForLog(""))
	assert.False(t, called)

	SetRedactMessageLogs(false)
	assert.Equal(t, vertexModel, redactAIModelForLog(vertexModel))
	assert.False(t, called)

	SetRedactMessageLogs(true)
	SetRedactModelFunc(nil)

	_, ok, _ = computeRetryDelay(t.Context(), "openai", sampleErr, 0, 2, (*http.Response)(nil))
	assert.True(t, ok)
	assert.NotContains(t, buf.String(), "internal-llm.corp.example")
	assert.Contains(t, buf.String(), "[redacted, ")

	if !testing.Short() {
		SetRedactMessageLogs(false)

		allocs := testing.AllocsPerRun(100, func() {
			_ = redactAILogError(sampleErr)
			_ = redactAIModelForLog(vertexModel)
		})
		assert.Zero(t, allocs, "disabled redactAILogError and redactAIModelForLog")

		SetRedactMessageLogs(true)

		allocs = testing.AllocsPerRun(100, func() {
			_ = redactAILogError(sampleErr)
			_ = redactAIModelForLog("Claude-3.5-Sonnet")
		})
		assert.Zero(t, allocs, "redactAILogError short wrap and standard model")
	}
}
