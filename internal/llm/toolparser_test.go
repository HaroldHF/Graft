package llm

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestSanitizeJSONControlChars(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		input        string
		wantOut      string
		wantModified bool
	}{
		{
			name:         "clean JSON is untouched",
			input:        "{\n\t\"name\": \"read_file\",\n\t\"arguments\": {\"path\": \"main.go\"}\n}",
			wantOut:      "{\n\t\"name\": \"read_file\",\n\t\"arguments\": {\"path\": \"main.go\"}\n}",
			wantModified: false,
		},
		{
			name:         "escapes raw tab and newline inside string literals only",
			input:        "{\n\t\"name\": \"search_replace\",\n\t\"arguments\": {\"search\": \"func f() {\n\treturn 1\n}\"}\n}",
			wantOut:      "{\n\t\"name\": \"search_replace\",\n\t\"arguments\": {\"search\": \"func f() {\\n\\treturn 1\\n}\"}\n}",
			wantModified: true,
		},
		{
			name:         "preserves already escaped quotes and backslashes",
			input:        `{"a": "line1\"quoted\"` + "\r\n\t" + `\\tail"}`,
			wantOut:      `{"a": "line1\"quoted\"\r\n\t\\tail"}`,
			wantModified: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, modified := SanitizeJSONControlChars([]byte(tc.input))
			if modified != tc.wantModified {
				t.Fatalf("modified = %v, want %v", modified, tc.wantModified)
			}
			if string(got) != tc.wantOut {
				t.Fatalf("output = %q, want %q", string(got), tc.wantOut)
			}
			// Idempotence check.
			again, modifiedAgain := SanitizeJSONControlChars(got)
			if modifiedAgain {
				t.Fatalf("second pass modified output unexpectedly: %q", string(again))
			}
			if string(again) != string(got) {
				t.Fatalf("second pass changed bytes: %q != %q", string(again), string(got))
			}
		})
	}
}

