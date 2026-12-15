package ast

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestEstimateTokens(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   string
		want int
	}{
		{in: "", want: 0},
		{in: "a", want: 1},
		{in: "abcd", want: 1},
		{in: "abcde", want: 2},
		{in: strings.Repeat("x", 400), want: 100},
	}

	for _, tc := range tests {
		if got := EstimateTokens(tc.in); got != tc.want {
			t.Errorf("EstimateTokens(len=%d) = %d, want %d", len(tc.in), got, tc.want)
		}
	}
}

func TestBuildRepoMapValidation(t *testing.T) {
	t.Parallel()

	empty := &RepoIndex{}
	tests := []struct {
		name          string
		index         *RepoIndex
		req           RepoMapRequest
		wantErrSubstr string
	}{
		{
			name:          "nil index rejected",
			index:         nil,
			req:           RepoMapRequest{},
			wantErrSubstr: "nil repo index",
		},
		{
			name:          "negative token budget rejected",
			index:         empty,
			req:           RepoMapRequest{TokenBudget: -1},
			wantErrSubstr: "TokenBudget must be >= 0",
		},
		{
			name:          "token budget above hard ceiling rejected",
			index:         empty,
			req:           RepoMapRequest{TokenBudget: HardTokenCeiling + 1},
			wantErrSubstr: "exceeds hard ceiling",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := BuildRepoMap(tc.index, tc.req)
			if err == nil {
				t.Fatalf("BuildRepoMap expected error containing %q, got nil", tc.wantErrSubstr)
			}
			if !errors.Is(err, ErrInvalidInput) {
				t.Errorf("error = %v, want errors.Is(ErrInvalidInput)", err)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantErrSubstr)
			}
		})
	}
}

func TestBuildRepoMapEmptyIndex(t *testing.T) {
	t.Parallel()

	m, err := BuildRepoMap(&RepoIndex{}, RepoMapRequest{})
	if err != nil {
		t.Fatalf("BuildRepoMap(empty): %v", err)
	}
	if m.Content != "" || m.EstimatedTokens != 0 || m.IncludedFiles != 0 || m.Truncated {
		t.Errorf("unexpected non-empty RepoMap: %+v", m)
	}
}

