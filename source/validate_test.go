package source_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/source"
)

// Every validation failure wraps ErrInvalidSource and names the path and the
// line of the first fault.
func TestParseReportsPathAndLine(t *testing.T) {
	t.Parallel()

	raw := string(fixture(t, "checkout.yaml"))
	for _, tc := range []struct {
		name, from, to string
		want           string
	}{
		{"unknown field", "application: checkout", "application: checkout\nnotes: test", "line 3: notes: unexpected key, allowed: apiVersion, application, schema, overrides"},
		{"wrong override type", "http: {timeoutMs: 500}", "http: {timeoutMs: '500'}", "line 35: overrides.hosts.dc1.worker-01.http.timeoutMs: expected integer, found a string"},
		{"null override", "http: {timeoutMs: 500}", "http: {timeoutMs: null}", "line 35: overrides.hosts.dc1.worker-01.http.timeoutMs: expected integer, found null"},
		{"unknown property", "http: {timeoutMs: 500}", "http: {other: 500}", "line 35: overrides.hosts.dc1.worker-01.http.other: unknown property"},
		{"bad class", "class: business", "class: zone", "line 24: schema.features.properties.coupons.class: expected system or business, found a string"},
		{"missing leaf default", "        default: false\n", "", "line 23: schema.features.properties.coupons: missing default"},
		{"missing object default", "    default: {coupons: false}\n", "", "line 19: schema.features: missing default"},
		{"inconsistent object default", "default: {coupons: false}", "default: {coupons: true}", "line 19: schema.features: object default must match child defaults"},
		{"bad apiVersion", "apiVersion: ucs/v1", "apiVersion: [ucs/v1]", "line 1: apiVersion: expected ucs/v1, found a sequence"},
		{"application not a string", "application: checkout", "application: [checkout]", "line 2: application: invalid application name"},
		{"class on an object", "    type: object\n    description", "    type: object\n    class: system\n    description", "line 6: schema.http.class: class belongs on leaves"},
		{"items on a scalar", "        type: integer\n        class: system\n        default: 1", "        type: integer\n        items: {type: integer}\n        class: system\n        default: 1", "line 11: schema.http.properties.retries.items: items requires an array"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			edited := strings.Replace(raw, tc.from, tc.to, 1)
			if edited == raw {
				t.Fatal("fixture mutation did not apply")
			}

			_, err := source.Parse([]byte(edited), 1)
			if !errors.Is(err, source.ErrInvalidSource) {
				t.Fatalf("got %v, want ErrInvalidSource", err)
			}

			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not name %q", err, tc.want)
			}
		})
	}
}

func TestParseReportsDocumentFaults(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, document, want string
	}{
		{"empty", "", "empty document"},
		{"comment only", "# nothing here\n", "empty document"},
		{"syntax", "a: [b\n", "line 1"},
		{"not a mapping", "- a\n- b\n", "line 1: expected a mapping, found a sequence"},
		{"scalar document", "checkout\n", "line 1: expected a mapping, found a string"},
		{"two documents", "a: 1\n---\nb: 2\n", "expected exactly one YAML document"},
		{"non-string key", "1: one\n", "line 1: expected string keys, found int"},
		{"unsupported value", "a: !!binary aGk=\n", "line 1: a: unsupported YAML value binary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := source.Parse([]byte(tc.document), 1)
			if !errors.Is(err, source.ErrInvalidSource) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want ErrInvalidSource naming %q", err, tc.want)
			}
			// The public decoder reports the same faults.
			if _, err := source.DecodeDocument([]byte(tc.document)); !errors.Is(err, source.ErrInvalidSource) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("DecodeDocument got %v, want ErrInvalidSource naming %q", err, tc.want)
			}
		})
	}

	for document, want := range map[string]string{
		"apiVersion: ucs/v1\napplication: a\napplication: b\n":   "line 3: application: duplicate key",
		"apiVersion: ucs/v1\napplication: a\nschema: {'': {}}\n": "line 3: schema: keys must not be empty",
	} {
		if _, err := source.Parse([]byte(document), 1); !errors.Is(err, source.ErrInvalidSource) || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want ErrInvalidSource naming %q", document, err, want)
		}
	}

	if _, err := source.Parse(make([]byte, source.MaxSourceBytes+1), 1); !errors.Is(err, source.ErrInvalidSource) || !strings.Contains(err.Error(), "exceeds 16777216 bytes") {
		t.Errorf("oversized document: %v", err)
	}

	if document, err := source.DecodeDocument([]byte("a: 1\n")); err != nil || !reflect.DeepEqual(document, map[string]any{"a": 1}) {
		t.Errorf("DecodeDocument = %v, %v", document, err)
	}
	// The decoder carries no label of its own: it also decodes patches and
	// parameter values.
	if _, err := source.DecodeDocument([]byte("zones: [")); err == nil || strings.Contains(err.Error(), "source: ") || !errors.Is(err, source.ErrInvalidSource) {
		t.Errorf("DecodeDocument = %v", err)
	}
}

