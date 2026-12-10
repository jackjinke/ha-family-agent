package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/brain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/identity"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/llm"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/memory"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/node"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/tools"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/transport/habridge"
	"gopkg.in/yaml.v3"
)

func writeArtifact(t *testing.T, contract string, fixture any) map[string]any {
	t.Helper()
	return acceptanceArtifact(t, map[string]any{"security_contract": contract, "fixture": fixture})
}

func checkBridgePipelineSafety(t *testing.T, h *testHub, server *httptest.Server, results map[string]any) {
	t.Helper()
	for _, local := range []bool{true, false} {
		h.home.SetPipelines([]homebus.PipelineInfo{{ID: "example", Name: "Example Assist", ConversationEngine: "conversation.ha_family_agent", PreferLocalIntents: local}})
		health := readBody(t, request(t, server, http.MethodGet, "/api/v1/health", nil, false, false), http.StatusOK)
		var response struct {
			Safety struct {
				Healthy  *bool    `json:"healthy"`
				Warnings []string `json:"warnings"`
			} `json:"pipeline_safety"`
		}
		must(t, json.Unmarshal(health, &response))
		results[fmt.Sprintf("prefer_local_intents_%t", local)] = json.RawMessage(health)
		if response.Safety.Healthy == nil || *response.Safety.Healthy == local ||
			(local && !strings.Contains(strings.Join(response.Safety.Warnings, "\n"), "prefer_local_intents")) ||
			(!local && len(response.Safety.Warnings) != 0) {
			t.Fatalf("incorrect health for prefer_local_intents=%t: %s", local, health)
		}
	}
}

func checkBridgeTurn(t *testing.T, h *testHub, server *httptest.Server, in habridge.TurnRequest, wantKind domain.IdentityKind, wantMember, reply string, wantContinue bool) []wireEvent {
	t.Helper()
	events := streamTurn(t, server, in)
	done := wireOutcome(t, events, wantContinue)
	assertTextClause(t, events, reply)
	var status, transcript, conversation, kind, member string
	must(t, h.db.SQL().QueryRowContext(h.ctx, `SELECT generation_status, transcript, hub_conversation_id, speaker_kind, COALESCE(member_id, '')
		FROM turn_audit WHERE turn_id = ?`, in.TurnID).Scan(&status, &transcript, &conversation, &kind, &member))
	if done.TurnID != in.TurnID || status != "succeeded" || transcript != in.Transcript || conversation != done.Conversation || kind != string(wantKind) || member != wantMember {
		t.Fatalf("incorrect SSE or turn audit for %s: SSE=%+v; status=%s transcript=%q conversation=%s kind=%s member=%q",
			in.TurnID, done, status, transcript, conversation, kind, member)
	}
	return events
}

func TestBridgeFailsClosedWhenAPITokenUnset(t *testing.T) {
	endpoints := []string{"turn/stream", "stt", "tts", "wake/claim"}
	results := writeArtifact(t, "missing bearer token configuration does not authorize data-plane operations", map[string]any{
		"token_configured": false, "protected_endpoints": endpoints, "ingress_header": []bool{false, true},
	})
	var trusted atomic.Bool
	h := newTestHub(t, hubOptions{bridge: func(deps *habridge.Deps) {
		deps.APIToken = ""
		deps.IsTrustedIngressPeer = func(string) bool { return trusted.Load() }
	}})
	s := h.httpServer(t)
	untrusted := request(t, s, http.MethodGet, "/api/v1/nodes", nil, false, true)
	readBody(t, untrusted, http.StatusUnauthorized)
	trusted.Store(true)
	for _, endpoint := range endpoints {
		for _, ingress := range []bool{false, true} {
			res := request(t, s, http.MethodPost, "/api/v1/"+endpoint, nil, false, ingress)
			results[fmt.Sprintf("%s_ingress_%t", endpoint, ingress)] = res.StatusCode
			readBody(t, res, http.StatusUnauthorized)
		}
		// A nonempty bearer supplied by the client is not a configured credential.
		readBody(t, request(t, s, http.MethodPost, "/api/v1/"+endpoint, nil, true, true), http.StatusUnauthorized)
	}
	management := request(t, s, http.MethodGet, "/api/v1/nodes", nil, false, true)
	readBody(t, management, http.StatusOK)
	trusted.Store(false)
	health := request(t, s, http.MethodGet, "/api/v1/health", nil, false, false)
	readBody(t, health, http.StatusOK)
	results["trusted_nodes_status"] = management.StatusCode
	results["untrusted_nodes_status"] = untrusted.StatusCode
	results["unauthenticated_health_status"] = health.StatusCode
}

func TestHAGuardHonorsExplicitEmptyOverrides(t *testing.T) {
	const overlay = `role_overrides:
  adult:
    allowed_services: {}
  senior:
    allowed_room_privacy: []
`
	results := writeArtifact(t, "explicitly empty unrestricted-role allowlists never inherit", overlay)
	var decoded struct {
		RoleOverrides map[domain.Role]config.RoleOverrideConfig `yaml:"role_overrides"`
	}
	must(t, yaml.Unmarshal([]byte(overlay), &decoded))
	h := newTestHub(t, hubOptions{configure: func(cfg *config.Bundle) {
		for role, override := range decoded.RoleOverrides {
			cfg.HAPolicy.RoleOverrides[role] = override
		}
	}})
	h.entity("fan.living_main", "living_room", "off", true)
	h.entity("media_player.living_main", "living_room", "playing", true)
	for _, who := range []struct{ member, rule string }{{adult, "deny.role_service_not_allowed"}, {senior, "deny.room_privacy_mismatch"}} {
		profile, speaker := h.actor(t, sofa, who.member, "")
		defs := h.registry.Definitions(profile, speaker.Policy)
		if slices.ContainsFunc(defs, func(d tools.ToolDef) bool { return d.Name == "ha_call_service" }) {
			t.Fatalf("empty override still advertised ha_call_service for %s", who.member)
		}
		for _, service := range []struct{ domain, name string }{{"light", "turn_on"}, {"climate", "turn_off"}, {"fan", "turn_on"}, {"media_player", "media_pause"}} {
			id := who.member + "-" + service.domain
			call := tools.ToolCall{CallID: id, Name: "ha_call_service", Arguments: json.RawMessage(switchArgs(service.domain, service.name, service.domain+".living_main"))}
			result, calls, audits := h.executeAudited(t, sofa, who.member, call)
			results[id] = map[string]any{"tool_result": result, "ha_calls": calls, "tool_audits": audits}
			if !result.Denied || result.RuleID != who.rule || len(calls) != 0 || len(audits) != 1 || audits[0].Allowed || audits[0].RuleID != who.rule {
				t.Fatalf("%s empty override allowed an actuation or recorded the wrong decision: %v", id, results[id])
			}
		}
	}
}

