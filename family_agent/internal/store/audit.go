package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// TurnAuditRecord records generation and playback separately. Nullable columns
// are represented by the zero value of their Go type.
type TurnAuditRecord struct {
	TurnID            string
	HubConversationID string
	HAConversationID  string
	NodeID            string
	RoomID            string
	SpeakerKind       string
	MemberID          string
	Transcript        string
	ResponseText      string
	PlaceholderKey    string
	TTFAMS            int64
	TotalMS           int64
	GenerationStatus  string
	PlaybackStatus    string
	ErrorText         string
	CreatedAt         time.Time
	FinishedAt        time.Time
}

// ToolAuditRecord records one tool decision for an existing turn. Its ID is
// assigned on insertion, and an empty ErrorText represents no error.
type ToolAuditRecord struct {
	ID            int64
	TurnID        string
	CallID        string
	ToolName      string
	ArgumentsJSON string
	Allowed       bool
	RuleID        string
	ErrorText     string
	CreatedAt     time.Time
}

// InsertTurnAuditStart persists the turn's initial state before tool execution.
func (db *DB) InsertTurnAuditStart(ctx context.Context, rec TurnAuditRecord) error {
	_, err := db.sql.ExecContext(ctx, `
		INSERT INTO turn_audit (
			turn_id, hub_conversation_id, ha_conversation_id, node_id, room_id,
			speaker_kind, member_id, transcript, generation_status, playback_status, created_at
		) VALUES (?, ?, NULLIF(?, ''), ?, ?, ?, NULLIF(?, ''), ?, 'in_progress', 'unobserved', ?)`,
		rec.TurnID, rec.HubConversationID, rec.HAConversationID, rec.NodeID, rec.RoomID,
		rec.SpeakerKind, rec.MemberID, rec.Transcript, FormatTime(rec.CreatedAt),
	)
	if err != nil {
		return fmt.Errorf("insert turn audit: %w", err)
	}
	return nil
}

// FinishTurnAuditGeneration updates generation fields (and any live-resolved room_id) without changing playback status.
func (db *DB) FinishTurnAuditGeneration(ctx context.Context, turnID, roomID, responseText, placeholderKey string, ttfaMS, totalMS int64, genStatus, errText string, finishedAt time.Time) error {
	err := db.updateTurnAudit(ctx, `
		UPDATE turn_audit
		SET room_id = COALESCE(NULLIF(?, ''), room_id),
			response_text = ?, placeholder_key = NULLIF(?, ''), ttfa_ms = ?, total_ms = ?,
			generation_status = ?, error_text = COALESCE(NULLIF(?, ''), error_text), finished_at = ?
		WHERE turn_id = ?`,
		roomID, responseText, placeholderKey, ttfaMS, totalMS, genStatus, errText, FormatTime(finishedAt), turnID,
	)
	if err != nil {
		return fmt.Errorf("finish turn audit generation: %w", err)
	}
	return nil
}

// UpdateTurnAuditPlayback records a playback outcome without changing generation
// status or clearing a previous error when playback did not fail.
func (db *DB) UpdateTurnAuditPlayback(ctx context.Context, turnID, playbackStatus, errText string) error {
	err := db.updateTurnAudit(ctx, `
		UPDATE turn_audit
		SET playback_status = ?, error_text = COALESCE(NULLIF(?, ''), error_text)
		WHERE turn_id = ?`, playbackStatus, errText, turnID,
	)
	if err != nil {
		return fmt.Errorf("update turn audit playback: %w", err)
	}
	return nil
}

