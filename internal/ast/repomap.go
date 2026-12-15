package ast

import (
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxQueryTextBytes   = 32 * 1024
	maxQueryTokens      = 1024
	maxHintPaths        = 256
	maxHintSymbols      = 256
	maxQueryIdentifiers = 512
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

type hintSet struct {
	exactPaths        map[string]struct{}
	exactPathList     []string
	exactPathSuffixes []string
	basenames         map[string]struct{}
	dirs              map[string]struct{}
	dirList           []string
	dirSuffixes       []string
	explicitID        map[string]struct{}
	explicitLongIDs   []string
	queryID           map[string]struct{}
}

func extractHints(req RepoMapRequest) hintSet {
	h := hintSet{
		exactPaths: make(map[string]struct{}),
		basenames:  make(map[string]struct{}),
		dirs:       make(map[string]struct{}),
		explicitID: make(map[string]struct{}),
		queryID:    make(map[string]struct{}),
	}

	addPathHint := func(raw string) {
		norm := normalizeHintPath(raw)
		if norm == "" {
			return
		}
		if _, exists := h.exactPaths[norm]; exists {
			return
		}
		if len(h.exactPaths) >= maxHintPaths {
			return
		}
		h.exactPaths[norm] = struct{}{}
		h.exactPathList = append(h.exactPathList, norm)
		h.exactPathSuffixes = append(h.exactPathSuffixes, "/"+norm)

		base := path.Base(norm)
		if base != "" && base != "." && base != "/" {
			h.basenames[base] = struct{}{}
		}
		dir := path.Dir(norm)
		if dir != "" && dir != "." && dir != "/" {
			if _, exists := h.dirs[dir]; !exists {
				h.dirs[dir] = struct{}{}
				h.dirList = append(h.dirList, dir)
				h.dirSuffixes = append(h.dirSuffixes, "/"+dir)
			}
		}
	}

	addExplicitID := func(id string) {
		if id == "" {
			return
		}
		if _, exists := h.explicitID[id]; exists {
			return
		}
		if len(h.explicitID) >= maxHintSymbols {
			return
		}
		h.explicitID[id] = struct{}{}
		if len(id) >= 4 {
			h.explicitLongIDs = append(h.explicitLongIDs, id)
		}
	}

	for _, p := range req.HintPaths {
		if len(h.exactPaths) >= maxHintPaths {
			break
		}
		addPathHint(p)
	}

	for _, sym := range req.HintSymbols {
		if len(h.explicitID) >= maxHintSymbols {
			break
		}
		cleaned := strings.ToLower(strings.TrimSpace(sym))
		if cleaned == "" {
			continue
		}
		addExplicitID(cleaned)
		for _, part := range splitIdentifiers(cleaned) {
			if len(part) < 3 {
				continue
			}
			if _, stop := queryStopwords[part]; stop {
				continue
			}
			addExplicitID(part)
		}
	}

	if req.QueryText != "" {
		extractQueryHints(req.QueryText, addPathHint, h.queryID)
	}

	return h
}

func normalizeHintPath(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "`\"'()[]{}<>,;:")
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, `\`, "/")
	// Strip trailing :line or :line:col suffixes common in stack traces and CI logs.
	if idx := strings.LastIndexByte(s, ':'); idx > 0 {
		suffix := s[idx+1:]
		if isDigits(suffix) {
			s = s[:idx]
			if idx2 := strings.LastIndexByte(s, ':'); idx2 > 0 && isDigits(s[idx2+1:]) {
				s = s[:idx2]
			}
		}
	}
	s = path.Clean(s)
	s = strings.TrimLeft(s, "/")
	if s == "" || s == "." || s == ".." || strings.HasPrefix(s, "../") {
		return ""
	}
	return strings.ToLower(s)
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func extractQueryHints(query string, addPath func(string), queryIDs map[string]struct{}) {
	if len(query) > maxQueryTextBytes {
		cutoff := maxQueryTextBytes
		for cutoff > 0 && !utf8.RuneStart(query[cutoff]) {
			cutoff--
		}
		query = query[:cutoff]
	}

	tokens := 0
	for i := 0; i < len(query) && tokens < maxQueryTokens; {
		for i < len(query) {
			r, size := utf8.DecodeRuneInString(query[i:])
			if !unicode.IsSpace(r) {
				break
			}
			i += size
		}
		if i >= len(query) {
			break
		}
		start := i
		for i < len(query) {
			r, size := utf8.DecodeRuneInString(query[i:])
			if unicode.IsSpace(r) {
				break
			}
			i += size
		}
		tokens++

		tok := strings.Trim(query[start:i], "`\"'()[]{}<>,;:!?*")
		if tok == "" {
			continue
		}
		if looksLikeSourcePath(tok) {
			addPath(tok)
		}
		if len(queryIDs) >= maxQueryIdentifiers {
			continue
		}
		for _, id := range splitIdentifiers(tok) {
			if len(id) < 3 {
				continue
			}
			if _, stop := queryStopwords[id]; stop {
				continue
			}
			if _, exists := queryIDs[id]; !exists {
				if len(queryIDs) >= maxQueryIdentifiers {
					break
				}
				queryIDs[id] = struct{}{}
			}
		}
	}
}

