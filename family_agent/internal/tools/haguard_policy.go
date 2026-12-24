package tools

import (
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
)

const extraCategoryControllableOther = "controllable_other"

type compiledExtraCategory struct {
	description             string
	domains                 map[string]struct{}
	deviceClasses           map[string]struct{}
	entities                map[string]struct{}
	entityPatterns          []string
	excludePatterns         []string
	excludeEntityCategories map[string]struct{}
	excludeStates           map[string]struct{}
	includeAttributes       []string
}

type compiledHAUIPolicy struct {
	bypassSatelliteRoomScope bool
	allowValidEntityControl  bool
	deniedWriteDomains       map[string]struct{}
	deniedWritePatterns      []string
	allowedServicesByDomain  map[string][]string
}

var defaultHAUIAllowedServices = map[string][]string{
	"light":         {"turn_on", "turn_off", "toggle"},
	"climate":       {"turn_on", "turn_off", "set_temperature", "set_hvac_mode", "set_fan_mode", "set_preset_mode"},
	"fan":           {"turn_on", "turn_off", "toggle", "set_percentage", "set_preset_mode", "oscillate", "set_direction"},
	"humidifier":    {"turn_on", "turn_off", "toggle", "set_humidity", "set_mode"},
	"water_heater":  {"turn_on", "turn_off", "set_temperature", "set_operation_mode"},
	"media_player":  {"turn_on", "turn_off", "toggle", "volume_up", "volume_down", "volume_mute", "volume_set", "media_play", "media_pause", "media_stop", "media_next_track", "media_previous_track", "select_source"},
	"switch":        {"turn_on", "turn_off", "toggle"},
	"input_boolean": {"turn_on", "turn_off", "toggle"},
	"automation":    {"turn_on", "turn_off", "toggle"},
	"select":        {"select_option"},
	"input_select":  {"select_option"},
	"number":        {"set_value"},
	"input_number":  {"set_value"},
	"button":        {"press"},
	"input_button":  {"press"},
	"scene":         {"turn_on"},
	"vacuum":        {"start", "pause", "stop", "return_to_base", "locate"},
	"remote":        {"turn_on", "turn_off", "toggle", "send_command"},
}

func validateGlobList(prefix string, patterns []string) ([]string, error) {
	out := make([]string, 0, len(patterns))
	for _, pat := range patterns {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			return nil, fmt.Errorf("%s: pattern must not be empty", prefix)
		}
		if _, err := path.Match(pat, "domain.entity"); err != nil {
			return nil, fmt.Errorf("%s: invalid glob pattern %q: %w", prefix, pat, err)
		}
		out = append(out, pat)
	}
	return out, nil
}

func compileExtraCategory(name string, raw config.ExtraCategoryConfig) (compiledExtraCategory, error) {
	prefix := fmt.Sprintf("extra_categories[%q]", name)
	entPats, err := validateGlobList(prefix+".entity_patterns", raw.EntityPatterns)
	if err != nil {
		return compiledExtraCategory{}, err
	}
	excPats, err := validateGlobList(prefix+".exclude_patterns", raw.ExcludePatterns)
	if err != nil {
		return compiledExtraCategory{}, err
	}
	cat := compiledExtraCategory{
		description:             strings.TrimSpace(raw.Description),
		domains:                 make(map[string]struct{}, len(raw.Domains)),
		deviceClasses:           make(map[string]struct{}, len(raw.DeviceClasses)),
		entities:                make(map[string]struct{}, len(raw.Entities)),
		entityPatterns:          entPats,
		excludePatterns:         excPats,
		excludeEntityCategories: make(map[string]struct{}, len(raw.ExcludeEntityCategories)),
		excludeStates:           make(map[string]struct{}, len(raw.ExcludeStates)),
		includeAttributes:       slices.Clone(raw.IncludeAttributes),
	}
	for _, d := range raw.Domains {
		d = strings.TrimSpace(d)
		if !haSlug(d) {
			return compiledExtraCategory{}, fmt.Errorf("%s.domains: invalid domain %q", prefix, d)
		}
		cat.domains[d] = struct{}{}
	}
	for _, dc := range raw.DeviceClasses {
		if dc = strings.ToLower(strings.TrimSpace(dc)); dc != "" {
			cat.deviceClasses[dc] = struct{}{}
		}
	}
	for _, eid := range raw.Entities {
		dom, ent, ok := strings.Cut(eid, ".")
		if !ok || !haSlug(dom) || !haSlug(ent) {
			return compiledExtraCategory{}, fmt.Errorf("%s.entities: invalid entity_id %q", prefix, eid)
		}
		cat.entities[eid] = struct{}{}
	}
	for _, ec := range raw.ExcludeEntityCategories {
		if ec = strings.ToLower(strings.TrimSpace(ec)); ec != "" {
			cat.excludeEntityCategories[ec] = struct{}{}
		}
	}
	for _, st := range raw.ExcludeStates {
		if st = strings.ToLower(strings.TrimSpace(st)); st != "" {
			cat.excludeStates[st] = struct{}{}
		}
	}
	return cat, nil
}

