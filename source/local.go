package source

import (
	"context"
	"fmt"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/propertypath"
)

// ParameterValue is the value of one parameter and whether that parameter
// exists. An absent parameter has Present false and a nil Value. A parameter
// that is present but set to YAML null has Present true and a nil Value, so
// only Present distinguishes the two.
type ParameterValue struct {
	Present bool `yaml:"present"`
	Value   any  `yaml:"value"`
}

// ParameterOrigin identifies the scope that supplies a parameter. Scope is
// "server" for a host, "zone" for a zone, "dc" for a data center and "default"
// for the application-wide scope, which is also reported when no scope overrides
// the parameter and the schema default supplies it; DC, Zone and Host name that
// scope inside the application and are empty where they do not apply.
type ParameterOrigin struct {
	Scope string `yaml:"scope"`
	DC    string `yaml:"dc,omitempty"`
	Zone  string `yaml:"zone,omitempty"`
	Host  string `yaml:"host,omitempty"`
}

// ParameterProvenance reports where a parameter takes its value from, for one
// selector. Effective is the value the selector resolves to and Local the
// value overridden at the selector's own scope. Inherited is the value at the
// scope directly above it; an application-wide selector has none, so there
// Local repeats Effective and Inherited is absent. Source is the nearest scope,
// counted from the selector upward, that overrides the parameter, and is nil
// when the parameter is absent. An element of a sequence belongs to the scope
// that supplied the whole sequence.
type ParameterProvenance struct {
	Effective ParameterValue   `yaml:"effective"`
	Local     ParameterValue   `yaml:"local"`
	Inherited ParameterValue   `yaml:"inherited"`
	Source    *ParameterOrigin `yaml:"source"`
}

func (s *Source) validateSelector(selector ucs.Selector) error {
	if err := selector.Validate(); err != nil {
		return err
	}
	if selector.Application != s.application {
		return fmt.Errorf("application %q is absent from this source", selector.Application)
	}
	return nil
}

// LocalYAML exports the explicit overrides at a single scope.
func (s *Source) LocalYAML(selector ucs.Selector) ([]byte, error) {
	if err := s.validateSelector(selector); err != nil {
		return nil, err
	}
	// Decode fresh values so the YAML encoder can preserve whole-valued floats
	// without modifying the immutable source reader.
	local, err := DecodeDocument(s.raw)
	if err != nil {
		return nil, err
	}
	return EncodeDocument(mappingAt(local, overridePath(selector)))
}

// Provenance reports, for the parameter at path, where selector takes its value
// from. path follows the property path syntax of ucs.Snapshot.Lookup.
//
// Provenance returns the error of ctx when it has ended, ErrInvalidSelector or
// an absent application for a selector outside this source, an error for a path
// that does not parse, and an error when the path addresses a mapping instead
// of a parameter.
func (s *Source) Provenance(ctx context.Context, selector ucs.Selector, path string) (ParameterProvenance, error) {
	var result ParameterProvenance
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := s.validateSelector(selector); err != nil {
		return result, err
	}
	steps, err := propertypath.Parse(path)
	if err != nil {
		return result, err
	}
	effective, err := s.values.Resolve(selector)
	if err != nil {
		return result, err
	}
	result.Effective = findParameter(effective, steps)
	result.Local = findParameter(explicitOverrides(s.values, selector), steps)
	parent, hasParent := parentSelector(selector)
	if hasParent {
		inherited, err := s.values.Resolve(parent)
		if err != nil {
			return result, err
		}
		result.Inherited = findParameter(inherited, steps)
	} else {
		result.Local = result.Effective
	}
	if !result.Effective.Present {
		return result, nil
	}
	// A sequence element belongs to the scope that supplied the full sequence.
	parameter := steps
	for i, step := range steps {
		if step.Indexed {
			parameter = steps[:i]
			break
		}
	}
	if _, mapping := result.Effective.Value.(map[string]any); mapping && len(parameter) == len(steps) {
		return ParameterProvenance{}, fmt.Errorf("path %q addresses a mapping; choose a parameter", path)
	}
	for current := selector; ; {
		if _, present := propertypath.Lookup(explicitOverrides(s.values, current), parameter); present {
			result.Source = origin(current)
			break
		}
		next, ok := parentSelector(current)
		if !ok {
			result.Source = &ParameterOrigin{Scope: "default"}
			break
		}
		current = next
	}
	return result, nil
}

func findParameter(values map[string]any, steps []propertypath.Step) ParameterValue {
	value, present := propertypath.Lookup(values, steps)
	return ParameterValue{Present: present, Value: copyYAMLValue(value)}
}

