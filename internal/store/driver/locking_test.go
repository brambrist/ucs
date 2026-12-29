package driver_test

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/event"

	"github.com/brambrist/ucs/internal/mongotest"
	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/internal/store/driver"
)

// TestCreateRacesRestore checks that a create and a restore of the same
// application serialize through the namespace lock, whichever commits first:
// the loser sees the winner's head and reports a conflict.
func TestCreateRacesRestore(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	client := mongotest.Connect(t)
	_, origin, originRepo := newNamespace(t, client)

	fixture := readFixture(t)
	if _, err := originRepo.Publish(ctx, store.Mutation{Application: "checkout", Actor: "origin", Operation: store.Create, YAML: fixture}); err != nil {
		t.Fatal(err)
	}

	snapshot, err := origin.ExportNamespace(ctx)
	if err != nil || len(snapshot.Revisions) != 1 {
		t.Fatalf("snapshot: %+v, %v", snapshot.Revisions, err)
	}

	for attempt := range 8 {
		t.Run(strconv.Itoa(attempt), func(t *testing.T) {
			_, destination, repo := newNamespace(t, client)

			type result struct {
				number int64
				err    error
			}

			start := make(chan struct{})
			published := make(chan result, 1)
			restored := make(chan result, 1)

			go func() {
				<-start

				n, err := repo.Publish(ctx, store.Mutation{Application: "checkout", Actor: "racer", Operation: store.Create, YAML: fixture})
				published <- result{n, err}
			}()
			go func() {
				<-start

				restored <- result{err: destination.RestoreNamespace(ctx, snapshot)}
			}()

			close(start)

			p, r := <-published, <-restored

			var wantActor string

			switch {
			case r.err == nil && p.err != nil && errors.Is(p.err, store.ErrConflict) && p.number == 0:
				wantActor = "origin" // The restore committed first, and the create saw its head.
			case p.err == nil && p.number == 1 && r.err != nil && errors.Is(r.err, store.ErrNamespacePopulated):
				wantActor = "racer"
			default:
				t.Fatalf("create = %d, %v; restore = %v", p.number, p.err, r.err)
			}

			exported, err := destination.ExportNamespace(ctx)
			if err != nil || len(exported.Heads) != 1 || len(exported.Revisions) != 1 {
				t.Fatalf("namespace after the race: %+v, %v", exported, err)
			}

			if v, err := repo.Current(ctx, "checkout"); err != nil || v.Number != 1 || v.Actor != wantActor {
				t.Fatalf("current revision after the race: %+v, %v; want revision 1 by %q", v, err, wantActor)
			}
		})
	}
}

// TestAbortOutlivesRequest checks that a transaction whose request ended
// before it could finish is still aborted on the server, which releases its
// locks: a writer on another connection is not blocked by it.
func TestAbortOutlivesRequest(t *testing.T) {
	var aborts atomic.Int64

	monitor := &event.CommandMonitor{Succeeded: func(_ context.Context, e *event.CommandSucceededEvent) {
		if e.CommandName == "abortTransaction" {
			aborts.Add(1)
		}
	}}
	client := mongotest.Connect(t, mongotest.Monitor(monitor))
	db, adapter, _ := newNamespace(t, client)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	stop := errors.New("request ended inside the transaction")

	err := adapter.WithinTransaction(ctx, func(tx store.Transaction) error {
		if err := tx.AdvanceHead("checkout", 0, store.Head{Number: 1}); err != nil {
			return err
		}

		cancel()

		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatalf("WithinTransaction() = %v, want %v", err, stop)
	}

	if got := aborts.Load(); got != 1 {
		t.Fatalf("aborts acknowledged by the server after the request ended: %d, want 1", got)
	}
	// A second client has its own session pool, so the writer below cannot
	// inherit the session of the aborted transaction.
	stranger, err := store.NewRepository(driver.New(mongotest.Connect(t).Database(db.Name())), 20, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	deadline, cancelDeadline := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelDeadline()

	if n, err := stranger.Publish(deadline, store.Mutation{Application: "checkout", Actor: "next", Operation: store.Create, YAML: readFixture(t)}); err != nil || n != 1 {
		t.Fatalf("publication after the canceled transaction: revision %d, %v", n, err)
	}

	if v, err := stranger.Version(t.Context(), "checkout", 1); err != nil || v.Actor != "next" {
		t.Fatalf("revision 1 = %+v, %v; want the publication that followed the canceled transaction", v, err)
	}
}
