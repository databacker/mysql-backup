package test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/databacker/mysql-backup/pkg/compression"
	"github.com/databacker/mysql-backup/pkg/core"
	"github.com/databacker/mysql-backup/pkg/database"
	"github.com/databacker/mysql-backup/pkg/storage"
	"github.com/databacker/mysql-backup/pkg/storage/credentials"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestIntegrationParallelDatabases(t *testing.T) {
	CheckSkipIntegration(t, t.Name())
	t.Parallel()
	dc := newDockerContext(t)
	server, err := startDatabase(dc, t.TempDir(), mysqlImage, "mysql-parallel")
	require.NoError(t, err)
	require.NoError(t, dc.waitForDatabase(server, mysqlRootUser, mysqlRootPass))
	observer := &database.Connection{User: mysqlRootUser, Pass: mysqlRootPass, Host: "127.0.0.1", Port: server.port, MultiStatements: true}
	db, err := observer.MySQL()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	const dbCount, parallelism = 8, 4
	require.NoError(t, setupLargeDatabase(db, dbCount, 1024*1024))
	names := make([]string, dbCount)
	for i := range names {
		names[i] = fmt.Sprintf("db%02d", i+1)
		_, err := db.Exec(fmt.Sprintf("GRANT ALL ON `%s`.* TO 'user'@'%%'", names[i]))
		require.NoError(t, err)
	}
	conn := &database.Connection{User: mysqlUser, Pass: mysqlPass, Host: "127.0.0.1", Port: server.port}
	backupDB, err := conn.MySQL()
	require.NoError(t, err)
	t.Cleanup(func() { _ = backupDB.Close() })
	dir := t.TempDir()
	store, err := storage.ParseURL(dir, credentials.Creds{})
	require.NoError(t, err)
	opts := core.DumpOptions{
		DBConn: conn, DBNames: names, Targets: []storage.Storage{store},
		Compressor: &compression.GzipCompressor{}, Parallelism: parallelism,
		// Hold acquired connections long enough to observe overlap. No minimum
		// connection count is required during startup or the final partial batch.
		PostDumpDelay: time.Second,
	}
	ctx, cancel := context.WithTimeout(dc.ctx, 2*time.Minute)
	defer cancel()
	type outcome struct {
		results core.DumpResults
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		results, err := (&core.Executor{Logger: log.New()}).Dump(ctx, opts)
		done <- outcome{results, err}
	}()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	peak := 0
	var result outcome
loop:
	for {
		select {
		case result = <-done:
			break loop
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
			count, err := backupConnections(ctx, db)
			require.NoError(t, err)
			if count > peak {
				peak = count
			}
			require.LessOrEqual(t, count, parallelism, "backup connections exceeded configured limit")
		}
	}
	require.NoError(t, result.err)
	require.Greater(t, peak, 1, "no overlapping database dumps observed")
	require.Len(t, result.results.Uploads, 1)
	file, err := os.Open(filepath.Join(dir, result.results.Uploads[0].Filename))
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	members, err := readBackupArchive(file)
	require.NoError(t, err)
	require.Len(t, members, dbCount)
	for _, name := range names {
		sql, ok := members[fmt.Sprintf("%s_%s.sql", name, result.results.Timestamp)]
		require.True(t, ok, "missing database %s", name)
		require.Contains(t, string(sql), "INSERT INTO `big1`", "missing data for %s", name)
	}
}
