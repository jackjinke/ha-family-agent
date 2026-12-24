package e2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/tools"
)

func TestExtraQueryCategoriesAndHistoryCompression(t *testing.T) {
	ctx := context.Background()
	mem := homebus.NewMemHome()
	now := time.Now().UTC().Truncate(time.Minute)

	mem.SetEntity(homebus.EntityState{EntityID: "light.living_main", State: "on", AreaID: "living", Attributes: map[string]any{"friendly_name": "Living Light"}})
	mem.SetEntity(homebus.EntityState{EntityID: "person.alex", State: "home", Attributes: map[string]any{"friendly_name": "Alex"}})
	mem.SetEntity(homebus.EntityState{EntityID: "binary_sensor.kitchen_motion", State: "on", AreaID: "kitchen", Attributes: map[string]any{"friendly_name": "Kitchen Motion", "device_class": "motion"}})
	mem.SetEntity(homebus.EntityState{EntityID: "lock.front_door", State: "locked", AreaID: "entry", Attributes: map[string]any{"friendly_name": "Front Door Lock"}})
	mem.SetEntity(homebus.EntityState{EntityID: "sensor.lock_battery", State: "14", AreaID: "entry", Attributes: map[string]any{"friendly_name": "Lock Battery", "device_class": "battery", "unit_of_measurement": "%"}})
	mem.SetEntity(homebus.EntityState{EntityID: "sensor.config_diag", State: "99", Attributes: map[string]any{"friendly_name": "Diag Battery", "device_class": "battery"}})

	all := []homebus.SnapshotEntity{
		{EntityID: "light.living_main", Domain: "light", AreaID: "living", AreaName: "Living", Name: "Living Light", State: "on"},
		{EntityID: "person.alex", Domain: "person", Name: "Alex", State: "home", LastChanged: now.Add(-20 * time.Minute)},
		{EntityID: "binary_sensor.kitchen_motion", Domain: "binary_sensor", AreaID: "kitchen", AreaName: "Kitchen", Name: "Kitchen Motion", DeviceClass: "motion", State: "on", LastChanged: now.Add(-2 * time.Minute)},
		{EntityID: "lock.front_door", Domain: "lock", AreaID: "entry", AreaName: "Entry", Name: "Front Door Lock", State: "locked"},
		{EntityID: "sensor.lock_battery", Domain: "sensor", AreaID: "entry", AreaName: "Entry", Name: "Lock Battery", DeviceClass: "battery", Unit: "%", State: "14"},
		{EntityID: "sensor.config_diag", Domain: "sensor", Name: "Diag Battery", DeviceClass: "battery", EntityCategory: "diagnostic", State: "99"},
		{EntityID: "sensor.disabled_batt", Domain: "sensor", Name: "Disabled Battery", DeviceClass: "battery", Disabled: true, State: "5"},
	}
	byID := make(map[string]homebus.SnapshotEntity, len(all))
	for _, e := range all {
		byID[e.EntityID] = e
	}
	mem.SetSnapshot(&homebus.HomeSnapshot{
		CapturedAt:   now,
		AllEntities:  all,
		EntitiesByID: byID,
		RawStates: map[string]homebus.EntityState{
			"person.alex": {EntityID: "person.alex", State: "home", Attributes: map[string]any{"source": "tracker.phone"}},
		},
	})
	mem.SetHistory("binary_sensor.kitchen_motion", []homebus.HistoryPoint{
		{State: "off", LastChanged: now.Add(-2 * time.Hour)},
		{State: "on", LastChanged: now.Add(-30 * time.Minute)},
		{State: "off", LastChanged: now.Add(-20 * time.Minute)},
		{State: "on", LastChanged: now.Add(-2 * time.Minute)},
	})
	mem.SetHistory("sensor.lock_battery", []homebus.HistoryPoint{
		{State: "20", LastChanged: now.Add(-12 * time.Hour)},
		{State: "16", LastChanged: now.Add(-6 * time.Hour)},
		{State: "14", LastChanged: now.Add(-1 * time.Hour)},
	})

	policy := config.HAPolicyConfig{
		Version:        1,
		ExposedDomains: []string{"light"},
		DomainRules: map[string]config.DomainRuleConfig{
			"light": {AllowedServices: []string{"turn_on", "turn_off"}},
		},
		ExtraCategories: map[string]config.ExtraCategoryConfig{
			"presence": {
				Description:             "People home and room occupancy/motion.",
				Domains:                 []string{"person"},
				DeviceClasses:           []string{"motion", "occupancy"},
				ExcludeEntityCategories: []string{"config", "diagnostic"},
			},
			"security_locks": {
				Description: "Read-only door/window lock states.",
				Domains:     []string{"lock"},
			},
			"battery_health": {
				Description:             "Battery levels and health alerts.",
				DeviceClasses:           []string{"battery"},
				ExcludeEntityCategories: []string{"config", "diagnostic"},
			},
		},
		RoleOverrides: map[domain.Role]config.RoleOverrideConfig{
			domain.RoleChild: {
				Scope:              "current_room_only",
				AllowedRoomPrivacy: []domain.PrivacyLevel{domain.PrivacyChild, domain.PrivacyPublic},
				AllowedServices:    map[string][]string{"light": {"turn_on", "turn_off"}},
			},
		},
	}

	guard, err := tools.NewHAGuard(policy, mem)
	if err != nil {
		t.Fatalf("NewHAGuard: %v", err)
	}
	reg := tools.NewDefaultRegistry(nil, guard, mem, nil, nil, time.UTC, nil)

	satNode := domain.NodeProfile{Channel: domain.ChannelSatellite, NodeID: "sat-living", RoomID: "living", HAAreaID: "living", PrivacyLevel: domain.PrivacyPublic}
	adult := domain.SpeakerContext{Kind: domain.IdentityIdentified, MemberID: "alex", Role: domain.RoleAdult, Policy: domain.Policy{ToolRole: domain.RoleAdult}}
	child := domain.SpeakerContext{Kind: domain.IdentityIdentified, MemberID: "kid", Role: domain.RoleChild, Policy: domain.Policy{ToolRole: domain.RoleChild}}

	// Child must not see ha_query_extra or ha_get_history.
	for _, def := range reg.Definitions(satNode, child.Policy) {
		if def.Name == "ha_query_extra" || def.Name == "ha_get_history" {
			t.Fatalf("child role should not receive %s", def.Name)
		}
	}

	// Adult receives ha_query_extra with exact category enum (no controllable_other on satellite).
	var queryDef *tools.ToolDef
	for _, def := range reg.Definitions(satNode, adult.Policy) {
		if def.Name == "ha_query_extra" {
			d := def
			queryDef = &d
		}
	}
	if queryDef == nil {
		t.Fatalf("expected ha_query_extra tool definition for adult")
	}
	if strings.Contains(string(queryDef.Parameters), "controllable_other") {
		t.Fatalf("satellite should not expose controllable_other category: %s", string(queryDef.Parameters))
	}

	// Query presence: returns person.alex + kitchen_motion, excludes light.living_main.
	res := reg.Execute(ctx, satNode, adult, tools.ToolCall{
		CallID:    "c1",
		Name:      "ha_query_extra",
		Arguments: json.RawMessage(`{"category":"presence"}`),
	})
	if res.IsError || res.Denied {
		t.Fatalf("presence query failed: %+v", res)
	}
	var payload struct {
		Total int `json:"total"`
		Items []struct {
			EntityID string `json:"entity_id"`
			State    string `json:"state"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(res.Output), &payload); err != nil {
		t.Fatalf("decode presence result: %v", err)
	}
	if payload.Total != 2 {
		t.Fatalf("expected 2 presence items, got %d (%s)", payload.Total, res.Output)
	}

	// Query battery_health: excludes diagnostic & disabled entities, and falls back gracefully on verbose natural-language query.
	resBatt := reg.Execute(ctx, satNode, adult, tools.ToolCall{
		CallID:    "c2",
		Name:      "ha_query_extra",
		Arguments: json.RawMessage(`{"category":"battery_health","query":"front door lock battery level status"}`),
	})
	if resBatt.IsError || strings.Contains(resBatt.Output, "config_diag") || strings.Contains(resBatt.Output, "disabled_batt") || !strings.Contains(resBatt.Output, "sensor.lock_battery") {
		t.Fatalf("unexpected battery_health output: %s", resBatt.Output)
	}

	// Query security_locks: readable via ha_query_extra, still denied for actuation.
	resLock := reg.Execute(ctx, satNode, adult, tools.ToolCall{
		CallID:    "c3",
		Name:      "ha_query_extra",
		Arguments: json.RawMessage(`{"category":"security_locks"}`),
	})
	if resLock.IsError || !strings.Contains(resLock.Output, "lock.front_door") {
		t.Fatalf("expected lock.front_door read-only visibility, got %+v", resLock)
	}
	if dec := guard.EvaluateServiceCall(ctx, satNode, adult, homebus.ServiceCall{Domain: "lock", Service: "unlock", EntityIDs: []string{"lock.front_door"}}); dec.Allowed {
		t.Fatalf("lock unlock must remain denied")
	}

	// History query compresses discrete & numeric series and blocks denied domains.
	resHist := reg.Execute(ctx, satNode, adult, tools.ToolCall{
		CallID:    "c4",
		Name:      "ha_get_history",
		Arguments: json.RawMessage(`{"entity_ids":["binary_sensor.kitchen_motion","sensor.lock_battery"],"hours":24}`),
	})
	if resHist.IsError || !strings.Contains(resHist.Output, "state_durations_min") || !strings.Contains(resHist.Output, `"value":14`) || !strings.Contains(resHist.Output, `"value":20`) {
		t.Fatalf("unexpected history output: %s", resHist.Output)
	}
	resDeniedHist := reg.Execute(ctx, satNode, adult, tools.ToolCall{
		CallID:    "c5",
		Name:      "ha_get_history",
		Arguments: json.RawMessage(`{"entity_ids":["update.core"]}`),
	})
	if !resDeniedHist.Denied {
		t.Fatalf("expected update.core history to be denied, got %+v", resDeniedHist)
	}
}

func TestHAUIChannelBypassesSatelliteRoomScopeAndGuardsLongTailEntities(t *testing.T) {
	ctx := context.Background()
	mem := homebus.NewMemHome()
	now := time.Now().UTC()

	all := []homebus.SnapshotEntity{
		{EntityID: "media_player.bedroom_tv", Domain: "media_player", AreaID: "bedroom", AreaName: "Bedroom", Name: "Bedroom TV", State: "off"},
		{EntityID: "switch.desk_plug", Domain: "switch", AreaID: "study", AreaName: "Study", Name: "Desk Plug", State: "off"},
		{EntityID: "switch.panel_relay_1", Domain: "switch", AreaID: "living", AreaName: "Living", Name: "Panel Relay", State: "on"},
		{EntityID: "switch.indicator_cfg", Domain: "switch", AreaID: "living", AreaName: "Living", Name: "Indicator", EntityCategory: "config", State: "off"},
		{EntityID: "switch.disabled_plug", Domain: "switch", AreaID: "study", AreaName: "Study", Name: "Disabled Plug", Disabled: true, State: "off"},
		{EntityID: "cover.living_blind", Domain: "cover", AreaID: "living", AreaName: "Living", Name: "Living Blind", State: "closed"},
		{EntityID: "lock.front_door", Domain: "lock", AreaID: "entry", AreaName: "Entry", Name: "Front Door", State: "locked"},
		{EntityID: "automation.weather_window", Domain: "automation", Name: "Weather Window", State: "off"},
		{EntityID: "light.living_main", Domain: "light", AreaID: "living", AreaName: "Living", Name: "Living Light", State: "off"},
	}
	byID := make(map[string]homebus.SnapshotEntity, len(all))
	for _, e := range all {
		byID[e.EntityID] = e
		mem.SetEntity(homebus.EntityState{EntityID: e.EntityID, State: e.State, AreaID: e.AreaID, Attributes: map[string]any{"friendly_name": e.Name}})
	}
	mem.SetSnapshot(&homebus.HomeSnapshot{
		CapturedAt: now,
		Controllable: []homebus.EntitySnapshot{
			{AreaID: "bedroom", AreaName: "Bedroom", EntityID: "media_player.bedroom_tv", Domain: "media_player", Name: "Bedroom TV", State: "off"},
			{AreaID: "living", AreaName: "Living", EntityID: "light.living_main", Domain: "light", Name: "Living Light", State: "off"},
		},
		AllEntities:  all,
		EntitiesByID: byID,
	})

	policy := config.HAPolicyConfig{
		Version:        1,
		ExposedDomains: []string{"light"},
		DomainRules: map[string]config.DomainRuleConfig{
			"light": {
				AllowedServices: []string{"turn_on", "turn_off"},
				RequiredParams:  map[string]any{"transition": 0.5},
			},
			"media_player": {
				AllowedServices: []string{"volume_up", "media_pause"},
				AllowedEntities: []string{"media_player.bedroom_tv"},
				Scope:           "current_room_only",
				AllowedRooms:    []string{"bedroom"},
			},
		},
		ApprovedScripts: map[string]config.ApprovedScriptConfig{
			"bedroom_tv_power": {
				HAService:    "script.bedroom_tv_power",
				Description:  "Toggle bedroom TV power.",
				AllowedRoles: []domain.Role{domain.RoleAdult},
				AllowedRooms: []string{"bedroom"},
				Parameters: map[string]any{
					"type":                 "object",
					"properties":           map[string]any{"op": map[string]any{"type": "string"}},
					"required":             []string{"op"},
					"additionalProperties": false,
				},
			},
		},
		RoleOverrides: map[domain.Role]config.RoleOverrideConfig{
			domain.RoleChild: {
				Scope:              "current_room_only",
				AllowedRoomPrivacy: []domain.PrivacyLevel{domain.PrivacyChild, domain.PrivacyPublic},
				AllowedServices:    map[string][]string{"light": {"turn_on", "turn_off"}},
			},
		},
		HAUIPolicy: &config.HAUIPolicyConfig{
			BypassSatelliteRoomScope: true,
			AllowValidEntityControl:  true,
			DeniedWritePatterns:      []string{"switch.panel_relay_*"},
		},
	}

	guard, err := tools.NewHAGuard(policy, mem)
	if err != nil {
		t.Fatalf("NewHAGuard: %v", err)
	}
	reg := tools.NewDefaultRegistry(nil, guard, mem, nil, nil, time.UTC, nil)

	livingSat := domain.NodeProfile{Channel: domain.ChannelSatellite, NodeID: "sat-living", RoomID: "living", HAAreaID: "living", PrivacyLevel: domain.PrivacyPublic}
	haUI := domain.NodeProfile{Channel: domain.ChannelHAUI, PrivacyLevel: domain.PrivacyPublic}
	adult := domain.SpeakerContext{Kind: domain.IdentityIdentified, MemberID: "alex", Role: domain.RoleAdult, Policy: domain.Policy{ToolRole: domain.RoleAdult}}
	child := domain.SpeakerContext{Kind: domain.IdentityIdentified, MemberID: "kid", Role: domain.RoleChild, Policy: domain.Policy{ToolRole: domain.RoleChild}}

	// 1. Living-room satellite is STILL blocked from bedroom TV & script & long-tail switch.
	if dec := guard.EvaluateServiceCall(ctx, livingSat, adult, homebus.ServiceCall{Domain: "media_player", Service: "volume_up", EntityIDs: []string{"media_player.bedroom_tv"}}); dec.Allowed {
		t.Fatalf("living satellite must be denied bedroom_tv")
	}
	if dec := guard.EvaluateApprovedScript(ctx, livingSat, adult, "bedroom_tv_power", json.RawMessage(`{"op":"on"}`)); dec.Allowed {
		t.Fatalf("living satellite must be denied bedroom_tv_power")
	}
	if dec := guard.EvaluateServiceCall(ctx, livingSat, adult, homebus.ServiceCall{Domain: "switch", Service: "turn_on", EntityIDs: []string{"switch.desk_plug"}}); dec.Allowed {
		t.Fatalf("living satellite must be denied unexposed switch.desk_plug")
	}

	// 2. Adult HA UI bypasses satellite room scope for bedroom TV, script, and snapshot visibility.
	if dec := guard.EvaluateServiceCall(ctx, haUI, adult, homebus.ServiceCall{Domain: "media_player", Service: "volume_up", EntityIDs: []string{"media_player.bedroom_tv"}}); !dec.Allowed {
		t.Fatalf("adult HA UI should be allowed bedroom_tv: %+v", dec)
	}
	if dec := guard.EvaluateApprovedScript(ctx, haUI, adult, "bedroom_tv_power", json.RawMessage(`{"op":"on"}`)); !dec.Allowed {
		t.Fatalf("adult HA UI should be allowed bedroom_tv_power: %+v", dec)
	}
	snap, _ := mem.HomeSnapshot(ctx, time.Second)
	uiSnap := reg.FilterHomeSnapshotForRole(haUI, domain.RoleAdult, snap)
	if !slices.ContainsFunc(uiSnap.Controllable, func(e homebus.EntitySnapshot) bool { return e.EntityID == "media_player.bedroom_tv" }) {
		t.Fatalf("adult HA UI snapshot should include bedroom_tv")
	}

	// 3. Adult HA UI can discover & control valid long-tail entities (switch.desk_plug, automation.weather_window),
	//    while hard rails STILL block cover, lock, config/disabled entities, and denied_write_patterns.
	resOther := reg.Execute(ctx, haUI, adult, tools.ToolCall{
		CallID:    "u1",
		Name:      "ha_query_extra",
		Arguments: json.RawMessage(`{"category":"controllable_other"}`),
	})
	if resOther.IsError || !strings.Contains(resOther.Output, "switch.desk_plug") || !strings.Contains(resOther.Output, "automation.weather_window") {
		t.Fatalf("expected controllable_other to include valid switches/automations, got %s", resOther.Output)
	}
	for _, blocked := range []string{"switch.panel_relay_1", "switch.indicator_cfg", "switch.disabled_plug", "cover.living_blind", "lock.front_door"} {
		if strings.Contains(resOther.Output, blocked) {
			t.Fatalf("controllable_other leaked protected/invalid entity %s: %s", blocked, resOther.Output)
		}
	}

	if dec := guard.EvaluateServiceCall(ctx, haUI, adult, homebus.ServiceCall{Domain: "switch", Service: "turn_on", EntityIDs: []string{"switch.desk_plug"}}); !dec.Allowed || dec.RuleID != "allow.ha_ui_valid_entity" {
		t.Fatalf("adult HA UI should control switch.desk_plug: %+v", dec)
	}
	if dec := guard.EvaluateServiceCall(ctx, haUI, adult, homebus.ServiceCall{Domain: "automation", Service: "turn_on", EntityIDs: []string{"automation.weather_window"}}); !dec.Allowed {
		t.Fatalf("adult HA UI should toggle automation.weather_window: %+v", dec)
	}
	for _, call := range []homebus.ServiceCall{
		{Domain: "cover", Service: "open_cover", EntityIDs: []string{"cover.living_blind"}},
		{Domain: "lock", Service: "unlock", EntityIDs: []string{"lock.front_door"}},
		{Domain: "switch", Service: "turn_on", EntityIDs: []string{"switch.panel_relay_1"}},
		{Domain: "switch", Service: "turn_on", EntityIDs: []string{"switch.indicator_cfg"}},
		{Domain: "switch", Service: "turn_on", EntityIDs: []string{"switch.disabled_plug"}},
	} {
		if dec := guard.EvaluateServiceCall(ctx, haUI, adult, call); dec.Allowed {
			t.Fatalf("adult HA UI must deny %+v, got %+v", call, dec)
		}
	}

	// 4. Child even on HA UI CANNOT bypass room scope or control valid long-tail entities.
	if dec := guard.EvaluateServiceCall(ctx, haUI, child, homebus.ServiceCall{Domain: "switch", Service: "turn_on", EntityIDs: []string{"switch.desk_plug"}}); dec.Allowed {
		t.Fatalf("child on HA UI must be denied switch.desk_plug")
	}
	if dec := guard.EvaluateServiceCall(ctx, haUI, child, homebus.ServiceCall{Domain: "media_player", Service: "volume_up", EntityIDs: []string{"media_player.bedroom_tv"}}); dec.Allowed {
		t.Fatalf("child on HA UI must be denied bedroom_tv")
	}
}
