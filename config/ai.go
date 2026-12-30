//go:build !noai

package config

import (
	"strings"

	"github.com/42wim/matterircd/ai"
)

// GetBaseURL resolves the endpoint base URL for the requested provider, ensuring
// credentials and requests are not dispatched to unrelated endpoints.
//
//nolint:funlen,gocyclo,gocognit
func (c *AIConfig) GetBaseURL(provider string) string {
	if c == nil {
		return ""
	}

	p := strings.ToLower(strings.TrimSpace(provider))

	if c.URLs != nil {
		if u, ok := c.URLs[p]; ok && u != "" {
			return strings.TrimRight(u, "/")
		}

		if alias := ai.ProviderAlias(p); alias != "" && c.URLs[alias] != "" {
			return strings.TrimRight(c.URLs[alias], "/")
		}
	}

	cfgP := strings.ToLower(strings.TrimSpace(c.Provider))

	switch p {
	case ai.AIClaudeProvider, ai.AIAnthropicProvider:
		if (cfgP == ai.AIClaudeProvider || cfgP == ai.AIAnthropicProvider) && c.URL != "" {
			return strings.TrimRight(c.URL, "/")
		}

		return ai.DefaultClaudeBaseURL
	case ai.AIDeepSeekProvider:
		if cfgP == ai.AIDeepSeekProvider && c.URL != "" {
			return strings.TrimRight(c.URL, "/")
		}

		return ai.DefaultDeepSeekBaseURL
	case ai.AIGeminiProvider, ai.AIGoogleProvider:
		if (cfgP == "" || cfgP == ai.AIGeminiProvider || cfgP == ai.AIGoogleProvider) && c.URL != "" {
			return strings.TrimRight(c.URL, "/")
		}

		return ai.DefaultGeminiBaseURL
	case ai.AIHetznerProvider:
		if cfgP == ai.AIHetznerProvider && c.URL != "" {
			return strings.TrimRight(c.URL, "/")
		}

		return ai.DefaultHetznerBaseURL
	case ai.AIMuseProvider, ai.AIMetaProvider:
		if (cfgP == ai.AIMuseProvider || cfgP == ai.AIMetaProvider) && c.URL != "" {
			return strings.TrimRight(c.URL, "/")
		}

		return ai.DefaultMuseBaseURL
	case ai.AIOpenAIProvider:
		if cfgP == ai.AIOpenAIProvider && c.URL != "" {
			return strings.TrimRight(c.URL, "/")
		}

		return ai.DefaultOpenAIBaseURL
	case ai.AIOpenRouterProvider:
		if cfgP == ai.AIOpenRouterProvider && c.URL != "" {
			return strings.TrimRight(c.URL, "/")
		}

		return ai.DefaultOpenRouterBaseURL
	case ai.AIOllamaProvider, ai.AILocalProvider, ai.AIvLLMProvider:
		if (cfgP == p || cfgP == ai.AILocalProvider || cfgP == ai.AIOllamaProvider || cfgP == ai.AIvLLMProvider) && c.URL != "" {
			return strings.TrimRight(c.URL, "/")
		}

		return ""
	case ai.AIXAIProvider, ai.AIGrokProvider:
		if (cfgP == ai.AIXAIProvider || cfgP == ai.AIGrokProvider) && c.URL != "" {
			return strings.TrimRight(c.URL, "/")
		}

		return ai.DefaultXAIBaseURL
	default:
		return ""
	}
}

// GetToken resolves the token for the requested provider, ensuring credentials
// do not cross provider or endpoint boundaries.
//
//nolint:funlen,gocyclo,gocognit
func (c *AIConfig) GetToken(provider string) string {
	if c == nil {
		return ""
	}

	p := strings.ToLower(strings.TrimSpace(provider))
	cfgP := strings.ToLower(strings.TrimSpace(c.Provider))

	switch p {
	case ai.AIClaudeProvider, ai.AIAnthropicProvider:
		if c.ClaudeToken != "" {
			return c.ClaudeToken
		}

		if cfgP == ai.AIClaudeProvider || cfgP == ai.AIAnthropicProvider {
			return c.Token
		}
	case ai.AICopilotProvider, ai.AIGitHubProvider:
		if c.CopilotToken != "" {
			return c.CopilotToken
		}

		if cfgP == ai.AICopilotProvider || cfgP == ai.AIGitHubProvider {
			return c.Token
		}
	case ai.AIDeepSeekProvider:
		if c.DeepSeekToken != "" {
			return c.DeepSeekToken
		}

		if cfgP == ai.AIDeepSeekProvider {
			return c.Token
		}
	case ai.AIGeminiProvider, ai.AIGoogleProvider:
		if c.GeminiToken != "" {
			return c.GeminiToken
		}

		if cfgP == "" || cfgP == ai.AIGeminiProvider || cfgP == ai.AIGoogleProvider {
			return c.Token
		}
	case ai.AIHetznerProvider:
		if c.HetznerToken != "" {
			return c.HetznerToken
		}

		if cfgP == ai.AIHetznerProvider {
			return c.Token
		}
	case ai.AIMuseProvider, ai.AIMetaProvider:
		if c.MuseToken != "" {
			return c.MuseToken
		}

		if cfgP == ai.AIMuseProvider || cfgP == ai.AIMetaProvider {
			return c.Token
		}
	case ai.AIOpenAIProvider:
		if c.OpenAIToken != "" {
			return c.OpenAIToken
		}

		if cfgP == ai.AIOpenAIProvider {
			return c.Token
		}
	case ai.AIOpenRouterProvider:
		if c.OpenRouterToken != "" {
			return c.OpenRouterToken
		}

		if cfgP == ai.AIOpenRouterProvider {
			return c.Token
		}
	case ai.AIOllamaProvider, ai.AILocalProvider, ai.AIvLLMProvider:
		if cfgP == p {
			return c.Token
		}
	case ai.AIXAIProvider, ai.AIGrokProvider:
		if c.XAIToken != "" {
			return c.XAIToken
		}

		if cfgP == ai.AIXAIProvider || cfgP == ai.AIGrokProvider {
			return c.Token
		}
	}

	return ""
}

func isLocalAIProvider(p string) bool {
	return p == ai.AIOllamaProvider || p == ai.AILocalProvider || p == ai.AIvLLMProvider
}

// GetModel resolves the configured model for the requested provider, scoping
// the top-level Model fallback to the configured default provider so a model
// configured for one provider does not leak to another.
func (c *AIConfig) GetModel(provider string) string {
	if c == nil {
		return ai.GetModel(provider, "", nil)
	}

	cfgP := strings.ToLower(strings.TrimSpace(c.Provider))
	if cfgP == "" {
		cfgP = ai.AIGeminiProvider
	}

	p := strings.ToLower(strings.TrimSpace(provider))
	if p == "" {
		p = cfgP
	}

	fallbackModel := ""
	if p == cfgP || ai.ProviderAlias(p) == cfgP || (isLocalAIProvider(p) && isLocalAIProvider(cfgP)) {
		fallbackModel = c.Model
	}

	return ai.GetModel(p, fallbackModel, c.Models)
}