func TestUnenrolledConfiguredMemoryScopesAndMemberRevocationPersistence(t *testing.T) {
	const roomFact = "study supplies are in the green bin"
	const householdFact = "example household stores spare paper in a cabinet"
	results := writeArtifact(t, "unenrolled memory visibility and revocations survive configuration seeding", map[string]any{
		"allowed_memory_scopes": []string{"room"}, "room_fact": roomFact, "household_fact": householdFact,
		"revoked_member": adult, "new_role": domain.RoleChild,
	})
	h := newTestHub(t, hubOptions{configure: func(cfg *config.Bundle) {
		cfg.Members.UnenrolledPolicy.AllowedMemoryScopes = []domain.MemoryScope{domain.ScopeRoom}
	}})
	h.seedFact(t, study, adult, memory.MemoryWrite{Scope: domain.ScopeRoom, OwnerID: "study", Content: roomFact, Sensitivity: domain.SensitivityNormal})
	h.seedFact(t, study, adult, memory.MemoryWrite{Scope: domain.ScopeHousehold, OwnerID: "household", Content: householdFact, Sensitivity: domain.SensitivityNormal})
	identified := h.assemble(t, study, adult, "fresh-member", "where are the supplies")
	guest := h.assemble(t, study, "", "fresh-guest", "where are the supplies")
	results["identified_packet"] = identified
	results["unenrolled_packet"] = guest
	if !slices.Equal(identified.HouseholdFacts, []string{householdFact}) || !slices.Equal(guest.RoomFacts, []string{roomFact}) ||
		len(guest.HouseholdFacts) != 0 || len(guest.MemberFacts) != 0 || guest.ReadPrivate {
		t.Fatalf("room-only guest visibility failed: identified=%+v guest=%+v", identified, guest)
	}

	original, ok, err := h.identity.GetMember(h.ctx, adult)
	must(t, err)
	if !ok || !original.Active || original.Role != domain.RoleAdult || original.HAUserID != haUser(adult) {
		t.Fatalf("missing active YAML-seeded adult: %+v", original)
	}
	updated := original
	updated.Role, updated.Active = domain.RoleChild, false
	must(t, h.identity.UpsertMember(h.ctx, updated))
	reloaded := identity.NewStoreResolver(h.db, h.cfg.Members)
	must(t, reloaded.SeedFromConfig(h.ctx))
	persisted, ok, err := reloaded.GetMember(h.ctx, adult)
	must(t, err)
	profile, _ := h.actor(t, study, "", "")
	speaker := reloaded.Resolve(h.ctx, identity.IdentityInput{Node: profile, HAUserID: haUser(adult)})
	results["member_before"] = original
	results["member_after_reseed"] = persisted
	results["revoked_user_resolution"] = speaker
	if !ok || persisted.Active || persisted.Role != domain.RoleChild || speaker.Kind != domain.IdentityUnenrolled || speaker.MemberID != "" {
		t.Fatalf("config reseed restored revoked privileges: member=%+v resolved=%+v", persisted, speaker)
	}
}

func TestExplicitHandoffRejectsOrdinaryMediaCommands(t *testing.T) {
	const original = "What should I plant in the window box?"
	const answer = "Try a compact basil plant."
	const explicit = "continue our conversation"
	const chineseMedia = "播放刚才那个视频"
	const chineseVideoResume = "继续我们刚才没看完的视频"
	const chineseExplicit = "继续我们刚才的对话"
	ordinary := []string{"play the previous track", "pick up milk", chineseMedia, chineseVideoResume}
	results := writeArtifact(t, "only explicit conversation references replay cross-room sessions", map[string]any{
		"origin_room": "study", "destination_room": "living_room", "source_turn": original,
		"explicit": explicit, "chinese_explicit": chineseExplicit, "ordinary": ordinary,
	})
	h := newTestHub(t, hubOptions{rounds: []llm.ScriptedRound{
		textRound(answer), textRound("We can continue."),
		textRound("Playing."), textRound("Noted."), textRound("正在播放。"), textRound("继续播放视频。"),
	}})
	h.run(t, h.directInput(t, study, adult, original, ""))
	packet := h.assemble(t, sofa, adult, "fresh-chinese-media-command", chineseMedia)
	results["chinese_media_recent_turns"] = packet.RecentTurns
	if len(packet.RecentTurns) != 0 {
		t.Fatalf("Chinese media command pulled prior study turns: %+v", packet.RecentTurns)
	}
	videoPacket := h.assemble(t, sofa, adult, "fresh-chinese-video-resume", chineseVideoResume)
	results["chinese_video_resume_recent_turns"] = videoPacket.RecentTurns
	if len(videoPacket.RecentTurns) != 0 {
		t.Fatalf("Chinese video resume command pulled prior study turns: %+v", videoPacket.RecentTurns)
	}
	chinesePacket := h.assemble(t, sofa, adult, "fresh-chinese-explicit-handoff", chineseExplicit)
	results["chinese_explicit_recent_turns"] = chinesePacket.RecentTurns
	if len(chinesePacket.RecentTurns) != 1 || chinesePacket.RecentTurns[0].UserText != original || chinesePacket.RecentTurns[0].AssistantText != answer {
		t.Fatalf("Chinese explicit handoff lost the study conversation: %+v", chinesePacket.RecentTurns)
	}
	h.run(t, h.directInput(t, sofa, adult, explicit, ""))
	for _, command := range ordinary {
		h.run(t, h.directInput(t, sofa, adult, command, ""))
	}
	requests := h.model.Requests()
	if len(requests) != 2+len(ordinary) {
		t.Fatalf("expected %d model requests, got %d", 2+len(ordinary), len(requests))
	}
	positive := requests[1].Input
	results["explicit_prompt"] = positive
	if len(positive) != 3 || positive[0].Role != "user" || positive[0].Content != original ||
		positive[1].Role != "assistant" || positive[1].Content != answer || !strings.HasSuffix(positive[2].Content, explicit) {
		t.Fatalf("explicit handoff lost the study conversation: %+v", positive)
	}
	for i, command := range ordinary {
		input := requests[i+2].Input
		results[command] = input
		if len(input) != 1 || input[0].Role != "user" || !strings.HasSuffix(input[0].Content, command) {
			t.Fatalf("ordinary command %q replayed prior conversation: %+v", command, input)
		}
	}
}

