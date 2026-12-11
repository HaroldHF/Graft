package githubauth

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/HaroldHF/Graft/internal/config"
)

const (
	maxPrivateKeyBytes = 64 * 1024
	minRSAKeyBits      = 2048
	jwtBackdateSeconds = 60
	jwtExpirySeconds   = 540
)

type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
}

type jwtClaims struct {
	Iss string `json:"iss"`
	Iat int64  `json:"iat"`
	Exp int64  `json:"exp"`
}

// New constructs a Manager by reading and validating the GitHub App RSA private
// key from cfg.PrivateKeyPath once at startup. The temporary PEM buffer is
// cleared in memory before returning.
func New(cfg config.GitHubAppConfig, opts ...Option) (*Manager, error) {
	if cfg.AppID <= 0 {
		return nil, fmt.Errorf("%w: app_id must be > 0", ErrInvalidInput)
	}

	keyPath := strings.TrimSpace(cfg.PrivateKeyPath)
	if keyPath == "" {
		return nil, fmt.Errorf("%w: private key path is required", ErrInvalidInput)
	}
	if hasASCIIControlChar(cfg.PrivateKeyPath) {
		return nil, fmt.Errorf("%w: private key path must not contain control characters", ErrInvalidInput)
	}

	pemBytes, err := readPrivateKeyFile(keyPath)
	if err != nil {
		return nil, err
	}
	defer clear(pemBytes)

	return NewFromPEM(cfg.AppID, pemBytes, opts...)
}

// NewFromPEM constructs a Manager directly from a PEM-encoded PKCS#1 or PKCS#8
// RSA private key (>= 2048 bits).
func NewFromPEM(appID int64, pemBytes []byte, opts ...Option) (*Manager, error) {
	if appID <= 0 {
		return nil, fmt.Errorf("%w: app_id must be > 0", ErrInvalidInput)
	}

	resolved, err := resolveOptions(opts)
	if err != nil {
		return nil, err
	}

	privateKey, err := parseRSAPrivateKeyPEM(pemBytes)
	if err != nil {
		return nil, err
	}

	return &Manager{
		appID:           appID,
		privateKey:      privateKey,
		baseURL:         resolved.baseURL,
		httpClient:      resolved.httpClient,
		clock:           resolved.clock,
		refreshMargin:   resolved.refreshMargin,
		exchangeTimeout: resolved.exchangeTimeout,
		logger:          resolved.logger,
		cache:           make(map[int64]cachedToken),
		generation:      make(map[int64]uint64),
		activeFlights:   make(map[int64]*exchangeFlight),
	}, nil
}

func readPrivateKeyFile(path string) ([]byte, error) {
	cleaned := filepath.Clean(path)

	info, err := os.Stat(cleaned)
	if err != nil {
		return nil, fmt.Errorf("%w: stat private key file: %w", ErrInvalidPrivateKey, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: private key path must reference a regular file", ErrInvalidPrivateKey)
	}
	if info.Size() > maxPrivateKeyBytes {
		return nil, fmt.Errorf("%w: private key file exceeds maximum size of %d bytes", ErrInvalidPrivateKey, maxPrivateKeyBytes)
	}

	f, err := os.Open(cleaned)
	if err != nil {
		return nil, fmt.Errorf("%w: open private key file: %w", ErrInvalidPrivateKey, err)
	}
	defer func() {
		_ = f.Close()
	}()

	fdInfo, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("%w: stat opened private key file: %w", ErrInvalidPrivateKey, err)
	}
	if !fdInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: private key path must reference a regular file", ErrInvalidPrivateKey)
	}
	if fdInfo.Size() < 0 {
		return nil, fmt.Errorf("%w: invalid private key file size", ErrInvalidPrivateKey)
	}
	if fdInfo.Size() > maxPrivateKeyBytes {
		return nil, fmt.Errorf("%w: private key file exceeds maximum size of %d bytes", ErrInvalidPrivateKey, maxPrivateKeyBytes)
	}

	bufCap := int(fdInfo.Size()) + 1
	if bufCap < 1 {
		bufCap = 1
	}
	if bufCap > maxPrivateKeyBytes+1 {
		bufCap = maxPrivateKeyBytes + 1
	}

	buf := make([]byte, bufCap)
	total := 0
	for total < len(buf) {
		n, readErr := f.Read(buf[total:])
		total += n
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			clear(buf)
			return nil, fmt.Errorf("%w: read private key file: %w", ErrInvalidPrivateKey, readErr)
		}
	}
	if total > maxPrivateKeyBytes {
		clear(buf)
		return nil, fmt.Errorf("%w: private key file exceeds maximum size of %d bytes", ErrInvalidPrivateKey, maxPrivateKeyBytes)
	}
	if total == len(buf) {
		clear(buf)
		return nil, fmt.Errorf("%w: private key file changed size while reading", ErrInvalidPrivateKey)
	}

	return buf[:total], nil
}

