package admin

import (
	"errors"
	"net/http"
	"net/url"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/propertypath"
	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/source"
)

// localView is the current source, at the revision the client saw, restricted
// to the locality a local route was asked about.
type localView struct {
	selector ucs.Selector
	source   *source.Source
	revision int64
}

type localHandler func(http.ResponseWriter, *http.Request, localView)

// registerLocal registers the local-configuration and provenance routes. The
// exports are limited to a full-source operator, because they include schema
// defaults; the edits are also open to a scoped operator, under its grants.
// Every route takes the dc, zone and host query parameters of a scope, and
// the parameter routes also exactly one path.
func (s *sourceRoutes) registerLocal(mux *routeMux) {
	const item = applicationBase + "/{app}"
	mux.HandleFunc(Route{
		Method: http.MethodGet, Pattern: item + "/local", Credential: CredentialAdmin,
		Description: "Serve the explicit overrides at the requested scope.",
	},
		s.handleRead(false, s.scoped(false, s.exportLocal)))
	mux.HandleFunc(Route{
		Method: http.MethodGet, Pattern: item + "/effective", Credential: CredentialAdmin,
		Description: "Serve the configuration resolved at the requested scope.",
	},
		s.handleRead(false, s.scoped(false, s.exportEffective)))
	mux.HandleFunc(Route{
		Method: http.MethodGet, Pattern: item + "/parameter", Credential: CredentialAdmin,
		Description: "Serve the provenance of the parameter named by the path query parameter.",
	},
		s.handleRead(false, s.scoped(true, s.exportParameter)))
	mux.HandleFunc(Route{
		Method: http.MethodPut, Pattern: item + "/local", Credential: CredentialAdmin, Scoped: true,
		Description: "Replace the explicit overrides at the requested scope with the request body.",
	},
		s.handleWrite(true, s.scoped(false, s.replaceLocal)))
	mux.HandleFunc(Route{
		Method: http.MethodPut, Pattern: item + "/parameter", Credential: CredentialAdmin, Scoped: true,
		Description: "Set the parameter named by the path query parameter to the request body.",
	},
		s.handleWrite(true, s.scoped(true, s.editParameter)))
	mux.HandleFunc(Route{
		Method: http.MethodDelete, Pattern: item + "/parameter", Credential: CredentialAdmin, Scoped: true,
		Description: "Reset the parameter named by the path query parameter to inheritance.",
	},
		s.handleWrite(true, s.scoped(true, s.editParameter)))
}

// scoped parses the locality query of a local route, and for a write its
// If-Match, then loads the current source and calls handle with it. A
// parameter route also requires exactly one nonempty path.
func (s *sourceRoutes) scoped(parameter bool, handle localHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query, err := url.ParseQuery(r.URL.RawQuery)

		selector, ok := locality(s.opts.Application, query, parameter)
		if err != nil || !ok {
			http.Error(w, "invalid scope or parameter path", http.StatusBadRequest)
			return
		}

		var expected int64
		if r.Method != http.MethodGet {
			if expected, ok = readIfMatch(w, r); !ok {
				return
			}
		}

		current, err := s.currentAt(r.Context(), expected)
		if err != nil {
			s.writePreconditionError(w, err)
			return
		}

		number, err := store.SnapshotRevision(current.Number)
		if err != nil {
			s.writeReadError(w, err)
			return
		}

		src, err := source.Parse(current.YAML, number)
		if err != nil {
			s.writeReadError(w, err)
			return
		}

		handle(w, r, localView{selector: selector, source: src, revision: current.Number})
	}
}

// locality parses the dc, zone and host query parameters into a selector. A
// parameter route also requires one path that parses, so that a malformed path
// is refused here, as a bad request, on every parameter route alike.
func locality(application string, query url.Values, parameter bool) (ucs.Selector, bool) {
	selector := ucs.Selector{Application: application, DC: query.Get("dc"), Zone: query.Get("zone"), Host: query.Get("host")}
	for key, values := range query {
		if len(values) != 1 || (key != "dc" && key != "zone" && key != "host" && (key != "path" || !parameter)) {
			return selector, false
		}
	}

	if selector.Validate() != nil {
		return selector, false
	}

	_, pathErr := propertypath.Parse(query.Get("path"))

	return selector, !parameter || pathErr == nil
}

