package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/HaroldHF/Graft/internal/config"
)

const (
	maxTCPPort        = 65535
	defaultDrainLimit = 64 * 1024
)

type baseClient struct {
	provider         config.LLMProvider
	baseURL          *url.URL
	apiKey           config.Secret
	model            string
	numCtx           int
	maxOllamaNumCtx  int
	turnTimeout      time.Duration
	httpClient       *http.Client
	logger           *slog.Logger
	truncMinTokens   int
	truncMinRatio    float64
	maxRetries       int
	retryBaseDelay   time.Duration
	retryMaxDelay    time.Duration
	maxResponseBytes int64
	maxToolCallBytes int
	sleep            SleepFunc
	now              func() time.Time
}

// LogValue implements slog.LogValuer with APIKey automatically redacted (T-03).
func (b *baseClient) LogValue() slog.Value {
	if b == nil {
		return slog.StringValue("<nil>")
	}
	return slog.GroupValue(
		slog.String("provider", string(b.provider)),
		slog.String("model", b.model),
		slog.Any("api_key", b.apiKey),
		slog.Int("num_ctx", b.numCtx),
		slog.Duration("turn_timeout", b.turnTimeout),
	)
}

// String implements fmt.Stringer without leaking API credentials (T-03).
func (b *baseClient) String() string {
	if b == nil {
		return "llmClient<nil>"
	}
	return fmt.Sprintf("llmClient{provider:%s model:%s apiKey:%s numCtx:%d turnTimeout:%s}",
		b.provider, b.model, b.apiKey, b.numCtx, b.turnTimeout)
}

// GoString implements fmt.GoStringer without leaking API credentials (T-03).
func (b *baseClient) GoString() string {
	return b.String()
}

// NewClient constructs a validated dual-transport LLMClient for the configured provider
// (Ollama native /api/chat or OpenAI-compatible /v1/chat/completions) (ADR-004).
func NewClient(cfg config.LLMConfig, opts ...Option) (LLMClient, error) {
	o := defaultClientOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	if err := validateClientOptions(&o); err != nil {
		return nil, err
	}

	var errs []error

	switch cfg.Provider {
	case config.LLMProviderOllama, config.LLMProviderOpenAI:
	default:
		errs = append(errs, fmt.Errorf("%w: unsupported provider %q", ErrInvalidConfig, cfg.Provider))
	}

	parsedURL, err := parseBaseURL(cfg.BaseURL)
	if err != nil {
		errs = append(errs, fmt.Errorf("%w: base_url %w", ErrInvalidConfig, err))
	}

	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		errs = append(errs, fmt.Errorf("%w: model is required", ErrInvalidConfig))
	}

	turnTimeout := cfg.TurnTimeout
	if turnTimeout == 0 {
		turnTimeout = DefaultTurnTimeout
	} else if turnTimeout < 0 {
		errs = append(errs, fmt.Errorf("%w: turn_timeout must be > 0", ErrInvalidConfig))
	}

	numCtx := cfg.NumCtx
	switch cfg.Provider {
	case config.LLMProviderOllama:
		if numCtx == 0 {
			numCtx = DefaultNumCtx
		}
		if numCtx < MinNumCtx || numCtx > o.maxOllamaNumCtx {
			errs = append(errs, fmt.Errorf("%w: ollama num_ctx must be between %d and %d, got %d",
				ErrInvalidConfig, MinNumCtx, o.maxOllamaNumCtx, numCtx))
		}
	case config.LLMProviderOpenAI:
		if cfg.APIKey.IsEmpty() {
			errs = append(errs, fmt.Errorf("%w: api_key is required for openai provider", ErrInvalidConfig))
		}
		if numCtx < 0 {
			errs = append(errs, fmt.Errorf("%w: num_ctx must be >= 0, got %d", ErrInvalidConfig, numCtx))
		}
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	var hc *http.Client
	if o.httpClientSet {
		copied := *o.httpClient
		copied.CheckRedirect = blockRedirects
		hc = &copied
	} else {
		hc = newDefaultHTTPClient()
	}

	logger := o.logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	base := &baseClient{
		provider:         cfg.Provider,
		baseURL:          parsedURL,
		apiKey:           cfg.APIKey,
		model:            model,
		numCtx:           numCtx,
		maxOllamaNumCtx:  o.maxOllamaNumCtx,
		turnTimeout:      turnTimeout,
		httpClient:       hc,
		logger:           logger,
		truncMinTokens:   o.truncMinTokens,
		truncMinRatio:    o.truncMinRatio,
		maxRetries:       o.maxRetries,
		retryBaseDelay:   o.retryBaseDelay,
		retryMaxDelay:    o.retryMaxDelay,
		maxResponseBytes: o.maxResponseBytes,
		maxToolCallBytes: o.maxToolCallBytes,
		sleep:            o.sleep,
		now:              o.now,
	}

	switch cfg.Provider {
	case config.LLMProviderOllama:
		return &OllamaClient{base: base}, nil
	case config.LLMProviderOpenAI:
		return &OpenAIClient{base: base}, nil
	default:
		return nil, fmt.Errorf("%w: unsupported provider %q", ErrInvalidConfig, cfg.Provider)
	}
}

