package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/brambrist/ucs"
)

// ScanCurrent emits validated resolved snapshots from one consistent source view.
// It emits one entry for each live application and each explicitly configured scope,
// calls emit synchronously, and stops on its first error.
type ScanCurrent func(ctx context.Context, emit func(ucs.Selector, ucs.Snapshot) error) error

// WarmSet is one private startup generation, handed to the live cache on
// success. The zero value is an empty generation.
type WarmSet struct {
	entries map[ucs.Selector]ucs.Snapshot
	all     bool
	used    int
}

// WarmServer stages the full scan privately. Limits cover entry count and
// YAML payload bytes. It returns the error of scan, of an invalid selector or
// snapshot limit, or of ctx when ctx ends, with a nil set.
func WarmServer(ctx context.Context, scan ScanCurrent, maxEntries, maxBytes int) (*WarmSet, error) {
	if scan == nil || maxEntries < 1 || maxBytes < 1 {
		return nil, errors.New("server warmup requires a scanner and positive cache limits")
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	set := &WarmSet{entries: make(map[ucs.Selector]ucs.Snapshot), all: true}
	if err := set.refresh(ctx, scan, maxEntries, maxBytes); err != nil {
		return nil, err
	}

	return set, nil
}

// Refresh returns the generation that follows set: it keeps every staged view
// of the applications that apps does not name and stages the applications it
// names again through scan. set is left as it is, so a scan that fails or is
// interrupted leaves the generation in use intact; Refresh then returns the
// error with a nil set.
func (set *WarmSet) Refresh(ctx context.Context, apps map[string]struct{}, scan ScanCurrent, maxEntries, maxBytes int) (*WarmSet, error) {
	next := &WarmSet{entries: make(map[ucs.Selector]ucs.Snapshot, len(set.entries)), all: set.all}
	for key, v := range set.entries {
		if _, affected := apps[key.Application]; affected {
			continue
		}

		next.entries[key] = v
		next.used += len(v.YAML)
	}

	if err := next.refresh(ctx, scan, maxEntries, maxBytes); err != nil {
		return nil, err
	}

	return next, nil
}

func (set *WarmSet) refresh(ctx context.Context, scan ScanCurrent, maxEntries, maxBytes int) error {
	err := scan(ctx, func(s ucs.Selector, v ucs.Snapshot) error {
		if err := ctx.Err(); err != nil {
			return err
		}

		if err := s.Validate(); err != nil {
			return err
		}

		if _, exists := set.entries[s]; exists {
			return fmt.Errorf("duplicate warmup selector %v", s)
		}

		if len(set.entries) >= maxEntries || len(v.YAML) > maxBytes-set.used {
			return errors.New("server warmup exceeds cache capacity")
		}

		set.used += len(v.YAML)
		v.YAML = bytes.Clone(v.YAML)
		set.entries[s] = v

		return nil
	})
	if err != nil {
		return err
	}

	return ctx.Err()
}

// WarmSelector fetches only the requested effective configuration through reader.
func WarmSelector(ctx context.Context, reader ucs.Reader, s ucs.Selector) (*WarmSet, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	v, err := reader.Resolve(ctx, s)
	if err != nil {
		return nil, err
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	v.YAML = bytes.Clone(v.YAML)

	return &WarmSet{entries: map[ucs.Selector]ucs.Snapshot{s: v}, used: len(v.YAML)}, nil
}

// Lookup returns a caller-owned snapshot of the view staged for s. Only a
// complete server generation can establish that a scope without a view of its
// own inherits the one of the scope above it: a host inherits its zone, a
// zone its DC and a DC the application, through the parents of
// ucs.Selector.Parents. A generation that WarmSelector staged knows nothing
// but its selector, and every generation reports an absent view as false.
func (set *WarmSet) Lookup(s ucs.Selector) (ucs.Snapshot, bool) {
	if s.Validate() != nil {
		return ucs.Snapshot{}, false
	}

	if v, ok := set.entries[s]; ok || !set.all {
		v.YAML = bytes.Clone(v.YAML)
		return v, ok
	}

	for _, parent := range s.Parents() {
		if v, ok := set.entries[parent]; ok {
			v.YAML = bytes.Clone(v.YAML)
			return v, true
		}
	}

	return ucs.Snapshot{}, false
}
