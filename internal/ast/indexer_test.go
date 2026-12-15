package ast

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testConfig returns DefaultConfig with a generous ParseTimeout (5s) so
// parallel unit tests running under -race on shared 2-vCPU CI runners do not
// hit spurious wall-clock timeouts during initial grammar decoding or CPU
// contention. Tests that explicitly exercise timeout behavior set ParseTimeout
// directly on DefaultConfig().
func testConfig() Config {
	cfg := DefaultConfig()
	cfg.ParseTimeout = 5 * time.Second
	return cfg
}

func writeFixture(t *testing.T, root, rel, content string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	return full
}

func findSymbol(t *testing.T, syms []Symbol, kind SymbolKind, name, parent string) Symbol {
	t.Helper()
	for _, s := range syms {
		if s.Kind == kind && s.Name == name && s.Parent == parent {
			return s
		}
	}
	t.Fatalf("symbol not found: kind=%q name=%q parent=%q in %+v", kind, name, parent, syms)
	return Symbol{}
}

func TestIndexRepoMultiLanguageAccuracy(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	writeFixture(t, root, "pkg/billing/calc.go", `package billing

type RateCard interface {
	Quote(units int) int
}

type Engine struct {
	Base int
}

type Currency = string

func (e *Engine) Compute(units int) int {
	return e.Base * units
}

type GenericBox[T any] struct {
	Value T
}

func (b *GenericBox[T]) Unwrap() T {
	return b.Value
}

func helperRound(v int) int {
	return v
}
`)

	writeFixture(t, root, "web/api/client.ts", `export interface Fetcher {
  get(url: string): Promise<string>;
}

export enum Status {
  Ready = "ready",
  Failed = "failed",
}

export type ClientID = string;

export class ApiClient {
  async fetchItem(id: string): Promise<string> {
    return id;
  }

  private normalize(raw: string): string {
    return raw.trim();
  }
}

export const buildEndpoint = (base: string, id: string): string => {
  return base + "/" + id;
};

function internalFormat(x: number): string {
  return String(x);
}

export namespace Helpers {
  export function ping(): boolean {
    return true;
  }
}
`)

	writeFixture(t, root, "web/ui/Card.tsx", `export interface CardProps {
  title: string;
}

export function Card(props: CardProps) {
  return <section><h1>{props.title}</h1></section>;
}

export const Badge = ({ label }: { label: string }) => {
  return <span>{label}</span>;
};

function formatTitle(s: string): string {
  return s;
}
`)

	writeFixture(t, root, "services/orders/processor.py", `from dataclasses import dataclass

@dataclass
class OrderProcessor:
    tax_rate: float

    def __init__(self, tax_rate: float) -> None:
        self.tax_rate = tax_rate

    def calculate_total(
        self,
        subtotal: float,
    ) -> float:
        return subtotal * (1 + self.tax_rate)

    def _audit(self, msg: str) -> None:
        pass

async def dispatch_order(order_id: str) -> bool:
    return bool(order_id)

def _internal_check() -> bool:
    return True
`)

	idx, err := NewIndexer(testConfig())
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}

	repoIdx, err := idx.IndexRepo(context.Background(), root)
	if err != nil {
		t.Fatalf("IndexRepo: %v", err)
	}

	if repoIdx.Stats.IndexedFiles != 4 {
		t.Fatalf("IndexedFiles = %d, want 4 (stats=%+v)", repoIdx.Stats.IndexedFiles, repoIdx.Stats)
	}
	if repoIdx.Stats.ParseErrors != 0 {
		for _, f := range repoIdx.Files {
			if f.HasParseError {
				t.Logf("parse error file=%s note=%q syms=%d", f.RelPath, f.ParseNote, len(f.Symbols))
			}
		}
		t.Errorf("ParseErrors = %d, want 0 (stats=%+v)", repoIdx.Stats.ParseErrors, repoIdx.Stats)
	}

	// Files must be deterministically sorted by RelPath.
	wantOrder := []string{
		"pkg/billing/calc.go",
		"services/orders/processor.py",
		"web/api/client.ts",
		"web/ui/Card.tsx",
	}
	if len(repoIdx.Files) != len(wantOrder) {
		t.Fatalf("len(Files) = %d, want %d", len(repoIdx.Files), len(wantOrder))
	}
	byPath := make(map[string]FileSymbols, len(repoIdx.Files))
	for i, f := range repoIdx.Files {
		if f.RelPath != wantOrder[i] {
			t.Errorf("Files[%d].RelPath = %q, want %q", i, f.RelPath, wantOrder[i])
		}
		byPath[f.RelPath] = f
	}

	// Verify Go symbols.
	goFile := byPath["pkg/billing/calc.go"]
	if goFile.Language != LangGo || goFile.Package != "billing" {
		t.Errorf("goFile lang/pkg = (%q, %q), want (go, billing)", goFile.Language, goFile.Package)
	}
	pkgSym := findSymbol(t, goFile.Symbols, KindPackage, "billing", "")
	if pkgSym.StartLine != 1 {
		t.Errorf("package StartLine = %d, want 1", pkgSym.StartLine)
	}
	ifaceSym := findSymbol(t, goFile.Symbols, KindInterface, "RateCard", "")
	if !ifaceSym.Exported || ifaceSym.StartLine != 3 || ifaceSym.EndLine != 5 {
		t.Errorf("RateCard = %+v", ifaceSym)
	}
	quoteSym := findSymbol(t, goFile.Symbols, KindMethod, "Quote", "RateCard")
	if !quoteSym.Exported || quoteSym.StartLine != 4 {
		t.Errorf("RateCard.Quote = %+v", quoteSym)
	}
	structSym := findSymbol(t, goFile.Symbols, KindStruct, "Engine", "")
	if !structSym.Exported || structSym.StartLine != 7 || structSym.EndLine != 9 {
		t.Errorf("Engine = %+v", structSym)
	}
	aliasSym := findSymbol(t, goFile.Symbols, KindType, "Currency", "")
	if !aliasSym.Exported || aliasSym.StartLine != 11 {
		t.Errorf("Currency = %+v", aliasSym)
	}
	methodSym := findSymbol(t, goFile.Symbols, KindMethod, "Compute", "Engine")
	if !methodSym.Exported || methodSym.StartLine != 13 || methodSym.EndLine != 15 || !strings.Contains(methodSym.Signature, "Compute(units int) int") {
		t.Errorf("Engine.Compute = %+v", methodSym)
	}
	localFn := findSymbol(t, goFile.Symbols, KindFunction, "helperRound", "")
	if localFn.Exported || localFn.StartLine != 25 || localFn.EndLine != 27 {
		t.Errorf("helperRound = %+v", localFn)
	}
	genMethod := findSymbol(t, goFile.Symbols, KindMethod, "Unwrap", "GenericBox")
	if !genMethod.Exported || genMethod.StartLine != 21 {
		t.Errorf("GenericBox.Unwrap = %+v", genMethod)
	}

	// Verify TypeScript symbols.
	tsFile := byPath["web/api/client.ts"]
	if tsFile.Language != LangTypeScript {
		t.Errorf("tsFile.Language = %q, want typescript", tsFile.Language)
	}
	findSymbol(t, tsFile.Symbols, KindInterface, "Fetcher", "")
	findSymbol(t, tsFile.Symbols, KindMethod, "get", "Fetcher")
	findSymbol(t, tsFile.Symbols, KindEnum, "Status", "")
	findSymbol(t, tsFile.Symbols, KindType, "ClientID", "")
	clsSym := findSymbol(t, tsFile.Symbols, KindClass, "ApiClient", "")
	if !clsSym.Exported {
		t.Errorf("ApiClient expected Exported=true")
	}
	pubMethod := findSymbol(t, tsFile.Symbols, KindMethod, "fetchItem", "ApiClient")
	if !pubMethod.Exported {
		t.Errorf("ApiClient.fetchItem expected Exported=true")
	}
	privMethod := findSymbol(t, tsFile.Symbols, KindMethod, "normalize", "ApiClient")
	if privMethod.Exported {
		t.Errorf("ApiClient.normalize expected Exported=false")
	}
	arrowFn := findSymbol(t, tsFile.Symbols, KindFunction, "buildEndpoint", "")
	if !arrowFn.Exported {
		t.Errorf("buildEndpoint expected Exported=true")
	}
	unexpTS := findSymbol(t, tsFile.Symbols, KindFunction, "internalFormat", "")
	if unexpTS.Exported {
		t.Errorf("internalFormat expected Exported=false")
	}
	findSymbol(t, tsFile.Symbols, KindModule, "Helpers", "")
	findSymbol(t, tsFile.Symbols, KindFunction, "ping", "Helpers")

	// Verify TSX symbols.
	tsxFile := byPath["web/ui/Card.tsx"]
	if tsxFile.Language != LangTSX {
		t.Errorf("tsxFile.Language = %q, want tsx", tsxFile.Language)
	}
	findSymbol(t, tsxFile.Symbols, KindInterface, "CardProps", "")
	findSymbol(t, tsxFile.Symbols, KindFunction, "Card", "")
	findSymbol(t, tsxFile.Symbols, KindFunction, "Badge", "")
	unexpTSX := findSymbol(t, tsxFile.Symbols, KindFunction, "formatTitle", "")
	if unexpTSX.Exported {
		t.Errorf("formatTitle expected Exported=false")
	}

	// Verify Python symbols.
	pyFile := byPath["services/orders/processor.py"]
	if pyFile.Language != LangPython || pyFile.Package != "services.orders.processor" {
		t.Errorf("pyFile lang/pkg = (%q, %q), want (python, services.orders.processor)", pyFile.Language, pyFile.Package)
	}
	pyCls := findSymbol(t, pyFile.Symbols, KindClass, "OrderProcessor", "")
	if !pyCls.Exported {
		t.Errorf("OrderProcessor expected Exported=true")
	}
	pyInit := findSymbol(t, pyFile.Symbols, KindMethod, "__init__", "OrderProcessor")
	if pyInit.Exported {
		t.Errorf("__init__ expected Exported=false")
	}
	pyCalc := findSymbol(t, pyFile.Symbols, KindMethod, "calculate_total", "OrderProcessor")
	if !pyCalc.Exported || !strings.Contains(pyCalc.Signature, "subtotal: float") || !strings.HasSuffix(pyCalc.Signature, ":") {
		t.Errorf("calculate_total = %+v", pyCalc)
	}
	pyPriv := findSymbol(t, pyFile.Symbols, KindMethod, "_audit", "OrderProcessor")
	if pyPriv.Exported {
		t.Errorf("_audit expected Exported=false")
	}
	pyAsync := findSymbol(t, pyFile.Symbols, KindFunction, "dispatch_order", "")
	if !pyAsync.Exported || !strings.HasPrefix(pyAsync.Signature, "async def dispatch_order") {
		t.Errorf("dispatch_order = %+v", pyAsync)
	}
	pyLocal := findSymbol(t, pyFile.Symbols, KindFunction, "_internal_check", "")
	if pyLocal.Exported {
		t.Errorf("_internal_check expected Exported=false")
	}

	// Ensure extracted symbol strings survive GC after tree.Release().
	runtime.GC()
	if goFile.Symbols[0].Name != "billing" || methodSym.Signature == "" {
		t.Fatalf("symbol strings corrupted after GC")
	}
}

