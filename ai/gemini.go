package ai

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"golang.org/x/oauth2/jwt"
)

const (
	geminiModelsCacheTTL     = 12 * time.Hour
	geminiRefreshCooldown    = 5 * time.Minute
	geminiMaxCacheEntries    = 16
	geminiMaxListPages       = 10
	geminiListTimeout        = 15 * time.Second
	geminiTokenTimeout       = 30 * time.Second
	maxServiceAccountBytes   = 1 << 20
	maxVertexSACacheEntries  = 16
	geminiModelPrefix        = "gemini-"
	geminiModelsSegment      = "models"
	geminiDefaultLocation    = "global"
	vertexCloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"
)

type geminiModelCacheEntry struct {
	models        []string
	fetchedAt     time.Time
	lastRefreshAt time.Time
}

type geminiModelCache struct {
	mu      sync.RWMutex
	entries map[string]*geminiModelCacheEntry
}

var geminiModelsCache geminiModelCache

func (c *geminiModelCache) get(key string) ([]string, bool, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	entry, ok := c.entries[key]
	if !ok {
		return nil, false, true
	}

	canRefresh := time.Since(entry.lastRefreshAt) >= geminiRefreshCooldown
	if len(entry.models) == 0 {
		return nil, false, canRefresh
	}

	if time.Since(entry.fetchedAt) >= geminiModelsCacheTTL {
		return entry.models, false, canRefresh
	}

	return entry.models, true, canRefresh
}

func (c *geminiModelCache) set(key string, models []string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.entries == nil {
		c.entries = make(map[string]*geminiModelCacheEntry, 4)
	} else if _, exists := c.entries[key]; !exists && len(c.entries) >= geminiMaxCacheEntries {
		clear(c.entries)
	}

	now := time.Now()
	c.entries[key] = &geminiModelCacheEntry{
		models:        models,
		fetchedAt:     now,
		lastRefreshAt: now,
	}
}

func (c *geminiModelCache) markRefreshAttempt(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.entries == nil {
		c.entries = make(map[string]*geminiModelCacheEntry, 4)
	} else if _, exists := c.entries[key]; !exists && len(c.entries) >= geminiMaxCacheEntries {
		clear(c.entries)
	}

	entry, ok := c.entries[key]
	if !ok {
		entry = &geminiModelCacheEntry{}
		c.entries[key] = entry
	}

	entry.lastRefreshAt = time.Now()
}

type cachedVertexSA struct {
	mu        sync.Mutex
	jwtCfg    *jwt.Config
	projectID string
	modTime   time.Time
	size      int64
	token     *oauth2.Token
}

type vertexServiceAccountCache struct {
	mu      sync.Mutex
	entries map[string]*cachedVertexSA
}

var vertexSACache vertexServiceAccountCache

type ctxBoundTransport struct {
	ctx  context.Context //nolint:containedctx // per-request RoundTripper injecting caller ctx into oauth2/jwt PostForm
	base http.RoundTripper
}

func (t *ctxBoundTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(t.ctx)
	if r.Header.Get(defaultUserAgentHdr) == "" {
		r.Header.Set(defaultUserAgentHdr, getUserAgent())
	}

	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}

	return base.RoundTrip(r)
}

func (sa *cachedVertexSA) invalidateToken(staleToken string) {
	sa.mu.Lock()
	if sa.token != nil && sa.token.AccessToken == staleToken {
		sa.token = nil
	}
	sa.mu.Unlock()
}

func vertexTokenClient(ctx context.Context, baseClient *http.Client) (context.Context, context.CancelFunc, *http.Client) {
	var (
		baseTransport http.RoundTripper
		timeout       = geminiTokenTimeout
	)

	if baseClient != nil {
		baseTransport = baseClient.Transport
		if baseClient.Timeout > 0 {
			timeout = min(baseClient.Timeout, geminiTokenTimeout)
		}
	}

	tokenCtx, cancel := context.WithTimeout(ctx, timeout)
	tokenClient := &http.Client{
		Timeout:       timeout,
		CheckRedirect: blockAIRedirects,
		Transport:     &ctxBoundTransport{ctx: tokenCtx, base: baseTransport},
	}

	return tokenCtx, cancel, tokenClient
}

