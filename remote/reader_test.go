package remote_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/remote"
)

func TestFetchRetryAndConditionalRead(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/config/checkout" || r.URL.Query().Get("zone") != "dc1" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("unexpected selector or authorization")
		}
		policy := ucs.DefaultReadPolicy()
		ms, err := strconv.ParseInt(r.Header.Get("X-UCS-Timeout-Ms"), 10, 64)
		if err != nil || ms <= 0 || ms > policy.AttemptTimeout.Milliseconds() {
			t.Error("wrong attempt deadline")
		}
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.Header().Set("ETag", `"rev2"`)
			w.Header().Set("X-UCS-Revision", "2")
			w.Header().Set("Content-Type", "application/yaml")
			_, _ = fmt.Fprintln(w, "enabled: true")
		case 3:
			if r.Header.Get("If-None-Match") != `"rev2"` {
				t.Error("expected conditional read")
			}
			w.WriteHeader(http.StatusNotModified)
		default:
			t.Error("unexpected retry")
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()
	reader, err := remote.New(server.URL, "test-token", ucs.DefaultReadPolicy())
	if err != nil {
		t.Fatal(err)
	}
	selector := ucs.Selector{Application: "checkout", Zone: "dc1"}
	snapshot, etag, unchanged, err := reader.Fetch(t.Context(), selector, "")
	if err != nil || unchanged || snapshot.Revision != 2 || string(snapshot.YAML) != "enabled: true\n" || etag != `"rev2"` {
		t.Fatalf("unexpected fetch: %+v %q %v %v", snapshot, etag, unchanged, err)
	}
	_, next, unchanged, err := reader.Fetch(t.Context(), selector, etag)
	if err != nil || !unchanged || next != etag || calls.Load() != 3 {
		t.Fatalf("unexpected conditional result: %q %v %v", next, unchanged, err)
	}
}
