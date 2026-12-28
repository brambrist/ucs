package admin

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/brambrist/ucs"
	store "github.com/brambrist/ucs/internal/store/mongo"
	"github.com/brambrist/ucs/source"
)

// OverrideGrant authorizes one class at one exact locality.
type OverrideGrant struct {
	Class string `json:"class"`
	DC    string `json:"dc,omitempty"`
	Zone  string `json:"zone,omitempty"`
	Host  string `json:"host,omitempty"`
}

// RegisterSourceRoutes authenticates one operator for one application.
// Nil grants permit full-source operations. A non-nil grant list permits only
// revision metadata and override patches. An empty list denies all edits.
func RegisterSourceRoutes(mux *http.ServeMux, repo *store.Repository, application, actor, token string, grants []OverrideGrant) {
	expected := sha256.Sum256([]byte("Bearer " + token))
	authorize := func(collection, allowScoped bool, handle http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "private, no-store")
			actual := sha256.Sum256([]byte(r.Header.Get("Authorization")))
			if token == "" || subtle.ConstantTimeCompare(actual[:], expected[:]) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "authentication required", http.StatusUnauthorized)
				return
			}
			if (!collection && r.PathValue("app") != application) || (grants != nil && !allowScoped) {
				http.Error(w, "operation outside credential scope", http.StatusForbidden)
				return
			}
			handle(w, r)
		}
	}
	registerLocalRoutes(mux, repo, application, actor, grants, authorize)
	mux.HandleFunc("POST /admin/v1/applications", authorize(true, false, func(w http.ResponseWriter, r *http.Request) {
		tags := r.Header.Values("If-None-Match")
		if len(tags) == 0 {
			http.Error(w, "If-None-Match is required", http.StatusPreconditionRequired)
			return
		}
		if len(tags) != 1 || tags[0] != "*" {
			http.Error(w, "expected If-None-Match: *", http.StatusPreconditionFailed)
			return
		}
		body, ok := readSourceBody(w, r)
		if !ok {
			return
		}
		parsed, err := source.Parse(body, 0)
		if err != nil {
			http.Error(w, "invalid source", http.StatusUnprocessableEntity)
			return
		}
		if parsed.Application() != application {
			http.Error(w, "application outside credential scope", http.StatusForbidden)
			return
		}
		location := "/admin/v1/applications/" + url.PathEscape(application)
		publish(w, r, repo, store.Mutation{
			Application: application, Actor: actor, Operation: store.Create, YAML: body,
		}, http.StatusCreated, location)
	}))
	mux.HandleFunc("GET /admin/v1/applications/{app}", authorize(false, false, func(w http.ResponseWriter, r *http.Request) {
		current, err := repo.Current(r.Context(), application)
		if writeReadError(w, err) {
			return
		}
		w.Header().Set("ETag", revisionETag(current.Number))
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(current.YAML)
	}))
	mux.HandleFunc("HEAD /admin/v1/applications/{app}", authorize(false, true, func(w http.ResponseWriter, r *http.Request) {
		current, err := repo.Current(r.Context(), application)
		if writeReadError(w, err) {
			return
		}
		w.Header().Set("ETag", revisionETag(current.Number))
		w.Header().Set("Content-Type", "application/yaml")
		w.WriteHeader(http.StatusOK)
	}))
	write := func(w http.ResponseWriter, r *http.Request) {
		revision := readIfMatch(w, r)
		if revision == 0 {
			return
		}
		body, ok := readSourceBody(w, r)
		if !ok {
			return
		}
		if r.Method == http.MethodPatch {
			current, err := repo.Current(r.Context(), application)
			if errors.Is(err, store.ErrMissing) || (err == nil && current.Number != revision) {
				http.Error(w, "revision precondition failed", http.StatusPreconditionFailed)
				return
			}
			if err != nil {
				http.Error(w, "source unavailable", http.StatusServiceUnavailable)
				return
			}
			body, err = source.PatchOverrides(current.YAML, body, func(selector ucs.Selector, class string) bool {
				return grants == nil || slices.Contains(grants, OverrideGrant{Class: class, DC: selector.DC, Zone: selector.Zone, Host: selector.Host})
			})
			if errors.Is(err, source.ErrPatchDenied) {
				http.Error(w, "patch outside credential scope", http.StatusForbidden)
				return
			}
			if err != nil {
				http.Error(w, "invalid override patch", http.StatusUnprocessableEntity)
				return
			}
			if body == nil {
				w.Header().Set("ETag", revisionETag(revision))
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}

		parsed, err := source.Parse(body, 0)
		if err != nil || parsed.Application() != application {
			http.Error(w, "invalid source for application", http.StatusUnprocessableEntity)
			return
		}
		publish(w, r, repo, store.Mutation{
			Application: application, Actor: actor, Operation: store.Update, Expected: revision, YAML: body,
		}, http.StatusNoContent, "")
	}
	mux.HandleFunc("PUT /admin/v1/applications/{app}", authorize(false, false, write))
	mux.HandleFunc("PATCH /admin/v1/applications/{app}", authorize(false, true, write))
	mux.HandleFunc("POST /admin/v1/applications/{app}/rollback/{revision}", authorize(false, false, func(w http.ResponseWriter, r *http.Request) {
		current := readIfMatch(w, r)
		if current == 0 {
			return
		}
		raw := r.PathValue("revision")
		target, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || target <= 0 || raw != strconv.FormatInt(target, 10) {
			http.Error(w, "invalid target revision", http.StatusBadRequest)
			return
		}
		publish(w, r, repo, store.Mutation{
			Application: application, Actor: actor, Operation: store.Rollback, Expected: current, Target: target,
		}, http.StatusNoContent, "")
	}))
	mux.HandleFunc("DELETE /admin/v1/applications/{app}", authorize(false, false, func(w http.ResponseWriter, r *http.Request) {
		revision := readIfMatch(w, r)
		if revision == 0 {
			return
		}
		publish(w, r, repo, store.Mutation{
			Application: application, Actor: actor, Operation: store.Delete, Expected: revision,
		}, http.StatusNoContent, "")
	}))
	mux.HandleFunc("GET /admin/v1/applications/{app}/versions", authorize(false, false, func(w http.ResponseWriter, r *http.Request) {
		versions, err := repo.ListVersions(r.Context(), application)
		if writeReadError(w, err) {
			return
		}
		writeJSON(w, struct {
			Versions []store.RevisionMetadata `json:"versions"`
		}{Versions: versions})
	}))
	mux.HandleFunc("GET /admin/v1/applications/{app}/versions/{revision}", authorize(false, false, func(w http.ResponseWriter, r *http.Request) {
		raw := r.PathValue("revision")
		number, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || number <= 0 || raw != strconv.FormatInt(number, 10) {
			http.Error(w, "invalid revision", http.StatusBadRequest)
			return
		}
		version, err := repo.Version(r.Context(), application, number)
		if writeReadError(w, err) {
			return
		}
		w.Header().Set("ETag", revisionETag(version.Number))
		if version.Deleted {
			writeJSON(w, version.Metadata())
			return
		}
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(version.YAML)
	}))
}