func (sa *cachedVertexSA) getToken(ctx context.Context, baseClient *http.Client) (string, bool, error) {
	err := ctx.Err()
	if err != nil {
		return "", false, err
	}

	sa.mu.Lock()
	if sa.token != nil && sa.token.Valid() {
		tok := sa.token.AccessToken
		sa.mu.Unlock()

		return tok, true, nil
	}

	jwtCfg := sa.jwtCfg
	sa.mu.Unlock()

	tokenCtx, cancel, tokenClient := vertexTokenClient(ctx, baseClient)
	defer cancel()

	oauthCtx := context.WithValue(tokenCtx, oauth2.HTTPClient, tokenClient)

	tok, err := jwtCfg.TokenSource(oauthCtx).Token()
	if err != nil {
		ctxErr := ctx.Err()
		if ctxErr != nil {
			return "", false, ctxErr
		}

		tokenCtxErr := tokenCtx.Err()
		if tokenCtxErr != nil {
			return "", false, tokenCtxErr
		}

		return "", false, sanitizeTransportError(err)
	}

	if tok == nil || strings.TrimSpace(tok.AccessToken) == "" {
		return "", false, errors.New("oauth2 token source returned empty access token")
	}

	sa.mu.Lock()
	if sa.token == nil || !sa.token.Valid() || tok.Expiry.After(sa.token.Expiry) {
		sa.token = tok
	}
	sa.mu.Unlock()

	return tok.AccessToken, false, nil
}

func redactServiceAccountFileError(err error) error {
	pathErr, ok := errors.AsType[*os.PathError](err)
	if ok {
		return fmt.Errorf("failed to read service account file: %w", pathErr.Err)
	}

	return fmt.Errorf("failed to read service account file: %w", err)
}

func readServiceAccountFile(saFile string) ([]byte, os.FileInfo, error) {
	f, err := os.Open(saFile)
	if err != nil {
		return nil, nil, redactServiceAccountFileError(err)
	}
	defer f.Close()

	openFi, err := f.Stat()
	if err != nil {
		return nil, nil, redactServiceAccountFileError(err)
	}

	if openFi.IsDir() {
		return nil, nil, errors.New("failed to read service account file: path is a directory")
	}

	if openFi.Size() > maxServiceAccountBytes {
		return nil, nil, fmt.Errorf("service account file exceeds %d byte limit", maxServiceAccountBytes)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxServiceAccountBytes+1))
	if err != nil {
		return nil, nil, redactServiceAccountFileError(err)
	}

	if int64(len(data)) > maxServiceAccountBytes {
		return nil, nil, fmt.Errorf("service account file exceeds %d byte limit", maxServiceAccountBytes)
	}

	return data, openFi, nil
}

func loadCachedVertexSA(saFile string) (*cachedVertexSA, error) {
	fi, err := os.Stat(saFile)
	if err != nil {
		return nil, redactServiceAccountFileError(err)
	}

	if fi.IsDir() {
		return nil, errors.New("failed to read service account file: path is a directory")
	}

	if fi.Size() > maxServiceAccountBytes {
		return nil, fmt.Errorf("service account file exceeds %d byte limit", maxServiceAccountBytes)
	}

	vertexSACache.mu.Lock()
	if cached, ok := vertexSACache.entries[saFile]; ok && cached.size == fi.Size() && cached.modTime.Equal(fi.ModTime()) {
		vertexSACache.mu.Unlock()

		return cached, nil
	}
	vertexSACache.mu.Unlock()

	data, openFi, err := readServiceAccountFile(saFile)
	if err != nil {
		return nil, err
	}

	var saMeta struct {
		ProjectID string `json:"project_id"`
	}

	_ = json.Unmarshal(data, &saMeta)

	jwtCfg, err := google.JWTConfigFromJSON(data, vertexCloudPlatformScope)
	if err != nil {
		return nil, fmt.Errorf("failed to parse service account credentials: %w", err)
	}

	entry := &cachedVertexSA{
		jwtCfg:    jwtCfg,
		projectID: saMeta.ProjectID,
		modTime:   openFi.ModTime(),
		size:      openFi.Size(),
	}

	vertexSACache.mu.Lock()
	if vertexSACache.entries == nil {
		vertexSACache.entries = make(map[string]*cachedVertexSA, 4)
	} else if _, exists := vertexSACache.entries[saFile]; !exists && len(vertexSACache.entries) >= maxVertexSACacheEntries {
		clear(vertexSACache.entries)
	}

	vertexSACache.entries[saFile] = entry
	vertexSACache.mu.Unlock()

	return entry, nil
}

type geminiListModelsResponse struct {
	Models []struct {
		Name                       string   `json:"name"`
		SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
	} `json:"models"`
	PublisherModels []struct {
		Name string `json:"name"`
	} `json:"publisherModels"`
	NextPageToken string `json:"nextPageToken"`
}

type GeminiClient struct {
	mu          sync.RWMutex
	apiKey      string
	baseURL     string
	project     string
	location    string
	model       string
	tokenSource oauth2.TokenSource
	vertexSA    *cachedVertexSA
	httpClient  *http.Client
}

