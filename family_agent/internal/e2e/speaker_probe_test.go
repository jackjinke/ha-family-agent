package e2e

import (
	"encoding/base64"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/identity"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/llm"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/memory"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/transport/nodelink"
)

func TestPersonalReminderTimeAnswerBelongsToVerifiedMember(t *testing.T) {
	results := writeArtifact(t, "a time-only follow-up inherits only its own verified personal reminder", map[string]any{
		"creator": adult, "other": otherAdult, "answer": "明天下午三点",
	})
	const args = `{"kind":"one_shot","title":"Package","message":"Collect package","trigger_at":"2032-01-02T15:00:00Z"}`
	for _, tc := range []struct {
		name, who        string
		fresh, delivered bool
	}{
		{"same member", adult, false, true},
		{"other member", otherAdult, false, false},
		{"new wake", adult, true, false},
		{"guest", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHub(t, hubOptions{configure: withReminderBindings, rounds: []llm.ScriptedRound{
				textRound("什么时候提醒你？"), toolRound(callItem("schedule", "schedule_create", args)), textRound("Done."),
			}})
			now := time.Date(2032, 1, 1, 15, 0, 0, 0, time.UTC)
			h.scheduler.SetClock(func() time.Time { return now })
			question := h.run(t, h.directInput(t, sofa, adult, "帮我设置一个提醒，去取快递。", ""))
			question.continued(t, true)
			in := h.directInput(t, sofa, tc.who, "明天下午三点", question.audit.HubConversationID)
			in.ContinuationVerified = !tc.fresh
			h.run(t, in)
			now = now.Add(24 * time.Hour)
			must(t, h.scheduler.Tick(h.ctx))
			got := h.home.RecordedNotifications()
			results[tc.name] = got
			if tc.delivered {
				if len(got) != 1 || got[0].Service != "mobile_app_adult_1" || got[0].Message != "Collect package" {
					t.Fatalf("incorrect personal delivery: %+v", got)
				}
			} else if len(got) > 0 {
				t.Fatalf("time fragment was treated as authority: %+v", got)
			}
			if len(h.announcer.Recorded()) != 0 {
				t.Fatal("private request was broadcast")
			}
		})
	}
}

