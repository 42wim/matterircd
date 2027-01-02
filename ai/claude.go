package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

type ClaudeClient struct {
	token      string
	baseURL    string
	model      string
	httpClient *http.Client
}

type claudeRequest struct {
	Model        string              `json:"model"`
	MaxTokens    int                 `json:"max_tokens"`
	Messages     []chatMessage       `json:"messages"`
	Thinking     *claudeThinking     `json:"thinking,omitempty"`
	OutputConfig *claudeOutputConfig `json:"output_config,omitempty"`
}

type claudeThinking struct {
	Type string `json:"type"`
}

type claudeOutputConfig struct {
	Effort string `json:"effort,omitempty"`
}

const (
	claudeThinkingAdaptive = "adaptive"
	claudeThinkingDisabled = "disabled"
)

func parseSmallPositiveInt(s string) (int, bool) {
	if len(s) == 0 || len(s) > 2 {
		return 0, false
	}

	val := 0

	for i := range len(s) {
		if !isASCIIDigit(s[i]) {
			return 0, false
		}

		val = val*10 + int(s[i]-'0')
	}

	return val, true
}

func parseClaudeVersion(model string) (int, int, bool) {
	if idx := strings.LastIndexByte(model, '/'); idx >= 0 {
		model = model[idx+1:]
	}

	rest, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(model)), "claude-")
	if !ok || rest == "" {
		return 0, 0, false
	}

	parts := strings.Split(rest, "-")
	for i, part := range parts {
		if majStr, minStr, hasDot := strings.Cut(part, "."); hasDot {
			maj, majOK := parseSmallPositiveInt(majStr)
			minVal, minOK := parseSmallPositiveInt(minStr)

			if majOK && minOK {
				return maj, minVal, true
			}

			continue
		}

		maj, majOK := parseSmallPositiveInt(part)
		if !majOK {
			continue
		}

		minVal := 0

		if i+1 < len(parts) {
			if nextMin, nextOK := parseSmallPositiveInt(parts[i+1]); nextOK {
				minVal = nextMin
			}
		}

		return maj, minVal, true
	}

	return 0, 0, false
}

func claudeSupportsAdaptiveThinking(model string) bool {
	major, minor, ok := parseClaudeVersion(model)
	if !ok {
		return true
	}

	return major > 4 || (major == 4 && minor >= 6)
}

func resolveClaudeThinking(model, mode string) (*claudeThinking, *claudeOutputConfig) {
	// Claude models prior to 4.6 do not support adaptive thinking or output_config.effort;
	// omit thinking fields rather than sending an unsupported schema that triggers a 400 error.
	if !claudeSupportsAdaptiveThinking(model) {
		return nil, nil
	}

	m := strings.ToLower(strings.TrimSpace(mode))

	switch m {
	case thinkingOff, thinkingNone:
		return &claudeThinking{Type: claudeThinkingDisabled}, nil
	case thinkingLow, thinkingMedium, thinkingHigh:
		return &claudeThinking{Type: claudeThinkingAdaptive}, &claudeOutputConfig{Effort: m}
	case thinkingMed:
		return &claudeThinking{Type: claudeThinkingAdaptive}, &claudeOutputConfig{Effort: thinkingMedium}
	default:
		return nil, nil
	}
}

