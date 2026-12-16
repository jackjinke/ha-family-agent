package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
)

// MemberPhoneScope routes directly to the member's bound Companion App service.
const MemberPhoneScope = "member_phone"

var (
	ErrMemberPhoneUnavailable = errors.New("member phone binding unavailable")
	ErrMemberPresenceUnavailable = errors.New("member presence binding unavailable")
)

func (e *SQLiteEngine) memberPhone(ctx context.Context, memberID string) (string, error) {
	var service string
	err := e.db.SQL().QueryRowContext(ctx, `SELECT m.fallback_notify_service FROM members m
		WHERE m.member_id = ? AND m.active = 1 AND m.fallback_notify_service IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM members other WHERE other.member_id <> m.member_id
		    AND other.fallback_notify_service = m.fallback_notify_service)`, memberID).Scan(&service)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (!entityIDPattern.MatchString(service) || service == "notify.mobile_app_" || !strings.HasPrefix(service, "notify.mobile_app_"))) {
		return "", ErrMemberPhoneUnavailable
	}
	return service, err
}

func (e *SQLiteEngine) memberReturnEntity(ctx context.Context, memberID string) (string, error) {
	var entity string
	err := e.db.SQL().QueryRowContext(ctx, `SELECT m.room_presence_entity FROM members m
		WHERE m.member_id = ? AND m.active = 1 AND m.room_presence_entity IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM members other WHERE other.member_id <> m.member_id
		    AND other.room_presence_entity = m.room_presence_entity)`, memberID).Scan(&entity)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !entityIDPattern.MatchString(entity)) {
		return "", ErrMemberPresenceUnavailable
	}
	return entity, err
}

func (e *SQLiteEngine) verifyHomeTransition(ctx context.Context, event homebus.Event, now time.Time) (bool, error) {
	if event.EventType != "state_changed" || event.NewState != "home" || event.StateChangedAt.IsZero() || event.StateChangedAt.After(now) {
		return false, nil
	}
	switch strings.ToLower(strings.TrimSpace(event.OldState)) {
	case "", "home", "unknown", "unavailable":
		return false, nil
	}
	// Event payloads alone are not proof of a state-machine transition. Match
	// the state's last_changed rather than the event's replay/receipt time.
	state, found, err := e.bus.GetState(ctx, event.EntityID)
	return found && state.EntityID == event.EntityID && state.State == "home" && state.LastChanged.Equal(event.StateChangedAt), err
}

func (e *SQLiteEngine) deliverMemberPhone(ctx context.Context, rec ScheduleRecord, message string) error {
	service, err := e.memberPhone(ctx, rec.Target.TargetID)
	if err != nil {
		return err
	}
	// This route never consults room occupancy, recent voice presence or HA
	// service arguments from a model, including on retry.
	return e.bus.Notify(ctx, service, rec.Title, message)
}

func isPrivateTarget(scope string) bool {
	return scope == MemberPhoneScope || scope == "member_presence"
}
