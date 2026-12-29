package source_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/source"
)

const provenanceFixture = `apiVersion: ucs/v1
application: example
schema:
  http:
    type: object
    default: {timeoutMs: 1000, retries: 1}
    properties:
      timeoutMs: {type: integer, class: system, default: 1000}
      retries: {type: integer, class: system, default: 1}
  features:
    type: object
    default: {coupons: false, label: base}
    properties:
      coupons: {type: boolean, class: business, default: false}
      label: {type: string, class: business, default: base}
overrides:
  global:
    features: {coupons: true}
  zones:
    dc1:
      http: {timeoutMs: 750}
  hosts:
    dc1:
      worker-01:
        http: {timeoutMs: 500}
  dcs:
    east:
      values: {http: {retries: 5}}
      zones:
        dev:
          http: {timeoutMs: 750}
        quiet:
          features: {label: dc-label}
      hosts:
        dev:
          worker-01:
            http: {retries: 7}
`

func present(value any) source.ParameterValue {
	return source.ParameterValue{Present: true, Value: value}
}
func absent() source.ParameterValue { return source.ParameterValue{} }
func origin(scope, dc, zone, host string) *source.ParameterOrigin {
	return &source.ParameterOrigin{Scope: scope, DC: dc, Zone: zone, Host: host}
}

// Each row is one parameter at one scope: where its effective value comes
// from, what the scope itself overrides, and what the scope above supplies.
func TestProvenance(t *testing.T) {
	t.Parallel()

	s, err := source.Parse([]byte(provenanceFixture), 3)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		selector  ucs.Selector
		path      string
		effective any
		local     source.ParameterValue
		inherited source.ParameterValue
		source    *source.ParameterOrigin
	}{
		{"global override", ucs.Selector{Application: "example"}, "features.coupons", true, present(true), absent(), origin("global", "", "", "")},
		{"schema default at the application", ucs.Selector{Application: "example"}, "http.timeoutMs", 1000, absent(), absent(), origin("default", "", "", "")},
		{"schema default beside a global override", ucs.Selector{Application: "example"}, "features.label", "base", absent(), absent(), origin("default", "", "", "")},
		{"DC value", ucs.Selector{Application: "example", DC: "east"}, "http.retries", 5, present(5), present(1), origin("dc", "east", "", "")},
		{"DC inherits a default", ucs.Selector{Application: "example", DC: "east"}, "http.timeoutMs", 1000, absent(), present(1000), origin("default", "", "", "")},
		{"DC inherits a global override", ucs.Selector{Application: "example", DC: "east"}, "features.coupons", true, absent(), present(true), origin("global", "", "", "")},
		{"zone of a DC", ucs.Selector{Application: "example", DC: "east", Zone: "dev"}, "http.timeoutMs", 750, present(750), present(1000), origin("zone", "east", "dev", "")},
		{"zone of a DC inherits its DC", ucs.Selector{Application: "example", DC: "east", Zone: "dev"}, "http.retries", 5, absent(), present(5), origin("dc", "east", "", "")},
		{"unknown zone of a DC inherits the DC", ucs.Selector{Application: "example", DC: "east", Zone: "nowhere"}, "http.retries", 5, absent(), present(5), origin("dc", "east", "", "")},
		{"unknown DC resolves the application", ucs.Selector{Application: "example", DC: "west"}, "http.retries", 1, absent(), present(1), origin("default", "", "", "")},
		{"host of a DC zone", ucs.Selector{Application: "example", DC: "east", Zone: "dev", Host: "worker-01"}, "http.retries", 7, present(7), present(5), origin("server", "east", "dev", "worker-01")},
		{"host inherits its zone", ucs.Selector{Application: "example", DC: "east", Zone: "dev", Host: "worker-01"}, "http.timeoutMs", 750, absent(), present(750), origin("zone", "east", "dev", "")},
		{"host inherits a global override", ucs.Selector{Application: "example", DC: "east", Zone: "dev", Host: "worker-01"}, "features.coupons", true, absent(), present(true), origin("global", "", "", "")},
		{"unknown host inherits its zone", ucs.Selector{Application: "example", DC: "east", Zone: "dev", Host: "other"}, "http.retries", 5, absent(), present(5), origin("dc", "east", "", "")},
		{"application-level zone", ucs.Selector{Application: "example", Zone: "dc1"}, "http.timeoutMs", 750, present(750), present(1000), origin("zone", "", "dc1", "")},
		{"application-level host", ucs.Selector{Application: "example", Zone: "dc1", Host: "worker-01"}, "http.timeoutMs", 500, present(500), present(750), origin("server", "", "dc1", "worker-01")},
		{"application-level host inherits a global override", ucs.Selector{Application: "example", Zone: "dc1", Host: "worker-01"}, "features.coupons", true, absent(), present(true), origin("global", "", "", "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := s.Provenance(context.Background(), tc.selector, tc.path)
			if err != nil {
				t.Fatal(err)
			}

			if got.Effective != present(tc.effective) || got.Local != tc.local || got.Inherited != tc.inherited || !reflect.DeepEqual(got.Source, tc.source) {
				t.Fatalf("Provenance = %+v, %+v, %+v, %+v; want %+v, %+v, %+v, %+v",
					got.Effective, got.Local, got.Inherited, got.Source, present(tc.effective), tc.local, tc.inherited, tc.source)
			}
		})
	}
}

