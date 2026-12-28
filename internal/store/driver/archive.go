package driver

import (
	"context"
	"errors"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/brambrist/ucs/internal/store"
)

var errNamespaceRace = errors.New("concurrent namespace lock initialization")

// LockNamespace serializes creates with restores, including a restore into an
// empty snapshot racing a create for an application absent from that snapshot.
func (t *transaction) LockNamespace() error {
	_, err := t.namespace.UpdateOne(t.ctx, bson.M{"_id": "application-publication"},
		bson.M{"$inc": bson.M{"generation": 1}}, options.UpdateOne().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		return errNamespaceRace
	}
	return err
}

// ExportNamespace returns every head and every retained revision of the
// database as one snapshot, read in a single transaction. It returns
// store.ErrArchiveTooLarge when the namespace exceeds store.MaxArchiveBytes.
func (a *Adapter) ExportNamespace(ctx context.Context) (store.ArchiveSnapshot, error) {
	var snapshot store.ArchiveSnapshot
	err := a.WithinTransaction(ctx, func(tx store.Transaction) error {
		var err error
		snapshot, err = tx.(*transaction).exportNamespace()
		return err
	})
	if err != nil {
		return store.ArchiveSnapshot{}, err
	}
	return snapshot, nil
}

func (t *transaction) exportNamespace() (store.ArchiveSnapshot, error) {
	var snapshot store.ArchiveSnapshot
	heads, err := t.heads.Find(t.ctx, bson.D{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return snapshot, err
	}
	defer func() { _ = heads.Close(t.ctx) }()
	remaining := store.MaxArchiveBytes
	for heads.Next(t.ctx) {
		var head store.ArchiveHead
		if err := heads.Decode(&head); err != nil {
			return snapshot, err
		}
		remaining -= len(head.Application) + 32
		if remaining < 0 {
			return snapshot, store.ErrArchiveTooLarge
		}
		snapshot.Heads = append(snapshot.Heads, head)
	}
	if err := heads.Err(); err != nil {
		return snapshot, err
	}
	revisions, err := t.revisions.Find(t.ctx, bson.M{"is_deleted": bson.M{"$ne": true}},
		options.Find().SetSort(bson.D{{Key: "application", Value: 1}, {Key: "number", Value: 1}}))
	if err != nil {
		return snapshot, err
	}
	defer func() { _ = revisions.Close(t.ctx) }()
	for revisions.Next(t.ctx) {
		var record storedRevision
		if err := revisions.Decode(&record); err != nil {
			return snapshot, err
		}
		revision, err := record.render()
		if err != nil {
			return snapshot, err
		}
		remaining -= len(revision.YAML) + len(revision.Actor) + len(revision.Application) + 64
		if remaining < 0 {
			return snapshot, store.ErrArchiveTooLarge
		}
		snapshot.Revisions = append(snapshot.Revisions, revision)
	}
	return snapshot, revisions.Err()
}

// RestoreNamespace publishes a previously validated snapshot in one transaction.
func (a *Adapter) RestoreNamespace(ctx context.Context, snapshot store.ArchiveSnapshot) error {
	return a.WithinTransaction(ctx, func(tx store.Transaction) error {
		t := tx.(*transaction)
		if err := t.LockNamespace(); err != nil {
			return err
		}
		for _, collection := range []*mongo.Collection{t.heads, t.revisions} {
			err := collection.FindOne(t.ctx, bson.D{}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
			if err == nil {
				return store.ErrNamespacePopulated
			}
			if !errors.Is(err, mongo.ErrNoDocuments) {
				return err
			}
		}
		// Put revisions before heads so change-stream readers can resolve heads
		// as soon as the committed head events become visible.
		heads := make(map[string]store.ArchiveHead, len(snapshot.Heads))
		for _, head := range snapshot.Heads {
			heads[head.Application] = head
		}
		for _, revision := range snapshot.Revisions {
			record, err := encodeRevision(revision)
			if err != nil {
				return err
			}
			if err := t.insertStoredRevision(record); err != nil {
				return err
			}
			if head, ok := heads[revision.Application]; ok && head.Number == revision.Number {
				if err := t.replaceFragments(revision, record.Source); err != nil {
					return err
				}
			}
		}
		for _, head := range snapshot.Heads {
			if err := tx.AdvanceHead(head.Application, 0, store.Head{Number: head.Number, Deleted: head.Deleted}); err != nil {
				return err
			}
		}
		return nil
	})
}
