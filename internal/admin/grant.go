package admin

import (
	"errors"
	"fmt"
	"slices"

	"github.com/brambrist/ucs"
)

// OverrideClass is the class of configuration options that a grant covers. A
// schema declares the class of every overridable field.
type OverrideClass string

// The classes a schema field can declare, and therefore the classes a grant
// can name.
const (
	ClassBusiness OverrideClass = "business"
	ClassSystem   OverrideClass = "system"
)

// OverrideGrant authorizes one class at one exact locality. DC, Zone and Host
// must all match the selector of a change; a field left empty matches an empty
// value, so the zero locality is the application-wide scope.
type OverrideGrant struct {
	Class OverrideClass `json:"class"`
	DC    string        `json:"dc,omitempty"`
	Zone  string        `json:"zone,omitempty"`
	Host  string        `json:"host,omitempty"`
}

// Validate reports whether grant can ever match a change: its class must be
// one a schema can declare, and a host grant must name the host's zone, since
// a selector with a host always carries its zone.
func (g OverrideGrant) Validate() error {
	if g.Class != ClassBusiness && g.Class != ClassSystem {
		return fmt.Errorf("class %q must be %q or %q", g.Class, ClassBusiness, ClassSystem)
	}

	if g.Host != "" && g.Zone == "" {
		return errors.New("a host grant requires its zone")
	}

	return nil
}

// permits reports whether grants cover a change to class at the exact
// locality of selector.
func permits(grants []OverrideGrant, selector ucs.Selector, class OverrideClass) bool {
	return slices.Contains(grants, OverrideGrant{Class: class, DC: selector.DC, Zone: selector.Zone, Host: selector.Host})
}
