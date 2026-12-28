package source

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"reflect"

	"gopkg.in/yaml.v3"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/resolver"
)

// ErrPatchDenied indicates a change to an override outside the caller's grants.
var ErrPatchDenied = errors.New("override change outside granted scope")

// PatchOverrides merges a YAML mapping into overrides, authorizing every changed
// explicit leaf, including those removed by deleting an ancestor. A nil result
// indicates that no explicit override changed.
func PatchOverrides(current, patch []byte, allows func(ucs.Selector, string) bool) ([]byte, error) {
	if len(patch) > MaxSourceBytes {
		return nil, errors.New("override patch exceeds 16 MiB")
	}
	before, err := Parse(current, 0)
	if err != nil {
		return nil, err
	}
	value, err := decodeDocument(current)
	if err != nil {
		return nil, err
	}
	root, err := object(value, "source")
	if err != nil {
		return nil, err
	}
	value, err = decodeDocument(patch)
	if err != nil {
		return nil, err
	}
	changes, err := object(value, "override patch", "global", "zones", "hosts", "dcs")
	if err != nil {
		return nil, err
	}
	fields, _, err := parseFields(root["schema"], "schema")
	if err != nil {
		return nil, err
	}
	for section, depth := range map[string]int{"global": 0, "zones": 1, "hosts": 2} {
		if err := validateOverridePatch(changes[section], depth, fields, section); err != nil {
			return nil, err
		}
	}
	if changes["dcs"] != nil {
		dcs, err := object(changes["dcs"], "dcs")
		if err != nil {
			return nil, err
		}
		for dc, value := range dcs {
			if value == nil {
				continue
			}
			path := "dcs." + dc
			scope, err := object(value, path, "values", "zones", "hosts")
			if err != nil {
				return nil, err
			}
			for section, depth := range map[string]int{"values": 0, "zones": 1, "hosts": 2} {
				if err := validateOverridePatch(scope[section], depth, fields, path+"."+section); err != nil {
					return nil, err
				}
			}
		}
	}
	overrides, _ := root["overrides"].(map[string]any)
	root["overrides"] = mergePatch(overrides, changes)
	var after resolver.Document
	if err := parseOverrides(&after, fields, root["overrides"]); err != nil {
		return nil, err
	}

	selectors := make(map[ucs.Selector]struct{})
	for _, doc := range []*Source{before, {application: before.application, values: after}} {
		for _, selector := range doc.Selectors() {
			selectors[selector] = struct{}{}
		}
	}
	changed := false
	for selector := range selectors {
		old, next := explicitOverrides(before.values, selector), explicitOverrides(after, selector)
		if reflect.DeepEqual(old, next) {
			continue
		}
		for class := range changedClasses(fields, old, next) {
			if allows == nil || !allows(selector, class) {
				return nil, ErrPatchDenied
			}
			changed = true
		}
	}
	if !changed {
		return nil, nil
	}

	// Replace only the overrides node so source schema order, formatting and
	// comments are retained as far as the YAML encoder supports them.
	var document yaml.Node
	if err := yaml.NewDecoder(bytes.NewReader(current)).Decode(&document); err != nil {
		return nil, err
	}
	var replacement yaml.Node
	if err := replacement.Encode(preserveYAMLTypes(root["overrides"])); err != nil {
		return nil, err
	}
	body := document.Content[0]
	for i := 0; i < len(body.Content); i += 2 {
		if body.Content[i].Value == "overrides" {
			replacement.HeadComment = body.Content[i+1].HeadComment
			body.Content[i+1] = &replacement
			return yaml.Marshal(&document)
		}
	}
	body.Content = append(body.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "overrides"}, &replacement)
	return yaml.Marshal(&document)
}

func validateOverridePatch(value any, scopeDepth int, fields map[string]field, path string) error {
	if value == nil {
		return nil
	}
	mapping, err := object(value, path)
	if err != nil {
		return err
	}
	for key, child := range mapping {
		childPath := path + "." + key
		if scopeDepth > 0 {
			if err := validateOverridePatch(child, scopeDepth-1, fields, childPath); err != nil {
				return err
			}
			continue
		}
		option, ok := fields[key]
		if !ok {
			return fmt.Errorf("%s: unknown property", childPath)
		}
		if child == nil {
			continue
		}
		if option.kind == "object" {
			if err := validateOverridePatch(child, 0, option.children, childPath); err != nil {
				return err
			}
		} else if err := option.check(child, childPath); err != nil {
			return err
		}
	}
	return nil
}

func mergePatch(target, patch map[string]any) map[string]any {
	if target == nil {
		target = make(map[string]any)
	}
	for key, value := range patch {
		switch value := value.(type) {
		case nil:
			delete(target, key)
		case map[string]any:
			old, _ := target[key].(map[string]any)
			next := mergePatch(old, value)
			if len(next) == 0 {
				delete(target, key)
			} else {
				target[key] = next
			}
		default:
			target[key] = value
		}
	}
	return target
}

func explicitOverrides(doc resolver.Document, selector ucs.Selector) map[string]any {
	local := doc.Locality(selector.DC)
	switch {
	case selector.Host != "":
		return local.Hosts[selector.Zone][selector.Host]
	case selector.Zone != "":
		return local.Zones[selector.Zone]
	case selector.DC != "":
		return local.Values
	default:
		return doc.Global
	}
}

func changedClasses(fields map[string]field, old, next map[string]any) map[string]struct{} {
	classes := make(map[string]struct{})
	for key, field := range fields {
		previousValue, hadPrevious := old[key]
		currentValue, hasCurrent := next[key]
		if hadPrevious == hasCurrent && reflect.DeepEqual(previousValue, currentValue) {
			continue
		}
		if field.kind == "object" {
			previous, _ := old[key].(map[string]any)
			current, _ := next[key].(map[string]any)
			for class := range changedClasses(field.children, previous, current) {
				classes[class] = struct{}{}
			}
		} else if hadPrevious != hasCurrent || !equalOverride(previousValue, currentValue) {
			classes[field.class] = struct{}{}
		}
	}
	return classes
}

func equalOverride(old, next any) bool {
	switch value := old.(type) {
	case float64:
		other, ok := next.(float64)
		return ok && (value == other || (math.IsNaN(value) && math.IsNaN(other)))
	case []any:
		other, ok := next.([]any)
		if !ok || len(value) != len(other) {
			return false
		}
		for i := range value {
			if !equalOverride(value[i], other[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(old, next)
	}
}
