package embedded

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/brambrist/ucs"
)

var (
	testSelector = ucs.Selector{Application: "checkout", Zone: "dc1", Host: "worker-01"}
	appSelector  = ucs.Selector{Application: "checkout"}
)

// startFake opens a selector reader over the store and the watch plan and
// waits until its subscription is reading from the first stream. The records
// of the startup — the first watch call and the warmup read — are dropped, so
// that a test waits only for what follows.
func startFake(t *testing.T, plan *watchPlan, fake *storeFake, logs *logCapture) *Reader {
	t.Helper()

	opts := testOptions()
	opts.Logger = slog.New(logs)

	r, err := start(t.Context(), opts, &testSelector, hooks{load: fake, once: fake, watch: plan.hook})
	if err != nil {
		t.Fatal(err)
	}

	synctest.Wait()
	<-plan.announced
	fake.forgetLoads()

	return r
}

func mustResolve(t *testing.T, r *Reader, once bool, selector ucs.Selector) {
	t.Helper()

	resolve := r.Resolve
	if once {
		resolve = r.ResolveOnce
	}

	snapshot, err := resolve(t.Context(), selector)
	if err != nil || snapshot.Revision != 1 || len(snapshot.YAML) == 0 {
		t.Fatalf("resolve once=%v %+v: revision %d, %q, %v", once, selector, snapshot.Revision, snapshot.YAML, err)
	}
}

// A driver error ends the stream; the reader resumes it at its token after a
// backoff and reports itself ready only once the resumed stream is live.
func TestFollowResumesAfterDriverError(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first, second := newStream(1, "start"), newStream(2, "")
		plan := newWatchPlan(t, watchOutcome{stream: first}, watchOutcome{stream: second})
		fake, logs := newStoreFake("checkout"), &logCapture{}

		r := startFake(t, plan, fake, logs)
		defer r.Close()

		if !r.Ready() || fake.calls.Load() != 1 {
			t.Fatalf("ready=%v after %d loads", r.Ready(), fake.calls.Load())
		}

		mustResolve(t, r, false, testSelector)

		interrupted := time.Now()

		first.kill(errors.New("connection reset"))

		call := <-plan.announced

		synctest.Wait()

		if string(call.token) != string(first.ResumeToken()) || len(call.token) == 0 {
			t.Fatalf("resumed with token %q, want the token of the ended stream %q", call.token, first.ResumeToken())
		}

		if wait := call.at.Sub(interrupted); wait < reconnectBase || wait >= 2*reconnectBase {
			t.Fatalf("first reconnect after %v, want inside [%v, %v)", wait, reconnectBase, 2*reconnectBase)
		}

		if !r.Ready() || !first.isClosed() || fake.calls.Load() != 1 {
			t.Fatalf("after the resume: ready=%v, closed=%v, loads=%d", r.Ready(), first.isClosed(), fake.calls.Load())
		}
		// The resume published nothing: the cache still holds the warmed value.
		mustResolve(t, r, false, testSelector)

		if fake.calls.Load() != 1 {
			t.Fatalf("a resume reloaded the cache %d times", fake.calls.Load()-1)
		}

		if value, ok := logs.errorAttr("UCS subscription interrupted"); !ok || value.Any().(error) == nil || !strings.Contains(fmt.Sprint(value.Any()), "connection reset") {
			t.Fatalf("the interruption was not logged with its error: %v", logs.messages())
		}

		if !slices.Contains(logs.messages(), "UCS subscription restored") {
			t.Fatalf("the restore was not logged: %v", logs.messages())
		}
	})
}

// Events invalidate the application's entries, and an invalidate event ends
// the stream's usefulness: the reader rebuilds the stream and the cache.
func TestFollowResyncsOnInvalidateEvent(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first, second := newStream(1, "start"), newStream(2, "")
		plan := newWatchPlan(t, watchOutcome{stream: first}, watchOutcome{stream: second})
		fake := newStoreFake("checkout")

		r := startFake(t, plan, fake, &logCapture{})
		defer r.Close()

		mustResolve(t, r, false, testSelector)
		// The entry is loaded again on the next read after the event.
		first.push("checkout")
		synctest.Wait()
		mustResolve(t, r, false, testSelector)

		if fake.calls.Load() != 2 {
			t.Fatalf("an event did not invalidate the entry: %d loads", fake.calls.Load())
		}

		first.invalidate()
		<-plan.announced
		synctest.Wait()

		if tokens := plan.tokens(); len(tokens) != 2 || tokens[1] != "" {
			t.Fatalf("watch tokens = %q, want a fresh stream after an invalidate event", tokens)
		}

		if !r.Ready() || fake.calls.Load() != 3 {
			t.Fatalf("after the resync: ready=%v, loads=%d, want 3", r.Ready(), fake.calls.Load())
		}
	})
}

