// Package driver binds the UCS revision repository to a MongoDB replica set.
//
// The adapter owns five collections. Their field names are part of the stored
// format and do not change:
//
//   - heads, one document per application: _id is the application and number
//     its latest revision. deleted and is_deleted carry the same value and are
//     true while the latest revision is a tombstone.
//   - revisions, one document per retained revision: application, number,
//     actor, operation, createdat, rollbackfrom and source, the native BSON
//     form of the YAML. A tombstone has deleted true and no source. A revision
//     pruned by retention keeps its fields and gains is_deleted true: it is
//     still history, but no longer a version that can be read or rolled back.
//   - config_fragments, the materialized current values: one document per
//     application, scope and parameter, with the revision that last wrote it.
//   - config_scopes, the scope tree, shared by every application.
//   - namespace, which holds the publication lock, the schema marker that
//     ApplySchema writes and the schema_version marker from MigrateLegacyReport.
//
// A fragment or a scope that is no longer used is not removed. It keeps its
// place and is marked is_deleted true, so scope ids and stored history stay
// stable. In short, deleted marks a delete tombstone, and is_deleted marks a
// pruned revision or a soft-deleted fragment or scope. The two names differ
// for historical reasons and are kept because stored data uses them.
package driver

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/brambrist/ucs/internal/store"
)

const (
	// cleanupTimeout bounds the work that must finish after a request ends:
	// aborting a transaction, ending its session and closing cursors.
	cleanupTimeout = 5 * time.Second
	// commitBackoffBase is the upper bound of the pause before the first retry
	// of a commit whose outcome is unknown. The bound doubles with every
	// further retry, up to commitBackoffCap.
	commitBackoffBase = 20 * time.Millisecond
	commitBackoffCap  = 500 * time.Millisecond
)

// errReplay tells runTransaction to run its callback again: the server
// confirmed that the transaction was aborted, so none of its writes took
// effect.
var errReplay = errors.New("transaction aborted by the server")

// Adapter binds the revision repository to the collections of one MongoDB
// database: heads, revisions, the namespace lock, scopes and fragments. It
// implements store.Transactions.
//
// The zero value is not usable: call New.
type Adapter struct {
	db                *mongo.Database
	heads             *mongo.Collection
	revisions         *mongo.Collection
	namespace         *mongo.Collection
	scopes, fragments *mongo.Collection
}

// New uses the caller's client and connection pool. Setup is a separate
// administrative step so read-only clients need no DDL permissions.
func New(db *mongo.Database) *Adapter {
	return &Adapter{
		db:        db,
		heads:     db.Collection("heads"),
		revisions: db.Collection("revisions"),
		namespace: db.Collection("namespace"),
		scopes:    db.Collection("config_scopes"),
		fragments: db.Collection("config_fragments"),
	}
}

// Setup creates the collections and the indexes the adapter needs. It is
// idempotent: a collection that already exists is
// left as it is. It needs privileges to create collections and indexes, which
// a read-only client does not have. Setup returns the first error MongoDB
// reports other than a collection that already exists.
func (a *Adapter) Setup(ctx context.Context) error {
	for _, name := range []string{a.heads.Name(), a.revisions.Name(), a.namespace.Name(), a.scopes.Name(), a.fragments.Name()} {
		var server mongo.ServerError

		err := a.db.CreateCollection(ctx, name)
		if err != nil && (!errors.As(err, &server) || !server.HasErrorCode(48)) {
			return fmt.Errorf("create collection %s: %w", name, err)
		}
	}

	_, err := a.revisions.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "application", Value: 1}, {Key: "number", Value: 1}},
		Options: options.Index().SetUnique(true),
	})
	if err != nil {
		return fmt.Errorf("index revisions: %w", err)
	}

	_, err = a.fragments.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "application_id", Value: 1}, {Key: "scope_id", Value: 1}, {Key: "fragment", Value: 1}},
		Options: options.Index().SetUnique(true),
	})
	if err != nil {
		return fmt.Errorf("index config fragments: %w", err)
	}

	return nil
}

// txSession is the part of a MongoDB session that one transaction uses, and
// *mongo.Session implements it. It exists so the commit protocol can be
// tested against a session that fails on demand.
type txSession interface {
	StartTransaction(opts ...options.Lister[options.TransactionOptions]) error
	CommitTransaction(ctx context.Context) error
	AbortTransaction(ctx context.Context) error
	EndSession(ctx context.Context)
}

var _ txSession = (*mongo.Session)(nil)

// storedHead is the on-disk shape of an application head.
type storedHead struct {
	Application string `bson:"_id"`
	Number      int64  `bson:"number"`
	Deleted     bool   `bson:"deleted"`
}

func (h storedHead) head() store.Head {
	return store.Head{Number: h.Number, Deleted: h.Deleted}
}

