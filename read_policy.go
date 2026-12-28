package ucs

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"
)

// ErrUnavailable marks a transient read failure eligible for retry.
// Adapters must classify the underlying transport or storage error.
var ErrUnavailable = errors.New("configuration temporarily unavailable")

// ReadPolicy bounds an entire Resolve call, including its initial attempt and waits.
type ReadPolicy struct {
	Timeout        time.Duration
	AttemptTimeout time.Duration
	MaxAttempts    int
}

// DefaultReadPolicy returns the shared defaults for UCS library and command readers.
func DefaultReadPolicy() ReadPolicy {
	return ReadPolicy{Timeout: 2 * time.Second, AttemptTimeout: 600 * time.Millisecond, MaxAttempts: 3}
}

type boundedReader struct {
	reader Reader
	policy ReadPolicy
}

// WithReadPolicy wraps a context-aware reader. Wrap once at the retry-owning boundary.
func WithReadPolicy(reader Reader, policy ReadPolicy) (Reader, error) {
	if reader == nil {
		return nil, errors.New("reader is required")
	}
	if policy.Timeout <= 0 || policy.AttemptTimeout <= 0 || policy.MaxAttempts < 1 {
		return nil, errors.New("read timeouts and max attempts must be positive")
	}
	return &boundedReader{reader: reader, policy: policy}, nil
}

func (r *boundedReader) Resolve(ctx context.Context, s Selector) (Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, r.policy.Timeout)
	defer cancel()
	delay := 20 * time.Millisecond
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return Snapshot{}, err
		}
		attemptCtx, stop := context.WithTimeout(ctx, r.policy.AttemptTimeout)
		snapshot, err := r.reader.Resolve(attemptCtx, s)
		attemptErr := attemptCtx.Err()
		stop()
		if ctx.Err() != nil {
			return Snapshot{}, ctx.Err()
		}
		if err == nil {
			err = attemptErr
		}
		if err == nil {
			return snapshot, nil
		}
		if attempt == r.policy.MaxAttempts || (!errors.Is(err, ErrUnavailable) && !errors.Is(err, context.DeadlineExceeded)) {
			return Snapshot{}, err
		}
		timer := time.NewTimer(rand.N(delay)) //nolint:gosec // jitter for the retry backoff need not be unpredictable
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return Snapshot{}, ctx.Err()
		}
		delay = min(2*delay, 200*time.Millisecond)
	}
}
