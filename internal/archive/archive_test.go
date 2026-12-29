package archive

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/source"
)

var published = time.Unix(1, 0).UTC()

func fixture(t *testing.T) []byte {
	t.Helper()

	data, err := os.ReadFile("../../testdata/checkout.yaml")
	if err != nil {
		t.Fatal(err)
	}

	return data
}

// example returns a consistent namespace: an application that was created,
// updated and rolled back, and one that was created and deleted.
func example(t *testing.T) store.ArchiveSnapshot {
	t.Helper()
	live := fixture(t)

	retired := bytes.Replace(live, []byte("application: checkout"), []byte("application: retired"), 1)
	if bytes.Equal(live, retired) {
		t.Fatal("fixture must declare application checkout")
	}

	return store.ArchiveSnapshot{
		Heads: []store.ArchiveHead{{Application: "checkout", Number: 3}, {Application: "retired", Number: 2, Deleted: true}},
		Revisions: []store.Revision{
			{Application: "checkout", Number: 1, Actor: "creator", Operation: "create", CreatedAt: published, YAML: live},
			{Application: "checkout", Number: 2, Actor: "editor", Operation: "update", CreatedAt: published, YAML: live},
			{Application: "checkout", Number: 3, Actor: "restorer", Operation: "rollback", CreatedAt: published, RollbackFrom: 1, YAML: live},
			{Application: "retired", Number: 1, Actor: "creator", Operation: "create", CreatedAt: published, YAML: retired},
			{Application: "retired", Number: 2, Actor: "deleter", Operation: "delete", Deleted: true, CreatedAt: published},
		},
	}
}

func TestRoundTrip(t *testing.T) {
	t.Parallel()
	snapshot := example(t)

	data, err := Encode(snapshot)
	if err != nil {
		t.Fatal(err)
	}

	decoded, err := Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff(snapshot, decoded); diff != "" {
		t.Fatalf("decoded snapshot differs from the encoded one (-want +got):\n%s", diff)
	}

	if again, err := Encode(decoded); err != nil || !bytes.Equal(data, again) {
		t.Fatalf("re-encoding a decoded archive differs: %v", err)
	}

	t.Run("empty namespace", func(t *testing.T) {
		data, err := Encode(store.ArchiveSnapshot{})
		if err != nil {
			t.Fatal(err)
		}

		decoded, err := Decode(bytes.NewReader(data))
		if err != nil || len(decoded.Heads) != 0 || len(decoded.Revisions) != 0 {
			t.Fatalf("empty namespace: %+v, %v", decoded, err)
		}
	})

	t.Run("oversize source", func(t *testing.T) {
		// An entry above the limit of the reader is reported by revision,
		// not as a checksum failure.
		limit := int64(len(snapshot.Revisions[0].YAML) - 1)
		if _, err := decode(bytes.NewReader(data), limit); !errors.Is(err, ErrSourceTooLarge) || !strings.Contains(err.Error(), "revision checkout/1") {
			t.Fatalf("oversize archive entry: %v", err)
		}
		// A source above the publish limit cannot be restored, so it is not
		// encoded, and the error names the revision.
		oversize := snapshot
		oversize.Revisions = slices.Clone(snapshot.Revisions)

		oversize.Revisions[0].YAML = make([]byte, source.MaxSourceBytes+1)
		if _, err := Encode(oversize); !errors.Is(err, ErrSourceTooLarge) || !strings.Contains(err.Error(), "revision checkout/1") {
			t.Fatalf("Encode accepted a source that could not be restored: %v", err)
		}
	})

	t.Run("archive size cap", func(t *testing.T) {
		if _, err := encode(snapshot, int64(len(data)-1)); !errors.Is(err, store.ErrArchiveTooLarge) {
			t.Fatalf("archive above the cap: %v", err)
		}

		if got, err := encode(snapshot, int64(len(data))); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("archive at the cap: %v", err)
		}

		if _, err := Decode(bytes.NewReader(make([]byte, store.MaxArchiveBytes+1))); !errors.Is(err, store.ErrArchiveTooLarge) {
			t.Fatalf("archive above the cap: %v", err)
		}
	})
}

