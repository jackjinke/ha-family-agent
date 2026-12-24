package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/memory"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/scheduler"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
	"slices"
	"strings"
	"sync"
	"time"
)

type privateTurnFloorKey struct{}

// WithPrivateTurnFloor marks a turn whose memory saves must remain private.
func WithPrivateTurnFloor(ctx context.Context) context.Context {
	return context.WithValue(ctx, privateTurnFloorKey{}, true)
}

// HasPrivateTurnFloor reports whether the turn requires private memory saves.
func HasPrivateTurnFloor(ctx context.Context) bool {
	private, _ := ctx.Value(privateTurnFloorKey{}).(bool)
	return private
}

const (
	toolGetState       = "ha_get_state"
	toolQueryExtra     = "ha_query_extra"
	toolGetHistory     = "ha_get_history"
	toolCallService    = "ha_call_service"
	toolRunScript      = "ha_run_approved_script"
	toolMemorySave     = "memory_save"
	toolMemoryForget   = "memory_forget"
	toolScheduleCreate = "schedule_create"
	toolScheduleList   = "schedule_list"
	toolScheduleCancel = "schedule_cancel"
	toolAnnounceNow    = "announce_now"
)

var builtinDefs = [...]ToolDef{
	builtinDef(toolGetState, "Read detailed live attributes of ONE specific entity_id. NEVER call before ha_call_service or for routine status checks — core controllable devices and room sensors are already 100% complete in your context.", "checking_device", LatencyNormal, `[]`, `{
		"entity_id":{"type":"string"}, "area_id":{"type":"string"}
	}`),
	builtinDef(toolQueryExtra, "Query read-only household info intentionally omitted from context. NEVER call for lights, climate, fans/purifiers, humidifiers, fireplace, approved windows/curtains, vacuum basic status, or core room temperature/humidity/air quality — those are ALREADY 100% complete in context. Omit `query` for named read-only categories (they are already compact); only pass a short keyword in `query` for `controllable_other` or when narrowing a truncated list.", "checking_info", LatencyFast, `["category"]`, `{
		"category":{"type":"string"}, "area":{"type":"string"}, "query":{"type":"string"}
	}`),
	builtinDef(toolGetHistory, "Query compressed historical state changes, durations, and min/max values for 1-6 entities over the past N hours (default 24, max 168). ONLY call when the user explicitly asks about past events, trends, or timestamps.", "checking_info", LatencyNormal, `["entity_ids"]`, `{
		"entity_ids":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":6}, "hours":{"type":"number","minimum":0.25,"maximum":168}
	}`),
	builtinDef(toolCallService, "Actuate explicitly targeted Home Assistant entities. Put entity IDs in top-level entity_ids (never inside data). Pick entity IDs directly from your controllable catalog in context without calling ha_get_state or ha_query_extra first.", "checking_device", LatencyFast, `["domain","service","entity_ids"]`, `{
		"domain":{"type":"string"}, "service":{"type":"string"}, "entity_ids":{"type":"array","items":{"type":"string"},"minItems":1}, "data":{"type":"object"}
	}`),
	builtinDef(toolRunScript, "Run an approved Home Assistant script after validating its arguments.", "checking_device", LatencyFast, `["script_name","arguments"]`, `{
		"script_name":{"type":"string"}, "arguments":{"type":"object"}
	}`),
	builtinDef(toolMemorySave, "Save a fact explicitly requested by the speaker to an authorized memory scope. Save private facts only in member scope with private sensitivity.", "thinking", LatencyFast, `["scope","content"]`, `{
		"scope":{"enum":["room","household","member"]}, "content":{"type":"string"}, "tags":{"type":"string"}, "sensitivity":{"enum":["normal","private"]}
	}`),
	builtinDef(toolMemoryForget, "Forget memories matching the given literal text within the speaker's authorized scopes.", "thinking", LatencyFast, `["query"]`, `{
		"query":{"type":"string","minLength":1}
	}`),
	builtinDef(toolScheduleCreate, "Create a timer, reminder, or announcement. A timer defaults to this node; 'remind me' defaults to the verified speaker's bound phone. Use a speaker, room, household, or another named member only when explicitly requested. Omit target_scope when unsure; the server checks the original request. For 'when I return home', use member_return with no trigger_at, cron_expr, or event_rule. One-shot timestamps are RFC 3339; cron expressions have five fields in household time.", "thinking", LatencyFast, `["kind","title","message"]`, `{
		"kind":{"enum":["one_shot","cron","ha_event","member_return"]}, "title":{"type":"string"}, "message":{"type":"string"},
		"trigger_at":{"type":"string","format":"date-time"}, "cron_expr":{"type":"string"},
		"event_rule":{"type":"object","properties":{"entity_id":{"type":"string"},"from_state":{"type":"string"},"to_state":{"type":"string"}},"required":["entity_id","to_state"],"additionalProperties":false},
		"target_scope":{"enum":["node","room","household","member_phone"]}, "room_name":{"type":"string"}, "recipient_name":{"type":"string"}, "priority":{"enum":["normal","urgent"]}
	}`),
	builtinDef(toolScheduleList, "List the speaker's schedules. By default list only active schedules.", "checking_info", LatencyNormal, `[]`, `{
		"status":{"enum":["active","fired","missed","cancelled"]}, "include_inactive":{"type":"boolean"}
	}`),
	builtinDef(toolScheduleCancel, "Cancel the speaker's active schedules by ID or a literal title fragment.", "thinking", LatencyFast, `[]`, `{
		"id":{"type":"integer","minimum":1}, "title_contains":{"type":"string","minLength":1}
	}`),
	builtinDef(toolAnnounceNow, "Immediately speak a short announcement on the online speaker(s) in another room or across the rest of the household (for example, 'tell the bedroom dinner is ready' or 'broadcast to everyone'). Dispatches asynchronously and honors quiet hours unless priority is urgent. Do not use for future reminders, phone reminders, or the room you are already in.", "thinking", LatencyFast, `["target_scope","message"]`, `{
		"target_scope":{"enum":["room","household"]}, "room":{"type":"string"}, "message":{"type":"string","minLength":1}, "priority":{"enum":["normal","urgent"]}
	}`),
}