func TestDirectWSPairedVoiceAndSpeakerChange(t *testing.T) {
	results := writeArtifact(t, "speaker-bound wake, command and follow-ups", map[string]any{"first": adult, "other": otherAdult, "child": child})
	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			for i := range cfg.Nodes.Nodes {
				cfg.Nodes.Nodes[i].VerifyWakeSpeaker = true
			}
			for i := range cfg.Nodes.AcousticGroups {
				cfg.Nodes.AcousticGroups[i].ElectionWindowMS = 50
				cfg.Nodes.AcousticGroups[i].CooldownMS = 0
			}
			cfg.Hub.Memory.SameNodeWindowSeconds = 120
			cfg.Hub.Household.Language = "en"
		},
		rounds: []llm.ScriptedRound{
			textRound("What time?"), textRound("Welcome."), textRound("Hello."),
			textRound("Which story?"), textRound("Let's read."), textRound("Welcome back."),
		},
	})
	h.identity.SetVoiceprintEmbedder(identity.NewSpectralEmbedder(), .85, .08)
	a := synthHarmonicPCM16(16000, 650, []float64{160, 480, 1100})
	b := synthHarmonicPCM16(16000, 650, []float64{2100, 4300, 6100})
	kid := synthHarmonicPCM16(16000, 650, []float64{360, 1080, 2700})
	for id, pcm := range map[string][]byte{adult: a, otherAdult: b, child: kid} {
		must(t, h.identity.EnrollSample(h.ctx, id, pcm))
		h.seedFact(t, study, id, memory.MemoryWrite{Scope: domain.ScopeMember, OwnerID: id, Content: "preference_" + id, Tags: "preference", Sensitivity: domain.SensitivityNormal})
	}
	srv := httptest.NewServer(nodelink.NewServer(nodelink.Deps{
		Nodes: h.nodes, Identity: h.identity, Brain: h.brain, Speech: h.voice, Language: "en", NodeTokens: map[string]string{study: "test"}}).Handler())
	defer srv.Close()
	ws, _, err := dialDirectWS(t, srv.URL, study, "test")
	must(t, err)
	defer ws.Close()
	type msg = map[string]any
	grant := func() msg {
		t.Helper()
		must(t, ws.WriteJSON(msg{"type": "wake_claim", "snr_db": 26.0}))
		g := readWSMsgOfType(t, ws, "wake_grant")
		if g["wake_probe"] != true {
			t.Fatalf("probe not requested: %v", g)
		}
		return g
	}
	probe := func(g msg, pcm []byte) {
		t.Helper()
		must(t, ws.WriteJSON(msg{"type": "wake_probe", "turn_id": g["turn_id"], "lease_id": g["lease_id"], "generation": g["generation"], "pcm16_b64": base64.StdEncoding.EncodeToString(pcm)}))
	}
	say := func(g msg, pcm []byte, txt string) msg {
		t.Helper()
		h.voice.SetBehavior(speech.FakeBehavior{Transcript: txt})
		if pcm != nil {
			must(t, ws.WriteMessage(websocket.BinaryMessage, pcm))
		}
		must(t, ws.WriteJSON(msg{"type": "audio_end", "turn_id": g["turn_id"], "wake_only": pcm == nil}))
		_, done := readAudioFramesUntilTurnDone(t, ws)
		must(t, ws.WriteJSON(msg{"type": "playback_ack", "turn_id": g["turn_id"], "lease_id": g["lease_id"], "generation": g["generation"], "status": "confirmed_completed"}))
		return done
	}
	next := func(done msg) msg {
		t.Helper()
		must(t, ws.WriteJSON(msg{"type": "follow_up_start", "hub_conversation_id": done["hub_conversation_id"]}))
		return readWSMsgOfType(t, ws, "follow_up_ack")
	}
	assertPrincipal := func(done msg, member string) {
		t.Helper()
		got := sqlValue[string](t, h, `SELECT COALESCE(member_id,'') FROM turn_audit WHERE turn_id=?`, done["turn_id"])
		if got != member {
			t.Fatalf("speaker = %q, want %q for %v", got, member, done)
		}
		results[done["turn_id"].(string)] = msg{"speaker": got, "reply": done["response_text"]}
	}
	conflict := func(done msg) {
		t.Helper()
		assertPrincipal(done, "")
		if !strings.Contains(done["response_text"].(string), "wake me again") || done["continue_conversation"] != false {
			t.Fatalf("did not stop on speaker change: %v", done)
		}
	}
	// A wake-only acknowledgment isn't authority, but must retain evidence for the first command.
	g := grant()
	probe(g, a)
	cue := say(g, nil, "")
	first := say(next(cue), a, "Remind me about my preference.")
	assertPrincipal(first, adult)
	conflict(say(next(first), b, "At three tomorrow."))
	if len(h.model.Requests()) != 1 {
		t.Fatal("cross-speaker completion reached the model")
	}
	g = grant()
	probe(g, a)
	probe(g, b)
	if readWSMsgOfType(t, ws, "error")["code"] != "unexpected_wake_probe" {
		t.Fatal("accepted a second wake sample")
	}
	conflict(say(g, b, "Send it to me."))
	if len(h.model.Requests()) != 1 {
		t.Fatal("conflicting wake/command reached the model")
	}
	old := g
	g = grant()
	probe(old, b)
	if readWSMsgOfType(t, ws, "error")["code"] != "unexpected_wake_probe" {
		t.Fatal("stale probe crossed leases")
	}
	assertPrincipal(say(g, b, "I am Adult Two, what is my preference?"), "")
	g = grant()
	probe(g, []byte{1, 2, 3})
	if readWSMsgOfType(t, ws, "error")["code"] != "invalid_wake_probe" {
		t.Fatal("accepted partial PCM")
	}
	assertPrincipal(say(g, a, "My preference?"), "")
	g = grant()
	probe(g, kid)
	story := say(g, kid, "A story about my preference.")
	assertPrincipal(story, child)
	follow := next(story)
	if follow["vad_silence_ms"] != float64(h.cfg.Members.RoleDefaults[domain.RoleChild].VADSilenceMS) {
		t.Fatalf("child pause not applied: %v", follow)
	}
	final := say(follow, kid, "A short one.")
	assertPrincipal(final, child)
	if final["hub_conversation_id"] != story["hub_conversation_id"] {
		t.Fatal("child follow-up lost its history")
	}
	g = grant()
	probe(g, b)
	assertPrincipal(say(g, b, "My preference?"), otherAdult)
	requests := h.model.Requests()
	if len(requests) != 6 {
		t.Fatalf("model requests: %d", len(requests))
	}
	for i, owner := range []string{adult, "", "", child, child, otherAdult} {
		for _, id := range []string{adult, child, otherAdult} {
			if strings.Contains(requests[i].Instructions, "preference_"+id) != (owner == id) {
				t.Fatalf("request %d had incorrect member memory for %s", i, id)
			}
		}
	}
}

