package e2e

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/brain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/llm"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/memory"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/node"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/scheduler"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/tools"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/transport/habridge"
)

const coverScript = "operate_interlocked_cover"

func TestExampleConfigsAndMalformedApprovedScriptFailsStartup(t *testing.T) {
	results := acceptanceArtifact(t, []string{"unmodified example configs", "additionalProperties omitted", `nested type "strnig"`})
	h := newTestHub(t)
	mode := sqlValue[string](t, h, `PRAGMA journal_mode`)
	results["journal_mode"] = mode
	if mode != "wal" {
		t.Fatalf("expected SQLite WAL mode, got %q", mode)
	}
	for _, tc := range []struct {
		name        string
		breakSchema func(map[string]any)
	}{
		{"missing_additional_properties", func(schema map[string]any) { delete(schema, "additionalProperties") }},
		{"invalid_type", func(schema map[string]any) {
			schema["properties"] = map[string]any{"subject_key": map[string]any{"type": "strnig"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadExamples(t)
			tc.breakSchema(cfg.HAPolicy.ApprovedScripts[coverScript].Parameters)
			guard, err := tools.NewHAGuard(cfg.HAPolicy, h.home)
			results[tc.name] = fmt.Sprint(err)
			if guard != nil || err == nil || !strings.Contains(err.Error(), `approved_scripts["`+coverScript+`"].parameters`) {
				t.Fatalf("malformed script must stop startup with an error naming its schema: guard=%v, err=%v", guard, err)
			}
		})
	}
}

func TestHAGuardRoleRoomIntersectionAndSchemas(t *testing.T) {
	type guardCase struct{ Name, Node, Member, Tool, Args, Rule string }
	cases := []guardCase{}
	for _, invalid := range []struct{ domain, service, entity string }{
		{"lock", "unlock", "lock.front_door"}, {"cover", "open_cover", "cover.living_curtain"},
		{"camera", "turn_on", "camera.hall"}, {"alarm_control_panel", "alarm_disarm", "alarm_control_panel.home"},
		{"hassio", "host_shutdown", "hassio.host"}, {"update", "install", "update.example"},
	} {
		cases = append(cases, guardCase{invalid.domain, sofa, adult, "ha_call_service", switchArgs(invalid.domain, invalid.service, invalid.entity), "deny.global_denied_domain"})
	}
	const lightLiving = `{"domain":"light","service":"turn_on","entity_ids":["light.living_main"],"data":{"brightness_pct":40}}`
	const climate = `{"domain":"climate","service":"set_temperature","entity_ids":["climate.living_main"],"data":{"temperature":23}}`
	lightKids := switchArgs("light", "turn_on", "light.kids_main")
	lightStudy := switchArgs("light", "turn_on", "light.study_main")
	const script = `{"script_name":"operate_interlocked_cover","arguments":{"subject_key":"curtain_living_main","action":"open"}}`
	cases = append(cases,
		guardCase{"wildcard", sofa, adult, "ha_call_service", switchArgs("light", "turn_on", "all"), "deny.wildcard_target"},
		guardCase{"raw_area", sofa, adult, "ha_call_service", `{"domain":"light","service":"turn_on","entity_ids":["light.living_main"],"data":{"area_id":"study"}}`, "deny.raw_area_or_device_target"},
		guardCase{"senior_climate_inheritance", sofa, senior, "ha_call_service", climate, "allow.service_call"},
		guardCase{"senior_light_inheritance", sofa, senior, "ha_call_service", lightLiving, "allow.service_call"},
		guardCase{"senior_brightness_bounds", sofa, senior, "ha_call_service", strings.Replace(lightLiving, "40", "150", 1), "deny.param_out_of_bounds"},
		guardCase{"unenrolled_public_light", sofa, "", "ha_call_service", lightLiving, "allow.service_call"},
		guardCase{"unenrolled_public_climate", sofa, "", "ha_call_service", climate, "deny.role_service_not_allowed"},
		guardCase{"unenrolled_outside_room", sofa, "", "ha_call_service", lightStudy, "deny.outside_current_room"},
		guardCase{"unenrolled_child_room_light", kids, "", "ha_call_service", lightKids, "deny.room_privacy_mismatch"},
		guardCase{"unenrolled_child_room_fan", kids, "", "ha_call_service", switchArgs("fan", "turn_on", "fan.kids_main"), "deny.room_privacy_mismatch"},
		guardCase{"child_own_room", kids, child, "ha_call_service", lightKids, "allow.service_call"},
		guardCase{"child_outside_room", kids, child, "ha_call_service", lightLiving, "deny.outside_current_room"},
		guardCase{"child_public_room", sofa, child, "ha_call_service", lightLiving, "deny.room_privacy_mismatch"},
		guardCase{"adult_script", sofa, adult, "ha_run_approved_script", script, "allow.approved_script"},
		guardCase{"senior_script", sofa, senior, "ha_run_approved_script", script, "allow.approved_script"},
		guardCase{"script_unknown_field", sofa, adult, "ha_run_approved_script", strings.Replace(script, `"action":"open"`, `"action":"open","bypass":true`, 1), "deny.script_schema_invalid"},
		guardCase{"script_bad_enum", sofa, adult, "ha_run_approved_script", strings.Replace(script, `"open"`, `"force"`, 1), "deny.script_schema_invalid"},
		guardCase{"child_script", kids, child, "ha_run_approved_script", script, "deny.script_role_denied"},
		guardCase{"unenrolled_script", sofa, "", "ha_run_approved_script", script, "deny.script_role_denied"},
	)
	results := acceptanceArtifact(t, map[string]any{"guard_calls": cases, "overrides_removed_in_second_hub": []string{"child", "unenrolled"}})
	h := newTestHub(t)
	if _, ok := h.cfg.HAPolicy.RoleOverrides[domain.RoleSenior]; ok {
		t.Fatal("senior inheritance fixture unexpectedly has a senior override")
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			call := tools.ToolCall{CallID: tc.Name, Name: tc.Tool, Arguments: json.RawMessage(tc.Args)}
			result, calls, audits := h.executeAudited(t, tc.Node, tc.Member, call)
			results[tc.Name] = map[string]any{"result": result, "ha_calls": calls, "tool_audits": audits}
			denied := strings.HasPrefix(tc.Rule, "deny.")
			if result.Denied != denied || result.IsError != denied || result.RuleID != tc.Rule {
				t.Fatalf("result = %+v, want denied=%t rule=%s", result, denied, tc.Rule)
			}
			if len(audits) != 1 || audits[0].Allowed == denied || audits[0].ToolName != tc.Tool || audits[0].CallID != tc.Name || audits[0].RuleID != tc.Rule {
				t.Fatalf("incorrect persisted guard decision: %+v", audits)
			}
			if denied {
				if len(calls) != 0 {
					t.Fatalf("denied command reached HA: %+v", calls)
				}
				return
			}
			if len(calls) != 1 {
				t.Fatalf("allowed command reached HA %d times", len(calls))
			}
			switch calls[0].Domain {
			case "light":
				target := "light.living_main"
				if tc.Node == kids {
					target = "light.kids_main"
				}
				if fmt.Sprint(calls[0].Data["transition"]) != "0.5" || calls[0].Service != "turn_on" ||
					!slices.Equal(calls[0].EntityIDs, []string{target}) {
					t.Fatalf("light actuation lost its target or required transition: %+v", calls[0])
				}
			case "climate":
				if calls[0].Service != "set_temperature" || !slices.Equal(calls[0].EntityIDs, []string{"climate.living_main"}) || fmt.Sprint(calls[0].Data["temperature"]) != "23" {
					t.Fatalf("incorrect climate actuation: %+v", calls[0])
				}
			case "script":
				if calls[0].Service != "interlock_execute" || calls[0].Data["subject_key"] != "curtain_living_main" || calls[0].Data["action"] != "open" {
					t.Fatalf("incorrect approved script execution: %+v", calls[0])
				}
			default:
				t.Fatalf("unexpected HA domain: %+v", calls[0])
			}
		})
	}

	t.Run("missing_restricted_overrides_still_converse", func(t *testing.T) {
		const reply = "I can still help you with a question."
		h := newTestHub(t, hubOptions{
			configure: func(cfg *config.Bundle) {
				delete(cfg.HAPolicy.RoleOverrides, domain.RoleChild)
				delete(cfg.HAPolicy.RoleOverrides, domain.RoleUnenrolled)
			},
			rounds: []llm.ScriptedRound{
				toolRound(callItem("guest-actuation", "ha_call_service", lightLiving)), textRound(reply),
				toolRound(callItem("child-actuation", "ha_call_service", lightKids)), textRound(reply),
			},
		})
		for _, who := range []struct{ node, member string }{{sofa, ""}, {kids, child}} {
			wake, err := h.nodes.ClaimWake(h.ctx, node.WakeClaim{NodeID: who.node, SpeechRMSdB: -20, NoiseFloordB: -40})
			must(t, err)
			if !wake.Won || wake.LeaseID == "" {
				t.Fatalf("restricted speaker could not obtain a wake lease: %+v", wake)
			}
			in := h.directInput(t, who.node, who.member, "Can you turn on this light?", "")
			in.LeaseID = wake.LeaseID
			turn := h.run(t, in)
			h.nodes.ReleaseLease(wake.LeaseID)
			clauses := turn.eventsOf(brain.EventTextClause)
			audits, err := h.db.ListToolAuditsByTurn(h.ctx, turn.audit.TurnID)
			must(t, err)
			results["missing_override_"+who.node] = map[string]any{"wake": wake, "clauses": clauses, "tool_audits": audits}
			if len(clauses) != 1 || clauses[0].Text != reply || len(audits) != 1 || audits[0].Allowed || audits[0].RuleID != "deny.restricted_role_missing_override" {
				t.Fatalf("wake must enable speech, not actuation: clauses=%+v audits=%+v", clauses, audits)
			}
		}
		if calls := h.home.RecordedCalls(); len(calls) != 0 {
			t.Fatalf("missing restricted override leaked actuation: %+v", calls)
		}
		for _, req := range h.model.Requests() {
			for _, tool := range req.Tools {
				if tool.Name == "ha_call_service" || tool.Name == "ha_run_approved_script" {
					t.Fatalf("advertised actuation with no restricted override: %s", tool.Name)
				}
			}
		}
	})
}