func TestOversizedMinified2MiBSkippedPreParseZeroParserCalls(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFixture(t, root, "src/ok.ts", "export function smallOk(): number { return 1; }\n")

	// Synthetic 2 MiB minified single-line TypeScript bundle (> 512 KiB default cap).
	var sb strings.Builder
	sb.Grow((2 << 20) + 1024)
	for sb.Len() < (2<<20)+128 {
		sb.WriteString("export function f(){return 1;}")
	}
	writeFixture(t, root, "src/minified_2mb.ts", sb.String())

	idx, err := NewIndexer(testConfig())
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}

	var minifiedParses atomic.Int64
	var totalParses atomic.Int64
	idx.onBeforeParse = func(relPath string) {
		totalParses.Add(1)
		if relPath == "src/minified_2mb.ts" {
			minifiedParses.Add(1)
		}
	}

	repoIdx, err := idx.IndexRepo(context.Background(), root)
	if err != nil {
		t.Fatalf("IndexRepo: %v", err)
	}

	if minifiedParses.Load() != 0 {
		t.Fatalf("expected 0 parser invocations on 2 MiB bundle, got %d", minifiedParses.Load())
	}
	if totalParses.Load() != 1 {
		t.Errorf("expected exactly 1 parser invocation (src/ok.ts), got %d", totalParses.Load())
	}
	if repoIdx.Stats.SkippedOversized != 1 {
		t.Errorf("SkippedOversized = %d, want 1", repoIdx.Stats.SkippedOversized)
	}
	if len(repoIdx.Stats.OversizedPaths) != 1 || repoIdx.Stats.OversizedPaths[0] != "src/minified_2mb.ts" {
		t.Errorf("OversizedPaths = %v, want [src/minified_2mb.ts]", repoIdx.Stats.OversizedPaths)
	}
	if repoIdx.Stats.IndexedFiles != 1 {
		t.Errorf("IndexedFiles = %d, want 1", repoIdx.Stats.IndexedFiles)
	}

	// Single-file IndexFile must also reject pre-parse with ErrFileTooLarge and 0 parser invocations.
	_, err = idx.IndexFile(context.Background(), root, "src/minified_2mb.ts")
	if !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("IndexFile(2MiB) error = %v, want errors.Is(ErrFileTooLarge)", err)
	}
	if minifiedParses.Load() != 0 {
		t.Fatalf("IndexFile invoked parser on oversized file (%d times)", minifiedParses.Load())
	}
}