func compileHAUIPolicy(raw *config.HAUIPolicyConfig, globalDenied map[string]struct{}) (compiledHAUIPolicy, error) {
	deniedPats, err := validateGlobList("ha_ui_policy.denied_write_patterns", raw.DeniedWritePatterns)
	if err != nil {
		return compiledHAUIPolicy{}, err
	}
	deniedDomains := make(map[string]struct{}, len(globalDenied)+len(raw.DeniedWriteDomains)+10)
	for d := range globalDenied {
		deniedDomains[d] = struct{}{}
	}
	for _, d := range [...]string{"lock", "cover", "camera", "alarm_control_panel", "hassio", "update", "script", "person", "sensor", "binary_sensor", "weather", "zone", "sun", "device_tracker"} {
		deniedDomains[d] = struct{}{}
	}
	for _, d := range raw.DeniedWriteDomains {
		d = strings.TrimSpace(d)
		if !haSlug(d) {
			return compiledHAUIPolicy{}, fmt.Errorf("ha_ui_policy.denied_write_domains: invalid domain %q", d)
		}
		deniedDomains[d] = struct{}{}
	}
	allowedServices := make(map[string][]string, len(defaultHAUIAllowedServices))
	src := defaultHAUIAllowedServices
	if len(raw.AllowedServicesByDomain) > 0 {
		src = raw.AllowedServicesByDomain
	}
	for dom, svcs := range src {
		if !haSlug(dom) {
			return compiledHAUIPolicy{}, fmt.Errorf("ha_ui_policy.allowed_services_by_domain: invalid domain %q", dom)
		}
		if _, blocked := deniedDomains[dom]; blocked {
			continue
		}
		allowedServices[dom] = slices.Clone(svcs)
	}
	return compiledHAUIPolicy{
		bypassSatelliteRoomScope: raw.BypassSatelliteRoomScope,
		allowValidEntityControl:  raw.AllowValidEntityControl,
		deniedWriteDomains:       deniedDomains,
		deniedWritePatterns:      deniedPats,
		allowedServicesByDomain:  allowedServices,
	}, nil
}

func matchAnyGlob(patterns []string, value string) bool {
	for _, pat := range patterns {
		if matched, _ := path.Match(pat, value); matched {
			return true
		}
	}
	return false
}

func (g *HAGuard) bypassesRoomScope(node domain.NodeProfile, role domain.Role) bool {
	return g.haUI.bypassSatelliteRoomScope && node.IsHAUI() && unrestrictedRole(role)
}

func (g *HAGuard) canControlValidEntity(node domain.NodeProfile, role domain.Role) bool {
	return g.haUI.allowValidEntityControl && node.IsHAUI() && unrestrictedRole(role)
}

func (g *HAGuard) hasExtraCategory(name string) bool {
	_, ok := g.extraCategories[name]
	return ok
}

func (g *HAGuard) extraCategoryNames() []string {
	if len(g.extraCategories) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(g.extraCategories))
}

func (g *HAGuard) extraCategoryDescription(name string) string {
	return g.extraCategories[name].description
}

func (g *HAGuard) extraCategoryAttributes(name string) []string {
	return g.extraCategories[name].includeAttributes
}

func (g *HAGuard) matchesExtraCategory(name string, se homebus.SnapshotEntity) bool {
	cat, ok := g.extraCategories[name]
	if !ok {
		return false
	}
	return matchesCompiledCategory(cat, se)
}

func matchesCompiledCategory(cat compiledExtraCategory, se homebus.SnapshotEntity) bool {
	if se.Disabled || se.Hidden || se.Domain == "hassio" || se.Domain == "update" {
		return false
	}
	if _, excluded := cat.excludeStates[strings.ToLower(strings.TrimSpace(se.State))]; excluded {
		return false
	}
	if se.EntityCategory != "" {
		if _, excluded := cat.excludeEntityCategories[strings.ToLower(se.EntityCategory)]; excluded {
			return false
		}
	}
	if matchAnyGlob(cat.excludePatterns, se.EntityID) {
		return false
	}
	if _, ok := cat.entities[se.EntityID]; ok {
		return true
	}
	if matchAnyGlob(cat.entityPatterns, se.EntityID) {
		return true
	}
	if _, ok := cat.domains[se.Domain]; ok {
		return true
	}
	if (se.Domain == "sensor" || se.Domain == "binary_sensor") && se.DeviceClass != "" {
		if _, ok := cat.deviceClasses[strings.ToLower(se.DeviceClass)]; ok {
			return true
		}
	}
	return false
}