// A token the server cannot resume from is dropped in favor of a resync.
func TestFollowResyncsWhenHistoryIsLost(t *testing.T) {
	t.Parallel()

	for name, err := range map[string]error{
		"history lost":             mongo.CommandError{Code: 286, Message: "ChangeStreamHistoryLost"},
		"non-resumable":            mongo.CommandError{Code: 73, Message: "InvalidId", Labels: []string{"NonResumableChangeStreamError"}},
		"history lost, wrapped":    fmt.Errorf("getMore: %w", mongo.CommandError{Code: 286}),
		"non-resumable, in a join": errors.Join(ucs.ErrUnavailable, mongo.CommandError{Code: 1, Labels: []string{"NonResumableChangeStreamError"}}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				first, second := newStream(1, "start"), newStream(2, "")
				plan := newWatchPlan(t, watchOutcome{stream: first}, watchOutcome{stream: second})

				r := startFake(t, plan, newStoreFake("checkout"), &logCapture{})
				defer r.Close()

				first.kill(err)
				<-plan.announced
				synctest.Wait()

				if tokens := plan.tokens(); len(tokens) != 2 || tokens[1] != "" {
					t.Fatalf("watch tokens = %q, want a fresh stream", tokens)
				}

				if !r.Ready() {
					t.Fatal("reader not ready after the resync")
				}
			})
		})
	}
}

// A resume that the server closes at once is not a live stream: the reader
// stays not ready, keeps the token and resumes again.
func TestFollowResumesUntilLive(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first := newStream(1, "start")
		dead := newStream(2, "")
		dead.kill(errClosed)

		failed := newStream(3, "")
		failed.kill(errors.New("socket closed"))

		live := newStream(4, "")
		plan := newWatchPlan(t, watchOutcome{stream: first}, watchOutcome{stream: dead}, watchOutcome{stream: failed}, watchOutcome{stream: live})

		r := startFake(t, plan, newStoreFake("checkout"), &logCapture{})
		defer r.Close()

		first.kill(errors.New("connection reset"))
		<-plan.announced // resume → dead
		synctest.Wait()
		<-plan.announced // resume → failed
		synctest.Wait()

		if r.Ready() {
			t.Fatal("a stream that died at once was reported live")
		}

		<-plan.announced // resume → live
		synctest.Wait()

		if tokens := plan.tokens(); !slices.Equal(tokens, []string{"", string(first.ResumeToken()), string(first.ResumeToken()), string(first.ResumeToken())}) {
			t.Fatalf("watch tokens = %q, want the same token until a stream is live", tokens)
		}

		if !r.Ready() || !dead.isClosed() || !failed.isClosed() {
			t.Fatalf("ready=%v closed=%v,%v", r.Ready(), dead.isClosed(), failed.isClosed())
		}
	})
}

// Three streams in a row that the server closed without an error force a
// resync; a stream that stayed open resets the count and the backoff.
func TestFollowEscalatesAfterCleanExits(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		streams := []*scriptedStream{newStream(1, "start")}

		outcomes := []watchOutcome{{stream: streams[0]}}
		for i := range 6 {
			streams = append(streams, newStream(int64(i+2), ""))
			outcomes = append(outcomes, watchOutcome{stream: streams[i+1]})
		}

		plan := newWatchPlan(t, outcomes...)

		r := startFake(t, plan, newStoreFake("checkout"), &logCapture{})
		defer r.Close()
		// Two clean exits are resumed; the third forces a resync.
		for i := range 2 {
			streams[i].kill(errClosed)
			<-plan.announced
			synctest.Wait()

			if tokens := plan.tokens(); tokens[len(tokens)-1] == "" {
				t.Fatalf("clean exit %d resynced instead of resuming: %q", i+1, tokens)
			}
		}

		streams[2].kill(errClosed)
		<-plan.announced
		synctest.Wait()

		if tokens := plan.tokens(); tokens[len(tokens)-1] != "" {
			t.Fatalf("three clean exits did not force a resync: %q", tokens)
		}
		// A stream that stays open for a while resets the count.
		time.Sleep(stableFor)
		streams[3].kill(errClosed)
		<-plan.announced
		synctest.Wait()

		if tokens := plan.tokens(); tokens[len(tokens)-1] == "" {
			t.Fatalf("the first clean exit after a stable stream resynced: %q", tokens)
		}

		streams[4].kill(errClosed)
		<-plan.announced
		synctest.Wait()

		if tokens := plan.tokens(); tokens[len(tokens)-1] == "" {
			t.Fatalf("the second clean exit resynced: %q", tokens)
		}

		streams[5].kill(errClosed)
		<-plan.announced
		synctest.Wait()

		if tokens := plan.tokens(); tokens[len(tokens)-1] != "" || len(tokens) != 7 {
			t.Fatalf("the third clean exit did not resync: %q", tokens)
		}
	})
}

