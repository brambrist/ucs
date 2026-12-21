package mongo

import "errors"

const MaxArchiveBytes = 64 << 20

var (
	ErrArchiveTooLarge    = errors.New("archive exceeds the supported size")
	ErrNamespacePopulated = errors.New("restore destination is populated")
)

type ArchiveHead struct {
	Application string `bson:"_id" json:"application"`
	Number      int64  `bson:"number" json:"revision"`
	Deleted     bool   `bson:"deleted" json:"deleted"`
}

type ArchiveSnapshot struct {
	Heads     []ArchiveHead
	Revisions []Revision
}
