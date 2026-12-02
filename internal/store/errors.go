// Package store provides PostgreSQL schema migrations, sqlc-backed queries,
// and transactional persistence for Graft repositories, webhook deliveries,
// jobs, and job audit events.
package store

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/HaroldHF/Graft/internal/config"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const redactedSecret = "[REDACTED]"

var (
	// ErrInvalidInput indicates a caller passed invalid or missing parameters.
	ErrInvalidInput = errors.New("invalid store input")
	// ErrNotFound indicates the requested repository or job does not exist.
	ErrNotFound = errors.New("store record not found")
	// ErrDuplicateDelivery indicates an X-GitHub-Delivery ID has already been recorded.
	ErrDuplicateDelivery = errors.New("duplicate webhook delivery")
	// ErrInvalidTransition indicates a disallowed job state machine transition.
	ErrInvalidTransition = errors.New("invalid job state transition")
	// ErrJobNotActive indicates a heartbeat was rejected because the job is not in an active execution state.
	ErrJobNotActive = errors.New("job is not in an active execution state")
	// ErrConflict indicates a uniqueness constraint conflict or optimistic concurrency mismatch.
	ErrConflict = errors.New("store record conflict")
)

const (
	pgCodeForeignKeyViolation = "23503"
	pgCodeUniqueViolation     = "23505"
)

func isPgConstraint(err error, code, constraintName string) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code {
		return false
	}
	if constraintName == "" {
		return true
	}
	return pgErr.ConstraintName == constraintName
}

func mapNoRows(err error, entity string) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrNotFound, entity)
	}
	return err
}

// sanitizedConnError preserves context cancellation/deadline sentinels for callers
// without ever retaining or wrapping raw pgx/net errors that might hold secrets.
type sanitizedConnError struct {
	msg    string
	ctxErr error
}

func (e *sanitizedConnError) Error() string {
	return e.msg
}

func (e *sanitizedConnError) Unwrap() error {
	return e.ctxErr
}

// sanitizeConnError removes any raw DSN, embedded credentials, or password substrings
// from connection errors so secrets never leak to callers or logs (T-03).
func sanitizeConnError(err error, dsn config.DSN, parsedPassword string) error {
	if err == nil {
		return nil
	}
	return sanitizeErrorWithSecrets(err, dsn.String(), collectSecretsToScrub(dsn.Value(), parsedPassword))
}

func sanitizeErrorWithSecrets(err error, redactedDSN string, secrets []string) error {
	if err == nil {
		return nil
	}
	var ctxErr error
	switch {
	case errors.Is(err, context.Canceled):
		ctxErr = context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		ctxErr = context.DeadlineExceeded
	}

	if redactedDSN == "" {
		redactedDSN = redactedSecret
	}

	msg := err.Error()
	for _, secret := range secrets {
		if secret != "" {
			msg = strings.ReplaceAll(msg, secret, redactedSecret)
		}
	}
	for _, secret := range secrets {
		if secret != "" && strings.Contains(msg, secret) {
			return &sanitizedConnError{
				msg:    fmt.Sprintf("connect to database (%s): connection failed", redactedDSN),
				ctxErr: ctxErr,
			}
		}
	}
	return &sanitizedConnError{
		msg:    fmt.Sprintf("connect to database (%s): %s", redactedDSN, msg),
		ctxErr: ctxErr,
	}
}

// sanitizeErr protects post-Open store calls against *pgconn.ConnectError (which exposes
// plaintext Config.Password) and any error text containing scrubbed secrets, while leaving
// normal *pgconn.PgError and pgx.ErrNoRows unwrapped so callers/mappers keep working.
func (s *Store) sanitizeErr(err error) error {
	if err == nil {
		return nil
	}
	var connectErr *pgconn.ConnectError
	if errors.As(err, &connectErr) {
		secrets := s.scrubSecrets
		if connectErr.Config != nil && connectErr.Config.Password != "" {
			secrets = mergeSortedSecrets(secrets, connectErr.Config.Password)
		}
		return sanitizeErrorWithSecrets(err, s.redactedDSN, secrets)
	}
	msg := err.Error()
	for _, secret := range s.scrubSecrets {
		if secret != "" && strings.Contains(msg, secret) {
			return sanitizeErrorWithSecrets(err, s.redactedDSN, s.scrubSecrets)
		}
	}
	return err
}

func mergeSortedSecrets(base []string, extra ...string) []string {
	seen := make(map[string]struct{}, len(base)+len(extra))
	merged := make([]string, 0, len(base)+len(extra))
	for _, s := range base {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			merged = append(merged, s)
		}
	}
	for _, s := range extra {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			merged = append(merged, s)
		}
	}
	sortSecretsDesc(merged)
	return merged
}

func sortSecretsDesc(secrets []string) {
	sort.Slice(secrets, func(i, j int) bool {
		if len(secrets[i]) != len(secrets[j]) {
			return len(secrets[i]) > len(secrets[j])
		}
		return secrets[i] < secrets[j]
	})
}