func TestBuildRepoMapRankingPrioritizesHints(t *testing.T) {
	t.Parallel()

	files := make([]FileSymbols, 0, 35)
	for i := 0; i < 30; i++ {
		files = append(files, FileSymbols{
			RelPath:  fmt.Sprintf("internal/misc/module_%02d.go", i),
			Language: LangGo,
			Package:  "misc",
			Symbols: []Symbol{
				{Kind: KindPackage, Name: "misc", Signature: "package misc", Exported: true, StartLine: 1, EndLine: 1},
				{Kind: KindFunction, Name: fmt.Sprintf("MiscHelper%02d", i), Signature: fmt.Sprintf("func MiscHelper%02d() error", i), Exported: true, StartLine: 5, EndLine: 15},
			},
		})
	}
	files = append(files,
		FileSymbols{
			RelPath:  "internal/billing/invoice.go",
			Language: LangGo,
			Package:  "billing",
			Symbols: []Symbol{
				{Kind: KindPackage, Name: "billing", Signature: "package billing", Exported: true, StartLine: 1, EndLine: 1},
				{Kind: KindStruct, Name: "Invoice", Signature: "type Invoice struct", Exported: true, StartLine: 4, EndLine: 10},
				{Kind: KindMethod, Name: "CalculateProration", Parent: "Invoice", Signature: "func (inv *Invoice) CalculateProration(days int) int", Exported: true, StartLine: 12, EndLine: 30},
			},
		},
		FileSymbols{
			RelPath:  "internal/billing/invoice_test.go",
			Language: LangGo,
			Package:  "billing",
			Symbols: []Symbol{
				{Kind: KindFunction, Name: "TestCalculateProration", Signature: "func TestCalculateProration(t *testing.T)", Exported: true, StartLine: 5, EndLine: 20},
			},
		},
		FileSymbols{
			RelPath:  "internal/billing/tax.go",
			Language: LangGo,
			Package:  "billing",
			Symbols: []Symbol{
				{Kind: KindFunction, Name: "ApplyVAT", Signature: "func ApplyVAT(cents int) int", Exported: true, StartLine: 4, EndLine: 10},
			},
		},
	)

	idx := &RepoIndex{Files: files}

	// QueryText resembling a CI failure stack trace referencing invoice.go:24 and CalculateProration.
	m, err := BuildRepoMap(idx, RepoMapRequest{
		TokenBudget: 1500,
		QueryText:   "FAIL internal/billing/invoice.go:24: CalculateProration returned negative amount",
	})
	if err != nil {
		t.Fatalf("BuildRepoMap: %v", err)
	}
	if len(m.RankedPaths) < 3 {
		t.Fatalf("expected >= 3 ranked files, got %v", m.RankedPaths)
	}
	if m.RankedPaths[0] != "internal/billing/invoice.go" {
		t.Errorf("rank #1 = %q, want internal/billing/invoice.go (ranked=%v)", m.RankedPaths[0], m.RankedPaths[:5])
	}
	// Sibling file in internal/billing should rank ahead of unrelated internal/misc files.
	billingSiblingRank := -1
	firstMiscRank := -1
	for i, p := range m.RankedPaths {
		if p == "internal/billing/tax.go" && billingSiblingRank < 0 {
			billingSiblingRank = i
		}
		if strings.HasPrefix(p, "internal/misc/") && firstMiscRank < 0 {
			firstMiscRank = i
		}
	}
	if billingSiblingRank < 0 || (firstMiscRank >= 0 && billingSiblingRank > firstMiscRank) {
		t.Errorf("expected sibling internal/billing/tax.go (rank %d) ahead of internal/misc/* (rank %d)", billingSiblingRank, firstMiscRank)
	}
	if !strings.Contains(m.Content, "CalculateProration") {
		t.Errorf("expected RepoMap content to include CalculateProration")
	}

	// Explicit HintSymbols alone should also elevate invoice.go to #1.
	mSym, err := BuildRepoMap(idx, RepoMapRequest{
		TokenBudget: 1000,
		HintSymbols: []string{"Invoice.CalculateProration"},
	})
	if err != nil {
		t.Fatalf("BuildRepoMap(HintSymbols): %v", err)
	}
	if len(mSym.RankedPaths) == 0 || mSym.RankedPaths[0] != "internal/billing/invoice.go" {
		t.Errorf("HintSymbols rank #1 = %v, want internal/billing/invoice.go", mSym.RankedPaths)
	}
}

func buildLargeSyntheticIndex(fileCount, symbolsPerFile int) *RepoIndex {
	files := make([]FileSymbols, 0, fileCount)
	for f := 0; f < fileCount; f++ {
		rel := fmt.Sprintf("internal/pkg%03d/service_%03d.go", f/10, f)
		syms := make([]Symbol, 0, symbolsPerFile)
		for s := 0; s < symbolsPerFile; s++ {
			name := fmt.Sprintf("HandleOperation_%03d_%02d", f, s)
			syms = append(syms, Symbol{
				Kind:      KindMethod,
				Name:      name,
				Parent:    fmt.Sprintf("Service%03d", f),
				Signature: fmt.Sprintf("func (s *Service%03d) %s(ctx context.Context, input string) (string, error)", f, name),
				Exported:  s%2 == 0,
				StartLine: 10 + s*10,
				EndLine:   18 + s*10,
			})
		}
		files = append(files, FileSymbols{
			RelPath:  rel,
			Language: LangGo,
			Package:  fmt.Sprintf("pkg%03d", f/10),
			Symbols:  syms,
		})
	}
	return &RepoIndex{
		Files: files,
		Stats: IndexStats{
			IndexedFiles: fileCount,
			TotalSymbols: fileCount * symbolsPerFile,
		},
	}
}

