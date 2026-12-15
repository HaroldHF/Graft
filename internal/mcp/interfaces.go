package mcp

import (
	"context"

	"github.com/HaroldHF/Graft/internal/ast"
)

// Symbol is the snake_case MCP DTO for an extracted structural AST symbol.
type Symbol struct {
	Kind      ast.SymbolKind `json:"kind"`
	Name      string         `json:"name"`
	Parent    string         `json:"parent,omitempty"`
	Signature string         `json:"signature,omitempty"`
	Exported  bool           `json:"exported"`
	StartLine int            `json:"start_line"`
	EndLine   int            `json:"end_line"`
}

// ToolResult represents the structured output of an MCP tool execution.
type ToolResult struct {
	Tool         string           `json:"tool"`
	Path         string           `json:"path"`
	Content      string           `json:"content,omitempty"`
	StartLine    int              `json:"start_line,omitempty"`
	EndLine      int              `json:"end_line,omitempty"`
	TotalLines   int              `json:"total_lines,omitempty"`
	Symbols      []Symbol         `json:"symbols,omitempty"`
	Language     ast.Language     `json:"language,omitempty"`
	Diff         string           `json:"diff,omitempty"`
	BytesWritten int              `json:"bytes_written,omitempty"`
	Text         string           `json:"-"`
	FileSymbols  *ast.FileSymbols `json:"-"`
}

// FileEdit describes a candidate file creation or modification to validate and apply.
type FileEdit struct {
	RelPath    string
	OldContent string
	NewContent string
	IsNew      bool
}

// PatchResult contains the synthesized single-turn unified diff and byte size.
type PatchResult struct {
	Diff         string
	BytesWritten int
}

// PatchBackend abstracts reading, existence checks, candidate patch verification,
// and cumulative diff generation away from workspaceRoot so Issue #18 can plug in
// a sandbox-synced backend while tests and default sessions use ScratchGitBackend.
type PatchBackend interface {
	ReadFile(ctx context.Context, relPath string) ([]byte, error)
	FileExists(ctx context.Context, relPath string) (bool, error)
	HasOverlay(relPath string) bool
	ApplyFile(ctx context.Context, edit FileEdit) (PatchResult, error)
	SessionDiff(ctx context.Context) (string, error)
}
