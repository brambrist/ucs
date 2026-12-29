package ucs

import (
	"errors"

	"gopkg.in/yaml.v3"

	"github.com/brambrist/ucs/internal/propertypath"
)

// Document is a resolved YAML document decoded once. Its mappings are
// map[string]any, its sequences []any and its scalars are typed by their YAML
// tag, except that a parameter of type number is always a float64, whatever
// literal the source used. Obtain it from Snapshot.Document and read many
// values from it with Lookup instead of parsing the YAML again for each.
//
// The zero value is an empty document in which nothing is found.
type Document struct {
	root map[string]any
}

// Document decodes the resolved YAML once, so that a caller who reads many
// values looks them up on the result instead of parsing the YAML again for
// each. The document is private to the call. It returns an error when the YAML
// is not valid or does not decode into a mapping.
func (s Snapshot) Document() (Document, error) {
	var root map[string]any
	if err := yaml.Unmarshal(s.YAML, &root); err != nil {
		return Document{}, err
	}

	if root == nil {
		return Document{}, errors.New("resolved YAML is not a mapping")
	}

	return Document{root: root}, nil
}

// Lookup reads a dot-separated property path from the resolved YAML. Use
// zero-based brackets for sequences, as in application.tags[0], or quoted
// keys for names containing punctuation, as in application["logging.level"].
// A present YAML null returns nil, true, nil. Missing keys return false.
//
// Lookup parses the YAML on every call; a caller that reads more than a few
// values decodes once with Document and looks up on the result.
func (s Snapshot) Lookup(path string) (value any, found bool, err error) {
	document, err := s.Document()
	if err != nil {
		return nil, false, err
	}

	return document.Lookup(path)
}

// Lookup reads a dot-separated property path from the decoded document, with
// the syntax and the results of Snapshot.Lookup: a present YAML null is nil
// and true, a missing key is false, and a path that does not parse is an error.
func (d Document) Lookup(path string) (value any, found bool, err error) {
	steps, err := propertypath.Parse(path)
	if err != nil {
		return nil, false, err
	}

	value, found = propertypath.Lookup(d.root, steps)

	return value, found, nil
}
