package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/HaroldHF/Graft/internal/ast"
)

// ServerOption configures an in-process MCP Server.
type ServerOption func(*Server)

// WithPatchBackend overrides the PatchBackend used for file reads, edits, and diffs.
func WithPatchBackend(backend PatchBackend) ServerOption {
	return func(s *Server) {
		if backend != nil {
			s.backend = backend
		}
	}
}

// Server is an in-process MCP JSON-RPC 2.0 and typed Go tool dispatcher.
type Server struct {
	realRoot string
	indexer  ast.ASTIndexer
	backend  PatchBackend
	session  *EditSession
}

// NewServer creates an in-process MCP Server bound to workspaceRoot.
func NewServer(workspaceRoot string, indexer ast.ASTIndexer, opts ...ServerOption) (*Server, error) {
	realRoot, err := resolveRealRoot(workspaceRoot)
	if err != nil {
		return nil, err
	}

	s := &Server{
		realRoot: realRoot,
		indexer:  indexer,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}

	if s.backend == nil {
		s.backend, err = NewScratchGitBackend(realRoot)
		if err != nil {
			return nil, err
		}
	}
	session, err := NewEditSession(realRoot, s.backend)
	if err != nil {
		return nil, err
	}
	s.session = session
	return s, nil
}

// ListTools returns the canonical MCP tool schemas supported by this server.
func (s *Server) ListTools() []ToolDefinition {
	return ToolDefinitions()
}

