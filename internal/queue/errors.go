// Package queue provides a Redis Streams job queue (graft:jobs) with
// consumer-group delivery, zero-secret payload validation, and fail-closed
// credential scrubbing (T-03).
package queue

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/redis/go-redis/v9"
)

const redactedSecret = "[REDACTED]"

var (
	// ErrInvalidInput indicates a caller passed invalid or missing arguments.
	ErrInvalidInput = errors.New("invalid queue input")
	// ErrInvalidMessage indicates a Redis Stream entry failed zero-secret schema validation.
	ErrInvalidMessage = errors.New("invalid queue message")
)

// DecodeEntryError identifies a single malformed Redis Stream entry encountered
// during StreamQueue.Consume so callers can log, dead-letter, or Ack it.
type DecodeEntryError struct {
	StreamID string
	Err      error
}

// Error implements the error interface.
func (e DecodeEntryError) Error() string {
	return fmt.Sprintf("decode stream entry %q: %v", e.StreamID, e.Err)
}

// Unwrap returns the underlying decode validation error.
func (e DecodeEntryError) Unwrap() error {
	return e.Err
}

// BatchDecodeError reports one or more malformed Redis Stream entries encountered
// while decoding a StreamQueue.Consume batch. Valid deliveries from the same batch
// are still returned alongside this error so they are not orphaned in the PEL.
type BatchDecodeError struct {
	Entries []DecodeEntryError
}

// Error implements the error interface.
func (e *BatchDecodeError) Error() string {
	if e == nil || len(e.Entries) == 0 {
		return ErrInvalidMessage.Error()
	}
	if len(e.Entries) == 1 {
		return e.Entries[0].Error()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "failed to decode %d stream entries:", len(e.Entries))
	for _, entry := range e.Entries {
		fmt.Fprintf(&b, " [%s]", entry.Error())
	}
	return b.String()
}

// Unwrap exposes ErrInvalidMessage and each entry's underlying error for errors.Is/As.
func (e *BatchDecodeError) Unwrap() []error {
	if e == nil || len(e.Entries) == 0 {
		return []error{ErrInvalidMessage}
	}
	errs := make([]error, 0, len(e.Entries)+1)
	errs = append(errs, ErrInvalidMessage)
	for _, entry := range e.Entries {
		if entry.Err != nil {
			errs = append(errs, entry.Err)
		}
	}
	return errs
}

type sanitizedRedisError struct {
	msg        string
	underlying error
}

func (e *sanitizedRedisError) Error() string {
	return e.msg
}

func (e *sanitizedRedisError) Unwrap() error {
	return e.underlying
}

func collectSecretsToScrub(password string) []string {
	if password == "" {
		return nil
	}
	seen := make(map[string]struct{}, 7)
	secrets := make([]string, 0, 7)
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
	add(password)
	quoted := strconv.Quote(password)
	if len(quoted) >= 2 {
		add(quoted[1 : len(quoted)-1])
	}
	add(url.QueryEscape(password))
	add(url.PathEscape(password))
	if unescaped, err := url.QueryUnescape(password); err == nil {
		add(unescaped)
	}
	if unescaped, err := url.PathUnescape(password); err == nil {
		add(unescaped)
	}

	sort.Slice(secrets, func(i, j int) bool {
		if len(secrets[i]) != len(secrets[j]) {
			return len(secrets[i]) > len(secrets[j])
		}
		return secrets[i] < secrets[j]
	})
	return secrets
}

// sanitizeErr removes any configured Redis password substrings from returned
// driver/network errors while preserving standard cancellation sentinels (T-03).
func sanitizeRedisErr(err error, addr string, secrets []string) error {
	if err == nil {
		return nil
	}
	var underlying error
	switch {
	case errors.Is(err, context.Canceled):
		underlying = context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		underlying = context.DeadlineExceeded
	case errors.Is(err, redis.Nil):
		return redis.Nil
	}

	msg := err.Error()
	redacted := false
	for _, secret := range secrets {
		if secret != "" && strings.Contains(msg, secret) {
			msg = strings.ReplaceAll(msg, secret, redactedSecret)
			redacted = true
		}
	}
	for _, secret := range secrets {
		if secret != "" && strings.Contains(msg, secret) {
			return &sanitizedRedisError{
				msg:        fmt.Sprintf("redis (%s): operation failed", safeAddr(addr)),
				underlying: underlying,
			}
		}
	}
	if redacted {
		return &sanitizedRedisError{
			msg:        msg,
			underlying: underlying,
		}
	}
	if underlying != nil {
		return &sanitizedRedisError{
			msg:        msg,
			underlying: underlying,
		}
	}
	return &sanitizedRedisError{msg: msg}
}

func safeAddr(addr string) string {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" || strings.Contains(trimmed, "@") || strings.Contains(trimmed, "://") || hasASCIIControlChar(trimmed) {
		return redactedSecret
	}
	return trimmed
}

func hasASCIIControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func isBusyGroupErr(err error) bool {
	return redis.HasErrorPrefix(err, "BUSYGROUP")
}