func (c *GeminiClient) getModel() string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.model
}

func (c *GeminiClient) setModel(model string) {
	c.mu.Lock()
	c.model = model
	c.mu.Unlock()
}

type generateRequest struct {
	Contents         []content         `json:"contents"`
	GenerationConfig *generationConfig `json:"generationConfig,omitempty"`
}

type generationConfig struct {
	ThinkingConfig *thinkingConfig `json:"thinkingConfig,omitempty"`
}

type thinkingConfig struct {
	ThinkingLevel string `json:"thinkingLevel,omitempty"`
}

func geminiModelMajorVersion(model string) int {
	ver, count := parseGeminiVersion(shortGeminiModelName(model))
	if count == 0 {
		return 0
	}

	return ver[0]
}

func resolveGeminiThinkingLevel(model, mode string) string {
	// Gemini 1.x/2.x models do not support thinkingLevel; omit thinkingConfig
	// rather than sending an unsupported field that triggers a 400 error.
	if major := geminiModelMajorVersion(model); major > 0 && major < 3 {
		return ""
	}

	switch strings.ToLower(strings.TrimSpace(mode)) {
	case thinkingLow:
		return "LOW"
	case thinkingMedium, thinkingMed:
		return "MEDIUM"
	case thinkingHigh:
		return "HIGH"
	default:
		return ""
	}
}

type content struct {
	Role  string `json:"role"`
	Parts []part `json:"parts"`
}

type part struct {
	Text string `json:"text"`
}

type geminiUsageMetadata struct {
	PromptTokenCount        int `json:"promptTokenCount"`
	CachedContentTokenCount int `json:"cachedContentTokenCount"`
	CandidatesTokenCount    int `json:"candidatesTokenCount"`
	TotalTokenCount         int `json:"totalTokenCount"`
	ThoughtsTokenCount      int `json:"thoughtsTokenCount"`
}

