package ai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestClaudeSupportsAdaptiveThinking(t *testing.T) {
	tests := []struct {
		model string
		want  bool
	}{
		{model: "claude-2", want: false},
		{model: "claude-2.1", want: false},
		{model: "claude-instant-1.2", want: false},
		{model: "claude-3-opus-20240229", want: false},
		{model: "claude-3-5-sonnet-20241022", want: false},
		{model: "claude-3.5-sonnet", want: false},
		{model: "claude-3-7-sonnet-20250219", want: false},
		{model: "claude-sonnet-4-20250514", want: false},
		{model: "claude-opus-4-1-20250805", want: false},
		{model: "claude-sonnet-4-5-20250929", want: false},
		{model: "claude-haiku-4-5", want: false},
		{model: "claude-sonnet-4.5", want: false},
		{model: "anthropic/claude-sonnet-4-5", want: false},
		{model: "claude-sonnet-4-6", want: true},
		{model: "claude-opus-4-6-20260205", want: true},
		{model: "claude-sonnet-4.6", want: true},
		{model: "claude-opus-4-7", want: true},
		{model: "claude-sonnet-5", want: true},
		{model: "claude-opus-5-5", want: true},
		{model: "claude-sonnet-5-20261001", want: true},
		{model: "claude-latest", want: true},
		{model: "custom-model", want: true},
	}

	for _, tt := range tests {
		got := claudeSupportsAdaptiveThinking(tt.model)
		if got != tt.want {
			t.Errorf("claudeSupportsAdaptiveThinking(%q) = %v, want %v", tt.model, got, tt.want)
		}
	}
}

func TestResolveClaudeThinking(t *testing.T) {
	tests := []struct {
		model      string
		mode       string
		wantType   string
		wantEffort string
	}{
		{model: "claude-sonnet-5", mode: "", wantType: "", wantEffort: ""},
		{model: "claude-sonnet-5", mode: "auto", wantType: "", wantEffort: ""},
		{model: "claude-sonnet-5", mode: "off", wantType: "disabled", wantEffort: ""},
		{model: "claude-sonnet-5", mode: "none", wantType: "disabled", wantEffort: ""},
		{model: "claude-sonnet-5", mode: "low", wantType: "adaptive", wantEffort: "low"},
		{model: "claude-sonnet-5", mode: "medium", wantType: "adaptive", wantEffort: "medium"},
		{model: "claude-sonnet-5", mode: "med", wantType: "adaptive", wantEffort: "medium"},
		{model: "claude-sonnet-5", mode: "high", wantType: "adaptive", wantEffort: "high"},
		{model: "claude-sonnet-5", mode: "  HiGh ", wantType: "adaptive", wantEffort: "high"},
		{model: "claude-sonnet-5", mode: "unknown", wantType: "", wantEffort: ""},
		{model: "claude-sonnet-4-6", mode: "high", wantType: "adaptive", wantEffort: "high"},
		{model: "claude-sonnet-4-5-20250929", mode: "high", wantType: "", wantEffort: ""},
		{model: "claude-sonnet-4-5-20250929", mode: "off", wantType: "", wantEffort: ""},
		{model: "claude-3-7-sonnet-20250219", mode: "medium", wantType: "", wantEffort: ""},
	}

	for _, tt := range tests {
		thinking, outputCfg := resolveClaudeThinking(tt.model, tt.mode)

		gotType := ""
		if thinking != nil {
			gotType = thinking.Type
		}

		gotEffort := ""
		if outputCfg != nil {
			gotEffort = outputCfg.Effort
		}

		if gotType != tt.wantType || gotEffort != tt.wantEffort {
			t.Errorf("resolveClaudeThinking(%q, %q) = (type=%q, effort=%q), want (type=%q, effort=%q)",
				tt.model, tt.mode, gotType, gotEffort, tt.wantType, tt.wantEffort)
		}
	}
}