func TestBinaryAndIgnoredDirsSkippedPreParse(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFixture(t, root, "main.go", "package main\nfunc main() {}\n")
	writeFixture(t, root, "README.md", "# docs\n")
	writeFixture(t, root, "disguised.go", "package main\x00\xff\xfe binary payload")
	writeFixture(t, root, ".git/hooks/pre-commit.py", "def evil(): pass\n")
	writeFixture(t, root, "sub1/.GIT/config.go", "package evil\n")
	writeFixture(t, root, "sub2/GIT~1/short.go", "package short\n")
	writeFixture(t, root, "node_modules/pkg/index.ts", "export function dep() {}\n")
	writeFixture(t, root, "sub3/NODE_MODULES/pkg/upper.ts", "export function dep2() {}\n")
	writeFixture(t, root, "vendor/lib/lib.go", "package lib\nfunc V() {}\n")
	writeFixture(t, root, "dist/bundle.ts", "export function distFn() {}\n")
	writeFixture(t, root, "tmp/scratch.py", "def scratch(): pass\n")

	cfg := testConfig()
	cfg.MaxWorkers = 1
	idx, err := NewIndexer(cfg)
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}

	var parsedPaths []string
	var binaryParses atomic.Int64
	idx.onBeforeParse = func(relPath string) {
		if relPath == "disguised.go" {
			binaryParses.Add(1)
		}
		parsedPaths = append(parsedPaths, relPath)
	}

	repoIdx, err := idx.IndexRepo(context.Background(), root)
	if err != nil {
		t.Fatalf("IndexRepo: %v", err)
	}

	if binaryParses.Load() != 0 {
		t.Fatalf("expected 0 parser calls on binary file, got %d", binaryParses.Load())
	}
	if repoIdx.Stats.IndexedFiles != 1 {
		t.Errorf("IndexedFiles = %d, want 1 (files=%+v)", repoIdx.Stats.IndexedFiles, repoIdx.Files)
	}
	if repoIdx.Stats.SkippedBinary != 1 {
		t.Errorf("SkippedBinary = %d, want 1", repoIdx.Stats.SkippedBinary)
	}
	if repoIdx.Stats.SkippedUnsupported != 1 {
		t.Errorf("SkippedUnsupported = %d, want 1", repoIdx.Stats.SkippedUnsupported)
	}
	if repoIdx.Stats.SkippedIgnored != 8 {
		t.Errorf("SkippedIgnored = %d, want 8", repoIdx.Stats.SkippedIgnored)
	}
	if len(parsedPaths) != 1 || parsedPaths[0] != "main.go" {
		t.Errorf("parsedPaths = %v, want [main.go]", parsedPaths)
	}

	// IndexFile rejects disguised binary file pre-parse.
	_, err = idx.IndexFile(context.Background(), root, "disguised.go")
	if !errors.Is(err, ErrBinaryFile) {
		t.Errorf("IndexFile(disguised.go) error = %v, want errors.Is(ErrBinaryFile)", err)
	}
}

