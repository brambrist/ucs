package admin

import (
	"errors"
	"net/http"
	"net/url"

	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/source"
)

// create publishes the first revision of the configured application from the
// request body, which must declare that application.
func (s *sourceRoutes) create(w http.ResponseWriter, r *http.Request) {
	if tags := r.Header.Values("If-None-Match"); len(tags) == 0 {
		http.Error(w, "If-None-Match is required", http.StatusPreconditionRequired)
		return
	} else if len(tags) != 1 || tags[0] != "*" {
		http.Error(w, "expected If-None-Match: *", http.StatusPreconditionFailed)
		return
	}

	body, ok := readSourceBody(w, r)
	if !ok {
		return
	}

	parsed, err := source.Parse(body, 0)
	if err != nil {
		s.writeRejection(w, err, http.StatusUnprocessableEntity, "invalid source")
		return
	}

	if parsed.Application() != s.opts.Application {
		http.Error(w, "application outside credential scope", http.StatusForbidden)
		return
	}

	s.publish(w, r, publication{
		mutation: store.Mutation{Application: s.opts.Application, Actor: s.opts.Actor, Operation: store.Create, YAML: body},
		status:   http.StatusCreated,
		location: applicationBase + "/" + url.PathEscape(s.opts.Application),
	})
}

// get serves the current source.
func (s *sourceRoutes) get(w http.ResponseWriter, r *http.Request) {
	current, err := s.opts.Repo.Current(r.Context(), s.opts.Application)
	if err != nil {
		s.writeReadError(w, err)
		return
	}

	w.Header().Set("ETag", revisionETag(current.Number))
	w.Header().Set("Content-Type", "application/yaml")
	_, _ = w.Write(current.YAML)
}

// head serves the revision of the current source without its body. It is the
// way a scoped operator learns the ETag for a patch.
func (s *sourceRoutes) head(w http.ResponseWriter, r *http.Request) {
	current, err := s.opts.Repo.Current(r.Context(), s.opts.Application)
	if err != nil {
		s.writeReadError(w, err)
		return
	}

	w.Header().Set("ETag", revisionETag(current.Number))
	w.Header().Set("Content-Type", "application/yaml")
	w.WriteHeader(http.StatusOK)
}

// replace publishes the request body as the next revision of the source. A
// PUT carries the complete source; a PATCH carries an override patch, which is
// merged into the current revision first and answers 204 without publishing
// when it changes no explicit override.
func (s *sourceRoutes) replace(w http.ResponseWriter, r *http.Request) {
	revision, ok := readIfMatch(w, r)
	if !ok {
		return
	}

	body, ok := readSourceBody(w, r)
	if !ok {
		return
	}

	if r.Method == http.MethodPatch {
		if body, ok = s.patch(w, r, revision, body); !ok {
			return
		}

		if body == nil {
			w.Header().Set("ETag", revisionETag(revision))
			w.WriteHeader(http.StatusNoContent)

			return
		}
	}

	parsed, err := source.Parse(body, 0)
	if err != nil {
		s.writeRejection(w, err, http.StatusUnprocessableEntity, "invalid source")
		return
	}

	if parsed.Application() != s.opts.Application {
		http.Error(w, "application outside credential scope", http.StatusForbidden)
		return
	}

	s.publish(w, r, publication{mutation: store.Mutation{
		Application: s.opts.Application, Actor: s.opts.Actor, Operation: store.Update, Expected: revision, YAML: body,
	}, status: http.StatusNoContent})
}

// patch merges an override patch into the current revision. It returns a nil
// body when the patch changed no explicit override, and ok false once it has
// answered the request with an error.
func (s *sourceRoutes) patch(w http.ResponseWriter, r *http.Request, revision int64, patch []byte) ([]byte, bool) {
	current, err := s.currentAt(r.Context(), revision)
	if err != nil {
		s.writePreconditionError(w, err)
		return nil, false
	}

	body, err := source.PatchOverrides(current.YAML, patch, s.allows)
	switch {
	case errors.Is(err, source.ErrPatchDenied):
		http.Error(w, "patch outside credential scope", http.StatusForbidden)
		return nil, false
	case err != nil:
		s.writeRejection(w, err, http.StatusUnprocessableEntity, "invalid override patch")
		return nil, false
	}

	return body, true
}

// rollback publishes a retained revision as the new head of the application.
func (s *sourceRoutes) rollback(w http.ResponseWriter, r *http.Request) {
	current, ok := readIfMatch(w, r)
	if !ok {
		return
	}

	target, ok := parseRevision(r.PathValue("revision"))
	if !ok {
		http.Error(w, "invalid target revision", http.StatusBadRequest)
		return
	}

	s.publish(w, r, publication{mutation: store.Mutation{
		Application: s.opts.Application, Actor: s.opts.Actor, Operation: store.Rollback, Expected: current, Target: target,
	}, status: http.StatusNoContent})
}

// remove publishes a tombstone for the application.
func (s *sourceRoutes) remove(w http.ResponseWriter, r *http.Request) {
	revision, ok := readIfMatch(w, r)
	if !ok {
		return
	}

	s.publish(w, r, publication{mutation: store.Mutation{
		Application: s.opts.Application, Actor: s.opts.Actor, Operation: store.Delete, Expected: revision,
	}, status: http.StatusNoContent})
}

// listVersions serves the retained history, newest first, as JSON.
func (s *sourceRoutes) listVersions(w http.ResponseWriter, r *http.Request) {
	versions, err := s.opts.Repo.ListVersions(r.Context(), s.opts.Application)
	if err != nil {
		s.writeReadError(w, err)
		return
	}

	writeJSON(w, struct {
		Versions []store.RevisionMetadata `json:"versions"`
	}{Versions: versions})
}

// version serves one retained revision: its source, or its metadata as JSON
// when it is a tombstone.
func (s *sourceRoutes) version(w http.ResponseWriter, r *http.Request) {
	number, ok := parseRevision(r.PathValue("revision"))
	if !ok {
		http.Error(w, "invalid revision", http.StatusBadRequest)
		return
	}

	version, err := s.opts.Repo.Version(r.Context(), s.opts.Application, number)
	if err != nil {
		s.writeReadError(w, err)
		return
	}

	w.Header().Set("ETag", revisionETag(version.Number))

	if version.Deleted {
		writeJSON(w, version.Metadata())
		return
	}

	w.Header().Set("Content-Type", "application/yaml")
	_, _ = w.Write(version.YAML)
}
