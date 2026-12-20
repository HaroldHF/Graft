package ast

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
)

// EstimateTokens estimates prompt token usage using the Phase 0 Spike 002/003
// bytes/4 heuristic (NFR-06), rounded up so formatted output stays strictly
// within the requested token budget.
func EstimateTokens(text string) int {
	if len(text) == 0 {
		return 0
	}
	return (len(text) + 3) / 4
}

// BuildRepoMap ranks and formats an indexed repository into a deterministic,
// token-budgeted Repository Map suitable for LLM prompts (FR-06, NFR-06).
//
// Files and symbols referenced in req.HintPaths, req.HintSymbols, or
// req.QueryText are prioritized. Tie-breaking is strictly deterministic by
// RelPath and StartLine to preserve local Ollama KV-cache locality (NFR-08).
func BuildRepoMap(index *RepoIndex, req RepoMapRequest) (RepoMap, error) {
	if index == nil {
		return RepoMap{}, fmt.Errorf("%w: nil repo index", ErrInvalidInput)
	}

	budget := req.TokenBudget
	if budget == 0 {
		budget = DefaultTokenBudget
	}
	if budget < 0 {
		return RepoMap{}, fmt.Errorf("%w: TokenBudget must be >= 0, got %d", ErrInvalidInput, budget)
	}
	if budget > HardTokenCeiling {
		return RepoMap{}, fmt.Errorf("%w: TokenBudget (%d) exceeds hard ceiling %d", ErrInvalidInput, budget, HardTokenCeiling)
	}

	if len(index.Files) == 0 {
		return RepoMap{}, nil
	}

	hints := extractHints(req)
	ranked := rankFiles(index.Files, hints)

	// EstimateTokens(s) <= budget holds iff len(s) <= budget*4.
	maxBytes := budget * 4

	// Reserve space for a possible truncation footer when multiple files exist.
	const footerReserve = 64

	var b strings.Builder
	includedFiles := 0
	includedSymbols := 0
	omittedFiles := 0
	truncated := false
	rankedPaths := make([]string, 0, len(ranked))

	for i, rf := range ranked {
		remaining := maxBytes - b.Len()
		// Keep footerReserve consistently whenever any prior file was omitted or
		// later files remain that could be omitted. Only release footerReserve on
		// the final file when no earlier file was omitted.
		needsFooterReserve := omittedFiles > 0 || i < len(ranked)-1
		effectiveRemaining := remaining
		if needsFooterReserve {
			effectiveRemaining = remaining - footerReserve
		}

		// Prevent a single very large file from monopolizing the entire map when
		// additional ranked files exist.
		fileCap := effectiveRemaining
		if len(ranked) > 1 && maxBytes > 512 && fileCap > maxBytes/2 {
			fileCap = maxBytes / 2
		}

		prefixSep := ""
		if b.Len() > 0 {
			prefixSep = "\n"
		}

		block, symCount, partial, ok := renderFileBlock(rf, fileCap-len(prefixSep))
		if !ok && includedFiles == 0 {
			// If no files have been included yet, never reject the top-ranked
			// fitting file due to footerReserve or the half-budget throttle.
			if fileCap < remaining {
				block, symCount, partial, ok = renderFileBlock(rf, remaining-len(prefixSep))
			}
		}
		if !ok {
			omittedFiles++
			truncated = true
			continue
		}

		b.WriteString(prefixSep)
		b.WriteString(block)
		includedFiles++
		includedSymbols += symCount
		rankedPaths = append(rankedPaths, rf.file.RelPath)
		if partial {
			truncated = true
		}
	}

	if truncated && omittedFiles > 0 {
		prefix := ""
		if b.Len() > 0 {
			prefix = "\n"
		}
		footer := fmt.Sprintf("%s# ... (%d more files omitted to fit %d-token budget)", prefix, omittedFiles, budget)
		if b.Len()+len(footer) <= maxBytes {
			b.WriteString(footer)
		}
	}

	content := b.String()
	return RepoMap{
		Content:         content,
		EstimatedTokens: EstimateTokens(content),
		IncludedFiles:   includedFiles,
		IncludedSymbols: includedSymbols,
		OmittedFiles:    omittedFiles,
		Truncated:       truncated,
		RankedPaths:     rankedPaths,
	}, nil
}

