package store

import "errors"

// MaxArchiveBytes bounds the size of a namespace archive in bytes, both when
// one is read and when the namespace is exported.
const MaxArchiveBytes = 64 << 20

var (
	// ErrArchiveTooLarge reports an archive, or a namespace being exported, that
	// exceeds MaxArchiveBytes.
	ErrArchiveTooLarge = errors.New("archive exceeds the supported size")
	// ErrNamespacePopulated reports a restore into a namespace that already holds
	// heads or revisions.
	ErrNamespacePopulated = errors.New("restore destination is populated")
)

// ArchiveHead is one application's head as an archive stores it: the
// application, the number of its latest revision, and whether that revision is
// a tombstone.
type ArchiveHead struct {
	Application string `bson:"_id" json:"application"`
	Number      int64  `bson:"number" json:"revision"`
	Deleted     bool   `bson:"deleted" json:"deleted"`
}

// ArchiveSnapshot is a portable copy of a whole namespace: every head and every
// retained revision. It is what the archive package encodes and decodes, and
// what the driver exports and restores in one transaction.
type ArchiveSnapshot struct {
	Heads     []ArchiveHead
	Revisions []Revision
}
