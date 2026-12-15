package mcp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// MaxPayloadBytes is the 256 KiB pre-parse limit on raw MCP envelopes (NFR-07, T-07).
	MaxPayloadBytes = 256 * 1024
	// MaxFileBytes is the 256 KiB pre-read/write limit on single repository files (NFR-07, T-07).
	MaxFileBytes = 256 * 1024
	// MaxDiffBytes is the 1 MiB limit on unified diff payloads (NFR-04, FR-10).
	MaxDiffBytes = 1024 * 1024
)

var gitShortAliasRe = regexp.MustCompile(`(?i)^git~[0-9]+$`)

// ValidateToolPath validates rawPath against workspaceRoot containment and MCP
// read/write path policies, returning a canonical slash-separated relative path.
// It handles both existing targets and non-existent target/parent segments cleanly.
func ValidateToolPath(workspaceRoot, rawPath string, isWrite bool) (string, error) {
	realRoot, err := resolveRealRoot(workspaceRoot)
	if err != nil {
		return "", err
	}
	return validateToolPathWithRoot(realRoot, rawPath, isWrite)
}

func validateToolPathWithRoot(realRoot, rawPath string, isWrite bool) (string, error) {
	if strings.TrimSpace(rawPath) == "" || strings.ContainsRune(rawPath, '\x00') {
		return "", newToolError(CodePathTraversal, ErrPathTraversal, "path must be non-empty without NUL bytes")
	}
	if hasControlChars(rawPath) {
		return "", newToolError(CodePathTraversal, ErrPathTraversal, "path must not contain control characters")
	}
	if isAbsoluteAnyOS(rawPath) {
		return "", newToolError(CodePathTraversal, ErrPathTraversal, "absolute or UNC path is forbidden")
	}

	slash := strings.ReplaceAll(rawPath, `\`, "/")
	cleanSegs := make([]string, 0, strings.Count(slash, "/")+1)
	for seg := range strings.SplitSeq(slash, "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			return "", newToolError(CodePathTraversal, ErrPathTraversal, "path traversal '..' is forbidden")
		default:
			if err := validatePathSegment(seg); err != nil {
				return "", err
			}
			cleanSegs = append(cleanSegs, seg)
		}
	}
	if len(cleanSegs) == 0 {
		return "", newToolError(CodePathTraversal, ErrPathTraversal, "path resolves to workspace root")
	}

	// Pre-Lstat policy check before touching the filesystem.
	if err := checkPathPolicy(cleanSegs, isWrite); err != nil {
		return "", err
	}

	// Walk every existing segment from realRoot downward using os.Lstat + os.Readlink
	// so POSIX symlinks and Windows NTFS directory junctions are blocked before EvalSymlinks.
	cur := realRoot
	lastExistingIdx := -1
	lastExistingPath := ""
	for i, seg := range cleanSegs {
		cur = filepath.Join(cur, seg)
		linfo, lerr := os.Lstat(cur)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				break
			}
			return "", newToolError(CodePathTraversal, ErrPathTraversal, fmt.Sprintf("inspect segment %q: %v", strings.Join(cleanSegs[:i+1], "/"), lerr))
		}
		if isSymlinkOrReparse(linfo.Mode(), cur) {
			return "", newToolError(CodeSymlinkEscape, ErrSymlinkEscape, fmt.Sprintf("symlink or junction blocked at %s", strings.Join(cleanSegs[:i+1], "/")))
		}
		if i < len(cleanSegs)-1 && !linfo.IsDir() {
			return "", newToolError(CodePathTraversal, ErrPathTraversal, fmt.Sprintf("intermediate segment %q is not a directory", seg))
		}
		lastExistingIdx = i
		lastExistingPath = cur
	}

	canonSegs := cleanSegs
	if lastExistingIdx >= 0 {
		evalExisting, err := filepath.EvalSymlinks(lastExistingPath)
		if err != nil {
			return "", newToolError(CodeSymlinkEscape, ErrSymlinkEscape, fmt.Sprintf("resolve canonical path failed: %v", err))
		}
		evalExisting = filepath.Clean(evalExisting)
		if !isWithinRoot(realRoot, evalExisting) {
			return "", newToolError(CodeSymlinkEscape, ErrSymlinkEscape, "resolved path escapes workspace root")
		}

		canonPrefixOS, err := filepath.Rel(realRoot, evalExisting)
		if err != nil {
			return "", newToolError(CodeSymlinkEscape, ErrSymlinkEscape, "failed to compute relative canonical path")
		}
		if canonPrefixOS == "." || canonPrefixOS == ".." || strings.HasPrefix(canonPrefixOS, ".."+string(filepath.Separator)) {
			return "", newToolError(CodeSymlinkEscape, ErrSymlinkEscape, "canonical path escapes workspace root")
		}

		canonPrefixSlash := filepath.ToSlash(canonPrefixOS)
		prefixSegs := strings.Split(canonPrefixSlash, "/")
		merged := make([]string, 0, len(prefixSegs)+len(cleanSegs)-lastExistingIdx-1)
		for _, seg := range prefixSegs {
			if seg == "" || seg == "." || seg == ".." {
				return "", newToolError(CodeSymlinkEscape, ErrSymlinkEscape, "invalid canonical path segment")
			}
			if err := validatePathSegment(seg); err != nil {
				return "", err
			}
			merged = append(merged, seg)
		}
		merged = append(merged, cleanSegs[lastExistingIdx+1:]...)
		canonSegs = merged
	}

	// Re-validate canonical post-EvalSymlinks segments so Windows 8.3 short aliases
	// (e.g., GITHUB~1, GIT~1, ENV~1) cannot bypass restricted path policies.
	if err := checkPathPolicy(canonSegs, isWrite); err != nil {
		return "", err
	}

	return strings.Join(canonSegs, "/"), nil
}

func resolveRealRoot(workspaceRoot string) (string, error) {
	if strings.TrimSpace(workspaceRoot) == "" || strings.ContainsRune(workspaceRoot, '\x00') {
		return "", newToolError(CodeInternal, ErrInternal, "workspaceRoot must be a non-empty path without NUL bytes")
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return "", newToolError(CodeInternal, ErrInternal, fmt.Sprintf("resolve workspaceRoot: %v", err))
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", newToolError(CodeInternal, ErrInternal, fmt.Sprintf("eval workspaceRoot symlinks: %v", err))
	}
	info, err := os.Stat(realRoot)
	if err != nil {
		return "", newToolError(CodeInternal, ErrInternal, fmt.Sprintf("stat workspaceRoot: %v", err))
	}
	if !info.IsDir() {
		return "", newToolError(CodeInternal, ErrInternal, "workspaceRoot must be a directory")
	}
	return filepath.Clean(realRoot), nil
}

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

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func validatePathSegment(seg string) error {
	if strings.ContainsRune(seg, ':') {
		return newToolError(CodePathTraversal, ErrPathTraversal, fmt.Sprintf("segment %q contains forbidden ':'", seg))
	}
	if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
		return newToolError(CodePathTraversal, ErrPathTraversal, fmt.Sprintf("segment %q has forbidden trailing dot or space", seg))
	}
	if isWindowsReservedDeviceName(seg) {
		return newToolError(CodePathTraversal, ErrPathTraversal, fmt.Sprintf("segment %q is a reserved DOS device name", seg))
	}
	return nil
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

func checkPathPolicy(segs []string, isWrite bool) error {
	for i, seg := range segs {
		trimmed := strings.TrimRight(seg, ". ")
		lower := strings.ToLower(trimmed)
		isLast := i == len(segs)-1

		// Unconditionally block .git and Windows 8.3 aliases (GIT~1, etc.).
		if lower == ".git" || gitShortAliasRe.MatchString(trimmed) {
			return newToolError(CodeRestrictedPath, ErrRestrictedPath, fmt.Sprintf("access to %q is forbidden", strings.Join(segs, "/")))
		}

		// Allow .github/ reads (isWrite=false) for CI diagnosis; block all .github/ writes.
		if lower == ".github" && isWrite {
			return newToolError(CodeRestrictedPath, ErrRestrictedPath, fmt.Sprintf("writes to %q are forbidden", strings.Join(segs, "/")))
		}

		// Unconditionally block .env and .env.* (except allowlisted templates) as a directory or filename.
		if isRestrictedEnvSegment(lower) {
			return newToolError(CodeRestrictedPath, ErrRestrictedPath, fmt.Sprintf("access to environment file %q is forbidden", strings.Join(segs, "/")))
		}

		// Unconditionally block *.pem, *.key, *.crt certificates and private keys.
		if isLast && (strings.HasSuffix(lower, ".pem") || strings.HasSuffix(lower, ".key") || strings.HasSuffix(lower, ".crt")) {
			return newToolError(CodeRestrictedPath, ErrRestrictedPath, fmt.Sprintf("access to key/certificate file %q is forbidden", strings.Join(segs, "/")))
		}
	}
	return nil
}

func isRestrictedEnvSegment(lower string) bool {
	if !strings.HasPrefix(lower, ".env") {
		return false
	}
	switch lower {
	case ".env.example", ".env.sample", ".env.template":
		return false
	default:
		return true
	}
}

func statFileWithinRoot(root *os.Root, canonRelPath string, maxBytes int64) (os.FileInfo, error) {
	segs := strings.Split(canonRelPath, "/")
	cur := ""
	var lastInfo os.FileInfo
	for i, seg := range segs {
		if cur == "" {
			cur = seg
		} else {
			cur = filepath.Join(cur, seg)
		}
		linfo, err := root.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, newToolError(CodeFileNotFound, ErrFileNotFound, fmt.Sprintf("file %q not found", canonRelPath))
			}
			if errors.Is(err, os.ErrPermission) {
				return nil, newToolError(CodeInternal, ErrInternal, fmt.Sprintf("permission denied inspecting %q: %v", canonRelPath, err))
			}
			return nil, newToolError(CodeSymlinkEscape, ErrSymlinkEscape, fmt.Sprintf("lstat %q failed: %v", canonRelPath, err))
		}
		if isSymlinkOrReparse(linfo.Mode(), "") {
			return nil, newToolError(CodeSymlinkEscape, ErrSymlinkEscape, fmt.Sprintf("symlink or junction blocked at %s", strings.Join(segs[:i+1], "/")))
		}
		if _, rerr := root.Readlink(cur); rerr == nil {
			return nil, newToolError(CodeSymlinkEscape, ErrSymlinkEscape, fmt.Sprintf("symlink or junction blocked at %s", strings.Join(segs[:i+1], "/")))
		}
		if i < len(segs)-1 && !linfo.IsDir() {
			return nil, newToolError(CodePathTraversal, ErrPathTraversal, fmt.Sprintf("intermediate segment %q is not a directory", seg))
		}
		lastInfo = linfo
	}

	if lastInfo.IsDir() {
		return nil, newToolError(CodePathTraversal, ErrPathTraversal, fmt.Sprintf("path %q is a directory, expected regular file", canonRelPath))
	}
	if !lastInfo.Mode().IsRegular() {
		return nil, newToolError(CodePathTraversal, ErrPathTraversal, fmt.Sprintf("path %q is not a regular file", canonRelPath))
	}
	if lastInfo.Size() > maxBytes {
		return nil, newToolError(CodePayloadTooLarge, ErrPayloadTooLarge, fmt.Sprintf("file %q (%d bytes) exceeds %d byte limit", canonRelPath, lastInfo.Size(), maxBytes))
	}
	return lastInfo, nil
}

func statFileBounded(realRoot, canonRelPath string, maxBytes int64) error {
	root, err := os.OpenRoot(realRoot)
	if err != nil {
		return newToolError(CodeInternal, ErrInternal, fmt.Sprintf("open workspace root: %v", err))
	}
	defer func() {
		_ = root.Close()
	}()
	_, err = statFileWithinRoot(root, canonRelPath, maxBytes)
	return err
}

// readFileBounded reads canonRelPath strictly within realRoot using os.OpenRoot,
// verifying every path segment via root.Lstat/root.Readlink and file identity
// via os.SameFile, enforcing maxBytes pre-read and via io.LimitReader, and
// rejecting NUL-containing binary files.
func readFileBounded(realRoot, canonRelPath string, maxBytes int64) ([]byte, error) {
	root, err := os.OpenRoot(realRoot)
	if err != nil {
		return nil, newToolError(CodeInternal, ErrInternal, fmt.Sprintf("open workspace root: %v", err))
	}
	defer func() {
		_ = root.Close()
	}()

	linfo, err := statFileWithinRoot(root, canonRelPath, maxBytes)
	if err != nil {
		return nil, err
	}

	relOS := filepath.FromSlash(canonRelPath)
	f, err := root.Open(relOS)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, newToolError(CodeFileNotFound, ErrFileNotFound, fmt.Sprintf("file %q not found", canonRelPath))
		}
		if errors.Is(err, os.ErrPermission) {
			return nil, newToolError(CodeInternal, ErrInternal, fmt.Sprintf("permission denied opening %q: %v", canonRelPath, err))
		}
		return nil, newToolError(CodeSymlinkEscape, ErrSymlinkEscape, fmt.Sprintf("open %q failed: %v", canonRelPath, err))
	}
	defer func() {
		_ = f.Close()
	}()

	finfo, err := f.Stat()
	if err != nil {
		return nil, newToolError(CodeInternal, ErrInternal, fmt.Sprintf("stat open file %q: %v", canonRelPath, err))
	}
	if !finfo.Mode().IsRegular() {
		return nil, newToolError(CodePathTraversal, ErrPathTraversal, fmt.Sprintf("path %q is not a regular file", canonRelPath))
	}
	if !os.SameFile(linfo, finfo) {
		return nil, newToolError(CodeSymlinkEscape, ErrSymlinkEscape, fmt.Sprintf("file identity changed between lstat and open for %q", canonRelPath))
	}
	if finfo.Size() > maxBytes {
		return nil, newToolError(CodePayloadTooLarge, ErrPayloadTooLarge, fmt.Sprintf("file %q (%d bytes) exceeds %d byte limit", canonRelPath, finfo.Size(), maxBytes))
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, newToolError(CodeInternal, ErrInternal, fmt.Sprintf("read file %q: %v", canonRelPath, err))
	}
	if int64(len(data)) > maxBytes {
		return nil, newToolError(CodePayloadTooLarge, ErrPayloadTooLarge, fmt.Sprintf("file %q grew past %d byte limit", canonRelPath, maxBytes))
	}
	if isBinaryContent(data) {
		return nil, newToolError(CodeBinaryFile, ErrBinaryFile, fmt.Sprintf("file %q appears to be binary", canonRelPath))
	}
	return data, nil
}

func checkPathExistsInRoot(realRoot, canonRelPath string) (bool, error) {
	root, err := os.OpenRoot(realRoot)
	if err != nil {
		return false, newToolError(CodeInternal, ErrInternal, fmt.Sprintf("open workspace root: %v", err))
	}
	defer func() {
		_ = root.Close()
	}()

	_, err = root.Lstat(filepath.FromSlash(canonRelPath))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, newToolError(CodeInternal, ErrInternal, fmt.Sprintf("lstat %q: %v", canonRelPath, err))
}

func isBinaryContent(data []byte) bool {
	return bytes.IndexByte(data, 0x00) >= 0
}
