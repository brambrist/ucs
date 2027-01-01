// Package ucs defines the read contract shared by embedded and network clients.
package ucs

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Selector identifies an application and the optional scope of its overrides.
// Host requires Zone. Empty Zone selects application-wide settings.
type Selector struct {
	Application string
	DC          string
	Zone        string
	Host        string
}

// ErrInvalidSelector identifies a selector with missing required scope information or with an application name that is not valid.
var ErrInvalidSelector = errors.New("invalid selector")

// ErrMissing reports that the requested application or revision does not
// exist. The store and the embedded and remote readers all return this one
// value, so callers test for it with a single errors.Is.
var ErrMissing = errors.New("configuration or revision does not exist")

// Validate checks whether the selector identifies a supported scope.
//
// The application must be a valid application name, and a host requires the
// zone it is in. An application name is nonempty, is neither "." nor ".." and
// contains no slash, so that it is always one path segment of the read API
// and one key of the store. This is the only rule for application names in
// UCS: a source declares one, a reader selects one and the service serves one
// through the same validation.
func (s Selector) Validate() error {
	if s.Application == "" {
		return fmt.Errorf("%w: application is required", ErrInvalidSelector)
	}

	if !validApplicationName(s.Application) {
		return fmt.Errorf("%w: application %q is not a valid name: it must not be %q or %q or contain a slash", ErrInvalidSelector, s.Application, ".", "..")
	}

	if s.Host != "" && s.Zone == "" {
		return fmt.Errorf("%w: host requires zone", ErrInvalidSelector)
	}

	return nil
}

func validApplicationName(name string) bool {
	return name != "." && name != ".." && !strings.Contains(name, "/")
}

// Parents returns the selectors that s inherits from, most specific first: the
// zone above a host, the DC above a zone, and finally the application. A host
// in a zone of a DC therefore yields its zone, its DC and the application. A
// selector with no overrides has no parents.
func (s Selector) Parents() []Selector {
	var parents []Selector
	if s.Host != "" {
		parents = append(parents, Selector{Application: s.Application, DC: s.DC, Zone: s.Zone})
	}

	if s.Zone != "" {
		parents = append(parents, Selector{Application: s.Application, DC: s.DC})
	}

	if s.DC != "" {
		parents = append(parents, Selector{Application: s.Application})
	}

	return parents
}

// Snapshot contains a caller-owned copy of the resolved YAML from one revision.
type Snapshot struct {
	Revision uint64
	YAML     []byte
}

// Reader resolves a selector, using the warmed cache and loading misses on demand.
type Reader interface {
	Resolve(context.Context, Selector) (Snapshot, error)
}

// SingleAttemptReader resolves a selector in exactly one attempt. The caller
// owns retries and bounds the attempt with the context, which is how a server
// honors a forwarded deadline instead of applying its own read policy.
type SingleAttemptReader interface {
	ResolveOnce(context.Context, Selector) (Snapshot, error)
}
