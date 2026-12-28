// Package source validates a UCS YAML source and resolves one immutable revision.
package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"gopkg.in/yaml.v3"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/resolver"
)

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
func (s *Source) YAML() []byte { return bytes.Clone(s.raw) }

// DecodeDocument decodes a source document into YAML's native Go value types.
func DecodeDocument(data []byte) (map[string]any, error) {
	value, err := decodeDocument(data)
	if err != nil {
		return nil, err
	}
	return object(value, "source")
}

// EncodeDocument renders a native source document as YAML.
func EncodeDocument(document map[string]any) ([]byte, error) {
	return yaml.Marshal(preserveYAMLTypes(copyYAMLValue(document)))
}

// MaxSourceBytes bounds source YAML read and upload size.
const MaxSourceBytes = 16 << 20

// Parse validates all scopes, including scopes that have no active reader.
func Parse(data []byte, revision uint64) (*Source, error) {
	if len(data) > MaxSourceBytes {
		return nil, fmt.Errorf("source exceeds 16 MiB")
	}
	value, err := decodeDocument(data)
	if err != nil {
		return nil, err
	}
	root, err := object(value, "source", "apiVersion", "application", "schema", "overrides")
	if err != nil {
		return nil, err
	}
	if root["apiVersion"] != "ucs/v1" {
		return nil, fmt.Errorf("expected apiVersion ucs/v1")
	}
	app, _ := root["application"].(string)
	if app == "" {
		return nil, fmt.Errorf("application must be a nonempty string")
	}
	fields, defaults, err := parseFields(root["schema"], "schema")
	if err != nil {
		return nil, err
	}
	d := resolver.Document{Defaults: defaults}
	if overrides, ok := root["overrides"]; ok {
		if err := parseOverrides(&d, fields, overrides); err != nil {
			return nil, err
		}
	}
	return &Source{application: app, revision: revision, raw: bytes.Clone(data), values: d}, nil
}

// Resolve returns only the effective values for the requested selector.
func (s *Source) Resolve(ctx context.Context, selector ucs.Selector) (ucs.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return ucs.Snapshot{}, err
	}
	if err := selector.Validate(); err != nil {
		return ucs.Snapshot{}, err
	}
	if selector.Application != s.application {
		return ucs.Snapshot{}, fmt.Errorf("application %q is absent from this source", selector.Application)
	}
	v, err := s.values.Resolve(selector)
	if err != nil {
		return ucs.Snapshot{}, err
	}
	data, err := yaml.Marshal(preserveYAMLTypes(v))
	if err != nil {
		return ucs.Snapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return ucs.Snapshot{}, err
	}
	return ucs.Snapshot{Revision: s.revision, YAML: data}, nil
}

func decodeDocument(data []byte) (any, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil {
		return nil, err
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("expected exactly one YAML document")
	}
	return decode(doc.Content[0])
}

func decode(n *yaml.Node) (any, error) {
	switch n.ShortTag() {
	case "!!map":
		if n.Kind != yaml.MappingNode {
			break
		}
		m := make(map[string]any, len(n.Content)/2)
		for i := 0; i < len(n.Content); i += 2 {
			key := n.Content[i]
			if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" {
				return nil, fmt.Errorf("line %d: expected string key", key.Line)
			}
			if _, ok := m[key.Value]; ok {
				return nil, fmt.Errorf("line %d: duplicate key %q", key.Line, key.Value)
			}
			v, err := decode(n.Content[i+1])
			if err != nil {
				return nil, err
			}
			m[key.Value] = v
		}
		return m, nil
	case "!!seq":
		if n.Kind != yaml.SequenceNode {
			break
		}
		a := make([]any, 0, len(n.Content))
		for _, c := range n.Content {
			v, err := decode(c)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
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
		err := n.Decode(&v)
		return v, err
	}
	return nil, fmt.Errorf("line %d: unsupported YAML value", n.Line)
}

// Selectors enumerates the explicit views needed by server warmup.
func (s *Source) Selectors() []ucs.Selector {
	keys := []ucs.Selector{{Application: s.application}}
	for dc := range s.values.DCs {
		keys = append(keys, ucs.Selector{Application: s.application, DC: dc})
		keys = s.appendLocalSelectors(keys, dc)
	}
	return s.appendLocalSelectors(keys, "")
}

func (s *Source) appendLocalSelectors(keys []ucs.Selector, dc string) []ucs.Selector {
	local := s.values.Locality(dc)
	for zone := range local.Zones {
		keys = append(keys, ucs.Selector{Application: s.application, DC: dc, Zone: zone})
	}
	for zone, hosts := range local.Hosts {
		for host := range hosts {
			keys = append(keys, ucs.Selector{Application: s.application, DC: dc, Zone: zone, Host: host})
		}
	}
	return keys
}
