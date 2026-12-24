package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
)

const (
	maxExtraQueryItems   = 30
	maxHistoryEntities   = 6
	defaultHistoryHours  = 24.0
	minHistoryHours      = 0.25
	maxHistoryHours      = 168.0
	maxHistoryTransitions = 12
)

type extraQueryItem struct {
	EntityID    string         `json:"entity_id"`
	Area        string         `json:"area,omitempty"`
	Name        string         `json:"name"`
	State       string         `json:"state"`
	Unit        string         `json:"unit,omitempty"`
	DeviceClass string         `json:"device_class,omitempty"`
	LastChanged string         `json:"last_changed,omitempty"`
	Attributes  map[string]any `json:"attributes,omitempty"`
}

func (r *DefaultRegistry) rawHomeSnapshot(ctx context.Context, maxAge time.Duration) *homebus.HomeSnapshot {
	if r.bus == nil {
		return nil
	}
	type snapshotBus interface {
		HomeSnapshot(context.Context, time.Duration) (*homebus.HomeSnapshot, error)
	}
	sb, ok := r.bus.(snapshotBus)
	if !ok {
		return nil
	}
	snap, err := sb.HomeSnapshot(ctx, maxAge)
	if err != nil {
		return nil
	}
	return snap
}

func (r *DefaultRegistry) queryExtra(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, raw json.RawMessage) ToolResult {
	if r.bus == nil || r.guard == nil {
		return deniedResult("deny.home_assistant_unavailable", "Home Assistant state is unavailable.")
	}
	var args struct {
		Category string `json:"category"`
		Area     string `json:"area"`
		Query    string `json:"query"`
	}
	if err := decodeObject(raw, &args); err != nil {
		return invalidArgs(err)
	}
	cat := strings.TrimSpace(args.Category)
	if cat == "" {
		return invalidArgs(errors.New("category is required"))
	}
	role := speaker.Policy.ToolRole
	if role == domain.RoleChild {
		return deniedResult("deny.role_not_allowed", "This query tool is not available to this role.")
	}
	isControlOther := cat == extraCategoryControllableOther
	if isControlOther {
		if !r.guard.canControlValidEntity(node, role) {
			return deniedResult("deny.category_not_allowed", "This query category is only available in authenticated Home Assistant UI sessions.")
		}
	} else if !r.guard.hasExtraCategory(cat) {
		return deniedResult("deny.unknown_category", fmt.Sprintf("Unknown extra query category %q.", cat))
	}

	snap := r.rawHomeSnapshot(ctx, 15*time.Second)
	entities, rawStates := r.snapshotEntitiesForQuery(ctx, snap)

	areaFilter := strings.ToLower(strings.TrimSpace(args.Area))
	queryFilter := strings.ToLower(strings.TrimSpace(args.Query))
	attrKeys := r.guard.extraCategoryAttributes(cat)

	var inCategory []homebus.SnapshotEntity
	for _, se := range entities {
		if isControlOther {
			if !r.guard.isHAUIControllableOther(se) {
				continue
			}
		} else {
			if !r.guard.matchesExtraCategory(cat, se) {
				continue
			}
			if !r.guard.allowsExtraReadForNode(node, role, se) {
				continue
			}
		}
		inCategory = append(inCategory, se)
	}

	var areaMatched []homebus.SnapshotEntity
	if areaFilter != "" {
		for _, se := range inCategory {
			if matchesAreaFilter(se, areaFilter) {
				areaMatched = append(areaMatched, se)
			}
		}
	} else {
		areaMatched = inCategory
	}

	var matched []homebus.SnapshotEntity
	queryFallback := false
	if queryFilter != "" {
		for _, se := range areaMatched {
			if matchesQueryFilter(se, queryFilter) {
				matched = append(matched, se)
			}
		}
		// Never fail a small named category because an LLM supplied a verbose
		// natural-language phrase in `query`; fall back to the category slice.
		if len(matched) == 0 && !isControlOther {
			if len(areaMatched) > 0 {
				matched = areaMatched
			} else {
				matched = inCategory
			}
			queryFallback = true
		}
	} else {
		matched = areaMatched
		if len(matched) == 0 && areaFilter != "" && !isControlOther {
			matched = inCategory
			queryFallback = true
		}
	}

	// Prioritize active/alert states so truncation never drops interesting readings.
	slices.SortStableFunc(matched, func(a, b homebus.SnapshotEntity) int {
		pa, pb := extraItemPriority(a), extraItemPriority(b)
		if pa != pb {
			return pa - pb
		}
		if a.AreaName != b.AreaName {
			return strings.Compare(a.AreaName, b.AreaName)
		}
		return strings.Compare(a.EntityID, b.EntityID)
	})

	truncated := len(matched) > maxExtraQueryItems
	limit := len(matched)
	if truncated {
		limit = maxExtraQueryItems
	}
	items := make([]extraQueryItem, 0, limit)
	for _, se := range matched[:limit] {
		item := extraQueryItem{
			EntityID:    se.EntityID,
			Area:        se.AreaName,
			Name:        se.Name,
			State:       se.State,
			Unit:        se.Unit,
			DeviceClass: se.DeviceClass,
		}
		if !se.LastChanged.IsZero() {
			item.LastChanged = se.LastChanged.In(r.tz).Format("01-02 15:04")
		}
		if len(attrKeys) > 0 {
			if st, ok := rawStates[se.EntityID]; ok && len(st.Attributes) > 0 {
				attrs := make(map[string]any, len(attrKeys))
				for _, k := range attrKeys {
					if v, exists := st.Attributes[k]; exists && v != nil {
						attrs[k] = v
					}
				}
				if len(attrs) > 0 {
					item.Attributes = attrs
				}
			}
		}
		items = append(items, item)
	}
	resp := map[string]any{
		"category":  cat,
		"total":     len(matched),
		"truncated": truncated,
		"items":     items,
	}
	if queryFallback {
		resp["query_fallback"] = true
	}
	return jsonResult("allow.ha_query_extra", resp)
}

