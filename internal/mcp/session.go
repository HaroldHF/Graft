package mcp

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// EditSession manages per-session read tracking and coordinated edits over a PatchBackend.
type EditSession struct {
	realRoot string
	backend  PatchBackend

	editMu    sync.Mutex
	mu        sync.RWMutex
	readFiles map[string]bool
}

// NewEditSession creates a thread-safe EditSession bound to workspaceRoot and backend.
func NewEditSession(workspaceRoot string, backend PatchBackend) (*EditSession, error) {
	realRoot, err := resolveRealRoot(workspaceRoot)
	if err != nil {
		return nil, err
	}
	if backend == nil {
		backend, err = NewScratchGitBackend(realRoot)
		if err != nil {
			return nil, err
		}
	}
	return &EditSession{
		realRoot:  realRoot,
		backend:   backend,
		readFiles: make(map[string]bool),
	}, nil
}

// ReadFile validates rawPath and line bounds, loads bounded contents from the
// backend without blocking behind ongoing edits, marks the canonical path as
// read (unless start_line exceeds total lines), and slices [startLine, endLine].
func (s *EditSession) ReadFile(ctx context.Context, rawPath string, startLine, endLine int) (ToolResult, error) {
	if ctx == nil {
		return ToolResult{}, newToolError(CodeInternal, ErrInternal, "context is required")
	}
	if err := ctx.Err(); err != nil {
		return ToolResult{}, err
	}
	if startLine < 0 || endLine < 0 {
		return ToolResult{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, "start_line and end_line must be >= 1 when specified")
	}
	if startLine > 0 && endLine > 0 && endLine < startLine {
		return ToolResult{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, fmt.Sprintf("end_line (%d) must be >= start_line (%d)", endLine, startLine))
	}

	relPath, err := validateToolPathWithRoot(s.realRoot, rawPath, false)
	if err != nil {
		return ToolResult{}, err
	}

	data, err := s.backend.ReadFile(ctx, relPath)
	if err != nil {
		return ToolResult{}, err
	}
	if int64(len(data)) > MaxFileBytes {
		return ToolResult{}, newToolError(CodePayloadTooLarge, ErrPayloadTooLarge, fmt.Sprintf("file %q (%d bytes) exceeds %d byte limit", relPath, len(data), MaxFileBytes))
	}
	if isBinaryContent(data) {
		return ToolResult{}, newToolError(CodeBinaryFile, ErrBinaryFile, fmt.Sprintf("file %q appears to be binary", relPath))
	}

	fullText := string(data)
	sliced, actualStart, actualEnd, totalLines := sliceLines(fullText, startLine, endLine)

	outOfBoundsEmpty := (totalLines > 0 && startLine > totalLines) || (totalLines == 0 && startLine > 0)
	if !outOfBoundsEmpty {
		s.mu.Lock()
		s.readFiles[relPath] = true
		s.mu.Unlock()
	}

	return ToolResult{
		Tool:       ToolReadFile,
		Path:       relPath,
		Content:    sliced,
		StartLine:  actualStart,
		EndLine:    actualEnd,
		TotalLines: totalLines,
	}, nil
}

