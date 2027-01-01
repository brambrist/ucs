package ucs_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/brambrist/ucs"
)

type readFunc func(context.Context, ucs.Selector) (ucs.Snapshot, error)

func (f readFunc) Resolve(ctx context.Context, s ucs.Selector) (ucs.Snapshot, error) {
	return f(ctx, s)
}

func TestReadPolicyAttempts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		first     error
		recover   bool
		wantCalls int
		wantErr   error
	}{
		{"transient recovery", ucs.ErrUnavailable, true, 2, nil},
		{"persistent unavailability", ucs.ErrUnavailable, false, 3, ucs.ErrUnavailable},
		{"invalid selector", ucs.ErrInvalidSelector, false, 1, ucs.ErrInvalidSelector},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0

			r, err := ucs.WithReadPolicy(readFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
				calls++
				if tc.recover && calls > 1 {
					return ucs.Snapshot{Revision: 7}, nil
				}

				return ucs.Snapshot{}, tc.first
			}), ucs.DefaultReadPolicy())
			if err != nil {
				t.Fatal(err)
			}

			got, err := r.Resolve(context.Background(), ucs.Selector{Application: "test"})
			if calls != tc.wantCalls || !errors.Is(err, tc.wantErr) || (err == nil && got.Revision != 7) {
				t.Fatalf("got %d calls, revision %d, error %v", calls, got.Revision, err)
			}
		})
	}
}

func TestReadPolicyDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name              string
		total, perAttempt time.Duration
		wantCalls         int
	}{
		{"attempt expires", time.Second, time.Millisecond, 2},
		{"total expires", time.Millisecond, time.Millisecond, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0

			r, err := ucs.WithReadPolicy(readFunc(func(ctx context.Context, _ ucs.Selector) (ucs.Snapshot, error) {
				calls++

				<-ctx.Done()

				return ucs.Snapshot{}, ctx.Err()
			}), ucs.ReadPolicy{Timeout: tc.total, AttemptTimeout: tc.perAttempt, MaxAttempts: 2})
			if err != nil {
				t.Fatal(err)
			}

			_, err = r.Resolve(context.Background(), ucs.Selector{Application: "test"})
			if calls != tc.wantCalls || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("got %d calls and %v", calls, err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			_, err = r.Resolve(ctx, ucs.Selector{})
			if calls != tc.wantCalls || !errors.Is(err, context.Canceled) {
				t.Fatalf("after cancellation got %d calls and %v", calls, err)
			}
		})
	}
}

// One validation for every constructor: the zero value is the default policy,
// and a policy that would let an attempt outlast its call is rejected.
func TestReadPolicyNormalized(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		policy  ucs.ReadPolicy
		want    ucs.ReadPolicy
		invalid bool
	}{
		{"zero is the default", ucs.ReadPolicy{}, ucs.DefaultReadPolicy(), false},
		{"valid", ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: time.Second, MaxAttempts: 1}, ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: time.Second, MaxAttempts: 1}, false},
		{"attempt equals call", ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: time.Second, MaxAttempts: 3}, ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: time.Second, MaxAttempts: 3}, false},
		{"zero timeout", ucs.ReadPolicy{AttemptTimeout: time.Second, MaxAttempts: 1}, ucs.ReadPolicy{}, true},
		{"negative timeout", ucs.ReadPolicy{Timeout: -time.Second, AttemptTimeout: time.Second, MaxAttempts: 1}, ucs.ReadPolicy{}, true},
		{"zero attempt timeout", ucs.ReadPolicy{Timeout: time.Second, MaxAttempts: 1}, ucs.ReadPolicy{}, true},
		{"no attempts", ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: time.Second}, ucs.ReadPolicy{}, true},
		{"negative attempts", ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: time.Second, MaxAttempts: -1}, ucs.ReadPolicy{}, true},
		{"attempt outlasts call", ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: 2 * time.Second, MaxAttempts: 1}, ucs.ReadPolicy{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := tc.policy.Normalized()
			if tc.invalid {
				if !errors.Is(err, ucs.ErrInvalidReadPolicy) || got != (ucs.ReadPolicy{}) {
					t.Fatalf("got %v and %v, want ErrInvalidReadPolicy and a zero policy", got, err)
				}

				return
			}

			if err != nil || got != tc.want {
				t.Fatalf("got %v and %v, want %v", got, err, tc.want)
			}

			if again, err := got.Normalized(); err != nil || again != got {
				t.Fatalf("normalizing is not idempotent: %v, %v", again, err)
			}
		})
	}
}

func TestWithReadPolicyValidation(t *testing.T) {
	t.Parallel()

	reader := readFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) { return ucs.Snapshot{}, ucs.ErrUnavailable })

	if _, err := ucs.WithReadPolicy(nil, ucs.ReadPolicy{}); err == nil {
		t.Fatal("a nil reader was wrapped")
	}

	if _, err := ucs.WithReadPolicy(reader, ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: 2 * time.Second, MaxAttempts: 1}); !errors.Is(err, ucs.ErrInvalidReadPolicy) {
		t.Fatalf("invalid policy: got %v, want ErrInvalidReadPolicy", err)
	}
	// A zero policy now means the default instead of an error.
	calls := 0
	counting := readFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
		calls++
		return ucs.Snapshot{}, ucs.ErrUnavailable
	})

	r, err := ucs.WithReadPolicy(counting, ucs.ReadPolicy{})
	if err != nil {
		t.Fatal(err)
	}

	_, err = r.Resolve(t.Context(), ucs.Selector{})
	if calls != ucs.DefaultReadPolicy().MaxAttempts || !errors.Is(err, ucs.ErrUnavailable) {
		t.Fatalf("zero policy: %d calls, %v", calls, err)
	}
}

