package retry

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Config defines retry behavior with exponential backoff.
// Matches Infisical's retry pattern: 3 attempts, 200ms base, 5s max.
type Config struct {
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
}

// DefaultConfig returns standard retry configuration.
// Based on industry best practices (Infisical, cloud SDK defaults).
func DefaultConfig() Config {
	return Config{
		MaxAttempts: 3,
		BaseDelay:   200 * time.Millisecond,
		MaxDelay:    5 * time.Second,
	}
}

// WithRetry executes fn with exponential backoff retry logic.
// Retries on any error except one marked with Permanent, with delays: 200ms, 400ms, 800ms (capped at maxDelay).
//
// Context cancellation is respected - returns immediately if ctx.Done().
//
// Example:
//
//	err := retry.WithRetry(ctx, retry.DefaultConfig(), func() error {
//	    return fetchFromAPI()
//	})
func WithRetry(ctx context.Context, cfg Config, fn func() error) error {
	var lastErr error

	for attempt := 0; attempt < cfg.MaxAttempts; attempt++ {
		lastErr = fn()
		if lastErr == nil {
			return nil
		}
		var perm *permanentError
		if errors.As(lastErr, &perm) {
			return perm.err
		}

		// Don't sleep after last attempt
		if attempt < cfg.MaxAttempts-1 {
			// Exponential backoff: baseDelay * 2^attempt, capped at maxDelay
			delay := cfg.BaseDelay * (1 << uint(attempt))
			if delay > cfg.MaxDelay {
				delay = cfg.MaxDelay
			}

			// Respect context cancellation during delay
			select {
			case <-time.After(delay):
				// Continue to next attempt
			case <-ctx.Done():
				return fmt.Errorf("retry canceled: %w", ctx.Err())
			}
		}
	}

	return fmt.Errorf("failed after %d attempts: %w", cfg.MaxAttempts, lastErr)
}

type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// Permanent marks err as one that retrying cannot fix. WithRetry returns it (unwrapped)
// immediately instead of retrying.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err: err}
}
