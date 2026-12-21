package llm

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func FuzzSanitizeJSONControlChars(f *testing.F) {
	f.Add([]byte(`{"name":"read_file","arguments":{"path":"a.go"}}`))
	f.Add([]byte("{\"name\":\"search_replace\",\"arguments\":{\"search\":\"a\tb\nc\r\"}}"))
	f.Add([]byte(`{"a":"\"\\\t\n"}`))
	f.Add([]byte(`unterminated "string` + "\t\n"))
	f.Add([]byte(`{}{}`))

	f.Fuzz(func(t *testing.T, input []byte) {
		out1, mod1 := SanitizeJSONControlChars(input)
		out2, mod2 := SanitizeJSONControlChars(out1)

		// Invariant 1: Sanitization must be strictly idempotent.
		if mod2 {
			t.Fatalf("SanitizeJSONControlChars not idempotent: input=%q out1=%q out2=%q", input, out1, out2)
		}
		if !bytes.Equal(out1, out2) {
			t.Fatalf("second pass altered bytes: out1=%q out2=%q", out1, out2)
		}
		// Invariant 2: Unmodified return must match input bytes exactly.
		if !mod1 && !bytes.Equal(input, out1) {
			t.Fatalf("modified=false but output differed from input")
		}
	})
}

func FuzzParseToolCallsFromContent(f *testing.F) {
	f.Add(`{"name":"read_file","arguments":{"path":"main.go"}}`)
	f.Add("<tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"a\tb\"}}</tool_call>")
	f.Add("```json\n{\"name\":\"search_replace\",\"arguments\":{\"path\":\"a.go\",\"search\":\"x\n\ty\",\"replace\":\"z\"}}\n```")
	f.Add("```json\n{\"name\":\"search_replace\",\"arguments\":{\"path\":\"README.md\",\"search\":\"```go\\nx\\n```\",\"replace\":\"</tool_call>\"}}\n```")
	f.Add(`{"name":"a","arguments":{}}{"name":"b","arguments":{}}`)
	f.Add("Plain text response with {braces}, {\"name\": string}, and Use ``` delimiters.")
	f.Add("{\"name\":\"read_file\",\"Name\":\"create_file\",\"arguments\":{\"path\":\"a.go\"}}")
	f.Add("{\"name\":\"read_file\",\"arguments\":{\"path\":\"a\x00b\"}}")

	f.Fuzz(func(t *testing.T, content string) {
		const capBytes = 4096
		calls, source, _, err := ParseToolCallsFromContent(content, capBytes)
		if err != nil {
			return
		}
		if len(calls) == 0 {
			if source != ToolCallSourceNone {
				t.Fatalf("zero calls returned with non-none source %q", source)
			}
			return
		}

		// Security invariants for every accepted tool call:
		for _, tc := range calls {
			if strings.TrimSpace(tc.Name) == "" {
				t.Fatalf("accepted tool call with empty name")
			}
			if strings.IndexByte(tc.ID, 0x00) >= 0 {
				t.Fatalf("accepted tool call id containing NUL byte")
			}
			if strings.IndexByte(tc.Name, 0x00) >= 0 {
				t.Fatalf("accepted tool call name containing NUL byte")
			}
			if bytes.IndexByte(tc.Arguments, 0x00) >= 0 {
				t.Fatalf("accepted tool call arguments containing NUL byte")
			}
			if len(tc.Arguments) > capBytes {
				t.Fatalf("accepted tool call arguments exceeding capBytes (%d > %d)", len(tc.Arguments), capBytes)
			}
			trimmed := bytes.TrimSpace(tc.Arguments)
			if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
				t.Fatalf("accepted non-object or invalid JSON arguments: %q", string(tc.Arguments))
			}
		}
	})
}
