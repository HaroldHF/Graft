package llm

import (
	"bytes"
	"context"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/HaroldHF/Graft/internal/config"
)

const maxRetryAfterSeconds = math.MaxInt64 / int64(time.Second)

var (
	_ LLMClient              = (*OpenAIClient)(nil)
	_ fmt.Stringer           = (*OpenAIClient)(nil)
	_ fmt.GoStringer         = (*OpenAIClient)(nil)
	_ slog.LogValuer         = (*OpenAIClient)(nil)
	_ encoding.TextMarshaler = (*OpenAIClient)(nil)
)

// OpenAIClient implements LLMClient over OpenAI-compatible POST /v1/chat/completions
// endpoints with Bearer authentication, bounded 429/5xx retries honoring ctx,
// silent-truncation auditing, and resilient tool-call extraction (FR-09, ADR-004).
type OpenAIClient struct {
	base *baseClient
}

// LogValue implements slog.LogValuer with APIKey automatically redacted (T-03).
func (c *OpenAIClient) LogValue() slog.Value {
	if c == nil || c.base == nil {
		return slog.StringValue("<nil>")
	}
	return c.base.LogValue()
}

// String implements fmt.Stringer without leaking APIKey (T-03).
func (c *OpenAIClient) String() string {
	if c == nil || c.base == nil {
		return "llmClient<nil>"
	}
	return c.base.String()
}

// GoString implements fmt.GoStringer without leaking APIKey (T-03).
func (c *OpenAIClient) GoString() string {
	return c.String()
}

// MarshalText implements encoding.TextMarshaler so JSON/text serialization redacts secrets (T-03).
func (c *OpenAIClient) MarshalText() ([]byte, error) {
	return []byte(c.String()), nil
}

type openAIChatRequest struct {
	Model       string          `json:"model"`
	Messages    []openAIMessage `json:"messages"`
	Tools       []openAITool    `json:"tools,omitempty"`
	Temperature *float64        `json:"temperature,omitempty"`
	MaxTokens   int             `json:"max_tokens,omitempty"`
}

type openAIMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
}

type openAITool struct {
	Type     string             `json:"type"`
	Function openAIToolFunction `json:"function"`
}

type openAIToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type openAIToolCall struct {
	ID       string             `json:"id,omitempty"`
	Type     string             `json:"type"`
	Function openAIFunctionCall `json:"function"`
}

type openAIFunctionCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type openAIChatResponse struct {
	Model   string         `json:"model"`
	Choices []openAIChoice `json:"choices"`
	Usage   *openAIUsage   `json:"usage,omitempty"`
}

type openAIChoice struct {
	Message      openAIMessage `json:"message"`
	FinishReason string        `json:"finish_reason"`
}

type openAIUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// Chat sends a POST /v1/chat/completions request with Authorization: Bearer <APIKey>,
// retries transient 429/5xx responses while honoring ctx cancellation, audits for
// silent prompt truncation, and extracts native or content-embedded tool calls.
func (c *OpenAIClient) Chat(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	if c == nil || c.base == nil {
		return ChatResponse{}, fmt.Errorf("%w: nil openai client", ErrInvalidConfig)
	}
	model, _, err := c.base.validateRequest(ctx, req)
	if err != nil {
		return ChatResponse{}, err
	}

	turnCtx, cancel := c.base.withTurnTimeout(ctx)
	defer cancel()

	estimatedTokens := EstimatePromptTokens(req)
	wireReq, err := buildOpenAIRequest(model, req)
	if err != nil {
		return ChatResponse{}, err
	}

	payload, err := json.Marshal(wireReq)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("%w: failed to encode openai request", ErrInvalidRequest)
	}

	endpoint := c.base.endpointURL("/v1/chat/completions", "/v1")
	authHeader := "Bearer " + c.base.apiKey.Value()

	start := c.base.now()
	var body []byte
	retries := 0

	for attempt := 0; attempt <= c.base.maxRetries; attempt++ {
		statusCode, headers, respBody, reqErr := c.base.doJSONRequest(turnCtx, http.MethodPost, endpoint, payload, authHeader)
		if reqErr != nil {
			return ChatResponse{}, reqErr
		}

		if statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices {
			body = respBody
			break
		}

		retryable := isRetryableStatus(statusCode)
		retryAfter := parseRetryAfter(headers.Get("Retry-After"), c.base.now())

		if !retryable || attempt == c.base.maxRetries {
			return ChatResponse{}, &StatusError{
				Provider:   config.LLMProviderOpenAI,
				StatusCode: statusCode,
				Retryable:  retryable,
				RetryAfter: retryAfter,
			}
		}

		delay := c.computeRetryDelay(attempt, retryAfter)
		retries++
		if sleepErr := c.base.sleep(turnCtx, delay); sleepErr != nil {
			return ChatResponse{}, sanitizeTransportErr(config.LLMProviderOpenAI, sleepErr)
		}
	}

	wallLatency := c.base.now().Sub(start)

	var wireResp openAIChatResponse
	if err := json.Unmarshal(body, &wireResp); err != nil {
		return ChatResponse{}, newTransportErr(config.LLMProviderOpenAI, "malformed JSON response")
	}
	if len(wireResp.Choices) == 0 {
		return ChatResponse{}, newTransportErr(config.LLMProviderOpenAI, "empty choices in response")
	}

	choice := wireResp.Choices[0]
	respModel := wireResp.Model
	if respModel == "" {
		respModel = model
	}

	var promptTokens, completionTokens, totalTokens int
	if wireResp.Usage != nil {
		promptTokens = wireResp.Usage.PromptTokens
		completionTokens = wireResp.Usage.CompletionTokens
		totalTokens = wireResp.Usage.TotalTokens
		if totalTokens == 0 {
			totalTokens = promptTokens + completionTokens
		}
	}

	resp := ChatResponse{
		Content:        choice.Message.Content,
		ToolCallSource: ToolCallSourceNone,
		FinishReason:   choice.FinishReason,
		Usage: Usage{
			EstimatedPromptTokens: estimatedTokens,
			PromptTokens:          promptTokens,
			CompletionTokens:      completionTokens,
			TotalTokens:           totalTokens,
		},
		Metrics: Metrics{
			Provider:    config.LLMProviderOpenAI,
			Model:       respModel,
			WallLatency: wallLatency,
			Retries:     retries,
		},
	}

	if err := CheckTruncation(estimatedTokens, promptTokens, 0, c.base.truncMinTokens, c.base.truncMinRatio); err != nil {
		return resp, err
	}

	nativeCalls := make([]rawNativeToolCall, 0, len(choice.Message.ToolCalls))
	for _, tc := range choice.Message.ToolCalls {
		nativeCalls = append(nativeCalls, rawNativeToolCall{
			ID:      tc.ID,
			Name:    tc.Function.Name,
			RawArgs: tc.Function.Arguments,
		})
	}

	calls, source, sanitized, parseErr := parseResponseToolCalls(nativeCalls, choice.Message.Content, c.base.maxToolCallBytes)
	if source != ToolCallSourceNative {
		for i := range calls {
			if strings.TrimSpace(calls[i].ID) == "" {
				calls[i].ID = fmt.Sprintf("call_fallback_%d", i)
			}
		}
	}
	resp.ToolCalls = calls
	resp.ToolCallSource = source
	resp.Sanitized = sanitized
	if parseErr != nil {
		return resp, parseErr
	}

	return resp, nil
}

