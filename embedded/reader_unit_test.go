package embedded

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/source"
)

// One classifier decides what a retrying caller may retry.
func TestTransientClassifier(t *testing.T) {
	t.Parallel()

	timeout := &net.OpError{Op: "read", Err: osTimeout{}}
	for _, tc := range []struct {
		name      string
		err       error
		transient bool
	}{
		{"nil", nil, false},
		{"plain", errors.New("plain"), false},
		{"network error", mongo.CommandError{Code: 6, Labels: []string{"NetworkError"}}, true},
		{"network error in a join", errors.Join(errors.New("x"), mongo.CommandError{Labels: []string{"NetworkError"}}), true},
		{"max time expired", mongo.CommandError{Code: 50, Message: "operation exceeded time limit", Labels: []string{"ExceededTimeLimitError"}}, true},
		{"net timeout", timeout, true},
		{"deadline", fmt.Errorf("find: %w", context.DeadlineExceeded), true},
		{"cancellation", context.Canceled, false},
		{"missing", store.ErrMissing, false},
		{"server error", mongo.CommandError{Code: 286, Message: "ChangeStreamHistoryLost"}, false},
		{"no documents", mongo.ErrNoDocuments, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := transient(tc.err)
			if errors.Is(got, ucs.ErrUnavailable) != tc.transient {
				t.Fatalf("transient(%v) = %v, want transient=%v", tc.err, got, tc.transient)
			}

			if tc.err == nil {
				if got != nil {
					t.Fatalf("nil became %v", got)
				}

				return
			}

			if !strings.Contains(got.Error(), tc.err.Error()) {
				t.Fatalf("transient(%v) lost the cause: %v", tc.err, got)
			}

			if again := transient(got); again.Error() != got.Error() {
				t.Fatalf("transient is not idempotent: %v then %v", got, again)
			}
		})
	}
}

type osTimeout struct{}

func (osTimeout) Error() string   { return "i/o timeout" }
func (osTimeout) Timeout() bool   { return true }
func (osTimeout) Temporary() bool { return true }

// Options defaults, and every invalid combination, are reported before any
// MongoDB client is touched.
func TestOptionsNormalized(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		options Options
		want    Options
		invalid bool
	}{
		{"zero", Options{}, Options{defaultMaxEntries, defaultMaxBytes, ucs.DefaultReadPolicy(), defaultStartupTimeout, nil}, false},
		{"explicit", Options{MaxEntries: 2, MaxBytes: 3, Policy: ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: time.Second, MaxAttempts: 1}, StartupTimeout: time.Second}, Options{2, 3, ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: time.Second, MaxAttempts: 1}, time.Second, nil}, false},
		{"negative entries", Options{MaxEntries: -1}, Options{}, true},
		{"negative bytes", Options{MaxBytes: -1}, Options{}, true},
		{"negative startup", Options{StartupTimeout: -time.Second}, Options{}, true},
		{"zero attempts", Options{Policy: ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: time.Second, MaxAttempts: 0}}, Options{}, true},
		{"attempt outlasts call", Options{Policy: ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: 2 * time.Second, MaxAttempts: 1}}, Options{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := tc.options.normalized()
			if tc.invalid {
				if err == nil || !strings.Contains(err.Error(), "embedded options") || got != (Options{}) {
					t.Fatalf("got %v and %v, want an embedded options error", got, err)
				}

				return
			}

			if err != nil || got != tc.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

// A missing database is reported before a selector or an options problem.
func TestOpenValidatesInOrder(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	for _, err := range []error{
		func() error { _, err := Open(ctx, nil, ucs.Selector{}, Options{MaxEntries: -1}); return err }(),
		func() error { _, err := Open(ctx, nil, ucs.Selector{Application: "a/b"}, Options{}); return err }(),
		func() error { _, err := OpenServer(ctx, nil, Options{MaxEntries: -1}); return err }(),
	} {
		if err == nil || !strings.Contains(err.Error(), "database required") {
			t.Fatalf("got %v, want the missing database reported first", err)
		}
	}
}

// A stored revision that does not parse is reported by application and
// revision, never as a transient failure.
func TestParseRevisionErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		issue   store.Revision
		want    []string
		invalid bool
	}{
		{"number below one", store.Revision{Application: "app", Number: 0, YAML: []byte("apiVersion: ucs/v1\n")}, []string{`application "app" revision 0`, "not positive"}, false},
		{"invalid YAML", store.Revision{Application: "app", Number: 3, YAML: []byte("apiVersion: ucs/v2\n")}, []string{`application "app" revision 3`, "apiVersion"}, true},
		{"other application", store.Revision{Application: "app", Number: 3, YAML: []byte("apiVersion: ucs/v1\napplication: other\nschema: {}\n")}, []string{`application "app" revision 3`, `"other"`}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := parseRevision(tc.issue)
			if err == nil || errors.Is(err, ucs.ErrUnavailable) || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("got %v, want a plain error", err)
			}

			if errors.Is(err, source.ErrInvalidSource) != tc.invalid {
				t.Fatalf("got %v, want ErrInvalidSource=%v", err, tc.invalid)
			}

			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q does not name %q", err, want)
				}
			}
		})
	}

	src, err := parseRevision(store.Revision{Application: "app", Number: 3, YAML: checkoutSource("app")})
	if err != nil || src.Application() != "app" {
		t.Fatalf("valid revision: %v", err)
	}

	snapshot, err := src.Resolve(context.Background(), ucs.Selector{Application: "app", Zone: "dc1", Host: "worker-01"})
	if err != nil || snapshot.Revision != 3 || !strings.Contains(string(snapshot.YAML), "timeoutMs: 500") {
		t.Fatalf("resolve: %d, %q, %v", snapshot.Revision, snapshot.YAML, err)
	}
}

// emitRevision emits a view per declared scope and stops at the first error.
func TestEmitRevision(t *testing.T) {
	t.Parallel()

	issue := store.Revision{Application: "app", Number: 2, YAML: checkoutSource("app")}

	var selectors []ucs.Selector

	err := emitRevision(context.Background(), issue, func(s ucs.Selector, snapshot ucs.Snapshot) error {
		selectors = append(selectors, s)

		if snapshot.Revision != 2 {
			t.Errorf("revision %d", snapshot.Revision)
		}

		return nil
	})
	if err != nil || len(selectors) != 3 {
		t.Fatalf("%v, %v", selectors, err)
	}

	stopped := errors.New("stop")
	if err := emitRevision(context.Background(), issue, func(ucs.Selector, ucs.Snapshot) error { return stopped }); !errors.Is(err, stopped) {
		t.Fatalf("got %v, want the emit error", err)
	}

	if err := emitRevision(context.Background(), store.Revision{Application: "app", Number: 2, YAML: []byte("x")}, func(ucs.Selector, ucs.Snapshot) error { return nil }); err == nil {
		t.Fatal("an invalid revision emitted views")
	}
}

func TestHistoryLost(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		err  error
		lost bool
	}{
		{"nil", nil, false},
		{"code 286", mongo.CommandError{Code: 286}, true},
		{"wrapped", fmt.Errorf("getMore: %w", mongo.CommandError{Code: 286}), true},
		{"label", mongo.CommandError{Code: 1, Labels: []string{"NonResumableChangeStreamError"}}, true},
		{"cursor not found", mongo.CommandError{Code: 43}, false},
		{"network", errors.New("connection reset"), false},
	} {
		if historyLost(tc.err) != tc.lost {
			t.Errorf("%s: historyLost(%v) = %v", tc.name, tc.err, !tc.lost)
		}
	}
}
