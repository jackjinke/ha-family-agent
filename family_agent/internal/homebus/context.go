package homebus

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	defaultSnapshotTTL     = 15 * time.Second
	preloadSnapshotTimeout = 5 * time.Second
)

// AreaInfo describes a Home Assistant area.
type AreaInfo struct {
	AreaID  string
	Name    string
	Aliases []string
}

// EntitySnapshot captures a conversation-exposed controllable entity's identity,
// static capabilities, and current live state for prompt assembly and Turn 2+ deltas.
type EntitySnapshot struct {
	AreaID     string
	AreaName   string
	EntityID   string
	Domain     string
	Name       string
	State      string
	Aliases    []string
	StaticMeta string // options/modes/ranges that stay stable across turns (KV-cache friendly)
	LiveExtras string // volatile state attributes (bri=, set=, mode=, pct=)
	Signature  string // compact state+extras signature for Turn 2+ delta comparison
}

// SensorSnapshot captures a conversation-exposed read-only sensor reading.
type SensorSnapshot struct {
	AreaID     string
	AreaName   string
	DeviceName string
	EntityID   string
	Metric     string
	Value      string
	State      string
	Signature  string
}

// SnapshotEntity holds registry and state metadata for any live Home Assistant
// entity, enabling zero-RPC filtered queries and HA UI entity validation.
type SnapshotEntity struct {
	EntityID       string
	Domain         string
	AreaID         string
	AreaName       string
	DeviceName     string
	Name           string
	Aliases        []string
	DeviceClass    string
	EntityCategory string
	Platform       string
	Hidden         bool
	Disabled       bool
	Unit           string
	State          string
	LastChanged    time.Time
}

// HomeSnapshot holds a point-in-time view of Home Assistant areas, node
// placements, entities, and raw states (for household prompt templates).
// Entity visibility and authorization are filtered downstream by HAGuard
// against the declarative ha-policy.yaml.
type HomeSnapshot struct {
	CapturedAt     time.Time
	Areas          []AreaInfo
	SatelliteAreas map[string]AreaInfo // keyed by HA device name/slug or node_id
	Controllable   []EntitySnapshot
	Sensors        []SensorSnapshot
	RawStates      map[string]EntityState
	AllEntities    []SnapshotEntity
	EntitiesByID   map[string]SnapshotEntity
}

// ResolveNodeArea resolves a node's live HA area from the snapshot, checking optional
// device hints (such as normalized MAC or HA device name) before nodeID and falling
// back to configured area/room IDs when Home Assistant has not assigned the device.
func (s *HomeSnapshot) ResolveNodeArea(nodeID, fallbackAreaID string, hints ...string) AreaInfo {
	if s != nil {
		candidates := make([]string, 0, len(hints)*2+2)
		for _, h := range hints {
			if h = strings.TrimSpace(h); h != "" {
				candidates = append(candidates, strings.ToLower(h), h, normalizeDeviceKey(h))
			}
		}
		if id := strings.TrimSpace(nodeID); id != "" {
			candidates = append(candidates, id, normalizeDeviceKey(id))
		}
		for _, key := range candidates {
			if key == "" {
				continue
			}
			if area, ok := s.SatelliteAreas[key]; ok && (area.AreaID != "" || area.Name != "") {
				return area
			}
		}
		if fallbackAreaID != "" {
			for _, a := range s.Areas {
				if a.AreaID == fallbackAreaID || strings.EqualFold(a.Name, fallbackAreaID) {
					return a
				}
			}
		}
	}
	return AreaInfo{AreaID: fallbackAreaID, Name: fallbackAreaID}
}

// ControllableSignatures returns entity_id -> compact signature for Turn 2+ delta computation.
func (s *HomeSnapshot) ControllableSignatures(allow func(entityID string) bool) map[string]string {
	if s == nil {
		return nil
	}
	out := make(map[string]string, len(s.Controllable))
	for _, e := range s.Controllable {
		if allow != nil && !allow(e.EntityID) {
			continue
		}
		out[e.EntityID] = e.Signature
	}
	return out
}

// snapshotCache serializes HomeSnapshot refreshes (single-flight) so concurrent
// preloads on wake_grant and audio_end share one HA round-trip.
type snapshotCache struct {
	mu       sync.Mutex
	snap     *HomeSnapshot
	inflight chan struct{}
}

