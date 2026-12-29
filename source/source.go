// Package source validates a UCS YAML source and resolves one immutable revision.
package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/resolver"
)

// ErrInvalidSource identifies a document that is not valid UCS YAML: a source,
// an override patch, the local overrides of a scope or a parameter value.
// Every validation failure wraps it, and its message names the path of the
// offending node and the line the node starts on when the document has a node
// there.
var ErrInvalidSource = errors.New("invalid source document")

// maxDepth bounds how deeply mappings and sequences may nest in a document.
// UCS documents nest a dozen levels at most; the bound keeps every walk over
// the values, from validation to the resolver and the encoders, within a
// depth that is known, and fails a document that exceeds it with its line.
const maxDepth = 64

// Source implements ucs.Reader for a single application revision.
type Source struct {
	application string
	revision    uint64
	raw         []byte
	values      resolver.Document
}

// Application returns the application declared in the validated document.
func (s *Source) Application() string { return s.application }

// YAML returns a copy of the complete source, including defaults and descriptions.
func (s *Source) YAML() []byte { return slices.Clone(s.raw) }

// document is a decoded YAML document: its value and, for every node, the line
// the node starts on, keyed by the path of the node. Paths join mapping keys
// with dots and sequence indices with brackets, as in overrides.zones.dc1.http
// and schema.tags.items[0]; the root has the empty path.
type document struct {
	root  any
	lines map[string]int
}

// location names a node of a document for validation: its path and the lines
// of the documents its values came from, most recent first.
type location struct {
	path  string
	lines []map[string]int
}

func (d document) at() location { return location{lines: []map[string]int{d.lines}} }

func join(path, key string) string {
	if path == "" {
		return key
	}

	return path + "." + key
}

func (l location) key(name string) location {
	return location{path: join(l.path, name), lines: l.lines}
}

func (l location) keys(path []string) location {
	for _, key := range path {
		l = l.key(key)
	}

	return l
}

func (l location) index(i int) location {
	return location{path: fmt.Sprintf("%s[%d]", l.path, i), lines: l.lines}
}

// line returns the line the node at path starts on, when a document has one.
func (l location) line() int {
	for _, table := range l.lines {
		if line, ok := table[l.path]; ok {
			return line
		}
	}

	return 0
}

func (l location) fail(format string, args ...any) error {
	return invalid(l.path, l.line(), nil, format, args...)
}

func (l location) failWith(cause error, format string, args ...any) error {
	return invalid(l.path, l.line(), cause, format, args...)
}

// invalid is the error of a document that fails validation at path: it wraps
// ErrInvalidSource and, when known, the cause, the line and the path.
func invalid(path string, line int, cause error, format string, args ...any) error {
	var where string
	if line > 0 {
		where = fmt.Sprintf("line %d: ", line)
	}

	if path != "" {
		where += path + ": "
	}

	detail := fmt.Sprintf(format, args...)
	if cause != nil {
		return fmt.Errorf("%w: %s%s: %w", ErrInvalidSource, where, detail, cause)
	}

	return fmt.Errorf("%w: %s%s", ErrInvalidSource, where, detail)
}

// DecodeDocument decodes one YAML document into YAML's native Go value types:
// mappings as map[string]any with string keys, sequences as []any, scalars as
// bool, string, int, int64, uint64 or float64 according to their YAML tag, and
// null as nil. Comments, order and anchors are lost. The document must be a
// mapping; the error wraps ErrInvalidSource otherwise and for YAML that does
// not parse.
func DecodeDocument(data []byte) (map[string]any, error) {
	doc, err := decode(data)
	if err != nil {
		return nil, err
	}

	m, err := object(doc.root, doc.at())
	if err != nil {
		return nil, err
	}

	return m, nil
}

// EncodeDocument renders a native document as YAML. A whole-valued float keeps
// its type in the output: 30.0 is written as 30.0, not as 30.
func EncodeDocument(document map[string]any) ([]byte, error) {
	value, err := copyYAMLValue(document, 1)
	if err != nil {
		return nil, err
	}

	value, err = preserveYAMLTypes(value, 1)
	if err != nil {
		return nil, err
	}

	return yaml.Marshal(value)
}

// MaxSourceBytes bounds source YAML read and upload size.
const MaxSourceBytes = 16 << 20

// Parse validates the source in data and returns it as one immutable revision.
// It validates every scope, including scopes that have no active reader.
//
// The error wraps ErrInvalidSource for a document that is not valid UCS YAML,
// naming the path and line of the first fault, and ucs.ErrInvalidSelector when
// the declared application is not a valid application name.
func Parse(data []byte, revision uint64) (*Source, error) {
	if len(data) > MaxSourceBytes {
		return nil, fmt.Errorf("%w: document exceeds %d bytes", ErrInvalidSource, MaxSourceBytes)
	}

	doc, err := decode(data)
	if err != nil {
		return nil, err
	}

	at := doc.at()

	root, err := object(doc.root, at, "apiVersion", "application", "schema", "overrides")
	if err != nil {
		return nil, err
	}

	if root["apiVersion"] != "ucs/v1" {
		return nil, at.key("apiVersion").fail("expected ucs/v1, found %s", describe(root["apiVersion"]))
	}

	app, _ := root["application"].(string)
	if err := (ucs.Selector{Application: app}).Validate(); err != nil {
		return nil, at.key("application").failWith(err, "invalid application name")
	}

	fields, defaults, err := parseFields(root["schema"], at.key("schema"))
	if err != nil {
		return nil, err
	}

	d := resolver.Document{Defaults: defaults}
	if overrides, ok := root["overrides"]; ok {
		if err := parseOverrides(&d, fields, overrides, at.key("overrides")); err != nil {
			return nil, err
		}
	}

	return &Source{application: app, revision: revision, raw: slices.Clone(data), values: d}, nil
}

