package ai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/oauth2"
)

func TestResolveGeminiThinkingLevel(t *testing.T) {
	tests := []struct {
		model string
		mode  string
		want  string
	}{
		{model: "gemini-4-hydrogen", mode: "", want: ""},
		{model: "gemini-4-hydrogen", mode: "auto", want: ""},
		{model: "gemini-4-hydrogen", mode: "off", want: ""},
		{model: "gemini-4-hydrogen", mode: "none", want: ""},
		{model: "gemini-4-hydrogen", mode: "low", want: "LOW"},
		{model: "gemini-4-hydrogen", mode: "medium", want: "MEDIUM"},
		{model: "gemini-4-hydrogen", mode: "med", want: "MEDIUM"},
		{model: "gemini-4-hydrogen", mode: "high", want: "HIGH"},
		{model: "gemini-4-hydrogen", mode: "  HiGh ", want: "HIGH"},
		{model: "gemini-4-hydrogen", mode: "unknown", want: ""},
		{model: "models/gemini-3-pro", mode: "off", want: ""},
		{model: "models/gemini-3-pro", mode: "high", want: "HIGH"},
		{model: "gemini-2.5-flash", mode: "low", want: ""},
		{model: "gemini-2.5-flash", mode: "high", want: ""},
		{model: "gemini-2.5-flash", mode: "off", want: ""},
		{model: "publishers/google/models/gemini-2.5-pro", mode: "medium", want: ""},
		{model: "gemini-2.0-flash", mode: "low", want: ""},
		{model: "custom-model", mode: "medium", want: "MEDIUM"},
	}

	for _, tt := range tests {
		got := resolveGeminiThinkingLevel(tt.model, tt.mode)
		if got != tt.want {
			t.Errorf("resolveGeminiThinkingLevel(%q, %q) = %q, want %q", tt.model, tt.mode, got, tt.want)
		}
	}
}