func collectSecretsToScrub(rawDSN, parsedPassword string) []string {
	seen := make(map[string]struct{})
	var secrets []string
	add := func(s string) {
		if s == "" {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		secrets = append(secrets, s)
	}
	addPathVariants := func(s string) {
		add(s)
		if unescaped, err := url.PathUnescape(s); err == nil {
			add(unescaped)
			add(url.PathEscape(unescaped))
		}
		add(url.PathEscape(s))
	}
	addQueryVariants := func(s string) {
		add(s)
		if unescaped, err := url.QueryUnescape(s); err == nil {
			add(unescaped)
			add(url.QueryEscape(unescaped))
		}
		add(url.QueryEscape(s))
	}

	add(rawDSN)
	if parsedPassword != "" {
		addPathVariants(parsedPassword)
		addQueryVariants(parsedPassword)
	}

	// Extract userinfo password: scan up to the last '@' BEFORE trimming at /?#
	// (catches unencoded #/?/ inside passwords such as user:5432#secret@host),
	// AND also scan authority trimmed at /?# (handles '@' in query params).
	if schemeIdx := strings.Index(rawDSN, "://"); schemeIdx != -1 {
		afterScheme := rawDSN[schemeIdx+3:]
		if lastAt := strings.LastIndex(afterScheme, "@"); lastAt != -1 {
			userinfo := afterScheme[:lastAt]
			if colonIdx := strings.Index(userinfo, ":"); colonIdx != -1 {
				addPathVariants(userinfo[colonIdx+1:])
			}
		}
		authority := afterScheme
		if pathIdx := strings.IndexAny(authority, "/?#"); pathIdx != -1 {
			authority = authority[:pathIdx]
		}
		if authAt := strings.LastIndex(authority, "@"); authAt != -1 {
			userinfo := authority[:authAt]
			if colonIdx := strings.Index(userinfo, ":"); colonIdx != -1 {
				addPathVariants(userinfo[colonIdx+1:])
			}
		}
	}

	// Scan raw query string segments even when url.ParseQuery would fail on another parameter.
	if qIdx := strings.Index(rawDSN, "?"); qIdx != -1 {
		rawQuery := rawDSN[qIdx+1:]
		if fragIdx := strings.Index(rawQuery, "#"); fragIdx != -1 {
			rawQuery = rawQuery[:fragIdx]
		}
		for _, seg := range strings.Split(rawQuery, "&") {
			if seg == "" {
				continue
			}
			key, val, hasEq := strings.Cut(seg, "=")
			if !hasEq {
				continue
			}
			if decodedKey, err := url.QueryUnescape(key); err == nil {
				key = decodedKey
			}
			if isSecretKey(key) {
				addQueryVariants(val)
			}
		}
	}

	if u, err := url.Parse(rawDSN); err == nil {
		if u.User != nil {
			if pass, ok := u.User.Password(); ok {
				addPathVariants(pass)
			}
		}
		if u.RawQuery != "" {
			if q, qErr := url.ParseQuery(u.RawQuery); qErr == nil {
				for key, vals := range q {
					if isSecretKey(key) {
						for _, v := range vals {
							addQueryVariants(v)
						}
					}
				}
			}
		}
	}

	// Scan key-value libpq/pgx DSNs (e.g. "host=localhost password=... sslpassword='...'").
	for _, s := range extractKVSecrets(rawDSN) {
		add(s)
	}

	sortSecretsDesc(secrets)
	return secrets
}

func isSecretKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "password", "pass", "sslpassword":
		return true
	default:
		return false
	}
}

func isASCIIWhitespace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	default:
		return false
	}
}

func extractKVSecrets(rawDSN string) []string {
	var out []string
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
		i++ // consume '='
		for i < n && isASCIIWhitespace(rawDSN[i]) {
			i++
		}
		if i >= n {
			break
		}

		var rawVal, unquotedVal string
		if rawDSN[i] == '\'' {
			i++
			valStart := i
			var b strings.Builder
			for i < n {
				if rawDSN[i] == '\\' && i+1 < n {
					b.WriteByte(rawDSN[i+1])
					i += 2
					continue
				}
				if rawDSN[i] == '\'' {
					if i+1 < n && rawDSN[i+1] == '\'' {
						b.WriteByte('\'')
						i += 2
						continue
					}
					break
				}
				b.WriteByte(rawDSN[i])
				i++
			}
			rawVal = rawDSN[valStart:i]
			unquotedVal = b.String()
			if i < n && rawDSN[i] == '\'' {
				i++
			}
		} else {
			valStart := i
			var b strings.Builder
			for i < n && !isASCIIWhitespace(rawDSN[i]) {
				if rawDSN[i] == '\\' && i+1 < n {
					b.WriteByte(rawDSN[i+1])
					i += 2
					continue
				}
				b.WriteByte(rawDSN[i])
				i++
			}
			rawVal = rawDSN[valStart:i]
			unquotedVal = b.String()
		}

		if isSecretKey(key) {
			if rawVal != "" {
				out = append(out, rawVal)
			}
			if unquotedVal != "" && unquotedVal != rawVal {
				out = append(out, unquotedVal)
			}
		}
	}
	return out
}
