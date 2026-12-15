package mcp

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
	// ToolReadFile reads bounded line ranges from a repository file.
	ToolReadFile = "read_file"
	// ToolListSymbols extracts AST symbols from a single repository file.
	ToolListSymbols = "list_symbols"
	// ToolSearchReplace replaces a single unique substring in a previously read file.
	ToolSearchReplace = "search_replace"
	// ToolCreateFile creates a new non-existent repository file.
	ToolCreateFile = "create_file"

	maxJSONNestingDepth = 32
)

var (
	allowedToolEnvelopeKeys = map[string]struct{}{
		"name":      {},
		"arguments": {},
	}
	allowedReadFileArgKeys = map[string]struct{}{
		"path":       {},
		"start_line": {},
		"end_line":   {},
	}
	allowedListSymbolsArgKeys = map[string]struct{}{
		"path": {},
	}
	allowedSearchReplaceArgKeys = map[string]struct{}{
		"path":    {},
		"search":  {},
		"replace": {},
	}
	allowedCreateFileArgKeys = map[string]struct{}{
		"path":    {},
		"content": {},
	}
)

// PropertySchema describes a single JSON Schema property in an MCP tool inputSchema.
type PropertySchema struct {
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
	Minimum     *int   `json:"minimum,omitempty"`
	MinLength   *int   `json:"minLength,omitempty"`
}

// InputSchema describes the strict JSON Schema for an MCP tool's arguments.
type InputSchema struct {
	Type                 string                    `json:"type"`
	Properties           map[string]PropertySchema `json:"properties"`
	Required             []string                  `json:"required"`
	AdditionalProperties bool                      `json:"additionalProperties"`
}

// ToolDefinition defines a canonical MCP tool exposed by the Graft dispatcher.
type ToolDefinition struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	InputSchema InputSchema `json:"inputSchema"`
}

// ToolCall represents a strictly validated, schema-checked MCP tool invocation.
type ToolCall struct {
	Name      string
	Path      string
	StartLine int
	EndLine   int
	Search    string
	Replace   string
	Content   string
}

// ToolDefinitions returns the canonical MCP tool definitions for Graft.
func ToolDefinitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:        ToolReadFile,
			Description: "Read a repository file (or 1-based inclusive line range) up to 256 KiB.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"path": {
						Type:        "string",
						Description: "Workspace-relative path to the file to read.",
						MinLength:   new(1),
					},
					"start_line": {
						Type:        "integer",
						Description: "Optional 1-based inclusive start line number.",
						Minimum:     new(1),
					},
					"end_line": {
						Type:        "integer",
						Description: "Optional 1-based inclusive end line number (>= start_line).",
						Minimum:     new(1),
					},
				},
				Required:             []string{"path"},
				AdditionalProperties: false,
			},
		},
		{
			Name:        ToolListSymbols,
			Description: "List structural AST symbols (functions, methods, types, classes) in a source file.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"path": {
						Type:        "string",
						Description: "Workspace-relative path to the source file to inspect.",
						MinLength:   new(1),
					},
				},
				Required:             []string{"path"},
				AdditionalProperties: false,
			},
		},
		{
			Name:        ToolSearchReplace,
			Description: "Replace one exact unique substring inside a previously read file.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"path": {
						Type:        "string",
						Description: "Workspace-relative path to an existing file already read via read_file.",
						MinLength:   new(1),
					},
					"search": {
						Type:        "string",
						Description: "Exact non-empty substring appearing exactly once in the target file.",
						MinLength:   new(1),
					},
					"replace": {
						Type:        "string",
						Description: "Replacement text (may be empty to delete the matched block).",
					},
				},
				Required:             []string{"path", "search", "replace"},
				AdditionalProperties: false,
			},
		},
		{
			Name:        ToolCreateFile,
			Description: "Create a new repository file at a validated non-existent path.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"path": {
						Type:        "string",
						Description: "Workspace-relative path for the new file (must not already exist).",
						MinLength:   new(1),
					},
					"content": {
						Type:        "string",
						Description: "Full UTF-8 text content of the new file (<= 256 KiB, no NUL bytes).",
					},
				},
				Required:             []string{"path", "content"},
				AdditionalProperties: false,
			},
		},
	}
}

