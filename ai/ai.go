package ai

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"golang.org/x/oauth2"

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

	promptTokens := max(u.PromptTokens, 0)
	if promptTokens == 0 && (cacheHit > 0 || cacheMiss > 0) {
		promptTokens = cacheHit + cacheMiss
	}

	if cacheMiss == 0 && promptTokens > 0 {
		cacheMiss = max(promptTokens-cacheHit, 0)
	}

	completionTokens := max(u.CompletionTokens, 0)
	totalTokens := max(u.TotalTokens, 0)

	res := Usage{
		PromptTokens:     promptTokens,
		CacheHitTokens:   cacheHit,
		CacheMissTokens:  cacheMiss,
		CompletionTokens: completionTokens,
		TotalTokens:      totalTokens,
	}

	if u.CompletionTokensDetails != nil {
		res.ReasoningTokens = max(u.CompletionTokensDetails.ReasoningTokens, 0)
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

var (
	logger            atomic.Pointer[logrus.Entry]
	userAgent         atomic.Pointer[string]
	redactMessageLogs atomic.Bool
	redactModelFn     atomic.Pointer[func(string) string]
)

// SetLogger sets the logger for the ai package.
func SetLogger(l *logrus.Entry) {
	logger.Store(l)
}

// SetRedactMessageLogs enables or disables error payload redaction in ai logs.
func SetRedactMessageLogs(enabled bool) {
	redactMessageLogs.Store(enabled)
}

// SetRedactModelFunc configures an optional model-path redactor (e.g., to
// pseudonymize Vertex AI "projects/<project>/..." paths with session-correlated
// team tokens at RedactMessageLogs="all"). Pass nil to clear.
func SetRedactModelFunc(fn func(string) string) {
	if fn == nil {
		redactModelFn.Store(nil)

		return
	}

	redactModelFn.Store(&fn)
}

// RedactMessageLogsEnabled reports whether sensitive log redaction is active in ai logs.
func RedactMessageLogsEnabled() bool {
	return redactMessageLogs.Load()
}

func indexAIProjectsSegmentFrom(s string, start int) int {
	const seg = "projects/"

	for i := start; i+len(seg) <= len(s); i++ {
		if (i == 0 || s[i-1] == '/') && strings.EqualFold(s[i:i+len(seg)], seg) {
			return i
		}
	}

	return -1
}

func redactAIModelForLog(model string) string {
	if !redactMessageLogs.Load() || model == "" {
		return model
	}

	if fn := redactModelFn.Load(); fn != nil && *fn != nil {
		return (*fn)(model)
	}

	trimmed := strings.TrimSpace(model)
	if len(trimmed) < len("projects/a") {
		return model
	}

	const seg = "projects/"

	searchFrom := 0
	for {
		idx := indexAIProjectsSegmentFrom(trimmed, searchFrom)
		if idx < 0 {
			return model
		}

		afterStart := idx + len(seg)
		after := trimmed[afterStart:]
		proj, rest, hasSlash := strings.Cut(after, "/")

		if proj == "" {
			searchFrom = afterStart

			continue
		}

		prefix := trimmed[:afterStart]
		if !hasSlash {
			return prefix + redactedAIBytesError(len(proj)).Error()
		}

		return prefix + redactedAIBytesError(len(proj)).Error() + "/" + rest
	}
}

type redactedAIBytesError int

func (e redactedAIBytesError) Error() string {
	n := max(int(e), 0)

	var buf [32]byte

	b := append(buf[:0], "[redacted, "...)
	b = strconv.AppendInt(b, int64(n), 10)
	b = append(b, "B]"...)

	return string(b)
}

func redactAILogError(err error) error {
	if err == nil || !redactMessageLogs.Load() {
		return err
	}

	return redactedAIBytesError(len(err.Error()))
}

// SetUserAgent sets the User-Agent header sent on outbound AI HTTP requests.
func SetUserAgent(ua string) {
	ua = strings.TrimSpace(ua)
	if ua == "" {
		userAgent.Store(nil)

		return
	}

	userAgent.Store(&ua)
}

func getUserAgent() string {
	if p := userAgent.Load(); p != nil && *p != "" {
		return *p
	}

	return "matterircd"
}

func logWarnf(format string, args ...any) {
	if l := logger.Load(); l != nil {
		l.Warnf(format, args...)
	}
}

const (
	defaultAITimeout     = 180 * time.Second
	defaultMaxRetries    = 3
	maxRetryAfterWait    = 30 * time.Second
	maxAIResponseBytes   = 10 << 20
	maxAIErrorBytes      = 64 << 10
	maxDrainBytes        = 4096
	maxSanitizedErrorLen = 512
	defaultUserAgentHdr  = "User-Agent"
)

func blockAIRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func newAIHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultAITimeout
	}

	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: blockAIRedirects,
	}
}

