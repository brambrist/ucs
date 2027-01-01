// Package archive encodes and validates portable UCS namespace backups.
package archive

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/source"
)

const (
	mediaVersion = 1
	manifestFile = "manifest.json"
	checksumFile = "manifest.sha256"
	// endMarkerSize is the size of the two zero blocks that end a tar file.
	endMarkerSize = 1024
)

var (
	// ErrSourceTooLarge reports a revision source that exceeds
	// source.MaxSourceBytes. Such a source cannot be read back from an
	// archive, so Encode refuses it and Decode reports it by name instead of
	// masking it as a checksum failure.
	ErrSourceTooLarge = errors.New("revision source exceeds the size limit")
	// ErrChecksum reports a manifest or a revision source whose SHA-256
	// checksum does not match.
	ErrChecksum = errors.New("archive checksum mismatch")
)

type manifest struct {
	Version   int                 `json:"version"`
	Heads     []store.ArchiveHead `json:"heads"`
	Revisions []entry             `json:"revisions"`
}

type entry struct {
	Application string `json:"application"`
	store.RevisionMetadata
	RollbackFrom int64  `json:"rollbackFrom,omitempty"`
	File         string `json:"file,omitempty"`
	SHA256       string `json:"sha256,omitempty"`
}

// Encode writes snapshot as a UCS archive: an uncompressed tar file holding a
// versioned JSON manifest, the SHA-256 checksum of the manifest and one YAML
// file per live revision. The snapshot is validated first, so an inconsistent
// one is never encoded. Encode returns store.ErrSourceTooLarge for a revision
// whose source exceeds source.MaxSourceBytes, which an archive could not read
// back, and store.ErrArchiveTooLarge when the archive would exceed
// store.MaxArchiveBytes.
func Encode(snapshot store.ArchiveSnapshot) ([]byte, error) {
	return encode(snapshot, store.MaxArchiveBytes)
}

// encode writes the archive of snapshot, refusing to write more than maxBytes.
func encode(snapshot store.ArchiveSnapshot, maxBytes int64) ([]byte, error) {
	m, err := newManifest(snapshot, source.MaxSourceBytes)
	if err != nil {
		return nil, err
	}

	body, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("encode archive manifest: %w", err)
	}

	out := &cappedArchive{limit: maxBytes}

	writer := tar.NewWriter(out)
	for _, file := range []struct {
		name string
		data []byte
	}{{manifestFile, body}, {checksumFile, []byte(checksum(body))}} {
		if err := writeFile(writer, file.name, file.data); err != nil {
			return nil, fmt.Errorf("write %s: %w", file.name, err)
		}
	}

	for i, revision := range snapshot.Revisions {
		if !revision.Deleted {
			if err := writeFile(writer, m.Revisions[i].File, revision.YAML); err != nil {
				return nil, fmt.Errorf("write %s: %w", m.Revisions[i].File, err)
			}
		}
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("close archive: %w", err)
	}

	return out.Bytes(), nil
}

// newManifest validates snapshot, whose live revisions may carry sources of at
// most limit bytes, and returns the manifest of its archive: one entry per
// revision, naming the file and the checksum of every live source.
func newManifest(snapshot store.ArchiveSnapshot, limit int64) (manifest, error) {
	if err := validate(snapshot, limit); err != nil {
		return manifest{}, err
	}

	m := manifest{Version: mediaVersion, Heads: snapshot.Heads, Revisions: make([]entry, len(snapshot.Revisions))}
	if m.Heads == nil {
		m.Heads = []store.ArchiveHead{}
	}

	for i, revision := range snapshot.Revisions {
		e := entry{Application: revision.Application, RevisionMetadata: revision.Metadata(), RollbackFrom: revision.RollbackFrom}
		if !e.Deleted {
			e.File, e.SHA256 = revisionFile(i), checksum(revision.YAML)
		}

		m.Revisions[i] = e
	}

	return m, nil
}

