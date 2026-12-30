package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

type OpenAIClient struct {
	token      string
	baseURL    string
	model      string
	httpClient *http.Client
}

type openAIRequest struct {
	Model           string        `json:"model"`
	Messages        []chatMessage `json:"messages"`
	ReasoningEffort string        `json:"reasoning_effort,omitempty"`
}

// NewOpenAIClient creates a client targeting standard OpenAI or compatible REST endpoints.
func NewOpenAIClient(token, baseURL, model string) (*OpenAIClient, error) {
	if baseURL == "" {
		return nil, errors.New("base url is required")
	}

	baseURL = strings.TrimRight(baseURL, "/")

	if model == "" {
		model = DefaultOpenAIModel
	}

	return &OpenAIClient{
		token:      token,
		baseURL:    baseURL,
		model:      model,
		httpClient: newAIHTTPClient(defaultAITimeout),
	}, nil
}

// BaseURL returns the configured base URL.
func (c *OpenAIClient) BaseURL() string {
	return c.baseURL
}

//nolint:funlen
func (c *OpenAIClient) Summarize(ctx context.Context, prompt string, thinking string) (*SummaryResult, error) {
	reqBody := openAIRequest{
		Model:           c.model,
		ReasoningEffort: resolveOpenAIReasoningEffort(thinking),
		Messages: []chatMessage{
			{
				Role:    roleUser,
				Content: prompt,
			},
		},
	}

	rawJSON, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	url := c.baseURL + "/chat/completions"

	headers := map[string]string{
		headerContentType: contentTypeJSON,
	}
	if c.token != "" {
		headers[headerAuthorization] = "Bearer " + c.token
	}

	resp, err := doPostWithRetry(ctx, c.httpClient, "openai", url, headers, rawJSON)
	if err != nil {
		return nil, fmt.Errorf("OpenAI API request failed: %w", err)
	}
	defer resp.Body.Close()
	defer drainResponseBody(resp.Body)

	if resp.StatusCode != http.StatusOK {
		if errMsg := decodeAPIErrorMessage(resp.Body); errMsg != "" {
			return nil, fmt.Errorf("OpenAI API returned status %s: %s", resp.Status, errMsg)
		}

		return nil, fmt.Errorf("OpenAI API returned status %s", resp.Status)
	}

	var chatResp chatResponse

	err = decodeJSONBody(resp.Body, maxAIResponseBytes, &chatResp)
	if err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	if chatResp.Error != nil {
		errMsg := sanitizeAIErrorText(chatResp.Error.Message)

		return nil, fmt.Errorf("OpenAI error: %s", errMsg)
	}

	if len(chatResp.Choices) > 0 {
		content := strings.TrimSpace(chatResp.Choices[0].Message.Content)
		if content != "" {
			return &SummaryResult{
				Content: content,
				Model:   sanitizeAIErrorText(chatResp.Model),
				Usage:   parseChatUsage(chatResp.Usage),
			}, nil
		}
	}

	return nil, errors.New("no summary generated")
}
