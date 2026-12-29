package agent

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func FuzzRedactAndTruncate(f *testing.F) {
	f.Add("normal log line", 128)
	f.Add("token=ghp_aaaaaaaaaaaaaaaa sk-dddddddddddddddd", 32)
	f.Add("-----"+"BEGIN PRIVATE KEY-----\nAAAAAAAA\n-----"+"END PRIVATE KEY-----", 64)
	f.Add("postgres://user:pass@localhost:5432/db\x00\xff", 40)
	f.Add(strings.Repeat("é", 50), 23)

	// Low-entropy canary secret that must never survive redaction regardless of prefix/suffix/cap.
	const canary = "ghp_zzzzzzzzzzzzzzzz"

	f.Fuzz(func(t *testing.T, raw string, maxBytes int) {
		if maxBytes < 0 {
			maxBytes = 0
		}
		if maxBytes > 4096 {
			maxBytes = 4096
		}

		// Invariant 1: valid UTF-8, no NUL bytes, bounded length, idempotent.
		out := RedactAndTruncate(raw, maxBytes)
		if !utf8.ValidString(out) {
			t.Fatalf("RedactAndTruncate produced invalid UTF-8")
		}
		if strings.IndexByte(out, 0) >= 0 {
			t.Fatalf("RedactAndTruncate left NUL byte")
		}
		if len(out) > maxBytes {
			t.Fatalf("RedactAndTruncate len=%d exceeded maxBytes=%d", len(out), maxBytes)
		}
		if again := RedactAndTruncate(out, maxBytes); again != out {
			t.Fatalf("RedactAndTruncate not idempotent: %q vs %q", out, again)
		}

		// Invariant 2: canary secret never leaks in prefix or tail truncation.
		withCanary := raw + " " + canary + " " + raw
		if got := RedactAndTruncate(withCanary, maxBytes); strings.Contains(got, canary) {
			t.Fatalf("canary leaked in RedactAndTruncate: %q", got)
		}
		if got := RedactAndTruncateTail(withCanary, maxBytes); strings.Contains(got, canary) {
			t.Fatalf("canary leaked in RedactAndTruncateTail: %q", got)
		}
	})
}
