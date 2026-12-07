// Package scheduler persists schedules and routes the announcements they trigger.
package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/node"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
)

type ScheduleKind string

const (
	ScheduleOneShot ScheduleKind = "one_shot"
	ScheduleCron    ScheduleKind = "cron"
	ScheduleHAEvent ScheduleKind = "ha_event"
)

type EventRule struct {
	EntityID  string `json:"entity_id"`
	FromState string `json:"from_state,omitempty"`
	ToState   string `json:"to_state"`
}

type ScheduleSpec struct {
	Kind      ScheduleKind
	Title     string
	Message   string
	TriggerAt *time.Time
	CronExpr  string
	EventRule *EventRule
	Target    domain.TargetSpec
	CreatedBy string
}

type ScheduleRecord struct {
	ID        int64
	Kind      ScheduleKind
	Title     string
	Message   string
	TriggerAt *time.Time
	CronExpr  string
	EventRule *EventRule
	Target    domain.TargetSpec
	CreatedBy string
	Status    string
	NextRunAt *time.Time
	LastRunAt *time.Time
	CreatedAt time.Time
}

type CancelFilter struct {
	ID            int64
	TitleContains string
	CreatedBy     string
}

type ListFilter struct {
	Status          string
	CreatedBy       string
	IncludeInactive bool
}

type Engine interface {
	Create(ctx context.Context, spec ScheduleSpec) (int64, error)
	Cancel(ctx context.Context, filter CancelFilter) (int, error)
	List(ctx context.Context, filter ListFilter) ([]ScheduleRecord, error)
	Run(ctx context.Context) error
	Tick(ctx context.Context) error
}

const (
	defaultTickInterval = time.Second
	missedTimerCutoff   = 5 * time.Minute
	deferredRouteRetry  = 5 * time.Minute
	eventReconnectDelay = 5 * time.Second
	latePrefix          = "抱歉稍有延迟，"

	// SQLite compares schedule timestamps as text. Fixed-width fractional
	// seconds sort correctly, including at exact second boundaries.
	scheduleTimeLayout = "2006-01-02T15:04:05.000000000Z"
	scheduleColumns    = `id, kind, title, message, trigger_at, cron_expr, event_rule_json,
		target_scope, target_id, priority, created_by, status, next_run_at, last_run_at, created_at`
)

var (
	_               Engine = (*SQLiteEngine)(nil)
	entityIDPattern        = regexp.MustCompile(`^[a-z0-9_]+\.[a-z0-9_]+$`)
)

type SQLiteEngine struct {
	db    *store.DB
	nodes node.Manager
	bus   homebus.Bus
	tz    *time.Location

	settingsMu   sync.RWMutex
	now          func() time.Time
	tickInterval time.Duration

	// A cancellation cannot overtake a delivery already selected by Tick or Run.
	workMu sync.Mutex
}

// NewSQLiteEngine uses HomeBus for announcements; that seam owns playback and TTS.
func NewSQLiteEngine(db *store.DB, nodes node.Manager, bus homebus.Bus, _ speech.Provider, tz *time.Location) *SQLiteEngine {
	if tz == nil {
		tz = time.UTC
	}
	return &SQLiteEngine{db: db, nodes: nodes, bus: bus, tz: tz, now: time.Now, tickInterval: defaultTickInterval}
}

// SetClock supplies the clock for schedule creation and delivery.
func (e *SQLiteEngine) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	e.settingsMu.Lock()
	e.now = now
	e.settingsMu.Unlock()
}

// SetTickInterval sets the interval for the next Run. A nonpositive interval restores the default.
func (e *SQLiteEngine) SetTickInterval(interval time.Duration) {
	if interval <= 0 {
		interval = defaultTickInterval
	}
	e.settingsMu.Lock()
	e.tickInterval = interval
	e.settingsMu.Unlock()
}

func (e *SQLiteEngine) clockNow() time.Time {
	e.settingsMu.RLock()
	now := e.now
	e.settingsMu.RUnlock()
	return now()
}

