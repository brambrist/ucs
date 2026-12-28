package cli

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fixedEnv builds a getenv function over a table; unlisted names are unset.
func fixedEnv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

// Every command must resolve the administration URL and its own credential
// through getenv before it connects, so no server is needed.
func TestRunRequiresCredentials(t *testing.T) {
	const loopback = "http://127.0.0.1:1"
	const credential = " to the operator bearer credential"
	sourcePath := filepath.Join(t.TempDir(), "checkout.yaml")
	if err := os.WriteFile(sourcePath, checkoutFixture(t), 0o600); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, test := range []struct {
		name string
		args []string
		env  map[string]string
		want string
	}{
		{
			name: "download without a URL",
			args: []string{"download", "checkout"},
			want: "UCS_ADMIN_URL must be an HTTPS or numeric loopback HTTP URL",
		},
		{
			name: "download without a token",
			args: []string{"download", "checkout"},
			env:  map[string]string{"UCS_ADMIN_URL": loopback},
			want: "set UCS_ADMIN_TOKEN" + credential,
		},
		{
			name: "upload without a token",
			args: []string{"upload", sourcePath, "--create"},
			env:  map[string]string{"UCS_ADMIN_URL": loopback},
			want: "set UCS_ADMIN_TOKEN" + credential,
		},
		{
			name: "backup does not borrow the restore token",
			args: []string{"backup"},
			env:  map[string]string{"UCS_ADMIN_URL": loopback, "UCS_RESTORE_TOKEN": "restore-operator"},
			want: "set UCS_BACKUP_TOKEN" + credential,
		},
		{
			name: "restore does not borrow the backup token",
			args: []string{"restore", "--from", "backup.tar"},
			env:  map[string]string{"UCS_ADMIN_URL": loopback, "UCS_BACKUP_TOKEN": "backup-operator"},
			want: "set UCS_RESTORE_TOKEN" + credential,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := Run(t.Context(), test.args, fixedEnv(test.env), io.Discard, logger)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Run() = %v, want an error containing %q", err, test.want)
			}
		})
	}
}
