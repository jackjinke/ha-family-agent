// Package memory assembles scoped context and persists explicitly authorized memories.
package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/llm"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
)

var ErrUnauthorizedWrite = errors.New("memory write is not authorized")

type SessionTurn struct {
	ID                int64
	HubConversationID string
	HAConversationID  string
	TurnIndex         int
	RoomID            string
	NodeID            string
	SpeakerKind       domain.IdentityKind
	MemberID          string
	Sensitivity       domain.Sensitivity
	UserText          string
	AssistantText     string
	CreatedAt         time.Time
}

type MemoryRecord struct {
	ID           int64
	Scope        domain.MemoryScope
	OwnerID      string
	Sensitivity  domain.Sensitivity
	Content      string
	Tags         string
	Confidence   float64
	SourceNodeID string
	SourceTurnID string
	SupersedesID *int64
	Active       bool
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

type MemoryPacket struct {
	RoomFacts      []string
	HouseholdFacts []string
	MemberFacts    []string
	RecentTurns    []SessionTurn
	ReadPrivate    bool
}

type MemoryWrite struct {
	Scope       domain.MemoryScope
	OwnerID     string
	Sensitivity domain.Sensitivity
	Content     string
	Tags        string
}

type CompletedTurn struct {
	TurnID            string
	HubConversationID string
	Node              domain.NodeProfile
	Speaker           domain.SpeakerContext
	WriteAuthority    domain.WriteAuthority
	UserText          string
	AssistantText     string
	TurnSensitivity   domain.Sensitivity
	CompletedAt       time.Time
}

type Store interface {
	Assemble(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, hubConversationID string, query string) (MemoryPacket, error)
	CommitExplicit(ctx context.Context, auth domain.WriteAuthority, req MemoryWrite) (int64, error)
	Forget(ctx context.Context, auth domain.WriteAuthority, query string) (int, error)
	AppendSessionTurn(ctx context.Context, turn SessionTurn) error
	EnqueueCuration(turn CompletedTurn)
	ListActive(ctx context.Context, scope domain.MemoryScope, ownerID string, includePrivate bool, limit int) ([]MemoryRecord, error)
	WaitCurationIdle(ctx context.Context) error
	Close() error
}

type SQLiteStore struct {
	db             *store.DB
	budgets        config.TokenBudgetsConfig
	sessionWindow  time.Duration
	sameNodeWindow time.Duration
	curator        *curator
}

var _ Store = (*SQLiteStore)(nil)

func NewSQLiteStore(db *store.DB, llmClient llm.Client, cfg config.MemoryConfig) *SQLiteStore {
	s := &SQLiteStore{
		db: db,
		budgets: config.TokenBudgetsConfig{
			Room:      tokenBudget(cfg.TokenBudgets.Room, 600),
			Household: tokenBudget(cfg.TokenBudgets.Household, 800),
			Member:    tokenBudget(cfg.TokenBudgets.Member, 600),
			Session:   tokenBudget(cfg.TokenBudgets.Session, 1200),
		},
		sessionWindow: 10 * time.Minute,
	}
	if cfg.SessionWindowMinutes > 0 {
		s.sessionWindow = time.Duration(cfg.SessionWindowMinutes) * time.Minute
	}
	if cfg.SameNodeWindowSeconds > 0 {
		s.sameNodeWindow = time.Duration(cfg.SameNodeWindowSeconds) * time.Second
	}
	if llmClient != nil {
		s.curator = startCurator(db, llmClient, cfg.CurationQueueSize)
	}
	return s
}
func tokenBudget(configured, ceiling int) int {
	if configured <= 0 {
		return ceiling
	}
	return min(configured, ceiling)
}

func sensitivityPredicate(column string, includePrivate bool) string {
	if includePrivate {
		return column + " IN ('normal', 'private')"
	}
	return column + " = 'normal'"
}

const memoryOwnerPredicate = "m.scope = ? AND m.scope_owner_id = ?"

func activeMemoryPredicate(includePrivate bool) string {
	return "m.active = 1 AND " + sensitivityPredicate("m.sensitivity", includePrivate)
}

// Caller supplies the exact server-authorized scope/owner pairs, never independent scope and owner sets.
func memoryTargetPredicate(targets []domain.ScopeTarget, includePrivate bool) (string, []any) {
	visibility := activeMemoryPredicate(includePrivate) + " AND "
	if len(targets) == 1 {
		return visibility + memoryOwnerPredicate, []any{targets[0].Scope, targets[0].OwnerID}
	}
	var filter strings.Builder
	filter.WriteString(visibility)
	filter.WriteString("(m.scope, m.scope_owner_id) IN (VALUES ")
	args := make([]any, 0, 2*len(targets))
	for i, target := range targets {
		if i != 0 {
			filter.WriteString(", ")
		}
		filter.WriteString("(?, ?)")
		args = append(args, target.Scope, target.OwnerID)
	}
	filter.WriteByte(')')
	return filter.String(), args
}

func (s *SQLiteStore) Assemble(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, hubConversationID string, query string) (MemoryPacket, error) {
	var packet MemoryPacket
	ftsQuery := BuildFTSQuery(query)
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		for _, layer := range [...]struct {
			scope  domain.MemoryScope
			budget int
			facts  *[]string
		}{
			{domain.ScopeRoom, s.budgets.Room, &packet.RoomFacts},
			{domain.ScopeHousehold, s.budgets.Household, &packet.HouseholdFacts},
			{domain.ScopeMember, s.budgets.Member, &packet.MemberFacts},
		} {
			var targets []domain.ScopeTarget
			for _, target := range speaker.Policy.AllowedReadScopes {
				if target.Scope == layer.scope {
					targets = append(targets, target)
				}
			}
			if len(targets) == 0 {
				continue
			}
			facts, readPrivate, err := readFacts(ctx, tx, targets, speaker.Policy.AllowPrivateMemory, ftsQuery, layer.budget)
			if err != nil {
				return fmt.Errorf("read %s memories: %w", layer.scope, err)
			}
			*layer.facts = facts
			packet.ReadPrivate = packet.ReadPrivate || readPrivate
		}
		if !speaker.Policy.HasReadScope(domain.ScopeSession, "") {
			return nil
		}
		turns, err := s.readSession(ctx, tx, node, speaker, hubConversationID, query)
		if err != nil {
			return fmt.Errorf("read session turns: %w", err)
		}
		packet.RecentTurns = turns
		for _, turn := range turns {
			if turn.Sensitivity == domain.SensitivityPrivate {
				packet.ReadPrivate = true
				break
			}
		}
		return nil
	})
	if err != nil {
		return MemoryPacket{}, err
	}
	return packet, nil
}

