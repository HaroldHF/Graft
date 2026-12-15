package ast

import "errors"

var (
	// ErrInvalidConfig indicates an invalid or unsafe AST indexer configuration.
	ErrInvalidConfig = errors.New("invalid ast config")
	// ErrInvalidInput indicates a caller passed invalid arguments.
	ErrInvalidInput = errors.New("invalid ast input")
	// ErrPathOutsideRoot indicates a path escapes or resolves outside the repository root.
	ErrPathOutsideRoot = errors.New("path escapes repository root")
	// ErrSymlinkForbidden indicates a path or intermediate directory is a symlink or reparse point.
	ErrSymlinkForbidden = errors.New("symlink or reparse point is forbidden")
	// ErrIgnoredPath indicates a path resides inside an ignored directory.
	ErrIgnoredPath = errors.New("path is inside an ignored directory")
	// ErrUnsupportedLanguage indicates a file extension is not supported by the AST indexer.
	ErrUnsupportedLanguage = errors.New("unsupported source language")
	// ErrFileTooLarge indicates a file exceeds the configured pre-parse byte limit (T-06, NFR-06).
	ErrFileTooLarge = errors.New("file exceeds pre-parse size limit")
	// ErrBinaryFile indicates a file contains binary/NUL bytes and was skipped pre-parse.
	ErrBinaryFile = errors.New("binary file skipped pre-parse")
	// ErrParseTimeout indicates the Tree-sitter parser exceeded its per-file timeout budget.
	ErrParseTimeout = errors.New("ast parse timed out")
	// ErrParseMemoryBudget indicates the Tree-sitter parser exceeded its arena memory budget.
	ErrParseMemoryBudget = errors.New("ast parse exceeded memory budget")
)
