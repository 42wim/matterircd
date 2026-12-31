package ai

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/oauth2"

	"github.com/sirupsen/logrus"
)

func TestAIHTTPClientBlocksRedirectsWithoutLeakingAPIKeys(t *testing.T) {
	var targetHits atomic.Int32

	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	var redirectHits atomic.Int32

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHits.Add(1)
		http.Redirect(w, r, targetSrv.URL+"/steal", http.StatusFound)
	}))
	defer redirectSrv.Close()

	clients := []struct {
		name   string
		client Summarizer
	}{
		{
			name: "claude",
			client: func() Summarizer {
				c, err := NewClaudeClient("secret-anthropic-key", redirectSrv.URL, "claude-sonnet-5")
				if err != nil {
					t.Fatal(err)
				}

				return c
			}(),
		},
		{
			name: "gemini",
			client: func() Summarizer {
				c, err := NewGeminiAPIKeyClient("secret-gemini-key", redirectSrv.URL, "gemini-4-hydrogen")
				if err != nil {
					t.Fatal(err)
				}

				return c
			}(),
		},
		{
			name: "openai",
			client: func() Summarizer {
				c, err := NewOpenAIClient("secret-openai-key", redirectSrv.URL, "gpt-6-luna")
				if err != nil {
					t.Fatal(err)
				}

				return c
			}(),
		},
		{
			name: "openrouter",
			client: func() Summarizer {
				c, err := NewOpenRouterClient("secret-openrouter-key", redirectSrv.URL, "google/gemini-4-hydrogen")
				if err != nil {
					t.Fatal(err)
				}

				return c
			}(),
		},
		{
			name: "copilot",
			client: func() Summarizer {
				c, err := NewCopilotClient("secret-gh-token", "gpt-6-luna")
				if err != nil {
					t.Fatal(err)
				}

				c.authURL = redirectSrv.URL
				c.chatURL = redirectSrv.URL

				return c
			}(),
		},
	}

	for _, tc := range clients {
		t.Run(tc.name, func(t *testing.T) {
			beforeRedirects := redirectHits.Load()

			_, err := tc.client.Summarize(context.Background(), "hello", "")
			if err == nil {
				t.Fatalf("%s: expected redirect error, got nil", tc.name)
			}

			if !strings.Contains(err.Error(), "302") {
				t.Fatalf("%s: expected 302 status error, got %v", tc.name, err)
			}

			if got := redirectHits.Load() - beforeRedirects; got != 1 {
				t.Fatalf("%s: expected 1 attempt without retrying 302, got %d", tc.name, got)
			}

			if targetHits.Load() != 0 {
				t.Fatalf("%s: redirect target was hit %d times (API key leak)", tc.name, targetHits.Load())
			}
		})
	}
}

func TestDoPostWithRetryStopsOnTimeoutTLSAndNonRetryableStatus(t *testing.T) {
	t.Run("client timeout does not retry", func(t *testing.T) {
		var hits atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)

			select {
			case <-time.After(150 * time.Millisecond):
				w.WriteHeader(http.StatusOK)
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		client := newAIHTTPClient(40 * time.Millisecond)

		resp, err := doPostWithRetry(context.Background(), client, "test", srv.URL, nil, []byte(`{}`))
		if resp != nil {
			_ = resp.Body.Close()
		}

		if err == nil {
			t.Fatal("expected timeout error")
		}

		if hits.Load() != 1 {
			t.Fatalf("expected timeout not to retry, got %d attempts", hits.Load())
		}
	})

	t.Run("201 and 400 do not retry", func(t *testing.T) {
		for _, status := range []int{http.StatusCreated, http.StatusBadRequest} {
			var hits atomic.Int32

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.WriteHeader(status)
			}))

			resp, err := doPostWithRetry(context.Background(), srv.Client(), "test", srv.URL, nil, []byte(`{}`))
			srv.Close()

			if err != nil {
				t.Fatalf("status %d: unexpected error: %v", status, err)
			}

			drainResponseBody(resp.Body)
			_ = resp.Body.Close()

			if resp.StatusCode != status {
				t.Fatalf("status = %d, want %d", resp.StatusCode, status)
			}

			if hits.Load() != 1 {
				t.Fatalf("status %d: expected 1 attempt without retry, got %d", status, hits.Load())
			}
		}
	})

	t.Run("TLS x509 error does not retry", func(t *testing.T) {
		var hits atomic.Int32

		fixtureURL := "https://user:secret@example.com/v1?key=123" //nolint:gosec // test fixture

		client := &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				hits.Add(1)

				return nil, &neturl.Error{
					Op:  "Post",
					URL: fixtureURL,
					Err: x509.UnknownAuthorityError{},
				}
			}),
		}

		resp, err := doPostWithRetry(context.Background(), client, "test", fixtureURL, nil, []byte(`{}`))
		if resp != nil {
			_ = resp.Body.Close()
		}

		if err == nil {
			t.Fatal("expected TLS error")
		}

		if hits.Load() != 1 {
			t.Fatalf("expected TLS error not to retry, got %d attempts", hits.Load())
		}

		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "key=123") {
			t.Fatalf("expected sanitized URL in transport error, got %q", err.Error())
		}
	})
}

