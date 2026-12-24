package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// HAGuard evaluates actuation without executing it. The registry persists its
// decision before sending an authorized call to Home Assistant.
type HAGuard struct {
	bus             homebus.Bus
	denied          map[string]struct{}
	deniedEntities  map[string]struct{}
	exposedDomains  map[string]struct{}
	exposedEntities map[string]struct{}
	domainRules     map[string]domainRule
	entityRules     map[string]entityRule
	roleRules       map[domain.Role]config.RoleOverrideConfig
	scripts         map[string]approvedScript
	extraCategories map[string]compiledExtraCategory
	haUI            compiledHAUIPolicy
}

type domainRule struct {
	services        []string
	allowedEntities []string
	scope           string
	allowedRooms    []string
	allowedNodes    []string
	required        map[string]any
	bounds          map[string]numericBounds
}

type entityRule struct {
	services     []string
	scope        string
	allowedRooms []string
	allowedNodes []string
	required     map[string]any
	bounds       map[string]numericBounds
}

type numericBounds struct{ min, max *big.Rat }

type approvedScript struct {
	service        string
	description    string
	returnResponse bool
	parameters     json.RawMessage
	roles          []domain.Role
	allowedRooms   []string
	allowedNodes   []string
	schema         *jsonschema.Schema
}

type GuardDecision struct {
	Call           homebus.ServiceCall
	ReturnResponse bool
	Allowed        bool
	RuleID         string
	Reason         string
}

func parseRequiredParams(prefix string, rawParams map[string]any) (map[string]any, error) {
	if len(rawParams) == 0 {
		return nil, nil
	}
	var required map[string]any
	raw, err := json.Marshal(rawParams)
	if err == nil {
		err = decodeObject(raw, &required)
	}
	if err != nil {
		return nil, fmt.Errorf("%s.required_params: %w", prefix, err)
	}
	for key := range required {
		if targetDataKey(key) {
			return nil, fmt.Errorf("%s.required_params: %q may not set a target", prefix, key)
		}
	}
	return required, nil
}

func parseParamBounds(prefix string, rawBounds map[string]config.ParamBoundsConfig) (map[string]numericBounds, error) {
	bounds := make(map[string]numericBounds, len(rawBounds))
	for key, bound := range rawBounds {
		min, max := jsonNumber(bound.Min), jsonNumber(bound.Max)
		if min == nil || max == nil || min.Cmp(max) > 0 {
			return nil, fmt.Errorf("%s.param_bounds[%q]: expected finite bounds with min <= max", prefix, key)
		}
		bounds[key] = numericBounds{min: min, max: max}
	}
	return bounds, nil
}

func cloneLocationList(field string, values []string) ([]string, error) {
	if values == nil {
		return nil, nil
	}
	out := make([]string, len(values))
	for i, v := range values {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return nil, fmt.Errorf("%s: entries must not be empty", field)
		}
		out[i] = trimmed
	}
	return out, nil
}

