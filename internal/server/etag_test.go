package server

import (
	"crypto/sha256"
	"fmt"
	"sync"
	"testing"

	"github.com/brambrist/ucs"
)

// digestETag is the ETag of a snapshot spelled out, the form clients hold.
func digestETag(snapshot ucs.Snapshot) string {
	return fmt.Sprintf(`"r%d-%x"`, snapshot.Revision, sha256.Sum256(snapshot.YAML))
}

// A snapshot served again at the same revision is not hashed again; the same
// YAML at another revision, or other YAML at the same revision, is another
// representation with its own ETag.
func TestETagMemo(t *testing.T) {
	t.Parallel()

	snapshot := served
	next := served
	next.Revision++
	other := served

	other.YAML = append(append([]byte(nil), snapshot.YAML...), '#')

	var memo etagMemo
	for range 3 {
		if got := memo.of(snapshot); got != digestETag(snapshot) {
			t.Fatalf("of() = %q, want %q", got, digestETag(snapshot))
		}
	}

	if memo.hashed != 1 {
		t.Fatalf("hashed %d time(s), want once for three reads of one snapshot", memo.hashed)
	}

	for _, representation := range []ucs.Snapshot{next, other, snapshot} {
		if got := memo.of(representation); got != digestETag(representation) {
			t.Fatalf("of() = %q, want %q", got, digestETag(representation))
		}
	}

	if memo.hashed != 3 || memo.held() != 3 {
		t.Fatalf("hashed %d time(s) and holds %d representations, want three each", memo.hashed, memo.held())
	}
}

// Past its budget the memo is flushed whole and stays correct. It only ever
// flushes when a document it does not hold arrives; what was flushed is hashed
// again when it comes back, and what is held is not.
func TestETagMemoBudget(t *testing.T) {
	t.Parallel()

	other := served
	other.YAML = []byte("application: other\n")
	third := served
	third.YAML = []byte("x: 1\n")

	var memo etagMemo

	memo.limit = len(served.YAML) + len(other.YAML) // holds exactly the first two
	memo.of(served)
	memo.of(other)

	if memo.hashed != 2 || memo.bytes != memo.limit {
		t.Fatalf("hashed %d time(s) holding %d bytes, want twice at the budget of %d", memo.hashed, memo.bytes, memo.limit)
	}
	// The third document does not fit next to the others: the memo is flushed
	// and holds it alone.
	memo.of(third)

	if memo.hashed != 3 || memo.bytes != len(third.YAML) || memo.held() != 1 {
		t.Fatalf("hashed %d time(s) holding %d representations of %d bytes, want the third alone", memo.hashed, memo.held(), memo.bytes)
	}

	memo.of(third)
	memo.of(other)
	memo.of(other)

	if memo.hashed != 4 || memo.bytes != len(third.YAML)+len(other.YAML) {
		t.Fatalf("hashed %d time(s) holding %d bytes, want the third remembered and the other hashed once", memo.hashed, memo.bytes)
	}

	memo.of(served)

	if memo.hashed != 5 {
		t.Fatalf("hashed %d time(s), want the flushed first document hashed again", memo.hashed)
	}
}

// One document larger than the whole budget is still memoized, alone.
func TestETagMemoOversizedDocument(t *testing.T) {
	t.Parallel()

	var memo etagMemo

	memo.limit = 8
	large := ucs.Snapshot{Revision: 1, YAML: make([]byte, 64)}
	memo.of(large)
	memo.of(large)

	if memo.hashed != 1 || memo.bytes != len(large.YAML) || memo.held() != 1 {
		t.Fatalf("hashed %d time(s), holds %d representations of %d bytes; want one of %d bytes",
			memo.hashed, memo.held(), memo.bytes, len(large.YAML))
	}
}

// Concurrent requests over one route share the memo safely.
func TestETagMemoConcurrent(t *testing.T) {
	t.Parallel()

	var (
		memo  etagMemo
		group sync.WaitGroup
	)
	for range 8 {
		group.Go(func() {
			for range 32 {
				if got := memo.of(served); got != digestETag(served) {
					t.Errorf("of() = %q, want %q", got, digestETag(served))
				}
			}
		})
	}

	group.Wait()

	if memo.held() != 1 {
		t.Fatalf("the memo holds %d representations, want one", memo.held())
	}
}
