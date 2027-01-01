package ucs_test

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/brambrist/ucs"
)

// --8<-- [start:failing-reader]

// failingOnce is a ucs.Reader whose storage fails once before it answers.
type failingOnce struct{ calls int }

func (r *failingOnce) Resolve(context.Context, ucs.Selector) (ucs.Snapshot, error) {
	r.calls++
	if r.calls == 1 {
		return ucs.Snapshot{}, ucs.ErrUnavailable
	}

	return ucs.Snapshot{Revision: 2, YAML: []byte("http: {retries: 3}\n")}, nil
}

// --8<-- [end:failing-reader]

// --8<-- [start:snapshot-lookup]

// ExampleSnapshot_Lookup reads one value out of a snapshot by property path:
// dots descend into mappings, brackets index sequences, and a quoted key in
// brackets names a key that holds punctuation. A parameter that is present
// and set to null is nil with found true; only a missing parameter is found
// false.
func ExampleSnapshot_Lookup() {
	snapshot := ucs.Snapshot{Revision: 3, YAML: []byte(`application: checkout
tags: [payments, api]
features: {coupons: true, legacy: null}
"logging.level": info
`)}

	value, found, _ := snapshot.Lookup("tags[0]")
	fmt.Printf("tags[0]: %q, found %v\n", value, found)

	value, found, _ = snapshot.Lookup("features.legacy")
	fmt.Printf("features.legacy: %v, found %v\n", value, found)

	_, found, _ = snapshot.Lookup("features.unknown")
	fmt.Printf("features.unknown: found %v\n", found)

	value, found, _ = snapshot.Lookup(`["logging.level"]`)
	fmt.Printf(`["logging.level"]: %v, found %v`, value, found)
	// Output:
	// tags[0]: "payments", found true
	// features.legacy: <nil>, found true
	// features.unknown: found false
	// ["logging.level"]: info, found true
}

// --8<-- [end:snapshot-lookup]

// --8<-- [start:with-read-policy]

// ExampleWithReadPolicy wraps a reader so that every Resolve call is bounded
// and retried under one policy. A zero policy is the default: three attempts
// within two seconds, each under its own deadline. A failure that wraps
// ucs.ErrUnavailable is retried; the read below succeeds on its second
// attempt. Wrap once, where the code that owns the retries lives, and not
// around every call.
func ExampleWithReadPolicy() {
	storage := &failingOnce{}

	reader, err := ucs.WithReadPolicy(storage, ucs.ReadPolicy{})
	if err != nil {
		fmt.Println(err)
		return
	}

	snapshot, err := reader.Resolve(context.Background(), ucs.Selector{Application: "checkout"})
	fmt.Printf("revision %d after %d attempts, err %v\n", snapshot.Revision, storage.calls, err)

	// Any other policy that Normalized rejects gives no reader at all.
	_, err = ucs.WithReadPolicy(storage, ucs.ReadPolicy{Timeout: time.Second})
	fmt.Printf("half a policy: %v", errors.Is(err, ucs.ErrInvalidReadPolicy))
	// Output:
	// revision 2 after 2 attempts, err <nil>
	// half a policy: true
}

// --8<-- [end:with-read-policy]

// --8<-- [start:read-policy-normalized]

// ExampleReadPolicy_Normalized turns a policy into the one to apply: the
// defaults for the zero value, and an error for a policy that would let an
// attempt outlast the call it belongs to. Every constructor that accepts a
// ReadPolicy normalizes it through this method.
func ExampleReadPolicy_Normalized() {
	defaults, err := (ucs.ReadPolicy{}).Normalized()
	fmt.Printf("defaults: timeout %s, attempt timeout %s, %d attempts, err %v\n",
		defaults.Timeout, defaults.AttemptTimeout, defaults.MaxAttempts, err)

	_, err = (ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: 2 * time.Second, MaxAttempts: 3}).Normalized()
	fmt.Println(err)
	fmt.Println(errors.Is(err, ucs.ErrInvalidReadPolicy))
	// Output:
	// defaults: timeout 2s, attempt timeout 600ms, 3 attempts, err <nil>
	// invalid read policy: attempt timeout 2s exceeds timeout 1s
	// true
}

// --8<-- [end:read-policy-normalized]

// --8<-- [start:selector-parents]

// ExampleSelector_Parents lists the scopes a selector inherits from, most
// specific first. A host in a zone of a data center inherits from its zone,
// then from the data center, then from the application; a selector with no
// scope inherits from nothing.
func ExampleSelector_Parents() {
	host := ucs.Selector{Application: "checkout", DC: "east", Zone: "dc1", Host: "worker-01"}
	for _, parent := range host.Parents() {
		fmt.Printf("%+v\n", parent)
	}

	fmt.Println(len(ucs.Selector{Application: "checkout"}.Parents()))
	// Output:
	// {Application:checkout DC:east Zone:dc1 Host:}
	// {Application:checkout DC:east Zone: Host:}
	// {Application:checkout DC: Zone: Host:}
	// 0
}

// --8<-- [end:selector-parents]