func TestPrivateTurnPreventsMemorySaveDowngrade(t *testing.T) {
	const prior = "violet marker in the example notebook"
	const prompt = "Please remember my choice."
	const args = `{"scope":"household","sensitivity":"normal","content":"violet notebook choice"}`
	results := writeArtifact(t, "a model cannot downgrade private context into shared household memory", map[string]any{
		"prior_private_fact": prior, "user_transcript": prompt, "model_arguments": json.RawMessage(args),
	})
	h := newTestHub(t, hubOptions{rounds: []llm.ScriptedRound{
		toolRound(callItem("attempt-downgrade", "memory_save", args)), textRound("I couldn't save that as a household fact."),
	}})
	h.seedFact(t, study, adult, memory.MemoryWrite{Scope: domain.ScopeMember, OwnerID: adult, Content: prior, Sensitivity: domain.SensitivityPrivate})
	turn := h.run(t, h.directInput(t, study, adult, prompt, ""))
	requests := h.model.Requests()
	if len(requests) != 2 || !strings.Contains(requests[0].Instructions, prior) {
		t.Fatal("fixture did not expose the private fact to the model in the private room")
	}
	audit, err := h.db.ListToolAuditsByTurn(h.ctx, turn.audit.TurnID)
	must(t, err)
	household := sqlValue[int](t, h, `SELECT count(*) FROM memories WHERE scope = 'household'`)
	sensitivity := sqlValue[string](t, h, `SELECT sensitivity FROM session_turns WHERE hub_conversation_id = ?`, turn.audit.HubConversationID)
	results["tool_audit"] = audit
	results["household_rows"] = household
	results["session_sensitivity"] = sensitivity
	if len(audit) != 1 || audit[0].Allowed || audit[0].RuleID != "deny.private_scope_violation" || audit[0].CallID != "attempt-downgrade" ||
		household != 0 || sensitivity != "private" {
		t.Fatalf("private turn was downgraded: audits=%+v household_rows=%d session_sensitivity=%s", audit, household, sensitivity)
	}
}

func TestMiMoChatCompletionsProtocolAndWAVNormalization(t *testing.T) {
	const placeholderKey = "checking_info"
	const phrase = "我帮你查一下。"
	const transcript = "测试语音"
	const apiKey = "mimo-fixture"
	inputWAV := wavFixture(16000, 1, 4)
	providerWAV := wavFixture(24000, 2, 240)
	wantASR := fmt.Sprintf(`{"model":"mimo-v2.5-asr","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":%q,"format":"wav"}}]}],"asr_options":{"language":"zh"},"stream":false}`,
		"data:audio/wav;base64,"+base64.StdEncoding.EncodeToString(inputWAV))
	wantTTS := fmt.Sprintf(`{"model":"mimo-v2.5-tts","messages":[{"role":"assistant","content":%q}],"audio":{"format":"wav","voice":"mimo_default"},"stream":false}`, phrase)
	results := writeArtifact(t, "MiMo chat completions codecs and warmed Placeholder bypass", map[string]any{
		"asr_body": json.RawMessage(wantASR), "tts_body": json.RawMessage(wantTTS), "tts_response_audio_format": "24 kHz stereo PCM16, 240 frames",
	})
	type exchange struct {
		Method, Path, ContentType string
		Authorized                bool
		Body                      json.RawMessage
	}
	observed := make(chan exchange, 4)
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		body, err := io.ReadAll(io.LimitReader(r.Body, 16<<10))
		if err != nil || !json.Valid(body) {
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		select {
		case observed <- exchange{r.Method, r.URL.RequestURI(), r.Header.Get("Content-Type"), r.Header.Get("Authorization") == "Bearer "+apiKey, body}:
		default:
			http.Error(w, "unexpected extra request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, "  "+transcript+"  ")
		case 2:
			fmt.Fprintf(w, `{"choices":[{"message":{"audio":{"data":%q}}}]}`, base64.StdEncoding.EncodeToString(providerWAV))
		default:
			http.Error(w, "cache hit must not contact MiMo", http.StatusBadRequest)
		}
	}))
	t.Cleanup(s.Close)
	cache := t.TempDir()
	provider := speech.NewMiMoProviderWithCacheDir(config.SpeechConfig{
		BaseURL: s.URL + "/", Placeholder: config.PlaceholderConfig{Phrases: map[string]string{placeholderKey: phrase}},
	}, apiKey, s.Client(), cache)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	seenText, err := provider.Transcribe(ctx, inputWAV[44:], "zh-CN")
	must(t, err)
	if seenText != transcript {
		t.Fatalf("transcript = %q, want %q", seenText, transcript)
	}
	cold, hit, err := provider.SynthesizeWithCacheStatus(ctx, phrase, "normal")
	must(t, err)
	if hit {
		t.Fatal("uncached synthesis reported a Placeholder hit")
	}
	pcm := validateWAV(t, cold)
	if len(pcm) != 320 {
		t.Fatalf("normalized 10 ms clip has %d PCM bytes, want 320", len(pcm))
	}
	for i := 0; i < len(pcm); i += 2 {
		if sample := binary.LittleEndian.Uint16(pcm[i:]); sample != 2000 {
			t.Fatalf("normalized sample %d = %d, want channel average 2000", i/2, sample)
		}
	}
	for i, want := range []string{wantASR, wantTTS} {
		got := await(t, ctx, observed, "MiMo chat completion request")
		results[got.Path+fmt.Sprintf("#%d", i+1)] = got
		var wantJSON, gotJSON any
		must(t, json.Unmarshal([]byte(want), &wantJSON))
		must(t, json.Unmarshal(got.Body, &gotJSON))
		if got.Method != http.MethodPost || got.Path != "/chat/completions" || got.ContentType != "application/json" || !got.Authorized || !reflect.DeepEqual(gotJSON, wantJSON) {
			t.Fatalf("unexpected MiMo request #%d: %+v; wanted body %s", i+1, got, want)
		}
	}
	// Simulate a preexisting content-addressed disk cache: warming it must use no
	// network and normalize cached playback to the same format as the fresh completion.
	cacheFile := speech.PlaceholderCacheFilename(placeholderKey, "mimo-v2.5-tts", "mimo_default", phrase)
	must(t, os.WriteFile(filepath.Join(cache, cacheFile), providerWAV, 0o600))
	must(t, provider.WarmPlaceholders(ctx))
	cached, hit, err := provider.SynthesizeWithCacheStatus(ctx, phrase, "normal")
	must(t, err)
	results["cached_hit"] = hit
	results["total_http_calls"] = calls.Load()
	results["normalized_pcm_bytes"] = len(pcm)
	if !hit || !bytes.Equal(cached, cold) || calls.Load() != 2 {
		t.Fatalf("warmed phrase did not serve identical normalized audio offline: hit=%t calls=%d", hit, calls.Load())
	}
	// Changing the phrase text must invalidate the old filename on disk (no stale replay).
	if gotFile := speech.PlaceholderCacheFilename(placeholderKey, "mimo-v2.5-tts", "mimo_default", "新的提示语"); gotFile == cacheFile {
		t.Fatalf("expected changed placeholder phrase to produce a distinct cache filename, both were %q", gotFile)
	}
}

