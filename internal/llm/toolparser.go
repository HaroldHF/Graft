package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
)

const (
	maxToolJSONDepth     = 32
	maxToolArgsJSONDepth = maxToolJSONDepth - 1
	xmlOpenTag           = "<tool_call>"
	xmlCloseTag          = "</tool_call>"
)

// rawNativeToolCall normalizes native tool_calls from Ollama (arguments as object)
// and OpenAI (arguments as JSON-encoded string) before shared validation.
type rawNativeToolCall struct {
	ID      string
	Name    string
	RawArgs json.RawMessage
}

// SanitizeJSONControlChars escapes raw unescaped '\t', '\n', and '\r' bytes that
// appear inside JSON string literals while leaving structural JSON whitespace
// outside string literals untouched. It is idempotent and returns modified=true
// only when at least one byte was escaped (FR-09, ADR-004).
func SanitizeJSONControlChars(raw []byte) ([]byte, bool) {
	var out bytes.Buffer
	inString := false
	escaped := false
	modified := false

	for i, b := range raw {
		if !inString {
			if b == '"' {
				inString = true
			}
			if modified {
				out.WriteByte(b)
			}
			continue
		}

		if escaped {
			escaped = false
			if modified {
				out.WriteByte(b)
			}
			continue
		}

		switch b {
		case '\\':
			escaped = true
			if modified {
				out.WriteByte(b)
			}
		case '"':
			inString = false
			if modified {
				out.WriteByte(b)
			}
		case '\t', '\n', '\r':
			if !modified {
				out.Grow(len(raw) + 16)
				out.Write(raw[:i])
				modified = true
			}
			switch b {
			case '\t':
				out.WriteString(`\t`)
			case '\n':
				out.WriteString(`\n`)
			case '\r':
				out.WriteString(`\r`)
			}
		default:
			if modified {
				out.WriteByte(b)
			}
		}
	}

	if !modified {
		return raw, false
	}
	return out.Bytes(), true
}

// ParseToolCallsFromContent extracts a single tool call from assistant message.content
// using deterministic fallback stages (<tool_call> tags, markdown JSON fences, and raw
// JSON), applying string-literal control-character sanitization if strict parsing fails,
// and rejecting concatenated multi-JSON payloads (FR-09, ADR-004).
//
// Plain prose with no tool-call markers returns (nil, ToolCallSourceNone, false, nil).
func ParseToolCallsFromContent(content string, maxBytes int) ([]ToolCall, ToolCallSource, bool, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxToolCallBytes
	}

	candidate, source, found, err := extractContentCandidate(content)
	if err != nil {
		return nil, source, false, err
	}
	if !found {
		return nil, ToolCallSourceNone, false, nil
	}

	tc, sanitized, err := parseContentEnvelope(candidate, source, maxBytes)
	if err != nil {
		return nil, source, sanitized, err
	}
	return []ToolCall{tc}, source, sanitized, nil
}

func parseResponseToolCalls(nativeCalls []rawNativeToolCall, content string, maxBytes int) ([]ToolCall, ToolCallSource, bool, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxToolCallBytes
	}
	if len(nativeCalls) > 0 {
		calls := make([]ToolCall, 0, len(nativeCalls))
		anySanitized := false
		for i, nc := range nativeCalls {
			tc, sanitized, err := normalizeNativeToolCall(nc, i, maxBytes)
			if err != nil {
				return nil, ToolCallSourceNative, anySanitized || sanitized, err
			}
			if sanitized {
				anySanitized = true
			}
			calls = append(calls, tc)
		}
		return calls, ToolCallSourceNative, anySanitized, nil
	}
	return ParseToolCallsFromContent(content, maxBytes)
}

func normalizeNativeToolCall(nc rawNativeToolCall, idx, maxBytes int) (ToolCall, bool, error) {
	if strings.IndexByte(nc.ID, 0x00) >= 0 {
		return ToolCall{}, false, &ParseError{
			Source: ToolCallSourceNative,
			Reason: fmt.Sprintf("tool_calls[%d] id contains NUL byte", idx),
		}
	}
	if strings.IndexByte(nc.Name, 0x00) >= 0 {
		return ToolCall{}, false, &ParseError{
			Source: ToolCallSourceNative,
			Reason: fmt.Sprintf("tool_calls[%d] name contains NUL byte", idx),
		}
	}
	name := strings.TrimSpace(nc.Name)
	if name == "" {
		return ToolCall{}, false, &ParseError{
			Source: ToolCallSourceNative,
			Reason: fmt.Sprintf("tool_calls[%d] missing non-empty name", idx),
		}
	}

	args, sanitized, err := normalizeArgumentsRaw(nc.RawArgs, ToolCallSourceNative, maxBytes, maxToolArgsJSONDepth)
	if err != nil {
		return ToolCall{}, sanitized, err
	}

	return ToolCall{
		ID:        nc.ID,
		Name:      name,
		Arguments: args,
	}, sanitized, nil
}

