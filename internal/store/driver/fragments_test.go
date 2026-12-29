package driver

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/brambrist/ucs/internal/archive"
	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/source"
)

var published = time.Unix(1, 0).UTC()

// checkout returns the parsed test fixture.
func checkout(t *testing.T) map[string]any {
	t.Helper()

	data, err := os.ReadFile("../../../testdata/checkout.yaml")
	if err != nil {
		t.Fatal(err)
	}

	document, err := source.DecodeDocument(data)
	if err != nil {
		t.Fatal(err)
	}

	return document
}

func scope(id, kind, name, parent string, values map[string]any) sourceScope {
	return sourceScope{configScope: configScope{ID: id, Type: kind, Name: name, ParentID: parent}, values: values}
}

func TestSourceScopes(t *testing.T) {
	t.Parallel()

	zone := map[string]any{"http": map[string]any{"timeoutMs": 750}}

	host := map[string]any{"http": map[string]any{"timeoutMs": 500}}
	for _, test := range []struct {
		name     string
		document map[string]any
		want     []sourceScope
	}{
		{"no overrides", map[string]any{}, []sourceScope{scope("default", "default", "default", "", nil)}},
		{"legacy zones and hosts", map[string]any{"overrides": map[string]any{
			"zones": map[string]any{"dc1": zone},
			"hosts": map[string]any{"dc1": map[string]any{"worker-01": host}},
		}}, []sourceScope{
			scope("default", "default", "default", "", nil),
			scope("legacy", "dc", "legacy", "default", nil),
			scope("legacy/zone/dc1", "zone", "dc1", "legacy", zone),
			scope("legacy/zone/dc1/server/worker-01", "server", "worker-01", "legacy/zone/dc1", host),
		}},
		{"host in a zone without values", map[string]any{"overrides": map[string]any{
			"hosts": map[string]any{"dc1": map[string]any{"worker-01": host}},
		}}, []sourceScope{
			scope("default", "default", "default", "", nil),
			scope("legacy", "dc", "legacy", "default", nil),
			scope("legacy/zone/dc1", "zone", "dc1", "legacy", nil),
			scope("legacy/zone/dc1/server/worker-01", "server", "worker-01", "legacy/zone/dc1", host),
		}},
		{"data centers", map[string]any{"overrides": map[string]any{
			"dcs": map[string]any{"east": map[string]any{
				"values": map[string]any{"features": map[string]any{"coupons": true}},
				"zones":  map[string]any{"z1": zone},
				"hosts":  map[string]any{"z1": map[string]any{"h": host}},
			}},
		}}, []sourceScope{
			scope("default", "default", "default", "", nil),
			scope("dc/east", "dc", "east", "default", map[string]any{"features": map[string]any{"coupons": true}}),
			scope("dc/east/zone/z1", "zone", "z1", "dc/east", zone),
			scope("dc/east/zone/z1/server/h", "server", "h", "dc/east/zone/z1", host),
		}},
		{"escaped identifiers", map[string]any{"overrides": map[string]any{
			"zones": map[string]any{"us west/1": zone},
		}}, []sourceScope{
			scope("default", "default", "default", "", nil),
			scope("legacy", "dc", "legacy", "default", nil),
			scope("legacy/zone/us%20west%2F1", "zone", "us west/1", "legacy", zone),
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := sourceScopes(test.document); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("sourceScopes() = %+v\nwant %+v", got, test.want)
			}
		})
	}
}