func TestLeaseLossCancelsRunningTurn(t *testing.T) {
	const slowTool = 1500 * time.Millisecond
	const maxCancel = 800 * time.Millisecond
	results := writeArtifact(t, "revoked wake ownership cancels silent generation and stale leases reject new turns", map[string]any{
		"group_ttl_ms": 1000, "slow_tool_ms": slowTool.Milliseconds(), "cancel_deadline_ms": maxCancel.Milliseconds(), "node": study,
	})
	h := newTestHub(t, hubOptions{
		configure: useOneSecondStudyLease,
		rounds: []llm.ScriptedRound{
			toolRound(callItem("silent-state", "ha_get_state", `{"entity_id":"light.study_main"}`)), textRound("The study light is off."),
		},
	})
	h.brain.SetPlaceholderGrace(2 * time.Second)
	s := h.httpServer(t)
	started, toolFinished := make(chan struct{}, 1), make(chan error, 1)
	h.home.beforeGetState = func(ctx context.Context, _ string) error {
		timer := time.NewTimer(slowTool)
		defer timer.Stop()
		started <- struct{}{}
		select {
		case <-ctx.Done():
			toolFinished <- ctx.Err()
			return ctx.Err()
		case <-timer.C:
			toolFinished <- nil
			return nil
		}
	}
	claim := func() node.ElectionResult {
		t.Helper()
		lease, err := h.nodes.ClaimWake(h.ctx, node.WakeClaim{NodeID: study, SpeechRMSdB: -20, NoiseFloordB: -40})
		must(t, err)
		if ttl, ok := h.nodes.LeaseTTL(lease.LeaseID); !lease.Won || !ok || ttl != time.Second {
			t.Fatalf("fixture failed to issue a 1 s lease: %+v TTL=%s", lease, ttl)
		}
		return lease
	}
	lease := claim()
	in := habridge.TurnRequest{TurnID: "lease-revocation", NodeID: study, LeaseID: lease.LeaseID, Transcript: "Is the study light on?"}
	resp := request(t, s, http.MethodPost, "/api/v1/turn/stream", in, true, false)
	startedCtx, cancelStarted := context.WithTimeout(h.ctx, time.Second)
	defer cancelStarted()
	await(t, startedCtx, started, "slow tool to start under the lease")
	if !h.nodes.IsLeaseActive(lease.LeaseID) {
		t.Fatal("lease expired before the disconnect stimulus")
	}
	revokedAt := time.Now()
	h.nodes.DisconnectNode(study)
	cancelCtx, cancel := context.WithTimeout(h.ctx, maxCancel)
	defer cancel()
	toolErr := await(t, cancelCtx, toolFinished, "lease renewal failure to cancel the tool")
	sse := readBody(t, resp, http.StatusOK)
	elapsed := time.Since(revokedAt)
	results["revocation_elapsed_ms"] = elapsed.Milliseconds()
	results["tool_error"] = fmt.Sprint(toolErr)
	results["sse_until_cancellation"] = string(sse)
	if !errors.Is(toolErr, context.Canceled) || elapsed >= maxCancel || bytes.Contains(sse, []byte("event: text_clause")) {
		t.Fatalf("revoked lease did not stop the turn promptly: %s, tool=%v SSE=%s", elapsed, toolErr, sse)
	}
	eventually(t, func() bool {
		return sqlValue[string](t, h, `SELECT generation_status FROM turn_audit WHERE turn_id = ?`, in.TurnID) == string(brain.GenCancelled)
	}, "cancelled generation audit after lease revocation")
	results["generation_status"] = string(brain.GenCancelled)

	in.TurnID = "revoked-lease"
	invalid := request(t, s, http.MethodPost, "/api/v1/turn/stream", in, true, false)
	readBody(t, invalid, http.StatusConflict)
	h.nodes.SetNodeOnline(study, true)
	future := time.Now().Add(time.Second)
	h.nodes.SetClock(func() time.Time { return future })
	expiries := claim()
	h.nodes.SetClock(func() time.Time { return expiries.ExpiresAt.Add(time.Nanosecond) })
	in.TurnID, in.LeaseID = "expired-lease", expiries.LeaseID
	expired := request(t, s, http.MethodPost, "/api/v1/turn/stream", in, true, false)
	readBody(t, expired, http.StatusConflict)
	results["revoked_status"] = invalid.StatusCode
	results["expired_status"] = expired.StatusCode
	if n := sqlValue[int](t, h, `SELECT count(*) FROM turn_audit WHERE turn_id IN ('revoked-lease', 'expired-lease')`); n != 0 {
		t.Fatalf("rejected lease requests still started %d audited turns", n)
	}
}

