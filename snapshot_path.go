package ucs

import (
	"gopkg.in/yaml.v3"

	"github.com/brambrist/ucs/internal/propertypath"
)

// Lookup reads a dot-separated property path from the resolved YAML. Use
// zero-based brackets for sequences, as in application.tags[0], or quoted
// keys for names containing punctuation, as in application["logging.level"].
// A present YAML null returns nil, true, nil. Missing keys return false.
func (s Snapshot) Lookup(path string) (value any, found bool, err error) {
	steps, err := propertypath.Parse(path)
	if err != nil {
		return nil, false, err
	}
	var document map[string]any
	if err := yaml.Unmarshal(s.YAML, &document); err != nil {
		return nil, false, err
	}
	value, found = propertypath.Lookup(document, steps)
	return value, found, nil
}
