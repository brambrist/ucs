package cache

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/brambrist/ucs"
)

type loadFunc func(context.Context, ucs.Selector) (ucs.Snapshot, error)

func (f loadFunc) Resolve(ctx context.Context, s ucs.Selector) (ucs.Snapshot, error) {
	return f(ctx, s)
}

func mustLive(t *testing.T, reader ucs.Reader, maxEntries, maxBytes int) *Live {
	t.Helper()

	c, err := NewLive(reader, maxEntries, maxBytes)
	if err != nil {
		t.Fatal(err)
	}

	return c
}

func TestNewLiveValidatesLimits(t *testing.T) {
	t.Parallel()

	for _, limits := range [][2]int{{0, 100}, {2, 0}, {-1, 100}, {2, -1}, {0, 0}} {
		if c, err := NewLive(nil, limits[0], limits[1]); err == nil || c != nil {
			t.Errorf("limits %v: got %v, %v; want an error and no cache", limits, c, err)
		}
	}

	for _, limits := range [][2]int{{1, 1}, {2, 100}} {
		if _, err := NewLive(nil, limits[0], limits[1]); err != nil {
			t.Errorf("limits %v: %v", limits, err)
		}
	}
}

func TestResolveValidatesSelector(t *testing.T) {
	t.Parallel()

	c := mustLive(t, nil, 1, 10)
	for _, key := range []ucs.Selector{{}, {Zone: "dc1"}, {Application: "a", Host: "h"}, {Application: "."}} {
		if _, err := c.Resolve(t.Context(), key); !errors.Is(err, ucs.ErrInvalidSelector) {
			t.Errorf("%+v: got %v, want ErrInvalidSelector", key, err)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// A canceled caller never reaches the loader, here nil.
	if _, err := c.ResolveWith(ctx, ucs.Selector{Application: "a"}, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want context.Canceled", err)
	}
}

func TestSharedFillInvalidation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Uint64

		release := make(chan struct{})
		c := mustLive(t, loadFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
			n := calls.Add(1)
			if n == 1 {
				<-release
			}

			return ucs.Snapshot{Revision: n}, nil
		}), 2, 100)
		out := make(chan uint64, 2)

		for range 2 {
			go func() { v, _ := c.Resolve(t.Context(), ucs.Selector{Application: "a"}); out <- v.Revision }()
		}

		synctest.Wait()

		if calls.Load() != 1 {
			t.Fatal("duplicate fill")
		}

		c.Invalidate("a")
		close(release)

		first, second := <-out, <-out
		if first != 2 || second != 2 || calls.Load() != 2 {
			t.Fatal("stale fill escaped")
		}
	})
}

func TestExpiryAndEviction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls uint64

		c := mustLive(t, loadFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
			calls++
			return ucs.Snapshot{Revision: calls, YAML: []byte("ok")}, nil
		}), 3, 4)
		check := func(app string, n uint64) {
			t.Helper()

			v, err := c.Resolve(t.Context(), ucs.Selector{Application: app})
			if err != nil || v.Revision != n || string(v.YAML) != "ok" {
				t.Fatalf("got %+v %v", v, err)
			}

			v.YAML[0] = 'x'
		}
		check("a", 1)
		check("b", 2)
		check("a", 1)
		check("c", 3)
		check("b", 4)
		time.Sleep(30 * time.Second)
		check("b", 5)
	})
}

func TestEntryExpiryCountsFromLoadStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int

		c := mustLive(t, loadFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
			calls++

			time.Sleep(10 * time.Second)

			return ucs.Snapshot{Revision: 2, YAML: []byte("v")}, nil
		}), 1, 10)

		key := ucs.Selector{Application: "a"}
		if _, err := c.Resolve(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		// The load took 10 s of the 30 s lifetime; the entry expires 30 s
		// after the load started, not after it ended.
		time.Sleep(EntryTTL - 11*time.Second)

		if _, err := c.Resolve(t.Context(), key); err != nil || calls != 1 {
			t.Fatalf("entry expired before load start + EntryTTL: %v, %d loads", err, calls)
		}

		time.Sleep(2 * time.Second)

		if _, err := c.Resolve(t.Context(), key); err != nil || calls != 2 {
			t.Fatalf("entry outlived load start + EntryTTL: %v, %d loads", err, calls)
		}
	})
}

