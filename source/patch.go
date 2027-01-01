package source

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"

	"gopkg.in/yaml.v3"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/resolver"
)

// ErrPatchDenied indicates a change to an override outside the caller's grants.
var ErrPatchDenied = errors.New("override change outside granted scope")

// section pairs a section of an override patch with the number of scope names
// that precede the parameters inside it: none for global and for a DC's
// values, one for zones and two for hosts.
type section struct {
	name  string
	depth int
}

var (
	applicationSections = []section{{"global", 0}, {"zones", 1}, {"hosts", 2}}
	dataCenterSections  = []section{{"values", 0}, {"zones", 1}, {"hosts", 2}}
)

// PatchOverrides merges a YAML mapping into overrides, authorizing every changed
// explicit leaf, including those removed by deleting an ancestor. A nil result
// indicates that no explicit override changed.
//
// The patch names scopes the way the source does, with global, zones, hosts
// and dcs, and a null deletes the node it is attached to. The error wraps
// ErrInvalidSource for a patch that is not valid UCS YAML, naming its line,
// and it is ErrPatchDenied when the change falls outside the grants that
// allows describes.
func PatchOverrides(current, patch []byte, allows func(ucs.Selector, string) bool) ([]byte, error) {
	if len(patch) > MaxSourceBytes {
		return nil, fmt.Errorf("%w: patch exceeds %d bytes", ErrInvalidSource, MaxSourceBytes)
	}

	before, err := Parse(current, 0)
	if err != nil {
		return nil, err
	}

	root, fields, doc, err := decodeSource(current)
	if err != nil {
		return nil, err
	}

	changes, patchLines, err := decodePatch(patch, fields)
	if err != nil {
		return nil, err
	}

	overrides, _ := root["overrides"].(map[string]any)
	root["overrides"] = mergePatch(overrides, changes)
	at := location{path: "overrides", lines: []map[string]int{patchLines, doc.lines}}

	changed, err := authorized(before, root["overrides"], at, fields, allows)
	if err != nil {
		return nil, err
	}

	if !changed {
		return nil, nil
	}

	return replaceOverrides(current, root["overrides"])
}

func decodeSource(data []byte) (map[string]any, map[string]field, document, error) {
	doc, err := decode(data)
	if err != nil {
		return nil, nil, doc, err
	}

	root, err := object(doc.root, doc.at())
	if err != nil {
		return nil, nil, doc, err
	}

	fields, _, err := parseFields(root["schema"], doc.at().key("schema"))

	return root, fields, doc, err
}

// decodePatch decodes an override patch and validates it against the
// parameters. It returns the patch with its lines placed under the overrides
// node it patches.
func decodePatch(patch []byte, fields map[string]field) (map[string]any, map[string]int, error) {
	change, err := decode(patch)
	if err != nil {
		return nil, nil, fmt.Errorf("override patch: %w", err)
	}

	changes, err := object(change.root, change.at(), "global", "zones", "hosts", "dcs")
	if err != nil {
		return nil, nil, fmt.Errorf("override patch: %w", err)
	}

	for _, s := range applicationSections {
		if err := validateOverridePatch(changes[s.name], s.depth, fields, change.at().key(s.name)); err != nil {
			return nil, nil, fmt.Errorf("override patch: %w", err)
		}
	}

	if raw, ok := changes["dcs"]; ok && raw != nil {
		if err := validateDataCenterPatch(raw, fields, change.at().key("dcs")); err != nil {
			return nil, nil, fmt.Errorf("override patch: %w", err)
		}
	}

	return changes, rebase(change.lines, "overrides"), nil
}

// authorized validates the merged overrides and reports whether every change
// they make to an explicit override is within the grants.
func authorized(before *Source, merged any, at location, fields map[string]field, allows func(ucs.Selector, string) bool) (bool, error) {
	// Validate a copy: the copy takes the number values coerced to floats,
	// so the document that is written keeps the literals its authors used.
	// A fault is located in the patch before the current document.
	copied, err := copyYAMLValue(merged, 1)
	if err != nil {
		return false, err
	}

	var after resolver.Document
	if err := parseOverrides(&after, fields, copied, at); err != nil {
		return false, fmt.Errorf("override patch: %w", err)
	}

	var selectors []ucs.Selector
	for _, state := range []*Source{before, {application: before.application, values: after}} {
		selectors = append(selectors, state.Selectors()...)
	}

	slices.SortFunc(selectors, compareSelectors)

	changed := false

	for _, selector := range slices.CompactFunc(selectors, func(a, b ucs.Selector) bool { return a == b }) {
		old, next := explicitOverrides(before.values, selector), explicitOverrides(after, selector)
		if reflect.DeepEqual(old, next) {
			continue
		}

		for _, class := range slices.Sorted(maps.Keys(changedClasses(fields, old, next))) {
			if allows == nil || !allows(selector, class) {
				return false, ErrPatchDenied
			}

			changed = true
		}
	}

	return changed, nil
}