var errBackend = errors.New("backend down")

// When the overall deadline or the caller ends a read, the error keeps the
// cause of the last attempt instead of reducing to the context error.
func TestRetryKeepsCauseWhenDeadlineWins(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		policy   ucs.ReadPolicy
		blocking bool // the attempt reports its context's error rather than its own
		canceled bool // the caller cancels while an attempt is in flight
	}{
		{"deadline during the backoff", ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: time.Second, MaxAttempts: 1_000_000}, false, false},
		{"deadline during the attempt", ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: time.Second, MaxAttempts: 10}, true, false},
		{"cancellation during the attempt", ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: time.Second, MaxAttempts: 10}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				calls := 0
				_, err := tc.policy.Retry(ctx, func(ctx context.Context) (ucs.Snapshot, error) {
					calls++
					if tc.canceled && calls == 2 {
						cancel()
					}

					if tc.blocking {
						<-ctx.Done()
						return ucs.Snapshot{}, fmt.Errorf("%w: %w", ctx.Err(), errBackend)
					}

					return ucs.Snapshot{}, fmt.Errorf("%w: %w", ucs.ErrUnavailable, errBackend)
				})

				want := context.DeadlineExceeded
				if tc.canceled {
					want = context.Canceled
				}

				if calls < 1 || (tc.canceled && calls != 2) || !errors.Is(err, want) || !errors.Is(err, errBackend) || !strings.Contains(err.Error(), "backend down") {
					t.Fatalf("after %d attempts, error %v does not carry %v and the cause", calls, err, want)
				}

				if !tc.blocking && !errors.Is(err, ucs.ErrUnavailable) {
					t.Fatalf("error %v lost ErrUnavailable", err)
				}
			})
		})
	}
}

// A deadline that ends a read whose attempts only reported their own context
// reports just that, without a duplicated message.
func TestRetryDeadlineWithoutOtherCause(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		policy := ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: time.Second, MaxAttempts: 3}

		_, err := policy.Retry(t.Context(), func(ctx context.Context) (ucs.Snapshot, error) {
			<-ctx.Done()
			return ucs.Snapshot{}, ctx.Err()
		})
		if !errors.Is(err, context.DeadlineExceeded) || err.Error() != context.DeadlineExceeded.Error() {
			t.Fatalf("got %q, want exactly the deadline error", err)
		}
	})
}

// The backoff between attempts starts at 20 ms, doubles and is capped at
// 200 ms; each wait lies inside the window of its attempt.
func TestRetryBackoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var starts []time.Time

		policy := ucs.ReadPolicy{Timeout: time.Hour, AttemptTimeout: time.Second, MaxAttempts: 8}

		_, err := policy.Retry(t.Context(), func(context.Context) (ucs.Snapshot, error) {
			starts = append(starts, time.Now())
			return ucs.Snapshot{}, ucs.ErrUnavailable
		})
		if !errors.Is(err, ucs.ErrUnavailable) || len(starts) != 8 {
			t.Fatalf("%d attempts, err %v", len(starts), err)
		}

		for window := 20 * time.Millisecond; len(starts) > 1; window = min(2*window, 200*time.Millisecond) {
			wait := starts[1].Sub(starts[0])
			if wait < 0 || wait >= window {
				t.Fatalf("wait %v lies outside [0, %s)", wait, window)
			}

			starts = starts[1:]
		}
	})
}

func TestRetryInvalidPolicyNeverAttempts(t *testing.T) {
	t.Parallel()

	calls := 0

	_, err := ucs.ReadPolicy{MaxAttempts: 1}.Retry(t.Context(), func(context.Context) (ucs.Snapshot, error) {
		calls++
		return ucs.Snapshot{}, nil
	})
	if !errors.Is(err, ucs.ErrInvalidReadPolicy) || calls != 0 {
		t.Fatalf("got %v after %d calls", err, calls)
	}
}

// Retry and WithReadPolicy share one loop: the wrapper retries a reader the
// same way Retry retries an attempt.
func TestRetryAndWithReadPolicyAgree(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		failures  error
		wantCalls int
	}{
		{"recovers", fmt.Errorf("%w: once", ucs.ErrUnavailable), 4},
		{"attempt deadline", context.DeadlineExceeded, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				policy := ucs.ReadPolicy{Timeout: time.Hour, AttemptTimeout: time.Second, MaxAttempts: 5}
				direct, wrapped := 0, 0

				_, err := policy.Retry(t.Context(), func(context.Context) (ucs.Snapshot, error) {
					direct++
					if direct <= tc.wantCalls-1 {
						return ucs.Snapshot{}, tc.failures
					}

					return ucs.Snapshot{Revision: 1}, nil
				})
				if err != nil || direct != tc.wantCalls {
					t.Fatalf("Retry: %d calls, %v", direct, err)
				}

				r, err := ucs.WithReadPolicy(readFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
					wrapped++
					if wrapped <= tc.wantCalls-1 {
						return ucs.Snapshot{}, tc.failures
					}

					return ucs.Snapshot{Revision: 1}, nil
				}), policy)
				if err != nil {
					t.Fatal(err)
				}

				if _, err := r.Resolve(t.Context(), ucs.Selector{}); err != nil || wrapped != tc.wantCalls {
					t.Fatalf("WithReadPolicy: %d calls, %v", wrapped, err)
				}
			})
		})
	}
}
