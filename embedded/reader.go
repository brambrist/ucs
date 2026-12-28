// Package embedded provides a MongoDB-backed UCS reader with live invalidation.
package embedded

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/cache"
	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/internal/store/driver"
	"github.com/brambrist/ucs/source"
)

// ErrMissing indicates a deleted or unknown application.
var ErrMissing = ucs.ErrMissing

// Options defaults to 4096 entries, 64 MiB of YAML, a 30-second startup
// deadline and the default UCS read policy. A nil logger disables diagnostics.
type Options struct {
	MaxEntries     int
	MaxBytes       int
	Policy         ucs.ReadPolicy
	StartupTimeout time.Duration
	Logger         *slog.Logger
}

// Reader resolves selectors from MongoDB through a live cache that is warmed
// before the reader is returned and kept current by a change stream. It
// implements ucs.Reader and ucs.SingleAttemptReader, so a caller may either let
// the reader retry under its read policy or own the retries and bound each
// attempt with the context.
//
// The zero value is not usable: call Open or OpenServer, and call Close before
// disconnecting the MongoDB client.
type Reader struct {
	ready    atomic.Bool
	opts     Options
	heads    *mongo.Collection
	adapter  *driver.Adapter
	repo     *store.Repository
	loader   ucs.Reader
	live     *cache.Live
	selector *ucs.Selector
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
}

// ResolveOnce lets a caller own retries; assert the seam the root package names for it.
var _ ucs.SingleAttemptReader = (*Reader)(nil)

type singleAttemptKey struct{}

type cacheLoader struct {
	retry, once ucs.Reader
}

func (l cacheLoader) Resolve(ctx context.Context, s ucs.Selector) (ucs.Snapshot, error) {
	if ctx.Value(singleAttemptKey{}) != nil {
		return l.once.Resolve(ctx, s)
	}
	return l.retry.Resolve(ctx, s)
}

type loader struct{ repo *store.Repository }

func (l loader) Resolve(ctx context.Context, s ucs.Selector) (ucs.Snapshot, error) {
	v, err := l.repo.Current(ctx, s.Application)
	if err != nil {
		if mongo.IsNetworkError(err) || mongo.IsTimeout(err) {
			err = errors.Join(ucs.ErrUnavailable, err)
		}
		return ucs.Snapshot{}, err
	}
	number, err := store.SnapshotRevision(v.Number)
	if err != nil {
		return ucs.Snapshot{}, err
	}
	src, err := source.Parse(v.YAML, number)
	if err != nil {
		return ucs.Snapshot{}, err
	}
	return src.Resolve(ctx, s)
}

// Open warms one selector. The caller owns the database client and must close
// the reader before disconnecting it. ctx bounds initialization only.
func Open(ctx context.Context, db *mongo.Database, s ucs.Selector, opts Options) (*Reader, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return open(ctx, db, &s, opts)
}

// OpenServer warms every live application's declared views before returning.
func OpenServer(ctx context.Context, db *mongo.Database, opts Options) (*Reader, error) {
	return open(ctx, db, nil, opts)
}

func open(ctx context.Context, db *mongo.Database, s *ucs.Selector, o Options) (*Reader, error) {
	if db == nil {
		return nil, errors.New("database required")
	}
	if o.MaxEntries == 0 {
		o.MaxEntries = 4096
	}
	if o.MaxBytes == 0 {
		o.MaxBytes = 64 << 20
	}
	if o.StartupTimeout == 0 {
		o.StartupTimeout = 30 * time.Second
	}
	if o.Policy == (ucs.ReadPolicy{}) {
		o.Policy = ucs.DefaultReadPolicy()
	}
	if o.MaxEntries < 1 || o.MaxBytes < 1 || o.StartupTimeout <= 0 {
		return nil, errors.New("invalid warmup limits")
	}
	a := driver.New(db)
	repo, err := store.NewRepository(a, 1, o.Policy.AttemptTimeout)
	if err != nil {
		return nil, err
	}
	load, err := ucs.WithReadPolicy(loader{repo}, o.Policy)
	if err != nil {
		return nil, err
	}
	r := &Reader{
		opts: o, heads: db.Collection("heads"), adapter: a, repo: repo,
		selector: s, loader: load, live: cache.NewLive(cacheLoader{retry: load, once: loader{repo}}, o.MaxEntries, o.MaxBytes),
		done: make(chan struct{}),
	}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	stream, err := r.start(ctx)
	if err != nil {
		r.cancel()
		return nil, err
	}
	r.ready.Store(true)
	go r.follow(stream)
	return r, nil
}

