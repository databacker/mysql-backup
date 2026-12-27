package test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/databacker/mysql-backup/pkg/compression"
	"github.com/databacker/mysql-backup/pkg/core"
	"github.com/databacker/mysql-backup/pkg/storage"
	"github.com/databacker/mysql-backup/pkg/storage/credentials"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestIntegrationRestore(t *testing.T) {
	CheckSkipIntegration(t, t.Name())
	t.Parallel()
	dc := newDockerContext(t)
	fixture := newBackupFixture(t, dc)
	source := restoreConnection(t, fixture.mysql)
	seedRestoreExtras(t, source)
	destinationServer, destination := restoreDestination(t, dc)
	expected := make(map[string]map[string][][]string)
	for _, name := range restoreSchemas {
		expected[name] = restoreSnapshot(t, source, name)
	}
	verify := func(t *testing.T) {
		t.Helper()
		require.Equal(t, restoreSchemas, schemaNames(t, destination))
		for _, name := range restoreSchemas {
			require.Equal(t, expected[name], restoreSnapshot(t, destination, name), "database %s differs", name)
		}
		verifyRestoreBehavior(t, destination)
	}
	// All cases share servers and run serially; only storage/workspaces are per case.
	runRestore := func(t *testing.T, opts core.RestoreOptions) error {
		t.Helper()
		resetRestoreDestination(t, destination)
		opts.DBConn = destination
		err := (&core.Executor{Logger: log.New()}).Restore(dc.ctx, opts)
		db, dbErr := destination.MySQL()
		require.NoError(t, dbErr)
		var checks int
		require.NoError(t, db.QueryRow("SELECT @@SESSION.FOREIGN_KEY_CHECKS").Scan(&checks))
		require.Equal(t, 1, checks, "restore must reset foreign key checks on success and failure")
		return err
	}
	t.Run("roundtrip", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			compressor compression.Compressor
			compact    bool
		}{
			{"gzip", &compression.GzipCompressor{}, false},
			{"compact", &compression.GzipCompressor{}, true},
			{"bzip2", &compression.Bzip2Compressor{}, false},
			{"none", &compression.NoCompressor{}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store := localRestoreStorage(t)
				name := dumpForRestore(t, dc.ctx, source, store, tc.compressor, restoreSchemas, tc.compact)
				require.NoError(t, runRestore(t, core.RestoreOptions{Target: store, TargetFile: name, Compressor: tc.compressor}))
				verify(t)
			})
		}
	})
	t.Run("native-dump", func(t *testing.T) {
		stdout, stderr, code, err := dc.execInContainer(dc.ctx, fixture.mysql.id, []string{"mysqldump", "-uroot", "-p" + mysqlRootPass, "--routines", "--triggers", "--hex-blob", "--databases", "tester", "second", "emptydb"})
		require.NoError(t, err)
		require.Zero(t, code, "native dump: %s", stderr)
		compressor := &compression.GzipCompressor{}
		file := packRestoreSQL(t, compressor, map[string][]byte{"native.sql": stdout, "notes.txt": []byte("sidecar, not SQL")})
		store := localRestoreStorage(t)
		name := uploadRestoreFile(t, dc.ctx, store, file)
		require.NoError(t, runRestore(t, core.RestoreOptions{Target: store, TargetFile: name, Compressor: compressor}))
		verify(t)
	})
	t.Run("native-import", func(t *testing.T) {
		resetRestoreDestination(t, destination)
		store := localRestoreStorage(t)
		name := dumpForRestore(t, dc.ctx, source, store, &compression.GzipCompressor{}, restoreSchemas, false)
		file := filepath.Join(t.TempDir(), "dump.tgz")
		_, err := store.Pull(dc.ctx, name, file, log.New().WithField("test", t.Name()))
		require.NoError(t, err)
		f, err := os.Open(file)
		require.NoError(t, err)
		members, err := readBackupArchive(f)
		require.NoError(t, f.Close())
		require.NoError(t, err)
		require.Len(t, members, len(restoreSchemas))
		for i, schema := range restoreSchemas {
			var data []byte
			for name, sql := range members {
				if bytes.HasPrefix([]byte(name), []byte(schema+"_")) {
					data = sql
				}
			}
			require.NotEmpty(t, data, "missing SQL for %s", schema)
			// SQL is copied through a bind mount, not shell arguments (large inserts
			// exceed Linux's per-argument limit). The native client owns parsing.
			hostFile := filepath.Join(t.TempDir(), fmt.Sprintf("%d.sql", i))
			require.NoError(t, os.WriteFile(hostFile, data, 0600))
			// Use Docker archive copy to avoid assumptions about destination mount paths.
			copySQLToContainer(t, dc, destinationServer.id, hostFile)
		}
		verify(t)
	})
	t.Run("mappings", func(t *testing.T) {
		for _, mapping := range []map[string]string{{"second": "renamed"}, {"second": "renamed", "emptydb": "renamed_empty"}} {
			t.Run(fmt.Sprint(len(mapping)), func(t *testing.T) {
				store := localRestoreStorage(t)
				name := dumpForRestore(t, dc.ctx, source, store, &compression.GzipCompressor{}, []string{"second", "emptydb"}, false)
				require.NoError(t, runRestore(t, core.RestoreOptions{Target: store, TargetFile: name, DatabasesMap: mapping}))
				names := schemaNames(t, destination)
				require.Contains(t, names, "renamed")
				require.NotContains(t, names, "second")
				db, err := destination.MySQL()
				require.NoError(t, err)
				require.Equal(t, [][]string{{"1", "bytes:7365636f6e64206461746162617365"}}, querySnapshot(t, db, "SELECT id,label FROM renamed.marker"))
				if len(mapping) == 2 {
					require.Equal(t, []string{"renamed", "renamed_empty"}, names)
				} else {
					require.Equal(t, []string{"emptydb", "renamed"}, names)
				}
			})
		}
	})
	t.Run("qualified-view-mapping-limitation", func(t *testing.T) {
		sql := []byte("CREATE DATABASE `original`;\nUSE `original`;\nCREATE TABLE t(id INT);\nCREATE VIEW v AS SELECT id FROM `original`.t;\n")
		store := localRestoreStorage(t)
		name := uploadRestoreFile(t, dc.ctx, store, packRestoreSQL(t, &compression.GzipCompressor{}, map[string][]byte{"schema.sql": sql}))
		err := runRestore(t, core.RestoreOptions{Target: store, TargetFile: name, DatabasesMap: map[string]string{"original": "renamed"}})
		require.ErrorContains(t, err, "original")
		require.Equal(t, []string{"renamed"}, schemaNames(t, destination))
	})
	t.Run("storage", func(t *testing.T) {
		t.Run("s3", func(t *testing.T) {
			backend := s3mem.New()
			require.NoError(t, backend.CreateBucket(bucketName))
			server := httptest.NewServer(gofakes3.New(backend).Server())
			t.Cleanup(server.Close)
			store, err := storage.ParseURL("s3://"+bucketName+"/restore", credentials.Creds{AWS: credentials.AWSCreds{Endpoint: server.URL, Region: "us-east-1", AccessKeyID: "test", SecretAccessKey: "test", PathStyle: true}})
			require.NoError(t, err)
			name := dumpForRestore(t, dc.ctx, source, store, &compression.GzipCompressor{}, restoreSchemas, false)
			require.NoError(t, runRestore(t, core.RestoreOptions{Target: store, TargetFile: name}))
			verify(t)
		})
		t.Run("scp", func(t *testing.T) {
			local := localRestoreStorage(t)
			name := dumpForRestore(t, dc.ctx, source, local, &compression.GzipCompressor{}, restoreSchemas, false)
			file := filepath.Join(t.TempDir(), "backup.tgz")
			_, err := local.Pull(dc.ctx, name, file, log.New().WithField("test", t.Name()))
			require.NoError(t, err)
			store := restoreSCPStorage(t, file)
			require.NoError(t, runRestore(t, core.RestoreOptions{Target: store, TargetFile: "backup.tgz"}))
			verify(t)
		})

		t.Run("smb", func(t *testing.T) {
			base := t.TempDir()
			smbDC := newDockerContext(t)
			require.NoError(t, os.Chmod(base, 0777))
			require.NoError(t, smbDC.makeSMB(smbImage))
			_, port, err := smbDC.startSMBContainer(smbImage, "smb-restore", base)
			require.NoError(t, err)
			require.NoError(t, waitForSMB(smbDC.ctx, port))
			store, err := storage.ParseURL(fmt.Sprintf("smb://user:pass@127.0.0.1:%d/auth", port), credentials.Creds{})
			require.NoError(t, err)
			name := dumpForRestore(t, dc.ctx, source, store, &compression.GzipCompressor{}, restoreSchemas, false)
			require.NoError(t, runRestore(t, core.RestoreOptions{Target: store, TargetFile: name}))
			verify(t)
		})
	})
	t.Run("failures", func(t *testing.T) {
		t.Run("missing", func(t *testing.T) {
			err := runRestore(t, core.RestoreOptions{Target: localRestoreStorage(t), TargetFile: "missing.tgz"})
			require.ErrorContains(t, err, "failed to pull")
			require.Empty(t, schemaNames(t, destination))
		})
		for _, kind := range []string{"truncated", "checksum", "empty", "invalid-sql"} {
			t.Run(kind, func(t *testing.T) {
				members := map[string][]byte{"bad.sql": []byte("CREATE DATABASE `partial`;\nUSE `partial`;\nCREATE TABLE kept(id INT);\nINVALID SQL;\n")}
				if kind == "empty" {
					members = map[string][]byte{"notes.txt": []byte("not a database")}
				}
				file := packRestoreSQL(t, &compression.GzipCompressor{}, members)
				data, err := os.ReadFile(file)
				require.NoError(t, err)
				if kind == "truncated" {
					data = data[:len(data)/2]
				}
				if kind == "checksum" {
					data[len(data)-8] ^= 1
				}
				require.NoError(t, os.WriteFile(file, data, 0600))
				store := localRestoreStorage(t)
				name := uploadRestoreFile(t, dc.ctx, store, file)
				opts := core.RestoreOptions{Target: store, TargetFile: name}
				marker := filepath.Join(t.TempDir(), "post-ran")
				if kind == "invalid-sql" {
					post := t.TempDir()
					require.NoError(t, os.WriteFile(filepath.Join(post, "hook.sh"), []byte(fmt.Sprintf("#!/bin/sh\ntouch %q\n", marker)), 0700))
					opts.PostRestoreScripts = post
				}
				err = runRestore(t, opts)
				require.NoFileExists(t, marker, "failed SQL must not run post-restore hooks")
				require.Error(t, err)
				if kind == "invalid-sql" {
					require.Equal(t, []string{"partial"}, schemaNames(t, destination))
					db, dbErr := destination.MySQL()
					require.NoError(t, dbErr)
					require.Empty(t, querySnapshot(t, db, "SELECT id FROM partial.kept"), "DDL survives the failed restore")
				} else {
					require.Empty(t, schemaNames(t, destination))
				}
			})
		}
		t.Run("denied-storage", func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "denied", http.StatusForbidden) }))
			t.Cleanup(server.Close)
			store, err := storage.ParseURL("s3://"+bucketName+"/restore", credentials.Creds{AWS: credentials.AWSCreds{Endpoint: server.URL, Region: "us-east-1", AccessKeyID: "denied", SecretAccessKey: "denied", PathStyle: true}})
			require.NoError(t, err)
			require.ErrorContains(t, runRestore(t, core.RestoreOptions{Target: store, TargetFile: "backup.tgz"}), "failed to pull")
			require.Empty(t, schemaNames(t, destination))
		})
		t.Run("database-permission", func(t *testing.T) {
			resetRestoreDestination(t, destination)
			limited := restrictedRestoreConnection(t, destinationServer)
			store := localRestoreStorage(t)
			name := dumpForRestore(t, dc.ctx, source, store, &compression.GzipCompressor{}, []string{"second"}, false)
			err := (&core.Executor{Logger: log.New()}).Restore(context.Background(), core.RestoreOptions{DBConn: limited, Target: store, TargetFile: name})
			require.ErrorContains(t, err, "denied")
			require.Empty(t, schemaNames(t, destination))
		})
	})
	// Behavioral verification mutated only the destination.
	for _, name := range restoreSchemas {
		require.Equal(t, expected[name], restoreSnapshot(t, source, name), "source %s was modified", name)
	}
}
