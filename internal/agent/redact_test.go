package agent

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRedactSecrets(t *testing.T) {
	t.Parallel()

	// Low-entropy dummy secret patterns (gitleaks-safe) covering all FR-10/T-03 families.
	cases := []struct {
		name      string
		input     string
		forbidden []string
		wantSub   string
	}{
		{
			name:      "github personal and installation tokens",
			input:     "token1=ghp_aaaaaaaaaaaaaaaa token2=ghs_bbbbbbbbbbbbbbbb pat=github_pat_cccccccccccccccc",
			forbidden: []string{"ghp_aaaaaaaaaaaaaaaa", "ghs_bbbbbbbbbbbbbbbb", "github_pat_cccccccccccccccc"},
			wantSub:   "token1=[REDACTED] token2=[REDACTED] pat=[REDACTED]",
		},
		{
			name:      "llm sk api keys",
			input:     "openai=sk-dddddddddddddddd proj=sk-proj-eeeeeeeeeeeeeeee ant=sk-ant-ffffffffffffffff",
			forbidden: []string{"sk-dddddddddddddddd", "sk-proj-eeeeeeeeeeeeeeee", "sk-ant-ffffffffffffffff"},
			wantSub:   "openai=[REDACTED] proj=[REDACTED] ant=[REDACTED]",
		},
		{
			name:      "bearer and basic headers",
			input:     "Authorization: Bearer gggggggggggggggg\nAuthorization: Basic hhhhhhhhhhhhhhhh",
			forbidden: []string{"gggggggggggggggg", "hhhhhhhhhhhhhhhh"},
			wantSub:   "Bearer [REDACTED]",
		},
		{
			name:      "pem private key block",
			input:     "before\n" + "-----" + "BEGIN RSA PRIVATE KEY-----\nAAAAAAAAAAAA\nBBBBBBBBBBBB\n-----" + "END RSA PRIVATE KEY-----\nafter",
			forbidden: []string{"BEGIN RSA PRIVATE KEY", "AAAAAAAAAAAA", "BBBBBBBBBBBB"},
			wantSub:   "before\n[REDACTED]\nafter",
		},
		{
			name:      "unclosed truncated pem private key fails closed",
			input:     "leak: " + "-----" + "BEGIN PRIVATE KEY-----\nAAAAAAAAAAAA",
			forbidden: []string{"BEGIN PRIVATE KEY", "AAAAAAAAAAAA"},
			wantSub:   "leak: [REDACTED]",
		},
		{
			name:      "dsn url credentials",
			input:     "connect postgres://admin:secretpass@db.internal:5432/graft",
			forbidden: []string{"admin:secretpass"},
			wantSub:   "postgres://[REDACTED]@db.internal:5432/graft",
		},
		{
			name:      "nul bytes and invalid utf8 sanitized",
			input:     "ok\x00bad\xffend",
			forbidden: []string{"\x00"},
			wantSub:   "okbad",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := RedactSecrets(tc.input)
			if !utf8.ValidString(got) {
				t.Fatalf("RedactSecrets output is not valid UTF-8: %q", got)
			}
			for _, f := range tc.forbidden {
				if strings.Contains(got, f) {
					t.Errorf("RedactSecrets(%q) leaked %q in %q", tc.input, f, got)
				}
			}
			if !strings.Contains(got, tc.wantSub) {
				t.Errorf("RedactSecrets(%q) = %q, want substring %q", tc.input, got, tc.wantSub)
			}
			// Idempotence check.
			if again := RedactSecrets(got); again != got {
				t.Errorf("RedactSecrets not idempotent:\nfirst:  %q\nsecond: %q", got, again)
			}
		})
	}
}

func TestRedactAndTruncateBoundaries(t *testing.T) {
	t.Parallel()

	// Secret placed right across the truncation cut must be fully scrubbed before truncation.
	input := strings.Repeat("x", 30) + " ghp_aaaaaaaaaaaaaaaa " + strings.Repeat("y", 30)
	got := RedactAndTruncate(input, 45)
	if len(got) > 45 {
		t.Fatalf("len(got) = %d, want <= 45", len(got))
	}
	if strings.Contains(got, "ghp_") || strings.Contains(got, "aaaa") {
		t.Fatalf("secret survived across truncation boundary: %q", got)
	}
	if !strings.HasSuffix(got, truncatedSuffix) {
		t.Fatalf("expected truncated suffix in %q", got)
	}

	// Multi-byte UTF-8 rune boundary safety.
	utf8Input := strings.Repeat("é", 30) // 60 bytes
	trunc := TruncateBytes(utf8Input, 25)
	if len(trunc) > 25 {
		t.Fatalf("len(trunc) = %d, want <= 25", len(trunc))
	}
	if !utf8.ValidString(trunc) {
		t.Fatalf("TruncateBytes split UTF-8 rune: %q", trunc)
	}

	// Tail truncation preserves failure lines at the end while redacting secrets.
	tailInput := "prefix ghs_bbbbbbbbbbbbbbbb\n" + strings.Repeat("x", 100) + "\nFAIL: TestAdd expected 4 got 5"
	tail := RedactAndTruncateTail(tailInput, 64)
	if len(tail) > 64 {
		t.Fatalf("len(tail) = %d, want <= 64", len(tail))
	}
	if !strings.Contains(tail, "FAIL: TestAdd expected 4 got 5") {
		t.Fatalf("tail truncation dropped failure line: %q", tail)
	}
	if strings.Contains(tail, "ghs_") {
		t.Fatalf("tail truncation leaked secret: %q", tail)
	}
}
