package cache

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/brambrist/ucs"
)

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
type Live struct {
	mu                         sync.Mutex
	reader                     ucs.Reader
	entries                    map[ucs.Selector]*list.Element
	order                      list.List
	pending                    map[ucs.Selector]*flight
	maxEntries, maxBytes, used int
}

// NewLive returns a Live cache over reader that holds at most maxEntries
// snapshots and maxBytes of YAML in total; reader loads the misses.
func NewLive(reader ucs.Reader, maxEntries, maxBytes int) *Live {
	return &Live{reader: reader, maxEntries: maxEntries, maxBytes: maxBytes, entries: make(map[ucs.Selector]*list.Element), pending: make(map[ucs.Selector]*flight)}
}

func (c *Live) remove(e *list.Element) {
	x := e.Value.(entry)
	delete(c.entries, x.key)
	c.order.Remove(e)
	c.used -= len(x.value.YAML)
}

func (c *Live) put(key ucs.Selector, v ucs.Snapshot, at time.Time) {
	if len(v.YAML) > c.maxBytes {
		return
	}
	if old := c.entries[key]; old != nil {
		c.remove(old)
	}
	c.entries[key] = c.order.PushFront(entry{key, v, at.Add(30 * time.Second)})
	c.used += len(v.YAML)
	for c.order.Len() > c.maxEntries || c.used > c.maxBytes {
		c.remove(c.order.Back())
	}
}

// Publish atomically replaces all cached entries after successful startup or resync.
func (c *Live) Publish(set *WarmSet, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.invalidate("")
	for key, value := range set.entries {
		c.put(key, value, at)
	}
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
// fresh, and otherwise by loading it through the reader. Concurrent misses share
// one load, and a caller that waits for a load whose owner was canceled, or
// whose value was invalidated meanwhile, loads again on its own.
//
// Resolve returns the error of key.Validate for an invalid selector, the error
// of the load, or the error of ctx when it ends first.
func (c *Live) Resolve(ctx context.Context, key ucs.Selector) (ucs.Snapshot, error) {
	if err := key.Validate(); err != nil {
		return ucs.Snapshot{}, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return ucs.Snapshot{}, err
		}
		c.mu.Lock()
		if e := c.entries[key]; e != nil {
			x := e.Value.(entry)
			if time.Now().Before(x.expires) {
				c.order.MoveToFront(e)
				c.mu.Unlock()
				return clone(x.value), nil
			}
			c.remove(e)
		}
		f := c.pending[key]
		if f != nil {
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
		f = &flight{done: make(chan struct{})}
		c.pending[key] = f
		c.mu.Unlock()
		at := time.Now()
		f.value, f.err = c.reader.Resolve(ctx, key)
		c.mu.Lock()
		if !f.stale {
			delete(c.pending, key)
			if f.err == nil {
				c.put(key, f.value, at)
			}
		}
		close(f.done)
		c.mu.Unlock()
		if !f.stale {
			return clone(f.value), f.err
		}
	}
}
