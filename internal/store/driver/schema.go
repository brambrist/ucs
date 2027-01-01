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

// SchemaVersion is the storage layout required by this build.
const SchemaVersion = 2

// ErrSchemaMismatch reports a stored version different from the required version.
var ErrSchemaMismatch = errors.New("MongoDB schema version mismatch")

// CheckSchemaAgainst compares versions, treating a missing record as zero.
func CheckSchemaAgainst(stored, required int) error {
	if stored == 0 {
		return store.ErrSchemaMissing
	}

	if stored != required {
		return fmt.Errorf("%w: stored %d, required %d; use --force-schema-override to start with this version", ErrSchemaMismatch, stored, required)
	}

	return nil
}

// CheckSchema reads the schema marker without modifying the database.
func (a *Adapter) CheckSchema(ctx context.Context) error {
	var marker struct {
		Version *int `bson:"version"`
	}

	err := a.namespace.FindOne(ctx,
		bson.M{"_id": "schema"},
		options.FindOne().SetProjection(bson.M{"_id": 0, "version": 1})).Decode(&marker)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return store.ErrSchemaMissing
	}

	if err != nil {
		return fmt.Errorf("read MongoDB schema: %w", err)
	}

	if marker.Version == nil || *marker.Version < 1 {
		return errors.New("invalid MongoDB schema marker version field")
	}

	return CheckSchemaAgainst(*marker.Version, SchemaVersion)
}

// ApplySchema records the version only after all collections and indexes exist.
func (a *Adapter) ApplySchema(ctx context.Context) error {
	if err := a.Setup(ctx); err != nil {
		return err
	}

	_, err := a.namespace.UpdateOne(ctx,
		bson.M{"_id": "schema"},
		bson.M{"$set": bson.M{"version": SchemaVersion}},
		options.UpdateOne().SetUpsert(true))
	if err != nil {
		return fmt.Errorf("write MongoDB schema: %w", err)
	}

	return nil
}