// transaction is the store.Transaction of one snapshot. Its methods run in
// that transaction on ctx, which carries the session.
type transaction struct {
	*Adapter
	ctx context.Context
}

// WithinTransaction runs fn in one snapshot-isolated, majority-committed
// transaction on the primary and returns its result. ctx must carry a deadline.
//
// fn may run more than once: a transient transaction error, including the race
// to initialize the namespace lock, replays it, so it must do nothing outside
// the transaction. A commit whose outcome is unknown is retried on the same
// transaction, with a pause between attempts; when the outcome still cannot be
// confirmed, the returned error wraps store.ErrCommitIndeterminate, and the
// caller must re-read before it retries. An abort, a session end and a cursor
// close run on a context that outlives ctx, bounded by cleanupTimeout, so a
// canceled or expired request does not leave them unsent.
func (a *Adapter) WithinTransaction(ctx context.Context, fn func(store.Transaction) error) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("MongoDB transaction requires a deadline")
	}

	s, err := a.db.Client().StartSession()
	if err != nil {
		return fmt.Errorf("start MongoDB session: %w", err)
	}

	cleanup, cancel := cleanupContext(ctx)
	defer cancel()
	defer s.EndSession(cleanup)

	return runTransaction(mongo.NewSessionContext(ctx, s), s, func(ctx context.Context) error {
		return fn(&transaction{Adapter: a, ctx: ctx})
	})
}

// within runs fn on the driver's own transaction type, inside
// WithinTransaction. It returns an error instead of panicking when the
// transaction belongs to another Transactions implementation.
func (a *Adapter) within(ctx context.Context, fn func(*transaction) error) error {
	return a.WithinTransaction(ctx, func(tx store.Transaction) error {
		t, err := asTx(tx)
		if err != nil {
			return err
		}

		return fn(t)
	})
}

// asTx returns the driver's transaction behind tx.
func asTx(tx store.Transaction) (*transaction, error) {
	t, ok := tx.(*transaction)
	if !ok {
		return nil, fmt.Errorf("unsupported transaction %T", tx)
	}

	return t, nil
}

// runTransaction runs fn in one transaction on s and commits it. fn receives
// the session context and may run more than once; see WithinTransaction for
// the protocol.
func runTransaction(ctx context.Context, s txSession, fn func(context.Context) error) error {
	opts := options.Transaction().SetReadPreference(readpref.Primary()).SetReadConcern(readconcern.Snapshot()).SetWriteConcern(writeconcern.Majority())

	cleanup, cancel := cleanupContext(ctx)
	defer cancel()

	for ctx.Err() == nil {
		if err := s.StartTransaction(opts); err != nil {
			return fmt.Errorf("start MongoDB transaction: %w", err)
		}

		if err := fn(ctx); err != nil {
			_ = s.AbortTransaction(cleanup)

			if errors.Is(err, errNamespaceRace) || hasLabel(err, "TransientTransactionError") {
				continue
			}

			return err
		}

		if err := ctx.Err(); err != nil {
			_ = s.AbortTransaction(cleanup)
			return err
		}
		// An unknown commit outcome retries only CommitTransaction on this
		// session. Never replay the mutation until the server confirms abort.
		switch err := commit(ctx, s); {
		case err == nil:
			return nil
		case !errors.Is(err, errReplay):
			return err
		}
	}

	return ctx.Err()
}

// commit commits the transaction on s. It retries a commit whose outcome is
// unknown on the same session, with backoff, and gives up with an error that
// wraps store.ErrCommitIndeterminate when the outcome cannot be confirmed. It
// returns errReplay when the server confirms that the transaction aborted.
func commit(ctx context.Context, s txSession) error {
	for attempt := 0; ; attempt++ {
		err := s.CommitTransaction(ctx)
		switch {
		case err == nil:
			return nil
		case ctx.Err() != nil:
			return unconfirmed(ctx.Err(), err)
		case hasLabel(err, "UnknownTransactionCommitResult"):
			if mongo.IsTimeout(err) {
				return unconfirmed(err)
			}

			if paused := pause(ctx, backoff(attempt)); paused != nil {
				return unconfirmed(paused, err)
			}
		case hasLabel(err, "TransientTransactionError"):
			return errReplay
		case mongo.IsNetworkError(err) || mongo.IsTimeout(err):
			return unconfirmed(err)
		default:
			return err
		}
	}
}

// unconfirmed joins the causes of an unconfirmed commit under
// store.ErrCommitIndeterminate.
func unconfirmed(causes ...error) error {
	return errors.Join(append([]error{store.ErrCommitIndeterminate}, causes...)...)
}

// backoff returns the pause before the attempt-th retry of a commit, chosen
// uniformly below a bound that doubles from commitBackoffBase up to
// commitBackoffCap.
func backoff(attempt int) time.Duration {
	bound := min(commitBackoffBase<<min(attempt, 16), commitBackoffCap)
	return time.Duration(rand.Int64N(int64(bound))) //nolint:gosec // G404: backoff jitter need not be unpredictable
}

