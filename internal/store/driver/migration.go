package driver

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/brambrist/ucs/internal/store"
)

const (
	// migrationTimeout bounds the transaction that converts one legacy
	// revision, and the one that records completion.
	migrationTimeout = 30 * time.Second
	// migrationSkipSamples bounds the number of skipped revisions a report
	// describes.
	migrationSkipSamples = 8
	// revisionSchemaVersion is the schema_version a completed migration
	// records: revisions hold a native BSON source and materialized fragments.
	// Before it, they held their YAML as BSON binary data.
	revisionSchemaVersion = 2
	// schemaVersionID is the _id of the marker document in the namespace
	// collection.
	schemaVersionID = "schema_version"
)

// errUnconvertible ends the transaction of a legacy revision that stays as it
// is. It carries no cause: the caller records it.
var errUnconvertible = errors.New("legacy revision cannot be converted")

// MigrationReport summarizes a run of MigrateLegacyReport.
type MigrationReport struct {
	// Migrated is the number of revisions converted to the current format.
	Migrated int
	// Skipped is the number of legacy revisions left unconverted because the
	// current schema cannot read them or place their scopes.
	Skipped int
	// SkippedSamples describes up to eight skipped revisions by document id,
	// application, revision and cause.
	SkippedSamples []string
}

// MigrateLegacy converts retained BSON-binary YAML revisions in place and
// returns how many it converted. A revision that cannot be converted is left
// as it is, so the count can be below the number of legacy revisions; see
// MigrateLegacyReport for a report of them.
func (a *Adapter) MigrateLegacy(ctx context.Context) (int, error) {
	report, err := a.MigrateLegacyReport(ctx)
	return report.Migrated, err
}

// MigrateLegacyReport converts every retained revision that still stores its
// YAML as BSON binary data to the current format. Each conversion is its own
// transaction: the document changes together with the fragments, and with the
// head, when it is the current revision. A conversion that finds its document
// already converted does nothing, so a run can be repeated or overlap another
// run.
//
// A revision the current schema cannot read is skipped and counted instead of
// ending the run, and later runs skip it again until it is repaired or
// removed. Any other error ends the run and names the document it occurred
// on. A run that reaches the end upserts the schema_version marker, which a
// repeated run leaves as it is.
func (a *Adapter) MigrateLegacyReport(ctx context.Context) (MigrationReport, error) {
	legacy := bson.M{"yaml": bson.M{"$type": "binData"}, "source": bson.M{"$exists": false}}

	cursor, err := a.revisions.Find(ctx, legacy, options.Find().SetProjection(bson.M{"_id": 1}))
	if err != nil {
		return MigrationReport{}, fmt.Errorf("list legacy revisions: %w", err)
	}
	defer closeCursor(ctx, cursor)

	var report MigrationReport

	for cursor.Next(ctx) {
		var item struct {
			ID bson.ObjectID `bson:"_id"`
		}
		if err := cursor.Decode(&item); err != nil {
			return report, fmt.Errorf("read legacy revision reference: %w", err)
		}

		outcome, err := a.migrateLegacyRevision(ctx, item.ID)
		if err != nil {
			return report, err
		}

		switch {
		case outcome.converted:
			report.Migrated++
		case outcome.cause != nil:
			report.Skipped++
			if len(report.SkippedSamples) < migrationSkipSamples {
				report.SkippedSamples = append(report.SkippedSamples, outcome.describe())
			}
		}
	}

	if err := cursor.Err(); err != nil {
		return report, fmt.Errorf("read legacy revisions: %w", err)
	}

	marker, cancel := context.WithTimeout(ctx, migrationTimeout)
	defer cancel()

	err = a.within(marker, func(t *transaction) error { return t.markSchemaVersion(report.Skipped) })
	if err != nil {
		return report, fmt.Errorf("record schema version: %w", err)
	}

	return report, nil
}

// legacyOutcome is the result of one conversion attempt on one document. The
// application and the revision are known once the document was read.
type legacyOutcome struct {
	id          bson.ObjectID
	application string
	number      int64
	converted   bool
	cause       error
}

// identify names the document by its id and, once it was read, by its
// application and revision.
func (o legacyOutcome) identify() string {
	if o.application == "" {
		return o.id.Hex()
	}

	return fmt.Sprintf("%s (%s/%d)", o.id.Hex(), o.application, o.number)
}

func (o legacyOutcome) describe() string {
	return fmt.Sprintf("%s: %v", o.identify(), o.cause)
}

