package store

import (
	"database/sql"
	"errors"
	"fmt"
)

func initializeSchema(tx *sql.Tx) error {
	const phoneScheduleVersion = 1
	var version int
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version >= phoneScheduleVersion {
		_, err := tx.Exec(schemaSQL)
		return err
	}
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
	_, err = tx.Exec(`PRAGMA user_version = 1`)
	return err
}
