package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

type Summarizer interface {
	Summarize(ctx context.Context, prompt string, thinking string) (*SummaryResult, error)
}

type Usage struct {
	PromptTokens     int
	CacheHitTokens   int
	CacheMissTokens  int
	CompletionTokens int
	TotalTokens      int
	ReasoningTokens  int
	Cost             float64
}

type SummaryResult struct {
	Content string
	Model   string
	Usage   Usage
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatUsage struct {
	PromptTokens          int     `json:"prompt_tokens"`
	CompletionTokens      int     `json:"completion_tokens"`
	TotalTokens           int     `json:"total_tokens"`
	PromptCacheHitTokens  int     `json:"prompt_cache_hit_tokens"`
	PromptCacheMissTokens int     `json:"prompt_cache_miss_tokens"`
	Cost                  float64 `json:"cost,omitempty"`
	PromptTokensDetails   *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details,omitempty"`
}

type chatResponse struct {
	Model   string `json:"model,omitempty"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Usage *chatUsage `json:"usage,omitempty"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func parseChatUsage(u *chatUsage) Usage {
	if u == nil {
		return Usage{}
	}

	cacheHit := u.PromptCacheHitTokens
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		cacheHit = u.PromptTokensDetails.CachedTokens
	}

	cacheHit = max(cacheHit, 0)

	cacheMiss := max(u.PromptCacheMissTokens, 0)

	promptTokens := u.PromptTokens
	if promptTokens == 0 && (cacheHit > 0 || cacheMiss > 0) {
		promptTokens = cacheHit + cacheMiss
	}

	if cacheMiss == 0 && promptTokens > 0 {
		cacheMiss = max(promptTokens-cacheHit, 0)
	}

	res := Usage{
		PromptTokens:     promptTokens,
		CacheHitTokens:   cacheHit,
		CacheMissTokens:  cacheMiss,
		CompletionTokens: u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
	}

	if u.CompletionTokensDetails != nil {
		res.ReasoningTokens = u.CompletionTokensDetails.ReasoningTokens
	}

	if u.Cost > 0 {
		res.Cost = u.Cost
	}

	if res.TotalTokens == 0 && (res.PromptTokens > 0 || res.CompletionTokens > 0) {
		res.TotalTokens = res.PromptTokens + res.CompletionTokens
	}

	return res
}

const (
	AIAnthropicProvider  = "anthropic"
	AIClaudeProvider     = "claude"
	AICopilotProvider    = "copilot"
	AIDeepSeekProvider   = "deepseek"
	AIGeminiProvider     = "gemini"
	AIGitHubProvider     = "github"
	AIGoogleProvider     = "google"
	AIGrokProvider       = "grok"
	AIHetznerProvider    = "hetzner"
	AILocalProvider      = "local"
	AIMetaProvider       = "meta"
	AIMuseProvider       = "muse"
	AIOllamaProvider     = "ollama"
	AIOpenAIProvider     = "openai"
	AIOpenRouterProvider = "openrouter"
	AIvLLMProvider       = "vllm"
	AIXAIProvider        = "xai"

	roleUser            = "user"
	headerAuthorization = "Authorization"
	headerContentType   = "Content-Type"
	contentTypeJSON     = "application/json"

	thinkingOff    = "off"
	thinkingNone   = "none"
	thinkingLow    = "low"
	thinkingMedium = "medium"
	thinkingMed    = "med"
	thinkingHigh   = "high"

	DefaultClaudeModel     = "claude-sonnet-5"
	DefaultCopilotModel    = "gpt-6-luna"
	DefaultDeepSeekModel   = "deepseek-chat"
	DefaultGeminiModel     = "gemini-4-hydrogen"
	DefaultHetznerModel    = "meta-llama/Meta-Llama-3.1-70B-Instruct"
	DefaultLocalModel      = "llama3.2"
	DefaultMuseModel       = "muse-spark-1.3"
	DefaultOpenAIModel     = "gpt-6-luna"
	DefaultOpenRouterModel = "google/gemini-4-hydrogen"
	DefaultXAIModel        = "grok-2"

	DefaultClaudeBaseURL     = "https://api.anthropic.com/v1"
	DefaultDeepSeekBaseURL   = "https://api.deepseek.com"
	DefaultGeminiBaseURL     = "https://generativelanguage.googleapis.com/v1beta"
	DefaultHetznerBaseURL    = "https://inference.hetzner.com/api/v1"
	DefaultMuseBaseURL       = "https://api.meta.ai/v1"
	DefaultOpenAIBaseURL     = "https://api.openai.com/v1"
	DefaultOpenRouterBaseURL = "https://openrouter.ai/api/v1"
	DefaultXAIBaseURL        = "https://api.x.ai/v1"

	AnthropicAPIVersion = "2023-06-01"
)

// ProviderAlias returns the alternate configuration key alias for provider, or "".
func ProviderAlias(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case AIClaudeProvider:
		return AIAnthropicProvider
	case AIAnthropicProvider:
		return AIClaudeProvider
	case AICopilotProvider:
		return AIGitHubProvider
	case AIGitHubProvider:
		return AICopilotProvider
	case AIGeminiProvider:
		return AIGoogleProvider
	case AIGoogleProvider:
		return AIGeminiProvider
	case AIMuseProvider:
		return AIMetaProvider
	case AIMetaProvider:
		return AIMuseProvider
	case AIXAIProvider:
		return AIGrokProvider
	case AIGrokProvider:
		return AIXAIProvider
	default:
		return ""
	}
}