func publish(w http.ResponseWriter, r *http.Request, repo *store.Repository, mutation store.Mutation, status int, location string) {
	next, err := repo.Publish(r.Context(), mutation)
	if errors.Is(err, store.ErrConflict) {
		http.Error(w, "revision precondition failed", http.StatusPreconditionFailed)
		return
	}
	if errors.Is(err, store.ErrInvalidStorage) {
		http.Error(w, "configuration cannot be stored as BSON", http.StatusUnprocessableEntity)
		return
	}
	if errors.Is(err, store.ErrMissing) {
		http.Error(w, "target revision missing", http.StatusNotFound)
		return
	}
	if errors.Is(err, store.ErrTombstone) {
		http.Error(w, "cannot roll back to a tombstone", http.StatusUnprocessableEntity)
		return
	}
	if err != nil {
		http.Error(w, "publication unavailable", http.StatusServiceUnavailable)
		return
	}
	if location != "" {
		w.Header().Set("Location", location)
	}
	w.Header().Set("ETag", revisionETag(next))
	w.WriteHeader(status)
}

func writeReadError(w http.ResponseWriter, err error) bool {
	if errors.Is(err, store.ErrMissing) {
		http.Error(w, "source or revision missing", http.StatusNotFound)
	} else if err != nil {
		http.Error(w, "source unavailable", http.StatusServiceUnavailable)
	}
	return err != nil
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func readIfMatch(w http.ResponseWriter, r *http.Request) int64 {
	tags := r.Header.Values("If-Match")
	if len(tags) == 0 {
		http.Error(w, "If-Match is required", http.StatusPreconditionRequired)
		return 0
	}
	if len(tags) != 1 {
		http.Error(w, "expected one revision ETag", http.StatusPreconditionFailed)
		return 0
	}
	tag := tags[0]
	var revision int64
	if len(tag) >= len(`"r1"`) {
		revision, _ = strconv.ParseInt(tag[2:len(tag)-1], 10, 64)
	}
	if revision <= 0 || tag != revisionETag(revision) {
		http.Error(w, "expected a revision ETag", http.StatusPreconditionFailed)
		return 0
	}
	return revision
}

func readSourceBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, source.MaxSourceBytes))
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			http.Error(w, "source exceeds 16 MiB", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "could not read source", http.StatusBadRequest)
		}
		return nil, false
	}
	return body, true
}

func revisionETag(revision int64) string {
	return `"r` + strconv.FormatInt(revision, 10) + `"`
}
