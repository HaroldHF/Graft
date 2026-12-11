package githubauth

import (
	"context"
	"errors"
	"fmt"
)

// DoWithRetry executes fn with an Installation Access Token obtained from tm.
// If fn returns an error matching ErrUnauthorized, DoWithRetry invalidates the
// cached token, requests a fresh token, and retries fn at most once (ADR-005).
func DoWithRetry(
	ctx context.Context,
	tm TokenManager,
	installationID int64,
	fn func(ctx context.Context, token string) error,
) error {
	if ctx == nil {
		return fmt.Errorf("%w: context is required", ErrInvalidInput)
	}
	if tm == nil {
		return fmt.Errorf("%w: token manager is required", ErrInvalidInput)
	}
	if installationID <= 0 {
		return fmt.Errorf("%w: installation_id must be > 0", ErrInvalidInput)
	}
	if fn == nil {
		return fmt.Errorf("%w: callback function is required", ErrInvalidInput)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	token, err := tm.Token(ctx, installationID)
	if err != nil {
		return err
	}

	err = fn(ctx, token)
	if err == nil || !errors.Is(err, ErrUnauthorized) {
		return err
	}

	tm.Invalidate(installationID)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}

	freshToken, err := tm.Token(ctx, installationID)
	if err != nil {
		return err
	}

	return fn(ctx, freshToken)
}
