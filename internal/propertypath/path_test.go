package propertypath

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func keys(names ...string) []Step {
	var result []Step
	for _, name := range names {
		result = append(result, Step{Key: name})
	}

	return result
}

func indexed(name string, index int) []Step {
	return append(keys(name), Step{Indexed: true, Index: index})
}

func TestParse(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		path  string
		want  []Step
		valid bool
	}{
		{path: "a", want: keys("a"), valid: true},
		{path: "a.b.c", want: keys("a", "b", "c"), valid: true},
		{path: "application.tags[0]", want: append(keys("application", "tags"), Step{Indexed: true}), valid: true},
		{path: "a[10]", want: indexed("a", 10), valid: true},
		{path: "a[0][1].b[2]", want: append(append(append(keys("a"), Step{Indexed: true}), Step{Indexed: true, Index: 1}), keys("b")[0], Step{Indexed: true, Index: 2}), valid: true},
		{path: `a["b.c"]`, want: keys("a", "b.c"), valid: true},
		{path: `a["b"][0]`, want: append(keys("a", "b"), Step{Indexed: true}), valid: true},
		{path: `["a.b"]`, want: keys("a.b"), valid: true},
		{path: `["a"]["b"].c`, want: keys("a", "b", "c"), valid: true},
		{path: `a["b with spaces"]`, want: keys("a", "b with spaces"), valid: true},
		{path: `a["ключ"]`, want: keys("a", "ключ"), valid: true},
		{path: `a["\u00e9"]`, want: keys("a", "é"), valid: true},
		{path: `a[""]`, want: keys("a", ""), valid: true},
		{path: "a b", want: keys("a b"), valid: true},
		{path: `a."b"`, want: keys("a", `"b"`), valid: true}, // quotes belong to a key unless bracketed
		{path: "a:b", want: keys("a:b"), valid: true},
		{path: "1.2", want: keys("1", "2"), valid: true},
		// Indices count from zero, follow a step and are closed.
		{path: ""},
		{path: "[0]"},
		{path: "a[-1]"},
		{path: "a[+1]"},
		{path: "a[ 0]"},
		{path: "a[0 ]"},
		{path: "a[x]"},
		{path: "a[1.0]"},
		{path: "a[99999999999999999999]"},
		{path: "a[0"},
		{path: "a[0]]"},
		{path: "a[]"},
		{path: "a[0]b"},
		{path: "a[0][0"},
		// Keys follow a dot, and only a dot.
		{path: ".a"},
		{path: "a."},
		{path: "a..b"},
		{path: "a.[0]"},
		{path: "a[b]"},
		// Quoted keys are JSON strings, closed by a bracket.
		{path: `a['b']`},
		{path: `a["b]`},
		{path: `a["b"x]`},
		{path: `a["\q"]`},
		{path: `a["b"`},
		{path: `a["b"0]`},
	} {
		got, err := Parse(tc.path)
		if !tc.valid {
			if err == nil || err.Error() != fmt.Sprintf("invalid property path %q", tc.path) {
				t.Errorf("Parse(%q) = %v, %v; want the invalid-path error naming the path", tc.path, got, err)
			}

			continue
		}

		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Parse(%q) = %v, %v; want %v", tc.path, got, err, tc.want)
		}

		if _, err := Parse(tc.path); err != nil {
			t.Errorf("Parse(%q) is not stable: %v", tc.path, err)
		}
	}

	if long, err := Parse(strings.Repeat("a.", 1000) + "a"); err != nil || len(long) != 1001 {
		t.Errorf("a long path: %v steps, %v", len(long), err)
	}
}

func mustParse(t *testing.T, path string) []Step {
	t.Helper()

	parsed, err := Parse(path)
	if err != nil {
		t.Fatal(err)
	}

	return parsed
}

func document() map[string]any {
	return map[string]any{
		"a": map[string]any{
			"b": map[string]any{
				"tags": []any{"x", nil, map[string]any{"deep": true}, []any{"nested"}},
				"a.b":  1,
				"":     2,
			},
			"n": nil,
		},
		"num":  3,
		"list": []any{1, 2},
		"self": []any{[]any{[]any{"deep"}}},
	}
}

func TestLookup(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		path  string
		want  any
		found bool
	}{
		{"a", document()["a"], true},
		{"a.b.tags[0]", "x", true},
		{"a.b.tags[1]", nil, true}, // present null
		{"a.b.tags[2].deep", true, true},
		{"a.b.tags[3][0]", "nested", true},
		{"a.b.tags[4]", nil, false},
		{`a.b["a.b"]`, 1, true},
		{"a.b.a.b", nil, false},
		{`a.b[""]`, 2, true},
		{"a.n", nil, true},
		{"a.b.n", nil, false}, // missing is false, unlike present null
		{"a.x", nil, false},
		{"missing", nil, false},
		{"num.x", nil, false}, // a scalar keyed
		{"num[0]", nil, false},
		{"list[1]", 2, true},
		{"list[2]", nil, false},
		{"list.x", nil, false}, // a sequence keyed
		{"a.b.tags.x", nil, false},
		{"self[0][0][0]", "deep", true},
		{"self[0][0][0][0]", nil, false}, // a string indexed
		{"a.n.x", nil, false},            // null descended into
	} {
		got, found := Lookup(document(), mustParse(t, tc.path))
		if found != tc.found || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Lookup(%q) = %#v, %v; want %#v, %v", tc.path, got, found, tc.want, tc.found)
		}
	}
	// Values outside the YAML types are not descended into.
	for _, value := range []any{nil, "s", 3, 3.0, true, []string{"x"}, map[string]string{"k": "v"}, []map[string]any{{"k": 1}}} {
		if got, found := Lookup(value, keys("k")); found || got != nil {
			t.Errorf("Lookup(%#v, k) = %#v, %v; want not found", value, got, found)
		}
	}

	if got, found := Lookup([]any{1}, []Step{{Indexed: true}}); !found || got != 1 {
		t.Errorf("an index as the only step: %#v, %v", got, found)
	}

	if got, found := Lookup(map[string]any{}, nil); !found || got == nil {
		t.Errorf("no steps return the value itself: %#v, %v", got, found)
	}
}