func TestParseRejectsBadArrayItemType(t *testing.T) {
	t.Parallel()

	document := "apiVersion: ucs/v1\napplication: a\nschema:\n  tags:\n    type: array\n    items: {type: object}\n    class: business\n    default: []\n"

	_, err := source.Parse([]byte(document), 1)
	if !errors.Is(err, source.ErrInvalidSource) || !strings.Contains(err.Error(), "line 6: schema.tags.items.type: invalid array item type \"object\"") {
		t.Fatalf("got %v, want ErrInvalidSource naming the item type", err)
	}
}

func TestParseValidatesApplicationName(t *testing.T) {
	t.Parallel()

	const document = "apiVersion: ucs/v1\napplication: %s\nschema: {}\n"

	for _, tc := range []struct {
		application string
		valid       bool
	}{
		{"checkout", true}, {"checkout.v2", true}, {"team/checkout", false}, {".", false}, {"..", false}, {"", false},
	} {
		t.Run("application "+tc.application, func(t *testing.T) {
			t.Parallel()

			s, err := source.Parse([]byte(strings.Replace(document, "%s", tc.application, 1)), 1)
			if tc.valid {
				if err != nil {
					t.Fatalf("valid name rejected: %v", err)
				}

				if s.Application() != tc.application {
					t.Fatalf("application = %q", s.Application())
				}

				return
			}

			if !errors.Is(err, source.ErrInvalidSource) || !errors.Is(err, ucs.ErrInvalidSelector) || !strings.Contains(err.Error(), "line 2: application:") {
				t.Fatalf("got %v, want ErrInvalidSource wrapping ErrInvalidSelector at application", err)
			}
		})
	}
}

// Nesting is bounded, and a document that exceeds the bound names the line
// where it does. The default below is the fourth node on its path, so 61
// brackets reach depth 64 and the 62nd exceeds it.
func TestParseBoundsNestingDepth(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		brackets int
		accepted bool
	}{
		{"at the bound", 61, true},
		{"one deeper", 62, false},
		{"far deeper", 5000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			nested := strings.Repeat("[", tc.brackets) + strings.Repeat("]", tc.brackets)
			document := "apiVersion: ucs/v1\napplication: example\nschema:\n  deep:\n    type: array\n    items: {type: any}\n    class: business\n    default: " + nested + "\n"

			_, err := source.Parse([]byte(document), 1)
			if tc.accepted {
				if err != nil {
					t.Fatalf("%d brackets rejected: %v", tc.brackets, err)
				}

				return
			}

			if !errors.Is(err, source.ErrInvalidSource) || !strings.Contains(err.Error(), "line 8: schema.deep.default") || !strings.Contains(err.Error(), "nesting deeper than 64 levels") {
				t.Fatalf("%d brackets: got %v, want ErrInvalidSource naming line 8 and the bound", tc.brackets, err)
			}
		})
	}
}

