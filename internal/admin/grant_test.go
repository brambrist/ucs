package admin

import (
	"strings"
	"testing"

	"github.com/brambrist/ucs"
)

// A grant can only ever match a change when its class is one a schema
// declares and a host grant names the host's zone.
func TestOverrideGrantValidate(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name  string
		grant OverrideGrant
		want  string // substring of the error
	}{
		{name: "global business", grant: OverrideGrant{Class: ClassBusiness}},
		{name: "system at a host", grant: OverrideGrant{Class: ClassSystem, DC: "east", Zone: "dev", Host: "worker-01"}},
		{name: "empty class", grant: OverrideGrant{}, want: `class "" must be "business" or "system"`},
		{name: "unknown class", grant: OverrideGrant{Class: "other"}, want: `class "other" must be "business" or "system"`},
		{name: "class is case-sensitive", grant: OverrideGrant{Class: "Business"}, want: `class "Business" must be "business" or "system"`},
		{name: "host without zone", grant: OverrideGrant{Class: ClassBusiness, Host: "worker-01"}, want: "a host grant requires its zone"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := test.grant.Validate()
			if test.want == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Validate() = %v, want an error containing %q", err, test.want)
			}
		})
	}
}

// A grant covers exactly its locality: every field left empty matches only an
// empty value, so a zone grant does not reach a host and a host grant does
// not reach its zone.
func TestPermitsExactLocality(t *testing.T) {
	t.Parallel()

	grants := []OverrideGrant{
		{Class: ClassBusiness},
		{Class: ClassSystem, Zone: "dc1"},
		{Class: ClassSystem, Zone: "dc1", Host: "worker-01", DC: "east"},
	}
	for _, test := range []struct {
		name     string
		selector ucs.Selector
		class    OverrideClass
		want     bool
	}{
		{name: "global business at the application", selector: ucs.Selector{Application: "checkout"}, class: ClassBusiness, want: true},
		{name: "system at the application", selector: ucs.Selector{Application: "checkout"}, class: ClassSystem, want: false},
		{name: "global business at a zone", selector: ucs.Selector{Application: "checkout", Zone: "dc1"}, class: ClassBusiness, want: false},
		{name: "system at the zone", selector: ucs.Selector{Application: "checkout", Zone: "dc1"}, class: ClassSystem, want: true},
		{name: "system at a host of the zone", selector: ucs.Selector{Application: "checkout", Zone: "dc1", Host: "worker-01"}, class: ClassSystem, want: false},
		{name: "system at the host of a DC", selector: ucs.Selector{Application: "checkout", DC: "east", Zone: "dc1", Host: "worker-01"}, class: ClassSystem, want: true},
		{name: "system at the zone of a DC", selector: ucs.Selector{Application: "checkout", DC: "east", Zone: "dc1"}, class: ClassSystem, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if got := permits(grants, test.selector, test.class); got != test.want {
				t.Fatalf("permits() = %v, want %v", got, test.want)
			}
		})
	}

	if permits(nil, ucs.Selector{Application: "checkout"}, ClassBusiness) || permits([]OverrideGrant{}, ucs.Selector{}, ClassBusiness) {
		t.Fatal("no grants permit a change")
	}
}
