package ast

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/odvcencio/gotreesitter"
)

func TestLanguageRegistryInvariants(t *testing.T) {
	t.Parallel()

	expected := []Language{LangGo, LangTypeScript, LangTSX, LangPython}
	if len(languageSpecs) != len(expected) {
		t.Fatalf("languageSpecs len = %d, want %d", len(languageSpecs), len(expected))
	}

	seenExts := make(map[string]Language)
	for _, lang := range expected {
		spec, ok := lookupLanguageSpec(lang)
		if !ok || spec == nil {
			t.Fatalf("missing languageSpec for %q", lang)
		}
		if spec.language != lang {
			t.Errorf("spec.language = %q, want %q", spec.language, lang)
		}
		if len(spec.exts) == 0 {
			t.Errorf("spec %q has no extensions", lang)
		}
		if spec.loadRaw == nil {
			t.Errorf("spec %q has nil loadRaw", lang)
		}
		if spec.extract == nil {
			t.Errorf("spec %q has nil extract", lang)
		}
		if spec.isTestFile == nil {
			t.Errorf("spec %q has nil isTestFile", lang)
		}

		for _, ext := range spec.exts {
			if prev, dup := seenExts[ext]; dup {
				t.Errorf("duplicate extension %q registered by %q and %q", ext, prev, lang)
			}
			seenExts[ext] = lang

			gotLang, detected := DetectLanguage("src/sample" + ext)
			if !detected || gotLang != lang {
				t.Errorf("DetectLanguage(src/sample%s) = (%q, %v), want (%q, true)", ext, gotLang, detected, lang)
			}
		}
	}

	if g := loadGrammar(Language("unknown")); g != nil {
		t.Errorf("loadGrammar(unknown) = %v, want nil", g)
	}
}

func TestLanguageSpecLazyConcurrentLoad(t *testing.T) {
	t.Parallel()

	var loads atomic.Int64
	sentinel := &gotreesitter.Language{}
	spec := &languageSpec{
		language: LangGo,
		exts:     []string{".go"},
		loadRaw: func() *gotreesitter.Language {
			loads.Add(1)
			return sentinel
		},
	}

	if got := loads.Load(); got != 0 {
		t.Fatalf("expected 0 grammar loads before first call, got %d", got)
	}

	const goroutines = 32
	results := make([]*gotreesitter.Language, goroutines)
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func(idx int) {
			defer wg.Done()
			results[idx] = spec.loadGrammar()
		}(i)
	}
	wg.Wait()

	if got := loads.Load(); got != 1 {
		t.Errorf("loadRaw called %d times, want 1", got)
	}
	for i, res := range results {
		if res != sentinel {
			t.Errorf("goroutine %d got %p, want %p", i, res, sentinel)
		}
	}
}

func TestIsTestFileLanguageDelegation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		rel  string
		want bool
	}{
		{rel: "internal/ast/indexer_test.go", want: true},
		{rel: "internal/ast/indexer.go", want: false},
		{rel: "web/app.test.ts", want: true},
		{rel: "web/app.spec.ts", want: true},
		{rel: "web/app.ts", want: false},
		{rel: "web/Button.test.tsx", want: true},
		{rel: "web/Button.spec.tsx", want: true},
		{rel: "web/Button.tsx", want: false},
		{rel: "services/test_orders.py", want: true},
		{rel: "services/Test_Orders.py", want: true},
		{rel: "services/orders_test.py", want: true},
		{rel: "services/orders.py", want: false},
		{rel: "web/__tests__/helpers.ts", want: true},
		{rel: "tests/conftest.py", want: true},
		{rel: "README.md", want: false},
	}

	for _, tc := range tests {
		if got := isTestFile(tc.rel); got != tc.want {
			t.Errorf("isTestFile(%q) = %v, want %v", tc.rel, got, tc.want)
		}
	}
}
