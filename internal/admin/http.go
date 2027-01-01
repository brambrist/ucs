package admin

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/source"
)

// writeDeadline bounds one administration write or archive request: reading
// the body, the YAML work and the MongoDB transaction. The server's
// WriteTimeout is sized for reads, so without this extension a publication
// that took longer than a read would be reported as failed after it committed.
const writeDeadline = time.Minute

// maxValidationBytes bounds the validation text returned to a client, so that
// a message quoting a long key stays a short response.
const maxValidationBytes = 512

// applicationBase is the path of the application collection; every source
// route extends it.
const applicationBase = "/admin/v1/applications"

// SourceStore is the revision storage the source routes use: the current
// revision and the retained versions of an application, and validated
// publication. *store.Repository satisfies it.
type SourceStore interface {
	Current(ctx context.Context, app string) (store.Revision, error)
	Version(ctx context.Context, app string, number int64) (store.Revision, error)
	ListVersions(ctx context.Context, app string) ([]store.RevisionMetadata, error)
	Publish(ctx context.Context, mutation store.Mutation) (int64, error)
}

// SourceOptions configures the source routes of one operator credential. The
// zero value is safe: an empty Token never authenticates.
type SourceOptions struct {
	// Repo stores the application's revisions.
	Repo SourceStore
	// Application is the only application the routes serve.
	Application string
	// Actor is recorded as the author of every publication.
	Actor string
	// Token is the bearer credential the operator presents.
	Token string
	// FullSource permits every operation, including replacing the source,
	// deleting the application and reading its history.
	FullSource bool
	// Grants lists the override edits a scoped operator may make, one class at
	// one exact locality. An empty list denies every edit and leaves only
	// revision metadata and override patches reachable. It does not apply
	// when FullSource is set.
	Grants []OverrideGrant
	// Logger receives the cause of failures that the client only sees as a
	// fixed text. Nil discards it.
	Logger *slog.Logger
}

// RegisterSourceRoutes authenticates one operator for one application and
// registers the source, history, rollback and local-configuration routes under
// /admin/v1/applications. FullSource permits every operation; otherwise Grants
// authorizes individual override edits and an empty list denies all edits.
func RegisterSourceRoutes(mux *http.ServeMux, opts SourceOptions) {
	(&sourceRoutes{opts: opts, credential: newCredential(opts.Token)}).register(&routeMux{mux: mux})
}

// sourceRoutes is one operator's view of one application's source.
type sourceRoutes struct {
	opts       SourceOptions
	credential credential
}

// register registers the source, history, rollback and deletion routes, then
// the local-configuration routes. The allowScoped argument of the wrappers
// and the Scoped field of a route say the same thing: whether an operator
// narrowed to override grants may call the route.
func (s *sourceRoutes) register(mux *routeMux) {
	const item = applicationBase + "/{app}"
	mux.HandleFunc(Route{
		Method: http.MethodPost, Pattern: applicationBase, Credential: CredentialAdmin,
		Description: "Create the application with the first revision of its source.",
	},
		s.handleWrite(false, s.create))
	mux.HandleFunc(Route{
		Method: http.MethodGet, Pattern: item, Credential: CredentialAdmin,
		Description: "Serve the source of the current revision.",
	},
		s.handleRead(false, s.get))
	mux.HandleFunc(Route{
		Method: http.MethodHead, Pattern: item, Credential: CredentialAdmin, Scoped: true,
		Description: "Serve the revision of the current source, without the body.",
	},
		s.handleRead(true, s.head))
	mux.HandleFunc(Route{
		Method: http.MethodPut, Pattern: item, Credential: CredentialAdmin,
		Description: "Publish the request body as the next revision of the source.",
	},
		s.handleWrite(false, s.replace))
	mux.HandleFunc(Route{
		Method: http.MethodPatch, Pattern: item, Credential: CredentialAdmin, Scoped: true,
		Description: "Merge an override patch into the source and publish it as the next revision.",
	},
		s.handleWrite(true, s.replace))
	mux.HandleFunc(Route{
		Method: http.MethodPost, Pattern: item + "/rollback/{revision}", Credential: CredentialAdmin,
		Description: "Publish a retained revision as the new head.",
	},
		s.handleWrite(false, s.rollback))
	mux.HandleFunc(Route{
		Method: http.MethodDelete, Pattern: item, Credential: CredentialAdmin,
		Description: "Publish a tombstone: delete the application.",
	},
		s.handleWrite(false, s.remove))
	mux.HandleFunc(Route{
		Method: http.MethodGet, Pattern: item + "/versions", Credential: CredentialAdmin,
		Description: "List the retained history, newest first, as JSON.",
	},
		s.handleRead(false, s.listVersions))
	mux.HandleFunc(Route{
		Method: http.MethodGet, Pattern: item + "/versions/{revision}", Credential: CredentialAdmin,
		Description: "Serve one retained revision: its source, or its metadata when it is a tombstone.",
	},
		s.handleRead(false, s.version))
	s.registerLocal(mux)
}