func builtinDef(name, description, placeholder, latencyClass, required, properties string) ToolDef {
	return ToolDef{
		Name: name, Description: description, Placeholder: placeholder, LatencyClass: latencyClass,
		Parameters: json.RawMessage(`{"type":"object","properties":` + properties + `,"required":` + required + `,"additionalProperties":false}`),
	}
}

type DefaultRegistry struct {
	db    *store.DB
	guard *HAGuard
	bus   homebus.Bus
	mem   memory.Store
	sched scheduler.Engine
	tz    *time.Location
	mcpMu sync.RWMutex
	mcp   []*MCPClient
}

var _ Registry = (*DefaultRegistry)(nil)

func NewDefaultRegistry(db *store.DB, guard *HAGuard, bus homebus.Bus, mem memory.Store, sched scheduler.Engine, tz *time.Location, mcpClients []*MCPClient) *DefaultRegistry {
	if tz == nil {
		tz = time.UTC
	}
	return &DefaultRegistry{db: db, guard: guard, bus: bus, mem: mem, sched: sched, tz: tz, mcp: slices.Clone(mcpClients)}
}

// SetMCPClients atomically replaces the active MCP clients (used for runtime reloads).
func (r *DefaultRegistry) SetMCPClients(clients []*MCPClient) {
	r.mcpMu.Lock()
	r.mcp = slices.Clone(clients)
	r.mcpMu.Unlock()
}

// MCPClients returns a snapshot slice of currently active MCP clients.
func (r *DefaultRegistry) MCPClients() []*MCPClient {
	r.mcpMu.RLock()
	defer r.mcpMu.RUnlock()
	return slices.Clone(r.mcp)
}

