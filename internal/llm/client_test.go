package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/HaroldHF/Graft/internal/config"
)

func TestNewClientValidation(t *testing.T) {
	t.Parallel()

	validOllama := config.LLMConfig{
		Provider: config.LLMProviderOllama,
		BaseURL:  "http://localhost:11434",
		Model:    "qwen2.5-coder:14b",
		NumCtx:   8192,
	}

	tests := []struct {
		name          string
		cfg           config.LLMConfig
		opts          []Option
		wantErrSubstr string
	}{
		{
			name: "unsupported provider rejected",
			cfg: config.LLMConfig{
				Provider: "anthropic",
				BaseURL:  "https://api.example.com",
				Model:    "claude",
			},
			wantErrSubstr: "unsupported provider",
		},
		{
			name: "empty base URL rejected",
			cfg: config.LLMConfig{
				Provider: config.LLMProviderOllama,
				BaseURL:  "",
				Model:    "qwen2.5-coder:14b",
			},
			wantErrSubstr: "base_url is required",
		},
		{
			name: "whitespace or control byte in base URL rejected",
			cfg: config.LLMConfig{
				Provider: config.LLMProviderOllama,
				BaseURL:  "http://localhost:11434/api\n",
				Model:    "qwen2.5-coder:14b",
			},
			wantErrSubstr: "must not contain whitespace, control, or non-ASCII",
		},
		{
			name: "raw fragment in base URL rejected",
			cfg: config.LLMConfig{
				Provider: config.LLMProviderOllama,
				BaseURL:  "http://localhost:11434#",
				Model:    "qwen2.5-coder:14b",
			},
			wantErrSubstr: "must not contain a fragment",
		},
		{
			name: "trailing question mark ForceQuery in base URL rejected",
			cfg: config.LLMConfig{
				Provider: config.LLMProviderOllama,
				BaseURL:  "http://localhost:11434?",
				Model:    "qwen2.5-coder:14b",
			},
			wantErrSubstr: "must not contain query parameters",
		},
		{
			name: "embedded credentials in base URL rejected without echoing credentials",
			cfg: config.LLMConfig{
				Provider: config.LLMProviderOllama,
				BaseURL:  "http://user:dummy-url-secret@localhost:11434",
				Model:    "qwen2.5-coder:14b",
				NumCtx:   8192,
			},
			wantErrSubstr: "must not contain embedded credentials",
		},
		{
			name: "query string in base URL rejected",
			cfg: config.LLMConfig{
				Provider: config.LLMProviderOllama,
				BaseURL:  "http://localhost:11434?api_key=dummy-query-secret",
				Model:    "qwen2.5-coder:14b",
				NumCtx:   8192,
			},
			wantErrSubstr: "must not contain query parameters",
		},
		{
			name: "at-sign in base URL path rejected",
			cfg: config.LLMConfig{
				Provider: config.LLMProviderOllama,
				BaseURL:  "http://localhost:11434/v1/@tenant",
				Model:    "qwen2.5-coder:14b",
			},
			wantErrSubstr: "must not contain '@'",
		},
		{
			name: "dot-dot path segment in base URL rejected",
			cfg: config.LLMConfig{
				Provider: config.LLMProviderOllama,
				BaseURL:  "http://localhost:11434/v1/../admin",
				Model:    "qwen2.5-coder:14b",
			},
			wantErrSubstr: "path must not contain dot segments",
		},
		{
			name: "percent-encoded dot segment in base URL rejected",
			cfg: config.LLMConfig{
				Provider: config.LLMProviderOllama,
				BaseURL:  "http://localhost:11434/%2e/v1",
				Model:    "qwen2.5-coder:14b",
			},
			wantErrSubstr: "path must not contain dot segments",
		},
		{
			name: "empty trailing colon port in base URL rejected",
			cfg: config.LLMConfig{
				Provider: config.LLMProviderOllama,
				BaseURL:  "http://localhost:",
				Model:    "qwen2.5-coder:14b",
			},
			wantErrSubstr: "has empty port",
		},
		{
			name: "out-of-range TCP port in base URL rejected",
			cfg: config.LLMConfig{
				Provider: config.LLMProviderOllama,
				BaseURL:  "http://localhost:70000",
				Model:    "qwen2.5-coder:14b",
			},
			wantErrSubstr: "port must be between 1 and 65535",
		},
		{
			name: "non-http scheme in base URL rejected",
			cfg: config.LLMConfig{
				Provider: config.LLMProviderOllama,
				BaseURL:  "ftp://localhost:11434",
				Model:    "qwen2.5-coder:14b",
			},
			wantErrSubstr: "must use http:// or https:// scheme",
		},
		{
			name: "ollama num_ctx below minimum rejected",
			cfg: config.LLMConfig{
				Provider: config.LLMProviderOllama,
				BaseURL:  "http://localhost:11434",
				Model:    "qwen2.5-coder:14b",
				NumCtx:   2048,
			},
			wantErrSubstr: "ollama num_ctx must be between 4096 and 16384",
		},
		{
			name: "ollama num_ctx above default max rejected",
			cfg: config.LLMConfig{
				Provider: config.LLMProviderOllama,
				BaseURL:  "http://localhost:11434",
				Model:    "qwen2.5-coder:14b",
				NumCtx:   32768,
			},
			wantErrSubstr: "ollama num_ctx must be between 4096 and 16384",
		},
		{
			name: "openai missing api_key rejected",
			cfg: config.LLMConfig{
				Provider: config.LLMProviderOpenAI,
				BaseURL:  "https://api.openai.com/v1",
				Model:    "gpt-4o",
			},
			wantErrSubstr: "api_key is required for openai",
		},
		{
			name: "openai negative num_ctx rejected",
			cfg: config.LLMConfig{
				Provider: config.LLMProviderOpenAI,
				BaseURL:  "https://api.openai.com/v1",
				APIKey:   config.Secret("dummy-openai-key-0001"),
				Model:    "gpt-4o",
				NumCtx:   -1,
			},
			wantErrSubstr: "num_ctx must be >= 0",
		},
		{
			name: "missing model rejected",
			cfg: config.LLMConfig{
				Provider: config.LLMProviderOllama,
				BaseURL:  "http://localhost:11434",
				NumCtx:   8192,
			},
			wantErrSubstr: "model is required",
		},
		{
			name: "negative turn timeout rejected",
			cfg: config.LLMConfig{
				Provider:    config.LLMProviderOllama,
				BaseURL:     "http://localhost:11434",
				Model:       "qwen2.5-coder:14b",
				NumCtx:      8192,
				TurnTimeout: -time.Second,
			},
			wantErrSubstr: "turn_timeout must be > 0",
		},
		{
			name:          "nil http client option rejected",
			cfg:           validOllama,
			opts:          []Option{WithHTTPClient(nil)},
			wantErrSubstr: "http client must not be nil",
		},
		{
			name:          "max ollama num_ctx below MinNumCtx rejected",
			cfg:           validOllama,
			opts:          []Option{WithMaxOllamaNumCtx(2048)},
			wantErrSubstr: "max ollama num_ctx must be >= 4096",
		},
		{
			name:          "negative truncation min tokens rejected",
			cfg:           validOllama,
			opts:          []Option{WithTruncationAudit(-1, 0.65)},
			wantErrSubstr: "truncation min tokens must be >= 0",
		},
		{
			name:          "invalid truncation ratio NaN rejected",
			cfg:           validOllama,
			opts:          []Option{WithTruncationAudit(256, math.NaN())},
			wantErrSubstr: "truncation min ratio must be in (0, 1]",
		},
		{
			name:          "negative max retries rejected",
			cfg:           validOllama,
			opts:          []Option{WithMaxRetries(-1)},
			wantErrSubstr: "max retries must be >= 0",
		},
		{
			name:          "inverted retry backoff rejected",
			cfg:           validOllama,
			opts:          []Option{WithRetryBackoff(2*time.Second, time.Second)},
			wantErrSubstr: "invalid retry backoff range",
		},
		{
			name:          "zero max response bytes rejected",
			cfg:           validOllama,
			opts:          []Option{WithMaxResponseBytes(0)},
			wantErrSubstr: "max response bytes must be > 0",
		},
		{
			name:          "math.MaxInt64 max response bytes rejected to prevent LimitReader overflow",
			cfg:           validOllama,
			opts:          []Option{WithMaxResponseBytes(math.MaxInt64)},
			wantErrSubstr: "max response bytes must be > 0 and <",
		},
		{
			name:          "non-positive max tool call bytes rejected",
			cfg:           validOllama,
			opts:          []Option{WithMaxToolCallBytes(0)},
			wantErrSubstr: "max tool call bytes must be > 0",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, err := NewClient(tc.cfg, tc.opts...)
			if err == nil {
				t.Fatalf("NewClient() = %v, nil error; want substring %q", client, tc.wantErrSubstr)
			}
			if !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("errors.Is(%v, ErrInvalidConfig) = false", err)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("err.Error() = %q, want substring %q", err.Error(), tc.wantErrSubstr)
			}
			for _, forbidden := range []string{"dummy-url-secret", "dummy-query-secret"} {
				if strings.Contains(err.Error(), forbidden) {
					t.Fatalf("error leaked secret %q: %q", forbidden, err.Error())
				}
			}
		})
	}

	t.Run("accepts WithMaxOllamaNumCtx override and clears RawPath in endpointURL", func(t *testing.T) {
		t.Parallel()
		c, err := NewClient(config.LLMConfig{
			Provider: config.LLMProviderOllama,
			BaseURL:  "http://localhost:11434/proxy%20path/api",
			Model:    "qwen2.5-coder:14b",
			NumCtx:   32768,
		}, WithMaxOllamaNumCtx(32768))
		if err != nil {
			t.Fatalf("NewClient() unexpected error: %v", err)
		}
		oc, ok := c.(*OllamaClient)
		if !ok {
			t.Fatalf("expected *OllamaClient, got %T", c)
		}
		gotEndpoint := oc.base.endpointURL("/api/chat", "/api")
		if gotEndpoint != "http://localhost:11434/proxy%20path/api/chat" {
			t.Fatalf("endpointURL() = %q, want http://localhost:11434/proxy%%20path/api/chat", gotEndpoint)
		}
	})
}

