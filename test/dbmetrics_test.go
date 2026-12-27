package test

import (
	"context"
	"database/sql"
)

// The observer uses root, while only the backup uses mysqlUser.
func backupConnections(ctx context.Context, db *sql.DB) (int, error) {
	var count int
	err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE USER = ?", mysqlUser).Scan(&count)
	return count, err
}