// migrateLegacyRevision converts one legacy revision. It returns an error only
// when the run cannot continue; a revision that cannot be converted is
// reported in the outcome and is not an error.
func (a *Adapter) migrateLegacyRevision(ctx context.Context, id bson.ObjectID) (legacyOutcome, error) {
	outcome := legacyOutcome{id: id}

	work, cancel := context.WithTimeout(ctx, migrationTimeout)
	defer cancel()

	err := a.within(work, func(t *transaction) error {
		outcome.converted, outcome.cause = false, nil

		if err := t.LockNamespace(); err != nil {
			return err
		}

		filter := bson.M{"_id": id, "source": bson.M{"$exists": false}}

		var legacy storedRevision
		if err := t.revisions.FindOne(t.ctx, filter).Decode(&legacy); err != nil {
			if errors.Is(err, mongo.ErrNoDocuments) {
				return nil // Another run converted it in the meantime.
			}

			return fmt.Errorf("read legacy revision: %w", err)
		}

		outcome.application, outcome.number = legacy.Application, legacy.Number

		record, err := encodeRevision(legacy.revision())
		if err != nil {
			outcome.cause = err
			return errUnconvertible
		}

		if _, err := marshalRevision(record); err != nil {
			outcome.cause = err
			return errUnconvertible
		}

		head, err := t.Head(legacy.Application)
		if err != nil {
			return err
		}

		if !head.Deleted && head.Number == legacy.Number {
			// Take a write conflict on the head if publication races migration.
			if _, err := t.heads.UpdateOne(t.ctx, bson.M{"_id": legacy.Application, "number": legacy.Number},
				bson.M{"$set": bson.M{"bson_storage": true}}); err != nil {
				return fmt.Errorf("mark head as migrated: %w", err)
			}

			if err := t.replaceFragments(record); err != nil {
				if errors.Is(err, store.ErrScopeDeleted) || errors.Is(err, errScopeInconsistent) {
					outcome.cause = err
					return errUnconvertible
				}

				return err
			}
		}

		update := bson.M{"$unset": bson.M{"yaml": ""}}
		if record.Source != nil {
			update["$set"] = bson.M{"source": record.Source}
		}

		if _, err := t.revisions.UpdateOne(t.ctx, filter, update); err != nil {
			return fmt.Errorf("store converted revision: %w", err)
		}

		outcome.converted = true

		return nil
	})
	if err != nil && !errors.Is(err, errUnconvertible) {
		return outcome, fmt.Errorf("migrate legacy revision %s: %w", outcome.identify(), err)
	}

	return outcome, nil
}

// markSchemaVersion upserts the marker of a completed migration run. A repeated
// run leaves it as it is unless the number of skipped revisions changed.
func (t *transaction) markSchemaVersion(skipped int) error {
	_, err := t.namespace.UpdateOne(t.ctx, bson.M{"_id": schemaVersionID}, bson.M{
		"$set":         bson.M{"schema_version": revisionSchemaVersion, "skipped": skipped},
		"$setOnInsert": bson.M{"completed_at": time.Now().UTC()},
	}, options.UpdateOne().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		return errNamespaceRace
	}

	return err
}

// DeleteScope marks an unused scope as deleted. A scope is in use, and cannot
// be deleted, while a live fragment or another scope refers to it.
//
// Scope ids are not application-scoped: the scope of a zone or a host is one
// document, shared by every application that declares it. Deletion is
// therefore namespace-wide and permanent. It takes the scope away from all
// applications, a later publication that declares it fails with
// store.ErrScopeDeleted, and nothing restores it.
//
// Parent and publication changes are serialized with fragment writes, so an
// active child cannot race deletion.
func (a *Adapter) DeleteScope(ctx context.Context, id string) error {
	if id == "" || id == "default" {
		return errors.New("a non-default scope id is required")
	}

	return a.within(ctx, func(t *transaction) error {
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
				return fmt.Errorf("check scope %q: %w", id, err)
			}
		}

		result, err := t.scopes.UpdateOne(t.ctx, bson.M{"_id": id, "is_deleted": false},
			bson.M{"$set": bson.M{"is_deleted": true}})
		if err != nil {
			return fmt.Errorf("delete scope %q: %w", id, err)
		}

		if result.MatchedCount == 0 {
			return fmt.Errorf("configuration scope %q: %w", id, store.ErrMissing)
		}

		return nil
	})
}
