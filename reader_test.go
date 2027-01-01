package ucs_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/embedded"
	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/remote"
)

func TestSelectorValidate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		selector ucs.Selector
		valid    bool
	}{
		{"global", ucs.Selector{Application: "checkout"}, true},
		{"zone", ucs.Selector{Application: "checkout", Zone: "dc1"}, true},
		{"host in zone", ucs.Selector{Application: "checkout", Zone: "dc1", Host: "worker"}, true},
		{"empty", ucs.Selector{}, false},
		{"zone without application", ucs.Selector{Zone: "dc1"}, false},
		{"host without zone", ucs.Selector{Application: "checkout", Host: "worker"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := tt.selector.Validate()
			if tt.valid && err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}

			if !tt.valid && !errors.Is(err, ucs.ErrInvalidSelector) {
				t.Fatalf("got %v, want ErrInvalidSelector", err)
			}
		})
	}
}

// An application name is one path segment of the read API and one key of the
// store; sources, readers and the service validate it through this one rule.
func TestSelectorValidateApplicationName(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		application string
		valid       bool
	}{
		{"plain", "checkout", true},
		{"dotted", "checkout.v2", true},
		{"with spaces", "order service", true},
		{"non-ASCII", "касса", true},
		{"empty", "", false},
		{"dot", ".", false},
		{"dot-dot", "..", false},
		{"slash", "team/checkout", false},
		{"leading slash", "/checkout", false},
		{"trailing slash", "checkout/", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := ucs.Selector{Application: tc.application, Zone: "dc1"}.Validate()
			if tc.valid && err != nil {
				t.Fatalf("valid name rejected: %v", err)
			}

			if !tc.valid && !errors.Is(err, ucs.ErrInvalidSelector) {
				t.Fatalf("got %v, want ErrInvalidSelector", err)
			}
		})
	}
}

func TestSelectorParents(t *testing.T) {
	t.Parallel()

	app := ucs.Selector{Application: "checkout"}
	for _, tt := range []struct {
		name     string
		selector ucs.Selector
		parents  []ucs.Selector
	}{
		{
			"host in a zone of a DC",
			ucs.Selector{Application: "checkout", DC: "dc01", Zone: "dc1", Host: "worker-01"},
			[]ucs.Selector{{Application: "checkout", DC: "dc01", Zone: "dc1"}, {Application: "checkout", DC: "dc01"}, app},
		},
		{
			"host in an application-level zone",
			ucs.Selector{Application: "checkout", Zone: "dc1", Host: "worker-01"},
			[]ucs.Selector{{Application: "checkout", Zone: "dc1"}, app},
		},
		{
			"zone of a DC",
			ucs.Selector{Application: "checkout", DC: "dc01", Zone: "dc1"},
			[]ucs.Selector{{Application: "checkout", DC: "dc01"}, app},
		},
		{"application-level zone", ucs.Selector{Application: "checkout", Zone: "dc1"}, []ucs.Selector{app}},
		{"DC", ucs.Selector{Application: "checkout", DC: "dc01"}, []ucs.Selector{app}},
		{"application", app, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.selector.Parents(); !slices.Equal(got, tt.parents) {
				t.Fatalf("Parents() = %v, want %v", got, tt.parents)
			}
		})
	}
}

// The store and both readers must return one shared value: a caller may test
// the error against whichever package it happens to import.
func TestErrMissingIsShared(t *testing.T) {
	t.Parallel()

	for name, err := range map[string]error{"store": store.ErrMissing, "embedded": embedded.ErrMissing, "remote": remote.ErrMissing} {
		if err != ucs.ErrMissing { //nolint:errorlint // identity is the point: a separate value that merely wraps ucs.ErrMissing must fail this test
			t.Errorf("%s.ErrMissing is a different value than ucs.ErrMissing", name)
		}
	}

	for _, from := range map[string]error{"store": store.ErrMissing, "embedded": embedded.ErrMissing, "remote": remote.ErrMissing} {
		wrapped := fmt.Errorf("resolve: %w", from)
		if !errors.Is(wrapped, ucs.ErrMissing) || !errors.Is(wrapped, store.ErrMissing) || !errors.Is(wrapped, embedded.ErrMissing) || !errors.Is(wrapped, remote.ErrMissing) {
			t.Errorf("a wrapped error from %s is not recognized through every package's ErrMissing", from)
		}
	}
}
