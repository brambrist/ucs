package embedded

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/store"
)

const yaml = "http:\n  timeoutMs: 500\n  retries: 3\n"

// scriptedStream is a change stream the test scripts: it delivers the events
// the test pushes, in order, and ends the way the test says, once. It then
// behaves like a driver stream that ended: Next and TryNext return false.
type scriptedStream struct {
	id      int64
	events  chan string // buffered; "" is an invalidate event
	end     chan error  // buffered; the error that ends the stream, errClosed for a clean exit
	mu      sync.Mutex
	current []byte
	token   bson.Raw
	err     error
	alive   bool
	closed  bool
}

func newStream(id int64, token string) *scriptedStream {
	s := &scriptedStream{id: id, events: make(chan string, 16), end: make(chan error, 1), alive: true}
	if token != "" {
		s.token = raw("_id", token)
	}

	return s
}

func raw(key, value string) bson.Raw {
	data, err := bson.Marshal(bson.M{key: value})
	if err != nil {
		panic(err)
	}

	return bson.Raw(data)
}

// wireEvent is the wire form of a change to the head of app, or of an invalidate.
func wireEvent(app string) []byte {
	document := bson.M{"operationType": "invalidate"}
	if app != "" {
		document = bson.M{"operationType": "update", "documentKey": bson.M{"_id": app}}
	}

	data, err := bson.Marshal(document)
	if err != nil {
		panic(err)
	}

	return data
}

// push queues a change to the head of app.
func (s *scriptedStream) push(app string) { s.events <- app }

// invalidate queues an invalidate event.
func (s *scriptedStream) invalidate() { s.events <- "" }

// kill ends the stream with err the next time it is read, or now when idle.
func (s *scriptedStream) kill(err error) { s.end <- err }

// deliver applies one queued item to the stream's state.
func (s *scriptedStream) deliver(app string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.alive {
		return false
	}

	s.current = wireEvent(app)
	if app != "" {
		s.token = raw("_id", fmt.Sprintf("%d-%s", s.id, app))
	}

	return true
}

// finish applies the way the stream ends.
func (s *scriptedStream) finish(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.alive = false
	if !errors.Is(err, errClosed) {
		s.err = err
	}

	s.id = 0
}

func (s *scriptedStream) Next(ctx context.Context) bool {
	select {
	case app := <-s.events:
		return s.deliver(app)
	case err := <-s.end:
		s.finish(err)
		return false
	case <-ctx.Done():
		s.mu.Lock()
		defer s.mu.Unlock()

		if s.alive {
			s.err = ctx.Err()
		}

		return false
	}
}

// TryNext is non-blocking. Like a driver stream, a fresh one holds a resume
// token once its initial batch has been read.
func (s *scriptedStream) TryNext(_ context.Context) bool {
	select {
	case app := <-s.events:
		return s.deliver(app)
	default:
	}

	select {
	case err := <-s.end:
		s.finish(err)
		return false
	default:
		s.mu.Lock()
		defer s.mu.Unlock()

		if s.alive && len(s.token) == 0 {
			s.token = raw("_id", fmt.Sprintf("token-%d", s.id))
		}

		return false
	}
}

func (s *scriptedStream) Decode(val any) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.alive || len(s.current) == 0 {
		return mongo.ErrNilCursor
	}

	return bson.Unmarshal(s.current, val)
}

func (s *scriptedStream) ResumeToken() bson.Raw {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.token
}

func (s *scriptedStream) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.err
}

func (s *scriptedStream) ID() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.id
}

func (s *scriptedStream) Close(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.closed, s.alive, s.id = true, false, 0

	return nil
}

func (s *scriptedStream) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.closed
}

// watchOutcome is what one call of the scripted watch hook returns; a gate
// makes the call wait, as a slow server would, until the gate opens or the
// context ends.
type watchOutcome struct {
	stream changeStream
	err    error
	gate   chan struct{}
}

// watchPlan scripts the watch hook: every call is recorded with its token and
// time and announced on announced.
type watchPlan struct {
	t         *testing.T
	mu        sync.Mutex
	calls     []watchCall
	next      []watchOutcome
	announced chan watchCall // buffered; one send per call, after the outcome is dequeued
}

type watchCall struct {
	token bson.Raw
	at    time.Time
}

func newWatchPlan(t *testing.T, outcomes ...watchOutcome) *watchPlan {
	return &watchPlan{t: t, next: outcomes, announced: make(chan watchCall, 64)}
}

func (p *watchPlan) hook(ctx context.Context, token bson.Raw) (changeStream, error) {
	p.mu.Lock()
	p.calls = append(p.calls, watchCall{token: token, at: time.Now()})

	var out watchOutcome
	if len(p.next) > 0 {
		out, p.next = p.next[0], p.next[1:]
	}
	p.mu.Unlock()

	p.announced <- watchCall{token: token, at: time.Now()}

	if out.gate != nil {
		select {
		case <-out.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if out.stream == nil && out.err == nil {
		p.t.Error("watch hook called without a scripted outcome")
		return nil, errors.New("no stream scripted")
	}

	return out.stream, out.err
}

// tokens lists the resume tokens requested so far, "" for a fresh stream.
func (p *watchPlan) tokens() []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	var tokens []string
	for _, call := range p.calls {
		tokens = append(tokens, string(call.token))
	}

	return tokens
}

func (p *watchPlan) times() []time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()

	var times []time.Time
	for _, call := range p.calls {
		times = append(times, call.at)
	}

	return times
}

