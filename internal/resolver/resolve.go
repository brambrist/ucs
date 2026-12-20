// Package resolver computes effective values for a validated configuration.
package resolver

import "feanor/ucs"

// Document holds normalized values from one application revision.
// Objects are map[string]any and arrays are []any of scalar values.
type Document struct {
	Defaults map[string]any
	Global   map[string]any
	Zones    map[string]map[string]any
	Hosts    map[string]map[string]map[string]any // zone, then host
}

// Resolve computes a fresh snapshot. The caller selects the application document.
func (d Document) Resolve(s ucs.Selector) (map[string]any, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	values := make(map[string]any)
	overlay(values, d.Defaults)
	overlay(values, d.Global)
	if s.Zone != "" {
		overlay(values, d.Zones[s.Zone])
	}
	if s.Host != "" {
		overlay(values, d.Hosts[s.Zone][s.Host])
	}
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
			items := make([]any, len(v))
			copy(items, v)
			dst[key] = items
		default:
			dst[key] = v
		}
	}
}
