package e2e

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/identity"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/llm"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/transport/nodelink"
)

type stubEndpointer struct {
	mu  sync.Mutex
	res identity.EndpointResult
}

func (s *stubEndpointer) CheckEndpoint(_ context.Context, _ []byte, _ int) (identity.EndpointResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.res, nil
}

func TestNodeLinkHubStopCaptureAndSoftFollowUp(t *testing.T) {
	results := writeArtifact(t, "Hub Silero/semantic endpoint sends stop_capture; SoftFollowUp arms post-action follow_up_wait_ms, injects soft marker, and skips terminal turns", map[string]any{"node": sofa})

	ep := &stubEndpointer{res: identity.EndpointResult{
		SpeechDetected:    true,
		SpeechMS:          800,
		LastSpeechEndMS:   1200,
		TrailingSilenceMS: 820,
		DurationMS:        2020,
		Text:              "把客厅的灯打开",
	}}
	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			cfg.Hub.FollowUp.SoftWaitMS = 3500
			for i := range cfg.Nodes.AcousticGroups {
				cfg.Nodes.AcousticGroups[i].ElectionWindowMS = 20
				cfg.Nodes.AcousticGroups[i].CooldownMS = 0
			}
		},
		rounds: []llm.ScriptedRound{
			textRound("客厅灯打开了。"),
			textRound("晚安。"),
		},
	})
	nl := nodelink.NewServer(nodelink.Deps{
		Nodes:                 h.nodes,
		Identity:              h.identity,
		Endpointer:            ep,
		EndpointSoftSilenceMS: 780,
		EndpointHardSilenceMS: 1100,
		Brain:                 h.brain,
		Speech:                h.voice,
		Language:              "zh-CN",
		NodeTokens:            map[string]string{sofa: "tok"},
	})
	srv := httptest.NewServer(nl.Handler())
	defer srv.Close()

	ws, _, err := dialDirectWS(t, srv.URL, sofa, "tok")
	must(t, err)
	defer ws.Close()
	must(t, ws.WriteJSON(map[string]any{"type": "hello", "node_id": sofa}))
	_ = readWSMsgOfType(t, ws, "hello_ack")

	// Turn 1: stream >=1.0s audio; hub endpoint watcher should emit stop_capture(reason=hub_semantic).
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "把客厅的灯打开"})
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 1, "speech_rms_db": -22.0, "noise_floor_db": -55.0}))
	grant := readWSMsgOfType(t, ws, "wake_grant")
	turnID, _ := grant["turn_id"].(string)
	leaseID, _ := grant["lease_id"].(string)
	gen, _ := grant["generation"].(float64)

	// Send 1.2s of PCM16 so endpoint watcher crosses the 1.0s minimum buffer threshold.
	must(t, ws.WriteMessage(websocket.BinaryMessage, make([]byte, 16000*2*12/10)))
	stopMsg := readWSMsgOfType(t, ws, "stop_capture")
	if stopMsg["turn_id"] != turnID || stopMsg["reason"] != "hub_semantic" {
		t.Fatalf("unexpected stop_capture: %+v", stopMsg)
	}
	results["stop_capture_reason"] = stopMsg["reason"]

	// Satellite honors stop_capture by sending audio_end.
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "turn_id": turnID, "language": "zh-CN"}))
	_, done1 := readAudioFramesUntilTurnDone(t, ws)
	if done1["continue_conversation"] != true || done1["soft_follow_up"] != true || done1["follow_up_wait_ms"] != float64(3500) {
		t.Fatalf("expected soft follow-up in turn_done, got %+v", done1)
	}
	convID, _ := done1["hub_conversation_id"].(string)
	must(t, ws.WriteJSON(map[string]any{
		"type": "playback_ack", "turn_id": turnID, "lease_id": leaseID,
		"generation": gen, "lease_generation": gen, "status": "confirmed_completed",
	}))

	// Turn 2: soft follow-up carries follow_up_wait_ms in follow_up_ack and injects soft marker into prompt;
	// a terminal "晚安" closes cleanly with continue_conversation=false.
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "晚安"})
	must(t, ws.WriteJSON(map[string]any{
		"type": "follow_up_start", "node_id": sofa, "hub_conversation_id": convID,
		"lease_id": leaseID, "generation": gen,
	}))
	fuAck := readWSMsgOfType(t, ws, "follow_up_ack")
	if fuAck["follow_up_wait_ms"] != float64(3500) || fuAck["soft_follow_up"] != true {
		t.Fatalf("expected follow_up_wait_ms=3500 & soft_follow_up=true in follow_up_ack, got %+v", fuAck)
	}
	fuTurnID, _ := fuAck["turn_id"].(string)
	must(t, ws.WriteMessage(websocket.BinaryMessage, make([]byte, 8000)))
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "turn_id": fuTurnID, "language": "zh-CN"}))
	_, done2 := readAudioFramesUntilTurnDone(t, ws)
	if done2["continue_conversation"] != false {
		t.Fatalf("expected terminal turn to disable soft follow-up, got %+v", done2)
	}
	// Verify soft follow-up marker reached the LLM on turn 2.
	reqs := h.model.Requests()
	if len(reqs) < 2 {
		t.Fatalf("expected >=2 LLM requests, got %d", len(reqs))
	}
	lastInput := reqs[1].Input
	foundMarker := false
	for _, it := range lastInput {
		if it.Role == "user" && (strings.Contains(it.Content, "soft follow-up") || strings.Contains(it.Content, "自然续听")) {
			foundMarker = true
		}
	}
	if !foundMarker {
		var sample []llm.ResponseItem = lastInput
		t.Fatalf("expected soft follow-up prompt marker in turn 2 user message, got %+v", sample)
	}
	results["soft_follow_up_verified"] = true
}
