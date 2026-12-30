package ai

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultCopilotAuthURL     = "https://api.github.com/copilot_internal/v2/token"
	defaultCopilotChatURL     = "https://api.githubcopilot.com/chat/completions"
	copilotTokenRefreshMargin = 60 * time.Second
	copilotFallbackTokenTTL   = 5 * time.Minute
	maxCopilotTokenCacheSize  = 32
)

type cachedCopilotToken struct {
	sessionToken string
	expiresAt    time.Time
}

type copilotSessionCache struct {
	mu      sync.RWMutex
	entries map[[32]byte]cachedCopilotToken
}

var copilotTokens copilotSessionCache

func (c *copilotSessionCache) get(key [32]byte) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	entry, ok := c.entries[key]
	if !ok || entry.sessionToken == "" {
		return "", false
	}

	if !time.Now().Add(copilotTokenRefreshMargin).Before(entry.expiresAt) {
		return "", false
	}

	return entry.sessionToken, true
}

func (c *copilotSessionCache) set(key [32]byte, sessionToken string, expiresAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.entries == nil {
		c.entries = make(map[[32]byte]cachedCopilotToken, 4)
	} else if _, exists := c.entries[key]; !exists && len(c.entries) >= maxCopilotTokenCacheSize {
		clear(c.entries)
	}

	c.entries[key] = cachedCopilotToken{
		sessionToken: sessionToken,
		expiresAt:    expiresAt,
	}
}

func (c *copilotSessionCache) invalidateIf(key [32]byte, staleToken string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if entry, ok := c.entries[key]; ok && entry.sessionToken == staleToken {
		delete(c.entries, key)
	}
}

type CopilotClient struct {
	token      string
	model      string
	authURL    string
	chatURL    string
	httpClient *http.Client
}

type copilotTokenResponse struct {
	Token     string `json:"token"`
	ExpiresAt int64  `json:"expires_at"`
}

type copilotRequest struct {
	Model           string        `json:"model"`
	Messages        []chatMessage `json:"messages"`
	ReasoningEffort string        `json:"reasoning_effort,omitempty"`
}

// NewCopilotClient creates a client targeting the native GitHub Copilot API.
func NewCopilotClient(token, model string) (*CopilotClient, error) {
	if token == "" {
		return nil, fmt.Errorf("gitHub token is required for Copilot summarizer")
	}

	if model == "" {
		model = DefaultCopilotModel
	}

	return &CopilotClient{
		token:      token,
		model:      model,
		authURL:    defaultCopilotAuthURL,
		chatURL:    defaultCopilotChatURL,
		httpClient: newAIHTTPClient(defaultAITimeout),
	}, nil
}

func (c *CopilotClient) tokenCacheKey() [32]byte {
	authURL := c.authURL
	if authURL == "" {
		authURL = defaultCopilotAuthURL
	}

	return sha256.Sum256([]byte(authURL + "\x00" + c.token))
}

func (c *CopilotClient) postCopilotChat(ctx context.Context, sessionToken string, rawJSON []byte) (*http.Response, error) {
	chatURL := c.chatURL
	if chatURL == "" {
		chatURL = defaultCopilotChatURL
	}

	headers := map[string]string{
		headerAuthorization:      "Bearer " + sessionToken,
		headerContentType:        contentTypeJSON,
		"Editor-Version":         "vscode/1.98.0",
		"Editor-Plugin-Version":  "copilot-chat/0.24.0",
		"Copilot-Integration-Id": "vscode-chat",
	}

	return doPostWithRetry(ctx, c.httpClient, "copilot", chatURL, headers, rawJSON)
}

//nolint:funlen
func (c *CopilotClient) Summarize(ctx context.Context, prompt string, thinking string) (*SummaryResult, error) {
	sessionToken, fromCache, err := c.getGitHubSessionToken(ctx, false)
	if err != nil {
		return nil, err
	}

	reqBody := copilotRequest{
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

	resp, err := c.postCopilotChat(ctx, sessionToken, rawJSON)
	if err != nil {
		return nil, fmt.Errorf("copilot API request failed: %w", err)
	}

	// If a cached session token was rejected with 401, invalidate the rejected
	// token and retry once (reusing any newer token refreshed concurrently).
	if resp.StatusCode == http.StatusUnauthorized && fromCache {
		drainResponseBody(resp.Body)
		_ = resp.Body.Close()

		copilotTokens.invalidateIf(c.tokenCacheKey(), sessionToken)

		sessionToken, _, err = c.getGitHubSessionToken(ctx, false)
		if err != nil {
			return nil, err
		}

		resp, err = c.postCopilotChat(ctx, sessionToken, rawJSON)
		if err != nil {
			return nil, fmt.Errorf("copilot API request failed: %w", err)
		}
	}

	defer resp.Body.Close()
	defer drainResponseBody(resp.Body)

	if resp.StatusCode != http.StatusOK {
		if errMsg := decodeAPIErrorMessage(resp.Body); errMsg != "" {
			return nil, fmt.Errorf("copilot API returned status %s: %s", resp.Status, errMsg)
		}

		return nil, fmt.Errorf("copilot API returned status %s", resp.Status)
	}

	var chatResp chatResponse

	err = decodeJSONBody(resp.Body, maxAIResponseBytes, &chatResp)
	if err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	if chatResp.Error != nil {
		errMsg := sanitizeAIErrorText(chatResp.Error.Message)

		return nil, fmt.Errorf("copilot error: %s", errMsg)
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

func (c *CopilotClient) getGitHubSessionToken(ctx context.Context, forceRefresh bool) (string, bool, error) {
	cacheKey := c.tokenCacheKey()
	if !forceRefresh {
		if tok, ok := copilotTokens.get(cacheKey); ok {
			return tok, true, nil
		}
	}

	authURL := c.authURL
	if authURL == "" {
		authURL = defaultCopilotAuthURL
	}

	headers := map[string]string{
		headerAuthorization:     "Bearer " + c.token,
		"Accept":                contentTypeJSON,
		"Editor-Version":        "vscode/1.98.0",
		"Editor-Plugin-Version": "copilot-chat/0.24.0",
	}

	resp, err := doRequestWithRetry(ctx, c.httpClient, http.MethodGet, "copilot-auth", authURL, headers, nil)
	if err != nil {
		return "", false, fmt.Errorf("copilot auth request failed: %w", err)
	}
	defer resp.Body.Close()
	defer drainResponseBody(resp.Body)

	if resp.StatusCode != http.StatusOK {
		if errMsg := decodeAPIErrorMessage(resp.Body); errMsg != "" {
			return "", false, fmt.Errorf("copilot auth returned status %s: %s", resp.Status, errMsg)
		}

		return "", false, fmt.Errorf("copilot auth returned status %s", resp.Status)
	}

	var tokenResp copilotTokenResponse

	err = decodeJSONBody(resp.Body, maxAIErrorBytes, &tokenResp)
	if err != nil {
		return "", false, fmt.Errorf("failed to decode Copilot token: %w", err)
	}

	tok := strings.TrimSpace(tokenResp.Token)
	if tok == "" {
		return "", false, errors.New("copilot auth returned empty session token")
	}

	expiresAt := time.Now().Add(copilotFallbackTokenTTL)
	if tokenResp.ExpiresAt > 0 {
		expiresAt = time.Unix(tokenResp.ExpiresAt, 0)
	}

	copilotTokens.set(cacheKey, tok, expiresAt)

	return tok, false, nil
}