type generateResponse struct {
	PromptFeedback *struct {
		BlockReason string `json:"blockReason,omitempty"`
	} `json:"promptFeedback,omitempty"`
	Candidates []struct {
		FinishReason string `json:"finishReason,omitempty"`
		Content      struct {
			Parts []struct {
				Text    string `json:"text"`
				Thought bool   `json:"thought,omitempty"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
	ModelVersion  string               `json:"modelVersion,omitempty"`
	UsageMetadata *geminiUsageMetadata `json:"usageMetadata,omitempty"`
	Error         *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func parseGeminiUsage(m *geminiUsageMetadata) Usage {
	if m == nil {
		return Usage{}
	}

	promptTokens := max(m.PromptTokenCount, 0)
	cacheHit := max(m.CachedContentTokenCount, 0)
	cacheMiss := max(promptTokens-cacheHit, 0)
	completionTokens := max(m.CandidatesTokenCount, 0)
	totalTokens := max(m.TotalTokenCount, 0)
	reasoningTokens := max(m.ThoughtsTokenCount, 0)

	res := Usage{
		PromptTokens:     promptTokens,
		CacheHitTokens:   cacheHit,
		CacheMissTokens:  cacheMiss,
		CompletionTokens: completionTokens,
		TotalTokens:      totalTokens,
		ReasoningTokens:  reasoningTokens,
	}

	if res.TotalTokens == 0 && (res.PromptTokens > 0 || res.CompletionTokens > 0) {
		res.TotalTokens = res.PromptTokens + res.CompletionTokens + res.ReasoningTokens
	}

	return res
}

func isASCIIAlphaNum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func isSafeGeminiSegment(s string) bool {
	if s == "" || len(s) > 128 || s == "." || s == ".." {
		return false
	}

	for i := range len(s) {
		c := s[i]
		if !isASCIIAlphaNum(c) && c != '.' && c != '_' && c != '-' {
			return false
		}
	}

	return true
}

func validateGeminiProject(project string) error {
	if project == "" || len(project) > 128 || project == "." || project == ".." {
		return fmt.Errorf("invalid GCP project %q", project)
	}

	for i := range len(project) {
		c := project[i]
		if !isASCIIAlphaNum(c) && c != '.' && c != '_' && c != '-' && c != ':' {
			return fmt.Errorf("invalid GCP project %q", project)
		}
	}

	return nil
}

func validateGeminiLocation(location string) error {
	if location == "" || len(location) > 64 {
		return fmt.Errorf("invalid GCP location %q", location)
	}

	for i := range len(location) {
		c := location[i]
		lowerAlphaNum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')

		if !lowerAlphaNum && (c != '-' || i == 0 || i == len(location)-1) {
			return fmt.Errorf("invalid GCP location %q", location)
		}
	}

	return nil
}

func validateGeminiProjectModelParts(parts []string, model, expectedProject string) error {
	if parts[0] != "projects" || parts[2] != "locations" || parts[4] != "publishers" || parts[6] != geminiModelsSegment {
		return fmt.Errorf("invalid gemini model %q", model)
	}

	if validateGeminiProject(parts[1]) != nil || validateGeminiLocation(parts[3]) != nil || !isSafeGeminiSegment(parts[5]) || !isSafeGeminiSegment(parts[7]) {
		return fmt.Errorf("invalid gemini model %q", model)
	}

	if expectedProject != "" && parts[1] != expectedProject {
		return fmt.Errorf("gemini model project %q does not match configured project %q", parts[1], expectedProject)
	}

	return nil
}

func validateGeminiModel(model, expectedProject string) error {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" || trimmed != model {
		return fmt.Errorf("invalid gemini model %q", model)
	}

	parts := strings.Split(trimmed, "/")

	switch len(parts) {
	case 1:
		if !isSafeGeminiSegment(parts[0]) {
			return fmt.Errorf("invalid gemini model %q", model)
		}

		return nil
	case 2:
		if parts[0] != geminiModelsSegment || !isSafeGeminiSegment(parts[1]) {
			return fmt.Errorf("invalid gemini model %q", model)
		}

		return nil
	case 4:
		if parts[0] != "publishers" || !isSafeGeminiSegment(parts[1]) || parts[2] != geminiModelsSegment || !isSafeGeminiSegment(parts[3]) {
			return fmt.Errorf("invalid gemini model %q", model)
		}

		return nil
	case 8:
		return validateGeminiProjectModelParts(parts, model, expectedProject)
	default:
		return fmt.Errorf("invalid gemini model %q", model)
	}
}

// NewGeminiClient creates a new Gemini AI client authenticated via service account credentials.
func NewGeminiClient(_ context.Context, saFile, project, location, model string) (*GeminiClient, error) {
	saEntry, err := loadCachedVertexSA(saFile)
	if err != nil {
		return nil, err
	}

	if project == "" {
		project = saEntry.projectID
	}

	if project == "" {
		return nil, errors.New("gcp project is not specified and could not be found in service account file")
	}

	err = validateGeminiProject(project)
	if err != nil {
		return nil, err
	}

	if location == "" {
		location = geminiDefaultLocation
	}

	err = validateGeminiLocation(location)
	if err != nil {
		return nil, err
	}

	if model == "" {
		model = DefaultGeminiModel
	}

	err = validateGeminiModel(model, project)
	if err != nil {
		return nil, err
	}

	return &GeminiClient{
		project:    project,
		location:   location,
		model:      model,
		vertexSA:   saEntry,
		httpClient: newAIHTTPClient(defaultAITimeout),
	}, nil
}

// NewGeminiAPIKeyClient creates a new Gemini AI client targeting Google AI Studio authenticated via API key.
func NewGeminiAPIKeyClient(apiKey, baseURL, model string) (*GeminiClient, error) {
	if apiKey == "" {
		return nil, errors.New("gemini API key is required")
	}

	if baseURL == "" {
		baseURL = DefaultGeminiBaseURL
	}

	if model == "" {
		model = DefaultGeminiModel
	}

	err := validateGeminiModel(model, "")
	if err != nil {
		return nil, err
	}

	return &GeminiClient{
		apiKey:     apiKey,
		baseURL:    strings.TrimRight(baseURL, "/"),
		model:      model,
		httpClient: newAIHTTPClient(defaultAITimeout),
	}, nil
}

// Project returns the resolved GCP project ID.
func (c *GeminiClient) Project() string {
	return c.project
}

// Location returns the resolved GCP location/region.
func (c *GeminiClient) Location() string {
	return c.location
}

// BaseURL returns the configured base URL.
func (c *GeminiClient) BaseURL() string {
	if c.baseURL != "" {
		return c.baseURL
	}

	return DefaultGeminiBaseURL
}

func (c *GeminiClient) vertexEndpointHost() string {
	switch c.location {
	case "", geminiDefaultLocation, "us":
		return "aiplatform.googleapis.com"
	case "eu":
		return "eu-aiplatform.googleapis.com"
	default:
		return fmt.Sprintf("%s-aiplatform.googleapis.com", c.location)
	}
}

func (c *GeminiClient) modelCacheKey() string {
	if c.apiKey != "" {
		return "apikey:" + strings.TrimRight(c.BaseURL(), "/")
	}

	return "vertex:" + c.vertexEndpointHost()
}

func shortGeminiModelName(name string) string {
	if idx := strings.LastIndexByte(name, '/'); idx >= 0 {
		name = name[idx+1:]
	}

	return strings.ToLower(strings.TrimSpace(name))
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func extractGeminiPrefix(modelName string) string {
	lower := strings.ToLower(strings.TrimSpace(modelName))
	if !strings.HasPrefix(lower, geminiModelPrefix) {
		return ""
	}

	i := len(geminiModelPrefix)
	if i >= len(lower) || !isASCIIDigit(lower[i]) {
		return ""
	}

	for i < len(lower) {
		if isASCIIDigit(lower[i]) {
			i++

			continue
		}

		if lower[i] == '.' && i+1 < len(lower) && isASCIIDigit(lower[i+1]) {
			i++

			continue
		}

		break
	}

	if i < len(lower) && lower[i] == '-' {
		return lower[:i+1]
	}

	return ""
}

func parseGeminiVersion(modelName string) ([4]int, int) {
	var parts [4]int

	rest, ok := strings.CutPrefix(modelName, geminiModelPrefix)
	if !ok || len(rest) == 0 || !isASCIIDigit(rest[0]) {
		return parts, 0
	}

	i := 0
	count := 0

	for i < len(rest) && count < len(parts) {
		val := 0
		for i < len(rest) && isASCIIDigit(rest[i]) {
			val = val*10 + int(rest[i]-'0')
			i++
		}

		parts[count] = val
		count++

		if i+1 < len(rest) && rest[i] == '.' && isASCIIDigit(rest[i+1]) {
			i++

			continue
		}

		break
	}

	return parts, count
}

func compareGeminiVersions(a [4]int, aLen int, b [4]int, bLen int) int {
	n := min(aLen, bLen)
	for i := range n {
		if c := cmp.Compare(a[i], b[i]); c != 0 {
			return c
		}
	}

	return cmp.Compare(aLen, bLen)
}

func geminiModelBetter(a, b string) bool {
	aStable := !strings.Contains(a, "-preview") && !strings.Contains(a, "-exp")
	bStable := !strings.Contains(b, "-preview") && !strings.Contains(b, "-exp")

	if aStable != bStable {
		return aStable
	}

	aVer, aLen := parseGeminiVersion(a)
	bVer, bLen := parseGeminiVersion(b)

	if c := compareGeminiVersions(aVer, aLen, bVer, bLen); c != 0 {
		return c > 0
	}

	return len(a) < len(b)
}

func pickBetterGeminiModel(best, candidate string) string {
	if best == "" || geminiModelBetter(candidate, best) {
		return candidate
	}

	return best
}

func matchGeminiModel(query string, models []string) string {
	if len(models) == 0 {
		return ""
	}

	prefixed := geminiModelPrefix + query
	suffix := "-" + query
	token := "-" + query + "-"

	var (
		prefixedMatch string
		suffixBest    string
		tokenBest     string
	)

	for _, m := range models {
		if m == query {
			return m
		}

		if m == prefixed {
			prefixedMatch = m
		}

		if strings.HasSuffix(m, suffix) {
			suffixBest = pickBetterGeminiModel(suffixBest, m)
		}

		if strings.Contains(m, token) {
			tokenBest = pickBetterGeminiModel(tokenBest, m)
		}
	}

	switch {
	case prefixedMatch != "":
		return prefixedMatch
	case suffixBest != "":
		return suffixBest
	case tokenBest != "":
		return tokenBest
	default:
		return ""
	}
}

func fallbackGeminiModel(query, defaultModel string) string {
	if strings.HasPrefix(query, geminiModelPrefix) {
		return query
	}

	if len(query) > 0 && isASCIIDigit(query[0]) {
		return geminiModelPrefix + query
	}

	prefix := extractGeminiPrefix(defaultModel)
	if prefix == "" {
		prefix = extractGeminiPrefix(DefaultGeminiModel)
	}

	if prefix == "" {
		prefix = "gemini-4-"
	}

	return prefix + query
}

func appendGeminiModels(names []string, seen map[string]struct{}, listResp *geminiListModelsResponse) []string {
	for _, m := range listResp.Models {
		if len(m.SupportedGenerationMethods) > 0 && !slices.Contains(m.SupportedGenerationMethods, "generateContent") {
			continue
		}

		shortName := shortGeminiModelName(m.Name)
		if !strings.HasPrefix(shortName, geminiModelPrefix) {
			continue
		}

		if _, ok := seen[shortName]; ok {
			continue
		}

		seen[shortName] = struct{}{}
		names = append(names, shortName)
	}

	for _, m := range listResp.PublisherModels {
		shortName := shortGeminiModelName(m.Name)
		if !strings.HasPrefix(shortName, geminiModelPrefix) {
			continue
		}

		if _, ok := seen[shortName]; ok {
			continue
		}

		seen[shortName] = struct{}{}
		names = append(names, shortName)
	}

	return names
}

func (c *GeminiClient) getVertexAccessToken(ctx context.Context) (string, bool, error) {
	if c.vertexSA != nil {
		return c.vertexSA.getToken(ctx, c.httpClient)
	}

	if c.tokenSource != nil {
		err := ctx.Err()
		if err != nil {
			return "", false, err
		}

		tok, err := c.tokenSource.Token()
		if err != nil {
			return "", false, sanitizeTransportError(err)
		}

		if tok == nil || strings.TrimSpace(tok.AccessToken) == "" {
			return "", false, errors.New("oauth2 token source returned empty access token")
		}

		return tok.AccessToken, false, nil
	}

	return "", false, errors.New("gemini client has neither API key nor service account credentials configured")
}

func (c *GeminiClient) fetchModelPage(ctx context.Context, reqURL, authHeader, authValue string) (*geminiListModelsResponse, int, error) {
	httpClient := c.httpClient
	if httpClient == nil {
		httpClient = newAIHTTPClient(geminiListTimeout)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, 0, sanitizeTransportError(err)
	}

	req.Header.Set(authHeader, authValue)
	req.Header.Set(defaultUserAgentHdr, getUserAgent())

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, 0, sanitizeTransportError(err)
	}
	defer resp.Body.Close()
	defer drainResponseBody(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("models list API returned status %s", resp.Status)
	}

	var listResp geminiListModelsResponse

	err = decodeJSONBody(resp.Body, maxAIResponseBytes, &listResp)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("failed to decode models list response: %w", err)
	}

	return &listResp, resp.StatusCode, nil
}

func (c *GeminiClient) fetchModelPageWithRefresh(ctx context.Context, reqURL, authHeader, authValue, cachedVertexToken string) (*geminiListModelsResponse, string, string, error) {
	listResp, statusCode, err := c.fetchModelPage(ctx, reqURL, authHeader, authValue)
	if err != nil && statusCode == http.StatusUnauthorized && cachedVertexToken != "" && c.vertexSA != nil {
		c.vertexSA.invalidateToken(cachedVertexToken)
		cachedVertexToken = ""

		var refreshed string

		refreshed, _, err = c.getVertexAccessToken(ctx)
		if err != nil {
			return nil, authValue, cachedVertexToken, fmt.Errorf("failed to get oauth2 token: %w", err)
		}

		authValue = "Bearer " + refreshed
		listResp, _, err = c.fetchModelPage(ctx, reqURL, authHeader, authValue)
	}

	return listResp, authValue, cachedVertexToken, err
}

func (c *GeminiClient) listModels(ctx context.Context) ([]string, error) {
	var (
		baseEndpoint      string
		authHeader        = headerAuthorization
		authValue         string
		cachedVertexToken string
	)

	switch {
	case c.apiKey != "":
		baseEndpoint = strings.TrimRight(c.BaseURL(), "/") + "/models"
		authHeader = "x-goog-api-key"
		authValue = c.apiKey
	case c.vertexSA != nil || c.tokenSource != nil:
		accessToken, fromCache, err := c.getVertexAccessToken(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get oauth2 token: %w", err)
		}

		if fromCache {
			cachedVertexToken = accessToken
		}

		baseEndpoint = fmt.Sprintf("https://%s/v1beta1/publishers/google/models", c.vertexEndpointHost())
		authValue = "Bearer " + accessToken
	default:
		return nil, errors.New("gemini client has neither API key nor service account credentials configured")
	}

	var (
		names     []string
		seen      = make(map[string]struct{})
		pageToken string
	)

	for range geminiMaxListPages {
		reqURL := baseEndpoint + "?pageSize=100"
		if pageToken != "" {
			reqURL += "&pageToken=" + url.QueryEscape(pageToken)
		}

		var (
			listResp *geminiListModelsResponse
			err      error
		)

		listResp, authValue, cachedVertexToken, err = c.fetchModelPageWithRefresh(ctx, reqURL, authHeader, authValue, cachedVertexToken)
		if err != nil {
			return nil, err
		}

		names = appendGeminiModels(names, seen, listResp)

		if listResp.NextPageToken == "" || listResp.NextPageToken == pageToken {
			break
		}

		pageToken = listResp.NextPageToken
	}

	return names, nil
}

func (c *GeminiClient) getAvailableModels(ctx context.Context, forceRefresh bool) ([]string, bool) {
	cacheKey := c.modelCacheKey()

	cached, valid, canRefresh := geminiModelsCache.get(cacheKey)
	if !forceRefresh && valid {
		return cached, canRefresh
	}

	if !canRefresh {
		return cached, false
	}

	listCtx, cancel := context.WithTimeout(ctx, geminiListTimeout)
	defer cancel()

	models, err := c.listModels(listCtx)
	if err != nil {
		if ctx.Err() == nil {
			geminiModelsCache.markRefreshAttempt(cacheKey)
			logWarnf("Unable to list Gemini models: %v", redactAILogError(err))
		}

		return cached, false
	}

	if len(models) > 0 {
		geminiModelsCache.set(cacheKey, models)

		return models, false
	}

	geminiModelsCache.markRefreshAttempt(cacheKey)

	return cached, false
}

// ResolveModel resolves a Gemini model name or shorthand against available models
// (cached for 12h), falling back to prefix normalization derived from fallbackModel,
// and updates the client's active model to the resolved ID.
func (c *GeminiClient) ResolveModel(ctx context.Context, fallbackModel string) string {
	currentModel := c.getModel()

	trimmed := strings.TrimSpace(currentModel)
	if trimmed == "" {
		trimmed = strings.TrimSpace(fallbackModel)
	}

	if trimmed == "" {
		trimmed = DefaultGeminiModel
	}

	if strings.Contains(trimmed, "/") {
		if validateGeminiModel(trimmed, c.project) == nil {
			c.setModel(trimmed)

			return trimmed
		}

		return currentModel
	}

	query := strings.ToLower(trimmed)

	models, canRefresh := c.getAvailableModels(ctx, false)
	matched := matchGeminiModel(query, models)

	if matched == "" && canRefresh {
		models, _ = c.getAvailableModels(ctx, true)
		matched = matchGeminiModel(query, models)
	}

	if matched != "" {
		c.setModel(matched)

		return matched
	}

	resolved := fallbackGeminiModel(query, fallbackModel)
	c.setModel(resolved)

	return resolved
}

func (c *GeminiClient) buildGenerateEndpoint(ctx context.Context, model string) (string, string, string, string, error) {
	err := validateGeminiModel(model, c.project)
	if err != nil {
		return "", "", "", "", err
	}

	switch {
	case c.apiKey != "":
		baseURL := strings.TrimRight(c.BaseURL(), "/")
		modelID := strings.TrimPrefix(model, "publishers/google/models/")

		endpointURL := fmt.Sprintf("%s/models/%s:generateContent", baseURL, modelID)
		if strings.HasPrefix(modelID, "models/") {
			endpointURL = fmt.Sprintf("%s/%s:generateContent", baseURL, modelID)
		}

		return endpointURL, "x-goog-api-key", c.apiKey, "", nil
	case c.vertexSA != nil || c.tokenSource != nil:
		return c.buildVertexGenerateEndpoint(ctx, model)
	default:
		return "", "", "", "", errors.New("gemini client has neither API key nor service account credentials configured")
	}
}

func (c *GeminiClient) buildVertexGenerateEndpoint(ctx context.Context, model string) (string, string, string, string, error) {
	err := validateGeminiProject(c.project)
	if err != nil {
		return "", "", "", "", err
	}

	loc := c.location
	if loc == "" {
		loc = geminiDefaultLocation
	}

	err = validateGeminiLocation(loc)
	if err != nil {
		return "", "", "", "", err
	}

	accessToken, fromCache, err := c.getVertexAccessToken(ctx)
	if err != nil {
		return "", "", "", "", fmt.Errorf("failed to get oauth2 token: %w", err)
	}

	endpointHost := c.vertexEndpointHost()

	var endpointURL string

	switch {
	case strings.HasPrefix(model, "projects/"):
		endpointURL = fmt.Sprintf("https://%s/v1/%s:generateContent", endpointHost, model)
	case strings.HasPrefix(model, "publishers/"):
		endpointURL = fmt.Sprintf(
			"https://%s/v1/projects/%s/locations/%s/%s:generateContent",
			endpointHost, c.project, loc, model,
		)
	default:
		modelID := strings.TrimPrefix(model, "models/")
		endpointURL = fmt.Sprintf(
			"https://%s/v1/projects/%s/locations/%s/publishers/google/models/%s:generateContent",
			endpointHost, c.project, loc, modelID,
		)
	}

	cachedToken := ""
	if fromCache {
		cachedToken = accessToken
	}

	return endpointURL, headerAuthorization, "Bearer " + accessToken, cachedToken, nil
}

func (c *GeminiClient) postGenerateWithRefresh(ctx context.Context, model string, rawJSON []byte) (*http.Response, error) {
	endpointURL, authHeader, authValue, cachedVertexToken, err := c.buildGenerateEndpoint(ctx, model)
	if err != nil {
		return nil, err
	}

	headers := map[string]string{
		authHeader:        authValue,
		headerContentType: contentTypeJSON,
	}

	resp, err := doPostWithRetry(ctx, c.httpClient, "gemini", endpointURL, headers, rawJSON)
	if err != nil {
		return nil, fmt.Errorf("gemini API request failed: %w", err)
	}

	// If a cached Vertex AI token was rejected with 401, invalidate it and retry once.
	if resp.StatusCode == http.StatusUnauthorized && cachedVertexToken != "" && c.vertexSA != nil {
		drainResponseBody(resp.Body)
		_ = resp.Body.Close()

		c.vertexSA.invalidateToken(cachedVertexToken)

		endpointURL, authHeader, authValue, _, err = c.buildGenerateEndpoint(ctx, model)
		if err != nil {
			return nil, err
		}

		headers[authHeader] = authValue

		resp, err = doPostWithRetry(ctx, c.httpClient, "gemini", endpointURL, headers, rawJSON)
		if err != nil {
			return nil, fmt.Errorf("gemini API request failed: %w", err)
		}
	}

	return resp, nil
}

func redactGeminiModelForLog(model string) string {
	if !redactMessageLogs.Load() {
		return model
	}

	after, ok := strings.CutPrefix(model, "projects/")
	if !ok {
		return model
	}

	proj, rest, hasSlash := strings.Cut(after, "/")
	if !hasSlash || proj == "" {
		return model
	}

	return "projects/" + redactedAIBytesError(len(proj)).Error() + "/" + rest
}

//nolint:funlen,gocyclo
func (c *GeminiClient) Summarize(ctx context.Context, prompt string, thinking string) (*SummaryResult, error) {
	model := c.getModel()

	reqBody := generateRequest{
		Contents: []content{
			{
				Role:  roleUser,
				Parts: []part{{Text: prompt}},
			},
		},
	}

	if level := resolveGeminiThinkingLevel(model, thinking); level != "" {
		reqBody.GenerationConfig = &generationConfig{
			ThinkingConfig: &thinkingConfig{
				ThinkingLevel: level,
			},
		}
	} else if trimmed := strings.TrimSpace(thinking); trimmed != "" && !strings.EqualFold(trimmed, "auto") {
		if major := geminiModelMajorVersion(model); major > 0 && major < 3 {
			logWarnf("Ignoring thinking mode %q for Gemini model %s: thinkingLevel requires Gemini 3+", trimmed, redactGeminiModelForLog(model))
		}
	}

	rawJSON, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	resp, err := c.postGenerateWithRefresh(ctx, model, rawJSON)
	if err != nil {
		return nil, err
	}

	defer resp.Body.Close()
	defer drainResponseBody(resp.Body)

	if resp.StatusCode != http.StatusOK {
		if errMsg := decodeAPIErrorMessage(resp.Body); errMsg != "" {
			return nil, fmt.Errorf("gemini API returned status %s: %s", resp.Status, errMsg)
		}

		return nil, fmt.Errorf("gemini API returned status %s", resp.Status)
	}

	var genResp generateResponse

	err = decodeJSONBody(resp.Body, maxAIResponseBytes, &genResp)
	if err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	if genResp.Error != nil {
		return nil, fmt.Errorf("gemini error: %s", sanitizeAIErrorText(genResp.Error.Message))
	}

	if len(genResp.Candidates) > 0 {
		var sb strings.Builder

		for _, p := range genResp.Candidates[0].Content.Parts {
			if !p.Thought && p.Text != "" {
				sb.WriteString(p.Text)
			}
		}

		if resultText := strings.TrimSpace(sb.String()); resultText != "" {
			return &SummaryResult{
				Content: resultText,
				Model:   sanitizeAIErrorText(genResp.ModelVersion),
				Usage:   parseGeminiUsage(genResp.UsageMetadata),
			}, nil
		}
	}

	if genResp.PromptFeedback != nil {
		if reason := sanitizeAIErrorText(genResp.PromptFeedback.BlockReason); reason != "" {
			return nil, fmt.Errorf("no summary generated (blocked: %s)", reason)
		}
	}

	if len(genResp.Candidates) > 0 {
		if reason := sanitizeAIErrorText(genResp.Candidates[0].FinishReason); reason != "" && reason != "STOP" {
			return nil, fmt.Errorf("no summary generated (finish reason: %s)", reason)
		}
	}

	return nil, errors.New("no summary generated")
}