func TestBuildRepoMapTokenBudgetScoping(t *testing.T) {
	t.Parallel()

	// ~200 files x 20 symbols = 4,000 symbols (> 90,000 tokens unfiltered).
	largeIdx := buildLargeSyntheticIndex(200, 20)
	targetPath := "internal/pkg015/service_157.go"
	targetSym := "HandleOperation_157_12"

	tests := []struct {
		name           string
		reqBudget      int
		wantMaxTokens  int
		wantHasContent bool
	}{
		{
			name:           "default 3000 token budget when zero",
			reqBudget:      0,
			wantMaxTokens:  DefaultTokenBudget,
			wantHasContent: true,
		},
		{
			name:           "lower target bound 2000 tokens",
			reqBudget:      2000,
			wantMaxTokens:  2000,
			wantHasContent: true,
		},
		{
			name:           "upper target bound 4000 tokens",
			reqBudget:      4000,
			wantMaxTokens:  4000,
			wantHasContent: true,
		},
		{
			name:           "hard ceiling 6000 tokens",
			reqBudget:      HardTokenCeiling,
			wantMaxTokens:  HardTokenCeiling,
			wantHasContent: true,
		},
		{
			name:           "tight 500 token budget",
			reqBudget:      500,
			wantMaxTokens:  500,
			wantHasContent: true,
		},
		{
			name:           "tiny adversarial 16 token budget never overflows",
			reqBudget:      16,
			wantMaxTokens:  16,
			wantHasContent: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			m, err := BuildRepoMap(largeIdx, RepoMapRequest{
				TokenBudget: tc.reqBudget,
				HintPaths:   []string{targetPath},
				HintSymbols: []string{targetSym},
			})
			if err != nil {
				t.Fatalf("BuildRepoMap: %v", err)
			}

			if m.EstimatedTokens > tc.wantMaxTokens {
				t.Errorf("EstimatedTokens = %d, exceeds budget %d", m.EstimatedTokens, tc.wantMaxTokens)
			}
			if len(m.Content) > tc.wantMaxTokens*4 {
				t.Errorf("len(Content) = %d bytes, exceeds budget*4 (%d)", len(m.Content), tc.wantMaxTokens*4)
			}
			if !m.Truncated || m.OmittedFiles == 0 {
				t.Errorf("expected large repo map to be truncated with omitted files: %+v", m)
			}
			if tc.wantHasContent {
				if m.IncludedFiles == 0 || m.IncludedSymbols == 0 {
					t.Errorf("expected non-empty included files/symbols, got %+v", m)
				}
				if m.RankedPaths[0] != targetPath {
					t.Errorf("rank #1 = %q, want hinted %q", m.RankedPaths[0], targetPath)
				}
				if !strings.Contains(m.Content, targetSym) {
					t.Errorf("expected hinted symbol %q in scoped RepoMap", targetSym)
				}
			} else if m.IncludedFiles == 0 && strings.HasPrefix(m.Content, "\n") {
				t.Errorf("footer-only RepoMap must not start with leading newline: %q", m.Content)
			}
		})
	}
}

func TestBuildRepoMapDeterministic(t *testing.T) {
	t.Parallel()

	idx := buildLargeSyntheticIndex(60, 12)
	req := RepoMapRequest{
		TokenBudget: 2500,
		QueryText:   "panic in service_033.go HandleOperation_033_06",
	}

	first, err := BuildRepoMap(idx, req)
	if err != nil {
		t.Fatalf("first BuildRepoMap: %v", err)
	}
	for i := 0; i < 10; i++ {
		next, err := BuildRepoMap(idx, req)
		if err != nil {
			t.Fatalf("run %d BuildRepoMap: %v", i, err)
		}
		if next.Content != first.Content {
			t.Fatalf("run %d produced non-deterministic RepoMap content", i)
		}
		if strings.Join(next.RankedPaths, ",") != strings.Join(first.RankedPaths, ",") {
			t.Fatalf("run %d produced non-deterministic RankedPaths", i)
		}
	}
}

