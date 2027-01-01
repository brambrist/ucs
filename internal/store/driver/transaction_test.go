package driver

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/brambrist/ucs/internal/store"
)

// fakeSession is a txSession whose commits are scripted. It counts how often
// each method ran, so that a test can assert the protocol, not only the result.
type fakeSession struct {
	starts, commits, aborts, ends int
	commit                        func(attempt int) error
}

func (s *fakeSession) StartTransaction(...options.Lister[options.TransactionOptions]) error {
	s.starts++
	return nil
}

func (s *fakeSession) CommitTransaction(context.Context) error {
	s.commits++
	return s.commit(s.commits - 1)
}

func (s *fakeSession) AbortTransaction(context.Context) error {
	s.aborts++
	return nil
}

func (s *fakeSession) EndSession(context.Context) { s.ends++ }

// labeled returns a server error that carries the given labels.
func labeled(labels ...string) error {
	return mongo.CommandError{Code: 91, Message: "injected", Labels: labels}
}

func unknownCommit(int) error { return labeled("UnknownTransactionCommitResult") }

// once returns a function that fails on its first call only.
func once(err error) func(int) error {
	return func(run int) error { return map[int]error{0: err}[run] }
}

func TestRunTransaction(t *testing.T) {
	errBoom := errors.New("publication rejected")
	for _, test := range []struct {
		name string
		// commit scripts the result of the attempt-th commit.
		commit func(attempt int) error
		// callback scripts the result of the run-th callback run.
		callback func(run int) error
		// cancelInCallback cancels the request context inside the callback.
		cancelInCallback bool
		// cancelAtCommit is a commit attempt that cancels the request context
		// before it returns; zero cancels in none.
		cancelAtCommit int
		// want and check assert the result; check may look into the error.
		want  error
		check func(t *testing.T, err error)
		// runs is the number of callback runs.
		starts, commits, aborts, runs int
	}{
		{
			name:    "commits once",
			starts:  1,
			commits: 1,
			runs:    1,
		},
		{
			name:     "transient callback error replays the callback",
			callback: once(labeled("TransientTransactionError")),
			starts:   2,
			commits:  1,
			aborts:   1,
			runs:     2,
		},
		{
			name:     "namespace race replays the callback",
			callback: once(errNamespaceRace),
			starts:   2,
			commits:  1,
			aborts:   1,
			runs:     2,
		},
		{
			name:     "other callback error is returned",
			callback: func(int) error { return errBoom },
			want:     errBoom,
			starts:   1,
			aborts:   1,
			runs:     1,
		},
		{
			name: "unknown commit result retries the commit on the same session",
			commit: func(attempt int) error {
				if attempt < 2 {
					return unknownCommit(attempt)
				}

				return nil
			},
			// Nothing is aborted or replayed while the outcome is unknown.
			starts:  1,
			commits: 3,
			runs:    1,
		},
		{
			name:   "network error",
			commit: func(int) error { return labeled("NetworkError") },
			check: func(t *testing.T, err error) {
				var command mongo.CommandError
				if !errors.Is(err, store.ErrCommitIndeterminate) || !errors.As(err, &command) {
					t.Fatalf("network error = %v, want an unconfirmed commit that keeps its cause", err)
				}
			},
			starts:  1,
			commits: 1,
			runs:    1,
		},
		{
			name:           "context canceled during commit",
			commit:         unknownCommit,
			cancelAtCommit: 1,
			check: func(t *testing.T, err error) {
				if !errors.Is(err, store.ErrCommitIndeterminate) || !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled commit = %v, want an unconfirmed commit that keeps the context cause", err)
				}
			},
			starts:  1,
			commits: 2,
			runs:    1,
		},
		{
			name: "unknown commit result that timed out is not retried",
			commit: func(int) error {
				return mongo.CommandError{Code: 50, Message: "operation exceeded time limit", Labels: []string{"UnknownTransactionCommitResult"}}
			},
			check: func(t *testing.T, err error) {
				if !errors.Is(err, store.ErrCommitIndeterminate) {
					t.Fatalf("timed out commit = %v, want an unconfirmed commit", err)
				}
			},
			starts:  1,
			commits: 1,
			runs:    1,
		},
		{
			name: "transient commit error replays the transaction",
			commit: func(attempt int) error {
				switch attempt {
				case 0:
					return unknownCommit(attempt)
				case 1:
					return labeled("TransientTransactionError")
				}

				return nil
			},
			starts:  2,
			commits: 3,
			runs:    2,
		},
		{
			name:    "other commit error is returned",
			commit:  func(int) error { return errBoom },
			want:    errBoom,
			starts:  1,
			commits: 1,
			runs:    1,
		},
		{
			name:             "context canceled in the callback",
			cancelInCallback: true,
			check: func(t *testing.T, err error) {
				// The transaction never reached a commit, so nothing was
				// written and the outcome is known.
				if !errors.Is(err, context.Canceled) || errors.Is(err, store.ErrCommitIndeterminate) {
					t.Fatalf("canceled callback = %v, want the context error alone", err)
				}
			},
			starts: 1,
			aborts: 1,
			runs:   1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			s := &fakeSession{commit: func(attempt int) error {
				if attempt == test.cancelAtCommit && test.cancelAtCommit != 0 {
					cancel()
				}

				if test.commit == nil {
					return nil
				}

				return test.commit(attempt)
			}}
			runs := 0

			err := runTransaction(ctx, s, func(context.Context) error {
				run := runs
				runs++

				if test.cancelInCallback {
					cancel()
				}

				if test.callback == nil {
					return nil
				}

				return test.callback(run)
			})
			switch {
			case test.check != nil:
				test.check(t, err)
			case !errors.Is(err, test.want):
				t.Fatalf("runTransaction() = %v, want %v", err, test.want)
			}

			if s.starts != test.starts || s.commits != test.commits || s.aborts != test.aborts || runs != test.runs || s.ends != 0 {
				t.Fatalf("protocol: %d starts, %d commits, %d aborts, %d callback runs, %d ends; want %d, %d, %d, %d, 0",
					s.starts, s.commits, s.aborts, runs, s.ends, test.starts, test.commits, test.aborts, test.runs)
			}
		})
	}
}

func TestBackoff(t *testing.T) {
	for attempt := 0; attempt < 40; attempt++ {
		// The bound doubles from the base until it reaches the cap, which is
		// after five doublings; then it stays at the cap.
		bound := commitBackoffCap
		if attempt < 5 {
			bound = commitBackoffBase << attempt
		}

		for range 50 {
			if d := backoff(attempt); d < 0 || d >= bound {
				t.Fatalf("backoff(%d) = %v, want a pause below %v", attempt, d, bound)
			}
		}
	}

	seen := make(map[time.Duration]bool)
	for range 20 {
		seen[backoff(10)] = true
	}

	if len(seen) == 1 {
		t.Fatal("backoff always returns the same pause")
	}
}

func TestPause(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	if err := pause(ctx, time.Nanosecond); err != nil {
		t.Fatalf("pause on a live context = %v", err)
	}

	cancel()

	if err := pause(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("pause on a canceled context = %v, want the context error at once", err)
	}
}

func TestHasLabel(t *testing.T) {
	err := fmt.Errorf("commit: %w", labeled("UnknownTransactionCommitResult"))
	if !hasLabel(err, "UnknownTransactionCommitResult") || hasLabel(err, "TransientTransactionError") || hasLabel(nil, "UnknownTransactionCommitResult") {
		t.Fatal("hasLabel does not read the labels through a wrapper")
	}
}
