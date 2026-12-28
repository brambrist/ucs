package cache

import (
	"context"
	"errors"
	"testing"

	"github.com/brambrist/ucs"
)

func TestWarmServer(t *testing.T) {
	s := ucs.Selector{Application: "app", Zone: "dc1"}
	raw := []byte("dc")
	scan := func(_ context.Context, emit func(ucs.Selector, ucs.Snapshot) error) error {
		if err := emit(ucs.Selector{Application: "app"}, ucs.Snapshot{Revision: 4, YAML: []byte("base")}); err != nil {
			return err
		}
		return emit(s, ucs.Snapshot{Revision: 4, YAML: raw})
	}
	set, err := WarmServer(context.Background(), scan, 2, 6)
	if err != nil {
		t.Fatal(err)
	}
	raw[0] = 'x'
	s.Host = "new"
	for i := 0; i < 2; i++ {
		v, ok := set.Lookup(s)
		if !ok || v.Revision != 4 || string(v.YAML) != "dc" {
			t.Fatalf("unexpected inherited snapshot: %+v", v)
		}
		v.YAML[0] = 'z'
	}
	for _, limits := range [][2]int{{1, 6}, {2, 5}} {
		if partial, err := WarmServer(context.Background(), scan, limits[0], limits[1]); err == nil || partial != nil {
			t.Fatal("partial warmup published")
		}
	}
}

type selectedReader func(context.Context, ucs.Selector) (ucs.Snapshot, error)

func (f selectedReader) Resolve(ctx context.Context, s ucs.Selector) (ucs.Snapshot, error) {
	return f(ctx, s)
}

func TestWarmSelector(t *testing.T) {
	s := ucs.Selector{Application: "app", Zone: "dc1"}
	calls := 0
	r := selectedReader(func(_ context.Context, got ucs.Selector) (ucs.Snapshot, error) {
		calls++
		if got != s {
			t.Fatalf("unexpected fetch: %+v", got)
		}
		return ucs.Snapshot{Revision: 1, YAML: []byte("selected")}, nil
	})
	set, err := WarmSelector(context.Background(), r, s)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := set.Lookup(s); !ok || string(v.YAML) != "selected" || calls != 1 {
		t.Fatal("selected snapshot missing")
	}
	s.Host = "other"
	if _, ok := set.Lookup(s); ok {
		t.Fatal("unloaded selector got cached response")
	}
}

func TestInterruptedScan(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	scan := func(_ context.Context, emit func(ucs.Selector, ucs.Snapshot) error) error {
		if err := emit(ucs.Selector{Application: "one"}, ucs.Snapshot{Revision: 1, YAML: []byte("one")}); err != nil {
			return err
		}
		cancel()
		return nil
	}
	if set, err := WarmServer(ctx, scan, 10, 1024); set != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, %v", set, err)
	}
}
