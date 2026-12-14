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
		model string
		mode  string
		want  string
	}{
		{model: "gemini-4-hydrogen", mode: "", want: ""},
		{model: "gemini-4-hydrogen", mode: "auto", want: ""},
		{model: "gemini-4-hydrogen", mode: "off", want: "LOW"},
		{model: "gemini-4-hydrogen", mode: "none", want: "LOW"},
		{model: "gemini-4-hydrogen", mode: "low", want: "LOW"},
		{model: "gemini-4-hydrogen", mode: "medium", want: "MEDIUM"},
		{model: "gemini-4-hydrogen", mode: "med", want: "MEDIUM"},
		{model: "gemini-4-hydrogen", mode: "high", want: "HIGH"},
		{model: "gemini-4-hydrogen", mode: "  HiGh ", want: "HIGH"},
		{model: "gemini-4-hydrogen", mode: "unknown", want: ""},
		{model: "models/gemini-3-pro", mode: "off", want: "LOW"},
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
		{name: "off sets LOW on gemini 4", model: "gemini-4-hydrogen", thinking: "off", wantLevel: "LOW"},
		{name: "none sets LOW on gemini 4", model: "gemini-4-hydrogen", thinking: "none", wantLevel: "LOW"},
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