// Decode reads a UCS archive from input and returns the namespace it holds.
// Everything it reads is checked: the end marker, the entry names and formats,
// the manifest checksum, the revision sequence and lifecycle, and every source
// document. Any deviation is an error that names the entry or the revision it
// concerns. A revision source may be at most source.MaxSourceBytes; a larger
// one reports ErrSourceTooLarge. Decode returns store.ErrArchiveTooLarge when
// the archive exceeds store.MaxArchiveBytes.
func Decode(input io.Reader) (store.ArchiveSnapshot, error) {
	return decode(input, source.MaxSourceBytes)
}

// decode reads an archive whose revision sources may be at most limit bytes.
func decode(input io.Reader, limit int64) (store.ArchiveSnapshot, error) {
	var snapshot store.ArchiveSnapshot

	data, err := io.ReadAll(io.LimitReader(input, store.MaxArchiveBytes+1))
	if err != nil {
		return snapshot, fmt.Errorf("read archive: %w", err)
	}

	if len(data) > store.MaxArchiveBytes {
		return snapshot, store.ErrArchiveTooLarge
	}

	if len(data) < endMarkerSize || !bytes.Equal(data[len(data)-endMarkerSize:], make([]byte, endMarkerSize)) {
		return snapshot, errors.New("missing archive end marker")
	}

	buffer := bytes.NewReader(data)
	reader := tar.NewReader(buffer)

	body, err := readFile(reader, manifestFile, store.MaxArchiveBytes)
	if err != nil {
		return snapshot, fmt.Errorf("%s: %w", manifestFile, err)
	}

	digest, err := readFile(reader, checksumFile, sha256.Size*2)
	if err != nil {
		return snapshot, fmt.Errorf("%s: %w", checksumFile, err)
	}

	if string(digest) != checksum(body) {
		return snapshot, fmt.Errorf("%w: %s", ErrChecksum, manifestFile)
	}

	m, err := parseManifest(body)
	if err != nil {
		return snapshot, err
	}

	snapshot.Heads = m.Heads
	for i := range m.Revisions {
		revision, err := m.source(i, reader, limit)
		if err != nil {
			return store.ArchiveSnapshot{}, fmt.Errorf("revision %s/%d: %w", m.Revisions[i].Application, m.Revisions[i].Number, err)
		}

		snapshot.Revisions = append(snapshot.Revisions, revision)
	}

	if _, err := reader.Next(); err != io.EOF || buffer.Len() != 0 {
		return store.ArchiveSnapshot{}, errors.New("unexpected trailing archive data")
	}

	if err := validate(snapshot, limit); err != nil {
		return store.ArchiveSnapshot{}, err
	}

	return snapshot, nil
}

// parseManifest decodes the manifest, which must carry this media version and
// have neither unknown fields nor anything after it.
func parseManifest(body []byte) (manifest, error) {
	var m manifest

	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(&m); err != nil || m.Version != mediaVersion || m.Heads == nil || m.Revisions == nil {
		return m, errors.New("invalid archive manifest")
	}

	if err := decoder.Decode(new(any)); err != io.EOF {
		return m, errors.New("extra manifest data")
	}

	return m, nil
}

// source reads the source document of the revision at index and checks its
// reference and its checksum. A tombstone has none.
func (m *manifest) source(index int, reader *tar.Reader, limit int64) (store.Revision, error) {
	e := m.Revisions[index]

	revision := store.Revision{
		Application: e.Application, Number: e.Number, Deleted: e.Deleted, Actor: e.Actor,
		Operation: e.Operation, CreatedAt: e.CreatedAt, RollbackFrom: e.RollbackFrom,
	}
	if e.Deleted {
		if e.File != "" || e.SHA256 != "" {
			return revision, errors.New("tombstone has a source reference")
		}

		return revision, nil
	}

	if e.File != revisionFile(index) {
		return revision, fmt.Errorf("invalid source reference %q", e.File)
	}

	var err error
	if revision.YAML, err = readFile(reader, e.File, limit); err != nil {
		return revision, err
	}

	if checksum(revision.YAML) != e.SHA256 {
		return revision, fmt.Errorf("%w: %s", ErrChecksum, e.File)
	}

	return revision, nil
}