type trackingBody struct {
	data     *bytes.Reader
	bytesRd  int
	closed   bool
	closedAt time.Time
	mu       sync.Mutex
}

func (b *trackingBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	n, err := b.data.Read(p)
	b.bytesRd += n

	return n, err
}

func (b *trackingBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if !b.closed {
		b.closed = true
		b.closedAt = time.Now()
	}

	return nil
}

func TestDoPostWithRetryDrainsAndClosesBodyBeforeSleeping(t *testing.T) {
	body1 := &trackingBody{data: bytes.NewReader([]byte("service unavailable"))}

	var (
		attempt         int
		attempt2Started time.Time
	)

	client := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			attempt++
			if attempt == 1 {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Status:     "503 Service Unavailable",
					Header:     make(http.Header),
					Body:       body1,
				}, nil
			}

			attempt2Started = time.Now()

			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
			}, nil
		}),
	}

	resp, err := doPostWithRetry(context.Background(), client, "test", "https://example.com/v1", nil, []byte(`{}`))
	if err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	defer resp.Body.Close()
	defer drainResponseBody(resp.Body)

	body1.mu.Lock()
	closed := body1.closed
	closedAt := body1.closedAt
	bytesRd := body1.bytesRd
	body1.mu.Unlock()

	if !closed || bytesRd == 0 {
		t.Fatalf("expected attempt 1 body to be drained and closed, closed=%v bytesRd=%d", closed, bytesRd)
	}

	if gap := attempt2Started.Sub(closedAt); gap < 700*time.Millisecond {
		t.Fatalf("expected attempt 1 body to close before 1s backoff sleep, got gap %s", gap)
	}
}

func TestParseRetryAfterHandlesEpochMillisecondsOverflowAndClamping(t *testing.T) {
	parseHeader := func(key, val string) time.Duration {
		h := make(http.Header)
		h.Set(key, val)

		return parseRetryAfter(&http.Response{Header: h})
	}

	if got := parseHeader("Retry-After", "5"); got != 5*time.Second {
		t.Fatalf("Retry-After=5: got %s, want 5s", got)
	}

	if got := parseHeader("Retry-After", "60"); got != maxRetryAfterWait {
		t.Fatalf("Retry-After=60: got %s, want %s", got, maxRetryAfterWait)
	}

	if got := parseHeader("Retry-After", strconv.FormatInt(math.MaxInt64, 10)); got != maxRetryAfterWait {
		t.Fatalf("Retry-After=MaxInt64: got %s, want %s", got, maxRetryAfterWait)
	}

	if got := parseHeader("Retry-After", "99999999999999999999999999"); got != 0 {
		t.Fatalf("Retry-After overflow: got %s, want 0", got)
	}

	if got := parseHeader("Retry-After", "-5"); got != 0 {
		t.Fatalf("Retry-After=-5: got %s, want 0", got)
	}

	httpDate := time.Now().Add(10 * time.Second).UTC().Format(http.TimeFormat)
	if got := parseHeader("Retry-After", httpDate); got < 5*time.Second || got > 12*time.Second {
		t.Fatalf("Retry-After HTTP-date +10s: got %s", got)
	}

	farHTTPDate := time.Now().Add(5 * time.Minute).UTC().Format(http.TimeFormat)
	if got := parseHeader("Retry-After", farHTTPDate); got != maxRetryAfterWait {
		t.Fatalf("Retry-After HTTP-date +5m: got %s, want %s", got, maxRetryAfterWait)
	}

	epochSec := strconv.FormatInt(time.Now().Add(10*time.Second).Unix(), 10)
	if got := parseHeader("X-RateLimit-Reset", epochSec); got < 5*time.Second || got > 12*time.Second {
		t.Fatalf("X-RateLimit-Reset epoch sec +10s: got %s", got)
	}

	epochMs := strconv.FormatInt(time.Now().Add(10*time.Second).UnixMilli(), 10)
	if got := parseHeader("X-RateLimit-Reset", epochMs); got < 5*time.Second || got > 12*time.Second {
		t.Fatalf("X-RateLimit-Reset epoch ms +10s: got %s", got)
	}

	farEpochMs := strconv.FormatInt(time.Now().Add(5*time.Minute).UnixMilli(), 10)
	if got := parseHeader("X-RateLimit-Reset", farEpochMs); got != maxRetryAfterWait {
		t.Fatalf("X-RateLimit-Reset epoch ms +5m: got %s, want %s", got, maxRetryAfterWait)
	}

	pastEpochMs := strconv.FormatInt(time.Now().Add(-10*time.Second).UnixMilli(), 10)
	if got := parseHeader("X-RateLimit-Reset", pastEpochMs); got != 0 {
		t.Fatalf("X-RateLimit-Reset past ms: got %s, want 0", got)
	}
}

func writeTestServiceAccountFileWithProject(t *testing.T, dir, name, projectID, tokenURI string) string {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})

	payload, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"project_id":   projectID,
		"client_email": "bot@" + projectID + ".iam.gserviceaccount.com",
		"private_key":  string(pemBytes),
		"token_uri":    tokenURI,
	})
	if err != nil {
		t.Fatal(err)
	}

	p := filepath.Join(dir, name)

	err = os.WriteFile(p, payload, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return p
}