func TestIndexFileContainmentAndValidation(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFixture(t, root, "internal/app/service.go", "package app\nfunc Run() {}\n")
	writeFixture(t, root, "README.md", "# readme\n")
	writeFixture(t, root, ".git/config.go", "package git\n")
	writeFixture(t, root, "node_modules/a/index.ts", "export function x() {}\n")

	idx, err := NewIndexer(testConfig())
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}

	tests := []struct {
		name          string
		relPath       string
		wantErrTarget error
		wantErrSubstr string
	}{
		{
			name:          "empty path rejected",
			relPath:       "",
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "non-empty",
		},
		{
			name:          "nul byte rejected",
			relPath:       "internal/app/service.go\x00.txt",
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "NUL",
		},
		{
			name:          "dot dot traversal rejected",
			relPath:       "../outside.go",
			wantErrTarget: ErrPathOutsideRoot,
			wantErrSubstr: "traversal",
		},
		{
			name:          "nested traversal rejected",
			relPath:       "internal/../../outside.go",
			wantErrTarget: ErrPathOutsideRoot,
			wantErrSubstr: "traversal",
		},
		{
			name:          "unix absolute path rejected",
			relPath:       "/etc/passwd",
			wantErrTarget: ErrPathOutsideRoot,
			wantErrSubstr: "absolute",
		},
		{
			name:          "windows drive path rejected",
			relPath:       `C:\Windows\System32\drivers\etc\hosts`,
			wantErrTarget: ErrPathOutsideRoot,
			wantErrSubstr: "absolute",
		},
		{
			name:          "windows UNC path rejected",
			relPath:       `\\server\share\file.go`,
			wantErrTarget: ErrPathOutsideRoot,
			wantErrSubstr: "absolute",
		},
		{
			name:          "dot git path rejected",
			relPath:       ".git/config.go",
			wantErrTarget: ErrIgnoredPath,
			wantErrSubstr: ".git",
		},
		{
			name:          "windows 8.3 git alias rejected",
			relPath:       "GIT~1/config.go",
			wantErrTarget: ErrIgnoredPath,
			wantErrSubstr: "GIT~1",
		},
		{
			name:          "ignored directory rejected",
			relPath:       "node_modules/a/index.ts",
			wantErrTarget: ErrIgnoredPath,
			wantErrSubstr: "node_modules",
		},
		{
			name:          "directory target rejected",
			relPath:       "internal/app",
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "directory",
		},
		{
			name:          "unsupported extension rejected",
			relPath:       "README.md",
			wantErrTarget: ErrUnsupportedLanguage,
			wantErrSubstr: "README.md",
		},
		{
			name:          "missing file returns not exist",
			relPath:       "internal/app/does_not_exist.go",
			wantErrTarget: os.ErrNotExist,
			wantErrSubstr: "does_not_exist.go",
		},
		{
			name:          "windows ADS colon on git dir rejected pre-Lstat",
			relPath:       ".git::$INDEX_ALLOCATION/config.go",
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "colon",
		},
		{
			name:          "windows ADS colon on file rejected pre-Lstat",
			relPath:       "internal/app/service.go:hidden",
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "colon",
		},
		{
			name:          "trailing space on dot-dot segment rejected pre-Lstat",
			relPath:       ".. /outside.go",
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "trailing dot or space",
		},
		{
			name:          "trailing dot on intermediate dir rejected pre-Lstat",
			relPath:       "internal/app./service.go",
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "trailing dot or space",
		},
		{
			name:          "triple dot segment rejected pre-Lstat",
			relPath:       ".../service.go",
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "trailing dot or space",
		},
		{
			name:          "windows reserved NUL device rejected pre-Lstat",
			relPath:       "NUL",
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "reserved Windows device name",
		},
		{
			name:          "windows reserved NUL with extension rejected pre-Lstat",
			relPath:       "nul.go",
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "reserved Windows device name",
		},
		{
			name:          "windows reserved CON in subdir rejected pre-Lstat",
			relPath:       "internal/con.ts",
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "reserved Windows device name",
		},
		{
			name:          "windows reserved COM1 rejected pre-Lstat",
			relPath:       "COM1.py",
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "reserved Windows device name",
		},
		{
			name:          "windows reserved LPT9 rejected pre-Lstat",
			relPath:       "lpt9.tsx",
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "reserved Windows device name",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := idx.IndexFile(context.Background(), root, tc.relPath)
			if err == nil {
				t.Fatalf("IndexFile(%q) expected error, got nil", tc.relPath)
			}
			if !errors.Is(err, tc.wantErrTarget) {
				t.Errorf("IndexFile(%q) error = %v, want errors.Is(%v)", tc.relPath, err, tc.wantErrTarget)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Errorf("IndexFile(%q) error = %q, want substring %q", tc.relPath, err.Error(), tc.wantErrSubstr)
			}
		})
	}

	// Happy path with Windows-style backslashes normalized to slash RelPath.
	fsym, err := idx.IndexFile(context.Background(), root, `internal\app\service.go`)
	if err != nil {
		t.Fatalf("IndexFile valid path failed: %v", err)
	}
	if fsym.RelPath != "internal/app/service.go" {
		t.Errorf("RelPath = %q, want internal/app/service.go", fsym.RelPath)
	}
	findSymbol(t, fsym.Symbols, KindFunction, "Run", "")
}

func TestSymlinkAndWindowsJunctionBlocked(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	outside := t.TempDir()
	writeFixture(t, root, "safe.go", "package safe\nfunc OK() {}\n")
	outsideFile := writeFixture(t, outside, "secret.go", "package secret\nfunc Leak() {}\n")

	linkCreated := false
	linkRel := ""

	if runtime.GOOS == "windows" {
		// Create an NTFS directory junction (requires no elevated privileges on Windows).
		junctionPath := filepath.Join(root, "escape_junction")
		cmd := exec.CommandContext(context.Background(), "cmd", "/c", "mklink", "/J", junctionPath, outside)
		if out, err := cmd.CombinedOutput(); err == nil {
			linkCreated = true
			linkRel = "escape_junction/secret.go"
		} else {
			t.Logf("mklink /J unavailable: %v (%s)", err, string(out))
		}
	} else {
		symlinkPath := filepath.Join(root, "escape_link.go")
		if err := os.Symlink(outsideFile, symlinkPath); err == nil {
			linkCreated = true
			linkRel = "escape_link.go"
		} else {
			t.Logf("os.Symlink unavailable: %v", err)
		}
	}

	if !linkCreated {
		t.Skip("neither symlink nor NTFS junction creation available in this environment")
	}

	idx, err := NewIndexer(testConfig())
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}

	repoIdx, err := idx.IndexRepo(context.Background(), root)
	if err != nil {
		t.Fatalf("IndexRepo: %v", err)
	}
	if repoIdx.Stats.SkippedSymlink < 1 {
		t.Errorf("SkippedSymlink = %d, want >= 1", repoIdx.Stats.SkippedSymlink)
	}
	for _, f := range repoIdx.Files {
		if strings.Contains(f.RelPath, "secret.go") || strings.Contains(f.RelPath, "escape") {
			t.Fatalf("symlink/junction target escaped into RepoIndex: %s", f.RelPath)
		}
	}

	_, err = idx.IndexFile(context.Background(), root, linkRel)
	if !errors.Is(err, ErrSymlinkForbidden) {
		t.Fatalf("IndexFile(%q) error = %v, want errors.Is(ErrSymlinkForbidden)", linkRel, err)
	}
}

