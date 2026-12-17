package node

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
)

const memberPresenceWindow = 5 * time.Minute

type presenceObservation struct {
	nodeID string
	roomID string
	at     time.Time
}

// Keep the two most recently observed rooms so repeated turns in one room do not erase a conflict.
type presenceHistory [2]presenceObservation

func (h *presenceHistory) record(p presenceObservation) {
	for i := range h {
		if !h[i].at.IsZero() && h[i].roomID == p.roomID {
			if p.at.Before(h[i].at) {
				return
			}
			h[i] = p
			if i == 1 && h[1].at.After(h[0].at) {
				h[0], h[1] = h[1], h[0]
			}
			return
		}
	}
	if !p.at.Before(h[0].at) {
		h[0], h[1] = p, h[0]
	} else if !p.at.Before(h[1].at) {
		h[1] = p
	}
}

// RecordMemberPresence records a turn already verified as Identified by the caller.
func (m *HubManager) RecordMemberPresence(memberID, nodeID string, at time.Time) {
	n := m.byID[nodeID]
	if memberID == "" || n == nil || n.profile.RoomID == "" || at.IsZero() {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	history := m.presence[memberID]
	history.record(presenceObservation{nodeID: nodeID, roomID: n.profile.RoomID, at: at})
	m.presence[memberID] = history
}

func (m *HubManager) RouteAnnouncement(ctx context.Context, spec domain.TargetSpec) (AnnouncementRoute, error) {
	if err := ctx.Err(); err != nil {
		return AnnouncementRoute{}, err
	}
	var route AnnouncementRoute
	switch spec.Scope {
	case "node":
		if p, ok := m.Profile(spec.TargetID); ok {
			route.Nodes = []domain.NodeProfile{p}
		}
	case "room":
		route.Nodes = m.roomProfiles(spec.TargetID)
	case "household":
		route.Nodes = m.householdProfiles(ctx)
	case "member_presence":
		var err error
		route, err = m.routeMember(ctx, spec.TargetID)
		if err != nil {
			return AnnouncementRoute{}, err
		}
	default:
		return AnnouncementRoute{}, fmt.Errorf("unknown announcement scope %q", spec.Scope)
	}
	if err := ctx.Err(); err != nil {
		return AnnouncementRoute{}, err
	}
	if spec.Priority != "urgent" && len(route.Nodes) > 0 {
		localNow := m.clockNow().In(m.tz)
		var playing []domain.NodeProfile
		for _, p := range route.Nodes {
			if !p.QuietHours.IsActive(localNow) || p.QuietHours.VolumePct > 0 {
				playing = append(playing, p)
			}
		}
		if len(playing) > 0 {
			route.Nodes = playing
		} else {
			// Retain the quiet-muted nodes so the scheduler can defer until quietEnd
			// instead of polling every 5 minutes or missing the morning window on reboot.
			route.Deferred = true
		}
	}

	return route, nil
}

func (m *HubManager) roomProfiles(roomID string) []domain.NodeProfile {
	m.mu.Lock()
	defer m.mu.Unlock()
	groups := make(map[string]struct{})
	var profiles []domain.NodeProfile
	for i := range m.nodes {
		n := &m.nodes[i]
		if !n.online || n.profile.RoomID != roomID {
			continue
		}
		if _, ok := groups[n.profile.AcousticGroupID]; !ok {
			groups[n.profile.AcousticGroupID] = struct{}{}
			profiles = append(profiles, n.profile)
		}
	}
	return profiles
}

func (m *HubManager) householdProfiles(ctx context.Context) []domain.NodeProfile {
	m.mu.Lock()
	online := make([]domain.NodeProfile, 0, len(m.nodes))
	for i := range m.nodes {
		if n := &m.nodes[i]; n.online {
			online = append(online, n.profile)
		}
	}
	m.mu.Unlock()

	// A room's occupancy sensor need not be on its currently online representative.
	occupancy := make(map[string]string)
	if m.bus != nil {
		for i := range m.nodes {
			p := &m.nodes[i].profile
			if p.OccupancyEntity != "" && occupancy[p.RoomID] == "" {
				occupancy[p.RoomID] = p.OccupancyEntity
			}
		}
	}
	rooms := make(map[string]struct{})
	groups := make(map[string]struct{})
	var profiles []domain.NodeProfile
	for _, p := range online {
		if _, seen := rooms[p.RoomID]; seen {
			continue
		}
		if _, seen := groups[p.AcousticGroupID]; seen {
			continue
		}
		rooms[p.RoomID] = struct{}{}
		if entity := occupancy[p.RoomID]; entity != "" {
			state, ok, err := m.bus.GetState(ctx, entity)
			if err == nil && ok && state.State == "off" {
				continue
			}
		}
		groups[p.AcousticGroupID] = struct{}{}
		profiles = append(profiles, p)
	}
	return profiles
}

func (m *HubManager) routeMember(ctx context.Context, memberID string) (AnnouncementRoute, error) {
	if m.db == nil {
		return AnnouncementRoute{}, fmt.Errorf("route member announcement: no store configured")
	}
	var tracker, notify string
	err := m.db.SQL().QueryRowContext(ctx, `SELECT COALESCE(room_presence_entity, ''), COALESCE(fallback_notify_service, '')
		FROM members WHERE member_id = ? AND active = 1`, memberID).Scan(&tracker, &notify)
	if errors.Is(err, sql.ErrNoRows) {
		return AnnouncementRoute{Deferred: true}, nil
	}
	if err != nil {
		return AnnouncementRoute{}, fmt.Errorf("read member routing settings: %w", err)
	}
	fallback := AnnouncementRoute{FallbackNotify: notify, Deferred: notify == ""}
	if tracker != "" && m.bus != nil {
		state, ok, err := m.bus.GetState(ctx, tracker)
		if err == nil && ok {
			if roomID := m.trackedRoom(state.State); roomID != "" {
				if p, ok := m.onlineRepresentative(roomID); ok {
					return AnnouncementRoute{Nodes: []domain.NodeProfile{p}}, nil
				}
				return fallback, nil
			}
		}
	}

	voice, err := m.recentMemberPresence(ctx, memberID)
	if err != nil {
		return AnnouncementRoute{}, err
	}
	if n := m.byID[voice.nodeID]; n != nil && n.profile.RoomID == voice.roomID {
		m.mu.Lock()
		online := n.online
		m.mu.Unlock()
		if online {
			return AnnouncementRoute{Nodes: []domain.NodeProfile{n.profile}}, nil
		}
	}
	return fallback, nil
}

// A tracker can report a room or HA area, but neither is proof if it names multiple rooms.
func (m *HubManager) trackedRoom(state string) string {
	switch strings.ToLower(state) {
	case "", "unknown", "unavailable", "not_home", "away":
		return ""
	}
	var roomID string
	for i := range m.nodes {
		p := &m.nodes[i].profile
		if p.RoomID != "" && (p.RoomID == state || p.HAAreaID == state) {
			if roomID != "" && roomID != p.RoomID {
				return ""
			}
			roomID = p.RoomID
		}
	}
	return roomID
}

func (m *HubManager) onlineRepresentative(roomID string) (domain.NodeProfile, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.nodes {
		if n := &m.nodes[i]; n.online && n.profile.RoomID == roomID {
			return n.profile, true
		}
	}
	return domain.NodeProfile{}, false
}

func (m *HubManager) recentMemberPresence(ctx context.Context, memberID string) (presenceObservation, error) {
	m.mu.Lock()
	history := m.presence[memberID]
	now := m.now()
	m.mu.Unlock()
	cutoff := now.Add(-memberPresenceWindow)
	var latest presenceObservation
	conflict := false
	consider := func(p presenceObservation) {
		if p.roomID == "" || p.at.Before(cutoff) || p.at.After(now) {
			return
		}
		if latest.roomID != "" && p.roomID != latest.roomID {
			conflict = true
		}
		if p.at.After(latest.at) {
			latest = p
		}
	}
	for _, p := range history {
		consider(p)
	}

	// RFC3339Nano omits zero fractions; the trailing Z would otherwise sort those times last within a second.
	stamp := func(t time.Time) string { return strings.TrimSuffix(store.FormatTime(t), "Z") }
	rows, err := m.db.SQL().QueryContext(ctx, `SELECT node_id, room_id, created_at
		FROM session_turns WHERE member_id = ? AND speaker_kind = ?
		  AND created_at >= ? AND created_at < ? AND rtrim(created_at, 'Z') <= ?
		ORDER BY rtrim(created_at, 'Z') DESC, id DESC LIMIT 2`, memberID, domain.IdentityIdentified,
		stamp(cutoff.Truncate(time.Second)), stamp(now.Truncate(time.Second).Add(time.Second)), stamp(now))
	if err != nil {
		return presenceObservation{}, fmt.Errorf("query identified member turns: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p presenceObservation
		var createdAt string
		if err := rows.Scan(&p.nodeID, &p.roomID, &createdAt); err != nil {
			return presenceObservation{}, fmt.Errorf("read identified member turn: %w", err)
		}
		p.at, err = store.ParseTime(createdAt)
		if err != nil {
			return presenceObservation{}, fmt.Errorf("read identified member turn time: %w", err)
		}
		consider(p)
	}
	if err := rows.Err(); err != nil {
		return presenceObservation{}, fmt.Errorf("read identified member turns: %w", err)
	}
	if conflict {
		return presenceObservation{}, nil
	}
	return latest, nil
}
