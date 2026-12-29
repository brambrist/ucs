package source

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// yamlFloat is a float that marshals with a decimal point or an exponent.
type yamlFloat float64

func (f yamlFloat) MarshalYAML() (any, error) {
	value := strconv.FormatFloat(float64(f), 'g', -1, 64)
	if !strings.ContainsAny(value, ".eE") {
		value += ".0"
	}

	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: value}, nil
}

// preserveYAMLTypes rewrites, in place, every whole-valued float under value
// as a yamlFloat. yaml.v3 would otherwise emit such a float as an integer and
// change the type the reader of the document sees. depth counts the levels
// above value; a value nested deeper than maxDepth fails with ErrInvalidSource.
func preserveYAMLTypes(value any, depth int) (any, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("%w: nesting deeper than %d levels", ErrInvalidSource, maxDepth)
	}

	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			next, err := preserveYAMLTypes(child, depth+1)
			if err != nil {
				return nil, err
			}

			v[key] = next
		}
	case []any:
		for i, child := range v {
			next, err := preserveYAMLTypes(child, depth+1)
			if err != nil {
				return nil, err
			}

			v[i] = next
		}
	case float64:
		if !math.IsInf(v, 0) && v == math.Trunc(v) {
			return yamlFloat(v), nil
		}
	}

	return value, nil
}

// copyYAMLValue returns a deep copy of a decoded value, so that a caller may
// rewrite it without touching the document it came from. depth counts the
// levels above value; a value nested deeper than maxDepth fails.
func copyYAMLValue(value any, depth int) (any, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("%w: nesting deeper than %d levels", ErrInvalidSource, maxDepth)
	}

	switch v := value.(type) {
	case map[string]any:
		result := make(map[string]any, len(v))
		for key, child := range v {
			copied, err := copyYAMLValue(child, depth+1)
			if err != nil {
				return nil, err
			}

			result[key] = copied
		}

		return result, nil
	case []any:
		result := make([]any, len(v))
		for i, child := range v {
			copied, err := copyYAMLValue(child, depth+1)
			if err != nil {
				return nil, err
			}

			result[i] = copied
		}

		return result, nil
	default:
		return value, nil
	}
}

// prepared copies value and marks the whole-valued floats of the copy, ready
// for yaml.Marshal or yaml.Node.Encode.
func prepared(value any) (any, error) {
	copied, err := copyYAMLValue(value, 1)
	if err != nil {
		return nil, err
	}

	return preserveYAMLTypes(copied, 1)
}
