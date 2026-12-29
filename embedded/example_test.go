package embedded_test

import (
	"context"
	"fmt"
	"log"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/embedded"
)

// --8<-- [start:open]

// ExampleOpen embeds the reader in a service that talks to MongoDB itself:
// the reader warms one selector before Open returns, keeps it current through
// a change stream, and resolves every later read from memory. Resolve retries
// a transient failure under the read policy of the Options; ResolveOnce makes
// exactly one attempt, for a caller that owns its retries. Close the reader
// before disconnecting the client.
//
// The example is compiled but not run: it needs a MongoDB replica set, since
// change streams and transactions require one. OpenServer is the same call for
// a service that serves every application.
func ExampleOpen() {
	ctx := context.Background()

	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://localhost:27017/?replicaSet=ucs"))
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = client.Disconnect(ctx) }()

	// A zero Options takes the defaults: the cache limits, a 30-second startup
	// deadline and the default read policy.
	reader, err := embedded.Open(ctx, client.Database("ucs"), ucs.Selector{Application: "checkout"}, embedded.Options{})
	if err != nil {
		log.Fatal(err)
	}
	defer reader.Close()

	snapshot, err := reader.Resolve(ctx, ucs.Selector{Application: "checkout", Zone: "dc1"})
	if err != nil {
		log.Fatal(err)
	}

	fmt.Printf("revision %d\n%s", snapshot.Revision, snapshot.YAML)
}

// --8<-- [end:open]
