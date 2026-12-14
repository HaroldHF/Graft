package ast

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func indexSingleFixture(t *testing.T, relPath, content string) FileSymbols {
	t.Helper()

	root := t.TempDir()
	full := filepath.Join(root, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}

	idx, err := NewIndexer(DefaultConfig())
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}
	fsym, err := idx.IndexFile(context.Background(), root, relPath)
	if err != nil {
		t.Fatalf("IndexFile(%s): %v", relPath, err)
	}
	return fsym
}

func TestExtractGoSignaturesASTDriven(t *testing.T) {
	t.Parallel()

	src := `package demo

func Handle(v interface{}) error {
	return nil
}

func Generic[T interface{ ~int | ~string }](x T) T {
	return x
}

type Box[T interface{ ~int | ~string }] struct {
	Value T
}

type Alias = map[string]interface{}

type RateCard interface {
	Quote(
		units int,
		currency string,
	) (int, error)
}

type Svc struct{}

func (s *Svc) Do(x interface{}) struct{} {
	return struct{}{}
}
`
	fsym := indexSingleFixture(t, "pkg/demo/demo.go", src)
	if fsym.HasParseError {
		t.Fatalf("unexpected parse error: %s", fsym.ParseNote)
	}

	tests := []struct {
		name    string
		kind    SymbolKind
		symName string
		parent  string
		wantSig string
	}{
		{
			name:    "func with interface{} param",
			kind:    KindFunction,
			symName: "Handle",
			wantSig: "func Handle(v interface{}) error",
		},
		{
			name:    "generic func with interface constraint",
			kind:    KindFunction,
			symName: "Generic",
			wantSig: "func Generic[T interface{ ~int | ~string }](x T) T",
		},
		{
			name:    "generic struct with interface constraint",
			kind:    KindStruct,
			symName: "Box",
			wantSig: "type Box[T interface{ ~int | ~string }] struct",
		},
		{
			name:    "type alias with map interface{}",
			kind:    KindType,
			symName: "Alias",
			wantSig: "type Alias = map[string]interface{}",
		},
		{
			name:    "interface declaration header",
			kind:    KindInterface,
			symName: "RateCard",
			wantSig: "type RateCard interface",
		},
		{
			name:    "multi-line interface method collapses full span",
			kind:    KindMethod,
			symName: "Quote",
			parent:  "RateCard",
			wantSig: "Quote( units int, currency string, ) (int, error)",
		},
		{
			name:    "receiver method with interface{} and struct{}",
			kind:    KindMethod,
			symName: "Do",
			parent:  "Svc",
			wantSig: "func (s *Svc) Do(x interface{}) struct{}",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sym := findSymbol(t, fsym.Symbols, tc.kind, tc.symName, tc.parent)
			if sym.Signature != tc.wantSig {
				t.Errorf("Signature = %q, want %q", sym.Signature, tc.wantSig)
			}
		})
	}
}

func TestExtractGoDeepPointerReceiverBounded(t *testing.T) {
	t.Parallel()

	// Deeply nested pointer chain well above maxASTWalkDepth (256) must not
	// overflow stack or panic when unwrapping receiver types.
	src := "package deep\n\ntype T struct{}\n\nfunc (x " + strings.Repeat("*", 2000) + "T) Foo() {}\n"
	fsym := indexSingleFixture(t, "pkg/deep/deep.go", src)
	sym := findSymbol(t, fsym.Symbols, KindMethod, "Foo", "")
	if sym.Name != "Foo" {
		t.Fatalf("expected Foo method, got %+v", sym)
	}
	if !utf8.ValidString(sym.Signature) {
		t.Errorf("Signature is not valid UTF-8: %q", sym.Signature)
	}
}

