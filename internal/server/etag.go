package server

import (
	"crypto/sha256"
	"fmt"
	"sync"

	"github.com/brambrist/ucs"
)

// maxMemoBytes bounds the YAML the ETag memo holds. Past it the memo is
// flushed rather than trimmed, which keeps it correct with no bookkeeping;
// it then holds at most one document again.
const maxMemoBytes = 16 << 20

// etagMemo remembers the ETag of the representations the read route served
// recently, by revision and by YAML. A warm reader keeps serving the same
// snapshot, and without the memo every request would hash the whole document
// again.
//
// The zero value is ready to use.
type etagMemo struct {
	mu sync.Mutex
	// seen holds, per revision, the ETag of every YAML served at it: the same
	// YAML at another revision is another representation.
	seen map[uint64]map[string]string
	// bytes is the size of the YAML held.
	bytes int
	// limit is the byte budget; zero selects maxMemoBytes.
	limit int
	// hashed counts the representations hashed, as opposed to remembered.
	hashed int
}

// of returns the ETag of snapshot: its revision and the digest of its YAML.
// A snapshot the memo already holds is not hashed again.
func (e *etagMemo) of(snapshot ucs.Snapshot) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	// The conversion inside a map index does not copy the YAML.
	if etag, ok := e.seen[snapshot.Revision][string(snapshot.YAML)]; ok {
		return etag
	}

	etag := fmt.Sprintf("\"r%d-%x\"", snapshot.Revision, sha256.Sum256(snapshot.YAML))
	e.remember(snapshot.Revision, string(snapshot.YAML), etag)
	e.hashed++

	return etag
}

// held is the number of representations the memo holds.
func (e *etagMemo) held() int {
	e.mu.Lock()
	defer e.mu.Unlock()

	var n int
	for _, revision := range e.seen {
		n += len(revision)
	}

	return n
}

// remember keeps etag for yaml at revision, flushing the memo first when the
// YAML it holds would otherwise exceed the budget. The caller holds the lock.
func (e *etagMemo) remember(revision uint64, yaml, etag string) {
	limit := e.limit
	if limit == 0 {
		limit = maxMemoBytes
	}

	if _, memoized := e.seen[revision][yaml]; !memoized {
		if e.bytes+len(yaml) > limit {
			clear(e.seen)
			e.bytes = 0
		}

		e.bytes += len(yaml)
	}

	if e.seen == nil {
		e.seen = map[uint64]map[string]string{}
	}

	if e.seen[revision] == nil {
		e.seen[revision] = map[string]string{}
	}

	e.seen[revision][yaml] = etag
}
