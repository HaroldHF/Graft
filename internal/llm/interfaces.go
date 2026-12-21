// Package llm implements the dual-transport LLMClient supporting Ollama native
// /api/chat (with explicit options.num_ctx and optional /api/ps preflight) and
// cloud OpenAI-compatible /v1/chat/completions, paired with silent-truncation
// auditing and resilient multi-stage tool-call extraction (FR-09, NFR-08,
// NFR-09, ADR-004, T-03, T-09).
package llm

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/HaroldHF/Graft/internal/config"
)

// Operational defaults grounded in Phase 0 baselines (FR-09, NFR-07, NFR-08, T-09).
const (
	// DefaultNumCtx is the default Ollama context window requested via options.num_ctx.
	DefaultNumCtx = config.DefaultLLMNumCtx
	// MinNumCtx is the minimum allowed Ollama context window.
	MinNumCtx = config.MinLLMNumCtx
	// DefaultMaxOllamaNumCtx is the default upper bound for Ollama options.num_ctx on 8 GiB VRAM hosts.
	DefaultMaxOllamaNumCtx = 16384
	// DefaultTurnTimeout is the default per-turn HTTP deadline when config.TurnTimeout is unset.
	DefaultTurnTimeout = time.Duration(config.DefaultLLMTurnTimeoutSec) * time.Second
	// DefaultMaxToolCallBytes caps extracted tool-call payloads to match the 256 KiB MCP envelope limit (NFR-07).
	DefaultMaxToolCallBytes = 256 * 1024
	// DefaultMaxResponseBytes caps upstream HTTP JSON response bodies to prevent OOM.
	DefaultMaxResponseBytes int64 = 4 * 1024 * 1024
	// DefaultTruncationMinTokens is the minimum pre-request estimated token count required before
	// firing the silent-truncation detector so tiny prompts never false-positive.
	DefaultTruncationMinTokens = 256
	// DefaultTruncationMinRatio is the minimum ratio (reported / estimated) required before
	// failing fast with ErrPromptTruncated (Spike-003 observed 2050/7312 = 0.28).
	DefaultTruncationMinRatio = 0.65
	// DefaultMaxRetries is the default number of retries on transient OpenAI 429/5xx responses.
	DefaultMaxRetries = 2
	// DefaultRetryBaseDelay is the initial exponential backoff delay for transient OpenAI retries.
	DefaultRetryBaseDelay = 250 * time.Millisecond
	// DefaultRetryMaxDelay caps exponential backoff and Retry-After waits for OpenAI retries.
	DefaultRetryMaxDelay = 5 * time.Second
)

// LLMClient executes a single provider-agnostic chat completion turn.
type LLMClient interface {
	// Chat sends a chat turn to the configured provider, audits for silent prompt
	// truncation, and extracts any native or content-embedded tool calls.
	Chat(ctx context.Context, req ChatRequest) (ChatResponse, error)
}

// PreflightChecker is optionally implemented by providers (such as Ollama) that
// expose an active-model inspection endpoint (/api/ps) to detect slot subdivision
// or downgraded context lengths before running turns (NFR-08, T-09).
type PreflightChecker interface {
	Preflight(ctx context.Context) (PreflightResult, error)
}

// Role identifies the speaker of a chat message.
type Role string

const (
	// RoleSystem supplies system-level instructions and repository context.
	RoleSystem Role = "system"
	// RoleUser supplies issue descriptions, repair prompts, or user directives.
	RoleUser Role = "user"
	// RoleAssistant represents prior model replies or tool-call invocations.
	RoleAssistant Role = "assistant"
	// RoleTool supplies the structured output of a previously invoked tool.
	RoleTool Role = "tool"
)