func TestMalformedEmptyAndDeeplyNestedDegradeGracefully(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFixture(t, root, "empty.go", "")
	writeFixture(t, root, "broken.go", "package broken\nfunc Good() {}\nfunc Bad( { { {\n")
	writeFixture(t, root, "broken.ts", "export function ok(): number { return 1; }\nexport function nope( { [\n")
	writeFixture(t, root, "broken.py", "def valid_fn(x):\n    return x\n\ndef broken_fn(:\n    pass\n")

	// Deeply nested expressions should never panic or overflow the walker stack.
	deepParens := "export const x = " + strings.Repeat("(", 600) + "1" + strings.Repeat(")", 600) + ";\n"
	writeFixture(t, root, "deep_parens.ts", deepParens)

	deepJSX := "export function Deep() { return " + strings.Repeat("<div>", 300) + "ok" + strings.Repeat("</div>", 300) + "; }\n"
	writeFixture(t, root, "deep_jsx.tsx", deepJSX)

	idx, err := NewIndexer(testConfig())
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}

	repoIdx, err := idx.IndexRepo(context.Background(), root)
	if err != nil {
		t.Fatalf("IndexRepo: %v", err)
	}
	if repoIdx.Stats.IndexedFiles != 6 {
		t.Fatalf("IndexedFiles = %d, want 6", repoIdx.Stats.IndexedFiles)
	}

	byPath := make(map[string]FileSymbols, len(repoIdx.Files))
	for _, f := range repoIdx.Files {
		byPath[f.RelPath] = f
	}

	emptyFile := byPath["empty.go"]
	if emptyFile.HasParseError || len(emptyFile.Symbols) != 0 || emptyFile.ParseNote != "empty file" {
		t.Errorf("empty.go unexpected result: %+v", emptyFile)
	}

	brokenGo := byPath["broken.go"]
	if !brokenGo.HasParseError {
		t.Errorf("broken.go expected HasParseError=true")
	}
	findSymbol(t, brokenGo.Symbols, KindFunction, "Good", "")

	brokenTS := byPath["broken.ts"]
	if !brokenTS.HasParseError {
		t.Errorf("broken.ts expected HasParseError=true")
	}

	brokenPy := byPath["broken.py"]
	if !brokenPy.HasParseError {
		t.Errorf("broken.py expected HasParseError=true")
	}
	findSymbol(t, brokenPy.Symbols, KindFunction, "valid_fn", "")

	deepFile := byPath["deep_jsx.tsx"]
	findSymbol(t, deepFile.Symbols, KindFunction, "Deep", "")
}

func TestParseTimeoutGuardrail(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	// Build a ~400 KiB valid TypeScript file (below 512 KiB pre-parse cap) and
	// parse it with a 1-microsecond timeout to trigger gotreesitter's secondary
	// timeout defense without panicking or leaking trees.
	var sb strings.Builder
	sb.Grow(400 << 10)
	for i := 0; sb.Len() < 380<<10; i++ {
		fmt.Fprintf(&sb, "export function fn_%d(a: number, b: number): number { return a + b + %d; }\n", i, i)
	}
	writeFixture(t, root, "large_valid.ts", sb.String())

	cfg := DefaultConfig()
	cfg.ParseTimeout = MinParseTimeout // 1µs
	idx, err := NewIndexer(cfg)
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}

	repoIdx, err := idx.IndexRepo(context.Background(), root)
	if err != nil {
		t.Fatalf("IndexRepo must degrade gracefully on timeout, got error: %v", err)
	}
	if repoIdx.Stats.ParseTimeouts != 1 {
		t.Errorf("ParseTimeouts = %d, want 1 (stats=%+v)", repoIdx.Stats.ParseTimeouts, repoIdx.Stats)
	}
	if len(repoIdx.Files) != 1 || !repoIdx.Files[0].HasParseError || repoIdx.Files[0].ParseNote != "timeout" {
		t.Errorf("unexpected file record on timeout: %+v", repoIdx.Files)
	}

	fsym, err := idx.IndexFile(context.Background(), root, "large_valid.ts")
	if !errors.Is(err, ErrParseTimeout) {
		t.Fatalf("IndexFile timeout error = %v, want errors.Is(ErrParseTimeout)", err)
	}
	if !fsym.HasParseError || fsym.ParseNote != "timeout" {
		t.Errorf("IndexFile timeout metadata = %+v", fsym)
	}
}

func TestIndexRepoConcurrencyDeterminismAndContext(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	for i := 0; i < 24; i++ {
		writeFixture(t, root, fmt.Sprintf("pkg/mod_%02d/file_%02d.go", i%4, i),
			fmt.Sprintf("package mod_%02d\n\ntype Item%02d struct{}\n\nfunc Handle%02d() {}\n", i%4, i, i))
	}

	cfg := testConfig()
	cfg.MaxWorkers = 4
	idx, err := NewIndexer(cfg)
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}

	first, err := idx.IndexRepo(context.Background(), root)
	if err != nil {
		t.Fatalf("first IndexRepo: %v", err)
	}
	if first.Stats.IndexedFiles != 24 {
		t.Fatalf("IndexedFiles = %d, want 24", first.Stats.IndexedFiles)
	}

	// Re-run multiple times and confirm deep identical deterministic output (Files, Symbols, Stats).
	for run := 0; run < 3; run++ {
		next, err := idx.IndexRepo(context.Background(), root)
		if err != nil {
			t.Fatalf("run %d IndexRepo: %v", run, err)
		}
		if !reflect.DeepEqual(next, first) {
			t.Fatalf("run %d non-deterministic RepoIndex:\ngot  %+v\nwant %+v", run, next, first)
		}
	}

	// Canceled context must fail cleanly.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := idx.IndexRepo(canceledCtx, root); !errors.Is(err, context.Canceled) {
		t.Errorf("IndexRepo(canceled) = %v, want context.Canceled", err)
	}
	if _, err := idx.IndexFile(canceledCtx, root, "pkg/mod_00/file_00.go"); !errors.Is(err, context.Canceled) {
		t.Errorf("IndexFile(canceled) = %v, want context.Canceled", err)
	}

	// Nil context and invalid rootDir must fail cleanly.
	var nilCtx context.Context
	if _, err := idx.IndexRepo(nilCtx, root); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("IndexRepo(nilCtx) = %v, want ErrInvalidInput", err)
	}
	if _, err := idx.IndexFile(nilCtx, root, "pkg/mod_00/file_00.go"); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("IndexFile(nilCtx) = %v, want ErrInvalidInput", err)
	}
	if _, err := idx.IndexRepo(context.Background(), ""); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("IndexRepo(empty root) = %v, want ErrInvalidInput", err)
	}
}

func TestIsSymlinkOrReparseDetection(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	regFile := writeFixture(t, root, "plain.go", "package plain\n")

	if !isSymlinkOrReparse(os.ModeSymlink, "") {
		t.Error("expected os.ModeSymlink to be flagged")
	}
	if !isSymlinkOrReparse(os.ModeIrregular, "") {
		t.Error("expected os.ModeIrregular (Windows NTFS junction) to be flagged")
	}
	if isSymlinkOrReparse(0o644, "") {
		t.Error("expected regular file mode not to be flagged")
	}
	if isSymlinkOrReparse(os.ModeDir|0o755, "") {
		t.Error("expected plain directory mode not to be flagged")
	}
	if isSymlinkOrReparse(0o644, regFile) {
		t.Error("expected real regular file path not to be flagged")
	}
	if isSymlinkOrReparse(os.ModeDir|0o755, root) {
		t.Error("expected real directory path not to be flagged")
	}
}

