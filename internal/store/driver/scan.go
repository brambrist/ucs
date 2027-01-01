package driver

import (
	"context"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/brambrist/ucs/internal/store"
)

// ScanCurrent calls stage once per snapshot attempt, including transaction
// retries, with a function that visits the current revision of every live
// application.
func (a *Adapter) ScanCurrent(ctx context.Context, stage func(func(func(store.Revision) error) error) error) error {
	return a.within(ctx, func(t *transaction) error {
		return stage(t.scan)
	})
}

// scan visits the current revision of every live application, in the order the
// heads are stored. The revisions and the fragments of all heads are read with
// one query each, so the number of round trips does not grow with the number
// of applications.
func (t *transaction) scan(visit func(store.Revision) error) error {
	heads, err := t.liveHeads()
	if err != nil {
		return err
	}

	batch, err := t.loadHeads(heads)
	if err != nil {
		return err
	}

	for _, head := range heads {
		v, err := batch.current(head)
		if err != nil {
			return err
		}

		if err := visit(v); err != nil {
			return err
		}
	}

	return nil
}

// liveHeads returns the heads whose latest revision is live, in stored order.
func (t *transaction) liveHeads() ([]storedHead, error) {
	cursor, err := t.heads.Find(t.ctx, bson.M{"deleted": false})
	if err != nil {
		return nil, fmt.Errorf("list live heads: %w", err)
	}

	var heads []storedHead
	if err := cursor.All(t.ctx, &heads); err != nil {
		return nil, fmt.Errorf("read live heads: %w", err)
	}

	return heads, nil
}

type revisionKey struct {
	application string
	number      int64
}

// headBatch holds the current revisions and the active fragments of a set of
// heads, read with one query per collection.
type headBatch struct {
	revisions map[revisionKey]storedRevision
	fragments map[string]map[fragmentKey]configFragment
}

// loadHeads reads the revisions the heads point at and the active fragments
// of their applications.
func (t *transaction) loadHeads(heads []storedHead) (*headBatch, error) {
	batch := &headBatch{
		revisions: make(map[revisionKey]storedRevision, len(heads)),
		fragments: make(map[string]map[fragmentKey]configFragment, len(heads)),
	}
	if len(heads) == 0 {
		return batch, nil
	}

	keys, applications := make(bson.A, 0, len(heads)), make(bson.A, 0, len(heads))
	for _, head := range heads {
		keys = append(keys, bson.D{{Key: "application", Value: head.Application}, {Key: "number", Value: head.Number}})
		applications = append(applications, head.Application)
	}

	cursor, err := t.revisions.Find(t.ctx, bson.M{"$or": keys, "is_deleted": bson.M{"$ne": true}})
	if err != nil {
		return nil, fmt.Errorf("read current revisions: %w", err)
	}

	var revisions []storedRevision
	if err := cursor.All(t.ctx, &revisions); err != nil {
		return nil, fmt.Errorf("read current revisions: %w", err)
	}

	for _, record := range revisions {
		batch.revisions[revisionKey{record.Application, record.Number}] = record
	}

	cursor, err = t.fragments.Find(t.ctx, bson.M{"application_id": bson.M{"$in": applications}, "is_deleted": false})
	if err != nil {
		return nil, fmt.Errorf("read current configuration fragments: %w", err)
	}

	var fragments []configFragment
	if err := cursor.All(t.ctx, &fragments); err != nil {
		return nil, fmt.Errorf("read current configuration fragments: %w", err)
	}

	byApplication := make(map[string][]configFragment, len(heads))
	for _, fragment := range fragments {
		byApplication[fragment.Application] = append(byApplication[fragment.Application], fragment)
	}

	for application, list := range byApplication {
		index := make(map[fragmentKey]configFragment, len(list))
		for _, fragment := range list {
			index[fragment.key()] = fragment.native()
		}

		batch.fragments[application] = index
	}

	return batch, nil
}

// current reconstructs the current revision of head. It reports the same
// errors as CurrentRevision.
func (b *headBatch) current(head storedHead) (store.Revision, error) {
	record, ok := b.revisions[revisionKey{head.Application, head.Number}]
	if !ok {
		return store.Revision{}, fmt.Errorf("revision %s/%d: %w", head.Application, head.Number, store.ErrMissing)
	}

	return reconstruct(record, b.fragments[head.Application])
}
