//go:build !noai

package config

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/42wim/matterircd/ai"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func TestAIMLAPIDefaults(t *testing.T) {
	cfg := AIConfig{Provider: ai.AIAIMLAPIProvider}

	assert.Equal(t, "https://api.aimlapi.com/v1", cfg.GetBaseURL(ai.AIAIMLAPIProvider))
	assert.Equal(t, ai.DefaultAIMLAPIModel, ai.GetModel(ai.AIAIMLAPIProvider, "", nil))

	cfg.URL = "https://example.invalid/v1/"
	assert.Equal(t, "https://example.invalid/v1", cfg.GetBaseURL(ai.AIAIMLAPIProvider))

	// URL only applies to the configured provider.
	cfg.Provider = ai.AIOpenAIProvider
	assert.Equal(t, "https://api.aimlapi.com/v1", cfg.GetBaseURL(ai.AIAIMLAPIProvider))
}

func TestAIMLAPITokenFromConfig(t *testing.T) {
	for _, key := range []string{"AIMLAPIToken", "aimlapi_token"} {
		mainCfg := filepath.Join(t.TempDir(), "matterircd.toml")
		writeTestFile(t, mainCfg, "[ai]\nprovider = \"aimlapi\"\n"+key+" = \"aimlapi-secret\"\n")

		cfg, err := Load(mainCfg, pflag.NewFlagSet("test", pflag.ContinueOnError))
		if err != nil {
			t.Fatal(err)
		}

		rc := cfg.Current()
		assert.Equal(t, "aimlapi-secret", rc.AI.AIMLAPIToken, key)
		assert.Equal(t, "aimlapi-secret", rc.AI.GetToken(ai.AIAIMLAPIProvider), key)
	}
}

func TestAIMLAPITokenIsolation(t *testing.T) {
	cfg := AIConfig{
		Provider:     ai.AIGeminiProvider,
		Token:        "default-secret",
		AIMLAPIToken: "aimlapi-secret",
	}

	assert.Equal(t, "aimlapi-secret", cfg.GetToken(ai.AIAIMLAPIProvider))

	for _, p := range []string{
		ai.AIClaudeProvider, ai.AICopilotProvider, ai.AIDeepSeekProvider, ai.AIGeminiProvider,
		ai.AIHetznerProvider, ai.AIMuseProvider, ai.AIOpenAIProvider, ai.AIOpenRouterProvider,
		ai.AIOllamaProvider, ai.AILocalProvider, ai.AIvLLMProvider, ai.AIXAIProvider,
	} {
		assert.NotEqual(t, "aimlapi-secret", cfg.GetToken(p), p)
	}

	// The generic token belongs to the configured provider only.
	cfg.AIMLAPIToken = ""
	assert.Empty(t, cfg.GetToken(ai.AIAIMLAPIProvider))

	cfg.Provider = ai.AIAIMLAPIProvider
	assert.Equal(t, "default-secret", cfg.GetToken(ai.AIAIMLAPIProvider))
	assert.Empty(t, cfg.GetToken(ai.AIOpenAIProvider))
}

func TestAIMLAPITokenNotForwardedOnCrossHostRedirect(t *testing.T) {
	var foreignAuth []string

	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignAuth = append(foreignAuth, r.Header.Get("Authorization"))

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer foreign.Close()

	// Different hostname from the origin so this is a cross-host redirect.
	foreignURL := strings.Replace(foreign.URL, "127.0.0.1", "localhost", 1)

	var originAuth string

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originAuth = r.Header.Get("Authorization")

		http.Redirect(w, r, foreignURL+"/chat/completions", http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	cfg := AIConfig{
		Provider:     ai.AIAIMLAPIProvider,
		AIMLAPIToken: "aimlapi-secret",
		URLs:         map[string]string{ai.AIAIMLAPIProvider: origin.URL},
	}

	client, err := ai.NewOpenAIClient(cfg.GetToken(ai.AIAIMLAPIProvider), cfg.GetBaseURL(ai.AIAIMLAPIProvider), ai.GetModel(ai.AIAIMLAPIProvider, "", nil))
	if err != nil {
		t.Fatal(err)
	}

	_, err = client.Summarize(context.Background(), "hello", "")
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "Bearer aimlapi-secret", originAuth)
	assert.Equal(t, []string{""}, foreignAuth)
}
