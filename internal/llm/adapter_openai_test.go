package llm

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/HaroldHF/Graft/internal/config"
)

const testDummyAPIKey = "dummy-openai-key-0001"

func TestOpenAIClientChat(t *testing.T) {
	t.Parallel()

	t.Run("sends bearer auth, normalizes /v1 path, and decodes native tool calls", func(t *testing.T) {
		t.Parallel()

		var gotPath string
		var gotAuth string
		var gotReq openAIChatRequest

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"model": "gpt-4o",
				"choices": [
					{
						"index": 0,
						"finish_reason": "tool_calls",
						"message": {
							"role": "assistant",
							"content": "",
							"tool_calls": [
								{
									"id": "call_abc",
									"type": "function",
									"function": {
										"name": "read_file",
										"arguments": "{\"path\":\"internal/mcp/server.go\"}"
									}
								}
							]
						}
					}
				],
				"usage": {
					"prompt_tokens": 180,
					"completion_tokens": 22,
					"total_tokens": 202
				}
			}`))
		}))
		defer srv.Close()

		// Verify /v1 suffix on BaseURL does not duplicate into /v1/v1/chat/completions.
		client, err := NewClient(config.LLMConfig{
			Provider:    config.LLMProviderOpenAI,
			BaseURL:     srv.URL + "/v1",
			APIKey:      config.Secret(testDummyAPIKey),
			Model:       "gpt-4o",
			TurnTimeout: 10 * time.Second,
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient() error: %v", err)
		}

		resp, err := client.Chat(t.Context(), ChatRequest{
			Messages: []Message{
				{Role: RoleSystem, Content: "System instructions"},
				{Role: RoleUser, Content: "Read server.go"},
			},
			Tools: []ToolDefinition{
				{Name: "read_file", Description: "Read a file", Parameters: json.RawMessage(`{"type":"object"}`)},
			},
			Temperature: new(0.1),
			MaxTokens:   1024,
		})
		if err != nil {
			t.Fatalf("Chat() unexpected error: %v", err)
		}

		if gotPath != "/v1/chat/completions" {
			t.Fatalf("request path = %q, want /v1/chat/completions", gotPath)
		}
		if gotAuth != "Bearer "+testDummyAPIKey {
			t.Fatalf("Authorization header mismatch")
		}
		if len(gotReq.Tools) != 1 || gotReq.Tools[0].Function.Name != "read_file" {
			t.Fatalf("unexpected tools payload: %+v", gotReq.Tools)
		}
		if resp.ToolCallSource != ToolCallSourceNative {
			t.Fatalf("ToolCallSource = %q, want %q", resp.ToolCallSource, ToolCallSourceNative)
		}
		if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "call_abc" || resp.ToolCalls[0].Name != "read_file" {
			t.Fatalf("unexpected tool calls: %+v", resp.ToolCalls)
		}
		if string(resp.ToolCalls[0].Arguments) != `{"path":"internal/mcp/server.go"}` {
			t.Fatalf("arguments = %s", string(resp.ToolCalls[0].Arguments))
		}
		if resp.Usage.PromptTokens != 180 || resp.Usage.CompletionTokens != 22 || resp.Usage.TotalTokens != 202 {
			t.Fatalf("unexpected usage: %+v", resp.Usage)
		}
	})

	t.Run("retries transient 429 and 503 responses honoring Retry-After", func(t *testing.T) {
		t.Parallel()

		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := attempts.Add(1)
			switch n {
			case 1:
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"rate_limited"}`))
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"overloaded"}`))
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{
					"model": "gpt-4o",
					"choices": [{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"Done"}}],
					"usage": {"prompt_tokens": 40, "completion_tokens": 5, "total_tokens": 45}
				}`))
			}
		}))
		defer srv.Close()

		var recordedDelays []time.Duration
		client, err := NewClient(config.LLMConfig{
			Provider:    config.LLMProviderOpenAI,
			BaseURL:     srv.URL,
			APIKey:      config.Secret(testDummyAPIKey),
			Model:       "gpt-4o",
			TurnTimeout: 10 * time.Second,
		},
			WithHTTPClient(srv.Client()),
			WithMaxRetries(2),
			WithRetryBackoff(100*time.Millisecond, 2*time.Second),
			WithSleepFunc(func(_ context.Context, d time.Duration) error {
				recordedDelays = append(recordedDelays, d)
				return nil
			}),
		)
		if err != nil {
			t.Fatalf("NewClient() error: %v", err)
		}

		resp, err := client.Chat(t.Context(), ChatRequest{
			Messages: []Message{{Role: RoleUser, Content: "ping"}},
		})
		if err != nil {
			t.Fatalf("Chat() unexpected error: %v", err)
		}
		if resp.Content != "Done" || resp.Metrics.Retries != 2 {
			t.Fatalf("resp = %+v, want Content=Done Retries=2", resp)
		}
		if len(recordedDelays) != 2 || recordedDelays[0] != time.Second || recordedDelays[1] != 200*time.Millisecond {
			t.Fatalf("recordedDelays = %v, want [1s 200ms]", recordedDelays)
		}
	})

	t.Run("does not retry non-retryable 401 and never leaks APIKey or response body", func(t *testing.T) {
		t.Parallel()

		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			// Echo secret back in upstream error body to verify T-03 redaction.
			_, _ = w.Write([]byte("invalid key: " + testDummyAPIKey))
		}))
		defer srv.Close()

		client, err := NewClient(config.LLMConfig{
			Provider:    config.LLMProviderOpenAI,
			BaseURL:     srv.URL,
			APIKey:      config.Secret(testDummyAPIKey),
			Model:       "gpt-4o",
			TurnTimeout: 10 * time.Second,
		}, WithHTTPClient(srv.Client()), WithMaxRetries(3))
		if err != nil {
			t.Fatalf("NewClient() error: %v", err)
		}

		_, err = client.Chat(t.Context(), ChatRequest{
			Messages: []Message{{Role: RoleUser, Content: "ping"}},
		})
		if err == nil {
			t.Fatalf("Chat() = nil error, want ErrUpstreamStatus")
		}
		if !errors.Is(err, ErrUpstreamStatus) {
			t.Fatalf("errors.Is(%v, ErrUpstreamStatus) = false", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1 (no retries on 401)", attempts.Load())
		}
		if strings.Contains(err.Error(), testDummyAPIKey) {
			t.Fatalf("error leaked APIKey: %q", err.Error())
		}
		if !strings.Contains(err.Error(), "HTTP 401") {
			t.Fatalf("err.Error() = %q, want HTTP 401", err.Error())
		}
	})

	t.Run("aborts cleanly during retry backoff when ctx is canceled", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()

		client, err := NewClient(config.LLMConfig{
			Provider:    config.LLMProviderOpenAI,
			BaseURL:     srv.URL,
			APIKey:      config.Secret(testDummyAPIKey),
			Model:       "gpt-4o",
			TurnTimeout: 10 * time.Second,
		}, WithHTTPClient(srv.Client()), WithMaxRetries(3), WithRetryBackoff(5*time.Second, 30*time.Second))
		if err != nil {
			t.Fatalf("NewClient() error: %v", err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err = client.Chat(ctx, ChatRequest{
			Messages: []Message{{Role: RoleUser, Content: "ping"}},
		})
		elapsed := time.Since(start)

		if err == nil {
			t.Fatalf("Chat() = nil error, want cancellation error")
		}
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrTransport) {
			t.Fatalf("expected context.DeadlineExceeded + ErrTransport, got %v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("retry cancel took %s, want <= 500ms", elapsed)
		}
	})

	t.Run("handles empty choices and HTTP-date Retry-After", func(t *testing.T) {
		t.Parallel()

		fixedNow := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
		if got := parseRetryAfter(fixedNow.Add(3*time.Second).Format(http.TimeFormat), fixedNow); got != 3*time.Second {
			t.Fatalf("parseRetryAfter(HTTP-date) = %s, want 3s", got)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model":"gpt-4o","choices":[]}`))
		}))
		defer srv.Close()

		client, err := NewClient(config.LLMConfig{
			Provider:    config.LLMProviderOpenAI,
			BaseURL:     srv.URL,
			APIKey:      config.Secret(testDummyAPIKey),
			Model:       "gpt-4o",
			TurnTimeout: 5 * time.Second,
		}, WithHTTPClient(srv.Client()), WithClock(func() time.Time { return fixedNow }))
		if err != nil {
			t.Fatalf("NewClient() error: %v", err)
		}

		_, err = client.Chat(t.Context(), ChatRequest{
			Messages: []Message{
				{Role: RoleUser, Content: "Read a.go"},
				{
					Role: RoleAssistant,
					ToolCalls: []ToolCall{
						{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
					},
				},
				{Role: RoleTool, ToolCallID: "call_1", Content: "package a"},
			},
		})
		if !errors.Is(err, ErrTransport) || !strings.Contains(err.Error(), "empty choices") {
			t.Fatalf("expected empty choices ErrTransport, got %v", err)
		}
	})

	t.Run("fires ErrPromptTruncated when upstream prompt_tokens drops below ratio", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"model": "gpt-4o",
				"choices": [{"finish_reason":"stop","message":{"role":"assistant","content":"truncated"}}],
				"usage": {"prompt_tokens": 500, "completion_tokens": 10}
			}`))
		}))
		defer srv.Close()

		client, err := NewClient(config.LLMConfig{
			Provider:    config.LLMProviderOpenAI,
			BaseURL:     srv.URL,
			APIKey:      config.Secret(testDummyAPIKey),
			Model:       "gpt-4o",
			TurnTimeout: 5 * time.Second,
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient() error: %v", err)
		}

		resp, err := client.Chat(t.Context(), ChatRequest{
			Messages: []Message{{Role: RoleSystem, Content: strings.Repeat("func f() {}\n", 800)}},
		})
		if !errors.Is(err, ErrPromptTruncated) {
			t.Fatalf("expected ErrPromptTruncated, got %v", err)
		}
		if resp.Usage.PromptTokens != 500 || resp.Usage.TotalTokens != 510 {
			t.Fatalf("unexpected usage on truncated response: %+v", resp.Usage)
		}
	})

	t.Run("synthesizes fallback tool call IDs, serializes empty tool content, and validates replay IDs", func(t *testing.T) {
		t.Parallel()

		var turn atomic.Int32
		var turn2Raw map[string]any

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := turn.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_, _ = w.Write([]byte(`{
					"model": "qwen2.5-coder",
					"choices": [{
						"finish_reason": "stop",
						"message": {
							"role": "assistant",
							"content": "<tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"empty.txt\"}}</tool_call>"
						}
					}],
					"usage": {"prompt_tokens": 30, "completion_tokens": 15, "total_tokens": 45}
				}`))
				return
			}
			if err := json.NewDecoder(r.Body).Decode(&turn2Raw); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{
				"model": "qwen2.5-coder",
				"choices": [{"finish_reason":"stop","message":{"role":"assistant","content":"File is empty."}}],
				"usage": {"prompt_tokens": 50, "completion_tokens": 6, "total_tokens": 56}
			}`))
		}))
		defer srv.Close()

		client, err := NewClient(config.LLMConfig{
			Provider:    config.LLMProviderOpenAI,
			BaseURL:     srv.URL,
			APIKey:      config.Secret(testDummyAPIKey),
			Model:       "qwen2.5-coder",
			TurnTimeout: 5 * time.Second,
		}, WithHTTPClient(srv.Client()), WithMaxToolCallBytes(4096))
		if err != nil {
			t.Fatalf("NewClient() error: %v", err)
		}

		// Turn 1: fallback extraction synthesizes call_fallback_0.
		resp1, err := client.Chat(t.Context(), ChatRequest{
			Messages: []Message{{Role: RoleUser, Content: "Read empty.txt"}},
		})
		if err != nil {
			t.Fatalf("Turn 1 Chat() error: %v", err)
		}
		if resp1.ToolCallSource != ToolCallSourceXMLTag || len(resp1.ToolCalls) != 1 {
			t.Fatalf("unexpected Turn 1 tool calls: source=%s calls=%+v", resp1.ToolCallSource, resp1.ToolCalls)
		}
		if resp1.ToolCalls[0].ID != "call_fallback_0" {
			t.Fatalf("resp1.ToolCalls[0].ID = %q, want call_fallback_0", resp1.ToolCalls[0].ID)
		}

		// Turn 2: replay assistant tool call + empty RoleTool content ("").
		resp2, err := client.Chat(t.Context(), ChatRequest{
			Messages: []Message{
				{Role: RoleSystem, Content: ""},
				{Role: RoleUser, Content: ""},
				{Role: RoleAssistant, Content: "", ToolCalls: resp1.ToolCalls},
				{Role: RoleTool, ToolCallID: resp1.ToolCalls[0].ID, Content: ""},
			},
		})
		if err != nil {
			t.Fatalf("Turn 2 Chat() error: %v", err)
		}
		if resp2.Content != "File is empty." {
			t.Fatalf("resp2.Content = %q, want File is empty.", resp2.Content)
		}

		wireMsgs, ok := turn2Raw["messages"].([]any)
		if !ok || len(wireMsgs) != 4 {
			t.Fatalf("unexpected wire messages: %#v", turn2Raw["messages"])
		}
		for idx, item := range wireMsgs {
			msgMap, ok := item.(map[string]any)
			if !ok {
				t.Fatalf("message[%d] not an object: %#v", idx, item)
			}
			contentVal, exists := msgMap["content"]
			if !exists {
				t.Fatalf("message[%d] omitted mandatory \"content\" key: %#v", idx, msgMap)
			}
			if contentStr, ok := contentVal.(string); !ok || contentStr != "" {
				t.Fatalf("message[%d] content = %#v, want empty string", idx, contentVal)
			}
		}

		// Fail-fast validation when ID or ToolCallID is missing or contains NUL bytes.
		_, err = client.Chat(t.Context(), ChatRequest{
			Messages: []Message{
				{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "   ", Name: "read_file", Arguments: json.RawMessage(`{}`)}}},
			},
		})
		if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "tool_calls[0] requires non-empty id") {
			t.Fatalf("expected missing tool_calls[0].ID error, got %v", err)
		}

		_, err = client.Chat(t.Context(), ChatRequest{
			Messages: []Message{
				{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "bad\x00id", Name: "read_file", Arguments: json.RawMessage("  ")}}},
			},
		})
		if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "id must not contain NUL bytes") {
			t.Fatalf("expected NUL tool_calls[0].ID error, got %v", err)
		}

		_, err = client.Chat(t.Context(), ChatRequest{
			Messages: []Message{
				{Role: RoleTool, ToolCallID: "", Content: "out"},
			},
		})
		if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "requires non-empty tool_call_id") {
			t.Fatalf("expected missing tool_call_id error, got %v", err)
		}

		_, err = client.Chat(t.Context(), ChatRequest{
			Messages: []Message{
				{Role: RoleTool, ToolCallID: "bad\x00id", Content: "out"},
			},
		})
		if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "tool_call_id must not contain NUL bytes") {
			t.Fatalf("expected NUL tool_call_id error, got %v", err)
		}

		// Verify computeRetryDelay zero-base and max-cap branches.
		oc := &OpenAIClient{base: &baseClient{retryBaseDelay: 0, retryMaxDelay: time.Second}}
		if d := oc.computeRetryDelay(1, 0); d != 0 {
			t.Fatalf("computeRetryDelay(zero base) = %v, want 0", d)
		}
		ocCap := &OpenAIClient{base: &baseClient{retryBaseDelay: 600 * time.Millisecond, retryMaxDelay: time.Second}}
		if d := ocCap.computeRetryDelay(2, 0); d != time.Second {
			t.Fatalf("computeRetryDelay(capped) = %v, want 1s", d)
		}
	})
}

