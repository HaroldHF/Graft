package agent

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	redactedPlaceholder = "[REDACTED]"
	truncatedSuffix     = "... [truncated]"
	truncatedHeadPrefix = "[truncated] ...\n"
)

var (
	// pemBlockRe matches complete PEM private key blocks across multiple lines.
	pemBlockRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	// pemUnclosedRe fails closed on truncated/unclosed PEM private key headers.
	pemUnclosedRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*`)
	// githubTokenRe matches GitHub App, OAuth, and fine-grained PAT tokens (FR-10, T-03).
	githubTokenRe = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9_]{8,}|github_pat_[A-Za-z0-9_]{8,})\b`)
	// llmAPIKeyRe matches common OpenAI/Anthropic/provider sk-* keys (FR-10, T-03).
	llmAPIKeyRe = regexp.MustCompile(`\bsk-(?:proj-|ant-|live-|test-)?[A-Za-z0-9_-]{8,}\b`)
	// authSchemeRe matches HTTP Bearer and Basic authorization credentials.
	authSchemeRe = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`)
	// urlCredRe matches credentials embedded in URLs or DSNs (scheme://user:pass@host).
	urlCredRe = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s:@]+:[^/\s@]+@)`)
)

// SanitizeUTF8 removes NUL bytes and replaces invalid UTF-8 sequences so text
// can be safely persisted in PostgreSQL JSONB/TEXT or posted to GitHub APIs.
func SanitizeUTF8(s string) string {
	if s == "" {
		return ""
	}
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", "")
	}
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\uFFFD")
	}
	return s
}

// RedactSecrets scrubs common credential patterns (GitHub tokens, sk-* API keys,
// HTTP Bearer/Basic tokens, URL/DSN credentials, and PEM private keys) in a
// fail-closed, idempotent pass (FR-10, T-03).
func RedactSecrets(s string) string {
	clean := SanitizeUTF8(s)
	if clean == "" {
		return ""
	}
	clean = pemBlockRe.ReplaceAllString(clean, redactedPlaceholder)
	clean = pemUnclosedRe.ReplaceAllString(clean, redactedPlaceholder)
	clean = githubTokenRe.ReplaceAllString(clean, redactedPlaceholder)
	clean = llmAPIKeyRe.ReplaceAllString(clean, redactedPlaceholder)
	clean = authSchemeRe.ReplaceAllString(clean, "$1 "+redactedPlaceholder)
	clean = urlCredRe.ReplaceAllString(clean, "${1}"+redactedPlaceholder+"@")
	return clean
}

// TruncateBytes truncates s to at most maxBytes without splitting multi-byte
// UTF-8 runes, appending a truncation marker when bytes are dropped.
func TruncateBytes(s string, maxBytes int) string {
	clean := SanitizeUTF8(s)
	if maxBytes <= 0 {
		return ""
	}
	if len(clean) <= maxBytes {
		return clean
	}
	if maxBytes <= len(truncatedSuffix) {
		return trimUTF8Prefix(clean, maxBytes)
	}
	budget := maxBytes - len(truncatedSuffix)
	return trimUTF8Prefix(clean, budget) + truncatedSuffix
}

// RedactAndTruncate redacts credentials before truncating to maxBytes (preventing
// partial secret survival across truncation boundaries) and guarantees valid UTF-8.
func RedactAndTruncate(s string, maxBytes int) string {
	redacted := RedactSecrets(s)
	truncated := TruncateBytes(redacted, maxBytes)
	return RedactSecrets(truncated)
}

// RedactAndTruncateTail redacts credentials and retains the tail of s (useful for
// test runner stdout/stderr where assertion failures appear at the end).
func RedactAndTruncateTail(s string, maxBytes int) string {
	redacted := RedactSecrets(s)
	if maxBytes <= 0 {
		return ""
	}
	if len(redacted) <= maxBytes {
		return redacted
	}
	if maxBytes <= len(truncatedHeadPrefix) {
		return trimUTF8Suffix(redacted, maxBytes)
	}
	budget := maxBytes - len(truncatedHeadPrefix)
	return truncatedHeadPrefix + trimUTF8Suffix(redacted, budget)
}

func trimUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

func trimUTF8Suffix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}
