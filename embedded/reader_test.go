package embedded

import (
	"bytes"
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/brambrist/ucs"
	store "github.com/brambrist/ucs/internal/store/mongo"
	"github.com/brambrist/ucs/internal/store/mongo/driver"
)

func TestLive(t *testing.T) {
	uri := os.Getenv("UCS_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("requires replica set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	name := "ucs_live_" + bson.NewObjectID().Hex()
	db := client.Database(name)
	defer db.Drop(ctx)
	a := driver.New(db)
	if err := a.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	repo, err := store.NewRepository(a, 3, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("../specs/001-unified-config/examples/checkout.yaml")
	if err != nil {
		t.Fatal(err)
	}
	m := store.Mutation{Application: "checkout", Actor: "ops", Operation: store.Create, YAML: data}
	publish := func() {
		t.Helper()
		n, err := repo.Publish(ctx, m)
		if err != nil {
			t.Fatal(err)
		}
		m.Expected = n
	}
	publish()
	var reads atomic.Int32
	var cursor atomic.Int64
	var freshStreams atomic.Int32
	resumed := make(chan struct{}, 1)
	var block atomic.Bool
	paused, release := make(chan struct{}), make(chan struct{})
	monitor := &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if e.CommandName == "getMore" && e.Command.Lookup("collection").StringValue() == "heads" {
			cursor.Store(e.Command.Lookup("getMore").Int64())
		}
		if e.CommandName == "aggregate" && !bytes.Contains(e.Command, []byte("resumeAfter")) {
			freshStreams.Add(1)
		}
		if e.CommandName == "aggregate" && bytes.Contains(e.Command, []byte("resumeAfter")) {
			select {
			case resumed <- struct{}{}:
			default:
			}
		}
		if e.CommandName == "find" {
			reads.Add(1)
			if e.Command.Lookup("find").StringValue() == "revisions" && block.CompareAndSwap(true, false) {
				close(paused)
				select {
				case <-ctx.Done():
				case <-release:
				}
			}
		}
	}}
	readerClient, err := mongo.Connect(options.Client().ApplyURI(uri).SetAppName(name).SetMonitor(monitor).SetRetryReads(false))
	if err != nil {
		t.Fatal(err)
	}
	defer readerClient.Disconnect(ctx)
	database := readerClient.Database(name)
	key := ucs.Selector{Application: "checkout", Zone: "dc1", Host: "worker-01"}
	r, err := Open(ctx, database, key, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	hit := func(reader *Reader, want uint64) {
		t.Helper()
		before := reads.Load()
		v, err := reader.Resolve(ctx, key)
		if err != nil || v.Revision != want || reads.Load() != before {
			t.Fatalf("expected warm revision %d, got %d err %v", want, v.Revision, err)
		}
	}
	hit(r, 1)
	id := cursor.Load()
	if id == 0 {
		t.Fatal("no head change stream cursor observed")
	}
	if err := db.RunCommand(ctx, bson.D{{Key: "killCursors", Value: "heads"}, {Key: "cursors", Value: bson.A{id}}}).Err(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-resumed:
	case <-time.After(5 * time.Second):
		t.Fatal("reader failed to resume its stream")
	}

	if os.Getenv("UCS_TEST_MONGO_FAILPOINTS") == "1" {
		before := freshStreams.Load()
		readsBefore := reads.Load()
		cmd := bson.D{
			{Key: "configureFailPoint", Value: "failCommand"},
			{Key: "mode", Value: bson.M{"times": 1}},
			{Key: "data", Value: bson.M{"appName": name, "failCommands": bson.A{"getMore"}, "errorCode": 286, "errorLabels": bson.A{"NonResumableChangeStreamError"}}},
		}
		if err := client.Database("admin").RunCommand(ctx, cmd).Err(); err != nil {
			t.Fatal(err)
		}
		until := time.Now().Add(5 * time.Second)
		for freshStreams.Load() == before || reads.Load() == readsBefore {
			if time.Now().After(until) {
				t.Fatal("expired stream history did not trigger a new scan")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if _, err := OpenServer(ctx, database, Options{MaxEntries: 1}); err == nil {
		t.Fatal("undersized cache accepted")
	}
	block.Store(true)
	type startup struct {
		r   *Reader
		err error
	}
	started := make(chan startup, 1)
	go func() { s, err := OpenServer(ctx, database, Options{}); started <- startup{s, err} }()
	select {
	case <-paused:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	m.Operation = store.Update
	m.YAML = bytes.Replace(data, []byte("retries: 3"), []byte("retries: 5"), 1)
	publish()
	close(release)
	server := <-started
	if server.err != nil {
		t.Fatal(server.err)
	}
	defer server.r.Close()
	hit(server.r, 2)
	wait := func(reader *Reader, rev uint64) {
		t.Helper()
		until := time.Now().Add(3 * time.Second)
		for {
			v, err := reader.Resolve(ctx, key)
			if rev == 0 && errors.Is(err, ErrMissing) {
				return
			}
			if v.Revision == rev && rev > 0 && err == nil && bytes.Contains(v.YAML, []byte("retries: 5")) && bytes.Contains(v.YAML, []byte("timeoutMs: 500")) {
				return
			}
			if time.Now().After(until) {
				t.Fatalf("waiting for %d got %+v err %v", rev, v, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	wait(r, 2)
	m.Operation, m.YAML = store.Delete, nil
	publish()
	wait(server.r, 0)
	wait(r, 0)
	m.Operation, m.Expected, m.YAML = store.Create, 0, bytes.Replace(data, []byte("retries: 3"), []byte("retries: 5"), 1)
	publish()
	wait(server.r, 4)
	wait(r, 4)
}