// exportLocal serves the explicit overrides at the requested scope.
func (s *sourceRoutes) exportLocal(w http.ResponseWriter, _ *http.Request, view localView) {
	body, err := view.source.LocalYAML(view.selector)
	s.writeYAML(w, view.revision, body, err)
}

// exportEffective serves the resolved configuration at the requested scope.
func (s *sourceRoutes) exportEffective(w http.ResponseWriter, r *http.Request, view localView) {
	snapshot, err := view.source.Resolve(r.Context(), view.selector)
	s.writeYAML(w, view.revision, snapshot.YAML, err)
}

// exportParameter serves the provenance of the parameter named by the path
// query: its effective, local and inherited values, and the scope it comes from.
func (s *sourceRoutes) exportParameter(w http.ResponseWriter, r *http.Request, view localView) {
	info, err := view.source.Provenance(r.Context(), view.selector, r.URL.Query().Get("path"))
	if err != nil {
		s.writeRejection(w, err, http.StatusBadRequest, "invalid parameter path")
		return
	}

	entry := func(v source.ParameterValue) map[string]any {
		return map[string]any{"present": v.Present, "value": v.Value}
	}
	body, err := source.EncodeDocument(map[string]any{
		"effective": entry(info.Effective), "local": entry(info.Local), "inherited": entry(info.Inherited), "source": info.Source,
	})
	s.writeYAML(w, view.revision, body, err)
}

// replaceLocal replaces the explicit overrides at the requested scope with the
// request body, a YAML mapping.
func (s *sourceRoutes) replaceLocal(w http.ResponseWriter, r *http.Request, view localView) {
	input, ok := readSourceBody(w, r)
	if !ok {
		return
	}

	body, err := view.source.ReplaceLocal(view.selector, input, s.classAllowedAt(view.selector))
	s.publishEdit(w, r, view, body, err, "invalid local overrides")
}

// editParameter sets the parameter named by the path query to the request
// body, one YAML value, or resets it to inheritance on DELETE.
func (s *sourceRoutes) editParameter(w http.ResponseWriter, r *http.Request, view localView) {
	reset := r.Method == http.MethodDelete

	var input []byte

	if !reset {
		var ok bool
		if input, ok = readSourceBody(w, r); !ok {
			return
		}
	}

	body, err := view.source.EditParameter(view.selector, r.URL.Query().Get("path"), input, reset, s.classAllowedAt(view.selector))
	s.publishEdit(w, r, view, body, err, "invalid parameter value")
}

// classAllowedAt binds allows to one selector, the shape the source editor takes.
func (s *sourceRoutes) classAllowedAt(selector ucs.Selector) func(string) bool {
	return func(class string) bool { return s.allows(selector, class) }
}

// publishEdit publishes a local edit. An edit outside the operator's grants is
// forbidden, one the source refuses is reported as rejection, and one that
// changes nothing answers 204 with the ETag of the current revision.
func (s *sourceRoutes) publishEdit(w http.ResponseWriter, r *http.Request, view localView, body []byte, err error, rejection string) {
	switch {
	case errors.Is(err, source.ErrPatchDenied):
		http.Error(w, "change outside credential scope", http.StatusForbidden)
	case err != nil:
		s.writeRejection(w, err, http.StatusUnprocessableEntity, rejection)
	case body == nil:
		w.Header().Set("ETag", revisionETag(view.revision))
		w.WriteHeader(http.StatusNoContent)
	default:
		s.publish(w, r, publication{mutation: store.Mutation{
			Application: s.opts.Application, Actor: s.opts.Actor, Operation: store.Update, Expected: view.revision, YAML: body,
		}, status: http.StatusNoContent})
	}
}
