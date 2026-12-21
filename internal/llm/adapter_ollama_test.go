package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/HaroldHF/Graft/internal/config"
)

func TestOllamaClientChat(t *testing.T) {
	t.Parallel()

	t.Run("sends explicit options.num_ctx and parses native tool_calls", func(t *testing.T) {
		t.Parallel()

		var gotPath string
		var gotBody ollamaChatRequest

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"model": "qwen2.5-coder:14b",
				"message": {
					"role": "assistant",
					"content": "",
					"tool_calls": [
						{
							"id": "call_1",
							"function": {
								"name": "read_file",
								"arguments": {"path": "internal/config/config.go", "start_line": 1}
							}
						}
					]
				},
				"done": true,
				"done_reason": "stop",
				"load_duration": 150000000,
				"prompt_eval_count": 320,
				"prompt_eval_duration": 250000000,
				"eval_count": 24,
				"eval_duration": 400000000
			}`))
		}))
		defer srv.Close()

		client, err := NewClient(config.LLMConfig{
			Provider:    config.LLMProviderOllama,
			BaseURL:     srv.URL,
			Model:       "qwen2.5-coder:14b",
			NumCtx:      8192,
			TurnTimeout: 10 * time.Second,
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient() error: %v", err)
		}

		resp, err := client.Chat(t.Context(), ChatRequest{
			Messages: []Message{
				{Role: RoleSystem, Content: "You are Graft."},
				{Role: RoleUser, Content: "Inspect config.go"},
			},
			Tools: []ToolDefinition{
				{Name: "read_file", Description: "Read file", Parameters: json.RawMessage(`{"type":"object"}`)},
			},
			Temperature: new(0.0),
			MaxTokens:   512,
		})
		if err != nil {
			t.Fatalf("Chat() unexpected error: %v", err)
		}

		if gotPath != "/api/chat" {
			t.Fatalf("request path = %q, want /api/chat", gotPath)
		}
		if gotBody.Stream {
			t.Fatalf("stream = true, want false")
		}
		if gotBody.Options.NumCtx != 8192 {
			t.Fatalf("options.num_ctx = %d, want 8192", gotBody.Options.NumCtx)
		}
		if gotBody.Options.Temperature == nil || *gotBody.Options.Temperature != 0.0 {
			t.Fatalf("options.temperature = %v, want 0.0", gotBody.Options.Temperature)
		}
		if gotBody.Options.NumPredict != 512 {
			t.Fatalf("options.num_predict = %d, want 512", gotBody.Options.NumPredict)
		}
		if resp.ToolCallSource != ToolCallSourceNative {
			t.Fatalf("ToolCallSource = %q, want %q", resp.ToolCallSource, ToolCallSourceNative)
		}
		if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "read_file" {
			t.Fatalf("unexpected tool calls: %+v", resp.ToolCalls)
		}
		if string(resp.ToolCalls[0].Arguments) != `{"path":"internal/config/config.go","start_line":1}` {
			t.Fatalf("arguments = %s", string(resp.ToolCalls[0].Arguments))
		}
		if resp.Usage.PromptTokens != 320 || resp.Usage.CompletionTokens != 24 || resp.Usage.TotalTokens != 344 {
			t.Fatalf("unexpected usage: %+v", resp.Usage)
		}
		if resp.Metrics.LoadDuration != 150*time.Millisecond || resp.Metrics.PromptEvalDuration != 250*time.Millisecond || resp.Metrics.EvalDuration != 400*time.Millisecond {
			t.Fatalf("unexpected durations: %+v", resp.Metrics)
		}
	})

	t.Run("parses content-embedded fenced JSON with raw tab/newline sanitization", func(t *testing.T) {
		t.Parallel()

		// Simulate Spike-003 Qwen 14B emitting fenced JSON with unescaped raw \t and \n inside strings.
		rawContent := "```json\n{\"name\":\"search_replace\",\"arguments\":{\"path\":\"a.go\",\"search\":\"func f() {\n\treturn 1\n}\",\"replace\":\"func f() {\n\treturn 2\n}\"}}\n```"
		wireBody, err := json.Marshal(map[string]any{
			"model": "qwen2.5-coder:14b",
			"message": map[string]any{
				"role":    "assistant",
				"content": rawContent,
			},
			"done":              true,
			"done_reason":       "stop",
			"prompt_eval_count": 300,
			"eval_count":        45,
		})
		if err != nil {
			t.Fatalf("marshal fixture: %v", err)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(wireBody)
		}))
		defer srv.Close()

		client, err := NewClient(config.LLMConfig{
			Provider:    config.LLMProviderOllama,
			BaseURL:     srv.URL + "/api",
			Model:       "qwen2.5-coder:14b",
			NumCtx:      16384,
			TurnTimeout: 10 * time.Second,
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient() error: %v", err)
		}

		resp, err := client.Chat(t.Context(), ChatRequest{
			Messages: []Message{{Role: RoleUser, Content: "Patch a.go"}},
		})
		if err != nil {
			t.Fatalf("Chat() unexpected error: %v", err)
		}
		if resp.ToolCallSource != ToolCallSourceFencedJSON {
			t.Fatalf("ToolCallSource = %q, want %q", resp.ToolCallSource, ToolCallSourceFencedJSON)
		}
		if !resp.Sanitized {
			t.Fatalf("Sanitized = false, want true")
		}
		if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "search_replace" {
			t.Fatalf("unexpected tool calls: %+v", resp.ToolCalls)
		}
	})

	t.Run("fires ErrPromptTruncated on Spike-003 silent truncation (7312 -> 2050)", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"model": "qwen2.5-coder:7b",
				"message": {"role": "assistant", "content": "NOT_FOUND"},
				"done": true,
				"done_reason": "stop",
				"prompt_eval_count": 2050,
				"eval_count": 4
			}`))
		}))
		defer srv.Close()

		client, err := NewClient(config.LLMConfig{
			Provider:    config.LLMProviderOllama,
			BaseURL:     srv.URL,
			Model:       "qwen2.5-coder:7b",
			NumCtx:      8192,
			TurnTimeout: 10 * time.Second,
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient() error: %v", err)
		}

		// ~29,232 bytes -> ~7,312 estimated prompt tokens.
		bigPrompt := strings.Repeat("func canary() {}\n", 1720)
		resp, err := client.Chat(t.Context(), ChatRequest{
			Messages: []Message{{Role: RoleSystem, Content: bigPrompt}},
		})
		if err == nil {
			t.Fatalf("Chat() = nil error, want ErrPromptTruncated")
		}
		if !errors.Is(err, ErrPromptTruncated) {
			t.Fatalf("errors.Is(%v, ErrPromptTruncated) = false", err)
		}
		truncErr, ok := errors.AsType[*TruncationError](err)
		if !ok {
			t.Fatalf("expected *TruncationError, got %T", err)
		}
		if truncErr.ReportedTokens != 2050 || truncErr.EstimatedTokens < 7000 {
			t.Fatalf("unexpected truncation diagnostics: %+v", truncErr)
		}
		// Telemetry should still be populated on resp even when truncation fires.
		if resp.Usage.PromptTokens != 2050 || resp.Usage.EstimatedPromptTokens < 7000 {
			t.Fatalf("expected usage preserved on resp, got %+v", resp.Usage)
		}
	})

	t.Run("rejects concatenated multi-JSON in content with ErrConcatenatedJSON", func(t *testing.T) {
		t.Parallel()

		concat := `{"name":"read_file","arguments":{"path":"a.go"}}` + "\n" + `{"name":"read_file","arguments":{"path":"b.go"}}`
		wireBody, _ := json.Marshal(map[string]any{
			"model":             "qwen2.5-coder:7b",
			"message":           map[string]any{"role": "assistant", "content": concat},
			"done":              true,
			"prompt_eval_count": 120,
			"eval_count":        30,
		})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(wireBody)
		}))
		defer srv.Close()

		client, err := NewClient(config.LLMConfig{
			Provider:    config.LLMProviderOllama,
			BaseURL:     srv.URL,
			Model:       "qwen2.5-coder:7b",
			NumCtx:      8192,
			TurnTimeout: 10 * time.Second,
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient() error: %v", err)
		}

		resp, err := client.Chat(t.Context(), ChatRequest{
			Messages: []Message{{Role: RoleUser, Content: "Read files"}},
		})
		if err == nil {
			t.Fatalf("Chat() = nil error, want ErrConcatenatedJSON")
		}
		if !errors.Is(err, ErrConcatenatedJSON) || !errors.Is(err, ErrToolCallParse) {
			t.Fatalf("expected ErrConcatenatedJSON & ErrToolCallParse, got %v", err)
		}
		if resp.Usage.PromptTokens != 120 {
			t.Fatalf("expected Usage preserved on parse failure, got %+v", resp.Usage)
		}
	})

	t.Run("aborts stalled Ollama stream cleanly on per-turn timeout within 500ms", func(t *testing.T) {
		t.Parallel()

		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		client, err := NewClient(config.LLMConfig{
			Provider:    config.LLMProviderOllama,
			BaseURL:     srv.URL,
			Model:       "qwen2.5-coder:14b",
			NumCtx:      8192,
			TurnTimeout: 120 * time.Millisecond,
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient() error: %v", err)
		}

		start := time.Now()
		_, err = client.Chat(t.Context(), ChatRequest{
			Messages: []Message{{Role: RoleUser, Content: "hello"}},
		})
		elapsed := time.Since(start)

		if err == nil {
			t.Fatalf("Chat() = nil error, want timeout error")
		}
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrTransport) {
			t.Fatalf("expected context.DeadlineExceeded + ErrTransport, got %v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("cancellation took %s, want <= 500ms", elapsed)
		}
	})

	t.Run("sends assistant tool history and handles upstream HTTP 500", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req ollamaChatRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad", http.StatusBadRequest)
				return
			}
			if len(req.Messages) != 3 || len(req.Messages[1].ToolCalls) != 1 {
				http.Error(w, "missing history", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"runner crash"}`))
		}))
		defer srv.Close()

		client, err := NewClient(config.LLMConfig{
			Provider:    config.LLMProviderOllama,
			BaseURL:     srv.URL,
			Model:       "qwen2.5-coder:14b",
			NumCtx:      8192,
			TurnTimeout: 5 * time.Second,
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient() error: %v", err)
		}

		_, err = client.Chat(t.Context(), ChatRequest{
			Messages: []Message{
				{Role: RoleUser, Content: "Read main.go"},
				{
					Role: RoleAssistant,
					ToolCalls: []ToolCall{
						{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":"main.go"}`)},
					},
				},
				{Role: RoleTool, ToolName: "read_file", Content: "package main"},
			},
		})
		if !errors.Is(err, ErrUpstreamStatus) || !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatalf("expected StatusError HTTP 500, got %v", err)
		}
	})

	t.Run("preserves empty content field on system, user, and tool messages and trims whitespace arguments", func(t *testing.T) {
		t.Parallel()

		var rawWire map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := json.NewDecoder(r.Body).Decode(&rawWire); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model":"qwen2.5-coder:14b","message":{"role":"assistant","content":"Empty file noted."},"done":true,"done_reason":"stop","prompt_eval_count":30,"eval_count":5}`))
		}))
		defer srv.Close()

		client, err := NewClient(config.LLMConfig{
			Provider:    config.LLMProviderOllama,
			BaseURL:     srv.URL,
			APIKey:      config.Secret("dummy-ollama-key-0001"),
			Model:       "qwen2.5-coder:14b",
			NumCtx:      8192,
			TurnTimeout: 5 * time.Second,
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient() error: %v", err)
		}

		resp, err := client.Chat(t.Context(), ChatRequest{
			Model:  "qwen2.5-coder:7b",
			NumCtx: 4096,
			Messages: []Message{
				{Role: RoleSystem, Content: ""},
				{Role: RoleUser, Content: ""},
				{
					Role: RoleAssistant,
					ToolCalls: []ToolCall{
						{ID: "call_1", Name: "read_file", Arguments: json.RawMessage("   \t\n ")},
					},
				},
				{Role: RoleTool, ToolName: "read_file", Content: ""},
			},
			Tools: []ToolDefinition{{Name: "read_file"}},
		})
		if err != nil {
			t.Fatalf("Chat() unexpected error: %v", err)
		}
		if resp.Content != "Empty file noted." {
			t.Fatalf("resp.Content = %q, want Empty file noted.", resp.Content)
		}

		wireMsgs, ok := rawWire["messages"].([]any)
		if !ok || len(wireMsgs) != 4 {
			t.Fatalf("unexpected wire messages: %#v", rawWire["messages"])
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
	})

	t.Run("rejects incomplete response when done is false", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model":"qwen2.5-coder:14b","message":{"role":"assistant","content":"partial"},"done":false}`))
		}))
		defer srv.Close()

		client, err := NewClient(config.LLMConfig{
			Provider:    config.LLMProviderOllama,
			BaseURL:     srv.URL,
			Model:       "qwen2.5-coder:14b",
			NumCtx:      8192,
			TurnTimeout: 5 * time.Second,
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient() error: %v", err)
		}

		_, err = client.Chat(t.Context(), ChatRequest{
			Messages: []Message{{Role: RoleUser, Content: "hello"}},
		})
		if !errors.Is(err, ErrTransport) || !strings.Contains(err.Error(), "incomplete response (done=false)") {
			t.Fatalf("expected incomplete response ErrTransport, got %v", err)
		}
	})
}