func TestMemoryPrivacyIsolationAndPrivateWriteHandoff(t *testing.T) {
	const (
		normalFact   = "prefers chamomile"
		privateFact  = "private drawer marker"
		otherFact    = "other member marker"
		roomFact     = "study has a reading lamp"
		houseFact    = "household sorts recycling"
		privateUser  = "私下记住银行保险箱密码位置"
		neutralUser  = "请把这条备忘记下来"
		privateReply = "已保存测试专用的虚构位置。"
		privateSaved = "虚构保险箱位置标记"
		neutralSaved = "仅工具指定私密的标记"
		handoff      = "继续刚才的话题"
		normalUser   = "我们讨论一下天文望远镜"
		normalReply  = "望远镜使用测试镜片。"
		fresh        = "今天天气怎么样"
	)
	seeds := []struct {
		Node, Member string
		Write        memory.MemoryWrite
	}{
		{study, adult, memory.MemoryWrite{Scope: domain.ScopeMember, OwnerID: adult, Sensitivity: domain.SensitivityNormal, Content: normalFact}},
		{study, adult, memory.MemoryWrite{Scope: domain.ScopeMember, OwnerID: adult, Sensitivity: domain.SensitivityPrivate, Content: privateFact}},
		{study, otherAdult, memory.MemoryWrite{Scope: domain.ScopeMember, OwnerID: otherAdult, Sensitivity: domain.SensitivityNormal, Content: otherFact}},
		{study, adult, memory.MemoryWrite{Scope: domain.ScopeRoom, OwnerID: "study", Sensitivity: domain.SensitivityNormal, Content: roomFact}},
		{study, adult, memory.MemoryWrite{Scope: domain.ScopeHousehold, OwnerID: "household", Sensitivity: domain.SensitivityNormal, Content: houseFact}},
	}
	results := acceptanceArtifact(t, map[string]any{"memory_seeds": seeds, "private_requests": []string{neutralUser, privateUser}, "handoff": handoff, "normal_turn": normalUser, "fresh_turn": fresh})
	t.Run("fact_and_session_owner_visibility", func(t *testing.T) {
		h := newTestHub(t)
		for _, seed := range seeds {
			h.seedFact(t, seed.Node, seed.Member, seed.Write)
		}
		const conv = "mixed-owner-fixture"
		for idx, seed := range []struct {
			owner, marker string
			sensitivity   domain.Sensitivity
		}{
			{adult, "adult normal session", domain.SensitivityNormal}, {adult, "adult private session", domain.SensitivityPrivate},
			{otherAdult, "other member session", domain.SensitivityNormal},
		} {
			must(t, h.memory.AppendSessionTurn(h.ctx, memory.SessionTurn{
				HubConversationID: conv, TurnIndex: idx, RoomID: "study", NodeID: study,
				SpeakerKind: domain.IdentityIdentified, MemberID: seed.owner, Sensitivity: seed.sensitivity, UserText: seed.marker,
			}))
		}
		for _, tc := range []struct {
			name, node, member string
			facts, room, turns []string
			private            bool
		}{
			{"owner_private", study, adult, []string{normalFact, privateFact}, []string{roomFact}, []string{"adult normal session", "adult private session"}, true},
			{"owner_public", sofa, adult, []string{normalFact}, nil, []string{"adult normal session"}, false},
			{"different_owner", study, otherAdult, []string{otherFact}, []string{roomFact}, []string{"other member session"}, false},
			{"unenrolled", study, "", nil, []string{roomFact}, nil, false},
		} {
			p := h.assemble(t, tc.node, tc.member, conv, "show my notes")
			var recent []string
			for _, turn := range p.RecentTurns {
				recent = append(recent, turn.UserText)
			}
			facts := slices.Clone(p.MemberFacts)
			slices.Sort(facts)
			results[tc.name] = p
			if !slices.Equal(facts, tc.facts) || !slices.Equal(p.RoomFacts, tc.room) || !slices.Equal(p.HouseholdFacts, []string{houseFact}) || !slices.Equal(recent, tc.turns) || p.ReadPrivate != tc.private {
				t.Errorf("%s: misplaced or missing facts or session turns: %+v", tc.name, p)
			}
		}
	})

	t.Run("private_tool_write_cannot_hand_off", func(t *testing.T) {
		privateSave := func(id, text string) llm.ScriptedRound {
			return toolRound(callItem(id, "memory_save", fmt.Sprintf(`{"scope":"member","sensitivity":"private","content":%q}`, text)))
		}
		h := newTestHub(t, hubOptions{rounds: []llm.ScriptedRound{
			privateSave("neutral-save", neutralSaved), textRound(privateReply),
			privateSave("explicit-save", privateSaved), textRound(privateReply), textRound("请说明想继续的话题。"),
		}})
		// The first transcript contains no private keyword and no prior private rows.
		// Its session must still become private because the tool touched private memory.
		for _, transcript := range []string{neutralUser, privateUser} {
			turn := h.run(t, h.directInput(t, study, adult, transcript, ""))
			sensitivity := sqlValue[string](t, h, `SELECT sensitivity FROM session_turns WHERE hub_conversation_id = ?`, turn.audit.HubConversationID)
			results[transcript] = sensitivity
			if sensitivity != "private" {
				t.Fatalf("private memory save left %q session sensitivity for %q", sensitivity, transcript)
			}
		}
		if n := sqlValue[int](t, h, `SELECT count(*) FROM memories WHERE active = 1 AND scope = 'member'
			AND scope_owner_id = 'adult_1' AND sensitivity = 'private' AND content IN (?, ?)`, neutralSaved, privateSaved); n != 2 {
			t.Fatalf("memory_save persisted %d of two private member rows", n)
		}
		packet := h.assemble(t, sofa, adult, "new-public-chat", handoff)
		if len(packet.RecentTurns) != 0 || len(packet.MemberFacts) != 0 || packet.ReadPrivate {
			t.Fatalf("public cross-room handoff exposed private data: %+v", packet)
		}
		h.run(t, h.directInput(t, sofa, adult, handoff, ""))
		reqs := h.model.Requests()
		if len(reqs) != 5 {
			t.Fatalf("expected two tool rounds plus a public turn, got %d requests", len(reqs))
		}
		public := reqs[4]
		results["public_handoff_input"] = public.Input
		if len(public.Input) != 1 || !strings.HasSuffix(public.Input[0].Content, handoff) || strings.Contains(public.Instructions, privateSaved) || strings.Contains(public.Instructions, neutralSaved) {
			t.Fatalf("private data reached the public model request: %+v", public)
		}
	})

	t.Run("only_explicit_handoff_of_normal_turn", func(t *testing.T) {
		h := newTestHub(t, hubOptions{rounds: []llm.ScriptedRound{textRound(normalReply), textRound("好的，继续。"), textRound("今天晴朗。")}})
		studyTurn := h.run(t, h.directInput(t, study, adult, normalUser, ""))
		if got := sqlValue[string](t, h, `SELECT sensitivity FROM session_turns WHERE hub_conversation_id = ?`, studyTurn.audit.HubConversationID); got != "normal" {
			t.Fatalf("normal session sensitivity = %q", got)
		}
		if p := h.assemble(t, sofa, otherAdult, "other-owner-handoff", handoff); len(p.RecentTurns) != 0 {
			t.Fatalf("cross-room handoff captured another member's turn: %+v", p.RecentTurns)
		}
		p := h.assemble(t, sofa, adult, "new-normal-chat", handoff)
		if len(p.RecentTurns) != 1 || p.RecentTurns[0].HubConversationID != studyTurn.audit.HubConversationID {
			t.Fatalf("explicit request did not retrieve the earlier study turn: %+v", p.RecentTurns)
		}
		h.run(t, h.directInput(t, sofa, adult, handoff, ""))
		h.run(t, h.directInput(t, sofa, adult, fresh, ""))
		reqs := h.model.Requests()
		if len(reqs) != 3 {
			t.Fatalf("expected three generations, got %d", len(reqs))
		}
		results["explicit_normal_handoff_input"] = reqs[1].Input
		results["fresh_chat_input"] = reqs[2].Input
		if in := reqs[1].Input; len(in) != 3 || in[0].Role != "user" || in[0].Content != normalUser || in[1].Role != "assistant" || in[1].Content != normalReply || !strings.HasSuffix(in[2].Content, handoff) {
			t.Fatalf("normal history did not reach the model on explicit handoff: %+v", in)
		}
		if in := reqs[2].Input; len(in) != 1 || !strings.HasSuffix(in[0].Content, fresh) {
			t.Fatalf("fresh request should have no prior conversation: %+v", in)
		}
	})
}

