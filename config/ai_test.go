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

	// Empty provider defaults to Gemini consistently across GetToken and GetBaseURL.
	unsetProviderCfg := AIConfig{
		URL:   "https://gemini-proxy.internal/v1beta/",
		Token: "proxy-key",
	}
	assert.Equal(t, "https://gemini-proxy.internal/v1beta", unsetProviderCfg.GetBaseURL(ai.AIGeminiProvider))
	assert.Equal(t, "https://gemini-proxy.internal/v1beta", unsetProviderCfg.GetBaseURL(ai.AIGoogleProvider))
	assert.Equal(t, "proxy-key", unsetProviderCfg.GetToken(ai.AIGeminiProvider))
	assert.Empty(t, unsetProviderCfg.GetBaseURL(ai.AIOllamaProvider))
	assert.Empty(t, unsetProviderCfg.GetBaseURL(ai.AILocalProvider))
	assert.Empty(t, unsetProviderCfg.GetBaseURL(ai.AIvLLMProvider))

	// Explicit local/ollama provider still uses c.URL.
	ollamaCfg := AIConfig{
		Provider: "  ollama  ",
		URL:      "http://127.0.0.1:11434/v1/",
		Token:    "ollama-key",
	}
	assert.Equal(t, "http://127.0.0.1:11434/v1", ollamaCfg.GetBaseURL(ai.AIOllamaProvider))
	assert.Equal(t, "ollama-key", ollamaCfg.GetToken(ai.AIOllamaProvider))
	assert.Equal(t, ai.DefaultGeminiBaseURL, ollamaCfg.GetBaseURL(ai.AIGeminiProvider))

	// Nil receiver is safe on GetBaseURL, GetToken, and GetModel.
	var nilAI *AIConfig
	assert.Empty(t, nilAI.GetBaseURL(ai.AIGeminiProvider))
	assert.Empty(t, nilAI.GetToken(ai.AIGeminiProvider))
	assert.Equal(t, ai.DefaultGeminiModel, nilAI.GetModel(ai.AIGeminiProvider))
}

func TestAIConfigGetModelScopesFallbackToConfiguredProvider(t *testing.T) {
	geminiCfg := AIConfig{
		Provider: ai.AIGeminiProvider,
		Model:    "gemini-2.5-pro",
		Models: map[string]string{
			ai.AIClaudeProvider: "claude-opus-4",
		},
	}

	assert.Equal(t, "gemini-2.5-pro", geminiCfg.GetModel(ai.AIGeminiProvider))
	assert.Equal(t, "gemini-2.5-pro", geminiCfg.GetModel(ai.AIGoogleProvider))
	assert.Equal(t, "claude-opus-4", geminiCfg.GetModel(ai.AIClaudeProvider))
	assert.Equal(t, "claude-opus-4", geminiCfg.GetModel(ai.AIAnthropicProvider))
	assert.Equal(t, ai.DefaultOpenAIModel, geminiCfg.GetModel(ai.AIOpenAIProvider))
	assert.Equal(t, ai.DefaultCopilotModel, geminiCfg.GetModel(ai.AICopilotProvider))

	// Unset Provider defaults to Gemini so top-level Model stays scoped to Gemini.
	unsetCfg := AIConfig{Model: "gemini-3-flash"}
	assert.Equal(t, "gemini-3-flash", unsetCfg.GetModel(ai.AIGeminiProvider))
	assert.Equal(t, "gemini-3-flash", unsetCfg.GetModel(ai.AIGoogleProvider))
	assert.Equal(t, "gemini-3-flash", unsetCfg.GetModel(""))
	assert.Equal(t, ai.DefaultOpenAIModel, unsetCfg.GetModel(ai.AIOpenAIProvider))

	// Local OpenAI-compatible aliases share top-level Model when configured.
	localCfg := AIConfig{Provider: ai.AIOllamaProvider, Model: "qwen3:32b"}
	assert.Equal(t, "qwen3:32b", localCfg.GetModel(ai.AIOllamaProvider))
	assert.Equal(t, "qwen3:32b", localCfg.GetModel(ai.AILocalProvider))
	assert.Equal(t, ai.DefaultOpenAIModel, localCfg.GetModel(ai.AIOpenAIProvider))
}
