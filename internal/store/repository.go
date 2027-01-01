package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/source"
)

var (
	// ErrSchemaMissing reports an absent storage schema marker.
	ErrSchemaMissing = errors.New("MongoDB schema missing; run ucsctl schema apply")
	// ErrConflict reports a publication whose revision precondition no longer
	// holds, including a create for an application that already exists.
	ErrConflict = errors.New("revision precondition failed")
	// ErrMissing reports a revision that is absent or pruned, or an application
	// that was never created or is deleted. It is the same value as
	// ucs.ErrMissing.
	ErrMissing = ucs.ErrMissing
	// ErrScopeDeleted reports access to a configuration scope that was deleted.
	// Scope ids are namespace-wide, so the scope may have been deleted while
	// another application last used it.
	ErrScopeDeleted = errors.New("configuration scope is deleted")
	// ErrTombstone reports a rollback to a revision that is a tombstone.
	ErrTombstone = errors.New("cannot roll back to a tombstone")
	// ErrInvalidStorage reports a source document that cannot be stored as BSON.
	ErrInvalidStorage = errors.New("configuration cannot be stored as BSON")
	// ErrCommitIndeterminate reports a commit whose outcome MongoDB did not
	// confirm. Publication returns it as an IndeterminateCommit.
	ErrCommitIndeterminate = errors.New("MongoDB commit outcome is unconfirmed")
)

// IndeterminateCommit reports a revision commit whose outcome the database
// did not confirm. Revision is the revision the publication attempted; it may
// or may not be visible afterwards, so re-read the head before retrying the
// mutation. Err is the cause. Publish returns a *IndeterminateCommit, and the
// methods have value receivers: errors.Is matches both forms against
// ErrCommitIndeterminate, and errors.As extracts the pointer that Publish
// returns.
type IndeterminateCommit struct {
	Revision int64
	Err      error
}

func (e IndeterminateCommit) Error() string {
	causes := strings.ReplaceAll(e.Err.Error(), "\n", "; ")
	return fmt.Sprintf("revision %d commit is unconfirmed; re-read the head before retrying: %s", e.Revision, causes)
}

// Is reports ErrCommitIndeterminate for every unconfirmed commit.
func (e IndeterminateCommit) Is(target error) bool { return target == ErrCommitIndeterminate }

func (e IndeterminateCommit) Unwrap() error { return e.Err }

// Head is retained through deletion. Number zero represents an application never created.
type Head struct {
	Number  int64
	Deleted bool
}

// Revision is one retained revision of an application. Number counts from one;
// Actor, Operation and CreatedAt record its publication, CreatedAt in UTC;
// RollbackFrom is the revision a rollback copies and is zero otherwise. Deleted
// marks a tombstone, which carries no YAML.
type Revision struct {
	Application  string
	Number       int64
	Deleted      bool
	YAML         []byte
	Actor        string
	Operation    string
	CreatedAt    time.Time
	RollbackFrom int64
}

// SnapshotRevision converts a stored revision number into the unsigned form
// that snapshots and parsed sources carry. It returns an error for a number
// below one, which only corrupted storage can hold: Publish numbers revisions
// from one and archive validation rejects anything lower. Converting such a
// number directly would wrap into an enormous revision instead of failing.
func SnapshotRevision(number int64) (uint64, error) {
	if number < 1 {
		return 0, fmt.Errorf("stored revision number %d is not positive", number)
	}

	return uint64(number), nil
}

// RevisionMetadata describes a retained revision without its source document.
type RevisionMetadata struct {
	Number    int64     `json:"revision"`
	Deleted   bool      `json:"deleted"`
	Actor     string    `json:"actor"`
	Operation string    `json:"operation"`
	CreatedAt time.Time `json:"createdAt"`
}

// Metadata describes the revision without its source document, in the form the
// versions listing and the archives record it.
func (v Revision) Metadata() RevisionMetadata {
	return RevisionMetadata{Number: v.Number, Deleted: v.Deleted, Actor: v.Actor, Operation: v.Operation, CreatedAt: v.CreatedAt}
}

// Transaction is bound to a single database snapshot and its session context.
// Head returns the zero head for a never-created application. Revision returns
// ErrMissing for a missing or pruned version. AdvanceHead uses a revision
// precondition, including insert-if-absent when expected is zero.
type Transaction interface {
	Head(application string) (Head, error)
	Revision(application string, number int64) (Revision, error)
	ListRevisions(application string) ([]RevisionMetadata, error)
	AdvanceHead(application string, expected int64, next Head) error
	// InsertRevision stores the revision and serializes the transaction's
	// writes with every other write path of the database binding.
	InsertRevision(Revision) error
	PruneThrough(application string, number int64) error
}

// Transactions runs the callback in a snapshot transaction. The adapter may
// replay the callback on a transient transaction error. It must retry ambiguous
// commits on the same transaction and return nil only after confirmed commit;
// when it cannot confirm the outcome, the returned error wraps
// ErrCommitIndeterminate.
type Transactions interface {
	WithinTransaction(context.Context, func(Transaction) error) error
}

// Repository publishes and reads revisions on top of a Transactions
// implementation. It owns validation, revision numbering and retention; the
// database binding is injected.
//
// The zero value is not usable: call NewRepository.
type Repository struct {
	db      Transactions
	keep    int64
	timeout time.Duration
}

// NewRepository returns a Repository over db that retains the newest retention
// revisions of every application and bounds every operation it performs with
// timeout. It returns an error when db is nil, retention is below one or
// timeout is not positive.
func NewRepository(db Transactions, retention int64, timeout time.Duration) (*Repository, error) {
	if db == nil || retention < 1 || timeout <= 0 {
		return nil, errors.New("transactions, positive retention and a timeout are required")
	}

	return &Repository{db: db, keep: retention, timeout: timeout}, nil
}

