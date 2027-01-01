// Package cache owns bounded lazy snapshot caching and concurrent invalidation.
package cache

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
	"time"

	"github.com/brambrist/ucs"
)

// EntryTTL is how long a snapshot stays fresh in a Live cache. An entry that
// a Resolve loaded expires EntryTTL after its load started. An entry of a
// generation that Publish installed expires between EntryTTL and twice
// EntryTTL after the generation's timestamp, staggered by selector so that a
// whole generation does not expire, and load again, at once.
const EntryTTL = 30 * time.Second

type entry struct {
	key     ucs.Selector
	value   ucs.Snapshot
	expires time.Time
}

type flight struct {
	done  chan struct{}
	value ucs.Snapshot
	err   error
	stale bool
}

// Live owns one bounded LRU. The mutex serializes publication, invalidation
// and flight completion. Database reads always happen outside it.
//
// The zero value is not usable: call NewLive.
type Live struct {
	mu                         sync.Mutex
	reader                     ucs.Reader
	entries                    map[ucs.Selector]*list.Element
	order                      list.List
	pending                    map[ucs.Selector]*flight
	maxEntries, maxBytes, used int
}

// NewLive returns a Live cache over reader that holds at most maxEntries
// snapshots and maxBytes of YAML in total; reader loads the misses of
// Resolve, and ResolveWith names its own loader. It returns an error when
// either limit is below one.
func NewLive(reader ucs.Reader, maxEntries, maxBytes int) (*Live, error) {
	if maxEntries < 1 || maxBytes < 1 {
		return nil, fmt.Errorf("cache limits must be positive, got %d entries and %d bytes", maxEntries, maxBytes)
	}

	return &Live{
		reader: reader, maxEntries: maxEntries, maxBytes: maxBytes,
		entries: make(map[ucs.Selector]*list.Element), pending: make(map[ucs.Selector]*flight),
	}, nil
}

func (c *Live) remove(e *list.Element) {
	x := e.Value.(entry)
	delete(c.entries, x.key)
	c.order.Remove(e)
	c.used -= len(x.value.YAML)
}

func (c *Live) put(key ucs.Selector, v ucs.Snapshot, expires time.Time) {
	if len(v.YAML) > c.maxBytes {
		return
	}

	if old := c.entries[key]; old != nil {
		c.remove(old)
	}

	c.entries[key] = c.order.PushFront(entry{key, v, expires})

	c.used += len(v.YAML)
	for c.order.Len() > c.maxEntries || c.used > c.maxBytes {
		c.remove(c.order.Back())
	}
}

// Publish atomically replaces all cached entries with the generation set,
// staged at the time at. The entries expire across the EntryTTL that follows
// their own lifetime, staggered by selector.
func (c *Live) Publish(set *WarmSet, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.invalidate("")

	for key, value := range set.entries {
		c.put(key, value, at.Add(EntryTTL+stagger(key)))
	}
}

// stagger spreads the expiry of one published generation over EntryTTL. It
// depends on the selector alone, so that equal generations expire alike.
func stagger(key ucs.Selector) time.Duration {
	hash := fnv.New64a()
	for _, part := range []string{key.Application, key.DC, key.Zone, key.Host} {
		_, _ = hash.Write([]byte(part))
		_, _ = hash.Write([]byte{0})
	}

	return time.Duration(hash.Sum64() % uint64(EntryTTL))
}

// Invalidate drops every cached snapshot of the application app and marks the
// fills in flight for it as stale, so that their waiters load again instead of
// receiving a value read before the invalidation. An empty app invalidates
// every application.
func (c *Live) Invalidate(app string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.invalidate(app)
}

func (c *Live) invalidate(app string) {
	for k, e := range c.entries {
		if app == "" || app == k.Application {
			c.remove(e)
		}
	}

	for k, f := range c.pending {
		if app == "" || app == k.Application {
			f.stale = true

			delete(c.pending, k)
		}
	}
}

func clone(v ucs.Snapshot) ucs.Snapshot { v.YAML = bytes.Clone(v.YAML); return v }

// Resolve returns the snapshot for key: from the cache while its entry is
// fresh, and otherwise by loading it through the reader of NewLive. Concurrent
// misses share one load, and a caller that waits for a load whose owner was
// canceled, or whose value was invalidated meanwhile, loads again on its own.
//
// Resolve returns the error of key.Validate for an invalid selector, the error
// of the load, or the error of ctx when it ends first.
func (c *Live) Resolve(ctx context.Context, key ucs.Selector) (ucs.Snapshot, error) {
	return c.ResolveWith(ctx, key, c.reader)
}

// ResolveWith is Resolve with loader replacing the reader of NewLive for the
// load that this call starts. A call that joins a load in flight shares that
// load's result, whichever loader started it.
func (c *Live) ResolveWith(ctx context.Context, key ucs.Selector, loader ucs.Reader) (ucs.Snapshot, error) {
	if err := key.Validate(); err != nil {
		return ucs.Snapshot{}, err
	}

	for {
		if err := ctx.Err(); err != nil {
			return ucs.Snapshot{}, err
		}

		c.mu.Lock()
		if v, fresh := c.fresh(key); fresh {
			c.mu.Unlock()
			return v, nil
		}

		if f := c.pending[key]; f != nil {
			c.mu.Unlock()

			select {
			case <-ctx.Done():
				return ucs.Snapshot{}, ctx.Err()
			case <-f.done:
			}

			if f.stale || errors.Is(f.err, context.Canceled) || errors.Is(f.err, context.DeadlineExceeded) {
				continue
			}

			return clone(f.value), f.err
		}

		f := &flight{done: make(chan struct{})}
		c.pending[key] = f
		at := time.Now()
		c.mu.Unlock()

		f.value, f.err = loader.Resolve(ctx, key)
		c.settle(key, f, at)

		if !f.stale {
			return clone(f.value), f.err
		}
	}
}

// fresh returns a copy of the cached snapshot of key while its entry has not
// expired, moving the entry to the front of the order; an expired entry is
// dropped. The caller holds c.mu.
func (c *Live) fresh(key ucs.Selector) (ucs.Snapshot, bool) {
	e := c.entries[key]
	if e == nil {
		return ucs.Snapshot{}, false
	}

	x := e.Value.(entry)
	if !time.Now().Before(x.expires) {
		c.remove(e)
		return ucs.Snapshot{}, false
	}

	c.order.MoveToFront(e)

	return clone(x.value), true
}

// settle records the result of the load f of key, which started at at, and
// releases its waiters. A load that an invalidation marked stale stores
// nothing.
func (c *Live) settle(key ucs.Selector, f *flight, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !f.stale {
		delete(c.pending, key)

		if f.err == nil {
			c.put(key, f.value, at.Add(EntryTTL))
		}
	}

	close(f.done)
}