// replaceOverrides writes overrides into the document in current in place of
// its overrides node, so that the schema keeps its order, formatting and
// comments as far as the YAML encoder supports them.
func replaceOverrides(current []byte, overrides any) ([]byte, error) {
	var document yaml.Node
	if err := yaml.NewDecoder(bytes.NewReader(current)).Decode(&document); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidSource, err)
	}

	value, err := prepared(overrides)
	if err != nil {
		return nil, err
	}

	var replacement yaml.Node
	if err := replacement.Encode(value); err != nil {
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

func validateDataCenterPatch(v any, fields map[string]field, at location) error {
	dcs, err := object(v, at)
	if err != nil {
		return err
	}

	for _, dc := range slices.Sorted(maps.Keys(dcs)) {
		if dcs[dc] == nil {
			continue
		}

		dcAt := at.key(dc)

		scope, err := object(dcs[dc], dcAt, "values", "zones", "hosts")
		if err != nil {
			return err
		}

		for _, s := range dataCenterSections {
			if err := validateOverridePatch(scope[s.name], s.depth, fields, dcAt.key(s.name)); err != nil {
				return err
			}
		}
	}

	return nil
}

// validateOverridePatch checks one section of a patch against the parameters;
// scopeDepth scope names narrow the scope before the parameters begin.
func validateOverridePatch(value any, scopeDepth int, fields map[string]field, at location) error {
	if value == nil {
		return nil
	}

	mapping, err := object(value, at)
	if err != nil {
		return err
	}

	for _, key := range slices.Sorted(maps.Keys(mapping)) {
		child, childAt := mapping[key], at.key(key)
		if scopeDepth > 0 {
			if err := validateOverridePatch(child, scopeDepth-1, fields, childAt); err != nil {
				return err
			}

			continue
		}

		option, ok := fields[key]
		if !ok {
			return childAt.fail("unknown property")
		}

		if child == nil {
			continue
		}

		if option.kind == "object" {
			if err := validateOverridePatch(child, 0, option.children, childAt); err != nil {
				return err
			}
		} else if err := option.check(child, childAt, 1); err != nil {
			return err
		}
	}

	return nil
}

func compareSelectors(a, b ucs.Selector) int {
	return cmp.Or(
		cmp.Compare(a.Application, b.Application),
		cmp.Compare(a.DC, b.DC),
		cmp.Compare(a.Zone, b.Zone),
		cmp.Compare(a.Host, b.Host),
	)
}

// rebase returns the lines of a document keyed as if the document sat under
// prefix: the line of its root belongs to prefix itself.
func rebase(lines map[string]int, prefix string) map[string]int {
	result := make(map[string]int, len(lines))
	for path, line := range lines {
		if path == "" {
			result[prefix] = line
			continue
		}

		result[prefix+"."+path] = line
	}

	return result
}

// mergePatch merges patch into target: a null deletes the key, a mapping
// merges recursively, and any other value replaces what the key held.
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

// explicitOverrides returns the overrides declared at exactly the scope of
// selector, without what it inherits.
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

// changedClasses returns the access class of every leaf whose explicit
// override differs between old and next, descending into objects.
func changedClasses(fields map[string]field, old, next map[string]any) map[string]struct{} {
	classes := make(map[string]struct{})

	for _, key := range slices.Sorted(maps.Keys(fields)) {
		f := fields[key]
		previousValue, hadPrevious := old[key]

		currentValue, hasCurrent := next[key]
		if hadPrevious == hasCurrent && reflect.DeepEqual(previousValue, currentValue) {
			continue
		}

		if f.kind == "object" {
			previous, _ := old[key].(map[string]any)
			current, _ := next[key].(map[string]any)
			maps.Copy(classes, changedClasses(f.children, previous, current))
		} else if hadPrevious != hasCurrent || !equalOverride(previousValue, currentValue) {
			classes[f.class] = struct{}{}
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