// GetModel resolves the AI model to use based on provider, fallback model, and the models map.
//
//nolint:gocyclo
func GetModel(provider, fallbackModel string, models map[string]string) string {
	p := strings.ToLower(strings.TrimSpace(provider))

	if models != nil {
		if m, ok := models[p]; ok && m != "" {
			return m
		}

		if alias := ProviderAlias(p); alias != "" && models[alias] != "" {
			return models[alias]
		}
	}

	if fallbackModel != "" {
		return fallbackModel
	}

	switch p {
	case AIClaudeProvider, AIAnthropicProvider:
		return DefaultClaudeModel
	case AICopilotProvider, AIGitHubProvider:
		return DefaultCopilotModel
	case AIDeepSeekProvider:
		return DefaultDeepSeekModel
	case AIHetznerProvider:
		return DefaultHetznerModel
	case AIMuseProvider, AIMetaProvider:
		return DefaultMuseModel
	case AIOpenAIProvider:
		return DefaultOpenAIModel
	case AIOpenRouterProvider:
		return DefaultOpenRouterModel
	case AIOllamaProvider, AILocalProvider, AIvLLMProvider:
		return DefaultLocalModel
	case AIXAIProvider, AIGrokProvider:
		return DefaultXAIModel
	default:
		return DefaultGeminiModel
	}
}

var logger *logrus.Entry

// SetLogger sets the logger for the ai package.
func SetLogger(l *logrus.Entry) {
	logger = l
}

func logWarnf(format string, args ...any) {
	if logger != nil {
		logger.Warnf(format, args...)
	}
}

const (
	defaultMaxRetries  = 3
	maxAIResponseBytes = 10 << 20
	maxAIErrorBytes    = 64 << 10
)

func decodeJSONBody(r io.Reader, limit int64, dst any) error {
	return json.NewDecoder(io.LimitReader(r, limit)).Decode(dst)
}

func sanitizeAIErrorText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func sleepWithContext(ctx context.Context, d time.Duration) (bool, error) {
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-time.After(d):
		return true, nil
	}
}

func parseRetryAfter(resp *http.Response) time.Duration {
	if resp == nil {
		return 0
	}

	header := resp.Header.Get("Retry-After")
	if header == "" {
		header = resp.Header.Get("X-RateLimit-Reset") //nolint:canonicalheader
	}

	if header != "" {
		seconds, sErr := strconv.Atoi(header)
		if sErr == nil && seconds > 0 {
			return time.Duration(seconds) * time.Second
		}

		resetTime, tErr := http.ParseTime(header)
		if tErr == nil {
			if wait := time.Until(resetTime); wait > 0 {
				return wait
			}
		}
	}

	return 0
}

func handleRetry(ctx context.Context, name string, err error, current, maxLimit int, resp *http.Response) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}

	if current >= maxLimit {
		return false, nil
	}

	sleepDuration := time.Duration(current+1) * time.Second

	if resp == nil {
		logWarnf("Network error on %s (resp is nil, err: %v), backing off: %s (attempt %d/%d)",
			name, err, sleepDuration, current+1, maxLimit)

		return sleepWithContext(ctx, sleepDuration)
	}

	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		wait := parseRetryAfter(resp)
		if wait <= 0 || wait > 30*time.Second {
			wait = sleepDuration
		}

		logWarnf("Rate limited (429) on %s, backing off: %s (attempt %d/%d)",
			name, wait, current+1, maxLimit)

		return sleepWithContext(ctx, wait)

	case resp.StatusCode >= http.StatusInternalServerError:
		logWarnf("Transient error %d on %s, backing off: %s (attempt %d/%d)",
			resp.StatusCode, name, sleepDuration, current+1, maxLimit)

		return sleepWithContext(ctx, sleepDuration)

	case resp.StatusCode >= 300 && resp.StatusCode < 500:
		// Client errors (4xx) usually shouldn't be retried unless it's a 429
		return false, nil

	default:
		return sleepWithContext(ctx, sleepDuration)
	}
}

func doPostWithRetry(ctx context.Context, client *http.Client, name, url string, headers map[string]string, body []byte) (*http.Response, error) {
	if client == nil {
		client = http.DefaultClient
	}

	retryCount := 0

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}

		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, err := client.Do(req)
		if err == nil && resp.StatusCode == http.StatusOK {
			return resp, nil
		}

		shouldRetry, hErr := handleRetry(ctx, name, err, retryCount, defaultMaxRetries, resp)
		if hErr != nil {
			if resp != nil {
				_ = resp.Body.Close()
			}

			return nil, hErr
		}

		if shouldRetry {
			if resp != nil {
				_ = resp.Body.Close()
			}

			retryCount++

			continue
		}

		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}

			return nil, err
		}

		return resp, nil
	}
}