func writeTestServiceAccountFile(t *testing.T, dir, name, tokenURI string) string {
	t.Helper()

	return writeTestServiceAccountFileWithProject(t, dir, name, "test-proj", tokenURI)
}

func TestVertexSACacheTokenReuse(t *testing.T) {
	SetUserAgent("matterircd/test-ua")
	t.Cleanup(func() { SetUserAgent("") })

	var (
		tokenHits atomic.Int32
		tokenUA   atomic.Value
	)

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenHits.Add(1)
		tokenUA.Store(r.Header.Get("User-Agent"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"vertex-cached-token","token_type":"Bearer","expires_in":3600}`))
	}))
	defer tokenSrv.Close()

	dir := t.TempDir()
	saPath := writeTestServiceAccountFile(t, dir, "sa.json", tokenSrv.URL)

	c1, err := NewGeminiClient(context.Background(), saPath, "", "us-central1", "gemini-4-hydrogen")
	if err != nil {
		t.Fatalf("NewGeminiClient #1 failed: %v", err)
	}

	c2, err := NewGeminiClient(context.Background(), saPath, "", "us-central1", "gemini-4-hydrogen")
	if err != nil {
		t.Fatalf("NewGeminiClient #2 failed: %v", err)
	}

	tok1, fromCache1, err := c1.getVertexAccessToken(context.Background())
	if err != nil {
		t.Fatalf("getVertexAccessToken #1 failed: %v", err)
	}

	tok2, fromCache2, err := c2.getVertexAccessToken(context.Background())
	if err != nil {
		t.Fatalf("getVertexAccessToken #2 failed: %v", err)
	}

	if tok1 != "vertex-cached-token" || tok2 != "vertex-cached-token" || fromCache1 || !fromCache2 {
		t.Fatalf("tokens = (%q/%v, %q/%v), want (vertex-cached-token/false, vertex-cached-token/true)", tok1, fromCache1, tok2, fromCache2)
	}

	if tokenHits.Load() != 1 {
		t.Fatalf("expected OAuth2 token endpoint to be called once across clients, got %d", tokenHits.Load())
	}

	if gotUA, _ := tokenUA.Load().(string); gotUA != "matterircd/test-ua" {
		t.Fatalf("OAuth2 token request User-Agent = %q, want matterircd/test-ua", gotUA)
	}
}

func TestVertexSACtxCancel(t *testing.T) {
	// Context cancellation aborts hanging OAuth2 token fetch immediately.
	unblock := make(chan struct{})

	hangSrv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer hangSrv.Close()
	defer close(unblock)

	hangSAPath := writeTestServiceAccountFile(t, t.TempDir(), "hang-sa.json", hangSrv.URL)

	cHang, err := NewGeminiClient(context.Background(), hangSAPath, "", "us-central1", "gemini-4-hydrogen")
	if err != nil {
		t.Fatalf("NewGeminiClient hang failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	start := time.Now()

	_, _, err = cHang.getVertexAccessToken(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("OAuth2 token fetch ignored ctx deadline, took %s", elapsed)
	}
}

func TestVertexSATokenClientTimeoutEnforced(t *testing.T) {
	// Even with an unbounded caller context (context.Background()), the token
	// HTTP client's Timeout must still abort a hanging OAuth2 token endpoint.
	unblock := make(chan struct{})

	hangSrv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer hangSrv.Close()
	defer close(unblock)

	hangSAPath := writeTestServiceAccountFile(t, t.TempDir(), "hang-timeout-sa.json", hangSrv.URL)

	cHang, err := NewGeminiClient(context.Background(), hangSAPath, "", "us-central1", "gemini-4-hydrogen")
	if err != nil {
		t.Fatalf("NewGeminiClient failed: %v", err)
	}

	cHang.httpClient = &http.Client{Timeout: 80 * time.Millisecond}

	start := time.Now()

	_, _, err = cHang.getVertexAccessToken(context.Background())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("OAuth2 token fetch ignored httpClient.Timeout, took %s", elapsed)
	}
}

func TestVertexSASizeCapPathRedactionAndRetrieveError(t *testing.T) {
	dir := t.TempDir()

	// Oversized SA file is rejected before loading into memory.
	bigPath := filepath.Join(dir, "big.json")

	err := os.WriteFile(bigPath, make([]byte, maxServiceAccountBytes+1), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = NewGeminiClient(context.Background(), bigPath, "p", "global", "gemini-4-hydrogen")
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected oversized SA error, got %v", err)
	}

	// Missing SA file error redacts the full filesystem path.
	missingPath := filepath.Join(dir, "secret-tenant-dir", "private-creds.json")

	_, err = NewGeminiClient(context.Background(), missingPath, "p", "global", "gemini-4-hydrogen")
	if err == nil {
		t.Fatal("expected error for missing SA file")
	}

	if strings.Contains(err.Error(), "secret-tenant-dir") || strings.Contains(err.Error(), "private-creds.json") {
		t.Fatalf("expected redacted path in SA error, got %q", err.Error())
	}

	// Oversized *oauth2.RetrieveError is bounded and stripped of newlines.
	bigRetrieveErr := &oauth2.RetrieveError{
		Response: &http.Response{Status: "400 Bad Request"},
		Body:     bytes.Repeat([]byte("line1\r\nline2 "), 50000),
	}

	sanitized := sanitizeTransportError(bigRetrieveErr)
	if len(sanitized.Error()) > maxSanitizedErrorLen+100 || strings.ContainsAny(sanitized.Error(), "\r\n") {
		t.Fatalf("expected bounded single-line OAuth2 error, got len=%d %q", len(sanitized.Error()), sanitized.Error())
	}
}

func TestGeminiThoughtStripAndBlockFinishReasons(t *testing.T) {
	t.Run("thought-only parts never leak into summary", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"finishReason":"MAX_TOKENS","content":{"parts":[{"text":"SECRET INTERNAL COT","thought":true}]}}]}`))
		}))
		defer srv.Close()

		c, err := NewGeminiAPIKeyClient("key", srv.URL, "gemini-4-hydrogen")
		if err != nil {
			t.Fatal(err)
		}

		res, err := c.Summarize(context.Background(), "prompt", "high")
		if err == nil {
			t.Fatalf("expected error on thought-only output, got summary %q", res.Content)
		}

		if strings.Contains(err.Error(), "SECRET INTERNAL COT") || !strings.Contains(err.Error(), "MAX_TOKENS") {
			t.Fatalf("expected MAX_TOKENS error without thought leak, got %v", err)
		}
	})

	t.Run("blocked prompt surfaces blockReason", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"promptFeedback":{"blockReason":"SAFETY"}}`))
		}))
		defer srv.Close()

		c, err := NewGeminiAPIKeyClient("key", srv.URL, "gemini-4-hydrogen")
		if err != nil {
			t.Fatal(err)
		}

		_, err = c.Summarize(context.Background(), "prompt", "")
		if err == nil || !strings.Contains(err.Error(), "SAFETY") {
			t.Fatalf("expected SAFETY block reason error, got %v", err)
		}
	})
}

func TestGeminiModelVersionAndNegativeUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"modelVersion": "gemini-4-hydrogen-001",
			"candidates": [{"finishReason":"STOP","content":{"parts":[{"text":"internal thought","thought":true},{"text":"  Final summary  "}]}}],
			"usageMetadata": {"promptTokenCount": -5, "cachedContentTokenCount": -1, "candidatesTokenCount": 42, "totalTokenCount": -99, "thoughtsTokenCount": -3}
		}`))
	}))
	defer srv.Close()

	c, err := NewGeminiAPIKeyClient("key", srv.URL, "gemini-4-hydrogen")
	if err != nil {
		t.Fatal(err)
	}

	res, err := c.Summarize(context.Background(), "prompt", "low")
	if err != nil {
		t.Fatalf("Summarize failed: %v", err)
	}

	if res.Content != "Final summary" {
		t.Fatalf("Content = %q, want %q", res.Content, "Final summary")
	}

	if res.Model != "gemini-4-hydrogen-001" {
		t.Fatalf("Model = %q, want gemini-4-hydrogen-001", res.Model)
	}

	if res.Usage.PromptTokens != 0 || res.Usage.CacheHitTokens != 0 || res.Usage.ReasoningTokens != 0 || res.Usage.CompletionTokens != 42 || res.Usage.TotalTokens != 42 {
		t.Fatalf("unexpected clamped usage: %+v", res.Usage)
	}
}

