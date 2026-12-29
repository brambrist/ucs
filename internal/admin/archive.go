package admin

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/brambrist/ucs/internal/archive"
	"github.com/brambrist/ucs/internal/store"
)

// ArchiveStore exports and restores the whole namespace.
type ArchiveStore interface {
	ExportNamespace(context.Context) (store.ArchiveSnapshot, error)
	RestoreNamespace(context.Context, store.ArchiveSnapshot) error
}

// ArchiveOptions configures the archive routes. The zero value registers
// nothing: a route is enabled only by its own credential.
type ArchiveOptions struct {
	// Store exports and restores the namespace.
	Store ArchiveStore
	// BackupToken is the bearer credential that enables GET /admin/v1/backup.
	BackupToken string
	// RestoreToken is the bearer credential that enables POST /admin/v1/restore.
	RestoreToken string
	// Logger receives the cause of failures that the client only sees as a
	// fixed text. Nil discards it.
	Logger *slog.Logger
}

// RegisterArchiveRoutes registers the namespace backup and restore routes,
// each only when that operation has its own credential.
func RegisterArchiveRoutes(mux *http.ServeMux, opts ArchiveOptions) {
	registerArchiveRoutes(&routeMux{mux: mux}, opts)
}

// registerArchiveRoutes is RegisterArchiveRoutes on a recording mux.
func registerArchiveRoutes(mux *routeMux, opts ArchiveOptions) {
	register := func(route Route, token string, handle func(http.ResponseWriter, *http.Request)) {
		if token == "" {
			return
		}

		credential := newCredential(token)

		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "private, no-store")

			if !requireToken(w, r, credential) {
				return
			}

			boundedWrite(w, r, opts.Logger, handle)
		})
	}
	register(Route{
		Method: http.MethodGet, Pattern: "/admin/v1/backup", Credential: CredentialBackup,
		Description: "Export the whole namespace as a UCS archive.",
	},
		opts.BackupToken, func(w http.ResponseWriter, r *http.Request) { backup(w, r, opts) })
	register(Route{
		Method: http.MethodPost, Pattern: "/admin/v1/restore", Credential: CredentialRestore,
		Description: "Replace the namespace with the UCS archive in the request body.",
	},
		opts.RestoreToken, func(w http.ResponseWriter, r *http.Request) { restore(w, r, opts) })
}

// backup serves the namespace as a UCS archive.
func backup(w http.ResponseWriter, r *http.Request, opts ArchiveOptions) {
	var data []byte

	snapshot, err := opts.Store.ExportNamespace(r.Context())
	if err == nil {
		data, err = archive.Encode(snapshot)
	}

	switch {
	case errors.Is(err, store.ErrArchiveTooLarge):
		http.Error(w, "namespace exceeds the archive size limit", http.StatusRequestEntityTooLarge)
	case err != nil:
		logError(opts.Logger, "backup failed", err)
		http.Error(w, "backup unavailable", http.StatusServiceUnavailable)
	default:
		w.Header().Set("Content-Type", "application/x-tar")
		_, _ = w.Write(data)
	}
}

// restore replaces the namespace with the archive in the request body. The
// body is bounded before it is decoded, so an oversized upload is cut off
// instead of being read to its end.
func restore(w http.ResponseWriter, r *http.Request, opts ArchiveOptions) {
	snapshot, err := archive.Decode(http.MaxBytesReader(w, r.Body, store.MaxArchiveBytes+1))
	switch {
	case errors.Is(err, store.ErrArchiveTooLarge), tooLarge(err):
		http.Error(w, "archive exceeds the size limit", http.StatusRequestEntityTooLarge)
		return
	case err != nil:
		logError(opts.Logger, "restore archive rejected", err)
		http.Error(w, "invalid archive", http.StatusUnprocessableEntity)

		return
	}

	switch err := opts.Store.RestoreNamespace(r.Context(), snapshot); {
	case errors.Is(err, store.ErrNamespacePopulated):
		http.Error(w, "restore destination is populated", http.StatusConflict)
	case errors.Is(err, store.ErrCommitIndeterminate):
		http.Error(w, indeterminateMessage(err), http.StatusServiceUnavailable)
	case err != nil:
		logError(opts.Logger, "restore failed", err)
		http.Error(w, "restore unavailable", http.StatusServiceUnavailable)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
