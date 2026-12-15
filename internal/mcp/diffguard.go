package mcp

import (
	"bufio"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	maxDiffGitHeaderBytes = 8192
	maxDiffGitSplits      = 8
)

var (
	hunkHeaderPattern = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@`)
	indexModePattern  = regexp.MustCompile(`^index [0-9a-fA-F]+\.\.[0-9a-fA-F]+(?: ([0-7]+))?$`)
	binaryFilesRe     = regexp.MustCompile(`^Binary files .+ and .+ differ$`)
)

type diffSection struct {
	sawGitHeader bool
	gitOldPaths  map[string]struct{}
	gitNewPaths  map[string]struct{}
	gitPairs     [][2]string

	hasMinus      bool
	minusPath     string
	minusDevNull  bool
	hasPlus       bool
	plusPath      string
	plusDevNull   bool
	hasRenameFrom bool
	renameFrom    string
	hasRenameTo   bool
	renameTo      string
	hasCopyFrom   bool
	copyFrom      string
	hasCopyTo     bool
	copyTo        string

	isNewFile     bool
	isDeletedFile bool
	sawHunk       bool
}

func newDiffSection() *diffSection {
	return &diffSection{
		gitOldPaths: make(map[string]struct{}),
		gitNewPaths: make(map[string]struct{}),
	}
}

// ValidateUnifiedDiff enforces size, format, path-policy, cross-header
// consistency, and Git file-mode guardrails on a unified diff against workspaceRoot.
func ValidateUnifiedDiff(workspaceRoot, diffText string) error {
	if strings.TrimSpace(diffText) == "" {
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, "diff must not be empty")
	}
	if strings.ContainsRune(diffText, '\x00') {
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, "diff must not contain NUL bytes")
	}
	if len(diffText) > MaxDiffBytes {
		return &ToolError{
			Code:    CodeInvalidDiff,
			Message: fmt.Sprintf("diff size %d bytes exceeds %d byte limit", len(diffText), MaxDiffBytes),
			Err:     errors.Join(ErrInvalidDiff, ErrPayloadTooLarge),
		}
	}

	realRoot, err := resolveRealRoot(workspaceRoot)
	if err != nil {
		return err
	}

	scanner := bufio.NewScanner(strings.NewReader(diffText))
	scanner.Buffer(make([]byte, 0, 64*1024), MaxDiffBytes+1024)

	var (
		sections  []*diffSection
		cur       *diffSection
		oldRemain int
		newRemain int
	)

	ensureSection := func() *diffSection {
		if cur == nil {
			cur = newDiffSection()
			sections = append(sections, cur)
		}
		return cur
	}

	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")

		if oldRemain > 0 || newRemain > 0 {
			switch {
			case line == "" || strings.HasPrefix(line, " "):
				if oldRemain == 0 || newRemain == 0 {
					return newToolError(CodeInvalidDiff, ErrInvalidDiff, "unexpected context line in diff hunk")
				}
				oldRemain--
				newRemain--
			case strings.HasPrefix(line, "-"):
				if oldRemain == 0 {
					return newToolError(CodeInvalidDiff, ErrInvalidDiff, "unexpected deletion line in diff hunk")
				}
				oldRemain--
			case strings.HasPrefix(line, "+"):
				if newRemain == 0 {
					return newToolError(CodeInvalidDiff, ErrInvalidDiff, "unexpected addition line in diff hunk")
				}
				newRemain--
			case line == `\ No newline at end of file`:
				// Marker consumes zero lines from either side.
			default:
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "unexpected line prefix inside diff hunk")
			}
			continue
		}

		switch {
		case strings.HasPrefix(line, "diff --git "):
			if cur != nil {
				if err := finalizeDiffSection(cur); err != nil {
					return err
				}
			}
			cur = newDiffSection()
			cur.sawGitHeader = true
			sections = append(sections, cur)
			if err := parseAndValidateDiffGitHeader(realRoot, strings.TrimPrefix(line, "diff --git "), cur); err != nil {
				return err
			}

		case strings.HasPrefix(line, "@@ "):
			sec := ensureSection()
			if !sec.hasMinus || !sec.hasPlus {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "diff hunk appeared before ---/+++ file headers")
			}
			o, n, err := parseHunkCounts(line)
			if err != nil {
				return err
			}
			sec.sawHunk = true
			oldRemain = o
			newRemain = n

		case line == `\ No newline at end of file`:
			if cur == nil || !cur.sawHunk {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "unexpected no-newline marker outside diff hunk")
			}

		case line == "GIT binary patch" || binaryFilesRe.MatchString(line):
			return newToolError(CodeInvalidDiff, ErrInvalidDiff, "binary patches are forbidden")

		case strings.HasPrefix(line, "new file mode "):
			if cur == nil || !cur.sawGitHeader {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "extended git header outside diff --git section")
			}
			if err := validateGitFileMode(strings.TrimPrefix(line, "new file mode ")); err != nil {
				return err
			}
			cur.isNewFile = true

		case strings.HasPrefix(line, "deleted file mode "):
			if cur == nil || !cur.sawGitHeader {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "extended git header outside diff --git section")
			}
			if err := validateGitFileMode(strings.TrimPrefix(line, "deleted file mode ")); err != nil {
				return err
			}
			cur.isDeletedFile = true

		case strings.HasPrefix(line, "old mode "):
			if cur == nil || !cur.sawGitHeader {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "extended git header outside diff --git section")
			}
			if err := validateGitFileMode(strings.TrimPrefix(line, "old mode ")); err != nil {
				return err
			}

		case strings.HasPrefix(line, "new mode "):
			if cur == nil || !cur.sawGitHeader {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "extended git header outside diff --git section")
			}
			if err := validateGitFileMode(strings.TrimPrefix(line, "new mode ")); err != nil {
				return err
			}

		case strings.HasPrefix(line, "index "):
			if cur == nil || !cur.sawGitHeader {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "index header outside diff --git section")
			}
			m := indexModePattern.FindStringSubmatch(line)
			if m == nil {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, fmt.Sprintf("malformed git index header %q", line))
			}
			if m[1] != "" {
				if err := validateGitFileMode(m[1]); err != nil {
					return err
				}
			}

		case strings.HasPrefix(line, "--- "):
			sec := ensureSection()
			if sec.hasMinus {
				// Plain unified diff starting a new file section without diff --git.
				if err := finalizeDiffSection(sec); err != nil {
					return err
				}
				cur = newDiffSection()
				sections = append(sections, cur)
				sec = cur
			}
			p, isNull, err := parseAndValidatePrefixedPath(realRoot, strings.TrimPrefix(line, "--- "), "a/")
			if err != nil {
				return err
			}
			sec.hasMinus = true
			sec.minusPath = p
			sec.minusDevNull = isNull

		case strings.HasPrefix(line, "+++ "):
			sec := ensureSection()
			if !sec.hasMinus || sec.hasPlus {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "unexpected +++ header")
			}
			p, isNull, err := parseAndValidatePrefixedPath(realRoot, strings.TrimPrefix(line, "+++ "), "b/")
			if err != nil {
				return err
			}
			sec.hasPlus = true
			sec.plusPath = p
			sec.plusDevNull = isNull
			if err := checkSectionHeaderConsistency(sec); err != nil {
				return err
			}

		case strings.HasPrefix(line, "rename from "):
			if cur == nil || !cur.sawGitHeader {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "rename from header outside diff --git section")
			}
			p, err := parseAndValidatePlainDiffPath(realRoot, strings.TrimPrefix(line, "rename from "))
			if err != nil {
				return err
			}
			cur.hasRenameFrom = true
			cur.renameFrom = p

		case strings.HasPrefix(line, "rename to "):
			if cur == nil || !cur.sawGitHeader {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "rename to header outside diff --git section")
			}
			p, err := parseAndValidatePlainDiffPath(realRoot, strings.TrimPrefix(line, "rename to "))
			if err != nil {
				return err
			}
			cur.hasRenameTo = true
			cur.renameTo = p

		case strings.HasPrefix(line, "copy from "):
			if cur == nil || !cur.sawGitHeader {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "copy from header outside diff --git section")
			}
			p, err := parseAndValidatePlainDiffPath(realRoot, strings.TrimPrefix(line, "copy from "))
			if err != nil {
				return err
			}
			cur.hasCopyFrom = true
			cur.copyFrom = p

		case strings.HasPrefix(line, "copy to "):
			if cur == nil || !cur.sawGitHeader {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "copy to header outside diff --git section")
			}
			p, err := parseAndValidatePlainDiffPath(realRoot, strings.TrimPrefix(line, "copy to "))
			if err != nil {
				return err
			}
			cur.hasCopyTo = true
			cur.copyTo = p

		case strings.HasPrefix(line, "similarity index "), strings.HasPrefix(line, "dissimilarity index "):
			if cur == nil || !cur.sawGitHeader {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "similarity header outside diff --git section")
			}

		case line == "":
			// Allow blank separator lines outside hunks.

		default:
			return newToolError(CodeInvalidDiff, ErrInvalidDiff, fmt.Sprintf("unexpected diff header or content outside hunk: %q", line))
		}
	}

	if err := scanner.Err(); err != nil {
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, fmt.Sprintf("scan diff: %v", err))
	}
	if oldRemain > 0 || newRemain > 0 {
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, "truncated diff hunk at EOF")
	}
	if len(sections) == 0 {
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, "diff contains no file sections")
	}
	for _, sec := range sections {
		if err := finalizeDiffSection(sec); err != nil {
			return err
		}
	}
	return nil
}

func finalizeDiffSection(sec *diffSection) error {
	if err := checkSectionHeaderConsistency(sec); err != nil {
		return err
	}
	if sec.hasMinus != sec.hasPlus {
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, "incomplete ---/+++ file headers")
	}
	if sec.sawHunk {
		return nil
	}
	// Allow valid empty-file creation/deletion or pure rename/copy headers emitted by git diff.
	if sec.sawGitHeader && (sec.isNewFile || sec.isDeletedFile || (sec.hasRenameFrom && sec.hasRenameTo) || (sec.hasCopyFrom && sec.hasCopyTo)) {
		return nil
	}
	return newToolError(CodeInvalidDiff, ErrInvalidDiff, "diff section contains no hunks")
}

func checkSectionHeaderConsistency(sec *diffSection) error {
	if sec.minusDevNull && sec.plusDevNull {
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, "both --- and +++ headers cannot be /dev/null")
	}
	if sec.hasRenameFrom != sec.hasRenameTo {
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, "incomplete rename from/to headers")
	}
	if sec.hasCopyFrom != sec.hasCopyTo {
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, "incomplete copy from/to headers")
	}
	if sec.sawGitHeader {
		if sec.hasRenameFrom {
			if _, ok := sec.gitOldPaths[sec.renameFrom]; !ok {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "rename from path does not match diff --git header")
			}
		}
		if sec.hasRenameTo {
			if _, ok := sec.gitNewPaths[sec.renameTo]; !ok {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "rename to path does not match diff --git header")
			}
		}
		if sec.hasCopyFrom {
			if _, ok := sec.gitOldPaths[sec.copyFrom]; !ok {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "copy from path does not match diff --git header")
			}
		}
		if sec.hasCopyTo {
			if _, ok := sec.gitNewPaths[sec.copyTo]; !ok {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "copy to path does not match diff --git header")
			}
		}
		if sec.hasMinus && !sec.minusDevNull {
			if _, ok := sec.gitOldPaths[sec.minusPath]; !ok {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "--- path does not match diff --git header")
			}
		}
		if sec.hasPlus && !sec.plusDevNull {
			if _, ok := sec.gitNewPaths[sec.plusPath]; !ok {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "+++ path does not match diff --git header")
			}
		}
		if sec.hasMinus && sec.hasPlus && !sec.minusDevNull && !sec.plusDevNull {
			matched := false
			for _, pair := range sec.gitPairs {
				if pair[0] == sec.minusPath && pair[1] == sec.plusPath {
					matched = true
					break
				}
			}
			if !matched {
				return newToolError(CodeInvalidDiff, ErrInvalidDiff, "---/+++ pair does not match diff --git header")
			}
		}
	}

	isRenameOrCopy := sec.hasRenameFrom || sec.hasCopyFrom
	if sec.hasMinus && sec.hasPlus && !sec.minusDevNull && !sec.plusDevNull && !isRenameOrCopy {
		if sec.minusPath != sec.plusPath {
			return newToolError(CodeInvalidDiff, ErrInvalidDiff, fmt.Sprintf("cross-header path mismatch: %q vs %q", sec.minusPath, sec.plusPath))
		}
	}
	if sec.hasRenameFrom && sec.hasMinus && !sec.minusDevNull && sec.renameFrom != sec.minusPath {
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, "rename from path does not match --- header")
	}
	if sec.hasRenameTo && sec.hasPlus && !sec.plusDevNull && sec.renameTo != sec.plusPath {
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, "rename to path does not match +++ header")
	}
	if sec.hasCopyFrom && sec.hasMinus && !sec.minusDevNull && sec.copyFrom != sec.minusPath {
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, "copy from path does not match --- header")
	}
	if sec.hasCopyTo && sec.hasPlus && !sec.plusDevNull && sec.copyTo != sec.plusPath {
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, "copy to path does not match +++ header")
	}
	return nil
}

func validateGitFileMode(mode string) error {
	switch mode {
	case "100644", "100755":
		return nil
	case "120000":
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, "git symlink mode 120000 is forbidden")
	case "160000":
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, "git submodule mode 160000 is forbidden")
	default:
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, fmt.Sprintf("unsupported git file mode %q", mode))
	}
}

func parseHunkCounts(line string) (int, int, error) {
	m := hunkHeaderPattern.FindStringSubmatch(line)
	if m == nil {
		return 0, 0, newToolError(CodeInvalidDiff, ErrInvalidDiff, "malformed diff hunk header")
	}
	oldCount := 1
	if m[2] != "" {
		v, err := strconv.Atoi(m[2])
		if err != nil || v < 0 {
			return 0, 0, newToolError(CodeInvalidDiff, ErrInvalidDiff, "invalid old hunk line count")
		}
		oldCount = v
	}
	newCount := 1
	if m[4] != "" {
		v, err := strconv.Atoi(m[4])
		if err != nil || v < 0 {
			return 0, 0, newToolError(CodeInvalidDiff, ErrInvalidDiff, "invalid new hunk line count")
		}
		newCount = v
	}
	return oldCount, newCount, nil
}

func parseAndValidateDiffGitHeader(realRoot, rest string, sec *diffSection) error {
	if rest == "" {
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, "empty diff --git header")
	}
	if len(rest) > maxDiffGitHeaderBytes {
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, fmt.Sprintf("diff --git header exceeds %d byte limit", maxDiffGitHeaderBytes))
	}

	if strings.ContainsRune(rest, '"') {
		pairs, err := parseQuotedDiffGitTokens(rest)
		if err != nil {
			return err
		}
		left, err := stripRequiredPrefixAndValidate(realRoot, pairs[0], "a/")
		if err != nil {
			return err
		}
		right, err := stripRequiredPrefixAndValidate(realRoot, pairs[1], "b/")
		if err != nil {
			return err
		}
		sec.gitOldPaths[left] = struct{}{}
		sec.gitNewPaths[right] = struct{}{}
		sec.gitPairs = append(sec.gitPairs, [2]string{left, right})
		return nil
	}

	if !strings.HasPrefix(rest, "a/") {
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, "diff --git header must start with a/")
	}
	const sep = " b/"
	if !strings.Contains(rest, sep) {
		return newToolError(CodeInvalidDiff, ErrInvalidDiff, "diff --git header missing b/ path")
	}

	// Validate every candidate " b/" split (up to maxDiffGitSplits) so a filename
	// containing " b/" cannot smuggle a restricted path or trigger O(N^2) CPU/memory DoS.
	offset := 0
	splits := 0
	for {
		idx := strings.Index(rest[offset:], sep)
		if idx < 0 {
			break
		}
		splits++
		if splits > maxDiffGitSplits {
			return newToolError(CodeInvalidDiff, ErrInvalidDiff, fmt.Sprintf("diff --git header exceeds %d candidate path splits", maxDiffGitSplits))
		}
		splitAt := offset + idx
		leftRaw := rest[:splitAt]
		rightRaw := rest[splitAt+1:] // preserves leading "b/"
		left, err := stripRequiredPrefixAndValidate(realRoot, leftRaw, "a/")
		if err != nil {
			return err
		}
		right, err := stripRequiredPrefixAndValidate(realRoot, rightRaw, "b/")
		if err != nil {
			return err
		}
		sec.gitOldPaths[left] = struct{}{}
		sec.gitNewPaths[right] = struct{}{}
		sec.gitPairs = append(sec.gitPairs, [2]string{left, right})
		offset = splitAt + len(sep)
	}
	return nil
}

func parseQuotedDiffGitTokens(rest string) ([2]string, error) {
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
			return out, newToolError(CodeInvalidDiff, ErrInvalidDiff, "diff --git header has more than two paths")
		}
		if rest[i] == '"' {
			end, err := findClosingGitQuote(rest, i)
			if err != nil {
				return out, err
			}
			unquoted, err := unquoteGitPath(rest[i : end+1])
			if err != nil {
				return out, err
			}
			out[count] = unquoted
			i = end + 1
			if i < len(rest) && rest[i] != ' ' {
				return out, newToolError(CodeInvalidDiff, ErrInvalidDiff, "malformed quoted diff --git header")
			}
		} else {
			start := i
			for i < len(rest) && rest[i] != ' ' {
				if rest[i] == '"' {
					return out, newToolError(CodeInvalidDiff, ErrInvalidDiff, "unexpected quote in diff --git header")
				}
				i++
			}
			out[count] = rest[start:i]
		}
		count++
	}
	if count != 2 {
		return out, newToolError(CodeInvalidDiff, ErrInvalidDiff, "diff --git header must contain exactly two paths")
	}
	return out, nil
}

func findClosingGitQuote(s string, openIdx int) (int, error) {
	escaped := false
	for i := openIdx + 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			return i, nil
		}
	}
	return 0, newToolError(CodeInvalidDiff, ErrInvalidDiff, "unclosed quote in diff path")
}

func parseAndValidatePrefixedPath(realRoot, raw, prefix string) (string, bool, error) {
	decoded, isQuoted, err := decodeHeaderPathToken(raw, true)
	if err != nil {
		return "", false, err
	}
	if !isQuoted && decoded == "/dev/null" {
		return "/dev/null", true, nil
	}
	if decoded == "/dev/null" {
		return "", false, newToolError(CodeInvalidDiff, ErrInvalidDiff, "quoted /dev/null path is invalid")
	}
	canon, err := stripRequiredPrefixAndValidate(realRoot, decoded, prefix)
	if err != nil {
		return "", false, err
	}
	return canon, false, nil
}

func parseAndValidatePlainDiffPath(realRoot, raw string) (string, error) {
	decoded, _, err := decodeHeaderPathToken(raw, false)
	if err != nil {
		return "", err
	}
	if decoded == "" || decoded == "/dev/null" {
		return "", newToolError(CodeInvalidDiff, ErrInvalidDiff, "rename/copy header path cannot be empty or /dev/null")
	}
	return validateToolPathWithRoot(realRoot, decoded, true)
}

func decodeHeaderPathToken(raw string, allowTimestampTab bool) (string, bool, error) {
	if raw == "" {
		return "", false, newToolError(CodeInvalidDiff, ErrInvalidDiff, "empty diff header path")
	}
	if strings.HasPrefix(raw, `"`) {
		end, err := findClosingGitQuote(raw, 0)
		if err != nil {
			return "", true, err
		}
		rest := raw[end+1:]
		if rest != "" && (!allowTimestampTab || !strings.HasPrefix(rest, "\t")) {
			return "", true, newToolError(CodeInvalidDiff, ErrInvalidDiff, "unexpected trailing content after quoted diff path")
		}
		unquoted, err := unquoteGitPath(raw[:end+1])
		if err != nil {
			return "", true, err
		}
		return unquoted, true, nil
	}
	if allowTimestampTab {
		if idx := strings.IndexByte(raw, '\t'); idx >= 0 {
			raw = raw[:idx]
		}
	}
	return raw, false, nil
}

