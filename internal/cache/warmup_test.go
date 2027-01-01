package cache

import (
	"context"
	"errors"
	"testing"

	"github.com/brambrist/ucs"
)

func emitOne(selector ucs.Selector, snapshot ucs.Snapshot) ScanCurrent {
	return func(_ context.Context, emit func(ucs.Selector, ucs.Snapshot) error) error {
		return emit(selector, snapshot)
	}
}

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
	for range 2 {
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

	for _, bad := range []struct {
		name       string
		scan       ScanCurrent
		maxEntries int
		maxBytes   int
	}{
		{"no scanner", nil, 1, 1},
		{"no entries", scan, 0, 1},
		{"no bytes", scan, 1, 0},
	} {
		if set, err := WarmServer(context.Background(), bad.scan, bad.maxEntries, bad.maxBytes); err == nil || set != nil {
			t.Fatalf("%s: accepted, got %v, %v", bad.name, set, err)
		}
	}

	twice := func(_ context.Context, emit func(ucs.Selector, ucs.Snapshot) error) error {
		for range 2 {
			if err := emit(ucs.Selector{Application: "app"}, ucs.Snapshot{Revision: 4, YAML: []byte("x")}); err != nil {
				return err
			}
		}

		return nil
	}
	if _, err := WarmServer(context.Background(), twice, 2, 6); err == nil {
		t.Fatal("duplicate selector accepted")
	}

	if _, err := WarmServer(context.Background(), emitOne(ucs.Selector{Zone: "dc1"}, ucs.Snapshot{Revision: 4}), 2, 6); !errors.Is(err, ucs.ErrInvalidSelector) {
		t.Fatalf("invalid selector: %v", err)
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

	if _, err := WarmSelector(context.Background(), r, ucs.Selector{Zone: "x"}); !errors.Is(err, ucs.ErrInvalidSelector) || calls != 1 {
		t.Fatalf("invalid selector: %v after %d calls", err, calls)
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

func label(s ucs.Selector) []byte { return []byte(s.DC + "|" + s.Zone + "|" + s.Host) }

// A lookup walks the chain of inheritance once, through Selector.Parents.
func TestWarmSetLookupInherits(t *testing.T) {
	t.Parallel()

	host := ucs.Selector{Application: "app", DC: "east", Zone: "dev", Host: "worker-01"}
	for _, tc := range []struct {
		name   string
		staged []ucs.Selector
		want   string
	}{
		{"own view", []ucs.Selector{host}, "east|dev|worker-01"},
		{"zone", []ucs.Selector{{Application: "app", DC: "east", Zone: "dev"}}, "east|dev|"},
		{"zone before DC", []ucs.Selector{{Application: "app", DC: "east", Zone: "dev"}, {Application: "app", DC: "east"}}, "east|dev|"},
		{"DC", []ucs.Selector{{Application: "app", DC: "east"}}, "east||"},
		{"DC before application", []ucs.Selector{{Application: "app", DC: "east"}, {Application: "app"}}, "east||"},
		{"application", []ucs.Selector{{Application: "app"}}, "||"},
		{"nothing staged", nil, ""},
		{"another application", []ucs.Selector{{Application: "other"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			set := &WarmSet{entries: make(map[ucs.Selector]ucs.Snapshot), all: true}
			for _, s := range tc.staged {
				set.entries[s] = ucs.Snapshot{Revision: 1, YAML: label(s)}
			}

			v, ok := set.Lookup(host)
			if tc.want == "" {
				if ok {
					t.Fatalf("inherited from nowhere: %q, %v", v.YAML, ok)
				}

				return
			}

			if !ok || string(v.YAML) != tc.want {
				t.Fatalf("got %q, %v; want %q", v.YAML, ok, tc.want)
			}
		})
	}
	// An application-level host inherits its zone and then the application;
	// a partial generation inherits nothing; an invalid selector finds nothing.
	set := &WarmSet{entries: make(map[ucs.Selector]ucs.Snapshot), all: true}
	legacy := ucs.Selector{Application: "app", Zone: "dc1", Host: "worker-01"}

	set.entries[ucs.Selector{Application: "app"}] = ucs.Snapshot{Revision: 3, YAML: label(ucs.Selector{Application: "app"})}
	if v, ok := set.Lookup(legacy); !ok || string(v.YAML) != "||" || v.Revision != 3 {
		t.Fatalf("application-level host: %q, %+v, %v", v.YAML, v, ok)
	}

	partial := &WarmSet{entries: map[ucs.Selector]ucs.Snapshot{{Application: "app"}: {Revision: 3, YAML: []byte("app")}}}
	if _, ok := partial.Lookup(legacy); ok {
		t.Fatal("a partial generation inherited")
	}
	// An unknown host in a known zone inherits the application's view.
	if v, ok := set.Lookup(ucs.Selector{Application: "app", DC: "east", Zone: "dev", Host: "worker-02"}); !ok || string(v.YAML) != "||" {
		t.Fatalf("unknown host: %q, %v", v.YAML, ok)
	}

	for _, key := range []ucs.Selector{{}, {Zone: "dc1"}, {Application: "app", Host: "h"}} {
		if _, ok := set.Lookup(key); ok {
			t.Errorf("invalid selector %+v found a view", key)
		}
	}

	var zero WarmSet
	if _, ok := zero.Lookup(ucs.Selector{Application: "app"}); ok {
		t.Error("the zero generation found a view")
	}
}

// Refresh stages a new generation and leaves the current one intact when the
// scan fails or is interrupted; only the named applications are restaged.
func TestWarmSetRefresh(t *testing.T) {
	t.Parallel()

	stage := func(revision uint64, apps ...string) ScanCurrent {
		return func(_ context.Context, emit func(ucs.Selector, ucs.Snapshot) error) error {
			for _, app := range apps {
				if err := emit(ucs.Selector{Application: app}, ucs.Snapshot{Revision: revision, YAML: []byte(app)}); err != nil {
					return err
				}
			}

			return nil
		}
	}

	current, err := WarmServer(context.Background(), stage(1, "a", "b"), 10, 100)
	if err != nil {
		t.Fatal(err)
	}

	apps := map[string]struct{}{"a": {}}

	failing := func(context.Context, func(ucs.Selector, ucs.Snapshot) error) error { return errors.New("scan failed") }
	for name, tc := range map[string]struct {
		scan       ScanCurrent
		maxEntries int
		maxBytes   int
	}{
		"error": {failing, 10, 100},
		// The kept view of b and the restaged view of a no longer fit.
		"too many entries": {stage(2, "a"), 1, 100},
		"too many bytes":   {stage(2, "a"), 10, 1},
		// The scan of a refresh emits the affected applications only.
		"rescans an unaffected application": {stage(2, "a", "b"), 10, 100},
	} {
		next, err := current.Refresh(context.Background(), apps, tc.scan, tc.maxEntries, tc.maxBytes)
		if err == nil || next != nil {
			t.Fatalf("%s: got %v, %v; want an error and no generation", name, next, err)
		}

		for _, app := range []string{"a", "b"} {
			if v, ok := current.Lookup(ucs.Selector{Application: app}); !ok || v.Revision != 1 {
				t.Fatalf("%s: the current generation lost %s: %+v, %v", name, app, v, ok)
			}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if next, err := current.Refresh(ctx, apps, stage(2, "a"), 10, 100); next != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v, %v", next, err)
	}

	next, err := current.Refresh(context.Background(), apps, stage(2, "a"), 10, 100)
	if err != nil {
		t.Fatal(err)
	}

	if v, _ := next.Lookup(ucs.Selector{Application: "a"}); v.Revision != 2 {
		t.Fatalf("affected application not restaged: %+v", v)
	}

	if v, _ := next.Lookup(ucs.Selector{Application: "b"}); v.Revision != 1 {
		t.Fatalf("unaffected application restaged: %+v", v)
	}

	if v, _ := current.Lookup(ucs.Selector{Application: "a"}); v.Revision != 1 {
		t.Fatalf("the current generation changed: %+v", v)
	}

	if current.used != next.used || !next.all {
		t.Fatalf("generation shape changed: used %d then %d, complete %v", current.used, next.used, next.all)
	}
}