func origin(selector ucs.Selector) *ParameterOrigin {
	result := &ParameterOrigin{Scope: "default", DC: selector.DC, Zone: selector.Zone, Host: selector.Host}
	switch {
	case selector.Host != "":
		result.Scope = "server"
	case selector.Zone != "":
		result.Scope = "zone"
	case selector.DC != "":
		result.Scope = "dc"
	}
	return result
}

func parentSelector(selector ucs.Selector) (ucs.Selector, bool) {
	switch {
	case selector.Host != "":
		selector.Host = ""
	case selector.Zone != "":
		selector.Zone = ""
	case selector.DC != "":
		selector.DC = ""
	default:
		return selector, false
	}
	return selector, true
}

// ReplaceLocal validates a complete YAML mapping and replaces the local overrides.
func (s *Source) ReplaceLocal(selector ucs.Selector, data []byte, allows func(string) bool) ([]byte, error) {
	values, err := DecodeDocument(data)
	if err != nil {
		return nil, err
	}
	return s.editLocal(selector, allows, func(_ map[string]field, _ map[string]any) (map[string]any, error) {
		return values, nil
	})
}

// EditParameter sets the exact local value, including null, or resets it to
// inheritance. Sequence indices are read-only because arrays replace as a unit.
func (s *Source) EditParameter(selector ucs.Selector, path string, data []byte, reset bool, allows func(string) bool) ([]byte, error) {
	steps, err := propertypath.Parse(path)
	if err != nil {
		return nil, err
	}
	return s.editLocal(selector, allows, func(fields map[string]field, local map[string]any) (map[string]any, error) {
		keys := make([]string, 0, len(steps))
		var parameter field
		for _, step := range steps {
			if step.Indexed {
				return nil, fmt.Errorf("sequence elements cannot be updated independently")
			}
			var ok bool
			parameter, ok = fields[step.Key]
			if !ok {
				return nil, fmt.Errorf("unknown parameter %q", path)
			}
			keys = append(keys, step.Key)
			fields = parameter.children
		}
		if parameter.kind == "object" {
			return nil, fmt.Errorf("path %q addresses a mapping; use local import", path)
		}
		if reset {
			unsetPath(local, keys)
			return local, nil
		}
		value, err := decodeDocument(data)
		if err != nil {
			return nil, err
		}
		if err := parameter.check(value, path); err != nil {
			return nil, err
		}
		setPath(local, keys, value)
		return local, nil
	})
}

func (s *Source) editLocal(selector ucs.Selector, allows func(string) bool, edit func(map[string]field, map[string]any) (map[string]any, error)) ([]byte, error) {
	if err := s.validateSelector(selector); err != nil {
		return nil, err
	}
	root, err := DecodeDocument(s.raw)
	if err != nil {
		return nil, err
	}
	fields, _, err := parseFields(root["schema"], "schema")
	if err != nil {
		return nil, err
	}
	path := overridePath(selector)
	local := mappingAt(root, path)
	if local == nil {
		local = make(map[string]any)
	}
	updated, err := edit(fields, local)
	if err != nil {
		return nil, err
	}
	if err := (field{kind: "object", children: fields}).check(updated, "local overrides"); err != nil {
		return nil, err
	}
	classes := changedClasses(fields, explicitOverrides(s.values, selector), updated)
	if len(classes) == 0 {
		return nil, nil
	}
	for class := range classes {
		if allows == nil || !allows(class) {
			return nil, ErrPatchDenied
		}
	}
	if len(updated) == 0 {
		unsetPath(root, path)
	} else {
		setPath(root, path, updated)
	}
	return EncodeDocument(root)
}

func overridePath(s ucs.Selector) []string {
	path := []string{"overrides"}
	if s.DC != "" {
		path = append(path, "dcs", s.DC)
	}
	switch {
	case s.Host != "":
		return append(path, "hosts", s.Zone, s.Host)
	case s.Zone != "":
		return append(path, "zones", s.Zone)
	case s.DC != "":
		return append(path, "values")
	default:
		return append(path, "global")
	}
}

func mappingAt(root map[string]any, path []string) map[string]any {
	for _, key := range path {
		root, _ = root[key].(map[string]any)
	}
	return root
}

func setPath(root map[string]any, path []string, value any) {
	for _, key := range path[:len(path)-1] {
		child, _ := root[key].(map[string]any)
		if child == nil {
			child = make(map[string]any)
			root[key] = child
		}
		root = child
	}
	root[path[len(path)-1]] = value
}

func unsetPath(root map[string]any, path []string) {
	if len(path) == 1 {
		delete(root, path[0])
		return
	}
	if child, ok := root[path[0]].(map[string]any); ok {
		unsetPath(child, path[1:])
		if len(child) == 0 {
			delete(root, path[0])
		}
	}
}