// handleRead wraps a route that only reads with authentication and the scope
// check.
func (s *sourceRoutes) handleRead(allowScoped bool, handle http.HandlerFunc) http.HandlerFunc {
	return s.authorize(allowScoped, handle)
}

// handleWrite wraps a route that publishes with authentication, the scope
// check and the extended write deadline.
func (s *sourceRoutes) handleWrite(allowScoped bool, handle http.HandlerFunc) http.HandlerFunc {
	return s.authorize(allowScoped, func(w http.ResponseWriter, r *http.Request) {
		boundedWrite(w, r, s.opts.Logger, handle)
	})
}

// authorize requires the operator's bearer token and keeps a scoped operator
// off every route that allowScoped does not mark as reachable for it. A route
// that names {app} must name the configured application.
func (s *sourceRoutes) authorize(allowScoped bool, handle http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")

		if !requireToken(w, r, s.credential) {
			return
		}

		app := r.PathValue("app")
		if (app != "" && app != s.opts.Application) || (!s.opts.FullSource && !allowScoped) {
			http.Error(w, "operation outside credential scope", http.StatusForbidden)
			return
		}

		handle(w, r)
	}
}

// allows reports whether the operator may change class at the exact locality
// of selector: a full-source operator always may, a scoped one only under an
// exact grant.
func (s *sourceRoutes) allows(selector ucs.Selector, class string) bool {
	return s.opts.FullSource || permits(s.opts.Grants, selector, OverrideClass(class))
}

// currentAt reads the current revision. A positive revision is the revision
// the client saw: a head that has moved on, or an application that is gone,
// then fails with store.ErrConflict. Zero imposes no precondition.
func (s *sourceRoutes) currentAt(ctx context.Context, revision int64) (store.Revision, error) {
	current, err := s.opts.Repo.Current(ctx, s.opts.Application)
	if revision == 0 {
		return current, err
	}

	if errors.Is(err, store.ErrMissing) || (err == nil && current.Number != revision) {
		return store.Revision{}, store.ErrConflict
	}

	return current, err
}

// publication is one requested change and the response its confirmed commit
// gets.
type publication struct {
	mutation store.Mutation
	status   int
	location string
}

// publish commits the mutation and answers status with the ETag of the new
// revision. A failed publication is mapped to its HTTP status.
func (s *sourceRoutes) publish(w http.ResponseWriter, r *http.Request, p publication) {
	next, err := s.opts.Repo.Publish(r.Context(), p.mutation)
	if err != nil {
		s.writePublishError(w, err)
		return
	}

	if p.location != "" {
		w.Header().Set("Location", p.location)
	}

	w.Header().Set("ETag", revisionETag(next))
	w.WriteHeader(p.status)
}