// A number parameter resolves to one Go type, float64, whatever literal the
// document used, while the document keeps the literal.
func TestNumberParametersResolveAsFloat64(t *testing.T) {
	t.Parallel()

	raw := []byte(`apiVersion: ucs/v1
application: example
schema:
  ratio: {type: number, class: business, default: 30}
  samples: {type: array, items: {type: number}, class: business, default: [1, 2.5]}
overrides:
  global: {ratio: 3e1, samples: [7]}
  zones:
    dev: {ratio: 30.5}
    frac: {ratio: .inf}
`)

	s, err := source.Parse(raw, 1)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		zone     string
		ratio    float64
		infinite bool
		wire     string
	}{
		{"", 30, false, "ratio: 30.0"},
		{"other", 30, false, "ratio: 30.0"},
		{"dev", 30.5, false, "ratio: 30.5"},
		{"frac", math.Inf(1), true, "ratio: .inf"},
	} {
		t.Run("zone "+tc.zone, func(t *testing.T) {
			snapshot, err := s.Resolve(context.Background(), ucs.Selector{Application: "example", Zone: tc.zone})
			if err != nil {
				t.Fatal(err)
			}

			ratio, found, err := snapshot.Lookup("ratio")
			if err != nil || !found {
				t.Fatalf("ratio = %#v, %v, %v", ratio, found, err)
			}

			value, ok := ratio.(float64)
			if !ok || (!tc.infinite && value != tc.ratio) || (tc.infinite && !math.IsInf(value, 1)) {
				t.Fatalf("ratio = %#v (%T), want float64 %v", ratio, ratio, tc.ratio)
			}

			samples, found, err := snapshot.Lookup("samples")
			if err != nil || !found || !reflect.DeepEqual(samples, []any{float64(7)}) {
				t.Fatalf("samples = %#v, %v, %v; want [7.0]", samples, found, err)
			}

			if !bytes.Contains(snapshot.YAML, []byte(tc.wire)) || !bytes.Contains(snapshot.YAML, []byte("- 7.0")) {
				t.Fatalf("whole-valued floats lost their type on the wire: %s", snapshot.YAML)
			}
		})
	}

	if yaml := s.YAML(); !bytes.Contains(yaml, []byte("ratio: 3e1")) || !bytes.Contains(yaml, []byte("default: 30}")) {
		t.Fatalf("the document lost the author's literals: %s", yaml)
	}

	provenance, err := s.Provenance(context.Background(), ucs.Selector{Application: "example", Zone: "other"}, "ratio")
	if err != nil {
		t.Fatal(err)
	}

	if value, ok := provenance.Effective.Value.(float64); !ok || value != 30 {
		t.Fatalf("provenance effective = %#v, want float64(30)", provenance.Effective.Value)
	}
}

func TestSelectorsAreStable(t *testing.T) {
	t.Parallel()
	raw := append(fixture(t, "checkout.yaml"), []byte(`  dcs:
    west:
      values: {http: {retries: 8}}
    east:
      zones:
        dev: {http: {retries: 6}}
      hosts:
        dev:
          worker-09: {http: {retries: 7}}
      values: {http: {retries: 5}}
`)...)

	s, err := source.Parse(raw, 1)
	if err != nil {
		t.Fatal(err)
	}

	want := []ucs.Selector{
		{Application: "checkout"},
		{Application: "checkout", DC: "east"},
		{Application: "checkout", DC: "east", Zone: "dev"},
		{Application: "checkout", DC: "east", Zone: "dev", Host: "worker-09"},
		{Application: "checkout", DC: "west"},
		{Application: "checkout", Zone: "dc1"},
		{Application: "checkout", Zone: "dc1", Host: "worker-01"},
	}
	for range 20 {
		if got := s.Selectors(); !slices.Equal(got, want) {
			t.Fatalf("Selectors() = %v, want %v", got, want)
		}
	}
}