// Store timestamps are RFC3339Nano UTC. Removing Z makes fractional seconds
// with differing precision sort correctly, including whole seconds.
const memoryRecency = "rtrim(m.updated_at, 'Z') DESC, m.id DESC"

func readFacts(ctx context.Context, tx *sql.Tx, targets []domain.ScopeTarget, includePrivate bool, query string, budget int) ([]string, bool, error) {
	filter, args := memoryTargetPredicate(targets, includePrivate)
	statement := `SELECT m.content, m.sensitivity FROM memories m WHERE ` + filter + ` ORDER BY ` + memoryRecency
	if query != "" {
		// Materialization keeps bm25 in the FTS query, then recency fills in non-hits.
		statement = `WITH hits AS MATERIALIZED (
			SELECT m.id, bm25(memories_fts) AS score
			FROM memories_fts JOIN memories m ON m.id = memories_fts.rowid
			WHERE memories_fts MATCH ? AND ` + filter + `
		)
		SELECT m.content, m.sensitivity FROM memories m LEFT JOIN hits ON hits.id = m.id
		WHERE ` + filter + ` ORDER BY hits.id IS NULL, hits.score, ` + memoryRecency
		ftsArgs := make([]any, 0, 1+2*len(args))
		ftsArgs = append(ftsArgs, query)
		ftsArgs = append(ftsArgs, args...)
		args = append(ftsArgs, args...)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var facts []string
	readPrivate := false
	for budget > 0 && rows.Next() {
		var content string
		var sensitivity domain.Sensitivity
		if err := rows.Scan(&content, &sensitivity); err != nil {
			return nil, false, err
		}
		cost := max(1, EstimateTokens(content))
		if cost > budget {
			continue
		}
		facts = append(facts, content)
		readPrivate = readPrivate || sensitivity == domain.SensitivityPrivate
		budget -= cost
	}
	return facts, readPrivate, rows.Err()
}

const sessionColumns = `id, hub_conversation_id, coalesce(ha_conversation_id, ''), turn_index,
	room_id, node_id, speaker_kind, coalesce(member_id, ''), sensitivity, user_text, assistant_text, created_at`

var explicitHandoff = regexp.MustCompile(
	`(?i)\b(?:continue\s+our\s+conversation|continue\s+the\s+conversation|continue\s+what\s+we\s+were\s+talking|` +
		`what\s+we\s+were\s+talking\s+about|our\s+earlier\s+conversation|our\s+previous\s+conversation|` +
		`from\s+earlier\s+conversation|from\s+previous\s+conversation|last\s+conversation|` +
		`pick\s+up\s+where\s+we\s+left\s+off|resume\s+our\s+conversation|resume\s+our\s+chat)\b|` +
		`刚才聊|刚才说|刚才的话题|刚刚聊|刚刚说|继续刚才的话题|继续聊刚才|接着刚才的话题|接着聊刚才|` +
		`继续我们刚才的对话|继续我们刚才的话题|上次聊|之前的对话|前面的对话|上次的话题`,
)

func isExplicitHandoffQuery(query string) bool {
	return explicitHandoff.MatchString(query)
}

func (s *SQLiteStore) readSession(ctx context.Context, tx *sql.Tx, node domain.NodeProfile, speaker domain.SpeakerContext, conversationID, query string) ([]SessionTurn, error) {
	if conversationID == "" {
		return nil, nil
	}
	identified := speaker.Kind == domain.IdentityIdentified && speaker.MemberID != ""
	visibility := sensitivityPredicate("sensitivity", speaker.Policy.AllowPrivateMemory)
	owner := "member_id IS NULL"
	args := []any{conversationID}
	if identified {
		owner = "(member_id IS NULL OR member_id = ?)"
		args = append(args, speaker.MemberID)
	}
	turns, err := sessionTurns(ctx, tx, s.budgets.Session,
		`SELECT `+sessionColumns+` FROM session_turns WHERE hub_conversation_id = ? AND `+owner+` AND `+visibility+` ORDER BY turn_index DESC`, args...)
	if err != nil || len(turns) != 0 {
		return turns, err
	}

	// Same-node immediate continuation: carry normal-sensitivity turns from the most recent
	// conversation on this exact satellite within sameNodeWindow, strictly fenced by speaker owner.
	if s.sameNodeWindow > 0 && node.NodeID != "" {
		cutoff := time.Now().UTC().Add(-s.sameNodeWindow)
		sameOwner := "member_id IS NULL"
		queryArgs := []any{
			sql.Named("node", node.NodeID),
			sql.Named("current", conversationID),
			sql.Named("cutoff_second", cutoff.Format("2006-01-02T15:04:05")),
			sql.Named("cutoff", strings.TrimSuffix(store.FormatTime(cutoff), "Z")),
		}
		if identified {
			sameOwner = "(member_id IS NULL OR member_id = @member)"
			queryArgs = append(queryArgs, sql.Named("member", speaker.MemberID))
		}
		eligibleSameNode := `node_id = @node AND sensitivity = 'normal' AND ` + sameOwner + `
			AND created_at >= @cutoff_second AND rtrim(created_at, 'Z') >= @cutoff`
		sameTurns, sameErr := sessionTurns(ctx, tx, s.budgets.Session, `WITH latest AS (
			SELECT hub_conversation_id FROM session_turns WHERE `+eligibleSameNode+`
			AND NOT EXISTS (SELECT 1 FROM session_turns WHERE hub_conversation_id = @current)
			ORDER BY rtrim(created_at, 'Z') DESC, id DESC LIMIT 1
		)
		SELECT `+sessionColumns+` FROM session_turns
		WHERE hub_conversation_id = (SELECT hub_conversation_id FROM latest) AND `+eligibleSameNode+`
		ORDER BY turn_index DESC`, queryArgs...)
		if sameErr != nil || len(sameTurns) != 0 {
			return sameTurns, sameErr
		}
	}

	if !identified || !isExplicitHandoffQuery(query) {
		return nil, nil
	}

	// A conversation with existing but invisible turns is not an empty conversation.
	// Choose the newest eligible conversation before reading only its member-owned turns.
	cutoff := time.Now().UTC().Add(-s.sessionWindow)
	eligible := `member_id = @member AND created_at >= @cutoff_second
		AND rtrim(created_at, 'Z') >= @cutoff AND ` + visibility
	return sessionTurns(ctx, tx, s.budgets.Session, `WITH latest AS (
		SELECT hub_conversation_id FROM session_turns WHERE `+eligible+`
		AND NOT EXISTS (SELECT 1 FROM session_turns WHERE hub_conversation_id = @current)
		ORDER BY rtrim(created_at, 'Z') DESC, id DESC LIMIT 1
	)
	SELECT `+sessionColumns+` FROM session_turns
	WHERE hub_conversation_id = (SELECT hub_conversation_id FROM latest) AND `+eligible+`
	ORDER BY turn_index DESC`,
		sql.Named("member", speaker.MemberID), sql.Named("current", conversationID),
		sql.Named("cutoff_second", cutoff.Format("2006-01-02T15:04:05")),
		sql.Named("cutoff", strings.TrimSuffix(store.FormatTime(cutoff), "Z")))
}

func sessionTurns(ctx context.Context, tx *sql.Tx, budget int, statement string, args ...any) ([]SessionTurn, error) {
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var turns []SessionTurn
	for budget > 0 && rows.Next() {
		var turn SessionTurn
		var createdAt string
		if err := rows.Scan(&turn.ID, &turn.HubConversationID, &turn.HAConversationID, &turn.TurnIndex,
			&turn.RoomID, &turn.NodeID, &turn.SpeakerKind, &turn.MemberID,
			&turn.Sensitivity, &turn.UserText, &turn.AssistantText, &createdAt); err != nil {
			return nil, err
		}
		cost := max(1, EstimateTokens(turn.UserText)+EstimateTokens(turn.AssistantText))
		if cost > budget {
			break
		}
		turn.CreatedAt, err = store.ParseTime(createdAt)
		if err != nil {
			return nil, err
		}
		turns = append(turns, turn)
		budget -= cost
	}
	slices.Reverse(turns)
	return turns, rows.Err()
}

func (s *SQLiteStore) CommitExplicit(ctx context.Context, auth domain.WriteAuthority, req MemoryWrite) (int64, error) {
	if !auth.CanWriteScope(req.Scope, req.OwnerID) ||
		(req.Sensitivity == domain.SensitivityPrivate && (req.Scope != domain.ScopeMember || !auth.AllowPrivateWrite)) {
		return 0, ErrUnauthorizedWrite
	}
	if err := validateMemoryWrite(req); err != nil {
		return 0, err
	}
	id, err := insertMemory(ctx, s.db.SQL(), auth, req, store.FormatTime(time.Now()), nil)
	if err != nil {
		return 0, fmt.Errorf("commit explicit memory: %w", err)
	}
	return id, nil
}

func validateMemoryWrite(req MemoryWrite) error {
	switch req.Scope {
	case domain.ScopeRoom, domain.ScopeHousehold, domain.ScopeMember:
	default:
		return fmt.Errorf("invalid fact memory scope %q", req.Scope)
	}
	if !req.Sensitivity.Valid() {
		return fmt.Errorf("invalid memory sensitivity %q", req.Sensitivity)
	}
	if strings.TrimSpace(req.Content) == "" {
		return errors.New("memory content must not be empty")
	}
	return nil
}

type memoryExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func insertMemory(ctx context.Context, db memoryExecer, auth domain.WriteAuthority, req MemoryWrite, now string, supersedes *int64) (int64, error) {
	result, err := db.ExecContext(ctx, `INSERT INTO memories
		(scope, scope_owner_id, sensitivity, content, tags, source_node_id, source_turn_id, supersedes_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?)`,
		req.Scope, req.OwnerID, req.Sensitivity, req.Content, appendCJKIndex(req.Tags, req.Content, req.Tags),
		auth.SourceNodeID, auth.SourceTurnID, supersedes, now, now)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

func (s *SQLiteStore) Forget(ctx context.Context, auth domain.WriteAuthority, query string) (int, error) {
	count, _, err := s.ForgetWithMeta(ctx, auth, query)
	return count, err
}

// ForgetWithMeta reports whether the deletion touched private data, for turn sensitivity tracking.
func (s *SQLiteStore) ForgetWithMeta(ctx context.Context, auth domain.WriteAuthority, query string) (count int, touchedPrivate bool, err error) {
	if !auth.HasWriteScopes() {
		return 0, false, ErrUnauthorizedWrite
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return 0, false, nil
	}
	filter, args := memoryTargetPredicate(auth.AllowedWriteScopes, auth.AllowPrivateWrite)
	args = append([]any{store.FormatTime(time.Now()), query}, args...)
	// A destructive match uses literal content, not the retrieval query's broad OR terms.
	rows, err := s.db.SQL().QueryContext(ctx, `UPDATE memories AS m SET active = 0, updated_at = ?
		WHERE instr(lower(m.content), lower(?)) > 0 AND `+filter+` RETURNING sensitivity`, args...)
	if err != nil {
		return 0, false, fmt.Errorf("forget memories: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var sensitivity domain.Sensitivity
		if err := rows.Scan(&sensitivity); err != nil {
			return 0, false, fmt.Errorf("read forgotten memory sensitivity: %w", err)
		}
		count++
		touchedPrivate = touchedPrivate || sensitivity == domain.SensitivityPrivate
	}
	if err := rows.Err(); err != nil {
		return 0, false, fmt.Errorf("forget memories: %w", err)
	}
	return count, touchedPrivate, nil
}

func (s *SQLiteStore) AppendSessionTurn(ctx context.Context, turn SessionTurn) error {
	if !turn.Sensitivity.Valid() {
		return fmt.Errorf("invalid session turn sensitivity %q", turn.Sensitivity)
	}
	var memberID any
	if turn.SpeakerKind == domain.IdentityIdentified {
		if strings.TrimSpace(turn.MemberID) == "" {
			return errors.New("an identified session turn requires a member ID")
		}
		memberID = turn.MemberID
	}
	if turn.CreatedAt.IsZero() {
		turn.CreatedAt = time.Now()
	}
	_, err := s.db.SQL().ExecContext(ctx, `INSERT INTO session_turns
		(hub_conversation_id, ha_conversation_id, turn_index, room_id, node_id, speaker_kind, member_id,
		sensitivity, user_text, assistant_text, created_at) VALUES (?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		turn.HubConversationID, turn.HAConversationID, turn.TurnIndex, turn.RoomID, turn.NodeID, turn.SpeakerKind,
		memberID, turn.Sensitivity, turn.UserText, turn.AssistantText, store.FormatTime(turn.CreatedAt))
	if err != nil {
		return fmt.Errorf("append session turn: %w", err)
	}
	return nil
}

func (s *SQLiteStore) ListActive(ctx context.Context, scope domain.MemoryScope, ownerID string, includePrivate bool, limit int) ([]MemoryRecord, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.db.SQL().QueryContext(ctx, `SELECT m.id, m.scope, m.scope_owner_id, m.sensitivity, m.content,
		m.tags, m.confidence, coalesce(m.source_node_id, ''), coalesce(m.source_turn_id, ''), m.supersedes_id,
		m.active, m.created_at, m.updated_at FROM memories m WHERE `+memoryOwnerPredicate+` AND `+
		activeMemoryPredicate(includePrivate)+` ORDER BY `+memoryRecency+` LIMIT ?`, scope, ownerID, limit)
	if err != nil {
		return nil, fmt.Errorf("list active memories: %w", err)
	}
	defer rows.Close()
	var records []MemoryRecord
	for rows.Next() {
		var record MemoryRecord
		var createdAt, updatedAt string
		if err := rows.Scan(&record.ID, &record.Scope, &record.OwnerID, &record.Sensitivity,
			&record.Content, &record.Tags, &record.Confidence, &record.SourceNodeID, &record.SourceTurnID,
			&record.SupersedesID, &record.Active, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("scan memory record: %w", err)
		}
		record.CreatedAt, err = store.ParseTime(createdAt)
		if err != nil {
			return nil, err
		}
		record.UpdatedAt, err = store.ParseTime(updatedAt)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list active memories: %w", err)
	}
	return records, nil
}
