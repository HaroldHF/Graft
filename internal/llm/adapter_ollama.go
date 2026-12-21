package llm

import (
	"bytes"
	"context"
	"encoding"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/HaroldHF/Graft/internal/config"
)

var (
	_ LLMClient              = (*OllamaClient)(nil)
	_ PreflightChecker       = (*OllamaClient)(nil)
	_ fmt.Stringer           = (*OllamaClient)(nil)
	_ fmt.GoStringer         = (*OllamaClient)(nil)
	_ slog.LogValuer         = (*OllamaClient)(nil)
	_ encoding.TextMarshaler = (*OllamaClient)(nil)
)

// OllamaClient implements LLMClient and PreflightChecker over Ollama's native
// /api/chat and /api/ps HTTP endpoints (FR-09, NFR-08, ADR-004, T-09).
type OllamaClient struct {
	base *baseClient
}

// LogValue implements slog.LogValuer without leaking credentials (T-03).
func (c *OllamaClient) LogValue() slog.Value {
	if c == nil || c.base == nil {
		return slog.StringValue("<nil>")
	}
	return c.base.LogValue()
}

// String implements fmt.Stringer without leaking credentials (T-03).
func (c *OllamaClient) String() string {
	if c == nil || c.base == nil {
		return "llmClient<nil>"
	}
	return c.base.String()
}

// GoString implements fmt.GoStringer without leaking credentials (T-03).
func (c *OllamaClient) GoString() string {
	return c.String()
}

// MarshalText implements encoding.TextMarshaler so JSON/text serialization redacts secrets (T-03).
func (c *OllamaClient) MarshalText() ([]byte, error) {
	return []byte(c.String()), nil
}

type ollamaChatRequest struct {
	Model    string            `json:"model"`
	Messages []ollamaMessage   `json:"messages"`
	Tools    []ollamaTool      `json:"tools,omitempty"`
	Stream   bool              `json:"stream"`
	Options  ollamaChatOptions `json:"options"`
}

type ollamaChatOptions struct {
	NumCtx      int      `json:"num_ctx"`
	Temperature *float64 `json:"temperature,omitempty"`
	NumPredict  int      `json:"num_predict,omitempty"`
}

type ollamaMessage struct {
	Role      string           `json:"role"`
	Content   string           `json:"content"`
	ToolName  string           `json:"tool_name,omitempty"`
	ToolCalls []ollamaToolCall `json:"tool_calls,omitempty"`
}

type ollamaTool struct {
	Type     string             `json:"type"`
	Function ollamaToolFunction `json:"function"`
}

type ollamaToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type ollamaToolCall struct {
	ID       string             `json:"id,omitempty"`
	Function ollamaFunctionCall `json:"function"`
}

type ollamaFunctionCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type ollamaChatResponse struct {
	Model              string        `json:"model"`
	Message            ollamaMessage `json:"message"`
	Done               bool          `json:"done"`
	DoneReason         string        `json:"done_reason"`
	LoadDuration       int64         `json:"load_duration"`
	PromptEvalCount    int           `json:"prompt_eval_count"`
	PromptEvalDuration int64         `json:"prompt_eval_duration"`
	EvalCount          int           `json:"eval_count"`
	EvalDuration       int64         `json:"eval_duration"`
}

type ollamaPSResponse struct {
	Models []ollamaPSModel `json:"models"`
}

type ollamaPSModel struct {
	Name          string `json:"name"`
	Model         string `json:"model"`
	Size          int64  `json:"size"`
	SizeVRAM      int64  `json:"size_vram"`
	ContextLength int    `json:"context_length"`
}