func TestBuildRepoMapFooterReserveNoRankingInversion(t *testing.T) {
	t.Parallel()

	makeBlockFile := func(relPath, pkg, symName string, sigPad int) FileSymbols {
		sig := fmt.Sprintf("func %s(%s) error", symName, strings.Repeat("a", sigPad))
		return FileSymbols{
			RelPath:  relPath,
			Language: LangGo,
			Package:  pkg,
			Symbols: []Symbol{
				{Kind: KindFunction, Name: symName, Signature: sig, Exported: true, StartLine: 1, EndLine: 5},
			},
		}
	}

	t.Run("tight budget includes top-ranked hinted file instead of inverting to last file", func(t *testing.T) {
		t.Parallel()

		// Both files render to ~160B; TokenBudget=50 gives maxBytes=200.
		// Previously footerReserve (64B) penalized file 0 (limit 136B -> omitted)
		// while dropping reserve on last file 1 (limit 200B -> included!).
		idx := &RepoIndex{
			Files: []FileSymbols{
				makeBlockFile("internal/billing/invoice.go", "billing", "ChargeInvoice", 100),
				makeBlockFile("internal/misc/unrelated.go", "misc", "DoUnrelated", 100),
			},
		}
		m, err := BuildRepoMap(idx, RepoMapRequest{
			TokenBudget: 50,
			HintPaths:   []string{"internal/billing/invoice.go"},
		})
		if err != nil {
			t.Fatalf("BuildRepoMap: %v", err)
		}
		if m.EstimatedTokens > 50 || len(m.Content) > 200 {
			t.Fatalf("exceeded budget: tokens=%d bytes=%d", m.EstimatedTokens, len(m.Content))
		}
		if len(m.RankedPaths) != 1 || m.RankedPaths[0] != "internal/billing/invoice.go" {
			t.Errorf("RankedPaths = %v, want [internal/billing/invoice.go]", m.RankedPaths)
		}
	})

	t.Run("mid-budget never lets lowest-ranked last file bypass footerReserve after earlier omission", func(t *testing.T) {
		t.Parallel()

		// 4 files: first two fit comfortably; remaining bytes sit in [blockLen, blockLen+64)
		// so file 2 (higher score) fails under footerReserve. File 3 (lowest score, same size)
		// must also respect footerReserve rather than jumping ahead of file 2.
		idx := &RepoIndex{
			Files: []FileSymbols{
				makeBlockFile("internal/a/top1.go", "a", "TopOne", 110),
				makeBlockFile("internal/a/top2.go", "a", "TopTwo", 110),
				makeBlockFile("internal/b/mid.go", "b", "MidFile", 110),
				makeBlockFile("internal/z/last_test.go", "z", "TestLast", 110),
			},
		}
		// Compute exact block size of top1 + "\n" + top2 to place remaining right inside
		// [blockLen, blockLen+64).
		r := rankFiles(idx.Files, extractHints(RepoMapRequest{
			HintPaths: []string{"internal/a/top1.go", "internal/a/top2.go"},
		}))
		b0, _, _, _ := renderFileBlock(r[0], 1000)
		b1, _, _, _ := renderFileBlock(r[1], 1000)
		b2, _, _, _ := renderFileBlock(r[2], 1000)
		targetBytes := len(b0) + 1 + len(b1) + 1 + len(b2) + 20 // leaves len(b2)+20 (< len(b2)+64)
		budget := (targetBytes + 3) / 4

		m, err := BuildRepoMap(idx, RepoMapRequest{
			TokenBudget: budget,
			HintPaths:   []string{"internal/a/top1.go", "internal/a/top2.go"},
		})
		if err != nil {
			t.Fatalf("BuildRepoMap: %v", err)
		}
		for _, p := range m.RankedPaths {
			if p == "internal/z/last_test.go" {
				t.Errorf("ranking inversion: lowest-ranked last_test.go included while mid.go was omitted (RankedPaths=%v)", m.RankedPaths)
			}
		}
	})
}

