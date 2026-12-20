package ast

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	gitShortAliasRe   = regexp.MustCompile(`(?i)^git~[0-9]+$`)
	errFileCapReached = errors.New("ast max files cap reached")
)

type ignoredDirMatcher struct {
	names []string
}

func newIgnoredDirMatcher(dirs []string) ignoredDirMatcher {
	names := make([]string, 0, len(dirs)+1)
	hasGit := false
	for _, d := range dirs {
		trimmed := strings.TrimSpace(d)
		if trimmed == "" {
			continue
		}
		if strings.EqualFold(trimmed, ".git") {
			hasGit = true
		}
		names = append(names, trimmed)
	}
	if !hasGit {
		names = append(names, ".git")
	}
	return ignoredDirMatcher{names: names}
}

// isIgnoredSegment reports whether a single directory name matches any ignored
// directory case-insensitively (plus trailing dots/spaces and Windows 8.3
// aliases like GIT~1 for .git).
func (m ignoredDirMatcher) isIgnoredSegment(seg string) bool {
	trimmed := strings.TrimRight(seg, ". ")
	if strings.EqualFold(trimmed, ".git") || gitShortAliasRe.MatchString(trimmed) {
		return true
	}
	for _, name := range m.names {
		if strings.EqualFold(trimmed, name) {
			return true
		}
	}
	return false
}

// isSymlinkOrReparse reports whether mode or fullPath indicates a POSIX symlink
// or a Windows reparse point / NTFS junction. Any ModeSymlink or ModeIrregular
// entry is treated fail-closed as unsafe; when fullPath is provided, os.Readlink
// provides defense-in-depth detection on directory/non-regular entries (ADR-003, T-05).
func isSymlinkOrReparse(mode fs.FileMode, fullPath string) bool {
	if mode&(os.ModeSymlink|fs.ModeIrregular) != 0 {
		return true
	}
	if fullPath != "" {
		if _, err := os.Readlink(fullPath); err == nil {
			return true
		}
	}
	return false
}

func isWindowsReservedDeviceName(seg string) bool {
	base := seg
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		base = base[:dot]
	}
	switch strings.ToUpper(base) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}

func validatePathSegment(seg string) error {
	if strings.ContainsRune(seg, ':') {
		return fmt.Errorf("%w: segment %q contains forbidden colon", ErrInvalidInput, seg)
	}
	if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
		return fmt.Errorf("%w: segment %q has forbidden trailing dot or space", ErrInvalidInput, seg)
	}
	if isWindowsReservedDeviceName(seg) {
		return fmt.Errorf("%w: segment %q is a reserved Windows device name", ErrInvalidInput, seg)
	}
	return nil
}

func checkIgnoredSegments(segs []string, ignored ignoredDirMatcher) error {
	for i, seg := range segs {
		isLast := i == len(segs)-1
		trimmed := strings.TrimRight(seg, ". ")
		if strings.EqualFold(trimmed, ".git") || gitShortAliasRe.MatchString(trimmed) {
			return fmt.Errorf("%w: %s", ErrIgnoredPath, seg)
		}
		if !isLast && ignored.isIgnoredSegment(seg) {
			return fmt.Errorf("%w: %s", ErrIgnoredPath, seg)
		}
	}
	return nil
}

func resolveRealRoot(rootDir string) (string, error) {
	if strings.TrimSpace(rootDir) == "" || strings.ContainsRune(rootDir, '\x00') {
		return "", fmt.Errorf("%w: rootDir must be a non-empty path without NUL bytes", ErrInvalidInput)
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return "", fmt.Errorf("%w: resolve rootDir: %w", ErrInvalidInput, err)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", fmt.Errorf("eval rootDir symlinks: %w", err)
	}
	info, err := os.Stat(realRoot)
	if err != nil {
		return "", fmt.Errorf("stat rootDir: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: rootDir must be a directory", ErrInvalidInput)
	}
	return filepath.Clean(realRoot), nil
}

