package ast

import (
	"path"
	"strings"
	"sync"

	"github.com/odvcencio/gotreesitter"
)

// languageSpec centralizes per-language grammar loading, extension detection,
// AST symbol extraction, default package resolution, and test-file matching so
// language-specific behavior stays isolated in one file per language.
type languageSpec struct {
	language Language
	exts     []string
	loadRaw  func() *gotreesitter.Language
	extract  func(root *gotreesitter.Node, lang *gotreesitter.Language, relPath string, src []byte) (pkgName string, symbols []Symbol)

	// defaultPackage optionally derives a fallback package/module name from
	// relPath before parsing (e.g., Python module paths on empty or errored files).
	defaultPackage func(relPath string) string
	// isTestFile reports whether a lowercased file path/basename matches this
	// language's test file naming conventions.
	isTestFile func(relLower, base string) bool

	once    sync.Once
	grammar *gotreesitter.Language
}

func (s *languageSpec) loadGrammar() *gotreesitter.Language {
	if s == nil || s.loadRaw == nil {
		return nil
	}
	s.once.Do(func() {
		s.grammar = s.loadRaw()
	})
	return s.grammar
}

var (
	languageSpecs = map[Language]*languageSpec{
		LangGo:         newGoLanguageSpec(),
		LangTypeScript: newTSLanguageSpec(),
		LangTSX:        newTSXLanguageSpec(),
		LangPython:     newPythonLanguageSpec(),
	}

	extensionToLanguage = buildExtensionMap(languageSpecs)
)

func buildExtensionMap(specs map[Language]*languageSpec) map[string]Language {
	extMap := make(map[string]Language, len(specs))
	for lang, spec := range specs {
		if spec == nil {
			continue
		}
		for _, ext := range spec.exts {
			extMap[strings.ToLower(ext)] = lang
		}
	}
	return extMap
}

// DetectLanguage maps a file path extension to a supported AST Language.
func DetectLanguage(relPath string) (Language, bool) {
	ext := strings.ToLower(path.Ext(strings.ReplaceAll(relPath, `\`, "/")))
	lang, ok := extensionToLanguage[ext]
	return lang, ok
}

func lookupLanguageSpec(lang Language) (*languageSpec, bool) {
	spec, ok := languageSpecs[lang]
	return spec, ok && spec != nil
}

// loadGrammar lazily initializes and returns the gotreesitter Language grammar
// for lang. Only grammars actually encountered in a repository are decoded,
// preserving Worker Host VmHWM headroom on single-language repositories (NFR-05).
func loadGrammar(lang Language) *gotreesitter.Language {
	spec, ok := lookupLanguageSpec(lang)
	if !ok {
		return nil
	}
	return spec.loadGrammar()
}
