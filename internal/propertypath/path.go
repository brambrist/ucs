package propertypath

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type Step struct {
	Key     string
	Index   int
	Indexed bool
}

// Parse accepts dotted keys, bracketed sequence indices, and JSON-quoted keys.
func Parse(path string) ([]Step, error) {
	original := path
	invalid := func() ([]Step, error) { return nil, fmt.Errorf("invalid property path %q", original) }
	if path == "" {
		return invalid()
	}
	var steps []Step
	for {
		if path[0] != '[' {
			end := strings.IndexAny(path, ".[]")
			if end < 0 {
				end = len(path)
			}
			if end == 0 {
				return invalid()
			}
			steps = append(steps, Step{Key: path[:end]})
			path = path[end:]
		}
		for strings.HasPrefix(path, "[") {
			path = path[1:]
			if strings.HasPrefix(path, "\"") {
				var key string
				decoder := json.NewDecoder(strings.NewReader(path))
				if err := decoder.Decode(&key); err != nil {
					return invalid()
				}
				end := decoder.InputOffset()
				if int64(len(path)) <= end || path[end] != ']' {
					return invalid()
				}
				steps = append(steps, Step{Key: key})
				path = path[end+1:]
				continue
			}
			index, remainder, closed := strings.Cut(path, "]")
			n, err := strconv.ParseUint(index, 10, strconv.IntSize-1)
			if !closed || err != nil || len(steps) == 0 {
				return invalid()
			}
			steps = append(steps, Step{Index: int(n), Indexed: true})
			path = remainder
		}
		if path == "" {
			return steps, nil
		}
		if path[0] != '.' || len(path) < 2 || path[1] == '[' {
			return invalid()
		}
		path = path[1:]
	}
}

func Lookup(value any, steps []Step) (any, bool) {
	for _, step := range steps {
		if step.Indexed {
			items, ok := value.([]any)
			if !ok || step.Index >= len(items) {
				return nil, false
			}
			value = items[step.Index]
			continue
		}
		mapping, ok := value.(map[string]any)
		if !ok {
			return nil, false
		}
		value, ok = mapping[step.Key]
		if !ok {
			return nil, false
		}
	}
	return value, true
}
