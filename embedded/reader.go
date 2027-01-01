// Package embedded provides a MongoDB-backed UCS reader with live invalidation.
package embedded

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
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

// The limits and deadlines that Options leaves at zero.
const (
	defaultMaxEntries     = 4096
	defaultMaxBytes       = 64 << 20
	defaultStartupTimeout = 30 * time.Second
)

// How the subscription reconnects. The wait before every reconnect attempt
// lies between a window and twice the window; the window starts at
// reconnectBase, doubles after each attempt and never exceeds reconnectCap. A
// stream that stayed open for stableFor resets the window, and the count of
// streams the server ended without an error, which forces a resync at
// cleanExitLimit.
const (
	reconnectBase  = 100 * time.Millisecond
	reconnectCap   = 5 * time.Second
	stableFor      = time.Minute
	cleanExitLimit = 3
	maxAwaitTime   = 100 * time.Millisecond
)

// Options configures a Reader. A zero field takes its default: 4096 entries,
// 64 MiB of YAML, a 30-second startup deadline and the default UCS read
// policy, which a zero Policy also means. A nil Logger disables diagnostics.
type Options struct {
	MaxEntries     int
	MaxBytes       int
	Policy         ucs.ReadPolicy
	StartupTimeout time.Duration
	Logger         *slog.Logger
}

// changeStream is what a reader consumes from a MongoDB change stream.
// *mongo.ChangeStream implements it.
type changeStream interface {
	Next(ctx context.Context) bool
	TryNext(ctx context.Context) bool
	Decode(val any) error
	ResumeToken() bson.Raw
	Err() error
	ID() int64
	Close(ctx context.Context) error
}

// scanStage scans the current revision of every live application from one
// consistent snapshot and passes each to visit, in the form of
// driver.Adapter.ScanCurrent.
type scanStage func(scan func(visit func(store.Revision) error) error) error

// hooks binds a reader to its store: the loaders of a cache miss, one
// retrying under the policy and one bounded to a single attempt; the change
// stream of the heads, resumed after a non-empty token; and the server-wide
// reads of a reader that serves every application.
type hooks struct {
	load, once ucs.Reader
	watch      func(ctx context.Context, token bson.Raw) (changeStream, error)
	scan       func(ctx context.Context, stage scanStage) error
	current    func(ctx context.Context, app string) (store.Revision, error)
}

// Reader resolves selectors from MongoDB through a live cache that is warmed
// before the reader is returned and kept current by a change stream. It
// implements ucs.Reader and ucs.SingleAttemptReader, so a caller may either let
// the reader retry under its read policy or own the retries and bound each
// attempt with the context.
//
// A transient backend error wraps ucs.ErrUnavailable: a read that MongoDB
// failed to complete over the network or in time, in the warmup, in a refresh
// or in a load. A document that does not parse is not transient; its error
// names the application and the revision.
//
// The zero value is not usable: call Open or OpenServer, and call Close before
// disconnecting the MongoDB client.
type Reader struct {
	ready    atomic.Bool
	opts     Options
	load     ucs.Reader
	once     ucs.Reader
	live     *cache.Live
	selector *ucs.Selector
	watch    func(ctx context.Context, token bson.Raw) (changeStream, error)
	scan     func(ctx context.Context, stage scanStage) error
	current  func(ctx context.Context, app string) (store.Revision, error)
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
}

var (
	_ ucs.Reader              = (*Reader)(nil)
	_ ucs.SingleAttemptReader = (*Reader)(nil)
	_ changeStream            = (*mongo.ChangeStream)(nil)
)

// loader reads one selector straight from the store, in a single attempt.
type loader struct{ repo *store.Repository }

func (l loader) Resolve(ctx context.Context, s ucs.Selector) (ucs.Snapshot, error) {
	v, err := l.repo.Current(ctx, s.Application)
	if err != nil {
		return ucs.Snapshot{}, transient(err)
	}

	src, err := parseRevision(v)
	if err != nil {
		return ucs.Snapshot{}, err
	}

	return src.Resolve(ctx, s)
}

