package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

const signaturePrefix = "sha256="

// IsValidSignatureHeader reports whether signatureHeader has the expected
// "sha256=<64 hex chars>" syntax without reading or hashing the body (T-11).
func IsValidSignatureHeader(signatureHeader string) bool {
	_, ok := decodeSignatureHeader(signatureHeader)
	return ok
}

// VerifySignature validates GitHub's X-Hub-Signature-256 header against payload
// using constant-time HMAC-SHA256 comparison (FR-01, T-11).
func VerifySignature(secret, signatureHeader string, payload []byte) bool {
	if secret == "" {
		return false
	}
	providedMAC, ok := decodeSignatureHeader(signatureHeader)
	if !ok {
		return false
	}

	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(payload)
	expectedMAC := mac.Sum(nil)

	return hmac.Equal(expectedMAC, providedMAC)
}

func decodeSignatureHeader(signatureHeader string) ([]byte, bool) {
	trimmed := strings.Trim(signatureHeader, " ")
	hexSig, ok := strings.CutPrefix(trimmed, signaturePrefix)
	if !ok || len(hexSig) != sha256.Size*2 {
		return nil, false
	}
	providedMAC, err := hex.DecodeString(hexSig)
	if err != nil {
		return nil, false
	}
	return providedMAC, true
}