func TestBinaryNULSmugglingPast8KiB(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFixture(t, root, "clean.go", "package clean\nfunc Clean() {}\n")
	// 12 KiB of valid Go comment padding before a NUL byte (past the old 8 KiB sniff window).
	smuggled := "package evil\n// " + strings.Repeat("a", 12*1024) + "\n\x00func Hidden() {}\n"
	writeFixture(t, root, "smuggled.go", smuggled)

	idx, err := NewIndexer(testConfig())
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}

	var smuggledParses atomic.Int64
	idx.onBeforeParse = func(relPath string) {
		if relPath == "smuggled.go" {
			smuggledParses.Add(1)
		}
	}

	repoIdx, err := idx.IndexRepo(context.Background(), root)
	if err != nil {
		t.Fatalf("IndexRepo: %v", err)
	}
	if smuggledParses.Load() != 0 {
		t.Fatalf("expected 0 parser calls on smuggled binary file, got %d", smuggledParses.Load())
	}
	if repoIdx.Stats.SkippedBinary != 1 || repoIdx.Stats.IndexedFiles != 1 {
		t.Errorf("unexpected stats: %+v", repoIdx.Stats)
	}

	_, err = idx.IndexFile(context.Background(), root, "smuggled.go")
	if !errors.Is(err, ErrBinaryFile) {
		t.Errorf("IndexFile(smuggled.go) error = %v, want errors.Is(ErrBinaryFile)", err)
	}
	if smuggledParses.Load() != 0 {
		t.Fatalf("IndexFile invoked parser on smuggled binary file (%d times)", smuggledParses.Load())
	}
}

func TestCanonicalPostEvalSymlinksAndShortNames(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFixture(t, root, "pkg/Service.go", "package pkg\nfunc Serve() {}\n")
	writeFixture(t, root, "node_modules/pkg/index.ts", "export function dep() {}\n")

	idx, err := NewIndexer(testConfig())
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}

	// Verify checkIgnoredSegments catches canonical segments directly on all OSes.
	if err := checkIgnoredSegments([]string{"node_modules", "pkg", "index.ts"}, idx.ignored); !errors.Is(err, ErrIgnoredPath) {
		t.Errorf("checkIgnoredSegments(node_modules) = %v, want ErrIgnoredPath", err)
	}
	if err := checkIgnoredSegments([]string{".git", "hook.py"}, idx.ignored); !errors.Is(err, ErrIgnoredPath) {
		t.Errorf("checkIgnoredSegments(.git) = %v, want ErrIgnoredPath", err)
	}

	if runtime.GOOS == "windows" {
		// On Windows NTFS, verify canonical casing is returned rather than raw caller casing.
		fsym, err := idx.IndexFile(context.Background(), root, "PKG/service.go")
		if err != nil {
			t.Fatalf("IndexFile(PKG/service.go): %v", err)
		}
		if fsym.RelPath != "pkg/Service.go" {
			t.Errorf("RelPath = %q, want canonical %q", fsym.RelPath, "pkg/Service.go")
		}

		// If 8.3 short-name generation is enabled on this NTFS volume, verify
		// NODE_M~1/pkg/index.ts is blocked via post-EvalSymlinks canonicalization.
		if _, statErr := os.Lstat(filepath.Join(root, "NODE_M~1")); statErr == nil {
			_, err := idx.IndexFile(context.Background(), root, "NODE_M~1/pkg/index.ts")
			if !errors.Is(err, ErrIgnoredPath) {
				t.Errorf("IndexFile(NODE_M~1/pkg/index.ts) = %v, want errors.Is(ErrIgnoredPath)", err)
			}
		}

		// Create 4 entries colliding on GIT~1..GIT~4 plus .git to trigger NTFS hash short name.
		gitRoot := t.TempDir()
		for _, name := range []string{"g i t", "g  i t", "g   i t", "g    i t"} {
			writeFixture(t, gitRoot, name, "collision\n")
		}
		writeFixture(t, gitRoot, ".git/hook.py", "def evil(): pass\n")
		out, cmdErr := exec.CommandContext(context.Background(), "cmd", "/c", "dir", "/x", "/a", gitRoot).Output()
		if cmdErr == nil {
			for _, line := range strings.Split(string(out), "\n") {
				fields := strings.Fields(line)
				if len(fields) >= 5 && fields[len(fields)-1] == ".git" {
					shortAlias := fields[len(fields)-2]
					if strings.Contains(shortAlias, "~") {
						_, err := idx.IndexFile(context.Background(), gitRoot, shortAlias+"/hook.py")
						if !errors.Is(err, ErrIgnoredPath) {
							t.Errorf("IndexFile(%s/hook.py) = %v, want errors.Is(ErrIgnoredPath)", shortAlias, err)
						}
					}
				}
			}
		}
	}
}