func (r *DefaultRegistry) snapshotEntitiesForQuery(ctx context.Context, snap *homebus.HomeSnapshot) ([]homebus.SnapshotEntity, map[string]homebus.EntityState) {
	if snap != nil && len(snap.AllEntities) > 0 {
		return snap.AllEntities, snap.RawStates
	}
	states, err := r.bus.ListStates(ctx)
	if err != nil {
		return nil, nil
	}
	entities := make([]homebus.SnapshotEntity, 0, len(states))
	rawStates := make(map[string]homebus.EntityState, len(states))
	for _, st := range states {
		rawStates[st.EntityID] = st
		dom, _, _ := strings.Cut(st.EntityID, ".")
		fn, _ := st.Attributes["friendly_name"].(string)
		if fn == "" {
			fn = st.EntityID
		}
		dc, _ := st.Attributes["device_class"].(string)
		unit, _ := st.Attributes["unit_of_measurement"].(string)
		entities = append(entities, homebus.SnapshotEntity{
			EntityID:    st.EntityID,
			Domain:      dom,
			AreaID:      st.AreaID,
			AreaName:    st.AreaID,
			Name:        strings.TrimSpace(fn),
			DeviceClass: strings.TrimSpace(dc),
			Unit:        unit,
			State:       st.State,
			LastChanged: st.LastChanged,
		})
	}
	return entities, rawStates
}

func matchesAreaFilter(se homebus.SnapshotEntity, needle string) bool {
	return strings.Contains(strings.ToLower(se.AreaID), needle) ||
		strings.Contains(strings.ToLower(se.AreaName), needle)
}

func matchesQueryFilter(se homebus.SnapshotEntity, needle string) bool {
	haystack := strings.ToLower(strings.Join([]string{
		se.EntityID, se.Name, se.DeviceName, se.AreaName, strings.Join(se.Aliases, " "),
	}, " "))
	if strings.Contains(haystack, needle) {
		return true
	}
	tokens := strings.FieldsFunc(needle, func(r rune) bool {
		switch r {
		case ' ', '\t', '/', '\\', ',', '，', '、', ';', '；', ':', '：':
			return true
		}
		return false
	})
	if len(tokens) <= 1 {
		return false
	}
	for _, tok := range tokens {
		if len([]rune(tok)) < 2 {
			continue
		}
		if strings.Contains(haystack, tok) {
			return true
		}
	}
	return false
}

func extraItemPriority(se homebus.SnapshotEntity) int {
	st := strings.ToLower(strings.TrimSpace(se.State))
	switch st {
	case "on", "home", "unlocked", "open", "opening", "detected", "problem", "running":
		return 0
	case "unavailable", "unknown":
		return 3
	case "off", "not_home", "locked", "closed":
		return 2
	default:
		if se.DeviceClass == "battery" {
			if n, err := strconv.ParseFloat(st, 64); err == nil && n <= 25 {
				return 0
			}
		}
		return 1
	}
}

