package ai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestResolveClaudeThinking(t *testing.T) {
	tests := []struct {
		mode       string
		wantType   string
		wantEffort string
	}{
		{mode: "", wantType: "", wantEffort: ""},
		{mode: "auto", wantType: "", wantEffort: ""},
		{mode: "off", wantType: "disabled", wantEffort: ""},
		{mode: "none", wantType: "disabled", wantEffort: ""},
		{mode: "low", wantType: "adaptive", wantEffort: "low"},
		{mode: "medium", wantType: "adaptive", wantEffort: "medium"},
		{mode: "med", wantType: "adaptive", wantEffort: "medium"},
		{mode: "high", wantType: "adaptive", wantEffort: "high"},
		{mode: "  HiGh ", wantType: "adaptive", wantEffort: "high"},
		{mode: "unknown", wantType: "", wantEffort: ""},
	}

	for _, tt := range tests {
		thinking, outputCfg := resolveClaudeThinking(tt.mode)

		gotType := ""
		if thinking != nil {
			gotType = thinking.Type
		}

		gotEffort := ""
		if outputCfg != nil {
			gotEffort = outputCfg.Effort
		}

		if gotType != tt.wantType || gotEffort != tt.wantEffort {
			t.Errorf("resolveClaudeThinking(%q) = (type=%q, effort=%q), want (type=%q, effort=%q)",
				tt.mode, gotType, gotEffort, tt.wantType, tt.wantEffort)
		}
	}
}

func TestClaudeSummarizeThinking(t *testing.T) {
	tests := []struct {
		name          string
		thinking      string
		wantType      string
		wantEffort    string
		wantMaxTokens float64
	}{
		{name: "empty omits thinking", thinking: "", wantType: "", wantEffort: "", wantMaxTokens: 4096},
		{name: "auto omits thinking", thinking: "auto", wantType: "", wantEffort: "", wantMaxTokens: 4096},
		{name: "off sets disabled", thinking: "off", wantType: "disabled", wantEffort: "", wantMaxTokens: 4096},
		{name: "none sets disabled", thinking: "none", wantType: "disabled", wantEffort: "", wantMaxTokens: 4096},
		{name: "low sets adaptive low", thinking: "low", wantType: "adaptive", wantEffort: "low", wantMaxTokens: 16384},
		{name: "medium sets adaptive medium", thinking: "medium", wantType: "adaptive", wantEffort: "medium", wantMaxTokens: 16384},
		{name: "med sets adaptive medium", thinking: "med", wantType: "adaptive", wantEffort: "medium", wantMaxTokens: 16384},
		{name: "high sets adaptive high", thinking: "high", wantType: "adaptive", wantEffort: "high", wantMaxTokens: 16384},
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

			client, err := NewClaudeClient("test-token", srv.URL, "claude-sonnet-5")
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