func TestClaudeSummarizeThinking(t *testing.T) {
	tests := []struct {
		name          string
		model         string
		thinking      string
		wantType      string
		wantEffort    string
		wantMaxTokens float64
	}{
		{name: "empty omits thinking", model: "claude-sonnet-5", thinking: "", wantType: "", wantEffort: "", wantMaxTokens: 4096},
		{name: "auto omits thinking", model: "claude-sonnet-5", thinking: "auto", wantType: "", wantEffort: "", wantMaxTokens: 4096},
		{name: "off sets disabled", model: "claude-sonnet-5", thinking: "off", wantType: "disabled", wantEffort: "", wantMaxTokens: 4096},
		{name: "none sets disabled", model: "claude-sonnet-5", thinking: "none", wantType: "disabled", wantEffort: "", wantMaxTokens: 4096},
		{name: "low sets adaptive low", model: "claude-sonnet-5", thinking: "low", wantType: "adaptive", wantEffort: "low", wantMaxTokens: 16384},
		{name: "medium sets adaptive medium", model: "claude-sonnet-5", thinking: "medium", wantType: "adaptive", wantEffort: "medium", wantMaxTokens: 16384},
		{name: "med sets adaptive medium", model: "claude-sonnet-5", thinking: "med", wantType: "adaptive", wantEffort: "medium", wantMaxTokens: 16384},
		{name: "high sets adaptive high", model: "claude-sonnet-5", thinking: "high", wantType: "adaptive", wantEffort: "high", wantMaxTokens: 16384},
		{name: "legacy 4.5 omits thinking for high", model: "claude-sonnet-4-5-20250929", thinking: "high", wantType: "", wantEffort: "", wantMaxTokens: 4096},
		{name: "legacy 4.5 omits thinking for off", model: "claude-sonnet-4-5-20250929", thinking: "off", wantType: "", wantEffort: "", wantMaxTokens: 4096},
		{name: "legacy 3.7 omits thinking for low", model: "claude-3-7-sonnet-20250219", thinking: "low", wantType: "", wantEffort: "", wantMaxTokens: 4096},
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
				_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"summary"}]}`))
			}))
			defer srv.Close()

			client, err := NewClaudeClient("test-token", srv.URL, tt.model)
			if err != nil {
				t.Fatalf("NewClaudeClient failed: %v", err)
			}

			client.httpClient = srv.Client()

			res, err := client.Summarize(context.Background(), "summarize this", tt.thinking)
			if err != nil {
				t.Fatalf("Summarize failed: %v", err)
			}

			if res.Content != "summary" {
				t.Fatalf("Summarize content = %q, want %q", res.Content, "summary")
			}

			assertClaudeThinkingPayload(t, captured, tt.wantType, tt.wantEffort, tt.wantMaxTokens)
		})
	}
}

func assertClaudeThinkingPayload(t *testing.T, captured map[string]any, wantType, wantEffort string, wantMaxTokens float64) {
	t.Helper()

	if gotMaxTokens := captured["max_tokens"]; gotMaxTokens != wantMaxTokens {
		t.Fatalf("max_tokens = %v, want %v", gotMaxTokens, wantMaxTokens)
	}

	assertClaudeThinkingField(t, captured, wantType)

	outputCfgRaw, hasOutputCfg := captured["output_config"]
	if wantEffort == "" {
		if hasOutputCfg {
			t.Fatalf("expected output_config to be omitted, got %v", outputCfgRaw)
		}

		return
	}

	outputCfgMap, ok := outputCfgRaw.(map[string]any)
	if !ok {
		t.Fatalf("output_config missing or unexpected type: %v", outputCfgRaw)
	}

	if gotEffort := outputCfgMap["effort"]; gotEffort != wantEffort {
		t.Fatalf("output_config.effort = %v, want %q", gotEffort, wantEffort)
	}
}

func assertClaudeThinkingField(t *testing.T, captured map[string]any, wantType string) {
	t.Helper()

	thinkingRaw, hasThinking := captured["thinking"]
	if wantType == "" {
		if hasThinking {
			t.Fatalf("expected thinking to be omitted, got %v", thinkingRaw)
		}

		return
	}

	thinkingMap, ok := thinkingRaw.(map[string]any)
	if !ok {
		t.Fatalf("thinking missing or unexpected type: %v", thinkingRaw)
	}

	if _, hasBudget := thinkingMap["budget_tokens"]; hasBudget {
		t.Fatalf("budget_tokens should not be present in request: %v", thinkingMap)
	}

	if gotType := thinkingMap["type"]; gotType != wantType {
		t.Fatalf("thinking.type = %v, want %q", gotType, wantType)
	}
}

type trackingCloseBody struct {
	io.ReadCloser

	closed *atomic.Bool
}

func (b *trackingCloseBody) Close() error {
	b.closed.Store(true)

	return b.ReadCloser.Close()
}

type wrappingTransport struct {
	base   http.RoundTripper
	closed *atomic.Bool
}

func (wt *wrappingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := wt.base.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		resp.Body = &trackingCloseBody{ReadCloser: resp.Body, closed: wt.closed}
	}

	return resp, err
}

func TestGetModelAliasesOpenRouterModelSanitizeAndRedirectBodyClose(t *testing.T) {
	models := map[string]string{
		AIAnthropicProvider: "claude-custom",
		AIGitHubProvider:    "copilot-custom",
		AIGoogleProvider:    "gemini-custom",
		AIMetaProvider:      "muse-custom",
		AIGrokProvider:      "grok-custom",
	}

	for provider, want := range map[string]string{
		AIClaudeProvider:  "claude-custom",
		AICopilotProvider: "copilot-custom",
		AIGeminiProvider:  "gemini-custom",
		AIMuseProvider:    "muse-custom",
		AIXAIProvider:     "grok-custom",
	} {
		if got := GetModel(provider, "", models); got != want {
			t.Errorf("GetModel(%q) = %q, want %q", provider, got, want)
		}
	}

	// OpenRouter Summarize must strip CR/LF from returned model name.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/target", http.StatusFound)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"vendor/model\r\nPRIVMSG #evil :injected","choices":[{"message":{"content":"clean summary"}}]}`))
	}))
	defer srv.Close()

	orClient, err := NewOpenRouterClient("test-token", srv.URL, "vendor/model")
	if err != nil {
		t.Fatalf("NewOpenRouterClient: %v", err)
	}

	res, err := orClient.Summarize(context.Background(), "prompt", "")
	if err != nil {
		t.Fatalf("OpenRouter Summarize: %v", err)
	}

	if res.Model != "vendor/model PRIVMSG #evil :injected" {
		t.Fatalf("unsanitized OpenRouter Model = %q", res.Model)
	}

	// doPostWithRetry must close resp.Body when CheckRedirect causes client.Do to return both resp and err.
	var closed atomic.Bool

	hc := &http.Client{
		Transport: &wrappingTransport{base: http.DefaultTransport, closed: &closed},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirect blocked")
		},
	}

	redirectResp, err := doPostWithRetry(context.Background(), hc, "test", srv.URL+"/redirect", nil, []byte("{}"))
	if redirectResp != nil {
		_ = redirectResp.Body.Close()
	}

	if err == nil {
		t.Fatal("expected error from CheckRedirect")
	}

	if !closed.Load() {
		t.Fatal("expected doPostWithRetry to close resp.Body when client.Do returns both resp and err")
	}
}
