package buildinfo

import "testing"

func TestDescribe(t *testing.T) {
	Version, Commit, Date = "1.2.3", "abcdef", "2026-12-28T12:00:00Z"

	t.Cleanup(func() {
		Version, Commit, Date = "dev", "unknown", "unknown"
	})

	got := Describe("ucsd")
	if want := "ucsd 1.2.3 (commit abcdef, built 2026-12-28T12:00:00Z)"; got != want {
		t.Fatalf("Describe() = %q, want %q", got, want)
	}
}