// validate checks that snapshot is a consistent namespace: every head has its
// latest revision, the revisions of an application are numbered in order from
// one, and their lifecycle and sources are well formed. No live revision may
// carry a source of more than limit bytes.
func validate(snapshot store.ArchiveSnapshot, limit int64) error {
	heads := make(map[string]store.ArchiveHead, len(snapshot.Heads))
	for _, head := range snapshot.Heads {
		if head.Application == "" || head.Number < 1 || heads[head.Application].Number != 0 {
			return fmt.Errorf("invalid or duplicate archive head %q", head.Application)
		}

		heads[head.Application] = head
	}

	latest := make(map[string]store.Revision, len(heads))
	for _, revision := range snapshot.Revisions {
		head, exists := heads[revision.Application]
		if err := validateRevision(revision, head, exists, latest[revision.Application], limit); err != nil {
			return fmt.Errorf("revision %s/%d: %w", revision.Application, revision.Number, err)
		}

		latest[revision.Application] = revision
	}

	for app, head := range heads {
		if latest[app].Number != head.Number {
			return fmt.Errorf("archive head %q has no matching revision", app)
		}
	}

	return nil
}

// validateRevision checks one revision against its head, which is zero when
// exists is false, and the revision before it, which is zero for the first.
func validateRevision(revision store.Revision, head store.ArchiveHead, exists bool, prior store.Revision, limit int64) error {
	created := revision.Operation == string(store.Create)
	if !exists || revision.Number < 1 || revision.Number > head.Number ||
		(prior.Number != 0 && revision.Number-1 != prior.Number) || revision.Actor == "" || revision.CreatedAt.IsZero() {
		return errors.New("invalid archive revision metadata or sequence")
	}

	if (revision.Number == 1 && !created) || (prior.Number != 0 && prior.Deleted != created) {
		return errors.New("invalid archive lifecycle")
	}

	switch store.Operation(revision.Operation) {
	case store.Create, store.Update, store.Delete:
		if revision.RollbackFrom != 0 {
			return errors.New("unexpected rollback reference")
		}
	case store.Rollback:
		if revision.RollbackFrom < 1 || revision.RollbackFrom >= revision.Number {
			return errors.New("invalid rollback reference")
		}
	default:
		return fmt.Errorf("invalid operation %q", revision.Operation)
	}

	if revision.Deleted != (revision.Operation == string(store.Delete)) ||
		(revision.Number == head.Number && revision.Deleted != head.Deleted) {
		return errors.New("inconsistent tombstone")
	}

	if revision.Deleted {
		if len(revision.YAML) != 0 {
			return errors.New("tombstone contains source data")
		}

		return nil
	}

	if int64(len(revision.YAML)) > limit {
		return fmt.Errorf("%w: %d bytes, %d allowed", ErrSourceTooLarge, len(revision.YAML), limit)
	}

	parsed, err := source.Parse(revision.YAML, uint64(revision.Number))
	if err != nil {
		return err
	}

	if parsed.Application() != revision.Application {
		return fmt.Errorf("source declares application %q", parsed.Application())
	}

	return nil
}

func checksum(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

func revisionFile(index int) string {
	return fmt.Sprintf("revisions/%d.yaml", index)
}

func writeFile(writer *tar.Writer, name string, data []byte) error {
	if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), Format: tar.FormatUSTAR}); err != nil {
		return err
	}

	_, err := writer.Write(data)

	return err
}

// readFile reads the next entry, which must be a regular USTAR file of at most
// limit bytes called name.
func readFile(reader *tar.Reader, name string, limit int64) ([]byte, error) {
	header, err := reader.Next()
	if err != nil || header.Name != name || header.Typeflag != tar.TypeReg || header.Size < 0 || header.Format != tar.FormatUSTAR {
		return nil, errors.New("invalid archive entry")
	}

	if header.Size > limit {
		return nil, fmt.Errorf("%w: %d bytes, %d allowed", ErrSourceTooLarge, header.Size, limit)
	}

	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}

	return data, nil
}

// cappedArchive is the buffer an archive is written to. It refuses to grow
// past limit.
type cappedArchive struct {
	bytes.Buffer
	limit int64
}

func (a *cappedArchive) Write(data []byte) (int, error) {
	if int64(len(data)) > a.limit-int64(a.Len()) {
		return 0, store.ErrArchiveTooLarge
	}

	return a.Buffer.Write(data)
}