func TestConversationIsolationAndContinuationVerified(t *testing.T) {
	const question = "Which color do you prefer?"
	const reply = "Thanks, I understand."
	results := acceptanceArtifact(t, map[string]any{
		"ha_conversation_ids": []string{"chat-A", "chat-B", "stock-chat"},
		"direct_principals":   []string{adult, otherAdult}, "model_question": question,
		"direct_initiators": []string{"WakeClaim", "FollowUpStart"},
	})
	t.Run("HA_UI_chat_slots_and_stock_satellite", func(t *testing.T) {
		h := newTestHub(t, hubOptions{
			rounds:   []llm.ScriptedRound{textRound(question), textRound(question), textRound(reply), textRound(question), textRound(question)},
			curation: []string{"[]", "[]", "[]"},
		})
		s := h.httpServer(t)
		send := func(label, chatID, nodeID, member, transcript string, wantContinue bool) wireTurn {
			in := habridge.TurnRequest{TurnID: label, HAConversationID: chatID, HAUserID: haUser(member),
				NodeID: nodeID, ContinuationVerified: true, Transcript: transcript}
			done := wireOutcome(t, streamTurn(t, s, in), wantContinue)
			results[label] = done
			if done.TurnID != label {
				t.Fatalf("turn ID = %q, want %q", done.TurnID, label)
			}
			return done
		}
		a := send("ui-a-first", "chat-A", "", adult, "Help me choose a paint color.", true)
		b := send("ui-b-first", "chat-B", "", adult, "Help me choose a curtain color.", true)
		aNext := send("ui-a-follow-up", "chat-A", "", adult, "Blue for the paint.", false)
		if a.Conversation == b.Conversation || aNext.Conversation != a.Conversation {
			t.Fatalf("UI conversations crossed or got lost: A=%+v B=%+v A-follow-up=%+v", a, b, aNext)
		}
		if first, fresh, next := h.sessionIndex(t, a.Conversation, "Help me choose a paint color."),
			h.sessionIndex(t, b.Conversation, "Help me choose a curtain color."),
			h.sessionIndex(t, a.Conversation, "Blue for the paint."); first != 0 || fresh != 0 || next != 1 {
			t.Fatalf("UI session indexes = %d, %d, %d; want 0, 0, 1", first, fresh, next)
		}
		reqs := h.model.Requests()
		if len(reqs) != 3 || len(reqs[1].Input) != 1 || len(reqs[2].Input) != 3 || reqs[2].Input[0].Content != "Help me choose a paint color." {
			t.Fatalf("UI model histories did not follow chat ownership: %+v", reqs)
		}
		if member := sqlValue[string](t, h, `SELECT member_id FROM turn_audit WHERE turn_id = ?`, a.TurnID); member != adult {
			t.Fatalf("authenticated UI mapped to member %q", member)
		}

		stock := send("stock-first", "stock-chat", sofa, "", "Choose a color.", false)
		stockAgain := send("stock-fresh", "stock-chat", sofa, "", "Red today.", false)
		if stockAgain.Conversation == stock.Conversation || h.sessionIndex(t, stockAgain.Conversation, "Red today.") != 0 {
			t.Fatalf("stock satellite reused a conversation despite lacking a verified initiator: %+v %+v", stock, stockAgain)
		}
		firstAt, err := store.ParseTime(sqlValue[string](t, h, `SELECT created_at FROM turn_audit WHERE turn_id = ?`, stock.TurnID))
		must(t, err)
		secondAt, err := store.ParseTime(sqlValue[string](t, h, `SELECT created_at FROM turn_audit WHERE turn_id = ?`, stockAgain.TurnID))
		must(t, err)
		elapsed := secondAt.Sub(firstAt)
		results["stock_gap_ms"] = elapsed.Milliseconds()
		if elapsed < 0 || elapsed >= time.Second {
			t.Fatalf("stock negative control must be consecutive within one second, got %s", elapsed)
		}
	})

	t.Run("direct_principal_change_and_explicit_initiators", func(t *testing.T) {
		h := newTestHub(t, hubOptions{rounds: []llm.ScriptedRound{
			textRound(question), textRound(reply), textRound(question), textRound(question), textRound(reply), textRound(reply),
		}})
		first := h.run(t, h.directInput(t, sofa, adult, "First speaker asks about paint.", ""))
		first.continued(t, true)
		old := first.audit.HubConversationID
		change := h.run(t, h.directInput(t, sofa, otherAdult, "Second speaker answers red.", old))
		if change.audit.HubConversationID == old || h.sessionIndex(t, change.audit.HubConversationID, "Second speaker answers red.") != 0 {
			t.Fatalf("new principal inherited the other speaker's conversation: %+v", change.audit)
		}
		source := h.run(t, h.directInput(t, sofa, adult, "Choose a color for my desk.", ""))
		source.continued(t, true)
		follow := h.run(t, h.directInput(t, sofa, adult, "Blue for my desk.", source.audit.HubConversationID))
		follow.continued(t, true)
		if follow.audit.HubConversationID != source.audit.HubConversationID ||
			h.sessionIndex(t, follow.audit.HubConversationID, "Blue for my desk.") != 1 {
			t.Fatalf("matching FollowUpStart did not reuse the armed conversation: %+v %+v", source.audit, follow.audit)
		}

		freshIn := h.directInput(t, sofa, adult, "A new wake, not an answer.", "")
		freshIn.HubConversationID = source.audit.HubConversationID // Correlation alone cannot turn WakeClaim into FollowUpStart.
		fresh := h.run(t, freshIn)
		stale := h.run(t, h.directInput(t, sofa, adult, "A stale FollowUpStart.", source.audit.HubConversationID))
		results["direct_ids"] = []string{old, change.audit.HubConversationID, source.audit.HubConversationID,
			follow.audit.HubConversationID, fresh.audit.HubConversationID, stale.audit.HubConversationID}
		if fresh.audit.HubConversationID == source.audit.HubConversationID || stale.audit.HubConversationID == source.audit.HubConversationID ||
			stale.audit.HubConversationID == fresh.audit.HubConversationID ||
			h.sessionIndex(t, fresh.audit.HubConversationID, freshIn.Transcript) != 0 ||
			h.sessionIndex(t, stale.audit.HubConversationID, "A stale FollowUpStart.") != 0 {
			t.Fatalf("WakeClaim did not clear the armed slot: fresh=%+v stale=%+v", fresh.audit, stale.audit)
		}
	})
}