// PreloadHomeSnapshot asynchronously warms the Home Assistant context snapshot
// (typically called on wake_grant while the user is still speaking).
func (r *DefaultRegistry) PreloadHomeSnapshot(ctx context.Context) {
	if r.bus == nil {
		return
	}
	type preloader interface {
		PreloadHomeSnapshot(context.Context, time.Duration)
	}
	if p, ok := r.bus.(preloader); ok {
		p.PreloadHomeSnapshot(ctx, 3*time.Second)
	}
}

// HomeSnapshot returns a HAGuard-filtered view of the Home Assistant context
// snapshot for prompt assembly and Turn 2+ state delta tracking.
func (r *DefaultRegistry) HomeSnapshot(ctx context.Context, maxAge time.Duration) *homebus.HomeSnapshot {
	if r.bus == nil || r.guard == nil {
		return nil
	}
	type snapshotBus interface {
		HomeSnapshot(context.Context, time.Duration) (*homebus.HomeSnapshot, error)
	}
	sb, ok := r.bus.(snapshotBus)
	if !ok {
		return nil
	}
	raw, err := sb.HomeSnapshot(ctx, maxAge)
	if err != nil || raw == nil {
		return nil
	}
	filtered := &homebus.HomeSnapshot{
		CapturedAt:     raw.CapturedAt,
		Areas:          raw.Areas,
		SatelliteAreas: raw.SatelliteAreas,
		RawStates:      raw.RawStates,
		Controllable:   make([]homebus.EntitySnapshot, 0, len(raw.Controllable)),
		Sensors:        make([]homebus.SensorSnapshot, 0, len(raw.Sensors)),
	}
	for _, e := range raw.Controllable {
		if r.guard.IsExposed(e.EntityID) {
			filtered.Controllable = append(filtered.Controllable, e)
		}
	}
	for _, s := range raw.Sensors {
		if r.guard.IsExposed(s.EntityID) {
			filtered.Sensors = append(filtered.Sensors, s)
		}
	}
	return filtered
}

// FilterHomeSnapshotForNode narrows a HomeSnapshot's controllable catalog to
// entities permitted for the resolved node location under HAGuard policy.
func (r *DefaultRegistry) FilterHomeSnapshotForNode(node domain.NodeProfile, snap *homebus.HomeSnapshot) *homebus.HomeSnapshot {
	return r.FilterHomeSnapshotForRole(node, "", snap)
}

