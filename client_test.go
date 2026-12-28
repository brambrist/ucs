package ucs_test

import (
	"errors"
	"testing"

	"github.com/brambrist/ucs"
)

func TestSelectorValidate(t *testing.T) {
	tests := []struct {
		name     string
		selector ucs.Selector
		valid    bool
	}{
		{"global", ucs.Selector{Application: "checkout"}, true},
		{"zone", ucs.Selector{Application: "checkout", Zone: "dc1"}, true},
		{"host in zone", ucs.Selector{Application: "checkout", Zone: "dc1", Host: "worker"}, true},
		{"empty", ucs.Selector{}, false},
		{"zone without application", ucs.Selector{Zone: "dc1"}, false},
		{"host without zone", ucs.Selector{Application: "checkout", Host: "worker"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.selector.Validate()
			if tt.valid && err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
			if !tt.valid && !errors.Is(err, ucs.ErrInvalidSelector) {
				t.Fatalf("got %v, want ErrInvalidSelector", err)
			}
		})
	}
}
