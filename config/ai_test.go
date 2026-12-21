//go:build !noai

package config

import (
	"testing"

	"github.com/42wim/matterircd/ai"
	"github.com/stretchr/testify/assert"
)

func TestAIConfigGetTokenDoesNotLeakAcrossProviders(t *testing.T) {
	// Default provider (empty -> gemini) must not send Token to Copilot.
	defaultGeminiCfg := AIConfig{
		Provider: "",
		Token:    "test-gemini-value", //nolint:gosec // test fixture
	}
	assert.Empty(t, defaultGeminiCfg.GetToken(ai.AICopilotProvider))
	assert.Empty(t, defaultGeminiCfg.GetToken(ai.AIGitHubProvider))
	assert.Equal(t, "test-gemini-value", defaultGeminiCfg.GetToken(ai.AIGeminiProvider))
	assert.Empty(t, defaultGeminiCfg.GetToken(ai.AIOpenAIProvider))

	// Gemini with ServiceAccountFile must not send generic Token to Copilot.
	vertexCfg := AIConfig{
		Provider:           ai.AIGeminiProvider,
		ServiceAccountFile: "/etc/matterircd/sa.json",
		Token:              "test-unrelated-value", //nolint:gosec // test fixture
	}
	assert.Empty(t, vertexCfg.GetToken(ai.AICopilotProvider))

	// Explicit Copilot provider still uses generic Token when CopilotToken is unset.
	copilotCfg := AIConfig{
		Provider: ai.AICopilotProvider,
		Token:    "test-copilot-value", //nolint:gosec // test fixture
	}
	assert.Equal(t, "test-copilot-value", copilotCfg.GetToken(ai.AICopilotProvider))
	assert.Empty(t, copilotCfg.GetToken(ai.AIGeminiProvider))
}

func TestAIConfigGetBaseURLAliasesAndGeminiIsolation(t *testing.T) {
	aliasCfg := AIConfig{
		URLs: map[string]string{
			ai.AIAnthropicProvider: "https://claude.internal/v1/",
			ai.AIGoogleProvider:    "https://gemini.internal/v1beta/",
			ai.AIMetaProvider:      "https://muse.internal/v1/",
			ai.AIGrokProvider:      "https://xai.internal/v1/",
		},
	}

	assert.Equal(t, "https://claude.internal/v1", aliasCfg.GetBaseURL(ai.AIClaudeProvider))
	assert.Equal(t, "https://gemini.internal/v1beta", aliasCfg.GetBaseURL(ai.AIGeminiProvider))
	assert.Equal(t, "https://muse.internal/v1", aliasCfg.GetBaseURL(ai.AIMuseProvider))
	assert.Equal(t, "https://xai.internal/v1", aliasCfg.GetBaseURL(ai.AIXAIProvider))

	// Explicit Gemini provider URL must not bleed into local/ollama/vllm providers.
	geminiProxyCfg := AIConfig{
		Provider: ai.AIGeminiProvider,
		URL:      "https://gemini-proxy.internal/v1beta",
	}
	assert.Equal(t, "https://gemini-proxy.internal/v1beta", geminiProxyCfg.GetBaseURL(ai.AIGeminiProvider))
	assert.Empty(t, geminiProxyCfg.GetBaseURL(ai.AIOllamaProvider))
	assert.Empty(t, geminiProxyCfg.GetBaseURL(ai.AILocalProvider))
	assert.Empty(t, geminiProxyCfg.GetBaseURL(ai.AIvLLMProvider))

	// Empty provider with URL still resolves for local providers.
	unsetProviderCfg := AIConfig{
		URL: "http://127.0.0.1:11434/v1/",
	}
	assert.Equal(t, "http://127.0.0.1:11434/v1", unsetProviderCfg.GetBaseURL(ai.AIOllamaProvider))
}