// A published generation expires across the TTL that follows its own, so that
// its entries do not all load again at once.
func TestPublishStaggersExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32

		c := mustLive(t, loadFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
			calls.Add(1)
			return ucs.Snapshot{Revision: 2, YAML: []byte("again")}, nil
		}), 1000, 10_000)
		at := time.Now()
		set := &WarmSet{entries: make(map[ucs.Selector]ucs.Snapshot)}

		for i := range 200 {
			key := ucs.Selector{Application: "app", Zone: "z", Host: string(rune('a'+i%26)) + string(rune('a'+i/26))}
			set.entries[key] = ucs.Snapshot{Revision: 1, YAML: []byte("published")}
		}

		resolve := func() {
			t.Helper()

			for key := range set.entries {
				if v, err := c.Resolve(t.Context(), key); err != nil {
					t.Fatal(err)
				} else if v.Revision == 1 {
					_ = v
				}
			}
		}
		half := 0

		for key := range set.entries {
			if stagger(key) < EntryTTL/2 {
				half++
			}
		}

		c.Publish(set, at)
		// at + EntryTTL: nothing has expired.
		time.Sleep(EntryTTL - time.Nanosecond)
		resolve()

		if calls.Load() != 0 {
			t.Fatalf("%d published entries expired before EntryTTL", calls.Load())
		}
		// at + 1.5 EntryTTL: the entries of the first half of the window.
		time.Sleep(EntryTTL/2 + time.Nanosecond)
		resolve()

		if calls.Load() != int32(half) || half == 0 || half == 200 {
			t.Fatalf("halfway through the stagger window %d entries reloaded, want %d: neither none nor all", calls.Load(), half)
		}
		// at + 2 EntryTTL: all of them.
		time.Sleep(EntryTTL / 2)
		resolve()

		if calls.Load() != 200 {
			t.Fatalf("%d entries reloaded by twice EntryTTL, want 200", calls.Load())
		}
	})
}

// Publish replaces everything, and a stagger never shortens the lifetime.
func TestPublishReplacesAndStaysFresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := mustLive(t, loadFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
			return ucs.Snapshot{Revision: 99, YAML: []byte("lazy")}, nil
		}), 10, 100)

		old := ucs.Selector{Application: "old"}
		if _, err := c.Resolve(t.Context(), old); err != nil {
			t.Fatal(err)
		}

		set := &WarmSet{entries: map[ucs.Selector]ucs.Snapshot{{Application: "new"}: {Revision: 5, YAML: []byte("published")}}}
		at := time.Now()
		c.Publish(set, at)
		time.Sleep(EntryTTL - time.Nanosecond)

		if v, err := c.Resolve(t.Context(), ucs.Selector{Application: "new"}); err != nil || v.Revision != 5 || string(v.YAML) != "published" {
			t.Fatalf("published entry missing: %+v %v", v, err)
		}

		if v, err := c.Resolve(t.Context(), old); err != nil || v.Revision != 99 {
			t.Fatalf("the previous generation survived Publish: %+v %v", v, err)
		}

		time.Sleep(time.Nanosecond + stagger(ucs.Selector{Application: "new"}))

		if v, err := c.Resolve(t.Context(), ucs.Selector{Application: "new"}); err != nil || v.Revision != 99 {
			t.Fatalf("entry outlived its staggered expiry: %+v %v", v, err)
		}
	})
}

func TestStaggerIsDeterministicAndBounded(t *testing.T) {
	t.Parallel()

	for _, key := range []ucs.Selector{{Application: "a"}, {Application: "a", DC: "d", Zone: "z", Host: "h"}, {Application: "", Host: "h"}} {
		d := stagger(key)
		if d < 0 || d >= EntryTTL || d != stagger(key) {
			t.Errorf("stagger(%+v) = %v", key, d)
		}
	}

	if stagger(ucs.Selector{Application: "a"}) == stagger(ucs.Selector{Application: "b"}) {
		t.Error("different selectors share a stagger")
	}
}

