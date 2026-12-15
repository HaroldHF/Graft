package mcp

import (
	"fmt"
	"strings"
)

const (
	maxFeedbackLines       = 20
	maxFeedbackBytes       = 1024
	maxFeedbackLineBytes   = 256
	maxAmbiguousListed     = 10
	maxClosestSearchNeedle = 24
	maxClosestLineComps    = 100_000
)

func buildMatchNotFoundFeedback(relPath, orig, search string) string {
	lines := splitPreservingContentLines(orig)
	searchLines := splitPreservingContentLines(search)

	bestStart, bestEnd := findClosestLineWindow(lines, searchLines)
	quoted, actualEnd := formatBoundedQuote(lines, bestStart, bestEnd)

	var b strings.Builder
	fmt.Fprintf(&b, "0 matches for search text in %q. Call read_file on %q to verify exact indentation (tabs/spaces) and line contents before retrying.", relPath, relPath)
	if strings.Contains(orig, "\r\n") && strings.Contains(search, "\n") && !strings.Contains(search, "\r\n") {
		b.WriteString(" Note: file uses CRLF (\\r\\n) line endings while search used LF (\\n).")
	}
	if quoted != "" {
		fmt.Fprintf(&b, " Closest lines (%d-%d) in %q:\n%s", bestStart+1, actualEnd, relPath, quoted)
	}
	return b.String()
}

func buildAmbiguousMatchFeedback(relPath, orig, search string, count int) string {
	lineNums := make([]int, 0, min(count, maxAmbiguousListed))
	offset := 0
	for len(lineNums) < maxAmbiguousListed {
		idx := strings.Index(orig[offset:], search)
		if idx < 0 {
			break
		}
		absIdx := offset + idx
		lineNum := 1 + strings.Count(orig[:absIdx], "\n")
		lineNums = append(lineNums, lineNum)
		offset = absIdx + len(search)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "found %d matches for search text in %q (must match exactly once). Match start lines: ", count, relPath)
	for i, ln := range lineNums {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "L%d", ln)
	}
	if count > len(lineNums) {
		fmt.Fprintf(&b, " (and %d more)", count-len(lineNums))
	}
	fmt.Fprintf(&b, ". Call read_file on %q and include more surrounding context lines to make search unique.", relPath)
	return b.String()
}

func splitPreservingContentLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	if len(lines) > 1 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func findClosestLineWindow(fileLines, searchLines []string) (int, int) {
	if len(fileLines) == 0 {
		return 0, 0
	}

	needles := make([]string, 0, min(len(searchLines), maxClosestSearchNeedle))
	seenNeedles := make(map[string]struct{}, maxClosestSearchNeedle)
	for _, sl := range searchLines {
		t := strings.TrimSpace(sl)
		if t == "" {
			continue
		}
		if _, dup := seenNeedles[t]; dup {
			continue
		}
		seenNeedles[t] = struct{}{}
		needles = append(needles, t)
		if len(needles) >= maxClosestSearchNeedle {
			break
		}
	}

	bestLine := 0
	bestScore := -1
	comps := 0
	budgetExceeded := false
	for i, fl := range fileLines {
		trimmedFile := strings.TrimSpace(fl)
		if trimmedFile == "" {
			continue
		}
		score := 0
		for _, n := range needles {
			comps++
			if comps > maxClosestLineComps {
				budgetExceeded = true
				break
			}
			if trimmedFile == n {
				score += 4
			} else if strings.Contains(trimmedFile, n) || strings.Contains(n, trimmedFile) {
				score += 2
			}
		}
		if score > bestScore {
			bestScore = score
			bestLine = i
		}
		if budgetExceeded {
			break
		}
	}

	const contextRadius = 3
	start := 0
	if bestScore > 0 {
		start = max(0, bestLine-contextRadius)
	}
	end := min(len(fileLines), start+max(len(searchLines)+contextRadius*2, 10))
	if end-start > maxFeedbackLines {
		end = start + maxFeedbackLines
	}
	return start, end
}

func formatBoundedQuote(lines []string, start, end int) (string, int) {
	if start < 0 || end <= start || start >= len(lines) {
		return "", 0
	}
	if end > len(lines) {
		end = len(lines)
	}
	var b strings.Builder
	actualEnd := start
	for i := start; i < end; i++ {
		rawLine := strings.TrimSuffix(lines[i], "\r")
		if len(rawLine) > maxFeedbackLineBytes {
			rawLine = rawLine[:maxFeedbackLineBytes] + "..."
		}
		line := fmt.Sprintf("L%d: %s\n", i+1, rawLine)
		if b.Len() > 0 && b.Len()+len(line) > maxFeedbackBytes {
			break
		}
		b.WriteString(line)
		actualEnd = i + 1
		if b.Len() >= maxFeedbackBytes {
			break
		}
	}
	return strings.TrimSuffix(b.String(), "\n"), actualEnd
}
