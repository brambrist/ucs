package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/remote"
)

// unauthorizedCredential is logged, once per poll, when the upstream rejects
// the agent's credential: polling on cannot fix it, only a corrected
// UCS_READ_TOKEN or upstream grant can.
const unauthorizedCredential = "upstream rejected the agent credential; check UCS_READ_TOKEN and the upstream grants"

// pollInterval is how often file mode asks the upstream whether the
// configuration changed.
const pollInterval = time.Second

// Fetcher fetches a configuration from an upstream, conditionally on the ETag
// of a representation already held: unchanged reports that the upstream
// answered "not modified" for that ETag. *remote.Reader satisfies it.
type Fetcher interface {
	Fetch(ctx context.Context, selector ucs.Selector, etag string) (snapshot ucs.Snapshot, next string, unchanged bool, err error)
}

// RunFile reconciles output with upstream until ctx is canceled. It fetches
// immediately, then polls every pollInterval with the ETag of the
// representation it published last. A new representation atomically replaces
// the file; an upstream that reports the configuration missing removes it;
// any other failure keeps the last good file and is logged, so a transient
// upstream failure never leaves the output empty or partial. A failure is a
// warning, except an upstream that rejects the credential, which is an error
// naming it: that needs an operator, not a retry.
//
// A single agent owns an output path: a second one fails to take its lock.
// RunFile returns nil once ctx ends.
func RunFile(ctx context.Context, upstream Fetcher, selector ucs.Selector, output string, logger *slog.Logger) error {
	syncer, err := newFileSyncer(upstream, selector, output, logger)
	if err != nil {
		return err
	}
	defer syncer.release()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for ctx.Err() == nil {
		syncer.reconcile(ctx)

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}

	return nil
}

// fileSyncer keeps one output file in step with one upstream selector. It
// holds the exclusive lock on the output for as long as it runs.
type fileSyncer struct {
	upstream Fetcher
	selector ucs.Selector
	// output is the absolute path of the file and dir its resolved directory.
	output, dir string
	// etag identifies the representation the file holds; empty when it holds
	// none, which makes the next fetch unconditional.
	etag   string
	lock   *os.File
	logger *slog.Logger
}

// newFileSyncer resolves output and takes the exclusive lock on it.
func newFileSyncer(upstream Fetcher, selector ucs.Selector, output string, logger *slog.Logger) (*fileSyncer, error) {
	path, err := filepath.Abs(output)
	if err != nil {
		return nil, fmt.Errorf("resolve output path: %w", err)
	}

	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("resolve output directory: %w", err)
	}

	lock, err := os.OpenFile(filepath.Join(dir, filepath.Base(path))+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open output lock: %w", err)
	}

	if err := acquireLock(lock); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("take output lock: %w", err)
	}

	return &fileSyncer{
		upstream: upstream, selector: selector,
		output: filepath.Join(dir, filepath.Base(path)), dir: dir, lock: lock, logger: logger,
	}, nil
}

// release gives up the output lock.
func (a *fileSyncer) release() { _ = a.lock.Close() }

// reconcile brings the file in line with upstream once.
func (a *fileSyncer) reconcile(ctx context.Context) {
	snapshot, next, unchanged, err := a.upstream.Fetch(ctx, a.selector, a.etag)
	switch {
	case errors.Is(err, ucs.ErrMissing):
		a.etag = ""
		if err := a.remove(); err == nil {
			a.logger.Info("configuration missing")
		} else {
			a.warn(ctx, err)
		}
	case errors.Is(err, remote.ErrUnauthorized):
		// Unlike a transient failure this needs an operator: say so at error
		// level, with the cause, instead of a warning that reads as a blip.
		if ctx.Err() == nil {
			a.logger.Error(unauthorizedCredential, "error", err)
		}
	case err != nil:
		a.warn(ctx, err)
	case unchanged:
		// The upstream still holds the representation, but the file may have
		// been removed underneath the agent: fetch it again rather than trust
		// an ETag for a file that is gone.
		if _, statErr := os.Stat(a.output); statErr != nil {
			a.etag = ""
		}
	default:
		if err := publish(a.output, snapshot.YAML); err != nil {
			a.warn(ctx, err)
			return
		}

		a.etag = next
		a.logger.Info("configuration synced", "revision", snapshot.Revision)
	}
}

// remove deletes the file and makes the deletion durable. A file that is
// already gone is not an error.
func (a *fileSyncer) remove() error {
	err := os.Remove(a.output)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("remove output: %w", err)
	}

	return syncDir(a.dir)
}

// warn reports a failed sync, unless it was cut short by the context ending.
func (a *fileSyncer) warn(ctx context.Context, err error) {
	if ctx.Err() == nil {
		a.logger.Warn("configuration sync failed", "error", err)
	}
}

// publish atomically replaces output with data, which must be one YAML
// mapping: it writes and syncs a temporary file in the output directory and
// renames it over the output, then syncs the directory.
func publish(output string, data []byte) error {
	decoder := yaml.NewDecoder(bytes.NewReader(data))

	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return errors.New("upstream must return a YAML mapping")
	}

	if err := decoder.Decode(&doc); !errors.Is(err, io.EOF) {
		return errors.New("upstream must return one YAML document")
	}

	dir := filepath.Dir(output)

	temp, err := os.CreateTemp(dir, ".ucs-*.yaml")
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	// The success path closes the file explicitly, with the error checked,
	// before the rename. These are only leak guards for the error paths, where
	// the temporary file is discarded anyway.
	defer func() { _ = os.Remove(temp.Name()) }()
	defer func() { _ = temp.Close() }()

	if _, err := temp.Write(data); err != nil {
		return fmt.Errorf("write temporary file: %w", err)
	}

	if err := temp.Sync(); err != nil {
		return fmt.Errorf("sync temporary file: %w", err)
	}

	if err := temp.Close(); err != nil {
		return fmt.Errorf("close temporary file: %w", err)
	}

	if err := os.Rename(temp.Name(), output); err != nil {
		return fmt.Errorf("replace output: %w", err)
	}

	return syncDir(dir)
}

func syncDir(dir string) error {
	handle, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open output directory: %w", err)
	}
	defer func() { _ = handle.Close() }()

	if err := handle.Sync(); err != nil {
		return fmt.Errorf("sync output directory: %w", err)
	}

	return nil
}