func TestRenderFileBlockOmitNoteReserveNoInversion(t *testing.T) {
	t.Parallel()

	t.Run("does not drop file whose top symbol fits maxBytes", func(t *testing.T) {
		t.Parallel()

		rf := rankedFile{
			file: FileSymbols{RelPath: "pkg/a.go", Language: LangGo, Package: "pkg"},
			scoredSymbols: []scoredSymbol{
				{sym: Symbol{Kind: KindFunction, Name: "Primary", Signature: "func Primary(" + strings.Repeat("x", 125) + ")", StartLine: 1, EndLine: 5}, score: 300},
				{sym: Symbol{Kind: KindFunction, Name: "Secondary", Signature: "func Secondary(" + strings.Repeat("y", 125) + ")", StartLine: 7, EndLine: 10}, score: 200},
			},
		}
		block, count, partial, ok := renderFileBlock(rf, 200)
		if !ok {
			t.Fatalf("renderFileBlock dropped file even though #1 symbol fits maxBytes=200")
		}
		if count != 1 || !partial {
			t.Errorf("got count=%d partial=%v, want count=1 partial=true", count, partial)
		}
		if len(block) > 200 {
			t.Errorf("len(block) = %d > 200", len(block))
		}
		if !strings.Contains(block, "Primary") {
			t.Errorf("expected Primary symbol in block: %q", block)
		}
	})

	t.Run("lower-scored symbol cannot eat reserved omit-note bytes after higher symbol skipped", func(t *testing.T) {
		t.Parallel()

		rf := rankedFile{
			file: FileSymbols{RelPath: "pkg/b.go", Language: LangGo, Package: "pkg"},
			scoredSymbols: []scoredSymbol{
				{sym: Symbol{Kind: KindFunction, Name: "TopHit", Signature: "func TopHit(" + strings.Repeat("a", 80) + ")", StartLine: 1, EndLine: 2}, score: 300},
				{sym: Symbol{Kind: KindFunction, Name: "HighSkipped", Signature: "func HighSkipped(" + strings.Repeat("b", 80) + ")", StartLine: 4, EndLine: 5}, score: 250},
				{sym: Symbol{Kind: KindFunction, Name: "Med", Signature: "func Med(" + strings.Repeat("c", 25) + ")", StartLine: 7, EndLine: 8}, score: 20},
				{sym: Symbol{Kind: KindFunction, Name: "LowGreedy", Signature: "func LowGreedy()", StartLine: 10, EndLine: 11}, score: 5},
			},
		}
		// Header is ~22B; TopHit line ~102B; Med line ~45B -> used ~169B.
		// With maxBytes=200, reserveLimit=168 -> TopHit (124B) kept, HighSkipped skipped,
		// Med (124+46=170 > 168) skipped, LowGreedy (124+27=151 <= 168) kept -> used=151B,
		// leaving 49B so omit note fits cleanly without any symbol eating the final 32B reserve.
		// Let's also verify directly when remaining after kept is <= 32B: LowGreedy must NOT fit.
		rfTight := rankedFile{
			file: FileSymbols{RelPath: "pkg/b.go", Language: LangGo, Package: "pkg"},
			scoredSymbols: []scoredSymbol{
				{sym: Symbol{Kind: KindFunction, Name: "TopHit", Signature: "func TopHit(" + strings.Repeat("a", 120) + ")", StartLine: 1, EndLine: 2}, score: 300},
				{sym: Symbol{Kind: KindFunction, Name: "HighSkipped", Signature: "func HighSkipped(" + strings.Repeat("b", 50) + ")", StartLine: 4, EndLine: 5}, score: 250},
				{sym: Symbol{Kind: KindFunction, Name: "LowTiny", Signature: "func X()", StartLine: 10, EndLine: 11}, score: 5},
			},
		}
		// Header=22B, TopHit line=145B -> used=167B, maxBytes=195 -> reserveLimit=163.
		// TopHit kept (len(kept)==0, 167 <= 195). Remaining=28B <= 32B.
		// LowTiny (17B) would have fit 167+17=184 <= 195 if reserve was dropped,
		// but must be skipped so omit note space is preserved!
		block, count, partial, ok := renderFileBlock(rfTight, 195)
		if !ok || !partial {
			t.Fatalf("renderFileBlock got ok=%v partial=%v, want true/true", ok, partial)
		}
		if count != 1 {
			t.Errorf("included count = %d, want 1 (LowTiny must not eat reserved omit-note bytes): %q", count, block)
		}
		if strings.Contains(block, "func X()") {
			t.Errorf("LowTiny ate reserved omit-note bytes: %q", block)
		}
		if !strings.Contains(block, "(+2 more symbols)") {
			t.Errorf("expected omit note in block: %q", block)
		}

		// Sanity-check rf too.
		b2, _, _, ok2 := renderFileBlock(rf, 200)
		if !ok2 || len(b2) > 200 {
			t.Errorf("renderFileBlock(rf) failed or overflowed: ok=%v len=%d", ok2, len(b2))
		}
	})
}