// SearchReplace enforces prior read_file(path), non-noop edits, unique exact
// match, and clean diff validation before committing the edit to the backend.
func (s *EditSession) SearchReplace(ctx context.Context, rawPath, search, replace string) (ToolResult, error) {
	if ctx == nil {
		return ToolResult{}, newToolError(CodeInternal, ErrInternal, "context is required")
	}
	if err := ctx.Err(); err != nil {
		return ToolResult{}, err
	}
	if search == "" {
		return ToolResult{}, newToolError(CodeInvalidSchema, ErrInvalidSchema, "search_replace requires a non-empty 'search' string")
	}
	if strings.ContainsRune(search, '\x00') || strings.ContainsRune(replace, '\x00') {
		return ToolResult{}, newToolError(CodeBinaryFile, ErrBinaryFile, "search and replacement text must not contain NUL bytes")
	}
	if search == replace {
		return ToolResult{}, newToolError(CodeInvalidDiff, ErrInvalidDiff, "replacement text is identical to search text; provide a non-empty change")
	}

	relPath, err := validateToolPathWithRoot(s.realRoot, rawPath, true)
	if err != nil {
		return ToolResult{}, err
	}

	s.editMu.Lock()
	defer s.editMu.Unlock()

	s.mu.RLock()
	wasRead := s.readFiles[relPath]
	s.mu.RUnlock()
	if !wasRead {
		return ToolResult{}, newToolError(CodeFileNotRead, ErrFileNotRead, fmt.Sprintf("file %q has not been read yet; call read_file on %q before calling search_replace", relPath, relPath))
	}

	data, err := s.backend.ReadFile(ctx, relPath)
	if err != nil {
		return ToolResult{}, err
	}
	if int64(len(data)) > MaxFileBytes {
		return ToolResult{}, newToolError(CodePayloadTooLarge, ErrPayloadTooLarge, fmt.Sprintf("file %q (%d bytes) exceeds %d byte limit", relPath, len(data), MaxFileBytes))
	}
	if isBinaryContent(data) {
		return ToolResult{}, newToolError(CodeBinaryFile, ErrBinaryFile, fmt.Sprintf("file %q appears to be binary", relPath))
	}

	orig := string(data)
	count := strings.Count(orig, search)
	if count == 0 {
		return ToolResult{}, newToolError(CodeMatchNotFound, ErrMatchNotFound, buildMatchNotFoundFeedback(relPath, orig, search))
	}
	if count > 1 {
		return ToolResult{}, newToolError(CodeAmbiguousMatch, ErrAmbiguousMatch, buildAmbiguousMatchFeedback(relPath, orig, search, count))
	}

	updated := strings.Replace(orig, search, replace, 1)
	if len(updated) > MaxFileBytes {
		return ToolResult{}, newToolError(CodePayloadTooLarge, ErrPayloadTooLarge, fmt.Sprintf("updated file %q (%d bytes) exceeds %d byte limit", relPath, len(updated), MaxFileBytes))
	}

	patchRes, err := s.backend.ApplyFile(ctx, FileEdit{
		RelPath:    relPath,
		OldContent: orig,
		NewContent: updated,
		IsNew:      false,
	})
	if err != nil {
		return ToolResult{}, err
	}

	return ToolResult{
		Tool:         ToolSearchReplace,
		Path:         relPath,
		Diff:         patchRes.Diff,
		BytesWritten: patchRes.BytesWritten,
	}, nil
}

// CreateFile validates a non-existent path and creates a new file in the backend,
// marking it readable for subsequent search_replace calls in the same session.
func (s *EditSession) CreateFile(ctx context.Context, rawPath, content string) (ToolResult, error) {
	if ctx == nil {
		return ToolResult{}, newToolError(CodeInternal, ErrInternal, "context is required")
	}
	if err := ctx.Err(); err != nil {
		return ToolResult{}, err
	}
	if len(content) > MaxFileBytes {
		return ToolResult{}, newToolError(CodePayloadTooLarge, ErrPayloadTooLarge, fmt.Sprintf("file content (%d bytes) exceeds %d byte limit", len(content), MaxFileBytes))
	}
	if strings.ContainsRune(content, '\x00') {
		return ToolResult{}, newToolError(CodeBinaryFile, ErrBinaryFile, "create_file content must not contain NUL bytes")
	}

	relPath, err := validateToolPathWithRoot(s.realRoot, rawPath, true)
	if err != nil {
		return ToolResult{}, err
	}

	s.editMu.Lock()
	defer s.editMu.Unlock()

	exists, err := s.backend.FileExists(ctx, relPath)
	if err != nil {
		return ToolResult{}, err
	}
	if exists {
		return ToolResult{}, newToolError(CodeFileExists, ErrFileExists, fmt.Sprintf("target path %q already exists", relPath))
	}

	patchRes, err := s.backend.ApplyFile(ctx, FileEdit{
		RelPath:    relPath,
		NewContent: content,
		IsNew:      true,
	})
	if err != nil {
		return ToolResult{}, err
	}

	s.mu.Lock()
	s.readFiles[relPath] = true
	s.mu.Unlock()

	return ToolResult{
		Tool:         ToolCreateFile,
		Path:         relPath,
		Diff:         patchRes.Diff,
		BytesWritten: patchRes.BytesWritten,
	}, nil
}

// SessionDiff returns the cumulative validated unified diff of all session edits.
func (s *EditSession) SessionDiff(ctx context.Context) (string, error) {
	if ctx == nil {
		return "", newToolError(CodeInternal, ErrInternal, "context is required")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return s.backend.SessionDiff(ctx)
}

func sliceLines(text string, startLine, endLine int) (sliced string, actualStart, actualEnd, totalLines int) {
	if text == "" {
		return "", 0, 0, 0
	}
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	totalLines = len(lines)
	if totalLines == 0 {
		return "", 0, 0, 0
	}

	if startLine <= 0 && endLine <= 0 {
		return text, 1, totalLines, totalLines
	}

	start := startLine
	if start < 1 {
		start = 1
	}
	if start > totalLines {
		return "", 0, 0, totalLines
	}
	end := endLine
	if end <= 0 || end > totalLines {
		end = totalLines
	}
	if end < start {
		return "", 0, 0, totalLines
	}

	hadTrailingLF := strings.HasSuffix(text, "\n")
	selected := strings.Join(lines[start-1:end], "\n")
	if end < totalLines || hadTrailingLF {
		selected += "\n"
	}
	return selected, start, end, totalLines
}