func TestPrivateTurnCurationKeepsCandidatesInMemberScope(t *testing.T) {
	const candidates = `[
		{"scope":"household","owner_id":"household","sensitivity":"normal","content":"shared violet note"},
		{"scope":"member","owner_id":"adult_1","sensitivity":"normal","content":"personal violet note"}
	]`
	results := writeArtifact(t, "private curation cannot persist household candidates", json.RawMessage(candidates))
	h := newTestHub(t, hubOptions{curation: []string{candidates}})
	profile, speaker := h.actor(t, study, adult, "private-curation")
	h.memory.EnqueueCuration(memory.CompletedTurn{
		TurnID: "private-curation", Node: profile, Speaker: speaker, WriteAuthority: speaker.Policy.WriteAuthority,
		TurnSensitivity: domain.SensitivityPrivate, UserText: "Remember the violet note.", AssistantText: "Noted.", CompletedAt: time.Now(),
	})
	waitCuration(t, h)
	household := sqlValue[int](t, h, `SELECT count(*) FROM memories WHERE scope = 'household'`)
	personal, err := h.memory.ListActive(h.ctx, domain.ScopeMember, adult, true, 10)
	must(t, err)
	results["household_rows"], results["member_rows"] = household, personal
	if household != 0 || len(personal) != 1 || personal[0].Sensitivity != domain.SensitivityPrivate || personal[0].Content != "personal violet note" {
		t.Fatalf("private curation must save only the private member fact: household=%d personal=%+v", household, personal)
	}
}

func TestPrivateMemorySaveSetsFloorForParallelToolBatch(t *testing.T) {
	const memberArgs = `{"scope":"member","sensitivity":"private","content":"private violet bookmark"}`
	const householdArgs = `{"scope":"household","sensitivity":"normal","content":"shared violet bookmark"}`
	privateSave := callItem("save-private", "memory_save", memberArgs)
	householdSave := callItem("save-household", "memory_save", householdArgs)
	orders := [][]llm.ResponseItem{{privateSave, householdSave}, {householdSave, privateSave}}
	results := writeArtifact(t, "private save raises the whole batch's privacy floor regardless of item order", orders)
	for i, order := range orders {
		t.Run(order[0].CallID+"_first", func(t *testing.T) {
			h := newTestHub(t, hubOptions{rounds: []llm.ScriptedRound{toolRound(order...), textRound("I kept your bookmark.")}})
			// No private words or earlier private facts: only the sibling tool call sets the floor.
			turn := h.run(t, h.directInput(t, study, adult, "Remember the violet bookmark.", ""))
			audits, err := h.db.ListToolAuditsByTurn(h.ctx, turn.audit.TurnID)
			must(t, err)
			household := sqlValue[int](t, h, `SELECT count(*) FROM memories WHERE scope = 'household'`)
			personal := sqlValue[int](t, h, `SELECT count(*) FROM memories WHERE scope = 'member' AND scope_owner_id = ? AND sensitivity = 'private'
				AND content = 'private violet bookmark' AND active = 1`, adult)
			results[fmt.Sprintf("order_%d", i)] = map[string]any{"audits": audits, "household_rows": household, "private_member_rows": personal}
			blocked := slices.ContainsFunc(audits, func(a store.ToolAuditRecord) bool {
				return a.CallID == "save-household" && !a.Allowed && a.RuleID == "deny.private_scope_violation"
			})
			if len(audits) != 2 || !blocked || household != 0 || personal != 1 {
				t.Fatalf("parallel batch crossed the privacy floor: %v", results[fmt.Sprintf("order_%d", i)])
			}
		})
	}
}

func TestDuplicateHAUserMappingFailsConfigAndSeed(t *testing.T) {
	const duplicateYAML = `members:
  - member_id: adult_1
    display_name: Adult One
    role: adult
    ha_user_id: example-ha-user
  - member_id: adult_2
    display_name: Adult Two
    role: adult
    ha_user_id: example-ha-user
`
	const clean = "adult_new"
	const conflicting = "adult_conflict"
	results := writeArtifact(t, "member seeding ignores only existing member IDs, not conflicting HA identities", map[string]any{
		"duplicate_yaml": duplicateYAML, "revoked_member": adult, "new_conflicting_member": conflicting, "new_nonconflicting_member": clean,
	})
	path := filepath.Join(t.TempDir(), "members.example.yaml")
	must(t, os.WriteFile(path, []byte(duplicateYAML), 0o600))
	_, err := config.LoadFromFiles(exampleFiles[0], exampleFiles[1], path, exampleFiles[3])
	results["config_error"] = fmt.Sprint(err)
	if err == nil || !strings.Contains(err.Error(), `duplicate ha_user_id "example-ha-user"`) {
		t.Fatalf("duplicate non-empty HA user must fail config validation, got %v", err)
	}

	h := newTestHub(t)
	revoked, ok, err := h.identity.GetMember(h.ctx, adult)
	must(t, err)
	if !ok || !revoked.Active || revoked.HAUserID != haUser(adult) {
		t.Fatalf("missing active member with HA mapping: %+v", revoked)
	}
	revoked.Active = false
	must(t, h.identity.UpsertMember(h.ctx, revoked))
	must(t, identity.NewStoreResolver(h.db, h.cfg.Members).SeedFromConfig(h.ctx))

	seed := h.cfg.Members
	seed.Members = []config.MemberConfig{
		{MemberID: clean, DisplayName: "New Adult", Role: domain.RoleAdult, HAUserID: haUser(clean)},
		{MemberID: conflicting, DisplayName: "Conflicting Adult", Role: domain.RoleAdult, HAUserID: revoked.HAUserID},
	}
	err = identity.NewStoreResolver(h.db, seed).SeedFromConfig(h.ctx)
	results["seed_error"] = fmt.Sprint(err)
	if err == nil || !strings.Contains(err.Error(), "members.ha_user_id") {
		t.Fatalf("seed must surface the persisted HA user collision, got %v", err)
	}
	persisted, ok, err := h.identity.GetMember(h.ctx, adult)
	must(t, err)
	newRows := sqlValue[int](t, h, `SELECT count(*) FROM members WHERE member_id IN (?, ?)`, clean, conflicting)
	results["existing_member"], results["new_rows"] = persisted, newRows
	if !ok || persisted.Active || persisted.HAUserID != revoked.HAUserID || newRows != 0 {
		t.Fatalf("seed restored revoked authority or partially inserted a roster: existing=%+v new_rows=%d", persisted, newRows)
	}
}

