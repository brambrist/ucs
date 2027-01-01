package store

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type revisionKey struct {
	app    string
	number int64
}
type snapshot struct {
	heads     map[string]Head
	revisions map[revisionKey]Revision
	failPrune error
}

func (s *snapshot) Head(app string) (Head, error) { return s.heads[app], nil }
func (s *snapshot) Revision(app string, n int64) (Revision, error) {
	v, ok := s.revisions[revisionKey{app, n}]
	if !ok {
		return Revision{}, ErrMissing
	}

	v.YAML = bytes.Clone(v.YAML)

	return v, nil
}

func (s *snapshot) ListRevisions(app string) ([]RevisionMetadata, error) {
	var versions []RevisionMetadata

	for key, revision := range s.revisions {
		if key.app == app {
			versions = append(versions, revision.Metadata())
		}
	}

	slices.SortFunc(versions, func(a, b RevisionMetadata) int { return cmp.Compare(b.Number, a.Number) })

	return versions, nil
}

func (s *snapshot) AdvanceHead(app string, expected int64, next Head) error {
	if s.heads[app].Number != expected {
		return ErrConflict
	}

	s.heads[app] = next

	return nil
}

func (s *snapshot) InsertRevision(v Revision) error {
	k := revisionKey{v.Application, v.Number}
	if _, ok := s.revisions[k]; ok {
		return ErrConflict
	}

	v.YAML = bytes.Clone(v.YAML)
	s.revisions[k] = v

	return nil
}

func (s *snapshot) PruneThrough(app string, n int64) error {
	if s.failPrune != nil {
		return s.failPrune
	}

	for k := range s.revisions {
		if k.app == app && k.number <= n {
			delete(s.revisions, k)
		}
	}

	return nil
}

// memoryTransactions commits a staged snapshot and then reports afterCommit,
// which is how an acknowledgement can be lost after a commit took effect.
type memoryTransactions struct {
	mu sync.Mutex
	snapshot
	calls       int
	afterCommit error
}

func (db *memoryTransactions) WithinTransaction(ctx context.Context, fn func(Transaction) error) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	db.calls++

	staged := snapshot{maps.Clone(db.heads), maps.Clone(db.revisions), db.failPrune}
	if err := fn(&staged); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	db.snapshot = staged

	return db.afterCommit
}

func setup(t *testing.T, keep int64) (*Repository, *memoryTransactions, Mutation) {
	t.Helper()

	data, err := os.ReadFile("../../testdata/checkout.yaml")
	if err != nil {
		t.Fatal(err)
	}

	db := &memoryTransactions{snapshot: snapshot{heads: make(map[string]Head), revisions: make(map[revisionKey]Revision)}}

	r, err := NewRepository(db, keep, time.Second)
	if err != nil {
		t.Fatal(err)
	}

	return r, db, Mutation{Application: "checkout", Actor: "ops", Operation: Create, YAML: data}
}

