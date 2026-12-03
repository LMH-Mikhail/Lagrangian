package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestOpenAICompatReasoningExhaustionRetriesWithHigherMaxTokens(t *testing.T) {
	var seenMaxTokens []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenMaxTokens = append(seenMaxTokens, body.MaxTokens)
		w.Header().Set("Content-Type", "application/json")
		if len(seenMaxTokens) == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "length",
					"message": map[string]any{
						"content":           "#",
						"reasoning_content": "very long chain of thought...",
					},
				}},
				"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": body.MaxTokens, "total_tokens": 100 + body.MaxTokens},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message": map[string]any{
					"content":           "# 晚间工作小结\n\n今日完成两项修复并通过验证。",
					"reasoning_content": "concise reasoning",
				},
			}},
		})
	}))
	defer srv.Close()

	p, err := NewProvider(domain.LLMProfile{
		Name:      "Test-Reasoning",
		Driver:    "openai_compat",
		BaseURL:   srv.URL,
		Model:     "glm-test",
		MaxTokens: 2048,
	}, "test-key")
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	out, err := p.Generate(context.Background(), "生成报告", components.GenerateOptions{MaxTokens: 2048})
	if err != nil {
		t.Fatalf("expected retry to succeed, got err: %v", err)
	}
	if len(seenMaxTokens) != 2 || seenMaxTokens[0] != 2048 || seenMaxTokens[1] != 8192 {
		t.Fatalf("expected attempts with max_tokens [2048, 8192], got %v", seenMaxTokens)
	}
	if out != "# 晚间工作小结\n\n今日完成两项修复并通过验证。" {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestOpenAICompatReasoningExhaustionReturnsErrorWhenRetryAlsoEmpty(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "length",
				"message": map[string]any{
					"content":           "#",
					"reasoning_content": "still thinking...",
				},
			}},
		})
	}))
	defer srv.Close()

	p, err := NewProvider(domain.LLMProfile{
		Name:      "Test-Exhausted",
		Driver:    "openai_compat",
		BaseURL:   srv.URL,
		Model:     "glm-test",
		MaxTokens: 2048,
	}, "test-key")
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	out, err := p.Generate(context.Background(), "生成报告", components.GenerateOptions{})
	if err == nil {
		t.Fatalf("expected error when both attempts exhausted reasoning without content, got out=%q", out)
	}
	if calls != 2 {
		t.Fatalf("expected 2 attempts (initial + 1 retry), got %d", calls)
	}
}
