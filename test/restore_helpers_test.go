package test

import (
	"archive/tar"
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/databacker/mysql-backup/pkg/compression"
	"github.com/databacker/mysql-backup/pkg/core"
	"github.com/databacker/mysql-backup/pkg/database"
	"github.com/databacker/mysql-backup/pkg/storage"
	"github.com/databacker/mysql-backup/pkg/storage/credentials"
	"github.com/moby/moby/client"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

var restoreSchemas = []string{"emptydb", "second", "tester"}

func restoreConnection(t *testing.T, server containerPort) *database.Connection {
	t.Helper()
	conn := &database.Connection{Host: "127.0.0.1", Port: server.port, User: mysqlRootUser, Pass: mysqlRootPass}
	db, err := conn.MySQL()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return conn
}

func restoreDestination(t *testing.T, dc *dockerContext) (containerPort, *database.Connection) {
	t.Helper()
	server, err := startDatabase(dc, t.TempDir(), mysqlImage, "mysql-restore")
	require.NoError(t, err)
	require.NoError(t, dc.waitForDatabase(server, mysqlRootUser, mysqlRootPass))
	conn := restoreConnection(t, server)
	db, err := conn.MySQL()
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	_, err = db.Exec("SET GLOBAL log_bin_trust_function_creators = 1")
	require.NoError(t, err)
	resetRestoreDestination(t, conn)
	return server, conn
}

func resetRestoreDestination(t *testing.T, conn *database.Connection) {
	t.Helper()
	names, err := database.GetSchemas(conn)
	require.NoError(t, err)
	db, err := conn.MySQL()
	require.NoError(t, err)
	for _, name := range names {
		_, err := db.Exec("DROP DATABASE `" + name + "`")
		require.NoError(t, err)
	}
	require.Empty(t, schemaNames(t, conn))
}

func schemaNames(t *testing.T, conn *database.Connection) []string {
	t.Helper()
	names, err := database.GetSchemas(conn)
	require.NoError(t, err)
	sort.Strings(names)
	return names
}

func seedRestoreExtras(t *testing.T, conn *database.Connection) {
	t.Helper()
	db, err := conn.MySQL()
	require.NoError(t, err)
	for _, statement := range []string{
		"CREATE DATABASE second CHARACTER SET latin1", "CREATE DATABASE emptydb",
		"CREATE TABLE second.marker (id INT PRIMARY KEY, label VARCHAR(30))",
		"INSERT INTO second.marker VALUES (1, 'second database')",
		"CREATE TABLE second.words (id INT PRIMARY KEY, latin VARCHAR(30), txt VARCHAR(30) CHARACTER SET utf8mb4)",
		"INSERT INTO second.words VALUES (1, 'café', 'שלום 😀')",
		"CREATE TABLE tester.empty_table (id INT PRIMARY KEY)",
		"CREATE TABLE tester.parent (id INT PRIMARY KEY)",
		"INSERT INTO tester.parent VALUES (1)",
		"CREATE TABLE tester.edge (id INT PRIMARY KEY AUTO_INCREMENT, parent_id INT, txt LONGTEXT, payload LONGBLOB, amount DECIMAL(30,10), nullable VARCHAR(10), KEY idx_parent(parent_id), CONSTRAINT fk_parent FOREIGN KEY (parent_id) REFERENCES parent(id))",
	} {
		_, err := db.Exec(statement)
		require.NoError(t, err)
	}
	// Parameterization preserves exact bytes independently of dump escaping.
	text := "Unicode שלום 😀 quotes ' and \" backslash \\ newline\nsemicolon;\n" + string(bytes.Repeat([]byte("x"), 128*1024))
	_, err = db.Exec("INSERT INTO tester.edge (parent_id,txt,payload,amount,nullable) VALUES (1,?,?,?,NULL)", text, []byte{0, 1, 39, 92, 255}, "12345678901234567890.1234567890")
	require.NoError(t, err)
}

// Snapshot semantic data and metadata through SQL, independently of our dump
// generator/parser. Ordering is explicit; binary values are encoded losslessly.
func restoreSnapshot(t *testing.T, conn *database.Connection, schema string) map[string][][]string {
	t.Helper()
	db, err := conn.MySQL()
	require.NoError(t, err)
	queries := map[string]string{
		"columns":      "SELECT TABLE_NAME,COLUMN_NAME,COLUMN_TYPE,IS_NULLABLE,COLUMN_DEFAULT,EXTRA FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? ORDER BY TABLE_NAME,ORDINAL_POSITION",
		"indexes":      "SELECT TABLE_NAME,INDEX_NAME,NON_UNIQUE,SEQ_IN_INDEX,COLUMN_NAME FROM information_schema.STATISTICS WHERE TABLE_SCHEMA=? ORDER BY TABLE_NAME,INDEX_NAME,SEQ_IN_INDEX",
		"objects":      "SELECT TABLE_NAME,TABLE_TYPE FROM information_schema.TABLES WHERE TABLE_SCHEMA=? ORDER BY TABLE_NAME",
		"routines":     "SELECT ROUTINE_NAME,ROUTINE_TYPE FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA=? ORDER BY ROUTINE_NAME",
		"triggers":     "SELECT TRIGGER_NAME,EVENT_MANIPULATION,ACTION_TIMING,EVENT_OBJECT_TABLE FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA=? ORDER BY TRIGGER_NAME",
		"foreign_keys": "SELECT TABLE_NAME,COLUMN_NAME,REFERENCED_TABLE_NAME,REFERENCED_COLUMN_NAME FROM information_schema.KEY_COLUMN_USAGE WHERE TABLE_SCHEMA=? AND REFERENCED_TABLE_NAME IS NOT NULL ORDER BY TABLE_NAME,COLUMN_NAME",
	}
	snapshot := make(map[string][][]string)
	for name, query := range queries {
		snapshot[name] = querySnapshot(t, db, query, schema)
	}
	switch schema {
	case "tester":
		for name, query := range map[string]string{
			"people": "SELECT id,name,CAST(j AS CHAR),d,t,dt,ts FROM tester.t1 ORDER BY id",
			"log":    "SELECT id,name FROM tester.t1_log ORDER BY id",
			"view":   "SELECT id,name FROM tester.view1 ORDER BY id",
			"edge":   "SELECT id,parent_id,txt,HEX(payload),CAST(amount AS CHAR),nullable FROM tester.edge ORDER BY id",
			"empty":  "SELECT id FROM tester.empty_table ORDER BY id",
		} {
			snapshot[name] = querySnapshot(t, db, query)
		}
	case "second":
		snapshot["marker"] = querySnapshot(t, db, "SELECT id,label FROM second.marker ORDER BY id")
		snapshot["words"] = querySnapshot(t, db, "SELECT id,latin,txt FROM second.words ORDER BY id")
	}
	return snapshot
}

func querySnapshot(t *testing.T, db *sql.DB, query string, args ...any) [][]string {
	t.Helper()
	rows, err := db.Query(query, args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	require.NoError(t, err)
	result := make([][]string, 0)
	for rows.Next() {
		values := make([]any, len(cols))
		refs := make([]any, len(cols))
		for i := range refs {
			refs[i] = &values[i]
		}
		require.NoError(t, rows.Scan(refs...))
		row := make([]string, len(cols))
		for i, v := range values {
			switch v := v.(type) {
			case nil:
				row[i] = "NULL"
			case []byte:
				row[i] = "bytes:" + hex.EncodeToString(v)
			case time.Time:
				row[i] = v.UTC().Format(time.RFC3339Nano)
			default:
				row[i] = fmt.Sprint(v)
			}
		}
		result = append(result, row)
	}
	require.NoError(t, rows.Err())
	return result
}

func verifyRestoreBehavior(t *testing.T, conn *database.Connection) {
	t.Helper()
	db, err := conn.MySQL()
	require.NoError(t, err)
	_, err = db.Exec("CALL tester.add_person(10,NULL,JSON_OBJECT('ok',true),'2020-01-01','01:02:03','2020-01-01 01:02:03','2020-01-01 01:02:03')")
	require.NoError(t, err)
	var name string
	var length, count, id int
	require.NoError(t, db.QueryRow("SELECT name FROM tester.view1 WHERE id=10").Scan(&name))
	require.Equal(t, "unknown", name)
	require.NoError(t, db.QueryRow("SELECT tester.name_length(?)", name).Scan(&length))
	require.Equal(t, 7, length)
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM tester.t1_log WHERE id=10 AND name='unknown'").Scan(&count))
	require.Equal(t, 1, count)
	_, err = db.Exec("INSERT INTO tester.edge(parent_id,txt) VALUES(1,'next')")
	require.NoError(t, err)
	require.NoError(t, db.QueryRow("SELECT id FROM tester.edge WHERE txt='next'").Scan(&id))
	require.Equal(t, 2, id)
	_, err = db.Exec("INSERT INTO tester.edge(parent_id) VALUES(999)")
	require.Error(t, err, "foreign key must be enforced")
}

func localRestoreStorage(t *testing.T) storage.Storage {
	t.Helper()
	store, err := storage.ParseURL(t.TempDir(), credentials.Creds{})
	require.NoError(t, err)
	return store
}

func dumpForRestore(t *testing.T, ctx context.Context, source *database.Connection, store storage.Storage, compressor compression.Compressor, names []string, compact bool) string {
	t.Helper()
	results, err := (&core.Executor{Logger: log.New()}).Dump(ctx, core.DumpOptions{DBConn: source, DBNames: names, Targets: []storage.Storage{store}, Compressor: compressor, Triggers: true, Routines: true, Compact: compact})
	require.NoError(t, err)
	require.Len(t, results.Uploads, 1)
	return results.Uploads[0].Filename
}

func packRestoreSQL(t *testing.T, compressor compression.Compressor, members map[string][]byte) string {
	t.Helper()
	filename := filepath.Join(t.TempDir(), "backup."+compressor.Extension())
	f, err := os.Create(filename)
	require.NoError(t, err)
	cw, err := compressor.Compress(f)
	require.NoError(t, err)
	tw := tar.NewWriter(cw)
	names := make([]string, 0, len(members))
	for name := range members {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		data := members[name]
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(data))}))
		_, err := tw.Write(data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, cw.Close())
	require.NoError(t, f.Close())
	return filename
}

func uploadRestoreFile(t *testing.T, ctx context.Context, store storage.Storage, file string) string {
	t.Helper()
	name := store.Clean(filepath.Base(file))
	_, err := store.Push(ctx, name, file, log.New().WithField("test", t.Name()))
	require.NoError(t, err)
	return name
}

func restrictedRestoreConnection(t *testing.T, server containerPort) *database.Connection {
	t.Helper()
	conn := &database.Connection{Host: "127.0.0.1", Port: server.port, User: mysqlUser, Pass: mysqlPass}
	db, err := conn.MySQL()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return conn
}

func copySQLToContainer(t *testing.T, dc *dockerContext, cid, file string) {
	t.Helper()
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "restore.sql", Mode: 0600, Size: int64(len(data))}))
	_, err = tw.Write(data)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	_, err = dc.cli.CopyToContainer(dc.ctx, cid, client.CopyToContainerOptions{DestinationPath: "/tmp", Content: &archive})
	require.NoError(t, err)
	_, stderr, code, err := dc.execInContainer(dc.ctx, cid, []string{"sh", "-c", "mysql -uroot -p" + mysqlRootPass + " < /tmp/restore.sql"})
	require.NoError(t, err)
	require.Zero(t, code, "native SQL import: %s", stderr)
}
