package cache

import (
	"context"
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

func TestSharedFillInvalidation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Uint64
		release := make(chan struct{})
		c := NewLive(loadFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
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
		c := NewLive(loadFunc(func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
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
