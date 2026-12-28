// Package driver binds the UCS revision repository to a MongoDB replica set.
package driver

import (
	"context"
	"errors"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/brambrist/ucs/internal/store"
)

// Adapter binds the revision repository to the collections of one MongoDB
// database: heads, revisions, the namespace lock, scopes and fragments. It
// implements store.Transactions.
//
// The zero value is not usable: call New.
type Adapter struct {
	db                          *mongo.Database
	heads, revisions, namespace *mongo.Collection
	scopes, fragments           *mongo.Collection
}

// New uses the caller's client and connection pool. Setup is a separate
// administrative step so read-only clients need no DDL permissions.
func New(db *mongo.Database) *Adapter {
	return &Adapter{
		db: db, heads: db.Collection("heads"), revisions: db.Collection("revisions"), namespace: db.Collection("namespace"),
		scopes: db.Collection("config_scopes"), fragments: db.Collection("config_fragments"),
	}
}

// Setup creates the collections and the indexes the adapter needs. It is
// idempotent, so it can run at every start: a collection that already exists is
// left as it is. It needs privileges to create collections and indexes, which
// a read-only client does not have. Setup returns the first error MongoDB
// reports other than a collection that already exists.
func (a *Adapter) Setup(ctx context.Context) error {
	for _, name := range []string{a.heads.Name(), a.revisions.Name(), a.namespace.Name(), a.scopes.Name(), a.fragments.Name()} {
		err := a.db.CreateCollection(ctx, name)
		var server mongo.ServerError
		if err != nil && (!errors.As(err, &server) || !server.HasErrorCode(48)) {
			return err
		}
	}
	_, err := a.revisions.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "application", Value: 1}, {Key: "number", Value: 1}},
		Options: options.Index().SetUnique(true),
	})
	if err != nil {
		return err
	}
	_, err = a.fragments.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "application_id", Value: 1}, {Key: "scope_id", Value: 1}, {Key: "fragment", Value: 1}},
		Options: options.Index().SetUnique(true),
	})
	return err
}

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
// transaction; when the outcome still cannot be confirmed, the returned error
// wraps store.ErrCommitIndeterminate, and the caller must re-read before it
// retries.
func (a *Adapter) WithinTransaction(ctx context.Context, fn func(store.Transaction) error) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("MongoDB transaction requires a deadline")
	}
	s, err := a.db.Client().StartSession()
	if err != nil {
		return err
	}
	defer s.EndSession(ctx)
	ctx = mongo.NewSessionContext(ctx, s)
	opts := options.Transaction().SetReadPreference(readpref.Primary()).SetReadConcern(readconcern.Snapshot()).SetWriteConcern(writeconcern.Majority())
	for ctx.Err() == nil {
		if err := s.StartTransaction(opts); err != nil {
			return err
		}
		if err := fn(&transaction{a, ctx}); err != nil {
			_ = s.AbortTransaction(ctx)
			if errors.Is(err, errNamespaceRace) || hasLabel(err, "TransientTransactionError") {
				continue
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			_ = s.AbortTransaction(ctx)
			return err
		}
		// An unknown commit outcome retries only CommitTransaction on this
		// session. Never replay the mutation until the server confirms abort.
		for {
			err := s.CommitTransaction(ctx)
			if err == nil {
				return nil
			}
			if ctx.Err() != nil {
				return errors.Join(store.ErrCommitIndeterminate, ctx.Err(), err)
			}
			if hasLabel(err, "UnknownTransactionCommitResult") {
				continue
			}
			if hasLabel(err, "TransientTransactionError") {
				break
			}
			if mongo.IsNetworkError(err) || mongo.IsTimeout(err) {
				return errors.Join(store.ErrCommitIndeterminate, err)
			}
			return err
		}
	}
	return ctx.Err()
}

func hasLabel(err error, label string) bool {
	var server interface{ HasErrorLabel(string) bool }
	return errors.As(err, &server) && server.HasErrorLabel(label)
}

func (t *transaction) Head(app string) (store.Head, error) {
	var h store.Head
	err := t.heads.FindOne(t.ctx, bson.M{"_id": app}).Decode(&h)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return store.Head{}, nil
	}
	return h, err
}

func (t *transaction) Revision(app string, number int64) (store.Revision, error) {
	var v storedRevision
	err := t.revisions.FindOne(t.ctx, bson.M{"application": app, "number": number, "is_deleted": bson.M{"$ne": true}}).Decode(&v)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return store.Revision{}, store.ErrMissing
	}
	if err != nil {
		return store.Revision{}, err
	}
	return v.render()
}

func (t *transaction) ListRevisions(app string) ([]store.RevisionMetadata, error) {
	cursor, err := t.revisions.Find(t.ctx, bson.M{"application": app, "is_deleted": bson.M{"$ne": true}}, options.Find().
		SetProjection(bson.M{"_id": 0, "number": 1, "deleted": 1, "actor": 1, "operation": 1, "createdat": 1}).
		SetSort(bson.D{{Key: "number", Value: -1}}))
	if err != nil {
		return nil, err
	}
	var versions []store.RevisionMetadata
	if err := cursor.All(t.ctx, &versions); err != nil {
		return nil, err
	}
	return versions, nil
}

func (t *transaction) AdvanceHead(app string, expected int64, next store.Head) error {
	fields := bson.M{"number": next.Number, "deleted": next.Deleted, "is_deleted": next.Deleted}
	if expected == 0 {
		fields["_id"] = app
		_, err := t.heads.InsertOne(t.ctx, fields)
		if mongo.IsDuplicateKeyError(err) {
			return store.ErrConflict
		}
		return err
	}
	result, err := t.heads.UpdateOne(t.ctx, bson.M{"_id": app, "number": expected}, bson.M{"$set": fields})
	if err != nil {
		return err
	}
	if result.MatchedCount != 1 {
		return store.ErrConflict
	}
	return nil
}

func (t *transaction) InsertRevision(v store.Revision) error {
	record, err := encodeRevision(v)
	if err != nil {
		return err
	}
	if err := t.insertStoredRevision(record); err != nil {
		return err
	}
	return t.replaceFragments(v, record.Source)
}

func (t *transaction) insertStoredRevision(record storedRevision) error {
	if record.Source != nil {
		if err := checkBSONSize(record); err != nil {
			return err
		}
	}
	_, err := t.revisions.InsertOne(t.ctx, record)
	return err
}

func (t *transaction) PruneThrough(app string, number int64) error {
	_, err := t.revisions.UpdateMany(t.ctx, bson.M{"application": app, "number": bson.M{"$lte": number}, "is_deleted": bson.M{"$ne": true}},
		bson.M{"$set": bson.M{"is_deleted": true}})
	return err
}

// ScanCurrent calls stage once per snapshot attempt, including transaction retries.
func (a *Adapter) ScanCurrent(ctx context.Context, stage func(func(func(store.Revision) error) error) error) error {
	return a.WithinTransaction(ctx, func(tx store.Transaction) error {
		return stage(tx.(*transaction).scan)
	})
}

func (t *transaction) scan(visit func(store.Revision) error) error {
	cursor, err := t.heads.Find(t.ctx, bson.M{"deleted": false})
	if err != nil {
		return err
	}
	defer func() { _ = cursor.Close(t.ctx) }()
	for cursor.Next(t.ctx) {
		var h struct {
			Application string `bson:"_id"`
			Number      int64
		}
		if err := cursor.Decode(&h); err != nil {
			return err
		}
		v, err := t.CurrentRevision(h.Application, h.Number)
		if err != nil {
			return err
		}
		if err := visit(v); err != nil {
			return err
		}
	}
	return cursor.Err()
}