// Operation is the kind of change a revision records.
type Operation string

// The kinds of change a revision can record. Create is the first revision of an
// application, Delete its tombstone, and Rollback a copy of an earlier revision.
const (
	Create   Operation = "create"
	Update   Operation = "update"
	Delete   Operation = "delete"
	Rollback Operation = "rollback"
)

// Mutation is one requested publication. Operation selects the kind of change;
// Expected is the revision the caller saw, zero only for Create; YAML is the
// complete source of a Create or Update; and Target is the revision a Rollback
// copies. Publish validates the combination before it opens a transaction.
type Mutation struct {
	Application, Actor string
	Operation          Operation
	Expected           int64  // Create uses zero (absence of a live head).
	YAML               []byte // Create and Update only.
	Target             int64  // Rollback only.
}

func (m Mutation) validate() error {
	if m.Application == "" || m.Actor == "" {
		return errors.New("application and actor are required")
	}

	if (m.Operation == Create && m.Expected != 0) || (m.Operation != Create && m.Expected < 1) {
		return errors.New("invalid revision precondition")
	}

	if (m.Operation == Rollback && m.Target < 1) || (m.Operation != Rollback && m.Target != 0) {
		return errors.New("invalid rollback target")
	}

	switch m.Operation {
	case Create, Update:
		src, err := source.Parse(m.YAML, 0)
		if err != nil {
			return err
		}

		if src.Application() != m.Application {
			return errors.New("source application differs from mutation application")
		}
	case Delete, Rollback:
		if len(m.YAML) != 0 {
			return errors.New("unexpected source document")
		}
	default:
		return fmt.Errorf("unknown operation %q", m.Operation)
	}

	return nil
}

// Publish validates before opening a transaction. Its result is zero on every
// error. When the database does not confirm the commit, the error is an
// IndeterminateCommit that names the revision the publication attempted; it may
// or may not be visible, so re-read before retrying. Rollback copies a retained
// version into a new revision and preserves the actor and target of the
// rollback.
func (r *Repository) Publish(ctx context.Context, m Mutation) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	if err := ctx.Err(); err != nil {
		return 0, err
	}

	if err := m.validate(); err != nil {
		return 0, err
	}

	at := time.Now().UTC()

	var candidate Revision

	err := r.db.WithinTransaction(ctx, func(tx Transaction) error {
		head, err := tx.Head(m.Application)
		if err != nil {
			return err
		}

		if m.Operation == Create {
			if head.Number != 0 && !head.Deleted {
				return ErrConflict
			}
		} else if head.Deleted || head.Number != m.Expected {
			return ErrConflict
		}

		if head.Number == math.MaxInt64 {
			return errors.New("revision numbers exhausted")
		}

		next := Revision{Application: m.Application, Number: head.Number + 1, Deleted: m.Operation == Delete, YAML: m.YAML, Actor: m.Actor, Operation: string(m.Operation), CreatedAt: at, RollbackFrom: m.Target}
		if m.Operation == Rollback {
			prev, err := tx.Revision(m.Application, m.Target)
			if err != nil {
				return err
			}

			if prev.Deleted {
				return ErrTombstone
			}

			next.YAML = prev.YAML
		}

		candidate = next
		if err := tx.AdvanceHead(m.Application, head.Number, Head{Number: next.Number, Deleted: next.Deleted}); err != nil {
			return err
		}

		if err := tx.InsertRevision(next); err != nil {
			return err
		}

		if cutoff := next.Number - r.keep; cutoff > 0 {
			if err := tx.PruneThrough(m.Application, cutoff); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return 0, unconfirmed(candidate.Number, err)
	}

	return candidate.Number, nil
}

// unconfirmed attaches the revision a publication attempted to an error that
// reports an unconfirmed commit, and returns every other error unchanged.
func unconfirmed(number int64, err error) error {
	if !errors.Is(err, ErrCommitIndeterminate) {
		return err
	}

	return &IndeterminateCommit{Revision: number, Err: err}
}

// Current reads the head and its source from the same snapshot.
func (r *Repository) Current(ctx context.Context, app string) (Revision, error) {
	return r.read(ctx, app, 0)
}

// Version includes retained tombstones and returns ErrMissing for pruned versions.
func (r *Repository) Version(ctx context.Context, app string, number int64) (Revision, error) {
	if number < 1 {
		return Revision{}, ErrMissing
	}

	return r.read(ctx, app, number)
}

// ListVersions reads the retained history, newest first, including tombstones.
func (r *Repository) ListVersions(ctx context.Context, app string) ([]RevisionMetadata, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	var versions []RevisionMetadata

	err := r.db.WithinTransaction(ctx, func(tx Transaction) error {
		var err error

		versions, err = tx.ListRevisions(app)
		if err == nil && len(versions) == 0 {
			return ErrMissing
		}

		return err
	})
	if err != nil {
		return nil, err
	}

	return versions, nil
}

func (r *Repository) read(ctx context.Context, app string, number int64) (Revision, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	var result Revision

	err := r.db.WithinTransaction(ctx, func(tx Transaction) error {
		target := number
		if target == 0 {
			h, err := tx.Head(app)
			if err != nil {
				return err
			}

			if h.Number == 0 || h.Deleted {
				return ErrMissing
			}

			target = h.Number
		}

		read := tx.Revision
		if current, ok := tx.(interface {
			CurrentRevision(string, int64) (Revision, error)
		}); number == 0 && ok {
			read = current.CurrentRevision
		}

		v, err := read(app, target)
		if err == nil {
			result = v
		}

		return err
	})
	if err != nil {
		return Revision{}, err
	}

	return result, nil
}
