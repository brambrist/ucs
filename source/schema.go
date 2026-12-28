package source

import (
	"fmt"
	"reflect"
	"slices"

	"github.com/brambrist/ucs/internal/resolver"
)

// object checks a mapping; omitting allowed permits arbitrary property names.
func object(v any, path string, allowed ...string) (map[string]any, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: expected mapping", path)
	}
	for key := range m {
		if key == "" || (len(allowed) > 0 && !slices.Contains(allowed, key)) {
			return nil, fmt.Errorf("%s: unexpected key %q", path, key)
		}
	}
	return m, nil
}

type field struct {
	kind     string
	class    string
	item     string
	nullable bool
	children map[string]field
}

func parseFields(v any, path string) (map[string]field, map[string]any, error) {
	m, err := object(v, path)
	if err != nil {
		return nil, nil, err
	}
	fields := make(map[string]field, len(m))
	defaults := make(map[string]any, len(m))
	for name, node := range m {
		f, def, err := parseField(node, path+"."+name)
		if err != nil {
			return nil, nil, err
		}
		fields[name], defaults[name] = f, def
	}
	return fields, defaults, nil
}

func parseField(v any, path string) (field, any, error) {
	m, err := object(v, path, "type", "default", "description", "properties", "class", "items", "nullable")
	if err != nil {
		return field{}, nil, err
	}
	kind, _ := m["type"].(string)
	f := field{kind: kind}
	if !slices.Contains([]string{"object", "array", "boolean", "string", "number", "integer"}, kind) {
		return f, nil, fmt.Errorf("%s: unsupported type %q", path, kind)
	}
	if nullable, ok := m["nullable"]; ok {
		f.nullable, ok = nullable.(bool)
		if !ok || kind == "object" {
			return f, nil, fmt.Errorf("%s: nullable must be a boolean on a parameter", path)
		}
	}
	if desc, ok := m["description"]; ok {
		if _, ok := desc.(string); !ok {
			return f, nil, fmt.Errorf("%s.description: expected string", path)
		}
	}
	def, ok := m["default"]
	if !ok {
		return f, nil, fmt.Errorf("%s: missing default", path)
	}
	if _, ok := m["items"]; ok && kind != "array" {
		return f, nil, fmt.Errorf("%s: items requires array", path)
	}
	if kind == "object" {
		if _, ok := m["class"]; ok {
			return f, nil, fmt.Errorf("%s: class belongs on leaves", path)
		}
		children, defaults, err := parseFields(m["properties"], path+".properties")
		if err != nil {
			return f, nil, err
		}
		if !reflect.DeepEqual(def, defaults) {
			return f, nil, fmt.Errorf("%s: object default must match child defaults", path)
		}
		f.children = children
	} else {
		if _, ok := m["properties"]; ok {
			return f, nil, fmt.Errorf("%s: properties requires object", path)
		}
		f.class, _ = m["class"].(string)
		if f.class != "system" && f.class != "business" {
			return f, nil, fmt.Errorf("%s: expected system or business class", path)
		}
		if kind == "array" {
			item, err := object(m["items"], path+".items", "type")
			if err != nil {
				return f, nil, err
			}
			f.item, _ = item["type"].(string)
			if !slices.Contains([]string{"integer", "number", "boolean", "string", "any"}, f.item) {
				return f, nil, fmt.Errorf("%s: invalid array item type", path)
			}
		}
		if err := f.check(def, path+".default"); err != nil {
			return f, nil, err
		}
	}
	return f, def, nil
}

func (f field) check(v any, path string) error {
	if f.kind == "any" || (v == nil && f.nullable) {
		return nil
	}
	switch f.kind {
	case "object":
		m, err := object(v, path)
		if err != nil {
			return err
		}
		for key, value := range m {
			child, ok := f.children[key]
			if !ok {
				return fmt.Errorf("%s: unknown property %q", path, key)
			}
			if err := child.check(value, path+"."+key); err != nil {
				return err
			}
		}
		return nil
	case "array":
		if a, ok := v.([]any); ok {
			item := field{kind: f.item}
			for i, value := range a {
				if err := item.check(value, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
			return nil
		}
	case "boolean":
		if _, ok := v.(bool); ok {
			return nil
		}
	case "string":
		if _, ok := v.(string); ok {
			return nil
		}
	case "number":
		if _, ok := v.(float64); ok {
			return nil
		}
		fallthrough
	case "integer":
		switch v.(type) {
		case int, int64, uint64:
			return nil
		}
	}
	return fmt.Errorf("%s: expected %q", path, f.kind)
}

func parseOverrides(d *resolver.Document, fields map[string]field, v any) error {
	m, err := object(v, "overrides", "global", "zones", "hosts", "dcs")
	if err != nil {
		return err
	}
	root := field{kind: "object", children: fields}
	if v, ok := m["global"]; ok {
		if err := root.check(v, "overrides.global"); err != nil {
			return err
		}
		d.Global = v.(map[string]any)
	}
	legacy, err := parseLocality(root, m, "overrides")
	if err != nil {
		return err
	}
	d.Zones, d.Hosts = legacy.Zones, legacy.Hosts
	if v, ok := m["dcs"]; ok {
		dcs, err := object(v, "overrides.dcs")
		if err != nil {
			return err
		}
		d.DCs = make(map[string]resolver.DataCenter, len(dcs))
		for name, value := range dcs {
			path := "overrides.dcs." + name
			scope, err := object(value, path, "values", "zones", "hosts")
			if err != nil {
				return err
			}
			dc, err := parseLocality(root, scope, path)
			if err != nil {
				return err
			}
			if values, ok := scope["values"]; ok {
				if err := root.check(values, path+".values"); err != nil {
					return err
				}
				dc.Values = values.(map[string]any)
			}
			d.DCs[name] = dc
		}
	}
	return nil
}

func parseLocality(root field, scope map[string]any, path string) (resolver.DataCenter, error) {
	var local resolver.DataCenter
	var err error
	if v, ok := scope["zones"]; ok {
		local.Zones, err = parseScopes(root, v, path+".zones")
		if err != nil {
			return local, err
		}
	}
	if v, ok := scope["hosts"]; ok {
		zones, err := object(v, path+".hosts")
		if err != nil {
			return local, err
		}
		local.Hosts = make(map[string]map[string]map[string]any, len(zones))
		for zone, hosts := range zones {
			local.Hosts[zone], err = parseScopes(root, hosts, path+".hosts."+zone)
			if err != nil {
				return local, err
			}
		}
	}
	return local, nil
}

func parseScopes(root field, v any, path string) (map[string]map[string]any, error) {
	scopes, err := object(v, path)
	if err != nil {
		return nil, err
	}
	result := make(map[string]map[string]any, len(scopes))
	for name, values := range scopes {
		if err := root.check(values, path+"."+name); err != nil {
			return nil, err
		}
		result[name] = values.(map[string]any)
	}
	return result, nil
}