func (g *HAGuard) matchesAnyExtraCategory(se homebus.SnapshotEntity) bool {
	for _, cat := range g.extraCategories {
		if matchesCompiledCategory(cat, se) {
			return true
		}
	}
	return false
}

func (g *HAGuard) isHAUIControllableOther(se homebus.SnapshotEntity) bool {
	if se.Disabled || se.Hidden || se.EntityCategory != "" {
		return false
	}
	if g.IsExposed(se.EntityID) {
		return false
	}
	if _, blocked := g.deniedEntities[se.EntityID]; blocked {
		return false
	}
	if _, blocked := g.haUI.deniedWriteDomains[se.Domain]; blocked {
		return false
	}
	if _, hasServices := g.haUI.allowedServicesByDomain[se.Domain]; !hasServices {
		return false
	}
	if matchAnyGlob(g.haUI.deniedWritePatterns, se.EntityID) {
		return false
	}
	return true
}

func (g *HAGuard) allowsExtraReadForNode(node domain.NodeProfile, role domain.Role, se homebus.SnapshotEntity) bool {
	if g.bypassesRoomScope(node, role) {
		return true
	}
	if entRule, exists := g.entityRules[se.EntityID]; exists {
		if checkNodeLocation(node, entRule.allowedRooms, entRule.allowedNodes).RuleID != "" {
			return false
		}
		if entRule.scope == "current_room_only" {
			room := nodeRoomID(node)
			if room == "" || se.AreaID == "" || se.AreaID != room {
				return false
			}
		}
	}
	if rule, exists := g.domainRules[se.Domain]; exists {
		if checkNodeLocation(node, rule.allowedRooms, rule.allowedNodes).RuleID != "" {
			return false
		}
		if rule.scope == "current_room_only" {
			room := nodeRoomID(node)
			if room == "" || se.AreaID == "" || se.AreaID != room {
				return false
			}
		}
	}
	return true
}

func (g *HAGuard) allowsHistoryRead(ctx context.Context, node domain.NodeProfile, role domain.Role, entityID string, se homebus.SnapshotEntity, known bool) bool {
	dom, ent, ok := strings.Cut(entityID, ".")
	if !ok || !haSlug(dom) || !haSlug(ent) {
		return false
	}
	if dom == "hassio" || dom == "update" {
		return false
	}
	if known && (se.Disabled || se.Hidden) {
		return false
	}
	area := areaMembership{bus: g.bus, id: nodeRoomID(node)}
	if g.IsExposed(entityID) {
		if g.bypassesRoomScope(node, role) {
			return true
		}
		return g.allowsStateRead(ctx, node, entityID, se.AreaID, &area)
	}
	if known {
		if g.matchesAnyExtraCategory(se) && g.allowsExtraReadForNode(node, role, se) {
			return true
		}
		if g.canControlValidEntity(node, role) && g.isHAUIControllableOther(se) {
			return true
		}
	} else {
		synthetic := homebus.SnapshotEntity{EntityID: entityID, Domain: dom}
		if g.matchesAnyExtraCategory(synthetic) {
			return true
		}
		if g.canControlValidEntity(node, role) && g.isHAUIControllableOther(synthetic) {
			return true
		}
	}
	return false
}

func (g *HAGuard) validateHAUIEntityLive(ctx context.Context, entityID string) GuardDecision {
	if g.bus == nil {
		return deny("deny.home_assistant_unavailable", "Home Assistant state is unavailable.")
	}
	type snapshotBus interface {
		HomeSnapshot(context.Context, time.Duration) (*homebus.HomeSnapshot, error)
	}
	if sb, ok := g.bus.(snapshotBus); ok {
		if snap, err := sb.HomeSnapshot(ctx, 15*time.Second); err == nil && snap != nil && len(snap.EntitiesByID) > 0 {
			se, found := snap.EntitiesByID[entityID]
			if !found {
				return deny("deny.entity_not_found", "Target entity does not exist in Home Assistant.")
			}
			if se.Disabled || se.Hidden {
				return deny("deny.entity_disabled_or_hidden", "Disabled or hidden entities cannot be actuated.")
			}
			if se.EntityCategory != "" {
				return deny("deny.entity_category_not_allowed", "Configuration and diagnostic entities cannot be actuated.")
			}
			return GuardDecision{}
		}
	}
	_, found, err := g.bus.GetState(ctx, entityID)
	if err != nil || !found {
		return deny("deny.entity_not_found", "Target entity does not exist in Home Assistant.")
	}
	return GuardDecision{}
}
