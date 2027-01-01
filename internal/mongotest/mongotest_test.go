package mongotest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
)

func TestMember(t *testing.T) {
	for host, want := range map[string]string{
		"127.0.0.1:27018": "localhost:27018",
		"localhost:27019": "localhost:27019",
		"[::1]:27018":     "localhost:27018",
		"example.com":     "localhost:27017",
	} {
		if got := member(host); got != want {
			t.Errorf("member(%q) = %q, want %q", host, got, want)
		}
	}
}

func TestFailpoints(t *testing.T) {
	for value, want := range map[string]bool{"1": true, "0": false, "true": false, "": false} {
		t.Setenv(failpointsEnv, value)

		if got := Failpoints(t); got != want {
			t.Errorf("Failpoints() with %s=%q = %v, want %v", failpointsEnv, value, got, want)
		}
	}
}

func TestClientOptions(t *testing.T) {
	opts, err := clientOptions("mongodb://127.0.0.1:27018/?replicaSet=ucs-test", []Option{RetryReads(false)})
	if err != nil {
		t.Fatal(err)
	}

	if hosts, name := opts.Hosts, opts.ReplicaSet; len(hosts) != 1 || hosts[0] != "127.0.0.1:27018" || name == nil || *name != "ucs-test" {
		t.Fatalf("hosts = %v, replica set = %v, want one host and the replica-set name", hosts, name)
	}

	if opts.RetryReads == nil || *opts.RetryReads {
		t.Fatal("RetryReads(false) was not applied")
	}

	if _, err := clientOptions("mongodb://", nil); err == nil {
		t.Fatal("clientOptions accepted a URI without a host")
	}
}

func TestAlreadyInitialized(t *testing.T) {
	initialized := mongo.CommandError{Code: 23, Message: "already initialized"}
	for _, test := range []struct {
		err  error
		want bool
	}{
		{initialized, true},
		{fmt.Errorf("run: %w", initialized), true},
		{mongo.CommandError{Code: 76}, false},
		{errors.New("already initialized"), false},
		{nil, false},
	} {
		if got := alreadyInitialized(test.err); got != test.want {
			t.Errorf("alreadyInitialized(%v) = %v, want %v", test.err, got, test.want)
		}
	}
}

// awaitPrimary only talks to the server through the two closures, so its
// election, race and timeout handling runs without MongoDB.
func TestAwaitPrimary(t *testing.T) {
	const name = "ucs-test"

	primary := replicaSetState{SetName: name, IsWritablePrimary: true}

	electing := replicaSetState{SetName: name}
	for _, test := range []struct {
		name          string
		replies       []replicaSetState // hello replies in order; the last one repeats
		helloErr      error
		initiateErr   error
		wantInitiated int
		wantErr       string // substring of the error; empty expects success
	}{
		{name: "already a primary", replies: []replicaSetState{primary}},
		{name: "initiates then waits for the election", replies: []replicaSetState{{}, electing, primary}, wantInitiated: 1},
		{name: "foreign replica set", replies: []replicaSetState{{SetName: "rs0", IsWritablePrimary: true}}, wantErr: `belongs to replica set "rs0", but the connection string names "ucs-test"`},
		{name: "initiate fails", replies: []replicaSetState{{}}, initiateErr: errors.New("not started with --replSet"), wantInitiated: 1, wantErr: "initiate replica set: not started with --replSet"},
		{name: "hello fails", helloErr: errors.New("connection refused"), wantErr: "hello: connection refused"},
		{name: "never a primary", replies: []replicaSetState{electing}, wantErr: "waiting for a writable primary"},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls, initiated := 0, 0
			hello := func(context.Context) (replicaSetState, error) {
				var reply replicaSetState
				if len(test.replies) > 0 {
					reply = test.replies[min(calls, len(test.replies)-1)]
				}

				calls++

				return reply, test.helloErr
			}
			initiate := func(context.Context) error {
				initiated++
				return test.initiateErr
			}

			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()

			err := awaitPrimary(ctx, name, hello, initiate, time.Millisecond)
			switch {
			case test.wantErr == "" && err != nil:
				t.Fatalf("awaitPrimary() = %v, want nil", err)
			case test.wantErr != "" && (err == nil || !strings.Contains(err.Error(), test.wantErr)):
				t.Fatalf("awaitPrimary() = %v, want an error containing %q", err, test.wantErr)
			}

			if initiated != test.wantInitiated {
				t.Fatalf("replica set initiated %d times, want %d", initiated, test.wantInitiated)
			}

			if test.name == "never a primary" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("awaitPrimary() = %v, want it to wrap the deadline error", err)
			}
		})
	}
}