type scoredSymbol struct {
	sym   Symbol
	score int
}

type rankedFile struct {
	file          FileSymbols
	score         int
	scoredSymbols []scoredSymbol
}

func rankFiles(files []FileSymbols, hints hintSet) []rankedFile {
	ranked := make([]rankedFile, len(files))

	for i, f := range files {
		relLower := strings.ToLower(f.RelPath)
		baseLower := path.Base(relLower)
		dirLower := path.Dir(relLower)
		relSlash := "/" + relLower
		hasRelDir := strings.Contains(relLower, "/")

		score := 0

		// 1. Path relevance.
		if _, exact := hints.exactPaths[relLower]; exact {
			score += 1000
		} else {
			matchedSuffix := false
			for idx, hp := range hints.exactPathList {
				if strings.HasSuffix(relLower, hints.exactPathSuffixes[idx]) ||
					(hasRelDir && strings.HasSuffix(hp, relSlash)) {
					score += 650
					matchedSuffix = true
					break
				}
			}
			if !matchedSuffix {
				if _, ok := hints.basenames[baseLower]; ok {
					score += 400
				}
			}
		}

		if dirLower != "." && dirLower != "/" {
			if _, sameDir := hints.dirs[dirLower]; sameDir {
				score += 180
			} else {
				dirSlash := "/" + dirLower
				for idx, hintDir := range hints.dirList {
					if strings.HasSuffix(hintDir, dirSlash) || strings.HasSuffix(dirLower, hints.dirSuffixes[idx]) {
						score += 180
						break
					}
				}
			}
		}

		for _, seg := range splitIdentifiers(relLower) {
			if _, ok := hints.explicitID[seg]; ok {
				score += 90
			} else if _, ok := hints.queryID[seg]; ok {
				score += 35
			}
		}

		// 2. Symbol relevance & per-symbol priority.
		sortedSyms := slices.Clone(f.Symbols)
		slices.SortStableFunc(sortedSyms, compareSymbols)

		scoredSyms := make([]scoredSymbol, len(sortedSyms))
		symbolBonus := 0
		exportedCount := 0

		for j, sym := range sortedSyms {
			symScore := symbolKindPriority(sym.Kind)
			if sym.Exported {
				symScore += 20
				exportedCount++
			}

			nameLower := strings.ToLower(sym.Name)
			qualLower := nameLower
			if sym.Parent != "" {
				qualLower = strings.ToLower(sym.Parent) + "." + nameLower
			}

			if _, ok := hints.explicitID[qualLower]; ok {
				symScore += 350
				symbolBonus += 300
			} else if _, ok := hints.explicitID[nameLower]; ok {
				symScore += 300
				symbolBonus += 250
			} else if _, ok := hints.queryID[nameLower]; ok {
				symScore += 140
				symbolBonus += 120
			} else if len(nameLower) >= 4 {
				for _, id := range hints.explicitLongIDs {
					if strings.Contains(nameLower, id) {
						symScore += 60
						symbolBonus += 45
						break
					}
				}
			}

			scoredSyms[j] = scoredSymbol{sym: sym, score: symScore}
		}

		// Cap aggregate symbol bonus so a single noisy file cannot outrank an
		// explicit path match purely by repeating one identifier.
		if symbolBonus > 800 {
			symbolBonus = 800
		}
		score += symbolBonus

		// 3. Structural baseline (prioritizes production code & exported APIs).
		if !isTestFile(relLower) {
			score += 50
		}
		if exportedCount > 10 {
			exportedCount = 10
		}
		score += exportedCount * 3

		depth := strings.Count(relLower, "/")
		if depth < 5 {
			score += (5 - depth) * 4
		}

		ranked[i] = rankedFile{
			file:          f,
			score:         score,
			scoredSymbols: scoredSyms,
		}
	}

	slices.SortStableFunc(ranked, func(a, b rankedFile) int {
		return cmp.Or(
			cmp.Compare(b.score, a.score),
			cmp.Compare(a.file.RelPath, b.file.RelPath),
		)
	})

	return ranked
}