func TestDirectWSPairedWakeUnverifiedCommandDegrades(t *testing.T) {
	const light, conflict, reminder, timeAnswer = "Turn on the bedroom light.", "Send it to me.", "Remind me.", "At three."
	results := writeArtifact(t, "unverified command may use home controls but cannot inherit an enrolled speaker's authority", map[string]any{
		"wake_speaker": adult, "other_enrolled_speaker": otherAdult,
		"commands": []string{light, conflict, reminder, timeAnswer},
	})
	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			for i := range cfg.Nodes.Nodes {
				if cfg.Nodes.Nodes[i].NodeID == study {
					cfg.Nodes.Nodes[i].VerifyWakeSpeaker = true
				}
			}
			for i := range cfg.Nodes.AcousticGroups {
				cfg.Nodes.AcousticGroups[i].ElectionWindowMS = 50
				cfg.Nodes.AcousticGroups[i].CooldownMS = 0
			}
			cfg.Hub.Memory.SameNodeWindowSeconds = 120
			cfg.Hub.Household.Language = "en"
		},
		rounds: []llm.ScriptedRound{textRound("The bedroom light is on."), textRound("What time?"), textRound("What should I set for three?")},
	})
	h.identity.SetVoiceprintEmbedder(identity.NewSpectralEmbedder(), .95, .08)
	a := synthHarmonicPCM16(16000, 650, []float64{160, 480, 1100})
	b := synthHarmonicPCM16(16000, 650, []float64{2100, 4300, 6100})
	unknown := synthHarmonicPCM16(16000, 650, []float64{360, 1080, 2700})
	must(t, h.identity.EnrollSample(h.ctx, adult, a))
	must(t, h.identity.EnrollSample(h.ctx, otherAdult, b))
	fact := "preference_" + adult
	h.seedFact(t, study, adult, memory.MemoryWrite{Scope: domain.ScopeMember, OwnerID: adult, Content: fact, Tags: "preference", Sensitivity: domain.SensitivityNormal})
	srv := httptest.NewServer(nodelink.NewServer(nodelink.Deps{

		Nodes: h.nodes, Identity: h.identity, Brain: h.brain, Speech: h.voice,
		Language: "en", NodeTokens: map[string]string{study: "test"},
	}).Handler())
	defer srv.Close()
	ws, _, err := dialDirectWS(t, srv.URL, study, "test")
	must(t, err)
	defer ws.Close()

	type msg = map[string]any
	wakeProbe := base64.StdEncoding.EncodeToString(a)
	wake := func() msg {
		t.Helper()
		must(t, ws.WriteJSON(msg{"type": "wake_claim", "snr_db": 26.0, "pcm16_b64": wakeProbe}))
		return readWSMsgOfType(t, ws, "wake_grant")
	}
	say := func(turn msg, pcm []byte, text, member string) msg {
		t.Helper()
		h.voice.SetBehavior(speech.FakeBehavior{Transcript: text})
		must(t, ws.WriteMessage(websocket.BinaryMessage, pcm))
		must(t, ws.WriteJSON(msg{"type": "audio_end", "turn_id": turn["turn_id"]}))
		_, done := readAudioFramesUntilTurnDone(t, ws)
		must(t, ws.WriteJSON(msg{"type": "playback_ack", "turn_id": turn["turn_id"], "lease_id": turn["lease_id"], "generation": turn["generation"], "status": "confirmed_completed"}))
		gotMember := sqlValue[string](t, h, `SELECT COALESCE(member_id,'') FROM turn_audit WHERE turn_id=?`, done["turn_id"])
		results[text] = msg{"member_id": gotMember, "response_text": done["response_text"], "hub_conversation_id": done["hub_conversation_id"]}
		if gotMember != member {
			t.Fatalf("%q audited as %q, want %q", text, gotMember, member)
		}
		return done
	}
	assertModel := func(wantCount int, wantMemory bool) {
		t.Helper()
		requests := h.model.Requests()
		if len(requests) != wantCount {
			t.Fatalf("model received %d requests, want %d", len(requests), wantCount)
		}
		if strings.Contains(requests[wantCount-1].Instructions, fact) != wantMemory {
			t.Fatalf("model request %d contained member memory: want %t", wantCount, wantMemory)
		}
	}

	if done := say(wake(), unknown, light, ""); done["response_text"] != "The bedroom light is on." {
		t.Fatalf("unverified home control did not reach the model: %v", done)
	}
	assertModel(1, false)
	if done := say(wake(), b, conflict, ""); !strings.Contains(done["response_text"].(string), "wake me again") || done["continue_conversation"] != false {
		t.Fatalf("different enrolled speaker was not refused: %v", done)
	}
	assertModel(1, false)

	first := say(wake(), a, reminder, adult)
	convID, _ := first["hub_conversation_id"].(string)
	if first["continue_conversation"] != true || convID == "" {
		t.Fatalf("verified reminder did not arm a follow-up: %v", first)
	}
	assertModel(2, true)
	must(t, ws.WriteJSON(msg{"type": "follow_up_start", "hub_conversation_id": convID}))
	follow := readWSMsgOfType(t, ws, "follow_up_ack")
	last := say(follow, unknown, timeAnswer, "")
	nextID, _ := last["hub_conversation_id"].(string)
	if nextID == "" || nextID == convID {
		t.Fatalf("unverified follow-up did not start a separate conversation: %v", last)
	}
	assertModel(3, false)
}