func drainResponseBody(rc io.Reader) {
	if rc == nil {
		return
	}

	_, _ = io.Copy(io.Discard, io.LimitReader(rc, maxDrainBytes))
}

func closeResponseBody(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}

	drainResponseBody(resp.Body)
	_ = resp.Body.Close()
}

func decodeJSONBody(r io.Reader, limit int64, dst any) error {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return err
	}

	if int64(len(data)) > limit {
		return fmt.Errorf("response body exceeds %d byte limit", limit)
	}

	return json.Unmarshal(data, dst)
}

func decodeAPIErrorMessage(r io.Reader) string {
	var errResp struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error,omitempty"`
		Message string `json:"message,omitempty"`
	}

	err := decodeJSONBody(r, maxAIErrorBytes, &errResp)
	if err != nil {
		return ""
	}

	if errResp.Error != nil && errResp.Error.Message != "" {
		return sanitizeAIErrorText(errResp.Error.Message)
	}

	if errResp.Message != "" {
		return sanitizeAIErrorText(errResp.Message)
	}

	return ""
}

func sanitizeAIErrorText(s string) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	if len(collapsed) <= maxSanitizedErrorLen {
		return collapsed
	}

	cut := maxSanitizedErrorLen - 3
	for cut > 0 && !utf8.RuneStart(collapsed[cut]) {
		cut--
	}

	return collapsed[:cut] + "..."
}

// SanitizeURL removes userinfo, query parameters, and fragments from rawURL so
// credentials and API keys are never leaked into logs or IRC error messages.
func SanitizeURL(rawURL string) string {
	if rawURL == "" {
		return ""
	}

	u, err := neturl.Parse(rawURL)
	if err != nil {
		return "<invalid-url>"
	}

	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""

	return u.String()
}

func sanitizeTransportError(err error) error {
	if err == nil {
		return nil
	}

	re, ok := errors.AsType[*oauth2.RetrieveError](err)
	if ok {
		status := ""
		if re.Response != nil {
			status = re.Response.Status
		}

		snippet := sanitizeAIErrorText(string(re.Body))
		if status != "" && snippet != "" {
			return fmt.Errorf("oauth2 token request returned status %s: %s", status, snippet)
		}

		if status != "" {
			return fmt.Errorf("oauth2 token request returned status %s", status)
		}

		if snippet != "" {
			return fmt.Errorf("oauth2 token request failed: %s", snippet)
		}

		return errors.New("oauth2 token request failed")
	}

	ue, ok := errors.AsType[*neturl.Error](err)
	if ok {
		return &neturl.Error{
			Op:  ue.Op,
			URL: SanitizeURL(ue.URL),
			Err: sanitizeTransportError(ue.Err),
		}
	}

	return err
}

func isPermanentTransportError(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, http.ErrUseLastResponse) {
		return true
	}

	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}

	_, isCertVerifyErr := errors.AsType[*tls.CertificateVerificationError](err)
	if isCertVerifyErr {
		return true
	}

	var (
		unknownAuth x509.UnknownAuthorityError
		certInvalid x509.CertificateInvalidError
		hostErr     x509.HostnameError
		tlsRecErr   tls.RecordHeaderError
		tlsAlertErr tls.AlertError
	)

	return errors.As(err, &unknownAuth) ||
		errors.As(err, &certInvalid) ||
		errors.As(err, &hostErr) ||
		errors.As(err, &tlsRecErr) ||
		errors.As(err, &tlsAlertErr)
}

func sleepWithContext(ctx context.Context, d time.Duration) (bool, error) {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timer.C:
		return true, nil
	}
}

func clampRetryWait(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}

	return min(d, maxRetryAfterWait)
}