// FilterHomeSnapshotForRole narrows a HomeSnapshot's controllable catalog to
// entities permitted for the resolved node and speaker role under HAGuard policy.
func (r *DefaultRegistry) FilterHomeSnapshotForRole(node domain.NodeProfile, role domain.Role, snap *homebus.HomeSnapshot) *homebus.HomeSnapshot {
	if snap == nil || r.guard == nil {
		return snap
	}
	filtered := make([]homebus.EntitySnapshot, 0, len(snap.Controllable))
	changed := false
	for _, e := range snap.Controllable {
		if r.guard.AllowsSnapshotEntityForRole(node, role, e.EntityID, e.AreaID) {
			filtered = append(filtered, e)
		} else {
			changed = true
		}
	}
	if !changed {
		return snap
	}
	clone := *snap
	clone.Controllable = filtered
	return &clone
}
func (r *DefaultRegistry) Definitions(node domain.NodeProfile, policy domain.Policy) []ToolDef {
	defs := make([]ToolDef, 0, len(builtinDefs))
	for _, def := range builtinDefs {
		switch def.Name {
		case toolGetState:
			if r.bus == nil || r.guard == nil {
				continue
			}
		case toolQueryExtra:
			if r.bus == nil || r.guard == nil || policy.ToolRole == domain.RoleChild {
				continue
			}
			cats := r.guard.extraCategoryNames()
			allowOther := r.guard.canControlValidEntity(node, policy.ToolRole)
			if len(cats) == 0 && !allowOther {
				continue
			}
			enumVals := slices.Clone(cats)
			var desc strings.Builder
			desc.WriteString(def.Description)
			desc.WriteString("\nCategories:")
			for _, c := range cats {
				if d := r.guard.extraCategoryDescription(c); d != "" {
					fmt.Fprintf(&desc, "\n- %s: %s", c, d)
				} else {
					fmt.Fprintf(&desc, "\n- %s", c)
				}
			}
			if allowOther {
				enumVals = append(enumVals, extraCategoryControllableOther)
				desc.WriteString("\n- controllable_other: Discover valid non-catalog controllable entities in HA UI before actuating them with ha_call_service (covers/locks/config entities remain blocked).")
			}
			def.Description = desc.String()
			enumJSON, _ := json.Marshal(enumVals)
			def.Parameters = json.RawMessage(`{"type":"object","properties":{"category":{"type":"string","enum":` + string(enumJSON) + `},"area":{"type":"string"},"query":{"type":"string"}},"required":["category"],"additionalProperties":false}`)
		case toolGetHistory:
			if r.bus == nil || r.guard == nil || !unrestrictedRole(policy.ToolRole) {
				continue
			}
			type historyBus interface {
				GetHistory(context.Context, []string, time.Time, time.Time) (map[string][]homebus.HistoryPoint, error)
			}
			if _, ok := r.bus.(historyBus); !ok {
				continue
			}
		case toolCallService:
			if r.bus == nil || r.guard == nil || !r.guard.hasServiceCalls(node, policy.ToolRole) {
				continue
			}
		case toolRunScript:
			if r.bus == nil || r.guard == nil {
				continue
			}
			names := r.guard.availableScripts(node, policy.ToolRole)
			if len(names) == 0 {
				continue
			}
			var description strings.Builder
			description.WriteString(def.Description)
			for _, name := range names {
				script := r.guard.scripts[name]
				fmt.Fprintf(&description, "\n%s: %s Arguments schema: %s", name, script.description, script.parameters)
			}
			def.Description = description.String()
		case toolMemorySave, toolMemoryForget:
			if r.mem == nil || !policy.WriteAuthority.HasWriteScopes() {
				continue
			}
		case toolScheduleCreate, toolScheduleList, toolScheduleCancel:
			if r.sched == nil || !policy.ToolRole.Valid() {
				continue
			}
		case toolAnnounceNow:
			if r.sched == nil || r.guard == nil || !unrestrictedRole(policy.ToolRole) {
				continue
			}
			override, dec := r.guard.roomRole(node, policy.ToolRole)
			if dec.RuleID != "" || override.Scope == "current_room_only" {
				continue
			}
		}

		def.Parameters = bytes.Clone(def.Parameters)
		defs = append(defs, def)
	}
	mcpClients := r.MCPClients()
	if len(mcpClients) == 0 || !unrestrictedRole(policy.ToolRole) {
		return defs
	}
	// All built-in names are reserved, even when hidden from this speaker.
	seen := make(map[string]struct{}, len(builtinDefs))
	for _, def := range builtinDefs {
		seen[def.Name] = struct{}{}
	}
	for _, client := range mcpClients {
		for _, def := range client.definitions() {
			if _, exists := seen[def.Name]; !exists {
				defs = append(defs, def)
				seen[def.Name] = struct{}{}
			}
		}
	}
	return defs
}

func (r *DefaultRegistry) Execute(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, call ToolCall) ToolResult {
	turnID := speaker.Policy.WriteAuthority.SourceTurnID
	switch call.Name {
	case toolCallService, toolRunScript:
		return r.executeActuation(ctx, node, speaker, call, turnID)
	}
	result := r.executeBuiltin(ctx, node, speaker, call)
	result.CallID = call.CallID
	if turnID != "" {
		if err := r.audit(ctx, turnID, call, result); err != nil {
			return auditFailure(result, err)
		}
	}
	return result
}

func (r *DefaultRegistry) audit(ctx context.Context, turnID string, call ToolCall, result ToolResult) error {
	if turnID == "" || r.db == nil {
		return errors.New("tool audit requires an existing turn and database")
	}
	// A disconnected turn cannot cancel an audit that records an actuation decision.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	args := string(call.Arguments)
	if args == "" {
		args = "{}"
	}
	var errorText string
	if result.IsError {
		errorText = result.Output
	}
	return r.db.InsertToolAudit(ctx, store.ToolAuditRecord{
		TurnID: turnID, CallID: call.CallID, ToolName: call.Name, ArgumentsJSON: args,
		Allowed: !result.Denied, RuleID: result.RuleID, ErrorText: errorText, CreatedAt: time.Now(),
	})
}