func isAbsoluteAnyOS(target string) bool {
	if target == "" {
		return false
	}
	if filepath.IsAbs(target) || strings.HasPrefix(target, "/") || strings.HasPrefix(target, `\`) {
		return true
	}
	if len(target) >= 2 && target[1] == ':' {
		c := target[0]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
			return true
		}
	}
	return false
}

func isWithinRoot(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// validateAndResolveFile enforces defense-in-depth containment of relPath inside
// realRoot: rejecting empty/NUL/absolute/drive/UNC/traversal paths, Windows ADS/
// trailing-dot-or-space/reserved DOS device segments, ignored directory segments
// (both pre-Lstat and post-EvalSymlinks canonical segments), and any symlink or
// Windows NTFS junction along the path. It returns the canonical slash relative path.
func validateAndResolveFile(realRoot, relPath string, ignored ignoredDirMatcher) (normRel string, info os.FileInfo, err error) {
	if strings.TrimSpace(relPath) == "" || strings.ContainsRune(relPath, '\x00') {
		return "", nil, fmt.Errorf("%w: relPath must be non-empty without NUL bytes", ErrInvalidInput)
	}
	if isAbsoluteAnyOS(relPath) {
		return "", nil, fmt.Errorf("%w: absolute path is forbidden", ErrPathOutsideRoot)
	}

	slash := strings.ReplaceAll(relPath, `\`, "/")
	rawSegs := strings.Split(slash, "/")
	cleanSegs := make([]string, 0, len(rawSegs))
	for _, seg := range rawSegs {
		switch seg {
		case "", ".":
			continue
		case "..":
			return "", nil, fmt.Errorf("%w: path traversal is forbidden", ErrPathOutsideRoot)
		default:
			if segErr := validatePathSegment(seg); segErr != nil {
				return "", nil, segErr
			}
			cleanSegs = append(cleanSegs, seg)
		}
	}
	if len(cleanSegs) == 0 {
		return "", nil, fmt.Errorf("%w: relPath resolves to root directory", ErrInvalidInput)
	}

	// Pre-Lstat check against ignored directory segments and .git aliases.
	if err := checkIgnoredSegments(cleanSegs, ignored); err != nil {
		return "", nil, err
	}

	// Walk every segment from realRoot downward using os.Lstat + os.Readlink so
	// symlinks and Windows NTFS directory junctions are blocked before EvalSymlinks.
	cur := realRoot
	var lastInfo os.FileInfo
	for i, seg := range cleanSegs {
		cur = filepath.Join(cur, seg)
		linfo, lerr := os.Lstat(cur)
		if lerr != nil {
			return "", nil, fmt.Errorf("stat %q: %w", strings.Join(cleanSegs[:i+1], "/"), lerr)
		}
		if isSymlinkOrReparse(linfo.Mode(), cur) {
			return "", nil, fmt.Errorf("%w: %s", ErrSymlinkForbidden, strings.Join(cleanSegs[:i+1], "/"))
		}
		if i < len(cleanSegs)-1 && !linfo.IsDir() {
			return "", nil, fmt.Errorf("%w: intermediate segment %q is not a directory", ErrInvalidInput, seg)
		}
		lastInfo = linfo
	}

	if lastInfo.IsDir() {
		return "", nil, fmt.Errorf("%w: target path is a directory", ErrInvalidInput)
	}
	if !lastInfo.Mode().IsRegular() {
		return "", nil, fmt.Errorf("%w: target path is not a regular file", ErrInvalidInput)
	}

	evalPath, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return "", nil, fmt.Errorf("eval symlinks for target: %w", err)
	}
	evalPath = filepath.Clean(evalPath)
	if !isWithinRoot(realRoot, evalPath) {
		return "", nil, fmt.Errorf("%w: resolved path outside root", ErrPathOutsideRoot)
	}

	// Re-validate canonical post-EvalSymlinks relative segments so Windows 8.3
	// short names (e.g. NODE_M~1 or 4-collision .git hash aliases like GIxxxx~1)
	// cannot bypass ignored-directory or .git blocks (T-05).
	canonRelOS, err := filepath.Rel(realRoot, evalPath)
	if err != nil {
		return "", nil, fmt.Errorf("%w: compute canonical relative path: %w", ErrPathOutsideRoot, err)
	}
	if canonRelOS == "." || canonRelOS == ".." || strings.HasPrefix(canonRelOS, ".."+string(filepath.Separator)) {
		return "", nil, fmt.Errorf("%w: canonical path outside root", ErrPathOutsideRoot)
	}
	canonSlash := filepath.ToSlash(canonRelOS)
	canonSegs := strings.Split(canonSlash, "/")
	if len(canonSegs) == 0 {
		return "", nil, fmt.Errorf("%w: canonical path is empty", ErrInvalidInput)
	}
	for _, seg := range canonSegs {
		if seg == "" || seg == "." || seg == ".." {
			return "", nil, fmt.Errorf("%w: invalid canonical path segment", ErrPathOutsideRoot)
		}
	}
	if err := checkIgnoredSegments(canonSegs, ignored); err != nil {
		return "", nil, err
	}

	return canonSlash, lastInfo, nil
}

type candidateFile struct {
	relPath   string
	language  Language
	sizeBytes int64
}

// collectCandidates walks realRoot deterministically while honoring context
// cancellation and enforcing pre-parse directory, symlink/junction, language,
// file-size, and file-count guardrails before any file content is opened (T-06).
func collectCandidates(ctx context.Context, realRoot string, cfg Config, ignored ignoredDirMatcher) ([]candidateFile, IndexStats, error) {
	var candidates []candidateFile
	var stats IndexStats

	err := filepath.WalkDir(realRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if p != realRoot && errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if p == realRoot {
			return nil
		}

		name := d.Name()
		entryType := d.Type()

		// Fast pre-check for symlinks and Windows NTFS junctions before Lstat/recursion.
		if isSymlinkOrReparse(entryType, "") {
			stats.SkippedSymlink++
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if d.IsDir() {
			// Always verify directories via Lstat + Readlink so OS reparse points
			// (such as Windows NTFS junctions where DirEntry.Type may report ModeDir)
			// are skipped without ever descending into them.
			linfo, lerr := os.Lstat(p)
			if lerr != nil {
				if errors.Is(lerr, os.ErrNotExist) {
					return filepath.SkipDir
				}
				return lerr
			}
			if isSymlinkOrReparse(linfo.Mode(), p) {
				stats.SkippedSymlink++
				return filepath.SkipDir
			}
			if ignored.isIgnoredSegment(name) {
				stats.SkippedIgnored++
				return filepath.SkipDir
			}
			return nil
		}

		// Re-check via Lstat + Readlink to enforce regular-file and pre-parse byte cap
		// without following symlinks or opening oversized files (T-06).
		linfo, lerr := os.Lstat(p)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				return nil
			}
			return lerr
		}
		if isSymlinkOrReparse(linfo.Mode(), p) {
			stats.SkippedSymlink++
			return nil
		}
		if !linfo.Mode().IsRegular() {
			return nil
		}

		stats.ScannedFiles++

		relOS, relErr := filepath.Rel(realRoot, p)
		if relErr != nil {
			return relErr
		}
		relSlash := filepath.ToSlash(relOS)

		// Skip files named .git or matching Windows 8.3 alias (e.g., gitdir pointer file).
		trimmedName := strings.TrimRight(name, ". ")
		if strings.EqualFold(trimmedName, ".git") || gitShortAliasRe.MatchString(trimmedName) {
			stats.SkippedIgnored++
			return nil
		}

		lang, ok := DetectLanguage(relSlash)
		if !ok {
			stats.SkippedUnsupported++
			return nil
		}

		if linfo.Size() > cfg.MaxFileBytes {
			stats.SkippedOversized++
			if len(stats.OversizedPaths) < MaxOversizedPathsRecorded {
				stats.OversizedPaths = append(stats.OversizedPaths, relSlash)
			}
			return nil
		}

		if len(candidates) >= cfg.MaxFiles {
			stats.SkippedMaxFiles++
			stats.FileCapReached = true
			return errFileCapReached
		}

		candidates = append(candidates, candidateFile{
			relPath:   relSlash,
			language:  lang,
			sizeBytes: linfo.Size(),
		})
		return nil
	})
	if err != nil && !errors.Is(err, errFileCapReached) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, IndexStats{}, ctxErr
		}
		return nil, IndexStats{}, fmt.Errorf("walk repository: %w", err)
	}

	slices.SortFunc(candidates, func(a, b candidateFile) int {
		return cmp.Compare(a.relPath, b.relPath)
	})
	slices.Sort(stats.OversizedPaths)

	return candidates, stats, nil
}

// readSourceBounded opens relPath strictly within root (kernel-contained via
// os.Root so symlinks/junctions cannot escape rootDir), verifies file identity
// and regular-file bounds against Lstat->Open TOCTOU races, and rejects binary
// files containing NUL bytes anywhere in the loaded buffer (T-05, T-06, NFR-06).
func readSourceBounded(root *os.Root, relPath string, maxBytes int64) ([]byte, error) {
	relOS := filepath.FromSlash(relPath)

	linfo, err := root.Lstat(relOS)
	if err != nil {
		return nil, fmt.Errorf("lstat source file: %w", err)
	}
	if isSymlinkOrReparse(linfo.Mode(), "") {
		return nil, fmt.Errorf("%w: %s", ErrSymlinkForbidden, relPath)
	}
	if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: not a regular file", ErrInvalidInput)
	}
	if linfo.Size() > maxBytes {
		return nil, fmt.Errorf("%w: %d bytes > limit %d", ErrFileTooLarge, linfo.Size(), maxBytes)
	}

	f, err := root.Open(relOS)
	if err != nil {
		return nil, fmt.Errorf("open source file: %w", err)
	}
	defer func() {
		_ = f.Close()
	}()

	// Re-check file identity, type, and size on the open descriptor before allocating memory.
	finfo, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat open source file: %w", err)
	}
	if !finfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: not a regular file", ErrInvalidInput)
	}
	if !os.SameFile(linfo, finfo) {
		return nil, fmt.Errorf("%w: file identity changed between lstat and open", ErrSymlinkForbidden)
	}
	if finfo.Size() > maxBytes {
		return nil, fmt.Errorf("%w: %d bytes > limit %d", ErrFileTooLarge, finfo.Size(), maxBytes)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read source file: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: file grew past limit %d during read", ErrFileTooLarge, maxBytes)
	}
	if isBinaryContent(data) {
		return nil, ErrBinaryFile
	}
	return data, nil
}

func isBinaryContent(data []byte) bool {
	return bytes.IndexByte(data, 0x00) >= 0
}