// pause waits for d and reports the error of ctx when ctx ends first.
func pause(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// cleanupContext returns a context for work that must finish after ctx ends,
// bounded by cleanupTimeout. It keeps the values of ctx, but neither its
// cancellation nor its deadline.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}

// closeCursor closes cursor on a cleanup context, so that a cursor is released
// server-side even when ctx has ended.
func closeCursor(ctx context.Context, cursor *mongo.Cursor) {
	cleanup, cancel := cleanupContext(ctx)
	defer cancel()

	_ = cursor.Close(cleanup)
}

func hasLabel(err error, label string) bool {
	var labeled mongo.LabeledError
	return errors.As(err, &labeled) && labeled.HasErrorLabel(label)
}

func (t *transaction) Head(app string) (store.Head, error) {
	var h storedHead

	err := t.heads.FindOne(t.ctx, bson.M{"_id": app}).Decode(&h)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return store.Head{}, nil
	}

	if err != nil {
		return store.Head{}, fmt.Errorf("read head of application %q: %w", app, err)
	}

	return h.head(), nil
}

func (t *transaction) Revision(app string, number int64) (store.Revision, error) {
	var record storedRevision

	err := t.revisions.FindOne(t.ctx, bson.M{"application": app, "number": number, "is_deleted": bson.M{"$ne": true}}).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return store.Revision{}, fmt.Errorf("revision %s/%d: %w", app, number, store.ErrMissing)
	}

	if err != nil {
		return store.Revision{}, fmt.Errorf("read revision %s/%d: %w", app, number, err)
	}

	return record.render()
}

func (t *transaction) ListRevisions(app string) ([]store.RevisionMetadata, error) {
	cursor, err := t.revisions.Find(t.ctx, bson.M{"application": app, "is_deleted": bson.M{"$ne": true}}, options.Find().
		SetProjection(bson.M{"_id": 0, "number": 1, "deleted": 1, "actor": 1, "operation": 1, "createdat": 1}).
		SetSort(bson.D{{Key: "number", Value: -1}}))
	if err != nil {
		return nil, fmt.Errorf("list revisions of application %q: %w", app, err)
	}

	var stored []storedRevision
	if err := cursor.All(t.ctx, &stored); err != nil {
		return nil, fmt.Errorf("read revisions of application %q: %w", app, err)
	}

	var versions []store.RevisionMetadata
	for _, record := range stored {
		versions = append(versions, record.metadata())
	}

	return versions, nil
}

func (t *transaction) AdvanceHead(app string, expected int64, next store.Head) error {
	fields := bson.M{"number": next.Number, "deleted": next.Deleted, "is_deleted": next.Deleted}
	if expected == 0 {
		fields["_id"] = app
		if _, err := t.heads.InsertOne(t.ctx, fields); err != nil {
			if mongo.IsDuplicateKeyError(err) {
				return store.ErrConflict
			}

			return fmt.Errorf("insert head of application %q: %w", app, err)
		}

		return nil
	}

	result, err := t.heads.UpdateOne(t.ctx, bson.M{"_id": app, "number": expected}, bson.M{"$set": fields})
	if err != nil {
		return fmt.Errorf("advance head of application %q from revision %d: %w", app, expected, err)
	}

	if result.MatchedCount != 1 {
		return store.ErrConflict
	}

	return nil
}

func (t *transaction) InsertRevision(v store.Revision) error {
	record, err := encodeRevision(v)
	if err != nil {
		return fmt.Errorf("encode revision %s/%d: %w", v.Application, v.Number, err)
	}

	raw, err := marshalRevision(record)
	if err != nil {
		return err
	}
	// The namespace lock is taken here, once per transaction, so that every
	// write path conflicts on the same document before it commits. See
	// LockNamespace.
	if err := t.LockNamespace(); err != nil {
		return err
	}

	if err := t.insertRevision(record, raw); err != nil {
		return err
	}

	return t.replaceFragments(record)
}

func (t *transaction) insertRevision(record storedRevision, raw bson.Raw) error {
	if _, err := t.revisions.InsertOne(t.ctx, raw); err != nil {
		return fmt.Errorf("insert revision %s/%d: %w", record.Application, record.Number, err)
	}

	return nil
}

func (t *transaction) PruneThrough(app string, number int64) error {
	_, err := t.revisions.UpdateMany(t.ctx, bson.M{"application": app, "number": bson.M{"$lte": number}, "is_deleted": bson.M{"$ne": true}},
		bson.M{"$set": bson.M{"is_deleted": true}})
	if err != nil {
		return fmt.Errorf("prune revisions of application %q through %d: %w", app, number, err)
	}

	return nil
}