func TestServerDerivedMemoryWriteForgetAndCurationBounds(t *testing.T) {
	const publicCuration = `[
		{"scope":"member","owner_id":"adult_1","sensitivity":"private","content":"illegal private candidate"},
		{"scope":"member","owner_id":"adult_1","sensitivity":"normal","content":"allowed public preference","supersedes_content":"original private fact"},
		{"scope":"member","owner_id":"adult_2","sensitivity":"normal","content":"illegal other owner candidate"}
	]`
	const childCuration = `[
		{"scope":"member","owner_id":"child_1","sensitivity":"normal","content":"new child's preference","supersedes_content":"original child fact"},
		{"scope":"household","owner_id":"household","sensitivity":"normal","content":"illegal household candidate"}
	]`
	const playbackCuration = `[{"scope":"member","owner_id":"adult_1","sensitivity":"normal","content":"verified playback preference"}]`
	results := acceptanceArtifact(t, map[string]any{
		"model_curation_candidates": []json.RawMessage{json.RawMessage(publicCuration), json.RawMessage(childCuration), json.RawMessage(playbackCuration)},
		"playback_statuses":         []brain.PlaybackStatus{brain.PlaybackCancelled, brain.PlaybackConfirmedCompleted},
	})
	h := newTestHub(t, hubOptions{
		rounds:   []llm.ScriptedRound{textRound("Noted."), textRound("Noted.")},
		curation: []string{publicCuration, childCuration, playbackCuration},
	})
	enqueue := func(nodeID, member, id string) {
		t.Helper()
		profile, speaker := h.actor(t, nodeID, member, id)
		h.memory.EnqueueCuration(memory.CompletedTurn{
			TurnID: id, HubConversationID: id + "-conversation", Node: profile, Speaker: speaker,
			WriteAuthority: speaker.Policy.WriteAuthority, UserText: "I prefer a different option now.",
			AssistantText: "Understood.", TurnSensitivity: domain.SensitivityNormal, CompletedAt: time.Now(),
		})
		waitCuration(t, h)
	}
	_, guest := h.actor(t, sofa, "", "guest")
	guestWrite := memory.MemoryWrite{Scope: domain.ScopeHousehold, OwnerID: "household", Sensitivity: domain.SensitivityNormal, Content: "unauthorized guest fact"}
	_, saveErr := h.memory.CommitExplicit(h.ctx, guest.Policy.WriteAuthority, guestWrite)
	forgot, forgetErr := h.memory.Forget(h.ctx, guest.Policy.WriteAuthority, "fact")
	enqueue(sofa, "", "guest")
	guestRows := sqlValue[int](t, h, `SELECT count(*) FROM memories`)
	results["guest"] = map[string]any{"save_error": fmt.Sprint(saveErr), "forget_error": fmt.Sprint(forgetErr), "rows": guestRows}
	if !errors.Is(saveErr, memory.ErrUnauthorizedWrite) || !errors.Is(forgetErr, memory.ErrUnauthorizedWrite) || forgot != 0 || guestRows != 0 {
		t.Fatalf("guest memory authority was not empty: save=%v forget=%v forgotten=%d rows=%d", saveErr, forgetErr, forgot, guestRows)
	}
	privateID := h.seedFact(t, study, adult, memory.MemoryWrite{Scope: domain.ScopeMember, OwnerID: adult, Sensitivity: domain.SensitivityPrivate, Content: "original private fact"})
	privateUpdated := sqlValue[string](t, h, `SELECT updated_at FROM memories WHERE id = ?`, privateID)
	enqueue(sofa, adult, "public-curation")
	var privateActive int
	var privateContent, privateSensitivity, updated string
	must(t, h.db.SQL().QueryRowContext(h.ctx, `SELECT active, content, sensitivity, updated_at FROM memories WHERE id = ?`, privateID).
		Scan(&privateActive, &privateContent, &privateSensitivity, &updated))
	unauthorized := sqlValue[int](t, h, `SELECT count(*) FROM memories WHERE scope_owner_id = 'adult_2' OR content = 'illegal private candidate'`)
	allowed := sqlValue[int](t, h, `SELECT count(*) FROM memories WHERE source_turn_id = 'public-curation'
		AND content = 'allowed public preference' AND scope_owner_id = 'adult_1' AND active = 1 AND supersedes_id IS NULL`)
	results["public_curation"] = map[string]any{"private_active": privateActive, "private_content": privateContent, "unauthorized_rows": unauthorized, "allowed_rows": allowed}
	if privateActive != 1 || privateContent != "original private fact" || privateSensitivity != "private" || updated != privateUpdated || unauthorized != 0 || allowed != 1 {
		t.Fatalf("public curation crossed privacy/owner boundaries or dropped the allowed fact: %v", results["public_curation"])
	}
	_, publicAdult := h.actor(t, sofa, adult, "")
	_, otherWriteErr := h.memory.CommitExplicit(h.ctx, publicAdult.Policy.WriteAuthority, memory.MemoryWrite{
		Scope: domain.ScopeMember, OwnerID: otherAdult, Sensitivity: domain.SensitivityNormal, Content: "unauthorized explicit owner",
	})
	deleted, err := h.memory.Forget(h.ctx, publicAdult.Policy.WriteAuthority, "original private fact")
	must(t, err)
	if deleted != 0 || !errors.Is(otherWriteErr, memory.ErrUnauthorizedWrite) {
		t.Fatalf("write/forget crossed owner or sensitivity limits: deleted=%d write_err=%v", deleted, otherWriteErr)
	}
	childID := h.seedFact(t, kids, child, memory.MemoryWrite{Scope: domain.ScopeMember, OwnerID: child, Sensitivity: domain.SensitivityNormal, Content: "original child fact"})
	enqueue(kids, child, "child-curation")
	childActive := sqlValue[int](t, h, `SELECT active FROM memories WHERE id = ?`, childID)
	childNew := sqlValue[int](t, h, `SELECT count(*) FROM memories WHERE source_turn_id = 'child-curation'
		AND scope = 'member' AND scope_owner_id = 'child_1' AND content = 'new child''s preference' AND active = 1 AND supersedes_id IS NULL`)
	childHousehold := sqlValue[int](t, h, `SELECT count(*) FROM memories WHERE scope = 'household'`)
	results["child_curation"] = map[string]int{"original_active": childActive, "new_personal_rows": childNew, "household_rows": childHousehold}
	if childActive != 1 || childNew != 1 || childHousehold != 0 {
		t.Fatalf("child curation crossed scope or superseded a row: %v", results["child_curation"])
	}

	for _, tc := range []struct {
		status brain.PlaybackStatus
		want   int
	}{
		{brain.PlaybackCancelled, 0}, {brain.PlaybackConfirmedCompleted, 1},
	} {
		turn := h.run(t, h.directInput(t, sofa, adult, "I like mint tea.", ""))
		h.brain.AcknowledgePlayback(turn.audit.TurnID, brain.PlaybackOutcome{Status: tc.status})
		waitCuration(t, h)
		persisted := sqlValue[string](t, h, `SELECT playback_status FROM turn_audit WHERE turn_id = ?`, turn.audit.TurnID)
		curated := sqlValue[int](t, h, `SELECT count(*) FROM memories WHERE source_turn_id = ?`, turn.audit.TurnID)
		allPlayback := sqlValue[int](t, h, `SELECT count(*) FROM memories WHERE content = 'verified playback preference' AND active = 1 AND scope = 'member' AND scope_owner_id = 'adult_1'`)
		results[string(tc.status)] = map[string]any{"persisted": persisted, "rows_from_turn": curated, "active_playback_facts": allPlayback}
		if persisted != string(tc.status) || curated != tc.want || allPlayback != tc.want {
			t.Fatalf("curation/playback mismatch for %s: %v", tc.status, results[string(tc.status)])
		}
	}
}

func waitCuration(t *testing.T, h *testHub) {
	t.Helper()
	ctx, cancel := context.WithTimeout(h.ctx, time.Second)
	defer cancel()
	must(t, h.memory.WaitCurationIdle(ctx))
}

