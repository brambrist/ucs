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

// WarmSet is a private startup generation, handed to the live cache on success.
type WarmSet struct {
	entries map[ucs.Selector]ucs.Snapshot
	all     bool
	used    int
}

// WarmServer stages the full scan privately. Limits cover entry count and YAML payload bytes.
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

// Refresh replaces all staged views of affected applications. Discard the
// private generation on error, just as for an interrupted initial scan.
func (set *WarmSet) Refresh(ctx context.Context, apps map[string]bool, scan ScanCurrent, maxEntries, maxBytes int) error {
	for key, v := range set.entries {
		if apps[key.Application] {
			delete(set.entries, key)
			set.used -= len(v.YAML)
		}
	}
	return set.refresh(ctx, scan, maxEntries, maxBytes)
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

// Lookup returns a caller-owned snapshot. Only a complete server generation
// can establish that a missing override inherits from its parent.
func (set *WarmSet) Lookup(s ucs.Selector) (ucs.Snapshot, bool) {
	if s.Validate() != nil {
		return ucs.Snapshot{}, false
	}
	v, ok := set.entries[s]
	if set.all && !ok && s.Host != "" {
		s.Host = ""
		v, ok = set.entries[s]
	}
	if set.all && !ok && s.Zone != "" {
		s.Zone = ""
		v, ok = set.entries[s]
	}
	if set.all && !ok && s.DC != "" {
		s.DC = ""
		v, ok = set.entries[s]
	}
	v.YAML = bytes.Clone(v.YAML)
	return v, ok
}
