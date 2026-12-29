//go:build unix && !solaris && !aix

package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/remote"
)

var (
	firstConfig = ucs.Snapshot{Revision: 1, YAML: []byte("application: checkout\nhttp: {retries: 3}\n")}
	nextConfig  = ucs.Snapshot{Revision: 2, YAML: []byte("application: checkout\nhttp: {retries: 5}\n")}
)

// fakeFetcher is an upstream with one representation, or none when the
// configuration is missing. It answers "not modified" for the ETag of the
// representation it currently holds, which changes with the representation.
type fakeFetcher struct {
	mu             sync.Mutex
	representation *ucs.Snapshot
	err            error
	requested      []string // the ETags asked about, in order
}

// etagOf is the ETag of a representation.
func etagOf(snapshot *ucs.Snapshot) string {
	digest := sha256.Sum256(snapshot.YAML)
	return fmt.Sprintf(`"r%d-%s"`, snapshot.Revision, hex.EncodeToString(digest[:4]))
}

func (f *fakeFetcher) set(snapshot *ucs.Snapshot, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.representation, f.err = snapshot, err
}

func (f *fakeFetcher) Fetch(_ context.Context, _ ucs.Selector, etag string) (ucs.Snapshot, string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.requested = append(f.requested, etag)
	switch {
	case f.err != nil:
		return ucs.Snapshot{}, "", false, f.err
	case f.representation == nil:
		return ucs.Snapshot{}, "", false, ucs.ErrMissing
	}

	current := etagOf(f.representation)
	if etag != "" && etag == current {
		return ucs.Snapshot{}, current, true, nil
	}

	return *f.representation, current, false, nil
}

func (f *fakeFetcher) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.requested...)
}

// fileAgent is a running file-mode agent over a fake upstream.
type fileAgent struct {
	upstream *fakeFetcher
	output   string
	logs     *syncBuffer
	cancel   context.CancelFunc
	done     <-chan error
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func startFileAgent(t *testing.T, snapshot *ucs.Snapshot, output string) *fileAgent {
	t.Helper()

	agent := &fileAgent{upstream: &fakeFetcher{representation: snapshot}, output: output, logs: &syncBuffer{}}
	ctx, cancel := context.WithCancel(t.Context())
	agent.cancel = cancel

	done := make(chan error, 1)
	go func() {
		done <- RunFile(ctx, agent.upstream, ucs.Selector{Application: "checkout"}, agent.output, slog.New(slog.NewTextHandler(agent.logs, nil)))
	}()

	agent.done = done

	synctest.Wait()

	return agent
}

// newOutput is a fresh output path in its own directory.
func newOutput(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "config.yaml")
}

// stop cancels the agent and requires it to return nil.
func (a *fileAgent) stop(t *testing.T) {
	t.Helper()
	a.cancel()
	synctest.Wait()

	select {
	case err := <-a.done:
		if err != nil {
			t.Fatalf("RunFile() = %v, want nil once the context ends", err)
		}
	default:
		t.Fatal("RunFile did not return after its context ended")
	}
}

func (a *fileAgent) content(t *testing.T) (data []byte, exists bool) {
	t.Helper()

	data, err := os.ReadFile(a.output)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false
	}

	if err != nil {
		t.Fatal(err)
	}

	return data, true
}

func (a *fileAgent) requireFile(t *testing.T, want []byte) {
	t.Helper()

	data, exists := a.content(t)
	if !exists || !bytes.Equal(data, want) {
		t.Fatalf("file = %q (exists %v), want %q", data, exists, want)
	}
}

func (a *fileAgent) requireMissing(t *testing.T) {
	t.Helper()

	if data, exists := a.content(t); exists {
		t.Fatalf("file = %q, want it removed", data)
	}
}

// poll lets one polling interval pass and the agent's fetch complete.
func poll() {
	time.Sleep(pollInterval)
	synctest.Wait()
}

// polls lets n polling intervals pass.
func polls(n int) {
	for range n {
		poll()
	}
}

func count(logs, message string) int {
	return strings.Count(logs, "msg=\""+message+"\"")
}