type claudeUsage struct {
	InputTokens              int `json:"input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	OutputTokens             int `json:"output_tokens"`
}

type claudeResponse struct {
	Model      string `json:"model,omitempty"`
	StopReason string `json:"stop_reason,omitempty"`
	Content    []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Usage *claudeUsage `json:"usage,omitempty"`
	Error *struct {
		Type    string `json:"type,omitempty"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func parseClaudeUsage(u *claudeUsage) Usage {
	if u == nil {
		return Usage{}
	}

	cacheHit := max(u.CacheReadInputTokens, 0)
	cacheMiss := max(u.InputTokens, 0) + max(u.CacheCreationInputTokens, 0)
	promptTokens := cacheHit + cacheMiss
	completionTokens := max(u.OutputTokens, 0)

	return Usage{
		PromptTokens:     promptTokens,
		CacheHitTokens:   cacheHit,
		CacheMissTokens:  cacheMiss,
		CompletionTokens: completionTokens,
		TotalTokens:      promptTokens + completionTokens,
	}
}

// NewClaudeClient creates a client targeting Anthropic Claude Messages REST API.
func NewClaudeClient(token, baseURL, model string) (*ClaudeClient, error) {
	if token == "" {
		return nil, errors.New("anthropic token is required")
	}

	if baseURL == "" {
		baseURL = DefaultClaudeBaseURL
	}

	baseURL = strings.TrimRight(baseURL, "/")

	if model == "" {
		model = DefaultClaudeModel
	}

	return &ClaudeClient{
		token:      token,
		baseURL:    baseURL,
		model:      model,
		httpClient: newAIHTTPClient(defaultAITimeout),
	}, nil
}

// BaseURL returns the configured base URL.
func (c *ClaudeClient) BaseURL() string {
	return c.baseURL
}

//nolint:funlen,gocyclo
func (c *ClaudeClient) Summarize(ctx context.Context, prompt string, thinking string) (*SummaryResult, error) {
	maxTokens := 4096

	reqBody := claudeRequest{
		Model:     c.model,
		MaxTokens: maxTokens,
		Messages: []chatMessage{
			{
				Role:    roleUser,
				Content: prompt,
			},
		},
	}

	thinkingCfg, outputCfg := resolveClaudeThinking(c.model, thinking)
	if thinkingCfg != nil {
		reqBody.Thinking = thinkingCfg
		reqBody.OutputConfig = outputCfg

		if thinkingCfg.Type == claudeThinkingAdaptive {
			reqBody.MaxTokens = 16384
		}
	} else if trimmed := strings.TrimSpace(thinking); trimmed != "" && !strings.EqualFold(trimmed, "auto") {
		if !claudeSupportsAdaptiveThinking(c.model) {
			logWarnf("Ignoring thinking mode %q for Claude model %s: adaptive thinking requires Claude 4.6+", trimmed, redactAIModelForLog(c.model))
		}
	}

	rawJSON, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	url := c.baseURL + "/messages"

	headers := map[string]string{
		"X-Api-Key":         c.token,
		"Anthropic-Version": AnthropicAPIVersion,
		headerContentType:   contentTypeJSON,
	}

	resp, err := doPostWithRetry(ctx, c.httpClient, "claude", url, headers, rawJSON)
	if err != nil {
		return nil, fmt.Errorf("anthropic API request failed: %w", err)
	}
	defer resp.Body.Close()
	defer drainResponseBody(resp.Body)

	if resp.StatusCode != http.StatusOK {
		if errMsg := decodeAPIErrorMessage(resp.Body); errMsg != "" {
			return nil, fmt.Errorf("anthropic API returned status %s: %s", resp.Status, errMsg)
		}

		return nil, fmt.Errorf("anthropic API returned status %s", resp.Status)
	}

	var chatResp claudeResponse

	err = decodeJSONBody(resp.Body, maxAIResponseBytes, &chatResp)
	if err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	if chatResp.Error != nil {
		errMsg := sanitizeAIErrorText(chatResp.Error.Message)

		return nil, fmt.Errorf("anthropic error: %s", errMsg)
	}

	var sb strings.Builder

	for _, block := range chatResp.Content {
		if block.Type == "text" && block.Text != "" {
			sb.WriteString(block.Text)
		}
	}

	if content := strings.TrimSpace(sb.String()); content != "" {
		return &SummaryResult{
			Content: content,
			Model:   sanitizeAIErrorText(chatResp.Model),
			Usage:   parseClaudeUsage(chatResp.Usage),
		}, nil
	}

	if reason := sanitizeAIErrorText(chatResp.StopReason); reason != "" {
		return nil, fmt.Errorf("no summary generated (stop reason: %s)", reason)
	}

	return nil, errors.New("no summary generated")
}
