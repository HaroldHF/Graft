package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/HaroldHF/Graft/internal/config"
	"github.com/HaroldHF/Graft/internal/store/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	defaultReapBatchLimit    = int32(500)
	defaultMaxReapBatches    = 20
	defaultMaxConnLifetime   = 30 * time.Minute
	defaultMaxConnIdleTime   = 5 * time.Minute
	defaultHealthCheckPeriod = time.Minute
	txRollbackTimeout        = 5 * time.Second
	maxPayloadBytes          = 256 * 1024
	maxErrorMessageBytes     = 8 * 1024
)

// Store provides transactional PostgreSQL persistence backed by pgxpool and sqlc.
type Store struct {
	pool           *pgxpool.Pool
	queries        *db.Queries
	redactedDSN    string
	scrubSecrets   []string
	reapBatchLimit int32
	maxReapBatches int
}

// Open parses dsn, establishes a verified pgxpool connection pool, and returns a Store.
// Any configuration or connection error is sanitized so credentials never leak (T-03).
func Open(ctx context.Context, dsn config.DSN) (*Store, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidInput)
	}
	if dsn.IsEmpty() {
		return nil, fmt.Errorf("%w: database DSN is required", ErrInvalidInput)
	}

	poolCfg, err := buildPoolConfig(dsn)
	if err != nil {
		return nil, err
	}

	var parsedPassword string
	if poolCfg.ConnConfig != nil {
		parsedPassword = poolCfg.ConnConfig.Password
	}

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, sanitizeConnError(err, dsn, parsedPassword)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, sanitizeConnError(err, dsn, parsedPassword)
	}

	return &Store{
		pool:           pool,
		queries:        db.New(pool),
		redactedDSN:    dsn.String(),
		scrubSecrets:   collectSecretsToScrub(dsn.Value(), parsedPassword),
		reapBatchLimit: defaultReapBatchLimit,
		maxReapBatches: defaultMaxReapBatches,
	}, nil
}

func buildPoolConfig(dsn config.DSN) (*pgxpool.Config, error) {
	raw := dsn.Value()
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Fragment != "" || strings.Contains(u.Path, "@") || strings.Contains(u.RawQuery, "@") || strings.Contains(u.Host, "@") {
			return nil, fmt.Errorf("%w: invalid database DSN (%s)", ErrInvalidInput, dsn.String())
		}
	}

	poolCfg, err := pgxpool.ParseConfig(raw)
	if err != nil {
		// Never wrap ParseConfig's raw error because it may echo embedded credentials.
		return nil, fmt.Errorf("%w: invalid database DSN (%s)", ErrInvalidInput, dsn.String())
	}

	explicit := detectExplicitPoolParams(dsn.Value())
	if !explicit.maxConnLifetime {
		poolCfg.MaxConnLifetime = defaultMaxConnLifetime
	}
	if !explicit.maxConnIdleTime {
		poolCfg.MaxConnIdleTime = defaultMaxConnIdleTime
	}
	if !explicit.healthCheckPeriod {
		poolCfg.HealthCheckPeriod = defaultHealthCheckPeriod
	}
	return poolCfg, nil
}

type explicitPoolParams struct {
	maxConnLifetime   bool
	maxConnIdleTime   bool
	healthCheckPeriod bool
}

func detectExplicitPoolParams(rawDSN string) explicitPoolParams {
	var res explicitPoolParams
	mark := func(key string) {
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "pool_max_conn_lifetime":
			res.maxConnLifetime = true
		case "pool_max_conn_idle_time":
			res.maxConnIdleTime = true
		case "pool_health_check_period":
			res.healthCheckPeriod = true
		}
	}

	if qIdx := strings.Index(rawDSN, "?"); qIdx != -1 {
		rawQuery := rawDSN[qIdx+1:]
		if fragIdx := strings.Index(rawQuery, "#"); fragIdx != -1 {
			rawQuery = rawQuery[:fragIdx]
		}
		for _, seg := range strings.Split(rawQuery, "&") {
			if seg == "" {
				continue
			}
			key, _, hasEq := strings.Cut(seg, "=")
			if hasEq {
				if decoded, err := url.QueryUnescape(key); err == nil {
					key = decoded
				}
				mark(key)
			}
		}
		return res
	}

	for _, key := range extractKVKeys(rawDSN) {
		mark(key)
	}
	return res
}

