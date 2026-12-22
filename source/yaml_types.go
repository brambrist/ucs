package source

import (
	"math"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

type yamlFloat float64

func (f yamlFloat) MarshalYAML() (any, error) {
	value := strconv.FormatFloat(float64(f), 'g', -1, 64)
	if !strings.ContainsAny(value, ".eE") {
		value += ".0"
	}
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: value}, nil
}

// yaml.v3 emits whole-valued floats as integers unless they have an explicit
// decimal point or exponent. Keep the value a float in the wire document.
func preserveYAMLTypes(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			v[key] = preserveYAMLTypes(child)
		}
	case []any:
		for i, child := range v {
			v[i] = preserveYAMLTypes(child)
		}
	case float64:
		if !math.IsInf(v, 0) && v == math.Trunc(v) {
			return yamlFloat(v)
		}
	}
	return value
}

func copyYAMLValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		result := make(map[string]any, len(v))
		for key, child := range v {
			result[key] = copyYAMLValue(child)
		}
		return result
	case []any:
		result := make([]any, len(v))
		for i, child := range v {
			result[i] = copyYAMLValue(child)
		}
		return result
	default:
		return value
	}
}