func auditFailure(result ToolResult, err error) ToolResult {
	message := fmt.Sprintf("Could not persist the tool audit: %v", err)
	if result.IsError {
		message = result.Output + " " + message
	}
	result.Output = message
	result.IsError = true
	return result
}

func (r *DefaultRegistry) executeActuation(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, call ToolCall, turnID string) ToolResult {
	decision := r.evaluateActuation(ctx, node, speaker, call)
	result := ToolResult{CallID: call.CallID, RuleID: decision.RuleID}
	if !decision.Allowed {
		result.Denied, result.IsError, result.Output = true, true, decision.Reason
	}
	if err := r.audit(ctx, turnID, call, result); err != nil {
		return auditFailure(result, err)
	}
	if !decision.Allowed {
		return result
	}
	if err := ctx.Err(); err != nil {
		result.IsError, result.Output = true, err.Error()
		return result
	}
	if decision.ReturnResponse {
		type serviceResponseCaller interface {
			CallServiceWithResponse(context.Context, homebus.ServiceCall) (json.RawMessage, error)
		}
		caller, ok := r.bus.(serviceResponseCaller)
		if !ok {
			result.IsError, result.Output = true, "Home Assistant adapter does not support service responses."
			return result
		}
		resp, err := caller.CallServiceWithResponse(ctx, decision.Call)
		if err != nil {
			result.IsError, result.Output = true, fmt.Sprintf("Home Assistant service call failed: %v", err)
			return result
		}
		out := jsonResult(decision.RuleID, struct {
			OK       bool            `json:"ok"`
			Response json.RawMessage `json:"response"`
		}{OK: true, Response: resp})
		out.CallID = call.CallID
		return out
	}
	if err := r.bus.CallService(ctx, decision.Call); err != nil {
		if len(decision.Call.EntityIDs) > 1 {
			return r.recoverBatchCallFailure(ctx, decision.Call, result, err)
		}
		result.IsError, result.Output = true, fmt.Sprintf("Home Assistant service call failed: %v", err)
		return result
	}
	result.Output = `{"ok":true}`
	return result
}

// recoverBatchCallFailure isolates which entities succeeded vs failed when a multi-entity
// Home Assistant service call returns an error or times out (for example, one offline cloud
// light inside a whole-home turn_off batch), preventing multi-round LLM binary searches.
func (r *DefaultRegistry) recoverBatchCallFailure(ctx context.Context, call homebus.ServiceCall, result ToolResult, batchErr error) ToolResult {
	liveStates := make(map[string]string, len(call.EntityIDs))
	stateCtx, cancelStates := context.WithTimeout(ctx, 3*time.Second)
	if states, err := r.bus.ListStates(stateCtx); err == nil {
		for _, st := range states {
			liveStates[st.EntityID] = strings.ToLower(strings.TrimSpace(st.State))
		}
	}
	cancelStates()

	canSkipByState := func(eid string) bool {
		st, ok := liveStates[eid]
		if !ok {
			return false
		}
		switch call.Service {
		case "turn_off":
			return st == "off"
		case "turn_on":
			// Only skip turn_on if no explicit brightness/color/etc. params beyond transition were requested.
			for k := range call.Data {
				if k != "transition" {
					return false
				}
			}
			return st == "on"
		default:
			return false
		}
	}

	var succeeded []string
	var pending []string
	for _, eid := range call.EntityIDs {
		if canSkipByState(eid) {
			succeeded = append(succeeded, eid)
		} else {
			pending = append(pending, eid)
		}
	}

	failed := make(map[string]string)
	if len(pending) > 0 {
		var (
			mu sync.Mutex
			wg sync.WaitGroup
		)
		for _, eid := range pending {
			wg.Add(1)
			go func(target string) {
				defer wg.Done()
				singleCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
				defer cancel()
				single := homebus.ServiceCall{
					Domain:    call.Domain,
					Service:   call.Service,
					EntityIDs: []string{target},
					Data:      call.Data,
				}
				err := r.bus.CallService(singleCtx, single)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					failed[target] = err.Error()
				} else {
					succeeded = append(succeeded, target)
				}
			}(eid)
		}
		wg.Wait()
	}

	if len(failed) == 0 {
		result.Output = `{"ok":true}`
		return result
	}
	slices.Sort(succeeded)
	payload := map[string]any{
		"ok":          false,
		"succeeded":   succeeded,
		"failed":      failed,
		"batch_error": batchErr.Error(),
	}
	encoded, _ := json.Marshal(payload)
	result.IsError = true
	result.Output = string(encoded)
	return result
}