func TestValidate(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		mutate func(*store.ArchiveSnapshot)
		want   string
	}{
		{"head without application", func(s *store.ArchiveSnapshot) { s.Heads[0].Application = "" }, "invalid or duplicate archive head"},
		{"head below revision one", func(s *store.ArchiveSnapshot) { s.Heads[0].Number = 0 }, "invalid or duplicate archive head"},
		{"duplicate head", func(s *store.ArchiveSnapshot) { s.Heads = append(s.Heads, s.Heads[0]) }, "invalid or duplicate archive head"},
		{"revision without head", func(s *store.ArchiveSnapshot) { s.Revisions[0].Application = "unknown" }, "revision unknown/1: invalid archive revision metadata or sequence"},
		{"revision below one", func(s *store.ArchiveSnapshot) { s.Revisions[0].Number = 0 }, "revision checkout/0: invalid archive revision metadata or sequence"},
		{"revision above head", func(s *store.ArchiveSnapshot) { s.Heads[0].Number = 2 }, "revision checkout/3: invalid archive revision metadata or sequence"},
		{"gap in sequence", func(s *store.ArchiveSnapshot) { s.Revisions = slices.Delete(s.Revisions, 1, 2) }, "revision checkout/3: invalid archive revision metadata or sequence"},
		{"wrong order", func(s *store.ArchiveSnapshot) { s.Revisions[0], s.Revisions[1] = s.Revisions[1], s.Revisions[0] }, "revision checkout/1: invalid archive revision metadata or sequence"},
		{"empty actor", func(s *store.ArchiveSnapshot) { s.Revisions[2].Actor = "" }, "revision checkout/3: invalid archive revision metadata or sequence"},
		{"zero creation time", func(s *store.ArchiveSnapshot) { s.Revisions[2].CreatedAt = time.Time{} }, "revision checkout/3: invalid archive revision metadata or sequence"},
		{"first revision not created", func(s *store.ArchiveSnapshot) { s.Revisions[3].Operation = "update" }, "revision retired/1: invalid archive lifecycle"},
		{"revision after tombstone not created", func(s *store.ArchiveSnapshot) {
			s.Revisions[1] = store.Revision{Application: "checkout", Number: 2, Actor: "deleter", Operation: "delete", Deleted: true, CreatedAt: published}
			s.Revisions[2].Operation, s.Revisions[2].RollbackFrom = "update", 0
		}, "revision checkout/3: invalid archive lifecycle"},
		{"rollback reference on a plain revision", func(s *store.ArchiveSnapshot) { s.Revisions[1].RollbackFrom = 1 }, "revision checkout/2: unexpected rollback reference"},
		{"rollback reference below one", func(s *store.ArchiveSnapshot) { s.Revisions[2].RollbackFrom = 0 }, "revision checkout/3: invalid rollback reference"},
		{"rollback reference at own revision", func(s *store.ArchiveSnapshot) { s.Revisions[2].RollbackFrom = 3 }, "revision checkout/3: invalid rollback reference"},
		{"unknown operation", func(s *store.ArchiveSnapshot) { s.Revisions[2].Operation = "snapshot" }, `revision checkout/3: invalid operation "snapshot"`},
		{"tombstone flag differs from operation", func(s *store.ArchiveSnapshot) { s.Revisions[4].Deleted = false }, "revision retired/2: inconsistent tombstone"},
		{"head tombstone differs from latest revision", func(s *store.ArchiveSnapshot) { s.Heads[1].Deleted = false }, "revision retired/2: inconsistent tombstone"},
		{"tombstone contains source data", func(s *store.ArchiveSnapshot) { s.Revisions[4].YAML = fixture(t) }, "revision retired/2: tombstone contains source data"},
		{"oversize source", func(s *store.ArchiveSnapshot) { s.Revisions[0].YAML = make([]byte, source.MaxSourceBytes+1) }, "revision checkout/1: revision source exceeds the size limit"},
		{"unparsable source", func(s *store.ArchiveSnapshot) { s.Revisions[0].YAML = []byte("schema: {}") }, "revision checkout/1:"},
		{"source of another application", func(s *store.ArchiveSnapshot) { s.Revisions[0].YAML = s.Revisions[3].YAML }, `revision checkout/1: source declares application "retired"`},
		{"head without matching revision", func(s *store.ArchiveSnapshot) { s.Revisions = slices.Delete(s.Revisions, 2, 3) }, `archive head "checkout" has no matching revision`},
	} {
		t.Run(test.name, func(t *testing.T) {
			snapshot := example(t)
			test.mutate(&snapshot)

			err := validate(snapshot, source.MaxSourceBytes)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validate() = %v, want an error containing %q", err, test.want)
			}
		})
	}
}

// tarEntry is one entry of an archive built by tarBytes. The type and the
// format default to those Encode writes.
type tarEntry struct {
	name, link string
	data       []byte
	typeflag   byte
	format     tar.Format
}

func tarBytes(t *testing.T, entries []tarEntry) []byte {
	t.Helper()

	var out bytes.Buffer

	writer := tar.NewWriter(&out)

	for _, e := range entries {
		header := &tar.Header{Name: e.name, Linkname: e.link, Mode: 0o600, Size: int64(len(e.data)), Typeflag: e.typeflag, Format: e.format}
		if header.Typeflag == 0 {
			header.Typeflag = tar.TypeReg
		}

		if header.Format == tar.FormatUnknown {
			header.Format = tar.FormatUSTAR
		}

		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}

		if _, err := writer.Write(e.data); err != nil {
			t.Fatal(err)
		}
	}

	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	return out.Bytes()
}

// withManifest returns the entries of an archive of snapshot with m as its
// manifest: the manifest, its checksum and one file per live revision.
func withManifest(t *testing.T, snapshot store.ArchiveSnapshot, m manifest) []tarEntry {
	t.Helper()

	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	entries := []tarEntry{{name: manifestFile, data: body}, {name: checksumFile, data: []byte(checksum(body))}}

	for i, e := range m.Revisions {
		if !e.Deleted {
			entries = append(entries, tarEntry{name: e.File, data: snapshot.Revisions[i].YAML})
		}
	}

	return entries
}