// SessionDiff returns the cumulative validated unified diff of all session edits.
func (s *Server) SessionDiff(ctx context.Context) (string, error) {
	if ctx == nil {
		return "", newToolError(CodeInternal, ErrInternal, "context is required")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return s.session.SessionDiff(ctx)
}

// CallTool validates rawEnvelope via ValidateMCPToolCall and executes the tool.
func (s *Server) CallTool(ctx context.Context, rawEnvelope []byte) (ToolResult, error) {
	if ctx == nil {
		return ToolResult{}, newToolError(CodeInternal, ErrInternal, "context is required")
	}
	if err := ctx.Err(); err != nil {
		return ToolResult{}, err
	}

	call, err := ValidateMCPToolCall(rawEnvelope)
	if err != nil {
		return ToolResult{}, err
	}
	return s.ExecuteToolCall(ctx, call)
}

// ExecuteToolCall validates a typed ToolCall and executes it against the server.
// Issues #17 and #18 can call this directly after parsing/inspecting ToolCall.
func (s *Server) ExecuteToolCall(ctx context.Context, call ToolCall) (ToolResult, error) {
	if ctx == nil {
		return ToolResult{}, newToolError(CodeInternal, ErrInternal, "context is required")
	}
	if err := ctx.Err(); err != nil {
		return ToolResult{}, err
	}

	if !isKnownTool(call.Name) {
		return ToolResult{}, newToolError(CodeUnknownTool, ErrUnknownTool, fmt.Sprintf("unknown tool %q", call.Name))
	}
	if strings.TrimSpace(call.Path) == "" || strings.ContainsRune(call.Path, '\x00') {
		return ToolResult{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, fmt.Sprintf("%s requires a non-empty string 'path' without NUL bytes", call.Name))
	}

	switch call.Name {
	case ToolReadFile:
		if call.StartLine < 0 || call.EndLine < 0 || (call.StartLine > 0 && call.EndLine > 0 && call.EndLine < call.StartLine) {
			return ToolResult{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, "invalid read_file line range")
		}
		res, err := s.session.ReadFile(ctx, call.Path, call.StartLine, call.EndLine)
		if err != nil {
			return ToolResult{}, err
		}
		res.Text, err = marshalResultText(res)
		return res, err

	case ToolListSymbols:
		res, err := s.listSymbols(ctx, call.Path)
		if err != nil {
			return ToolResult{}, err
		}
		res.Text, err = marshalResultText(res)
		return res, err

	case ToolSearchReplace:
		if call.Search == "" {
			return ToolResult{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, "search_replace requires a non-empty 'search' string")
		}
		res, err := s.session.SearchReplace(ctx, call.Path, call.Search, call.Replace)
		if err != nil {
			return ToolResult{}, err
		}
		res.Text, err = marshalResultText(res)
		return res, err

	case ToolCreateFile:
		if len(call.Content) > MaxFileBytes {
			return ToolResult{}, newToolError(CodePayloadTooLarge, ErrPayloadTooLarge, fmt.Sprintf("file content (%d bytes) exceeds %d byte limit", len(call.Content), MaxFileBytes))
		}
		res, err := s.session.CreateFile(ctx, call.Path, call.Content)
		if err != nil {
			return ToolResult{}, err
		}
		res.Text, err = marshalResultText(res)
		return res, err

	default:
		return ToolResult{}, newToolError(CodeUnknownTool, ErrUnknownTool, fmt.Sprintf("unknown tool %q", call.Name))
	}
}

func (s *Server) listSymbols(ctx context.Context, rawPath string) (ToolResult, error) {
	if s.indexer == nil {
		return ToolResult{}, newToolError(CodeInternal, ErrInternal, "AST indexer is not configured")
	}

	relPath, err := validateToolPathWithRoot(s.realRoot, rawPath, false)
	if err != nil {
		return ToolResult{}, err
	}

	var fileSyms ast.FileSymbols
	if s.backend.HasOverlay(relPath) {
		data, readErr := s.backend.ReadFile(ctx, relPath)
		if readErr != nil {
			return ToolResult{}, readErr
		}
		if int64(len(data)) > MaxFileBytes {
			return ToolResult{}, newToolError(CodePayloadTooLarge, ErrPayloadTooLarge, fmt.Sprintf("file %q (%d bytes) exceeds %d byte limit", relPath, len(data), MaxFileBytes))
		}
		if isBinaryContent(data) {
			return ToolResult{}, newToolError(CodeBinaryFile, ErrBinaryFile, fmt.Sprintf("file %q appears to be binary", relPath))
		}
		fileSyms, err = s.indexOverlayFile(ctx, relPath, data)
	} else {
		// Enforce MCP's 256 KiB cap pre-parse without reading the file twice.
		if statErr := statFileBounded(s.realRoot, relPath, MaxFileBytes); statErr != nil {
			if !errors.Is(statErr, ErrFileNotFound) {
				return ToolResult{}, statErr
			}
		}
		fileSyms, err = s.indexer.IndexFile(ctx, s.realRoot, relPath)
	}
	if err != nil {
		return ToolResult{}, mapASTError(err)
	}

	syms := make([]Symbol, len(fileSyms.Symbols))
	for i, sym := range fileSyms.Symbols {
		syms[i] = Symbol{
			Kind:      sym.Kind,
			Name:      sym.Name,
			Parent:    sym.Parent,
			Signature: sym.Signature,
			Exported:  sym.Exported,
			StartLine: sym.StartLine,
			EndLine:   sym.EndLine,
		}
	}

	return ToolResult{
		Tool:        ToolListSymbols,
		Path:        relPath,
		Language:    fileSyms.Language,
		Symbols:     syms,
		FileSymbols: &fileSyms,
	}, nil
}

func (s *Server) indexOverlayFile(ctx context.Context, relPath string, data []byte) (ast.FileSymbols, error) {
	tmpDir, err := os.MkdirTemp("", "graft-mcp-ast-*")
	if err != nil {
		return ast.FileSymbols{}, newToolError(CodeInternal, ErrInternal, fmt.Sprintf("create temp dir for AST indexing: %v", err))
	}
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	root, err := os.OpenRoot(tmpDir)
	if err != nil {
		return ast.FileSymbols{}, newToolError(CodeInternal, ErrInternal, fmt.Sprintf("open temp AST root: %v", err))
	}
	defer func() {
		_ = root.Close()
	}()

	parentSlash := path.Dir(relPath)
	if parentSlash != "." {
		if err := root.MkdirAll(filepath.FromSlash(parentSlash), 0o750); err != nil {
			return ast.FileSymbols{}, newToolError(CodeInternal, ErrInternal, fmt.Sprintf("create temp AST parent dir: %v", err))
		}
	}
	if err := root.WriteFile(filepath.FromSlash(relPath), data, 0o600); err != nil {
		return ast.FileSymbols{}, newToolError(CodeInternal, ErrInternal, fmt.Sprintf("write temp AST file: %v", err))
	}
	return s.indexer.IndexFile(ctx, tmpDir, relPath)
}

func mapASTError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*ToolError](err); ok {
		return err
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, os.ErrNotExist):
		return newToolError(CodeFileNotFound, ErrFileNotFound, err.Error())
	case errors.Is(err, ast.ErrFileTooLarge):
		return newToolError(CodePayloadTooLarge, ErrPayloadTooLarge, err.Error())
	case errors.Is(err, ast.ErrBinaryFile):
		return newToolError(CodeBinaryFile, ErrBinaryFile, err.Error())
	case errors.Is(err, ast.ErrSymlinkForbidden):
		return newToolError(CodeSymlinkEscape, ErrSymlinkEscape, err.Error())
	case errors.Is(err, ast.ErrPathOutsideRoot):
		return newToolError(CodePathTraversal, ErrPathTraversal, err.Error())
	case errors.Is(err, ast.ErrIgnoredPath):
		return newToolError(CodeRestrictedPath, ErrRestrictedPath, err.Error())
	case errors.Is(err, ast.ErrUnsupportedLanguage):
		return newToolError(CodeUnsupportedLanguage, ErrUnsupportedLanguage, err.Error())
	case errors.Is(err, ast.ErrInvalidInput):
		return newToolError(CodePathTraversal, ErrPathTraversal, err.Error())
	default:
		return newToolError(CodeInternal, ErrInternal, err.Error())
	}
}

func marshalResultText(res ToolResult) (string, error) {
	var payload any
	switch res.Tool {
	case ToolReadFile:
		payload = struct {
			Tool       string `json:"tool"`
			Path       string `json:"path"`
			Content    string `json:"content"`
			StartLine  int    `json:"start_line"`
			EndLine    int    `json:"end_line"`
			TotalLines int    `json:"total_lines"`
		}{
			Tool:       res.Tool,
			Path:       res.Path,
			Content:    res.Content,
			StartLine:  res.StartLine,
			EndLine:    res.EndLine,
			TotalLines: res.TotalLines,
		}
	case ToolListSymbols:
		syms := res.Symbols
		if syms == nil {
			syms = []Symbol{}
		}
		payload = struct {
			Tool     string       `json:"tool"`
			Path     string       `json:"path"`
			Language ast.Language `json:"language,omitempty"`
			Symbols  []Symbol     `json:"symbols"`
		}{
			Tool:     res.Tool,
			Path:     res.Path,
			Language: res.Language,
			Symbols:  syms,
		}
	default:
		payload = res
	}

	b, err := json.Marshal(payload)
	if err != nil {
		return "", newToolError(CodeInternal, ErrInternal, fmt.Sprintf("marshal tool result: %v", err))
	}
	return string(b), nil
}