func TestResolveHonoursContext(t *testing.T) {
	t.Parallel()

	s, err := source.Parse(fixture(t, "checkout.yaml"), 1)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := s.Resolve(ctx, ucs.Selector{Application: "checkout"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}

	if _, err := s.Provenance(ctx, ucs.Selector{Application: "checkout"}, "http.retries"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Provenance got %v, want context.Canceled", err)
	}

	if _, err := s.Resolve(context.Background(), ucs.Selector{Application: "other"}); err == nil {
		t.Fatal("resolved a selector of another application")
	}

	if _, err := s.Resolve(context.Background(), ucs.Selector{Application: "checkout", Host: "worker-01"}); !errors.Is(err, ucs.ErrInvalidSelector) {
		t.Fatalf("got %v, want ErrInvalidSelector", err)
	}
}

func FuzzParse(f *testing.F) {
	raw, err := os.ReadFile("../testdata/checkout.yaml")
	if err != nil {
		f.Fatal(err)
	}

	f.Add(raw, uint64(7))
	f.Add([]byte(""), uint64(0))
	f.Add([]byte("apiVersion: ucs/v1\napplication: a\nschema: {}\n"), uint64(1))
	f.Add([]byte("a: ["), uint64(1))
	f.Add([]byte("application: a/b\napiVersion: ucs/v1\n"), uint64(1))
	f.Fuzz(func(t *testing.T, data []byte, revision uint64) {
		s, err := source.Parse(data, revision)
		if err != nil {
			if !errors.Is(err, source.ErrInvalidSource) && !errors.Is(err, ucs.ErrInvalidSelector) {
				t.Fatalf("Parse returned %v, which wraps neither ErrInvalidSource nor ErrInvalidSelector", err)
			}

			return
		}

		if !bytes.Equal(s.YAML(), data) {
			t.Fatal("YAML() does not return the document")
		}

		if err := (ucs.Selector{Application: s.Application()}).Validate(); err != nil {
			t.Fatalf("accepted application %q: %v", s.Application(), err)
		}

		selectors := s.Selectors()
		for _, selector := range selectors {
			snapshot, err := s.Resolve(context.Background(), selector)
			if err != nil || snapshot.Revision != revision {
				t.Fatalf("declared selector %v does not resolve: %v", selector, err)
			}

			if _, err := snapshot.Document(); err != nil {
				t.Fatalf("resolved YAML of %v does not decode: %v", selector, err)
			}
		}

		if again := s.Selectors(); !slices.Equal(again, selectors) {
			t.Fatalf("Selectors() is not stable: %v then %v", selectors, again)
		}
	})
}

// A patch that PatchOverrides accepts yields a document that Parse accepts.
func FuzzPatchOverrides(f *testing.F) {
	raw, err := os.ReadFile("../testdata/checkout.yaml")
	if err != nil {
		f.Fatal(err)
	}

	const minimal = "apiVersion: ucs/v1\napplication: a\nschema: {}\n"

	f.Add(raw, []byte("global: {features: {coupons: false}}"))
	f.Add(raw, []byte("zones: null"))
	f.Add(raw, []byte("dcs: {east: {values: {http: {retries: 9}}}}"))
	f.Add(raw, []byte("hosts: {dc1: {worker-01: {http: {timeoutMs: 1}}}}"))
	f.Add(raw, []byte("http: 5"))
	f.Add([]byte(minimal), []byte("global: null"))
	f.Add([]byte(minimal), []byte("zones: {z: null}"))
	f.Fuzz(func(t *testing.T, current, patch []byte) {
		if len(current) > 1<<20 || len(patch) > 1<<20 {
			t.Skip()
		}

		allow := func(ucs.Selector, string) bool { return true }

		updated, err := source.PatchOverrides(current, patch, allow)
		if err != nil {
			if !errors.Is(err, source.ErrInvalidSource) && !errors.Is(err, ucs.ErrInvalidSelector) {
				t.Fatalf("PatchOverrides returned %v, which wraps neither ErrInvalidSource nor ErrInvalidSelector", err)
			}

			return
		}

		if updated == nil {
			return
		}

		before, err := source.Parse(current, 0)
		if err != nil {
			t.Fatalf("a patch was produced from a document that does not parse: %v", err)
		}

		after, err := source.Parse(updated, 0)
		if err != nil {
			t.Fatalf("Parse rejects the document PatchOverrides produced: %v\npatch: %q\ndocument:\n%s", err, patch, updated)
		}

		if after.Application() != before.Application() {
			t.Fatalf("patch changed the application from %q to %q", before.Application(), after.Application())
		}
	})
}

func BenchmarkParse(b *testing.B) {
	raw, err := os.ReadFile("../testdata/checkout.yaml")
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()

	for b.Loop() {
		if _, err := source.Parse(raw, 1); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkResolve(b *testing.B) {
	raw, err := os.ReadFile("../testdata/checkout.yaml")
	if err != nil {
		b.Fatal(err)
	}

	s, err := source.Parse(raw, 1)
	if err != nil {
		b.Fatal(err)
	}

	selector := ucs.Selector{Application: "checkout", Zone: "dc1", Host: "worker-01"}
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		if _, err := s.Resolve(ctx, selector); err != nil {
			b.Fatal(err)
		}
	}
}
