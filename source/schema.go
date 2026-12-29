package source

import (
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/brambrist/ucs/internal/resolver"
)

// object checks that v is a mapping whose keys are nonempty and, when allowed
// is given, are among the named ones. It reports the keys in sorted order, so
// that the first fault of a document does not depend on map iteration.
func object(v any, at location, allowed ...string) (map[string]any, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, at.fail("expected a mapping, found %s", describe(v))
	}

	for _, key := range slices.Sorted(maps.Keys(m)) {
		if key == "" {
			return nil, at.fail("keys must not be empty")
		}

		if len(allowed) > 0 && !slices.Contains(allowed, key) {
			return nil, at.key(key).fail("unexpected key, allowed: %s", strings.Join(allowed, ", "))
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

var kinds = []string{"object", "array", "boolean", "string", "number", "integer"}

func parseFields(v any, at location) (map[string]field, map[string]any, error) {
	m, err := object(v, at)
	if err != nil {
		return nil, nil, err
	}

	fields := make(map[string]field, len(m))

	defaults := make(map[string]any, len(m))
	for _, name := range slices.Sorted(maps.Keys(m)) {
		f, def, err := parseField(m[name], at.key(name))
		if err != nil {
			return nil, nil, err
		}

		fields[name], defaults[name] = f, coerceNumbers(f, def)
	}

	return fields, defaults, nil
}

func parseField(v any, at location) (field, any, error) {
	m, err := object(v, at, "type", "default", "description", "properties", "class", "items", "nullable")
	if err != nil {
		return field{}, nil, err
	}

	kind, _ := m["type"].(string)

	f := field{kind: kind}
	if !slices.Contains(kinds, kind) {
		return f, nil, at.key("type").fail("unsupported type %s", shown(m["type"]))
	}

	if nullable, ok := m["nullable"]; ok {
		f.nullable, ok = nullable.(bool)
		if !ok || kind == "object" {
			return f, nil, at.key("nullable").fail("nullable must be a boolean on a parameter")
		}
	}

	if desc, ok := m["description"]; ok {
		if _, ok := desc.(string); !ok {
			return f, nil, at.key("description").fail("expected a string, found %s", describe(desc))
		}
	}

	def, ok := m["default"]
	if !ok {
		return f, nil, at.fail("missing default")
	}

	if _, ok := m["items"]; ok && kind != "array" {
		return f, nil, at.key("items").fail("items requires an array")
	}

	if kind == "object" {
		return parseObject(f, m, def, at)
	}

	return parseLeaf(f, m, def, at)
}

func parseObject(f field, m map[string]any, def any, at location) (field, any, error) {
	if _, ok := m["class"]; ok {
		return f, nil, at.key("class").fail("class belongs on leaves")
	}

	children, defaults, err := parseFields(m["properties"], at.key("properties"))
	if err != nil {
		return f, nil, err
	}

	if !reflect.DeepEqual(def, defaults) {
		return f, nil, at.fail("object default must match child defaults")
	}

	f.children = children

	return f, def, nil
}

func parseLeaf(f field, m map[string]any, def any, at location) (field, any, error) {
	if _, ok := m["properties"]; ok {
		return f, nil, at.key("properties").fail("properties requires an object")
	}

	f.class, _ = m["class"].(string)
	if f.class != "system" && f.class != "business" {
		return f, nil, at.key("class").fail("expected system or business, found %s", describe(m["class"]))
	}

	if f.kind == "array" {
		item, err := object(m["items"], at.key("items"), "type")
		if err != nil {
			return f, nil, err
		}

		f.item, _ = item["type"].(string)
		if !slices.Contains([]string{"integer", "number", "boolean", "string", "any"}, f.item) {
			return f, nil, at.key("items").key("type").fail("invalid array item type %q", f.item)
		}
	}

	if err := f.check(def, at.key("default"), 1); err != nil {
		return f, nil, err
	}

	return f, def, nil
}

// check reports whether v is a valid value for the parameter the field
// describes, in defaults as well as in overrides. depth counts the levels of
// values above v.
func (f field) check(v any, at location, depth int) error {
	if depth > maxDepth {
		return at.fail("nesting deeper than %d levels", maxDepth)
	}

	if f.kind == "any" || (v == nil && f.nullable) {
		return nil
	}

	switch f.kind {
	case "object":
		m, err := object(v, at)
		if err != nil {
			return err
		}

		for _, key := range slices.Sorted(maps.Keys(m)) {
			child, ok := f.children[key]
			if !ok {
				return at.key(key).fail("unknown property")
			}

			if err := child.check(m[key], at.key(key), depth+1); err != nil {
				return err
			}
		}

		return nil
	case "array":
		items, ok := v.([]any)
		if !ok {
			break
		}

		item := field{kind: f.item}
		for i, value := range items {
			if err := item.check(value, at.index(i), depth+1); err != nil {
				return err
			}
		}

		return nil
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
		if isInteger(v) {
			return nil
		}
	}

	return at.fail("expected %s, found %s", f.kind, describe(v))
}

// shown renders a value that names a kind for an error message.
func shown(v any) string {
	switch x := v.(type) {
	case string:
		return strconv.Quote(x)
	case nil:
		return "null"
	default:
		return describe(v)
	}
}

func isInteger(v any) bool {
	switch v.(type) {
	case int, int64, uint64:
		return true
	}

	return false
}

// values checks the overrides of one scope against the parameters and returns
// them with every number leaf coerced to a float64.
func (f field) values(v any, at location) (map[string]any, error) {
	if err := f.check(v, at, 1); err != nil {
		return nil, err
	}

	m, _ := v.(map[string]any)

	return coerceNumbers(f, m).(map[string]any), nil
}

// coerceNumbers rewrites, in place, every integer that stands for a parameter
// of type number as a float64, in defaults and in overrides alike, so that a
// parameter has one Go type whatever literal the document used: 30, 30.0 and
// 3e1 all resolve to float64(30). The document itself keeps the literal.
func coerceNumbers(f field, v any) any {
	switch x := v.(type) {
	case map[string]any:
		for key, child := range x {
			if next, ok := f.children[key]; ok {
				x[key] = coerceNumbers(next, child)
			}
		}
	case []any:
		if f.kind == "array" && f.item == "number" {
			for i, item := range x {
				x[i] = asFloat(item)
			}
		}
	default:
		if f.kind == "number" {
			return asFloat(x)
		}
	}

	return v
}

func asFloat(v any) any {
	switch n := v.(type) {
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case uint64:
		return float64(n)
	}

	return v
}

func parseOverrides(d *resolver.Document, fields map[string]field, v any, at location) error {
	m, err := object(v, at, "global", "zones", "hosts", "dcs")
	if err != nil {
		return err
	}

	root := field{kind: "object", children: fields}
	if global, ok := m["global"]; ok {
		scope, err := root.values(global, at.key("global"))
		if err != nil {
			return err
		}

		d.Global = scope
	}

	legacy, err := parseLocality(root, m, at)
	if err != nil {
		return err
	}

	d.Zones, d.Hosts = legacy.Zones, legacy.Hosts
	if raw, ok := m["dcs"]; ok {
		if err := parseDataCenters(d, root, raw, at.key("dcs")); err != nil {
			return err
		}
	}

	return nil
}

func parseDataCenters(d *resolver.Document, root field, v any, at location) error {
	dcs, err := object(v, at)
	if err != nil {
		return err
	}

	d.DCs = make(map[string]resolver.DataCenter, len(dcs))
	for _, name := range slices.Sorted(maps.Keys(dcs)) {
		scopeAt := at.key(name)

		scope, err := object(dcs[name], scopeAt, "values", "zones", "hosts")
		if err != nil {
			return err
		}

		dc, err := parseLocality(root, scope, scopeAt)
		if err != nil {
			return err
		}

		if values, ok := scope["values"]; ok {
			if dc.Values, err = root.values(values, scopeAt.key("values")); err != nil {
				return err
			}
		}

		d.DCs[name] = dc
	}

	return nil
}

func parseLocality(root field, scope map[string]any, at location) (resolver.DataCenter, error) {
	var (
		local resolver.DataCenter
		err   error
	)
	if zones, ok := scope["zones"]; ok {
		if local.Zones, err = parseScopes(root, zones, at.key("zones")); err != nil {
			return local, err
		}
	}

	if hosts, ok := scope["hosts"]; ok {
		zones, err := object(hosts, at.key("hosts"))
		if err != nil {
			return local, err
		}

		local.Hosts = make(map[string]map[string]map[string]any, len(zones))
		for _, zone := range slices.Sorted(maps.Keys(zones)) {
			if local.Hosts[zone], err = parseScopes(root, zones[zone], at.key("hosts").key(zone)); err != nil {
				return local, err
			}
		}
	}

	return local, nil
}

// parseScopes validates the overrides of every scope named in v and returns
// them by scope name.
func parseScopes(root field, v any, at location) (map[string]map[string]any, error) {
	scopes, err := object(v, at)
	if err != nil {
		return nil, err
	}

	result := make(map[string]map[string]any, len(scopes))
	for _, name := range slices.Sorted(maps.Keys(scopes)) {
		if result[name], err = root.values(scopes[name], at.key(name)); err != nil {
			return nil, err
		}
	}

	return result, nil
}
