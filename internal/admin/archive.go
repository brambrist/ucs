package admin

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"time"

	"github.com/brambrist/ucs/internal/archive"
	store "github.com/brambrist/ucs/internal/store/mongo"
)

type archiveStore interface {
	ExportNamespace(context.Context) (store.ArchiveSnapshot, error)
	RestoreNamespace(context.Context, store.ArchiveSnapshot) error
}

// RegisterArchiveRoutes enables each namespace-wide operation only when that
// operation has its own credential.
func RegisterArchiveRoutes(mux *http.ServeMux, db archiveStore, backupToken, restoreToken string) {
	register := func(pattern, token string, handler http.HandlerFunc) {
		if token == "" {
			return
		}
		expected := sha256.Sum256([]byte("Bearer " + token))
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "private, no-store")
			actual := sha256.Sum256([]byte(r.Header.Get("Authorization")))
			if subtle.ConstantTimeCompare(actual[:], expected[:]) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "authentication required", http.StatusUnauthorized)
				return
			}
			controller := http.NewResponseController(w)
			deadline := time.Now().Add(time.Minute)
			_ = controller.SetReadDeadline(deadline)
			_ = controller.SetWriteDeadline(deadline)
			ctx, cancel := context.WithDeadline(r.Context(), deadline)
			defer cancel()
			handler(w, r.WithContext(ctx))
		})
	}
	register("GET /admin/v1/backup", backupToken, func(w http.ResponseWriter, r *http.Request) {
		snapshot, err := db.ExportNamespace(r.Context())
		if err == nil {
			var data []byte
			data, err = archive.Encode(snapshot)
			if err == nil {
				w.Header().Set("Content-Type", "application/x-tar")
				_, _ = w.Write(data)
				return
			}
		}
		if errors.Is(err, store.ErrArchiveTooLarge) {
			http.Error(w, "namespace exceeds the archive size limit", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "backup unavailable", http.StatusServiceUnavailable)
	})
	register("POST /admin/v1/restore", restoreToken, func(w http.ResponseWriter, r *http.Request) {
		snapshot, err := archive.Decode(r.Body)
		if errors.Is(err, store.ErrArchiveTooLarge) {
			http.Error(w, "archive exceeds the size limit", http.StatusRequestEntityTooLarge)
			return
		}
		if err != nil {
			http.Error(w, "invalid archive", http.StatusUnprocessableEntity)
			return
		}
		err = db.RestoreNamespace(r.Context(), snapshot)
		if errors.Is(err, store.ErrNamespacePopulated) {
			http.Error(w, "restore destination is populated", http.StatusConflict)
			return
		}
		if err != nil {
			http.Error(w, "restore unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
