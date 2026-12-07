package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// DB is the family agent's SQLite store.
type DB struct {
	sql *sql.DB
}

// Open initializes the schema at path, or creates a private in-memory store for :memory:.
func Open(path string) (_ *DB, err error) {
	memory := path == ":memory:"
	uri := url.URL{Scheme: "file"}
	if memory {
		uri.Opaque = path
	} else {
		absPath, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("resolve SQLite path: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(absPath), 0o700); err != nil {
			return nil, fmt.Errorf("create SQLite parent directory: %w", err)
		}
		uri.Path = filepath.ToSlash(absPath)
	}

	// These pragmas are connection-local, so a replacement connection must also apply them.
	uri.RawQuery = url.Values{"_pragma": {
		"busy_timeout(5000)",
		"synchronous(NORMAL)",
		"foreign_keys(ON)",
	}}.Encode()
	sqlDB, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, fmt.Errorf("open SQLite database: %w", err)
	}
	defer func() {
		if err != nil {
			if closeErr := sqlDB.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("close SQLite database: %w", closeErr))
			}
		}
	}()
	// Serialize writes and keep a private :memory: database on a single connection.
	sqlDB.SetMaxOpenConns(1)

	var journalMode string
	if walErr := sqlDB.QueryRow("PRAGMA journal_mode=WAL").Scan(&journalMode); !memory {
		if walErr != nil {
			return nil, fmt.Errorf("enable SQLite WAL: %w", walErr)
		}
		if journalMode != "wal" {
			return nil, fmt.Errorf("enable SQLite WAL: SQLite returned journal mode %q", journalMode)
		}
	}

	db := &DB{sql: sqlDB}
	if err := db.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(schemaSQL)
		return err
	}); err != nil {
		return nil, fmt.Errorf("initialize SQLite schema: %w", err)
	}
	return db, nil
}

// SQL exposes the pooled connection for queries owned by other modules.
func (db *DB) SQL() *sql.DB {
	return db.sql
}

func (db *DB) Close() error {
	return db.sql.Close()
}

// WithTx commits fn's successful work and rolls back on failure or panic.
// fn must use tx rather than SQL(), since tx holds the store's only connection.
func (db *DB) WithTx(ctx context.Context, fn func(*sql.Tx) error) (err error) {
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("rollback transaction: %w", rollbackErr))
		}
	}()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

// FormatTime encodes t as an RFC3339Nano timestamp in UTC.
func FormatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// ParseTime parses an RFC3339Nano timestamp and normalizes it to UTC.
func ParseTime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}
