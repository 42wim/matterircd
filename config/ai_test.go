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