// Chat sends a non-streaming POST /api/chat request with explicit options.num_ctx,
// audits returned prompt_eval_count against pre-request estimated tokens, and
// extracts native or content-embedded tool calls.
func (c *OllamaClient) Chat(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	if c == nil || c.base == nil {
		return ChatResponse{}, fmt.Errorf("%w: nil ollama client", ErrInvalidConfig)
	}
	model, numCtx, err := c.base.validateRequest(ctx, req)
	if err != nil {
		return ChatResponse{}, err
	}

	turnCtx, cancel := c.base.withTurnTimeout(ctx)
	defer cancel()

	estimatedTokens := EstimatePromptTokens(req)
	wireReq := buildOllamaRequest(model, numCtx, req)

	payload, err := json.Marshal(wireReq)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("%w: failed to encode ollama request", ErrInvalidRequest)
	}

	authHeader := ""
	if !c.base.apiKey.IsEmpty() {
		authHeader = "Bearer " + c.base.apiKey.Value()
	}

	endpoint := c.base.endpointURL("/api/chat", "/api")
	start := c.base.now()
	statusCode, _, body, err := c.base.doJSONRequest(turnCtx, http.MethodPost, endpoint, payload, authHeader)
	wallLatency := c.base.now().Sub(start)
	if err != nil {
		return ChatResponse{}, err
	}
	if statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices {
		return ChatResponse{}, &StatusError{
			Provider:   config.LLMProviderOllama,
			StatusCode: statusCode,
			Retryable:  isRetryableStatus(statusCode),
		}
	}

	var wireResp ollamaChatResponse
	if err := json.Unmarshal(body, &wireResp); err != nil {
		return ChatResponse{}, newTransportErr(config.LLMProviderOllama, "malformed JSON response")
	}
	if !wireResp.Done {
		return ChatResponse{}, newTransportErr(config.LLMProviderOllama, "incomplete response (done=false)")
	}

	respModel := wireResp.Model
	if respModel == "" {
		respModel = model
	}

	resp := ChatResponse{
		Content:        wireResp.Message.Content,
		ToolCallSource: ToolCallSourceNone,
		FinishReason:   wireResp.DoneReason,
		Usage: Usage{
			EstimatedPromptTokens: estimatedTokens,
			PromptTokens:          wireResp.PromptEvalCount,
			CompletionTokens:      wireResp.EvalCount,
			TotalTokens:           wireResp.PromptEvalCount + wireResp.EvalCount,
		},
		Metrics: Metrics{
			Provider:           config.LLMProviderOllama,
			Model:              respModel,
			WallLatency:        wallLatency,
			LoadDuration:       time.Duration(wireResp.LoadDuration),
			PromptEvalDuration: time.Duration(wireResp.PromptEvalDuration),
			EvalDuration:       time.Duration(wireResp.EvalDuration),
		},
	}

	if err := CheckTruncation(estimatedTokens, wireResp.PromptEvalCount, numCtx, c.base.truncMinTokens, c.base.truncMinRatio); err != nil {
		return resp, err
	}

	nativeCalls := make([]rawNativeToolCall, 0, len(wireResp.Message.ToolCalls))
	for _, tc := range wireResp.Message.ToolCalls {
		nativeCalls = append(nativeCalls, rawNativeToolCall{
			ID:      tc.ID,
			Name:    tc.Function.Name,
			RawArgs: tc.Function.Arguments,
		})
	}

	calls, source, sanitized, parseErr := parseResponseToolCalls(nativeCalls, wireResp.Message.Content, c.base.maxToolCallBytes)
	resp.ToolCalls = calls
	resp.ToolCallSource = source
	resp.Sanitized = sanitized
	if parseErr != nil {
		return resp, parseErr
	}

	return resp, nil
}