// The agent fetches at once, then polls conditionally: an unchanged upstream
// is answered "not modified" and the file is left alone; a new representation
// replaces it atomically.
func TestRunFileSyncsAndReplaces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent := startFileAgent(t, &firstConfig, newOutput(t))
		defer agent.stop(t)

		agent.requireFile(t, firstConfig.YAML)

		info, err := os.Stat(agent.output)
		if err != nil {
			t.Fatal(err)
		}

		if info.Mode().Perm() != 0o600 {
			t.Fatalf("published file mode = %o, want 0600", info.Mode().Perm())
		}

		polls(4)
		agent.requireFile(t, firstConfig.YAML)

		if got := count(agent.logs.String(), "configuration synced"); got != 1 {
			t.Fatalf("synced %d time(s) for an unchanged upstream, want once", got)
		}

		agent.upstream.set(&nextConfig, nil)
		poll()
		agent.requireFile(t, nextConfig.YAML)

		if got := count(agent.logs.String(), "configuration synced"); got != 2 {
			t.Fatalf("synced %d time(s) after the change, want twice", got)
		}

		agent.upstream.set(nil, nil)
		poll()
		agent.requireMissing(t)

		if got := count(agent.logs.String(), "configuration missing"); got != 1 {
			t.Fatalf("reported missing %d time(s), want once", got)
		}

		agent.upstream.set(&nextConfig, nil)
		poll()
		agent.requireFile(t, nextConfig.YAML)
		poll()
		// The file came back without an ETag to offer, then polls conditionally.
		asked := agent.upstream.asked()
		if asked[len(asked)-2] != "" || asked[len(asked)-1] == "" {
			t.Fatalf("the fetches around the return asked about %q then %q, want none then the new ETag", asked[len(asked)-2], asked[len(asked)-1])
		}
	})
}

// A transient failure keeps the last good file and its ETag, so that the next
// successful poll is conditional and does not rewrite the file.
func TestRunFileKeepsLastGoodFileOnFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent := startFileAgent(t, &firstConfig, newOutput(t))
		defer agent.stop(t)

		agent.upstream.set(nil, errors.Join(ucs.ErrUnavailable, errors.New("HTTP 503")))
		polls(3)
		agent.requireFile(t, firstConfig.YAML)

		if got := count(agent.logs.String(), "configuration sync failed"); got != 3 {
			t.Fatalf("reported %d failures, want one per poll", got)
		}

		if !strings.Contains(agent.logs.String(), "HTTP 503") || !strings.Contains(agent.logs.String(), "error=") {
			t.Fatalf("the warning must carry the cause: %s", agent.logs.String())
		}

		if got := count(agent.logs.String(), "configuration missing"); got != 0 {
			t.Fatal("a transient failure was reported as a missing configuration")
		}

		agent.upstream.set(&firstConfig, nil)
		poll()
		agent.requireFile(t, firstConfig.YAML)

		asked := agent.upstream.asked()
		if asked[len(asked)-1] != etagOf(&firstConfig) {
			t.Fatalf("the poll after the failure asked about %q, want the ETag kept from before the failure %q", asked[len(asked)-1], etagOf(&firstConfig))
		}

		if got := count(agent.logs.String(), "configuration synced"); got != 1 {
			t.Fatalf("synced %d time(s), want only the initial publication", got)
		}
	})
}

// A file removed underneath the agent is fetched again even though the
// upstream still answers "not modified" for the ETag the agent holds.
func TestRunFileRestoresRemovedFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent := startFileAgent(t, &firstConfig, newOutput(t))
		defer agent.stop(t)

		if err := os.Remove(agent.output); err != nil {
			t.Fatal(err)
		}

		poll()
		agent.requireMissing(t)
		poll()
		agent.requireFile(t, firstConfig.YAML)

		if got := count(agent.logs.String(), "configuration synced"); got != 2 {
			t.Fatalf("synced %d time(s), want the restored file published again", got)
		}
	})
}