func TestBuildRepoMapAbsoluteCIWindowsAndGitDiffPaths(t *testing.T) {
	t.Parallel()

	if got := normalizeHintPath("///etc/passwd"); strings.HasPrefix(got, "/") || got != "etc/passwd" {
		t.Errorf("normalizeHintPath(///etc/passwd) = %q, want etc/passwd", got)
	}

	idx := &RepoIndex{
		Files: []FileSymbols{
			{
				RelPath:  "other/invoice.go",
				Language: LangGo,
				Package:  "other",
				Symbols:  []Symbol{{Kind: KindFunction, Name: "OtherFn", Signature: "func OtherFn()", Exported: true, StartLine: 1, EndLine: 3}},
			},
			{
				RelPath:  "internal/billing/invoice.go",
				Language: LangGo,
				Package:  "billing",
				Symbols:  []Symbol{{Kind: KindFunction, Name: "Bill", Signature: "func Bill()", Exported: true, StartLine: 1, EndLine: 3}},
			},
			{
				RelPath:  "internal/billing/tax.go",
				Language: LangGo,
				Package:  "billing",
				Symbols:  []Symbol{{Kind: KindFunction, Name: "Tax", Signature: "func Tax()", Exported: true, StartLine: 1, EndLine: 3}},
			},
			{
				RelPath:  "internal/misc/noise.go",
				Language: LangGo,
				Package:  "misc",
				Symbols:  []Symbol{{Kind: KindFunction, Name: "Noise", Signature: "func Noise()", Exported: true, StartLine: 1, EndLine: 3}},
			},
		},
	}

	tests := []struct {
		name  string
		query string
	}{
		{
			name:  "absolute Linux CI path with line",
			query: "FAIL /workspace/internal/billing/invoice.go:24 panic",
		},
		{
			name:  "multi-slash absolute path with line:col",
			query: "FAIL ///workspace/internal/billing/invoice.go:24:8 panic",
		},
		{
			name:  "absolute Windows path with line",
			query: `FAIL C:\dev\Graft\internal\billing\invoice.go:24 panic`,
		},
		{
			name:  "git diff a/ prefix path",
			query: "diff --git a/internal/billing/invoice.go b/internal/billing/invoice.go",
		},
		{
			name:  "relative suffix path",
			query: "failure in billing/invoice.go:24",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			m, err := BuildRepoMap(idx, RepoMapRequest{
				TokenBudget: 1000,
				QueryText:   tc.query,
			})
			if err != nil {
				t.Fatalf("BuildRepoMap: %v", err)
			}
			if len(m.RankedPaths) < 3 {
				t.Fatalf("expected >= 3 ranked paths, got %v", m.RankedPaths)
			}
			// Target file must beat basename-colliding other/invoice.go!
			if m.RankedPaths[0] != "internal/billing/invoice.go" {
				t.Errorf("rank #1 = %q, want internal/billing/invoice.go (all=%v)", m.RankedPaths[0], m.RankedPaths)
			}
			// Sibling file in internal/billing/ must outrank unrelated internal/misc/noise.go.
			taxIdx, noiseIdx := -1, -1
			for i, p := range m.RankedPaths {
				if p == "internal/billing/tax.go" {
					taxIdx = i
				}
				if p == "internal/misc/noise.go" {
					noiseIdx = i
				}
			}
			if taxIdx < 0 || noiseIdx < 0 || taxIdx > noiseIdx {
				t.Errorf("expected sibling internal/billing/tax.go (idx %d) ahead of internal/misc/noise.go (idx %d) in %v", taxIdx, noiseIdx, m.RankedPaths)
			}
		})
	}

	// Verify root main.go does not tie with cmd/worker/main.go on /workspace/cmd/worker/main.go:10.
	rootIdx := &RepoIndex{
		Files: []FileSymbols{
			{RelPath: "main.go", Language: LangGo, Package: "main", Symbols: []Symbol{{Kind: KindFunction, Name: "main", Signature: "func main()", StartLine: 1, EndLine: 2}}},
			{RelPath: "cmd/worker/main.go", Language: LangGo, Package: "main", Symbols: []Symbol{{Kind: KindFunction, Name: "main", Signature: "func main()", StartLine: 1, EndLine: 2}}},
		},
	}
	mRoot, err := BuildRepoMap(rootIdx, RepoMapRequest{
		TokenBudget: 500,
		QueryText:   "panic at /workspace/cmd/worker/main.go:10",
	})
	if err != nil {
		t.Fatalf("BuildRepoMap(root collision): %v", err)
	}
	if len(mRoot.RankedPaths) == 0 || mRoot.RankedPaths[0] != "cmd/worker/main.go" {
		t.Errorf("root collision rank #1 = %v, want cmd/worker/main.go", mRoot.RankedPaths)
	}
}

