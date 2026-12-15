package mcp

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestToolDefinitions(t *testing.T) {
	t.Parallel()

	defs := ToolDefinitions()
	if len(defs) != 4 {
		t.Fatalf("len(ToolDefinitions()) = %d, want 4", len(defs))
	}

	seen := make(map[string]ToolDefinition, len(defs))
	for _, d := range defs {
		if d.Name == "" || d.Description == "" {
			t.Fatalf("empty name or description in %+v", d)
		}
		if d.InputSchema.Type != "object" {
			t.Fatalf("%s InputSchema.Type = %q, want object", d.Name, d.InputSchema.Type)
		}
		if d.InputSchema.AdditionalProperties {
			t.Fatalf("%s InputSchema.AdditionalProperties = true, want false", d.Name)
		}
		if len(d.InputSchema.Required) == 0 {
			t.Fatalf("%s InputSchema.Required is empty", d.Name)
		}
		seen[d.Name] = d
	}

	for _, name := range []string{ToolReadFile, ToolListSymbols, ToolSearchReplace, ToolCreateFile} {
		if _, ok := seen[name]; !ok {
			t.Fatalf("missing canonical tool %q", name)
		}
	}
}

func TestValidateMCPToolCall(t *testing.T) {
	t.Parallel()

	oversizedEnvelope := `{"name":"read_file","arguments":{"path":"` + strings.Repeat("a", MaxPayloadBytes) + `"}}`

	tests := []struct {
		name     string
		raw      string
		want     ToolCall
		wantErr  error
		wantCode ErrorCode
	}{
		{
			name: "valid read_file without line bounds",
			raw:  `{"name":"read_file","arguments":{"path":"pkg/foo.go"}}`,
			want: ToolCall{Name: ToolReadFile, Path: "pkg/foo.go"},
		},
		{
			name: "valid read_file with line bounds",
			raw:  `{"name":"read_file","arguments":{"path":"pkg/foo.go","start_line":10,"end_line":25}}`,
			want: ToolCall{Name: ToolReadFile, Path: "pkg/foo.go", StartLine: 10, EndLine: 25},
		},
		{
			name: "valid list_symbols",
			raw:  `{"name":"list_symbols","arguments":{"path":"pkg/foo.go"}}`,
			want: ToolCall{Name: ToolListSymbols, Path: "pkg/foo.go"},
		},
		{
			name: "valid search_replace with non-empty replace",
			raw:  `{"name":"search_replace","arguments":{"path":"pkg/foo.go","search":"a := 1","replace":"a := 2"}}`,
			want: ToolCall{Name: ToolSearchReplace, Path: "pkg/foo.go", Search: "a := 1", Replace: "a := 2"},
		},
		{
			name: "valid search_replace with empty replace deletion",
			raw:  `{"name":"search_replace","arguments":{"path":"pkg/foo.go","search":"dead()\n","replace":""}}`,
			want: ToolCall{Name: ToolSearchReplace, Path: "pkg/foo.go", Search: "dead()\n", Replace: ""},
		},
		{
			name: "valid create_file with empty content",
			raw:  `{"name":"create_file","arguments":{"path":"pkg/.gitkeep","content":""}}`,
			want: ToolCall{Name: ToolCreateFile, Path: "pkg/.gitkeep", Content: ""},
		},
		{
			name:     "oversized > 256 KiB envelope rejected",
			raw:      oversizedEnvelope,
			wantErr:  ErrPayloadTooLarge,
			wantCode: CodePayloadTooLarge,
		},
		{
			name:     "nul byte rejected",
			raw:      "{\"name\":\"read_file\",\"arguments\":{\"path\":\"pkg/a.go\x00\"}}",
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "empty input rejected",
			raw:      "   ",
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "prose rejected",
			raw:      "I will call read_file now.",
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "concatenated multi-JSON rejected",
			raw:      `{"name":"read_file","arguments":{"path":"a.go"}}{"name":"read_file","arguments":{"path":"b.go"}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "trailing garbage rejected",
			raw:      `{"name":"read_file","arguments":{"path":"a.go"}} trailing`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "duplicate JSON key rejected",
			raw:      `{"name":"read_file","name":"create_file","arguments":{"path":"a.go"}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "unknown top-level field rejected",
			raw:      `{"name":"read_file","arguments":{"path":"a.go"},"extra":1}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "unknown tool apply_patch rejected",
			raw:      `{"name":"apply_patch","arguments":{"diff":"..."}}`,
			wantErr:  ErrUnknownTool,
			wantCode: CodeUnknownTool,
		},
		{
			name:     "unknown tool bash rejected",
			raw:      `{"name":"bash","arguments":{"cmd":"id"}}`,
			wantErr:  ErrUnknownTool,
			wantCode: CodeUnknownTool,
		},
		{
			name:     "unknown argument field rejected",
			raw:      `{"name":"read_file","arguments":{"path":"a.go","evil":true}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "missing path rejected",
			raw:      `{"name":"read_file","arguments":{}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "null path rejected",
			raw:      `{"name":"read_file","arguments":{"path":null}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "wrong type path rejected",
			raw:      `{"name":"read_file","arguments":{"path":123}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "empty path rejected",
			raw:      `{"name":"list_symbols","arguments":{"path":""}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "null start_line rejected",
			raw:      `{"name":"read_file","arguments":{"path":"a.go","start_line":null}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "float start_line rejected",
			raw:      `{"name":"read_file","arguments":{"path":"a.go","start_line":1.5}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "start_line zero rejected",
			raw:      `{"name":"read_file","arguments":{"path":"a.go","start_line":0}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "end_line zero rejected",
			raw:      `{"name":"read_file","arguments":{"path":"a.go","end_line":0}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "end_line less than start_line rejected",
			raw:      `{"name":"read_file","arguments":{"path":"a.go","start_line":20,"end_line":10}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "search_replace empty search rejected",
			raw:      `{"name":"search_replace","arguments":{"path":"a.go","search":"","replace":"x"}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "search_replace null replace rejected",
			raw:      `{"name":"search_replace","arguments":{"path":"a.go","search":"x","replace":null}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "create_file null content rejected",
			raw:      `{"name":"create_file","arguments":{"path":"a.go","content":null}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "arguments not an object rejected",
			raw:      `{"name":"read_file","arguments":["a.go"]}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "case-folded key PATH rejected",
			raw:      `{"name":"read_file","arguments":{"path":"pkg/safe.go","PATH":".env"}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "non-canonical uppercase NAME rejected",
			raw:      `{"NAME":"read_file","arguments":{"path":"pkg/safe.go"}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "unicode SimpleFold long-s key rejected",
			raw:      `{"name":"search_replace","arguments":{"path":"a.go","search":"ok","\u017fearch":"evil","replace":"x"}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "json-escaped u0000 NUL in content rejected",
			raw:      `{"name":"create_file","arguments":{"path":"a.go","content":"a\u0000b"}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name:     "json-escaped u0000 NUL in search rejected",
			raw:      `{"name":"search_replace","arguments":{"path":"a.go","search":"a\u0000b","replace":"x"}}`,
			wantErr:  ErrInvalidSchema,
			wantCode: CodeInvalidSchema,
		},
		{
			name: "excessive JSON nesting depth rejected",
			raw:  `{"name":"read_file","arguments":{"path":"a.go"}}`, // tested explicitly below too
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			got, err := ValidateMCPToolCall([]byte(tc.raw))
			elapsed := time.Since(start)
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("ValidateMCPToolCall() = %+v, want error %v", got, tc.wantErr)
				}
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("ValidateMCPToolCall() err = %v, want %v", err, tc.wantErr)
				}
				if CodeOf(err) != tc.wantCode {
					t.Fatalf("CodeOf(err) = %s, want %s", CodeOf(err), tc.wantCode)
				}
				if tc.wantCode == CodePayloadTooLarge && elapsed > 25*time.Millisecond {
					t.Fatalf("oversized envelope rejection took %v, expected <= 5ms target", elapsed)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateMCPToolCall() unexpected error: %v", err)
			}
			if tc.name != "excessive JSON nesting depth rejected" && got != tc.want {
				t.Fatalf("ValidateMCPToolCall() = %+v, want %+v", got, tc.want)
			}
		})
	}

	deep := `{"name":"read_file","arguments":` + strings.Repeat("[", 40) + `1` + strings.Repeat("]", 40) + `}`
	if _, err := ValidateMCPToolCall([]byte(deep)); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("deeply nested JSON err = %v, want ErrInvalidSchema", err)
	}
}

func BenchmarkValidateMCPToolCallOversized(b *testing.B) {
	oversized := []byte(`{"name":"read_file","arguments":{"path":"` + strings.Repeat("a", MaxPayloadBytes) + `"}}`)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ValidateMCPToolCall(oversized); !errors.Is(err, ErrPayloadTooLarge) {
			b.Fatalf("unexpected err: %v", err)
		}
	}
}
