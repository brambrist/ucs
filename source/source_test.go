package source_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/source"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()

	data, err := os.ReadFile("../testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}

	return data
}

func values(t *testing.T, data []byte) map[string]any {
	t.Helper()

	var v map[string]any
	if err := yaml.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}

	return v
}

func TestCheckout(t *testing.T) {
	raw := fixture(t, "checkout.yaml")

	s, err := source.Parse(raw, 17)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(s.YAML(), raw) {
		t.Fatal("source changed on round trip")
	}

	for _, tc := range []struct {
		zone, host       string
		timeout, retries int
	}{
		{"", "", 1000, 1}, {"dc1", "", 750, 3}, {"dc1", "worker-01", 500, 3}, {"dc1", "other", 750, 3},
	} {
		t.Run(tc.zone+"/"+tc.host, func(t *testing.T) {
			snap, err := s.Resolve(context.Background(), ucs.Selector{Application: "checkout", Zone: tc.zone, Host: tc.host})
			if err != nil || snap.Revision != 17 {
				t.Fatalf("revision %d, error %v", snap.Revision, err)
			}

			got := values(t, snap.YAML)

			want := map[string]any{"http": map[string]any{"timeoutMs": tc.timeout, "retries": tc.retries}, "features": map[string]any{"coupons": true}}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %#v, want %#v", got, want)
			}

			if tc.host == "worker-01" && !reflect.DeepEqual(got, values(t, fixture(t, "worker-01.resolved.yaml"))) {
				t.Fatal("host fixture mismatch")
			}
		})
	}

	updated, err := source.Parse(bytes.Replace(raw, []byte("retries: 3"), []byte("retries: 0"), 1), 18)
	if err != nil {
		t.Fatal(err)
	}

	sel := ucs.Selector{Application: "checkout", Zone: "dc1", Host: "worker-01"}

	snap, err := updated.Resolve(context.Background(), sel)
	if err != nil {
		t.Fatal(err)
	}

	if got := values(t, snap.YAML)["http"]; !reflect.DeepEqual(got, map[string]any{"timeoutMs": 500, "retries": 0}) {
		t.Fatalf("after DC edit: %#v", got)
	}

	_, err = s.Resolve(context.Background(), ucs.Selector{Application: "checkout", Host: "lonely"})
	if !errors.Is(err, ucs.ErrInvalidSelector) {
		t.Fatalf("invalid selector: %v", err)
	}
}

func TestInvalidSource(t *testing.T) {
	raw := string(fixture(t, "checkout.yaml"))
	for _, tc := range []struct{ name, from, to string }{
		{"duplicate", "apiVersion:", "application: a\napiVersion:"},
		{"alias", "worker-01:\n        http: {timeoutMs: 500}", "worker-01: &a {http: {timeoutMs: 500}}\n      second: *a"},
		{"missing object default", "    default: {coupons: false}\n", ""},
		{"inconsistent object default", "default: {coupons: false}", "default: {coupons: true}"},
		{"missing leaf default", "        default: false\n", ""},
		{"unknown property", "http: {timeoutMs: 500}", "http: {other: 500}"},
		{"wrong type", "http: {timeoutMs: 500}", "http: {timeoutMs: '500'}"},
		{"null", "http: {timeoutMs: 500}", "http: {timeoutMs: null}"},
		{"unknown field", "application: checkout", "application: checkout\nnotes: test"},
		{"extra document", "application: checkout", "application: checkout\n---"},
		{"bad class", "class: business", "class: zone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edited := strings.Replace(raw, tc.from, tc.to, 1)
			if edited == raw {
				t.Fatal("invalid fixture mutation")
			}

			if _, err := source.Parse([]byte(edited), 1); err == nil {
				t.Fatal("accepted invalid source")
			}
		})
	}
}

func TestScalarArraysAndFalseOverride(t *testing.T) {
	raw := []byte(`apiVersion: ucs/v1
application: example
schema:
  switches: {type: array, items: {type: boolean}, class: business, default: [true]}
  enabled: {type: boolean, class: system, default: true}
overrides:
  global: {switches: [], enabled: false}
`)

	s, err := source.Parse(raw, 1)
	if err != nil {
		t.Fatal(err)
	}

	snap, err := s.Resolve(context.Background(), ucs.Selector{Application: "example"})
	if err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(values(t, snap.YAML), map[string]any{"switches": []any{}, "enabled": false}) {
		t.Fatalf("unexpected values: %s", snap.YAML)
	}

	if _, err := source.Parse(bytes.Replace(raw, []byte("[true]"), []byte("[1]"), 1), 1); err == nil {
		t.Fatal("accepted invalid item")
	}
}

