// Package ast implements the worker-host pure-Go Tree-sitter AST indexer and
// token-budgeted Repository Map generator (FR-06, NFR-05, NFR-06, NFR-10,
// ADR-003, T-06).
//
// All usage of github.com/odvcencio/gotreesitter (pre-1.0) is strictly
// encapsulated inside this package behind the ASTIndexer interface.
package ast

import "context"

// Language identifies a source language supported by the AST indexer.
type Language string

const (
	// LangGo identifies Go source files (.go).
	LangGo Language = "go"
	// LangTypeScript identifies TypeScript source files (.ts).
	LangTypeScript Language = "typescript"
	// LangTSX identifies TypeScript JSX source files (.tsx).
	LangTSX Language = "tsx"
	// LangPython identifies Python source files (.py).
	LangPython Language = "python"
)

// SymbolKind classifies an extracted structural declaration.
type SymbolKind string

const (
	// KindPackage represents a Go package declaration.
	KindPackage SymbolKind = "package"
	// KindModule represents a module/namespace declaration.
	KindModule SymbolKind = "module"
	// KindFunction represents a top-level or module-scoped function declaration.
	KindFunction SymbolKind = "function"
	// KindMethod represents a method bound to a receiver, struct, class, or interface.
	KindMethod SymbolKind = "method"
	// KindStruct represents a struct declaration.
	KindStruct SymbolKind = "struct"
	// KindClass represents a class declaration.
	KindClass SymbolKind = "class"
	// KindInterface represents an interface declaration.
	KindInterface SymbolKind = "interface"
	// KindType represents a named type alias or type definition.
	KindType SymbolKind = "type"
	// KindEnum represents an enum declaration.
	KindEnum SymbolKind = "enum"
)

// Symbol holds extracted metadata for a single source declaration.
type Symbol struct {
	Kind      SymbolKind
	Name      string
	Parent    string
	Signature string
	Exported  bool
	StartLine int
	EndLine   int
}

// FileSymbols holds all extracted AST metadata for a single indexed source file.
type FileSymbols struct {
	RelPath       string
	Language      Language
	Package       string
	SizeBytes     int64
	Symbols       []Symbol
	HasParseError bool
	ParseNote     string
}

// IndexStats captures deterministic scan, skip, and parse counters for auditing
// Worker Host OOM guardrails (T-06, NFR-06).
type IndexStats struct {
	ScannedFiles       int
	IndexedFiles       int
	TotalSymbols       int
	SkippedOversized   int
	SkippedBinary      int
	SkippedSymlink     int
	SkippedIgnored     int
	SkippedUnsupported int
	SkippedMaxFiles    int
	TruncatedSymbols   int
	FileCapReached     bool
	SymbolCapReached   bool
	ParseTimeouts      int
	ParseMemoryBudgets int
	ParseErrors        int
	OversizedPaths     []string
}

// RepoIndex is the deterministic, sorted in-memory AST index for a repository.
type RepoIndex struct {
	Files []FileSymbols
	Stats IndexStats
}

// ASTIndexer indexes source files and repositories using pure-Go Tree-sitter
// grammars behind a narrow consumer boundary (ADR-003).
type ASTIndexer interface {
	// IndexRepo walks rootDir, enforces pre-parse OOM and symlink guardrails,
	// indexes supported source files with bounded concurrency, and returns a
	// deterministically sorted RepoIndex.
	IndexRepo(ctx context.Context, rootDir string) (*RepoIndex, error)

	// IndexFile validates containment of relPath within rootDir, enforces all
	// pre-parse guardrails, and extracts symbols for a single source file.
	IndexFile(ctx context.Context, rootDir, relPath string) (FileSymbols, error)
}

// RepoMapRequest configures relevance ranking and token-budget scoping for BuildRepoMap.
type RepoMapRequest struct {
	// TokenBudget is the maximum estimated token budget (bytes/4). Defaults to
	// DefaultTokenBudget (3,000) when zero; rejected if > HardTokenCeiling (6,000).
	TokenBudget int
	// HintPaths lists repository-relative paths or path fragments referenced in
	// an issue or CI failure to prioritize in the map.
	HintPaths []string
	// HintSymbols lists symbol or identifier names referenced in an issue or CI
	// failure to prioritize in the map.
	HintSymbols []string
	// QueryText is optional free-form text (e.g., issue title/body or CI failure
	// excerpt) from which path and identifier hints are extracted automatically.
	QueryText string
}

// RepoMap is a rendered, token-budgeted Repository Map suitable for LLM prompts.
type RepoMap struct {
	Content         string
	EstimatedTokens int
	IncludedFiles   int
	IncludedSymbols int
	OmittedFiles    int
	Truncated       bool
	RankedPaths     []string
}
