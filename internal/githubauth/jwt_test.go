package githubauth

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/HaroldHF/Graft/internal/config"
)

func generateTestRSAKey(t *testing.T, bits int) (*rsa.PrivateKey, []byte, []byte) {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatalf("generate %d-bit RSA key: %v", bits, err)
	}

	pkcs1PEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})

	pkcs8DER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal PKCS#8 private key: %v", err)
	}
	pkcs8PEM := pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: pkcs8DER,
	})

	return key, pkcs1PEM, pkcs8PEM
}

func generateTestECDSAPKCS8PEM(t *testing.T) []byte {
	t.Helper()

	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ECDSA key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(ecKey)
	if err != nil {
		t.Fatalf("marshal ECDSA PKCS#8 key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: der,
	})
}

func TestNewFromPEM(t *testing.T) {
	t.Parallel()

	_, pkcs1PEM, pkcs8PEM := generateTestRSAKey(t, 2048)
	_, weakPKCS1PEM, _ := generateTestRSAKey(t, 1024)
	ecdsaPKCS8PEM := generateTestECDSAPKCS8PEM(t)

	legacyEncryptedPEM := pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY",
		Headers: map[string]string{
			"Proc-Type": "4,ENCRYPTED",
			"DEK-Info":  "AES-128-CBC,0123456789ABCDEF0123456789ABCDEF",
		},
		Bytes: []byte("dummy-encrypted-payload-0001"),
	})

	pkcs8EncryptedPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "ENCRYPTED PRIVATE KEY",
		Bytes: []byte("dummy-encrypted-payload-0002"),
	})

	publicKeyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "PUBLIC KEY",
		Bytes: []byte("dummy-public-key-bytes"),
	})

	malformedPKCS1PEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: []byte("test-secret-marker-pkcs1-0001"),
	})

	malformedPKCS8PEM := pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: []byte("test-secret-marker-pkcs8-0002"),
	})

	preamblePEM := append([]byte("preamble-secret-0004\n"), pkcs1PEM...)
	trailingGarbagePEM := append(append([]byte(nil), pkcs1PEM...), []byte("\ntrailing-secret-0005\n")...)
	concatenatedPEM := append(append([]byte(nil), pkcs1PEM...), pkcs8PEM...)
	truncatedBeginPEM := []byte("-----BEGIN RSA PRIVATE KEY-----\ntruncated-without-end-marker")

	oversizedPEM := append(bytes.Repeat([]byte("A"), maxPrivateKeyBytes+1), '\n')

	tests := []struct {
		name          string
		appID         int64
		pemBytes      []byte
		wantErrTarget error
		wantErrSubstr string
		forbidSubstr  string
	}{
		{
			name:     "valid PKCS#1 2048-bit RSA key",
			appID:    12345,
			pemBytes: pkcs1PEM,
		},
		{
			name:     "valid PKCS#8 2048-bit RSA key",
			appID:    12345,
			pemBytes: pkcs8PEM,
		},
		{
			name:          "zero app_id rejected",
			appID:         0,
			pemBytes:      pkcs1PEM,
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "app_id must be > 0",
		},
		{
			name:          "negative app_id rejected",
			appID:         -7,
			pemBytes:      pkcs1PEM,
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "app_id must be > 0",
		},
		{
			name:          "empty PEM rejected",
			appID:         12345,
			pemBytes:      nil,
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "PEM input is empty",
		},
		{
			name:          "whitespace-only PEM rejected",
			appID:         12345,
			pemBytes:      []byte("   \n\t  "),
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "PEM input is empty",
		},
		{
			name:          "oversized PEM rejected",
			appID:         12345,
			pemBytes:      oversizedPEM,
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "exceeds maximum size",
		},
		{
			name:          "non-PEM garbage rejected without leaking content",
			appID:         12345,
			pemBytes:      []byte("not-a-pem-test-secret-0003"),
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "unexpected non-PEM preamble",
			forbidSubstr:  "test-secret-0003",
		},
		{
			name:          "non-PEM preamble before valid block rejected",
			appID:         12345,
			pemBytes:      preamblePEM,
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "unexpected non-PEM preamble",
			forbidSubstr:  "preamble-secret-0004",
		},
		{
			name:          "truncated BEGIN header with no PEM block rejected",
			appID:         12345,
			pemBytes:      truncatedBeginPEM,
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "no PEM block found",
		},
		{
			name:          "trailing garbage after valid PEM block rejected",
			appID:         12345,
			pemBytes:      trailingGarbagePEM,
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "unexpected trailing data or multiple PEM blocks",
			forbidSubstr:  "trailing-secret-0005",
		},
		{
			name:          "concatenated PEM blocks rejected",
			appID:         12345,
			pemBytes:      concatenatedPEM,
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "unexpected trailing data or multiple PEM blocks",
		},
		{
			name:          "legacy encrypted PEM rejected",
			appID:         12345,
			pemBytes:      legacyEncryptedPEM,
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "encrypted PEM private keys are not supported",
			forbidSubstr:  "dummy-encrypted-payload-0001",
		},
		{
			name:          "PKCS#8 encrypted PEM rejected",
			appID:         12345,
			pemBytes:      pkcs8EncryptedPEM,
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "encrypted PEM private keys are not supported",
			forbidSubstr:  "dummy-encrypted-payload-0002",
		},
		{
			name:          "unsupported PEM block type rejected",
			appID:         12345,
			pemBytes:      publicKeyPEM,
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "unsupported PEM block type",
		},
		{
			name:          "malformed PKCS#1 DER rejected without leaking payload",
			appID:         12345,
			pemBytes:      malformedPKCS1PEM,
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "failed to parse PKCS#1 RSA private key",
			forbidSubstr:  "test-secret-marker-pkcs1-0001",
		},
		{
			name:          "malformed PKCS#8 DER rejected without leaking payload",
			appID:         12345,
			pemBytes:      malformedPKCS8PEM,
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "failed to parse PKCS#8 private key",
			forbidSubstr:  "test-secret-marker-pkcs8-0002",
		},
		{
			name:          "non-RSA PKCS#8 ECDSA key rejected",
			appID:         12345,
			pemBytes:      ecdsaPKCS8PEM,
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "PKCS#8 private key must be RSA",
		},
		{
			name:          "1024-bit RSA key rejected",
			appID:         12345,
			pemBytes:      weakPKCS1PEM,
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "RSA key size must be at least 2048 bits",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mgr, err := NewFromPEM(tc.appID, tc.pemBytes)
			if tc.wantErrTarget != nil {
				if err == nil {
					t.Fatalf("expected error wrapping %v, got nil", tc.wantErrTarget)
				}
				if !errors.Is(err, tc.wantErrTarget) {
					t.Fatalf("expected errors.Is(%v, %v) = true", err, tc.wantErrTarget)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("expected error %q to contain %q", err.Error(), tc.wantErrSubstr)
				}
				if tc.forbidSubstr != "" && strings.Contains(err.Error(), tc.forbidSubstr) {
					t.Fatalf("error leaked sensitive content %q: %q", tc.forbidSubstr, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if mgr == nil {
				t.Fatal("expected non-nil Manager")
			}
		})
	}
}

func TestNew_FromFile(t *testing.T) {
	t.Parallel()

	_, pkcs1PEM, pkcs8PEM := generateTestRSAKey(t, 2048)

	tmpDir := t.TempDir()
	pkcs1Path := filepath.Join(tmpDir, "app-pkcs1.pem")
	if err := os.WriteFile(pkcs1Path, pkcs1PEM, 0o600); err != nil {
		t.Fatalf("write PKCS#1 test file: %v", err)
	}

	pkcs8Path := filepath.Join(tmpDir, "app-pkcs8.pem")
	if err := os.WriteFile(pkcs8Path, pkcs8PEM, 0o600); err != nil {
		t.Fatalf("write PKCS#8 test file: %v", err)
	}

	oversizedPath := filepath.Join(tmpDir, "oversized.pem")
	if err := os.WriteFile(oversizedPath, bytes.Repeat([]byte("A"), maxPrivateKeyBytes+1), 0o600); err != nil {
		t.Fatalf("write oversized test file: %v", err)
	}

	tests := []struct {
		name          string
		cfg           config.GitHubAppConfig
		wantErrTarget error
		wantErrSubstr string
	}{
		{
			name: "valid PKCS#1 file",
			cfg:  config.GitHubAppConfig{AppID: 1001, PrivateKeyPath: pkcs1Path},
		},
		{
			name: "valid PKCS#8 file",
			cfg:  config.GitHubAppConfig{AppID: 1002, PrivateKeyPath: pkcs8Path},
		},
		{
			name:          "invalid app_id",
			cfg:           config.GitHubAppConfig{AppID: 0, PrivateKeyPath: pkcs1Path},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "app_id must be > 0",
		},
		{
			name:          "empty private key path",
			cfg:           config.GitHubAppConfig{AppID: 1001, PrivateKeyPath: "   "},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "private key path is required",
		},
		{
			name:          "control character in private key path",
			cfg:           config.GitHubAppConfig{AppID: 1001, PrivateKeyPath: "key\n.pem"},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "control characters",
		},
		{
			name:          "missing file",
			cfg:           config.GitHubAppConfig{AppID: 1001, PrivateKeyPath: filepath.Join(tmpDir, "missing.pem")},
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "stat private key file",
		},
		{
			name:          "directory rejected as non-regular file",
			cfg:           config.GitHubAppConfig{AppID: 1001, PrivateKeyPath: tmpDir},
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "regular file",
		},
		{
			name:          "file exceeding 64 KiB rejected",
			cfg:           config.GitHubAppConfig{AppID: 1001, PrivateKeyPath: oversizedPath},
			wantErrTarget: ErrInvalidPrivateKey,
			wantErrSubstr: "exceeds maximum size",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mgr, err := New(tc.cfg)
			if tc.wantErrTarget != nil {
				if err == nil {
					t.Fatalf("expected error wrapping %v, got nil", tc.wantErrTarget)
				}
				if !errors.Is(err, tc.wantErrTarget) {
					t.Fatalf("expected errors.Is(%v, %v) = true", err, tc.wantErrTarget)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("expected error %q to contain %q", err.Error(), tc.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if mgr == nil {
				t.Fatal("expected non-nil Manager")
			}
		})
	}
}

func TestMintJWT_RS256SignatureAndClaims(t *testing.T) {
	t.Parallel()

	key, pkcs1PEM, _ := generateTestRSAKey(t, 2048)
	otherKey, _, _ := generateTestRSAKey(t, 2048)

	const appID int64 = 987654
	mgr, err := NewFromPEM(appID, pkcs1PEM)
	if err != nil {
		t.Fatalf("NewFromPEM: %v", err)
	}

	// Use a non-UTC zone to confirm UTC normalization from a single snapshot.
	loc := time.FixedZone("UTC-6", -6*3600)
	now := time.Date(2026, 12, 11, 10, 30, 45, 500_000_000, loc)

	tokenStr, err := mgr.mintJWT(now)
	if err != nil {
		t.Fatalf("mintJWT: %v", err)
	}

	parts := strings.Split(tokenStr, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWT segments, got %d", len(parts))
	}
	for i, part := range parts {
		if strings.Contains(part, "=") {
			t.Fatalf("JWT segment %d must use unpadded base64url encoding", i)
		}
	}

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode JWT header: %v", err)
	}
	var hdr jwtHeader
	if err := json.Unmarshal(headerBytes, &hdr); err != nil {
		t.Fatalf("unmarshal JWT header: %v", err)
	}
	if hdr.Alg != "RS256" || hdr.Typ != "JWT" {
		t.Fatalf("unexpected JWT header: %+v", hdr)
	}

	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode JWT claims: %v", err)
	}
	var claims jwtClaims
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		t.Fatalf("unmarshal JWT claims: %v", err)
	}

	expectedNowUnix := now.UTC().Unix()
	if claims.Iss != strconv.FormatInt(appID, 10) {
		t.Fatalf("expected iss=%q, got %q", strconv.FormatInt(appID, 10), claims.Iss)
	}
	if claims.Iat != expectedNowUnix-60 {
		t.Fatalf("expected iat=%d (now-60s), got %d", expectedNowUnix-60, claims.Iat)
	}
	if claims.Exp != expectedNowUnix+540 {
		t.Fatalf("expected exp=%d (now+540s), got %d", expectedNowUnix+540, claims.Exp)
	}
	if claims.Exp-claims.Iat != 600 {
		t.Fatalf("expected exact 600s JWT lifetime, got %d", claims.Exp-claims.Iat)
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode JWT signature: %v", err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sigBytes); err != nil {
		t.Fatalf("RS256 signature verification failed: %v", err)
	}
	if err := rsa.VerifyPKCS1v15(&otherKey.PublicKey, crypto.SHA256, digest[:], sigBytes); err == nil {
		t.Fatal("expected signature verification to fail with mismatched public key")
	}
}
