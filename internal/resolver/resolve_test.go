package resolver

import (
	"reflect"
	"testing"

	"github.com/brambrist/ucs"
)

func TestServerInheritsMissingPropertiesFromItsDC(t *testing.T) {
	dc := map[string]any{"timeout": 750, "retries": 3, "enabled": true, "label": "primary", "peers": []any{"dc1-peer"}}
	host := map[string]any{"retries": 0, "enabled": false, "label": "", "peers": []any{}}
	d := Document{
		Defaults: map[string]any{"http": map[string]any{"timeout": 1000}, "color": "blue"},
		Global:   map[string]any{"region": "west"},
		Zones:    map[string]map[string]any{"dc1": {"http": dc}},
		Hosts:    map[string]map[string]map[string]any{"dc1": {"server": {"http": host}}},
	}
	s := ucs.Selector{Application: "app", Zone: "dc1", Host: "server"}
	check := func(wantHTTP map[string]any) {
		t.Helper()

		got, err := d.Resolve(s)

		want := map[string]any{"http": wantHTTP, "color": "blue", "region": "west"}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("selector %+v: got %#v, %v; want %#v", s, got, err, want)
		}
	}
	check(map[string]any{"timeout": 750, "retries": 0, "enabled": false, "label": "", "peers": []any{}})

	dc["timeout"] = 900

	delete(host, "retries")
	check(map[string]any{"timeout": 900, "retries": 3, "enabled": false, "label": "", "peers": []any{}})

	s.Host = "other"

	check(dc)

	s.Zone = "dc2"

	check(map[string]any{"timeout": 1000})
}
