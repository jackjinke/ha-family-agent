package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/scheduler"
)

const maxAnnounceRunes = 500

type announceNowArgs struct {
	TargetScope string `json:"target_scope"`
	Room        string `json:"room"`
	Message     string `json:"message"`
	Priority    string `json:"priority"`
}

func (r *DefaultRegistry) announceNow(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, raw json.RawMessage) ToolResult {
	var args announceNowArgs
	if err := decodeObject(raw, &args); err != nil {
		return invalidArgs(err)
	}
	message := strings.TrimSpace(args.Message)
	if message == "" {
		return invalidArgs(errors.New("announcement message must not be empty"))
	}
	if utf8.RuneCountInString(message) > maxAnnounceRunes {
		return invalidArgs(errors.New("announcement message is too long"))
	}
	if args.Priority != "" && args.Priority != "normal" && args.Priority != "urgent" {
		return invalidArgs(errors.New("priority must be normal or urgent"))
	}
	if args.TargetScope != "room" && args.TargetScope != "household" {
		return invalidArgs(errors.New("target_scope must be room or household"))
	}
	if r.guard == nil || r.sched == nil {
		return scheduleTargetDenied("Announcements are unavailable.")
	}
	if HasPrivateTurnFloor(ctx) {
		return scheduleTargetDenied("This private conversation cannot send an announcement to another speaker.")
	}
	owner := scheduleOwner(speaker)
	role := speaker.Policy.ToolRole
	if owner == unverifiedScheduleOwner {
		role = domain.RoleUnenrolled
	}
	override, decision := r.guard.roomRole(node, role)
	if decision.RuleID != "" {
		return scheduleTargetDenied("Announcements are not permitted from this room for this speaker.")
	}
	if !unrestrictedRole(role) || override.Scope == "current_room_only" {
		return deniedResult("deny.announce_not_allowed", "Only a permitted, verified adult can announce to other rooms.")
	}

	target := domain.TargetSpec{Scope: args.TargetScope, Priority: args.Priority}
	switch args.TargetScope {
	case "room":
		if strings.TrimSpace(args.Room) == "" {
			return invalidArgs(errors.New("room is required when target_scope is room"))
		}
		roomID, err := r.resolveAnnounceRoom(ctx, args.Room)
		if err != nil {
			return failedResult("error.announce_room", errors.New("Could not verify the target room."))
		}
		if roomID == "" {
			return scheduleTargetDenied("The requested room does not match an unambiguous configured speaker room.")
		}
		if roomID == node.RoomID {
			return jsonResult("allow.announce_now", map[string]any{
				"ok":     false,
				"reason": "You are already in that room; speak the message directly in your reply instead.",
			})
		}
		target.TargetID = roomID
	case "household":
		if override, configured := r.guard.roleRules[role]; configured && !override.AllowWholeHomeAnnouncements {
			return deniedResult("deny.whole_home_announcement_not_allowed", "This role cannot make a whole-home announcement.")
		}
		target.TargetID = "household"
	}

	type immediateAnnouncer interface {
		AnnounceNow(ctx context.Context, target domain.TargetSpec, message, excludeNodeID string) (scheduler.AnnounceReport, error)
	}
	dispatcher, ok := r.sched.(immediateAnnouncer)
	if !ok {
		return failedResult("error.announce_now", errors.New("Immediate announcements are not supported by the scheduler."))
	}
	report, err := dispatcher.AnnounceNow(ctx, target, message, node.NodeID)
	if err != nil {
		return failedResult("error.announce_now", err)
	}
	if len(report.DispatchedNodes) == 0 {
		reason := "No online speaker is available in the target destination."
		if report.Deferred {
			reason = "The target speaker is muted during quiet hours."
		}
		return jsonResult("allow.announce_now", map[string]any{
			"ok":       false,
			"deferred": report.Deferred,
			"reason":   reason,
		})
	}
	return jsonResult("allow.announce_now", struct {
		OK bool `json:"ok"`
		scheduler.AnnounceReport
	}{OK: true, AnnounceReport: report})
}

func (r *DefaultRegistry) resolveAnnounceRoom(ctx context.Context, query string) (string, error) {
	if r.db == nil {
		return "", errors.New("node topology unavailable")
	}
	needle := strings.ToLower(strings.TrimSpace(query))
	if needle == "" {
		return "", nil
	}
	areaNames := make(map[string][]string)
	if snap := r.HomeSnapshot(ctx, 30*time.Second); snap != nil {
		for _, a := range snap.Areas {
			names := []string{a.AreaID, a.Name}
			names = append(names, a.Aliases...)
			areaNames[strings.ToLower(a.AreaID)] = names
		}
	}
	rows, err := r.db.SQL().QueryContext(ctx, `SELECT DISTINCT room_id, ha_area_id FROM nodes`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	matched := ""
	for rows.Next() {
		var roomID, areaID string
		if err := rows.Scan(&roomID, &areaID); err != nil {
			return "", err
		}
		candidates := []string{roomID, areaID}
		if extra, ok := areaNames[strings.ToLower(areaID)]; ok {
			candidates = append(candidates, extra...)
		}
		hit := false
		for _, c := range candidates {
			if c != "" && strings.ToLower(strings.TrimSpace(c)) == needle {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		if matched != "" && matched != roomID {
			return "", nil
		}
		matched = roomID
	}
	return matched, rows.Err()
}
