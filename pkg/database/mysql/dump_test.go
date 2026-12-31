package mysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsIgnoredTable(t *testing.T) {
	tests := []struct {
		name         string
		schema       string
		ignoreTables []string
		tableName    string
		expected     bool
	}{
		{"exact table name match", "mydb", []string{"mytable"}, "mytable", true},
		{"table name no match", "mydb", []string{"othertable"}, "mytable", false},
		{"qualified match same schema", "backuppc", []string{"backuppc.hosts"}, "hosts", true},
		{"qualified match wrong schema", "otherdb", []string{"backuppc.hosts"}, "hosts", false},
		{"qualified match wrong table", "backuppc", []string{"backuppc.hosts"}, "summary", false},
		{"multiple entries with qualified match", "backuppc", []string{"otherdb.foo", "backuppc.hosts"}, "hosts", true},
		{"multiple entries no match", "backuppc", []string{"otherdb.foo", "otherdb.bar"}, "hosts", false},
		{"mixed qualified and unqualified", "mydb", []string{"backuppc.hosts", "globaltable"}, "globaltable", true},
		{"empty ignore list", "mydb", []string{}, "mytable", false},
		{"nil ignore list", "mydb", nil, "mytable", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := &Data{
				Schema:       tt.schema,
				IgnoreTables: tt.ignoreTables,
			}
			got := data.isIgnoredTable(tt.tableName)
			if got != tt.expected {
				t.Errorf("isIgnoredTable(%q) = %v, want %v (schema=%q, ignoreTables=%v)",
					tt.tableName, got, tt.expected, tt.schema, tt.ignoreTables)
			}
		})
	}
}

// sessionConnector opens connections that record their own statements.
type sessionConnector struct{ conns []*sessionConn }

func (c *sessionConnector) Connect(context.Context) (driver.Conn, error) {
	conn := &sessionConn{}
	c.conns = append(c.conns, conn)
	return conn, nil
}
func (c *sessionConnector) Driver() driver.Driver { return nil }

type sessionConn struct{ statements []string }

func (c *sessionConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c *sessionConn) Close() error                        { return nil }
func (c *sessionConn) Begin() (driver.Tx, error)           { return c, nil }
func (c *sessionConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return c, nil
}
func (c *sessionConn) Commit() error   { return nil }
func (c *sessionConn) Rollback() error { return nil }
func (c *sessionConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.statements = append(c.statements, query)
	return driver.RowsAffected(0), nil
}
func (c *sessionConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.statements = append(c.statements, query)
	switch query {
	case "SELECT version()":
		return &singleRow{values: []driver.Value{"8.4.0"}}, nil
	case "SELECT @@character_set_database, @@collation_database":
		return &singleRow{values: []driver.Value{"utf8mb4", "utf8mb4_general_ci"}}, nil
	default:
		return &singleRow{read: true}, nil
	}
}

type singleRow struct {
	values []driver.Value
	read   bool
}

func (r *singleRow) Columns() []string { return make([]string, len(r.values)) }
func (r *singleRow) Close() error      { return nil }
func (r *singleRow) Next(dest []driver.Value) error {
	if r.read {
		return io.EOF
	}
	r.read = true
	copy(dest, r.values)
	return nil
}

func TestDumpReadsFromConnectionWithSelectedSchema(t *testing.T) {
	connector := &sessionConnector{}
	db := sql.OpenDB(connector)
	defer func() { _ = db.Close() }()
	// never reuse a connection, as when a parallel dump takes the released one
	db.SetMaxIdleConns(0)

	require.NoError(t, (&Data{Out: io.Discard, Connection: db, Schema: "shop"}).Dump())

	for _, conn := range connector.conns {
		for i, statement := range conn.statements {
			if statement == "SHOW FULL TABLES" {
				require.Contains(t, conn.statements[:i], "USE `shop`")
				return
			}
		}
	}
	t.Fatal("tables were never listed")
}