func TestGeminiSummarizeThinkingLevel(t *testing.T) {
	tests := []struct {
		name      string
		model     string
		thinking  string
		wantLevel string
	}{
		{name: "empty omits generationConfig", model: "gemini-4-hydrogen", thinking: "", wantLevel: ""},
		{name: "auto omits generationConfig", model: "gemini-4-hydrogen", thinking: "auto", wantLevel: ""},
		{name: "off omits generationConfig", model: "gemini-4-hydrogen", thinking: "off", wantLevel: ""},
		{name: "none omits generationConfig", model: "gemini-4-hydrogen", thinking: "none", wantLevel: ""},
		{name: "low sets LOW", model: "gemini-4-hydrogen", thinking: "low", wantLevel: "LOW"},
		{name: "medium sets MEDIUM", model: "gemini-4-hydrogen", thinking: "medium", wantLevel: "MEDIUM"},
		{name: "med sets MEDIUM", model: "gemini-4-hydrogen", thinking: "med", wantLevel: "MEDIUM"},
		{name: "high sets HIGH", model: "gemini-4-hydrogen", thinking: "high", wantLevel: "HIGH"},
		{name: "gemini 2.5 omits generationConfig for high", model: "gemini-2.5-flash", thinking: "high", wantLevel: ""},
		{name: "gemini 2.5 omits generationConfig for off", model: "gemini-2.5-flash", thinking: "off", wantLevel: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var captured map[string]any

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("failed to read request body: %v", err)
					w.WriteHeader(http.StatusInternalServerError)

					return
				}

				err = json.Unmarshal(body, &captured)
				if err != nil {
					t.Errorf("failed to unmarshal request body: %v", err)
					w.WriteHeader(http.StatusBadRequest)

					return
				}

				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"summary"}]}}]}`))
			}))
			defer srv.Close()

			client, err := NewGeminiAPIKeyClient("test-key", srv.URL, tt.model)
			if err != nil {
				t.Fatalf("NewGeminiAPIKeyClient failed: %v", err)
			}

			client.httpClient = srv.Client()

			res, err := client.Summarize(context.Background(), "summarize this", tt.thinking)
			if err != nil {
				t.Fatalf("Summarize failed: %v", err)
			}

			if res.Content != "summary" {
				t.Fatalf("Summarize content = %q, want %q", res.Content, "summary")
			}

			assertGeminiThinkingLevel(t, captured, tt.wantLevel)
		})
	}
}

func assertGeminiThinkingLevel(t *testing.T, captured map[string]any, wantLevel string) {
	t.Helper()

	genCfgRaw, hasGenCfg := captured["generationConfig"]
	if wantLevel == "" {
		if hasGenCfg {
			t.Fatalf("expected generationConfig to be omitted, got %v", genCfgRaw)
		}

		return
	}

	if !hasGenCfg {
		t.Fatalf("expected generationConfig to be present")
	}

	genCfg, ok := genCfgRaw.(map[string]any)
	if !ok {
		t.Fatalf("generationConfig has unexpected type %T", genCfgRaw)
	}

	thinkCfg, ok := genCfg["thinkingConfig"].(map[string]any)
	if !ok {
		t.Fatalf("thinkingConfig missing or unexpected type: %v", genCfg["thinkingConfig"])
	}

	if _, hasBudget := thinkCfg["thinkingBudget"]; hasBudget {
		t.Fatalf("thinkingBudget should not be present in request: %v", thinkCfg)
	}

	if gotLevel := thinkCfg["thinkingLevel"]; gotLevel != wantLevel {
		t.Fatalf("thinkingLevel = %v, want %q", gotLevel, wantLevel)
	}
}

func TestGeminiValidationRejectsPathAndQueryInjection(t *testing.T) {
	badModels := []string{
		"",
		"../../evil",
		"models/gemini-4?key=leak",
		"models/gemini-4#frag",
		"models/foo/bar",
		"projects/other-project/locations/us/publishers/google/models/gemini-4",
		"projects/my-proj/locations/us/endpoints/12345",
		"gemini-4\r\nX-Inject: 1",
	}

	for _, m := range badModels {
		err := validateGeminiModel(m, "my-proj")
		if err == nil {
			t.Errorf("expected validateGeminiModel(%q) to fail", m)
		}
	}

	goodModels := []string{
		"gemini-4-hydrogen",
		"models/gemini-3.0-pro",
		"publishers/google/models/gemini-4-hydrogen",
		"projects/my-proj/locations/global/publishers/google/models/gemini-4-hydrogen",
	}

	for _, m := range goodModels {
		err := validateGeminiModel(m, "my-proj")
		if err != nil {
			t.Errorf("expected validateGeminiModel(%q) to succeed, got %v", m, err)
		}
	}

	err := validateGeminiLocation("us-central1")
	if err != nil {
		t.Errorf("expected valid location, got %v", err)
	}

	for _, badLoc := range []string{"", "us/evil", "us?x=1", "US", "-bad"} {
		err = validateGeminiLocation(badLoc)
		if err == nil {
			t.Errorf("expected validateGeminiLocation(%q) to fail", badLoc)
		}
	}

	_, err = NewGeminiAPIKeyClient("key", "", "../../evil")
	if err == nil {
		t.Fatal("NewGeminiAPIKeyClient should reject path traversal model")
	}
}

func TestGeminiSummarizeHTTPStatusAndErrorSanitization(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"bad\r\nrequest\nline2"}}`))
	}))
	defer srv.Close()

	client, err := NewGeminiAPIKeyClient("test-key", srv.URL, "gemini-4-hydrogen")
	if err != nil {
		t.Fatalf("NewGeminiAPIKeyClient failed: %v", err)
	}

	client.httpClient = srv.Client()

	_, err = client.Summarize(context.Background(), "hello", "")
	if err == nil {
		t.Fatal("expected error for HTTP 400")
	}

	if !strings.Contains(err.Error(), "400 Bad Request") || strings.ContainsAny(err.Error(), "\r\n") {
		t.Fatalf("expected sanitized HTTP status error without CRLF, got %q", err.Error())
	}

	// Non-JSON HTML error page must still surface HTTP status cleanly.
	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<html><body>403 Forbidden</body></html>`))
	}))
	defer htmlSrv.Close()

	client.baseURL = htmlSrv.URL
	client.httpClient = htmlSrv.Client()

	_, err = client.Summarize(context.Background(), "hello", "")
	if err == nil || !strings.Contains(err.Error(), "403 Forbidden") {
		t.Fatalf("expected 403 status error for HTML response, got %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestGeminiVertexDefaultLocationIsGlobal(t *testing.T) {
	var capturedURL string

	client := &GeminiClient{
		project:     "my-proj",
		location:    "",
		model:       "gemini-4-hydrogen",
		tokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok"}),
		httpClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				capturedURL = r.URL.String()

				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`)),
				}, nil
			}),
		},
	}

	res, err := client.Summarize(context.Background(), "hi", "")
	if err != nil {
		t.Fatalf("Summarize failed: %v", err)
	}

	if res.Content != "ok" {
		t.Fatalf("got %q, want ok", res.Content)
	}

	wantURL := "https://aiplatform.googleapis.com/v1/projects/my-proj/locations/global/publishers/google/models/gemini-4-hydrogen:generateContent"
	if capturedURL != wantURL {
		t.Fatalf("capturedURL = %q, want %q", capturedURL, wantURL)
	}
}

func TestDecodeJSONBodyEnforcesLimit(t *testing.T) {
	big := `{"text":"` + strings.Repeat("a", 1024) + `"}`

	var dst map[string]string

	err := decodeJSONBody(strings.NewReader(big), 64, &dst)
	if err == nil {
		t.Fatal("expected decodeJSONBody to fail when payload exceeds byte limit")
	}
}
