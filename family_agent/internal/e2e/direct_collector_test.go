package e2e

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/llm"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/transport/direct_ws"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/transport/habridge"
)

func TestDirectCollectorTurnBoundaries(t *testing.T) {
	const path = "/api/v1/collector/direct"
	results := writeArtifact(t, "only opted-in submitted commands cross the live collector stream; playback and follow-ups stay correlated", map[string]any{"node": sofa, "excluded": study})
	var collector *direct_ws.Collector
	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			for i := range cfg.Nodes.AcousticGroups {
				cfg.Nodes.AcousticGroups[i].ElectionWindowMS = 50
				cfg.Nodes.AcousticGroups[i].CooldownMS = 0
			}
		},
		bridge: func(deps *habridge.Deps) {
			collector = direct_ws.NewCollector(t.Context(), deps.DB, []config.NodeConfig{{NodeID: sofa, CollectDirectTurns: true}, {NodeID: study}})
			deps.DirectCollector = collector
			deps.IsTrustedIngressPeer = func(string) bool { return true }
		},
		rounds: []llm.ScriptedRound{
			toolRound(callItem("call-lamp", "ha_get_state", `{"entity_id":"light.living_main"}`)),
			textRound("灯关着，需要继续吗？"), textRound("好的。"),
		},
	})
	bridge := h.httpServer(t)
	lan := httptest.NewServer(direct_ws.NewServer(direct_ws.Deps{
		Collector: collector, Nodes: h.nodes, Identity: h.identity, Brain: h.brain, Speech: h.voice,
		NodeTokens: map[string]string{sofa: "living", study: "study"},
	}).Handler())
	defer lan.Close()
	for _, ingress := range []bool{true, false} {
		readBody(t, request(t, bridge, http.MethodGet, path, nil, false, ingress), http.StatusUnauthorized)
	}
	ws, _, err := dialDirectWS(t, lan.URL, sofa, "living")
	must(t, err)
	defer ws.Close()
	other, _, err := dialDirectWS(t, lan.URL, study, "study")
	must(t, err)
	defer other.Close()
	claim := func(conn *websocket.Conn) map[string]any {
		t.Helper()
		must(t, conn.WriteJSON(map[string]any{"type": "wake_claim", "snr_db": 24}))
		return readWSMsgOfType(t, conn, "wake_grant")
	}
	pcm := synthHarmonicPCM16(16000, 350, []float64{310})
	failedSTT := func(conn *websocket.Conn, grant map[string]any) {
		t.Helper()
		must(t, conn.WriteMessage(websocket.BinaryMessage, pcm))
		must(t, conn.WriteJSON(map[string]any{"type": "audio_end", "turn_id": grant["turn_id"]}))
		if msg := readWSMsgOfType(t, conn, "error"); msg["code"] != "stt_failed" {
			t.Fatalf("unexpected error: %v", msg)
		}
	}
	// No retrospective capture of a grant issued before subscription.
	h.voice.SetBehavior(speech.FakeBehavior{TranscribeError: errors.New("sensitive upstream detail")})
	pre := claim(ws)
	stream := request(t, bridge, http.MethodGet, path, nil, true, false)
	if stream.StatusCode != 200 || stream.Header.Get("Content-Type") != "application/octet-stream" || stream.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected collector response: %s %v", stream.Status, stream.Header)
	}
	readBody(t, request(t, bridge, http.MethodGet, path, nil, true, false), http.StatusConflict)
	failedSTT(ws, pre)
	failedSTT(other, claim(other))
	aborted := claim(ws)
	must(t, ws.WriteMessage(websocket.BinaryMessage, pcm))
	must(t, ws.WriteJSON(map[string]any{"type": "turn_cancel", "turn_id": aborted["turn_id"]}))

	read := func(turn any, want []byte) map[string]any {
		t.Helper()
		var n uint32
		for n == 0 {
			must(t, binary.Read(stream.Body, binary.BigEndian, &n))
		}
		if n > 256<<10 {
			t.Fatalf("oversized trace: %d", n)
		}
		data := make([]byte, n)
		_, err := io.ReadFull(stream.Body, data)
		must(t, err)
		var meta map[string]any
		must(t, json.Unmarshal(data, &meta))
		if meta["run_id"] != turn || meta["hub_turn_id"] != turn || meta["node_id"] != sofa || meta["transport"] != "direct_ws" || meta["pcm_bytes"] != float64(len(want)) || bytes.Contains(data, []byte("sensitive upstream")) || bytes.Contains(data, []byte("light.living_main")) {
			t.Fatalf("wrong command or leaked details: %s", data)
		}
		got := make([]byte, len(want))
		_, err = io.ReadFull(stream.Body, got)
		must(t, err)
		if !bytes.Equal(got, want) {
			t.Fatal("command PCM changed or crossed a turn boundary")
		}
		start, err := time.Parse(time.RFC3339Nano, meta["started_utc"].(string))
		must(t, err)
		end, err := time.Parse(time.RFC3339Nano, meta["ended_utc"].(string))
		must(t, err)
		if end.Before(start) || meta["timings_ms"].(map[string]any)["total_ms"] != float64(end.Sub(start).Milliseconds()) {
			t.Fatalf("incorrect elapsed time: %s", data)
		}
		results[turn.(string)] = meta
		return meta
	}
	// A wake-only cue is not a command. Its first spoken follow-up still
	// links to that prompt even if recognition fails before brain admission.
	wake := claim(ws)
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "wake_only": true, "turn_id": wake["turn_id"]}))
	_, prompt := readAudioFramesUntilTurnDone(t, ws)
	must(t, ws.WriteJSON(map[string]any{"type": "playback_ack", "turn_id": wake["turn_id"], "generation": wake["generation"], "lease_id": wake["lease_id"], "status": "confirmed_completed"}))
	must(t, ws.WriteJSON(map[string]any{"type": "follow_up_start", "hub_conversation_id": prompt["hub_conversation_id"]}))
	bad := readWSMsgOfType(t, ws, "follow_up_ack")
	failedSTT(ws, bad)
	if m := read(wake["turn_id"], nil); m["wake_only"] != true || m["command_capture_skipped"] != "wake_only" || m["reply"] != prompt["response_text"] {
		t.Fatalf("incorrect wake-only trace: %v", m)
	}
	if m := read(bad["turn_id"], pcm); m["status"] != "failed" || m["error"] != "stt_failed" || m["stt_text"] != "" || m["parent_turn_id"] != wake["turn_id"] {
		t.Fatalf("lost failed ASR evidence: %v", m)
	}
	first := claim(ws)
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "灯开了吗？"})
	must(t, ws.WriteMessage(websocket.BinaryMessage, pcm[:320]))
	must(t, ws.WriteMessage(websocket.BinaryMessage, pcm[320:]))
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "turn_id": first["turn_id"]}))
	_, done := readAudioFramesUntilTurnDone(t, ws)
	ack := func(id any, status string) {
		t.Helper()
		must(t, ws.WriteJSON(map[string]any{"type": "playback_ack", "turn_id": id, "lease_id": first["lease_id"], "generation": first["generation"], "status": status}))
	}
	ack(first["turn_id"], "confirmed_completed")
	must(t, ws.WriteJSON(map[string]any{"type": "follow_up_start", "hub_conversation_id": done["hub_conversation_id"]}))
	second := readWSMsgOfType(t, ws, "follow_up_ack")
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "帮我打开吧。"})
	must(t, ws.WriteMessage(websocket.BinaryMessage, pcm[320:]))
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "turn_id": second["turn_id"]}))
	_, _ = readAudioFramesUntilTurnDone(t, ws)
	ack(second["turn_id"], "cancelled")
	m := read(first["turn_id"], pcm)
	tools := m["tools"].([]any)
	if m["is_follow_up"] != false || m["hub_conversation_id"] != done["hub_conversation_id"] || m["stt_text"] != "灯开了吗？" || m["reply"] != "灯关着，需要继续吗？" || m["playback_status"] != "confirmed_completed" || len(tools) != 1 || tools[0].(map[string]any)["tool_name"] != "ha_get_state" || tools[0].(map[string]any)["call_id"] != "call-lamp" || tools[0].(map[string]any)["allowed"] != true {
		t.Fatalf("incomplete first turn: %v", m)
	}
	m = read(second["turn_id"], pcm[320:])
	if m["parent_turn_id"] != first["turn_id"] || m["is_follow_up"] != true || m["hub_conversation_id"] != done["hub_conversation_id"] || m["stt_text"] != "帮我打开吧。" || m["reply"] != "好的。" || m["status"] != "cancelled" || m["generation_status"] != "succeeded" || len(m["tools"].([]any)) != 0 {
		t.Fatalf("incorrect follow-up: %v", m)
	}

	large := claim(ws)
	h.voice.SetBehavior(speech.FakeBehavior{TranscribeError: errors.New("sensitive upstream detail")})
	chunk := make([]byte, 128<<10)
	for range 16 {
		must(t, ws.WriteMessage(websocket.BinaryMessage, chunk))
	}
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "turn_id": large["turn_id"]}))
	if msg := readWSMsgOfType(t, ws, "error"); msg["code"] != "stt_failed" {
		t.Fatalf("collection limit interfered with ASR: %v", msg)
	}
	if m := read(large["turn_id"], nil); m["command_capture_skipped"] != "size_limit" {
		t.Fatalf("oversized recording not marked: %v", m)
	}
}