func parseRSAPrivateKeyPEM(pemBytes []byte) (*rsa.PrivateKey, error) {
	if len(pemBytes) == 0 {
		return nil, fmt.Errorf("%w: PEM input is empty", ErrInvalidPrivateKey)
	}
	if len(pemBytes) > maxPrivateKeyBytes {
		return nil, fmt.Errorf("%w: private key PEM exceeds maximum size of %d bytes", ErrInvalidPrivateKey, maxPrivateKeyBytes)
	}

	trimmed := bytes.TrimSpace(pemBytes)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: PEM input is empty", ErrInvalidPrivateKey)
	}
	if !bytes.HasPrefix(trimmed, []byte("-----BEGIN ")) {
		return nil, fmt.Errorf("%w: unexpected non-PEM preamble", ErrInvalidPrivateKey)
	}

	block, rest := pem.Decode(trimmed)
	if block == nil {
		return nil, fmt.Errorf("%w: no PEM block found", ErrInvalidPrivateKey)
	}
	defer clear(block.Bytes)

	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, fmt.Errorf("%w: unexpected trailing data or multiple PEM blocks", ErrInvalidPrivateKey)
	}

	if isEncryptedPEMBlock(block) {
		return nil, fmt.Errorf("%w: encrypted PEM private keys are not supported", ErrInvalidPrivateKey)
	}

	var key *rsa.PrivateKey
	switch block.Type {
	case "RSA PRIVATE KEY":
		parsed, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: failed to parse PKCS#1 RSA private key", ErrInvalidPrivateKey)
		}
		key = parsed
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: failed to parse PKCS#8 private key", ErrInvalidPrivateKey)
		}
		rsaKey, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("%w: PKCS#8 private key must be RSA", ErrInvalidPrivateKey)
		}
		key = rsaKey
	default:
		return nil, fmt.Errorf("%w: unsupported PEM block type", ErrInvalidPrivateKey)
	}

	if key == nil || key.N == nil || key.N.BitLen() < minRSAKeyBits {
		return nil, fmt.Errorf("%w: RSA key size must be at least %d bits", ErrInvalidPrivateKey, minRSAKeyBits)
	}
	if err := key.Validate(); err != nil {
		return nil, fmt.Errorf("%w: RSA key validation failed", ErrInvalidPrivateKey)
	}

	return key, nil
}

func isEncryptedPEMBlock(block *pem.Block) bool {
	if strings.Contains(strings.ToUpper(block.Type), "ENCRYPTED") {
		return true
	}
	for k, v := range block.Headers {
		switch strings.ToLower(k) {
		case "dek-info":
			return true
		case "proc-type":
			if strings.Contains(strings.ToUpper(v), "ENCRYPTED") {
				return true
			}
		}
	}
	return false
}

// mintJWT signs a GitHub App RS256 JWT assertion using a single UTC timestamp
// snapshot: iat = now - 60s (clock-skew backdating) and exp = now + 540s
// (exact 600s lifetime).
func (m *Manager) mintJWT(now time.Time) (string, error) {
	headerJSON, err := json.Marshal(jwtHeader{
		Alg: "RS256",
		Typ: "JWT",
	})
	if err != nil {
		return "", newExchangeErr("encode JWT header")
	}

	nowUnix := now.UTC().Unix()
	claimsJSON, err := json.Marshal(jwtClaims{
		Iss: strconv.FormatInt(m.appID, 10),
		Iat: nowUnix - jwtBackdateSeconds,
		Exp: nowUnix + jwtExpirySeconds,
	})
	if err != nil {
		return "", newExchangeErr("encode JWT claims")
	}

	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) +
		"." +
		base64.RawURLEncoding.EncodeToString(claimsJSON)

	digest := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, m.privateKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", newExchangeErr("sign App JWT")
	}

	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}
