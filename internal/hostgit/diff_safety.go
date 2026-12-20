package hostgit

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
)

var (
	gitShortAliasPattern     = regexp.MustCompile(`(?i)^git~[0-9]+$`)
	indexSymlinkPattern      = regexp.MustCompile(`^index [0-9a-fA-F]+\.\.[0-9a-fA-F]+ 120000$`)
	hunkHeaderPattern        = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@`)
	binaryPatchHeaderPattern = regexp.MustCompile(`^(?:literal|delta) [0-9]+$`)
	binaryPatchDataPattern   = regexp.MustCompile("^[A-Za-z][0-9A-Za-z!#$%&()*+\\-;<=>?@^_`{|}~]+$")
)

func validateWorkspaceAndDiff(ctx context.Context, ws *Workspace, diff []byte) error {
	if ctx == nil {
		return fmt.Errorf("%w: context is required", ErrInvalidInput)
	}
	if ws == nil {
		return fmt.Errorf("%w: workspace is required", ErrInvalidInput)
	}
	if ws.isClosed() {
		return ErrWorkspaceClosed
	}
	if len(diff) == 0 {
		return fmt.Errorf("%w: diff is required", ErrInvalidInput)
	}
	if len(diff) > MaxDiffBytes {
		return fmt.Errorf("%w: %d bytes exceeds limit of %d bytes", ErrDiffTooLarge, len(diff), MaxDiffBytes)
	}
	return validateDiffSafety(diff)
}

// validateDiffSafety parses unified diffs with exact hunk line tracking and
// fails closed on Git symlink mode 120000, restricted .git paths, absolute
// paths, C-quoted escapes, .. traversal, or malformed/truncated hunks (T-05, FR-10).
func validateDiffSafety(diff []byte) error {
	scanner := bufio.NewScanner(bytes.NewReader(diff))
	scanner.Buffer(make([]byte, 0, 64*1024), MaxDiffBytes+1024)

	var oldRemain, newRemain int
	var inBinaryPatch bool

	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")

		if inBinaryPatch {
			if line == "" || binaryPatchHeaderPattern.MatchString(line) || binaryPatchDataPattern.MatchString(line) {
				continue
			}
			inBinaryPatch = false
		}

		if oldRemain > 0 || newRemain > 0 {
			switch {
			case line == "" || strings.HasPrefix(line, " "):
				if oldRemain == 0 || newRemain == 0 {
					return fmt.Errorf("%w: unexpected context line in diff hunk", ErrInvalidInput)
				}
				oldRemain--
				newRemain--
			case strings.HasPrefix(line, "-"):
				if oldRemain == 0 {
					return fmt.Errorf("%w: unexpected deletion line in diff hunk", ErrInvalidInput)
				}
				oldRemain--
			case strings.HasPrefix(line, "+"):
				if newRemain == 0 {
					return fmt.Errorf("%w: unexpected addition line in diff hunk", ErrInvalidInput)
				}
				newRemain--
			case strings.HasPrefix(line, `\ `):
				// "\ No newline at end of file" consumes 0 lines from both sides.
			default:
				return fmt.Errorf("%w: unexpected line prefix inside diff hunk", ErrInvalidInput)
			}
			continue
		}

		// Header state (outside hunks): match exact column-0 diff headers.
		switch {
		case strings.HasPrefix(line, "@@ "):
			o, n, err := parseHunkCounts(line)
			if err != nil {
				return err
			}
			oldRemain = o
			newRemain = n

		case line == "GIT binary patch":
			inBinaryPatch = true

		case line == "new file mode 120000" ||
			line == "old mode 120000" ||
			line == "new mode 120000" ||
			line == "deleted file mode 120000" ||
			indexSymlinkPattern.MatchString(line):
			return fmt.Errorf("%w: git symlink mode 120000 is forbidden", ErrInvalidInput)

		case strings.HasPrefix(line, "diff --git "):
			if err := validateDiffGitHeader(strings.TrimPrefix(line, "diff --git ")); err != nil {
				return err
			}
		case strings.HasPrefix(line, "--- "):
			if err := validateDiffHeaderPath(strings.TrimPrefix(line, "--- "), "a/"); err != nil {
				return err
			}
		case strings.HasPrefix(line, "+++ "):
			if err := validateDiffHeaderPath(strings.TrimPrefix(line, "+++ "), "b/"); err != nil {
				return err
			}
		case strings.HasPrefix(line, "rename from "):
			if err := validateDiffHeaderPath(strings.TrimPrefix(line, "rename from "), ""); err != nil {
				return err
			}
		case strings.HasPrefix(line, "rename to "):
			if err := validateDiffHeaderPath(strings.TrimPrefix(line, "rename to "), ""); err != nil {
				return err
			}
		case strings.HasPrefix(line, "copy from "):
			if err := validateDiffHeaderPath(strings.TrimPrefix(line, "copy from "), ""); err != nil {
				return err
			}
		case strings.HasPrefix(line, "copy to "):
			if err := validateDiffHeaderPath(strings.TrimPrefix(line, "copy to "), ""); err != nil {
				return err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("%w: scan diff: %w", ErrInvalidInput, err)
	}
	if oldRemain > 0 || newRemain > 0 {
		return fmt.Errorf("%w: truncated diff hunk at EOF", ErrInvalidInput)
	}
	return nil
}

func parseHunkCounts(line string) (int, int, error) {
	m := hunkHeaderPattern.FindStringSubmatch(line)
	if m == nil {
		return 0, 0, fmt.Errorf("%w: malformed diff hunk header", ErrInvalidInput)
	}
	oldCount := 1
	if m[2] != "" {
		v, err := strconv.Atoi(m[2])
		if err != nil || v < 0 {
			return 0, 0, fmt.Errorf("%w: invalid old hunk line count", ErrInvalidInput)
		}
		oldCount = v
	}
	newCount := 1
	if m[4] != "" {
		v, err := strconv.Atoi(m[4])
		if err != nil || v < 0 {
			return 0, 0, fmt.Errorf("%w: invalid new hunk line count", ErrInvalidInput)
		}
		newCount = v
	}
	return oldCount, newCount, nil
}

func validateDiffGitHeader(rest string) error {
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return fmt.Errorf("%w: empty diff --git header", ErrInvalidInput)
	}
	if strings.ContainsRune(rest, '"') {
		if strings.ContainsRune(rest, '\\') {
			return fmt.Errorf("%w: quoted diff --git header contains forbidden escape sequence", ErrInvalidInput)
		}
		paths, err := parseQuotedDiffGitPaths(rest)
		if err != nil {
			return err
		}
		if err := validateDiffHeaderPath(paths[0], "a/"); err != nil {
			return err
		}
		return validateDiffHeaderPath(paths[1], "b/")
	}

	if !strings.HasPrefix(rest, "a/") {
		return fmt.Errorf("%w: diff --git header must start with a/", ErrInvalidInput)
	}
	const sep = " b/"
	if !strings.Contains(rest, sep) {
		return fmt.Errorf("%w: diff --git header missing b/ path", ErrInvalidInput)
	}
	// Validate every candidate " b/" split so paths containing " b/" cannot
	// smuggle a restricted path in any interpretation.
	offset := 0
	for {
		idx := strings.Index(rest[offset:], sep)
		if idx < 0 {
			break
		}
		splitAt := offset + idx
		left := rest[:splitAt]
		right := rest[splitAt+1:] // keeps leading "b/"
		if err := validateDiffHeaderPath(left, "a/"); err != nil {
			return err
		}
		if err := validateDiffHeaderPath(right, "b/"); err != nil {
			return err
		}
		offset = splitAt + len(sep)
	}
	return nil
}