func TestClientSecretNonLeakage(t *testing.T) {
	t.Parallel()

	openAISecret := "dummy-openai-key-0001"
	ollamaSecret := "dummy-ollama-key-0001"

	rawOpenAI, err := NewClient(config.LLMConfig{
		Provider:    config.LLMProviderOpenAI,
		BaseURL:     "https://api.openai.com/v1",
		APIKey:      config.Secret(openAISecret),
		Model:       "gpt-4o",
		TurnTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewClient(openai) error: %v", err)
	}
	openAIPtr, ok := rawOpenAI.(*OpenAIClient)
	if !ok {
		t.Fatalf("expected *OpenAIClient, got %T", rawOpenAI)
	}

	rawOllama, err := NewClient(config.LLMConfig{
		Provider:    config.LLMProviderOllama,
		BaseURL:     "http://localhost:11434",
		APIKey:      config.Secret(ollamaSecret),
		Model:       "qwen2.5-coder:14b",
		TurnTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewClient(ollama) error: %v", err)
	}
	ollamaPtr, ok := rawOllama.(*OllamaClient)
	if !ok {
		t.Fatalf("expected *OllamaClient, got %T", rawOllama)
	}

	var nilOpenAI *OpenAIClient
	var nilOllama *OllamaClient
	var nilBase *baseClient

	subjects := []struct {
		name  string
		value any
	}{
		{name: "openai_ptr", value: openAIPtr},
		{name: "openai_deref_value", value: *openAIPtr},
		{name: "openai_typed_nil", value: nilOpenAI},
		{name: "openai_zero_ptr", value: &OpenAIClient{}},
		{name: "openai_zero_val", value: OpenAIClient{}},
		{name: "ollama_ptr", value: ollamaPtr},
		{name: "ollama_deref_value", value: *ollamaPtr},
		{name: "ollama_typed_nil", value: nilOllama},
		{name: "ollama_zero_ptr", value: &OllamaClient{}},
		{name: "ollama_zero_val", value: OllamaClient{}},
		{name: "base_nil_ptr", value: nilBase},
	}

	for _, subj := range subjects {
		t.Run(subj.name, func(t *testing.T) {
			t.Parallel()

			var jsonLogBuf, textLogBuf bytes.Buffer
			slog.New(slog.NewJSONHandler(&jsonLogBuf, nil)).Info("llm_client", "client", subj.value)
			slog.New(slog.NewTextHandler(&textLogBuf, nil)).Info("llm_client", "client", subj.value)
			marshaled, marshalErr := json.Marshal(subj.value)
			if marshalErr != nil {
				t.Fatalf("json.Marshal(%s) unexpected error: %v", subj.name, marshalErr)
			}

			outputs := map[string]string{
				"%v":           fmt.Sprintf("%v", subj.value),
				"%+v":          fmt.Sprintf("%+v", subj.value),
				"%#v":          fmt.Sprintf("%#v", subj.value),
				"slog_json":    jsonLogBuf.String(),
				"slog_text":    textLogBuf.String(),
				"json.Marshal": string(marshaled),
			}

			for label, out := range outputs {
				for _, secret := range []string{openAISecret, ollamaSecret} {
					if strings.Contains(out, secret) {
						t.Errorf("%s (%s) leaked secret: %q", subj.name, label, out)
					}
				}
			}
		})
	}

	if got := nilBase.GoString(); got != "llmClient<nil>" {
		t.Fatalf("nilBase.GoString() = %q, want llmClient<nil>", got)
	}
	if b, err := nilOpenAI.MarshalText(); err != nil || string(b) != "llmClient<nil>" {
		t.Fatalf("nilOpenAI.MarshalText() = (%q, %v), want (llmClient<nil>, nil)", string(b), err)
	}
	if b, err := nilOllama.MarshalText(); err != nil || string(b) != "llmClient<nil>" {
		t.Fatalf("nilOllama.MarshalText() = (%q, %v), want (llmClient<nil>, nil)", string(b), err)
	}

	t.Run("nil and zero-value client methods fail closed without panic", func(t *testing.T) {
		t.Parallel()
		req := ChatRequest{Messages: []Message{{Role: RoleUser, Content: "hi"}}}

		for _, c := range []*OllamaClient{nilOllama, {}} {
			if _, err := c.Chat(t.Context(), req); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("OllamaClient.Chat() err = %v, want ErrInvalidConfig", err)
			}
			if _, err := c.Preflight(t.Context()); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("OllamaClient.Preflight() err = %v, want ErrInvalidConfig", err)
			}
		}
		for _, c := range []*OpenAIClient{nilOpenAI, {}} {
			if _, err := c.Chat(t.Context(), req); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("OpenAIClient.Chat() err = %v, want ErrInvalidConfig", err)
			}
		}
	})
}

