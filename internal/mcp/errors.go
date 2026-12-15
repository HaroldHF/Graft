// Package mcp implements the in-process Model Context Protocol (MCP) tool
// dispatcher, JSON-RPC 2.0 server, deterministic path/diff security guardrails,
// and isolated scratch edit backend (FR-07, FR-08, NFR-07, ADR-003).
package mcp

import (
	"errors"
	"fmt"
)

// ErrorCode identifies a deterministic MCP guardrail or execution error.
type ErrorCode string

const (
	// CodeUnknownTool indicates a tool call named an unregistered tool.
	CodeUnknownTool ErrorCode = "ERR_UNKNOWN_TOOL"
	// CodeInvalidSchema indicates malformed JSON or schema validation failure.
	CodeInvalidSchema ErrorCode = "ERR_INVALID_SCHEMA"
	// CodePayloadTooLarge indicates an envelope, file, or diff exceeded size limits.
	CodePayloadTooLarge ErrorCode = "ERR_PAYLOAD_TOO_LARGE"
	// CodePathTraversal indicates path traversal, absolute path, or invalid path syntax.
	CodePathTraversal ErrorCode = "ERR_PATH_TRAVERSAL"
	// CodeSymlinkEscape indicates a symlink, reparse point, junction, or root escape.
	CodeSymlinkEscape ErrorCode = "ERR_SYMLINK_ESCAPE"
	// CodeRestrictedPath indicates access to a protected path (.git, .env, keys, or .github writes).
	CodeRestrictedPath ErrorCode = "ERR_RESTRICTED_PATH"
	// CodeFileNotRead indicates search_replace was called before read_file in the session.
	CodeFileNotRead ErrorCode = "ERR_FILE_NOT_READ"
	// CodeMatchNotFound indicates search_replace found zero exact occurrences of search.
	CodeMatchNotFound ErrorCode = "ERR_MATCH_NOT_FOUND"
	// CodeAmbiguousMatch indicates search_replace matched more than one occurrence of search.
	CodeAmbiguousMatch ErrorCode = "ERR_AMBIGUOUS_MATCH"
	// CodeInvalidDiff indicates a malformed, empty, symlink-mode, or policy-violating unified diff.
	CodeInvalidDiff ErrorCode = "ERR_INVALID_DIFF"
	// CodeFileExists indicates create_file targeted a path that already exists on disk or overlay.
	CodeFileExists ErrorCode = "ERR_FILE_EXISTS"
	// CodeBinaryFile indicates a file or edit payload contains NUL bytes.
	CodeBinaryFile ErrorCode = "ERR_BINARY_FILE"
	// CodeFileNotFound indicates the requested repository file does not exist.
	CodeFileNotFound ErrorCode = "ERR_FILE_NOT_FOUND"
	// CodeUnsupportedLanguage indicates list_symbols was called on an unsupported file type.
	CodeUnsupportedLanguage ErrorCode = "ERR_UNSUPPORTED_LANGUAGE"
	// CodeInternal indicates an unexpected internal server or backend failure.
	CodeInternal ErrorCode = "ERR_INTERNAL"
)

var (
	// ErrUnknownTool indicates a tool call named an unregistered tool.
	ErrUnknownTool = errors.New("unknown mcp tool")
	// ErrInvalidSchema indicates malformed JSON or schema validation failure.
	ErrInvalidSchema = errors.New("invalid mcp tool schema")
	// ErrPayloadTooLarge indicates an envelope, file, or diff exceeded size limits.
	ErrPayloadTooLarge = errors.New("payload exceeds size limit")
	// ErrPathTraversal indicates path traversal, absolute path, or invalid path syntax.
	ErrPathTraversal = errors.New("path traversal or invalid path")
	// ErrSymlinkEscape indicates a symlink, reparse point, junction, or root escape.
	ErrSymlinkEscape = errors.New("symlink or junction escape forbidden")
	// ErrRestrictedPath indicates access to a protected path.
	ErrRestrictedPath = errors.New("restricted repository path")
	// ErrFileNotRead indicates search_replace was called before read_file in the session.
	ErrFileNotRead = errors.New("file must be read before editing")
	// ErrMatchNotFound indicates search_replace found zero exact occurrences of search.
	ErrMatchNotFound = errors.New("search pattern not found")
	// ErrAmbiguousMatch indicates search_replace matched multiple occurrences of search.
	ErrAmbiguousMatch = errors.New("search pattern matched multiple locations")
	// ErrInvalidDiff indicates a malformed or policy-violating unified diff.
	ErrInvalidDiff = errors.New("invalid unified diff")
	// ErrFileExists indicates create_file targeted an existing path.
	ErrFileExists = errors.New("target file already exists")
	// ErrBinaryFile indicates a file or payload contains binary NUL bytes.
	ErrBinaryFile = errors.New("binary file not supported")
	// ErrFileNotFound indicates the target file does not exist.
	ErrFileNotFound = errors.New("file not found")
	// ErrUnsupportedLanguage indicates list_symbols targeted an unsupported source language.
	ErrUnsupportedLanguage = errors.New("unsupported source language")
	// ErrInternal indicates an unexpected internal failure.
	ErrInternal = errors.New("internal mcp error")
)

// ToolError pairs a deterministic MCP ErrorCode with a sentinel error and message.
type ToolError struct {
	Code    ErrorCode
	Message string
	Err     error
}

// Error returns the formatted error string prefixed with its MCP ErrorCode.
func (e *ToolError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return string(e.Code)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Unwrap returns the underlying sentinel or wrapped error.
func (e *ToolError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func newToolError(code ErrorCode, sentinel error, msg string) *ToolError {
	return &ToolError{
		Code:    code,
		Message: msg,
		Err:     sentinel,
	}
}

// CodeOf returns the deterministic MCP ErrorCode associated with err.
func CodeOf(err error) ErrorCode {
	if err == nil {
		return ""
	}
	if te, ok := errors.AsType[*ToolError](err); ok && te.Code != "" {
		return te.Code
	}
	switch {
	case errors.Is(err, ErrUnknownTool):
		return CodeUnknownTool
	case errors.Is(err, ErrInvalidSchema):
		return CodeInvalidSchema
	case errors.Is(err, ErrPayloadTooLarge):
		return CodePayloadTooLarge
	case errors.Is(err, ErrPathTraversal):
		return CodePathTraversal
	case errors.Is(err, ErrSymlinkEscape):
		return CodeSymlinkEscape
	case errors.Is(err, ErrRestrictedPath):
		return CodeRestrictedPath
	case errors.Is(err, ErrFileNotRead):
		return CodeFileNotRead
	case errors.Is(err, ErrMatchNotFound):
		return CodeMatchNotFound
	case errors.Is(err, ErrAmbiguousMatch):
		return CodeAmbiguousMatch
	case errors.Is(err, ErrInvalidDiff):
		return CodeInvalidDiff
	case errors.Is(err, ErrFileExists):
		return CodeFileExists
	case errors.Is(err, ErrBinaryFile):
		return CodeBinaryFile
	case errors.Is(err, ErrFileNotFound):
		return CodeFileNotFound
	case errors.Is(err, ErrUnsupportedLanguage):
		return CodeUnsupportedLanguage
	default:
		return CodeInternal
	}
}
