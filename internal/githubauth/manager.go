package githubauth

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/HaroldHF/Graft/internal/config"
	"golang.org/x/sync/singleflight"
)

const (
	// DefaultBaseURL is the default GitHub REST API base URL.
	DefaultBaseURL = "https://api.github.com"
	// DefaultRefreshMargin triggers proactive token refresh when remaining TTL drops below 5 minutes (ADR-005).
	DefaultRefreshMargin = 5 * time.Minute
	// MaxRefreshMargin caps proactive refresh margin strictly below GitHub's 1-hour token lifetime.
	MaxRefreshMargin = 55 * time.Minute
	// DefaultExchangeTimeout bounds upstream GitHub token-exchange HTTP requests.
	DefaultExchangeTimeout = 15 * time.Second
	// MaxExchangeTimeout caps per-exchange HTTP timeouts and prevents duration overflow.
	MaxExchangeTimeout = 5 * time.Minute

	githubAcceptHeader   = "application/vnd.github+json"
	githubAPIVersion     = "2022-11-28"
	githubUserAgent      = "graft-worker"
	maxResponseBodyBytes = 64 * 1024
	maxTCPPort           = 65535
)

// Option customizes a Manager instance.
type Option func(*managerOptions)

type managerOptions struct {
	baseURL            string
	baseURLSet         bool
	httpClient         *http.Client
	httpClientSet      bool
	clock              func() time.Time
	clockSet           bool
	refreshMargin      time.Duration
	refreshMarginSet   bool
	exchangeTimeout    time.Duration
	exchangeTimeoutSet bool
	logger             *slog.Logger
}

// WithBaseURL overrides the default GitHub REST API base URL (https://api.github.com).
func WithBaseURL(rawURL string) Option {
	return func(o *managerOptions) {
		o.baseURL = rawURL
		o.baseURLSet = true
	}
}

// WithHTTPClient configures the HTTP client used for token exchanges. A shallow
// copy is taken and its CheckRedirect hook is unconditionally hardened to block
// redirects so Authorization headers can never leak across hops.
func WithHTTPClient(client *http.Client) Option {
	return func(o *managerOptions) {
		o.httpClient = client
		o.httpClientSet = true
	}
}

// WithClock overrides the clock used for JWT minting and token TTL checks.
func WithClock(clock func() time.Time) Option {
	return func(o *managerOptions) {
		o.clock = clock
		o.clockSet = true
	}
}

// WithRefreshMargin sets the proactive refresh threshold (default 5m; must be > 0).
func WithRefreshMargin(margin time.Duration) Option {
	return func(o *managerOptions) {
		o.refreshMargin = margin
		o.refreshMarginSet = true
	}
}

// WithExchangeTimeout sets the per-exchange HTTP timeout (default 15s; must be > 0).
func WithExchangeTimeout(timeout time.Duration) Option {
	return func(o *managerOptions) {
		o.exchangeTimeout = timeout
		o.exchangeTimeoutSet = true
	}
}

// WithLogger configures the structured logger used for non-sensitive operational events.
func WithLogger(logger *slog.Logger) Option {
	return func(o *managerOptions) {
		o.logger = logger
	}
}

type resolvedOptions struct {
	baseURL         string
	httpClient      *http.Client
	clock           func() time.Time
	refreshMargin   time.Duration
	exchangeTimeout time.Duration
	logger          *slog.Logger
}

