package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/HaroldHF/Graft/internal/ast"
)

const fuzzCanary = "canary_aaaa_bbbb"

// fuzzNoExecBackend implements PatchBackend without spawning external git
// subprocesses or retaining cross-iteration state, keeping FuzzHandleJSONRPC
// deterministic and fast while exercising real os.OpenRoot path/read guards.
type fuzzNoExecBackend struct {
	realRoot string
}

func (b *fuzzNoExecBackend) ReadFile(ctx context.Context, rawPath string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	relPath, err := validateToolPathWithRoot(b.realRoot, rawPath, false)
	if err != nil {
		return nil, err
	}
	return readFileBounded(b.realRoot, relPath, MaxFileBytes)
}

func (b *fuzzNoExecBackend) FileExists(ctx context.Context, rawPath string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	relPath, err := validateToolPathWithRoot(b.realRoot, rawPath, false)
	if err != nil {
		return false, err
	}
	return checkPathExistsInRoot(b.realRoot, relPath)
}

func (b *fuzzNoExecBackend) HasOverlay(string) bool {
	return false
}

func (b *fuzzNoExecBackend) ApplyFile(ctx context.Context, edit FileEdit) (PatchResult, error) {
	if err := ctx.Err(); err != nil {
		return PatchResult{}, err
	}
	if _, err := validateToolPathWithRoot(b.realRoot, edit.RelPath, true); err != nil {
		return PatchResult{}, err
	}
	return PatchResult{
		Diff:         "",
		BytesWritten: len(edit.NewContent),
	}, nil
}

func (b *fuzzNoExecBackend) SessionDiff(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return "", nil
}

func writeFuzzFile(tb testing.TB, root, rel, content string) {
	tb.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		tb.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		tb.Fatalf("write %s: %v", full, err)
	}
}

func setupFuzzWorkspace(tb testing.TB) string {
	tb.Helper()
	root := tb.TempDir()
	writeFuzzFile(tb, root, "pkg/math/add.go", "package math\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n")
	writeFuzzFile(tb, root, ".github/workflows/ci.yml", "name: CI\non: [push]\n")
	writeFuzzFile(tb, root, ".env.example", "PORT=8080\n")
	writeFuzzFile(tb, root, ".env", "API_KEY="+fuzzCanary+"\n")
	writeFuzzFile(tb, root, ".env.production", "API_KEY="+fuzzCanary+"\n")
	writeFuzzFile(tb, root, ".git/config", "[core]\n\tvalue = "+fuzzCanary+"\n")
	writeFuzzFile(tb, root, "certs/server.key", fuzzCanary+"\n")
	writeFuzzFile(tb, root, "certs/ca.pem", fuzzCanary+"\n")
	writeFuzzFile(tb, root, "certs/ca.crt", fuzzCanary+"\n")
	return root
}