// Resolve returns the snapshot for s: from the cache while it is warm, and
// from MongoDB otherwise, retrying a miss under the policy of the Options. The
// call is bounded by the policy timeout as well as by ctx.
//
// Resolve returns the error of s.Validate for an invalid selector, ErrMissing
// when the application is absent or deleted, and the context error as soon as
// ctx ends or the reader is closed.
func (r *Reader) Resolve(ctx context.Context, s ucs.Selector) (ucs.Snapshot, error) {
	if r.ctx.Err() != nil {
		return ucs.Snapshot{}, context.Canceled
	}
	ctx, cancel := context.WithTimeout(ctx, r.opts.Policy.Timeout)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	return r.live.Resolve(ctx, s)
}

// ResolveOnce uses the shared cache and delegates retry ownership to the caller.
func (r *Reader) ResolveOnce(ctx context.Context, s ucs.Selector) (ucs.Snapshot, error) {
	return r.Resolve(context.WithValue(ctx, singleAttemptKey{}, true), s)
}

// Ready reports whether the reader has completed warmup and has an open subscription.
func (r *Reader) Ready() bool { return r.ctx.Err() == nil && r.ready.Load() }

// Close stops the change-stream subscription and blocks until the reader's
// goroutine has exited and the stream is closed. Resolve calls in flight are
// canceled through their context and fail with the context error, and later
// calls fail immediately; Close does not wait for the in-flight calls
// themselves. Stop calling Resolve before disconnecting the MongoDB client.
// Close may be called more than once.
func (r *Reader) Close() { r.cancel(); <-r.done }

func (r *Reader) warm(ctx context.Context) (*cache.WarmSet, error) {
	if r.selector != nil {
		set, err := cache.WarmSelector(ctx, r.loader, *r.selector)
		if err != nil {
			return nil, err
		}
		v, _ := set.Lookup(*r.selector)
		if len(v.YAML) > r.opts.MaxBytes {
			return nil, errors.New("selector exceeds cache capacity")
		}
		return set, err
	}
	var set *cache.WarmSet
	err := r.adapter.ScanCurrent(ctx, func(scan func(func(store.Revision) error) error) error {
		var err error
		set, err = cache.WarmServer(ctx, func(ctx context.Context, emit func(ucs.Selector, ucs.Snapshot) error) error {
			return scan(func(v store.Revision) error {
				return emitRevision(ctx, v, emit)
			})
		}, r.opts.MaxEntries, r.opts.MaxBytes)
		return err
	})
	return set, err
}

func emitRevision(ctx context.Context, v store.Revision, emit func(ucs.Selector, ucs.Snapshot) error) error {
	number, err := store.SnapshotRevision(v.Number)
	if err != nil {
		return err
	}
	src, err := source.Parse(v.YAML, number)
	if err != nil {
		return err
	}
	if src.Application() != v.Application {
		return errors.New("source application mismatch")
	}
	for _, s := range src.Selectors() {
		snapshot, err := src.Resolve(ctx, s)
		if err != nil {
			return err
		}
		if err := emit(s, snapshot); err != nil {
			return err
		}
	}
	return nil
}

func (r *Reader) refresh(ctx context.Context, set *cache.WarmSet, apps map[string]bool) error {
	return set.Refresh(ctx, apps, func(ctx context.Context, emit func(ucs.Selector, ucs.Snapshot) error) error {
		for app := range apps {
			if r.selector != nil {
				v, err := r.loader.Resolve(ctx, *r.selector)
				if err != nil {
					return err
				}
				return emit(*r.selector, v)
			}
			v, err := r.repo.Current(ctx, app)
			if errors.Is(err, ErrMissing) {
				continue
			}
			if err != nil {
				return err
			}
			if err := emitRevision(ctx, v, emit); err != nil {
				return err
			}
		}
		return nil
	}, r.opts.MaxEntries, r.opts.MaxBytes)
}

