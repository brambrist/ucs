package driver_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	store "feanor/ucs/internal/store/mongo"
	"feanor/ucs/internal/store/mongo/driver"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestReplicaSet(t *testing.T) {
	uri := os.Getenv("UCS_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("set UCS_TEST_MONGO_URI to run replica-set integration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	name := "ucs_test_" + bson.NewObjectID().Hex()
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetAppName(name))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database(name)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if err := db.Drop(cleanup); err != nil {
			t.Errorf("drop test database: %v", err)
		}
		if err := client.Disconnect(cleanup); err != nil {
			t.Errorf("disconnect: %v", err)
		}
	})
	adapter := driver.New(db)
	if err := adapter.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	r, err := store.NewRepository(adapter, 3, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("../../../../specs/001-unified-config/examples/checkout.yaml")
	if err != nil {
		t.Fatal(err)
	}
	m := store.Mutation{Application: "checkout", Actor: "integration", Operation: store.Create, YAML: data}
	publish := func(want int64) {
		t.Helper()
		n, err := r.Publish(ctx, m)
		if err != nil || n != want {
			t.Fatalf("%s: revision=%d error=%v", m.Operation, n, err)
		}
	}
	publish(1)
	m.Operation, m.Expected = store.Update, 1
	m.YAML = bytes.Replace(data, []byte("retries: 3"), []byte("retries: 4"), 1)
	v2 := bytes.Clone(m.YAML)
	invalid := m
	invalid.YAML = []byte("application: checkout")
	if _, err := r.Publish(ctx, invalid); err == nil {
		t.Fatal("invalid source accepted")
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func(candidate store.Mutation) { <-start; _, err := r.Publish(ctx, candidate); results <- err }(m)
	}
	close(start)
	a, b := <-results, <-results
	if a == nil {
		a, b = b, a
	}
	if !errors.Is(a, store.ErrConflict) || b != nil {
		t.Fatalf("expected one winner and one conflict, got %v and %v", a, b)
	}
	m.Operation, m.Expected, m.YAML = store.Delete, 2, nil
	publish(3)
	if _, err := r.Current(ctx, m.Application); !errors.Is(err, store.ErrMissing) {
		t.Fatalf("deleted current: %v", err)
	}
	m.Operation, m.Expected, m.YAML = store.Create, 0, data
	publish(4)
	m.Operation, m.Expected, m.Target, m.YAML = store.Rollback, 4, 2, nil
	publish(5)
	if _, err := r.Version(ctx, m.Application, 2); !errors.Is(err, store.ErrMissing) {
		t.Fatalf("expected pruned revision: %v", err)
	}
	if v, err := r.Version(ctx, m.Application, 3); err != nil || !v.Deleted {
		t.Fatalf("tombstone: %+v, %v", v, err)
	}
	if v, err := r.Current(ctx, m.Application); err != nil || v.Number != 5 || v.RollbackFrom != 2 || !bytes.Equal(v.YAML, v2) {
		t.Fatalf("incorrect rollback result at revision %d: %v", v.Number, err)
	}

	t.Run("ambiguous commit", func(t *testing.T) {
		if os.Getenv("UCS_TEST_MONGO_FAILPOINTS") != "1" {
			t.Skip("requires disposable replica set with test commands enabled")
		}
		// The error is attached after executing commit. Restrict its effect to
		// this client's randomly generated application name and one command.
		cmd := bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: bson.M{"times": 1}}, {Key: "data", Value: bson.M{
			"appName": name, "failCommands": bson.A{"commitTransaction"},
			"writeConcernError": bson.M{"code": 64, "errmsg": "injected acknowledgement error"},
			"errorLabels":       bson.A{"UnknownTransactionCommitResult"},
		}}}
		var configured struct{ Count int64 }
		admin := client.Database("admin")
		if err := admin.RunCommand(ctx, cmd).Decode(&configured); err != nil {
			t.Fatal(err)
		}
		m.Operation, m.Expected, m.Target, m.YAML = store.Update, 5, 0, data
		n, err := r.Publish(ctx, m)
		if err != nil || n != 6 {
			t.Fatalf("commit recovery returned revision %d, %v", n, err)
		}
		fired := bson.D{{Key: "waitForFailPoint", Value: "failCommand"}, {Key: "timesEntered", Value: configured.Count + 1}, {Key: "maxTimeMS", Value: 2000}}
		if err := admin.RunCommand(ctx, fired).Err(); err != nil {
			t.Fatalf("commit error was not injected: %v", err)
		}
		if v, err := r.Current(ctx, m.Application); err != nil || v.Number != 6 {
			t.Fatalf("reconciled head %d, %v", v.Number, err)
		}
	})
}