func TestCollectCandidatesContextAndResourceCaps(t *testing.T) {
	t.Parallel()

	t.Run("collectCandidates honors canceled context", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		writeFixture(t, root, "a.go", "package a\nfunc A() {}\n")

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		realRoot, err := resolveRealRoot(root)
		if err != nil {
			t.Fatalf("resolveRealRoot: %v", err)
		}
		_, _, err = collectCandidates(canceledCtx, realRoot, DefaultConfig(), newIgnoredDirMatcher(DefaultIgnoredDirs()))
		if !errors.Is(err, context.Canceled) {
			t.Errorf("collectCandidates(canceled) = %v, want context.Canceled", err)
		}
	})

	t.Run("MaxFiles cap stops cleanly and deterministically", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		for i := 0; i < 10; i++ {
			writeFixture(t, root, fmt.Sprintf("f_%02d.go", i), fmt.Sprintf("package p\nfunc F%02d() {}\n", i))
		}

		cfg := testConfig()
		cfg.MaxFiles = 4
		cfg.MaxWorkers = 2
		idx, err := NewIndexer(cfg)
		if err != nil {
			t.Fatalf("NewIndexer: %v", err)
		}

		repoIdx, err := idx.IndexRepo(context.Background(), root)
		if err != nil {
			t.Fatalf("IndexRepo: %v", err)
		}
		if !repoIdx.Stats.FileCapReached {
			t.Errorf("expected FileCapReached=true, stats=%+v", repoIdx.Stats)
		}
		if repoIdx.Stats.IndexedFiles != 4 || len(repoIdx.Files) != 4 {
			t.Errorf("IndexedFiles=%d len(Files)=%d, want 4", repoIdx.Stats.IndexedFiles, len(repoIdx.Files))
		}
		if repoIdx.Stats.SkippedMaxFiles < 1 {
			t.Errorf("SkippedMaxFiles=%d, want >= 1", repoIdx.Stats.SkippedMaxFiles)
		}
	})

	t.Run("MaxTotalSymbols cap is deterministic across worker counts", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		// 8 files * 4 symbols each (package + 3 funcs) = 32 total symbols.
		for i := 0; i < 8; i++ {
			writeFixture(t, root, fmt.Sprintf("m_%02d.go", i),
				fmt.Sprintf("package m\nfunc A%02d() {}\nfunc B%02d() {}\nfunc C%02d() {}\n", i, i, i))
		}

		cfg1 := testConfig()
		cfg1.MaxTotalSymbols = 10
		cfg1.MaxWorkers = 1
		idx1, err := NewIndexer(cfg1)
		if err != nil {
			t.Fatalf("NewIndexer(1): %v", err)
		}

		cfg4 := testConfig()
		cfg4.MaxTotalSymbols = 10
		cfg4.MaxWorkers = 4
		idx4, err := NewIndexer(cfg4)
		if err != nil {
			t.Fatalf("NewIndexer(4): %v", err)
		}

		res1, err := idx1.IndexRepo(context.Background(), root)
		if err != nil {
			t.Fatalf("IndexRepo(1): %v", err)
		}
		res4, err := idx4.IndexRepo(context.Background(), root)
		if err != nil {
			t.Fatalf("IndexRepo(4): %v", err)
		}

		if !res1.Stats.SymbolCapReached {
			t.Errorf("expected SymbolCapReached=true, stats=%+v", res1.Stats)
		}
		if res1.Stats.TotalSymbols != 10 {
			t.Errorf("TotalSymbols = %d, want 10", res1.Stats.TotalSymbols)
		}
		if res1.Stats.TruncatedSymbols <= 0 {
			t.Errorf("TruncatedSymbols = %d, want > 0", res1.Stats.TruncatedSymbols)
		}
		sumSyms := 0
		for _, f := range res1.Files {
			sumSyms += len(f.Symbols)
		}
		if sumSyms != 10 {
			t.Errorf("sum of len(Symbols) = %d, want 10", sumSyms)
		}
		if !reflect.DeepEqual(res1, res4) {
			t.Errorf("MaxTotalSymbols output differed between MaxWorkers=1 and MaxWorkers=4:\n1w=%+v\n4w=%+v", res1, res4)
		}
	})

	t.Run("OversizedPaths capped at MaxOversizedPathsRecorded while count stays exact", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		const totalOversized = MaxOversizedPathsRecorded + 14
		payload := "package big\n// " + strings.Repeat("x", 64) + "\n"
		for i := 0; i < totalOversized; i++ {
			writeFixture(t, root, fmt.Sprintf("big_%03d.go", i), payload)
		}
		writeFixture(t, root, "tiny.go", "package t\n")

		cfg := testConfig()
		cfg.MaxFileBytes = 32
		idx, err := NewIndexer(cfg)
		if err != nil {
			t.Fatalf("NewIndexer: %v", err)
		}

		repoIdx, err := idx.IndexRepo(context.Background(), root)
		if err != nil {
			t.Fatalf("IndexRepo: %v", err)
		}
		if repoIdx.Stats.SkippedOversized != totalOversized {
			t.Errorf("SkippedOversized = %d, want %d", repoIdx.Stats.SkippedOversized, totalOversized)
		}
		if len(repoIdx.Stats.OversizedPaths) != MaxOversizedPathsRecorded {
			t.Errorf("len(OversizedPaths) = %d, want %d", len(repoIdx.Stats.OversizedPaths), MaxOversizedPathsRecorded)
		}
		if !sort.StringsAreSorted(repoIdx.Stats.OversizedPaths) {
			t.Errorf("OversizedPaths is not sorted")
		}
		if repoIdx.Stats.IndexedFiles != 1 {
			t.Errorf("IndexedFiles = %d, want 1", repoIdx.Stats.IndexedFiles)
		}
	})
}

func TestParserPanicRecovery(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFixture(t, root, "a_ok.go", "package a\nfunc Alpha() {}\n")
	writeFixture(t, root, "b_panic.go", "package b\nfunc Boom() {}\n")
	writeFixture(t, root, "c_ok.go", "package c\nfunc Charlie() {}\n")
	writeFixture(t, root, "d_ok.go", "package d\nfunc Delta() {}\n")

	cfg := testConfig()
	cfg.MaxWorkers = 2
	idx, err := NewIndexer(cfg)
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}
	idx.onBeforeParse = func(relPath string) {
		if relPath == "b_panic.go" {
			panic("simulated pre-1.0 gotreesitter panic")
		}
	}

	repoIdx, err := idx.IndexRepo(context.Background(), root)
	if err != nil {
		t.Fatalf("IndexRepo must recover panics without failing: %v", err)
	}
	if repoIdx.Stats.IndexedFiles != 4 || repoIdx.Stats.ParseErrors != 1 {
		t.Fatalf("unexpected stats after panic recovery: %+v", repoIdx.Stats)
	}

	byPath := make(map[string]FileSymbols, len(repoIdx.Files))
	for _, f := range repoIdx.Files {
		byPath[f.RelPath] = f
	}
	panicked := byPath["b_panic.go"]
	if !panicked.HasParseError || panicked.ParseNote != "parser panic" || len(panicked.Symbols) != 0 {
		t.Errorf("unexpected panicked file metadata: %+v", panicked)
	}
	findSymbol(t, byPath["a_ok.go"].Symbols, KindFunction, "Alpha", "")
	findSymbol(t, byPath["c_ok.go"].Symbols, KindFunction, "Charlie", "")
	findSymbol(t, byPath["d_ok.go"].Symbols, KindFunction, "Delta", "")

	// IndexFile must also recover panics cleanly.
	fsym, err := idx.IndexFile(context.Background(), root, "b_panic.go")
	if err != nil {
		t.Fatalf("IndexFile must recover panic cleanly, got err: %v", err)
	}
	if !fsym.HasParseError || fsym.ParseNote != "parser panic" {
		t.Errorf("IndexFile panic metadata = %+v", fsym)
	}
}