func TestExtractTSAndTSXSignaturesASTDriven(t *testing.T) {
	t.Parallel()

	tsSrc := `@Component({ selector: 'app-local' })
class LocalCard {
  abstract run(opts: { a: number }): void;
  render(cfg: { title: string }): string {
    return cfg.title;
  }
}

declare function ext(opts: { a: number }): void;

export type MultiLine =
  | "one"
  | "two";

export interface Client {
  fetch(
    url: string,
    opts: { timeout: number },
  ): Promise<void>;
}

export const foo = (a: number) => {
  return a;
},
  bar = (b: string) => {
    return b;
  };
`
	tsFile := indexSingleFixture(t, "web/demo.ts", tsSrc)

	tsTests := []struct {
		name      string
		kind      SymbolKind
		symName   string
		parent    string
		wantSig   string
		wantStart int
		wantEnd   int
	}{
		{
			name:    "decorated class preserves decorator and class header",
			kind:    KindClass,
			symName: "LocalCard",
			wantSig: "@Component({ selector: 'app-local' }) class LocalCard",
		},
		{
			name:    "abstract method preserves object type parameter",
			kind:    KindMethod,
			symName: "run",
			parent:  "LocalCard",
			wantSig: "abstract run(opts: { a: number }): void",
		},
		{
			name:    "class method preserves inline object param",
			kind:    KindMethod,
			symName: "render",
			parent:  "LocalCard",
			wantSig: "render(cfg: { title: string }): string",
		},
		{
			name:    "declare function preserves object param",
			kind:    KindFunction,
			symName: "ext",
			wantSig: "function ext(opts: { a: number }): void;",
		},
		{
			name:    "multi-line union type alias collapses full span",
			kind:    KindType,
			symName: "MultiLine",
			wantSig: `type MultiLine = | "one" | "two";`,
		},
		{
			name:    "multi-line interface method collapses full span",
			kind:    KindMethod,
			symName: "fetch",
			parent:  "Client",
			wantSig: "fetch( url: string, opts: { timeout: number }, ): Promise<void>",
		},
		{
			name:      "multi-declarator first arrow function uses declarator span",
			kind:      KindFunction,
			symName:   "foo",
			wantSig:   "foo = (a: number) =>",
			wantStart: 22,
			wantEnd:   24,
		},
		{
			name:      "multi-declarator second arrow function uses own signature and lines",
			kind:      KindFunction,
			symName:   "bar",
			wantSig:   "bar = (b: string) =>",
			wantStart: 25,
			wantEnd:   27,
		},
	}

	for _, tc := range tsTests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sym := findSymbol(t, tsFile.Symbols, tc.kind, tc.symName, tc.parent)
			if sym.Signature != tc.wantSig {
				t.Errorf("Signature = %q, want %q", sym.Signature, tc.wantSig)
			}
			if tc.wantStart > 0 && (sym.StartLine != tc.wantStart || sym.EndLine != tc.wantEnd) {
				t.Errorf("lines = L%d-L%d, want L%d-L%d", sym.StartLine, sym.EndLine, tc.wantStart, tc.wantEnd)
			}
		})
	}

	tsxSrc := `export const Badge = ({ label }: { label: string }) => {
  return <span>{label}</span>;
};

export const Chip = (p: Props) => (<div>{p.text}</div>);
`
	tsxFile := indexSingleFixture(t, "web/Badge.tsx", tsxSrc)

	badge := findSymbol(t, tsxFile.Symbols, KindFunction, "Badge", "")
	wantBadgeSig := "Badge = ({ label }: { label: string }) =>"
	if badge.Signature != wantBadgeSig {
		t.Errorf("Badge.Signature = %q, want %q", badge.Signature, wantBadgeSig)
	}
	if badge.StartLine != 1 || badge.EndLine != 3 {
		t.Errorf("Badge lines = L%d-L%d, want L1-L3", badge.StartLine, badge.EndLine)
	}

	chip := findSymbol(t, tsxFile.Symbols, KindFunction, "Chip", "")
	wantChipSig := "Chip = (p: Props) => (<div>{p.text}</div>)"
	if chip.Signature != wantChipSig {
		t.Errorf("Chip.Signature = %q, want %q", chip.Signature, wantChipSig)
	}
}

func TestExtractPythonSignaturesASTDriven(t *testing.T) {
	t.Parallel()

	src := `def check_positive(
    x: int,  # don't pass negative
    y: int,  # option 1)
) -> bool:  # note: trailing comment
    # body leading comment
    return x > 0 and y > 0

def greet(s: str = """say "hi" """) -> str:
    return s

class Order(Base):  # class comment: ignored
    def cancel(self, reason: str) -> None:
        pass
`
	fsym := indexSingleFixture(t, "services/orders/CHECK.PY", src)
	if fsym.HasParseError {
		t.Fatalf("unexpected parse error: %s", fsym.ParseNote)
	}
	if fsym.Package != "services.orders.CHECK" {
		t.Errorf("Package = %q, want services.orders.CHECK (case-insensitive .PY strip)", fsym.Package)
	}

	checkFn := findSymbol(t, fsym.Symbols, KindFunction, "check_positive", "")
	if !strings.HasSuffix(checkFn.Signature, ") -> bool:") {
		t.Errorf("check_positive Signature = %q, want suffix ') -> bool:'", checkFn.Signature)
	}
	if strings.Contains(checkFn.Signature, "trailing comment") || strings.Contains(checkFn.Signature, "return x") {
		t.Errorf("check_positive Signature leaked trailing comment or body: %q", checkFn.Signature)
	}

	greetFn := findSymbol(t, fsym.Symbols, KindFunction, "greet", "")
	wantGreet := `def greet(s: str = """say "hi" """) -> str:`
	if greetFn.Signature != wantGreet {
		t.Errorf("greet Signature = %q, want %q", greetFn.Signature, wantGreet)
	}

	cls := findSymbol(t, fsym.Symbols, KindClass, "Order", "")
	wantCls := "class Order(Base):"
	if cls.Signature != wantCls {
		t.Errorf("Order Signature = %q, want %q", cls.Signature, wantCls)
	}

	// Malformed Python def without body falls back cleanly to first line.
	malformed := indexSingleFixture(t, "services/orders/broken.py", "def incomplete(x: int\n    return x\n")
	if !malformed.HasParseError {
		t.Errorf("expected HasParseError=true on malformed Python")
	}
	for _, s := range malformed.Symbols {
		if strings.Contains(s.Signature, "return x") {
			t.Errorf("malformed Python signature leaked body line: %q", s.Signature)
		}
	}
}

