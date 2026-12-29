package ucs_test

import (
	"testing"

	"github.com/brambrist/ucs"
)

const resolvedYAML = `http:
  timeoutMs: 500
  retries: 3
  tags: [primary, "a.b", null]
features:
  coupons: true
ratio: 30.0
`

// A document decodes once and answers every lookup a snapshot answers.
func TestSnapshotDocument(t *testing.T) {
	t.Parallel()

	snapshot := ucs.Snapshot{Revision: 7, YAML: []byte(resolvedYAML)}

	document, err := snapshot.Document()
	if err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]any{
		"http.timeoutMs": 500, "http.retries": 3, "features.coupons": true, "ratio": 30.0,
		"http.tags[0]": "primary", `http.tags[1]`: "a.b", "http.tags[2]": nil,
		`http["timeoutMs"]`: 500, `http["tags"][0]`: "primary",
	} {
		got, found, err := document.Lookup(path)
		if err != nil || !found || got != want {
			t.Errorf("Document.Lookup(%q) = %#v, %v, %v; want %#v", path, got, found, err, want)
		}

		direct, found, err := snapshot.Lookup(path)
		if err != nil || !found || direct != want {
			t.Errorf("Snapshot.Lookup(%q) = %#v, %v, %v; want %#v", path, direct, found, err, want)
		}
	}

	for _, path := range []string{"http.tags[3]", "http.tags[4]", "http.missing", "features.coupons.deeper", "http[0]", "ratio.x"} {
		if got, found, err := document.Lookup(path); err != nil || found || got != nil {
			t.Errorf("Lookup(%q) = %#v, %v, %v; want not found", path, got, found, err)
		}
	}

	for _, path := range []string{"http.tags[-1]", "http.tags[x]", "http.tags[99999999999999999999]", "features..coupons", "", ".", "http.", "[0]"} {
		if _, _, err := document.Lookup(path); err == nil {
			t.Errorf("Lookup(%q) accepted a malformed path", path)
		}
	}
	// A step that does not match the value it descends into is not found,
	// whatever the types: a scalar indexed, a sequence keyed.
	for _, path := range []string{"http[0]", "http.tags.primary", "http.tags[0][0]"} {
		if _, found, err := document.Lookup(path); err != nil || found {
			t.Errorf("Lookup(%q) found=%v err=%v; want not found", path, found, err)
		}
	}
	// The zero document is usable and empty.
	if got, found, err := (ucs.Document{}).Lookup("http.timeoutMs"); err != nil || found || got != nil {
		t.Errorf("zero document: %#v, %v, %v; want not found", got, found, err)
	}
}

func TestSnapshotDocumentRejectsNonMapping(t *testing.T) {
	t.Parallel()

	for name, yaml := range map[string]string{
		"sequence":  "- a\n- b\n",
		"scalar":    "enabled\n",
		"empty":     "",
		"malformed": "a: [b\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if _, err := (ucs.Snapshot{YAML: []byte(yaml)}).Document(); err == nil {
				t.Fatalf("decoded %q", yaml)
			}
		})
	}
}

func BenchmarkSnapshotLookup(b *testing.B) {
	snapshot := ucs.Snapshot{Revision: 7, YAML: []byte(resolvedYAML)}

	b.ReportAllocs()

	for b.Loop() {
		if _, found, err := snapshot.Lookup("http.timeoutMs"); err != nil || !found {
			b.Fatal("lookup failed")
		}
	}
}

func BenchmarkDocumentLookup(b *testing.B) {
	snapshot := ucs.Snapshot{Revision: 7, YAML: []byte(resolvedYAML)}

	document, err := snapshot.Document()
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()

	for b.Loop() {
		if _, found, err := document.Lookup("http.timeoutMs"); err != nil || !found {
			b.Fatal("lookup failed")
		}
	}
}