func TestUnenrolledFollowUpDoesNotReplayWithoutSessionScope(t *testing.T) {
	const firstText = "Help me choose an example color."
	const secondText = "Blue, please."
	const unknownHAUser = "ha-unmapped-example"
	results := writeArtifact(t, "an unmapped HA UI principal cannot read sessions with room-only guest scope", map[string]any{
		"ha_user_id": unknownHAUser, "allowed_scopes": []string{"room"}, "user_turns": []string{firstText, secondText},
	})
	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			cfg.Members.UnenrolledPolicy.AllowedMemoryScopes = []domain.MemoryScope{domain.ScopeRoom}
		},
		rounds: []llm.ScriptedRound{textRound("Which color do you prefer?"), textRound("Thanks for the answer.")},
	})
	s := h.httpServer(t)
	req := habridge.TurnRequest{TurnID: "guest-ui-first", HAUserID: unknownHAUser, HAConversationID: "guest-ui",
		ContinuationVerified: true, Transcript: firstText}
	first := wireOutcome(t, streamTurn(t, s, req), true)
	profile := domain.NodeProfile{PrivacyLevel: domain.PrivacyPublic}
	speaker := h.identity.Resolve(h.ctx, identity.IdentityInput{Node: profile, HAUserID: unknownHAUser})
	packet, err := h.memory.Assemble(h.ctx, profile, speaker, first.Conversation, secondText)
	must(t, err)
	req.TurnID, req.Transcript = "guest-ui-second", secondText
	second := wireOutcome(t, streamTurn(t, s, req), false)
	requests := h.model.Requests()
	results["conversation_ids"] = []string{first.Conversation, second.Conversation}
	results["recent_turns"] = packet.RecentTurns
	if len(requests) != 2 {
		t.Fatalf("expected two guest UI generations, got %d", len(requests))
	}
	input := requests[1].Input
	results["follow_up_input"] = input
	if speaker.Kind != domain.IdentityUnenrolled || first.Conversation != second.Conversation ||
		h.sessionIndex(t, first.Conversation, firstText) != 0 || h.sessionIndex(t, second.Conversation, secondText) != 1 ||
		len(packet.RecentTurns) != 0 || len(input) != 1 || input[0].Role != "user" || !strings.HasSuffix(input[0].Content, secondText) {
		t.Fatalf("unmapped UI follow-up forked or replayed history: first=%+v second=%+v packet=%+v input=%+v", first, second, packet, input)
	}
}

func useOneSecondStudyLease(cfg *config.Bundle) {
	for i := range cfg.Nodes.AcousticGroups {
		if group := &cfg.Nodes.AcousticGroups[i]; group.GroupID == "study" {
			group.LeaseTTLSeconds = 1
			return
		}
	}
}

func TestTurnAdmissionRenewsLeaseBeforeFirstHeartbeat(t *testing.T) {
	const ttl = time.Second
	const leaseAge = 700 * time.Millisecond
	const slowTool = 450 * time.Millisecond
	const reply = "The study light is off."
	results := writeArtifact(t, "turn admission renews a live lease that would otherwise expire before its first heartbeat", map[string]any{
		"group_ttl_ms": ttl.Milliseconds(), "age_at_admission_ms": leaseAge.Milliseconds(), "slow_tool_ms": slowTool.Milliseconds(),
	})
	h := newTestHub(t, hubOptions{
		configure: useOneSecondStudyLease,
		rounds: []llm.ScriptedRound{
			toolRound(callItem("near-expiry-state", "ha_get_state", `{"entity_id":"light.study_main"}`)), textRound(reply),
		},
	})
	h.brain.SetPlaceholderGrace(time.Second)
	s := h.httpServer(t)
	lease, observed := h.silentStateLease(t, ttl, slowTool)
	// Age the lease without sleeping. Its old deadline is now only 300 ms
	// away, before a heartbeat scheduled at one third of the one-second TTL.
	start := time.Now()
	admissionTime := lease.ExpiresAt.Add(leaseAge - ttl)
	h.nodes.SetClock(func() time.Time { return admissionTime.Add(time.Since(start)) })
	events := streamTurn(t, s, habridge.TurnRequest{NodeID: study, LeaseID: lease.LeaseID, Transcript: "Is the study light on?"})
	done := wireOutcome(t, events, false)
	assertTextClause(t, events, reply)
	ctx, cancel := context.WithTimeout(h.ctx, time.Second)
	defer cancel()
	o := await(t, ctx, observed, "lease observations from the near-expiry turn")
	results["tool_lease_observations"] = o
	results["generation"] = done
	if o.Expired || o.Samples < 2 || o.ElapsedMS < slowTool.Milliseconds() {
		t.Fatalf("admission did not keep the lease alive through its original deadline: %+v", o)
	}
}