func (r *DefaultRegistry) evaluateActuation(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, call ToolCall) GuardDecision {
	if r.bus == nil || r.guard == nil {
		return deny("deny.home_assistant_unavailable", "Home Assistant actuation is unavailable.")
	}
	if call.Name == toolRunScript {
		var args struct {
			Name      string          `json:"script_name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := decodeObject(call.Arguments, &args); err != nil {
			return deny("deny.invalid_structure", fmt.Sprintf("Invalid tool arguments: %v", err))
		}
		return r.guard.EvaluateApprovedScript(ctx, node, speaker, args.Name, args.Arguments)
	}
	var args struct {
		Domain    string         `json:"domain"`
		Service   string         `json:"service"`
		EntityIDs []string       `json:"entity_ids"`
		Data      map[string]any `json:"data"`
	}
	if err := decodeObject(call.Arguments, &args); err != nil {
		return deny("deny.invalid_structure", fmt.Sprintf("Invalid tool arguments: %v", err))
	}
	return r.guard.EvaluateServiceCall(ctx, node, speaker, homebus.ServiceCall{
		Domain: args.Domain, Service: args.Service, EntityIDs: args.EntityIDs, Data: args.Data,
	})
}

func deniedResult(ruleID, message string) ToolResult {
	return ToolResult{Denied: true, IsError: true, RuleID: ruleID, Output: message}
}

func failedResult(ruleID string, err error) ToolResult {
	return ToolResult{IsError: true, RuleID: ruleID, Output: err.Error()}
}

func invalidArgs(err error) ToolResult {
	return deniedResult("deny.invalid_structure", fmt.Sprintf("Invalid tool arguments: %v", err))
}

func jsonResult(ruleID string, output any) ToolResult {
	raw, err := json.Marshal(output)
	if err != nil {
		return failedResult(ruleID, err)
	}
	return ToolResult{RuleID: ruleID, Output: string(raw)}
}

func (r *DefaultRegistry) executeBuiltin(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, call ToolCall) ToolResult {
	switch call.Name {
	case toolGetState:
		return r.getState(ctx, node, speaker, call.Arguments)
	case toolQueryExtra:
		return r.queryExtra(ctx, node, speaker, call.Arguments)
	case toolGetHistory:
		return r.getHistory(ctx, node, speaker, call.Arguments)
	case toolMemorySave:
		return r.saveMemory(ctx, node, speaker, call.Arguments)
	case toolMemoryForget:
		if r.mem == nil || !speaker.Policy.WriteAuthority.HasWriteScopes() {
			return deniedResult("deny.memory_write_not_authorized", "This speaker cannot change stored memory.")
		}
		return r.forgetMemory(ctx, speaker.Policy.WriteAuthority, call.Arguments)
	case toolScheduleCreate, toolScheduleList, toolScheduleCancel:
		if r.sched == nil || !speaker.Policy.ToolRole.Valid() {
			return deniedResult("deny.schedule_unavailable", "Schedules are not available to this speaker.")
		}
		switch call.Name {
		case toolScheduleCreate:
			return r.createSchedule(ctx, node, speaker, call.Arguments)
		case toolScheduleList:
			return r.listSchedules(ctx, node, speaker, call.Arguments)
		default:
			return r.cancelSchedules(ctx, node, speaker, call.Arguments)
		}
	case toolAnnounceNow:
		return r.announceNow(ctx, node, speaker, call.Arguments)
	default:
		return r.executeMCP(ctx, speaker.Policy.ToolRole, call)
	}
}

func optionalObject(raw json.RawMessage, dst any) error {
	if len(raw) == 0 {
		return nil
	}
	return decodeObject(raw, dst)
}

func (r *DefaultRegistry) executeMCP(ctx context.Context, role domain.Role, call ToolCall) ToolResult {
	if unrestrictedRole(role) {
		for _, client := range r.MCPClients() {
			if !client.findTool(call.Name) {
				continue
			}
			args := call.Arguments
			if len(args) == 0 {
				args = json.RawMessage(`{}`)
			}
			output, isError, err := client.callTool(ctx, call.Name, args)
			if err != nil {
				return failedResult("allow.mcp_tool", err)
			}
			return ToolResult{RuleID: "allow.mcp_tool", Output: output, IsError: isError}
		}
	}
	return deniedResult("deny.tool_unavailable", "This tool is not available to the speaker.")
}

func (r *DefaultRegistry) getState(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, raw json.RawMessage) ToolResult {
	if r.bus == nil || r.guard == nil {
		return deniedResult("deny.home_assistant_unavailable", "Home Assistant state is unavailable.")
	}
	var args struct {
		EntityID string `json:"entity_id"`
		AreaID   string `json:"area_id"`
	}
	if err := optionalObject(raw, &args); err != nil {
		return invalidArgs(err)
	}
	role := speaker.Policy.ToolRole
	bypass := r.guard.bypassesRoomScope(node, role)
	area := areaMembership{bus: r.bus, id: nodeRoomID(node)}
	if args.EntityID != "" {
		if args.AreaID != "" {
			return invalidArgs(errors.New("specify entity_id or area_id, not both"))
		}
		snap := r.rawHomeSnapshot(ctx, 15*time.Second)
		se, known := lookupSnapshotEntity(snap, args.EntityID)
		readable := r.guard.IsExposed(args.EntityID)
		if !readable {
			readable = r.guard.allowsHistoryRead(ctx, node, role, args.EntityID, se, known)
		}
		if !readable {
			return deniedResult("deny.entity_not_exposed", "This entity is not available.")
		}
		state, found, err := r.bus.GetState(ctx, args.EntityID)
		if err != nil {
			return failedResult("error.ha_state", errors.New("Could not read the Home Assistant state."))
		}
		if !found || state.EntityID != args.EntityID {
			return deniedResult("deny.entity_not_exposed", "This entity is not available.")
		}
		if !bypass && r.guard.IsExposed(args.EntityID) && !r.guard.allowsStateRead(ctx, node, state.EntityID, state.AreaID, &area) {
			return deniedResult("deny.room_not_allowed", "This entity is not available from the current room.")
		}
		return jsonResult("allow.ha_get_state", state)
	}
	if args.AreaID == "" {
		args.AreaID = node.HAAreaID
	}
	states, err := r.bus.EntitiesInArea(ctx, args.AreaID)
	if err != nil {
		return failedResult("error.ha_state", errors.New("Could not read the Home Assistant area."))
	}
	out := make([]homebus.EntityState, 0, len(states))
	for _, state := range states {
		if !r.guard.IsExposed(state.EntityID) || (!bypass && !r.guard.allowsStateRead(ctx, node, state.EntityID, state.AreaID, &area)) {
			continue
		}
		out = append(out, compactEntityState(state))
	}

	return jsonResult("allow.ha_get_state", out)
}

var compactAttributeKeys = [...]string{
	"friendly_name", "unit_of_measurement", "device_class",
	"current_temperature", "temperature", "hvac_mode", "hvac_modes",
	"brightness", "color_temp_kelvin", "percentage", "options", "min", "max",
}

func compactEntityState(state homebus.EntityState) homebus.EntityState {
	if len(state.Attributes) == 0 {
		return state
	}
	compact := make(map[string]any, 4)
	for _, key := range compactAttributeKeys {
		if val, ok := state.Attributes[key]; ok {
			compact[key] = val
		}
	}
	state.Attributes = compact
	return state
}

func (r *DefaultRegistry) saveMemory(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, raw json.RawMessage) ToolResult {
	var args struct {
		Scope       domain.MemoryScope `json:"scope"`
		Content     string             `json:"content"`
		Tags        string             `json:"tags"`
		Sensitivity domain.Sensitivity `json:"sensitivity"`
	}
	if err := decodeObject(raw, &args); err != nil {
		return invalidArgs(err)
	}
	if HasPrivateTurnFloor(ctx) {
		args.Sensitivity = domain.SensitivityPrivate
	} else if args.Sensitivity == "" {
		args.Sensitivity = domain.SensitivityNormal
	}
	touchedPrivate := args.Sensitivity == domain.SensitivityPrivate
	var owner string
	switch args.Scope {
	case domain.ScopeHousehold:
		owner = "household"
	case domain.ScopeRoom:
		owner = node.RoomID
	case domain.ScopeMember:
		owner = speaker.MemberID
	default:
		result := invalidArgs(errors.New("scope must be room, household, or member"))
		result.TouchedPrivate = touchedPrivate
		return result
	}
	if touchedPrivate && args.Scope != domain.ScopeMember {
		result := deniedResult("deny.private_scope_violation", "Private facts can only be saved to member memory.")
		result.TouchedPrivate = true
		return result
	}
	auth := speaker.Policy.WriteAuthority
	if r.mem == nil || owner == "" || !auth.CanWriteScope(args.Scope, owner) || (touchedPrivate && !auth.AllowPrivateWrite) {
		result := deniedResult("deny.memory_write_not_authorized", "This speaker cannot write to the requested memory scope or sensitivity.")
		result.TouchedPrivate = touchedPrivate
		return result
	}
	id, err := r.mem.CommitExplicit(ctx, auth, memory.MemoryWrite{
		Scope: args.Scope, OwnerID: owner, Content: args.Content, Tags: args.Tags, Sensitivity: args.Sensitivity,
	})
	var result ToolResult
	if errors.Is(err, memory.ErrUnauthorizedWrite) {
		result = deniedResult("deny.memory_write_not_authorized", err.Error())
	} else if err != nil {
		result = failedResult("allow.memory_save", err)
	} else {
		result = jsonResult("allow.memory_save", map[string]int64{"id": id})
	}
	result.TouchedPrivate = touchedPrivate
	return result
}

func (r *DefaultRegistry) forgetMemory(ctx context.Context, auth domain.WriteAuthority, raw json.RawMessage) ToolResult {
	var args struct {
		Query string `json:"query"`
	}
	if err := decodeObject(raw, &args); err != nil {
		return invalidArgs(err)
	}
	if strings.TrimSpace(args.Query) == "" {
		return invalidArgs(errors.New("query must not be empty"))
	}
	var count int
	var err error
	var touchedPrivate bool
	if store, ok := r.mem.(interface {
		ForgetWithMeta(context.Context, domain.WriteAuthority, string) (int, bool, error)
	}); ok {
		count, touchedPrivate, err = store.ForgetWithMeta(ctx, auth, args.Query)
	} else {
		count, err = r.mem.Forget(ctx, auth, args.Query)
		// A store without deletion metadata cannot distinguish a private match.
		touchedPrivate = auth.AllowPrivateWrite && count != 0
	}
	var result ToolResult
	if errors.Is(err, memory.ErrUnauthorizedWrite) {
		result = deniedResult("deny.memory_write_not_authorized", err.Error())
	} else if err != nil {
		result = failedResult("allow.memory_forget", err)
	} else {
		result = jsonResult("allow.memory_forget", map[string]int{"deleted": count})
	}
	result.TouchedPrivate = touchedPrivate
	return result
}
