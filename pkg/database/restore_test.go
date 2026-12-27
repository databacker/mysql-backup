package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// recordingDriver records every statement executed through it.
type recordingDriver struct{ statements *[]string }

func (d recordingDriver) Open(string) (driver.Conn, error) { return recordingConn(d), nil }

type recordingConn recordingDriver

func (c recordingConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c recordingConn) Close() error                        { return nil }
func (c recordingConn) Begin() (driver.Tx, error)           { return c, nil }
func (c recordingConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return c, nil
}
func (c recordingConn) Commit() error   { return nil }
func (c recordingConn) Rollback() error { return nil }
func (c recordingConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	*c.statements = append(*c.statements, query)
	if query == "INVALID SQL;" {
		return nil, errors.New("invalid SQL")
	}
	return driver.RowsAffected(0), nil
}

type restoreSettingRows struct{ read bool }

func (r *restoreSettingRows) Columns() []string { return []string{"FOREIGN_KEY_CHECKS"} }
func (r *restoreSettingRows) Close() error      { return nil }
func (r *restoreSettingRows) Next(dest []driver.Value) error {
	if r.read {
		return io.EOF
	}
	r.read = true
	dest[0] = int64(1)
	return nil
}
func (c recordingConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &restoreSettingRows{}, nil
}

func TestRestoreRenamesDatabaseAfterHeaderComments(t *testing.T) {
	var statements []string
	db := sql.OpenDB(recordingRestoreConnector{&recordingDriver{statements: &statements}})
	defer func() { _ = db.Close() }()

	dump := "--\n-- Current Database: `shop`\n--\n\nCREATE DATABASE /*!32312 IF NOT EXISTS*/ `shop`;\n\nUSE `shop`;\n"
	err := Restore(context.Background(), &Connection{sql: db}, map[string]string{"shop": "shop2"},
		[]io.ReadSeeker{strings.NewReader(dump)})

	require.NoError(t, err)
	require.Equal(t, []string{"SET SESSION FOREIGN_KEY_CHECKS=0", "CREATE DATABASE /*!32312 IF NOT EXISTS*/ `shop2`;", "USE `shop2`;", "SET SESSION FOREIGN_KEY_CHECKS=1"}, statements)
}

type recordingRestoreConnector struct{ impl driver.Driver }

func (c recordingRestoreConnector) Connect(context.Context) (driver.Conn, error) {
	return c.impl.Open("")
}

func TestRestoreResetsForeignKeysAfterSQLFailure(t *testing.T) {
	var statements []string
	db := sql.OpenDB(recordingRestoreConnector{&recordingDriver{statements: &statements}})
	defer func() { _ = db.Close() }()
	err := Restore(context.Background(), &Connection{sql: db}, nil, []io.ReadSeeker{strings.NewReader("INVALID SQL;\n")})
	require.ErrorContains(t, err, "invalid SQL")
	require.Equal(t, []string{"SET SESSION FOREIGN_KEY_CHECKS=0", "INVALID SQL;", "SET SESSION FOREIGN_KEY_CHECKS=1"}, statements)
}

func (c recordingRestoreConnector) Driver() driver.Driver { return c.impl }