func stripRequiredPrefixAndValidate(realRoot, p, prefix string) (string, error) {
	if !strings.HasPrefix(p, prefix) {
		return "", newToolError(CodeInvalidDiff, ErrInvalidDiff, fmt.Sprintf("diff path %q missing required %q prefix", p, prefix))
	}
	stripped := strings.TrimPrefix(p, prefix)
	return validateToolPathWithRoot(realRoot, stripped, true)
}

// unquoteGitPath decodes a Git C-quoted path literal ("...") and rejects invalid
// escapes or decoded NUL bytes so octal/hex obfuscation cannot bypass ValidateToolPath.
func unquoteGitPath(quoted string) (string, error) {
	if len(quoted) < 2 || quoted[0] != '"' || quoted[len(quoted)-1] != '"' {
		return "", newToolError(CodeInvalidDiff, ErrInvalidDiff, "invalid quoted diff path")
	}
	inner := quoted[1 : len(quoted)-1]
	buf := make([]byte, 0, len(inner))
	for i := 0; i < len(inner); i++ {
		if inner[i] != '\\' {
			buf = append(buf, inner[i])
			continue
		}
		i++
		if i >= len(inner) {
			return "", newToolError(CodeInvalidDiff, ErrInvalidDiff, "dangling escape in quoted diff path")
		}
		switch inner[i] {
		case 'a':
			buf = append(buf, '\a')
		case 'b':
			buf = append(buf, '\b')
		case 'f':
			buf = append(buf, '\f')
		case 'n':
			buf = append(buf, '\n')
		case 'r':
			buf = append(buf, '\r')
		case 't':
			buf = append(buf, '\t')
		case 'v':
			buf = append(buf, '\v')
		case '\\':
			buf = append(buf, '\\')
		case '"':
			buf = append(buf, '"')
		default:
			if i+2 >= len(inner) || !isOctalDigit(inner[i]) || !isOctalDigit(inner[i+1]) || !isOctalDigit(inner[i+2]) {
				return "", newToolError(CodeInvalidDiff, ErrInvalidDiff, fmt.Sprintf("unsupported escape \\%c in quoted diff path", inner[i]))
			}
			v, err := strconv.ParseUint(inner[i:i+3], 8, 8)
			if err != nil {
				return "", newToolError(CodeInvalidDiff, ErrInvalidDiff, "invalid octal escape in quoted diff path")
			}
			buf = append(buf, byte(v))
			i += 2
		}
	}
	if strings.ContainsRune(string(buf), '\x00') {
		return "", newToolError(CodeInvalidDiff, ErrInvalidDiff, "quoted diff path decoded to NUL byte")
	}
	return string(buf), nil
}

func isOctalDigit(b byte) bool {
	return b >= '0' && b <= '7'
}