// The wait before every reconnect lies in a window that doubles from 100 ms
// to 5 s and starts again after a stream that stayed open.
func TestFollowBackoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first := newStream(1, "start")

		outcomes := []watchOutcome{{stream: first}}
		for range 8 {
			outcomes = append(outcomes, watchOutcome{err: errors.New("server selection timed out")})
		}

		live := newStream(9, "")
		outcomes = append(outcomes, watchOutcome{stream: live})
		plan := newWatchPlan(t, outcomes...)
		fake, logs := newStoreFake("checkout"), &logCapture{}

		r := startFake(t, plan, fake, logs)
		defer r.Close()

		interrupted := time.Now()

		first.kill(errors.New("connection reset"))

		for range 8 {
			<-plan.announced
		}

		<-plan.announced // the live stream
		synctest.Wait()

		times := plan.times()
		if len(times) != 10 {
			t.Fatalf("%d watch calls, want 10", len(times))
		}

		previous, waits := interrupted, []time.Duration{}
		for _, at := range times[1:] {
			waits = append(waits, at.Sub(previous))
			previous = at
		}

		for i, wait := range waits {
			window := min(reconnectBase<<i, reconnectCap)
			if wait < window || wait >= 2*window {
				t.Fatalf("reconnect %d came after %v, want inside [%v, %v)", i+1, wait, window, 2*window)
			}
		}

		if !r.Ready() || fake.calls.Load() != 1 {
			t.Fatalf("ready=%v after %d loads; a failed reconnect must not reload", r.Ready(), fake.calls.Load())
		}

		if count := strings.Count(strings.Join(logs.messages(), "\n"), "UCS subscription reconnect failed"); count != 8 {
			t.Fatalf("%d failed reconnects logged, want 8: %v", count, logs.messages())
		}
	})
}

// Close during a resync interrupts the resync instead of waiting for it.
func TestCloseDuringResync(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first := newStream(1, "start")
		gate := make(chan struct{})
		plan := newWatchPlan(t, watchOutcome{stream: first}, watchOutcome{gate: gate})
		fake := newStoreFake("checkout")
		r := startFake(t, plan, fake, &logCapture{})
		fake.hold()
		first.invalidate()
		<-plan.announced // the resync is blocked in watch, as against a slow server
		synctest.Wait()

		if r.Ready() {
			t.Fatal("reader ready during a resync")
		}

		r.Close()
		fake.release()

		if r.Ready() {
			t.Fatal("reader ready after Close")
		}

		if _, err := r.Resolve(t.Context(), testSelector); !errors.Is(err, context.Canceled) {
			t.Fatalf("Resolve after Close: %v", err)
		}

		r.Close() // idempotent
	})
}

// Close while the reader waits to reconnect does not wait for the backoff.
func TestCloseDuringBackoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first := newStream(1, "start")
		plan := newWatchPlan(t, watchOutcome{stream: first})
		r := startFake(t, plan, newStoreFake("checkout"), &logCapture{})
		before := time.Now()

		first.kill(errClosed)
		synctest.Wait()
		r.Close()

		if elapsed := time.Since(before); elapsed >= reconnectBase {
			t.Fatalf("Close waited %v for the backoff", elapsed)
		}
	})
}

// Close while the subscription reads from a healthy stream.
func TestCloseWhileFollowing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first := newStream(1, "start")
		plan := newWatchPlan(t, watchOutcome{stream: first})
		r := startFake(t, plan, newStoreFake("checkout"), &logCapture{})

		var closers atomic.Int32

		done := make(chan struct{})

		for range 3 {
			go func() {
				r.Close()
				closers.Add(1)

				done <- struct{}{}
			}()
		}

		synctest.Wait()

		for range 3 {
			<-done
		}

		if !first.isClosed() || r.Ready() {
			t.Fatalf("stream closed=%v ready=%v", first.isClosed(), r.Ready())
		}

		if _, err := r.Resolve(t.Context(), testSelector); !errors.Is(err, context.Canceled) {
			t.Fatalf("Resolve after Close: %v", err)
		}
	})
}

// A change that lands during the warmup is accounted for before the
// generation is published: the barrier drain refreshes what it warmed.
func TestStartupRefreshesChangesOfTheWarmup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first := newStream(1, "start")
		plan := newWatchPlan(t, watchOutcome{stream: first})
		fake := newStoreFake("checkout")
		fake.hold()

		started := make(chan *Reader, 1)
		errs := make(chan error, 1)

		go func() {
			r, err := start(t.Context(), testOptions(), &testSelector, hooks{load: fake, once: fake, watch: plan.hook})
			errs <- err

			started <- r
		}()

		<-fake.loads // the warmup read is in flight
		first.push("checkout")
		fake.release()

		if err := <-errs; err != nil {
			t.Fatal(err)
		}

		r := <-started
		defer r.Close()

		synctest.Wait()
		<-plan.announced

		if fake.calls.Load() != 2 {
			t.Fatalf("%d reads, want the warmup and the refresh", fake.calls.Load())
		}

		mustResolve(t, r, false, testSelector)
	})
}