func extractKVKeys(rawDSN string) []string {
	var keys []string
	i := 0
	n := len(rawDSN)
	for i < n {
		for i < n && isASCIIWhitespace(rawDSN[i]) {
			i++
		}
		if i >= n {
			break
		}
		keyStart := i
		for i < n && rawDSN[i] != '=' && !isASCIIWhitespace(rawDSN[i]) {
			i++
		}
		key := rawDSN[keyStart:i]
		for i < n && isASCIIWhitespace(rawDSN[i]) {
			i++
		}
		if i >= n || rawDSN[i] != '=' {
			for i < n && !isASCIIWhitespace(rawDSN[i]) {
				i++
			}
			continue
		}
		keys = append(keys, key)
		i++ // consume '='
		for i < n && isASCIIWhitespace(rawDSN[i]) {
			i++
		}
		if i >= n {
			break
		}
		if rawDSN[i] == '\'' {
			i++
			for i < n {
				if rawDSN[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if rawDSN[i] == '\'' {
					if i+1 < n && rawDSN[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		} else {
			for i < n && !isASCIIWhitespace(rawDSN[i]) {
				if rawDSN[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				i++
			}
		}
	}
	return keys
}

// New wraps an existing pgxpool.Pool in a Store.
func New(pool *pgxpool.Pool) (*Store, error) {
	if pool == nil {
		return nil, fmt.Errorf("%w: nil pgxpool", ErrInvalidInput)
	}
	var redactedDSN string
	var secrets []string
	if cfg := pool.Config(); cfg != nil {
		rawConn := cfg.ConnString()
		var pass string
		if cfg.ConnConfig != nil {
			pass = cfg.ConnConfig.Password
		}
		if rawConn != "" {
			redactedDSN = config.DSN(rawConn).String()
		}
		secrets = collectSecretsToScrub(rawConn, pass)
	}
	if redactedDSN == "" {
		redactedDSN = redactedSecret
	}

	return &Store{
		pool:           pool,
		queries:        db.New(pool),
		redactedDSN:    redactedDSN,
		scrubSecrets:   secrets,
		reapBatchLimit: defaultReapBatchLimit,
		maxReapBatches: defaultMaxReapBatches,
	}, nil
}

// Close releases all pooled database connections.
func (s *Store) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

// Ping verifies database connectivity.
func (s *Store) Ping(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return fmt.Errorf("%w: store is not initialized", ErrInvalidInput)
	}
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidInput)
	}
	if err := s.pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping database: %w", s.sanitizeErr(err))
	}
	return nil
}

func (s *Store) validateReady(ctx context.Context) error {
	if s == nil || s.pool == nil || s.queries == nil {
		return fmt.Errorf("%w: store is not initialized", ErrInvalidInput)
	}
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidInput)
	}
	return nil
}

func resolveTime(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC().Truncate(time.Microsecond)
	}
	return t.UTC().Truncate(time.Microsecond)
}

func validateCleanString(field, val string, required bool) (string, error) {
	if strings.IndexByte(val, 0) >= 0 {
		return "", fmt.Errorf("%w: %s must not contain NUL bytes", ErrInvalidInput, field)
	}
	if !utf8.ValidString(val) {
		return "", fmt.Errorf("%w: %s must be valid UTF-8", ErrInvalidInput, field)
	}
	trimmed := strings.TrimSpace(val)
	if required && trimmed == "" {
		return "", fmt.Errorf("%w: %s is required", ErrInvalidInput, field)
	}
	return trimmed, nil
}

func sanitizeErrorMessage(msg string) string {
	cleaned := strings.ReplaceAll(msg, "\x00", "")
	cleaned = strings.ToValidUTF8(cleaned, "\uFFFD")
	if len(cleaned) <= maxErrorMessageBytes {
		return cleaned
	}
	cut := maxErrorMessageBytes
	for cut > 0 && !utf8.RuneStart(cleaned[cut]) {
		cut--
	}
	return cleaned[:cut]
}

func normalizeJSONPayload(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return json.RawMessage(`{}`), nil
	}
	if len(trimmed) > maxPayloadBytes {
		return nil, fmt.Errorf("payload exceeds %d byte limit", maxPayloadBytes)
	}
	if bytes.IndexByte(trimmed, 0) >= 0 {
		return nil, errors.New("payload must not contain NUL bytes")
	}
	if !utf8.Valid(trimmed) {
		return nil, errors.New("payload must be valid UTF-8")
	}
	if !json.Valid(trimmed) {
		return nil, errors.New("payload must be valid JSON")
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, errors.New("payload must be valid JSON")
		}
		if s, ok := tok.(string); ok && strings.IndexByte(s, 0) >= 0 {
			return nil, errors.New("payload must not contain NUL escapes")
		}
	}

	return json.RawMessage(trimmed), nil
}

func rollbackTx(ctx context.Context, tx pgx.Tx, committed *bool) {
	if committed != nil && *committed {
		return
	}
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), txRollbackTimeout)
	defer cancel()
	_ = tx.Rollback(rbCtx)
}