func TestCheckRedirectBlocksAuthorizationLeak(t *testing.T) {
	t.Parallel()

	secret := "dummy-openai-key-0001"
	var redirectHits atomic.Int32
	var leakedAuth atomic.Value

	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHits.Add(1)
		leakedAuth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(redirectTarget.Close)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTarget.URL+"/captured", http.StatusFound)
	}))
	t.Cleanup(upstream.Close)

	t.Run("default HTTP client blocks redirects", func(t *testing.T) {
		t.Parallel()
		client, err := NewClient(config.LLMConfig{
			Provider:    config.LLMProviderOpenAI,
			BaseURL:     upstream.URL,
			APIKey:      config.Secret(secret),
			Model:       "gpt-4o",
			TurnTimeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewClient() error: %v", err)
		}

		_, err = client.Chat(t.Context(), ChatRequest{
			Messages: []Message{{Role: RoleUser, Content: "ping"}},
		})
		if !errors.Is(err, ErrUpstreamStatus) || !strings.Contains(err.Error(), "HTTP 302") {
			t.Fatalf("expected StatusError HTTP 302, got %v", err)
		}
		if redirectHits.Load() != 0 {
			t.Fatalf("redirect target was hit %d times (leaked auth=%v)", redirectHits.Load(), leakedAuth.Load())
		}
	})

	t.Run("injected WithHTTPClient shallow-copies and blocks redirects without mutating caller client", func(t *testing.T) {
		t.Parallel()
		callerClient := &http.Client{}
		client, err := NewClient(config.LLMConfig{
			Provider:    config.LLMProviderOllama,
			BaseURL:     upstream.URL,
			APIKey:      config.Secret(secret),
			Model:       "qwen2.5-coder:14b",
			NumCtx:      8192,
			TurnTimeout: 5 * time.Second,
		}, WithHTTPClient(callerClient))
		if err != nil {
			t.Fatalf("NewClient() error: %v", err)
		}
		if callerClient.CheckRedirect != nil {
			t.Fatalf("caller http.Client CheckRedirect was mutated")
		}

		_, err = client.Chat(t.Context(), ChatRequest{
			Messages: []Message{{Role: RoleUser, Content: "ping"}},
		})
		if !errors.Is(err, ErrUpstreamStatus) || !strings.Contains(err.Error(), "HTTP 302") {
			t.Fatalf("expected StatusError HTTP 302, got %v", err)
		}
		if redirectHits.Load() != 0 {
			t.Fatalf("redirect target was hit %d times (leaked auth=%v)", redirectHits.Load(), leakedAuth.Load())
		}
	})
}