func NewHAGuard(policy config.HAPolicyConfig, bus homebus.Bus) (*HAGuard, error) {
	g := &HAGuard{
		bus:             bus,
		denied:          make(map[string]struct{}, len(policy.DeniedDomains)+6),
		deniedEntities:  make(map[string]struct{}, len(policy.DeniedEntities)),
		exposedDomains:  make(map[string]struct{}, len(policy.ExposedDomains)),
		exposedEntities: make(map[string]struct{}, len(policy.ExposedEntities)),
		domainRules:     make(map[string]domainRule, len(policy.DomainRules)),
		entityRules:     make(map[string]entityRule, len(policy.EntityRules)),
		roleRules:       make(map[domain.Role]config.RoleOverrideConfig, len(policy.RoleOverrides)),
		scripts:         make(map[string]approvedScript, len(policy.ApprovedScripts)),
		extraCategories: make(map[string]compiledExtraCategory, len(policy.ExtraCategories)),
	}
	for _, d := range [...]string{"lock", "cover", "camera", "alarm_control_panel", "hassio", "update"} {
		g.denied[d] = struct{}{}
	}
	for _, d := range policy.DeniedDomains {
		g.denied[d] = struct{}{}
	}
	for _, entityID := range policy.DeniedEntities {
		dom, ent, ok := strings.Cut(entityID, ".")
		if !ok || !haSlug(dom) || !haSlug(ent) {
			return nil, fmt.Errorf("denied_entities: expected a valid domain.entity identifier, got %q", entityID)
		}
		g.deniedEntities[entityID] = struct{}{}
	}
	for _, dom := range policy.ExposedDomains {
		if !haSlug(dom) {
			return nil, fmt.Errorf("exposed_domains: invalid domain %q", dom)
		}
		if g.deniesDomain(dom) {
			return nil, fmt.Errorf("exposed_domains: domain %q is denied", dom)
		}
		g.exposedDomains[dom] = struct{}{}
	}
	for _, entityID := range policy.ExposedEntities {
		dom, ent, ok := strings.Cut(entityID, ".")
		if !ok || !haSlug(dom) || !haSlug(ent) {
			return nil, fmt.Errorf("exposed_entities: expected a valid domain.entity identifier, got %q", entityID)
		}
		if g.deniesDomain(dom) {
			return nil, fmt.Errorf("exposed_entities: entity %q belongs to denied domain %q", entityID, dom)
		}
		g.exposedEntities[entityID] = struct{}{}
	}
	for name, rule := range policy.DomainRules {
		prefix := fmt.Sprintf("domain_rules[%q]", name)
		if rule.Scope != "" && rule.Scope != "current_room_only" {
			return nil, fmt.Errorf("%s.scope: unknown scope %q", prefix, rule.Scope)
		}
		allowedRooms, err := cloneLocationList(prefix+".allowed_rooms", rule.AllowedRooms)
		if err != nil {
			return nil, err
		}
		allowedNodes, err := cloneLocationList(prefix+".allowed_nodes", rule.AllowedNodes)
		if err != nil {
			return nil, err
		}
		required, err := parseRequiredParams(prefix, rule.RequiredParams)
		if err != nil {
			return nil, err
		}
		bounds, err := parseParamBounds(prefix, rule.ParamBounds)
		if err != nil {
			return nil, err
		}
		g.domainRules[name] = domainRule{
			services:        slices.Clone(rule.AllowedServices),
			allowedEntities: slices.Clone(rule.AllowedEntities),
			scope:           rule.Scope,
			allowedRooms:    allowedRooms,
			allowedNodes:    allowedNodes,
			required:        required,
			bounds:          bounds,
		}
	}
	for entityID, rule := range policy.EntityRules {
		prefix := fmt.Sprintf("entity_rules[%q]", entityID)
		dom, ent, ok := strings.Cut(entityID, ".")
		if !ok || !haSlug(dom) || !haSlug(ent) {
			return nil, fmt.Errorf("%s: expected a valid domain.entity identifier", prefix)
		}
		if g.deniesDomain(dom) {
			return nil, fmt.Errorf("%s: domain %q is denied", prefix, dom)
		}
		domRule, exists := g.domainRules[dom]
		if !exists {
			return nil, fmt.Errorf("%s: domain %q is not configured in domain_rules", prefix, dom)
		}
		if domRule.allowedEntities != nil && !slices.Contains(domRule.allowedEntities, entityID) {
			return nil, fmt.Errorf("%s: entity is not listed in domain_rules[%q].allowed_entities", prefix, dom)
		}
		if rule.Scope != "" && rule.Scope != "current_room_only" {
			return nil, fmt.Errorf("%s.scope: unknown scope %q", prefix, rule.Scope)
		}
		for _, svc := range rule.AllowedServices {
			if !slices.Contains(domRule.services, svc) {
				return nil, fmt.Errorf("%s.allowed_services: service %q is not allowed by domain_rules[%q]", prefix, svc, dom)
			}
		}
		allowedRooms, err := cloneLocationList(prefix+".allowed_rooms", rule.AllowedRooms)
		if err != nil {
			return nil, err
		}
		allowedNodes, err := cloneLocationList(prefix+".allowed_nodes", rule.AllowedNodes)
		if err != nil {
			return nil, err
		}
		required, err := parseRequiredParams(prefix, rule.RequiredParams)
		if err != nil {
			return nil, err
		}
		for key, val := range required {
			if domVal, conflict := domRule.required[key]; conflict && !equalJSONValue(val, domVal) {
				return nil, fmt.Errorf("%s.required_params[%q]: conflicts with domain_rules[%q].required_params", prefix, key, dom)
			}
		}
		bounds, err := parseParamBounds(prefix, rule.ParamBounds)
		if err != nil {
			return nil, err
		}
		g.entityRules[entityID] = entityRule{
			services:     slices.Clone(rule.AllowedServices),
			scope:        rule.Scope,
			allowedRooms: allowedRooms,
			allowedNodes: allowedNodes,
			required:     required,
			bounds:       bounds,
		}
	}
	for role, override := range policy.RoleOverrides {
		if override.Scope != "" && override.Scope != "current_room_only" {
			return nil, fmt.Errorf("role_overrides[%q].scope: unknown scope %q", role, override.Scope)
		}
		override.AllowedRoomPrivacy = slices.Clone(override.AllowedRoomPrivacy)
		override.AllowedServices = maps.Clone(override.AllowedServices)
		for d, services := range override.AllowedServices {
			override.AllowedServices[d] = slices.Clone(services)
		}
		g.roleRules[role] = override
	}
	for name, script := range policy.ApprovedScripts {
		prefix := fmt.Sprintf("approved_scripts[%q]", name)
		raw, err := script.ParametersJSON()
		if err != nil {
			return nil, fmt.Errorf("%s.parameters: %w", prefix, err)
		}
		schema, err := compileScriptSchema(raw)
		if err != nil {
			return nil, fmt.Errorf("%s.parameters: %w", prefix, err)
		}
		d, service, ok := strings.Cut(script.HAService, ".")
		if !ok || d != "script" || !haSlug(service) || slices.Contains([]string{"turn_on", "turn_off", "toggle", "reload"}, service) {
			return nil, fmt.Errorf("%s.ha_service: expected a named script service, got %q", prefix, script.HAService)
		}
		allowedRooms, err := cloneLocationList(prefix+".allowed_rooms", script.AllowedRooms)
		if err != nil {
			return nil, err
		}
		allowedNodes, err := cloneLocationList(prefix+".allowed_nodes", script.AllowedNodes)
		if err != nil {
			return nil, err
		}
		g.scripts[name] = approvedScript{
			service: service, description: script.Description, returnResponse: script.ReturnResponse,
			parameters: raw, roles: slices.Clone(script.AllowedRoles), allowedRooms: allowedRooms,
			allowedNodes: allowedNodes, schema: schema,
		}

	}
	for name, rawCat := range policy.ExtraCategories {
		if !haSlug(name) || name == extraCategoryControllableOther {
			return nil, fmt.Errorf("extra_categories[%q]: invalid or reserved category name", name)
		}
		compiled, err := compileExtraCategory(name, rawCat)
		if err != nil {
			return nil, err
		}
		g.extraCategories[name] = compiled
	}
	if policy.HAUIPolicy != nil {
		compiled, err := compileHAUIPolicy(policy.HAUIPolicy, g.denied)
		if err != nil {
			return nil, err
		}
		g.haUI = compiled
	}
	return g, nil
}