func TestLocationScopedPolicyEnforcesRoomAndNodeAllowlists(t *testing.T) {
	results := writeArtifact(t, "domain_rules, entity_rules, and approved_scripts enforce room/node allowlists and per-entity bounds fail-closed", map[string]any{
		"bedroom_node": study, "living_node": sofa,
		"room_locked_number": "number.study_desk_height",
		"whole_home_number":  "number.living_humidifier_target",
		"room_locked_media":  "media_player.study_display",
		"room_locked_script": "operate_study_display",
	})
	h := newTestHub(t, hubOptions{configure: func(cfg *config.Bundle) {
		cfg.HAPolicy.DomainRules["number"] = config.DomainRuleConfig{
			AllowedServices: []string{"set_value"},
			AllowedEntities: []string{"number.study_desk_height", "number.living_humidifier_target"},
		}
		cfg.HAPolicy.DomainRules["media_player"] = config.DomainRuleConfig{
			AllowedServices: []string{"media_pause", "volume_up"},
			Scope:           "current_room_only",
		}
		cfg.HAPolicy.EntityRules = map[string]config.EntityRuleConfig{
			"number.study_desk_height": {
				Scope:        "current_room_only",
				AllowedRooms: []string{"study"},
				ParamBounds: map[string]config.ParamBoundsConfig{
					"value": {Min: 0, Max: 60},
				},
			},
		}
		cfg.HAPolicy.ApprovedScripts["operate_study_display"] = config.ApprovedScriptConfig{
			HAService:    "script.study_display_power",
			Description:  "Toggle the study display power.",
			AllowedRoles: []domain.Role{domain.RoleAdult, domain.RoleSenior, domain.RoleUnenrolled},
			AllowedRooms: []string{"study"},
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"operation": map[string]any{"type": "string", "enum": []string{"on", "off"}},
				},
				"required":             []string{"operation"},
				"additionalProperties": false,
			},
		}
		cfg.HAPolicy.ApprovedScripts["node_pinned_script"] = config.ApprovedScriptConfig{
			HAService:    "script.study_node_only",
			Description:  "Run only from the study node.",
			AllowedRoles: []domain.Role{domain.RoleAdult},
			AllowedNodes: []string{study},
			Parameters: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"required":             []string{},
				"additionalProperties": false,
			},
		}
	}})
	h.entity("number.study_desk_height", "study", "0", true)
	h.entity("number.living_humidifier_target", "living_room", "50", true)
	h.entity("media_player.study_display", "study", "playing", true)

	// 1. Definitions hide room/node-restricted scripts outside their allowed room/node.
	studyProfile, studyAdult := h.actor(t, study, adult, "")
	sofaProfile, sofaAdult := h.actor(t, sofa, adult, "")
	studyDefs := h.registry.Definitions(studyProfile, studyAdult.Policy)
	sofaDefs := h.registry.Definitions(sofaProfile, sofaAdult.Policy)
	uiProfile := domain.NodeProfile{PrivacyLevel: domain.PrivacyPublic}
	uiDefs := h.registry.Definitions(uiProfile, sofaAdult.Policy)
	scriptDesc := func(defs []tools.ToolDef) string {
		for _, d := range defs {
			if d.Name == "ha_run_approved_script" {
				return d.Description
			}
		}
		return ""
	}
	if !strings.Contains(scriptDesc(studyDefs), "operate_study_display") || !strings.Contains(scriptDesc(studyDefs), "node_pinned_script") {
		t.Fatalf("study node did not advertise its room/node-scoped scripts: %s", scriptDesc(studyDefs))
	}
	if strings.Contains(scriptDesc(sofaDefs), "operate_study_display") || strings.Contains(scriptDesc(sofaDefs), "node_pinned_script") {
		t.Fatalf("living room node unexpectedly advertised study-scoped scripts: %s", scriptDesc(sofaDefs))
	}
	if strings.Contains(scriptDesc(uiDefs), "operate_study_display") || strings.Contains(scriptDesc(uiDefs), "node_pinned_script") {
		t.Fatalf("unlocated UI node unexpectedly advertised study-scoped scripts: %s", scriptDesc(uiDefs))
	}

	// 2. Entity rule: allowed from study within bounds, denied out of bounds, denied from living room & unlocated UI.
	okNumberCall := tools.ToolCall{CallID: "study-num-ok", Name: "ha_call_service", Arguments: json.RawMessage(`{"domain":"number","service":"set_value","entity_ids":["number.study_desk_height"],"data":{"value":30}}`)}
	res, calls, _ := h.executeAudited(t, study, adult, okNumberCall)
	if res.IsError || res.Denied || len(calls) != 1 {
		t.Fatalf("study node failed to actuate study-scoped number: res=%+v calls=%+v", res, calls)
	}
	overBoundsCall := tools.ToolCall{CallID: "study-num-bounds", Name: "ha_call_service", Arguments: json.RawMessage(`{"domain":"number","service":"set_value","entity_ids":["number.study_desk_height"],"data":{"value":75}}`)}
	res, calls, _ = h.executeAudited(t, study, adult, overBoundsCall)
	if !res.Denied || res.RuleID != "deny.param_out_of_bounds" || len(calls) != 0 {
		t.Fatalf("expected deny.param_out_of_bounds for value=75: res=%+v calls=%+v", res, calls)
	}
	wrongRoomCall := tools.ToolCall{CallID: "sofa-num-deny", Name: "ha_call_service", Arguments: json.RawMessage(`{"domain":"number","service":"set_value","entity_ids":["number.study_desk_height"],"data":{"value":30}}`)}
	res, calls, _ = h.executeAudited(t, sofa, adult, wrongRoomCall)
	if !res.Denied || res.RuleID != "deny.room_not_allowed" || len(calls) != 0 {
		t.Fatalf("expected deny.room_not_allowed from living room: res=%+v calls=%+v", res, calls)
	}
	// Whole-home number entity in the same domain remains accessible from study.
	wholeHomeCall := tools.ToolCall{CallID: "study-humid-ok", Name: "ha_call_service", Arguments: json.RawMessage(`{"domain":"number","service":"set_value","entity_ids":["number.living_humidifier_target"],"data":{"value":55}}`)}
	res, calls, _ = h.executeAudited(t, study, adult, wholeHomeCall)
	if res.IsError || res.Denied || len(calls) != 1 {
		t.Fatalf("whole-home number should remain accessible across rooms: res=%+v calls=%+v", res, calls)
	}

	// 3. Domain-level scope: current_room_only on media_player allows same-room, denies cross-room.
	okMediaCall := tools.ToolCall{CallID: "study-media-ok", Name: "ha_call_service", Arguments: json.RawMessage(`{"domain":"media_player","service":"media_pause","entity_ids":["media_player.study_display"]}`)}
	res, calls, _ = h.executeAudited(t, study, adult, okMediaCall)
	if res.IsError || res.Denied || len(calls) != 1 {
		t.Fatalf("same-room media_player call should succeed: res=%+v calls=%+v", res, calls)
	}
	crossMediaCall := tools.ToolCall{CallID: "sofa-media-deny", Name: "ha_call_service", Arguments: json.RawMessage(`{"domain":"media_player","service":"media_pause","entity_ids":["media_player.study_display"]}`)}
	res, calls, _ = h.executeAudited(t, sofa, adult, crossMediaCall)
	if !res.Denied || res.RuleID != "deny.outside_current_room" || len(calls) != 0 {
		t.Fatalf("cross-room media_player call should fail with deny.outside_current_room: res=%+v calls=%+v", res, calls)
	}

	// 4. Approved scripts: allowed from study, denied from living room (room_not_allowed / node_not_allowed).
	okScript := tools.ToolCall{CallID: "study-script-ok", Name: "ha_run_approved_script", Arguments: json.RawMessage(`{"script_name":"operate_study_display","arguments":{"operation":"on"}}`)}
	res, calls, _ = h.executeAudited(t, study, adult, okScript)
	if res.IsError || res.Denied || len(calls) != 1 {
		t.Fatalf("study-scoped script should succeed from study: res=%+v calls=%+v", res, calls)
	}
	denyScriptRoom := tools.ToolCall{CallID: "sofa-script-room-deny", Name: "ha_run_approved_script", Arguments: json.RawMessage(`{"script_name":"operate_study_display","arguments":{"operation":"on"}}`)}
	res, calls, _ = h.executeAudited(t, sofa, adult, denyScriptRoom)
	if !res.Denied || res.RuleID != "deny.room_not_allowed" || len(calls) != 0 {
		t.Fatalf("expected deny.room_not_allowed for study script from living room: res=%+v calls=%+v", res, calls)
	}
	denyScriptNode := tools.ToolCall{CallID: "sofa-script-node-deny", Name: "ha_run_approved_script", Arguments: json.RawMessage(`{"script_name":"node_pinned_script","arguments":{}}`)}
	res, calls, _ = h.executeAudited(t, sofa, adult, denyScriptNode)
	if !res.Denied || res.RuleID != "deny.node_not_allowed" || len(calls) != 0 {
		t.Fatalf("expected deny.node_not_allowed for study-node script from sofa: res=%+v calls=%+v", res, calls)
	}

	// 5. Unlocated HA UI client fails closed on room-locked entities and scripts.
	uiDecision := h.guard.EvaluateServiceCall(h.ctx, uiProfile, sofaAdult, homebus.ServiceCall{
		Domain: "number", Service: "set_value", EntityIDs: []string{"number.study_desk_height"}, Data: map[string]any{"value": 20},
	})
	if uiDecision.Allowed || uiDecision.RuleID != "deny.room_not_allowed" {
		t.Fatalf("unlocated UI should be denied on room-locked entity: %+v", uiDecision)
	}
	uiScriptDecision := h.guard.EvaluateApprovedScript(h.ctx, uiProfile, sofaAdult, "operate_study_display", json.RawMessage(`{"operation":"on"}`))
	if uiScriptDecision.Allowed || uiScriptDecision.RuleID != "deny.room_not_allowed" {
		t.Fatalf("unlocated UI should be denied on room-locked script: %+v", uiScriptDecision)
	}

	// 6. Snapshot filtering & ha_get_state hide room-locked entities from other rooms.
	snap := &homebus.HomeSnapshot{
		Controllable: []homebus.EntitySnapshot{
			{EntityID: "number.study_desk_height", AreaID: "study", Domain: "number"},
			{EntityID: "number.living_humidifier_target", AreaID: "living_room", Domain: "number"},
			{EntityID: "media_player.study_display", AreaID: "study", Domain: "media_player"},
		},
	}
	studySnap := h.registry.FilterHomeSnapshotForNode(studyProfile, snap)
	sofaSnap := h.registry.FilterHomeSnapshotForNode(sofaProfile, snap)
	results["study_visible_entities"] = len(studySnap.Controllable)
	results["sofa_visible_entities"] = len(sofaSnap.Controllable)
	if len(studySnap.Controllable) != 3 || len(sofaSnap.Controllable) != 1 || sofaSnap.Controllable[0].EntityID != "number.living_humidifier_target" {
		t.Fatalf("unexpected snapshot filtering: study=%+v sofa=%+v", studySnap.Controllable, sofaSnap.Controllable)
	}
	crossRead := h.registry.Execute(h.ctx, sofaProfile, sofaAdult, tools.ToolCall{
		CallID: "sofa-read-study-num", Name: "ha_get_state", Arguments: json.RawMessage(`{"entity_id":"number.study_desk_height"}`),
	})
	if !crossRead.Denied || crossRead.RuleID != "deny.room_not_allowed" {
		t.Fatalf("expected cross-room ha_get_state denial on room-locked entity: %+v", crossRead)
	}
}