type fakeTimeoutNetError struct {
	msg     string
	timeout bool
}

func (e fakeTimeoutNetError) Error() string   { return e.msg }
func (e fakeTimeoutNetError) Timeout() bool   { return e.timeout }
func (e fakeTimeoutNetError) Temporary() bool { return e.timeout }

func TestErrorsAndSanitizeTransportErr(t *testing.T) {
	t.Parallel()

	secret := "dummy-url-key-0001"
	if got := sanitizeTransportErr(config.LLMProviderOpenAI, nil); got != nil {
		t.Fatalf("sanitizeTransportErr(nil) = %v, want nil", got)
	}

	cases := []struct {
		name           string
		in             error
		wantSentinelIs error
		wantSubstr     string
	}{
		{
			name:           "context canceled preserved",
			in:             fmt.Errorf("aborted: %w", context.Canceled),
			wantSentinelIs: context.Canceled,
			wantSubstr:     "request canceled",
		},
		{
			name:           "context deadline exceeded preserved",
			in:             fmt.Errorf("expired: %w", context.DeadlineExceeded),
			wantSentinelIs: context.DeadlineExceeded,
			wantSubstr:     "request timed out",
		},
		{
			name: "url.Error timeout redacts URL and embedded secret",
			in: &url.Error{
				Op:  "Post",
				URL: "https://user:" + secret + "@api.example.com/v1/chat/completions",
				Err: fakeTimeoutNetError{msg: "i/o timeout " + secret, timeout: true},
			},
			wantSentinelIs: ErrTransport,
			wantSubstr:     "transport timed out",
		},
		{
			name: "url.Error non-timeout redacts URL and embedded secret",
			in: &url.Error{
				Op:  "Post",
				URL: "https://user:" + secret + "@api.example.com/v1/chat/completions",
				Err: errors.New("connection refused " + secret),
			},
			wantSentinelIs: ErrTransport,
			wantSubstr:     "transport request failed",
		},
		{
			name:           "net.Error timeout sanitized",
			in:             fakeTimeoutNetError{msg: "dial timeout " + secret, timeout: true},
			wantSentinelIs: ErrTransport,
			wantSubstr:     "transport timed out",
		},
		{
			name:           "net.Error non-timeout sanitized",
			in:             fakeTimeoutNetError{msg: "reset " + secret, timeout: false},
			wantSentinelIs: ErrTransport,
			wantSubstr:     "transport request failed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := sanitizeTransportErr(config.LLMProviderOpenAI, tc.in)
			if !errors.Is(got, ErrTransport) || !errors.Is(got, tc.wantSentinelIs) {
				t.Fatalf("errors.Is mismatch on %v", got)
			}
			if !strings.Contains(got.Error(), tc.wantSubstr) {
				t.Fatalf("got.Error() = %q, want substring %q", got.Error(), tc.wantSubstr)
			}
			if strings.Contains(got.Error(), secret) || strings.Contains(got.Error(), "api.example.com") {
				t.Fatalf("sanitized error leaked sensitive details: %q", got.Error())
			}
		})
	}

	t.Run("typed error nil receivers are safe", func(t *testing.T) {
		t.Parallel()
		var te *TruncationError
		if te.Error() != ErrPromptTruncated.Error() || !errors.Is(te, ErrPromptTruncated) {
			t.Fatalf("unexpected nil TruncationError behavior: %q", te.Error())
		}
		var pe *ParseError
		if pe.Error() != ErrToolCallParse.Error() || pe.Unwrap() != nil {
			t.Fatalf("unexpected nil ParseError behavior: %q", pe.Error())
		}
		noSourcePE := &ParseError{Reason: "bad json"}
		if !strings.Contains(noSourcePE.Error(), "bad json") || !errors.Is(noSourcePE, ErrToolCallParse) {
			t.Fatalf("unexpected ParseError formatting: %q", noSourcePE.Error())
		}
		var se *StatusError
		if se.Error() != ErrUpstreamStatus.Error() || !errors.Is(se, ErrUpstreamStatus) {
			t.Fatalf("unexpected nil StatusError behavior: %q", se.Error())
		}
	})
}