func compileScriptSchema(raw json.RawMessage) (*jsonschema.Schema, error) {
	var doc map[string]any
	if err := decodeObject(raw, &doc); err != nil {
		return nil, err
	}
	_, propertiesOK := doc["properties"].(map[string]any)
	_, requiredOK := doc["required"].([]any)
	additional, additionalOK := doc["additionalProperties"].(bool)
	if doc["type"] != "object" || !propertiesOK || !requiredOK || !additionalOK || additional {
		return nil, errors.New(`expected type "object", a properties object, a required array, and additionalProperties: false`)
	}
	compiler := jsonschema.NewCompiler()
	compiler.UseLoader(noExternalSchemas{})
	const resource = "https://example.invalid/ha-approved-script.json"
	if err := compiler.AddResource(resource, doc); err != nil {
		return nil, err
	}
	return compiler.Compile(resource)
}

type noExternalSchemas struct{}

func (noExternalSchemas) Load(url string) (any, error) {
	return nil, fmt.Errorf("external schema %q is not allowed", url)
}

func (g *HAGuard) DeniedDomains() []string {
	return slices.Sorted(maps.Keys(g.denied))
}

func (g *HAGuard) deniesDomain(name string) bool {
	_, denied := g.denied[name]
	return denied
}

func (g *HAGuard) deniesEntity(entityID string) bool {
	d, entity, ok := strings.Cut(entityID, ".")
	if !ok || !haSlug(d) || !haSlug(entity) || g.deniesDomain(d) {
		return true
	}
	_, denied := g.deniedEntities[entityID]
	return denied
}