func TestParseToolCallsFromContent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		content       string
		maxBytes      int
		wantCount     int
		wantName      string
		wantArgsJSON  string
		wantSource    ToolCallSource
		wantSanitized bool
		wantErr       bool
		wantErrIs     error
		wantErrSubstr string
	}{
		{
			name:       "plain prose returns no tool calls",
			content:    "I checked the code and found no issues. Notice `func foo() { return }` is fine.",
			wantCount:  0,
			wantSource: ToolCallSourceNone,
		},
		{
			name:       "empty content returns no tool calls",
			content:    "   \n\t  ",
			wantCount:  0,
			wantSource: ToolCallSourceNone,
		},
		{
			name:         "bare raw JSON tool call",
			content:      `{"name":"read_file","arguments":{"path":"internal/foo.go","start_line":1}}`,
			wantCount:    1,
			wantName:     "read_file",
			wantArgsJSON: `{"path":"internal/foo.go","start_line":1}`,
			wantSource:   ToolCallSourceRawJSON,
		},
		{
			name:         "xml tool_call wrapper",
			content:      "<tool_call>\n{\"name\":\"list_symbols\",\"arguments\":{\"path\":\"cmd/main.go\"}}\n</tool_call>",
			wantCount:    1,
			wantName:     "list_symbols",
			wantArgsJSON: `{"path":"cmd/main.go"}`,
			wantSource:   ToolCallSourceXMLTag,
		},
		{
			name:         "markdown fenced JSON block",
			content:      "Let me read that file:\n```json\n{\"name\": \"read_file\", \"arguments\": {\"path\": \"go.mod\"}}\n```",
			wantCount:    1,
			wantName:     "read_file",
			wantArgsJSON: `{"path":"go.mod"}`,
			wantSource:   ToolCallSourceFencedJSON,
		},
		{
			name:          "fenced JSON with raw unescaped tabs and newlines recovers via sanitizer",
			content:       "```json\n{\"name\":\"search_replace\",\"arguments\":{\"path\":\"a.go\",\"search\":\"if ok {\n\treturn nil\n}\",\"replace\":\"if ok {\n\treturn err\n}\"}}\n```",
			wantCount:     1,
			wantName:      "search_replace",
			wantArgsJSON:  `{"path":"a.go","search":"if ok {\n\treturn nil\n}","replace":"if ok {\n\treturn err\n}"}`,
			wantSource:    ToolCallSourceFencedJSON,
			wantSanitized: true,
		},
		{
			name:         "prose preamble followed by raw JSON envelope",
			content:      "Inspecting the handler now:\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"handler.go\"}}",
			wantCount:    1,
			wantName:     "read_file",
			wantArgsJSON: `{"path":"handler.go"}`,
			wantSource:   ToolCallSourceRawJSON,
		},
		{
			name:         "string-encoded arguments inside content envelope",
			content:      `{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}`,
			wantCount:    1,
			wantName:     "read_file",
			wantArgsJSON: `{"path":"a.go"}`,
			wantSource:   ToolCallSourceRawJSON,
		},
		{
			name:          "concatenated multi-JSON objects rejected with ErrConcatenatedJSON",
			content:       `{"name":"read_file","arguments":{"path":"a.go"}}` + "\n" + `{"name":"read_file","arguments":{"path":"b.go"}}`,
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrConcatenatedJSON,
			wantErrSubstr: "concatenated JSON",
		},
		{
			name:          "multiple xml tool_call tags rejected with ErrConcatenatedJSON",
			content:       `<tool_call>{"name":"read_file","arguments":{"path":"a.go"}}</tool_call><tool_call>{"name":"read_file","arguments":{"path":"b.go"}}</tool_call>`,
			wantSource:    ToolCallSourceXMLTag,
			wantErr:       true,
			wantErrIs:     ErrConcatenatedJSON,
			wantErrSubstr: "multiple <tool_call>",
		},
		{
			name:          "multiple markdown json fences rejected with ErrConcatenatedJSON",
			content:       "```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\n```\n```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"b.go\"}}\n```",
			wantSource:    ToolCallSourceFencedJSON,
			wantErr:       true,
			wantErrIs:     ErrConcatenatedJSON,
			wantErrSubstr: "multiple fenced JSON",
		},
		{
			name:          "unclosed xml tag returns ErrToolCallParse",
			content:       `<tool_call>{"name":"read_file","arguments":{"path":"a.go"}}`,
			wantSource:    ToolCallSourceXMLTag,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "unclosed <tool_call>",
		},
		{
			name:          "unterminated json fence returns ErrToolCallParse",
			content:       "```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}",
			wantSource:    ToolCallSourceFencedJSON,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "unterminated markdown JSON",
		},
		{
			name:          "missing name in JSON envelope fails",
			content:       `{"arguments":{"path":"a.go"}}`,
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "missing non-empty 'name'",
		},
		{
			name:          "missing arguments in JSON envelope fails",
			content:       `{"name":"read_file"}`,
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "missing 'arguments'",
		},
		{
			name:          "NUL byte in payload rejected",
			content:       "{\"name\":\"read_file\",\"arguments\":{\"path\":\"a\x00.go\"}}",
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "NUL bytes",
		},
		{
			name:          "JSON escaped NUL byte rejected",
			content:       `{"name":"read_file","arguments":{"path":"a\u0000.go"}}`,
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "NUL bytes",
		},
		{
			name:          "payload exceeding maxBytes rejected",
			content:       `{"name":"read_file","arguments":{"path":"` + strings.Repeat("a", 512) + `"}}`,
			maxBytes:      128,
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "exceeds 128 byte limit",
		},
		{
			name:          "post-sanitization control-char expansion exceeding maxBytes rejected",
			content:       "{\"name\":\"create_file\",\"arguments\":{\"path\":\"a.txt\",\"content\":\"" + strings.Repeat("\n", 80) + "\"}}",
			maxBytes:      160,
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "exceeds 160 byte limit",
		},
		{
			name:         "fenced JSON with triple backticks and xml tags inside JSON string literals",
			content:      "Updating markdown and parser:\n```json\n{\"name\":\"search_replace\",\"arguments\":{\"path\":\"toolparser.go\",\"search\":\"<tool_call>\\n```go\\nx\\n```\\n</tool_call>\",\"replace\":\"ok\"}}\n```",
			wantCount:    1,
			wantName:     "search_replace",
			wantArgsJSON: `{"path":"toolparser.go","search":"<tool_call>\n` + "```go\\nx\\n```" + `\n</tool_call>","replace":"ok"}`,
			wantSource:   ToolCallSourceFencedJSON,
		},
		{
			name:          "fenced JSON with raw unescaped newlines and embedded triple backticks inside JSON string",
			content:       "```json\n{\"name\":\"create_file\",\"arguments\":{\"path\":\"README.md\",\"content\":\"# Demo\n```go\nfunc main() {}\n```\n\"}}\n```",
			wantCount:     1,
			wantName:      "create_file",
			wantArgsJSON:  `{"path":"README.md","content":"# Demo\n` + "```go\\nfunc main() {}\\n```\\n" + `"}`,
			wantSource:    ToolCallSourceFencedJSON,
			wantSanitized: true,
		},
		{
			name:         "tilde fenced JSON block supported",
			content:      "~~~json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"go.mod\"}}\n~~~",
			wantCount:    1,
			wantName:     "read_file",
			wantArgsJSON: `{"path":"go.mod"}`,
			wantSource:   ToolCallSourceFencedJSON,
		},
		{
			name:         "xml tool_call containing closing xml tag literal inside JSON string",
			content:      "<tool_call>\n{\"name\":\"search_replace\",\"arguments\":{\"path\":\"toolparser.go\",\"search\":\"</tool_call>\",\"replace\":\"</tool_call>\"}}\n</tool_call>",
			wantCount:    1,
			wantName:     "search_replace",
			wantArgsJSON: `{"path":"toolparser.go","search":"</tool_call>","replace":"</tool_call>"}`,
			wantSource:   ToolCallSourceXMLTag,
		},
		{
			name:         "prose mentioning <tool_call> before markdown JSON fence does not hijack fence",
			content:      "Let's fix <tool_call> handling in the parser:\n```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"toolparser.go\"}}\n```",
			wantCount:    1,
			wantName:     "read_file",
			wantArgsJSON: `{"path":"toolparser.go"}`,
			wantSource:   ToolCallSourceFencedJSON,
		},
		{
			name:         "prose mentioning backticked `<tool_call>` and `</tool_call>` before fence",
			content:      "Qwen wraps calls in `<tool_call>` and `</tool_call>`:\n```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"toolparser.go\"}}\n```",
			wantCount:    1,
			wantName:     "read_file",
			wantArgsJSON: `{"path":"toolparser.go"}`,
			wantSource:   ToolCallSourceFencedJSON,
		},
		{
			name:       "inline triple backticks in plain prose without newline returns ToolCallSourceNone",
			content:    "Use ``` delimiters in markdown code blocks.",
			wantCount:  0,
			wantSource: ToolCallSourceNone,
		},
		{
			name:       "single-line inline triple-backtick code span at start of line returns ToolCallSourceNone",
			content:    "```inline snippet``` is valid markdown.",
			wantCount:  0,
			wantSource: ToolCallSourceNone,
		},
		{
			name:          "mixed xml tool_call followed by fenced JSON rejected with ErrConcatenatedJSON",
			content:       "<tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}</tool_call>\n```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"b.go\"}}\n```",
			wantSource:    ToolCallSourceXMLTag,
			wantErr:       true,
			wantErrIs:     ErrConcatenatedJSON,
			wantErrSubstr: "multiple tool calls",
		},
		{
			name:          "xml tool_call followed by embedded raw JSON envelope rejected with ErrConcatenatedJSON",
			content:       "<tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}</tool_call>\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"b.go\"}}",
			wantSource:    ToolCallSourceXMLTag,
			wantErr:       true,
			wantErrIs:     ErrConcatenatedJSON,
			wantErrSubstr: "multiple tool calls",
		},
		{
			name:         "embedded prose JSON with arguments key first",
			content:      "Let me read that:\n{\"arguments\":{\"path\":\"a.go\"},\"name\":\"read_file\"}",
			wantCount:    1,
			wantName:     "read_file",
			wantArgsJSON: `{"path":"a.go"}`,
			wantSource:   ToolCallSourceRawJSON,
		},
		{
			name:         "embedded prose JSON with id key first and trailing prose",
			content:      "Here is the call:\n{\"id\":\"call_9\",\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\nLet me know what you find!",
			wantCount:    1,
			wantName:     "read_file",
			wantArgsJSON: `{"path":"a.go"}`,
			wantSource:   ToolCallSourceRawJSON,
		},
		{
			name:         "embedded prose JSON with function wrapper and scalar-leading trailing prose",
			content:      "Calling tool:\n{\"id\":\"call_2\",\"function\":{\"name\":\"list_symbols\",\"arguments\":{\"path\":\"b.go\"}}}\ntrue enough, checking next.",
			wantCount:    1,
			wantName:     "list_symbols",
			wantArgsJSON: `{"path":"b.go"}`,
			wantSource:   ToolCallSourceRawJSON,
		},
		{
			name:       "pseudo-type braces in prose ignored cleanly",
			content:    `The struct shape is {"name": string} in TypeScript.`,
			wantCount:  0,
			wantSource: ToolCallSourceNone,
		},
		{
			name:         "non-tool JSON example in prose skipped before real tool envelope",
			content:      "For example {\"name\":\"alice\"} is a user record. Reading file:\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"user.go\"}}",
			wantCount:    1,
			wantName:     "read_file",
			wantArgsJSON: `{"path":"user.go"}`,
			wantSource:   ToolCallSourceRawJSON,
		},
		{
			name:          "two embedded JSON tool envelopes in prose rejected with ErrConcatenatedJSON",
			content:       "First:\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\nSecond:\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"b.go\"}}",
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrConcatenatedJSON,
			wantErrSubstr: "concatenated JSON",
		},
		{
			name:          "duplicate exact JSON keys rejected",
			content:       `{"name":"read_file","name":"create_file","arguments":{"path":"a.go"}}`,
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "duplicate or case-colliding JSON key",
		},
		{
			name:          "case-folded colliding JSON keys rejected",
			content:       `{"name":"read_file","Name":"create_file","arguments":{"path":"a.go"}}`,
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "duplicate or case-colliding JSON key",
		},
		{
			name:          "Unicode SimpleFold colliding JSON keys in arguments rejected",
			content:       "{\"name\":\"read_file\",\"arguments\":{\"k\":\"1\",\"\u212a\":\"2\"}}",
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "duplicate or case-colliding JSON key",
		},
		{
			name:          "simultaneous top-level name and function rejected",
			content:       `{"name":"read_file","arguments":{"path":"a.go"},"function":{"name":"create_file","arguments":{"path":"b.go"}}}`,
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "must not specify both",
		},
		{
			name:          "empty xml tool_call payload rejected",
			content:       "<tool_call>   </tool_call>",
			wantSource:    ToolCallSourceXMLTag,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "empty <tool_call> payload",
		},
		{
			name:         "indented markdown json fence with array inside arguments",
			content:      "   ```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\",\"tags\":[\"x\",\"y\"]}}\n   ```   ",
			wantCount:    1,
			wantName:     "read_file",
			wantArgsJSON: `{"path":"a.go","tags":["x","y"]}`,
			wantSource:   ToolCallSourceFencedJSON,
		},
		{
			name:       "non-JSON language code fence in prose returns ToolCallSourceNone",
			content:    "Example code:\n```go\nfunc main() {\n\tprintln(\"hi\")\n}\n```\nAll tests pass.",
			wantCount:  0,
			wantSource: ToolCallSourceNone,
		},
		{
			name:          "non-object function field in envelope rejected",
			content:       `{"function":"not_an_object"}`,
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "'function' must be a JSON object",
		},
		{
			name:          "escaped NUL in JSON object key rejected",
			content:       `{"name":"read_file","arguments":{"bad\u0000key":"a.go"}}`,
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "JSON object key must not contain NUL bytes",
		},
		{
			name:          "escaped NUL in envelope id rejected",
			content:       `{"id":"call\u00001","name":"read_file","arguments":{"path":"a.go"}}`,
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "NUL bytes",
		},
		{
			name:          "non-object arguments value rejected",
			content:       `{"name":"read_file","arguments":[1,2,3]}`,
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "expected a JSON object",
		},
		{
			name:          "truncated embedded tool envelope in prose fails closed with ErrToolCallParse",
			content:       "Let me call read_file:\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"",
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "unexpected end of JSON input",
		},
		{
			name:          "embedded tool envelope followed immediately by JSON array rejected with ErrConcatenatedJSON",
			content:       "Calling tool:\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}} [1,2]",
			wantSource:    ToolCallSourceRawJSON,
			wantErr:       true,
			wantErrIs:     ErrToolCallParse,
			wantErrSubstr: "concatenated JSON",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls, source, sanitized, err := ParseToolCallsFromContent(tc.content, tc.maxBytes)
			if source != tc.wantSource {
				t.Fatalf("source = %q, want %q", source, tc.wantSource)
			}
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseToolCallsFromContent() = nil error, want %q", tc.wantErrSubstr)
				}
				if !errors.Is(err, ErrToolCallParse) {
					t.Fatalf("errors.Is(%v, ErrToolCallParse) = false", err)
				}
				if tc.wantErrIs != nil && !errors.Is(err, tc.wantErrIs) {
					t.Fatalf("errors.Is(%v, %v) = false", err, tc.wantErrIs)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("err.Error() = %q, want substring %q", err.Error(), tc.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseToolCallsFromContent() unexpected error: %v", err)
			}
			if sanitized != tc.wantSanitized {
				t.Fatalf("sanitized = %v, want %v", sanitized, tc.wantSanitized)
			}
			if len(calls) != tc.wantCount {
				t.Fatalf("len(calls) = %d, want %d", len(calls), tc.wantCount)
			}
			if tc.wantCount > 0 {
				if calls[0].Name != tc.wantName {
					t.Fatalf("calls[0].Name = %q, want %q", calls[0].Name, tc.wantName)
				}
				if string(calls[0].Arguments) != tc.wantArgsJSON {
					t.Fatalf("calls[0].Arguments = %s, want %s", string(calls[0].Arguments), tc.wantArgsJSON)
				}
				if !json.Valid(calls[0].Arguments) {
					t.Fatalf("calls[0].Arguments is not valid JSON: %s", string(calls[0].Arguments))
				}
			}
		})
	}
}

