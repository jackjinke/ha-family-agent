package store

import (
	"context"
	"fmt"
	"time"
)

// MCPServerRecord represents a dynamically configured external MCP tool server stored in SQLite.
type MCPServerRecord struct {
	Name        string
	Transport   string
	URL         string
	BearerToken string
	Optional    bool
	UpdatedAt   time.Time
}

func (db *DB) ListMCPServers(ctx context.Context) ([]MCPServerRecord, error) {
	rows, err := db.sql.QueryContext(ctx, `
		SELECT name, transport, url, bearer_token, optional, updated_at
		FROM mcp_servers
		ORDER BY name ASC`)
	if err != nil {
		return nil, fmt.Errorf("list mcp_servers: %w", err)
	}
	defer rows.Close()
	var out []MCPServerRecord
	for rows.Next() {
		var rec MCPServerRecord
		var optional int
		var updatedAt string
		if err := rows.Scan(&rec.Name, &rec.Transport, &rec.URL, &rec.BearerToken, &optional, &updatedAt); err != nil {
			return nil, fmt.Errorf("scan mcp_server: %w", err)
		}
		rec.Optional = optional != 0
		rec.UpdatedAt, _ = ParseTime(updatedAt)
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (db *DB) UpsertMCPServer(ctx context.Context, rec MCPServerRecord) error {
	if rec.Transport == "" {
		rec.Transport = "http"
	}
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = time.Now()
	}
	optional := 0
	if rec.Optional {
		optional = 1
	}
	_, err := db.sql.ExecContext(ctx, `
		INSERT INTO mcp_servers (name, transport, url, bearer_token, optional, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			transport = excluded.transport,
			url = excluded.url,
			bearer_token = CASE WHEN excluded.bearer_token != '' THEN excluded.bearer_token ELSE mcp_servers.bearer_token END,
			optional = excluded.optional,
			updated_at = excluded.updated_at`,
		rec.Name, rec.Transport, rec.URL, rec.BearerToken, optional, FormatTime(rec.UpdatedAt))
	if err != nil {
		return fmt.Errorf("upsert mcp_server %q: %w", rec.Name, err)
	}
	return nil
}

func (db *DB) DeleteMCPServer(ctx context.Context, name string) (bool, error) {
	res, err := db.sql.ExecContext(ctx, `DELETE FROM mcp_servers WHERE name = ?`, name)
	if err != nil {
		return false, fmt.Errorf("delete mcp_server %q: %w", name, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}