func TestResponsesReplayParallelCallsReasoningAndPlaceholderGate(t *testing.T) {
	const opaque = `{"id":"reason-1", "type":"reasoning","encrypted_content":"opaque-test-envelope","summary":[{"type":"summary_text","text":"opaque metadata"}]}`
	const grace = 50 * time.Millisecond
	const slowDuration = 90 * time.Millisecond
	const slowTurnID = "parallel-replay"
	state := callItem("call-state", "ha_get_state", `{"entity_id":"light.living_main"}`)
	clock := callItem("call-time", "schedule_list", `{}`)
	results := acceptanceArtifact(t, map[string]any{"reasoning_item": opaque, "calls": []llm.ResponseItem{state, clock}, "grace_ms": grace.Milliseconds(), "slow_tool_ms": slowDuration.Milliseconds()})
	var reasoning llm.ResponseItem
	must(t, json.Unmarshal([]byte(opaque), &reasoning))
	h := newTestHub(t, hubOptions{rounds: []llm.ScriptedRound{
		toolRound(reasoning, state, clock), textRound("The light is off."),
		toolRound(callItem("call-fast", "schedule_list", `{}`)), textRound("I checked the schedules."),
	}})
	h.brain.SetPlaceholderGrace(grace)
	started, release := make(chan struct{}, 1), make(chan struct{})
	h.home.beforeGetState = func(ctx context.Context, id string) error {
		if id != "light.living_main" {
			return nil
		}
		timer := time.NewTimer(slowDuration)
		defer timer.Stop()
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	ctx, cancel := context.WithTimeout(h.ctx, 2*time.Second)
	defer cancel()
	in := h.directInput(t, sofa, adult, "Check the light and the time.", "")
	in.TurnID = slowTurnID
	stream := h.brain.RunTurn(ctx, in)
	await(t, ctx, started, "slow HA state read")
	// ha_get_state appears first in the batch and is still blocked. The second
	// call must finish without waiting for it, not just be replayed in round 2.
	eventually(t, func() bool {
		return sqlValue[int](t, h, `SELECT count(*) FROM tool_audit WHERE turn_id = ? AND call_id = 'call-time' AND allowed = 1`, slowTurnID) == 1
	}, "parallel time tool result before releasing the HA state read")
	var firstPlaceholder brain.TurnEvent
	for firstPlaceholder.Kind == "" {
		ev := await(t, ctx, stream, "placeholder while the tool is still blocked")
		if ev.Kind == brain.EventPlaceholder {
			firstPlaceholder = ev
		} else if ev.Kind != brain.EventToolStarted {
			t.Fatalf("unexpected event before slow-tool placeholder: %+v", ev)
		}
	}
	close(release)
	slow := collectTurn(t, ctx, stream)
	if slow.audit.GenerationStatus != brain.GenSucceeded || slow.err != nil ||
		firstPlaceholder.PlaceholderKey == "" || firstPlaceholder.Text == "" || len(slow.eventsOf(brain.EventPlaceholder)) != 0 {
		t.Fatalf("expected exactly one nonempty placeholder and successful turn: first=%+v rest=%+v", firstPlaceholder, slow)
	}
	fast := h.run(t, h.directInput(t, sofa, adult, "What time is it?", ""))
	if p := fast.eventsOf(brain.EventPlaceholder); len(p) != 0 {
		t.Fatalf("fast tool emitted a placeholder below its grace: %+v", p)
	}
	reqs := h.model.Requests()
	if len(reqs) != 4 {
		t.Fatalf("wanted two two-round turns, got %d LLM requests", len(reqs))
	}
	replay := reqs[1]
	results["slow_placeholder"] = firstPlaceholder
	results["fast_placeholder_count"] = len(fast.eventsOf(brain.EventPlaceholder))
	results["round_two"] = replay
	if replay.Store || len(replay.Input) != 6 {
		t.Fatalf("stateless replay must have one user message and five replay items: %+v", replay)
	}
	items := replay.Input
	wire, err := items[1].MarshalJSON()
	must(t, err)
	if items[1].Type != "reasoning" || !bytes.Equal(wire, []byte(opaque)) {
		t.Fatalf("opaque reasoning changed in replay: got %s, want %s", wire, opaque)
	}
	for i, call := range []llm.ResponseItem{state, clock} {
		item, output := items[2+i], items[4+i]
		if item.Type != "function_call" || item.CallID != call.CallID || item.Name != call.Name || item.Arguments != call.Arguments ||
			output.Type != "function_call_output" || output.CallID != call.CallID {
			t.Fatalf("function call and result not paired in round 2: %+v %+v", item, output)
		}
	}
	var stateResult homebus.EntityState
	must(t, json.Unmarshal([]byte(items[4].Output), &stateResult))
	if stateResult.EntityID != "light.living_main" || stateResult.State != "off" {
		t.Fatalf("unexpected HA tool replay output: %+v", stateResult)
	}
	var schedResult []any
	must(t, json.Unmarshal([]byte(items[5].Output), &schedResult))
}

func TestSynchronousToolAuditOnMidTurnCancel(t *testing.T) {
	const turnID = "key1-cancel"
	light := switchArgs("light", "turn_on", "light.living_main")
	results := acceptanceArtifact(t, map[string]any{"actuation": json.RawMessage(light), "turn_id": turnID, "cancel_deadline_ms": 250})
	h := newTestHub(t, hubOptions{rounds: []llm.ScriptedRound{toolRound(callItem("accepted-service", "ha_call_service", light))}})
	started := make(chan homebus.ServiceCall, 1)
	h.home.SetServiceHook(func(ctx context.Context, call homebus.ServiceCall) error {
		started <- call
		<-ctx.Done()
		return ctx.Err()
	})
	in := h.directInput(t, sofa, adult, "Turn on the living room light.", "")
	in.TurnID = turnID
	waitCtx, stopWaiting := context.WithTimeout(h.ctx, 2*time.Second)
	defer stopWaiting()
	ctx, cancelTurn := context.WithCancel(waitCtx)
	defer cancelTurn()
	events := h.brain.RunTurn(ctx, in)
	call := await(t, waitCtx, started, "HA to accept the service call")
	results["accepted_call"] = call

	reader, err := sql.Open("sqlite", h.dbPath)
	must(t, err)
	defer closeFixture(t, reader)
	assertDurable := func() {
		t.Helper()
		var allowed int
		var rule string
		must(t, reader.QueryRowContext(waitCtx, `SELECT allowed, rule_id FROM tool_audit
			WHERE turn_id = ? AND call_id = 'accepted-service'`, turnID).Scan(&allowed, &rule))
		results["durable_tool_audit"] = map[string]any{"allowed": allowed, "rule_id": rule}
		if allowed != 1 || rule != "allow.service_call" {
			t.Fatalf("incorrect persisted decision: allowed=%d rule=%q", allowed, rule)
		}
	}
	assertDurable()
	cancelledAt := time.Now()
	cancelTurn()
	finishCtx, stopFinish := context.WithTimeout(waitCtx, 250*time.Millisecond)
	defer stopFinish()
	result := collectTurn(t, finishCtx, events)
	elapsed := time.Since(cancelledAt)
	generation := sqlValue[string](t, h, `SELECT generation_status FROM turn_audit WHERE turn_id = ?`, turnID)
	results["cancel_elapsed_ms"] = elapsed.Milliseconds()
	results["generation_status"] = generation
	if elapsed >= 250*time.Millisecond || generation != "cancelled" || result.audit.GenerationStatus != brain.GenCancelled || !errors.Is(result.err, context.Canceled) {
		t.Fatalf("cancel did not finish promptly with a persisted cancelled audit: elapsed=%s status=%s result=%+v", elapsed, generation, result)
	}
	assertDurable()
}

func TestWakeArbitrationLeasesHeartbeatAndMemberPresenceRouting(t *testing.T) {
	const third = "node_living_entry"
	const tracker = "sensor.adult_1_room"
	const fallback = "notify.mobile_app_adult_1"
	const leaseTTL = time.Second
	const slowTool = 1150 * time.Millisecond
	results := acceptanceArtifact(t, map[string]any{
		"snr_db": [][]float64{{19, 20}, {22, 18}, {18, 19, 20}}, "invalid_snr": "NaN",
		"lease_ttl_ms": leaseTTL.Milliseconds(), "slow_tool_ms": slowTool.Milliseconds(),
		"member_presence": []string{"anonymous living-room occupancy only", tracker + "=study"},
	})
	t.Run("elections_lease_generations_and_presence", func(t *testing.T) {
		h := newTestHub(t, hubOptions{configure: func(cfg *config.Bundle) {
			for i := range cfg.Members.Members {
				m := &cfg.Members.Members[i]
				if m.MemberID == adult {
					m.RoomPresenceEntity, m.FallbackNotifyService = tracker, fallback
				}
			}
			for _, candidate := range cfg.Nodes.Nodes {
				if candidate.NodeID == sofa {
					candidate.NodeID, candidate.AssistEntityID = third, "assist_satellite.node_living_entry"
					cfg.Nodes.Nodes = append(cfg.Nodes.Nodes, candidate)
					break
				}
			}
		}})
		h.nodes.SetNodeOnline(third, false)
		now := time.Date(2026, time.January, 12, 2, 0, 0, 0, time.UTC)
		advance := func(d time.Duration) {
			now = now.Add(d)
			at := now
			h.nodes.SetClock(func() time.Time { return at })
		}
		advance(0)
		claim := func(id string, signal float64, at time.Time) node.WakeClaim {
			return node.WakeClaim{NodeID: id, SpeechRMSdB: -40 + signal, NoiseFloordB: -40, ReceivedAt: at}
		}
		claimOne := func(ctx context.Context, id string, signal float64) node.ElectionResult {
			t.Helper()
			res, err := h.nodes.ClaimWake(ctx, claim(id, signal, now))
			must(t, err)
			return res
		}
		fastCtx, cancelFast := context.WithTimeout(h.ctx, 100*time.Millisecond)
		defer cancelFast()
		single := claimOne(fastCtx, study, 20)
		results["single_node"] = single
		if fastCtx.Err() != nil || !single.Won || single.Reason != "single_node" || single.WinnerNodeID != study ||
			!single.ExpiresAt.Equal(now.Add(30*time.Second)) || !h.nodes.IsLeaseActive(single.LeaseID) {
			t.Fatalf("single node did not win without waiting for an election: %+v", single)
		}
		bad := claimOne(h.ctx, sofa, math.NaN())
		results["nan_claim"] = bad
		if bad.Won || bad.Reason != "invalid_signal" || bad.LeaseID != "" {
			t.Fatalf("invalid SNR entered the ballot: %+v", bad)
		}
		elect := func(label, winner, reason string, claims ...node.WakeClaim) node.ElectionResult {
			t.Helper()
			ballot := h.wakeBallot(t, claims...)
			results[label] = ballot
			for id, res := range ballot {
				if res.WinnerNodeID != winner || res.Won != (id == winner) ||
					(!res.Won && (res.Reason != "lost_election" || res.LeaseID != "")) {
					t.Fatalf("%s: claim by %s got %+v, want winner %s", label, id, res, winner)
				}
			}
			won := ballot[winner]
			if won.Reason != reason || !h.nodes.IsLeaseActive(won.LeaseID) {
				t.Fatalf("%s: wrong winning decision or lease: %+v", label, won)
			}
			return won
		}
		expectBusy := func(label string) {
			t.Helper()
			late := claimOne(h.ctx, dining, 30)
			results[label] = late
			if late.Won || late.Reason != "group_busy" || late.LeaseID != "" {
				t.Fatalf("%s: late claim should not win: %+v", label, late)
			}
		}
		a := elect("tie_band", sofa, "tie_earliest", claim(sofa, 19, now), claim(dining, 20, now.Add(time.Millisecond)))
		expectBusy("active_lease")
		h.nodes.ReleaseLease(a.LeaseID)
		expectBusy("post_release_cooldown")
		advance(501 * time.Millisecond)
		b := elect("clear_margin", sofa, "highest_snr", claim(dining, 18, now), claim(sofa, 22, now.Add(time.Millisecond)))
		h.nodes.ReleaseLease(a.LeaseID)
		if a.LeaseID == b.LeaseID || !h.nodes.IsLeaseActive(b.LeaseID) {
			t.Fatalf("stale release invalidated a new generation: old=%+v new=%+v", a, b)
		}
		h.nodes.DisconnectNode(sofa)
		if h.nodes.IsLeaseActive(b.LeaseID) {
			t.Fatal("disconnect did not immediately relinquish group ownership")
		}
		advance(501 * time.Millisecond) // The cooldown still protects the group against late claims.
		if res := claimOne(h.ctx, dining, 20); !res.Won || res.Reason != "single_node" {
			t.Fatalf("remaining node could not acquire the disconnected peer's group: %+v", res)
		} else {
			h.nodes.ReleaseLease(res.LeaseID)
		}
		h.nodes.SetNodeOnline(sofa, true)
		h.nodes.SetNodeOnline(third, true)
		advance(501 * time.Millisecond)
		// 18 is within 1.5 dB of 19 but not of the global maximum. An
		// iterative pairwise comparison would incorrectly keep the earliest claim.
		elect("three_way_top_band", sofa, "tie_earliest",
			claim(third, 18, now), claim(sofa, 19, now.Add(time.Millisecond)), claim(dining, 20, now.Add(2*time.Millisecond)))

		h.entity("binary_sensor.living_room_occupancy", "living_room", "on", false)
		target := domain.TargetSpec{Scope: "member_presence", TargetID: adult, Priority: "normal"}
		unknown, err := h.nodes.RouteAnnouncement(h.ctx, target)
		must(t, err)
		results["anonymous_occupancy_route"] = unknown
		if len(unknown.Nodes) != 0 || unknown.FallbackNotify != fallback || unknown.Deferred {
			t.Fatalf("anonymous occupancy must not establish the member's presence: %+v", unknown)
		}
		h.entity(tracker, "", "study", false)
		located, err := h.nodes.RouteAnnouncement(h.ctx, target)
		must(t, err)
		results["tracked_member_route"] = located
		if len(located.Nodes) != 1 || located.Nodes[0].NodeID != study || located.FallbackNotify != "" || located.Deferred {
			t.Fatalf("identified member tracker did not route to study: %+v", located)
		}
	})

	t.Run("SSE_heartbeat_during_silent_tool", func(t *testing.T) {
		h := newTestHub(t, hubOptions{
			configure: func(cfg *config.Bundle) {
				for i := range cfg.Nodes.AcousticGroups {
					group := &cfg.Nodes.AcousticGroups[i]
					if group.GroupID == "study" {
						group.LeaseTTLSeconds = 1
					}
				}
			},
			rounds: []llm.ScriptedRound{toolRound(callItem("slow-state", "ha_get_state", `{"entity_id":"light.study_main"}`)), textRound("The study light is off.")},
		})
		s := h.httpServer(t)
		h.brain.SetPlaceholderGrace(2 * time.Second)
		lease, observed := h.silentStateLease(t, leaseTTL, slowTool)
		events := streamTurn(t, s, habridge.TurnRequest{NodeID: study, LeaseID: lease.LeaseID, Transcript: "Is the study light on?"})
		wireOutcome(t, events, false)
		ctx, cancel := context.WithTimeout(h.ctx, time.Second)
		defer cancel()
		o := await(t, ctx, observed, "silent tool lease observations")
		results["silent_tool_lease_observations"] = o
		if o.Expired || o.Samples < 2 || o.ElapsedMS < slowTool.Milliseconds() {
			t.Fatalf("lease was not kept alive throughout a tool longer than its original TTL: %+v", o)
		}
		for _, ev := range events {
			if ev.Kind == brain.EventPlaceholder {
				t.Fatalf("heartbeat scenario must have no audio during the silent tool: %+v", ev)
			}
		}
		eventually(t, func() bool { return !h.nodes.IsLeaseActive(lease.LeaseID) }, "lease to expire after SSE completion")
	})
}

func TestSchedulerPersistenceTimezoneCronRebootAndQuietHours(t *testing.T) {
	base := time.Date(2026, time.January, 12, 0, 0, 0, 0, time.UTC)
	results := acceptanceArtifact(t, map[string]any{"timezone": "Asia/Shanghai", "base_utc": base,
		"reboot_lateness_minutes": []int{2, 10}, "cron": "15 9 * * *", "quiet_start_local": "22:30",
		"event": "binary_sensor.example_contact:off->on"})
	const title = "example timer"
	const msg = "Time to check the timer."
	target := domain.TargetSpec{Scope: "node", TargetID: sofa, Priority: "normal"}
	due := base.Add(time.Minute)
	scheduleArgs := fmt.Sprintf(`{"kind":"one_shot","title":%q,"message":%q,"trigger_at":%q}`, title, msg, due.Format(time.RFC3339))
	h := newTestHub(t, hubOptions{rounds: []llm.ScriptedRound{
		toolRound(callItem("timer", "schedule_create", scheduleArgs)), textRound("The timer is set."),
	}})
	now := base
	h.scheduler.SetClock(func() time.Time { return now })
	h.nodes.SetClock(func() time.Time { return now })
	in := h.directInput(t, sofa, adult, "Please set a one-minute timer.", "")
	id := h.observeScheduleConfirmation(t, in, title, msg, "The timer is set.")
	results["persisted_timer_id"] = id
	tick := func() { t.Helper(); must(t, h.scheduler.Tick(h.ctx)) }
	expectAnnouncement := func(index int, message string, volume int) {
		t.Helper()
		h.expectAnnouncement(t, sofa, index, message, volume)
	}
	status := func(id int64) string { return sqlValue[string](t, h, `SELECT status FROM schedules WHERE id = ?`, id) }
	create := func(spec scheduler.ScheduleSpec) int64 {
		t.Helper()
		return h.createSchedule(t, spec)
	}
	oneShot := func(message string, at time.Time, dest domain.TargetSpec) int64 {
		return create(scheduler.ScheduleSpec{Kind: scheduler.ScheduleOneShot, Title: message, Message: message, TriggerAt: &at, Target: dest})
	}
	nextRun := func(id int64) time.Time {
		t.Helper()
		return h.nextRun(t, id)
	}
	tick()
	if len(h.home.RecordedAnnouncements()) != 0 {
		t.Fatal("one-shot fired before its deadline")
	}
	now = due
	tick()
	expectAnnouncement(0, msg, 100)
	if got := status(id); got != "fired" {
		t.Fatalf("one-shot status = %q", got)
	}
	old := oneShot("expired timer", base.Add(2*time.Minute), target)
	recent := oneShot("recent timer", base.Add(10*time.Minute), target)
	h.restartScheduler(t, func() time.Time { return now })
	now = base.Add(12 * time.Minute)
	tick()
	expectAnnouncement(1, "抱歉稍有延迟，recent timer", 100)
	results["recovered_statuses"] = map[string]string{"recent_timer": status(recent), "expired_timer": status(old)}
	if status(recent) != "fired" || status(old) != "missed" {
		t.Fatalf("reboot recovery statuses: %v", results["recovered_statuses"])
	}

	cron := create(scheduler.ScheduleSpec{Kind: scheduler.ScheduleCron, Title: "daily", Message: "daily reminder", CronExpr: "15 9 * * *", Target: target})
	firstRun := base.Add(75 * time.Minute) // 09:15 in Shanghai is 01:15 UTC.
	if got := nextRun(cron); !got.Equal(firstRun) {
		t.Fatalf("first cron occurrence = %s, want %s", got, firstRun)
	}
	now = firstRun
	tick()
	expectAnnouncement(2, "daily reminder", 100)
	next := nextRun(cron)
	results["cron_after_fire"] = next
	if !next.Equal(firstRun.Add(24*time.Hour)) || status(cron) != "active" {
		t.Fatalf("cron was not rescheduled for the next local day: %s; %s", next, status(cron))
	}

	now = base.Add(15 * time.Hour) // 23:00 local.
	oneShot("quiet reminder", now, target)
	tick()
	expectAnnouncement(3, "quiet reminder", 25)
	h.home.noAttenuation = true
	deferred := oneShot("defer without attenuation", now, target)
	urgentTarget := target
	urgentTarget.Priority = "urgent"
	urgent := oneShot("urgent reminder", now, urgentTarget)
	tick()
	expectAnnouncement(4, "urgent reminder", 100)
	quietEnd := base.Add(23*time.Hour + 30*time.Minute) // 07:30 the next local morning.
	results["deferred_retry"] = nextRun(deferred)
	if status(deferred) != "active" || !nextRun(deferred).Equal(quietEnd) || status(urgent) != "fired" {
		t.Fatal("quiet hours did not safely defer normal playback or bypass attenuation for urgent playback")
	}

	now = quietEnd
	event := create(scheduler.ScheduleSpec{Kind: scheduler.ScheduleHAEvent, Title: "contact", Message: "The contact opened.",
		EventRule: &scheduler.EventRule{EntityID: "binary_sensor.example_contact", FromState: "off", ToState: "on"}, Target: target})
	h.startScheduler(t)
	expectAnnouncement(5, "defer without attenuation", 100)
	h.home.EmitEvent(homebus.Event{EventType: "state_changed", EntityID: "binary_sensor.example_contact", OldState: "unknown", NewState: "on"})
	h.home.EmitEvent(homebus.Event{EventType: "state_changed", EntityID: "binary_sensor.example_contact", OldState: "off", NewState: "on"})
	eventually(t, func() bool {
		return sqlValue[int](t, h, `SELECT count(*) FROM schedules WHERE id = ? AND last_run_at IS NOT NULL AND next_run_at IS NULL`, event) == 1
	}, "matching HA event to persist its delivery")
	expectAnnouncement(6, "The contact opened.", 100)
	results["announcements"] = h.home.RecordedAnnouncements()
}

func TestHABridgeHTTPSSESecurityWAVAndIngressUI(t *testing.T) {
	const uncached = "An uncached synthesis request."
	const reply = "Would you like to continue?"
	results := acceptanceArtifact(t, map[string]any{
		"security_cases":       []string{"forged ingress", "trusted ingress management", "trusted ingress turn without bearer", "bearer turn"},
		"prefer_local_intents": []bool{true, false}, "uncached_text": uncached, "synthetic_audio": "24 kHz stereo PCM16, 240 frames",
	})
	var trusted atomic.Bool
	h := newTestHub(t, hubOptions{
		bridge:   func(deps *habridge.Deps) { deps.IsTrustedIngressPeer = func(string) bool { return trusted.Load() } },
		rounds:   []llm.ScriptedRound{textRound(reply), textRound(reply)},
		curation: []string{"[]"},
	})
	server := h.httpServer(t)
	checkBridgePipelineSafety(t, h, server, results)
	forged := request(t, server, http.MethodGet, "/api/v1/nodes", nil, false, true)
	readBody(t, forged, http.StatusUnauthorized)
	trusted.Store(true)
	management := request(t, server, http.MethodGet, "/api/v1/nodes", nil, false, true)
	var profiles []domain.NodeProfile
	must(t, json.Unmarshal(readBody(t, management, http.StatusOK), &profiles))
	if !slices.ContainsFunc(profiles, func(p domain.NodeProfile) bool { return p.NodeID == study && p.RoomID == "study" }) {
		t.Fatalf("trusted Ingress did not return configured nodes: %+v", profiles)
	}
	adult1User := haUser(adult)
	turn := habridge.TurnRequest{TurnID: "bearer-sse", HAUserID: adult1User, HAConversationID: "ha-ui",
		ContinuationVerified: true, Transcript: "Are you ready?"}
	deniedTurn := request(t, server, http.MethodPost, "/api/v1/turn/stream", turn, false, true)
	readBody(t, deniedTurn, http.StatusUnauthorized)
	results["security_statuses"] = []int{forged.StatusCode, management.StatusCode, deniedTurn.StatusCode}
	results["audio"] = h.checkBridgeAudio(t, server, uncached)

	stock := habridge.TurnRequest{TurnID: "stock-injected-user", HAUserID: adult1User, SatelliteID: "assist_satellite.node_living_sofa",
		HAConversationID: "stock-chat", ContinuationVerified: true, Transcript: "Are you ready, satellite?"}
	results["stock_sse_events"] = checkBridgeTurn(t, h, server, stock, domain.IdentityUnenrolled, "", reply, false)
	route, err := h.nodes.RouteAnnouncement(h.ctx, domain.TargetSpec{Scope: "member_presence", TargetID: adult})
	must(t, err)
	results["stock_member_presence"] = route
	if len(route.Nodes) != 0 || !route.Deferred {
		t.Fatalf("stock satellite falsely established member presence: %+v", route)
	}
	results["ui_sse_events"] = checkBridgeTurn(t, h, server, turn, domain.IdentityIdentified, adult, reply, true)
	ui := request(t, server, http.MethodGet, "/", nil, false, false)
	html := readBody(t, ui, http.StatusOK)
	if !strings.HasPrefix(ui.Header.Get("Content-Type"), "text/html") || !bytes.Contains(html, []byte("./api/v1/health")) {
		t.Fatal("Ingress root did not serve the embedded dashboard with a relative health URL")
	}
	results["ui_status"] = ui.StatusCode
}

func TestFollowUpTrailingSentenceAndSameNodeRewakeContinuity(t *testing.T) {
	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			cfg.Hub.Memory.SameNodeWindowSeconds = 120
		},
		rounds: []llm.ScriptedRound{
			textRound("除了主卧，还开着的有书房风扇灯和客厅射灯。"),
			textRound("您是想关掉书房的灯，还是都关了？说一声我就办。"),
			textRound("Which light?"), textRound("Please name the room."), textRound("Okay."),
		},
	})
	// First wake: statement (no follow-up).
	first := h.run(t, h.directInput(t, sofa, adult, "除了主卧，还有哪个灯开着？", ""))
	first.continued(t, false)

	// Immediate second wake on the same satellite (fresh conv_id): must receive prior turn context,
	// AND a reply containing "？" followed by a reassuring sentence must still arm follow-up.
	second := h.run(t, h.directInput(t, sofa, adult, "把他们都关了。", ""))
	second.continued(t, true)
	h.run(t, h.directInput(t, sofa, "", "A guest asks about a light.", ""))
	h.run(t, h.directInput(t, sofa, "", "Another guest.", ""))
	h.run(t, h.directInput(t, sofa, otherAdult, "Hello from a different member.", ""))
	reqs := h.model.Requests()
	if len(reqs) != 5 {
		t.Fatalf("expected five completed requests, got %d", len(reqs))
	}
	for _, req := range reqs[2:] {
		if len(req.Input) != 1 {
			t.Fatalf("a fresh wake inherited another speaker's session: %+v", req.Input)
		}
	}
	if len(reqs[1].Input) != 3 || reqs[1].Input[0].Content != "除了主卧，还有哪个灯开着？" {
		t.Fatalf("same-node re-wake missed prior turn history: %+v", reqs[1].Input)
	}
}