func TestDesiredFragments(t *testing.T) {
	t.Parallel()
	document := checkout(t)
	index := func(fragments []configFragment) map[string]configFragment {
		result := make(map[string]configFragment, len(fragments))
		for _, fragment := range fragments {
			result[fragment.Scope+"/"+fragment.Name] = fragment
		}

		return result
	}
	want := index([]configFragment{
		{Application: "checkout", Scope: "default", Name: "http", Revision: 7, Data: map[string]any{"timeoutMs": 1000, "retries": 1}},
		{Application: "checkout", Scope: "default", Name: "features", Revision: 7, Data: map[string]any{"coupons": false}, Global: map[string]any{"coupons": true}, HasGlobal: true},
		{Application: "checkout", Scope: "legacy/zone/dc1", Name: "http", Revision: 7, Data: map[string]any{"timeoutMs": 750, "retries": 3}},
		{Application: "checkout", Scope: "legacy/zone/dc1/server/worker-01", Name: "http", Revision: 7, Data: map[string]any{"timeoutMs": 500}},
	})

	got := index(desiredFragments(store.Revision{Application: "checkout", Number: 7}, document, sourceScopes(document)))
	if !reflect.DeepEqual(got, want) {
		for _, key := range slices.Sorted(maps.Keys(want)) {
			if !reflect.DeepEqual(got[key], want[key]) {
				t.Errorf("fragment %s = %+v, want %+v", key, got[key], want[key])
			}
		}

		for _, key := range slices.Sorted(maps.Keys(got)) {
			if _, ok := want[key]; !ok {
				t.Errorf("unexpected fragment %s: %+v", key, got[key])
			}
		}
	}

	if fragments := desiredFragments(store.Revision{Application: "checkout", Number: 8, Deleted: true}, nil, nil); fragments != nil {
		t.Fatalf("a tombstone desires fragments: %+v", fragments)
	}
}

func TestStoredRevisionRender(t *testing.T) {
	t.Parallel()

	native := map[string]any{
		"apiVersion": "ucs/v1", "application": "checkout",
		"schema": map[string]any{"http": map[string]any{"type": "object", "default": map[string]any{"retries": 3}}},
	}
	stored := map[string]any{
		"apiVersion": "ucs/v1", "application": "checkout",
		"schema": bson.D{{Key: "http", Value: bson.D{
			{Key: "type", Value: "object"},
			{Key: "default", Value: bson.D{{Key: "retries", Value: int32(3)}}},
		}}},
	}

	want, err := source.EncodeDocument(native)
	if err != nil {
		t.Fatal(err)
	}

	record := storedRevision{Application: "checkout", Number: 2, Actor: "ops", Operation: "create", CreatedAt: published, Source: stored}

	got, err := record.render()
	if err != nil || !reflect.DeepEqual(got, store.Revision{Application: "checkout", Number: 2, Actor: "ops", Operation: "create", CreatedAt: published, YAML: want}) {
		t.Fatalf("render() = %+v, %v\nwant YAML:\n%s", got, err, want)
	}

	legacy := []byte("application: checkout\n")
	if got, err = (storedRevision{Application: "checkout", Number: 2, YAML: legacy}).render(); err != nil || !bytes.Equal(got.YAML, legacy) {
		t.Fatalf("render of a revision without a source = %q, %v; want the stored YAML", got.YAML, err)
	}

	if got, err = (storedRevision{Application: "checkout", Number: 3, Deleted: true}).render(); err != nil || got.YAML != nil {
		t.Fatalf("render of a tombstone = %+v, %v", got, err)
	}
}

func TestEncodeRevision(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile("../../../testdata/checkout.yaml")
	if err != nil {
		t.Fatal(err)
	}

	live := store.Revision{Application: "checkout", Number: 2, Actor: "ops", Operation: "update", CreatedAt: published, RollbackFrom: 1, YAML: data}

	record, err := encodeRevision(live)
	if err != nil {
		t.Fatal(err)
	}

	if record.YAML != nil || !reflect.DeepEqual(record.Source, checkout(t)) {
		t.Fatalf("encoded live revision = %+v", record)
	}

	if got := record.revision(); got.YAML != nil || got.Application != "checkout" || got.Number != 2 || got.Actor != "ops" ||
		got.Operation != "update" || !got.CreatedAt.Equal(published) || got.RollbackFrom != 1 {
		t.Fatalf("stored revision converts back to %+v", got)
	}

	if got := record.metadata(); got != live.Metadata() {
		t.Fatalf("metadata = %+v, want %+v", got, live.Metadata())
	}

	tombstone, err := encodeRevision(store.Revision{Application: "checkout", Number: 3, Deleted: true, Actor: "ops", Operation: "delete", CreatedAt: published})
	if err != nil || tombstone.Source != nil || !tombstone.Deleted || tombstone.YAML != nil {
		t.Fatalf("encoded tombstone = %+v, %v", tombstone, err)
	}

	if _, err = encodeRevision(store.Revision{Application: "checkout", Number: 4, YAML: []byte("schema: {")}); err == nil || !strings.Contains(err.Error(), "revision checkout/4") {
		t.Fatalf("unparsable source: %v", err)
	}
}