// Preflight queries Ollama's GET /api/ps endpoint to inspect the active context_length
// of the configured model and logs a warning if slot subdivision is detected (NFR-08, T-09).
func (c *OllamaClient) Preflight(ctx context.Context) (PreflightResult, error) {
	if c == nil || c.base == nil {
		return PreflightResult{}, fmt.Errorf("%w: nil ollama client", ErrInvalidConfig)
	}
	if ctx == nil {
		return PreflightResult{}, fmt.Errorf("%w: context is required", ErrInvalidRequest)
	}

	turnCtx, cancel := c.base.withTurnTimeout(ctx)
	defer cancel()

	authHeader := ""
	if !c.base.apiKey.IsEmpty() {
		authHeader = "Bearer " + c.base.apiKey.Value()
	}

	endpoint := c.base.endpointURL("/api/ps", "/api")
	statusCode, _, body, err := c.base.doJSONRequest(turnCtx, http.MethodGet, endpoint, nil, authHeader)
	if err != nil {
		return PreflightResult{}, err
	}
	if statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices {
		return PreflightResult{}, &StatusError{
			Provider:   config.LLMProviderOllama,
			StatusCode: statusCode,
			Retryable:  isRetryableStatus(statusCode),
		}
	}

	var ps ollamaPSResponse
	if err := json.Unmarshal(body, &ps); err != nil {
		return PreflightResult{}, newTransportErr(config.LLMProviderOllama, "malformed /api/ps JSON response")
	}

	result := PreflightResult{
		Model:          c.base.model,
		ExpectedNumCtx: c.base.numCtx,
	}

	for _, m := range ps.Models {
		if ollamaModelMatches(c.base.model, m.Name) || ollamaModelMatches(c.base.model, m.Model) {
			result.ModelLoaded = true
			result.ActiveContextLength = m.ContextLength
			result.SizeBytes = m.Size
			result.SizeVRAMBytes = m.SizeVRAM
			if m.ContextLength > 0 && m.ContextLength < c.base.numCtx {
				result.SlotSubdivided = true
				c.base.logger.Warn(
					"ollama active context_length is smaller than expected num_ctx; possible slot subdivision",
					"model", c.base.model,
					"active_context_length", m.ContextLength,
					"expected_num_ctx", c.base.numCtx,
				)
			}
			break
		}
	}

	return result, nil
}

func buildOllamaRequest(model string, numCtx int, req ChatRequest) ollamaChatRequest {
	msgs := make([]ollamaMessage, 0, len(req.Messages))
	for _, m := range req.Messages {
		om := ollamaMessage{
			Role:     string(m.Role),
			Content:  m.Content,
			ToolName: m.ToolName,
		}
		if len(m.ToolCalls) > 0 {
			om.ToolCalls = make([]ollamaToolCall, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				args := json.RawMessage(bytes.TrimSpace(tc.Arguments))
				if len(args) == 0 {
					args = json.RawMessage(`{}`)
				}
				om.ToolCalls = append(om.ToolCalls, ollamaToolCall{
					ID: tc.ID,
					Function: ollamaFunctionCall{
						Name:      tc.Name,
						Arguments: args,
					},
				})
			}
		}
		msgs = append(msgs, om)
	}

	var tools []ollamaTool
	if len(req.Tools) > 0 {
		tools = make([]ollamaTool, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := json.RawMessage(bytes.TrimSpace(t.Parameters))
			if len(params) == 0 {
				params = json.RawMessage(`{}`)
			}
			tools = append(tools, ollamaTool{
				Type: "function",
				Function: ollamaToolFunction{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  params,
				},
			})
		}
	}

	return ollamaChatRequest{
		Model:    model,
		Messages: msgs,
		Tools:    tools,
		Stream:   false,
		Options: ollamaChatOptions{
			NumCtx:      numCtx,
			Temperature: req.Temperature,
			NumPredict:  req.MaxTokens,
		},
	}
}

func ollamaModelMatches(expected, actual string) bool {
	e := normalizeOllamaModelTag(expected)
	a := normalizeOllamaModelTag(actual)
	return e != "" && e == a
}

func normalizeOllamaModelTag(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	if strings.LastIndexByte(trimmed, ':') <= strings.LastIndexByte(trimmed, '/') {
		return trimmed + ":latest"
	}
	return trimmed
}
