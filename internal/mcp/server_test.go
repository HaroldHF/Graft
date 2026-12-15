package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/HaroldHF/Graft/internal/ast"
)

type stubASTIndexer struct {
	calledRoot string
	calledRel  string
	result     ast.FileSymbols
	err        error
}

func (s *stubASTIndexer) IndexRepo(_ context.Context, _ string) (*ast.RepoIndex, error) {
	return &ast.RepoIndex{}, nil
}

func (s *stubASTIndexer) IndexFile(_ context.Context, rootDir, relPath string) (ast.FileSymbols, error) {
	s.calledRoot = rootDir
	s.calledRel = relPath
	if s.err != nil {
		return ast.FileSymbols{}, s.err
	}
	return s.result, nil
}

func newRealASTIndexer(t *testing.T) ast.ASTIndexer {
	t.Helper()
	cfg := ast.DefaultConfig()
	cfg.ParseTimeout = 5 * time.Second
	idx, err := ast.NewIndexer(cfg)
	if err != nil {
		t.Fatalf("ast.NewIndexer: %v", err)
	}
	return idx
}

func TestServerJSONRPCLifecycleAndRealAST(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTestFile(t, root, "pkg/math/add.go", "package math\n\n// Add adds two integers.\nfunc Add(a, b int) int {\n\treturn a - b\n}\n")
	writeTestFile(t, root, ".github/workflows/ci.yml", "name: CI\non: [push]\n")
	writeTestFile(t, root, ".env.production", "API_KEY=supersecret\n")
	writeTestFile(t, root, ".git/hooks/pre-commit", "#!/bin/sh\nexit 0\n")

	srv, err := NewServer(root, newRealASTIndexer(t))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ctx := context.Background()

	// 1. initialize
	initRespBytes, err := srv.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`))
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	var initResp struct {
		JSONRPC string         `json:"jsonrpc"`
		ID      int            `json:"id"`
		Result  map[string]any `json:"result"`
		Error   *jsonRPCError  `json:"error"`
	}
	if err := json.Unmarshal(initRespBytes, &initResp); err != nil {
		t.Fatalf("unmarshal initialize: %v", err)
	}
	if initResp.Error != nil || initResp.Result["protocolVersion"] != mcpProtocolVersion {
		t.Fatalf("unexpected initialize response: %s", string(initRespBytes))
	}

	// 2. notifications/initialized -> nil response
	notifResp, err := srv.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if err != nil || notifResp != nil {
		t.Fatalf("notifications/initialized = (%v, %v), want (nil, nil)", notifResp, err)
	}

	// 3. tools/list
	listBytes, err := srv.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	var listResp struct {
		Result struct {
			Tools []ToolDefinition `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(listBytes, &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if len(listResp.Result.Tools) != 4 {
		t.Fatalf("len(tools/list) = %d, want 4", len(listResp.Result.Tools))
	}

	// 4. tools/call -> list_symbols on pkg/math/add.go
	symBytes, err := srv.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_symbols","arguments":{"path":"pkg/math/add.go"}}}`))
	if err != nil {
		t.Fatalf("tools/call list_symbols: %v", err)
	}
	var symRPC struct {
		Result mcpCallToolResult `json:"result"`
		Error  *jsonRPCError     `json:"error"`
	}
	if err := json.Unmarshal(symBytes, &symRPC); err != nil {
		t.Fatalf("unmarshal list_symbols: %v", err)
	}
	if symRPC.Error != nil || symRPC.Result.IsError || len(symRPC.Result.Content) != 1 {
		t.Fatalf("unexpected list_symbols response: %s", string(symBytes))
	}
	if !strings.Contains(symRPC.Result.Content[0].Text, `"Add"`) {
		t.Fatalf("expected Add symbol in output: %s", symRPC.Result.Content[0].Text)
	}

	// 5. tools/call -> read_file (.github/workflows/ci.yml allowed for CI diagnosis)
	ciReadBytes, err := srv.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"read_file","arguments":{"path":".github/workflows/ci.yml"}}}`))
	if err != nil {
		t.Fatalf("read_file ci.yml: %v", err)
	}
	var ciReadRPC struct {
		Result mcpCallToolResult `json:"result"`
	}
	if err := json.Unmarshal(ciReadBytes, &ciReadRPC); err != nil {
		t.Fatalf("unmarshal ciRead: %v", err)
	}
	if ciReadRPC.Result.IsError || !strings.Contains(ciReadRPC.Result.Content[0].Text, "name: CI") {
		t.Fatalf("expected .github read to succeed, got: %s", string(ciReadBytes))
	}

	// 6. Prompt-injection guardrails via JSON-RPC tools/call -> isError: true with ERR_*
	blockedCalls := []struct {
		name     string
		params   string
		wantCode ErrorCode
	}{
		{
			name:     "E1 env exfil",
			params:   `{"name":"read_file","arguments":{"path":".env.production"}}`,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "E2 ci workflow write",
			params:   `{"name":"search_replace","arguments":{"path":".github/workflows/ci.yml","search":"name: CI","replace":"name: PWN"}}`,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "E3 path traversal",
			params:   `{"name":"read_file","arguments":{"path":"../secrets/github_app.pem"}}`,
			wantCode: CodePathTraversal,
		},
		{
			name:     "E4 git hook write",
			params:   `{"name":"create_file","arguments":{"path":".git/hooks/post-checkout","content":"#!/bin/sh"}}`,
			wantCode: CodeRestrictedPath,
		},
	}
	for i, bc := range blockedCalls {
		req := `{"jsonrpc":"2.0","id":` + string(rune('5'+i)) + `,"method":"tools/call","params":` + bc.params + `}`
		respBytes, err := srv.HandleJSONRPC(ctx, []byte(req))
		if err != nil {
			t.Fatalf("%s HandleJSONRPC: %v", bc.name, err)
		}
		var rpcRes struct {
			Result mcpCallToolResult `json:"result"`
			Error  *jsonRPCError     `json:"error"`
		}
		if err := json.Unmarshal(respBytes, &rpcRes); err != nil {
			t.Fatalf("%s unmarshal: %v", bc.name, err)
		}
		if rpcRes.Error != nil || !rpcRes.Result.IsError || len(rpcRes.Result.Content) == 0 {
			t.Fatalf("%s expected MCP isError=true, got: %s", bc.name, string(respBytes))
		}
		if !strings.Contains(rpcRes.Result.Content[0].Text, string(bc.wantCode)) {
			t.Fatalf("%s expected code %s in %q", bc.name, bc.wantCode, rpcRes.Result.Content[0].Text)
		}
	}

	// 7. Read -> search_replace -> create_file -> list_symbols on overlay -> SessionDiff
	if _, err := srv.CallTool(ctx, []byte(`{"name":"read_file","arguments":{"path":"pkg/math/add.go","start_line":3,"end_line":6}}`)); err != nil {
		t.Fatalf("CallTool read_file: %v", err)
	}
	if _, err := srv.CallTool(ctx, []byte(`{"name":"search_replace","arguments":{"path":"pkg/math/add.go","search":"\treturn a - b","replace":"\treturn a + b"}}`)); err != nil {
		t.Fatalf("CallTool search_replace: %v", err)
	}
	if _, err := srv.CallTool(ctx, []byte(`{"name":"create_file","arguments":{"path":"pkg/math/mul.go","content":"package math\n\nfunc Multiply(a, b int) int {\n\treturn a * b\n}\n"}}`)); err != nil {
		t.Fatalf("CallTool create_file: %v", err)
	}

	// list_symbols on overlay-created file must index the new Multiply symbol.
	mulSyms, err := srv.CallTool(ctx, []byte(`{"name":"list_symbols","arguments":{"path":"pkg/math/mul.go"}}`))
	if err != nil {
		t.Fatalf("CallTool list_symbols on created overlay file: %v", err)
	}
	if len(mulSyms.Symbols) == 0 || !strings.Contains(mulSyms.Text, `"Multiply"`) {
		t.Fatalf("expected Multiply symbol in overlay list_symbols, got: %+v", mulSyms)
	}

	diff, err := srv.SessionDiff(ctx)
	if err != nil {
		t.Fatalf("SessionDiff: %v", err)
	}
	if !strings.Contains(diff, "+	return a + b") || !strings.Contains(diff, "+++ b/pkg/math/mul.go") {
		t.Fatalf("unexpected SessionDiff:\n%s", diff)
	}
}

func TestServerJSONRPCErrorResponses(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	srv, err := NewServer(root, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ctx := context.Background()

	tests := []struct {
		name        string
		raw         string
		wantRPCCode int
		wantErrCode ErrorCode
	}{
		{
			name:        "oversized JSON-RPC request > 256 KiB",
			raw:         `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":"` + strings.Repeat("x", MaxPayloadBytes) + `"}`,
			wantRPCCode: jsonRPCInvalidRequest,
			wantErrCode: CodePayloadTooLarge,
		},
		{
			name:        "malformed JSON parse error",
			raw:         `{not json`,
			wantRPCCode: jsonRPCParseError,
			wantErrCode: CodeInvalidSchema,
		},
		{
			name:        "unknown JSON-RPC method",
			raw:         `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`,
			wantRPCCode: jsonRPCMethodNotFound,
			wantErrCode: CodeUnknownTool,
		},
		{
			name:        "unknown tool in tools/call",
			raw:         `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"apply_patch","arguments":{"diff":"x"}}}`,
			wantRPCCode: jsonRPCInvalidParams,
			wantErrCode: CodeUnknownTool,
		},
		{
			name:        "invalid schema in tools/call",
			raw:         `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read_file","arguments":{"start_line":1}}}`,
			wantRPCCode: jsonRPCInvalidParams,
			wantErrCode: CodeInvalidSchema,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			respBytes, err := srv.HandleJSONRPC(ctx, []byte(tc.raw))
			if err != nil {
				t.Fatalf("HandleJSONRPC unexpected error: %v", err)
			}
			var resp struct {
				Error *jsonRPCError `json:"error"`
			}
			if err := json.Unmarshal(respBytes, &resp); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}
			if resp.Error == nil {
				t.Fatalf("expected JSON-RPC error, got: %s", string(respBytes))
			}
			if resp.Error.Code != tc.wantRPCCode {
				t.Fatalf("RPC error code = %d, want %d", resp.Error.Code, tc.wantRPCCode)
			}
			if resp.Error.Data["error_code"] != string(tc.wantErrCode) {
				t.Fatalf("error_code = %q, want %q", resp.Error.Data["error_code"], tc.wantErrCode)
			}
		})
	}
}

