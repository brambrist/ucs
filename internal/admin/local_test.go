package admin

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/store"
)

const hostLocality = "?zone=dc1&host=worker-01"

// seeded registers the routes over a store holding the fixture at revision 1.
func seeded(t *testing.T, opts func(*fakeStore) SourceOptions) (*fakeStore, *routes) {
	t.Helper()

	repo := &fakeStore{}
	if _, err := repo.Publish(t.Context(), store.Mutation{
		Application: "checkout", Actor: "fixture", Operation: store.Create, YAML: checkout(t),
	}); err != nil {
		t.Fatal(err)
	}

	return repo, newRoutes(t, opts(repo))
}

// lookup reads a property path from a YAML body.
func lookup(t *testing.T, body []byte, path string) any {
	t.Helper()

	value, found, err := (ucs.Snapshot{YAML: body}).Lookup(path)
	if err != nil || !found {
		t.Fatalf("path %s not found in %q: %v", path, body, err)
	}

	return value
}

// The exports serve the local overrides, the resolved configuration and the
// provenance of one parameter, each at the exact hostLocality requested.
func TestLocalRoutesExport(t *testing.T) {
	t.Parallel()

	_, r := seeded(t, fullSource)
	for _, test := range []struct {
		name   string
		target string
		values map[string]any
	}{
		{
			name: "local at the application", target: item + "/local",
			values: map[string]any{"features.coupons": true},
		},
		{
			name: "local at a host", target: item + "/local" + hostLocality,
			values: map[string]any{"http.timeoutMs": 500},
		},
		{
			name: "effective at a host", target: item + "/effective" + hostLocality,
			values: map[string]any{"http.timeoutMs": 500, "http.retries": 3, "features.coupons": true},
		},
		{
			name: "provenance at a host", target: item + "/parameter" + hostLocality + "&path=http.retries",
			values: map[string]any{
				"effective.present": true, "effective.value": 3, "local.present": false,
				"inherited.present": true, "inherited.value": 3, "source.scope": "zone",
			},
		},
		{
			name: "provenance at the application", target: item + "/parameter?path=features.coupons",
			values: map[string]any{
				"effective.value": true, "local.value": true, "inherited.present": false, "source.scope": "global",
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			resp := r.serve(t, req(http.MethodGet, test.target))
			expect(t, resp, http.StatusOK, `"r1"`)

			if resp.Header().Get("Content-Type") != "application/yaml" {
				t.Fatalf("content type = %q", resp.Header().Get("Content-Type"))
			}

			for path, want := range test.values {
				if got := lookup(t, resp.Body.Bytes(), path); got != want {
					t.Errorf("%s = %#v, want %#v", path, got, want)
				}
			}
		})
	}
}

// A hostLocality must be exact: one value per known parameter, a host with its
// zone, and for a parameter route exactly one nonempty path.
func TestLocalRoutesRejectInvalidLocality(t *testing.T) {
	t.Parallel()

	_, r := seeded(t, fullSource)
	for _, test := range []struct{ name, target string }{
		{name: "host without zone", target: item + "/local?host=worker-01"},
		{name: "repeated zone", target: item + "/local?zone=dc1&zone=dc2"},
		{name: "unknown parameter", target: item + "/effective?region=eu"},
		{name: "unparseable query", target: item + "/effective?zone=%zz"},
		{name: "path on a non-parameter route", target: item + "/local?path=http.retries"},
		{name: "path missing", target: item + "/parameter"},
		{name: "path empty", target: item + "/parameter?path="},
		{name: "path repeated", target: item + "/parameter?path=http.retries&path=http.timeoutMs"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			resp := r.serve(t, req(http.MethodGet, test.target))
			expect(t, resp, http.StatusBadRequest, "")

			if !strings.Contains(resp.Body.String(), "invalid scope or parameter path") {
				t.Fatalf("body = %q", resp.Body.String())
			}
		})
	}
}