func TestDynamicSatelliteAreaPersistedToAuditAndMemory(t *testing.T) {
	h := newTestHub(t, hubOptions{
		rounds: []llm.ScriptedRound{textRound("好的，主卧灯已关。")},
	})
	// Seed a room fact under study; sofa is statically configured as living_room,
	// then reassigned dynamically to study via Home Assistant's live HomeSnapshot.
	h.seedFact(t, study, adult, memory.MemoryWrite{
		Scope: domain.ScopeRoom, OwnerID: "study",
		Sensitivity: domain.SensitivityNormal, Content: "study_unique_room_note",
	})
	h.home.SetSnapshot(&homebus.HomeSnapshot{
		CapturedAt: time.Now(),
		Areas:      []homebus.AreaInfo{{AreaID: "study", Name: "书房"}},
		SatelliteAreas: map[string]homebus.AreaInfo{
			sofa: {AreaID: "study", Name: "书房"},
		},
	})
	turn := h.run(t, h.directInput(t, sofa, adult, "把灯关了", ""))
	if turn.audit.RoomID != "study" {
		t.Fatalf("expected TurnAudit.RoomID=study, got %+v", turn.audit)
	}
	audits, err := h.db.ListTurnAudits(h.ctx, 5)
	must(t, err)
	if len(audits) == 0 || audits[0].RoomID != "study" {
		t.Fatalf("expected persisted turn_audit.room_id=study, got %+v", audits)
	}
	if gotRoom := sqlValue[string](t, h, `SELECT room_id FROM session_turns ORDER BY id DESC LIMIT 1`); gotRoom != "study" {
		t.Fatalf("expected session_turns.room_id=study, got %q", gotRoom)
	}
	reqs := h.model.Requests()
	if len(reqs) != 1 || !strings.Contains(reqs[0].Instructions, "study_unique_room_note") {
		t.Fatalf("expected dynamic room memory from study in prompt instructions: %+v", reqs)
	}
	if !strings.Contains(reqs[0].Input[0].Content, "study") {
		t.Fatalf("expected dynamic current area in user header: %q", reqs[0].Input[0].Content)
	}
	// Verify /api/v1/nodes overlays the live HA area too.
	server := h.httpServer(t)
	res := request(t, server, http.MethodGet, "/api/v1/nodes", nil, true, false)
	var profiles []domain.NodeProfile
	must(t, json.Unmarshal(readBody(t, res, http.StatusOK), &profiles))
	if !slices.ContainsFunc(profiles, func(p domain.NodeProfile) bool { return p.NodeID == sofa && p.RoomID == "study" }) {
		t.Fatalf("expected /api/v1/nodes to overlay live HA area study for %s: %+v", sofa, profiles)
	}
}

