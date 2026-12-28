package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/embedded"
	"github.com/brambrist/ucs/remote"
)

func readHandler(reader ucs.Reader, scope ucs.Selector, token string) http.Handler {
	return readHandlerWithScopes(reader, map[ucs.Selector]struct{}{scope: {}}, token)
}

func readSelectorGrants(path string) (map[ucs.Selector]struct{}, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	var selectors []ucs.Selector
	if err := decoder.Decode(&selectors); err != nil || len(selectors) == 0 {
		return nil, errors.New("read selectors must be a nonempty JSON array")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, errors.New("unexpected data after read selectors")
	}
	scopes := make(map[ucs.Selector]struct{}, len(selectors))
	for _, selector := range selectors {
		if err := selector.Validate(); err != nil {
			return nil, err
		}
		if strings.Contains(selector.Application, "/") {
			return nil, errors.New("read selector application cannot contain a slash")
		}
		scopes[selector] = struct{}{}
	}
	return scopes, nil
}

// A nil scope map permits every selector after authentication.
func readHandlerWithScopes(reader ucs.Reader, scopes map[ucs.Selector]struct{}, token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if ready, ok := reader.(interface{ Ready() bool }); ok && !ready.Ready() {
			http.Error(w, "reader unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	expected := sha256.Sum256([]byte("Bearer " + token))
	mux.HandleFunc("GET /v1/config/{application}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		supplied := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if token == "" {
			host, _, err := net.SplitHostPort(r.Host)
			if err != nil {
				host = r.Host
			}
			if !net.ParseIP(strings.Trim(host, "[]")).IsLoopback() {
				http.Error(w, "loopback host required", http.StatusForbidden)
				return
			}
		}
		if token != "" && subtle.ConstantTimeCompare(supplied[:], expected[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		selector := ucs.Selector{Application: r.PathValue("application"), DC: query.Get("dc"), Zone: query.Get("zone"), Host: query.Get("host")}
		if err != nil || len(query["dc"]) > 1 || len(query["zone"]) > 1 || len(query["host"]) > 1 || strings.Contains(selector.Application, "/") || selector.Validate() != nil {
			http.Error(w, "invalid selector", http.StatusBadRequest)
			return
		}
		for name := range query {
			if name != "dc" && name != "zone" && name != "host" {
				http.Error(w, "invalid selector parameter", http.StatusBadRequest)
				return
			}
		}
		if _, allowed := scopes[selector]; token != "" && scopes != nil && !allowed {
			http.Error(w, "selector outside credential scope", http.StatusForbidden)
			return
		}
		resolve := reader.Resolve
		ctx := r.Context()
		if backend, ok := reader.(*embedded.Reader); ok && r.Header.Get("X-UCS-Timeout-Ms") != "" {
			raw := r.Header.Get("X-UCS-Timeout-Ms")
			ms, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || ms <= 0 || ms > int64((1<<63-1)/time.Millisecond) {
				http.Error(w, "invalid read deadline", http.StatusBadRequest)
				return
			}
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Duration(ms)*time.Millisecond)
			defer cancel()
			resolve = backend.ResolveOnce
		}
		snapshot, err := resolve(ctx, selector)
		if errors.Is(err, embedded.ErrMissing) || errors.Is(err, remote.ErrMissing) {
			http.Error(w, "configuration missing", http.StatusNotFound)
			return
		}
		if err != nil {
			http.Error(w, "configuration unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("ETag", fmt.Sprintf("\"r%d-%x\"", snapshot.Revision, sha256.Sum256(snapshot.YAML)))
		w.Header().Set("X-UCS-Revision", strconv.FormatUint(snapshot.Revision, 10))
		w.Header().Set("Content-Type", "application/yaml")
		http.ServeContent(w, r, "config.yaml", time.Time{}, bytes.NewReader(snapshot.YAML))
	})
	return mux
}