func (r *DefaultRegistry) getHistory(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, raw json.RawMessage) ToolResult {
	if r.bus == nil || r.guard == nil {
		return deniedResult("deny.home_assistant_unavailable", "Home Assistant history is unavailable.")
	}
	type historyBus interface {
		GetHistory(context.Context, []string, time.Time, time.Time) (map[string][]homebus.HistoryPoint, error)
	}
	hb, ok := r.bus.(historyBus)
	if !ok {
		return failedResult("error.ha_history", errors.New("Home Assistant adapter does not support history queries."))
	}
	var args struct {
		EntityIDs []string `json:"entity_ids"`
		Hours     *float64 `json:"hours"`
	}
	if err := decodeObject(raw, &args); err != nil {
		return invalidArgs(err)
	}
	if len(args.EntityIDs) == 0 || len(args.EntityIDs) > maxHistoryEntities {
		return invalidArgs(fmt.Errorf("entity_ids must contain 1 to %d entities", maxHistoryEntities))
	}
	hours := defaultHistoryHours
	if args.Hours != nil {
		hours = *args.Hours
		if math.IsNaN(hours) || math.IsInf(hours, 0) || hours < minHistoryHours || hours > maxHistoryHours {
			return invalidArgs(fmt.Errorf("hours must be between %g and %g", minHistoryHours, maxHistoryHours))
		}
	}

	snap := r.rawHomeSnapshot(ctx, 15*time.Second)
	role := speaker.Policy.ToolRole
	cleanIDs := make([]string, 0, len(args.EntityIDs))
	seen := make(map[string]struct{}, len(args.EntityIDs))
	for _, rawID := range args.EntityIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			return invalidArgs(errors.New("entity_ids must not contain empty strings"))
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		se, known := lookupSnapshotEntity(snap, id)
		if !r.guard.allowsHistoryRead(ctx, node, role, id, se, known) {
			return deniedResult("deny.entity_not_readable", fmt.Sprintf("History for %q is not available.", id))
		}
		cleanIDs = append(cleanIDs, id)
	}

	now := time.Now()
	start := now.Add(-time.Duration(hours * float64(time.Hour)))
	seriesByID, err := hb.GetHistory(ctx, cleanIDs, start, now)
	if err != nil {
		return failedResult("error.ha_history", fmt.Errorf("Could not read Home Assistant history: %w", err))
	}

	summaries := make([]map[string]any, 0, len(cleanIDs))
	for _, id := range cleanIDs {
		se, _ := lookupSnapshotEntity(snap, id)
		summaries = append(summaries, summarizeHistory(id, se, seriesByID[id], start, now, r.tz))
	}
	return jsonResult("allow.ha_get_history", map[string]any{
		"window_hours": hours,
		"entities":     summaries,
	})
}

func lookupSnapshotEntity(snap *homebus.HomeSnapshot, entityID string) (homebus.SnapshotEntity, bool) {
	if snap == nil || snap.EntitiesByID == nil {
		return homebus.SnapshotEntity{}, false
	}
	se, ok := snap.EntitiesByID[entityID]
	return se, ok
}

func summarizeHistory(entityID string, meta homebus.SnapshotEntity, pts []homebus.HistoryPoint, start, end time.Time, tz *time.Location) map[string]any {
	out := map[string]any{"entity_id": entityID}
	if meta.Name != "" {
		out["name"] = meta.Name
	}
	if meta.Unit != "" {
		out["unit"] = meta.Unit
	}
	if len(pts) == 0 {
		out["points"] = 0
		out["note"] = "no state records in window"
		return out
	}

	// Sort and collapse consecutive identical states.
	sorted := slices.Clone(pts)
	slices.SortFunc(sorted, func(a, b homebus.HistoryPoint) int {
		return a.LastChanged.Compare(b.LastChanged)
	})
	dedup := make([]homebus.HistoryPoint, 0, len(sorted))
	for _, p := range sorted {
		if len(dedup) > 0 && dedup[len(dedup)-1].State == p.State {
			continue
		}
		dedup = append(dedup, p)
	}

	out["start_state"] = dedup[0].State
	out["current_state"] = dedup[len(dedup)-1].State
	out["transitions"] = len(dedup) - 1

	// Numeric summary when majority of samples parse as floats.
	var (
		numCount int
		minVal   float64
		maxVal   float64
		minAt    time.Time
		maxAt    time.Time
	)
	for _, p := range dedup {
		v, err := strconv.ParseFloat(strings.TrimSpace(p.State), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		if numCount == 0 || v < minVal {
			minVal, minAt = v, p.LastChanged
		}
		if numCount == 0 || v > maxVal {
			maxVal, maxAt = v, p.LastChanged
		}
		numCount++
	}
	if numCount > 0 && numCount*2 >= len(dedup) {
		out["min"] = map[string]any{"value": minVal, "at": minAt.In(tz).Format("01-02 15:04")}
		out["max"] = map[string]any{"value": maxVal, "at": maxAt.In(tz).Format("01-02 15:04")}
	} else {
		// Discrete state duration breakdown in minutes over [start, end].
		durations := make(map[string]float64)
		for i, p := range dedup {
			segStart := p.LastChanged
			if segStart.Before(start) {
				segStart = start
			}
			segEnd := end
			if i+1 < len(dedup) {
				segEnd = dedup[i+1].LastChanged
			}
			if segEnd.After(segStart) {
				durations[p.State] += segEnd.Sub(segStart).Minutes()
			}
		}
		rounded := make(map[string]float64, len(durations))
		for k, mins := range durations {
			rounded[k] = math.Round(mins*10) / 10
		}
		out["state_durations_min"] = rounded
	}

	// Keep the most recent transitions in local household time.
	if len(dedup) > 1 {
		startIdx := 1
		if len(dedup)-startIdx > maxHistoryTransitions {
			startIdx = len(dedup) - maxHistoryTransitions
		}
		recent := make([]string, 0, len(dedup)-startIdx)
		for i := startIdx; i < len(dedup); i++ {
			recent = append(recent, fmt.Sprintf("%s %s->%s",
				dedup[i].LastChanged.In(tz).Format("01-02 15:04"),
				dedup[i-1].State,
				dedup[i].State,
			))
		}
		out["recent_changes"] = recent
	}
	return out
}