func TestProvenanceValuesAreCopies(t *testing.T) {
	t.Parallel()

	raw := strings.Replace(provenanceFixture, "label: base}", "label: [a, {deep: b}]}", 1)
	raw = strings.Replace(raw, "label: {type: string, class: business, default: base}", "label: {type: array, items: {type: any}, class: business, default: [a, {deep: b}]}", 1)
	raw = strings.Replace(raw, "features: {label: dc-label}", "features: {label: [dc]}", 1)

	s, err := source.Parse([]byte(raw), 1)
	if err != nil {
		t.Fatal(err)
	}

	got, err := s.Provenance(context.Background(), ucs.Selector{Application: "example"}, "features.label")
	if err != nil {
		t.Fatal(err)
	}

	got.Effective.Value.([]any)[1].(map[string]any)["deep"] = "changed"

	again, _ := s.Provenance(context.Background(), ucs.Selector{Application: "example"}, "features.label")
	if again.Effective.Value.([]any)[1].(map[string]any)["deep"] != "b" {
		t.Fatal("a provenance value shares state with the source")
	}
}

func TestProvenanceSequenceElementsAndErrors(t *testing.T) {
	t.Parallel()

	raw := strings.Replace(provenanceFixture, "label: base}", "label: [base]}", 1)
	raw = strings.Replace(raw, "label: {type: string, class: business, default: base}", "label: {type: array, items: {type: string}, class: business, default: [base]}", 1)
	raw = strings.Replace(raw, "features: {label: dc-label}", "features: {label: [dc, label]}", 1)

	s, err := source.Parse([]byte(raw), 1)
	if err != nil {
		t.Fatal(err)
	}
	// An element belongs to the scope that supplied the whole sequence.
	got, err := s.Provenance(context.Background(), ucs.Selector{Application: "example", DC: "east", Zone: "quiet"}, "features.label[1]")
	if err != nil || got.Effective != present("label") || got.Source == nil || *got.Source != *origin("zone", "east", "quiet", "") {
		t.Fatalf("element provenance = %+v, %+v, %v", got.Effective, got.Source, err)
	}

	ctx := context.Background()
	for _, tc := range []struct {
		path      string
		invalid   bool // the path addresses a mapping
		malformed bool
	}{
		{path: "features", invalid: true},
		{path: "features.nope"},
		{path: "features.label[9]"},
		{path: "features.label.x"},
		{path: "features..label", malformed: true},
		{path: "[0]", malformed: true},
	} {
		got, err := s.Provenance(ctx, ucs.Selector{Application: "example"}, tc.path)
		switch {
		case tc.invalid:
			if !errors.Is(err, source.ErrInvalidSource) {
				t.Errorf("Provenance(%q) = %v, want ErrInvalidSource", tc.path, err)
			}
		case tc.malformed:
			if err == nil || errors.Is(err, source.ErrInvalidSource) {
				t.Errorf("Provenance(%q) = %v, want a plain path error", tc.path, err)
			}
		default:
			if err != nil || got.Effective.Present || got.Local.Present || got.Source != nil {
				t.Errorf("Provenance(%q) = %+v, %v; want an absent parameter", tc.path, got, err)
			}
		}
	}

	if _, err := s.Provenance(ctx, ucs.Selector{Application: "other"}, "features.label"); err == nil {
		t.Error("resolved provenance for another application")
	}

	if _, err := s.Provenance(ctx, ucs.Selector{Application: "example", Host: "x"}, "features.label"); !errors.Is(err, ucs.ErrInvalidSelector) {
		t.Errorf("host without zone: %v", err)
	}
}