func TestParseRetryAfter(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name string
		raw  string
		want time.Duration
	}{
		{name: "empty header", raw: "   ", want: 0},
		{name: "zero seconds", raw: "0", want: 0},
		{name: "negative seconds", raw: "-10", want: 0},
		{name: "negative overflow int64", raw: "-99999999999999999999", want: 0},
		{name: "normal positive seconds", raw: "4", want: 4 * time.Second},
		{name: "max safe seconds", raw: "9223372036", want: time.Duration(9223372036) * time.Second},
		{name: "int64 duration overflow clamped safely", raw: "9223372037", want: time.Duration(math.MaxInt64)},
		{name: "uint64 wraparound attack clamped safely", raw: "18446744074", want: time.Duration(math.MaxInt64)},
		{name: "huge positive integer ErrRange clamped safely", raw: "99999999999999999999999", want: time.Duration(math.MaxInt64)},
		{name: "future HTTP-date", raw: fixedNow.Add(7 * time.Second).Format(http.TimeFormat), want: 7 * time.Second},
		{name: "past HTTP-date", raw: fixedNow.Add(-5 * time.Second).Format(http.TimeFormat), want: 0},
		{name: "malformed value", raw: "not-a-delay", want: 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := parseRetryAfter(tc.raw, fixedNow)
			if got != tc.want {
				t.Fatalf("parseRetryAfter(%q) = %v, want %v", tc.raw, got, tc.want)
			}
			if got < 0 {
				t.Fatalf("parseRetryAfter(%q) returned negative duration %v", tc.raw, got)
			}
		})
	}
}
