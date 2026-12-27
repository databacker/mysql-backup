package test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadBackupArchive(t *testing.T) {
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	tw := tar.NewWriter(gz)
	for _, name := range []string{"first.sql", "second.sql"} {
		data := []byte("SELECT 1;\n")
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(data))}))
		_, err := tw.Write(data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	data := compressed.Bytes()
	t.Run("all members", func(t *testing.T) {
		members, err := readBackupArchive(bytes.NewReader(data))
		require.NoError(t, err)
		require.Equal(t, map[string][]byte{"first.sql": []byte("SELECT 1;\n"), "second.sql": []byte("SELECT 1;\n")}, members)
	})
	t.Run("truncated trailer", func(t *testing.T) {
		_, err := readBackupArchive(bytes.NewReader(data[:len(data)-4]))
		require.Error(t, err)
	})
	t.Run("invalid checksum", func(t *testing.T) {
		damaged := bytes.Clone(data)
		damaged[len(damaged)-8] ^= 1
		_, err := readBackupArchive(bytes.NewReader(damaged))
		require.Error(t, err)
	})
}

func TestFilterLines(t *testing.T) {
	line := "INSERT INTO t VALUES ('" + strings.Repeat("x", 128*1024) + "');\n"
	filtered, err := filterLines(strings.NewReader("-- MySQL dump header\n\n" + line))
	require.NoError(t, err)
	require.Equal(t, line, string(filtered))
	sentinel := errors.New("read failed")
	_, err = filterLines(io.MultiReader(strings.NewReader(line), failingReader{sentinel}))
	require.ErrorIs(t, err, sentinel)
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func TestS3TargetKeepsBucketOutOfObjectPrefix(t *testing.T) {
	targets, err := targetToTargets("s3://mybucket/", containerPort{}, t.TempDir())
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, "/backups/"+targets[0].ID()+"/00/data", targets[0].Path())
	require.Contains(t, targets[0].String(), "s3://mybucket/backups/")
}