func TestGeminiResolveModelCooldownNegativeCacheAndConcurrency(t *testing.T) {
	t.Run("unlisted model respects refresh cooldown", func(t *testing.T) {
		var listHits atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			listHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-4-hydrogen","supportedGenerationMethods":["generateContent"]}]}`))
		}))
		defer srv.Close()

		c1, err := NewGeminiAPIKeyClient("key", srv.URL, "unlisted")
		if err != nil {
			t.Fatal(err)
		}

		got1 := c1.ResolveModel(context.Background(), "gemini-3-pro")
		if got1 != "gemini-3-unlisted" {
			t.Fatalf("ResolveModel #1 = %q, want gemini-3-unlisted", got1)
		}

		c2, err := NewGeminiAPIKeyClient("key", srv.URL, "unlisted")
		if err != nil {
			t.Fatal(err)
		}

		got2 := c2.ResolveModel(context.Background(), "gemini-3-pro")
		if got2 != "gemini-3-unlisted" {
			t.Fatalf("ResolveModel #2 = %q, want gemini-3-unlisted", got2)
		}

		if listHits.Load() != 1 {
			t.Fatalf("expected /models to be called once within cooldown, got %d", listHits.Load())
		}
	})

	t.Run("failed models list uses negative-cache cooldown", func(t *testing.T) {
		var listHits atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			listHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		c, err := NewGeminiAPIKeyClient("key", srv.URL, "hydrogen")
		if err != nil {
			t.Fatal(err)
		}

		_ = c.ResolveModel(context.Background(), "gemini-4-hydrogen")
		_ = c.ResolveModel(context.Background(), "gemini-4-hydrogen")

		if listHits.Load() != 1 {
			t.Fatalf("expected negative cache cooldown to prevent repeat /models calls, got %d", listHits.Load())
		}
	})

	t.Run("concurrent ResolveModel SetLogger and SetUserAgent are race-free", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-4-hydrogen","supportedGenerationMethods":["generateContent"]}]}`))
		}))
		defer srv.Close()

		c, err := NewGeminiAPIKeyClient("key", srv.URL, "hydrogen")
		if err != nil {
			t.Fatal(err)
		}

		entry := logrus.NewEntry(logrus.New())
		entry.Logger.SetOutput(io.Discard)

		t.Cleanup(func() {
			SetLogger(nil)
			SetUserAgent("")
		})

		var wg sync.WaitGroup
		for i := range 8 {
			wg.Add(1)

			go func(idx int) {
				defer wg.Done()

				SetLogger(entry)
				SetUserAgent(fmt.Sprintf("matterircd/worker-%d", idx))

				resolved := c.ResolveModel(context.Background(), "gemini-4-hydrogen")
				if resolved != "gemini-4-hydrogen" {
					t.Errorf("worker %d: got %q, want gemini-4-hydrogen", idx, resolved)
				}
			}(i)
		}

		wg.Wait()
	})
}

