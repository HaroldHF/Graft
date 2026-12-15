package mcp

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
)

const maxGitCaptureBytes = MaxDiffBytes + 64*1024

var hardenedGitFlags = []string{
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.autocrlf=false",
	"-c", "core.fsmonitor=false",
	"-c", "submodule.recurse=false",
	"-c", "credential.helper=",
	"-c", "protocol.allow=never",
}

// ScratchOption configures a ScratchGitBackend.
type ScratchOption func(*ScratchGitBackend)

// WithGitBinary overrides the git executable path used by ScratchGitBackend.
func WithGitBinary(gitBin string) ScratchOption {
	return func(b *ScratchGitBackend) {
		if strings.TrimSpace(gitBin) != "" {
			b.gitBin = gitBin
		}
	}
}

type overlayEntry struct {
	original string
	current  string
	isNew    bool
}

type overlayItem struct {
	relPath  string
	original string
	current  string
	isNew    bool
}

// ScratchGitBackend implements PatchBackend using a thread-safe in-memory session
// overlay and ephemeral scratch directories for hardened git diff + git apply --check.
// It never mutates workspaceRoot.
type ScratchGitBackend struct {
	realRoot string
	gitBin   string

	applyMu sync.Mutex
	mu      sync.RWMutex
	overlay map[string]overlayEntry
}

// Compile-time check that ScratchGitBackend satisfies PatchBackend.
var _ PatchBackend = (*ScratchGitBackend)(nil)