func parseRetryAfterValue(header string, isEpochCapable bool) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}

	n, sErr := strconv.ParseInt(header, 10, 64)
	if sErr == nil {
		if n <= 0 {
			return 0
		}

		if isEpochCapable && n >= 1_000_000_000_000 {
			return clampRetryWait(time.Until(time.UnixMilli(n)))
		}

		if isEpochCapable && n >= 1_000_000_000 {
			return clampRetryWait(time.Until(time.Unix(n, 0)))
		}

		maxSecs := int64(maxRetryAfterWait / time.Second)
		if n >= maxSecs {
			return maxRetryAfterWait
		}

		return time.Duration(n) * time.Second
	}

	resetTime, tErr := http.ParseTime(header)
	if tErr == nil {
		return clampRetryWait(time.Until(resetTime))
	}

	return 0
}

func parseRetryAfter(resp *http.Response) time.Duration {
	if resp == nil {
		return 0
	}

	if header := resp.Header.Get("Retry-After"); header != "" {
		return parseRetryAfterValue(header, false)
	}

	if header := resp.Header.Get("X-RateLimit-Reset"); header != "" { //nolint:canonicalheader
		return parseRetryAfterValue(header, true)
	}

	return 0
}

func resolveOpenAIReasoningEffort(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case thinkingLow:
		return thinkingLow
	case thinkingMedium, thinkingMed:
		return thinkingMedium
	case thinkingHigh:
		return thinkingHigh
	default:
		return ""
	}
}

func computeRetryDelay(ctx context.Context, name string, err error, current, maxLimit int, resp *http.Response) (time.Duration, bool, error) {
	if ctx.Err() != nil {
		return 0, false, ctx.Err()
	}

	if current >= maxLimit {
		return 0, false, nil
	}

	sleepDuration := time.Duration(current+1) * time.Second

	if resp == nil {
		if isPermanentTransportError(err) {
			return 0, false, nil
		}

		logWarnf("Network error on %s (resp is nil, err: %v), backing off: %s (attempt %d/%d)",
			name, redactAILogError(sanitizeTransportError(err)), sleepDuration, current+1, maxLimit)

		return sleepDuration, true, nil
	}

	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		wait := parseRetryAfter(resp)
		if wait <= 0 {
			wait = sleepDuration
		}

		logWarnf("Rate limited (429) on %s, backing off: %s (attempt %d/%d)",
			name, wait, current+1, maxLimit)

		return wait, true, nil

	case resp.StatusCode >= http.StatusInternalServerError:
		logWarnf("Transient error %d on %s, backing off: %s (attempt %d/%d)",
			resp.StatusCode, name, sleepDuration, current+1, maxLimit)

		return sleepDuration, true, nil

	default:
		return 0, false, nil
	}
}

func buildAIRequest(ctx context.Context, method, rawURL string, headers map[string]string, body []byte) (*http.Request, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return nil, sanitizeTransportError(err)
	}

	for k, v := range headers {
		req.Header.Set(k, v)
	}

	if req.Header.Get(defaultUserAgentHdr) == "" {
		req.Header.Set(defaultUserAgentHdr, getUserAgent())
	}

	return req, nil
}

func doRequestWithRetry(ctx context.Context, client *http.Client, method, name, rawURL string, headers map[string]string, body []byte) (*http.Response, error) {
	if client == nil {
		client = newAIHTTPClient(defaultAITimeout)
	}

	retryCount := 0

	for {
		req, err := buildAIRequest(ctx, method, rawURL, headers, body)
		if err != nil {
			return nil, err
		}

		resp, err := client.Do(req)
		if err == nil && resp.StatusCode == http.StatusOK {
			return resp, nil
		}

		wait, shouldRetry, hErr := computeRetryDelay(ctx, name, err, retryCount, defaultMaxRetries, resp)
		if hErr != nil {
			closeResponseBody(resp)

			return nil, hErr
		}

		if shouldRetry {
			closeResponseBody(resp)

			_, sErr := sleepWithContext(ctx, wait)
			if sErr != nil {
				return nil, sErr
			}

			retryCount++

			continue
		}

		if err != nil {
			closeResponseBody(resp)

			return nil, sanitizeTransportError(err)
		}

		return resp, nil
	}
}

func doPostWithRetry(ctx context.Context, client *http.Client, name, url string, headers map[string]string, body []byte) (*http.Response, error) {
	return doRequestWithRetry(ctx, client, http.MethodPost, name, url, headers, body)
}
