package githubauth

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
)

const redactedMask = "[REDACTED]"

var (
	// ErrInvalidInput indicates a caller passed invalid or missing parameters or options.
	ErrInvalidInput = errors.New("invalid github auth input")
	// ErrInvalidPrivateKey indicates the GitHub App PEM private key could not be loaded or validated.
	ErrInvalidPrivateKey = errors.New("invalid github app private key")
	// ErrTokenExchange indicates exchanging a GitHub App JWT for an Installation Access Token failed.
	ErrTokenExchange = errors.New("github installation token exchange failed")
	// ErrUnauthorized indicates GitHub rejected credentials with HTTP 401 Unauthorized.
	ErrUnauthorized = errors.New("github unauthorized")
)

// sanitizedError prevents raw *url.Error values, URLs, credentials, tokens, or
// upstream response bodies from leaking through error strings while preserving
// package sentinels and context cancellation sentinels via Unwrap (T-03).
type sanitizedError struct {
	msg     string
	targets []error
}

func (e *sanitizedError) Error() string {
	return e.msg
}

func (e *sanitizedError) Unwrap() []error {
	return e.targets
}

func newExchangeErr(detail string, extraTargets ...error) error {
	targets := make([]error, 0, 1+len(extraTargets))
	targets = append(targets, ErrTokenExchange)
	for _, target := range extraTargets {
		if target != nil {
			targets = append(targets, target)
		}
	}
	return &sanitizedError{
		msg:     fmt.Sprintf("%s: %s", ErrTokenExchange.Error(), detail),
		targets: targets,
	}
}

// sanitizeExchangeErr fails closed on transport/client errors so *url.Error,
// raw URLs, headers, JWTs, or response fragments are never emitted in error
// messages, while preserving context.Canceled and context.DeadlineExceeded.
func sanitizeExchangeErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, context.Canceled):
		return newExchangeErr("request canceled", context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return newExchangeErr("request timed out", context.DeadlineExceeded)
	}

	if urlErr, ok := errors.AsType[*url.Error](err); ok && urlErr.Timeout() {
		return newExchangeErr("transport timed out")
	}

	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return newExchangeErr("transport timed out")
	}

	return newExchangeErr("transport request failed")
}