func closeStream(stream *mongo.ChangeStream) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = stream.Close(ctx)
}

func (r *Reader) watch(ctx context.Context, token bson.Raw) (*mongo.ChangeStream, error) {
	opts := options.ChangeStream().SetMaxAwaitTime(100 * time.Millisecond)
	if len(token) > 0 {
		opts.SetResumeAfter(token)
	}
	return r.heads.Watch(ctx, mongo.Pipeline{}, opts)
}

func changed(stream *mongo.ChangeStream) string {
	var event struct {
		Key struct {
			App string `bson:"_id"`
		} `bson:"documentKey"`
	}
	if stream.Decode(&event) != nil {
		return ""
	}
	return event.Key.App
}

// Subscribe before taking the snapshot. Drain changes to the first empty
// batch before exposing the new generation, leaving later events to follow.
func (r *Reader) start(parent context.Context) (*mongo.ChangeStream, error) {
	ctx, cancel := context.WithTimeout(parent, r.opts.StartupTimeout)
	defer cancel()
	stream, err := r.watch(ctx, nil)
	if err != nil {
		return nil, err
	}
	// Consume the aggregate cursor's initial batch. Its empty response
	// predates the scan and cannot serve as the post-scan barrier.
	for stream.TryNext(ctx) {
	}
	if stream.Err() != nil || stream.ID() == 0 {
		err := errors.Join(ucs.ErrUnavailable, stream.Err())
		closeStream(stream)
		return nil, err
	}
	at := time.Now()
	set, err := r.warm(ctx)
	if err != nil {
		closeStream(stream)
		return nil, err
	}
	dirty := make(map[string]bool)
	for stream.TryNext(ctx) {
		app := changed(stream)
		if app == "" {
			closeStream(stream)
			return nil, ucs.ErrUnavailable
		}
		if r.selector == nil || app == r.selector.Application {
			dirty[app] = true
			if len(dirty) > r.opts.MaxEntries {
				closeStream(stream)
				return nil, errors.New("warmup change backlog exceeds capacity")
			}
		}
	}
	if stream.Err() != nil || stream.ID() == 0 || ctx.Err() != nil {
		err := errors.Join(ucs.ErrUnavailable, stream.Err(), ctx.Err())
		closeStream(stream)
		return nil, err
	}
	if len(dirty) > 0 {
		if err := r.refresh(ctx, set, dirty); err != nil {
			closeStream(stream)
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		closeStream(stream)
		return nil, err
	}
	r.live.Publish(set, at)
	return stream, nil
}

func (r *Reader) follow(stream *mongo.ChangeStream) {
	defer close(r.done)
	for {
		reset := false
		for stream.Next(r.ctx) {
			app := changed(stream)
			r.live.Invalidate(app)
			if app == "" {
				reset = true
				break
			}
		}
		r.ready.Store(false)
		token := stream.ResumeToken()
		if reset {
			token = nil
		}
		err := stream.Err()
		closeStream(stream)
		if r.ctx.Err() != nil {
			return
		}
		if r.opts.Logger != nil {
			r.opts.Logger.Warn("UCS subscription interrupted")
		}
		delay := 100 * time.Millisecond
		for {
			var server mongo.ServerError
			if errors.As(err, &server) && (server.HasErrorCode(286) || server.HasErrorLabel("NonResumableChangeStreamError")) {
				token = nil
			}
			select {
			case <-r.ctx.Done():
				return
			case <-time.After(delay + rand.N(delay)): //nolint:gosec // jitter for the reconnect backoff need not be unpredictable
			}
			if len(token) == 0 {
				r.live.Invalidate("")
				stream, err = r.start(r.ctx)
			} else {
				ctx, cancel := context.WithTimeout(r.ctx, r.opts.StartupTimeout)
				stream, err = r.watch(ctx, token)
				cancel()
			}
			if err == nil {
				r.ready.Store(true)
				break
			}
			delay = min(delay*2, 5*time.Second)
		}
		if r.opts.Logger != nil {
			r.opts.Logger.Info("UCS subscription restored")
		}
	}
}
