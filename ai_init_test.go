//go:build !noai

package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/42wim/matterircd/config"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
)

func TestInitAIUnknownProviderAndSanitizedURL(t *testing.T) {
	// Nil logger must not panic.
	initAI(nil, config.AIConfig{Enabled: true, Provider: "openai"})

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

	// Uppercase hosted OpenAI hostname still requires a token, whereas local proxy URLs do not.
	buf.Reset()

	initAI(entry, config.AIConfig{
		Enabled:  true,
		Provider: "openai",
		URL:      "https://API.OPENAI.COM/v1",
	})
	assert.Contains(t, buf.String(), "token is missing")

	buf.Reset()

	initAI(entry, config.AIConfig{
		Enabled:  true,
		Provider: "openai",
		URL:      "http://localhost:8080/api.openai.com/v1",
	})
	assert.Contains(t, buf.String(), "AI summarization enabled")
}

func TestInitAIVertexLogsResolvedDefaultLocation(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	saJSON, err := json.Marshal(map[string]string{ //nolint:gosec // synthetic test fixture
		"type":         "service_account",
		"project_id":   "demo-project-123",
		"client_email": "bot@demo-project-123.iam.gserviceaccount.com",
		"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})),
		"token_uri":    "https://oauth2.googleapis.com/token",
	})
	if err != nil {
		t.Fatal(err)
	}

	saPath := filepath.Join(t.TempDir(), "sa.json")

	err = os.WriteFile(saPath, saJSON, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer

	l := logrus.New()
	l.SetFormatter(&logrus.TextFormatter{DisableQuote: true})
	l.SetOutput(&buf)

	initAI(logrus.NewEntry(l), config.AIConfig{
		Enabled:            true,
		Provider:           "gemini",
		ServiceAccountFile: saPath,
	})

	logs := buf.String()
	assert.Contains(t, logs, "project: demo-project-123")
	assert.Contains(t, logs, "region: global")

	// With RedactMessageLogs="all", initAI pseudonymizes custom URL hosts and Vertex project IDs.
	prevCfg := cfg

	t.Cleanup(func() { cfg = prevCfg })

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err = os.WriteFile(cfgPath, []byte("RedactMessageLogs = \"all\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	testCfg, err := config.Load(cfgPath, nil)
	if err != nil {
		t.Fatal(err)
	}

	testCfg.Close()

	cfg = testCfg

	buf.Reset()
	initAI(logrus.NewEntry(l), config.AIConfig{
		Enabled:            true,
		Provider:           "gemini",
		ServiceAccountFile: saPath,
	})
	assert.Contains(t, buf.String(), "project: "+config.RedactLogTeam(config.RedactLogAll, "demo-project-123"))
	assert.NotContains(t, buf.String(), "demo-project-123")

	buf.Reset()
	initAI(logrus.NewEntry(l), config.AIConfig{
		Enabled:  true,
		Provider: "openai",
		Token:    "tok",
		URL:      "https://private-llm.corp.example/v1",
	})
	assert.Contains(t, buf.String(), "url: https://"+config.RedactLogHost(config.RedactLogAll, "private-llm.corp.example")+"/v1")
	assert.NotContains(t, buf.String(), "private-llm.corp.example")
}