// Edits report a value that does not fit with the line of the input, a path
// that names nothing, and a change outside the grants.
func TestEditParameterErrors(t *testing.T) {
	t.Parallel()

	s, err := source.Parse([]byte(provenanceFixture), 1)
	if err != nil {
		t.Fatal(err)
	}

	global := ucs.Selector{Application: "example"}
	host := ucs.Selector{Application: "example", DC: "east", Zone: "dev", Host: "worker-01"}

	for _, tc := range []struct {
		name   string
		path   string
		value  string
		reset  bool
		want   string
		denied bool
	}{
		{"wrong type", "http.timeoutMs", "slow\n", false, "line 1: http.timeoutMs: expected integer, found a string", false},
		{"wrong nested type", "features.label", "- a\n", false, "line 1: features.label: expected string, found a sequence", false},
		{"null for a strict parameter", "http.retries", "null\n", false, "line 1: http.retries: expected integer, found null", false},
		{"mapping", "http", "{timeoutMs: 1}\n", false, "http: addresses a mapping; use local import", false},
		{"sequence element", "features.label[0]", "x\n", false, "features.label[0]: sequence elements cannot be updated independently", false},
		{"unknown parameter", "http.missing", "1\n", false, "http.missing: unknown parameter", false},
		{"unknown nested parameter", "nope.deeper", "1\n", false, "nope.deeper: unknown parameter", false},
		{"mapping at the scope root", "features", "{nope: 1}\n", false, "features: addresses a mapping; use local import", false},
		{"malformed path", "http..timeoutMs", "1\n", false, "", false},
		{"denied", "http.timeoutMs", "1\n", false, "", true},
		{"denied reset", "http.retries", "", true, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			allows := func(string) bool { return false }

			_, err := s.EditParameter(host, tc.path, []byte(tc.value), tc.reset, allows)
			if tc.denied {
				if !errors.Is(err, source.ErrPatchDenied) {
					t.Fatalf("got %v, want ErrPatchDenied", err)
				}

				return
			}

			if tc.name == "malformed path" {
				if err == nil || errors.Is(err, source.ErrInvalidSource) {
					t.Fatalf("got %v, want a plain path error", err)
				}

				return
			}

			if err == nil || !errors.Is(err, source.ErrInvalidSource) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want ErrInvalidSource naming %q", err, tc.want)
			}
		})
	}

	allow := func(string) bool { return true }
	if _, err := s.EditParameter(global, "http.timeoutMs", []byte("1\n"), false, allow); err != nil {
		t.Fatalf("valid edit at the global scope: %v", err)
	}

	if _, err := s.EditParameter(global, "http.timeoutMs", []byte("slow\n"), false, allow); !errors.Is(err, source.ErrInvalidSource) || !strings.Contains(err.Error(), "line 1: http.timeoutMs: expected integer") {
		t.Errorf("global scope edit: %v", err)
	}

	if _, err := s.EditParameter(global, "http.timeoutMs", []byte("1\n"), false, nil); !errors.Is(err, source.ErrPatchDenied) {
		t.Errorf("nil grants must deny every change: %v", err)
	}
}

func TestReplaceLocalErrors(t *testing.T) {
	t.Parallel()

	s, err := source.Parse([]byte(provenanceFixture), 1)
	if err != nil {
		t.Fatal(err)
	}

	zone := ucs.Selector{Application: "example", DC: "east", Zone: "quiet"}

	for _, tc := range []struct {
		name, input, want string
	}{
		{"not a mapping", "- a\n", "expected a mapping"},
		{"wrong type at a new line", "http:\n  timeoutMs: slow\n", "line 2: overrides.dcs.east.zones.quiet.http.timeoutMs: expected integer, found a string"},
		{"unknown property", "http: {nope: 1}\n", "line 1: overrides.dcs.east.zones.quiet.http.nope: unknown property"},
		{"wrong nested type", "features: {label: {deep: yes}}\n", "line 1: overrides.dcs.east.zones.quiet.features.label: expected string, found a mapping"},
		{"invalid YAML", "a: [\n", "line 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := s.ReplaceLocal(zone, []byte(tc.input), func(string) bool { return true })
			if !errors.Is(err, source.ErrInvalidSource) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want ErrInvalidSource naming %q", err, tc.want)
			}
		})
	}

	if _, err := s.ReplaceLocal(zone, []byte("http: {retries: 2}\n"), func(string) bool { return false }); !errors.Is(err, source.ErrPatchDenied) {
		t.Fatalf("got %v, want ErrPatchDenied", err)
	}
	// Replacing with the same values changes nothing and yields no document.
	local, err := s.LocalYAML(zone)
	if err != nil {
		t.Fatal(err)
	}

	if updated, err := s.ReplaceLocal(zone, local, func(string) bool { return false }); err != nil || updated != nil {
		t.Fatalf("an unchanged replacement yielded %q, %v", updated, err)
	}
}
