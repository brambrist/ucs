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
	maxSource    = 1 << 20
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
// one is never encoded. Encode returns store.ErrArchiveTooLarge when the
// archive would exceed store.MaxArchiveBytes.
func Encode(snapshot store.ArchiveSnapshot) ([]byte, error) {
	if err := validate(snapshot); err != nil {
		return nil, err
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
	body, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}

	var out cappedArchive
	writer := tar.NewWriter(&out)
	if err := writeFile(writer, manifestFile, body); err != nil {
		return nil, err
	}
	if err := writeFile(writer, checksumFile, []byte(checksum(body))); err != nil {
		return nil, err
	}
	for i, revision := range snapshot.Revisions {
		if !revision.Deleted {
			if err := writeFile(writer, m.Revisions[i].File, revision.YAML); err != nil {
				return nil, err
			}
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Decode reads a UCS archive from input and returns the namespace it holds.
// Everything it reads is checked: the end marker, the entry names and formats,
// the manifest checksum, the revision sequence and lifecycle, and every source
// document; any deviation is an error. It returns store.ErrArchiveTooLarge when
// the archive exceeds store.MaxArchiveBytes.
func Decode(input io.Reader) (store.ArchiveSnapshot, error) {
	var snapshot store.ArchiveSnapshot
	data, err := io.ReadAll(io.LimitReader(input, store.MaxArchiveBytes+1))
	if err != nil {
		return snapshot, err
	}
	if len(data) > store.MaxArchiveBytes {
		return snapshot, store.ErrArchiveTooLarge
	}
	const endSize = 1024
	if len(data) < endSize || !bytes.Equal(data[len(data)-endSize:], make([]byte, endSize)) {
		return snapshot, errors.New("missing archive end marker")
	}
	buffer := bytes.NewReader(data)
	reader := tar.NewReader(buffer)
	body, err := readFile(reader, manifestFile, store.MaxArchiveBytes)
	if err != nil {
		return snapshot, err
	}
	digest, err := readFile(reader, checksumFile, sha256.Size*2)
	if err != nil || string(digest) != checksum(body) {
		return snapshot, errors.New("invalid manifest checksum")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	var m manifest
	if err := decoder.Decode(&m); err != nil || m.Version != mediaVersion || m.Heads == nil || m.Revisions == nil {
		return snapshot, errors.New("invalid archive manifest")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return snapshot, errors.New("extra manifest data")
	}
	snapshot.Heads = m.Heads
	for i, e := range m.Revisions {
		revision := store.Revision{
			Application: e.Application, Number: e.Number, Deleted: e.Deleted, Actor: e.Actor,
			Operation: e.Operation, CreatedAt: e.CreatedAt, RollbackFrom: e.RollbackFrom,
		}
		if e.Deleted {
			if e.File != "" || e.SHA256 != "" {
				return store.ArchiveSnapshot{}, errors.New("tombstone has a source reference")
			}
		} else {
			if e.File != revisionFile(i) {
				return store.ArchiveSnapshot{}, errors.New("invalid revision source reference")
			}
			revision.YAML, err = readFile(reader, e.File, maxSource)
			if err != nil || checksum(revision.YAML) != e.SHA256 {
				return store.ArchiveSnapshot{}, errors.New("invalid revision source checksum")
			}
		}
		snapshot.Revisions = append(snapshot.Revisions, revision)
	}
	if _, err := reader.Next(); err != io.EOF || buffer.Len() != 0 {
		return store.ArchiveSnapshot{}, errors.New("unexpected trailing archive data")
	}
	if err := validate(snapshot); err != nil {
		return store.ArchiveSnapshot{}, err
	}
	return snapshot, nil
}

func validate(snapshot store.ArchiveSnapshot) error {
	heads := make(map[string]store.ArchiveHead, len(snapshot.Heads))
	for _, head := range snapshot.Heads {
		if head.Application == "" || head.Number < 1 || heads[head.Application].Number != 0 {
			return errors.New("invalid or duplicate archive head")
		}
		heads[head.Application] = head
	}
	latest := make(map[string]store.Revision, len(heads))
	for _, revision := range snapshot.Revisions {
		head, exists := heads[revision.Application]
		prior := latest[revision.Application]
		if !exists || revision.Number < 1 || revision.Number > head.Number ||
			(prior.Number != 0 && revision.Number-1 != prior.Number) || revision.Actor == "" || revision.CreatedAt.IsZero() {
			return errors.New("invalid archive revision metadata or sequence")
		}
		created := revision.Operation == string(store.Create)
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
			return errors.New("invalid revision operation")
		}
		if revision.Deleted != (revision.Operation == string(store.Delete)) ||
			(revision.Number == head.Number && revision.Deleted != head.Deleted) {
			return errors.New("inconsistent tombstone")
		}
		if revision.Deleted {
			if len(revision.YAML) != 0 {
				return errors.New("tombstone contains source data")
			}
		} else {
			parsed, err := source.Parse(revision.YAML, uint64(revision.Number))
			if err != nil || parsed.Application() != revision.Application {
				return errors.New("invalid archived source")
			}
		}
		latest[revision.Application] = revision
	}
	for app, head := range heads {
		if latest[app].Number != head.Number {
			return errors.New("archive head has no matching revision")
		}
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

func readFile(reader *tar.Reader, name string, limit int64) ([]byte, error) {
	header, err := reader.Next()
	if err != nil || header.Name != name || header.Typeflag != tar.TypeReg ||
		header.Size < 0 || header.Size > limit || header.Format != tar.FormatUSTAR {
		return nil, errors.New("invalid archive entry")
	}
	return io.ReadAll(reader)
}

type cappedArchive struct{ bytes.Buffer }

func (a *cappedArchive) Write(data []byte) (int, error) {
	if len(data) > store.MaxArchiveBytes-a.Len() {
		return 0, store.ErrArchiveTooLarge
	}
	return a.Buffer.Write(data)
}