func TestPythonModuleFromPathCaseInsensitive(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   string
		want string
	}{
		{in: "pkg/mod.py", want: "pkg.mod"},
		{in: "pkg/Mod.PY", want: "pkg.Mod"},
		{in: "pkg/sub/__init__.Py", want: "pkg.sub"},
		{in: "__init__.PY", want: ""},
		{in: `pkg\sub\worker.PY`, want: "pkg.sub.worker"},
	}

	for _, tc := range tests {
		if got := pythonModuleFromPath(tc.in); got != tc.want {
			t.Errorf("pythonModuleFromPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSliceBoundedUTF8AndTruncateSignatureValidUTF8(t *testing.T) {
	t.Parallel()

	// Test 3-byte (€) and 4-byte (🚀) UTF-8 runes straddling the 1024-byte
	// scan cap boundary so invalid trailing UTF-8 bytes are never emitted.
	for _, runeStr := range []string{"€", "🚀"} {
		for offset := 1020; offset <= 1025; offset++ {
			buf := []byte(strings.Repeat("a", offset) + runeStr + strings.Repeat("b", 32))
			got := sliceBoundedUTF8(buf, 0, uint32(len(buf)))
			if !utf8.ValidString(got) {
				t.Errorf("sliceBoundedUTF8(rune=%q, offset=%d) produced invalid UTF-8", runeStr, offset)
			}
			if len(got) > 1024 {
				t.Errorf("sliceBoundedUTF8(rune=%q, offset=%d) len=%d > 1024", runeStr, offset, len(got))
			}
		}
	}

	// Test end-to-end extraction when multi-byte UTF-8 straddles byte 1024
	// inside a Go declaration header padded with whitespace.
	paddedGo := "package u\nfunc F(\n" + strings.Repeat(" ", 1010) + "/* €€€🚀 */ x int) {}\n"
	fsym := indexSingleFixture(t, "pkg/u/utf8.go", paddedGo)
	fn := findSymbol(t, fsym.Symbols, KindFunction, "F", "")
	if !utf8.ValidString(fn.Signature) {
		t.Errorf("extracted Signature invalid UTF-8: %q", fn.Signature)
	}

	// Test truncateSignature when a multi-byte rune straddles maxSignatureLength - 3.
	for _, runeStr := range []string{"€", "🚀"} {
		for pad := maxSignatureLength - 6; pad <= maxSignatureLength; pad++ {
			in := strings.Repeat("x", pad) + runeStr + "tail"
			got := truncateSignature(in)
			if !utf8.ValidString(got) {
				t.Errorf("truncateSignature(rune=%q, pad=%d) invalid UTF-8: %q", runeStr, pad, got)
			}
			if len(got) > maxSignatureLength {
				t.Errorf("truncateSignature(rune=%q, pad=%d) len=%d > %d", runeStr, pad, len(got), maxSignatureLength)
			}
		}
	}
}

func TestSymbolLessDeterministicTieBreakers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		a    Symbol
		b    Symbol
		want bool
	}{
		{
			name: "by StartLine",
			a:    Symbol{StartLine: 1, Name: "Z"},
			b:    Symbol{StartLine: 2, Name: "A"},
			want: true,
		},
		{
			name: "by EndLine",
			a:    Symbol{StartLine: 1, EndLine: 2},
			b:    Symbol{StartLine: 1, EndLine: 5},
			want: true,
		},
		{
			name: "by Parent",
			a:    Symbol{StartLine: 1, EndLine: 1, Parent: "A", Name: "run"},
			b:    Symbol{StartLine: 1, EndLine: 1, Parent: "B", Name: "run"},
			want: true,
		},
		{
			name: "by Kind",
			a:    Symbol{StartLine: 1, EndLine: 1, Parent: "A", Kind: KindClass, Name: "X"},
			b:    Symbol{StartLine: 1, EndLine: 1, Parent: "A", Kind: KindInterface, Name: "X"},
			want: true,
		},
		{
			name: "by Name",
			a:    Symbol{StartLine: 1, EndLine: 1, Kind: KindFunction, Name: "Alpha"},
			b:    Symbol{StartLine: 1, EndLine: 1, Kind: KindFunction, Name: "Beta"},
			want: true,
		},
		{
			name: "by Signature",
			a:    Symbol{StartLine: 1, EndLine: 1, Kind: KindMethod, Name: "title", Signature: "get title()"},
			b:    Symbol{StartLine: 1, EndLine: 1, Kind: KindMethod, Name: "title", Signature: "set title(v: string)"},
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := symbolLess(tc.a, tc.b); got != tc.want {
				t.Errorf("symbolLess = %v, want %v", got, tc.want)
			}
			if tc.want && symbolLess(tc.b, tc.a) {
				t.Errorf("symbolLess must be antisymmetric")
			}
		})
	}
}