func TestToolParserDepthTrailingAndNativeValidation(t *testing.T) {
	t.Parallel()

	buildNestedArgs := func(levels int) string {
		var b strings.Builder
		for range levels {
			b.WriteString(`{"a":`)
		}
		b.WriteString(`"leaf"`)
		for range levels {
			b.WriteByte('}')
		}
		return b.String()
	}

	t.Run("trailing non-JSON scalar or garbage on bare JSON does not set ErrConcatenatedJSON", func(t *testing.T) {
		t.Parallel()
		for _, raw := range []string{
			`{"name":"read_file","arguments":{"path":"a.go"}} true`,
			`{"name":"read_file","arguments":{"path":"a.go"}} trailing`,
		} {
			_, _, _, err := ParseToolCallsFromContent(raw, 4096)
			if !errors.Is(err, ErrToolCallParse) {
				t.Fatalf("raw=%q: expected ErrToolCallParse, got %v", raw, err)
			}
			if errors.Is(err, ErrConcatenatedJSON) {
				t.Fatalf("raw=%q: trailing non-object/non-array should not wrap ErrConcatenatedJSON: %v", raw, err)
			}
		}

		_, _, _, err := ParseToolCallsFromContent(`{"name":"read_file","arguments":{"path":"a.go"}} [1]`, 4096)
		if !errors.Is(err, ErrConcatenatedJSON) {
			t.Fatalf("trailing array should wrap ErrConcatenatedJSON, got %v", err)
		}
	})

	t.Run("enforces JSON nesting depth 32 on envelope and 31 on native arguments", func(t *testing.T) {
		t.Parallel()

		// 31 nested objects inside arguments => total envelope depth 32 (allowed).
		okEnvelope := `{"name":"read_file","arguments":` + buildNestedArgs(31) + `}`
		if _, _, _, err := ParseToolCallsFromContent(okEnvelope, DefaultMaxToolCallBytes); err != nil {
			t.Fatalf("depth 32 envelope unexpectedly rejected: %v", err)
		}

		// 32 nested objects inside arguments => total envelope depth 33 (rejected).
		deepEnvelope := `{"name":"read_file","arguments":` + buildNestedArgs(32) + `}`
		if _, _, _, err := ParseToolCallsFromContent(deepEnvelope, DefaultMaxToolCallBytes); !errors.Is(err, ErrToolCallParse) || !strings.Contains(err.Error(), "JSON nesting depth exceeds") {
			t.Fatalf("depth 33 envelope expected depth error, got %v", err)
		}

		// Native rawArgs: 31 levels allowed, 32 levels rejected.
		if _, _, _, err := parseResponseToolCalls([]rawNativeToolCall{
			{ID: "c1", Name: "read_file", RawArgs: json.RawMessage(buildNestedArgs(31))},
		}, "", 0); err != nil {
			t.Fatalf("native depth 31 unexpectedly rejected: %v", err)
		}
		if _, _, _, err := parseResponseToolCalls([]rawNativeToolCall{
			{ID: "c1", Name: "read_file", RawArgs: json.RawMessage(buildNestedArgs(32))},
		}, "", 0); !errors.Is(err, ErrToolCallParse) || !strings.Contains(err.Error(), "JSON nesting depth exceeds") {
			t.Fatalf("native depth 32 expected depth error, got %v", err)
		}
	})

	t.Run("validates native tool call IDs, names, and string-encoded arguments", func(t *testing.T) {
		t.Parallel()

		// NUL byte in native ID rejected.
		if _, _, _, err := parseResponseToolCalls([]rawNativeToolCall{
			{ID: "bad\x00id", Name: "read_file", RawArgs: json.RawMessage(`{}`)},
		}, "", 4096); !errors.Is(err, ErrToolCallParse) || !strings.Contains(err.Error(), "id contains NUL byte") {
			t.Fatalf("expected NUL ID rejection, got %v", err)
		}

		// NUL byte in native Name rejected.
		if _, _, _, err := parseResponseToolCalls([]rawNativeToolCall{
			{ID: "c1", Name: "read\x00file", RawArgs: json.RawMessage(`{}`)},
		}, "", 4096); !errors.Is(err, ErrToolCallParse) || !strings.Contains(err.Error(), "name contains NUL byte") {
			t.Fatalf("expected NUL Name rejection, got %v", err)
		}

		// Empty native Name rejected.
		if _, _, _, err := parseResponseToolCalls([]rawNativeToolCall{
			{ID: "c1", Name: "   ", RawArgs: json.RawMessage(`{}`)},
		}, "", 4096); !errors.Is(err, ErrToolCallParse) || !strings.Contains(err.Error(), "missing non-empty name") {
			t.Fatalf("expected empty Name rejection, got %v", err)
		}

		// Empty string-encoded arguments normalizes to {}.
		calls, src, _, err := parseResponseToolCalls([]rawNativeToolCall{
			{ID: "c1", Name: "list_symbols", RawArgs: json.RawMessage(`"   "`)},
		}, "", 4096)
		if err != nil || src != ToolCallSourceNative || len(calls) != 1 || string(calls[0].Arguments) != `{}` {
			t.Fatalf("unexpected empty string-args result: calls=%+v src=%s err=%v", calls, src, err)
		}
	})
}