func TestMarshalRevision(t *testing.T) {
	t.Parallel()
	record := storedRevision{Application: "checkout", Number: 2, Actor: "ops", Operation: "create", CreatedAt: published, Source: checkout(t)}

	raw, err := marshalRevision(record)
	if err != nil {
		t.Fatal(err)
	}

	var document bson.M
	if err := bson.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	// The stored field names are part of the format.
	for _, field := range []string{"application", "number", "deleted", "actor", "operation", "createdat", "rollbackfrom", "source"} {
		if _, ok := document[field]; !ok {
			t.Errorf("stored revision lacks %q: %v", field, document)
		}
	}

	if _, ok := document["yaml"]; ok {
		t.Errorf("a converted revision still stores yaml: %v", document)
	}

	if deleted, ok := document["deleted"].(bool); !ok || deleted {
		t.Errorf("deleted = %v, want an explicit false", document["deleted"])
	}

	legacy, err := marshalRevision(storedRevision{Application: "checkout", Number: 1, YAML: []byte("application: checkout")})
	if err != nil {
		t.Fatal(err)
	}

	if field, err := legacy.LookupErr("yaml"); err != nil || field.Type != bson.TypeBinary {
		t.Errorf("legacy revision stores its yaml as %v, %v; want binary data", field, err)
	}
}

func TestMarshalRevisionRefusesUnstorableDocuments(t *testing.T) {
	t.Parallel()

	oversize := storedRevision{Application: "big", Number: 1, Source: map[string]any{"schema": strings.Repeat("x", maxBSONDocument)}}

	overflow := storedRevision{Application: "wide", Number: 1, Source: map[string]any{"schema": map[string]any{"n": uint64(1 << 63)}}}
	for _, record := range []storedRevision{oversize, overflow} {
		if _, err := marshalRevision(record); !errors.Is(err, store.ErrInvalidStorage) || !strings.Contains(err.Error(), "revision "+record.Application+"/1") {
			t.Errorf("marshalRevision(%s) = %v, want an error that names the revision and wraps ErrInvalidStorage", record.Application, err)
		}
	}

	for name, value := range map[string]any{"oversize": oversize.Source, "unencodable": overflow.Source} {
		if err := checkBSONSize(value); !errors.Is(err, store.ErrInvalidStorage) {
			t.Errorf("checkBSONSize of an %s fragment = %v", name, err)
		}
	}

	if err := checkBSONSize(configFragment{Data: map[string]any{"retries": 3}}); err != nil {
		t.Errorf("checkBSONSize of a small fragment = %v", err)
	}
}

func TestNativeValueRoundTrip(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		stored any // what is written to BSON
		want   any // what nativeValue returns after reading it back
	}{
		{"zero", 0, 0},
		{"small integer", 5, 5},
		{"int32", int32(7), 7},
		{"int64", int64(1 << 30), 1 << 30},
		{"negative integer", -5, -5},
		{"null", nil, nil},
		{"empty map", map[string]any{}, map[string]any{}},
		{"empty array", []any{}, []any{}},
		{"nan", math.NaN(), math.NaN()},
		{"false", false, false},
		{"float", 1.5, 1.5},
		{"string", "s", "s"},
		{"nested", map[string]any{"n": map[string]any{"x": []any{int(1), nil, map[string]any{}}}}, map[string]any{"n": map[string]any{"x": []any{int(1), nil, map[string]any{}}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, err := bson.Marshal(bson.M{"data": test.stored})
			if err != nil {
				t.Fatal(err)
			}

			var fragment struct {
				Data any `bson:"data"`
			}
			if err := bson.Unmarshal(raw, &fragment); err != nil {
				t.Fatal(err)
			}

			got := nativeValue(fragment.Data)
			if nan, ok := test.want.(float64); ok && math.IsNaN(nan) {
				if value, ok := got.(float64); !ok || !math.IsNaN(value) {
					t.Fatalf("nativeValue() = %v, want NaN", got)
				}
			} else if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("nativeValue(%T) = %#v, want %#v", fragment.Data, got, test.want)
			}
		})
	}
	// Values that BSON reads as the types above come back as the native ones.
	for _, stored := range []any{bson.D{}, bson.A{}, bson.M{"k": int32(1)}} {
		if got := nativeValue(stored); reflect.TypeOf(got) == reflect.TypeOf(stored) {
			t.Errorf("nativeValue(%T) kept the stored type: %#v", stored, got)
		}
	}
	// An unsigned integer beyond int64 cannot be stored at all, so the size
	// check reports it before a write does.
	if _, err := bson.Marshal(bson.M{"data": uint64(1 << 63)}); err == nil {
		t.Fatal("BSON stored a uint64 above int64")
	}
}