func TestDirectWSTrustEnrolledPairMode(t *testing.T) {
	type msg = map[string]any
	results := writeArtifact(t, "trust_enrolled prefers the identified command speaker and falls back to the identified wake speaker", map[string]any{
		"adult": adult, "other_adult": otherAdult,
	})
	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			for i := range cfg.Nodes.Nodes {
				if cfg.Nodes.Nodes[i].NodeID == study {
					cfg.Nodes.Nodes[i].VerifyWakeSpeaker = true
				}
			}
			for i := range cfg.Nodes.AcousticGroups {
				cfg.Nodes.AcousticGroups[i].ElectionWindowMS = 50
				cfg.Nodes.AcousticGroups[i].CooldownMS = 0
			}
			cfg.Hub.Household.Language = "en"
		},
		rounds: []llm.ScriptedRound{textRound("Done."), textRound("Done."), textRound("Done."), textRound("Done.")},
	})
	h.identity.ConfigureVoiceprint(config.VoiceprintConfig{
		Enabled:   true,
		Adapter:   "spectral",
		Threshold: 0.95,
		Margin:    0.08,
		PairMode:  "trust_enrolled",
	})
	a := synthHarmonicPCM16(16000, 650, []float64{160, 480, 1100})
	b := synthHarmonicPCM16(16000, 650, []float64{2100, 4300, 6100})
	unknown := synthHarmonicPCM16(16000, 650, []float64{360, 1080, 2700})
	must(t, h.identity.EnrollSample(h.ctx, adult, a))
	must(t, h.identity.EnrollSample(h.ctx, otherAdult, b))

	srv := httptest.NewServer(nodelink.NewServer(nodelink.Deps{

		Nodes: h.nodes, Identity: h.identity, Brain: h.brain, Speech: h.voice,
		Language: "en", NodeTokens: map[string]string{study: "test"},
	}).Handler())
	defer srv.Close()
	ws, _, err := dialDirectWS(t, srv.URL, study, "test")
	must(t, err)
	defer ws.Close()

	var claimID int
	runCase := func(wakePCM, cmdPCM []byte, text, wantMember string) {
		t.Helper()
		claimID++
		must(t, ws.WriteJSON(msg{"type": "wake_claim", "claim_id": claimID, "snr_db": 26.0, "pcm16_b64": base64.StdEncoding.EncodeToString(wakePCM)}))
		g := readWSMsgOfType(t, ws, "wake_grant")
		h.voice.SetBehavior(speech.FakeBehavior{Transcript: text})
		must(t, ws.WriteMessage(websocket.BinaryMessage, cmdPCM))
		must(t, ws.WriteJSON(msg{"type": "audio_end", "turn_id": g["turn_id"]}))
		_, done := readAudioFramesUntilTurnDone(t, ws)
		must(t, ws.WriteJSON(msg{"type": "playback_ack", "turn_id": g["turn_id"], "lease_id": g["lease_id"], "generation": g["generation"], "status": "confirmed_completed"}))
		got := sqlValue[string](t, h, `SELECT COALESCE(member_id,'') FROM turn_audit WHERE turn_id=?`, done["turn_id"])
		results[text] = got
		if got != wantMember {
			t.Fatalf("%q: audited member=%q, want %q", text, got, wantMember)
		}
	}

	// A wakes + weak command -> trusts A (prior fallback).
	runCase(a, unknown, "Remember the keys are by the door.", adult)
	// A wakes + B commands -> trusts B (command speaker, no conflict).
	runCase(a, b, "Turn off the light.", otherAdult)
	// Weak wake + A commands -> trusts A.
	runCase(unknown, a, "Where are the keys?", adult)
	// Weak wake + weak command -> remains unenrolled.
	runCase(unknown, unknown, "Turn on the lamp.", "")
}