// An upstream that returns something other than one YAML mapping never
// reaches the file.
func TestRunFileRejectsInvalidRepresentation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent := startFileAgent(t, &ucs.Snapshot{Revision: 1, YAML: []byte("just a string\n")}, newOutput(t))
		defer agent.stop(t)

		agent.upstream.set(&ucs.Snapshot{Revision: 2, YAML: []byte("a: 1\n---\nb: 2\n")}, nil)
		poll()
		agent.requireMissing(t)

		for _, want := range []string{"upstream must return a YAML mapping", "upstream must return one YAML document"} {
			if !strings.Contains(agent.logs.String(), want) {
				t.Fatalf("logs = %s, want %q", agent.logs.String(), want)
			}
		}
	})
}

// The agent returns as soon as its context ends, without waiting for the
// polling interval, and leaves the lock file behind for the next start.
func TestRunFileStopsWithCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := newOutput(t)
		agent := startFileAgent(t, &firstConfig, output)
		canceled := time.Now()

		agent.cancel()
		synctest.Wait()

		if err := <-agent.done; err != nil {
			t.Fatalf("RunFile() = %v, want nil", err)
		}

		if elapsed := time.Since(canceled); elapsed >= pollInterval {
			t.Fatalf("RunFile returned %s after cancellation, want before the next poll", elapsed)
		}

		if _, err := os.Stat(output + ".lock"); err != nil {
			t.Fatalf("lock file: %v", err)
		}
		// The lock is released with the agent: a new one can take the output.
		restarted := startFileAgent(t, &firstConfig, output)
		restarted.stop(t)
	})
}

// A second agent on the same output fails to take the lock instead of
// racing the first one's writes.
func TestRunFileLockIsExclusive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent := startFileAgent(t, &firstConfig, newOutput(t))
		defer agent.stop(t)

		err := RunFile(t.Context(), agent.upstream, ucs.Selector{Application: "checkout"}, agent.output, slog.New(slog.NewTextHandler(&syncBuffer{}, nil)))
		if !errors.Is(err, syscall.EWOULDBLOCK) || !strings.Contains(err.Error(), "take output lock") {
			t.Fatalf("second RunFile() = %v, want the lock refusal wrapped", err)
		}
	})
}

// An output whose directory does not exist is refused before anything is
// locked or written.
func TestRunFileRequiresOutputDirectory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		missing := filepath.Join(dir, "absent", "config.yaml")

		err := RunFile(t.Context(), &fakeFetcher{representation: &firstConfig}, ucs.Selector{Application: "checkout"}, missing,
			slog.New(slog.NewTextHandler(&syncBuffer{}, nil)))
		if err == nil || !strings.Contains(err.Error(), "resolve output directory") {
			t.Fatalf("RunFile() = %v, want the missing directory reported", err)
		}
	})
}

// An upstream that rejects the credential is reported as an error that names
// it, not as one more sync warning: retrying cannot fix it. The file is kept.
func TestRunFileReportsRejectedCredential(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent := startFileAgent(t, &firstConfig, newOutput(t))
		defer agent.stop(t)

		agent.upstream.set(nil, fmt.Errorf("%w: HTTP 401", remote.ErrUnauthorized))
		poll()
		agent.requireFile(t, firstConfig.YAML)

		logs := agent.logs.String()
		if level := "level=ERROR"; !strings.Contains(logs, level) || !strings.Contains(logs, "msg=\""+unauthorizedCredential+"\"") {
			t.Fatalf("logs = %s, want an error naming the rejected credential", logs)
		}

		if !strings.Contains(logs, "upstream rejected credentials: HTTP 401") || strings.Contains(logs, "msg=\"configuration sync failed\"") {
			t.Fatalf("logs = %s, want the upstream's cause carried and no generic warning", logs)
		}

		agent.upstream.set(&firstConfig, nil)
		poll()
		agent.requireFile(t, firstConfig.YAML)

		if asked := agent.upstream.asked(); asked[len(asked)-1] != etagOf(&firstConfig) {
			t.Fatalf("the poll after the rejected credential asked about %q, want the ETag kept from before", asked[len(asked)-1])
		}
	})
}