func TestCopilotSessionCacheAndReasoning(t *testing.T) {
	var (
		authHits  atomic.Int32
		chatHits  atomic.Int32
		gotEffort []string
		mu        sync.Mutex
	)

	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		authHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"token":"sess-tok-1","expires_at":%d}`, time.Now().Add(10*time.Minute).Unix())
	}))
	defer authSrv.Close()

	chatSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chatHits.Add(1)

		var payload map[string]any

		err := json.NewDecoder(r.Body).Decode(&payload)
		if err != nil {
			t.Errorf("decode chat body: %v", err)
		}

		effort, _ := payload["reasoning_effort"].(string)

		mu.Lock()

		gotEffort = append(gotEffort, effort)

		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"gpt-6-luna-2026","choices":[{"message":{"content":"  Copilot summary  "}}]}`))
	}))
	defer chatSrv.Close()

	c1, err := NewCopilotClient("gh-cache-test-tok", "gpt-6-luna")
	if err != nil {
		t.Fatal(err)
	}

	c1.authURL = authSrv.URL
	c1.chatURL = chatSrv.URL

	res1, err := c1.Summarize(context.Background(), "prompt1", "high")
	if err != nil {
		t.Fatalf("Summarize #1 failed: %v", err)
	}

	if res1.Content != "Copilot summary" || res1.Model != "gpt-6-luna-2026" {
		t.Fatalf("unexpected res1: %+v", res1)
	}

	c2, err := NewCopilotClient("gh-cache-test-tok", "gpt-6-luna")
	if err != nil {
		t.Fatal(err)
	}

	c2.authURL = authSrv.URL
	c2.chatURL = chatSrv.URL

	_, err = c2.Summarize(context.Background(), "prompt2", "auto")
	if err != nil {
		t.Fatalf("Summarize #2 failed: %v", err)
	}

	if authHits.Load() != 1 || chatHits.Load() != 2 {
		t.Fatalf("authHits=%d chatHits=%d, want 1 and 2", authHits.Load(), chatHits.Load())
	}

	if len(gotEffort) != 2 || gotEffort[0] != "high" || gotEffort[1] != "" {
		t.Fatalf("reasoning_effort = %v, want [high \"\"]", gotEffort)
	}
}

func TestCopilot401RefreshEmptyTokenAndError(t *testing.T) {
	t.Run("401 on cached token refreshes once and succeeds", func(t *testing.T) {
		var authHits atomic.Int32

		authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := authHits.Add(1)

			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"token":"sess-v%d","expires_at":%d}`, n, time.Now().Add(10*time.Minute).Unix())
		}))
		defer authSrv.Close()

		chatSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "Bearer sess-stale" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"expired"}}`))

				return
			}

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model":"gpt-6-luna","choices":[{"message":{"content":"refreshed ok"}}]}`))
		}))
		defer chatSrv.Close()

		c, err := NewCopilotClient("gh-401-refresh-tok", "gpt-6-luna")
		if err != nil {
			t.Fatal(err)
		}

		c.authURL = authSrv.URL
		c.chatURL = chatSrv.URL

		// Seed cache with sess-stale.
		copilotTokens.set(c.tokenCacheKey(), "sess-stale", time.Now().Add(10*time.Minute))

		res, err := c.Summarize(context.Background(), "prompt", "")
		if err != nil {
			t.Fatalf("expected 401 refresh to succeed, got %v", err)
		}

		if res.Content != "refreshed ok" || authHits.Load() != 1 {
			t.Fatalf("content=%q authHits=%d", res.Content, authHits.Load())
		}
	})

	t.Run("empty session token and error payload are handled", func(t *testing.T) {
		emptySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"   "}`))
		}))
		defer emptySrv.Close()

		c, err := NewCopilotClient("gh-empty-tok", "gpt-6-luna")
		if err != nil {
			t.Fatal(err)
		}

		c.authURL = emptySrv.URL

		_, err = c.Summarize(context.Background(), "prompt", "")
		if err == nil || !strings.Contains(err.Error(), "empty session token") {
			t.Fatalf("expected empty session token error, got %v", err)
		}

		errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"bad\r\ntoken"}`))
		}))
		defer errSrv.Close()

		c.authURL = errSrv.URL

		_, err = c.Summarize(context.Background(), "prompt", "")
		if err == nil || !strings.Contains(err.Error(), "bad token") || strings.ContainsAny(err.Error(), "\r\n") {
			t.Fatalf("expected sanitized auth error message, got %v", err)
		}
	})
}