func TestOllamaClientPreflight(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		psBody         string
		statusCode     int
		wantLoaded     bool
		wantActiveCtx  int
		wantSubdivided bool
		wantWarnLog    bool
		wantErr        bool
		wantErrSubstr  string
	}{
		{
			name: "loaded model matches expected num_ctx",
			psBody: `{"models":[
				{"name":"qwen2.5-coder:14b","model":"qwen2.5-coder:14b","size":10812345678,"size_vram":6367123456,"context_length":8192}
			]}`,
			statusCode:     http.StatusOK,
			wantLoaded:     true,
			wantActiveCtx:  8192,
			wantSubdivided: false,
			wantWarnLog:    false,
		},
		{
			name: "detects slot subdivision and logs warning when active context_length < num_ctx",
			psBody: `{"models":[
				{"name":"qwen2.5-coder:14b","model":"qwen2.5-coder:14b","size":10812345678,"size_vram":6367123456,"context_length":4096}
			]}`,
			statusCode:     http.StatusOK,
			wantLoaded:     true,
			wantActiveCtx:  4096,
			wantSubdivided: true,
			wantWarnLog:    true,
		},
		{
			name:           "cold model not yet loaded returns ModelLoaded=false cleanly",
			psBody:         `{"models":[]}`,
			statusCode:     http.StatusOK,
			wantLoaded:     false,
			wantActiveCtx:  0,
			wantSubdivided: false,
			wantWarnLog:    false,
		},
		{
			name:          "non-200 status returns StatusError",
			psBody:        `{"error":"unavailable"}`,
			statusCode:    http.StatusServiceUnavailable,
			wantErr:       true,
			wantErrSubstr: "HTTP 503",
		},
		{
			name:          "malformed JSON from /api/ps returns ErrTransport",
			psBody:        `{invalid`,
			statusCode:    http.StatusOK,
			wantErr:       true,
			wantErrSubstr: "malformed /api/ps JSON",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/ps" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.psBody))
			}))
			defer srv.Close()

			var logBuf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

			rawClient, err := NewClient(config.LLMConfig{
				Provider:    config.LLMProviderOllama,
				BaseURL:     srv.URL,
				APIKey:      config.Secret("dummy-ollama-key-0001"),
				Model:       "qwen2.5-coder:14b",
				NumCtx:      8192,
				TurnTimeout: 5 * time.Second,
			}, WithHTTPClient(srv.Client()), WithLogger(logger))
			if err != nil {
				t.Fatalf("NewClient() error: %v", err)
			}

			checker, ok := rawClient.(PreflightChecker)
			if !ok {
				t.Fatalf("OllamaClient does not implement PreflightChecker")
			}

			res, err := checker.Preflight(t.Context())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Preflight() = nil error, want %q", tc.wantErrSubstr)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("err.Error() = %q, want substring %q", err.Error(), tc.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Preflight() unexpected error: %v", err)
			}
			if res.ModelLoaded != tc.wantLoaded || res.ActiveContextLength != tc.wantActiveCtx || res.SlotSubdivided != tc.wantSubdivided {
				t.Fatalf("Preflight() = %+v, want loaded=%v ctx=%d subdivided=%v",
					res, tc.wantLoaded, tc.wantActiveCtx, tc.wantSubdivided)
			}
			hasWarn := strings.Contains(logBuf.String(), "slot subdivision")
			if hasWarn != tc.wantWarnLog {
				t.Fatalf("warn log present = %v, want %v (logs: %s)", hasWarn, tc.wantWarnLog, logBuf.String())
			}
		})
	}
}

func TestNormalizeOllamaModelTag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input string
		want  string
	}{
		{input: "", want: ""},
		{input: "   ", want: ""},
		{input: "qwen2.5-coder", want: "qwen2.5-coder:latest"},
		{input: "qwen2.5-coder:14b", want: "qwen2.5-coder:14b"},
		{input: "library/qwen2.5-coder", want: "library/qwen2.5-coder:latest"},
		{input: "localhost:5000/qwen2.5-coder", want: "localhost:5000/qwen2.5-coder:latest"},
		{input: "localhost:5000/qwen2.5-coder:14b", want: "localhost:5000/qwen2.5-coder:14b"},
	}

	for _, tc := range tests {
		if got := normalizeOllamaModelTag(tc.input); got != tc.want {
			t.Errorf("normalizeOllamaModelTag(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}

	if !ollamaModelMatches("localhost:5000/qwen2.5-coder", "localhost:5000/qwen2.5-coder:latest") {
		t.Fatalf("expected registry host with port to match :latest tag")
	}

	oc := &OllamaClient{base: &baseClient{provider: config.LLMProviderOllama}}
	var nilCtx context.Context
	if _, err := oc.Preflight(nilCtx); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("Preflight(nil) = %v, want ErrInvalidRequest", err)
	}
}