type contentToolEnvelope struct {
	ID        string          `json:"id"`
	Name      *string         `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Function  json.RawMessage `json:"function"`
}

type contentToolFunction struct {
	Name      *string         `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func parseContentEnvelope(candidate []byte, source ToolCallSource, maxBytes int) (ToolCall, bool, error) {
	if len(candidate) > maxBytes {
		return ToolCall{}, false, &ParseError{
			Source: source,
			Reason: fmt.Sprintf("tool call payload size %d bytes exceeds %d byte limit", len(candidate), maxBytes),
		}
	}
	if bytes.IndexByte(candidate, 0x00) >= 0 {
		return ToolCall{}, false, &ParseError{
			Source: source,
			Reason: "tool call payload must not contain NUL bytes",
		}
	}

	normalized, sanitized, err := decodeSingleJSONObjectBytes(candidate, source, maxBytes, maxToolJSONDepth)
	if err != nil {
		return ToolCall{}, sanitized, err
	}

	var env contentToolEnvelope
	if err := json.Unmarshal(normalized, &env); err != nil {
		return ToolCall{}, sanitized, &ParseError{
			Source: source,
			Reason: fmt.Sprintf("invalid tool call envelope: %v", err),
		}
	}

	if strings.IndexByte(env.ID, 0x00) >= 0 {
		return ToolCall{}, sanitized, &ParseError{
			Source: source,
			Reason: "tool call 'id' must not contain NUL bytes",
		}
	}

	if len(env.Function) > 0 && (env.Name != nil || len(env.Arguments) > 0) {
		return ToolCall{}, sanitized, &ParseError{
			Source: source,
			Reason: "tool call envelope must not specify both top-level 'name'/'arguments' and 'function'",
		}
	}

	namePtr := env.Name
	rawArgs := env.Arguments
	if len(env.Function) > 0 {
		trimmedFn := bytes.TrimSpace(env.Function)
		if len(trimmedFn) == 0 || trimmedFn[0] != '{' {
			return ToolCall{}, sanitized, &ParseError{
				Source: source,
				Reason: "tool call envelope 'function' must be a JSON object",
			}
		}
		var fn contentToolFunction
		if err := json.Unmarshal(trimmedFn, &fn); err != nil {
			return ToolCall{}, sanitized, &ParseError{
				Source: source,
				Reason: fmt.Sprintf("invalid tool call 'function' object: %v", err),
			}
		}
		namePtr = fn.Name
		rawArgs = fn.Arguments
	}

	if namePtr == nil || strings.TrimSpace(*namePtr) == "" {
		return ToolCall{}, sanitized, &ParseError{
			Source: source,
			Reason: "tool call envelope missing non-empty 'name'",
		}
	}
	if strings.IndexByte(*namePtr, 0x00) >= 0 {
		return ToolCall{}, sanitized, &ParseError{
			Source: source,
			Reason: "tool call 'name' must not contain NUL bytes",
		}
	}

	args, argsSanitized, err := normalizeArgumentsRaw(rawArgs, source, maxBytes, maxToolArgsJSONDepth)
	if err != nil {
		return ToolCall{}, sanitized || argsSanitized, err
	}

	return ToolCall{
		ID:        env.ID,
		Name:      strings.TrimSpace(*namePtr),
		Arguments: args,
	}, sanitized || argsSanitized, nil
}

func normalizeArgumentsRaw(raw json.RawMessage, source ToolCallSource, maxBytes, maxDepth int) (json.RawMessage, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false, &ParseError{
			Source: source,
			Reason: "tool call missing 'arguments'",
		}
	}
	if len(trimmed) > maxBytes {
		return nil, false, &ParseError{
			Source: source,
			Reason: fmt.Sprintf("tool call arguments size %d bytes exceeds %d byte limit", len(trimmed), maxBytes),
		}
	}
	if bytes.IndexByte(trimmed, 0x00) >= 0 {
		return nil, false, &ParseError{
			Source: source,
			Reason: "tool call arguments must not contain NUL bytes",
		}
	}

	// OpenAI sends function.arguments as a JSON-encoded string; Ollama sends a JSON object.
	if trimmed[0] == '"' {
		var argStr string
		if err := json.Unmarshal(trimmed, &argStr); err != nil {
			return nil, false, &ParseError{
				Source: source,
				Reason: fmt.Sprintf("invalid string-encoded tool arguments: %v", err),
			}
		}
		if strings.IndexByte(argStr, 0x00) >= 0 {
			return nil, false, &ParseError{
				Source: source,
				Reason: "tool call arguments must not contain NUL bytes",
			}
		}
		if len(argStr) > maxBytes {
			return nil, false, &ParseError{
				Source: source,
				Reason: fmt.Sprintf("decoded tool arguments size %d bytes exceeds %d byte limit", len(argStr), maxBytes),
			}
		}
		argBytes := bytes.TrimSpace([]byte(argStr))
		if len(argBytes) == 0 {
			return json.RawMessage(`{}`), false, nil
		}
		return decodeSingleJSONObjectBytes(argBytes, source, maxBytes, maxDepth)
	}

	return decodeSingleJSONObjectBytes(trimmed, source, maxBytes, maxDepth)
}