// Steps built outside Parse are honored within the bounds of the value: a
// negative or oversized index is not found rather than a panic.
func TestLookupGuardsHandBuiltSteps(t *testing.T) {
	t.Parallel()

	value := map[string]any{"list": []any{"a", "b"}}
	for _, index := range []int{-1, -1 << 30, 2, 1 << 40, int(^uint(0) >> 1)} {
		got, found := Lookup(value, []Step{{Key: "list"}, {Indexed: true, Index: index}})
		if found || got != nil {
			t.Errorf("index %d: %#v, %v; want not found", index, got, found)
		}
	}

	for _, index := range []int{0, 1} {
		if got, found := Lookup(value, []Step{{Key: "list"}, {Indexed: true, Index: index, Key: "ignored"}}); !found || got != []string{"a", "b"}[index] {
			t.Errorf("index %d: %#v, %v", index, got, found)
		}
	}
}

// A parsed path addresses exactly the node it names in a document built from
// its steps, whatever the path.
func FuzzLookup(f *testing.F) {
	for _, seed := range []string{"a", "a.b", "a[0]", `a["b.c"]`, "[0]", "a[-1]", "a..b", "", `a["`, "a[99999999999999999999]", "\xff", "a[0][1][2].x"} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, path string) {
		parsed, err := Parse(path)
		if err != nil {
			if !strings.HasPrefix(err.Error(), "invalid property path ") || !utf8.ValidString(err.Error()) {
				t.Fatalf("Parse(%q) = %v, want an error naming the path", path, err)
			}

			return
		}

		if len(parsed) == 0 || parsed[0].Indexed || len(parsed) > len(path) {
			t.Fatalf("Parse(%q) = %v: a path must start with a key and use at least one character per step", path, parsed)
		}

		for _, step := range parsed {
			if step.Indexed && step.Index < 0 {
				t.Fatalf("Parse(%q) produced a negative index %d", path, step.Index)
			}
		}

		if _, found := Lookup(document(), parsed); found && slices.ContainsFunc(parsed, func(step Step) bool { return step.Indexed && step.Index > 8 }) {
			t.Fatalf("Lookup(%q) found a value past the end of a short sequence", path)
		}

		if len(path) > 64 || slices.ContainsFunc(parsed, func(step Step) bool { return step.Indexed && step.Index > 64 }) {
			return // the document below is built to fit the path; skip the huge ones
		}

		const sentinel = "leaf"

		var value any = sentinel

		for i := len(parsed) - 1; i >= 0; i-- {
			step := parsed[i]
			if step.Indexed {
				items := make([]any, step.Index+1)
				items[step.Index] = value
				value = items

				continue
			}

			value = map[string]any{step.Key: value}
		}

		got, found := Lookup(value, parsed)
		if !found || got != sentinel {
			t.Fatalf("Lookup(%q) in the document built from its steps = %#v, %v", path, got, found)
		}
		// The same steps find nothing once the leaf is removed.
		if got, found := Lookup(value, append(parsed, Step{Key: "absent"})); found || got != nil {
			t.Fatalf("a step past the leaf found %#v, %v", got, found)
		}
	})
}

// Parse never panics, names the path it rejects, and yields steps that start
// with a key, use a character each at least, and index nothing negatively.
func FuzzParse(f *testing.F) {
	for _, seed := range []string{"a", "a.b", "a[0]", `a["b.c"]`, "[0]", "a[-1]", "a..b", "", `a["`, "a[99999999999999999999]", "\xff", "a[0][1][2].x", `["\ud800"]`, "a\u2028b"} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, path string) {
		parsed, err := Parse(path)
		if err != nil {
			if !strings.HasPrefix(err.Error(), "invalid property path ") || !utf8.ValidString(err.Error()) {
				t.Fatalf("Parse(%q) = %v, want an error naming the path", path, err)
			}

			if _, err2 := Parse(path); err2 == nil || err2.Error() != err.Error() {
				t.Fatalf("Parse(%q) is not stable: %v then %v", path, err, err2)
			}

			return
		}

		if len(parsed) == 0 || parsed[0].Indexed || len(parsed) > len(path) {
			t.Fatalf("Parse(%q) = %v", path, parsed)
		}

		for _, step := range parsed {
			if step.Indexed && (step.Index < 0 || step.Key != "") {
				t.Fatalf("Parse(%q): malformed step %+v", path, step)
			}
		}
	})
}

func BenchmarkLookup(b *testing.B) {
	parsed, err := Parse("a.b.tags[2].deep")
	if err != nil {
		b.Fatal(err)
	}

	document := document()

	b.ReportAllocs()

	for b.Loop() {
		if _, found := Lookup(document, parsed); !found {
			b.Fatal("not found")
		}
	}
}

func BenchmarkParse(b *testing.B) {
	b.ReportAllocs()

	for b.Loop() {
		if _, err := Parse(`a.b.tags[2]["deep key"]`); err != nil {
			b.Fatal(err)
		}
	}
}