func TestRevisionLifecycle(t *testing.T) {
	r, _, m := setup(t, 3)
	ctx := context.Background()
	publish := func(want int64) {
		t.Helper()

		if got, err := r.Publish(ctx, m); err != nil || got != want {
			t.Fatalf("%s: got revision %d, error %v", m.Operation, got, err)
		}
	}
	publish(1)

	m.Operation, m.Expected = Update, 1
	m.YAML = bytes.Replace(m.YAML, []byte("retries: 3"), []byte("retries: 4"), 1)
	v2 := bytes.Clone(m.YAML)

	publish(2)

	m.Operation, m.Expected, m.YAML = Delete, 2, nil

	publish(3)

	if _, err := r.Current(ctx, m.Application); !errors.Is(err, ErrMissing) {
		t.Fatalf("deleted head: %v", err)
	}

	if v, err := r.Version(ctx, m.Application, 3); err != nil || !v.Deleted || len(v.YAML) != 0 {
		t.Fatalf("tombstone: %+v %v", v, err)
	}

	m.Operation, m.Expected, m.YAML = Create, 0, bytes.Replace(v2, []byte("retries: 4"), []byte("retries: 5"), 1)

	publish(4)

	m.Operation, m.Expected, m.YAML, m.Target = Rollback, 4, nil, 3
	if _, err := r.Publish(ctx, m); !errors.Is(err, ErrTombstone) {
		t.Fatalf("rollback to tombstone: %v", err)
	}

	m.Target = 2

	publish(5)

	if _, err := r.Version(ctx, m.Application, 2); !errors.Is(err, ErrMissing) {
		t.Fatalf("pruned version: %v", err)
	}

	for n := int64(3); n <= 5; n++ {
		if _, err := r.Version(ctx, m.Application, n); err != nil {
			t.Fatal(err)
		}
	}

	v, err := r.Current(ctx, m.Application)
	if err != nil || v.Number != 5 || v.Operation != "rollback" || v.Actor != "ops" || v.RollbackFrom != 2 || v.CreatedAt.IsZero() || !bytes.Equal(v.YAML, v2) {
		t.Fatalf("unexpected rollback: %+v, %v", v, err)
	}
}

func TestConcurrentPublications(t *testing.T) {
	r, _, m := setup(t, 3)
	ctx := context.Background()

	for _, op := range []Operation{Create, Update} {
		m.Operation = op
		results := make(chan error, 2)

		for range 2 {
			go func(candidate Mutation) { _, err := r.Publish(ctx, candidate); results <- err }(m)
		}

		first, second := <-results, <-results
		if first == nil {
			first, second = second, first
		}

		if second != nil || !errors.Is(first, ErrConflict) {
			t.Fatalf("%s race: %v, %v", op, first, second)
		}

		m.Expected++
	}
}

func TestPublicationFailureBoundaries(t *testing.T) {
	r, db, m := setup(t, 1)
	ctx := context.Background()
	invalid := m
	invalid.YAML = []byte("schema: {}")
	wrongApp := m

	wrongApp.Application = "other"
	for _, candidate := range []Mutation{invalid, wrongApp} {
		if _, err := r.Publish(ctx, candidate); err == nil || db.calls != 0 {
			t.Fatal("invalid source entered a transaction")
		}
	}

	if _, err := r.Publish(ctx, m); err != nil {
		t.Fatal(err)
	}

	m.Operation, m.Expected = Update, 1

	db.failPrune = errors.New("prune failed")
	if _, err := r.Publish(ctx, m); !errors.Is(err, db.failPrune) {
		t.Fatal(err)
	}

	if v, err := r.Current(ctx, m.Application); err != nil || v.Number != 1 {
		t.Fatalf("partial head after abort: %d, %v", v.Number, err)
	}

	if _, err := r.Version(ctx, m.Application, 2); !errors.Is(err, ErrMissing) {
		t.Fatalf("orphaned revision: %v", err)
	}

	db.failPrune = nil

	db.afterCommit = errors.New("commit acknowledgement lost")
	if n, err := r.Publish(ctx, m); n != 0 || !errors.Is(err, db.afterCommit) {
		t.Fatalf("ambiguous response: %d, %v", n, err)
	}

	db.afterCommit = nil

	if _, err := r.Publish(ctx, m); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale retry: %v", err)
	}

	if v, err := r.Current(ctx, m.Application); err != nil || v.Number != 2 {
		t.Fatalf("reconciled head: %d, %v", v.Number, err)
	}
}