// readerFunc adapts a function to ucs.Reader.
type readerFunc func(context.Context, ucs.Selector) (ucs.Snapshot, error)

func (f readerFunc) Resolve(ctx context.Context, s ucs.Selector) (ucs.Snapshot, error) {
	return f(ctx, s)
}

// storeFake serves any selector of a known application from memory and counts
// its calls; gate makes every read wait for the gate to open.
type storeFake struct {
	apps     map[string]int64
	calls    atomic.Int32
	loads    chan ucs.Selector
	mu       sync.Mutex
	gate     chan struct{}
	failWith error
}

func newStoreFake(apps ...string) *storeFake {
	s := &storeFake{apps: make(map[string]int64, len(apps)), loads: make(chan ucs.Selector, 256)}
	for _, app := range apps {
		s.apps[app] = 1
	}

	return s
}

// hold makes every later read wait until release.
func (s *storeFake) hold() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.gate = make(chan struct{})
}

func (s *storeFake) release() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.gate != nil {
		close(s.gate)
		s.gate = nil
	}
}

func (s *storeFake) waitForGate() {
	s.mu.Lock()
	gate := s.gate
	s.mu.Unlock()

	if gate != nil {
		<-gate
	}
}

// forgetLoads drops the load records of the warmup, so that a test can wait
// for the loads that follow.
func (s *storeFake) forgetLoads() {
	for {
		select {
		case <-s.loads:
		default:
			return
		}
	}
}

func (s *storeFake) Resolve(_ context.Context, selector ucs.Selector) (ucs.Snapshot, error) {
	s.calls.Add(1)

	s.loads <- selector

	s.waitForGate()

	if s.failWith != nil {
		return ucs.Snapshot{}, s.failWith
	}

	if _, ok := s.apps[selector.Application]; !ok {
		return ucs.Snapshot{}, ErrMissing
	}

	return ucs.Snapshot{Revision: 1, YAML: []byte(yaml)}, nil
}

func (s *storeFake) revision(_ context.Context, app string) (store.Revision, error) {
	s.calls.Add(1)
	s.waitForGate()

	revision, ok := s.apps[app]
	if !ok {
		return store.Revision{}, ErrMissing
	}

	return store.Revision{Application: app, Number: revision, YAML: checkoutSource(app)}, nil
}

func (s *storeFake) scan(_ context.Context, stage scanStage) error {
	s.calls.Add(1)
	s.waitForGate()

	return stage(func(visit func(store.Revision) error) error {
		for _, app := range slices.Sorted(maps.Keys(s.apps)) {
			if err := visit(store.Revision{Application: app, Number: s.apps[app], YAML: checkoutSource(app)}); err != nil {
				return err
			}
		}

		return nil
	})
}

// checkoutSource is a valid source for app with one zone and one host.
func checkoutSource(app string) []byte {
	return []byte(fmt.Sprintf(`apiVersion: ucs/v1
application: %s
schema:
  http:
    type: object
    default: {timeoutMs: 1000, retries: 1}
    properties:
      retries: {type: integer, class: system, default: 1}
      timeoutMs: {type: integer, class: system, default: 1000}
overrides:
  zones:
    dc1:
      http: {timeoutMs: 750}
  hosts:
    dc1:
      worker-01:
        http: {timeoutMs: 500}
`, app))
}

func testOptions() Options {
	return Options{MaxEntries: 16, MaxBytes: 1 << 20, StartupTimeout: 30 * time.Second, Policy: ucs.DefaultReadPolicy()}
}

// logCapture records the events a reader logs.
type logCapture struct {
	mu      sync.Mutex
	records []slog.Record
}

func (c *logCapture) Enabled(context.Context, slog.Level) bool { return true }

func (c *logCapture) Handle(_ context.Context, record slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.records = append(c.records, record)

	return nil
}

func (c *logCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *logCapture) WithGroup(string) slog.Handler      { return c }

func (c *logCapture) messages() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	var messages []string
	for _, record := range c.records {
		messages = append(messages, record.Message)
	}

	return messages
}

// errorAttr returns the error attribute of the first record with the message.
func (c *logCapture) errorAttr(message string) (slog.Value, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, record := range c.records {
		if record.Message != message {
			continue
		}

		attribute := slog.Attr{}

		record.Attrs(func(a slog.Attr) bool {
			if a.Key == "error" {
				attribute = a
			}

			return true
		})

		return attribute.Value, attribute.Key != ""
	}

	return slog.Value{}, false
}
