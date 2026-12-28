package driver

import (
	"context"
	"errors"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/brambrist/ucs/internal/store"
)

// MigrateLegacy converts retained BSON-binary YAML revisions in place. Each
// conversion is independently retryable. The current head and materialized
// fragments are synchronized in the same transaction as its conversion.
func (a *Adapter) MigrateLegacy(ctx context.Context) (int, error) {
	legacy := bson.M{"yaml": bson.M{"$type": "binData"}, "source": bson.M{"$exists": false}}
	cursor, err := a.revisions.Find(ctx, legacy, options.Find().SetProjection(bson.M{"_id": 1}))
	if err != nil {
		return 0, err
	}
	defer func() { _ = cursor.Close(ctx) }()
	count := 0
	for cursor.Next(ctx) {
		var item struct {
			ID bson.ObjectID `bson:"_id"`
		}
		if err := cursor.Decode(&item); err != nil {
			return count, err
		}
		converted := false
		work, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := a.WithinTransaction(work, func(tx store.Transaction) error {
			converted = false
			t := tx.(*transaction)
			filter := bson.M{"_id": item.ID, "source": bson.M{"$exists": false}}
			var revision store.Revision
			err := t.revisions.FindOne(t.ctx, filter).Decode(&revision)
			if errors.Is(err, mongo.ErrNoDocuments) {
				return nil
			}
			if err != nil {
				return err
			}
			record, err := encodeRevision(revision)
			if err != nil {
				return err
			}
			if err := checkBSONSize(record); err != nil {
				return err
			}
			head, err := t.Head(revision.Application)
			if err != nil {
				return err
			}
			if !head.Deleted && head.Number == revision.Number {
				// Take a write conflict on the head if publication races migration.
				_, err := t.heads.UpdateOne(t.ctx,
					bson.M{"_id": revision.Application, "number": revision.Number},
					bson.M{"$set": bson.M{"bson_storage": true}})
				if err != nil {
					return err
				}
				if err := t.replaceFragments(revision, record.Source); err != nil {
					return err
				}
			}
			update := bson.M{"$unset": bson.M{"yaml": ""}}
			if record.Source != nil {
				update["$set"] = bson.M{"source": record.Source}
			}
			if _, err := t.revisions.UpdateOne(t.ctx, filter, update); err != nil {
				return err
			}
			converted = true
			return nil
		})
		cancel()
		if err != nil {
			return count, err
		}
		if converted {
			count++
		}
	}
	return count, cursor.Err()
}

// DeleteScope marks an unused scope as deleted. Parent and publication changes
// are serialized with fragment writes so an active child cannot race deletion.
func (a *Adapter) DeleteScope(ctx context.Context, id string) error {
	if id == "" || id == "default" {
		return errors.New("a non-default scope id is required")
	}
	return a.WithinTransaction(ctx, func(tx store.Transaction) error {
		t := tx.(*transaction)
		if err := t.LockNamespace(); err != nil {
			return err
		}
		for _, lookup := range []struct {
			collection *mongo.Collection
			field      string
		}{{t.scopes, "parent_id"}, {t.fragments, "scope_id"}} {
			err := lookup.collection.FindOne(t.ctx, bson.M{lookup.field: id, "is_deleted": false}).Err()
			if err == nil {
				return errors.New("scope has active children or fragments")
			}
			if !errors.Is(err, mongo.ErrNoDocuments) {
				return err
			}
		}
		result, err := t.scopes.UpdateOne(t.ctx, bson.M{"_id": id, "is_deleted": false},
			bson.M{"$set": bson.M{"is_deleted": true}})
		if err == nil && result.MatchedCount == 0 {
			return store.ErrMissing
		}
		return err
	})
}