// NewScratchGitBackend constructs a ScratchGitBackend anchored at workspaceRoot.
func NewScratchGitBackend(workspaceRoot string, opts ...ScratchOption) (*ScratchGitBackend, error) {
	realRoot, err := resolveRealRoot(workspaceRoot)
	if err != nil {
		return nil, err
	}
	b := &ScratchGitBackend{
		realRoot: realRoot,
		gitBin:   "git",
		overlay:  make(map[string]overlayEntry),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b, nil
}

// ReadFile returns the session overlay contents if modified/created, or reads the
// file from workspaceRoot through the kernel-contained os.OpenRoot helper.
func (b *ScratchGitBackend) ReadFile(ctx context.Context, rawPath string) ([]byte, error) {
	if ctx == nil {
		return nil, newToolError(CodeInternal, ErrInternal, "context is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	relPath, err := validateToolPathWithRoot(b.realRoot, rawPath, false)
	if err != nil {
		return nil, err
	}

	b.mu.RLock()
	entry, ok := b.overlay[relPath]
	b.mu.RUnlock()
	if ok {
		return []byte(entry.current), nil
	}
	return readFileBounded(b.realRoot, relPath, MaxFileBytes)
}

// FileExists reports whether rawPath exists in the session overlay or on disk.
func (b *ScratchGitBackend) FileExists(ctx context.Context, rawPath string) (bool, error) {
	if ctx == nil {
		return false, newToolError(CodeInternal, ErrInternal, "context is required")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	relPath, err := validateToolPathWithRoot(b.realRoot, rawPath, false)
	if err != nil {
		return false, err
	}

	b.mu.RLock()
	_, exact := b.overlay[relPath]
	collision := exact || hasOverlayCollisionLocked(b.overlay, relPath)
	b.mu.RUnlock()
	if collision {
		return true, nil
	}
	return checkPathExistsInRoot(b.realRoot, relPath)
}

// HasOverlay reports whether rawPath has pending session modifications or creations.
func (b *ScratchGitBackend) HasOverlay(rawPath string) bool {
	relPath, err := validateToolPathWithRoot(b.realRoot, rawPath, false)
	if err != nil {
		return false
	}
	b.mu.RLock()
	_, ok := b.overlay[relPath]
	b.mu.RUnlock()
	return ok
}

// ApplyFile validates and synthesizes a unified diff in an isolated scratch
// directory using hardened git diff + git apply --check and ValidateUnifiedDiff,
// updating (or pruning on revert-to-original) the session overlay atomically
// without holding the read lock across git subprocesses.
func (b *ScratchGitBackend) ApplyFile(ctx context.Context, edit FileEdit) (PatchResult, error) {
	if ctx == nil {
		return PatchResult{}, newToolError(CodeInternal, ErrInternal, "context is required")
	}
	if err := ctx.Err(); err != nil {
		return PatchResult{}, err
	}
	relPath, err := validateToolPathWithRoot(b.realRoot, edit.RelPath, true)
	if err != nil {
		return PatchResult{}, err
	}
	if len(edit.OldContent) > MaxFileBytes {
		return PatchResult{}, newToolError(CodePayloadTooLarge, ErrPayloadTooLarge, fmt.Sprintf("base content (%d bytes) exceeds %d byte limit", len(edit.OldContent), MaxFileBytes))
	}
	if strings.ContainsRune(edit.OldContent, '\x00') {
		return PatchResult{}, newToolError(CodeBinaryFile, ErrBinaryFile, "base content must not contain NUL bytes")
	}
	if len(edit.NewContent) > MaxFileBytes {
		return PatchResult{}, newToolError(CodePayloadTooLarge, ErrPayloadTooLarge, fmt.Sprintf("edited content (%d bytes) exceeds %d byte limit", len(edit.NewContent), MaxFileBytes))
	}
	if strings.ContainsRune(edit.NewContent, '\x00') {
		return PatchResult{}, newToolError(CodeBinaryFile, ErrBinaryFile, "edited content must not contain NUL bytes")
	}

	b.applyMu.Lock()
	defer b.applyMu.Unlock()

	b.mu.RLock()
	existing, ok := b.overlay[relPath]
	collision := hasOverlayCollisionLocked(b.overlay, relPath)
	var nextEntry overlayEntry
	if ok {
		if edit.IsNew {
			b.mu.RUnlock()
			return PatchResult{}, newToolError(CodeFileExists, ErrFileExists, fmt.Sprintf("file %q already exists in session overlay", relPath))
		}
		if existing.current != edit.OldContent {
			b.mu.RUnlock()
			return PatchResult{}, newToolError(CodeInvalidDiff, ErrInvalidDiff, fmt.Sprintf("overlay conflict on %q: base content changed", relPath))
		}
		nextEntry = overlayEntry{
			original: existing.original,
			current:  edit.NewContent,
			isNew:    existing.isNew,
		}
	} else {
		if edit.IsNew {
			if collision {
				b.mu.RUnlock()
				return PatchResult{}, newToolError(CodeFileExists, ErrFileExists, fmt.Sprintf("path %q conflicts with an existing session overlay entry", relPath))
			}
			b.mu.RUnlock()
			exists, err := checkPathExistsInRoot(b.realRoot, relPath)
			if err != nil {
				return PatchResult{}, err
			}
			if exists {
				return PatchResult{}, newToolError(CodeFileExists, ErrFileExists, fmt.Sprintf("file %q already exists on disk", relPath))
			}
			nextEntry = overlayEntry{
				original: "",
				current:  edit.NewContent,
				isNew:    true,
			}
			b.mu.RLock()
		} else {
			nextEntry = overlayEntry{
				original: edit.OldContent,
				current:  edit.NewContent,
				isNew:    false,
			}
		}
	}

	revertedToOriginal := !nextEntry.isNew && nextEntry.original == nextEntry.current
	candidateItems := make([]overlayItem, 0, len(b.overlay)+1)
	for rel, ent := range b.overlay {
		if rel == relPath {
			continue
		}
		if !ent.isNew && ent.original == ent.current {
			continue
		}
		candidateItems = append(candidateItems, overlayItem{
			relPath:  rel,
			original: ent.original,
			current:  ent.current,
			isNew:    ent.isNew,
		})
	}
	if !revertedToOriginal {
		candidateItems = append(candidateItems, overlayItem{
			relPath:  relPath,
			original: nextEntry.original,
			current:  nextEntry.current,
			isNew:    nextEntry.isNew,
		})
	}
	b.mu.RUnlock()

	slices.SortFunc(candidateItems, func(a, b overlayItem) int {
		return cmp.Compare(a.relPath, b.relPath)
	})

	var singleDiff string
	if edit.IsNew || edit.OldContent != edit.NewContent {
		singleDiff, err = b.synthesizeAndValidateDiff(ctx, []overlayItem{
			{
				relPath:  relPath,
				original: edit.OldContent,
				current:  edit.NewContent,
				isNew:    edit.IsNew,
			},
		})
		if err != nil {
			return PatchResult{}, err
		}
		if strings.TrimSpace(singleDiff) != "" {
			if err := ValidateUnifiedDiff(b.realRoot, singleDiff); err != nil {
				return PatchResult{}, err
			}
		}
	}

	// Verify cumulative session diff applies cleanly as well when it differs from singleDiff.
	singleMatchesCum := len(candidateItems) == 1 &&
		candidateItems[0].relPath == relPath &&
		candidateItems[0].isNew == edit.IsNew &&
		candidateItems[0].original == edit.OldContent
	if len(candidateItems) > 0 && !singleMatchesCum {
		cumDiff, err := b.synthesizeAndValidateDiff(ctx, candidateItems)
		if err != nil {
			return PatchResult{}, err
		}
		if strings.TrimSpace(cumDiff) != "" {
			if err := ValidateUnifiedDiff(b.realRoot, cumDiff); err != nil {
				return PatchResult{}, err
			}
		}
	}

	b.mu.Lock()
	if revertedToOriginal {
		delete(b.overlay, relPath)
	} else {
		b.overlay[relPath] = nextEntry
	}
	b.mu.Unlock()

	return PatchResult{
		Diff:         singleDiff,
		BytesWritten: len(edit.NewContent),
	}, nil
}

// SessionDiff synthesizes and validates the cumulative unified diff of all
// session edits and creations against the baseline disk contents.
func (b *ScratchGitBackend) SessionDiff(ctx context.Context) (string, error) {
	if ctx == nil {
		return "", newToolError(CodeInternal, ErrInternal, "context is required")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	b.mu.RLock()
	items := make([]overlayItem, 0, len(b.overlay))
	for rel, ent := range b.overlay {
		if !ent.isNew && ent.original == ent.current {
			continue
		}
		items = append(items, overlayItem{
			relPath:  rel,
			original: ent.original,
			current:  ent.current,
			isNew:    ent.isNew,
		})
	}
	b.mu.RUnlock()

	if len(items) == 0 {
		return "", nil
	}
	slices.SortFunc(items, func(a, b overlayItem) int {
		return cmp.Compare(a.relPath, b.relPath)
	})

	diffText, err := b.synthesizeAndValidateDiff(ctx, items)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(diffText) == "" {
		return "", nil
	}
	if err := ValidateUnifiedDiff(b.realRoot, diffText); err != nil {
		return "", err
	}
	return diffText, nil
}

func hasOverlayCollisionLocked(overlay map[string]overlayEntry, relPath string) bool {
	lowerNew := strings.ToLower(relPath)
	for existing := range overlay {
		lowerExisting := strings.ToLower(existing)
		if lowerExisting == lowerNew {
			return true
		}
		if strings.HasPrefix(lowerExisting, lowerNew+"/") || strings.HasPrefix(lowerNew, lowerExisting+"/") {
			return true
		}
	}
	return false
}

func (b *ScratchGitBackend) synthesizeAndValidateDiff(ctx context.Context, items []overlayItem) (string, error) {
	tmpDir, err := os.MkdirTemp("", "graft-mcp-scratch-*")
	if err != nil {
		return "", newToolError(CodeInternal, ErrInternal, fmt.Sprintf("create scratch dir: %v", err))
	}
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	homeDir := filepath.Join(tmpDir, "home")
	srcDir := filepath.Join(tmpDir, "src")
	chkDir := filepath.Join(tmpDir, "chk")
	for _, dir := range []string{homeDir, srcDir, chkDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", newToolError(CodeInternal, ErrInternal, fmt.Sprintf("create scratch subdir: %v", err))
		}
	}

	srcRoot, err := os.OpenRoot(srcDir)
	if err != nil {
		return "", newToolError(CodeInternal, ErrInternal, fmt.Sprintf("open scratch src root: %v", err))
	}
	defer func() {
		_ = srcRoot.Close()
	}()

	chkRoot, err := os.OpenRoot(chkDir)
	if err != nil {
		return "", newToolError(CodeInternal, ErrInternal, fmt.Sprintf("open scratch check root: %v", err))
	}
	defer func() {
		_ = chkRoot.Close()
	}()

	existingPaths := make([]string, 0, len(items))
	newPaths := make([]string, 0, len(items))
	for _, it := range items {
		if !it.isNew {
			if err := writeScratchFileRoot(srcRoot, it.relPath, it.original); err != nil {
				return "", err
			}
			if err := writeScratchFileRoot(chkRoot, it.relPath, it.original); err != nil {
				return "", err
			}
			existingPaths = append(existingPaths, it.relPath)
		} else {
			newPaths = append(newPaths, it.relPath)
		}
	}

	if _, err := b.runGit(ctx, srcDir, homeDir, nil, "init", "-q", "--template="); err != nil {
		return "", err
	}
	if len(existingPaths) > 0 {
		args := append([]string{"add", "--"}, existingPaths...)
		if _, err := b.runGit(ctx, srcDir, homeDir, nil, args...); err != nil {
			return "", err
		}
	}

	for _, it := range items {
		if err := writeScratchFileRoot(srcRoot, it.relPath, it.current); err != nil {
			return "", err
		}
	}
	if len(newPaths) > 0 {
		args := append([]string{"add", "-N", "--"}, newPaths...)
		if _, err := b.runGit(ctx, srcDir, homeDir, nil, args...); err != nil {
			return "", err
		}
	}

	diffText, err := b.runGit(ctx, srcDir, homeDir, nil, "diff", "--no-ext-diff")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(diffText) == "" {
		return "", nil
	}
	if len(diffText) > MaxDiffBytes {
		return "", &ToolError{
			Code:    CodeInvalidDiff,
			Message: fmt.Sprintf("synthesized diff (%d bytes) exceeds %d byte limit", len(diffText), MaxDiffBytes),
			Err:     errors.Join(ErrInvalidDiff, ErrPayloadTooLarge),
		}
	}

	if _, err := b.runGit(ctx, chkDir, homeDir, nil, "init", "-q", "--template="); err != nil {
		return "", err
	}
	if _, err := b.runGit(ctx, chkDir, homeDir, []byte(diffText), "apply", "--check", "-"); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", err
		}
		return "", newToolError(CodeInvalidDiff, ErrInvalidDiff, fmt.Sprintf("git apply --check failed: %v", err))
	}

	return diffText, nil
}

func (b *ScratchGitBackend) runGit(ctx context.Context, workDir, homeDir string, stdin []byte, args ...string) (string, error) {
	fullArgs := make([]string, 0, len(hardenedGitFlags)+len(args))
	fullArgs = append(fullArgs, hardenedGitFlags...)
	fullArgs = append(fullArgs, args...)

	//nolint:gosec // G204: git binary and hardened flags are controlled; paths are validated by ValidateToolPath and separated via '--'.
	cmd := exec.CommandContext(ctx, b.gitBin, fullArgs...)
	cmd.Dir = workDir
	cmd.Env = buildScratchGitEnv(homeDir)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}

	stdout := &limitedBuffer{limit: maxGitCaptureBytes}
	stderr := &limitedBuffer{limit: maxGitCaptureBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail == "" {
			detail = err.Error()
		}
		return "", newToolError(CodeInternal, ErrInternal, fmt.Sprintf("scratch git command failed: %s", detail))
	}
	return stdout.String(), nil
}

func buildScratchGitEnv(homeDir string) []string {
	env := make([]string, 0, 11)
	allowKeys := []string{"PATH"}
	if runtime.GOOS == "windows" {
		allowKeys = append(allowKeys, "SYSTEMROOT", "COMSPEC", "TEMP", "TMP")
	}
	for _, k := range allowKeys {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			env = append(env, k+"="+v)
		}
	}
	env = append(env,
		"HOME="+homeDir,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_LITERAL_PATHSPECS=1",
	)
	return env
}

func writeScratchFileRoot(root *os.Root, relSlash, content string) error {
	relOS := filepath.FromSlash(relSlash)
	parentSlash := path.Dir(relSlash)
	if parentSlash != "." {
		if err := root.MkdirAll(filepath.FromSlash(parentSlash), 0o750); err != nil {
			return newToolError(CodeInternal, ErrInternal, fmt.Sprintf("create scratch parent dir: %v", err))
		}
	}
	if err := root.WriteFile(relOS, []byte(content), 0o600); err != nil {
		return newToolError(CodeInternal, ErrInternal, fmt.Sprintf("write scratch file: %v", err))
	}
	return nil
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() < b.limit {
		remain := b.limit - b.buf.Len()
		if len(p) <= remain {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:remain])
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	return b.buf.String()
}
