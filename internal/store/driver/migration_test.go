package driver_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/brambrist/ucs/internal/mongotest"
	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/internal/store/driver"
	"github.com/brambrist/ucs/source"
)

func readFixture(t *testing.T) []byte {
	t.Helper()

	data, err := os.ReadFile("../../../testdata/checkout.yaml")
	if err != nil {
		t.Fatal(err)
	}

	return data
}

// newNamespace returns an empty, set-up namespace and a repository over it.
func newNamespace(t *testing.T, client *mongo.Client) (*mongo.Database, *driver.Adapter, *store.Repository) {
	t.Helper()
	db := mongotest.Database(t, client, "ucs_test")

	adapter := driver.New(db)
	if err := adapter.Setup(t.Context()); err != nil {
		t.Fatal(err)
	}

	repo, err := store.NewRepository(adapter, 20, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	return db, adapter, repo
}

var legacyTime = time.Unix(1, 0).UTC()

// writeLegacy stores a revision in the legacy format: its YAML as BSON binary
// data, with neither a source nor fragments.
func writeLegacy(t *testing.T, db *mongo.Database, app string, number int64, operation string, yaml []byte) {
	t.Helper()

	if _, err := db.Collection("revisions").InsertOne(t.Context(), bson.M{
		"application": app, "number": number, "deleted": false, "yaml": yaml,
		"actor": "legacy-writer", "operation": operation, "createdat": legacyTime, "rollbackfrom": 0,
	}); err != nil {
		t.Fatal(err)
	}
}

// writeHead stores a head directly.
func writeHead(t *testing.T, db *mongo.Database, app string, number int64, deleted bool) {
	t.Helper()

	if _, err := db.Collection("heads").InsertOne(t.Context(), bson.M{"_id": app, "number": number, "deleted": deleted, "is_deleted": deleted}); err != nil {
		t.Fatal(err)
	}
}

// sampleNames reports whether one of the samples names the revision of app
// and contains cause.
func sampleNames(samples []string, app, cause string) bool {
	for _, sample := range samples {
		if strings.Contains(sample, "("+app+"/") && strings.Contains(sample, cause) {
			return true
		}
	}

	return false
}

func TestMigrateLegacyReport(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	client := mongotest.Connect(t)
	db, adapter, repo := newNamespace(t, client)
	fixture := readFixture(t)
	updated := bytes.Replace(fixture, []byte("retries: 3"), []byte("retries: 4"), 1)
	canonical := func(yaml []byte) []byte {
		document, err := source.DecodeDocument(yaml)
		if err != nil {
			t.Fatal(err)
		}

		encoded, err := source.EncodeDocument(document)
		if err != nil {
			t.Fatal(err)
		}

		return encoded
	}
	// checkout is live at its second revision; retired was deleted after its
	// first, which stays as history.
	writeLegacy(t, db, "checkout", 1, "create", fixture)
	writeLegacy(t, db, "checkout", 2, "update", updated)
	writeHead(t, db, "checkout", 2, false)
	writeLegacy(t, db, "retired", 1, "create", bytes.Replace(fixture, []byte("application: checkout"), []byte("application: retired"), 1))

	if _, err := db.Collection("revisions").InsertOne(ctx, bson.M{
		"application": "retired", "number": 2, "deleted": true, "actor": "ops", "operation": "delete", "createdat": legacyTime,
	}); err != nil {
		t.Fatal(err)
	}

	writeHead(t, db, "retired", 2, true)
	// broken cannot be parsed by the current schema.
	writeLegacy(t, db, "broken", 1, "create", []byte("schema: {"))
	writeHead(t, db, "broken", 1, false)
	// orphan declares a zone whose scope was deleted, so its fragments
	// cannot be placed.
	orphan := bytes.Replace(fixture, []byte("application: checkout"), []byte("application: orphan"), 1)
	orphan = bytes.ReplaceAll(orphan, []byte("dc1"), []byte("dc9"))
	writeLegacy(t, db, "orphan", 1, "create", orphan)
	writeHead(t, db, "orphan", 1, false)

	if _, err := db.Collection("config_scopes").InsertOne(ctx, bson.M{
		"_id": "legacy/zone/dc9", "type": "zone", "name": "dc9", "parent_id": "legacy", "is_deleted": true,
	}); err != nil {
		t.Fatal(err)
	}

	marker := func(t *testing.T) bson.M {
		t.Helper()

		var doc bson.M
		if err := db.Collection("namespace").FindOne(ctx, bson.M{"_id": "schema_version"}).Decode(&doc); err != nil {
			t.Fatal(err)
		}

		return doc
	}

	report, err := adapter.MigrateLegacyReport(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if report.Migrated != 3 || report.Skipped != 2 || len(report.SkippedSamples) != 2 {
		t.Fatalf("first run: %+v", report)
	}

	for app, cause := range map[string]string{"broken": "revision broken/1", "orphan": store.ErrScopeDeleted.Error()} {
		if !sampleNames(report.SkippedSamples, app, cause) {
			t.Fatalf("no sample names the skipped revision of %s with its cause: %q", app, report.SkippedSamples)
		}
	}

	if sampleNames(report.SkippedSamples, "checkout", "") {
		t.Fatalf("a converted revision is listed as skipped: %q", report.SkippedSamples)
	}

	// A converted revision holds a native source and no YAML, and the live
	// head and its fragments were synchronized with it.
	var converted bson.M
	if err := db.Collection("revisions").FindOne(ctx, bson.M{"application": "checkout", "number": 2}).Decode(&converted); err != nil {
		t.Fatal(err)
	}

	if _, ok := converted["yaml"]; ok || converted["source"] == nil {
		t.Fatalf("converted revision = %v", converted)
	}

	if current, err := repo.Current(ctx, "checkout"); err != nil || current.Number != 2 || !bytes.Equal(current.YAML, canonical(updated)) {
		t.Fatalf("current revision after migration: %+v, %v", current, err)
	}

	var head bson.M
	if err := db.Collection("heads").FindOne(ctx, bson.M{"_id": "checkout"}).Decode(&head); err != nil || head["bson_storage"] != true {
		t.Fatalf("migrated head = %v, %v", head, err)
	}

	if n, err := db.Collection("config_fragments").CountDocuments(ctx, bson.M{"application_id": "checkout", "is_deleted": false}); err != nil || n != 4 {
		t.Fatalf("active fragments of checkout: %d, %v; want 4", n, err)
	}

	if n, err := db.Collection("config_fragments").CountDocuments(ctx, bson.M{"application_id": "retired"}); err != nil || n != 0 {
		t.Fatalf("the history of a deleted application gained fragments: %d, %v", n, err)
	}
	// A skipped revision is left as it was.
	var skipped bson.M
	if err := db.Collection("revisions").FindOne(ctx, bson.M{"application": "broken", "number": 1}).Decode(&skipped); err != nil {
		t.Fatal(err)
	}

	if yaml, ok := skipped["yaml"].(bson.Binary); !ok || string(yaml.Data) != "schema: {" || skipped["source"] != nil {
		t.Fatalf("a skipped revision was changed: %v", skipped)
	}

	first := marker(t)
	if first["schema_version"] != int32(2) || first["skipped"] != int32(2) || first["completed_at"] == nil {
		t.Fatalf("schema marker = %v", first)
	}

	// A repeated run finds nothing to convert and leaves the marker as it is.
	if n, err := adapter.MigrateLegacy(ctx); err != nil || n != 0 {
		t.Fatalf("second run: %d, %v; want no conversion", n, err)
	}

	again, err := adapter.MigrateLegacyReport(ctx)
	if err != nil || again.Migrated != 0 || again.Skipped != 2 || len(again.SkippedSamples) != 2 {
		t.Fatalf("third run: %+v, %v", again, err)
	}

	if got := marker(t); got["completed_at"] != first["completed_at"] || got["schema_version"] != first["schema_version"] {
		t.Fatalf("a repeated run changed the marker: %v, was %v", got, first)
	}
	// Once the operator repairs a revision, a later run converts it.
	repaired := bytes.Replace(fixture, []byte("application: checkout"), []byte("application: broken"), 1)
	if _, err := db.Collection("revisions").UpdateOne(ctx, bson.M{"application": "broken"}, bson.M{"$set": bson.M{"yaml": repaired}}); err != nil {
		t.Fatal(err)
	}

	fixed, err := adapter.MigrateLegacyReport(ctx)
	if err != nil || fixed.Migrated != 1 || fixed.Skipped != 1 {
		t.Fatalf("run after the repair: %+v, %v", fixed, err)
	}

	if got := marker(t); got["skipped"] != int32(1) {
		t.Fatalf("marker after the repair = %v", got)
	}

	if current, err := repo.Current(ctx, "broken"); err != nil || current.Number != 1 || !bytes.Equal(current.YAML, canonical(repaired)) {
		t.Fatalf("repaired revision: %+v, %v", current, err)
	}

	t.Run("concurrent runs convert every revision once", func(t *testing.T) {
		db, adapter, repo := newNamespace(t, client)
		for i := range 12 {
			writeLegacy(t, db, "app", int64(i+1), "create", fixture)
		}

		writeHead(t, db, "app", 12, false)

		type result struct {
			migrated int
			err      error
		}

		start := make(chan struct{})
		results := make(chan result, 2)

		for range 2 {
			go func() {
				<-start

				report, err := adapter.MigrateLegacyReport(t.Context())
				results <- result{report.Migrated, err}
			}()
		}

		close(start)

		total := 0

		for range 2 {
			got := <-results
			if got.err != nil {
				t.Fatal(got.err)
			}

			total += got.migrated
		}

		if total != 12 {
			t.Fatalf("concurrent runs converted %d revisions; want 12", total)
		}

		if n, err := db.Collection("namespace").CountDocuments(t.Context(), bson.M{"_id": "schema_version"}); err != nil || n != 1 {
			t.Fatalf("schema markers: %d, %v; want one", n, err)
		}

		if current, err := repo.Current(t.Context(), "app"); err != nil || current.Number != 12 || !bytes.Equal(current.YAML, canonical(fixture)) {
			t.Fatalf("current revision after concurrent runs: %+v, %v", current, err)
		}
	})
}

func TestMigrateLegacyReportsRequestErrors(t *testing.T) {
	adapter := driver.New(mongotest.Database(t, mongotest.Connect(t), "ucs_test"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := adapter.MigrateLegacyReport(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled migration = %v, want the context error", err)
	}
}

func TestDeleteScope(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	client := mongotest.Connect(t)

	db, adapter, repo := newNamespace(t, client)
	for _, id := range []string{"", "default"} {
		if err := adapter.DeleteScope(ctx, id); err == nil {
			t.Fatalf("DeleteScope(%q) succeeded", id)
		}
	}

	fixture := readFixture(t)
	payments := bytes.Replace(fixture, []byte("application: checkout"), []byte("application: payments"), 1)
	// cut removes everything from the marker line on, so the application
	// keeps its zone but loses its host, or loses both.
	cut := func(yaml []byte, marker string) []byte {
		if i := bytes.Index(yaml, []byte(marker)); i >= 0 {
			return yaml[:i]
		}

		return yaml
	}
	withoutHost := func(yaml []byte) []byte { return cut(yaml, "  hosts:") }

	withoutZone := func(yaml []byte) []byte { return cut(yaml, "  zones:") }
	if bytes.Equal(withoutHost(fixture), fixture) || bytes.Equal(withoutZone(fixture), withoutHost(fixture)) {
		t.Fatal("fixture must declare a zone and a host")
	}

	for _, m := range []store.Mutation{
		{Application: "checkout", Actor: "ops", Operation: store.Create, YAML: fixture},
		{Application: "payments", Actor: "ops", Operation: store.Create, YAML: payments},
	} {
		if _, err := repo.Publish(ctx, m); err != nil {
			t.Fatal(err)
		}
	}

	const zone, host = "legacy/zone/dc1", "legacy/zone/dc1/server/worker-01"
	// Scope ids are shared by every application that declares them: the
	// scopes are in use while both applications do.
	for _, id := range []string{host, zone} {
		if err := adapter.DeleteScope(ctx, id); err == nil || !strings.Contains(err.Error(), "active") {
			t.Fatalf("DeleteScope(%q) while applications use it = %v; want it refused", id, err)
		}
	}

	if _, err := repo.Publish(ctx, store.Mutation{Application: "checkout", Actor: "ops", Operation: store.Update, Expected: 1, YAML: withoutHost(fixture)}); err != nil {
		t.Fatal(err)
	}
	// payments still declares the host.
	if err := adapter.DeleteScope(ctx, host); err == nil {
		t.Fatal("the host scope was deleted while payments uses it")
	}

	if _, err := repo.Publish(ctx, store.Mutation{Application: "payments", Actor: "ops", Operation: store.Update, Expected: 1, YAML: withoutHost(payments)}); err != nil {
		t.Fatal(err)
	}

	if err := adapter.DeleteScope(ctx, host); err != nil {
		t.Fatalf("DeleteScope of the unused host scope: %v", err)
	}

	var scope bson.M
	if err := db.Collection("config_scopes").FindOne(ctx, bson.M{"_id": host}).Decode(&scope); err != nil || scope["is_deleted"] != true {
		t.Fatalf("deleted scope = %v, %v", scope, err)
	}
	// The zone is still in use by its own fragments.
	if err := adapter.DeleteScope(ctx, zone); err == nil {
		t.Fatal("the zone was deleted while applications override values in it")
	}

	for _, m := range []store.Mutation{
		{Application: "checkout", Actor: "ops", Operation: store.Update, Expected: 2, YAML: withoutZone(fixture)},
		{Application: "payments", Actor: "ops", Operation: store.Update, Expected: 2, YAML: withoutZone(payments)},
	} {
		if _, err := repo.Publish(ctx, m); err != nil {
			t.Fatal(err)
		}
	}

	if err := adapter.DeleteScope(ctx, zone); err != nil {
		t.Fatalf("DeleteScope of the unused zone: %v", err)
	}

	for _, id := range []string{zone, "legacy/zone/nowhere"} {
		if err := adapter.DeleteScope(ctx, id); !errors.Is(err, store.ErrMissing) {
			t.Fatalf("DeleteScope(%q) of a deleted or unknown scope = %v; want ErrMissing", id, err)
		}
	}
	// Deletion is namespace-wide and permanent: every publication that
	// declares the scope fails, from an application that used it before and
	// from one that never did.
	newcomer := bytes.Replace(fixture, []byte("application: checkout"), []byte("application: new-comer"), 1)
	for _, m := range []store.Mutation{
		{Application: "checkout", Actor: "ops", Operation: store.Update, Expected: 3, YAML: fixture},
		{Application: "payments", Actor: "ops", Operation: store.Update, Expected: 3, YAML: payments},
		{Application: "new-comer", Actor: "ops", Operation: store.Create, YAML: newcomer},
	} {
		if _, err := repo.Publish(ctx, m); !errors.Is(err, store.ErrScopeDeleted) || !strings.Contains(err.Error(), zone) {
			t.Fatalf("publishing %s over a deleted scope = %v; want ErrScopeDeleted naming the zone", m.Application, err)
		}
	}
	// Scopes that were not deleted keep working.
	if current, err := repo.Current(ctx, "checkout"); err != nil || current.Number != 3 {
		t.Fatalf("current revision after the deletions: %+v, %v", current, err)
	}

	if _, err := repo.Publish(ctx, store.Mutation{Application: "checkout", Actor: "ops", Operation: store.Update, Expected: 3, YAML: withoutZone(fixture)}); err != nil {
		t.Fatalf("publication that declares none of the deleted scopes: %v", err)
	}
}