func TestOpenAIReasoningEffortModelUserAgentAndNegativeUsage(t *testing.T) {
	SetUserAgent("matterircd/openai-ua")
	t.Cleanup(func() { SetUserAgent("") })

	var (
		capturedBody map[string]any
		capturedUA   string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedUA = r.Header.Get("User-Agent")

		err := json.NewDecoder(r.Body).Decode(&capturedBody)
		if err != nil {
			t.Errorf("decode request: %v", err)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"model":"gpt-6-luna-01","choices":[{"message":{"content":"  hello  "}}],"usage":{"prompt_tokens":%d,"completion_tokens":10,"total_tokens":-5}}`, math.MinInt)
	}))
	defer srv.Close()

	c, err := NewOpenAIClient("sk-test", srv.URL, "gpt-6-luna")
	if err != nil {
		t.Fatal(err)
	}

	res, err := c.Summarize(context.Background(), "prompt", "med")
	if err != nil {
		t.Fatalf("Summarize failed: %v", err)
	}

	if capturedUA != "matterircd/openai-ua" {
		t.Fatalf("User-Agent = %q, want matterircd/openai-ua", capturedUA)
	}

	if got, _ := capturedBody["reasoning_effort"].(string); got != "medium" {
		t.Fatalf("reasoning_effort = %q, want medium", got)
	}

	if res.Content != "hello" || res.Model != "gpt-6-luna-01" {
		t.Fatalf("unexpected result: %+v", res)
	}

	if res.Usage.PromptTokens != 0 || res.Usage.CompletionTokens != 10 || res.Usage.TotalTokens != 10 {
		t.Fatalf("expected negative tokens clamped to 0, got %+v", res.Usage)
	}
}

func TestClaudeStopReasonTrimModelAndNegativeUsage(t *testing.T) {
	t.Run("stop reason surfaced on empty output", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"stop_reason":"refusal","content":[{"type":"text","text":"   "}]}`))
		}))
		defer srv.Close()

		c, err := NewClaudeClient("sk-ant", srv.URL, "claude-sonnet-5")
		if err != nil {
			t.Fatal(err)
		}

		_, err = c.Summarize(context.Background(), "prompt", "")
		if err == nil || !strings.Contains(err.Error(), "refusal") {
			t.Fatalf("expected refusal stop reason error, got %v", err)
		}
	})

	t.Run("trims output populates model and clamps usage", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model":"claude-sonnet-5-2026","stop_reason":"end_turn","content":[{"type":"text","text":"\n  Summary  \n"}],"usage":{"input_tokens":-10,"output_tokens":20}}`))
		}))
		defer srv.Close()

		c, err := NewClaudeClient("sk-ant", srv.URL, "claude-sonnet-5")
		if err != nil {
			t.Fatal(err)
		}

		res, err := c.Summarize(context.Background(), "prompt", "")
		if err != nil {
			t.Fatalf("Summarize failed: %v", err)
		}

		if res.Content != "Summary" || res.Model != "claude-sonnet-5-2026" {
			t.Fatalf("unexpected result: %+v", res)
		}

		if res.Usage.PromptTokens != 0 || res.Usage.CompletionTokens != 20 || res.Usage.TotalTokens != 20 {
			t.Fatalf("unexpected clamped usage: %+v", res.Usage)
		}
	})
}

func TestSanitizeURLAndErrorTruncation(t *testing.T) {
	if got := SanitizeURL("https://user:pass@proxy.example.com:8443/v1?key=secret#frag"); got != "https://proxy.example.com:8443/v1" {
		t.Fatalf("SanitizeURL = %q", got)
	}

	if got := SanitizeURL("://bad url"); got != "<invalid-url>" {
		t.Fatalf("SanitizeURL invalid = %q", got)
	}

	longUTF8 := strings.Repeat("🔥", 300)
	got := sanitizeAIErrorText(longUTF8)

	if len(got) > maxSanitizedErrorLen || !utf8.ValidString(got) || !strings.HasSuffix(got, "...") {
		t.Fatalf("sanitizeAIErrorText failed UTF-8 truncation: len=%d valid=%v", len(got), utf8.ValidString(got))
	}
}