func looksLikeSourcePath(tok string) bool {
	if tok == "" || strings.Contains(tok, "://") {
		return false
	}
	norm := normalizeHintPath(tok)
	if norm == "" {
		return false
	}
	if _, ok := DetectLanguage(norm); ok {
		return true
	}
	if !strings.ContainsAny(tok, `/\`) {
		return false
	}
	// Reject prose slash-tokens (e.g., "client/server", "and/or", "HTTP/1.1",
	// "2026/12/14", "application/json"). Accept extensionless paths only when
	// explicitly relative ("./", ".\") or having 3+ valid path segments.
	hasRelPrefix := strings.HasPrefix(tok, "./") || strings.HasPrefix(tok, `.\`)
	segs := strings.Split(norm, "/")
	if !hasRelPrefix && len(segs) < 3 {
		return false
	}
	hasAlphaSeg := false
	for _, seg := range segs {
		if !isPathLikeSegment(seg) {
			return false
		}
		if _, stop := queryStopwords[seg]; stop {
			return false
		}
		if hasASCIIAlpha(seg) {
			hasAlphaSeg = true
		}
	}
	return hasAlphaSeg
}

func isPathLikeSegment(seg string) bool {
	if seg == "" {
		return false
	}
	hasAlpha := false
	hasDot := false
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		switch {
		case c >= 'a' && c <= 'z':
			hasAlpha = true
		case c >= '0' && c <= '9', c == '_', c == '-':
		case c == '.':
			hasDot = true
		default:
			return false
		}
	}
	// Reject purely numeric version tokens like "1.1" or "2.0".
	if hasDot && !hasAlpha {
		return false
	}
	return true
}

func hasASCIIAlpha(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'a' && s[i] <= 'z' {
			return true
		}
	}
	return false
}

func splitIdentifiers(s string) []string {
	var parts []string
	start := -1
	for i, r := range s {
		isIdent := unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
		if isIdent {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			parts = append(parts, strings.ToLower(s[start:i]))
			start = -1
		}
	}
	if start >= 0 {
		parts = append(parts, strings.ToLower(s[start:]))
	}
	return parts
}

var queryStopwords = map[string]struct{}{
	"the": {}, "and": {}, "for": {}, "with": {}, "that": {}, "this": {},
	"from": {}, "into": {}, "when": {}, "where": {}, "what": {}, "which": {},
	"have": {}, "has": {}, "had": {}, "not": {}, "but": {}, "are": {},
	"was": {}, "were": {}, "will": {}, "can": {}, "should": {}, "must": {},
	"func": {}, "return": {}, "error": {}, "true": {}, "false": {}, "nil": {},
	"none": {}, "def": {}, "class": {}, "import": {}, "const": {}, "let": {},
	"var": {}, "export": {}, "default": {}, "type": {}, "struct": {},
	"interface": {}, "package": {}, "string": {}, "int": {}, "bool": {},
	"byte": {}, "any": {}, "void": {}, "async": {}, "await": {}, "self": {},
	"issue": {}, "fix": {}, "bug": {}, "fail": {}, "failed": {}, "failing": {},
	"test": {}, "tests": {}, "line": {}, "file": {}, "files": {},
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
		sortedSyms := make([]Symbol, len(f.Symbols))
		copy(sortedSyms, f.Symbols)
		sort.SliceStable(sortedSyms, func(a, b int) bool {
			return symbolLess(sortedSyms[a], sortedSyms[b])
		})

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

	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].file.RelPath < ranked[j].file.RelPath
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
	prioritized := make([]scoredSymbol, len(rf.scoredSymbols))
	copy(prioritized, rf.scoredSymbols)
	sort.SliceStable(prioritized, func(i, j int) bool {
		if prioritized[i].score != prioritized[j].score {
			return prioritized[i].score > prioritized[j].score
		}
		return symbolLess(prioritized[i].sym, prioritized[j].sym)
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

	sort.SliceStable(kept, func(i, j int) bool {
		return symbolLess(kept[i], kept[j])
	})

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