func TestInvalidEntityRulesFailPolicyStartup(t *testing.T) {
	results := writeArtifact(t, "invalid entity_rules fail HAGuard construction at startup", nil)
	base := func() config.HAPolicyConfig {
		return config.HAPolicyConfig{
			Version: 1,
			DomainRules: map[string]config.DomainRuleConfig{
				"number": {AllowedServices: []string{"set_value"}, AllowedEntities: []string{"number.allowed_one"}},
			},
		}
	}
	cases := []struct {
		name   string
		mutate func(*config.HAPolicyConfig)
		want   string
	}{
		{
			name:   "denied_domain",
			mutate: func(p *config.HAPolicyConfig) { p.EntityRules = map[string]config.EntityRuleConfig{"cover.bedroom_shade": {AllowedRooms: []string{"master_bedroom"}}} },
			want:   `domain "cover" is denied`,
		},
		{
			name:   "outside_domain_allowed_entities",
			mutate: func(p *config.HAPolicyConfig) { p.EntityRules = map[string]config.EntityRuleConfig{"number.other_one": {AllowedRooms: []string{"master_bedroom"}}} },
			want:   `not listed in domain_rules["number"].allowed_entities`,
		},
		{
			name:   "invalid_scope",
			mutate: func(p *config.HAPolicyConfig) { p.EntityRules = map[string]config.EntityRuleConfig{"number.allowed_one": {Scope: "same_floor"}} },
			want:   `unknown scope "same_floor"`,
		},
	}
	for _, tc := range cases {
		p := base()
		tc.mutate(&p)
		_, err := tools.NewHAGuard(p, nil)
		results[tc.name] = fmt.Sprint(err)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: expected error containing %q, got %v", tc.name, tc.want, err)
		}
	}
}