// A full-source operator replaces local overrides, sets and resets one
// parameter, and an edit that changes nothing answers with the current ETag.
func TestLocalRoutesEdit(t *testing.T) {
	t.Parallel()
	repo, r := seeded(t, fullSource)
	replace := req(http.MethodPut, item+"/local?zone=dc1").header("If-Match", `"r1"`).send("http: {timeoutMs: 700}")
	expect(t, r.serve(t, replace), http.StatusNoContent, `"r2"`)
	exported := r.serve(t, req(http.MethodGet, item+"/local?zone=dc1"))
	expect(t, exported, http.StatusOK, `"r2"`)

	if got := lookup(t, exported.Body.Bytes(), "http.timeoutMs"); got != 700 {
		t.Fatalf("timeoutMs = %#v, want 700", got)
	}

	if _, found, _ := (ucs.Snapshot{YAML: exported.Body.Bytes()}).Lookup("http.retries"); found {
		t.Fatal("the replaced local overrides still carry the old retries")
	}

	expect(t, r.serve(t, req(http.MethodPut, item+"/parameter?zone=dc1&path=http.retries").header("If-Match", `"r2"`).send("9")),
		http.StatusNoContent, `"r3"`)
	info := r.serve(t, req(http.MethodGet, item+"/parameter?zone=dc1&path=http.retries"))
	expect(t, info, http.StatusOK, `"r3"`)

	if got := lookup(t, info.Body.Bytes(), "local.value"); got != 9 {
		t.Fatalf("local retries = %#v, want 9", got)
	}

	expect(t, r.serve(t, req(http.MethodDelete, item+"/parameter?zone=dc1&path=http.retries").header("If-Match", `"r3"`)),
		http.StatusNoContent, `"r4"`)
	info = r.serve(t, req(http.MethodGet, item+"/parameter?zone=dc1&path=http.retries"))
	expect(t, info, http.StatusOK, `"r4"`)

	if _, found, _ := (ucs.Snapshot{YAML: info.Body.Bytes()}).Lookup("local.present"); !found {
		t.Fatal("provenance lost its local entry")
	} else if got := lookup(t, info.Body.Bytes(), "local.present"); got != false {
		t.Fatalf("local.present = %#v, want false after the reset", got)
	}

	unchanged := r.serve(t, req(http.MethodDelete, item+"/parameter?zone=dc1&path=http.retries").header("If-Match", `"r4"`))
	expect(t, unchanged, http.StatusNoContent, `"r4"`)

	if len(repo.published) != 4 {
		t.Fatalf("publications = %d, want the fixture and three edits: %+v", len(repo.published), repo.published)
	}

	for _, revision := range repo.revisions[1:] {
		if revision.Actor != "operator" || revision.Operation != "update" {
			t.Fatalf("edit recorded as %+v", revision)
		}
	}
}

// An edit a scoped operator's grants do not cover exactly is forbidden, at
// the class and at the hostLocality.
func TestLocalRoutesScopedEdits(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		grants []OverrideGrant
		call   *request
		status int
	}{
		{
			name: "parameter under a grant", grants: []OverrideGrant{{Class: ClassSystem, Zone: "dc1"}},
			call:   req(http.MethodPut, item+"/parameter?zone=dc1&path=http.retries").header("If-Match", `"r1"`).send("9"),
			status: http.StatusNoContent,
		},
		{
			name: "parameter under a grant of another class", grants: []OverrideGrant{{Class: ClassBusiness, Zone: "dc1"}},
			call:   req(http.MethodPut, item+"/parameter?zone=dc1&path=http.retries").header("If-Match", `"r1"`).send("9"),
			status: http.StatusForbidden,
		},
		{
			name: "parameter at a hostLocality the grant does not name", grants: []OverrideGrant{{Class: ClassSystem, Zone: "dc2"}},
			call:   req(http.MethodPut, item+"/parameter?zone=dc1&path=http.retries").header("If-Match", `"r1"`).send("9"),
			status: http.StatusForbidden,
		},
		{
			name: "host parameter under a zone grant", grants: []OverrideGrant{{Class: ClassSystem, Zone: "dc1"}},
			call:   req(http.MethodPut, item+"/parameter"+hostLocality+"&path=http.retries").header("If-Match", `"r1"`).send("9"),
			status: http.StatusForbidden,
		},
		{
			name: "host parameter under a host grant", grants: []OverrideGrant{{Class: ClassSystem, Zone: "dc1", Host: "worker-01"}},
			call:   req(http.MethodPut, item+"/parameter"+hostLocality+"&path=http.retries").header("If-Match", `"r1"`).send("9"),
			status: http.StatusNoContent,
		},
		{
			name: "reset under a grant", grants: []OverrideGrant{{Class: ClassSystem, Zone: "dc1"}},
			call:   req(http.MethodDelete, item+"/parameter"+hostLocality+"&path=http.timeoutMs").header("If-Match", `"r1"`),
			status: http.StatusForbidden,
		},
		{
			name: "reset at a host under a host grant", grants: []OverrideGrant{{Class: ClassSystem, Zone: "dc1", Host: "worker-01"}},
			call:   req(http.MethodDelete, item+"/parameter"+hostLocality+"&path=http.timeoutMs").header("If-Match", `"r1"`),
			status: http.StatusNoContent,
		},
		{
			name: "local replacement under a grant", grants: []OverrideGrant{{Class: ClassSystem, Zone: "dc1"}},
			call:   req(http.MethodPut, item+"/local?zone=dc1").header("If-Match", `"r1"`).send("http: {retries: 8}"),
			status: http.StatusNoContent,
		},
		{
			name: "local replacement into another class", grants: []OverrideGrant{{Class: ClassSystem, Zone: "dc1"}},
			call:   req(http.MethodPut, item+"/local?zone=dc1").header("If-Match", `"r1"`).send("features: {coupons: false}"),
			status: http.StatusForbidden,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			repo, r := seeded(t, func(repo *fakeStore) SourceOptions { return scoped(repo, test.grants...) })

			resp := r.serve(t, test.call)
			if resp.Code != test.status {
				t.Fatalf("status = %d, want %d; body = %q", resp.Code, test.status, resp.Body.String())
			}

			if test.status == http.StatusForbidden {
				if len(repo.published) != 1 || !strings.Contains(resp.Body.String(), "outside credential scope") {
					t.Fatalf("a forbidden edit published %+v or explained itself as %q", repo.published, resp.Body.String())
				}
			}
		})
	}
}

