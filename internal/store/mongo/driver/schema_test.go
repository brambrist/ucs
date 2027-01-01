package driver_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	store "feanor/ucs/internal/store/mongo"
	"feanor/ucs/internal/store/mongo/driver"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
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
	uri := os.Getenv("UCS_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("set UCS_TEST_MONGO_URI to run replica-set integration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("ucs_schema_" + bson.NewObjectID().Hex())
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if err := db.Drop(cleanup); err != nil {
			t.Error(err)
		}
		if err := client.Disconnect(cleanup); err != nil {
			t.Error(err)
		}
	}()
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