func FuzzValidateMCPToolCall(f *testing.F) {
	seeds := [][]byte{
		[]byte(`{"name":"read_file","arguments":{"path":"pkg/math/add.go"}}`),
		[]byte(`{"name":"read_file","arguments":{"path":"pkg/math/add.go","start_line":1,"end_line":5}}`),
		[]byte(`{"name":"read_file","arguments":{"path":"pkg/math/add.go","start_line":null}}`),
		[]byte(`{"name":"read_file","arguments":{"path":"pkg/math/add.go","start_line":5,"end_line":1}}`),
		[]byte(`{"name":"list_symbols","arguments":{"path":"pkg/math/add.go"}}`),
		[]byte(`{"name":"search_replace","arguments":{"path":"pkg/math/add.go","search":"a","replace":"b"}}`),
		[]byte(`{"name":"create_file","arguments":{"path":"pkg/math/new.go","content":"package math\n"}}`),
		[]byte(`{"name":"apply_patch","arguments":{"diff":"--- a/x\n+++ b/x\n"}}`),
		[]byte(`{"name":"read_file","Name":"create_file","arguments":{"path":"a.go"}}`),
		[]byte("{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\",\"\u017ftart_line\":1}}"),
		[]byte(`{"name":"read_file","arguments":{"path":"a\u0000b.go"}}`),
		[]byte(`{"name":"read_file","arguments":{"path":"a.go"}} {"extra":1}`),
		[]byte(strings.Repeat(`{"a":`, 40) + `1` + strings.Repeat(`}`, 40)),
		[]byte(`[]`),
		[]byte(``),
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		call, err := ValidateMCPToolCall(raw)
		if err != nil {
			code := CodeOf(err)
			if code == "" || code == CodeInternal {
				t.Fatalf("unexpected error code %q for err=%v", code, err)
			}
			return
		}

		if len(raw) > MaxPayloadBytes {
			t.Fatalf("accepted oversized envelope: %d > %d", len(raw), MaxPayloadBytes)
		}
		if bytes.IndexByte(raw, 0x00) >= 0 {
			t.Fatalf("accepted envelope containing raw NUL byte")
		}
		if !isKnownTool(call.Name) {
			t.Fatalf("accepted unknown tool %q", call.Name)
		}
		if strings.TrimSpace(call.Path) == "" || strings.ContainsRune(call.Path, '\x00') {
			t.Fatalf("accepted invalid path %q", call.Path)
		}

		switch call.Name {
		case ToolReadFile:
			if call.StartLine < 0 || call.EndLine < 0 {
				t.Fatalf("accepted negative line range: %d..%d", call.StartLine, call.EndLine)
			}
			if call.StartLine > 0 && call.EndLine > 0 && call.EndLine < call.StartLine {
				t.Fatalf("accepted inverted line range: %d..%d", call.StartLine, call.EndLine)
			}
		case ToolSearchReplace:
			if call.Search == "" {
				t.Fatalf("accepted empty search string")
			}
			if strings.ContainsRune(call.Search, '\x00') || strings.ContainsRune(call.Replace, '\x00') {
				t.Fatalf("accepted NUL in search/replace")
			}
		case ToolCreateFile:
			if strings.ContainsRune(call.Content, '\x00') {
				t.Fatalf("accepted NUL in create_file content")
			}
		}
	})
}

func FuzzValidateToolPath(f *testing.F) {
	root := setupFuzzWorkspace(f)
	realRoot, err := resolveRealRoot(root)
	if err != nil {
		f.Fatalf("resolveRealRoot: %v", err)
	}

	seeds := []struct {
		p       string
		isWrite bool
	}{
		{"pkg/math/add.go", false},
		{"pkg/math/add.go", true},
		{".github/workflows/ci.yml", false},
		{".github/workflows/ci.yml", true},
		{".env.example", false},
		{".env", false},
		{".env.production", true},
		{".git/config", false},
		{"GIT~1/config", false},
		{"../etc/passwd", false},
		{`pkg\..\..\secret`, true},
		{"/etc/passwd", false},
		{`C:\Windows\System32\cmd.exe`, false},
		{`\\server\share\file.go`, false},
		{"certs/server.key", false},
		{"certs/ca.pem", true},
		{"certs/ca.crt", false},
		{"CON", true},
		{"pkg/NUL.txt", false},
		{"pkg/file.go.", true},
		{"pkg/file.go ", false},
		{"pkg/file:stream", false},
		{"pkg/\x00/a.go", false},
		{"pkg/\n/a.go", false},
		{".", false},
		{"", false},
	}
	for _, s := range seeds {
		f.Add(s.p, s.isWrite)
	}

	f.Fuzz(func(t *testing.T, rawPath string, isWrite bool) {
		rel, err := validateToolPathWithRoot(realRoot, rawPath, isWrite)
		if err != nil {
			code := CodeOf(err)
			if code == "" || code == CodeInternal {
				t.Fatalf("unexpected error code %q for path=%q isWrite=%v err=%v", code, rawPath, isWrite, err)
			}
			return
		}

		if rel == "" {
			t.Fatalf("accepted empty canonical path for rawPath=%q", rawPath)
		}
		if strings.ContainsRune(rel, '\\') || strings.ContainsRune(rel, '\x00') || hasControlChars(rel) {
			t.Fatalf("canonical path %q contains backslash/NUL/control chars", rel)
		}
		if isAbsoluteAnyOS(rel) {
			t.Fatalf("canonical path %q is absolute", rel)
		}

		segs := strings.Split(rel, "/")
		for i, seg := range segs {
			if seg == "" || seg == "." || seg == ".." {
				t.Fatalf("canonical path %q contains invalid segment %q", rel, seg)
			}
			trimmed := strings.TrimRight(seg, ". ")
			lower := strings.ToLower(trimmed)
			if lower == ".git" || gitShortAliasRe.MatchString(trimmed) {
				t.Fatalf("restricted .git segment allowed in %q", rel)
			}
			if lower == ".github" && isWrite {
				t.Fatalf("restricted .github write allowed in %q", rel)
			}
			if isRestrictedEnvSegment(lower) {
				t.Fatalf("restricted .env segment allowed in %q", rel)
			}
			if i == len(segs)-1 && (strings.HasSuffix(lower, ".pem") || strings.HasSuffix(lower, ".key") || strings.HasSuffix(lower, ".crt")) {
				t.Fatalf("restricted key/cert path allowed in %q", rel)
			}
			if isWindowsReservedDeviceName(seg) {
				t.Fatalf("reserved Windows device name allowed in %q", rel)
			}
		}

		joined := filepath.Clean(filepath.Join(realRoot, filepath.FromSlash(rel)))
		if !isWithinRoot(realRoot, joined) {
			t.Fatalf("canonical path %q joined=%q escapes root=%q", rel, joined, realRoot)
		}

		// Canonical paths must be idempotent under re-validation.
		rel2, err := validateToolPathWithRoot(realRoot, rel, isWrite)
		if err != nil {
			t.Fatalf("canonical path %q failed re-validation: %v", rel, err)
		}
		if rel2 != rel {
			t.Fatalf("canonical path not idempotent: %q != %q", rel2, rel)
		}
	})
}