// An edit or path the source refuses carries the validation text, which names
// the path and line at fault in the client's own document; it is the client's
// to act on, so it is not logged as an internal failure. A path that does not
// parse is refused up front, as a bad request, on every parameter route.
func TestLocalRoutesRejectedEdits(t *testing.T) {
	t.Parallel()

	const precondition = "If-Match"
	for _, test := range []struct {
		name   string
		call   *request
		status int
		body   string
	}{
		{
			name: "unknown parameter", status: http.StatusUnprocessableEntity, body: "invalid source document: unknown: unknown parameter",
			call: req(http.MethodPut, item+"/parameter?path=unknown").header(precondition, `"r1"`).send("1"),
		},
		{
			name: "parameter of the wrong type", status: http.StatusUnprocessableEntity,
			body: "invalid source document: line 1: http.retries: expected integer, found a string",
			call: req(http.MethodPut, item+"/parameter?path=http.retries").header(precondition, `"r1"`).send("many"),
		},
		{
			name: "unknown local property", status: http.StatusUnprocessableEntity,
			body: "invalid source document: line 1: overrides.global.unknown: unknown property",
			call: req(http.MethodPut, item+"/local").header(precondition, `"r1"`).send("unknown: 1"),
		},
		{
			name: "local overrides that are not a mapping", status: http.StatusUnprocessableEntity,
			body: "invalid source document: line 1: expected a mapping, found a sequence",
			call: req(http.MethodPut, item+"/local").header(precondition, `"r1"`).send("- a"),
		},
		{
			name: "path to a mapping", status: http.StatusBadRequest,
			body: "invalid source document: http: addresses a mapping; choose a parameter",
			call: req(http.MethodGet, item+"/parameter?path=http"),
		},
		{
			name: "unparseable path on a read", status: http.StatusBadRequest, body: "invalid scope or parameter path",
			call: req(http.MethodGet, item+"/parameter?path="+url.QueryEscape("http[0")),
		},
		{
			name: "unparseable path on a write", status: http.StatusBadRequest, body: "invalid scope or parameter path",
			call: req(http.MethodPut, item+"/parameter?path="+url.QueryEscape("http[0")).header(precondition, `"r1"`).send("1"),
		},
		{
			name: "unparseable path on a reset", status: http.StatusBadRequest, body: "invalid scope or parameter path",
			call: req(http.MethodDelete, item+"/parameter?path="+url.QueryEscape("http[0")).header(precondition, `"r1"`),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			repo, r := seeded(t, fullSource)
			resp := r.serve(t, test.call)
			expect(t, resp, test.status, "")

			if body := resp.Body.String(); body != test.body+"\n" {
				t.Fatalf("body = %q, want exactly %q", body, test.body)
			}

			if strings.Contains(r.logs.String(), "request rejected") {
				t.Fatalf("the client's own invalid input was logged as an internal failure: %s", r.logs.String())
			}

			if len(repo.published) != 1 {
				t.Fatalf("a rejected edit published %+v", repo.published)
			}
		})
	}
}

// A failure that is not a source validation never reaches the client: the
// fixed text does, and the cause is logged with it.
func TestWriteRejectionKeepsInternalCausesOut(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer

	s := &sourceRoutes{opts: SourceOptions{Logger: slog.New(slog.NewJSONHandler(&logs, nil))}}
	resp := httptest.NewRecorder()
	s.writeRejection(resp, fmt.Errorf("decode: %w", errStorage), http.StatusUnprocessableEntity, "invalid source")

	if resp.Code != http.StatusUnprocessableEntity || resp.Body.String() != "invalid source\n" {
		t.Fatalf("response = %d %q, want 422 with the fixed text", resp.Code, resp.Body.String())
	}

	if !strings.Contains(logs.String(), "request rejected") || !strings.Contains(logs.String(), errStorage.Error()) ||
		!strings.Contains(logs.String(), `"status":422`) {
		t.Fatalf("logs = %q, want the cause and the status recorded", logs.String())
	}
}

// The validation text is one line and bounded, so a message that quotes a long
// key cannot make an unbounded response.
func TestClientMessage(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{name: "unchanged", err: errors.New("invalid source document: line 3: expected a mapping"), want: "invalid source document: line 3: expected a mapping"},
		{name: "whitespace collapsed", err: errors.New("line 2:\n\t key\t x: unknown\n property"), want: "line 2: key x: unknown property"},
		{
			name: "cut on a rune boundary",
			err:  errors.New("invalid source document: " + strings.Repeat("é", maxValidationBytes)),
			want: "invalid source document: " + strings.Repeat("é", (maxValidationBytes-len("invalid source document: "))/2),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if got := clientMessage(test.err); got != test.want {
				t.Fatalf("clientMessage() = %q (%d bytes), want %q (%d bytes)", got, len(got), test.want, len(test.want))
			}
		})
	}
}
