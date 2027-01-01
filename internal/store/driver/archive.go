package driver

import (
	"context"
	"errors"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/brambrist/ucs/internal/store"
)

// errNamespaceRace reports a write that lost the race to initialize the
// namespace lock. runTransaction replays the transaction when it occurs.
var errNamespaceRace = errors.New("concurrent namespace lock initialization")

// LockNamespace takes the namespace lock for the rest of the transaction.
// Every write path takes it once per transaction: a publication, a restore, a
// scope deletion and the conversion of a legacy revision. That serializes
// creates with restores, including a restore into an empty snapshot racing a
// create for an application absent from that snapshot, and fragment writes
// with scope deletions.
func (t *transaction) LockNamespace() error {
	_, err := t.namespace.UpdateOne(t.ctx, bson.M{"_id": "application-publication"},
		bson.M{"$inc": bson.M{"generation": 1}}, options.UpdateOne().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		return errNamespaceRace
	}

	if err != nil {
		return fmt.Errorf("lock namespace: %w", err)
	}

	return nil
}

// An exported snapshot estimates the size of its archive from above, so that a
// snapshot ExportNamespace returns always encodes within store.MaxArchiveBytes:
// a tar entry costs its header and its padding to a block, and every head and
// revision also costs a manifest entry. archive.Encode enforces the limit
// itself, so an estimate that is too low only moves the error to the encoding.
const (
	archiveFixedAllowance    = 4096
	archiveHeadAllowance     = 512
	archiveRevisionAllowance = 2048
	archiveEntryAllowance    = 512
)

// archiveBudget tracks an upper bound of the archive size while a namespace is
// exported.
type archiveBudget struct{ remaining int64 }

func newArchiveBudget() *archiveBudget {
	return &archiveBudget{remaining: store.MaxArchiveBytes - archiveFixedAllowance}
}

// addHead accounts for an exported head and reports whether the archive stays
// within the limit.
func (b *archiveBudget) addHead(application string) bool {
	b.remaining -= int64(len(application)) + archiveHeadAllowance
	return b.remaining >= 0
}

// addRevision accounts for an exported revision and reports whether the
// archive stays within the limit. Application and actor are counted twice:
// once in the manifest and, for the application, once in the revision itself.
func (b *archiveBudget) addRevision(revision store.Revision) bool {
	b.remaining -= int64(2*(len(revision.Application)+len(revision.Actor))) + archiveRevisionAllowance
	if revision.YAML != nil {
		b.remaining -= int64(len(revision.YAML)) + archiveEntryAllowance
	}

	return b.remaining >= 0
}

// ExportNamespace returns every head and every retained revision of the
// database as one snapshot, read in a single transaction. It returns
// store.ErrArchiveTooLarge when the namespace exceeds store.MaxArchiveBytes.
func (a *Adapter) ExportNamespace(ctx context.Context) (store.ArchiveSnapshot, error) {
	var snapshot store.ArchiveSnapshot

	err := a.within(ctx, func(t *transaction) error {
		var err error

		snapshot, err = t.exportNamespace()

		return err
	})
	if err != nil {
		return store.ArchiveSnapshot{}, err
	}

	return snapshot, nil
}

func (t *transaction) exportNamespace() (store.ArchiveSnapshot, error) {
	var snapshot store.ArchiveSnapshot

	budget := newArchiveBudget()

	heads, err := t.heads.Find(t.ctx, bson.D{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return snapshot, fmt.Errorf("list heads: %w", err)
	}
	defer closeCursor(t.ctx, heads)

	for heads.Next(t.ctx) {
		var head storedHead
		if err := heads.Decode(&head); err != nil {
			return snapshot, fmt.Errorf("read head: %w", err)
		}

		if !budget.addHead(head.Application) {
			return snapshot, store.ErrArchiveTooLarge
		}

		snapshot.Heads = append(snapshot.Heads, store.ArchiveHead{Application: head.Application, Number: head.Number, Deleted: head.Deleted})
	}

	if err := heads.Err(); err != nil {
		return snapshot, fmt.Errorf("read heads: %w", err)
	}

	revisions, err := t.revisions.Find(t.ctx, bson.M{"is_deleted": bson.M{"$ne": true}},
		options.Find().SetSort(bson.D{{Key: "application", Value: 1}, {Key: "number", Value: 1}}))
	if err != nil {
		return snapshot, fmt.Errorf("list revisions: %w", err)
	}
	defer closeCursor(t.ctx, revisions)

	for revisions.Next(t.ctx) {
		var record storedRevision
		if err := revisions.Decode(&record); err != nil {
			return snapshot, fmt.Errorf("read revision: %w", err)
		}

		revision, err := record.render()
		if err != nil {
			return snapshot, err
		}

		if !budget.addRevision(revision) {
			return snapshot, store.ErrArchiveTooLarge
		}

		snapshot.Revisions = append(snapshot.Revisions, revision)
	}

	if err := revisions.Err(); err != nil {
		return snapshot, fmt.Errorf("read revisions: %w", err)
	}

	return snapshot, nil
}

// RestoreNamespace publishes a previously validated snapshot in one transaction.
func (a *Adapter) RestoreNamespace(ctx context.Context, snapshot store.ArchiveSnapshot) error {
	return a.within(ctx, func(t *transaction) error {
		if err := t.LockNamespace(); err != nil {
			return err
		}

		for _, collection := range []*mongo.Collection{t.heads, t.revisions} {
			err := collection.FindOne(t.ctx, bson.D{}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
			if err == nil {
				return store.ErrNamespacePopulated
			}

			if !errors.Is(err, mongo.ErrNoDocuments) {
				return fmt.Errorf("check that the destination is empty: %w", err)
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

			raw, err := marshalRevision(record)
			if err != nil {
				return err
			}

			if err := t.insertRevision(record, raw); err != nil {
				return err
			}

			if head, ok := heads[revision.Application]; ok && head.Number == revision.Number {
				if err := t.replaceFragments(record); err != nil {
					return err
				}
			}
		}

		for _, head := range snapshot.Heads {
			if err := t.AdvanceHead(head.Application, 0, store.Head{Number: head.Number, Deleted: head.Deleted}); err != nil {
				return err
			}
		}

		return nil
	})
}