func TestThinkingPlaceholderAfterASRGraceAndToolCancellation(t *testing.T) {
	const grace = 120 * time.Millisecond
	c1 := callItem("c1", "ha_get_state", `{"entity_id":"light.study_main"}`)
	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			cfg.Hub.Speech.Placeholder.ThinkingGraceMS = int(grace.Milliseconds())
			cfg.Hub.Speech.Placeholder.GraceMS = 80
			cfg.Hub.Speech.Placeholder.Phrases["thinking"] = "稍等。"
		},
		rounds: []llm.ScriptedRound{
			// Turn 1: slow Round 1 (240ms > 120ms thinkingGrace) returning a tool call, followed by Round 2.
			{Delay: 240 * time.Millisecond, OutputItems: []llm.ResponseItem{c1}},
			textRound("书房灯是关着的。"),
			// Turn 2: fast Round 1 (0ms < 120ms) returning a tool call, then slow Round 2 (240ms).
			toolRound(callItem("c2", "ha_get_state", `{"entity_id":"light.study_main"}`)),
			{Delay: 240 * time.Millisecond, TextDeltas: []string{"还是关着的。"}},
		},
	})

	// Turn 1: thinking fires once after 120ms; no duplicate tool placeholder fires later.
	t1 := h.run(t, h.directInput(t, study, adult, "书房灯开着吗？", ""))
	p1 := t1.eventsOf(brain.EventPlaceholder)
	if len(p1) != 1 || p1[0].PlaceholderKey != "thinking" || p1[0].Text != "稍等。" {
		t.Fatalf("Turn 1 expected single thinking placeholder, got %+v", p1)
	}
	if t1.audit.PlaceholderKey != "thinking" || t1.audit.TTFAMS >= 220 {
		t.Fatalf("Turn 1 expected early thinking TTFA < 220ms, got %+v", t1.audit)
	}

	// Turn 2: tool call arrived before 120ms, so thinking must be cancelled and NOT play during slow Round 2.
	t2 := h.run(t, h.directInput(t, study, adult, "再看一次呢？", ""))
	if p2 := t2.eventsOf(brain.EventPlaceholder); len(p2) != 0 {
		t.Fatalf("Turn 2 expected no thinking placeholder once Round 1 returned a tool call early, got %+v", p2)
	}
}

