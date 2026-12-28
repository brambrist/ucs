package ucs_test

import (
	"context"
	"errors"
	"testing"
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
		{"total expires", time.Millisecond, time.Second, 1},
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