func symbolKindPriority(kind SymbolKind) int {
	switch kind {
	case KindInterface, KindStruct, KindClass:
		return 30
	case KindFunction, KindMethod:
		return 25
	case KindType, KindEnum:
		return 15
	case KindModule:
		return 10
	case KindPackage:
		return 5
	default:
		return 0
	}
}

func isTestFile(rel string) bool {
	relLower := strings.ToLower(rel)
	if strings.Contains(relLower, "/__tests__/") || strings.HasPrefix(relLower, "tests/") {
		return true
	}
	lang, ok := DetectLanguage(relLower)
	if !ok {
		return false
	}
	spec, ok := lookupLanguageSpec(lang)
	if !ok || spec.isTestFile == nil {
		return false
	}
	return spec.isTestFile(relLower, path.Base(relLower))
}

func renderFileBlock(rf rankedFile, maxBytes int) (content string, includedSyms int, partial bool, ok bool) {
	if maxBytes <= 0 {
		return "", 0, false, false
	}

	header := formatFileHeader(rf.file)
	if len(header) > maxBytes {
		return "", 0, false, false
	}

	if len(rf.scoredSymbols) == 0 {
		return header, 0, false, true
	}

	// Fast path: try rendering all symbols in natural source order.
	var full strings.Builder
	full.WriteString(header)
	for _, ss := range rf.scoredSymbols {
		full.WriteByte('\n')
		full.WriteString(formatSymbolLine(ss.sym))
	}
	if full.Len() <= maxBytes {
		return full.String(), len(rf.scoredSymbols), false, true
	}

	// Compact path: select highest-scoring symbols that fit within maxBytes,
	// then sort selected symbols back into StartLine order for readability and
	// KV-cache determinism.
	prioritized := slices.Clone(rf.scoredSymbols)
	slices.SortStableFunc(prioritized, func(a, b scoredSymbol) int {
		return cmp.Or(
			cmp.Compare(b.score, a.score),
			compareSymbols(a.sym, b.sym),
		)
	})

	const omitNoteReserve = 32
	usedBytes := len(header)
	kept := make([]Symbol, 0, len(prioritized))
	reserveLimit := maxBytes - omitNoteReserve
	for _, ss := range prioritized {
		line := formatSymbolLine(ss.sym)
		needed := 1 + len(line)
		// In the compact path at least one symbol will be omitted, so reserve
		// space for "... (+N more symbols)" for all subsequent symbols without
		// dropping a file whose highest-priority fitting symbol fits maxBytes.
		limit := reserveLimit
		if len(kept) == 0 {
			limit = maxBytes
		}
		if usedBytes+needed > limit {
			continue
		}
		kept = append(kept, ss.sym)
		usedBytes += needed
	}

	if len(kept) == 0 {
		return "", 0, false, false
	}

	slices.SortStableFunc(kept, compareSymbols)

	var compact strings.Builder
	compact.WriteString(header)
	for _, sym := range kept {
		compact.WriteByte('\n')
		compact.WriteString(formatSymbolLine(sym))
	}

	omitted := len(rf.scoredSymbols) - len(kept)
	if omitted > 0 {
		note := "\n  ... (+" + strconv.Itoa(omitted) + " more symbols)"
		if compact.Len()+len(note) <= maxBytes {
			compact.WriteString(note)
		}
	}

	return compact.String(), len(kept), omitted > 0, true
}

func formatFileHeader(f FileSymbols) string {
	var meta []string
	meta = append(meta, string(f.Language))
	if f.Package != "" {
		meta = append(meta, "pkg "+f.Package)
	}
	if f.HasParseError {
		meta = append(meta, "parse-error")
	}
	return f.RelPath + " (" + strings.Join(meta, ", ") + ")"
}

func formatSymbolLine(sym Symbol) string {
	lineRange := "L" + strconv.Itoa(sym.StartLine)
	if sym.EndLine > sym.StartLine {
		lineRange += "-L" + strconv.Itoa(sym.EndLine)
	}
	sig := sym.Signature
	if sig == "" {
		sig = string(sym.Kind) + " " + sym.Name
	}
	if sym.Parent != "" && !strings.HasPrefix(sig, "func (") {
		return "  " + lineRange + " [" + sym.Parent + "] " + sig
	}
	return "  " + lineRange + " " + sig
}