// A server reader warms every declared view from the scan, inherits for the
// scopes a view covers, and loads a change lazily.
func TestServerReader(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first, second := newStream(1, "start"), newStream(2, "")
		plan := newWatchPlan(t, watchOutcome{stream: first}, watchOutcome{stream: second})
		fake := newStoreFake("checkout", "other")
		opts := testOptions()

		r, err := start(t.Context(), opts, nil, hooks{load: fake, once: fake, watch: plan.hook, scan: fake.scan, current: fake.revision})
		if err != nil {
			t.Fatal(err)
		}

		synctest.Wait()

		defer r.Close()

		<-plan.announced
		fake.forgetLoads()

		if fake.calls.Load() != 1 {
			t.Fatalf("%d reads after warmup, want the scan alone", fake.calls.Load())
		}

		for _, selector := range []ucs.Selector{appSelector, {Application: "checkout", Zone: "dc1"}, testSelector, {Application: "other"}} {
			mustResolve(t, r, false, selector)
		}

		if fake.calls.Load() != 1 {
			t.Fatalf("a warm view was loaded again: %d reads", fake.calls.Load())
		}
		// A scope nobody declared is not in the warm generation: it is read
		// from the store, once, and cached from then on.
		undeclared := ucs.Selector{Application: "checkout", DC: "east", Zone: "dc1", Host: "worker-02"}
		mustResolve(t, r, true, undeclared)
		mustResolve(t, r, false, undeclared)

		if fake.calls.Load() != 2 {
			t.Fatalf("an undeclared scope cost %d reads, want one", fake.calls.Load()-1)
		}

		if _, err := r.Resolve(t.Context(), ucs.Selector{Application: "absent"}); !errors.Is(err, ErrMissing) || fake.calls.Load() != 3 {
			t.Fatalf("absent application: %v after %d reads", err, fake.calls.Load())
		}

		first.push("other")
		synctest.Wait()
		mustResolve(t, r, false, ucs.Selector{Application: "other"})

		if fake.calls.Load() != 4 {
			t.Fatalf("an event did not invalidate: %d reads", fake.calls.Load())
		}
		// A resync scans again.
		first.invalidate()
		<-plan.announced
		synctest.Wait()

		if !r.Ready() || fake.calls.Load() != 5 {
			t.Fatalf("after the resync: ready=%v, %d reads", r.Ready(), fake.calls.Load())
		}
	})
}

// A reader of one selector rejects other applications through the loaders it
// was given, and both resolve paths share one cache.
func TestResolvePathsShareTheCache(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var loads, onces atomic.Int32

		load := readerFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
			loads.Add(1)
			return ucs.Snapshot{Revision: 1, YAML: []byte(yaml)}, nil
		})
		once := readerFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
			onces.Add(1)
			return ucs.Snapshot{Revision: 1, YAML: []byte(yaml)}, nil
		})
		plan := newWatchPlan(t, watchOutcome{stream: newStream(1, "start")})

		r, err := start(t.Context(), testOptions(), &appSelector, hooks{load: load, once: once, watch: plan.hook})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()

		synctest.Wait()
		<-plan.announced

		warmed := loads.Load() // the startup warmed the selector through the retrying loader

		mustResolve(t, r, true, ucs.Selector{Application: "other"})

		if onces.Load() != 1 || loads.Load() != warmed {
			t.Fatalf("ResolveOnce made %d single and %d retrying loads", onces.Load(), loads.Load()-warmed)
		}

		mustResolve(t, r, false, ucs.Selector{Application: "other"})

		if onces.Load() != 1 || loads.Load() != warmed {
			t.Fatalf("Resolve did not reuse the entry of ResolveOnce: %d single and %d retrying loads", onces.Load(), loads.Load()-warmed)
		}

		r.live.Invalidate("other")
		mustResolve(t, r, false, ucs.Selector{Application: "other"})

		if loads.Load() != warmed+1 {
			t.Fatalf("Resolve made %d retrying loads after an invalidation", loads.Load()-warmed)
		}

		for _, selector := range []ucs.Selector{{}, {Zone: "dc1"}, {Application: "a/b"}, {Application: "checkout", Host: "h"}} {
			if _, err := r.Resolve(t.Context(), selector); !errors.Is(err, ucs.ErrInvalidSelector) {
				t.Errorf("Resolve(%+v): %v", selector, err)
			}
		}
	})
}
