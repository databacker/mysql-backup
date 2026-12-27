package s3

import (
	"bytes"
	"context"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	log "github.com/sirupsen/logrus"
)

func TestPullFromPathInBucket(t *testing.T) {
	const (
		bucket  = "backups"
		dumpKey = "prod/db_backup.tgz"
	)
	content := []byte("dump contents")

	backend := s3mem.New()
	if err := backend.CreateBucket(bucket); err != nil {
		t.Fatalf("failed to create bucket: %v", err)
	}
	if _, err := backend.PutObject(bucket, dumpKey, map[string]string{}, bytes.NewReader(content), int64(len(content))); err != nil {
		t.Fatalf("failed to put object: %v", err)
	}
	server := httptest.NewServer(gofakes3.New(backend).Server())
	defer server.Close()

	handler := New(url.URL{Scheme: "s3", Host: bucket, Path: "/prod"},
		WithEndpoint(server.URL),
		WithPathStyle(),
		WithRegion("us-east-1"),
		WithAccessKeyId("key"),
		WithSecretAccessKey("secret"),
	)
	target := filepath.Join(t.TempDir(), "db_backup.tgz")

	n, err := handler.Pull(context.Background(), "db_backup.tgz", target, log.NewEntry(log.New()))
	if err != nil {
		t.Fatalf("failed to pull: %v", err)
	}
	if n != int64(len(content)) {
		t.Errorf("pulled %d bytes instead of expected %d", n, len(content))
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("failed to read pulled file: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("pulled content mismatch: got %q, want %q", got, content)
	}
}

// The target path is a directory: listing it must not include keys that only
// share it as a string prefix, or prune deletes another target's backups.
func TestReadDirDoesNotListSiblingPrefixes(t *testing.T) {
	const bucket = "backups"
	keys := []string{
		"mysql-staging/db_backup.tgz",
		"mysql.old/db_backup.tgz",
		"mysql/2026/db_backup.tgz",
		"mysql/db_backup.tgz",
	}

	backend := s3mem.New()
	if err := backend.CreateBucket(bucket); err != nil {
		t.Fatalf("failed to create bucket: %v", err)
	}
	for _, key := range keys {
		if _, err := backend.PutObject(bucket, key, map[string]string{}, bytes.NewReader(nil), 0); err != nil {
			t.Fatalf("failed to put object: %v", err)
		}
	}
	server := httptest.NewServer(gofakes3.New(backend).Server())
	defer server.Close()

	own := []string{"mysql/2026/db_backup.tgz", "mysql/db_backup.tgz"}
	for _, tt := range []struct {
		path string
		want []string
	}{
		{"/mysql", own},
		{"/mysql/", own},
		{"", keys},
		{"/", keys},
	} {
		handler := New(url.URL{Scheme: "s3", Host: bucket, Path: tt.path},
			WithEndpoint(server.URL),
			WithPathStyle(),
			WithRegion("us-east-1"),
			WithAccessKeyId("key"),
			WithSecretAccessKey("secret"),
		)

		files, err := handler.ReadDir(context.Background(), "", log.NewEntry(log.New()))
		if err != nil {
			t.Fatalf("path %q: failed to read directory: %v", tt.path, err)
		}
		var got []string
		for _, f := range files {
			got = append(got, f.Name())
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("path %q: listed %v, want %v", tt.path, got, tt.want)
		}
	}
}