// damaged returns an archive whose entries are changed by alter.
func damaged(t *testing.T, entries []tarEntry, alter func([]tarEntry) []tarEntry) []byte {
	t.Helper()
	return tarBytes(t, alter(slices.Clone(entries)))
}

// reseal updates the checksum entry after the manifest entry was changed.
func reseal(entries []tarEntry) []tarEntry {
	entries[1].data = []byte(checksum(entries[0].data))
	return entries
}

func TestDecodeRejectsDamagedArchive(t *testing.T) {
	t.Parallel()
	snapshot := example(t)

	encoded, err := Encode(snapshot)
	if err != nil {
		t.Fatal(err)
	}

	m, err := newManifest(snapshot, source.MaxSourceBytes)
	if err != nil {
		t.Fatal(err)
	}

	entries := withManifest(t, snapshot, m)
	versioned, misnamed, misreferenced, tombstone := m, m, m, m
	versioned.Version = mediaVersion + 1
	misnamed.Revisions = slices.Clone(m.Revisions)
	misnamed.Revisions[0].File = revisionFile(len(m.Revisions))
	misreferenced.Revisions = slices.Clone(m.Revisions)
	misreferenced.Revisions[0].File = "elsewhere/0.yaml"
	tombstone.Revisions = slices.Clone(m.Revisions)
	tombstone.Revisions[4].File, tombstone.Revisions[4].SHA256 = revisionFile(4), strings.Repeat("0", sha256.Size*2)

	for _, test := range []struct {
		name string
		data []byte
		want string
	}{
		{"empty input", nil, "missing archive end marker"},
		{"truncated before end marker", encoded[:len(encoded)-512], "missing archive end marker"},
		{"trailing data", append(bytes.Clone(encoded), make([]byte, 512)...), "unexpected trailing archive data"},
		{"manifest checksum mismatch", damaged(t, entries, func(e []tarEntry) []tarEntry {
			e[1].data = []byte(checksum([]byte("another manifest")))
			return e
		}), "archive checksum mismatch: " + manifestFile},
		{"source checksum mismatch", damaged(t, entries, func(e []tarEntry) []tarEntry {
			e[2].data = bytes.Replace(e[2].data, []byte("Settings for outgoing requests"), []byte("settings for outgoing requests"), 1)
			return e
		}), "revision checkout/1: archive checksum mismatch: " + revisionFile(0)},
		{"manifest version mismatch", tarBytes(t, withManifest(t, snapshot, versioned)), "invalid archive manifest"},
		{"unknown manifest field", damaged(t, entries, func(e []tarEntry) []tarEntry {
			var fields map[string]any
			if err := json.Unmarshal(e[0].data, &fields); err != nil {
				t.Fatal(err)
			}

			fields["extra"] = 1

			e[0].data, err = json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}

			return reseal(e)
		}), "invalid archive manifest"},
		{"manifest is not JSON", tarBytes(t, []tarEntry{{name: manifestFile, data: []byte("manifest")}, {name: checksumFile, data: []byte(checksum([]byte("manifest")))}}), "invalid archive manifest"},
		{"extra manifest data", damaged(t, entries, func(e []tarEntry) []tarEntry {
			e[0].data = append(e[0].data, '{', '}')
			return reseal(e)
		}), "extra manifest data"},
		{"non-USTAR manifest entry", damaged(t, entries, func(e []tarEntry) []tarEntry {
			e[0].format = tar.FormatGNU
			return e
		}), manifestFile + ": invalid archive entry"},
		{"symlink source entry", damaged(t, entries, func(e []tarEntry) []tarEntry {
			e[2] = tarEntry{name: revisionFile(0), link: "/etc/passwd", typeflag: tar.TypeSymlink}
			return e
		}), "revision checkout/1: invalid archive entry"},
		{"missing source file", tarBytes(t, entries[:2]), "revision checkout/1: invalid archive entry"},
		{"misnamed source file", tarBytes(t, withManifest(t, snapshot, misnamed)), `revision checkout/1: invalid source reference "revisions/5.yaml"`},
		{"source file outside its reference", tarBytes(t, append(withManifest(t, snapshot, misreferenced), tarEntry{name: "elsewhere/0.yaml", data: snapshot.Revisions[0].YAML})), `revision checkout/1: invalid source reference "elsewhere/0.yaml"`},
		{"tombstone with source reference", tarBytes(t, withManifest(t, snapshot, tombstone)), "revision retired/2: tombstone has a source reference"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if bytes.Equal(test.data, encoded) {
				t.Fatal("damaged archive equals the original")
			}

			if _, err := Decode(bytes.NewReader(test.data)); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Decode() = %v, want an error containing %q", err, test.want)
			}
		})
	}
}

func TestDecodeReportsReadErrors(t *testing.T) {
	t.Parallel()

	cause := errors.New("connection reset")
	if _, err := Decode(io.MultiReader(strings.NewReader("partial"), failingReader{cause})); !errors.Is(err, cause) {
		t.Fatalf("Decode() = %v, want the error of the input", err)
	}
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }
