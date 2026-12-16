package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/scheduler"
)

const unverifiedScheduleOwner = "unenrolled"

func scheduleOwner(speaker domain.SpeakerContext) string {
	if speaker.Kind != domain.IdentityIdentified || speaker.MemberID == "" || speaker.Role != speaker.Policy.ToolRole || speaker.Role == domain.RoleUnenrolled {
		return unverifiedScheduleOwner
	}
	return speaker.MemberID
}

func privateScheduleTarget(target domain.TargetSpec) bool {
	return target.Scope == scheduler.MemberPhoneScope || target.Scope == "member_presence"
}

func scheduleTargetDenied(message string) ToolResult {
	return deniedResult("deny.schedule_target_not_allowed", message)
}

type createScheduleArgs struct {
	Kind          scheduler.ScheduleKind `json:"kind"`
	Title         string                 `json:"title"`
	Message       string                 `json:"message"`
	TriggerAt     string                 `json:"trigger_at"`
	CronExpr      string                 `json:"cron_expr"`
	EventRule     *scheduler.EventRule   `json:"event_rule"`
	TargetScope   string                 `json:"target_scope"`
	RecipientName string                 `json:"recipient_name"`
	RoomName      string                 `json:"room_name"`
	Priority      string                 `json:"priority"`
}

func (r *DefaultRegistry) createSchedule(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, raw json.RawMessage) ToolResult {
	var args createScheduleArgs
	if err := decodeObject(raw, &args); err != nil {
		return invalidArgs(err)
	}
	if strings.TrimSpace(args.Title) == "" || strings.TrimSpace(args.Message) == "" {
		return invalidArgs(errors.New("schedule title and message must not be empty"))
	}
	if args.Priority != "" && args.Priority != "normal" && args.Priority != "urgent" {
		return invalidArgs(errors.New("priority must be normal or urgent"))
	}
	request := readScheduleRequest(ctx)
	if request.returnsHome != (args.Kind == scheduler.ScheduleMemberReturn) {
		return invalidArgs(errors.New("an explicit 'when I return home' request requires kind member_return and cannot be scheduled as another event"))
	}
	owner := scheduleOwner(speaker)
	if r.guard == nil {
		return scheduleTargetDenied("Schedule permissions are unavailable.")
	}
	role := speaker.Policy.ToolRole
	if owner == unverifiedScheduleOwner {
		role = domain.RoleUnenrolled
	}
	override, decision := r.guard.roomRole(node, role)
	if decision.RuleID != "" {
		return scheduleTargetDenied("Schedules are not permitted from this room for this speaker.")
	}
	localOnly := !unrestrictedRole(role) || override.Scope == "current_room_only"
	target := domain.TargetSpec{Scope: requestedSpatialScope(request.destination), Priority: args.Priority}
	if target.Scope == "" && request.destination != "" && (args.RoomName != "" || args.TargetScope == "room" || namedRoomRequest(request.destination)) {
		room, err := r.namedScheduleRoom(ctx, request.destination, args.RoomName)
		if err != nil {
			return failedResult("error.schedule_room", errors.New("Could not verify the named room."))
		}
		if room == "" {
			return scheduleTargetDenied("The requested room does not match an explicit configured room.")
		}
		target.Scope, target.TargetID = "room", room
	}
	switch {
	case request.returnsHome:
		if !request.self || target.Scope != "" {
			return scheduleTargetDenied("A return-home reminder requires the verified speaker as its only recipient.")
		}
		target.Scope, target.TargetID = scheduler.MemberPhoneScope, owner
	case request.named != "":
		if localOnly || owner == unverifiedScheduleOwner {
			return scheduleTargetDenied("Only a permitted, verified adult can set reminders for a named member.")
		}
		id, err := r.namedReminderRecipient(ctx, request.named, args.RecipientName)
		if err != nil {
			return failedResult("error.schedule_recipient", errors.New("Could not verify the named reminder recipient."))
		}
		if id == "" {
			return scheduleTargetDenied("Say the intended recipient's configured name unambiguously when requesting the reminder.")
		}
		target.Scope, target.TargetID = scheduler.MemberPhoneScope, id
	case request.self && target.Scope == "":
		target.Scope, target.TargetID = scheduler.MemberPhoneScope, owner
	case request.timer && target.Scope == "":
		target.Scope = "node"
	case !(request.self || request.timer || request.announcement) || target.Scope == "":
		return scheduleTargetDenied("Ask for a reminder or timer, or say explicitly where the announcement should play.")
	}
	if (args.TargetScope != "" && args.TargetScope != target.Scope) || (args.RecipientName != "" && request.named == "") || (args.RoomName != "" && target.Scope != "room") {
		return scheduleTargetDenied("The requested tool destination does not match what the speaker asked for.")
	}
	if HasPrivateTurnFloor(ctx) && (target.Scope != scheduler.MemberPhoneScope || target.TargetID != owner) {
		if !request.timer {
			return scheduleTargetDenied("This private conversation cannot send a reminder to another person or a speaker.")
		}
		// A local timer still works when its model can see private context,
		// but no model-generated content from that context is spoken or listed.
		args.Title, args.Message = "Timer", "Timer finished."
	}
	switch target.Scope {
	case scheduler.MemberPhoneScope:
		if owner == unverifiedScheduleOwner || localOnly {
			return scheduleTargetDenied("Personal reminders require a permitted, verified speaker.")
		}
		if args.Kind == scheduler.ScheduleHAEvent {
			return scheduleTargetDenied("Personal reminders can use only a time, recurrence, or the speaker's own return home.")
		}
	case "node":
		target.TargetID = node.NodeID
	case "room":
		if localScheduleRoom(request.destination) {
			target.TargetID = node.RoomID
			if args.RoomName != "" && scheduleWords(args.RoomName) != scheduleWords(node.RoomID) && scheduleWords(args.RoomName) != scheduleWords(node.HAAreaID) {
				return scheduleTargetDenied("The requested room does not match the current room.")
			}
		}
		if localOnly && target.TargetID != node.RoomID {
			return scheduleTargetDenied("The requested room is not permitted for this speaker.")
		}
	case "household":
		_, configured := r.guard.roleRules[role]
		if localOnly || (configured && !override.AllowHouseholdSchedules) {
			return deniedResult("deny.household_schedule_not_allowed", "This role cannot create household schedules.")
		}
		if configured && !override.AllowWholeHomeAnnouncements {
			return deniedResult("deny.whole_home_announcement_not_allowed", "This role cannot schedule a whole-home announcement.")
		}
		target.TargetID = "household"
	}
	if target.TargetID == "" {
		return scheduleTargetDenied("The requested destination is unavailable.")
	}
	spec := scheduler.ScheduleSpec{Kind: args.Kind, Title: args.Title, Message: args.Message, Target: target, CreatedBy: owner}
	switch args.Kind {
	case scheduler.ScheduleOneShot:
		if args.CronExpr != "" || args.EventRule != nil {
			return invalidArgs(errors.New("one_shot accepts only trigger_at"))
		}
		trigger, err := time.Parse(time.RFC3339, args.TriggerAt)
		if err != nil {
			return invalidArgs(errors.New("one-shot schedules require an RFC 3339 trigger_at"))
		}
		spec.TriggerAt = &trigger
	case scheduler.ScheduleCron:
		if args.TriggerAt != "" || args.EventRule != nil {
			return invalidArgs(errors.New("cron accepts only cron_expr"))
		}
		spec.CronExpr = args.CronExpr
	case scheduler.ScheduleMemberReturn:
		if args.TriggerAt != "" || args.CronExpr != "" || args.EventRule != nil {
			return invalidArgs(errors.New("member_return uses only the speaker's configured presence entity; do not supply a trigger or event_rule"))
		}
	case scheduler.ScheduleHAEvent:
		if args.EventRule == nil || args.TriggerAt != "" || args.CronExpr != "" {
			return invalidArgs(errors.New("ha_event requires only an event_rule"))
		}
		if result := r.checkScheduleEvent(ctx, node, args.EventRule.EntityID, localOnly); result.IsError {
			return result
		}
		spec.EventRule = args.EventRule
	default:
		return invalidArgs(errors.New("kind must be one_shot, cron, ha_event, or member_return"))
	}
	id, err := r.sched.Create(ctx, spec)
	switch {
	case errors.Is(err, scheduler.ErrMemberPhoneUnavailable):
		return scheduleTargetDenied("The recipient does not have a unique Home Assistant Companion App phone binding. Nothing was scheduled.")
	case errors.Is(err, scheduler.ErrMemberPresenceUnavailable):
		return scheduleTargetDenied("The speaker does not have a unique configured home-presence entity. Nothing was scheduled.")
	case err != nil:
		return failedResult("allow.schedule_create", err)
	}
	result := jsonResult("allow.schedule_create", struct {
		ID          int64  `json:"id"`
		Destination string `json:"destination"`
	}{id, target.Scope})
	result.TouchedPrivate = privateScheduleTarget(target)
	return result
}

func (r *DefaultRegistry) namedReminderRecipient(ctx context.Context, text, assertedName string) (string, error) {
	if r.db == nil {
		return "", errors.New("member roster unavailable")
	}
	rows, err := r.db.SQL().QueryContext(ctx, `SELECT member_id, display_name FROM members WHERE active = 1`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var id, matched string
	ambiguous := false
	for rows.Next() {
		var memberID, name string
		if err := rows.Scan(&memberID, &name); err != nil {
			return "", err
		}
		name = scheduleWords(name)
		if name == "" || !recipientMentioned(text, name) {
			continue
		}
		if len(name) > len(matched) {
			id, matched, ambiguous = memberID, name, false
		} else if len(name) == len(matched) {
			ambiguous = true
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if ambiguous || (assertedName != "" && scheduleWords(assertedName) != matched) {
		return "", nil
	}
	return id, nil
}

func namedRoomRequest(text string) bool {
	if tail, ok := schedulePrefix(text, "in the"); ok {
		// This look-alike is a time expression, not an explicit destination.
		for _, when := range []string{"morning", "afternoon", "evening", "middle", "next"} {
			if _, ok := schedulePrefix(tail, when); ok {
				return false
			}
		}
		return tail != ""
	}
	return false
}

func localScheduleRoom(text string) bool {
	for _, here := range []string{"in this room", "在这个房间"} {
		if _, ok := schedulePrefix(text, here); ok {
			return true
		}
	}
	return false
}

func (r *DefaultRegistry) namedScheduleRoom(ctx context.Context, destination, assertedName string) (string, error) {
	if r.db == nil {
		return "", errors.New("node topology unavailable")
	}
	var text string
	for _, lead := range []string{"in the", "in", "在"} {
		if tail, ok := schedulePrefix(destination, lead); ok {
			text = tail
			break
		}
	}
	rows, err := r.db.SQL().QueryContext(ctx, `SELECT DISTINCT room_id, ha_area_id FROM nodes`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var room, matched string
	ambiguous := false
	for rows.Next() {
		var roomID, areaID string
		if err := rows.Scan(&roomID, &areaID); err != nil {
			return "", err
		}
		for _, name := range []string{scheduleWords(roomID), scheduleWords(areaID)} {
			if name == "" || !recipientMentioned(text, name) {
				continue
			}
			if len(name) > len(matched) {
				room, matched, ambiguous = roomID, name, false
			} else if len(name) == len(matched) && room != roomID {
				ambiguous = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if ambiguous || (assertedName != "" && scheduleWords(assertedName) != matched && scheduleWords(assertedName) != scheduleWords(room)) {
		return "", nil
	}
	return room, nil
}

func (r *DefaultRegistry) checkScheduleEvent(ctx context.Context, node domain.NodeProfile, entity string, localOnly bool) ToolResult {
	if r.bus == nil || r.db == nil || r.guard.deniesEntity(entity) || strings.HasPrefix(entity, "person.") || strings.HasPrefix(entity, "device_tracker.") {
		return deniedResult("deny.entity_not_exposed", "This event source is not available for general schedules.")
	}
	var found int
	err := r.db.SQL().QueryRowContext(ctx, `SELECT 1 FROM members WHERE active = 1 AND room_presence_entity = ? LIMIT 1`, entity).Scan(&found)
	if !errors.Is(err, sql.ErrNoRows) {
		return deniedResult("deny.entity_not_exposed", "This event source is not available for general schedules.")
	}
	exposed, err := r.bus.IsExposed(ctx, entity)
	if err != nil || !exposed {
		return deniedResult("deny.entity_not_exposed", "This event source is not available.")
	}
	area := areaMembership{bus: r.bus, id: node.HAAreaID}
	if localOnly && !area.contains(ctx, entity) {
		return deniedResult("deny.outside_current_room", "This event source is not confirmed to be in the current room.")
	}
	return ToolResult{}
}

func (r *DefaultRegistry) scheduleVisibility(node domain.NodeProfile, speaker domain.SpeakerContext, owner string) (scheduler.ScheduleVisibility, bool) {
	if r.guard == nil {
		return scheduler.ScheduleVisibility{}, false
	}
	role := speaker.Policy.ToolRole
	if owner == unverifiedScheduleOwner {
		role = domain.RoleUnenrolled
	}
	override, decision := r.guard.roomRole(node, role)
	return scheduler.ScheduleVisibility{
		LocalOnly:      !unrestrictedRole(role) || override.Scope == "current_room_only",
		LocalNodeID:    node.NodeID,
		LocalRoomID:    node.RoomID,
		ExcludePrivate: !speaker.Policy.AllowPrivateMemory || !speaker.Policy.HasReadScope(domain.ScopeMember, owner),
	}, decision.RuleID == ""
}

func (r *DefaultRegistry) listSchedules(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, raw json.RawMessage) ToolResult {
	var args struct {
		Status          string `json:"status"`
		IncludeInactive bool   `json:"include_inactive"`
	}
	if err := optionalObject(raw, &args); err != nil {
		return invalidArgs(err)
	}
	switch args.Status {
	case "", "active", "fired", "missed", "cancelled":
	default:
		return invalidArgs(errors.New("invalid schedule status"))
	}
	owner := scheduleOwner(speaker)
	visibility, allowed := r.scheduleVisibility(node, speaker, owner)
	if !allowed {
		return scheduleTargetDenied("Schedules are not permitted from this room for this speaker.")
	}
	records, err := r.sched.List(ctx, scheduler.ListFilter{
		CreatedBy: owner, Status: args.Status, IncludeInactive: args.IncludeInactive, Visibility: visibility,
	})
	if err != nil {
		return failedResult("allow.schedule_list", err)
	}
	touchedPrivate := false
	for i := range records {
		if rec := &records[i]; privateScheduleTarget(rec.Target) {
			touchedPrivate = true
			rec.EventRule = nil
			rec.Target.TargetID = ""
		}
	}
	if records == nil {
		records = []scheduler.ScheduleRecord{}
	}
	result := jsonResult("allow.schedule_list", records)
	result.TouchedPrivate = touchedPrivate
	return result
}

func (r *DefaultRegistry) cancelSchedules(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, raw json.RawMessage) ToolResult {
	var args struct {
		ID            int64  `json:"id"`
		TitleContains string `json:"title_contains"`
	}
	if err := decodeObject(raw, &args); err != nil {
		return invalidArgs(err)
	}
	args.TitleContains = strings.TrimSpace(args.TitleContains)
	if args.ID < 0 || (args.ID == 0 && args.TitleContains == "") {
		return invalidArgs(errors.New("provide a positive schedule id or a title fragment"))
	}
	owner := scheduleOwner(speaker)
	visibility, allowed := r.scheduleVisibility(node, speaker, owner)
	if !allowed {
		return scheduleTargetDenied("Schedules are not permitted from this room for this speaker.")
	}
	count, err := r.sched.Cancel(ctx, scheduler.CancelFilter{
		ID: args.ID, TitleContains: args.TitleContains, CreatedBy: owner, Visibility: visibility,
	})
	if err != nil {
		return failedResult("allow.schedule_cancel", err)
	}
	result := jsonResult("allow.schedule_cancel", map[string]int{"cancelled": count})
	// A title match within a permitted private scope can reveal private data.
	result.TouchedPrivate = count != 0 && !visibility.LocalOnly && !visibility.ExcludePrivate
	return result
}
