package ucs

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"
)

// ErrUnavailable marks a transient read failure eligible for retry.
// Adapters must classify the underlying transport or storage error.
var ErrUnavailable = errors.New("configuration temporarily unavailable")

// ErrInvalidReadPolicy identifies a ReadPolicy that is neither the zero value
// nor a valid configuration of a retrying read.
var ErrInvalidReadPolicy = errors.New("invalid read policy")

// The backoff between two attempts of one read starts at base, doubles after
// every attempt and never exceeds cap.
const (
	backoffBase = 20 * time.Millisecond
	backoffCap  = 200 * time.Millisecond
)

// ReadPolicy bounds an entire Resolve call, including its initial attempt and
// the waits between attempts: Timeout bounds the whole call, AttemptTimeout
// each attempt, and MaxAttempts is how many attempts one call may make.
//
// An attempt is retried while it fails wrapping ErrUnavailable or ends with
// the deadline of its own AttemptTimeout, and while attempts and Timeout
// remain. Any other error ends the call, as does the end of Timeout or of the
// caller's context. Before every retry the reader sleeps for a uniformly
// random duration from zero up to the current backoff window: full jitter, so
// that callers that failed together do not retry together. The window starts
// at 20 ms, doubles after every attempt and is capped at 200 ms.
//
// The zero value is not a usable policy: Normalized replaces it with
// DefaultReadPolicy.
type ReadPolicy struct {
	Timeout        time.Duration
	AttemptTimeout time.Duration
	MaxAttempts    int
}

// DefaultReadPolicy returns the shared defaults for UCS library and command readers.
func DefaultReadPolicy() ReadPolicy {
	return ReadPolicy{Timeout: 2 * time.Second, AttemptTimeout: 600 * time.Millisecond, MaxAttempts: 3}
}

// Normalized returns the policy to apply for p: DefaultReadPolicy for the zero
// value, and otherwise p itself. It returns an error wrapping
// ErrInvalidReadPolicy when Timeout or AttemptTimeout is not positive,
// MaxAttempts is below one, or AttemptTimeout exceeds Timeout, which would
// leave an attempt able to outlast the call it belongs to.
//
// Every constructor that accepts a ReadPolicy, and WithReadPolicy and Retry,
// normalizes it through this one method.
func (p ReadPolicy) Normalized() (ReadPolicy, error) {
	if p == (ReadPolicy{}) {
		return DefaultReadPolicy(), nil
	}

	switch {
	case p.Timeout <= 0:
		return ReadPolicy{}, fmt.Errorf("%w: timeout %s is not positive", ErrInvalidReadPolicy, p.Timeout)
	case p.AttemptTimeout <= 0:
		return ReadPolicy{}, fmt.Errorf("%w: attempt timeout %s is not positive", ErrInvalidReadPolicy, p.AttemptTimeout)
	case p.MaxAttempts < 1:
		return ReadPolicy{}, fmt.Errorf("%w: %d attempts is below one", ErrInvalidReadPolicy, p.MaxAttempts)
	case p.AttemptTimeout > p.Timeout:
		return ReadPolicy{}, fmt.Errorf("%w: attempt timeout %s exceeds timeout %s", ErrInvalidReadPolicy, p.AttemptTimeout, p.Timeout)
	}

	return p, nil
}

// Attempt is one try of a read. It must return as soon as the context it
// receives ends, with that context's error or with one wrapping it.
type Attempt func(ctx context.Context) (Snapshot, error)

// Retry calls attempt under the policy until one attempt succeeds, one fails
// for a reason the policy does not retry, the attempts or Timeout run out, or
// ctx ends; ReadPolicy describes which failures are retried.
//
// Retry returns the error of the attempt that ended the call. When Timeout or
// ctx ends the call, that error wraps the error of ctx and keeps the error of
// the last attempt as its cause. A zero policy retries with DefaultReadPolicy;
// any other invalid policy returns the error of Normalized without calling
// attempt.
func (p ReadPolicy) Retry(ctx context.Context, attempt Attempt) (Snapshot, error) {
	policy, err := p.Normalized()
	if err != nil {
		return Snapshot{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, policy.Timeout)
	defer cancel()

	delay := backoffBase

	for tries := 1; ; tries++ {
		if err := ctx.Err(); err != nil {
			return Snapshot{}, err
		}

		snapshot, err := attemptBounded(ctx, policy.AttemptTimeout, attempt)
		if err == nil {
			return snapshot, nil
		}

		if ctx.Err() != nil || tries == policy.MaxAttempts || !retryable(err) {
			return Snapshot{}, err
		}

		timer := time.NewTimer(rand.N(delay)) //nolint:gosec // G404: backoff jitter need not be unpredictable
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return Snapshot{}, ended(ctx.Err(), err)
		}

		delay = min(2*delay, backoffCap)
	}
}

// retryable reports whether the policy retries a call that ended with err.
func retryable(err error) bool {
	return errors.Is(err, ErrUnavailable) || errors.Is(err, context.DeadlineExceeded)
}

// attemptBounded runs one attempt under its own deadline and classifies the
// outcome: the error of ctx when ctx ended during the attempt, the attempt's
// error, or the attempt deadline when the attempt outlived it.
func attemptBounded(ctx context.Context, timeout time.Duration, attempt Attempt) (Snapshot, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	snapshot, err := attempt(attemptCtx)
	expired := attemptCtx.Err()

	cancel()

	if ctx.Err() != nil {
		return Snapshot{}, ended(ctx.Err(), err)
	}

	if err == nil {
		err = expired
	}

	return snapshot, err
}

// ended returns the error that ends a call when its context ends, keeping the
// cause of the last attempt unless that cause is the context error itself.
func ended(ctxErr, cause error) error {
	if cause == nil || cause == ctxErr { //nolint:errorlint // identity is the point: a cause that merely wraps the context error still carries something else to keep
		return ctxErr
	}

	return fmt.Errorf("%w: %w", ctxErr, cause)
}

type boundedReader struct {
	reader Reader
	policy ReadPolicy
}

// WithReadPolicy wraps a reader so that its Resolve calls are retried and
// bounded under the policy. Wrap once at the retry-owning boundary.
//
// A zero policy means DefaultReadPolicy. Any other policy that Normalized
// rejects makes WithReadPolicy return an error wrapping ErrInvalidReadPolicy
// instead of a reader.
func WithReadPolicy(reader Reader, policy ReadPolicy) (Reader, error) {
	if reader == nil {
		return nil, errors.New("reader is required")
	}

	normalized, err := policy.Normalized()
	if err != nil {
		return nil, err
	}

	return &boundedReader{reader: reader, policy: normalized}, nil
}

func (r *boundedReader) Resolve(ctx context.Context, s Selector) (Snapshot, error) {
	return r.policy.Retry(ctx, func(ctx context.Context) (Snapshot, error) {
		return r.reader.Resolve(ctx, s)
	})
}