func TestClientRequestValidationAndResponseCap(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(strings.Repeat("x", 2048)))
	}))
	t.Cleanup(srv.Close)

	client, err := NewClient(config.LLMConfig{
		Provider:    config.LLMProviderOllama,
		BaseURL:     srv.URL,
		Model:       "qwen2.5-coder:14b",
		NumCtx:      8192,
		TurnTimeout: 5 * time.Second,
	}, WithHTTPClient(srv.Client()), WithMaxResponseBytes(512))
	if err != nil {
		t.Fatalf("NewClient() error: %v", err)
	}

	t.Run("rejects nil context", func(t *testing.T) {
		t.Parallel()
		var nilCtx context.Context
		_, err := client.Chat(nilCtx, ChatRequest{
			Messages: []Message{{Role: RoleUser, Content: "hi"}},
		})
		if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "context is required") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("rejects empty messages", func(t *testing.T) {
		t.Parallel()
		_, err := client.Chat(t.Context(), ChatRequest{})
		if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "at least one message") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("rejects NUL byte in message content", func(t *testing.T) {
		t.Parallel()
		_, err := client.Chat(t.Context(), ChatRequest{
			Messages: []Message{{Role: RoleUser, Content: "bad\x00input"}},
		})
		if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "NUL bytes") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("rejects NaN temperature, negative max_tokens, and invalid per-request num_ctx", func(t *testing.T) {
		t.Parallel()
		_, err := client.Chat(t.Context(), ChatRequest{
			Messages:    []Message{{Role: RoleUser, Content: "hi"}},
			Temperature: new(math.NaN()),
		})
		if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "temperature") {
			t.Fatalf("unexpected error: %v", err)
		}

		_, err = client.Chat(t.Context(), ChatRequest{
			Messages:  []Message{{Role: RoleUser, Content: "hi"}},
			MaxTokens: -5,
		})
		if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "max_tokens") {
			t.Fatalf("unexpected error: %v", err)
		}

		_, err = client.Chat(t.Context(), ChatRequest{
			Messages: []Message{{Role: RoleUser, Content: "hi"}},
			NumCtx:   -1,
		})
		if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "num_ctx must be >= 0") {
			t.Fatalf("unexpected error: %v", err)
		}

		_, err = client.Chat(t.Context(), ChatRequest{
			Messages: []Message{{Role: RoleUser, Content: "hi"}},
			NumCtx:   1024,
		})
		if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "ollama num_ctx must be between") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("rejects unsupported role, empty tool name, and non-object tool parameters with quoted name", func(t *testing.T) {
		t.Parallel()
		_, err := client.Chat(t.Context(), ChatRequest{
			Messages: []Message{{Role: "admin", Content: "hi"}},
		})
		if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "unsupported role") {
			t.Fatalf("unexpected error: %v", err)
		}

		_, err = client.Chat(t.Context(), ChatRequest{
			Messages: []Message{{Role: RoleUser, Content: "hi"}},
			Tools:    []ToolDefinition{{Name: "   "}},
		})
		if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "name is required") {
			t.Fatalf("unexpected error: %v", err)
		}

		for _, badParams := range []json.RawMessage{
			json.RawMessage(`{invalid`),
			json.RawMessage(`["not","object"]`),
			json.RawMessage(`"string"`),
			json.RawMessage(`   `),
		} {
			_, err = client.Chat(t.Context(), ChatRequest{
				Messages: []Message{{Role: RoleUser, Content: "hi"}},
				Tools:    []ToolDefinition{{Name: "bad\ntool", Parameters: badParams}},
			})
			if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), `("bad\ntool") parameters must be a valid JSON object`) {
				t.Fatalf("params=%q: unexpected error: %v", string(badParams), err)
			}
		}
	})

	t.Run("rejects oversized upstream HTTP response body", func(t *testing.T) {
		t.Parallel()
		_, err := client.Chat(t.Context(), ChatRequest{
			Messages: []Message{{Role: RoleUser, Content: "hi"}},
		})
		if !errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("expected ErrResponseTooLarge, got %v", err)
		}
	})

	t.Run("sleepWithContext honors zero delay, completion, and cancellation", func(t *testing.T) {
		t.Parallel()
		if err := sleepWithContext(t.Context(), 0); err != nil {
			t.Fatalf("sleepWithContext(0) = %v, want nil", err)
		}
		if err := sleepWithContext(t.Context(), time.Millisecond); err != nil {
			t.Fatalf("sleepWithContext(1ms) = %v, want nil", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := sleepWithContext(ctx, time.Second); !errors.Is(err, context.Canceled) {
			t.Fatalf("sleepWithContext(canceled) = %v, want context.Canceled", err)
		}
	})
}
