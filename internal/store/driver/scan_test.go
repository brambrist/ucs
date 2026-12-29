package driver

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/brambrist/ucs/internal/mongotest"
	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/source"
)

// TestScanMatchesPerHeadReads checks that the batched warm-up scan returns,
// in the same order, the revisions that reading every head separately returns,
// with one query per collection rather than two per application.
func TestScanMatchesPerHeadReads(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	var finds atomic.Int64

	monitor := &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if e.CommandName == "find" {
			finds.Add(1)
		}
	}}
	client := mongotest.Connect(t, mongotest.Monitor(monitor))
	db := mongotest.Database(t, client, "ucs_test")

	adapter := New(db)
	if err := adapter.Setup(ctx); err != nil {
		t.Fatal(err)
	}

	repo, err := store.NewRepository(adapter, 20, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile("../../../testdata/checkout.yaml")
	if err != nil {
		t.Fatal(err)
	}

	renamed := func(app string) []byte {
		return bytes.Replace(data, []byte("application: checkout"), []byte("application: "+app), 1)
	}
	// centers declares a data center instead of the legacy zone.
	centers := bytes.Replace(renamed("centers"), []byte("  zones:\n    dc1:\n      http: {timeoutMs: 750, retries: 3}\n"),
		[]byte("  dcs:\n    east:\n      zones:\n        dc1:\n          http: {timeoutMs: 750, retries: 3}\n"), 1)
	if bytes.Equal(centers, renamed("centers")) {
		t.Fatal("fixture must declare the legacy zone dc1")
	}

	publish := func(m store.Mutation) {
		t.Helper()

		if _, err := repo.Publish(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	publish(store.Mutation{Application: "checkout", Actor: "ops", Operation: store.Create, YAML: data})
	publish(store.Mutation{Application: "checkout", Actor: "ops", Operation: store.Update, Expected: 1, YAML: bytes.Replace(data, []byte("retries: 3"), []byte("retries: 6"), 1)})
	publish(store.Mutation{Application: "payments", Actor: "ops", Operation: store.Create, YAML: renamed("payments")})
	publish(store.Mutation{Application: "centers", Actor: "ops", Operation: store.Create, YAML: centers})
	// retired is deleted and must not be scanned.
	publish(store.Mutation{Application: "retired", Actor: "ops", Operation: store.Create, YAML: renamed("retired")})
	publish(store.Mutation{Application: "retired", Actor: "ops", Operation: store.Delete, Expected: 1})
	// legacy-app was never converted and holds its YAML as binary data.
	legacyYAML := renamed("legacy-app")
	writeLegacyRevision(t, db, "legacy-app", legacyYAML)

	var scanned, batched []store.Revision

	before := finds.Load()

	if err := adapter.ScanCurrent(ctx, func(scan func(func(store.Revision) error) error) error {
		return scan(func(v store.Revision) error {
			scanned = append(scanned, v)
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}

	if got := finds.Load() - before; got != 3 {
		t.Fatalf("ScanCurrent issued %d find commands; want one for the heads, the revisions and the fragments each", got)
	}

	if len(scanned) != 4 {
		t.Fatalf("ScanCurrent visited %d revisions: %+v; want the four live applications", len(scanned), scanned)
	}
	// Read every head separately, and the batch, in one snapshot.
	var heads []storedHead

	err = adapter.WithinTransaction(ctx, func(session store.Transaction) error {
		tx := session.(*transaction)

		var err error
		if heads, err = tx.liveHeads(); err != nil {
			return err
		}

		var batch *headBatch
		if batch, err = tx.loadHeads(heads); err != nil {
			return err
		}

		for _, head := range heads {
			v, err := tx.CurrentRevision(head.Application, head.Number)
			if err != nil {
				return err
			}

			batched = append(batched, v)

			fromBatch, err := batch.current(head)
			if err != nil {
				return err
			}

			if !reflect.DeepEqual(fromBatch, v) {
				t.Errorf("head %s: batch = %+v\nper head = %+v", head.Application, fromBatch, v)
			}
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(heads) != 4 || !reflect.DeepEqual(scanned, batched) {
		t.Fatalf("scanned revisions differ from the per-head reads in order or content:\nscanned %+v\nper head %+v", scanned, batched)
	}

	for _, v := range scanned {
		switch v.Application {
		case "checkout":
			if v.Number != 2 {
				t.Errorf("checkout: revision %d, want 2", v.Number)
			}
		case "legacy-app":
			if v.Number != 1 || v.Actor != "legacy-writer" {
				t.Errorf("legacy application: revision %d, actor %q", v.Number, v.Actor)
			}
		case "payments", "centers":
			if v.Number != 1 {
				t.Errorf("%s: revision %d, want 1", v.Application, v.Number)
			}
		default:
			t.Errorf("unexpected application %s", v.Application)
		}

		if v.Actor != "ops" && v.Application != "legacy-app" {
			t.Errorf("%s: actor %q", v.Application, v.Actor)
		}
	}
	// Each scanned revision is a source that parses for its application, and
	// a converted one is rendered in the canonical form.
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

	for _, v := range scanned {
		number, err := store.SnapshotRevision(v.Number)
		if err != nil {
			t.Errorf("%s: %v", v.Application, err)
			continue
		}

		parsed, err := source.Parse(v.YAML, number)
		if err != nil || parsed.Application() != v.Application {
			t.Errorf("%s: scanned YAML does not parse as its application: %v", v.Application, err)
		}

		if want := map[string][]byte{
			"checkout": canonical(bytes.Replace(data, []byte("retries: 3"), []byte("retries: 6"), 1)),
			"payments": canonical(renamed("payments")), "centers": canonical(centers), "legacy-app": legacyYAML,
		}[v.Application]; !bytes.Equal(v.YAML, want) {
			t.Errorf("%s: scanned YAML:\n%s\nwant:\n%s", v.Application, v.YAML, want)
		}
	}

	t.Run("visit errors end the scan", func(t *testing.T) {
		stop := errors.New("cache is full")
		if err := adapter.ScanCurrent(ctx, func(scan func(func(store.Revision) error) error) error {
			return scan(func(store.Revision) error { return stop })
		}); !errors.Is(err, stop) {
			t.Fatalf("ScanCurrent() = %v, want the error of the visitor", err)
		}
	})

	t.Run("a head without its revision is an error", func(t *testing.T) {
		if _, err := db.Collection("heads").InsertOne(ctx, bson.M{"_id": "ghost", "number": 5, "deleted": false, "is_deleted": false}); err != nil {
			t.Fatal(err)
		}

		err := adapter.ScanCurrent(ctx, func(scan func(func(store.Revision) error) error) error {
			return scan(func(store.Revision) error { return nil })
		})
		if !errors.Is(err, store.ErrMissing) || !bytes.Contains([]byte(err.Error()), []byte("ghost/5")) {
			t.Fatalf("ScanCurrent() = %v, want ErrMissing naming the head", err)
		}
	})
}

// writeLegacyRevision stores one revision in the legacy format, its YAML as
// BSON binary data without a source or fragments, and its head.
func writeLegacyRevision(t *testing.T, db *mongo.Database, app string, yaml []byte) {
	t.Helper()

	ctx := t.Context()
	if _, err := db.Collection("revisions").InsertOne(ctx, bson.M{
		"application": app, "number": 1, "deleted": false, "yaml": yaml,
		"actor": "legacy-writer", "operation": "create", "createdat": time.Unix(1, 0).UTC(), "rollbackfrom": 0,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Collection("heads").InsertOne(ctx, bson.M{"_id": app, "number": 1, "deleted": false, "is_deleted": false}); err != nil {
		t.Fatal(err)
	}
}