func TestQueryTextHardeningAndProseRejection(t *testing.T) {
	t.Parallel()

	pathTests := []struct {
		tok  string
		want bool
	}{
		{tok: "client/server", want: false},
		{tok: "and/or", want: false},
		{tok: "read/write", want: false},
		{tok: "HTTP/1.1", want: false},
		{tok: "2026/12/14", want: false},
		{tok: "application/json", want: false},
		{tok: "https://github.com/org/repo/blob/main/foo.go", want: false},
		{tok: "invoice.go", want: true},
		{tok: "internal/billing/invoice.go:24", want: true},
		{tok: "/workspace/internal/billing/invoice.go:24", want: true},
		{tok: `C:\dev\Graft\internal\billing\invoice.go:24`, want: true},
		{tok: "a/internal/billing/invoice.go", want: true},
		{tok: "./internal/billing", want: true},
		{tok: "internal/billing/tax", want: true},
	}

	for _, tc := range pathTests {
		if got := looksLikeSourcePath(tc.tok); got != tc.want {
			t.Errorf("looksLikeSourcePath(%q) = %v, want %v", tc.tok, got, tc.want)
		}
	}

	// Verify HintSymbols filters short (< 3 chars) and stopword fragments while
	// preserving full qualified symbol and valid fragments.
	h := extractHints(RepoMapRequest{
		HintSymbols: []string{"User.ID", "Service.Error", "Invoice.CalculateProration"},
	})
	if _, ok := h.explicitID["user.id"]; !ok {
		t.Errorf("expected full qualified hint 'user.id' in explicitID")
	}
	if _, ok := h.explicitID["id"]; ok {
		t.Errorf("short fragment 'id' (< 3 chars) must not pollute explicitID")
	}
	if _, ok := h.explicitID["error"]; ok {
		t.Errorf("stopword fragment 'error' must not pollute explicitID")
	}
	if _, ok := h.explicitID["calculateproration"]; !ok {
		t.Errorf("expected valid fragment 'calculateproration' in explicitID")
	}

	// Verify oversized QueryText with > 32 KiB and > 1024 tokens is capped.
	var giant strings.Builder
	for i := 0; i < 4000; i++ {
		fmt.Fprintf(&giant, "pkg%04d/file%04d.go token_%04d ", i, i, i)
	}
	hGiant := extractHints(RepoMapRequest{QueryText: giant.String()})
	if len(hGiant.exactPaths) > maxHintPaths {
		t.Errorf("exactPaths = %d, exceeds cap %d", len(hGiant.exactPaths), maxHintPaths)
	}
	if len(hGiant.queryID) > maxQueryIdentifiers {
		t.Errorf("queryID = %d, exceeds cap %d", len(hGiant.queryID), maxQueryIdentifiers)
	}
}

