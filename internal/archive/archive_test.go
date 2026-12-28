package archive

import (
	"bytes"
	"os"
	"testing"
	"time"

	store "github.com/brambrist/ucs/internal/store/mongo"
)

func TestDecodeRejectsDamagedArchive(t *testing.T) {
	yaml, err := os.ReadFile("../../specs/001-unified-config/examples/checkout.yaml")
	if err != nil {
		t.Fatal(err)
	}
	snapshot := store.ArchiveSnapshot{
		Heads: []store.ArchiveHead{{Application: "checkout", Number: 1}},
		Revisions: []store.Revision{{
			Application: "checkout", Number: 1, Actor: "archive-test", Operation: "create",
			CreatedAt: time.Unix(1, 0).UTC(), YAML: yaml,
		}},
	}
	data, err := Encode(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		data []byte
	}{
		{"missing end marker", data[:len(data)-512]},
		{"trailing data", append(bytes.Clone(data), make([]byte, 512)...)},
		{"manifest checksum mismatch", bytes.Replace(data, []byte("archive-test"), []byte("archive-Test"), 1)},
		{"source checksum mismatch", bytes.Replace(data, []byte("Settings for outgoing requests"), []byte("settings for outgoing requests"), 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if bytes.Equal(data, test.data) {
				t.Fatal("damaged archive equals original")
			}
			if _, err := Decode(bytes.NewReader(test.data)); err == nil {
				t.Fatal("invalid archive accepted")
			}
		})
	}
}