func validateClientOptions(o *clientOptions) error {
	var errs []error
	if o.httpClientSet && o.httpClient == nil {
		errs = append(errs, fmt.Errorf("%w: http client must not be nil", ErrInvalidConfig))
	}
	if o.maxOllamaNumCtx < MinNumCtx {
		errs = append(errs, fmt.Errorf("%w: max ollama num_ctx must be >= %d, got %d",
			ErrInvalidConfig, MinNumCtx, o.maxOllamaNumCtx))
	}
	if o.truncMinTokens < 0 {
		errs = append(errs, fmt.Errorf("%w: truncation min tokens must be >= 0, got %d",
			ErrInvalidConfig, o.truncMinTokens))
	}
	if math.IsNaN(o.truncMinRatio) || math.IsInf(o.truncMinRatio, 0) || o.truncMinRatio <= 0 || o.truncMinRatio > 1 {
		errs = append(errs, fmt.Errorf("%w: truncation min ratio must be in (0, 1], got %v",
			ErrInvalidConfig, o.truncMinRatio))
	}
	if o.maxRetries < 0 {
		errs = append(errs, fmt.Errorf("%w: max retries must be >= 0, got %d",
			ErrInvalidConfig, o.maxRetries))
	}
	if o.retryBaseDelay < 0 || o.retryMaxDelay < 0 || o.retryBaseDelay > o.retryMaxDelay {
		errs = append(errs, fmt.Errorf("%w: invalid retry backoff range (%s..%s)",
			ErrInvalidConfig, o.retryBaseDelay, o.retryMaxDelay))
	}
	if o.maxResponseBytes <= 0 || o.maxResponseBytes == math.MaxInt64 {
		errs = append(errs, fmt.Errorf("%w: max response bytes must be > 0 and < %d, got %d",
			ErrInvalidConfig, int64(math.MaxInt64), o.maxResponseBytes))
	}
	if o.maxToolCallBytes <= 0 {
		errs = append(errs, fmt.Errorf("%w: max tool call bytes must be > 0, got %d",
			ErrInvalidConfig, o.maxToolCallBytes))
	}
	return errors.Join(errs...)
}

func blockRedirects(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

func newDefaultHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return &http.Client{
		CheckRedirect: blockRedirects,
		Transport: &http.Transport{
			Proxy:                  http.ProxyFromEnvironment,
			DialContext:            dialer.DialContext,
			ForceAttemptHTTP2:      true,
			MaxIdleConns:           16,
			MaxIdleConnsPerHost:    16,
			MaxResponseHeaderBytes: 64 * 1024,
			IdleConnTimeout:        90 * time.Second,
			TLSHandshakeTimeout:    10 * time.Second,
			ExpectContinueTimeout:  1 * time.Second,
		},
	}
}

func parseBaseURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, errors.New("is required")
	}
	if hasInvalidURLByte(raw) {
		return nil, errors.New("must not contain whitespace, control, or non-ASCII characters")
	}
	if strings.Contains(raw, "#") {
		return nil, errors.New("must not contain a fragment")
	}

	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("must be a valid HTTP/HTTPS URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Opaque != "" || u.Hostname() == "" {
		return nil, errors.New("must use http:// or https:// scheme with a non-empty host")
	}
	if u.User != nil {
		return nil, errors.New("must not contain embedded credentials")
	}
	if u.Fragment != "" {
		return nil, errors.New("must not contain a fragment")
	}
	if u.RawQuery != "" || u.ForceQuery {
		return nil, errors.New("must not contain query parameters")
	}
	if strings.Contains(u.Host, "@") || strings.Contains(u.Path, "@") {
		return nil, errors.New("must not contain '@'")
	}
	for seg := range strings.SplitSeq(u.Path, "/") {
		if seg == "." || seg == ".." {
			return nil, errors.New("path must not contain dot segments")
		}
	}
	if strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("has empty port")
	}
	if portStr := u.Port(); portStr != "" {
		port, convErr := strconv.Atoi(portStr)
		if convErr != nil || port < 1 || port > maxTCPPort {
			return nil, fmt.Errorf("port must be between 1 and %d", maxTCPPort)
		}
	}
	return u, nil
}

func hasInvalidURLByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] >= 0x7f {
			return true
		}
	}
	return false
}