// parseRevision validates the stored YAML of v as the revision it numbers.
// The error names the application and the revision, and wraps
// source.ErrInvalidSource for YAML that does not parse.
func parseRevision(v store.Revision) (*source.Source, error) {
	at := fmt.Sprintf("application %q revision %d", v.Application, v.Number)

	number, err := store.SnapshotRevision(v.Number)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", at, err)
	}

	src, err := source.Parse(v.YAML, number)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", at, err)
	}

	if src.Application() != v.Application {
		return nil, fmt.Errorf("%s: source declares application %q", at, src.Application())
	}

	return src, nil
}

// transient joins ucs.ErrUnavailable to err when a transient MongoDB
// condition caused it: a network failure or a timeout, an expired deadline
// included. Every read of the store leaves the reader through this one
// classifier, so that a retrying caller treats a transient failure alike
// wherever it occurred.
func transient(err error) error {
	if err != nil && !errors.Is(err, ucs.ErrUnavailable) && (mongo.IsNetworkError(err) || mongo.IsTimeout(err)) {
		return errors.Join(ucs.ErrUnavailable, err)
	}

	return err
}

// Open warms one selector. The caller owns the database client and must close
// the reader before disconnecting it. ctx bounds initialization only.
//
// Open returns an error when db is nil, when s does not validate, when a
// negative limit, a non-positive startup deadline or a read policy that
// ucs.ReadPolicy.Normalized rejects makes the Options invalid, or when the
// warmup fails; a warmup that MongoDB failed to complete wraps
// ucs.ErrUnavailable.
func Open(ctx context.Context, db *mongo.Database, s ucs.Selector, opts Options) (*Reader, error) {
	if db == nil {
		return nil, errors.New("database required")
	}

	if err := s.Validate(); err != nil {
		return nil, err
	}

	return open(ctx, db, &s, opts)
}

// OpenServer warms every live application's declared views before returning.
func OpenServer(ctx context.Context, db *mongo.Database, opts Options) (*Reader, error) {
	if db == nil {
		return nil, errors.New("database required")
	}

	return open(ctx, db, nil, opts)
}

func open(ctx context.Context, db *mongo.Database, s *ucs.Selector, o Options) (*Reader, error) {
	opts, err := o.normalized()
	if err != nil {
		return nil, err
	}

	a := driver.New(db)

	repo, err := store.NewRepository(a, 1, opts.Policy.AttemptTimeout)
	if err != nil {
		return nil, err
	}

	once := loader{repo}

	load, err := ucs.WithReadPolicy(once, opts.Policy)
	if err != nil {
		return nil, err
	}

	heads := db.Collection("heads")

	return start(ctx, opts, s, hooks{
		load: load, once: once, current: repo.Current,
		scan: func(ctx context.Context, stage scanStage) error { return a.ScanCurrent(ctx, stage) },
		watch: func(ctx context.Context, token bson.Raw) (changeStream, error) {
			opts := options.ChangeStream().SetMaxAwaitTime(maxAwaitTime)
			if len(token) > 0 {
				opts.SetResumeAfter(token)
			}

			return heads.Watch(ctx, mongo.Pipeline{}, opts)
		},
	})
}

// normalized returns the options with their defaults applied and the policy
// normalized, or the reason they are invalid.
func (o Options) normalized() (Options, error) {
	if o.MaxEntries == 0 {
		o.MaxEntries = defaultMaxEntries
	}

	if o.MaxBytes == 0 {
		o.MaxBytes = defaultMaxBytes
	}

	if o.StartupTimeout == 0 {
		o.StartupTimeout = defaultStartupTimeout
	}

	policy, err := o.Policy.Normalized()
	if err != nil {
		return Options{}, fmt.Errorf("embedded options: %w", err)
	}

	o.Policy = policy
	if o.MaxEntries < 1 || o.MaxBytes < 1 || o.StartupTimeout <= 0 {
		return Options{}, fmt.Errorf("embedded options: max entries %d, max bytes %d and startup timeout %s must be positive", o.MaxEntries, o.MaxBytes, o.StartupTimeout)
	}

	return o, nil
}

