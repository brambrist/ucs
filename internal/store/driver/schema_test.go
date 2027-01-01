package driver_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/brambrist/ucs/internal/mongotest"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/internal/store/driver"
)

func TestCheckSchemaAgainst(t *testing.T) {
	for _, tc := range []struct {
		stored int
		want   error
		hint   string
	}{
		{0, store.ErrSchemaMissing, "schema apply"},
		{driver.SchemaVersion - 1, driver.ErrSchemaMismatch, "--force-schema-override"},
		{driver.SchemaVersion, nil, ""},
		{driver.SchemaVersion + 1, driver.ErrSchemaMismatch, "--force-schema-override"},
	} {
		err := driver.CheckSchemaAgainst(tc.stored, driver.SchemaVersion)
		if !errors.Is(err, tc.want) || err != nil && !strings.Contains(err.Error(), tc.hint) {
			t.Errorf("version %d: %v", tc.stored, err)
		}
	}
}

func TestSchemaLifecycle(t *testing.T) {
	db := mongotest.Database(t, mongotest.Connect(t), "ucs_schema")

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	a := driver.New(db)
	if err := a.CheckSchema(ctx); !errors.Is(err, store.ErrSchemaMissing) {
		t.Fatalf("fresh database: %v", err)
	}
	// A conflicting non-unique index must prevent the version write.
	revisions := db.Collection("revisions")

	name, err := revisions.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "application", Value: 1}, {Key: "number", Value: 1}}})
	if err != nil {
		t.Fatal(err)
	}

	if err := a.ApplySchema(ctx); err == nil {
		t.Fatal("accepted conflicting index")
	}

	if err := a.CheckSchema(ctx); !errors.Is(err, store.ErrSchemaMissing) {
		t.Fatalf("failed setup: %v", err)
	}

	if err := revisions.Indexes().DropOne(ctx, name); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := a.ApplySchema(ctx); err != nil {
			t.Fatal(err)
		}

		if err := a.CheckSchema(ctx); err != nil {
			t.Fatal(err)
		}
	}

	ns := db.Collection("namespace")
	if err := ns.FindOne(ctx, bson.M{"_id": "schema_version"}).Err(); !errors.Is(err, mongo.ErrNoDocuments) {
		t.Fatalf("schema setup must not mark a migration complete: %v", err)
	}

	if _, err := a.MigrateLegacyReport(ctx); err != nil {
		t.Fatal(err)
	}

	if err := a.ApplySchema(ctx); err != nil {
		t.Fatal(err)
	}

	if err := ns.FindOne(ctx, bson.M{"_id": "schema_version", "schema_version": 2}).Err(); err != nil {
		t.Fatal(err)
	}

	for _, version := range []any{driver.SchemaVersion - 1, "invalid"} {
		if _, err := ns.UpdateOne(ctx, bson.M{"_id": "schema"}, bson.M{"$set": bson.M{"version": version}}); err != nil {
			t.Fatal(err)
		}

		err := a.CheckSchema(ctx)
		if err == nil || errors.Is(err, driver.ErrSchemaMismatch) != (version == driver.SchemaVersion-1) {
			t.Fatalf("version %v: %v", version, err)
		}
	}
}