func (b *baseClient) endpointURL(suffix string, alreadyPresentPrefix string) string {
	u := *b.baseURL
	u.RawPath = ""
	basePath := strings.TrimRight(u.Path, "/")
	if alreadyPresentPrefix != "" && strings.HasSuffix(basePath, alreadyPresentPrefix) {
		trimmedSuffix := strings.TrimPrefix(suffix, alreadyPresentPrefix)
		u.Path = basePath + trimmedSuffix
		return u.String()
	}
	u.Path = basePath + suffix
	return u.String()
}

func (b *baseClient) validateRequest(ctx context.Context, req ChatRequest) (string, int, error) {
	if ctx == nil {
		return "", 0, fmt.Errorf("%w: context is required", ErrInvalidRequest)
	}
	if len(req.Messages) == 0 {
		return "", 0, fmt.Errorf("%w: at least one message is required", ErrInvalidRequest)
	}
	for i, msg := range req.Messages {
		switch msg.Role {
		case RoleSystem, RoleUser, RoleAssistant, RoleTool:
		default:
			return "", 0, fmt.Errorf("%w: message[%d] has unsupported role %q", ErrInvalidRequest, i, msg.Role)
		}
		if strings.IndexByte(msg.Content, 0x00) >= 0 {
			return "", 0, fmt.Errorf("%w: message[%d] content must not contain NUL bytes", ErrInvalidRequest, i)
		}
	}
	for i, tool := range req.Tools {
		if strings.TrimSpace(tool.Name) == "" {
			return "", 0, fmt.Errorf("%w: tool[%d] name is required", ErrInvalidRequest, i)
		}
		if len(tool.Parameters) > 0 {
			trimmedParams := bytes.TrimSpace(tool.Parameters)
			if bytes.IndexByte(tool.Parameters, 0x00) >= 0 || len(trimmedParams) == 0 || trimmedParams[0] != '{' || !json.Valid(trimmedParams) {
				return "", 0, fmt.Errorf("%w: tool[%d] (%q) parameters must be a valid JSON object", ErrInvalidRequest, i, tool.Name)
			}
		}
	}
	if req.Temperature != nil {
		t := *req.Temperature
		if math.IsNaN(t) || math.IsInf(t, 0) || t < 0 || t > 2 {
			return "", 0, fmt.Errorf("%w: temperature must be within [0, 2]", ErrInvalidRequest)
		}
	}
	if req.MaxTokens < 0 {
		return "", 0, fmt.Errorf("%w: max_tokens must be >= 0, got %d", ErrInvalidRequest, req.MaxTokens)
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = b.model
	}

	numCtx := b.numCtx
	if req.NumCtx < 0 {
		return "", 0, fmt.Errorf("%w: num_ctx must be >= 0, got %d", ErrInvalidRequest, req.NumCtx)
	}
	if req.NumCtx > 0 {
		numCtx = req.NumCtx
	}
	if b.provider == config.LLMProviderOllama {
		if numCtx < MinNumCtx || numCtx > b.maxOllamaNumCtx {
			return "", 0, fmt.Errorf("%w: ollama num_ctx must be between %d and %d, got %d",
				ErrInvalidRequest, MinNumCtx, b.maxOllamaNumCtx, numCtx)
		}
	}

	return model, numCtx, nil
}

func (b *baseClient) withTurnTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if b.turnTimeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, b.turnTimeout)
}

func (b *baseClient) doJSONRequest(ctx context.Context, method, endpoint string, payload []byte, authHeader string) (int, http.Header, []byte, error) {
	var bodyReader io.Reader
	if payload != nil {
		bodyReader = bytes.NewReader(payload)
	}

	httpReq, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return 0, nil, nil, newTransportErr(b.provider, "failed to construct HTTP request")
	}
	httpReq.Header.Set("Accept", "application/json")
	if payload != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	if authHeader != "" {
		httpReq.Header.Set("Authorization", authHeader)
	}

	// #nosec G704 -- BaseURL is operator-configured, validated by parseBaseURL, and hardened with CheckRedirect=blockRedirects.
	resp, err := b.httpClient.Do(httpReq)
	if err != nil {
		return 0, nil, nil, sanitizeTransportErr(b.provider, err)
	}
	skipDrain := false
	defer func() {
		if !skipDrain {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, defaultDrainLimit))
		}
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return resp.StatusCode, resp.Header.Clone(), nil, nil
	}

	limited := io.LimitReader(resp.Body, b.maxResponseBytes+1)
	body, err := io.ReadAll(limited)
	skipDrain = true
	if err != nil {
		return resp.StatusCode, resp.Header.Clone(), nil, sanitizeTransportErr(b.provider, err)
	}
	if int64(len(body)) > b.maxResponseBytes {
		return resp.StatusCode, resp.Header.Clone(), nil, fmt.Errorf("%w (%d bytes limit)", ErrResponseTooLarge, b.maxResponseBytes)
	}
	return resp.StatusCode, resp.Header.Clone(), body, nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