// start builds a reader over the hooks: it subscribes before it takes the
// snapshot that warms the cache, publishes the generation once the changes of
// the warmup are accounted for, and hands the stream to follow.
func start(ctx context.Context, opts Options, s *ucs.Selector, h hooks) (*Reader, error) {
	if h.watch == nil || h.once == nil || (s != nil && h.load == nil) || (s == nil && (h.scan == nil || h.current == nil)) {
		return nil, errors.New("embedded reader requires a change stream, a single-attempt loader and, per mode, a retrying loader or the server-wide reads")
	}

	live, err := cache.NewLive(h.load, opts.MaxEntries, opts.MaxBytes)
	if err != nil {
		return nil, fmt.Errorf("embedded options: %w", err)
	}

	r := &Reader{
		opts: opts, load: h.load, once: h.once, live: live, selector: s,
		watch: h.watch, scan: h.scan, current: h.current, done: make(chan struct{}),
	}
	r.ctx, r.cancel = context.WithCancel(context.Background())

	stream, err := r.startup(ctx)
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
// when the application is absent or deleted, an error wrapping
// ucs.ErrUnavailable when MongoDB failed transiently, and the context error
// as soon as ctx ends or the reader is closed.
func (r *Reader) Resolve(ctx context.Context, s ucs.Selector) (ucs.Snapshot, error) {
	return r.resolve(ctx, s, true)
}

// ResolveOnce uses the shared cache and makes exactly one attempt for a miss,
// so that the caller owns the retries and bounds the attempt with the context.
// It returns what Resolve returns.
func (r *Reader) ResolveOnce(ctx context.Context, s ucs.Selector) (ucs.Snapshot, error) {
	return r.resolve(ctx, s, false)
}

// resolve bounds the call by the policy timeout as well as by ctx, and loads a
// miss through the retrying loader, or through one attempt when retry is false.
func (r *Reader) resolve(ctx context.Context, s ucs.Selector, retry bool) (ucs.Snapshot, error) {
	if r.ctx.Err() != nil {
		return ucs.Snapshot{}, context.Canceled
	}

	ctx, cancel := context.WithTimeout(ctx, r.opts.Policy.Timeout)
	defer cancel()

	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()

	if retry {
		return r.live.Resolve(ctx, s)
	}

	return r.live.ResolveWith(ctx, s, r.once)
}

// Ready reports whether the reader has completed warmup and has an open subscription.
func (r *Reader) Ready() bool { return r.ctx.Err() == nil && r.ready.Load() }

// Close stops the change-stream subscription and blocks until the reader's
// goroutine has exited and the stream is closed. Resolve calls in flight are
// canceled through their context and fail with the context error, and later
// calls fail immediately; Close does not wait for the in-flight calls
// themselves. Stop calling Resolve before disconnecting the MongoDB client.
// Close may be called more than once, and concurrently.
func (r *Reader) Close() { r.cancel(); <-r.done }

func (r *Reader) log() *slog.Logger {
	if r.opts.Logger != nil {
		return r.opts.Logger
	}

	return slog.New(slog.DiscardHandler)
}

// startup subscribes before it takes the snapshot, warms the cache from it
// and drains the changes that happened meanwhile, so that the generation it
// publishes reflects every change up to the first empty batch; later events
// are left to the subscription.
func (r *Reader) startup(parent context.Context) (changeStream, error) {
	ctx, cancel := context.WithTimeout(parent, r.opts.StartupTimeout)
	defer cancel()

	stream, err := r.watch(ctx, nil)
	if err != nil {
		return nil, transient(err)
	}
	// Consume the aggregate cursor's initial batch. Its empty response
	// predates the scan and cannot serve as the post-scan barrier.
	for stream.TryNext(ctx) {
	}

	if err := stream.Err(); err != nil || stream.ID() == 0 {
		err := errors.Join(ucs.ErrUnavailable, transient(stream.Err()))
		closeStream(stream)

		return nil, err
	}

	at := time.Now()

	set, err := r.warm(ctx)
	if err != nil {
		closeStream(stream)
		return nil, err
	}

	dirty, err := r.drain(ctx, stream)
	if err != nil {
		closeStream(stream)

		if errors.Is(err, errInvalidated) {
			err = errors.Join(ucs.ErrUnavailable, err)
		}

		return nil, err
	}

	if len(dirty) > 0 {
		if set, err = r.refresh(ctx, set, dirty); err != nil {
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

// drain applies the events that stream holds up to its first empty batch and
// returns the applications they touched, counting only the selector's own
// application for a reader of one selector. An invalidate event ends the
// stream's usefulness with errInvalidated; a stream error or a closed stream
// is an error wrapping ucs.ErrUnavailable.
func (r *Reader) drain(ctx context.Context, stream changeStream) (map[string]struct{}, error) {
	dirty := make(map[string]struct{})

	for stream.TryNext(ctx) {
		app := changed(stream)
		if app == "" {
			return nil, errInvalidated
		}

		r.live.Invalidate(app)

		if r.selector == nil || app == r.selector.Application {
			dirty[app] = struct{}{}
			if len(dirty) > r.opts.MaxEntries {
				return nil, errors.New("warmup change backlog exceeds capacity")
			}
		}
	}

	if err := stream.Err(); err != nil || stream.ID() == 0 {
		return nil, errors.Join(ucs.ErrUnavailable, transient(stream.Err()))
	}

	return dirty, ctx.Err()
}

// warm stages the views of the startup generation: the selector's own for a
// reader of one selector, every declared view for a server reader.
func (r *Reader) warm(ctx context.Context) (*cache.WarmSet, error) {
	if r.selector != nil {
		set, err := cache.WarmSelector(ctx, r.load, *r.selector)
		if err != nil {
			return nil, err
		}

		if v, _ := set.Lookup(*r.selector); len(v.YAML) > r.opts.MaxBytes {
			return nil, errors.New("selector exceeds cache capacity")
		}

		return set, nil
	}

	var set *cache.WarmSet

	err := r.scan(ctx, func(scan func(visit func(store.Revision) error) error) error {
		var err error

		set, err = cache.WarmServer(ctx, func(ctx context.Context, emit func(ucs.Selector, ucs.Snapshot) error) error {
			return scan(func(v store.Revision) error { return emitRevision(ctx, v, emit) })
		}, r.opts.MaxEntries, r.opts.MaxBytes)

		return err
	})

	return set, transient(err)
}

// refresh returns the generation that replaces every view of the applications
// in apps with what the store holds now.
func (r *Reader) refresh(ctx context.Context, set *cache.WarmSet, apps map[string]struct{}) (*cache.WarmSet, error) {
	return set.Refresh(ctx, apps, func(ctx context.Context, emit func(ucs.Selector, ucs.Snapshot) error) error {
		if r.selector != nil {
			v, err := r.load.Resolve(ctx, *r.selector)
			if err != nil {
				return err
			}

			return emit(*r.selector, v)
		}

		for _, app := range slices.Sorted(maps.Keys(apps)) {
			v, err := r.current(ctx, app)
			if errors.Is(err, ErrMissing) {
				continue
			}

			if err != nil {
				return transient(err)
			}

			if err := emitRevision(ctx, v, emit); err != nil {
				return err
			}
		}

		return nil
	}, r.opts.MaxEntries, r.opts.MaxBytes)
}

// emitRevision emits the view of every declared scope of v.
func emitRevision(ctx context.Context, v store.Revision, emit func(ucs.Selector, ucs.Snapshot) error) error {
	src, err := parseRevision(v)
	if err != nil {
		return err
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

// errClosed reports a change stream that the server ended without an error.
var errClosed = errors.New("change stream closed by the server")

// errInvalidated reports an invalidate event: the stream cannot be resumed.
var errInvalidated = errors.New("change stream invalidated")

// follow keeps the cache current. It applies the events of the stream until
// the stream ends, marks the reader not ready and reconnects after a backoff:
// it resumes at the stream's token, or rebuilds the stream and the cache from
// scratch when the token cannot be resumed, which is the case after an
// invalidate event, when the server reports the history behind the token lost,
// or after cleanExitLimit streams in a row that the server closed without an
// error. follow exits when the reader is closed, closing the stream it holds.
func (r *Reader) follow(stream changeStream) {
	defer close(r.done)

	delay, cleanExits := reconnectBase, 0

	for {
		token, lived, err := r.consume(stream)
		if r.ctx.Err() != nil {
			return
		}

		if lived >= stableFor {
			delay, cleanExits = reconnectBase, 0
		}

		if errors.Is(err, errClosed) {
			cleanExits++
		}

		if errors.Is(err, errInvalidated) || historyLost(err) || cleanExits >= cleanExitLimit {
			token = nil
		}

		r.ready.Store(false)
		r.log().Warn("UCS subscription interrupted", "error", err, "open", lived)

		since := time.Now()

		for {
			if !r.wait(delay) {
				return
			}

			delay = min(2*delay, reconnectCap)

			stream, err = r.reconnect(token)
			if r.ctx.Err() != nil {
				if stream != nil {
					closeStream(stream)
				}

				return
			}

			if stream != nil {
				break
			}

			if errors.Is(err, errInvalidated) || historyLost(err) {
				token = nil
			}

			r.log().Warn("UCS subscription reconnect failed", "error", err)
		}

		r.ready.Store(true)
		r.log().Info("UCS subscription restored", "after", time.Since(since))
	}
}

// wait sleeps for the backoff of window, jittered, unless the reader closes first.
func (r *Reader) wait(window time.Duration) bool {
	timer := time.NewTimer(window + rand.N(window)) //nolint:gosec // G404: backoff jitter need not be unpredictable
	defer timer.Stop()

	select {
	case <-timer.C:
		return true
	case <-r.ctx.Done():
		return false
	}
}

// reconnect reopens the subscription: from scratch, rebuilding the cache, when
// the token is empty, and at the token otherwise.
func (r *Reader) reconnect(token bson.Raw) (changeStream, error) {
	if len(token) == 0 {
		r.live.Invalidate("")
		return r.startup(r.ctx)
	}

	return r.resume(token)
}

// resume reopens the stream at token and proves the new cursor live before the
// reader reports itself ready again: the server must answer the first
// getMore, and the events that waited meanwhile are applied first.
func (r *Reader) resume(token bson.Raw) (changeStream, error) {
	ctx, cancel := context.WithTimeout(r.ctx, r.opts.StartupTimeout)
	defer cancel()

	stream, err := r.watch(ctx, token)
	if err != nil {
		return nil, transient(err)
	}

	if _, err := r.drain(ctx, stream); err != nil {
		closeStream(stream)
		return nil, err
	}

	return stream, nil
}

// consume applies the events of stream until it ends, invalidating the
// application of each, and reports the token to resume from, how long the
// stream stayed open, and why it ended: the driver's error, errClosed when
// the server ended it without one, or errInvalidated when an invalidate event
// preceded the end. The stream is closed.
func (r *Reader) consume(stream changeStream) (bson.Raw, time.Duration, error) {
	since := time.Now()
	invalidated := false

	for stream.Next(r.ctx) {
		app := changed(stream)
		r.live.Invalidate(app)

		if app == "" {
			invalidated = true
			break
		}
	}

	token, err := stream.ResumeToken(), stream.Err()
	closeStream(stream)

	switch {
	case invalidated:
		return nil, time.Since(since), errInvalidated
	case err != nil:
		return token, time.Since(since), err
	default:
		return token, time.Since(since), errClosed
	}
}

// historyLost reports whether the server rejected a resume token: the history
// it points into is gone, or the error is one no change stream resumes from.
func historyLost(err error) bool {
	var server mongo.ServerError
	return errors.As(err, &server) && (server.HasErrorCode(286) || server.HasErrorLabel("NonResumableChangeStreamError"))
}

func closeStream(stream changeStream) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	_ = stream.Close(ctx)
}

// changed returns the application whose head an event changed, or empty for
// an event that changes no head, such as an invalidate.
func changed(stream changeStream) string {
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