func TestAsTx(t *testing.T) {
	t.Parallel()

	if tx, err := asTx(&transaction{}); err != nil || tx == nil {
		t.Fatalf("asTx of the driver's transaction = %v, %v", tx, err)
	}

	for _, other := range []store.Transaction{foreignTransaction{}, nil} {
		if tx, err := asTx(other); err == nil || tx != nil {
			t.Fatalf("asTx(%v) = %v, %v; want an error", other, tx, err)
		}
	}
}

type foreignTransaction struct{}

func (foreignTransaction) Head(string) (store.Head, error) { return store.Head{}, nil }

func (foreignTransaction) Revision(string, int64) (store.Revision, error) {
	return store.Revision{}, nil
}

func (foreignTransaction) ListRevisions(string) ([]store.RevisionMetadata, error) {
	return nil, nil
}
func (foreignTransaction) AdvanceHead(string, int64, store.Head) error { return nil }
func (foreignTransaction) InsertRevision(store.Revision) error         { return nil }
func (foreignTransaction) PruneThrough(string, int64) error            { return nil }

// smallSource returns a valid source of about n bytes for app.
func smallSource(app string, n int) []byte {
	return []byte("apiVersion: ucs/v1\napplication: " + app + "\nschema:\n  note:\n    type: string\n    class: business\n    default: \"" + strings.Repeat("x", max(n, 100)-100) + "\"\n")
}

// TestArchiveBudgetBoundsArchiveSize checks that the export's estimate is an
// upper bound of the archive that is actually written.
func TestArchiveBudgetBoundsArchiveSize(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile("../../../testdata/checkout.yaml")
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name                    string
		applications, revisions int
		source                  func(app string) []byte
		actor                   string
	}{
		{"empty namespace", 0, 0, nil, ""},
		{"one revision", 1, 1, func(app string) []byte {
			return bytes.Replace(data, []byte("application: checkout"), []byte("application: "+app), 1)
		}, "ops"},
		{"many small revisions", 40, 10, func(app string) []byte { return smallSource(app, 64) }, "release-engineer"},
		{"long identifiers", 8, 5, func(app string) []byte {
			return bytes.Replace(data, []byte("application: checkout"), []byte("application: "+app), 1)
		}, strings.Repeat("a", 200)},
	} {
		t.Run(test.name, func(t *testing.T) {
			var snapshot store.ArchiveSnapshot

			for a := range test.applications {
				app := fmt.Sprintf("application-%d", a)

				snapshot.Heads = append(snapshot.Heads, store.ArchiveHead{Application: app, Number: int64(test.revisions)})
				for r := 1; r <= test.revisions; r++ {
					operation := "update"
					if r == 1 {
						operation = "create"
					}

					snapshot.Revisions = append(snapshot.Revisions, store.Revision{
						Application: app, Number: int64(r), Operation: operation, Actor: test.actor, CreatedAt: published, YAML: test.source(app),
					})
				}
			}

			encoded, err := archive.Encode(snapshot)
			if err != nil {
				t.Fatal(err)
			}

			budget := newArchiveBudget()
			for _, head := range snapshot.Heads {
				budget.addHead(head.Application)
			}

			for _, revision := range snapshot.Revisions {
				budget.addRevision(revision)
			}

			if accounted := store.MaxArchiveBytes - budget.remaining; accounted < int64(len(encoded)) {
				t.Fatalf("export accounts %d bytes for an archive of %d bytes", accounted, len(encoded))
			}
		})
	}
}