// Message represents a single turn in a chat conversation.
//
// Multi-turn tool replay contract:
//   - For OpenAI-compatible providers, any RoleAssistant message carrying ToolCalls
//     must have a non-empty ToolCall.ID on every entry, and any subsequent RoleTool
//     message must set ToolCallID to the matching ToolCall.ID (otherwise Chat fails
//     fast with ErrInvalidRequest). OpenAIClient.Chat automatically synthesizes
//     deterministic IDs ("call_fallback_<index>") for content-extracted fallback tool
//     calls that omit an explicit "id".
//   - For Ollama native /api/chat, RoleTool messages identify the invoked tool via
//     ToolName.
type Message struct {
	Role       Role       `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolName   string     `json:"tool_name,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

// ToolDefinition describes a callable function tool using a JSON Schema object.
type ToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

// ToolCall represents a parsed tool invocation with normalized JSON object arguments.
//
// ID is populated from native tool_calls[].id or content envelope "id". When
// OpenAIClient.Chat extracts fallback tool calls from assistant content that omit "id",
// it synthesizes a deterministic ID ("call_fallback_<index>") so multi-turn history
// can be replayed directly without HTTP 400 rejections.
type ToolCall struct {
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// ToolCallSource records how tool calls were extracted from the upstream response.
type ToolCallSource string

const (
	// ToolCallSourceNone indicates the model returned prose with no tool calls.
	ToolCallSourceNone ToolCallSource = "none"
	// ToolCallSourceNative indicates tool calls came from native message.tool_calls.
	ToolCallSourceNative ToolCallSource = "native"
	// ToolCallSourceXMLTag indicates a tool call was extracted from <tool_call>...</tool_call>.
	ToolCallSourceXMLTag ToolCallSource = "xml_tag"
	// ToolCallSourceFencedJSON indicates a tool call was extracted from a markdown JSON code fence.
	ToolCallSourceFencedJSON ToolCallSource = "fenced_json"
	// ToolCallSourceRawJSON indicates a tool call was extracted from a bare JSON object in content.
	ToolCallSourceRawJSON ToolCallSource = "raw_json"
)

// ChatRequest configures a single LLM chat completion turn.
type ChatRequest struct {
	// Model optionally overrides the client's default configured model for this turn.
	Model string
	// Messages is the ordered conversation history for this turn (must be non-empty).
	Messages []Message
	// Tools lists the function tools exposed to the model for this turn.
	Tools []ToolDefinition
	// Temperature optionally controls sampling randomness (pointer allows explicit 0.0).
	Temperature *float64
	// MaxTokens optionally caps completion output tokens when > 0.
	MaxTokens int
	// NumCtx optionally overrides Ollama options.num_ctx for this turn when > 0.
	NumCtx int
}

// Usage captures pre-request estimates and upstream token accounting.
type Usage struct {
	EstimatedPromptTokens int
	PromptTokens          int
	CompletionTokens      int
	TotalTokens           int
}

// Metrics captures provider transport latency and retry telemetry for a turn.
type Metrics struct {
	Provider           config.LLMProvider
	Model              string
	WallLatency        time.Duration
	LoadDuration       time.Duration
	PromptEvalDuration time.Duration
	EvalDuration       time.Duration
	Retries            int
}

// ChatResponse contains the parsed output, token accounting, and transport metrics
// from a single LLM turn.
type ChatResponse struct {
	Content        string
	ToolCalls      []ToolCall
	ToolCallSource ToolCallSource
	Sanitized      bool
	FinishReason   string
	Usage          Usage
	Metrics        Metrics
}

// PreflightResult summarizes the active Ollama runtime context window observed via /api/ps.
type PreflightResult struct {
	Model               string
	ModelLoaded         bool
	ExpectedNumCtx      int
	ActiveContextLength int
	SizeBytes           int64
	SizeVRAMBytes       int64
	SlotSubdivided      bool
}

// SleepFunc waits for duration d or returns early if ctx is canceled.
type SleepFunc func(ctx context.Context, d time.Duration) error

// Option configures optional behavior on an LLMClient constructed via NewClient.
type Option func(*clientOptions)

type clientOptions struct {
	httpClient       *http.Client
	httpClientSet    bool
	logger           *slog.Logger
	maxOllamaNumCtx  int
	truncMinTokens   int
	truncMinRatio    float64
	maxRetries       int
	retryBaseDelay   time.Duration
	retryMaxDelay    time.Duration
	maxResponseBytes int64
	maxToolCallBytes int
	sleep            SleepFunc
	now              func() time.Time
}

func defaultClientOptions() clientOptions {
	return clientOptions{
		maxOllamaNumCtx:  DefaultMaxOllamaNumCtx,
		truncMinTokens:   DefaultTruncationMinTokens,
		truncMinRatio:    DefaultTruncationMinRatio,
		maxRetries:       DefaultMaxRetries,
		retryBaseDelay:   DefaultRetryBaseDelay,
		retryMaxDelay:    DefaultRetryMaxDelay,
		maxResponseBytes: DefaultMaxResponseBytes,
		maxToolCallBytes: DefaultMaxToolCallBytes,
		sleep:            sleepWithContext,
		now:              time.Now,
	}
}

// WithHTTPClient injects a custom *http.Client (primarily for unit tests or custom TLS).
// A shallow copy is taken and its CheckRedirect hook is unconditionally hardened to
// block HTTP redirects so Authorization headers can never leak across hops (T-03).
func WithHTTPClient(hc *http.Client) Option {
	return func(o *clientOptions) {
		o.httpClient = hc
		o.httpClientSet = true
	}
}

// WithLogger sets the structured logger used for non-sensitive diagnostics and warnings.
func WithLogger(logger *slog.Logger) Option {
	return func(o *clientOptions) {
		o.logger = logger
	}
}

// WithMaxOllamaNumCtx overrides the default 16384 upper bound for Ollama options.num_ctx.
func WithMaxOllamaNumCtx(maxCtx int) Option {
	return func(o *clientOptions) {
		o.maxOllamaNumCtx = maxCtx
	}
}

// WithTruncationAudit configures the minimum estimated prompt token count and minimum
// reported/estimated ratio before firing ErrPromptTruncated. Setting minEstimatedTokens
// to 0 disables the minimum-token floor and audits all non-empty prompts; omitting this
// option retains DefaultTruncationMinTokens (256).
func WithTruncationAudit(minEstimatedTokens int, minRatio float64) Option {
	return func(o *clientOptions) {
		o.truncMinTokens = minEstimatedTokens
		o.truncMinRatio = minRatio
	}
}

// WithMaxRetries sets the maximum retry attempts for transient OpenAI 429/5xx responses.
func WithMaxRetries(maxRetries int) Option {
	return func(o *clientOptions) {
		o.maxRetries = maxRetries
	}
}

// WithRetryBackoff sets the initial and maximum backoff delays for transient OpenAI retries.
func WithRetryBackoff(baseDelay, maxDelay time.Duration) Option {
	return func(o *clientOptions) {
		o.retryBaseDelay = baseDelay
		o.retryMaxDelay = maxDelay
	}
}

// WithMaxResponseBytes overrides the maximum upstream HTTP response body size in bytes.
func WithMaxResponseBytes(maxBytes int64) Option {
	return func(o *clientOptions) {
		o.maxResponseBytes = maxBytes
	}
}

// WithMaxToolCallBytes overrides the maximum parsed tool-call payload size in bytes.
func WithMaxToolCallBytes(maxBytes int) Option {
	return func(o *clientOptions) {
		o.maxToolCallBytes = maxBytes
	}
}

// WithSleepFunc overrides retry sleep behavior (for deterministic unit tests).
func WithSleepFunc(fn SleepFunc) Option {
	return func(o *clientOptions) {
		if fn != nil {
			o.sleep = fn
		}
	}
}

// WithClock overrides time.Now (for deterministic unit tests).
func WithClock(now func() time.Time) Option {
	return func(o *clientOptions) {
		if now != nil {
			o.now = now
		}
	}
}