func TestGeminiCancelledCtxDoesNotPoisonModelsCache(t *testing.T) {
	var listHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		listHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-4-hydrogen","supportedGenerationMethods":["generateContent"]}]}`))
	}))
	defer srv.Close()

	c1, err := NewGeminiAPIKeyClient("key", srv.URL, "hydrogen")
	if err != nil {
		t.Fatal(err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	_ = c1.ResolveModel(canceledCtx, "gemini-3-pro")

	c2, err := NewGeminiAPIKeyClient("key", srv.URL, "hydrogen")
	if err != nil {
		t.Fatal(err)
	}

	got := c2.ResolveModel(context.Background(), "gemini-3-pro")
	if got != "gemini-4-hydrogen" {
		t.Fatalf("ResolveModel after canceled caller = %q, want gemini-4-hydrogen", got)
	}

	if listHits.Load() != 1 {
		t.Fatalf("expected 1 successful /models call after canceled caller, got %d", listHits.Load())
	}
}

func TestVertexSA401Refresh(t *testing.T) {
	var tokenHits atomic.Int32

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := tokenHits.Add(1)

		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"vertex-fresh-%d","token_type":"Bearer","expires_in":3600}`, n)
	}))
	defer tokenSrv.Close()

	saPath := writeTestServiceAccountFile(t, t.TempDir(), "sa-401.json", tokenSrv.URL)

	c, err := NewGeminiClient(context.Background(), saPath, "", "us-central1", "gemini-4-hydrogen")
	if err != nil {
		t.Fatal(err)
	}

	staleTok := "vertex-stale" //nolint:gosec // test fixture

	c.httpClient = &http.Client{
		Timeout:       defaultAITimeout,
		CheckRedirect: blockAIRedirects,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasPrefix(r.URL.String(), tokenSrv.URL) {
				return http.DefaultTransport.RoundTrip(r)
			}

			if r.Header.Get(headerAuthorization) == "Bearer "+staleTok {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Status:     "401 Unauthorized",
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"token revoked"}}`)),
				}, nil
			}

			if strings.Contains(r.URL.Path, "/publishers/google/models") && r.Method == http.MethodGet {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"publisherModels":[{"name":"publishers/google/models/gemini-4-hydrogen"}]}`)),
				}, nil
			}

			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"parts":[{"text":"vertex ok"}]}}]}`)),
			}, nil
		}),
	}

	seedStale := func() {
		c.vertexSA.mu.Lock()
		c.vertexSA.token = &oauth2.Token{AccessToken: staleTok, Expiry: time.Now().Add(time.Hour)}
		c.vertexSA.mu.Unlock()
	}

	// Seed stale token and verify Summarize refreshes once.
	seedStale()

	res, err := c.Summarize(context.Background(), "prompt", "")
	if err != nil {
		t.Fatalf("Summarize 401 refresh failed: %v", err)
	}

	if res.Content != "vertex ok" || tokenHits.Load() != 1 {
		t.Fatalf("Summarize content=%q tokenHits=%d, want vertex ok / 1", res.Content, tokenHits.Load())
	}

	// Re-seed stale token and verify listModels refreshes once.
	seedStale()

	models, err := c.listModels(context.Background())
	if err != nil {
		t.Fatalf("listModels 401 refresh failed: %v", err)
	}

	if len(models) != 1 || models[0] != "gemini-4-hydrogen" || tokenHits.Load() != 2 {
		t.Fatalf("listModels=%v tokenHits=%d, want [gemini-4-hydrogen] / 2", models, tokenHits.Load())
	}
}

func TestVertexSAFileRotation(t *testing.T) {
	dir := t.TempDir()
	saPath := writeTestServiceAccountFileWithProject(t, dir, "sa-rotate.json", "test-proj", "https://oauth2.googleapis.com/token")

	c1, err := NewGeminiClient(context.Background(), saPath, "", "global", "gemini-4-hydrogen")
	if err != nil {
		t.Fatal(err)
	}

	if c1.Project() != "test-proj" {
		t.Fatalf("initial Project() = %q, want test-proj", c1.Project())
	}

	saPath = writeTestServiceAccountFileWithProject(t, dir, "sa-rotate.json", "test-proj-rotated", "https://oauth2.googleapis.com/token")

	future := time.Now().Add(2 * time.Second)

	err = os.Chtimes(saPath, future, future)
	if err != nil {
		t.Fatal(err)
	}

	c2, err := NewGeminiClient(context.Background(), saPath, "", "global", "gemini-4-hydrogen")
	if err != nil {
		t.Fatal(err)
	}

	if c2.Project() != "test-proj-rotated" {
		t.Fatalf("rotated Project() = %q, want test-proj-rotated", c2.Project())
	}
}

