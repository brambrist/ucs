package source_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"feanor/ucs"
	"feanor/ucs/source"
	"gopkg.in/yaml.v3"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("../specs/001-unified-config/examples/" + name)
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