func TestDataCenterOverrides(t *testing.T) {
	raw := append(fixture(t, "checkout.yaml"), []byte(`  dcs:
    east:
      values:
        http: {retries: 5}
      zones:
        dev:
          http: {retries: 6}
      hosts:
        dev:
          worker-01:
            http: {retries: 7}
    west:
      values:
        http: {retries: 8}
`)...)
	check := func(raw []byte, dc, zone, host string, want int) {
		t.Helper()

		src, err := source.Parse(raw, 1)
		if err != nil {
			t.Fatal(err)
		}

		s, err := src.Resolve(context.Background(), ucs.Selector{Application: "checkout", DC: dc, Zone: zone, Host: host})
		if err != nil {
			t.Fatal(err)
		}

		http := values(t, s.YAML)["http"].(map[string]any)
		if http["retries"] != want {
			t.Errorf("%s/%s/%s retries = %v, want %d", dc, zone, host, http["retries"], want)
		}
	}
	check(raw, "", "", "", 1)
	check(raw, "", "dc1", "worker-01", 3)
	check(raw, "east", "", "", 5)
	check(raw, "east", "dev", "", 6)
	check(raw, "east", "dev", "worker-01", 7)
	check(raw, "east", "unknown", "worker-01", 5)
	check(raw, "west", "dev", "worker-01", 8)
	check(raw, "unknown", "dc1", "worker-01", 1)

	patch := []byte("dcs: {east: {values: {http: {retries: 9}}}}")
	if _, err := source.PatchOverrides(raw, patch, func(s ucs.Selector, _ string) bool {
		return s.DC == "west"
	}); !errors.Is(err, source.ErrPatchDenied) {
		t.Fatalf("cross-DC patch returned %v", err)
	}

	updated, err := source.PatchOverrides(raw, patch, func(s ucs.Selector, class string) bool {
		return s == (ucs.Selector{Application: "checkout", DC: "east"}) && class == "system"
	})
	if err != nil {
		t.Fatal(err)
	}

	check(updated, "east", "unknown", "worker-01", 9)
	check(updated, "east", "dev", "worker-01", 7)
}

func TestTreePreservesParameterTypes(t *testing.T) {
	raw := []byte(`apiVersion: ucs/v1
application: example
schema:
  branch:
    type: object
    default: {name: sample, nested: {timeout: 30.0, tags: [primary, {port: 42, "a.b": true}, null], description: null}}
    properties:
      name: {type: string, class: business, default: sample}
      nested:
        type: object
        default: {timeout: 30.0, tags: [primary, {port: 42, "a.b": true}, null], description: null}
        properties:
          timeout: {type: number, class: system, default: 30.0}
          tags: {type: array, items: {type: any}, class: business, default: [primary, {port: 42, "a.b": true}, null]}
          description: {type: string, nullable: true, class: business, default: null}
overrides:
  global:
    branch:
      nested: {description: enabled}
  zones:
    dev:
      branch:
        nested: {description: null}
`)

	src, err := source.Parse(raw, 1)
	if err != nil {
		t.Fatal(err)
	}

	snapshot, err := src.Resolve(context.Background(), ucs.Selector{Application: "example", Zone: "dev"})
	if err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]any{
		"branch.name": "sample", "branch.nested.timeout": 30.0,
		"branch.nested.tags[0]": "primary", "branch.nested.tags[1].port": 42,
		`branch.nested.tags[1]["a.b"]`: true,
		"branch.nested.tags[2]":        nil, "branch.nested.description": nil,
	} {
		got, found, err := snapshot.Lookup(path)
		if err != nil || !found || !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %#v, %v, %v; want %#v", path, got, found, err, want)
		}
	}

	if _, found, err := snapshot.Lookup("branch.nested.tags[3]"); found || err != nil {
		t.Fatalf("out-of-range lookup returned found=%v, err=%v", found, err)
	}

	patch := []byte("zones: {dev: {branch: {nested: {description: null}}}}")
	if _, err := source.PatchOverrides(raw, patch, func(ucs.Selector, string) bool { return false }); !errors.Is(err, source.ErrPatchDenied) {
		t.Fatalf("removing explicit null outside a grant returned %v", err)
	}
}
