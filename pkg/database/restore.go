package database

import (
	"bufio"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

var (
	useRegex    = regexp.MustCompile(`(?i)^(USE\s*` + "`" + `)([^\s]+)(` + "`" + `\s*;)$`)
	createRegex = regexp.MustCompile(`(?i)^(CREATE\s+DATABASE\s*(\/\*.*\*\/\s*)?` + "`" + `)([^\s]+)(` + "`" + `\s*(\s*\/\*.*\*\/\s*)?\s*;$)`)
)

func Restore(ctx context.Context, dbconn *Connection, databasesMap map[string]string, readers []io.ReadSeeker) (restoreErr error) {
	db, err := dbconn.MySQL()
	if err != nil {
		return fmt.Errorf("failed to open connection to database: %v", err)
	}

	// Compact dumps omit FOREIGN_KEY_CHECKS setup. Pin one connection so the
	// import can create tables in archive order and restore its session state
	// before returning the connection to the pool, including on SQL failures.
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	var foreignKeyChecks int
	if err := conn.QueryRowContext(ctx, "SELECT @@SESSION.FOREIGN_KEY_CHECKS").Scan(&foreignKeyChecks); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "SET SESSION FOREIGN_KEY_CHECKS=0"); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(cleanup, fmt.Sprintf("SET SESSION FOREIGN_KEY_CHECKS=%d", foreignKeyChecks)); err != nil {
			restoreErr = errors.Join(restoreErr, fmt.Errorf("reset foreign key checks: %w", err))
			// Discard a connection whose session could not be reset.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()

	// load data into database by reading from each reader
	for _, r := range readers {
		tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
		if err != nil {
			return fmt.Errorf("failed to restore database: %w", err)
		}
		reader := bufio.NewReader(r)
		defaultDelimiter := ";" // default delimiter
		delimiter := defaultDelimiter
		var current string
		for {
			line, err := reader.ReadString('\n')
			if err != nil && err != io.EOF {
				_ = tx.Rollback()
				return fmt.Errorf("failed to restore database: %w", err)
			}
			// strip CRLF/newline
			line = strings.TrimRight(line, "\r\n")
			// skip blank lines, and comment lines between statements (the dump header
			// comments before CREATE DATABASE would stop the database rename below)
			if line == "" || (current == "" && strings.HasPrefix(line, "--")) {
				if err == io.EOF {
					break
				}
				continue
			}
			if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(line)), "DELIMITER") {
				// enter scope of delimiter
				// or
				// exit scope of delimiter
				parts := strings.Fields(line)
				if len(parts) >= 2 {
					newDelimiter := strings.TrimSpace(parts[1])
					if newDelimiter == defaultDelimiter && delimiter != defaultDelimiter {
						// exit scope of delimiter
						// remove specific delimiter from current statement
						current = strings.TrimSuffix(strings.TrimSpace(current), delimiter) + "\n"
					}
					delimiter = newDelimiter
				}
			} else {
				current += line + "\n"
				if delimiter != defaultDelimiter {
					// in scope of delimiter, continue accumulating
					continue
				}
				// if the line does not end with a semicolon, keep accumulating
				if !strings.HasSuffix(line, delimiter) {
					if err == io.EOF {
						// EOF reached but statement not terminated; we'll try to execute below
						break
					}
					continue
				}
			}

			current = strings.TrimSpace(current)
			if current == "" {
				continue
			}

			// if we have the line that sets the database, and we need to replace, replace it
			if createRegex.MatchString(current) {
				dbName := createRegex.FindStringSubmatch(current)[3]
				if newName, ok := databasesMap[dbName]; ok {
					current = createRegex.ReplaceAllString(current, fmt.Sprintf("${1}%s${4}", newName))
				}
			}
			if useRegex.MatchString(current) {
				dbName := useRegex.FindStringSubmatch(current)[2]
				if newName, ok := databasesMap[dbName]; ok {
					current = useRegex.ReplaceAllString(current, fmt.Sprintf("${1}%s${3}", newName))
				}
			}
			// we hit a break, so we have the entire transaction
			if _, err := tx.ExecContext(ctx, current); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("failed to restore database: %w", err)
			}
			current = ""

			if err == io.EOF {
				break
			}
		}
		// if there's any leftover SQL (for example last statement without newline), execute it
		if strings.TrimSpace(current) != "" {
			if _, err := tx.ExecContext(ctx, current); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("failed to restore database: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("failed to restore database: %w", err)
		}
	}

	return nil
}