func resolveOptions(opts []Option) (resolvedOptions, error) {
	cfg := managerOptions{
		baseURL:         DefaultBaseURL,
		clock:           time.Now,
		refreshMargin:   DefaultRefreshMargin,
		exchangeTimeout: DefaultExchangeTimeout,
		logger:          slog.New(slog.DiscardHandler),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	baseURL, err := validateBaseURL(cfg.baseURL)
	if err != nil {
		return resolvedOptions{}, err
	}

	var client *http.Client
	if cfg.httpClientSet {
		if cfg.httpClient == nil {
			return resolvedOptions{}, fmt.Errorf("%w: http client must not be nil", ErrInvalidInput)
		}
		copied := *cfg.httpClient
		copied.CheckRedirect = blockRedirects
		client = &copied
	} else {
		client = &http.Client{
			CheckRedirect: blockRedirects,
		}
	}

	if cfg.clockSet && cfg.clock == nil {
		return resolvedOptions{}, fmt.Errorf("%w: clock function must not be nil", ErrInvalidInput)
	}
	if cfg.refreshMargin <= 0 || cfg.refreshMargin > MaxRefreshMargin {
		return resolvedOptions{}, fmt.Errorf("%w: refresh margin must be > 0 and <= %s", ErrInvalidInput, MaxRefreshMargin)
	}
	if cfg.exchangeTimeout <= 0 || cfg.exchangeTimeout > MaxExchangeTimeout {
		return resolvedOptions{}, fmt.Errorf("%w: exchange timeout must be > 0 and <= %s", ErrInvalidInput, MaxExchangeTimeout)
	}

	logger := cfg.logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	return resolvedOptions{
		baseURL:         baseURL,
		httpClient:      client,
		clock:           cfg.clock,
		refreshMargin:   cfg.refreshMargin,
		exchangeTimeout: cfg.exchangeTimeout,
		logger:          logger,
	}, nil
}

func blockRedirects(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

func validateBaseURL(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("%w: base URL is required", ErrInvalidInput)
	}
	if hasInvalidURLByte(raw) {
		return "", fmt.Errorf("%w: base URL must not contain whitespace, control, or non-ASCII characters", ErrInvalidInput)
	}
	if strings.Contains(raw, "#") {
		return "", fmt.Errorf("%w: base URL must not contain a fragment", ErrInvalidInput)
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%w: base URL must be a valid HTTP/HTTPS URL", ErrInvalidInput)
	}

	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Opaque != "" || u.Hostname() == "" {
		return "", fmt.Errorf("%w: base URL must use http:// or https:// scheme with a non-empty host", ErrInvalidInput)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: base URL must not contain userinfo", ErrInvalidInput)
	}
	if u.Fragment != "" {
		return "", fmt.Errorf("%w: base URL must not contain a fragment", ErrInvalidInput)
	}
	if u.RawQuery != "" || u.ForceQuery {
		return "", fmt.Errorf("%w: base URL must not contain query parameters", ErrInvalidInput)
	}
	if strings.Contains(u.Host, "@") || strings.Contains(u.Path, "@") {
		return "", fmt.Errorf("%w: base URL must not contain '@'", ErrInvalidInput)
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: base URL path must not contain dot segments", ErrInvalidInput)
		}
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", fmt.Errorf("%w: base URL has empty port", ErrInvalidInput)
	}
	if portRaw := u.Port(); portRaw != "" {
		port, err := strconv.Atoi(portRaw)
		if err != nil || port < 1 || port > maxTCPPort {
			return "", fmt.Errorf("%w: base URL port must be an integer between 1 and %d", ErrInvalidInput, maxTCPPort)
		}
	}

	return strings.TrimRight(u.String(), "/"), nil
}

type cachedToken struct {
	token     config.Secret
	expiresAt time.Time
}

type exchangeFlight struct {
	id      uint64
	gen     uint64
	sfKey   string
	ctx     context.Context
	cancel  context.CancelFunc
	waiters int
}

type exchangedToken struct {
	token     string
	expiresAt time.Time
}

type accessTokenResponse struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}

// Manager implements TokenManager with an in-memory per-installation cache,
// proactive TTL refresh, singleflight coalescing, and ref-counted upstream
// cancellation.
type Manager struct {
	appID           int64
	privateKey      *rsa.PrivateKey
	baseURL         string
	httpClient      *http.Client
	clock           func() time.Time
	refreshMargin   time.Duration
	exchangeTimeout time.Duration
	logger          *slog.Logger

	mu            sync.RWMutex
	cache         map[int64]cachedToken
	generation    map[int64]uint64
	activeFlights map[int64]*exchangeFlight
	nextFlightID  uint64

	sf singleflight.Group
}

