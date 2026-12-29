package source_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/source"
)

// --8<-- [start:checkout-source]

// checkout is a small but complete source: a schema with defaults, an
// override at a zone, and one at a host of that zone.
const checkout = `apiVersion: ucs/v1
application: checkout
schema:
  http:
    type: object
    default: {timeoutMs: 1000, retries: 1}
    properties:
      retries:
        type: integer
        class: system
        default: 1
      timeoutMs:
        type: integer
        class: system
        default: 1000
  features:
    type: object
    default: {coupons: false}
    properties:
      coupons:
        type: boolean
        class: business
        default: false
overrides:
  zones:
    dc1:
      http: {retries: 3}
  hosts:
    dc1:
      worker-01:
        http: {timeoutMs: 500}
`

// --8<-- [end:checkout-source]

// --8<-- [start:parse]

// ExampleParse validates a source once. The returned Source is one immutable
// revision: it resolves every scope of the application and reads the YAML no
// more. The revision number is the caller's to give, 7 here, and comes back
// in every snapshot the Source resolves.
func ExampleParse() {
	src, err := source.Parse([]byte(checkout), 7)
	if err != nil {
		fmt.Println(err)
		return
	}

	snapshot, err := src.Resolve(context.Background(), ucs.Selector{Application: src.Application()})
	fmt.Printf("revision %d, err %v\n", snapshot.Revision, err)

	// An invalid document names the path and the line at fault, in the
	// client's own text, and wraps source.ErrInvalidSource.
	_, err = source.Parse([]byte("apiVersion: ucs/v1\napplication: checkout\nschema:\n  http: {type: decimal}\n"), 7)
	fmt.Println(err)
	fmt.Println(errors.Is(err, source.ErrInvalidSource))
	// Output:
	// revision 7, err <nil>
	// invalid source document: line 4: schema.http.type: unsupported type "decimal"
	// true
}

// --8<-- [end:parse]

// --8<-- [start:resolve]

// ExampleSource_Resolve returns the effective values of one scope: the
// defaults, what the scope inherits from the scopes above and its own
// overrides, merged. A host inherits from its zone, and a zone from the
// application. The snapshot holds values only: no schema, no descriptions.
func ExampleSource_Resolve() {
	src, err := source.Parse([]byte(checkout), 7)
	if err != nil {
		fmt.Println(err)
		return
	}

	for _, selector := range []ucs.Selector{
		{Application: "checkout"},
		{Application: "checkout", Zone: "dc1"},
		{Application: "checkout", Zone: "dc1", Host: "worker-01"},
	} {
		snapshot, err := src.Resolve(context.Background(), selector)
		if err != nil {
			fmt.Println(err)
			return
		}

		fmt.Printf("--- zone %q host %q\n%s", selector.Zone, selector.Host, snapshot.YAML)
	}
	// Output:
	// --- zone "" host ""
	// features:
	//     coupons: false
	// http:
	//     retries: 1
	//     timeoutMs: 1000
	// --- zone "dc1" host ""
	// features:
	//     coupons: false
	// http:
	//     retries: 3
	//     timeoutMs: 1000
	// --- zone "dc1" host "worker-01"
	// features:
	//     coupons: false
	// http:
	//     retries: 3
	//     timeoutMs: 500
}

// --8<-- [end:resolve]

// --8<-- [start:provenance]

// ExampleSource_Provenance reports where a parameter takes its value from at
// one scope: the effective value, the value overridden at the scope itself,
// the value inherited from the scope directly above, and the scope that
// supplies the parameter. The host overrides only timeoutMs, so its retries
// still come from the zone.
func ExampleSource_Provenance() {
	src, err := source.Parse([]byte(checkout), 7)
	if err != nil {
		fmt.Println(err)
		return
	}

	for _, selector := range []ucs.Selector{
		{Application: "checkout", Zone: "dc1"},
		{Application: "checkout", Zone: "dc1", Host: "worker-01"},
	} {
		info, err := src.Provenance(context.Background(), selector, "http.retries")
		if err != nil {
			fmt.Println(err)
			return
		}

		fmt.Printf("zone %q host %q: retries %v, overridden here %v, inherited %v, from %+v\n",
			selector.Zone, selector.Host, info.Effective.Value, info.Local.Present, info.Inherited.Value, *info.Source)
	}
	// Output:
	// zone "dc1" host "": retries 3, overridden here true, inherited 1, from {Scope:zone DC: Zone:dc1 Host:}
	// zone "dc1" host "worker-01": retries 3, overridden here false, inherited 3, from {Scope:zone DC: Zone:dc1 Host:}
}

// --8<-- [end:provenance]
