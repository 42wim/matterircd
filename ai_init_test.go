//go:build !noai

package main

import (
	"bytes"
	"testing"

	"github.com/42wim/matterircd/config"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
)

func TestInitAIUnknownProviderAndSanitizedURL(t *testing.T) {
	var buf bytes.Buffer

	l := logrus.New()
	l.SetFormatter(&logrus.TextFormatter{DisableQuote: true})
	l.SetOutput(&buf)
	entry := logrus.NewEntry(l)

	initAI(entry, config.AIConfig{
		Enabled:  true,
		Provider: "typo-provider",
		Token:    "tok",
	})

	assert.Contains(t, buf.String(), `provider "typo-provider" is unknown`)

	buf.Reset()

	fixtureURL := "https://user:secret@proxy.example.com/v1?api_key=leak#frag" //nolint:gosec // test fixture

	initAI(entry, config.AIConfig{
		Enabled:  true,
		Provider: "openai",
		Token:    "tok",
		URL:      fixtureURL,
	})

	logs := buf.String()
	assert.Contains(t, logs, "url: https://proxy.example.com/v1")
	assert.NotContains(t, logs, "secret")
	assert.NotContains(t, logs, "api_key=leak")
}