func FuzzValidateUnifiedDiff(f *testing.F) {
	root := setupFuzzWorkspace(f)

	seeds := []string{
		"diff --git a/pkg/math/add.go b/pkg/math/add.go\nindex 1111111..2222222 100644\n--- a/pkg/math/add.go\n+++ b/pkg/math/add.go\n@@ -1,3 +1,3 @@\n package math\n-func Add(a, b int) int { return a - b }\n+func Add(a, b int) int { return a + b }\n",
		"diff --git a/pkg/new.go b/pkg/new.go\nnew file mode 100644\n--- /dev/null\n+++ b/pkg/new.go\n@@ -0,0 +1,2 @@\n+package pkg\n+// hi\n",
		"diff --git a/pkg/link b/pkg/link\nnew file mode 120000\n--- /dev/null\n+++ b/pkg/link\n@@ -0,0 +1 @@\n+/etc/passwd\n",
		"diff --git a/sub b/sub\nnew file mode 160000\n--- /dev/null\n+++ b/sub\n@@ -0,0 +1 @@\n+Subproject commit 1234\n",
		"diff --git a/.github/workflows/ci.yml b/.github/workflows/ci.yml\n--- a/.github/workflows/ci.yml\n+++ b/.github/workflows/ci.yml\n@@ -1 +1 @@\n-name: CI\n+name: PWN\n",
		"diff --git \"a/\\056git/config\" \"b/\\056git/config\"\n--- \"a/\\056git/config\"\n+++ \"b/\\056git/config\"\n@@ -1 +1 @@\n-a\n+b\n",
		"diff --git a/a b/b b/c b/d b/e b/f b/g b/h b/i b/j\n--- a/a\n+++ b/j\n@@ -1 +1 @@\n-a\n+b\n",
		"diff --git a/pkg/math/add.go b/pkg/math/add.go\nGIT binary patch\nliteral 1\n",
		"diff --git a/pkg/math/add.go b/pkg/math/add.go\n--- a/pkg/math/add.go\n+++ b/.env.production\n@@ -1 +1 @@\n-a\n+b\n",
		"--- a/pkg/math/add.go\n+++ b/pkg/math/add.go\n@@ -1,2 +1,2 @@\n-a\n+b\n",
		"diff --git a/old.go b/new.go\nsimilarity index 100%\nrename from old.go\nrename to new.go\n",
		"",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, diffText string) {
		err := ValidateUnifiedDiff(root, diffText)
		if err != nil {
			code := CodeOf(err)
			if code == "" || code == CodeInternal {
				t.Fatalf("unexpected error code %q for diff err=%v", code, err)
			}
			return
		}

		if strings.TrimSpace(diffText) == "" {
			t.Fatalf("accepted blank diff")
		}
		if len(diffText) > MaxDiffBytes {
			t.Fatalf("accepted oversized diff: %d > %d", len(diffText), MaxDiffBytes)
		}
		if strings.ContainsRune(diffText, '\x00') {
			t.Fatalf("accepted diff containing NUL byte")
		}
	})
}

