package source

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// The walks over decoded values are bounded even when a caller builds the
// values itself, without a document to take a line from.
func TestWalksBoundNestingDepth(t *testing.T) {
	t.Parallel()

	deep := nested(maxDepth * 2)

	for name, walk := range map[string]func() error{
		"copyYAMLValue":     func() error { _, err := copyYAMLValue(deep, 1); return err },
		"preserveYAMLTypes": func() error { _, err := preserveYAMLTypes(deep, 1); return err },
		"EncodeDocument":    func() error { _, err := EncodeDocument(map[string]any{"a": deep}); return err },
		"check": func() error {
			items := field{kind: "array", item: "any"}
			return field{kind: "object", children: map[string]field{"a": items}}.check(map[string]any{"a": deep}, document{}.at(), 1)
		},
	} {
		if err := walk(); err == nil {
			if name == "check" {
				continue // an array of any items is not walked into
			}

			t.Errorf("%s accepted a value nested %d deep", name, maxDepth*2)
		} else if !errors.Is(err, ErrInvalidSource) || !strings.Contains(err.Error(), "nesting deeper than") {
			t.Errorf("%s: got %v, want ErrInvalidSource naming the bound", name, err)
		}
	}

	shallow := nested(10)
	if _, err := EncodeDocument(map[string]any{"a": shallow}); err != nil {
		t.Fatalf("a shallow value rejected: %v", err)
	}

	if _, err := copyYAMLValue(nil, 1); err != nil {
		t.Fatalf("nil: %v", err)
	}
}

// nested builds a sequence nested depth levels deep around a number.
func nested(depth int) []any {
	value := []any{float64(1)}
	for range depth - 1 {
		value = []any{value}
	}

	return value
}

func TestInvalidFormatsEveryCombination(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		path     string
		line     int
		cause    error
		want     string
		wantLine bool
	}{
		{"", 0, nil, "invalid source document: fault", false},
		{"", 7, nil, "invalid source document: line 7: fault", false},
		{"a.b", 0, nil, "invalid source document: a.b: fault", false},
		{"a.b[0]", 3, nil, "invalid source document: line 3: a.b[0]: fault", false},
		{"a", 2, ErrPatchDenied, "invalid source document: line 2: a: fault: override change outside granted scope", true},
	} {
		err := invalid(tc.path, tc.line, tc.cause, "%s", "fault")
		if err.Error() != tc.want || !errors.Is(err, ErrInvalidSource) || errors.Is(err, ErrPatchDenied) != tc.wantLine {
			t.Errorf("invalid(%q, %d, %v) = %q, want %q", tc.path, tc.line, tc.cause, err, tc.want)
		}
	}

	if got := join("", "a") + join("a", "b"); got != "aa.b" {
		t.Fatalf("join = %q", got)
	}

	at := location{path: "a", lines: []map[string]int{{"a.b": 1}, {"a.b": 2, "a": 3}}}
	if at.line() != 3 || at.key("b").line() != 1 || at.key("b").path != "a.b" || at.index(4).path != "a[4]" || at.keys([]string{"c", "d"}).path != "a.c.d" || at.key("zz").line() != 0 {
		t.Fatalf("location helpers: %d, %d, %q, %q, %q, %d", at.line(), at.key("b").line(), at.key("b").path, at.index(4).path, at.keys([]string{"c", "d"}).path, at.key("zz").line())
	}

	if fmt.Sprint(describe([]any{1})) != "a sequence" || shown(nil) != "null" || shown("x") != `"x"` || shown(3) != "a number" {
		t.Fatalf("describers disagree")
	}
}
