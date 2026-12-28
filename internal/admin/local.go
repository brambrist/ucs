package admin

import (
	"errors"
	"net/http"
	"net/url"
	"slices"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/source"
)

func locality(application string, query url.Values, parameter bool) (ucs.Selector, bool) {
	selector := ucs.Selector{Application: application, DC: query.Get("dc"), Zone: query.Get("zone"), Host: query.Get("host")}
	for key, values := range query {
		if len(values) != 1 || (key != "dc" && key != "zone" && key != "host" && (key != "path" || !parameter)) {
			return selector, false
		}
	}
	return selector, selector.Validate() == nil && (!parameter || query.Get("path") != "")
}

func registerLocalRoutes(mux *http.ServeMux, repo *store.Repository, application, actor string, grants []OverrideGrant,
	authorize func(bool, bool, http.HandlerFunc) http.HandlerFunc,
) {
	scope := func(parameter bool, handle func(http.ResponseWriter, *http.Request, ucs.Selector, *source.Source, int64)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			query, err := url.ParseQuery(r.URL.RawQuery)
			selector, valid := locality(application, query, parameter)
			if err != nil || !valid {
				http.Error(w, "invalid scope or parameter path", http.StatusBadRequest)
				return
			}
			var expected int64
			if r.Method != http.MethodGet {
				expected = readIfMatch(w, r)
				if expected == 0 {
					return
				}
			}
			revision, err := repo.Current(r.Context(), application)
			if expected != 0 && (errors.Is(err, store.ErrMissing) || (err == nil && revision.Number != expected)) {
				http.Error(w, "revision precondition failed", http.StatusPreconditionFailed)
				return
			}
			if writeReadError(w, err) {
				return
			}
			number, err := store.SnapshotRevision(revision.Number)
			if writeReadError(w, err) {
				return
			}
			src, err := source.Parse(revision.YAML, number)
			if writeReadError(w, err) {
				return
			}
			handle(w, r, selector, src, revision.Number)
		}
	}

	const base = "/admin/v1/applications/{app}"
	mux.HandleFunc("GET "+base+"/local", authorize(false, false, scope(false, func(w http.ResponseWriter, _ *http.Request, selector ucs.Selector, src *source.Source, revision int64) {
		body, err := src.LocalYAML(selector)
		writeYAML(w, body, revision, err)
	})))
	mux.HandleFunc("GET "+base+"/effective", authorize(false, false, scope(false, func(w http.ResponseWriter, r *http.Request, selector ucs.Selector, src *source.Source, revision int64) {
		snapshot, err := src.Resolve(r.Context(), selector)
		writeYAML(w, snapshot.YAML, revision, err)
	})))
	mux.HandleFunc("GET "+base+"/parameter", authorize(false, false, scope(true, func(w http.ResponseWriter, r *http.Request, selector ucs.Selector, src *source.Source, revision int64) {
		info, err := src.Provenance(r.Context(), selector, r.URL.Query().Get("path"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		entry := func(v source.ParameterValue) map[string]any {
			return map[string]any{"present": v.Present, "value": v.Value}
		}
		body, err := source.EncodeDocument(map[string]any{
			"effective": entry(info.Effective), "local": entry(info.Local), "inherited": entry(info.Inherited), "source": info.Source,
		})
		writeYAML(w, body, revision, err)
	})))
	edit := func(parameter bool) http.HandlerFunc {
		return authorize(false, true, scope(parameter, func(w http.ResponseWriter, r *http.Request, selector ucs.Selector, src *source.Source, revision int64) {
			var input []byte
			if r.Method != http.MethodDelete {
				var ok bool
				input, ok = readSourceBody(w, r)
				if !ok {
					return
				}
			}
			allows := func(class string) bool {
				return grants == nil || slices.Contains(grants, OverrideGrant{
					Class: class, DC: selector.DC, Zone: selector.Zone, Host: selector.Host,
				})
			}
			var body []byte
			var err error
			if parameter {
				body, err = src.EditParameter(selector, r.URL.Query().Get("path"), input, r.Method == http.MethodDelete, allows)
			} else {
				body, err = src.ReplaceLocal(selector, input, allows)
			}
			if errors.Is(err, source.ErrPatchDenied) {
				http.Error(w, "change outside credential scope", http.StatusForbidden)
				return
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusUnprocessableEntity)
				return
			}
			if body == nil {
				w.Header().Set("ETag", revisionETag(revision))
				w.WriteHeader(http.StatusNoContent)
				return
			}
			publish(w, r, repo, store.Mutation{
				Application: application, Actor: actor, Operation: store.Update, Expected: revision, YAML: body,
			}, http.StatusNoContent, "")
		}))
	}
	mux.HandleFunc("PUT "+base+"/local", edit(false))
	mux.HandleFunc("PUT "+base+"/parameter", edit(true))
	mux.HandleFunc("DELETE "+base+"/parameter", edit(true))
}

func writeYAML(w http.ResponseWriter, body []byte, revision int64, err error) {
	if writeReadError(w, err) {
		return
	}
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("ETag", revisionETag(revision))
	_, _ = w.Write(body) //nolint:gosec // the body is YAML served as application/yaml (set above), never rendered as HTML
}
