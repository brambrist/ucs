package remote_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/remote"
)

// --8<-- [start:new]

// ExampleNew accepts a UCS service at an HTTPS address, or at a numeric
// loopback address over plain HTTP, and rejects every other address before it
// contacts anything. The token must be nonempty and free of whitespace, as a
// client could not otherwise send it in one Authorization header.
func ExampleNew() {
	for _, address := range []string{
		"https://ucs.example.com",
		"http://127.0.0.1:8080",
		"http://ucs.example.com",
		"https://user:pass@ucs.example.com",
	} {
		_, err := remote.New(address, "workload-credential", ucs.ReadPolicy{})
		fmt.Printf("%-40s %v\n", address, err)
	}
	// Output:
	// https://ucs.example.com                  <nil>
	// http://127.0.0.1:8080                    <nil>
	// http://ucs.example.com                   upstream must be an HTTPS URL or numeric loopback HTTP URL
	// https://user:pass@ucs.example.com        upstream must be an HTTPS URL or numeric loopback HTTP URL
}

// --8<-- [end:new]

// --8<-- [start:fetch]

// ExampleReader_Fetch reads a configuration from a UCS service and polls it
// with the ETag of the representation it holds: the service answers 304,
// unchanged, while that revision is current. Resolve is the same call without
// the ETag. A 404 is ucs.ErrMissing, which every reader of the module shares.
func ExampleReader_Fetch() {
	const (
		representation = "http: {retries: 3}\n"
		etag           = `"r7-5132493323a7214d08c411fdfe3fdf97f569b0794506cef8d66d0b3638713466"`
	)

	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/config/checkout" {
			http.Error(w, "configuration missing", http.StatusNotFound)
			return
		}

		w.Header().Set("Content-Type", "application/yaml")
		w.Header().Set("ETag", etag)
		w.Header().Set("X-UCS-Revision", "7")

		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}

		_, _ = fmt.Fprint(w, representation)
	}))
	defer service.Close()

	reader, err := remote.New(service.URL, "workload-credential", ucs.ReadPolicy{})
	if err != nil {
		fmt.Println(err)
		return
	}

	selector := ucs.Selector{Application: "checkout"}

	snapshot, served, unchanged, err := reader.Fetch(context.Background(), selector, "")
	fmt.Printf("fetched: revision %d, etag %s, unchanged %v, err %v\n%s", snapshot.Revision, served, unchanged, err, snapshot.YAML)

	_, served, unchanged, err = reader.Fetch(context.Background(), selector, served)
	fmt.Printf("polled: etag %s, unchanged %v, err %v\n", served, unchanged, err)

	_, err = reader.Resolve(context.Background(), ucs.Selector{Application: "absent"})
	fmt.Printf("absent: %v", errors.Is(err, ucs.ErrMissing))
	// Output:
	// fetched: revision 7, etag "r7-5132493323a7214d08c411fdfe3fdf97f569b0794506cef8d66d0b3638713466", unchanged false, err <nil>
	// http: {retries: 3}
	// polled: etag "r7-5132493323a7214d08c411fdfe3fdf97f569b0794506cef8d66d0b3638713466", unchanged true, err <nil>
	// absent: true
}

// --8<-- [end:fetch]

// ExampleNewWithOptions shows a dedicated transport for a test endpoint.
func ExampleNewWithOptions() {
	_, err := remote.NewWithOptions("https://test.example.org", "test-token", ucs.DefaultReadPolicy(), remote.Options{SkipTLSVerify: true})
	fmt.Println(err)
	// Output: <nil>
}