func (e *SQLiteEngine) Create(ctx context.Context, spec ScheduleSpec) (int64, error) {
	switch spec.Target.Scope {
	case "node", "room", "household", "member_presence":
	default:
		return 0, fmt.Errorf("invalid schedule target scope %q", spec.Target.Scope)
	}
	priority := spec.Target.Priority
	switch priority {
	case "":
		priority = "normal"
	case "normal", "urgent":
	default:
		return 0, fmt.Errorf("invalid schedule priority %q", priority)
	}

	now := e.clockNow()
	var triggerAt, nextRunAt *time.Time
	var cronExpr, eventRule any
	switch spec.Kind {
	case ScheduleOneShot:
		if spec.TriggerAt == nil {
			return 0, fmt.Errorf("one-shot schedule requires a trigger time")
		}
		triggerAt, nextRunAt = spec.TriggerAt, spec.TriggerAt
	case ScheduleCron:
		cron, err := ParseCron(spec.CronExpr)
		if err != nil {
			return 0, err
		}
		next, err := cron.Next(now, e.tz)
		if err != nil {
			return 0, err
		}
		cronExpr, nextRunAt = spec.CronExpr, &next
	case ScheduleHAEvent:
		if spec.EventRule == nil || !entityIDPattern.MatchString(spec.EventRule.EntityID) || strings.TrimSpace(spec.EventRule.ToState) == "" {
			return 0, fmt.Errorf("HA event schedule requires an entity ID and destination state")
		}
		encoded, err := json.Marshal(spec.EventRule)
		if err != nil {
			return 0, fmt.Errorf("encode HA event rule: %w", err)
		}
		eventRule = string(encoded)
	default:
		return 0, fmt.Errorf("invalid schedule kind %q", spec.Kind)
	}

	var id int64
	err := e.db.SQL().QueryRowContext(ctx, `INSERT INTO schedules (
		kind, title, message, trigger_at, cron_expr, event_rule_json,
		target_scope, target_id, priority, created_by, next_run_at, created_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		spec.Kind, spec.Title, spec.Message, scheduleTime(triggerAt), cronExpr, eventRule,
		spec.Target.Scope, spec.Target.TargetID, priority, spec.CreatedBy, scheduleTime(nextRunAt), scheduleTime(&now),
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("insert schedule: %w", err)
	}
	return id, nil
}

func (e *SQLiteEngine) Cancel(ctx context.Context, filter CancelFilter) (int, error) {
	query := `UPDATE schedules SET status = 'cancelled', next_run_at = NULL WHERE status = 'active'`
	var args []any
	if filter.ID != 0 {
		query += ` AND id = ?`
		args = append(args, filter.ID)
	}
	if filter.TitleContains != "" {
		query += ` AND instr(lower(title), lower(?)) > 0`
		args = append(args, filter.TitleContains)
	}
	if filter.CreatedBy != "" {
		query += ` AND created_by = ?`
		args = append(args, filter.CreatedBy)
	}

	e.workMu.Lock()
	defer e.workMu.Unlock()
	result, err := e.db.SQL().ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("cancel schedules: %w", err)
	}
	count, err := result.RowsAffected()
	return int(count), err
}

func (e *SQLiteEngine) List(ctx context.Context, filter ListFilter) ([]ScheduleRecord, error) {
	query := `SELECT ` + scheduleColumns + ` FROM schedules WHERE 1 = 1`
	var args []any
	if filter.Status != "" {
		query += ` AND status = ?`
		args = append(args, filter.Status)
	} else if !filter.IncludeInactive {
		query += ` AND status = 'active'`
	}
	if filter.CreatedBy != "" {
		query += ` AND created_by = ?`
		args = append(args, filter.CreatedBy)
	}
	return e.querySchedules(ctx, query+` ORDER BY next_run_at ASC, id ASC`, args...)
}

func (e *SQLiteEngine) querySchedules(ctx context.Context, query string, args ...any) ([]ScheduleRecord, error) {
	rows, err := e.db.SQL().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query schedules: %w", err)
	}
	defer rows.Close()
	var records []ScheduleRecord
	for rows.Next() {
		rec, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		records = append(records, rec)
	}
	return records, rows.Err()
}

func scanSchedule(rows *sql.Rows) (ScheduleRecord, error) {
	var rec ScheduleRecord
	var triggerAt, cronExpr, eventRule, nextRunAt, lastRunAt sql.NullString
	var createdAt string
	if err := rows.Scan(&rec.ID, &rec.Kind, &rec.Title, &rec.Message, &triggerAt, &cronExpr, &eventRule,
		&rec.Target.Scope, &rec.Target.TargetID, &rec.Target.Priority, &rec.CreatedBy, &rec.Status,
		&nextRunAt, &lastRunAt, &createdAt); err != nil {
		return ScheduleRecord{}, fmt.Errorf("scan schedule: %w", err)
	}
	rec.CronExpr = cronExpr.String
	if eventRule.Valid {
		if err := json.Unmarshal([]byte(eventRule.String), &rec.EventRule); err != nil {
			return ScheduleRecord{}, fmt.Errorf("decode schedule %d event rule: %w", rec.ID, err)
		}
	}
	for _, field := range [...]struct {
		value sql.NullString
		dst   **time.Time
	}{
		{triggerAt, &rec.TriggerAt},
		{nextRunAt, &rec.NextRunAt},
		{lastRunAt, &rec.LastRunAt},
	} {
		if field.value.Valid {
			t, err := store.ParseTime(field.value.String)
			if err != nil {
				return ScheduleRecord{}, fmt.Errorf("decode schedule %d timestamp: %w", rec.ID, err)
			}
			*field.dst = &t
		}
	}
	var err error
	rec.CreatedAt, err = store.ParseTime(createdAt)
	if err != nil {
		return ScheduleRecord{}, fmt.Errorf("decode schedule %d creation time: %w", rec.ID, err)
	}
	return rec, nil
}

func scheduleTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(scheduleTimeLayout)
}

func (e *SQLiteEngine) updateSchedule(ctx context.Context, id int64, status string, next, last *time.Time) error {
	_, err := e.db.SQL().ExecContext(ctx, `UPDATE schedules
		SET status = ?, next_run_at = ?, last_run_at = COALESCE(?, last_run_at)
		WHERE id = ? AND status = 'active'`, status, scheduleTime(next), scheduleTime(last), id)
	return err
}

func (e *SQLiteEngine) Tick(ctx context.Context) error {
	e.workMu.Lock()
	defer e.workMu.Unlock()

	now := e.clockNow()
	records, err := e.querySchedules(ctx, `SELECT `+scheduleColumns+` FROM schedules
		WHERE status = 'active' AND next_run_at IS NOT NULL AND next_run_at <= ?
		ORDER BY next_run_at ASC, id ASC`, scheduleTime(&now))
	if err != nil {
		return err
	}
	var failures error
	for _, rec := range records {
		if ctx.Err() != nil {
			return errors.Join(failures, ctx.Err())
		}
		if err := e.fire(ctx, rec, now); err != nil {
			failures = errors.Join(failures, fmt.Errorf("schedule %d: %w", rec.ID, err))
		}
	}
	return failures
}

func (e *SQLiteEngine) fire(ctx context.Context, rec ScheduleRecord, now time.Time) error {
	message := rec.Message
	if rec.Kind == ScheduleOneShot {
		switch late := now.Sub(*rec.NextRunAt); {
		case late > missedTimerCutoff:
			return e.updateSchedule(ctx, rec.ID, "missed", nil, nil)
		case late > 0:
			message = latePrefix + message
		}
	}

	deferredUntil, err := e.deliver(ctx, rec, message, now)
	if err != nil {
		return err
	}
	if !deferredUntil.IsZero() {
		return e.updateSchedule(ctx, rec.ID, "active", &deferredUntil, nil)
	}
	switch rec.Kind {
	case ScheduleOneShot:
		return e.updateSchedule(ctx, rec.ID, "fired", nil, &now)
	case ScheduleCron:
		cron, err := ParseCron(rec.CronExpr)
		if err != nil {
			return err
		}
		next, err := cron.Next(now, e.tz)
		if err != nil {
			return err
		}
		return e.updateSchedule(ctx, rec.ID, "active", &next, &now)
	case ScheduleHAEvent:
		return e.updateSchedule(ctx, rec.ID, "active", nil, &now)
	default:
		return fmt.Errorf("unknown schedule kind %q", rec.Kind)
	}
}

func (e *SQLiteEngine) deliver(ctx context.Context, rec ScheduleRecord, message string, now time.Time) (time.Time, error) {
	route, err := e.nodes.RouteAnnouncement(ctx, rec.Target)
	if err != nil {
		return time.Time{}, err
	}
	urgent := rec.Target.Priority == "urgent"
	if len(route.Nodes) == 0 {
		if route.FallbackNotify != "" {
			return time.Time{}, e.bus.Notify(ctx, route.FallbackNotify, rec.Title, message)
		}
		return now.Add(deferredRouteRetry), nil
	}
	if route.Deferred && !urgent {
		return now.Add(deferredRouteRetry), nil
	}

	localNow := now.In(e.tz)
	var deferredUntil time.Time
	var failures error
	notify := false
	for _, n := range route.Nodes {
		volume := 100
		if !urgent && n.QuietHours.IsActive(localNow) {
			volume = n.QuietHours.VolumePct
		}
		if volume != 0 {
			err := e.bus.Announce(ctx, n.AssistEntityID, message, volume)
			if err == nil {
				continue
			}
			if volume == 100 || !errors.Is(err, homebus.ErrVolumeAttenuationUnsupported) {
				failures = errors.Join(failures, fmt.Errorf("announce on node %q: %w", n.NodeID, err))
				continue
			}
		}
		if route.FallbackNotify != "" {
			notify = true
		} else if until := quietEnd(n.QuietHours, localNow); until.After(deferredUntil) {
			deferredUntil = until
		}
	}
	if notify {
		failures = errors.Join(failures, e.bus.Notify(ctx, route.FallbackNotify, rec.Title, message))
	}
	return deferredUntil, failures
}

// quietEnd finds the first quiet-hours exit, including a clock change that skips the configured end.
// It is called only for an active, validated window.
func quietEnd(window domain.QuietWindow, localNow time.Time) time.Time {
	end, _ := time.Parse("15:04", window.End)
	for {
		minutes := (end.Hour()-localNow.Hour())*60 + end.Minute() - localNow.Minute()
		if minutes <= 0 {
			minutes += 24 * 60
		}
		until := localNow.Add(time.Duration(minutes)*time.Minute - time.Duration(localNow.Second())*time.Second - time.Duration(localNow.Nanosecond()))
		_, transition := localNow.ZoneBounds()
		if transition.IsZero() || !transition.After(localNow) || until.Before(transition) {
			return until
		}
		localNow = transition.In(localNow.Location())
		if !window.IsActive(localNow) {
			return localNow
		}
	}
}

func (e *SQLiteEngine) handleEvent(ctx context.Context, event homebus.Event) error {
	if (event.EventType != "" && event.EventType != "state_changed") || event.EntityID == "" || event.OldState == event.NewState {
		return nil
	}
	e.workMu.Lock()
	defer e.workMu.Unlock()

	records, err := e.querySchedules(ctx, `SELECT `+scheduleColumns+` FROM schedules
		WHERE status = 'active' AND kind = 'ha_event' AND next_run_at IS NULL
		  AND json_extract(event_rule_json, '$.entity_id') = ?
		  AND json_extract(event_rule_json, '$.to_state') = ?
		  AND COALESCE(json_extract(event_rule_json, '$.from_state'), '') IN ('', ?)
		ORDER BY id ASC`, event.EntityID, event.NewState, event.OldState)
	if err != nil {
		return err
	}
	now := e.clockNow()
	var failures error
	for _, rec := range records {
		if ctx.Err() != nil {
			return errors.Join(failures, ctx.Err())
		}
		// Keep the matched occurrence pending across a quiet-hours or delivery retry.
		err := e.updateSchedule(ctx, rec.ID, "active", &now, nil)
		if err == nil {
			err = e.fire(ctx, rec, now)
		}
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("schedule %d: %w", rec.ID, err))
		}
	}
	return failures
}

func (e *SQLiteEngine) Run(ctx context.Context) error {
	e.settingsMu.RLock()
	interval := e.tickInterval
	e.settingsMu.RUnlock()

	report := func(operation string, err error) {
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, operation, "error", err)
		}
	}
	report("scheduler startup tick failed", e.Tick(ctx))
	if ctx.Err() != nil {
		return ctx.Err()
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var events <-chan homebus.Event
	var reconnect *time.Timer
	var reconnectAt <-chan time.Time
	defer func() {
		if reconnect != nil {
			reconnect.Stop()
		}
	}()
	retry := func() {
		if reconnect == nil {
			reconnect = time.NewTimer(eventReconnectDelay)
		} else {
			reconnect.Reset(eventReconnectDelay)
		}
		reconnectAt = reconnect.C
	}
	subscribe := func() {
		stream, err := e.bus.SubscribeEvents(ctx)
		if err != nil {
			report("scheduler HA event subscription failed", err)
			retry()
			return
		}
		events = stream
	}
	subscribe()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			report("scheduler tick failed", e.Tick(ctx))
		case event, ok := <-events:
			if !ok {
				events = nil
				retry()
				continue
			}
			report("scheduler HA event failed", e.handleEvent(ctx, event))
		case <-reconnectAt:
			reconnectAt = nil
			subscribe()
		}
	}
}