// PreloadHomeSnapshot asynchronously refreshes the Home Assistant snapshot if
// the cached copy is older than maxAge. Used on wake_grant/follow_up_start so
// live room/device context is already warm in memory when audio_end arrives.
func (b *SupervisorBus) PreloadHomeSnapshot(ctx context.Context, maxAge time.Duration) {
	if maxAge <= 0 {
		maxAge = 3 * time.Second
	}
	b.snapCache.mu.Lock()
	if b.snapCache.snap != nil && time.Since(b.snapCache.snap.CapturedAt) < maxAge {
		b.snapCache.mu.Unlock()
		return
	}
	if b.snapCache.inflight != nil {
		b.snapCache.mu.Unlock()
		return
	}
	b.snapCache.mu.Unlock()

	go func() {
		bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), preloadSnapshotTimeout)
		defer cancel()
		_, _ = b.HomeSnapshot(bgCtx, maxAge)
	}()
}

// HomeSnapshot returns a live Home Assistant context snapshot, reusing a cached
// snapshot newer than maxAge (or joining an in-flight preload).
func (b *SupervisorBus) HomeSnapshot(ctx context.Context, maxAge time.Duration) (*HomeSnapshot, error) {
	if maxAge <= 0 {
		maxAge = defaultSnapshotTTL
	}
	for {
		b.snapCache.mu.Lock()
		if b.snapCache.snap != nil && time.Since(b.snapCache.snap.CapturedAt) < maxAge {
			snap := b.snapCache.snap
			b.snapCache.mu.Unlock()
			return snap, nil
		}
		if ch := b.snapCache.inflight; ch != nil {
			b.snapCache.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		done := make(chan struct{})
		b.snapCache.inflight = done
		b.snapCache.mu.Unlock()

		snap, err := b.fetchHomeSnapshot(ctx)

		b.snapCache.mu.Lock()
		if err == nil && snap != nil {
			b.snapCache.snap = snap
		}
		b.snapCache.inflight = nil
		close(done)
		cached := b.snapCache.snap
		b.snapCache.mu.Unlock()

		if err != nil {
			// Fall back to a slightly stale snapshot if HA had a transient glitch.
			if cached != nil && time.Since(cached.CapturedAt) < 2*time.Minute {
				return cached, nil
			}
			return nil, err
		}
		return snap, nil
	}
}

func (b *SupervisorBus) fetchHomeSnapshot(ctx context.Context) (*HomeSnapshot, error) {
	socket, err := b.openSocket(ctx)
	if err != nil {
		return nil, err
	}
	defer socket.close()

	var rawAreas []struct {
		AreaID  string   `json:"area_id"`
		Name    string   `json:"name"`
		Aliases []string `json:"aliases"`
	}
	_ = socket.request("config/area_registry/list", "", &rawAreas)

	var rawDevices []struct {
		ID          string     `json:"id"`
		AreaID      string     `json:"area_id"`
		Name        string     `json:"name"`
		NameByUser  string     `json:"name_by_user"`
		Model       string     `json:"model"`
		Identifiers [][]any    `json:"identifiers"`
		Connections [][]string `json:"connections"`
	}
	if err := socket.request("config/device_registry/list", "", &rawDevices); err != nil {
		return nil, err
	}

	var rawEntities []struct {
		EntityID       string   `json:"entity_id"`
		DeviceID       string   `json:"device_id"`
		AreaID         string   `json:"area_id"`
		Name           string   `json:"name"`
		Aliases        []string `json:"aliases"`
		Platform       string   `json:"platform"`
		EntityCategory string   `json:"entity_category"`
		DisabledBy     *string  `json:"disabled_by"`
		HiddenBy       *string  `json:"hidden_by"`
	}
	if err := socket.request("config/entity_registry/list", "", &rawEntities); err != nil {
		return nil, err
	}

	states, err := b.ListStates(ctx)
	if err != nil {
		return nil, err
	}

	areas := make([]AreaInfo, 0, len(rawAreas))
	areaByID := make(map[string]AreaInfo, len(rawAreas))
	for _, a := range rawAreas {
		info := AreaInfo{AreaID: a.AreaID, Name: strings.TrimSpace(a.Name), Aliases: a.Aliases}
		areas = append(areas, info)
		areaByID[a.AreaID] = info
	}
	slices.SortFunc(areas, func(a, c AreaInfo) int {
		if a.Name != c.Name {
			return strings.Compare(a.Name, c.Name)
		}
		return strings.Compare(a.AreaID, c.AreaID)
	})

	type devMeta struct {
		areaID string
		name   string
	}
	devices := make(map[string]devMeta, len(rawDevices))
	satAreas := make(map[string]AreaInfo)
	ambiguousKeys := make(map[string]bool)
	indexAreaKey := func(k string, area AreaInfo) {
		k = strings.TrimSpace(k)
		if k == "" || ambiguousKeys[k] {
			return
		}
		if prev, exists := satAreas[k]; exists && prev.AreaID != area.AreaID {
			delete(satAreas, k)
			ambiguousKeys[k] = true
			return
		}
		satAreas[k] = area
	}
	for _, d := range rawDevices {
		dname := strings.TrimSpace(d.NameByUser)
		if dname == "" {
			dname = strings.TrimSpace(d.Name)
		}
		devices[d.ID] = devMeta{areaID: d.AreaID, name: dname}
		if d.AreaID != "" {
			if area, ok := areaByID[d.AreaID]; ok {
				for _, k := range []string{dname, d.Name, d.Model} {
					if k = strings.TrimSpace(k); k != "" {
						indexAreaKey(k, area)
						indexAreaKey(normalizeDeviceKey(k), area)
					}
				}
				for _, conn := range d.Connections {
					if len(conn) >= 2 && strings.EqualFold(strings.TrimSpace(conn[0]), "mac") {
						if mac := strings.ToLower(strings.TrimSpace(conn[1])); mac != "" {
							indexAreaKey(mac, area)
						}
					}
				}
			}
		}
	}

	type entMeta struct {
		areaID         string
		deviceName     string
		name           string
		aliases        []string
		platform       string
		entityCategory string
		disabled       bool
		hidden         bool
	}
	entByID := make(map[string]entMeta, len(rawEntities))
	for _, e := range rawEntities {
		dev := devices[e.DeviceID]
		aid := e.AreaID
		if aid == "" {
			aid = dev.areaID
		}
		entByID[e.EntityID] = entMeta{
			areaID:         aid,
			deviceName:     dev.name,
			name:           strings.TrimSpace(e.Name),
			aliases:        e.Aliases,
			platform:       strings.TrimSpace(e.Platform),
			entityCategory: strings.TrimSpace(e.EntityCategory),
			disabled:       e.DisabledBy != nil && strings.TrimSpace(*e.DisabledBy) != "",
			hidden:         e.HiddenBy != nil && strings.TrimSpace(*e.HiddenBy) != "",
		}
	}

	rawStates := make(map[string]EntityState, len(states))
	allEntities := make([]SnapshotEntity, 0, len(states))
	entitiesByID := make(map[string]SnapshotEntity, len(states))
	controllable := make([]EntitySnapshot, 0, len(states))
	sensors := make([]SensorSnapshot, 0, len(states)/2)

	for _, st := range states {
		rawStates[st.EntityID] = st
		dom, _, _ := strings.Cut(st.EntityID, ".")
		meta := entByID[st.EntityID]
		area := areaByID[meta.areaID]
		areaName := area.Name
		if areaName == "" {
			areaName = area.AreaID
		}
		fn, _ := st.Attributes["friendly_name"].(string)
		name := cleanSpaces(fn)
		if name == "" {
			name = cleanSpaces(meta.name)
		}
		if name == "" {
			name = st.EntityID
		}
		dc, _ := st.Attributes["device_class"].(string)
		unit, _ := st.Attributes["unit_of_measurement"].(string)
		aliases := slices.Clone(meta.aliases)
		slices.Sort(aliases)
		se := SnapshotEntity{
			EntityID:       st.EntityID,
			Domain:         dom,
			AreaID:         area.AreaID,
			AreaName:       areaName,
			DeviceName:     cleanSpaces(meta.deviceName),
			Name:           name,
			Aliases:        aliases,
			DeviceClass:    strings.TrimSpace(dc),
			EntityCategory: meta.entityCategory,
			Platform:       meta.platform,
			Hidden:         meta.hidden,
			Disabled:       meta.disabled,
			Unit:           unit,
			State:          st.State,
			LastChanged:    st.LastChanged,
		}
		allEntities = append(allEntities, se)
		entitiesByID[st.EntityID] = se

		if dom == "sensor" || dom == "binary_sensor" {
			devName := cleanSpaces(meta.deviceName)
			metric := name
			if devName != "" {
				if strings.HasPrefix(name, devName) {
					metric = strings.TrimSpace(name[len(devName):])
				}
			} else if idx := strings.IndexByte(name, ' '); idx > 0 {
				devName = name[:idx]
				metric = strings.TrimSpace(name[idx+1:])
			} else {
				devName = "其他"
			}
			metric = strings.TrimSpace(strings.TrimPrefix(metric, "环境参数 "))
			if metric == "" {
				metric = name
			}
			unit, _ := st.Attributes["unit_of_measurement"].(string)
			val := st.State + unit
			sensors = append(sensors, SensorSnapshot{
				AreaID:     area.AreaID,
				AreaName:   areaName,
				DeviceName: devName,
				EntityID:   st.EntityID,
				Metric:     metric,
				Value:      val,
				State:      st.State,
				Signature:  val,
			})
			continue
		}

		staticMeta, liveExtras := formatEntityAttributes(dom, st)
		sig := st.State
		if liveExtras != "" {
			sig += " " + liveExtras
		}
		controllable = append(controllable, EntitySnapshot{
			AreaID:     area.AreaID,
			AreaName:   areaName,
			EntityID:   st.EntityID,
			Domain:     dom,
			Name:       name,
			State:      st.State,
			Aliases:    aliases,
			StaticMeta: staticMeta,
			LiveExtras: liveExtras,
			Signature:  sig,
		})
	}

	slices.SortFunc(controllable, func(a, c EntitySnapshot) int {
		if a.AreaName != c.AreaName {
			return strings.Compare(a.AreaName, c.AreaName)
		}
		return strings.Compare(a.EntityID, c.EntityID)
	})
	slices.SortFunc(sensors, func(a, c SensorSnapshot) int {
		if a.AreaName != c.AreaName {
			return strings.Compare(a.AreaName, c.AreaName)
		}
		if a.DeviceName != c.DeviceName {
			return strings.Compare(a.DeviceName, c.DeviceName)
		}
		return strings.Compare(a.EntityID, c.EntityID)
	})

	slices.SortFunc(allEntities, func(a, c SnapshotEntity) int {
		if a.AreaName != c.AreaName {
			return strings.Compare(a.AreaName, c.AreaName)
		}
		return strings.Compare(a.EntityID, c.EntityID)
	})

	return &HomeSnapshot{
		CapturedAt:     time.Now(),
		Areas:          areas,
		SatelliteAreas: satAreas,
		Controllable:   controllable,
		Sensors:        sensors,
		RawStates:      rawStates,
		AllEntities:    allEntities,
		EntitiesByID:   entitiesByID,
	}, nil
}

func formatEntityAttributes(dom string, st EntityState) (staticMeta string, liveExtras string) {
	var stat []string
	var live []string
	switch dom {
	case "light":
		if st.State == "on" {
			if bri, ok := asFloat(st.Attributes["brightness"]); ok {
				live = append(live, fmt.Sprintf("bri=%d%%", int(math.Round(bri*100/255))))
			}
		}
	case "climate":
		if st.State != "off" && st.State != "unavailable" && st.State != "unknown" {
			if t, ok := asFloat(st.Attributes["temperature"]); ok {
				live = append(live, fmt.Sprintf("set=%g°C", t))
			}
			if fm, ok := st.Attributes["fan_mode"].(string); ok && fm != "" {
				live = append(live, "fan="+fm)
			}
		}
		if modes := stringSliceAttr(st.Attributes["hvac_modes"]); len(modes) > 0 {
			stat = append(stat, "hvac="+strings.Join(modes, "/"))
		}
	case "fan":
		if pm, ok := st.Attributes["preset_mode"].(string); ok && pm != "" {
			live = append(live, "mode="+pm)
		} else if st.State == "on" {
			live = append(live, "mode=未上报")
		}
		if pct, ok := asFloat(st.Attributes["percentage"]); ok {
			live = append(live, fmt.Sprintf("pct=%g%%", pct))
		}
		if pms := stringSliceAttr(st.Attributes["preset_modes"]); len(pms) > 0 {
			stat = append(stat, "modes="+strings.Join(pms, "/"))
		}
	case "select":
		if opts := stringSliceAttr(st.Attributes["options"]); len(opts) > 0 {
			stat = append(stat, "opts="+strings.Join(opts, "/"))
		}
	case "humidifier":
		if hum, ok := asFloat(st.Attributes["humidity"]); ok {
			live = append(live, fmt.Sprintf("set=%g%%", hum))
		}
		if cur, ok := asFloat(st.Attributes["current_humidity"]); ok {
			live = append(live, fmt.Sprintf("cur=%g%%", cur))
		}
		if mode, ok := st.Attributes["mode"].(string); ok && mode != "" {
			live = append(live, "mode="+mode)
		}
		if modes := stringSliceAttr(st.Attributes["available_modes"]); len(modes) > 0 {
			stat = append(stat, "modes="+strings.Join(modes, "/"))
		}
	case "number":
		mn, okMin := asFloat(st.Attributes["min"])
		mx, okMax := asFloat(st.Attributes["max"])
		if okMin && okMax {
			unit, _ := st.Attributes["unit_of_measurement"].(string)
			stat = append(stat, fmt.Sprintf("range=%g..%g%s", mn, mx, unit))
		}
	}
	return strings.Join(stat, " "), strings.Join(live, " ")
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

func stringSliceAttr(v any) []string {
	raw, ok := v.([]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func cleanSpaces(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "  ", " "))
}

func normalizeDeviceKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "-", "_")
	s = strings.ReplaceAll(s, " ", "_")
	return s
}
