package source

import (
	"context"
	"fmt"
	"maps"
	"slices"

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
// "server" for a host, "zone" for a zone, "dc" for a data center, "global" for
// the application-wide overrides and "default" when no override supplies the
// parameter and the schema default does. DC, Zone and Host name the scope
// inside the application and are empty where they do not apply.
type ParameterOrigin struct {
	Scope string `yaml:"scope"`
	DC    string `yaml:"dc,omitempty"`
	Zone  string `yaml:"zone,omitempty"`
	Host  string `yaml:"host,omitempty"`
}

// ParameterProvenance reports where a parameter takes its value from, for one
// selector. Effective is the value the selector resolves to and Local the
// value overridden at the selector's own scope, which the application-wide
// overrides are for an application-wide selector. Inherited is the value at
// the scope directly above it; an application-wide selector has none, so
// there Inherited is absent. Source is the nearest scope, counted from the
// selector upward, that overrides the parameter, and the schema default when
// none does. An element of a sequence belongs to the scope that supplied the
// whole sequence.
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
// that does not parse, and an error that wraps ErrInvalidSource when the path
// addresses a mapping instead of a parameter.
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

	if result.Effective, err = findParameter(effective, steps); err != nil {
		return result, err
	}

	if result.Local, err = findParameter(explicitOverrides(s.values, selector), steps); err != nil {
		return result, err
	}

	chain := append([]ucs.Selector{selector}, selector.Parents()...)
	if len(chain) > 1 {
		inherited, err := s.values.Resolve(chain[1])
		if err != nil {
			return result, err
		}

		if result.Inherited, err = findParameter(inherited, steps); err != nil {
			return result, err
		}
	}

	if !result.Effective.Present {
		return result, nil
	}

	if err := s.locate(&result, chain, steps, path); err != nil {
		return ParameterProvenance{}, err
	}

	return result, nil
}

// locate fills the Source of a present parameter with the nearest scope in
// chain, the selector first and its parents after it, whose explicit
// overrides hold it, or with the schema default when none does.
func (s *Source) locate(result *ParameterProvenance, chain []ucs.Selector, steps []propertypath.Step, path string) error {
	// A sequence element belongs to the scope that supplied the full sequence.
	parameter := steps
	for i, step := range steps {
		if step.Indexed {
			parameter = steps[:i]
			break
		}
	}

	if _, mapping := result.Effective.Value.(map[string]any); mapping && len(parameter) == len(steps) {
		return fmt.Errorf("%w: %s: addresses a mapping; choose a parameter", ErrInvalidSource, path)
	}

	for _, current := range chain {
		if _, present := propertypath.Lookup(explicitOverrides(s.values, current), parameter); present {
			result.Source = origin(current)
			return nil
		}
	}

	result.Source = &ParameterOrigin{Scope: "default"}

	return nil
}

func findParameter(values map[string]any, steps []propertypath.Step) (ParameterValue, error) {
	value, present := propertypath.Lookup(values, steps)

	copied, err := copyYAMLValue(value, 1)
	if err != nil {
		return ParameterValue{}, err
	}

	return ParameterValue{Present: present, Value: copied}, nil
}

func origin(selector ucs.Selector) *ParameterOrigin {
	result := &ParameterOrigin{Scope: "global", DC: selector.DC, Zone: selector.Zone, Host: selector.Host}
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

// edit replaces the local overrides of a scope: with the fields of the
// schema, the current overrides and their location in the document, it returns
// the replacement with the location its values come from.
type edit func(fields map[string]field, local map[string]any, at location) (updated map[string]any, from location, err error)

// ReplaceLocal validates a complete YAML mapping and replaces the local overrides.
func (s *Source) ReplaceLocal(selector ucs.Selector, data []byte, allows func(string) bool) ([]byte, error) {
	input, err := decode(data)
	if err != nil {
		return nil, err
	}

	values, err := object(input.root, input.at())
	if err != nil {
		return nil, err
	}

	return s.editLocal(selector, allows, func(_ map[string]field, _ map[string]any, at location) (map[string]any, location, error) {
		return values, location{path: at.path, lines: []map[string]int{rebase(input.lines, at.path)}}, nil
	})
}

// EditParameter sets the exact local value, including null, or resets it to
// inheritance. Sequence indices are read-only because arrays replace as a unit.
//
// The error wraps ErrInvalidSource for a value that does not fit the parameter
// and for a path that names no parameter, addresses a sequence element or
// addresses a mapping, and ErrPatchDenied when the change falls outside the
// grants that allows describes.
func (s *Source) EditParameter(selector ucs.Selector, path string, data []byte, reset bool, allows func(string) bool) ([]byte, error) {
	steps, err := propertypath.Parse(path)
	if err != nil {
		return nil, err
	}

	return s.editLocal(selector, allows, func(fields map[string]field, local map[string]any, at location) (map[string]any, location, error) {
		parameter, keys, err := parameterAt(fields, steps, path)
		if err != nil {
			return nil, at, err
		}

		if reset {
			unsetPath(local, keys)
			return local, at, nil
		}

		input, err := decode(data)
		if err != nil {
			return nil, at, err
		}

		valueAt := location{path: path, lines: []map[string]int{rebase(input.lines, path)}}
		if err := parameter.check(input.root, valueAt, 1); err != nil {
			return nil, at, err
		}

		setPath(local, keys, input.root)
		// The value's nodes sit at the parameter's path in the document.
		from := location{path: at.path, lines: []map[string]int{rebase(input.lines, at.keys(keys).path), at.lines[0]}}

		return local, from, nil
	})
}

// parameterAt follows path through the schema and returns the parameter it
// names with the keys that lead to it. Only whole parameters are editable:
// neither a sequence element nor a mapping.
func parameterAt(fields map[string]field, steps []propertypath.Step, path string) (field, []string, error) {
	keys := make([]string, 0, len(steps))

	var parameter field

	for _, step := range steps {
		if step.Indexed {
			return field{}, nil, invalid(path, 0, nil, "sequence elements cannot be updated independently")
		}

		var ok bool

		parameter, ok = fields[step.Key]
		if !ok {
			return field{}, nil, invalid(path, 0, nil, "unknown parameter")
		}

		keys = append(keys, step.Key)
		fields = parameter.children
	}

	if parameter.kind == "object" {
		return field{}, nil, invalid(path, 0, nil, "addresses a mapping; use local import")
	}

	return parameter, keys, nil
}

func (s *Source) editLocal(selector ucs.Selector, allows func(string) bool, apply edit) ([]byte, error) {
	if err := s.validateSelector(selector); err != nil {
		return nil, err
	}

	doc, err := decode(s.raw)
	if err != nil {
		return nil, err
	}

	root, err := object(doc.root, doc.at())
	if err != nil {
		return nil, err
	}

	fields, _, err := parseFields(root["schema"], doc.at().key("schema"))
	if err != nil {
		return nil, err
	}

	path := overridePath(selector)
	at := doc.at().keys(path)

	local := mappingAt(root, path)
	if local == nil {
		local = make(map[string]any)
	}

	updated, from, err := apply(fields, local, at)
	if err != nil {
		return nil, err
	}

	if err := (field{kind: "object", children: fields}).check(updated, from, 1); err != nil {
		return nil, err
	}

	classes := changedClasses(fields, explicitOverrides(s.values, selector), updated)
	if len(classes) == 0 {
		return nil, nil
	}

	for _, class := range slices.Sorted(maps.Keys(classes)) {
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