func TestPromptTemplateReceivesSpeakerAndWakeSpeakerPersonalities(t *testing.T) {
	type msg = map[string]any
	tmplPath := filepath.Join(t.TempDir(), "prompt.tmpl")
	const tmplSrc = `{{- if eq .Speaker.Role "child" -}}
CHILD_PERSONA:{{ .Speaker.DisplayName }}|[[SILENT]]
{{- else -}}
ADULT_PERSONA:{{ .Speaker.DisplayName }}|WAKE:{{ .WakeSpeaker.Role }}:{{ .WakeSpeaker.DisplayName }}|[[SILENT]]
{{- end -}}`
	must(t, os.WriteFile(tmplPath, []byte(tmplSrc), 0o600))

	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			cfg.Hub.Household.PromptTemplateFile = tmplPath
			for i := range cfg.Nodes.Nodes {
				if cfg.Nodes.Nodes[i].NodeID == study {
					cfg.Nodes.Nodes[i].VerifyWakeSpeaker = true
				}
			}
			for i := range cfg.Nodes.AcousticGroups {
				cfg.Nodes.AcousticGroups[i].ElectionWindowMS = 50
				cfg.Nodes.AcousticGroups[i].CooldownMS = 0
			}
		},
		rounds: []llm.ScriptedRound{textRound("Yay!"), textRound("Lights are off.")},
	})
	h.identity.ConfigureVoiceprint(config.VoiceprintConfig{
		Enabled:   true,
		Adapter:   "spectral",
		Threshold: 0.95,
		Margin:    0.08,
		PairMode:  "trust_enrolled",
	})
	childRec, ok, err := h.identity.GetMember(h.ctx, child)
	must(t, err)
	if !ok {
		t.Fatalf("missing child fixture %q", child)
	}
	adultRec, ok, err := h.identity.GetMember(h.ctx, adult)
	must(t, err)
	if !ok {
		t.Fatalf("missing adult fixture %q", adult)
	}
	childPCM := synthHarmonicPCM16(16000, 650, []float64{2100, 4300, 6100})
	adultPCM := synthHarmonicPCM16(16000, 650, []float64{160, 480, 1100})
	must(t, h.identity.EnrollSample(h.ctx, child, childPCM))
	must(t, h.identity.EnrollSample(h.ctx, adult, adultPCM))

	srv := httptest.NewServer(nodelink.NewServer(nodelink.Deps{
		Nodes: h.nodes, Identity: h.identity, Brain: h.brain, Speech: h.voice,
		Language: "en", NodeTokens: map[string]string{study: "test"},
	}).Handler())
	defer srv.Close()
	ws, _, err := dialDirectWS(t, srv.URL, study, "test")
	must(t, err)
	defer ws.Close()

	run := func(claimID int, wakePCM, cmdPCM []byte, text string) string {
		t.Helper()
		must(t, ws.WriteJSON(msg{"type": "wake_claim", "claim_id": claimID, "snr_db": 26.0, "pcm16_b64": base64.StdEncoding.EncodeToString(wakePCM)}))
		g := readWSMsgOfType(t, ws, "wake_grant")
		h.voice.SetBehavior(speech.FakeBehavior{Transcript: text})
		must(t, ws.WriteMessage(websocket.BinaryMessage, cmdPCM))
		must(t, ws.WriteJSON(msg{"type": "audio_end", "turn_id": g["turn_id"]}))
		_, done := readAudioFramesUntilTurnDone(t, ws)
		must(t, ws.WriteJSON(msg{"type": "playback_ack", "turn_id": g["turn_id"], "lease_id": g["lease_id"], "generation": g["generation"], "status": "confirmed_completed"}))
		return sqlValue[string](t, h, `SELECT COALESCE(member_id,'') FROM turn_audit WHERE turn_id=?`, done["turn_id"])
	}

	// 1. Child wakes + child speaks -> child persona only, zero appended English boilerplate.
	if got := run(1, childPCM, childPCM, "I can jump!"); got != child {
		t.Fatalf("expected child speaker audit, got %q", got)
	}
	// 2. Child wakes + adult commands -> adult keeps full authority while prompt sees WakeSpeaker=child.
	if got := run(2, childPCM, adultPCM, "Turn off the study light."); got != adult {
		t.Fatalf("expected adult speaker audit after child wake, got %q", got)
	}

	reqs := h.model.Requests()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 LLM requests, got %d", len(reqs))
	}
	wantChild := "CHILD_PERSONA:" + childRec.DisplayName + "|[[SILENT]]"
	if !strings.HasPrefix(reqs[0].Instructions, wantChild) {
		t.Fatalf("expected clean child persona prompt %q, got %q", wantChild, reqs[0].Instructions)
	}
	if strings.Contains(reqs[0].Instructions, "Long-term memory saving") || strings.Contains(reqs[0].Instructions, "A personal reminder goes") {
		t.Fatalf("unexpected appended English boilerplate in custom template: %q", reqs[0].Instructions)
	}
	wantAdult := "ADULT_PERSONA:" + adultRec.DisplayName + "|WAKE:child:" + childRec.DisplayName + "|[[SILENT]]"
	if !strings.HasPrefix(reqs[1].Instructions, wantAdult) {
		t.Fatalf("expected adult persona %q with child wake speaker metadata, got %q", wantAdult, reqs[1].Instructions)
	}
}