func TestFormatSymbolLineParentPreservation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		sym        Symbol
		wantParent bool
	}{
		{
			name: "Go receiver method suppresses redundant [Parent]",
			sym: Symbol{
				Kind:      KindMethod,
				Name:      "Cancel",
				Parent:    "Order",
				Signature: "func (o *Order) Cancel() error",
				StartLine: 10,
				EndLine:   20,
			},
			wantParent: false,
		},
		{
			name: "Python method referencing parent class name in type annotation keeps [Parent]",
			sym: Symbol{
				Kind:      KindMethod,
				Name:      "cancel",
				Parent:    "Order",
				Signature: "def cancel(self, order: Order) -> None:",
				StartLine: 10,
				EndLine:   15,
			},
			wantParent: true,
		},
		{
			name: "Python method whose name contains parent substring keeps [Parent]",
			sym: Symbol{
				Kind:      KindMethod,
				Name:      "getItems",
				Parent:    "Item",
				Signature: "def getItems(self):",
				StartLine: 5,
				EndLine:   8,
			},
			wantParent: true,
		},
		{
			name: "Go interface method mentioning interface name in param keeps [Parent]",
			sym: Symbol{
				Kind:      KindMethod,
				Name:      "Merge",
				Parent:    "Order",
				Signature: "Merge(other Order) error",
				StartLine: 3,
				EndLine:   3,
			},
			wantParent: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			line := formatSymbolLine(tc.sym)
			hasBracket := strings.Contains(line, "["+tc.sym.Parent+"]")
			if hasBracket != tc.wantParent {
				t.Errorf("formatSymbolLine = %q, has [%s]=%v, want %v", line, tc.sym.Parent, hasBracket, tc.wantParent)
			}
		})
	}
}

func TestBuildRepoMapFooterOnlyNoLeadingNewline(t *testing.T) {
	t.Parallel()

	idx := buildLargeSyntheticIndex(10, 5)
	m, err := BuildRepoMap(idx, RepoMapRequest{TokenBudget: 16})
	if err != nil {
		t.Fatalf("BuildRepoMap: %v", err)
	}
	if m.IncludedFiles != 0 || m.OmittedFiles != 10 {
		t.Fatalf("got IncludedFiles=%d OmittedFiles=%d, want 0/10", m.IncludedFiles, m.OmittedFiles)
	}
	if strings.HasPrefix(m.Content, "\n") {
		t.Errorf("footer-only Content must not start with newline: %q", m.Content)
	}
	if !strings.HasPrefix(m.Content, "# ... (10 more files omitted") {
		t.Errorf("unexpected footer-only Content: %q", m.Content)
	}
}