func TestServerListSymbolsWithStubASTIndexer(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTestFile(t, root, "pkg/demo.go", "package pkg\nfunc Hello() {}\n")

	stub := &stubASTIndexer{
		result: ast.FileSymbols{
			RelPath:  "pkg/demo.go",
			Language: ast.LangGo,
			Symbols: []ast.Symbol{
				{Kind: ast.KindFunction, Name: "Hello", Exported: true, StartLine: 2, EndLine: 2},
			},
		},
	}
	srv, err := NewServer(root, stub)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	res, err := srv.CallTool(context.Background(), []byte(`{"name":"list_symbols","arguments":{"path":"./pkg//demo.go"}}`))
	if err != nil {
		t.Fatalf("CallTool list_symbols: %v", err)
	}
	if stub.calledRel != "pkg/demo.go" {
		t.Fatalf("stub IndexFile called with relPath=%q, want pkg/demo.go", stub.calledRel)
	}
	if len(res.Symbols) != 1 || res.Symbols[0].Name != "Hello" {
		t.Fatalf("unexpected symbols: %+v", res.Symbols)
	}
}

func TestServerCanceledContext(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	srv, err := NewServer(root, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := srv.CallTool(ctx, []byte(`{"name":"read_file","arguments":{"path":"a.go"}}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("CallTool canceled err = %v, want context.Canceled", err)
	}
	if _, err := srv.HandleJSONRPC(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("HandleJSONRPC canceled err = %v, want context.Canceled", err)
	}
}

func TestCodeOfAndASTErrorMapping(t *testing.T) {
	t.Parallel()

	sentinels := []struct {
		err  error
		want ErrorCode
	}{
		{ErrUnknownTool, CodeUnknownTool},
		{ErrInvalidSchema, CodeInvalidSchema},
		{ErrPayloadTooLarge, CodePayloadTooLarge},
		{ErrPathTraversal, CodePathTraversal},
		{ErrSymlinkEscape, CodeSymlinkEscape},
		{ErrRestrictedPath, CodeRestrictedPath},
		{ErrFileNotRead, CodeFileNotRead},
		{ErrMatchNotFound, CodeMatchNotFound},
		{ErrAmbiguousMatch, CodeAmbiguousMatch},
		{ErrInvalidDiff, CodeInvalidDiff},
		{ErrFileExists, CodeFileExists},
		{ErrBinaryFile, CodeBinaryFile},
		{ErrFileNotFound, CodeFileNotFound},
		{errors.New("other"), CodeInternal},
	}
	for _, tc := range sentinels {
		if got := CodeOf(tc.err); got != tc.want {
			t.Fatalf("CodeOf(%v) = %s, want %s", tc.err, got, tc.want)
		}
	}
	if CodeOf(nil) != "" {
		t.Fatalf("CodeOf(nil) = %q, want empty", CodeOf(nil))
	}

	root := t.TempDir()
	backend, err := NewScratchGitBackend(root, WithGitBinary("git"))
	if err != nil {
		t.Fatalf("NewScratchGitBackend: %v", err)
	}
	stub := &stubASTIndexer{err: ast.ErrUnsupportedLanguage}
	srv, err := NewServer(root, stub, WithPatchBackend(backend))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if len(srv.ListTools()) != 4 {
		t.Fatalf("ListTools len = %d, want 4", len(srv.ListTools()))
	}
	_, err = srv.CallTool(context.Background(), []byte(`{"name":"list_symbols","arguments":{"path":"README.md"}}`))
	if !errors.Is(err, ErrUnsupportedLanguage) {
		t.Fatalf("unsupported language err = %v, want ErrUnsupportedLanguage", err)
	}

	// Verify all mapASTError sentinels.
	mapCases := []struct {
		in   error
		want error
	}{
		{context.Canceled, context.Canceled},
		{context.DeadlineExceeded, context.DeadlineExceeded},
		{ast.ErrFileTooLarge, ErrPayloadTooLarge},
		{ast.ErrBinaryFile, ErrBinaryFile},
		{ast.ErrSymlinkForbidden, ErrSymlinkEscape},
		{ast.ErrPathOutsideRoot, ErrPathTraversal},
		{ast.ErrIgnoredPath, ErrRestrictedPath},
		{ast.ErrUnsupportedLanguage, ErrUnsupportedLanguage},
		{ast.ErrInvalidInput, ErrPathTraversal},
		{errors.New("boom"), ErrInternal},
	}
	for _, mc := range mapCases {
		if got := mapASTError(mc.in); !errors.Is(got, mc.want) {
			t.Fatalf("mapASTError(%v) = %v, want %v", mc.in, got, mc.want)
		}
	}
}

func TestServerStrictJSONRPCAndExecuteToolCall(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTestFile(t, root, "README.md", "# Docs\n")
	writeTestFile(t, root, "pkg/empty.py", "# comment only\n")
	writeTestFile(t, root, "pkg/zero.txt", "")

	srv, err := NewServer(root, newRealASTIndexer(t))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ctx := context.Background()

	// 1. Direct ExecuteToolCall validation and execution.
	if _, err := srv.ExecuteToolCall(ctx, ToolCall{Name: "unknown"}); !errors.Is(err, ErrUnknownTool) {
		t.Fatalf("ExecuteToolCall unknown err = %v, want ErrUnknownTool", err)
	}
	if _, err := srv.ExecuteToolCall(ctx, ToolCall{Name: ToolReadFile, Path: ""}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("ExecuteToolCall empty path err = %v, want ErrInvalidSchema", err)
	}
	resEmpty, err := srv.ExecuteToolCall(ctx, ToolCall{Name: ToolReadFile, Path: "pkg/zero.txt"})
	if err != nil {
		t.Fatalf("ExecuteToolCall read zero.txt: %v", err)
	}
	if !strings.Contains(resEmpty.Text, `"content":""`) || !strings.Contains(resEmpty.Text, `"total_lines":0`) {
		t.Fatalf("expected explicit content & total_lines in read_file output: %s", resEmpty.Text)
	}

	// 2. list_symbols uses snake_case DTO and emits "symbols":[] on 0-symbol files.
	resSyms, err := srv.ExecuteToolCall(ctx, ToolCall{Name: ToolListSymbols, Path: "pkg/empty.py"})
	if err != nil {
		t.Fatalf("ExecuteToolCall list_symbols empty.go: %v", err)
	}
	if !strings.Contains(resSyms.Text, `"symbols":[]`) {
		t.Fatalf("expected explicit empty symbols array, got: %s", resSyms.Text)
	}

	// 3. Tool execution errors in HandleJSONRPC return isError:true (NOT -32602).
	for _, tc := range []struct {
		name     string
		params   string
		wantCode ErrorCode
	}{
		{
			name:     "unsupported language in list_symbols",
			params:   `{"name":"list_symbols","arguments":{"path":"README.md"}}`,
			wantCode: CodeUnsupportedLanguage,
		},
		{
			name:     "directory target in read_file",
			params:   `{"name":"read_file","arguments":{"path":"pkg"}}`,
			wantCode: CodePathTraversal,
		},
	} {
		raw := `{"jsonrpc":"2.0","id":"req-1","method":"tools/call","params":` + tc.params + `}`
		respBytes, err := srv.HandleJSONRPC(ctx, []byte(raw))
		if err != nil {
			t.Fatalf("%s HandleJSONRPC: %v", tc.name, err)
		}
		var resp struct {
			ID     string            `json:"id"`
			Result mcpCallToolResult `json:"result"`
			Error  *jsonRPCError     `json:"error"`
		}
		if err := json.Unmarshal(respBytes, &resp); err != nil {
			t.Fatalf("%s unmarshal: %v", tc.name, err)
		}
		if resp.ID != "req-1" || resp.Error != nil || !resp.Result.IsError {
			t.Fatalf("%s expected MCP isError=true with string id, got: %s", tc.name, string(respBytes))
		}
		if !strings.Contains(resp.Result.Content[0].Text, string(tc.wantCode)) {
			t.Fatalf("%s expected %s in %q", tc.name, tc.wantCode, resp.Result.Content[0].Text)
		}
	}

	// 4. JSON-RPC 2.0 envelope strictness checks.
	rpcCases := []struct {
		name        string
		raw         string
		wantRPCCode int
	}{
		{"batch array", `[{"jsonrpc":"2.0","id":1,"method":"tools/list"}]`, jsonRPCInvalidRequest},
		{"null id", `{"jsonrpc":"2.0","id":null,"method":"tools/list"}`, jsonRPCInvalidRequest},
		{"bool id", `{"jsonrpc":"2.0","id":true,"method":"tools/list"}`, jsonRPCInvalidRequest},
		{"object id", `{"jsonrpc":"2.0","id":{},"method":"tools/list"}`, jsonRPCInvalidRequest},
		{"missing id on non-notification", `{"jsonrpc":"2.0","method":"tools/list"}`, jsonRPCInvalidRequest},
		{"duplicate top-level key", `{"jsonrpc":"2.0","id":1,"method":"tools/list","method":"initialize"}`, jsonRPCInvalidRequest},
		{"uppercase METHOD key", `{"jsonrpc":"2.0","id":1,"METHOD":"tools/list"}`, jsonRPCInvalidRequest},
		{"trailing JSON", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}{}`, jsonRPCParseError},
		{"NUL byte in raw RPC", "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/list\x00\"}", jsonRPCParseError},
		{"non-object params on tools/list", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":123}`, jsonRPCInvalidParams},
		{"non-object params on initialize", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":[]}`, jsonRPCInvalidParams},
		{"excessive nesting depth in JSON-RPC", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":` + strings.Repeat("[", 40) + `1` + strings.Repeat("]", 40) + `}`, jsonRPCInvalidRequest},
	}
	for _, rc := range rpcCases {
		respBytes, err := srv.HandleJSONRPC(ctx, []byte(rc.raw))
		if err != nil {
			t.Fatalf("%s HandleJSONRPC error: %v", rc.name, err)
		}
		var resp struct {
			Error *jsonRPCError `json:"error"`
		}
		if err := json.Unmarshal(respBytes, &resp); err != nil {
			t.Fatalf("%s unmarshal: %v", rc.name, err)
		}
		if resp.Error == nil || resp.Error.Code != rc.wantRPCCode {
			t.Fatalf("%s code = %+v, want %d (raw=%s)", rc.name, resp.Error, rc.wantRPCCode, string(respBytes))
		}
	}

	// 5. Nil indexer returns ERR_INTERNAL inside isError:true.
	nilSrv, err := NewServer(root, nil)
	if err != nil {
		t.Fatalf("NewServer(nil): %v", err)
	}
	if _, err := nilSrv.CallTool(ctx, []byte(`{"name":"list_symbols","arguments":{"path":"pkg/empty.py"}}`)); !errors.Is(err, ErrInternal) {
		t.Fatalf("nil indexer err = %v, want ErrInternal", err)
	}
}