// writePublishError maps a failed publication to its HTTP status. The client
// can act on a failed precondition, a deleted scope, a tombstone and a
// validation failure; an unconfirmed commit must be reconciled before any
// retry; everything else is only logged and reported as unavailable.
func (s *sourceRoutes) writePublishError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrCommitIndeterminate):
		http.Error(w, indeterminateMessage(err), http.StatusServiceUnavailable)
	case errors.Is(err, store.ErrConflict):
		http.Error(w, "revision precondition failed", http.StatusPreconditionFailed)
	case errors.Is(err, store.ErrScopeDeleted):
		http.Error(w, "configuration scope is deleted", http.StatusConflict)
	case errors.Is(err, store.ErrTombstone):
		http.Error(w, "cannot roll back to a tombstone", http.StatusUnprocessableEntity)
	case errors.Is(err, store.ErrInvalidStorage):
		http.Error(w, "configuration cannot be stored as BSON", http.StatusUnprocessableEntity)
	case errors.Is(err, store.ErrMissing):
		http.Error(w, "target revision missing", http.StatusNotFound)
	case errors.Is(err, source.ErrInvalidSource):
		http.Error(w, clientMessage(err), http.StatusUnprocessableEntity)
	case err != nil:
		logError(s.opts.Logger, "publication failed", err)
		http.Error(w, "publication unavailable", http.StatusServiceUnavailable)
	}
}

// indeterminateMessage tells the client that a retry must follow a fresh read
// of the head, naming the revision that may have been committed when the
// storage reported it.
func indeterminateMessage(err error) string {
	message := "commit outcome unknown; re-read the head before retrying"

	var commit *store.IndeterminateCommit
	if errors.As(err, &commit) {
		message += " (revision " + strconv.FormatInt(commit.Revision, 10) + " may be visible)"
	}

	return message
}

// writeReadError maps a failed storage read to its HTTP status.
func (s *sourceRoutes) writeReadError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrMissing):
		http.Error(w, "source or revision missing", http.StatusNotFound)
	case errors.Is(err, store.ErrScopeDeleted):
		http.Error(w, "configuration scope is deleted", http.StatusConflict)
	case err != nil:
		logError(s.opts.Logger, "source read failed", err)
		http.Error(w, "source unavailable", http.StatusServiceUnavailable)
	}
}

// writePreconditionError answers a read made with a revision precondition:
// 412 when the head no longer has that revision, otherwise the read's status.
func (s *sourceRoutes) writePreconditionError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrConflict) {
		http.Error(w, "revision precondition failed", http.StatusPreconditionFailed)
		return
	}

	s.writeReadError(w, err)
}

// writeRejection reports a request the application refuses with status. A
// source validation failure carries its message, which names the path and line
// at fault in the client's own document. Any other failure is logged and
// reported as fallback, so that no internal error text reaches the client.
func (s *sourceRoutes) writeRejection(w http.ResponseWriter, err error, status int, fallback string) {
	if errors.Is(err, source.ErrInvalidSource) {
		http.Error(w, clientMessage(err), status)
		return
	}

	logError(s.opts.Logger, "request rejected", err, "status", status)
	http.Error(w, fallback, status)
}

