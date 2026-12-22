// Package ucs defines the read contract shared by embedded and network clients.
package ucs

import (
	"context"
	"errors"
	"fmt"
)

// Selector identifies an application and the optional scope of its overrides.
// Host requires Zone. Empty Zone selects application-wide settings.
type Selector struct {
	Application string
	DC          string
	Zone        string
	Host        string
}

// ErrInvalidSelector identifies a selector with missing required scope information.
var ErrInvalidSelector = errors.New("invalid selector")

// Validate checks whether the selector identifies a supported scope.
func (s Selector) Validate() error {
	if s.Application == "" {
		return fmt.Errorf("%w: application is required", ErrInvalidSelector)
	}
	if s.Host != "" && s.Zone == "" {
		return fmt.Errorf("%w: host requires zone", ErrInvalidSelector)
	}
	return nil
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