type rawToolEnvelope struct {
	Name      *string         `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type rawReadFileArgs struct {
	Path      *string         `json:"path"`
	StartLine json.RawMessage `json:"start_line"`
	EndLine   json.RawMessage `json:"end_line"`
}

type rawListSymbolsArgs struct {
	Path *string `json:"path"`
}

type rawSearchReplaceArgs struct {
	Path    *string `json:"path"`
	Search  *string `json:"search"`
	Replace *string `json:"replace"`
}

type rawCreateFileArgs struct {
	Path    *string `json:"path"`
	Content *string `json:"content"`
}

// ValidateMCPToolCall strictly validates a raw JSON tool-call envelope
// ({"name":"...","arguments":{...}}), enforcing the 256 KiB payload cap,
// raw and JSON-escaped NUL-byte rejection, depth limit, exact-case key allowlists,
// duplicate/folded-key rejection, tool allowlist, and per-tool argument schemas.
func ValidateMCPToolCall(rawEnvelope []byte) (ToolCall, error) {
	if len(rawEnvelope) > MaxPayloadBytes {
		return ToolCall{}, newToolError(CodePayloadTooLarge, ErrPayloadTooLarge, fmt.Sprintf("tool envelope size %d bytes exceeds %d byte limit", len(rawEnvelope), MaxPayloadBytes))
	}
	if bytes.IndexByte(rawEnvelope, 0x00) >= 0 {
		return ToolCall{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, "tool envelope must not contain NUL bytes")
	}

	trimmed := bytes.TrimSpace(rawEnvelope)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ToolCall{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, "tool envelope must be a JSON object")
	}

	if err := checkStrictJSONObject(trimmed, allowedToolEnvelopeKeys); err != nil {
		return ToolCall{}, err
	}

	var env rawToolEnvelope
	if err := decodeStrictJSON(trimmed, &env); err != nil {
		return ToolCall{}, err
	}
	if env.Name == nil || strings.TrimSpace(*env.Name) == "" {
		return ToolCall{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, "tool envelope missing non-empty 'name'")
	}

	toolName := *env.Name
	if !isKnownTool(toolName) {
		return ToolCall{}, newToolError(CodeUnknownTool, ErrUnknownTool, fmt.Sprintf("unknown tool %q", toolName))
	}

	argBytes := bytes.TrimSpace(env.Arguments)
	if len(argBytes) == 0 || argBytes[0] != '{' {
		return ToolCall{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, "tool envelope 'arguments' must be a JSON object")
	}

	switch toolName {
	case ToolReadFile:
		return validateReadFileArgs(argBytes)
	case ToolListSymbols:
		return validateListSymbolsArgs(argBytes)
	case ToolSearchReplace:
		return validateSearchReplaceArgs(argBytes)
	case ToolCreateFile:
		return validateCreateFileArgs(argBytes)
	default:
		return ToolCall{}, newToolError(CodeUnknownTool, ErrUnknownTool, fmt.Sprintf("unknown tool %q", toolName))
	}
}

func isKnownTool(name string) bool {
	switch name {
	case ToolReadFile, ToolListSymbols, ToolSearchReplace, ToolCreateFile:
		return true
	default:
		return false
	}
}

func validateReadFileArgs(argBytes []byte) (ToolCall, error) {
	if err := checkStrictJSONObject(argBytes, allowedReadFileArgKeys); err != nil {
		return ToolCall{}, err
	}
	var args rawReadFileArgs
	if err := decodeStrictJSON(argBytes, &args); err != nil {
		return ToolCall{}, err
	}
	if args.Path == nil || strings.TrimSpace(*args.Path) == "" {
		return ToolCall{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, "read_file requires a non-empty string 'path'")
	}
	startLine, err := parseOptionalLineNumber(args.StartLine, "start_line")
	if err != nil {
		return ToolCall{}, err
	}
	endLine, err := parseOptionalLineNumber(args.EndLine, "end_line")
	if err != nil {
		return ToolCall{}, err
	}
	if startLine > 0 && endLine > 0 && endLine < startLine {
		return ToolCall{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, fmt.Sprintf("end_line (%d) must be >= start_line (%d)", endLine, startLine))
	}
	return ToolCall{
		Name:      ToolReadFile,
		Path:      *args.Path,
		StartLine: startLine,
		EndLine:   endLine,
	}, nil
}

func validateListSymbolsArgs(argBytes []byte) (ToolCall, error) {
	if err := checkStrictJSONObject(argBytes, allowedListSymbolsArgKeys); err != nil {
		return ToolCall{}, err
	}
	var args rawListSymbolsArgs
	if err := decodeStrictJSON(argBytes, &args); err != nil {
		return ToolCall{}, err
	}
	if args.Path == nil || strings.TrimSpace(*args.Path) == "" {
		return ToolCall{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, "list_symbols requires a non-empty string 'path'")
	}
	return ToolCall{
		Name: ToolListSymbols,
		Path: *args.Path,
	}, nil
}

func validateSearchReplaceArgs(argBytes []byte) (ToolCall, error) {
	if err := checkStrictJSONObject(argBytes, allowedSearchReplaceArgKeys); err != nil {
		return ToolCall{}, err
	}
	var args rawSearchReplaceArgs
	if err := decodeStrictJSON(argBytes, &args); err != nil {
		return ToolCall{}, err
	}
	if args.Path == nil || strings.TrimSpace(*args.Path) == "" {
		return ToolCall{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, "search_replace requires a non-empty string 'path'")
	}
	if args.Search == nil || *args.Search == "" {
		return ToolCall{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, "search_replace requires a non-empty string 'search'")
	}
	if args.Replace == nil {
		return ToolCall{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, "search_replace requires string 'replace'")
	}
	return ToolCall{
		Name:    ToolSearchReplace,
		Path:    *args.Path,
		Search:  *args.Search,
		Replace: *args.Replace,
	}, nil
}

func validateCreateFileArgs(argBytes []byte) (ToolCall, error) {
	if err := checkStrictJSONObject(argBytes, allowedCreateFileArgKeys); err != nil {
		return ToolCall{}, err
	}
	var args rawCreateFileArgs
	if err := decodeStrictJSON(argBytes, &args); err != nil {
		return ToolCall{}, err
	}
	if args.Path == nil || strings.TrimSpace(*args.Path) == "" {
		return ToolCall{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, "create_file requires a non-empty string 'path'")
	}
	if args.Content == nil {
		return ToolCall{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, "create_file requires string 'content'")
	}
	return ToolCall{
		Name:    ToolCreateFile,
		Path:    *args.Path,
		Content: *args.Content,
	}, nil
}

func parseOptionalLineNumber(raw json.RawMessage, field string) (int, error) {
	if len(raw) == 0 {
		return 0, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return 0, newToolError(CodeInvalidSchema, ErrInvalidSchema, fmt.Sprintf("%s must be an integer >= 1, got null", field))
	}
	var v int
	if err := decodeStrictJSON(trimmed, &v); err != nil {
		return 0, newToolError(CodeInvalidSchema, ErrInvalidSchema, fmt.Sprintf("%s must be an integer >= 1: %v", field, err))
	}
	if v < 1 {
		return 0, newToolError(CodeInvalidSchema, ErrInvalidSchema, fmt.Sprintf("%s must be >= 1", field))
	}
	return v, nil
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return newToolError(CodeInvalidSchema, ErrInvalidSchema, fmt.Sprintf("invalid JSON: %v", err))
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return newToolError(CodeInvalidSchema, ErrInvalidSchema, "trailing data or concatenated JSON values are forbidden")
	}
	return nil
}

var errJSONDepthExceeded = errors.New("JSON nesting depth exceeds limit")

type jsonScanOptions struct {
	strict         bool
	topAllowedKeys map[string]struct{}
}

func checkJSONSyntax(trimmed []byte) error {
	return scanJSONStream(trimmed, jsonScanOptions{strict: false})
}

func checkStrictJSONObject(raw []byte, topAllowedKeys map[string]struct{}) error {
	return scanJSONStream(raw, jsonScanOptions{
		strict:         true,
		topAllowedKeys: topAllowedKeys,
	})
}

func scanJSONStream(raw []byte, opts jsonScanOptions) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := scanJSONValue(dec, 0, opts.strict, opts.topAllowedKeys); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return formatJSONScanError(opts.strict, "trailing data or concatenated JSON values are forbidden")
	}
	return nil
}

func scanJSONValue(dec *json.Decoder, depth int, strict bool, allowedKeys map[string]struct{}) error {
	if depth > maxJSONNestingDepth {
		if !strict {
			return fmt.Errorf("%w (%d)", errJSONDepthExceeded, maxJSONNestingDepth)
		}
		return newToolError(CodeInvalidSchema, ErrInvalidSchema, fmt.Sprintf("JSON nesting depth exceeds %d", maxJSONNestingDepth))
	}
	tok, err := dec.Token()
	if err != nil {
		return formatJSONScanError(strict, fmt.Sprintf("invalid JSON: %v", err))
	}
	if s, ok := tok.(string); ok {
		if strict && strings.ContainsRune(s, '\x00') {
			return newToolError(CodeInvalidSchema, ErrInvalidSchema, "JSON string value must not contain NUL bytes")
		}
		return nil
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		var seenFolded map[string]struct{}
		if strict {
			seenFolded = make(map[string]struct{})
		}
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return formatJSONScanError(strict, fmt.Sprintf("invalid JSON object key: %v", err))
			}
			key, ok := keyTok.(string)
			if !ok {
				return formatJSONScanError(strict, "JSON object key must be a string")
			}
			if strict {
				if strings.ContainsRune(key, '\x00') {
					return newToolError(CodeInvalidSchema, ErrInvalidSchema, "JSON object key must not contain NUL bytes")
				}
				if allowedKeys != nil {
					if _, allowed := allowedKeys[key]; !allowed {
						return newToolError(CodeInvalidSchema, ErrInvalidSchema, fmt.Sprintf("unexpected or non-canonical JSON key %q", key))
					}
				}
				folded := canonicalFoldJSONKey(key)
				if _, exists := seenFolded[folded]; exists {
					return newToolError(CodeInvalidSchema, ErrInvalidSchema, fmt.Sprintf("duplicate or case-colliding JSON key %q is forbidden", key))
				}
				seenFolded[folded] = struct{}{}
			}
			if err := scanJSONValue(dec, depth+1, strict, nil); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim('}') {
			return formatJSONScanError(strict, "unterminated JSON object")
		}
	case '[':
		for dec.More() {
			if err := scanJSONValue(dec, depth+1, strict, nil); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim(']') {
			return formatJSONScanError(strict, "unterminated JSON array")
		}
	}
	return nil
}

func formatJSONScanError(strict bool, msg string) error {
	if strict {
		return newToolError(CodeInvalidSchema, ErrInvalidSchema, msg)
	}
	return errors.New(msg)
}

// canonicalFoldJSONKey normalizes s by replacing every rune with the minimum
// rune in its unicode.SimpleFold equivalence cycle, matching encoding/json's
// case/Unicode-folding key matcher so folded collisions are detected.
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
