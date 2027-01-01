package driver_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	store "feanor/ucs/internal/store/mongo"
	"feanor/ucs/internal/store/mongo/driver"
	"feanor/ucs/source"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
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
	type commitID struct {
		session string
		number  int64
	}
	var mu sync.Mutex
	var commits []commitID
	monitor := &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if e.CommandName != "commitTransaction" {
			return
		}
		id := e.Command.Lookup("lsid").Document()
		number := e.Command.Lookup("txnNumber").Int64()
		mu.Lock()
		defer mu.Unlock()
		commits = append(commits, commitID{string(id), number})
	}}
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetAppName(name).SetMonitor(monitor))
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
	if err := adapter.ApplySchema(ctx); err != nil {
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
	type outcome struct {
		candidate store.Mutation
		number    int64
		err       error
	}
	other := m
	other.Actor = "second-writer"
	other.YAML = bytes.Replace(data, []byte("retries: 3"), []byte("retries: 5"), 1)
	if bytes.Equal(m.YAML, other.YAML) {
		t.Fatal("fixture must produce distinct writes")
	}
	race := func(first, second store.Mutation, expected int64) outcome {
		t.Helper()
		start := make(chan struct{})
		results := make(chan outcome, 2)
		for _, candidate := range []store.Mutation{first, second} {
			go func(candidate store.Mutation) {
				<-start
				number, err := r.Publish(ctx, candidate)
				results <- outcome{candidate, number, err}
			}(candidate)
		}
		close(start)
		winner, loser := <-results, <-results
		if winner.err != nil {
			winner, loser = loser, winner
		}
		if winner.err != nil || winner.number != expected || !errors.Is(loser.err, store.ErrConflict) || loser.number != 0 {
			t.Fatalf("expected one winner and one conflict, got %d (%v) and %d (%v)", winner.number, winner.err, loser.number, loser.err)
		}
		return winner
	}
	race(m, m, 1)
	m.Operation, m.Expected = store.Update, 1
	m.YAML = bytes.Replace(data, []byte("retries: 3"), []byte("retries: 4"), 1)
	invalid := m
	invalid.YAML = []byte("application: checkout")
	if _, err := r.Publish(ctx, invalid); err == nil {
		t.Fatal("invalid source accepted")
	}
	winner := race(m, other, 2)
	document, err := source.DecodeDocument(winner.candidate.YAML)
	if err != nil {
		t.Fatal(err)
	}
	v2, err := source.EncodeDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	if current, err := r.Current(ctx, m.Application); err != nil || current.Number != 2 || current.Actor != winner.candidate.Actor || !bytes.Equal(current.YAML, v2) {
		t.Fatalf("head differs from winning update at revision %d: %v", current.Number, err)
	}
	// Simulate a populated database from before schema markers were introduced.
	ns := db.Collection("namespace")
	lock := bson.M{"_id": "application-publication"}
	before, err := ns.FindOne(ctx, lock).Raw()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ns.DeleteOne(ctx, bson.M{"_id": "schema"}); err != nil {
		t.Fatal(err)
	}
	if err := adapter.CheckSchema(ctx); !errors.Is(err, store.ErrSchemaMissing) {
		t.Fatalf("old layout: %v", err)
	}
	for range 2 {
		if err := adapter.ApplySchema(ctx); err != nil {
			t.Fatal(err)
		}
	}
	after, err := ns.FindOne(ctx, lock).Raw()
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("publication lock changed: %v", err)
	}
	for _, number := range []int64{1, 2} {
		if revision, err := r.Version(ctx, m.Application, number); err != nil || revision.Number != number {
			t.Fatalf("retained revision %d: %v", number, err)
		}
	}
	if current, err := r.Current(ctx, m.Application); err != nil || current.Number != 2 || !bytes.Equal(current.YAML, v2) {
		t.Fatalf("head changed during setup: %v", err)
	}
	m.Operation, m.Expected, m.YAML = store.Delete, 2, nil
	publish(3)
	if err := db.Collection("heads").FindOne(ctx, bson.M{"_id": m.Application, "is_deleted": true}).Err(); err != nil {
		t.Fatalf("expected flagged application head: %v", err)
	}
	if err := db.Collection("config_fragments").FindOne(ctx, bson.M{
		"application_id": m.Application, "scope_id": "legacy/zone/dc1/server/worker-01",
		"fragment": "http", "is_deleted": true, "data.timeoutMs": 500,
	}).Err(); err != nil {
		t.Fatalf("expected soft-deleted fragment with native BSON values: %v", err)
	}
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
	var pruned bson.Raw
	if err := db.Collection("revisions").FindOne(ctx, bson.M{
		"application": m.Application, "number": 2, "is_deleted": true,
	}).Decode(&pruned); err != nil || pruned.Lookup("source", "schema").Type != bson.TypeEmbeddedDocument || pruned.Lookup("yaml").Type != 0 {
		t.Fatalf("expected flagged revision with its original payload: %v", err)
	}
	versions, err := r.ListVersions(ctx, m.Application)
	if err != nil || len(versions) != 3 || versions[2].Number != 3 {
		t.Fatalf("unexpected retained history: %+v, %v", versions, err)
	}
	snapshot, err := adapter.ExportNamespace(ctx)
	if err != nil || len(snapshot.Revisions) != 3 || snapshot.Revisions[0].Number != 3 {
		t.Fatalf("unexpected archived history: %+v, %v", snapshot.Revisions, err)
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
		mu.Lock()
		commits = nil
		mu.Unlock()
		m.Operation, m.Expected, m.Target, m.YAML = store.Update, 5, 0, data
		n, err := r.Publish(ctx, m)
		if err != nil || n != 6 {
			t.Fatalf("commit recovery returned revision %d, %v", n, err)
		}
		mu.Lock()
		attempts := append([]commitID(nil), commits...)
		mu.Unlock()
		if len(attempts) < 2 {
			t.Fatalf("expected a commit retry, observed %d attempts", len(attempts))
		}
		for _, attempt := range attempts[1:] {
			if attempt != attempts[0] {
				t.Fatal("commit retry changed session or transaction number")
			}
		}
		fired := bson.D{{Key: "waitForFailPoint", Value: "failCommand"}, {Key: "timesEntered", Value: configured.Count + 1}}
		waitCtx, cancelWait := context.WithTimeout(ctx, 2*time.Second)
		defer cancelWait()
		if err := admin.RunCommand(waitCtx, fired).Err(); err != nil {
			t.Fatalf("commit error was not injected: %v", err)
		}
		if v, err := r.Current(ctx, m.Application); err != nil || v.Number != 6 {
			t.Fatalf("reconciled head %d, %v", v.Number, err)
		}
	})
}
