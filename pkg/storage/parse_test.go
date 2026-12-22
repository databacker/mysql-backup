package storage

import (
	"strings"
	"testing"

	"github.com/databacker/mysql-backup/pkg/storage/credentials"
)

func TestStorageURLRedactsCredentials(t *testing.T) {
	cases := []string{
		"smb://backupuser:SuperSecretPass123@127.0.0.1:445/backups",
		"scp://backupuser:SuperSecretPass123@127.0.0.1:22/backups",
		"s3://backupuser:SuperSecretPass123@mybucket/backups",
	}

	for _, raw := range cases {
		store, err := ParseURL(raw, credentials.Creds{})
		if err != nil {
			t.Fatalf("ParseURL(%q) error: %v", raw, err)
		}
		got := store.URL()
		if strings.Contains(got, "SuperSecretPass123") {
			t.Fatalf("URL() leaked cleartext password for %q: %q", raw, got)
		}
		if !strings.Contains(got, "backupuser:xxxxx@") {
			t.Fatalf("expected redacted password in URL() for %q, got %q", raw, got)
		}
	}
}