// writeYAML serves body as YAML at revision.
func (s *sourceRoutes) writeYAML(w http.ResponseWriter, revision int64, body []byte, err error) {
	if err != nil {
		s.writeReadError(w, err)
		return
	}

	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("ETag", revisionETag(revision))
	_, _ = w.Write(body)
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

// credential is the bearer credential of one operator, kept only as the
// digest of the Authorization header that presents it. The zero value never
// authenticates.
type credential struct {
	digest [sha256.Size]byte
	set    bool
}

func newCredential(token string) credential {
	return credential{digest: sha256.Sum256([]byte("Bearer " + token)), set: token != ""}
}

// presented reports whether r carries exactly this credential.
func (c credential) presented(r *http.Request) bool {
	actual := sha256.Sum256([]byte(r.Header.Get("Authorization")))
	return c.set && subtle.ConstantTimeCompare(actual[:], c.digest[:]) == 1
}

// requireToken answers 401 unless r presents the credential.
func requireToken(w http.ResponseWriter, r *http.Request, c credential) bool {
	if c.presented(r) {
		return true
	}

	w.Header().Set("WWW-Authenticate", "Bearer")
	http.Error(w, "authentication required", http.StatusUnauthorized)

	return false
}

// boundedWrite runs handle, a write, under one deadline of writeDeadline from
// now: it moves the connection's read and write deadlines to it and ends the
// request context at the same instant. A connection that cannot extend its
// deadlines is not an error; the request context carries the bound regardless.
func boundedWrite(w http.ResponseWriter, r *http.Request, logger *slog.Logger, handle http.HandlerFunc) {
	deadline := time.Now().Add(writeDeadline)
	controller := http.NewResponseController(w)

	var failures []error

	for _, extend := range []func(time.Time) error{controller.SetReadDeadline, controller.SetWriteDeadline} {
		if err := extend(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
			failures = append(failures, err)
		}
	}

	if err := errors.Join(failures...); err != nil {
		logError(logger, "could not extend the request deadlines", err)
	}

	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()

	handle(w, r.WithContext(ctx))
}

// logError records the cause of a failure that the client only sees as a
// fixed text. A nil logger discards it.
func logError(logger *slog.Logger, message string, err error, attributes ...any) {
	if logger != nil {
		logger.Error(message, append(attributes, "error", err)...)
	}
}

// clientMessage renders a source validation failure for the client: its
// message with whitespace collapsed, cut to maxValidationBytes.
func clientMessage(err error) string {
	text := strings.Join(strings.Fields(err.Error()), " ")
	if len(text) <= maxValidationBytes {
		return text
	}

	end := maxValidationBytes
	for !utf8.RuneStart(text[end]) {
		end--
	}

	return text[:end]
}

// readIfMatch parses the revision named by the If-Match ETag. It answers 428
// when the header is absent and 412 when it is not exactly one revision ETag;
// ok is false once it has answered the request.
func readIfMatch(w http.ResponseWriter, r *http.Request) (int64, bool) {
	tags := r.Header.Values("If-Match")
	if len(tags) == 0 {
		http.Error(w, "If-Match is required", http.StatusPreconditionRequired)
		return 0, false
	}

	revision, ok := parseRevisionETag(tags[0])
	if len(tags) != 1 || !ok {
		http.Error(w, "expected a revision ETag", http.StatusPreconditionFailed)
		return 0, false
	}

	return revision, true
}

// readSourceBody reads the request body, which must not exceed the source size
// limit. It answers 413 or 400 itself; ok is false once it has.
func readSourceBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, source.MaxSourceBytes))
	if err != nil {
		if tooLarge(err) {
			http.Error(w, fmt.Sprintf("source exceeds %d MiB", source.MaxSourceBytes>>20), http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "could not read source", http.StatusBadRequest)
		}

		return nil, false
	}

	return body, true
}

// tooLarge reports whether err is the read limit of http.MaxBytesReader.
func tooLarge(err error) bool {
	var limit *http.MaxBytesError
	return errors.As(err, &limit)
}

// parseRevision parses the canonical decimal of a positive revision number.
func parseRevision(raw string) (int64, bool) {
	revision, err := strconv.ParseInt(raw, 10, 64)
	return revision, err == nil && revision > 0 && raw == strconv.FormatInt(revision, 10)
}

// revisionETag is the ETag of a revision.
func revisionETag(revision int64) string {
	return `"r` + strconv.FormatInt(revision, 10) + `"`
}

// parseRevisionETag parses the revision of an ETag that revisionETag rendered.
func parseRevisionETag(tag string) (int64, bool) {
	if len(tag) < len(`"r1"`) || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return 0, false
	}

	revision, err := strconv.ParseInt(tag[2:len(tag)-1], 10, 64)

	return revision, err == nil && revision > 0 && tag == revisionETag(revision)
}
