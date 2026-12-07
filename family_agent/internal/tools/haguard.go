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
	bus         homebus.Bus
	denied      map[string]struct{}
	domainRules map[string]domainRule
	roleRules   map[domain.Role]config.RoleOverrideConfig
	scripts     map[string]approvedScript
}

type domainRule struct {
	services        []string
	allowedEntities []string
	required        map[string]any
	bounds          map[string]numericBounds
}
type numericBounds struct{ min, max *big.Rat }

type approvedScript struct {
	service     string
	description string
	parameters  json.RawMessage
	roles       []domain.Role
	schema      *jsonschema.Schema
}

type GuardDecision struct {
	Call    homebus.ServiceCall
	Allowed bool
	RuleID  string
	Reason  string
}

func NewHAGuard(policy config.HAPolicyConfig, bus homebus.Bus) (*HAGuard, error) {
	g := &HAGuard{
		bus:         bus,
		denied:      make(map[string]struct{}, len(policy.DeniedDomains)+6),
		domainRules: make(map[string]domainRule, len(policy.DomainRules)),
		roleRules:   make(map[domain.Role]config.RoleOverrideConfig, len(policy.RoleOverrides)),
		scripts:     make(map[string]approvedScript, len(policy.ApprovedScripts)),
	}
	for _, d := range [...]string{"lock", "cover", "camera", "alarm_control_panel", "hassio", "update"} {
		g.denied[d] = struct{}{}
	}
	for _, d := range policy.DeniedDomains {
		g.denied[d] = struct{}{}
	}
	for name, rule := range policy.DomainRules {
		var required map[string]any
		if len(rule.RequiredParams) != 0 {
			raw, err := json.Marshal(rule.RequiredParams)
			if err == nil {
				err = decodeObject(raw, &required)
			}
			if err != nil {
				return nil, fmt.Errorf("domain_rules[%q].required_params: %w", name, err)
			}
			for key := range required {
				if targetDataKey(key) {
					return nil, fmt.Errorf("domain_rules[%q].required_params: %q may not set a target", name, key)
				}
			}
		}
		bounds := make(map[string]numericBounds, len(rule.ParamBounds))
		for key, bound := range rule.ParamBounds {
			min, max := jsonNumber(bound.Min), jsonNumber(bound.Max)
			if min == nil || max == nil || min.Cmp(max) > 0 {
				return nil, fmt.Errorf("domain_rules[%q].param_bounds[%q]: expected finite bounds with min <= max", name, key)
			}
			bounds[key] = numericBounds{min: min, max: max}
		}
		g.domainRules[name] = domainRule{
			services:        slices.Clone(rule.AllowedServices),
			allowedEntities: slices.Clone(rule.AllowedEntities),
			required:        required,
			bounds:          bounds,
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
		raw, err := script.ParametersJSON()
		if err != nil {
			return nil, fmt.Errorf("approved_scripts[%q].parameters: %w", name, err)
		}
		schema, err := compileScriptSchema(raw)
		if err != nil {
			return nil, fmt.Errorf("approved_scripts[%q].parameters: %w", name, err)
		}
		d, service, ok := strings.Cut(script.HAService, ".")
		if !ok || d != "script" || !haSlug(service) || slices.Contains([]string{"turn_on", "turn_off", "toggle", "reload"}, service) {
			return nil, fmt.Errorf("approved_scripts[%q].ha_service: expected a named script service, got %q", name, script.HAService)
		}
		g.scripts[name] = approvedScript{
			service: service, description: script.Description, parameters: raw,
			roles: slices.Clone(script.AllowedRoles), schema: schema,
		}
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
	return !ok || !haSlug(d) || !haSlug(entity) || g.deniesDomain(d)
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

func (g *HAGuard) hasServiceCalls(role domain.Role) bool {
	override := g.roleRules[role]
	if !hasActuationRooms(role, override) {
		return false
	}
	inherit := unrestrictedRole(role)
	for d, rule := range g.domainRules {
		if d == "script" || g.deniesDomain(d) {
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
	rule, exists := g.domainRules[req.Domain]
	if !exists || req.Domain == "script" || !slices.Contains(rule.services, req.Service) {
		return deny("deny.domain_or_service_not_allowed", "This Home Assistant service is not allowed.")
	}
	role := speaker.Policy.ToolRole
	override, decision := g.roomRole(node, role)
	if decision.RuleID != "" {
		return decision
	}
	if !serviceAllowed(override.AllowedServices, unrestrictedRole(role), req.Domain, req.Service) {
		return deny("deny.role_service_not_allowed", "This role cannot use that Home Assistant service.")
	}
	area := areaMembership{bus: g.bus, id: node.HAAreaID}
	for _, id := range req.EntityIDs {
		d, name, ok := strings.Cut(id, ".")
		if !ok || d != req.Domain || !haSlug(name) {
			return deny("deny.entity_not_exposed", "A target entity is not valid for that service domain.")
		}
		if rule.allowedEntities != nil && !slices.Contains(rule.allowedEntities, id) {
			return deny("deny.entity_not_allowlisted", "A target entity is outside the explicit domain allowlist.")
		}
		if g.bus == nil {
			return deny("deny.entity_not_exposed", "A target entity is not confirmed exposed to Assist.")
		}
		exposed, err := g.bus.IsExposed(ctx, id)
		if err != nil || !exposed {
			return deny("deny.entity_not_exposed", "A target entity is not confirmed exposed to Assist.")
		}
		if override.Scope == "current_room_only" && !area.contains(ctx, id) {
			return deny("deny.outside_current_room", "A target entity is not confirmed to be in the current room.")
		}
	}
	copied := false
	for name, required := range rule.required {
		if value, exists := req.Data[name]; exists {
			if !equalJSONValue(value, required) {
				return deny("deny.required_param_mismatch", fmt.Sprintf("Parameter %q must match the guard policy.", name))
			}
			continue
		}
		if !copied {
			if req.Data == nil {
				req.Data = make(map[string]any, len(rule.required))
			} else {
				req.Data = maps.Clone(req.Data)
			}
			copied = true
		}
		req.Data[name] = copyJSONValue(required)
	}
	for name, bounds := range rule.bounds {
		if value, exists := req.Data[name]; exists {
			n := jsonNumber(value)
			if n == nil || n.Cmp(bounds.min) < 0 || n.Cmp(bounds.max) > 0 {
				return deny("deny.param_out_of_bounds", fmt.Sprintf("Parameter %q is outside the guard policy bounds.", name))
			}
		}
	}
	return allow("allow.service_call", req)
}

func (g *HAGuard) availableScripts(role domain.Role) []string {
	if g.deniesDomain("script") {
		return nil
	}
	override := g.roleRules[role]
	if override.Scope == "current_room_only" || !hasActuationRooms(role, override) {
		return nil
	}
	var names []string
	for name, script := range g.scripts {
		if slices.Contains(script.roles, role) && serviceAllowed(override.AllowedServices, true, "script", script.service) {
			names = append(names, name)
		}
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
	var args map[string]any
	if err := decodeObject(rawArgs, &args); err != nil {
		return deny("deny.script_schema_invalid", "Script arguments must be a valid JSON object.")
	}
	if err := script.schema.Validate(args); err != nil {
		return deny("deny.script_schema_invalid", fmt.Sprintf("Script arguments do not match its approved schema: %v", err))
	}
	return allow("allow.approved_script", homebus.ServiceCall{Domain: "script", Service: script.service, Data: args})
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