func TestIndeterminateCommit(t *testing.T) {
	t.Parallel()

	cause := errors.New("connection lost")

	var err error = &IndeterminateCommit{Revision: 7, Err: cause}
	if got, want := err.Error(), "revision 7 commit is unconfirmed; re-read the head before retrying: connection lost"; got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}

	if !errors.Is(err, ErrCommitIndeterminate) {
		t.Fatal("errors.Is does not report ErrCommitIndeterminate")
	}

	if !errors.Is(err, cause) {
		t.Fatal("errors.Is does not reach the cause through Unwrap")
	}

	var commit *IndeterminateCommit
	if !errors.As(fmt.Errorf("publish: %w", err), &commit) || commit == nil || commit.Revision != 7 {
		t.Fatalf("errors.As through a wrapper = %+v, want revision 7", commit)
	}
	// The value form reports the sentinel as well.
	if !errors.Is(IndeterminateCommit{Revision: 7, Err: cause}, ErrCommitIndeterminate) {
		t.Fatal("errors.Is does not report ErrCommitIndeterminate for a value")
	}

	expired := &IndeterminateCommit{Revision: 7, Err: errors.Join(context.DeadlineExceeded, cause)}
	if !errors.Is(expired, context.DeadlineExceeded) || !errors.Is(expired, cause) || strings.Contains(expired.Error(), "\n") {
		t.Fatalf("joined causes are not kept reachable on one line: %q", expired.Error())
	}
}

// TestPublicationReportsUnconfirmedCommit checks that a publication whose
// commit the database does not confirm returns the revision it attempted.
func TestPublicationReportsUnconfirmedCommit(t *testing.T) {
	// Retention one makes every publication after the first run the prune.
	r, db, m := setup(t, 1)

	ctx := context.Background()
	if _, err := r.Publish(ctx, m); err != nil {
		t.Fatal(err)
	}

	cause := errors.New("acknowledgement lost")
	db.afterCommit = errors.Join(ErrCommitIndeterminate, cause)
	m.Operation, m.Expected = Update, 1
	n, err := r.Publish(ctx, m)

	var commit *IndeterminateCommit
	if n != 0 || !errors.Is(err, ErrCommitIndeterminate) || !errors.Is(err, cause) || !errors.As(err, &commit) || commit.Revision != 2 {
		t.Fatalf("unconfirmed commit: revision %d, %v", n, err)
	}
	// The commit took effect: the caller re-reads, and a retry against the
	// revision it saw before conflicts.
	db.afterCommit = nil

	if v, err := r.Current(ctx, m.Application); err != nil || v.Number != 2 {
		t.Fatalf("head after the unconfirmed commit: %d, %v", v.Number, err)
	}

	if _, err := r.Publish(ctx, m); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale retry: %v", err)
	}
	// Any other failure is returned as it is, without a revision.
	db.failPrune = errors.New("prune failed")

	m.Expected = 2
	if _, err := r.Publish(ctx, m); !errors.Is(err, db.failPrune) || errors.As(err, &commit) {
		t.Fatalf("failure inside the transaction: %v", err)
	}
}

func TestSnapshotRevision(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		number int64
		want   uint64
	}{
		{1, 1},
		{42, 42},
		{math.MaxInt64, math.MaxInt64},
	} {
		if got, err := SnapshotRevision(test.number); err != nil || got != test.want {
			t.Errorf("SnapshotRevision(%d) = %d, %v; want %d and no error", test.number, got, err, test.want)
		}
	}

	for _, number := range []int64{0, -1, math.MinInt64} {
		got, err := SnapshotRevision(number)
		if got != 0 || err == nil || !strings.Contains(err.Error(), fmt.Sprint(number)) {
			t.Errorf("SnapshotRevision(%d) = %d, %v; want zero and an error naming the number", number, got, err)
		}
	}
}

func TestListVersions(t *testing.T) {
	r, _, m := setup(t, 3)

	ctx := context.Background()
	if _, err := r.ListVersions(ctx, m.Application); !errors.Is(err, ErrMissing) {
		t.Fatalf("versions of an application that was never created: %v", err)
	}

	for i := 0; i < 2; i++ {
		if _, err := r.Publish(ctx, m); err != nil {
			t.Fatal(err)
		}

		m.Operation, m.Expected = Update, m.Expected+1
	}

	versions, err := r.ListVersions(ctx, m.Application)
	if err != nil || len(versions) != 2 || versions[0].Number != 2 || versions[1].Number != 1 {
		t.Fatalf("unexpected history: %+v, %v", versions, err)
	}
}
