package store

import (
	"database/sql"
	"errors"
	"fmt"
)

func initializeSchema(tx *sql.Tx) error {
	const (
		phoneScheduleVersion = 1
		dropAssistVersion    = 2
		memoryProfileVersion = 3
	)
	var version int
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version < phoneScheduleVersion {
		var existing int
		err := tx.QueryRow(`SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'schedules'`).Scan(&existing)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if existing != 0 {
			// SQLite requires a table rebuild to widen a CHECK constraint. Keep
			// the original rows, including their IDs, destinations and pending times.
			if _, err := tx.Exec(`ALTER TABLE schedules RENAME TO schedules_before_phone;
				DROP INDEX IF EXISTS idx_schedules_due;`); err != nil {
				return fmt.Errorf("prepare schedule migration: %w", err)
			}
		}
		if _, err := tx.Exec(schemaSQL); err != nil {
			return err
		}
		if existing != 0 {
			const columns = `id, kind, title, message, trigger_at, cron_expr, event_rule_json, target_scope,
				target_id, priority, created_by, status, next_run_at, last_run_at, created_at`
			if _, err := tx.Exec(`INSERT INTO schedules (` + columns + `) SELECT ` + columns + ` FROM schedules_before_phone;
				DELETE FROM sqlite_sequence WHERE name = 'schedules';
				UPDATE sqlite_sequence SET name = 'schedules' WHERE name = 'schedules_before_phone';
				DROP TABLE schedules_before_phone;`); err != nil {
				return fmt.Errorf("migrate existing schedules: %w", err)
			}
		}
	} else {
		if _, err := tx.Exec(schemaSQL); err != nil {
			return err
		}
	}
	if version < dropAssistVersion {
		hasCol, err := tableHasColumn(tx, "nodes", "assist_entity_id")
		if err != nil {
			return fmt.Errorf("inspect nodes table: %w", err)
		}
		if hasCol {
			if _, err := tx.Exec(`ALTER TABLE nodes DROP COLUMN assist_entity_id`); err != nil {
				return fmt.Errorf("drop nodes.assist_entity_id: %w", err)
			}
		}
		if _, err := tx.Exec(`PRAGMA user_version = 2`); err != nil {
			return err
		}
	}
	if version < memoryProfileVersion {
		hasCol, err := tableHasColumn(tx, "members", "memory_profile")
		if err != nil {
			return fmt.Errorf("inspect members table: %w", err)
		}
		if !hasCol {
			if _, err := tx.Exec(`ALTER TABLE members ADD COLUMN memory_profile INTEGER NOT NULL DEFAULT 1`); err != nil {
				return fmt.Errorf("add members.memory_profile: %w", err)
			}
		}
		if _, err := tx.Exec(`PRAGMA user_version = 3`); err != nil {
			return err
		}
	}
	return nil
}

func tableHasColumn(tx *sql.Tx, table, column string) (bool, error) {
	rows, err := tx.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid       int
			name, typ string
			notnull   int
			dflt      sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}