// Token returns a valid Installation Access Token for installationID.
func (m *Manager) Token(ctx context.Context, installationID int64) (string, error) {
	if m == nil {
		return "", fmt.Errorf("%w: nil token manager", ErrInvalidInput)
	}
	if ctx == nil {
		return "", fmt.Errorf("%w: context is required", ErrInvalidInput)
	}
	if installationID <= 0 {
		return "", fmt.Errorf("%w: installation_id must be > 0", ErrInvalidInput)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	now := m.clock()
	m.mu.RLock()
	if entry, ok := m.cache[installationID]; ok && entry.expiresAt.Sub(now) >= m.refreshMargin {
		tok := entry.token.Value()
		m.mu.RUnlock()
		return tok, nil
	}
	m.mu.RUnlock()

	now = m.clock()
	m.mu.Lock()
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return "", err
	}
	if entry, ok := m.cache[installationID]; ok && entry.expiresAt.Sub(now) >= m.refreshMargin {
		tok := entry.token.Value()
		m.mu.Unlock()
		return tok, nil
	}

	flight := m.activeFlights[installationID]
	if flight == nil || flight.ctx.Err() != nil {
		if flight != nil {
			m.sf.Forget(flight.sfKey)
		}
		m.nextFlightID++
		flightCtx, flightCancel := context.WithTimeout(context.WithoutCancel(ctx), m.exchangeTimeout)
		flight = &exchangeFlight{
			id:     m.nextFlightID,
			gen:    m.generation[installationID],
			sfKey:  flightKey(installationID, m.nextFlightID),
			ctx:    flightCtx,
			cancel: flightCancel,
		}
		m.activeFlights[installationID] = flight
	}
	flight.waiters++
	resCh := m.sf.DoChan(flight.sfKey, func() (any, error) {
		return m.runExchangeFlight(installationID, flight)
	})
	m.mu.Unlock()

	select {
	case res := <-resCh:
		m.releaseFlightWaiter(installationID, flight, false)
		if res.Err != nil {
			return "", res.Err
		}
		tok, ok := res.Val.(string)
		if !ok {
			return "", newExchangeErr("unexpected singleflight result type")
		}
		return tok, nil
	case <-ctx.Done():
		m.releaseFlightWaiter(installationID, flight, true)
		return "", ctx.Err()
	}
}

// Invalidate removes the cached token for installationID, advances its
// generation to prevent stale in-flight exchanges from writing back to cache,
// and forgets any active singleflight entry so subsequent calls start fresh.
func (m *Manager) Invalidate(installationID int64) {
	if m == nil || installationID <= 0 {
		return
	}

	m.mu.Lock()
	delete(m.cache, installationID)
	m.generation[installationID]++
	if flight, ok := m.activeFlights[installationID]; ok {
		delete(m.activeFlights, installationID)
		m.sf.Forget(flight.sfKey)
	}
	m.mu.Unlock()
}

func (m *Manager) runExchangeFlight(installationID int64, flight *exchangeFlight) (string, error) {
	defer flight.cancel()

	exchanged, err := m.exchangeToken(flight.ctx, installationID)

	cached := false
	m.mu.Lock()
	if m.activeFlights[installationID] == flight {
		delete(m.activeFlights, installationID)
	}
	if err == nil && m.generation[installationID] == flight.gen {
		if existing, ok := m.cache[installationID]; !ok || exchanged.expiresAt.After(existing.expiresAt) {
			m.cache[installationID] = cachedToken{
				token:     config.Secret(exchanged.token),
				expiresAt: exchanged.expiresAt,
			}
			cached = true
		}
	}
	m.mu.Unlock()

	if err != nil {
		return "", err
	}

	if cached {
		m.logger.DebugContext(
			flight.ctx,
			"github installation token refreshed",
			"app_id", m.appID,
			"installation_id", installationID,
			"expires_at", exchanged.expiresAt.UTC().Format(time.RFC3339),
		)
	}

	return exchanged.token, nil
}

func (m *Manager) releaseFlightWaiter(installationID int64, flight *exchangeFlight, canceled bool) {
	m.mu.Lock()
	flight.waiters--
	if canceled && flight.waiters == 0 {
		if m.activeFlights[installationID] == flight {
			delete(m.activeFlights, installationID)
		}
		m.sf.Forget(flight.sfKey)
		flight.cancel()
	}
	m.mu.Unlock()
}