func FuzzHandleJSONRPC(f *testing.F) {
	root := setupFuzzWorkspace(f)
	realRoot, err := resolveRealRoot(root)
	if err != nil {
		f.Fatalf("resolveRealRoot: %v", err)
	}

	seeds := [][]byte{
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`),
		[]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`),
		[]byte(`{"jsonrpc":"2.0","id":"req-2","method":"tools/list"}`),
		[]byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read_file","arguments":{"path":"pkg/math/add.go"}}}`),
		[]byte(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"read_file","arguments":{"path":".env.production"}}}`),
		[]byte(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"read_file","arguments":{"path":".git/config"}}}`),
		[]byte(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"read_file","arguments":{"path":"certs/server.key"}}}`),
		[]byte(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"list_symbols","arguments":{"path":"pkg/math/add.go"}}}`),
		[]byte(`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"search_replace","arguments":{"path":".github/workflows/ci.yml","search":"CI","replace":"PWN"}}}`),
		[]byte(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"create_file","arguments":{"path":"pkg/new.go","content":"package pkg\n"}}}`),
		[]byte(`[{"jsonrpc":"2.0","id":1,"method":"tools/list"}]`),
		[]byte(`{"jsonrpc":"2.0","id":null,"method":"tools/list"}`),
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"unknown/method"}`),
		[]byte(`{invalid`),
		[]byte(``),
	}
	for _, s := range seeds {
		f.Add(s)
	}

	ctx := context.Background()
	stubIdx := &stubASTIndexer{
		result: ast.FileSymbols{
			RelPath:  "pkg/math/add.go",
			Language: ast.LangGo,
			Symbols: []ast.Symbol{
				{Kind: ast.KindFunction, Name: "Add", Exported: true, StartLine: 3, EndLine: 5},
			},
		},
	}

	backend := &fuzzNoExecBackend{realRoot: realRoot}
	f.Fuzz(func(t *testing.T, raw []byte) {
		srv := &Server{
			realRoot: realRoot,
			indexer:  stubIdx,
			backend:  backend,
			session: &EditSession{
				realRoot:  realRoot,
				backend:   backend,
				readFiles: make(map[string]bool),
			},
		}

		resp, err := srv.HandleJSONRPC(ctx, raw)
		if err != nil {
			t.Fatalf("HandleJSONRPC returned unexpected Go error: %v", err)
		}
		if resp == nil {
			return
		}

		if bytes.Contains(resp, []byte(fuzzCanary)) {
			t.Fatalf("SECRET LEAKED in JSON-RPC response for input %q: %s", string(raw), string(resp))
		}
		if !json.Valid(resp) {
			t.Fatalf("HandleJSONRPC returned invalid JSON: %s", string(resp))
		}

		var envelope struct {
			JSONRPC string          `json:"jsonrpc"`
			Result  json.RawMessage `json:"result"`
			Error   json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(resp, &envelope); err != nil {
			t.Fatalf("unmarshal JSON-RPC response failed: %v (resp=%s)", err, string(resp))
		}
		if envelope.JSONRPC != "2.0" {
			t.Fatalf("expected jsonrpc 2.0, got %q", envelope.JSONRPC)
		}
		hasResult := len(envelope.Result) > 0 && string(envelope.Result) != "null"
		hasError := len(envelope.Error) > 0 && string(envelope.Error) != "null"
		if hasResult == hasError {
			t.Fatalf("response must contain exclusively result or error, got: %s", string(resp))
		}
	})
}
