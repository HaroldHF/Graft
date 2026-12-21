package llm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"time"

	"github.com/HaroldHF/Graft/internal/config"
)

var (
	// ErrInvalidConfig indicates invalid or incomplete LLM client configuration.
	ErrInvalidConfig = errors.New("invalid llm configuration")
	// ErrInvalidRequest indicates a caller passed an invalid ChatRequest or nil context.
	ErrInvalidRequest = errors.New("invalid llm chat request")
	// ErrPromptTruncated indicates upstream prompt_eval_count / prompt_tokens dropped
	// significantly below the pre-request estimated token count (FR-09, T-09).
	ErrPromptTruncated = errors.New("llm prompt silently truncated")
	// ErrToolCallParse indicates a candidate tool call in the model output could not
	// be parsed as valid JSON even after string-literal control-character sanitization.
	ErrToolCallParse = errors.New("failed to parse llm tool call")
	// ErrConcatenatedJSON indicates the model emitted multiple concatenated JSON values
	// in a single tool-call turn (e.g., "{...}{...}").
	ErrConcatenatedJSON = errors.New("concatenated multi-JSON tool calls are not allowed")
	// ErrUpstreamStatus indicates the LLM provider returned a non-2xx HTTP status code.
	ErrUpstreamStatus = errors.New("llm upstream returned error status")
	// ErrTransport indicates an HTTP transport, network, timeout, or cancellation failure.
	ErrTransport = errors.New("llm transport failed")
	// ErrResponseTooLarge indicates the upstream HTTP response exceeded the configured byte cap.
	ErrResponseTooLarge = errors.New("llm response exceeds maximum byte limit")
)

// TruncationError provides structured diagnostics when silent prompt truncation is detected (T-09).
type TruncationError struct {
	EstimatedTokens int
	ReportedTokens  int
	NumCtx          int
	MinRatio        float64
}

// Error returns a concise diagnostic message without echoing prompt content.
func (e *TruncationError) Error() string {
	if e == nil {
		return ErrPromptTruncated.Error()
	}
	if e.NumCtx > 0 {
		return fmt.Sprintf(
			"%s: reported %d prompt tokens is below %.0f%% of estimated %d tokens (num_ctx=%d)",
			ErrPromptTruncated.Error(),
			e.ReportedTokens,
			e.MinRatio*100,
			e.EstimatedTokens,
			e.NumCtx,
		)
	}
	return fmt.Sprintf(
		"%s: reported %d prompt tokens is below %.0f%% of estimated %d tokens",
		ErrPromptTruncated.Error(),
		e.ReportedTokens,
		e.MinRatio*100,
		e.EstimatedTokens,
	)
}

// Unwrap allows errors.Is(err, ErrPromptTruncated).
func (e *TruncationError) Unwrap() error {
	return ErrPromptTruncated
}

// ParseError describes a structured tool-call extraction or JSON decoding failure.
type ParseError struct {
	Source ToolCallSource
	Reason string
	Err    error
}

// Error formats the parse failure without echoing raw secrets or unbounded payloads.
func (e *ParseError) Error() string {
	if e == nil {
		return ErrToolCallParse.Error()
	}
	if e.Source != "" && e.Source != ToolCallSourceNone {
		return fmt.Sprintf("%s (%s): %s", ErrToolCallParse.Error(), e.Source, e.Reason)
	}
	return fmt.Sprintf("%s: %s", ErrToolCallParse.Error(), e.Reason)
}

// Unwrap preserves ErrToolCallParse and any more specific sentinel such as ErrConcatenatedJSON.
func (e *ParseError) Unwrap() []error {
	if e == nil {
		return nil
	}
	if e.Err != nil && !errors.Is(e.Err, ErrToolCallParse) {
		return []error{ErrToolCallParse, e.Err}
	}
	return []error{ErrToolCallParse}
}

// StatusError describes a non-2xx HTTP response from an upstream LLM provider
// without echoing raw response bodies or request headers (T-03).
type StatusError struct {
	Provider   config.LLMProvider
	StatusCode int
	Retryable  bool
	RetryAfter time.Duration
}

// Error formats the sanitized status failure.
func (e *StatusError) Error() string {
	if e == nil {
		return ErrUpstreamStatus.Error()
	}
	return fmt.Sprintf("%s (%s): HTTP %d", ErrUpstreamStatus.Error(), e.Provider, e.StatusCode)
}

// Unwrap allows errors.Is(err, ErrUpstreamStatus).
func (e *StatusError) Unwrap() error {
	return ErrUpstreamStatus
}

// sanitizedError prevents raw *url.Error values, URLs, API keys, or upstream
// response bodies from leaking through error strings while preserving package
// sentinels and context cancellation sentinels via Unwrap (T-03).
type sanitizedError struct {
	msg     string
	targets []error
}

func (e *sanitizedError) Error() string {
	return e.msg
}

func (e *sanitizedError) Unwrap() []error {
	return e.targets
}

func newTransportErr(provider config.LLMProvider, detail string, extraTargets ...error) error {
	targets := make([]error, 0, 1+len(extraTargets))
	targets = append(targets, ErrTransport)
	for _, target := range extraTargets {
		if target != nil {
			targets = append(targets, target)
		}
	}
	return &sanitizedError{
		msg:     fmt.Sprintf("%s (%s): %s", ErrTransport.Error(), provider, detail),
		targets: targets,
	}
}

// sanitizeTransportErr fails closed on HTTP client/network errors so *url.Error,
// raw URLs, credentials, or echoed headers never leak in error messages, while
// preserving context.Canceled and context.DeadlineExceeded.
func sanitizeTransportErr(provider config.LLMProvider, err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, context.Canceled):
		return newTransportErr(provider, "request canceled", context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return newTransportErr(provider, "request timed out", context.DeadlineExceeded)
	}

	if urlErr, ok := errors.AsType[*url.Error](err); ok && urlErr.Timeout() {
		return newTransportErr(provider, "transport timed out")
	}

	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return newTransportErr(provider, "transport timed out")
	}

	return newTransportErr(provider, "transport request failed")
}