func TestIndexFileStopKindsAndMidParseCancellation(t *testing.T) {
	t.Parallel()

	t.Run("parseBytes checks ctx.Err before onBeforeParse", func(t *testing.T) {
		t.Parallel()

		idx, err := NewIndexer(DefaultConfig())
		if err != nil {
			t.Fatalf("NewIndexer: %v", err)
		}
		var called atomic.Int64
		idx.onBeforeParse = func(_ string) {
			called.Add(1)
		}

		lang := loadGrammar(LangGo)
		p := idx.newParser(lang)

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		fsym, stopKind, parseErr := idx.parseBytes(canceledCtx, p, lang, LangGo, "early.go", []byte("package early\nfunc F() {}\n"))
		if called.Load() != 0 {
			t.Errorf("expected 0 onBeforeParse calls on canceled ctx, got %d", called.Load())
		}
		if stopKind != stopCanceled || !errors.Is(parseErr, context.Canceled) {
			t.Errorf("got (stopKind=%v, err=%v), want (stopCanceled, context.Canceled)", stopKind, parseErr)
		}
		if !fsym.HasParseError || fsym.ParseNote != "canceled" {
			t.Errorf("unexpected fsym on pre-canceled parseBytes: %+v", fsym)
		}
	})

	t.Run("finalizeIndexFileResult handles retry-pass stops unconditionally", func(t *testing.T) {
		t.Parallel()

		bg := context.Background()
		canceledCtx, cancel := context.WithCancel(bg)
		cancel()

		base := FileSymbols{RelPath: "a.ts", HasParseError: true}

		tests := []struct {
			name          string
			ctx           context.Context
			stopKind      parseStopKind
			wantErrTarget error
		}{
			{
				name:          "retry-pass timeout returns ErrParseTimeout",
				ctx:           bg,
				stopKind:      stopTimeout,
				wantErrTarget: ErrParseTimeout,
			},
			{
				name:          "memory budget returns ErrParseMemoryBudget",
				ctx:           bg,
				stopKind:      stopMemoryBudget,
				wantErrTarget: ErrParseMemoryBudget,
			},
			{
				name:          "retry-pass cancel returns context.Canceled",
				ctx:           bg,
				stopKind:      stopCanceled,
				wantErrTarget: context.Canceled,
			},
			{
				name:          "late ctx cancel returns ctx.Err even on stopNone",
				ctx:           canceledCtx,
				stopKind:      stopNone,
				wantErrTarget: context.Canceled,
			},
			{
				name:          "normal stopNone succeeds",
				ctx:           bg,
				stopKind:      stopNone,
				wantErrTarget: nil,
			},
			{
				name:          "partial syntax stopOther degrades gracefully",
				ctx:           bg,
				stopKind:      stopOther,
				wantErrTarget: nil,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				_, err := finalizeIndexFileResult(tc.ctx, "a.ts", base, tc.stopKind)
				if tc.wantErrTarget == nil {
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					return
				}
				if !errors.Is(err, tc.wantErrTarget) {
					t.Errorf("error = %v, want errors.Is(%v)", err, tc.wantErrTarget)
				}
			})
		}
	})

	t.Run("late ctx cancel during IndexFile returns context.Canceled", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		writeFixture(t, root, "tiny.go", "package tiny\nfunc T() {}\n")

		idx, err := NewIndexer(DefaultConfig())
		if err != nil {
			t.Fatalf("NewIndexer: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		idx.onBeforeParse = func(_ string) {
			cancel()
		}

		_, err = idx.IndexFile(ctx, root, "tiny.go")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("IndexFile(late cancel) = %v, want context.Canceled", err)
		}
	})

	t.Run("mid-parse SetCancellationFlag cancellation in IndexFile and IndexRepo", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		var sb strings.Builder
		sb.Grow(460 << 10)
		for i := 0; sb.Len() < 440<<10; i++ {
			fmt.Fprintf(&sb, "export function fn_%d(a: number, b: number): number { return a + b + %d; }\n", i, i)
		}
		writeFixture(t, root, "mid_cancel.ts", sb.String())

		cfg := DefaultConfig()
		cfg.ParseTimeout = MaxParseTimeout
		cfg.MaxWorkers = 2
		idx, err := NewIndexer(cfg)
		if err != nil {
			t.Fatalf("NewIndexer: %v", err)
		}

		// Exercise concurrent context.AfterFunc -> atomic.StoreUint32(&cancelFlag, 1) during IndexFile.
		ctxFile, cancelFile := context.WithCancel(context.Background())
		var wgFile sync.WaitGroup
		idx.onBeforeParse = func(_ string) {
			wgFile.Add(1)
			go func() {
				defer wgFile.Done()
				time.Sleep(50 * time.Microsecond)
				cancelFile()
			}()
		}
		_, err = idx.IndexFile(ctxFile, root, "mid_cancel.ts")
		wgFile.Wait()
		if !errors.Is(err, context.Canceled) {
			t.Errorf("IndexFile(mid-parse cancel) = %v, want context.Canceled", err)
		}

		// Exercise concurrent cancellation during IndexRepo worker execution.
		ctxRepo, cancelRepo := context.WithCancel(context.Background())
		var wgRepo sync.WaitGroup
		var once sync.Once
		idx.onBeforeParse = func(_ string) {
			once.Do(func() {
				wgRepo.Add(1)
				go func() {
					defer wgRepo.Done()
					time.Sleep(50 * time.Microsecond)
					cancelRepo()
				}()
			})
		}
		_, err = idx.IndexRepo(ctxRepo, root)
		wgRepo.Wait()
		if !errors.Is(err, context.Canceled) {
			t.Errorf("IndexRepo(mid-parse cancel) = %v, want context.Canceled", err)
		}
	})
}

func TestParseNoteForStop(t *testing.T) {
	t.Parallel()

	tests := []struct {
		kind parseStopKind
		want string
	}{
		{kind: stopNone, want: ""},
		{kind: stopTimeout, want: "timeout"},
		{kind: stopMemoryBudget, want: "memory_budget"},
		{kind: stopCanceled, want: "canceled"},
		{kind: stopOther, want: ""},
	}
	for _, tc := range tests {
		if got := parseNoteForStop(tc.kind); got != tc.want {
			t.Errorf("parseNoteForStop(%v) = %q, want %q", tc.kind, got, tc.want)
		}
	}
}