// IsExposed reports whether entityID is exposed by the declarative ha-policy.yaml.
// Evaluation is fail-closed: denied domains and denied_entities always return false.
func (g *HAGuard) IsExposed(entityID string) bool {
	if g.deniesEntity(entityID) {
		return false
	}
	if _, ok := g.exposedEntities[entityID]; ok {
		return true
	}
	dom, _, _ := strings.Cut(entityID, ".")
	if _, ok := g.exposedDomains[dom]; ok {
		return true
	}
	if rule, exists := g.domainRules[dom]; exists && rule.allowedEntities != nil && slices.Contains(rule.allowedEntities, entityID) {
		return true
	}
	return false
}

func deny(ruleID, reason string) GuardDecision {
	return GuardDecision{RuleID: ruleID, Reason: reason}
}

func allow(ruleID string, call homebus.ServiceCall) GuardDecision {
	return GuardDecision{Allowed: true, RuleID: ruleID, Call: call}
}

func haSlug(value string) bool {
	if value == "" {
		return false
	}
	for i := range len(value) {
		c := value[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

func targetDataKey(key string) bool {
	switch key {
	case "entity_id", "area_id", "device_id", "floor_id", "label_id", "target":
		return true
	}
	return false
}

func unrestrictedRole(role domain.Role) bool {
	return role == domain.RoleAdult || role == domain.RoleSenior
}

func (g *HAGuard) roomRole(node domain.NodeProfile, role domain.Role) (config.RoleOverrideConfig, GuardDecision) {
	if !role.Valid() {
		return config.RoleOverrideConfig{}, deny("deny.invalid_role", "Tool role is not recognized.")
	}
	override, exists := g.roleRules[role]
	restricted := !unrestrictedRole(role)
	if restricted && !exists {
		return override, deny("deny.restricted_role_missing_override", "This role has no Home Assistant actuation permissions.")
	}
	if (restricted || override.AllowedRoomPrivacy != nil) && !slices.Contains(override.AllowedRoomPrivacy, node.PrivacyLevel) {
		return override, deny("deny.room_privacy_mismatch", "This role cannot actuate Home Assistant from this room.")
	}
	return override, GuardDecision{}
}

func hasActuationRooms(role domain.Role, override config.RoleOverrideConfig) bool {
	return role.Valid() && (len(override.AllowedRoomPrivacy) != 0 || (unrestrictedRole(role) && override.AllowedRoomPrivacy == nil))
}

func serviceAllowed(services map[string][]string, inherit bool, domain, service string) bool {
	return (inherit && services == nil) || slices.Contains(services[domain], service)
}

func nodeRoomID(node domain.NodeProfile) string {
	if id := strings.TrimSpace(node.HAAreaID); id != "" {
		return id
	}
	return strings.TrimSpace(node.RoomID)
}

func checkNodeLocation(node domain.NodeProfile, allowedRooms, allowedNodes []string) GuardDecision {
	if allowedRooms != nil {
		room := nodeRoomID(node)
		if room == "" || !slices.Contains(allowedRooms, room) {
			return deny("deny.room_not_allowed", "This Home Assistant target cannot be actuated from the current room.")
		}
	}
	if allowedNodes != nil {
		nodeID := strings.TrimSpace(node.NodeID)
		if nodeID == "" || !slices.Contains(allowedNodes, nodeID) {
			return deny("deny.node_not_allowed", "This Home Assistant target cannot be actuated from this node.")
		}
	}
	return GuardDecision{}
}

func (g *HAGuard) hasServiceCalls(node domain.NodeProfile, role domain.Role) bool {
	override := g.roleRules[role]
	if !hasActuationRooms(role, override) {
		return false
	}
	if node.PrivacyLevel != "" {
		if _, dec := g.roomRole(node, role); dec.RuleID != "" {
			return false
		}
	}
	if g.canControlValidEntity(node, role) && len(g.haUI.allowedServicesByDomain) > 0 {
		return true
	}
	bypass := g.bypassesRoomScope(node, role)
	inherit := unrestrictedRole(role)
	for d, rule := range g.domainRules {
		if d == "script" || g.deniesDomain(d) {
			continue
		}
		if !bypass && checkNodeLocation(node, rule.allowedRooms, rule.allowedNodes).RuleID != "" {
			continue
		}
		for _, service := range rule.services {
			if serviceAllowed(override.AllowedServices, inherit, d, service) {
				return true
			}
		}
	}
	return false
}

// AllowsSnapshotEntity reports whether a policy-exposed controllable entity should be
// visible to the given node in HomeSnapshot prompt assembly.
func (g *HAGuard) AllowsSnapshotEntity(node domain.NodeProfile, entityID, entityAreaID string) bool {
	return g.AllowsSnapshotEntityForRole(node, "", entityID, entityAreaID)
}

// AllowsSnapshotEntityForRole evaluates HomeSnapshot visibility taking the speaker's
// resolved role into account (so authenticated adult HA UI sessions can see room-scoped devices).
func (g *HAGuard) AllowsSnapshotEntityForRole(node domain.NodeProfile, role domain.Role, entityID, entityAreaID string) bool {
	if !g.IsExposed(entityID) {
		return false
	}
	bypass := g.bypassesRoomScope(node, role)
	dom, _, _ := strings.Cut(entityID, ".")
	room := nodeRoomID(node)
	if rule, exists := g.domainRules[dom]; exists {
		if rule.allowedEntities != nil && !slices.Contains(rule.allowedEntities, entityID) {
			return false
		}
		if !bypass && checkNodeLocation(node, rule.allowedRooms, rule.allowedNodes).RuleID != "" {
			return false
		}
		if !bypass && rule.scope == "current_room_only" && (room == "" || entityAreaID == "" || entityAreaID != room) {
			return false
		}
	}
	if entRule, exists := g.entityRules[entityID]; exists {
		if !bypass && checkNodeLocation(node, entRule.allowedRooms, entRule.allowedNodes).RuleID != "" {
			return false
		}
		if !bypass && entRule.scope == "current_room_only" && (room == "" || entityAreaID == "" || entityAreaID != room) {
			return false
		}
	}
	return true
}

func (g *HAGuard) allowsStateRead(ctx context.Context, node domain.NodeProfile, entityID, entityAreaID string, area *areaMembership) bool {
	if g.deniesEntity(entityID) {
		return false
	}
	dom, _, _ := strings.Cut(entityID, ".")
	requireCurrentRoom := false
	if rule, exists := g.domainRules[dom]; exists {
		if checkNodeLocation(node, rule.allowedRooms, rule.allowedNodes).RuleID != "" {
			return false
		}
		if rule.scope == "current_room_only" {
			requireCurrentRoom = true
		}
	}
	if entRule, exists := g.entityRules[entityID]; exists {
		if checkNodeLocation(node, entRule.allowedRooms, entRule.allowedNodes).RuleID != "" {
			return false
		}
		if entRule.scope == "current_room_only" {
			requireCurrentRoom = true
		}
	}
	if !requireCurrentRoom {
		return true
	}
	room := nodeRoomID(node)
	if room == "" {
		return false
	}
	if entityAreaID != "" {
		return entityAreaID == room
	}
	return area != nil && area.contains(ctx, entityID)
}

type areaMembership struct {
	bus      homebus.Bus
	id       string
	resolved bool
	states   []homebus.EntityState
}

func (a *areaMembership) contains(ctx context.Context, entityID string) bool {
	if a.id == "" {
		return false
	}
	state, found, err := a.bus.GetState(ctx, entityID)
	if err != nil || !found {
		return false
	}
	if state.AreaID != "" {
		return state.AreaID == a.id
	}
	// HA Core's state endpoint may omit areas. The bus can resolve membership
	// against the registries; only a positively identified match may pass.
	if !a.resolved {
		a.resolved = true
		if states, err := a.bus.EntitiesInArea(ctx, a.id); err == nil {
			a.states = states
		}
	}
	return slices.ContainsFunc(a.states, func(state homebus.EntityState) bool {
		return state.EntityID == entityID && state.AreaID == a.id
	})
}

func (g *HAGuard) EvaluateServiceCall(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, req homebus.ServiceCall) GuardDecision {
	if !haSlug(req.Domain) || !haSlug(req.Service) || len(req.EntityIDs) == 0 {
		return deny("deny.invalid_structure", "A service domain, name, and explicit entity targets are required.")
	}
	for _, id := range req.EntityIDs {
		if strings.EqualFold(strings.TrimSpace(id), "all") || strings.ContainsAny(id, "*?[]") {
			return deny("deny.wildcard_target", "Wildcard entity targets are not allowed.")
		}
		if strings.TrimSpace(id) == "" {
			return deny("deny.invalid_structure", "Entity targets must not be empty.")
		}
	}
	// Only the vetted EntityIDs may supply targets; HA also recognizes floor and label selectors.
	for key := range req.Data {
		if targetDataKey(key) {
			return deny("deny.raw_area_or_device_target", "Service data cannot contain raw Home Assistant target selectors.")
		}
	}
	if g.deniesDomain(req.Domain) {
		return deny("deny.global_denied_domain", "This Home Assistant domain is blocked.")
	}
	if req.Domain == "script" {
		return deny("deny.domain_or_service_not_allowed", "This Home Assistant service is not allowed.")
	}
	role := speaker.Policy.ToolRole
	override, decision := g.roomRole(node, role)
	if decision.RuleID != "" {
		return decision
	}

	bypassRoom := g.bypassesRoomScope(node, role)
	canValidUI := g.canControlValidEntity(node, role)
	rule, hasDomainRule := g.domainRules[req.Domain]

	// Determine whether the entire call falls within standard satellite domain_rules + exposed entities,
	// or uses the expanded authenticated HA UI valid-entity path.
	usedHAUIValidPath := false
	standardDomainServiceOK := hasDomainRule && slices.Contains(rule.services, req.Service)
	if standardDomainServiceOK {
		if !serviceAllowed(override.AllowedServices, unrestrictedRole(role), req.Domain, req.Service) {
			return deny("deny.role_service_not_allowed", "This role cannot use that Home Assistant service.")
		}
		if !bypassRoom {
			if dec := checkNodeLocation(node, rule.allowedRooms, rule.allowedNodes); dec.RuleID != "" {
				return dec
			}
		}
	} else {
		if !canValidUI {
			return deny("deny.domain_or_service_not_allowed", "This Home Assistant service is not allowed.")
		}
		if _, blocked := g.haUI.deniedWriteDomains[req.Domain]; blocked {
			return deny("deny.ha_ui_denied_domain", "This Home Assistant domain cannot be actuated.")
		}
		if !slices.Contains(g.haUI.allowedServicesByDomain[req.Domain], req.Service) {
			return deny("deny.domain_or_service_not_allowed", "This Home Assistant service is not allowed.")
		}
		usedHAUIValidPath = true
	}

	area := areaMembership{bus: g.bus, id: nodeRoomID(node)}
	for _, id := range req.EntityIDs {
		d, name, ok := strings.Cut(id, ".")
		if !ok || d != req.Domain || !haSlug(name) {
			return deny("deny.entity_not_exposed", "A target entity is not valid for that service domain.")
		}
		if g.deniesEntity(id) {
			return deny("deny.entity_not_exposed", "A target entity is blocked by the guard policy.")
		}

		inStandardAllowlist := standardDomainServiceOK && g.IsExposed(id) && (rule.allowedEntities == nil || slices.Contains(rule.allowedEntities, id))
		if inStandardAllowlist {
			entRule, hasEntRule := g.entityRules[id]
			if hasEntRule {
				if entRule.services != nil && !slices.Contains(entRule.services, req.Service) {
					return deny("deny.entity_service_not_allowed", "This service is not allowed for the target entity.")
				}
				if !bypassRoom {
					if dec := checkNodeLocation(node, entRule.allowedRooms, entRule.allowedNodes); dec.RuleID != "" {
						return dec
					}
				}
			}
			requireCurrentRoom := override.Scope == "current_room_only" || (!bypassRoom && (rule.scope == "current_room_only" || (hasEntRule && entRule.scope == "current_room_only")))
			if requireCurrentRoom && !area.contains(ctx, id) {
				return deny("deny.outside_current_room", "A target entity is not confirmed to be in the current room.")
			}
			continue
		}

		if !canValidUI {
			if rule.allowedEntities != nil && !slices.Contains(rule.allowedEntities, id) {
				return deny("deny.entity_not_allowlisted", "A target entity is outside the explicit domain allowlist.")
			}
			return deny("deny.entity_not_exposed", "A target entity is not exposed by the guard policy.")
		}
		if _, blocked := g.haUI.deniedWriteDomains[req.Domain]; blocked {
			return deny("deny.ha_ui_denied_domain", "This Home Assistant domain cannot be actuated.")
		}
		if !slices.Contains(g.haUI.allowedServicesByDomain[req.Domain], req.Service) {
			return deny("deny.domain_or_service_not_allowed", "This Home Assistant service is not allowed.")
		}
		if matchAnyGlob(g.haUI.deniedWritePatterns, id) {
			return deny("deny.ha_ui_denied_pattern", "This Home Assistant entity is protected from actuation.")
		}
		if dec := g.validateHAUIEntityLive(ctx, id); dec.RuleID != "" {
			return dec
		}
		usedHAUIValidPath = true
	}
	copied := false
	applyRequired := func(requiredMap map[string]any) GuardDecision {
		for name, required := range requiredMap {
			if value, exists := req.Data[name]; exists {
				if !equalJSONValue(value, required) {
					return deny("deny.required_param_mismatch", fmt.Sprintf("Parameter %q must match the guard policy.", name))
				}
				continue
			}
			if !copied {
				if req.Data == nil {
					req.Data = make(map[string]any, len(requiredMap))
				} else {
					req.Data = maps.Clone(req.Data)
				}
				copied = true
			}
			req.Data[name] = copyJSONValue(required)
		}
		return GuardDecision{}
	}
	checkBounds := func(boundsMap map[string]numericBounds) GuardDecision {
		for name, bounds := range boundsMap {
			if value, exists := req.Data[name]; exists {
				n := jsonNumber(value)
				if n == nil || n.Cmp(bounds.min) < 0 || n.Cmp(bounds.max) > 0 {
					return deny("deny.param_out_of_bounds", fmt.Sprintf("Parameter %q is outside the guard policy bounds.", name))
				}
			}
		}
		return GuardDecision{}
	}
	if dec := applyRequired(rule.required); dec.RuleID != "" {
		return dec
	}
	if dec := checkBounds(rule.bounds); dec.RuleID != "" {
		return dec
	}
	for _, id := range req.EntityIDs {
		if entRule, ok := g.entityRules[id]; ok {
			if dec := applyRequired(entRule.required); dec.RuleID != "" {
				return dec
			}
			if dec := checkBounds(entRule.bounds); dec.RuleID != "" {
				return dec
			}
		}
	}
	if usedHAUIValidPath {
		return allow("allow.ha_ui_valid_entity", req)
	}
	return allow("allow.service_call", req)
}

func (g *HAGuard) availableScripts(node domain.NodeProfile, role domain.Role) []string {
	if g.deniesDomain("script") {
		return nil
	}
	override := g.roleRules[role]
	if override.Scope == "current_room_only" || !hasActuationRooms(role, override) {
		return nil
	}
	if node.PrivacyLevel != "" {
		if _, dec := g.roomRole(node, role); dec.RuleID != "" {
			return nil
		}
	}
	bypass := g.bypassesRoomScope(node, role)
	var names []string
	for name, script := range g.scripts {
		if !slices.Contains(script.roles, role) || !serviceAllowed(override.AllowedServices, true, "script", script.service) {
			continue
		}
		if !bypass && checkNodeLocation(node, script.allowedRooms, script.allowedNodes).RuleID != "" {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (g *HAGuard) EvaluateApprovedScript(_ context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, scriptName string, rawArgs json.RawMessage) GuardDecision {
	script, exists := g.scripts[scriptName]
	if !exists {
		return deny("deny.script_not_approved", "This Home Assistant script is not approved.")
	}
	role := speaker.Policy.ToolRole
	if !role.Valid() || !slices.Contains(script.roles, role) {
		return deny("deny.script_role_denied", "This role cannot use that Home Assistant script.")
	}
	if g.deniesDomain("script") {
		return deny("deny.global_denied_domain", "This Home Assistant domain is blocked.")
	}
	override, decision := g.roomRole(node, role)
	if decision.RuleID != "" {
		return decision
	}
	if !serviceAllowed(override.AllowedServices, true, "script", script.service) {
		return deny("deny.role_service_not_allowed", "This role cannot use that Home Assistant script.")
	}
	// An opaque script has no entity target whose room the guard can verify.
	if override.Scope == "current_room_only" {
		return deny("deny.outside_current_room", "The script's targets cannot be confirmed to be in the current room.")
	}
	if !g.bypassesRoomScope(node, role) {
		if dec := checkNodeLocation(node, script.allowedRooms, script.allowedNodes); dec.RuleID != "" {
			return dec
		}
	}
	var args map[string]any
	if err := decodeObject(rawArgs, &args); err != nil {
		return deny("deny.script_schema_invalid", "Script arguments must be a valid JSON object.")
	}
	if err := script.schema.Validate(args); err != nil {
		return deny("deny.script_schema_invalid", fmt.Sprintf("Script arguments do not match its approved schema: %v", err))
	}
	decision = allow("allow.approved_script", homebus.ServiceCall{Domain: "script", Service: script.service, Data: args})
	decision.ReturnResponse = script.returnResponse
	return decision
}

func decodeObject(raw json.RawMessage, dst any) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return errors.New("expected a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw[dec.InputOffset():])) != 0 {
		return errors.New("unexpected data after JSON object")
	}
	return nil
}

func jsonNumber(value any) *big.Rat {
	var text string
	if n, ok := value.(json.Number); ok {
		if !json.Valid([]byte(n)) {
			return nil
		}
		text = string(n)
	} else {
		v := reflect.ValueOf(value)
		switch v.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return new(big.Rat).SetInt64(v.Int())
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return new(big.Rat).SetUint64(v.Uint())
		case reflect.Float32, reflect.Float64:
			f := v.Float()
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return nil
			}
			text = strconv.FormatFloat(f, 'g', -1, v.Type().Bits())
		default:
			return nil
		}
	}
	n, _ := new(big.Rat).SetString(text)
	return n
}

func equalJSONValue(actual, expected any) bool {
	switch want := expected.(type) {
	case json.Number:
		got, expected := jsonNumber(actual), jsonNumber(want)
		return got != nil && expected != nil && got.Cmp(expected) == 0
	case map[string]any:
		got, ok := actual.(map[string]any)
		if !ok || len(got) != len(want) {
			return false
		}
		for key, value := range want {
			if v, exists := got[key]; !exists || !equalJSONValue(v, value) {
				return false
			}
		}
		return true
	case []any:
		got, ok := actual.([]any)
		return ok && slices.EqualFunc(got, want, equalJSONValue)
	default:
		return reflect.DeepEqual(actual, expected)
	}
}

func copyJSONValue(value any) any {
	switch value := value.(type) {
	case map[string]any:
		result := make(map[string]any, len(value))
		for key, item := range value {
			result[key] = copyJSONValue(item)
		}
		return result
	case []any:
		result := make([]any, len(value))
		for i, item := range value {
			result[i] = copyJSONValue(item)
		}
		return result
	default:
		return value
	}
}