func TestCopilotInvalidateIfRefreshMarginAndAuthRetry(t *testing.T) {
	t.Run("invalidateIf does not evict a newer cached token", func(t *testing.T) {
		c, err := NewCopilotClient("gh-inv-if-tok", "gpt-6-luna")
		if err != nil {
			t.Fatal(err)
		}

		key := c.tokenCacheKey()
		copilotTokens.set(key, "fresh-tok", time.Now().Add(10*time.Minute))

		copilotTokens.invalidateIf(key, "stale-tok")

		if got, ok := copilotTokens.get(key); !ok || got != "fresh-tok" {
			t.Fatalf("invalidateIf evicted newer token: got=%q ok=%v", got, ok)
		}

		copilotTokens.invalidateIf(key, "fresh-tok")

		if got, ok := copilotTokens.get(key); ok {
			t.Fatalf("invalidateIf did not evict matching token: got=%q", got)
		}
	})

	t.Run("token within refresh margin refreshes and auth retries 503", func(t *testing.T) {
		var authHits atomic.Int32

		authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if authHits.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)

				return
			}

			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"token":"margin-refreshed","expires_at":%d}`, time.Now().Add(10*time.Minute).Unix())
		}))
		defer authSrv.Close()

		chatSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(headerAuthorization) != "Bearer margin-refreshed" {
				w.WriteHeader(http.StatusUnauthorized)

				return
			}

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
		}))
		defer chatSrv.Close()

		c, err := NewCopilotClient("gh-margin-retry-tok", "gpt-6-luna")
		if err != nil {
			t.Fatal(err)
		}

		c.authURL = authSrv.URL
		c.chatURL = chatSrv.URL

		// Expiring in 30s (< 60s copilotTokenRefreshMargin) must trigger refresh.
		copilotTokens.set(c.tokenCacheKey(), "near-expiry", time.Now().Add(30*time.Second))

		res, err := c.Summarize(context.Background(), "prompt", "")
		if err != nil {
			t.Fatalf("Summarize failed: %v", err)
		}

		if res.Content != "ok" || authHits.Load() != 2 {
			t.Fatalf("content=%q authHits=%d, want ok / 2", res.Content, authHits.Load())
		}
	})
}

func TestDoRequestWithRetryNilBodyPermanentTLSAndDecodeLimit(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	nilBodyClient := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Status:     "500 Internal Server Error",
				Header:     make(http.Header),
				Body:       nil,
			}, nil
		}),
	}

	resp, err := doPostWithRetry(canceledCtx, nilBodyClient, "test", "https://example.com/v1", nil, []byte(`{}`))
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled without panic on nil Body, got %v", err)
	}

	if !isPermanentTransportError(tls.AlertError(40)) {
		t.Fatal("expected tls.AlertError to be treated as permanent")
	}

	if !isPermanentTransportError(&tls.CertificateVerificationError{Err: errors.New("bad cert")}) {
		t.Fatal("expected *tls.CertificateVerificationError to be treated as permanent")
	}

	var dst map[string]string

	err = decodeJSONBody(strings.NewReader(`{"a":"123456"}`), 8, &dst)
	if err == nil || !strings.Contains(err.Error(), "exceeds 8 byte limit") {
		t.Fatalf("expected size limit error, got %v", err)
	}
}

func TestOpenAIOmitsReasoningEffortAndClaudeClampsComponents(t *testing.T) {
	for _, mode := range []string{"", "auto", "off", "none"} {
		var captured map[string]any

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			err := json.NewDecoder(r.Body).Decode(&captured)
			if err != nil {
				t.Errorf("decode request: %v", err)
			}

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
		}))

		c, err := NewOpenAIClient("sk-test", srv.URL, "gpt-6-luna")
		if err != nil {
			srv.Close()
			t.Fatal(err)
		}

		_, err = c.Summarize(context.Background(), "prompt", mode)

		srv.Close()

		if err != nil {
			t.Fatalf("mode %q: Summarize failed: %v", mode, err)
		}

		if _, hasEffort := captured["reasoning_effort"]; hasEffort {
			t.Fatalf("mode %q: expected reasoning_effort to be omitted, got %v", mode, captured["reasoning_effort"])
		}
	}

	u := parseClaudeUsage(&claudeUsage{
		InputTokens:              50,
		CacheCreationInputTokens: -30,
		CacheReadInputTokens:     -5,
		OutputTokens:             -10,
	})
	if u.CacheMissTokens != 50 || u.PromptTokens != 50 || u.CacheHitTokens != 0 || u.CompletionTokens != 0 || u.TotalTokens != 50 {
		t.Fatalf("parseClaudeUsage negative components = %+v", u)
	}

	overflow := parseClaudeUsage(&claudeUsage{
		InputTokens:              math.MinInt,
		CacheCreationInputTokens: -1,
	})
	if overflow.CacheMissTokens != 0 || overflow.PromptTokens != 0 || overflow.TotalTokens != 0 {
		t.Fatalf("parseClaudeUsage overflow = %+v, want zeros", overflow)
	}
}

func TestRequiresOpenAIToken(t *testing.T) {
	cases := []struct {
		url  string
		want bool
	}{
		{"https://api.openai.com/v1", true},
		{"https://API.OPENAI.COM:443/v1", true},
		{"https://api.openai.com./v1", true},
		{"https://api.deepseek.com/v1", true},
		{"https://api.x.ai/v1", true},
		{"https://api.meta.ai/v1", true},
		{"https://inference.hetzner.com/v1", true},
		{"http://localhost:11434/v1", false},
		{"http://localhost:8080/api.openai.com/v1", false},
		{"http://127.0.0.1:8080/v1?target=api.openai.com", false},
		{"://invalid-url", false},
		{"", false},
	}

	for _, tc := range cases {
		if got := RequiresOpenAIToken(tc.url); got != tc.want {
			t.Errorf("RequiresOpenAIToken(%q) = %v, want %v", tc.url, got, tc.want)
		}
	}
}