// ResolveWith picks the loader for the load a call starts and shares a load
// in flight whichever loader started it.
func TestResolveWithChoosesLoader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var retrying, once atomic.Int32

		retryLoader := loadFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
			retrying.Add(1)
			return ucs.Snapshot{Revision: 1, YAML: []byte("retried")}, nil
		})
		onceLoader := loadFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
			once.Add(1)
			return ucs.Snapshot{Revision: 2, YAML: []byte("once")}, nil
		})
		c := mustLive(t, retryLoader, 10, 100)

		key := ucs.Selector{Application: "a"}
		if v, err := c.ResolveWith(t.Context(), key, onceLoader); err != nil || string(v.YAML) != "once" || once.Load() != 1 || retrying.Load() != 0 {
			t.Fatalf("ResolveWith used the wrong loader: %+v %v", v, err)
		}
		// A second call hits the cache; a third after invalidation uses the default reader.
		if v, err := c.ResolveWith(t.Context(), key, onceLoader); err != nil || string(v.YAML) != "once" || once.Load() != 1 {
			t.Fatalf("cached value missing: %+v %v", v, err)
		}

		c.Invalidate("")

		if v, err := c.Resolve(t.Context(), key); err != nil || string(v.YAML) != "retried" || retrying.Load() != 1 {
			t.Fatalf("Resolve used the wrong loader: %+v %v", v, err)
		}
		// Joining a flight in flight shares it.
		c.Invalidate("")

		release := make(chan struct{})
		slow := loadFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
			<-release
			return ucs.Snapshot{Revision: 3, YAML: []byte("shared")}, nil
		})
		out := make(chan ucs.Snapshot, 2)

		go func() { v, _ := c.ResolveWith(t.Context(), key, slow); out <- v }()

		synctest.Wait()

		go func() { v, _ := c.ResolveWith(t.Context(), key, onceLoader); out <- v }()

		synctest.Wait()
		close(release)

		first, second := <-out, <-out
		if first.Revision != 3 || second.Revision != 3 || once.Load() != 1 {
			t.Fatalf("waiter did not share the flight: %d, %d, once loads %d", first.Revision, second.Revision, once.Load())
		}
	})
}

// A waiter whose own context ends leaves the flight to its owner.
func TestResolveWithWaiterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		c := mustLive(t, loadFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
			<-release
			return ucs.Snapshot{Revision: 1, YAML: []byte("v")}, nil
		}), 1, 10)
		key := ucs.Selector{Application: "a"}
		owner := make(chan error, 1)

		go func() { _, err := c.Resolve(t.Context(), key); owner <- err }()

		synctest.Wait()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		if _, err := c.ResolveWith(ctx, key, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}

		close(release)

		if err := <-owner; err != nil {
			t.Fatal(err)
		}
	})
}

func BenchmarkLiveResolveHit(b *testing.B) {
	c, err := NewLive(loadFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
		return ucs.Snapshot{Revision: 1, YAML: []byte("http:\n  timeoutMs: 500\n  retries: 3\nfeatures:\n  coupons: true\n")}, nil
	}), 4096, 64<<20)
	if err != nil {
		b.Fatal(err)
	}

	key := ucs.Selector{Application: "checkout", Zone: "dc1", Host: "worker-01"}

	ctx := context.Background()
	if _, err := c.Resolve(ctx, key); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()

	for b.Loop() {
		if _, err := c.Resolve(ctx, key); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLiveResolveMiss(b *testing.B) {
	loader := loadFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
		return ucs.Snapshot{Revision: 1, YAML: []byte("http:\n  timeoutMs: 500\n  retries: 3\nfeatures:\n  coupons: true\n")}, nil
	})

	c, err := NewLive(loader, 1, 64<<20)
	if err != nil {
		b.Fatal(err)
	}

	key := ucs.Selector{Application: "checkout"}
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		c.Invalidate("checkout")

		if _, err := c.Resolve(ctx, key); err != nil {
			b.Fatal(err)
		}
	}
}