func parseQuotedDiffGitPaths(rest string) ([2]string, error) {
	var out [2]string
	count := 0
	i := 0
	for i < len(rest) {
		for i < len(rest) && rest[i] == ' ' {
			i++
		}
		if i >= len(rest) {
			break
		}
		if count >= 2 {
			return out, fmt.Errorf("%w: diff --git header has more than two paths", ErrInvalidInput)
		}
		if rest[i] == '"' {
			end := strings.IndexByte(rest[i+1:], '"')
			if end < 0 {
				return out, fmt.Errorf("%w: unclosed quote in diff --git header", ErrInvalidInput)
			}
			out[count] = rest[i : i+1+end+1]
			i = i + 1 + end + 1
			if i < len(rest) && rest[i] != ' ' {
				return out, fmt.Errorf("%w: malformed quoted diff --git header", ErrInvalidInput)
			}
		} else {
			start := i
			for i < len(rest) && rest[i] != ' ' {
				if rest[i] == '"' {
					return out, fmt.Errorf("%w: unexpected quote in diff --git header", ErrInvalidInput)
				}
				i++
			}
			out[count] = rest[start:i]
		}
		count++
	}
	if count != 2 {
		return out, fmt.Errorf("%w: diff --git header must contain exactly two paths", ErrInvalidInput)
	}
	return out, nil
}

func validateDiffHeaderPath(raw, stripPrefix string) error {
	p := strings.TrimSpace(raw)
	if idx := strings.IndexByte(p, '\t'); idx >= 0 {
		p = p[:idx]
	}
	if strings.HasPrefix(p, `"`) {
		if strings.ContainsRune(p, '\\') {
			return fmt.Errorf("%w: quoted diff path %q contains forbidden escape sequence", ErrInvalidInput, p)
		}
		p = strings.Trim(p, `"`)
	}
	if p == "" || p == "/dev/null" {
		return nil
	}
	if stripPrefix != "" && strings.HasPrefix(p, stripPrefix) {
		p = strings.TrimPrefix(p, stripPrefix)
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) || hasWindowsDrivePrefix(p) {
		return fmt.Errorf("%w: diff path %q must be relative", ErrInvalidInput, p)
	}
	norm := strings.ReplaceAll(p, `\`, "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return fmt.Errorf("%w: diff path %q contains path traversal", ErrInvalidInput, p)
		}
		trimmed := strings.TrimRight(seg, ". ")
		if strings.EqualFold(trimmed, ".git") || gitShortAliasPattern.MatchString(trimmed) {
			return fmt.Errorf("%w: diff path %q targets restricted .git path", ErrInvalidInput, p)
		}
	}
	cleaned := path.Clean(norm)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("%w: diff path %q escapes repository root", ErrInvalidInput, p)
	}
	return nil
}