func decodeSingleJSONObjectBytes(raw []byte, source ToolCallSource, maxBytes, maxDepth int) (json.RawMessage, bool, error) {
	strictErr := validateSingleJSONObject(raw, source, maxDepth)
	if strictErr == nil {
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			return nil, false, &ParseError{Source: source, Reason: fmt.Sprintf("failed to compact JSON: %v", err)}
		}
		if compact.Len() > maxBytes {
			return nil, false, &ParseError{
				Source: source,
				Reason: fmt.Sprintf("tool call payload size %d bytes exceeds %d byte limit", compact.Len(), maxBytes),
			}
		}
		return compact.Bytes(), false, nil
	}

	if errors.Is(strictErr, ErrConcatenatedJSON) {
		return nil, false, strictErr
	}

	sanitizedBytes, modified := SanitizeJSONControlChars(raw)
	if !modified {
		return nil, false, strictErr
	}

	if err := validateSingleJSONObject(sanitizedBytes, source, maxDepth); err != nil {
		return nil, true, err
	}

	var compact bytes.Buffer
	if err := json.Compact(&compact, sanitizedBytes); err != nil {
		return nil, true, &ParseError{Source: source, Reason: fmt.Sprintf("failed to compact sanitized JSON: %v", err)}
	}
	if compact.Len() > maxBytes {
		return nil, true, &ParseError{
			Source: source,
			Reason: fmt.Sprintf("sanitized tool call payload size %d bytes exceeds %d byte limit", compact.Len(), maxBytes),
		}
	}
	return compact.Bytes(), true, nil
}

func validateSingleJSONObject(raw []byte, source ToolCallSource, maxDepth int) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return &ParseError{
			Source: source,
			Reason: "expected a JSON object",
		}
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	if err := scanJSONValue(dec, 0, maxDepth, source); err != nil {
		return err
	}

	tok, err := dec.Token()
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		if delim, ok := tok.(json.Delim); ok && (delim == '{' || delim == '[') {
			return &ParseError{
				Source: source,
				Reason: "multiple concatenated JSON values detected in a single response",
				Err:    ErrConcatenatedJSON,
			}
		}
		return &ParseError{
			Source: source,
			Reason: "trailing data after JSON object",
		}
	}
	return &ParseError{
		Source: source,
		Reason: fmt.Sprintf("trailing data after JSON object: %v", err),
	}
}

func scanJSONValue(dec *json.Decoder, depth, maxDepth int, source ToolCallSource) error {
	if depth > maxDepth {
		return &ParseError{
			Source: source,
			Reason: fmt.Sprintf("JSON nesting depth exceeds %d", maxDepth),
		}
	}
	tok, err := dec.Token()
	if err != nil {
		return &ParseError{
			Source: source,
			Reason: fmt.Sprintf("invalid JSON syntax: %v", err),
		}
	}
	if s, ok := tok.(string); ok {
		if strings.ContainsRune(s, '\x00') {
			return &ParseError{
				Source: source,
				Reason: "JSON string value must not contain NUL bytes",
			}
		}
		return nil
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seenFolded := make(map[string]struct{})
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return &ParseError{Source: source, Reason: fmt.Sprintf("invalid JSON object key: %v", err)}
			}
			key, ok := keyTok.(string)
			if !ok {
				return &ParseError{Source: source, Reason: "JSON object key must be a string"}
			}
			if strings.ContainsRune(key, '\x00') {
				return &ParseError{Source: source, Reason: "JSON object key must not contain NUL bytes"}
			}
			folded := canonicalFoldJSONKey(key)
			if _, exists := seenFolded[folded]; exists {
				return &ParseError{
					Source: source,
					Reason: fmt.Sprintf("duplicate or case-colliding JSON key %q is forbidden", key),
				}
			}
			seenFolded[folded] = struct{}{}
			if err := scanJSONValue(dec, depth+1, maxDepth, source); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim('}') {
			return &ParseError{Source: source, Reason: "unterminated JSON object"}
		}
	case '[':
		for dec.More() {
			if err := scanJSONValue(dec, depth+1, maxDepth, source); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim(']') {
			return &ParseError{Source: source, Reason: "unterminated JSON array"}
		}
	}
	return nil
}

// canonicalFoldJSONKey normalizes s by replacing every rune with the minimum
// rune in its unicode.SimpleFold equivalence cycle, matching encoding/json's
// case/Unicode-folding key matcher so duplicate or case-colliding keys are
// rejected consistently with internal/mcp (T-04).
func canonicalFoldJSONKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		minR := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < minR {
				minR = f
			}
		}
		b.WriteRune(minR)
	}
	return b.String()
}