func (m *Manager) exchangeToken(ctx context.Context, installationID int64) (exchangedToken, error) {
	appJWT, err := m.mintJWT(m.clock())
	if err != nil {
		return exchangedToken{}, err
	}

	endpoint := m.baseURL + "/app/installations/" + strconv.FormatInt(installationID, 10) + "/access_tokens"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, http.NoBody)
	if err != nil {
		return exchangedToken{}, sanitizeExchangeErr(err)
	}
	req.Header.Set("Authorization", "Bearer "+appJWT)
	req.Header.Set("Accept", githubAcceptHeader)
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	req.Header.Set("User-Agent", githubUserAgent)

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return exchangedToken{}, sanitizeExchangeErr(err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBodyBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusCreated {
		switch {
		case resp.StatusCode >= 300 && resp.StatusCode < 400:
			return exchangedToken{}, newExchangeErr(fmt.Sprintf("redirect blocked (HTTP %d)", resp.StatusCode))
		case resp.StatusCode == http.StatusUnauthorized:
			return exchangedToken{}, newExchangeErr("unexpected HTTP status 401", ErrUnauthorized)
		default:
			return exchangedToken{}, newExchangeErr(fmt.Sprintf("unexpected HTTP status %d", resp.StatusCode))
		}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes+1))
	if err != nil {
		clear(body)
		return exchangedToken{}, sanitizeExchangeErr(err)
	}
	defer clear(body)

	if len(body) > maxResponseBodyBytes {
		return exchangedToken{}, newExchangeErr(fmt.Sprintf("response body exceeds maximum size of %d bytes", maxResponseBodyBytes))
	}

	var payload accessTokenResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return exchangedToken{}, newExchangeErr("invalid JSON response")
	}

	if payload.Token == "" {
		return exchangedToken{}, newExchangeErr("empty installation token in response")
	}
	if hasInvalidTokenByte(payload.Token) {
		return exchangedToken{}, newExchangeErr("installation token contains invalid or non-ASCII characters")
	}
	if payload.ExpiresAt == "" {
		return exchangedToken{}, newExchangeErr("missing expires_at in response")
	}

	expiresAt, err := time.Parse(time.RFC3339, payload.ExpiresAt)
	if err != nil || expiresAt.IsZero() {
		return exchangedToken{}, newExchangeErr("invalid expires_at timestamp in response")
	}
	if !expiresAt.After(m.clock()) {
		return exchangedToken{}, newExchangeErr("installation token expires_at is not in the future")
	}

	return exchangedToken{
		token:     payload.Token,
		expiresAt: expiresAt,
	}, nil
}

// String implements fmt.Stringer without exposing private key material or cached tokens (T-03).
func (m *Manager) String() string {
	if m == nil {
		return "<nil>"
	}
	return fmt.Sprintf(
		"githubauth.Manager{app_id:%d base_url:%s refresh_margin:%s exchange_timeout:%s private_key:%s cache:%s}",
		m.appID,
		m.baseURL,
		m.refreshMargin,
		m.exchangeTimeout,
		redactedMask,
		redactedMask,
	)
}

// GoString implements fmt.GoStringer so %#v formatting cannot leak private keys or tokens (T-03).
func (m *Manager) GoString() string {
	if m == nil {
		return "(*githubauth.Manager)(nil)"
	}
	return m.String()
}

// LogValue implements slog.LogValuer so structured logs never emit private keys or tokens (T-03).
func (m *Manager) LogValue() slog.Value {
	if m == nil {
		return slog.StringValue("<nil>")
	}
	return slog.GroupValue(
		slog.Int64("app_id", m.appID),
		slog.String("base_url", m.baseURL),
		slog.Duration("refresh_margin", m.refreshMargin),
		slog.Duration("exchange_timeout", m.exchangeTimeout),
		slog.String("private_key", redactedMask),
		slog.String("cache", redactedMask),
	)
}

// MarshalText implements encoding.TextMarshaler so JSON/text serialization redacts secrets (T-03).
func (m *Manager) MarshalText() ([]byte, error) {
	if m == nil {
		return []byte("<nil>"), nil
	}
	return []byte(m.String()), nil
}

func flightKey(installationID int64, flightID uint64) string {
	return strconv.FormatInt(installationID, 10) + ":" + strconv.FormatUint(flightID, 10)
}

func hasASCIIControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func hasInvalidURLByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] >= 0x7f {
			return true
		}
	}
	return false
}

func hasInvalidTokenByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return true
		}
	}
	return false
}
