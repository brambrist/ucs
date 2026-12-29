// Package resolver computes effective values for a validated configuration.
package resolver

import "github.com/brambrist/ucs"

// Document holds normalized values from one application revision.
// Objects are map[string]any and arrays are []any.
type Document struct {
	Defaults map[string]any
	Global   map[string]any
	Zones    map[string]map[string]any
	Hosts    map[string]map[string]map[string]any // zone, then host
	DCs      map[string]DataCenter
}

// DataCenter holds the overrides declared for one data center: its own values
// and the zones and hosts inside it. The zero value, which an unknown name
// yields, holds nil maps and overlays nothing.
type DataCenter struct {
	Values map[string]any
	Zones  map[string]map[string]any
	Hosts  map[string]map[string]map[string]any
}

// Locality returns the data center named dc. An empty dc selects the
// application-wide locality, which holds the zones and hosts declared outside
// any data center and no values of its own. An unknown name yields the zero
// value.
func (d Document) Locality(dc string) DataCenter {
	if dc == "" {
		return DataCenter{Zones: d.Zones, Hosts: d.Hosts}
	}

	return d.DCs[dc]
}

// Resolve computes a fresh snapshot. The caller selects the application document.
func (d Document) Resolve(s ucs.Selector) (map[string]any, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}

	values := make(map[string]any)
	overlay(values, d.Defaults)
	overlay(values, d.Global)
	local := d.Locality(s.DC)
	overlay(values, local.Values)
	overlay(values, local.Zones[s.Zone])
	overlay(values, local.Hosts[s.Zone][s.Host])

	return values, nil
}

func overlay(dst, src map[string]any) {
	for key, value := range src {
		switch v := value.(type) {
		case map[string]any:
			child, _ := dst[key].(map[string]any)
			if child == nil {
				child = make(map[string]any)
				dst[key] = child
			}

			overlay(child, v)
		case []any:
			dst[key] = cloneArray(v)
		default:
			dst[key] = v
		}
	}
}

func cloneArray(values []any) []any {
	result := make([]any, len(values))
	for i, value := range values {
		switch v := value.(type) {
		case map[string]any:
			cloned := make(map[string]any, len(v))
			overlay(cloned, v)
			result[i] = cloned
		case []any:
			result[i] = cloneArray(v)
		default:
			result[i] = value
		}
	}

	return result
}