// Resolve returns only the effective values for the requested selector.
//
// A parameter of type number is a float64 whatever literal the document used,
// so that a caller reading the YAML always receives one Go type per parameter.
func (s *Source) Resolve(ctx context.Context, selector ucs.Selector) (ucs.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return ucs.Snapshot{}, err
	}

	if err := s.validateSelector(selector); err != nil {
		return ucs.Snapshot{}, err
	}

	v, err := s.values.Resolve(selector)
	if err != nil {
		return ucs.Snapshot{}, err
	}

	value, err := preserveYAMLTypes(v, 1)
	if err != nil {
		return ucs.Snapshot{}, err
	}

	data, err := yaml.Marshal(value)
	if err != nil {
		return ucs.Snapshot{}, err
	}

	if err := ctx.Err(); err != nil {
		return ucs.Snapshot{}, err
	}

	return ucs.Snapshot{Revision: s.revision, YAML: data}, nil
}

// decode parses data as exactly one YAML document: an empty input, a syntax
// error, a second document or nesting deeper than maxDepth fails with an error
// that wraps ErrInvalidSource.
func decode(data []byte) (document, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))

	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return document{}, fmt.Errorf("%w: empty document", ErrInvalidSource)
		}

		return document{}, fmt.Errorf("%w: %w", ErrInvalidSource, err)
	}

	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return document{}, fmt.Errorf("%w: expected exactly one YAML document", ErrInvalidSource)
	}

	d := document{lines: make(map[string]int)}

	var err error

	d.root, err = d.node(doc.Content[0], "", 1)

	return d, err
}

// node converts one YAML node and, below it, the whole subtree, recording the
// line of every node under its path. depth counts the nodes from the root.
func (d document) node(n *yaml.Node, path string, depth int) (any, error) {
	d.lines[path] = n.Line
	if depth > maxDepth {
		return nil, invalid(path, n.Line, nil, "nesting deeper than %d levels", maxDepth)
	}

	switch n.ShortTag() {
	case "!!map":
		if n.Kind != yaml.MappingNode {
			break
		}

		m := make(map[string]any, len(n.Content)/2)
		for i := 0; i < len(n.Content); i += 2 {
			key := n.Content[i]
			if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" {
				return nil, invalid(path, key.Line, nil, "expected string keys, found %s", describeTag(key.ShortTag()))
			}

			if _, duplicate := m[key.Value]; duplicate {
				return nil, invalid(join(path, key.Value), key.Line, nil, "duplicate key")
			}

			value, err := d.node(n.Content[i+1], join(path, key.Value), depth+1)
			if err != nil {
				return nil, err
			}

			m[key.Value] = value
		}

		return m, nil
	case "!!seq":
		if n.Kind != yaml.SequenceNode {
			break
		}

		a := make([]any, 0, len(n.Content))
		for i, child := range n.Content {
			value, err := d.node(child, fmt.Sprintf("%s[%d]", path, i), depth+1)
			if err != nil {
				return nil, err
			}

			a = append(a, value)
		}

		return a, nil
	case "!!null":
		if n.Kind == yaml.ScalarNode {
			return nil, nil
		}
	case "!!str", "!!int", "!!float", "!!bool":
		if n.Kind != yaml.ScalarNode {
			break
		}

		var v any
		if err := n.Decode(&v); err != nil {
			return nil, invalid(path, n.Line, err, "cannot decode scalar")
		}

		return v, nil
	}

	return nil, invalid(path, n.Line, nil, "unsupported YAML value %s", describeTag(n.ShortTag()))
}

// describe names the kind of a decoded value for error messages.
func describe(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case map[string]any:
		return "a mapping"
	case []any:
		return "a sequence"
	case string:
		return "a string"
	case bool:
		return "a boolean"
	case int, int64, uint64, float64:
		return "a number"
	default:
		return fmt.Sprintf("%T", v)
	}
}

func describeTag(tag string) string {
	if name, ok := strings.CutPrefix(tag, "!!"); ok {
		return name
	}

	return tag
}

// Selectors enumerates the explicit views needed by server warmup, in a
// stable order: the application, then every DC with its zones and hosts, then
// the application-level zones and hosts.
func (s *Source) Selectors() []ucs.Selector {
	keys := []ucs.Selector{{Application: s.application}}
	for _, dc := range slices.Sorted(maps.Keys(s.values.DCs)) {
		keys = append(keys, ucs.Selector{Application: s.application, DC: dc})
		keys = s.appendLocalSelectors(keys, dc)
	}

	return s.appendLocalSelectors(keys, "")
}

func (s *Source) appendLocalSelectors(keys []ucs.Selector, dc string) []ucs.Selector {
	local := s.values.Locality(dc)
	for _, zone := range slices.Sorted(maps.Keys(local.Zones)) {
		keys = append(keys, ucs.Selector{Application: s.application, DC: dc, Zone: zone})
	}

	for _, zone := range slices.Sorted(maps.Keys(local.Hosts)) {
		for _, host := range slices.Sorted(maps.Keys(local.Hosts[zone])) {
			keys = append(keys, ucs.Selector{Application: s.application, DC: dc, Zone: zone, Host: host})
		}
	}

	return keys
}
