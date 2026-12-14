package ai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestResolveGeminiThinkingLevel(t *testing.T) {
	tests := []struct {
		mode string
		want string
	}{
		{mode: "", want: ""},
		{mode: "off", want: ""},
		{mode: "none", want: ""},
		{mode: "auto", want: ""},
		{mode: "low", want: "LOW"},
		{mode: "medium", want: "MEDIUM"},
		{mode: "med", want: "MEDIUM"},
		{mode: "high", want: "HIGH"},
		{mode: "  HiGh ", want: "HIGH"},
		{mode: "unknown", want: ""},
	}

	for _, tt := range tests {
		got := resolveGeminiThinkingLevel(tt.mode)
		if got != tt.want {
			t.Errorf("resolveGeminiThinkingLevel(%q) = %q, want %q", tt.mode, got, tt.want)
		}
	}
}

func TestGeminiSummarizeThinkingLevel(t *testing.T) {
	tests := []struct {
		name      string
		thinking  string
		wantLevel string
	}{
		{name: "empty omits generationConfig", thinking: "", wantLevel: ""},
		{name: "off omits generationConfig", thinking: "off", wantLevel: ""},
		{name: "none omits generationConfig", thinking: "none", wantLevel: ""},
		{name: "auto omits generationConfig", thinking: "auto", wantLevel: ""},
		{name: "low sets LOW", thinking: "low", wantLevel: "LOW"},
		{name: "medium sets MEDIUM", thinking: "medium", wantLevel: "MEDIUM"},
		{name: "med sets MEDIUM", thinking: "med", wantLevel: "MEDIUM"},
		{name: "high sets HIGH", thinking: "high", wantLevel: "HIGH"},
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

			client, err := NewGeminiAPIKeyClient("test-key", srv.URL, "gemini-4-hydrogen")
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