func (db *DB) updateTurnAudit(ctx context.Context, query string, args ...any) error {
	res, err := db.sql.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// InsertToolAudit synchronously persists a tool decision for the given turn.
func (db *DB) InsertToolAudit(ctx context.Context, rec ToolAuditRecord) error {
	_, err := db.sql.ExecContext(ctx, `
		INSERT INTO tool_audit (turn_id, call_id, tool_name, arguments_json, allowed, rule_id, error_text, created_at)
		VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?)`,
		rec.TurnID, rec.CallID, rec.ToolName, rec.ArgumentsJSON, rec.Allowed, rec.RuleID, rec.ErrorText, FormatTime(rec.CreatedAt),
	)
	if err != nil {
		return fmt.Errorf("insert tool audit: %w", err)
	}
	return nil
}

// ListTurnAudits returns the most recently created turns first.
func (db *DB) ListTurnAudits(ctx context.Context, limit int) ([]TurnAuditRecord, error) {
	// Strip the UTC suffix before sorting so that a whole second sorts before
	// its fractional timestamps, and shorter fractional prefixes sort first.
	rows, err := db.sql.QueryContext(ctx, `
		SELECT turn_id, hub_conversation_id, COALESCE(ha_conversation_id, ''), node_id, room_id,
			speaker_kind, COALESCE(member_id, ''), transcript, response_text, COALESCE(placeholder_key, ''),
			COALESCE(ttfa_ms, 0), COALESCE(total_ms, 0), generation_status, playback_status,
			COALESCE(error_text, ''), created_at, finished_at
		FROM turn_audit
		ORDER BY rtrim(created_at, 'Z') DESC, turn_id DESC
		LIMIT ?`, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list turn audits: %w", err)
	}
	defer rows.Close()

	var records []TurnAuditRecord
	for rows.Next() {
		var rec TurnAuditRecord
		var createdAt string
		var finishedAt sql.NullString
		if err := rows.Scan(
			&rec.TurnID, &rec.HubConversationID, &rec.HAConversationID, &rec.NodeID, &rec.RoomID,
			&rec.SpeakerKind, &rec.MemberID, &rec.Transcript, &rec.ResponseText, &rec.PlaceholderKey,
			&rec.TTFAMS, &rec.TotalMS, &rec.GenerationStatus, &rec.PlaybackStatus,
			&rec.ErrorText, &createdAt, &finishedAt,
		); err != nil {
			return nil, fmt.Errorf("scan turn audit: %w", err)
		}
		rec.CreatedAt, err = ParseTime(createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse turn audit created_at: %w", err)
		}
		if finishedAt.Valid {
			rec.FinishedAt, err = ParseTime(finishedAt.String)
			if err != nil {
				return nil, fmt.Errorf("parse turn audit finished_at: %w", err)
			}
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read turn audits: %w", err)
	}
	return records, nil
}

const toolAuditSelect = `
	SELECT id, turn_id, call_id, tool_name, arguments_json, allowed, rule_id, COALESCE(error_text, ''), created_at
	FROM tool_audit`

// ListToolAuditsByTurn returns a turn's tool decisions in insertion order.
func (db *DB) ListToolAuditsByTurn(ctx context.Context, turnID string) ([]ToolAuditRecord, error) {
	return db.listToolAudits(ctx, toolAuditSelect+` WHERE turn_id = ? ORDER BY id`, turnID)
}

// ListRecentToolAudits returns the most recently inserted decisions first.
func (db *DB) ListRecentToolAudits(ctx context.Context, limit int) ([]ToolAuditRecord, error) {
	return db.listToolAudits(ctx, toolAuditSelect+` ORDER BY id DESC LIMIT ?`, limit)
}

func (db *DB) listToolAudits(ctx context.Context, query string, args ...any) ([]ToolAuditRecord, error) {
	rows, err := db.sql.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list tool audits: %w", err)
	}
	defer rows.Close()

	var records []ToolAuditRecord
	for rows.Next() {
		var rec ToolAuditRecord
		var createdAt string
		if err := rows.Scan(
			&rec.ID, &rec.TurnID, &rec.CallID, &rec.ToolName, &rec.ArgumentsJSON,
			&rec.Allowed, &rec.RuleID, &rec.ErrorText, &createdAt,
		); err != nil {
			return nil, fmt.Errorf("scan tool audit: %w", err)
		}
		rec.CreatedAt, err = ParseTime(createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse tool audit created_at: %w", err)
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read tool audits: %w", err)
	}
	return records, nil
}
