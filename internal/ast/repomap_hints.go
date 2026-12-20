package ast

import (
	"path"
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