func buildOpenAIRequest(model string, req ChatRequest) (openAIChatRequest, error) {
	msgs := make([]openAIMessage, 0, len(req.Messages))
	for i, m := range req.Messages {
		if m.Role == RoleTool {
			if strings.TrimSpace(m.ToolCallID) == "" {
				return openAIChatRequest{}, fmt.Errorf("%w: message[%d] with role %q requires non-empty tool_call_id", ErrInvalidRequest, i, RoleTool)
			}
			if strings.IndexByte(m.ToolCallID, 0x00) >= 0 {
				return openAIChatRequest{}, fmt.Errorf("%w: message[%d] tool_call_id must not contain NUL bytes", ErrInvalidRequest, i)
			}
		}
		om := openAIMessage{
			Role:       string(m.Role),
			Content:    m.Content,
			ToolCallID: m.ToolCallID,
		}
		if len(m.ToolCalls) > 0 {
			om.ToolCalls = make([]openAIToolCall, 0, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				if strings.TrimSpace(tc.ID) == "" {
					return openAIChatRequest{}, fmt.Errorf("%w: message[%d] tool_calls[%d] requires non-empty id", ErrInvalidRequest, i, j)
				}
				if strings.IndexByte(tc.ID, 0x00) >= 0 {
					return openAIChatRequest{}, fmt.Errorf("%w: message[%d] tool_calls[%d] id must not contain NUL bytes", ErrInvalidRequest, i, j)
				}
				trimmedArgs := bytes.TrimSpace(tc.Arguments)
				rawArgStr := "{}"
				if len(trimmedArgs) > 0 {
					rawArgStr = string(trimmedArgs)
				}
				encodedArgs, err := json.Marshal(rawArgStr)
				if err != nil {
					return openAIChatRequest{}, fmt.Errorf("%w: failed to encode tool call arguments", ErrInvalidRequest)
				}
				om.ToolCalls = append(om.ToolCalls, openAIToolCall{
					ID:   tc.ID,
					Type: "function",
					Function: openAIFunctionCall{
						Name:      tc.Name,
						Arguments: encodedArgs,
					},
				})
			}
		}
		msgs = append(msgs, om)
	}

	var tools []openAITool
	if len(req.Tools) > 0 {
		tools = make([]openAITool, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := json.RawMessage(bytes.TrimSpace(t.Parameters))
			if len(params) == 0 {
				params = json.RawMessage(`{}`)
			}
			tools = append(tools, openAITool{
				Type: "function",
				Function: openAIToolFunction{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  params,
				},
			})
		}
	}

	return openAIChatRequest{
		Model:       model,
		Messages:    msgs,
		Tools:       tools,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
	}, nil
}

func isRetryableStatus(statusCode int) bool {
	switch statusCode {
	case http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func (c *OpenAIClient) computeRetryDelay(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		return min(retryAfter, c.base.retryMaxDelay)
	}
	if c.base.retryBaseDelay <= 0 {
		return 0
	}
	delay := c.base.retryBaseDelay
	for range attempt {
		if delay >= c.base.retryMaxDelay/2 {
			return c.base.retryMaxDelay
		}
		delay *= 2
	}
	return min(delay, c.base.retryMaxDelay)
}

func parseRetryAfter(raw string, now time.Time) time.Duration {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	secs, err := strconv.ParseInt(trimmed, 10, 64)
	if err == nil {
		if secs <= 0 {
			return 0
		}
		if secs > maxRetryAfterSeconds {
			return time.Duration(math.MaxInt64)
		}
		return time.Duration(secs) * time.Second
	}
	if errors.Is(err, strconv.ErrRange) {
		if strings.HasPrefix(trimmed, "-") {
			return 0
		}
		return time.Duration(math.MaxInt64)
	}
	if t, err := http.ParseTime(trimmed); err == nil {
		d := t.Sub(now)
		if d > 0 {
			return d
		}
	}
	return 0
}