func TestBatchServiceCallPartialFailureIsolatesFailedEntity(t *testing.T) {
	results := writeArtifact(t, "multi-entity batch turn_off isolates one failing entity without binary-search tool loops", map[string]any{})

	h := newTestHub(t, hubOptions{
		rounds: []llm.ScriptedRound{
			toolRound(callItem("c1", "ha_call_service", `{"domain":"light","service":"turn_off","entity_ids":["light.living_main","light.study_main"],"data":{"transition":0.5}}`)),
			textRound("客厅灯已关，书房灯暂时没响应。"),
		},
	})
	h.home.SetEntity(homebus.EntityState{EntityID: "light.living_main", State: "on", AreaID: "living_room"}, true)
	h.home.SetEntity(homebus.EntityState{EntityID: "light.study_main", State: "on", AreaID: "study"}, true)

	// Simulate HA Core behavior: batch fails when light.study_main errors, even though light.living_main already turned off.
	h.home.SetServiceHook(func(_ context.Context, call homebus.ServiceCall) error {
		if slices.Contains(call.EntityIDs, "light.living_main") {
			h.home.SetEntity(homebus.EntityState{EntityID: "light.living_main", State: "off", AreaID: "living_room"}, true)
		}
		if slices.Contains(call.EntityIDs, "light.study_main") {
			return errors.New("HA POST /services/light/turn_off returned HTTP 500: device offline")
		}
		return nil
	})

	res := h.run(t, h.directInput(t, sofa, adult, "关掉所有灯", ""))
	if res.err != nil {
		t.Fatalf("turn failed: %v", res.err)
	}
	// Verify the tool output passed back to the LLM explicitly separated succeeded vs failed in one turn.
	reqs := h.model.Requests()
	if len(reqs) < 2 {
		t.Fatalf("expected 2 LLM rounds, got %d", len(reqs))
	}
	var toolOut string
	for _, item := range reqs[1].Input {
		if item.Type == "function_call_output" && item.CallID == "c1" {
			toolOut = item.Output
		}
	}
	var parsed struct {
		OK        bool              `json:"ok"`
		Succeeded []string          `json:"succeeded"`
		Failed    map[string]string `json:"failed"`
	}
	must(t, json.Unmarshal([]byte(toolOut), &parsed))
	if parsed.OK {
		t.Fatalf("expected ok=false on partial failure, got %s", toolOut)
	}
	if !slices.Equal(parsed.Succeeded, []string{"light.living_main"}) {
		t.Fatalf("expected succeeded=[light.living_main], got %+v", parsed.Succeeded)
	}
	if _, ok := parsed.Failed["light.study_main"]; !ok {
		t.Fatalf("expected failed to identify light.study_main, got %+v", parsed.Failed)
	}
	results["tool_output"] = parsed
}
